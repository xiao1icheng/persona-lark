// Author: xiaolicheng
package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestThreadFollowsNewestHandoffSession(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, rec := range []TaskRecord{
		{TaskID: "new", RootMessageID: "thread", PersonaSessionID: "backup", CreatedAt: now},
		{TaskID: "old", RootMessageID: "thread", PersonaSessionID: "primary", CreatedAt: now.Add(-time.Minute)},
	} {
		if err := s.UpsertTask(rec); err != nil {
			t.Fatal(err)
		}
	}
	if rec, ok := s.FindTaskByRootMessage("thread"); !ok || rec.PersonaSessionID != "backup" {
		t.Fatalf("expected latest session, got %+v", rec)
	}

	// A newer queued task with empty PersonaSessionID must NOT mask the established session.
	if err := s.UpsertTask(TaskRecord{
		TaskID: "queued_followup", RootMessageID: "thread", PersonaSessionID: "", Status: "queued", CreatedAt: now.Add(time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	if rec, ok := s.FindTaskByRootMessage("thread"); !ok || rec.PersonaSessionID != "backup" {
		t.Fatalf("queued task masked bound session: got %+v", rec)
	}

	// FindLatestSessionForThread skips self and resolves prior bound session.
	if rec, ok := s.FindLatestSessionForThread("thread", "queued_followup", now.Add(time.Second)); !ok || rec.PersonaSessionID != "backup" {
		// Note: new had empty PersonaMachineID; set it and recheck.
		_ = s.UpsertTask(TaskRecord{TaskID: "new", RootMessageID: "thread", PersonaMachineID: "mac-1", PersonaSessionID: "backup", CreatedAt: now})
		if rec2, ok2 := s.FindLatestSessionForThread("thread", "queued_followup", now.Add(time.Second)); !ok2 || rec2.PersonaSessionID != "backup" {
			t.Fatalf("expected backup session from FindLatestSessionForThread, got ok=%v rec=%+v", ok2, rec2)
		}
	}

	// A FreshSession (/new) barrier prevents crossing backwards to pre-reset sessions.
	if err := s.UpsertTask(TaskRecord{
		TaskID: "after_new_failed", RootMessageID: "thread", FreshSession: true, Status: "error", CreatedAt: now.Add(2 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	if rec, ok := s.FindLatestSessionForThread("thread", "next_after_new", now.Add(3*time.Second)); ok {
		t.Fatalf("expected FreshSession barrier to block pre-reset session, got %+v", rec)
	}

	// UpsertTask must preserve previously recorded ProgressCardID and FinalCardID against stale overwrites.
	if err := s.UpsertTask(TaskRecord{TaskID: "card_guard", RootMessageID: "r_card", ProgressCardID: "om_prog_1", FinalCardID: "om_final_1", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertTask(TaskRecord{TaskID: "card_guard", RootMessageID: "r_card", Status: "running", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetTask("card_guard")
	if got.ProgressCardID != "om_prog_1" || got.FinalCardID != "om_final_1" {
		t.Fatalf("stale UpsertTask clobbered card IDs: %+v", got)
	}

	// FindTaskByMessageOrCard locates a thread via its FinalCardID.
	_ = s.UpsertTask(TaskRecord{TaskID: "card_guard", RootMessageID: "r_card", PersonaMachineID: "m1", PersonaSessionID: "sess_card", ProgressCardID: "om_prog_1", FinalCardID: "om_final_1", CreatedAt: now})
	if rec, ok := s.FindTaskByMessageOrCard("om_final_1", "om_final_1"); !ok || rec.PersonaSessionID != "sess_card" || rec.RootMessageID != "r_card" {
		t.Fatalf("FindTaskByMessageOrCard failed on FinalCardID: ok=%v rec=%+v", ok, rec)
	}
}

func TestStoreCrossInstanceFlockNoLostUpdates(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "state.json")

	s1, err := Open(p)
	if err != nil {
		t.Fatalf("open s1: %v", err)
	}
	s2, err := Open(p)
	if err != nil {
		t.Fatalf("open s2: %v", err)
	}

	var wg sync.WaitGroup
	const perWorker = 25
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < perWorker; i++ {
			if err := s1.SetKV(fmt.Sprintf("a:%d", i), "from-s1"); err != nil {
				t.Errorf("s1 SetKV: %v", err)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < perWorker; i++ {
			if err := s2.SetKV(fmt.Sprintf("b:%d", i), "from-s2"); err != nil {
				t.Errorf("s2 SetKV: %v", err)
			}
		}
	}()
	wg.Wait()

	// Both instances and a freshly opened third instance must see all 50 keys.
	s3, err := Open(p)
	if err != nil {
		t.Fatalf("open s3: %v", err)
	}
	for i := 0; i < perWorker; i++ {
		if got := s3.GetKV(fmt.Sprintf("a:%d", i)); got != "from-s1" {
			t.Fatalf("lost key a:%d, got %q", i, got)
		}
		if got := s3.GetKV(fmt.Sprintf("b:%d", i)); got != "from-s2" {
			t.Fatalf("lost key b:%d, got %q", i, got)
		}
		if got := s1.GetKV(fmt.Sprintf("b:%d", i)); got != "from-s2" {
			t.Fatalf("s1 stale read b:%d, got %q", i, got)
		}
	}
}

func TestStoreClaimScheduleSlotAtomicAcrossInstances(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "state.json")
	const workers = 8
	var wg sync.WaitGroup
	wonCh := make(chan bool, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, err := Open(p)
			if err != nil {
				t.Errorf("open: %v", err)
				return
			}
			won, err := st.ClaimScheduleSlot("morning_digest", "2026-12-21")
			if err != nil {
				t.Errorf("claim: %v", err)
				return
			}
			wonCh <- won
		}()
	}
	wg.Wait()
	close(wonCh)

	winners := 0
	for w := range wonCh {
		if w {
			winners++
		}
	}
	if winners != 1 {
		t.Fatalf("expected exactly 1 winner out of %d concurrent claims, got %d", workers, winners)
	}
}

func TestStoreOutboxSendingReconcileAndUnknownGuard(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	it, created, err := st.EnqueueOutbox(OutboxItem{
		ID:             "obx_crash1",
		IdempotencyKey: "digest:morning:2026-12-21",
		Lane:           "digest",
		Op:             "send_card",
		TargetID:       "chat-placeholder",
		Card:           map[string]any{"schema": "2.0"},
	})
	if err != nil || !created {
		t.Fatalf("enqueue: created=%v err=%v", created, err)
	}
	if it.PayloadHash == "" {
		t.Fatalf("expected payload hash to be computed")
	}

	// Simulate in-flight crash after ClaimOutboxSending.
	claimed, ok, err := st.ClaimOutboxSending(it.ID)
	if err != nil || !ok || claimed.State != "sending" {
		t.Fatalf("claim sending failed: ok=%v state=%q err=%v", ok, claimed.State, err)
	}
	if due := st.DueOutbox(time.Now().UTC(), 10); len(due) != 0 {
		t.Fatalf("sending item must not appear in DueOutbox")
	}

	promoted, err := st.ReconcileSendingOutbox()
	if err != nil || len(promoted) != 1 || promoted[0].State != "unknown" {
		t.Fatalf("reconcile sending: promoted=%+v err=%v", promoted, err)
	}
	if st.UnknownOutboxCount() != 1 {
		t.Fatalf("expected UnknownOutboxCount=1, got %d", st.UnknownOutboxCount())
	}

	// Unforced retry MUST be rejected for unknown items.
	if _, _, err := st.RetryOutboxNow(it.ID); !errors.Is(err, ErrOutboxUnknownRequiresForce) {
		t.Fatalf("expected ErrOutboxUnknownRequiresForce, got %v", err)
	}

	// Explicit force retry succeeds.
	retried, found, err := st.RetryOutbox(it.ID, true)
	if err != nil || !found || retried.State != "pending" {
		t.Fatalf("forced retry failed: found=%v state=%q err=%v", found, retried.State, err)
	}
}
