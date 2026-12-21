package diskgc

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestConservativeDiskGCProtectsDataAndSkipsSymlinks(t *testing.T) {
	home := t.TempDir()
	outside := t.TempDir()

	// Create protected files and backdate them 90 days -> MUST NEVER be deleted!
	oldTime := time.Now().Add(-90 * 24 * time.Hour)
	protected := []string{"config.json", "inbox.json", "style_memory.json", "todos.json", "state.json", "qwen.gguf"}
	for _, name := range protected {
		p := filepath.Join(home, name)
		if err := os.WriteFile(p, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(p, oldTime, oldTime)
	}
	if err := os.MkdirAll(filepath.Join(home, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	secFile := filepath.Join(home, "secrets", "vault.bin")
	_ = os.WriteFile(secFile, []byte("secret"), 0o600)
	_ = os.Chtimes(secFile, oldTime, oldTime)

	// Create transient logs: one aged (30d), one fresh (1d), plus an adversarial symlink to outside file
	logsDir := filepath.Join(home, "logs")
	_ = os.MkdirAll(logsDir, 0o700)
	agedLog := filepath.Join(logsDir, "old.log")
	freshLog := filepath.Join(logsDir, "today.log")
	_ = os.WriteFile(agedLog, []byte("old-log-bytes"), 0o600)
	_ = os.WriteFile(freshLog, []byte("fresh-log"), 0o600)
	_ = os.Chtimes(agedLog, time.Now().Add(-30*24*time.Hour), time.Now().Add(-30*24*time.Hour))

	outsideTarget := filepath.Join(outside, "precious.txt")
	_ = os.WriteFile(outsideTarget, []byte("do-not-delete"), 0o600)
	_ = os.Chtimes(outsideTarget, oldTime, oldTime)
	if err := os.Symlink(outsideTarget, filepath.Join(logsDir, "evil-link.log")); err != nil {
		t.Fatal(err)
	}

	// Create orphaned temp file in root older than 24h
	orphan := filepath.Join(home, ".inbox-stale123")
	_ = os.WriteFile(orphan, []byte("tmp"), 0o600)
	_ = os.Chtimes(orphan, time.Now().Add(-48*time.Hour), time.Now().Add(-48*time.Hour))

	// 1. Dry-run finds 2 candidates (agedLog + orphan), skips symlink, deletes 0
	dry, err := Run(home, 14, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(dry.Candidates) != 2 || dry.DeletedCount != 0 || dry.SkippedLinks < 1 {
		t.Fatalf("unexpected dry-run report: %+v", dry)
	}
	if dry.Watermark.TotalGiB <= 0 {
		t.Fatalf("expected valid disk watermark: %+v", dry.Watermark)
	}

	// 2. Apply deletes ONLY the 2 transient files, keeps protected, freshLog, and outsideTarget intact!
	applied, err := Run(home, 14, true)
	if err != nil {
		t.Fatal(err)
	}
	if applied.DeletedCount != 2 || applied.ReclaimedByte <= 0 {
		t.Fatalf("unexpected apply report: %+v", applied)
	}
	if _, err := os.Stat(agedLog); !os.IsNotExist(err) {
		t.Fatal("agedLog should have been removed")
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatal("orphan temp file should have been removed")
	}
	for _, mustExist := range append([]string{freshLog, secFile, outsideTarget},
		filepath.Join(home, "config.json"),
		filepath.Join(home, "inbox.json"),
		filepath.Join(home, "style_memory.json"),
		filepath.Join(home, "todos.json"),
		filepath.Join(home, "qwen.gguf"),
	) {
		if _, err := os.Stat(mustExist); err != nil {
			t.Fatalf("protected/fresh file unexpectedly removed: %s (%v)", mustExist, err)
		}
	}
}
