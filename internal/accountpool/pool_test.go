// Author: xiaolicheng
package accountpool

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/secrets"
)

func TestMultiProviderAutoDiscoveryAndGLMDedup(t *testing.T) {
	fakeHome := t.TempDir()
	studioHome := filepath.Join(fakeHome, ".persona-lark-studio")

	// Codex: primary + second
	for _, sub := range []string{".codex", ".codex-second"} {
		d := filepath.Join(fakeHome, sub)
		_ = os.MkdirAll(d, 0o700)
		_ = os.WriteFile(filepath.Join(d, "auth.json"), []byte(`{}`), 0o600)
	}
	// Claude: primary + work
	for _, sub := range []string{".claude", ".claude-work"} {
		d := filepath.Join(fakeHome, sub)
		_ = os.MkdirAll(d, 0o700)
		_ = os.WriteFile(filepath.Join(d, "settings.json"), []byte(`{}`), 0o600)
	}
	// Gemini/AGY: primary + isolated backup under ~/.agy-accounts/backup1
	_ = os.MkdirAll(filepath.Join(fakeHome, ".gemini", "antigravity"), 0o700)
	_ = os.MkdirAll(filepath.Join(fakeHome, ".agy-accounts", "backup1", ".gemini", "antigravity"), 0o700)

	// GLM: primary + internal duplicate + second distinct key + duplicate of second key
	lsDir := filepath.Join(fakeHome, ".persona", "launcher-settings")
	_ = os.MkdirAll(lsDir, 0o700)
	glm1 := `{"env":{"ANTHROPIC_BASE_URL":"https://open.bigmodel.cn/api/anthropic","ANTHROPIC_AUTH_TOKEN":"glm-key-one","ANTHROPIC_MODEL":"glm-5.4"}}`
	glm2 := `{"env":{"ANTHROPIC_BASE_URL":"https://open.bigmodel.cn/api/anthropic","ANTHROPIC_AUTH_TOKEN":"glm-key-two","ANTHROPIC_MODEL":"glm-5.4"}}`
	_ = os.WriteFile(filepath.Join(lsDir, "glm-settings.json"), []byte(glm1), 0o600)
	_ = os.WriteFile(filepath.Join(lsDir, "glm-auth-settings.json"), []byte(glm1), 0o600)
	_ = os.WriteFile(filepath.Join(lsDir, "glm-backup-settings.json"), []byte(glm2), 0o600)
	_ = os.MkdirAll(filepath.Join(studioHome, "accounts", "glm"), 0o700)
	_ = os.WriteFile(filepath.Join(studioHome, "accounts", "glm", "dup.json"), []byte(glm2), 0o600)

	pool := OpenWithUserHome(studioHome, fakeHome, *config.DefaultAccountPools())
	snap := pool.SnapshotAll(time.Now().UTC())

	for _, prov := range AllProviders {
		ps := snap.Providers[prov]
		if ps.Total != 2 || ps.Healthy != 2 {
			t.Fatalf("provider %s expected 2 healthy accounts, got %+v", prov, ps)
		}
	}
	if snap.Total != 8 || snap.Healthy != 8 {
		t.Fatalf("expected 8 total healthy accounts across 4 providers, got %+v", snap)
	}
	if sum := FormatSummary(snap); !strings.Contains(sum, "Codex 2/2") || !strings.Contains(sum, "Claude 2/2") || !strings.Contains(sum, "Gemini 2/2") || !strings.Contains(sum, "GLM 2/2") {
		t.Fatalf("unexpected summary: %q", sum)
	}
}

func TestRotationPriorityVsRoundRobinAndDifferentiatedCooldown(t *testing.T) {
	fakeHome := t.TempDir()
	studioHome := filepath.Join(fakeHome, ".persona-lark-studio")
	for _, sub := range []string{".claude", ".claude-b", ".claude-c"} {
		d := filepath.Join(fakeHome, sub)
		_ = os.MkdirAll(d, 0o700)
		_ = os.WriteFile(filepath.Join(d, "settings.json"), []byte(`{}`), 0o600)
	}

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	// 1. Priority mode: primary fails with quota -> 30m cooldown, backup promoted, legacy error kinds isolated
	cfgPrio := *config.DefaultAccountPools()
	pool := OpenWithUserHome(studioHome, fakeHome, cfgPrio)
	cands := pool.SelectOrdered("claude", now, false)
	if len(cands) != 3 || cands[0].ID != "claude-primary" {
		t.Fatalf("expected claude-primary first, got %+v", cands)
	}
	kind, until, err := pool.RecordFailure("claude", "claude-primary", "HTTP 429 rate_limit_error: usage limit reached", now)
	if err != nil || kind != ErrorQuota || until.Sub(now) != 30*time.Minute {
		t.Fatalf("expected 30m quota cooldown, got kind=%s dur=%v err=%v", kind, until.Sub(now), err)
	}
	if got := ClassifyError("API Error: Your workspace is out of credits. Ask your workspace owner to refill in order to continue."); got != ErrorQuota {
		t.Fatalf("expected out-of-credits to classify as ErrorQuota, got %q", got)
	}
	cands = pool.SelectOrdered("claude", now.Add(5*time.Minute), false)
	if len(cands) != 2 || cands[0].ID != "claude-b" {
		t.Fatalf("expected claude-b after primary cooled, got %+v", cands)
	}
	// Reset and switch to round_robin strategy
	if err := pool.ResetCooldown("claude", "all"); err != nil {
		t.Fatal(err)
	}

	cfgRR := *config.DefaultAccountPools()
	cfgRR.Claude.Strategy = StrategyRoundRobin
	poolRR := OpenWithUserHome(studioHome, fakeHome, cfgRR)

	// Mark primary used at T+1m -> b (never used) should come first, then c, then primary
	_ = poolRR.RecordSuccess("claude", "claude-primary", now.Add(1*time.Minute))
	rr1 := poolRR.SelectOrdered("claude", now.Add(2*time.Minute), false)
	if len(rr1) != 3 || rr1[0].ID != "claude-b" {
		t.Fatalf("round_robin expected unused claude-b first, got %+v", rr1)
	}
	_ = poolRR.RecordSuccess("claude", "claude-b", now.Add(2*time.Minute))
	rr2 := poolRR.SelectOrdered("claude", now.Add(3*time.Minute), false)
	if rr2[0].ID != "claude-c" {
		t.Fatalf("round_robin expected unused claude-c next, got %+v", rr2)
	}
	_ = poolRR.RecordSuccess("claude", "claude-c", now.Add(3*time.Minute))
	rr3 := poolRR.SelectOrdered("claude", now.Add(4*time.Minute), false)
	if rr3[0].ID != "claude-primary" {
		t.Fatalf("round_robin expected oldest-used claude-primary next, got %+v", rr3)
	}
}

func TestClassifyAllFourProvidersErrors(t *testing.T) {
	cases := []struct {
		msg  string
		want ErrorKind
	}{
		{"API Error: Individual quota reached. Resets in 115h.", ErrorQuota},
		{"RESOURCE_EXHAUSTED: Individual quota reached", ErrorQuota},
		{`{"error":{"code":"1113","message":"您的账户已欠费或余额不足"}}`, ErrorQuota},
		{`{"error":{"code":"1302","message":"您当前使用该API的并发数过高"}}`, ErrorQuota},
		{`{"error":{"code":"1002","message":"Authorization Token非法"}}`, ErrorAuth},
		{"Error: not signed in; run 'agy login' to sign in", ErrorAuth},
		{"authentication_error: invalid x-api-key", ErrorAuth},
		{"529 overloaded_error: Anthropic API overloaded", ErrorUnavailable},
		{"random transient parse hiccup", ErrorTemporary},
	}
	for _, tc := range cases {
		if got := ClassifyError(tc.msg); got != tc.want {
			t.Fatalf("ClassifyError(%q) = %s, want %s", tc.msg, got, tc.want)
		}
	}
}

func TestGLMSettingsVaultMaterializationAndLegacyCodexMirror(t *testing.T) {
	fakeHome := t.TempDir()
	studioHome := filepath.Join(fakeHome, ".persona-lark-studio")
	vault, err := secrets.New(filepath.Join(studioHome, "secrets"), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := vault.Set("pool_glm_acc2_key", "secret-glm-key-123456"); err != nil {
		t.Fatal(err)
	}
	acc := AccountState{
		Provider:  "glm",
		ID:        "glm-acc2",
		SecretKey: "pool_glm_acc2_key",
		Model:     "glm-5.4",
	}
	settingsPath, cleanup, err := MaterializeGLMSettings(acc, vault)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(settingsPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 temp settings file, got mode=%v err=%v", info.Mode().Perm(), err)
	}
	body, _ := os.ReadFile(settingsPath)
	if !strings.Contains(string(body), "secret-glm-key-123456") || !strings.Contains(string(body), DefaultGLMBaseURL) {
		t.Fatalf("unexpected materialized GLM settings: %s", string(body))
	}
	cleanup()
	if _, err := os.Stat(settingsPath); !os.IsNotExist(err) {
		t.Fatalf("expected temp GLM settings file cleaned up, err=%v", err)
	}

	// Verify codex writes mirror to codex-pool.json and concurrent writes don't corrupt JSON
	_ = os.MkdirAll(filepath.Join(fakeHome, ".codex"), 0o700)
	_ = os.WriteFile(filepath.Join(fakeHome, ".codex", "auth.json"), []byte(`{}`), 0o600)
	pool := OpenWithUserHome(studioHome, fakeHome, *config.DefaultAccountPools())
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			if n%2 == 0 {
				_ = pool.RecordSuccess("codex", "codex-primary", time.Now().UTC())
			} else {
				_, _, _ = pool.RecordFailure("glm", "glm-acc2", "429 rate limit", time.Now().UTC())
			}
		}(i)
	}
	wg.Wait()
	if _, err := os.Stat(filepath.Join(studioHome, "codex-pool.json")); err != nil {
		t.Fatalf("expected mirrored codex-pool.json: %v", err)
	}
	if _, err := os.Stat(filepath.Join(studioHome, "account-pool.json")); err != nil {
		t.Fatalf("expected account-pool.json: %v", err)
	}
}

func TestDiscoverPersonaAgyProfiles(t *testing.T) {
	fakeHome := t.TempDir()
	studioHome := filepath.Join(fakeHome, ".persona-lark-studio")

	// Primary signed-in ~/.gemini
	_ = os.MkdirAll(filepath.Join(fakeHome, ".gemini"), 0o700)
	_ = os.WriteFile(filepath.Join(fakeHome, ".gemini", "jetski-standalone-oauth-token-unified"), []byte("tok-primary"), 0o600)

	profilesRoot := filepath.Join(fakeHome, ".persona", "agy-profiles")
	_ = os.MkdirAll(profilesRoot, 0o700)

	// 1. Unsigned-in Persona skeleton (antigravity-cli exists, NO token file) -> must be skipped
	_ = os.MkdirAll(filepath.Join(profilesRoot, "backup1", "home", ".gemini", "antigravity-cli"), 0o700)
	_ = os.WriteFile(filepath.Join(profilesRoot, "backup1", "home", ".gemini", "antigravity-cli", "settings.json"), []byte(`{}`), 0o600)

	// 2. Signed-in backup2 (priority 10, standalone token)
	_ = os.MkdirAll(filepath.Join(profilesRoot, "backup2", "home", ".gemini"), 0o700)
	_ = os.WriteFile(filepath.Join(profilesRoot, "backup2", "home", ".gemini", "jetski-standalone-oauth-token-unified"), []byte("tok-2"), 0o600)

	// 3. Signed-in backup3 (priority 1, antigravity-cli token) -> must sort ahead of backup2
	_ = os.MkdirAll(filepath.Join(profilesRoot, "backup3", "home", ".gemini", "antigravity-cli"), 0o700)
	_ = os.WriteFile(filepath.Join(profilesRoot, "backup3", "home", ".gemini", "antigravity-cli", "antigravity-oauth-token-unified"), []byte("tok-3"), 0o600)

	// 4. Signed-in but disabled profile -> registered as disabled, excluded from SelectOrdered
	_ = os.MkdirAll(filepath.Join(profilesRoot, "disabled1", "home", ".gemini"), 0o700)
	_ = os.WriteFile(filepath.Join(profilesRoot, "disabled1", "home", ".gemini", "jetski-standalone-oauth-token-unified"), []byte("tok-dis"), 0o600)

	// 5. Zero-byte token file -> must be skipped
	_ = os.MkdirAll(filepath.Join(profilesRoot, "empty0", "home", ".gemini"), 0o700)
	_ = os.WriteFile(filepath.Join(profilesRoot, "empty0", "home", ".gemini", "jetski-standalone-oauth-token-unified"), nil, 0o600)

	// 6. Signed-in profile dir on disk absent from profiles.json -> discovered after configured profiles
	_ = os.MkdirAll(filepath.Join(profilesRoot, "orphan1", "home", ".gemini"), 0o700)
	_ = os.WriteFile(filepath.Join(profilesRoot, "orphan1", "home", ".gemini", "jetski-standalone-oauth-token-unified"), []byte("tok-orphan"), 0o600)

	profilesJSON := `[
		{"id":"backup1","display_name":"Gemini 备号 1","enabled":true,"priority":0},
		{"id":"backup2","display_name":"Gemini 备号 2","enabled":true,"priority":10},
		{"id":"backup3","display_name":"Gemini 备号 3","enabled":true,"priority":1},
		{"id":"disabled1","display_name":"已停用备号","enabled":false,"priority":2},
		{"id":"empty0","display_name":"空令牌","enabled":true,"priority":3},
		{"id":"../escape","display_name":"越权路径","enabled":true,"priority":0}
	]`
	_ = os.WriteFile(filepath.Join(profilesRoot, "profiles.json"), []byte(profilesJSON), 0o600)

	pool := OpenWithUserHome(studioHome, fakeHome, *config.DefaultAccountPools())
	now := time.Now().UTC()
	snap := pool.SnapshotProvider("gemini", now)

	if snap.Total != 5 || snap.Healthy != 4 || snap.Disabled != 1 {
		t.Fatalf("expected 5 total (4 healthy, 1 disabled), got %+v", snap)
	}
	cands := pool.SelectOrdered("gemini", now, false)
	if len(cands) != 4 {
		t.Fatalf("expected 4 healthy candidates, got %+v", cands)
	}
	wantOrder := []struct {
		id       string
		launcher string
	}{
		{"gemini-primary", "agy"},
		{"gemini-backup3", "agy@backup3"},
		{"gemini-backup2", "agy@backup2"},
		{"gemini-orphan1", "agy@orphan1"},
	}
	for i, w := range wantOrder {
		if cands[i].ID != w.id || cands[i].Launcher != w.launcher {
			t.Fatalf("candidate[%d] = (%s, %s), want (%s, %s)", i, cands[i].ID, cands[i].Launcher, w.id, w.launcher)
		}
	}
	if !strings.Contains(cands[1].Label, "Gemini 备号 3") || !strings.Contains(cands[1].Label, "agy@backup3") {
		t.Fatalf("unexpected label for backup3: %q", cands[1].Label)
	}
	if cands[1].Home != filepath.Join(profilesRoot, "backup3", "home") {
		t.Fatalf("unexpected home for backup3: %q", cands[1].Home)
	}
}
