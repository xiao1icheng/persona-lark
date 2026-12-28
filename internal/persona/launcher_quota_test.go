// Author: xiaolicheng
package persona

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func makeFakeIDToken(t *testing.T, email string) string {
	t.Helper()
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	payloadRaw, _ := json.Marshal(map[string]any{"email": email, "sub": "user-test"})
	pay := base64.RawURLEncoding.EncodeToString(payloadRaw)
	return hdr + "." + pay + ".sig"
}

func writeCodexAuth(t *testing.T, dir, email string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{
		"tokens": map[string]any{
			"id_token": makeFakeIDToken(t, email),
		},
	})
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestResolveLauncherUsageMapCodexAndGLM(t *testing.T) {
	home := t.TempDir()
	writeCodexAuth(t, filepath.Join(home, ".codex"), "primary@example.test")
	writeCodexAuth(t, filepath.Join(home, ".codex-second"), "backup@example.test")

	// Also verify wrapper script CODEX_HOME extraction.
	binDir := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wrapper := "#!/bin/sh\nexport CODEX_HOME=\"" + filepath.Join(home, ".codex-second") + "\"\nexec codex \"$@\"\n"
	if err := os.WriteFile(filepath.Join(binDir, "codex-second"), []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}

	launchers := []LauncherInfo{
		{Name: "agy", Agent: "agy"},
		{Name: "agy@backup1", Agent: "agy"},
		{Name: "codex", Agent: "codex"},
		{Name: "codex-second", Agent: "codex"},
		{Name: "glm"},
	}
	accounts := []UsageAccount{
		{
			ID:               "agy-main",
			Provider:         "antigravity",
			MachineLaunchers: map[string][]string{"m1": {"agy"}},
			Windows:          []UsageAccountWindow{{Label: "7d", UsedPercent: 100, Model: "Gemini Models"}},
		},
		{
			ID:           "codex-main",
			Provider:     "codex",
			AccountLabel: "primary@example.test",
			Windows:      []UsageAccountWindow{{Label: "7d", UsedPercent: 100}},
		},
		{
			ID:           "codex-bak",
			Provider:     "codex",
			AccountLabel: "backup@example.test",
			Windows:      []UsageAccountWindow{{Label: "7d", UsedPercent: 88}},
		},
		{
			ID:       "glm-1",
			Provider: "glm",
			Windows:  []UsageAccountWindow{{Label: "5h", UsedPercent: 31}, {Label: "30d", UsedPercent: 100, Model: "MCP"}},
		},
	}

	got := ResolveLauncherUsageMap(accounts, launchers, home, nil)
	if got["agy"].ID != "agy-main" {
		t.Fatalf("expected agy -> agy-main, got %+v", got["agy"])
	}
	if got["codex"].ID != "codex-main" {
		t.Fatalf("expected codex -> codex-main, got %+v", got["codex"])
	}
	if got["codex-second"].ID != "codex-bak" {
		t.Fatalf("expected codex-second -> codex-bak, got %+v", got["codex-second"])
	}
	if got["glm"].ID != "glm-1" {
		t.Fatalf("expected glm -> glm-1, got %+v", got["glm"])
	}

	// Regression: an unregistered backup dir (.codex-backup2) with the SAME email must never shadow "codex".
	writeCodexAuth(t, filepath.Join(home, ".codex-backup2"), "primary@example.test")
	for iter := 0; iter < 50; iter++ {
		m := ResolveLauncherUsageMap(accounts, launchers, home, nil)
		if m["codex"].ID != "codex-main" {
			t.Fatalf("iter %d: duplicate backup dir shadowed codex: got %+v", iter, m)
		}
		if _, leaked := m["codex-backup2"]; leaked {
			t.Fatalf("iter %d: unregistered .codex-backup2 should not appear when registered launchers are known", iter)
		}
	}
}

func TestEvaluateLauncherQuotaModelFilteringAndHysteresis(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	// 1. GLM MCP 100% must NOT mark GLM chat models exhausted.
	glmAcc := &UsageAccount{
		Provider: "glm",
		Windows: []UsageAccountWindow{
			{Label: "5h", UsedPercent: 31, ResetsAt: now.Add(3 * time.Hour).Format(time.RFC3339)},
			{Label: "30d", UsedPercent: 100, Model: "MCP", ResetsAt: now.Add(72 * time.Hour).Format(time.RFC3339)},
		},
	}
	ev := EvaluateLauncherQuota(glmAcc, nil, "glm-5.4", now)
	if ev.Exhausted || !ev.Recovered {
		t.Fatalf("expected GLM healthy despite MCP 100%%, got %+v", ev)
	}

	// 2. Antigravity Claude/GPT 100% must NOT block Gemini models when Gemini is 60%.
	agyAcc := &UsageAccount{
		Provider: "antigravity",
		Windows: []UsageAccountWindow{
			{Label: "7d", UsedPercent: 100, Model: "Claude and GPT models", ResetsAt: now.Add(48 * time.Hour).Format(time.RFC3339)},
			{Label: "7d", UsedPercent: 60, Model: "Gemini Models", ResetsAt: now.Add(48 * time.Hour).Format(time.RFC3339)},
		},
	}
	if evGem := EvaluateLauncherQuota(agyAcc, nil, "gemini-4-neon-xhigh", now); evGem.Exhausted || !evGem.Recovered {
		t.Fatalf("expected Gemini candidate healthy when only Claude/GPT is 100%%, got %+v", evGem)
	}
	// Empty modelHint on Antigravity defaults to native Gemini quota when Gemini windows exist.
	if evDefault := EvaluateLauncherQuota(agyAcc, nil, "", now); evDefault.Exhausted || !evDefault.Recovered {
		t.Fatalf("expected Antigravity empty modelHint to default to healthy Gemini window, got %+v", evDefault)
	}
	if evCla := EvaluateLauncherQuota(agyAcc, nil, "claude-opus-5", now); !evCla.Exhausted {
		t.Fatalf("expected Claude candidate exhausted when Claude/GPT is 100%%, got %+v", evCla)
	}
	// Antigravity account with Gemini 100% and empty modelHint MUST still be marked exhausted.
	agyGemExhausted := &UsageAccount{
		Provider: "antigravity",
		Windows: []UsageAccountWindow{
			{Label: "5h", UsedPercent: 100, Model: "Gemini Models", ResetsAt: now.Add(2 * time.Hour).Format(time.RFC3339)},
			{Label: "7d", UsedPercent: 20, Model: "Claude and GPT models", ResetsAt: now.Add(48 * time.Hour).Format(time.RFC3339)},
		},
	}
	if evGemOut := EvaluateLauncherQuota(agyGemExhausted, nil, "", now); !evGemOut.Exhausted || evGemOut.ResetsAt == "" {
		t.Fatalf("expected Antigravity empty modelHint exhausted when Gemini is 100%%, got %+v", evGemOut)
	}
	// Antigravity account with ONLY Claude/GPT windows (no Gemini window) falls back to all windows.
	agyNoGem := &UsageAccount{
		Provider: "antigravity",
		Windows: []UsageAccountWindow{
			{Label: "5h", UsedPercent: 100, Model: "Claude and GPT models", ResetsAt: now.Add(2 * time.Hour).Format(time.RFC3339)},
		},
	}
	if evNoGem := EvaluateLauncherQuota(agyNoGem, nil, "", now); !evNoGem.Exhausted {
		t.Fatalf("expected Antigravity without Gemini windows to evaluate remaining windows, got %+v", evNoGem)
	}

	// 3. Hysteresis band: 97% is neither exhausted nor recovered.
	hystAcc := &UsageAccount{
		Provider: "codex",
		Windows:  []UsageAccountWindow{{Label: "7d", UsedPercent: 97, ResetsAt: now.Add(10 * time.Hour).Format(time.RFC3339)}},
	}
	evHyst := EvaluateLauncherQuota(hystAcc, nil, "gpt-6.3-astra", now)
	if evHyst.Exhausted || evHyst.Recovered {
		t.Fatalf("expected hysteresis band 97%% neither exhausted nor recovered, got %+v", evHyst)
	}

	// 4. Stale post-reset cache triggers NeedsRefresh instead of blind recovery.
	staleAcc := &UsageAccount{
		Provider:  "codex",
		SampledAt: now.Add(-20 * time.Minute).Format(time.RFC3339),
		Windows:   []UsageAccountWindow{{Label: "7d", UsedPercent: 100, ResetsAt: now.Add(-2 * time.Minute).Format(time.RFC3339)}},
	}
	evStale := EvaluateLauncherQuota(staleAcc, nil, "gpt-6.3-astra", now)
	if !evStale.NeedsRefresh || evStale.Recovered {
		t.Fatalf("expected NeedsRefresh=true and Recovered=false for stale 100%% cache, got %+v", evStale)
	}

	// 5. Expired health record does NOT block recovery once fresh usage confirms 0%.
	freshAcc := &UsageAccount{
		Provider:  "antigravity",
		SampledAt: now.Format(time.RFC3339),
		Windows:   []UsageAccountWindow{{Label: "7d", UsedPercent: 0, Model: "Gemini Models", ResetsAt: now.Add(7 * 24 * time.Hour).Format(time.RFC3339)}},
	}
	oldHealth := &LauncherHealthRecord{
		Launcher: "agy",
		State:    "failing",
		Kind:     "usage_limit",
		ResetsAt: now.Add(-5 * time.Minute).Format(time.RFC3339),
	}
	evRec := EvaluateLauncherQuota(freshAcc, oldHealth, "gemini-4-neon-xhigh", now)
	if !evRec.Recovered || evRec.Exhausted {
		t.Fatalf("expected expired health record not to block recovery on fresh 0%% usage, got %+v", evRec)
	}
}
