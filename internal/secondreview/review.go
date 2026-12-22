// Author: xiaolicheng
package secondreview

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xiao1icheng/persona-lark-studio/internal/accountpool"
	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/difftier"
	"github.com/xiao1icheng/persona-lark-studio/internal/prompts"
	"github.com/xiao1icheng/persona-lark-studio/internal/redact"
	"github.com/xiao1icheng/persona-lark-studio/internal/secrets"
)

const (
	MaxChunkChars = 18000
	MaxTotalDiff  = 240000
)

const reviewPromptPrefix = prompts.SecondReviewPromptPrefix

const agyReadOnlySettings = `{"permissions":{"deny":["read_file(*)","write_file(*)","command(*)","read_url(*)","execute_url(*)","download_url(*)","mcp(*)"]}}`

var (
	excludedPathRe = regexp.MustCompile(`(?i)(?:^|/)(?:secrets|node_modules|dist|vendor|\.git)/|(?:^|/)(?:config\.json|package-lock\.json|pnpm-lock\.yaml|yarn\.lock|go\.sum)$|\.(?:key|pem|p12|pfx|gguf|png|jpg|jpeg|gif|pdf|zip|dmg|exe|bin)$`)
	validRefRe     = regexp.MustCompile(`^[A-Za-z0-9._/@~^{}-]{1,128}$`)
)

// Finding is one structured review finding from an independent model.
type Finding struct {
	Severity   string `json:"severity"` // P0 | P1 | P2 | nit
	File       string `json:"file"`
	Line       int    `json:"line,omitempty"`
	Title      string `json:"title"`
	Evidence   string `json:"evidence"`
	Suggestion string `json:"suggestion"`
}

// Options configures a standalone read-only cross-model review run.
type Options struct {
	RepoDir    string
	BaseRef    string
	HeadRef    string
	Provider   string // auto | codex | agy | gemini | claude | glm | codebuddy
	Force      bool   // force review even on S-tier diffs
	StudioHome string
	UserHome   string
	PoolCfg    config.CodexPoolConfig
	PoolsCfg   *config.AccountPoolsConfig
	Vault      *secrets.Vault
	// Optional injections for deterministic unit/adversarial tests.
	ChunkRunner        func(ctx context.Context, provider, accountRef, prompt string) (string, error)
	AccountChunkRunner func(ctx context.Context, provider string, acc accountpool.AccountState, prompt string) (string, error)
}

// Report summarizes the S/M/L gate decision and aggregated cross-model review findings.
type Report struct {
	Repo           string          `json:"repo"`
	BaseRef        string          `json:"base_ref,omitempty"`
	HeadRef        string          `json:"head_ref,omitempty"`
	DiffReport     difftier.Report `json:"diff_report"`
	SkippedByTier  bool            `json:"skipped_by_tier"`
	ProviderUsed   string          `json:"provider_used"`
	AccountUsed    string          `json:"account_used,omitempty"`
	FallbackUsed   bool            `json:"fallback_used"`
	ChunksReviewed int             `json:"chunks_reviewed"`
	Truncated      bool            `json:"truncated,omitempty"`
	OmittedBytes   int             `json:"omitted_bytes,omitempty"`
	Verdict        string          `json:"verdict"` // pass | request_changes | error
	Summary        string          `json:"summary"`
	Findings       []Finding       `json:"findings"`
	DurationMS     int64           `json:"duration_ms"`
}

// IsExcludedPath filters out secrets, lockfiles, and binary assets from LLM diff payloads.
func IsExcludedPath(relPath string) bool {
	norm := filepath.ToSlash(strings.TrimSpace(relPath))
	if norm == "" || strings.HasPrefix(norm, "../") {
		return true
	}
	return excludedPathRe.MatchString(norm)
}

// SplitDiffSections splits a unified git diff into per-file sections, filtering excluded paths and redacting secrets.
func SplitDiffSections(rawDiff string) []string {
	sections, _, _ := SplitDiffSectionsWithMeta(rawDiff)
	return sections
}

// SplitDiffSectionsWithMeta splits a unified git diff into per-file sections while reporting
// whether the diff exceeded MaxTotalDiff so callers never silently skip unreviewed tail files.
func SplitDiffSectionsWithMeta(rawDiff string) (sections []string, truncated bool, omittedBytes int) {
	if strings.TrimSpace(rawDiff) == "" {
		return nil, false, 0
	}
	if len(rawDiff) > MaxTotalDiff {
		truncated = true
		cut := MaxTotalDiff
		for cut > 0 && !utf8.RuneStart(rawDiff[cut]) {
			cut--
		}
		omittedBytes = len(rawDiff) - cut
		rawDiff = rawDiff[:cut]
	}
	parts := strings.Split(rawDiff, "\ndiff --git ")
	for i, part := range parts {
		sec := part
		if i > 0 {
			sec = "diff --git " + part
		}
		if !strings.HasPrefix(sec, "diff --git ") {
			continue
		}
		firstLine, _, _ := strings.Cut(sec, "\n")
		fields := strings.Fields(firstLine)
		relPath := ""
		if len(fields) >= 4 {
			relPath = strings.TrimPrefix(fields[3], "b/")
		}
		if IsExcludedPath(relPath) {
			continue
		}
		sections = append(sections, redact.Text(sec))
	}
	return sections, truncated, omittedBytes
}

func buildDiffFileManifest(sections []string) string {
	var files []string
	for _, sec := range sections {
		firstLine, _, _ := strings.Cut(sec, "\n")
		fields := strings.Fields(firstLine)
		if len(fields) >= 4 {
			files = append(files, strings.TrimPrefix(fields[3], "b/"))
		}
	}
	if len(files) == 0 {
		return ""
	}
	if len(files) > 30 {
		return strings.Join(files[:30], ", ") + fmt.Sprintf(" ...（共 %d 文件）", len(files))
	}
	return strings.Join(files, ", ")
}

// ChunkSections packs file diff sections into bounded UTF-8/line-safe chunks without losing sections.
func ChunkSections(sections []string, limit int) []string {
	if limit <= 0 {
		limit = MaxChunkChars
	}
	var chunks []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			chunks = append(chunks, cur.String())
			cur.Reset()
		}
	}
	for _, sec := range sections {
		if len(sec) > limit {
			flush()
			for _, line := range strings.Split(sec, "\n") {
				if len(line)+1 > limit {
					flush()
					runes := []rune(line)
					var lineBuf strings.Builder
					for _, r := range runes {
						if lineBuf.Len()+4 > limit {
							chunks = append(chunks, lineBuf.String())
							lineBuf.Reset()
						}
						lineBuf.WriteRune(r)
					}
					if lineBuf.Len() > 0 {
						chunks = append(chunks, lineBuf.String())
					}
					continue
				}
				if cur.Len()+len(line)+1 > limit {
					flush()
				}
				if cur.Len() > 0 {
					cur.WriteByte('\n')
				}
				cur.WriteString(line)
			}
			flush()
			continue
		}
		if cur.Len()+len(sec)+2 > limit {
			flush()
		}
		if cur.Len() > 0 {
			cur.WriteString("\n\n")
		}
		cur.WriteString(sec)
	}
	flush()
	return chunks
}

type rawReviewPayload struct {
	Summary  string    `json:"summary"`
	Findings []Finding `json:"findings"`
}

// ParseReviewJSON extracts structured findings from raw model output (tolerating surrounding markdown fences).
func ParseReviewJSON(text string) (rawReviewPayload, error) {
	start := strings.Index(text, "{")
	end := strings.LastIndex(text, "}")
	if start < 0 || end <= start {
		return rawReviewPayload{}, errors.New("model output missing JSON object")
	}
	var out rawReviewPayload
	if err := json.Unmarshal([]byte(text[start:end+1]), &out); err != nil {
		return rawReviewPayload{}, err
	}
	for i := range out.Findings {
		sev := strings.ToUpper(strings.TrimSpace(out.Findings[i].Severity))
		switch sev {
		case "P0", "CRITICAL", "HIGH":
			out.Findings[i].Severity = "P0"
		case "P1", "MEDIUM":
			out.Findings[i].Severity = "P1"
		case "P2", "LOW":
			out.Findings[i].Severity = "P2"
		default:
			out.Findings[i].Severity = "nit"
		}
	}
	return out, nil
}

// CollectGitDiff reads unified git diff for repoDir (read-only).
func CollectGitDiff(ctx context.Context, repoDir, baseRef, headRef string) (string, error) {
	absRepo, err := filepath.Abs(strings.TrimSpace(repoDir))
	if err != nil {
		return "", err
	}
	var rangeArgs []string
	if strings.TrimSpace(baseRef) != "" {
		if !validRefRe.MatchString(baseRef) || strings.HasPrefix(baseRef, "-") {
			return "", fmt.Errorf("非法的 base ref：%q", baseRef)
		}
		if strings.TrimSpace(headRef) != "" {
			if !validRefRe.MatchString(headRef) || strings.HasPrefix(headRef, "-") {
				return "", fmt.Errorf("非法的 head ref：%q", headRef)
			}
			rangeArgs = []string{baseRef + "..." + headRef}
		} else {
			rangeArgs = []string{baseRef}
		}
	}
	args := append([]string{"-C", absRepo, "diff", "--unified=3", "--no-color"}, rangeArgs...)
	out, err := exec.CommandContext(ctx, "git", args...).Output()
	if err != nil {
		return "", fmt.Errorf("git diff 失败：%v", err)
	}
	return string(out), nil
}

// Run executes standalone S/M/L-gated cross-model read-only code review (zero Persona Hub dependency).
func Run(ctx context.Context, opts Options) (Report, error) {
	started := time.Now()
	repo := strings.TrimSpace(opts.RepoDir)
	if repo == "" {
		repo = "."
	}
	diffRep, err := difftier.ClassifyGitRepo(ctx, repo, opts.BaseRef, opts.HeadRef)
	if err != nil {
		return Report{Repo: repo, Verdict: "error", Summary: err.Error()}, err
	}
	rep := Report{
		Repo:       repo,
		BaseRef:    opts.BaseRef,
		HeadRef:    opts.HeadRef,
		DiffReport: diffRep,
		Findings:   []Finding{},
	}

	if diffRep.FilesChanged == 0 {
		rep.SkippedByTier = true
		rep.Verdict = "pass"
		rep.Summary = "工作区无代码改动，无需二审。"
		rep.DurationMS = time.Since(started).Milliseconds()
		return rep, nil
	}
	if diffRep.Tier == difftier.TierS && !opts.Force {
		rep.SkippedByTier = true
		rep.Verdict = "pass"
		rep.Summary = "S 级小改动，按零成本风险门禁跳过重型二审（加 --force 可强制审查）。"
		rep.DurationMS = time.Since(started).Milliseconds()
		return rep, nil
	}

	rawDiff, err := CollectGitDiff(ctx, repo, opts.BaseRef, opts.HeadRef)
	if err != nil {
		rep.Verdict = "error"
		rep.Summary = err.Error()
		return rep, err
	}
	sections, truncated, omittedBytes := SplitDiffSectionsWithMeta(rawDiff)
	rep.Truncated = truncated
	rep.OmittedBytes = omittedBytes
	if len(sections) == 0 {
		rep.SkippedByTier = true
		rep.Verdict = "pass"
		rep.Summary = "变更仅涉及排除文件（锁文件/二进制/配置），无须代码二审。"
		rep.DurationMS = time.Since(started).Milliseconds()
		return rep, nil
	}
	manifest := buildDiffFileManifest(sections)
	chunks := ChunkSections(sections, MaxChunkChars)

	execChunk := func(ctx context.Context, provider string, acc accountpool.AccountState, prompt string) (string, error) {
		switch {
		case opts.AccountChunkRunner != nil:
			return opts.AccountChunkRunner(ctx, provider, acc, prompt)
		case opts.ChunkRunner != nil:
			ref := acc.Home
			if ref == "" {
				ref = acc.SettingsFile
			}
			if ref == "" {
				ref = acc.SecretKey
			}
			return opts.ChunkRunner(ctx, provider, ref, prompt)
		default:
			return defaultCLIChunkRunner(ctx, provider, acc, opts.Vault, prompt)
		}
	}
	poolsCfg := accountpool.FromLegacyCodexConfig(opts.PoolCfg)
	if opts.PoolsCfg != nil {
		poolsCfg = *opts.PoolsCfg
	}
	var pool *accountpool.Pool
	if strings.TrimSpace(opts.UserHome) != "" {
		pool = accountpool.OpenWithUserHome(opts.StudioHome, opts.UserHome, poolsCfg)
	} else {
		pool = accountpool.Open(opts.StudioHome, poolsCfg)
	}
	providerOrder := resolveProviderChain(opts.Provider)

	seenFinding := map[string]bool{}
	var summaries []string
	var lastErr error

	for idx, chunk := range chunks {
		manifestLine := ""
		if manifest != "" {
			manifestLine = "[本次变更文件全览] " + manifest + "\n"
		}
		prompt := fmt.Sprintf("%s%s[分片 %d/%d · 风险等级 %s]\n```diff\n%s\n```\n",
			reviewPromptPrefix, manifestLine, idx+1, len(chunks), diffRep.Tier, chunk)
		parsed, provUsed, accUsed, fbUsed, runErr := reviewChunkWithFailover(ctx, prompt, providerOrder, pool, execChunk)
		if runErr != nil {
			lastErr = runErr
			continue
		}
		if rep.ProviderUsed == "" {
			rep.ProviderUsed = provUsed
			rep.AccountUsed = accUsed
		}
		if fbUsed {
			rep.FallbackUsed = true
		}
		rep.ChunksReviewed++
		if s := strings.TrimSpace(parsed.Summary); s != "" {
			summaries = append(summaries, s)
		}
		for _, f := range parsed.Findings {
			key := strings.ToLower(fmt.Sprintf("%s|%s|%d|%s", f.Severity, f.File, f.Line, strings.TrimSpace(f.Title)))
			if seenFinding[key] {
				continue
			}
			seenFinding[key] = true
			rep.Findings = append(rep.Findings, f)
		}
	}

	rep.DurationMS = time.Since(started).Milliseconds()
	if rep.ChunksReviewed == 0 {
		rep.Verdict = "error"
		if lastErr != nil {
			rep.Summary = "独立二审执行失败：" + redact.Text(lastErr.Error())
			return rep, lastErr
		}
		rep.Summary = "无可用二审引擎（Codex / AGY / Claude / CodeBuddy 均不可用）"
		return rep, errors.New(rep.Summary)
	}

	hasBlocking := false
	for _, f := range rep.Findings {
		if f.Severity == "P0" || f.Severity == "P1" {
			hasBlocking = true
			break
		}
	}
	if hasBlocking {
		rep.Verdict = "request_changes"
	} else {
		rep.Verdict = "pass"
	}
	if len(summaries) > 0 {
		rep.Summary = strings.Join(summaries, "；")
	} else if hasBlocking {
		rep.Summary = fmt.Sprintf("发现 %d 条问题（含阻断级 P0/P1），建议修复后复审。", len(rep.Findings))
	} else {
		rep.Summary = fmt.Sprintf("独立二审通过（审查 %d 个分片，%d 条建议）。", rep.ChunksReviewed, len(rep.Findings))
	}
	if rep.Truncated {
		omittedKB := (rep.OmittedBytes + 1023) / 1024
		rep.Summary = fmt.Sprintf("⚠️ Diff 超过 %dKB 已截断（约省略 %dKB，尾部变更未审查，建议拆分或人工补审）｜%s",
			MaxTotalDiff/1024, omittedKB, rep.Summary)
	}
	return rep, nil
}

func resolveProviderChain(requested string) []string {
	switch strings.ToLower(strings.TrimSpace(requested)) {
	case "codex":
		return []string{"codex"}
	case "agy", "gemini":
		return []string{"agy"}
	case "claude":
		return []string{"claude"}
	case "glm":
		return []string{"glm"}
	case "codebuddy":
		return []string{"codebuddy"}
	default:
		return []string{"codex", "agy", "claude", "glm", "codebuddy"}
	}
}

func reviewChunkWithFailover(
	ctx context.Context,
	prompt string,
	providers []string,
	pool *accountpool.Pool,
	runner func(ctx context.Context, provider string, acc accountpool.AccountState, prompt string) (string, error),
) (rawReviewPayload, string, string, bool, error) {
	var lastErr error
	for pIdx, prov := range providers {
		poolProv := config.NormalizePoolProvider(prov)
		if poolProv != "" {
			candidates := pool.SelectOrdered(poolProv, time.Now().UTC(), false)
			if len(candidates) == 0 {
				if prov == "glm" {
					lastErr = errors.New("no configured GLM account available")
					continue
				}
				raw, err := runner(ctx, prov, accountpool.AccountState{Provider: poolProv}, prompt)
				if err == nil {
					if parsed, perr := ParseReviewJSON(raw); perr == nil {
						return parsed, prov, "default", pIdx > 0, nil
					} else {
						lastErr = perr
					}
				} else {
					lastErr = err
				}
				continue
			}
			for aIdx, acc := range candidates {
				raw, err := runner(ctx, prov, acc, prompt)
				if err == nil {
					if parsed, perr := ParseReviewJSON(raw); perr == nil {
						_ = pool.RecordSuccess(poolProv, acc.ID, time.Now().UTC())
						return parsed, prov, acc.ID, pIdx > 0 || aIdx > 0, nil
					} else {
						lastErr = perr
						_, _, _ = pool.RecordFailure(poolProv, acc.ID, perr.Error(), time.Now().UTC())
					}
				} else {
					lastErr = err
					_, _, _ = pool.RecordFailure(poolProv, acc.ID, err.Error(), time.Now().UTC())
				}
			}
			continue
		}

		raw, err := runner(ctx, prov, accountpool.AccountState{Provider: prov}, prompt)
		if err != nil {
			lastErr = err
			continue
		}
		parsed, perr := ParseReviewJSON(raw)
		if perr != nil {
			lastErr = perr
			continue
		}
		return parsed, prov, "", pIdx > 0, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no review provider succeeded")
	}
	return rawReviewPayload{}, "", "", false, lastErr
}

func defaultCLIChunkRunner(ctx context.Context, provider string, acc accountpool.AccountState, vault *secrets.Vault, prompt string) (string, error) {
	tmpDir, err := os.MkdirTemp("", "persona-second-review-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpDir)

	runCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	switch provider {
	case "codex":
		bin := config.ResolveBinary("codex")
		if _, err := exec.LookPath(bin); err != nil {
			return "", fmt.Errorf("codex cli unavailable: %w", err)
		}
		cmd := exec.CommandContext(runCtx, bin, "exec",
			"--ignore-user-config", "--ephemeral", "--skip-git-repo-check",
			"--sandbox", "read-only",
			"-c", `approval_policy="never"`,
			"-c", `web_search="disabled"`,
			"-c", `features.shell_tool=false`,
			"--color", "never", "-")
		cmd.Dir = tmpDir
		env := append([]string{}, os.Environ()...)
		if strings.TrimSpace(acc.Home) != "" {
			env = accountpool.ReplaceEnv(env, "CODEX_HOME", strings.TrimSpace(acc.Home))
		}
		cmd.Env = env
		cmd.Stdin = strings.NewReader(prompt)
		var out, errBuf bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			combined := strings.TrimSpace(errBuf.String() + "\n" + out.String())
			return "", fmt.Errorf("codex review failed: %s (%v)", redact.Text(combined), err)
		}
		return out.String(), nil

	case "agy", "gemini":
		bin := config.ResolveBinary("agy")
		if _, err := exec.LookPath(bin); err != nil {
			return "", fmt.Errorf("agy cli unavailable: %w", err)
		}
		args := []string{
			"--no-server", "--sandbox", "--disable-slash-commands",
			"--settings", agyReadOnlySettings,
			"--print-timeout", "80s",
		}
		if strings.TrimSpace(acc.Model) != "" && !strings.HasPrefix(strings.TrimSpace(acc.Model), "-") {
			args = append(args, "--model", strings.TrimSpace(acc.Model))
		}
		args = append(args, "-p", prompt)
		cmd := exec.CommandContext(runCtx, bin, args...)
		cmd.Dir = tmpDir
		if strings.TrimSpace(acc.Home) != "" {
			cmd.Env = accountpool.ReplaceEnv(os.Environ(), "HOME", strings.TrimSpace(acc.Home))
		}
		var out, errBuf bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			combined := strings.TrimSpace(errBuf.String() + "\n" + out.String())
			return "", fmt.Errorf("agy review failed: %s (%v)", redact.Text(combined), err)
		}
		return out.String(), nil

	case "claude":
		bin := config.ResolveBinary("claude")
		if _, err := exec.LookPath(bin); err != nil {
			return "", fmt.Errorf("claude cli unavailable: %w", err)
		}
		args := []string{
			"-p",
			"--tools", "",
			"--strict-mcp-config",
			"--no-session-persistence",
			"--system-prompt", "You are a strict read-only code reviewer. Output ONLY the requested JSON object with summary and findings. Never invoke tools.",
			"--output-format", "text",
		}
		if strings.TrimSpace(acc.SettingsFile) != "" {
			args = append(args, "--settings", strings.TrimSpace(acc.SettingsFile), "--setting-sources", "")
		}
		if strings.TrimSpace(acc.Model) != "" && !strings.HasPrefix(strings.TrimSpace(acc.Model), "-") {
			args = append(args, "--model", strings.TrimSpace(acc.Model))
		}
		cmd := exec.CommandContext(runCtx, bin, args...)
		cmd.Dir = tmpDir
		env := accountpool.ReplaceEnv(os.Environ(), "CLAUDE_HOOK_JUDGE_MODE", "true")
		if strings.TrimSpace(acc.Home) != "" {
			env = accountpool.ReplaceEnv(env, "CLAUDE_CONFIG_DIR", strings.TrimSpace(acc.Home))
		}
		if strings.TrimSpace(acc.BaseURL) != "" {
			env = accountpool.ReplaceEnv(env, "ANTHROPIC_BASE_URL", strings.TrimSpace(acc.BaseURL))
		}
		if strings.TrimSpace(acc.SecretKey) != "" {
			apiKey, err := accountpool.ResolveVaultSecret(acc, vault)
			if err != nil {
				return "", err
			}
			env = accountpool.ReplaceEnv(env, "ANTHROPIC_API_KEY", apiKey)
		}
		cmd.Env = env
		cmd.Stdin = strings.NewReader(prompt)
		var out, errBuf bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			combined := strings.TrimSpace(errBuf.String() + "\n" + out.String())
			return "", fmt.Errorf("claude review failed: %s (%v)", redact.Text(combined), err)
		}
		return out.String(), nil

	case "glm":
		bin := config.ResolveBinary("claude")
		if _, err := exec.LookPath(bin); err != nil {
			return "", fmt.Errorf("claude cli unavailable for glm review: %w", err)
		}
		settingsPath, cleanup, err := accountpool.MaterializeGLMSettings(acc, vault)
		if err != nil {
			return "", fmt.Errorf("glm review account unavailable: %w", err)
		}
		defer cleanup()
		cmd := exec.CommandContext(runCtx, bin,
			"-p",
			"--settings", settingsPath,
			"--setting-sources", "",
			"--tools", "",
			"--strict-mcp-config",
			"--no-session-persistence",
			"--system-prompt", "You are a strict read-only code reviewer. Output ONLY the requested JSON object with summary and findings. Never invoke tools.",
			"--output-format", "text",
		)
		cmd.Dir = tmpDir
		cmd.Env = accountpool.ReplaceEnv(os.Environ(), "CLAUDE_HOOK_JUDGE_MODE", "true")
		cmd.Stdin = strings.NewReader(prompt)
		var out, errBuf bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			combined := strings.TrimSpace(errBuf.String() + "\n" + out.String())
			return "", fmt.Errorf("glm review failed: %s (%v)", redact.Text(combined), err)
		}
		return out.String(), nil

	case "codebuddy":
		bin := config.ResolveBinary("codebuddy")
		if _, err := exec.LookPath(bin); err != nil {
			return "", fmt.Errorf("codebuddy cli unavailable: %w", err)
		}
		cmd := exec.CommandContext(runCtx, bin, "-p", prompt)
		cmd.Dir = tmpDir
		var out, errBuf bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("codebuddy review failed: %s (%v)", redact.Text(errBuf.String()), err)
		}
		return out.String(), nil

	default:
		return "", fmt.Errorf("unsupported review provider: %s", provider)
	}
}
