package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// ExtraBinDirs returns common user/Homebrew/nvm/Windows-npm/scoop/WinGet bin directories that
// macOS LaunchAgents, Linux systemd user units, or Windows scheduled tasks often miss in default PATH.
func ExtraBinDirs() []string {
	var dirs []string
	home, _ := os.UserHomeDir()

	if runtime.GOOS == "windows" {
		var cands []string
		if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
			cands = append(cands, filepath.Join(appData, "npm"))
		}
		if localApp := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localApp != "" {
			cands = append(cands,
				filepath.Join(localApp, "Microsoft", "WinGet", "Links"),
				filepath.Join(localApp, "Programs", "nodejs"),
				filepath.Join(localApp, "Programs", "Git", "cmd"),
				filepath.Join(localApp, "Programs"),
			)
		}
		if nvmSym := strings.TrimSpace(os.Getenv("NVM_SYMLINK")); nvmSym != "" {
			cands = append(cands, nvmSym)
		}
		if home != "" {
			cands = append(cands,
				filepath.Join(home, ".local", "bin"),
				filepath.Join(home, "scoop", "shims"),
				filepath.Join(home, "AppData", "Roaming", "npm"),
			)
		}
		if pf := strings.TrimSpace(os.Getenv("ProgramFiles")); pf != "" {
			cands = append(cands,
				filepath.Join(pf, "nodejs"),
				filepath.Join(pf, "Git", "cmd"),
				filepath.Join(pf, "Git", "usr", "bin"),
			)
		}
		for _, d := range cands {
			if st, err := os.Stat(d); err == nil && st.IsDir() {
				dirs = append(dirs, d)
			}
		}
		return dirs
	}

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

// ResolveBinary locates a CLI binary across PATH and ExtraBinDirs (nvm / Homebrew / Windows npm / scoop / WinGet).
// If name is already an explicit path or cannot be found, it returns name unchanged.
func ResolveBinary(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if strings.ContainsAny(name, `/\`) || strings.HasPrefix(name, "~") {
		return ExpandHome(name)
	}
	if found, err := exec.LookPath(name); err == nil && found != "" {
		return found
	}
	if found := resolveBinaryInDirs(name, ExtraBinDirs(), runtime.GOOS == "windows"); found != "" {
		return found
	}
	return name
}

func resolveBinaryInDirs(name string, dirs []string, isWindows bool) string {
	if isWindows {
		lower := strings.ToLower(name)
		hasWinExt := strings.HasSuffix(lower, ".exe") ||
			strings.HasSuffix(lower, ".cmd") ||
			strings.HasSuffix(lower, ".bat") ||
			strings.HasSuffix(lower, ".com") ||
			strings.HasSuffix(lower, ".ps1")
		var cands []string
		if hasWinExt {
			cands = []string{name}
		} else {
			cands = []string{name + ".exe", name + ".cmd", name + ".bat", name + ".com", name}
		}
		for _, dir := range dirs {
			for _, c := range cands {
				full := filepath.Join(dir, c)
				if info, err := os.Stat(full); err == nil && !info.IsDir() {
					return full
				}
			}
		}
		return ""
	}
	for _, dir := range dirs {
		cand := filepath.Join(dir, name)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return cand
		}
	}
	return ""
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
