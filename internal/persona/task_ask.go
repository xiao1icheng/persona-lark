// Author: xiaolicheng
package persona

import (
	"fmt"
	"maps"
	"strings"
	"time"
)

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
	GrantsExecute bool               `json:"grants_execute,omitempty"`
	InteractionID string             `json:"interaction_id,omitempty"`
	AnsweredAt    string             `json:"answered_at,omitempty"`
	ExpiresAt     string             `json:"expires_at,omitempty"`
	Accepted      bool               `json:"accepted,omitempty"`
	Void          bool               `json:"void,omitempty"`
	Voided        bool               `json:"voided,omitempty"`
}

type LiveTaskAsk struct {
	Token, Since, Reason, InteractionID string
	Review                              TaskReview
	Closed, Accepted                    bool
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
	result := ""
	for _, status := range []string{a.Status, a.State} {
		var v string
		switch strings.ToLower(strings.TrimSpace(status)) {
		case "":
			continue
		case "pending", "active", "open", "waiting", "asked", "needs_user", "needs_you":
			v = "open"
		case "accepted":
			v = "accepted"
		case "answered", "resolved":
			v = "answered"
		case "expired", "void", "voided", "withdrawn", "cancelled", "canceled", "dismissed", "rejected", "closed":
			return "void"
		default:
			v = "invalid"
		}
		if result != "" && result != v {
			v = "invalid"
		}
		result = v
	}
	if a.Void || a.Voided {
		return "void"
	}
	if a.ExpiresAt != "" {
		expiry, err := time.Parse(time.RFC3339Nano, a.ExpiresAt)
		if err != nil {
			return "invalid"
		}
		if !expiry.After(now) {
			return "void"
		}
	}
	if result == "invalid" {
		return result
	}
	if a.AnsweredAt != "" {
		at, err := time.Parse(time.RFC3339Nano, a.AnsweredAt)
		if err != nil || at.After(now) || at.IsZero() {
			return "invalid"
		}
	}
	if a.Accepted || a.AnsweredAt != "" {
		if result == "open" {
			return "invalid"
		}
		if a.Accepted || result == "accepted" {
			return "accepted"
		}
		return "answered"
	}
	return result
}

// ResolveLiveTaskAsk checks same-round review restrictions even for structured asks.
// Reviews can supply the options only when neither endpoint reports a structured ask.
func ResolveLiveTaskAsk(t TaskSummary, d *TaskDetail, now time.Time) LiveTaskAsk {
	x := LiveTaskAsk{Reason: "unconfirmed_round"}
	if t.Needs != nil {
		x.Since = t.Needs.Since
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
	if detailSince != x.Since {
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
	conflict, grant, void := false, false, false
	for _, rv := range reviews {
		conflict = conflict || rv.Verdict != "needs_user"
		current = append(current, TaskAsk{Options: rv.Options, GrantsExecute: rv.GrantsExecute})
	}
	var values map[string]string
	var status string
	for index, a := range current {
		if !link(a.InteractionID) || strings.HasPrefix(a.AskID, "ix:") && !link(a.AskID) || strings.HasPrefix(a.ID, "ix:") && !link(a.ID) {
			return x
		}
		grant = grant || a.GrantsExecute
		if st := a.outcome(now); st != "" {
			void = void || st == "void"
			conflict = conflict || st == "invalid" || status != "" && st != status
			if status == "" {
				status = st
			}
		}
		if x.Review.Headline == "" {
			x.Review.Headline = a.Question
		}
		if a.Options == nil {
			continue
		}
		options := append([]TaskReviewOption(nil), a.Options...)
		set := map[string]string{}
		for i, o := range options {
			grant = grant || o.GrantsExecute
			if legacy && o.Value == "" {
				o.Value = o.Label
			}
			if o.Label == "" {
				o.Label = o.Value
			}
			if o.Value == "" || strings.TrimSpace(o.Value) != o.Value || set[o.Value] != "" {
				conflict = true
			}
			set[o.Value] = o.Label
			options[i] = o
		}
		if values != nil && !maps.Equal(values, set) {
			conflict = true
		}
		if legacy || index < structured {
			values, x.Review.Options = set, options
		}
	}
	// Explicit revocation wins. Contradictory positive evidence cannot retire a card.
	x.Closed = void || !conflict && !grant && (status == "accepted" || status == "answered")
	x.Accepted = x.Closed && !void && status == "accepted"
	switch {
	case grant:
		x.Reason = "grants_execute"
	case conflict || x.Closed:
	case len(values) == 0:
		x.Reason = "missing_options"
	default:
		x.Reason = ""
	}
	return x
}
