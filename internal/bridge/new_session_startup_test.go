// Author: xiaolicheng
package bridge

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/persona"
)

type coldStartPersonaStub struct {
	mu           sync.Mutex
	startedAt    time.Time
	clientMsgID  string
	coldDuration time.Duration // how long status remains "idle" with no assistant text after StartConversation
	workDuration time.Duration // how long status remains "working" before completing with finalText
	finalText    string
	instantDone  bool // completes immediately with status="done", GetItems empty, GetLatestTurnItems populated
	neverActive  bool // stays "idle" forever with no items/reply
	sawRunning   bool
	tasks        []persona.TaskSummary
}

func (p *coldStartPersonaStub) StartConversation(_ context.Context, _, clientMsgID string) (string, string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.startedAt = time.Now()
	p.clientMsgID = clientMsgID
	return "mac-cold", "sess-cold-1", nil
}

func (p *coldStartPersonaStub) SendMessage(_ context.Context, _, _, _, clientMsgID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clientMsgID = clientMsgID
	return nil
}

func (p *coldStartPersonaStub) phaseLocked() string {
	if p.instantDone {
		return "done"
	}
	if p.neverActive {
		return "idle"
	}
	elapsed := time.Since(p.startedAt)
	if elapsed < p.coldDuration {
		return "idle"
	}
	if elapsed < p.coldDuration+p.workDuration {
		p.sawRunning = true
		return "working"
	}
	return "done"
}

func (p *coldStartPersonaStub) GetItems(_ context.Context, _, _ string, afterSeq int) (*persona.ItemsResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.instantDone {
		// Simulate compacted history where GetItems returns nothing and GetLatestTurnItems must recover.
		return &persona.ItemsResponse{ToSeq: afterSeq}, nil
	}
	ph := p.phaseLocked()
	if ph == "idle" {
		if afterSeq >= 1 {
			return &persona.ItemsResponse{ToSeq: 1}, nil
		}
		return &persona.ItemsResponse{
			ToSeq: 1,
			Items: []persona.Item{{ID: "u1", Seq: 1, Role: "user", Kind: "text", ClientMsgID: p.clientMsgID, Text: "prompt"}},
		}, nil
	}
	if ph == "working" {
		if afterSeq >= 2 {
			return &persona.ItemsResponse{ToSeq: 2}, nil
		}
		return &persona.ItemsResponse{
			ToSeq: 2,
			Items: []persona.Item{{ID: "t2", Seq: 2, Role: "assistant", Kind: "tool_use", ToolName: "inspect", Summary: "检查三仓分支状态"}},
		}, nil
	}
	if afterSeq >= 3 {
		return &persona.ItemsResponse{ToSeq: 3}, nil
	}
	return &persona.ItemsResponse{
		ToSeq: 3,
		Items: []persona.Item{{ID: "a3", Seq: 3, Role: "assistant", Kind: "text", Text: p.finalText}},
	}, nil
}

func (p *coldStartPersonaStub) GetLatestTurnItems(_ context.Context, _, _ string) (*persona.ItemsResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ph := p.phaseLocked()
	if ph != "done" {
		return &persona.ItemsResponse{
			ToSeq: 1,
			Items: []persona.Item{{ID: "u1", Seq: 1, Role: "user", Kind: "text", ClientMsgID: p.clientMsgID, Text: "prompt"}},
		}, nil
	}
	return &persona.ItemsResponse{
		ToSeq: 3,
		Items: []persona.Item{
			{ID: "u1", Seq: 1, Role: "user", Kind: "text", ClientMsgID: p.clientMsgID, Text: "prompt"},
			{ID: "a3", Seq: 3, Role: "assistant", Kind: "text", Text: p.finalText},
		},
	}, nil
}

func (p *coldStartPersonaStub) ListSessions(_ context.Context, _ int) ([]persona.SessionSummary, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return []persona.SessionSummary{{
		MachineID: "mac-cold",
		SessionID: "sess-cold-1",
		Status:    p.phaseLocked(),
	}}, nil
}

func (p *coldStartPersonaStub) ListInteractions(_ context.Context) ([]persona.Interaction, error) {
	return nil, nil
}
func (p *coldStartPersonaStub) ResolveInteraction(_ context.Context, _ string, _ map[string]any) error {
	return nil
}
func (p *coldStartPersonaStub) ListTaskPlans(_ context.Context, _ string) ([]persona.TaskPlan, error) {
	return nil, nil
}
func (p *coldStartPersonaStub) StartTaskPlan(_ context.Context, _ string) error   { return nil }
func (p *coldStartPersonaStub) DismissTaskPlan(_ context.Context, _ string) error { return nil }
func (p *coldStartPersonaStub) ListTasks(_ context.Context) ([]persona.TaskSummary, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]persona.TaskSummary(nil), p.tasks...), nil
}

// TestNewSessionColdStartPast4SecondsDoesNotPrematurelyComplete reproduces the DPSG-1157 incident
// where a freshly started session stays "idle" past 4s while booting and used to exit early with
// a fabricated "任务已完成。" summary before the real response arrived.
func TestNewSessionColdStartPast4SecondsDoesNotPrematurelyComplete(t *testing.T) {
	stub := &coldStartPersonaStub{
		coldDuration: 4300 * time.Millisecond, // strictly > legacy 4s cliff
		workDuration: 300 * time.Millisecond,
		finalText:    "老大，先给结论：可以推进编码至开发完成，三仓状态已核清。",
	}
	eng, st, _, _ := newTestEngine(t, &fakePersona{}, false)
	eng.persona = stub

	tid, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID:       "ev_cold_1",
		MessageID:     "om_cold_1",
		RootMessageID: "om_cold_1",
		ChatID:        "oc_owner",
		ChatType:      "p2p",
		SenderOpenID:  "owner_001",
		Text:          "排查 DPSG-1157 是否可以继续推进开发",
	})
	if err != nil || tid == "" {
		t.Fatalf("HandleMessage failed: tid=%q err=%v", tid, err)
	}

	// At 4.15s (past legacy 4s heuristic, still in cold-start idle), task MUST still be running!
	time.Sleep(4150 * time.Millisecond)
	midRec, ok := st.GetTask(tid)
	if !ok {
		t.Fatalf("task %s missing from store", tid)
	}
	if midRec.Status != "running" {
		t.Fatalf("cold-starting session prematurely exited at 4.15s: status=%q summary=%q", midRec.Status, midRec.LastSummary)
	}

	if err := eng.Drain(4 * time.Second); err != nil {
		t.Fatalf("Drain failed: %v", err)
	}
	finalRec, ok := st.GetTask(tid)
	if !ok || finalRec.Status != "done" {
		t.Fatalf("expected final status=done, got ok=%v rec=%+v", ok, finalRec)
	}
	if finalRec.LastSummary != stub.finalText {
		t.Fatalf("expected real assistant reply %q, got %q", stub.finalText, finalRec.LastSummary)
	}
}

// TestNewSessionFastCompactedReplyCompletesImmediately verifies that fast compacted responses
// still finish immediately via GetLatestTurnItems recovery without waiting for startup grace.
func TestNewSessionFastCompactedReplyCompletesImmediately(t *testing.T) {
	stub := &coldStartPersonaStub{
		instantDone: true,
		finalText:   "秒级压缩回复已核验完成",
	}
	eng, st, _, _ := newTestEngine(t, &fakePersona{}, false)
	eng.persona = stub
	eng.newSessionStartupGrace = 30 * time.Second

	start := time.Now()
	tid, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID:       "ev_fast_1",
		MessageID:     "om_fast_1",
		RootMessageID: "om_fast_1",
		ChatID:        "oc_owner",
		ChatType:      "p2p",
		SenderOpenID:  "owner_001",
		Text:          "快速查状态",
	})
	if err != nil || tid == "" {
		t.Fatalf("HandleMessage failed: tid=%q err=%v", tid, err)
	}
	if err := eng.Drain(2 * time.Second); err != nil {
		t.Fatalf("fast compacted reply should not block on startup grace: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("expected immediate completion (<1.5s), took %v", elapsed)
	}
	rec, _ := st.GetTask(tid)
	if rec.Status != "done" || rec.LastSummary != stub.finalText {
		t.Fatalf("unexpected task result: %+v", rec)
	}
}

// TestNewSessionSilentDeadFallbackHonorsStartupGrace verifies that a genuinely dead session
// emitting neither working status nor text still terminates cleanly after startup grace.
func TestNewSessionSilentDeadFallbackHonorsStartupGrace(t *testing.T) {
	stub := &coldStartPersonaStub{neverActive: true}
	eng, st, _, _ := newTestEngine(t, &fakePersona{}, false)
	eng.persona = stub
	eng.newSessionStartupGrace = 250 * time.Millisecond

	tid, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID:       "ev_dead_1",
		MessageID:     "om_dead_1",
		RootMessageID: "om_dead_1",
		ChatID:        "oc_owner",
		ChatType:      "p2p",
		SenderOpenID:  "owner_001",
		Text:          "静默会话兜底验证",
	})
	if err != nil || tid == "" {
		t.Fatalf("HandleMessage failed: tid=%q err=%v", tid, err)
	}
	if err := eng.Drain(2 * time.Second); err != nil {
		t.Fatalf("dead session should finish after startup grace: %v", err)
	}
	rec, _ := st.GetTask(tid)
	if rec.Status != "done" || rec.LastSummary != "任务已完成。" {
		t.Fatalf("unexpected fallback result: %+v", rec)
	}
}

// TestQueueBoardCardIncludesLivePersonaBackgroundTasks verifies /queue Lark card surfaces active
// Persona async tasks while ignoring external-wait reminders.
func TestQueueBoardCardIncludesLivePersonaBackgroundTasks(t *testing.T) {
	stub := &coldStartPersonaStub{
		tasks: []persona.TaskSummary{
			{
				ID:      "todo_1",
				Title:   "DPSG-1181 双红队复审",
				Phase:   "working",
				Working: &persona.TaskWorking{Reason: "running"},
				RolePipeline: &persona.TaskRolePipeline{
					State:          "running",
					EffectiveState: "running",
					Current:        1,
					Total:          2,
					Stages: []persona.TaskPipelineStage{
						{ID: "s1", Done: true},
						{ID: "s2", Role: "@review1", Runtime: "agy", Current: true},
					},
				},
			},
			{
				ID:      "todo_secret",
				Title:   "核查密钥 sk-1234567890abcdefghijklmnop",
				Phase:   "working",
				Working: &persona.TaskWorking{Reason: "reviewing"},
			},
			{
				ID:          "todo_queued_swap",
				Title:       "DPSG-1301 Day 1 隔离库核验",
				Phase:       "queued",
				QueueReason: "交换区已用 10.8 GiB（上限 10.2 GiB）",
			},
			{
				ID:    "todo_ext",
				Title: "等同事回复",
				Phase: "waiting",
				Wait:  &persona.TaskWait{Kind: "external"},
			},
		},
	}
	eng, _, _, _ := newTestEngine(t, &fakePersona{}, false)
	eng.persona = stub

	card := eng.buildQueueBoardCard()
	raw, _ := json.Marshal(card)
	body := string(raw)
	if !strings.Contains(body, "Persona 后台 `2`") || !strings.Contains(body, "DPSG-1181 双红队复审") {
		t.Fatalf("queue board card missing live Persona background task: %s", body)
	}
	if !strings.Contains(body, "Persona 准入排队 `1`") || !strings.Contains(body, "DPSG-1301 Day 1 隔离库核验") || !strings.Contains(body, "10.8 GiB") {
		t.Fatalf("queue board card missing Persona queued task or reason: %s", body)
	}
	if strings.Contains(body, "sk-1234567890abcdefghijklmnop") {
		t.Fatalf("secret leaked unredacted into queue board card: %s", body)
	}
	if strings.Contains(body, "等同事回复") {
		t.Fatalf("external-wait task must NOT appear as active in queue board card: %s", body)
	}
}
