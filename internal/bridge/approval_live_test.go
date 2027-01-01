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
	t                           *testing.T
	requests, posts, routeReads atomic.Int64
	taskJSON                    string
	detailUnavailable           bool
	texts                       []string
	blockPost, blockSession     atomic.Bool

	mu                                                  sync.Mutex
	round, replyCode                                    int
	detailExtra                                         string
	supervisor, page, extra, phase, reply, interactions string
	messages                                            []string
	block                                               atomic.Bool
	earlySupervisor                                     bool
	entered, resume                                     chan struct{}
}

func (h *decisionHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.requests.Add(1)
	post := r.URL.Path == "/api/v1/sessions/m/sup/messages" || r.URL.Path == "/api/v1/interactions/q/resolve"
	if r.Method == http.MethodPost {
		h.posts.Add(1)
	}
	if post && r.Method != http.MethodPost || !post && r.Method != http.MethodGet {
		h.t.Errorf("unexpected %s %s, Persona client=%t", r.Method, r.URL.Path, r.Header.Get("X-Persona-Client") != "")
		http.Error(w, "method", 405)
		return
	}
	if r.URL.Path == "/api/v1/sessions" && h.blockSession.CompareAndSwap(true, false) || post && h.blockPost.CompareAndSwap(true, false) || r.URL.Path == "/api/v1/tasks/t" && h.block.CompareAndSwap(true, false) {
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
			h.routeReads.Add(1)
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
		task := fmt.Sprintf(`{"id":"t","phase":%q,"needs":{"since":%q},"active_ask":{"ask_id":"a","round":%d,"status":"pending","options":[{"label":"显示标题（推荐）","value":"real"},{"label":"保留","value":"keep"}]},"supervision":{"supervisor":%q,"reviews":[{"at":%q,"verdict":"needs_user","options":[{"label":"旧选项"}]}]}%s}`, h.phase, sinceOne, h.round, h.supervisor, "2026-12-28T00:00:00Z", h.extra)
		if h.round == 0 {
			task = fmt.Sprintf(`{"id":"t","phase":"needs_you","needs":{"since":%q},"supervision":{"supervisor":"sup","reviews":[{"at":%q,"verdict":"needs_user","options":[{"label":"显示标题（推荐）","value":"real"},{"label":"保留","value":"keep"}]}]}}`, sinceOne, sinceOne)
		}
		if h.taskJSON != "" {
			task = h.taskJSON
		}
		if !strings.EqualFold(strings.TrimSpace(h.phase), "needs_you") {
			task = fmt.Sprintf(`{"id":"t","phase":%q%s}`, h.phase, h.extra)
		}
		if strings.HasSuffix(r.URL.Path, "/t") {
			if h.detailUnavailable {
				w.WriteHeader(503)
				return
			}
			fmt.Fprintf(w, `{"task":%s%s}`, task, h.detailExtra)
		} else {
			fmt.Fprintf(w, `{"tasks":[%s]}`, task)
		}
	case "/api/v1/interactions/q/resolve":
		h.messages = append(h.messages, r.Method)
		if h.reply == "answer_queued" {
			w.WriteHeader(409)
		} else if h.replyCode != 0 {
			w.WriteHeader(h.replyCode)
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
		h.texts = append(h.texts, body.Text)
		h.messages = append(h.messages, body.ID)
		switch h.reply {
		case "disconnect":
			panic(http.ErrAbortHandler)
		case "stall":
			<-r.Context().Done()
			return
		}
		if h.replyCode != 0 {
			w.WriteHeader(h.replyCode)
		}
		fmt.Fprint(w, h.reply)
	default:
		h.t.Errorf("unexpected %s %s, Persona client=%t", r.Method, r.URL.Path, r.Header.Get("X-Persona-Client") != "")
		http.NotFound(w, r)
	}
}

func decisionEngine(t *testing.T) (*decisionHub, *Engine, *monitorFakeBot) {
	t.Helper()
	h := &decisionHub{t: t, round: 1, supervisor: "sup", page: `{"sessions":[{"session_id":"sup","machine_id":"m"}]}`, phase: "needs_you", reply: `{"ok":true}`, interactions: `{"interactions":[]}`, entered: make(chan struct{}), resume: make(chan struct{})}
	s := httptest.NewTLSServer(h)
	t.Cleanup(s.Close)
	c, err := persona.NewClient(s.URL, "test")
	if err != nil {
		t.Fatal(err)
	}
	c.HTTP.Transport = s.Client().Transport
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
	return e.HandleCardAction(context.Background(), CardAction{SenderOpenID: "ou_owner", ChatID: "oc_owner", MessageID: r.CardMsgID, Kind: "answer", QuestionID: r.QuestionID, Label: "opt:" + digest(value), Version: r.Version})
}

func TestLiveTaskPage51AndStrictValues(t *testing.T) {
	h, e, b := decisionEngine(t)
	e.RunMonitorTick(t.Context(), time.Now())
	r := onlyTask(t, e)
	if !r.SupervisorTargetVerified {
		t.Fatalf("page 2 supervisor not verified: %+v", r)
	}
	buttons := extractAnswerButtonActions(t, waitCardEvent(t, b.sentCh, time.Second, "task").card)
	if len(buttons) != 2 || buttons[0].text != "显示标题（推荐）" || buttons[0].label != "opt:"+digest("real") || buttons[0].questionID != r.QuestionID || buttons[1].label != "opt:"+digest("keep") {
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
		if r.DegradeReason != reason || r.SupervisorTargetVerified != (reason == "" || reason == "grants_execute") || len(b.sentCards) != 1 {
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
		h.earlySupervisor = false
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
	if err := <-result; err == nil || len(got.Options) != 0 || got.DegradeReason != "grants_execute" || len(h.ids()) != 0 {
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
	if r.QuestionID == next.QuestionID || len(b.sentCards) != 2 || len(b.patchedCards) != 2 ||
		b.patchedMsgIDs[0] != r.CardMsgID || b.patchedMsgIDs[1] != r.CardMsgID ||
		len(extractAnswerButtonActions(t, b.patchedCards[0])) != 0 ||
		!strings.Contains(marshalBridgeCardUnescaped(t, b.patchedCards[0]), reasonNotice("unconfirmed_round")) ||
		!strings.Contains(marshalBridgeCardUnescaped(t, b.patchedCards[1]), `"template":"grey"`) {
		t.Fatal("round not rotated safely")
	}
	h.change(func() { h.interactions = `{"interactions":[null]}` })
	e.RunMonitorTick(t.Context(), now)
	if len(b.sentCards) != 2 || len(b.patchedCards) != 2 || clickDecision(e, next, "real") == nil {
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
	h.replyCode = 422
	now := time.Now()
	e.RunMonitorTick(t.Context(), now)
	r := onlyTask(t, e)
	if clickDecision(e, r, "real") == nil {
		t.Fatal("accepted HTTP 422")
	}
	h.change(func() { h.round = 1; h.replyCode = 0 })
	e.RunMonitorTick(t.Context(), now)
	next := onlyTask(t, e)
	if next.CardMsgID != r.CardMsgID || next.Round != "a#1" || len(b.sentCards) != 1 {
		t.Fatal("lost alias", next)
	}
	if clickDecision(e, r, "real") == nil || len(h.ids()) != 1 {
		t.Fatal("pre-upgrade version accepted")
	}
	if err := clickDecision(e, next, "real"); err != nil {
		t.Fatal(err)
	}
	ids := h.ids()
	if len(ids) != 2 || ids[0] != ids[1] {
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
				h.replyCode, h.reply = http.StatusAccepted, `{"status":"queued"}`
			}
			now := time.Now()
			e.RunMonitorTick(t.Context(), now)
			e.patchRetryDelay = time.Millisecond
			if !queued {
				b.failPatchErr = errors.New("patch offline")
			}
			const secret = "FREE_PRIVATE_172"
			const note = "OTHER_PRIVATE_173"
			act := CardAction{Kind: "answer_form", QuestionID: "q", SenderOpenID: "ou_owner", ChatID: "oc_owner", MessageID: b.sentMsgIDs[0], FormValues: map[string]any{"q_0": secret, "q_1": "__other__", "custom_note": note}}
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

func TestPerQuestionOtherInputStaysPrivateOnPatchRetry(t *testing.T) {
	h, e, b := decisionEngine(t)
	h.phase = "working"
	h.interactions = `{"interactions":[{"id":"q","kind":"question","session_id":"cli","questions":[{"question":"q1","options":[{"label":"a1"},{"label":"b1"}]},{"question":"q2","options":[{"label":"a2"},{"label":"b2"}]}]}]}`
	now := time.Now()
	e.RunMonitorTick(t.Context(), now)
	e.patchRetryDelay = time.Millisecond
	b.failPatchErr = errors.New("patch offline")

	const secret1 = "PERQ_SECRET_901"
	const secret2 = "PERQ_SECRET_902"
	act := CardAction{
		Kind:         "answer_form",
		QuestionID:   "q",
		SenderOpenID: "ou_owner",
		ChatID:       "oc_owner",
		MessageID:    b.sentMsgIDs[0],
		FormValues: map[string]any{
			"q_0":       "__other__",
			"q_0_other": secret1,
			"q_1":       "__other__",
			"q_1_other": secret2,
		},
	}
	if err := e.HandleCardAction(t.Context(), act); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(e.pendingResolvedPatches) != 1 {
		t.Fatalf("expected 1 pending patch, got %d", len(e.pendingResolvedPatches))
	}
	state, err := os.ReadFile(e.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{string(state), fmt.Sprint(e.pendingResolvedPatches)} {
		if strings.Contains(raw, secret1) || strings.Contains(raw, secret2) {
			t.Fatal("per-question other secret leaked into cached state or pending patch")
		}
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
			act := CardAction{SenderOpenID: "ou_owner", ChatID: "oc_owner", MessageID: original.msgID, Kind: "answer", QuestionID: "q", Label: "second"}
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
			a := CardAction{SenderOpenID: "ou_owner", ChatID: "oc_owner", MessageID: b.sentMsgIDs[0], QuestionID: "q", Kind: "answer", Label: "second"}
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
	for _, tc := range []struct {
		name, task string
		reads      int64
	}{{"reserve", "", 5}, {"deadline", deadline("2036-01-01T00:00:00Z"), 2}} {
		t.Run(tc.name, func(t *testing.T) {
			h.change(func() { h.taskJSON = tc.task })
			before := h.requests.Load()
			err = clickDecision(e, r, "real")
			if reads := h.requests.Load() - before; !errors.Is(err, syscall.ENAMETOOLONG) || reads != tc.reads || h.posts.Load() != 0 || onlyTask(t, e).AlreadySubmitted {
				t.Fatalf("expected flush failure before POST, got %d requests, %d posts, error %v", reads, h.posts.Load(), err)
			}
		})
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

type unlockedPatchBot struct {
	Messenger
	check func()
}

func (b unlockedPatchBot) PatchCard(ctx context.Context, mid string, card map[string]any) error {
	b.check()
	return b.Messenger.PatchCard(ctx, mid, card)
}

func TestDecisionCombinedFailureSequence(t *testing.T) {
	h, e, b := decisionEngine(t)
	now := time.Now()
	e.nowFn = func() time.Time { return now }
	e.commandBot = unlockedPatchBot{e.commandBot, func() {
		if !e.globalApprovalsMu.TryLock() {
			t.Error("global approval lock held across Lark patch")
			return
		}
		e.globalApprovalsMu.Unlock()
	}}
	tick := func() { e.RunMonitorTick(t.Context(), now) }
	tick()
	r := onlyTask(t, e)
	if !r.SupervisorTargetVerified {
		t.Fatal("first round not active")
	}
	h.change(func() {
		h.detailExtra = `,"supervision":{"reviews":[{"at":"` + sinceOne + `","verdict":"needs_user","options":[{"value":"real","grants_execute":true}]}]}`
	})
	if clickDecision(e, r, "real") == nil || len(h.ids()) != 0 {
		t.Fatal("same-round privilege change allowed POST", h.ids())
	}
	if got := onlyTask(t, e); got.DegradeReason != "conflict" || len(b.patchedCards) != 1 ||
		!strings.Contains(marshalBridgeCardUnescaped(t, b.patchedCards[0]), reasonNotice("conflict")) {
		t.Errorf("click lost the verified reason: %q", got.DegradeReason)
	}
	tick()
	if got := onlyTask(t, e); got.DegradeReason != "conflict" || got.SupervisorTargetVerified {
		t.Fatal(got)
	}
	h.change(func() { h.detailExtra = `,"ask":{"id":"a","round":1,"state":"accepted"}` })
	tick()
	if got := onlyTask(t, e); got.DegradeReason != "conflict" || got.CardMsgID != r.CardMsgID {
		t.Fatal(got)
	}
	h.change(func() { h.detailExtra = ""; h.reply = `{"ok":true,"already":true}` })
	tick()
	if got := onlyTask(t, e); got.DegradeReason != "conflict" || got.SupervisorTargetVerified {
		t.Fatal(got)
	}
	h.change(func() { h.round++ })
	tick()
	prior := r
	r = onlyTask(t, e)
	if got := r; !got.SupervisorTargetVerified || got.CardMsgID == prior.CardMsgID {
		t.Fatal(got)
	}
	b.failPatchErr = errors.New("offline")
	if clickDecision(e, r, "real") == nil || len(h.ids()) != 1 {
		t.Fatal("uncertain receipt treated as success", h.ids())
	}
	if got := onlyTask(t, e); !got.AlreadySubmitted || !got.NeedsPatch || got.ChoiceHash != "" || got.SupervisorTargetVerified {
		t.Fatal(got)
	}
	reopened, err := store.Open(e.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	b.failPatchErr = nil
	e = NewEngine(e.cfg, reopened, e.persona, b, b)
	e.nowFn = func() time.Time { return now }
	h.change(func() { h.reply = `{"ok":true}` })
	for _, value := range []string{"keep", "real"} {
		if clickDecision(e, r, value) == nil || len(h.ids()) != 1 {
			t.Fatal("duplicate write after restart", h.ids())
		}
	}
	tick()
	last := func() string { return marshalBridgeCardUnescaped(t, b.patchedCards[len(b.patchedCards)-1]) }
	if got := onlyTask(t, e); got.NeedsPatch || !strings.Contains(last(), "回执尚未核实") || len(extractAnswerButtonActions(t, b.patchedCards[len(b.patchedCards)-1])) != 0 {
		t.Fatal(got, last())
	}
	now = now.Add(approvalWait)
	tick()
	if got := onlyTask(t, e); got.DegradeReason != "queued_timeout" || clickDecision(e, r, "keep") == nil || len(h.ids()) != 1 {
		t.Fatal(got, h.ids())
	}
	h.change(func() { h.phase = " DONE "; h.extra = `,"cancelled_at":"0001-01-01T00:00:00Z"` })
	tick()
	if len(e.snapshotGlobalApprovalsState().Items) != 0 || !strings.Contains(last(), `"template":"green"`) || len(b.sentCards) != 2 {
		t.Fatal("confirmed progress not closed", last())
	}
}

func TestDecisionUnknownReceiptAndAudit(t *testing.T) {
	for _, tc := range []struct {
		code int
		body string
	}{
		{200, ""}, {200, "{}"}, {200, `{"already":true}`}, {200, `{"ok":false,"queued":true}`}, {503, "unavailable"}, {408, ""}, {409, "answer_queued"},
	} {
		t.Run(fmt.Sprint(tc.code, tc.body), func(t *testing.T) {
			h, e, b := decisionEngine(t)
			h.replyCode, h.reply = tc.code, tc.body
			e.RunMonitorTick(t.Context(), time.Now())
			r := onlyTask(t, e)
			if clickDecision(e, r, "real") == nil || clickDecision(e, r, "keep") == nil || len(h.ids()) != 1 {
				t.Errorf("expected one attempt, got %v", h.ids())
			}
			if len(b.patchedCards) == 0 || !strings.Contains(marshalBridgeCardUnescaped(t, b.patchedCards[0]), "回执尚未核实") {
				t.Error("missing unknown-receipt card")
			}
			for _, a := range e.store.ListAudit(100) {
				if a.Kind == "global_approval_error" && strings.Contains(a.Message, fmt.Sprintf("status=%d", tc.code)) {
					return
				}
			}
			t.Error("missing error audit")
		})
	}
}

func TestDecisionPatchLockAndPhase(t *testing.T) {
	h, e, b := decisionEngine(t)
	e.commandBot = unlockedPatchBot{e.commandBot, func() {
		if !e.globalApprovalsMu.TryLock() {
			t.Error("global lock during patch")
			return
		}
		e.globalApprovalsMu.Unlock()
	}}
	now := time.Now()
	e.RunMonitorTick(t.Context(), now)
	r := onlyTask(t, e)
	if err := clickDecision(e, r, "real"); err != nil {
		t.Fatal(err)
	}
	h.change(func() { h.phase = "NEEDS_YOU" })
	e.RunMonitorTick(t.Context(), now.Add(approvalWait))
	if len(e.snapshotGlobalApprovalsState().Items) != 1 {
		t.Error("mixed case retired card")
	}
	h.change(func() { h.phase = "done"; h.extra = `,"cancelled_at":"0001-01-01T00:00:00Z"` })
	e.RunMonitorTick(t.Context(), now.Add(approvalWait))
	if !strings.Contains(marshalBridgeCardUnescaped(t, b.patchedCards[len(b.patchedCards)-1]), `"template":"green"`) {
		t.Error("zero timestamp voided completed task")
	}
}

func TestDecisionLostTransportAfterPOST(t *testing.T) {
	for _, tc := range []struct {
		mode string
		kind persona.ErrorKind
	}{
		{"disconnect", persona.ErrKindNetwork}, {"stall", persona.ErrKindTimeout},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			h, e, b := decisionEngine(t)
			h.reply = tc.mode
			e.RunMonitorTick(t.Context(), time.Now())
			r := onlyTask(t, e)
			e.cardActionTimeout = 500 * time.Millisecond
			err := clickDecision(e, r, "real")
			if kind, _ := persona.ClassifyError(err); kind != tc.kind {
				t.Fatalf("expected %v got %v", tc.kind, err)
			}
			h.change(func() { h.reply = `{"ok":true}` })
			if clickDecision(e, r, "keep") == nil || len(h.ids()) != 1 || !onlyTask(t, e).AlreadySubmitted ||
				len(b.patchedCards) != 1 || !strings.Contains(marshalBridgeCardUnescaped(t, b.patchedCards[0]), "回执尚未核实") {
				t.Fatal("lost reservation or wrong patch", h.ids())
			}
		})
	}
}

func TestDecisionSlowPatchCannotResurrectCancelledCard(t *testing.T) {
	h, e, b := decisionEngine(t)
	now := time.Now()
	e.RunMonitorTick(t.Context(), now)
	r := onlyTask(t, e)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.commandBot = unlockedPatchBot{e.commandBot, func() {
		once.Do(func() { close(entered); <-release })
	}}
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	done := make(chan error, 1)
	go func() { done <- clickDecision(e, r, "real") }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("patch never reached")
	}
	h.change(func() { h.phase = "canceled" })
	tick := make(chan struct{})
	go func() { e.RunMonitorTick(t.Context(), now); close(tick) }()
	select {
	case <-tick:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked Lark patch stalled monitor")
	}
	if cur := e.snapshotGlobalApprovalsState().Items[r.Key]; !cur.PendingExternalPatch || !cur.Void {
		t.Fatal("retirement missing", cur)
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	e.RunMonitorTick(t.Context(), now)
	if len(h.ids()) != 1 || len(e.snapshotGlobalApprovalsState().Items) != 0 || len(b.patchedCards) != 2 ||
		!strings.Contains(marshalBridgeCardUnescaped(t, b.patchedCards[1]), `"template":"grey"`) {
		t.Fatal("terminal patch lost", h.ids())
	}
}

func TestInteractionQueueReceiptVariantsAndRestart(t *testing.T) {
	for _, fields := range []string{`"queued":true`, `"queued_durable":true`, `"code":"answer_queued"`, `"status":"answer_queued"`, `"already":true,"answer_delivery":"queued"`} {
		t.Run(fields, func(t *testing.T) {
			h, e, b := decisionEngine(t)
			h.phase = "working"
			h.interactions = `{"interactions":[{"id":"q","kind":"question","questions":[{"question":"choose","options":[{"label":"first"},{"label":"second"}]}]}],"next_cursor":null}`
			h.reply = `{"ok":true,` + fields + `}`
			e.RunMonitorTick(t.Context(), time.Now())
			a := CardAction{SenderOpenID: "ou_owner", ChatID: "oc_owner", MessageID: b.sentMsgIDs[0], QuestionID: "q", Kind: "answer", Label: "first"}
			if err := e.HandleCardAction(t.Context(), a); !errors.Is(err, persona.ErrInteractionQueued) {
				t.Fatal(err)
			}
			cur := e.snapshotGlobalApprovalsState().Items["ix:q"]
			if !cur.AlreadySubmitted || cur.NeedsPatch || len(b.patchedCards) != 1 || !strings.Contains(marshalBridgeCardUnescaped(t, b.patchedCards[0]), "等待原客户端接收") {
				t.Fatal(cur)
			}
			if strings.Contains(fields, "already") && cur.ChoiceHash != "" {
				t.Error("existing queue attributed to this click")
			}
			reopened, err := store.Open(e.store.Path())
			if err != nil {
				t.Fatal(err)
			}
			second := NewEngine(e.cfg, reopened, e.persona, b, b)
			a.Label = "second"
			if err = second.HandleCardAction(t.Context(), a); !errors.Is(err, persona.ErrInteractionQueued) || len(h.ids()) != 1 {
				t.Fatal(err, h.ids())
			}
			h.change(func() { h.interactions = `{"interactions":[{"id":"next","kind":"question",` + fields + `}]}` })
			second.RunMonitorTick(t.Context(), time.Now())
			if next := second.snapshotGlobalApprovalsState().Items["ix:next"]; !next.AlreadySubmitted || next.ChoiceHash != "" {
				t.Fatal("queue omitted from list path", next)
			}
		})
	}
}
