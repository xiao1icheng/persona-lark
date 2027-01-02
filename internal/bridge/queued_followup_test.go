// Author: xiaolicheng
package bridge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/prompts"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

type queuedSessionPersona struct {
	mu           sync.Mutex
	status       string
	activity     string
	queuedOnSend bool
	sentClientID string
	sentText     string
	items        []persona.Item
	latestTurn   []persona.Item
	pollCount    int
	onPoll       func(poll int, p *queuedSessionPersona)
	startPrompts []string
	sendCalls    int
	latestSeq    int
}

func (p *queuedSessionPersona) StartConversation(_ context.Context, prompt, clientMsgID string) (string, string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.startPrompts = append(p.startPrompts, prompt)
	p.sentClientID = clientMsgID
	p.status = "done"
	return "mac-1", "sess-busy-1", nil
}

func (p *queuedSessionPersona) SendMessage(ctx context.Context, mid, sid, text, clientMsgID string) error {
	_, err := p.SendMessageWithReceipt(ctx, mid, sid, text, clientMsgID)
	return err
}

func (p *queuedSessionPersona) SendMessageWithReceipt(_ context.Context, _, _, text, clientMsgID string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sendCalls++
	p.sentClientID = clientMsgID
	p.sentText = text
	return p.queuedOnSend, nil
}

func (p *queuedSessionPersona) GetItems(_ context.Context, _, _ string, afterSeq int) (*persona.ItemsResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pollCount++
	if p.onPoll != nil {
		p.onPoll(p.pollCount, p)
	}
	var out []persona.Item
	maxSeq := p.latestSeq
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

func (p *queuedSessionPersona) GetLatestTurnItems(_ context.Context, _, _ string) (*persona.ItemsResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	maxSeq := p.latestSeq
	for _, it := range p.latestTurn {
		if it.Seq > maxSeq {
			maxSeq = it.Seq
		}
	}
	return &persona.ItemsResponse{ToSeq: maxSeq, Items: append([]persona.Item(nil), p.latestTurn...)}, nil
}

func (p *queuedSessionPersona) ListSessions(_ context.Context, _ int) ([]persona.SessionSummary, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return []persona.SessionSummary{{
		SessionID:       "sess-busy-1",
		MachineID:       "mac-1",
		Status:          p.status,
		ActivitySummary: p.activity,
	}}, nil
}

func (p *queuedSessionPersona) ListInteractions(_ context.Context) ([]persona.Interaction, error) {
	return nil, nil
}
func (p *queuedSessionPersona) ResolveInteraction(_ context.Context, _ string, _ map[string]any) error {
	return nil
}
func (p *queuedSessionPersona) ListTaskPlans(_ context.Context, _ string) ([]persona.TaskPlan, error) {
	return nil, nil
}
func (p *queuedSessionPersona) StartTaskPlan(_ context.Context, _ string) error   { return nil }
func (p *queuedSessionPersona) DismissTaskPlan(_ context.Context, _ string) error { return nil }

type queuedRecordingMessenger struct {
	mu          sync.Mutex
	patchedJSON []string
	repliedJSON []string
}

func (m *queuedRecordingMessenger) SendCard(_ context.Context, _ string, card map[string]any) (string, error) {
	b, _ := json.Marshal(card)
	m.mu.Lock()
	m.repliedJSON = append(m.repliedJSON, string(b))
	m.mu.Unlock()
	return "om_sent", nil
}
func (m *queuedRecordingMessenger) ReplyCard(_ context.Context, _ string, card map[string]any, _ bool) (string, error) {
	b, _ := json.Marshal(card)
	m.mu.Lock()
	m.repliedJSON = append(m.repliedJSON, string(b))
	m.mu.Unlock()
	return "om_reply", nil
}
func (m *queuedRecordingMessenger) SendText(_ context.Context, _, _ string) (string, error) {
	return "om_txt", nil
}
func (m *queuedRecordingMessenger) PatchCard(_ context.Context, _ string, card map[string]any) error {
	b, _ := json.Marshal(card)
	m.mu.Lock()
	m.patchedJSON = append(m.patchedJSON, string(b))
	m.mu.Unlock()
	return nil
}

func TestMainBrainDispatcherPolicyEmbeddedInMainPrompt(t *testing.T) {
	eng, _, _, _ := newTestEngine(t, &fakePersona{finalText: "ok"}, false)
	mainPrompt := eng.buildInitialPromptForRole("/workspace/demo-projects", "请查看我刚发来的飞书附件/合并转发内容并协助分析", "main")
	if !strings.Contains(mainPrompt, prompts.MainBrainDispatcherPolicy) {
		t.Fatalf("main initial prompt missing MainBrainDispatcherPolicy:\n%s", mainPrompt)
	}
	for _, want := range []string{"必须调用 ask_user 弹出交互选择卡", "ask_user", "待拍板必弹选择卡铁律", "file does not exist", "wait: false"} {
		if !strings.Contains(mainPrompt, want) {
			t.Fatalf("main initial prompt missing mandatory ask_user clause %q:\n%s", want, mainPrompt)
		}
	}
	fastPrompt := eng.buildInitialPromptForRole("/workspace/demo-projects", "查一下状态", "fast")
	if strings.Contains(fastPrompt, prompts.MainBrainDispatcherPolicy) {
		t.Fatalf("non-main role prompt should not embed MainBrainDispatcherPolicy")
	}
}

func TestPersonaClientSendMessageWithReceiptParsesQueued(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "sess-queued") {
			_, _ = w.Write([]byte(`{"queued":true,"queued_durable":true}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	pc, err := persona.NewClient(srv.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	queued, err := pc.SendMessageWithReceipt(context.Background(), "mac-1", "sess-queued", "hi", "cid-1")
	if err != nil || !queued {
		t.Fatalf("expected queued=true, got queued=%v err=%v", queued, err)
	}
	queued2, err := pc.SendMessageWithReceipt(context.Background(), "mac-1", "sess-idle", "hi", "cid-2")
	if err != nil || queued2 {
		t.Fatalf("expected queued=false, got queued=%v err=%v", queued2, err)
	}
}

func TestQueuedFollowUpDoesNotLeakOldTurnToolOrReply(t *testing.T) {
	qp := &queuedSessionPersona{
		status:       "working",
		activity:     "在调用 call_mcp_tool",
		queuedOnSend: true,
		latestSeq:    10,
		latestTurn: []persona.Item{
			{ID: "u-old", Seq: 9, Role: "user", Kind: "text", ClientMsgID: "old-cid", Text: "旧问题"},
			{ID: "a-old", Seq: 10, Role: "assistant", Kind: "text", Text: "旧回复（绝不能串台）"},
		},
	}
	qp.onPoll = func(poll int, p *queuedSessionPersona) {
		switch poll {
		case 1:
			// Old turn emits tool_use + internal supervision text while new message is still queued.
			p.items = append(p.items,
				persona.Item{ID: "t-old", Seq: 11, Role: "assistant", Kind: "tool_use", ToolName: "call_mcp_tool", Summary: "在调用 call_mcp_tool"},
				persona.Item{ID: "a-old-2", Seq: 12, Role: "assistant", Kind: "text", Text: "飞书桥接 R3 返工已启动（旧回合内部回报）"},
			)
		case 2:
			// Old turn ends -> brief idle before queue drains! Bridge MUST NOT exit early here.
			p.status = "idle"
			p.activity = ""
		case 3:
			// Queue drains -> our queued follow-up starts!
			p.status = "working"
			p.items = append(p.items,
				persona.Item{ID: "u-new", Seq: 13, Role: "user", Kind: "text", ClientMsgID: p.sentClientID, Text: p.sentText},
				persona.Item{ID: "a-new", Seq: 14, Role: "assistant", Kind: "text", Text: "预计 20 分钟内处理完。"},
			)
			p.latestTurn = []persona.Item{
				{ID: "u-new", Seq: 13, Role: "user", Kind: "text", ClientMsgID: p.sentClientID, Text: p.sentText},
				{ID: "a-new", Seq: 14, Role: "assistant", Kind: "text", Text: "预计 20 分钟内处理完。"},
			}
		case 4:
			p.status = "done"
		}
	}

	eng, st, _, _ := newTestEngine(t, &fakePersona{finalText: "unused"}, false)
	recMsg := &queuedRecordingMessenger{}
	eng.persona = qp
	eng.commandBot = recMsg
	eng.cfg.PollIntervalS = 0.05

	// Seed an existing done thread task bound to sess-busy-1.
	if err := st.UpsertTask(storeTaskForBusyTest("tsk_prev", "om_root_busy", "sess-busy-1")); err != nil {
		t.Fatal(err)
	}

	eng.HandleMessage(context.Background(), InboundMessage{
		EventID:          "ev_busy_1",
		MessageID:        "om_followup_1",
		RootMessageID:    "om_root_busy",
		ReplyToMessageID: "om_root_busy",
		ChatID:           "oc_chat_1",
		ChatType:         "p2p",
		MsgType:          "text",
		SenderOpenID:     "owner_001",
		Text:             "给我一个预计时间 什么时候能处理完",
	})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, rec := range st.ListTasks(20) {
			if rec.TaskID != "tsk_prev" && rec.Status == "done" {
				if rec.LastSummary != "预计 20 分钟内处理完。" {
					t.Fatalf("expected new turn reply, got %q (possible crosstalk!)", rec.LastSummary)
				}
				recMsg.mu.Lock()
				patches := strings.Join(recMsg.patchedJSON, "\n")
				recMsg.mu.Unlock()
				if strings.Contains(patches, "在调用 call_mcp_tool") {
					t.Fatalf("old turn tool_use leaked into queued follow-up card:\n%s", patches)
				}
				if strings.Contains(patches, "旧回合内部回报") {
					t.Fatalf("old turn assistant text leaked into queued follow-up card:\n%s", patches)
				}
				if !strings.Contains(patches, "主脑原会话正忙") {
					t.Fatalf("expected honest queued status notice in card patches:\n%s", patches)
				}
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for queued follow-up task to complete")
}

func TestQueuedFollowUpFastTurnBetweenPollsRecoversViaLatestTurn(t *testing.T) {
	qp := &queuedSessionPersona{
		status:       "working",
		queuedOnSend: true,
		latestSeq:    20,
		latestTurn: []persona.Item{
			{ID: "u-old", Seq: 19, Role: "user", Kind: "text", ClientMsgID: "old", Text: "old"},
			{ID: "a-old", Seq: 20, Role: "assistant", Kind: "text", Text: "old reply"},
		},
	}
	qp.onPoll = func(poll int, p *queuedSessionPersona) {
		if poll == 2 {
			// Simulate compacted history where GetItems returns nothing, but latestTurn already finished our prompt.
			p.status = "done"
			p.latestTurn = []persona.Item{
				{ID: "u-fast", Seq: 1, Role: "user", Kind: "text", ClientMsgID: p.sentClientID, Text: p.sentText},
				{ID: "a-fast", Seq: 2, Role: "assistant", Kind: "text", Text: "快速完成回复"},
			}
		}
	}

	eng, st, _, _ := newTestEngine(t, &fakePersona{finalText: "unused"}, false)
	eng.persona = qp
	eng.cfg.PollIntervalS = 0.05
	if err := st.UpsertTask(storeTaskForBusyTest("tsk_prev_fast", "om_root_fast", "sess-busy-1")); err != nil {
		t.Fatal(err)
	}

	eng.HandleMessage(context.Background(), InboundMessage{
		EventID:          "ev_fast_1",
		MessageID:        "om_fast_1",
		RootMessageID:    "om_root_fast",
		ReplyToMessageID: "om_root_fast",
		ChatID:           "oc_chat_1",
		ChatType:         "p2p",
		MsgType:          "text",
		SenderOpenID:     "owner_001",
		Text:             "现在进度如何",
	})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, rec := range st.ListTasks(20) {
			if rec.TaskID != "tsk_prev_fast" && rec.Status == "done" {
				if rec.LastSummary != "快速完成回复" {
					t.Fatalf("expected fast-turn recovered reply, got %q", rec.LastSummary)
				}
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for fast-turn queued follow-up")
}

func TestIsMatchingUserItemRejectsSameTextFromDifferentClientMsgID(t *testing.T) {
	oldItem := persona.Item{Role: "user", Kind: "text", ClientMsgID: "pls-old111", Text: "进度"}
	if persona.IsMatchingUserItem(oldItem, "pls-new222", "进度") {
		t.Fatalf("identical prompt text from an older client_msg_id must not false-match")
	}
	if persona.HasMatchingUserTurn(&persona.ItemsResponse{Items: []persona.Item{oldItem}}, "pls-new222", "进度") {
		t.Fatalf("HasMatchingUserTurn must not false-match identical text with different client_msg_id")
	}
	// Legacy item without ClientMsgID still falls back cleanly to text matching.
	legacyItem := persona.Item{Role: "user", Kind: "text", Text: "进度"}
	if !persona.IsMatchingUserItem(legacyItem, "pls-new222", "进度") {
		t.Fatalf("expected text fallback match when item lacks client_msg_id")
	}
	newItem := persona.Item{Role: "user", Kind: "text", ClientMsgID: "pls-new222", Text: "进度"}
	if !persona.IsMatchingUserItem(newItem, "pls-new222", "进度") {
		t.Fatalf("expected exact client_msg_id match")
	}
}

func storeTaskForBusyTest(taskID, rootMsgID, sessionID string) store.TaskRecord {
	return store.TaskRecord{
		TaskID:           taskID,
		RootMessageID:    rootMsgID,
		ChatID:           "oc_chat_1",
		Role:             "main",
		PersonaMachineID: "mac-1",
		PersonaSessionID: sessionID,
		Status:           "done",
		LastSummary:      "历史答复",
		CreatedAt:        time.Now().Add(-time.Minute),
		UpdatedAt:        time.Now().Add(-time.Minute),
	}
}
