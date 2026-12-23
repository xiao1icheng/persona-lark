package bridge

import (
	"context"
	"encoding/json"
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
	t.Cleanup(func() { _ = eng.Drain(2 * time.Second) })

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
	t.Cleanup(func() { _ = eng.Drain(3 * time.Second) })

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
	t.Cleanup(func() { _ = eng.Drain(2 * time.Second) })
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
	rec, _ := st.GetTask(tid)
	if strings.Contains(rec.Title, "被引用消息上下文") || rec.Title != "云效建单然后处理这个" {
		t.Fatalf("expected clean card title without quoted context tag, got: %q", rec.Title)
	}
}

type richInteractionPersona struct {
	mu           sync.Mutex
	status       string
	resolved     map[string]map[string]any
	interactions []persona.Interaction
	items        []persona.Item
	lastPrompt   string
}

func (p *richInteractionPersona) StartConversation(_ context.Context, prompt, _ string) (string, string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastPrompt = prompt
	p.status = "done" // simulate non-blocking ask_user(wait=false) where turn ends before user clicks
	p.items = []persona.Item{
		{ID: "u1", Seq: 1, Role: "user", Kind: "text", Text: prompt},
		{ID: "a1", Seq: 2, Role: "assistant", Kind: "text", Text: "已发确认卡请你拍板"},
	}
	return "m1", "sess_ix", nil
}
func (p *richInteractionPersona) SendMessage(_ context.Context, _, _, _, _ string) error { return nil }
func (p *richInteractionPersona) GetItems(_ context.Context, _, _ string, afterSeq int) (*persona.ItemsResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []persona.Item
	maxSeq := 0
	for _, it := range p.items {
		if it.Seq > maxSeq {
			maxSeq = it.Seq
		}
		if it.Seq > afterSeq {
			out = append(out, it)
		}
	}
	return &persona.ItemsResponse{ToSeq: maxSeq, Items: out}, nil
}
func (p *richInteractionPersona) GetLatestTurnItems(_ context.Context, _, _ string) (*persona.ItemsResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return &persona.ItemsResponse{ToSeq: len(p.items), Items: append([]persona.Item(nil), p.items...)}, nil
}
func (p *richInteractionPersona) ListSessions(_ context.Context, _ int) ([]persona.SessionSummary, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return []persona.SessionSummary{{
		MachineID:      "m1",
		SessionID:      "sess_ix",
		Status:         p.status,
		CurrentSummary: "在核对历史单据",
	}}, nil
}
func (p *richInteractionPersona) ListInteractions(_ context.Context) ([]persona.Interaction, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]persona.Interaction(nil), p.interactions...), nil
}
func (p *richInteractionPersona) ResolveInteraction(_ context.Context, ixID string, payload map[string]any) error {
	p.mu.Lock()
	if p.resolved == nil {
		p.resolved = map[string]map[string]any{}
	}
	p.resolved[ixID] = payload
	// Clear pending interaction and simulate Persona waking up 80ms later for the post-decision turn.
	var remain []persona.Interaction
	for _, ix := range p.interactions {
		if ix.ID != ixID {
			remain = append(remain, ix)
		}
	}
	p.interactions = remain
	p.mu.Unlock()

	if ixID == "ix_live_1" {
		go func() {
			time.Sleep(80 * time.Millisecond)
			p.mu.Lock()
			p.status = "working"
			p.mu.Unlock()
			time.Sleep(80 * time.Millisecond)
			p.mu.Lock()
			p.items = append(p.items,
				persona.Item{ID: "u2", Seq: 3, Role: "user", Kind: "text", Text: `<persona-context kind="message-source" title="">{}</persona-context>用户在卡片上回答了`},
				persona.Item{ID: "a2", Seq: 4, Role: "assistant", Kind: "text", Text: "收到！已按你的选择收尾，未重复开工。"},
			)
			p.status = "done"
			p.mu.Unlock()
		}()
	}
	return nil
}
func (p *richInteractionPersona) ListTaskPlans(_ context.Context, _ string) ([]persona.TaskPlan, error) {
	return nil, nil
}
func (p *richInteractionPersona) StartTaskPlan(_ context.Context, _ string) error   { return nil }
func (p *richInteractionPersona) DismissTaskPlan(_ context.Context, _ string) error { return nil }

type v16RecordingMessenger struct {
	mu           sync.Mutex
	repliedCards []map[string]any
	patchedCards map[string][]map[string]any
	replyCounter int
}

func (m *v16RecordingMessenger) SendCard(_ context.Context, _ string, _ map[string]any) (string, error) {
	return "om_s", nil
}
func (m *v16RecordingMessenger) ReplyCard(_ context.Context, _ string, card map[string]any, _ bool) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.replyCounter++
	m.repliedCards = append(m.repliedCards, card)
	if m.replyCounter == 1 {
		return "om_prog_card", nil
	}
	return "om_approval_card", nil
}
func (m *v16RecordingMessenger) SendText(_ context.Context, _, _ string) (string, error) {
	return "om_t", nil
}
func (m *v16RecordingMessenger) PatchCard(_ context.Context, messageID string, card map[string]any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.patchedCards == nil {
		m.patchedCards = map[string][]map[string]any{}
	}
	m.patchedCards[messageID] = append(m.patchedCards[messageID], card)
	return nil
}

func TestAskUserRichCardPostDecisionTurnAndDetachedFallback(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.OwnerOpenID = "ou_owner"
	cfg.DefaultCWD = filepath.Join(tmp, "does-not-exist-dir")
	cfg.PollIntervalS = 0.03
	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	questionText := "已有同伴在跑，接下来怎么处理？"
	fp := &richInteractionPersona{
		interactions: []persona.Interaction{{
			ID:        "ix_live_1",
			SessionID: "sess_ix",
			Kind:      "question",
			Questions: []map[string]any{{
				"header":   "任务防撞车",
				"question": questionText,
				"body":     "已核实另一路正在分支上推进，建议等待避免冲突。",
				"options": []any{
					map[string]any{"label": "暂不重复开工（推荐）", "description": "等现有任务跑完"},
					map[string]any{"label": "接管重做", "description": "新开工作树推进"},
				},
			}},
		}},
	}
	bot := &v16RecordingMessenger{}
	eng := NewEngine(cfg, st, fp, bot, nil)
	t.Cleanup(func() { _ = eng.Drain(2 * time.Second) })

	tid, err := eng.HandleMessage(t.Context(), InboundMessage{
		MessageID: "om_u1", ChatID: "oc_dm", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "建单并处理这个",
	})
	if err != nil || tid == "" {
		t.Fatalf("dispatch failed: %v", err)
	}

	// Wait for ApprovalCard to be sent
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		bot.mu.Lock()
		n := len(bot.repliedCards)
		bot.mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	bot.mu.Lock()
	if len(bot.repliedCards) < 2 {
		bot.mu.Unlock()
		t.Fatalf("expected approval card to be sent, got %d replied cards", len(bot.repliedCards))
	}
	approvalJSON, _ := json.Marshal(bot.repliedCards[1])
	bot.mu.Unlock()
	if !strings.Contains(string(approvalJSON), "任务防撞车") ||
		!strings.Contains(string(approvalJSON), "已核实另一路正在分支上推进") ||
		!strings.Contains(string(approvalJSON), "等现有任务跑完") {
		t.Fatalf("expected rich header, body, and option description in ApprovalCard, got: %s", string(approvalJSON))
	}

	// Verify non-existent CWD was omitted from prompt
	fp.mu.Lock()
	gotPrompt := fp.lastPrompt
	fp.mu.Unlock()
	if strings.Contains(gotPrompt, "does-not-exist-dir") {
		t.Fatalf("expected non-existent CWD omitted from prompt, got: %q", gotPrompt)
	}

	// Simulate user tapping button on Lark Card 2.0
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID:      "ev_click_1",
		SenderOpenID: "ou_owner",
		MessageID:    "om_approval_card",
		ChatID:       "oc_dm",
		Kind:         "answer",
		QuestionID:   "ix_live_1",
		Label:        "暂不重复开工（推荐）",
	}); err != nil {
		t.Fatalf("HandleCardAction failed: %v", err)
	}

	// Wait for post-decision turn to complete
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if rec, ok := st.GetTask(tid); ok && rec.Status == "done" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	rec, _ := st.GetTask(tid)
	if rec.Status != "done" || !strings.Contains(rec.LastSummary, "已按你的选择收尾") {
		t.Fatalf("expected bridge to wait for post-decision turn instead of exiting early, got status=%q summary=%q", rec.Status, rec.LastSummary)
	}
	// Verify exact question key sent to ResolveInteraction
	fp.mu.Lock()
	answers, _ := fp.resolved["ix_live_1"]["answers"].(map[string]string)
	fp.mu.Unlock()
	if answers[questionText] != "暂不重复开工（推荐）" {
		t.Fatalf("expected exact question key in ResolveInteraction answers, got: %#v", answers)
	}
	// Verify ApprovalCard was patched with green confirmation
	bot.mu.Lock()
	patchedApproval := bot.patchedCards["om_approval_card"]
	repliedCount := len(bot.repliedCards)
	bot.mu.Unlock()
	if len(patchedApproval) == 0 {
		t.Fatalf("expected ApprovalCard to be patched with confirmed state after click")
	}
	// Verify bottom completion card was posted because this thread had intermediate approval cards
	if repliedCount < 3 {
		t.Fatalf("expected bottom completion ReplyCard after interaction (progress + approval + bottom done), got %d replies", repliedCount)
	}

	// Detached fallback test (simulating click after bridge restart when pendingQ is empty)
	fp.mu.Lock()
	fp.interactions = []persona.Interaction{{
		ID: "ix_detached", SessionID: "sess_old", Kind: "question",
		Questions: []map[string]any{{"question": "是否继续？"}},
	}}
	fp.mu.Unlock()
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_click_detached", SenderOpenID: "ou_owner", MessageID: "om_old_card",
		Kind: "answer", QuestionID: "ix_detached", Label: "继续",
	}); err != nil {
		t.Fatalf("detached HandleCardAction failed: %v", err)
	}
	fp.mu.Lock()
	detAns, _ := fp.resolved["ix_detached"]["answers"].(map[string]string)
	fp.mu.Unlock()
	if detAns["是否继续？"] != "继续" {
		t.Fatalf("expected detached click to resolve Persona interaction directly, got: %#v", detAns)
	}
}

type interruptiblePersona struct {
	v16PersonaStub
	mu           sync.Mutex
	interrupted  []string
	holdGate     chan struct{}
	sendMessages []string
}

func (p *interruptiblePersona) StartConversation(_ context.Context, prompt, _ string) (string, string, error) {
	p.mu.Lock()
	p.lastPrompt = prompt
	p.mu.Unlock()
	return "m1", "sess_stop", nil
}
func (p *interruptiblePersona) SendMessage(_ context.Context, _, _, text, _ string) error {
	p.mu.Lock()
	p.sendMessages = append(p.sendMessages, text)
	p.mu.Unlock()
	return nil
}
func (p *interruptiblePersona) ListSessions(_ context.Context, _ int) ([]persona.SessionSummary, error) {
	select {
	case <-p.holdGate:
		return []persona.SessionSummary{{MachineID: "m1", SessionID: "sess_stop", Status: "done"}}, nil
	default:
		return []persona.SessionSummary{{MachineID: "m1", SessionID: "sess_stop", Status: "working"}}, nil
	}
}
func (p *interruptiblePersona) InterruptSession(_ context.Context, mid, sid string) error {
	p.mu.Lock()
	p.interrupted = append(p.interrupted, mid+"/"+sid)
	p.mu.Unlock()
	return nil
}

func TestStopInterruptsPersonaAndThreadReplySkipsRedundantRootQuote(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.OwnerOpenID = "ou_owner"
	cfg.PollIntervalS = 0.03
	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	fp := &interruptiblePersona{holdGate: make(chan struct{})}
	bot := &v16MediaMessenger{expandedText: "SHOULD_NOT_REEXPAND_THREAD_ROOT"}
	eng := NewEngine(cfg, st, fp, bot, nil)

	// 1. Start a long-running task
	tid1, err := eng.HandleMessage(t.Context(), InboundMessage{
		MessageID: "om_root_1", ChatID: "oc_dm", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "跑一个长任务",
	})
	if err != nil || tid1 == "" {
		t.Fatalf("start task1 failed: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if r, ok := st.GetTask(tid1); ok && r.Status == "running" && r.PersonaSessionID == "sess_stop" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// 2. Reply inside the SAME thread (reply_to == root_id): must NOT re-expand root_id AND must stay queued cleanly
	tid2, err := eng.HandleMessage(t.Context(), InboundMessage{
		MessageID: "om_follow_2", RootMessageID: "om_root_1", ReplyToMessageID: "om_root_1",
		ChatID: "oc_dm", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "追问一句",
	})
	if err != nil || tid2 == "" {
		t.Fatalf("follow-up task2 failed: %v", err)
	}
	bot.mu.Lock()
	expandCalls := bot.expandCalls
	bot.mu.Unlock()
	if expandCalls != 0 {
		t.Fatalf("expected thread-root continuation to skip redundant ExpandMessage, got %d calls", expandCalls)
	}

	// 3. Stop queued tid2 FIRST: must NOT interrupt running tid1's Persona session!
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_stop_q", SenderOpenID: "ou_owner", Kind: "stop", TaskID: tid2,
	}); err != nil {
		t.Fatalf("stop queued task2 failed: %v", err)
	}
	fp.mu.Lock()
	intAfterQueuedStop := len(fp.interrupted)
	fp.mu.Unlock()
	if intAfterQueuedStop != 0 {
		t.Fatalf("stopping queued task must not interrupt active session ahead of it, got %d interrupts", intAfterQueuedStop)
	}

	// 4. Stop actively running tid1: MUST call InterruptSession on Persona Hub!
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_stop_run", SenderOpenID: "ou_owner", Kind: "stop", TaskID: tid1,
	}); err != nil {
		t.Fatalf("stop running task1 failed: %v", err)
	}
	close(fp.holdGate)
	time.Sleep(100 * time.Millisecond)

	fp.mu.Lock()
	gotInt := append([]string(nil), fp.interrupted...)
	gotSends := append([]string(nil), fp.sendMessages...)
	fp.mu.Unlock()
	if len(gotInt) != 1 || gotInt[0] != "m1/sess_stop" {
		t.Fatalf("expected InterruptSession(m1, sess_stop), got: %v", gotInt)
	}
	if len(gotSends) != 0 {
		t.Fatalf("expected stopped queued task2 never to call SendMessage after tid1 unlocked, got: %v", gotSends)
	}
}
