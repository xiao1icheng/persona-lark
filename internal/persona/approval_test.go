// Author: xiaolicheng
package persona

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func approvalClient(t *testing.T, f http.HandlerFunc) *Client {
	t.Helper()
	s := httptest.NewServer(f)
	t.Cleanup(s.Close)
	c, err := NewClient(s.URL, "test")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAllSessionsPages(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		code       int
	}{
		{"missing", `{}`, 200}, {"null", `{"sessions":null}`, 200}, {"empty", `{"sessions":[]}`, 200},
		{"null item", `{"sessions":[null]}`, 200}, {"blank", `{"sessions":[{"session_id":" "}]}`, 200}, {"empty item", `{"sessions":[{}]}`, 200},
		{"disagree", `{"sessions":[{"session_id":"a","id":"b"}]}`, 200},
		{"bad cursor", `{"sessions":[{"id":"z"}],"next_cursor":"p+2"}`, 200},
		{"has more", `{"sessions":[{"id":"z"}],"has_more":true}`, 200},
		{"server failure", `{"sessions":[{"id":"z"}]}`, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			c := approvalClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Query().Get("cursor") == "" {
					fmt.Fprint(w, `{"sessions":[{"id":"a"}],"next_cursor":"p+2"}`)
					return
				}
				if r.URL.Query().Get("cursor") != "p+2" {
					t.Error("wrong cursor")
				}
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.body)
			})
			if got, err := c.ListSessions(t.Context(), 1); err != nil || len(got) != 1 || calls.Load() != 1 {
				t.Fatal(got, err, calls.Load())
			}
			if got, err := c.ListAllSessions(t.Context()); err == nil || got != nil || calls.Load() != 3 {
				t.Fatal("exposed partial result", got, err, calls.Load())
			}
		})
	}
	var pages atomic.Int32
	c := approvalClient(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"sessions":[{"id":"a"}],"next_cursor":"c%d"}`, pages.Add(1))
	})
	if got, err := c.ListAllSessions(t.Context()); err == nil || got != nil || pages.Load() != 20 {
		t.Fatal(got, err, pages.Load())
	}
}

func TestDeliveryReceiptBoundaries(t *testing.T) {
	for _, tc := range []struct {
		body string
		code int
		want error
	}{
		{`{"ok":true,"already":true}`, 200, ErrInteractionAlreadyHandled},
		{`{"ok":true,"answer_delivery":"queued"}`, 200, ErrInteractionQueued},
		{`{"ok":true,"queued":true}`, 200, ErrInteractionQueued},
		{`{"ok":true,"queued_durable":true}`, 200, ErrInteractionQueued},
		{`{"ok":true,"code":"answer_queued"}`, 200, ErrInteractionQueued},
		{`{"ok":true,"status":"answer_queued"}`, 200, ErrInteractionQueued},
		{`{"ok":true,"already":true,"answer_delivery":"queued"}`, 200, ErrInteractionQueued},
		{`{"ok":true,"already":true}`, 202, ErrInteractionQueued},
		{`{"ok":true,"code":"denied"}`, 200, ErrInteractionConflict},
		{`{"ok":true,"already":true,"code":"not_answer_queued"}`, 200, ErrInteractionConflict},
		{`{"status":"queued","ok":false}`, 200, ErrInteractionConflict},
		{`{"error":"answer_queued"}`, 409, ErrInteractionQueued},
		{`{"code":"answer_queued"}`, 409, ErrInteractionQueued},
		{"answer_queued\n", 409, ErrInteractionQueued},
		{`{"error":"answer_queued: waiting"}`, 409, ErrInteractionQueued},
		{`{"error":"not_answer_queued: busy"}`, 409, ErrInteractionConflict},
		{"answer_queued_later", 409, ErrInteractionConflict},
		{`{"error":"not_answer_queued"}`, 409, ErrInteractionConflict},
		{"not_answer_queued", 409, ErrInteractionConflict},
		{`{"status":"busy"}`, 409, ErrInteractionConflict},
	} {
		t.Run(tc.body, func(t *testing.T) {
			c := approvalClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					fmt.Fprint(w, `{"interactions":[{"id":"q"}]}`)
					return
				}
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.body)
			})
			if err := c.ResolveInteraction(t.Context(), "q", map[string]any{"allow": true}); !errors.Is(err, tc.want) {
				t.Fatalf("wanted %v, got %v", tc.want, err)
			}
		})
	}
	for _, body := range []string{"", `{}`, `null`, `{"ok":true,"error":"denied","queued":true}`, `{"ok":false,"queued_durable":true}`, `{"ok":true,"status":"unknown"}`, `{"unexpected":true}`} {
		c := approvalClient(t, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body) })
		if _, err := c.SendMessageDetailed(t.Context(), "m", "s", "choice", "id"); err == nil {
			t.Errorf("false success: %s", body)
		}
	}
}

func TestLiveAskCopiesAndTerminals(t *testing.T) {
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	const active = `{"id":"t","phase":"needs_you","needs":{"since":"2026-12-29T09:00:00Z"},"active_ask":{"ask_id":"a","round":2,"options":[{"label":"ok","value":"yes"}]}}`
	for _, tc := range []struct{ fields, reason string }{
		{`"ask":{"id":"a","round":2,"grants_execute":true}`, "grants_execute"},
		{`"supervision":{"asks":[{"id":"a","round":2,"options":[{"label":"ok","value":"yes","grants_execute":true}]}]}`, "grants_execute"},
		{`"asks":[{"id":"a","round":2,"options":[{"label":"ok","value":"other"}]}]`, "unconfirmed_round"},
		{`"ask":{"id":"a","round":3}`, "unconfirmed_round"},
		{`"asks":[{}]`, "unconfirmed_round"},
		{`"ask":{"id":"a","round":2,"status":"voided"}`, "unconfirmed_round"},
		{`"asks":[{"id":"a","round":2,"void":true}]`, "unconfirmed_round"},
		{`"asks":[{"id":"a","round":2,"expires_at":"2026-12-29T10:00:00Z"}]`, "unconfirmed_round"},
		{`"ask":{"id":"a","round":2,"answered_at":"bad"}`, "unconfirmed_round"},
		{`"ask":{"id":"a","round":2,"expires_at":"bad"}`, "unconfirmed_round"},
		{`"ask":{"id":"a","round":2,"accepted":true}`, "unconfirmed_round"},
		{`"ask":{"id":"a","round":2,"answered_at":"2026-12-29T09:45:00Z"}`, "unconfirmed_round"},
		{`"ask":{"id":"a","round":2,"status":"active","state":"void"}`, "unconfirmed_round"},
		{`"asks":[{"id":"a","round":1,"grants_execute":true},{"id":"a","round":2,"status":"pending"}]`, ""},
	} {
		var summary TaskSummary
		var d TaskDetail
		if err := json.Unmarshal([]byte(active), &summary); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(`{"task":{"id":"t","phase":"needs_you","needs":{"since":"2026-12-29T09:00:00Z"},`+tc.fields+`}}`), &d); err != nil {
			t.Fatal(err)
		}
		x := ResolveLiveTaskAsk(summary, &d, now)
		if x.Reason != tc.reason {
			t.Errorf("%s reason %q want %q", tc.fields, x.Reason, tc.reason)
		}
	}
}

func TestStructuredAskRequiresExactValueAndCurrentRound(t *testing.T) {
	const ask = `{"ask_id":"a","round":2,"options":[{"label":"展示","value":"real"}]}`
	for _, tc := range []struct{ summary, detail, extra, reason string }{
		{ask, ask, `,"supervision":{"asks":[{"ask_id":"a","round":2,"grants_execute":true}]}`, "grants_execute"},
		{ask, `{"ask_id":"a","round":1}`, "", "unconfirmed_round"},
		{`{"ask_id":"a","round":2,"options":[{"label":"展示"}]}`, `{"ask_id":"a","round":2}`, "", "unconfirmed_round"},
		{ask, ask, "", ""},
	} {
		var s TaskSummary
		var d TaskDetail
		if err := json.Unmarshal([]byte(`{"id":"t","phase":"needs_you","asks":[`+tc.summary+`]}`), &s); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(`{"task":{"id":"t","phase":"needs_you","asks":[`+tc.detail+`]}`+tc.extra+`}`), &d); err != nil {
			t.Fatal(err)
		}
		if x := ResolveLiveTaskAsk(s, &d, time.Now()); x.Reason != tc.reason {
			t.Errorf("got %q want %q for %+v", x.Reason, tc.reason, tc)
		}
	}
}

func TestAnsweredAtWithoutAdoptionIsNotGreen(t *testing.T) {
	var s TaskSummary
	var d TaskDetail
	for _, adopted := range []bool{true, false} {
		task := fmt.Sprintf(`{"id":"t","phase":"needs_you","ask":{"id":"ask","round":2,"answered_at":"2026-12-29T09:00:00Z","accepted":%t}}`, adopted)
		if err := json.Unmarshal([]byte(task), &s); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(`{"task":`+task+`}`), &d); err != nil {
			t.Fatal(err)
		}
		x := ResolveLiveTaskAsk(s, &d, time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC))
		if !x.Closed || x.Reason == "" || x.Accepted != adopted {
			t.Fatal(x)
		}
	}
}

func TestLiveAskReviewAndRoundBoundaries(t *testing.T) {
	const since = "2026-12-29T00:00:00Z"
	ask := TaskAsk{ID: "a", Round: 2, Options: []TaskReviewOption{{Value: "yes", Label: "Yes"}}}
	for _, tc := range []struct {
		name, reason string
		change       func(*TaskSummary, *TaskDetail, *TaskReview)
	}{
		{"matching", "", func(*TaskSummary, *TaskDetail, *TaskReview) {}},
		{"grant", "grants_execute", func(_ *TaskSummary, _ *TaskDetail, r *TaskReview) { r.GrantsExecute = GrantYes }},
		{"option grant", "grants_execute", func(_ *TaskSummary, _ *TaskDetail, r *TaskReview) { r.Options[0].GrantsExecute = GrantYes }},
		{"equivalent timestamp", "grants_execute", func(_ *TaskSummary, _ *TaskDetail, r *TaskReview) {
			r.At = "2026-12-29T08:00:00+08:00"
			r.GrantsExecute = GrantYes
		}},
		{"historical", "", func(_ *TaskSummary, _ *TaskDetail, r *TaskReview) {
			r.At = "2026-12-28T23:59:59Z"
			r.GrantsExecute = GrantYes
		}},
		{"verdict", "unconfirmed_round", func(_ *TaskSummary, _ *TaskDetail, r *TaskReview) { r.Verdict = "done" }},
		{"option conflict", "unconfirmed_round", func(_ *TaskSummary, _ *TaskDetail, r *TaskReview) { r.Options[0].Value = "no" }},
		{"summary only", "unconfirmed_round", func(_ *TaskSummary, d *TaskDetail, _ *TaskReview) { d.Task.Ask = nil }},
		{"detail only", "unconfirmed_round", func(s *TaskSummary, _ *TaskDetail, _ *TaskReview) { s.ActiveAsk = nil }},
		{"legacy stale", "unconfirmed_round", func(s *TaskSummary, d *TaskDetail, _ *TaskReview) {
			s.ActiveAsk = nil
			d.Task.Ask = nil
			d.Task.Needs = nil
		}},
		{"phase", "", func(s *TaskSummary, d *TaskDetail, _ *TaskReview) {
			s.Phase = " NEEDS_YOU "
			d.Task.Phase = "Needs_User"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := TaskSummary{ID: "t", Phase: "needs_you", Needs: &TaskNeeds{Since: since}}
			s.ActiveAsk = &ask
			var d TaskDetail
			d.Task.ID, d.Task.Phase, d.Task.Needs, d.Task.Ask = s.ID, s.Phase, s.Needs, &ask
			d.Supervision = &TaskSupervision{Reviews: []TaskReview{{At: since, Verdict: "needs_user", Options: append([]TaskReviewOption(nil), ask.Options...)}}}
			tc.change(&s, &d, &d.Supervision.Reviews[0])
			if x := ResolveLiveTaskAsk(s, &d, time.Now()); x.Reason != tc.reason || x.Closed {
				t.Fatalf("got reason=%q closed=%t want %q", x.Reason, x.Closed, tc.reason)
			}
		})
	}
}

func TestLiveAskOutcomeOrder(t *testing.T) {
	for _, tc := range []struct {
		a, b   string
		closed bool
	}{
		{"open", "accepted", false}, {"answered", "active", false}, {"accepted", "invalid", false}, {"void", "open", true}, {"pending", "withdrawn", true}, {"accepted", "cancelled", false},
		{"answered", "rejected", false}, {"resolved", "void", false}, {"accepted", "withdrawn", false}, {"answered", "canceled", false},
	} {
		for _, pair := range [][2]string{{tc.a, tc.b}, {tc.b, tc.a}} {
			s := TaskSummary{ID: "t", Phase: "needs_you"}
			s.Ask = &TaskAsk{ID: "a", Round: 1, State: pair[0]}
			var d TaskDetail
			d.Task.ID, d.Task.Phase = s.ID, s.Phase
			d.Asks = []TaskAsk{{ID: "a", Round: 1, Status: pair[1]}}
			want := "conflict"
			if tc.closed {
				want = "inactive_round"
			}
			if x := ResolveLiveTaskAsk(s, &d, time.Now()); x.Reason == "" || x.Accepted || x.Closed != tc.closed || x.Block != want {
				t.Errorf("%v: %+v", pair, x)
			}
		}
	}
}

func TestNullCursorAcrossApprovalReads(t *testing.T) {
	for _, tc := range []struct {
		fields string
		valid  bool
	}{
		{`"next_cursor":null`, true}, {`"next_cursor":null,"has_more":false`, true},
		{`"next_cursor":null,"has_more":true`, false}, {`"next_cursor":false`, false},
		{`"next_cursor":" ","has_more":true`, false},
	} {
		c := approvalClient(t, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"tasks":[{"id":"t"}],"interactions":[{"id":"q"}],"sessions":[{"id":"s"}],%s}`, tc.fields)
		})
		_, a := c.ListTasks(t.Context())
		_, b := c.ListInteractions(t.Context())
		_, d := c.ListAllSessions(t.Context())
		for _, err := range []error{a, b, d} {
			if (err == nil) != tc.valid {
				t.Errorf("%s: %v", tc.fields, err)
			}
		}
	}
}

func TestAskVoidEvidence(t *testing.T) {
	now := time.Now().UTC()
	at := now.Format(time.RFC3339Nano)
	for _, tc := range []struct {
		ask  TaskAsk
		want string
	}{
		{TaskAsk{Status: "open", State: "void"}, "inactive_round"},
		{TaskAsk{Status: "canceled", State: "pending"}, "inactive_round"},
		{TaskAsk{Status: "pending", ExpiresAt: at}, "inactive_round"},
		{TaskAsk{Status: "open", ExpiresAt: now.Add(-time.Nanosecond).Format(time.RFC3339Nano)}, "inactive_round"},
		{TaskAsk{Status: "invalid", Voided: true}, "conflict"},
		{TaskAsk{State: "withdrawn", Accepted: true}, "conflict"},
		{TaskAsk{State: "accepted", Status: "open", ExpiresAt: at}, "conflict"},
		{TaskAsk{Status: "pending", State: "answered", Void: true}, "conflict"},
		{TaskAsk{Status: "pending", State: "answered", ExpiresAt: at}, "conflict"},
		{TaskAsk{Status: "closed", State: "mystery_future_state"}, "conflict"},
		{TaskAsk{Status: "mystery_future_state", ExpiresAt: at}, "conflict"},
		{TaskAsk{Status: "rejected", State: "accepted"}, "conflict"},
		{TaskAsk{Status: "cancelled", Accepted: true}, "conflict"},
		{TaskAsk{Status: "void", AnsweredAt: at}, "conflict"},
		{TaskAsk{Status: "resolved", Voided: true}, "conflict"},
	} {
		a := tc.ask
		a.ID, a.Round = "a", 1
		s := TaskSummary{ID: "t", Phase: "needs_you"}
		s.Ask = &a
		var d TaskDetail
		d.Task.ID, d.Task.Phase, d.Task.Ask = s.ID, s.Phase, &a
		for range 2 {
			if x := ResolveLiveTaskAsk(s, &d, now); x.Block != tc.want || x.Closed != (tc.want == "inactive_round") || x.Accepted {
				t.Errorf("%+v: block=%q closed=%v accepted=%v", a, x.Block, x.Closed, x.Accepted)
			}
			a.Status, a.State = a.State, a.Status
		}
	}
}
