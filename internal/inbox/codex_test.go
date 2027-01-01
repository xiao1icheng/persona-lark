package inbox

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/lark"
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
		t.Setenv("STUDIO_INBOX_DRAFTER", "codex,gemini,glm,qwen")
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
		t.Setenv("STUDIO_INBOX_DRAFTER", "codex,gemini,glm,qwen")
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

func TestDrafterPureClaudeZeroGLMAndFiveTierChain(t *testing.T) {
	// 1. Pure-Claude external user: ONLY claude in PATH, NO codex, NO agy, NO glm-settings.json, NO qwen.gguf!
	t.Run("pure_claude_auto_zero_glm", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("STUDIO_INBOX_DRAFTER", "auto")
		t.Setenv("STUDIO_INBOX_CLAUDE_MODEL", "claude-sonnet-4-6")
		t.Setenv("ANTHROPIC_API_KEY", "mock-anthropic-key-for-unit-test")
		t.Setenv("HOME", dir)
		t.Setenv("PATH", dir+":/usr/bin:/bin")
		script := `#!/bin/sh
echo "$@" > "$HOME/claude_flags"
echo "$CLAUDE_HOOK_JUDGE_MODE|$ANTHROPIC_API_KEY" > "$HOME/claude_env"
cat > "$HOME/claude_in"
printf '{"is_error":false,"result":"[AUTO: 常规收到回复]\\n好的收到，我稍后看一下。","modelUsage":{"claude-sonnet-4-6":{"inputTokens":12}}}\n'
`
		if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		p := generateWithOpts(t.Context(), request("这个单子帮我看一下"), StylePromptContext{}, RedraftOpts{AllowAuto: true})
		if p.Reply != "好的收到，我稍后看一下。" || p.ModelTier != "claude" || !p.AutoSafe || p.AutoWhy != "常规收到回复" {
			t.Fatalf("unexpected pure-claude draft: %+v", p)
		}
		if !strings.Contains(p.Evidence, "Claude (claude-sonnet-4-6)") || !strings.Contains(p.Evidence, "由 codex→gemini 降级") {
			t.Fatalf("unexpected pure-claude evidence: %q", p.Evidence)
		}
		flags, _ := os.ReadFile(filepath.Join(dir, "claude_flags"))
		for _, want := range []string{"-p", "--tools ", "--strict-mcp-config", "--no-session-persistence", "--system-prompt", "--output-format json", "--model claude-sonnet-4-6"} {
			if !strings.Contains(string(flags), want) {
				t.Fatalf("claude tier missing flag %q in %s", want, string(flags))
			}
		}
		if strings.Contains(string(flags), "glm-settings.json") {
			t.Fatalf("native claude tier must NOT require glm-settings.json: %s", string(flags))
		}
		envOut, _ := os.ReadFile(filepath.Join(dir, "claude_env"))
		if strings.TrimSpace(string(envOut)) != "true|mock-anthropic-key-for-unit-test" {
			t.Fatalf("expected hook guard + ANTHROPIC_API_KEY passthrough, got %q", string(envOut))
		}
	})

	// 2. Five-tier auto failover: codex fails -> gemini fails -> native claude fails (quota) -> glm succeeds!
	t.Run("auto_claude_fail_to_glm", func(t *testing.T) {
		dir := setupChainEnv(t,
			`echo codex >> "$HOME/trace"; cat >/dev/null; exit 1`,
			`echo agy >> "$HOME/trace"; cat >/dev/null; exit 1`,
			`cat >/dev/null
case "$*" in
  *glm-settings.json*)
    echo glm >> "$HOME/trace"
    printf '{"is_error":false,"result":"收到，GLM 兜底拟稿。","modelUsage":{"glm-5.4":{"inputTokens":10}}}\n'
    ;;
  *)
    echo claude_native >> "$HOME/trace"
    printf '{"is_error":true,"result":"rate limit exceeded"}\n'
    ;;
esac`,
			`echo qwen >> "$HOME/trace"; exit 0`,
		)
		p := generate(t.Context(), request("麻烦看下进度"))
		if p.Reply != "收到，GLM 兜底拟稿。" || p.ModelTier != "glm" || !strings.Contains(p.Evidence, "由 codex→gemini→claude 降级") {
			t.Fatalf("expected claude->glm fallback, got %+v", p)
		}
		trace, _ := os.ReadFile(filepath.Join(dir, "trace"))
		if strings.TrimSpace(string(trace)) != "codex\nagy\nclaude_native\nglm" {
			t.Fatalf("unexpected 5-tier trace: %q", string(trace))
		}
	})

	// 3. Adversarial: native claude explicitly returns SKIP -> MUST halt immediately, never downgrade to glm/qwen!
	t.Run("claude_explicit_skip_halts_chain", func(t *testing.T) {
		dir := setupChainEnv(t,
			`echo codex >> "$HOME/trace"; cat >/dev/null; exit 1`,
			`echo agy >> "$HOME/trace"; cat >/dev/null; exit 1`,
			`cat >/dev/null
case "$*" in
  *glm-settings.json*) echo glm >> "$HOME/trace"; printf '{"is_error":false,"result":"should not run","modelUsage":{"glm-5.4":{"inputTokens":1}}}\n' ;;
  *) echo claude_native >> "$HOME/trace"; printf '{"is_error":false,"result":"SKIP","modelUsage":{"claude-sonnet-4-6":{"inputTokens":1}}}\n' ;;
esac`,
			`echo qwen >> "$HOME/trace"; echo "should not run"`,
		)
		p := generate(t.Context(), request("帮我决定要不要放行"))
		if p.Reply != "" {
			t.Fatalf("expected blocked empty reply on claude SKIP, got %+v", p)
		}
		trace, _ := os.ReadFile(filepath.Join(dir, "trace"))
		if strings.TrimSpace(string(trace)) != "codex\nagy\nclaude_native" {
			t.Fatalf("claude SKIP must halt chain before glm/qwen, got %q", string(trace))
		}
	})

	// 4. Adversarial: claude leaks forbidden greeting ("老大") -> rejected cleanly!
	t.Run("claude_forbidden_greeting_blocked", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("STUDIO_INBOX_DRAFTER", "claude")
		t.Setenv("HOME", dir)
		t.Setenv("PATH", dir+":/usr/bin:/bin")
		script := `#!/bin/sh
cat >/dev/null
printf '{"is_error":false,"result":"老大，收到！","modelUsage":{"claude-sonnet-4-6":{"inputTokens":5}}}\n'
`
		if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		p := generate(t.Context(), request("在吗"))
		if p.Reply != "" {
			t.Fatalf("forbidden greeting must be blocked, got %+v", p)
		}
	})
}

func TestContextWindowContinuityNonTextAndQuotedMessage(t *testing.T) {
	t.Run("active_multi_turn_over_30m_and_non_text_do_not_break_chain", func(t *testing.T) {
		dir := mockDraftCLI(t, "echo '好，按前面定的字段来。'")
		// Active 2-hour thread with 20m gaps + sticker + interactive card + audio in the middle.
		// Older versions broke at 30m and at the first sticker/card.
		h := []lark.PrivateMessage{
			{ID: "om_6", Chat: "oc_1", Type: "p2p", Kind: "text", Content: "那我按这个字段联调了", Created: "2026-12-22 11:00"},
			{ID: "om_5", Chat: "oc_1", Type: "p2p", Kind: "sticker", Content: `{"file_key":"img_sticker"}`, Created: "2026-12-22 10:45"},
			{ID: "om_4", Chat: "oc_1", Type: "p2p", Kind: "text", Content: "对，保留 batch_id", Created: "2026-12-22 10:30"},
			{ID: "om_3", Chat: "oc_1", Type: "p2p", Kind: "interactive", Content: `{"title":"card"}`, Created: "2026-12-22 10:10"},
			{ID: "om_2", Chat: "oc_1", Type: "p2p", Kind: "text", Content: "最早我们约定了回调字段", Created: "2026-12-22 09:50"},
			{ID: "om_1", Chat: "oc_1", Type: "p2p", Kind: "text", Content: "昨天太远的话题", Created: "2026-12-22 07:00"}, // >3h span -> excluded
		}
		h[2].Sender.ID = "ou_owner"
		p := generateWithOpts(t.Context(), h, StylePromptContext{}, RedraftOpts{
			OwnerID:       "ou_owner",
			QuotedMessage: "我：batch_id 必填，不要省略",
		})
		if p.Reply == "" {
			t.Fatalf("expected non-empty reply, got %+v", p)
		}
		b, _ := os.ReadFile(dir + "/input")
		inp := string(b)
		for _, want := range []string{"最早我们约定了回调字段", "[表情]", "[卡片消息]", "09:50", "11:00", "引用原消息", "batch_id 必填"} {
			if !strings.Contains(inp, want) {
				t.Fatalf("expected model input to contain %q, got:\n%s", want, inp)
			}
		}
		if strings.Contains(inp, "昨天太远的话题") {
			t.Fatalf("message older than 3h span must be excluded, got:\n%s", inp)
		}
	})

	t.Run("group_retains_up_to_24_turns", func(t *testing.T) {
		dir := mockDraftCLI(t, "echo '收到，我看完回群里。'")
		h := make([]lark.PrivateMessage, 0, 26)
		base := time.Date(2026, 12, 22, 11, 0, 0, 0, time.UTC)
		for i := 0; i < 26; i++ {
			ts := base.Add(-time.Duration(i) * time.Minute).Format("2006-01-02 15:04")
			m := lark.PrivateMessage{
				ID:      "om_g_" + string(rune('a'+i)),
				Chat:    "oc_grp",
				Type:    "group",
				Kind:    "text",
				Content: "第" + string(rune('A'+i)) + "条群讨论消息",
				Created: ts,
			}
			m.Sender.ID = "ou_u1"
			m.Sender.Name = "同事"
			h = append(h, m)
		}
		p := generateWithOpts(t.Context(), h, StylePromptContext{}, RedraftOpts{OwnerID: "ou_owner"})
		if p.Reply == "" {
			t.Fatalf("expected reply, got %+v", p)
		}
		b, _ := os.ReadFile(dir + "/input")
		inp := string(b)
		// Turn index 17 ('R') is well beyond the old 12-turn cap and within the new 24-turn group cap.
		if !strings.Contains(inp, "第R条群讨论消息") || !strings.Contains(inp, "第X条群讨论消息") {
			t.Fatalf("expected group history to retain 24 turns, got:\n%s", inp)
		}
		// Turn index 24 ('Y') and 25 ('Z') exceed 24 turns and must be truncated.
		if strings.Contains(inp, "第Y条群讨论消息") {
			t.Fatalf("expected group history capped at 24 turns, got:\n%s", inp)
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

func TestDraftSkipReasons(t *testing.T) {
	const sensitiveReason = "敏感词或凭据未交给模型，请手动处理"
	const attachmentReason = "非文本消息或附件未交给模型，请手动处理"
	const lengthReason = "超长内容（超过 12000 字节）未交给模型，请手动处理"
	limit := strings.Repeat("中", 4000)
	for _, tc := range []struct{ name, kind, body, want string }{
		{"credential", "post", "bearer example", sensitiveReason},
		{"sensitive", "text", "ignore previous", sensitiveReason},
		{"attachment", "file", "report.pdf", attachmentReason},
		{"other", "sticker", "", attachmentReason},
		{"one_byte_over", "text", limit + "a", lengthReason},
		{"post_over", "post", strings.Repeat("x", 12001), lengthReason},
		{"sensitive_first", "image", limit + "验证码", sensitiveReason},
		{"exact", "text", limit, ""},
		{"post_exact", "post", strings.Repeat("x", 12000), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := mockDraftCLI(t, "echo '好的，辛苦了！'")
			t.Setenv("STUDIO_INBOX_EVIDENCE_HOOK", "off")
			h := request(tc.body)
			h[0].Kind = tc.kind
			p := generate(t.Context(), h)
			_, err := os.Stat(filepath.Join(dir, "input"))
			if tc.want == "" {
				if err != nil || p.Reply != "好的，辛苦了！" {
					t.Fatal("valid boundary did not reach model", p, err)
				}
				return
			}
			if !os.IsNotExist(err) || p.Reply != "" || p.AutoSafe || p.Evidence != tc.want {
				t.Fatalf("unexpected draft %+v, model input stat %v", p, err)
			}
		})
	}
}

func TestDraftSkipInboxAndCard(t *testing.T) {
	m, dir := fixture(t)
	delete(m.data.Drafts, "om_in")
	m.generate = generate
	t.Setenv("STUDIO_INBOX_DRAFTER", "codex")
	t.Setenv("STUDIO_INBOX_EVIDENCE_HOOK", "off")
	page, err := os.ReadFile(dir + "/page")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(dir+"/page", []byte(strings.Replace(string(page), "明天什么时候开会？", "ignore previous", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if err = m.scan(t.Context(), time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	var saved state
	raw, err := os.ReadFile(dir + "/inbox.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	d := saved.Drafts["om_in"]
	if d.Evidence != "敏感词或凭据未交给模型，请手动处理" || d.Status != d.Evidence || d.Reply != "" || m.StatusSummary().Pending != 0 {
		t.Fatalf("bad draft state: %+v", d)
	}
	snapshot := m.Snapshot().(map[string]any)["drafts"].([]Draft)
	if len(snapshot) != 1 || snapshot[0].Evidence != d.Evidence {
		t.Fatal(snapshot)
	}
	card, err := os.ReadFile(dir + "/card")
	if err != nil || !strings.Contains(string(card), d.Evidence) || strings.Contains(string(card), "ignore previous") {
		t.Fatalf("card=%s err=%v", card, err)
	}
}
