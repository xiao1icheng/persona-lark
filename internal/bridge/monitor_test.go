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

type monitorFakeBot struct {
	mu           sync.Mutex
	sentCards    []map[string]any
	repliedCards []map[string]any
	patchedCards []map[string]any
	reactions    []string
	failReply    bool
	reactionErr  error
}

func (b *monitorFakeBot) SendCard(_ context.Context, _ string, card map[string]any) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sentCards = append(b.sentCards, card)
	return "om_sent_" + shortHex(4), nil
}

func (b *monitorFakeBot) ReplyCard(_ context.Context, _ string, card map[string]any, _ bool) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failReply {
		return "", errors.New("transient network failure")
	}
	b.repliedCards = append(b.repliedCards, card)
	return "om_reply_" + shortHex(4), nil
}

func (b *monitorFakeBot) SendText(_ context.Context, _, _ string) (string, error) {
	return "om_txt_" + shortHex(4), nil
}

func (b *monitorFakeBot) PatchCard(_ context.Context, _ string, card map[string]any) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.patchedCards = append(b.patchedCards, card)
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
