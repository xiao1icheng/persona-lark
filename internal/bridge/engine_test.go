package bridge

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/persona"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

type fakeMessenger struct {
	mu      sync.Mutex
	sent    int
	replied int
	patched int
	texts   []string
}

func (f *fakeMessenger) SendCard(_ context.Context, _ string, _ map[string]any) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent++
	return "om_card_sent", nil
}
func (f *fakeMessenger) ReplyCard(_ context.Context, _ string, _ map[string]any, _ bool) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replied++
	return "om_card_reply", nil
}
func (f *fakeMessenger) SendText(_ context.Context, _, text string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.texts = append(f.texts, text)
	return "om_text", nil
}
func (f *fakeMessenger) PatchCard(_ context.Context, _ string, _ map[string]any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.patched++
	return nil
}

type fakePersona struct {
	mu            sync.Mutex
	starts        atomic.Int32
	concurrent    atomic.Int32
	maxConcurrent atomic.Int32
	workDelay     time.Duration
	lastMsgID     string
	finalText     string
	compacted     bool
	status        string
}

func (p *fakePersona) StartConversation(_ context.Context, _, clientMsgID string) (string, string, error) {
	cur := p.concurrent.Add(1)
	for {
		old := p.maxConcurrent.Load()
		if cur <= old || p.maxConcurrent.CompareAndSwap(old, cur) {
			break
		}
	}
	p.starts.Add(1)
	p.mu.Lock()
	p.lastMsgID = clientMsgID
	p.status = "working"
	delay := p.workDelay
	p.mu.Unlock()

	go func() {
		time.Sleep(delay)
		p.mu.Lock()
		p.status = "done"
		p.mu.Unlock()
		p.concurrent.Add(-1)
	}()
	return "mac-1", "sess-1", nil
}

func (p *fakePersona) SendMessage(_ context.Context, _, _, _, clientMsgID string) error {
	cur := p.concurrent.Add(1)
	for {
		old := p.maxConcurrent.Load()
		if cur <= old || p.maxConcurrent.CompareAndSwap(old, cur) {
			break
		}
	}
	p.starts.Add(1)
	p.mu.Lock()
	p.lastMsgID = clientMsgID
	p.status = "working"
	delay := p.workDelay
	p.mu.Unlock()

	go func() {
		time.Sleep(delay)
		p.mu.Lock()
		p.status = "done"
		p.mu.Unlock()
		p.concurrent.Add(-1)
	}()
	return nil
}

func (p *fakePersona) GetItems(_ context.Context, _, _ string, _ int) (*persona.ItemsResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.compacted || p.status != "done" {
		return &persona.ItemsResponse{ToSeq: 1}, nil
	}
	return &persona.ItemsResponse{
		ToSeq: 2,
		Items: []persona.Item{{ID: "i2", Seq: 2, Role: "assistant", Kind: "text", Text: p.finalText}},
	}, nil
}

func (p *fakePersona) GetLatestTurnItems(_ context.Context, _, _ string) (*persona.ItemsResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return &persona.ItemsResponse{
		ToSeq: 2,
		Items: []persona.Item{
			{ID: "i1", Seq: 1, Role: "user", Kind: "text", ClientMsgID: p.lastMsgID, Text: "prompt"},
			{ID: "i2", Seq: 2, Role: "assistant", Kind: "text", Text: p.finalText},
		},
	}, nil
}

func (p *fakePersona) ListSessions(_ context.Context, _ int) ([]persona.SessionSummary, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return []persona.SessionSummary{{SessionID: "sess-1", MachineID: "mac-1", Status: p.status}}, nil
}
func (p *fakePersona) ListInteractions(_ context.Context) ([]persona.Interaction, error) { return nil, nil }
func (p *fakePersona) ResolveInteraction(_ context.Context, _ string, _ map[string]any) error {
	return nil
}
func (p *fakePersona) ListTaskPlans(_ context.Context, _ string) ([]persona.TaskPlan, error) {
	return nil, nil
}
func (p *fakePersona) StartTaskPlan(_ context.Context, _ string) error   { return nil }
func (p *fakePersona) DismissTaskPlan(_ context.Context, _ string) error { return nil }

func newTestEngine(t *testing.T, fp *fakePersona, withDigest bool) (*Engine, *store.Store, *fakeMessenger, *fakeMessenger) {
	t.Helper()
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.OwnerOpenID = "owner_001"
	cfg.PollIntervalS = 0.05
	cfg.DrainTimeoutS = 10
	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cmdBot := &fakeMessenger{}
	var digBot *fakeMessenger
	var digIface Messenger
	if withDigest {
		digBot = &fakeMessenger{}
		digIface = digBot
	}
	return NewEngine(cfg, st, fp, cmdBot, digIface), st, cmdBot, digBot
}

func TestBridgeEndToEndAndCompactedRecovery(t *testing.T) {
	fp := &fakePersona{workDelay: 80 * time.Millisecond, finalText: "已完成全部核验", compacted: true}
	eng, st, cmdBot, _ := newTestEngine(t, fp, true)

	tid, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID: "ev1", MessageID: "m1", RootMessageID: "m1", ChatID: "c1", ChatType: "p2p",
		SenderOpenID: "owner_001", Text: "检查状态",
	})
	if err != nil || tid == "" {
		t.Fatalf("handle message failed: tid=%s err=%v", tid, err)
	}
	if err := eng.Drain(3 * time.Second); err != nil {
		t.Fatalf("drain failed: %v", err)
	}
	rec, ok := st.GetTask(tid)
	if !ok || rec.Status != "done" || rec.LastSummary != "已完成全部核验" {
		t.Fatalf("unexpected final task record: %+v", rec)
	}
	if cmdBot.replied == 0 || cmdBot.patched == 0 {
		t.Fatalf("expected progress card reply and patch, got replied=%d patched=%d", cmdBot.replied, cmdBot.patched)
	}
}

func TestAdversarialUnauthorizedAndDuplicateEvents(t *testing.T) {
	fp := &fakePersona{workDelay: 60 * time.Millisecond, finalText: "ok"}
	eng, _, _, _ := newTestEngine(t, fp, true)

	// Adversarial: unauthorized sender must be blocked (fail closed)
	if _, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID: "ev-bad", MessageID: "m-bad", ChatID: "c1", ChatType: "p2p",
		SenderOpenID: "stranger_999", Text: "执行高危操作",
	}); err == nil {
		t.Fatal("expected unauthorized sender to be rejected")
	}
	if fp.starts.Load() != 0 {
		t.Fatal("unauthorized sender should never invoke Persona")
	}

	// Adversarial: duplicate event ID must execute only once
	msg := InboundMessage{
		EventID: "ev-dup", MessageID: "m2", RootMessageID: "m2", ChatID: "c1", ChatType: "p2p",
		SenderOpenID: "owner_001", Text: "幂等测试",
	}
	tid1, err1 := eng.HandleMessage(context.Background(), msg)
	tid2, err2 := eng.HandleMessage(context.Background(), msg)
	if err1 != nil || tid1 == "" || err2 != nil || tid2 != "" {
		t.Fatalf("dedup invariant violated: (%q,%v) (%q,%v)", tid1, err1, tid2, err2)
	}
	_ = eng.Drain(3 * time.Second)
	if fp.starts.Load() != 1 {
		t.Fatalf("expected exactly 1 persona call, got %d", fp.starts.Load())
	}
}

func TestAdversarialGracefulDrainRejectsNewAndFinishesInFlight(t *testing.T) {
	fp := &fakePersona{workDelay: 250 * time.Millisecond, finalText: "长任务完整收尾"}
	eng, st, _, _ := newTestEngine(t, fp, true)

	tid, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID: "ev-slow", MessageID: "m-slow", RootMessageID: "m-slow", ChatID: "c1", ChatType: "p2p",
		SenderOpenID: "owner_001", Text: "慢任务",
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)

	drainDone := make(chan error, 1)
	go func() { drainDone <- eng.Drain(3 * time.Second) }()
	time.Sleep(30 * time.Millisecond)

	// New work during drain must be rejected without interrupting in-flight work
	if _, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID: "ev-during-drain", MessageID: "m-new", ChatID: "c1", ChatType: "p2p",
		SenderOpenID: "owner_001", Text: "排空期间的新任务",
	}); err == nil {
		t.Fatal("expected new message during drain to be rejected")
	}
	if err := <-drainDone; err != nil {
		t.Fatalf("drain failed: %v", err)
	}
	rec, _ := st.GetTask(tid)
	if rec.Status != "done" || rec.LastSummary != "长任务完整收尾" {
		t.Fatalf("in-flight task was not gracefully completed: %+v", rec)
	}
}

func TestAdversarialSameThreadSerialLock(t *testing.T) {
	fp := &fakePersona{workDelay: 120 * time.Millisecond, finalText: "serial ok"}
	eng, _, _, _ := newTestEngine(t, fp, true)

	_, _ = eng.HandleMessage(context.Background(), InboundMessage{
		EventID: "s1", MessageID: "m10", RootMessageID: "root_shared", ChatID: "c1", ChatType: "p2p",
		SenderOpenID: "owner_001", Text: "第一条",
	})
	_, _ = eng.HandleMessage(context.Background(), InboundMessage{
		EventID: "s2", MessageID: "m11", RootMessageID: "root_shared", ChatID: "c1", ChatType: "p2p",
		SenderOpenID: "owner_001", Text: "紧跟着追问",
	})
	if err := eng.Drain(4 * time.Second); err != nil {
		t.Fatal(err)
	}
	if fp.maxConcurrent.Load() != 1 {
		t.Fatalf("same-thread serial lock violated: maxConcurrent=%d", fp.maxConcurrent.Load())
	}
}

func TestAdversarialDualBotIsolationBlocksFallbackToCommandBot(t *testing.T) {
	fp := &fakePersona{workDelay: 10 * time.Millisecond, finalText: "ok"}
	eng, _, cmdBot, _ := newTestEngine(t, fp, false)
	if _, err := eng.SendDigest(context.Background(), "chat1", map[string]any{"schema": "2.0"}); err == nil {
		t.Fatal("expected SendDigest to refuse mixing with CommandBot when DigestBot is disabled")
	}
	if cmdBot.sent != 0 {
		t.Fatal("CommandBot must never send digests")
	}
}

func TestAdversarialStopCardPreservesStoppedStatus(t *testing.T) {
	fp := &fakePersona{workDelay: 800 * time.Millisecond, finalText: "should not finish"}
	eng, st, _, _ := newTestEngine(t, fp, true)

	tid, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID: "ev-stop", MessageID: "m-stop", RootMessageID: "m-stop", ChatID: "c1", ChatType: "p2p",
		SenderOpenID: "owner_001", Text: "可停止的长任务",
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	if err := eng.HandleCardAction(context.Background(), CardAction{
		EventID: "ca-stop", SenderOpenID: "owner_001", Kind: "stop", TaskID: tid,
	}); err != nil {
		t.Fatal(err)
	}
	if err := eng.Drain(2 * time.Second); err != nil {
		t.Fatal(err)
	}
	rec, _ := st.GetTask(tid)
	if rec.Status != "stopped" {
		t.Fatalf("expected stopped status to be preserved after stop card, got %q", rec.Status)
	}
}

func TestKBInjectionRespectsRoleIsolation(t *testing.T) {
	fp := &fakePersona{workDelay: 10 * time.Millisecond, finalText: "ok"}
	eng, _, _, _ := newTestEngine(t, fp, true)
	eng.cfg.Knowledge = []config.KnowledgeSource{
		{ID: "k1", Title: "研发规范库", Type: "wiki_space", Token: "sp_dev", Roles: []string{"main", "worker"}, Enabled: true},
		{ID: "k2", Title: "仅日报摘要文档", Type: "docx", Token: "doc_digest", Roles: []string{"digest"}, Enabled: true},
	}
	prompt := eng.buildInitialPrompt("/tmp/ws", "帮我查规范")
	if !strings.Contains(prompt, "研发规范库") {
		t.Fatalf("expected authorized main KB in prompt, got: %s", prompt)
	}
	if strings.Contains(prompt, "仅日报摘要文档") {
		t.Fatalf("unauthorized digest-only KB leaked into main prompt: %s", prompt)
	}
}
