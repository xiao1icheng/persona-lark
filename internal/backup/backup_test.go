// Author: xiaolicheng
package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSplitPGPassword_StripsSecretFromArgv(t *testing.T) {
	dsn := "postgres://alice:SuperSecretPass99@127.0.0.1:5432/persona?sslmode=disable"
	safe, pw := splitPGPassword(dsn)
	if pw != "SuperSecretPass99" {
		t.Fatalf("expected extracted password, got %q", pw)
	}
	if strings.Contains(safe, "SuperSecretPass99") {
		t.Fatalf("safe DSN still contains password: %q", safe)
	}
	if !strings.Contains(safe, "postgres://alice@127.0.0.1:5432/persona") {
		t.Fatalf("unexpected safe DSN: %q", safe)
	}
}

func TestListSnapshots_UsesSidecarSHA256WithoutRehashing(t *testing.T) {
	dir := t.TempDir()
	sqlPath := filepath.Join(dir, "persona-pg-20261226-030000.sql")
	if err := os.WriteFile(sqlPath, []byte("-- test sql dump\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Pre-write a valid 64-hex sidecar marker distinct from actual content hash to prove ListSnapshots
	// reads the sidecar in O(1) instead of streaming every .sql file on every /api/overview poll.
	fakeSidecar := strings.Repeat("a", 64)
	if err := os.WriteFile(sqlPath+".sha256", []byte(fakeSidecar+"  persona-pg-20261226-030000.sql\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	snaps, err := ListSnapshots(dir)
	if err != nil || len(snaps) != 1 {
		t.Fatalf("ListSnapshots failed: len=%d err=%v", len(snaps), err)
	}
	if snaps[0].SHA256 != fakeSidecar {
		t.Fatalf("expected sidecar SHA256 %q, got %q (re-hashed unnecessarily)", fakeSidecar, snaps[0].SHA256)
	}

	// Missing sidecar should compute real SHA256 and materialize the .sha256 sidecar.
	sql2 := filepath.Join(dir, "persona-pg-20261226-040000.sql")
	body2 := []byte("-- second dump\n")
	if err := os.WriteFile(sql2, body2, 0o600); err != nil {
		t.Fatal(err)
	}
	wantSum := sha256.Sum256(body2)
	wantHex := hex.EncodeToString(wantSum[:])
	snaps2, err := ListSnapshots(dir)
	if err != nil || len(snaps2) != 2 {
		t.Fatalf("ListSnapshots(2) failed: len=%d err=%v", len(snaps2), err)
	}
	found2 := false
	for _, s := range snaps2 {
		if s.Filename == filepath.Base(sql2) {
			found2 = true
			if s.SHA256 != wantHex {
				t.Fatalf("expected computed SHA256 %q, got %q", wantHex, s.SHA256)
			}
		}
	}
	if !found2 {
		t.Fatalf("second snapshot missing")
	}
	if _, err := os.Stat(sql2 + ".sha256"); err != nil {
		t.Fatalf("expected sidecar to be materialized: %v", err)
	}
}

func TestPruneOld_RemovesExpiredSQLAndSidecar(t *testing.T) {
	dir := t.TempDir()
	oldSQL := filepath.Join(dir, "old.sql")
	newSQL := filepath.Join(dir, "new.sql")
	_ = os.WriteFile(oldSQL, []byte("old"), 0o600)
	_ = os.WriteFile(oldSQL+".sha256", []byte(strings.Repeat("b", 64)), 0o600)
	_ = os.WriteFile(newSQL, []byte("new"), 0o600)
	oldTime := time.Now().Add(-30 * 24 * time.Hour)
	_ = os.Chtimes(oldSQL, oldTime, oldTime)

	pruned := pruneOld(dir, 14)
	if pruned != 1 {
		t.Fatalf("expected pruned=1, got %d", pruned)
	}
	if _, err := os.Stat(oldSQL); !os.IsNotExist(err) {
		t.Fatalf("expected old.sql removed")
	}
	if _, err := os.Stat(oldSQL + ".sha256"); !os.IsNotExist(err) {
		t.Fatalf("expected old.sql.sha256 removed")
	}
	if _, err := os.Stat(newSQL); err != nil {
		t.Fatalf("expected new.sql kept: %v", err)
	}
}
