// Author: xiaolicheng
package secondreview

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiao1icheng/persona-lark-studio/internal/accountpool"
	"github.com/xiao1icheng/persona-lark-studio/internal/config"
)

func initTempGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=tester", "GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=tester", "GIT_COMMITTER_EMAIL=tester@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	run("init")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "payment"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "payment", "wallet.go"), []byte("package payment\nfunc Deduct(a int) int { return a }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "init")
	return dir
}

func TestSecondReviewSkipsSTierAndTriggersLTierWithFailover(t *testing.T) {
	repo := initTempGitRepo(t)
	studioHome := t.TempDir()

	// 1. Small doc change -> S-tier -> zero LLM calls!
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# demo\nminor note\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	called := 0
	sRep, err := Run(context.Background(), Options{
		RepoDir:    repo,
		StudioHome: studioHome,
		PoolCfg:    config.CodexPoolConfig{AutoDiscover: false},
		ChunkRunner: func(_ context.Context, _, _, _ string) (string, error) {
			called++
			return `{"summary":"ok","findings":[]}`, nil
		},
	})
	if err != nil {
		t.Fatalf("S-tier review failed: %v", err)
	}
	if !sRep.SkippedByTier || sRep.Verdict != "pass" || called != 0 {
		t.Fatalf("expected S-tier skip with 0 LLM calls, got %+v called=%d", sRep, called)
	}

	// 2. High-risk payment/wallet.go change -> L-tier -> Codex fails with 429, auto-fails over to agy!
	if err := os.WriteFile(filepath.Join(repo, "payment", "wallet.go"), []byte("package payment\nfunc Deduct(a int) int { return a - 100 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var triedProviders []string
	lRep, err := Run(context.Background(), Options{
		RepoDir:    repo,
		StudioHome: studioHome,
		Provider:   "auto",
		PoolCfg:    config.CodexPoolConfig{AutoDiscover: false},
		ChunkRunner: func(_ context.Context, prov, _, prompt string) (string, error) {
			triedProviders = append(triedProviders, prov)
			if prov == "codex" {
				return "", errors.New("HTTP 429 rate limit exceeded")
			}
			if !strings.Contains(prompt, "wallet.go") {
				t.Errorf("expected wallet.go diff in prompt")
			}
			return `{"summary":"发现余额扣减缺少负数校验","findings":[{"severity":"P1","file":"payment/wallet.go","line":2,"title":"扣减未校验余额下限","evidence":"a - 100","suggestion":"校验 a >= 100"}]}`, nil
		},
	})
	if err != nil {
		t.Fatalf("L-tier review failed: %v", err)
	}
	if lRep.SkippedByTier || lRep.ProviderUsed != "agy" || !lRep.FallbackUsed {
		t.Fatalf("expected failover to agy, got %+v", lRep)
	}
	if lRep.Verdict != "request_changes" || len(lRep.Findings) != 1 || lRep.Findings[0].Severity != "P1" {
		t.Fatalf("expected request_changes with 1 P1 finding, got %+v", lRep)
	}
	if len(triedProviders) != 2 || triedProviders[0] != "codex" || triedProviders[1] != "agy" {
		t.Fatalf("unexpected provider chain: %v", triedProviders)
	}
}

func TestSplitDiffExcludesSecretsAndChunksLargeDiff(t *testing.T) {
	raw := strings.Join([]string{
		"diff --git a/secrets/config.json b/secrets/config.json\n+secret_token=abc",
		"diff --git a/pkg/a.go b/pkg/a.go\n+" + strings.Repeat("x", 100),
		"diff --git a/pkg/b.go b/pkg/b.go\n+" + strings.Repeat("y", 100),
	}, "\n")
	secs := SplitDiffSections(raw)
	if len(secs) != 2 {
		t.Fatalf("expected secrets/config.json excluded leaving 2 sections, got %d", len(secs))
	}
	chunks := ChunkSections(secs, 150)
	if len(chunks) != 2 {
		t.Fatalf("expected 2 chunks with limit 150, got %d", len(chunks))
	}
	// Adversarial UTF-8 check: huge single Chinese line must never produce invalid UTF-8 splits.
	hugeZH := "diff --git a/pkg/zh.go b/pkg/zh.go\n+" + strings.Repeat("资金余额对账守卫", 40)
	zhChunks := ChunkSections([]string{hugeZH}, 100)
	if len(zhChunks) < 3 {
		t.Fatalf("expected multiple chunks for huge Chinese diff, got %d", len(zhChunks))
	}
	for i, c := range zhChunks {
		if strings.ContainsRune(c, '\uFFFD') {
			t.Fatalf("chunk %d contains corrupted UTF-8 rune", i)
		}
	}
}

func TestSecondReviewSurfacesTruncationWarningAndFileManifest(t *testing.T) {
	repo := initTempGitRepo(t)
	studioHome := t.TempDir()

	// Create a >240KB diff in payment/wallet.go so MaxTotalDiff truncation triggers.
	bigBody := "package payment\n// " + strings.Repeat("A", MaxTotalDiff+8192) + "\nfunc Deduct(a int) int { return a - 1 }\n"
	if err := os.WriteFile(filepath.Join(repo, "payment", "wallet.go"), []byte(bigBody), 0o644); err != nil {
		t.Fatal(err)
	}
	var gotPrompt string
	rep, err := Run(context.Background(), Options{
		RepoDir:    repo,
		StudioHome: studioHome,
		Provider:   "agy",
		PoolCfg:    config.CodexPoolConfig{AutoDiscover: false},
		ChunkRunner: func(_ context.Context, _, _, prompt string) (string, error) {
			if gotPrompt == "" {
				gotPrompt = prompt
			}
			return `{"summary":"已审前缀无明显阻断问题","findings":[]}`, nil
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !rep.Truncated || rep.OmittedBytes <= 0 {
		t.Fatalf("expected Truncated=true with OmittedBytes>0, got %+v", rep)
	}
	if !strings.Contains(rep.Summary, "已截断") || !strings.Contains(rep.Summary, "尾部变更未审查") {
		t.Fatalf("expected explicit truncation warning in Summary, got %q", rep.Summary)
	}
	if !strings.Contains(gotPrompt, "[本次变更文件全览]") || !strings.Contains(gotPrompt, "payment/wallet.go") {
		t.Fatalf("expected global changed-file manifest in chunk prompt")
	}

	// UTF-8 rune-boundary safety when MaxTotalDiff lands mid-Chinese-rune.
	zhRaw := "diff --git a/pkg/zh.go b/pkg/zh.go\n+" + strings.Repeat("资", MaxTotalDiff/3+50)
	secs, trunc, omitted := SplitDiffSectionsWithMeta(zhRaw)
	if !trunc || omitted <= 0 || len(secs) != 1 {
		t.Fatalf("expected truncated UTF-8 diff, got trunc=%v omitted=%d secs=%d", trunc, omitted, len(secs))
	}
	if strings.ContainsRune(secs[0], '\uFFFD') {
		t.Fatalf("UTF-8 truncation produced corrupted replacement rune")
	}
}

func TestSecondReviewPureClaudeRealCLIRunnerAndAutoFailover(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	repo := initTempGitRepo(t)
	studioHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "payment", "wallet.go"), []byte("package payment\nfunc Deduct(a int) int { return a - 999 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Auto failover chain reaches claude when codex and agy fail.
	var tried []string
	rep, err := Run(context.Background(), Options{
		RepoDir:    repo,
		StudioHome: studioHome,
		Provider:   "auto",
		PoolCfg:    config.CodexPoolConfig{AutoDiscover: false},
		ChunkRunner: func(_ context.Context, prov, _, _ string) (string, error) {
			tried = append(tried, prov)
			if prov == "codex" || prov == "agy" {
				return "", errors.New("cli unavailable")
			}
			return `{"summary":"Claude 独立二审发现风险","findings":[{"severity":"P0","file":"payment/wallet.go","line":2,"title":"无下限扣减","evidence":"a - 999","suggestion":"检查余额足够"}]}`, nil
		},
	})
	if err != nil {
		t.Fatalf("auto failover to claude failed: %v", err)
	}
	if rep.ProviderUsed != "claude" || !rep.FallbackUsed || rep.Verdict != "request_changes" {
		t.Fatalf("unexpected claude auto failover report: %+v", rep)
	}
	if strings.Join(tried, ",") != "codex,agy,claude" {
		t.Fatalf("unexpected provider chain: %v", tried)
	}

	// 2. Real defaultCLIChunkRunner with fake claude binary in pure-Claude PATH (no codex/agy/codebuddy).
	binDir := t.TempDir()
	outDir := t.TempDir()
	claudeScript := `#!/bin/sh
printf '%s\n' "$@" > "$REVIEW_OUT/args"
cat > "$REVIEW_OUT/stdin"
printf '%s' "$CLAUDE_HOOK_JUDGE_MODE" > "$REVIEW_OUT/hook"
printf '{"summary":"Claude 只读复审通过","findings":[]}\n'
`
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(claudeScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":/usr/bin:/bin")
	t.Setenv("REVIEW_OUT", outDir)

	realRep, err := Run(context.Background(), Options{
		RepoDir:    repo,
		StudioHome: studioHome,
		Provider:   "claude",
		PoolCfg:    config.CodexPoolConfig{AutoDiscover: false},
	})
	if err != nil {
		t.Fatalf("real claude second-review failed: %v", err)
	}
	if realRep.ProviderUsed != "claude" || realRep.Verdict != "pass" || realRep.ChunksReviewed != 1 {
		t.Fatalf("unexpected real claude review report: %+v", realRep)
	}
	argsBytes, _ := os.ReadFile(filepath.Join(outDir, "args"))
	argsStr := string(argsBytes)
	for _, want := range []string{"-p", "--tools", "--strict-mcp-config", "--no-session-persistence", "--output-format", "text"} {
		if !strings.Contains(argsStr, want) {
			t.Fatalf("claude review missing flag %q in %q", want, argsStr)
		}
	}
	stdinBytes, _ := os.ReadFile(filepath.Join(outDir, "stdin"))
	if !strings.Contains(string(stdinBytes), "wallet.go") {
		t.Fatalf("expected wallet.go diff on claude stdin")
	}
	hookBytes, _ := os.ReadFile(filepath.Join(outDir, "hook"))
	if strings.TrimSpace(string(hookBytes)) != "true" {
		t.Fatalf("expected CLAUDE_HOOK_JUDGE_MODE=true, got %q", string(hookBytes))
	}
}

func TestSecondReviewMultiAccountRotationAcrossClaudeAndGLM(t *testing.T) {
	repo := initTempGitRepo(t)
	fakeHome := t.TempDir()
	studioHome := filepath.Join(fakeHome, ".persona-lark-studio")
	if err := os.WriteFile(filepath.Join(repo, "payment", "wallet.go"), []byte("package payment\nfunc Deduct(a int) int { return a - 999 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{".claude", ".claude-b2"} {
		d := filepath.Join(fakeHome, sub)
		_ = os.MkdirAll(d, 0o700)
		_ = os.WriteFile(filepath.Join(d, "settings.json"), []byte(`{}`), 0o600)
	}
	_ = os.MkdirAll(filepath.Join(studioHome, "accounts", "glm"), 0o700)
	_ = os.WriteFile(filepath.Join(studioHome, "accounts", "glm", "g1.json"), []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://open.bigmodel.cn/api/anthropic","ANTHROPIC_AUTH_TOKEN":"tok1"}}`), 0o600)
	_ = os.WriteFile(filepath.Join(studioHome, "accounts", "glm", "g2.json"), []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://open.bigmodel.cn/api/anthropic","ANTHROPIC_AUTH_TOKEN":"tok2"}}`), 0o600)

	poolsCfg := *config.DefaultAccountPools()
	repC, err := Run(t.Context(), Options{
		RepoDir:    repo,
		StudioHome: studioHome,
		UserHome:   fakeHome,
		Provider:   "claude",
		PoolsCfg:   &poolsCfg,
		AccountChunkRunner: func(_ context.Context, _ string, acc accountpool.AccountState, _ string) (string, error) {
			if acc.ID == "claude-primary" {
				return "", errors.New("429 rate_limit_error")
			}
			return `{"summary":"Claude 备号二审通过","findings":[]}`, nil
		},
	})
	if err != nil || repC.ProviderUsed != "claude" || repC.AccountUsed != "claude-b2" || !repC.FallbackUsed {
		t.Fatalf("expected claude backup rotation in secondreview, got rep=%+v err=%v", repC, err)
	}

	repG, err := Run(t.Context(), Options{
		RepoDir:    repo,
		StudioHome: studioHome,
		UserHome:   fakeHome,
		Provider:   "glm",
		PoolsCfg:   &poolsCfg,
		AccountChunkRunner: func(_ context.Context, _ string, acc accountpool.AccountState, _ string) (string, error) {
			if acc.ID == "glm-g1" {
				return "", errors.New(`{"code":"1113","message":"余额不足"}`)
			}
			return `{"summary":"GLM 备号二审通过","findings":[]}`, nil
		},
	})
	if err != nil || repG.ProviderUsed != "glm" || repG.AccountUsed != "glm-g2" || !repG.FallbackUsed {
		t.Fatalf("expected glm backup rotation in secondreview, got rep=%+v err=%v", repG, err)
	}
}
