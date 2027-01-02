// Author: xiaolicheng
package bridge

import (
	"cmp"
	"context"
	"errors"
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
	liveIxSet := make(map[string]bool, len(ixList))
	for _, item := range ixList {
		if strings.TrimSpace(item.ID) != "" && !isNoiseScreenInteraction(item) {
			liveIxSet["ix:"+item.ID] = true
		}
	}
	if e.store != nil {
		if st := e.loadGlobalApprovalsState(); len(st.Terminal) > 0 {
			e.syncTerminalLiveness(st.Terminal, liveIxSet, true, nil, false, e.now())
		}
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
		now := e.now()
		outRes := e.tryAutoApproveOutbound(ctx, ix, now)
		switch outRes {
		case autoApproveResolved:
			handled[ix.ID] = true
			resolvedAny = true
			continue
		case autoApproveConflict:
			handled[ix.ID] = true
			continue
		case autoApproveRetryLater:
			continue
		}
		permRes := e.tryAutoApprovePermission(ctx, ix, now)
		switch permRes {
		case autoApproveResolved:
			handled[ix.ID] = true
			resolvedAny = true
			continue
		case autoApproveConflict:
			handled[ix.ID] = true
			continue
		case autoApproveRetryLater:
			continue
		}
		claimKey := "ix:" + ix.ID
		stNow := e.loadGlobalApprovalsState()
		if cur, tracked := stNow.Items[claimKey]; tracked && cur.AutoQueuedOrigin && cur.AlreadySubmitted && !cur.PendingExternalPatch && !cur.blocked() && !isQueued(ix) {
			if outRes == autoApproveNotMatched && permRes == autoApproveNotMatched && !cur.SubmittedAt.IsZero() && now.Sub(cur.SubmittedAt) < approvalWait {
				continue
			}
			targetChat := e.resolveGlobalApprovalTargetChat()
			if cur.ChatID != "" && cur.ChatID == targetChat {
				if e.promoteAutoQueuedCardToManual(ctx, cur, ix, targetChat, now) {
					continue
				}
			} else {
				if _, _, retErr := e.retireAutoQueuedItem(cur, true); retErr == nil && cur.CardMsgID != "" {
					e.invalidateCard(ctx, cur.CardMsgID)
				}
			}
		}
		// If this active session already tracks a read-only live conflict card for
		// the exact same logical fingerprint whose old ID just rotated out of Hub,
		// migrate the existing card in-place instead of sending a duplicate card
		// that could race with global rotation. Never hijack an originally clickable
		// card here; let global rotation handle loop-breaker patching cleanly.
		if fp := interactionFingerprint(ix); fp != "" && shouldLoopBreakOnFingerprint(ix) {
			convID := cmp.Or(strings.TrimSpace(ix.SessionID), strings.TrimSpace(rec.PersonaSessionID))
			migratedOld := false
			for oldKey, oldRec := range stNow.Items {
				if oldKey == claimKey || liveIxSet[oldKey] || oldRec.Kind != "interaction" || oldRec.PendingExternalPatch || !oldRec.isReadOnlyLiveConflict() || !oldRec.LoopBreakEligible || oldRec.Fingerprint != fp {
					continue
				}
				if oldRec.ConversationID != "" && convID != "" && oldRec.ConversationID != convID {
					continue
				}
				const loopHint = "⚠️ **检测到重复弹出（已熔断）**：远程拍板未生效并已重新弹出，请直接回到原客户端完成确认；处理后本卡片会自动同步为已处理。"
				if _, _, didMigrate := e.migrateTrackedInteractionOnRotation(oldKey, ix, loopHint); didMigrate {
					migratedOld = true
					break
				}
			}
			if migratedOld {
				continue
			}
		}
		if !e.tryClaimApprovalSendAt(now, claimKey, ix.ID, claimKey) {
			continue
		}
		fa := formatInteractionCardSpec(ix, false)
		fa.conversationID = cmp.Or(strings.TrimSpace(ix.SessionID), strings.TrimSpace(rec.PersonaSessionID))
		fa.fingerprint = interactionFingerprint(ix)
		fa.loopBreakEligible = shouldLoopBreakOnFingerprint(ix)
		if isQueued(ix) {
			if e.commandBot != nil {
				r := globalApprovalRecord{
					Key:                 claimKey,
					Kind:                "interaction",
					Title:               fa.title,
					QuestionID:          ix.ID,
					ConversationID:      fa.conversationID,
					Fingerprint:         fa.fingerprint,
					LoopBreakEligible:   fa.loopBreakEligible,
					AlreadySubmitted:    true,
					RequiresClientClick: true,
					SubmittedAt:         now,
					ExpiresAt:           ix.ExpiresAt,
					SentAt:              now,
				}
				q, wasAutoQueued := stNow.AutoQueued[claimKey]
				if freshSt, fErr := e.approvals(nil); fErr == nil {
					if fq, ok := freshSt.AutoQueued[claimKey]; ok {
						q, wasAutoQueued = fq, true
					}
				}
				if wasAutoQueued && q.Preexisting {
					e.releaseApprovalClaim(claimKey)
					continue
				}
				if wasAutoQueued && !q.Preexisting {
					r.AutoQueuedOrigin = true
					r.AutoQueuedProbes = q.Probes
					if !q.QueuedAt.IsZero() {
						r.SubmittedAt = q.QueuedAt
					}
					if q.expired(now) {
						r.timeout()
					}
				}
				mid, err := e.commandBot.SendCard(ctx, rec.ChatID, r.waitingCard())
				if err == nil {
					r.CardMsgID, r.ChatID = mid, rec.ChatID
					if e.finishSend(ctx, claimKey, r) == nil && !r.AutoQueuedOrigin {
						handled[ix.ID] = true
					}
					continue
				}
			}
			e.releaseApprovalClaim(claimKey)
			continue
		}
		clientOnly, clientGuidance := interactionClientOnlyGuidance(ix)
		if clientOnly || (!fa.isForm && len(fa.options) == 0) {
			// Client-only desktop/screen/elicitation prompt cannot be safely answered from Lark;
			// surface a clear, compact client-handoff card directing the owner to the native client.
			handled[ix.ID] = true
			e.releaseApprovalClaim(claimKey)
			if e.commandBot != nil {
				if strings.TrimSpace(clientGuidance) == "" {
					clientGuidance = "请打开 **Persona 客户端** 处理该终端/表单交互。"
				}
				ixForURL := ix
				if ixForURL.MachineID == "" {
					ixForURL.MachineID = rec.PersonaMachineID
				}
				if ixForURL.SessionID == "" {
					ixForURL.SessionID = rec.PersonaSessionID
				}
				alertCard := buildInteractionClientHandoffCard(fa, ixForURL, clientGuidance, e.cfg.PersonaURL, false)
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
		if fa.isForm {
			sub, ok, extResolved, wbCh := e.askOwnerFormWithSpec(ctx, rec, fa, ix.ID, claimKey, currentSummary, true)
			if extResolved {
				handled[ix.ID] = true
				resolvedAny = true
				continue
			}
			if !ok {
				delete(handled, ix.ID)
				return resolvedAny
			}
			writeErr := e.resolveDetachedFormAnswer(ctx, ix.ID, sub.answers, sub.customNote)
			if terminalApprovalResult(writeErr) {
				now := e.now()
				e.finishUntrackedApproval(ix.ID, writeErr)
				if writeErr == nil && shouldLoopBreakOnFingerprint(ix) {
					if fp := interactionFingerprint(ix); fp != "" {
						e.markRecentlyResolvedFP(now, fp, ix.ID, "", "", fa.title)
					}
				}
				handled[ix.ID] = true
				resolvedAny = resolvedAny || !approvalConflict(writeErr)
			} else if errors.Is(writeErr, persona.ErrInteractionQueued) || errors.Is(writeErr, errDesktopClientClickRequired) {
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
			continue
		}
		ans, ok, extResolved, wbCh := e.askOwnerWithSpec(ctx, rec, fa, ix.ID, claimKey, currentSummary, true)
		if extResolved {
			handled[ix.ID] = true
			resolvedAny = true
			continue
		}
		if !ok {
			delete(handled, ix.ID)
			return resolvedAny
		}
		writeErr := e.resolveDetachedAnswer(ctx, ix.ID, ans)
		if terminalApprovalResult(writeErr) {
			now := e.now()
			e.finishUntrackedApproval(ix.ID, writeErr)
			if writeErr == nil && shouldLoopBreakOnFingerprint(ix) {
				if fp := interactionFingerprint(ix); fp != "" {
					e.markRecentlyResolvedFP(now, fp, ix.ID, "", "", fa.title)
				}
			}
			handled[ix.ID] = true
			resolvedAny = resolvedAny || !approvalConflict(writeErr)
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
		switch e.tryAutoApproveTaskPlan(ctx, pl, e.now()) {
		case autoApproveResolved:
			handled[planID] = true
			resolvedAny = true
			continue
		case autoApproveConflict:
			handled[planID] = true
			continue
		case autoApproveRetryLater:
			continue
		}
		qid := "plan:" + planID
		if !e.tryClaimApprovalSend(qid, qid, qid) {
			continue
		}
		fa := formatTaskPlanCardSpec(pl)
		fa.conversationID = cmp.Or(strings.TrimSpace(pl.ResolvedConversationID()), strings.TrimSpace(rec.PersonaSessionID))
		ans, ok, extResolved, wbCh := e.askOwnerWithSpec(ctx, rec, fa, qid, qid, currentSummary, true)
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

		if terminalApprovalResult(writeErr) {
			e.finishUntrackedApproval(qid, writeErr)
			handled[planID] = true
			resolvedAny = resolvedAny || !approvalConflict(writeErr)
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
	fa := formattedApproval{
		title:    title,
		template: tpl,
		body:     prompt,
		options:  cards.OptionsFromStrings(opts),
	}
	return e.askOwnerWithSpec(ctx, rec, fa, qid, claimKey, progressBody, deferPatch)
}

func (e *Engine) askOwnerWithSpec(ctx context.Context, rec *store.TaskRecord, fa formattedApproval, qid, claimKey, progressBody string, deferPatch bool) (ans string, ok bool, externallyResolved bool, writebackCh chan error) {
	title := fa.title
	optDetails := cards.NormalizeApprovalOptions(fa.options)
	opts := optionValues(optDetails)
	promptSummary := persistPromptSummary(fa.body)

	ch := make(chan string, 1)
	var wbCh chan error
	if deferPatch {
		wbCh = make(chan error, 1)
	}
	var cardSentCh chan struct{}
	if e.commandBot != nil {
		cardSentCh = make(chan struct{})
	}
	pq := &pendingQuestion{
		taskID:            rec.TaskID,
		taskTitle:         rec.Title,
		chatID:            rec.ChatID,
		conversationID:    cmp.Or(strings.TrimSpace(fa.conversationID), strings.TrimSpace(rec.PersonaSessionID)),
		fingerprint:       fa.fingerprint,
		loopBreakEligible: fa.loopBreakEligible,
		cardTitle:         title,
		contextMeta:       fa.contextMeta,
		promptSummary:     promptSummary,
		deadline:          fa.deadline,
		options:           append([]string(nil), opts...),
		optionDetails:     append([]cards.ApprovalOption(nil), optDetails...),
		askedAt:           e.now(),
		answerCh:          ch,
		cardSentCh:        cardSentCh,
		deferPatch:        deferPatch,
		writebackCh:       wbCh,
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
		c := cards.ApprovalCardWithSpec(cards.ApprovalCardSpec{
			Title:       fa.title,
			Subtitle:    fa.subtitle,
			Template:    fa.template,
			Tag:         fa.tag,
			QuestionID:  qid,
			ContextMeta: fa.contextMeta,
			Body:        fa.body,
			Deadline:    fa.deadline,
			Options:     optDetails,
		})
		var cardID string
		var sendErr error
		if rec.RootMessageID != "" {
			cardID, sendErr = e.commandBot.ReplyCard(ctx, rec.RootMessageID, c, true)
		} else if rec.ChatID != "" {
			cardID, sendErr = e.commandBot.SendCard(ctx, rec.ChatID, c)
		}
		if sendErr != nil {
			close(cardSentCh)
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
		close(cardSentCh)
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
								_ = e.commandBot.PatchCard(ctx, cid, cards.AnsweredCardWithSpec(cards.AnsweredCardSpec{
									Title:         title,
									Choice:        "已在 Persona 客户端完成确认",
									ContextMeta:   fa.contextMeta,
									PromptSummary: promptSummary,
									SourceLabel:   "Persona 客户端",
									RecordedAt:    e.now(),
									IsExternal:    true,
								}))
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
							_ = e.commandBot.PatchCard(ctx, cid, cards.AnsweredCardWithSpec(cards.AnsweredCardSpec{
								Title:         title,
								Choice:        "已在 Persona 客户端完成确认",
								ContextMeta:   fa.contextMeta,
								PromptSummary: promptSummary,
								SourceLabel:   "Persona 客户端",
								RecordedAt:    e.now(),
								IsExternal:    true,
							}))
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
		if err := e.checkInteraction(ix); err != nil {
			return err
		}
		switch ix.Kind {
		case "permission":
			allow := strings.HasPrefix(ans, "允许")
			return e.sendInteraction(ctx, ix, map[string]any{"allow": allow, "always": false})
		case "plan":
			approve := strings.HasPrefix(ans, "允许") || strings.HasPrefix(ans, "批准")
			return e.sendInteraction(ctx, ix, map[string]any{"approve": approve})
		case "screen":
			key, dismiss, matched := resolveScreenOptionKey(ix, ans)
			if !matched {
				return errScreenOptionUnmatched
			}
			if dismiss {
				return e.sendInteraction(ctx, ix, map[string]any{"dismiss": true})
			}
			return e.sendInteraction(ctx, ix, map[string]any{"option": key})
		case "question", "":
			key := ix.Summary
			if len(ix.Questions) > 0 {
				if q, ok := ix.Questions[0]["question"].(string); ok && strings.TrimSpace(q) != "" {
					key = strings.TrimSpace(q)
				}
			}
			return e.sendInteraction(ctx, ix, map[string]any{"answers": map[string]string{key: ans}})
		default:
			return errUnsupportedInteractionKind
		}
	}
	return persona.ErrInteractionAlreadyHandled
}

func (e *Engine) resolveDetachedFormAnswer(ctx context.Context, qid string, answers map[string]string, customNote string) error {
	if e.persona == nil || strings.HasPrefix(qid, "sa-") {
		return nil
	}
	if len(answers) == 0 {
		return errFormIncomplete
	}
	ixList, err := e.persona.ListInteractions(ctx)
	if err != nil {
		return err
	}
	for _, ix := range ixList {
		if ix.ID != qid {
			continue
		}
		if err := e.checkInteraction(ix); err != nil {
			return err
		}
		if ix.Kind != "question" && ix.Kind != "" {
			return errUnsupportedInteractionKind
		}
		payload := map[string]any{"answers": answers}
		if note := strings.TrimSpace(customNote); note != "" {
			payload["message"] = note
		}
		return e.sendInteraction(ctx, ix, payload)
	}
	return persona.ErrInteractionAlreadyHandled
}

func (e *Engine) askOwnerFormWithSpec(ctx context.Context, rec *store.TaskRecord, fa formattedApproval, qid, claimKey, progressBody string, deferPatch bool) (sub formAnswerSubmission, ok bool, externallyResolved bool, writebackCh chan error) {
	title := fa.title
	questions := cloneApprovalQuestions(fa.questions)
	promptSummary := persistPromptSummary(fa.body)

	ch := make(chan formAnswerSubmission, 1)
	var wbCh chan error
	if deferPatch {
		wbCh = make(chan error, 1)
	}
	pq := &pendingQuestion{
		taskID:            rec.TaskID,
		taskTitle:         rec.Title,
		chatID:            rec.ChatID,
		conversationID:    cmp.Or(strings.TrimSpace(fa.conversationID), strings.TrimSpace(rec.PersonaSessionID)),
		fingerprint:       fa.fingerprint,
		loopBreakEligible: fa.loopBreakEligible,
		cardTitle:         title,
		contextMeta:       fa.contextMeta,
		promptSummary:     promptSummary,
		deadline:          fa.deadline,
		questions:         questions,
		isForm:            true,
		askedAt:           e.now(),
		formAnswerCh:      ch,
		deferPatch:        deferPatch,
		writebackCh:       wbCh,
	}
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
	e.suspendTaskSlot(rec.TaskID)
	e.patchProgress(ctx, *rec, "等待你在下方表单卡片完成拍板", progressBody)
	if e.commandBot != nil {
		c := cards.ApprovalFormCardWithSpec(cards.ApprovalFormCardSpec{
			Title:       fa.title,
			Subtitle:    fa.subtitle,
			Template:    fa.template,
			Tag:         fa.tag,
			QuestionID:  qid,
			ContextMeta: fa.contextMeta,
			Deadline:    fa.deadline,
			Questions:   questions,
		})
		var cardID string
		var sendErr error
		if rec.RootMessageID != "" {
			cardID, sendErr = e.commandBot.ReplyCard(ctx, rec.RootMessageID, c, true)
		} else if rec.ChatID != "" {
			cardID, sendErr = e.commandBot.SendCard(ctx, rec.ChatID, c)
		}
		if sendErr != nil {
			e.recordGlobalPollError("SendApprovalCard", sendErr, e.now())
			e.resumeTaskSlot(rec.TaskID)
			rec.Status = "running"
			_ = e.store.UpsertTask(*rec)
			return formAnswerSubmission{}, false, false, nil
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
		case got := <-ch:
			e.resumeTaskSlot(rec.TaskID)
			rec.Status = "running"
			_ = e.store.UpsertTask(*rec)
			return got, true, false, wbCh
		case <-ticker.C:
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
								_ = e.commandBot.PatchCard(ctx, cid, cards.AnsweredCardWithSpec(cards.AnsweredCardSpec{
									Title:         title,
									Choice:        "已在 Persona 客户端完成确认",
									ContextMeta:   fa.contextMeta,
									PromptSummary: promptSummary,
									SourceLabel:   "Persona 客户端",
									RecordedAt:    e.now(),
									IsExternal:    true,
								}))
							}
							e.resumeTaskSlot(rec.TaskID)
							rec.Status = "running"
							_ = e.store.UpsertTask(*rec)
							return formAnswerSubmission{}, false, true, nil
						}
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
			return formAnswerSubmission{}, false, false, nil
		}
	}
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
	var matchedPQ *pendingQuestion
	var matchedCh chan string
	var writebackCh chan error
	var cardSentCh chan struct{}
	var deferPatch bool
	var cardMsgID, cardTitle, contextMeta, promptSummary, chatID, deadline string
	var conversationID, fingerprint string
	var loopBreakEligible bool
	var opts []string
	var optDetails []cards.ApprovalOption
	for qid, pq := range e.pendingQ {
		if pq.taskID == taskID && !pq.claimed && !e.resolvingQIDs[qid] && pq.answerCh != nil {
			pq.claimed = true
			delete(e.pendingQ, qid)
			matchedQID = qid
			matchedPQ = pq
			matchedCh = pq.answerCh
			writebackCh = pq.writebackCh
			cardSentCh = pq.cardSentCh
			deferPatch = pq.deferPatch
			cardMsgID = pq.cardMsgID
			chatID = pq.chatID
			conversationID = pq.conversationID
			fingerprint = pq.fingerprint
			loopBreakEligible = pq.loopBreakEligible
			cardTitle = pq.cardTitle
			contextMeta = pq.contextMeta
			promptSummary = pq.promptSummary
			deadline = pq.deadline
			opts = append([]string(nil), pq.options...)
			optDetails = append([]cards.ApprovalOption(nil), pq.optionDetails...)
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
	resolveCardMsgID := func(waitCtx context.Context) string {
		if cardMsgID != "" || cardSentCh == nil || matchedPQ == nil {
			return cardMsgID
		}
		select {
		case <-cardSentCh:
		case <-waitCtx.Done():
		}
		e.mu.Lock()
		cardMsgID = matchedPQ.cardMsgID
		e.mu.Unlock()
		return cardMsgID
	}
	pctx := approvalPatchContext{
		chatID:            chatID,
		conversationID:    conversationID,
		fingerprint:       fingerprint,
		loopBreakEligible: loopBreakEligible,
		contextMeta:       contextMeta,
		promptSummary:     promptSummary,
		deadline:          deadline,
		options:           resolveStructuredOptions(optDetails, opts),
		sourceLabel:       "Lark 话题回复",
		recordedAt:        e.now(),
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
		cardMsgID = resolveCardMsgID(patchCtx)
		_ = e.finalizeApprovalCardPatchWithContext(patchCtx, cardMsgID, cardTitle, matchedQID, text, opts, pctx, writeErr)
		return true
	}
	patchCtx, patchCancel := context.WithTimeout(context.Background(), defaultCardPatchTimeout)
	defer patchCancel()
	cardMsgID = resolveCardMsgID(patchCtx)
	if e.commandBot != nil && cardMsgID != "" {
		optKey, matchedTitle, matchedDesc, matched := cards.MatchApprovalOption(pctx.options, text)
		choiceText := text
		if matched && matchedTitle != "" {
			choiceText = matchedTitle
		}
		_ = e.commandBot.PatchCard(context.Background(), cardMsgID, cards.AnsweredCardWithSpec(cards.AnsweredCardSpec{
			Title:             cardTitle,
			Choice:            choiceText,
			ChoiceDescription: matchedDesc,
			OptionKey:         optKey,
			ContextMeta:       contextMeta,
			PromptSummary:     promptSummary,
			SourceLabel:       "Lark 话题回复",
			RecordedAt:        e.now(),
		}))
	}
	return true
}
