// Author: xiaolicheng
package bridge

import (
	"context"
	"errors"
	"fmt"
	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
	"strings"
	"time"
)

func (e *Engine) handlePendingInteractions(ctx context.Context, rec *store.TaskRecord, handled map[string]bool, currentSummary string) bool {
	ixList, err := e.persona.ListInteractions(ctx)
	if err != nil {
		return false
	}
	resolvedAny := false
	for _, ix := range ixList {
		if ix.ID == "" || ix.SessionID != rec.PersonaSessionID || handled[ix.ID] {
			continue
		}
		if isNoiseScreenInteraction(ix) {
			handled[ix.ID] = true
			continue
		}
		claimKey := "ix:" + ix.ID
		if !e.tryClaimApprovalSend(claimKey, ix.ID, claimKey) {
			continue
		}
		title, displayPrompt, questionKey, opts := formatInteractionPrompt(ix)
		clientOnly, clientGuidance := interactionClientOnlyGuidance(ix)
		if clientOnly || len(opts) == 0 {
			// Client-only desktop/multi-question/screen/elicitation prompt cannot be safely answered with fabricated buttons;
			// surface a clear one-time notice card directing the owner to the native client.
			handled[ix.ID] = true
			e.releaseApprovalClaim(claimKey)
			if e.commandBot != nil {
				if strings.TrimSpace(clientGuidance) == "" {
					clientGuidance = "请打开 **Persona 客户端** 处理该终端/表单交互。"
				}
				lines := []string{displayPrompt, "", clientGuidance}
				if base := strings.TrimRight(strings.TrimSpace(e.cfg.PersonaURL), "/"); base != "" && rec.PersonaMachineID != "" && rec.PersonaSessionID != "" {
					lines = append(lines, fmt.Sprintf("直达路径：`%s/s/%s/%s`", base, rec.PersonaMachineID, rec.PersonaSessionID))
				}
				alertCard := cards.TaskAlertCard(title, "warn", lines, "")
				if rec.RootMessageID != "" {
					_, _ = e.commandBot.ReplyCard(ctx, rec.RootMessageID, alertCard, true)
				} else if rec.ChatID != "" {
					_, _ = e.commandBot.SendCard(ctx, rec.ChatID, alertCard)
				}
			}
			continue
		}
		if currentSummary == "" {
			if snap, sErr := e.persona.GetLatestTurnItems(ctx, rec.PersonaMachineID, rec.PersonaSessionID); sErr == nil {
				currentSummary = persona.ExtractLatestTurnText(snap, "", "")
			}
		}
		ans, ok, extResolved, wbCh := e.askOwnerWithOptions(ctx, rec, title, "orange", ix.ID, claimKey, displayPrompt, currentSummary, opts, true)
		if extResolved {
			handled[ix.ID] = true
			resolvedAny = true
			continue
		}
		if !ok {
			delete(handled, ix.ID)
			return resolvedAny
		}
		var writeErr error
		switch ix.Kind {
		case "permission":
			allow := strings.HasPrefix(ans, "允许")
			writeErr = e.persona.ResolveInteraction(ctx, ix.ID, map[string]any{"allow": allow, "always": false})
		case "plan":
			approve := strings.HasPrefix(ans, "允许") || strings.HasPrefix(ans, "批准")
			writeErr = e.persona.ResolveInteraction(ctx, ix.ID, map[string]any{"approve": approve})
		case "screen":
			key, dismiss, matched := resolveScreenOptionKey(ix, ans)
			if !matched {
				writeErr = errScreenOptionUnmatched
			} else if dismiss {
				writeErr = e.persona.ResolveInteraction(ctx, ix.ID, map[string]any{"dismiss": true})
			} else {
				writeErr = e.persona.ResolveInteraction(ctx, ix.ID, map[string]any{"option": key})
			}
		case "question", "":
			writeErr = e.persona.ResolveInteraction(ctx, ix.ID, map[string]any{"answers": map[string]string{questionKey: ans}})
		default:
			writeErr = errUnsupportedInteractionKind
		}
		if writeErr == nil || errors.Is(writeErr, persona.ErrInteractionAlreadyHandled) {
			now := e.now()
			e.markRecentlyResolved(now, claimKey, ix.ID)
			if writeErr == nil && shouldLoopBreakOnFingerprint(ix) {
				if fp := interactionFingerprint(ix); fp != "" {
					e.markRecentlyResolvedFP(now, fp, ix.ID, "", title)
				}
			}
			handled[ix.ID] = true
			resolvedAny = true
		} else if errors.Is(writeErr, persona.ErrInteractionQueued) || errors.Is(writeErr, errDesktopClientClickRequired) {
			// Do not re-emit clickable buttons in a tight loop when Persona queued delivery to native client.
			e.recordGlobalPollError("ResolveInteraction(turn)", writeErr, e.now())
			handled[ix.ID] = true
		} else {
			e.recordGlobalPollError("ResolveInteraction(turn)", writeErr, e.now())
			delete(handled, ix.ID)
		}
		if wbCh != nil {
			select {
			case wbCh <- writeErr:
			default:
			}
		}
	}
	return resolvedAny
}

func (e *Engine) handlePendingPlans(ctx context.Context, rec *store.TaskRecord, handled map[string]bool, currentSummary string) bool {
	plans, err := e.persona.ListTaskPlans(ctx, rec.PersonaSessionID)
	if err != nil {
		e.recordGlobalPollError("ListTaskPlans(turn)", err, e.now())
		return false
	}
	if skipped := maxSkippedMalformedInBatch(plans); skipped > 0 {
		e.recordMalformedPlanSkippedDiagnostic("ListTaskPlans(turn)", skipped, len(plans), e.now())
	}
	plans = dedupeAndMergePlans(plans)
	e.recordTaskPlanCounts(rec, plans)
	resolvedAny := false
	for _, pl := range plans {
		if pl.HasUnrecognizedState() {
			e.recordPlanSchemaDiagnostic("handlePendingPlans", pl, e.now())
		}
		planID := pl.ResolvedID()
		if planID == "" || !pl.NeedsStartApproval() || handled[planID] {
			continue
		}
		qid := "plan:" + planID
		if !e.tryClaimApprovalSend(qid, qid, qid) {
			continue
		}
		title, prompt := formatTaskPlanPrompt(pl)
		opts := []string{"确认启动（推荐）", "暂不启动"}
		ans, ok, extResolved, wbCh := e.askOwnerWithOptions(ctx, rec, title, "turquoise", qid, qid, prompt, currentSummary, opts, true)
		if extResolved {
			handled[planID] = true
			resolvedAny = true
			continue
		}
		if !ok {
			delete(handled, planID)
			return resolvedAny
		}
		wantStart := strings.HasPrefix(ans, "确认启动")
		var writeErr error
		errSource := "StartTaskPlan(turn)"
		if wantStart {
			writeErr = e.persona.StartTaskPlan(ctx, planID)
		} else {
			errSource = "DismissTaskPlan(turn)"
			writeErr = e.persona.DismissTaskPlan(ctx, planID)
		}
		writeErr = e.refinePlanConflictError(ctx, rec.PersonaSessionID, planID, wantStart, writeErr)

		terminalOutcome := writeErr == nil || errors.Is(writeErr, persona.ErrPlanAlreadyHandled) || errors.Is(writeErr, persona.ErrPlanStateConflict)
		if terminalOutcome {
			e.markRecentlyResolved(e.now(), qid)
			handled[planID] = true
			resolvedAny = true
		} else {
			e.recordGlobalPollError(errSource, writeErr, e.now())
			delete(handled, planID)
		}
		if wbCh != nil {
			select {
			case wbCh <- writeErr:
			default:
			}
		}
	}
	return resolvedAny
}

func (e *Engine) askOwner(ctx context.Context, rec store.TaskRecord, title, tpl, qid, prompt, progressBody string, opts []string) (ans string, ok bool, externallyResolved bool) {
	cp := rec
	ans, ok, externallyResolved, _ = e.askOwnerWithOptions(ctx, &cp, title, tpl, qid, "", prompt, progressBody, opts, false)
	return ans, ok, externallyResolved
}

func (e *Engine) askOwnerWithOptions(ctx context.Context, rec *store.TaskRecord, title, tpl, qid, claimKey, prompt, progressBody string, opts []string, deferPatch bool) (ans string, ok bool, externallyResolved bool, writebackCh chan error) {
	ch := make(chan string, 1)
	var wbCh chan error
	if deferPatch {
		wbCh = make(chan error, 1)
	}
	pq := &pendingQuestion{
		taskID:      rec.TaskID,
		taskTitle:   rec.Title,
		chatID:      rec.ChatID,
		cardTitle:   title,
		options:     append([]string(nil), opts...),
		askedAt:     e.now(),
		answerCh:    ch,
		deferPatch:  deferPatch,
		writebackCh: wbCh,
	}
	// Atomically promote from claimingQIDs -> pendingQ so there is zero gap for concurrent senders.
	e.mu.Lock()
	if e.pendingQ == nil {
		e.pendingQ = map[string]*pendingQuestion{}
	}
	e.pendingQ[qid] = pq
	if claimKey != "" {
		delete(e.claimingQIDs, claimKey)
	}
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		pq.claimed = true
		delete(e.pendingQ, qid)
		e.mu.Unlock()
	}()

	rec.Status = "waiting"
	_ = e.store.UpsertTask(*rec)
	// Yield global concurrency slot while awaiting human confirmation (same-CWD write lock remains held).
	e.suspendTaskSlot(rec.TaskID)
	e.patchProgress(ctx, *rec, "等待你在下方卡片拍板确认", progressBody)
	if e.commandBot != nil {
		c := cards.ApprovalCard(title, tpl, qid, prompt, opts)
		var cardID string
		var sendErr error
		if rec.RootMessageID != "" {
			cardID, sendErr = e.commandBot.ReplyCard(ctx, rec.RootMessageID, c, true)
		} else if rec.ChatID != "" {
			cardID, sendErr = e.commandBot.SendCard(ctx, rec.ChatID, c)
		}
		if sendErr != nil {
			// Card delivery failed: abort waiting immediately instead of hanging up to 30m with no card in Lark.
			e.recordGlobalPollError("SendApprovalCard", sendErr, e.now())
			e.resumeTaskSlot(rec.TaskID)
			rec.Status = "running"
			_ = e.store.UpsertTask(*rec)
			return "", false, false, nil
		}
		if cardID != "" {
			e.mu.Lock()
			pq.cardMsgID = cardID
			e.mu.Unlock()
		}
	}

	claimExternal := func() (cid string, won bool) {
		e.mu.Lock()
		defer e.mu.Unlock()
		if pq.claimed {
			return "", false
		}
		pq.claimed = true
		delete(e.pendingQ, qid)
		if e.recentlyResolved == nil {
			e.recentlyResolved = map[string]time.Time{}
		}
		now := e.now()
		e.recentlyResolved[qid] = now
		if claimKey != "" {
			e.recentlyResolved[claimKey] = now
		}
		return pq.cardMsgID, true
	}

	checkInterval := 3 * time.Second
	if e.cfg.PollIntervalS > 0 && time.Duration(e.cfg.PollIntervalS*float64(time.Second)) < 100*time.Millisecond {
		checkInterval = 150 * time.Millisecond
	}
	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()

	for {
		select {
		case ans := <-ch:
			e.resumeTaskSlot(rec.TaskID)
			rec.Status = "running"
			_ = e.store.UpsertTask(*rec)
			return ans, true, false, wbCh
		case <-ticker.C:
			// Detect if the owner answered directly in Persona desktop/mobile client instead of Lark.
			// Skip when running in zero-Persona standalone mode or for local standalone ("sa-") approval cards.
			if e.persona != nil && !strings.HasPrefix(qid, "plan:") && !strings.HasPrefix(qid, "sa-") {
				if ixList, err := e.persona.ListInteractions(ctx); err == nil {
					stillPending := false
					for _, ix := range ixList {
						if ix.ID == qid {
							stillPending = true
							break
						}
					}
					if !stillPending {
						if cid, won := claimExternal(); won {
							if e.commandBot != nil && cid != "" {
								_ = e.commandBot.PatchCard(ctx, cid, cards.AnsweredCard(title+" · 已处理", "已在 Persona 客户端完成确认"))
							}
							e.resumeTaskSlot(rec.TaskID)
							rec.Status = "running"
							_ = e.store.UpsertTask(*rec)
							return "", false, true, nil
						}
					}
				}
			} else if e.persona != nil && strings.HasPrefix(qid, "plan:") && strings.TrimSpace(rec.PersonaSessionID) != "" {
				planID := strings.TrimPrefix(qid, "plan:")
				plans, err := e.persona.ListTaskPlans(ctx, rec.PersonaSessionID)
				if err != nil {
					e.recordGlobalPollError("ListTaskPlans(wait)", err, e.now())
					continue
				}
				skippedMalformed := maxSkippedMalformedInBatch(plans)
				if skippedMalformed > 0 {
					e.recordMalformedPlanSkippedDiagnostic("ListTaskPlans(wait)", skippedMalformed, len(plans), e.now())
				}
				plans = dedupeAndMergePlans(plans)
				// Immediately sync credible plan counts back to rec, store, and taskMeta while waiting.
				e.recordTaskPlanCounts(rec, plans)
				stillPending := false
				for _, pl := range plans {
					if pl.ResolvedID() != planID {
						continue
					}
					if pl.NeedsStartApproval() {
						stillPending = true
						break
					}
					if pl.HasUnrecognizedState() {
						e.recordPlanSchemaDiagnostic("askOwner", pl, e.now())
						stillPending = true
						break
					}
				}
				if !stillPending && skippedMalformed > 0 {
					// Preserve waiting card if sibling malformed items were skipped in this response.
					stillPending = true
				}
				if !stillPending {
					if cid, won := claimExternal(); won {
						if e.commandBot != nil && cid != "" {
							_ = e.commandBot.PatchCard(ctx, cid, cards.AnsweredCard(title+" · 已处理", "已在 Persona 客户端完成确认"))
						}
						e.resumeTaskSlot(rec.TaskID)
						rec.Status = "running"
						_ = e.store.UpsertTask(*rec)
						return "", false, true, nil
					}
				}
			}
		case <-ctx.Done():
			e.mu.Lock()
			wasClaimed := pq.claimed
			pq.claimed = true
			delete(e.pendingQ, qid)
			e.mu.Unlock()
			if wasClaimed && wbCh != nil {
				select {
				case wbCh <- ctx.Err():
				default:
				}
			}
			return "", false, false, nil
		}
	}
}

func (e *Engine) resolveDetachedAnswer(ctx context.Context, qid, ans string) error {
	if e.persona == nil || strings.HasPrefix(qid, "sa-") {
		return nil
	}
	if strings.HasPrefix(qid, "plan:") {
		planID := strings.TrimPrefix(qid, "plan:")
		if strings.HasPrefix(ans, "确认启动") {
			return e.persona.StartTaskPlan(ctx, planID)
		}
		return e.persona.DismissTaskPlan(ctx, planID)
	}
	ixList, err := e.persona.ListInteractions(ctx)
	if err != nil {
		return err
	}
	for _, ix := range ixList {
		if ix.ID != qid {
			continue
		}
		if clientOnly, _ := interactionClientOnlyGuidance(ix); clientOnly {
			return errDesktopClientClickRequired
		}
		switch ix.Kind {
		case "permission":
			allow := strings.HasPrefix(ans, "允许")
			return e.persona.ResolveInteraction(ctx, ix.ID, map[string]any{"allow": allow, "always": false})
		case "plan":
			approve := strings.HasPrefix(ans, "允许") || strings.HasPrefix(ans, "批准")
			return e.persona.ResolveInteraction(ctx, ix.ID, map[string]any{"approve": approve})
		case "screen":
			key, dismiss, matched := resolveScreenOptionKey(ix, ans)
			if !matched {
				return errScreenOptionUnmatched
			}
			if dismiss {
				return e.persona.ResolveInteraction(ctx, ix.ID, map[string]any{"dismiss": true})
			}
			return e.persona.ResolveInteraction(ctx, ix.ID, map[string]any{"option": key})
		case "question", "":
			key := ix.Summary
			if len(ix.Questions) > 0 {
				if q, ok := ix.Questions[0]["question"].(string); ok && strings.TrimSpace(q) != "" {
					key = strings.TrimSpace(q)
				}
			}
			return e.persona.ResolveInteraction(ctx, ix.ID, map[string]any{"answers": map[string]string{key: ans}})
		default:
			return errUnsupportedInteractionKind
		}
	}
	return persona.ErrInteractionAlreadyHandled
}

func (e *Engine) hasPendingQuestionForTask(taskID string) bool {
	if taskID == "" {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, pq := range e.pendingQ {
		if pq.taskID == taskID {
			return true
		}
	}
	return false
}

func (e *Engine) tryAnswerPendingByTask(taskID, text string) bool {
	e.mu.Lock()
	if e.resolvingQIDs == nil {
		e.resolvingQIDs = map[string]bool{}
	}
	var matchedQID string
	var matchedCh chan string
	var writebackCh chan error
	var deferPatch bool
	var cardMsgID, cardTitle string
	var opts []string
	for qid, pq := range e.pendingQ {
		if pq.taskID == taskID && !pq.claimed && !e.resolvingQIDs[qid] {
			pq.claimed = true
			delete(e.pendingQ, qid)
			matchedQID = qid
			matchedCh = pq.answerCh
			writebackCh = pq.writebackCh
			deferPatch = pq.deferPatch
			cardMsgID = pq.cardMsgID
			cardTitle = pq.cardTitle
			opts = append([]string(nil), pq.options...)
			if deferPatch {
				e.resolvingQIDs[qid] = true
			}
			break
		}
	}
	e.mu.Unlock()
	if matchedCh == nil {
		return false
	}
	if deferPatch {
		defer e.clearResolvingQID(matchedQID)
	}
	select {
	case matchedCh <- text:
	default:
	}
	if deferPatch && writebackCh != nil {
		wbCtx, cancel := context.WithTimeout(context.Background(), e.effectiveCardActionTimeout())
		var writeErr error
		select {
		case writeErr = <-writebackCh:
		case <-wbCtx.Done():
			writeErr = wbCtx.Err()
		}
		cancel()
		patchCtx, patchCancel := context.WithTimeout(context.Background(), defaultCardPatchTimeout)
		defer patchCancel()
		_ = e.finalizeApprovalCardPatch(patchCtx, cardMsgID, cardTitle, matchedQID, text, opts, writeErr)
		return true
	}
	if e.commandBot != nil && cardMsgID != "" {
		ct := cardTitle
		if ct != "" {
			ct += " · 已回复"
		}
		_ = e.commandBot.PatchCard(context.Background(), cardMsgID, cards.AnsweredCard(ct, text))
	}
	return true
}
