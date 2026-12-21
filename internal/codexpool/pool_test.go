// Author: xiaolicheng
package codexpool

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
)

func TestCodexPoolAutoDiscoverRotationAndDifferentiatedCooldown(t *testing.T) {
	fakeHome := t.TempDir()
	studioHome := filepath.Join(fakeHome, ".studio")

	// Create two valid Codex homes (.codex and .codex-second) + one empty non-codex dir.
	for _, d := range []string{".codex", ".codex-second"} {
		dir := filepath.Join(fakeHome, d)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.MkdirAll(filepath.Join(fakeHome, ".codex-empty"), 0o700)

	pool := OpenWithUserHome(studioHome, fakeHome, config.CodexPoolConfig{AutoDiscover: true})
	now := time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC)

	snap := pool.Snapshot(now)
	if snap.Total != 2 || snap.Healthy != 2 {
		t.Fatalf("expected 2 healthy discovered accounts, got %+v", snap)
	}
	if snap.Accounts[0].ID != "codex-primary" || snap.Accounts[1].ID != "codex-second" {
		t.Fatalf("unexpected account order: %+v", snap.Accounts)
	}

	// Primary hits 429 quota -> 30m cooldown; SelectOrdered must rotate to codex-second!
	kind, until, err := pool.RecordFailure("codex-primary", "HTTP 429 rate limit exceeded", now)
	if err != nil || kind != ErrorQuota {
		t.Fatalf("expected quota error, got kind=%q err=%v", kind, err)
	}
	if until.Sub(now) != 30*time.Minute {
		t.Fatalf("expected 30m quota cooldown, got %v", until.Sub(now))
	}
	ordered := pool.SelectOrdered(now.Add(1*time.Minute), false)
	if len(ordered) != 1 || ordered[0].ID != "codex-second" {
		t.Fatalf("expected rotation to codex-second, got %+v", ordered)
	}

	// Secondary hits 401 auth error -> 60m cooldown; with allowCooledFallback=true, sooner-expiring primary comes first!
	kind2, until2, err := pool.RecordFailure("codex-second", "401 unauthorized token expired", now.Add(1*time.Minute))
	if err != nil || kind2 != ErrorAuth || until2.Sub(now.Add(1*time.Minute)) != 60*time.Minute {
		t.Fatalf("expected 60m auth cooldown, got kind=%q dur=%v err=%v", kind2, until2.Sub(now.Add(1*time.Minute)), err)
	}
	if len(pool.SelectOrdered(now.Add(2*time.Minute), false)) != 0 {
		t.Fatalf("expected 0 healthy accounts when all cooling")
	}
	fb := pool.SelectOrdered(now.Add(2*time.Minute), true)
	if len(fb) != 2 || fb[0].ID != "codex-primary" {
		t.Fatalf("expected soonest-expiring account first in fallback, got %+v", fb)
	}

	// After 31 minutes, primary automatically recovers while secondary still cools!
	after31m := pool.SelectOrdered(now.Add(31*time.Minute), false)
	if len(after31m) != 1 || after31m[0].ID != "codex-primary" {
		t.Fatalf("expected primary recovered after 31m, got %+v", after31m)
	}

	// Manual reset restores all accounts immediately.
	if err := pool.ResetCooldown("all"); err != nil {
		t.Fatal(err)
	}
	if s2 := pool.Snapshot(now.Add(2 * time.Minute)); s2.Healthy != 2 || s2.Cooling != 0 {
		t.Fatalf("expected all healthy after reset, got %+v", s2)
	}
}
