// Author: xiaolicheng
package models

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

func TestQuotaCoordinator_SkipsCoarseGuardWhenLauncherReconcilerActive(t *testing.T) {
	home := t.TempDir()
	cfg := config.Default(home)
	cfg.Models.AutoFailoverEnabled = true
	st, err := store.Open(filepath.Join(home, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	api := &auditReconcileAPI{
		rev: 1,
		roles: map[string]map[string]any{
			"dev1": {
				"launcher": "codex",
				"model":    "gpt-5.4",
				"candidates": []any{
					map[string]any{"launcher": "codex", "model": "gpt-5.4"},
					map[string]any{"launcher": "agy", "model": "gemini-4-neon"},
				},
			},
		},
		health: []persona.LauncherHealthRecord{
			{Launcher: "codex", State: "failing", Kind: "usage_limit", ResetsAt: now.Add(2 * time.Hour).Format(time.RFC3339)},
		},
	}

	coord := NewQuotaCoordinator()
	res := coord.runCycleWithAPI(context.Background(), cfg, st, nil, api, home, nil, now)
	if len(res.Reconcile.SuspendedChanges) != 1 {
		t.Fatalf("expected launcher reconciler to suspend codex, got %+v", res.Reconcile)
	}
	if !res.GuardSkipped || res.GuardSkipReason != "launcher_reconciler_active" {
		t.Fatalf("expected coarse RunQuotaGuard skipped while launcher reconciler is active, got %+v", res)
	}

	// When pc==nil (standalone mode without Persona Hub), RunCycle runs RunQuotaGuard cleanly.
	res2 := coord.RunCycle(context.Background(), cfg, st, nil, home, nil, now)
	if res2.GuardSkipped {
		t.Fatalf("expected guard to run when pc==nil")
	}
}
