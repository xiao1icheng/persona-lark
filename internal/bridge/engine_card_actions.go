// Author: xiaolicheng
package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"github.com/xiao1icheng/persona-lark/internal/store"
	"net/http"
	"strings"
	"time"
)

// ErrTriageSendPrecondition indicates a local pre-flight refusal before any outbound Lark API call
// was attempted (e.g. missing user-identity profile or target ID), so retrying after fixing config is safe.
var ErrTriageSendPrecondition = errors.New("triage send precondition failed")

func (e *Engine) effectiveCardActionTimeout() time.Duration {
	if e.cardActionTimeout > 0 {
		return e.cardActionTimeout
	}
	return defaultCardActionWritebackTimeout
}

// DispatchCardActionAsync executes a Lark Card 2.0 callback without blocking the EventStream reader.
// Stop actions execute immediately without waiting behind slow Hub writebacks; other actions run
// with bounded concurrency so one hung upstream request cannot stall unrelated card clicks.
func (e *Engine) DispatchCardActionAsync(ctx context.Context, act CardAction, onErr func(error)) {
	run := func() {
		if err := e.HandleCardAction(ctx, act); err != nil && onErr != nil {
			onErr(err)
		}
	}
	if act.Kind == "stop" {
		go run()
		return
	}
	sem := e.cardActionSem
	go func() {
		if sem != nil {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				if onErr != nil {
					onErr(ctx.Err())
				}
				return
			}
		}
		run()
	}()
}

func (e *Engine) guardCardActionApprovalState(ctx context.Context, act CardAction) (error, bool) {
	e.flushPendingAutoQueuedPersist(ctx)
	st, err := e.approvals(nil)
	if err != nil {
		return err, true
	}
	qid := strings.TrimSpace(act.QuestionID)
	if qid != "" {
		key := approvalKey(qid)
		if _, closed := st.Terminal[key]; closed {
			e.retryPendingResolvedPatchForQID(ctx, qid, act.MessageID)
			return nil, true
		}
		q, hasQueued := st.AutoQueued[key]
		fromPendingMem := false
		if !hasQueued {
			q, hasQueued = e.pendingAutoQueuedForKey(key)
			fromPendingMem = hasQueued
		}
		if hasQueued {
			if q.PendingTerminal {
				e.retryPendingResolvedPatchForQID(ctx, qid, act.MessageID)
				return nil, true
			}
			if q.Preexisting {
				if e.commandBot != nil && act.MessageID != "" {
					e.patchAnsweredCardReliable(ctx, qid, act.MessageID, cards.TaskAlertCard("拍板状态已变更", "warn", []string{"已有回答排队，请在 Persona 客户端核对接收状态，勿重复提交。"}, ""), false)
				}
				return &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: http.StatusConflict, Cause: persona.ErrInteractionQueued, QueuePreexisting: true}, true
			}
			if fromPendingMem || (!q.Fallback && !q.expired(e.now())) {
				if e.commandBot != nil && act.MessageID != "" {
					e.patchAnsweredCardReliable(ctx, qid, act.MessageID, cards.TaskAlertCard("回答已排队", "warn", []string{"该确认项已自动提交并正在排队等待接收，请勿重复提交。"}, ""), false)
				}
				return persona.ErrInteractionQueued, true
			}
		}
	}
	for k, r := range st.Items {
		if qid != "" && (r.QuestionID == qid || k == qid || k == "ix:"+qid) || act.MessageID != "" && act.MessageID == r.CardMsgID {
			if r.Kind == "task_need" || r.ChatID == "" || (!r.isReadOnlyLiveConflict() && r.ChatID != e.resolveGlobalApprovalTargetChat()) || act.ChatID != r.ChatID || act.MessageID != r.CardMsgID || qid != "" && qid != r.QuestionID {
				return errApprovalChanged, true
			}
			if r.blocked() {
				if !e.retryPendingResolvedPatchForQID(ctx, r.QuestionID, r.CardMsgID) && r.ConflictNoticePending {
					e.retryPersistedConflictNoticePatch(ctx, r, e.now())
				}
				return nil, true
			}
		}
	}
	return nil, false
}

// HandleCardAction handles button callbacks on Card 2.0 (stop task, answer interaction, approve triage).
func (e *Engine) HandleCardAction(ctx context.Context, act CardAction) error {
	if act.EventID != "" {
		fresh, err := e.store.MarkEventOnce("card:" + act.EventID)
		if err != nil {
			return err
		}
		if !fresh {
			return nil
		}
	}
	if e.cfg.IsTeamFeedChat(act.ChatID) {
		_ = e.store.AddAudit("team_feed_gate", "拦截通气群卡片回调（只读播报板严禁触发本机执行）")
		return nil
	}
	if !e.isAuthorizedOwner(act.SenderOpenID, act.SenderUnionID) {
		_ = e.store.AddAudit("auth_deny", "拦截未授权卡片按钮点击")
		return errors.New("unauthorized card actor")
	}

	if act.Kind == "taskask_reassign" || (act.Kind == "answer" && (strings.HasPrefix(act.QuestionID, "taskask:") || strings.HasPrefix(act.QuestionID, "taskneed:"))) {
		wb, cancel := context.WithTimeout(ctx, e.effectiveCardActionTimeout())
		defer cancel()
		return e.submitDecision(wb, act)
	}
	if act.Kind == "answer" || act.Kind == "answer_form" {
		if err, handled := e.guardCardActionApprovalState(ctx, act); handled {
			return err
		}
	}
	switch act.Kind {
	case "stop":
		return e.cancelTaskByID(ctx, act.TaskID, "已由负责人在飞书手动停止", false)

	case "switch_lane":
		return e.handleSwitchLane(ctx, act)

	case "queue_pause", "queue_resume":
		paused := act.Kind == "queue_pause"
		if _, err := e.SetQueuePaused(paused); err != nil {
			return err
		}
		if e.commandBot != nil && act.MessageID != "" {
			_ = e.commandBot.PatchCard(ctx, act.MessageID, e.buildQueueBoardCard())
		}
		return nil

	case "answer":
		e.mu.Lock()
		if e.resolvingQIDs == nil {
			e.resolvingQIDs = map[string]bool{}
		}
		if act.QuestionID != "" && e.resolvingQIDs[act.QuestionID] {
			e.mu.Unlock()
			return nil
		}
		pq := e.pendingQ[act.QuestionID]
		var pqCardTitle, pqCardMsgID, pqContextMeta, pqPromptSummary string
		var pqConversationID, pqFingerprint string
		var pqLoopBreakEligible bool
		var pqAnswerCh chan string
		var pqWritebackCh chan error
		var pqDeferPatch bool
		var pqOpts []string
		var pqOptDetails []cards.ApprovalOption
		heldResolving := false
		if pq != nil && !pq.claimed {
			pq.claimed = true
			delete(e.pendingQ, act.QuestionID)
			pqCardTitle = pq.cardTitle
			pqCardMsgID = pq.cardMsgID
			pqConversationID = pq.conversationID
			pqFingerprint = pq.fingerprint
			pqLoopBreakEligible = pq.loopBreakEligible
			pqContextMeta = pq.contextMeta
			pqPromptSummary = pq.promptSummary
			pqAnswerCh = pq.answerCh
			pqWritebackCh = pq.writebackCh
			pqDeferPatch = pq.deferPatch
			pqOpts = append([]string(nil), pq.options...)
			pqOptDetails = append([]cards.ApprovalOption(nil), pq.optionDetails...)
			if pqDeferPatch && act.QuestionID != "" {
				e.resolvingQIDs[act.QuestionID] = true
				heldResolving = true
			}
		} else {
			pq = nil
			if act.QuestionID != "" && !strings.HasPrefix(act.QuestionID, "sa-") {
				e.resolvingQIDs[act.QuestionID] = true
				heldResolving = true
			}
		}
		e.mu.Unlock()
		if heldResolving {
			defer e.clearResolvingQID(act.QuestionID)
		}

		baseTitle := "请你决定"
		patchMsgID := act.MessageID
		if pqAnswerCh != nil {
			if pqCardTitle != "" {
				baseTitle = pqCardTitle
			}
			if patchMsgID == "" {
				patchMsgID = pqCardMsgID
			}
			select {
			case pqAnswerCh <- act.Label:
			default:
			}
			pctx := approvalPatchContext{
				chatID:            pq.chatID,
				conversationID:    pqConversationID,
				fingerprint:       pqFingerprint,
				loopBreakEligible: pqLoopBreakEligible,
				contextMeta:       pqContextMeta,
				promptSummary:     pqPromptSummary,
				options:           resolveStructuredOptions(pqOptDetails, pqOpts),
				sourceLabel:       "Lark 卡片",
				recordedAt:        e.now(),
			}
			if pqDeferPatch && pqWritebackCh != nil {
				wbCtx, wbCancel := context.WithTimeout(ctx, e.effectiveCardActionTimeout())
				var writeErr error
				select {
				case writeErr = <-pqWritebackCh:
				case <-wbCtx.Done():
					writeErr = wbCtx.Err()
				}
				wbCancel()
				patchCtx, patchCancel := context.WithTimeout(ctx, defaultCardPatchTimeout)
				defer patchCancel()
				return e.finalizeApprovalCardPatchWithContext(patchCtx, patchMsgID, baseTitle, act.QuestionID, act.Label, pqOpts, pctx, writeErr)
			}
			if act.QuestionID != "" {
				e.markRecentlyResolved(e.now(), act.QuestionID)
			}
			if e.commandBot != nil && patchMsgID != "" && act.Label != "" {
				optKey, matchedTitle, matchedDesc, matched := cards.MatchApprovalOption(pctx.options, act.Label)
				choiceText := act.Label
				if matched && matchedTitle != "" {
					choiceText = matchedTitle
				}
				patchCtx, patchCancel := context.WithTimeout(ctx, defaultCardPatchTimeout)
				defer patchCancel()
				e.patchAnsweredCardReliable(patchCtx, act.QuestionID, patchMsgID, cards.AnsweredCardWithSpec(cards.AnsweredCardSpec{
					Title:             baseTitle,
					Choice:            choiceText,
					ChoiceDescription: matchedDesc,
					OptionKey:         optKey,
					ContextMeta:       pqContextMeta,
					PromptSummary:     pqPromptSummary,
					SourceLabel:       "Lark 卡片",
					RecordedAt:        e.now(),
				}), !matched)
			}
			return nil
		} else if act.QuestionID != "" {
			if reason, cancelled := e.isApprovalCancelled(act.QuestionID); cancelled {
				if e.commandBot != nil && patchMsgID != "" {
					_ = e.commandBot.PatchCard(ctx, patchMsgID, cards.AnsweredCardWithSpec(cards.AnsweredCardSpec{
						Title:       "审批确认 · 已失效",
						Choice:      reason,
						SourceLabel: "Lark 卡片",
						RecordedAt:  e.now(),
						IsVoid:      true,
					}))
				}
				_ = e.store.AddAudit("approval_cancelled_blocked", fmt.Sprintf("拦截已取消任务的孤儿审批卡点击（ref=%s）", safeAuditRef(act.QuestionID)))
				return nil
			}
			if e.retryPendingResolvedPatchForQID(ctx, act.QuestionID, patchMsgID) {
				return nil
			}
			if e.isRecentlyResolved(act.QuestionID, e.now()) && !e.isGlobalApprovalTracked(act.QuestionID) {
				return nil
			}
			// Restart-safe & global-approval fallback: resolve directly against Persona Hub with
			// an independent timeout so a stalled Hub call cannot hang card callbacks indefinitely.
			wbCtx, wbCancel := context.WithTimeout(ctx, e.effectiveCardActionTimeout())
			gTitle, gMsgID, gOpts, gCtx, handledExternally, resolveErr := e.resolveGlobalOrDetachedAnswer(wbCtx, act.ChatID, act.QuestionID, act.MessageID, act.Label)
			wbCancel()
			gCtx.chatID = act.ChatID
			if gTitle != "" {
				baseTitle = gTitle
			}
			if patchMsgID == "" && gMsgID != "" {
				patchMsgID = gMsgID
			}
			if handledExternally {
				return resolveErr
			}
			patchCtx, patchCancel := context.WithTimeout(ctx, defaultCardPatchTimeout)
			defer patchCancel()
			return e.finalizeApprovalCardPatchWithContext(patchCtx, patchMsgID, baseTitle, act.QuestionID, act.Label, gOpts, gCtx, resolveErr)
		}
		return nil

	case "answer_form":
		if strings.TrimSpace(act.QuestionID) == "" && strings.TrimSpace(act.MessageID) != "" {
			e.mu.Lock()
			for qid, cand := range e.pendingQ {
				if cand != nil && !cand.claimed && cand.cardMsgID == act.MessageID {
					act.QuestionID = qid
					break
				}
			}
			e.mu.Unlock()
			if strings.TrimSpace(act.QuestionID) == "" {
				snap := e.snapshotGlobalApprovalsState()
				for _, rec := range snap.Items {
					if rec.CardMsgID == act.MessageID && strings.TrimSpace(rec.QuestionID) != "" {
						act.QuestionID = rec.QuestionID
						break
					}
				}
			}
			if strings.TrimSpace(act.QuestionID) != "" {
				if err, handled := e.guardCardActionApprovalState(ctx, act); handled {
					return err
				}
			}
		}
		e.mu.Lock()
		if e.resolvingQIDs == nil {
			e.resolvingQIDs = map[string]bool{}
		}
		if act.QuestionID != "" && e.resolvingQIDs[act.QuestionID] {
			e.mu.Unlock()
			return nil
		}
		pq := e.pendingQ[act.QuestionID]
		if pq != nil && !pq.claimed && pq.formAnswerCh != nil {
			pqQuestions := cloneApprovalQuestions(pq.questions)
			pqCardTitle := pq.cardTitle
			pqCardMsgID := pq.cardMsgID
			pqConversationID := pq.conversationID
			pqFingerprint := pq.fingerprint
			pqLoopBreakEligible := pq.loopBreakEligible
			pqContextMeta := pq.contextMeta
			pqPromptSummary := pq.promptSummary
			pqDeadline := pq.deadline
			answers, customNote, choices, hasFreeText, valErr := extractFormSubmissionAnswers(pqQuestions, act.FormValues)
			if valErr != nil {
				// Keep pq alive in e.pendingQ so the owner can fix missing fields and resubmit immediately.
				e.mu.Unlock()
				patchMsgID := act.MessageID
				if patchMsgID == "" {
					patchMsgID = pqCardMsgID
				}
				baseTitle := pqCardTitle
				if baseTitle == "" {
					baseTitle = "请你决定"
				}
				patchCtx, patchCancel := context.WithTimeout(ctx, defaultCardPatchTimeout)
				defer patchCancel()
				return e.finalizeApprovalCardPatchWithContext(patchCtx, patchMsgID, baseTitle, act.QuestionID, "", nil, approvalPatchContext{
					contextMeta:   pqContextMeta,
					promptSummary: pqPromptSummary,
					deadline:      pqDeadline,
					questions:     pqQuestions,
					isForm:        true,
					sourceLabel:   "Lark 表单",
					recordedAt:    e.now(),
				}, valErr)
			}
			pq.claimed = true
			delete(e.pendingQ, act.QuestionID)
			pqFormCh := pq.formAnswerCh
			pqWritebackCh := pq.writebackCh
			pqDeferPatch := pq.deferPatch
			heldResolving := false
			if pqDeferPatch && act.QuestionID != "" {
				e.resolvingQIDs[act.QuestionID] = true
				heldResolving = true
			}
			e.mu.Unlock()
			if heldResolving {
				defer e.clearResolvingQID(act.QuestionID)
			}

			baseTitle := pqCardTitle
			if baseTitle == "" {
				baseTitle = "请你决定"
			}
			patchMsgID := act.MessageID
			if patchMsgID == "" {
				patchMsgID = pqCardMsgID
			}
			select {
			case pqFormCh <- formAnswerSubmission{answers: answers, customNote: customNote, choices: choices}:
			default:
			}
			pctx := approvalPatchContext{
				chatID:            pq.chatID,
				conversationID:    pqConversationID,
				fingerprint:       pqFingerprint,
				loopBreakEligible: pqLoopBreakEligible,
				contextMeta:       pqContextMeta,
				promptSummary:     pqPromptSummary,
				deadline:          pqDeadline,
				questions:         pqQuestions,
				isForm:            true,
				multiChoices:      choices,
				customNote:        customNote,
				hasFreeText:       hasFreeText,
				sourceLabel:       "Lark 表单",
				recordedAt:        e.now(),
			}
			if pqDeferPatch && pqWritebackCh != nil {
				wbCtx, wbCancel := context.WithTimeout(ctx, e.effectiveCardActionTimeout())
				var writeErr error
				select {
				case writeErr = <-pqWritebackCh:
				case <-wbCtx.Done():
					writeErr = wbCtx.Err()
				}
				wbCancel()
				patchCtx, patchCancel := context.WithTimeout(ctx, defaultCardPatchTimeout)
				defer patchCancel()
				return e.finalizeApprovalCardPatchWithContext(patchCtx, patchMsgID, baseTitle, act.QuestionID, "", nil, pctx, writeErr)
			}
			if act.QuestionID != "" {
				e.markRecentlyResolved(e.now(), act.QuestionID)
			}
			if e.commandBot != nil && patchMsgID != "" {
				patchCtx, patchCancel := context.WithTimeout(ctx, defaultCardPatchTimeout)
				defer patchCancel()
				e.patchAnsweredCardReliable(patchCtx, act.QuestionID, patchMsgID, cards.AnsweredCardWithSpec(cards.AnsweredCardSpec{
					Title:         baseTitle,
					MultiChoices:  choices,
					CustomNote:    customNote,
					ContextMeta:   pqContextMeta,
					PromptSummary: pqPromptSummary,
					SourceLabel:   "Lark 表单",
					RecordedAt:    e.now(),
				}), true)
			}
			return nil
		}
		heldResolving := false
		if act.QuestionID != "" && !strings.HasPrefix(act.QuestionID, "sa-") {
			e.resolvingQIDs[act.QuestionID] = true
			heldResolving = true
		}
		e.mu.Unlock()
		if heldResolving {
			defer e.clearResolvingQID(act.QuestionID)
		}

		baseTitle := "请你决定"
		patchMsgID := act.MessageID
		if act.QuestionID != "" {
			if reason, cancelled := e.isApprovalCancelled(act.QuestionID); cancelled {
				if e.commandBot != nil && patchMsgID != "" {
					_ = e.commandBot.PatchCard(ctx, patchMsgID, cards.AnsweredCardWithSpec(cards.AnsweredCardSpec{
						Title:       "审批确认 · 已失效",
						Choice:      reason,
						SourceLabel: "Lark 表单",
						RecordedAt:  e.now(),
						IsVoid:      true,
					}))
				}
				_ = e.store.AddAudit("approval_cancelled_blocked", fmt.Sprintf("拦截已取消任务的孤儿表单提交（ref=%s）", safeAuditRef(act.QuestionID)))
				return nil
			}
			if e.retryPendingResolvedPatchForQID(ctx, act.QuestionID, patchMsgID) {
				return nil
			}
			if e.isRecentlyResolved(act.QuestionID, e.now()) && !e.isGlobalApprovalTracked(act.QuestionID) {
				return nil
			}
			wbCtx, wbCancel := context.WithTimeout(ctx, e.effectiveCardActionTimeout())
			gTitle, gMsgID, gCtx, handledExternally, resolveErr := e.resolveGlobalOrDetachedFormAnswer(wbCtx, act.QuestionID, act.MessageID, act.FormValues)
			wbCancel()
			gCtx.chatID = act.ChatID
			if gTitle != "" {
				baseTitle = gTitle
			}
			if patchMsgID == "" && gMsgID != "" {
				patchMsgID = gMsgID
			}
			if handledExternally {
				return resolveErr
			}
			patchCtx, patchCancel := context.WithTimeout(ctx, defaultCardPatchTimeout)
			defer patchCancel()
			return e.finalizeApprovalCardPatchWithContext(patchCtx, patchMsgID, baseTitle, act.QuestionID, "", nil, gCtx, resolveErr)
		}
		return nil

	case "focus_client":
		target := NormalizeClientTarget(act.Client)
		if target == "" {
			return errors.New("unsupported desktop client target")
		}
		validatedURL := ""
		if act.QuestionID != "" {
			snap := e.snapshotGlobalApprovalsState()
			for k, rec := range snap.Items {
				if rec.QuestionID == act.QuestionID || k == act.QuestionID || k == "ix:"+act.QuestionID {
					validatedURL = ValidatePersonaSessionURL(e.cfg.PersonaURL, rec.SessionURL)
					break
				}
			}
		}
		if validatedURL == "" && e.cfg != nil {
			validatedURL = ValidatePersonaSessionURL(e.cfg.PersonaURL, strings.TrimSpace(e.cfg.PersonaURL))
		}
		focusFn := e.focusClientFn
		if focusFn == nil {
			focusFn = focusLocalDesktopClient
		}
		if err := focusFn(ctx, target, validatedURL); err != nil {
			_ = e.store.AddAudit("focus_client_error", fmt.Sprintf("本机切到客户端失败（target=%s）", target))
			return err
		}
		_ = e.store.AddAudit("focus_client", fmt.Sprintf("已按飞书卡片操作切到本机客户端（target=%s）", target))
		return nil

	case "triage_approve":
		return e.handleTriageApprove(ctx, act)

	case "triage_dismiss":
		return e.handleTriageDismiss(ctx, act)

	case "complete_todo":
		deps := e.getShortcuts()
		if deps.CompleteTodo != nil && act.TodoID != "" {
			if err := deps.CompleteTodo(ctx, act.TodoID, act.TodoSource); err != nil {
				return err
			}
			if e.commandBot != nil && act.MessageID != "" && deps.ListTodos != nil {
				items, note := deps.ListTodos(ctx)
				st := e.Status()
				_ = e.commandBot.PatchCard(ctx, act.MessageID, cards.TodoListCard("今日待办与在途任务", items, st.ActiveTasks, note))
			}
		}
		return nil

	case "inbox_pause", "inbox_resume", "inbox_group_on", "inbox_group_off", "inbox_auto_on", "inbox_auto_off", "inbox_vip_on", "inbox_vip_off":
		deps := e.getShortcuts()
		switch act.Kind {
		case "inbox_pause", "inbox_resume":
			if deps.SetInboxPause != nil {
				if err := deps.SetInboxPause(ctx, act.Kind == "inbox_pause"); err != nil {
					return err
				}
			}
		case "inbox_group_on", "inbox_group_off":
			if deps.SetInboxGroup != nil {
				if err := deps.SetInboxGroup(ctx, act.Kind == "inbox_group_on"); err != nil {
					return err
				}
			}
		case "inbox_auto_on", "inbox_auto_off":
			if deps.SetInboxAuto != nil {
				if err := deps.SetInboxAuto(ctx, act.Kind == "inbox_auto_on"); err != nil {
					return err
				}
			}
		case "inbox_vip_on", "inbox_vip_off":
			if deps.SetInboxVip != nil {
				if err := deps.SetInboxVip(ctx, act.Kind == "inbox_vip_on"); err != nil {
					return err
				}
			}
		}
		if e.commandBot != nil && act.MessageID != "" && deps.InboxStatus != nil {
			if v, ok := deps.InboxStatus(ctx); ok {
				_ = e.commandBot.PatchCard(ctx, act.MessageID, cards.InboxStatusCardEx(cards.InboxStatusMeta{
					Paused:            v.Paused,
					Pending:           v.Pending,
					Snoozed:           v.Snoozed,
					DebounceSec:       v.DebounceSec,
					Coalesced:         v.Coalesced,
					Samples:           v.Samples,
					AdoptionPct:       v.AdoptionPct,
					GroupAtMe:         v.GroupAtMe,
					GroupSkipAtAll:    v.GroupSkipAtAll,
					GroupFocusMode:    v.GroupFocusMode,
					GroupAckMode:      v.GroupAckMode,
					FocusChatsCount:   v.FocusChatsCount,
					AutoReply:         v.AutoReply,
					AutoReplyNotice:   v.AutoReplyNotice,
					AlwaysReviewCount: v.AlwaysReviewCount,
					VipWatchEnabled:   v.VipWatchEnabled,
					VipWatchCount:     v.VipWatchCount,
					VipUrgentAfterMin: v.VipUrgentAfterMin,
					VipFoldedCount:    v.VipFoldedCount,
				}))
			}
		}
		return nil
	}
	return nil
}

func (e *Engine) claimTriageInFlight(triageID string) (func(), bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.resolvingTriageIDs == nil {
		e.resolvingTriageIDs = map[string]bool{}
	}
	if e.resolvingTriageIDs[triageID] {
		return nil, false
	}
	e.resolvingTriageIDs[triageID] = true
	return func() {
		e.mu.Lock()
		delete(e.resolvingTriageIDs, triageID)
		e.mu.Unlock()
	}, true
}

func (e *Engine) patchTriageCard(ctx context.Context, messageID string, fallback store.TriageItem) {
	mid := strings.TrimSpace(messageID)
	if e.commandBot == nil || mid == "" {
		return
	}
	if e.store != nil {
		if raw := strings.TrimSpace(e.store.GetKV(store.TriageCardMetaKey(mid))); raw != "" {
			var meta store.TriageCardMeta
			if json.Unmarshal([]byte(raw), &meta) == nil && len(meta.ItemIDs) > 0 {
				items := make([]store.TriageItem, 0, len(meta.ItemIDs))
				for _, id := range meta.ItemIDs {
					if it, ok := e.store.GetTriageItem(id); ok {
						items = append(items, it)
					}
				}
				if len(items) > 0 {
					_ = e.commandBot.PatchCard(ctx, mid, cards.TriageCard(meta.TotalScanned, meta.ResolvedCount, meta.ActiveCount, items))
					return
				}
			}
		}
	}
	_ = e.commandBot.PatchCard(ctx, mid, cards.TriageCard(1, 0, 0, []store.TriageItem{fallback}))
}

func (e *Engine) handleTriageApprove(ctx context.Context, act CardAction) error {
	if e.LeaderEpoch() == store.StandbyEpoch {
		return store.ErrStaleLeaderEpoch
	}
	if !e.store.WriteGateStatus().Open {
		return store.ErrWriteGateClosed
	}

	tid := strings.TrimSpace(act.TriageID)
	if tid == "" {
		return errors.New("triage_id is required")
	}
	release, claimed := e.claimTriageInFlight(tid)
	if !claimed {
		return nil
	}
	defer release()

	item, ok := e.store.GetTriageItem(tid)
	if !ok {
		return errors.New("triage item not found")
	}
	if item.Executed || item.Dismissed || item.Category == "resolved" {
		e.patchTriageCard(ctx, act.MessageID, item)
		return nil
	}
	if strings.EqualFold(item.SendState, "unknown") || strings.EqualFold(item.SendState, "sending") {
		e.patchTriageCard(ctx, act.MessageID, item)
		return errors.New("triage send outcome unknown; refusing duplicate send")
	}
	if !item.CanApproveSend() {
		item.LastError = "未生成可确认的代发草稿（本地兜底核验禁止盲发），请回原会话处理或点「暂不处理」"
		_ = e.store.UpsertTriageItem(item)
		_ = e.store.AddAudit("triage_send_blocked", "拦截无草稿或兜底模板盲发请求："+redact.Text(item.Title))
		e.patchTriageCard(ctx, act.MessageID, item)
		return errors.New("refusing blind send for unverified or empty triage reply")
	}

	deps := e.getShortcuts()
	if deps.SendTriageReply == nil {
		item.SendState = "failed"
		item.LastError = "未配置本人身份发信通道，已拒绝以机器人身份代发"
		_ = e.store.UpsertTriageItem(item)
		_ = e.store.AddAudit("triage_send_error", "未配置本人身份发信通道，拒绝代发："+redact.Text(item.Title))
		e.patchTriageCard(ctx, act.MessageID, item)
		return errors.New("user-identity triage sender not configured")
	}

	// Crash-safe fence: persist "unknown" BEFORE external send I/O so an in-flight crash never causes a blind duplicate send.
	item.SendState = "unknown"
	item.LastError = ""
	if err := e.store.UpsertTriageItem(item); err != nil {
		return err
	}

	if err := deps.SendTriageReply(ctx, item); err != nil {
		if errors.Is(err, ErrTriageSendPrecondition) {
			item.SendState = "failed"
		} else {
			item.SendState = "unknown"
		}
		item.LastError = redact.Text(err.Error())
		_ = e.store.UpsertTriageItem(item)
		_ = e.store.AddAudit("triage_send_error", fmt.Sprintf("本人身份代发失败（%s）：%s", redact.Text(item.Title), item.LastError))
		e.patchTriageCard(ctx, act.MessageID, item)
		return err
	}

	item.Approved = true
	item.Executed = true
	item.SendState = "sent"
	item.LastError = ""
	_ = e.store.UpsertTriageItem(item)
	_ = e.store.AddAudit("triage_send", "负责人确认后已以本人身份代发回复："+redact.Text(item.Title))
	e.patchTriageCard(ctx, act.MessageID, item)
	return nil
}

func (e *Engine) handleTriageDismiss(ctx context.Context, act CardAction) error {
	if e.LeaderEpoch() == store.StandbyEpoch {
		return store.ErrStaleLeaderEpoch
	}
	tid := strings.TrimSpace(act.TriageID)
	if tid == "" {
		return nil
	}
	release, claimed := e.claimTriageInFlight(tid)
	if !claimed {
		return nil
	}
	defer release()

	item, ok := e.store.GetTriageItem(tid)
	if !ok {
		return nil
	}
	if item.Executed {
		e.patchTriageCard(ctx, act.MessageID, item)
		return nil
	}
	item.Dismissed = true
	item.Category = "resolved"
	item.LastError = ""
	_ = e.store.UpsertTriageItem(item)
	_ = e.store.AddAudit("triage_dismiss", "负责人已标记暂不处理："+redact.Text(item.Title))
	e.patchTriageCard(ctx, act.MessageID, item)
	return nil
}

// SendDigest pushes read-only digests/alerts strictly through DigestBot (isolated from CommandBot).
func (e *Engine) SendDigest(ctx context.Context, chatID string, card map[string]any) (string, error) {
	bot := e.digestBot
	if bot == nil {
		return "", errors.New("只读日报 Bot 未配置或未启用（拒绝混用指挥 Bot 发送日报）")
	}
	return bot.SendCard(ctx, chatID, card)
}
