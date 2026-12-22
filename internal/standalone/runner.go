// Author: xiaolicheng
package standalone

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/codexpool"
	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/redact"
)

const agyReadOnlySettings = `{"permissions":{"deny":["write_file(*)","command(*)","execute_url(*)"]}}`

var writeIntentRe = regexp.MustCompile(`(?i)(修改|改一下|改配置|重构|实现|新增|开发|修复|修一下|提交|合入|合并|推送|删除|清理|写一个|写入|建表|执行\s*sql|执行|运行脚本|跑一下脚本|跑脚本|重启|停止服务|启动服务|部署|发布|发消息|发送|群发|通知|更新|回滚|迁移|扩容|解锁|审批通过|关单|建单|创建|\b(fix|implement|refactor|modify|edit|write|create|delete|commit|push|merge|deploy|restart|stop|send|update|migrate|rollback|exec|apply|patch|bump|unlock)\b)`)

// HasWriteIntent detects whether a prompt likely asks for workspace modifications
// rather than read-only inspection, summarization, or Q&A.
func HasWriteIntent(prompt string) bool {
	return writeIntentRe.MatchString(strings.TrimSpace(prompt))
}

// RunRequest describes one standalone CLI task execution (zero Persona Hub dependency).
type RunRequest struct {
	Prompt    string
	CWD       string
	ReadOnly  bool
	Providers []string
	Timeout   time.Duration
}

// RunResult summarizes a completed standalone CLI execution.
type RunResult struct {
	ProviderUsed string `json:"provider_used"`
	AccountUsed  string `json:"account_used,omitempty"`
	FallbackUsed bool   `json:"fallback_used"`
	Output       string `json:"output"`
	DurationMS   int64  `json:"duration_ms"`
}

// ProviderStatus reports local CLI availability for standalone execution.
type ProviderStatus struct {
	ID        string `json:"id"`
	Installed bool   `json:"installed"`
	Path      string `json:"path,omitempty"`
}

// ExecFunc allows deterministic testing without invoking external LLM CLIs.
type ExecFunc func(ctx context.Context, provider, codexHome string, req RunRequest, onChunk func(string)) (string, error)

// Runner executes tasks directly via local CLIs (Codex multi-account pool -> AGY -> Claude -> CodeBuddy)
// with zero Persona Hub dependency, keeping memory footprint around ~30MB.
type Runner struct {
	StudioHome string
	UserHome   string
	PoolCfg    config.CodexPoolConfig
	ExecFn     ExecFunc
}

// New creates a standalone lightweight runner bound to studioHome's Codex multi-account pool.
func New(studioHome string, poolCfg config.CodexPoolConfig) *Runner {
	uh, _ := os.UserHomeDir()
	return &Runner{
		StudioHome: studioHome,
		UserHome:   uh,
		PoolCfg:    poolCfg,
	}
}

// ProbeProviders checks which standalone execution CLIs are installed on this host.
func ProbeProviders() []ProviderStatus {
	ids := []string{"codex", "agy", "claude", "codebuddy"}
	out := make([]ProviderStatus, 0, len(ids))
	for _, id := range ids {
		resolved := config.ResolveBinary(id)
		p, err := exec.LookPath(resolved)
		out = append(out, ProviderStatus{
			ID:        id,
			Installed: err == nil && p != "",
			Path:      p,
		})
	}
	return out
}

// IsAPIError identifies provider errors returned as plain assistant output, even on exit code zero.
func IsAPIError(text string) bool {
	// The live agy stream uses a warning icon before its transcript becomes "API Error:".
	msg := strings.TrimSpace(strings.TrimLeft(strings.ToLower(strings.TrimSpace(text)), "⚠️"))
	return strings.HasPrefix(msg, "api error:") || strings.HasPrefix(msg, "individual quota reached.") ||
		msg == "individual quota reached" || strings.HasPrefix(msg, "resource_exhausted: individual quota reached")
}

// Run executes req across the configured provider chain with multi-account Codex rotation and live streaming chunks.
func (r *Runner) Run(ctx context.Context, req RunRequest, onChunk func(string), onStep func(string)) (RunResult, error) {
	started := time.Now()
	if strings.TrimSpace(req.Prompt) == "" {
		return RunResult{}, errors.New("empty standalone prompt")
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	providers := req.Providers
	if len(providers) == 0 {
		providers = []string{"codex", "agy", "claude", "codebuddy"}
	}
	runCLI := r.ExecFn
	if runCLI == nil {
		runCLI = defaultExecCLI
	}
	execFn := func(provider, home string) (string, error) {
		out, err := runCLI(runCtx, provider, home, req, onChunk)
		if err == nil && IsAPIError(out) {
			return "", errors.New(redact.Text(out))
		}
		return out, err
	}

	pool := codexpool.OpenWithUserHome(r.StudioHome, r.UserHome, r.PoolCfg)
	var lastErr error

	for pIdx, rawProv := range providers {
		if runCtx.Err() != nil {
			return RunResult{}, runCtx.Err()
		}
		prov := strings.ToLower(strings.TrimSpace(rawProv))
		if prov == "" {
			continue
		}

		if prov == "codex" {
			candidates := pool.SelectOrdered(time.Now().UTC(), false)
			if len(candidates) == 0 {
				if onStep != nil {
					onStep("独立轻量引擎运行中：codex (default)")
				}
				out, err := execFn("codex", "")
				if err == nil && strings.TrimSpace(out) != "" {
					return RunResult{
						ProviderUsed: "codex",
						AccountUsed:  "default",
						FallbackUsed: pIdx > 0,
						Output:       redact.Text(strings.TrimSpace(out)),
						DurationMS:   time.Since(started).Milliseconds(),
					}, nil
				}
				if err != nil {
					lastErr = err
				}
				continue
			}
			for aIdx, acc := range candidates {
				if runCtx.Err() != nil {
					return RunResult{}, runCtx.Err()
				}
				if onStep != nil {
					onStep(fmt.Sprintf("独立轻量引擎运行中：codex / %s", acc.ID))
				}
				out, err := execFn("codex", acc.Home)
				if err == nil && strings.TrimSpace(out) != "" {
					_ = pool.RecordSuccess(acc.ID, time.Now().UTC())
					return RunResult{
						ProviderUsed: "codex",
						AccountUsed:  acc.ID,
						FallbackUsed: pIdx > 0 || aIdx > 0,
						Output:       redact.Text(strings.TrimSpace(out)),
						DurationMS:   time.Since(started).Milliseconds(),
					}, nil
				}
				if err == nil {
					err = errors.New("codex returned empty output")
				}
				lastErr = err
				_, _, _ = pool.RecordFailure(acc.ID, err.Error(), time.Now().UTC())
			}
			continue
		}

		if onStep != nil {
			onStep("独立轻量引擎运行中：" + prov)
		}
		out, err := execFn(prov, "")
		if err == nil && strings.TrimSpace(out) != "" {
			return RunResult{
				ProviderUsed: prov,
				FallbackUsed: pIdx > 0,
				Output:       redact.Text(strings.TrimSpace(out)),
				DurationMS:   time.Since(started).Milliseconds(),
			}, nil
		}
		if err != nil {
			lastErr = err
		}
	}

	if lastErr == nil {
		lastErr = errors.New("独立轻量引擎全部候选 CLI 不可用")
	}
	return RunResult{DurationMS: time.Since(started).Milliseconds()}, fmt.Errorf("standalone execution failed: %s", redact.Text(lastErr.Error()))
}

func defaultExecCLI(ctx context.Context, provider, codexHome string, req RunRequest, onChunk func(string)) (string, error) {
	cwd := strings.TrimSpace(req.CWD)
	if cwd != "" {
		cwd = config.ExpandHome(cwd)
		if fi, err := os.Stat(cwd); err != nil || !fi.IsDir() {
			cwd = ""
		}
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	var cmd *exec.Cmd
	switch provider {
	case "codex":
		bin := config.ResolveBinary("codex")
		if _, err := exec.LookPath(bin); err != nil {
			return "", fmt.Errorf("codex unavailable: %w", err)
		}
		sandbox := "workspace-write"
		args := []string{"exec", "--ephemeral", "--skip-git-repo-check", "--color", "never"}
		if req.ReadOnly {
			sandbox = "read-only"
			args = append(args, "-c", `web_search="disabled"`)
		}
		args = append(args, "--sandbox", sandbox, "-c", `approval_policy="never"`, "-")
		cmd = exec.CommandContext(ctx, bin, args...)
		cmd.Stdin = strings.NewReader(req.Prompt)
		env := append([]string{}, os.Environ()...)
		if strings.TrimSpace(codexHome) != "" {
			env = append(env, "CODEX_HOME="+codexHome)
		}
		cmd.Env = env

	case "agy":
		bin := config.ResolveBinary("agy")
		if _, err := exec.LookPath(bin); err != nil {
			return "", fmt.Errorf("agy unavailable: %w", err)
		}
		args := []string{"--no-server", "--disable-slash-commands", "--print-timeout", "300s"}
		if req.ReadOnly {
			args = append(args, "--sandbox", "--settings", agyReadOnlySettings)
		}
		args = append(args, "-p", req.Prompt)
		cmd = exec.CommandContext(ctx, bin, args...)

	case "claude":
		bin := config.ResolveBinary("claude")
		if _, err := exec.LookPath(bin); err != nil {
			return "", fmt.Errorf("claude unavailable: %w", err)
		}
		args := []string{"-p", "--no-session-persistence"}
		if req.ReadOnly {
			args = append(args, "--permission-mode", "plan")
		} else {
			args = append(args, "--permission-mode", "bypassPermissions")
		}
		cmd = exec.CommandContext(ctx, bin, args...)
		cmd.Stdin = strings.NewReader(req.Prompt)
		cmd.Env = append(append([]string{}, os.Environ()...), "CLAUDE_HOOK_JUDGE_MODE=true")

	case "codebuddy":
		bin := config.ResolveBinary("codebuddy")
		if _, err := exec.LookPath(bin); err != nil {
			return "", fmt.Errorf("codebuddy unavailable: %w", err)
		}
		cmd = exec.CommandContext(ctx, bin, "-p", req.Prompt)

	default:
		return "", fmt.Errorf("unsupported standalone provider %q", provider)
	}

	cmd.Dir = cwd
	configureCmd(cmd)
	cmd.Cancel = func() error {
		killProcessTree(cmd)
		return nil
	}
	cmd.WaitDelay = 3 * time.Second

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf

	if err := cmd.Start(); err != nil {
		return "", err
	}
	cleanupGuard := attachProcessGuard(cmd)
	defer cleanupGuard()

	var fullOut strings.Builder
	sc := bufio.NewScanner(stdoutPipe)
	sc.Buffer(make([]byte, 32*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if fullOut.Len() > 0 {
			fullOut.WriteByte('\n')
		}
		fullOut.WriteString(line)
		if onChunk != nil && strings.TrimSpace(line) != "" {
			onChunk(redact.Text(line))
		}
	}
	waitErr := cmd.Wait()

	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if waitErr != nil {
		detail := strings.TrimSpace(errBuf.String())
		outTail := strings.TrimSpace(fullOut.String())
		if outTail != "" {
			if r := []rune(outTail); len(r) > 600 {
				outTail = string(r[len(r)-600:])
			}
			if detail != "" {
				detail = detail + "\n" + outTail
			} else {
				detail = outTail
			}
		}
		if detail == "" {
			detail = waitErr.Error()
		}
		return "", fmt.Errorf("%s failed: %s", provider, redact.Text(detail))
	}
	return fullOut.String(), nil
}
