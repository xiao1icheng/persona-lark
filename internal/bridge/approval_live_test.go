// Author: xiaolicheng
package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

const sinceOne = "2026-12-29T00:00:00Z"

type decisionHub struct {
	mu                                                  sync.Mutex
	round                                               int
	supervisor, page, extra, phase, reply, interactions string
	messages                                            []string
	block                                               atomic.Bool
	earlySupervisor                                     bool
	entered, resume                                     chan struct{}
}

func (h *decisionHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/v1/tasks/t" && h.block.CompareAndSwap(true, false) {
		close(h.entered)
		select {
		case <-h.resume:
		case <-r.Context().Done():
			return
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	switch r.URL.Path {
	case "/api/v1/task-plans":
		fmt.Fprint(w, `{"plans":[]}`)
	case "/api/v1/interactions":
		fmt.Fprint(w, h.interactions)
	case "/api/v1/sessions":
		if r.URL.Query().Get("cursor") == "old+2" {
			fmt.Fprint(w, h.page)
			return
		}
		var first []persona.SessionSummary
		for i := range 50 {
			first = append(first, persona.SessionSummary{ID: fmt.Sprint(i), MachineID: "m"})
		}
		if h.earlySupervisor {
			first[0] = persona.SessionSummary{ID: "sup", MachineID: "m"}
		}
		json.NewEncoder(w).Encode(map[string]any{"sessions": first, "next_cursor": "old+2"})
	case "/api/v1/tasks", "/api/v1/tasks/t":
		task := fmt.Sprintf(`{"id":"t","phase":%q,"needs":{"since":%q},"active_ask":{"ask_id":"a","round":%d,"status":"pending","options":[{"label":"显示标题（推荐）","value":"real"},{"label":"保留","value":"keep"}]},"supervision":{"supervisor":%q,"reviews":[{"at":%q,"verdict":"needs_user","options":[{"label":"旧选项"}]}]}%s}`, h.phase, sinceOne, h.round, h.supervisor, sinceOne, h.extra)
		if h.round == 0 {
			task = fmt.Sprintf(`{"id":"t","phase":"needs_you","needs":{"since":%q},"supervision":{"supervisor":"sup","reviews":[{"at":%q,"verdict":"needs_user","options":[{"label":"显示标题（推荐）","value":"real"},{"label":"保留","value":"keep"}]}]}}`, sinceOne, sinceOne)
		}
		if h.phase != "needs_you" {
			task = fmt.Sprintf(`{"id":"t","phase":%q}`, h.phase)
		}
		if strings.HasSuffix(r.URL.Path, "/t") {
			fmt.Fprintf(w, `{"task":%s}`, task)
		} else {
			fmt.Fprintf(w, `{"tasks":[%s]}`, task)
		}
	case "/api/v1/interactions/q/resolve":
		h.messages = append(h.messages, r.Method)
		if h.reply == "answer_queued" {
			w.WriteHeader(409)
		}
		fmt.Fprint(w, h.reply)
	case "/api/v1/sessions/m/sup/messages":
		var body struct {
			ID   string `json:"client_msg_id"`
			Text string `json:"text"`
		}
		if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&body) != nil || body.ID == "" || body.Text == "" {
			http.Error(w, "bad request", 400)
			return
		}
		h.messages = append(h.messages, body.ID)
		fmt.Fprint(w, h.reply)
	default:
		http.NotFound(w, r)
	}
}

func decisionEngine(t *testing.T) (*decisionHub, *Engine, *monitorFakeBot) {
	t.Helper()
	h := &decisionHub{round: 1, supervisor: "sup", page: `{"sessions":[{"session_id":"sup","machine_id":"m"}]}`, phase: "needs_you", reply: `{"ok":true}`, interactions: `{"interactions":[]}`, entered: make(chan struct{}), resume: make(chan struct{})}
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	c, err := persona.NewClient(s.URL, "test")
	if err != nil {
		t.Fatal(err)
	}
	b := &monitorFakeBot{sentCh: make(chan fakeCardEvent, 16), patchedCh: make(chan fakeCardEvent, 16)}
	e, _, _ := newMonitorTestEngine(t, b, c)
	return h, e, b
}

func onlyTask(t *testing.T, e *Engine) globalApprovalRecord {
	t.Helper()
	for _, r := range e.snapshotGlobalApprovalsState().Items {
		if r.Kind == "task_need" && !r.PendingExternalPatch {
			return r
		}
	}
	t.Fatal("no task card")
	return globalApprovalRecord{}
}

func clickDecision(e *Engine, r globalApprovalRecord, value string) error {
	return e.HandleCardAction(context.Background(), CardAction{SenderOpenID: "ou_owner", ChatID: "oc_owner", MessageID: r.CardMsgID, Kind: "answer", QuestionID: r.QuestionID, Label: value})
}

func TestLiveTaskPage51AndStrictValues(t *testing.T) {
	h, e, b := decisionEngine(t)
	e.RunMonitorTick(t.Context(), time.Now())
	r := onlyTask(t, e)
	if !r.SupervisorTargetVerified {
		t.Fatalf("page 2 supervisor not verified: %+v", r)
	}
	buttons := extractAnswerButtonActions(t, waitCardEvent(t, b.sentCh, time.Second, "task").card)
	if len(buttons) != 2 || buttons[0].text != "显示标题（推荐）" || buttons[0].label != "real" || buttons[0].questionID != r.QuestionID || buttons[1].label != "keep" {
		t.Fatal(buttons)
	}
	for _, bad := range []string{"A", "显示标题", "显示标题（推荐）", "REAL", " real "} {
		if clickDecision(e, r, bad) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if len(h.ids()) != 0 {
		t.Fatal("posted invalid option")
	}
	if err := clickDecision(e, r, "real"); err != nil || len(h.ids()) != 1 {
		t.Fatal(err, h.ids())
	}
}

func TestLiveInteractionBusyIsNotDesktop(t *testing.T) {
	for _, reason := range []string{"busy", "turn_busy"} {
		ix := persona.Interaction{ID: "cxq_busy", SessionID: "cli-session", AnswerWaitReason: reason}
		if yes, _ := interactionClientOnlyGuidance(ix); yes || isQueued(ix) {
			t.Fatalf("%q misreported as desktop or queued", reason)
		}
	}
}

func (h *decisionHub) change(fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	fn()
}

func (h *decisionHub) ids() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.messages...)
}

func TestTaskUpgradesAndRevokesSameMessage(t *testing.T) {
	h, e, b := decisionEngine(t)
	now := time.Now()
	tick := func(reason string) globalApprovalRecord {
		t.Helper()
		e.RunMonitorTick(t.Context(), now)
		r := onlyTask(t, e)
		if r.DegradeReason != reason || r.SupervisorTargetVerified != (reason == "") || len(b.sentCards) != 1 {
			t.Fatalf("reason %q: %+v sends=%d", reason, r, len(b.sentCards))
		}
		if reason != "" && clickDecision(e, r, "real") == nil {
			t.Fatalf("allowed degraded: %q", reason)
		}
		return r
	}
	h.supervisor = ""
	first := tick("missing_supervisor")
	if !strings.Contains(marshalBridgeCardUnescaped(t, b.sentCards[0]), reasonNotice(first.DegradeReason)) {
		t.Fatal("missing first-card reason")
	}
	h.change(func() { h.supervisor = "sup"; h.page = `{"sessions":[{"id":"other"}]}` })
	tick("missing_machine")
	h.change(func() { h.page = `{"sessions":[{"id":"sup","machine_id":"m"}]}` })
	live := tick("")
	if live.CardMsgID != first.CardMsgID || len(b.patchedCards) != 2 || len(extractAnswerButtonActions(t, b.patchedCards[1])) != 2 {
		t.Fatal("did not upgrade original")
	}
	h.change(func() { h.earlySupervisor = true })
	for _, tc := range []struct{ page, reason string }{
		{`{"sessions":[{"id":"sup","machine_id":"other"}]}`, "machine_conflict"},
		{`{"sessions":[{"id":"sup"}]}`, "missing_machine"},
		{`{"sessions":[null]}`, "upstream_error"},
	} {
		h.change(func() { h.page = tc.page })
		if clickDecision(e, live, "real") == nil {
			t.Fatal("changed ownership not rechecked")
		}
		tick(tc.reason)
	}
	h.change(func() {
		h.page = `{"sessions":[{"id":"sup","machine_id":"m"}]}`
		h.extra = `,"asks":[{"ask_id":"a","round":1,"grants_execute":true}]`
	})
	tick("grants_execute")
	tick("grants_execute")
	if len(h.ids()) != 0 {
		t.Fatal("POST while revoked")
	}
	var counts map[string]int
	if _, err := e.store.GetJSON(store.ApprovalDegradeCounts, &counts); err != nil || counts["grants_execute"] != 1 || counts["missing_machine"] != 2 {
		t.Fatal(err, counts)
	}
}

func TestTaskRevokeDuringClick(t *testing.T) {
	h, e, _ := decisionEngine(t)
	now := time.Now()
	e.RunMonitorTick(t.Context(), now)
	r := onlyTask(t, e)
	h.block.Store(true)
	result := make(chan error, 1)
	go func() { result <- clickDecision(e, r, "real") }()
	select {
	case <-h.entered:
	case <-time.After(2 * time.Second):
		close(h.resume)
		t.Fatal("callback did not reach live GET")
	}
	// The concurrent monitor revokes, but the callback's GET will see the original good data.
	h.change(func() { h.extra = `,"ask":{"ask_id":"a","round":1,"grants_execute":true}` })
	e.RunMonitorTick(t.Context(), now)
	got := onlyTask(t, e)
	h.change(func() { h.extra = "" })
	close(h.resume)
	if err := <-result; err == nil || got.SupervisorTargetVerified || got.DegradeReason != "grants_execute" || len(h.ids()) != 0 {
		t.Fatal("TOCTOU", err, got, h.ids())
	}
}

func TestTaskRoundRotationAndLinkedInteraction(t *testing.T) {
	h, e, b := decisionEngine(t)
	now := time.Now()
	e.RunMonitorTick(t.Context(), now)
	r := onlyTask(t, e)
	h.change(func() { h.round = 2 })
	if clickDecision(e, r, "real") == nil {
		t.Fatal("accepted stale round")
	}
	e.RunMonitorTick(t.Context(), now)
	next := onlyTask(t, e)
	if r.QuestionID == next.QuestionID || len(b.sentCards) != 2 || len(b.patchedCards) != 1 || strings.Contains(marshalBridgeCardUnescaped(t, b.patchedCards[0]), `"template":"green"`) {
		t.Fatal("round not rotated safely")
	}
	h.change(func() { h.interactions = `{"interactions":[null]}` })
	e.RunMonitorTick(t.Context(), now)
	if len(b.sentCards) != 2 || len(b.patchedCards) != 1 || clickDecision(e, next, "real") == nil {
		t.Fatal("invalid ix snapshot affected card")
	}
	h.change(func() {
		h.interactions = `{"interactions":[{"id":"runtime","kind":"question"}]}`
		h.extra = `,"interaction_id":"ix:runtime"`
	})
	e.RunMonitorTick(t.Context(), now)
	if got := onlyTask(t, e); got.DegradeReason != "live_interaction" || got.SupervisorTargetVerified || clickDecision(e, next, "real") == nil || len(h.ids()) != 0 {
		t.Fatal(got, h.ids())
	}
	if strings.Contains(marshalBridgeCardUnescaped(t, b.patchedCards[len(b.patchedCards)-1]), `"template":"green"`) {
		t.Fatal("suppression turned green")
	}
}

func TestTaskReceiptAliasRetryAndProgress(t *testing.T) {
	h, e, b := decisionEngine(t)
	h.round = 0
	h.reply = `{"ok":false,"queued":true}`
	now := time.Now()
	e.RunMonitorTick(t.Context(), now)
	r := onlyTask(t, e)
	if clickDecision(e, r, "real") == nil {
		t.Fatal("accepted ok=false")
	}
	h.change(func() { h.round = 1; h.reply = `{}` })
	e.RunMonitorTick(t.Context(), now)
	next := onlyTask(t, e)
	if next.CardMsgID != r.CardMsgID || next.Round != "a#1" || len(b.sentCards) != 1 {
		t.Fatal("lost alias", next)
	}
	if clickDecision(e, r, "real") == nil || clickDecision(e, r, "keep") == nil {
		t.Fatal("accepted empty receipt")
	}
	h.change(func() { h.reply = `{"ok":true}` })
	if err := clickDecision(e, r, "real"); err != nil {
		t.Fatal(err)
	}
	ids := h.ids()
	if len(ids) != 4 || ids[0] != ids[1] || ids[1] == ids[2] || ids[3] != ids[0] {
		t.Fatal(ids)
	}
	if !onlyTask(t, e).AlreadySubmitted || !strings.Contains(marshalBridgeCardUnescaped(t, b.patchedCards[len(b.patchedCards)-1]), "已通知督办处理中") {
		t.Fatal("no waiting patch")
	}
	h.change(func() { h.interactions = `{}` })
	e.RunMonitorTick(t.Context(), now.Add(approvalWait+time.Second))
	if got := onlyTask(t, e); got.DegradeReason != "queued_timeout" || !got.AlreadySubmitted {
		t.Fatal(got)
	}
	h.change(func() { h.phase = "working"; h.interactions = `{"interactions":[]}` })
	e.RunMonitorTick(t.Context(), now.Add(approvalWait+2*time.Second))
	if len(e.snapshotGlobalApprovalsState().Items) != 0 || !strings.Contains(marshalBridgeCardUnescaped(t, b.patchedCards[len(b.patchedCards)-1]), `"template":"green"`) {
		t.Fatal("progress not reflected")
	}
}

const formInteraction = `{"interactions":[{"id":"q","kind":"question","session_id":"cli","questions":[{"question":"free"},{"question":"choice","options":[{"label":"first"},{"label":"second"}]}]}]}`

func TestQueuedFormAndPrivateRetry(t *testing.T) {
	for _, queued := range []bool{false, true} {
		t.Run(fmt.Sprint(queued), func(t *testing.T) {
			h, e, b := decisionEngine(t)
			h.phase = "working"
			h.interactions = formInteraction
			if queued {
				h.reply = "answer_queued"
			}
			now := time.Now()
			e.RunMonitorTick(t.Context(), now)
			e.patchRetryDelay = time.Millisecond
			if !queued {
				b.failPatchErr = errors.New("patch offline")
			}
			const secret = "FREE_PRIVATE_172"
			const note = "OTHER_PRIVATE_173"
			act := CardAction{Kind: "answer_form", QuestionID: "q", SenderOpenID: "ou_owner", MessageID: b.sentMsgIDs[0], FormValues: map[string]any{"q_0": secret, "q_1": "__other__", "custom_note": note}}
			err := e.HandleCardAction(t.Context(), act)
			if queued {
				if !errors.Is(err, persona.ErrInteractionQueued) {
					t.Fatal(err)
				}
				e.RunMonitorTick(t.Context(), now.Add(approvalWait+time.Second))
				r := e.snapshotGlobalApprovalsState().Items["ix:q"]
				if !r.AlreadySubmitted || r.DegradeReason != "queued_timeout" {
					t.Fatal(r)
				}
				for _, kind := range []string{"answer", "answer_form"} {
					act.Kind = kind
					if err = e.HandleCardAction(t.Context(), act); !errors.Is(err, persona.ErrInteractionQueued) {
						t.Fatal(err)
					}
				}
				h.change(func() { h.interactions = `{"interactions":[]}` })
				e.RunMonitorTick(t.Context(), now.Add(approvalWait+2*time.Second))
				if len(b.patchedCards) < 3 || strings.Contains(marshalBridgeCardUnescaped(t, b.patchedCards[len(b.patchedCards)-1]), `"template":"green"`) {
					t.Fatal("timeout disappearance turned green")
				}
			} else if err != nil || len(e.pendingResolvedPatches) != 1 {
				t.Fatal(err, len(e.pendingResolvedPatches))
			}
			if len(h.ids()) != 1 {
				t.Fatal(h.ids())
			}
			state, err := os.ReadFile(e.store.Path())
			if err != nil {
				t.Fatal(err)
			}
			for _, raw := range []string{string(state), fmt.Sprint(e.pendingResolvedPatches)} {
				if strings.Contains(raw, secret) || strings.Contains(raw, note) {
					t.Fatal("private form values cached")
				}
			}
		})
	}
}

func TestActiveQueueOwnershipBeforeSubmit(t *testing.T) {
	for _, form := range []bool{false, true} {
		t.Run(fmt.Sprint(form), func(t *testing.T) {
			h, e, b := decisionEngine(t)
			h.phase = "working"
			h.interactions = `{"interactions":[{"id":"q","session_id":"cli","kind":"question","questions":[{"question":"choose","options":[{"label":"first"},{"label":"second"}]}]}]}`
			if form {
				h.interactions = formInteraction
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			done := make(chan bool, 1)
			go func() {
				rec := store.TaskRecord{TaskID: "active", ChatID: "oc_owner", PersonaSessionID: "cli", Status: "running"}
				done <- e.handlePendingInteractions(ctx, &rec, map[string]bool{}, "summary")
			}()
			original := waitCardEvent(t, b.sentCh, time.Second, "active approval")
			h.change(func() {
				h.interactions = strings.Replace(h.interactions, `"id":"q"`, `"id":"q","answer_delivery":"queued","queued_answer":"first"`, 1)
			})
			act := CardAction{SenderOpenID: "ou_owner", MessageID: original.msgID, Kind: "answer", QuestionID: "q", Label: "second"}
			if form {
				act.Kind = "answer_form"
				act.FormValues = map[string]any{"q_0": "second", "q_1": "1"}
			}
			if err := e.HandleCardAction(ctx, act); !errors.Is(err, persona.ErrInteractionQueued) {
				t.Fatal(err)
			}
			if <-done || len(h.ids()) > 0 {
				t.Fatal("POST or success despite queue owned by other endpoint")
			}
			q := e.snapshotGlobalApprovalsState().Items["ix:q"]
			if !q.AlreadySubmitted || q.ChoiceHash != "" || q.CardMsgID != original.msgID {
				t.Fatal(q)
			}
			raw := marshalBridgeCardUnescaped(t, waitCardEvent(t, b.patchedCh, time.Second, "waiting patch").card)
			if strings.Contains(raw, "second") || strings.Contains(raw, "回原客户端") || !strings.Contains(raw, "等待原客户端接收") {
				t.Fatal(raw)
			}
			// The queue stays locked even if a subsequent live read omits answer_delivery.
			h.change(func() { h.interactions = formInteraction })
			reopened, err := store.Open(e.store.Path())
			if err != nil {
				t.Fatal(err)
			}
			second := NewEngine(e.cfg, reopened, e.persona, b, b)
			if err := second.HandleCardAction(ctx, act); !errors.Is(err, persona.ErrInteractionQueued) || len(h.ids()) != 0 {
				t.Fatal(err, h.ids())
			}
		})
	}
}

func TestLegacyReminderNeutralAndNoDuplicateAction(t *testing.T) {
	p := newGlobalApprovalPersona()
	b := &monitorFakeBot{}
	e, _, cfg := newMonitorTestEngine(t, b, p)
	cfg.Notifications.ApprovalRemindMin = 1
	now := time.Now()
	for i, client := range []bool{true, false} {
		id := fmt.Sprint(i)
		key := "ix:" + id
		p.interactions = append(p.interactions, persona.Interaction{ID: id, Kind: "question", SessionID: "cli", Summary: "审批"})
		if err := e.commitGlobalApprovalSent(key, globalApprovalRecord{Key: key, Kind: "interaction", QuestionID: id, Title: "原卡", SentAt: now.Add(-time.Hour), RequiresClientClick: client, ClientHint: "旧提示：权限解锁", Options: []string{"批准"}}); err != nil {
			t.Fatal(err)
		}
	}
	e.RunMonitorTick(t.Context(), now)
	if len(b.sentCards) != 2 {
		t.Fatal(len(b.sentCards))
	}
	for i, card := range b.sentCards {
		raw := marshalBridgeCardUnescaped(t, card)
		if len(extractAnswerButtonActions(t, card)) != 0 || strings.Contains(raw, "权限解锁") || i == 0 && !strings.Contains(raw, reasonNotice("")) {
			t.Fatal(raw)
		}
	}
}

func TestQueuedDeliveryBeforeAndAfterExpiry(t *testing.T) {
	for _, expired := range []bool{true, false} {
		t.Run(fmt.Sprint(expired), func(t *testing.T) {
			h, e, b := decisionEngine(t)
			now := time.Now().Truncate(time.Second)
			e.nowFn = func() time.Time { return now }
			h.phase = "working"
			h.interactions = fmt.Sprintf(`{"interactions":[{"id":"q","kind":"question","expires_at":%q,"questions":[{"question":"choose","options":[{"label":"first"},{"label":"second"}]}]}]}`, now.Add(time.Minute).Format(time.RFC3339))
			h.reply = `{"answer_delivery":"queued"}`
			e.RunMonitorTick(t.Context(), now)
			a := CardAction{SenderOpenID: "ou_owner", MessageID: b.sentMsgIDs[0], QuestionID: "q", Kind: "answer", Label: "second"}
			if err := e.HandleCardAction(t.Context(), a); !errors.Is(err, persona.ErrInteractionQueued) {
				t.Fatal(err)
			}
			r := e.snapshotGlobalApprovalsState().Items["ix:q"]
			if r.ChoiceHash != safeAuditRef("second") || r.CardMsgID != a.MessageID {
				t.Fatal(r)
			}
			h.change(func() { h.interactions = `{"interactions":[]}` })
			delta := time.Second
			if expired {
				delta = time.Minute
			}
			e.RunMonitorTick(t.Context(), now.Add(delta))
			raw := marshalBridgeCardUnescaped(t, b.patchedCards[len(b.patchedCards)-1])
			if expired != strings.Contains(raw, `"template":"grey"`) || !expired != strings.Contains(raw, `"template":"green"`) {
				t.Fatal(raw)
			}
		})
	}
}

func TestDecisionReservationWriteFailureNoPOST(t *testing.T) {
	h, e, _ := decisionEngine(t)
	e.RunMonitorTick(t.Context(), time.Now())
	r := onlyTask(t, e)
	raw, err := os.ReadFile(e.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), strings.Repeat("a", 245))
	if err = os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	e.store, err = store.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	err = clickDecision(e, r, "real")
	if !errors.Is(err, syscall.ENAMETOOLONG) || len(h.ids()) != 0 || onlyTask(t, e).AlreadySubmitted {
		t.Fatalf("expected actual flush failure before POST, got %v %v", err, h.ids())
	}
}

func TestTaskConcurrentDoubleClickAndCancel(t *testing.T) {
	h, e, b := decisionEngine(t)
	e.RunMonitorTick(t.Context(), time.Now())
	r := onlyTask(t, e)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { _ = clickDecision(e, r, "real") })
	}
	wg.Wait()
	if len(h.ids()) != 1 || !onlyTask(t, e).AlreadySubmitted {
		t.Fatal(h.ids())
	}
	h.change(func() { h.phase = "cancelled" })
	e.RunMonitorTick(t.Context(), time.Now())
	if len(b.patchedCards) != 2 || !strings.Contains(marshalBridgeCardUnescaped(t, b.patchedCards[1]), `"template":"grey"`) {
		t.Fatal("cancelled decision must be grey")
	}
}

func TestInteractionDesktopTransitionAndQueue(t *testing.T) {
	h, e, b := decisionEngine(t)
	h.phase = "working"
	h.interactions = formInteraction
	now := time.Now()
	e.RunMonitorTick(t.Context(), now)
	mid := b.sentMsgIDs[0]
	h.change(func() {
		h.interactions = strings.Replace(formInteraction, `"id":"q"`, `"id":"q","agent":"codex-desktop"`, 1)
	})
	e.RunMonitorTick(t.Context(), now)
	r := e.snapshotGlobalApprovalsState().Items["ix:q"]
	if r.DegradeReason != "desktop_native" || !r.RequiresClientClick || r.CardMsgID != mid || len(b.patchedCards) != 1 {
		t.Fatalf("desktop transition not recorded: %+v", r)
	}
	h.change(func() { h.interactions = strings.Replace(h.interactions, `"id":"q"`, `"id":"q","status":"queued"`, 1) })
	e.RunMonitorTick(t.Context(), now)
	r = e.snapshotGlobalApprovalsState().Items["ix:q"]
	if r.DegradeReason != "" || !r.AlreadySubmitted || len(b.sentCards) != 1 || len(b.patchedCards) != 2 || !strings.Contains(marshalBridgeCardUnescaped(t, b.patchedCards[1]), "等待原客户端接收") {
		t.Fatalf("queue must supersede desktop: %+v", r)
	}
}
