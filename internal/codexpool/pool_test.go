// Author: xiaolicheng
package codexpool

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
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

func TestCodexPoolProgressiveBackoffAndBannerExtraction(t *testing.T) {
	fakeHome := t.TempDir()
	studioHome := filepath.Join(fakeHome, ".studio")
	_ = os.MkdirAll(filepath.Join(fakeHome, ".codex"), 0o700)
	_ = os.WriteFile(filepath.Join(fakeHome, ".codex", "auth.json"), []byte(`{}`), 0o600)

	pool := OpenWithUserHome(studioHome, fakeHome, config.CodexPoolConfig{AutoDiscover: true})
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)

	// Consecutive temporary failures escalate 1m -> 5m -> 15m -> 30m (never spin at 1m forever).
	wantDurs := []time.Duration{1 * time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute}
	for i, want := range wantDurs {
		kind, until, err := pool.RecordFailure("codex-primary", "OpenAI Codex v0.179.0\n--------\nworkdir: /tmp/a\nmodel: gpt-6.3-astra\nunknown transient failure", now)
		if err != nil || kind != ErrorTemporary {
			t.Fatalf("step %d: expected temporary, got kind=%q err=%v", i+1, kind, err)
		}
		if got := until.Sub(now); got != want {
			t.Fatalf("step %d: expected cooldown %v, got %v", i+1, want, got)
		}
	}
	snap := pool.Snapshot(now.Add(10 * time.Second))
	if len(snap.Accounts) != 1 || snap.Accounts[0].LastError != "unknown transient failure" {
		t.Fatalf("expected Codex banner stripped from LastError, got %+v", snap.Accounts)
	}

	// Expanded quota phrase after reset -> 30m -> 60m -> 120m.
	_ = pool.ResetCooldown("all")
	kind, until1, _ := pool.RecordFailure("codex-primary", "OpenAI Codex v0.179.0\nYou've hit your usage limit. Resets at Dec 27.", now)
	if kind != ErrorQuota || until1.Sub(now) != 30*time.Minute {
		t.Fatalf("expected 1st quota cooldown 30m, got kind=%q dur=%v", kind, until1.Sub(now))
	}
	_, until2, _ := pool.RecordFailure("codex-primary", "weekly limit reached", now)
	if until2.Sub(now) != 60*time.Minute {
		t.Fatalf("expected 2nd quota cooldown 60m, got %v", until2.Sub(now))
	}
	_, until3, _ := pool.RecordFailure("codex-primary", "quota exhausted", now)
	if until3.Sub(now) != 120*time.Minute {
		t.Fatalf("expected 3rd quota cooldown 120m, got %v", until3.Sub(now))
	}
	// OpenAI Business workspace out-of-credits error must trigger ErrorQuota cooldown instead of transient 1m retry.
	_ = pool.ResetCooldown("all")
	kindCredits, untilCredits, _ := pool.RecordFailure("codex-primary", "API Error: Your workspace is out of credits. Ask your workspace owner to refill in order to continue.", now)
	if kindCredits != ErrorQuota || untilCredits.Sub(now) != 30*time.Minute {
		t.Fatalf("expected out-of-credits to classify as ErrorQuota (30m), got kind=%q dur=%v", kindCredits, untilCredits.Sub(now))
	}
}
