// Author: xiaolicheng
package bridge

import (
	"context"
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

type gatedPersona struct {
	mu          sync.Mutex
	gates       map[string]chan struct{}
	waitForIx   map[string]string // prompt substring -> ixID
	sessionIx   map[string]string // sessionID -> ixID
	sessionSt   map[string]string // sessionID -> working | done
	started     []string
	active      atomic.Int64
	maxActive   atomic.Int64
	interrupted atomic.Int64
	resolvedIx  map[string]bool
}

func newGatedPersona() *gatedPersona {
	return &gatedPersona{
		gates:      map[string]chan struct{}{},
		waitForIx:  map[string]string{},
		sessionIx:  map[string]string{},
		sessionSt:  map[string]string{},
		resolvedIx: map[string]bool{},
	}
}

func (g *gatedPersona) StartConversation(ctx context.Context, prompt, clientMsgID string) (string, string, error) {
	cur := g.active.Add(1)
	for {
		old := g.maxActive.Load()
		if cur <= old || g.maxActive.CompareAndSwap(old, cur) {
			break
		}
	}
	sid := "sess_" + clientMsgID
	g.mu.Lock()
	var matchedKey string
	var gate chan struct{}
	for k, ch := range g.gates {
		if strings.Contains(prompt, k) {
			matchedKey = k
			gate = ch
			break
		}
	}
	if matchedKey == "" {
		matchedKey = prompt
	}
	for k, ixID := range g.waitForIx {
		if strings.Contains(prompt, k) || strings.Contains(clientMsgID, k) {
			g.sessionIx[sid] = ixID
		}
	}
	g.sessionSt[sid] = "working"
	g.started = append(g.started, matchedKey)
	g.mu.Unlock()

	if gate != nil {
		go func() {
			select {
			case <-gate:
			case <-ctx.Done():
			}
			g.mu.Lock()
			g.sessionSt[sid] = "done"
			g.mu.Unlock()
			g.active.Add(-1)
		}()
		return "m1", sid, nil
	}
	// If waiting on interaction, stay working until resolved.
	g.mu.Lock()
	_, waitsIx := g.sessionIx[sid]
	if !waitsIx {
		g.sessionSt[sid] = "done"
		g.active.Add(-1)
	}
	g.mu.Unlock()
	return "m1", sid, nil
}

func (g *gatedPersona) SendMessage(ctx context.Context, machineID, sessionID, text, clientMsgID string) error {
	return nil
}

func (g *gatedPersona) GetItems(ctx context.Context, machineID, sessionID string, afterSeq int) (*persona.ItemsResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sessionSt[sessionID] != "done" {
		return &persona.ItemsResponse{ToSeq: 1}, nil
	}
	return &persona.ItemsResponse{
		ToSeq: 2,
		Items: []persona.Item{{ID: "i2_" + sessionID, Seq: 2, Role: "assistant", Kind: "text", Text: "完成:" + sessionID}},
	}, nil
}

func (g *gatedPersona) GetLatestTurnItems(ctx context.Context, machineID, sessionID string) (*persona.ItemsResponse, error) {
	return g.GetItems(ctx, machineID, sessionID, 0)
}

func (g *gatedPersona) ListSessions(ctx context.Context, limit int) ([]persona.SessionSummary, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]persona.SessionSummary, 0, len(g.sessionSt))
	for sid, st := range g.sessionSt {
		out = append(out, persona.SessionSummary{SessionID: sid, MachineID: "m1", Status: st})
	}
	return out, nil
}

func (g *gatedPersona) ListInteractions(ctx context.Context) ([]persona.Interaction, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []persona.Interaction
	for sid, ixID := range g.sessionIx {
		if !g.resolvedIx[ixID] {
			out = append(out, persona.Interaction{
				ID:        ixID,
				SessionID: sid,
				Kind:      "permission",
				Summary:   "确认执行敏感操作",
			})
		}
	}
	return out, nil
}

func (g *gatedPersona) ResolveInteraction(ctx context.Context, ixID string, payload map[string]any) error {
	g.mu.Lock()
	g.resolvedIx[ixID] = true
	for sid, id := range g.sessionIx {
		if id == ixID {
			g.sessionSt[sid] = "done"
			g.active.Add(-1)
		}
	}
	g.mu.Unlock()
	return nil
}

func (g *gatedPersona) ListTaskPlans(ctx context.Context, sessionID string) ([]persona.TaskPlan, error) {
	return nil, nil
}
func (g *gatedPersona) StartTaskPlan(ctx context.Context, planID string) error   { return nil }
func (g *gatedPersona) DismissTaskPlan(ctx context.Context, planID string) error { return nil }
func (g *gatedPersona) InterruptSession(ctx context.Context, machineID, sessionID string) error {
	g.interrupted.Add(1)
	return nil
}

func newQueueTestEngine(t *testing.T, maxConc int, p PersonaAPI) (*Engine, *store.Store, *fakeMessenger) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default(dir)
	cfg.OwnerOpenID = "owner_001"
	cfg.OwnerChatID = "oc_owner"
	cfg.MaxConcurrent = maxConc
	cfg.PollIntervalS = 0.02
	cfg.Workspaces = map[string]string{
		"alpha": filepath.Join(dir, "alpha"),
		"beta":  filepath.Join(dir, "beta"),
		"gamma": filepath.Join(dir, "gamma"),
	}
	cfg.DefaultCWD = cfg.Workspaces["alpha"]
	_, _ = config.Save(cfg)

	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	bot := &fakeMessenger{}
	eng := NewEngine(cfg, st, p, bot, bot)
	t.Cleanup(func() { _ = eng.Drain(3 * time.Second) })
	return eng, st, bot
}

// Cancel before cleanup, then join the dispatch loop before Drain and TempDir teardown.
func startTestQueueDispatcher(t *testing.T, eng *Engine, tick time.Duration) {
	t.Helper()
	ctx := t.Context()
	var dispatcher sync.WaitGroup
	dispatcher.Go(func() { eng.StartQueueDispatcher(ctx, tick) })
	t.Cleanup(dispatcher.Wait)
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	dl := time.Now().Add(timeout)
	for time.Now().Before(dl) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal(msg)
}

func TestDynamicSlotHotExpandGracefulShrinkAndPauseResume(t *testing.T) {
	gp := newGatedPersona()
	gate1 := make(chan struct{})
	gate2 := make(chan struct{})
	gate3 := make(chan struct{})
	gate4 := make(chan struct{})
	gp.gates["JOB1"] = gate1
	gp.gates["JOB2"] = gate2
	gp.gates["JOB3"] = gate3
	gp.gates["JOB4"] = gate4

	eng, st, _ := newQueueTestEngine(t, 1, gp)
	// Start paused so we can enqueue 4 tasks deterministically with priorities.
	if _, err := eng.SetQueuePaused(true); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct {
		id, prompt, cwd, pri string
	}{
		{"tsk_1", "JOB1", "/tmp/w1", "P1"},
		{"tsk_2", "JOB2", "/tmp/w2", "P0"},
		{"tsk_3", "JOB3", "/tmp/w3", "P2"},
		{"tsk_4", "JOB4", "/tmp/w4", "P1"},
	} {
		_, _, err := st.CreateQueuedTask(store.TaskRecord{
			TaskID: spec.id, Title: spec.prompt, Prompt: spec.prompt, CWD: spec.cwd, Priority: spec.pri, Status: "queued",
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	if eng.Status().ActiveTasks != 0 {
		t.Fatalf("paused queue must not launch tasks, got active=%d", eng.Status().ActiveTasks)
	}

	// Resume with concurrency=1 -> ONLY highest-priority P0 (JOB2) starts.
	if _, err := eng.SetQueuePaused(false); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, func() bool { return eng.Status().ActiveTasks == 1 }, "expected 1 active task")
	time.Sleep(60 * time.Millisecond)
	gp.mu.Lock()
	if len(gp.started) != 1 || gp.started[0] != "JOB2" {
		t.Fatalf("expected P0 JOB2 to start first, got %v", gp.started)
	}
	gp.mu.Unlock()

	// Hot-expand 1 -> 3 WITHOUT restart -> JOB1 & JOB4 (both P1) immediately start!
	if _, err := eng.SetMaxConcurrent(3); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, func() bool { return eng.Status().ActiveTasks == 3 }, "expected hot-expand to launch 3 active tasks")
	time.Sleep(60 * time.Millisecond)
	if r3, _ := st.GetTask("tsk_3"); r3.Status != "queued" {
		t.Fatalf("P2 JOB3 should still be queued at limit=3, got %s", r3.Status)
	}

	// Graceful shrink 3 -> 1 -> none of the 3 running tasks are killed, Shrinking==true, JOB3 stays queued.
	if _, err := eng.SetMaxConcurrent(1); err != nil {
		t.Fatal(err)
	}
	stNow := eng.Status()
	if !stNow.Shrinking || stNow.ActiveTasks != 3 || stNow.MaxConcurrent != 1 {
		t.Fatalf("expected graceful shrinking 3/1, got %+v", stNow)
	}

	// Release 2 tasks -> active drops to 1 (still >= limit 1), so JOB3 MUST still stay queued!
	close(gate2)
	close(gate1)
	waitUntil(t, 2*time.Second, func() bool { return eng.Status().ActiveTasks == 1 }, "expected active to drop to 1")
	time.Sleep(60 * time.Millisecond)
	if r3, _ := st.GetTask("tsk_3"); r3.Status != "queued" {
		t.Fatalf("JOB3 must wait until active drops below new limit 1, got %s", r3.Status)
	}

	// Release last active task (JOB4) -> active hits 0 (< 1) -> JOB3 launches and finishes!
	close(gate4)
	waitUntil(t, 2*time.Second, func() bool {
		r3, _ := st.GetTask("tsk_3")
		return r3.Status == "running" || r3.Status == "done"
	}, "expected JOB3 to start once active dropped below 1")
	close(gate3)
	waitUntil(t, 3*time.Second, func() bool {
		r3, _ := st.GetTask("tsk_3")
		return r3.Status == "done" && eng.Status().ActiveTasks == 0
	}, "expected JOB3 to complete cleanly with 0 leaked slots")
}

func TestAntiHeadOfLineBlockingOnSameCWD(t *testing.T) {
	gp := newGatedPersona()
	gateA := make(chan struct{})
	gp.gates["OP_A"] = gateA

	eng, st, _ := newQueueTestEngine(t, 2, gp)
	_ = eng.cfg.EffectiveNotifications()

	// Task A locks alpha; Task B (P0, also writes alpha) is ahead of Task C (P1, writes beta).
	// Dispatcher must skip blocked Task B and immediately run Task C on slot #2!
	_, _, _ = st.CreateQueuedTask(store.TaskRecord{TaskID: "tsk_a", Title: "OP_A", Prompt: "OP_A", CWD: "/tmp/alpha", Priority: "P0", Status: "queued"}, 0)
	eng.RunDispatchPass()
	waitUntil(t, 2*time.Second, func() bool {
		r, _ := st.GetTask("tsk_a")
		return r.Status == "running"
	}, "Task A should be running")

	_, _, _ = st.CreateQueuedTask(store.TaskRecord{TaskID: "tsk_b", Title: "OP_B", Prompt: "OP_B", CWD: "/tmp/alpha", Priority: "P0", Status: "queued"}, 0)
	_, _, _ = st.CreateQueuedTask(store.TaskRecord{TaskID: "tsk_c", Title: "BETA_C", Prompt: "BETA_C", CWD: "/tmp/beta", Priority: "P1", Status: "queued"}, 0)
	eng.RunDispatchPass()

	// Task C must complete WHILE Task A is still holding /tmp/alpha!
	waitUntil(t, 2*time.Second, func() bool {
		rc, _ := st.GetTask("tsk_c")
		return rc.Status == "done"
	}, "Task C on beta should bypass head-of-line blocked Task B")

	if rb, _ := st.GetTask("tsk_b"); rb.Status != "queued" {
		t.Fatalf("Task B should remain queued while Task A holds /tmp/alpha, got %s", rb.Status)
	}

	// Release Task A -> Task B automatically dispatches and completes!
	close(gateA)
	waitUntil(t, 3*time.Second, func() bool {
		rb, _ := st.GetTask("tsk_b")
		return rb.Status == "done" && eng.Status().ActiveTasks == 0
	}, "Task B should run and finish once Task A releases /tmp/alpha")
}

func TestWaitingTaskYieldsSlotAndResumesCleanly(t *testing.T) {
	gp := newGatedPersona()
	gp.waitForIx["WAIT1"] = "ix_w1"

	eng, st, _ := newQueueTestEngine(t, 1, gp)
	_, _, _ = st.CreateQueuedTask(store.TaskRecord{TaskID: "tsk_w1", Title: "待拍板任务", Prompt: "WAIT1", CWD: "/tmp/w1", Priority: "P0", Status: "queued"}, 0)
	_, _, _ = st.CreateQueuedTask(store.TaskRecord{TaskID: "tsk_w2", Title: "独立任务", Prompt: "FAST2", CWD: "/tmp/w2", Priority: "P1", Status: "queued"}, 0)

	eng.RunDispatchPass()

	// With limit=1, once tsk_w1 enters waiting, it must yield its slot so tsk_w2 completes!
	waitUntil(t, 3*time.Second, func() bool {
		r1, _ := st.GetTask("tsk_w1")
		r2, _ := st.GetTask("tsk_w2")
		return r1.Status == "waiting" && r2.Status == "done"
	}, "tsk_w2 should finish while tsk_w1 yields slot in waiting state")

	// Owner approves ix_w1 -> tsk_w1 resumes and finishes with 0 leaked slots!
	if err := eng.HandleCardAction(context.Background(), CardAction{
		EventID: "ev_ans_w1", SenderOpenID: "owner_001", Kind: "answer", QuestionID: "ix_w1", Label: "允许",
	}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		r1, _ := st.GetTask("tsk_w1")
		return r1.Status == "done" && eng.Status().ActiveTasks == 0
	}, "tsk_w1 should finish after approval with 0 leaked slots")
}

func TestCrossProcessCancelAndRestartRecoveryAndLarkQueueCommands(t *testing.T) {
	gp := newGatedPersona()
	gateSlow := make(chan struct{})
	gp.gates["SLOW_JOB"] = gateSlow

	eng, st, bot := newQueueTestEngine(t, 2, gp)
	_, _, _ = st.CreateQueuedTask(store.TaskRecord{TaskID: "tsk_slow", Title: "SLOW_JOB", Prompt: "SLOW_JOB", CWD: "/tmp/s1", Priority: "P1", Status: "queued"}, 0)
	eng.RunDispatchPass()
	waitUntil(t, 2*time.Second, func() bool {
		r, _ := st.GetTask("tsk_slow")
		return r.Status == "running"
	}, "SLOW_JOB should be running")

	// Simulate Studio requesting stop via state.json CancelRequested=true.
	if _, err := st.MutateQueueTask("tsk_slow", "stop", store.TaskMutation{}); err != nil {
		t.Fatal(err)
	}
	eng.SyncQueueControl()
	waitUntil(t, 2*time.Second, func() bool {
		r, _ := st.GetTask("tsk_slow")
		return r.Status == "stopped" && eng.Status().ActiveTasks == 0
	}, "cross-process cancel should stop running task and release slot")

	// Test Lark /queue commands: add, size, cap, pause, resume, board.
	send := func(id, text string) {
		if _, err := eng.HandleMessage(context.Background(), InboundMessage{
			EventID: id, MessageID: "m_" + id, ChatID: "oc_owner", ChatType: "p2p",
			SenderOpenID: "owner_001", Text: text,
		}); err != nil {
			t.Fatalf("command %q failed: %v", text, err)
		}
	}
	send("q1", "/queue add @beta 排查异步对账延迟")
	send("q2", "/queue size 5")
	send("q3", "/queue cap 12")
	send("q4", "/queue pause")
	send("q5", "/queue")

	if eng.Status().MaxConcurrent != 5 || eng.Status().MaxQueueSize != 12 || !eng.Status().QueuePaused {
		t.Fatalf("unexpected queue state after Lark commands: %+v", eng.Status())
	}
	snap := st.GetQueueSnapshot(5, 12, 10)
	if len(snap.Backlog) != 1 || !strings.Contains(snap.Backlog[0].Title, "排查异步对账延迟") {
		t.Fatalf("expected 1 backlog task from /queue add, got %+v", snap.Backlog)
	}

	// Verify card action queue_resume resumes queue.
	if err := eng.HandleCardAction(context.Background(), CardAction{
		EventID: "ca_resume", SenderOpenID: "owner_001", Kind: "queue_resume", MessageID: "om_card_q",
	}); err != nil {
		t.Fatal(err)
	}
	if eng.Status().QueuePaused {
		t.Fatal("expected queue_resume card action to resume queue")
	}
	bot.mu.Lock()
	sentCards := bot.sent
	patchedCards := bot.patched
	bot.mu.Unlock()
	if sentCards < 4 || patchedCards == 0 {
		t.Fatalf("expected queue cards sent and patched, got sent=%d patched=%d", sentCards, patchedCards)
	}

	// Restart recovery: fresh Engine on same state.json preserves queued task and auto-resumes via StartQueueDispatcher.
	_, _, _ = st.CreateQueuedTask(store.TaskRecord{TaskID: "tsk_survive", Title: "SURVIVE", Prompt: "SURVIVE", CWD: "/tmp/s2", Priority: "P0", Status: "queued"}, 0)
	eng2 := NewEngine(eng.cfg, st, newGatedPersona(), bot, bot)
	if n := eng2.ReconcileOnStartup(context.Background()); n != 0 {
		t.Fatalf("expected 0 reconciled tasks when only resumable queued/backlog exist, got %d", n)
	}
	t.Cleanup(func() { _ = eng2.Drain(3 * time.Second) })
	startTestQueueDispatcher(t, eng2, 30*time.Millisecond)
	waitUntil(t, 2*time.Second, func() bool {
		r, _ := st.GetTask("tsk_survive")
		return r.Status == "done"
	}, "persisted queued task should auto-resume after restart")
}

func TestHotToggleSerializeSameCWDUnlocksTrueParallelismAndRaceFree(t *testing.T) {
	gp := newGatedPersona()
	gates := make([]chan struct{}, 4)
	for i := 0; i < 4; i++ {
		gates[i] = make(chan struct{})
		gp.gates[string(rune('A'+i))+"_SAME_CWD"] = gates[i]
	}

	eng, st, _ := newQueueTestEngine(t, 4, gp)
	// Confirm default serialize_same_cwd=true serializes 4 write tasks on the exact same default directory to 1.
	for i := 0; i < 4; i++ {
		name := string(rune('A'+i)) + "_SAME_CWD"
		_, _, err := st.CreateQueuedTask(store.TaskRecord{
			TaskID: "tsk_same_" + string(rune('a'+i)),
			Title:  name,
			Prompt: name,
			CWD:    "/tmp/shared-default-projects",
			Role:   "main",
			Status: "queued",
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	eng.RunDispatchPass()
	waitUntil(t, 2*time.Second, func() bool { return eng.Status().ActiveTasks == 1 }, "expected exactly 1 active task under serialize_same_cwd=true")
	time.Sleep(80 * time.Millisecond)
	if got := eng.Status().ActiveTasks; got != 1 {
		t.Fatalf("expected same-CWD serialization to cap active tasks at 1, got %d", got)
	}

	// Simulate cross-process hot disable (as Studio / Sidebar switch does) + SyncQueueControl + concurrent monitor tick.
	off := false
	if _, err := st.UpdateQueueControlWithCWDLock(4, 0, nil, nil, nil, &off); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 5; i++ {
			eng.SyncQueueControl()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 5; i++ {
			_ = eng.Status()
		}
	}()
	wg.Wait()
	eng.RunDispatchPass()

	// Without restarting Bridge, all 4 tasks on the same CWD must immediately execute in parallel!
	waitUntil(t, 3*time.Second, func() bool {
		return eng.Status().ActiveTasks == 4 && gp.maxActive.Load() >= 4
	}, "expected all 4 same-CWD tasks to run in parallel after disabling serialize_same_cwd")
	if eng.Status().SerializeSameCWD {
		t.Fatalf("expected Status().SerializeSameCWD == false")
	}

	for _, ch := range gates {
		close(ch)
	}
	waitUntil(t, 3*time.Second, func() bool { return eng.Status().ActiveTasks == 0 }, "expected all 4 parallel tasks to finish with 0 leaked slots")

	// Also verify Lark `/queue cwdlock on` and `/queue cwdlock off` commands persist to both store & config.json.
	if _, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID: "ev_cwd_on", MessageID: "m_cwd_on", ChatID: "oc_owner", ChatType: "p2p",
		SenderOpenID: "owner_001", Text: "/queue cwdlock on",
	}); err != nil {
		t.Fatal(err)
	}
	if !eng.Status().SerializeSameCWD {
		t.Fatalf("expected /queue cwdlock on to enable SerializeSameCWD")
	}
	reloaded, err := config.Load(eng.cfg.StudioHome)
	if err != nil || !reloaded.EffectiveNotifications().SerializeSameCWD {
		t.Fatalf("expected config.json serialize_same_cwd=true after /queue cwdlock on, got cfg=%+v err=%v", reloaded, err)
	}
	if _, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID: "ev_cwd_off", MessageID: "m_cwd_off", ChatID: "oc_owner", ChatType: "p2p",
		SenderOpenID: "owner_001", Text: "/queue cwdlock off",
	}); err != nil {
		t.Fatal(err)
	}
	if eng.Status().SerializeSameCWD {
		t.Fatalf("expected /queue cwdlock off to disable SerializeSameCWD")
	}
	reloaded, err = config.Load(eng.cfg.StudioHome)
	if err != nil || reloaded.EffectiveNotifications().SerializeSameCWD {
		t.Fatalf("expected config.json serialize_same_cwd=false after /queue cwdlock off, got cfg=%+v err=%v", reloaded, err)
	}
}

type delayedStartPersona struct {
	*gatedPersona
	starting chan struct{}
	resume   chan struct{}
}

func (p *delayedStartPersona) StartConversation(ctx context.Context, prompt, clientMsgID string) (string, string, error) {
	close(p.starting)
	select {
	case <-p.resume:
		return p.gatedPersona.StartConversation(ctx, prompt, clientMsgID)
	case <-ctx.Done():
		return "", "", ctx.Err()
	}
}

func TestQueueStopDuringSessionStart(t *testing.T) {
	p := &delayedStartPersona{newGatedPersona(), make(chan struct{}), make(chan struct{})}
	gate := make(chan struct{})
	p.gates["slow"] = gate
	eng, st, _ := newQueueTestEngine(t, 1, p)
	defer close(gate)
	release := sync.OnceFunc(func() { close(p.resume) })
	defer release()

	studio, err := store.Open(st.Path())
	if err != nil {
		t.Fatal(err)
	}
	task, _, err := studio.CreateQueuedTask(store.TaskRecord{Prompt: "slow", Status: "queued"}, 0)
	if err != nil || eng.RunDispatchPass() != 1 {
		t.Fatalf("dispatch: %v", err)
	}
	select {
	case <-p.starting:
	case <-time.After(3 * time.Second):
		t.Fatal("session did not start")
	}
	for range 2 {
		if _, err := studio.MutateQueueTask(task.TaskID, "stop", store.TaskMutation{}); err != nil {
			t.Fatal(err)
		}
	}
	release()
	waitUntil(t, 3*time.Second, func() bool {
		r, _ := studio.GetTask(task.TaskID)
		return r.PersonaSessionID != ""
	}, "session binding should survive the stop request")
	late, _ := studio.GetTask(task.TaskID)
	if !late.CancelRequested {
		t.Fatal("late session write erased the stop request")
	}

	var syncs sync.WaitGroup
	for range 4 {
		syncs.Go(func() { eng.SyncQueueControl() })
	}
	syncs.Wait()
	waitUntil(t, 3*time.Second, func() bool {
		return !eng.isTaskInFlight(task.TaskID) && eng.slotPool.InUse() == 0
	}, "stop did not release the slot")
	_ = st.UpsertTask(late)
	got, _ := studio.GetTask(task.TaskID)
	if got.Status != "stopped" || got.CancelRequested || !strings.Contains(got.LastSummary, "手动停止") || p.interrupted.Load() != 1 {
		t.Fatalf("status=%s pending=%t summary=%q interrupts=%d", got.Status, got.CancelRequested, got.LastSummary, p.interrupted.Load())
	}
}

func TestQueueStopWinsOverLateResultAndRetry(t *testing.T) {
	eng, st, bot := newQueueTestEngine(t, 1, newGatedPersona())
	rec := store.TaskRecord{TaskID: "late", Status: "running", Prompt: "work", ProgressCardID: "card"}
	if err := st.UpsertTask(rec); err != nil {
		t.Fatal(err)
	}
	if _, err := st.MutateQueueTask(rec.TaskID, "stop", store.TaskMutation{}); err != nil {
		t.Fatal(err)
	}
	rec.Status = "done"
	eng.finishTurn(t.Context(), rec, false, "task_done", "late result")
	stopped, _ := st.GetTask(rec.TaskID)
	if stopped.Status != "stopped" || stopped.CancelRequested || bot.patched != 1 {
		t.Fatalf("expected only the stop notification, status=%s patches=%d", stopped.Status, bot.patched)
	}

	if _, err := st.MutateQueueTask(rec.TaskID, "retry", store.TaskMutation{}); err != nil {
		t.Fatal(err)
	}
	// A stale queue snapshot, a delayed interrupt receipt and an old worker
	// result must all leave the new attempt alone.
	eng.honorStopRequest(rec.TaskID)
	_ = st.UpsertTask(stopped)
	eng.finishTurn(t.Context(), rec, false, "task_done", "late result")
	retry, _ := st.GetTask(rec.TaskID)
	if retry.Status != "queued" || retry.CancelRequested || retry.LastSummary != "" || bot.patched != 1 {
		t.Fatalf("retry overwritten: status=%s summary=%q patches=%d", retry.Status, retry.LastSummary, bot.patched)
	}
	for _, entry := range st.ListAudit(20) {
		if entry.Kind == "task_done" {
			t.Fatal("stale result published a completion audit")
		}
	}
	if eng.RunDispatchPass() != 1 {
		t.Fatal("retry was not dispatched")
	}
	if err := eng.Drain(3 * time.Second); err != nil {
		t.Fatal(err)
	}
	if final, _ := st.GetTask(rec.TaskID); final.Status != "done" || eng.slotPool.InUse() != 0 {
		t.Fatalf("retry failed: status=%s slots=%d", final.Status, eng.slotPool.InUse())
	}
}
