// Author: xiaolicheng
package models

import (
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
)

func TestQuotaFailoverDwellAndHysteresisAntiThrashing(t *testing.T) {
	m := config.DefaultModels()
	m.AutoFailoverEnabled = true
	m.FallbackThreshold = 15
	m.RecoveryPct = 25
	m.MinDwellMin = 60
	m.BackupMode = "codex"

	t0 := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	st := FailoverState{LastRemainingPct: -1}

	// 1. Healthy 40% -> noop.
	dec, st := EvaluateQuotaFailover(m, st, 40, "agy", t0)
	if dec.Changed || st.Active {
		t.Fatalf("expected noop at 40%%, got dec=%+v st=%+v", dec, st)
	}

	// 2. Drops to 12% (<= 15%) -> failover to codex, 60m dwell until 11:00.
	dec, st = EvaluateQuotaFailover(m, st, 12, "agy", t0.Add(2*time.Minute))
	if !dec.Changed || dec.Action != "failover" || dec.TargetMode != "codex" || !st.Active {
		t.Fatalf("expected failover to codex, got dec=%+v st=%+v", dec, st)
	}

	// 3. Quota spikes back to 80% after 10 minutes -> MUST HOLD during 60m dwell (anti-thrashing!).
	dec, st = EvaluateQuotaFailover(m, st, 80, "agy", t0.Add(12*time.Minute))
	if dec.Changed || dec.Action != "hold_dwell" || !st.Active {
		t.Fatalf("expected hold_dwell during anti-thrashing window, got dec=%+v st=%+v", dec, st)
	}

	// 4. After 65 minutes dwell expired, quota is 20% (< 25% recovery hysteresis) -> MUST HOLD.
	dec, st = EvaluateQuotaFailover(m, st, 20, "agy", t0.Add(65*time.Minute))
	if dec.Changed || dec.Action != "hold_hysteresis" || !st.Active {
		t.Fatalf("expected hold_hysteresis at 20%% < 25%%, got dec=%+v st=%+v", dec, st)
	}

	// 5. After 67 minutes, quota reaches 30% (>= 25%) -> auto-recover back to origin "auto"!
	dec, st = EvaluateQuotaFailover(m, st, 30, "agy", t0.Add(67*time.Minute))
	if !dec.Changed || dec.Action != "recover" || dec.TargetMode != "auto" || st.Active {
		t.Fatalf("expected recover to auto, got dec=%+v st=%+v", dec, st)
	}
}

func TestSwitchModeClaudePresetAndValidation(t *testing.T) {
	cfg := config.Default(t.TempDir())
	if err := SwitchMode(&cfg.Models, "claude"); err != nil {
		t.Fatalf("SwitchMode(claude) failed: %v", err)
	}
	if cfg.Models.Mode != "claude" {
		t.Fatalf("expected mode=claude, got %q", cfg.Models.Mode)
	}
	if drift := CheckDrift(cfg.Models); len(drift) != 0 {
		t.Fatalf("unexpected drift after SwitchMode(claude): %v", drift)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate() failed with mode=claude: %v", err)
	}
	for _, r := range cfg.Models.Roles {
		if r.Provider != "claude" || r.Model == "" {
			t.Fatalf("expected every role on claude provider in claude mode, got %+v", r)
		}
	}
	if err := SwitchMode(&cfg.Models, "unknown"); err == nil {
		t.Fatal("expected invalid mode error")
	}
}

func TestPrimaryRemainingQuotaMultiAccountAggregationAndRecovery(t *testing.T) {
	cfg := config.Default(t.TempDir())
	cfg.Models.Mode = "codex"
	cfg.Models.AutoFailoverEnabled = true
	cfg.Models.FallbackThreshold = 15
	cfg.Models.RecoveryPct = 25
	cfg.Models.MinDwellMin = 60

	t0 := time.Date(2026, 12, 22, 4, 48, 0, 0, time.UTC)
	dwell := t0.Add(60 * time.Minute)
	prev := FailoverState{
		Active:      true,
		OriginMode:  "auto",
		CurrentMode: "codex",
		BackupMode:  "codex",
		SwitchedAt:  &t0,
		DwellUntil:  &dwell,
	}

	// Two exhausted AGY accounts (0%) + one healthy backup AGY account (79% remaining on Gemini, 100% on Claude)
	// MUST yield 79% (NOT 0%) so failover auto-recovers once dwell expires.
	usage := persona.UsageSummary{
		LiveAvailable: true,
		Windows: []persona.QuotaWindow{
			{Provider: "agy", AccountKey: "acct-primary", Label: "7d", Model: "Gemini Models", RemainingPct: 0},
			{Provider: "agy", AccountKey: "acct-backup1", Label: "7d", Model: "Gemini Models", RemainingPct: 0},
			{Provider: "agy", AccountKey: "acct-backup2", Label: "5h", Model: "Gemini Models", RemainingPct: 79},
			{Provider: "agy", AccountKey: "acct-backup2", Label: "7d", Model: "Gemini Models", RemainingPct: 84},
			{Provider: "agy", AccountKey: "acct-backup2", Label: "7d", Model: "Claude and GPT models", RemainingPct: 0}, // Claude exhausted must not zero out Gemini!
		},
	}
	rem, prov := PrimaryRemainingQuota(cfg, prev, usage)
	if rem != 79 || prov != "agy" {
		t.Fatalf("expected multi-account AGY remaining=79%%, got %d%% (%s)", rem, prov)
	}
	dec, next := EvaluateQuotaFailover(cfg.Models, prev, rem, prov, t0.Add(2*time.Hour))
	if dec.Action != "recover" || dec.TargetMode != "auto" || next.Active {
		t.Fatalf("expected failover auto-recover to auto, got dec=%+v next=%+v", dec, next)
	}

	// Adversarial: when ALL AGY accounts are 0%, remaining MUST still be 0% and hold hysteresis.
	allEmpty := persona.UsageSummary{
		LiveAvailable: true,
		Windows: []persona.QuotaWindow{
			{Provider: "agy", AccountKey: "acct-primary", Label: "7d", Model: "Gemini Models", RemainingPct: 0},
			{Provider: "agy", AccountKey: "acct-backup1", Label: "7d", Model: "Gemini Models", RemainingPct: 0},
			{Provider: "agy", AccountKey: "acct-backup2", Label: "7d", Model: "Gemini Models", RemainingPct: 0},
		},
	}
	remEmpty, _ := PrimaryRemainingQuota(cfg, prev, allEmpty)
	if remEmpty != 0 {
		t.Fatalf("expected 0%% when all accounts exhausted, got %d%%", remEmpty)
	}
}
