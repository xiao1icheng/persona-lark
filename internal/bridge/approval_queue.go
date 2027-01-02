// Author: xiaolicheng
package bridge

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/persona"
)

func isQueued(ix persona.Interaction) bool {
	return ix.Queued || ix.QueuedDurable || ix.Code == "answer_queued" ||
		ix.AnswerDelivery == "queued" || ix.Status == "queued" || ix.Status == "answer_queued"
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
	var receipt *persona.APIError
	if payload["message"] != nil || errors.As(err, &receipt) && (receipt.QueuePreexisting || receipt.StatusCode == http.StatusConflict) {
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
	var r globalApprovalRecord
	chat := e.resolveGlobalApprovalTargetChat()
	_, err := e.approvals(func(st *globalApprovalsState) error {
		key := "ix:" + qid
		var exists bool
		r, exists = st.Items[key]
		if !exists {
			r = globalApprovalRecord{Key: key, Kind: "interaction", ChatID: chat, Title: title, QuestionID: qid, CardMsgID: mid, SentAt: e.now()}
		}
		if r.PendingExternalPatch || mid != "" && mid != r.CardMsgID {
			return persona.ErrInteractionAlreadyHandled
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
		r.AlreadySubmitted, r.RequiresClientClick, r.NeedsPatch = true, true, true
		r.Options, r.OptionDetails, r.Questions, r.IsForm = nil, nil, nil, false
		st.Items[key] = r
		return nil
	})
	return r, err
}

func (e *Engine) checkInteraction(ix persona.Interaction) error {
	key := "ix:" + ix.ID
	if p, ok := e.pendingAutoQueuedForKey(key); ok {
		if p.PendingTerminal {
			return persona.ErrInteractionAlreadyHandled
		}
		if p.Preexisting {
			return &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: http.StatusConflict, Cause: persona.ErrInteractionQueued, QueuePreexisting: true}
		}
		// Never allow bypass while an unpersisted 202 receipt is still pending durable write.
		return queuedAnswer{error: persona.ErrInteractionQueued, expires: ix.ExpiresAt}
	}
	st, err := e.approvals(nil)
	if err != nil {
		return err
	}
	if _, closed := st.Terminal[key]; closed {
		return persona.ErrInteractionAlreadyHandled
	}
	if q, queued := st.AutoQueued[key]; queued {
		if q.Preexisting {
			return &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: http.StatusConflict, Cause: persona.ErrInteractionQueued, QueuePreexisting: true}
		}
		if !q.Fallback && !q.expired(e.now()) {
			return queuedAnswer{error: persona.ErrInteractionQueued, expires: ix.ExpiresAt}
		}
	}
	r := st.Items[key]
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

func (r *globalApprovalRecord) timeout() {
	if !r.blocked() {
		r.TimedOut = true
		// An in-flight rejection still needs the concurrent revocation reason.
		if !r.RequiresClientClick || r.Receipt != "unknown" {
			r.DegradeReason = "queued_timeout"
		}
	}
}

func (e *Engine) watchQueue(ctx context.Context, r globalApprovalRecord, now time.Time) {
	prev := r
	if now.Sub(r.SubmittedAt) >= approvalWait || r.Kind != "task_need" && expiredApproval(r, now) {
		r.timeout()
	}
	if r.NeedsPatch || r.TimedOut != prev.TimedOut || r.DegradeReason != prev.DegradeReason {
		e.refreshDecision(ctx, prev, r)
	}
}

func (e *Engine) queueResult(ctx context.Context, qid, mid, title string, result error) error {
	r, err := e.rememberQueue(qid, mid, title, result)
	if err != nil {
		return err
	}
	return errors.Join(persona.ErrInteractionQueued, e.patchDecision(ctx, r))
}

// A card may disappear before the server acknowledges its round. Keep just the
// two identity anchors, earliest deadline and submission evidence across cards.
const maxRounds = 4096

var errRoundCapacity = errors.New("拍板轮次锁已满，已暂停发卡与提交")

type roundLock struct {
	Task, Round, Since, Deadline, Block, Receipt, Hash string
	Submitted, Closed                                  time.Time
	Reassign                                           bool
	FirstOnly                                          bool `json:"first_only,omitempty"` // Retired phase-one timestamps cannot claim later rounds.
}

func confirmedReceipt(s string) bool { return s == "delivered" || s == "queued" }

func (g *roundLock) unresolved() bool { return !g.Submitted.IsZero() && !confirmedReceipt(g.Receipt) }

// A closed card is not proof of a closed round. Reconcile even after the card
// disappeared. Only a complete task list or a verified later ask can retire it.
func (g *roundLock) finished(t persona.TaskSummary, x persona.LiveTaskAsk, prev globalApprovalRecord) bool {
	if !g.Closed.IsZero() || t.Duplicate || g.unresolved() {
		return false
	}
	if t.IsTerminal() {
		return true
	}
	if x.Token == "" || x.Block == "conflict" || olderRound(g.Round, x.Token) {
		return false
	}
	if g.Round != "" && g.Round == x.Token || g.Round == "" && g.Since == x.Since {
		return x.Closed && g.Since == x.Since && g.Block != "conflict"
	}
	before, _ := time.Parse(time.RFC3339Nano, g.Since)
	after, _ := time.Parse(time.RFC3339Nano, x.Since)
	return olderRound(x.Token, g.Round) || !before.IsZero() && after.After(before) ||
		g.Round != "" && g.Round == prev.Round && strings.Contains(x.Token, "#") && !sameRound(prev, x)
}

func anchors(r globalApprovalRecord) (string, string) {
	_, token, _ := strings.Cut(r.Key, "@")
	token = cmp.Or(r.Round, token)
	since := persona.CanonicalTime(r.Since)
	if !strings.Contains(token, "#") {
		return "", cmp.Or(since, persona.CanonicalTime(token))
	}
	return token, since
}

func (g *roundLock) matches(id, since string) bool {
	if g.Round != "" && id != "" {
		return g.Round == id
	}
	return g.Since != "" && g.Since == since && (!g.FirstOnly || id == "" || strings.HasSuffix(id, "#1"))
}

// Match the submission time and action when several rounds share a legacy timestamp.
func (g *roundLock) covers(r globalApprovalRecord) bool {
	return g != nil && g.Task == r.TaskID && g.matches(anchors(r)) &&
		g.Submitted.Equal(r.SubmittedAt) && g.Reassign == r.Reassign
}

func (st *globalApprovalsState) guard(r *globalApprovalRecord, now time.Time) (*roundLock, error) {
	if r.Kind != "task_need" {
		return nil, nil
	}
	if len(st.Rounds) > maxRounds {
		return nil, errRoundCapacity
	}
	id, since := anchors(*r)
	if id == "" && since == "" {
		if r.AlreadySubmitted {
			return nil, errApprovalChanged
		}
		r.disable("unconfirmed_round")
		return nil, nil
	}
	key := roundLock{Task: r.TaskID, Since: since, Round: id, FirstOnly: r.PendingExternalPatch && id == ""}
	var g *roundLock
	for _, v := range st.Rounds {
		if v == nil {
			return nil, errApprovalChanged
		}
		if v.Task != key.Task || !v.matches(id, since) || !key.matches(v.Round, v.Since) {
			continue
		}
		if g != nil {
			r.disable("unconfirmed_round")
			return nil, errApprovalChanged
		}
		g = v
	}
	if g == nil {
		st.Rounds = slices.DeleteFunc(st.Rounds, func(v *roundLock) bool {
			if v.unresolved() || v.Closed.IsZero() || now.Sub(v.Closed) <= 7*24*time.Hour {
				return false
			}
			for _, c := range st.Items {
				if c.TaskID == v.Task && v.matches(anchors(c)) {
					return false
				}
			}
			return true
		})
		if len(st.Rounds) >= maxRounds {
			return nil, errRoundCapacity
		}
		g = &key
		st.Rounds = append(st.Rounds, g)
	}
	if g.Round == "" && id != "" {
		g.Round, g.FirstOnly = id, false
		for k, c := range st.Items {
			if cid, at := anchors(c); c.Kind == "task_need" && c.TaskID == g.Task && cid == "" && at == since {
				c.Round = id
				st.Items[k] = c
			}
		}
	}
	g.Since = cmp.Or(g.Since, since)
	if g.Round != id || g.Since != since {
		// A weaker identity can inherit the lock but cannot change its evidence.
		r.Round, r.Since, r.ExpiresAt = g.Round, g.Since, g.Deadline
		r.disable("unconfirmed_round")
	}
	if g.Block == "" && r.blocked() || r.DegradeReason == "conflict" {
		g.Block = r.DegradeReason
	}
	expiry, err := time.Parse(time.RFC3339Nano, r.ExpiresAt)
	known, _ := time.Parse(time.RFC3339Nano, g.Deadline)
	if err == nil && (known.IsZero() || expiry.Before(known)) {
		g.Deadline = persona.CanonicalTime(r.ExpiresAt)
	}
	if !confirmedReceipt(g.Receipt) && g.Deadline != "" && (err != nil || expiry.After(known) && !known.IsZero() || !expiry.After(now)) {
		r.disable("unconfirmed_round")
	}
	r.ExpiresAt = g.Deadline
	if r.AlreadySubmitted && g.Submitted.IsZero() {
		g.Submitted, g.Hash, g.Reassign, g.Receipt = cmp.Or(r.SubmittedAt, now), r.ChoiceHash, r.Reassign, r.Receipt
	}
	if !g.Submitted.IsZero() {
		r.AlreadySubmitted, r.SubmittedAt, r.ChoiceHash, r.Reassign, r.Receipt = true, g.Submitted, g.Hash, g.Reassign, g.Receipt
		r.SupervisorTargetVerified = false
		if now.Sub(g.Submitted) >= approvalWait || r.TimedOut {
			r.timeout()
		}
	}
	if g.Block != "" {
		r.disable(g.Block)
	} else if !g.Closed.IsZero() {
		r.disable("inactive_round")
	}
	return g, nil
}
