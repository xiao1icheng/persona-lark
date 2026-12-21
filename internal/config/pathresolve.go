package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// ExtraBinDirs returns common user/Homebrew/nvm bin directories that macOS LaunchAgents
// or Linux systemd user units often miss in their minimal default PATH.
func ExtraBinDirs() []string {
	var dirs []string
	home, _ := os.UserHomeDir()
	if home != "" {
		dirs = append(dirs, filepath.Join(home, ".local", "bin"))
		// Scan ~/.nvm/versions/node/*/bin sorted newest semver first
		nvmRoot := filepath.Join(home, ".nvm", "versions", "node")
		if entries, err := os.ReadDir(nvmRoot); err == nil {
			var vers []string
			for _, e := range entries {
				if e.IsDir() {
					vers = append(vers, e.Name())
				}
			}
			sort.Slice(vers, func(i, j int) bool {
				return compareSemverDesc(vers[i], vers[j])
			})
			for _, v := range vers {
				binDir := filepath.Join(nvmRoot, v, "bin")
				if st, err := os.Stat(binDir); err == nil && st.IsDir() {
					dirs = append(dirs, binDir)
				}
			}
		}
	}
	for _, std := range []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		if st, err := os.Stat(std); err == nil && st.IsDir() {
			dirs = append(dirs, std)
		}
	}
	return dirs
}

// EnrichedPATH returns current PATH merged with ExtraBinDirs (deduplicated, preserving precedence).
func EnrichedPATH() string {
	seen := map[string]bool{}
	var out []string
	add := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" || seen[dir] {
			return
		}
		seen[dir] = true
		out = append(out, dir)
	}
	for _, p := range filepath.SplitList(os.Getenv("PATH")) {
		add(p)
	}
	for _, p := range ExtraBinDirs() {
		add(p)
	}
	return strings.Join(out, string(os.PathListSeparator))
}

// ResolveBinary locates a CLI binary across PATH and ExtraBinDirs (nvm / Homebrew / ~/.local/bin).
// If name is already an explicit path or cannot be found, it returns name unchanged.
func ResolveBinary(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if strings.ContainsRune(name, os.PathSeparator) || strings.HasPrefix(name, "~") {
		return ExpandHome(name)
	}
	if found, err := exec.LookPath(name); err == nil && found != "" {
		return found
	}
	for _, dir := range ExtraBinDirs() {
		cand := filepath.Join(dir, name)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return cand
		}
	}
	return name
}

func compareSemverDesc(a, b string) bool {
	pa := parseSemverParts(a)
	pb := parseSemverParts(b)
	for i := 0; i < 3; i++ {
		if pa[i] != pb[i] {
			return pa[i] > pb[i]
		}
	}
	return a > b
}

func parseSemverParts(v string) [3]int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	parts := strings.SplitN(v, ".", 3)
	var out [3]int
	for i := 0; i < len(parts) && i < 3; i++ {
		numStr := parts[i]
		if cut := strings.IndexAny(numStr, "-+"); cut >= 0 {
			numStr = numStr[:cut]
		}
		out[i], _ = strconv.Atoi(numStr)
	}
	return out
}
