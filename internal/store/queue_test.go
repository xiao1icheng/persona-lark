// Author: xiaolicheng
package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestQueuePriorityOrderingOverflowAndMutations(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}

	// Configure max_queue_size = 2 and verify overflow safely parks in backlog.
	cap2 := 2
	conc4 := 4
	ctrl, err := st.UpdateQueueControl(3, 0, &conc4, &cap2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ctrl.MaxConcurrent != 4 || ctrl.MaxQueueSize != 2 || ctrl.Paused {
		t.Fatalf("unexpected queue control: %+v", ctrl)
	}

	t1, ov1, err := st.CreateQueuedTask(TaskRecord{Title: "低优任务", Prompt: "run p2", Priority: "P2", Status: "queued"}, 2)
	if err != nil || ov1 || t1.Status != "queued" {
		t.Fatalf("t1 create failed: rec=%+v ov=%v err=%v", t1, ov1, err)
	}
	t2, ov2, err := st.CreateQueuedTask(TaskRecord{Title: "高优任务", Prompt: "run p0", Priority: "P0", Status: "queued"}, 2)
	if err != nil || ov2 || t2.Status != "queued" {
		t.Fatalf("t2 create failed: rec=%+v ov=%v err=%v", t2, ov2, err)
	}
	// Third queued task must overflow safely into backlog rather than being dropped.
	t3, ov3, err := st.CreateQueuedTask(TaskRecord{Title: "溢出任务", Prompt: "run overflow", Priority: "P1", Status: "queued"}, 2)
	if err != nil || !ov3 || t3.Status != "backlog" {
		t.Fatalf("expected t3 overflow to backlog, got rec=%+v ov=%v err=%v", t3, ov3, err)
	}

	// Sorted queued order must put P0 before P2.
	sorted := st.ListQueuedTasksSorted()
	if len(sorted) != 2 || sorted[0].TaskID != t2.TaskID || sorted[1].TaskID != t1.TaskID {
		t.Fatalf("expected P0 (%s) before P2 (%s), got %+v", t2.TaskID, t1.TaskID, sorted)
	}

	// Explicit enqueue on full queue must return ErrQueueFull.
	if _, err := st.MutateQueueTask(t3.TaskID, "enqueue", TaskMutation{MaxQueueSize: 2}); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("expected ErrQueueFull when enqueuing into full queue, got %v", err)
	}

	// Defer t2 -> backlog, then enqueue t3 -> queued succeeds.
	if _, err := st.MutateQueueTask(t2.TaskID, "defer", TaskMutation{}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.MutateQueueTask(t3.TaskID, "enqueue", TaskMutation{MaxQueueSize: 2}); err != nil {
		t.Fatal(err)
	}

	// Move t1 up above t3 (crossing priority boundary P2 -> P1) and verify visible swap.
	if _, err := st.MutateQueueTask(t1.TaskID, "move_up", TaskMutation{}); err != nil {
		t.Fatal(err)
	}
	sorted = st.ListQueuedTasksSorted()
	if len(sorted) != 2 || sorted[0].TaskID != t1.TaskID {
		t.Fatalf("expected t1 at index 0 after move_up, got %+v", sorted)
	}

	// Move t3 to top -> becomes P0 and index 0.
	if _, err := st.MutateQueueTask(t3.TaskID, "move_top", TaskMutation{}); err != nil {
		t.Fatal(err)
	}
	sorted = st.ListQueuedTasksSorted()
	if sorted[0].TaskID != t3.TaskID || sorted[0].Priority != "P0" {
		t.Fatalf("expected t3 promoted to top P0, got %+v", sorted[0])
	}

	// Edit queued task & cancel -> stopped -> retry -> back to queued.
	ro := true
	edited, err := st.MutateQueueTask(t3.TaskID, "edit", TaskMutation{Title: "修改后标题", Prompt: "new prompt", Role: "fast", ReadOnly: &ro})
	if err != nil || edited.Title != "修改后标题" || !edited.ReadOnly {
		t.Fatalf("edit failed: rec=%+v err=%v", edited, err)
	}
	stopped, err := st.MutateQueueTask(t3.TaskID, "cancel", TaskMutation{})
	if err != nil || stopped.Status != "stopped" {
		t.Fatalf("cancel failed: rec=%+v err=%v", stopped, err)
	}
	retried, err := st.MutateQueueTask(t3.TaskID, "retry", TaskMutation{MaxQueueSize: 2})
	if err != nil || retried.Status != "queued" {
		t.Fatalf("retry failed: rec=%+v err=%v", retried, err)
	}

	// Deleting a running task must be rejected; cancelling it sets CancelRequested=true.
	_ = st.UpsertTask(TaskRecord{TaskID: "tsk_run", Title: "在跑任务", Prompt: "busy", Status: "running"})
	if _, err := st.MutateQueueTask("tsk_run", "delete", TaskMutation{}); err == nil {
		t.Fatal("expected deleting running task to be rejected")
	}
	stopReq, err := st.MutateQueueTask("tsk_run", "stop", TaskMutation{})
	if err != nil || !stopReq.CancelRequested || stopReq.Status != "running" {
		t.Fatalf("expected CancelRequested=true on running task, got %+v err=%v", stopReq, err)
	}
}

func TestReconcileStaleTasksPreservesBacklogAndResumableQueued(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	_ = st.UpsertTask(TaskRecord{TaskID: "tsk_run", Title: "running", Prompt: "p", Status: "running", CreatedAt: now})
	_ = st.UpsertTask(TaskRecord{TaskID: "tsk_wait", Title: "waiting", Prompt: "p", Status: "waiting", CreatedAt: now})
	_ = st.UpsertTask(TaskRecord{TaskID: "tsk_legacy_q", Title: "legacy queued", Prompt: "", Status: "queued", CreatedAt: now})
	_ = st.UpsertTask(TaskRecord{TaskID: "tsk_resumable_q", Title: "resumable queued", Prompt: "do work", Status: "queued", CreatedAt: now})
	_ = st.UpsertTask(TaskRecord{TaskID: "tsk_backlog", Title: "backlog", Prompt: "later", Status: "backlog", CreatedAt: now})

	rec := st.ReconcileStaleTasks("restart")
	if len(rec) != 3 {
		t.Fatalf("expected 3 reconciled tasks (running, waiting, legacy_q), got %d", len(rec))
	}
	if got, _ := st.GetTask("tsk_resumable_q"); got.Status != "queued" {
		t.Fatalf("resumable queued task must survive restart, got %q", got.Status)
	}
	if got, _ := st.GetTask("tsk_backlog"); got.Status != "backlog" {
		t.Fatalf("backlog task must survive restart, got %q", got.Status)
	}
}

func TestStopRequestSurvivesStaleWorkerWrites(t *testing.T) {
	for _, status := range []string{"running", "waiting"} {
		t.Run(status, func(t *testing.T) {
			worker, err := Open(filepath.Join(t.TempDir(), "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			studio, err := Open(worker.Path())
			if err != nil {
				t.Fatal(err)
			}
			rec := TaskRecord{TaskID: "slow", Status: status, Prompt: "work"}
			if err := worker.UpsertTask(rec); err != nil {
				t.Fatal(err)
			}
			req, err := studio.MutateQueueTask(rec.TaskID, "stop", TaskMutation{})
			if err != nil {
				t.Fatal(err)
			}
			rec.PersonaSessionID = "late-session"
			rec.CurrentStep = "progress"
			if err := worker.UpsertTask(rec); err != nil {
				t.Fatal(err)
			}
			for _, next := range []string{status, "done", "error"} {
				rec.Status = next
				_ = worker.UpsertTask(rec)
				got, _ := studio.GetTask(rec.TaskID)
				if !got.CancelRequested || got.Status != status || got.CurrentStep != req.CurrentStep || got.PersonaSessionID != "late-session" {
					t.Fatalf("after %s: status=%s pending=%t step=%q session=%q", next, got.Status, got.CancelRequested, got.CurrentStep, got.PersonaSessionID)
				}
			}
		})
	}
}
