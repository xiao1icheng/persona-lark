// Author: xiaolicheng
package persona

import (
	"fmt"
	"strings"
	"time"
)

// An omitted restriction inherits evidence from another source. Explicit
// contradictory permissions and malformed wire values never authorize a write.
type GrantFlag uint8

const (
	GrantAbsent GrantFlag = iota
	GrantNo
	GrantYes
	GrantInvalid
)

func (g *GrantFlag) UnmarshalJSON(b []byte) error {
	switch string(b) {
	case "true":
		*g = GrantYes
	case "false":
		*g = GrantNo
	default:
		*g = GrantInvalid
	}
	return nil
}
func (g GrantFlag) MarshalJSON() ([]byte, error) {
	return []byte([...]string{"null", "false", "true", "null"}[g]), nil
}
func (g *GrantFlag) merge(next GrantFlag) bool {
	if next != GrantAbsent {
		if *g != GrantAbsent && *g != next {
			return false
		}
		*g = next
	}
	return *g != GrantInvalid
}
func CanonicalTime(v string) string {
	if at, err := time.Parse(time.RFC3339Nano, v); err == nil {
		return at.UTC().Format(time.RFC3339Nano)
	}
	return v
}

type TaskAskSources struct {
	AskID         string    `json:"ask_id,omitempty"`
	Round         int       `json:"round,omitempty"`
	ActiveAsk     *TaskAsk  `json:"active_ask,omitempty"`
	Ask           *TaskAsk  `json:"ask,omitempty"`
	Asks          []TaskAsk `json:"asks,omitempty"`
	InteractionID string    `json:"interaction_id,omitempty"`
}

type TaskAsk struct {
	ID            string             `json:"id,omitempty"`
	AskID         string             `json:"ask_id,omitempty"`
	Round         int                `json:"round"`
	Status        string             `json:"status,omitempty"`
	State         string             `json:"state,omitempty"`
	Question      string             `json:"question,omitempty"`
	Options       []TaskReviewOption `json:"options,omitempty"`
	GrantsExecute GrantFlag          `json:"grants_execute,omitempty"`
	InteractionID string             `json:"interaction_id,omitempty"`
	AnsweredAt    string             `json:"answered_at,omitempty"`
	ExpiresAt     string             `json:"expires_at,omitempty"`
	Accepted      bool               `json:"accepted,omitempty"`
	Void          bool               `json:"void,omitempty"`
	Voided        bool               `json:"voided,omitempty"`
}

type LiveTaskAsk struct {
	Token, Since, Reason, InteractionID, ExpiresAt, Block string
	Review                                                TaskReview
	Closed, Accepted                                      bool
}

func (a TaskAsk) token() string {
	id := a.AskID
	if id == "" {
		id = a.ID
	}
	if id == "" || strings.TrimSpace(id) != id || strings.ContainsAny(id, "@#") || a.ID != "" && id != a.ID || a.Round <= 0 {
		return ""
	}
	return fmt.Sprintf("%s#%d", id, a.Round)
}

func (a TaskAsk) outcome(now time.Time) string {
	result, void := "", a.Void || a.Voided
	if a.ExpiresAt != "" {
		expiry, err := time.Parse(time.RFC3339Nano, a.ExpiresAt)
		if err != nil || expiry.IsZero() {
			return "invalid"
		}
		void = void || !expiry.After(now)
	}
	if a.AnsweredAt != "" {
		at, err := time.Parse(time.RFC3339Nano, a.AnsweredAt)
		if err != nil || at.After(now) || at.IsZero() {
			return "invalid"
		}
	}
	for _, raw := range []string{a.Status, a.State} {
		v := strings.ToLower(strings.TrimSpace(raw))
		switch v {
		case "":
			continue
		case "pending", "active", "open", "waiting", "asked", "needs_user", "needs_you":
			v = "open"
		case "accepted", "already_answered":
		case "answered", "resolved":
			v = "answered"
		case "expired", "void", "voided", "withdrawn", "cancelled", "canceled", "dismissed", "rejected", "closed":
			void = true
			continue
		case "conflict":
			return "invalid"
		default:
			v = "invalid"
		}
		if result != "" && result != v {
			if v == "already_answered" || result == "already_answered" {
				return "invalid"
			}
			v = "invalid"
		}
		result = v
	}
	if void {
		if result == "already_answered" {
			return "invalid"
		}
		return "void"
	}
	if a.Accepted || a.AnsweredAt != "" {
		switch result {
		case "open", "invalid":
			return "invalid"
		case "":
			result = "answered"
		}
		if a.Accepted && result == "answered" {
			return "accepted"
		}
	}
	return result
}

// ResolveLiveTaskAsk checks same-round review restrictions even for structured asks.
// Reviews can supply the options only when neither endpoint reports a structured ask.
func ResolveLiveTaskAsk(t TaskSummary, d *TaskDetail, now time.Time) LiveTaskAsk {
	x := LiveTaskAsk{Reason: "unconfirmed_round"}
	if t.Needs != nil {
		x.Since = CanonicalTime(t.Needs.Since)
	}
	if d == nil || t.Duplicate || strings.Contains(t.ID, "@") || t.ID == "" || t.ID != d.Task.ID ||
		t.IsTerminal() || !IsDecisionPhase(t.Phase) || !IsDecisionPhase(d.Task.Phase) ||
		isNonZeroTimestamp(d.Task.DoneAt) || isNonZeroTimestamp(d.Task.CancelledAt) {
		return x
	}
	var detailSince string
	if d.Task.Needs != nil {
		detailSince = d.Task.Needs.Since
	}
	if CanonicalTime(detailSince) != x.Since {
		return x
	}
	since, err := time.Parse(time.RFC3339Nano, x.Since)
	if x.Since != "" && (err != nil || since.IsZero()) {
		return x
	}
	var current, history []TaskAsk
	var reviews []TaskReview
	var detailReview, anyReview bool
	sources := [2][]TaskAskSources{{t.TaskAskSources}, {d.Task.TaskAskSources, d.TaskAskSources}}
	for i, group := range [2][]*TaskSupervision{{t.Supervision}, {d.Task.Supervision, d.Supervision}} {
		for _, sv := range group {
			if sv != nil {
				sources[i] = append(sources[i], sv.TaskAskSources)
				anyReview = anyReview || len(sv.Reviews) > 0
				for _, rv := range sv.Reviews {
					at, err := time.Parse(time.RFC3339Nano, rv.At)
					if err == nil && !since.IsZero() && at.Equal(since) {
						reviews = append(reviews, rv)
						detailReview = detailReview || i == 1
					}
				}
			}
		}
	}
	link := func(id string) bool {
		if id == "" {
			return true
		}
		id = strings.TrimPrefix(id, "ix:")
		if id == "" || strings.TrimSpace(id) != id || x.InteractionID != "" && x.InteractionID != id {
			return false
		}
		x.InteractionID = id
		return true
	}
	// The two endpoints must agree on the latest round they each report.
	var latest [2]int
	for i, n := range []*TaskNeeds{t.Needs, d.Task.Needs} {
		if n != nil {
			if strings.HasPrefix(n.Kind, "ix:") && !link(n.Kind) {
				return x
			}
			sources[i] = append(sources[i], TaskAskSources{AskID: n.AskID, Round: n.Round, InteractionID: n.InteractionID})
		}
		start := len(current)
		for _, src := range sources[i] {
			if src.AskID != "" || src.Round != 0 {
				current = append(current, TaskAsk{AskID: src.AskID, Round: src.Round})
			}
			if !link(src.InteractionID) {
				return x
			}
			for _, a := range []*TaskAsk{src.ActiveAsk, src.Ask} {
				if a != nil {
					current = append(current, *a)
				}
			}
			for _, a := range src.Asks {
				latest[i] = max(latest[i], a.Round)
			}
			history = append(history, src.Asks...)
		}
		for _, a := range current[start:] {
			latest[i] = max(latest[i], a.Round)
		}
	}
	if latest[0] != latest[1] {
		return x
	}
	legacy := len(current)+len(history) == 0
	if legacy {
		if x.Since == "" {
			return x
		}
		x.Token = x.Since
		if !detailReview {
			if !anyReview {
				x.Reason = "missing_options"
			}
			return x
		}
		x.Review = reviews[len(reviews)-1]
		x.Review.Headline = ""
	} else {
		var round int
		for _, a := range current {
			if a.token() == "" || x.Token != "" && a.token() != x.Token {
				x.Token = ""
				return x
			}
			x.Token, round = a.token(), a.Round
		}
		for _, a := range history {
			if a.token() == "" {
				return x
			}
			if a.Round > round {
				if len(current) > 0 {
					return x
				}
				x.Token, round = a.token(), a.Round
			}
		}
		for _, a := range history {
			if a.Round == round {
				if a.token() != x.Token {
					x.Token = ""
					return x
				}
				current = append(current, a)
			}
		}
	}
	structured := len(current)
	conflict, void := false, false
	for _, rv := range reviews {
		conflict = conflict || rv.Verdict != "needs_user" && rv.Verdict != "already_answered"
		question := rv.Question
		if question == "" {
			question = rv.Headline
		}
		current = append(current, TaskAsk{Status: rv.Verdict, Question: question, ExpiresAt: rv.ExpiresAt, Options: rv.Options, GrantsExecute: rv.GrantsExecute})
	}
	var values map[string]TaskReviewOption
	var status string
	var expiry time.Time
	for index, a := range current {
		if !link(a.InteractionID) || strings.HasPrefix(a.AskID, "ix:") && !link(a.AskID) || strings.HasPrefix(a.ID, "ix:") && !link(a.ID) {
			conflict = true
		}
		if !x.Review.GrantsExecute.merge(a.GrantsExecute) {
			conflict = true
		}
		if at, err := time.Parse(time.RFC3339Nano, a.ExpiresAt); err == nil {
			conflict = conflict || !expiry.IsZero() && !at.Equal(expiry)
			if expiry.IsZero() || at.Before(expiry) {
				expiry, x.ExpiresAt = at, CanonicalTime(a.ExpiresAt)
			}
		}
		if st := a.outcome(now); st == "void" {
			void = true
		} else if st != "" {
			conflict = conflict || st == "invalid" || status != "" && st != status
			status = st
		}
		if a.Question != "" {
			conflict = conflict || x.Review.Headline != "" && x.Review.Headline != a.Question
			x.Review.Headline = a.Question
		}
		if a.Options == nil {
			continue
		}
		set := map[string]TaskReviewOption{}
		for _, o := range a.Options {
			if legacy && o.Value == "" {
				o.Value = o.Label
			}
			if _, dup := set[o.Value]; dup || o.Value == "" || strings.TrimSpace(o.Value) != o.Value || o.GrantsExecute == GrantInvalid {
				conflict = true
			}
			if values != nil {
				old, ok := values[o.Value]
				if !ok || old.Label != o.Label || old.LeadsTo != o.LeadsTo || !o.GrantsExecute.merge(old.GrantsExecute) {
					conflict = true
				}
			}
			set[o.Value] = o
		}
		if values != nil && len(set) != len(values) {
			conflict = true
		}
		values = set
		if legacy || index < structured {
			x.Review.Options = append([]TaskReviewOption(nil), a.Options...)
		}
	}
	restricted := 0
	for i, o := range x.Review.Options {
		if legacy && o.Value == "" {
			o.Value = o.Label
		}
		x.Review.Options[i] = values[o.Value]
		if values[o.Value].GrantsExecute == GrantYes {
			restricted++
		}
	}
	switch {
	case conflict || void && status == "already_answered":
		x.Block = "conflict"
	case void:
		x.Block, x.Closed = "inactive_round", true
	case status == "already_answered", status == "accepted", status == "answered":
		x.Block, x.Closed, x.Accepted = "already_answered", status != "already_answered", status == "accepted"
	case x.Review.GrantsExecute == GrantYes || restricted > 0 && restricted == len(values):
		x.Reason = "grants_execute"
	case len(x.Review.Options) == 0:
		x.Reason = "missing_options"
	default:
		x.Reason = ""
	}
	return x
}
