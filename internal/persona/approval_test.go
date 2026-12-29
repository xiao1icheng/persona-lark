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
