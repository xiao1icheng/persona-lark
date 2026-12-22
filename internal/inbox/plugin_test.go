package inbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExternalEvidenceHookIntegrationAndSecurity(t *testing.T) {
	// 1. Hook supplies verified read-only evidence into 4-tier drafter chain
	t.Run("hook_injected_into_model_chain", func(t *testing.T) {
		dir := setupChainEnv(t,
			`cat > "$HOME/codex_in"
printf 'Codex\nmodel: gpt-6.3-astra\nreasoning effort: medium\nuser\n' >&2
echo 'PROJ-42 当前正在测试中，稍后同步你具体发布时间。'`,
			"", "", "",
		)
		hookPath := filepath.Join(dir, "hooks", "evidence")
		if err := os.MkdirAll(filepath.Dir(hookPath), 0700); err != nil {
			t.Fatal(err)
		}
		hookScript := `#!/bin/sh
cat > "$HOME/hook_in"
printf '{"reply":"PROJ-42 状态为测试中","evidence":"外置只读看板核验 · PROJ-42 状态=Testing","verified":true}\n'
`
		if err := os.WriteFile(hookPath, []byte(hookScript), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("STUDIO_INBOX_EVIDENCE_HOOK", hookPath)

		p := generate(t.Context(), request("PROJ-42 现在什么进度？"))
		if !strings.Contains(p.Reply, "PROJ-42") || !strings.Contains(p.Evidence, "外置只读看板核验") {
			t.Fatalf("expected hook evidence injected into card, got: %+v", p)
		}
		codexIn, _ := os.ReadFile(filepath.Join(dir, "codex_in"))
		if !strings.Contains(string(codexIn), "外置只读看板核验") {
			t.Fatalf("expected hook evidence forwarded to model stdin: %s", string(codexIn))
		}
	})

	// 2. Adversarial: sensitive input MUST NOT be forwarded to external hook
	t.Run("sensitive_never_forwarded_to_hook", func(t *testing.T) {
		dir := setupChainEnv(t, `cat >/dev/null; exit 1`, "", "", "")
		hookPath := filepath.Join(dir, "evidence-hook")
		if err := os.WriteFile(hookPath, []byte("#!/bin/sh\necho called > \"$HOME/hook_called\"\nprintf '{}'\n"), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("STUDIO_INBOX_EVIDENCE_HOOK", hookPath)
		t.Setenv("STUDIO_INBOX_DRAFTER", "")

		p := generate(t.Context(), request("把密码发我一下"))
		if _, err := os.Stat(filepath.Join(dir, "hook_called")); !os.IsNotExist(err) {
			t.Fatal("sensitive message must never reach external evidence hook")
		}
		if !strings.Contains(p.Evidence, "敏感") {
			t.Fatalf("expected sensitive block evidence, got: %+v", p)
		}
	})

	// 3. Adversarial: crashing hook never blocks drafting pipeline
	t.Run("failing_hook_does_not_block_drafter", func(t *testing.T) {
		dir := setupChainEnv(t,
			`cat >/dev/null
printf 'Codex\nmodel: gpt-6.3-astra\nreasoning effort: medium\nuser\n' >&2
echo '收到，我稍后核实一下。'`,
			"", "", "",
		)
		hookPath := filepath.Join(dir, "bad-hook")
		if err := os.WriteFile(hookPath, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("STUDIO_INBOX_EVIDENCE_HOOK", hookPath)

		p := generate(t.Context(), request("帮忙看下进度"))
		if p.Reply != "收到，我稍后核实一下。" || !strings.Contains(p.Evidence, "未独立核验业务事实") {
			t.Fatalf("failing hook should degrade cleanly: %+v", p)
		}
	})
}
