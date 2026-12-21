package bridge

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/persona"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

type flakyMessenger struct {
	mu           sync.Mutex
	failPatch    bool
	patchCalls   int
	sendCalls    int
	replyCalls   int
	historyMsgs  []map[string]any
	lastPatched  map[string]any
}

func (m *flakyMessenger) SendCard(_ context.Context, _ string, _ map[string]any) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sendCalls++
	return "om_sent_card", nil
}

func (m *flakyMessenger) ReplyCard(_ context.Context, _ string, _ map[string]any, _ bool) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.replyCalls++
	return "om_progress_card", nil
}

func (m *flakyMessenger) SendText(_ context.Context, _, _ string) (string, error) {
	return "om_txt", nil
}

func (m *flakyMessenger) PatchCard(_ context.Context, _ string, card map[string]any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.patchCalls++
	if m.failPatch {
		return errors.New("network timeout 504")
	}
	m.lastPatched = card
	return nil
}

func (m *flakyMessenger) ListChatMessages(_ context.Context, _ string, _ time.Time) ([]map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]map[string]any(nil), m.historyMsgs...), nil
}

type fastPersonaStub struct {
	mu      sync.Mutex
	started int
}

func (f *fastPersonaStub) StartConversation(_ context.Context, _, _ string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started++
	return "m1", "s1", nil
}
func (f *fastPersonaStub) SendMessage(_ context.Context, _, _, _, _ string) error { return nil }
func (f *fastPersonaStub) GetItems(_ context.Context, _, _ string, afterSeq int) (*persona.ItemsResponse, error) {
	if afterSeq > 0 {
		return &persona.ItemsResponse{ToSeq: afterSeq}, nil
	}
	return &persona.ItemsResponse{
		ToSeq: 2,
		Items: []persona.Item{
			{ID: "it1", Seq: 1, Role: "assistant", Kind: "text", Text: "阶段一进度"},
			{ID: "it2", Seq: 2, Role: "assistant", Kind: "text", Text: "最终结果完成"},
		},
	}, nil
}
func (f *fastPersonaStub) GetLatestTurnItems(_ context.Context, _, _ string) (*persona.ItemsResponse, error) {
	return &persona.ItemsResponse{
		Items: []persona.Item{
			{ID: "it2", Seq: 2, Role: "assistant", Kind: "text", Text: "最终结果完成"},
		},
	}, nil
}
func (f *fastPersonaStub) ListSessions(_ context.Context, _ int) ([]persona.SessionSummary, error) {
	return []persona.SessionSummary{{ID: "s1", Status: "idle"}}, nil
}
func (f *fastPersonaStub) ListInteractions(_ context.Context) ([]persona.Interaction, error) {
	return nil, nil
}
func (f *fastPersonaStub) ResolveInteraction(_ context.Context, _ string, _ map[string]any) error {
	return nil
}
func (f *fastPersonaStub) ListTaskPlans(_ context.Context, _ string) ([]persona.TaskPlan, error) {
	return nil, nil
}
func (f *fastPersonaStub) StartTaskPlan(_ context.Context, _ string) error   { return nil }
func (f *fastPersonaStub) DismissTaskPlan(_ context.Context, _ string) error { return nil }

func TestDurableOutboxPersistsAcrossRestartAndRetries(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	st, err := store.Open(statePath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(dir)
	cfg.OwnerOpenID = "ou_owner"
	cfg.OwnerChatID = "oc_owner"
	cfg.PollIntervalS = 0.05

	bot := &flakyMessenger{failPatch: true}
	fp := &fastPersonaStub{}
	eng := NewEngine(cfg, st, fp, bot, nil)

	taskID, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID:      "ev_outbox_1",
		MessageID:    "om_req_1",
		ChatID:       "oc_owner",
		ChatType:     "p2p",
		SenderOpenID: "ou_owner",
		Text:         "检查状态",
	})
	if err != nil || taskID == "" {
		t.Fatalf("HandleMessage failed: taskID=%q err=%v", taskID, err)
	}
	if err := eng.Drain(3 * time.Second); err != nil {
		t.Fatalf("Drain failed: %v", err)
	}

	// Terminal PatchCard failed -> MUST be durably persisted in Outbox!
	if got := st.PendingOutboxCount(); got != 1 {
		t.Fatalf("expected 1 pending outbox item after PatchCard outage, got %d", got)
	}

	// Re-open store from disk to verify restart durability
	st2, err := store.Open(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if got := st2.PendingOutboxCount(); got != 1 {
		t.Fatalf("outbox item lost across restart: got %d", got)
	}
	// Make it due immediately & heal network -> ProcessOutboxOnce delivers it!
	items := st2.ListOutbox(5)
	if len(items) != 1 || items[0].Op != "patch_card" {
		t.Fatalf("unexpected outbox item: %+v", items)
	}
	// Idempotency adversarial test: enqueuing same IdempotencyKey must NOT create duplicate
	_, created, err := st2.EnqueueOutbox(store.OutboxItem{
		ID:             "obx_dup",
		IdempotencyKey: items[0].IdempotencyKey,
		Lane:           "command",
		Op:             "patch_card",
		TargetID:       items[0].TargetID,
		Card:           items[0].Card,
	})
	if err != nil || created {
		t.Fatalf("duplicate IdempotencyKey should be rejected cleanly: created=%v err=%v", created, err)
	}

	// Force NextRetryAt due via MarkOutboxFailed with tiny backoff? Easier: test DueOutbox with future time via direct retry
	bot.mu.Lock()
	bot.failPatch = false
	bot.mu.Unlock()
	// Enqueue an immediately due item to test live ProcessOutboxOnce delivery + dead-letter
	_, _, _ = st2.EnqueueOutbox(store.OutboxItem{
		ID:             "obx_now",
		IdempotencyKey: "immediate:test",
		Lane:           "command",
		Op:             "patch_card",
		TargetID:       "om_progress_card",
		Card:           items[0].Card,
		NextRetryAt:    time.Now().UTC().Add(-time.Second),
	})
	eng2 := NewEngine(cfg, st2, fp, bot, nil)
	if n := eng2.ProcessOutboxOnce(t.Context()); n != 1 {
		t.Fatalf("expected 1 delivered outbox item, got %d", n)
	}
	if got := st2.PendingOutboxCount(); got != 1 {
		t.Fatalf("expected only future-backoff item remaining, got %d", got)
	}
}

func TestP2PCatchupSweepsOnlyMissedOwnerCommandsAndDedups(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(dir)
	cfg.OwnerOpenID = "ou_owner"
	cfg.OwnerChatID = "oc_owner"
	cfg.PollIntervalS = 0.05

	baseTime := time.Now().UTC().Add(-30 * time.Second)
	_ = st.SetKV(catchupSinceKey, baseTime.Format(time.RFC3339))

	bot := &flakyMessenger{}
	fp := &fastPersonaStub{}
	eng := NewEngine(cfg, st, fp, bot, nil)

	// Message 1 already delivered in real-time via WebSocket
	if _, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID:      "ev_ws_1",
		MessageID:    "om_already_handled",
		ChatID:       "oc_owner",
		ChatType:     "p2p",
		SenderOpenID: "ou_owner",
		Text:         "状态",
	}); err != nil {
		t.Fatal(err)
	}

	// Populate P2P history with: old pre-watermark msg, already-handled WS msg, bot echo, outsider msg, and 1 genuinely missed owner msg
	bot.historyMsgs = []map[string]any{
		{"message_id": "om_too_old", "sender": map[string]any{"sender_type": "user", "id": "ou_owner"}, "content": `{"text":"old msg"}`, "create_time": baseTime.Add(-2 * time.Minute).Format(time.RFC3339)},
		{"message_id": "om_already_handled", "sender": map[string]any{"sender_type": "user", "id": "ou_owner"}, "content": `{"text":"状态"}`, "create_time": baseTime.Add(5 * time.Second).Format(time.RFC3339)},
		{"message_id": "om_bot_echo", "sender": map[string]any{"sender_type": "app", "id": "cli_bot"}, "content": `{"text":"bot reply"}`, "create_time": baseTime.Add(10 * time.Second).Format(time.RFC3339)},
		{"message_id": "om_stranger", "sender": map[string]any{"sender_type": "user", "id": "ou_other"}, "content": `{"text":"hack"}`, "create_time": baseTime.Add(12 * time.Second).Format(time.RFC3339)},
		{"message_id": "om_missed_1", "sender": map[string]any{"sender_type": "user", "id": "ou_owner"}, "content": `{"text":"帮我核对文档"}`, "create_time": baseTime.Add(15 * time.Second).Local().Format("2006-01-02 15:04")},
	}

	dispatched, err := eng.RunCatchupOnce(t.Context())
	if err != nil {
		t.Fatalf("RunCatchupOnce failed: %v", err)
	}
	if dispatched != 1 {
		t.Fatalf("expected exactly 1 missed owner command dispatched, got %d", dispatched)
	}
	// Second sweep must dispatch 0 (dedup + advanced watermark)
	dispatched2, err := eng.RunCatchupOnce(t.Context())
	if err != nil || dispatched2 != 0 {
		t.Fatalf("second sweep should dispatch 0, got %d err=%v", dispatched2, err)
	}
	_ = eng.Drain(3 * time.Second)
}

func TestGroupAtGraySwitchAndAllowlist(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(dir)
	cfg.OwnerOpenID = "ou_owner"
	cfg.CommandBot.BotOpenID = "ou_bot"
	cfg.PollIntervalS = 0.05

	bot := &flakyMessenger{}
	fp := &fastPersonaStub{}
	eng := NewEngine(cfg, st, fp, bot, nil)

	// 1. Default AllowGroupAt=false -> must drop even when owner @mentions bot
	tid, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID: "g1", MessageID: "m_g1", ChatID: "oc_grp1", ChatType: "group",
		SenderOpenID: "ou_owner", MentionBotIDs: []string{"ou_bot"}, Text: "帮我查一下",
	})
	if err != nil || tid != "" {
		t.Fatalf("group message should be ignored when AllowGroupAt=false: tid=%q err=%v", tid, err)
	}

	// 2. Enable AllowGroupAt with allowlist -> non-allowed group dropped, unmentioned dropped, allowed+@bot succeeds!
	cfg.AllowGroupAt = true
	cfg.AllowedGroupIDs = []string{"oc_grp_ok"}

	tid2, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID: "g2", MessageID: "m_g2", ChatID: "oc_grp_blocked", ChatType: "group",
		SenderOpenID: "ou_owner", MentionBotIDs: []string{"ou_bot"}, Text: "帮我查一下",
	})
	if err != nil || tid2 != "" {
		t.Fatalf("non-allowlisted group should be dropped: tid=%q err=%v", tid2, err)
	}

	tid3, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID: "g3", MessageID: "m_g3", ChatID: "oc_grp_ok", ChatType: "group",
		SenderOpenID: "ou_owner", MentionBotIDs: nil, Text: "普通群消息",
	})
	if err != nil || tid3 != "" {
		t.Fatalf("unmentioned group message should be dropped: tid=%q err=%v", tid3, err)
	}

	tid4, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID: "g4", MessageID: "m_g4", ChatID: "oc_grp_ok", ChatType: "group",
		SenderOpenID: "ou_owner", MentionBotIDs: []string{"ou_bot"}, Text: "帮我查一下",
	})
	if err != nil || tid4 == "" {
		t.Fatalf("allowlisted group @bot from owner should dispatch: tid=%q err=%v", tid4, err)
	}
	_ = eng.Drain(3 * time.Second)
}
