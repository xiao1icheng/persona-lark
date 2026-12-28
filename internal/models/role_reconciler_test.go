// Author: xiaolicheng
package models

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

type fakeReconcilerAPI struct {
	launchers     []persona.LauncherInfo
	accounts      []persona.UsageAccount
	afterRefresh  []persona.UsageAccount
	health        []persona.LauncherHealthRecord
	roles         map[string]map[string]any
	revision      int
	putCalls      int
	refreshCalls  int
	conflictOnce  bool
	failPutRoleID string
}

func (f *fakeReconcilerAPI) ListLaunchers(context.Context) ([]persona.LauncherInfo, error) {
	return f.launchers, nil
}

func (f *fakeReconcilerAPI) GetUsageAccounts(context.Context) ([]persona.UsageAccount, error) {
	return f.accounts, nil
}

func (f *fakeReconcilerAPI) GetLauncherHealth(context.Context) ([]persona.LauncherHealthRecord, error) {
	return f.health, nil
}

func (f *fakeReconcilerAPI) RefreshUsageWindows(context.Context) error {
	f.refreshCalls++
	if f.afterRefresh != nil {
		f.accounts = f.afterRefresh
	}
	return nil
}

func (f *fakeReconcilerAPI) GetModelRolesRaw(context.Context) (*persona.ModelRolesRaw, error) {
	out := make(map[string]map[string]any, len(f.roles))
	for k, v := range f.roles {
		raw, _ := json.Marshal(v)
		var cp map[string]any
		_ = json.Unmarshal(raw, &cp)
		out[k] = cp
	}
	return &persona.ModelRolesRaw{
		Revision:    f.revision,
		DefaultRole: "dev1",
		Roles:       out,
	}, nil
}

func (f *fakeReconcilerAPI) PutModelRole(_ context.Context, roleID string, rev int, entry map[string]any) (int, int, error) {
	f.putCalls++
	if f.failPutRoleID == roleID {
		return f.revision, http.StatusInternalServerError, errors.New("simulated 500")
	}
	if f.conflictOnce {
		f.conflictOnce = false
		f.revision++
		return f.revision, http.StatusConflict, errors.New("conflict")
	}
	if rev != f.revision {
		return f.revision, http.StatusConflict, errors.New("stale revision")
	}
	raw, _ := json.Marshal(entry)
	var cp map[string]any
	_ = json.Unmarshal(raw, &cp)
	delete(cp, "revision")
	f.roles[roleID] = cp
	f.revision++
	return f.revision, http.StatusOK, nil
}

func writeTestCodexHome(t *testing.T, home, subdir, email string) {
	t.Helper()
	dir := filepath.Join(home, subdir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	payRaw, _ := json.Marshal(map[string]any{"email": email})
	pay := base64.RawURLEncoding.EncodeToString(payRaw)
	raw, _ := json.Marshal(map[string]any{"tokens": map[string]any{"id_token": hdr + "." + pay + ".sig"}})
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func roleCandLaunchers(role map[string]any) []string {
	cands, _ := extractCandidates(role)
	out := make([]string, 0, len(cands))
	for _, c := range cands {
		out = append(out, candidateLauncher(c))
	}
	return out
}

func TestPersonaLauncherReconcilerFullLifecycleAndAdversarialGuards(t *testing.T) {
	tmp := t.TempDir()
	userHome := filepath.Join(tmp, "home")
	writeTestCodexHome(t, userHome, ".codex", "secret-primary@example.test")
	writeTestCodexHome(t, userHome, ".codex-second", "secret-backup@example.test")

	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(tmp)
	cfg.Models.AutoFailoverEnabled = true

	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	resetCodex := t0.Add(48 * time.Hour)
	resetSecond := t0.Add(48 * time.Hour)

	api := &fakeReconcilerAPI{
		revision: 10,
		launchers: []persona.LauncherInfo{
			{Name: "agy@backup1", Agent: "agy"},
			{Name: "codex", Agent: "codex"},
			{Name: "codex-second", Agent: "codex"},
			{Name: "glm"},
		},
		accounts: []persona.UsageAccount{
			{
				ID:               "agy-bak",
				Provider:         "antigravity",
				MachineLaunchers: map[string][]string{"m1": {"agy@backup1"}},
				SampledAt:        t0.Format(time.RFC3339),
				Windows:          []persona.UsageAccountWindow{{Label: "7d", UsedPercent: 91, Model: "Gemini Models", ResetsAt: resetCodex.Format(time.RFC3339)}},
			},
			{
				ID:           "codex-1",
				Provider:     "codex",
				AccountLabel: "secret-primary@example.test",
				SampledAt:    t0.Format(time.RFC3339),
				Windows:      []persona.UsageAccountWindow{{Label: "7d", UsedPercent: 100, ResetsAt: resetCodex.Format(time.RFC3339)}},
			},
			{
				ID:           "codex-2",
				Provider:     "codex",
				AccountLabel: "secret-backup@example.test",
				SampledAt:    t0.Format(time.RFC3339),
				Windows:      []persona.UsageAccountWindow{{Label: "7d", UsedPercent: 85, ResetsAt: resetSecond.Format(time.RFC3339)}},
			},
			{
				ID:        "glm-1",
				Provider:  "glm",
				SampledAt: t0.Format(time.RFC3339),
				Windows:   []persona.UsageAccountWindow{{Label: "5h", UsedPercent: 30, ResetsAt: t0.Add(3 * time.Hour).Format(time.RFC3339)}},
			},
		},
		roles: map[string]map[string]any{
			"dev1": {
				"launcher": "agy@backup1",
				"model":    "gemini-4-neon-xhigh",
				"prompt":   "preserve-my-prompt",
				"candidates": []any{
					map[string]any{"launcher": "agy@backup1", "model": "gemini-4-neon-xhigh"},
					map[string]any{"launcher": "codex-second", "model": "gpt-6.3-astra", "effort": "xhigh"},
					map[string]any{"launcher": "codex", "model": "gpt-6.3-astra", "effort": "xhigh"},
					map[string]any{"launcher": "glm", "model": "glm-5.4", "effort": "high"},
				},
			},
			"dev3": {
				"launcher": "codex-second",
				"model":    "gpt-6.3-astra",
				"effort":   "xhigh",
				"candidates": []any{
					map[string]any{"launcher": "codex-second", "model": "gpt-6.3-astra", "effort": "xhigh"},
					map[string]any{"launcher": "codex", "model": "gpt-6.3-astra", "effort": "xhigh"},
					map[string]any{"launcher": "agy@backup1", "model": "gemini-4-neon-xhigh"},
					map[string]any{"launcher": "glm", "model": "glm-5.4", "effort": "high"},
				},
			},
		},
	}

	// 1. First cycle: codex is 100% -> suspended from dev1 and dev3; prompts preserved; zero email leaks.
	var notices []string
	res1 := RunPersonaLauncherReconciler(context.Background(), cfg, st, api, userHome, func(title, body string) {
		notices = append(notices, title+": "+body)
	}, t0)
	if len(res1.SuspendedChanges) != 2 || len(res1.RestoredChanges) != 0 {
		t.Fatalf("expected 2 suspensions, got susp=%+v rest=%+v err=%v", res1.SuspendedChanges, res1.RestoredChanges, res1.Errors)
	}
	if got := strings.Join(roleCandLaunchers(api.roles["dev1"]), ","); got != "agy@backup1,codex-second,glm" {
		t.Fatalf("unexpected dev1 candidates after suspend: %s", got)
	}
	if api.roles["dev1"]["prompt"] != "preserve-my-prompt" {
		t.Fatalf("role prompt was not preserved: %+v", api.roles["dev1"])
	}
	stateRaw, _ := json.Marshal(res1.State)
	if strings.Contains(string(stateRaw), "secret-primary@example.test") || strings.Contains(string(stateRaw), "secret-backup@example.test") {
		t.Fatal("emails must NEVER be persisted into ReconcilerState")
	}

	// 2. Idempotency: immediate second cycle makes ZERO PUT calls.
	putsBefore := api.putCalls
	res2 := RunPersonaLauncherReconciler(context.Background(), cfg, st, api, userHome, nil, t0.Add(2*time.Minute))
	if api.putCalls != putsBefore || len(res2.SuspendedChanges) != 0 || len(res2.RestoredChanges) != 0 {
		t.Fatalf("expected idempotent noop, putCalls %d->%d", putsBefore, api.putCalls)
	}

	// 3. Now codex-second (primary of dev3!) ALSO hits 100% -> dev3 promotes agy@backup1 & strips xhigh effort!
	api.accounts[2].Windows[0].UsedPercent = 100
	api.conflictOnce = true // Adversarial: inject HTTP 409 revision conflict to verify automatic retry!
	res3 := RunPersonaLauncherReconciler(context.Background(), cfg, st, api, userHome, nil, t0.Add(10*time.Minute))
	if len(res3.SuspendedChanges) != 2 || len(res3.Errors) != 0 {
		t.Fatalf("expected codex-second suspended across 2 roles with 409 retry, got susp=%+v err=%v", res3.SuspendedChanges, res3.Errors)
	}
	if api.roles["dev3"]["launcher"] != "agy@backup1" || api.roles["dev3"]["model"] != "gemini-4-neon-xhigh" {
		t.Fatalf("expected dev3 primary promoted to agy@backup1, got %+v", api.roles["dev3"])
	}
	if _, hasEffort := api.roles["dev3"]["effort"]; hasEffort {
		t.Fatalf("expected dev3 effort cleared when promoted candidate has no effort, got %+v", api.roles["dev3"])
	}

	// 4. Adversarial hysteresis: codex drops to 97% (still >= 95%) -> MUST NOT restore yet.
	api.accounts[1].Windows[0].UsedPercent = 97
	putsBefore = api.putCalls
	res4 := RunPersonaLauncherReconciler(context.Background(), cfg, st, api, userHome, nil, t0.Add(20*time.Minute))
	if api.putCalls != putsBefore || len(res4.RestoredChanges) != 0 {
		t.Fatalf("expected hysteresis hold at 97%%, got rest=%+v", res4.RestoredChanges)
	}

	// 5. Reset timestamp arrives with stale 100% cache -> triggers RefreshUsageWindows -> fresh 0% arrives ->
	// BOTH codex-second (primary!) and codex auto-restore in exact original order!
	tReset := resetCodex.Add(3 * time.Minute)
	api.accounts[1].Windows[0].UsedPercent = 100 // stale cache from before reset
	api.afterRefresh = []persona.UsageAccount{
		api.accounts[0],
		{
			ID:           "codex-1",
			Provider:     "codex",
			AccountLabel: "secret-primary@example.test",
			SampledAt:    tReset.Format(time.RFC3339),
			Windows:      []persona.UsageAccountWindow{{Label: "7d", UsedPercent: 0, ResetsAt: tReset.Add(7 * 24 * time.Hour).Format(time.RFC3339)}},
		},
		{
			ID:           "codex-2",
			Provider:     "codex",
			AccountLabel: "secret-backup@example.test",
			SampledAt:    tReset.Format(time.RFC3339),
			Windows:      []persona.UsageAccountWindow{{Label: "7d", UsedPercent: 0, ResetsAt: tReset.Add(7 * 24 * time.Hour).Format(time.RFC3339)}},
		},
		api.accounts[3],
	}
	res5 := RunPersonaLauncherReconciler(context.Background(), cfg, st, api, userHome, nil, tReset)
	if !res5.RefreshedUsage || api.refreshCalls != 1 {
		t.Fatalf("expected automatic RefreshUsageWindows after reset time, calls=%d", api.refreshCalls)
	}
	if len(res5.RestoredChanges) != 4 || len(res5.State.Suspended) != 0 {
		t.Fatalf("expected all 4 suspended entries restored, got rest=%d remaining=%d", len(res5.RestoredChanges), len(res5.State.Suspended))
	}
	if got := strings.Join(roleCandLaunchers(api.roles["dev1"]), ","); got != "agy@backup1,codex-second,codex,glm" {
		t.Fatalf("dev1 original candidate order not restored: %s", got)
	}
	if got := strings.Join(roleCandLaunchers(api.roles["dev3"]), ","); got != "codex-second,codex,agy@backup1,glm" {
		t.Fatalf("dev3 original candidate order not restored: %s", got)
	}
	if api.roles["dev3"]["launcher"] != "codex-second" || api.roles["dev3"]["model"] != "gpt-6.3-astra" || api.roles["dev3"]["effort"] != "xhigh" {
		t.Fatalf("dev3 original primary/model/effort not restored: %+v", api.roles["dev3"])
	}
}

func TestPersonaLauncherReconcilerSafetyGuardrails(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(tmp)
	cfg.Models.AutoFailoverEnabled = true
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	// Guardrail A: ALL candidates exhausted -> must NEVER empty candidates.
	api := &fakeReconcilerAPI{
		revision: 1,
		accounts: []persona.UsageAccount{
			{
				ID:               "agy-1",
				Provider:         "antigravity",
				MachineLaunchers: map[string][]string{"m1": {"agy"}},
				Windows:          []persona.UsageAccountWindow{{Label: "7d", UsedPercent: 100, ResetsAt: t0.Add(24 * time.Hour).Format(time.RFC3339)}},
			},
			{
				ID:       "glm-1",
				Provider: "glm",
				Windows:  []persona.UsageAccountWindow{{Label: "5h", UsedPercent: 100, ResetsAt: t0.Add(2 * time.Hour).Format(time.RFC3339)}},
			},
		},
		launchers: []persona.LauncherInfo{{Name: "agy"}, {Name: "glm"}},
		roles: map[string]map[string]any{
			"dev1": {
				"launcher": "agy",
				"candidates": []any{
					map[string]any{"launcher": "agy", "model": "gemini-4-neon-xhigh"},
					map[string]any{"launcher": "glm", "model": "glm-5.4"},
				},
			},
		},
	}
	res := RunPersonaLauncherReconciler(context.Background(), cfg, st, api, tmp, nil, t0)
	if api.putCalls != 0 || len(roleCandLaunchers(api.roles["dev1"])) != 2 {
		t.Fatalf("all-exhausted safety guard violated: putCalls=%d cands=%v", api.putCalls, roleCandLaunchers(api.roles["dev1"]))
	}
	if len(res.SuspendedChanges) != 0 {
		t.Fatalf("expected 0 suspensions when all exhausted, got %+v", res.SuspendedChanges)
	}

	// Guardrail B: PUT 500 error must NOT drift persisted suspended state.
	api.accounts[1].Windows[0].UsedPercent = 10 // glm healthy now
	api.failPutRoleID = "dev1"
	resFail := RunPersonaLauncherReconciler(context.Background(), cfg, st, api, tmp, nil, t0)
	if len(resFail.Errors) == 0 || len(resFail.State.Suspended) != 0 {
		t.Fatalf("expected error and zero state mutation on PUT 500, got err=%v susp=%+v", resFail.Errors, resFail.State.Suspended)
	}

	// Guardrail C: Pre-seeded suspended candidate restores cleanly once quota resets, and handles manual re-add idempotently.
	api.failPutRoleID = ""
	n, err := SeedSuspendedCandidates(st, []SuspendedCandidate{
		{
			RoleID:       "dev1",
			Launcher:     "codex",
			Candidate:    map[string]any{"launcher": "codex", "model": "gpt-6.3-astra", "effort": "xhigh"},
			OriginalIdx:  1,
			AfterAnchor:  "agy",
			BeforeAnchor: "glm",
			ResetsAt:     t0.Add(24 * time.Hour).Format(time.RFC3339),
		},
	})
	if err != nil || n != 1 {
		t.Fatalf("SeedSuspendedCandidates failed: n=%d err=%v", n, err)
	}
	// Make agy healthy too, and add recovered codex account.
	api.accounts[0].Windows[0].UsedPercent = 10
	api.accounts = append(api.accounts, persona.UsageAccount{
		ID:               "codex-1",
		Provider:         "codex",
		MachineLaunchers: map[string][]string{"m1": {"codex"}},
		Windows:          []persona.UsageAccountWindow{{Label: "7d", UsedPercent: 0, ResetsAt: t0.Add(7 * 24 * time.Hour).Format(time.RFC3339)}},
	})
	resSeed := RunPersonaLauncherReconciler(context.Background(), cfg, st, api, tmp, nil, t0.Add(25*time.Hour))
	if len(resSeed.RestoredChanges) != 1 || len(resSeed.State.Suspended) != 0 {
		t.Fatalf("expected seeded codex auto-restored, got rest=%+v susp=%+v", resSeed.RestoredChanges, resSeed.State.Suspended)
	}
	if got := strings.Join(roleCandLaunchers(api.roles["dev1"]), ","); got != "agy,codex,glm" {
		t.Fatalf("expected seeded codex restored between agy and glm, got %s", got)
	}
}

type fakePurposeReconcilerAPI struct {
	fakeReconcilerAPI
	purposes        []persona.ModelPurpose
	purposePatches  int
	purposeConflict bool
}

func (f *fakePurposeReconcilerAPI) GetModelConfigPurposes(context.Context) ([]persona.ModelPurpose, error) {
	out := make([]persona.ModelPurpose, len(f.purposes))
	for i, p := range f.purposes {
		cp := p
		cp.Override = cloneMap(p.Override)
		cp.ProviderIDs = append([]string(nil), p.ProviderIDs...)
		out[i] = cp
	}
	return out, nil
}

func (f *fakePurposeReconcilerAPI) PatchModelConfigPurpose(_ context.Context, purposeID string, rev int, patch map[string]any) (int, error) {
	f.purposePatches++
	if f.purposeConflict {
		f.purposeConflict = false
		for i := range f.purposes {
			if f.purposes[i].ID == purposeID {
				f.purposes[i].Revision++
			}
		}
		return http.StatusConflict, errors.New("conflict")
	}
	for i := range f.purposes {
		if f.purposes[i].ID == purposeID {
			if f.purposes[i].Revision != rev {
				return http.StatusConflict, errors.New("stale revision")
			}
			// Simulate real Persona Hub JSON PATCH semantics: merge keys, delete keys explicitly set to nil.
			merged := cloneMap(f.purposes[i].Override)
			if merged == nil {
				merged = map[string]any{}
			}
			for k, v := range patch {
				if k == "revision" {
					continue
				}
				if v == nil {
					delete(merged, k)
				} else {
					merged[k] = v
				}
			}
			f.purposes[i].Override = merged
			f.purposes[i].Revision++
			return http.StatusOK, nil
		}
	}
	return http.StatusNotFound, errors.New("not found")
}

func TestPersonaLauncherReconcilerChainedMultiLevelRecoveryNoPrimarySteal(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(tmp)
	cfg.Models.AutoFailoverEnabled = true
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	api := &fakeReconcilerAPI{
		revision: 1,
		launchers: []persona.LauncherInfo{
			{Name: "agy", Agent: "agy"},
			{Name: "agy@backup1", Agent: "agy"},
			{Name: "agy@backup2", Agent: "agy"},
			{Name: "codex-second", Agent: "codex"},
			{Name: "codex", Agent: "codex"},
		},
		accounts: []persona.UsageAccount{
			{ID: "a0", Provider: "antigravity", MachineLaunchers: map[string][]string{"m1": {"agy"}}, SampledAt: t0.Format(time.RFC3339), Windows: []persona.UsageAccountWindow{{Label: "7d", UsedPercent: 10, Model: "Gemini Models"}}},
			{ID: "a1", Provider: "antigravity", MachineLaunchers: map[string][]string{"m1": {"agy@backup1"}}, SampledAt: t0.Format(time.RFC3339), Windows: []persona.UsageAccountWindow{{Label: "7d", UsedPercent: 10, Model: "Gemini Models"}}},
			{ID: "a2", Provider: "antigravity", MachineLaunchers: map[string][]string{"m1": {"agy@backup2"}}, SampledAt: t0.Format(time.RFC3339), Windows: []persona.UsageAccountWindow{{Label: "7d", UsedPercent: 10, Model: "Gemini Models"}}},
			{ID: "c1", Provider: "codex", MachineLaunchers: map[string][]string{"m1": {"codex-second"}}, SampledAt: t0.Format(time.RFC3339), Windows: []persona.UsageAccountWindow{{Label: "7d", UsedPercent: 10}}},
			{ID: "c0", Provider: "codex", MachineLaunchers: map[string][]string{"m1": {"codex"}}, SampledAt: t0.Format(time.RFC3339), Windows: []persona.UsageAccountWindow{{Label: "7d", UsedPercent: 10}}},
		},
		roles: map[string]map[string]any{
			"dev1": {
				"launcher": "agy",
				"model":    "gemini-4-neon-xhigh",
				"candidates": []any{
					map[string]any{"launcher": "agy", "model": "gemini-4-neon-xhigh"},
					map[string]any{"launcher": "agy@backup1", "model": "gemini-4-neon-xhigh"},
					map[string]any{"launcher": "agy@backup2", "model": "gemini-4-neon-xhigh"},
				},
			},
			"dev3": {
				"launcher": "codex-second",
				"model":    "gpt-6.3-astra",
				"effort":   "xhigh",
				"candidates": []any{
					map[string]any{"launcher": "codex-second", "model": "gpt-6.3-astra", "effort": "xhigh"},
					map[string]any{"launcher": "codex", "model": "gpt-6.3-astra", "effort": "xhigh"},
					map[string]any{"launcher": "agy@backup2", "model": "gemini-4-neon-xhigh"},
				},
			},
		},
	}

	// Capture healthy initial baseline.
	_ = RunPersonaLauncherReconciler(context.Background(), cfg, st, api, tmp, nil, t0)

	// Step 1: agy exhausts -> dev1 degrades to agy@backup1; codex (non-primary!) exhausts on dev3.
	api.accounts[0].Windows[0].UsedPercent = 100
	api.accounts[4].Windows[0].UsedPercent = 100
	_ = RunPersonaLauncherReconciler(context.Background(), cfg, st, api, tmp, nil, t0.Add(2*time.Minute))
	if api.roles["dev1"]["launcher"] != "agy@backup1" {
		t.Fatalf("expected dev1 degraded to agy@backup1, got %v", api.roles["dev1"]["launcher"])
	}

	// Step 2: agy@backup1 ALSO exhausts -> dev1 degrades to agy@backup2; codex-second ALSO exhausts -> dev3 degrades to agy@backup2 (cross-family!).
	api.accounts[1].Windows[0].UsedPercent = 100
	api.accounts[3].Windows[0].UsedPercent = 100
	_ = RunPersonaLauncherReconciler(context.Background(), cfg, st, api, tmp, nil, t0.Add(4*time.Minute))
	if api.roles["dev1"]["launcher"] != "agy@backup2" || api.roles["dev3"]["launcher"] != "agy@backup2" {
		t.Fatalf("expected both roles on agy@backup2, got dev1=%v dev3=%v", api.roles["dev1"]["launcher"], api.roles["dev3"]["launcher"])
	}

	// Step 3 (Adversarial out-of-order recovery):
	// - On dev1: original primary agy recovers FIRST -> MUST become primary.
	// - On dev3: non-primary codex recovers BEFORE codex-second -> MUST auto-promote from Gemini back to codex!
	api.accounts[0].Windows[0].UsedPercent = 5
	api.accounts[4].Windows[0].UsedPercent = 5
	_ = RunPersonaLauncherReconciler(context.Background(), cfg, st, api, tmp, nil, t0.Add(10*time.Minute))
	if api.roles["dev1"]["launcher"] != "agy" {
		t.Fatalf("expected dev1 restored to original primary agy, got %v", api.roles["dev1"]["launcher"])
	}
	if api.roles["dev3"]["launcher"] != "codex" || api.roles["dev3"]["model"] != "gpt-6.3-astra" || api.roles["dev3"]["effort"] != "xhigh" {
		t.Fatalf("expected dev3 promoted back to same-family codex ahead of agy@backup2, got %+v", api.roles["dev3"])
	}

	// Step 4 (Adversarial secondary recovery):
	// - On dev1: agy@backup1 recovers AFTER agy -> MUST NOT steal primary away from agy!
	// - On dev3: original primary codex-second recovers -> MUST reclaim primary ahead of codex!
	api.accounts[1].Windows[0].UsedPercent = 5
	api.accounts[3].Windows[0].UsedPercent = 5
	_ = RunPersonaLauncherReconciler(context.Background(), cfg, st, api, tmp, nil, t0.Add(12*time.Minute))
	if api.roles["dev1"]["launcher"] != "agy" {
		t.Fatalf("secondary backup agy@backup1 MUST NOT steal primary from original default agy, got %v", api.roles["dev1"]["launcher"])
	}
	if got := strings.Join(roleCandLaunchers(api.roles["dev1"]), ","); got != "agy,agy@backup1,agy@backup2" {
		t.Fatalf("unexpected dev1 candidate order: %s", got)
	}
	if api.roles["dev3"]["launcher"] != "codex-second" {
		t.Fatalf("expected dev3 original primary codex-second to reclaim primary, got %v", api.roles["dev3"]["launcher"])
	}
	if got := strings.Join(roleCandLaunchers(api.roles["dev3"]), ","); got != "codex-second,codex,agy@backup2" {
		t.Fatalf("unexpected dev3 candidate order: %s", got)
	}
}

func TestPersonaLauncherReconcilerLegacyStateBaselineReconstruction(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 2, 50, 0, 0, time.UTC)
	liveCands := []map[string]any{
		{"launcher": "agy@backup2", "model": "gemini-4-neon-xhigh"},
		{"launcher": "codex-second", "model": "gpt-6.3-astra", "effort": "xhigh"},
	}
	roleSusp := []SuspendedCandidate{
		{RoleID: "dev1", Launcher: "codex", Candidate: map[string]any{"launcher": "codex", "model": "gpt-6.3-astra"}, OriginalIdx: 3, AfterAnchor: "codex-second", BeforeAnchor: "glm", SuspendedAt: t0.Add(8 * time.Second)},
		{RoleID: "dev1", Launcher: "agy", Candidate: map[string]any{"launcher": "agy", "model": "gemini-4-neon-xhigh"}, OriginalIdx: 1, AfterAnchor: "agy@backup1", BeforeAnchor: "codex-second", SuspendedAt: t0.Add(11 * time.Second)},
		{RoleID: "dev1", Launcher: "agy@backup1", Candidate: map[string]any{"launcher": "agy@backup1", "model": "gemini-4-neon-xhigh"}, OriginalIdx: 0, BeforeAnchor: "agy@backup2", WasPrimary: true, PrimaryModel: "gemini-4-neon-xhigh", SuspendedAt: t0.Add(3 * time.Hour)},
		{RoleID: "dev1", Launcher: "glm", Candidate: map[string]any{"launcher": "glm", "model": "glm-5.4"}, OriginalIdx: 2, AfterAnchor: "codex-second", SuspendedAt: t0.Add(6 * time.Hour)},
	}
	base := reconstructRoleBaseline(map[string]any{"launcher": "agy@backup2"}, liveCands, roleSusp, t0.Add(7*time.Hour))
	var order []string
	for _, c := range base.Candidates {
		order = append(order, candidateLauncher(c))
	}
	if got := strings.Join(order, ","); got != "agy@backup1,agy,agy@backup2,codex-second,codex,glm" {
		t.Fatalf("unexpected LIFO reconstructed baseline order: %s", got)
	}
	if base.PrimaryLauncher != "agy@backup1" || base.PrimaryModel != "gemini-4-neon-xhigh" {
		t.Fatalf("unexpected reconstructed baseline primary: %+v", base)
	}
}

func TestPersonaLauncherReconcilerModelConfigPurposesEvictAndAutoRestore(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(tmp)
	cfg.Models.AutoFailoverEnabled = true
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	api := &fakePurposeReconcilerAPI{
		fakeReconcilerAPI: fakeReconcilerAPI{
			revision: 1,
			launchers: []persona.LauncherInfo{
				{Name: "agy@backup1", Agent: "agy"},
				{Name: "agy@backup2", Agent: "agy"},
				{Name: "codex-second", Agent: "codex"},
				{Name: "glm"},
			},
			accounts: []persona.UsageAccount{
				{ID: "a1", Provider: "antigravity", MachineLaunchers: map[string][]string{"m1": {"agy@backup1"}}, SampledAt: t0.Format(time.RFC3339), Windows: []persona.UsageAccountWindow{{Label: "7d", UsedPercent: 100, Model: "Gemini Models", ResetsAt: t0.Add(24 * time.Hour).Format(time.RFC3339)}}},
				{ID: "a2", Provider: "antigravity", MachineLaunchers: map[string][]string{"m1": {"agy@backup2"}}, SampledAt: t0.Format(time.RFC3339), Windows: []persona.UsageAccountWindow{{Label: "5h", UsedPercent: 20, Model: "Gemini Models"}}},
				{ID: "c2", Provider: "codex", MachineLaunchers: map[string][]string{"m1": {"codex-second"}}, SampledAt: t0.Format(time.RFC3339), Windows: []persona.UsageAccountWindow{{Label: "7d", UsedPercent: 50}}},
				{ID: "g1", Provider: "glm", SampledAt: t0.Format(time.RFC3339), Windows: []persona.UsageAccountWindow{{Label: "5h", UsedPercent: 100, ResetsAt: t0.Add(1 * time.Hour).Format(time.RFC3339)}}},
			},
			roles: map[string]map[string]any{
				"dev1": {
					"launcher": "agy@backup2",
					"model":    "gemini-4-neon-xhigh",
					"candidates": []any{
						map[string]any{"launcher": "agy@backup2", "model": "gemini-4-neon-xhigh"},
						map[string]any{"launcher": "codex-second", "model": "gpt-6.3-astra", "effort": "xhigh"},
					},
				},
			},
		},
		purposeConflict: true, // verify 409 retry on purpose PATCH
		purposes: []persona.ModelPurpose{
			{
				ID:          "assistant",
				Revision:    6,
				ProviderIDs: []string{"launcher.agy@backup1", "launcher.agy@backup2", "launcher.codex-second"},
				Override:    map[string]any{"provider": "launcher.agy@backup1", "model": "gemini-4-neon-xhigh", "permission_mode": "bypassPermissions"},
			},
			{
				ID:          "agent.new",
				Revision:    3,
				ProviderIDs: []string{"launcher.agy@backup1", "launcher.agy@backup2", "launcher.codex-second"},
				Override:    map[string]any{"provider": "launcher.agy@backup1"},
			},
			{
				ID:          "review.plan",
				Revision:    1,
				ProviderIDs: []string{"launcher.glm"}, // single allowed provider -> must NOT patch to unsupported provider
				Override:    map[string]any{"provider": "launcher.glm", "model": "glm-5.4"},
			},
		},
	}

	// 1. agy@backup1 exhausted -> assistant & agent.new redirect to same-family agy@backup2; review.plan stays safely untouched.
	res1 := RunPersonaLauncherReconciler(context.Background(), cfg, st, api, tmp, nil, t0)
	if len(res1.Errors) != 0 {
		t.Fatalf("unexpected errors: %v", res1.Errors)
	}
	if api.purposes[0].Override["provider"] != "launcher.agy@backup2" || api.purposes[0].Override["model"] != "gemini-4-neon-xhigh" || api.purposes[0].Override["permission_mode"] != "bypassPermissions" {
		t.Fatalf("assistant not redirected cleanly to same-family agy@backup2: %+v", api.purposes[0].Override)
	}
	if api.purposes[1].Override["provider"] != "launcher.agy@backup2" || api.purposes[1].Override["model"] != nil {
		t.Fatalf("agent.new should preserve no-model override on same-family redirect: %+v", api.purposes[1].Override)
	}
	if api.purposes[2].Override["provider"] != "launcher.glm" {
		t.Fatalf("review.plan with single provider_id must NOT be mutated: %+v", api.purposes[2].Override)
	}

	// 2. Chained eviction: agy@backup2 ALSO exhausts -> assistant falls back to codex-second (with effort=xhigh), while preserving agy@backup1 as OriginalOverride!
	api.accounts[1].Windows[0].UsedPercent = 100
	_ = RunPersonaLauncherReconciler(context.Background(), cfg, st, api, tmp, nil, t0.Add(5*time.Minute))
	if api.purposes[0].Override["provider"] != "launcher.codex-second" || api.purposes[0].Override["model"] != "gpt-6.3-astra" || api.purposes[0].Override["effort"] != "xhigh" {
		t.Fatalf("expected chained fallback of assistant to codex-second with effort=xhigh, got %+v", api.purposes[0].Override)
	}

	// 3. Original agy@backup1 resets -> assistant & agent.new MUST auto-restore to exact original override,
	//    and stale cross-family fields (e.g. effort=xhigh from codex-second) MUST be explicitly cleared via JSON null!
	api.accounts[0].Windows[0].UsedPercent = 5
	res3 := RunPersonaLauncherReconciler(context.Background(), cfg, st, api, tmp, nil, t0.Add(25*time.Hour))
	if len(res3.State.SuspendedPurposes) != 0 {
		t.Fatalf("expected all suspended purposes restored, remaining=%+v", res3.State.SuspendedPurposes)
	}
	if api.purposes[0].Override["provider"] != "launcher.agy@backup1" || api.purposes[0].Override["model"] != "gemini-4-neon-xhigh" || api.purposes[0].Override["permission_mode"] != "bypassPermissions" {
		t.Fatalf("assistant did not auto-restore exact original override: %+v", api.purposes[0].Override)
	}
	if _, staleEffort := api.purposes[0].Override["effort"]; staleEffort {
		t.Fatalf("stale effort from cross-family fallback MUST be cleared via JSON null on restore, got %+v", api.purposes[0].Override)
	}
	if api.purposes[1].Override["provider"] != "launcher.agy@backup1" || len(api.purposes[1].Override) != 1 {
		t.Fatalf("agent.new did not auto-restore exact original override without stale fields: %+v", api.purposes[1].Override)
	}
}

func TestPersonaLauncherReconcilerAgentNewNoPingPongAndAlertDedup(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(tmp)
	cfg.Models.AutoFailoverEnabled = true
	t0 := time.Date(2026, 12, 28, 8, 40, 0, 0, time.UTC)
	resetShort := t0.Add(72 * time.Minute).Format(time.RFC3339)
	resetLong := t0.Add(28 * time.Hour).Format(time.RFC3339)

	api := &fakePurposeReconcilerAPI{
		fakeReconcilerAPI: fakeReconcilerAPI{
			revision: 1,
			launchers: []persona.LauncherInfo{
				{Name: "agy", Agent: "agy"},
				{Name: "agy@backup1", Agent: "agy"},
				{Name: "agy@backup2", Agent: "agy"},
				{Name: "codex-second", Agent: "codex"},
			},
			accounts: []persona.UsageAccount{
				{
					ID: "a0", Provider: "agy", MachineLaunchers: map[string][]string{"m1": {"agy"}}, SampledAt: t0.Format(time.RFC3339),
					Windows: []persona.UsageAccountWindow{
						{Label: "5h", UsedPercent: 7.6, Model: "Gemini Models", ResetsAt: t0.Add(4 * time.Hour).Format(time.RFC3339)},
						{Label: "5h", UsedPercent: 100, Model: "Claude and GPT models", ResetsAt: resetShort},
					},
				},
				{
					ID: "a1", Provider: "agy", MachineLaunchers: map[string][]string{"m1": {"agy@backup1"}}, SampledAt: t0.Format(time.RFC3339),
					Windows: []persona.UsageAccountWindow{
						{Label: "5h", UsedPercent: 1.0, Model: "Gemini Models", ResetsAt: t0.Add(4 * time.Hour).Format(time.RFC3339)},
						{Label: "7d", UsedPercent: 100, Model: "Claude and GPT models", ResetsAt: resetLong},
					},
				},
				{
					ID: "a2", Provider: "agy", MachineLaunchers: map[string][]string{"m1": {"agy@backup2"}}, SampledAt: t0.Format(time.RFC3339),
					Windows: []persona.UsageAccountWindow{
						{Label: "5h", UsedPercent: 7.7, Model: "Gemini Models", ResetsAt: t0.Add(4 * time.Hour).Format(time.RFC3339)},
						{Label: "5h", UsedPercent: 100, Model: "Claude and GPT models", ResetsAt: resetShort},
					},
				},
				{
					ID: "c2", Provider: "codex", MachineLaunchers: map[string][]string{"m1": {"codex-second"}}, SampledAt: t0.Format(time.RFC3339),
					Windows: []persona.UsageAccountWindow{{Label: "7d", UsedPercent: 24}},
				},
			},
			roles: map[string]map[string]any{
				"dev1": {
					"launcher": "agy@backup1",
					"model":    "gemini-4-neon-xhigh",
					"candidates": []any{
						map[string]any{"launcher": "agy@backup1", "model": "gemini-4-neon-xhigh"},
						map[string]any{"launcher": "agy", "model": "gemini-4-neon-xhigh"},
						map[string]any{"launcher": "agy@backup2", "model": "gemini-4-neon-xhigh"},
						map[string]any{"launcher": "codex-second", "model": "gpt-6.3-astra", "effort": "xhigh"},
					},
				},
			},
		},
		purposes: []persona.ModelPurpose{
			{
				ID:          "agent.new",
				Revision:    1,
				Fields:      []string{"provider", "model", "effort", "permission_mode"},
				ProviderIDs: []string{"launcher.agy", "launcher.agy@backup1", "launcher.agy@backup2", "launcher.codex-second"},
				Override:    map[string]any{"provider": "launcher.agy@backup1"},
			},
		},
	}

	var alerts []string
	notify := func(title, body string) { alerts = append(alerts, title+"|"+body) }

	// 1. Only Claude/GPT sub-window is 100% while Gemini is 1%..8% -> agent.new stays on agy@backup1, zero evictions, zero alerts.
	res1 := RunPersonaLauncherReconciler(context.Background(), cfg, st, api, tmp, notify, t0)
	if len(res1.SuspendedChanges) != 0 || len(alerts) != 0 || api.purposes[0].Override["provider"] != "launcher.agy@backup1" {
		t.Fatalf("healthy Gemini agy@backup1 must not be evicted by Claude/GPT sub-window: susp=%+v alerts=%v override=%+v", res1.SuspendedChanges, alerts, api.purposes[0].Override)
	}

	// 2. Now ALL 3 agy Gemini windows hit 100% -> agent.new MUST fall back cleanly to codex-second (never ping-pong among exhausted agy accounts).
	api.accounts[0].Windows[0].UsedPercent = 100
	api.accounts[0].Windows[0].ResetsAt = resetShort
	api.accounts[1].Windows[0].UsedPercent = 100
	api.accounts[1].Windows[0].ResetsAt = resetLong
	api.accounts[2].Windows[0].UsedPercent = 100
	api.accounts[2].Windows[0].ResetsAt = resetShort

	res2 := RunPersonaLauncherReconciler(context.Background(), cfg, st, api, tmp, notify, t0.Add(2*time.Minute))
	if api.purposes[0].Override["provider"] != "launcher.codex-second" {
		t.Fatalf("expected agent.new redirected cleanly to healthy codex-second, got %+v", api.purposes[0].Override)
	}
	if len(alerts) != 1 {
		t.Fatalf("expected exactly 1 suspend alert, got %d: %v", len(alerts), alerts)
	}
	if strings.Contains(alerts[0], "T09:") || strings.Contains(alerts[0], "Z）") {
		t.Fatalf("expected localized reset time instead of raw UTC RFC3339, got %q", alerts[0])
	}
	if len(res2.State.SuspendedPurposes) != 1 || res2.State.SuspendedPurposes["agent.new"].OriginalLauncher != "agy@backup1" {
		t.Fatalf("expected agent.new original launcher preserved as agy@backup1, got %+v", res2.State.SuspendedPurposes)
	}

	// 3. Repeated 2-minute ticks while still exhausted -> ZERO mutations, ZERO ping-pong, ZERO duplicate alerts!
	for _, dt := range []time.Duration{4 * time.Minute, 6 * time.Minute, 8 * time.Minute} {
		r := RunPersonaLauncherReconciler(context.Background(), cfg, st, api, tmp, notify, t0.Add(dt))
		if len(r.SuspendedChanges) != 0 || len(r.RestoredChanges) != 0 || api.purposes[0].Override["provider"] != "launcher.codex-second" {
			t.Fatalf("unexpected churn at +%v: susp=%+v rest=%+v override=%+v", dt, r.SuspendedChanges, r.RestoredChanges, api.purposes[0].Override)
		}
	}
	if len(alerts) != 1 {
		t.Fatalf("expected still 1 total alert without spam, got %d: %v", len(alerts), alerts)
	}

	// 4. Adversarial: even if dev1 had a healthy Claude-only candidate on an agy account whose Gemini is 100%,
	//    pickHealthyPurposeReplacement MUST check agent.new with effectiveModel="" (matching what it writes) and refuse to pick it.
	api.accounts[0].Windows[1].UsedPercent = 10 // Claude healthy on agy, but Gemini still 100%!
	api.roles["dev1"]["candidates"] = []any{
		map[string]any{"launcher": "agy", "model": "claude-opus-5"},
		map[string]any{"launcher": "codex-second", "model": "gpt-6.3-astra"},
	}
	api.purposes[0].Override = map[string]any{"provider": "launcher.agy@backup1"}
	repl, _, ok := pickHealthyPurposeReplacement(
		api.purposes[0], "agy@backup1", map[string]bool{"agy@backup1": true},
		api.launchers, api.roles,
		persona.ResolveLauncherUsageMap(api.accounts, api.launchers, tmp, nil),
		nil, t0.Add(10*time.Minute),
	)
	if !ok || repl != "codex-second" {
		t.Fatalf("expected agent.new replacement to skip Gemini-exhausted agy even when dev1 candidate specifies healthy claude-opus-5, got ok=%v repl=%q", ok, repl)
	}

	// 5. Alert dedup check: re-evicting the exact same (launcher, resets_at) before reset suppresses duplicate alert;
	//    once restored and later exhausted on a NEW resets_at, a fresh alert IS emitted.
	state := LoadReconcilerState(st)
	ns1, _ := filterUnnotifiedReconcileChanges(&state, []ReconcileChange{{Action: "suspend", RoleID: "purpose:agent.new", Launcher: "agy@backup1", ResetsAt: resetLong}}, nil, t0.Add(12*time.Minute))
	if len(ns1) != 0 {
		t.Fatalf("duplicate suspend for same (launcher, resets_at) must be suppressed, got %+v", ns1)
	}
	_, nr1 := filterUnnotifiedReconcileChanges(&state, nil, []ReconcileChange{{Action: "restore", RoleID: "purpose:agent.new", Launcher: "agy@backup1"}}, t0.Add(29*time.Hour))
	if len(nr1) != 1 {
		t.Fatalf("restore alert must be emitted once, got %+v", nr1)
	}
	ns2, _ := filterUnnotifiedReconcileChanges(&state, []ReconcileChange{{Action: "suspend", RoleID: "purpose:agent.new", Launcher: "agy@backup1", ResetsAt: t0.Add(60 * time.Hour).Format(time.RFC3339)}}, nil, t0.Add(30*time.Hour))
	if len(ns2) != 1 {
		t.Fatalf("fresh exhaustion with new resets_at after recovery must alert again, got %+v", ns2)
	}
}
