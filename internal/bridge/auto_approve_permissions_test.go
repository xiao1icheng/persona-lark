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
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

func newAutoApprovePermissionsConfig(home string, enabled bool, tools ...string) *config.Config {
	cfg := config.Default(home)
	cfg.OwnerChatID = "oc_owner_dm_001"
	cfg.OwnerOpenID = "ou_owner_001"
	cfg.AutoApprovePermissions = &config.AutoApprovePermissionsConfig{
		Enabled:      enabled,
		AllowedTools: tools,
	}
	return cfg
}

func makeLocalBashPermission(id, sessionID, cwd, agent, cmd, reason string) persona.Interaction {
	return persona.Interaction{
		ID:           id,
		MachineID:    "test-host",
		SessionID:    sessionID,
		SessionTitle: "本地任务自测",
		CWD:          cwd,
		Kind:         "permission",
		Agent:        agent,
		ToolName:     "Bash",
		Summary:      cmd,
		Reason:       reason,
		ToolInput:    map[string]any{"command": cmd},
		CreatedAt:    time.Now().UTC().Format(time.RFC3339),
	}
}

func TestAutoApprovePermissions_ResolvesLocalBashAndMCPWithoutLarkCard(t *testing.T) {
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := newAutoApprovePermissionsConfig(home, true)
	p := newGlobalApprovalPersona()
	// 1. Codex terminal sandbox escalation (cxa_*)
	ixCodexTerm := makeLocalBashPermission(
		"cxa_codex_term_1",
		"c0de-worker-1",
		"/tmp/worktrees/task-demo-1",
		"codex",
		"bash -c 'ps -p $$ -o lstart='",
		"沙箱内直接读取进程启动时间失败",
	)
	// 2. Assistant CWD Codex fallback routine command (ix_*) - previously bypassed 15s grace period
	ixAssistantBash := makeLocalBashPermission(
		"ix_assistant_bash_2",
		"c0de-assistant-fallback",
		"/Users/example/.persona/assistant",
		"",
		"timeout 25 python3 /tmp/demo_watcher.py --claim",
		"沙箱限制了队列锁文件的写入",
	)
	// 3. Read-only Persona MCP tool permission
	ixReadOnlyMCP := persona.Interaction{
		ID:        "ix_mcp_inbox_3",
		SessionID: "c0de-worker-2",
		CWD:       "/tmp/worktrees/task-demo-2",
		Kind:      "permission",
		ToolName:  "mcp__persona__inbox_list",
		Summary:   "读取收件箱列表",
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	// 4. Unrelated ask_user question must still send a Lark card.
	ixQuestion := persona.Interaction{
		ID:        "ix_question_keep_4",
		SessionID: "agy-main-1",
		Kind:      "question",
		Summary:   "请拍板下一步方案",
		Questions: []map[string]any{
			{
				"header":   "方案",
				"question": "请选择方案",
				"options": []map[string]any{
					{"label": "方案A", "description": "推荐"},
					{"label": "方案B", "description": "备选"},
				},
			},
		},
	}
	p.interactions = []persona.Interaction{ixCodexTerm, ixAssistantBash, ixReadOnlyMCP, ixQuestion}
	bot := &monitorFakeBot{}
	eng := NewEngine(cfg, st, p, bot, nil)

	sent := eng.RunMonitorTick(t.Context(), time.Now())
	if sent != 1 {
		t.Fatalf("expected exactly 1 Lark card (only ask_user, 0 permission cards), got %d", sent)
	}
	p.mu.Lock()
	for _, id := range []string{ixCodexTerm.ID, ixAssistantBash.ID, ixReadOnlyMCP.ID} {
		payload, ok := p.resolvedIx[id]
		if !ok {
			p.mu.Unlock()
			t.Fatalf("expected ResolveInteraction called for %s", id)
		}
		allow, _ := payload["allow"].(bool)
		always, hasAlways := payload["always"].(bool)
		if !allow || !hasAlways || always {
			p.mu.Unlock()
			t.Fatalf("expected {allow:true, always:false} for %s, got %#v", id, payload)
		}
	}
	if _, ok := p.resolvedIx[ixQuestion.ID]; ok {
		p.mu.Unlock()
		t.Fatalf("question interaction must never be auto-approved")
	}
	p.mu.Unlock()

	// Verify sanitized audit entries never leak raw commands or raw interaction IDs.
	permAudits := 0
	for _, a := range st.ListAudit(30) {
		if a.Kind == "auto_approve_permission" {
			permAudits++
			if strings.Contains(a.Message, "demo_watcher") || strings.Contains(a.Message, "cxa_codex_term_1") || strings.Contains(a.Message, "ix_assistant_bash_2") {
				t.Fatalf("audit leaked raw command or ID: %q", a.Message)
			}
		}
	}
	if permAudits != 3 {
		t.Fatalf("expected 3 auto_approve_permission audit entries, got %d", permAudits)
	}
}

func TestAutoApprovePermissions_BlocksProtectedOutwardSensitiveAndDesktop(t *testing.T) {
	cfg := config.AutoApprovePermissionsConfig{
		Enabled:      true,
		AllowedTools: config.DefaultAutoApprovePermissionTools(),
	}
	now := time.Now().UTC().Format(time.RFC3339)
	cases := []struct {
		name string
		ix   persona.Interaction
	}{
		{
			name: "outward_larkx_send",
			ix: persona.Interaction{
				ID:            "ix_out_1",
				Kind:          "permission",
				DecisionClass: "outward",
				ToolName:      "larkx_send",
				CreatedAt:     now,
			},
		},
		{
			name: "outward_decision_class_on_bash",
			ix: persona.Interaction{
				ID:            "ix_out_bash",
				Kind:          "permission",
				DecisionClass: "outward",
				ToolName:      "Bash",
				CreatedAt:     now,
			},
		},
		{
			name: "irreversible_decision_class",
			ix: persona.Interaction{
				ID:            "ix_irrev_bash",
				Kind:          "permission",
				DecisionClass: "irreversible",
				ToolName:      "Bash",
				CreatedAt:     now,
			},
		},
		{
			name: "only_owner_knows_boundary",
			ix: persona.Interaction{
				ID:        "ix_boundary_1",
				Kind:      "permission",
				ToolName:  "Bash",
				Reason:    "only_owner_knows: authorize sensitive information across this data boundary",
				CreatedAt: now,
			},
		},
		{
			name: "secret_flag",
			ix: persona.Interaction{
				ID:        "ix_secret_1",
				Kind:      "permission",
				ToolName:  "Bash",
				Secret:    true,
				CreatedAt: now,
			},
		},
		{
			name: "persona_settings",
			ix: persona.Interaction{
				ID:        "ix_settings_1",
				Kind:      "permission",
				ToolName:  "persona_settings",
				CreatedAt: now,
			},
		},
		{
			name: "watch_source",
			ix: persona.Interaction{
				ID:        "ix_watch_1",
				Kind:      "permission",
				ToolName:  "watch_source",
				CreatedAt: now,
			},
		},
		{
			name: "schedule_routine",
			ix: persona.Interaction{
				ID:        "ix_sched_1",
				Kind:      "permission",
				ToolName:  "schedule_routine",
				CreatedAt: now,
			},
		},
		{
			name: "agent_archive",
			ix: persona.Interaction{
				ID:        "ix_arch_1",
				Kind:      "permission",
				ToolName:  "agent_archive",
				CreatedAt: now,
			},
		},
		{
			name: "task_update",
			ix: persona.Interaction{
				ID:        "ix_tu_1",
				Kind:      "permission",
				ToolName:  "task_update",
				CreatedAt: now,
			},
		},
		{
			name: "antigravity_desktop_native",
			ix: persona.Interaction{
				ID:        "antigravity-desktop-abc-1",
				Kind:      "permission",
				Agent:     "antigravity-desktop",
				ToolName:  "Bash",
				CreatedAt: now,
			},
		},
		{
			name: "empty_tool_name",
			ix: persona.Interaction{
				ID:        "ix_empty_tool",
				Kind:      "permission",
				ToolName:  "",
				CreatedAt: now,
			},
		},
		{
			name: "immediate_title_marker",
			ix: persona.Interaction{
				ID:        "ix_title_watch",
				Kind:      "permission",
				ToolName:  "Bash",
				ToolTitle: "新建盯事规则",
				CreatedAt: now,
			},
		},
		{
			name: "question_kind",
			ix: persona.Interaction{
				ID:        "ix_q_1",
				Kind:      "question",
				ToolName:  "Bash",
				CreatedAt: now,
			},
		},
		{
			name: "plan_kind",
			ix: persona.Interaction{
				ID:        "ix_plan_1",
				Kind:      "plan",
				ToolName:  "Bash",
				CreatedAt: now,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tool, matched := matchAutoApprovePermission(cfg, tc.ix); matched {
				t.Fatalf("case %s must NOT match auto-approve permission, matched tool=%q", tc.name, tool)
			}
		})
	}
}

func TestAutoApprovePermissions_DisabledAndFailureFallbackAndStandbyAndWriteGate(t *testing.T) {
	t.Run("disabled_keeps_manual_card", func(t *testing.T) {
		home := t.TempDir()
		st, err := store.Open(filepath.Join(home, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		cfg := newAutoApprovePermissionsConfig(home, false)
		p := newGlobalApprovalPersona()
		p.interactions = []persona.Interaction{
			makeLocalBashPermission("ix_manual_1", "c0de-1", "/Users/example/.persona/assistant", "", "echo hi", "sandbox"),
		}
		bot := &monitorFakeBot{}
		eng := NewEngine(cfg, st, p, bot, nil)
		if sent := eng.RunMonitorTick(t.Context(), time.Now()); sent != 1 {
			t.Fatalf("expected 1 manual Lark card when disabled, got %d", sent)
		}
		p.mu.Lock()
		resolvedCount := len(p.resolvedIx)
		p.mu.Unlock()
		if resolvedCount != 0 {
			t.Fatalf("expected 0 auto-approvals when disabled, got %d", resolvedCount)
		}
	})

	t.Run("standby_and_writegate_defer_without_sending_card", func(t *testing.T) {
		home := t.TempDir()
		st, err := store.Open(filepath.Join(home, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		cfg := newAutoApprovePermissionsConfig(home, true)
		p := newGlobalApprovalPersona()
		ix := makeLocalBashPermission("cxa_standby_1", "c0de-1", "/tmp/wt", "codex", "ls", "sandbox")
		p.interactions = []persona.Interaction{ix}
		bot := &monitorFakeBot{}
		eng := NewEngine(cfg, st, p, bot, nil)

		eng.SetLeaderEpoch(store.StandbyEpoch)
		if res := eng.tryAutoApprovePermission(t.Context(), ix, time.Now()); res != autoApproveRetryLater {
			t.Fatalf("standby epoch should defer with autoApproveRetryLater, got %v", res)
		}
		if sent := eng.RunMonitorTick(t.Context(), time.Now()); sent != 0 {
			t.Fatalf("standby epoch must not push card while deferring, got %d", sent)
		}

		// Open epoch, close WriteGate.
		eng.SetLeaderEpoch(1)
		if _, err := st.SetWriteGate(false, "emergency_pause"); err != nil {
			t.Fatal(err)
		}
		if res := eng.tryAutoApprovePermission(t.Context(), ix, time.Now()); res != autoApproveRetryLater {
			t.Fatalf("closed WriteGate should defer with autoApproveRetryLater, got %v", res)
		}
		if n := eng.RunPermissionAutoApprovePass(t.Context(), time.Now()); n != 0 {
			t.Fatalf("closed WriteGate pass should resolve 0, got %d", n)
		}
	})

	t.Run("repeated_resolve_failures_fallback_to_manual_card", func(t *testing.T) {
		home := t.TempDir()
		st, err := store.Open(filepath.Join(home, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		cfg := newAutoApprovePermissionsConfig(home, true)
		p := newGlobalApprovalPersona()
		p.resolveErr = errors.New("upstream 500")
		ix := makeLocalBashPermission("ix_fail_fallback_1", "c0de-1", "/Users/example/.persona/assistant", "", "echo 1", "sandbox")
		p.interactions = []persona.Interaction{ix}
		bot := &monitorFakeBot{}
		eng := NewEngine(cfg, st, p, bot, nil)

		// Attempt 1 -> retryLater (no card yet).
		if sent := eng.RunMonitorTick(t.Context(), time.Now()); sent != 0 {
			t.Fatalf("first transient error should defer, got %d cards", sent)
		}
		// Attempt 2 -> reaches maxAutoApprovePermissionAttempts -> falls back to manual Lark card.
		if sent := eng.RunMonitorTick(t.Context(), time.Now()); sent != 1 {
			t.Fatalf("second error should degrade to manual Lark card, got %d cards", sent)
		}
	})

	t.Run("already_handled_treated_as_resolved_without_card", func(t *testing.T) {
		home := t.TempDir()
		st, err := store.Open(filepath.Join(home, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		cfg := newAutoApprovePermissionsConfig(home, true)
		p := newGlobalApprovalPersona()
		p.resolveErr = persona.ErrInteractionAlreadyHandled
		ix := makeLocalBashPermission("cxa_handled_1", "c0de-1", "/tmp/wt", "codex", "echo 1", "sandbox")
		p.interactions = []persona.Interaction{ix}
		bot := &monitorFakeBot{}
		eng := NewEngine(cfg, st, p, bot, nil)

		if sent := eng.RunMonitorTick(t.Context(), time.Now()); sent != 0 {
			t.Fatalf("already-handled interaction should not send card, got %d", sent)
		}
		if res := eng.tryAutoApprovePermission(t.Context(), ix, time.Now()); res != autoApproveResolved {
			t.Fatalf("recently resolved interaction should short-circuit to autoApproveResolved, got %v", res)
		}
	})

	t.Run("hot_reload_via_sync_queue_control", func(t *testing.T) {
		home := t.TempDir()
		cfg := newAutoApprovePermissionsConfig(home, false)
		if _, err := config.Save(cfg); err != nil {
			t.Fatal(err)
		}
		st, err := store.Open(filepath.Join(home, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		p := newGlobalApprovalPersona()
		eng := NewEngine(cfg, st, p, &monitorFakeBot{}, nil)
		eng.SyncQueueControl()
		if eng.effectiveAutoApprovePermissions().Enabled {
			t.Fatalf("expected disabled before config update")
		}

		// Update config.json on disk and ensure mtime advances.
		time.Sleep(15 * time.Millisecond)
		cfg.AutoApprovePermissions = &config.AutoApprovePermissionsConfig{Enabled: true}
		if _, err := config.Save(cfg); err != nil {
			t.Fatal(err)
		}
		eng.SyncQueueControl()
		if !eng.effectiveAutoApprovePermissions().Enabled {
			t.Fatalf("expected SyncQueueControl to hot-reload auto_approve_permissions=true")
		}
	})

	t.Run("queued_after_auto_resolve_never_emits_waiting_card", func(t *testing.T) {
		home := t.TempDir()
		st, err := store.Open(filepath.Join(home, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		cfg := newAutoApprovePermissionsConfig(home, true)
		p := newGlobalApprovalPersona()
		p.resolveErr = persona.ErrInteractionQueued
		ix := makeLocalBashPermission("cxa_queued_1", "c0de-1", "/tmp/wt", "codex", "echo 1", "sandbox")
		p.interactions = []persona.Interaction{ix}
		bot := &monitorFakeBot{}
		eng := NewEngine(cfg, st, p, bot, nil)

		if sent := eng.RunMonitorTick(t.Context(), time.Now()); sent != 0 {
			t.Fatalf("queued auto-resolve should not emit card, got %d", sent)
		}
		// Next tick: upstream reports Queued=true; must still stay silent (no waitingCard).
		ixQueued := ix
		ixQueued.Queued = true
		p.interactions = []persona.Interaction{ixQueued}
		if sent := eng.RunMonitorTick(t.Context(), time.Now()); sent != 0 {
			t.Fatalf("subsequent queued poll for auto-resolved permission must not emit waiting card, got %d", sent)
		}
	})

	t.Run("already_tracked_manual_card_not_double_resolved", func(t *testing.T) {
		home := t.TempDir()
		st, err := store.Open(filepath.Join(home, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		cfg := newAutoApprovePermissionsConfig(home, false)
		p := newGlobalApprovalPersona()
		ix := makeLocalBashPermission("ix_tracked_1", "c0de-1", "/Users/example/.persona/assistant", "", "echo 1", "sandbox")
		p.interactions = []persona.Interaction{ix}
		bot := &monitorFakeBot{}
		eng := NewEngine(cfg, st, p, bot, nil)

		if sent := eng.RunMonitorTick(t.Context(), time.Now()); sent != 1 {
			t.Fatalf("expected 1 manual card while disabled, got %d", sent)
		}
		eng.mu.Lock()
		eng.cfg.AutoApprovePermissions = &config.AutoApprovePermissionsConfig{Enabled: true}
		eng.mu.Unlock()
		if res := eng.tryAutoApprovePermission(t.Context(), ix, time.Now()); res != autoApproveNotMatched {
			t.Fatalf("already-tracked manual card should return autoApproveNotMatched, got %v", res)
		}
		p.mu.Lock()
		resolvedCount := len(p.resolvedIx)
		p.mu.Unlock()
		if resolvedCount != 0 {
			t.Fatalf("expected 0 ResolveInteraction calls for already-tracked card, got %d", resolvedCount)
		}
	})
}

func TestAutoApprovePermissions_InTurnHandlePendingInteractionsResolvesWithoutCard(t *testing.T) {
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := newAutoApprovePermissionsConfig(home, true)
	p := newGlobalApprovalPersona()
	ix := makeLocalBashPermission("cxa_inturn_1", "sess_active_1", "/tmp/wt", "codex", "go test ./...", "sandbox")
	p.interactions = []persona.Interaction{ix}
	bot := &monitorFakeBot{}
	eng := NewEngine(cfg, st, p, bot, nil)

	rec := &store.TaskRecord{
		TaskID:           "tsk_active_1",
		PersonaSessionID: "sess_active_1",
		ChatID:           cfg.OwnerChatID,
	}
	handled := map[string]bool{}
	resolvedAny := eng.handlePendingInteractions(t.Context(), rec, handled, "")
	if !resolvedAny || !handled[ix.ID] {
		t.Fatalf("expected in-turn handlePendingInteractions to auto-resolve %s, resolvedAny=%v handled=%v", ix.ID, resolvedAny, handled)
	}
	if n := botCardCount(bot); n != 0 {
		t.Fatalf("expected 0 Lark cards sent in-turn, got %d", n)
	}
}

func TestAutoApprovePermissions_HTTPClientLoopEndToEnd(t *testing.T) {
	var (
		mu              sync.Mutex
		resolved        bool
		resolveHits     int
		gotAuth         string
		gotPath         string
		gotPayload      map[string]any
		blockedLarkHits int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/interactions":
			mu.Lock()
			isRes := resolved
			mu.Unlock()
			var list []map[string]any
			if !isRes {
				list = append(list, map[string]any{
					"id":            "cxa_e2e_bash_1",
					"session_id":    "c0de-e2e-1",
					"session_title": "E2E 本地脚本验证",
					"cwd":           "/tmp/worktrees/e2e",
					"kind":          "permission",
					"agent":         "codex",
					"tool_name":     "Bash",
					"summary":       "bash /tmp/run.sh",
					"reason":        "沙箱禁止读取进程启动时间",
					"tool_input":    map[string]any{"command": "bash /tmp/run.sh"},
					"created_at":    time.Now().UTC().Format(time.RFC3339),
				})
			}
			// Also include a protected outbound send that MUST NOT be auto-approved by permission pass.
			list = append(list, map[string]any{
				"id":             "ix_e2e_protected_out",
				"session_id":     "agy-e2e-2",
				"kind":           "permission",
				"decision_class": "outward",
				"tool_name":      "larkx_send",
				"summary":        "发给受保护联系人",
				"tool_input":     map[string]any{"chat": "7000000000000000099", "text": "hello"},
				"created_at":     time.Now().UTC().Format(time.RFC3339),
			})
			_ = json.NewEncoder(w).Encode(map[string]any{"interactions": list})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/task-plans":
			_, _ = w.Write([]byte(`{"plans":[]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/interactions/cxa_e2e_bash_1/resolve":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			resolveHits++
			gotAuth = r.Header.Get("Authorization")
			gotPath = r.URL.Path
			gotPayload = body
			resolved = true
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/interactions/ix_e2e_protected_out/resolve":
			mu.Lock()
			blockedLarkHits++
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
	cfg := newAutoApprovePermissionsConfig(home, true)
	cfg.AutoApproveOutbound = nil
	cfg.AutoApproveTaskPlans = nil

	pc, err := persona.NewClient(srv.URL, "test-perm-loop-token")
	if err != nil {
		t.Fatal(err)
	}
	bot := &monitorFakeBot{}
	eng := NewEngine(cfg, st, pc, bot, nil)
	eng.LeaderOwner = "test-perm-leader"
	lease, won, lErr := st.AcquireOrRenewLease(eng.LeaderOwner, 1003, time.Minute, time.Now())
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
		hits := resolveHits
		mu.Unlock()
		if hits > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	// Run several extra ticks to prove idempotency and protection of outward interaction.
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if resolveHits != 1 {
		t.Fatalf("expected exactly 1 HTTP POST resolve call for cxa_e2e_bash_1, got %d", resolveHits)
	}
	if blockedLarkHits != 0 {
		t.Fatalf("protected outward larkx_send must NEVER be auto-approved by permission pass, got %d hits", blockedLarkHits)
	}
	if gotPath != "/api/v1/interactions/cxa_e2e_bash_1/resolve" || gotAuth != "Bearer test-perm-loop-token" {
		t.Fatalf("unexpected HTTP resolve request: path=%q auth=%q", gotPath, gotAuth)
	}
	allow, _ := gotPayload["allow"].(bool)
	always, hasAlways := gotPayload["always"].(bool)
	if !allow || !hasAlways || always {
		t.Fatalf("expected JSON body {allow:true, always:false}, got %#v", gotPayload)
	}
	if n := botCardCount(bot); n != 0 {
		t.Fatalf("expected 0 Lark cards sent, got %d", n)
	}
}
