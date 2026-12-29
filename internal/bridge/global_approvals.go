// Author: xiaolicheng
package bridge

import (
	"context"
	"fmt"
	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"sort"
	"strings"
	"time"
)

// syncGlobalPersonaApprovals polls Persona Hub globally for pending interactions, pending task plans,
// and background tasks in phase == "needs_you" across ALL sessions (including detached/supervisor threads
// whose original Lark turn already finished). Network I/O runs strictly outside globalApprovalsMu so
// concurrent Lark button callbacks are never blocked by slow upstream calls.
func (e *Engine) syncGlobalPersonaApprovals(ctx context.Context, now time.Time) int {
	if e.persona == nil || e.commandBot == nil {
		return 0
	}
	if !e.globalApprovalsSyncMu.TryLock() {
		return 0
	}
	defer e.globalApprovalsSyncMu.Unlock()

	syncCtx, cancel := context.WithTimeout(ctx, globalApprovalSyncTimeout)
	defer cancel()

	// Drain any previously resolved cards whose terminal PatchCard failed before checking new items.
	e.retryAllPendingResolvedPatches(syncCtx, now)

	targetChat := e.resolveGlobalApprovalTargetChat()
	if targetChat == "" {
		return 0
	}

	activeTasks := e.store.ListActiveTasks()
	activeSessions := map[string]bool{}
	for _, rec := range activeTasks {
		if (rec.Status == "running" || rec.Status == "waiting") && strings.TrimSpace(rec.PersonaSessionID) != "" {
			activeSessions[strings.TrimSpace(rec.PersonaSessionID)] = true
		}
	}

	initialState := e.snapshotGlobalApprovalsState()
	sent := 0

	// Track which keys are still live per source so we only clear resolved records when that source succeeded.
	liveIx := map[string]bool{}
	livePlan := map[string]bool{}
	liveTaskNeed := map[string]bool{}
	ixOK, taskOK := false, false

	// 1. Global pending interactions (ask_user / plan / permission).
	if ixList, err := e.persona.ListInteractions(syncCtx); err == nil {
		ixOK = true
		seenPermIDs := map[string]bool{}
		var assistantSessions map[string]bool
		assistantSessionsLoaded := false
		loadAssistantSessions := func() map[string]bool {
			if assistantSessionsLoaded {
				return assistantSessions
			}
			assistantSessionsLoaded = true
			assistantSessions = map[string]bool{}
			if sessions, sErr := e.persona.ListSessions(syncCtx, 100); sErr == nil {
				for _, s := range sessions {
					if !s.Assistant {
						continue
					}
					if sid := strings.TrimSpace(s.SessionID); sid != "" {
						assistantSessions[sid] = true
					}
					if sid := strings.TrimSpace(s.ID); sid != "" {
						assistantSessions[sid] = true
					}
				}
			}
			return assistantSessions
		}
		liveByFP := map[string]persona.Interaction{}
		for _, ix := range ixList {
			if strings.TrimSpace(ix.ID) == "" || isNoiseScreenInteraction(ix) {
				continue
			}
			key := "ix:" + ix.ID
			liveIx[key] = true
			if fp := interactionFingerprint(ix); fp != "" {
				if _, exists := liveByFP[fp]; !exists {
					liveByFP[fp] = ix
				}
			}
		}

		// Migrate tracked interactions whose upstream ID rotated (e.g. antigravity-desktop-<hash>-1 -> -2)
		// for the exact same logical fingerprint so we never false-patch "已处理" and spam duplicate cards.
		// Only migrate loop-eligible interactions (excludes non-desktop permissions where two consecutive
		// approvals for the same command are legitimate).
		initKeys := make([]string, 0, len(initialState.Items))
		for k := range initialState.Items {
			initKeys = append(initKeys, k)
		}
		sort.Strings(initKeys)
		for _, oldKey := range initKeys {
			rec := initialState.Items[oldKey]
			if rec.Kind != "interaction" || rec.PendingExternalPatch || !rec.LoopBreakEligible || strings.TrimSpace(rec.Fingerprint) == "" || liveIx[oldKey] {
				continue
			}
			newIx, ok := liveByFP[rec.Fingerprint]
			if !ok || newIx.ID == rec.QuestionID || !shouldLoopBreakOnFingerprint(newIx) {
				continue
			}
			const loopHint = "⚠️ **检测到重复弹出（已熔断）**：远程拍板未生效并已重新弹出，请直接回到原客户端完成确认；处理后本卡片会自动同步为已处理。"
			migrated, trippedLoop, didMigrate := e.migrateTrackedInteractionOnRotation(oldKey, newIx, loopHint)
			if !didMigrate {
				continue
			}
			if trippedLoop {
				if migrated.CardMsgID != "" {
					faLoop := formatInteractionCardSpec(newIx, true)
					if strings.TrimSpace(faLoop.body) == "" {
						faLoop.body = migrated.Title
					}
					_ = e.commandBot.PatchCard(syncCtx, migrated.CardMsgID, buildInteractionClientHandoffCard(faLoop, newIx, loopHint, e.cfg.PersonaURL, true))
				}
				_ = e.store.AddAudit("global_approval_loop_broken", fmt.Sprintf("检测到同指纹确认项重复弹出，已熔断并降级为客户端处理（kind=%s ref=%s）", safeInteractionKind(newIx.Kind), safeAuditRef(newIx.ID)))
			}
		}

		for _, ix := range ixList {
			if strings.TrimSpace(ix.ID) == "" {
				continue
			}
			// Suppress non-blocking CLI rate-limit/upsell terminal menus so they never spam Lark approval cards.
			if isNoiseScreenInteraction(ix) {
				continue
			}
			key := "ix:" + ix.ID

			if ix.SessionID != "" && activeSessions[ix.SessionID] {
				continue
			}
			if e.isGlobalApprovalTracked(key) {
				// One-shot in-place upgrade for legacy pre-upgrade cards:
				// (A) legacy multi-question/multi-select degraded to client-only -> interactive Card 2.0 form;
				// (B) legacy desktop client-only alert without ClientTarget -> compact ClientHandoffCard with actions.
				e.mu.Lock()
				inFlight := e.resolvingQIDs[ix.ID] || e.resolvingQIDs[key]
				e.mu.Unlock()
				if !inFlight {
					if rec, ok := initialState.Items[key]; ok && !rec.PendingExternalPatch && rec.CardMsgID != "" && rec.RequiresClientClick {
						clientOnlyNow, guidanceNow := interactionClientOnlyGuidance(ix)
						faNow := formatInteractionCardSpec(ix, false)
						targetNow := interactionClientTarget(ix)
						sessionURLNow := interactionSessionURL(e.cfg.PersonaURL, ix)
						isLoopOrQueued := strings.Contains(rec.ClientHint, "已熔断") || strings.Contains(rec.ClientHint, "回答已排队")
						if !clientOnlyNow && !isLoopOrQueued && (faNow.isForm || len(faNow.options) > 0) {
							var upgCard map[string]any
							if faNow.isForm {
								upgCard = cards.ApprovalFormCardWithSpec(cards.ApprovalFormCardSpec{
									Title:       faNow.title,
									Subtitle:    faNow.subtitle,
									Template:    faNow.template,
									Tag:         faNow.tag,
									QuestionID:  ix.ID,
									ContextMeta: faNow.contextMeta,
									Deadline:    faNow.deadline,
									Questions:   faNow.questions,
								})
							} else {
								upgCard = cards.ApprovalCardWithSpec(cards.ApprovalCardSpec{
									Title:       faNow.title,
									Subtitle:    faNow.subtitle,
									Template:    faNow.template,
									Tag:         faNow.tag,
									QuestionID:  ix.ID,
									ContextMeta: faNow.contextMeta,
									Body:        faNow.body,
									Deadline:    faNow.deadline,
									Options:     faNow.options,
								})
							}
							if pErr := e.commandBot.PatchCard(syncCtx, rec.CardMsgID, upgCard); pErr == nil {
								e.globalApprovalsMu.Lock()
								st := e.loadGlobalApprovalsState()
								if cur, exists := st.Items[key]; exists && !cur.PendingExternalPatch {
									cur.Title = faNow.title
									cur.ContextMeta = faNow.contextMeta
									cur.PromptSummary = persistPromptSummary(faNow.body)
									cur.Deadline = faNow.deadline
									cur.Options = optionValues(faNow.options)
									cur.OptionDetails = append([]cards.ApprovalOption(nil), faNow.options...)
									cur.Questions = cloneApprovalQuestions(faNow.questions)
									cur.IsForm = faNow.isForm
									cur.RequiresClientClick = false
									cur.ClientTarget = targetNow
									cur.SessionURL = sessionURLNow
									cur.ClientHint = ""
									st.Items[key] = cur
									e.saveGlobalApprovalsState(st)
								}
								e.globalApprovalsMu.Unlock()
								_ = e.store.AddAudit("global_approval_upgraded", fmt.Sprintf("存量待拍板卡已原地升级为可交互表单/按钮卡（ref=%s）", safeAuditRef(ix.ID)))
							}
						} else if clientOnlyNow && strings.TrimSpace(rec.ClientTarget) == "" {
							upgCard := buildInteractionClientHandoffCard(faNow, ix, guidanceNow, e.cfg.PersonaURL, false)
							if pErr := e.commandBot.PatchCard(syncCtx, rec.CardMsgID, upgCard); pErr == nil {
								e.globalApprovalsMu.Lock()
								st := e.loadGlobalApprovalsState()
								if cur, exists := st.Items[key]; exists && !cur.PendingExternalPatch {
									cur.Title = faNow.title
									cur.ContextMeta = faNow.contextMeta
									cur.PromptSummary = persistPromptSummary(faNow.body)
									cur.ClientTarget = targetNow
									cur.SessionURL = sessionURLNow
									cur.ClientHint = guidanceNow
									st.Items[key] = cur
									e.saveGlobalApprovalsState(st)
								}
								e.globalApprovalsMu.Unlock()
								_ = e.store.AddAudit("global_approval_upgraded", fmt.Sprintf("存量桌面端提醒卡已原地升级为瘦身直达卡（target=%s ref=%s）", targetNow, safeAuditRef(ix.ID)))
							}
						}
					}
				}
				continue
			}
			// Internal worker permissions are usually auto-approved by Persona's supervisor within seconds,
			// so they wait permissionGracePeriod before forwarding to Lark. Assistant/main-chat prompts
			// and explicit owner-approval native tools (e.g. watch_source, schedule_routine, outbound sends)
			// will never be auto-approved and are forwarded immediately.
			if strings.EqualFold(strings.TrimSpace(ix.Kind), "permission") {
				immediate := isImmediatePermissionInteraction(ix, nil)
				if !immediate && strings.TrimSpace(ix.SessionID) != "" {
					immediate = isImmediatePermissionInteraction(ix, loadAssistantSessions())
				}
				if !immediate {
					if createdAt, ok := parseInteractionCreatedAt(ix.CreatedAt); ok && !createdAt.After(now) && now.Sub(createdAt) >= permissionGracePeriod {
						immediate = true
					}
				}
				if !immediate {
					seenPermIDs[ix.ID] = true
					e.mu.Lock()
					if e.permFirstSeen == nil {
						e.permFirstSeen = map[string]time.Time{}
					}
					first, ok := e.permFirstSeen[ix.ID]
					if !ok {
						e.permFirstSeen[ix.ID] = now
						e.mu.Unlock()
						continue
					}
					waited := now.Sub(first)
					e.mu.Unlock()
					if waited < permissionGracePeriod {
						continue
					}
				}
			}

			if !e.tryClaimApprovalSend(key, ix.ID, key) {
				continue
			}
			fp := interactionFingerprint(ix)
			loopEligible := shouldLoopBreakOnFingerprint(ix)
			prevFP, loopBroken := resolvedFingerprintEntry{}, false
			if loopEligible && fp != "" {
				prevFP, loopBroken = e.lookupRecentResolvedFP(fp, ix.ID, now)
			}

			fa := formatInteractionCardSpec(ix, loopBroken)
			if strings.TrimSpace(fa.body) == "" {
				fa.body = "Persona 后台会话正在等待你的确认，请打开 Persona 客户端查看详情。"
			}
			opts := optionValues(fa.options)
			clientOnly, clientGuidance := interactionClientOnlyGuidance(ix)
			if loopBroken {
				clientOnly = true
				opts = nil
				fa.options = nil
				fa.isForm = false
				clientGuidance = "⚠️ **检测到重复弹出（已熔断）**：上次在飞书点选后原客户端未能接收生效，请直接回到对应客户端完成确认；处理后本卡片会自动同步为已处理。"
			}
			requiresClientClick := clientOnly || (!fa.isForm && len(fa.options) == 0)
			if requiresClientClick && strings.TrimSpace(clientGuidance) == "" {
				clientGuidance = "请打开 **Persona 客户端** 处理该终端/表单交互；处理后本卡片会自动同步为已处理。"
			}
			clientTarget := interactionClientTarget(ix)
			sessionURL := interactionSessionURL(e.cfg.PersonaURL, ix)

			var card map[string]any
			if requiresClientClick {
				card = buildInteractionClientHandoffCard(fa, ix, clientGuidance, e.cfg.PersonaURL, loopBroken)
			} else if fa.isForm {
				card = cards.ApprovalFormCardWithSpec(cards.ApprovalFormCardSpec{
					Title:       fa.title,
					Subtitle:    fa.subtitle,
					Template:    fa.template,
					Tag:         fa.tag,
					QuestionID:  ix.ID,
					ContextMeta: fa.contextMeta,
					Deadline:    fa.deadline,
					Questions:   fa.questions,
				})
			} else {
				card = cards.ApprovalCardWithSpec(cards.ApprovalCardSpec{
					Title:       fa.title,
					Subtitle:    fa.subtitle,
					Template:    fa.template,
					Tag:         fa.tag,
					QuestionID:  ix.ID,
					ContextMeta: fa.contextMeta,
					Body:        fa.body,
					Deadline:    fa.deadline,
					Options:     fa.options,
				})
			}

			var msgID string
			var sendErr error
			if loopBroken && prevFP.cardMsgID != "" {
				if pErr := e.commandBot.PatchCard(syncCtx, prevFP.cardMsgID, card); pErr == nil {
					msgID = prevFP.cardMsgID
				} else {
					msgID, sendErr = e.commandBot.SendCard(syncCtx, targetChat, card)
				}
			} else {
				msgID, sendErr = e.commandBot.SendCard(syncCtx, targetChat, card)
			}
			if sendErr != nil {
				e.releaseApprovalClaim(key)
				continue
			}
			taskTitle := strings.TrimSpace(ix.TaskTitle)
			if taskTitle == "" {
				taskTitle = fa.title
			}
			e.commitGlobalApprovalSent(key, globalApprovalRecord{
				Key:                 key,
				Kind:                "interaction",
				QuestionID:          ix.ID,
				Title:               fa.title,
				TaskTitle:           taskTitle,
				ChatID:              targetChat,
				CardMsgID:           msgID,
				ContextMeta:         fa.contextMeta,
				PromptSummary:       persistPromptSummary(fa.body),
				Deadline:            fa.deadline,
				Options:             append([]string(nil), opts...),
				OptionDetails:       append([]cards.ApprovalOption(nil), fa.options...),
				Questions:           cloneApprovalQuestions(fa.questions),
				IsForm:              fa.isForm && !requiresClientClick,
				RequiresClientClick: requiresClientClick,
				ClientTarget:        clientTarget,
				SessionURL:          sessionURL,
				ClientHint:          clientGuidance,
				Fingerprint:         fp,
				LoopBreakEligible:   loopEligible,
				SentAt:              now,
			})
			sent++
			if loopBroken {
				_ = e.store.AddAudit("global_approval_loop_broken", fmt.Sprintf("检测到同指纹确认项回写后重弹，已熔断并降级为客户端处理（kind=%s ref=%s）", safeInteractionKind(ix.Kind), safeAuditRef(ix.ID)))
			} else {
				_ = e.store.AddAudit("global_approval_push", fmt.Sprintf("转发 Persona 后台确认卡到飞书（kind=%s ref=%s）", safeInteractionKind(ix.Kind), safeAuditRef(ix.ID)))
			}
		}
		// Prune stale entries from permFirstSeen so the map stays bounded.
		e.mu.Lock()
		for pid := range e.permFirstSeen {
			if !seenPermIDs[pid] {
				delete(e.permFirstSeen, pid)
			}
		}
		e.mu.Unlock()
	} else {
		e.recordGlobalPollError("ListInteractions", err, now)
	}

	// Fetch tasks once so both task-plan fallback (discovering candidate sessions) and needs_you forwarding share it.
	inspector, hasInspector := e.persona.(GlobalTaskInspector)
	var allTasks []persona.TaskSummary
	if hasInspector {
		var err error
		allTasks, err = inspector.ListTasks(syncCtx)
		taskOK = err == nil
		if err != nil {
			e.recordGlobalPollError("ListTasks", err, now)
		}
	}

	// Shared per-round TaskDetail cache (caches BOTH success and failure outcomes by taskID).
	fetchedTaskDetails := map[string]roundTaskDetailFetch{}

	// 2. Global + per-conversation fallback pending task plans.
	planRes, cachedSessions, hasCachedSessions := e.collectGlobalTaskPlans(
		syncCtx, now, initialState, activeSessions, allTasks, taskOK, inspector, hasInspector, fetchedTaskDetails,
	)
	for _, pl := range planRes.plans {
		planID := pl.ResolvedID()
		if pl.HasUnrecognizedState() {
			e.recordPlanSchemaDiagnostic("syncGlobalPersonaApprovals", pl, now)
			// Keep already-tracked plan cards alive so unrecognized future hub states never falsely clear them.
			if planID != "" {
				livePlan["plan:"+planID] = true
			}
			continue
		}
		if planID == "" || !pl.NeedsStartApproval() {
			continue
		}
		qid := "plan:" + planID
		key := qid
		livePlan[key] = true

		convID := pl.ResolvedConversationID()
		if convID != "" && activeSessions[convID] {
			continue
		}
		if e.isGlobalApprovalTracked(key) {
			if convID != "" {
				e.backfillTrackedPlanConversation(key, convID)
			}
			continue
		}
		if !e.tryClaimApprovalSend(qid, qid, key) {
			continue
		}

		fa := formatTaskPlanCardSpec(pl)
		opts := optionValues(fa.options)
		card := cards.ApprovalCardWithSpec(cards.ApprovalCardSpec{
			Title:       fa.title,
			Subtitle:    fa.subtitle,
			Template:    fa.template,
			Tag:         fa.tag,
			QuestionID:  qid,
			ContextMeta: fa.contextMeta,
			Body:        fa.body,
			Options:     fa.options,
		})
		msgID, sendErr := e.commandBot.SendCard(syncCtx, targetChat, card)
		if sendErr != nil {
			e.releaseApprovalClaim(qid)
			continue
		}
		e.commitGlobalApprovalSent(qid, globalApprovalRecord{
			Key:            key,
			Kind:           "plan",
			QuestionID:     qid,
			Title:          fa.title,
			TaskTitle:      fa.title,
			ChatID:         targetChat,
			CardMsgID:      msgID,
			ConversationID: convID,
			ContextMeta:    fa.contextMeta,
			PromptSummary:  persistPromptSummary(fa.body),
			Options:        opts,
			OptionDetails:  append([]cards.ApprovalOption(nil), fa.options...),
			SentAt:         now,
		})
		sent++
		_ = e.store.AddAudit("global_plan_push", fmt.Sprintf("转发 Persona 待启动计划卡到飞书（ref=%s tasks=%d）", safeAuditRef(planID), len(pl.Tasks)))
	}

	// 3. Global background tasks waiting on owner decision (phase == "needs_you").
	// A partial page can confirm a pending decision, but cannot clear an unseen one.
	if hasInspector {
		for _, t := range allTasks {
			if strings.TrimSpace(t.ID) == "" || t.IsTerminal() || strings.ToLower(strings.TrimSpace(t.Phase)) != "needs_you" {
				continue
			}
			since := ""
			if t.Needs != nil {
				since = strings.TrimSpace(t.Needs.Since)
			}
			if since == "" {
				since = strings.TrimSpace(t.UpdatedAt)
			}
			key := "taskneed:" + t.ID + "@" + since
			liveTaskNeed[key] = true

			if e.isGlobalApprovalTracked(key) {
				continue
			}
			if !e.tryClaimApprovalSend(key, "", key) {
				continue
			}

			rec, card, skip := e.buildTaskNeedCard(syncCtx, inspector, t, targetChat, key, since, now, fetchedTaskDetails, &cachedSessions, &hasCachedSessions)
			if skip {
				e.releaseApprovalClaim(key)
				continue
			}
			msgID, sendErr := e.commandBot.SendCard(syncCtx, targetChat, card)
			if sendErr != nil {
				e.releaseApprovalClaim(key)
				continue
			}
			rec.CardMsgID = msgID
			e.commitGlobalApprovalSent(key, rec)
			sent++
			_ = e.store.AddAudit("global_task_need_push", fmt.Sprintf("转发 Persona 后台待拍板任务到飞书（ref=%s client_click=%v）", safeAuditRef(t.ID), rec.RequiresClientClick))
		}
	}

	// 4. Sync external resolutions (with durable pending-patch retry) & re-remind unanswered cards.
	// Re-snapshot latest state under lock so we never clobber concurrent HandleCardAction mutations.
	ncfg := e.effectiveNotifications()
	remindDur := time.Duration(ncfg.ApprovalRemindMin) * time.Minute
	const remindCooldown = 30 * time.Minute

	latestSnap := e.snapshotGlobalApprovalsState()
	keys := make([]string, 0, len(latestSnap.Items))
	for k := range latestSnap.Items {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		rec := latestSnap.Items[k]

		// Pending external-resolution patch retry: skip liveness/reminders, retry PatchCard until it succeeds.
		if rec.PendingExternalPatch {
			e.retryExternalResolutionPatch(syncCtx, k, rec, now)
			continue
		}

		stillLive := true
		switch rec.Kind {
		case "interaction":
			if ixOK && !liveIx[k] {
				stillLive = false
			}
		case "plan":
			if canClearTrackedPlan(rec, planRes) && !livePlan[k] {
				stillLive = false
			}
		case "task_need":
			if taskOK && !liveTaskNeed[k] {
				stillLive = false
			}
		}

		if !stillLive {
			// Atomically mark PendingExternalPatch=true (or delete immediately if no CardMsgID) BEFORE PatchCard
			// so a timeout/transient PatchCard error is durably retried and buttons can never re-write to Persona.
			var patchRec globalApprovalRecord
			shouldPatch := false

			e.globalApprovalsMu.Lock()
			st := e.loadGlobalApprovalsState()
			curRec, stillPresent := st.Items[k]
			if stillPresent {
				e.mu.Lock()
				inFlightResolve := e.resolvingQIDs[curRec.QuestionID] || e.resolvingQIDs[k]
				if !inFlightResolve {
					if e.recentlyResolved == nil {
						e.recentlyResolved = map[string]time.Time{}
					}
					e.pruneRecentlyResolvedLocked(now)
					e.recentlyResolved[k] = now
					if curRec.QuestionID != "" && (!strings.HasPrefix(curRec.QuestionID, "taskask:") || strings.Contains(curRec.QuestionID, "@")) {
						e.recentlyResolved[curRec.QuestionID] = now
					}
				}
				e.mu.Unlock()
				if !inFlightResolve {
					if curRec.CardMsgID == "" {
						delete(st.Items, k)
						e.saveGlobalApprovalsState(st)
					} else {
						curRec.PendingExternalPatch = true
						st.Items[k] = curRec
						e.saveGlobalApprovalsState(st)
						patchRec = curRec
						shouldPatch = true
					}
				}
			}
			e.globalApprovalsMu.Unlock()

			if shouldPatch {
				e.retryExternalResolutionPatch(syncCtx, k, patchRec, now)
			}
			continue
		}

		if remindDur > 0 && !rec.SentAt.IsZero() {
			waited := now.Sub(rec.SentAt)
			if waited >= remindDur && (rec.LastRemindedAt.IsZero() || now.Sub(rec.LastRemindedAt) >= remindCooldown) {
				// Re-verify record still exists & isn't resolving/pending-patch before persisting LastRemindedAt.
				// Always migrate ChatID to the verified private P2P targetChat (never reuse legacy group ChatID).
				var remindRec globalApprovalRecord
				shouldRemind := false
				e.globalApprovalsMu.Lock()
				st := e.loadGlobalApprovalsState()
				if curRec, ok := st.Items[k]; ok && !curRec.PendingExternalPatch {
					e.mu.Lock()
					inFlightResolve := e.resolvingQIDs[curRec.QuestionID] || e.resolvingQIDs[k]
					e.mu.Unlock()
					if !inFlightResolve && (curRec.LastRemindedAt.IsZero() || now.Sub(curRec.LastRemindedAt) >= remindCooldown) {
						curRec.LastRemindedAt = now
						curRec.ChatID = targetChat
						st.Items[k] = curRec
						e.saveGlobalApprovalsState(st)
						remindRec = curRec
						shouldRemind = true
					}
				}
				e.globalApprovalsMu.Unlock()

				if !shouldRemind {
					continue
				}
				// Strictly route all global approval reminders to verified owner P2P targetChat.
				// Hash key in idempotency token so outbox_sent audits never record raw upstream IDs.
				chat := targetChat
				remindIdemKey := fmt.Sprintf("remind:global-approval:%s:%d", safeAuditRef(k), now.Unix()/1800)
				if remindRec.RequiresClientClick || (!remindRec.IsForm && len(remindRec.Options) == 0) {
					clientHint := strings.TrimSpace(remindRec.ClientHint)
					if clientHint == "" {
						clientHint = "该项涉及权限解锁，请打开 **Persona 客户端** 在对应待办卡片上直接点选确认按钮。"
						if remindRec.Kind == "interaction" {
							clientHint = "该项需在原客户端处理，请切回对应客户端完成确认。"
						}
					}
					target := NormalizeClientTarget(remindRec.ClientTarget)
					if target == "" {
						target = "persona"
					}
					card := cards.ClientHandoffCardWithSpec(cards.ClientHandoffCardSpec{
						Title:           "待拍板催办 · " + remindRec.Title,
						Subtitle:        fmt.Sprintf("已等待 %s · 请回%s确认", fmtDurSimple(waited), ClientTargetDisplayName(target)),
						Template:        "orange",
						Tag:             &cards.HeaderTag{Text: "催办 · 回客户端", Color: "orange"},
						QuestionID:      remindRec.QuestionID,
						ContextMeta:     remindRec.ContextMeta,
						Preview:         fmt.Sprintf("任务「%s」已等你确认 **%s**。", remindRec.TaskTitle, fmtDurSimple(waited)),
						DetailBody:      remindRec.PromptSummary,
						ReasonNotice:    clientHint,
						FocusClient:     target,
						FocusButtonText: focusButtonLabelForClient(target),
						SessionURL:      remindRec.SessionURL,
						URLButtonText:   "打开 Persona 会话页",
					})
					e.sendCardDurable(syncCtx, chat, remindIdemKey, card)
				} else {
					card := cards.ApprovalReminderCardWithSpec(cards.ApprovalReminderSpec{
						Title:         remindRec.Title,
						QuestionID:    remindRec.QuestionID,
						TaskTitle:     remindRec.TaskTitle,
						ContextMeta:   remindRec.ContextMeta,
						PromptSummary: remindRec.PromptSummary,
						Waited:        waited,
						Options:       resolveStructuredOptions(remindRec.OptionDetails, remindRec.Options),
						QuestionCount: len(remindRec.Questions),
						IsForm:        remindRec.IsForm,
					})
					e.sendCardDurable(syncCtx, chat, remindIdemKey, card)
				}
				sent++
			}
		}
	}

	return sent
}
