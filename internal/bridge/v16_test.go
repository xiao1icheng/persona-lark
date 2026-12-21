package bridge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/lark"
	"github.com/xiao1icheng/persona-lark-studio/internal/persona"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

type v16MediaMessenger struct {
	mu             sync.Mutex
	downloadedPath string
	expandedText   string
	dlCalls        int
	expandCalls    int
	sentCards      int
	sentTexts      []string
}

func (m *v16MediaMessenger) SendCard(_ context.Context, _ string, _ map[string]any) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sentCards++
	return "om_card_v16", nil
}
func (m *v16MediaMessenger) ReplyCard(_ context.Context, _ string, _ map[string]any, _ bool) (string, error) {
	return "om_reply_v16", nil
}
func (m *v16MediaMessenger) SendText(_ context.Context, _, text string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sentTexts = append(m.sentTexts, text)
	return "om_txt_v16", nil
}
func (m *v16MediaMessenger) PatchCard(_ context.Context, _ string, _ map[string]any) error { return nil }
func (m *v16MediaMessenger) DownloadMessageResource(_ context.Context, _, _, _, _, _ string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dlCalls++
	return m.downloadedPath, nil
}
func (m *v16MediaMessenger) ExpandMessage(_ context.Context, _, _ string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expandCalls++
	return m.expandedText, nil
}
func (m *v16MediaMessenger) ExpandMessageWithResources(_ context.Context, _, _, _ string) (string, []string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expandCalls++
	var files []string
	if m.downloadedPath != "" {
		files = []string{m.downloadedPath}
	}
	return m.expandedText, files, nil
}

type v16PersonaStub struct {
	mu         sync.Mutex
	lastPrompt string
}

func (f *v16PersonaStub) StartConversation(_ context.Context, prompt, _ string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastPrompt = prompt
	return "m1", "s_v16", nil
}
func (f *v16PersonaStub) SendMessage(_ context.Context, _, _, text, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastPrompt = text
	return nil
}
func (f *v16PersonaStub) GetItems(_ context.Context, _, _ string, afterSeq int) (*persona.ItemsResponse, error) {
	if afterSeq > 0 {
		return &persona.ItemsResponse{ToSeq: afterSeq}, nil
	}
	return &persona.ItemsResponse{
		ToSeq: 1,
		Items: []persona.Item{{ID: "it1", Seq: 1, Role: "assistant", Kind: "text", Text: "已查看附件并分析完毕"}},
	}, nil
}
func (f *v16PersonaStub) GetLatestTurnItems(_ context.Context, _, _ string) (*persona.ItemsResponse, error) {
	return &persona.ItemsResponse{
		Items: []persona.Item{{ID: "it1", Seq: 1, Role: "assistant", Kind: "text", Text: "已查看附件并分析完毕"}},
	}, nil
}
func (f *v16PersonaStub) ListSessions(_ context.Context, _ int) ([]persona.SessionSummary, error) {
	return []persona.SessionSummary{{MachineID: "m1", SessionID: "s_v16", Status: "idle"}}, nil
}
func (f *v16PersonaStub) ListInteractions(_ context.Context) ([]persona.Interaction, error) { return nil, nil }
func (f *v16PersonaStub) ResolveInteraction(_ context.Context, _ string, _ map[string]any) error {
	return nil
}
func (f *v16PersonaStub) ListTaskPlans(_ context.Context, _ string) ([]persona.TaskPlan, error) {
	return nil, nil
}
func (f *v16PersonaStub) StartTaskPlan(_ context.Context, _ string) error   { return nil }
func (f *v16PersonaStub) DismissTaskPlan(_ context.Context, _ string) error { return nil }

func TestMultimodalMediaAndMergeForwardForwardedToPersona(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.OwnerOpenID = "ou_owner"
	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	fp := &v16PersonaStub{}
	bot := &v16MediaMessenger{
		downloadedPath: filepath.Join(tmp, "tmp", "media", "om_img_1", "err.png"),
		expandedText:   "Alice: 网关返回 502\nBob: 已复现",
	}
	eng := NewEngine(cfg, st, fp, bot, nil)

	// 1. Image-only message (empty Text!) must NOT be dropped and must download & pass local path to Persona
	tid, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID:      "ev_img",
		MessageID:    "om_img_1",
		ChatID:       "oc_dm",
		ChatType:     "p2p",
		MsgType:      "image",
		SenderOpenID: "ou_owner",
		Text:         "",
		Media:        []lark.MediaRef{{Kind: "image", Key: "img_v3_test_123456"}},
	})
	if err != nil || tid == "" {
		t.Fatalf("expected image task dispatched, got tid=%q err=%v", tid, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if rec, ok := st.GetTask(tid); ok && rec.Status == "done" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if bot.dlCalls != 1 {
		t.Fatalf("expected 1 DownloadMessageResource call, got %d", bot.dlCalls)
	}
	fp.mu.Lock()
	gotPrompt := fp.lastPrompt
	fp.mu.Unlock()
	if !strings.Contains(gotPrompt, "err.png") {
		t.Fatalf("expected downloaded path in Persona prompt, got: %q", gotPrompt)
	}

	// 2. Merge-forward message must unpack via ExpandMessage
	tid2, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID:      "ev_mf",
		MessageID:    "om_mf_1",
		ChatID:       "oc_dm",
		ChatType:     "p2p",
		MsgType:      "merge_forward",
		SenderOpenID: "ou_owner",
		Text:         "[合并转发消息]",
		Media:        []lark.MediaRef{{Kind: "merge_forward"}},
	})
	if err != nil || tid2 == "" {
		t.Fatalf("expected merge_forward task dispatched, got tid=%q err=%v", tid2, err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if rec, ok := st.GetTask(tid2); ok && rec.Status == "done" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if bot.expandCalls != 1 {
		t.Fatalf("expected 1 ExpandMessage call, got %d", bot.expandCalls)
	}
	fp.mu.Lock()
	gotPrompt2 := fp.lastPrompt
	fp.mu.Unlock()
	if !strings.Contains(gotPrompt2, "网关返回 502") {
		t.Fatalf("expected expanded merge_forward in Persona prompt, got: %q", gotPrompt2)
	}
}

func TestMobileSessionCommandsCWDNewHistoryAndOutboxRetryDiscard(t *testing.T) {
	tmp := t.TempDir()
	wsAlt := filepath.Join(tmp, "proj-alt")
	if err := os.MkdirAll(wsAlt, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(tmp)
	cfg.OwnerOpenID = "ou_owner"
	cfg.DefaultCWD = tmp
	cfg.Workspaces = map[string]string{"alt": wsAlt}

	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	fp := &v16PersonaStub{}
	bot := &v16MediaMessenger{}
	eng := NewEngine(cfg, st, fp, bot, nil)

	// /cwd alt switches active workspace for this chat
	if _, err := eng.HandleMessage(t.Context(), InboundMessage{
		MessageID: "om_cwd1", ChatID: "oc_dm", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "/cwd alt",
	}); err != nil {
		t.Fatal(err)
	}
	if got := st.GetKV("cwd:oc_dm"); got != wsAlt {
		t.Fatalf("expected cwd override %q, got %q", wsAlt, got)
	}

	// Next task inherits overridden CWD
	tid, err := eng.HandleMessage(t.Context(), InboundMessage{
		MessageID: "om_run1", RootMessageID: "om_root", ChatID: "oc_dm", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "检查状态",
	})
	if err != nil || tid == "" {
		t.Fatalf("dispatch failed: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if r, ok := st.GetTask(tid); ok && r.Status == "done" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	rec, _ := st.GetTask(tid)
	if rec.CWD != wsAlt {
		t.Fatalf("expected task CWD %q, got %q", wsAlt, rec.CWD)
	}
	rec.PersonaMachineID = "m1"
	rec.PersonaSessionID = "s_old"
	rec.Status = "done"
	rec.LastSummary = "旧会话摘要"
	_ = st.UpsertTask(rec)

	// /new forces next message in same thread NOT to reuse s_old
	if _, err := eng.HandleMessage(t.Context(), InboundMessage{
		MessageID: "om_new1", ChatID: "oc_dm", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "/new",
	}); err != nil {
		t.Fatal(err)
	}
	tid2, err := eng.HandleMessage(t.Context(), InboundMessage{
		MessageID: "om_run2", RootMessageID: "om_root", ChatID: "oc_dm", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "全新问题",
	})
	if err != nil || tid2 == "" {
		t.Fatalf("dispatch after /new failed: %v", err)
	}
	rec2, _ := st.GetTask(tid2)
	if rec2.PersonaSessionID == "s_old" {
		t.Fatalf("expected /new to clear PersonaSessionID resume, still got %q", rec2.PersonaSessionID)
	}

	// /history sends a Card 2.0 summary
	bot.mu.Lock()
	prevCards := bot.sentCards
	bot.mu.Unlock()
	if _, err := eng.HandleMessage(t.Context(), InboundMessage{
		MessageID: "om_hist1", ChatID: "oc_dm", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "/history 5",
	}); err != nil {
		t.Fatal(err)
	}
	bot.mu.Lock()
	afterCards := bot.sentCards
	bot.mu.Unlock()
	if afterCards <= prevCards {
		t.Fatalf("expected /history to send Card 2.0")
	}

	// Outbox manual retry resurrecting dead-lettered item + discard
	_, _, _ = st.EnqueueOutbox(store.OutboxItem{
		ID: "ob_dead_test", IdempotencyKey: "k_dead_test", Lane: "command", Op: "send_text", TargetID: "oc_dm", Text: "补发内容", MaxAttempts: 1,
	})
	_ = st.MarkOutboxFailed("ob_dead_test", "network down", time.Hour)
	if got := st.PendingOutboxCount(); got != 0 {
		t.Fatalf("expected dead item not pending, got %d", got)
	}
	if _, ok, err := st.RetryOutboxNow("ob_dead_test"); err != nil || !ok {
		t.Fatalf("RetryOutboxNow failed: ok=%v err=%v", ok, err)
	}
	if got := st.PendingOutboxCount(); got != 1 {
		t.Fatalf("expected resurrected item pending=1, got %d", got)
	}
	if n := eng.ProcessOutboxOnce(t.Context()); n != 1 {
		t.Fatalf("expected ProcessOutboxOnce to deliver resurrected item, got %d", n)
	}
	if ok, err := st.DeleteOutbox("ob_dead_test"); err != nil || !ok {
		t.Fatalf("DeleteOutbox failed: ok=%v err=%v", ok, err)
	}
	if len(st.ListOutbox(10)) != 0 {
		t.Fatalf("expected outbox empty after discard")
	}
}

func TestOwnerAuthSupportsTenantWideUnionID(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.OwnerOpenID = "on_tenant_owner_123"
	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(cfg, st, &v16PersonaStub{}, &v16MediaMessenger{}, nil)
	if !eng.isAuthorizedOwner("ou_app_specific_xyz", "on_tenant_owner_123") {
		t.Fatal("expected matching union_id to be authorized")
	}
	if eng.isAuthorizedOwner("ou_app_specific_xyz", "on_stranger_999") {
		t.Fatal("expected mismatched union_id to be rejected")
	}
	// Comma-separated open_id + union_id whitelist
	cfg.OwnerOpenID = "ou_cmd_bot_owner,on_tenant_owner_123"
	if !eng.isAuthorizedOwner("ou_cmd_bot_owner", "") {
		t.Fatal("expected app-scoped open_id in comma whitelist to be authorized")
	}
}

func TestReplyToQuotedMergeForwardIncludesTextAndEmbeddedImage(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.OwnerOpenID = "ou_owner"
	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	fp := &v16PersonaStub{}
	bot := &v16MediaMessenger{
		downloadedPath: filepath.Join(tmp, "tmp", "media", "om_mf_parent", "screen.jpg"),
		expandedText:   "<forwarded_messages>\n维修单打印分区显示优化\n</forwarded_messages>",
	}
	eng := NewEngine(cfg, st, fp, bot, nil)
	tid, err := eng.HandleMessage(t.Context(), InboundMessage{
		EventID:          "ev_reply_mf",
		MessageID:        "om_reply_cmd",
		ReplyToMessageID: "om_mf_parent",
		ChatID:           "oc_dm",
		ChatType:         "p2p",
		MsgType:          "text",
		SenderOpenID:     "ou_owner",
		Text:             "云效建单然后处理这个",
	})
	if err != nil || tid == "" {
		t.Fatalf("reply_to dispatch failed: tid=%q err=%v", tid, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if rec, ok := st.GetTask(tid); ok && rec.Status == "done" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	fp.mu.Lock()
	gotPrompt := fp.lastPrompt
	fp.mu.Unlock()
	if !strings.Contains(gotPrompt, "维修单打印分区显示优化") || !strings.Contains(gotPrompt, "screen.jpg") {
		t.Fatalf("expected quoted merge_forward text + downloaded image in prompt, got: %q", gotPrompt)
	}
}
