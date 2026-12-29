// Author: xiaolicheng
package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/persona"
)

func isQueued(ix persona.Interaction) bool {
	return ix.AnswerDelivery == "queued" || ix.Status == "queued"
}

func expiredApproval(r globalApprovalRecord, now time.Time) bool {
	if r.AlreadySubmitted && now.Sub(r.SubmittedAt) >= approvalWait {
		return true
	}
	if r.ExpiresAt == "" {
		return false
	}
	expiry, err := time.Parse(time.RFC3339Nano, r.ExpiresAt)
	return err != nil || !now.Before(expiry)
}

type queuedAnswer struct {
	error
	expires, hash string
}

func (q queuedAnswer) Unwrap() error { return q.error }

// Hash the actual submitted values, never form positions or free-text input.
func (e *Engine) sendInteraction(ctx context.Context, ix persona.Interaction, payload map[string]any) error {
	err := e.persona.ResolveInteraction(ctx, ix.ID, payload)
	if !errors.Is(err, persona.ErrInteractionQueued) {
		return err
	}
	q := queuedAnswer{error: err, expires: ix.ExpiresAt}
	if _, status := persona.ClassifyError(err); status == http.StatusConflict || payload["message"] != nil {
		return q
	}
	fa := formatInteractionCardSpec(ix, false)
	if answers, ok := payload["answers"].(map[string]string); ok {
		if !fa.isForm {
			for _, opt := range fa.options {
				if answers[fa.questionKey] == opt.Value {
					q.hash = safeAuditRef(opt.Value)
				}
			}
			return q
		}
		for _, question := range fa.questions {
			if len(question.Options) == 0 {
				return q
			}
		}
	}
	data, _ := json.Marshal(payload)
	sum := sha256.Sum256(data)
	q.hash = fmt.Sprintf("%x", sum[:16])
	return q
}

// Queue ownership is unknown on a pre-existing queue (including legacy 409).
// Remember only that submission is locked, never the attempted answer or note.
func (e *Engine) rememberQueue(qid, mid, title string, result error) (globalApprovalRecord, error) {
	e.globalApprovalsMu.Lock()
	defer e.globalApprovalsMu.Unlock()
	st := e.loadGlobalApprovalsState()
	key := "ix:" + qid
	r, exists := st.Items[key]
	if !exists {
		r = globalApprovalRecord{Key: key, Kind: "interaction", Title: title, QuestionID: qid, CardMsgID: mid, SentAt: e.now()}
	}
	if r.PendingExternalPatch {
		return r, persona.ErrInteractionAlreadyHandled
	}
	if !r.AlreadySubmitted {
		r.SubmittedAt = e.now()
		var queued queuedAnswer
		if errors.As(result, &queued) {
			r.ChoiceHash = queued.hash
			r.ExpiresAt = queued.expires
		}
		r.DegradeReason = ""
	}
	r.AlreadySubmitted, r.RequiresClientClick = true, true
	r.Options, r.OptionDetails, r.Questions, r.IsForm = nil, nil, nil, false
	st.Items[key] = r
	return r, e.saveGlobalApprovalsState(st)
}

func (e *Engine) checkInteraction(ix persona.Interaction) error {
	r := e.snapshotGlobalApprovalsState().Items["ix:"+ix.ID]
	if r.AlreadySubmitted || isQueued(ix) {
		return queuedAnswer{error: persona.ErrInteractionQueued, expires: ix.ExpiresAt}
	}
	if r.PendingExternalPatch || expiredApproval(globalApprovalRecord{ExpiresAt: ix.ExpiresAt}, e.now()) {
		return persona.ErrInteractionAlreadyHandled
	}
	if client, _ := interactionClientOnlyGuidance(ix); client || r.RequiresClientClick {
		return errDesktopClientClickRequired
	}
	return nil
}

func (e *Engine) watchQueue(ctx context.Context, r globalApprovalRecord, now time.Time) {
	if expiredApproval(r, now) {
		r.DegradeReason = "queued_timeout"
	}
	if r.NeedsPatch || r.DegradeReason == "queued_timeout" {
		e.refreshDecision(ctx, r)
	}
}

func (e *Engine) queueResult(ctx context.Context, qid, mid, title string, result error) error {
	r, err := e.rememberQueue(qid, mid, title, result)
	if err != nil {
		return err
	}
	if e.commandBot != nil && r.CardMsgID != "" {
		if err = e.commandBot.PatchCard(ctx, r.CardMsgID, r.waitingCard()); err != nil {
			e.globalApprovalsMu.Lock()
			defer e.globalApprovalsMu.Unlock()
			st := e.loadGlobalApprovalsState()
			if cur, ok := st.Items[r.Key]; ok && cur.AlreadySubmitted {
				cur.NeedsPatch = true
				st.Items[r.Key] = cur
				return errors.Join(persona.ErrInteractionQueued, e.saveGlobalApprovalsState(st))
			}
		}
	}
	return persona.ErrInteractionQueued
}
