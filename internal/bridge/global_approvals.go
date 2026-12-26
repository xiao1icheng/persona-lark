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

	// 1. Global pending interactions (ask_user / plan / long-stuck permission).
	if ixList, err := e.persona.ListInteractions(syncCtx); err == nil {
		ixOK = true
		seenPermIDs := map[string]bool{}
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
					title, prompt, _, _ := formatInteractionPromptWithMode(newIx, true)
					if strings.TrimSpace(prompt) == "" {
						prompt = migrated.Title
					}
					lines := []string{prompt, "", loopHint}
					if base := strings.TrimRight(strings.TrimSpace(e.cfg.PersonaURL), "/"); base != "" && newIx.MachineID != "" && newIx.SessionID != "" {
						lines = append(lines, fmt.Sprintf("直达路径：`%s/s/%s/%s`", base, newIx.MachineID, newIx.SessionID))
					}
					_ = e.commandBot.PatchCard(syncCtx, migrated.CardMsgID, cards.TaskAlertCard(title+" · 请回原客户端确认", "warn", lines, ""))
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
				continue
			}
			// Internal worker permissions are usually auto-approved by Persona's supervisor within seconds.
			// Wait a short grace period before forwarding raw permission prompts to Lark to avoid noise storms.
			if ix.Kind == "permission" {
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

			if !e.tryClaimApprovalSend(key, ix.ID, key) {
				continue
			}
			fp := interactionFingerprint(ix)
			loopEligible := shouldLoopBreakOnFingerprint(ix)
			prevFP, loopBroken := resolvedFingerprintEntry{}, false
			if loopEligible && fp != "" {
				prevFP, loopBroken = e.lookupRecentResolvedFP(fp, ix.ID, now)
			}

			title, prompt, _, opts := formatInteractionPromptWithMode(ix, loopBroken)
			if strings.TrimSpace(prompt) == "" {
				prompt = "Persona 后台会话正在等待你的确认，请打开 Persona 客户端查看详情。"
			}
			clientOnly, clientGuidance := interactionClientOnlyGuidance(ix)
			if loopBroken {
				clientOnly = true
				opts = nil
				clientGuidance = "⚠️ **检测到重复弹出（已熔断）**：上次在飞书点选后原客户端未能接收生效，请直接回到对应客户端完成确认；处理后本卡片会自动同步为已处理。"
			}
			requiresClientClick := clientOnly || len(opts) == 0
			if requiresClientClick && strings.TrimSpace(clientGuidance) == "" {
				clientGuidance = "请打开 **Persona 客户端** 处理该终端/表单交互；处理后本卡片会自动同步为已处理。"
			}

			var card map[string]any
			if requiresClientClick {
				cardTitle := title
				if loopBroken && !strings.Contains(cardTitle, "请回原客户端") {
					cardTitle = title + " · 请回原客户端确认"
				}
				lines := []string{prompt, "", clientGuidance}
				if base := strings.TrimRight(strings.TrimSpace(e.cfg.PersonaURL), "/"); base != "" && ix.MachineID != "" && ix.SessionID != "" {
					lines = append(lines, fmt.Sprintf("直达路径：`%s/s/%s/%s`", base, ix.MachineID, ix.SessionID))
				}
				card = cards.TaskAlertCard(cardTitle, "warn", lines, "")
			} else {
				card = cards.ApprovalCard(title, "orange", ix.ID, prompt, opts)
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
				taskTitle = title
			}
			e.commitGlobalApprovalSent(key, globalApprovalRecord{
				Key:                 key,
				Kind:                "interaction",
				QuestionID:          ix.ID,
				Title:               title,
				TaskTitle:           taskTitle,
				ChatID:              targetChat,
				CardMsgID:           msgID,
				Options:             append([]string(nil), opts...),
				RequiresClientClick: requiresClientClick,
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
		if tasks, err := inspector.ListTasks(syncCtx); err == nil {
			taskOK = true
			allTasks = tasks
		} else {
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

		title, prompt := formatTaskPlanPrompt(pl)
		opts := []string{"确认启动（推荐）", "暂不启动"}
		card := cards.ApprovalCard(title, "turquoise", qid, prompt, opts)
		msgID, sendErr := e.commandBot.SendCard(syncCtx, targetChat, card)
		if sendErr != nil {
			e.releaseApprovalClaim(qid)
			continue
		}
		e.commitGlobalApprovalSent(qid, globalApprovalRecord{
			Key:            key,
			Kind:           "plan",
			QuestionID:     qid,
			Title:          title,
			TaskTitle:      title,
			ChatID:         targetChat,
			CardMsgID:      msgID,
			ConversationID: convID,
			Options:        opts,
			SentAt:         now,
		})
		sent++
		_ = e.store.AddAudit("global_plan_push", fmt.Sprintf("转发 Persona 待启动计划卡到飞书（ref=%s tasks=%d）", safeAuditRef(planID), len(pl.Tasks)))
	}

	// 3. Global background tasks waiting on owner decision (phase == "needs_you").
	if hasInspector && taskOK {
		for _, t := range allTasks {
			if strings.TrimSpace(t.ID) == "" || strings.ToLower(strings.TrimSpace(t.Phase)) != "needs_you" {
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
	ncfg := e.cfg.EffectiveNotifications()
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
				if remindRec.RequiresClientClick || len(remindRec.Options) == 0 {
					clientHint := strings.TrimSpace(remindRec.ClientHint)
					if clientHint == "" {
						clientHint = "该项涉及权限解锁，请打开 **Persona 客户端** 在对应待办卡片上直接点选确认按钮。"
						if remindRec.Kind == "interaction" {
							clientHint = "该项需在 **Persona 客户端** 处理，请打开 Persona 客户端完成确认。"
						}
					}
					lines := []string{
						fmt.Sprintf("**任务**：%s", remindRec.TaskTitle),
						fmt.Sprintf("**等待时长**：已等你拍板 **%s**。", fmtDurSimple(waited)),
						clientHint,
					}
					card := cards.TaskAlertCard("待拍板催办 · "+remindRec.Title, "warn", lines, "")
					e.sendCardDurable(syncCtx, chat, remindIdemKey, card)
				} else {
					card := cards.ApprovalReminderCard(remindRec.Title, remindRec.QuestionID, remindRec.TaskTitle, waited, remindRec.Options)
					e.sendCardDurable(syncCtx, chat, remindIdemKey, card)
				}
				sent++
			}
		}
	}

	return sent
}
