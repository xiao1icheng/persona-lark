// Package bridge tests for global Persona background approval forwarding, writeback,
// deduplication, restart persistence, permission grace period, needs_you routing,
// fallback caps/rotation, privacy routing, concurrency arbitration, and sanitized auditing.
// Author: xiaolicheng
package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/standalone"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

type globalApprovalPersona struct {
	mu            sync.Mutex
	interactions  []persona.Interaction
	ixErr         error
	plans         []persona.TaskPlan
	planErr       error
	plansByConv   map[string][]persona.TaskPlan
	planErrByConv map[string]error
	tasks         []persona.TaskSummary
	taskDetails   map[string]*persona.TaskDetail
	taskErr       error
	sessions      []persona.SessionSummary
	sessErr       error

	listPlanCalls     []string
	getTaskCalls      []string
	resolvedIx        map[string]map[string]any
	startedPlan       []string
	dismissed         []string
	sentMsgs          []string
	startConvErr      error
	startErr          error
	dismissErr        error
	resolveErr        error
	sendErr           error
	listPlanHook      func(sessionID string)
	listPlanAfterSnap func(sessionID string) // called AFTER copying snapshot so stale-snapshot races are genuinely exercised
	getTaskHook       func(taskID string)
	getTaskFn         func(ctx context.Context, taskID string) (*persona.TaskDetail, error)
	startConvFn       func(ctx context.Context, prompt, clientMsgID string) (string, string, error)
	startPlanHook     func(planID string)
	startPlanFn       func(ctx context.Context, planID string) error
	resolveIxHook     func(ixID string)
}

func newGlobalApprovalPersona() *globalApprovalPersona {
	return &globalApprovalPersona{
		taskDetails:   map[string]*persona.TaskDetail{},
		resolvedIx:    map[string]map[string]any{},
		planErrByConv: map[string]error{},
	}
}

func (p *globalApprovalPersona) StartConversation(ctx context.Context, prompt, clientMsgID string) (string, string, error) {
	p.mu.Lock()
	fn := p.startConvFn
	err := p.startConvErr
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, prompt, clientMsgID)
	}
	if err != nil {
		return "", "", err
	}
	return "mac_1", "ses_new", nil
}
func (p *globalApprovalPersona) SendMessage(_ context.Context, mid, sid, text, _ string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sendErr != nil {
		return p.sendErr
	}
	p.sentMsgs = append(p.sentMsgs, mid+"/"+sid+":"+text)
	return nil
}
func (p *globalApprovalPersona) GetItems(_ context.Context, _, _ string, _ int) (*persona.ItemsResponse, error) {
	return &persona.ItemsResponse{}, nil
}
func (p *globalApprovalPersona) GetLatestTurnItems(_ context.Context, _, _ string) (*persona.ItemsResponse, error) {
	return &persona.ItemsResponse{}, nil
}
func (p *globalApprovalPersona) ListAllSessions(ctx context.Context) ([]persona.SessionSummary, error) {
	return p.ListSessions(ctx, 0)
}
func (p *globalApprovalPersona) SendMessageDetailed(ctx context.Context, mid, sid, text, id string) (bool, error) {
	return false, p.SendMessage(ctx, mid, sid, text, id)
}

func (p *globalApprovalPersona) ListSessions(_ context.Context, _ int) ([]persona.SessionSummary, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sessErr != nil {
		return nil, p.sessErr
	}
	return append([]persona.SessionSummary(nil), p.sessions...), nil
}
func (p *globalApprovalPersona) ListInteractions(_ context.Context) ([]persona.Interaction, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ixErr != nil {
		return nil, p.ixErr
	}
	return append([]persona.Interaction(nil), p.interactions...), nil
}
func (p *globalApprovalPersona) ResolveInteraction(_ context.Context, ixID string, payload map[string]any) error {
	p.mu.Lock()
	hook := p.resolveIxHook
	p.mu.Unlock()
	if hook != nil {
		hook(ixID)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.resolveErr != nil {
		return p.resolveErr
	}
	p.resolvedIx[ixID] = payload
	kept := p.interactions[:0]
	for _, ix := range p.interactions {
		if ix.ID != ixID {
			kept = append(kept, ix)
		}
	}
	p.interactions = kept
	return nil
}
func (p *globalApprovalPersona) ListTaskPlans(_ context.Context, sessionID string) ([]persona.TaskPlan, error) {
	p.mu.Lock()
	hook := p.listPlanHook
	afterSnap := p.listPlanAfterSnap
	p.listPlanCalls = append(p.listPlanCalls, sessionID)
	p.mu.Unlock()

	if hook != nil {
		hook(sessionID)
	}

	p.mu.Lock()
	var snap []persona.TaskPlan
	var retErr error
	if err, ok := p.planErrByConv[sessionID]; ok && err != nil {
		retErr = err
	} else if p.planErr != nil {
		retErr = p.planErr
	} else if p.plansByConv != nil {
		snap = append([]persona.TaskPlan(nil), p.plansByConv[sessionID]...)
	} else {
		snap = append([]persona.TaskPlan(nil), p.plans...)
	}
	p.mu.Unlock()

	if afterSnap != nil {
		afterSnap(sessionID)
	}
	return snap, retErr
}
func (p *globalApprovalPersona) StartTaskPlan(ctx context.Context, planID string) error {
	p.mu.Lock()
	hook := p.startPlanHook
	fn := p.startPlanFn
	p.mu.Unlock()
	if hook != nil {
		hook(planID)
	}
	if fn != nil {
		return fn(ctx, planID)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.startErr != nil {
		return p.startErr
	}
	p.startedPlan = append(p.startedPlan, planID)
	for i := range p.plans {
		if p.plans[i].ResolvedID() == planID {
			p.plans[i].State = "started"
		}
	}
	for conv, list := range p.plansByConv {
		for i := range list {
			if list[i].ResolvedID() == planID {
				list[i].State = "started"
			}
		}
		p.plansByConv[conv] = list
	}
	return nil
}
func (p *globalApprovalPersona) DismissTaskPlan(_ context.Context, planID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dismissErr != nil {
		return p.dismissErr
	}
	p.dismissed = append(p.dismissed, planID)
	for i := range p.plans {
		if p.plans[i].ResolvedID() == planID {
			p.plans[i].State = "dismissed"
		}
	}
	for conv, list := range p.plansByConv {
		for i := range list {
			if list[i].ResolvedID() == planID {
				list[i].State = "dismissed"
			}
		}
		p.plansByConv[conv] = list
	}
	return nil
}
func (p *globalApprovalPersona) ListTasks(_ context.Context) ([]persona.TaskSummary, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.taskErr != nil {
		return nil, p.taskErr
	}
	return append([]persona.TaskSummary(nil), p.tasks...), nil
}
func (p *globalApprovalPersona) GetTask(ctx context.Context, taskID string) (*persona.TaskDetail, error) {
	p.mu.Lock()
	hook := p.getTaskHook
	fn := p.getTaskFn
	p.getTaskCalls = append(p.getTaskCalls, taskID)
	p.mu.Unlock()

	if hook != nil {
		hook(taskID)
	}
	if fn != nil {
		return fn(ctx, taskID)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if d, ok := p.taskDetails[taskID]; ok {
		return d, nil
	}
	return nil, errors.New("not found")
}

type cardButtonAction struct {
	version    string
	text       string
	kind       string
	questionID string
	label      string
}

// extractCardButtonActions parses actual Lark Card 2.0 JSON button elements and callback payloads
// rather than matching arbitrary body text.
func extractCardButtonActions(t *testing.T, card map[string]any) []cardButtonAction {
	t.Helper()
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("marshal card failed: %v", err)
	}
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatalf("unmarshal card failed: %v", err)
	}
	var out []cardButtonAction
	var walk func(v any)
	walk = func(v any) {
		switch node := v.(type) {
		case map[string]any:
			if tag, _ := node["tag"].(string); tag == "button" {
				act := cardButtonAction{}
				if txt, ok := node["text"].(map[string]any); ok {
					act.text, _ = txt["content"].(string)
				}
				if behs, ok := node["behaviors"].([]any); ok {
					for _, rb := range behs {
						bm, _ := rb.(map[string]any)
						if val, ok := bm["value"].(map[string]any); ok {
							act.kind, _ = val["kind"].(string)
							act.questionID, _ = val["id"].(string)
							act.label, _ = val["label"].(string)
							act.version, _ = val["ver"].(string)
						}
					}
				}
				if val, ok := node["value"].(map[string]any); ok && act.kind == "" {
					act.kind, _ = val["kind"].(string)
					act.questionID, _ = val["id"].(string)
					act.label, _ = val["label"].(string)
					act.version, _ = val["ver"].(string)
				}
				out = append(out, act)
			}
			for _, child := range node {
				walk(child)
			}
		case []any:
			for _, item := range node {
				walk(item)
			}
		}
	}
	walk(root)
	return out
}

func extractAnswerButtonActions(t *testing.T, card map[string]any) []cardButtonAction {
	t.Helper()
	var out []cardButtonAction
	for _, b := range extractCardButtonActions(t, card) {
		if b.kind == "answer" || b.kind == "answer_form" {
			out = append(out, b)
		}
	}
	return out
}

func assertRetryButtonsPresent(t *testing.T, card map[string]any, wantQID string, wantLabels ...string) {
	t.Helper()
	btns := extractCardButtonActions(t, card)
	if len(btns) < len(wantLabels) {
		raw, _ := json.Marshal(card)
		t.Fatalf("expected >=%d real button elements in retry card, got %d (%+v); card=%s", len(wantLabels), len(btns), btns, raw)
	}
	for _, want := range wantLabels {
		found := false
		for _, b := range btns {
			if b.kind == "answer" && b.questionID == wantQID && (b.label == want || strings.HasPrefix(wantQID, "taskask:") && b.label == "opt:"+digest(want) && b.version != "") && b.text == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing real retry button (kind=answer id=%q label=%q) in parsed buttons=%+v", wantQID, want, btns)
		}
	}
}

func waitCardEvent(t *testing.T, ch <-chan fakeCardEvent, timeout time.Duration, label string) fakeCardEvent {
	t.Helper()
	select {
	case ev := <-ch:
		return ev
	case <-time.After(timeout):
		t.Fatalf("timed out after %s waiting for %s", timeout, label)
		return fakeCardEvent{}
	}
}

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe failed: %v", err)
	}
	os.Stderr = w
	var buf bytes.Buffer
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(&buf, r)
		close(done)
	}()
	defer func() {
		os.Stderr = orig
	}()
	fn()
	_ = w.Close()
	os.Stderr = orig
	<-done
	_ = r.Close()
	return buf.String()
}

func countAuditsByKind(st *store.Store, kind string) []store.AuditEntry {
	var out []store.AuditEntry
	for _, a := range st.ListAudit(300) {
		if a.Kind == kind {
			out = append(out, a)
		}
	}
	return out
}

type countingStandaloneRunner struct {
	calls atomic.Int32
}

func (r *countingStandaloneRunner) Run(_ context.Context, _ standalone.RunRequest, _ func(string), _ func(string)) (standalone.RunResult, error) {
	r.calls.Add(1)
	return standalone.RunResult{}, nil
}

func TestGlobalApprovalsForwardDetachedQuestionAndPlanWithRestartDedup(t *testing.T) {
	bot := &monitorFakeBot{
		sentCh:    make(chan fakeCardEvent, 8),
		patchedCh: make(chan fakeCardEvent, 8),
	}
	p := newGlobalApprovalPersona()
	p.interactions = []persona.Interaction{
		{
			ID:        "ix_bg_1",
			SessionID: "agy-detached-supervisor",
			Kind:      "question",
			Summary:   "确认分支推送",
			Questions: []map[string]any{
				{
					"header":   "官网线索收尾",
					"question": "是否立即推送分支并启动本地 Web 预览？",
					"body":     "双轮审验已 PASS。",
					"options": []any{
						map[string]any{"label": "推送并起预览（推荐）", "description": "推送新特性分支并起本地端口"},
						map[string]any{"label": "暂不推送", "description": "仅保留本地提交"},
					},
				},
			},
		},
	}
	p.plans = []persona.TaskPlan{
		{
			ID:             "plan_bg_1",
			State:          "pending",
			ConversationID: "agy-detached-supervisor",
			Tasks: []map[string]any{
				{"title": "DPSG-1295分支推送与Web预览", "cwd": "/Users/x/Tiger/worktrees/dpsg-1295-ticket-ui"},
			},
		},
	}

	eng, st, cfg := newMonitorTestEngine(t, bot, p)
	base := time.Date(2026, 12, 24, 11, 0, 0, 0, time.Local)

	if sent := eng.RunMonitorTick(t.Context(), base); sent != 2 {
		t.Fatalf("expected 2 global approval cards sent with 0 active Lark tasks, got %d", sent)
	}
	ev1 := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "interaction card")
	ev2 := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "plan card")
	assertRetryButtonsPresent(t, ev1.card, "ix_bg_1", "推送并起预览（推荐）", "暂不推送")
	assertRetryButtonsPresent(t, ev2.card, "plan:plan_bg_1", "确认启动（推荐）", "暂不启动")

	if sent := eng.RunMonitorTick(t.Context(), base.Add(30*time.Second)); sent != 0 {
		t.Fatalf("expected 0 duplicate cards on next tick, got %d", sent)
	}
	engRestarted := NewEngine(cfg, st, p, bot, bot)
	if sent := engRestarted.RunMonitorTick(t.Context(), base.Add(1*time.Minute)); sent != 0 {
		t.Fatalf("expected 0 duplicate cards after restart, got %d", sent)
	}
	bot.mu.Lock()
	if len(bot.sentCards) != 2 {
		bot.mu.Unlock()
		t.Fatalf("expected exactly 2 sent cards total, got %d", len(bot.sentCards))
	}
	bot.mu.Unlock()

	if err := engRestarted.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_ans_1", SenderOpenID: "ou_owner", ChatID: "oc_owner",
		Kind: "answer", QuestionID: "ix_bg_1", MessageID: engRestarted.snapshotGlobalApprovalsState().Items["ix:ix_bg_1"].CardMsgID, Label: "推送并起预览（推荐）",
	}); err != nil {
		t.Fatalf("HandleCardAction for global interaction failed: %v", err)
	}
	pEv1 := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "patched interaction card")
	if pEv1.msgID != ev1.msgID {
		t.Fatalf("expected patched msgID %q, got %q", ev1.msgID, pEv1.msgID)
	}
	if got := p.resolvedIx["ix_bg_1"]; got == nil {
		t.Fatalf("expected ResolveInteraction called for ix_bg_1")
	}

	if err := engRestarted.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_plan_1", SenderOpenID: "ou_owner", ChatID: "oc_owner",
		Kind: "answer", QuestionID: "plan:plan_bg_1", MessageID: engRestarted.snapshotGlobalApprovalsState().Items["plan:plan_bg_1"].CardMsgID, Label: "确认启动（推荐）",
	}); err != nil {
		t.Fatalf("HandleCardAction for global plan failed: %v", err)
	}
	pEv2 := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "patched plan card")
	if pEv2.msgID != ev2.msgID {
		t.Fatalf("expected patched msgID %q, got %q", ev2.msgID, pEv2.msgID)
	}
	if len(p.startedPlan) != 1 || p.startedPlan[0] != "plan_bg_1" {
		t.Fatalf("expected StartTaskPlan(plan_bg_1) once, got %v", p.startedPlan)
	}
}

func TestGlobalApprovalsAdversarialWritebackFailureDoesNotFakeGreen(t *testing.T) {
	bot := &monitorFakeBot{
		sentCh:    make(chan fakeCardEvent, 4),
		patchedCh: make(chan fakeCardEvent, 4),
	}
	p := newGlobalApprovalPersona()
	p.plans = []persona.TaskPlan{{ID: "plan_fail", State: "pending", Tasks: []map[string]any{{"title": "部署预检"}}}}
	p.startErr = &persona.APIError{Kind: persona.ErrKindHTTP5xx, StatusCode: 503}

	eng, _, _ := newMonitorTestEngine(t, bot, p)
	base := time.Date(2026, 12, 24, 11, 5, 0, 0, time.Local)
	if sent := eng.RunMonitorTick(t.Context(), base); sent != 1 {
		t.Fatalf("expected 1 plan card sent, got %d", sent)
	}
	sentEv := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "initial plan card")

	err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_fail_1", SenderOpenID: "ou_owner", ChatID: "oc_owner",
		Kind: "answer", QuestionID: "plan:plan_fail", MessageID: eng.snapshotGlobalApprovalsState().Items["plan:plan_fail"].CardMsgID, Label: "确认启动（推荐）",
	})
	if err == nil {
		t.Fatalf("expected HandleCardAction to return error when StartTaskPlan fails")
	}
	failPatch := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "failure retry patch")
	if failPatch.msgID != sentEv.msgID {
		t.Fatalf("expected failure patch on msgID %q, got %q", sentEv.msgID, failPatch.msgID)
	}
	patchedRaw, _ := json.Marshal(failPatch.card)
	if strings.Contains(string(patchedRaw), "已同步提交给 Persona") {
		t.Fatalf("writeback failure MUST NOT patch a green confirmed card, got: %s", patchedRaw)
	}
	// R3-15: Verify real interactive retry button elements in Card 2.0 JSON (not just body text).
	assertRetryButtonsPresent(t, failPatch.card, "plan:plan_fail", "确认启动（推荐）", "暂不启动")
	if st := eng.snapshotGlobalApprovalsState(); len(st.Items) != 1 {
		t.Fatalf("expected failed approval record retained for retry, got %d", len(st.Items))
	}

	p.startErr = nil
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_retry_1", SenderOpenID: "ou_owner", ChatID: "oc_owner",
		Kind: "answer", QuestionID: "plan:plan_fail", MessageID: eng.snapshotGlobalApprovalsState().Items["plan:plan_fail"].CardMsgID, Label: "确认启动（推荐）",
	}); err != nil {
		t.Fatalf("expected retry after transient error to succeed, got %v", err)
	}
	okPatch := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "success retry patch")
	okRaw, _ := json.Marshal(okPatch.card)
	if !strings.Contains(string(okRaw), "已确认") {
		t.Fatalf("expected confirmed patch on retry, got: %s", okRaw)
	}
	if len(p.startedPlan) != 1 || p.startedPlan[0] != "plan_fail" {
		t.Fatalf("expected StartTaskPlan called once on retry, got %v", p.startedPlan)
	}
	if st := eng.snapshotGlobalApprovalsState(); len(st.Items) != 0 {
		t.Fatalf("expected record pruned after successful retry, got %d", len(st.Items))
	}
}

func TestGlobalApprovalsSkipsActiveLarkSessionToPreventDoubleSend(t *testing.T) {
	bot := &monitorFakeBot{}
	p := newGlobalApprovalPersona()
	p.interactions = []persona.Interaction{
		{ID: "ix_active", SessionID: "ses_live_lark", Kind: "question", Summary: "同会话确认"},
	}
	p.plans = []persona.TaskPlan{
		{ID: "plan_active", State: "pending", ConversationID: "ses_live_lark", Tasks: []map[string]any{{"title": "子任务"}}},
	}

	eng, st, _ := newMonitorTestEngine(t, bot, p)
	_ = st.UpsertTask(store.TaskRecord{
		TaskID: "tsk_live", Title: "活跃任务", Status: "running",
		ChatID: "oc_owner", PersonaSessionID: "ses_live_lark", CreatedAt: time.Now(),
	})

	eng.cfg.Notifications.ProgressIntervalMin = 0
	if sent := eng.RunMonitorTick(t.Context(), time.Now()); sent != 0 {
		t.Fatalf("expected 0 global cards for active Lark session, got %d", sent)
	}
	bot.mu.Lock()
	if len(bot.sentCards) != 0 {
		bot.mu.Unlock()
		t.Fatalf("expected 0 cards sent, got %d", len(bot.sentCards))
	}
	bot.mu.Unlock()
}

func TestGlobalApprovalsPermissionGracePeriodSuppressesTransientNoise(t *testing.T) {
	bot := &monitorFakeBot{}
	p := newGlobalApprovalPersona()
	p.interactions = []persona.Interaction{
		{ID: "ix_perm_fast", SessionID: "ses_worker_1", Kind: "permission", ToolTitle: "echo SESSION_ID"},
	}

	eng, _, _ := newMonitorTestEngine(t, bot, p)
	t0 := time.Date(2026, 12, 24, 11, 10, 0, 0, time.Local)

	if sent := eng.RunMonitorTick(t.Context(), t0); sent != 0 {
		t.Fatalf("expected 0 cards on initial permission sight, got %d", sent)
	}
	if sent := eng.RunMonitorTick(t.Context(), t0.Add(10*time.Second)); sent != 0 {
		t.Fatalf("expected 0 cards within 15s grace period, got %d", sent)
	}
	if sent := eng.RunMonitorTick(t.Context(), t0.Add(20*time.Second)); sent != 1 {
		t.Fatalf("expected permission card forwarded after 15s grace period, got %d", sent)
	}
}

func TestGlobalApprovalsImmediatePermissionBypassForAssistantAndNativeTools(t *testing.T) {
	t0 := time.Date(2026, 12, 28, 13, 35, 0, 0, time.Local)

	t.Run("assistant session permission pushes on first tick without grace delay", func(t *testing.T) {
		bot := &monitorFakeBot{
			sentCh:    make(chan fakeCardEvent, 4),
			patchedCh: make(chan fakeCardEvent, 4),
		}
		p := newGlobalApprovalPersona()
		p.sessions = []persona.SessionSummary{
			{SessionID: "agy-main-new", MachineID: "mac1", Assistant: true, Status: "working"},
		}
		p.interactions = []persona.Interaction{
			{ID: "ix_assist_1", SessionID: "agy-main-new", Kind: "permission", ToolName: "custom_local_write", ToolTitle: "本地更改"},
		}

		eng, _, _ := newMonitorTestEngine(t, bot, p)
		if sent := eng.RunMonitorTick(t.Context(), t0); sent != 1 {
			t.Fatalf("expected assistant permission forwarded immediately on first tick, got %d", sent)
		}
		ev := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "assistant immediate permission card")
		assertRetryButtonsPresent(t, ev.card, "ix_assist_1", "允许继续", "拒绝")

		// Verify remote resolve writeback works end-to-end and subsequent tick does not duplicate.
		if err := eng.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_assist_allow", SenderOpenID: "ou_owner", ChatID: "oc_owner",
			MessageID: ev.msgID, Kind: "answer", QuestionID: "ix_assist_1", Label: "允许继续",
		}); err != nil {
			t.Fatalf("expected resolve writeback ok, got %v", err)
		}
		_ = waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "assistant permission resolved patch")
		if sent := eng.RunMonitorTick(t.Context(), t0.Add(10*time.Second)); sent != 0 {
			t.Fatalf("expected no duplicate card after resolve, got %d", sent)
		}
	})

	t.Run("assistant CWD and Persona native tools push immediately without sessions lookup", func(t *testing.T) {
		bot := &monitorFakeBot{}
		p := newGlobalApprovalPersona()
		p.interactions = []persona.Interaction{
			{ID: "ix_cwd_assist", SessionID: "agy-unknown", CWD: "/srv/demo/.persona/assistant/", Kind: "permission", ToolName: "Bash", Command: "echo hi"},
			{ID: "ix_watch_tool", SessionID: "ses_other_1", Kind: "permission", ToolName: "persona__watch_source", ToolTitle: "允许使用 盯事规则?"},
			{ID: "ix_watch_title", SessionID: "ses_other_2", Kind: "permission", ToolTitle: "盯事规则"},
			{ID: "ix_routine_tool", SessionID: "ses_other_3", Kind: "permission", ToolName: "schedule_routine", ToolTitle: "定时任务"},
			{ID: "ix_lark_dm", SessionID: "ses_other_4", Kind: "permission", ToolName: "mcp__larkx__larkx_send_dm"},
		}

		eng, _, _ := newMonitorTestEngine(t, bot, p)
		if sent := eng.RunMonitorTick(t.Context(), t0); sent != 5 {
			t.Fatalf("expected all 5 immediate permission cards forwarded on first tick, got %d", sent)
		}
	})

	t.Run("worker permission respects CreatedAt age and rejects clock skew, malformed dates, and lookalike CWD", func(t *testing.T) {
		bot := &monitorFakeBot{}
		p := newGlobalApprovalPersona()
		p.interactions = []persona.Interaction{
			// Already older than 15s -> forward immediately even on first sight (e.g. after bridge restart).
			{ID: "ix_worker_aged", SessionID: "ses_worker_old", Kind: "permission", ToolName: "Bash", CreatedAt: t0.Add(-20 * time.Second).Format(time.RFC3339)},
			// Fresh 5s old -> suppressed at t0 and +9s (14s old), forwarded at +10s (15s old).
			{ID: "ix_worker_fresh", SessionID: "ses_worker_fresh", Kind: "permission", ToolName: "Bash", CreatedAt: t0.Add(-5 * time.Second).Format(time.RFC3339)},
			// Future clock skew + lookalike CWD must NOT bypass grace period.
			{ID: "ix_worker_future", SessionID: "ses_worker_future", CWD: "/srv/demo/.persona/assistant-worktree", Kind: "permission", ToolName: "Bash", CreatedAt: t0.Add(5 * time.Minute).Format(time.RFC3339)},
			// Malformed CreatedAt safely falls back to permFirstSeen.
			{ID: "ix_worker_bad_ts", SessionID: "ses_worker_bad_ts", Kind: "permission", ToolName: "Edit", CreatedAt: "not-a-timestamp"},
		}

		eng, _, _ := newMonitorTestEngine(t, bot, p)
		if sent := eng.RunMonitorTick(t.Context(), t0); sent != 1 {
			t.Fatalf("expected only pre-aged worker permission forwarded on first tick, got %d", sent)
		}
		if sent := eng.RunMonitorTick(t.Context(), t0.Add(9*time.Second)); sent != 0 {
			t.Fatalf("expected fresh (14s), future-skewed, and malformed-ts permissions suppressed at +9s, got %d", sent)
		}
		if sent := eng.RunMonitorTick(t.Context(), t0.Add(10*time.Second)); sent != 1 {
			t.Fatalf("expected fresh worker permission forwarded once CreatedAt age reaches 15s at +10s, got %d", sent)
		}
		if sent := eng.RunMonitorTick(t.Context(), t0.Add(16*time.Second)); sent != 2 {
			t.Fatalf("expected remaining 2 worker permissions forwarded after 15s permFirstSeen grace at +16s, got %d", sent)
		}
	})
}

// Restored regression from 2b2c117 + R3-6 consecutive rounds: grants_execute escalation alert vs interactive normal reply.
func TestGlobalApprovalsNeedsYouTasksSplitEscalationVsNormalReply(t *testing.T) {
	bot := &monitorFakeBot{
		sentCh:    make(chan fakeCardEvent, 8),
		patchedCh: make(chan fakeCardEvent, 8),
	}
	p := newGlobalApprovalPersona()
	p.sessions = []persona.SessionSummary{
		{SessionID: "agy-sup-normal", MachineID: "mac_boss", Status: "idle"},
	}
	p.tasks = []persona.TaskSummary{
		{ID: "todo_escalate", Title: "官网线索重构", Phase: "needs_you", AskPending: true, Needs: &persona.TaskNeeds{Kind: "decision", Since: "2026-12-24T02:43:09Z"}},
		{ID: "todo_normal", Title: "选型拍板", Phase: "needs_you", AskPending: true, Needs: &persona.TaskNeeds{Kind: "decision", Since: "2026-12-24T03:00:00Z"}},
	}

	dEsc := &persona.TaskDetail{}
	dEsc.Task.ID = "todo_escalate"
	dEsc.Task.Title = "官网线索重构"
	dEsc.Task.Supervision = &persona.TaskSupervision{
		Supervisor: "agy-sup-esc",
		Reviews: []persona.TaskReview{
			{
				Verdict:       "needs_user",
				Headline:      "请点卡片按钮解锁只读权限并推送分支",
				CostOfWaiting: "预览尚未启动",
				Recommend:     "批准推送（推荐）",
				Options: []persona.TaskReviewOption{
					{Label: "批准推送（推荐）", LeadsTo: "解锁可写权限", GrantsExecute: persona.GrantYes},
					{Label: "暂不操作", LeadsTo: "保持本地提交"},
				},
			},
		},
	}
	p.taskDetails["todo_escalate"] = dEsc
	dEsc.Task.Phase = "needs_you"
	dEsc.Task.Needs = p.tasks[0].Needs
	dEsc.Task.Supervision.Reviews[0].At = dEsc.Task.Needs.Since

	dNorm := &persona.TaskDetail{}
	dNorm.Task.ID = "todo_normal"
	dNorm.Task.Title = "选型拍板"
	dNorm.Task.Supervision = &persona.TaskSupervision{
		Supervisor: "agy-sup-normal",
		Reviews: []persona.TaskReview{
			{
				Verdict:   "needs_user",
				Headline:  "缺失时间戳的历史条目如何排序？",
				Recommend: "排在最后（推荐）",
				Options: []persona.TaskReviewOption{
					{Label: "排在最后（推荐）", LeadsTo: "保证全序稳定"},
					{Label: "保持原位置", LeadsTo: "可能与时间交错"},
				},
			},
		},
	}
	p.taskDetails["todo_normal"] = dNorm
	dNorm.Task.Phase = "needs_you"
	dNorm.Task.Needs = p.tasks[1].Needs
	dNorm.Task.Supervision.Reviews[0].At = dNorm.Task.Needs.Since

	eng, _, _ := newMonitorTestEngine(t, bot, p)
	base := time.Date(2026, 12, 24, 11, 20, 0, 0, time.Local)
	eng.nowFn = func() time.Time { return base }
	if sent := eng.RunMonitorTick(t.Context(), base); sent != 2 {
		t.Fatalf("expected 2 needs_you cards forwarded, got %d", sent)
	}
	escEv := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "escalation card")
	normEv := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "normal needs_you card")
	escJSON, _ := json.Marshal(escEv.card)
	if !strings.Contains(string(escJSON), "涉及只读权限解锁") || !strings.Contains(string(escJSON), "/todos/todo_escalate") {
		t.Fatalf("expected explicit client-click escalation alert, got: %s", escJSON)
	}
	if len(extractAnswerButtonActions(t, escEv.card)) != 0 {
		t.Fatalf("grants_execute escalation card must NOT expose fake answer buttons")
	}

	round1QID := "taskask:todo_normal@2026-12-24T03:00:00Z"
	assertRetryButtonsPresent(t, normEv.card, round1QID, "排在最后（推荐）", "保持原位置")

	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_norm_1", SenderOpenID: "ou_owner", ChatID: "oc_owner",
		Kind: "answer", QuestionID: round1QID, Label: "opt:" + digest("排在最后（推荐）"), Version: extractAnswerButtonActions(t, normEv.card)[0].version, MessageID: normEv.msgID,
	}); err != nil {
		t.Fatalf("HandleCardAction for taskask round 1 failed: %v", err)
	}
	_ = waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "round 1 patched")
	if len(p.sentMsgs) != 1 || !strings.HasPrefix(p.sentMsgs[0], "mac_boss/agy-sup-normal:") {
		t.Fatalf("expected reply routed to supervisor session, got %v", p.sentMsgs)
	}

	// R3-6: Consecutive Round 2 on the SAME todo_normal 20 seconds later MUST NOT be swallowed by Round 1's 2m recentlyResolved!
	base2 := base.Add(20 * time.Second)
	eng.nowFn = func() time.Time { return base2 }
	p.mu.Lock()
	p.tasks[1].Needs = &persona.TaskNeeds{Kind: "decision", Since: "2026-12-24T03:00:20Z"}
	dNorm.Task.Needs = p.tasks[1].Needs
	dNorm.Task.Supervision.Reviews[0].At = dNorm.Task.Needs.Since
	p.mu.Unlock()
	if sent := eng.RunMonitorTick(t.Context(), base2); sent != 1 {
		t.Fatalf("expected Round 2 card sent for consecutive supervision turn, got %d", sent)
	}
	round2Ev := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "round 2 needs_you card")
	round2QID := "taskask:todo_normal@2026-12-24T03:00:20Z"
	assertRetryButtonsPresent(t, round2Ev.card, round2QID, "排在最后（推荐）", "保持原位置")

	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_norm_2", SenderOpenID: "ou_owner", ChatID: "oc_owner",
		Kind: "answer", QuestionID: round2QID, Label: "opt:" + digest("保持原位置"), Version: extractAnswerButtonActions(t, round2Ev.card)[0].version, MessageID: round2Ev.msgID,
	}); err != nil {
		t.Fatalf("HandleCardAction for consecutive Round 2 was swallowed or failed: %v", err)
	}
	_ = waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "round 2 patched")
	if len(p.sentMsgs) != 2 || !strings.Contains(p.sentMsgs[1], "保持原位置") {
		t.Fatalf("expected Round 2 answer written back to supervisor, got %v", p.sentMsgs)
	}
}

// Restored regression from 2b2c117: bare 400 + empty 200 + single-conv started global fallback & skipping non-assistant workers.
func TestGlobalApprovalsPlanFallbackWhenGlobalFailsOrEmptyOrSingleConv(t *testing.T) {
	bot := &monitorFakeBot{}
	p := newGlobalApprovalPersona()
	p.planErrByConv[""] = &persona.APIError{Kind: persona.ErrKindHTTP4xx, StatusCode: 400}
	p.tasks = []persona.TaskSummary{
		{ID: "todo_open_1", Title: "DPSG-1012 前端开发审验", Phase: "working", UpdatedAt: "2026-12-24T06:24:13Z"},
		{ID: "todo_done_1", Title: "已完结旧任务", Phase: "done", UpdatedAt: "2026-12-24T01:00:00Z"},
	}
	dOpen := &persona.TaskDetail{}
	dOpen.Task.ID = "todo_open_1"
	dOpen.Task.Brief = &persona.TaskBrief{Conversation: "agy-29feab7b-sup"}
	p.taskDetails["todo_open_1"] = dOpen

	p.sessions = []persona.SessionSummary{
		{SessionID: "agy-82946ea5-chat", MachineID: "mac_1", Assistant: true, Status: "idle", UpdatedAt: "2026-12-24T07:15:00Z"},
		{SessionID: "worker-ignore-99", MachineID: "mac_1", Assistant: false, Status: "working", UpdatedAt: "2026-12-24T07:16:00Z"},
	}
	p.plansByConv = map[string][]persona.TaskPlan{
		"agy-29feab7b-sup": {
			{ID: "plan_sup_1", State: "proposed", Tasks: []map[string]any{{"title": "DPSG-1012前端实跑验收"}}},
		},
		"agy-82946ea5-chat": {
			{PlanID: "plan_chat_1", Status: "waiting_for_start", Tasks: []map[string]any{{"title": "修复飞书桥接计划卡同步"}}},
		},
		"worker-ignore-99": {
			{ID: "plan_worker_skip", State: "pending", Tasks: []map[string]any{{"title": "不应扫描的worker"}}},
		},
	}

	eng, st, _ := newMonitorTestEngine(t, bot, p)
	base := time.Date(2026, 12, 24, 15, 20, 0, 0, time.Local)
	if sent := eng.RunMonitorTick(t.Context(), base); sent != 2 {
		t.Fatalf("expected 2 plans forwarded via fallback, got %d", sent)
	}
	p.mu.Lock()
	for _, cid := range p.listPlanCalls {
		if cid == "worker-ignore-99" {
			p.mu.Unlock()
			t.Fatalf("fallback must NOT poll non-assistant worker sessions")
		}
	}
	if len(p.getTaskCalls) != 1 || p.getTaskCalls[0] != "todo_open_1" {
		p.mu.Unlock()
		t.Fatalf("expected GetTask called once for open task only, got %v", p.getTaskCalls)
	}
	p.mu.Unlock()
	if audits := countAuditsByKind(st, "global_approval_poll_error"); len(audits) != 1 {
		t.Fatalf("expected 1 rate-limited poll error audit, got %d", len(audits))
	}

	// Case B: global returns single started conv -> fallback still discovers newly added supervisor plan.
	delete(p.planErrByConv, "")
	p.plansByConv[""] = []persona.TaskPlan{
		{ID: "plan_main_started", State: "started", ConversationID: "agy-main-only", Tasks: []map[string]any{{"title": "已启动主计划"}}},
	}
	p.plansByConv["agy-29feab7b-sup"] = append(p.plansByConv["agy-29feab7b-sup"], persona.TaskPlan{
		ID: "plan_sup_2", State: "awaiting_start", Tasks: []map[string]any{{"title": "新增后台启动卡"}},
	})
	if sent := eng.RunMonitorTick(t.Context(), base.Add(1*time.Minute)); sent != 1 {
		t.Fatalf("expected 1 new supervisor plan forwarded when global returned single started conv, got %d", sent)
	}
}

// Restored regression from 2b2c117: partial conversation failure & ListSessions 503 preserve waiting cards while clearing verified resolved ones.
func TestGlobalApprovalsPartialPlanFailurePreservesWaitingCards(t *testing.T) {
	bot := &monitorFakeBot{patchedCh: make(chan fakeCardEvent, 4)}
	p := newGlobalApprovalPersona()
	p.planErrByConv[""] = &persona.APIError{Kind: persona.ErrKindHTTP4xx, StatusCode: 400}
	p.sessions = []persona.SessionSummary{
		{SessionID: "sup_A", MachineID: "mac_1", Assistant: true, UpdatedAt: "2026-12-24T10:00:00Z"},
		{SessionID: "sup_B", MachineID: "mac_1", Assistant: true, UpdatedAt: "2026-12-24T09:00:00Z"},
	}
	p.plansByConv = map[string][]persona.TaskPlan{
		"sup_A": {{ID: "plan_A", State: "pending", Tasks: []map[string]any{{"title": "计划A"}}}},
		"sup_B": {{ID: "plan_B", State: "pending", Tasks: []map[string]any{{"title": "计划B"}}}},
	}

	eng, _, _ := newMonitorTestEngine(t, bot, p)
	base := time.Date(2026, 12, 24, 16, 10, 0, 0, time.Local)
	if sent := eng.RunMonitorTick(t.Context(), base); sent != 2 {
		t.Fatalf("expected both plan_A and plan_B forwarded, got %d", sent)
	}

	eng.commitGlobalApprovalSent("legacy", globalApprovalRecord{
		Key: "plan:plan_legacy", Kind: "plan", QuestionID: "plan:plan_legacy",
		Title: "旧计划", ChatID: "oc_owner", CardMsgID: "om_legacy", SentAt: base,
	})

	// Tick 2: sup_A fails (partial error!), sup_B succeeds empty -> plan_B clears, plan_A & plan_legacy stay!
	p.planErrByConv["sup_A"] = &persona.APIError{Kind: persona.ErrKindTimeout}
	p.plansByConv["sup_B"] = nil
	_ = eng.RunMonitorTick(t.Context(), base.Add(1*time.Minute))

	after := eng.snapshotGlobalApprovalsState()
	if _, exists := after.Items["plan:plan_A"]; !exists {
		t.Fatalf("partial failure on sup_A MUST NOT clear waiting plan_A")
	}
	if _, exists := after.Items["plan:plan_legacy"]; !exists {
		t.Fatalf("partial failure MUST NOT clear legacy conversation-less plan")
	}
	if _, exists := after.Items["plan:plan_B"]; exists {
		t.Fatalf("plan_B whose conversation succeeded empty MUST be cleared as resolved")
	}
	_ = waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "plan_B cleared patch")

	// Tick 3: global returns empty [] while ListSessions fails (503) -> legacy plan MUST NOT be cleared!
	delete(p.planErrByConv, "")
	delete(p.planErrByConv, "sup_A")
	p.plansByConv[""] = nil
	p.plansByConv["sup_A"] = []persona.TaskPlan{{ID: "plan_A", State: "pending", Tasks: []map[string]any{{"title": "计划A"}}}}
	p.sessErr = &persona.APIError{Kind: persona.ErrKindHTTP5xx, StatusCode: 503}
	_ = eng.RunMonitorTick(t.Context(), base.Add(2*time.Minute))
	afterSessErr := eng.snapshotGlobalApprovalsState()
	if _, exists := afterSessErr.Items["plan:plan_legacy"]; !exists {
		t.Fatalf("ListSessions discovery failure MUST NOT clear legacy tracked plan even when global returns []")
	}
}

// P1-11 & R3-11: Strict separation of origin/supervisor/worker AND legacy unverified persisted target refusal.
func TestGlobalApprovalsNeedsYouOriginSupervisorWorkerSeparationAndLegacyGuard(t *testing.T) {
	bot := &monitorFakeBot{sentCh: make(chan fakeCardEvent, 8)}
	p := newGlobalApprovalPersona()
	p.planErrByConv[""] = &persona.APIError{Kind: persona.ErrKindHTTP4xx, StatusCode: 400}
	p.plansByConv = map[string][]persona.TaskPlan{
		"agy-origin-only": {{ID: "plan_on_origin", State: "pending", Tasks: []map[string]any{{"title": "来源会话计划"}}}},
	}
	p.sessions = []persona.SessionSummary{
		{SessionID: "agy-sup-verified", MachineID: "mac_sup_right", Status: "idle"},
		{SessionID: "agy-origin-only", MachineID: "mac_origin", Status: "idle"},
		{SessionID: "agy-sup-conflict", MachineID: "mac_from_sessions", Status: "idle"},
	}
	p.tasks = []persona.TaskSummary{
		{ID: "todo_sep_ok", Title: "分离正常任务", Phase: "needs_you", Needs: &persona.TaskNeeds{Kind: "decision", Since: "2026-12-24T03:00:00Z"}},
		{ID: "todo_no_sup_mach", Title: "未知督办机器任务", Phase: "needs_you", Needs: &persona.TaskNeeds{Kind: "decision", Since: "2026-12-24T03:01:00Z"}},
		{ID: "todo_origin_only", Title: "仅来源会话任务", Phase: "needs_you", Needs: &persona.TaskNeeds{Kind: "decision", Since: "2026-12-24T03:02:00Z"}},
		{ID: "todo_summary_sup", Title: "摘要督办保护任务", Phase: "needs_you", Supervisor: "agy-sup-verified", Needs: &persona.TaskNeeds{Kind: "decision", Since: "2026-12-24T03:03:00Z"}},
		{ID: "todo_mach_conflict", Title: "机器冲突任务", Phase: "needs_you", Needs: &persona.TaskNeeds{Kind: "decision", Since: "2026-12-24T03:04:00Z"}},
	}

	makeReview := func(headline string) []persona.TaskReview {
		return []persona.TaskReview{{
			Verdict:  "needs_user",
			Headline: headline,
			Options:  []persona.TaskReviewOption{{Label: "方案A", LeadsTo: "执行A"}},
		}}
	}

	d1 := &persona.TaskDetail{}
	d1.Task.ID = "todo_sep_ok"
	d1.Task.Brief = &persona.TaskBrief{Conversation: "agy-origin-ignored-for-writeback"}
	d1.Task.Agents = []persona.TaskAgentRef{{MachineID: "mac_worker_wrong", SessionID: "worker-1"}}
	d1.Task.Supervision = &persona.TaskSupervision{Supervisor: "agy-sup-verified", Reviews: makeReview("核对机器归属")}
	p.taskDetails["todo_sep_ok"] = d1
	d1.Task.Phase = "needs_you"
	d1.Task.Needs = p.tasks[0].Needs
	d1.Task.Supervision.Reviews[0].At = d1.Task.Needs.Since

	d2 := &persona.TaskDetail{}
	d2.Task.ID = "todo_no_sup_mach"
	d2.Task.Agents = []persona.TaskAgentRef{{MachineID: "mac_worker_only", SessionID: "worker-2"}}
	d2.Task.Supervision = &persona.TaskSupervision{Supervisor: "agy-sup-unknown-machine", Reviews: makeReview("督办不在会话表")}
	p.taskDetails["todo_no_sup_mach"] = d2
	d2.Task.Phase = "needs_you"
	d2.Task.Needs = p.tasks[1].Needs
	d2.Task.Supervision.Reviews[0].At = d2.Task.Needs.Since

	d3 := &persona.TaskDetail{}
	d3.Task.ID = "todo_origin_only"
	d3.Task.Brief = &persona.TaskBrief{Conversation: "agy-origin-only"}
	d3.Task.Agents = []persona.TaskAgentRef{{MachineID: "mac_origin", SessionID: "worker-3"}}
	d3.Task.Supervision = &persona.TaskSupervision{Reviews: makeReview("无明确督办")}
	p.taskDetails["todo_origin_only"] = d3
	d3.Task.Phase = "needs_you"
	d3.Task.Needs = p.tasks[2].Needs
	d3.Task.Supervision.Reviews[0].At = d3.Task.Needs.Since

	d4 := &persona.TaskDetail{}
	d4.Task.ID = "todo_summary_sup"
	d4.Task.Brief = &persona.TaskBrief{Conversation: "agy-origin-only"}
	d4.Task.Supervision = &persona.TaskSupervision{Reviews: makeReview("保留摘要明确督办")}
	p.taskDetails["todo_summary_sup"] = d4
	d4.Task.Phase = "needs_you"
	d4.Task.Needs = p.tasks[3].Needs
	d4.Task.Supervision.Reviews[0].At = d4.Task.Needs.Since

	d5 := &persona.TaskDetail{}
	d5.Task.ID = "todo_mach_conflict"
	d5.Task.Supervision = &persona.TaskSupervision{Supervisor: "agy-sup-conflict", MachineID: "mac_from_detail", Reviews: makeReview("机器归属冲突")}
	p.taskDetails["todo_mach_conflict"] = d5
	d5.Task.Phase = "needs_you"
	d5.Task.Needs = p.tasks[4].Needs
	d5.Task.Supervision.Reviews[0].At = d5.Task.Needs.Since

	eng, _, _ := newMonitorTestEngine(t, bot, p)
	base := time.Date(2026, 12, 24, 11, 20, 0, 0, time.Local)
	if sent := eng.RunMonitorTick(t.Context(), base); sent != 6 {
		t.Fatalf("expected 6 cards (1 origin plan + 5 task_need), got %d", sent)
	}

	st := eng.snapshotGlobalApprovalsState()
	r1 := st.Items["taskneed:todo_sep_ok@2026-12-24T03:00:00Z"]
	if r1.RequiresClientClick || !r1.SupervisorTargetVerified || r1.SupervisorSessionID != "agy-sup-verified" || r1.SupervisorMachineID != "mac_sup_right" {
		t.Fatalf("Case 1 wrong routing: %+v", r1)
	}
	r2 := st.Items["taskneed:todo_no_sup_mach@2026-12-24T03:01:00Z"]
	if !r2.RequiresClientClick || r2.SupervisorTargetVerified || r2.SupervisorMachineID != "" {
		t.Fatalf("Case 2 must degrade without stealing worker machine: %+v", r2)
	}
	r3 := st.Items["taskneed:todo_origin_only@2026-12-24T03:02:00Z"]
	if !r3.RequiresClientClick || r3.SupervisorTargetVerified || r3.SupervisorSessionID != "" {
		t.Fatalf("Case 3 must NOT use brief.conversation for writeback: %+v", r3)
	}
	r4 := st.Items["taskneed:todo_summary_sup@2026-12-24T03:03:00Z"]
	if r4.RequiresClientClick || !r4.SupervisorTargetVerified || r4.SupervisorSessionID != "agy-sup-verified" || r4.SupervisorMachineID != "mac_sup_right" {
		t.Fatalf("Case 4 brief.conversation must not overwrite explicit summary supervisor: %+v", r4)
	}
	r5 := st.Items["taskneed:todo_mach_conflict@2026-12-24T03:04:00Z"]
	if !r5.RequiresClientClick || r5.SupervisorTargetVerified || r5.SupervisorMachineID != "" {
		t.Fatalf("Case 5 machine conflict must degrade to client click: %+v", r5)
	}

	// Clicking Case 1 writes back strictly to mac_sup_right/agy-sup-verified.
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_sep_1", SenderOpenID: "ou_owner", ChatID: "oc_owner",
		Kind: "answer", QuestionID: r1.QuestionID, Label: "opt:" + digest("方案A"), MessageID: r1.CardMsgID, Version: r1.Version,
	}); err != nil {
		t.Fatalf("HandleCardAction for todo_sep_ok failed: %v", err)
	}
	if len(p.sentMsgs) != 1 || !strings.HasPrefix(p.sentMsgs[0], "mac_sup_right/agy-sup-verified:") {
		t.Fatalf("expected reply strictly to mac_sup_right/agy-sup-verified, got %v", p.sentMsgs)
	}

	// R3-11: Pre-upgrade legacy persisted task_need WITHOUT SupervisorTargetVerified MUST refuse writeback!
	eng.commitGlobalApprovalSent("legacy_unverified", globalApprovalRecord{
		Key:                      "taskneed:todo_legacy@2026-12-24T01:00:00Z",
		Kind:                     "task_need",
		QuestionID:               "taskask:todo_legacy",
		Title:                    "旧版未核验待拍板",
		TaskTitle:                "旧版未核验待拍板",
		ChatID:                   "oc_owner",
		CardMsgID:                "om_legacy_unv",
		TaskID:                   "todo_legacy",
		SupervisorSessionID:      "agy-origin-wrong",
		SupervisorMachineID:      "mac_worker_wrong",
		SupervisorTargetVerified: false,
		Options:                  []string{"批准"},
		SentAt:                   base,
	})
	err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_legacy_unv", SenderOpenID: "ou_owner", ChatID: "oc_owner",
		Kind: "answer", QuestionID: "taskask:todo_legacy", Label: "批准",
	})
	if !errors.Is(err, errSupervisorUnavailable) {
		t.Fatalf("legacy unverified task_need must fail with errSupervisorUnavailable, got %v", err)
	}
	if len(p.sentMsgs) != 1 {
		t.Fatalf("legacy unverified task_need MUST NOT send message to Persona, got %v", p.sentMsgs)
	}
}

// P1-10 & R3-10: Group chat tasks + pre-upgrade legacy wildcard-group card reminders MUST all route strictly to verified P2P chat.
func TestGlobalApprovalsStrictPrivateChatRoutingAndLegacyGroupCardReminderMigration(t *testing.T) {
	for _, wildcard := range []bool{false, true} {
		name := "allowlist_group"
		if wildcard {
			name = "wildcard_group"
		}
		t.Run(name, func(t *testing.T) {
			bot := &monitorFakeBot{}
			p := newGlobalApprovalPersona()
			p.interactions = []persona.Interaction{
				{ID: "ix_priv_1", SessionID: "agy-priv-sup", Kind: "question", Summary: "私人审批"},
			}
			p.plans = []persona.TaskPlan{
				{ID: "plan_priv_1", State: "pending", ConversationID: "agy-priv-sup", Tasks: []map[string]any{{"title": "私人计划"}}},
			}
			p.tasks = []persona.TaskSummary{
				{ID: "todo_priv_1", Title: "私人待拍板", Phase: "needs_you", Needs: &persona.TaskNeeds{Kind: "decision", Since: "2026-12-24T04:00:00Z"}},
			}
			p.taskDetails["todo_priv_1"] = &persona.TaskDetail{}

			eng, st, cfg := newMonitorTestEngine(t, bot, p)
			cfg.AllowGroupAt = true
			if !wildcard {
				cfg.AllowedGroupIDs = []string{"oc_group_1"}
			} else {
				cfg.AllowedGroupIDs = nil
			}
			cfg.OwnerChatID = "oc_owner_fallback"
			_ = st.SetKV(commandP2PChatIDKey, "oc_owner_p2p_verified")
			cfg.Notifications.ProgressIntervalMin = 0

			_ = st.UpsertTask(store.TaskRecord{
				TaskID: "tsk_grp_active", Title: "群聊协作任务", Status: "running",
				ChatID: "oc_group_1", PersonaSessionID: "ses_grp_1", CreatedAt: time.Now(),
			})

			base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.Local)
			// R3-10: Seed a pre-upgrade legacy persisted record whose historical ChatID was a wildcard group!
			eng.commitGlobalApprovalSent("legacy_grp_rec", globalApprovalRecord{
				Key:        "ix:ix_legacy_grp",
				Kind:       "interaction",
				QuestionID: "ix_legacy_grp",
				Title:      "旧群卡审批",
				TaskTitle:  "旧群卡审批",
				ChatID:     "oc_legacy_wildcard_group",
				CardMsgID:  "om_legacy_grp",
				Options:    []string{"同意"},
				SentAt:     base.Add(-20 * time.Minute),
			})
			p.interactions = append(p.interactions, persona.Interaction{
				ID: "ix_legacy_grp", SessionID: "agy-priv-sup", Kind: "question", Summary: "旧群卡审批",
			})

			// Tick 1: forwards 3 new items + reminds ix_legacy_grp (already waited 20m) -> ALL 4 must go to oc_owner_p2p_verified!
			if sent := eng.RunMonitorTick(t.Context(), base); sent != 4 {
				t.Fatalf("expected 4 sends (3 new + 1 legacy reminder), got %d", sent)
			}
			// Verify legacy record ChatID was migrated to verified P2P chat!
			migrated := eng.snapshotGlobalApprovalsState().Items["ix:ix_legacy_grp"]
			if migrated.ChatID != "oc_owner_p2p_verified" {
				t.Fatalf("expected legacy group card ChatID migrated to oc_owner_p2p_verified, got %q", migrated.ChatID)
			}

			bot.mu.Lock()
			chats := append([]string(nil), bot.sentChatIDs...)
			bot.mu.Unlock()
			for _, cid := range chats {
				if cid == "oc_group_1" || cid == "oc_legacy_wildcard_group" {
					t.Fatalf("private global approval/reminder leaked into group chat %q! chats=%v", cid, chats)
				}
				if cid != "oc_owner_p2p_verified" {
					t.Fatalf("expected verified P2P chat oc_owner_p2p_verified, got %q", cid)
				}
			}
		})
	}
}

// P1-4 & R3-2 & R3-3:
// - Global failure + per-conv success never clears unowned legacy card
// - Global empty [] + all candidate sessions skipped as active (0 background queried) never clears unowned legacy card
// - Unknown-state plan (even with empty tasks) keeps tracked card alive and logs schema diagnostic
func TestGlobalApprovalsLegacyProtectionActiveExclusionAndUnknownStateKeepAlive(t *testing.T) {
	bot := &monitorFakeBot{patchedCh: make(chan fakeCardEvent, 4)}
	p := newGlobalApprovalPersona()
	p.planErrByConv[""] = &persona.APIError{Kind: persona.ErrKindHTTP4xx, StatusCode: 400}
	p.sessions = []persona.SessionSummary{
		{SessionID: "sup_A", MachineID: "mac_1", Assistant: true, UpdatedAt: "2026-12-24T10:00:00Z"},
	}
	p.plansByConv = map[string][]persona.TaskPlan{
		"sup_A": {{ID: "plan_A", State: "pending", Tasks: []map[string]any{{"title": "有归属计划A"}}}},
	}

	eng, st, _ := newMonitorTestEngine(t, bot, p)
	eng.cfg.Notifications.ProgressIntervalMin = 0
	base := time.Date(2026, 12, 24, 16, 10, 0, 0, time.Local)
	if sent := eng.RunMonitorTick(t.Context(), base); sent != 1 {
		t.Fatalf("expected plan_A sent, got %d", sent)
	}

	eng.commitGlobalApprovalSent("legacy", globalApprovalRecord{
		Key: "plan:plan_legacy_unowned", Kind: "plan", QuestionID: "plan:plan_legacy_unowned",
		Title: "无归属旧计划", ChatID: "oc_owner", CardMsgID: "om_legacy_1", SentAt: base,
	})

	// R3-2: plan_A flips to an unrecognized future state with empty tasks -> MUST stay alive (not cleared) and emit schema diag!
	p.plansByConv["sup_A"] = []persona.TaskPlan{{ID: "plan_A", State: "brand_new_unrecognized_phase"}}
	_ = eng.RunMonitorTick(t.Context(), base.Add(30*time.Second))
	if _, exists := eng.snapshotGlobalApprovalsState().Items["plan:plan_A"]; !exists {
		t.Fatalf("unknown-state plan MUST be kept alive and not falsely cleared")
	}
	if len(countAuditsByKind(st, "global_plan_schema_diag")) != 1 {
		t.Fatalf("expected 1 schema diagnostic for unknown-state plan")
	}

	// P1-4: Global STILL fails while sup_A succeeds empty -> plan_A clears, plan_legacy_unowned MUST STAY!
	p.plansByConv["sup_A"] = nil
	_ = eng.RunMonitorTick(t.Context(), base.Add(1*time.Minute))
	after := eng.snapshotGlobalApprovalsState()
	if _, exists := after.Items["plan:plan_A"]; exists {
		t.Fatalf("plan_A on verified sup_A should have cleared")
	}
	if _, exists := after.Items["plan:plan_legacy_unowned"]; !exists {
		t.Fatalf("global failure MUST NEVER clear unowned legacy plan")
	}
	_ = waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "plan_A cleared patch")

	// R3-3: Global returns 200 empty [] while sup_A is excluded as an ACTIVE Lark session (0 background sessions queried) ->
	// legacy unowned card MUST STILL NOT BE CLEARED!
	delete(p.planErrByConv, "")
	p.plansByConv[""] = nil
	_ = st.UpsertTask(store.TaskRecord{
		TaskID: "tsk_sup_a_active", Title: "活跃占用", Status: "running",
		ChatID: "oc_owner", PersonaSessionID: "sup_A", CreatedAt: base,
	})
	_ = eng.RunMonitorTick(t.Context(), base.Add(2*time.Minute))
	if _, exists := eng.snapshotGlobalApprovalsState().Items["plan:plan_legacy_unowned"]; !exists {
		t.Fatalf("global [] with 0 background sessions queried due to active exclusion MUST NOT clear unowned legacy plan")
	}

	// Once sup_A is no longer active and is actually queried cleanly with empty -> NOW legacy plan clears!
	_ = st.UpsertTask(store.TaskRecord{
		TaskID: "tsk_sup_a_active", Title: "活跃占用", Status: "done",
		ChatID: "oc_owner", PersonaSessionID: "sup_A", CreatedAt: base,
	})
	_ = eng.RunMonitorTick(t.Context(), base.Add(3*time.Minute))
	if len(eng.snapshotGlobalApprovalsState().Items) != 0 {
		t.Fatalf("expected legacy plan cleared after real complete coverage, got %+v", eng.snapshotGlobalApprovalsState().Items)
	}
}

// P1-5 & R3-4: Same plan.ID merging (scoped started/dismissed AND newer needs_start=false beat stale pending)
// plus active-turn handlePendingPlans deduplicating duplicate IDs in a single response.
func TestGlobalApprovalsAndTurnSamePlanIDMergeIncludesNeedsStartFalse(t *testing.T) {
	bot := &monitorFakeBot{patchedCh: make(chan fakeCardEvent, 4)}
	p := newGlobalApprovalPersona()
	p.sessions = []persona.SessionSummary{
		{SessionID: "conv_merge_1", MachineID: "mac_1", Assistant: true, UpdatedAt: "2026-12-24T12:00:00Z"},
	}
	falseVal := false
	// Global returns stale pending, while scoped returns newer needs_start=false (NOT yet started_at)!
	p.plansByConv = map[string][]persona.TaskPlan{
		"": {
			{ID: "plan_m_nsfalse", State: "pending", ConversationID: "conv_merge_1", UpdatedAt: "2026-12-24T12:00:00Z", Tasks: []map[string]any{{"title": "旧 pending"}}},
			{ID: "plan_m1", State: "pending", ConversationID: "conv_merge_1", UpdatedAt: "2026-12-24T12:00:00Z", Tasks: []map[string]any{{"title": "旧摘要"}}},
		},
		"conv_merge_1": {
			{ID: "plan_m_nsfalse", State: "pending", NeedsStart: &falseVal, ConversationID: "conv_merge_1", UpdatedAt: "2026-12-24T12:01:00Z", Tasks: []map[string]any{{"title": "显式不需启动"}}},
			{ID: "plan_m1", State: "started", StartedAt: "2026-12-24T12:01:00Z", ConversationID: "conv_merge_1", UpdatedAt: "2026-12-24T12:01:00Z", Tasks: []map[string]any{{"title": "已启动任务"}}},
		},
	}

	eng, st, _ := newMonitorTestEngine(t, bot, p)
	base := time.Date(2026, 12, 24, 12, 5, 0, 0, time.Local)
	if sent := eng.RunMonitorTick(t.Context(), base); sent != 0 {
		t.Fatalf("expected 0 cards when scoped needs_start=false and started override stale global pending, got %d", sent)
	}

	// R3-4: Active turn handlePendingPlans also deduplicates duplicate IDs [pending, started] within one ListTaskPlans response!
	p.plansByConv["conv_dup_turn"] = []persona.TaskPlan{
		{ID: "plan_dup_1", State: "pending", Tasks: []map[string]any{{"title": "A"}}},
		{ID: "plan_dup_1", State: "started", StartedAt: "2026-12-24T12:02:00Z", Tasks: []map[string]any{{"title": "A", "status": "running"}}},
	}
	rec := store.TaskRecord{
		TaskID: "tsk_dup_turn", Title: "去重测试", ChatID: "oc_owner",
		PersonaSessionID: "conv_dup_turn", Status: "running",
	}
	_ = st.UpsertTask(rec)
	if resolved := eng.handlePendingPlans(t.Context(), &rec, map[string]bool{}, ""); resolved {
		t.Fatalf("handlePendingPlans must deduplicate [pending, started] and NOT pop Start card")
	}
	if rec.PlanTotal != 1 {
		t.Fatalf("expected deduplicated PlanTotal=1 (not double-counted 2), got %d", rec.PlanTotal)
	}
}

// P1-6 & R3-5B: Atomic claim prevents concurrent double-send, SendCard failure releases claim,
// AND askOwner card send failure exits immediately instead of hanging 30 minutes.
func TestConcurrentClaimDedupAndAskOwnerSendFailureFastAbort(t *testing.T) {
	sendStarted := make(chan struct{}, 2)
	releaseSend := make(chan struct{})
	var hookOnce sync.Once

	bot := &monitorFakeBot{
		sentCh:    make(chan fakeCardEvent, 4),
		repliedCh: make(chan fakeCardEvent, 4),
	}
	bot.sendHook = func(_ string, _ map[string]any) error {
		hookOnce.Do(func() {
			sendStarted <- struct{}{}
			<-releaseSend
		})
		return nil
	}

	p := newGlobalApprovalPersona()
	p.plansByConv = map[string][]persona.TaskPlan{
		"":           {{ID: "plan_race_1", State: "pending", ConversationID: "ses_race_1", Tasks: []map[string]any{{"title": "并发测试计划"}}}},
		"ses_race_1": {{ID: "plan_race_1", State: "pending", ConversationID: "ses_race_1", Tasks: []map[string]any{{"title": "并发测试计划"}}}},
	}

	eng, st, _ := newMonitorTestEngine(t, bot, p)
	rec := store.TaskRecord{
		TaskID: "tsk_race_1", Title: "并发去重任务", ChatID: "oc_owner",
		RootMessageID: "om_root_race", PersonaSessionID: "ses_race_1", Status: "queued",
	}
	_ = st.UpsertTask(rec)

	syncDone := make(chan int, 1)
	go func() {
		syncDone <- eng.syncGlobalPersonaApprovals(t.Context(), time.Date(2026, 12, 24, 13, 0, 0, 0, time.Local))
	}()
	select {
	case <-sendStarted:
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("timed out waiting for global sync to enter SendCard")
	}

	if resolved := eng.handlePendingPlans(t.Context(), &rec, map[string]bool{}, ""); resolved {
		t.Fatalf("handlePendingPlans must not double-send while global sync holds atomic claim")
	}

	close(releaseSend)
	if sent := <-syncDone; sent != 1 {
		t.Fatalf("expected global sync to send exactly 1 card, got %d", sent)
	}
	bot.mu.Lock()
	totalCards := len(bot.sentCards) + len(bot.repliedCards)
	bot.mu.Unlock()
	if totalCards != 1 {
		t.Fatalf("expected strictly 1 total card across both paths, got %d", totalCards)
	}

	// R3-5B: askOwner ReplyCard failure MUST abort immediately (never hang 30 minutes) and leave plan retryable!
	botFail := &monitorFakeBot{failReply: true}
	pFail := newGlobalApprovalPersona()
	pFail.plansByConv = map[string][]persona.TaskPlan{
		"ses_send_fail": {{ID: "plan_send_fail", State: "pending", Tasks: []map[string]any{{"title": "发卡失败快退"}}}},
	}
	engFail, stFail, _ := newMonitorTestEngine(t, botFail, pFail)
	recFail := store.TaskRecord{
		TaskID: "tsk_send_fail", Title: "发卡失败测试", ChatID: "oc_owner",
		RootMessageID: "om_root_sf", PersonaSessionID: "ses_send_fail", Status: "running",
	}
	_ = stFail.UpsertTask(recFail)
	handled := map[string]bool{}

	abortDone := make(chan bool, 1)
	go func() {
		abortDone <- engFail.handlePendingPlans(t.Context(), &recFail, handled, "")
	}()
	select {
	case res := <-abortDone:
		if res || handled["plan_send_fail"] {
			t.Fatalf("askOwner send failure must return false and keep plan retryable, res=%v handled=%v", res, handled["plan_send_fail"])
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatalf("askOwner hung instead of aborting immediately when ReplyCard failed!")
	}
}

// P1-7, P1-8, R3-6, R3-7, R3-15:
// - StartTaskPlan / DismissTaskPlan / ResolveInteraction writeback failure recovery + real Card 2.0 retry buttons
// - Thread text reply waits for writeback (deferPatch) before patching green vs red retry
// - Concurrent duplicate button callbacks atomically deduplicated (zero double writeback / zero double patch)
// - 404/409 ErrPlanStateConflict & ErrPlanAlreadyHandled never falsely patch green confirmed
// - Unknown JSON schema response proven consumed via badSchemaServed channel (not time.Sleep)
func TestActiveTurnApprovalWritebackArbitrationThreadReplyAndConflictHandling(t *testing.T) {
	t.Run("start_dismiss_and_interaction_writeback_failure_with_real_retry_buttons", func(t *testing.T) {
		bot := &monitorFakeBot{
			repliedCh: make(chan fakeCardEvent, 12),
			patchedCh: make(chan fakeCardEvent, 12),
		}
		p := newGlobalApprovalPersona()
		p.plansByConv = map[string][]persona.TaskPlan{
			"agy-wb-1": {{PlanID: "plan_wb_start", Status: "awaiting_start", Tasks: []map[string]any{{"title": "写回失败恢复测试"}}}},
		}
		p.startErr = &persona.APIError{Kind: persona.ErrKindHTTP5xx, StatusCode: 502}

		eng, st, _ := newMonitorTestEngine(t, bot, p)
		rec := store.TaskRecord{
			TaskID: "tsk_wb", Title: "写回恢复", ChatID: "oc_owner",
			RootMessageID: "om_root_wb", PersonaSessionID: "agy-wb-1", Status: "running",
		}
		_ = st.UpsertTask(rec)
		handled := map[string]bool{}

		// 1. StartTaskPlan failure via button -> red retry card with real buttons, resolvedAny=false, handled cleared!
		done := make(chan bool, 1)
		go func() { done <- eng.handlePendingPlans(t.Context(), &rec, handled, "") }()
		cardEv := waitCardEvent(t, bot.repliedCh, 500*time.Millisecond, "start plan card")
		if err := eng.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_wb_fail", SenderOpenID: "ou_owner", ChatID: "oc_owner",
			MessageID: cardEv.msgID, Kind: "answer", QuestionID: "plan:plan_wb_start", Label: "确认启动（推荐）",
		}); err == nil {
			t.Fatalf("expected error on StartTaskPlan failure")
		}
		failPatch := waitCardEvent(t, bot.patchedCh, 500*time.Millisecond, "start fail patch")
		assertRetryButtonsPresent(t, failPatch.card, "plan:plan_wb_start", "确认启动（推荐）", "暂不启动")
		if resolved := <-done; resolved || handled["plan_wb_start"] {
			t.Fatalf("StartTaskPlan failure must return false and clear handled")
		}

		// 2. R3-7A: Thread text reply while StartTaskPlan STILL fails -> must patch red retry card (NOT green)!
		doneTextFail := make(chan bool, 1)
		go func() { doneTextFail <- eng.handlePendingPlans(t.Context(), &rec, handled, "") }()
		_ = waitCardEvent(t, bot.repliedCh, 500*time.Millisecond, "thread reply fail card")
		// Wait until pq.cardMsgID is recorded under lock before text reply so patch targets the card.
		deadline := time.Now().Add(300 * time.Millisecond)
		for time.Now().Before(deadline) {
			eng.mu.Lock()
			pq := eng.pendingQ["plan:plan_wb_start"]
			hasID := pq != nil && pq.cardMsgID != ""
			eng.mu.Unlock()
			if hasID {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !eng.tryAnswerPendingByTask(rec.TaskID, "确认启动") {
			t.Fatalf("expected tryAnswerPendingByTask to claim pending plan")
		}
		textFailPatch := waitCardEvent(t, bot.patchedCh, 500*time.Millisecond, "thread reply fail patch")
		assertRetryButtonsPresent(t, textFailPatch.card, "plan:plan_wb_start", "确认启动（推荐）", "暂不启动")
		if resolved := <-doneTextFail; resolved || handled["plan_wb_start"] {
			t.Fatalf("thread text reply failure must NOT mark resolved or handled")
		}

		// 3. Recover StartTaskPlan and retry via thread text reply -> succeeds and patches green!
		p.startErr = nil
		doneTextOK := make(chan bool, 1)
		go func() { doneTextOK <- eng.handlePendingPlans(t.Context(), &rec, handled, "") }()
		_ = waitCardEvent(t, bot.repliedCh, 500*time.Millisecond, "thread reply ok card")
		deadline = time.Now().Add(300 * time.Millisecond)
		for time.Now().Before(deadline) {
			eng.mu.Lock()
			pq := eng.pendingQ["plan:plan_wb_start"]
			hasID := pq != nil && pq.cardMsgID != ""
			eng.mu.Unlock()
			if hasID {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !eng.tryAnswerPendingByTask(rec.TaskID, "确认启动") {
			t.Fatalf("expected tryAnswerPendingByTask retry to succeed")
		}
		textOKPatch := waitCardEvent(t, bot.patchedCh, 500*time.Millisecond, "thread reply ok patch")
		rawOK, _ := json.Marshal(textOKPatch.card)
		if !strings.Contains(string(rawOK), "已确认") {
			t.Fatalf("expected green confirmed card after thread reply writeback success, got: %s", rawOK)
		}
		if resolved := <-doneTextOK; !resolved || !handled["plan_wb_start"] || len(p.startedPlan) != 1 {
			t.Fatalf("expected retry resolved with StartTaskPlan=1, resolved=%v started=%v", resolved, p.startedPlan)
		}

		// 4. R3-7B: Interaction writeback failure in handlePendingInteractions -> red retry card, handled cleared, retries cleanly!
		p.mu.Lock()
		p.interactions = []persona.Interaction{{ID: "ix_turn_fail", SessionID: "agy-wb-1", Kind: "question", Summary: "确认发布"}}
		p.resolveErr = &persona.APIError{Kind: persona.ErrKindHTTP5xx, StatusCode: 500}
		p.mu.Unlock()
		ixHandled := map[string]bool{}
		ixDoneFail := make(chan bool, 1)
		go func() { ixDoneFail <- eng.handlePendingInteractions(t.Context(), &rec, ixHandled, "") }()
		ixEv := waitCardEvent(t, bot.repliedCh, 500*time.Millisecond, "ix fail card")
		if err := eng.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_ix_fail", SenderOpenID: "ou_owner", ChatID: "oc_owner",
			MessageID: ixEv.msgID, Kind: "answer", QuestionID: "ix_turn_fail", Label: "允许继续",
		}); err == nil {
			t.Fatalf("expected HandleCardAction error when ResolveInteraction fails")
		}
		ixFailPatch := waitCardEvent(t, bot.patchedCh, 500*time.Millisecond, "ix fail patch")
		assertRetryButtonsPresent(t, ixFailPatch.card, "ix_turn_fail", "允许继续", "拒绝")
		if resolved := <-ixDoneFail; resolved || ixHandled["ix_turn_fail"] {
			t.Fatalf("ResolveInteraction failure must return false and clear handled")
		}

		p.mu.Lock()
		p.resolveErr = nil
		p.mu.Unlock()
		ixDoneOK := make(chan bool, 1)
		go func() { ixDoneOK <- eng.handlePendingInteractions(t.Context(), &rec, ixHandled, "") }()
		ixEv2 := waitCardEvent(t, bot.repliedCh, 500*time.Millisecond, "ix retry card")
		if err := eng.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_ix_ok", SenderOpenID: "ou_owner", ChatID: "oc_owner",
			MessageID: ixEv2.msgID, Kind: "answer", QuestionID: "ix_turn_fail", Label: "允许继续",
		}); err != nil {
			t.Fatalf("expected ResolveInteraction retry to succeed, got %v", err)
		}
		_ = waitCardEvent(t, bot.patchedCh, 500*time.Millisecond, "ix ok patch")
		if resolved := <-ixDoneOK; !resolved || p.resolvedIx["ix_turn_fail"] == nil {
			t.Fatalf("expected ResolveInteraction retry resolved")
		}
	})

	// R3-6: Concurrent duplicate button callbacks atomically deduplicated (zero gap between pendingQ delete and resolvingQIDs).
	t.Run("concurrent_duplicate_callbacks_deduplicated", func(t *testing.T) {
		bot := &monitorFakeBot{
			repliedCh: make(chan fakeCardEvent, 4),
			patchedCh: make(chan fakeCardEvent, 4),
		}
		startEntered := make(chan struct{}, 2)
		releaseStart := make(chan struct{})
		var startOnce sync.Once
		p := newGlobalApprovalPersona()
		p.plansByConv = map[string][]persona.TaskPlan{
			"agy-dup-cb": {{ID: "plan_dup_cb", State: "pending", Tasks: []map[string]any{{"title": "双点防重"}}}},
		}
		p.startPlanHook = func(_ string) {
			startOnce.Do(func() {
				startEntered <- struct{}{}
				<-releaseStart
			})
		}

		eng, st, _ := newMonitorTestEngine(t, bot, p)
		rec := store.TaskRecord{
			TaskID: "tsk_dup_cb", Title: "双点去重", ChatID: "oc_owner",
			RootMessageID: "om_root_dcb", PersonaSessionID: "agy-dup-cb", Status: "running",
		}
		_ = st.UpsertTask(rec)

		done := make(chan bool, 1)
		go func() { done <- eng.handlePendingPlans(t.Context(), &rec, map[string]bool{}, "") }()
		cardEv := waitCardEvent(t, bot.repliedCh, 500*time.Millisecond, "dup cb card")

		cb1 := make(chan error, 1)
		go func() {
			cb1 <- eng.HandleCardAction(t.Context(), CardAction{
				EventID: "ev_dcb_1", SenderOpenID: "ou_owner", ChatID: "oc_owner",
				MessageID: cardEv.msgID, Kind: "answer", QuestionID: "plan:plan_dup_cb", Label: "确认启动（推荐）",
			})
		}()
		select {
		case <-startEntered:
		case <-time.After(500 * time.Millisecond):
			t.Fatalf("timed out waiting for StartTaskPlan entry")
		}

		// Second concurrent click with a DIFFERENT EventID while first writeback is in flight MUST be rejected cleanly!
		if err := eng.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_dcb_2", SenderOpenID: "ou_owner", ChatID: "oc_owner",
			MessageID: cardEv.msgID, Kind: "answer", QuestionID: "plan:plan_dup_cb", Label: "确认启动（推荐）",
		}); err != nil {
			t.Fatalf("concurrent duplicate callback should return nil, got %v", err)
		}

		close(releaseStart)
		if err := <-cb1; err != nil {
			t.Fatalf("primary callback failed: %v", err)
		}
		if resolved := <-done; !resolved {
			t.Fatalf("expected handlePendingPlans resolved")
		}
		if len(p.startedPlan) != 1 {
			t.Fatalf("expected strictly 1 StartTaskPlan call, got %d (%v)", len(p.startedPlan), p.startedPlan)
		}
		bot.mu.Lock()
		if len(bot.patchedCards) != 1 {
			bot.mu.Unlock()
			t.Fatalf("expected strictly 1 card patch, got %d", len(bot.patchedCards))
		}
		bot.mu.Unlock()
	})

	// R3-7C: 404/409 contradictory state conflict patches neutral/warn card (NEVER green confirmed) & returns ErrPlanStateConflict.
	t.Run("plan_409_contradictory_terminal_state_does_not_lie_green", func(t *testing.T) {
		bot := &monitorFakeBot{
			sentCh:    make(chan fakeCardEvent, 4),
			patchedCh: make(chan fakeCardEvent, 4),
		}
		p := newGlobalApprovalPersona()
		p.plansByConv = map[string][]persona.TaskPlan{
			"": {{ID: "plan_conflict", State: "pending", ConversationID: "conv_c1", Tasks: []map[string]any{{"title": "冲突测试"}}}},
			"conv_c1": {
				{ID: "plan_conflict", State: "pending", ConversationID: "conv_c1", Tasks: []map[string]any{{"title": "冲突测试"}}},
			},
		}
		eng, _, _ := newMonitorTestEngine(t, bot, p)
		if sent := eng.RunMonitorTick(t.Context(), time.Date(2026, 12, 24, 15, 0, 0, 0, time.Local)); sent != 1 {
			t.Fatalf("expected 1 plan sent, got %d", sent)
		}
		sentEv := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "conflict plan card")

		// Plan was dismissed in Persona Desktop -> StartTaskPlan returns 409 ErrPlanAlreadyHandled, refined via conv_c1 to ErrPlanStateConflict!
		p.mu.Lock()
		p.startErr = &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: 409, Cause: persona.ErrPlanAlreadyHandled}
		p.plansByConv["conv_c1"] = []persona.TaskPlan{{ID: "plan_conflict", State: "dismissed"}}
		p.mu.Unlock()

		err := eng.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_conflict_1", SenderOpenID: "ou_owner", ChatID: "oc_owner",
			MessageID: sentEv.msgID, Kind: "answer", QuestionID: "plan:plan_conflict", Label: "确认启动（推荐）",
		})
		if !errors.Is(err, persona.ErrPlanStateConflict) {
			t.Fatalf("expected ErrPlanStateConflict when starting dismissed plan, got %v", err)
		}
		patchEv := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "conflict patch")
		raw, _ := json.Marshal(patchEv.card)
		if strings.Contains(string(raw), "已同步提交给 Persona") || !strings.Contains(string(raw), "状态已变更") {
			t.Fatalf("contradictory 409 must patch conflict notice (never green confirmed), got: %s", raw)
		}
		if len(eng.snapshotGlobalApprovalsState().Items) != 0 {
			t.Fatalf("terminal conflict record should be pruned from tracked state")
		}
	})

	// R3-15 & P1-3: Unknown JSON schema response proven consumed via badSchemaServed channel (ZERO time.Sleep!).
	t.Run("unknown_json_schema_consumed_signal_does_not_abort_askOwner", func(t *testing.T) {
		var mu sync.Mutex
		returnBadSchema := false
		badSchemaServed := make(chan struct{}, 8)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/task-plans":
				mu.Lock()
				bad := returnBadSchema
				mu.Unlock()
				if bad {
					_, _ = w.Write([]byte(`{"unexpected_wrapper":[]}`))
					select {
					case badSchemaServed <- struct{}{}:
					default:
					}
					return
				}
				_, _ = w.Write([]byte(`{"plans":[{"id":"plan_http_1","state":"pending","tasks":[{"title":"HTTP计划"}]}]}`))
			case "/api/v1/task-plans/plan_http_1/start":
				_, _ = w.Write([]byte(`{"ok":true}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		cli, err := persona.NewClient(srv.URL, "tok_test")
		if err != nil {
			t.Fatal(err)
		}
		bot := &monitorFakeBot{
			repliedCh: make(chan fakeCardEvent, 4),
			patchedCh: make(chan fakeCardEvent, 4),
		}
		eng, st, _ := newMonitorTestEngine(t, bot, cli)
		rec := store.TaskRecord{
			TaskID: "tsk_http_schema", Title: "结构错误保护", ChatID: "oc_owner",
			RootMessageID: "om_root_http", PersonaSessionID: "ses_http_1", Status: "running",
		}
		_ = st.UpsertTask(rec)

		done := make(chan bool, 1)
		go func() { done <- eng.handlePendingPlans(t.Context(), &rec, map[string]bool{}, "") }()
		cardEv := waitCardEvent(t, bot.repliedCh, 500*time.Millisecond, "http plan card")

		mu.Lock()
		returnBadSchema = true
		mu.Unlock()
		// Wait deterministically for 2 bad-schema polls to be served and consumed by askOwner!
		for i := 0; i < 2; i++ {
			select {
			case <-badSchemaServed:
			case res := <-done:
				t.Fatalf("unknown JSON schema prematurely aborted askOwner (res=%v)", res)
			case <-time.After(1 * time.Second):
				t.Fatalf("timed out waiting for bad-schema poll #%d", i+1)
			}
		}
		// Prove askOwner is STILL waiting after consuming bad schema responses.
		select {
		case res := <-done:
			t.Fatalf("askOwner exited after consuming unknown schema (res=%v)", res)
		default:
		}

		if err := eng.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_http_ok", SenderOpenID: "ou_owner", ChatID: "oc_owner",
			MessageID: cardEv.msgID, Kind: "answer", QuestionID: "plan:plan_http_1", Label: "确认启动（推荐）",
		}); err != nil {
			t.Fatalf("HandleCardAction failed: %v", err)
		}
		_ = waitCardEvent(t, bot.patchedCh, 500*time.Millisecond, "http plan confirmed patch")
		if resolved := <-done; !resolved {
			t.Fatalf("expected handlePendingPlans resolved after owner click")
		}
	})
}

// R3-8: context.Canceled on StartConversation MUST NOT trigger standalone runner fallback!
func TestContextCanceledDoesNotTriggerStandaloneFallback(t *testing.T) {
	bot := &monitorFakeBot{}
	p := newGlobalApprovalPersona()
	p.startConvErr = &persona.APIError{Kind: persona.ErrKindCanceled, Cause: context.Canceled}

	eng, st, cfg := newMonitorTestEngine(t, bot, p)
	cfg.Execution.Mode = "auto_fallback"
	sa := &countingStandaloneRunner{}
	eng.SetStandaloneRunner(sa)

	if IsPersonaUnavailableError(p.startConvErr) {
		t.Fatalf("context.Canceled APIError MUST NOT satisfy IsPersonaUnavailableError")
	}
	if ok, _ := IsRecoverableQuotaOrProviderError("error", "", p.startConvErr); ok {
		t.Fatalf("context.Canceled APIError MUST NOT satisfy IsRecoverableQuotaOrProviderError")
	}

	rec := store.TaskRecord{
		TaskID: "tsk_cancel_no_fb", Title: "取消禁降级", Prompt: "测试取消",
		ChatID: "oc_owner", Status: "queued", CreatedAt: time.Now(),
	}
	_ = st.UpsertTask(rec)
	eng.wg.Add(1)
	eng.runDispatchedTask(rec)

	if sa.calls.Load() != 0 {
		t.Fatalf("context.Canceled triggered standalone fallback! calls=%d", sa.calls.Load())
	}
	finalRec, _ := st.GetTask(rec.TaskID)
	if finalRec.Status != "stopped" {
		t.Fatalf("expected canceled task status=stopped, got %q", finalRec.Status)
	}
}

// P1-9, R3-9 & R3-15: Zero free text AND zero raw IDs in audit & stderr, plus asserting err==nil and resolve hit.
func TestAuditAndStderrZeroSensitiveLeakIncludingIDsAndExactCooldownBoundary(t *testing.T) {
	secrets := []string{
		"SYNTH_ERR_BODY_SECRET_101",
		"SYNTH_MSG_BODY_SECRET_102",
		"SYNTH_RAW_STATE_SECRET_103A",
		"SYNTH_RAW_STATE_SECRET_103B",
		"SYNTH_RAW_KEY_SECRET_104",
		"SYNTH_PLAN_TITLE_SECRET_105",
		"SYNTH_TASK_TITLE_SECRET_106",
		"SYNTH_IX_SUMMARY_SECRET_107",
		"SYNTH_ANS_SECRET_108",
		"SYNTH_TODO_TITLE_SECRET_109",
		"SYNTH_IX_ID_SECRET_110",
		"SYNTH_PLAN_ID_SECRET_111",
		"SYNTH_TODO_ID_SECRET_112",
		"SYNTH_KIND_SECRET_113",
	}

	var mu sync.Mutex
	mysteryState := "SYNTH_RAW_STATE_SECRET_103A"
	var resolveHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/interactions":
			_, _ = w.Write([]byte(`{"interactions":[{"id":"SYNTH_IX_ID_SECRET_110","session_id":"sup_sec","kind":"question","summary":"SYNTH_IX_SUMMARY_SECRET_107"}]}`))
		case "/api/v1/interactions/SYNTH_IX_ID_SECRET_110/resolve":
			resolveHits.Add(1)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/v1/tasks":
			_, _ = w.Write([]byte(`{"tasks":[{"id":"SYNTH_TODO_ID_SECRET_112","title":"SYNTH_TODO_TITLE_SECRET_109","phase":"needs_you","needs":{"kind":"decision","since":"2026-12-24T01:00:00Z"}}]}`))
		case "/api/v1/tasks/SYNTH_TODO_ID_SECRET_112":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"SYNTH_ERR_BODY_SECRET_101"}`))
		case "/api/v1/sessions":
			_, _ = w.Write([]byte(`{"sessions":[{"session_id":"sup_sec","machine_id":"mac_1","assistant":true,"updated_at":"2026-12-24T10:00:00Z"}]}`))
		case "/api/v1/task-plans":
			if r.URL.Query().Get("conversation") == "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"message":"SYNTH_MSG_BODY_SECRET_102"}`))
				return
			}
			mu.Lock()
			ms := mysteryState
			mu.Unlock()
			_, _ = w.Write([]byte(fmt.Sprintf(`{"plans":[
				{"id":"SYNTH_PLAN_ID_SECRET_111","state":"pending","title":"SYNTH_PLAN_TITLE_SECRET_105","tasks":[{"title":"SYNTH_TASK_TITLE_SECRET_106"}]},
				{"id":"plan_sec_mystery","state":%q,"SYNTH_RAW_KEY_SECRET_104":"secret","tasks":[{"title":"SYNTH_TASK_TITLE_SECRET_106"}]}
			]}`, ms)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli, err := persona.NewClient(srv.URL, "tok_test")
	if err != nil {
		t.Fatal(err)
	}
	bot := &monitorFakeBot{}
	eng, st, _ := newMonitorTestEngine(t, bot, cli)
	t0 := time.Date(2026, 12, 24, 14, 0, 0, 0, time.Local)

	stderrOut := captureStderr(t, func() {
		_ = eng.RunMonitorTick(t.Context(), t0)
		// Also test unwhitelisted APIError.Kind sanitization!
		eng.auditGlobalApprovalError("SYNTH_IX_ID_SECRET_110", &persona.APIError{Kind: persona.ErrorKind("SYNTH_KIND_SECRET_113")})

		// R3-15: Assert HandleCardAction succeeds (err == nil) AND actually hit /resolve!
		if err := eng.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_sec_ans", SenderOpenID: "ou_owner", ChatID: "oc_owner",
			Kind: "answer", QuestionID: "SYNTH_IX_ID_SECRET_110", MessageID: eng.snapshotGlobalApprovalsState().Items["ix:SYNTH_IX_ID_SECRET_110"].CardMsgID, Label: "SYNTH_ANS_SECRET_108",
		}); err != nil {
			t.Errorf("HandleCardAction for sensitive answer failed: %v", err)
		}
		if resolveHits.Load() != 1 {
			t.Errorf("expected /resolve hit once, got %d", resolveHits.Load())
		}

		// Tick 2 at +9m59s with DIFFERENT unknown raw state -> still throttled!
		mu.Lock()
		mysteryState = "SYNTH_RAW_STATE_SECRET_103B"
		mu.Unlock()
		_ = eng.RunMonitorTick(t.Context(), t0.Add(9*time.Minute+59*time.Second))
		if got := len(countAuditsByKind(st, "global_plan_schema_diag")); got != 1 {
			t.Errorf("varying unknown raw state bypassed 10m rate limit! got %d diag audits at +9m59s", got)
		}
		if got := len(countAuditsByKind(st, "global_approval_poll_error")); got != 2 {
			t.Errorf("expected 2 poll error audits at +9m59s, got %d", got)
		}

		// Tick 3 at exact 10m00s -> allowed again!
		_ = eng.RunMonitorTick(t.Context(), t0.Add(10*time.Minute))
		if got := len(countAuditsByKind(st, "global_plan_schema_diag")); got != 2 {
			t.Errorf("expected schema diag allowed at exact 10m00s boundary, got %d", got)
		}
		if got := len(countAuditsByKind(st, "global_approval_poll_error")); got != 4 {
			t.Errorf("expected poll error audits renewed at exact 10m00s boundary, got %d", got)
		}
	})

	var auditBuf strings.Builder
	for _, a := range st.ListAudit(300) {
		auditBuf.WriteString(a.Kind + ":" + a.Message + "\n")
	}
	auditText := auditBuf.String()
	for _, secret := range secrets {
		if strings.Contains(auditText, secret) {
			t.Fatalf("audit leaked synthetic secret %q:\n%s", secret, auditText)
		}
		if strings.Contains(stderrOut, secret) {
			t.Fatalf("stderr leaked synthetic secret %q:\n%s", secret, stderrOut)
		}
	}
	if !strings.Contains(stderrOut, "known_keys=[id,state,tasks]") || !strings.Contains(stderrOut, "unknown_keys=1") {
		t.Fatalf("expected whitelisted keys & unknown_keys count in stderr diagnostic, got:\n%s", stderrOut)
	}
}

// P2-12, R3-5A, R3-12, R3-15:
// - Slow sync copies STALE pending snapshot BEFORE blocking (afterSnapshotHook) -> callback resolves -> unblocked slow sync does NOT resurrect or duplicate card!
// - Same-round GetTask BOTH success and failure cached by task ID (1 GetTask call total, never 2)!
// - External resolution PatchCard failure persists PendingExternalPatch=true, forbids writeback while pending, retries & clears on next tick!
func TestSlowSyncStaleSnapshotNoResurrectionGetTaskErrorCacheAndDurableExternalPatchRetry(t *testing.T) {
	bot := &monitorFakeBot{
		sentCh:    make(chan fakeCardEvent, 8),
		patchedCh: make(chan fakeCardEvent, 8),
	}
	p := newGlobalApprovalPersona()
	p.plans = []persona.TaskPlan{
		{ID: "plan_tracked_fast", State: "pending", ConversationID: "sup_fast", Tasks: []map[string]any{{"title": "已推计划"}}},
	}

	eng, _, _ := newMonitorTestEngine(t, bot, p)
	t0 := time.Date(2026, 12, 24, 15, 0, 0, 0, time.Local)
	eng.nowFn = func() time.Time { return t0 }
	if sent := eng.RunMonitorTick(t.Context(), t0); sent != 1 {
		t.Fatalf("expected initial plan card sent, got %d", sent)
	}
	_ = waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "initial plan card")

	// R3-15: Block AFTER copying stale pending snapshot (listPlanAfterSnap) so slow sync returns STALE pending after callback finishes!
	syncEntered := make(chan struct{}, 1)
	releaseSync := make(chan struct{})
	var blockOnce sync.Once
	p.mu.Lock()
	p.planErrByConv[""] = &persona.APIError{Kind: persona.ErrKindHTTP4xx, StatusCode: 400}
	p.plansByConv = map[string][]persona.TaskPlan{
		"sup_fast": {{ID: "plan_tracked_fast", State: "pending", Tasks: []map[string]any{{"title": "已推计划"}}}},
	}
	// Include 2 needs_you tasks: one succeeds (reused) and one FAILS GetTask (error ALSO reused within same round!).
	p.tasks = []persona.TaskSummary{
		{ID: "todo_reuse_ok", Title: "成功复用", Phase: "needs_you", UpdatedAt: "2026-12-24T15:00:00Z", Needs: &persona.TaskNeeds{Kind: "decision", Since: "2026-12-24T15:00:00Z"}},
		{ID: "todo_reuse_err", Title: "失败复用", Phase: "needs_you", UpdatedAt: "2026-12-24T15:00:00Z", Needs: &persona.TaskNeeds{Kind: "decision", Since: "2026-12-24T15:00:00Z"}},
	}
	dReuse := &persona.TaskDetail{}
	dReuse.Task.ID = "todo_reuse_ok"
	dReuse.Task.Supervision = &persona.TaskSupervision{
		Supervisor: "sup_reuse",
		Reviews:    []persona.TaskReview{{Verdict: "needs_user", Headline: "复用测试", Options: []persona.TaskReviewOption{{Label: "同意"}}}},
	}
	p.taskDetails["todo_reuse_ok"] = dReuse
	// todo_reuse_err intentionally absent -> GetTask returns error!
	p.sessions = []persona.SessionSummary{{SessionID: "sup_reuse", MachineID: "mac_1", Status: "idle"}}
	p.listPlanAfterSnap = func(sid string) {
		if sid == "sup_fast" {
			blockOnce.Do(func() {
				syncEntered <- struct{}{}
				<-releaseSync
			})
		}
	}
	p.mu.Unlock()

	t1 := t0.Add(30 * time.Second)
	eng.nowFn = func() time.Time { return t1 }
	syncDone := make(chan int, 1)
	go func() { syncDone <- eng.RunMonitorTick(t.Context(), t1) }()

	select {
	case <-syncEntered:
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("timed out waiting for slow sync to copy stale pending snapshot")
	}

	// While slow sync holds stale pending snapshot, HandleCardAction completes immediately (<250ms)!
	cbDone := make(chan error, 1)
	go func() {
		cbDone <- eng.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_fast_cb", SenderOpenID: "ou_owner", ChatID: "oc_owner",
			Kind: "answer", QuestionID: "plan:plan_tracked_fast", MessageID: eng.snapshotGlobalApprovalsState().Items["plan:plan_tracked_fast"].CardMsgID, Label: "确认启动（推荐）",
		})
	}()
	select {
	case err := <-cbDone:
		if err != nil {
			t.Fatalf("HandleCardAction failed during slow sync: %v", err)
		}
	case <-time.After(250 * time.Millisecond):
		t.Fatalf("HandleCardAction was BLOCKED by slow syncGlobalPersonaApprovals!")
	}
	_ = waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "fast callback patch")

	// Release slow sync carrying STALE pending snapshot -> MUST NOT resurrect or re-send plan_tracked_fast!
	close(releaseSync)
	<-syncDone

	stAfter := eng.snapshotGlobalApprovalsState()
	if _, resurrected := stAfter.Items["plan:plan_tracked_fast"]; resurrected {
		t.Fatalf("stale pending snapshot resurrected resolved plan_tracked_fast!")
	}
	// Verify BOTH success (todo_reuse_ok) AND error (todo_reuse_err) GetTask were called ONLY ONCE in this round!
	p.mu.Lock()
	okCalls, errCalls := 0, 0
	for _, tid := range p.getTaskCalls {
		if tid == "todo_reuse_ok" {
			okCalls++
		}
		if tid == "todo_reuse_err" {
			errCalls++
		}
	}
	p.mu.Unlock()
	if okCalls != 1 || errCalls != 1 {
		t.Fatalf("expected GetTask called once each for success & failure reuse, got ok=%d err=%d (%v)", okCalls, errCalls, p.getTaskCalls)
	}

	// R3-12C: Durable external resolution patch retry (forbids Persona writeback while pending patch)!
	botPatch := &monitorFakeBot{
		sentCh:    make(chan fakeCardEvent, 4),
		patchedCh: make(chan fakeCardEvent, 4),
	}
	pPatch := newGlobalApprovalPersona()
	pPatch.plans = []persona.TaskPlan{{ID: "plan_ext_retry", State: "pending", ConversationID: "sup_p1", Tasks: []map[string]any{{"title": "外部改卡重试"}}}}
	pPatch.sessions = []persona.SessionSummary{{SessionID: "sup_p1", MachineID: "mac_1", Assistant: true}}
	engPatch, _, _ := newMonitorTestEngine(t, botPatch, pPatch)
	if sent := engPatch.RunMonitorTick(t.Context(), t0); sent != 1 {
		t.Fatalf("expected 1 card sent, got %d", sent)
	}
	sentEv := waitCardEvent(t, botPatch.sentCh, 300*time.Millisecond, "ext retry initial card")

	// External resolution happens while PatchCard fails -> record stays persisted with PendingExternalPatch=true!
	pPatch.plans = nil
	botPatch.mu.Lock()
	botPatch.failPatchErr = errors.New("lark patch timeout")
	botPatch.mu.Unlock()
	_ = engPatch.RunMonitorTick(t.Context(), t0.Add(1*time.Minute))

	pendingRec, exists := engPatch.snapshotGlobalApprovalsState().Items["plan:plan_ext_retry"]
	if !exists || !pendingRec.PendingExternalPatch {
		t.Fatalf("expected failed external PatchCard persisted with PendingExternalPatch=true, got exists=%v rec=%+v", exists, pendingRec)
	}

	// Clicking button while PendingExternalPatch=true MUST NOT call StartTaskPlan!
	if err := engPatch.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_click_during_pending_patch", SenderOpenID: "ou_owner", ChatID: "oc_owner",
		MessageID: sentEv.msgID, Kind: "answer", QuestionID: "plan:plan_ext_retry", Label: "确认启动（推荐）",
	}); err != nil {
		t.Fatalf("click during pending external patch should return nil, got %v", err)
	}
	if len(pPatch.startedPlan) != 0 {
		t.Fatalf("click during PendingExternalPatch MUST NOT call StartTaskPlan, got %v", pPatch.startedPlan)
	}

	// PatchCard recovers on next tick -> patches green external-resolved and deletes persisted record!
	botPatch.mu.Lock()
	botPatch.failPatchErr = nil
	botPatch.mu.Unlock()
	_ = engPatch.RunMonitorTick(t.Context(), t0.Add(2*time.Minute))
	pEv := waitCardEvent(t, botPatch.patchedCh, 300*time.Millisecond, "recovered external patch")
	if pEv.msgID != sentEv.msgID {
		t.Fatalf("expected recovered patch on %q, got %q", sentEv.msgID, pEv.msgID)
	}
	if len(engPatch.snapshotGlobalApprovalsState().Items) != 0 {
		t.Fatalf("expected record deleted after PatchCard retry succeeded")
	}
}

// P2-13, R3-12 & P2-15:
// - Duplicate inline supervisors don't starve unknown task
// - Summary with ONLY origin Conversation (no ExplicitSupervisor) STILL queries GetTask to discover supervision.supervisor!
// - Exact 5m cache boundary (+4m59s hit, +5m00s expired) + UpdatedAt invalidation
// - Hardcoded cap=12 with cursor rotation AND reserved new-candidate slots even when tracked conversations >= 12!
func TestTaskDetailBudgetOriginFetchCursorRotationAndTracked12Reservation(t *testing.T) {
	const wantSessionCap = 12 // Hardcoded independently of production constants!

	t.Run("duplicate_inline_supervisors_and_origin_only_summary_still_fetches_detail", func(t *testing.T) {
		bot := &monitorFakeBot{}
		p := newGlobalApprovalPersona()
		p.planErrByConv[""] = &persona.APIError{Kind: persona.ErrKindHTTP4xx, StatusCode: 400}

		for i := 1; i <= 10; i++ {
			p.tasks = append(p.tasks, persona.TaskSummary{
				ID: fmt.Sprintf("todo_inline_%02d", i), Title: "共享督办任务", Phase: "working",
				Supervisor: "sup_shared", UpdatedAt: fmt.Sprintf("2026-12-24T12:%02d:00Z", i),
			})
		}
		// Task #11 has ONLY origin Conversation (NO ExplicitSupervisor!) -> MUST still call GetTask to find real supervision.supervisor!
		p.tasks = append(p.tasks, persona.TaskSummary{
			ID: "todo_origin_only_11", Title: "仅有来源无督办摘要", Phase: "working",
			Conversation: "origin_chat_11", UpdatedAt: "2026-12-24T10:00:00Z",
		})
		d11 := &persona.TaskDetail{}
		d11.Task.ID = "todo_origin_only_11"
		d11.Task.Supervision = &persona.TaskSupervision{Supervisor: "sup_real_from_detail_11"}
		p.taskDetails["todo_origin_only_11"] = d11
		p.plansByConv = map[string][]persona.TaskPlan{
			"sup_real_from_detail_11": {{ID: "plan_11", State: "pending", Tasks: []map[string]any{{"title": "从详情发现的真实督办计划"}}}},
		}

		eng, _, _ := newMonitorTestEngine(t, bot, p)
		t0 := time.Date(2026, 12, 24, 16, 0, 0, 0, time.Local)
		if sent := eng.RunMonitorTick(t.Context(), t0); sent != 1 {
			t.Fatalf("expected task #11 supervisor plan forwarded without starvation, got %d", sent)
		}
		p.mu.Lock()
		calls := append([]string(nil), p.getTaskCalls...)
		p.mu.Unlock()
		if len(calls) != 1 || calls[0] != "todo_origin_only_11" {
			t.Fatalf("expected GetTask called once for todo_origin_only_11, got %v", calls)
		}

		// Exact 5-minute cache boundary (+4m59s HIT, +5m00s EXPIRED) and UpdatedAt change invalidation!
		_ = eng.RunMonitorTick(t.Context(), t0.Add(4*time.Minute+59*time.Second))
		p.mu.Lock()
		if len(p.getTaskCalls) != 1 {
			p.mu.Unlock()
			t.Fatalf("expected cache HIT at +4m59s, got %d GetTask calls", len(p.getTaskCalls))
		}
		p.mu.Unlock()

		_ = eng.RunMonitorTick(t.Context(), t0.Add(5*time.Minute))
		p.mu.Lock()
		if len(p.getTaskCalls) != 2 {
			p.mu.Unlock()
			t.Fatalf("expected cache EXPIRED at exact +5m00s boundary, got %d GetTask calls", len(p.getTaskCalls))
		}
		p.mu.Unlock()

		p.mu.Lock()
		p.tasks[10].UpdatedAt = "2026-12-24T16:05:10Z"
		p.mu.Unlock()
		_ = eng.RunMonitorTick(t.Context(), t0.Add(5*time.Minute+30*time.Second))
		p.mu.Lock()
		if len(p.getTaskCalls) != 3 {
			p.mu.Unlock()
			t.Fatalf("expected UpdatedAt change to invalidate cache immediately, got %d GetTask calls", len(p.getTaskCalls))
		}
		p.mu.Unlock()
	})

	t.Run("over_12_sessions_hardcoded_cap_rotation_and_12_tracked_still_reserves_new_slot", func(t *testing.T) {
		bot := &monitorFakeBot{}
		p := newGlobalApprovalPersona()
		p.planErrByConv[""] = &persona.APIError{Kind: persona.ErrKindHTTP4xx, StatusCode: 400}
		p.plansByConv = map[string][]persona.TaskPlan{}

		// Seed 12 already-tracked plan conversations + 1 BRAND NEW 13th conversation holding a pending plan!
		eng, _, _ := newMonitorTestEngine(t, bot, p)
		base := time.Date(2026, 12, 24, 16, 30, 0, 0, time.Local)
		for i := 1; i <= 12; i++ {
			cid := fmt.Sprintf("tracked-conv-%02d", i)
			pid := fmt.Sprintf("plan_tracked_%02d", i)
			p.plansByConv[cid] = []persona.TaskPlan{{ID: pid, State: "pending", ConversationID: cid, Tasks: []map[string]any{{"title": "常驻计划"}}}}
			eng.commitGlobalApprovalSent("plan:"+pid, globalApprovalRecord{
				Key: "plan:" + pid, Kind: "plan", QuestionID: "plan:" + pid,
				Title: "常驻计划", ChatID: "oc_owner", CardMsgID: "om_" + pid, ConversationID: cid, SentAt: base,
			})
		}
		// 13th new session in assistant list!
		p.sessions = []persona.SessionSummary{
			{SessionID: "brand-new-conv-13", MachineID: "mac_1", Assistant: true, Status: "idle", UpdatedAt: "2026-12-24T16:30:00Z"},
		}
		p.plansByConv["brand-new-conv-13"] = []persona.TaskPlan{
			{ID: "plan_new_13", State: "pending", Tasks: []map[string]any{{"title": "第13个新会话绝不饥饿"}}},
		}

		// Tick 1 MUST reserve a rotation slot for brand-new-conv-13 while keeping per-conv calls <= 12!
		if sent := eng.RunMonitorTick(t.Context(), base); sent != 1 {
			t.Fatalf("expected 13th new session discovered despite 12 tracked sessions, got sent=%d", sent)
		}
		p.mu.Lock()
		t1Calls := 0
		for _, cid := range p.listPlanCalls {
			if cid != "" {
				t1Calls++
			}
		}
		p.mu.Unlock()
		if t1Calls != wantSessionCap {
			t.Fatalf("expected hardcoded cap=%d per-conv calls, got %d", wantSessionCap, t1Calls)
		}
		if _, ok := eng.snapshotGlobalApprovalsState().Items["plan:plan_new_13"]; !ok {
			t.Fatalf("expected plan_new_13 discovered and tracked on Tick 1")
		}
	})
}

func TestGlobalApprovalsExternalResolutionAndTransientErrorSafetyAndReminder(t *testing.T) {
	bot := &monitorFakeBot{
		sentCh:    make(chan fakeCardEvent, 4),
		patchedCh: make(chan fakeCardEvent, 4),
	}
	p := newGlobalApprovalPersona()
	p.interactions = []persona.Interaction{
		{ID: "ix_ext", SessionID: "ses_bg", Kind: "question", Summary: "外端处理测试"},
	}

	eng, _, _ := newMonitorTestEngine(t, bot, p)
	base := time.Date(2026, 12, 24, 11, 30, 0, 0, time.Local)
	if sent := eng.RunMonitorTick(t.Context(), base); sent != 1 {
		t.Fatalf("expected 1 initial card, got %d", sent)
	}
	initEv := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "initial ix_ext card")

	p.ixErr = &persona.APIError{Kind: persona.ErrKindNetwork}
	if sent := eng.RunMonitorTick(t.Context(), base.Add(1*time.Minute)); sent != 0 {
		t.Fatalf("expected 0 sends on API error, got %d", sent)
	}
	bot.mu.Lock()
	if len(bot.patchedCards) != 0 {
		bot.mu.Unlock()
		t.Fatalf("API error must NOT patch card as externally resolved")
	}
	bot.mu.Unlock()

	p.ixErr = nil
	if sent := eng.RunMonitorTick(t.Context(), base.Add(11*time.Minute)); sent != 1 {
		t.Fatalf("expected 1 approval reminder after 11m, got %d", sent)
	}
	if sent := eng.RunMonitorTick(t.Context(), base.Add(16*time.Minute)); sent != 0 {
		t.Fatalf("expected 0 reminders within 30m cooldown, got %d", sent)
	}

	p.interactions = nil
	_ = eng.RunMonitorTick(t.Context(), base.Add(17*time.Minute))
	pEv := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "external ix_ext resolution patch")
	if pEv.msgID != initEv.msgID {
		t.Fatalf("expected patch on original msgID %q, got %q", initEv.msgID, pEv.msgID)
	}
	patchedRaw, _ := json.Marshal(pEv.card)
	if !strings.Contains(string(patchedRaw), "已在 Persona 客户端完成确认") {
		t.Fatalf("expected original Lark card patched as resolved in Persona client, got: %s", patchedRaw)
	}
	if st := eng.snapshotGlobalApprovalsState(); len(st.Items) != 0 {
		t.Fatalf("expected resolved record pruned from persisted state, got %d", len(st.Items))
	}
}

func TestGlobalApprovalsScreenInteractionNoiseFilterAndRealOptionResolve(t *testing.T) {
	bot := &monitorFakeBot{}
	p := newGlobalApprovalPersona()
	eng, _, _ := newMonitorTestEngine(t, bot, p)
	base := time.Date(2026, 12, 24, 17, 40, 0, 0, time.Local)

	// Case A: Codex "Approaching rate limits / Switch to gpt-6-luna" screen prompt MUST be suppressed (0 cards).
	p.interactions = []persona.Interaction{
		{
			ID:           "scr_codex_nag_1",
			MachineID:    "xdeMacBook-Pro",
			SessionID:    "c0de-289c",
			SessionTitle: "01a2a765 DPSG-1012 涉钱只读终审",
			TaskTitle:    "DPSG-1012后端Codex终审",
			CWD:          "/Users/x/Tiger/worktrees/task-1012",
			Kind:         "screen",
			Dialog: &persona.InteractionDialog{
				Question: "Approaching rate limits",
				Detail:   "Switch to gpt-6-luna for lower credit usage?",
				Rev:      "a37c27b9835a",
				Options: []persona.InteractionDialogOption{
					{Key: "1", Label: "Switch to gpt-6-luna", Detail: "Fast and affordable model for easier tasks."},
					{Key: "2", Label: "Keep current model"},
					{Key: "3", Label: "Keep current model (never show again)", Detail: "Hide future rate limit reminders about switching models"},
				},
			},
		},
	}
	if sent := eng.RunMonitorTick(t.Context(), base); sent != 0 {
		t.Fatalf("expected Codex rate-limit nag screen prompt suppressed (0 cards), got %d", sent)
	}
	if sent := eng.RunMonitorTick(t.Context(), base.Add(30*time.Second)); sent != 0 {
		t.Fatalf("expected repeated tick still suppressed (0 cards), got %d", sent)
	}

	// Case B: Genuine selectable screen dialog MUST render task title + question + real options and resolve with {"option": key}.
	p.interactions = []persona.Interaction{
		{
			ID:           "scr_real_1",
			MachineID:    "xdeMacBook-Pro",
			SessionID:    "c0de-real",
			SessionTitle: "DB migration runner",
			TaskTitle:    "执行库表变更确认",
			CWD:          "/Users/x/Tiger/worktrees/db-mig",
			Kind:         "screen",
			Dialog: &persona.InteractionDialog{
				Question: "Apply pending schema migration?",
				Detail:   "2 tables will be altered.",
				Options: []persona.InteractionDialogOption{
					{Key: "1", Label: "Apply now", Detail: "Execute SQL DDL"},
					{Key: "2", Label: "Skip"},
				},
			},
		},
	}
	if sent := eng.RunMonitorTick(t.Context(), base.Add(1*time.Minute)); sent != 1 {
		t.Fatalf("expected 1 real screen dialog card forwarded, got %d", sent)
	}
	bot.mu.Lock()
	rawCard, _ := json.Marshal(bot.sentCards[0])
	bot.mu.Unlock()
	cardStr := string(rawCard)
	for _, want := range []string{"执行库表变更确认", "Apply pending schema migration?", "2 tables will be altered.", "Apply now", "Skip"} {
		if !strings.Contains(cardStr, want) {
			t.Fatalf("real screen card missing %q: %s", want, cardStr)
		}
	}
	if strings.Contains(cardStr, "允许继续") || strings.Contains(cardStr, "正在等待你的确认，请点击下方按钮拍板") {
		t.Fatalf("real screen card must NOT fall back to generic blank template: %s", cardStr)
	}

	// Case C (Adversarial anti-loop): bogus button label MUST error, MUST NOT call ResolveInteraction, MUST keep tracking record!
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID:      "ev_scr_bad",
		SenderOpenID: "ou_owner",
		ChatID:       "oc_owner",
		Kind:         "answer",
		QuestionID:   "scr_real_1", MessageID: eng.snapshotGlobalApprovalsState().Items["ix:scr_real_1"].CardMsgID,
		Label: "允许继续",
	}); err == nil {
		t.Fatalf("expected unmatched screen option label to return error")
	}
	if _, called := p.resolvedIx["scr_real_1"]; called {
		t.Fatalf("unmatched screen option MUST NOT call ResolveInteraction with bogus answers payload")
	}
	if st := eng.loadGlobalApprovalsState(); len(st.Items) != 1 {
		t.Fatalf("failed screen resolve MUST NOT delete tracking record (anti-loop), got %d", len(st.Items))
	}

	// Valid button click resolves with exact Persona screen payload {"option": "1"} and clears tracking.
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID:      "ev_scr_ok",
		SenderOpenID: "ou_owner",
		ChatID:       "oc_owner",
		Kind:         "answer",
		QuestionID:   "scr_real_1", MessageID: eng.snapshotGlobalApprovalsState().Items["ix:scr_real_1"].CardMsgID,
		Label: "Apply now",
	}); err != nil {
		t.Fatalf("expected valid screen option resolve to succeed, got %v", err)
	}
	gotPayload := p.resolvedIx["scr_real_1"]
	if gotPayload == nil || gotPayload["option"] != "1" {
		t.Fatalf("expected screen resolve payload {\"option\": \"1\"}, got %+v", gotPayload)
	}
	if _, hasAnswers := gotPayload["answers"]; hasAnswers {
		t.Fatalf("screen resolve must NOT send question answers payload: %+v", gotPayload)
	}
	if st := eng.loadGlobalApprovalsState(); len(st.Items) != 0 {
		t.Fatalf("expected resolved screen record cleared, got %d", len(st.Items))
	}

	// Case D: Client-only screen (raw screen without dialog / secret / type_something) MUST emit informative alert card without fake buttons.
	p.interactions = []persona.Interaction{
		{
			ID:        "scr_raw_only",
			MachineID: "xdeMacBook-Pro",
			SessionID: "ses_raw",
			TaskTitle: "交互密码输入",
			Kind:      "screen",
			Secret:    true,
			Screen:    "line 1\nEnter passphrase for SSH key:",
		},
	}
	if sent := eng.RunMonitorTick(t.Context(), base.Add(2*time.Minute)); sent != 1 {
		t.Fatalf("expected 1 client-only alert card sent, got %d", sent)
	}
	bot.mu.Lock()
	rawAlert, _ := json.Marshal(bot.sentCards[len(bot.sentCards)-1])
	bot.mu.Unlock()
	if strings.Contains(string(rawAlert), "允许继续") || !strings.Contains(string(rawAlert), "交互密码输入") || !strings.Contains(string(rawAlert), "/s/xdeMacBook-Pro/ses_raw") {
		t.Fatalf("expected informative client-only alert card without fake buttons, got: %s", rawAlert)
	}
}

func TestPlanStillPending409KeepsRetryAcrossRestart(t *testing.T) {
	bot := &monitorFakeBot{
		sentCh:    make(chan fakeCardEvent, 4),
		patchedCh: make(chan fakeCardEvent, 4),
	}
	p := newGlobalApprovalPersona()
	p.planErrByConv[""] = &persona.APIError{Kind: persona.ErrKindHTTP4xx, StatusCode: 400}
	p.sessions = []persona.SessionSummary{{SessionID: "sup_pend", MachineID: "mac_1", Assistant: true}}
	p.plansByConv = map[string][]persona.TaskPlan{
		"sup_pend": {{ID: "plan_still_409", State: "pending", ConversationID: "sup_pend", Tasks: []map[string]any{{"title": "仍待启动任务"}}}},
	}
	p.startErr = &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: 409, Cause: persona.ErrPlanAlreadyHandled}

	eng, _, _ := newMonitorTestEngine(t, bot, p)
	base := time.Date(2026, 12, 24, 18, 0, 0, 0, time.Local)
	if sent := eng.RunMonitorTick(t.Context(), base); sent != 1 {
		t.Fatalf("expected 1 plan card sent, got %d", sent)
	}
	sent := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "initial plan card")
	act := CardAction{
		EventID: "ev_409_pend_1", SenderOpenID: "ou_owner", ChatID: "oc_owner",
		Kind: "answer", QuestionID: "plan:plan_still_409", MessageID: sent.msgID, Label: "确认启动（推荐）",
	}
	if err := eng.HandleCardAction(t.Context(), act); !errors.Is(err, persona.ErrPlanStillPending) {
		t.Fatalf("expected ErrPlanStillPending, got %v", err)
	}
	state := eng.snapshotGlobalApprovalsState()
	if state.Items[act.QuestionID].CardMsgID != sent.msgID || len(state.Terminal) != 0 {
		t.Fatal("lost original pending plan")
	}
	audits := countAuditsByKind(eng.store, "global_approval_error")
	if len(audits) != 1 || !strings.Contains(audits[0].Message, "status=409") || strings.Contains(audits[0].Message, "plan_still_409") {
		t.Fatalf("expected one sanitized conflict audit: %v", audits)
	}
	patch := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "conflict notice")
	raw := marshalBridgeCardUnescaped(t, patch.card)
	if !strings.Contains(raw, "重试") || strings.Contains(raw, "失效") || len(extractAnswerButtonActions(t, patch.card)) != 2 {
		t.Fatalf("wrong conflict notice: %s", raw)
	}
	p.startErr = nil
	eng = NewEngine(eng.cfg, eng.store, p, bot, nil)
	eng.RunMonitorTick(t.Context(), base.Add(time.Hour))
	if err := eng.HandleCardAction(t.Context(), act); err != nil || len(p.startedPlan) != 0 || botCardCount(bot) != 1 {
		t.Fatalf("duplicate event or reminder: %v, starts=%v cards=%d", err, p.startedPlan, botCardCount(bot))
	}
	act.EventID = "ev_409_pend_2"
	if err := eng.HandleCardAction(t.Context(), act); err != nil || len(p.startedPlan) != 1 || len(eng.snapshotGlobalApprovalsState().Items) != 0 {
		t.Fatalf("retry after restart: %v, starts=%v", err, p.startedPlan)
	}
	if sent := eng.RunMonitorTick(t.Context(), base.Add(time.Hour)); sent != 0 {
		t.Fatalf("re-pushed %d cards", sent)
	}
}

// Hardening 2 (pending-external-patch-unbounded-retry):
// Permanent Lark message-gone/withdrawn errors clean up immediately; repeated transient errors
// clean up cleanly upon hitting maxExternalPatchRetries.
func TestHardeningPendingExternalPatchBoundedRetryAndMessageGoneCleanup(t *testing.T) {
	t.Run("message_withdrawn_or_not_found_cleans_up_immediately", func(t *testing.T) {
		bot := &monitorFakeBot{}
		p := newGlobalApprovalPersona()
		p.plans = []persona.TaskPlan{{ID: "plan_gone_msg", State: "pending", ConversationID: "sup_g1", Tasks: []map[string]any{{"title": "消息被撤回"}}}}
		eng, _, _ := newMonitorTestEngine(t, bot, p)
		base := time.Date(2026, 12, 24, 18, 10, 0, 0, time.Local)
		if sent := eng.RunMonitorTick(t.Context(), base); sent != 1 {
			t.Fatalf("expected 1 card sent, got %d", sent)
		}

		// Externally resolved, but Lark reports message withdrawn (230011).
		p.plans = nil
		bot.mu.Lock()
		bot.failPatchErr = errors.New("lark api error 230011: message has been withdrawn")
		bot.mu.Unlock()

		_ = eng.RunMonitorTick(t.Context(), base.Add(1*time.Minute))
		if items := eng.snapshotGlobalApprovalsState().Items; len(items) != 0 {
			t.Fatalf("expected withdrawn-message external patch record deleted immediately, got %+v", items)
		}
	})

	t.Run("transient_patch_error_pruned_at_retry_cap", func(t *testing.T) {
		bot := &monitorFakeBot{}
		p := newGlobalApprovalPersona()
		p.plans = []persona.TaskPlan{{ID: "plan_retry_cap", State: "pending", ConversationID: "sup_g2", Tasks: []map[string]any{{"title": "补刷上限"}}}}
		eng, _, _ := newMonitorTestEngine(t, bot, p)
		base := time.Date(2026, 12, 24, 18, 20, 0, 0, time.Local)
		if sent := eng.RunMonitorTick(t.Context(), base); sent != 1 {
			t.Fatalf("expected 1 card sent, got %d", sent)
		}

		p.plans = nil
		bot.mu.Lock()
		bot.failPatchErr = errors.New("context deadline exceeded")
		bot.mu.Unlock()

		// Attempts 1 .. maxExternalPatchRetries-1 keep the pending-patch record with incrementing attempts.
		for attempt := 1; attempt < maxExternalPatchRetries; attempt++ {
			_ = eng.RunMonitorTick(t.Context(), base.Add(time.Duration(attempt)*time.Minute))
			rec, ok := eng.snapshotGlobalApprovalsState().Items["plan:plan_retry_cap"]
			if !ok || !rec.PendingExternalPatch || rec.ExternalPatchAttempts != attempt {
				t.Fatalf("attempt %d: expected pending-patch record with attempts=%d, got ok=%v rec=%+v", attempt, attempt, ok, rec)
			}
		}
		// Final attempt reaching maxExternalPatchRetries prunes the record cleanly.
		_ = eng.RunMonitorTick(t.Context(), base.Add(time.Duration(maxExternalPatchRetries)*time.Minute))
		if items := eng.snapshotGlobalApprovalsState().Items; len(items) != 0 {
			t.Fatalf("expected record pruned after %d failed patch attempts, got %+v", maxExternalPatchRetries, items)
		}
	})
}

// Hardening 3 (gettask-transient-failure-persists-degraded-card):
// Transient GetTask errors are NOT cached across phases within the same round and NEVER persist
// a degraded client-only card; once GetTask recovers, the real interactive card is pushed.
func TestHardeningGetTaskTransientFailureNotCachedAndDoesNotPersistDegradedCard(t *testing.T) {
	t.Run("transient_error_in_plan_discovery_not_cached_and_recovers_same_tick", func(t *testing.T) {
		bot := &monitorFakeBot{}
		p := newGlobalApprovalPersona()
		p.planErrByConv[""] = &persona.APIError{Kind: persona.ErrKindHTTP4xx, StatusCode: 400}
		p.tasks = []persona.TaskSummary{
			{ID: "todo_flaky_same", Title: "同轮恢复待拍板", Phase: "needs_you", UpdatedAt: "2026-12-24T18:00:00Z", Needs: &persona.TaskNeeds{Kind: "decision", Since: "2026-12-24T18:00:00Z"}},
		}
		p.sessions = []persona.SessionSummary{{SessionID: "sup_flaky_1", MachineID: "mac_flaky_1", Status: "idle"}}
		goodDetail := &persona.TaskDetail{}
		goodDetail.Task.ID = "todo_flaky_same"
		goodDetail.Task.Supervision = &persona.TaskSupervision{
			Supervisor: "sup_flaky_1",
			Reviews:    []persona.TaskReview{{Verdict: "needs_user", Headline: "确认方案", Options: []persona.TaskReviewOption{{Label: "方案A"}, {Label: "方案B"}}}},
		}
		goodDetail.Task.Phase = "needs_you"
		goodDetail.Task.Needs = p.tasks[0].Needs
		goodDetail.Task.Supervision.Reviews[0].At = goodDetail.Task.Needs.Since
		var calls atomic.Int32
		p.getTaskFn = func(_ context.Context, taskID string) (*persona.TaskDetail, error) {
			if taskID == "todo_flaky_same" && calls.Add(1) == 1 {
				return nil, &persona.APIError{Kind: persona.ErrKindTimeout}
			}
			return goodDetail, nil
		}

		eng, _, _ := newMonitorTestEngine(t, bot, p)
		base := time.Date(2026, 12, 24, 18, 30, 0, 0, time.Local)
		if sent := eng.RunMonitorTick(t.Context(), base); sent != 1 {
			t.Fatalf("expected 1 interactive card sent after same-tick GetTask recovery, got %d", sent)
		}
		if calls.Load() != 2 {
			t.Fatalf("expected transient GetTask error NOT cached (2 calls: plan discovery + task_need retry), got %d", calls.Load())
		}
		rec, ok := eng.snapshotGlobalApprovalsState().Items["taskneed:todo_flaky_same@2026-12-24T18:00:00Z"]
		if !ok || rec.RequiresClientClick || !rec.SupervisorTargetVerified || len(rec.Options) != 2 {
			t.Fatalf("expected real verified interactive card (NOT degraded client-only), got ok=%v rec=%+v", ok, rec)
		}
	})

	t.Run("persistent_transient_error_defers_without_persisting_degraded_card", func(t *testing.T) {
		bot := &monitorFakeBot{}
		p := newGlobalApprovalPersona()
		p.planErrByConv[""] = &persona.APIError{Kind: persona.ErrKindHTTP4xx, StatusCode: 400}
		p.tasks = []persona.TaskSummary{
			{ID: "todo_flaky_next", Title: "下轮恢复待拍板", Phase: "needs_you", UpdatedAt: "2026-12-24T18:05:00Z", Needs: &persona.TaskNeeds{Kind: "decision", Since: "2026-12-24T18:05:00Z"}},
		}
		p.sessions = []persona.SessionSummary{{SessionID: "sup_flaky_2", MachineID: "mac_flaky_2", Status: "idle"}}
		goodDetail := &persona.TaskDetail{}
		goodDetail.Task.ID = "todo_flaky_next"
		goodDetail.Task.Supervision = &persona.TaskSupervision{
			Supervisor: "sup_flaky_2",
			Reviews:    []persona.TaskReview{{Verdict: "needs_user", Headline: "选择分支", Options: []persona.TaskReviewOption{{Label: "继续"}}}},
		}
		goodDetail.Task.Phase = "needs_you"
		goodDetail.Task.Needs = p.tasks[0].Needs
		goodDetail.Task.Supervision.Reviews[0].At = goodDetail.Task.Needs.Since
		var fail503 atomic.Bool
		fail503.Store(true)
		p.getTaskFn = func(_ context.Context, _ string) (*persona.TaskDetail, error) {
			if fail503.Load() {
				return nil, &persona.APIError{Kind: persona.ErrKindHTTP5xx, StatusCode: 503}
			}
			return goodDetail, nil
		}

		eng, _, _ := newMonitorTestEngine(t, bot, p)
		base := time.Date(2026, 12, 24, 18, 35, 0, 0, time.Local)
		if sent := eng.RunMonitorTick(t.Context(), base); sent != 0 {
			t.Fatalf("transient 503 GetTask must defer instead of sending degraded card, got %d", sent)
		}
		if items := eng.snapshotGlobalApprovalsState().Items; len(items) != 0 {
			t.Fatalf("transient 503 GetTask must NOT persist degraded card record, got %+v", items)
		}

		// Hub recovers on next tick -> real interactive card pushed cleanly!
		fail503.Store(false)
		if sent := eng.RunMonitorTick(t.Context(), base.Add(30*time.Second)); sent != 1 {
			t.Fatalf("expected 1 real interactive card after Hub recovery, got %d", sent)
		}
		rec := eng.snapshotGlobalApprovalsState().Items["taskneed:todo_flaky_next@2026-12-24T18:05:00Z"]
		if rec.RequiresClientClick || !rec.SupervisorTargetVerified || rec.SupervisorSessionID != "sup_flaky_2" {
			t.Fatalf("expected recovered verified interactive card, got %+v", rec)
		}
	})
}

// Hardening 4 (manual-stop-summary-race):
// Manual stop MUST persist Status=="stopped" and the owner's stop summary BEFORE canceling ctx
// so the worker goroutine's cancellation branch can never overwrite it with generic cancellation text.
func TestHardeningManualStopSummaryNeverOverwrittenByCancelRace(t *testing.T) {
	bot := &monitorFakeBot{}
	p := newGlobalApprovalPersona()
	inStart := make(chan struct{})
	p.startConvFn = func(ctx context.Context, _, _ string) (string, string, error) {
		close(inStart)
		<-ctx.Done()
		return "", "", ctx.Err()
	}

	eng, st, _ := newMonitorTestEngine(t, bot, p)
	rec := store.TaskRecord{
		TaskID:        "tsk_stop_race",
		RootMessageID: "om_stop_race",
		ChatID:        "oc_owner",
		Title:         "手动停止摘要防竞态",
		Prompt:        "长耗时任务",
		Status:        "queued",
		CreatedAt:     time.Now(),
	}
	_ = st.UpsertTask(rec)
	eng.wg.Add(1)
	go eng.runDispatchedTask(rec)

	select {
	case <-inStart:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for task to enter StartConversation")
	}

	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_stop_race", SenderOpenID: "ou_owner", ChatID: "oc_owner",
		Kind: "stop", TaskID: rec.TaskID,
	}); err != nil {
		t.Fatalf("stop card action failed: %v", err)
	}
	if err := eng.Drain(3 * time.Second); err != nil {
		t.Fatalf("Drain failed: %v", err)
	}

	finalRec, ok := st.GetTask(rec.TaskID)
	if !ok || finalRec.Status != "stopped" {
		t.Fatalf("expected stopped status, got ok=%v rec=%+v", ok, finalRec)
	}
	if !strings.Contains(finalRec.LastSummary, "已由负责人在飞书手动停止") {
		t.Fatalf("manual stop summary was overwritten by cancel race! got LastSummary=%q", finalRec.LastSummary)
	}
}

// Hardening 5 (strict-decoding-fail-closed in bridge sync):
// Malformed sibling item in a conversation's plan list logs a sanitized diagnostic and is skipped
// without blocking valid sibling plans AND without falsely clearing previously tracked plans.
func TestHardeningMalformedPlanSiblingSkippedInBridgeSyncAndKeepsTrackedAlive(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/interactions":
			_, _ = w.Write([]byte(`{"interactions":[]}`))
		case "/api/v1/tasks":
			_, _ = w.Write([]byte(`{"tasks":[]}`))
		case "/api/v1/sessions":
			_, _ = w.Write([]byte(`{"sessions":[{"id":"sup_mix","machine_id":"mac_1","assistant":true,"status":"idle"}]}`))
		case "/api/v1/task-plans":
			if r.URL.Query().Get("conversation") == "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"conversation required"}`))
				return
			}
			_, _ = w.Write([]byte(`{"plans":[
				{"id":"plan_good_sib","state":"pending","conversation_id":"sup_mix","tasks":[{"title":"正常计划不被阻断"}]},
				{"SYNTH_MALFORMED_KEY_SECRET":"bad"},
				null,
				{"id":"plan_future_sib","state":"brand_new_future_state"}
			]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	pc, err := persona.NewClient(srv.URL, "tok_test")
	if err != nil {
		t.Fatal(err)
	}
	bot := &monitorFakeBot{}
	eng, st, _ := newMonitorTestEngine(t, bot, pc)
	base := time.Date(2026, 12, 24, 18, 40, 0, 0, time.Local)

	// Seed an existing tracked plan on sup_mix (simulating the malformed entry being a tracked plan).
	eng.commitGlobalApprovalSent("plan:plan_tracked_before", globalApprovalRecord{
		Key: "plan:plan_tracked_before", Kind: "plan", QuestionID: "plan:plan_tracked_before",
		Title: "原已跟踪计划", ChatID: "oc_owner", CardMsgID: "om_old_mix",
		ConversationID: "sup_mix", SentAt: base,
	})

	if sent := eng.RunMonitorTick(t.Context(), base); sent != 1 {
		t.Fatalf("expected valid sibling plan_good_sib forwarded despite malformed siblings, got sent=%d", sent)
	}
	items := eng.snapshotGlobalApprovalsState().Items
	if _, ok := items["plan:plan_good_sib"]; !ok {
		t.Fatalf("expected valid sibling plan_good_sib tracked, got %+v", items)
	}
	if _, ok := items["plan:plan_tracked_before"]; !ok {
		t.Fatalf("existing tracked plan on conversation with skipped malformed items MUST stay alive, got %+v", items)
	}
	audits := countAuditsByKind(st, "global_plan_schema_diag")
	foundSkippedDiag := false
	for _, a := range audits {
		if strings.Contains(a.Message, "SYNTH_MALFORMED_KEY_SECRET") {
			t.Fatalf("malformed plan diagnostic leaked raw key: %s", a.Message)
		}
		if strings.Contains(a.Message, "kind=malformed_item_skipped") && strings.Contains(a.Message, "skipped=2") {
			foundSkippedDiag = true
		}
	}
	if !foundSkippedDiag {
		t.Fatalf("expected sanitized malformed_item_skipped diagnostic audit, got %+v", audits)
	}
}

// Hardening 6 (card-callback-serial-blocking):
// Slow Hub writeback on Card A must NOT block Card B (stop) or Card C (another answer),
// and Card A must time out independently via cardActionTimeout and patch a red retry card.
func TestHardeningCardCallbackConcurrentNonBlockingAndIndependentTimeout(t *testing.T) {
	bot := &monitorFakeBot{
		sentCh:    make(chan fakeCardEvent, 8),
		patchedCh: make(chan fakeCardEvent, 8),
	}
	p := newGlobalApprovalPersona()
	p.plans = []persona.TaskPlan{{ID: "plan_hang_hub", State: "pending", ConversationID: "sup_hang", Tasks: []map[string]any{{"title": "卡住的Hub"}}}}
	p.interactions = []persona.Interaction{{ID: "ix_fast_ok", SessionID: "sup_fast", Kind: "question", Summary: "快速放行"}}

	inHangStart := make(chan struct{})
	var blockHub atomic.Bool
	blockHub.Store(true)
	p.startPlanFn = func(ctx context.Context, planID string) error {
		if planID == "plan_hang_hub" && blockHub.Load() {
			select {
			case <-inHangStart:
			default:
				close(inHangStart)
			}
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	inTask := make(chan struct{})
	p.startConvFn = func(ctx context.Context, _, _ string) (string, string, error) {
		close(inTask)
		<-ctx.Done()
		return "", "", ctx.Err()
	}

	eng, st, _ := newMonitorTestEngine(t, bot, p)
	eng.cardActionTimeout = 150 * time.Millisecond
	base := time.Date(2026, 12, 24, 18, 50, 0, 0, time.Local)
	if sent := eng.RunMonitorTick(t.Context(), base); sent != 2 {
		t.Fatalf("expected 2 cards sent, got %d", sent)
	}

	// Start a running task that we will stop while Card A is hung in Hub!
	rec := store.TaskRecord{
		TaskID: "tsk_stop_concurrent", RootMessageID: "om_sc", ChatID: "oc_owner",
		Title: "并发停止目标", Prompt: "run", Status: "queued", CreatedAt: base,
	}
	_ = st.UpsertTask(rec)
	eng.wg.Add(1)
	go eng.runDispatchedTask(rec)
	select {
	case <-inTask:
	case <-time.After(2 * time.Second):
		t.Fatal("task did not enter StartConversation")
	}

	cardADone := make(chan error, 1)
	eng.DispatchCardActionAsync(context.Background(), CardAction{
		EventID: "ev_hang_A", SenderOpenID: "ou_owner", ChatID: "oc_owner",
		Kind: "answer", QuestionID: "plan:plan_hang_hub", MessageID: eng.snapshotGlobalApprovalsState().Items["plan:plan_hang_hub"].CardMsgID, Label: "确认启动（推荐）",
	}, func(err error) { cardADone <- err })

	select {
	case <-inHangStart:
	case <-time.After(1 * time.Second):
		t.Fatal("Card A did not reach hung StartTaskPlan")
	}

	// Immediately dispatch Stop (Card B) and fast Answer (Card C) while Card A is blocked!
	fastStart := time.Now()
	stopDone := make(chan error, 1)
	fastAnsDone := make(chan error, 1)
	eng.DispatchCardActionAsync(context.Background(), CardAction{
		EventID: "ev_stop_B", SenderOpenID: "ou_owner", ChatID: "oc_owner",
		Kind: "stop", TaskID: rec.TaskID,
	}, func(err error) { stopDone <- err })
	eng.DispatchCardActionAsync(context.Background(), CardAction{
		EventID: "ev_fast_C", SenderOpenID: "ou_owner", ChatID: "oc_owner",
		Kind: "answer", QuestionID: "ix_fast_ok", MessageID: eng.snapshotGlobalApprovalsState().Items["ix:ix_fast_ok"].CardMsgID, Label: "允许继续",
	}, func(err error) { fastAnsDone <- err })

	// Both Stop and Fast Answer MUST complete quickly without waiting for Card A!
	deadline := time.Now().Add(120 * time.Millisecond)
	for time.Now().Before(deadline) {
		r, _ := st.GetTask(rec.TaskID)
		p.mu.Lock()
		_, ixResolved := p.resolvedIx["ix_fast_ok"]
		p.mu.Unlock()
		if r.Status == "stopped" && ixResolved {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	rStop, _ := st.GetTask(rec.TaskID)
	p.mu.Lock()
	_, ixResolved := p.resolvedIx["ix_fast_ok"]
	p.mu.Unlock()
	if rStop.Status != "stopped" || !ixResolved {
		t.Fatalf("Card B (stop) and Card C (fast answer) were blocked by hung Card A! elapsed=%v stop=%q ixResolved=%v", time.Since(fastStart), rStop.Status, ixResolved)
	}

	// Card A MUST time out independently and retain tracking record + allow clean retry!
	select {
	case errA := <-cardADone:
		if !errors.Is(errA, context.DeadlineExceeded) {
			t.Fatalf("expected Card A to time out with DeadlineExceeded, got %v", errA)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Card A did not time out independently!")
	}
	if _, tracked := eng.snapshotGlobalApprovalsState().Items["plan:plan_hang_hub"]; !tracked {
		t.Fatalf("timed-out Card A must retain tracking record for retry")
	}

	// Retry Card A once Hub recovers -> succeeds!
	blockHub.Store(false)
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_hang_A_retry", SenderOpenID: "ou_owner", ChatID: "oc_owner",
		Kind: "answer", QuestionID: "plan:plan_hang_hub", MessageID: eng.snapshotGlobalApprovalsState().Items["plan:plan_hang_hub"].CardMsgID, Label: "确认启动（推荐）",
	}); err != nil {
		t.Fatalf("expected Card A retry after Hub recovery to succeed, got %v", err)
	}
	_ = eng.Drain(3 * time.Second)
}

// Hardening 7 (legacy-task-need-click-message):
// Clicking a pre-upgrade persisted task_need record patches a clear "需在 Persona 客户端处理"
// notice card with zero retry buttons and refuses Persona writeback.
func TestHardeningLegacyTaskNeedClickMessageClearClientGuidance(t *testing.T) {
	bot := &monitorFakeBot{patchedCh: make(chan fakeCardEvent, 4)}
	p := newGlobalApprovalPersona()
	eng, _, _ := newMonitorTestEngine(t, bot, p)
	base := time.Date(2026, 12, 24, 18, 55, 0, 0, time.Local)

	eng.commitGlobalApprovalSent("legacy_msg_check", globalApprovalRecord{
		Key:                      "taskneed:todo_legacy_msg@2026-12-24T01:00:00Z",
		Kind:                     "task_need",
		QuestionID:               "taskask:todo_legacy_msg",
		Title:                    "旧版待拍板记录",
		TaskTitle:                "旧版待拍板记录",
		ChatID:                   "oc_owner",
		CardMsgID:                "om_legacy_card_msg",
		TaskID:                   "todo_legacy_msg",
		SupervisorSessionID:      "agy-old",
		SupervisorMachineID:      "mac_old",
		SupervisorTargetVerified: false,
		Options:                  []string{"批准"},
		SentAt:                   base,
	})

	err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_legacy_msg", SenderOpenID: "ou_owner", ChatID: "oc_owner",
		Kind: "answer", QuestionID: "taskask:todo_legacy_msg", MessageID: "om_legacy_card_msg", Label: "批准",
	})
	if !errors.Is(err, errLegacyTaskNeedClientClick) || !errors.Is(err, errSupervisorUnavailable) {
		t.Fatalf("expected errLegacyTaskNeedClientClick wrapping errSupervisorUnavailable, got %v", err)
	}
	if len(p.sentMsgs) != 0 {
		t.Fatalf("legacy unverified record must NEVER call SendMessage, got %v", p.sentMsgs)
	}
	patchEv := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "legacy client guidance patch")
	patchRaw, _ := json.Marshal(patchEv.card)
	if !strings.Contains(string(patchRaw), "需在 Persona 客户端处理") {
		t.Fatalf("expected clear '需在 Persona 客户端处理' guidance card, got: %s", patchRaw)
	}
	if btns := extractAnswerButtonActions(t, patchEv.card); len(btns) != 0 {
		t.Fatalf("legacy client-only guidance card must NOT render misleading answer retry buttons, got %+v", btns)
	}
}

// Desktop client approval hardening (Antigravity Desktop, Codex Desktop / HTTP 202 queued,
// multi-question / multi-select, HTTP 409 conflict, stale-card guard, and loop circuit-breaker).
func TestDesktopAndMultiQuestionInteractionHardeningAndLoopBreaker(t *testing.T) {
	t.Run("antigravity_desktop_client_only_and_rotation_migration", func(t *testing.T) {
		bot := &monitorFakeBot{
			sentCh:    make(chan fakeCardEvent, 8),
			patchedCh: make(chan fakeCardEvent, 8),
		}
		p := newGlobalApprovalPersona()
		makeAgyIx := func(suffix int) persona.Interaction {
			return persona.Interaction{
				ID:           fmt.Sprintf("antigravity-desktop-e69c18ea2ddd7c65-%d", suffix),
				MachineID:    "xdeMacBook-Pro",
				SessionID:    "desktop-agy-c916d7c5-d8af-45e8-bb93-06cd2e933503",
				SessionTitle: "c916d7c5 Ticket App prod打包",
				Kind:         "question",
				Agent:        "antigravity-desktop",
				Questions: []map[string]any{
					{
						"question": "版本号（2.0.11+182）与生产 AppVersion 核查如何处理？",
						"options": []any{
							map[string]any{"label": "直接按 2.0.11+182 打包"},
							map[string]any{"label": "先只读查一次 BQ 镜像"},
						},
					},
					{
						"question": "验完包后如何上传并通知群？",
						"options": []any{
							map[string]any{"label": "以本人身份发群并 @孙霞"},
							map[string]any{"label": "智能助手发包 + 本人回复"},
						},
					},
				},
			}
		}
		p.interactions = []persona.Interaction{makeAgyIx(1)}

		eng, _, _ := newMonitorTestEngine(t, bot, p)
		base := time.Date(2026, 12, 25, 18, 12, 0, 0, time.Local)

		if sent := eng.RunMonitorTick(t.Context(), base); sent != 1 {
			t.Fatalf("expected 1 read-only client notice card, got %d", sent)
		}
		ev := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "antigravity desktop card")
		if btns := extractAnswerButtonActions(t, ev.card); len(btns) != 0 {
			t.Fatalf("Antigravity Desktop card must NOT render fake answer buttons, got %+v", btns)
		}
		raw, _ := json.Marshal(ev.card)
		body := string(raw)
		for _, want := range []string{
			"问题 1/2",
			"问题 2/2",
			"直接按 2.0.11+182 打包",
			"智能助手发包 + 本人回复",
			"Antigravity 桌面端",
			"在 Mac 切到 Antigravity",
		} {
			if !strings.Contains(body, want) {
				t.Fatalf("expected card body to contain %q, got: %s", want, body)
			}
		}

		// Simulate Persona Browser clicks rotating -1 -> -2 -> -5 within 60ms:
		// MUST migrate tracked key in-place with ZERO duplicate cards and ZERO premature "已处理" patches!
		for idx, nextSuffix := range []int{2, 3, 5} {
			p.mu.Lock()
			p.interactions = []persona.Interaction{makeAgyIx(nextSuffix)}
			p.mu.Unlock()
			if sent := eng.RunMonitorTick(t.Context(), base.Add(time.Duration(idx+1)*10*time.Second)); sent != 0 {
				t.Fatalf("rotation to -%d must NOT send duplicate card, got sent=%d", nextSuffix, sent)
			}
		}
		bot.mu.Lock()
		sentCount := len(bot.sentCards)
		patchCount := len(bot.patchedCards)
		bot.mu.Unlock()
		if sentCount != 1 || patchCount != 0 {
			t.Fatalf("expected 1 sent card and 0 premature patches during -1->-2->-3->-5 rotation, got sent=%d patch=%d", sentCount, patchCount)
		}
		if _, ok := eng.snapshotGlobalApprovalsState().Items["ix:antigravity-desktop-e69c18ea2ddd7c65-5"]; !ok {
			t.Fatalf("expected tracked key migrated to -5, got items=%+v", eng.snapshotGlobalApprovalsState().Items)
		}

		// Once owner finally clicks inside Antigravity Desktop and interaction vanishes, patch card cleanly once!
		p.mu.Lock()
		p.interactions = nil
		p.mu.Unlock()
		eng.RunMonitorTick(t.Context(), base.Add(1*time.Minute))
		donePatch := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "antigravity resolved patch")
		if donePatch.msgID != ev.msgID {
			t.Fatalf("expected patch on original msg %q, got %q", ev.msgID, donePatch.msgID)
		}
		doneRaw, _ := json.Marshal(donePatch.card)
		if !strings.Contains(string(doneRaw), "已处理") {
			t.Fatalf("expected '已处理' patch once cleared, got: %s", doneRaw)
		}
	})

	t.Run("codex_desktop_and_queued_202_real_http_e2e", func(t *testing.T) {
		var mu sync.Mutex
		live := []persona.Interaction{
			{
				ID:        "cxq_desk_uuid_1",
				MachineID: "xdeMacBook-Pro",
				SessionID: "01a29c5b-5a85-7b81-8813-1844ff7342ce", // Codex Desktop App UUID
				Kind:      "question",
				Agent:     "codex",
				Questions: []map[string]any{
					{
						"question": "开哪个实例的 Cloud SQL 权限？",
						"options":  []any{map[string]any{"label": "仅开测试库"}, map[string]any{"label": "测试和生产都开"}},
					},
				},
			},
			{
				ID:             "cxq_cli_202",
				MachineID:      "xdeMacBook-Pro",
				SessionID:      "c0de-94d537d4402c400469f935c2d2003fa8", // Codex CLI single-question
				Kind:           "question",
				Agent:          "codex",
				CanQueueAnswer: true,
				Questions: []map[string]any{
					{
						"question": "是否允许本次在生产 swap 补建 26 日分区？",
						"options":  []any{map[string]any{"label": "允许补建"}, map[string]any{"label": "先不补建"}},
					},
				},
			},
		}
		resolveCalls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/interactions":
				mu.Lock()
				resp := map[string]any{"interactions": live}
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(resp)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/interactions/cxq_cli_202/resolve":
				mu.Lock()
				resolveCalls++
				mu.Unlock()
				// Real Persona Hub response when Codex hits codex_answer_busy / native_unavailable!
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{"ok":true,"status":"queued"}`))
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/task-plans"):
				_, _ = w.Write([]byte(`{"plans":[]}`))
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/tasks":
				_, _ = w.Write([]byte(`{"tasks":[]}`))
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/sessions"):
				_, _ = w.Write([]byte(`{"sessions":[]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		client, err := persona.NewClient(srv.URL, "tok_test")
		if err != nil {
			t.Fatalf("NewClient failed: %v", err)
		}
		bot := &monitorFakeBot{
			sentCh:    make(chan fakeCardEvent, 8),
			patchedCh: make(chan fakeCardEvent, 8),
		}
		eng, _, _ := newMonitorTestEngine(t, bot, client)
		base := time.Date(2026, 12, 25, 18, 20, 0, 0, time.Local)

		if sent := eng.RunMonitorTick(t.Context(), base); sent != 2 {
			t.Fatalf("expected 2 cards sent (1 Codex Desktop notice + 1 Codex CLI clickable), got %d", sent)
		}
		evDesk := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "codex desktop card")
		evCLI := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "codex cli card")

		if btns := extractAnswerButtonActions(t, evDesk.card); len(btns) != 0 {
			t.Fatalf("Codex Desktop UUID card must NOT have fake answer buttons, got %+v", btns)
		}
		deskRaw, _ := json.Marshal(evDesk.card)
		for _, want := range []string{"Codex 桌面端", "在 Mac 切到 Codex"} {
			if !strings.Contains(string(deskRaw), want) {
				t.Fatalf("expected %q guidance, got: %s", want, deskRaw)
			}
		}
		assertRetryButtonsPresent(t, evCLI.card, "cxq_cli_202", "允许补建", "先不补建")

		// Click Codex CLI card -> Hub returns HTTP 202 queued!
		err = eng.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_cli_202", SenderOpenID: "ou_owner", ChatID: "oc_owner",
			MessageID: evCLI.msgID, Kind: "answer", QuestionID: "cxq_cli_202", Label: "允许补建",
		})
		if !errors.Is(err, persona.ErrInteractionQueued) {
			t.Fatalf("expected ErrInteractionQueued on HTTP 202, got %v", err)
		}
		queuedPatch := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "queued 202 patch")
		if btns := extractAnswerButtonActions(t, queuedPatch.card); len(btns) != 0 {
			t.Fatalf("queued 202 card must degrade to client notice without answer buttons, got %+v", btns)
		}
		queuedRaw, _ := json.Marshal(queuedPatch.card)
		if !strings.Contains(string(queuedRaw), "排队未送达") || strings.Contains(string(queuedRaw), "已确认") {
			t.Fatalf("queued 202 card must warn '排队未送达' and never lie green '已确认', got: %s", queuedRaw)
		}

		// Record MUST remain tracked (with RequiresClientClick=true) so next poll does NOT re-push duplicate card!
		stRec, tracked := eng.snapshotGlobalApprovalsState().Items["ix:cxq_cli_202"]
		if !tracked || !stRec.RequiresClientClick {
			t.Fatalf("expected ix:cxq_cli_202 retained as RequiresClientClick=true, got tracked=%v rec=%+v", tracked, stRec)
		}
		if sent := eng.RunMonitorTick(t.Context(), base.Add(30*time.Second)); sent != 0 {
			t.Fatalf("next poll after HTTP 202 MUST NOT re-push duplicate card, got sent=%d", sent)
		}

		// Once owner finishes cxq_cli_202 in Codex terminal, next poll auto-patches it to 已处理!
		mu.Lock()
		live = live[:1]
		mu.Unlock()
		eng.RunMonitorTick(t.Context(), base.Add(1*time.Minute))
		doneEv := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "cli external done patch")
		if doneEv.msgID != evCLI.msgID {
			t.Fatalf("expected done patch on %q, got %q", evCLI.msgID, doneEv.msgID)
		}
		if resolveCalls != 1 {
			t.Fatalf("expected exactly 1 resolve POST, got %d", resolveCalls)
		}
	})

	t.Run("multi_question_and_multi_select_render_interactive_form_and_submit", func(t *testing.T) {
		bot := &monitorFakeBot{
			sentCh:    make(chan fakeCardEvent, 8),
			patchedCh: make(chan fakeCardEvent, 8),
		}
		p := newGlobalApprovalPersona()
		p.interactions = []persona.Interaction{
			{
				ID:        "ix_multi_q",
				SessionID: "agy-supervisor-1",
				Kind:      "question",
				Questions: []map[string]any{
					{"question": "第一题：发版窗口？", "options": []any{map[string]any{"label": "今晚发布"}, map[string]any{"label": "明早发布"}}},
					{"question": "第二题：通知范围？", "options": []any{map[string]any{"label": "仅核心群"}, map[string]any{"label": "全员群"}}},
				},
			},
			{
				ID:        "ix_multi_sel",
				SessionID: "agy-supervisor-2",
				Kind:      "question",
				Questions: []map[string]any{
					{
						"question":     "勾选要包含的模块",
						"multi_select": true,
						"options":      []any{map[string]any{"label": "财务桥"}, map[string]any{"label": "库存桥"}},
					},
				},
			},
			{
				ID:        "ix_single_ok",
				SessionID: "agy-supervisor-3",
				Kind:      "question",
				Questions: []map[string]any{
					{
						"question": "确认继续合并？",
						"options":  []any{map[string]any{"label": "确认合并"}, map[string]any{"label": "暂缓"}},
					},
				},
			},
		}
		eng, _, _ := newMonitorTestEngine(t, bot, p)
		base := time.Date(2026, 12, 25, 18, 25, 0, 0, time.Local)

		if sent := eng.RunMonitorTick(t.Context(), base); sent != 3 {
			t.Fatalf("expected 3 cards sent, got %d", sent)
		}
		evMultiQ := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "multi-question form card")
		evMultiSel := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "multi-select form card")
		evSingle := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "single-question card")

		mqBtns := extractAnswerButtonActions(t, evMultiQ.card)
		if len(mqBtns) != 1 || mqBtns[0].kind != "answer_form" || mqBtns[0].questionID != "ix_multi_q" {
			t.Fatalf("multi-question card must emit a single answer_form submit button, got %+v", mqBtns)
		}
		mqRaw, _ := json.Marshal(evMultiQ.card)
		for _, want := range []string{`"tag":"form"`, `"tag":"select_static"`, `"name":"q_0"`, `"name":"q_1"`, "第一题：发版窗口？", "第二题：通知范围？", "今晚发布", "全员群"} {
			if !strings.Contains(string(mqRaw), want) {
				t.Fatalf("multi-question card missing %q: %s", want, mqRaw)
			}
		}

		msBtns := extractAnswerButtonActions(t, evMultiSel.card)
		if len(msBtns) != 1 || msBtns[0].kind != "answer_form" || msBtns[0].questionID != "ix_multi_sel" {
			t.Fatalf("multi-select card must emit a single answer_form submit button, got %+v", msBtns)
		}
		msRaw, _ := json.Marshal(evMultiSel.card)
		for _, want := range []string{`"tag":"form"`, `"tag":"multi_select_static"`, `"name":"q_0"`, "财务桥", "库存桥"} {
			if !strings.Contains(string(msRaw), want) {
				t.Fatalf("multi-select card missing %q: %s", want, msRaw)
			}
		}

		// Submit multi-question form -> resolves Persona with both answers in one call!
		if err := eng.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_mq_submit", SenderOpenID: "ou_owner", ChatID: "oc_owner",
			MessageID: evMultiQ.msgID, Kind: "answer_form", QuestionID: "ix_multi_q",
			FormValues: map[string]any{"q_0": "0", "q_1": "1"},
		}); err != nil {
			t.Fatalf("multi-question form submit failed: %v", err)
		}
		_ = waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "multi-question green patch")
		mqAnswers, _ := p.resolvedIx["ix_multi_q"]["answers"].(map[string]string)
		if mqAnswers["第一题：发版窗口？"] != "今晚发布" || mqAnswers["第二题：通知范围？"] != "全员群" {
			t.Fatalf("unexpected Persona multi-question answers: %#v", p.resolvedIx["ix_multi_q"])
		}

		// Submit multi-select form -> resolves Persona with ", "-joined labels!
		if err := eng.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_ms_submit", SenderOpenID: "ou_owner", ChatID: "oc_owner",
			MessageID: evMultiSel.msgID, Kind: "answer_form", QuestionID: "ix_multi_sel",
			FormValues: map[string]any{"q_0": []any{"0", "1"}},
		}); err != nil {
			t.Fatalf("multi-select form submit failed: %v", err)
		}
		_ = waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "multi-select green patch")
		msAnswers, _ := p.resolvedIx["ix_multi_sel"]["answers"].(map[string]string)
		if msAnswers["勾选要包含的模块"] != "财务桥, 库存桥" {
			t.Fatalf("expected ', '-joined multi-select answer, got %#v", p.resolvedIx["ix_multi_sel"])
		}

		// Counter-example: normal single-question single-select MUST keep direct clickable buttons!
		assertRetryButtonsPresent(t, evSingle.card, "ix_single_ok", "确认合并", "暂缓")
	})

	t.Run("post_lark_click_loop_circuit_breaker_and_stale_desktop_click_and_409_conflict", func(t *testing.T) {
		bot := &monitorFakeBot{
			sentCh:    make(chan fakeCardEvent, 12),
			patchedCh: make(chan fakeCardEvent, 12),
		}
		p := newGlobalApprovalPersona()
		p.interactions = []persona.Interaction{
			{
				ID:        "ix_loop_1",
				MachineID: "mac_1",
				SessionID: "custom-client-sess",
				Kind:      "question",
				Questions: []map[string]any{
					{"question": "是否执行灰度放量？", "options": []any{map[string]any{"label": "执行灰度"}, map[string]any{"label": "取消"}}},
				},
			},
		}
		eng, st, _ := newMonitorTestEngine(t, bot, p)
		base := time.Date(2026, 12, 25, 18, 30, 0, 0, time.Local)
		eng.nowFn = func() time.Time { return base }

		if sent := eng.RunMonitorTick(t.Context(), base); sent != 1 {
			t.Fatalf("expected 1 initial clickable card, got %d", sent)
		}
		ev1 := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "initial clickable card")
		assertRetryButtonsPresent(t, ev1.card, "ix_loop_1", "执行灰度", "取消")

		// User clicks in Lark -> returns HTTP 200 OK -> card patches green.
		if err := eng.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_loop_click_1", SenderOpenID: "ou_owner", ChatID: "oc_owner",
			MessageID: ev1.msgID, Kind: "answer", QuestionID: "ix_loop_1", Label: "执行灰度",
		}); err != nil {
			t.Fatalf("first click should succeed: %v", err)
		}
		_ = waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "green confirmed patch")

		// 2 seconds later, broken upstream re-emits the EXACT SAME question with a new ID ix_loop_2!
		p.mu.Lock()
		p.interactions = []persona.Interaction{
			{
				ID:        "ix_loop_2",
				MachineID: "mac_1",
				SessionID: "custom-client-sess",
				Kind:      "question",
				Questions: []map[string]any{
					{"question": "是否执行灰度放量？", "options": []any{map[string]any{"label": "执行灰度"}, map[string]any{"label": "取消"}}},
				},
			},
		}
		p.mu.Unlock()
		eng.RunMonitorTick(t.Context(), base.Add(2*time.Second))

		// Circuit breaker MUST patch existing card in-place to client-only notice (ZERO new spam cards, ZERO buttons)!
		loopPatch := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "loop breaker patch")
		if loopPatch.msgID != ev1.msgID {
			t.Fatalf("expected loop breaker to patch existing card %q, got %q", ev1.msgID, loopPatch.msgID)
		}
		if btns := extractAnswerButtonActions(t, loopPatch.card); len(btns) != 0 {
			t.Fatalf("loop-broken card MUST NOT render clickable answer buttons, got %+v", btns)
		}
		loopRaw, _ := json.Marshal(loopPatch.card)
		for _, want := range []string{"已熔断", "执行灰度", "取消"} {
			if !strings.Contains(string(loopRaw), want) {
				t.Fatalf("expected loop circuit-breaker card to contain %q, got: %s", want, loopRaw)
			}
		}
		// Audit must be recorded and strictly sanitized (never contain raw prompt text).
		loopAudits := countAuditsByKind(st, "global_approval_loop_broken")
		if len(loopAudits) != 1 || strings.Contains(loopAudits[0].Message, "是否执行灰度放量") {
			t.Fatalf("expected 1 sanitized loop_broken audit without raw prompt text, got %+v", loopAudits)
		}

		// Subcase B: Stale pre-upgrade desktop button click refuses ResolveInteraction and degrades in-place!
		p.mu.Lock()
		p.interactions = []persona.Interaction{
			{
				ID:        "antigravity-desktop-stale-1",
				SessionID: "desktop-agy-stale",
				Kind:      "question",
				Questions: []map[string]any{
					{"question": "旧卡点击测试", "options": []any{map[string]any{"label": "确定"}}},
				},
			},
		}
		p.mu.Unlock()
		eng.commitGlobalApprovalSent("stale_agy", globalApprovalRecord{
			Key:        "ix:antigravity-desktop-stale-1",
			Kind:       "interaction",
			QuestionID: "antigravity-desktop-stale-1",
			Title:      "Persona 需要你拍板",
			ChatID:     "oc_owner",
			CardMsgID:  "om_stale_agy",
			Options:    []string{"确定"},
			SentAt:     base,
		})
		staleErr := eng.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_stale_agy", SenderOpenID: "ou_owner", ChatID: "oc_owner",
			MessageID: "om_stale_agy", Kind: "answer", QuestionID: "antigravity-desktop-stale-1", Label: "确定",
		})
		if !errors.Is(staleErr, errDesktopClientClickRequired) {
			t.Fatalf("expected errDesktopClientClickRequired for stale desktop card click, got %v", staleErr)
		}
		if p.resolvedIx["antigravity-desktop-stale-1"] != nil {
			t.Fatalf("stale desktop click MUST NOT call ResolveInteraction")
		}
		stalePatch := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "stale desktop patch")
		if btns := extractAnswerButtonActions(t, stalePatch.card); len(btns) != 0 {
			t.Fatalf("stale desktop degraded card must have zero answer buttons, got %+v", btns)
		}

		// Subcase C: keep tracking a live conflict without re-submitting or reminding.
		p.mu.Lock()
		p.interactions = []persona.Interaction{
			{
				ID:        "ix_409_live",
				SessionID: "c0de-live-409",
				Kind:      "question",
				Questions: []map[string]any{
					{"question": "确认继续？", "options": []any{map[string]any{"label": "继续"}, map[string]any{"label": "放弃"}}},
				},
			},
		}
		p.resolveErr = &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: 409, Cause: persona.ErrInteractionConflict}
		p.mu.Unlock()
		if sent := eng.RunMonitorTick(t.Context(), base.Add(10*time.Second)); sent != 1 {
			t.Fatalf("expected 1 card for ix_409_live, got %d", sent)
		}
		ev409 := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "ix_409_live card")
		err409 := eng.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_409_click", SenderOpenID: "ou_owner", ChatID: "oc_owner",
			MessageID: ev409.msgID, Kind: "answer", QuestionID: "ix_409_live", Label: "继续",
		})
		if !errors.Is(err409, persona.ErrInteractionConflict) {
			t.Fatalf("expected ErrInteractionConflict on 409, got %v", err409)
		}
		state := eng.snapshotGlobalApprovalsState()
		if r := state.Items["ix:ix_409_live"]; !r.blocked() || r.CardMsgID != ev409.msgID || state.Terminal["ix:ix_409_live"].At != 0 {
			t.Fatal("live interaction must remain tracked for client confirmation")
		}
		for {
			patch := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "ix_409_live error patch")
			if patch.msgID != ev409.msgID {
				continue
			}
			if len(extractAnswerButtonActions(t, patch.card)) != 0 || !strings.Contains(marshalBridgeCardUnescaped(t, patch.card), "客户端") {
				t.Fatalf("unexpected conflict card: %v", patch.card)
			}
			break
		}
		if sent := eng.RunMonitorTick(t.Context(), base.Add(20*time.Second)); sent != 0 {
			t.Fatalf("next poll after 409 conflict MUST NOT push duplicate card, got %d", sent)
		}

		// Subcase D: Two legitimate non-desktop permission prompts with same command are NOT falsely loop-broken!
		p.mu.Lock()
		p.resolveErr = nil
		p.interactions = []persona.Interaction{
			{ID: "ix_perm_1", SessionID: "agy-worker-1", Kind: "permission", ToolName: "Bash", Command: "git status"},
		}
		p.mu.Unlock()
		eng.RunMonitorTick(t.Context(), base.Add(30*time.Second))
		if sent := eng.RunMonitorTick(t.Context(), base.Add(70*time.Second)); sent != 1 {
			t.Fatalf("expected ix_perm_1 forwarded after grace period, got %d", sent)
		}
		evP1 := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "ix_perm_1 card")
		assertRetryButtonsPresent(t, evP1.card, "ix_perm_1", "允许继续", "拒绝")
		if err := eng.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_p1", SenderOpenID: "ou_owner", ChatID: "oc_owner",
			MessageID: evP1.msgID, Kind: "answer", QuestionID: "ix_perm_1", Label: "允许继续",
		}); err != nil {
			t.Fatalf("ix_perm_1 click failed: %v", err)
		}
		_ = waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "ix_perm_1 ok patch")

		p.mu.Lock()
		p.interactions = []persona.Interaction{
			{ID: "ix_perm_2", SessionID: "agy-worker-1", Kind: "permission", ToolName: "Bash", Command: "git status"},
		}
		p.mu.Unlock()
		eng.RunMonitorTick(t.Context(), base.Add(80*time.Second))
		if sent := eng.RunMonitorTick(t.Context(), base.Add(120*time.Second)); sent != 1 {
			t.Fatalf("expected ix_perm_2 forwarded after grace period, got %d", sent)
		}
		evP2 := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "ix_perm_2 card")
		assertRetryButtonsPresent(t, evP2.card, "ix_perm_2", "允许继续", "拒绝")
	})
}

// Use the real paginated client for task discovery, with local stand-ins for delivery and details.
type pagedTaskPersona struct {
	*globalApprovalPersona
	client *persona.Client
}

func (p *pagedTaskPersona) ListTasks(ctx context.Context) ([]persona.TaskSummary, error) {
	return p.client.ListTasks(ctx)
}

func TestPartialTaskPagesCannotResolveApproval(t *testing.T) {
	var round atomic.Int32
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "" {
			fmt.Fprint(w, `{"tasks":[{"id":"pending","phase":"queued"}],"next_cursor":"page+2"}`)
			return
		}
		if r.URL.Query().Get("cursor") != "page+2" {
			t.Error("cursor was not preserved")
		}
		switch round.Load() {
		case 1:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case 2:
			fmt.Fprint(w, `{"tasks":[],"next_cursor":"page+2"}`)
		case 3:
			fmt.Fprint(w, `{"tasks":[{"id":"decision","phase":"needs_you","done_at":"2026-12-27T10:12:00Z"}]}`)
		default:
			fmt.Fprint(w, `{"tasks":[{"id":"decision","phase":"needs_you"}]}`)
		}
	}))
	defer hub.Close()
	client, err := persona.NewClient(hub.URL, "test")
	if err != nil {
		t.Fatal(err)
	}
	p := &pagedTaskPersona{newGlobalApprovalPersona(), client}
	p.taskDetails["decision"] = &persona.TaskDetail{}
	p.taskDetails["pending"] = &persona.TaskDetail{}
	bot := &monitorFakeBot{sentCh: make(chan fakeCardEvent, 4), patchedCh: make(chan fakeCardEvent, 4)}
	eng, _, _ := newMonitorTestEngine(t, bot, p)
	base := time.Now()
	if sent := eng.RunMonitorTick(t.Context(), base); sent != 1 {
		t.Fatalf("expected one approval from page two, got %d", sent)
	}
	for _, n := range []int32{1, 2, 0, 3} {
		round.Store(n)
		eng.RunMonitorTick(t.Context(), base.Add(time.Minute))
		remaining := len(eng.snapshotGlobalApprovalsState().Items)
		if n == 3 {
			if remaining != 0 || len(bot.patchedCh) != 1 {
				t.Fatalf("done task must resolve once: remaining=%d patches=%d", remaining, len(bot.patchedCh))
			}
		} else if remaining != 1 || len(bot.patchedCh) != 0 || len(bot.sentCh) != 1 {
			t.Fatalf("round %d lost or duplicated a live decision: remaining=%d patches=%d sends=%d", n, remaining, len(bot.patchedCh), len(bot.sentCh))
		}
	}
}
