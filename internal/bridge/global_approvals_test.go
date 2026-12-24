// Package bridge tests for global Persona background approval forwarding, writeback,
// deduplication, restart persistence, permission grace period, and needs_you routing.
// Author: xiaolicheng
package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

type globalApprovalPersona struct {
	mu           sync.Mutex
	interactions []persona.Interaction
	ixErr        error
	plans        []persona.TaskPlan
	planErr      error
	tasks        []persona.TaskSummary
	taskDetails  map[string]*persona.TaskDetail
	taskErr      error
	sessions     []persona.SessionSummary

	resolvedIx  map[string]map[string]any
	startedPlan []string
	dismissed   []string
	sentMsgs    []string
	startErr    error
	resolveErr  error
	sendErr     error
}

func newGlobalApprovalPersona() *globalApprovalPersona {
	return &globalApprovalPersona{
		taskDetails: map[string]*persona.TaskDetail{},
		resolvedIx:  map[string]map[string]any{},
	}
}

func (p *globalApprovalPersona) StartConversation(_ context.Context, _, _ string) (string, string, error) {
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
func (p *globalApprovalPersona) ListSessions(_ context.Context, _ int) ([]persona.SessionSummary, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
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
	defer p.mu.Unlock()
	if p.resolveErr != nil {
		return p.resolveErr
	}
	p.resolvedIx[ixID] = payload
	// Simulate Persona removing resolved interaction from pending list.
	kept := p.interactions[:0]
	for _, ix := range p.interactions {
		if ix.ID != ixID {
			kept = append(kept, ix)
		}
	}
	p.interactions = kept
	return nil
}
func (p *globalApprovalPersona) ListTaskPlans(_ context.Context, _ string) ([]persona.TaskPlan, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.planErr != nil {
		return nil, p.planErr
	}
	return append([]persona.TaskPlan(nil), p.plans...), nil
}
func (p *globalApprovalPersona) StartTaskPlan(_ context.Context, planID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.startErr != nil {
		return p.startErr
	}
	p.startedPlan = append(p.startedPlan, planID)
	for i := range p.plans {
		if p.plans[i].ID == planID {
			p.plans[i].State = "started"
		}
	}
	return nil
}
func (p *globalApprovalPersona) DismissTaskPlan(_ context.Context, planID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dismissed = append(p.dismissed, planID)
	for i := range p.plans {
		if p.plans[i].ID == planID {
			p.plans[i].State = "dismissed"
		}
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
func (p *globalApprovalPersona) GetTask(_ context.Context, taskID string) (*persona.TaskDetail, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if d, ok := p.taskDetails[taskID]; ok {
		return d, nil
	}
	return nil, errors.New("not found")
}

func TestGlobalApprovalsForwardDetachedQuestionAndPlanWithRestartDedup(t *testing.T) {
	bot := &monitorFakeBot{}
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

	// 0 active Lark tasks, yet detached background question + plan MUST both be forwarded immediately.
	if sent := eng.RunMonitorTick(t.Context(), base); sent != 2 {
		t.Fatalf("expected 2 global approval cards sent with 0 active Lark tasks, got %d", sent)
	}
	bot.mu.Lock()
	raw1, _ := json.Marshal(bot.sentCards[0])
	raw2, _ := json.Marshal(bot.sentCards[1])
	bot.mu.Unlock()
	if !strings.Contains(string(raw1), "官网线索收尾") || !strings.Contains(string(raw1), "推送并起预览（推荐）") {
		t.Fatalf("expected rich question card forwarded to Lark, got: %s", raw1)
	}
	if !strings.Contains(string(raw2), "DPSG-1295分支推送与Web预览") || !strings.Contains(string(raw2), "plan:plan_bg_1") {
		t.Fatalf("expected concrete subtask title & plan button id in Lark card, got: %s", raw2)
	}

	// Next tick must deduplicate (0 new cards).
	if sent := eng.RunMonitorTick(t.Context(), base.Add(30*time.Second)); sent != 0 {
		t.Fatalf("expected 0 duplicate cards on next tick, got %d", sent)
	}

	// Simulate bridge restart with the same persisted store -> still must NOT re-send!
	engRestarted := NewEngine(cfg, st, p, bot, bot)
	if sent := engRestarted.RunMonitorTick(t.Context(), base.Add(1*time.Minute)); sent != 0 {
		t.Fatalf("expected 0 duplicate cards after restart, got %d", sent)
	}

	// Clicking Lark buttons on the restarted engine writes back directly to Persona Hub and patches green cards.
	err := engRestarted.HandleCardAction(t.Context(), CardAction{
		EventID:      "ev_ans_1",
		SenderOpenID: "ou_owner",
		ChatID:       "oc_owner",
		Kind:         "answer",
		QuestionID:   "ix_bg_1",
		Label:        "推送并起预览（推荐）",
	})
	if err != nil {
		t.Fatalf("HandleCardAction for global interaction failed: %v", err)
	}
	if got := p.resolvedIx["ix_bg_1"]; got == nil {
		t.Fatalf("expected ResolveInteraction called for ix_bg_1")
	}

	err = engRestarted.HandleCardAction(t.Context(), CardAction{
		EventID:      "ev_plan_1",
		SenderOpenID: "ou_owner",
		ChatID:       "oc_owner",
		Kind:         "answer",
		QuestionID:   "plan:plan_bg_1",
		Label:        "确认启动（推荐）",
	})
	if err != nil {
		t.Fatalf("HandleCardAction for global plan failed: %v", err)
	}
	if len(p.startedPlan) != 1 || p.startedPlan[0] != "plan_bg_1" {
		t.Fatalf("expected StartTaskPlan(plan_bg_1), got %v", p.startedPlan)
	}
	bot.mu.Lock()
	patchedCount := len(bot.patchedCards)
	bot.mu.Unlock()
	if patchedCount != 2 {
		t.Fatalf("expected both forwarded cards patched to green AnsweredCard, got %d", patchedCount)
	}
}

func TestGlobalApprovalsAdversarialWritebackFailureDoesNotFakeGreen(t *testing.T) {
	bot := &monitorFakeBot{}
	p := newGlobalApprovalPersona()
	p.plans = []persona.TaskPlan{{ID: "plan_fail", State: "pending", Tasks: []map[string]any{{"title": "部署预检"}}}}
	p.startErr = errors.New("Persona hub busy")

	eng, _, _ := newMonitorTestEngine(t, bot, p)
	base := time.Date(2026, 12, 24, 11, 5, 0, 0, time.Local)
	if sent := eng.RunMonitorTick(t.Context(), base); sent != 1 {
		t.Fatalf("expected 1 plan card sent, got %d", sent)
	}

	err := eng.HandleCardAction(t.Context(), CardAction{
		EventID:      "ev_fail_1",
		SenderOpenID: "ou_owner",
		ChatID:       "oc_owner",
		Kind:         "answer",
		QuestionID:   "plan:plan_fail",
		Label:        "确认启动（推荐）",
	})
	if err == nil {
		t.Fatalf("expected HandleCardAction to return error when StartTaskPlan fails")
	}
	bot.mu.Lock()
	patchedRaw, _ := json.Marshal(bot.patchedCards)
	bot.mu.Unlock()
	if strings.Contains(string(patchedRaw), "已同步提交给 Persona") {
		t.Fatalf("writeback failure MUST NOT patch a green confirmed card, got: %s", patchedRaw)
	}
	if !strings.Contains(string(patchedRaw), "拍板回写失败") || !strings.Contains(string(patchedRaw), "确认启动（推荐）") {
		t.Fatalf("expected explicit failure alert card retaining retry buttons, got: %s", patchedRaw)
	}
	// Record must still remain tracked so owner can retry after transient error clears.
	if st := eng.loadGlobalApprovalsState(); len(st.Items) != 1 {
		t.Fatalf("expected failed approval record retained for retry, got %d", len(st.Items))
	}

	// Retry once Persona recovers -> must succeed and clear record.
	p.startErr = nil
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID:      "ev_retry_1",
		SenderOpenID: "ou_owner",
		ChatID:       "oc_owner",
		Kind:         "answer",
		QuestionID:   "plan:plan_fail",
		Label:        "确认启动（推荐）",
	}); err != nil {
		t.Fatalf("expected retry after transient error to succeed, got %v", err)
	}
	if st := eng.loadGlobalApprovalsState(); len(st.Items) != 0 {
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
		TaskID:           "tsk_live",
		Title:            "活跃任务",
		Status:           "running",
		ChatID:           "oc_owner",
		PersonaSessionID: "ses_live_lark",
		CreatedAt:        time.Now(),
	})

	// Monitor tick must NOT double-send items owned by an active Lark turn (0 global cards; periodic progress suppressed by disabling ProgressIntervalMin).
	eng.cfg.Notifications.ProgressIntervalMin = 0
	if sent := eng.RunMonitorTick(t.Context(), time.Now()); sent != 0 {
		t.Fatalf("expected 0 global cards for active Lark session, got %d", sent)
	}
}

func TestGlobalApprovalsPermissionGracePeriodSuppressesTransientNoise(t *testing.T) {
	bot := &monitorFakeBot{}
	p := newGlobalApprovalPersona()
	p.interactions = []persona.Interaction{
		{ID: "ix_perm_fast", SessionID: "ses_worker_1", Kind: "permission", ToolTitle: "echo SESSION_ID"},
	}

	eng, _, _ := newMonitorTestEngine(t, bot, p)
	t0 := time.Date(2026, 12, 24, 11, 10, 0, 0, time.Local)

	// First sight & within 35s grace period -> 0 cards (gives Persona supervisor time to auto-approve).
	if sent := eng.RunMonitorTick(t.Context(), t0); sent != 0 {
		t.Fatalf("expected 0 cards on initial permission sight, got %d", sent)
	}
	if sent := eng.RunMonitorTick(t.Context(), t0.Add(20*time.Second)); sent != 0 {
		t.Fatalf("expected 0 cards within grace period, got %d", sent)
	}
	// Still stuck after 40s -> MUST forward to Lark so owner isn't blocked.
	if sent := eng.RunMonitorTick(t.Context(), t0.Add(40*time.Second)); sent != 1 {
		t.Fatalf("expected permission card forwarded after grace period, got %d", sent)
	}
}

func TestGlobalApprovalsNeedsYouTasksSplitEscalationVsNormalReply(t *testing.T) {
	bot := &monitorFakeBot{}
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
					{Label: "批准推送（推荐）", LeadsTo: "解锁可写权限", GrantsExecute: true},
					{Label: "暂不操作", LeadsTo: "保持本地提交"},
				},
			},
		},
	}
	p.taskDetails["todo_escalate"] = dEsc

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

	eng, _, _ := newMonitorTestEngine(t, bot, p)
	base := time.Date(2026, 12, 24, 11, 20, 0, 0, time.Local)
	if sent := eng.RunMonitorTick(t.Context(), base); sent != 2 {
		t.Fatalf("expected 2 needs_you cards forwarded, got %d", sent)
	}

	bot.mu.Lock()
	escJSON, _ := json.Marshal(bot.sentCards[0])
	normJSON, _ := json.Marshal(bot.sentCards[1])
	bot.mu.Unlock()

	// Escalation task must warn about native Persona client button (no misleading text-reply hint).
	if !strings.Contains(string(escJSON), "涉及只读权限解锁") || !strings.Contains(string(escJSON), "/todos/todo_escalate") {
		t.Fatalf("expected explicit client-click escalation alert, got: %s", escJSON)
	}
	// Normal needs_you task must provide interactive Lark buttons targeting supervisor session.
	if !strings.Contains(string(normJSON), "taskask:todo_normal") || !strings.Contains(string(normJSON), "排在最后（推荐）") {
		t.Fatalf("expected interactive approval buttons for normal needs_you task, got: %s", normJSON)
	}

	// Clicking normal decision button sends owner's choice directly to supervisor session (NOT dead child).
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID:      "ev_norm_1",
		SenderOpenID: "ou_owner",
		ChatID:       "oc_owner",
		Kind:         "answer",
		QuestionID:   "taskask:todo_normal",
		Label:        "排在最后（推荐）",
	}); err != nil {
		t.Fatalf("HandleCardAction for taskask failed: %v", err)
	}
	if len(p.sentMsgs) != 1 || !strings.HasPrefix(p.sentMsgs[0], "mac_boss/agy-sup-normal:") || !strings.Contains(p.sentMsgs[0], "排在最后（推荐）") {
		t.Fatalf("expected reply routed to supervisor session, got %v", p.sentMsgs)
	}
}

func TestGlobalApprovalsExternalResolutionAndTransientErrorSafetyAndReminder(t *testing.T) {
	bot := &monitorFakeBot{}
	p := newGlobalApprovalPersona()
	p.interactions = []persona.Interaction{
		{ID: "ix_ext", SessionID: "ses_bg", Kind: "question", Summary: "外端处理测试"},
	}

	eng, _, _ := newMonitorTestEngine(t, bot, p)
	base := time.Date(2026, 12, 24, 11, 30, 0, 0, time.Local)
	if sent := eng.RunMonitorTick(t.Context(), base); sent != 1 {
		t.Fatalf("expected 1 initial card, got %d", sent)
	}

	// Adversarial: transient ListInteractions API error MUST NOT falsely mark card as resolved!
	p.ixErr = errors.New("connection refused")
	if sent := eng.RunMonitorTick(t.Context(), base.Add(1*time.Minute)); sent != 0 {
		t.Fatalf("expected 0 sends on API error, got %d", sent)
	}
	bot.mu.Lock()
	if len(bot.patchedCards) != 0 {
		t.Fatalf("API error must NOT patch card as externally resolved")
	}
	bot.mu.Unlock()

	// Recover API; wait 11 minutes -> should send 1 reminder card (default ApprovalRemindMin=10).
	p.ixErr = nil
	if sent := eng.RunMonitorTick(t.Context(), base.Add(11*time.Minute)); sent != 1 {
		t.Fatalf("expected 1 approval reminder after 11m, got %d", sent)
	}
	// Within 30m reminder cooldown -> 0 reminders.
	if sent := eng.RunMonitorTick(t.Context(), base.Add(16*time.Minute)); sent != 0 {
		t.Fatalf("expected 0 reminders within 30m cooldown, got %d", sent)
	}

	// Owner resolves directly in Persona Desktop -> next successful poll clears record & patches Lark card green.
	p.interactions = nil
	_ = eng.RunMonitorTick(t.Context(), base.Add(17*time.Minute))
	bot.mu.Lock()
	patchedRaw, _ := json.Marshal(bot.patchedCards)
	bot.mu.Unlock()
	if !strings.Contains(string(patchedRaw), "已在 Persona 客户端完成确认") {
		t.Fatalf("expected original Lark card patched as resolved in Persona client, got: %s", patchedRaw)
	}
	if st := eng.loadGlobalApprovalsState(); len(st.Items) != 0 {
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
		QuestionID:   "scr_real_1",
		Label:        "允许继续",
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
		QuestionID:   "scr_real_1",
		Label:        "Apply now",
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
