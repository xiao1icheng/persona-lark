// Author: xiaolicheng
package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Regression for AV-11a/b:
// 1. Crash-truncated partial WAL tail must be cleanly repaired without resetting seq=1 / prev_hash=genesis.
// 2. Oversized (>1MB) tampered WAL line must fail verification (Intact=false) instead of returning Intact=true.
func TestAuditAV11_WAL_CrashRecoveryAndOversizedLineVerification(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st.SetWriteGate(false, "step1")
	_, _ = st.SetWriteGate(true, "step2")

	// Locate WAL file and simulate a crash mid-write leaving a truncated partial line without trailing newline.
	entries, err := os.ReadDir(filepath.Join(dir, "journal"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected WAL file in journal/: err=%v", err)
	}
	walPath := filepath.Join(dir, "journal", entries[0].Name())
	f, err := os.OpenFile(walPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"seq":3,"event":"partial_crash`)
	_ = f.Close()

	// Appending a new record must cleanly repair the corrupt partial tail and continue at seq=3 with intact hash chain!
	_, _ = st.SetWriteGate(false, "step3_after_crash")
	rep, err := st.VerifyJournalChain()
	if err != nil {
		t.Fatalf("VerifyJournalChain error: %v", err)
	}
	if !rep.Intact || rep.RecordsChecked != 3 || rep.LastSeq != 3 {
		t.Fatalf("expected intact 3-record WAL chain after crash recovery, got %+v", rep)
	}

	// Now append an oversized (>1.1MB) tampered line; VerifyJournalChain must detect corruption (Intact=false).
	f2, err := os.OpenFile(walPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f2.WriteString(`{"seq":4,"prev_hash":"bogus","hash":"bogus","detail":"` + strings.Repeat("X", 1100*1024) + `"}` + "\n")
	_ = f2.Close()

	rep2, err := st.VerifyJournalChain()
	if err != nil {
		t.Fatalf("VerifyJournalChain oversized unexpected err: %v", err)
	}
	if rep2.Intact {
		t.Fatalf("expected Intact=false on >1MB tampered WAL line, got %+v", rep2)
	}
}

// Regression for state.json compaction: verified/sent Outbox rows drop heavy Card payloads and terminal tasks are bounded.
func TestAudit_StateCompaction_DropsCardPayloadAndBoundsTerminalTasks(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	bigCard := map[string]any{"body": strings.Repeat("A", 8192)}
	it, _, err := st.EnqueueOutbox(OutboxItem{
		ID: "obx_big", IdempotencyKey: "k_big", Lane: "command", Op: "send_card", TargetID: "oc_1", Card: bigCard,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkOutboxVerified(it.ID, "om_remote_1"); err != nil {
		t.Fatal(err)
	}
	got, ok := st.GetOutbox(it.ID)
	if !ok {
		t.Fatal("missing outbox")
	}
	if got.Card != nil {
		t.Fatalf("expected heavy Card payload cleared after verified, got %v", got.Card)
	}
	if got.PayloadHash == "" || got.RemoteMessageID != "om_remote_1" {
		t.Fatalf("expected PayloadHash & RemoteMessageID preserved, got %+v", got)
	}

	// Insert 230 terminal tasks + 2 active tasks; active tasks must NEVER be pruned while terminal tasks stay capped at 200.
	base := time.Now().Add(-24 * time.Hour)
	for i := 0; i < 230; i++ {
		_ = st.UpsertTask(TaskRecord{
			TaskID: fmt.Sprintf("tsk_done_%03d", i), ChatID: "oc_1", Status: "done", CreatedAt: base.Add(time.Duration(i) * time.Second),
		})
	}
	_ = st.UpsertTask(TaskRecord{TaskID: "tsk_active_1", ChatID: "oc_1", Status: "running", CreatedAt: base})
	_ = st.UpsertTask(TaskRecord{TaskID: "tsk_active_2", ChatID: "oc_1", Status: "queued", CreatedAt: base})
	all := st.ListTasks(500)
	if len(all) > 202 {
		t.Fatalf("expected terminal tasks pruned to <=200 (+2 active), got %d", len(all))
	}
	if _, ok := st.GetTask("tsk_active_1"); !ok {
		t.Fatalf("active running task must never be pruned")
	}
	if _, ok := st.GetTask("tsk_active_2"); !ok {
		t.Fatalf("active queued task must never be pruned")
	}
}
