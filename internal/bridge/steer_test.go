// Author: xiaolicheng
package bridge

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/prompts"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

type steerTestPersona struct {
	mu              sync.Mutex
	gates           map[string]chan struct{} // prompt substring -> block gate
	coordinatorGate chan struct{}
	sessionSt       map[string]string
	sessionTitles   map[string]string
	startedPrompts  []string
	sentMessages    map[string][]string
	interruptedSids []string
	extraSessions   []persona.SessionSummary
	seq             atomic.Int64
}

func newSteerTestPersona() *steerTestPersona {
	return &steerTestPersona{
		gates:         map[string]chan struct{}{},
		sessionSt:     map[string]string{},
		sessionTitles: map[string]string{},
		sentMessages:  map[string][]string{},
	}
}

func (p *steerTestPersona) StartConversation(ctx context.Context, prompt, clientMsgID string) (string, string, error) {
	sid := "sess_" + clientMsgID
	p.mu.Lock()
	p.startedPrompts = append(p.startedPrompts, prompt)
	var gate chan struct{}
	if strings.Contains(prompt, "【多任务中途纠偏调度指令") {
		gate = p.coordinatorGate
	} else {
		for k, ch := range p.gates {
			if strings.Contains(prompt, k) {
				gate = ch
				break
			}
		}
	}
	p.sessionSt[sid] = "working"
	p.mu.Unlock()

	if gate != nil {
		go func() {
			select {
			case <-gate:
			case <-ctx.Done():
			}
			p.mu.Lock()
			if p.sessionSt[sid] == "working" {
				p.sessionSt[sid] = "done"
			}
			p.mu.Unlock()
		}()
		return "m1", sid, nil
	}
	p.mu.Lock()
	p.sessionSt[sid] = "done"
	p.mu.Unlock()
	return "m1", sid, nil
}

func (p *steerTestPersona) SendMessage(ctx context.Context, machineID, sessionID, text, clientMsgID string) error {
	p.mu.Lock()
	p.sentMessages[sessionID] = append(p.sentMessages[sessionID], text)
	p.sessionSt[sessionID] = "done"
	p.mu.Unlock()
	return nil
}

func (p *steerTestPersona) InterruptSession(ctx context.Context, machineID, sessionID string) error {
	p.mu.Lock()
	p.interruptedSids = append(p.interruptedSids, sessionID)
	p.sessionSt[sessionID] = "idle"
	p.mu.Unlock()
	return nil
}

func (p *steerTestPersona) GetItems(ctx context.Context, machineID, sessionID string, afterSeq int) (*persona.ItemsResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.sessionSt[sessionID]
	if st == "working" {
		return &persona.ItemsResponse{ToSeq: 1}, nil
	}
	return &persona.ItemsResponse{
		ToSeq: 2,
		Items: []persona.Item{{ID: "item_" + sessionID, Seq: 2, Role: "assistant", Kind: "text", Text: "已按最新方向调整完成:" + sessionID}},
	}, nil
}

func (p *steerTestPersona) GetLatestTurnItems(ctx context.Context, machineID, sessionID string) (*persona.ItemsResponse, error) {
	return p.GetItems(ctx, machineID, sessionID, 0)
}

func (p *steerTestPersona) ListSessions(ctx context.Context, limit int) ([]persona.SessionSummary, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]persona.SessionSummary, 0, len(p.sessionSt)+len(p.extraSessions))
	for sid, st := range p.sessionSt {
		out = append(out, persona.SessionSummary{
			SessionID: sid,
			MachineID: "m1",
			Title:     p.sessionTitles[sid],
			Status:    st,
		})
	}
	out = append(out, p.extraSessions...)
	return out, nil
}

func (p *steerTestPersona) ListInteractions(ctx context.Context) ([]persona.Interaction, error) {
	return nil, nil
}
func (p *steerTestPersona) ResolveInteraction(ctx context.Context, ixID string, payload map[string]any) error {
	return nil
}
func (p *steerTestPersona) ListTaskPlans(ctx context.Context, sessionID string) ([]persona.TaskPlan, error) {
	return nil, nil
}
func (p *steerTestPersona) StartTaskPlan(ctx context.Context, planID string) error   { return nil }
func (p *steerTestPersona) DismissTaskPlan(ctx context.Context, planID string) error { return nil }

type recordingSteerBot struct {
	mu      sync.Mutex
	cards   []map[string]any
	patched []map[string]any
	texts   []string
	nextID  atomic.Int64
}

func (b *recordingSteerBot) nextMsgID() string {
	return "om_card_" + string(rune('a'+b.nextID.Add(1)%26)) + "_" + shortHex(2)
}

func (b *recordingSteerBot) SendCard(_ context.Context, _ string, card map[string]any) (string, error) {
	b.mu.Lock()
	b.cards = append(b.cards, card)
	b.mu.Unlock()
	return b.nextMsgID(), nil
}
func (b *recordingSteerBot) ReplyCard(_ context.Context, _ string, card map[string]any, _ bool) (string, error) {
	b.mu.Lock()
	b.cards = append(b.cards, card)
	b.mu.Unlock()
	return b.nextMsgID(), nil
}
func (b *recordingSteerBot) SendText(_ context.Context, _, text string) (string, error) {
	b.mu.Lock()
	b.texts = append(b.texts, text)
	b.mu.Unlock()
	return b.nextMsgID(), nil
}
func (b *recordingSteerBot) PatchCard(_ context.Context, _ string, card map[string]any) error {
	b.mu.Lock()
	b.patched = append(b.patched, card)
	b.mu.Unlock()
	return nil
}

func cardHasTemplate(c map[string]any, tpl string) bool {
	hdr, _ := c["header"].(map[string]any)
	got, _ := hdr["template"].(string)
	return got == tpl
}

func newSteerTestEngine(t *testing.T, maxConc int, p PersonaAPI, bot Messenger) (*Engine, *store.Store) {
	t.Helper()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(tmp)
	cfg.OwnerOpenID = "ou_owner"
	cfg.MaxConcurrent = maxConc
	cfg.PollIntervalS = 0.02
	cfg.TurnTimeoutS = 30
	cfg.DefaultCWD = tmp
	cfg.Notifications.SerializeSameCWD = false
	cfg.Notifications.ReactionReceipt = false
	eng := NewEngine(cfg, st, p, bot, bot)
	t.Cleanup(func() { _ = eng.Drain(3 * time.Second) })
	return eng, st
}

func TestSteerIntentClassificationAndAdversarialNoFalsePositives(t *testing.T) {
	active := []store.TaskRecord{
		{TaskID: "tsk_aaaa11", Title: "A 修复登录弹窗", CWD: "/ws/op", Status: "running"},
		{TaskID: "tsk_bbbb22", Title: "B 优化库存筛选", CWD: "/ws/ticket", Status: "running"},
		{TaskID: "tsk_cccc33", Title: "C 重构订单导出", CWD: "/ws/odoo", Status: "queued"},
	}

	// Must trigger auto multi-task steer (works for arbitrary task counts & naming, not limited to A/B/C/D)
	largeActive := append(append([]store.TaskRecord(nil), active...),
		store.TaskRecord{TaskID: "tsk_dddd44", Title: "PROJ-9004 账单对账任务", CWD: "/ws/demo", Status: "running"},
		store.TaskRecord{TaskID: "tsk_eeee55", Title: "PROJ-9005 业务导出报表", CWD: "/ws/demo", Status: "running"},
		store.TaskRecord{TaskID: "tsk_ffff66", Title: "工单打印排版优化", CWD: "/ws/ticket", Status: "running"},
		store.TaskRecord{TaskID: "tsk_gggg77", Title: "库存预警通知", CWD: "/ws/odoo", Status: "queued"},
		store.TaskRecord{TaskID: "tsk_hhhh88", Title: "海外多语言导出校验", CWD: "/ws/op", Status: "running"},
	)
	mustMatch := []string{
		"刚派的活里，B 改用方案 2，C 顺便加上字段 X，其他继续",
		"B 改用方案 2，C 顺便加字段 X",
		"库存筛选改成按时间倒序，订单导出加上时间戳",
		"tsk_bbbb22 先别按老方案了，改成方案 2",
		"前面那个别做了，直接换思路",
		"第2个和第3个调整一下，其他继续",
		"第 6 个和第 8 个改用新策略，后三个顺便补上单元测试",
		"PROJ-9005 顺便加上字段校验，海外多语言导出校验改成只导出英文",
	}
	for _, msg := range mustMatch {
		if !ShouldAutoMultiTaskSteer(msg, largeActive) {
			t.Errorf("expected ShouldAutoMultiTaskSteer=true for %q", msg)
		}
	}

	// Adversarial non-steer messages: MUST NOT falsely bypass concurrency queue!
	mustNotMatch := []string{
		"帮我开发一个全新的个人头像裁剪模块",
		"新开一个任务，把个人设置页按钮改成蓝色",
		"进度怎么样了？",
		"跑完了没",
		"/dev 修复报表导出",
		"/fast 查一下状态",
	}
	for _, msg := range mustNotMatch {
		if ShouldAutoMultiTaskSteer(msg, active) {
			t.Errorf("adversarial false positive: ShouldAutoMultiTaskSteer must be false for %q", msg)
		}
	}

	// Progress-only queries must never interrupt running thread tasks
	for _, q := range []string{"进度怎么样了", "好了没", "现在到哪一步了", "status?"} {
		if !IsProgressQueryOnly(q) {
			t.Errorf("expected IsProgressQueryOnly=true for %q", q)
		}
	}
	if IsProgressQueryOnly("进度慢了，别按原方案跑了，改成方案2") {
		t.Errorf("message containing explicit redirect cue must not be classified as progress-query-only")
	}

	// Explicit /steer command parsing & coalescer bypass
	ref, instr, ok := parseSteerCommand("/steer tsk_bbbb22 改用方案 2")
	if !ok || ref != "tsk_bbbb22" || instr != "改用方案 2" {
		t.Fatalf("unexpected parseSteerCommand with ref: ok=%v ref=%q instr=%q", ok, ref, instr)
	}
	ref2, instr2, ok2 := parseSteerCommand("/纠偏 B 改方案2，C 加字段X")
	if !ok2 || ref2 != "" || instr2 != "B 改方案2，C 加字段X" {
		t.Fatalf("unexpected parseSteerCommand multi-task: ok=%v ref=%q instr=%q", ok2, ref2, instr2)
	}
	for _, cmd := range []string{"/steer B 改一下", "/纠偏 tsk_123456 停", "/改向 换方案2"} {
		if !isInlineCommandText(cmd) {
			t.Errorf("expected isInlineCommandText(%q)=true to bypass 5s coalesce debounce", cmd)
		}
	}
}

func TestMultiTaskSteerBypassesFullSlotPoolWithInFlightSnapshot(t *testing.T) {
	p := newSteerTestPersona()
	gateA := make(chan struct{})
	gateB := make(chan struct{})
	p.gates["TASK_ALPHA_A"] = gateA
	p.gates["TASK_BETA_B"] = gateB
	p.extraSessions = []persona.SessionSummary{
		{SessionID: "sess_app_D", MachineID: "m1", Title: "D 日报聚合", Status: "working", Activity: "running tests"},
	}

	bot := &recordingSteerBot{}
	eng, st := newSteerTestEngine(t, 2, p, bot) // 2/2 slots will be saturated by A and B
	defer func() {
		close(gateA)
		close(gateB)
		if err := eng.Drain(5 * time.Second); err != nil {
			t.Error(err)
		}
	}()
	ctx := context.Background()

	idA, err := eng.HandleMessage(ctx, InboundMessage{
		MessageID: "om_a", ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "ou_owner",
		Text: "A 任务 TASK_ALPHA_A 修复登录弹窗",
	})
	if err != nil || idA == "" {
		t.Fatalf("task A failed: %v", err)
	}
	idB, err := eng.HandleMessage(ctx, InboundMessage{
		MessageID: "om_b", ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "ou_owner",
		Text: "B 任务 TASK_BETA_B 优化库存筛选",
	})
	if err != nil || idB == "" {
		t.Fatalf("task B failed: %v", err)
	}

	// Wait until both A and B occupy 2/2 slots and are running
	waitUntil(t, 3*time.Second, func() bool {
		ra, _ := st.GetTask(idA)
		rb, _ := st.GetTask(idB)
		return ra.Status == "running" && rb.Status == "running" && eng.slotPool.InUse() == 2
	}, "expected A and B to be running with both slots occupied")

	// C is an ordinary unrelated task -> MUST remain queued while 2/2 slots are full!
	idC, err := eng.HandleMessage(ctx, InboundMessage{
		MessageID: "om_c", ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "ou_owner",
		Text: "帮我新建一个独立的个人头像裁剪页面",
	})
	if err != nil || idC == "" {
		t.Fatalf("task C failed: %v", err)
	}
	if rc, _ := st.GetTask(idC); rc.Status != "queued" {
		t.Fatalf("unrelated task C must stay queued when slots are full, got status=%s", rc.Status)
	}

	// Now send a mid-flight multi-task redirect while 2/2 slots are STILL full!
	steerID, err := eng.HandleMessage(ctx, InboundMessage{
		MessageID: "om_steer", ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "ou_owner",
		Text: "刚派的活里，B 改用方案 2，D 顺便加字段 X，A 继续别动",
	})
	if err != nil || steerID == "" {
		t.Fatalf("multi-task steer failed: %v", err)
	}

	// The terminal record is visible before the worker's deferred cleanup.
	// Wait for both milestones while A and B still hold the regular slots.
	waitUntil(t, 3*time.Second, func() bool {
		rs, _ := st.GetTask(steerID)
		return rs.Status == "done" && eng.activeSteerCoordinators.Load() == 0
	}, "coordinator did not finish and release its reservation while both slots were occupied")
	rs, _ := st.GetTask(steerID)
	if rs.Status != "done" || rs.Role != "steer" || !rs.SteerFastLane {
		t.Fatalf("expected steer coordinator done via fast-lane while slots full, got: %+v", rs)
	}

	// Verify coordinator prompt carries MultiTaskSteerDirective + <in_flight_tasks> with A, B, C, and direct Persona session D
	p.mu.Lock()
	var steerPrompt string
	for _, pr := range p.startedPrompts {
		if strings.Contains(pr, "【多任务中途纠偏调度指令") {
			steerPrompt = pr
			break
		}
	}
	p.mu.Unlock()
	for _, want := range []string{"<in_flight_tasks>", idA, idB, idC, "sess_app_D", "source=persona_direct", "B 改用方案 2", "agent_interrupt"} {
		if !strings.Contains(steerPrompt, want) {
			t.Fatalf("coordinator prompt missing %q:\n%s", want, steerPrompt)
		}
	}

	// The coordinator must not unblock C or consume a regular slot.
	if rc, _ := st.GetTask(idC); rc.Status != "queued" {
		t.Fatalf("ordinary task C should still be queued while A & B hold slots, got %s", rc.Status)
	}
	if eng.slotPool.InUse() != 2 || eng.isTaskInFlight(steerID) {
		t.Fatal("expected only A and B to remain in flight")
	}
}

func TestSingleTaskSteerInterruptsRunningTaskAndReusesSessionWithoutRedErrorCard(t *testing.T) {
	p := newSteerTestPersona()
	gateB := make(chan struct{})
	p.gates["TASK_SINGLE_B"] = gateB

	bot := &recordingSteerBot{}
	eng, st := newSteerTestEngine(t, 1, p, bot) // 1/1 slot occupied by B
	ctx := context.Background()

	idB, err := eng.HandleMessage(ctx, InboundMessage{
		MessageID: "om_root_b", ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "ou_owner",
		Text: "TASK_SINGLE_B 按方案 1 实现库存筛选",
	})
	if err != nil || idB == "" {
		t.Fatalf("task B failed: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rb, _ := st.GetTask(idB)
		if rb.Status == "running" && rb.PersonaSessionID != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	rbBefore, _ := st.GetTask(idB)
	if rbBefore.PersonaSessionID == "" {
		t.Fatalf("expected running task B with PersonaSessionID, got %+v", rbBefore)
	}

	// 1. Adversarial: pure progress query in thread MUST NOT interrupt B!
	_, _ = eng.HandleMessage(ctx, InboundMessage{
		MessageID: "om_q_prog", RootMessageID: "om_root_b", ReplyToMessageID: "om_root_b",
		ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "ou_owner",
		Text: "进度怎么样了？",
	})
	p.mu.Lock()
	intCountAfterQuery := len(p.interruptedSids)
	p.mu.Unlock()
	if intCountAfterQuery != 0 {
		t.Fatalf("pure progress query must not interrupt running task, got %d interrupts", intCountAfterQuery)
	}

	// 2. Real mid-flight thread reply redirect -> MUST interrupt B immediately and reuse sess_B via SendMessage!
	newID, err := eng.HandleMessage(ctx, InboundMessage{
		MessageID: "om_steer_b", RootMessageID: "om_root_b", ReplyToMessageID: "om_root_b",
		ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "ou_owner",
		Text: "先停一下，别用方案 1 了，改用方案 2",
	})
	if err != nil || newID == "" || newID == idB {
		t.Fatalf("thread steer failed: newID=%q err=%v", newID, err)
	}

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rn, _ := st.GetTask(newID)
		if rn.Status == "done" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	close(gateB)
	_ = eng.Drain(5 * time.Second)

	rbAfter, _ := st.GetTask(idB)
	if rbAfter.Status != "steered" || rbAfter.SteeredByTaskID != newID {
		t.Fatalf("expected old task B marked steered->%s, got status=%s steered_by=%s", newID, rbAfter.Status, rbAfter.SteeredByTaskID)
	}

	p.mu.Lock()
	interrupted := append([]string(nil), p.interruptedSids...)
	sent := append([]string(nil), p.sentMessages[rbBefore.PersonaSessionID]...)
	p.mu.Unlock()

	if len(interrupted) == 0 || interrupted[0] != rbBefore.PersonaSessionID {
		t.Fatalf("expected InterruptSession(%s), got %v", rbBefore.PersonaSessionID, interrupted)
	}
	foundSteerMsg := false
	for _, s := range sent {
		if strings.Contains(s, "【中途纠偏指令") && strings.Contains(s, "改用方案 2") {
			foundSteerMsg = true
			break
		}
	}
	if !foundSteerMsg {
		t.Fatalf("expected redirected SendMessage on same session %s, got %v", rbBefore.PersonaSessionID, sent)
	}

	// Verify old task B never emitted a scary red error card!
	bot.mu.Lock()
	for _, c := range bot.cards {
		if cardHasTemplate(c, "red") {
			t.Fatalf("steered task must not emit a red error card: %+v", c)
		}
	}
	bot.mu.Unlock()
}

func TestSteerQueuedTaskMutatesInPlaceZeroExtraTokens(t *testing.T) {
	p := newSteerTestPersona()
	gateA := make(chan struct{})
	p.gates["BLOCK_SLOT_A"] = gateA

	bot := &recordingSteerBot{}
	eng, st := newSteerTestEngine(t, 1, p, bot)
	defer close(gateA)
	ctx := context.Background()

	idA, err := eng.HandleMessage(ctx, InboundMessage{
		MessageID: "om_qa", ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "ou_owner",
		Text: "BLOCK_SLOT_A 占住唯一槽位",
	})
	if err != nil || idA == "" {
		t.Fatalf("task A failed: %v", err)
	}
	// "running" is persisted before StartConversation. Count A's initial
	// call in the baseline, even if Persona takes a while to start.
	waitUntil(t, 3*time.Second, func() bool {
		ra, _ := st.GetTask(idA)
		return ra.Status == "running" && ra.PersonaSessionID != "" && eng.slotPool.InUse() == 1
	}, "expected A to start its Persona session and hold the only slot")

	idC, err := eng.HandleMessage(ctx, InboundMessage{
		MessageID: "om_qc", ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "ou_owner",
		Text: "C 重构订单导出",
	})
	if err != nil || idC == "" {
		t.Fatalf("task C failed: %v", err)
	}
	if rc, _ := st.GetTask(idC); rc.Status != "queued" {
		t.Fatalf("expected C queued, got %s", rc.Status)
	}

	// Steer queued task C directly by ID -> mutates in-place, promotes to P0, ZERO extra Persona calls!
	p.mu.Lock()
	startsBefore := len(p.startedPrompts)
	p.mu.Unlock()

	retID, err := eng.HandleMessage(ctx, InboundMessage{
		MessageID: "om_steer_c", ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "ou_owner",
		Text: "/steer " + idC + " 顺便加上导出时间戳字段",
	})
	if err != nil || retID != idC {
		t.Fatalf("expected in-place steer returning %s, got %q err=%v", idC, retID, err)
	}
	rcAfter, _ := st.GetTask(idC)
	if rcAfter.Status != "queued" || rcAfter.Priority != "P0" || !strings.Contains(rcAfter.Prompt, "顺便加上导出时间戳字段") {
		t.Fatalf("expected queued task promoted to P0 with appended prompt, got %+v", rcAfter)
	}

	p.mu.Lock()
	startsAfter := len(p.startedPrompts)
	sent := len(p.sentMessages)
	p.mu.Unlock()
	if startsBefore != 1 || startsAfter != startsBefore || sent != 0 {
		t.Fatalf("expected only A's initial call (before=%d after=%d follow-up sessions=%d)", startsBefore, startsAfter, sent)
	}
}

func TestBuildInitialPromptInjectsConciseSteerPolicyOnlyForMainRole(t *testing.T) {
	p := newSteerTestPersona()
	eng, _ := newSteerTestEngine(t, 2, p, &recordingSteerBot{})

	mainPrompt := eng.buildInitialPromptForRole("", "并行推进 A B C D 四个活", "main")
	if !strings.Contains(mainPrompt, prompts.MidFlightSteerPolicy) {
		t.Fatalf("main role initial prompt must include built-in MidFlightSteerPolicy")
	}

	fastPrompt := eng.buildInitialPromptForRole("", "查一下状态", "fast")
	if strings.Contains(fastPrompt, "并行任务中途纠偏铁律") {
		t.Fatalf("@fast read-only prompt should not carry steering policy overhead")
	}

	steerRaw := prompts.MultiTaskSteerDirective + "\n<in_flight_tasks></in_flight_tasks>"
	if got := eng.buildInitialPromptForRole("", steerRaw, "steer"); got != steerRaw {
		t.Fatalf("steer coordinator role should pass clean directive verbatim without redundant wrapper")
	}
}

func TestCoalescerDispatchesExplicitSteerImmediatelyWithoutDebounce(t *testing.T) {
	p := newSteerTestPersona()
	bot := &recordingSteerBot{}
	eng, _ := newSteerTestEngine(t, 2, p, bot)
	coal := NewInboundCoalescer(eng, 5*time.Second, nil)
	defer coal.FlushAll(context.Background())

	_, buffered, err := coal.Submit(context.Background(), InboundMessage{
		MessageID: "om_fast_steer", ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "ou_owner",
		Text: "/steer B 改用方案 2",
	})
	if err != nil {
		t.Fatalf("submit failed: %v", err)
	}
	if buffered {
		t.Fatalf("explicit /steer command must bypass 5s debounce and dispatch immediately")
	}
}

func TestSteerAdversarialAmbiguousPrefixCompletedTaskAndStandaloneFallback(t *testing.T) {
	p := newSteerTestPersona()
	bot := &recordingSteerBot{}
	eng, st := newSteerTestEngine(t, 2, p, bot)
	ctx := context.Background()

	// Seed two active tasks sharing prefix "tsk_same" and one completed task.
	_ = st.UpsertTask(store.TaskRecord{
		TaskID: "tsk_same01", RootMessageID: "om_s1", ChatID: "oc_1", Title: "任务1",
		Status: "running", PersonaMachineID: "m1", PersonaSessionID: "sess_s1", CreatedAt: time.Now(),
	})
	_ = st.UpsertTask(store.TaskRecord{
		TaskID: "tsk_same02", RootMessageID: "om_s2", ChatID: "oc_1", Title: "任务2",
		Status: "running", PersonaMachineID: "m1", PersonaSessionID: "sess_s2", CreatedAt: time.Now(),
	})
	_ = st.UpsertTask(store.TaskRecord{
		TaskID: "tsk_done99", RootMessageID: "om_d1", ChatID: "oc_1", Title: "已完成任务",
		Status: "done", PersonaMachineID: "m1", PersonaSessionID: "sess_done99", CreatedAt: time.Now(),
	})

	// 1. Ambiguous prefix must refuse to guess and list candidates.
	tid, err := eng.HandleMessage(ctx, InboundMessage{
		MessageID: "om_amb", ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "ou_owner",
		Text: "/steer tsk_same 改用方案 2",
	})
	if err != nil || tid != "" {
		t.Fatalf("expected ambiguous prefix to return empty taskID without error, got tid=%q err=%v", tid, err)
	}
	bot.mu.Lock()
	ambText := strings.Join(bot.texts, "\n")
	bot.mu.Unlock()
	if !strings.Contains(ambText, "命中多个任务") || !strings.Contains(ambText, "tsk_same01") || !strings.Contains(ambText, "tsk_same02") {
		t.Fatalf("expected disambiguation prompt listing both tasks, got: %s", ambText)
	}

	// 2. Steering an already-done task smoothly continues on the original Persona session.
	followID, err := eng.HandleMessage(ctx, InboundMessage{
		MessageID: "om_done_steer", ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "ou_owner",
		Text: "/steer tsk_done99 补充边界校验",
	})
	if err != nil || followID == "" {
		t.Fatalf("steering completed task failed: tid=%q err=%v", followID, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if rf, _ := st.GetTask(followID); rf.Status == "done" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	p.mu.Lock()
	sentDone := append([]string(nil), p.sentMessages["sess_done99"]...)
	p.mu.Unlock()
	if len(sentDone) == 0 || !strings.Contains(sentDone[0], "补充边界校验") {
		t.Fatalf("expected follow-up SendMessage on sess_done99, got %v", sentDone)
	}
	_ = eng.Drain(3 * time.Second)

	// 3. Standalone mode with multiple active tasks and no explicit task_id must guide targeted /steer <id>.
	botSA := &recordingSteerBot{}
	engSA, stSA := newSteerTestEngine(t, 2, nil, botSA)
	engSA.cfg.Execution = &config.ExecutionConfig{Mode: "standalone"}
	_ = stSA.UpsertTask(store.TaskRecord{TaskID: "tsk_sa01", Title: "SA1", Status: "running", CreatedAt: time.Now()})
	_ = stSA.UpsertTask(store.TaskRecord{TaskID: "tsk_sa02", Title: "SA2", Status: "running", CreatedAt: time.Now()})
	saTID, err := engSA.HandleMessage(ctx, InboundMessage{
		MessageID: "om_sa_steer", ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "ou_owner",
		Text: "/steer 把 SA2 改成方案 2",
	})
	if err != nil || saTID != "" {
		t.Fatalf("expected standalone multi-task steer guidance, got tid=%q err=%v", saTID, err)
	}
	botSA.mu.Lock()
	saMsg := strings.Join(botSA.texts, "\n")
	botSA.mu.Unlock()
	if !strings.Contains(saMsg, "tsk_sa01") || !strings.Contains(saMsg, "tsk_sa02") {
		t.Fatalf("expected standalone guidance listing active task IDs, got: %s", saMsg)
	}
}

func submitTestSteer(t *testing.T, eng *Engine, messageID, instruction string) string {
	t.Helper()
	id, err := eng.HandleMessage(context.Background(), InboundMessage{
		MessageID: messageID, ChatID: "oc_1", ChatType: "p2p", SenderOpenID: "ou_owner",
		Text: "/steer " + instruction,
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestSteerCoordinatorLimitAndRelease(t *testing.T) {
	p := newSteerTestPersona()
	p.extraSessions = []persona.SessionSummary{{SessionID: "sess_app", Status: "working"}}
	p.coordinatorGate = make(chan struct{})
	release := sync.OnceFunc(func() { close(p.coordinatorGate) })
	defer release()
	eng, st := newSteerTestEngine(t, 1, p, &recordingSteerBot{})

	first := submitTestSteer(t, eng, "om_a", "A 改用方案 2")
	second := submitTestSteer(t, eng, "om_b", "B 只做分析")
	if first == "" || second == "" || first == second || eng.activeSteerCoordinators.Load() != 2 {
		t.Fatal("expected two distinct coordinator reservations")
	}
	if id := submitTestSteer(t, eng, "om_c", "C 先暂停"); id != "" || len(st.ListTasks(0)) != 2 || eng.activeSteerCoordinators.Load() != 2 {
		t.Fatal("excess request should neither create a task nor change the reservation count")
	}
	release()
	waitUntil(t, 3*time.Second, func() bool {
		a, _ := st.GetTask(first)
		b, _ := st.GetTask(second)
		return a.Status == "done" && b.Status == "done" && eng.activeSteerCoordinators.Load() == 0
	}, "expected both coordinators to finish and release their reservations")
	next := submitTestSteer(t, eng, "om_d", "D 先做测试")
	if err := eng.Drain(3 * time.Second); err != nil {
		t.Fatal(err)
	}
	if rec, _ := st.GetTask(next); rec.Status != "done" || eng.activeSteerCoordinators.Load() != 0 {
		t.Fatal("expected a new coordinator to be admitted and finish after release")
	}
}

// A queue retry and a targeted follow-up inherit the coordinator's role, but
// neither invocation reserved a coordinator slot.
func TestSteerCoordinatorRetryAccounting(t *testing.T) {
	p := newSteerTestPersona()
	p.extraSessions = []persona.SessionSummary{{SessionID: "sess_app", Status: "working"}}
	eng, st := newSteerTestEngine(t, 1, p, &recordingSteerBot{})
	id := submitTestSteer(t, eng, "om_steer", "B 改用方案 2，A 继续")
	// Wait past the worker's dispatch pass so it cannot pick up the retry.
	eng.wg.Wait()
	if rec, _ := st.GetTask(id); rec.Status != "done" || eng.activeSteerCoordinators.Load() != 0 {
		t.Fatal("expected completed coordinator before retry")
	}
	if _, err := st.MutateQueueTask(id, "retry", store.TaskMutation{}); err != nil {
		t.Fatal(err)
	}
	if got := eng.RunDispatchPass(); got != 1 {
		t.Fatalf("expected one queued retry, got %d", got)
	}
	eng.wg.Wait()
	if rec, _ := st.GetTask(id); rec.Status != "done" || eng.slotPool.InUse() != 0 {
		t.Fatalf("retry did not finish cleanly: status=%q slots=%d", rec.Status, eng.slotPool.InUse())
	}
	if got := eng.activeSteerCoordinators.Load(); got != 0 {
		t.Errorf("retry left coordinator count at %d", got)
	}

	follow := submitTestSteer(t, eng, "om_follow", id+" 仅补充验证结果")
	if err := eng.Drain(3 * time.Second); err != nil {
		t.Fatal(err)
	}
	if rec, _ := st.GetTask(follow); follow == id || rec.Status != "done" || rec.Role != "steer" {
		t.Fatalf("expected a completed targeted follow-up, got id=%q status=%q", follow, rec.Status)
	}
	if got := eng.activeSteerCoordinators.Load(); got != 0 {
		t.Fatalf("targeted follow-up left coordinator count at %d", got)
	}
}

type drainingSteerBot struct {
	recordingSteerBot
	drain func()
}

func (b *drainingSteerBot) ReplyCard(ctx context.Context, id string, card map[string]any, thread bool) (string, error) {
	b.drain()
	return b.recordingSteerBot.ReplyCard(ctx, id, card, thread)
}

func TestSteerCoordinatorDrainBeforeLaunch(t *testing.T) {
	p := newSteerTestPersona()
	p.extraSessions = []persona.SessionSummary{{SessionID: "sess_app", Status: "working"}}
	bot := &drainingSteerBot{}
	eng, st := newSteerTestEngine(t, 1, p, bot)
	// Drain while delivering the progress card, after reservation but before launch.
	bot.drain = func() {
		if err := eng.Drain(time.Second); err != nil {
			t.Fatal(err)
		}
	}
	id := submitTestSteer(t, eng, "om_drain", "B 改用方案 2，A 继续")
	if !eng.draining.Load() {
		t.Fatal("expected drain before launch")
	}
	if rec, ok := st.GetTask(id); !ok || rec.Status != "queued" || eng.isTaskInFlight(id) {
		t.Fatalf("expected a queued task for restart, got status=%q", rec.Status)
	}
	if got := eng.activeSteerCoordinators.Load(); got != 0 {
		t.Fatalf("drain left coordinator count at %d", got)
	}
}
