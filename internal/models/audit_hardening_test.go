// Author: xiaolicheng
package models

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

type auditReconcileAPI struct {
	rev       int
	roles     map[string]map[string]any
	health    []persona.LauncherHealthRecord
	putRevs   map[string][]int
	conflict1 bool
}

func (a *auditReconcileAPI) ListLaunchers(_ context.Context) ([]persona.LauncherInfo, error) {
	return []persona.LauncherInfo{
		{Name: "codex"},
		{Name: "agy"},
	}, nil
}
func (a *auditReconcileAPI) GetUsageAccounts(_ context.Context) ([]persona.UsageAccount, error) {
	return nil, nil
}
func (a *auditReconcileAPI) GetLauncherHealth(_ context.Context) ([]persona.LauncherHealthRecord, error) {
	return a.health, nil
}
func (a *auditReconcileAPI) RefreshUsageWindows(_ context.Context) error { return nil }

func (a *auditReconcileAPI) GetModelRolesRaw(_ context.Context) (*persona.ModelRolesRaw, error) {
	out := make(map[string]map[string]any, len(a.roles))
	for k, v := range a.roles {
		out[k] = cloneMap(v)
	}
	return &persona.ModelRolesRaw{Revision: a.rev, Roles: out}, nil
}

func (a *auditReconcileAPI) PutModelRole(_ context.Context, roleID string, expectedRev int, roleObj map[string]any) (int, int, error) {
	if a.putRevs == nil {
		a.putRevs = map[string][]int{}
	}
	a.putRevs[roleID] = append(a.putRevs[roleID], expectedRev)
	if a.conflict1 && roleID == "dev1" && len(a.putRevs[roleID]) == 1 {
		// Concurrent writer already updated dev1 and bumped revision to 10.
		a.rev = 10
		a.roles["dev1"] = cloneMap(roleObj)
		return 0, http.StatusConflict, context.DeadlineExceeded
	}
	a.rev++
	a.roles[roleID] = cloneMap(roleObj)
	return a.rev, http.StatusOK, nil
}

// Regression for AV-06a: health-only eviction (acc==nil) must auto-restore once health becomes healthy.
func TestAuditAV06a_HealthOnlyEviction_AutoRestores(t *testing.T) {
	home := t.TempDir()
	cfg := config.Default(home)
	cfg.Models.AutoFailoverEnabled = true
	st, err := store.Open(home + "/state.json")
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

	// Step 1: Evict codex based solely on health usage_limit (no usage accounts -> acc==nil).
	r1 := RunPersonaLauncherReconciler(context.Background(), cfg, st, api, home, nil, now)
	if len(r1.SuspendedChanges) != 1 {
		t.Fatalf("expected 1 suspension, got %+v", r1)
	}

	// Step 2: Health recovers to healthy (still acc==nil) -> codex MUST restore!
	api.health = []persona.LauncherHealthRecord{
		{Launcher: "codex", State: "healthy"},
	}
	r2 := RunPersonaLauncherReconciler(context.Background(), cfg, st, api, home, nil, now.Add(5*time.Minute))
	if len(r2.RestoredChanges) != 1 {
		t.Fatalf("expected 1 restoration after health recovered, got %+v", r2)
	}
}

// Regression for AV-06b: 409 retry where fresh role has dirty==false must NOT corrupt rev=0 for subsequent roles.
func TestAuditAV06b_ConflictRetry_PreservesRevision(t *testing.T) {
	home := t.TempDir()
	cfg := config.Default(home)
	cfg.Models.AutoFailoverEnabled = true
	st, err := store.Open(home + "/state.json")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	api := &auditReconcileAPI{
		rev:       5,
		conflict1: true,
		roles: map[string]map[string]any{
			"dev1": {
				"launcher": "codex",
				"model":    "gpt-5.4",
				"candidates": []any{
					map[string]any{"launcher": "codex", "model": "gpt-5.4"},
					map[string]any{"launcher": "agy", "model": "gemini-4-neon"},
				},
			},
			"dev2": {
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
	_ = RunPersonaLauncherReconciler(context.Background(), cfg, st, api, home, nil, now)
	dev2Revs := api.putRevs["dev2"]
	if len(dev2Revs) == 0 || dev2Revs[0] != 10 {
		t.Fatalf("expected dev2 PutModelRole to receive fresh rev=10 after dev1 409, got %v", dev2Revs)
	}
}

// Regression for AV-06c: health usage_limit scoped to Claude must NOT evict healthy Gemini on the same launcher.
func TestAuditAV06c_HealthLimitModels_RespectsModelFamily(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	acc := &persona.UsageAccount{
		Provider:  "antigravity",
		SampledAt: now.Format(time.RFC3339),
		Windows: []persona.UsageAccountWindow{
			{Label: "5h", Model: "gemini-4-neon", UsedPercent: 10, ResetsAt: now.Add(2 * time.Hour).Format(time.RFC3339)},
		},
	}
	health := &persona.LauncherHealthRecord{
		Launcher:    "agy",
		State:       "failing",
		Kind:        "usage_limit",
		LimitModels: []string{"claude-opus-4"},
		ResetsAt:    now.Add(2 * time.Hour).Format(time.RFC3339),
	}
	evGemini := persona.EvaluateLauncherQuota(acc, health, "gemini-4-neon", now)
	if evGemini.Exhausted {
		t.Fatalf("Claude-only LimitModels must not mark healthy Gemini exhausted: %+v", evGemini)
	}
	evClaude := persona.EvaluateLauncherQuota(acc, health, "claude-opus-4", now)
	if !evClaude.Exhausted {
		t.Fatalf("Claude candidate should still be marked exhausted: %+v", evClaude)
	}
}
