// Author: xiaolicheng
package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

func TestAutoApprovalTerminalSurvivesStaleHub(t *testing.T) {
	for _, scenario := range []string{"success", "closed", "live", "lookup_failed", "unknown_plan"} {
		t.Run(scenario, func(t *testing.T) {
			code := http.StatusConflict
			if scenario == "success" {
				code = http.StatusOK
			}
			var local, outbound, plan atomic.Int32
			var verifyIx, verifyPlan atomic.Bool
			ix := makeLocalBashPermission("local", "worker", "/tmp", "codex", "echo test", "sandbox")
			out := makeProdAlertLarkxSendInteraction("out")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /api/v1/tasks":
					w.Write([]byte(`{"tasks":[]}`))
					return
				case "GET /api/v1/sessions":
					w.Write([]byte(`{"sessions":[]}`))
					return
				case "GET /api/v1/interactions":
					// Only the immediate verification read sees the result. All
					// subsequent polls (including after restart) see stale items.
					if verifyIx.Swap(false) {
						switch scenario {
						case "closed":
							w.Write([]byte(`{"interactions":[]}`))
							return
						case "lookup_failed":
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
					}
					json.NewEncoder(w).Encode(map[string]any{"interactions": []persona.Interaction{ix, out}})
					return
				case "GET /api/v1/task-plans":
					if verifyPlan.Swap(false) || r.URL.Query().Get("conversation") != "" {
						switch scenario {
						case "closed":
							w.Write([]byte(`{"plans":[{"id":"p","state":"expired"}]}`))
							return
						case "lookup_failed":
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						case "unknown_plan":
							w.Write([]byte(`{"plans":[{"id":"p","state":"unrecognized"}]}`))
							return
						}
					}
					json.NewEncoder(w).Encode(map[string]any{"plans": []persona.TaskPlan{makePendingPlan("p", "worker", "test", "")}})
					return
				case "POST /api/v1/interactions/local/resolve":
					local.Add(1)
					verifyIx.Store(true)
				case "POST /api/v1/interactions/out/resolve":
					verifyIx.Store(true)
					if outbound.Add(1) == 1 && code == http.StatusOK {
						// The original fast pass cancelled the POST at 5s.
						select {
						case <-r.Context().Done():
							return
						case <-time.After(5100 * time.Millisecond):
						}
					}
				case "POST /api/v1/task-plans/p/start":
					plan.Add(1)
					verifyPlan.Store(true)
				default:
					http.NotFound(w, r)
					return
				}
				w.WriteHeader(code)
				if code == http.StatusConflict {
					w.Write([]byte(`{"code":"conflict"}`))
					return
				}
				w.Write([]byte(`{"ok":true}`))
			}))
			defer server.Close()
			client, err := persona.NewClient(server.URL, "test")
			if err != nil {
				t.Fatal(err)
			}
			bot := &monitorFakeBot{}
			e, st, cfg := newMonitorTestEngine(t, bot, client)
			cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions
			cfg.AutoApproveOutbound = newProdAlertAutoApproveConfig(t.TempDir()).AutoApproveOutbound
			cfg.AutoApproveTaskPlans = newAutoApproveTaskPlansConfig(t.TempDir(), true).AutoApproveTaskPlans
			now := time.Now().Add(permissionGracePeriod)
			run := func() {
				e.RunPermissionAutoApprovePass(t.Context(), now)
				e.RunOutboundAutoApprovePass(t.Context(), now)
				e.RunTaskPlanAutoApprovePass(t.Context(), now)
				e.RunMonitorTick(t.Context(), now)
			}
			run()
			manual := scenario != "closed" && scenario != "success"
			if manual {
				for kind, want := range map[string]int{"global_approval_poll_error": 3, "global_plan_push": 1, "global_approval_push": 2} {
					if got := len(countAuditsByKind(st, kind)); got != want {
						t.Fatalf("%s=%d want %d", kind, got, want)
					}
				}
			}
			for _, kind := range []string{"auto_approve_permission", "auto_approve_outbound", "auto_approve_task_plan"} {
				n := len(countAuditsByKind(st, kind))
				if code == http.StatusOK && n != 1 || code == http.StatusConflict && n != 0 {
					t.Fatalf("%s successes=%d for HTTP %d", kind, n, code)
				}
			}
			now = now.Add(123 * time.Second)
			e.nowFn = func() time.Time { return now }
			run()
			reopened, err := store.Open(st.Path())
			if err != nil {
				t.Fatal(err)
			}
			e = NewEngine(cfg, reopened, client, bot, nil)
			run()
			if manual {
				state := e.snapshotGlobalApprovalsState()
				for _, key := range []string{"ix:local", "ix:out", "plan:p"} {
					r := state.Items[key]
					if r.CardMsgID == "" || len(r.Options) == 0 || len(state.Terminal) != 0 {
						t.Fatalf("%s missing actionable manual card or wrongly terminal", key)
					}
				}
				if local.Load() != 1 || outbound.Load() != 1 || plan.Load() != 1 || botCardCount(bot) != 3 {
					t.Fatalf("local=%d outbound=%d plan=%d cards=%d", local.Load(), outbound.Load(), plan.Load(), botCardCount(bot))
				}
				return
			}
			if code == http.StatusConflict {
				rec := &store.TaskRecord{PersonaSessionID: "worker"}
				if e.handlePendingInteractions(t.Context(), rec, map[string]bool{}, "") || e.handlePendingPlans(t.Context(), rec, map[string]bool{}, "") {
					t.Fatal("conflict counted as successful submission after restart")
				}
			}
			cfg.AutoApprovePermissions.Enabled, cfg.AutoApproveOutbound.Enabled, cfg.AutoApproveTaskPlans.Enabled = false, false, false
			e.RunMonitorTick(t.Context(), now.Add(8*24*time.Hour))
			e.RunMonitorTick(t.Context(), now.Add(9*24*time.Hour))
			if local.Load() != 1 || outbound.Load() != 1 || plan.Load() != 1 || botCardCount(bot) != 0 || len(e.snapshotGlobalApprovalsState().Items) != 0 {
				t.Fatalf("local=%d outbound=%d plan=%d cards=%d", local.Load(), outbound.Load(), plan.Load(), botCardCount(bot))
			}
		})
	}
}

func TestAuto409FallbackManualImmediately(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		t.Run(fmt.Sprintf("unknown=%t", unknown), func(t *testing.T) {
			p := newGlobalApprovalPersona()
			ix := &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: 409, Cause: persona.ErrInteractionConflict}
			pl := &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: 409, Cause: persona.ErrPlanStillPending}
			if unknown {
				ix.Cause, pl.Cause = nil, nil
			}
			p.resolveErr, p.startErr = ix, pl
			e, st, cfg := newMonitorTestEngine(t, &monitorFakeBot{}, p)
			cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions
			cfg.AutoApproveOutbound = newProdAlertAutoApproveConfig(t.TempDir()).AutoApproveOutbound
			cfg.AutoApproveTaskPlans = newAutoApproveTaskPlansConfig(t.TempDir(), true).AutoApproveTaskPlans
			now := time.Now()
			for name, got := range map[string]autoApproveResult{
				"plan":       e.tryAutoApproveTaskPlan(t.Context(), makePendingPlan("p", "worker", "plan", ""), now),
				"permission": e.tryAutoApprovePermission(t.Context(), makeLocalBashPermission("ix", "worker", "/tmp", "codex", "echo test", "sandbox"), now),
				"second":     e.tryAutoApprovePermission(t.Context(), makeLocalBashPermission("private-id", "worker", "/tmp", "codex", "echo private", "sandbox"), now),
				"outbound":   e.tryAutoApproveOutbound(t.Context(), makeProdAlertLarkxSendInteraction("out"), now),
			} {
				if got != autoApproveFallbackManual {
					t.Errorf("%s: got %d, want manual fallback on first conflict", name, got)
				}
			}
			audits := countAuditsByKind(st, "global_approval_poll_error")
			if len(e.snapshotGlobalApprovalsState().Terminal) != 0 || len(audits) != 4 {
				t.Fatal("unexpected terminal or missing conflict audit")
			}
			for _, audit := range audits {
				if !strings.Contains(audit.Message, "status=409") || strings.Contains(audit.Message, "private") {
					t.Fatal("missing status or unsafe conflict audit")
				}
			}
		})
	}
}

func TestActiveTurnPlan409ManualRetry(t *testing.T) {
	p := newGlobalApprovalPersona()
	p.plans = []persona.TaskPlan{makePendingPlan("p", "worker", "plan", "")}
	p.startErr = &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: 409, Cause: persona.ErrPlanStillPending}
	var calls atomic.Int32
	p.startPlanHook = func(string) { calls.Add(1) }
	bot := &monitorFakeBot{sentCh: make(chan fakeCardEvent, 1)}
	e, st, cfg := newMonitorTestEngine(t, bot, p)
	cfg.AutoApproveTaskPlans = newAutoApproveTaskPlansConfig(t.TempDir(), true).AutoApproveTaskPlans
	e.RunTaskPlanAutoApprovePass(t.Context(), time.Now())
	rec := &store.TaskRecord{TaskID: "task", ChatID: "oc_owner", Status: "running", PersonaSessionID: "worker"}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan bool, 1)
	go func() { done <- e.handlePendingPlans(ctx, rec, map[string]bool{}, "") }()
	ev := waitCardEvent(t, bot.sentCh, time.Second, "manual plan")
	buttons := extractAnswerButtonActions(t, ev.card)
	if ev.targetID != "oc_owner" || len(buttons) != 2 || calls.Load() != 1 || len(countAuditsByKind(st, "global_approval_poll_error")) != 1 {
		t.Fatalf("manual fallback target=%s buttons=%v calls=%d", ev.targetID, buttons, calls.Load())
	}
	act := CardAction{Kind: "answer", QuestionID: "plan:p", SenderOpenID: "ou_owner", ChatID: "oc_owner", MessageID: ev.msgID, Label: buttons[0].label}
	if err := e.HandleCardAction(ctx, act); !errors.Is(err, persona.ErrPlanStillPending) || <-done {
		t.Fatalf("pending click: %v", err)
	}
	if e.snapshotGlobalApprovalsState().Items["plan:p"].CardMsgID != ev.msgID || len(countAuditsByKind(st, "global_approval_error")) != 1 {
		t.Fatal("missing original retry card or audit")
	}
	p.startErr = nil
	if err := e.HandleCardAction(ctx, act); err != nil || calls.Load() != 3 || len(p.startedPlan) != 1 || botCardCount(bot) != 1 {
		t.Fatalf("manual retry err=%v calls=%d starts=%v cards=%d", err, calls.Load(), p.startedPlan, botCardCount(bot))
	}
}

func TestAutoPlanIndependentWriteDeadline(t *testing.T) {
	p := newGlobalApprovalPersona()
	e, _, cfg := newMonitorTestEngine(t, &monitorFakeBot{}, p)
	cfg.AutoApproveTaskPlans = newAutoApproveTaskPlansConfig(t.TempDir(), true).AutoApproveTaskPlans
	p.plans = []persona.TaskPlan{makePendingPlan("a", "c", "first", ""), makePendingPlan("b", "c", "second", "")}
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		p.startPlanFn = func(ctx context.Context, id string) error {
			calls++
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) != 15*time.Second {
				t.Fatalf("%s write budget %v", id, time.Until(deadline))
			}
			if id == "a" {
				time.Sleep(14 * time.Second)
			} else {
				<-ctx.Done()
			}
			return ctx.Err()
		}
		if got := e.RunTaskPlanAutoApprovePass(t.Context(), time.Now()); got != 1 {
			t.Fatalf("resolved %d, want just the first", got)
		}
		e.RunTaskPlanAutoApprovePass(t.Context(), time.Now())
		if calls != 2 || len(countAuditsByKind(e.store, "global_approval_poll_error")) != 1 {
			t.Fatalf("expected a single timeout and no replay, calls=%d", calls)
		}
	})
}

func TestFormConflictStaysTrackedAcrossRestart(t *testing.T) {
	for _, reply := range []string{"answer_queued", `{"code":"conflict"}`} {
		t.Run(reply, func(t *testing.T) {
			h, e, bot := decisionEngine(t)
			h.phase, h.interactions, h.replyCode, h.reply = "working", formInteraction, http.StatusConflict, reply
			now := time.Now()
			if e.RunMonitorTick(t.Context(), now) != 1 {
				t.Fatal("missing form")
			}
			act := CardAction{Kind: "answer_form", QuestionID: "q", SenderOpenID: "ou_owner", ChatID: "oc_owner", MessageID: bot.sentMsgIDs[0], FormValues: map[string]any{"q_0": "PRIVATE_NOTE", "q_1": "0"}}
			if err := e.HandleCardAction(t.Context(), act); !approvalConflict(err) {
				t.Fatalf("expected HTTP 409, got %v", err)
			}
			patch := marshalBridgeCardUnescaped(t, bot.patchedCards[0])
			if strings.Contains(patch, "PRIVATE_NOTE") || strings.Contains(patch, `"template":"green"`) || !strings.Contains(patch, "Persona 客户端") || len(extractAnswerButtonActions(t, bot.patchedCards[0])) != 0 {
				t.Fatal(patch)
			}
			audit := countAuditsByKind(e.store, "global_approval_error")
			if len(audit) != 1 || !strings.Contains(audit[0].Message, "status=409") || strings.Contains(audit[0].Message, "PRIVATE_NOTE") {
				t.Fatal("expected one sanitized conflict audit")
			}
			e = NewEngine(e.cfg, e.store, e.persona, bot, nil)
			for range 11 {
				if err := e.HandleCardAction(t.Context(), act); err != nil {
					t.Fatal(err)
				}
			}
			for i := range 8 {
				e.RunMonitorTick(t.Context(), now.Add(123*time.Second+time.Duration(i)*time.Hour))
			}
			state := e.snapshotGlobalApprovalsState()
			if r := state.Items["ix:q"]; r.CardMsgID != act.MessageID || !r.blocked() || len(state.Terminal) != 0 || h.posts.Load() != 1 || botCardCount(bot) != 1 || len(bot.patchedCards) != 1 {
				t.Fatalf("tracked=%d terminal=%d cards=%d posts=%d patches=%d", len(state.Items), len(state.Terminal), botCardCount(bot), h.posts.Load(), len(bot.patchedCards))
			}
			h.change(func() { h.interactions = `{"interactions":[]}` })
			e.RunMonitorTick(t.Context(), now.Add(9*time.Hour))
			h.change(func() { h.interactions = formInteraction })
			e = NewEngine(e.cfg, e.store, e.persona, bot, nil)
			e.RunMonitorTick(t.Context(), now.Add(10*time.Hour))
			if len(e.snapshotGlobalApprovalsState().Items) != 0 || botCardCount(bot) != 1 {
				t.Fatal("confirmed closure followed by stale snapshot re-armed form")
			}
		})
	}
}

func TestHandled409ClickAuditedAndRetired(t *testing.T) {
	p := newGlobalApprovalPersona()
	p.interactions = []persona.Interaction{makeProdAlertLarkxSendInteraction("out")}
	p.resolveErr = &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: 409, Cause: persona.ErrInteractionAlreadyHandled}
	var calls atomic.Int32
	p.resolveIxHook = func(string) { calls.Add(1) }
	bot := &monitorFakeBot{}
	e, st, cfg := newMonitorTestEngine(t, bot, p)
	now := time.Now()
	if e.RunMonitorTick(t.Context(), now) != 1 {
		t.Fatal("missing initial interaction")
	}
	act := CardAction{Kind: "answer", QuestionID: "out", SenderOpenID: "ou_owner", ChatID: "oc_owner", MessageID: bot.sentMsgIDs[0], Label: "允许"}
	if err := e.HandleCardAction(t.Context(), act); err != nil {
		t.Fatal(err)
	}
	e = NewEngine(cfg, st, p, bot, nil)
	e.RunMonitorTick(t.Context(), now.Add(123*time.Second))
	e.RunMonitorTick(t.Context(), now.Add(time.Hour))
	if err := e.HandleCardAction(t.Context(), act); err != nil {
		t.Fatal(err)
	}
	state := e.snapshotGlobalApprovalsState()
	if !state.Terminal["ix:out"].Conflict || len(state.Items) != 0 || calls.Load() != 1 || botCardCount(bot) != 1 || len(countAuditsByKind(st, "global_approval_error")) != 1 {
		t.Fatalf("tracked=%d calls=%d cards=%d", len(state.Items), calls.Load(), botCardCount(bot))
	}
}

func TestTerminalDuringSendInvalidatesLateCard(t *testing.T) {
	p := newGlobalApprovalPersona()
	p.plans = []persona.TaskPlan{makePendingPlan("p", "worker", "plan", "")}
	bot := &monitorFakeBot{}
	e, _, _ := newMonitorTestEngine(t, bot, p)
	bot.sendHook = func(string, map[string]any) error {
		e.finishUntrackedApproval("plan:p", persona.ErrPlanAlreadyHandled)
		return nil
	}
	sent := e.RunMonitorTick(t.Context(), time.Now())
	state := e.snapshotGlobalApprovalsState()
	if sent != 0 || len(state.Items) != 0 || len(state.Terminal) != 1 || botCardCount(bot) != 1 || len(bot.patchedCards) != 1 ||
		bot.patchedMsgIDs[0] != bot.sentMsgIDs[0] || !strings.Contains(marshalBridgeCardUnescaped(t, bot.patchedCards[0]), "已失效") {
		t.Fatalf("sent=%d tracked=%d terminal=%d patches=%d", sent, len(state.Items), len(state.Terminal), len(bot.patchedCards))
	}
}

func TestApprovalTerminalCapacity(t *testing.T) {
	e, st, _ := newMonitorTestEngine(t, &monitorFakeBot{}, newGlobalApprovalPersona())
	legacy := globalApprovalsState{Items: map[string]globalApprovalRecord{}, Terminal: map[string]approvalTerminal{}}
	for i := 1; i <= 2050; i++ {
		legacy.Terminal[fmt.Sprintf("ix:%d", 2051-i)] = approvalTerminal{At: int64(i)}
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetKV(globalApprovalsKVKey, string(raw)); err != nil {
		t.Fatal(err)
	}
	if got := len(e.snapshotGlobalApprovalsState().Terminal); got != 2048 {
		t.Fatalf("oversized state after read: %d", got)
	}
	e.finishUntrackedApproval("plan:new", persona.ErrPlanStateConflict)
	reopened, err := store.Open(st.Path())
	if err != nil {
		t.Fatal(err)
	}
	var persisted globalApprovalsState
	if err := json.Unmarshal([]byte(reopened.GetKV(globalApprovalsKVKey)), &persisted); err != nil {
		t.Fatal(err)
	}
	left := persisted.Terminal
	if len(left) != 2048 || left["ix:2048"].At != 0 || left["ix:2047"].At != 4 || left["ix:1"].At != 2050 || left["plan:new"].At == 0 {
		t.Fatalf("did not persist the 2048 newest terminals: %d", len(left))
	}
}

func TestGroupTurnLiveConflictStaysReadOnlyTracked(t *testing.T) {
	t.Run("interaction", func(t *testing.T) {
		p := newGlobalApprovalPersona()
		p.interactions = []persona.Interaction{{
			ID:        "ix_grp_live",
			SessionID: "ses_grp_1",
			Kind:      "question",
			Questions: []map[string]any{{
				"question": "群聊任务是否继续执行？",
				"options":  []any{map[string]any{"label": "继续"}, map[string]any{"label": "暂停"}},
			}},
		}}
		p.resolveErr = &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: http.StatusConflict, Cause: persona.ErrInteractionConflict}
		var resolveCalls atomic.Int32
		p.resolveIxHook = func(string) { resolveCalls.Add(1) }

		bot := &monitorFakeBot{sentCh: make(chan fakeCardEvent, 4), patchedCh: make(chan fakeCardEvent, 8)}
		e, st, cfg := newMonitorTestEngine(t, bot, p)
		cfg.AllowGroupAt = true
		cfg.AllowedGroupIDs = []string{"oc_group_1"}

		rec := &store.TaskRecord{TaskID: "tsk_grp_1", ChatID: "oc_group_1", Status: "running", PersonaSessionID: "ses_grp_1"}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		done := make(chan bool, 1)
		go func() { done <- e.handlePendingInteractions(ctx, rec, map[string]bool{}, "") }()

		ev := waitCardEvent(t, bot.sentCh, time.Second, "group interaction card")
		if ev.targetID != "oc_group_1" {
			t.Fatalf("expected card in oc_group_1, got %q", ev.targetID)
		}
		act := CardAction{
			EventID:      "ev_grp_ix_1",
			Kind:         "answer",
			QuestionID:   "ix_grp_live",
			SenderOpenID: "ou_owner",
			ChatID:       "oc_group_1",
			MessageID:    ev.msgID,
			Label:        "继续",
		}
		if err := e.HandleCardAction(ctx, act); !errors.Is(err, persona.ErrInteractionConflict) || <-done {
			t.Fatalf("expected ErrInteractionConflict from group click, got %v", err)
		}
		patch := waitCardEvent(t, bot.patchedCh, time.Second, "group conflict notice patch")
		patchJSON := marshalBridgeCardUnescaped(t, patch.card)
		if strings.Contains(patchJSON, "卡片已失效") || !strings.Contains(patchJSON, "Persona 客户端") || len(extractAnswerButtonActions(t, patch.card)) != 0 {
			t.Fatalf("unexpected conflict patch: %s", patchJSON)
		}

		// Mark task completed so syncGlobalPersonaApprovals no longer treats ses_grp_1 as active.
		rec.Status = "done"
		if err := st.UpsertTask(*rec); err != nil {
			t.Fatal(err)
		}

		now := time.Now().Add(time.Minute)
		// Run multiple monitor ticks (including across restart) while interaction is still live on Hub.
		for i := range 3 {
			if sent := e.RunMonitorTick(t.Context(), now.Add(time.Duration(i)*time.Hour)); sent != 0 {
				t.Fatalf("tick %d resent card for tracked group conflict: sent=%d", i, sent)
			}
		}
		reopened, err := store.Open(st.Path())
		if err != nil {
			t.Fatal(err)
		}
		e = NewEngine(cfg, reopened, p, bot, nil)
		if sent := e.RunMonitorTick(t.Context(), now.Add(4*time.Hour)); sent != 0 {
			t.Fatalf("post-restart tick resent card: sent=%d", sent)
		}
		state := e.snapshotGlobalApprovalsState()
		tracked, ok := state.Items["ix:ix_grp_live"]
		if !ok || !tracked.isReadOnlyLiveConflict() || tracked.ChatID != "oc_group_1" || tracked.CardMsgID != ev.msgID || len(state.Terminal) != 0 {
			t.Fatalf("expected read-only tracked group conflict across polls/restart, got ok=%v rec=%+v terminal=%+v", ok, tracked, state.Terminal)
		}
		if botCardCount(bot) != 1 || len(bot.patchedCards) != 1 {
			t.Fatalf("expected zero void-patches and zero resends while live: cards=%d patches=%d", botCardCount(bot), len(bot.patchedCards))
		}

		// Replay click on same group card is a no-op (zero extra Hub POST); spoofed chat is rejected.
		if err := e.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_grp_ix_replay", Kind: "answer", QuestionID: "ix_grp_live",
			SenderOpenID: "ou_owner", ChatID: "oc_group_1", MessageID: ev.msgID, Label: "继续",
		}); err != nil {
			t.Fatalf("replay click on blocked group card returned %v", err)
		}
		if err := e.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_grp_ix_wrong_chat", Kind: "answer", QuestionID: "ix_grp_live",
			SenderOpenID: "ou_owner", ChatID: "oc_owner", MessageID: ev.msgID, Label: "继续",
		}); !errors.Is(err, errApprovalChanged) {
			t.Fatalf("expected errApprovalChanged for mismatched chat, got %v", err)
		}
		if resolveCalls.Load() != 1 {
			t.Fatalf("expected exactly 1 ResolveInteraction call, got %d", resolveCalls.Load())
		}

		// Once resolved externally on Persona client, next tick closes the card and records terminal state.
		p.mu.Lock()
		p.interactions = nil
		p.mu.Unlock()
		e.RunMonitorTick(t.Context(), now.Add(5*time.Hour))
		closedState := e.snapshotGlobalApprovalsState()
		if len(closedState.Items) != 0 || closedState.Terminal["ix:ix_grp_live"].At == 0 {
			t.Fatalf("expected retired group conflict into terminal after external resolution, items=%+v terminal=%+v", closedState.Items, closedState.Terminal)
		}
		// Stale Hub snapshot resurrecting the interaction must not re-send a card.
		p.mu.Lock()
		p.interactions = []persona.Interaction{{ID: "ix_grp_live", SessionID: "ses_grp_1", Kind: "question", Summary: "stale"}}
		p.mu.Unlock()
		if sent := e.RunMonitorTick(t.Context(), now.Add(6*time.Hour)); sent != 0 || botCardCount(bot) != 1 {
			t.Fatalf("stale snapshot resurrected retired group conflict: sent=%d cards=%d", sent, botCardCount(bot))
		}
	})

	t.Run("plan", func(t *testing.T) {
		p := newGlobalApprovalPersona()
		p.plans = []persona.TaskPlan{makePendingPlan("p_grp_live", "ses_grp_plan", "群聊计划", "")}
		p.startErr = &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: http.StatusConflict, Cause: persona.ErrPlanStillPending}
		var startCalls atomic.Int32
		p.startPlanHook = func(string) { startCalls.Add(1) }

		bot := &monitorFakeBot{sentCh: make(chan fakeCardEvent, 4), patchedCh: make(chan fakeCardEvent, 8)}
		e, st, cfg := newMonitorTestEngine(t, bot, p)
		cfg.AllowGroupAt = true
		cfg.AllowedGroupIDs = []string{"oc_group_1"}

		rec := &store.TaskRecord{TaskID: "tsk_grp_plan", ChatID: "oc_group_1", Status: "running", PersonaSessionID: "ses_grp_plan"}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		done := make(chan bool, 1)
		go func() { done <- e.handlePendingPlans(ctx, rec, map[string]bool{}, "") }()

		ev := waitCardEvent(t, bot.sentCh, time.Second, "group plan card")
		buttons := extractAnswerButtonActions(t, ev.card)
		if ev.targetID != "oc_group_1" || len(buttons) != 2 {
			t.Fatalf("unexpected group plan card target=%q buttons=%v", ev.targetID, buttons)
		}
		if err := e.HandleCardAction(ctx, CardAction{
			EventID: "ev_grp_plan_1", Kind: "answer", QuestionID: "plan:p_grp_live",
			SenderOpenID: "ou_owner", ChatID: "oc_group_1", MessageID: ev.msgID, Label: buttons[0].label,
		}); !errors.Is(err, persona.ErrPlanStillPending) || <-done {
			t.Fatalf("expected ErrPlanStillPending on group plan 409, got %v", err)
		}
		patch := waitCardEvent(t, bot.patchedCh, time.Second, "group plan conflict notice patch")
		patchJSON := marshalBridgeCardUnescaped(t, patch.card)
		if strings.Contains(patchJSON, "卡片已失效") || !strings.Contains(patchJSON, "Persona 客户端") || len(extractAnswerButtonActions(t, patch.card)) != 0 {
			t.Fatalf("group plan conflict must degrade read-only without broken retry buttons: %s", patchJSON)
		}

		rec.Status = "done"
		if err := st.UpsertTask(*rec); err != nil {
			t.Fatal(err)
		}
		now := time.Now().Add(time.Minute)
		for i := range 3 {
			if sent := e.RunMonitorTick(t.Context(), now.Add(time.Duration(i)*time.Hour)); sent != 0 {
				t.Fatalf("tick %d resent group plan card: sent=%d", i, sent)
			}
		}
		state := e.snapshotGlobalApprovalsState()
		tracked, ok := state.Items["plan:p_grp_live"]
		if !ok || !tracked.isReadOnlyLiveConflict() || tracked.ChatID != "oc_group_1" || botCardCount(bot) != 1 || len(bot.patchedCards) != 1 {
			t.Fatalf("expected read-only tracked group plan without void-patch/resend: ok=%v rec=%+v cards=%d patches=%d", ok, tracked, botCardCount(bot), len(bot.patchedCards))
		}
		if err := e.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_grp_plan_replay", Kind: "answer", QuestionID: "plan:p_grp_live",
			SenderOpenID: "ou_owner", ChatID: "oc_group_1", MessageID: ev.msgID, Label: buttons[0].label,
		}); err != nil || startCalls.Load() != 1 {
			t.Fatalf("replay click on blocked group plan must be a no-op: err=%v calls=%d", err, startCalls.Load())
		}

		// Close plan externally (global multi-conv empty or closed in conv) -> retires into terminal.
		p.mu.Lock()
		p.plans = nil
		p.plansByConv = map[string][]persona.TaskPlan{"ses_grp_plan": {{ID: "p_grp_live", State: "completed"}}}
		p.mu.Unlock()
		e.RunMonitorTick(t.Context(), now.Add(4*time.Hour))
		closedState := e.snapshotGlobalApprovalsState()
		if len(closedState.Items) != 0 || closedState.Terminal["plan:p_grp_live"].At == 0 {
			t.Fatalf("expected retired group plan into terminal, items=%+v terminal=%+v", closedState.Items, closedState.Terminal)
		}
	})
}

func TestAutoApprove202QueuedDistinctFromTerminalAndRecovers(t *testing.T) {
	for _, kind := range []string{"permission", "outbound"} {
		t.Run(kind+"/reprobe_recovers_after_drop", func(t *testing.T) {
			var resolveCalls atomic.Int32
			var hubQueued atomic.Bool
			var nextStatus atomic.Int32
			nextStatus.Store(http.StatusAccepted)

			ix := makeLocalBashPermission("ix_q_rec", "worker", "/tmp", "codex", "echo recover", "sandbox")
			if kind == "outbound" {
				ix = makeProdAlertLarkxSendInteraction("ix_q_rec")
			}

			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /api/v1/tasks":
					w.Write([]byte(`{"tasks":[]}`))
				case "GET /api/v1/sessions":
					w.Write([]byte(`{"sessions":[]}`))
				case "GET /api/v1/task-plans":
					w.Write([]byte(`{"plans":[]}`))
				case "GET /api/v1/interactions":
					cur := ix
					cur.Queued = hubQueued.Load()
					json.NewEncoder(w).Encode(map[string]any{"interactions": []persona.Interaction{cur}})
				case "POST /api/v1/interactions/ix_q_rec/resolve":
					resolveCalls.Add(1)
					code := int(nextStatus.Load())
					w.WriteHeader(code)
					if code == http.StatusAccepted {
						w.Write([]byte(`{"ok":true,"status":"queued","code":"answer_queued"}`))
					} else {
						w.Write([]byte(`{"ok":true,"status":"delivered"}`))
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			client, err := persona.NewClient(server.URL, "test")
			if err != nil {
				t.Fatal(err)
			}
			client.HTTP.Transport = server.Client().Transport
			bot := &monitorFakeBot{}
			e, st, cfg := newMonitorTestEngine(t, bot, client)
			cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions
			cfg.AutoApproveOutbound = newProdAlertAutoApproveConfig(t.TempDir()).AutoApproveOutbound

			base := time.Now().Add(permissionGracePeriod)
			runPass := func(ts time.Time) {
				e.nowFn = func() time.Time { return ts }
				e.RunPermissionAutoApprovePass(t.Context(), ts)
				e.RunOutboundAutoApprovePass(t.Context(), ts)
				e.RunMonitorTick(t.Context(), ts)
			}

			// Initial auto-approve receives HTTP 202 / answer_queued.
			runPass(base)
			snap := e.snapshotGlobalApprovalsState()
			if len(snap.Terminal) != 0 {
				t.Fatalf("HTTP 202 must NOT write closed terminal state, got %+v", snap.Terminal)
			}
			q, ok := snap.AutoQueued["ix:ix_q_rec"]
			if !ok || q.Probes != 1 || q.Fallback || resolveCalls.Load() != 1 || botCardCount(bot) != 0 {
				t.Fatalf("expected 1 auto-queued probe with 0 cards, ok=%v q=%+v calls=%d cards=%d", ok, q, resolveCalls.Load(), botCardCount(bot))
			}

			// Anti-write-storm protection: 8+ polls (both queued=true and queued=false, plus restart) within approvalWait
			// must NEVER send duplicate POSTs or emit cards.
			for i := 1; i <= 8; i++ {
				hubQueued.Store(i%2 == 1)
				runPass(base.Add(time.Duration(i) * 20 * time.Second))
			}
			reopened, err := store.Open(st.Path())
			if err != nil {
				t.Fatal(err)
			}
			e = NewEngine(cfg, reopened, client, bot, nil)
			hubQueued.Store(false)
			runPass(base.Add(approvalWait - time.Second))
			if resolveCalls.Load() != 1 || botCardCount(bot) != 0 {
				t.Fatalf("write-storm guard breached before approvalWait: calls=%d cards=%d", resolveCalls.Load(), botCardCount(bot))
			}

			// Past approvalWait: Hub dropped queued answer (Queued=false) -> controlled re-probe #2 succeeds with 200 OK.
			nextStatus.Store(http.StatusOK)
			runPass(base.Add(approvalWait + time.Second))
			snap = e.snapshotGlobalApprovalsState()
			if resolveCalls.Load() != 2 || botCardCount(bot) != 0 || len(snap.AutoQueued) != 0 || snap.Terminal["ix:ix_q_rec"].At == 0 {
				t.Fatalf("re-probe recovery failed: calls=%d cards=%d autoQueued=%+v terminal=%+v", resolveCalls.Load(), botCardCount(bot), snap.AutoQueued, snap.Terminal)
			}

			// Subsequent stale snapshots must not re-POST or emit manual cards.
			runPass(base.Add(2 * approvalWait))
			if resolveCalls.Load() != 2 || botCardCount(bot) != 0 {
				t.Fatalf("post-terminal stale snapshot triggered extra work: calls=%d cards=%d", resolveCalls.Load(), botCardCount(bot))
			}
		})

		t.Run(kind+"/dropped_twice_falls_back_to_manual_card", func(t *testing.T) {
			var resolveCalls atomic.Int32
			ix := makeLocalBashPermission("ix_q_fb", "worker", "/tmp", "codex", "echo fallback", "sandbox")
			if kind == "outbound" {
				ix = makeProdAlertLarkxSendInteraction("ix_q_fb")
			}

			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /api/v1/tasks":
					w.Write([]byte(`{"tasks":[]}`))
				case "GET /api/v1/sessions":
					w.Write([]byte(`{"sessions":[]}`))
				case "GET /api/v1/task-plans":
					w.Write([]byte(`{"plans":[]}`))
				case "GET /api/v1/interactions":
					json.NewEncoder(w).Encode(map[string]any{"interactions": []persona.Interaction{ix}})
				case "POST /api/v1/interactions/ix_q_fb/resolve":
					resolveCalls.Add(1)
					w.WriteHeader(http.StatusAccepted)
					w.Write([]byte(`{"ok":true,"code":"answer_queued"}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			client, err := persona.NewClient(server.URL, "test")
			if err != nil {
				t.Fatal(err)
			}
			client.HTTP.Transport = server.Client().Transport
			bot := &monitorFakeBot{}
			e, st, cfg := newMonitorTestEngine(t, bot, client)
			cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions
			cfg.AutoApproveOutbound = newProdAlertAutoApproveConfig(t.TempDir()).AutoApproveOutbound

			base := time.Now().Add(permissionGracePeriod)
			runPass := func(ts time.Time) {
				e.nowFn = func() time.Time { return ts }
				e.RunPermissionAutoApprovePass(t.Context(), ts)
				e.RunOutboundAutoApprovePass(t.Context(), ts)
				e.RunMonitorTick(t.Context(), ts)
			}

			// Probe #1 -> 202.
			runPass(base)
			if resolveCalls.Load() != 1 || botCardCount(bot) != 0 {
				t.Fatalf("after probe 1: calls=%d cards=%d", resolveCalls.Load(), botCardCount(bot))
			}

			// Past first approvalWait -> Probe #2 -> 202 again.
			t2 := base.Add(approvalWait + time.Second)
			runPass(t2)
			if resolveCalls.Load() != 2 || botCardCount(bot) != 0 {
				t.Fatalf("after probe 2: calls=%d cards=%d", resolveCalls.Load(), botCardCount(bot))
			}
			// 8 ticks within second wait window + restart -> still capped at 2 POSTs and 0 cards.
			for i := 1; i <= 8; i++ {
				runPass(t2.Add(time.Duration(i) * 20 * time.Second))
			}
			reopened, err := store.Open(st.Path())
			if err != nil {
				t.Fatal(err)
			}
			e = NewEngine(cfg, reopened, client, bot, nil)
			runPass(t2.Add(approvalWait - time.Second))
			if resolveCalls.Load() != 2 || botCardCount(bot) != 0 {
				t.Fatalf("during second wait window: calls=%d cards=%d", resolveCalls.Load(), botCardCount(bot))
			}

			// Past second approvalWait -> probe budget exhausted -> hands off to 1 actionable manual card, zero extra POSTs.
			t3 := t2.Add(approvalWait + time.Second)
			runPass(t3)
			snap := e.snapshotGlobalApprovalsState()
			manualRec, ok := snap.Items["ix:ix_q_fb"]
			if !ok || manualRec.CardMsgID == "" || len(manualRec.Options) == 0 || len(snap.AutoQueued) != 0 || len(snap.Terminal) != 0 {
				t.Fatalf("expected actionable manual card handoff, ok=%v rec=%+v autoQueued=%+v terminal=%+v", ok, manualRec, snap.AutoQueued, snap.Terminal)
			}
			if resolveCalls.Load() != 2 || botCardCount(bot) != 1 {
				t.Fatalf("expected exactly 2 POSTs and 1 manual card, calls=%d cards=%d", resolveCalls.Load(), botCardCount(bot))
			}

			// Further ticks & restart never re-POST or spam duplicate manual cards.
			for i := 1; i <= 5; i++ {
				runPass(t3.Add(time.Duration(i) * time.Minute))
			}
			if resolveCalls.Load() != 2 || botCardCount(bot) != 1 {
				t.Fatalf("post-fallback storm detected: calls=%d cards=%d", resolveCalls.Load(), botCardCount(bot))
			}
		})
	}

	t.Run("external_closure_retires_auto_queued_to_terminal", func(t *testing.T) {
		p := newGlobalApprovalPersona()
		p.resolveErr = persona.ErrInteractionQueued
		ix := makeLocalBashPermission("ix_q_ext", "worker", "/tmp", "codex", "echo done", "sandbox")
		p.interactions = []persona.Interaction{ix}
		bot := &monitorFakeBot{}
		e, st, cfg := newMonitorTestEngine(t, bot, p)
		cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions

		base := time.Now().Add(permissionGracePeriod)
		e.nowFn = func() time.Time { return base }
		e.RunMonitorTick(t.Context(), base)
		if snap := e.snapshotGlobalApprovalsState(); len(snap.AutoQueued) != 1 || len(snap.Terminal) != 0 {
			t.Fatalf("expected AutoQueued without Terminal, got autoQueued=%+v terminal=%+v", snap.AutoQueued, snap.Terminal)
		}

		// Native client drains the queued answer; Hub removes interaction.
		p.mu.Lock()
		p.interactions = nil
		p.mu.Unlock()
		e.RunMonitorTick(t.Context(), base.Add(10*time.Second))
		snap := e.snapshotGlobalApprovalsState()
		if len(snap.AutoQueued) != 0 || snap.Terminal["ix:ix_q_ext"].At == 0 {
			t.Fatalf("expected AutoQueued retired into Terminal on Hub closure, autoQueued=%+v terminal=%+v", snap.AutoQueued, snap.Terminal)
		}

		// Later stale snapshot after approvalWait & restart must stay closed.
		reopened, err := store.Open(st.Path())
		if err != nil {
			t.Fatal(err)
		}
		e = NewEngine(cfg, reopened, p, bot, nil)
		p.mu.Lock()
		p.interactions = []persona.Interaction{ix}
		p.mu.Unlock()
		var extraCalls atomic.Int32
		p.resolveIxHook = func(string) { extraCalls.Add(1) }
		e.RunMonitorTick(t.Context(), base.Add(2*approvalWait))
		if extraCalls.Load() != 0 || botCardCount(bot) != 0 {
			t.Fatalf("stale snapshot resurrected retired queued approval: calls=%d cards=%d", extraCalls.Load(), botCardCount(bot))
		}
	})

	t.Run("auto_queued_never_evicts_inflight_guards", func(t *testing.T) {
		e, st, _ := newMonitorTestEngine(t, &monitorFakeBot{}, newGlobalApprovalPersona())
		base := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
		seeded := globalApprovalsState{
			Items:      map[string]globalApprovalRecord{},
			Terminal:   map[string]approvalTerminal{"ix:closed_1": {At: base.Unix()}},
			AutoQueued: map[string]autoQueuedApproval{"ix:closed_1": {QueuedAt: base, Probes: 1}},
		}
		for i := 1; i <= maxApprovalTerminals; i++ {
			seeded.AutoQueued[fmt.Sprintf("ix:%04d", i)] = autoQueuedApproval{
				QueuedAt: base.Add(time.Duration(i) * time.Second),
				Probes:   1,
			}
		}
		raw, err := json.Marshal(seeded)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SetKV(globalApprovalsKVKey, string(raw)); err != nil {
			t.Fatal(err)
		}
		got := e.snapshotGlobalApprovalsState().AutoQueued
		if len(got) != maxApprovalTerminals {
			t.Fatalf("expected %d active in-flight guards (pruning only closed terminal), got %d", maxApprovalTerminals, len(got))
		}
		if _, ok := got["ix:closed_1"]; ok {
			t.Fatal("expected terminal-superseded auto_queued entry to be pruned")
		}
		if got["ix:0001"].QueuedAt.IsZero() || got["ix:2048"].QueuedAt.IsZero() {
			t.Fatal("active in-flight auto_queued guard was erroneously evicted")
		}
	})
}

func TestAutoApprove202LateDropRecoveryAndClickableAfterRestart(t *testing.T) {
	t.Run("global_timeout_at_301s_then_drop_at_320s_reprobes_promotes_and_clicks_after_restart", func(t *testing.T) {
		var resolveCalls atomic.Int32
		var hubQueued atomic.Bool
		var nextStatus atomic.Int32
		nextStatus.Store(http.StatusAccepted)
		var lastPayloadMu sync.Mutex
		var lastPayload map[string]any

		ix := makeLocalBashPermission("ix_late_drop", "worker", "/tmp", "codex", "echo late-drop", "sandbox")
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method + " " + r.URL.Path {
			case "GET /api/v1/tasks":
				w.Write([]byte(`{"tasks":[]}`))
			case "GET /api/v1/sessions":
				w.Write([]byte(`{"sessions":[]}`))
			case "GET /api/v1/task-plans":
				w.Write([]byte(`{"plans":[]}`))
			case "GET /api/v1/interactions":
				cur := ix
				cur.Queued = hubQueued.Load()
				json.NewEncoder(w).Encode(map[string]any{"interactions": []persona.Interaction{cur}})
			case "POST /api/v1/interactions/ix_late_drop/resolve":
				resolveCalls.Add(1)
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				lastPayloadMu.Lock()
				lastPayload = body
				lastPayloadMu.Unlock()
				code := int(nextStatus.Load())
				w.WriteHeader(code)
				if code == http.StatusAccepted {
					w.Write([]byte(`{"ok":true,"status":"queued","code":"answer_queued"}`))
				} else {
					w.Write([]byte(`{"ok":true,"status":"delivered"}`))
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		client, err := persona.NewClient(server.URL, "test")
		if err != nil {
			t.Fatal(err)
		}
		client.HTTP.Transport = server.Client().Transport
		bot := &monitorFakeBot{}
		e, st, cfg := newMonitorTestEngine(t, bot, client)
		cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions

		t0 := time.Now().Add(permissionGracePeriod)
		run := func(ts time.Time) {
			e.nowFn = func() time.Time { return ts }
			e.RunPermissionAutoApprovePass(t.Context(), ts)
			e.RunMonitorTick(t.Context(), ts)
		}

		// T=0s: initial auto-approve gets HTTP 202 and Hub marks ix as queued.
		run(t0)
		hubQueued.Store(true)
		if resolveCalls.Load() != 1 || botCardCount(bot) != 0 {
			t.Fatalf("T=0s: calls=%d cards=%d", resolveCalls.Load(), botCardCount(bot))
		}

		// T=301s (> approvalWait): Hub still reports queued -> bridge sends buttonless timeout waiting card
		// and preserves AutoQueuedOrigin + AutoQueuedProbes=1.
		t301 := t0.Add(approvalWait + time.Second)
		run(t301)
		snap := e.snapshotGlobalApprovalsState()
		waitRec, ok := snap.Items["ix:ix_late_drop"]
		if !ok || !waitRec.AlreadySubmitted || !waitRec.AutoQueuedOrigin || waitRec.AutoQueuedProbes != 1 || waitRec.CardMsgID == "" || botCardCount(bot) != 1 {
			t.Fatalf("T=301s: expected auto-origin waiting card, ok=%v rec=%+v cards=%d", ok, waitRec, botCardCount(bot))
		}
		if len(extractAnswerButtonActions(t, bot.sentCards[0])) != 0 {
			t.Fatal("T=301s waiting card must not have clickable buttons while Hub still reports queued")
		}
		origMsgID := waitRec.CardMsgID

		// Restart bridge before Hub drops the queued answer at T=320s.
		reopened, err := store.Open(st.Path())
		if err != nil {
			t.Fatal(err)
		}
		e = NewEngine(cfg, reopened, client, bot, nil)

		// T=320s: Hub drops queued answer and returns ix to pending (Queued=false).
		// Controlled re-probe #2 runs and receives 202 again -> bounded wait window starts, zero extra cards.
		hubQueued.Store(false)
		t320 := t0.Add(320 * time.Second)
		run(t320)
		snap = e.snapshotGlobalApprovalsState()
		waitRec = snap.Items["ix:ix_late_drop"]
		if resolveCalls.Load() != 2 || !waitRec.AlreadySubmitted || !waitRec.AutoQueuedOrigin || waitRec.AutoQueuedProbes != 2 || botCardCount(bot) != 1 {
			t.Fatalf("T=320s: expected controlled re-probe #2 on same card, calls=%d rec=%+v cards=%d", resolveCalls.Load(), waitRec, botCardCount(bot))
		}

		// Within second wait window: multiple ticks & restart must NOT replay POST.
		for i := 1; i <= 5; i++ {
			run(t320.Add(time.Duration(i) * 30 * time.Second))
		}
		if resolveCalls.Load() != 2 || botCardCount(bot) != 1 {
			t.Fatalf("second wait window breached: calls=%d cards=%d", resolveCalls.Load(), botCardCount(bot))
		}

		// Restart again, then pass second approvalWait -> probe limit exhausted ->
		// original card is promoted IN-PLACE to a real clickable manual approval card!
		reopened2, err := store.Open(st.Path())
		if err != nil {
			t.Fatal(err)
		}
		e = NewEngine(cfg, reopened2, client, bot, nil)
		t621 := t320.Add(approvalWait + time.Second)
		run(t621)
		snap = e.snapshotGlobalApprovalsState()
		manualRec, ok := snap.Items["ix:ix_late_drop"]
		if !ok || manualRec.AlreadySubmitted || manualRec.AutoQueuedOrigin || manualRec.RequiresClientClick || manualRec.CardMsgID != origMsgID || len(manualRec.Options) == 0 {
			t.Fatalf("T=621s: expected in-place promotion to clickable manual card, ok=%v rec=%+v", ok, manualRec)
		}
		if resolveCalls.Load() != 2 || botCardCount(bot) != 1 || len(bot.patchedCards) == 0 {
			t.Fatalf("T=621s: expected 2 auto POSTs, 1 card, and in-place patch: calls=%d cards=%d patches=%d", resolveCalls.Load(), botCardCount(bot), len(bot.patchedCards))
		}
		manualButtons := extractAnswerButtonActions(t, bot.patchedCards[len(bot.patchedCards)-1])
		if len(manualButtons) == 0 {
			t.Fatalf("promoted manual card has no clickable buttons: %s", marshalBridgeCardUnescaped(t, bot.patchedCards[len(bot.patchedCards)-1]))
		}

		// Restart a THIRD time and verify the promoted manual card is genuinely clickable!
		reopened3, err := store.Open(st.Path())
		if err != nil {
			t.Fatal(err)
		}
		e = NewEngine(cfg, reopened3, client, bot, nil)
		e.nowFn = func() time.Time { return t621.Add(10 * time.Second) }
		nextStatus.Store(http.StatusOK)
		clickAct := CardAction{
			EventID:      "ev_late_drop_manual_click",
			Kind:         "answer",
			QuestionID:   "ix_late_drop",
			SenderOpenID: "ou_owner",
			ChatID:       "oc_owner",
			MessageID:    origMsgID,
			Label:        manualButtons[0].label,
		}
		if err := e.HandleCardAction(t.Context(), clickAct); err != nil {
			t.Fatalf("manual click after restart failed: %v", err)
		}
		finalSnap := e.snapshotGlobalApprovalsState()
		if resolveCalls.Load() != 3 || len(finalSnap.Items) != 0 || finalSnap.Terminal["ix:ix_late_drop"].At == 0 {
			t.Fatalf("manual click did not close interaction: calls=%d items=%+v terminal=%+v", resolveCalls.Load(), finalSnap.Items, finalSnap.Terminal)
		}
		lastPayloadMu.Lock()
		gotAllow := lastPayload["allow"]
		lastPayloadMu.Unlock()
		if gotAllow != true {
			t.Fatalf("expected manual click payload allow=true, got %#v", gotAllow)
		}
		finalPatch := marshalBridgeCardUnescaped(t, bot.patchedCards[len(bot.patchedCards)-1])
		if !strings.Contains(finalPatch, `"template":"green"`) {
			t.Fatalf("expected green confirmed card after manual click, got %s", finalPatch)
		}
	})

	t.Run("active_turn_late_drop_recovers_without_deadlock", func(t *testing.T) {
		p := newGlobalApprovalPersona()
		ix := makeLocalBashPermission("ix_act_drop", "ses_active_1", "/tmp", "codex", "echo active", "sandbox")
		p.interactions = []persona.Interaction{ix}
		p.resolveErr = persona.ErrInteractionQueued
		var calls atomic.Int32
		p.resolveIxHook = func(string) { calls.Add(1) }

		bot := &monitorFakeBot{}
		e, _, cfg := newMonitorTestEngine(t, bot, p)
		cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions
		rec := &store.TaskRecord{TaskID: "tsk_act", ChatID: "oc_owner", Status: "running", PersonaSessionID: "ses_active_1"}
		handled := map[string]bool{}

		t0 := time.Now().Add(permissionGracePeriod)
		e.nowFn = func() time.Time { return t0 }
		// T=0s: active turn auto-approves -> 202.
		e.handlePendingInteractions(t.Context(), rec, handled, "")
		if calls.Load() != 1 || handled[ix.ID] {
			t.Fatalf("T=0s active turn: calls=%d handled=%v", calls.Load(), handled)
		}
		// T=301s: Hub still reports queued -> active turn sends waiting card, does NOT lock handled[ix.ID].
		t301 := t0.Add(approvalWait + time.Second)
		e.nowFn = func() time.Time { return t301 }
		p.mu.Lock()
		p.interactions[0].Queued = true
		p.mu.Unlock()
		e.handlePendingInteractions(t.Context(), rec, handled, "")
		if botCardCount(bot) != 1 || handled[ix.ID] {
			t.Fatalf("T=301s active turn: cards=%d handled=%v", botCardCount(bot), handled)
		}
		// T=320s: Hub drops queued answer -> active turn re-probes and succeeds -> patches waiting card closed!
		t320 := t0.Add(320 * time.Second)
		e.nowFn = func() time.Time { return t320 }
		p.mu.Lock()
		p.interactions[0].Queued = false
		p.resolveErr = nil
		p.mu.Unlock()
		if !e.handlePendingInteractions(t.Context(), rec, handled, "") {
			t.Fatal("expected active turn late-drop re-probe to resolve interaction")
		}
		snap := e.snapshotGlobalApprovalsState()
		if calls.Load() != 2 || len(snap.Items) != 0 || snap.Terminal["ix:ix_act_drop"].At == 0 || len(bot.patchedCards) != 1 {
			t.Fatalf("active turn recovery incomplete: calls=%d items=%+v terminal=%+v patches=%d", calls.Load(), snap.Items, snap.Terminal, len(bot.patchedCards))
		}
	})

	t.Run("probe2_conflict_promotes_waiting_card_in_place_without_stale_swap_error", func(t *testing.T) {
		var resolveCalls atomic.Int32
		var hubQueued atomic.Bool
		var nextStatus atomic.Int32
		nextStatus.Store(http.StatusAccepted)

		ix := makeLocalBashPermission("ix_probe2_409", "worker", "/tmp", "codex", "echo p2-409", "sandbox")
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method + " " + r.URL.Path {
			case "GET /api/v1/tasks":
				w.Write([]byte(`{"tasks":[]}`))
			case "GET /api/v1/sessions":
				w.Write([]byte(`{"sessions":[]}`))
			case "GET /api/v1/task-plans":
				w.Write([]byte(`{"plans":[]}`))
			case "GET /api/v1/interactions":
				cur := ix
				cur.Queued = hubQueued.Load()
				json.NewEncoder(w).Encode(map[string]any{"interactions": []persona.Interaction{cur}})
			case "POST /api/v1/interactions/ix_probe2_409/resolve":
				resolveCalls.Add(1)
				code := int(nextStatus.Load())
				w.WriteHeader(code)
				switch code {
				case http.StatusAccepted:
					w.Write([]byte(`{"ok":true,"status":"queued","code":"answer_queued"}`))
				case http.StatusConflict:
					w.Write([]byte(`{"code":"conflict"}`))
				default:
					w.Write([]byte(`{"ok":true,"status":"delivered"}`))
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		client, err := persona.NewClient(server.URL, "test")
		if err != nil {
			t.Fatal(err)
		}
		client.HTTP.Transport = server.Client().Transport
		bot := &monitorFakeBot{}
		e, _, cfg := newMonitorTestEngine(t, bot, client)
		cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions

		t0 := time.Now().Add(permissionGracePeriod)
		e.nowFn = func() time.Time { return t0 }
		e.RunMonitorTick(t.Context(), t0)

		// T=301s: still queued -> buttonless waiting card tracked with AutoQueuedProbes=1.
		hubQueued.Store(true)
		t301 := t0.Add(approvalWait + time.Second)
		e.nowFn = func() time.Time { return t301 }
		e.RunMonitorTick(t.Context(), t301)
		origMsgID := e.snapshotGlobalApprovalsState().Items["ix:ix_probe2_409"].CardMsgID
		if origMsgID == "" {
			t.Fatal("missing waiting card at T=301s")
		}

		// T=320s: Hub drops queued answer; inside RunMonitorTick, Probe #2 receives non-queued 409
		// (markAutoQueuedFallback mutates AutoQueuedProbes 1->2), and promoteAutoQueuedCardToManual
		// MUST re-read the updated record and still commit the clickable manual promotion cleanly!
		hubQueued.Store(false)
		nextStatus.Store(http.StatusConflict)
		t320 := t0.Add(320 * time.Second)
		e.nowFn = func() time.Time { return t320 }
		e.RunMonitorTick(t.Context(), t320)

		snap := e.snapshotGlobalApprovalsState()
		rec := snap.Items["ix:ix_probe2_409"]
		if rec.AlreadySubmitted || rec.AutoQueuedOrigin || rec.RequiresClientClick || len(rec.Options) == 0 || rec.CardMsgID != origMsgID {
			t.Fatalf("promoteAutoQueuedCardToManual failed to commit after markAutoQueuedFallback mutation: %+v", rec)
		}
		btns := extractAnswerButtonActions(t, bot.patchedCards[len(bot.patchedCards)-1])
		if len(btns) == 0 {
			t.Fatal("promoted card missing clickable buttons")
		}
		nextStatus.Store(http.StatusOK)
		if err := e.HandleCardAction(t.Context(), CardAction{
			EventID:      "ev_probe2_409_click",
			Kind:         "answer",
			QuestionID:   "ix_probe2_409",
			SenderOpenID: "ou_owner",
			ChatID:       "oc_owner",
			MessageID:    origMsgID,
			Label:        btns[0].label,
		}); err != nil {
			t.Fatalf("manual click on promoted card failed: %v", err)
		}
		if resolveCalls.Load() != 3 || e.snapshotGlobalApprovalsState().Terminal["ix:ix_probe2_409"].At == 0 {
			t.Fatalf("expected 3 total calls and closed terminal: calls=%d terminal=%+v", resolveCalls.Load(), e.snapshotGlobalApprovalsState().Terminal)
		}
	})
}

func TestAutoQueuedCapacityBackpressureZeroReplayStorm(t *testing.T) {
	base := time.Now().Add(permissionGracePeriod)
	// Build 2049 interactions in fixed ascending order (0001..2049).
	const total = maxApprovalTerminals + 1
	allIx := make([]persona.Interaction, 0, total)
	for i := 1; i <= total; i++ {
		id := fmt.Sprintf("ix_cap_%04d", i)
		allIx = append(allIx, makeLocalBashPermission(id, "worker", "/tmp", "codex", "echo "+id, "sandbox"))
	}

	p := newGlobalApprovalPersona()
	p.interactions = allIx
	p.resolveErr = persona.ErrInteractionQueued
	var mu sync.Mutex
	postCounts := map[string]int{}
	p.resolveIxHook = func(id string) {
		mu.Lock()
		postCounts[id]++
		mu.Unlock()
	}

	bot := &monitorFakeBot{}
	e, st, cfg := newMonitorTestEngine(t, bot, p)
	cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions

	// Seed the first 2048 unexpired in-flight auto_queued guards (as if already admitted on tick 0).
	seeded := globalApprovalsState{
		Items:      map[string]globalApprovalRecord{},
		AutoQueued: make(map[string]autoQueuedApproval, maxApprovalTerminals),
	}
	for i := 1; i <= maxApprovalTerminals; i++ {
		id := fmt.Sprintf("ix_cap_%04d", i)
		seeded.AutoQueued["ix:"+id] = autoQueuedApproval{
			QueuedAt: base.Add(time.Duration(i) * time.Millisecond),
			Probes:   1,
		}
	}
	raw, err := json.Marshal(seeded)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetKV(globalApprovalsKVKey, string(raw)); err != nil {
		t.Fatal(err)
	}

	// Run 4 consecutive ascending sweeps (including a restart) inside approvalWait.
	for round := range 4 {
		if round == 2 {
			reopened, err := store.Open(st.Path())
			if err != nil {
				t.Fatal(err)
			}
			e = NewEngine(cfg, reopened, p, bot, nil)
		}
		now := base.Add(time.Duration(round+1) * 15 * time.Second)
		e.nowFn = func() time.Time { return now }
		e.RunPermissionAutoApprovePass(t.Context(), now)
		e.RunMonitorTick(t.Context(), now)
	}

	snap := e.snapshotGlobalApprovalsState()
	if len(snap.AutoQueued) != maxApprovalTerminals {
		t.Fatalf("expected all %d in-flight guards preserved, got %d", maxApprovalTerminals, len(snap.AutoQueued))
	}
	if _, ok := snap.AutoQueued["ix:ix_cap_0001"]; !ok {
		t.Fatal("oldest unexpired guard ix_cap_0001 was evicted")
	}
	if _, ok := snap.Items["ix:ix_cap_2049"]; !ok {
		t.Fatal("expected 2049th item to fall back to manual card under backpressure")
	}
	mu.Lock()
	totalPosts := len(postCounts)
	mu.Unlock()
	if totalPosts != 0 || botCardCount(bot) != 1 {
		t.Fatalf("replay storm detected under 2049 load: extraPosts=%d manualCards=%d", totalPosts, botCardCount(bot))
	}

	// Once Hub closes ix_cap_0001, fast pass retires it into Terminal and frees capacity for a new ix_cap_2050.
	p.mu.Lock()
	p.interactions = append(append([]persona.Interaction(nil), allIx[1:maxApprovalTerminals]...), makeLocalBashPermission("ix_cap_2050", "worker", "/tmp", "codex", "echo 2050", "sandbox"))
	p.resolveErr = nil
	p.mu.Unlock()
	tFree := base.Add(2 * time.Minute)
	e.nowFn = func() time.Time { return tFree }
	if resolved := e.RunPermissionAutoApprovePass(t.Context(), tFree); resolved != 1 {
		t.Fatalf("expected capacity release to admit ix_cap_2050, resolved=%d", resolved)
	}
	snap = e.snapshotGlobalApprovalsState()
	if snap.Terminal["ix:ix_cap_0001"].At == 0 || snap.Terminal["ix:ix_cap_2050"].At == 0 {
		t.Fatalf("expected retired ix_cap_0001 and resolved ix_cap_2050 in Terminal: 0001=%+v 2050=%+v", snap.Terminal["ix:ix_cap_0001"], snap.Terminal["ix:ix_cap_2050"])
	}
}

func TestAutoApprove409PreexistingQueuedNoManualCardNoReplay(t *testing.T) {
	for _, kind := range []string{"permission", "outbound"} {
		t.Run(kind, func(t *testing.T) {
			var resolveCalls atomic.Int32
			var hubLive atomic.Bool
			hubLive.Store(true)

			ix := makeLocalBashPermission("ix_pre_409", "worker", "/tmp", "codex", "echo pre", "sandbox")
			if kind == "outbound" {
				ix = makeProdAlertLarkxSendInteraction("ix_pre_409")
			}

			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /api/v1/tasks":
					w.Write([]byte(`{"tasks":[]}`))
				case "GET /api/v1/sessions":
					w.Write([]byte(`{"sessions":[]}`))
				case "GET /api/v1/task-plans":
					w.Write([]byte(`{"plans":[]}`))
				case "GET /api/v1/interactions":
					if hubLive.Load() {
						// Hub still lists ix as pending (Queued=false) even though another actor already queued an answer.
						json.NewEncoder(w).Encode(map[string]any{"interactions": []persona.Interaction{ix}})
					} else {
						w.Write([]byte(`{"interactions":[]}`))
					}
				case "POST /api/v1/interactions/ix_pre_409/resolve":
					resolveCalls.Add(1)
					w.WriteHeader(http.StatusConflict)
					w.Write([]byte(`{"code":"answer_queued"}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			client, err := persona.NewClient(server.URL, "test")
			if err != nil {
				t.Fatal(err)
			}
			client.HTTP.Transport = server.Client().Transport
			bot := &monitorFakeBot{}
			e, st, cfg := newMonitorTestEngine(t, bot, client)
			cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions
			cfg.AutoApproveOutbound = newProdAlertAutoApproveConfig(t.TempDir()).AutoApproveOutbound

			base := time.Now().Add(permissionGracePeriod)
			run := func(ts time.Time) {
				e.nowFn = func() time.Time { return ts }
				e.RunPermissionAutoApprovePass(t.Context(), ts)
				e.RunOutboundAutoApprovePass(t.Context(), ts)
				e.RunMonitorTick(t.Context(), ts)
			}

			// First pass receives HTTP 409 + answer_queued (QueuePreexisting=true).
			// Must persist Preexisting guard, NOT send a clickable manual card, and NOT replay.
			run(base)
			snap := e.snapshotGlobalApprovalsState()
			q, ok := snap.AutoQueued["ix:ix_pre_409"]
			if !ok || !q.Preexisting || resolveCalls.Load() != 1 || botCardCount(bot) != 0 || len(snap.Items) != 0 {
				t.Fatalf("expected preexisting queued guard with 0 cards: ok=%v q=%+v calls=%d cards=%d items=%+v", ok, q, resolveCalls.Load(), botCardCount(bot), snap.Items)
			}

			// Restart and advance well past approvalWait -> still zero replays and zero clickable cards.
			reopened, err := store.Open(st.Path())
			if err != nil {
				t.Fatal(err)
			}
			e = NewEngine(cfg, reopened, client, bot, nil)
			run(base.Add(approvalWait + time.Minute))
			run(base.Add(2 * approvalWait))
			if resolveCalls.Load() != 1 || botCardCount(bot) != 0 {
				t.Fatalf("post-restart preexisting queued replayed or sent card: calls=%d cards=%d", resolveCalls.Load(), botCardCount(bot))
			}

			// Once Hub closes and removes ix, AutoQueued retires cleanly into Terminal.
			hubLive.Store(false)
			run(base.Add(3 * approvalWait))
			closedSnap := e.snapshotGlobalApprovalsState()
			if len(closedSnap.AutoQueued) != 0 || closedSnap.Terminal["ix:ix_pre_409"].At == 0 || !closedSnap.Terminal["ix:ix_pre_409"].Conflict {
				t.Fatalf("expected preexisting queued retired into conflict Terminal: autoQueued=%+v terminal=%+v", closedSnap.AutoQueued, closedSnap.Terminal)
			}
		})
	}
}

func TestGlobalPollStaleEmptySnapshotDoesNotKillConcurrentGroupConflict(t *testing.T) {
	var mu sync.Mutex
	var interactions []persona.Interaction
	var resolveErr error = &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: http.StatusConflict, Cause: persona.ErrInteractionConflict}

	enteredListTasks := make(chan struct{})
	releaseListTasks := make(chan struct{})
	var blockOnce sync.Once
	var releaseOnce sync.Once
	releaseTasks := func() { releaseOnce.Do(func() { close(releaseListTasks) }) }

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/interactions":
			mu.Lock()
			list := make([]persona.Interaction, 0, len(interactions))
			list = append(list, interactions...)
			mu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"interactions": list})
		case "GET /api/v1/tasks":
			blockOnce.Do(func() {
				close(enteredListTasks)
				select {
				case <-releaseListTasks:
				case <-r.Context().Done():
				}
			})
			w.Write([]byte(`{"tasks":[]}`))
		case "GET /api/v1/sessions":
			w.Write([]byte(`{"sessions":[]}`))
		case "GET /api/v1/task-plans":
			w.Write([]byte(`{"plans":[]}`))
		case "POST /api/v1/interactions/ix_race_grp/resolve":
			mu.Lock()
			err := resolveErr
			mu.Unlock()
			if err != nil {
				w.WriteHeader(http.StatusConflict)
				w.Write([]byte(`{"code":"conflict"}`))
				return
			}
			w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	defer releaseTasks()
	t.Cleanup(releaseTasks)

	client, err := persona.NewClient(server.URL, "test")
	if err != nil {
		t.Fatal(err)
	}
	client.HTTP.Transport = server.Client().Transport
	bot := &monitorFakeBot{sentCh: make(chan fakeCardEvent, 4), patchedCh: make(chan fakeCardEvent, 8)}
	e, _, cfg := newMonitorTestEngine(t, bot, client)
	cfg.AllowGroupAt = true
	cfg.AllowedGroupIDs = []string{"oc_group_race"}

	now := time.Now().Add(time.Minute)
	e.nowFn = func() time.Time { return now }

	// Start global poll: it takes an EMPTY ListInteractions snapshot, then blocks in ListTasks.
	pollDone := make(chan int, 1)
	go func() {
		pollDone <- e.RunMonitorTick(t.Context(), now)
	}()

	select {
	case <-enteredListTasks:
	case <-time.After(3 * time.Second):
		t.Fatal("global poll did not reach ListTasks")
	}

	// While global poll is blocked on ListTasks, group active turn creates & clicks ix_race_grp -> live 409,
	// and HandleCardAction finishes completely (clearing resolvingQIDs) before ListTasks resumes!
	mu.Lock()
	interactions = []persona.Interaction{{
		ID:        "ix_race_grp",
		SessionID: "ses_race_1",
		Kind:      "question",
		Questions: []map[string]any{{
			"question": "并发交错审批测试",
			"options":  []any{map[string]any{"label": "确认"}},
		}},
	}}
	mu.Unlock()

	rec := &store.TaskRecord{TaskID: "tsk_race", ChatID: "oc_group_race", Status: "running", PersonaSessionID: "ses_race_1"}
	turnCtx, turnCancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer turnCancel()
	turnDone := make(chan bool, 1)
	go func() { turnDone <- e.handlePendingInteractions(turnCtx, rec, map[string]bool{}, "") }()

	ev := waitCardEvent(t, bot.sentCh, time.Second, "group race card")
	act := CardAction{
		EventID:      "ev_race_click",
		Kind:         "answer",
		QuestionID:   "ix_race_grp",
		SenderOpenID: "ou_owner",
		ChatID:       "oc_group_race",
		MessageID:    ev.msgID,
		Label:        "确认",
	}
	if err := e.HandleCardAction(turnCtx, act); !approvalConflict(err) || <-turnDone {
		t.Fatalf("expected live 409 on group click, got %v", err)
	}
	_ = waitCardEvent(t, bot.patchedCh, time.Second, "group conflict notice")

	// Resume global poll with its stale empty ListInteractions snapshot.
	releaseTasks()
	select {
	case <-pollDone:
	case <-time.After(3 * time.Second):
		t.Fatal("global poll did not finish")
	}

	// The freshly created group live-conflict record MUST NOT be killed or written to Terminal!
	snap := e.snapshotGlobalApprovalsState()
	tracked, ok := snap.Items["ix:ix_race_grp"]
	if !ok || !tracked.isReadOnlyLiveConflict() || tracked.PendingExternalPatch || len(snap.Terminal) != 0 {
		t.Fatalf("stale empty snapshot killed concurrent group conflict: ok=%v rec=%+v terminal=%+v", ok, tracked, snap.Terminal)
	}
	if len(bot.patchedCards) != 1 {
		t.Fatalf("expected only the single conflict notice patch, got %d patches", len(bot.patchedCards))
	}

	// On a subsequent poll after Hub genuinely closes ix_race_grp, it retires cleanly into Terminal.
	mu.Lock()
	interactions = nil
	mu.Unlock()
	e.RunMonitorTick(t.Context(), now.Add(time.Minute))
	closedSnap := e.snapshotGlobalApprovalsState()
	if len(closedSnap.Items) != 0 || closedSnap.Terminal["ix:ix_race_grp"].At == 0 {
		t.Fatalf("expected clean closure on next poll: items=%+v terminal=%+v", closedSnap.Items, closedSnap.Terminal)
	}
}

func TestGroupConflictWithoutDMRotationAndStalePatchCancel(t *testing.T) {
	t.Run("no_verified_dm_closes_group_ix_and_plan_without_leaking_background_cards", func(t *testing.T) {
		p := newGlobalApprovalPersona()
		p.interactions = []persona.Interaction{
			{
				ID:        "ix_grp_nodm",
				SessionID: "ses_grp_only",
				Kind:      "question",
				Questions: []map[string]any{{"question": "无私聊群卡测试", "options": []any{map[string]any{"label": "确定"}}}},
			},
			{
				ID:        "ix_bg_must_not_leak",
				SessionID: "ses_bg_other",
				Kind:      "question",
				Questions: []map[string]any{{"question": "绝不可转发到群的后台私密审批", "options": []any{map[string]any{"label": "批准"}}}},
			},
		}
		p.plansByConv = map[string][]persona.TaskPlan{
			"":             {makePendingPlan("p_bg_must_not_leak", "ses_bg_other", "后台计划", "")},
			"ses_grp_only": {makePendingPlan("p_grp_nodm", "ses_grp_only", "群聊计划", "")},
		}
		p.resolveErr = &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: http.StatusConflict, Cause: persona.ErrInteractionConflict}
		p.startErr = &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: http.StatusConflict, Cause: persona.ErrPlanStillPending}

		bot := &monitorFakeBot{sentCh: make(chan fakeCardEvent, 4), patchedCh: make(chan fakeCardEvent, 8)}
		e, st, cfg := newMonitorTestEngine(t, bot, p)
		// Explicitly clear OwnerChatID and learned DM chat so targetChat == "".
		cfg.OwnerChatID = ""
		if err := st.SetKV(commandP2PChatIDKey, ""); err != nil {
			t.Fatal(err)
		}
		cfg.AllowGroupAt = true
		cfg.AllowedGroupIDs = []string{"oc_group_only"}
		if got := e.resolveGlobalApprovalTargetChat(); got != "" {
			t.Fatalf("expected empty targetChat, got %q", got)
		}

		rec := &store.TaskRecord{TaskID: "tsk_nodm", ChatID: "oc_group_only", Status: "running", PersonaSessionID: "ses_grp_only"}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()

		// 1) Group interaction live 409.
		doneIx := make(chan bool, 1)
		go func() { doneIx <- e.handlePendingInteractions(ctx, rec, map[string]bool{}, "") }()
		evIx := waitCardEvent(t, bot.sentCh, time.Second, "group ix card")
		if err := e.HandleCardAction(ctx, CardAction{
			EventID: "ev_nodm_ix", Kind: "answer", QuestionID: "ix_grp_nodm",
			SenderOpenID: "ou_owner", ChatID: "oc_group_only", MessageID: evIx.msgID, Label: "确定",
		}); !approvalConflict(err) || <-doneIx {
			t.Fatalf("group ix click: %v", err)
		}
		_ = waitCardEvent(t, bot.patchedCh, time.Second, "group ix conflict patch")

		// 2) Group plan live 409 -> verify ConversationID is preserved!
		donePlan := make(chan bool, 1)
		go func() { donePlan <- e.handlePendingPlans(ctx, rec, map[string]bool{}, "") }()
		evPlan := waitCardEvent(t, bot.sentCh, time.Second, "group plan card")
		planBtns := extractAnswerButtonActions(t, evPlan.card)
		if err := e.HandleCardAction(ctx, CardAction{
			EventID: "ev_nodm_plan", Kind: "answer", QuestionID: "plan:p_grp_nodm",
			SenderOpenID: "ou_owner", ChatID: "oc_group_only", MessageID: evPlan.msgID, Label: planBtns[0].label,
		}); !errors.Is(err, persona.ErrPlanStillPending) || <-donePlan {
			t.Fatalf("group plan click: %v", err)
		}
		_ = waitCardEvent(t, bot.patchedCh, time.Second, "group plan conflict patch")

		snap := e.snapshotGlobalApprovalsState()
		if snap.Items["plan:p_grp_nodm"].ConversationID != "ses_grp_only" {
			t.Fatalf("group plan lost ConversationID: %+v", snap.Items["plan:p_grp_nodm"])
		}

		// Tick while both group items are still live: zero background cards leaked to group.
		now := time.Now().Add(time.Minute)
		if sent := e.RunMonitorTick(t.Context(), now); sent != 0 || botCardCount(bot) != 2 {
			t.Fatalf("background cards leaked without DM: sent=%d cards=%d", sent, botCardCount(bot))
		}

		// Externally close both group items (global task-plans list empty; only per-conv query confirms plan closed).
		p.mu.Lock()
		p.interactions = []persona.Interaction{p.interactions[1]} // only unrelated bg ix remains
		p.plansByConv = map[string][]persona.TaskPlan{
			"":             nil,
			"ses_grp_only": {{ID: "p_grp_nodm", ConversationID: "ses_grp_only", State: "completed"}},
		}
		p.mu.Unlock()

		e.RunMonitorTick(t.Context(), now.Add(time.Minute))
		closedSnap := e.snapshotGlobalApprovalsState()
		if len(closedSnap.Items) != 0 || closedSnap.Terminal["ix:ix_grp_nodm"].At == 0 || closedSnap.Terminal["plan:p_grp_nodm"].At == 0 {
			t.Fatalf("group conflicts failed to retire without verified DM: items=%+v terminal=%+v", closedSnap.Items, closedSnap.Terminal)
		}
		if botCardCount(bot) != 2 {
			t.Fatalf("must never send new cards without verified DM: cards=%d", botCardCount(bot))
		}
	})

	t.Run("same_fingerprint_rotation_preserves_readonly_and_excludes_new_permission", func(t *testing.T) {
		p := newGlobalApprovalPersona()
		q1 := persona.Interaction{
			ID:        "q_rot_1",
			SessionID: "ses_rot_1",
			Kind:      "question",
			Questions: []map[string]any{{"question": "是否合并本次变更？", "options": []any{map[string]any{"label": "合并"}}}},
		}
		perm1 := makeLocalBashPermission("perm_sep_1", "ses_rot_1", "/tmp", "codex", "git push", "sandbox")
		p.interactions = []persona.Interaction{q1, perm1}
		p.resolveErr = &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: http.StatusConflict, Cause: persona.ErrInteractionConflict}

		bot := &monitorFakeBot{sentCh: make(chan fakeCardEvent, 8), patchedCh: make(chan fakeCardEvent, 8)}
		e, st, cfg := newMonitorTestEngine(t, bot, p)
		cfg.AllowGroupAt = true
		cfg.AllowedGroupIDs = []string{"oc_group_rot"}

		rec := &store.TaskRecord{TaskID: "tsk_rot", ChatID: "oc_group_rot", Status: "running", PersonaSessionID: "ses_rot_1"}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()

		// Trigger live 409 on both q_rot_1 and perm_sep_1 in group chat.
		handled := map[string]bool{}
		done := make(chan bool, 1)
		go func() { done <- e.handlePendingInteractions(ctx, rec, handled, "") }()

		ev1 := waitCardEvent(t, bot.sentCh, time.Second, "group q1")
		if err := e.HandleCardAction(ctx, CardAction{
			EventID: "ev_rot_q1", Kind: "answer", QuestionID: "q_rot_1",
			SenderOpenID: "ou_owner", ChatID: "oc_group_rot", MessageID: ev1.msgID, Label: "合并",
		}); !approvalConflict(err) {
			t.Fatalf("q1 click: %v", err)
		}
		_ = waitCardEvent(t, bot.patchedCh, time.Second, "q1 conflict patch")

		ev2 := waitCardEvent(t, bot.sentCh, time.Second, "group perm1")
		if err := e.HandleCardAction(ctx, CardAction{
			EventID: "ev_rot_p1", Kind: "answer", QuestionID: "perm_sep_1",
			SenderOpenID: "ou_owner", ChatID: "oc_group_rot", MessageID: ev2.msgID, Label: "允许",
		}); !approvalConflict(err) {
			t.Fatalf("perm1 click: %v", err)
		}
		_ = waitCardEvent(t, bot.patchedCh, time.Second, "perm1 conflict patch")
		<-done

		rec.Status = "done"
		if err := st.UpsertTask(*rec); err != nil {
			t.Fatal(err)
		}

		// Verify fingerprints & LoopBreakEligible saved accurately.
		snap := e.snapshotGlobalApprovalsState()
		if snap.Items["ix:q_rot_1"].Fingerprint == "" || !snap.Items["ix:q_rot_1"].LoopBreakEligible {
			t.Fatalf("q_rot_1 missing fingerprint/LoopBreakEligible: %+v", snap.Items["ix:q_rot_1"])
		}
		if snap.Items["ix:perm_sep_1"].LoopBreakEligible {
			t.Fatalf("non-desktop permission must NOT be LoopBreakEligible: %+v", snap.Items["ix:perm_sep_1"])
		}

		// Rotate q_rot_1 -> q_rot_2 (same session, same question, same fingerprint)
		// AND replace perm_sep_1 with independent new permission perm_sep_2 (same command).
		q2 := q1
		q2.ID = "q_rot_2"
		perm2 := makeLocalBashPermission("perm_sep_2", "ses_rot_1", "/tmp", "codex", "git push", "sandbox")
		perm2.CreatedAt = time.Now().Add(-time.Minute).Format(time.RFC3339)
		p.mu.Lock()
		p.interactions = []persona.Interaction{q2, perm2}
		p.mu.Unlock()

		now := time.Now().Add(time.Minute)
		sent := e.RunMonitorTick(t.Context(), now)
		afterSnap := e.snapshotGlobalApprovalsState()

		// q_rot_1 must migrate to q_rot_2 keeping read-only binding on original group message ev1.msgID (zero new card for q2).
		rotRec, ok := afterSnap.Items["ix:q_rot_2"]
		if !ok || !rotRec.isReadOnlyLiveConflict() || rotRec.CardMsgID != ev1.msgID || rotRec.ChatID != "oc_group_rot" {
			t.Fatalf("q1->q2 rotation failed to preserve read-only binding: ok=%v rec=%+v", ok, rotRec)
		}
		if _, oldStill := afterSnap.Items["ix:q_rot_1"]; oldStill || afterSnap.Terminal["ix:q_rot_1"].At != 0 {
			t.Fatalf("q_rot_1 should have migrated cleanly without retiring: items=%+v terminal=%+v", afterSnap.Items, afterSnap.Terminal)
		}

		// Independent new permission perm_sep_2 MUST NOT be swallowed; perm_sep_1 retires and perm_sep_2 gets a fresh owner DM card.
		perm2Rec, ok := afterSnap.Items["ix:perm_sep_2"]
		if !ok || perm2Rec.ChatID != "oc_owner" || perm2Rec.CardMsgID == ev2.msgID || afterSnap.Terminal["ix:perm_sep_1"].At == 0 || sent != 1 {
			t.Fatalf("independent permission must not be merged on rotation: sent=%d ok=%v perm2=%+v terminal=%+v", sent, ok, perm2Rec, afterSnap.Terminal)
		}
	})

	t.Run("external_closure_cancels_stale_conflict_patch_retry", func(t *testing.T) {
		p := newGlobalApprovalPersona()
		p.interactions = []persona.Interaction{{
			ID:        "ix_stale_patch",
			SessionID: "ses_patch_1",
			Kind:      "question",
			Questions: []map[string]any{{"question": "旧冲突补刷撤销测试", "options": []any{map[string]any{"label": "确定"}}}},
		}}
		p.resolveErr = &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: http.StatusConflict, Cause: persona.ErrInteractionConflict}

		bot := &monitorFakeBot{sentCh: make(chan fakeCardEvent, 4)}
		e, st, cfg := newMonitorTestEngine(t, bot, p)
		e.patchRetryDelay = time.Millisecond
		cfg.AllowGroupAt = true
		cfg.AllowedGroupIDs = []string{"oc_group_patch"}

		rec := &store.TaskRecord{TaskID: "tsk_patch", ChatID: "oc_group_patch", Status: "running", PersonaSessionID: "ses_patch_1"}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		done := make(chan bool, 1)
		go func() { done <- e.handlePendingInteractions(ctx, rec, map[string]bool{}, "") }()

		ev := waitCardEvent(t, bot.sentCh, time.Second, "group card for patch race")

		// Make initial conflict PatchCard fail so the conflict notice is enqueued into pendingResolvedPatches.
		bot.mu.Lock()
		bot.failPatchErr = errors.New("temporary lark 502")
		bot.mu.Unlock()

		if err := e.HandleCardAction(ctx, CardAction{
			EventID: "ev_patch_race", Kind: "answer", QuestionID: "ix_stale_patch",
			SenderOpenID: "ou_owner", ChatID: "oc_group_patch", MessageID: ev.msgID, Label: "确定",
		}); !approvalConflict(err) || <-done {
			t.Fatalf("expected 409 conflict: %v", err)
		}

		e.mu.Lock()
		queuedConflict, hasPending := e.pendingResolvedPatches["ix_stale_patch"]
		e.mu.Unlock()
		if !hasPending || !queuedConflict.isConflictNotice {
			t.Fatalf("expected stale conflict notice in pendingResolvedPatches, has=%v rec=%+v", hasPending, queuedConflict)
		}

		rec.Status = "done"
		if err := st.UpsertTask(*rec); err != nil {
			t.Fatal(err)
		}

		// Hub closes ix_stale_patch externally; make the FIRST retry (step 0 retryAllPendingResolvedPatches
		// for the stale conflict notice) STILL fail so step 4's external closure PatchCard must genuinely
		// cancel the still-queued stale conflict notice instead of step 0 draining it beforehand!
		p.mu.Lock()
		p.interactions = nil
		p.mu.Unlock()
		bot.mu.Lock()
		bot.failPatchErr = nil
		bot.mu.Unlock()

		var conflictRetryFailed atomic.Int32
		wrappedBot := &conflictPatchFailBot{
			monitorFakeBot: bot,
			failIf: func(card map[string]any) error {
				raw := marshalBridgeCardUnescaped(t, card)
				if strings.Contains(raw, "状态已变更") {
					conflictRetryFailed.Add(1)
					return errors.New("temporary lark 502 on stale conflict retry")
				}
				return nil
			},
		}
		e.commandBot = NewGuardedMessenger(wrappedBot, st, e.LeaderEpoch)

		now := time.Now().Add(time.Minute)
		// Run step-4 external closure via RunMonitorTick; verify step-0 conflict retry failed,
		// step-4 closure succeeded and cleared the still-queued stale conflict notice, and final
		// card body is the closed external resolution card.
		e.RunMonitorTick(t.Context(), now)

		if conflictRetryFailed.Load() == 0 {
			t.Fatal("expected step-0 stale conflict retry to execute and fail before step-4 external closure")
		}
		e.mu.Lock()
		remainingPending := len(e.pendingResolvedPatches)
		e.mu.Unlock()
		if remainingPending != 0 {
			t.Fatalf("expected stale conflict patch cleared on closure, remaining=%d", remainingPending)
		}
		e.commandBot = NewGuardedMessenger(bot, st, e.LeaderEpoch)

		// Even if a stale conflict notice somehow raced into pendingResolvedPatches after closure,
		// the next tick and click replay MUST cancel it without overwriting the closed card!
		e.recordPendingResolvedPatchWithKind(t.Context(), "ix_stale_patch", ev.msgID, map[string]any{
			"header": map[string]any{"title": map[string]any{"content": "旧冲突补刷 · 状态已变更"}},
		}, now.Add(time.Second), true)
		bot.mu.Lock()
		patchesBeforeNextTick := len(bot.patchedCards)
		bot.mu.Unlock()

		e.RunMonitorTick(t.Context(), now.Add(2*time.Minute))
		e.retryPendingResolvedPatchForQID(t.Context(), "ix_stale_patch", ev.msgID)

		bot.mu.Lock()
		patchesAfterNextTick := len(bot.patchedCards)
		lastCard := bot.patchedCards[len(bot.patchedCards)-1]
		bot.mu.Unlock()
		if patchesAfterNextTick != patchesBeforeNextTick {
			t.Fatalf("stale conflict patch overwrote closed card: before=%d after=%d", patchesBeforeNextTick, patchesAfterNextTick)
		}
		finalJSON := marshalBridgeCardUnescaped(t, lastCard)
		if strings.Contains(finalJSON, "旧冲突补刷") || strings.Contains(finalJSON, "状态已变更") || !strings.Contains(finalJSON, "原确认已失效或结果无法确认") {
			t.Fatalf("unexpected final card body after closure: %s", finalJSON)
		}
	})
}

func TestLegacyTerminal202NotBlindlyReplayed(t *testing.T) {
	// Compatibility guard: older bridge builds stored auto-approved HTTP 202 receipts
	// directly in globalApprovalsState.Terminal. After upgrading, those historical entries
	// must NEVER be migrated back to AutoQueued or blindly replayed even if the interaction
	// reappears as pending past approvalWait.
	p := newGlobalApprovalPersona()
	ix := makeLocalBashPermission("ix_legacy_202", "worker", "/tmp", "codex", "echo legacy", "sandbox")
	p.interactions = []persona.Interaction{ix}
	var calls atomic.Int32
	p.resolveIxHook = func(string) { calls.Add(1) }

	bot := &monitorFakeBot{}
	e, st, cfg := newMonitorTestEngine(t, bot, p)
	cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions

	base := time.Now().Add(permissionGracePeriod)
	legacy := globalApprovalsState{
		Items:    map[string]globalApprovalRecord{},
		Terminal: map[string]approvalTerminal{"ix:ix_legacy_202": {At: base.Unix()}},
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetKV(globalApprovalsKVKey, string(raw)); err != nil {
		t.Fatal(err)
	}

	reopened, err := store.Open(st.Path())
	if err != nil {
		t.Fatal(err)
	}
	e = NewEngine(cfg, reopened, p, bot, nil)
	later := base.Add(2 * approvalWait)
	e.nowFn = func() time.Time { return later }
	e.RunPermissionAutoApprovePass(t.Context(), later)
	e.RunMonitorTick(t.Context(), later)

	snap := e.snapshotGlobalApprovalsState()
	if calls.Load() != 0 || botCardCount(bot) != 0 || len(snap.AutoQueued) != 0 || snap.Terminal["ix:ix_legacy_202"].At == 0 {
		t.Fatalf("legacy terminal entry was replayed or dropped: calls=%d cards=%d autoQueued=%+v terminal=%+v", calls.Load(), botCardCount(bot), snap.AutoQueued, snap.Terminal)
	}
}

type conflictPatchFailBot struct {
	*monitorFakeBot
	failIf func(card map[string]any) error
}

func (b *conflictPatchFailBot) PatchCard(ctx context.Context, messageID string, card map[string]any) error {
	if b.failIf != nil {
		if err := b.failIf(card); err != nil {
			return err
		}
	}
	return b.monitorFakeBot.PatchCard(ctx, messageID, card)
}

func TestAutoApprove202GroupWaitingCardRestartToDMPreservesOriginAndRecovers(t *testing.T) {
	// P1-01: At t=301s active group task sends waiting card; bridge restarts while still queued
	// and migrates the waiting card from group to owner DM; must preserve AutoQueuedOrigin and
	// AutoQueuedProbes so late drop at t=320s still runs probe #2 and promotes to clickable manual card.
	p := newGlobalApprovalPersona()
	ix := makeLocalBashPermission("ix_p101_grp_dm", "ses_p101", "/tmp", "codex", "echo p101", "sandbox")
	p.interactions = []persona.Interaction{ix}
	var resolveCalls atomic.Int32
	p.resolveIxHook = func(string) { resolveCalls.Add(1) }
	p.resolveErr = persona.ErrInteractionQueued

	bot := &monitorFakeBot{sentCh: make(chan fakeCardEvent, 8), patchedCh: make(chan fakeCardEvent, 8)}
	e, st, cfg := newMonitorTestEngine(t, bot, p)
	cfg.AllowGroupAt = true
	cfg.AllowedGroupIDs = []string{"oc_group_p101"}
	cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions

	t0 := time.Now().Add(permissionGracePeriod)
	e.nowFn = func() time.Time { return t0 }
	e.RunPermissionAutoApprovePass(t.Context(), t0)
	if resolveCalls.Load() != 1 {
		t.Fatalf("expected initial auto-approve 202, calls=%d", resolveCalls.Load())
	}

	// At t=301s, Hub still shows queued and active group task sends group waiting card.
	t301 := t0.Add(approvalWait + time.Second)
	e.nowFn = func() time.Time { return t301 }
	ixQueued := ix
	ixQueued.Queued = true
	p.mu.Lock()
	p.interactions = []persona.Interaction{ixQueued}
	p.mu.Unlock()

	rec := &store.TaskRecord{TaskID: "tsk_p101", ChatID: "oc_group_p101", Status: "running", PersonaSessionID: "ses_p101"}
	if err := st.UpsertTask(*rec); err != nil {
		t.Fatal(err)
	}
	e.handlePendingInteractions(t.Context(), rec, map[string]bool{}, "")
	snap := e.snapshotGlobalApprovalsState()
	grpItem, ok := snap.Items["ix:ix_p101_grp_dm"]
	if !ok || grpItem.ChatID != "oc_group_p101" || !grpItem.AutoQueuedOrigin || grpItem.AutoQueuedProbes != 1 {
		t.Fatalf("expected group waiting card with AutoQueuedOrigin=true probes=1: ok=%v rec=%+v", ok, grpItem)
	}

	// Task finishes and bridge restarts while ix is STILL queued on Hub.
	rec.Status = "done"
	if err := st.UpsertTask(*rec); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(st.Path())
	if err != nil {
		t.Fatal(err)
	}
	e = NewEngine(cfg, reopened, p, bot, nil)
	t305 := t0.Add(approvalWait + 5*time.Second)
	e.nowFn = func() time.Time { return t305 }
	e.RunMonitorTick(t.Context(), t305)

	migratedSnap := e.snapshotGlobalApprovalsState()
	dmItem, ok := migratedSnap.Items["ix:ix_p101_grp_dm"]
	if !ok || dmItem.ChatID != "oc_owner" || !dmItem.AutoQueuedOrigin || dmItem.AutoQueuedProbes != 1 || !dmItem.AlreadySubmitted || !dmItem.TimedOut {
		t.Fatalf("DM migration lost AutoQueuedOrigin/Probes: ok=%v rec=%+v", ok, dmItem)
	}

	// At t=320s, Hub drops queued answer and reverts ix to pending.
	p.mu.Lock()
	p.interactions = []persona.Interaction{ix}
	p.mu.Unlock()
	t320 := t0.Add(approvalWait + 20*time.Second)
	e.nowFn = func() time.Time { return t320 }
	e.RunMonitorTick(t.Context(), t320)
	if resolveCalls.Load() != 2 {
		t.Fatalf("expected probe #2 after DM migration + 320s drop, calls=%d", resolveCalls.Load())
	}

	// Probe #2 also returned 202 and later drops past approvalWait -> promotes DM waiting card in-place to clickable manual card.
	t630 := t320.Add(approvalWait + 10*time.Second)
	e.nowFn = func() time.Time { return t630 }
	e.RunMonitorTick(t.Context(), t630)
	promoted := e.snapshotGlobalApprovalsState().Items["ix:ix_p101_grp_dm"]
	if promoted.AlreadySubmitted || promoted.RequiresClientClick || promoted.CardMsgID != dmItem.CardMsgID || len(promoted.Options) == 0 {
		t.Fatalf("expected in-place promotion to clickable DM card: %+v", promoted)
	}

	// Restart again and click the promoted DM card -> resolves cleanly on Hub!
	p.mu.Lock()
	p.resolveErr = nil
	p.mu.Unlock()
	reopened2, err := store.Open(st.Path())
	if err != nil {
		t.Fatal(err)
	}
	e = NewEngine(cfg, reopened2, p, bot, nil)
	e.nowFn = func() time.Time { return t630.Add(time.Second) }
	if err := e.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_p101_click", Kind: "answer", QuestionID: "ix_p101_grp_dm",
		SenderOpenID: "ou_owner", ChatID: "oc_owner", MessageID: promoted.CardMsgID, Label: promoted.Options[0],
	}); err != nil {
		t.Fatalf("post-restart click on promoted DM card failed: %v", err)
	}
	if resolveCalls.Load() != 3 || e.snapshotGlobalApprovalsState().Terminal["ix:ix_p101_grp_dm"].At == 0 {
		t.Fatalf("expected manual click resolve + Terminal: calls=%d snap=%+v", resolveCalls.Load(), e.snapshotGlobalApprovalsState())
	}
}

func TestAutoApproveProbe2RecalledCardPreservesDedupGuard(t *testing.T) {
	// P1-02: When probe #2 returns 202 or 409 answer_queued and patching the original waiting
	// card fails because the Lark message was recalled, the bridge MUST preserve AutoQueued
	// dedup protection and never fire a 3rd auto-POST.
	for _, tc := range []struct {
		name        string
		resolveErr  error
		preexisting bool
	}{
		{name: "probe2_202_recalled_card", resolveErr: persona.ErrInteractionQueued, preexisting: false},
		{name: "probe2_preexisting_409_recalled_card", resolveErr: &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: http.StatusConflict, Cause: persona.ErrInteractionQueued, QueuePreexisting: true}, preexisting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newGlobalApprovalPersona()
			ix := makeLocalBashPermission("ix_p102", "worker", "/tmp", "codex", "echo p102", "sandbox")
			p.interactions = []persona.Interaction{ix}
			var resolveCalls atomic.Int32
			p.resolveIxHook = func(string) { resolveCalls.Add(1) }
			p.resolveErr = tc.resolveErr

			bot := &monitorFakeBot{failPatchErr: errors.New("code=230011 message has been recalled")}
			e, st, cfg := newMonitorTestEngine(t, bot, p)
			cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions

			t0 := time.Now().Add(permissionGracePeriod)
			// Seed timed-out waiting card from probe #1.
			seed := globalApprovalsState{
				Items: map[string]globalApprovalRecord{
					"ix:ix_p102": {
						Key:                 "ix:ix_p102",
						Kind:                "interaction",
						QuestionID:          "ix_p102",
						Title:               "操作审批",
						ChatID:              "oc_owner",
						CardMsgID:           "om_recalled_102",
						AlreadySubmitted:    true,
						AutoQueuedOrigin:    true,
						AutoQueuedProbes:    1,
						RequiresClientClick: true,
						DegradeReason:       "queued_timeout",
						TimedOut:            true,
						SubmittedAt:         t0,
						SentAt:              t0.Add(approvalWait + time.Second),
					},
				},
			}
			raw, _ := json.Marshal(seed)
			if err := st.SetKV(globalApprovalsKVKey, string(raw)); err != nil {
				t.Fatal(err)
			}

			t320 := t0.Add(approvalWait + 20*time.Second)
			e.nowFn = func() time.Time { return t320 }
			e.RunMonitorTick(t.Context(), t320)
			if resolveCalls.Load() != 1 {
				t.Fatalf("expected exactly 1 probe #2 call, got %d", resolveCalls.Load())
			}

			snap := e.snapshotGlobalApprovalsState()
			q, ok := snap.AutoQueued["ix:ix_p102"]
			if !ok || len(snap.Items) != 0 {
				t.Fatalf("expected recalled card retired into AutoQueued guard: ok=%v q=%+v items=%+v", ok, q, snap.Items)
			}
			if tc.preexisting {
				if !q.Preexisting {
					t.Fatalf("expected Preexisting=true preserved: %+v", q)
				}
			} else if q.Probes != 2 || q.Fallback || q.Preexisting {
				t.Fatalf("expected Probes=2 Fallback=false preserved for in-flight 202: %+v", q)
			}

			// Restart and re-run within approvalWait -> ZERO 3rd POST and ZERO manual card.
			reopened, err := store.Open(st.Path())
			if err != nil {
				t.Fatal(err)
			}
			bot.mu.Lock()
			bot.failPatchErr = nil
			bot.mu.Unlock()
			e = NewEngine(cfg, reopened, p, bot, nil)
			t350 := t320.Add(30 * time.Second)
			e.nowFn = func() time.Time { return t350 }
			e.RunPermissionAutoApprovePass(t.Context(), t350)
			e.RunMonitorTick(t.Context(), t350)
			if resolveCalls.Load() != 1 || botCardCount(bot) != 0 {
				t.Fatalf("must not replay or send card within wait window: calls=%d cards=%d", resolveCalls.Load(), botCardCount(bot))
			}

			// Advance past approvalWait: preexisting STILL zero posts & zero manual cards;
			// probe2 202 falls back to manual card with ZERO 3rd POST!
			t650 := t320.Add(approvalWait + 30*time.Second)
			e.nowFn = func() time.Time { return t650 }
			e.RunPermissionAutoApprovePass(t.Context(), t650)
			e.RunMonitorTick(t.Context(), t650)
			if resolveCalls.Load() != 1 {
				t.Fatalf("must NEVER issue 3rd auto-POST: calls=%d", resolveCalls.Load())
			}
			if tc.preexisting && botCardCount(bot) != 0 {
				t.Fatalf("preexisting guard must never emit manual card: cards=%d", botCardCount(bot))
			}
			if !tc.preexisting && botCardCount(bot) != 1 {
				t.Fatalf("probe2 expired 202 should fall back to 1 manual card: cards=%d", botCardCount(bot))
			}
		})
	}
}

func TestAutoQueuedWaitingCardExternalClosureWritesTerminal(t *testing.T) {
	// P1-03: When an auto-queued waiting card closes externally on Hub, retiring it MUST
	// write Terminal (and clear AutoQueued) so a stale snapshot after restart cannot replay.
	p := newGlobalApprovalPersona()
	ix := makeLocalBashPermission("ix_p103_close", "worker", "/tmp", "codex", "echo p103", "sandbox")
	p.interactions = []persona.Interaction{ix}
	var resolveCalls atomic.Int32
	p.resolveIxHook = func(string) { resolveCalls.Add(1) }
	p.resolveErr = persona.ErrInteractionQueued

	bot := &monitorFakeBot{}
	e, st, cfg := newMonitorTestEngine(t, bot, p)
	cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions

	t0 := time.Now().Add(permissionGracePeriod)
	e.nowFn = func() time.Time { return t0 }
	e.RunPermissionAutoApprovePass(t.Context(), t0)

	// At t=301s still queued -> DM waiting card created.
	ixQueued := ix
	ixQueued.Queued = true
	p.mu.Lock()
	p.interactions = []persona.Interaction{ixQueued}
	p.mu.Unlock()
	t301 := t0.Add(approvalWait + time.Second)
	e.nowFn = func() time.Time { return t301 }
	e.RunMonitorTick(t.Context(), t301)
	if !e.snapshotGlobalApprovalsState().Items["ix:ix_p103_close"].AutoQueuedOrigin {
		t.Fatalf("expected AutoQueuedOrigin waiting card: %+v", e.snapshotGlobalApprovalsState().Items)
	}

	// Hub completes and removes ix externally.
	p.mu.Lock()
	p.interactions = nil
	p.mu.Unlock()
	t310 := t301.Add(9 * time.Second)
	e.nowFn = func() time.Time { return t310 }
	e.RunMonitorTick(t.Context(), t310)

	closedSnap := e.snapshotGlobalApprovalsState()
	if len(closedSnap.Items) != 0 || len(closedSnap.AutoQueued) != 0 || closedSnap.Terminal["ix:ix_p103_close"].At == 0 {
		t.Fatalf("expected Terminal recorded on waiting card closure: items=%+v autoQueued=%+v terminal=%+v", closedSnap.Items, closedSnap.AutoQueued, closedSnap.Terminal)
	}

	// Restart and feed a stale Hub snapshot where ix reappears as pending -> ZERO replay, ZERO new card!
	reopened, err := store.Open(st.Path())
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.interactions = []persona.Interaction{ix}
	p.mu.Unlock()
	e = NewEngine(cfg, reopened, p, bot, nil)
	t350 := t310.Add(40 * time.Second)
	e.nowFn = func() time.Time { return t350 }
	e.RunPermissionAutoApprovePass(t.Context(), t350)
	e.RunMonitorTick(t.Context(), t350)
	if resolveCalls.Load() != 1 || botCardCount(bot) != 1 {
		t.Fatalf("stale snapshot after restart replayed closed waiting card: calls=%d cards=%d", resolveCalls.Load(), botCardCount(bot))
	}
}

func TestCardActionBlockedByPersistedAutoQueuedAfterRestart(t *testing.T) {
	// P1-04: Clicking an old manual card after restart must check st.AutoQueued (Preexisting
	// or unexpired in-flight 202), block any duplicate Hub POST, and patch card status.
	for _, tc := range []struct {
		name        string
		preexisting bool
		wantSubstr  string
	}{
		{name: "preexisting_409_blocks_old_card_after_restart", preexisting: true, wantSubstr: "已有回答排队"},
		{name: "inflight_202_blocks_old_card_after_restart", preexisting: false, wantSubstr: "排队等待接收"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newGlobalApprovalPersona()
			ix := makeLocalBashPermission("ix_p104_old", "worker", "/tmp", "codex", "echo p104", "sandbox")
			p.interactions = []persona.Interaction{ix}
			var resolveCalls atomic.Int32
			p.resolveIxHook = func(string) { resolveCalls.Add(1) }

			bot := &monitorFakeBot{}
			_, st, cfg := newMonitorTestEngine(t, bot, p)

			now := time.Now()
			seed := globalApprovalsState{
				Items: map[string]globalApprovalRecord{},
				AutoQueued: map[string]autoQueuedApproval{
					"ix:ix_p104_old": {
						QueuedAt:    now,
						Probes:      1,
						Preexisting: tc.preexisting,
					},
				},
			}
			raw, _ := json.Marshal(seed)
			if err := st.SetKV(globalApprovalsKVKey, string(raw)); err != nil {
				t.Fatal(err)
			}

			// Restart engine on the persisted store.
			reopened, err := store.Open(st.Path())
			if err != nil {
				t.Fatal(err)
			}
			e := NewEngine(cfg, reopened, p, bot, nil)
			e.nowFn = func() time.Time { return now.Add(10 * time.Second) }

			err = e.HandleCardAction(t.Context(), CardAction{
				EventID:      "ev_p104_btn",
				Kind:         "answer",
				QuestionID:   "ix_p104_old",
				SenderOpenID: "ou_owner",
				ChatID:       "oc_owner",
				MessageID:    "om_old_manual_btn",
				Label:        "允许",
			})
			if tc.preexisting {
				if !isPreexistingQueuedError(err) {
					t.Fatalf("expected preexisting queued error, got %v", err)
				}
			} else if !errors.Is(err, persona.ErrInteractionQueued) {
				t.Fatalf("expected ErrInteractionQueued, got %v", err)
			}
			if resolveCalls.Load() != 0 {
				t.Fatalf("old manual card click penetrated AutoQueued and posted to Hub: calls=%d", resolveCalls.Load())
			}
			if len(bot.patchedCards) != 1 || !strings.Contains(marshalBridgeCardUnescaped(t, bot.patchedCards[0]), tc.wantSubstr) {
				t.Fatalf("expected old card patched with %q, patches=%d", tc.wantSubstr, len(bot.patchedCards))
			}

			// Also verify checkInteraction blocks direct form/detached paths.
			if chkErr := e.checkInteraction(ix); !errors.Is(chkErr, persona.ErrInteractionQueued) {
				t.Fatalf("expected checkInteraction to block AutoQueued item, got %v", chkErr)
			}
			if resolveCalls.Load() != 0 {
				t.Fatalf("expected 0 Hub writes, got %d", resolveCalls.Load())
			}
		})
	}
}

func TestPreexistingQueuedPersistFailureAnd202AlreadyTrue(t *testing.T) {
	// P1-05: (1) HTTP 202 with already:true behaves identically to 409 answer_queued (including
	// post-restart zero replay & zero manual cards); (2) Store persistence failure on preexisting
	// queued receipt MUST NOT increment failure counters to emit a manual card, and MUST flush
	// durably once the store recovers so restart still has zero replay.
	t.Run("http_202_already_true_full_restart_guard", func(t *testing.T) {
		for _, kind := range []string{"permission", "outbound"} {
			t.Run(kind, func(t *testing.T) {
				var resolveCalls atomic.Int32
				var hubLive atomic.Bool
				hubLive.Store(true)

				ix := makeLocalBashPermission("ix_202_already", "worker", "/tmp", "codex", "echo already", "sandbox")
				if kind == "outbound" {
					ix = makeProdAlertLarkxSendInteraction("ix_202_already")
				}

				server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.Method + " " + r.URL.Path {
					case "GET /api/v1/tasks":
						w.Write([]byte(`{"tasks":[]}`))
					case "GET /api/v1/sessions":
						w.Write([]byte(`{"sessions":[]}`))
					case "GET /api/v1/task-plans":
						w.Write([]byte(`{"plans":[]}`))
					case "GET /api/v1/interactions":
						if hubLive.Load() {
							json.NewEncoder(w).Encode(map[string]any{"interactions": []persona.Interaction{ix}})
						} else {
							w.Write([]byte(`{"interactions":[]}`))
						}
					case "POST /api/v1/interactions/ix_202_already/resolve":
						resolveCalls.Add(1)
						w.WriteHeader(http.StatusAccepted)
						w.Write([]byte(`{"ok":true,"queued":true,"already":true}`))
					default:
						http.NotFound(w, r)
					}
				}))
				defer server.Close()

				client, err := persona.NewClient(server.URL, "test")
				if err != nil {
					t.Fatal(err)
				}
				client.HTTP.Transport = server.Client().Transport
				bot := &monitorFakeBot{}
				e, st, cfg := newMonitorTestEngine(t, bot, client)
				cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions
				cfg.AutoApproveOutbound = newProdAlertAutoApproveConfig(t.TempDir()).AutoApproveOutbound

				base := time.Now().Add(permissionGracePeriod)
				run := func(ts time.Time) {
					e.nowFn = func() time.Time { return ts }
					e.RunPermissionAutoApprovePass(t.Context(), ts)
					e.RunOutboundAutoApprovePass(t.Context(), ts)
					e.RunMonitorTick(t.Context(), ts)
				}

				run(base)
				snap := e.snapshotGlobalApprovalsState()
				if !snap.AutoQueued["ix:ix_202_already"].Preexisting || resolveCalls.Load() != 1 || botCardCount(bot) != 0 {
					t.Fatalf("202 already:true did not lock as Preexisting: snap=%+v calls=%d cards=%d", snap.AutoQueued, resolveCalls.Load(), botCardCount(bot))
				}

				// Restart and advance well past approvalWait -> zero replay, zero manual cards.
				reopened, err := store.Open(st.Path())
				if err != nil {
					t.Fatal(err)
				}
				e = NewEngine(cfg, reopened, client, bot, nil)
				run(base.Add(approvalWait + time.Minute))
				run(base.Add(2 * approvalWait))
				if resolveCalls.Load() != 1 || botCardCount(bot) != 0 {
					t.Fatalf("202 already:true replayed or emitted card after restart: calls=%d cards=%d", resolveCalls.Load(), botCardCount(bot))
				}

				hubLive.Store(false)
				run(base.Add(3 * approvalWait))
				closedSnap := e.snapshotGlobalApprovalsState()
				if len(closedSnap.AutoQueued) != 0 || closedSnap.Terminal["ix:ix_202_already"].At == 0 || !closedSnap.Terminal["ix:ix_202_already"].Conflict {
					t.Fatalf("expected clean conflict Terminal retirement: %+v", closedSnap)
				}
			})
		}
	})

	t.Run("persist_failure_recovers_without_manual_card_or_post_restart_replay", func(t *testing.T) {
		p := newGlobalApprovalPersona()
		ix := makeLocalBashPermission("ix_p105_fail", "worker", "/tmp", "codex", "echo p105", "sandbox")
		p.interactions = []persona.Interaction{ix}
		p.resolveErr = &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: http.StatusConflict, Cause: persona.ErrInteractionQueued, QueuePreexisting: true}

		bot := &monitorFakeBot{}
		e, st, cfg := newMonitorTestEngine(t, bot, p)
		cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions

		var resolveCalls atomic.Int32
		p.resolveIxHook = func(string) {
			resolveCalls.Add(1)
			// Corrupt degrade counter KV right as ResolveInteraction returns so MutateApprovalsFenced
			// fails on write while read-only e.approvals(nil) still succeeds!
			_ = st.SetKV(store.ApprovalDegradeCounts, "{corrupt")
		}

		base := time.Now().Add(permissionGracePeriod)
		e.nowFn = func() time.Time { return base }
		e.RunPermissionAutoApprovePass(t.Context(), base)
		if resolveCalls.Load() != 1 {
			t.Fatalf("expected 1 resolve call, got %d", resolveCalls.Load())
		}

		// Store write is STILL broken on the next tick: must NOT emit a clickable manual card and must NOT replay!
		t1 := base.Add(30 * time.Second)
		e.nowFn = func() time.Time { return t1 }
		e.RunPermissionAutoApprovePass(t.Context(), t1)
		e.RunMonitorTick(t.Context(), t1)
		if resolveCalls.Load() != 1 || botCardCount(bot) != 0 {
			t.Fatalf("persist failure leaked manual card or replayed: calls=%d cards=%d", resolveCalls.Load(), botCardCount(bot))
		}

		// Store recovers -> next tick flushes pendingAutoQueuedPersist durably into SQLite!
		if err := st.SetKV(store.ApprovalDegradeCounts, "{}"); err != nil {
			t.Fatal(err)
		}
		t2 := base.Add(time.Minute)
		e.nowFn = func() time.Time { return t2 }
		e.RunMonitorTick(t.Context(), t2)
		if !e.snapshotGlobalApprovalsState().AutoQueued["ix:ix_p105_fail"].Preexisting {
			t.Fatalf("expected Preexisting guard flushed after store recovery: %+v", e.snapshotGlobalApprovalsState().AutoQueued)
		}

		// Restart engine on the same store -> zero replay and zero manual cards even past approvalWait!
		reopened, err := store.Open(st.Path())
		if err != nil {
			t.Fatal(err)
		}
		e = NewEngine(cfg, reopened, p, bot, nil)
		t3 := base.Add(2 * approvalWait)
		e.nowFn = func() time.Time { return t3 }
		e.RunPermissionAutoApprovePass(t.Context(), t3)
		e.RunMonitorTick(t.Context(), t3)
		if resolveCalls.Load() != 1 || botCardCount(bot) != 0 {
			t.Fatalf("post-recovery restart replayed or emitted manual card: calls=%d cards=%d", resolveCalls.Load(), botCardCount(bot))
		}
	})
}

func TestActiveTurnRotationQ1ToQ2ConcurrentNoHijackOrDeadlock(t *testing.T) {
	// P1-06: While task is STILL ACTIVE (rec.Status == "running"), rotating q1 -> q2 must never
	// let global poll hijack an already-sent active-turn q2 card back to q1's message ID.
	t.Run("active_task_still_running_q1_to_q2_concurrent_preserves_readonly", func(t *testing.T) {
		p := newGlobalApprovalPersona()
		q1 := persona.Interaction{
			ID:        "q_act_1",
			SessionID: "ses_act_rot",
			Kind:      "question",
			Questions: []map[string]any{{"question": "活跃任务并发换号测试", "options": []any{map[string]any{"label": "同意"}}}},
		}
		p.interactions = []persona.Interaction{q1}
		p.resolveErr = &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: http.StatusConflict, Cause: persona.ErrInteractionConflict}

		bot := &monitorFakeBot{sentCh: make(chan fakeCardEvent, 8), patchedCh: make(chan fakeCardEvent, 8)}
		e, st, cfg := newMonitorTestEngine(t, bot, p)
		cfg.AllowGroupAt = true
		cfg.AllowedGroupIDs = []string{"oc_group_act"}

		rec := &store.TaskRecord{TaskID: "tsk_act_rot", ChatID: "oc_group_act", Status: "running", PersonaSessionID: "ses_act_rot"}
		if err := st.UpsertTask(*rec); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()

		// Step 1: Live 409 on q1 in active group task.
		done1 := make(chan bool, 1)
		go func() { done1 <- e.handlePendingInteractions(ctx, rec, map[string]bool{}, "") }()
		ev1 := waitCardEvent(t, bot.sentCh, time.Second, "q1 active card")
		if err := e.HandleCardAction(ctx, CardAction{
			EventID: "ev_act_q1", Kind: "answer", QuestionID: "q_act_1",
			SenderOpenID: "ou_owner", ChatID: "oc_group_act", MessageID: ev1.msgID, Label: "同意",
		}); !approvalConflict(err) || <-done1 {
			t.Fatalf("expected live 409 on q1: %v", err)
		}
		_ = waitCardEvent(t, bot.patchedCh, time.Second, "q1 conflict patch")

		// Step 2: Keep task RUNNING (do NOT finish it!), rotate q1 -> q2, and run active-turn
		// handlePendingInteractions + global RunMonitorTick concurrently!
		rec.Status = "running"
		if err := st.UpsertTask(*rec); err != nil {
			t.Fatal(err)
		}
		q2 := q1
		q2.ID = "q_act_2"
		p.mu.Lock()
		p.interactions = []persona.Interaction{q2}
		p.resolveErr = nil
		p.mu.Unlock()

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			e.handlePendingInteractions(ctx, rec, map[string]bool{}, "")
		}()
		go func() {
			defer wg.Done()
			e.RunMonitorTick(ctx, time.Now().Add(time.Minute))
		}()
		waitWG(t, &wg, 5*time.Second, "active turn + global poll q1->q2 rotation")

		snap := e.snapshotGlobalApprovalsState()
		rot, ok := snap.Items["ix:q_act_2"]
		if !ok || !rot.isReadOnlyLiveConflict() || rot.CardMsgID != ev1.msgID || botCardCount(bot) != 1 {
			t.Fatalf("active-turn q1->q2 rotation failed or spammed new card: ok=%v rot=%+v cards=%d", ok, rot, botCardCount(bot))
		}
	})

	t.Run("active_task_already_sent_q2_global_poll_does_not_hijack_to_q1", func(t *testing.T) {
		p := newGlobalApprovalPersona()
		q1 := persona.Interaction{
			ID:        "q_hijack_1",
			SessionID: "ses_hijack",
			Kind:      "question",
			Questions: []map[string]any{{"question": "防劫持测试", "options": []any{map[string]any{"label": "执行"}}}},
		}
		q2 := q1
		q2.ID = "q_hijack_2"
		p.interactions = []persona.Interaction{q2}
		var resolveCalls atomic.Int32
		p.resolveIxHook = func(id string) {
			if id == "q_hijack_2" {
				resolveCalls.Add(1)
			}
		}

		bot := &monitorFakeBot{sentCh: make(chan fakeCardEvent, 4), patchedCh: make(chan fakeCardEvent, 4)}
		e, st, cfg := newMonitorTestEngine(t, bot, p)
		cfg.AllowGroupAt = true
		cfg.AllowedGroupIDs = []string{"oc_group_hijack"}

		rec := &store.TaskRecord{TaskID: "tsk_hijack", ChatID: "oc_group_hijack", Status: "running", PersonaSessionID: "ses_hijack"}
		if err := st.UpsertTask(*rec); err != nil {
			t.Fatal(err)
		}

		// Seed an originally CLICKABLE tracked q1 (NOT read-only conflict!) with matching fingerprint.
		// Active-turn handlePendingInteractions must NOT silently hijack/migrate clickable q1 without patching;
		// once active turn sends q2 into pendingQ, global poll must NOT overwrite q2 back to q1, and the real
		// card callback must submit to Hub cleanly.
		fp := interactionFingerprint(q1)
		seed := globalApprovalsState{
			Items: map[string]globalApprovalRecord{
				"ix:q_hijack_1": {
					Key:               "ix:q_hijack_1",
					Kind:              "interaction",
					QuestionID:        "q_hijack_1",
					Title:             "防劫持测试",
					ChatID:            "oc_owner",
					CardMsgID:         "om_clickable_q1",
					ConversationID:    "ses_hijack",
					Fingerprint:       fp,
					LoopBreakEligible: true,
					Options:           []string{"执行"},
					SentAt:            time.Now(),
				},
			},
		}
		raw, _ := json.Marshal(seed)
		if err := st.SetKV(globalApprovalsKVKey, string(raw)); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		turnDone := make(chan bool, 1)
		go func() {
			turnDone <- e.handlePendingInteractions(ctx, rec, map[string]bool{}, "")
		}()
		ev2 := waitCardEvent(t, bot.sentCh, time.Second, "q2 active card")

		// Now global poll runs with [q2] (q1 gone): MUST NOT migrate q1 -> q2 over pendingQ["q_hijack_2"]!
		e.RunMonitorTick(ctx, time.Now().Add(time.Minute))
		if item, hijacked := e.snapshotGlobalApprovalsState().Items["ix:q_hijack_2"]; hijacked {
			t.Fatalf("global poll hijacked active-turn q2 back to q1 card: %+v", item)
		}

		// Real callback clicks q2's newly sent card -> submits to Hub via real resolveDetachedAnswer!
		if err := e.HandleCardAction(ctx, CardAction{
			EventID: "ev_hijack_click_q2", Kind: "answer", QuestionID: "q_hijack_2",
			SenderOpenID: "ou_owner", ChatID: "oc_group_hijack", MessageID: ev2.msgID, Label: "执行",
		}); err != nil {
			t.Fatalf("clicking active-turn q2 card failed after global poll: %v", err)
		}
		select {
		case ok := <-turnDone:
			if !ok || resolveCalls.Load() != 1 {
				t.Fatalf("expected active turn resolved on Hub: ok=%v calls=%d", ok, resolveCalls.Load())
			}
		case <-time.After(2 * time.Second):
			t.Fatal("active task deadlocked waiting for q2 answer")
		}
	})
}

func TestAutoQueuedCapacityConcurrentRaceNeverExceeds2048(t *testing.T) {
	// P2-07: At 2047 in-flight AutoQueued guards, concurrent fast poll + global poll racing
	// for 2 brand-new items (2048th & 2049th) must atomically admit at most 1 (never 2049)
	// and hand the other off to a manual confirmation card.
	ixA := makeLocalBashPermission("ix_slot_2048", "worker", "/tmp", "codex", "echo 2048", "sandbox")
	ixB := makeLocalBashPermission("ix_slot_2049", "worker", "/tmp", "codex", "echo 2049", "sandbox")
	ixA.CreatedAt = time.Now().Add(-time.Minute).Format(time.RFC3339)
	ixB.CreatedAt = time.Now().Add(-time.Minute).Format(time.RFC3339)

	// Seed 2047 live in-flight interactions plus 2 brand-new matching interactions so
	// retireAbsentAutoQueued keeps all 2047 guards live while fast + global polls race.
	allInteractions := make([]persona.Interaction, 0, maxApprovalTerminals+1)
	for i := 1; i <= maxApprovalTerminals-1; i++ {
		item := makeLocalBashPermission(fmt.Sprintf("seed_%04d", i), "worker", "/tmp", "codex", fmt.Sprintf("echo %04d", i), "sandbox")
		item.CreatedAt = time.Now().Add(-time.Minute).Format(time.RFC3339)
		allInteractions = append(allInteractions, item)
	}
	allInteractions = append(allInteractions, ixA, ixB)
	interactionsJSON, err := json.Marshal(map[string]any{"interactions": allInteractions})
	if err != nil {
		t.Fatal(err)
	}

	var resolveCalls atomic.Int32
	enteredResolve := make(chan struct{}, 4)
	releaseResolve := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseResolve) }) }

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/interactions":
			w.Write(interactionsJSON)
		case "GET /api/v1/tasks":
			w.Write([]byte(`{"tasks":[]}`))
		case "GET /api/v1/sessions":
			w.Write([]byte(`{"sessions":[]}`))
		case "GET /api/v1/task-plans":
			w.Write([]byte(`{"plans":[]}`))
		default:
			if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/interactions/") {
				resolveCalls.Add(1)
				select {
				case enteredResolve <- struct{}{}:
				default:
				}
				select {
				case <-releaseResolve:
				case <-r.Context().Done():
				}
				w.WriteHeader(http.StatusAccepted)
				w.Write([]byte(`{"ok":true,"queued":true}`))
				return
			}
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	defer release()
	t.Cleanup(release)

	client, err := persona.NewClient(server.URL, "test")
	if err != nil {
		t.Fatal(err)
	}
	client.HTTP.Transport = server.Client().Transport
	bot := &monitorFakeBot{}
	e, st, cfg := newMonitorTestEngine(t, bot, client)
	cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions

	base := time.Now().Add(permissionGracePeriod)
	e.nowFn = func() time.Time { return base }

	// Seed 2047 unexpired in-flight AutoQueued entries.
	seed := globalApprovalsState{
		Items:      map[string]globalApprovalRecord{},
		AutoQueued: make(map[string]autoQueuedApproval, maxApprovalTerminals-1),
	}
	for i := 1; i <= maxApprovalTerminals-1; i++ {
		seed.AutoQueued[fmt.Sprintf("ix:seed_%04d", i)] = autoQueuedApproval{QueuedAt: base, Probes: 1}
	}
	raw, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetKV(globalApprovalsKVKey, string(raw)); err != nil {
		t.Fatal(err)
	}

	// Deterministic overlap: start fast poll first so it acquires slot #2048 and blocks inside
	// ResolveInteraction; THEN run global poll while fast poll is STILL holding the in-flight
	// reservation so global poll deterministically hits backpressure and sends 1 manual card.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		e.RunPermissionAutoApprovePass(t.Context(), base)
	}()

	select {
	case <-enteredResolve:
	case <-time.After(3 * time.Second):
		t.Fatal("admitted auto-approve request did not reach ResolveInteraction")
	}

	globalDone := make(chan int, 1)
	go func() {
		globalDone <- e.RunMonitorTick(t.Context(), base)
	}()
	select {
	case <-globalDone:
	case <-time.After(3 * time.Second):
		t.Fatal("global poll did not complete while fast poll held 2048th reservation")
	}

	release()
	waitWG(t, &wg, 5*time.Second, "fast poll after releasing 2048th reservation")

	// Run one clean global tick to verify steady state.
	e.RunMonitorTick(t.Context(), base.Add(time.Second))

	snap := e.snapshotGlobalApprovalsState()
	if len(snap.AutoQueued) != maxApprovalTerminals {
		t.Fatalf("AutoQueued capacity breached or underfilled: got %d, want %d", len(snap.AutoQueued), maxApprovalTerminals)
	}
	if resolveCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 admitted auto-approve POST across concurrent polls, got %d", resolveCalls.Load())
	}
	if len(snap.Items) != 1 || botCardCount(bot) != 1 {
		t.Fatalf("expected rejected 2049th item handed off to 1 manual card: items=%d cards=%d", len(snap.Items), botCardCount(bot))
	}

	t.Run("error_releases_reservation_for_next_item", func(t *testing.T) {
		p := newGlobalApprovalPersona()
		ixFail := makeLocalBashPermission("ix_slot_err", "worker", "/tmp", "codex", "echo err", "sandbox")
		ixNext := makeLocalBashPermission("ix_slot_next", "worker", "/tmp", "codex", "echo next", "sandbox")
		list := make([]persona.Interaction, 0, maxApprovalTerminals+1)
		for i := 1; i <= maxApprovalTerminals-1; i++ {
			list = append(list, makeLocalBashPermission(fmt.Sprintf("seed_rel_%04d", i), "worker", "/tmp", "codex", fmt.Sprintf("echo %d", i), "sandbox"))
		}
		list = append(list, ixFail)
		p.interactions = list
		p.resolveErr = &persona.APIError{Kind: persona.ErrKindHTTP5xx, StatusCode: http.StatusInternalServerError}

		bot2 := &monitorFakeBot{}
		e2, st2, cfg2 := newMonitorTestEngine(t, bot2, p)
		cfg2.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions
		t0 := time.Now().Add(permissionGracePeriod)
		e2.nowFn = func() time.Time { return t0 }

		seed2 := globalApprovalsState{
			Items:      map[string]globalApprovalRecord{},
			AutoQueued: make(map[string]autoQueuedApproval, maxApprovalTerminals-1),
		}
		for i := 1; i <= maxApprovalTerminals-1; i++ {
			seed2.AutoQueued[fmt.Sprintf("ix:seed_rel_%04d", i)] = autoQueuedApproval{QueuedAt: t0, Probes: 1}
		}
		raw2, _ := json.Marshal(seed2)
		if err := st2.SetKV(globalApprovalsKVKey, string(raw2)); err != nil {
			t.Fatal(err)
		}

		// ix_slot_err claims slot #2048, fails with 500, and MUST release its reservation.
		e2.RunPermissionAutoApprovePass(t.Context(), t0)
		if len(e2.snapshotGlobalApprovalsState().AutoQueued) != maxApprovalTerminals-1 {
			t.Fatalf("expected 2047 guards after failed resolve, got %d", len(e2.snapshotGlobalApprovalsState().AutoQueued))
		}

		// Next item ix_slot_next MUST be able to claim the released 2048th slot!
		p.mu.Lock()
		p.interactions = append(list[:maxApprovalTerminals-1], ixNext)
		p.resolveErr = persona.ErrInteractionQueued
		p.mu.Unlock()
		e2.RunPermissionAutoApprovePass(t.Context(), t0.Add(time.Second))
		if len(e2.snapshotGlobalApprovalsState().AutoQueued) != maxApprovalTerminals {
			t.Fatalf("expected released 2048th slot reused by next item, got %d", len(e2.snapshotGlobalApprovalsState().AutoQueued))
		}
	})
}

func TestNoDMGroupPlanRestartFirstClickBackfillsConvAndAvoidsFalseClose(t *testing.T) {
	// P2-08: Without a verified DM, (A) post-restart first click on a per-conversation group plan
	// discovers ConversationID via per-conversation fallback and saves it on live 409;
	// (B) an unowned read-only group plan conflict is NOT falsely closed when only unrelated
	// conversations are queried, and backfills ConversationID before !canPushNewCards skips push.
	t.Run("restart_first_click_discovers_per_conv_plan_and_closes_later", func(t *testing.T) {
		p := newGlobalApprovalPersona()
		p.plansByConv = map[string][]persona.TaskPlan{
			"":             {makePendingPlan("p_unrelated", "ses_unrelated", "无关计划", "")},
			"ses_grp_p208": {makePendingPlan("p_grp_p208", "ses_grp_p208", "分会话群计划", "")},
		}
		p.startErr = &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: http.StatusConflict, Cause: persona.ErrPlanStillPending}

		bot := &monitorFakeBot{}
		e, st, cfg := newMonitorTestEngine(t, bot, p)
		cfg.OwnerChatID = ""
		if err := st.SetKV(commandP2PChatIDKey, ""); err != nil {
			t.Fatal(err)
		}
		cfg.AllowGroupAt = true
		cfg.AllowedGroupIDs = []string{"oc_group_p208"}

		// Record historical group task in store (as if bridge restarted after the card was sent).
		if err := st.UpsertTask(store.TaskRecord{
			TaskID: "tsk_p208", ChatID: "oc_group_p208", Status: "done", PersonaSessionID: "ses_grp_p208",
			UpdatedAt: time.Now().Add(-time.Hour),
		}); err != nil {
			t.Fatal(err)
		}

		// Detached/post-restart first click on group plan card -> live 409.
		err := e.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_p208_click", Kind: "answer", QuestionID: "plan:p_grp_p208",
			SenderOpenID: "ou_owner", ChatID: "oc_group_p208", MessageID: "om_old_grp_plan", Label: "确认启动计划",
		})
		if !errors.Is(err, persona.ErrPlanStillPending) {
			t.Fatalf("expected ErrPlanStillPending, got %v", err)
		}
		rec := e.snapshotGlobalApprovalsState().Items["plan:p_grp_p208"]
		if rec.ConversationID != "ses_grp_p208" || !rec.isReadOnlyLiveConflict() {
			t.Fatalf("expected ConversationID discovered on restart first click: %+v", rec)
		}

		// Tick while live: zero background cards leaked to group.
		now := time.Now().Add(time.Minute)
		e.RunMonitorTick(t.Context(), now)
		if botCardCount(bot) != 0 || len(e.snapshotGlobalApprovalsState().Items) != 1 {
			t.Fatalf("unexpected push or early closure: cards=%d items=%+v", botCardCount(bot), e.snapshotGlobalApprovalsState().Items)
		}

		// Plan completes in ses_grp_p208 -> next tick closes cleanly into Terminal.
		p.mu.Lock()
		p.plansByConv["ses_grp_p208"] = []persona.TaskPlan{{ID: "p_grp_p208", ConversationID: "ses_grp_p208", State: "completed"}}
		p.mu.Unlock()
		e.RunMonitorTick(t.Context(), now.Add(time.Minute))
		closed := e.snapshotGlobalApprovalsState()
		if len(closed.Items) != 0 || closed.Terminal["plan:p_grp_p208"].At == 0 || botCardCount(bot) != 0 {
			t.Fatalf("expected clean closure without DM: items=%+v terminal=%+v cards=%d", closed.Items, closed.Terminal, botCardCount(bot))
		}
	})

	t.Run("unowned_group_plan_not_falsely_closed_by_unrelated_conv_and_backfills_without_dm", func(t *testing.T) {
		p := newGlobalApprovalPersona()
		p.sessions = []persona.SessionSummary{{ID: "ses_unrelated_asst", Assistant: true}}
		p.plansByConv = map[string][]persona.TaskPlan{
			"":                   {makePendingPlan("p_other", "ses_unrelated_asst", "无关计划", "")},
			"ses_unrelated_asst": {makePendingPlan("p_other", "ses_unrelated_asst", "无关计划", "")},
		}

		bot := &monitorFakeBot{}
		e, st, cfg := newMonitorTestEngine(t, bot, p)
		cfg.OwnerChatID = ""
		if err := st.SetKV(commandP2PChatIDKey, ""); err != nil {
			t.Fatal(err)
		}
		cfg.AllowGroupAt = true
		cfg.AllowedGroupIDs = []string{"oc_group_p208b"}

		// Seed existing read-only group plan conflict missing ConversationID.
		seed := globalApprovalsState{
			Items: map[string]globalApprovalRecord{
				"plan:p_unowned": {
					Key:                 "plan:p_unowned",
					Kind:                "plan",
					QuestionID:          "plan:p_unowned",
					Title:               "缺归属群计划",
					ChatID:              "oc_group_p208b",
					CardMsgID:           "om_unowned_plan",
					RequiresClientClick: true,
					DegradeReason:       "conflict",
					SentAt:              time.Now(),
				},
			},
		}
		raw, _ := json.Marshal(seed)
		if err := st.SetKV(globalApprovalsKVKey, string(raw)); err != nil {
			t.Fatal(err)
		}

		// Poll 1: Only unrelated assistant conversation queried -> MUST NOT falsely close plan:p_unowned!
		now := time.Now().Add(time.Minute)
		e.RunMonitorTick(t.Context(), now)
		if _, alive := e.snapshotGlobalApprovalsState().Items["plan:p_unowned"]; !alive {
			t.Fatalf("unrelated conversation query falsely closed unowned group plan: %+v", e.snapshotGlobalApprovalsState())
		}

		// Poll 2: Plan becomes visible in its conversation via a >24h old store task (advance poll
		// clock by +48h since store.UpsertTask stamps UpdatedAt = time.Now()) -> backfills
		// ConversationID even with targetChat == "", without leaking any new card!
		if err := st.UpsertTask(store.TaskRecord{
			TaskID: "tsk_p208b", ChatID: "oc_group_p208b", Status: "done", PersonaSessionID: "ses_grp_owner",
		}); err != nil {
			t.Fatal(err)
		}
		futureNow := time.Now().Add(48 * time.Hour)
		e.nowFn = func() time.Time { return futureNow }
		p.mu.Lock()
		p.plansByConv["ses_grp_owner"] = []persona.TaskPlan{makePendingPlan("p_unowned", "ses_grp_owner", "缺归属群计划", "")}
		p.mu.Unlock()
		e.RunMonitorTick(t.Context(), futureNow)
		backfilled := e.snapshotGlobalApprovalsState().Items["plan:p_unowned"]
		if backfilled.ConversationID != "ses_grp_owner" || botCardCount(bot) != 0 {
			t.Fatalf("expected ConversationID backfilled for >24h task without DM and 0 new cards: rec=%+v cards=%d", backfilled, botCardCount(bot))
		}

		// Poll 3: Also verify an unowned group plan discovered ALREADY completed in its conversation
		// closes directly into Terminal on the exact same tick without leaking any card!
		seedCompleted := globalApprovalsState{
			Items: map[string]globalApprovalRecord{
				"plan:p_unowned_done": {
					Key:                 "plan:p_unowned_done",
					Kind:                "plan",
					QuestionID:          "plan:p_unowned_done",
					Title:               "已完成无归属群计划",
					ChatID:              "oc_group_p208b",
					CardMsgID:           "om_unowned_done",
					RequiresClientClick: true,
					DegradeReason:       "conflict",
					SentAt:              futureNow,
				},
			},
		}
		rawDone, _ := json.Marshal(seedCompleted)
		if err := st.SetKV(globalApprovalsKVKey, string(rawDone)); err != nil {
			t.Fatal(err)
		}
		p.mu.Lock()
		p.plansByConv["ses_grp_owner"] = []persona.TaskPlan{{ID: "p_unowned_done", ConversationID: "ses_grp_owner", State: "completed"}}
		p.mu.Unlock()
		e.RunMonitorTick(t.Context(), futureNow.Add(time.Minute))
		closedDone := e.snapshotGlobalApprovalsState()
		if len(closedDone.Items) != 0 || closedDone.Terminal["plan:p_unowned_done"].At == 0 || botCardCount(bot) != 0 {
			t.Fatalf("expected already-completed unowned group plan closed immediately: items=%+v terminal=%+v cards=%d", closedDone.Items, closedDone.Terminal, botCardCount(bot))
		}
	})
}

func TestTopicTextReplyLiveConflictPreservesContextAndRotation(t *testing.T) {
	// P2-09: Replying via text in a group topic thread (tryAnswerPendingByTask) on live 409
	// must preserve ConversationID, Fingerprint, and LoopBreakEligible for both group questions
	// and group plans, enabling q1 -> q2 rotation to keep read-only binding.
	p := newGlobalApprovalPersona()
	q1 := persona.Interaction{
		ID:        "q_txt_1",
		SessionID: "ses_txt_1",
		Kind:      "question",
		Questions: []map[string]any{{"question": "话题文字回复冲突测试", "options": []any{map[string]any{"label": "确认"}}}},
	}
	p.interactions = []persona.Interaction{q1}
	p.plansByConv = map[string][]persona.TaskPlan{
		"ses_txt_1": {makePendingPlan("p_txt_1", "ses_txt_1", "话题文字回复计划", "")},
	}
	p.resolveErr = &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: http.StatusConflict, Cause: persona.ErrInteractionConflict}
	p.startErr = &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: http.StatusConflict, Cause: persona.ErrPlanStillPending}

	bot := &monitorFakeBot{sentCh: make(chan fakeCardEvent, 8), patchedCh: make(chan fakeCardEvent, 8)}
	e, st, cfg := newMonitorTestEngine(t, bot, p)
	cfg.AllowGroupAt = true
	cfg.AllowedGroupIDs = []string{"oc_group_txt"}

	rec := &store.TaskRecord{TaskID: "tsk_txt", ChatID: "oc_group_txt", Status: "running", PersonaSessionID: "ses_txt_1"}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	// 1) Group question answered via topic text reply -> live 409.
	doneIx := make(chan bool, 1)
	go func() { doneIx <- e.handlePendingInteractions(ctx, rec, map[string]bool{}, "") }()
	evIx := waitCardEvent(t, bot.sentCh, time.Second, "group q card for text reply")
	if !e.tryAnswerPendingByTask(rec.TaskID, "确认") {
		t.Fatal("tryAnswerPendingByTask failed to match pending question")
	}
	<-doneIx
	_ = waitCardEvent(t, bot.patchedCh, time.Second, "group q text reply conflict patch")

	// 2) Group plan answered via topic text reply -> live 409.
	donePlan := make(chan bool, 1)
	go func() { donePlan <- e.handlePendingPlans(ctx, rec, map[string]bool{}, "") }()
	_ = waitCardEvent(t, bot.sentCh, time.Second, "group plan card for text reply")
	if !e.tryAnswerPendingByTask(rec.TaskID, "确认启动计划") {
		t.Fatal("tryAnswerPendingByTask failed to match pending plan")
	}
	<-donePlan
	_ = waitCardEvent(t, bot.patchedCh, time.Second, "group plan text reply conflict patch")

	snap := e.snapshotGlobalApprovalsState()
	ixRec := snap.Items["ix:q_txt_1"]
	plRec := snap.Items["plan:p_txt_1"]
	if ixRec.ConversationID != "ses_txt_1" || ixRec.Fingerprint == "" || !ixRec.LoopBreakEligible || !ixRec.isReadOnlyLiveConflict() {
		t.Fatalf("topic text reply lost question conflict context: %+v", ixRec)
	}
	if plRec.ConversationID != "ses_txt_1" || !plRec.isReadOnlyLiveConflict() {
		t.Fatalf("topic text reply lost plan ConversationID: %+v", plRec)
	}

	// 3) Rotate q_txt_1 -> q_txt_2 and verify read-only binding stays on evIx.msgID with zero new card.
	rec.Status = "done"
	if err := st.UpsertTask(*rec); err != nil {
		t.Fatal(err)
	}
	q2 := q1
	q2.ID = "q_txt_2"
	p.mu.Lock()
	p.interactions = []persona.Interaction{q2}
	p.mu.Unlock()
	e.RunMonitorTick(t.Context(), time.Now().Add(time.Minute))
	rot := e.snapshotGlobalApprovalsState().Items["ix:q_txt_2"]
	if !rot.isReadOnlyLiveConflict() || rot.CardMsgID != evIx.msgID || botCardCount(bot) != 2 {
		t.Fatalf("q1->q2 rotation after topic text reply failed: rot=%+v cards=%d", rot, botCardCount(bot))
	}
}

func TestConflictNoticePendingPersistsAcrossRestart(t *testing.T) {
	// P2-10: ConflictNoticePending is persisted in globalApprovalRecord so after restart:
	// (A) if conflict is still live, next tick patches the conflict notice and clears the flag;
	// (B) if externally closed while down, next tick patches the closed card directly without sending stale notice.
	for _, closedWhileDown := range []bool{false, true} {
		name := "still_live_recovers_conflict_notice"
		if closedWhileDown {
			name = "closed_while_down_skips_stale_conflict_notice"
		}
		t.Run(name, func(t *testing.T) {
			p := newGlobalApprovalPersona()
			p.interactions = []persona.Interaction{{
				ID:        "ix_p210",
				SessionID: "ses_p210",
				Kind:      "question",
				Questions: []map[string]any{{"question": "重启补刷冲突提示测试", "options": []any{map[string]any{"label": "同意"}}}},
			}}
			p.resolveErr = &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: http.StatusConflict, Cause: persona.ErrInteractionConflict}

			bot := &monitorFakeBot{sentCh: make(chan fakeCardEvent, 4)}
			e, st, cfg := newMonitorTestEngine(t, bot, p)
			e.patchRetryDelay = time.Millisecond
			cfg.AllowGroupAt = true
			cfg.AllowedGroupIDs = []string{"oc_group_p210"}

			rec := &store.TaskRecord{TaskID: "tsk_p210", ChatID: "oc_group_p210", Status: "running", PersonaSessionID: "ses_p210"}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			done := make(chan bool, 1)
			go func() { done <- e.handlePendingInteractions(ctx, rec, map[string]bool{}, "") }()
			ev := waitCardEvent(t, bot.sentCh, time.Second, "p210 card")

			bot.mu.Lock()
			bot.failPatchErr = errors.New("temporary lark outage")
			bot.mu.Unlock()
			if err := e.HandleCardAction(ctx, CardAction{
				EventID: "ev_p210", Kind: "answer", QuestionID: "ix_p210",
				SenderOpenID: "ou_owner", ChatID: "oc_group_p210", MessageID: ev.msgID, Label: "同意",
			}); !approvalConflict(err) || <-done {
				t.Fatalf("expected live 409: %v", err)
			}

			persisted := e.snapshotGlobalApprovalsState().Items["ix:ix_p210"]
			if !persisted.ConflictNoticePending || persisted.ConflictNotice == "" {
				t.Fatalf("expected ConflictNoticePending persisted on patch failure: %+v", persisted)
			}

			// Simulate cold restart (new Engine with empty in-memory pendingResolvedPatches).
			reopened, err := store.Open(st.Path())
			if err != nil {
				t.Fatal(err)
			}
			bot.mu.Lock()
			bot.failPatchErr = nil
			bot.mu.Unlock()
			if closedWhileDown {
				p.mu.Lock()
				p.interactions = nil
				p.mu.Unlock()
			}

			e2 := NewEngine(cfg, reopened, p, bot, nil)
			e2.RunMonitorTick(t.Context(), time.Now().Add(time.Minute))

			bot.mu.Lock()
			patchCount := len(bot.patchedCards)
			var lastJSON string
			if patchCount > 0 {
				lastJSON = marshalBridgeCardUnescaped(t, bot.patchedCards[patchCount-1])
			}
			bot.mu.Unlock()

			if closedWhileDown {
				snap := e2.snapshotGlobalApprovalsState()
				if len(snap.Items) != 0 || snap.Terminal["ix:ix_p210"].At == 0 || patchCount != 1 || strings.Contains(lastJSON, "状态已变更") || !strings.Contains(lastJSON, "原确认已失效或结果无法确认") {
					t.Fatalf("closed-while-down should patch closed card once without stale notice: patches=%d body=%s snap=%+v", patchCount, lastJSON, snap)
				}
			} else {
				after := e2.snapshotGlobalApprovalsState().Items["ix:ix_p210"]
				if after.ConflictNoticePending || patchCount != 1 || !strings.Contains(lastJSON, "状态已变更") || !strings.Contains(lastJSON, "提交结果尚未确认") {
					t.Fatalf("still-live restart did not recover conflict notice: patches=%d body=%s rec=%+v", patchCount, lastJSON, after)
				}
			}
		})
	}
}

func TestApprovalStateVersionRoundTripAndRollbackPreconditions(t *testing.T) {
	// P2-11: Verify legacy <-> new JSON schema compatibility and rollback preconditions.
	type legacyApprovalTerminal struct {
		At       int64  `json:"at"`
		Conflict bool   `json:"conflict,omitempty"`
		CardRef  string `json:"card_ref,omitempty"`
	}
	type legacyApprovalRecord struct {
		Key                 string    `json:"key"`
		Kind                string    `json:"kind"`
		QuestionID          string    `json:"question_id,omitempty"`
		Title               string    `json:"title"`
		ChatID              string    `json:"chat_id"`
		CardMsgID           string    `json:"card_msg_id,omitempty"`
		AlreadySubmitted    bool      `json:"already_submitted,omitempty"`
		RequiresClientClick bool      `json:"requires_client_click,omitempty"`
		DegradeReason       string    `json:"degrade_reason,omitempty"`
		SentAt              time.Time `json:"sent_at"`
	}
	type legacyApprovalsState struct {
		Terminal    map[string]legacyApprovalTerminal `json:"terminal,omitempty"`
		PatchReview []string                          `json:"patch_review,omitempty"`
		Rounds      []*roundLock                      `json:"rounds,omitempty"`
		Items       map[string]legacyApprovalRecord   `json:"items"`
	}

	now := time.Now().UTC().Truncate(time.Second)

	// 1. Drained state (rollback precondition satisfied: AutoQueued empty, no waiting/conflict-pending items)
	// survives legacy unmarshal -> marshal -> new unmarshal without losing Terminal/Items/Rounds.
	drained := globalApprovalsState{
		Terminal: map[string]approvalTerminal{"ix:closed_1": {At: now.Unix(), Conflict: true}},
		Rounds:   []*roundLock{{Task: "tsk_1", Round: "r#1", Submitted: now, Receipt: "delivered"}},
		Items: map[string]globalApprovalRecord{
			"ix:live_1": {Key: "ix:live_1", Kind: "interaction", QuestionID: "live_1", Title: "常规卡", ChatID: "oc_owner", CardMsgID: "om_1", SentAt: now},
		},
	}
	rawDrained, err := json.Marshal(drained)
	if err != nil {
		t.Fatal(err)
	}
	var asLegacy legacyApprovalsState
	if err := json.Unmarshal(rawDrained, &asLegacy); err != nil {
		t.Fatalf("legacy unmarshal failed on drained new state: %v", err)
	}
	rawBack, err := json.Marshal(asLegacy)
	if err != nil {
		t.Fatal(err)
	}
	var restored globalApprovalsState
	if err := json.Unmarshal(rawBack, &restored); err != nil {
		t.Fatalf("new unmarshal failed after legacy round-trip: %v", err)
	}
	if restored.Terminal["ix:closed_1"].At != now.Unix() || !restored.Terminal["ix:closed_1"].Conflict || restored.Items["ix:live_1"].CardMsgID != "om_1" || len(restored.Rounds) != 1 {
		t.Fatalf("drained rollback round-trip lost core state: %+v", restored)
	}

	// 2. Non-drained state (AutoQueued non-empty, AutoQueuedOrigin waiting card, ConflictNoticePending)
	// explicitly demonstrates why legacy writeback drops unknown fields — validating the documented
	// rollback precondition (drain AutoQueued & waiting/pending-notice items before downgrading).
	undrained := globalApprovalsState{
		AutoQueued: map[string]autoQueuedApproval{"ix:q_active": {QueuedAt: now, Probes: 1, Preexisting: true}},
		Items: map[string]globalApprovalRecord{
			"ix:wait_1": {Key: "ix:wait_1", Kind: "interaction", QuestionID: "wait_1", Title: "等待卡", ChatID: "oc_owner", CardMsgID: "om_w", AlreadySubmitted: true, AutoQueuedOrigin: true, AutoQueuedProbes: 1, ConflictNoticePending: true, SentAt: now},
		},
	}
	rawUndrained, _ := json.Marshal(undrained)
	var legacyDrop legacyApprovalsState
	if err := json.Unmarshal(rawUndrained, &legacyDrop); err != nil {
		t.Fatal(err)
	}
	rawDropped, _ := json.Marshal(legacyDrop)
	var afterDrop globalApprovalsState
	if err := json.Unmarshal(rawDropped, &afterDrop); err != nil {
		t.Fatal(err)
	}
	if len(afterDrop.AutoQueued) != 0 || afterDrop.Items["ix:wait_1"].AutoQueuedOrigin || afterDrop.Items["ix:wait_1"].ConflictNoticePending {
		t.Fatalf("expected simulated legacy writeback to drop new extension fields: %+v", afterDrop)
	}
	if !afterDrop.Items["ix:wait_1"].AlreadySubmitted {
		t.Fatalf("legacy schema must still preserve AlreadySubmitted: %+v", afterDrop.Items["ix:wait_1"])
	}
}

func TestLegacyTerminal202SurvivesCapacityTrimWhileLiveAndRestart(t *testing.T) {
	// P2-12: An upgraded legacy 202 Terminal entry that Hub still advertises as pending
	// gets marked SeenLive and MUST NOT be evicted when Terminal exceeds maxApprovalTerminals
	// (2048), including across restart and subsequent terminal additions.
	p := newGlobalApprovalPersona()
	ix := makeLocalBashPermission("ix_legacy_live_202", "worker", "/tmp", "codex", "echo legacy live", "sandbox")
	p.interactions = []persona.Interaction{ix}
	var calls atomic.Int32
	p.resolveIxHook = func(string) { calls.Add(1) }

	bot := &monitorFakeBot{}
	e, st, cfg := newMonitorTestEngine(t, bot, p)
	cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions

	base := time.Now().Add(permissionGracePeriod)
	legacy := globalApprovalsState{
		Items: map[string]globalApprovalRecord{},
		// Give legacy 202 the OLDEST timestamp so naive timestamp-only trimming would evict it first!
		Terminal: map[string]approvalTerminal{"ix:ix_legacy_live_202": {At: base.Add(-10 * 24 * time.Hour).Unix()}},
	}
	raw, _ := json.Marshal(legacy)
	if err := st.SetKV(globalApprovalsKVKey, string(raw)); err != nil {
		t.Fatal(err)
	}

	// Step 1: First poll observes ix_legacy_live_202 still pending on Hub -> marks SeenLive=true.
	e.nowFn = func() time.Time { return base }
	e.RunMonitorTick(t.Context(), base)
	if !e.snapshotGlobalApprovalsState().Terminal["ix:ix_legacy_live_202"].SeenLive {
		t.Fatalf("expected live legacy 202 terminal marked SeenLive: %+v", e.snapshotGlobalApprovalsState().Terminal)
	}

	// Step 2: Fill Terminal beyond maxApprovalTerminals (2048) with newer entries -> trim runs!
	_, err := e.approvals(func(st *globalApprovalsState) error {
		for i := 1; i <= maxApprovalTerminals+5; i++ {
			st.Terminal[fmt.Sprintf("ix:newer_%04d", i)] = approvalTerminal{At: base.Unix() + int64(i)}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	snap := e.snapshotGlobalApprovalsState()
	if term, ok := snap.Terminal["ix:ix_legacy_live_202"]; !ok || !term.SeenLive || len(snap.Terminal) != maxApprovalTerminals+1 {
		t.Fatalf("legacy live 202 was evicted during capacity trim: ok=%v term=%+v len=%d", ok, term, len(snap.Terminal))
	}

	// Step 3: Restart engine on same store, add another terminal entry, and run polls -> zero replay!
	reopened, err := store.Open(st.Path())
	if err != nil {
		t.Fatal(err)
	}
	e2 := NewEngine(cfg, reopened, p, bot, nil)
	e2.nowFn = func() time.Time { return base.Add(time.Minute) }
	e2.finishUntrackedApproval("ix:post_restart_new", nil)
	e2.RunPermissionAutoApprovePass(t.Context(), base.Add(time.Minute))
	e2.RunMonitorTick(t.Context(), base.Add(time.Minute))

	afterRestart := e2.snapshotGlobalApprovalsState()
	if calls.Load() != 0 || botCardCount(bot) != 0 || !afterRestart.Terminal["ix:ix_legacy_live_202"].SeenLive {
		t.Fatalf("legacy live 202 replayed or lost after restart: calls=%d cards=%d term=%+v", calls.Load(), botCardCount(bot), afterRestart.Terminal["ix:ix_legacy_live_202"])
	}

	// Step 4: Once Hub finally removes ix_legacy_live_202, its >7d-old record retires cleanly!
	p.mu.Lock()
	p.interactions = nil
	p.mu.Unlock()
	e2.RunMonitorTick(t.Context(), base.Add(2*time.Minute))
	if _, stillThere := e2.snapshotGlobalApprovalsState().Terminal["ix:ix_legacy_live_202"]; stillThere {
		t.Fatalf("expected >7d legacy 202 retired once absent from Hub")
	}

	t.Run("first_tick_after_upgrade_at_full_capacity_without_warmup", func(t *testing.T) {
		p2 := newGlobalApprovalPersona()
		ixOld := makeLocalBashPermission("ix_leg_nowarm", "worker", "/tmp", "codex", "echo old", "sandbox")
		ixNew := makeLocalBashPermission("ix_new_2049", "worker", "/tmp", "codex", "echo new", "sandbox")
		p2.interactions = []persona.Interaction{ixOld, ixNew}

		bot2 := &monitorFakeBot{}
		eUp, stUp, cfgUp := newMonitorTestEngine(t, bot2, p2)
		cfgUp.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions

		t0 := time.Now().Add(permissionGracePeriod)
		seed := globalApprovalsState{
			Items:    map[string]globalApprovalRecord{},
			Terminal: make(map[string]approvalTerminal, maxApprovalTerminals),
		}
		// Legacy 202 has oldest timestamp and SeenLive=false (brand-new upgrade, zero warmup!).
		seed.Terminal["ix:ix_leg_nowarm"] = approvalTerminal{At: t0.Add(-10 * 24 * time.Hour).Unix()}
		for i := 1; i < maxApprovalTerminals; i++ {
			seed.Terminal[fmt.Sprintf("ix:hist_%04d", i)] = approvalTerminal{At: t0.Unix() - int64(maxApprovalTerminals-i)}
		}
		rawSeed, _ := json.Marshal(seed)
		if err := stUp.SetKV(globalApprovalsKVKey, string(rawSeed)); err != nil {
			t.Fatal(err)
		}

		// Very first tick after upgrade auto-approves ix_new_2049 -> writes 2049th Terminal.
		// Must mark ix_leg_nowarm SeenLive FIRST so it is NOT evicted on tick 1!
		eUp.nowFn = func() time.Time { return t0 }
		eUp.RunMonitorTick(t.Context(), t0)
		got := eUp.snapshotGlobalApprovalsState().Terminal
		if !got["ix:ix_leg_nowarm"].SeenLive || got["ix:ix_new_2049"].At == 0 {
			t.Fatalf("first-tick upgrade evicted live legacy 202 or lost new terminal: old=%+v new=%+v", got["ix:ix_leg_nowarm"], got["ix:ix_new_2049"])
		}
	})

	t.Run("all_2048_seen_live_new_terminal_not_self_evicted_across_restart", func(t *testing.T) {
		p3 := newGlobalApprovalPersona()
		bot3 := &monitorFakeBot{}
		eFull, stFull, cfgFull := newMonitorTestEngine(t, bot3, p3)
		t0 := time.Now().Add(permissionGracePeriod)
		eFull.nowFn = func() time.Time { return t0 }

		seed := globalApprovalsState{
			Items:    map[string]globalApprovalRecord{},
			Terminal: make(map[string]approvalTerminal, maxApprovalTerminals),
		}
		for i := 1; i <= maxApprovalTerminals; i++ {
			seed.Terminal[fmt.Sprintf("ix:live_%04d", i)] = approvalTerminal{At: t0.Unix() - int64(i), SeenLive: true}
		}
		rawSeed, _ := json.Marshal(seed)
		if err := stFull.SetKV(globalApprovalsKVKey, string(rawSeed)); err != nil {
			t.Fatal(err)
		}

		// Write a brand-new terminal entry when all 2048 existing entries are SeenLive=true.
		eFull.finishUntrackedApproval("brand_new_closed", nil)
		if eFull.snapshotGlobalApprovalsState().Terminal["ix:brand_new_closed"].At == 0 {
			t.Fatal("brand-new terminal was self-evicted under all-SeenLive full capacity")
		}

		// Restart and read state -> brand-new terminal MUST still be present!
		reopenedFull, err := store.Open(stFull.Path())
		if err != nil {
			t.Fatal(err)
		}
		eFull2 := NewEngine(cfgFull, reopenedFull, p3, bot3, nil)
		if eFull2.snapshotGlobalApprovalsState().Terminal["ix:brand_new_closed"].At == 0 {
			t.Fatal("brand-new terminal lost on post-restart read under all-SeenLive capacity")
		}
	})

	t.Run("cold_start_first_tick_pre_loop_group_card_closure_preserves_live_legacy_202", func(t *testing.T) {
		p4 := newGlobalApprovalPersona()
		ixOld := makeLocalBashPermission("ix_leg_preloop", "worker", "/tmp", "codex", "echo preloop", "sandbox")
		p4.interactions = []persona.Interaction{ixOld}
		var calls4 atomic.Int32
		p4.resolveIxHook = func(string) { calls4.Add(1) }

		bot4 := &monitorFakeBot{}
		e4, st4, cfg4 := newMonitorTestEngine(t, bot4, p4)
		cfg4.AllowGroupAt = true
		cfg4.AllowedGroupIDs = []string{"oc_group_preloop"}
		cfg4.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions

		t0 := time.Now().Add(permissionGracePeriod)
		seed := globalApprovalsState{
			Items: map[string]globalApprovalRecord{
				"ix:ix_old_grp_closed": {
					Key:                  "ix:ix_old_grp_closed",
					Kind:                 "interaction",
					QuestionID:           "ix_old_grp_closed",
					Title:                "旧群等待卡",
					ChatID:               "oc_group_preloop",
					CardMsgID:            "om_old_grp_preloop",
					ConversationID:       "ses_finished_grp",
					AlreadySubmitted:     true,
					AutoQueuedOrigin:     true,
					AutoQueuedProbes:     1,
					PendingExternalPatch: true,
					SubmittedAt:          t0.Add(-time.Minute),
					SentAt:               t0.Add(-time.Minute),
				},
			},
			Terminal: make(map[string]approvalTerminal, maxApprovalTerminals),
		}
		seed.Terminal["ix:ix_leg_preloop"] = approvalTerminal{At: t0.Add(-10 * 24 * time.Hour).Unix()}
		for i := 1; i < maxApprovalTerminals; i++ {
			seed.Terminal[fmt.Sprintf("ix:hist_pre_%04d", i)] = approvalTerminal{At: t0.Unix() - int64(maxApprovalTerminals-i)}
		}
		rawSeed, _ := json.Marshal(seed)
		if err := st4.SetKV(globalApprovalsKVKey, string(rawSeed)); err != nil {
			t.Fatal(err)
		}

		// Very first tick closes old group card via finishApproval BEFORE main ListInteractions.
		// Pre-sync liveness MUST mark ix_leg_preloop SeenLive=true first so it is NOT evicted!
		e4.nowFn = func() time.Time { return t0 }
		e4.RunMonitorTick(t.Context(), t0)
		got := e4.snapshotGlobalApprovalsState().Terminal
		if !got["ix:ix_leg_preloop"].SeenLive || got["ix:ix_old_grp_closed"].At == 0 || calls4.Load() != 0 {
			t.Fatalf("pre-loop group closure evicted live legacy 202: old=%+v closed=%+v calls=%d", got["ix:ix_leg_preloop"], got["ix:ix_old_grp_closed"], calls4.Load())
		}
	})

	t.Run("cold_start_active_turn_handlePendingInteractions_preserves_live_legacy_202", func(t *testing.T) {
		p5 := newGlobalApprovalPersona()
		ixOld := makeLocalBashPermission("ix_leg_active", "ses_other", "/tmp", "codex", "echo active_old", "sandbox")
		ixNew := makeLocalBashPermission("ix_active_new", "ses_active_p212", "/tmp", "codex", "echo active_new", "sandbox")
		p5.interactions = []persona.Interaction{ixOld, ixNew}

		bot5 := &monitorFakeBot{}
		e5, st5, cfg5 := newMonitorTestEngine(t, bot5, p5)
		cfg5.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions

		t0 := time.Now().Add(permissionGracePeriod)
		e5.nowFn = func() time.Time { return t0 }
		seed := globalApprovalsState{
			Items:    map[string]globalApprovalRecord{},
			Terminal: make(map[string]approvalTerminal, maxApprovalTerminals),
		}
		seed.Terminal["ix:ix_leg_active"] = approvalTerminal{At: t0.Add(-10 * 24 * time.Hour).Unix()}
		for i := 1; i < maxApprovalTerminals; i++ {
			seed.Terminal[fmt.Sprintf("ix:hist_act_%04d", i)] = approvalTerminal{At: t0.Unix() - int64(maxApprovalTerminals-i)}
		}
		rawSeed, _ := json.Marshal(seed)
		if err := st5.SetKV(globalApprovalsKVKey, string(rawSeed)); err != nil {
			t.Fatal(err)
		}

		rec := &store.TaskRecord{TaskID: "tsk_p212_act", ChatID: "oc_owner", Status: "running", PersonaSessionID: "ses_active_p212"}
		e5.handlePendingInteractions(t.Context(), rec, map[string]bool{}, "")
		got := e5.snapshotGlobalApprovalsState().Terminal
		if !got["ix:ix_leg_active"].SeenLive || got["ix:ix_active_new"].At == 0 {
			t.Fatalf("active-turn auto-approve evicted live legacy 202: old=%+v new=%+v", got["ix:ix_leg_active"], got["ix:ix_active_new"])
		}
	})
}

func waitWG(t *testing.T, wg *sync.WaitGroup, timeout time.Duration, desc string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func TestExternalClosurePendingPatchRestartToDMAndTerminalPersistFailure(t *testing.T) {
	// P1-03 + Terminal persist failure:
	// (A) A group waiting card already marked PendingExternalPatch=true whose task finishes and
	//     restarts must write Terminal directly on DM cleanup (NEVER retreat to AutoQueued).
	// (B) Probe #2 getting 200 OK while Terminal write fails must hold PendingTerminal in memory,
	//     block duplicate POSTs/clicks, and flush Terminal cleanly once the store recovers.
	t.Run("pending_external_patch_group_card_restart_writes_terminal_never_autoqueued", func(t *testing.T) {
		p := newGlobalApprovalPersona()
		ix := makeLocalBashPermission("ix_p103_ext_restart", "ses_p103_ext", "/tmp", "codex", "echo p103ext", "sandbox")
		p.interactions = []persona.Interaction{ix}
		var calls atomic.Int32
		p.resolveIxHook = func(string) { calls.Add(1) }

		bot := &monitorFakeBot{}
		_, st, cfg := newMonitorTestEngine(t, bot, p)
		cfg.AllowGroupAt = true
		cfg.AllowedGroupIDs = []string{"oc_group_p103"}
		cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions

		t0 := time.Now().Add(permissionGracePeriod)
		// Group waiting card was already externally closed (PendingExternalPatch=true) when its first patch failed.
		seed := globalApprovalsState{
			Items: map[string]globalApprovalRecord{
				"ix:ix_p103_ext_restart": {
					Key:                  "ix:ix_p103_ext_restart",
					Kind:                 "interaction",
					QuestionID:           "ix_p103_ext_restart",
					Title:                "操作审批",
					ChatID:               "oc_group_p103",
					CardMsgID:            "om_grp_ext_103",
					ConversationID:       "ses_p103_ext",
					AlreadySubmitted:     true,
					AutoQueuedOrigin:     true,
					AutoQueuedProbes:     1,
					PendingExternalPatch: true,
					SubmittedAt:          t0,
					SentAt:               t0,
				},
			},
		}
		raw, _ := json.Marshal(seed)
		if err := st.SetKV(globalApprovalsKVKey, string(raw)); err != nil {
			t.Fatal(err)
		}

		// Task finished, bridge restarted, and Hub returns a stale snapshot containing ix.
		reopened, err := store.Open(st.Path())
		if err != nil {
			t.Fatal(err)
		}
		e := NewEngine(cfg, reopened, p, bot, nil)
		e.nowFn = func() time.Time { return t0.Add(time.Minute) }
		e.RunMonitorTick(t.Context(), t0.Add(time.Minute))

		snap := e.snapshotGlobalApprovalsState()
		if len(snap.Items) != 0 || len(snap.AutoQueued) != 0 || snap.Terminal["ix:ix_p103_ext_restart"].At == 0 || calls.Load() != 0 {
			t.Fatalf("expected direct Terminal retirement without AutoQueued or replay: calls=%d snap=%+v", calls.Load(), snap)
		}
	})

	t.Run("probe2_terminal_write_failure_blocks_replay_and_flushes_on_recovery", func(t *testing.T) {
		p := newGlobalApprovalPersona()
		ix := makeLocalBashPermission("ix_p103_termfail", "worker", "/tmp", "codex", "echo termfail", "sandbox")
		p.interactions = []persona.Interaction{ix}
		var calls atomic.Int32

		bot := &monitorFakeBot{}
		e, st, cfg := newMonitorTestEngine(t, bot, p)
		cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions

		t0 := time.Now().Add(permissionGracePeriod)
		seed := globalApprovalsState{
			Items: map[string]globalApprovalRecord{
				"ix:ix_p103_termfail": {
					Key:                 "ix:ix_p103_termfail",
					Kind:                "interaction",
					QuestionID:          "ix_p103_termfail",
					Title:               "操作审批",
					ChatID:              "oc_owner",
					CardMsgID:           "om_termfail",
					AlreadySubmitted:    true,
					AutoQueuedOrigin:    true,
					AutoQueuedProbes:    1,
					RequiresClientClick: true,
					DegradeReason:       "queued_timeout",
					TimedOut:            true,
					SubmittedAt:         t0,
					SentAt:              t0.Add(approvalWait + time.Second),
				},
			},
		}
		raw, _ := json.Marshal(seed)
		if err := st.SetKV(globalApprovalsKVKey, string(raw)); err != nil {
			t.Fatal(err)
		}

		// Probe #2 succeeds on Hub (200 OK), but store write fails during finishApproval!
		p.resolveIxHook = func(string) {
			calls.Add(1)
			_ = st.SetKV(store.ApprovalDegradeCounts, "{corrupt")
		}
		t320 := t0.Add(approvalWait + 20*time.Second)
		e.nowFn = func() time.Time { return t320 }
		e.RunMonitorTick(t.Context(), t320)
		if calls.Load() != 1 {
			t.Fatalf("expected 1 probe #2 resolve call, got %d", calls.Load())
		}

		// While store write is STILL broken, next poll & old card click MUST be strictly blocked!
		t350 := t320.Add(30 * time.Second)
		e.nowFn = func() time.Time { return t350 }
		e.RunPermissionAutoApprovePass(t.Context(), t350)
		e.RunMonitorTick(t.Context(), t350)
		if err := e.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_termfail_click", Kind: "answer", QuestionID: "ix_p103_termfail",
			SenderOpenID: "ou_owner", ChatID: "oc_owner", MessageID: "om_termfail", Label: "允许",
		}); err != nil {
			t.Fatalf("expected pending terminal click absorbed cleanly, got %v", err)
		}
		if calls.Load() != 1 || botCardCount(bot) != 0 {
			t.Fatalf("terminal persist failure replayed or emitted card: calls=%d cards=%d", calls.Load(), botCardCount(bot))
		}

		// Store recovers -> next poll flushes Terminal durably AND patches original waiting card once;
		// restart has zero replay and zero extra patches/cards!
		if err := st.SetKV(store.ApprovalDegradeCounts, "{}"); err != nil {
			t.Fatal(err)
		}
		e.RunMonitorTick(t.Context(), t350.Add(time.Minute))
		flushed := e.snapshotGlobalApprovalsState()
		if len(flushed.Items) != 0 || flushed.Terminal["ix:ix_p103_termfail"].At == 0 {
			t.Fatalf("expected PendingTerminal flushed into Terminal: %+v", flushed)
		}
		bot.mu.Lock()
		flushedPatches := len(bot.patchedCards)
		var flushedMsgID, flushedBody string
		if flushedPatches > 0 {
			flushedMsgID = bot.patchedMsgIDs[0]
			flushedBody = marshalBridgeCardUnescaped(t, bot.patchedCards[0])
		}
		bot.mu.Unlock()
		if flushedPatches != 1 || flushedMsgID != "om_termfail" || !strings.Contains(flushedBody, "已在后台自动放行") || botCardCount(bot) != 0 {
			t.Fatalf("expected original waiting card patched once on terminal recovery without new card: patches=%d msg=%q cards=%d body=%s", flushedPatches, flushedMsgID, botCardCount(bot), flushedBody)
		}
		reopened, err := store.Open(st.Path())
		if err != nil {
			t.Fatal(err)
		}
		e2 := NewEngine(cfg, reopened, p, bot, nil)
		e2.nowFn = func() time.Time { return t350.Add(2 * approvalWait) }
		e2.RunPermissionAutoApprovePass(t.Context(), t350.Add(2*approvalWait))
		e2.RunMonitorTick(t.Context(), t350.Add(2*approvalWait))
		bot.mu.Lock()
		postRestartPatches := len(bot.patchedCards)
		bot.mu.Unlock()
		if calls.Load() != 1 || botCardCount(bot) != 0 || postRestartPatches != 1 {
			t.Fatalf("post-recovery restart replayed terminal item or re-patched: calls=%d cards=%d patches=%d", calls.Load(), botCardCount(bot), postRestartPatches)
		}
	})
}

func TestPlain202PersistFailurePastTimeoutAndProbe2CountPreserved(t *testing.T) {
	// P1-04 + P1-05:
	// (A) Plain 202 persist failure exceeding 300s still blocks old card clicks & checkInteraction
	//     while in memory pendingAutoQueued.
	// (B) Probe #2 plain 202 persist failure preserves Probes=2 across recovery so after 300s it
	//     transitions to manual fallback instead of issuing a 3rd auto-POST.
	t.Run("plain_202_persist_failure_blocks_callbacks_even_past_300s", func(t *testing.T) {
		p := newGlobalApprovalPersona()
		ix := makeLocalBashPermission("ix_202_mem_block", "worker", "/tmp", "codex", "echo block", "sandbox")
		p.interactions = []persona.Interaction{ix}
		p.resolveErr = persona.ErrInteractionQueued
		var calls atomic.Int32

		bot := &monitorFakeBot{}
		e, st, cfg := newMonitorTestEngine(t, bot, p)
		cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions
		p.resolveIxHook = func(string) {
			calls.Add(1)
			_ = st.SetKV(store.ApprovalDegradeCounts, "{corrupt")
		}

		t0 := time.Now().Add(permissionGracePeriod)
		e.nowFn = func() time.Time { return t0 }
		e.RunPermissionAutoApprovePass(t.Context(), t0)
		if calls.Load() != 1 {
			t.Fatalf("expected 1 resolve call, got %d", calls.Load())
		}

		// Advance past approvalWait (330s) while store is STILL broken -> callback & checkInteraction MUST STILL block!
		t330 := t0.Add(approvalWait + 30*time.Second)
		e.nowFn = func() time.Time { return t330 }
		if err := e.HandleCardAction(t.Context(), CardAction{
			EventID: "ev_202_mem_old", Kind: "answer", QuestionID: "ix_202_mem_block",
			SenderOpenID: "ou_owner", ChatID: "oc_owner", MessageID: "om_old_202_btn", Label: "允许",
		}); !errors.Is(err, persona.ErrInteractionQueued) {
			t.Fatalf("expected old card click blocked by unpersisted 202 past 300s, got %v", err)
		}
		if err := e.checkInteraction(ix); !errors.Is(err, persona.ErrInteractionQueued) {
			t.Fatalf("expected checkInteraction blocked by unpersisted 202 past 300s, got %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("unpersisted 202 past 300s allowed extra Hub POST: calls=%d", calls.Load())
		}
	})

	t.Run("probe2_plain_202_persist_failure_preserves_probes_2_and_zero_3rd_post", func(t *testing.T) {
		p := newGlobalApprovalPersona()
		ix := makeLocalBashPermission("ix_p2_202_fail", "worker", "/tmp", "codex", "echo p2fail", "sandbox")
		p.interactions = []persona.Interaction{ix}
		p.resolveErr = persona.ErrInteractionQueued
		var calls atomic.Int32

		bot := &monitorFakeBot{}
		e, st, cfg := newMonitorTestEngine(t, bot, p)
		cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions

		t0 := time.Now().Add(permissionGracePeriod)
		e.nowFn = func() time.Time { return t0 }
		p.resolveIxHook = func(string) { calls.Add(1) }
		// Probe #1 succeeds persisting Probes=1 in st.AutoQueued.
		e.RunPermissionAutoApprovePass(t.Context(), t0)
		if q := e.snapshotGlobalApprovalsState().AutoQueued["ix:ix_p2_202_fail"]; q.Probes != 1 {
			t.Fatalf("expected probe #1 persisted Probes=1, got %+v", q)
		}

		// At t=320s Probe #2 returns plain 202 while store write fails!
		p.resolveIxHook = func(string) {
			calls.Add(1)
			_ = st.SetKV(store.ApprovalDegradeCounts, "{corrupt")
		}
		t320 := t0.Add(approvalWait + 20*time.Second)
		e.nowFn = func() time.Time { return t320 }
		e.RunPermissionAutoApprovePass(t.Context(), t320)
		if calls.Load() != 2 {
			t.Fatalf("expected probe #2 call, got %d", calls.Load())
		}

		// Store recovers -> flush MUST persist Probes=2 (NOT revert to 1)!
		if err := st.SetKV(store.ApprovalDegradeCounts, "{}"); err != nil {
			t.Fatal(err)
		}
		t340 := t320.Add(20 * time.Second)
		e.nowFn = func() time.Time { return t340 }
		e.RunMonitorTick(t.Context(), t340)
		qAfter := e.snapshotGlobalApprovalsState().AutoQueued["ix:ix_p2_202_fail"]
		if qAfter.Probes != 2 || qAfter.Fallback {
			t.Fatalf("expected Probes=2 persisted after recovery, got %+v", qAfter)
		}

		// Advance past approvalWait -> transitions to manual fallback with ZERO 3rd auto-POST!
		t650 := t320.Add(approvalWait + 30*time.Second)
		e.nowFn = func() time.Time { return t650 }
		e.RunPermissionAutoApprovePass(t.Context(), t650)
		e.RunMonitorTick(t.Context(), t650)
		if calls.Load() != 2 || botCardCount(bot) != 1 {
			t.Fatalf("probe #2 recovery must never fire 3rd auto-POST and must emit 1 manual card: calls=%d cards=%d", calls.Load(), botCardCount(bot))
		}
	})

	t.Run("probe2_standby_epoch_reject_before_edit_preserves_probes_2_and_zero_3rd_post", func(t *testing.T) {
		p := newGlobalApprovalPersona()
		ix := makeLocalBashPermission("ix_p2_standby_202", "worker", "/tmp", "codex", "echo p2standby", "sandbox")
		p.interactions = []persona.Interaction{ix}
		p.resolveErr = persona.ErrInteractionQueued
		var calls atomic.Int32

		bot := &monitorFakeBot{}
		e, _, cfg := newMonitorTestEngine(t, bot, p)
		cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions
		origEpoch := e.LeaderEpoch()

		t0 := time.Now().Add(permissionGracePeriod)
		e.nowFn = func() time.Time { return t0 }
		p.resolveIxHook = func(string) { calls.Add(1) }
		// Probe #1 persists Probes=1 normally.
		e.RunPermissionAutoApprovePass(t.Context(), t0)
		if q := e.snapshotGlobalApprovalsState().AutoQueued["ix:ix_p2_standby_202"]; q.Probes != 1 {
			t.Fatalf("expected probe #1 persisted Probes=1, got %+v", q)
		}

		// At t=320s Probe #2 loses lease (StandbyEpoch) mid-flight so MutateApprovalsFenced
		// rejects BEFORE edit callback AND rejects fallback e.approvals(nil) read!
		p.resolveIxHook = func(string) {
			calls.Add(1)
			e.SetLeaderEpoch(store.StandbyEpoch)
		}
		t320 := t0.Add(approvalWait + 20*time.Second)
		e.nowFn = func() time.Time { return t320 }
		e.RunPermissionAutoApprovePass(t.Context(), t320)
		if calls.Load() != 2 {
			t.Fatalf("expected probe #2 call, got %d", calls.Load())
		}

		// Restore leader epoch -> flush MUST persist Probes=2 (preserved from claimAutoApproval)!
		e.SetLeaderEpoch(origEpoch)
		t340 := t320.Add(20 * time.Second)
		e.nowFn = func() time.Time { return t340 }
		e.RunMonitorTick(t.Context(), t340)
		qAfter := e.snapshotGlobalApprovalsState().AutoQueued["ix:ix_p2_standby_202"]
		if qAfter.Probes != 2 || qAfter.Fallback {
			t.Fatalf("expected Probes=2 after StandbyEpoch recovery, got %+v", qAfter)
		}

		// At t=650s -> transitions directly to manual fallback: exactly 2 Hub POSTs + 1 manual card!
		t650 := t320.Add(approvalWait + 30*time.Second)
		e.nowFn = func() time.Time { return t650 }
		e.RunPermissionAutoApprovePass(t.Context(), t650)
		e.RunMonitorTick(t.Context(), t650)
		if calls.Load() != 2 || botCardCount(bot) != 1 {
			t.Fatalf("StandbyEpoch probe #2 recovery must never fire 3rd auto-POST and must emit 1 manual card: calls=%d cards=%d", calls.Load(), botCardCount(bot))
		}
	})
}

func TestAutoQueuedCapacityUnifiedWithWaitingCardNeverReaches2049(t *testing.T) {
	// P2-07: With 2047 entries in AutoQueued + 1 AutoQueuedOrigin waiting card in Items (= 2048
	// unified slots), a 2049th new item must be rejected by backpressure so recalling/retiring
	// the waiting card back to AutoQueued stays strictly <= 2048 (never 2049).
	p := newGlobalApprovalPersona()
	allIx := make([]persona.Interaction, 0, maxApprovalTerminals+1)
	for i := 1; i <= maxApprovalTerminals+1; i++ {
		item := makeLocalBashPermission(fmt.Sprintf("ix_uni_%04d", i), "worker", "/tmp", "codex", fmt.Sprintf("echo %d", i), "sandbox")
		item.CreatedAt = time.Now().Add(-time.Minute).Format(time.RFC3339)
		allIx = append(allIx, item)
	}
	p.interactions = allIx
	p.resolveErr = persona.ErrInteractionQueued
	var calls atomic.Int32
	p.resolveIxHook = func(string) { calls.Add(1) }

	bot := &monitorFakeBot{}
	e, st, cfg := newMonitorTestEngine(t, bot, p)
	cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions

	base := time.Now().Add(permissionGracePeriod)
	e.nowFn = func() time.Time { return base }

	// Seed 2047 unexpired AutoQueued + 1 AutoQueuedOrigin waiting card (ix_uni_0001).
	seed := globalApprovalsState{
		Items: map[string]globalApprovalRecord{
			"ix:ix_uni_0001": {
				Key:                 "ix:ix_uni_0001",
				Kind:                "interaction",
				QuestionID:          "ix_uni_0001",
				Title:               "操作审批",
				ChatID:              "oc_owner",
				CardMsgID:           "om_uni_wait_1",
				AlreadySubmitted:    true,
				AutoQueuedOrigin:    true,
				AutoQueuedProbes:    1,
				RequiresClientClick: true,
				SubmittedAt:         base,
				SentAt:              base,
			},
		},
		AutoQueued: make(map[string]autoQueuedApproval, maxApprovalTerminals-1),
	}
	for i := 2; i <= maxApprovalTerminals; i++ {
		seed.AutoQueued[fmt.Sprintf("ix:ix_uni_%04d", i)] = autoQueuedApproval{QueuedAt: base, Probes: 1}
	}
	raw, _ := json.Marshal(seed)
	if err := st.SetKV(globalApprovalsKVKey, string(raw)); err != nil {
		t.Fatal(err)
	}

	// Attempt to admit 2049th item (ix_uni_2049): MUST be rejected by unified backpressure and sent as manual card!
	e.RunPermissionAutoApprovePass(t.Context(), base)
	e.RunMonitorTick(t.Context(), base)
	if calls.Load() != 0 || botCardCount(bot) != 1 {
		t.Fatalf("2049th item bypassed unified capacity count: calls=%d cards=%d", calls.Load(), botCardCount(bot))
	}

	// Now retire/recall waiting card ix_uni_0001 back to AutoQueued -> total MUST be strictly 2048!
	waitRec := e.snapshotGlobalApprovalsState().Items["ix:ix_uni_0001"]
	if _, wrote, err := e.retireAutoQueuedItem(waitRec, false); err != nil || !wrote {
		t.Fatalf("retireAutoQueuedItem failed: wrote=%v err=%v", wrote, err)
	}
	after := e.snapshotGlobalApprovalsState()
	if len(after.AutoQueued) != maxApprovalTerminals {
		t.Fatalf("AutoQueued exceeded 2048 after waiting card retired back: got %d", len(after.AutoQueued))
	}
}

func TestTopicTextReplyBeforeSendCardReturnsStillPersistsConflict(t *testing.T) {
	// P2-09: If a topic text reply arrives BEFORE SendCard returns its cardMsgID,
	// tryAnswerPendingByTask waits for cardSentCh (without holding locks across I/O)
	// and persists the live 409 conflict with the real cardMsgID and full context.
	p := newGlobalApprovalPersona()
	q1 := persona.Interaction{
		ID:        "q_early_txt",
		SessionID: "ses_early_txt",
		Kind:      "question",
		Questions: []map[string]any{{"question": "发卡回执前文字回复冲突测试", "options": []any{map[string]any{"label": "确认"}}}},
	}
	p.interactions = []persona.Interaction{q1}
	p.resolveErr = &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: http.StatusConflict, Cause: persona.ErrInteractionConflict}

	enteredSend := make(chan struct{})
	releaseSend := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSend) }) }

	bot := &monitorFakeBot{
		patchedCh: make(chan fakeCardEvent, 4),
		sendHook: func(chatID string, card map[string]any) error {
			close(enteredSend)
			<-releaseSend
			return nil
		},
	}
	defer release()
	t.Cleanup(release)

	e, _, cfg := newMonitorTestEngine(t, bot, p)
	cfg.AllowGroupAt = true
	cfg.AllowedGroupIDs = []string{"oc_group_early"}

	rec := &store.TaskRecord{TaskID: "tsk_early", ChatID: "oc_group_early", Status: "running", PersonaSessionID: "ses_early_txt"}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	turnDone := make(chan bool, 1)
	go func() {
		turnDone <- e.handlePendingInteractions(ctx, rec, map[string]bool{}, "")
	}()

	// Wait until SendCard is in-flight (pq is registered in pendingQ, cardMsgID is still "").
	select {
	case <-enteredSend:
	case <-time.After(2 * time.Second):
		t.Fatal("SendCard hook was not entered")
	}
	e.mu.Lock()
	pq := e.pendingQ["q_early_txt"]
	var answerCh chan string
	var initialCardMsgID string
	if pq != nil {
		answerCh = pq.answerCh
		initialCardMsgID = pq.cardMsgID
	}
	e.mu.Unlock()
	if pq == nil || answerCh == nil || initialCardMsgID != "" {
		t.Fatalf("expected live pendingQ with empty cardMsgID while SendCard blocked: pq=%v cardMsgID=%q", pq != nil, initialCardMsgID)
	}

	replyDone := make(chan bool, 1)
	go func() {
		replyDone <- e.tryAnswerPendingByTask(rec.TaskID, "确认")
	}()

	// Explicitly verify tryAnswerPendingByTask claimed pq and enqueued the reply BEFORE releasing SendCard!
	claimTicker := time.NewTicker(time.Millisecond)
	claimTimeout := time.After(2 * time.Second)
	claimedBeforeSend := false
	for !claimedBeforeSend {
		select {
		case <-claimTimeout:
			claimTicker.Stop()
			t.Fatal("timed out waiting for tryAnswerPendingByTask to claim pendingQ before SendCard returned")
		case <-claimTicker.C:
			e.mu.Lock()
			_, stillPending := e.pendingQ["q_early_txt"]
			resolving := e.resolvingQIDs["q_early_txt"]
			e.mu.Unlock()
			if !stillPending && resolving && len(answerCh) == 1 {
				claimedBeforeSend = true
			}
		}
	}
	claimTicker.Stop()
	release()

	select {
	case ok := <-replyDone:
		if !ok {
			t.Fatal("tryAnswerPendingByTask returned false")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("tryAnswerPendingByTask timed out")
	}
	select {
	case <-turnDone:
	case <-time.After(3 * time.Second):
		t.Fatal("handlePendingInteractions timed out")
	}

	bot.mu.Lock()
	var sentID string
	if len(bot.sentMsgIDs) > 0 {
		sentID = bot.sentMsgIDs[0]
	}
	bot.mu.Unlock()
	saved := e.snapshotGlobalApprovalsState().Items["ix:q_early_txt"]
	if sentID == "" || saved.CardMsgID != sentID || !saved.isReadOnlyLiveConflict() || saved.ConversationID != "ses_early_txt" || saved.Fingerprint == "" || !saved.LoopBreakEligible {
		t.Fatalf("early topic text reply lost cardMsgID or conflict context: sentID=%q saved=%+v", sentID, saved)
	}
}

func TestProbe2PreexistingQueuedPersistsConflictNoticeAcrossRestart(t *testing.T) {
	// P2-10: When probe #2 hits preexisting 409 answer_queued on a tracked waiting card:
	// (a) first patch succeeds immediately -> renders saved "已有回答排队" notice and clears flags;
	// (b) first patch transiently fails -> ConflictNoticePending persists across restart and recovers
	//     the exact same "已有回答排队" notice when still live, or closes directly without stale notice.
	t.Run("first_patch_succeeds_renders_preexisting_notice", func(t *testing.T) {
		p := newGlobalApprovalPersona()
		ix := makeLocalBashPermission("ix_p210_first_ok", "worker", "/tmp", "codex", "echo p210ok", "sandbox")
		p.interactions = []persona.Interaction{ix}
		p.resolveErr = &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: http.StatusConflict, Cause: persona.ErrInteractionQueued, QueuePreexisting: true}

		bot := &monitorFakeBot{}
		e, st, cfg := newMonitorTestEngine(t, bot, p)
		cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions

		t0 := time.Now().Add(permissionGracePeriod)
		seed := globalApprovalsState{
			Items: map[string]globalApprovalRecord{
				"ix:ix_p210_first_ok": {
					Key:                 "ix:ix_p210_first_ok",
					Kind:                "interaction",
					QuestionID:          "ix_p210_first_ok",
					Title:               "操作审批",
					ChatID:              "oc_owner",
					CardMsgID:           "om_p210_first_ok",
					AlreadySubmitted:    true,
					AutoQueuedOrigin:    true,
					AutoQueuedProbes:    1,
					RequiresClientClick: true,
					DegradeReason:       "queued_timeout",
					TimedOut:            true,
					SubmittedAt:         t0,
					SentAt:              t0.Add(approvalWait + time.Second),
				},
			},
		}
		raw, _ := json.Marshal(seed)
		if err := st.SetKV(globalApprovalsKVKey, string(raw)); err != nil {
			t.Fatal(err)
		}

		t320 := t0.Add(approvalWait + 20*time.Second)
		e.nowFn = func() time.Time { return t320 }
		e.RunMonitorTick(t.Context(), t320)

		after := e.snapshotGlobalApprovalsState().Items["ix:ix_p210_first_ok"]
		bot.mu.Lock()
		patchCount := len(bot.patchedCards)
		var body string
		if patchCount > 0 {
			body = marshalBridgeCardUnescaped(t, bot.patchedCards[patchCount-1])
		}
		bot.mu.Unlock()
		if !after.AutoQueuedPreexisting || after.ConflictNoticePending || after.NeedsPatch || patchCount != 1 || !strings.Contains(body, "已有回答排队") {
			t.Fatalf("first preexisting patch should render saved queued notice and clear pending flags: patches=%d body=%s rec=%+v", patchCount, body, after)
		}
	})

	for _, closedWhileDown := range []bool{false, true} {
		name := "still_live_recovers_preexisting_notice"
		if closedWhileDown {
			name = "closed_while_down_writes_terminal_without_stale_notice"
		}
		t.Run(name, func(t *testing.T) {
			p := newGlobalApprovalPersona()
			ix := makeLocalBashPermission("ix_p210_pre2", "worker", "/tmp", "codex", "echo p210pre", "sandbox")
			p.interactions = []persona.Interaction{ix}
			p.resolveErr = &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: http.StatusConflict, Cause: persona.ErrInteractionQueued, QueuePreexisting: true}

			bot := &monitorFakeBot{failPatchErr: errors.New("temporary lark 502")}
			e, st, cfg := newMonitorTestEngine(t, bot, p)
			cfg.AutoApprovePermissions = newAutoApprovePermissionsConfig(t.TempDir(), true).AutoApprovePermissions

			t0 := time.Now().Add(permissionGracePeriod)
			seed := globalApprovalsState{
				Items: map[string]globalApprovalRecord{
					"ix:ix_p210_pre2": {
						Key:                 "ix:ix_p210_pre2",
						Kind:                "interaction",
						QuestionID:          "ix_p210_pre2",
						Title:               "操作审批",
						ChatID:              "oc_owner",
						CardMsgID:           "om_p210_pre2",
						AlreadySubmitted:    true,
						AutoQueuedOrigin:    true,
						AutoQueuedProbes:    1,
						RequiresClientClick: true,
						DegradeReason:       "queued_timeout",
						TimedOut:            true,
						SubmittedAt:         t0,
						SentAt:              t0.Add(approvalWait + time.Second),
					},
				},
			}
			raw, _ := json.Marshal(seed)
			if err := st.SetKV(globalApprovalsKVKey, string(raw)); err != nil {
				t.Fatal(err)
			}

			t320 := t0.Add(approvalWait + 20*time.Second)
			e.nowFn = func() time.Time { return t320 }
			e.RunMonitorTick(t.Context(), t320)

			persisted := e.snapshotGlobalApprovalsState().Items["ix:ix_p210_pre2"]
			if !persisted.AutoQueuedPreexisting || !persisted.ConflictNoticePending || !strings.Contains(persisted.ConflictNotice, "已有回答排队") {
				t.Fatalf("expected persisted ConflictNoticePending on probe #2 preexisting patch failure: %+v", persisted)
			}

			// Restart on same store with Lark healthy again.
			reopened, err := store.Open(st.Path())
			if err != nil {
				t.Fatal(err)
			}
			bot.mu.Lock()
			bot.failPatchErr = nil
			bot.mu.Unlock()
			if closedWhileDown {
				p.mu.Lock()
				p.interactions = nil
				p.mu.Unlock()
			}

			e2 := NewEngine(cfg, reopened, p, bot, nil)
			e2.nowFn = func() time.Time { return t320.Add(time.Minute) }
			e2.RunMonitorTick(t.Context(), t320.Add(time.Minute))

			bot.mu.Lock()
			patchCount := len(bot.patchedCards)
			var lastJSON string
			if patchCount > 0 {
				lastJSON = marshalBridgeCardUnescaped(t, bot.patchedCards[patchCount-1])
			}
			bot.mu.Unlock()

			if closedWhileDown {
				snap := e2.snapshotGlobalApprovalsState()
				if len(snap.Items) != 0 || snap.Terminal["ix:ix_p210_pre2"].At == 0 || patchCount != 1 || strings.Contains(lastJSON, "已有回答排队") {
					t.Fatalf("closed-while-down should close directly without stale preexisting notice: patches=%d body=%s snap=%+v", patchCount, lastJSON, snap)
				}
			} else {
				after := e2.snapshotGlobalApprovalsState().Items["ix:ix_p210_pre2"]
				if after.ConflictNoticePending || after.NeedsPatch || patchCount != 1 || !strings.Contains(lastJSON, "已有回答排队") {
					t.Fatalf("still-live restart did not recover preexisting conflict notice: patches=%d body=%s rec=%+v", patchCount, lastJSON, after)
				}
			}
		})
	}
}
