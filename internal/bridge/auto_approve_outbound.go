// Author: xiaolicheng
package bridge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

const maxAutoApproveOutboundAttempts = 2

type autoApproveResult int

const (
	autoApproveNotMatched autoApproveResult = iota
	autoApproveResolved
	autoApproveRetryLater
	autoApproveFallbackManual
	autoApproveClaimed
	autoApproveConflict
)

const autoApprovalWriteTimeout = 15 * time.Second

func isPreexistingQueuedError(err error) bool {
	if !errors.Is(err, persona.ErrInteractionQueued) {
		return false
	}
	var api *persona.APIError
	return errors.As(err, &api) && api != nil && (api.QueuePreexisting || api.StatusCode == http.StatusConflict)
}

func (e *Engine) pendingAutoQueuedForKey(key string) (autoQueuedApproval, bool) {
	if key == "" {
		return autoQueuedApproval{}, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	p, ok := e.pendingAutoQueued[key]
	return p, ok
}

func (e *Engine) rememberPendingAutoQueuedPersist(ixID string, now time.Time, preexisting bool, minProbes int) {
	key := approvalKey(ixID)
	if now.IsZero() {
		now = e.now()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pendingAutoQueued == nil {
		e.pendingAutoQueued = map[string]autoQueuedApproval{}
	}
	prev := e.pendingAutoQueued[key]
	if prev.PendingTerminal {
		return
	}
	if preexisting || prev.Preexisting {
		ts := prev.QueuedAt
		if ts.IsZero() {
			ts = now
		}
		e.pendingAutoQueued[key] = autoQueuedApproval{
			QueuedAt:    ts,
			Probes:      maxAutoQueuedProbes,
			Preexisting: true,
		}
	} else {
		probes := prev.Probes + 1
		if minProbes > probes {
			probes = minProbes
		}
		if probes < 1 {
			probes = 1
		}
		e.pendingAutoQueued[key] = autoQueuedApproval{
			QueuedAt: now,
			Probes:   probes,
			Fallback: false,
		}
	}
	delete(e.autoApproveFailures, ixID)
	delete(e.autoApprovePermFailures, ixID)
}

func (e *Engine) rememberPendingTerminalPersist(ixID, cardMsgID string, conflict, external bool, now time.Time) {
	key := approvalKey(ixID)
	if now.IsZero() {
		now = e.now()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pendingAutoQueued == nil {
		e.pendingAutoQueued = map[string]autoQueuedApproval{}
	}
	cardRef := ""
	if strings.TrimSpace(cardMsgID) != "" {
		cardRef = safeAuditRef(cardMsgID)
	}
	e.pendingAutoQueued[key] = autoQueuedApproval{
		QueuedAt:         now,
		Probes:           maxAutoQueuedProbes,
		PendingTerminal:  true,
		TerminalConflict: conflict,
		TerminalExternal: external,
		TerminalCardRef:  cardRef,
	}
	delete(e.autoApproveFailures, ixID)
	delete(e.autoApprovePermFailures, ixID)
}

type pendingTerminalCardPatch struct {
	ixID       string
	rec        globalApprovalRecord
	isExternal bool
	at         time.Time
}

func (e *Engine) patchAutoApprovedTerminalCard(ctx context.Context, ixID string, rec globalApprovalRecord, isExternal bool, now time.Time) {
	if e.commandBot == nil || strings.TrimSpace(rec.CardMsgID) == "" {
		return
	}
	title := rec.Title
	if title == "" {
		title = "操作审批"
	}
	choice := "已在后台自动放行"
	source := "自动放行"
	if isExternal {
		choice = "已在 Persona 客户端完成确认"
		source = "Persona 客户端"
	}
	e.patchAnsweredCardReliable(ctx, ixID, rec.CardMsgID, cards.AnsweredCardWithSpec(cards.AnsweredCardSpec{
		Title:         title,
		Choice:        choice,
		ContextMeta:   rec.ContextMeta,
		PromptSummary: rec.PromptSummary,
		SourceLabel:   source,
		RecordedAt:    now,
		IsExternal:    isExternal,
	}), false)
}

func (e *Engine) flushPendingAutoQueuedPersist(ctx context.Context) {
	if e.store == nil {
		return
	}
	e.mu.Lock()
	if len(e.pendingAutoQueued) == 0 {
		e.mu.Unlock()
		return
	}
	snapshot := make(map[string]autoQueuedApproval, len(e.pendingAutoQueued))
	hasPendingTerminal := false
	for k, v := range e.pendingAutoQueued {
		snapshot[k] = v
		if v.PendingTerminal {
			hasPendingTerminal = true
		}
	}
	e.mu.Unlock()

	if hasPendingTerminal && ctx != nil && e.needsPreWriteTerminalLivenessSync() {
		e.preSyncTerminalLiveness(ctx, e.now())
	}

	var updatedItems []globalApprovalRecord
	var terminalPatches []pendingTerminalCardPatch
	e.globalApprovalsMu.Lock()
	_, err := e.approvals(func(st *globalApprovalsState) error {
		pruneSafeAutoQueued(st)
		for key, pending := range snapshot {
			if pending.PendingTerminal {
				ts := pending.QueuedAt
				if ts.IsZero() {
					ts = e.now()
				}
				if rec, hadItem := st.Items[key]; hadItem && strings.TrimSpace(rec.CardMsgID) != "" {
					ixID := rec.QuestionID
					if ixID == "" {
						ixID = strings.TrimPrefix(key, "ix:")
					}
					terminalPatches = append(terminalPatches, pendingTerminalCardPatch{
						ixID:       ixID,
						rec:        rec,
						isExternal: pending.TerminalExternal || pending.TerminalConflict,
						at:         ts,
					})
				}
				delete(st.Items, key)
				delete(st.AutoQueued, key)
				if st.Terminal == nil {
					st.Terminal = make(map[string]approvalTerminal)
				}
				if _, already := st.Terminal[key]; !already {
					st.Terminal[key] = approvalTerminal{
						At:       ts.Unix(),
						Conflict: pending.TerminalConflict,
						CardRef:  pending.TerminalCardRef,
					}
				}
				continue
			}
			if _, closed := st.Terminal[key]; closed {
				continue
			}
			if rec, tracked := st.Items[key]; tracked {
				if rec.AutoQueuedOrigin && rec.AlreadySubmitted && !rec.PendingExternalPatch && !rec.blocked() {
					if pending.Preexisting {
						rec.AlreadySubmitted = false
						rec.AutoQueuedOrigin = false
						rec.AutoQueuedPreexisting = true
						rec.SubmittedAt = pending.QueuedAt
						rec.TimedOut = false
						rec.disable("conflict")
						rec.ConflictNoticePending = true
						rec.ConflictNotice = conflictNoticeText(persona.ErrInteractionQueued)
						rec.Questions, rec.IsForm = nil, false
						rec.NeedsPatch = true
					} else {
						if pending.Probes > rec.AutoQueuedProbes {
							rec.AutoQueuedProbes = pending.Probes
						} else if rec.AutoQueuedProbes < 1 {
							rec.AutoQueuedProbes = 1
						}
						if pending.QueuedAt.After(rec.SubmittedAt) {
							rec.SubmittedAt = pending.QueuedAt
						}
						rec.TimedOut = false
						rec.DegradeReason = ""
						rec.NeedsPatch = true
					}
					st.Items[key] = rec
					updatedItems = append(updatedItems, rec)
				}
				continue
			}
			if st.AutoQueued == nil {
				st.AutoQueued = make(map[string]autoQueuedApproval)
			}
			prev := st.AutoQueued[key]
			if pending.Preexisting || prev.Preexisting {
				ts := prev.QueuedAt
				if ts.IsZero() {
					ts = pending.QueuedAt
				}
				st.AutoQueued[key] = autoQueuedApproval{
					QueuedAt:    ts,
					Probes:      maxAutoQueuedProbes,
					Preexisting: true,
				}
			} else {
				probes := prev.Probes
				if pending.Probes > probes {
					probes = pending.Probes
				}
				if probes < 1 {
					probes = 1
				}
				ts := prev.QueuedAt
				if pending.QueuedAt.After(ts) {
					ts = pending.QueuedAt
				}
				st.AutoQueued[key] = autoQueuedApproval{
					QueuedAt: ts,
					Probes:   probes,
					Fallback: prev.Fallback,
				}
			}
		}
		return nil
	})
	e.globalApprovalsMu.Unlock()
	if err != nil {
		return
	}
	e.mu.Lock()
	for k, sent := range snapshot {
		if cur, ok := e.pendingAutoQueued[k]; ok && cur.equal(sent) {
			delete(e.pendingAutoQueued, k)
		}
	}
	e.mu.Unlock()
	if ctx != nil {
		for _, item := range updatedItems {
			_ = e.patchDecision(ctx, item)
		}
		for _, tp := range terminalPatches {
			e.patchAutoApprovedTerminalCard(ctx, tp.ixID, tp.rec, tp.isExternal, tp.at)
		}
	}
}

func (e *Engine) countReservedAutoQueuedLocked(st globalApprovalsState) int {
	reserved := map[string]bool{}
	alreadyCounted := func(k string) bool {
		if _, closed := st.Terminal[k]; closed {
			return true
		}
		if rec, tracked := st.Items[k]; tracked {
			return isRetirableAutoQueuedItem(rec)
		}
		_, queued := st.AutoQueued[k]
		return queued
	}
	for k := range e.autoApprovalInFlight {
		if !alreadyCounted(k) {
			reserved[k] = true
		}
	}
	for k, p := range e.pendingAutoQueued {
		if p.PendingTerminal {
			continue
		}
		if !alreadyCounted(k) {
			reserved[k] = true
		}
	}
	return len(reserved)
}

// Serialize the durable check and claim with card sends, but never hold the
// locks across a Hub request. The fast, global and active-turn polls race here.
func (e *Engine) claimAutoApproval(ctx context.Context, qid string, now time.Time, failures map[string]int, limit int) (autoApproveResult, int) {
	if ctx.Err() != nil || e.LeaderEpoch() == store.StandbyEpoch || e.store != nil && !e.store.WriteGateStatus().Open {
		return autoApproveRetryLater, 0
	}
	e.flushPendingAutoQueuedPersist(ctx)
	key := approvalKey(qid)
	e.globalApprovalsMu.Lock()
	var st globalApprovalsState
	existingSlot := false
	nextProbes := 1
	if e.store != nil {
		var err error
		st, err = e.approvals(nil)
		if err != nil {
			e.globalApprovalsMu.Unlock()
			if p, ok := e.pendingAutoQueuedForKey(key); ok {
				if p.PendingTerminal {
					if p.TerminalConflict {
						return autoApproveConflict, 0
					}
					return autoApproveResolved, 0
				}
				if p.Preexisting {
					return autoApproveConflict, 0
				}
				return autoApproveRetryLater, 0
			}
			return autoApproveRetryLater, 0
		}
		if terminal, ok := st.Terminal[key]; ok {
			e.globalApprovalsMu.Unlock()
			if terminal.Conflict {
				return autoApproveConflict, 0
			}
			return autoApproveResolved, 0
		}
		if rec, ok := st.Items[key]; ok {
			if rec.AutoQueuedOrigin && rec.AlreadySubmitted && !rec.PendingExternalPatch && !rec.blocked() {
				existingSlot = true
				if !rec.SubmittedAt.IsZero() && now.Sub(rec.SubmittedAt) < approvalWait {
					e.globalApprovalsMu.Unlock()
					return autoApproveRetryLater, 0
				}
				if rec.AutoQueuedProbes >= maxAutoQueuedProbes {
					e.globalApprovalsMu.Unlock()
					return autoApproveFallbackManual, 0
				}
				if rec.AutoQueuedProbes+1 > nextProbes {
					nextProbes = rec.AutoQueuedProbes + 1
				}
			} else {
				e.globalApprovalsMu.Unlock()
				return autoApproveNotMatched, 0
			}
		} else if q, ok := st.AutoQueued[key]; ok {
			existingSlot = true
			if q.Preexisting {
				e.globalApprovalsMu.Unlock()
				return autoApproveConflict, 0
			}
			if q.Fallback {
				e.globalApprovalsMu.Unlock()
				return autoApproveFallbackManual, 0
			}
			if !q.expired(now) {
				e.globalApprovalsMu.Unlock()
				return autoApproveRetryLater, 0
			}
			if q.Probes >= maxAutoQueuedProbes {
				transitioned := false
				_, err := e.approvals(func(st *globalApprovalsState) error {
					cur, exists := st.AutoQueued[key]
					if !exists || cur.Fallback || cur.Preexisting {
						return nil
					}
					cur.Fallback = true
					st.AutoQueued[key] = cur
					transitioned = true
					return nil
				})
				e.globalApprovalsMu.Unlock()
				if err != nil {
					return autoApproveRetryLater, 0
				}
				if transitioned {
					_ = e.store.AddAudit("global_approval_poll_error", fmt.Sprintf("自动审批排队超期未消费，转人工确认（ref=%s probes=%d）", safeAuditRef(qid), q.Probes))
				}
				return autoApproveFallbackManual, 0
			}
			if q.Probes+1 > nextProbes {
				nextProbes = q.Probes + 1
			}
		}
	}
	e.mu.Lock()
	e.pruneRecentlyResolvedLocked(now)
	if p, hasPending := e.pendingAutoQueued[key]; hasPending {
		e.mu.Unlock()
		e.globalApprovalsMu.Unlock()
		if p.PendingTerminal {
			if p.TerminalConflict {
				return autoApproveConflict, 0
			}
			return autoApproveResolved, 0
		}
		if p.Preexisting {
			return autoApproveConflict, 0
		}
		return autoApproveRetryLater, 0
	}
	if e.isRecentlyResolvedLocked(key, now) || e.isRecentlyResolvedLocked(qid, now) {
		e.mu.Unlock()
		e.globalApprovalsMu.Unlock()
		return autoApproveResolved, 0
	}
	if failures[strings.TrimPrefix(qid, "plan:")] >= limit {
		e.mu.Unlock()
		e.globalApprovalsMu.Unlock()
		return autoApproveFallbackManual, 0
	}
	if _, pending := e.pendingQ[qid]; pending || e.claimingQIDs[key] || e.resolvingQIDs[qid] || e.resolvingQIDs[key] {
		e.mu.Unlock()
		e.globalApprovalsMu.Unlock()
		return autoApproveRetryLater, 0
	}
	isNewAutoSlot := e.store != nil && !strings.HasPrefix(qid, "plan:") && !existingSlot
	if isNewAutoSlot && autoQueuedActiveCount(st)+e.countReservedAutoQueuedLocked(st) >= maxApprovalTerminals {
		e.mu.Unlock()
		e.globalApprovalsMu.Unlock()
		// Backpressure: never evict in-flight auto_queued guards or overshoot
		// maxApprovalTerminals across concurrent polls; hand off to manual confirmation.
		e.recordGlobalPollError("ResolveInteraction(auto)", errors.New("auto_queued capacity reached"), now)
		return autoApproveFallbackManual, 0
	}
	if e.claimingQIDs == nil {
		e.claimingQIDs = map[string]bool{}
	}
	if e.resolvingQIDs == nil {
		e.resolvingQIDs = map[string]bool{}
	}
	e.claimingQIDs[key] = true
	e.resolvingQIDs[qid] = true
	if isNewAutoSlot {
		if e.autoApprovalInFlight == nil {
			e.autoApprovalInFlight = map[string]bool{}
		}
		e.autoApprovalInFlight[key] = true
	}
	e.mu.Unlock()
	e.globalApprovalsMu.Unlock()
	return autoApproveClaimed, nextProbes
}

func (e *Engine) releaseAutoApproval(qid string) {
	key := approvalKey(qid)
	e.mu.Lock()
	delete(e.claimingQIDs, key)
	delete(e.resolvingQIDs, qid)
	delete(e.autoApprovalInFlight, key)
	e.mu.Unlock()
}

func (e *Engine) recordAutoQueuedApproval(ixID string, now time.Time, preexisting bool, minProbes int) (*globalApprovalRecord, int, error) {
	intendedProbes := minProbes
	if intendedProbes < 1 {
		intendedProbes = 1
	}
	if preexisting {
		intendedProbes = maxAutoQueuedProbes
	}
	if e.store == nil {
		return nil, intendedProbes, nil
	}
	if now.IsZero() {
		now = e.now()
	}
	key := approvalKey(ixID)
	var updatedItem *globalApprovalRecord
	e.globalApprovalsMu.Lock()
	defer e.globalApprovalsMu.Unlock()
	_, err := e.approvals(func(st *globalApprovalsState) error {
		pruneSafeAutoQueued(st)
		if _, closed := st.Terminal[key]; closed {
			return nil
		}
		if rec, tracked := st.Items[key]; tracked {
			if rec.AutoQueuedOrigin && rec.AlreadySubmitted && !rec.PendingExternalPatch && !rec.blocked() {
				if preexisting {
					rec.AlreadySubmitted = false
					rec.AutoQueuedOrigin = false
					rec.AutoQueuedPreexisting = true
					rec.SubmittedAt = now
					rec.TimedOut = false
					rec.disable("conflict")
					rec.ConflictNoticePending = true
					rec.ConflictNotice = conflictNoticeText(persona.ErrInteractionQueued)
					rec.Questions, rec.IsForm = nil, false
					rec.NeedsPatch = true
					intendedProbes = maxAutoQueuedProbes
				} else {
					rec.AutoQueuedProbes++
					if minProbes > rec.AutoQueuedProbes {
						rec.AutoQueuedProbes = minProbes
					}
					if rec.AutoQueuedProbes < 1 {
						rec.AutoQueuedProbes = 1
					}
					intendedProbes = rec.AutoQueuedProbes
					rec.SubmittedAt = now
					rec.TimedOut = false
					rec.DegradeReason = ""
					rec.NeedsPatch = true
				}
				st.Items[key] = rec
				cp := rec
				updatedItem = &cp
			}
			return nil
		}
		if st.AutoQueued == nil {
			st.AutoQueued = make(map[string]autoQueuedApproval)
		}
		if preexisting {
			st.AutoQueued[key] = autoQueuedApproval{
				QueuedAt:    now,
				Probes:      maxAutoQueuedProbes,
				Preexisting: true,
			}
			intendedProbes = maxAutoQueuedProbes
			return nil
		}
		prev := st.AutoQueued[key]
		if prev.Preexisting {
			intendedProbes = maxAutoQueuedProbes
			return nil
		}
		probes := prev.Probes + 1
		if minProbes > probes {
			probes = minProbes
		}
		if probes < 1 {
			probes = 1
		}
		intendedProbes = probes
		st.AutoQueued[key] = autoQueuedApproval{
			QueuedAt: now,
			Probes:   probes,
			Fallback: false,
		}
		return nil
	})
	if err != nil && !preexisting {
		if st, rErr := e.approvals(nil); rErr == nil {
			if rec, ok := st.Items[key]; ok && rec.AutoQueuedProbes+1 > intendedProbes {
				intendedProbes = rec.AutoQueuedProbes + 1
			} else if q, ok := st.AutoQueued[key]; ok && q.Probes+1 > intendedProbes {
				intendedProbes = q.Probes + 1
			}
		}
	}
	return updatedItem, intendedProbes, err
}

func (e *Engine) completeAutoApprovedTrackedItem(ctx context.Context, ixID string, writeErr error, now time.Time) {
	if now.IsZero() {
		now = e.now()
	}
	key := approvalKey(ixID)
	st := e.loadGlobalApprovalsState()
	if rec, ok := st.Items[key]; ok && rec.AutoQueuedOrigin && rec.AlreadySubmitted && !rec.PendingExternalPatch {
		if err := e.finishApproval(ixID, rec.CardMsgID, &rec, writeErr, now); err != nil {
			e.auditGlobalApprovalError(ixID, err)
			e.rememberPendingTerminalPersist(ixID, rec.CardMsgID, approvalConflict(writeErr), writeErr != nil, now)
			return
		}
		e.patchAutoApprovedTerminalCard(ctx, ixID, rec, writeErr != nil, now)
		return
	}
	if err := e.finishApproval(ixID, "", nil, writeErr, now); err != nil {
		e.auditGlobalApprovalError(ixID, err)
		e.rememberPendingTerminalPersist(ixID, "", approvalConflict(writeErr), writeErr != nil, now)
	}
}

func (e *Engine) markAutoQueuedFallback(ixID string) bool {
	if e.store == nil {
		return false
	}
	key := approvalKey(ixID)
	e.globalApprovalsMu.Lock()
	defer e.globalApprovalsMu.Unlock()
	wasQueued := false
	_, _ = e.approvals(func(st *globalApprovalsState) error {
		if rec, tracked := st.Items[key]; tracked && rec.AutoQueuedOrigin && rec.AlreadySubmitted && !rec.PendingExternalPatch {
			wasQueued = true
			if rec.AutoQueuedProbes < maxAutoQueuedProbes {
				rec.AutoQueuedProbes = maxAutoQueuedProbes
				st.Items[key] = rec
			}
			return nil
		}
		q, ok := st.AutoQueued[key]
		if !ok {
			return nil
		}
		wasQueued = true
		if q.Fallback || q.Preexisting {
			return nil
		}
		q.Fallback = true
		st.AutoQueued[key] = q
		return nil
	})
	return wasQueued
}

func (e *Engine) autoApprovalFailed(source, id string, failures map[string]int, limit int, err error, now time.Time) autoApproveResult {
	wasQueued := false
	if !strings.HasPrefix(source, "StartTaskPlan") {
		wasQueued = e.markAutoQueuedFallback(id)
	}
	kind, code := persona.ClassifyError(err)
	if approvalConflict(err) || errors.Is(err, persona.ErrInteractionConflict) || errors.Is(err, persona.ErrPlanStillPending) {
		// The fast poll must also yield to the next manual pass, without a second POST.
		e.mu.Lock()
		failures[id] = limit
		e.mu.Unlock()
		// Poll diagnostics are throttled per source. Each manual handoff needs its own audit.
		if e.store != nil {
			_ = e.store.AddAudit("global_approval_poll_error", fmt.Sprintf("自动审批转人工（source=%s ref=%s kind=%s status=%d）", sanitizePollSource(source), safeAuditRef(id), kind, code))
		}
		return autoApproveFallbackManual
	}
	e.recordGlobalPollError(source, err, now)
	e.mu.Lock()
	defer e.mu.Unlock()
	if kind == persona.ErrKindTimeout || kind == persona.ErrKindCanceled {
		// The Hub may already have accepted this write. Re-read before
		// falling back to manual confirmation, never auto-submit it again.
		failures[id] = limit
		return autoApproveRetryLater
	}
	if wasQueued {
		failures[id] = limit
		return autoApproveFallbackManual
	}
	failures[id]++
	if failures[id] >= limit {
		return autoApproveFallbackManual
	}
	return autoApproveRetryLater
}

func (e *Engine) effectiveAutoApproveOutbound() config.AutoApproveOutboundConfig {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg.EffectiveAutoApproveOutbound()
}

func inspectToolInputMedia(input map[string]any) (hasMedia bool, invalid bool) {
	if input == nil {
		return false, false
	}
	for _, key := range []string{"image", "file"} {
		v, exists := input[key]
		if !exists || v == nil {
			continue
		}
		s, ok := v.(string)
		if !ok {
			// Fail closed on unexpected non-string types for media keys.
			return true, true
		}
		if strings.TrimSpace(s) != "" {
			hasMedia = true
		}
	}
	return hasMedia, false
}

func isASCIIAlphaNum(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

// matchesBlockedNameToken performs a case-insensitive boundary-aware match for a protected name.
// For names of length >= 5, a following uppercase ASCII letter (CamelCase like "AliceChen") is
// also treated as a boundary so concatenated names cannot bypass protection, while short aliases
// avoid false positives on unrelated English words (e.g. "ali" in "valid").
func matchesBlockedNameToken(haystack string, blockedNames []string) bool {
	if strings.TrimSpace(haystack) == "" || len(blockedNames) == 0 {
		return false
	}
	lowerHay := strings.ToLower(haystack)
	for _, raw := range blockedNames {
		needle := strings.ToLower(strings.TrimSpace(raw))
		if len([]rune(needle)) < 2 {
			continue
		}
		firstRune, _ := utf8.DecodeRuneInString(needle)
		lastRune, _ := utf8.DecodeLastRuneInString(needle)
		needleStartsAlphaNum := isASCIIAlphaNum(firstRune)
		needleEndsAlphaNum := isASCIIAlphaNum(lastRune)
		needleRunes := len([]rune(needle))

		searchFrom := 0
		for searchFrom < len(lowerHay) {
			idx := strings.Index(lowerHay[searchFrom:], needle)
			if idx < 0 {
				break
			}
			absStart := searchFrom + idx
			absEnd := absStart + len(needle)

			leftOK := true
			if needleStartsAlphaNum && absStart > 0 {
				prevRune, _ := utf8.DecodeLastRuneInString(lowerHay[:absStart])
				if isASCIIAlphaNum(prevRune) {
					leftOK = false
				}
			}
			rightOK := true
			if needleEndsAlphaNum && absEnd < len(lowerHay) {
				nextLowerRune, _ := utf8.DecodeRuneInString(lowerHay[absEnd:])
				if isASCIIAlphaNum(nextLowerRune) {
					rightOK = false
					// Allow CamelCase boundary for longer full names (e.g. "AliceChen") when original byte length aligns.
					if needleRunes >= 5 && len(haystack) == len(lowerHay) && absEnd < len(haystack) {
						origNext, _ := utf8.DecodeRuneInString(haystack[absEnd:])
						if origNext >= 'A' && origNext <= 'Z' {
							rightOK = true
						}
					}
				}
			}
			if leftOK && rightOK {
				return true
			}
			_, step := utf8.DecodeRuneInString(lowerHay[absStart:])
			if step <= 0 {
				step = 1
			}
			searchFrom = absStart + step
		}
	}
	return false
}

// containsExplicitAtBlockedName reports whether text contains an explicit @ / ＠ mention of any
// protected name (ignoring ordinary email addresses like ops@example.com).
func containsExplicitAtBlockedName(text string, blockedNames []string) bool {
	if strings.TrimSpace(text) == "" || len(blockedNames) == 0 {
		return false
	}
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == '@' || r == '＠' {
			// Skip email addresses where an ASCII alphanumeric character immediately precedes '@'.
			isEmail := false
			if r == '@' && i > 0 {
				prev, _ := utf8.DecodeLastRuneInString(text[:i])
				if isASCIIAlphaNum(prev) {
					isEmail = true
				}
			}
			if !isEmail {
				rest := text[i+size:]
				// Allow optional horizontal spaces / NBSP / zero-width chars right after '@' (e.g. "@ Alice").
				trimmed := strings.TrimLeftFunc(rest, func(ch rune) bool {
					return ch == ' ' || ch == '\t' || ch == '\u00a0' || ch == '\u200b' || ch == '\ufeff'
				})
				if trimmed != "" {
					lowerTrimmed := strings.ToLower(trimmed)
					for _, raw := range blockedNames {
						needle := strings.ToLower(strings.TrimSpace(raw))
						if len([]rune(needle)) < 2 {
							continue
						}
						if !strings.HasPrefix(lowerTrimmed, needle) {
							continue
						}
						end := len(needle)
						if end == len(lowerTrimmed) {
							return true
						}
						lastRune, _ := utf8.DecodeLastRuneInString(needle)
						if !isASCIIAlphaNum(lastRune) {
							return true
						}
						nextLower, _ := utf8.DecodeRuneInString(lowerTrimmed[end:])
						if !isASCIIAlphaNum(nextLower) {
							return true
						}
						if len([]rune(needle)) >= 5 && len(trimmed) == len(lowerTrimmed) && end < len(trimmed) {
							origNext, _ := utf8.DecodeRuneInString(trimmed[end:])
							if origNext >= 'A' && origNext <= 'Z' {
								return true
							}
						}
					}
				}
			}
		}
		i += size
	}
	return false
}

// mentionsHitBlocked inspects structured ToolInput["mentions"].
// Fails closed (returns blocked=true) if mentions is present with an unexpected schema, or if
// any mention matches blockedUsers (by exact id) or blockedNames (by display name).
func mentionsHitBlocked(input map[string]any, blockedUsers map[string]bool, blockedNames []string) bool {
	if input == nil {
		return false
	}
	raw, exists := input["mentions"]
	if !exists || raw == nil {
		return false
	}
	checkItem := func(m map[string]any) bool {
		if m == nil {
			return true
		}
		if idVal, hasID := m["id"]; hasID && idVal != nil {
			idStr, ok := idVal.(string)
			if !ok {
				return true
			}
			if blockedUsers[strings.TrimSpace(idStr)] {
				return true
			}
		}
		if nameVal, hasName := m["name"]; hasName && nameVal != nil {
			nameStr, ok := nameVal.(string)
			if !ok {
				return true
			}
			if matchesBlockedNameToken(nameStr, blockedNames) {
				return true
			}
		}
		return false
	}

	switch typed := raw.(type) {
	case []any:
		for _, elem := range typed {
			m, ok := elem.(map[string]any)
			if !ok || checkItem(m) {
				return true
			}
		}
		return false
	case []map[string]any:
		for _, m := range typed {
			if checkItem(m) {
				return true
			}
		}
		return false
	default:
		// Unexpected type for mentions -> fail closed.
		return true
	}
}

// extractSummaryTargetHeader returns the first "发给：..." line from the header section of a
// larkx_send / larkx_send_dm summary (strictly before "内容（全文）：" / "内容：" body markers).
func extractSummaryTargetHeader(summary string) string {
	for _, line := range strings.Split(summary, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "内容（全文）：") || strings.HasPrefix(trimmed, "内容：") {
			break
		}
		if strings.HasPrefix(trimmed, "发给：") {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, "发给："))
		}
	}
	return ""
}

// extractSummaryQuotedTitle extracts the 『title』 target from the first line of a larkx_edit or
// larkx_react summary.
func extractSummaryQuotedTitle(summary string) string {
	firstLine := summary
	if idx := strings.IndexByte(summary, '\n'); idx >= 0 {
		firstLine = summary[:idx]
	}
	start := strings.Index(firstLine, "『")
	if start < 0 {
		return ""
	}
	rest := firstLine[start+len("『"):]
	end := strings.Index(rest, "』")
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(rest[:end])
}

func isUnknownDMTarget(target string) bool {
	return strings.Contains(target, "未知私聊") || strings.Contains(target, "还不知道是谁")
}

// looksLikeDirectTitle heuristically distinguishes a 1:1 DM display title from a multi-person
// business group title for larkx_edit / larkx_react summary fallback checks.
func looksLikeDirectTitle(title string) bool {
	t := strings.TrimSpace(title)
	if t == "" {
		return false
	}
	if strings.ContainsAny(t, ",，、") {
		return false
	}
	lower := strings.ToLower(t)
	for _, groupMarker := range []string{"group", " and ", "more", "群", "对接", "专项", "小分队", "沟通", "crm", "tech"} {
		if strings.Contains(lower, groupMarker) {
			return false
		}
	}
	// Strip control chars; unusually long titles are group descriptions.
	cleanLen := 0
	for _, r := range t {
		if !unicode.IsControl(r) {
			cleanLen++
		}
	}
	return cleanLen <= 48
}

// normalizeOutboundLarkxTool strips known trusted MCP namespaces (mcp__persona__, mcp__larkx__,
// mcp__jarvis__) from a tool name while remaining fail-closed for arbitrary unknown prefixes.
func normalizeOutboundLarkxTool(raw string) string {
	s := strings.TrimSpace(raw)
	for _, prefix := range []string{"mcp__persona__", "mcp__larkx__", "mcp__jarvis__"} {
		if strings.HasPrefix(s, prefix) {
			return strings.TrimPrefix(s, prefix)
		}
	}
	return s
}

// matchAutoApproveOutboundAllowlist evaluates an interaction against explicit opt-in allowlist
// rules. Every check fails closed: only exact larkx_send permission prompts targeting a
// whitelisted chat ID (and matching optional session title filters, with no media attachments
// unless explicitly allowed) return ok=true.
func matchAutoApproveOutboundAllowlist(cfg config.AutoApproveOutboundConfig, ix persona.Interaction) (string, string, bool) {
	if len(cfg.Rules) == 0 {
		return "", "", false
	}
	tool := normalizeOutboundLarkxTool(ix.ToolName)
	if tool != "larkx_send" {
		return "", "", false
	}
	rawChat, ok := ix.ToolInput["chat"].(string)
	if !ok {
		return "", "", false
	}
	chatID := strings.TrimSpace(rawChat)
	if chatID == "" {
		return "", "", false
	}
	hasMedia, invalidMedia := inspectToolInputMedia(ix.ToolInput)
	if invalidMedia {
		return "", "", false
	}
	if !hasMedia {
		rawText, ok := ix.ToolInput["text"].(string)
		if !ok || strings.TrimSpace(rawText) == "" {
			return "", "", false
		}
	} else if textVal, exists := ix.ToolInput["text"]; exists && textVal != nil {
		if _, ok := textVal.(string); !ok {
			return "", "", false
		}
	}
	sessionTitle := strings.TrimSpace(ix.SessionTitle)
	if sessionTitle == "" {
		sessionTitle = strings.TrimSpace(ix.TaskTitle)
	}

	for _, rule := range cfg.Rules {
		rTool := strings.TrimSpace(rule.ToolName)
		if rTool == "" {
			rTool = "larkx_send"
		}
		if rTool != "larkx_send" || tool != rTool {
			continue
		}
		rChat := strings.TrimSpace(rule.ChatID)
		if rChat == "" || rChat == "*" || chatID != rChat {
			continue
		}
		if hasMedia && !rule.AllowMedia {
			continue
		}
		if len(rule.SessionTitleContains) > 0 {
			matchedTitle := false
			for _, sub := range rule.SessionTitleContains {
				needle := strings.TrimSpace(sub)
				if needle != "" && strings.Contains(sessionTitle, needle) {
					matchedTitle = true
					break
				}
			}
			if !matchedTitle {
				continue
			}
		}
		return rTool, chatID, true
	}
	return "", "", false
}

// matchAutoApproveOutboundBlocklist evaluates an interaction under blocklist mode:
// explicitly allowed Feishu tools auto-approve UNLESS targeting a protected user/chat,
// an unknown DM, a protected DM display name, or explicitly mentioning a protected user/name.
func matchAutoApproveOutboundBlocklist(cfg config.AutoApproveOutboundConfig, ix persona.Interaction) (string, string, bool) {
	tool := normalizeOutboundLarkxTool(ix.ToolName)
	if !config.IsValidOutboundBlocklistTool(tool) {
		return "", "", false
	}
	toolAllowed := false
	for _, t := range cfg.AllowedTools {
		if strings.TrimSpace(t) == tool {
			toolAllowed = true
			break
		}
	}
	if !toolAllowed {
		return "", "", false
	}

	blockedUsers := make(map[string]bool, len(cfg.BlockedUserIDs))
	for _, id := range cfg.BlockedUserIDs {
		if s := strings.TrimSpace(id); s != "" {
			blockedUsers[s] = true
		}
	}
	blockedChats := make(map[string]bool, len(cfg.BlockedChatIDs))
	for _, id := range cfg.BlockedChatIDs {
		if s := strings.TrimSpace(id); s != "" {
			blockedChats[s] = true
		}
	}
	blockedNames := make([]string, 0, len(cfg.BlockedNames))
	for _, n := range cfg.BlockedNames {
		if s := strings.ToLower(strings.TrimSpace(n)); len([]rune(s)) >= 2 {
			blockedNames = append(blockedNames, s)
		}
	}
	// Fail closed if blocklist has no protection entries at all.
	if len(blockedUsers)+len(blockedChats)+len(blockedNames) == 0 {
		return "", "", false
	}
	requireConfirmOnAt := cfg.EffectiveRequireConfirmOnAt()

	switch tool {
	case "larkx_send":
		rawChat, ok := ix.ToolInput["chat"].(string)
		if !ok {
			return "", "", false
		}
		chatID := strings.TrimSpace(rawChat)
		if chatID == "" {
			return "", "", false
		}
		hasMedia, invalidMedia := inspectToolInputMedia(ix.ToolInput)
		if invalidMedia || (hasMedia && !cfg.AllowMedia) {
			return "", "", false
		}
		var text string
		if textVal, exists := ix.ToolInput["text"]; exists && textVal != nil {
			s, ok := textVal.(string)
			if !ok {
				return "", "", false
			}
			text = s
		}
		if !hasMedia && strings.TrimSpace(text) == "" {
			return "", "", false
		}
		if blockedChats[chatID] {
			return "", "", false
		}
		// Fallback guard on summary target line for unknown/new DM chats.
		if targetHeader := extractSummaryTargetHeader(ix.Summary); targetHeader != "" {
			if isUnknownDMTarget(targetHeader) {
				return "", "", false
			}
			if strings.Contains(targetHeader, "〔私聊〕") || strings.Contains(strings.ToLower(targetHeader), "[dm]") {
				dmName := strings.TrimSpace(strings.TrimSuffix(targetHeader, "〔私聊〕"))
				if matchesBlockedNameToken(dmName, blockedNames) {
					return "", "", false
				}
			}
		}
		if requireConfirmOnAt {
			if mentionsHitBlocked(ix.ToolInput, blockedUsers, blockedNames) {
				return "", "", false
			}
			if containsExplicitAtBlockedName(text, blockedNames) {
				return "", "", false
			}
		}
		return tool, chatID, true

	case "larkx_send_dm":
		rawUser, ok := ix.ToolInput["user"].(string)
		if !ok {
			return "", "", false
		}
		userID := strings.TrimSpace(rawUser)
		if userID == "" {
			return "", "", false
		}
		hasMedia, invalidMedia := inspectToolInputMedia(ix.ToolInput)
		if invalidMedia || (hasMedia && !cfg.AllowMedia) {
			return "", "", false
		}
		var text string
		if textVal, exists := ix.ToolInput["text"]; exists && textVal != nil {
			s, ok := textVal.(string)
			if !ok {
				return "", "", false
			}
			text = s
		}
		if !hasMedia && strings.TrimSpace(text) == "" {
			return "", "", false
		}
		if blockedUsers[userID] {
			return "", "", false
		}
		if targetHeader := extractSummaryTargetHeader(ix.Summary); targetHeader != "" {
			if isUnknownDMTarget(targetHeader) {
				return "", "", false
			}
			dmName := strings.TrimSpace(strings.TrimSuffix(targetHeader, "〔私聊〕"))
			if matchesBlockedNameToken(dmName, blockedNames) {
				return "", "", false
			}
		}
		return tool, userID, true

	case "larkx_edit":
		rawChat, ok := ix.ToolInput["chat"].(string)
		if !ok {
			return "", "", false
		}
		chatID := strings.TrimSpace(rawChat)
		rawMsgID, ok := ix.ToolInput["message_id"].(string)
		if !ok || strings.TrimSpace(rawMsgID) == "" {
			return "", "", false
		}
		text, ok := ix.ToolInput["text"].(string)
		if !ok || strings.TrimSpace(text) == "" {
			return "", "", false
		}
		if chatID == "" || blockedChats[chatID] {
			return "", "", false
		}
		if title := extractSummaryQuotedTitle(ix.Summary); title != "" {
			if isUnknownDMTarget(title) || (looksLikeDirectTitle(title) && matchesBlockedNameToken(title, blockedNames)) {
				return "", "", false
			}
		}
		if requireConfirmOnAt {
			if mentionsHitBlocked(ix.ToolInput, blockedUsers, blockedNames) {
				return "", "", false
			}
			if containsExplicitAtBlockedName(text, blockedNames) {
				return "", "", false
			}
		}
		return tool, chatID, true

	case "larkx_react":
		rawChat, ok := ix.ToolInput["chat"].(string)
		if !ok {
			return "", "", false
		}
		chatID := strings.TrimSpace(rawChat)
		rawMsgID, ok := ix.ToolInput["message_id"].(string)
		if !ok || strings.TrimSpace(rawMsgID) == "" {
			return "", "", false
		}
		rawKey, ok := ix.ToolInput["key"].(string)
		if !ok || strings.TrimSpace(rawKey) == "" {
			return "", "", false
		}
		if _, ok := ix.ToolInput["active"].(bool); !ok {
			return "", "", false
		}
		if chatID == "" || blockedChats[chatID] {
			return "", "", false
		}
		if title := extractSummaryQuotedTitle(ix.Summary); title != "" {
			if isUnknownDMTarget(title) || (looksLikeDirectTitle(title) && matchesBlockedNameToken(title, blockedNames)) {
				return "", "", false
			}
		}
		return tool, chatID, true
	}

	return "", "", false
}

// matchAutoApproveOutbound evaluates an interaction against the configured outbound auto-approval policy.
func matchAutoApproveOutbound(cfg config.AutoApproveOutboundConfig, ix persona.Interaction) (string, string, bool) {
	if !cfg.Enabled {
		return "", "", false
	}
	if strings.TrimSpace(ix.ID) == "" || isQueued(ix) {
		return "", "", false
	}
	if !strings.EqualFold(strings.TrimSpace(ix.Kind), "permission") {
		return "", "", false
	}
	if ix.ToolInput == nil {
		return "", "", false
	}
	switch cfg.EffectiveMode() {
	case config.AutoApproveOutboundModeBlocklist:
		return matchAutoApproveOutboundBlocklist(cfg, ix)
	case config.AutoApproveOutboundModeAllowlist:
		return matchAutoApproveOutboundAllowlist(cfg, ix)
	default:
		return "", "", false
	}
}

// tryAutoApproveOutbound resolves an eligible outbound permission interaction directly against
// Persona Hub without sending a Lark confirmation card to the owner.
// Honors leader epoch fencing and the emergency WriteGate; degrades to manual approval after
// repeated resolution failures so messages are never silently dropped.
func (e *Engine) tryAutoApproveOutbound(ctx context.Context, ix persona.Interaction, now time.Time) autoApproveResult {
	if e.persona == nil {
		return autoApproveNotMatched
	}
	if now.IsZero() {
		now = e.now()
	}
	cfg := e.effectiveAutoApproveOutbound()
	toolName, targetRef, matched := matchAutoApproveOutbound(cfg, ix)
	if !matched {
		return autoApproveNotMatched
	}

	result, nextProbes := e.claimAutoApproval(ctx, ix.ID, now, e.autoApproveFailures, maxAutoApproveOutboundAttempts)
	if result != autoApproveClaimed {
		return result
	}
	defer e.releaseAutoApproval(ix.ID)

	writeCtx, cancel := context.WithTimeout(ctx, autoApprovalWriteTimeout)
	defer cancel()
	err := e.persona.ResolveInteraction(writeCtx, ix.ID, map[string]any{"allow": true})
	if terminalApprovalResult(err) {
		e.completeAutoApprovedTrackedItem(ctx, ix.ID, err, now)
		e.mu.Lock()
		delete(e.autoApproveFailures, ix.ID)
		e.mu.Unlock()
		if approvalConflict(err) {
			return autoApproveConflict
		}
		if err == nil {
			if e.store != nil {
				_ = e.store.AddAudit("auto_approve_outbound", fmt.Sprintf("按外发策略自动放行（mode=%s tool=%s target=%s ref=%s）", cfg.EffectiveMode(), toolName, safeAuditRef(targetRef), safeAuditRef(ix.ID)))
			}
			fmt.Fprintf(os.Stderr, "[bridge] auto-approved outbound interaction mode=%s ref=%s tool=%s target=%s\n", cfg.EffectiveMode(), safeAuditRef(ix.ID), toolName, safeAuditRef(targetRef))
		}
		return autoApproveResolved
	}
	if isPreexistingQueuedError(err) {
		updatedItem, intendedProbes, recErr := e.recordAutoQueuedApproval(ix.ID, now, true, maxAutoQueuedProbes)
		if recErr != nil {
			e.auditGlobalApprovalError(ix.ID, recErr)
			e.rememberPendingAutoQueuedPersist(ix.ID, now, true, intendedProbes)
		} else {
			e.mu.Lock()
			delete(e.autoApproveFailures, ix.ID)
			e.mu.Unlock()
			if updatedItem != nil {
				_ = e.patchDecision(ctx, *updatedItem)
			}
		}
		if e.store != nil {
			kind, code := persona.ClassifyError(err)
			_ = e.store.AddAudit("global_approval_poll_error", fmt.Sprintf("自动审批遇既有排队回执已去重锁定（source=ResolveInteraction(auto) ref=%s kind=%s status=%d）", safeAuditRef(ix.ID), kind, code))
		}
		return autoApproveConflict
	}
	if errors.Is(err, persona.ErrInteractionQueued) {
		updatedItem, intendedProbes, recErr := e.recordAutoQueuedApproval(ix.ID, now, false, nextProbes)
		if recErr != nil {
			e.auditGlobalApprovalError(ix.ID, recErr)
			e.rememberPendingAutoQueuedPersist(ix.ID, now, false, intendedProbes)
		} else {
			e.mu.Lock()
			delete(e.autoApproveFailures, ix.ID)
			e.mu.Unlock()
			if updatedItem != nil {
				_ = e.patchDecision(ctx, *updatedItem)
			}
		}
		return autoApproveRetryLater
	}

	return e.autoApprovalFailed("ResolveInteraction(auto)", ix.ID, e.autoApproveFailures, maxAutoApproveOutboundAttempts, err, now)
}

// RunOutboundAutoApprovePass performs a lightweight local-only scan of Persona Hub interactions
// and auto-approves only those matching the outbound auto-approval policy. Non-matching prompts
// (e.g. protected contacts or ask_user questions) are untouched for the normal approval pipeline.
func (e *Engine) RunOutboundAutoApprovePass(ctx context.Context, now time.Time) int {
	if e.persona == nil {
		return 0
	}
	cfg := e.effectiveAutoApproveOutbound()
	if !cfg.Enabled {
		return 0
	}
	if e.LeaderEpoch() == store.StandbyEpoch {
		return 0
	}
	if e.store != nil && !e.store.WriteGateStatus().Open {
		return 0
	}
	e.flushPendingAutoQueuedPersist(ctx)
	var initialState globalApprovalsState
	var hasInitialState bool
	if e.store != nil {
		if st, sErr := e.approvals(nil); sErr == nil {
			initialState = st
			hasInitialState = true
		}
	}
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	ixList, err := e.persona.ListInteractions(listCtx)
	cancel()
	if err != nil {
		return 0
	}
	if now.IsZero() {
		now = e.now()
	}
	if hasInitialState && (len(initialState.AutoQueued) > 0 || len(initialState.Terminal) > 0) {
		liveIx := make(map[string]bool, len(ixList))
		for _, ix := range ixList {
			if strings.TrimSpace(ix.ID) == "" || isNoiseScreenInteraction(ix) {
				continue
			}
			liveIx["ix:"+ix.ID] = true
		}
		if len(initialState.Terminal) > 0 {
			e.syncTerminalLiveness(initialState.Terminal, liveIx, true, nil, false, now)
		}
		if len(initialState.AutoQueued) > 0 {
			e.retireAbsentAutoQueued(initialState.AutoQueued, liveIx, now)
		}
	}
	resolved := 0
	for _, ix := range ixList {
		if hasInitialState && strings.TrimSpace(ix.ID) != "" {
			key := approvalKey(ix.ID)
			if _, closed := initialState.Terminal[key]; closed {
				continue
			}
			if q, queued := initialState.AutoQueued[key]; queued && (q.Preexisting || (!q.Fallback && !q.expired(now))) {
				continue
			}
		}
		if e.tryAutoApproveOutbound(ctx, ix, now) == autoApproveResolved {
			resolved++
		}
	}
	return resolved
}

// StartOutboundAutoApproveLoop runs a fast loopback-only poll so auto-approved outbound sends
// and auto-approved pending task plans resolve within ~1.5s even for detached/background or
// Persona-App-initiated conversations.
func (e *Engine) StartOutboundAutoApproveLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 1500 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := e.now()
			e.RunOutboundAutoApprovePass(ctx, now)
			e.RunPermissionAutoApprovePass(ctx, now)
			e.RunTaskPlanAutoApprovePass(ctx, now)
		}
	}
}

func (e *Engine) pruneAutoApproveFailures(liveIDs map[string]bool) {
	e.mu.Lock()
	for id := range e.autoApproveFailures {
		if !liveIDs[id] {
			delete(e.autoApproveFailures, id)
		}
	}
	e.mu.Unlock()
}
