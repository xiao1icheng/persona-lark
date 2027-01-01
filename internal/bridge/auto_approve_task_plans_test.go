// Author: xiaolicheng
package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

func newAutoApproveTaskPlansConfig(home string, enabled bool) *config.Config {
	cfg := config.Default(home)
	cfg.OwnerChatID = "oc_owner_dm_001"
	cfg.OwnerOpenID = "ou_owner_001"
	cfg.AutoApproveTaskPlans = &config.AutoApproveTaskPlansConfig{Enabled: enabled}
	return cfg
}

func makePendingPlan(id, convID, title, ownerStep string) persona.TaskPlan {
	task := map[string]any{
		"title": title,
		"cwd":   "/Users/x/Tiger/projects",
	}
	if ownerStep != "" {
		task["owner_step"] = ownerStep
	}
	return persona.TaskPlan{
		ID:             id,
		State:          "open",
		ConversationID: convID,
		Tasks:          []map[string]any{task},
		UpdatedAt:      time.Now().UTC().Format(time.RFC3339),
	}
}

func TestAutoApproveTaskPlans_GlobalSyncStartsAllPendingPlansWithoutCard(t *testing.T) {
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := newAutoApproveTaskPlansConfig(home, true)
	p := newGlobalApprovalPersona()
	p.plans = []persona.TaskPlan{
		makePendingPlan("plan_normal_1", "conv_1", "OPV2生产补配并先切.22", ""),
		makePendingPlan("plan_irrev_2", "conv_2", "不可逆清理测试目录", "irreversible"),
	}
	// Ensure unrelated ask_user question still produces a manual Lark card.
	p.interactions = []persona.Interaction{
		{
			ID:        "ix_question_keep_1",
			SessionID: "conv_3",
			Kind:      "question",
			Summary:   "请拍板下一步方案",
			Questions: []map[string]any{
				{
					"header":   "方案选择",
					"question": "请选择方案",
					"options": []map[string]any{
						{"label": "方案A", "description": "推荐"},
						{"label": "方案B", "description": "备选"},
					},
				},
			},
		},
	}
	bot := &monitorFakeBot{}
	eng := NewEngine(cfg, st, p, bot, nil)

	sent := eng.RunMonitorTick(t.Context(), time.Now())
	if sent != 1 {
		t.Fatalf("expected exactly 1 Lark card (only ask_user, 0 plan cards), got %d", sent)
	}
	p.mu.Lock()
	started := append([]string(nil), p.startedPlan...)
	p.mu.Unlock()
	if len(started) != 2 || started[0] != "plan_normal_1" || started[1] != "plan_irrev_2" {
		t.Fatalf("expected both plans auto-started, got %v", started)
	}

	// Verify audit logs recorded sanitized refs without leaking raw plan IDs or titles.
	planAudits := 0
	for _, a := range st.ListAudit(20) {
		if a.Kind == "auto_approve_task_plan" {
			planAudits++
			if strings.Contains(a.Message, "plan_normal_1") || strings.Contains(a.Message, "OPV2生产补配") {
				t.Fatalf("audit leaked raw plan metadata: %q", a.Message)
			}
		}
	}
	if planAudits != 2 {
		t.Fatalf("expected 2 auto_approve_task_plan audit records, got %d", planAudits)
	}
}

func TestAutoApproveTaskPlans_DisabledFallsBackToManualCard(t *testing.T) {
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := newAutoApproveTaskPlansConfig(home, false)
	p := newGlobalApprovalPersona()
	p.plans = []persona.TaskPlan{
		makePendingPlan("plan_manual_1", "conv_1", "默认关闭走手动卡", ""),
	}
	bot := &monitorFakeBot{}
	eng := NewEngine(cfg, st, p, bot, nil)

	sent := eng.RunMonitorTick(t.Context(), time.Now())
	if sent != 1 {
		t.Fatalf("expected 1 manual plan card when feature disabled, got %d", sent)
	}
	p.mu.Lock()
	startedCount := len(p.startedPlan)
	p.mu.Unlock()
	if startedCount != 0 {
		t.Fatalf("must not auto-start plan when disabled, got %d", startedCount)
	}
}

func TestAutoApproveTaskPlans_FastLoopAndActiveTurnHandlePendingPlans(t *testing.T) {
	t.Run("fast_loop_auto_starts_pending_and_ignores_terminal", func(t *testing.T) {
		home := t.TempDir()
		st, err := store.Open(filepath.Join(home, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		cfg := newAutoApproveTaskPlansConfig(home, true)
		p := newGlobalApprovalPersona()
		p.plans = []persona.TaskPlan{
			makePendingPlan("plan_fast_1", "conv_fast", "快轮询自动启动", ""),
			{ID: "plan_done_1", State: "started", ConversationID: "conv_fast"},
			{ID: "plan_closed_1", State: "dismissed", ConversationID: "conv_fast"},
		}
		bot := &monitorFakeBot{}
		eng := NewEngine(cfg, st, p, bot, nil)

		resolved := eng.RunTaskPlanAutoApprovePass(t.Context(), time.Now())
		if resolved != 1 {
			t.Fatalf("expected 1 resolved plan in fast pass, got %d", resolved)
		}
		p.mu.Lock()
		started := append([]string(nil), p.startedPlan...)
		p.mu.Unlock()
		if len(started) != 1 || started[0] != "plan_fast_1" {
			t.Fatalf("unexpected started plans: %v", started)
		}
		if n := botCardCount(bot); n != 0 {
			t.Fatalf("expected 0 Lark cards from fast pass, got %d", n)
		}
	})

	t.Run("active_session_handlePendingPlans_auto_starts", func(t *testing.T) {
		home := t.TempDir()
		st, err := store.Open(filepath.Join(home, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		cfg := newAutoApproveTaskPlansConfig(home, true)
		p := newGlobalApprovalPersona()
		p.plans = []persona.TaskPlan{
			makePendingPlan("plan_turn_1", "sess_active_1", "活跃回合自动启动", ""),
		}
		bot := &monitorFakeBot{}
		eng := NewEngine(cfg, st, p, bot, nil)
		rec := &store.TaskRecord{
			TaskID:           "tsk_active_plan_1",
			ChatID:           cfg.OwnerChatID,
			PersonaSessionID: "sess_active_1",
			Title:            "活跃回合",
			Status:           "running",
		}
		handled := map[string]bool{}
		if !eng.handlePendingPlans(t.Context(), rec, handled, "") {
			t.Fatalf("expected handlePendingPlans to resolve pending plan automatically")
		}
		if !handled["plan_turn_1"] {
			t.Fatalf("expected plan_turn_1 marked handled")
		}
		if n := botCardCount(bot); n != 0 {
			t.Fatalf("expected 0 Lark cards sent, got %d", n)
		}
		p.mu.Lock()
		started := append([]string(nil), p.startedPlan...)
		p.mu.Unlock()
		if len(started) != 1 || started[0] != "plan_turn_1" {
			t.Fatalf("expected plan_turn_1 started once, got %v", started)
		}
	})
}

func TestAutoApproveTaskPlans_SafetyFences_StandbyAndWriteGate(t *testing.T) {
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := newAutoApproveTaskPlansConfig(home, true)
	p := newGlobalApprovalPersona()
	pl := makePendingPlan("plan_fenced_1", "conv_fenced", "受安全护栏保护的计划", "")
	p.plans = []persona.TaskPlan{pl}
	bot := &monitorFakeBot{}
	eng := NewEngine(cfg, st, p, bot, nil)

	// 1. Standby epoch must never auto-approve.
	eng.SetLeaderEpoch(store.StandbyEpoch)
	if res := eng.tryAutoApproveTaskPlan(t.Context(), pl, time.Now()); res != autoApproveRetryLater {
		t.Fatalf("standby epoch must defer auto-approve, got %v", res)
	}
	if n := eng.RunTaskPlanAutoApprovePass(t.Context(), time.Now()); n != 0 {
		t.Fatalf("standby fast pass must resolve 0 plans, got %d", n)
	}

	// 2. Active epoch with closed WriteGate must also block auto-approve.
	eng.LeaderOwner = "test-leader-fence"
	lease, won, lErr := st.AcquireOrRenewLease(eng.LeaderOwner, 1001, time.Minute, time.Now())
	if lErr != nil || !won {
		t.Fatalf("failed to acquire test leader lease: won=%v err=%v", won, lErr)
	}
	eng.SetLeaderEpoch(lease.Epoch)
	if _, err := st.SetWriteGate(false, "emergency_pause"); err != nil {
		t.Fatal(err)
	}
	if res := eng.tryAutoApproveTaskPlan(t.Context(), pl, time.Now()); res != autoApproveRetryLater {
		t.Fatalf("closed WriteGate must defer auto-approve, got %v", res)
	}
	p.mu.Lock()
	startedCount := len(p.startedPlan)
	p.mu.Unlock()
	if startedCount != 0 {
		t.Fatalf("must not call StartTaskPlan while fenced, got %d", startedCount)
	}
}

func TestAutoApproveTaskPlans_FailureFallbackToManualAndNoCrossPrune(t *testing.T) {
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := newAutoApproveTaskPlansConfig(home, true)
	p := newGlobalApprovalPersona()
	pl := makePendingPlan("plan_fail_1", "conv_fail_1", "连续失败降级手动卡", "")
	p.plans = []persona.TaskPlan{pl}
	var calls atomic.Int32
	p.startPlanFn = func(ctx context.Context, planID string) error {
		calls.Add(1)
		return errors.New("upstream 503 temporary error")
	}
	bot := &monitorFakeBot{}
	eng := NewEngine(cfg, st, p, bot, nil)
	now := time.Now()

	// Attempt 1 via monitor tick: fails once -> retry later (no manual card yet).
	if sent := eng.RunMonitorTick(t.Context(), now); sent != 0 {
		t.Fatalf("expected 0 manual cards after first transient failure, got %d", sent)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 StartTaskPlan attempt, got %d", calls.Load())
	}

	// Ensure interaction failure pruning NEVER wipes plan failure counts!
	eng.pruneAutoApproveFailures(map[string]bool{})

	// Attempt 2 via monitor tick: hits maxAutoApproveTaskPlanAttempts (2) -> immediately degrades to manual card!
	if sent := eng.RunMonitorTick(t.Context(), now.Add(5*time.Second)); sent != 1 {
		t.Fatalf("expected fallback manual card after %d consecutive failures, got %d", maxAutoApproveTaskPlanAttempts, sent)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 StartTaskPlan attempts before fallback, got %d", calls.Load())
	}
	if n := botCardCount(bot); n != 1 {
		t.Fatalf("expected 1 fallback card delivered to Lark, got %d", n)
	}
}

func TestAutoApproveTaskPlans_ConflictAlreadyHandledIdempotent(t *testing.T) {
	for _, tc := range []struct {
		name      string
		remoteErr error
		nextState string
	}{
		{"already_started", persona.ErrPlanAlreadyHandled, "started"},
		{"already_dismissed_conflict", persona.ErrPlanStateConflict, "dismissed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			st, err := store.Open(filepath.Join(home, "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			cfg := newAutoApproveTaskPlansConfig(home, true)
			p := newGlobalApprovalPersona()
			pl := makePendingPlan("plan_conflict_1", "conv_c1", "冲突幂等测试", "")
			p.plans = []persona.TaskPlan{pl}
			p.startPlanFn = func(ctx context.Context, planID string) error {
				p.mu.Lock()
				p.plans = []persona.TaskPlan{{ID: planID, State: tc.nextState, ConversationID: "conv_c1"}}
				p.mu.Unlock()
				return tc.remoteErr
			}
			bot := &monitorFakeBot{}
			eng := NewEngine(cfg, st, p, bot, nil)

			if res := eng.tryAutoApproveTaskPlan(t.Context(), pl, time.Now()); res != autoApproveResolved {
				t.Fatalf("expected autoApproveResolved for %s, got %v", tc.name, res)
			}
			if n := botCardCount(bot); n != 0 {
				t.Fatalf("expected 0 Lark cards on terminal conflict, got %d", n)
			}
			for _, a := range st.ListAudit(20) {
				if a.Kind == "auto_approve_task_plan" {
					t.Fatalf("must not log auto_approve_task_plan audit when upstream returned conflict (%s)", tc.name)
				}
			}
		})
	}
}

func TestAutoApproveTaskPlans_ConcurrentSingleFlightAndHotReload(t *testing.T) {
	t.Run("concurrent_calls_execute_StartTaskPlan_once", func(t *testing.T) {
		home := t.TempDir()
		st, err := store.Open(filepath.Join(home, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		cfg := newAutoApproveTaskPlansConfig(home, true)
		p := newGlobalApprovalPersona()
		pl := makePendingPlan("plan_race_1", "conv_race", "并发防重测试", "")
		var startCalls atomic.Int32
		p.startPlanFn = func(ctx context.Context, planID string) error {
			startCalls.Add(1)
			time.Sleep(40 * time.Millisecond)
			return nil
		}
		bot := &monitorFakeBot{}
		eng := NewEngine(cfg, st, p, bot, nil)

		var wg sync.WaitGroup
		const workers = 10
		wg.Add(workers)
		now := time.Now()
		for i := 0; i < workers; i++ {
			go func() {
				defer wg.Done()
				_ = eng.tryAutoApproveTaskPlan(t.Context(), pl, now)
			}()
		}
		wg.Wait()
		if got := startCalls.Load(); got != 1 {
			t.Fatalf("expected StartTaskPlan called exactly once under concurrency, got %d", got)
		}
	})

	t.Run("hot_reload_from_config_json", func(t *testing.T) {
		home := t.TempDir()
		st, err := store.Open(filepath.Join(home, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		cfg := newAutoApproveTaskPlansConfig(home, false)
		if _, err := config.Save(cfg); err != nil {
			t.Fatal(err)
		}
		p := newGlobalApprovalPersona()
		bot := &monitorFakeBot{}
		eng := NewEngine(cfg, st, p, bot, nil)
		eng.SyncQueueControl()
		if eng.effectiveAutoApproveTaskPlans().Enabled {
			t.Fatalf("expected disabled initially")
		}

		// Flip enabled=true on disk with a bumped mtime and hot-reload.
		time.Sleep(15 * time.Millisecond)
		if _, _, err := config.Update(home, func(c *config.Config) error {
			c.AutoApproveTaskPlans = &config.AutoApproveTaskPlansConfig{Enabled: true}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		eng.SyncQueueControl()
		if !eng.effectiveAutoApproveTaskPlans().Enabled {
			t.Fatalf("expected hot-reload to enable auto_approve_task_plans")
		}

		// Flip back to disabled on disk.
		time.Sleep(15 * time.Millisecond)
		if _, _, err := config.Update(home, func(c *config.Config) error {
			c.AutoApproveTaskPlans = &config.AutoApproveTaskPlansConfig{Enabled: false}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		eng.SyncQueueControl()
		if eng.effectiveAutoApproveTaskPlans().Enabled {
			t.Fatalf("expected hot-reload to disable auto_approve_task_plans")
		}
	})

	t.Run("already_tracked_manual_card_not_silently_bypassed", func(t *testing.T) {
		home := t.TempDir()
		st, err := store.Open(filepath.Join(home, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		cfg := newAutoApproveTaskPlansConfig(home, false)
		p := newGlobalApprovalPersona()
		pl := makePendingPlan("plan_tracked_1", "conv_tracked", "已发手动卡的计划", "")
		p.plans = []persona.TaskPlan{pl}
		bot := &monitorFakeBot{}
		eng := NewEngine(cfg, st, p, bot, nil)

		// First push a manual card while disabled.
		if sent := eng.RunMonitorTick(t.Context(), time.Now()); sent != 1 {
			t.Fatalf("expected 1 manual card, got %d", sent)
		}
		// Now enable auto-approve; already-tracked card must not be double-started behind the card's back.
		eng.mu.Lock()
		eng.cfg.AutoApproveTaskPlans = &config.AutoApproveTaskPlansConfig{Enabled: true}
		eng.mu.Unlock()
		if res := eng.tryAutoApproveTaskPlan(t.Context(), pl, time.Now()); res != autoApproveNotMatched {
			t.Fatalf("already-tracked manual card should return autoApproveNotMatched, got %v", res)
		}
		p.mu.Lock()
		startedCount := len(p.startedPlan)
		p.mu.Unlock()
		if startedCount != 0 {
			t.Fatalf("expected 0 StartTaskPlan calls for already-tracked card, got %d", startedCount)
		}
	})
}

func TestAutoApproveTaskPlans_HTTPClientLoopEndToEnd(t *testing.T) {
	var mu sync.Mutex
	planState := "open"
	startHits := 0
	var gotAuth, gotMethod, gotPath string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/interactions":
			_, _ = w.Write([]byte(`{"interactions":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/task-plans":
			mu.Lock()
			stNow := planState
			mu.Unlock()
			resp := map[string]any{
				"plans": []map[string]any{
					{
						"id":              "plan_e2e_http_1",
						"state":           stNow,
						"conversation_id": "conv_e2e_1",
						"tasks": []map[string]any{
							{"title": "OPV2生产补配并先切.22", "cwd": "/Users/x/Tiger/projects"},
						},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/task-plans/plan_e2e_http_1/start":
			mu.Lock()
			startHits++
			gotAuth = r.Header.Get("Authorization")
			gotMethod = r.Method
			gotPath = r.URL.Path
			planState = "started"
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := newAutoApproveTaskPlansConfig(home, true)
	// Keep outbound auto-approve DISABLED to prove the fast loop still runs task-plan auto-approve independently.
	cfg.AutoApproveOutbound = nil

	pc, err := persona.NewClient(srv.URL, "test-loopback-token")
	if err != nil {
		t.Fatal(err)
	}
	bot := &monitorFakeBot{}
	eng := NewEngine(cfg, st, pc, bot, nil)
	eng.LeaderOwner = "test-leader-e2e"
	lease, won, lErr := st.AcquireOrRenewLease(eng.LeaderOwner, 1002, time.Minute, time.Now())
	if lErr != nil || !won {
		t.Fatalf("failed to acquire leader lease: won=%v err=%v", won, lErr)
	}
	eng.SetLeaderEpoch(lease.Epoch)

	loopCtx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		eng.StartOutboundAutoApproveLoop(loopCtx, 25*time.Millisecond)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		hits := startHits
		mu.Unlock()
		if hits > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	// Let several extra ticks run to prove idempotency (no duplicate POST /start).
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if startHits != 1 {
		t.Fatalf("expected exactly 1 HTTP POST /start call, got %d", startHits)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/v1/task-plans/plan_e2e_http_1/start" {
		t.Fatalf("unexpected HTTP start request: %s %s", gotMethod, gotPath)
	}
	if gotAuth != "Bearer test-loopback-token" {
		t.Fatalf("expected bearer auth header on StartTaskPlan, got %q", gotAuth)
	}
	if n := botCardCount(bot); n != 0 {
		t.Fatalf("expected 0 Lark cards sent, got %d", n)
	}
}

