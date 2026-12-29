// Author: xiaolicheng
package bridge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

func lastDecision(t *testing.T, b *monitorFakeBot) string {
	t.Helper()
	if len(b.patchedCards) == 0 {
		t.Fatal("missing patch")
	}
	return marshalBridgeCardUnescaped(t, b.patchedCards[len(b.patchedCards)-1])
}

func TestReworkRoundLifecycle(t *testing.T) {
	for _, outcome := range []string{"desktop", "delivered", "queued", "unknown"} {
		t.Run(outcome, func(t *testing.T) {
			h, e, _, r := fixture(t)
			if outcome != "desktop" {
				h.change(func() {
					h.reply = map[string]string{"delivered": `{"ok":true}`, "queued": `{"queued":true}`, "unknown": `{}`}[outcome]
				})
				if err := clickDecision(e, r, plainValue); (err != nil) != (outcome == "unknown") || onlyTask(t, e).Receipt != outcome {
					t.Fatal(err)
				}
			}
			now := time.Now()
			tick := func() { e.RunMonitorTick(t.Context(), now) }
			h.change(func() { h.phase = "working" })
			tick()
			st := e.snapshotGlobalApprovalsState()
			if len(st.Items) != 0 || len(st.Rounds) != 1 || !st.Rounds[0].Closed.IsZero() {
				t.Fatal("premature retirement")
			}
			h.change(func() { h.phase = "done"; h.interactions = "{}" })
			tick()
			g := e.snapshotGlobalApprovalsState().Rounds[0]
			if g.Closed.IsZero() != (outcome == "unknown") {
				t.Errorf("terminal after card removal: %+v", g)
			}
			now = now.Add(8 * 24 * time.Hour)
			tick()
			h.change(func() {
				h.phase = "needs_you"
				h.interactions = `{"interactions":[]}`
				h.taskJSON = strings.Replace(mixed, `"round":1`, `"round":2`, 1)
			})
			tick()
			st = e.snapshotGlobalApprovalsState()
			if onlyTask(t, e).Round != "a#2" || (len(st.Rounds) == 2) != (outcome == "unknown") {
				t.Errorf("retention: %d locks", len(st.Rounds))
			}
		})
	}
}

func TestReworkDeadlineConflictThroughClosure(t *testing.T) {
	for _, kind := range []string{"answer", "taskask_reassign"} {
		t.Run(kind, func(t *testing.T) {
			h, e, b := decisionEngine(t)
			const end = "2036-01-01T00:00:00Z"
			h.taskJSON = deadline(end)
			now := time.Now()
			tick := func() { e.RunMonitorTick(t.Context(), now) }
			tick()
			r := onlyTask(t, e)
			act := actionFrom(t, b.sentCards[0], r, kind)
			h.change(func() { h.detailExtra = `,"active_ask":{"ask_id":"a","round":1,"expires_at":"2037-01-01T00:00:00Z"}` })
			if err := e.HandleCardAction(t.Context(), act); err == nil || h.posts.Load() != 0 {
				t.Fatalf("conflicting deadlines escaped: %v posts=%d", err, h.posts.Load())
			}
			h.change(func() { h.detailExtra = "" })
			tick()
			got := onlyTask(t, e)
			if got.DegradeReason != "conflict" || got.ExpiresAt != end || len(got.Restricted) != 0 || !strings.Contains(lastDecision(t, b), "冲突") {
				t.Fatal(got)
			}
			h.change(func() { h.phase = "running" })
			tick()
			if raw := lastDecision(t, b); !strings.Contains(raw, `"template":"grey"`) || strings.Contains(raw, "已在 Persona 客户端确认") {
				t.Fatal(raw)
			}
			h.change(func() { h.phase = "needs_you"; h.taskJSON = strings.Replace(mixed, `"round":1`, `"round":2`, 1) })
			tick()
			st := e.snapshotGlobalApprovalsState()
			if len(st.Rounds) != 2 || st.Rounds[0].Closed.IsZero() || !st.Rounds[1].Closed.IsZero() {
				t.Fatal("lost authoritative new round after retirement")
			}
			if e.HandleCardAction(t.Context(), act) == nil || h.posts.Load() != 0 {
				t.Fatal("stale click posted")
			}
			if err := clickDecision(e, onlyTask(t, e), plainValue); err != nil || h.posts.Load() != 1 {
				t.Fatal(err)
			}
		})
	}
}

func TestReworkDirectClosure(t *testing.T) {
	for _, status := range []string{"expired", "void", "voided", "withdrawn", "cancelled", "canceled", "dismissed", "rejected", "closed", "deadline", "accepted", "answered", "resolved"} {
		t.Run(status, func(t *testing.T) {
			h, e, b, r := fixture(t)
			h.change(func() {
				h.taskJSON = strings.Replace(mixed, "pending", status, 1)
				if status == "deadline" {
					h.taskJSON = deadline("2001-01-01T00:00:00Z")
				}
			})
			if clickDecision(e, r, plainValue) == nil || h.posts.Load() != 0 {
				t.Fatal("closed action")
			}
			got := onlyTask(t, e)
			raw := lastDecision(t, b)
			answered := status == "answered" || status == "accepted" || status == "resolved"
			if (got.DegradeReason == "already_answered") != answered || strings.Contains(raw, "本轮已有答复") != answered || !answered && !strings.Contains(raw, "失效") || strings.Contains(raw, "授权") || len(extractCardButtonActions(t, b.patchedCards[0])) > 0 {
				t.Fatalf("reason=%s body=%s", got.DegradeReason, raw)
			}
			if strings.Contains(e.store.GetKV(store.ApprovalDegradeCounts), "already_answered") != answered {
				t.Fatal("wrong degradation count")
			}
			e.RunMonitorTick(t.Context(), time.Now())
			if !answered && strings.Contains(lastDecision(t, b), "green") {
				t.Fatal("void green")
			}
		})
	}
}

func TestReworkSynchronousCallbackBeforeSendReturns(t *testing.T) {
	h, e, b := decisionEngine(t)
	h.phase = "working"
	h.interactions = `{"interactions":[{"id":"q","kind":"question","questions":[{"question":"choose","options":[{"label":"first"},{"label":"second"}]}]}]}`
	gate := sendBarrier{e.commandBot, make(chan string, 1), make(chan struct{})}
	e.commandBot = gate
	release := sync.OnceFunc(func() { close(gate.resume) })
	defer release()
	done := make(chan struct{})
	go func() { defer close(done); e.RunMonitorTick(t.Context(), time.Now()) }()
	a := CardAction{Kind: "answer", SenderOpenID: "ou_owner", ChatID: "oc_owner", QuestionID: "q", Label: "second"}
	select {
	case a.MessageID = <-gate.returned:
	case <-time.After(4 * time.Second):
		t.Fatal("no card")
	}
	if err := e.HandleCardAction(t.Context(), a); err != nil || !strings.Contains(lastDecision(t, b), "green") {
		t.Fatal(err)
	}
	h.change(func() { h.interactions = `{"interactions":[]}` })
	release()
	barrier(t, done)
	if len(e.snapshotGlobalApprovalsState().Items) != 0 {
		t.Error("late first send revived resolved card")
	}
	e.RunMonitorTick(t.Context(), time.Now())
	if len(b.patchedCards) != 1 || h.posts.Load() != 1 {
		t.Fatalf("late patch replaced result: %s", lastDecision(t, b))
	}
}

func TestReworkPlanBackfillDuringStart(t *testing.T) {
	p, b := newGlobalApprovalPersona(), &monitorFakeBot{}
	e, _, _ := newMonitorTestEngine(t, b, p)
	p.plans = []persona.TaskPlan{{ID: "p", State: "pending", Tasks: []map[string]any{{"title": "plan"}}}}
	e.RunMonitorTick(t.Context(), time.Now())
	r := e.snapshotGlobalApprovalsState().Items["plan:p"]
	if r.CardMsgID == "" || r.ConversationID != "" {
		t.Fatal(r)
	}
	started, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	p.startPlanHook = func(string) { close(started); <-resume }
	done := make(chan error, 1)
	go func() {
		done <- e.HandleCardAction(t.Context(), CardAction{Kind: "answer", SenderOpenID: "ou_owner", ChatID: r.ChatID, MessageID: r.CardMsgID, QuestionID: r.QuestionID, Label: "确认启动（推荐）"})
	}()
	barrier(t, started)
	p.mu.Lock()
	p.plans[0].ConversationID = "conv"
	p.mu.Unlock()
	e.RunMonitorTick(t.Context(), time.Now())
	release()
	if err := <-done; err != nil || len(p.startedPlan) != 1 || len(e.snapshotGlobalApprovalsState().Items) != 0 || len(b.patchedCards) != 1 || !strings.Contains(lastDecision(t, b), "green") {
		t.Fatalf("start committed but lost callback: %v", err)
	}
}

func TestReworkRollbackTimeoutShortenAndRetry(t *testing.T) {
	for _, mode := range []string{"timeout", "shorter", "both", "unverified"} {
		t.Run(mode, func(t *testing.T) {
			h, e, b, r := fixture(t)
			h.blockPost.Store(true)
			h.change(func() { h.replyCode = 422 })
			release := sync.OnceFunc(func() { close(h.resume) })
			defer release()
			done := make(chan error, 1)
			a := actionFrom(t, b.sentCards[0], r, "taskask_reassign")
			go func() { done <- e.HandleCardAction(t.Context(), a) }()
			barrier(t, h.entered)
			now := time.Now()
			if mode != "shorter" {
				now = now.Add(approvalWait)
			}
			end := ""
			h.change(func() {
				if mode != "timeout" {
					end = "2036-01-01T00:00:00Z"
					h.taskJSON = deadline(end)
				}
				if mode == "unverified" {
					h.page = `{"sessions":[{"id":"other"}]}`
				}
			})
			e.RunMonitorTick(t.Context(), now)
			if !onlyTask(t, e).AlreadySubmitted || h.posts.Load() != 1 {
				t.Fatal("no reservation")
			}
			release()
			if err := <-done; err == nil {
				t.Fatal("422 accepted")
			}
			cur := onlyTask(t, e)
			if cur.AlreadySubmitted || cur.NeedsPatch || cur.ExpiresAt != end || cur.Receipt != "" || cur.Reassign {
				t.Fatal(cur)
			}
			if mode == "unverified" {
				if cur.DegradeReason != "missing_machine" || cur.SupervisorTargetVerified {
					t.Fatal(cur)
				}
				return
			}
			if !cur.SupervisorTargetVerified || cur.DegradeReason != "" || strings.Contains(lastDecision(t, b), "超时") {
				t.Fatal(cur)
			}
			act := actionFrom(t, b.patchedCards[len(b.patchedCards)-1], cur, "answer")
			h.change(func() { h.replyCode = 0 })
			if err := e.HandleCardAction(t.Context(), act); err != nil || h.posts.Load() != 2 || onlyTask(t, e).Receipt != "delivered" {
				t.Fatal(err)
			}
		})
	}
}

func TestReworkDuplicateRepairsReceiptThenTransientDetail(t *testing.T) {
	for _, tc := range []struct{ reply, word string }{{`{"ok":true}`, "已送达"}, {`{"queued":true}`, "已排队"}, {`{}`, "尚未核实"}} {
		t.Run(tc.word, func(t *testing.T) {
			h, e, b, r := fixture(t)
			h.change(func() { h.reply = tc.reply })
			b.failPatchErr = errors.New("offline")
			a := actionFrom(t, b.sentCards[0], r, "taskask_reassign")
			if err := e.HandleCardAction(t.Context(), a); err == nil || !onlyTask(t, e).NeedsPatch {
				t.Fatal(err)
			}
			b.failPatchErr = nil
			err := e.HandleCardAction(t.Context(), a)
			if err == nil || !strings.Contains(err.Error(), tc.word) || onlyTask(t, e).NeedsPatch || !strings.Contains(lastDecision(t, b), tc.word) || h.posts.Load() != 1 {
				t.Errorf("duplicate receipt: %v patches=%d", err, len(b.patchedCards))
			}
			h.change(func() { h.detailUnavailable = true })
			e.RunMonitorTick(t.Context(), time.Now())
			if cur := onlyTask(t, e); cur.DegradeReason != "" || len(b.patchedCards) != 1 || strings.Contains(e.store.GetKV(store.ApprovalDegradeCounts), "upstream_error") {
				t.Errorf("transient detail polluted receipt: %s patches=%d", cur.DegradeReason, len(b.patchedCards))
			}
		})
	}
}

func TestReworkPatchEscalationSurvivesRotation(t *testing.T) {
	for _, mode := range []string{"overflow", "expire", "exhaust", "external"} {
		t.Run(mode, func(t *testing.T) {
			h, e, b, r := fixture(t)
			now := time.Now()
			b.failPatchErr = errors.New("230072 edit limit")
			switch mode {
			case "overflow":
				for i := range 129 {
					e.recordPendingResolvedPatch(t.Context(), "", fmt.Sprint(i), b.sentCards[0], now)
				}
			case "expire":
				e.recordPendingResolvedPatch(t.Context(), "", r.CardMsgID, b.sentCards[0], now.Add(-pendingResolvedPatchTTL))
				e.retryAllPendingResolvedPatches(t.Context(), now)
			case "exhaust":
				e.recordPendingResolvedPatch(t.Context(), "", r.CardMsgID, b.sentCards[0], now)
				for range maxResolvedPatchRetries {
					e.retryAllPendingResolvedPatches(t.Context(), now)
				}
			case "external":
				h.change(func() { h.phase = "done" })
				for range maxExternalPatchRetries {
					e.RunMonitorTick(t.Context(), now)
				}
			}
			for range 301 {
				if err := e.store.AddAudit("other", "rotation"); err != nil {
					t.Fatal(err)
				}
			}
			st, err := store.Open(e.store.Path())
			if err != nil {
				t.Fatal(err)
			}
			raw := st.GetKV(globalApprovalsKVKey)
			if !strings.Contains(raw, `"patch_review"`) || strings.Contains(raw, plainValue) {
				t.Fatal("no durable review marker after shared audit rotation")
			}
		})
	}
}

func TestReworkAmbiguousDeliveryAndBlockedRejection(t *testing.T) {
	for _, tc := range []struct {
		code         int
		reply, block string
	}{
		{202, `{"ok":true}`, ""}, {200, `{"status":"accepted"}`, ""},
		{422, `{"code":"already_answered"}`, "already_answered"},
		{400, `{"status":"conflict"}`, "conflict"},
	} {
		t.Run(fmt.Sprint(tc.code), func(t *testing.T) {
			h, e, b, r := fixture(t)
			h.change(func() { h.replyCode = tc.code; h.reply = tc.reply })
			if clickDecision(e, r, plainValue) == nil || clickDecision(e, r, plainValue) == nil || h.posts.Load() != 1 {
				t.Fatal("ambiguous or blocked message sent twice")
			}
			got := onlyTask(t, e)
			receipt := "unknown"
			if tc.block != "" {
				receipt = ""
			}
			if got.DegradeReason != tc.block || got.Receipt != receipt || got.AlreadySubmitted != (tc.block == "") || strings.Contains(lastDecision(t, b), "已送达") {
				t.Fatal(got)
			}
		})
	}
}

func TestReworkApprovalRetryAfterDMChange(t *testing.T) {
	_, e, b, r := fixture(t)
	e.recordPendingResolvedPatch(t.Context(), r.QuestionID, r.CardMsgID, b.sentCards[0], time.Now())
	if err := e.swapApproval(r, nil); err != nil {
		t.Fatal(err)
	}
	e.cfg.OwnerChatID = "oc_other"
	e.retryAllPendingResolvedPatches(t.Context(), time.Now())
	if raw := lastDecision(t, b); !strings.Contains(raw, "失效") || strings.Contains(raw, "旧问题") || strings.Contains(raw, "授权") {
		t.Fatal(raw)
	}
}

func TestReworkRoundRotationAndPartialEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, task string
		closed     bool
	}{
		{"next", strings.Replace(mixed, `"round":1`, `"round":2`, 1), true},
		{"new-id", strings.Replace(mixed, `"id":"a"`, `"id":"b"`, 1), true},
		{"duplicate", `{"id":"t","phase":"done"},` + mixed, false},
		{"missing", `{"id":"else","phase":"done"}`, false},
		{"ambiguous", strings.Replace(mixed, `"round":1`, `"round":2,"grants_execute":null`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, e, _, r := fixture(t)
			h.change(func() { h.taskJSON = tc.task })
			e.RunMonitorTick(t.Context(), time.Now())
			st := e.snapshotGlobalApprovalsState()
			if len(st.Rounds) == 0 || st.Rounds[0].Round != r.Round || st.Rounds[0].Closed.IsZero() == tc.closed {
				t.Fatalf("closed=%v wanted=%v", st.Rounds, tc.closed)
			}
		})
	}
}

func TestReworkLegacyReviewShorterDeadlineDuring422(t *testing.T) {
	h, e, b := decisionEngine(t)
	const review = `{"id":"t","phase":"needs_you","needs":{"since":"` + sinceOne + `"},"supervision":{"supervisor":"sup","reviews":[{"at":"` + sinceOne + `","verdict":"needs_user","headline":"处理方案","expires_at":"%s","options":[{"value":"keep","label":"保持"}]}]}}`
	h.taskJSON = fmt.Sprintf(review, "2037-01-01T00:00:00Z")
	h.replyCode = 422
	e.RunMonitorTick(t.Context(), time.Now())
	a := actionFrom(t, b.sentCards[0], onlyTask(t, e), "answer")
	h.blockPost.Store(true)
	release := sync.OnceFunc(func() { close(h.resume) })
	defer release()
	done := make(chan error, 1)
	go func() { done <- e.HandleCardAction(t.Context(), a) }()
	barrier(t, h.entered)
	const early = "2036-01-01T00:00:00Z"
	h.change(func() { h.taskJSON = fmt.Sprintf(review, early) })
	e.RunMonitorTick(t.Context(), time.Now().Add(approvalWait))
	release()
	if err := <-done; err == nil {
		t.Fatal("422 accepted")
	}
	got := onlyTask(t, e)
	if got.ExpiresAt != early || got.AlreadySubmitted || !got.SupervisorTargetVerified || got.DegradeReason != "" {
		t.Fatalf("shorter review not restored: %q deadline=%s", got.DegradeReason, got.ExpiresAt)
	}
	retry := actionFrom(t, b.patchedCards[len(b.patchedCards)-1], got, "answer")
	h.change(func() { h.replyCode = 0 })
	if err := e.HandleCardAction(t.Context(), retry); err != nil || h.posts.Load() != 2 {
		t.Fatal(err)
	}
}

func TestReworkStaleEvidenceDoesNotPoisonCurrentRound(t *testing.T) {
	const end = "2036-02-01T00:00:00Z"
	current := strings.NewReplacer(`"round":1`, `"round":2`, "T08:", "T09:").Replace(deadline(end))
	for name, stale := range map[string]string{
		"old-answer":    strings.Replace(mixed, "pending", "already_answered", 1),
		"old-deadline":  deadline("2030-01-01T00:00:00Z"),
		"old-expired":   deadline("2000-01-01T00:00:00Z"),
		"old-id-only":   strings.NewReplacer("pending", "conflict", "T08:", "T09:").Replace(mixed),
		"changed-since": strings.NewReplacer("T09:", "T10:", "2036-", "2030-", "pending", "already_answered").Replace(current),
		"legacy":        `{"id":"t","phase":"needs_you","needs":{"since":"2026-12-29T01:00:00Z"},"supervision":{"reviews":[{"at":"2026-12-29T01:00:00Z","verdict":"already_answered","expires_at":"2030-01-01T00:00:00Z"}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			h, e, b := decisionEngine(t)
			h.taskJSON = current
			tick := func() { e.RunMonitorTick(t.Context(), time.Now()) }
			tick()
			first := onlyTask(t, e)
			act := actionFrom(t, b.sentCards[0], first, "answer")
			h.change(func() { h.taskJSON = stale })
			tick()
			r := onlyTask(t, e)
			g := e.snapshotGlobalApprovalsState().Rounds[0]
			if g.Block != "" || !g.Closed.IsZero() || g.Deadline != end || r.DegradeReason != "unconfirmed_round" || r.Round != "a#2" || r.Since != first.Since || r.ExpiresAt != end || r.SupervisorTargetVerified {
				t.Fatalf("stale evidence leaked: %s %+v", r.DegradeReason, g)
			}
			if e.HandleCardAction(t.Context(), act) == nil || h.posts.Load() != 0 {
				t.Fatal("stale submit")
			}
			h.change(func() { h.taskJSON = current })
			tick()
			r = onlyTask(t, e)
			if !r.SupervisorTargetVerified || r.CardMsgID != first.CardMsgID || r.Version != first.Version {
				t.Fatal(r)
			}
			if err := e.HandleCardAction(t.Context(), actionFrom(t, b.patchedCards[len(b.patchedCards)-1], r, "answer")); err != nil || h.posts.Load() != 1 {
				t.Fatal(err)
			}
		})
	}
}

func TestReworkTimeoutIndependentOfRoute(t *testing.T) {
	for _, receipt := range []string{"queued", "delivered", "unknown"} {
		for _, mode := range []string{"offline", "broken", "deadline", "detail"} {
			t.Run(receipt+"/"+mode, func(t *testing.T) {
				h, e, b := decisionEngine(t)
				now := time.Now().UTC()
				e.nowFn = func() time.Time { return now }
				h.taskJSON = mixed
				if mode == "deadline" || mode == "detail" {
					h.taskJSON = deadline(now.Add(time.Minute).Format(time.RFC3339Nano))
				}
				h.reply = map[string]string{"queued": `{"queued_durable":true}`, "delivered": `{"status":"sent"}`, "unknown": `{}`}[receipt]
				tick := func() { e.RunMonitorTick(t.Context(), now) }
				tick()
				a := actionFrom(t, b.sentCards[0], onlyTask(t, e), "answer")
				if err := e.HandleCardAction(t.Context(), a); (err != nil) != (receipt == "unknown") {
					t.Fatal(err)
				}
				reads := h.routeReads.Load()
				h.change(func() {
					switch mode {
					case "offline":
						h.page = `{"sessions":[{"id":"away"}]}`
					case "broken":
						h.page = `{}`
					case "detail":
						h.detailUnavailable = true
					}
					h.taskJSON = mixed
				})
				now = now.Add(approvalWait - time.Nanosecond)
				tick()
				if strings.Contains(lastDecision(t, b), "超时") {
					t.Error("premature timeout")
				}
				now = now.Add(time.Nanosecond)
				tick()
				tick()
				got := onlyTask(t, e)
				raw := lastDecision(t, b)
				if !got.AlreadySubmitted || got.Receipt != receipt || !strings.Contains(raw, "等待进展超时") || len(extractCardButtonActions(t, b.patchedCards[len(b.patchedCards)-1])) != 0 || h.posts.Load() != 1 {
					t.Errorf("receipt=%s reason=%s body=%s", got.Receipt, got.DegradeReason, raw)
				}
				if receipt != "unknown" {
					var counts map[string]int
					if _, err := e.store.GetJSON(store.ApprovalDegradeCounts, &counts); err != nil || len(counts) != 1 || counts["queued_timeout"] != 1 || got.DegradeReason != "queued_timeout" || h.routeReads.Load() != reads {
						t.Errorf("reads %d -> %d counts=%v reason=%s err=%v", reads, h.routeReads.Load(), counts, got.DegradeReason, err)
					}
				}
			})
		}
	}
}

func TestReworkRejectedBlockReclaimsOnlyAfterTerminal(t *testing.T) {
	for _, tc := range []struct{ body, block string }{
		{`{"code":"already_answered"}`, "already_answered"}, {`{"status":"conflict"}`, "conflict"},
		{`{"error":"already_answered"}`, "already_answered"}, {`{"code":"already_answered","error":"conflict"}`, "conflict"},
	} {
		t.Run(tc.body, func(t *testing.T) {
			h, e, b, r := fixture(t)
			h.change(func() { h.replyCode = 409; h.reply = tc.body })
			if e.HandleCardAction(t.Context(), actionFrom(t, b.sentCards[0], r, "taskask_reassign")) == nil {
				t.Fatal("409 accepted")
			}
			now := time.Now()
			tick := func() { e.RunMonitorTick(t.Context(), now) }
			tick()
			g := e.snapshotGlobalApprovalsState().Rounds[0]
			if g.Block != tc.block || !g.Submitted.IsZero() || g.Receipt != "" || g.Reassign || g.Hash != "" || !g.Closed.IsZero() || onlyTask(t, e).AlreadySubmitted || clickDecision(e, r, plainValue) == nil || h.posts.Load() != 1 {
				t.Fatalf("bad rejection: %+v", g)
			}
			h.change(func() { h.phase = "done" })
			tick()
			if !e.snapshotGlobalApprovalsState().Rounds[0].Closed.Equal(now) {
				t.Fatal("terminal did not retire rejected round")
			}
			now = now.Add(8 * 24 * time.Hour)
			h.change(func() { h.phase = "needs_you"; h.taskJSON = strings.Replace(mixed, `"round":1`, `"round":2`, 1) })
			tick()
			if st := e.snapshotGlobalApprovalsState(); len(st.Rounds) != 1 || st.Rounds[0].Round != "a#2" {
				t.Fatal("not reclaimed")
			}
		})
	}
}

// One store, three rounds: a stale poll, a timed-out reassign, contradictory
// sources, restart, a definitive rejection and finally safe reclamation.
func TestReworkCombinedRoundRecovery(t *testing.T) {
	h, e, b := decisionEngine(t)
	now := time.Now().UTC()
	tick := func() { e.RunMonitorTick(t.Context(), now) }
	restart := func() {
		s, err := store.Open(e.store.Path())
		if err != nil {
			t.Fatal(err)
		}
		e = NewEngine(e.cfg, s, e.persona, b, b)
		e.nowFn = func() time.Time { return now }
	}
	restart()
	const end = "2036-02-01T00:00:00Z"
	second := strings.NewReplacer(`"round":1`, `"round":2`, "T08:", "T09:").Replace(deadline(end))
	h.taskJSON = second
	tick()
	first := onlyTask(t, e)
	stale := actionFrom(t, b.sentCards[0], first, "answer")
	h.change(func() {
		h.taskJSON = strings.Replace(deadline("2030-01-01T00:00:00Z"), "pending", "already_answered", 1)
	})
	tick()
	if e.HandleCardAction(t.Context(), stale) == nil || h.posts.Load() != 0 || onlyTask(t, e).ExpiresAt != end {
		t.Fatal("stale evidence leaked")
	}
	restart()
	h.change(func() { h.taskJSON = second; h.reply = `{"queued":true}` })
	tick()
	req := actionFrom(t, b.patchedCards[len(b.patchedCards)-1], onlyTask(t, e), "taskask_reassign")
	if err := e.HandleCardAction(t.Context(), req); err != nil || h.posts.Load() != 1 {
		t.Fatal(err)
	}
	h.change(func() { h.page = `{"sessions":[{"id":"else"}]}` })
	now = now.Add(approvalWait)
	tick()
	if got := lastDecision(t, b); !strings.Contains(got, "已排队") || !strings.Contains(got, "等待进展超时") {
		t.Fatal(got)
	}
	h.change(func() {
		h.taskJSON = strings.Replace(second, "pending", "conflict", 1)
		h.detailExtra = `,"active_ask":{"id":"a","round":2,"state":"already_answered"}`
	})
	tick()
	restart()
	h.change(func() { h.taskJSON = strings.Replace(second, "pending", "already_answered", 1); h.detailExtra = "" })
	now = now.Add(8 * 24 * time.Hour)
	tick()
	g := e.snapshotGlobalApprovalsState().Rounds[0]
	if g.Block != "conflict" || !g.Closed.IsZero() || g.Receipt != "queued" || !g.Reassign || e.HandleCardAction(t.Context(), stale) == nil || h.posts.Load() != 1 {
		t.Fatalf("conflict retired or reopened: %+v", g)
	}
	if raw := lastDecision(t, b); !strings.Contains(raw, "冲突") || strings.Contains(raw, "超时") || strings.Contains(raw, "授权") || strings.Contains(raw, "green") {
		t.Fatal(raw)
	}
	h.change(func() {
		h.taskJSON = strings.Replace(second, `"round":2`, `"round":3`, 1)
		h.page = `{"sessions":[{"id":"sup","machine_id":"m"}]}`
		h.replyCode = 409
		h.reply = `{"error":"conflict"}`
	})
	tick()
	r := onlyTask(t, e)
	if r.Round != "a#3" || r.CardMsgID == first.CardMsgID || len(b.sentCards) != 2 {
		t.Fatal(r)
	}
	a := actionFrom(t, b.sentCards[1], r, "answer")
	if e.HandleCardAction(t.Context(), a) == nil || h.posts.Load() != 2 {
		t.Fatal("expected 409")
	}
	restart()
	tick()
	if e.HandleCardAction(t.Context(), a) == nil || h.posts.Load() != 2 {
		t.Fatal("reposted")
	}
	h.change(func() { h.phase = "completed" })
	tick()
	st := e.snapshotGlobalApprovalsState()
	if len(st.Items) != 0 || len(st.Rounds) != 2 || st.Rounds[0].Closed.IsZero() || st.Rounds[1].Closed.IsZero() || !st.Rounds[1].Submitted.IsZero() {
		t.Fatal("locks not retired")
	}
	now = now.Add(8 * 24 * time.Hour)
	h.change(func() { h.phase = "needs_you"; h.taskJSON = strings.Replace(second, `"round":2`, `"round":4`, 1) })
	tick()
	if st = e.snapshotGlobalApprovalsState(); len(st.Rounds) != 1 || st.Rounds[0].Round != "a#4" || h.posts.Load() != 2 || !onlyTask(t, e).SupervisorTargetVerified {
		t.Fatal("new round blocked or prior lock leaked")
	}
}

func TestReworkNoCardDegradedRoundCannotShortenLock(t *testing.T) {
	h, e, b := decisionEngine(t)
	const end = "2036-02-01T00:00:00Z"
	h.taskJSON = deadline(end)
	e.RunMonitorTick(t.Context(), time.Now())
	r := onlyTask(t, e)
	if err := e.swapApproval(r, nil); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(e.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	e = NewEngine(e.cfg, st, e.persona, b, b)
	h.change(func() {
		h.taskJSON = `{"id":"t","phase":"needs_you","needs":{"since":"` + sinceOne + `"},"supervision":{"reviews":[{"at":"` + sinceOne + `","verdict":"already_answered","expires_at":"2030-01-01T00:00:00Z"}]}}`
	})
	e.RunMonitorTick(t.Context(), time.Now())
	if g := e.snapshotGlobalApprovalsState().Rounds[0]; g.Deadline != end || g.Block != "" || !g.Closed.IsZero() {
		t.Fatalf("legacy snapshot mutated structured lock: %+v", g)
	}
	h.change(func() { h.taskJSON = deadline(end) })
	e.RunMonitorTick(t.Context(), time.Now())
	if err := clickDecision(e, onlyTask(t, e), plainValue); err != nil || h.posts.Load() != 1 {
		t.Fatal(err)
	}
}

func TestReworkRejectionAfterDMRebind(t *testing.T) {
	h, e, b, r := fixture(t)
	h.change(func() { h.replyCode = 409; h.reply = `{"code":"conflict"}` })
	h.blockPost.Store(true)
	release := sync.OnceFunc(func() { close(h.resume) })
	defer release()
	done := make(chan error, 1)
	go func() { done <- clickDecision(e, r, plainValue) }()
	barrier(t, h.entered)
	if err := e.store.SetKV(commandP2PChatIDKey, "oc_new"); err != nil {
		t.Fatal(err)
	}
	tick := func() { e.RunMonitorTick(t.Context(), time.Now()) }
	tick()
	next := onlyTask(t, e)
	if next.CardMsgID == r.CardMsgID || next.ChatID != "oc_new" || next.Receipt != "unknown" || !next.AlreadySubmitted {
		t.Fatal("missing rebind barrier")
	}
	release()
	if err := <-done; err == nil {
		t.Fatal("409 accepted")
	}
	tick()
	cur := onlyTask(t, e)
	g := e.snapshotGlobalApprovalsState().Rounds[0]
	if cur.AlreadySubmitted || !g.Submitted.IsZero() || cur.DegradeReason != "conflict" || cur.CardMsgID != next.CardMsgID || h.posts.Load() != 1 || !strings.Contains(lastDecision(t, b), "冲突") {
		t.Fatalf("rebound card revived a rejected reservation: %+v", g)
	}
	h.change(func() { h.phase = "done" })
	tick()
	if e.snapshotGlobalApprovalsState().Rounds[0].Closed.IsZero() {
		t.Fatal("rejected lock not reclaimable")
	}
}

func TestReworkLowerRoundWithLaterTimestampCannotRetireOrphan(t *testing.T) {
	h, e, b := decisionEngine(t)
	h.taskJSON = strings.Replace(mixed, `"round":1`, `"round":2`, 1)
	now := time.Now()
	tick := func() { e.RunMonitorTick(t.Context(), now) }
	tick()
	active := onlyTask(t, e)
	if err := e.swapApproval(active, nil); err != nil {
		t.Fatal(err)
	}
	h.change(func() { h.taskJSON = strings.Replace(mixed, "T08:", "T09:", 1) })
	tick()
	g := e.snapshotGlobalApprovalsState().Rounds[0]
	if g.Round != active.Round || !g.Closed.IsZero() || g.Block != "" || len(b.sentCards) != 1 {
		t.Fatalf("older ask closed the later round: %+v", g)
	}
}

// Hold the POST while a real monitor tick promotes the legacy timestamp to a#1.
// The receipt must reach the current message before any repair tick can run.
func TestReworkInFlightLegacyPromotion(t *testing.T) {
	for _, tc := range []struct {
		code                          int
		reply, notice, block, receipt string
	}{
		{409, `{"code":"conflict"}`, "冲突", "conflict", ""},
		{409, `{"status":"already_answered"}`, "本轮已有答复", "already_answered", ""},
		{422, `{}`, "尚未核实", "", ""},
		{200, `{"queued":true}`, "已排队", "", "queued"},
		{200, `{"ok":true}`, "已送达", "", "delivered"},
	} {
		for _, rebind := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d%s%s/rebind=%t", tc.code, tc.block, tc.receipt, rebind), func(t *testing.T) {
				h, e, b := decisionEngine(t)
				h.round, h.replyCode, h.reply = 0, tc.code, tc.reply
				tick := func() { e.RunMonitorTick(t.Context(), time.Now()) }
				tick()
				old := onlyTask(t, e)
				a := actionFrom(t, b.sentCards[0], old, "answer")
				h.blockPost.Store(true)
				release := sync.OnceFunc(func() { close(h.resume) })
				defer release()
				done := make(chan error, 1)
				go func() { done <- e.HandleCardAction(t.Context(), a) }()
				barrier(t, h.entered)
				if r := onlyTask(t, e); r.Round != sinceOne || !r.AlreadySubmitted || r.Receipt != "unknown" || h.posts.Load() != 1 {
					t.Fatal("no legacy reservation", r)
				}
				h.change(func() { h.round = 1 })
				if rebind {
					if err := e.store.SetKV(commandP2PChatIDKey, "oc_new"); err != nil {
						t.Fatal(err)
					}
				}
				tick()
				promoted := onlyTask(t, e)
				if promoted.Round != "a#1" || promoted.Since != sinceOne || promoted.Receipt != "unknown" || (promoted.CardMsgID != old.CardMsgID) != rebind || (promoted.Key != old.Key) != rebind {
					t.Fatal("promotion missing", promoted)
				}
				before := len(b.patchedCards)
				release()
				if err := <-done; (err == nil) != (tc.code == 200) {
					t.Fatal(err)
				}
				cur := onlyTask(t, e)
				if len(b.patchedCards) != before+1 || b.patchedMsgIDs[before] != promoted.CardMsgID || cur.NeedsPatch {
					t.Errorf("immediate patch missing for %s: %v", promoted.CardMsgID, b.patchedMsgIDs)
				}
				if raw := lastDecision(t, b); !strings.Contains(raw, tc.notice) || strings.Contains(raw, "回执尚未核实") {
					t.Errorf("wrong immediate receipt for %d", tc.code)
				}
				check := func() {
					t.Helper()
					st := e.snapshotGlobalApprovalsState()
					r := st.Items[promoted.Key]
					if len(st.Rounds) != 1 || r.CardMsgID != promoted.CardMsgID || h.posts.Load() != 1 {
						t.Fatal("lost card or extra submit")
					}
					g := st.Rounds[0]
					if g.Round != "a#1" || g.Since != sinceOne || !g.Closed.IsZero() || g.Block != tc.block ||
						g.Receipt != tc.receipt || r.Receipt != tc.receipt || !g.Submitted.Equal(r.SubmittedAt) ||
						g.Submitted.IsZero() == r.AlreadySubmitted || r.AlreadySubmitted != (tc.code == 200) {
						t.Errorf("inconsistent reservation: g=%+v receipt=%q submitted=%t", g, r.Receipt, r.AlreadySubmitted)
					}
				}
				check()
				tick()
				check()
				if e.HandleCardAction(t.Context(), a) == nil || h.posts.Load() != 1 {
					t.Fatal("old callback posted")
				}
				if tc.code == 422 {
					cur = onlyTask(t, e)
					retry := actionFrom(t, b.patchedCards[len(b.patchedCards)-1], cur, "answer")
					h.change(func() { h.replyCode = 200; h.reply = `{"queued":true}` })
					if err := e.HandleCardAction(t.Context(), retry); err != nil || h.posts.Load() != 2 || onlyTask(t, e).Receipt != "queued" {
						t.Fatal("retry failed", err)
					}
				}
				if tc.code == 409 {
					h.change(func() { h.phase = "done" })
					tick()
					if e.snapshotGlobalApprovalsState().Rounds[0].Closed.IsZero() {
						t.Fatal("rejected lock leaked")
					}
				}
			})
		}
	}
}

func TestReworkOrphanRejectsEarlierSince(t *testing.T) {
	const earlier = "2026-12-29T07:59:59.999999999+08:00"
	for name, stale := range map[string]string{
		"legacy":       `{"id":"t","phase":"needs_you","needs":{"since":"` + earlier + `"},"supervision":{"supervisor":"sup","reviews":[{"at":"` + earlier + `","verdict":"needs_user","options":[{"value":"keep","label":"保留"}]}]}}`,
		"different-id": strings.NewReplacer("2026-12-29T08:00:00+08:00", earlier, `"id":"a"`, `"id":"other"`).Replace(deadline("2036-01-01T00:00:00Z")),
	} {
		t.Run(name, func(t *testing.T) {
			h, e, b, active := fixture(t)
			if err := e.swapApproval(active, nil); err != nil {
				t.Fatal(err)
			}
			h.change(func() { h.taskJSON = stale })
			tick := func() { e.RunMonitorTick(t.Context(), time.Now()) }
			tick()
			st := e.snapshotGlobalApprovalsState()
			if len(st.Items) != 0 || len(b.sentCards) != 1 || len(st.Rounds) != 1 || st.Rounds[0].Round != active.Round || !st.Rounds[0].Closed.IsZero() || st.Rounds[0].Deadline != "" || h.posts.Load() != 0 {
				t.Fatalf("stale poll: items=%d sent=%d locks=%d", len(st.Items), len(b.sentCards), len(st.Rounds))
			}
			h.change(func() { h.taskJSON = strings.NewReplacer("T08:", "T09:", `"id":"a"`, `"id":"next"`).Replace(mixed) })
			tick()
			if r := onlyTask(t, e); r.Round != "next#1" || !r.SupervisorTargetVerified || len(b.sentCards) != 2 {
				t.Fatal("later round incorrectly filtered", r)
			}
		})
	}
}

func TestReworkVoidConflictDoesNotRetireRound(t *testing.T) {
	h, e, b, r := fixture(t)
	h.change(func() {
		h.taskJSON = strings.Replace(mixed, "pending", "accepted", 1)
		h.detailExtra = `,"active_ask":{"id":"a","round":1,"state":"rejected"}`
	})
	if clickDecision(e, r, plainValue) == nil || h.posts.Load() != 0 {
		t.Fatal("conflict posted")
	}
	e.RunMonitorTick(t.Context(), time.Now())
	st := e.snapshotGlobalApprovalsState()
	if len(st.Rounds) != 1 || !st.Rounds[0].Closed.IsZero() || st.Rounds[0].Block != "conflict" || st.Items[r.Key].DegradeReason != "conflict" || !strings.Contains(lastDecision(t, b), "冲突") {
		t.Fatal("contradictory closure retired the round")
	}
}

// Keep the original timestamp-only card pending while two numbered rounds
// share that timestamp. The first numbered card can also inherit the POST.
func advanceLegacyRounds(t *testing.T, h *decisionHub, e *Engine, b *monitorFakeBot, first globalApprovalRecord, pending bool) {
	t.Helper()
	tick := func() { e.syncGlobalPersonaApprovals(t.Context(), time.Now()) }
	if pending {
		b.failPatchErr = errors.New("temporary patch failure")
		h.change(func() { h.phase = "working" })
		tick()
	}
	for _, round := range []int{1, 2} {
		h.change(func() { h.phase, h.round = "needs_you", round })
		tick()
		r := onlyTask(t, e)
		if r.Round != fmt.Sprintf("a#%d", round) || r.Since != sinceOne || (round == 2 && (!r.SupervisorTargetVerified || r.AlreadySubmitted)) {
			t.Fatal("wrong live round", r)
		}
	}
	st := e.snapshotGlobalApprovalsState()
	if len(st.Rounds) != 2 || st.Rounds[0].Round != "a#1" || st.Rounds[1].Round != "a#2" || st.Rounds[0].Since != sinceOne || st.Rounds[1].Since != sinceOne {
		t.Fatal("two structured anchors not established")
	}
	if pending {
		if r := st.Items[first.Key]; !r.PendingExternalPatch || r.ExternalPatchAttempts != 3 || r.Round != "a#1" {
			t.Fatal("legacy retirement did not survive transient failures", r)
		}
	}
	b.failPatchErr = nil
}

func TestReworkLegacyMultiRoundWriteback(t *testing.T) {
	for _, tc := range []struct {
		code                 int
		body, receipt, block string
	}{
		{200, `{"ok":true}`, "delivered", ""},
		{200, `{"queued":true}`, "queued", ""},
		{409, `{"code":"conflict"}`, "", "conflict"},
		{422, `{}`, "", ""},
		{0, "", "", ""}, // cancel between the durable reservation and the POST
	} {
		for _, pending := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d%s/pending=%t", tc.code, tc.receipt, pending), func(t *testing.T) {
				h, e, b := decisionEngine(t)
				h.round, h.replyCode, h.reply = 0, tc.code, tc.body
				now := time.Now()
				tick := func() { e.syncGlobalPersonaApprovals(t.Context(), now) }
				tick()
				first := onlyTask(t, e)
				a := actionFrom(t, b.sentCards[0], first, "answer")
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				release := sync.OnceFunc(func() { close(h.resume) })
				defer release()
				wantPosts := int64(1)
				if tc.code == 0 {
					wantPosts = 0
					var paused atomic.Bool
					e.nowFn = func() time.Time {
						raw, err := os.ReadFile(e.store.Path())
						if err != nil {
							t.Error(err)
						}
						if strings.Contains(string(raw), "already_submitted") && paused.CompareAndSwap(false, true) {
							close(h.entered)
							<-h.resume
						}
						return now
					}
				} else {
					h.blockPost.Store(true)
				}
				done := make(chan error, 1)
				go func() { done <- e.HandleCardAction(ctx, a) }()
				barrier(t, h.entered)
				res := onlyTask(t, e)
				if !res.AlreadySubmitted || res.Round != sinceOne || res.Receipt != "unknown" || h.posts.Load() != wantPosts {
					t.Fatal("missing precondition", res)
				}
				advanceLegacyRounds(t, h, e, b, first, pending)
				if tc.code == 0 {
					cancel()
				}
				release()
				err := <-done
				if errors.Is(err, errApprovalChanged) || (err == nil) != (tc.code == 200) || h.posts.Load() != wantPosts {
					t.Errorf("result=%v posts=%d", err, h.posts.Load())
				}
				st := e.snapshotGlobalApprovalsState()
				g, next := st.Rounds[0], st.Rounds[1]
				if g.unresolved() || g.Receipt != tc.receipt || g.Block != tc.block || !g.Submitted.IsZero() != (tc.code == 200) || !next.Submitted.IsZero() || next.Block != "" || next.Receipt != "" {
					t.Fatalf("wrong reservation after return: first=%+v next=%+v", g, next)
				}
				if pending {
					for _, old := range st.Items {
						if old.PendingExternalPatch && (old.Round != "a#1" || old.Receipt != tc.receipt || old.AlreadySubmitted != (tc.code == 200)) {
							t.Fatal("retired card retained stale evidence", old)
						}
					}
				}
				tick()
				if cur := onlyTask(t, e); cur.Round != "a#2" || cur.AlreadySubmitted || !cur.SupervisorTargetVerified || len(e.snapshotGlobalApprovalsState().Items) != 1 {
					t.Fatal("wrong successor after refresh", cur)
				}
				h.change(func() { h.phase = "done" })
				tick()
				if e.snapshotGlobalApprovalsState().Rounds[0].Closed.IsZero() {
					t.Fatal("first reservation did not close")
				}
				now = now.Add(8 * 24 * time.Hour)
				h.change(func() { h.phase, h.round = "needs_you", 3 })
				tick()
				if st := e.snapshotGlobalApprovalsState(); len(st.Rounds) != 1 || st.Rounds[0].Round != "a#3" {
					t.Fatal("old locks leaked")
				}
			})
		}
	}
}

func TestReworkLegacyRetiredSwap(t *testing.T) {
	for _, rebind := range []bool{false, true} {
		t.Run(fmt.Sprintf("rebind=%t", rebind), func(t *testing.T) {
			h, e, b := decisionEngine(t)
			h.round = 0
			tick := func() { e.syncGlobalPersonaApprovals(t.Context(), time.Now()) }
			tick()
			first := onlyTask(t, e)
			advanceLegacyRounds(t, h, e, b, first, true)
			before := h.requests.Load()
			chat := first.ChatID
			if rebind {
				chat = "oc_new"
				if err := e.store.SetKV(commandP2PChatIDKey, chat); err != nil {
					t.Fatal(err)
				}
			}
			tick()
			st := e.snapshotGlobalApprovalsState()
			if _, ok := st.Items[first.Key]; ok || len(st.Items) != 1 || len(st.Rounds) != 2 || h.requests.Load() == before {
				t.Errorf("stuck retirement: cards=%d locks=%d new requests=%d", len(st.Items), len(st.Rounds), h.requests.Load()-before)
			}
			tick()
			patches := 0
			for i, mid := range b.patchedMsgIDs {
				if mid == first.CardMsgID {
					patches++
					if rebind && !strings.Contains(marshalBridgeCardUnescaped(t, b.patchedCards[i]), "卡片已失效") {
						t.Fatal("old DM received business content")
					}
				}
			}
			if patches != 1 {
				t.Errorf("old message patched %d times", patches)
			}
			if r := onlyTask(t, e); r.ChatID != chat || r.Round != "a#2" || !r.SupervisorTargetVerified || h.posts.Load() != 0 {
				t.Fatal("global approval sync blocked", r)
			}
		})
	}
}

func TestReworkInvalidHistoryKeepsCurrentCard(t *testing.T) {
	for _, history := range []string{`[{}]`, `[{"id":"a","round":3}]`} {
		t.Run(history, func(t *testing.T) {
			h, e, b := decisionEngine(t)
			tick := func() { e.syncGlobalPersonaApprovals(t.Context(), time.Now()) }
			tick()
			first := onlyTask(t, e)
			h.change(func() { h.round, h.extra = 2, `,"asks":`+history })
			api := e.persona.(GlobalTaskInspector)
			list, err := api.ListTasks(t.Context())
			if err != nil || len(list) != 1 {
				t.Fatal(err)
			}
			d, err := api.GetTask(t.Context(), "t")
			if err != nil {
				t.Fatal(err)
			}
			if x := persona.ResolveLiveTaskAsk(list[0], d, time.Now()); x.Token != "" || x.Closed || x.Reason != "unconfirmed_round" {
				t.Errorf("untrusted history yielded %+v", x)
			}
			tick()
			if cur := onlyTask(t, e); cur.CardMsgID != first.CardMsgID || cur.Round != first.Round || cur.SupervisorTargetVerified || cur.PendingExternalPatch || len(b.sentCards) != 1 || len(e.snapshotGlobalApprovalsState().Rounds) != 1 {
				t.Fatal("invalid history displaced active card", cur)
			}
			h.change(func() { h.round, h.extra = 1, "" })
			tick()
			if cur := onlyTask(t, e); cur.CardMsgID != first.CardMsgID || !cur.SupervisorTargetVerified || h.posts.Load() != 0 {
				t.Fatal("original round not restored", cur)
			}
		})
	}
}

// A second process can leave no reservation, two indistinguishable ones,
// or a concurrent reservation for a different action. Never guess a round.
func TestReworkLegacyReservationIdentity(t *testing.T) {
	for _, variant := range []string{"missing", "ambiguous", "other_action"} {
		t.Run(variant, func(t *testing.T) {
			h, e, b := decisionEngine(t)
			h.round = 0
			e.syncGlobalPersonaApprovals(t.Context(), time.Now())
			first := onlyTask(t, e)
			a := actionFrom(t, b.sentCards[0], first, "answer")
			h.blockPost.Store(true)
			release := sync.OnceFunc(func() { close(h.resume) })
			defer release()
			done := make(chan error, 1)
			go func() { done <- e.HandleCardAction(t.Context(), a) }()
			barrier(t, h.entered)
			advanceLegacyRounds(t, h, e, b, first, false)
			_, err := e.approvals(func(st *globalApprovalsState) error {
				old, next := st.Rounds[0], st.Rounds[1]
				if variant == "missing" {
					st.Rounds = st.Rounds[1:]
				} else {
					next.Submitted, next.Receipt, next.Reassign = old.Submitted, "unknown", variant == "other_action"
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			release()
			err = <-done
			st := e.snapshotGlobalApprovalsState()
			if h.posts.Load() != 1 {
				t.Fatal(h.posts.Load())
			}
			switch variant {
			case "missing":
				if !errors.Is(err, errApprovalChanged) || len(st.Rounds) != 1 || st.Rounds[0].Round != "a#2" || st.Rounds[0].Receipt != "" {
					t.Fatal("recreated missing reservation", err)
				}
			case "ambiguous":
				if !errors.Is(err, errApprovalChanged) || st.Rounds[0].Receipt != "unknown" || st.Rounds[1].Receipt != "unknown" {
					t.Fatal("guessed reservation", err)
				}
			case "other_action":
				if err != nil || st.Rounds[0].Receipt != "delivered" || st.Rounds[1].Receipt != "unknown" || !st.Rounds[1].Reassign {
					t.Fatal("crossed actions", err)
				}
			}
		})
	}
}

func readRoundState(t *testing.T, e *Engine) globalApprovalsState {
	t.Helper()
	var st globalApprovalsState
	if ok, err := e.store.GetJSON(globalApprovalsKVKey, &st); err != nil || !ok {
		t.Fatal("missing persisted approvals", err)
	}
	return st
}

func checkRoundTwoRebind(t *testing.T, h *decisionHub, e *Engine, b *monitorFakeBot) {
	t.Helper()
	active := onlyTask(t, e)
	if active.Round != "a#2" || !active.SupervisorTargetVerified || active.AlreadySubmitted || len(extractAnswerButtonActions(t, b.sentCards[len(b.sentCards)-1])) == 0 {
		t.Fatalf("expected writable second card, round=%q submitted=%t", active.Round, active.AlreadySubmitted)
	}
	if err := e.store.SetKV(commandP2PChatIDKey, "oc_rebound"); err != nil {
		t.Fatal(err)
	}
	before := h.requests.Load()
	if e.syncGlobalPersonaApprovals(t.Context(), e.now()) != 1 || h.requests.Load() == before {
		t.Fatal("DM rebind stalled global sync")
	}
	next := onlyTask(t, e)
	if next.ChatID != "oc_rebound" || next.Round != "a#2" || next.CardMsgID == active.CardMsgID || !next.SupervisorTargetVerified || next.AlreadySubmitted || len(readRoundState(t, e).Items) != 1 {
		t.Fatal("second round lost during rebind", next)
	}
}

func TestReworkPromotionBeforeEarlyReturn(t *testing.T) {
	for _, mode := range []string{"delivered", "queued", "ix_failure"} {
		for _, expiry := range []string{"", "2037-02-01T01:00:00Z"} {
			t.Run(mode+"/expiry="+expiry, func(t *testing.T) {
				h, e, b := decisionEngine(t)
				h.round = 0
				tick := func() { e.syncGlobalPersonaApprovals(t.Context(), time.Now()) }
				tick()
				first := onlyTask(t, e)
				wantPosts := int64(0)
				if mode != "ix_failure" {
					if mode == "queued" {
						h.change(func() { h.reply = `{"queued":true}` })
					}
					if err := e.HandleCardAction(t.Context(), actionFrom(t, b.sentCards[0], first, "answer")); err != nil {
						t.Fatal(err)
					}
					wantPosts = 1
				}
				h.change(func() {
					h.round = 1
					if expiry != "" {
						h.extra = `,"asks":[{"id":"a","round":1,"expires_at":"` + expiry + `"}]`
					}
					if mode == "ix_failure" {
						h.interactions = `{}`
					}
				})
				tick()
				st := readRoundState(t, e)
				cur := st.Items[first.Key]
				if len(st.Rounds) != 1 || st.Rounds[0].Round != "a#1" || cur.Round != "a#1" || cur.CardMsgID != first.CardMsgID || cur.PendingExternalPatch || st.Rounds[0].Deadline != expiry || wantPosts == 1 && cur.Receipt != mode {
					t.Errorf("promotion not atomic: card=%q locks=%+v", cur.Round, st.Rounds[0])
				}
				h.change(func() { h.round, h.extra, h.interactions = 2, "", `{"interactions":[]}` })
				tick()
				st = readRoundState(t, e)
				if len(st.Items) != 1 || len(st.Rounds) != 2 || len(b.sentCards) != 2 || st.Items[first.Key].Key != "" || st.Rounds[0].Closed.IsZero() || !st.Rounds[1].Submitted.IsZero() {
					t.Fatalf("successor swallowed: sent=%d cards=%d locks=%d", len(b.sentCards), len(st.Items), len(st.Rounds))
				}
				checkRoundTwoRebind(t, h, e, b)
				h.change(func() { h.phase = "done" })
				tick()
				st = readRoundState(t, e)
				if len(st.Items) != 0 || st.Rounds[1].Closed.IsZero() || h.posts.Load() != wantPosts {
					t.Fatal("terminal step failed or extra POST")
				}
			})
		}
	}
}

func TestReworkLegacyRetiredMigration(t *testing.T) {
	for _, firstRound := range []int{1, 2} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("restart=%d/patchFailure=%t", firstRound, fail), func(t *testing.T) {
				h, e, b := decisionEngine(t)
				h.round = 0
				tick := func() { e.syncGlobalPersonaApprovals(t.Context(), time.Now()) }
				tick()
				if err := clickDecision(e, onlyTask(t, e), "real"); err != nil {
					t.Fatal(err)
				}
				old := onlyTask(t, e)
				// Phase one persisted only the timestamp and submission on the retired card.
				old.Version, old.Receipt, old.PendingExternalPatch = "", "", true
				old.Since = "2026-12-29T08:00:00+08:00"
				if err := e.store.SetJSON(globalApprovalsKVKey, globalApprovalsState{Items: map[string]globalApprovalRecord{old.Key: old}}); err != nil {
					t.Fatal(err)
				}
				reopened, err := store.Open(e.store.Path())
				if err != nil {
					t.Fatal(err)
				}
				e = NewEngine(e.cfg, reopened, e.persona, b, b)
				h.change(func() { h.round = firstRound })
				if fail {
					b.failPatchErr = errors.New("temporary external patch failure")
				}
				tick()
				st := readRoundState(t, e)
				if len(st.Rounds) == 0 || !st.Rounds[0].Submitted.Equal(old.SubmittedAt) || !st.Rounds[0].unresolved() || st.Items[old.Key].PendingExternalPatch != fail {
					t.Errorf("missing pre-send lock: rounds=%d pending=%t", len(st.Rounds), st.Items[old.Key].PendingExternalPatch)
				}
				if firstRound == 1 {
					first := onlyTask(t, e)
					buttons := extractAnswerButtonActions(t, b.sentCards[len(b.sentCards)-1])
					err = clickDecision(e, first, "real")
					if first.Round != "a#1" || !first.AlreadySubmitted || first.SupervisorTargetVerified || len(buttons) != 0 || err == nil || h.posts.Load() != 1 {
						t.Errorf("replayed old submission: buttons=%d posts=%d", len(buttons), h.posts.Load())
					}
					h.change(func() { h.round = 2 })
					tick()
				}
				b.failPatchErr = nil
				tick()
				st = readRoundState(t, e)
				if len(st.Items) != 1 || len(st.Rounds) != 2 || st.Rounds[1].Round != "a#2" || !st.Rounds[1].Submitted.IsZero() || st.Items[old.Key].Key != "" {
					t.Fatalf("retirement poisoned successor: cards=%d locks=%d", len(st.Items), len(st.Rounds))
				}
				checkRoundTwoRebind(t, h, e, b)
				a := actionFrom(t, b.sentCards[len(b.sentCards)-1], onlyTask(t, e), "answer")
				if err := e.HandleCardAction(t.Context(), a); err != nil || h.posts.Load() != 2 {
					t.Fatal("genuine next round blocked", err)
				}
			})
		}
	}
}

func TestReworkRetentionWhileRetiredCardExists(t *testing.T) {
	h, e, b := decisionEngine(t)
	now := time.Now()
	e.nowFn = func() time.Time { return now }
	tick := func() { e.syncGlobalPersonaApprovals(t.Context(), now) }
	h.round = 0
	tick()
	first := onlyTask(t, e)
	if err := clickDecision(e, first, "real"); err != nil {
		t.Fatal(err)
	}
	b.failPatchErr = errors.New("pending until day eight")
	h.change(func() { h.phase = "working" })
	tick()
	h.change(func() { h.phase, h.round = "needs_you", 1 })
	tick()
	h.change(func() { h.phase = "done" })
	tick()
	st := readRoundState(t, e)
	if len(st.Rounds) != 1 || !st.Rounds[0].Closed.Equal(now) || !st.Items[first.Key].PendingExternalPatch {
		t.Fatal("missing closed lock or pending card")
	}
	now = now.Add(8 * 24 * time.Hour)
	h.change(func() { h.phase, h.round = "needs_you", 2 })
	tick()
	st = readRoundState(t, e)
	if len(st.Rounds) != 2 || st.Rounds[0].Round != "a#1" || !st.Items[first.Key].PendingExternalPatch || !st.Rounds[1].Submitted.IsZero() {
		t.Errorf("evicted referenced lock: locks=%d", len(st.Rounds))
	}
	b.failPatchErr = nil
	tick()
	if st = readRoundState(t, e); len(st.Items) != 1 || st.Items[first.Key].Key != "" || len(st.Rounds) != 2 || !st.Rounds[1].Submitted.IsZero() {
		t.Fatal("deletion mutated second lock")
	}
	checkRoundTwoRebind(t, h, e, b)
	h.change(func() { h.round = 3 })
	tick()
	if st = readRoundState(t, e); len(st.Rounds) != 2 || st.Rounds[0].Round != "a#2" || onlyTask(t, e).Round != "a#3" || h.posts.Load() != 1 {
		t.Fatal("unreferenced day-eight lock not reclaimed")
	}
}

func TestReworkMixedLegacyMigration(t *testing.T) {
	h, e, _ := decisionEngine(t)
	h.round = 2
	e.syncGlobalPersonaApprovals(t.Context(), time.Now())
	cur := onlyTask(t, e)
	cur.Version = ""
	old := globalApprovalRecord{Kind: "task_need", Key: "taskneed:t@" + sinceOne, TaskID: "t", Round: sinceOne, Since: sinceOne, PendingExternalPatch: true, AlreadySubmitted: true, SubmittedAt: time.Now().UTC()}
	legacy := globalApprovalsState{Items: map[string]globalApprovalRecord{cur.Key: cur, old.Key: old}}
	if err := e.store.SetJSON(globalApprovalsKVKey, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := e.approvals(nil); err != nil {
		t.Fatal(err)
	}
	st := readRoundState(t, e)
	if len(st.Rounds) != 2 || st.Items[cur.Key].AlreadySubmitted {
		t.Fatal("coexisting second round contaminated")
	}
	for _, g := range st.Rounds {
		if g.Round == "a#2" && !g.Submitted.IsZero() || g.Round == "" && !g.Submitted.Equal(old.SubmittedAt) {
			t.Fatal(g)
		}
	}
	// The same file is migrated in one transaction, independent of map order.
	for _, pair := range [][2]globalApprovalRecord{{cur, old}, {old, cur}} {
		s := globalApprovalsState{Items: legacy.Items}
		for _, r := range pair {
			if _, err := s.guard(&r, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		if len(s.Rounds) != 2 {
			t.Fatalf("order %s first merged unrelated locks", pair[0].Round)
		}
	}
}

func TestReworkMigrationFailureStopsPoll(t *testing.T) {
	h, e, b := decisionEngine(t)
	old := globalApprovalRecord{Key: "taskneed:t@" + sinceOne, TaskID: "t", Kind: "task_need", Round: sinceOne, Since: sinceOne, PendingExternalPatch: true, CardMsgID: "om_old", ChatID: "oc_owner", AlreadySubmitted: true, SubmittedAt: time.Now().UTC()}
	if err := e.store.SetJSON(globalApprovalsKVKey, globalApprovalsState{Items: map[string]globalApprovalRecord{old.Key: old}}); err != nil {
		t.Fatal(err)
	}
	// The counters and locks must commit together. Fail after constructing the migration.
	if err := e.store.SetKV(store.ApprovalDegradeCounts, "{"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.approvals(nil); err == nil || !strings.Contains(err.Error(), "invalid approval counters") {
		t.Fatal("migration failure hidden", err)
	}
	e.syncGlobalPersonaApprovals(t.Context(), time.Now())
	st := readRoundState(t, e)
	if len(st.Rounds) != 0 || len(st.Items) != 1 || h.requests.Load() != 0 || len(b.sentCards)+len(b.patchedCards) != 0 {
		t.Fatal("partial migration leaked")
	}
	if err := e.store.SetKV(store.ApprovalDegradeCounts, "{}"); err != nil {
		t.Fatal(err)
	}
	e.syncGlobalPersonaApprovals(t.Context(), time.Now())
	if cur := onlyTask(t, e); !cur.AlreadySubmitted || clickDecision(e, cur, "real") == nil || h.posts.Load() != 0 {
		t.Fatal("retry lost old reservation")
	}
}

func TestReworkPromotionFromCallback(t *testing.T) {
	h, e, b := decisionEngine(t)
	h.round = 0
	e.syncGlobalPersonaApprovals(t.Context(), time.Now())
	first := onlyTask(t, e)
	a := actionFrom(t, b.sentCards[0], first, "answer")
	h.change(func() { h.round = 1 })
	if e.HandleCardAction(t.Context(), a) == nil || h.posts.Load() != 0 {
		t.Fatal("old version posted")
	}
	st := readRoundState(t, e)
	cur := st.Items[first.Key]
	if cur.Round != "a#1" || cur.Version == first.Version || len(b.patchedCards) != 1 || st.Rounds[0].Round != cur.Round {
		t.Fatal("callback did not promote and refresh the same card")
	}
	stale := persona.LiveTaskAsk{Token: "a#2", Since: sinceOne, ExpiresAt: "2036-01-01T00:00:00Z"}
	if _, err := e.observeRound(&first, first.TaskID, stale, time.Now()); !errors.Is(err, errApprovalChanged) || len(readRoundState(t, e).Rounds) != 1 {
		t.Fatal("stale snapshot mutated promoted card", err)
	}
	retry := actionFrom(t, b.patchedCards[0], cur, "answer")
	if err := e.HandleCardAction(t.Context(), retry); err != nil || h.posts.Load() != 1 {
		t.Fatal("new version failed", err)
	}
}
