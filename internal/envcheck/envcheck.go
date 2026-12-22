package envcheck

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/standalone"
)

// Item represents one prerequisite check in Wizard Step 1.
type Item struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Required   bool   `json:"required"`
	OK         bool   `json:"ok"`
	Version    string `json:"version,omitempty"`
	InstallCmd string `json:"install_cmd,omitempty"`
	Note       string `json:"note,omitempty"`
}

// Report aggregates Step 1 readiness and takeover detection.
type Report struct {
	OS                string `json:"os"`
	Arch              string `json:"arch"`
	SupportedNative   bool   `json:"supported_native"`
	TakeoverMode      bool   `json:"takeover_mode"`
	ExistingPersona   bool   `json:"existing_persona"`
	ExistingStudioCfg bool   `json:"existing_studio_cfg"`
	Items             []Item `json:"items"`
}

// Run inspects local prerequisites without mutating system state.
func Run(ctx context.Context, cfg *config.Config) Report {
	personaHome := config.ExpandHome(cfg.PersonaHome)
	if personaHome == "" {
		personaHome = config.ExpandHome("~/.persona")
	}
	_, personaErr := os.Stat(filepath.Join(personaHome, "hub.json"))
	_, studioErr := os.Stat(config.ConfigPath(cfg.StudioHome))

	rep := Report{
		OS:                runtime.GOOS,
		Arch:              runtime.GOARCH,
		SupportedNative:   runtime.GOOS == "darwin" || runtime.GOOS == "linux" || runtime.GOOS == "windows",
		ExistingPersona:   personaErr == nil,
		ExistingStudioCfg: studioErr == nil,
	}
	rep.TakeoverMode = rep.ExistingPersona || rep.ExistingStudioCfg

	personaHubBin := filepath.Join(personaHome, "bin", "persona-hub")
	if runtime.GOOS == "windows" {
		personaHubBin += ".exe"
	}
	if _, err := os.Stat(personaHubBin); err != nil {
		personaHubBin = "persona-hub"
	}
	execMode := cfg.EffectiveExecution().Mode
	var localAI []string
	for _, p := range standalone.ProbeProviders() {
		if p.Installed {
			localAI = append(localAI, p.ID)
		}
	}
	personaOptional := execMode == "standalone" || runtime.GOOS == "windows" || (execMode == "auto_fallback" && len(localAI) > 0)
	personaOptNote := "独立轻量模式可免装 Persona（本地 CLI 直跑）"
	if len(localAI) > 0 {
		personaOptNote = fmt.Sprintf("可选：已检测到本地 AI CLI（%s），免装 Persona 也可直接运行", strings.Join(localAI, ", "))
	}

	checks := []struct {
		id, name, bin string
		args          []string
		required      bool
		installMac    string
		installLinux  string
		installWin    string
		optionalNote  string
	}{
		{"persona", "Persona Hub", personaHubBin, []string{"version"}, !personaOptional, "curl -fsSL https://personaside.com/install.sh | sh", "curl -fsSL https://personaside.com/install.sh | sh", "可选：Windows 默认可走独立轻量引擎（Codex/Claude/AGY），或在 WSL2 中安装 Persona", personaOptNote},
		{"lark-cli", "Lark / 飞书 CLI", cfg.LarkBin, []string{"--version"}, true, "npm i -g @larksuite/lark-cli", "npm i -g @larksuite/lark-cli", "npm i -g @larksuite/lark-cli", ""},
		{"git", "Git", "git", []string{"--version"}, true, "brew install git", "sudo apt-get install -y git", "winget install -e --id Git.Git", ""},
		{"node", "Node.js 20+", "node", []string{"--version"}, true, "brew install node@22", "curl -fsSL https://deb.nodesource.com/setup_22.x | sudo -E bash - && sudo apt-get install -y nodejs", "winget install -e --id OpenJS.NodeJS.LTS", ""},
		{"pg_dump", "PostgreSQL 客户端 (pg_dump)", "pg_dump", []string{"--version"}, false, "brew install libpq", "sudo apt-get install -y postgresql-client", "winget install -e --id PostgreSQL.PostgreSQL", ""},
		{"python3", "Python 3.11+（可选脚本）", "python3", []string{"--version"}, false, "brew install python", "sudo apt-get install -y python3", "winget install -e --id Python.Python.3.12", ""},
	}
	if runtime.GOOS == "windows" {
		checks = append(checks, struct {
			id, name, bin string
			args          []string
			required      bool
			installMac    string
			installLinux  string
			installWin    string
			optionalNote  string
		}{
			"wsl", "Windows WSL2（可选进阶环境）", "wsl", []string{"--status"}, false, "", "", "wsl --install", "未安装 WSL2 不影响原生 Windows 独立模式运行",
		})
	}

	for _, c := range checks {
		it := Item{
			ID:       c.id,
			Name:     c.name,
			Required: c.required,
		}
		switch runtime.GOOS {
		case "darwin":
			it.InstallCmd = c.installMac
		case "windows":
			it.InstallCmd = c.installWin
		default:
			it.InstallCmd = c.installLinux
		}
		resolved := config.ResolveBinary(c.bin)
		ver, ok := probeVersion(ctx, resolved, c.args...)
		if !ok && c.id == "python3" && runtime.GOOS == "windows" {
			ver, ok = probeVersion(ctx, config.ResolveBinary("python"), "--version")
		}
		it.OK = ok
		it.Version = ver
		if ok {
			it.Note = "已就绪"
		} else if c.required {
			it.Note = "缺失，需在步骤 1/2 补齐"
		} else if c.optionalNote != "" {
			it.Note = c.optionalNote
		} else {
			it.Note = "未检测到（可选组件）"
		}
		rep.Items = append(rep.Items, it)
	}
	return rep
}

func probeVersion(ctx context.Context, bin string, args ...string) (string, bool) {
	if strings.TrimSpace(bin) == "" {
		return "", false
	}
	runCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", false
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) == 0 {
		return "installed", true
	}
	return strings.TrimSpace(lines[0]), true
}
