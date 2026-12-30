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

func newProdAlertAutoApproveConfig(home string) *config.Config {
	cfg := config.Default(home)
	cfg.OwnerChatID = "oc_owner_dm_001"
	cfg.OwnerOpenID = "ou_owner_001"
	cfg.AutoApproveOutbound = &config.AutoApproveOutboundConfig{
		Enabled: true,
		Rules: []config.AutoApproveOutboundRule{
			{
				ToolName:             "larkx_send",
				ChatID:               "7000000000000000001",
				ChatName:             "生产告警群",
				SessionTitleContains: []string{"生产告警"},
				AllowMedia:           false,
			},
		},
	}
	return cfg
}

func makeProdAlertLarkxSendInteraction(id string) persona.Interaction {
	return persona.Interaction{
		ID:           id,
		MachineID:    "test-host",
		SessionID:    "agy-00000000-0000-0000-0000-000000000001",
		SessionTitle: "1230 | 定时 | 生产告警群 5 分钟兜底对账",
		CWD:          "/tmp/persona-assistant-test",
		Kind:         "permission",
		ToolName:     "larkx_send",
		Summary:      "以你本人的身份发飞书消息\n发给：生产告警群〔群〕\n内容（全文）：\n@OnCallOwner 同步下今晚 23:08 PROD 告警",
		ToolInput: map[string]any{
			"chat":     "7000000000000000001",
			"text":     "@OnCallOwner 同步下今晚 23:08 PROD 告警",
			"reply_to": "7000000000000000101",
			"mentions": []map[string]any{{"id": "7000000000000000201", "name": "OnCallOwner"}},
		},
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
}

func botCardCount(bot *monitorFakeBot) int {
	bot.mu.Lock()
	defer bot.mu.Unlock()
	return len(bot.sentCards) + len(bot.repliedCards)
}

func TestAutoApproveOutbound_WhitelistedProdAlertGroupResolvesWithoutCard(t *testing.T) {
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := newProdAlertAutoApproveConfig(home)
	p := newGlobalApprovalPersona()
	ix := makeProdAlertLarkxSendInteraction("ix_alert_auto_1")
	p.interactions = []persona.Interaction{ix}
	bot := &monitorFakeBot{}
	eng := NewEngine(cfg, st, p, bot, nil)

	sent := eng.RunMonitorTick(t.Context(), time.Now())
	if sent != 0 {
		t.Fatalf("expected 0 Lark cards sent for auto-approved outbound alert, got %d", sent)
	}
	if n := botCardCount(bot); n != 0 {
		t.Fatalf("expected 0 bot cards, got %d", n)
	}
	p.mu.Lock()
	res, resolved := p.resolvedIx[ix.ID]
	p.mu.Unlock()
	if !resolved {
		t.Fatalf("expected ResolveInteraction called for %s", ix.ID)
	}
	if allow, _ := res["allow"].(bool); !allow {
		t.Fatalf("expected payload {allow:true}, got %#v", res)
	}

	// Verify sanitized audit record exists and never leaks raw chat ID or raw message content.
	foundAudit := false
	for _, a := range st.ListAudit(20) {
		if a.Kind == "auto_approve_outbound" {
			foundAudit = true
			if strings.Contains(a.Message, "7000000000000000001") || strings.Contains(a.Message, "OnCallOwner") || strings.Contains(a.Message, ix.ID) {
				t.Fatalf("audit detail must be sanitized (hashed refs only), got: %q", a.Message)
			}
		}
	}
	if !foundAudit {
		t.Fatalf("expected auto_approve_outbound audit entry")
	}
}

func TestAutoApproveOutbound_RealHTTPClientEndToEnd(t *testing.T) {
	var (
		mu              sync.Mutex
		resolved        bool
		resolvedPayload map[string]any
		resolvedPath    string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/interactions":
			mu.Lock()
			isDone := resolved
			mu.Unlock()
			if isDone {
				_, _ = w.Write([]byte(`{"interactions":[]}`))
				return
			}
			// Representative Persona Hub payload shape for an outward larkx_send permission interaction.
			_, _ = w.Write([]byte(`{"interactions":[{
				"id":"ix_real_http_1",
				"cwd":"/tmp/persona-assistant-test",
				"kind":"permission",
				"tool_name":"larkx_send",
				"outward_write":true,
				"always_honored":false,
				"decision_class":"outward",
				"session_id":"agy-00000000-0000-0000-0000-000000000001",
				"session_title":"1230 | 定时 | 生产告警群 5 分钟兜底对账",
				"machine_id":"test-host",
				"summary":"以你本人的身份发飞书消息\n发给：生产告警群〔群〕",
				"tool_input":{
					"chat":"7000000000000000001",
					"text":"@OnCallOwner 同步告警",
					"reply_to":"7000000000000000101",
					"mentions":[{"id":"7000000000000000201","name":"OnCallOwner"}]
				}
			}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/interactions/ix_real_http_1/resolve":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			resolved = true
			resolvedPath = r.URL.Path
			resolvedPayload = body
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"status":"resolved"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/tasks":
			_, _ = w.Write([]byte(`{"tasks":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/task-plans":
			_, _ = w.Write([]byte(`{"plans":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := newProdAlertAutoApproveConfig(home)
	cfg.PersonaURL = srv.URL
	pc, err := persona.NewClient(srv.URL, "test-token")
	if err != nil {
		t.Fatal(err)
	}
	bot := &monitorFakeBot{}
	eng := NewEngine(cfg, st, pc, bot, nil)

	sent := eng.RunMonitorTick(t.Context(), time.Now())
	if sent != 0 || botCardCount(bot) != 0 {
		t.Fatalf("expected 0 Lark cards over real HTTP path, sent=%d cards=%d", sent, botCardCount(bot))
	}
	mu.Lock()
	defer mu.Unlock()
	if !resolved || resolvedPath != "/api/v1/interactions/ix_real_http_1/resolve" {
		t.Fatalf("expected real HTTP resolve call, resolved=%v path=%q", resolved, resolvedPath)
	}
	if allow, _ := resolvedPayload["allow"].(bool); !allow {
		t.Fatalf("expected HTTP payload {allow:true}, got %#v", resolvedPayload)
	}
}

func TestAutoApproveOutbound_AdversarialNonMatchingStillRequireOwnerApproval(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*persona.Interaction)
	}{
		{
			name: "other_chat_id",
			mutate: func(ix *persona.Interaction) {
				ix.ToolInput["chat"] = "7000000000000000099"
			},
		},
		{
			name: "chat_id_prefix_lookalike",
			mutate: func(ix *persona.Interaction) {
				ix.ToolInput["chat"] = "70000000000000000010"
			},
		},
		{
			name: "dm_tool_forbidden",
			mutate: func(ix *persona.Interaction) {
				ix.ToolName = "larkx_send_dm"
			},
		},
		{
			name: "edit_tool_forbidden",
			mutate: func(ix *persona.Interaction) {
				ix.ToolName = "larkx_edit"
			},
		},
		{
			name: "question_kind_forbidden",
			mutate: func(ix *persona.Interaction) {
				ix.Kind = "question"
			},
		},
		{
			name: "non_alert_session_title",
			mutate: func(ix *persona.Interaction) {
				ix.SessionTitle = "1230 | 定时 | 财务专项口径跟进"
			},
		},
		{
			name: "general_explore_session_title",
			mutate: func(ix *persona.Interaction) {
				ix.SessionTitle = "1230 | 探索 | 常规飞书排查任务"
			},
		},
		{
			name: "image_attachment_blocked",
			mutate: func(ix *persona.Interaction) {
				ix.ToolInput["image"] = "/tmp/screenshot.png"
			},
		},
		{
			name: "file_attachment_blocked",
			mutate: func(ix *persona.Interaction) {
				ix.ToolInput["file"] = "/tmp/report.xlsx"
			},
		},
		{
			name: "non_string_media_fails_closed",
			mutate: func(ix *persona.Interaction) {
				ix.ToolInput["file"] = true
			},
		},
		{
			name: "empty_text_fails_closed",
			mutate: func(ix *persona.Interaction) {
				ix.ToolInput["text"] = "   "
			},
		},
		{
			name: "non_string_chat_fails_closed",
			mutate: func(ix *persona.Interaction) {
				ix.ToolInput["chat"] = 7000000000000000001
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			st, err := store.Open(filepath.Join(home, "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			cfg := newProdAlertAutoApproveConfig(home)
			p := newGlobalApprovalPersona()
			ix := makeProdAlertLarkxSendInteraction("ix_adv_" + tc.name)
			tc.mutate(&ix)
			p.interactions = []persona.Interaction{ix}
			bot := &monitorFakeBot{}
			eng := NewEngine(cfg, st, p, bot, nil)

			sent := eng.RunMonitorTick(t.Context(), time.Now())
			p.mu.Lock()
			_, resolved := p.resolvedIx[ix.ID]
			p.mu.Unlock()
			if resolved {
				t.Fatalf("case %s MUST NOT auto-resolve", tc.name)
			}
			if sent == 0 || botCardCount(bot) == 0 {
				t.Fatalf("case %s must still send normal Lark approval card, sent=%d cards=%d", tc.name, sent, botCardCount(bot))
			}
		})
	}
}

func TestAutoApproveOutbound_TransientErrorRetriesThenSucceedsAndPersistentDegradesToCard(t *testing.T) {
	// Subcase A: transient error on tick 1 retries silently on tick 2 and succeeds without spamming a card.
	t.Run("transient_retry_recovers", func(t *testing.T) {
		home := t.TempDir()
		st, err := store.Open(filepath.Join(home, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		cfg := newProdAlertAutoApproveConfig(home)
		p := newGlobalApprovalPersona()
		ix := makeProdAlertLarkxSendInteraction("ix_transient_1")
		p.interactions = []persona.Interaction{ix}
		p.resolveErr = errors.New("temporary 503")
		bot := &monitorFakeBot{}
		eng := NewEngine(cfg, st, p, bot, nil)

		now := time.Now()
		if sent := eng.RunMonitorTick(t.Context(), now); sent != 0 || botCardCount(bot) != 0 {
			t.Fatalf("first transient error should hold for retry without sending manual card, sent=%d", sent)
		}
		p.mu.Lock()
		p.resolveErr = nil
		p.mu.Unlock()
		if sent := eng.RunMonitorTick(t.Context(), now.Add(10*time.Second)); sent != 0 || botCardCount(bot) != 0 {
			t.Fatalf("retry tick should auto-resolve with 0 cards, sent=%d", sent)
		}
		p.mu.Lock()
		_, resolved := p.resolvedIx[ix.ID]
		p.mu.Unlock()
		if !resolved {
			t.Fatalf("expected retry tick to resolve %s", ix.ID)
		}
	})

	// Subcase B: persistent failure degrades to manual Lark approval card on attempt 2 so alerts never stall.
	t.Run("persistent_failure_degrades_to_manual_card", func(t *testing.T) {
		home := t.TempDir()
		st, err := store.Open(filepath.Join(home, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		cfg := newProdAlertAutoApproveConfig(home)
		p := newGlobalApprovalPersona()
		ix := makeProdAlertLarkxSendInteraction("ix_persist_fail")
		p.interactions = []persona.Interaction{ix}
		p.resolveErr = errors.New("upstream conflict")
		bot := &monitorFakeBot{}
		eng := NewEngine(cfg, st, p, bot, nil)

		now := time.Now()
		if sent := eng.RunMonitorTick(t.Context(), now); sent != 0 {
			t.Fatalf("attempt 1 should defer for retry, got sent=%d", sent)
		}
		if sent := eng.RunMonitorTick(t.Context(), now.Add(10*time.Second)); sent != 1 || botCardCount(bot) != 1 {
			t.Fatalf("attempt 2 must degrade safely to manual approval card, sent=%d cards=%d", sent, botCardCount(bot))
		}
	})
}

func TestAutoApproveOutbound_FencingDuplicateLagAndActiveSession(t *testing.T) {
	t.Run("standby_and_closed_write_gate_block_auto_approve", func(t *testing.T) {
		home := t.TempDir()
		st, err := store.Open(filepath.Join(home, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		cfg := newProdAlertAutoApproveConfig(home)
		p := newGlobalApprovalPersona()
		ix := makeProdAlertLarkxSendInteraction("ix_fenced_1")
		p.interactions = []persona.Interaction{ix}
		bot := &monitorFakeBot{}
		eng := NewEngine(cfg, st, p, bot, nil)

		// Standby epoch must never auto-approve.
		eng.SetLeaderEpoch(store.StandbyEpoch)
		eng.RunMonitorTick(t.Context(), time.Now())
		p.mu.Lock()
		if len(p.resolvedIx) != 0 {
			p.mu.Unlock()
			t.Fatalf("standby epoch MUST NOT auto-approve")
		}
		p.mu.Unlock()

		// Active epoch with closed emergency WriteGate must also block auto-approve.
		eng.SetLeaderEpoch(1)
		_, _ = st.SetWriteGate(false, "emergency pause")
		eng.RunMonitorTick(t.Context(), time.Now())
		p.mu.Lock()
		if len(p.resolvedIx) != 0 {
			p.mu.Unlock()
			t.Fatalf("closed WriteGate MUST NOT auto-approve")
		}
		p.mu.Unlock()
		if n := botCardCount(bot); n != 0 {
			t.Fatalf("closed WriteGate must emit 0 cards, got %d", n)
		}
	})

	t.Run("already_handled_and_lag_dedup_never_double_resolve", func(t *testing.T) {
		home := t.TempDir()
		st, err := store.Open(filepath.Join(home, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		cfg := newProdAlertAutoApproveConfig(home)
		p := newGlobalApprovalPersona()
		ix := makeProdAlertLarkxSendInteraction("ix_lag_1")
		p.interactions = []persona.Interaction{ix}
		resolveCalls := 0
		p.resolveIxHook = func(string) { resolveCalls++ }
		bot := &monitorFakeBot{}
		eng := NewEngine(cfg, st, p, bot, nil)

		now := time.Now()
		eng.RunMonitorTick(t.Context(), now)
		// Simulate upstream list lag where the just-resolved interaction still shows up on next poll.
		p.mu.Lock()
		p.interactions = []persona.Interaction{ix}
		p.mu.Unlock()
		eng.RunMonitorTick(t.Context(), now.Add(5*time.Second))
		if resolveCalls != 1 {
			t.Fatalf("expected exactly 1 ResolveInteraction call despite upstream list lag, got %d", resolveCalls)
		}
		if n := botCardCount(bot); n != 0 {
			t.Fatalf("expected 0 Lark cards during lag window, got %d", n)
		}

		// Already-handled upstream error returns cleanly without card.
		ix2 := makeProdAlertLarkxSendInteraction("ix_gone_2")
		p.mu.Lock()
		p.interactions = []persona.Interaction{ix2}
		p.resolveErr = persona.ErrInteractionAlreadyHandled
		p.mu.Unlock()
		if sent := eng.RunMonitorTick(t.Context(), now.Add(15*time.Second)); sent != 0 || botCardCount(bot) != 0 {
			t.Fatalf("ErrInteractionAlreadyHandled must not send manual card, sent=%d", sent)
		}
	})

	t.Run("active_session_handlePendingInteractions_auto_approves", func(t *testing.T) {
		home := t.TempDir()
		st, err := store.Open(filepath.Join(home, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		cfg := newProdAlertAutoApproveConfig(home)
		p := newGlobalApprovalPersona()
		ix := makeProdAlertLarkxSendInteraction("ix_active_1")
		p.interactions = []persona.Interaction{ix}
		bot := &monitorFakeBot{}
		eng := NewEngine(cfg, st, p, bot, nil)

		rec := &store.TaskRecord{
			TaskID:           "tsk_alert_1",
			ChatID:           cfg.OwnerChatID,
			PersonaMachineID: ix.MachineID,
			PersonaSessionID: ix.SessionID,
		}
		handled := map[string]bool{}
		if ok := eng.handlePendingInteractions(context.Background(), rec, handled, ""); !ok {
			t.Fatalf("expected handlePendingInteractions to resolve whitelisted outbound send")
		}
		if !handled[ix.ID] {
			t.Fatalf("expected interaction marked handled")
		}
		if n := botCardCount(bot); n != 0 {
			t.Fatalf("expected 0 cards sent, got %d", n)
		}
	})

	t.Run("hot_reload_sync_updates_outbound_policy", func(t *testing.T) {
		home := t.TempDir()
		st, err := store.Open(filepath.Join(home, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		cfg := config.Default(home)
		cfg.OwnerChatID = "oc_owner_dm_001"
		if _, err := config.Save(cfg); err != nil {
			t.Fatal(err)
		}
		p := newGlobalApprovalPersona()
		bot := &monitorFakeBot{}
		eng := NewEngine(cfg, st, p, bot, nil)
		eng.SyncQueueControl()
		if eng.effectiveAutoApproveOutbound().Enabled {
			t.Fatalf("expected initially disabled")
		}

		// Update config.json on disk to enable production alert group auto-approve.
		time.Sleep(15 * time.Millisecond)
		updated := newProdAlertAutoApproveConfig(home)
		if _, err := config.Save(updated); err != nil {
			t.Fatal(err)
		}
		eng.SyncQueueControl()
		eff := eng.effectiveAutoApproveOutbound()
		if !eff.Enabled || len(eff.Rules) != 1 || eff.Rules[0].ChatID != "7000000000000000001" {
			t.Fatalf("hot-reload did not pick up auto_approve_outbound: %+v", eff)
		}
	})
}
