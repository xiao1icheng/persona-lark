// Author: xiaolicheng
package bridge

import (
	"context"
	"encoding/json"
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
	for _, code := range []int{http.StatusOK, http.StatusConflict} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			var local, outbound, plan atomic.Int32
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
					json.NewEncoder(w).Encode(map[string]any{"interactions": []persona.Interaction{ix, out}})
					return
				case "GET /api/v1/task-plans":
					json.NewEncoder(w).Encode(map[string]any{"plans": []persona.TaskPlan{makePendingPlan("p", "worker", "test", "")}})
					return
				case "POST /api/v1/interactions/local/resolve":
					local.Add(1)
				case "POST /api/v1/interactions/out/resolve":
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
			now := time.Now()
			run := func() {
				e.RunPermissionAutoApprovePass(t.Context(), now)
				e.RunOutboundAutoApprovePass(t.Context(), now)
				e.RunTaskPlanAutoApprovePass(t.Context(), now)
				e.RunMonitorTick(t.Context(), now)
			}
			run()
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

func TestFormConflictRetiresAcrossRestart(t *testing.T) {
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
			if strings.Contains(patch, "PRIVATE_NOTE") || strings.Contains(patch, `"template":"green"`) || !strings.Contains(patch, "失效") || len(e.snapshotGlobalApprovalsState().Items) != 0 {
				t.Fatal(patch)
			}
			e = NewEngine(e.cfg, e.store, e.persona, bot, nil)
			for range 11 {
				if err := e.HandleCardAction(t.Context(), act); err != nil {
					t.Fatal(err)
				}
			}
			if sent := e.RunMonitorTick(t.Context(), now.Add(time.Hour)); sent != 0 || h.posts.Load() != 1 || len(bot.patchedCards) != 1 {
				t.Fatalf("sent=%d posts=%d patches=%d", sent, h.posts.Load(), len(bot.patchedCards))
			}
		})
	}
}
