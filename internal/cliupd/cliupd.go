package cliupd

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/redact"
)

// Spec defines one managed CLI tool in the 6-CLI family.
type Spec struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Binary       string   `json:"binary"`
	VersionArgs  []string `json:"version_args"`
	ProcessMatch string   `json:"process_match"`
	BrewCask     string   `json:"brew_cask,omitempty"`
	NpmPackage   string   `json:"npm_package,omitempty"`
	UpdateCmd    []string `json:"update_cmd"`
	RoleHint     string   `json:"role_hint"`
}

// Status reports live health, install source, resolved update command, and busy state of one CLI.
type Status struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Binary        string `json:"binary"`
	Installed     bool   `json:"installed"`
	InstallSource string `json:"install_source,omitempty"` // homebrew-cask | homebrew | npm | native
	Version       string `json:"version,omitempty"`
	UpdatePreview string `json:"update_preview,omitempty"`
	Busy          bool   `json:"busy"`
	RoleHint      string `json:"role_hint"`
}

// UpdateOutcome records the structured result of one CLI update attempt.
type UpdateOutcome struct {
	ID        string `json:"id"`
	Status    string `json:"status"` // updated | deferred_busy | skipped_not_configured | error
	BeforeVer string `json:"before_ver,omitempty"`
	AfterVer  string `json:"after_ver,omitempty"`
	Command   string `json:"command,omitempty"`
	Message   string `json:"message"`
}

// BusyChecker returns true when the given process pattern has an active running job.
type BusyChecker func(ctx context.Context, match string) bool

// DefaultSpecs defines the 6-CLI unified suite using verified real package names and brew casks.
func DefaultSpecs() []Spec {
	return []Spec{
		{ID: "agy", Name: "Antigravity CLI", Binary: "agy", VersionArgs: []string{"--version"}, ProcessMatch: "agy", UpdateCmd: []string{"agy", "update"}, RoleHint: "主脑 / Gemini 原生额度"},
		{ID: "codex", Name: "Codex CLI", Binary: "codex", VersionArgs: []string{"--version"}, ProcessMatch: "codex", BrewCask: "codex", NpmPackage: "@openai/codex@latest", UpdateCmd: []string{"npm", "i", "-g", "@openai/codex@latest"}, RoleHint: "异构执行 / 第二视角审查"},
		{ID: "claude", Name: "Claude Code CLI", Binary: "claude", VersionArgs: []string{"--version"}, ProcessMatch: "claude", BrewCask: "claude-code@latest", NpmPackage: "@anthropic-ai/claude-code@latest", UpdateCmd: []string{"npm", "i", "-g", "@anthropic-ai/claude-code@latest"}, RoleHint: "多角色编码与排障"},
		{ID: "codebuddy", Name: "CodeBuddy CLI", Binary: "codebuddy", VersionArgs: []string{"--version"}, ProcessMatch: "codebuddy", NpmPackage: "@tencent-ai/codebuddy-code@latest", UpdateCmd: []string{"npm", "i", "-g", "@tencent-ai/codebuddy-code@latest"}, RoleHint: "配额紧张免费替补"},
		{ID: "lark-cli", Name: "Lark / 飞书 CLI", Binary: "lark-cli", VersionArgs: []string{"--version"}, ProcessMatch: "lark-cli event consume", NpmPackage: "@larksuite/cli@latest", UpdateCmd: []string{"npm", "i", "-g", "@larksuite/cli@latest"}, RoleHint: "飞书长连接与知识库枚举"},
		{ID: "agent-browser", Name: "Agent Browser CLI", Binary: "agent-browser", VersionArgs: []string{"--version"}, ProcessMatch: "agent-browser", NpmPackage: "agent-browser@latest", UpdateCmd: []string{"npm", "i", "-g", "agent-browser@latest"}, RoleHint: "自动化浏览器验收"},
	}
}

// Manager probes and safely upgrades managed CLIs without killing in-flight jobs.
type Manager struct {
	Specs       []Spec
	BusyChecker BusyChecker
	ExecUpdate  func(ctx context.Context, argv []string) (string, error)
}

// NewManager creates a 6-CLI manager with real OS process checks.
func NewManager() *Manager {
	return &Manager{
		Specs:       DefaultSpecs(),
		BusyChecker: defaultProcessBusy,
		ExecUpdate:  defaultExecUpdate,
	}
}

// DetectInstallSource inspects the resolved binary path to pick the accurate upgrade channel.
func DetectInstallSource(spec Spec, binPath string) (source string, cmd []string) {
	resolved := binPath
	if r, err := filepath.EvalSymlinks(binPath); err == nil && r != "" {
		resolved = r
	}
	switch {
	case strings.Contains(resolved, "/Caskroom/"):
		cask := spec.BrewCask
		if cask == "" {
			parts := strings.Split(resolved, "/Caskroom/")
			if len(parts) > 1 {
				cask = strings.Split(parts[1], "/")[0]
			}
		}
		if cask != "" {
			return "homebrew-cask", []string{"brew", "upgrade", "--cask", cask}
		}
	case strings.Contains(resolved, "/Cellar/"):
		parts := strings.Split(resolved, "/Cellar/")
		if len(parts) > 1 {
			formula := strings.Split(parts[1], "/")[0]
			if formula != "" {
				return "homebrew", []string{"brew", "upgrade", formula}
			}
		}
	case strings.Contains(resolved, "node_modules"):
		if spec.NpmPackage != "" {
			return "npm", []string{"npm", "i", "-g", spec.NpmPackage}
		}
	}
	if len(spec.UpdateCmd) > 0 {
		return "native", spec.UpdateCmd
	}
	return "native", nil
}

// CheckAll inspects all 6 CLIs and returns health summary.
func (m *Manager) CheckAll(ctx context.Context) []Status {
	out := make([]Status, 0, len(m.Specs))
	for _, s := range m.Specs {
		st := Status{
			ID:       s.ID,
			Name:     s.Name,
			Binary:   s.Binary,
			RoleHint: s.RoleHint,
		}
		if path, err := exec.LookPath(s.Binary); err == nil && path != "" {
			st.Installed = true
			st.Version = readVersion(ctx, path, s.VersionArgs...)
			src, cmd := DetectInstallSource(s, path)
			st.InstallSource = src
			st.UpdatePreview = strings.Join(cmd, " ")
		} else if len(s.UpdateCmd) > 0 {
			st.UpdatePreview = strings.Join(s.UpdateCmd, " ")
		}
		if m.BusyChecker != nil {
			st.Busy = m.BusyChecker(ctx, s.ProcessMatch)
		}
		out = append(out, st)
	}
	return out
}

// UpdateOne attempts to upgrade a single CLI using its detected real install source,
// safely returning deferred_busy if an active task is running.
func (m *Manager) UpdateOne(ctx context.Context, id string, dryRun bool) UpdateOutcome {
	var target *Spec
	for i := range m.Specs {
		if m.Specs[i].ID == id {
			target = &m.Specs[i]
			break
		}
	}
	if target == nil {
		return UpdateOutcome{ID: id, Status: "error", Message: "未知 CLI 标识"}
	}
	before := ""
	updateCmd := target.UpdateCmd
	if path, err := exec.LookPath(target.Binary); err == nil {
		before = readVersion(ctx, path, target.VersionArgs...)
		_, detected := DetectInstallSource(*target, path)
		if len(detected) > 0 {
			updateCmd = detected
		}
	}
	if m.BusyChecker != nil && m.BusyChecker(ctx, target.ProcessMatch) {
		return UpdateOutcome{
			ID:        target.ID,
			Status:    "deferred_busy",
			BeforeVer: before,
			AfterVer:  before,
			Command:   strings.Join(updateCmd, " "),
			Message:   fmt.Sprintf("检测到 %s 正在执行在途任务，已安全跳过本次更新（deferred_busy），绝不强杀。", target.Binary),
		}
	}
	if dryRun {
		return UpdateOutcome{
			ID:        target.ID,
			Status:    "skipped_not_configured",
			BeforeVer: before,
			AfterVer:  before,
			Command:   strings.Join(updateCmd, " "),
			Message:   "干跑检查通过：当前空闲，将执行 " + strings.Join(updateCmd, " "),
		}
	}
	if len(updateCmd) == 0 {
		return UpdateOutcome{ID: target.ID, Status: "skipped_not_configured", BeforeVer: before, Message: "未配置更新命令"}
	}
	outStr, err := m.ExecUpdate(ctx, updateCmd)
	if err != nil {
		return UpdateOutcome{
			ID:        target.ID,
			Status:    "error",
			BeforeVer: before,
			Command:   strings.Join(updateCmd, " "),
			Message:   "更新失败：" + redact.Text(err.Error()+" "+outStr),
		}
	}
	after := before
	if path, err := exec.LookPath(target.Binary); err == nil {
		after = readVersion(ctx, path, target.VersionArgs...)
	}
	return UpdateOutcome{
		ID:        target.ID,
		Status:    "updated",
		BeforeVer: before,
		AfterVer:  after,
		Command:   strings.Join(updateCmd, " "),
		Message:   "已通过 " + updateCmd[0] + " 更新并完成版本核验",
	}
}

// UpdateAll updates all 6 CLIs sequentially while skipping busy ones.
func (m *Manager) UpdateAll(ctx context.Context, dryRun bool) []UpdateOutcome {
	res := make([]UpdateOutcome, 0, len(m.Specs))
	for _, s := range m.Specs {
		res = append(res, m.UpdateOne(ctx, s.ID, dryRun))
	}
	return res
}

func readVersion(ctx context.Context, bin string, args ...string) string {
	runCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	out, err := exec.CommandContext(runCtx, bin, args...).CombinedOutput()
	if err != nil {
		return "unknown"
	}
	first := strings.Split(strings.TrimSpace(string(out)), "\n")[0]
	return strings.TrimSpace(first)
}

func defaultProcessBusy(ctx context.Context, match string) bool {
	if strings.TrimSpace(match) == "" {
		return false
	}
	runCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(runCtx, "ps", "-axo", "args").Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		l := strings.TrimSpace(line)
		if l == "" || strings.Contains(l, "persona-lark-studio") {
			continue
		}
		if strings.HasPrefix(l, match+" ") || strings.Contains(l, "/"+match+" ") || (strings.Contains(match, " ") && strings.Contains(l, match)) {
			return true
		}
	}
	return false
}

func defaultExecUpdate(ctx context.Context, argv []string) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	b, err := cmd.CombinedOutput()
	return string(b), err
}
