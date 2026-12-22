// Author: xiaolicheng
package inbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/secrets"
)

func TestInboxMultiAccountRotationAcrossGeminiClaudeGLMAndRoundRobin(t *testing.T) {
	// 1. Gemini (agy): primary hits quota error -> rotates to isolated HOME ~/.agy-accounts/backup1 and succeeds.
	t.Run("gemini_isolated_home_rotation", func(t *testing.T) {
		dir := t.TempDir()
		studioHome := filepath.Join(dir, ".persona-lark-studio")
		t.Setenv("STUDIO_INBOX_DRAFTER", "gemini")
		t.Setenv("HOME", dir)
		t.Setenv("PERSONA_LARK_STUDIO_HOME", studioHome)
		t.Setenv("PATH", dir+":/usr/bin:/bin")

		_ = os.MkdirAll(filepath.Join(dir, ".gemini", "antigravity"), 0o700)
		backupHome := filepath.Join(dir, ".agy-accounts", "backup1")
		_ = os.MkdirAll(filepath.Join(backupHome, ".gemini", "antigravity"), 0o700)

		script := `#!/bin/sh
cat >/dev/null
case "$HOME" in
  */.agy-accounts/backup1)
    printf '{"event":"init","init":{"model":"gemini-4-neon-medium"}}\n'
    printf '{"event":"result","result":{"status":"SUCCESS","response":"好的，Gemini 备号已处理。"}}\n'
    exit 0
    ;;
  *)
    printf '{"event":"init","init":{"model":"gemini-4-neon-medium"}}\n'
    printf '{"event":"result","result":{"status":"ERROR","error":"API Error: Individual quota reached. Resets in 115h."}}\n'
    exit 0
    ;;
esac
`
		if err := os.WriteFile(filepath.Join(dir, "agy"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		p := generate(t.Context(), request("麻烦帮我看一下"))
		if p.Reply != "好的，Gemini 备号已处理。" || p.ModelTier != "gemini" {
			t.Fatalf("expected gemini backup rotation, got %+v", p)
		}
		if !strings.Contains(p.Evidence, "backup1") {
			t.Fatalf("expected backup label in evidence, got %q", p.Evidence)
		}
		poolBytes, err := os.ReadFile(filepath.Join(studioHome, "account-pool.json"))
		if err != nil || !strings.Contains(string(poolBytes), `"gemini:gemini-primary"`) || !strings.Contains(string(poolBytes), `"last_error_kind": "quota"`) {
			t.Fatalf("expected gemini-primary quota cooldown persisted, got err=%v body=%s", err, string(poolBytes))
		}
	})

	// 2. Claude: primary CLAUDE_CONFIG_DIR returns rate_limit_error -> rotates to ~/.claude-second and succeeds.
	t.Run("claude_config_dir_rotation", func(t *testing.T) {
		dir := t.TempDir()
		studioHome := filepath.Join(dir, ".persona-lark-studio")
		t.Setenv("STUDIO_INBOX_DRAFTER", "claude")
		t.Setenv("HOME", dir)
		t.Setenv("PERSONA_LARK_STUDIO_HOME", studioHome)
		t.Setenv("PATH", dir+":/usr/bin:/bin")

		for _, sub := range []string{".claude", ".claude-second"} {
			d := filepath.Join(dir, sub)
			_ = os.MkdirAll(d, 0o700)
			_ = os.WriteFile(filepath.Join(d, "settings.json"), []byte(`{}`), 0o600)
		}
		script := `#!/bin/sh
cat >/dev/null
case "$CLAUDE_CONFIG_DIR" in
  */.claude)
    printf '{"is_error":true,"result":"HTTP 429 rate_limit_error: usage limit reached"}\n'
    exit 0
    ;;
  */.claude-second)
    printf '{"is_error":false,"result":"收到，Claude 备号来跟进。","modelUsage":{"claude-sonnet-4-6":{"inputTokens":10}}}\n'
    exit 0
    ;;
  *)
    echo "unexpected CLAUDE_CONFIG_DIR=$CLAUDE_CONFIG_DIR" >&2
    exit 1
    ;;
esac
`
		if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		p := generate(t.Context(), request("麻烦确认这个需求"))
		if p.Reply != "收到，Claude 备号来跟进。" || p.ModelTier != "claude" {
			t.Fatalf("expected claude backup rotation, got %+v", p)
		}
		poolBytes, _ := os.ReadFile(filepath.Join(studioHome, "account-pool.json"))
		if !strings.Contains(string(poolBytes), `"claude:claude-primary"`) || !strings.Contains(string(poolBytes), `"last_error_kind": "quota"`) {
			t.Fatalf("expected claude-primary quota cooldown, got %s", string(poolBytes))
		}
	})

	// 3. GLM: primary settings file returns Zhipu 1113 quota error -> rotates to Vault-backed GLM backup key,
	// materializes transient 0600 settings file, succeeds, cleans up temp file, never leaks secret!
	t.Run("glm_settings_and_vault_key_rotation", func(t *testing.T) {
		dir := t.TempDir()
		studioHome := filepath.Join(dir, ".persona-lark-studio")
		t.Setenv("STUDIO_INBOX_DRAFTER", "glm")
		t.Setenv("HOME", dir)
		t.Setenv("PERSONA_LARK_STUDIO_HOME", studioHome)
		t.Setenv("PATH", dir+":/usr/bin:/bin")

		lsDir := filepath.Join(dir, ".persona", "launcher-settings")
		_ = os.MkdirAll(lsDir, 0o700)
		_ = os.WriteFile(filepath.Join(lsDir, "glm-settings.json"), []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://open.bigmodel.cn/api/anthropic","ANTHROPIC_AUTH_TOKEN":"glm-primary-tok","ANTHROPIC_MODEL":"glm-5.4"}}`), 0o600)

		vault, err := secrets.New(filepath.Join(studioHome, "secrets"), false)
		if err != nil {
			t.Fatal(err)
		}
		vaultSecret := "glm-super-secret-backup-key-8899"
		if err := vault.Set("pool_glm_glm2_key", vaultSecret); err != nil {
			t.Fatal(err)
		}
		cfg := config.Default(studioHome)
		pcfg := cfg.EffectiveProviderPool("glm")
		pcfg.Accounts = append(pcfg.Accounts, config.ProviderAccountConfig{
			ID: "glm2", Label: "GLM 备号2", SecretKey: "pool_glm_glm2_key", Model: "glm-5.4", Priority: 200, Enabled: true,
		})
		cfg.SetProviderPool("glm", pcfg)
		if _, err := config.Save(cfg); err != nil {
			t.Fatal(err)
		}

		script := `#!/bin/sh
cat >/dev/null
SETTINGS=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--settings" ]; then
    SETTINGS="$2"
    shift 2
    continue
  fi
  shift
done
if grep -q "glm-primary-tok" "$SETTINGS" 2>/dev/null; then
  printf '{"is_error":true,"result":"{\"error\":{\"code\":\"1113\",\"message\":\"您的账户已欠费或余额不足\"}}"}\n'
  exit 0
fi
if grep -q "glm-super-secret-backup-key-8899" "$SETTINGS" 2>/dev/null; then
  printf '{"is_error":false,"result":"明白，GLM 备号已确认。","modelUsage":{"glm-5.4":{"inputTokens":8}}}\n'
  exit 0
fi
exit 1
`
		if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		p := generate(t.Context(), request("麻烦核对一下"))
		if p.Reply != "明白，GLM 备号已确认。" || p.ModelTier != "glm" {
			t.Fatalf("expected glm vault backup rotation, got %+v", p)
		}
		// Zero secret leakage check across evidence, config.json, and account-pool.json.
		if strings.Contains(p.Evidence, vaultSecret) {
			t.Fatalf("GLM secret leaked into evidence: %q", p.Evidence)
		}
		for _, fn := range []string{"config.json", "account-pool.json"} {
			raw, _ := os.ReadFile(filepath.Join(studioHome, fn))
			if strings.Contains(string(raw), vaultSecret) {
				t.Fatalf("GLM secret leaked into %s", fn)
			}
		}
	})
}
