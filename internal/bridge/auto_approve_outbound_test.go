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

func newBlocklistAutoApproveConfig(home string) *config.Config {
	cfg := config.Default(home)
	cfg.OwnerChatID = "oc_owner_dm_001"
	cfg.OwnerOpenID = "ou_owner_001"
	cfg.AutoApproveOutbound = &config.AutoApproveOutboundConfig{
		Enabled:        true,
		Mode:           config.AutoApproveOutboundModeBlocklist,
		AllowedTools:   []string{"larkx_send", "larkx_send_dm", "larkx_edit", "larkx_react"},
		AllowMedia:     true,
		BlockedUserIDs: []string{"7000000000000000101", "7000000000000000102"},
		BlockedChatIDs: []string{"7000000000000000201", "7000000000000000202", "7000000000000000203"},
		BlockedNames:   []string{"alice", "ali", "bob"},
	}
	return cfg
}

func makeBlocklistInteraction(id, tool, summary string, input map[string]any) persona.Interaction {
	return persona.Interaction{
		ID:           id,
		MachineID:    "test-host",
		SessionID:    "agy-00000000-0000-0000-0000-000000000002",
		SessionTitle: "0101 | 探索 | 业务协作回复",
		CWD:          "/tmp/persona-assistant-test",
		Kind:         "permission",
		ToolName:     tool,
		Summary:      summary,
		ToolInput:    input,
		CreatedAt:    time.Now().UTC().Format(time.RFC3339),
	}
}

func TestAutoApproveOutbound_BlocklistAllowsNormalAndBlocksProtectedTargets(t *testing.T) {
	allowCases := []struct {
		name string
		ix   persona.Interaction
	}{
		{
			name: "normal_colleague_dm_text",
			ix: makeBlocklistInteraction("ix_bl_ok_1", "larkx_send_dm",
				"以你本人的身份发飞书消息\n发给：Charlie〔私聊〕\n内容（全文）：\nPlease raise this request directly with Bob for review.",
				map[string]any{"user": "7000000000000000199", "text": "Please raise this request directly with Bob for review."}),
		},
		{
			name: "normal_colleague_dm_media_only",
			ix: makeBlocklistInteraction("ix_bl_ok_2", "larkx_send_dm",
				"以你本人的身份发飞书消息\n发给：Charlie〔私聊〕\n文件：report.xlsx",
				map[string]any{"user": "7000000000000000199", "file": "/tmp/report.xlsx"}),
		},
		{
			name: "normal_colleague_dm_via_larkx_send",
			ix: makeBlocklistInteraction("ix_bl_ok_3", "larkx_send",
				"以你本人的身份发飞书消息\n发给：Charlie〔私聊〕\n内容（全文）：\nDone, checked.",
				map[string]any{"chat": "7000000000000000299", "text": "Done, checked."}),
		},
		{
			name: "business_group_containing_protected_name_in_group_title",
			ix: makeBlocklistInteraction("ix_bl_ok_4", "larkx_send",
				"以你本人的身份发飞书消息\n发给：Charlie, Bob Lead, Owner and 5 more〔群〕\n内容（全文）：\n@Charlie please check the ticket and ask Bob if needed.",
				map[string]any{
					"chat":     "7000000000000000301",
					"text":     "@Charlie please check the ticket and ask Bob if needed.",
					"mentions": []any{map[string]any{"id": "7000000000000000199", "name": "Charlie"}},
				}),
		},
		{
			name: "business_group_image_and_email_not_false_positive",
			ix: makeBlocklistInteraction("ix_bl_ok_5", "larkx_send",
				"以你本人的身份发飞书消息\n发给：Operations Group〔群〕\n图片：snap.png\n内容（全文）：\nSend logs to ops@alice.example.com and check @alicia or valid.",
				map[string]any{
					"chat":  "7000000000000000302",
					"text":  "Send logs to ops@alice.example.com and check @alicia or valid.",
					"image": "/tmp/snap.png",
				}),
		},
		{
			name: "business_group_edit_and_react",
			ix: makeBlocklistInteraction("ix_bl_ok_6", "larkx_edit",
				"以你的身份编辑『Charlie, Bob Lead, Owner and 5 more』里你发出的消息。\n原内容：old\n\n修改后（全文）：\nupdated text",
				map[string]any{"chat": "7000000000000000301", "message_id": "7000000000000000901", "text": "updated text"}),
		},
		{
			name: "business_group_react",
			ix: makeBlocklistInteraction("ix_bl_ok_7", "larkx_react",
				"以你本人的身份在『Charlie, Bob Lead, Owner and 5 more』添加表情回应 OK\n消息：Charlie 的「收到」",
				map[string]any{"chat": "7000000000000000301", "message_id": "7000000000000000902", "key": "OK", "active": true}),
		},
		{
			name: "body_text_spoofing_header_line_does_not_false_block",
			ix: makeBlocklistInteraction("ix_bl_ok_8", "larkx_send",
				"以你本人的身份发飞书消息\n发给：Operations Group〔群〕\n内容（全文）：\n发给：Alice〔私聊〕",
				map[string]any{"chat": "7000000000000000302", "text": "发给：Alice〔私聊〕"}),
		},
		{
			name: "mcp_namespaced_larkx_send_dm_auto_approves",
			ix: makeBlocklistInteraction("ix_bl_ok_9", "mcp__persona__larkx_send_dm",
				"以你本人的身份发飞书消息\n发给：Charlie〔私聊〕\n内容（全文）：\nNoted.",
				map[string]any{"user": "7000000000000000199", "text": "Noted."}),
		},
	}

	for _, tc := range allowCases {
		t.Run("allow_"+tc.name, func(t *testing.T) {
			home := t.TempDir()
			st, err := store.Open(filepath.Join(home, "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			cfg := newBlocklistAutoApproveConfig(home)
			p := newGlobalApprovalPersona()
			p.interactions = []persona.Interaction{tc.ix}
			bot := &monitorFakeBot{}
			eng := NewEngine(cfg, st, p, bot, nil)

			sent := eng.RunMonitorTick(t.Context(), time.Now())
			p.mu.Lock()
			res, resolved := p.resolvedIx[tc.ix.ID]
			p.mu.Unlock()
			if !resolved {
				t.Fatalf("case %s MUST auto-approve", tc.name)
			}
			if allow, _ := res["allow"].(bool); !allow {
				t.Fatalf("case %s expected allow=true, got %#v", tc.name, res)
			}
			if sent != 0 || botCardCount(bot) != 0 {
				t.Fatalf("case %s expected 0 Lark cards, sent=%d cards=%d", tc.name, sent, botCardCount(bot))
			}
		})
	}

	blockCases := []struct {
		name string
		ix   persona.Interaction
	}{
		{
			name: "dm_blocked_user_id",
			ix: makeBlocklistInteraction("ix_bl_blk_1", "larkx_send_dm",
				"以你本人的身份发飞书消息\n发给：Alice Chen〔私聊〕\n内容（全文）：\nHi",
				map[string]any{"user": "7000000000000000101", "text": "Hi"}),
		},
		{
			name: "dm_blocked_chat_id_via_larkx_send",
			ix: makeBlocklistInteraction("ix_bl_blk_2", "larkx_send",
				"以你本人的身份发飞书消息\n发给：Bob Lead〔私聊〕\n内容（全文）：\nHi",
				map[string]any{"chat": "7000000000000000202", "text": "Hi"}),
		},
		{
			name: "three_person_small_group_blocked",
			ix: makeBlocklistInteraction("ix_bl_blk_3", "larkx_send",
				"以你本人的身份发飞书消息\n发给：Bob Lead, Owner, Alice Chen〔群〕\n内容（全文）：\nSync",
				map[string]any{"chat": "7000000000000000203", "text": "Sync"}),
		},
		{
			name: "edit_in_protected_dm_blocked",
			ix: makeBlocklistInteraction("ix_bl_blk_4", "larkx_edit",
				"以你的身份编辑『Alice Chen』里你发出的消息。",
				map[string]any{"chat": "7000000000000000201", "message_id": "7000000000000000911", "text": "fixed"}),
		},
		{
			name: "react_in_small_group_blocked",
			ix: makeBlocklistInteraction("ix_bl_blk_5", "larkx_react",
				"以你本人的身份在『Bob Lead, Owner, Alice Chen』添加表情回应 OK",
				map[string]any{"chat": "7000000000000000203", "message_id": "7000000000000000912", "key": "OK", "active": true}),
		},
		{
			name: "group_structured_mention_by_user_id",
			ix: makeBlocklistInteraction("ix_bl_blk_6", "larkx_send",
				"以你本人的身份发飞书消息\n发给：Operations Group〔群〕\n内容（全文）：\n@Leader please confirm",
				map[string]any{
					"chat":     "7000000000000000302",
					"text":     "@Leader please confirm",
					"mentions": []any{map[string]any{"id": "7000000000000000101", "name": "Leader"}},
				}),
		},
		{
			name: "group_structured_mention_by_name_new_id",
			ix: makeBlocklistInteraction("ix_bl_blk_7", "larkx_send",
				"以你本人的身份发飞书消息\n发给：Operations Group〔群〕\n内容（全文）：\n@Bob Lead please confirm",
				map[string]any{
					"chat":     "7000000000000000302",
					"text":     "@Bob Lead please confirm",
					"mentions": []any{map[string]any{"id": "7000000000000009999", "name": "Bob Lead"}},
				}),
		},
		{
			name: "group_plain_text_at_mention_ascii",
			ix: makeBlocklistInteraction("ix_bl_blk_8", "larkx_send",
				"以你本人的身份发飞书消息\n发给：Operations Group〔群〕\n内容（全文）：\nHi @Alice, please take a look.",
				map[string]any{"chat": "7000000000000000302", "text": "Hi @Alice, please take a look."}),
		},
		{
			name: "group_plain_text_at_mention_fullwidth_and_chinese_boundary",
			ix: makeBlocklistInteraction("ix_bl_blk_9", "larkx_send",
				"以你本人的身份发飞书消息\n发给：Operations Group〔群〕\n内容（全文）：\n麻烦＠Bob看下这份报表",
				map[string]any{"chat": "7000000000000000302", "text": "麻烦＠Bob看下这份报表"}),
		},
		{
			name: "group_plain_text_at_mention_camelcase_and_alias",
			ix: makeBlocklistInteraction("ix_bl_blk_10", "larkx_send",
				"以你本人的身份发飞书消息\n发给：Operations Group〔群〕\n内容（全文）：\nDone.@AliceChen please check",
				map[string]any{"chat": "7000000000000000302", "text": "Done.@AliceChen please check"}),
		},
		{
			name: "group_plain_text_at_mention_nbsp_and_zwsp_bypass_attempt",
			ix: makeBlocklistInteraction("ix_bl_blk_10b", "larkx_send",
				"以你本人的身份发飞书消息\n发给：Operations Group〔群〕\n内容（全文）：\nHi @\u200b\u00a0Alice please check",
				map[string]any{"chat": "7000000000000000302", "text": "Hi @\u200b\u00a0Alice please check"}),
		},
		{
			name: "group_edit_introducing_at_mention",
			ix: makeBlocklistInteraction("ix_bl_blk_11", "larkx_edit",
				"以你的身份编辑『Operations Group』里你发出的消息。",
				map[string]any{"chat": "7000000000000000302", "message_id": "7000000000000000913", "text": "Updated: @Ali please review"}),
		},
		{
			name: "unregistered_dm_chat_with_protected_name_in_summary",
			ix: makeBlocklistInteraction("ix_bl_blk_12", "larkx_send",
				"以你本人的身份发飞书消息\n发给：Alice Chen〔私聊〕\n内容（全文）：\nHi",
				map[string]any{"chat": "7000000000000099999", "text": "Hi"}),
		},
		{
			name: "unknown_dm_fails_closed",
			ix: makeBlocklistInteraction("ix_bl_blk_13", "larkx_send",
				"以你本人的身份发飞书消息\n发给：未知私聊〔私聊〕\n内容（全文）：\nHi",
				map[string]any{"chat": "7000000000000088888", "text": "Hi"}),
		},
		{
			name: "unregistered_dm_edit_protected_title_fallback",
			ix: makeBlocklistInteraction("ix_bl_blk_14", "larkx_edit",
				"以你的身份编辑『Alice Chen』里你发出的消息。",
				map[string]any{"chat": "7000000000000099999", "message_id": "7000000000000000914", "text": "typo fix"}),
		},
		{
			name: "mail_send_always_requires_manual",
			ix: makeBlocklistInteraction("ix_bl_blk_15", "mail_send",
				"发送邮件给 charlie@example.com",
				map[string]any{"to": "charlie@example.com", "subject": "Hi", "body": "Hello"}),
		},
		{
			name: "larkx_mark_read_always_requires_manual",
			ix: makeBlocklistInteraction("ix_bl_blk_16", "larkx_mark_read",
				"将『Operations Group』标为已读",
				map[string]any{"chat": "7000000000000000302", "message_id": "7000000000000000915"}),
		},
		{
			name: "malformed_mentions_fails_closed",
			ix: makeBlocklistInteraction("ix_bl_blk_17", "larkx_send",
				"以你本人的身份发飞书消息\n发给：Operations Group〔群〕\n内容（全文）：\nHello",
				map[string]any{"chat": "7000000000000000302", "text": "Hello", "mentions": "corrupted"}),
		},
		{
			name: "malformed_media_type_fails_closed",
			ix: makeBlocklistInteraction("ix_bl_blk_18", "larkx_send_dm",
				"以你本人的身份发飞书消息\n发给：Charlie〔私聊〕",
				map[string]any{"user": "7000000000000000199", "image": true}),
		},
		{
			name: "missing_active_bool_on_react_fails_closed",
			ix: makeBlocklistInteraction("ix_bl_blk_19", "larkx_react",
				"以你本人的身份在『Operations Group』添加表情回应 OK",
				map[string]any{"chat": "7000000000000000302", "message_id": "7000000000000000916", "key": "OK"}),
		},
	}

	for _, tc := range blockCases {
		t.Run("block_"+tc.name, func(t *testing.T) {
			home := t.TempDir()
			st, err := store.Open(filepath.Join(home, "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			cfg := newBlocklistAutoApproveConfig(home)
			p := newGlobalApprovalPersona()
			p.interactions = []persona.Interaction{tc.ix}
			bot := &monitorFakeBot{}
			eng := NewEngine(cfg, st, p, bot, nil)

			sent := eng.RunMonitorTick(t.Context(), time.Now())
			p.mu.Lock()
			_, resolved := p.resolvedIx[tc.ix.ID]
			p.mu.Unlock()
			if resolved {
				t.Fatalf("case %s MUST NOT auto-approve", tc.name)
			}
			if sent == 0 || botCardCount(bot) == 0 {
				t.Fatalf("case %s must send manual Lark approval card, sent=%d cards=%d", tc.name, sent, botCardCount(bot))
			}
		})
	}
}

func TestAutoApproveOutbound_FastPassAndHotReloadToBlocklist(t *testing.T) {
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := newProdAlertAutoApproveConfig(home)
	if _, err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	p := newGlobalApprovalPersona()
	bot := &monitorFakeBot{}
	eng := NewEngine(cfg, st, p, bot, nil)
	eng.SyncQueueControl()

	// Hot-reload switch from allowlist to blocklist.
	time.Sleep(15 * time.Millisecond)
	updated := newBlocklistAutoApproveConfig(home)
	if _, err := config.Save(updated); err != nil {
		t.Fatal(err)
	}
	eng.SyncQueueControl()

	allowIx := makeBlocklistInteraction("ix_fast_allow", "larkx_send_dm",
		"以你本人的身份发飞书消息\n发给：Charlie〔私聊〕\n内容（全文）：\nOK",
		map[string]any{"user": "7000000000000000199", "text": "OK"})
	blockIx := makeBlocklistInteraction("ix_fast_block", "larkx_send_dm",
		"以你本人的身份发飞书消息\n发给：Alice Chen〔私聊〕\n内容（全文）：\nHi",
		map[string]any{"user": "7000000000000000101", "text": "Hi"})
	p.interactions = []persona.Interaction{allowIx, blockIx}

	// Fast pass resolves ONLY the allowed interaction and leaves the blocked one untouched (0 cards).
	resolvedCount := eng.RunOutboundAutoApprovePass(t.Context(), time.Now())
	if resolvedCount != 1 {
		t.Fatalf("expected fast pass to resolve 1 interaction, got %d", resolvedCount)
	}
	p.mu.Lock()
	_, okAllow := p.resolvedIx[allowIx.ID]
	_, okBlock := p.resolvedIx[blockIx.ID]
	p.mu.Unlock()
	if !okAllow || okBlock {
		t.Fatalf("fast pass resolved wrong set: allow=%v block=%v", okAllow, okBlock)
	}
	if n := botCardCount(bot); n != 0 {
		t.Fatalf("fast pass must not emit cards directly, got %d", n)
	}

	// Subsequent monitor tick sends the manual card for the blocked interaction without double-resolving allowIx.
	sent := eng.RunMonitorTick(t.Context(), time.Now().Add(time.Second))
	if sent != 1 || botCardCount(bot) != 1 {
		t.Fatalf("expected 1 manual approval card for blocked interaction, sent=%d cards=%d", sent, botCardCount(bot))
	}

	// Concurrent race: fast pass and monitor tick racing on the same allowed interaction resolve exactly once with 0 cards.
	raceIx := makeBlocklistInteraction("ix_fast_race_1", "larkx_send",
		"以你本人的身份发飞书消息\n发给：Operations Group〔群〕\n内容（全文）：\nRace test",
		map[string]any{"chat": "7000000000000000302", "text": "Race test"})
	var raceCalls int
	var raceMu sync.Mutex
	p.mu.Lock()
	p.interactions = []persona.Interaction{raceIx}
	p.resolveIxHook = func(id string) {
		if id == raceIx.ID {
			raceMu.Lock()
			raceCalls++
			raceMu.Unlock()
		}
	}
	p.mu.Unlock()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		eng.RunOutboundAutoApprovePass(t.Context(), time.Now().Add(2*time.Second))
	}()
	go func() {
		defer wg.Done()
		eng.RunMonitorTick(t.Context(), time.Now().Add(2*time.Second))
	}()
	wg.Wait()
	raceMu.Lock()
	gotCalls := raceCalls
	raceMu.Unlock()
	if gotCalls != 1 {
		t.Fatalf("expected concurrent fast pass + monitor tick to resolve exactly once, got %d", gotCalls)
	}
	if n := botCardCount(bot); n != 1 {
		t.Fatalf("expected no extra manual card emitted during race (still 1 total), got %d", n)
	}
}
