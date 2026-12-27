// Author: xiaolicheng
package bridge

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// NormalizeClientTarget whitelists supported local desktop client identifiers.
func NormalizeClientTarget(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "codex":
		return "codex"
	case "antigravity", "agy":
		return "antigravity"
	case "persona":
		return "persona"
	default:
		return ""
	}
}

// ClientTargetDisplayName returns the human-facing Chinese label for a whitelisted client target.
func ClientTargetDisplayName(target string) string {
	switch NormalizeClientTarget(target) {
	case "codex":
		return "Codex 桌面端"
	case "antigravity":
		return "Antigravity 桌面端"
	case "persona":
		return "Persona 客户端"
	default:
		return "原客户端"
	}
}

// ValidatePersonaSessionURL ensures a session URL is a safe http/https link under the configured PersonaURL origin.
func ValidatePersonaSessionURL(personaBaseURL, candidate string) string {
	cand := strings.TrimSpace(candidate)
	if cand == "" {
		return ""
	}
	u, err := url.Parse(cand)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	baseStr := strings.TrimSpace(personaBaseURL)
	if baseStr == "" {
		return ""
	}
	baseURL, err := url.Parse(baseStr)
	if err != nil || (baseURL.Scheme != "http" && baseURL.Scheme != "https") || baseURL.Host == "" {
		return ""
	}
	if !strings.EqualFold(u.Scheme, baseURL.Scheme) || !strings.EqualFold(u.Host, baseURL.Host) {
		return ""
	}
	return u.String()
}

// focusLocalDesktopClient brings a whitelisted macOS desktop client app (or validated Persona web URL)
// to the foreground on the local machine. Never executes arbitrary app names or unvalidated URLs.
func focusLocalDesktopClient(ctx context.Context, client, validatedURL string) error {
	target := NormalizeClientTarget(client)
	if target == "" {
		return errors.New("不支持的桌面客户端目标")
	}
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("当前系统（%s）暂不支持自动切换桌面窗口", runtime.GOOS)
	}

	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if appPath := findInstalledMacApp(target); appPath != "" {
		if out, err := exec.CommandContext(runCtx, "open", "-a", appPath).CombinedOutput(); err != nil {
			return fmt.Errorf("切到 %s 失败：%v (%s)", ClientTargetDisplayName(target), err, strings.TrimSpace(string(out)))
		}
		return nil
	}

	// Persona desktop is often used via browser Web UI; fall back to opening the validated Persona URL.
	if target == "persona" && validatedURL != "" {
		if out, err := exec.CommandContext(runCtx, "open", validatedURL).CombinedOutput(); err != nil {
			return fmt.Errorf("打开 Persona 会话页失败：%v (%s)", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	return fmt.Errorf("本机未找到已安装的 %s 应用", ClientTargetDisplayName(target))
}

func findInstalledMacApp(target string) string {
	var dirs []string
	dirs = append(dirs, "/Applications")
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		dirs = append(dirs, filepath.Join(home, "Applications"))
	}

	var exactNames []string
	var matchFn func(lowerName string) int // >0 priority (higher wins)
	switch target {
	case "antigravity":
		exactNames = []string{"Antigravity.app"}
		matchFn = func(lower string) int {
			if strings.HasPrefix(lower, "antigravity") && strings.HasSuffix(lower, ".app") {
				return 10
			}
			return 0
		}
	case "codex":
		exactNames = []string{"Codex.app", "Codex Desktop.app"}
		matchFn = func(lower string) int {
			if !strings.HasPrefix(lower, "codex") || !strings.HasSuffix(lower, ".app") {
				return 0
			}
			if strings.Contains(lower, "meter") || strings.Contains(lower, "helper") {
				return 0
			}
			if strings.Contains(lower, "desktop") {
				return 20
			}
			return 10
		}
	case "persona":
		exactNames = []string{"Persona.app", "PersonaHub.app"}
		matchFn = func(lower string) int {
			if strings.HasPrefix(lower, "persona") && strings.HasSuffix(lower, ".app") && !strings.Contains(lower, "lark") {
				return 10
			}
			return 0
		}
	default:
		return ""
	}

	exactSet := map[string]bool{}
	for _, name := range exactNames {
		exactSet[strings.ToLower(name)] = true
	}

	type candidate struct {
		path string
		prio int
		name string
	}
	var found []candidate
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if !ent.IsDir() {
				continue
			}
			name := ent.Name()
			low := strings.ToLower(name)
			prio := matchFn(low)
			if exactSet[low] {
				prio = 30
			}
			if prio > 0 {
				found = append(found, candidate{
					path: filepath.Join(dir, name),
					prio: prio,
					name: name,
				})
			}
		}
	}
	if len(found) == 0 {
		return ""
	}
	running := runningMacAppPaths()
	sort.Slice(found, func(i, j int) bool {
		ri := running[strings.ToLower(found[i].path)]
		rj := running[strings.ToLower(found[j].path)]
		if ri != rj {
			return ri
		}
		if found[i].prio != found[j].prio {
			return found[i].prio > found[j].prio
		}
		return found[i].name < found[j].name
	})
	return found[0].path
}

func runningMacAppPaths() map[string]bool {
	out, err := exec.Command("ps", "-axo", "command=").Output()
	if err != nil {
		return nil
	}
	res := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		idx := strings.Index(line, ".app/Contents/MacOS/")
		if idx <= 0 {
			continue
		}
		appPath := strings.TrimSpace(line[:idx+len(".app")])
		if strings.HasPrefix(appPath, "/") {
			res[strings.ToLower(appPath)] = true
		}
	}
	return res
}
