package envcheck

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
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
		SupportedNative:   runtime.GOOS == "darwin" || runtime.GOOS == "linux",
		ExistingPersona:   personaErr == nil,
		ExistingStudioCfg: studioErr == nil,
	}
	rep.TakeoverMode = rep.ExistingPersona || rep.ExistingStudioCfg

	personaHubBin := filepath.Join(personaHome, "bin", "persona-hub")
	if _, err := os.Stat(personaHubBin); err != nil {
		personaHubBin = "persona-hub"
	}

	checks := []struct {
		id, name, bin string
		args          []string
		required      bool
		installMac    string
		installLinux  string
	}{
		{"persona", "Persona Hub", personaHubBin, []string{"version"}, true, "curl -fsSL https://personaside.com/install.sh | sh", "curl -fsSL https://personaside.com/install.sh | sh"},
		{"lark-cli", "Lark / 飞书 CLI", cfg.LarkBin, []string{"--version"}, true, "npm i -g @larksuite/lark-cli", "npm i -g @larksuite/lark-cli"},
		{"git", "Git", "git", []string{"--version"}, true, "brew install git", "sudo apt-get install -y git"},
		{"node", "Node.js 20+", "node", []string{"--version"}, true, "brew install node@22", "curl -fsSL https://deb.nodesource.com/setup_22.x | sudo -E bash - && sudo apt-get install -y nodejs"},
		{"pg_dump", "PostgreSQL 客户端 (pg_dump)", "pg_dump", []string{"--version"}, false, "brew install libpq", "sudo apt-get install -y postgresql-client"},
		{"python3", "Python 3.11+（可选脚本）", "python3", []string{"--version"}, false, "brew install python", "sudo apt-get install -y python3"},
	}

	for _, c := range checks {
		it := Item{
			ID:       c.id,
			Name:     c.name,
			Required: c.required,
		}
		if runtime.GOOS == "darwin" {
			it.InstallCmd = c.installMac
		} else {
			it.InstallCmd = c.installLinux
		}
		ver, ok := probeVersion(ctx, c.bin, c.args...)
		it.OK = ok
		it.Version = ver
		if ok {
			it.Note = "已就绪"
		} else if c.required {
			it.Note = "缺失，需在步骤 1/2 补齐"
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
