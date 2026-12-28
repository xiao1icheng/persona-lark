// Author: xiaolicheng
package bridge

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/standalone"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

type handoffMockPersona struct {
	mu           sync.Mutex
	startCount   int
	prompts      []string
	failFirst    bool
	alwaysOffline bool
}

func (m *handoffMockPersona) StartConversation(_ context.Context, prompt, _ string) (string, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.alwaysOffline {
		return "", "", errors.New("dial tcp 127.0.0.1:18660: connect: connection refused")
	}
	m.startCount++
	m.prompts = append(m.prompts, prompt)
	return "m1", "sess-" + string(rune('0'+m.startCount)), nil
}

func (m *handoffMockPersona) SendMessage(_ context.Context, _, _, _, _ string) error { return nil }

func (m *handoffMockPersona) GetItems(_ context.Context, _, sid string, _ int) (*persona.ItemsResponse, error) {
	if m.failFirst && sid == "sess-1" {
		return &persona.ItemsResponse{
			ToSeq: 1,
			Items: []persona.Item{{ID: "i1", Seq: 1, Role: "assistant", Kind: "text", Text: "HTTP 429 rate limit exceeded: quota exhausted"}},
		}, nil
	}
	return &persona.ItemsResponse{
		ToSeq: 2,
		Items: []persona.Item{{ID: "i2", Seq: 2, Role: "assistant", Kind: "text", Text: "备用引擎已完成剩余代码与验证！"}},
	}, nil
}

func (m *handoffMockPersona) GetLatestTurnItems(ctx context.Context, mid, sid string) (*persona.ItemsResponse, error) {
	return m.GetItems(ctx, mid, sid, 0)
}

func (m *handoffMockPersona) ListSessions(_ context.Context, _ int) ([]persona.SessionSummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []persona.SessionSummary
	if m.startCount >= 1 {
		st := "done"
		if m.failFirst {
			st = "error"
		}
		out = append(out, persona.SessionSummary{SessionID: "sess-1", Status: st})
	}
	if m.startCount >= 2 {
		out = append(out, persona.SessionSummary{SessionID: "sess-2", Status: "done"})
	}
	return out, nil
}
func (m *handoffMockPersona) ListInteractions(_ context.Context) ([]persona.Interaction, error) { return nil, nil }
func (m *handoffMockPersona) ResolveInteraction(_ context.Context, _ string, _ map[string]any) error { return nil }
func (m *handoffMockPersona) ListTaskPlans(_ context.Context, _ string) ([]persona.TaskPlan, error) { return nil, nil }
func (m *handoffMockPersona) StartTaskPlan(_ context.Context, _ string) error { return nil }
func (m *handoffMockPersona) DismissTaskPlan(_ context.Context, _ string) error { return nil }

type stubStandalone struct {
	calls int
	last  standalone.RunRequest
}

func (s *stubStandalone) Run(_ context.Context, req standalone.RunRequest, onChunk func(string), _ func(string)) (standalone.RunResult, error) {
	s.calls++
	s.last = req
	if onChunk != nil {
		onChunk("独立轻量引擎实时流输出")
	}
	return standalone.RunResult{
		ProviderUsed: "codex",
		AccountUsed:  "codex-second",
		Output:       "独立轻量引擎已完成排查结论。",
		DurationMS:   42,
	}, nil
}

// The worker can still be writing its audit after the task is marked done.
func drainHandoffEngine(t *testing.T, eng *Engine) {
	t.Helper()
	if err := eng.Drain(3 * time.Second); err != nil {
		t.Error(err)
	}
}

func TestMidFlightQuotaAutoHandoffToAlternateRole(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.OwnerOpenID = "ou_owner_test"
	cfg.PollIntervalS = 0.05
	cfg.Execution.AutoHandoff = true
	cfg.Execution.MaxHandoffs = 2

	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	mp := &handoffMockPersona{failFirst: true}
	bot := &verifyingMockBot{remoteID: "om_card_1", verifyExist: true}
	eng := NewEngine(cfg, st, mp, bot, bot)
	defer drainHandoffEngine(t, eng)

	tid, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID:      "ev_ho_1",
		MessageID:    "om_req_1",
		ChatID:       "oc_chat_1",
		ChatType:     "p2p",
		MsgType:      "text",
		SenderOpenID: "ou_owner_test",
		Text:         "/dev 帮我修复订单对账接口",
	})
	if err != nil || tid == "" {
		t.Fatalf("HandleMessage failed: tid=%q err=%v", tid, err)
	}

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if rec, ok := st.GetTask(tid); ok && rec.Status == "done" {
			if rec.HandoffCount != 1 {
				t.Fatalf("expected HandoffCount=1, got %d", rec.HandoffCount)
			}
			if !strings.Contains(rec.LastSummary, "备用引擎已完成") {
				t.Fatalf("expected continuation summary, got %q", rec.LastSummary)
			}
			mp.mu.Lock()
			if len(mp.prompts) != 2 || !strings.Contains(mp.prompts[1], "跨引擎原地续办交接包") {
				t.Fatalf("expected structured handoff packet on second turn, got %+v", mp.prompts)
			}
			mp.mu.Unlock()
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
	rec, _ := st.GetTask(tid)
	t.Fatalf("task did not finish via auto-handoff: %+v", rec)
}

func TestAutoFallbackToStandaloneWhenPersonaOffline(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.OwnerOpenID = "ou_owner_test"
	cfg.PollIntervalS = 0.05
	cfg.Execution.Mode = "auto_fallback"

	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	mp := &handoffMockPersona{alwaysOffline: true}
	sa := &stubStandalone{}
	bot := &verifyingMockBot{remoteID: "om_sa_1", verifyExist: true}
	eng := NewEngine(cfg, st, mp, bot, bot)
	defer drainHandoffEngine(t, eng)
	eng.SetStandaloneRunner(sa)

	tid, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID:      "ev_sa_1",
		MessageID:    "om_req_sa1",
		ChatID:       "oc_chat_1",
		ChatType:     "p2p",
		MsgType:      "text",
		SenderOpenID: "ou_owner_test",
		Text:         "帮我总结一下当前服务状态",
	})
	if err != nil || tid == "" {
		t.Fatalf("HandleMessage failed: tid=%q err=%v", tid, err)
	}

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if rec, ok := st.GetTask(tid); ok && rec.Status == "done" {
			if sa.calls != 1 || !sa.last.ReadOnly {
				t.Fatalf("expected 1 read-only standalone fallback call, got calls=%d readOnly=%v", sa.calls, sa.last.ReadOnly)
			}
			if !strings.Contains(sa.last.Prompt, "安全栅门与工程红线") || !strings.Contains(sa.last.Prompt, "严格只读") {
				t.Fatalf("expected standalone safety guardrails injected, got: %q", sa.last.Prompt)
			}
			if !strings.HasPrefix(rec.EngineUsed, "standalone/codex") {
				t.Fatalf("expected standalone engine tag, got %q", rec.EngineUsed)
			}
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
	rec, _ := st.GetTask(tid)
	t.Fatalf("task did not finish via standalone fallback: %+v", rec)
}

func TestIsRecoverableQuotaOrProviderErrorAvoidsFalsePositive(t *testing.T) {
	longNormal := strings.Repeat("这是一段正常的业务接口分析文档，", 40) + "其中提到如何处理 HTTP 429 限流重试策略。"
	if ok, _ := IsRecoverableQuotaOrProviderError("done", longNormal, nil); ok {
		t.Fatalf("long normal answer mentioning 429 must NOT trigger false handoff")
	}
	if ok, reason := IsRecoverableQuotaOrProviderError("error", "429 rate limit exceeded", nil); !ok || reason == "" {
		t.Fatalf("real 429 error must trigger handoff")
	}
}

func TestPureStandaloneZeroPersonaWriteApprovalGate(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.OwnerOpenID = "ou_owner_test"
	cfg.PollIntervalS = 0.05
	cfg.Execution.Mode = "standalone"
	cfg.Execution.StandaloneAllowWrite = false

	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	sa := &stubStandalone{}
	bot := &verifyingMockBot{remoteID: "om_sa_wr", verifyExist: true}
	// Pass persona = nil to prove pure standalone mode never panics on askOwner!
	eng := NewEngine(cfg, st, nil, bot, bot)
	defer drainHandoffEngine(t, eng)
	eng.SetStandaloneRunner(sa)

	tid, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID:      "ev_sa_wr_1",
		MessageID:    "om_req_wr_1",
		ChatID:       "oc_chat_1",
		ChatType:     "p2p",
		MsgType:      "text",
		SenderOpenID: "ou_owner_test",
		Text:         "帮我修改支付回调逻辑",
	})
	if err != nil || tid == "" {
		t.Fatalf("HandleMessage failed: tid=%q err=%v", tid, err)
	}

	// Wait until approval card is waiting for owner decision (exceeding 150ms ticker to prove no premature auto-close!).
	var qid string
	waitDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitDeadline) {
		eng.mu.Lock()
		for id := range eng.pendingQ {
			qid = id
		}
		eng.mu.Unlock()
		if qid != "" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if qid == "" {
		t.Fatalf("expected standalone write approval card pending")
	}
	// Wait 250ms (> 150ms ticker) to verify zero-Persona askOwner neither panics nor prematurely closes!
	time.Sleep(250 * time.Millisecond)
	if err := eng.HandleCardAction(context.Background(), CardAction{
		Kind:         "answer",
		QuestionID:   qid,
		Label:        "允许当前工作区执行",
		SenderOpenID: "ou_owner_test",
	}); err != nil {
		t.Fatalf("HandleCardAction failed: %v", err)
	}

	doneDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(doneDeadline) {
		if rec, ok := st.GetTask(tid); ok && rec.Status == "done" {
			if sa.calls != 1 || sa.last.ReadOnly {
				t.Fatalf("expected workspace write unlocked after owner approval, calls=%d readOnly=%v", sa.calls, sa.last.ReadOnly)
			}
			if !strings.Contains(sa.last.Prompt, "安全栅门与工程红线") || !strings.Contains(sa.last.Prompt, "已获工作区读写确认") {
				t.Fatalf("expected standalone writable safety guardrails injected, got: %q", sa.last.Prompt)
			}
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	rec, _ := st.GetTask(tid)
	t.Fatalf("pure standalone write task did not complete after approval: %+v", rec)
}
