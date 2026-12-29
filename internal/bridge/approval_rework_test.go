// Author: xiaolicheng
package bridge

import (
	"errors"
	"fmt"
	"strings"
	"sync"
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
			if got.DegradeReason != tc.block || got.Receipt != "unknown" || !got.AlreadySubmitted || strings.Contains(lastDecision(t, b), "已送达") {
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
