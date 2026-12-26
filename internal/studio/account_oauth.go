// Author: xiaolicheng
package studio

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/accountpool"
	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/redact"
)

// OAuthLoginJob represents one managed local OAuth onboarding session for Gemini, Codex, or Claude.
type OAuthLoginJob struct {
	ID          string     `json:"id"`
	Provider    string     `json:"provider"` // gemini | codex | claude
	Alias       string     `json:"alias"`
	Label       string     `json:"label"`
	DisplayHome string     `json:"display_home,omitempty"`
	Launcher    string     `json:"launcher,omitempty"`
	Status      string     `json:"status"` // running | done | error | cancelled
	Message     string     `json:"message"`
	AuthURL     string     `json:"auth_url,omitempty"`
	DeviceCode  string     `json:"device_code,omitempty"`
	CommandHint string     `json:"command_hint,omitempty"`
	StartedAt   time.Time  `json:"started_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
}

type oauthStartRequest struct {
	Provider    string
	Alias       string
	Label       string
	NoBrowser   bool
	PersonaURL  string
	PersonaHome string
	StudioHome  string
}

type oauthCommandSpec struct {
	cmd         *exec.Cmd
	displayHome string
	launcher    string
	commandHint string
}

type oauthLoginManager struct {
	startMu        sync.Mutex
	mu             sync.Mutex
	userHome       string
	timeout        time.Duration
	syncGrace      time.Duration
	jobs           map[string]*oauthJobRuntime // keyed by provider
	lastJob        *OAuthLoginJob
	cmdFactory     func(ctx context.Context, req oauthStartRequest, alias, label, userHome string) (*oauthCommandSpec, error)
	postVerifyHook func(provider, alias, userHome string) error
}

type oauthJobRuntime struct {
	job       OAuthLoginJob
	cancel    context.CancelFunc
	cmd       *exec.Cmd
	urlSignal chan struct{}
	done      chan struct{}
}

var (
	validOAuthAliasRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	httpsURLRe        = regexp.MustCompile(`https://[^\s"'<>)\]]+`)
	deviceCodeRe      = regexp.MustCompile(`\b[A-Z0-9]{4}-[A-Z0-9]{4,5}\b`)
)

func newOAuthLoginManager() *oauthLoginManager {
	uh, _ := os.UserHomeDir()
	return &oauthLoginManager{
		userHome:  uh,
		timeout:   5 * time.Minute,
		syncGrace: 1500 * time.Millisecond,
		jobs:      map[string]*oauthJobRuntime{},
	}
}

func (m *oauthLoginManager) resolveUserHome() string {
	if strings.TrimSpace(m.userHome) != "" {
		return m.userHome
	}
	uh, _ := os.UserHomeDir()
	return uh
}

func sanitizeOAuthAlias(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "", nil
	}
	var sb strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_':
			sb.WriteRune(r)
		case r == ' ' || r == '.':
			sb.WriteByte('-')
		}
	}
	out := strings.Trim(sb.String(), "-_")
	if len(out) > 32 {
		out = out[:32]
	}
	if out == "" || !validOAuthAliasRe.MatchString(out) {
		return "", errors.New("别名仅支持小写字母、数字、中划线和下划线（最多 32 位）")
	}
	switch out {
	case "default", "native", "primary", "all":
		return "", fmt.Errorf("别名 %q 为系统保留名，请换一个名称", out)
	}
	return out, nil
}

func (m *oauthLoginManager) nextAvailableAlias(provider, userHome string) (alias, defaultLabel string) {
	for i := 1; i <= 99; i++ {
		cand := fmt.Sprintf("backup%d", i)
		exists := false
		switch provider {
		case "gemini":
			_, err := os.Stat(filepath.Join(userHome, ".persona", "agy-profiles", cand))
			exists = err == nil
		case "codex":
			_, err := os.Stat(filepath.Join(userHome, ".codex-"+cand))
			exists = err == nil
		case "claude":
			_, err := os.Stat(filepath.Join(userHome, ".claude-"+cand))
			exists = err == nil
		}
		if !exists {
			return cand, fmt.Sprintf("%s 备号 %d", accountpool.ProviderDisplayName(provider), i)
		}
	}
	return fmt.Sprintf("backup-%d", time.Now().Unix()%10000), accountpool.ProviderDisplayName(provider) + " 备号"
}

func extractSafeHTTPSURL(line string) string {
	for _, raw := range httpsURLRe.FindAllString(line, -1) {
		cand := strings.TrimRight(raw, ".,;:!?\"'.)]}")
		u, err := url.Parse(cand)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
			continue
		}
		return cand
	}
	return ""
}

func resolvePersonadBinary(userHome string) string {
	cand := filepath.Join(userHome, ".persona", "bin", "personad")
	if info, err := os.Stat(cand); err == nil && !info.IsDir() {
		return cand
	}
	if p, err := exec.LookPath("personad"); err == nil {
		return p
	}
	return cand
}

func defaultOAuthCmdFactory(ctx context.Context, req oauthStartRequest, alias, label, userHome string) (*oauthCommandSpec, error) {
	switch req.Provider {
	case "gemini":
		personad := resolvePersonadBinary(userHome)
		if info, err := os.Stat(personad); err != nil || info.IsDir() {
			return nil, fmt.Errorf("未找到 Persona 本地组件 %s，请确认已安装 Persona", personad)
		}
		// 1. Ensure Persona profile slot exists (prefer Hub API so UI refreshes immediately; fall back to CLI).
		profileCreated := false
		if req.PersonaURL != "" {
			if tok, err := persona.ResolveHubToken(req.PersonaHome); err == nil && tok != "" {
				if pc, err := persona.NewClient(req.PersonaURL, tok); err == nil {
					pctx, pcancel := context.WithTimeout(ctx, 8*time.Second)
					if info, err := pc.Assistant(pctx); err == nil && info != nil && info.MachineID != "" {
						_, createErr := pc.CreateAgyProfile(pctx, info.MachineID, alias, label)
						if createErr == nil || strings.Contains(strings.ToLower(createErr.Error()), "already") || strings.Contains(createErr.Error(), "已存在") {
							profileCreated = true
						}
						_ = pc.EnsureAgyPoolAutoFallback(pctx, info.MachineID)
					}
					pcancel()
				}
			}
		}
		if !profileCreated {
			addCtx, addCancel := context.WithTimeout(ctx, 10*time.Second)
			addCmd := exec.CommandContext(addCtx, personad, "node", "agy-profile", "add", alias, "--name", label)
			addOut, addErr := addCmd.CombinedOutput()
			addCancel()
			if addErr != nil && !strings.Contains(strings.ToLower(string(addOut)), "already") && !strings.Contains(string(addOut), "exists") {
				return nil, fmt.Errorf("创建 Gemini 备号槽位失败：%s", redact.Text(strings.TrimSpace(string(addOut))))
			}
		}
		args := []string{"node", "agy-profile", "login", alias}
		if req.NoBrowser {
			args = append(args, "--no-browser")
		}
		cmd := exec.CommandContext(ctx, personad, args...)
		cmd.Env = oauthSubprocessEnv(userHome)
		return &oauthCommandSpec{
			cmd:         cmd,
			displayHome: "~/.persona/agy-profiles/" + alias + "/home",
			launcher:    "agy@" + alias,
			commandHint: "~/.persona/bin/personad node agy-profile login " + alias,
		}, nil

	case "codex":
		bin := config.ResolveBinary("codex")
		if _, err := exec.LookPath(bin); err != nil {
			return nil, fmt.Errorf("未找到 codex CLI：%v", err)
		}
		dir := filepath.Join(userHome, ".codex-"+alias)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("创建隔离目录失败：%v", err)
		}
		args := []string{"login"}
		if req.NoBrowser {
			args = append(args, "--device-auth")
		}
		cmd := exec.CommandContext(ctx, bin, args...)
		env := accountpool.ReplaceEnv(oauthSubprocessEnv(userHome), "CODEX_HOME", dir)
		cmd.Env = env
		return &oauthCommandSpec{
			cmd:         cmd,
			displayHome: "~/.codex-" + alias,
			commandHint: fmt.Sprintf(`CODEX_HOME="$HOME/.codex-%s" codex login`, alias),
		}, nil

	case "claude":
		bin := config.ResolveBinary("claude")
		if _, err := exec.LookPath(bin); err != nil {
			return nil, fmt.Errorf("未找到 claude CLI：%v", err)
		}
		dir := filepath.Join(userHome, ".claude-"+alias)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("创建隔离目录失败：%v", err)
		}
		cmd := exec.CommandContext(ctx, bin, "auth", "login")
		env := accountpool.ReplaceEnv(oauthSubprocessEnv(userHome), "CLAUDE_CONFIG_DIR", dir)
		cmd.Env = env
		return &oauthCommandSpec{
			cmd:         cmd,
			displayHome: "~/.claude-" + alias,
			commandHint: fmt.Sprintf(`CLAUDE_CONFIG_DIR="$HOME/.claude-%s" claude auth login`, alias),
		}, nil

	default:
		return nil, fmt.Errorf("平台 %q 不支持浏览器 OAuth 登录，请直接填写 API Key", req.Provider)
	}
}

func oauthSubprocessEnv(userHome string) []string {
	env := append([]string{}, os.Environ()...)
	curPath := os.Getenv("PATH")
	localBin := filepath.Join(userHome, ".local", "bin")
	if !strings.Contains(curPath, localBin) {
		curPath = localBin + string(os.PathListSeparator) + curPath
	}
	if !strings.Contains(curPath, "/opt/homebrew/bin") {
		curPath = curPath + string(os.PathListSeparator) + "/opt/homebrew/bin"
	}
	return accountpool.ReplaceEnv(env, "PATH", curPath)
}

func (m *oauthLoginManager) Start(req oauthStartRequest) (OAuthLoginJob, error) {
	m.startMu.Lock()
	defer m.startMu.Unlock()

	prov := config.NormalizePoolProvider(req.Provider)
	if prov != "gemini" && prov != "codex" && prov != "claude" {
		return OAuthLoginJob{}, errors.New("仅 Gemini / Codex / Claude 支持浏览器一键登录；智谱 GLM 请直接填写 API Key")
	}
	req.Provider = prov
	userHome := m.resolveUserHome()

	alias, err := sanitizeOAuthAlias(req.Alias)
	if err != nil {
		return OAuthLoginJob{}, err
	}
	label := strings.TrimSpace(req.Label)
	if alias == "" {
		autoAlias, autoLabel := m.nextAvailableAlias(prov, userHome)
		alias = autoAlias
		if label == "" {
			label = autoLabel
		}
	}
	if label == "" {
		label = fmt.Sprintf("%s 备号（%s）", accountpool.ProviderDisplayName(prov), alias)
	}

	// Cancel any stale/prior login session on the same provider so callback ports never collide.
	m.Cancel(prov)

	timeout := m.timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(context.Background(), timeout)

	factory := m.cmdFactory
	if factory == nil {
		factory = defaultOAuthCmdFactory
	}
	spec, err := factory(runCtx, req, alias, label, userHome)
	if err != nil {
		cancel()
		return OAuthLoginJob{}, err
	}
	if spec == nil || spec.cmd == nil {
		cancel()
		return OAuthLoginJob{}, errors.New("登录进程初始化失败")
	}
	configureOAuthCmd(spec.cmd)
	spec.cmd.Cancel = func() error {
		killOAuthCmdTree(spec.cmd)
		return nil
	}
	spec.cmd.WaitDelay = 500 * time.Millisecond

	pr, pw := io.Pipe()
	spec.cmd.Stdout = pw
	spec.cmd.Stderr = pw

	if err := spec.cmd.Start(); err != nil {
		cancel()
		_ = pw.Close()
		_ = pr.Close()
		return OAuthLoginJob{}, fmt.Errorf("启动登录进程失败：%s", redact.Text(err.Error()))
	}

	now := time.Now().UTC()
	var idBytes [4]byte
	_, _ = rand.Read(idBytes[:])
	rt := &oauthJobRuntime{
		job: OAuthLoginJob{
			ID:          "oauth-" + hex.EncodeToString(idBytes[:]),
			Provider:    prov,
			Alias:       alias,
			Label:       label,
			DisplayHome: spec.displayHome,
			Launcher:    spec.launcher,
			Status:      "running",
			Message:     fmt.Sprintf("已为 %s（%s）拉起浏览器登录，请在浏览器中完成授权…", label, alias),
			CommandHint: spec.commandHint,
			StartedAt:   now,
			UpdatedAt:   now,
		},
		cancel:    cancel,
		cmd:       spec.cmd,
		urlSignal: make(chan struct{}),
		done:      make(chan struct{}),
	}

	m.mu.Lock()
	m.jobs[prov] = rt
	cp := rt.job
	m.lastJob = &cp
	m.mu.Unlock()

	var urlOnce sync.Once
	var lastLines []string
	var linesMu sync.Mutex

	go func() {
		defer close(rt.done)
		defer cancel()

		scanDone := make(chan struct{})
		go func() {
			defer close(scanDone)
			sc := bufio.NewScanner(pr)
			sc.Buffer(make([]byte, 8192), 256*1024)
			for sc.Scan() {
				line := strings.TrimSpace(sc.Text())
				if line == "" {
					continue
				}
				safeLine := redact.Text(line)
				linesMu.Lock()
				lastLines = append(lastLines, safeLine)
				if len(lastLines) > 8 {
					lastLines = lastLines[len(lastLines)-8:]
				}
				linesMu.Unlock()

				authURL := extractSafeHTTPSURL(line)
				devCode := ""
				if m := deviceCodeRe.FindString(line); m != "" && (strings.Contains(strings.ToLower(line), "code") || strings.Contains(line, "代码")) {
					devCode = m
				}
				if authURL != "" || devCode != "" {
					m.mu.Lock()
					if authURL != "" && rt.job.AuthURL == "" {
						rt.job.AuthURL = authURL
					}
					if devCode != "" && rt.job.DeviceCode == "" {
						rt.job.DeviceCode = devCode
					}
					rt.job.UpdatedAt = time.Now().UTC()
					snap := rt.job
					m.lastJob = &snap
					m.mu.Unlock()
					if authURL != "" {
						urlOnce.Do(func() { close(rt.urlSignal) })
					}
				}
			}
		}()

		waitErr := spec.cmd.Wait()
		_ = pw.Close()
		<-scanDone
		_ = pr.Close()

		fin := time.Now().UTC()
		m.mu.Lock()
		defer m.mu.Unlock()

		// Preserve explicit cancellation status.
		if rt.job.Status == "cancelled" {
			rt.job.FinishedAt = &fin
			rt.job.UpdatedAt = fin
			snap := rt.job
			m.lastJob = &snap
			return
		}
		if runCtx.Err() == context.DeadlineExceeded {
			killOAuthCmdTree(spec.cmd)
			rt.job.Status = "error"
			rt.job.Message = "登录等待超时（5 分钟未完成授权），可重新点击发起"
		} else if waitErr != nil {
			linesMu.Lock()
			tail := strings.Join(lastLines, " | ")
			linesMu.Unlock()
			if len([]rune(tail)) > 180 {
				tail = string([]rune(tail)[:180]) + "…"
			}
			rt.job.Status = "error"
			if tail != "" {
				rt.job.Message = "登录未完成：" + tail
			} else {
				rt.job.Message = "登录进程异常退出：" + redact.Text(waitErr.Error())
			}
		} else {
			var verifyErr error
			if m.postVerifyHook != nil {
				verifyErr = m.postVerifyHook(prov, alias, userHome)
			}
			if verifyErr != nil {
				rt.job.Status = "error"
				rt.job.Message = "登录进程已结束，但未检测到有效凭证：" + redact.Text(verifyErr.Error())
			} else {
				rt.job.Status = "done"
				rt.job.Message = fmt.Sprintf("登录成功！%s 已自动加入 %s 多账号切号池", label, accountpool.ProviderDisplayName(prov))
			}
		}
		rt.job.FinishedAt = &fin
		rt.job.UpdatedAt = fin
		snap := rt.job
		m.lastJob = &snap
	}()

	// Brief sync wait so immediate auth_url or immediate startup error is returned on the first HTTP response.
	grace := m.syncGrace
	if grace > 0 {
		timer := time.NewTimer(grace)
		select {
		case <-rt.urlSignal:
		case <-rt.done:
		case <-timer.C:
		}
		timer.Stop()
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	return rt.job, nil
}

func (m *oauthLoginManager) Cancel(provider string) *OAuthLoginJob {
	prov := config.NormalizePoolProvider(provider)
	m.mu.Lock()
	var targets []*oauthJobRuntime
	if prov != "" {
		if rt, ok := m.jobs[prov]; ok {
			targets = append(targets, rt)
		}
	} else {
		for _, rt := range m.jobs {
			targets = append(targets, rt)
		}
	}
	var last *OAuthLoginJob
	now := time.Now().UTC()
	for _, rt := range targets {
		if rt.job.Status == "running" {
			rt.job.Status = "cancelled"
			rt.job.Message = "已取消登录"
			rt.job.UpdatedAt = now
			rt.job.FinishedAt = &now
			snap := rt.job
			m.lastJob = &snap
			last = &snap
			if rt.cancel != nil {
				rt.cancel()
			}
			killOAuthCmdTree(rt.cmd)
		}
	}
	m.mu.Unlock()
	for _, rt := range targets {
		select {
		case <-rt.done:
		case <-time.After(1 * time.Second):
		}
	}
	return last
}

func (m *oauthLoginManager) Status() ([]OAuthLoginJob, *OAuthLoginJob) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var active []OAuthLoginJob
	for _, prov := range []string{"gemini", "codex", "claude"} {
		if rt, ok := m.jobs[prov]; ok {
			active = append(active, rt.job)
		}
	}
	var latest *OAuthLoginJob
	if m.lastJob != nil {
		cp := *m.lastJob
		latest = &cp
	}
	return active, latest
}

func (m *oauthLoginManager) Close() {
	m.Cancel("")
}
