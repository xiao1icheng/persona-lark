// Package bridge tests for receipts, periodic multi-task progress cards, anomaly alerts,
// same-CWD write serialization, and startup zombie reconciliation.
// Author: xiaolicheng
package bridge

import (
	"context"
	"encoding/json"
	"errors"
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

type fakeCardEvent struct {
	targetID string
	msgID    string
	card     map[string]any
}

type monitorFakeBot struct {
	mu            sync.Mutex
	sentCards     []map[string]any
	sentChatIDs   []string
	sentMsgIDs    []string
	repliedCards  []map[string]any
	repliedMsgIDs []string
	patchedCards  []map[string]any
	patchedMsgIDs []string
	reactions     []string
	failReply     bool
	failSendErr   error
	failPatchErr  error
	sendHook      func(chatID string, card map[string]any) error
	sentCh        chan fakeCardEvent
	repliedCh     chan fakeCardEvent
	patchedCh     chan fakeCardEvent
	reactionErr   error
}

func (b *monitorFakeBot) SendCard(_ context.Context, chatID string, card map[string]any) (string, error) {
	b.mu.Lock()
	hook := b.sendHook
	failErr := b.failSendErr
	b.mu.Unlock()
	if hook != nil {
		if err := hook(chatID, card); err != nil {
			return "", err
		}
	}
	if failErr != nil {
		return "", failErr
	}
	b.mu.Lock()
	msgID := "om_sent_" + shortHex(4)
	b.sentCards = append(b.sentCards, card)
	b.sentChatIDs = append(b.sentChatIDs, chatID)
	b.sentMsgIDs = append(b.sentMsgIDs, msgID)
	ch := b.sentCh
	b.mu.Unlock()
	if ch != nil {
		select {
		case ch <- fakeCardEvent{targetID: chatID, msgID: msgID, card: card}:
		default:
		}
	}
	return msgID, nil
}

func (b *monitorFakeBot) ReplyCard(_ context.Context, messageID string, card map[string]any, _ bool) (string, error) {
	b.mu.Lock()
	if b.failReply {
		b.mu.Unlock()
		return "", errors.New("transient network failure")
	}
	msgID := "om_reply_" + shortHex(4)
	b.repliedCards = append(b.repliedCards, card)
	b.repliedMsgIDs = append(b.repliedMsgIDs, msgID)
	ch := b.repliedCh
	b.mu.Unlock()
	if ch != nil {
		select {
		case ch <- fakeCardEvent{targetID: messageID, msgID: msgID, card: card}:
		default:
		}
	}
	return msgID, nil
}

func (b *monitorFakeBot) SendText(_ context.Context, _, _ string) (string, error) {
	return "om_txt_" + shortHex(4), nil
}

func (b *monitorFakeBot) PatchCard(_ context.Context, messageID string, card map[string]any) error {
	b.mu.Lock()
	if b.failPatchErr != nil {
		err := b.failPatchErr
		b.mu.Unlock()
		return err
	}
	b.patchedCards = append(b.patchedCards, card)
	b.patchedMsgIDs = append(b.patchedMsgIDs, messageID)
	ch := b.patchedCh
	b.mu.Unlock()
	if ch != nil {
		select {
		case ch <- fakeCardEvent{targetID: messageID, msgID: messageID, card: card}:
		default:
		}
	}
	return nil
}

func (b *monitorFakeBot) AddReaction(_ context.Context, messageID, emojiType string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reactions = append(b.reactions, messageID+":"+emojiType)
	return b.reactionErr
}

type blockingPersona struct {
	mu             sync.Mutex
	gates          map[string]chan struct{} // substring -> release channel
	startedPrompts []string
	activeInSame   atomic.Int32
	maxInSame      atomic.Int32
	trackSubstr    string
	sessionStatus  map[string]string
}

func newBlockingPersona(trackSubstr string) *blockingPersona {
	return &blockingPersona{
		gates:         map[string]chan struct{}{},
		trackSubstr:   trackSubstr,
		sessionStatus: map[string]string{},
	}
}

func (p *blockingPersona) StartConversation(_ context.Context, prompt, _ string) (string, string, error) {
	return p.StartConversationWithOptions(context.Background(), prompt, "", persona.ConversationOptions{})
}

func (p *blockingPersona) StartConversationWithOptions(_ context.Context, prompt, _ string, _ persona.ConversationOptions) (string, string, error) {
	p.mu.Lock()
	p.startedPrompts = append(p.startedPrompts, prompt)
	sid := "ses_" + shortHex(4)
	p.sessionStatus[sid] = "working"
	var gate chan struct{}
	for k, ch := range p.gates {
		if strings.Contains(prompt, k) {
			gate = ch
			break
		}
	}
	p.mu.Unlock()

	tracked := p.trackSubstr != "" && strings.Contains(prompt, p.trackSubstr) && !strings.Contains(prompt, "@fast")
	if tracked {
		cur := p.activeInSame.Add(1)
		for {
			old := p.maxInSame.Load()
			if cur <= old || p.maxInSame.CompareAndSwap(old, cur) {
				break
			}
		}
	}

	go func() {
		if gate != nil {
			<-gate
		}
		if tracked {
			p.activeInSame.Add(-1)
		}
		p.mu.Lock()
		p.sessionStatus[sid] = "done"
		p.mu.Unlock()
	}()
	return "mac_1", sid, nil
}

func (p *blockingPersona) ResolveRoleExecution(_ context.Context, _ string) (string, string, string, bool) {
	return "", "", "", false
}
func (p *blockingPersona) SendMessage(_ context.Context, _, _, _, _ string) error { return nil }
func (p *blockingPersona) GetItems(_ context.Context, _, sid string, _ int) (*persona.ItemsResponse, error) {
	p.mu.Lock()
	st := p.sessionStatus[sid]
	p.mu.Unlock()
	if st == "done" {
		return &persona.ItemsResponse{
			ToSeq: 1,
			Items: []persona.Item{{ID: "i1", Seq: 1, Role: "assistant", Kind: "text", Text: "执行完成"}},
		}, nil
	}
	return &persona.ItemsResponse{ToSeq: 0}, nil
}
func (p *blockingPersona) GetLatestTurnItems(ctx context.Context, mid, sid string) (*persona.ItemsResponse, error) {
	return p.GetItems(ctx, mid, sid, 0)
}
func (p *blockingPersona) ListSessions(_ context.Context, _ int) ([]persona.SessionSummary, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]persona.SessionSummary, 0, len(p.sessionStatus))
	for sid, st := range p.sessionStatus {
		out = append(out, persona.SessionSummary{SessionID: sid, MachineID: "mac_1", Status: st})
	}
	return out, nil
}
func (p *blockingPersona) ListInteractions(_ context.Context) ([]persona.Interaction, error) {
	return nil, nil
}
func (p *blockingPersona) ResolveInteraction(_ context.Context, _ string, _ map[string]any) error {
	return nil
}
func (p *blockingPersona) ListTaskPlans(_ context.Context, _ string) ([]persona.TaskPlan, error) {
	return nil, nil
}
func (p *blockingPersona) StartTaskPlan(_ context.Context, _ string) error   { return nil }
func (p *blockingPersona) DismissTaskPlan(_ context.Context, _ string) error { return nil }

func newMonitorTestEngine(t *testing.T, bot *monitorFakeBot, p PersonaAPI) (*Engine, *store.Store, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(dir)
	cfg.OwnerOpenID = "ou_owner"
	cfg.OwnerChatID = "oc_owner"
	cfg.PollIntervalS = 0.05
	cfg.MaxConcurrent = 3
	cfg.TurnTimeoutS = 1800
	cfg.Workspaces = map[string]string{
		"op":     filepath.Join(dir, "op"),
		"ticket": filepath.Join(dir, "ticket"),
	}
	eng := NewEngine(cfg, st, p, bot, bot)
	return eng, st, cfg
}

func TestReactionReceiptBackoffAndInitialOutboxFallback(t *testing.T) {
	bot := &monitorFakeBot{
		failReply:   true,
		reactionErr: errors.New("99991672 missing_scope im:message.reactions:write_only"),
	}
	bp := newBlockingPersona("")
	eng, st, _ := newMonitorTestEngine(t, bot, bp)

	// Message 1: initial ReplyCard fails -> persisted to outbox; reaction returns 99991672 -> enters 30m backoff.
	tid, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID: "ev1", MessageID: "om_m1", ChatID: "oc_owner", ChatType: "p2p",
		SenderOpenID: "ou_owner", Text: "帮我查一下日志",
	})
	if err != nil || tid == "" {
		t.Fatalf("HandleMessage failed: tid=%q err=%v", tid, err)
	}
	_ = eng.Drain(3 * time.Second)

	// Wait briefly for async reaction goroutine to record backoff.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		bot.mu.Lock()
		rc := len(bot.reactions)
		bot.mu.Unlock()
		if rc > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st.PendingOutboxCount() == 0 {
		t.Fatalf("expected failed initial receipt card to be persisted into outbox")
	}

	// Second message within 30m backoff must NOT call AddReaction again.
	eng.draining.Store(false)
	_, err = eng.HandleMessage(t.Context(), InboundMessage{
		EventID: "ev2", MessageID: "om_m2", ChatID: "oc_owner", ChatType: "p2p",
		SenderOpenID: "ou_owner", Text: "/progress",
	})
	if err != nil {
		t.Fatalf("/progress failed: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	bot.mu.Lock()
	rxCount := len(bot.reactions)
	sentCount := len(bot.sentCards)
	bot.mu.Unlock()
	if rxCount != 1 {
		t.Fatalf("expected reaction backoff to suppress 2nd call, got %d reactions", rxCount)
	}
	if sentCount == 0 {
		t.Fatalf("expected /progress to send MultiTaskProgressCard")
	}
	raw, _ := json.Marshal(bot.sentCards[sentCount-1])
	if !strings.Contains(string(raw), "任务进度") {
		t.Fatalf("expected /progress card title '任务进度', got %s", string(raw))
	}
}

func TestPeriodicProgressStallTimeoutAndApprovalReminders(t *testing.T) {
	bot := &monitorFakeBot{}
	bp := newBlockingPersona("")
	eng, st, _ := newMonitorTestEngine(t, bot, bp)

	base := time.Date(2026, 12, 21, 13, 0, 0, 0, time.Local)
	eng.nowFn = func() time.Time { return base }

	// Idle: 0 active tasks -> RunMonitorTick sends 0 cards.
	if n := eng.RunMonitorTick(t.Context(), base); n != 0 {
		t.Fatalf("expected 0 cards when idle, got %d", n)
	}

	// Seed 1 active running task + 1 waiting task with unanswered approval.
	rec1 := store.TaskRecord{
		TaskID: "tsk_long1", RootMessageID: "om_r1", ChatID: "oc_owner",
		Title: "账单导出优化", CWD: "/tmp/billing-svc", Role: "dev1",
		Status: "running", CurrentStep: "运行单元测试",
		PlanDone: 3, PlanTotal: 8,
		CreatedAt: base.Add(-26 * time.Minute), LastActivityAt: base.Add(-12 * time.Minute),
	}
	rec2 := store.TaskRecord{
		TaskID: "tsk_wait2", RootMessageID: "om_r2", ChatID: "oc_owner",
		Title: "发版审批", CWD: "/tmp/admin-api", Role: "main",
		Status: "waiting", CurrentStep: "等你拍板",
		CreatedAt: base.Add(-15 * time.Minute),
	}
	_ = st.UpsertTask(rec1)
	_ = st.UpsertTask(rec2)

	eng.mu.Lock()
	eng.taskMeta[rec1.TaskID] = &taskRuntimeMeta{
		taskID: rec1.TaskID, chatID: rec1.ChatID, title: rec1.Title,
		role: rec1.Role, cwd: rec1.CWD,
		startedAt: base.Add(-26 * time.Minute), lastActivityAt: base.Add(-12 * time.Minute),
		currentStep: "运行单元测试", planDone: 3, planTotal: 8,
	}
	eng.pendingQ["q_1"] = &pendingQuestion{
		taskID: rec2.TaskID, taskTitle: rec2.Title, chatID: rec2.ChatID,
		cardTitle: "Persona 需要你拍板", options: []string{"确认发布", "暂缓"},
		askedAt: base.Add(-11 * time.Minute), answerCh: make(chan string, 1),
	}
	eng.mu.Unlock()

	// Even if a legacy config still carries progress_interval_min=10, periodic "任务进度" cards must never be pushed.
	eng.cfg.Notifications.ProgressIntervalMin = 10

	// Tick 1: should emit 3 alert cards only (stall warning + timeout warning + approval reminder), 0 periodic progress cards.
	n1 := eng.RunMonitorTick(t.Context(), base)
	if n1 != 3 {
		t.Fatalf("expected 3 alert cards (stall + timeout + approval reminder, no periodic progress), got %d", n1)
	}

	// Adversarial: Tick 2 30s later (inside 30m cooldown) must emit 0 duplicates!
	n2 := eng.RunMonitorTick(t.Context(), base.Add(30*time.Second))
	if n2 != 0 {
		t.Fatalf("expected 0 duplicate cards inside cooldown, got %d", n2)
	}

	// Next 10-min bucket: periodic progress card is disabled (0 cards), anomaly alerts remain in 30m cooldown!
	n3 := eng.RunMonitorTick(t.Context(), base.Add(10*time.Minute))
	if n3 != 0 {
		t.Fatalf("expected 0 cards in next 10m bucket (periodic progress disabled), got %d", n3)
	}

	bot.mu.Lock()
	allJSON, _ := json.Marshal(bot.sentCards)
	bot.mu.Unlock()
	s := string(allJSON)
	if strings.Contains(s, "任务进度") || strings.Contains(s, "自动进度汇报") {
		t.Fatalf("periodic progress card must not be pushed, got %s", s)
	}
	for _, want := range []string{"任务长时间无进展提醒", "任务即将触及单轮超时上限", "待拍板催办"} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing expected alert card fragment %q in %s", want, s)
		}
	}
}

func TestSameCWDWriteSerializationAndReadOnlyBypass(t *testing.T) {
	bot := &monitorFakeBot{}
	bp := newBlockingPersona("WRITE_OP")
	gateA := make(chan struct{})
	bp.gates["TASK_A"] = gateA
	eng, _, _ := newMonitorTestEngine(t, bot, bp)

	// Dispatch Task A (write on @op, held open by gateA).
	_, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID: "eA", MessageID: "om_A", ChatID: "oc_owner", ChatType: "p2p",
		SenderOpenID: "ou_owner", Text: "@op WRITE_OP TASK_A",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Wait until Task A is actively running in Persona.
	deadline := time.Now().Add(2 * time.Second)
	for bp.activeInSame.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if bp.activeInSame.Load() != 1 {
		t.Fatalf("Task A did not start in time")
	}

	// Dispatch Task B (second write on SAME @op -> must wait on cwdLock, NOT overlap Task A!).
	_, err = eng.HandleMessage(t.Context(), InboundMessage{
		EventID: "eB", MessageID: "om_B", ChatID: "oc_owner", ChatType: "p2p",
		SenderOpenID: "ou_owner", Text: "@op WRITE_OP TASK_B",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Dispatch Task C (write on DIFFERENT @ticket) + Task D (read-only /fast on SAME @op):
	// BOTH must complete immediately while Task A is still blocked!
	tidC, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID: "eC", MessageID: "om_C", ChatID: "oc_owner", ChatType: "p2p",
		SenderOpenID: "ou_owner", Text: "@ticket TASK_C",
	})
	if err != nil {
		t.Fatal(err)
	}
	tidD, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID: "eD", MessageID: "om_D", ChatID: "oc_owner", ChatType: "p2p",
		SenderOpenID: "ou_owner", Text: "/fast @op READ_ONLY_D",
	})
	if err != nil {
		t.Fatal(err)
	}

	waitDone := func(tid string) {
		dl := time.Now().Add(3 * time.Second)
		for time.Now().Before(dl) {
			if r, ok := eng.store.GetTask(tid); ok && r.Status == "done" {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("task %s did not finish while Task A held @op lock", tid)
	}
	waitDone(tidC)
	waitDone(tidD)

	// Verify Task B never overlapped Task A on @op.
	if bp.maxInSame.Load() > 1 {
		t.Fatalf("same-CWD write tasks overlapped! max concurrent=%d", bp.maxInSame.Load())
	}

	// Release Task A -> Task B must now run and finish cleanly.
	close(gateA)
	if err := eng.Drain(4 * time.Second); err != nil {
		t.Fatalf("Drain failed: %v", err)
	}
	if bp.maxInSame.Load() != 1 {
		t.Fatalf("expected max same-CWD write concurrency == 1, got %d", bp.maxInSame.Load())
	}
}

func TestStartupZombieReconciliationAndStatusCard(t *testing.T) {
	bot := &monitorFakeBot{}
	bp := newBlockingPersona("")
	eng, st, _ := newMonitorTestEngine(t, bot, bp)

	_ = st.UpsertTask(store.TaskRecord{
		TaskID: "tsk_ghost1", RootMessageID: "om_g1", ChatID: "oc_owner",
		ProgressCardID: "om_card_g1", Title: "崩溃前遗留任务", CWD: "/tmp/op",
		Status: "running", CreatedAt: time.Now().Add(-20 * time.Minute),
	})

	if n := eng.ReconcileOnStartup(t.Context()); n != 1 {
		t.Fatalf("expected 1 reconciled ghost task, got %d", n)
	}
	rec, ok := st.GetTask("tsk_ghost1")
	if !ok || rec.Status != "interrupted" {
		t.Fatalf("expected ghost task status=interrupted, got %+v", rec)
	}
	// Second reconcile must be idempotent (0).
	if n := eng.ReconcileOnStartup(t.Context()); n != 0 {
		t.Fatalf("expected 0 on second reconcile, got %d", n)
	}

	// Verify /status now sends EngineStatusCard (Card 2.0), not plain text.
	bot.mu.Lock()
	beforeCards := len(bot.sentCards)
	bot.mu.Unlock()
	if _, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID: "ev_st", MessageID: "om_st", ChatID: "oc_owner", ChatType: "p2p",
		SenderOpenID: "ou_owner", Text: "/status",
	}); err != nil {
		t.Fatal(err)
	}
	bot.mu.Lock()
	afterCards := len(bot.sentCards)
	lastCard, _ := json.Marshal(bot.sentCards[afterCards-1])
	bot.mu.Unlock()
	if afterCards != beforeCards+1 || !strings.Contains(string(lastCard), "PersonaHubStudio 运行状态") {
		t.Fatalf("expected /status to send EngineStatusCard, got %s", string(lastCard))
	}

	// Adversarial: ignored group message (AllowGroupAt=false) MUST NOT trigger a reaction receipt!
	if _, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID: "ev_grp_ignored", MessageID: "om_grp_1", ChatID: "oc_grp", ChatType: "group",
		SenderOpenID: "ou_owner", Text: "普通群聊消息",
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	bot.mu.Lock()
	gotReactions := append([]string(nil), bot.reactions...)
	bot.mu.Unlock()
	for _, rx := range gotReactions {
		if strings.HasPrefix(rx, "om_grp_1:") {
			t.Fatalf("ignored group message must not send reaction receipt, got reactions=%v", gotReactions)
		}
	}
}

// P2-14: Plan progress counts must reset to 0 in both store and runtime view when the last plan is withdrawn,
// while preserving counts on network or unknown-schema errors.
func TestRecordTaskPlanCountsResetsToZeroWhenLastPlanWithdrawn(t *testing.T) {
	bot := &monitorFakeBot{}
	p := newGlobalApprovalPersona()
	eng, st, _ := newMonitorTestEngine(t, bot, p)

	now := time.Date(2026, 12, 24, 17, 0, 0, 0, time.Local)
	eng.nowFn = func() time.Time { return now }

	rec := store.TaskRecord{
		TaskID:           "tsk_plan_cnt",
		Title:            "计划计数归零验证",
		ChatID:           "oc_owner",
		PersonaSessionID: "ses_plan_cnt",
		Status:           "running",
		CreatedAt:        now.Add(-2 * time.Minute),
	}
	_ = st.UpsertTask(rec)
	eng.registerTaskMeta(rec)

	// 1. Active plan with 3 tasks (1 done) -> PlanTotal=3, PlanDone=1 in both store & buildMultiTaskView.
	p.plansByConv = map[string][]persona.TaskPlan{
		"ses_plan_cnt": {
			{
				ID:    "plan_cnt_1",
				State: "started",
				Tasks: []map[string]any{
					{"title": "步骤1", "status": "done"},
					{"title": "步骤2", "status": "running"},
					{"title": "步骤3", "status": "pending"},
				},
			},
		},
	}
	_ = eng.handlePendingPlans(t.Context(), &rec, map[string]bool{}, "")
	stored, _ := st.GetTask(rec.TaskID)
	_, viewItems := eng.buildMultiTaskView(now)
	if stored.PlanTotal != 3 || stored.PlanDone != 1 || len(viewItems) != 1 || viewItems[0].PlanTotal != 3 || viewItems[0].PlanDone != 1 {
		t.Fatalf("expected 1/3 plan counts, stored=%d/%d view=%+v", stored.PlanDone, stored.PlanTotal, viewItems)
	}

	// 2. Network / unknown schema error MUST preserve existing 1/3 counts!
	p.planErrByConv["ses_plan_cnt"] = &persona.APIError{Kind: persona.ErrKindDecodeSchema, StatusCode: 200}
	_ = eng.handlePendingPlans(t.Context(), &rec, map[string]bool{}, "")
	stored, _ = st.GetTask(rec.TaskID)
	_, viewItems = eng.buildMultiTaskView(now)
	if stored.PlanTotal != 3 || stored.PlanDone != 1 || viewItems[0].PlanTotal != 3 || viewItems[0].PlanDone != 1 {
		t.Fatalf("schema/network error must preserve 1/3 plan counts, stored=%d/%d view=%d/%d", stored.PlanDone, stored.PlanTotal, viewItems[0].PlanDone, viewItems[0].PlanTotal)
	}

	// 3. Last plan transitions from pending/started -> withdrawn -> BOTH store & runtime view reset to 0/0!
	delete(p.planErrByConv, "ses_plan_cnt")
	p.plansByConv["ses_plan_cnt"] = []persona.TaskPlan{
		{
			ID:    "plan_cnt_1",
			State: "withdrawn",
			Tasks: []map[string]any{
				{"title": "步骤1", "status": "done"},
				{"title": "步骤2", "status": "pending"},
				{"title": "步骤3", "status": "pending"},
			},
		},
	}
	_ = eng.handlePendingPlans(t.Context(), &rec, map[string]bool{}, "")
	stored, _ = st.GetTask(rec.TaskID)
	_, viewItems = eng.buildMultiTaskView(now)
	if stored.PlanTotal != 0 || stored.PlanDone != 0 || viewItems[0].PlanTotal != 0 || viewItems[0].PlanDone != 0 {
		t.Fatalf("expected counts reset to 0/0 after last plan withdrawn, stored=%d/%d view=%d/%d", stored.PlanDone, stored.PlanTotal, viewItems[0].PlanDone, viewItems[0].PlanTotal)
	}

	// 4. Re-populate then return credible empty list [] -> also resets to 0/0!
	eng.recordTaskPlanCounts(&rec, []persona.TaskPlan{{ID: "plan_cnt_2", State: "pending", Tasks: []map[string]any{{"title": "待启动"}}}})
	if rec.PlanTotal != 1 {
		t.Fatalf("expected PlanTotal=1 before empty reset, got %d", rec.PlanTotal)
	}
	eng.recordTaskPlanCounts(&rec, []persona.TaskPlan{})
	stored, _ = st.GetTask(rec.TaskID)
	_, viewItems = eng.buildMultiTaskView(now)
	if stored.PlanTotal != 0 || stored.PlanDone != 0 || viewItems[0].PlanTotal != 0 || viewItems[0].PlanDone != 0 {
		t.Fatalf("expected counts reset to 0/0 on credible empty plan list, stored=%d/%d view=%d/%d", stored.PlanDone, stored.PlanTotal, viewItems[0].PlanDone, viewItems[0].PlanTotal)
	}
}

// R3-13: Plan withdrawn DURING askOwner wait must immediately sync 0/0 to rec, store, and runtime view,
// staying 0/0 even if the very next poll hits a network error!
func TestWaitPeriodPlanWithdrawalSyncsCountsBeforeSubsequentNetworkError(t *testing.T) {
	bot := &monitorFakeBot{
		repliedCh: make(chan fakeCardEvent, 4),
		patchedCh: make(chan fakeCardEvent, 4),
	}
	p := newGlobalApprovalPersona()
	p.plansByConv = map[string][]persona.TaskPlan{
		"ses_wait_cnt": {
			{
				ID:    "plan_wait_zero",
				State: "pending",
				Tasks: []map[string]any{
					{"title": "子任务1"},
					{"title": "子任务2"},
					{"title": "子任务3"},
				},
			},
		},
	}

	eng, st, _ := newMonitorTestEngine(t, bot, p)
	now := time.Date(2026, 12, 24, 17, 30, 0, 0, time.Local)
	eng.nowFn = func() time.Time { return now }

	rec := store.TaskRecord{
		TaskID:           "tsk_wait_cnt",
		Title:            "等待期撤回清零",
		ChatID:           "oc_owner",
		RootMessageID:    "om_root_wc",
		PersonaSessionID: "ses_wait_cnt",
		Status:           "running",
		CreatedAt:        now.Add(-1 * time.Minute),
	}
	_ = st.UpsertTask(rec)
	eng.registerTaskMeta(rec)

	done := make(chan bool, 1)
	handled := map[string]bool{}
	go func() {
		done <- eng.handlePendingPlans(t.Context(), &rec, handled, "")
	}()

	_ = waitCardEvent(t, bot.repliedCh, 500*time.Millisecond, "wait plan card")
	storedMid, _ := st.GetTask(rec.TaskID)
	if storedMid.PlanTotal != 3 {
		t.Fatalf("expected PlanTotal=3 while waiting, got %d", storedMid.PlanTotal)
	}

	// Withdraw plan externally while askOwner is waiting -> counts must immediately sync to 0/0!
	p.mu.Lock()
	p.plansByConv["ses_wait_cnt"] = []persona.TaskPlan{
		{ID: "plan_wait_zero", State: "withdrawn", Tasks: []map[string]any{{"title": "子任务1"}, {"title": "子任务2"}, {"title": "子任务3"}}},
	}
	p.mu.Unlock()

	_ = waitCardEvent(t, bot.patchedCh, 1*time.Second, "external withdrawn patch")
	if ok := <-done; !ok {
		t.Fatalf("expected external withdrawal to resolve handlePendingPlans")
	}

	storedAfter, _ := st.GetTask(rec.TaskID)
	_, viewItems := eng.buildMultiTaskView(now)
	if rec.PlanTotal != 0 || rec.PlanDone != 0 || storedAfter.PlanTotal != 0 || storedAfter.PlanDone != 0 || len(viewItems) != 1 || viewItems[0].PlanTotal != 0 || viewItems[0].PlanDone != 0 {
		t.Fatalf("expected immediate 0/0 across rec/store/view after wait-time withdrawal: rec=%d/%d stored=%d/%d view=%+v",
			rec.PlanDone, rec.PlanTotal, storedAfter.PlanDone, storedAfter.PlanTotal, viewItems)
	}

	// Immediately follow with network failure -> counts MUST remain 0/0 (never reverted to stale 3)!
	p.mu.Lock()
	p.planErrByConv["ses_wait_cnt"] = &persona.APIError{Kind: persona.ErrKindNetwork}
	p.mu.Unlock()
	_ = eng.handlePendingPlans(t.Context(), &rec, handled, "")
	storedErr, _ := st.GetTask(rec.TaskID)
	_, viewErr := eng.buildMultiTaskView(now)
	if storedErr.PlanTotal != 0 || viewErr[0].PlanTotal != 0 {
		t.Fatalf("expected counts to stay 0/0 on subsequent network error, stored=%d view=%d", storedErr.PlanTotal, viewErr[0].PlanTotal)
	}
}

// Hardening 8 (progress-card-routing-change):
// Restart reconciliation & progress target routing prefers owner P2P chat first,
// falls back to the task's allowed group chat when no P2P chat is configured/learned,
// never leaks into read-only team feed chats, and keeps global background approvals strictly P2P-only.
func TestResolveProgressTargetChatPrivateFirstAndGroupAllowlistFallback(t *testing.T) {
	t.Run("prefers_owner_p2p_over_group_task_chat", func(t *testing.T) {
		bot := &monitorFakeBot{}
		eng, st, cfg := newMonitorTestEngine(t, bot, newBlockingPersona(""))
		cfg.OwnerChatID = "oc_owner_p2p"
		cfg.AllowedGroupIDs = []string{"oc_allowed_grp"}
		_ = st.SetKV(commandP2PChatIDKey, "oc_owner_p2p")

		items := []store.TaskRecord{{TaskID: "tsk_g1", ChatID: "oc_allowed_grp", Status: "running"}}
		if got := eng.resolveProgressTargetChat(items); got != "oc_owner_p2p" {
			t.Fatalf("expected owner P2P preferred, got %q", got)
		}
	})

	t.Run("group_allowlist_deployment_without_p2p_falls_back_to_task_chat_for_reconcile", func(t *testing.T) {
		bot := &monitorFakeBot{}
		eng, st, cfg := newMonitorTestEngine(t, bot, newBlockingPersona(""))
		cfg.OwnerChatID = ""
		cfg.AllowGroupAt = true
		cfg.AllowedGroupIDs = []string{"oc_allowed_grp"}
		cfg.TeamCollab = &config.TeamCollabConfig{FeedChatID: "oc_team_feed_ro"}
		_ = st.SetKV(commandP2PChatIDKey, "")

		// Global background approvals MUST remain strictly P2P-only (never leak to group chat).
		if got := eng.resolveGlobalApprovalTargetChat(); got != "" {
			t.Fatalf("global approvals must NOT fall back to group chat, got %q", got)
		}

		// Stale task in allowed group chat -> ReconcileOnStartup falls back cleanly to oc_allowed_grp.
		_ = st.UpsertTask(store.TaskRecord{
			TaskID: "tsk_grp_zombie", RootMessageID: "om_gz", ChatID: "oc_allowed_grp",
			Title: "群白名单遗留任务", CWD: "/tmp/op", Status: "running",
			CreatedAt: time.Now().Add(-15 * time.Minute),
		})
		if n := eng.ReconcileOnStartup(t.Context()); n != 1 {
			t.Fatalf("expected 1 reconciled task, got %d", n)
		}
		bot.mu.Lock()
		chats := append([]string(nil), bot.sentChatIDs...)
		bot.mu.Unlock()
		foundGroupReconcile := false
		for _, c := range chats {
			if c == "oc_allowed_grp" {
				foundGroupReconcile = true
			}
		}
		if !foundGroupReconcile {
			t.Fatalf("expected startup reconciliation card to fall back to oc_allowed_grp, got sentChatIDs=%v", chats)
		}

		// Read-only team feed chat MUST still be excluded from fallback!
		if got := eng.resolveProgressTargetChat([]store.TaskRecord{{TaskID: "tsk_tf", ChatID: "oc_team_feed_ro"}}); got != "" {
			t.Fatalf("read-only team feed chat must never be used as progress/reconcile target, got %q", got)
		}
	})
}
