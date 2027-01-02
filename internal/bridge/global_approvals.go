// Author: xiaolicheng
package bridge

import (
	"context"
	"errors"
	"fmt"
	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"reflect"
	"sort"
	"strings"
	"time"
)

// syncGlobalPersonaApprovals polls Persona Hub globally for pending interactions, pending task plans,
// and background tasks in phase == "needs_you" across ALL sessions (including detached/supervisor threads
// whose original Lark turn already finished). Upstream reads run outside globalApprovalsMu. Task submissions
// serialize their final permission check and write with revocations.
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
	// Flush any pending in-memory auto_queued receipts whose previous store write failed.
	e.flushPendingAutoQueuedPersist(syncCtx)

	targetChat := e.resolveGlobalApprovalTargetChat()

	activeTasks := e.store.ListActiveTasks()
	activeSessions := map[string]bool{}
	for _, rec := range activeTasks {
		if (rec.Status == "running" || rec.Status == "waiting") && strings.TrimSpace(rec.PersonaSessionID) != "" {
			activeSessions[strings.TrimSpace(rec.PersonaSessionID)] = true
		}
	}

	initialState, readErr := e.approvals(nil)
	if readErr != nil {
		return 0
	}
	needsPreLoopLiveness := false
	if len(initialState.Terminal) >= maxApprovalTerminals {
		hasUnmarkedIx := false
		for k, term := range initialState.Terminal {
			if strings.HasPrefix(k, "ix:") && !term.SeenLive {
				hasUnmarkedIx = true
				break
			}
		}
		if hasUnmarkedIx {
			for _, r := range initialState.Items {
				activeGroupQueued := r.AutoQueuedOrigin && r.AlreadySubmitted && r.ConversationID != "" && activeSessions[r.ConversationID]
				if r.CardMsgID == "" || r.isReadOnlyLiveConflict() || activeGroupQueued || r.ChatID != "" && (r.ChatID == targetChat || targetChat == "" && !e.isKnownGroupChat(r.ChatID)) {
					continue
				}
				if r.PendingExternalPatch && ((r.Kind == "interaction" && (r.blocked() || r.AlreadySubmitted || r.AutoQueuedOrigin || r.AutoQueuedPreexisting)) || (r.Kind == "plan" && (r.DegradeReason == "retry_pending" || r.blocked()))) {
					needsPreLoopLiveness = true
					break
				}
			}
		}
	}
	if needsPreLoopLiveness {
		e.preSyncTerminalLiveness(syncCtx, now)
		if refreshed, rErr := e.approvals(nil); rErr == nil {
			initialState = refreshed
		}
	}
	sent := 0
	for k, r := range initialState.Items {
		activeGroupQueued := r.AutoQueuedOrigin && r.AlreadySubmitted && r.ConversationID != "" && activeSessions[r.ConversationID]
		if r.CardMsgID == "" || r.isReadOnlyLiveConflict() || activeGroupQueued || r.ChatID != "" && (r.ChatID == targetChat || targetChat == "" && !e.isKnownGroupChat(r.ChatID)) {
			continue
		}
		if r.PendingExternalPatch && ((r.Kind == "interaction" && (r.blocked() || r.AlreadySubmitted || r.AutoQueuedOrigin || r.AutoQueuedPreexisting)) || (r.Kind == "plan" && (r.DegradeReason == "retry_pending" || r.blocked()))) {
			resErr := persona.ErrInteractionAlreadyHandled
			if r.Kind == "plan" {
				resErr = persona.ErrPlanAlreadyHandled
			}
			if e.finishApproval(r.QuestionID, r.CardMsgID, &r, resErr, now) != nil {
				return 0
			}
			if initialState.Terminal == nil {
				initialState.Terminal = map[string]approvalTerminal{}
			}
			initialState.Terminal[k] = approvalTerminal{At: now.Unix(), CardRef: safeAuditRef(r.CardMsgID)}
			delete(initialState.AutoQueued, k)
		} else if r.AutoQueuedPreexisting || (r.AutoQueuedOrigin && r.AlreadySubmitted) {
			retiredQ, wroteQ, retErr := e.retireAutoQueuedItem(r, false)
			if retErr != nil {
				return 0
			}
			if wroteQ {
				if initialState.AutoQueued == nil {
					initialState.AutoQueued = map[string]autoQueuedApproval{}
				}
				initialState.AutoQueued[k] = retiredQ
			}
		} else if e.swapApproval(r, nil) != nil {
			return 0
		}
		delete(initialState.Items, k)
		e.invalidateCard(syncCtx, r.CardMsgID)
	}

	canPushNewCards := targetChat != ""
	hasReadOnlyGroupConflicts := false
	hasReadOnlyGroupPlanConflicts := false
	hasAutoQueued := len(initialState.AutoQueued) > 0
	for _, r := range initialState.Items {
		if r.isReadOnlyLiveConflict() {
			hasReadOnlyGroupConflicts = true
			if r.Kind == "plan" && !r.PendingExternalPatch {
				hasReadOnlyGroupPlanConflicts = true
			}
		}
		if r.AutoQueuedOrigin && r.AlreadySubmitted {
			hasAutoQueued = true
		}
	}
	if !canPushNewCards && !hasReadOnlyGroupConflicts && !hasAutoQueued {
		return 0
	}
	// Track which keys are still live per source so we only clear resolved records when that source succeeded.
	liveIx := map[string]bool{}
	liveQueued := map[string]bool{}
	livePlan := map[string]bool{}
	ixOK, taskOK := false, false

	// 1. Global pending interactions (ask_user / plan / permission).
	ixList, err := e.persona.ListInteractions(syncCtx)
	if err == nil {
		ixOK = true
		seenPermIDs := map[string]bool{}
		seenAutoIDs := map[string]bool{}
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
			if isQueued(ix) {
				liveQueued[key] = true
			}
			if _, closed := initialState.Terminal[key]; closed {
				continue
			}
			if q, queued := initialState.AutoQueued[key]; queued && (q.Preexisting || (!q.Fallback && !q.expired(now))) {
				continue
			}
			if fp := interactionFingerprint(ix); fp != "" {
				if _, exists := liveByFP[fp]; !exists {
					liveByFP[fp] = ix
				}
			}
		}

		// Mark still-live interaction Terminal entries as SeenLive BEFORE any
		// auto-approve or closure write in this tick can trigger Terminal trimming.
		if len(initialState.Terminal) > 0 {
			e.syncTerminalLiveness(initialState.Terminal, liveIx, true, nil, false, now)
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
			delete(initialState.Items, oldKey)
			initialState.Items[migrated.Key] = migrated
			if trippedLoop {
				if migrated.CardMsgID != "" && canPushNewCards && e.currentApproval(migrated, targetChat) {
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
			seenAutoIDs[ix.ID] = true
			// Suppress non-blocking CLI rate-limit/upsell terminal menus so they never spam Lark approval cards.
			if isNoiseScreenInteraction(ix) {
				continue
			}
			key := "ix:" + ix.ID

			if _, closed := initialState.Terminal[key]; closed {
				continue
			}
			if q, queued := initialState.AutoQueued[key]; queued && (q.Preexisting || (!q.Fallback && !q.expired(now))) {
				continue
			}
			if r, ok := initialState.Items[key]; ok && !r.PendingExternalPatch {
				if r.blocked() {
					continue
				}
				if r.AlreadySubmitted {
					if r.AutoQueuedOrigin && !isQueued(ix) {
						if ix.SessionID != "" && activeSessions[ix.SessionID] {
							continue
						}
						outRes := e.tryAutoApproveOutbound(syncCtx, ix, now)
						if outRes == autoApproveResolved || outRes == autoApproveConflict || outRes == autoApproveRetryLater {
							continue
						}
						permRes := e.tryAutoApprovePermission(syncCtx, ix, now)
						if permRes == autoApproveResolved || permRes == autoApproveConflict || permRes == autoApproveRetryLater {
							continue
						}
						if !canPushNewCards {
							continue
						}
						if outRes == autoApproveNotMatched && permRes == autoApproveNotMatched && !r.SubmittedAt.IsZero() && now.Sub(r.SubmittedAt) < approvalWait {
							continue
						}
						if e.promoteAutoQueuedCardToManual(syncCtx, r, ix, targetChat, now) {
							continue
						}
						delete(initialState.Items, key)
					} else {
						if ix.ExpiresAt != "" && r.ExpiresAt != ix.ExpiresAt {
							r.ExpiresAt = ix.ExpiresAt
							e.refreshDecision(syncCtx, initialState.Items[key], r)
						}
						continue
					}
				} else if isQueued(ix) {
					e.queueResult(syncCtx, ix.ID, r.CardMsgID, r.Title, queuedAnswer{error: persona.ErrInteractionQueued, expires: ix.ExpiresAt})
					continue
				}
			}
			if !canPushNewCards {
				continue
			}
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
					clientOnlyNow, guidanceNow := interactionClientOnlyGuidance(ix)
					if rec, ok := initialState.Items[key]; ok && !rec.PendingExternalPatch && rec.CardMsgID != "" && (rec.RequiresClientClick || clientOnlyNow) && e.currentApproval(rec, targetChat) {
						faNow := formatInteractionCardSpec(ix, false)
						targetNow := interactionClientTarget(ix)
						sessionURLNow := interactionSessionURL(e.cfg.PersonaURL, ix)
						isLoopOrQueued := rec.DegradeReason == "loop_breaker" || rec.AlreadySubmitted || strings.Contains(rec.ClientHint, "已熔断") || strings.Contains(rec.ClientHint, "回答已排队")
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
								if cur, exists := st.Items[key]; exists && !cur.PendingExternalPatch && !cur.AlreadySubmitted {
									cur.Title = faNow.title
									cur.ContextMeta = faNow.contextMeta
									cur.PromptSummary = persistPromptSummary(faNow.body)
									cur.Deadline = faNow.deadline
									cur.Options = optionValues(faNow.options)
									cur.OptionDetails = append([]cards.ApprovalOption(nil), faNow.options...)
									cur.Questions = cloneApprovalQuestions(faNow.questions)
									cur.IsForm = faNow.isForm
									cur.RequiresClientClick = false
									cur.DegradeReason = ""
									cur.ClientTarget = targetNow
									cur.SessionURL = sessionURLNow
									cur.ClientHint = ""
									_ = e.swapApproval(rec, &cur)
								}
								e.globalApprovalsMu.Unlock()
								_ = e.store.AddAudit("global_approval_upgraded", fmt.Sprintf("存量待拍板卡已原地升级为可交互表单/按钮卡（ref=%s）", safeAuditRef(ix.ID)))
							}
						} else if clientOnlyNow && !isLoopOrQueued && (rec.DegradeReason != "desktop_native" || rec.ClientTarget != targetNow) {
							upgCard := buildInteractionClientHandoffCard(faNow, ix, guidanceNow, e.cfg.PersonaURL, false)
							if pErr := e.commandBot.PatchCard(syncCtx, rec.CardMsgID, upgCard); pErr == nil {
								e.globalApprovalsMu.Lock()
								st := e.loadGlobalApprovalsState()
								if cur, exists := st.Items[key]; exists && !cur.PendingExternalPatch && !cur.AlreadySubmitted {
									cur.Title = faNow.title
									cur.ContextMeta = faNow.contextMeta
									cur.PromptSummary = persistPromptSummary(faNow.body)
									cur.ClientTarget = targetNow
									cur.SessionURL = sessionURLNow
									cur.RequiresClientClick, cur.IsForm = true, false
									cur.Options, cur.OptionDetails, cur.Questions = nil, nil, nil
									cur.ClientHint = guidanceNow
									cur.DegradeReason = "desktop_native"
									_ = e.swapApproval(rec, &cur)
								}
								e.globalApprovalsMu.Unlock()
								_ = e.store.AddAudit("global_approval_upgraded", fmt.Sprintf("存量桌面端提醒卡已原地升级为瘦身直达卡（target=%s ref=%s）", targetNow, safeAuditRef(ix.ID)))
							}
						}
					}
				}
				continue
			}
			// Auto-approve explicitly whitelisted outbound sends (e.g. production alert group)
			// before sending a Lark confirmation card to the owner.
			switch e.tryAutoApproveOutbound(syncCtx, ix, now) {
			case autoApproveResolved, autoApproveConflict, autoApproveRetryLater:
				continue
			}
			// Auto-approve eligible non-outward local tool permissions (e.g. Bash / Codex sandbox escalations)
			// before waiting on grace periods or sending a Lark "操作审批" card.
			switch e.tryAutoApprovePermission(syncCtx, ix, now) {
			case autoApproveResolved, autoApproveConflict, autoApproveRetryLater:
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

			if !e.tryClaimApprovalSendAt(now, key, ix.ID, key) {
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
				clientGuidance = reasonNotice("missing_options")
			}
			clientTarget := interactionClientTarget(ix)
			sessionURL := interactionSessionURL(e.cfg.PersonaURL, ix)

			var card map[string]any
			reason := ""
			var submittedAt time.Time
			timedOut := false
			autoQueuedOrigin := false
			autoQueuedProbes := 0
			if isQueued(ix) {
				requiresClientClick = true
				submittedAt = now
				waitRec := globalApprovalRecord{Title: fa.title, AlreadySubmitted: true, SubmittedAt: submittedAt}
				q, queued := initialState.AutoQueued[key]
				if freshSt, fErr := e.approvals(nil); fErr == nil {
					if fq, ok := freshSt.AutoQueued[key]; ok {
						q, queued = fq, true
					}
				}
				if queued && q.Preexisting {
					e.releaseApprovalClaim(key)
					continue
				}
				if queued && !q.Preexisting {
					autoQueuedOrigin = true
					autoQueuedProbes = q.Probes
					if !q.QueuedAt.IsZero() {
						submittedAt = q.QueuedAt
						waitRec.SubmittedAt = submittedAt
					}
					if q.expired(now) {
						waitRec.timeout()
						timedOut = waitRec.TimedOut
						reason = waitRec.DegradeReason
					}
				}
				card = waitRec.waitingCard()
			} else if requiresClientClick {
				reason = "missing_options"
				if clientOnly {
					reason = "desktop_native"
				}
				if loopBroken {
					reason = "loop_breaker"
				}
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
			if loopBroken && prevFP.chatID == targetChat && prevFP.cardMsgID != "" {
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
			if err := e.finishSend(syncCtx, key, globalApprovalRecord{
				Key:                 key,
				Kind:                "interaction",
				QuestionID:          ix.ID,
				Title:               fa.title,
				TaskTitle:           taskTitle,
				ChatID:              targetChat,
				CardMsgID:           msgID,
				ConversationID:      strings.TrimSpace(ix.SessionID),
				ContextMeta:         fa.contextMeta,
				PromptSummary:       persistPromptSummary(fa.body),
				Deadline:            fa.deadline,
				Options:             append([]string(nil), opts...),
				OptionDetails:       append([]cards.ApprovalOption(nil), fa.options...),
				Questions:           cloneApprovalQuestions(fa.questions),
				IsForm:              fa.isForm && !requiresClientClick,
				RequiresClientClick: requiresClientClick,
				DegradeReason:       reason,
				AlreadySubmitted:    isQueued(ix),
				AutoQueuedOrigin:    autoQueuedOrigin,
				AutoQueuedProbes:    autoQueuedProbes,
				SubmittedAt:         submittedAt,
				TimedOut:            timedOut,
				ExpiresAt:           ix.ExpiresAt,
				ClientTarget:        clientTarget,
				SessionURL:          sessionURL,
				ClientHint:          clientGuidance,
				Fingerprint:         fp,
				LoopBreakEligible:   loopEligible,
				SentAt:              now,
			}); err != nil {
				continue
			}
			sent++
			if loopBroken {
				_ = e.store.AddAudit("global_approval_loop_broken", fmt.Sprintf("检测到同指纹确认项回写后重弹，已熔断并降级为客户端处理（kind=%s ref=%s）", safeInteractionKind(ix.Kind), safeAuditRef(ix.ID)))
			} else {
				_ = e.store.AddAudit("global_approval_push", fmt.Sprintf("转发 Persona 后台确认卡到飞书（kind=%s ref=%s）", safeInteractionKind(ix.Kind), safeAuditRef(ix.ID)))
			}
		}
		// Prune stale entries from permFirstSeen and autoApproveFailures so maps stay bounded.
		e.mu.Lock()
		for pid := range e.permFirstSeen {
			if !seenPermIDs[pid] {
				delete(e.permFirstSeen, pid)
			}
		}
		e.mu.Unlock()
		e.pruneAutoApproveFailures(seenAutoIDs)
		e.pruneAutoApprovePermFailures(seenAutoIDs)
	} else {
		e.recordGlobalPollError("ListInteractions", err, now)
	}

	// Fetch tasks once so both task-plan fallback (discovering candidate sessions) and needs_you forwarding share it.
	inspector, hasInspector := e.persona.(GlobalTaskInspector)
	var allTasks []persona.TaskSummary
	if hasInspector && (canPushNewCards || hasReadOnlyGroupPlanConflicts) {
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
	var planRes planPollResult
	if canPushNewCards || hasReadOnlyGroupPlanConflicts {
		planRes = e.collectGlobalTaskPlans(
			syncCtx, now, initialState, activeSessions, allTasks, taskOK, inspector, hasInspector, fetchedTaskDetails,
		)
	}
	seenAutoPlanIDs := map[string]bool{}
	explicitTerminalPlan := map[string]bool{}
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
		if planID == "" {
			continue
		}
		qid := "plan:" + planID
		key := qid
		convID := pl.ResolvedConversationID()
		if convID != "" && e.isGlobalApprovalTracked(key) {
			e.backfillTrackedPlanConversation(key, convID)
			if initRec, ok := initialState.Items[key]; ok && initRec.ConversationID == "" {
				initRec.ConversationID = convID
				initialState.Items[key] = initRec
			}
		}
		if !pl.NeedsStartApproval() {
			if pl.IsClosed() || pl.IsCompleted() || pl.HasStartedOrTerminalEvidence() {
				explicitTerminalPlan[key] = true
			}
			continue
		}
		seenAutoPlanIDs[planID] = true
		livePlan[key] = true
		if !canPushNewCards {
			continue
		}
		if _, closed := initialState.Terminal[key]; closed {
			continue
		}

		if convID != "" && activeSessions[convID] {
			continue
		}
		if e.isGlobalApprovalTracked(key) {
			continue
		}
		switch e.tryAutoApproveTaskPlan(syncCtx, pl, now) {
		case autoApproveResolved, autoApproveConflict, autoApproveRetryLater:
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
		if err := e.finishSend(syncCtx, qid, globalApprovalRecord{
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
		}); err != nil {
			continue
		}
		sent++
		_ = e.store.AddAudit("global_plan_push", fmt.Sprintf("转发 Persona 待启动计划卡到飞书（ref=%s tasks=%d）", safeAuditRef(planID), len(pl.Tasks)))
	}
	if planRes.globalMultiConv || planRes.fallbackComplete {
		e.pruneAutoApprovePlanFailures(seenAutoPlanIDs)
	}

	// Retire auto-queued receipts once a complete interaction snapshot confirms
	// the interaction disappeared from the Hub, recording terminal closure so a
	// later stale snapshot cannot resurrect it.
	if ixOK && len(initialState.AutoQueued) > 0 {
		e.retireAbsentAutoQueued(initialState.AutoQueued, liveIx, now)
	}

	// Retain terminal plan IDs while Hub still advertises them (interaction
	// liveness was already marked right after ListInteractions before any writes).
	e.syncTerminalLiveness(initialState.Terminal, nil, false, livePlan, planRes.globalMultiConv || planRes.fallbackComplete, now)

	// 3. Task decisions need complete task and interaction snapshots.
	if canPushNewCards {
		sent += e.syncTaskDecisions(syncCtx, now, targetChat, allTasks, ixList, taskOK, ixOK, initialState, fetchedTaskDetails)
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
		activeGroupQueued := rec.AutoQueuedOrigin && rec.AlreadySubmitted && rec.ConversationID != "" && activeSessions[rec.ConversationID]
		pendingTerminalClosure := rec.PendingExternalPatch && (rec.AutoQueuedOrigin || rec.AlreadySubmitted || rec.AutoQueuedPreexisting)
		if !canPushNewCards && !rec.isReadOnlyLiveConflict() && !activeGroupQueued && !pendingTerminalClosure {
			continue
		}
		if rec.CardMsgID != "" && rec.ChatID != targetChat && !rec.isReadOnlyLiveConflict() && !activeGroupQueued && !pendingTerminalClosure {
			continue
		}

		// Pending external-resolution patch retry: skip liveness/reminders, retry PatchCard until it succeeds.
		if rec.PendingExternalPatch {
			e.retryExternalResolutionPatch(syncCtx, k, rec, now)
			continue
		}

		stillLive := true
		switch rec.Kind {
		case "interaction":
			if rec.AlreadySubmitted && (!ixOK || liveIx[k]) {
				if rec.AutoQueuedOrigin && ixOK && !liveQueued[k] {
					continue
				}
				e.watchQueue(syncCtx, rec, now)
				continue
			}
			if ixOK && !liveIx[k] {
				stillLive = false
			}
		case "plan":
			if (canClearTrackedPlan(rec, planRes) || explicitTerminalPlan[k]) && !livePlan[k] {
				stillLive = false
			}
		case "task_need":
			if !ixOK || !taskOK {
				continue
			}
		}

		if !stillLive {
			// Only retire records that already existed unchanged before this poll
			// fetched its upstream snapshot; never let a stale empty snapshot kill
			// a concurrent live-conflict record created mid-poll.
			initRec, existedBeforePoll := initialState.Items[k]
			if !existedBeforePoll || !approvalUnchangedForExternalClose(initRec, rec) {
				continue
			}
			// Atomically mark PendingExternalPatch=true (or delete immediately if no CardMsgID) BEFORE PatchCard
			// so a timeout/transient PatchCard error is durably retried and buttons can never re-write to Persona.
			var patchRec globalApprovalRecord
			shouldPatch := false

			e.globalApprovalsMu.Lock()
			st := e.loadGlobalApprovalsState()
			curRec, stillPresent := st.Items[k]
			if stillPresent && curRec.CardMsgID == rec.CardMsgID && approvalUnchangedForExternalClose(initRec, curRec) {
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
						_, _ = e.approvals(func(st *globalApprovalsState) error {
							cur, ok := st.Items[k]
							if !ok || !reflect.DeepEqual(cur, curRec) {
								return errApprovalChanged
							}
							delete(st.Items, k)
							delete(st.AutoQueued, k)
							needsTerminal := (cur.Kind == "interaction" && (cur.blocked() || cur.AlreadySubmitted || cur.AutoQueuedOrigin || cur.AutoQueuedPreexisting)) ||
								(cur.Kind == "plan" && (cur.DegradeReason == "retry_pending" || cur.blocked()))
							if needsTerminal {
								if st.Terminal == nil {
									st.Terminal = make(map[string]approvalTerminal)
								}
								st.Terminal[k] = approvalTerminal{At: now.Unix()}
							}
							return nil
						})
					} else {
						prevRec := curRec
						curRec.PendingExternalPatch = true
						curRec.ConflictNoticePending = false
						curRec.ConflictNotice = ""
						curRec.SupervisorTargetVerified = false
						curRec.Void = curRec.Kind == "interaction" && expiredApproval(curRec, now)
						shouldPatch = e.swapApproval(prevRec, &curRec) == nil
						patchRec = curRec
					}
				}
			}
			e.globalApprovalsMu.Unlock()

			if shouldPatch {
				e.retryExternalResolutionPatch(syncCtx, k, patchRec, now)
			}
			continue
		}

		if rec.isReadOnlyLiveConflict() && rec.ConflictNoticePending && !rec.PendingExternalPatch && rec.CardMsgID != "" {
			e.retryPersistedConflictNoticePatch(syncCtx, rec, now)
			continue
		}

		if !canPushNewCards || rec.AlreadySubmitted || rec.blocked() || rec.DegradeReason == "retry_pending" || rec.DegradeReason == "live_interaction" || rec.Kind == "interaction" && !ixOK {
			continue
		}
		if remindDur > 0 && !rec.SentAt.IsZero() {
			waited := now.Sub(rec.SentAt)
			if waited >= remindDur && (rec.LastRemindedAt.IsZero() || now.Sub(rec.LastRemindedAt) >= remindCooldown) {
				// Re-verify record still exists & isn't resolving/pending-patch before persisting LastRemindedAt.
				// Never relabel a legacy message as a verified DM.
				var remindRec globalApprovalRecord
				shouldRemind := false
				e.globalApprovalsMu.Lock()
				st := e.loadGlobalApprovalsState()
				if curRec, ok := st.Items[k]; ok && !curRec.PendingExternalPatch && !curRec.AlreadySubmitted {
					e.mu.Lock()
					inFlightResolve := e.resolvingQIDs[curRec.QuestionID] || e.resolvingQIDs[k]
					e.mu.Unlock()
					if !inFlightResolve && (curRec.LastRemindedAt.IsZero() || now.Sub(curRec.LastRemindedAt) >= remindCooldown) {
						curRec.LastRemindedAt = now

						shouldRemind = e.swapApproval(rec, &curRec) == nil
						remindRec = curRec
					}
				}
				e.globalApprovalsMu.Unlock()

				if !shouldRemind || !e.currentApproval(remindRec, targetChat) {
					continue
				}
				// Strictly route all global approval reminders to verified owner P2P targetChat.
				// Hash key in idempotency token so outbox_sent audits never record raw upstream IDs.
				chat := targetChat
				remindIdemKey := fmt.Sprintf("remind:global-approval:%s:%d", safeAuditRef(k), now.Unix()/1800)
				if remindRec.RequiresClientClick || (!remindRec.IsForm && len(remindRec.Options) == 0) {
					clientHint := reasonNotice(remindRec.DegradeReason)
					target := NormalizeClientTarget(remindRec.ClientTarget)
					if target == "" {
						target = "persona"
					}
					card := cards.ClientHandoffCardWithSpec(cards.ClientHandoffCardSpec{
						Title:      "待拍板催办 · " + remindRec.Title,
						Subtitle:   fmt.Sprintf("已等待 %s · 请回%s确认", fmtDurSimple(waited), ClientTargetDisplayName(target)),
						Template:   "orange",
						Tag:        &cards.HeaderTag{Text: "催办 · 回客户端", Color: "orange"},
						QuestionID: remindRec.QuestionID, Version: remindRec.Version,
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

// promoteAutoQueuedCardToManual converts a previously timed-out auto-queued
// waiting card back into a live actionable manual card in-place once the Hub
// drops the queued answer and returns the interaction to pending.
// Returns true when the existing card was upgraded (or should be retried in place),
// and false when the old waiting card was retired so the caller may send a fresh card.
func (e *Engine) promoteAutoQueuedCardToManual(ctx context.Context, prev globalApprovalRecord, ix persona.Interaction, targetChat string, now time.Time) bool {
	if !prev.AutoQueuedOrigin || !prev.AlreadySubmitted || prev.PendingExternalPatch || prev.blocked() || isQueued(ix) {
		return true
	}
	if prev.CardMsgID == "" || targetChat == "" || prev.ChatID != targetChat {
		if _, _, err := e.retireAutoQueuedItem(prev, true); err == nil && prev.CardMsgID != "" {
			e.invalidateCard(ctx, prev.CardMsgID)
		}
		return false
	}
	if e.commandBot == nil {
		return true
	}
	if _, busy := e.decisionPatches.LoadOrStore(prev.CardMsgID, true); busy {
		return true
	}
	defer e.decisionPatches.Delete(prev.CardMsgID)

	// Re-read the latest persisted record after acquiring the per-message patch
	// lock so concurrent probe/fallback updates (e.g. markAutoQueuedFallback)
	// never cause swapApproval to reject the promotion after PatchCard succeeded.
	st, err := e.approvals(nil)
	if err != nil {
		return true
	}
	cur, ok := st.Items[prev.Key]
	if !ok || !cur.AutoQueuedOrigin || !cur.AlreadySubmitted || cur.PendingExternalPatch || cur.blocked() || cur.CardMsgID != prev.CardMsgID {
		return true
	}
	if cur.ChatID != targetChat {
		if _, _, err := e.retireAutoQueuedItem(cur, true); err == nil && cur.CardMsgID != "" {
			e.invalidateCard(ctx, cur.CardMsgID)
		}
		return false
	}

	fa := formatInteractionCardSpec(ix, false)
	if strings.TrimSpace(fa.body) == "" {
		fa.body = "Persona 后台会话正在等待你的确认，请打开 Persona 客户端查看详情。"
	}
	opts := optionValues(fa.options)
	clientOnly, clientGuidance := interactionClientOnlyGuidance(ix)
	requiresClientClick := clientOnly || (!fa.isForm && len(fa.options) == 0)
	if requiresClientClick && strings.TrimSpace(clientGuidance) == "" {
		clientGuidance = reasonNotice("missing_options")
	}
	reason := ""
	var card map[string]any
	if requiresClientClick {
		reason = "missing_options"
		if clientOnly {
			reason = "desktop_native"
		}
		card = buildInteractionClientHandoffCard(fa, ix, clientGuidance, e.cfg.PersonaURL, false)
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

	if err := e.commandBot.PatchCard(ctx, cur.CardMsgID, card); err != nil {
		if isPermanentLarkMessageGoneError(err) {
			if _, _, retErr := e.retireAutoQueuedItem(cur, true); retErr == nil {
				e.clearPendingResolvedPatch(cur.QuestionID, cur.CardMsgID)
			}
			return false
		}
		e.recordGlobalPollError("PatchCard(external)", err, now)
		return true
	}

	buildNext := func(base globalApprovalRecord) globalApprovalRecord {
		next := base
		taskTitle := strings.TrimSpace(ix.TaskTitle)
		if taskTitle == "" {
			taskTitle = fa.title
		}
		next.Title = fa.title
		next.TaskTitle = taskTitle
		if sid := strings.TrimSpace(ix.SessionID); sid != "" {
			next.ConversationID = sid
		}
		next.ContextMeta = fa.contextMeta
		next.PromptSummary = persistPromptSummary(fa.body)
		next.Deadline = fa.deadline
		next.Options = append([]string(nil), opts...)
		next.OptionDetails = append([]cards.ApprovalOption(nil), fa.options...)
		next.Questions = cloneApprovalQuestions(fa.questions)
		next.IsForm = fa.isForm && !requiresClientClick
		next.RequiresClientClick = requiresClientClick
		next.DegradeReason = reason
		next.AlreadySubmitted = false
		next.AutoQueuedOrigin = false
		next.TimedOut = false
		next.NeedsPatch = false
		next.SubmittedAt = time.Time{}
		next.ExpiresAt = ix.ExpiresAt
		next.ClientTarget = interactionClientTarget(ix)
		next.SessionURL = interactionSessionURL(e.cfg.PersonaURL, ix)
		next.ClientHint = clientGuidance
		next.Fingerprint = interactionFingerprint(ix)
		next.LoopBreakEligible = shouldLoopBreakOnFingerprint(ix)
		next.SentAt = now
		return next
	}

	next := buildNext(cur)
	swapErr := e.swapApproval(cur, &next)
	if errors.Is(swapErr, errApprovalChanged) {
		if st2, rErr := e.approvals(nil); rErr == nil {
			if cur2, exists := st2.Items[cur.Key]; exists && cur2.AutoQueuedOrigin && cur2.AlreadySubmitted && !cur2.PendingExternalPatch && !cur2.blocked() && cur2.CardMsgID == cur.CardMsgID && cur2.ChatID == targetChat {
				next2 := buildNext(cur2)
				swapErr = e.swapApproval(cur2, &next2)
			} else if _, closed := st2.Terminal[cur.Key]; closed {
				e.invalidateCard(ctx, cur.CardMsgID)
				return true
			}
		}
	}
	if swapErr == nil {
		e.clearPendingResolvedPatch(cur.QuestionID, cur.CardMsgID)
		if e.store != nil {
			_ = e.store.AddAudit("global_approval_upgraded", fmt.Sprintf("自动审批排队回退待确认，原卡已原地转为可点击人工审批卡（ref=%s）", safeAuditRef(ix.ID)))
		}
	}
	return true
}
