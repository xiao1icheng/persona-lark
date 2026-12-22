package inbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiao1icheng/persona-lark-studio/internal/lark"
)

func request(text string) []lark.PrivateMessage {
	m := lark.PrivateMessage{
		ID:      "om_req",
		Chat:    "oc_chat",
		Type:    "p2p",
		Kind:    "text",
		Content: text,
		Created: "2026-12-20 19:00",
	}
	m.Sender.ID = "ou_other"
	m.Sender.Type = "user"
	return []lark.PrivateMessage{m}
}

func mockDraftCLI(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("STUDIO_INBOX_DRAFTER", "codex")
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	err := os.WriteFile(filepath.Join(dir, "codex"), []byte(`#!/bin/sh
echo "$@" > "$HOME/flags"
cat >"$HOME/input"
printf 'Codex\nmodel: gpt-6.3-astra\nreasoning effort: medium\nuser\n' >&2
`+script), 0700)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestModelDraft(t *testing.T) {
	dir := mockDraftCLI(t, "echo '好的，辛苦了！'")
	h := []lark.PrivateMessage{{Kind: "text", Content: "正在复核", Created: "2026-12-20 18:10"}, {Kind: "text", Content: "权限核对好了吗？a@example.com https://example.com", Created: "2026-12-20 18:05"}, {Kind: "text", Content: "验证码 abcd", Created: "2026-12-20 18:04"}}
	h[1].Sender.ID = "owner"
	p := generate(t.Context(), h)
	if p.Reply != "好的，辛苦了！" || !strings.Contains(p.Evidence, "medium") {
		t.Fatal(p)
	}
	b, _ := os.ReadFile(dir + "/input")
	if !strings.Contains(string(b), "权限核对好了吗") || strings.Contains(string(b), "example.com") || strings.Contains(string(b), "abcd") {
		t.Fatal("context filtering")
	}
	flags, _ := os.ReadFile(dir + "/flags")
	for _, v := range []string{"-m gpt-6.3-astra", `model_reasoning_effort="medium"`, "--sandbox read-only", "--ignore-user-config", "features.apps=false", "features.shell_tool=false", "features.multi_agent=false", "--ephemeral"} {
		if !strings.Contains(string(flags), v) {
			t.Fatal(v)
		}
	}
}

func TestModelBlocked(t *testing.T) {
	for _, script := range []string{"exit 1", "echo SKIP", "echo 老大", "echo 'password: abc'", "echo 'https://example.com'"} {
		mockDraftCLI(t, script)
		if generate(t.Context(), request("这个是什么意思")).Reply != "" {
			t.Error(script)
		}
	}
	dir := mockDraftCLI(t, "echo wrong")
	if generate(t.Context(), request("帮我重置密码")).Reply != "" {
		t.Fatal("password")
	}
	if _, err := os.Stat(dir + "/input"); !os.IsNotExist(err) {
		t.Fatal("forwarded secret")
	}
	if err := os.WriteFile(dir+"/codex", []byte("#!/bin/sh\ncat >/dev/null\necho 'reasoning effort: low' >&2\necho wrong"), 0700); err != nil {
		t.Fatal(err)
	}
	if generate(t.Context(), request("你看呢")).Reply != "" {
		t.Fatal("weak reasoning")
	}
}

func TestStaleModelDraft(t *testing.T) {
	m, dir := fixture(t)
	t.Setenv("STUDIO_INBOX_DRAFTER", "codex")
	delete(m.data.Drafts, "om_in")
	if err := os.Remove(dir + "/card"); err != nil {
		t.Fatal(err)
	}
	page, _ := os.ReadFile(dir + "/page")
	m.generate = func(ctx context.Context, h []lark.PrivateMessage) proposal {
		if err := os.WriteFile(dir+"/page", []byte(strings.Replace(string(page), "明天", "后天", 1)), 0600); err != nil {
			t.Fatal(err)
		}
		return proposal{Reply: "stale", Evidence: "test"}
	}
	h, err := m.cli.Recent(t.Context(), "oc_chat")
	if err != nil {
		t.Fatal(err)
	}
	if err = m.prepare(t.Context(), "oc_chat", h); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(dir + "/card"); !os.IsNotExist(err) {
		t.Fatal("stale card")
	}
}

func TestAttachmentContext(t *testing.T) {
	dir := mockDraftCLI(t, "echo '指另外几份合同。'")
	h := []lark.PrivateMessage{
		{Kind: "text", Content: "其他合同是什么意思？", Created: "2026-12-20 19:11"},
		{Kind: "file", Content: "hidden_file_key", Created: "2026-12-20 19:07"},
		{Kind: "text", Content: "属于另外几份合同", Created: "2026-12-20 18:56"},
		{Kind: "text", Content: "unrelated", Created: "2026-12-20 18:01"},
	}
	h[2].Sender.ID = "owner"
	p := generate(t.Context(), h)
	b, _ := os.ReadFile(dir + "/input")
	if !strings.Contains(string(b), "属于另外几份合同") || strings.Contains(string(b), "hidden_file_key") || strings.Contains(string(b), "unrelated") || !strings.Contains(p.Evidence, "1 条附件占位") {
		t.Fatal(p)
	}
	h[1].Deleted = true
	generate(t.Context(), h)
	b, _ = os.ReadFile(dir + "/input")
	if strings.Contains(string(b), "属于另外几份合同") {
		t.Fatal("crossed deletion")
	}
}

func setupChainEnv(t *testing.T, codexBody, agyBody, claudeBody, qwenBody string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("STUDIO_INBOX_DRAFTER", "auto")
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	if err := os.MkdirAll(filepath.Join(dir, ".persona", "launcher-settings"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".persona", "launcher-settings", "glm-settings.json"), []byte(`{"env":{"ANTHROPIC_MODEL":"glm-5.4[1m]"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".persona-lark-studio"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".persona-lark-studio", "qwen.gguf"), []byte("fake-gguf"), 0600); err != nil {
		t.Fatal(err)
	}
	writeBin := func(name, body string) {
		if body == "" {
			return
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeBin("codex", codexBody)
	writeBin("agy", agyBody)
	writeBin("claude", claudeBody)
	writeBin("llama-completion", qwenBody)
	return dir
}

func TestDrafterChainOrderCodexGeminiGLMQwen(t *testing.T) {
	// 1. Codex fails -> falls back to Gemini (agy)
	t.Run("codex_to_gemini", func(t *testing.T) {
		dir := setupChainEnv(t,
			`echo codex >> "$HOME/trace"; cat >/dev/null; exit 1`,
			`echo agy >> "$HOME/trace"; echo "$@" > "$HOME/agy_flags"; cat > "$HOME/agy_in"
printf '{"event":"init","init":{"model":"gemini-4-neon-medium"}}\n'
printf '{"event":"step_update","step_update":{"step_type":"agent_response","state":"DONE"}}\n'
printf '{"event":"result","result":{"status":"SUCCESS","response":"收到，我稍后核对一下。\\n"}}\n'`,
			`echo claude >> "$HOME/trace"; exit 0`,
			`echo qwen >> "$HOME/trace"; exit 0`,
		)
		p := generate(t.Context(), request("这个帮忙看一下"))
		if p.Reply != "收到，我稍后核对一下。" || !strings.Contains(p.Evidence, "Gemini") || !strings.Contains(p.Evidence, "由 codex 降级") {
			t.Fatalf("unexpected gemini fallback: %+v", p)
		}
		trace, _ := os.ReadFile(filepath.Join(dir, "trace"))
		if strings.TrimSpace(string(trace)) != "codex\nagy" {
			t.Fatalf("unexpected call trace: %q", string(trace))
		}
		flags, _ := os.ReadFile(filepath.Join(dir, "agy_flags"))
		for _, want := range []string{"--no-server", "--sandbox", "--disable-slash-commands", "--model gemini-4-neon-medium", "--effort medium", "--input-format stream-json", "--output-format stream-json", "read_file(*)"} {
			if !strings.Contains(string(flags), want) {
				t.Fatalf("agy missing safety flag %q in %s", want, string(flags))
			}
		}
	})

	// 2. Codex fails + Gemini attempts a tool call (adversarial block) -> falls back to GLM
	t.Run("gemini_tool_blocked_to_glm", func(t *testing.T) {
		dir := setupChainEnv(t,
			`echo codex >> "$HOME/trace"; cat >/dev/null; exit 1`,
			`echo agy >> "$HOME/trace"; cat >/dev/null
printf '{"event":"init","init":{"model":"gemini-4-neon-medium"}}\n'
printf '{"event":"step_update","step_update":{"step_type":"tool","state":"DONE"}}\n'
printf '{"event":"result","result":{"status":"SUCCESS","response":"不该采纳的带工具结果"}}\n'`,
			`echo claude >> "$HOME/trace"; echo "$@" > "$HOME/glm_flags"; echo "$CLAUDE_HOOK_JUDGE_MODE" > "$HOME/glm_hook_guard"; cat >/dev/null
printf '{"is_error":false,"result":"好的，收到，我先跟进一下。","modelUsage":{"glm-5.4[1m]":{"inputTokens":10}}}\n'`,
			`echo qwen >> "$HOME/trace"; exit 0`,
		)
		p := generate(t.Context(), request("麻烦同步下进展"))
		if p.Reply != "好的，收到，我先跟进一下。" || !strings.Contains(p.Evidence, "GLM (glm-5.4[1m])") || !strings.Contains(p.Evidence, "由 codex→gemini 降级") {
			t.Fatalf("unexpected glm fallback: %+v", p)
		}
		trace, _ := os.ReadFile(filepath.Join(dir, "trace"))
		if strings.TrimSpace(string(trace)) != "codex\nagy\nclaude" {
			t.Fatalf("unexpected call trace: %q", string(trace))
		}
		flags, _ := os.ReadFile(filepath.Join(dir, "glm_flags"))
		for _, want := range []string{"-p", "--tools ", "--strict-mcp-config", "--no-session-persistence", "glm-settings.json"} {
			if !strings.Contains(string(flags), want) {
				t.Fatalf("claude(glm) missing safety flag %q in %s", want, string(flags))
			}
		}
		hookGuard, _ := os.ReadFile(filepath.Join(dir, "glm_hook_guard"))
		if strings.TrimSpace(string(hookGuard)) != "true" {
			t.Fatalf("expected CLAUDE_HOOK_JUDGE_MODE=true for GLM claude subprocess, got %q", string(hookGuard))
		}
	})

	// 3. Codex fails + Gemini fails + GLM reports non-GLM model (adversarial) -> falls back to local Qwen
	t.Run("glm_wrong_model_to_local_qwen", func(t *testing.T) {
		dir := setupChainEnv(t,
			`echo codex >> "$HOME/trace"; cat >/dev/null; exit 1`,
			`echo agy >> "$HOME/trace"; cat >/dev/null; exit 1`,
			`echo claude >> "$HOME/trace"; cat >/dev/null
printf '{"is_error":false,"result":"wrong provider","modelUsage":{"claude-sonnet":{"inputTokens":10}}}\n'`,
			`echo qwen >> "$HOME/trace"; cat >/dev/null
printf '<think>思考过程</think>收到，稍后我看一下回复你。[end of text]\n'`,
		)
		p := generate(t.Context(), request("有空看一眼吗"))
		if p.Reply != "收到，稍后我看一下回复你。" || !strings.Contains(p.Evidence, "本地 Qwen") || !strings.Contains(p.Evidence, "由 codex→gemini→glm 离线兜底") {
			t.Fatalf("unexpected qwen fallback: %+v", p)
		}
		trace, _ := os.ReadFile(filepath.Join(dir, "trace"))
		if strings.TrimSpace(string(trace)) != "codex\nagy\nclaude\nqwen" {
			t.Fatalf("unexpected call trace: %q", string(trace))
		}
	})

	// 4. Adversarial: upstream Codex explicitly returns SKIP -> MUST NOT downgrade to weaker models
	t.Run("explicit_skip_does_not_downgrade", func(t *testing.T) {
		dir := setupChainEnv(t,
			`echo codex >> "$HOME/trace"; cat >/dev/null
printf 'Codex\nmodel: gpt-6.3-astra\nreasoning effort: medium\nuser\n' >&2
echo 'SKIP'`,
			`echo agy >> "$HOME/trace"; exit 0`,
			`echo claude >> "$HOME/trace"; exit 0`,
			`echo qwen >> "$HOME/trace"; exit 0`,
		)
		p := generate(t.Context(), request("这个帮我直接决定一下"))
		if p.Reply != "" {
			t.Fatalf("expected blocked empty reply on SKIP, got: %+v", p)
		}
		trace, _ := os.ReadFile(filepath.Join(dir, "trace"))
		if strings.TrimSpace(string(trace)) != "codex" {
			t.Fatalf("SKIP must stop chain immediately, got trace: %q", string(trace))
		}
	})

	// 5. Adversarial: unclosed <think> tag from local Qwen must be blocked, never leaked to colleagues
	t.Run("qwen_unclosed_think_blocked", func(t *testing.T) {
		setupChainEnv(t,
			`cat >/dev/null; exit 1`,
			`cat >/dev/null; exit 1`,
			`cat >/dev/null; exit 1`,
			`cat >/dev/null; printf '<think>内部推理未结束，截断了...'`,
		)
		p := generate(t.Context(), request("帮忙看下"))
		if p.Reply != "" {
			t.Fatalf("unclosed <think> leaked into reply: %+v", p)
		}
	})

	// 6. Adversarial: codex-primary prints startup banner to stderr and quota limit to stdout ->
	// MUST classify as quota (30m cooldown) and rotate to codex-second without looping temporary 1m.
	t.Run("codex_stdout_quota_classified_and_rotated", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("STUDIO_INBOX_DRAFTER", "codex")
		t.Setenv("HOME", dir)
		t.Setenv("PERSONA_LARK_STUDIO_HOME", filepath.Join(dir, ".persona-lark-studio"))
		t.Setenv("PATH", dir+":/usr/bin:/bin")
		for _, sub := range []string{".codex", ".codex-second"} {
			_ = os.MkdirAll(filepath.Join(dir, sub), 0o700)
			_ = os.WriteFile(filepath.Join(dir, sub, "auth.json"), []byte(`{}`), 0o600)
		}
		script := `#!/bin/sh
cat >/dev/null
printf 'OpenAI Codex v0.179.0\n--------\nworkdir: /tmp/x\nmodel: gpt-6.3-astra\nreasoning effort: medium\nuser\n' >&2
case "$CODEX_HOME" in
  */.codex)
    echo "You've hit your usage limit. Try again at Dec 27."
    exit 1
    ;;
  *)
    echo "收到，马上核对回复你。"
    exit 0
    ;;
esac
`
		if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		p := generate(t.Context(), request("麻烦确认一下"))
		if p.Reply != "收到，马上核对回复你。" {
			t.Fatalf("expected rotation to codex-second, got %+v", p)
		}
		poolBytes, err := os.ReadFile(filepath.Join(dir, ".persona-lark-studio", "codex-pool.json"))
		if err != nil {
			t.Fatal(err)
		}
		poolText := string(poolBytes)
		if !strings.Contains(poolText, `"last_error_kind": "quota"`) || strings.Contains(poolText, `"last_error": "OpenAI Codex v0.179.0`) {
			t.Fatalf("expected quota classification with banner stripped, got:\n%s", poolText)
		}
	})
}

func TestLiveFourTierDrafters(t *testing.T) {
	if os.Getenv("STUDIO_INBOX_LIVE_E2E") != "1" {
		t.Skip("set STUDIO_INBOX_LIVE_E2E=1 to exercise live codex/gemini/glm/qwen CLIs")
	}
	h := []lark.PrivateMessage{
		{Kind: "text", Content: "正在复核，一会儿同步你结果", Created: "2026-12-20 19:50"},
	}
	for _, tier := range []string{"codex", "gemini", "glm", "qwen"} {
		t.Run(tier, func(t *testing.T) {
			t.Setenv("STUDIO_INBOX_DRAFTER", tier)
			p := generate(t.Context(), h)
			t.Logf("[%s] reply=%q | evidence=%s", tier, p.Reply, p.Evidence)
			if p.Reply == "" {
				t.Fatalf("tier %s returned empty reply: %+v", tier, p)
			}
		})
	}
}
