// Author: xiaolicheng
package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLeaderLeaseEpochFencingAndWriteGate(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	base := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	l1, won, err := st.AcquireOrRenewLease("bridge-A", 101, 30*time.Second, base)
	if err != nil || !won || l1.Epoch != 1 {
		t.Fatalf("expected bridge-A acquire epoch 1, got lease=%+v won=%v err=%v", l1, won, err)
	}

	// Competing owner cannot steal an active lease before expiry.
	l2, won2, err := st.AcquireOrRenewLease("bridge-B", 202, 30*time.Second, base.Add(10*time.Second))
	if err != nil || won2 || l2.OwnerID != "bridge-A" || l2.Epoch != 1 {
		t.Fatalf("expected bridge-B rejected during active TTL, got lease=%+v won=%v err=%v", l2, won2, err)
	}

	// Same owner renews without bumping epoch.
	l1r, won1r, err := st.AcquireOrRenewLease("bridge-A", 101, 30*time.Second, base.Add(15*time.Second))
	if err != nil || !won1r || l1r.Epoch != 1 {
		t.Fatalf("expected bridge-A renew epoch 1, got lease=%+v won=%v err=%v", l1r, won1r, err)
	}

	// After expiry, bridge-B takes over and bumps epoch to 2.
	l2Take, won2Take, err := st.AcquireOrRenewLease("bridge-B", 202, 30*time.Second, base.Add(50*time.Second))
	if err != nil || !won2Take || l2Take.Epoch != 2 || l2Take.OwnerID != "bridge-B" {
		t.Fatalf("expected bridge-B takeover epoch 2, got lease=%+v won=%v err=%v", l2Take, won2Take, err)
	}

	// Enqueue an outbox item.
	it, created, err := st.EnqueueOutbox(OutboxItem{
		ID:             "ob-fence-1",
		IdempotencyKey: "idem-fence-1",
		Lane:           "command",
		Op:             "send_text",
		TargetID:       "chat-demo-1",
		Text:           "hello fenced delivery",
	})
	if err != nil || !created {
		t.Fatalf("EnqueueOutbox: created=%v err=%v", created, err)
	}

	// Zombie bridge-A with stale epoch 1 must be fenced out without mutating item state.
	if _, ok, err := st.ClaimOutboxSendingFenced(it.ID, 1); !errors.Is(err, ErrStaleLeaderEpoch) || ok {
		t.Fatalf("expected ErrStaleLeaderEpoch, got ok=%v err=%v", ok, err)
	}
	got, _ := st.GetOutbox(it.ID)
	if got.State != "pending" || got.Attempts != 0 {
		t.Fatalf("stale epoch should not mutate pending item, got %+v", got)
	}

	// Close emergency write-gate: even active leader epoch 2 must be blocked.
	wg, err := st.SetWriteGate(false, "incident_freeze")
	if err != nil || wg.Open || wg.Reason != "incident_freeze" {
		t.Fatalf("SetWriteGate(false): wg=%+v err=%v", wg, err)
	}
	if _, ok, err := st.ClaimOutboxSendingFenced(it.ID, 2); !errors.Is(err, ErrWriteGateClosed) || ok {
		t.Fatalf("expected ErrWriteGateClosed, got ok=%v err=%v", ok, err)
	}

	// Re-open write-gate: active epoch 2 succeeds and increments DispatchGen.
	if _, err := st.SetWriteGate(true, "resolved"); err != nil {
		t.Fatalf("SetWriteGate(true): %v", err)
	}
	claimed, ok, err := st.ClaimOutboxSendingFenced(it.ID, 2)
	if err != nil || !ok || claimed.State != "sending" || claimed.LeaderEpoch != 2 || claimed.DispatchGen != 1 {
		t.Fatalf("expected claimed epoch=2 gen=1, got %+v ok=%v err=%v", claimed, ok, err)
	}

	// Release lease gracefully allows immediate takeover by bridge-C at epoch 3.
	if err := st.ReleaseLease("bridge-B"); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	l3, won3, err := st.AcquireOrRenewLease("bridge-C", 303, 30*time.Second, base.Add(51*time.Second))
	if err != nil || !won3 || l3.Epoch != 3 {
		t.Fatalf("expected bridge-C immediate takeover epoch 3, got lease=%+v won=%v err=%v", l3, won3, err)
	}
}

func TestIdempotencyPayloadConflict(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	it1, created1, err := st.EnqueueOutbox(OutboxItem{
		ID:             "ob-idem-1",
		IdempotencyKey: "digest:daily:2026-12-21",
		Lane:           "digest",
		Op:             "send_text",
		TargetID:       "chat-demo-2",
		Text:           "payload A",
	})
	if err != nil || !created1 {
		t.Fatalf("first enqueue failed: %v", err)
	}

	// Exact same payload is idempotent no-op.
	it2, created2, err := st.EnqueueOutbox(OutboxItem{
		ID:             "ob-idem-2",
		IdempotencyKey: "digest:daily:2026-12-21",
		Lane:           "digest",
		Op:             "send_text",
		TargetID:       "chat-demo-2",
		Text:           "payload A",
	})
	if err != nil || created2 || it2.ID != it1.ID {
		t.Fatalf("expected idempotent hit returning ob-idem-1, got id=%s created=%v err=%v", it2.ID, created2, err)
	}

	// Different payload under same IdempotencyKey triggers explicit ErrIdempotencyPayloadConflict.
	_, created3, err := st.EnqueueOutbox(OutboxItem{
		ID:             "ob-idem-3",
		IdempotencyKey: "digest:daily:2026-12-21",
		Lane:           "digest",
		Op:             "send_text",
		TargetID:       "chat-demo-2",
		Text:           "payload B mutated",
	})
	if !errors.Is(err, ErrIdempotencyPayloadConflict) || created3 {
		t.Fatalf("expected ErrIdempotencyPayloadConflict, got created=%v err=%v", created3, err)
	}
}

func TestDeliveryJournalHashChainAndTamperDetection(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_, _, _ = st.AcquireOrRenewLease("bridge-wal", 42, 30*time.Second, time.Now().UTC())
	_, _, err = st.EnqueueOutbox(OutboxItem{
		ID:             "ob-wal-1",
		IdempotencyKey: "k-wal-1",
		Lane:           "digest",
		Op:             "send_text",
		TargetID:       "chat-wal",
		Text:           "audit body",
	})
	if err != nil {
		t.Fatalf("EnqueueOutbox: %v", err)
	}
	if _, _, err := st.ClaimOutboxSendingFenced("ob-wal-1", 1); err != nil {
		t.Fatalf("ClaimOutboxSendingFenced: %v", err)
	}
	if err := st.MarkOutboxUnknown("ob-wal-1", "", "rpc_timeout"); err != nil {
		t.Fatalf("MarkOutboxUnknown: %v", err)
	}
	if err := st.MarkOutboxVerified("ob-wal-1", "om_recovered_1"); err != nil {
		t.Fatalf("MarkOutboxVerified: %v", err)
	}

	// Verify hash chain is intact.
	rep, err := st.VerifyJournalChain()
	if err != nil {
		t.Fatalf("VerifyJournalChain: %v", err)
	}
	if !rep.Intact || rep.FilesChecked != 1 || rep.RecordsChecked < 5 || rep.LastSeq != int64(rep.RecordsChecked) {
		t.Fatalf("expected intact journal chain with >=5 records, got %+v", rep)
	}

	// Query filtered records.
	recs, err := st.QueryJournal(JournalFilter{OutboxID: "ob-wal-1", Event: "verified"})
	if err != nil || len(recs) != 1 || recs[0].RemoteMessageID != "om_recovered_1" {
		t.Fatalf("QueryJournal mismatch: recs=%+v err=%v", recs, err)
	}

	// Tamper with one byte in the WAL file and verify tamper detection fires.
	jDir := filepath.Join(dir, "journal")
	entries, err := os.ReadDir(jDir)
	if err != nil {
		t.Fatalf("ReadDir journal: %v", err)
	}
	var walPath string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".jsonl") {
			walPath = filepath.Join(jDir, e.Name())
			break
		}
	}
	if walPath == "" {
		t.Fatal("expected delivery-*.jsonl file")
	}
	raw, err := os.ReadFile(walPath)
	if err != nil {
		t.Fatalf("ReadFile wal: %v", err)
	}
	tampered := strings.Replace(string(raw), "om_recovered_1", "om_tampered_99", 1)
	if tampered == string(raw) {
		t.Fatal("expected tamper replacement to change content")
	}
	if err := os.WriteFile(walPath, []byte(tampered), 0o600); err != nil {
		t.Fatalf("WriteFile tampered wal: %v", err)
	}

	badRep, err := st.VerifyJournalChain()
	if err != nil {
		t.Fatalf("VerifyJournalChain tampered: %v", err)
	}
	if badRep.Intact || badRep.BrokenReason != "content_hash_tampered" {
		t.Fatalf("expected content_hash_tampered detection, got %+v", badRep)
	}
}

func TestOutboxReconcilableAndMetrics(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_, _, _ = st.EnqueueOutbox(OutboxItem{ID: "ob-u1", IdempotencyKey: "ku1", Lane: "command", Op: "send_text", TargetID: "c1", Text: "u1"})
	_ = st.MarkOutboxUnknown("ob-u1", "om_u1", "timeout")

	_, _, _ = st.EnqueueOutbox(OutboxItem{ID: "ob-s1", IdempotencyKey: "ks1", Lane: "command", Op: "send_text", TargetID: "c1", Text: "s1"})
	_ = st.MarkOutboxSentWithID("ob-s1", "om_s1", "transient readback error")

	_, _, _ = st.EnqueueOutbox(OutboxItem{ID: "ob-s2", IdempotencyKey: "ks2", Lane: "command", Op: "send_text", TargetID: "c1", Text: "s2"})
	_ = st.MarkOutboxSentWithID("ob-s2", "om_s2", "missing_readback_scope: im:message:readonly")

	// Fast-forward past the initial 5s NextVerifyAt delay.
	due := st.ReconcilableOutbox(time.Now().UTC().Add(10*time.Second), 6, 10)
	if len(due) != 2 {
		t.Fatalf("expected 2 reconcilable items (ob-u1 + ob-s1, excluding missing_readback_scope ob-s2), got %d: %+v", len(due), due)
	}

	if err := st.RecordOutboxVerifyAttempt("ob-u1", "still_502", time.Minute); err != nil {
		t.Fatalf("RecordOutboxVerifyAttempt: %v", err)
	}
	// Now ob-u1 is backed off for 1m so immediate check returns only ob-s1.
	due2 := st.ReconcilableOutbox(time.Now().UTC().Add(10*time.Second), 6, 10)
	if len(due2) != 1 || due2[0].ID != "ob-s1" {
		t.Fatalf("expected ob-u1 backed off and only ob-s1 due, got %+v", due2)
	}

	stats := st.OutboxStats()
	if stats.Total != 3 || stats.Unknown != 1 || stats.Sent != 2 || !stats.WriteGateOpen {
		t.Fatalf("unexpected OutboxStats: %+v", stats)
	}
}
