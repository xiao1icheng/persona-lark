// Author: xiaolicheng
package bridge

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

type auditBot struct {
	mu      sync.Mutex
	sent    int
	replied int
	patched int
	texts   int
}

func (b *auditBot) SendCard(_ context.Context, _ string, _ map[string]any) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sent++
	return "om_card_sent", nil
}
func (b *auditBot) ReplyCard(_ context.Context, _ string, _ map[string]any, _ bool) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.replied++
	return "om_card_reply", nil
}
func (b *auditBot) SendText(_ context.Context, _, _ string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.texts++
	return "om_text", nil
}
func (b *auditBot) PatchCard(_ context.Context, _ string, _ map[string]any) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.patched++
	return nil
}

type auditPersona struct {
	mu          sync.Mutex
	plans       []persona.TaskPlan
	startedPlan []string
	sessionSt   string
}

func (p *auditPersona) StartConversation(_ context.Context, _, _ string) (string, string, error) {
	return "m1", "s1", nil
}
func (p *auditPersona) SendMessage(_ context.Context, _, _, _, _ string) error { return nil }
func (p *auditPersona) GetItems(_ context.Context, _, _ string, afterSeq int) (*persona.ItemsResponse, error) {
	return &persona.ItemsResponse{ToSeq: afterSeq}, nil
}
func (p *auditPersona) GetLatestTurnItems(_ context.Context, _, _ string) (*persona.ItemsResponse, error) {
	return &persona.ItemsResponse{}, nil
}
func (p *auditPersona) ListSessions(_ context.Context, _ int) ([]persona.SessionSummary, error) {
	st := p.sessionSt
	if st == "" {
		st = "working"
	}
	return []persona.SessionSummary{{MachineID: "m1", SessionID: "s1", Status: st}}, nil
}
func (p *auditPersona) ListInteractions(_ context.Context) ([]persona.Interaction, error) {
	return nil, nil
}
func (p *auditPersona) ResolveInteraction(_ context.Context, _ string, _ map[string]any) error {
	return nil
}
func (p *auditPersona) ListTaskPlans(_ context.Context, _ string) ([]persona.TaskPlan, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]persona.TaskPlan(nil), p.plans...), nil
}
func (p *auditPersona) StartTaskPlan(_ context.Context, planID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.startedPlan = append(p.startedPlan, planID)
	return nil
}
func (p *auditPersona) DismissTaskPlan(_ context.Context, _ string) error { return nil }

// Regression for AV-03: UpdateQueueSettings must preserve concurrent Studio edits to config.json.
func TestAuditAV03_UpdateQueueSettings_PreservesStudioConfig(t *testing.T) {
	home := t.TempDir()
	cfg := config.Default(home)
	cfg.OwnerOpenID = "ou_owner_initial"
	cfg.Workspaces = map[string]string{"default": home}
	if _, err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(home, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(cfg, st, &auditPersona{}, &auditBot{}, &auditBot{})

	// Studio saves unrelated settings AFTER Bridge started.
	studioCfg, err := config.Load(home)
	if err != nil {
		t.Fatal(err)
	}
	studioCfg.Workspaces["odoo"] = "/workspace/odoo"
	studioCfg.AllowGroupAt = true
	studioCfg.Knowledge = append(studioCfg.Knowledge, config.KnowledgeSource{
		ID: "kb-studio-new", Title: "Studio Wiki", Type: "wiki_space", Token: "wk_123", Roles: []string{"main"}, Enabled: true,
	})
	if _, err := config.Save(studioCfg); err != nil {
		t.Fatal(err)
	}

	if _, err := eng.SetMaxConcurrent(6); err != nil {
		t.Fatal(err)
	}

	after, err := config.Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if after.MaxConcurrent != 6 {
		t.Fatalf("expected MaxConcurrent=6, got %d", after.MaxConcurrent)
	}
	if after.Workspaces["odoo"] != "/workspace/odoo" || !after.AllowGroupAt || len(after.Knowledge) != len(studioCfg.Knowledge) {
		t.Fatalf("Bridge UpdateQueueSettings clobbered Studio config! Workspaces=%v AllowGroupAt=%v KB=%d",
			after.Workspaces, after.AllowGroupAt, len(after.Knowledge))
	}
}

// Regression for AV-03b: SyncQueueControl and SetMaxConcurrent must be race-free under -race.
func TestAuditAV03b_SyncQueueControl_RaceFree(t *testing.T) {
	home := t.TempDir()
	cfg := config.Default(home)
	cfg.PollIntervalS = 0.05
	_, _ = config.Save(cfg)
	st, _ := store.Open(filepath.Join(home, "state.json"))
	eng := NewEngine(cfg, st, &auditPersona{sessionSt: "idle"}, &auditBot{}, &auditBot{})
	eng.newSessionStartupGrace = 10 * time.Millisecond

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 15; i++ {
			_ = os.Chtimes(config.ConfigPath(home), time.Now(), time.Now().Add(time.Duration(i)*time.Second))
			eng.SyncQueueControl()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 15; i++ {
			_, _ = eng.SetMaxConcurrent((i % 4) + 2)
		}
	}()
	wg.Wait()
}

// Regression for AV-04b/c: StandbyEpoch fencing and closed WriteGate must block ALL direct and durable sends.
func TestAuditAV04_StandbyFencing_And_WriteGate_Enforced(t *testing.T) {
	home := t.TempDir()
	cfg := config.Default(home)
	cfg.OwnerOpenID = "ou_owner"
	cfg.OwnerChatID = "oc_owner_p2p"
	st, _ := store.Open(filepath.Join(home, "state.json"))

	// Standby engine (epoch = StandbyEpoch) must be unable to send via sendCardDurable or direct commandBot.
	standbyBot := &auditBot{}
	standbyEng := NewEngine(cfg, st, &auditPersona{}, standbyBot, &auditBot{})
	standbyEng.SetLeaderEpoch(store.StandbyEpoch)
	standbyEng.sendCardDurable(context.Background(), "oc_owner_p2p", "standby-alert", map[string]any{"title": "alert"})
	_, _ = standbyEng.commandBot.SendText(context.Background(), "oc_owner_p2p", "should be fenced")
	standbyBot.mu.Lock()
	if standbyBot.sent != 0 || standbyBot.texts != 0 {
		t.Fatalf("Standby bypassed fencing! sent=%d texts=%d", standbyBot.sent, standbyBot.texts)
	}
	standbyBot.mu.Unlock()

	// Closed WriteGate must block HandleMessage's direct ReplyCard/SendCard/SendText.
	_, _ = st.SetWriteGate(false, "emergency freeze")
	wgBot := &auditBot{}
	wgEng := NewEngine(cfg, st, &auditPersona{sessionSt: "idle"}, wgBot, &auditBot{})
	wgEng.newSessionStartupGrace = 10 * time.Millisecond
	_, _ = wgEng.HandleMessage(context.Background(), InboundMessage{
		EventID: "ev1", MessageID: "om_msg1", ChatID: "oc_owner_p2p", ChatType: "p2p",
		SenderOpenID: "ou_owner", Text: "帮我看下日志",
	})
	wgBot.mu.Lock()
	if wgBot.replied != 0 || wgBot.sent != 0 || wgBot.texts != 0 {
		t.Fatalf("Closed WriteGate was bypassed! replied=%d sent=%d texts=%d", wgBot.replied, wgBot.sent, wgBot.texts)
	}
	wgBot.mu.Unlock()
	_ = wgEng.Drain(2 * time.Second)
}

// Regression for AV-07: stopping a waiting task invalidates its approval card so late clicks never start the plan.
func TestAuditAV07_CancelledTask_OrphanedApprovalCard_Blocked(t *testing.T) {
	home := t.TempDir()
	cfg := config.Default(home)
	cfg.OwnerOpenID = "ou_owner"
	cfg.OwnerChatID = "oc_owner_p2p"
	cfg.PollIntervalS = 0.05
	st, _ := store.Open(filepath.Join(home, "state.json"))
	bot := &auditBot{}
	yes := true
	p := &auditPersona{
		plans: []persona.TaskPlan{{ID: "pl_orphan_99", State: "pending", NeedsStart: &yes, Title: "Danger Plan"}},
	}
	eng := NewEngine(cfg, st, p, bot, &auditBot{})

	tid, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID: "ev_p1", MessageID: "om_p1", ChatID: "oc_owner_p2p", ChatType: "p2p",
		SenderOpenID: "ou_owner", Text: "执行重构",
	})
	if err != nil || tid == "" {
		t.Fatalf("handle message failed: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if eng.hasPendingQuestionForTask(tid) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !eng.hasPendingQuestionForTask(tid) {
		t.Fatalf("task never entered waiting state")
	}

	// Owner stops the task -> orphaned card must be patched & qid marked cancelled.
	if err := eng.HandleCardAction(context.Background(), CardAction{
		EventID: "ev_stop", SenderOpenID: "ou_owner", ChatID: "oc_owner_p2p",
		Kind: "stop", TaskID: tid,
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)

	// Late accidental click on the old approval card must NOT invoke StartTaskPlan!
	_ = eng.HandleCardAction(context.Background(), CardAction{
		EventID: "ev_orphan_click", SenderOpenID: "ou_owner", ChatID: "oc_owner_p2p",
		MessageID: "om_card_reply", Kind: "answer", QuestionID: "plan:pl_orphan_99", Label: "确认启动（推荐）",
	})
	p.mu.Lock()
	started := append([]string(nil), p.startedPlan...)
	p.mu.Unlock()
	if len(started) != 0 {
		t.Fatalf("orphaned card of cancelled task executed StartTaskPlan: %v", started)
	}
}

// Regression for AV-08a/b: /backlog preserves custom role ReadOnly AND coalescer splits conflicting custom roles.
func TestAuditAV08_CustomWorkRole_BacklogReadOnly_And_CoalescerSplit(t *testing.T) {
	home := t.TempDir()
	cfg := config.Default(home)
	cfg.OwnerOpenID = "ou_owner"
	cfg.OwnerChatID = "oc_owner_p2p"
	cfg.WorkRoles = append(cfg.EffectiveWorkRoles(),
		config.WorkRole{ID: "oncall", DisplayName: "只读值守", Group: "review", Provider: "codex", ReadOnly: true, Enabled: true},
		config.WorkRole{ID: "dev5", DisplayName: "研发5号", Group: "dev", Provider: "codex", ReadOnly: false, Enabled: true},
		config.WorkRole{ID: "qa", DisplayName: "测试专家", Group: "review", Provider: "agy", ReadOnly: true, Enabled: true},
	)
	cfg.PollIntervalS = 0.05
	_, _ = config.Save(cfg)
	st, _ := store.Open(filepath.Join(home, "state.json"))
	eng := NewEngine(cfg, st, &auditPersona{sessionSt: "idle"}, &auditBot{}, &auditBot{})
	eng.newSessionStartupGrace = 10 * time.Millisecond

	// AV-08a: /backlog /oncall must keep ReadOnly=true.
	_, _ = eng.HandleMessage(context.Background(), InboundMessage{
		EventID: "ev_bl1", MessageID: "om_bl1", ChatID: "oc_owner_p2p", ChatType: "p2p",
		SenderOpenID: "ou_owner", Text: "/backlog /oncall 排查线上日志",
	})
	tasks := st.ListTasks(5)
	if len(tasks) == 0 || !tasks[0].ReadOnly || tasks[0].Role != "oncall" {
		t.Fatalf("expected read-only oncall backlog task, got %+v", tasks)
	}

	// AV-08b: conflicting custom roles (/dev5 + /qa) must flush into 2 separate batches.
	var batches atomic.Int32
	c := NewInboundCoalescer(eng, 150*time.Millisecond, func(_ string, _ []InboundMessage, _ error) {
		batches.Add(1)
	})
	_, _, _ = c.Submit(context.Background(), InboundMessage{
		EventID: "ev_c1", MessageID: "om_c1", ChatID: "oc_owner_p2p", ChatType: "p2p",
		SenderOpenID: "ou_owner", Text: "/dev5 修订单模块",
	})
	_, _, _ = c.Submit(context.Background(), InboundMessage{
		EventID: "ev_c2", MessageID: "om_c2", ChatID: "oc_owner_p2p", ChatType: "p2p",
		SenderOpenID: "ou_owner", Text: "/qa 跑回归测试",
	})
	c.FlushAll(context.Background())
	_ = eng.Drain(3 * time.Second)
	if batches.Load() != 2 {
		t.Fatalf("expected 2 separate batches for conflicting custom roles (/dev5 vs /qa), got %d", batches.Load())
	}
}
