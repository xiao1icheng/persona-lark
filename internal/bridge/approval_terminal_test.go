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
