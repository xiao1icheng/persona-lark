package diskgc

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	DefaultMaxAgeDays = 14
	WarnFreeGiB       = 15.0
	CriticalFreeGiB   = 5.0
)

// Protected top-level names inside studioHome that disk GC must NEVER touch.
var protectedTopNames = map[string]bool{
	"secrets":           true,
	"config.json":          true,
	"state.json":           true,
	"state.json.lock":      true,
	"codex-pool.json":        true,
	"codex-pool.json.lock":   true,
	"account-pool.json":      true,
	"account-pool.json.lock": true,
	"accounts":               true,
	"archive":                true,
	"journal":              true,
	"inbox.json":           true,
	"inbox.json.lock":   true,
	"style_memory.json": true,
	"todos.json":        true,
	"hooks":             true,
	"backups":           true,
	"qwen.gguf":         true,
	"start-inbox.sh":      true,
	"launch.txt":          true,
	"local-kb-index.json": true,
	"disk-gc.json":        true,
}

// Candidate describes one conservative transient file eligible for cleanup.
type Candidate struct {
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes"`
	AgeDay int    `json:"age_days"`
	Reason string `json:"reason"`
}

// Watermark reports free disk space health on the studioHome volume.
type Watermark struct {
	FreeGiB  float64 `json:"free_gib"`
	TotalGiB float64 `json:"total_gib"`
	Level    string  `json:"level"` // ok | warn | critical
}

// Report records a dry-run or applied conservative disk GC run.
type Report struct {
	RunAt         time.Time   `json:"run_at"`
	StudioHome    string      `json:"studio_home"`
	Applied       bool        `json:"applied"`
	MaxAgeDays    int         `json:"max_age_days"`
	Watermark     Watermark   `json:"watermark"`
	Candidates    []Candidate `json:"candidates,omitempty"`
	DeletedCount  int         `json:"deleted_count"`
	ReclaimedByte int64       `json:"reclaimed_bytes"`
	SkippedLinks  int         `json:"skipped_links"`
	Errors        []string    `json:"errors,omitempty"`
}

// Run performs conservative garbage collection inside studioHome transient areas only
// (`logs/`, `tmp/`, `cache/`, stale `.tmp`/`.bak` files). Dry-run unless apply=true.
func Run(studioHome string, maxAgeDays int, apply bool) (Report, error) {
	studioHome = strings.TrimSpace(studioHome)
	if studioHome == "" {
		return Report{}, errors.New("studioHome 不能为空")
	}
	absHome, err := filepath.Abs(studioHome)
	if err != nil {
		return Report{}, err
	}
	if maxAgeDays <= 0 {
		maxAgeDays = DefaultMaxAgeDays
	}

	now := time.Now().UTC()
	cutoff := now.Add(-time.Duration(maxAgeDays) * 24 * time.Hour)
	rep := Report{
		RunAt:      now,
		StudioHome: absHome,
		Applied:    apply,
		MaxAgeDays: maxAgeDays,
		Watermark:  CheckWatermark(absHome),
	}

	// Only inspect explicitly safe transient subdirs + stale temp files in root.
	transientDirs := []string{"logs", "tmp", "cache"}
	for _, sub := range transientDirs {
		dir := filepath.Join(absHome, sub)
		fi, err := os.Lstat(dir)
		if err != nil {
			continue
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			rep.SkippedLinks++
			continue
		}
		if !fi.IsDir() {
			continue
		}
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, walkErr error) error {
			if walkErr != nil || p == dir {
				return nil
			}
			info, err := os.Lstat(p)
			if err != nil {
				return nil
			}
			if info.Mode()&os.ModeSymlink != 0 {
				rep.SkippedLinks++
				if info.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if info.IsDir() {
				return nil
			}
			if !isInside(absHome, p) {
				return nil
			}
			if info.ModTime().Before(cutoff) {
				age := int(now.Sub(info.ModTime()).Hours() / 24)
				rep.Candidates = append(rep.Candidates, Candidate{
					Path:   p,
					Bytes:  info.Size(),
					AgeDay: age,
					Reason: fmt.Sprintf("transient %s/ older than %dd", sub, maxAgeDays),
				})
			}
			return nil
		})
	}

	// Also sweep stale orphaned dot-temp files directly in studioHome root (never touching protected files).
	if entries, err := os.ReadDir(absHome); err == nil {
		for _, e := range entries {
			name := e.Name()
			if protectedTopNames[name] {
				continue
			}
			if !isStaleTempName(name) {
				continue
			}
			p := filepath.Join(absHome, name)
			info, err := os.Lstat(p)
			if err != nil || info.IsDir() {
				continue
			}
			if info.Mode()&os.ModeSymlink != 0 {
				rep.SkippedLinks++
				continue
			}
			if info.ModTime().Before(now.Add(-24 * time.Hour)) {
				age := int(now.Sub(info.ModTime()).Hours() / 24)
				rep.Candidates = append(rep.Candidates, Candidate{
					Path:   p,
					Bytes:  info.Size(),
					AgeDay: age,
					Reason: "orphaned temp file older than 24h",
				})
			}
		}
	}

	if apply {
		for _, c := range rep.Candidates {
			if !isInside(absHome, c.Path) {
				continue
			}
			// Re-verify non-symlink immediately before removal.
			info, err := os.Lstat(c.Path)
			if err != nil || info.Mode()&os.ModeSymlink != 0 {
				rep.SkippedLinks++
				continue
			}
			if err := os.Remove(c.Path); err != nil {
				rep.Errors = append(rep.Errors, err.Error())
				continue
			}
			rep.DeletedCount++
			rep.ReclaimedByte += c.Bytes
		}
	}

	_ = saveReceipt(filepath.Join(absHome, "disk-gc.json"), rep)
	return rep, nil
}

// CheckWatermark inspects free disk space on the volume hosting path.
func CheckWatermark(path string) Watermark {
	target := path
	if _, err := os.Stat(target); err != nil {
		target = filepath.Dir(target)
	}
	freeBytes, totalBytes, ok := diskSpaceBytes(target)
	if !ok {
		return Watermark{Level: "unknown"}
	}
	const gib = 1024 * 1024 * 1024
	freeG := freeBytes / gib
	totalG := totalBytes / gib
	lvl := "ok"
	switch {
	case freeG < CriticalFreeGiB:
		lvl = "critical"
	case freeG < WarnFreeGiB:
		lvl = "warn"
	}
	return Watermark{
		FreeGiB:  float64(int(freeG*10)) / 10,
		TotalGiB: float64(int(totalG*10)) / 10,
		Level:    lvl,
	}
}

func isStaleTempName(name string) bool {
	if strings.HasPrefix(name, ".inbox-") || strings.HasPrefix(name, ".style-memory-") || strings.HasPrefix(name, ".todos-") || strings.HasPrefix(name, ".disk-gc-") {
		return true
	}
	return strings.HasSuffix(name, ".tmp") || strings.HasSuffix(name, ".pruning")
}

func isInside(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func saveReceipt(path string, rep Report) error {
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".disk-gc-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	_ = f.Chmod(0o600)
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
