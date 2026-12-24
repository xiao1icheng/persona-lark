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
