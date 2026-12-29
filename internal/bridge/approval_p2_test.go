// Author: xiaolicheng
package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

const plainValue = "pearl-ridge-42851"
const mixed = `{"id":"t","title":"待核对","phase":"needs_you","supervisor":"sup","needs":{"since":"2026-12-29T08:00:00+08:00"},"ask":{"id":"a","round":1,"question":"旧问题","status":"pending","options":[{"value":"allow","label":"只读升权项","leads_to":"写入","grants_execute":true},{"value":"pearl-ridge-42851","leads_to":"保持","grants_execute":false}]}}`

func fixture(t *testing.T) (*decisionHub, *Engine, *monitorFakeBot, globalApprovalRecord) {
	t.Helper()
	h, e, b := decisionEngine(t)
	h.taskJSON = mixed
	e.RunMonitorTick(t.Context(), time.Now())
	r := onlyTask(t, e)
	if !r.SupervisorTargetVerified || len(r.Options) != 1 || len(r.Restricted) != 1 || r.Since != sinceOne || r.Version == "" {
		t.Fatal(r)
	}
	return h, e, b, r
}

func actionFrom(t *testing.T, card map[string]any, r globalApprovalRecord, kind string) CardAction {
	t.Helper()
	for _, a := range extractCardButtonActions(t, card) {
		if a.kind == kind {
			if a.version == "" || a.version != r.Version || a.questionID != r.QuestionID {
				t.Fatal("button version/round", a, r)
			}
			return CardAction{SenderOpenID: "ou_owner", ChatID: r.ChatID, MessageID: r.CardMsgID, Kind: a.kind, QuestionID: a.questionID, Label: a.label, Version: a.version}
		}
	}
	t.Fatalf("missing %s button", kind)
	return CardAction{}
}

func TestP2MixedRealWire(t *testing.T) {
	h, e, b, r := fixture(t)
	card := b.sentCards[0]
	raw := marshalBridgeCardUnescaped(t, card)
	for _, want := range []string{"只读升权项", "选项 2", "请督办拟定可执行任务改派方案", "手机端", "电脑端", "/todos/t"} {
		if !strings.Contains(raw, want) {
			t.Fatal(want, raw)
		}
	}
	if len(extractAnswerButtonActions(t, card)) != 1 {
		t.Fatal("unexpected answers")
	}
	act := actionFrom(t, card, r, "answer")
	if act.Label != "opt:"+digest(plainValue) {
		t.Fatal(act)
	}
	for _, key := range []string{"allow", "opt:" + digest("allow"), "只读升权项", plainValue} {
		bad := act
		bad.Label = key
		if e.HandleCardAction(t.Context(), bad) == nil || h.posts.Load() != 0 {
			t.Fatal(key, h.posts.Load())
		}
	}
	for _, chat := range []string{"", "oc_group"} {
		bad := act
		bad.ChatID = chat
		if e.HandleCardAction(t.Context(), bad) == nil || h.posts.Load() != 0 {
			t.Fatal(chat)
		}
	}
	if err := e.HandleCardAction(t.Context(), act); err != nil || h.posts.Load() != 1 {
		t.Fatal(err, h.ids())
	}
	h.change(func() {
		if len(h.texts) != 1 || !strings.Contains(h.texts[0], plainValue) {
			t.Error("exact option not received", h.texts)
		}
	})
	state, err := os.ReadFile(e.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw+string(state), plainValue) {
		t.Fatal("unlabeled value exposed")
	}
}

func TestP2ReassignReceiptAndClose(t *testing.T) {
	for _, tc := range []struct{ reply, want, word string }{
		{`{"ok":true}`, "delivered", "已送达"}, {`{"queued":true}`, "queued", "已排队"}, {`{}`, "unknown", "回执尚未核实"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			h, e, b, r := fixture(t)
			h.change(func() { h.reply = tc.reply })
			a := actionFrom(t, b.sentCards[0], r, "taskask_reassign")
			if err := e.HandleCardAction(t.Context(), a); (err != nil) != (tc.want == "unknown") {
				t.Fatal(err)
			}
			got := onlyTask(t, e)
			if !got.Reassign || got.Receipt != tc.want || !strings.Contains(marshalBridgeCardUnescaped(t, b.patchedCards[0]), tc.word) {
				t.Fatal(got)
			}
			if clickDecision(e, r, plainValue) == nil || e.HandleCardAction(t.Context(), a) == nil || h.posts.Load() != 1 || !strings.HasPrefix(h.ids()[0], "lark-taskask-reassign-") {
				t.Fatal(h.ids())
			}
			h.change(func() {
				if !strings.Contains(h.texts[0], "仅请督办拟定改派方案供正常流程确认，不授予执行权，未获本人授权前不得自动取消旧只读单或自启可写任务") {
					t.Error(h.texts)
				}
			})
			now := got.SubmittedAt.Add(approvalWait)
			e.RunMonitorTick(t.Context(), now)
			last := func() string { return marshalBridgeCardUnescaped(t, b.patchedCards[len(b.patchedCards)-1]) }
			if !strings.Contains(last(), "超时") || !strings.Contains(last(), tc.word) {
				t.Fatal(last())
			}
			h.change(func() { h.phase = "working" })
			e.RunMonitorTick(t.Context(), now)
			if !strings.Contains(last(), "改派结果请以督办回复为准") || !strings.Contains(last(), `"template":"grey"`) || strings.Contains(last(), "已在 Persona 客户端") {
				t.Fatal(last())
			}
		})
	}
}

func TestP2ConflictOutranksTimeout(t *testing.T) {
	for _, state := range []string{"already_answered", "conflict"} {
		t.Run(state, func(t *testing.T) {
			h, e, b, r := fixture(t)
			if err := e.HandleCardAction(t.Context(), actionFrom(t, b.sentCards[0], r, "taskask_reassign")); err != nil {
				t.Fatal(err)
			}
			h.change(func() { h.taskJSON = strings.Replace(mixed, "pending", state, 1) })
			for i := range 3 {
				e.RunMonitorTick(t.Context(), time.Now().Add(time.Duration(i+1)*time.Hour))
				got := onlyTask(t, e)
				if got.DegradeReason != state || len(got.Restricted) > 0 || len(b.sentCards) != 1 {
					t.Fatal(i, got)
				}
				raw := marshalBridgeCardUnescaped(t, b.patchedCards[len(b.patchedCards)-1])
				for _, bad := range []string{"授权", "改派", "只读升权项", "超时", "focus_client"} {
					if strings.Contains(raw, bad) {
						t.Fatal(raw)
					}
				}
				h.change(func() {
					h.taskJSON = mixed
					if i == 1 {
						h.interactions = `{}`
					}
				})
			}
		})
	}
}

func TestP2StaleVersionRebuildAndRetry(t *testing.T) {
	for _, legacy := range []bool{true, false} {
		t.Run(fmt.Sprint(legacy), func(t *testing.T) {
			h, e, b, r := fixture(t)
			act := actionFrom(t, b.sentCards[0], r, "answer")
			if legacy {
				old := r
				old.Version = ""
				if err := e.swapApproval(r, &old); err != nil {
					t.Fatal(err)
				}
				act.Version = ""
			}
			h.change(func() {
				h.taskJSON = strings.NewReplacer("旧问题", "新问题", "保持", "不同后果", plainValue, "new-key").Replace(mixed)
			})
			if e.HandleCardAction(t.Context(), act) == nil || h.posts.Load() != 0 || len(b.patchedCards) != 1 {
				t.Fatal(h.ids())
			}
			check := func() CardAction {
				next := onlyTask(t, e)
				card := b.patchedCards[len(b.patchedCards)-1]
				raw := marshalBridgeCardUnescaped(t, card)
				if strings.Contains(raw, "旧问题") || !strings.Contains(raw, "新问题") || !strings.Contains(raw, "不同后果") || next.Version == r.Version {
					t.Fatal(raw)
				}
				return actionFrom(t, card, next, "answer")
			}
			h.change(func() { h.replyCode = 422 })
			if e.HandleCardAction(t.Context(), check()) == nil || h.posts.Load() != 1 || len(b.patchedCards) != 2 {
				t.Fatal(h.ids())
			}
			h.change(func() { h.replyCode = 0 })
			if err := e.HandleCardAction(t.Context(), check()); err != nil || h.posts.Load() != 2 || h.ids()[0] != h.ids()[1] {
				t.Fatal(err, h.ids())
			}
		})
	}
}

func TestP2DirectRevocation(t *testing.T) {
	for name, change := range map[string]func(*decisionHub){
		"expiry":                  func(h *decisionHub) { h.taskJSON = deadline("2001-01-01T00:00:00Z") },
		"same-value-new-question": func(h *decisionHub) { h.taskJSON = strings.Replace(mixed, "旧问题", "新问题", 1) },
		"same-value-new-effect":   func(h *decisionHub) { h.taskJSON = strings.Replace(mixed, "保持", "变更", 1) },
		"cross-machine":           func(h *decisionHub) { h.page = `{"sessions":[{"id":"sup","machine_id":"other"}]}` },
		"duplicate-session":       func(h *decisionHub) { h.earlySupervisor = true },
		"duplicate-task":          func(h *decisionHub) { h.taskJSON = mixed + "," + mixed },
		"linked":                  func(h *decisionHub) { h.interactions = `{"interactions":[{"id":"runtime","task_id":"t"}]}` },
	} {
		for _, kind := range []string{"answer", "taskask_reassign"} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				h, e, b, r := fixture(t)
				a := actionFrom(t, b.sentCards[0], r, kind)
				h.change(func() { change(h) })
				before := h.requests.Load()
				if e.HandleCardAction(t.Context(), a) == nil || h.posts.Load() != 0 || before == h.requests.Load() {
					t.Fatal(name, h.ids())
				}
			})
		}
	}
}

func deadline(at string) string {
	return strings.Replace(mixed, `"round":1`, `"round":1,"expires_at":"`+at+`"`, 1)
}

// Done is evaluated by the select waiting on the same task's lock. This is an
// observable contention barrier, not a guess based on elapsed wall time.
type observedWait struct {
	context.Context
	reached chan struct{}
	once    sync.Once
}

func (w *observedWait) Done() <-chan struct{} {
	w.once.Do(func() { close(w.reached) })
	return w.Context.Done()
}

func barrier(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(4 * time.Second):
		t.Fatal("barrier not reached")
	}
}

func TestP2LockBeforeReads(t *testing.T) {
	h, e, b, r := fixture(t)
	a := actionFrom(t, b.sentCards[0], r, "answer")
	other := actionFrom(t, b.sentCards[0], r, "taskask_reassign")
	h.block.Store(true)
	release := sync.OnceFunc(func() { close(h.resume) })
	defer release()
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- e.HandleCardAction(t.Context(), a) }()
	barrier(t, h.entered)
	before := h.requests.Load()
	w := &observedWait{Context: t.Context(), reached: make(chan struct{})}
	go func() { second <- e.submitDecision(w, other) }()
	barrier(t, w.reached)
	if h.requests.Load() != before || h.posts.Load() != 0 {
		t.Fatal("read outside gate")
	}
	release()
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err == nil || h.posts.Load() != 1 || onlyTask(t, e).Reassign {
		t.Fatal(err, h.ids())
	}
}

func TestP2ConcurrentReceiptAndRollback(t *testing.T) {
	for _, code := range []int{200, 422} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			h, e, b, r := fixture(t)
			h.blockPost.Store(true)
			h.change(func() { h.replyCode = code; h.reply = `{"queued":true}` })
			release := sync.OnceFunc(func() { close(h.resume) })
			defer release()
			result := make(chan error, 1)
			a := actionFrom(t, b.sentCards[0], r, "taskask_reassign")
			go func() { result <- e.HandleCardAction(t.Context(), a) }()
			barrier(t, h.entered)
			const end = "2036-01-01T00:00:00Z"
			h.change(func() {
				h.taskJSON = deadline(end)
				if code == 422 {
					h.page = `{"sessions":[{"id":"other"}]}`
				}
			})
			e.RunMonitorTick(t.Context(), time.Now())
			got := onlyTask(t, e)
			if got.Receipt != "unknown" || !got.AlreadySubmitted || got.NeedsPatch || got.ExpiresAt != end || len(b.patchedCards) != 1 {
				t.Fatal("reservation not visible", got)
			}
			release()
			err := <-result
			got = onlyTask(t, e)
			if h.posts.Load() != 1 || got.NeedsPatch || got.ExpiresAt != end || len(b.patchedCards) != 2 {
				t.Fatal(err, got, len(b.patchedCards))
			}
			if code == 422 {
				if err == nil || got.AlreadySubmitted || got.Reassign || got.DegradeReason != "missing_machine" || got.SupervisorTargetVerified || len(extractAnswerButtonActions(t, b.patchedCards[1])) > 0 {
					t.Fatal(err, got)
				}
			} else if err != nil || got.Receipt != "queued" || !strings.Contains(marshalBridgeCardUnescaped(t, b.patchedCards[1]), "已排队") {
				t.Fatal(err, got)
			}
		})
	}
}

func TestP2DeadlineRememberedBeforeFailedInteraction(t *testing.T) {
	for _, replacement := range []string{mixed, deadline("2038-01-01T00:00:00Z")} {
		t.Run(fmt.Sprint(len(replacement)), func(t *testing.T) {
			h, e, b, r := fixture(t)
			a := actionFrom(t, b.sentCards[0], r, "answer")
			h.change(func() { h.taskJSON = deadline("2036-01-01T08:00:00.123+08:00"); h.interactions = "{}" })
			if e.HandleCardAction(t.Context(), a) == nil || h.posts.Load() != 0 {
				t.Fatal(h.ids())
			}
			h.change(func() { h.taskJSON = replacement; h.interactions = `{"interactions":[]}` })
			st, err := store.Open(e.store.Path())
			if err != nil {
				t.Fatal(err)
			}
			restarted := NewEngine(e.cfg, st, e.persona, b, b)
			if restarted.HandleCardAction(t.Context(), a) == nil || h.posts.Load() != 0 {
				t.Fatal(h.ids())
			}
			if cur := onlyTask(t, restarted); cur.ExpiresAt != "2036-01-01T00:00:00.123Z" || cur.SupervisorTargetVerified {
				t.Fatal(cur)
			}
		})
	}
}

func TestP2MigrationFencingAndRoundLock(t *testing.T) {
	for _, oldChat := range []string{"oc_group", ""} {
		t.Run(oldChat, func(t *testing.T) {
			h, e, b, r := fixture(t)
			if err := clickDecision(e, r, plainValue); err != nil {
				t.Fatal(err)
			}
			old := onlyTask(t, e)
			old.ChatID = oldChat
			old.NeedsPatch = true
			old.Since = "2026-12-29T08:00:00+08:00"
			// Model an actual phase-one file without any phase-two round lock.
			if err := e.store.SetJSON(globalApprovalsKVKey, globalApprovalsState{Items: map[string]globalApprovalRecord{old.Key: old}}); err != nil {
				t.Fatal(err)
			}
			h.change(func() { h.interactions = "{}" })
			e.RunMonitorTick(t.Context(), time.Now())
			if len(b.patchedCards) != 2 || len(e.snapshotGlobalApprovalsState().Items) != 0 {
				t.Fatal("old card not invalidated")
			}
			raw := marshalBridgeCardUnescaped(t, b.patchedCards[1])
			for _, bad := range []string{"待核对", "旧问题", "改派", "/todos/", "只读升权项"} {
				if strings.Contains(raw, bad) {
					t.Fatal(raw)
				}
			}
			h.change(func() { h.interactions = `{"interactions":[]}`; h.taskJSON = ""; h.round = 0 })
			reopened, err := store.Open(e.store.Path())
			if err != nil {
				t.Fatal(err)
			}
			e = NewEngine(e.cfg, reopened, e.persona, b, b)
			e.RunMonitorTick(t.Context(), time.Now())
			cur := onlyTask(t, e)
			if cur.ChatID != "oc_owner" || !cur.AlreadySubmitted || clickDecision(e, cur, "real") == nil || h.posts.Load() != 1 {
				t.Fatal(cur)
			}
			h.change(func() { h.round = 2 })
			e.RunMonitorTick(t.Context(), time.Now())
			next := onlyTask(t, e)
			if next.Round != "a#2" || clickDecision(e, next, "real") != nil || h.posts.Load() != 2 {
				t.Fatal(next, h.ids())
			}
		})
	}
}

func TestP2FencedTwoEngines(t *testing.T) {
	h, e, b, r := fixture(t)
	other, err := store.Open(e.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	lease, won, err := other.AcquireOrRenewLease("A", 1, time.Minute, time.Now())
	if err != nil || !won {
		t.Fatal(err)
	}
	e.SetLeaderEpoch(lease.Epoch)
	for _, owner := range []string{"", "B"} {
		e.LeaderOwner = owner
		if !errors.Is(e.swapApproval(r, nil), store.ErrStaleLeaderEpoch) {
			t.Fatal("owner allowed", owner)
		}
	}
	e.LeaderOwner = "A"
	h.blockPost.Store(true)
	release := sync.OnceFunc(func() { close(h.resume) })
	defer release()
	done := make(chan error, 1)
	go func() { done <- clickDecision(e, r, plainValue) }()
	barrier(t, h.entered)
	if err := other.ReleaseLease("A"); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(e.swapApproval(r, nil), store.ErrStaleLeaderEpoch) {
		t.Fatal("released leader")
	}
	next, won, err := other.AcquireOrRenewLease("B", 2, time.Minute, time.Now())
	if err != nil || !won {
		t.Fatal(err)
	}
	successor := NewEngine(e.cfg, other, e.persona, b, b)
	successor.LeaderOwner = "B"
	successor.SetLeaderEpoch(next.Epoch)
	pending := onlyTask(t, successor)
	if !pending.AlreadySubmitted || pending.Receipt != "unknown" {
		t.Fatal(pending)
	}
	release()
	if err := <-done; !errors.Is(err, store.ErrStaleLeaderEpoch) {
		t.Fatal(err)
	}
	e.retryExternalResolutionPatch(t.Context(), r.Key, pending, time.Now())
	if len(b.patchedCards) > 0 || clickDecision(successor, r, plainValue) == nil || h.posts.Load() != 1 {
		t.Fatal("stale leader", h.ids())
	}
	if _, won, err = other.AcquireOrRenewLease("B", 2, time.Minute, time.Now().Add(-time.Hour)); !won || err != nil {
		t.Fatal(err)
	}
	if !errors.Is(successor.swapApproval(pending, nil), store.ErrStaleLeaderEpoch) {
		t.Fatal("expired owner")
	}
}

func TestP2Capacity(t *testing.T) {
	h, e, b := decisionEngine(t)
	h.taskJSON = mixed
	now := time.Now()
	_, err := e.approvals(func(st *globalApprovalsState) error {
		st.Rounds = append(st.Rounds, &roundLock{Task: "past", Round: "a#1", Since: sinceOne})
		for i := 1; i < maxRounds; i++ {
			st.Rounds = append(st.Rounds, &roundLock{Task: fmt.Sprint(i), Round: "a#1", Submitted: now.Add(-30 * 24 * time.Hour), Receipt: "unknown"})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	e.RunMonitorTick(t.Context(), now)
	if len(b.sentCards) != 0 || len(e.snapshotGlobalApprovalsState().Rounds) != maxRounds {
		t.Fatal("active locks evicted")
	}
	if err := e.commitGlobalApprovalSent("new", globalApprovalRecord{Key: "new", TaskID: "new", Kind: "task_need", Round: "a#2"}); !errors.Is(err, errRoundCapacity) {
		t.Fatal(err)
	}
	h.change(func() { h.taskJSON = `{"id":"past","phase":"completed"}` })
	e.RunMonitorTick(t.Context(), now)
	if !e.snapshotGlobalApprovalsState().Rounds[0].Closed.Equal(now) {
		t.Fatal("terminal not observed at capacity")
	}
	h.change(func() { h.taskJSON = mixed })
	e.RunMonitorTick(t.Context(), now.Add(7*24*time.Hour))
	if len(b.sentCards) != 0 {
		t.Fatal("evicted at retention boundary")
	}
	e.RunMonitorTick(t.Context(), now.Add(8*24*time.Hour))
	if len(b.sentCards) != 1 || len(e.snapshotGlobalApprovalsState().Rounds) != maxRounds {
		t.Fatal("closed lock not reclaimed")
	}
}

func TestP2InvalidationRetry(t *testing.T) {
	_, e, b := decisionEngine(t)
	broken, err := store.Open(filepath.Join(t.TempDir(), strings.Repeat("z", 245)))
	if err != nil {
		t.Fatal(err)
	}
	e.store = broken
	b.failPatchErr = errors.New("230072 edit limit")
	if e.finishSend(t.Context(), "q", globalApprovalRecord{Key: "q", CardMsgID: "m"}) == nil || len(e.pendingResolvedPatches) != 1 {
		t.Fatal("orphan")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	e.retryAllPendingResolvedPatches(ctx, time.Now())
	if e.pendingResolvedPatches["msg:m"].attempts != 1 {
		t.Fatal("cancel consumed retry")
	}
	e.invalidateCard(ctx, "cancelled")
	if rec, ok := e.pendingResolvedPatches["msg:cancelled"]; !ok || rec.attempts != 0 {
		t.Fatal("cancelled first attempt charged", rec)
	}
	for i := range 140 {
		e.recordPendingResolvedPatch(t.Context(), "", fmt.Sprint(i), map[string]any{"tag": "test"}, time.Now())
	}
	if len(e.pendingResolvedPatches) != 128 {
		t.Fatal(len(e.pendingResolvedPatches))
	}
	b.failPatchErr = nil
	e.retryAllPendingResolvedPatches(t.Context(), time.Now())
	if len(b.patchedCards) != 8 {
		t.Fatal(len(b.patchedCards))
	}
}

func TestP2CardSize(t *testing.T) {
	r := globalApprovalRecord{Title: strings.Repeat("问", 32000), SupervisorTargetVerified: true, Restricted: []string{strings.Repeat("题", 30000)}, SessionURL: "http://127.0.0.1/" + strings.Repeat("x", 30000), Key: strings.Repeat("q", 30000)}
	for i, candidate := range []globalApprovalRecord{
		r,
		{Title: "URL", SessionURL: r.SessionURL},
		{Title: "focus", Key: r.Key},
		{Title: "label", SupervisorTargetVerified: true, OptionDetails: []cards.ApprovalOption{{Label: r.Title, Value: "opt:ref"}}},
		{Title: r.Title, AlreadySubmitted: true},
		{Title: "mixed", SupervisorTargetVerified: true, Restricted: []string{"授权"}, SessionURL: r.SessionURL},
	} {
		raw, err := json.Marshal(candidate.taskCard())
		if err != nil || len(raw) > 28000 || !strings.Contains(string(raw), "手机端") || !strings.Contains(string(raw), "电脑端") || strings.Contains(string(raw), "open_url") || strings.Contains(string(raw), "focus_client") {
			t.Fatal(i, len(raw), err)
		}
	}
}

type sendBarrier struct {
	Messenger
	returned chan string
	resume   chan struct{}
}

func (b sendBarrier) SendCard(ctx context.Context, c string, card map[string]any) (string, error) {
	id, err := b.Messenger.SendCard(ctx, c, card)
	b.returned <- id
	select {
	case <-b.resume:
	case <-ctx.Done():
	}
	return id, err
}

func TestP2QueueCallbackBeforeSendReturns(t *testing.T) {
	h, e, _ := decisionEngine(t)
	h.phase = "working"
	h.interactions = `{"interactions":[{"id":"q","kind":"question","questions":[{"question":"choose","options":[{"label":"first"},{"label":"second"}]}]}]}`
	h.reply = `{"answer_delivery":"queued"}`
	gate := sendBarrier{e.commandBot, make(chan string, 1), make(chan struct{})}
	e.commandBot = gate
	release := sync.OnceFunc(func() { close(gate.resume) })
	defer release()
	done := make(chan struct{})
	go func() { defer close(done); e.RunMonitorTick(t.Context(), time.Now()) }()
	a := CardAction{Kind: "answer", SenderOpenID: "ou_owner", ChatID: "oc_owner", QuestionID: "q", Label: "second"}
	select {
	case a.MessageID = <-gate.returned:
	case <-time.After(3 * time.Second):
		t.Fatal("no first card")
	}
	if err := e.HandleCardAction(t.Context(), a); !errors.Is(err, persona.ErrInteractionQueued) {
		t.Fatal(err)
	}
	before := e.snapshotGlobalApprovalsState().Items["ix:q"]
	release()
	barrier(t, done)
	after := e.snapshotGlobalApprovalsState().Items["ix:q"]
	if !before.AlreadySubmitted || !after.AlreadySubmitted || after.CardMsgID != a.MessageID || before.ChoiceHash != after.ChoiceHash || !errors.Is(e.HandleCardAction(t.Context(), a), persona.ErrInteractionQueued) || h.posts.Load() != 1 {
		t.Fatal(before, after, h.ids())
	}
}

func TestP2RepeatedUnlabeledAndMalformed(t *testing.T) {
	for _, options := range []string{
		`{"value":"v"},{"value":"v","label":"duplicate"}`,
		`{"value":"v"},{"value":"v","grants_execute":true}`,
		`{"value":"v","grants_execute":null},{"value":"w","grants_execute":true}`,
		`{"value":"v","grants_execute":0}`,
	} {
		t.Run(options, func(t *testing.T) {
			h, e, b := decisionEngine(t)
			h.taskJSON = mixed[:strings.Index(mixed, `"options":[`)] + `"options":[` + options + `]}}`
			e.RunMonitorTick(t.Context(), time.Now())
			r := onlyTask(t, e)
			if r.DegradeReason != "conflict" || len(extractCardButtonActions(t, b.sentCards[0])) > 0 || clickDecision(e, r, "v") == nil || h.posts.Load() != 0 {
				t.Fatal(r)
			}
		})
	}
}

func TestP2ReminderAndRoundGrant(t *testing.T) {
	h, e, b := decisionEngine(t)
	h.taskJSON = strings.Replace(mixed, `"question"`, `"grants_execute":true,"question"`, 1)
	e.cfg.Notifications.ApprovalRemindMin = 1
	now := time.Now()
	e.RunMonitorTick(t.Context(), now)
	r := onlyTask(t, e)
	actionFrom(t, b.sentCards[0], r, "taskask_reassign")
	if len(extractAnswerButtonActions(t, b.sentCards[0])) != 0 || clickDecision(e, r, plainValue) == nil || h.posts.Load() != 0 {
		t.Fatal(r)
	}
	e.RunMonitorTick(t.Context(), now.Add(2*time.Minute))
	if len(b.sentCards) != 2 {
		t.Fatal(len(b.sentCards))
	}
	for _, a := range extractCardButtonActions(t, b.sentCards[1]) {
		if a.kind == "answer" || a.kind == "taskask_reassign" {
			t.Fatal(a)
		}
	}
}

func TestP2ReservationRechecksLatestDeadline(t *testing.T) {
	h, e, b, r := fixture(t)
	h.blockSession.Store(true)
	release := sync.OnceFunc(func() { close(h.resume) })
	defer release()
	h.change(func() { h.taskJSON = deadline("2038-01-01T00:00:00Z") })
	a := actionFrom(t, b.sentCards[0], r, "answer")
	done := make(chan error, 1)
	go func() { done <- e.HandleCardAction(t.Context(), a) }()
	barrier(t, h.entered)
	other, err := store.Open(e.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	peer := NewEngine(e.cfg, other, e.persona, b, b)
	_, err = peer.approvals(func(st *globalApprovalsState) error {
		if st.Rounds[0].Deadline != "2038-01-01T00:00:00Z" {
			t.Fatal(st.Rounds[0])
		}
		st.Rounds[0].Deadline = "2037-01-01T00:00:00Z"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	release()
	if err = <-done; err == nil || h.posts.Load() != 0 || onlyTask(t, e).AlreadySubmitted {
		t.Fatal("extended during GET", err, h.ids())
	}
}

func TestP2VersionConflictDuringLiveRead(t *testing.T) {
	h, e, b, r := fixture(t)
	a := actionFrom(t, b.sentCards[0], r, "answer")
	h.blockSession.Store(true)
	release := sync.OnceFunc(func() { close(h.resume) })
	defer release()
	done := make(chan error, 1)
	go func() { done <- e.HandleCardAction(t.Context(), a) }()
	barrier(t, h.entered)
	h.change(func() {
		h.taskJSON = strings.NewReplacer("旧问题", "改后问题", "保持", "新后果").Replace(mixed)
	})
	e.RunMonitorTick(t.Context(), time.Now())
	release()
	if err := <-done; err == nil || h.posts.Load() != 0 || len(b.patchedCards) != 1 {
		t.Fatal(err, h.ids(), len(b.patchedCards))
	}
	next := onlyTask(t, e)
	raw := marshalBridgeCardUnescaped(t, b.patchedCards[0])
	if !strings.Contains(raw, "改后问题") || !strings.Contains(raw, "新后果") || strings.Contains(raw, "旧问题") || next.Version == r.Version {
		t.Fatal(raw)
	}
	if err := e.HandleCardAction(t.Context(), actionFrom(t, b.patchedCards[0], next, "answer")); err != nil || h.posts.Load() != 1 {
		t.Fatal(err, h.ids())
	}
}

func TestP2RollbackBehindInflightPatch(t *testing.T) {
	h, e, b, r := fixture(t)
	h.blockPost.Store(true)
	releasePost := sync.OnceFunc(func() { close(h.resume) })
	defer releasePost()
	h.change(func() { h.replyCode = 422 })
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var once sync.Once
	e.commandBot = unlockedPatchBot{e.commandBot, func() { once.Do(func() { close(entered); <-release }) }}
	a := actionFrom(t, b.sentCards[0], r, "taskask_reassign")
	done := make(chan error, 1)
	go func() { done <- e.HandleCardAction(t.Context(), a) }()
	barrier(t, h.entered)
	tick := make(chan struct{})
	go func() { defer close(tick); e.RunMonitorTick(t.Context(), time.Now()) }()
	barrier(t, entered)
	releasePost()
	if err := <-done; err == nil || !onlyTask(t, e).NeedsPatch || onlyTask(t, e).AlreadySubmitted {
		t.Fatal(err)
	}
	unblock()
	barrier(t, tick)
	if len(b.patchedCards) != 2 || onlyTask(t, e).NeedsPatch {
		t.Fatal("rollback patch lost", len(b.patchedCards))
	}
	actionFrom(t, b.patchedCards[1], onlyTask(t, e), "taskask_reassign")
}

func TestP2BlockedReceipt(t *testing.T) {
	for _, reason := range []string{"already_answered", "conflict"} {
		t.Run(reason, func(t *testing.T) {
			h, e, b, r := fixture(t)
			h.change(func() { h.replyCode = 409; h.reply = fmt.Sprintf(`{"code":%q}`, reason) })
			if err := e.HandleCardAction(t.Context(), actionFrom(t, b.sentCards[0], r, "taskask_reassign")); err == nil {
				t.Fatal("accepted conflict")
			}
			e.RunMonitorTick(t.Context(), time.Now().Add(time.Hour))
			got := onlyTask(t, e)
			if got.DegradeReason != reason || got.AlreadySubmitted || got.Receipt != "" || got.SupervisorTargetVerified || len(got.Restricted) > 0 || h.posts.Load() != 1 {
				t.Fatal(got)
			}
		})
	}
}

// Advance the clock only after the real reservation is visible on disk.
func TestP2ExpiresDuringReservationFlush(t *testing.T) {
	for _, kind := range []string{"answer", "taskask_reassign"} {
		t.Run(kind, func(t *testing.T) {
			h, e, b, r := fixture(t)
			a := actionFrom(t, b.sentCards[0], r, kind)
			now := time.Now()
			expiry := now.Add(time.Minute)
			h.change(func() { h.taskJSON = deadline(expiry.Format(time.RFC3339Nano)) })
			reserved := false
			e.nowFn = func() time.Time {
				raw, err := os.ReadFile(e.store.Path())
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(raw), "already_submitted") {
					reserved = true
				}
				if reserved {
					return expiry
				}
				return now
			}
			err := e.HandleCardAction(t.Context(), a)
			cur := onlyTask(t, e)
			if !reserved || err == nil || h.posts.Load() != 0 || cur.AlreadySubmitted || cur.SupervisorTargetVerified || len(b.patchedCards) != 1 || len(extractAnswerButtonActions(t, b.patchedCards[0])) != 0 {
				t.Fatalf("reserved=%t err=%v posts=%d locked=%t enabled=%t", reserved, err, h.posts.Load(), cur.AlreadySubmitted, cur.SupervisorTargetVerified)
			}
		})
	}
}

func TestP2UnknownSurvivesMissingCardAtCapacity(t *testing.T) {
	h, e, b, r := fixture(t)
	h.change(func() { h.reply = "disconnect" })
	if err := e.HandleCardAction(t.Context(), actionFrom(t, b.sentCards[0], r, "taskask_reassign")); err == nil || h.posts.Load() != 1 {
		t.Fatal(err, h.posts.Load())
	}
	if err := e.swapApproval(onlyTask(t, e), nil); err != nil {
		t.Fatal(err)
	}
	_, err := e.approvals(func(st *globalApprovalsState) error {
		if len(st.Rounds) != 1 || st.Rounds[0].Receipt != "unknown" || !st.Rounds[0].Reassign {
			t.Fatal(st.Rounds)
		}
		for i := 1; i < maxRounds; i++ {
			st.Rounds = append(st.Rounds, &roundLock{Task: fmt.Sprint(i), Round: "a#1", Submitted: time.Now(), Receipt: "unknown"})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(e.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	next := NewEngine(e.cfg, reopened, e.persona, b, b)
	next.RunMonitorTick(t.Context(), time.Now().Add(30*24*time.Hour))
	cur := onlyTask(t, next)
	if !cur.AlreadySubmitted || !cur.Reassign || cur.Receipt != "unknown" || cur.DegradeReason != "queued_timeout" || cur.CardMsgID == r.CardMsgID || clickDecision(next, cur, plainValue) == nil || h.posts.Load() != 1 {
		t.Fatal(cur, h.posts.Load())
	}
}
