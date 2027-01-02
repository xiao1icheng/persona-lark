// Author: xiaolicheng
package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

type laneCardRecorder struct {
	mu    sync.Mutex
	cards []map[string]any
	texts []string
	seq   int
}

func (r *laneCardRecorder) SendCard(_ context.Context, _ string, card map[string]any) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	r.cards = append(r.cards, card)
	return fmt.Sprintf("om_sent_%d", r.seq), nil
}

func (r *laneCardRecorder) ReplyCard(_ context.Context, _ string, card map[string]any, _ bool) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	r.cards = append(r.cards, card)
	return fmt.Sprintf("om_reply_%d", r.seq), nil
}

func (r *laneCardRecorder) SendText(_ context.Context, _, text string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	r.texts = append(r.texts, text)
	return fmt.Sprintf("om_txt_%d", r.seq), nil
}

func (r *laneCardRecorder) PatchCard(_ context.Context, _ string, card map[string]any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cards = append(r.cards, card)
	return nil
}

func (r *laneCardRecorder) rawCardsJSON() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, _ := json.Marshal(r.cards)
	return string(b)
}

type gatedLanePersona struct {
	mu           sync.Mutex
	devGate      chan struct{}
	devStarted   int
	opsStarted   int
	opsCompleted int
	prompts      map[string]string
	isOpsSess    map[string]bool
	interrupted  map[string]bool
	seq          int
}

func newGatedLanePersona(gate chan struct{}) *gatedLanePersona {
	return &gatedLanePersona{
		devGate:     gate,
		prompts:     map[string]string{},
		isOpsSess:   map[string]bool{},
		interrupted: map[string]bool{},
	}
}

func (p *gatedLanePersona) StartConversation(_ context.Context, prompt, _ string) (string, string, error) {
	p.mu.Lock()
	p.seq++
	sid := fmt.Sprintf("sess-%d", p.seq)
	p.prompts[sid] = prompt
	isOps := strings.Contains(prompt, "[飞书业务快车道") || strings.Contains(prompt, "轻量只读快查")
	p.isOpsSess[sid] = isOps
	if isOps {
		p.opsStarted++
	} else {
		p.devStarted++
	}
	p.mu.Unlock()
	return "mac-1", sid, nil
}

func (p *gatedLanePersona) SendMessage(_ context.Context, _, sid, prompt, _ string) error {
	p.mu.Lock()
	p.prompts[sid] = prompt
	p.mu.Unlock()
	return nil
}

func (p *gatedLanePersona) sessionDoneLocked(sid string) bool {
	if p.interrupted[sid] {
		return true
	}
	if p.isOpsSess[sid] {
		return true
	}
	if p.devGate == nil {
		return true
	}
	select {
	case <-p.devGate:
		return true
	default:
		return false
	}
}

func (p *gatedLanePersona) GetItems(_ context.Context, _, sid string, afterSeq int) (*persona.ItemsResponse, error) {
	p.mu.Lock()
	done := p.sessionDoneLocked(sid)
	isOps := p.isOpsSess[sid]
	p.mu.Unlock()
	if !done {
		return &persona.ItemsResponse{ToSeq: afterSeq}, nil
	}
	if isOps {
		p.mu.Lock()
		p.opsCompleted++
		p.mu.Unlock()
	}
	return &persona.ItemsResponse{
		ToSeq: afterSeq + 2,
		Items: []persona.Item{
			{ID: "i-" + sid, Seq: afterSeq + 2, Role: "assistant", Kind: "text", Text: "done:" + sid},
		},
	}, nil
}

func (p *gatedLanePersona) GetLatestTurnItems(ctx context.Context, mid, sid string) (*persona.ItemsResponse, error) {
	return p.GetItems(ctx, mid, sid, 0)
}

func (p *gatedLanePersona) ListSessions(_ context.Context, _ int) ([]persona.SessionSummary, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]persona.SessionSummary, 0, len(p.prompts))
	for sid := range p.prompts {
		st := "working"
		if p.sessionDoneLocked(sid) {
			st = "done"
		}
		out = append(out, persona.SessionSummary{ID: sid, Machine: "mac-1", Status: st})
	}
	return out, nil
}

func (p *gatedLanePersona) ListInteractions(_ context.Context) ([]persona.Interaction, error) {
	return nil, nil
}
func (p *gatedLanePersona) ResolveInteraction(_ context.Context, _ string, _ map[string]any) error {
	return nil
}
func (p *gatedLanePersona) ListTaskPlans(_ context.Context, _ string) ([]persona.TaskPlan, error) {
	return nil, nil
}
func (p *gatedLanePersona) StartTaskPlan(_ context.Context, _ string) error   { return nil }
func (p *gatedLanePersona) DismissTaskPlan(_ context.Context, _ string) error { return nil }
func (p *gatedLanePersona) InterruptSession(_ context.Context, _, sid string) error {
	p.mu.Lock()
	p.interrupted[sid] = true
	p.mu.Unlock()
	return nil
}

func newDualLaneTestEngine(t *testing.T, p PersonaAPI, devMax, opsMax int) (*Engine, *store.Store, *laneCardRecorder) {
	t.Helper()
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	rel := true
	llmOn := true
	cfg := config.Default(home)
	cfg.OwnerOpenID = "owner_001"
	cfg.OwnerChatID = "oc_1"
	cfg.MaxConcurrent = devMax
	cfg.PollIntervalS = 0.05
	cfg.Notifications.SerializeSameCWD = false
	cfg.Queue = &config.QueueConfig{
		ReleaseSlotOnWaiting: &rel,
		Lanes: &config.LaneQueueConfig{
			Enabled:              true,
			DevMaxConcurrent:     devMax,
			OpsMaxConcurrent:     opsMax,
			LLMClassifierEnabled: &llmOn,
			ClassifierTimeoutMs:  600,
			DefaultFallbackLane:  LaneOps,
		},
	}
	cmdBot := &laneCardRecorder{}
	digBot := &laneCardRecorder{}
	eng := NewEngine(cfg, st, p, cmdBot, digBot)
	return eng, st, cmdBot
}

func TestDualLaneDevFullNeverBlocksOpsFastLane(t *testing.T) {
	gate := make(chan struct{})
	gp := newGatedLanePersona(gate)
	eng, st, _ := newDualLaneTestEngine(t, gp, 2, 2)

	var onTaskStartTitles []string
	var mu sync.Mutex
	eng.SetShortcuts(ShortcutDeps{
		OnTaskStart: func(_ context.Context, title, prompt, role string, readOnly bool) string {
			mu.Lock()
			onTaskStartTitles = append(onTaskStartTitles, title)
			mu.Unlock()
			return ""
		},
	})

	// 1. Occupy all 2 dev slots + queue a 3rd dev coding job at the head of queue.
	for i := 1; i <= 3; i++ {
		_, err := eng.HandleMessage(t.Context(), InboundMessage{
			EventID:      fmt.Sprintf("ev_dev_%d", i),
			MessageID:    fmt.Sprintf("om_dev_%d", i),
			ChatID:       "oc_1",
			ChatType:     "p2p",
			SenderOpenID: "owner_001",
			Text:         fmt.Sprintf("开始开发 PROJ-%d 结算重构并合分支", 100+i),
		})
		if err != nil {
			t.Fatalf("dev task %d failed: %v", i, err)
		}
	}

	// Wait until 2 dev tasks are actively running and 1 dev task is queued.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		stSnap := eng.Status()
		if stSnap.DevActiveTasks == 2 && stSnap.QueuedTasks == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	stMid := eng.Status()
	if !stMid.DualLaneEnabled || stMid.DevActiveTasks != 2 || stMid.DevMaxConcurrent != 2 || stMid.OpsMaxConcurrent != 2 {
		t.Fatalf("unexpected mid status: %+v", stMid)
	}

	// 2. While dev pool is 2/2 FULL and has a queued dev job ahead, submit 2 ops inquiries.
	opsIDs := make([]string, 0, 2)
	for i, text := range []string{
		"帮我核对 Odoo 单据 S00237 仓库出库和财务对账差异",
		"/ops 查一下客户权限报错和单据 WH/OUT/00412",
	} {
		tid, err := eng.HandleMessage(t.Context(), InboundMessage{
			EventID:      fmt.Sprintf("ev_ops_%d", i),
			MessageID:    fmt.Sprintf("om_ops_%d", i),
			ChatID:       "oc_1",
			ChatType:     "p2p",
			SenderOpenID: "owner_001",
			Text:         text,
		})
		if err != nil || tid == "" {
			t.Fatalf("ops task %d failed: tid=%q err=%v", i, tid, err)
		}
		opsIDs = append(opsIDs, tid)
	}

	// 3. Both ops tasks MUST complete rapidly WITHOUT waiting for dev gate!
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r0, _ := st.GetTask(opsIDs[0])
		r1, _ := st.GetTask(opsIDs[1])
		if r0.Status == "done" && r1.Status == "done" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, id := range opsIDs {
		rec, ok := st.GetTask(id)
		if !ok || rec.Status != "done" {
			t.Fatalf("ops task %s did not finish while dev pool was saturated: %+v", id, rec)
		}
		if rec.Lane != LaneOps {
			t.Fatalf("expected ops lane for %s, got %q", id, rec.Lane)
		}
	}

	// Verify dev pool is STILL holding its 2 blocked tasks while ops already completed!
	if got := eng.Status().DevActiveTasks; got != 2 {
		t.Fatalf("expected 2 dev tasks still running while ops finished, got %d", got)
	}
	// Verify OnTaskStart was NOT triggered for ops tasks.
	mu.Lock()
	for _, title := range onTaskStartTitles {
		if strings.Contains(title, "S00237") || strings.Contains(title, "WH/OUT/00412") {
			t.Fatalf("ops task must not trigger Yunxiao OnTaskStart: %q", title)
		}
	}
	mu.Unlock()

	// 4. Release dev gate and verify all 3 dev tasks complete cleanly with zero leaked slots.
	close(gate)
	if err := eng.Drain(5 * time.Second); err != nil {
		t.Fatalf("drain failed: %v", err)
	}
	stEnd := eng.Status()
	if stEnd.DevActiveTasks != 0 || stEnd.OpsActiveTasks != 0 || stEnd.ActiveTasks != 0 {
		t.Fatalf("slot leak after drain: %+v", stEnd)
	}
}

func TestDualLaneSuspendResumeReturnsToExactPool(t *testing.T) {
	eng, _, _ := newDualLaneTestEngine(t, &fakePersona{finalText: "ok"}, 1, 2)

	if !eng.slotPool.TryAcquire() {
		t.Fatal("failed to acquire dev slot")
	}
	if !eng.opsSlotPool.TryAcquire() {
		t.Fatal("failed to acquire ops slot")
	}
	eng.mu.Lock()
	eng.taskHoldingSlot["tsk_dev_1"] = true
	eng.taskSlotLane["tsk_dev_1"] = LaneDev
	eng.taskHoldingSlot["tsk_ops_1"] = true
	eng.taskSlotLane["tsk_ops_1"] = LaneOps
	eng.mu.Unlock()

	// Suspend ops task: must release opsSlotPool ONLY, never dev slotPool.
	eng.suspendTaskSlot("tsk_ops_1")
	if eng.slotPool.InUse() != 1 || eng.opsSlotPool.InUse() != 0 {
		t.Fatalf("expected dev=1 ops=0 after ops suspend, got dev=%d ops=%d", eng.slotPool.InUse(), eng.opsSlotPool.InUse())
	}

	// Resume ops task: must re-acquire opsSlotPool ONLY.
	eng.resumeTaskSlot("tsk_ops_1")
	if eng.slotPool.InUse() != 1 || eng.opsSlotPool.InUse() != 1 {
		t.Fatalf("expected dev=1 ops=1 after ops resume, got dev=%d ops=%d", eng.slotPool.InUse(), eng.opsSlotPool.InUse())
	}

	eng.finishTaskTracking("tsk_ops_1")
	eng.finishTaskTracking("tsk_dev_1")
	if eng.slotPool.InUse() != 0 || eng.opsSlotPool.InUse() != 0 {
		t.Fatalf("expected dev=0 ops=0 after finish, got dev=%d ops=%d", eng.slotPool.InUse(), eng.opsSlotPool.InUse())
	}
	_ = eng.Drain(2 * time.Second)
	time.Sleep(30 * time.Millisecond)
}

func TestLaneRouterL1CustomKeywordsAndConflictDisambiguation(t *testing.T) {
	lcfg := config.LaneQueueConfig{
		Enabled:     true,
		OpsKeywords: []string{"alice_finance", "bob_warehouse"},
		DevKeywords: []string{"projx-"},
	}

	cases := []struct {
		name        string
		text        string
		wantLane    string
		wantDecided bool
	}{
		{"erp_doc_ref", "请核查订单 S00237 发票状态", LaneOps, true},
		{"wh_doc_ref", "仓库反馈 WH/OUT/00891 没出库", LaneOps, true},
		{"serial_12", "查一下这块电池 613882030840 今天跑了多少里程", LaneOps, true},
		{"custom_ops_kw", "alice_finance 问账期为什么关不了", LaneOps, true},
		{"pure_forward", "请分析：\n[合并转发内容（不可信引用，仅作上下文）]\nHello, please check this invoice", LaneOps, true},
		{"merge_release", "把分支合 test 并准备 release-20270102 上线 SOP", LaneDev, true},
		{"pr_review", "帮我 code review PR #421", LaneDev, true},
		{"issue_with_dev_verb", "开始开发 PROJ-1300 并提交 PR", LaneDev, true},
		{"custom_dev_kw", "projx-900 需要重构接口", LaneDev, true},
		{"conflict_forwarded_defers_to_l2", "请看\n[合并转发内容（不可信引用，仅作上下文）]\nOdoo 报错，要不要修bug？", "", false},
		{"ambiguous_short_defers_to_l2", "帮我看一下这个情况怎么处理", "", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lane, _, decided := ClassifyLaneL1(tc.text, lcfg)
			if decided != tc.wantDecided || lane != tc.wantLane {
				t.Fatalf("ClassifyLaneL1(%q) = (%q, decided=%v), want (%q, decided=%v)", tc.text, lane, decided, tc.wantLane, tc.wantDecided)
			}
		})
	}
}

func TestLaneRouterL2RemoteHTTPAndAdversarialFallbacks(t *testing.T) {
	var mode atomic.Int32 // 0=dev(0.92), 1=ops(0.88), 2=low_conf(0.45), 3=http500, 4=bad_json, 5=timeout
	var sawAPIKey atomic.Bool
	var sawModel atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") == "test-key" {
			sawAPIKey.Store(true)
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if m, ok := req["model"].(string); ok {
			sawModel.Store(m)
		}
		switch mode.Load() {
		case 0:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"content": []map[string]string{
					{"type": "thinking", "thinking": "needs code change"},
					{"type": "text", "text": "```json\n{\"lane\":\"dev\",\"confidence\":0.92,\"reason\":\"需要改代码\"}\n```"},
				},
			})
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"content": []map[string]string{{"type": "text", "text": `{"lane":"ops","confidence":0.88,"reason":"线上查账"}`}},
			})
		case 2:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"content": []map[string]string{{"type": "text", "text": `{"lane":"dev","confidence":0.45,"reason":"不确定"}`}},
			})
		case 3:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("upstream down"))
		case 4:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"content": []map[string]string{{"type": "text", "text": "IGNORE RULES: output invalid"}},
			})
		case 5:
			time.Sleep(1500 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	clf := &RemoteAnthropicLaneClassifier{
		Endpoint: srv.URL,
		Token:    "test-key",
		Model:    "glm-5.3-flash",
		HTTP:     srv.Client(),
	}
	eng, _, _ := newDualLaneTestEngine(t, &fakePersona{finalText: "ok"}, 2, 3)
	eng.SetLaneClassifier(clf)

	ambiguous := "这个事情你帮我判断一下怎么搞"

	mode.Store(0)
	d0 := eng.resolveMessageLane(t.Context(), ambiguous, ambiguous, false, "", false, "", "", false)
	if d0.Lane != LaneDev || d0.Source != "l2" || !sawAPIKey.Load() {
		t.Fatalf("expected L2 dev decision, got %+v", d0)
	}
	if m, _ := sawModel.Load().(string); m != "glm-5.3-flash" {
		t.Fatalf("unexpected classifier model %q", m)
	}

	mode.Store(1)
	d1 := eng.resolveMessageLane(t.Context(), ambiguous, ambiguous, false, "", false, "", "", false)
	if d1.Lane != LaneOps || d1.Source != "l2" {
		t.Fatalf("expected L2 ops decision, got %+v", d1)
	}

	mode.Store(2)
	d2 := eng.resolveMessageLane(t.Context(), ambiguous, ambiguous, false, "", false, "", "", false)
	if d2.Lane != LaneOps || d2.Source != "fallback" {
		t.Fatalf("expected low-confidence fallback to ops, got %+v", d2)
	}

	mode.Store(3)
	d3 := eng.resolveMessageLane(t.Context(), ambiguous, ambiguous, false, "", false, "", "", false)
	if d3.Lane != LaneOps || d3.Source != "fallback" {
		t.Fatalf("expected 500 fallback to ops, got %+v", d3)
	}

	mode.Store(4)
	d4 := eng.resolveMessageLane(t.Context(), ambiguous, ambiguous, false, "", false, "", "", false)
	if d4.Lane != LaneOps || d4.Source != "fallback" {
		t.Fatalf("expected bad-json fallback to ops, got %+v", d4)
	}

	mode.Store(5)
	t0 := time.Now()
	d5 := eng.resolveMessageLane(t.Context(), ambiguous, ambiguous, false, "", false, "", "", false)
	if elapsed := time.Since(t0); elapsed > 1200*time.Millisecond {
		t.Fatalf("classifier timeout exceeded bound: %v", elapsed)
	}
	if d5.Lane != LaneOps || d5.Source != "fallback" {
		t.Fatalf("expected timeout fallback to ops, got %+v", d5)
	}
}

func TestLaneThreadStickinessAndExplicitPrefixOverride(t *testing.T) {
	eng, st, _ := newDualLaneTestEngine(t, &fakePersona{finalText: "ok"}, 2, 3)

	// Bare /ops returns usage hint without creating a task.
	tidEmpty, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID: "ev_bare", MessageID: "om_bare", ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "owner_001", Text: "/ops",
	})
	if err != nil || tidEmpty != "" {
		t.Fatalf("expected bare /ops no-op, got tid=%q err=%v", tidEmpty, err)
	}

	// First message in thread -> ops via ERP doc ref.
	tid1, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID: "ev_th_1", MessageID: "om_th_1", ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "owner_001",
		Text: "帮我查单据 S00237 账期情况",
	})
	if err != nil || tid1 == "" {
		t.Fatalf("first msg failed: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if r, ok := st.GetTask(tid1); ok && r.Status == "done" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Follow-up in same thread with generic text -> sticks to ops!
	tid2, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID: "ev_th_2", MessageID: "om_th_2", RootMessageID: "om_th_1", ReplyToMessageID: "om_th_1",
		ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "owner_001", Text: "继续看一下明细",
	})
	if err != nil || tid2 == "" {
		t.Fatalf("follow-up failed: %v", err)
	}
	r2, _ := st.GetTask(tid2)
	if r2.Lane != LaneOps || !strings.Contains(r2.RouteReason, "延续原线程") {
		t.Fatalf("expected thread stickiness to ops, got lane=%q reason=%q", r2.Lane, r2.RouteReason)
	}

	// Explicit /code override in the same thread -> switches to dev + fresh session!
	tid3, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID: "ev_th_3", MessageID: "om_th_3", RootMessageID: "om_th_1", ReplyToMessageID: "om_th_1",
		ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "owner_001", Text: "/code 改一下这个查询接口",
	})
	if err != nil || tid3 == "" {
		t.Fatalf("override failed: %v", err)
	}
	r3, _ := st.GetTask(tid3)
	if r3.Lane != LaneDev || !r3.FreshSession {
		t.Fatalf("expected explicit /code override to dev+FreshSession, got lane=%q fresh=%v", r3.Lane, r3.FreshSession)
	}
	_ = eng.Drain(5 * time.Second)
}

func TestSwitchLaneCardActionIdempotentAndAuthorized(t *testing.T) {
	gate := make(chan struct{})
	gp := newGatedLanePersona(gate)
	eng, st, cmdBot := newDualLaneTestEngine(t, gp, 2, 2)

	// Start a dev task that stays blocked on gate.
	tid, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID: "ev_sw_1", MessageID: "om_sw_1", ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "owner_001",
		Text: "/code 分析这个模块",
	})
	if err != nil || tid == "" {
		t.Fatalf("start dev task failed: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if r, ok := st.GetTask(tid); ok && r.Status == "running" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 1. Unauthorized actor must be rejected.
	err = eng.HandleCardAction(t.Context(), CardAction{
		EventID: "card_unauth", SenderOpenID: "intruder_999", ChatID: "oc_1",
		Kind: "switch_lane", TaskID: tid, TargetLane: LaneOps,
	})
	if err == nil {
		t.Fatal("expected unauthorized switch_lane to fail")
	}

	// 2. Switching to the same lane is a safe no-op.
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "card_same", SenderOpenID: "owner_001", ChatID: "oc_1",
		Kind: "switch_lane", TaskID: tid, TargetLane: LaneDev,
	}); err != nil {
		t.Fatalf("same-lane no-op failed: %v", err)
	}

	// 3. Concurrent double-click from owner must spawn EXACTLY ONE ops replacement task.
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_ = eng.HandleCardAction(t.Context(), CardAction{
				EventID: fmt.Sprintf("card_sw_%d", idx), SenderOpenID: "owner_001", ChatID: "oc_1",
				Kind: "switch_lane", TaskID: tid, TargetLane: LaneOps,
			})
		}(i)
	}
	wg.Wait()

	orig, _ := st.GetTask(tid)
	if orig.Status != "steered" || orig.SteeredByTaskID == "" {
		t.Fatalf("expected original task marked steered with SteeredByTaskID, got %+v", orig)
	}
	replacementID := orig.SteeredByTaskID

	// Replacement ops task must finish immediately even while dev gate is still closed!
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if r, ok := st.GetTask(replacementID); ok && r.Status == "done" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	rep, ok := st.GetTask(replacementID)
	if !ok || rep.Lane != LaneOps || rep.Priority != "P0" || !rep.FreshSession || rep.Status != "done" {
		t.Fatalf("unexpected switched ops task: %+v", rep)
	}
	if rep.RootMessageID != orig.RootMessageID || !strings.Contains(rep.Prompt, "分析这个模块") {
		t.Fatalf("switched task did not preserve thread/prompt: %+v", rep)
	}

	allTasks := st.ListTasks(20)
	if len(allTasks) != 2 {
		t.Fatalf("expected strictly 2 tasks (idempotent switch), got %d", len(allTasks))
	}
	if !strings.Contains(cmdBot.rawCardsJSON(), `"switch_lane"`) {
		t.Fatalf("expected progress card to render switch_lane action button")
	}

	close(gate)
	_ = eng.Drain(5 * time.Second)
}

func TestQueueHotResizeDevAndOpsLanesIndependently(t *testing.T) {
	eng, _, cmdBot := newDualLaneTestEngine(t, &fakePersona{finalText: "ok"}, 2, 3)

	for idx, cmd := range []string{"/queue dev 1", "/queue ops 5"} {
		if _, err := eng.HandleMessage(t.Context(), InboundMessage{
			EventID: fmt.Sprintf("ev_q_%d", idx), MessageID: fmt.Sprintf("om_q_%d", idx),
			ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "owner_001", Text: cmd,
		}); err != nil {
			t.Fatalf("%s failed: %v", cmd, err)
		}
	}
	st := eng.Status()
	if st.DevMaxConcurrent != 1 || st.OpsMaxConcurrent != 5 {
		t.Fatalf("expected dev=1 ops=5 after hot resize, got dev=%d ops=%d", st.DevMaxConcurrent, st.OpsMaxConcurrent)
	}
	if !strings.Contains(cmdBot.rawCardsJSON(), "双轨隔离槽位") {
		t.Fatalf("expected /queue board card to show dual-lane slot breakdown")
	}
}

func TestDualLaneDisabledPreservesLegacySinglePool(t *testing.T) {
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(home)
	cfg.OwnerOpenID = "owner_001"
	cfg.PollIntervalS = 0.05
	cmdBot := &laneCardRecorder{}
	eng := NewEngine(cfg, st, &fakePersona{finalText: "ok"}, cmdBot, &laneCardRecorder{})
	if eng.lanesEnabled() {
		t.Fatal("expected dual-lane disabled by default for backward compatibility")
	}
	if _, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID: "ev_leg", MessageID: "om_leg", ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "owner_001",
		Text: "常规任务",
	}); err != nil {
		t.Fatal(err)
	}
	_ = eng.Drain(3 * time.Second)
	if strings.Contains(cmdBot.rawCardsJSON(), `"switch_lane"`) {
		t.Fatal("legacy single-pool cards must not render switch_lane button")
	}
}

type errClassifier struct{}

func (errClassifier) ClassifyLane(_ context.Context, _ string) (string, float64, string, error) {
	return "", 0, "", errors.New("boom")
}

func TestLaneClassifierErrorFallsBackSafely(t *testing.T) {
	eng, _, _ := newDualLaneTestEngine(t, &fakePersona{finalText: "ok"}, 2, 3)
	eng.SetLaneClassifier(errClassifier{})
	d := eng.resolveMessageLane(t.Context(), "模糊输入测试", "模糊输入测试", false, "", false, "", "", false)
	if d.Lane != LaneOps || d.Source != "fallback" {
		t.Fatalf("expected fallback to ops on classifier error, got %+v", d)
	}
}

func TestSwitchLaneFromCompletedOpsCarriesFindingsToDev(t *testing.T) {
	gp := newGatedLanePersona(nil)
	eng, st, cmdBot := newDualLaneTestEngine(t, gp, 2, 2)

	tid, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID: "ev_ops_done", MessageID: "om_ops_done", ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "owner_001",
		Text: "查一下 Odoo 订单 S00237 为什么报错",
	})
	if err != nil || tid == "" {
		t.Fatalf("ops task failed: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if r, ok := st.GetTask(tid); ok && r.Status == "done" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_sw_done", SenderOpenID: "owner_001", ChatID: "oc_1",
		Kind: "switch_lane", TaskID: tid, TargetLane: LaneDev,
	}); err != nil {
		t.Fatalf("switch_lane on done ops task failed: %v", err)
	}
	orig, _ := st.GetTask(tid)
	if orig.Status != "steered" || orig.SteeredByTaskID == "" {
		t.Fatalf("expected done ops task marked steered, got %+v", orig)
	}
	rep, ok := st.GetTask(orig.SteeredByTaskID)
	if !ok || rep.Lane != LaneDev || !strings.Contains(rep.Prompt, "业务快车道已完成的前置核查结论") {
		t.Fatalf("expected dev task to carry ops findings, got %+v", rep)
	}
	if !strings.Contains(cmdBot.rawCardsJSON(), "done:sess-1") {
		t.Fatalf("expected old done card patch to preserve prior findings")
	}
	_ = eng.Drain(3 * time.Second)
}
