package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/redact"
)

// Snapshot describes one logical backup artifact on disk.
type Snapshot struct {
	Filename  string    `json:"filename"`
	Path      string    `json:"path"`
	SizeBytes int64     `json:"size_bytes"`
	SHA256    string    `json:"sha256"`
	CreatedAt time.Time `json:"created_at"`
}

// RunResult summarizes a pg_dump backup execution.
type RunResult struct {
	OK          bool      `json:"ok"`
	Snapshot    *Snapshot `json:"snapshot,omitempty"`
	PrunedCount int       `json:"pruned_count"`
	Message     string    `json:"message"`
}

// RunOnce creates a timestamped logical PostgreSQL backup of Persona Hub and rotates old files.
func RunOnce(ctx context.Context, cfg *config.Config) RunResult {
	backupDir := config.ExpandHome(cfg.Backup.BackupDir)
	if backupDir == "" {
		backupDir = filepath.Join(cfg.StudioHome, "backups")
	}
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return RunResult{OK: false, Message: "创建备份目录失败：" + err.Error()}
	}
	pgDump, err := exec.LookPath("pg_dump")
	if err != nil {
		return RunResult{OK: false, Message: "未找到 pg_dump，请先安装 PostgreSQL 客户端（macOS: brew install libpq）"}
	}
	dsn, err := persona.ResolveDatabaseURL(cfg.PersonaHome)
	if err != nil || dsn == "" {
		return RunResult{OK: false, Message: "未从 Persona hub.json 读取到 database_url，请确认 Persona Hub 已初始化"}
	}

	name := fmt.Sprintf("persona-pg-%s.sql", time.Now().Format("20060102-150405"))
	finalPath := filepath.Join(backupDir, name)
	tmpFile, tErr := os.CreateTemp(backupDir, ".persona-pg-*.tmp")
	if tErr != nil {
		return RunResult{OK: false, Message: "创建备份临时文件失败：" + tErr.Error()}
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	_ = os.Chmod(tmpPath, 0o600)

	runCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	// Strip password from DSN argv and pass it strictly via PGPASSWORD env so `ps aux` never exposes credentials.
	safeDSN, pgPass := splitPGPassword(dsn)
	cmd := exec.CommandContext(runCtx, pgDump, "--no-owner", "--no-privileges", "--format=plain", "--file="+tmpPath, safeDSN)
	if pgPass != "" {
		baseEnv := os.Environ()
		cleanEnv := make([]string, 0, len(baseEnv)+1)
		for _, kv := range baseEnv {
			if !strings.HasPrefix(kv, "PGPASSWORD=") {
				cleanEnv = append(cleanEnv, kv)
			}
		}
		cmd.Env = append(cleanEnv, "PGPASSWORD="+pgPass)
	}
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		_ = os.Remove(tmpPath)
		return RunResult{OK: false, Message: "pg_dump 执行失败：" + redact.Text(runErr.Error()+" "+string(out), dsn, pgPass)}
	}
	_ = os.Chmod(tmpPath, 0o600)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return RunResult{OK: false, Message: "落盘快照失败：" + err.Error()}
	}

	snap, err := inspectSnapshot(finalPath, true)
	if err != nil {
		return RunResult{OK: false, Message: "校验快照失败：" + err.Error()}
	}
	_ = os.WriteFile(finalPath+".sha256", []byte(snap.SHA256+"  "+snap.Filename+"\n"), 0o600)

	pruned := pruneOld(backupDir, cfg.Backup.KeepDays)
	return RunResult{
		OK:          true,
		Snapshot:    &snap,
		PrunedCount: pruned,
		Message:     fmt.Sprintf("备份成功：%s（%d 字节，已清理 %d 份过期快照）", snap.Filename, snap.SizeBytes, pruned),
	}
}

// ListSnapshots returns available backup files newest first.
func ListSnapshots(backupDir string) ([]Snapshot, error) {
	backupDir = config.ExpandHome(backupDir)
	if backupDir == "" {
		return []Snapshot{}, nil
	}
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []Snapshot{}, nil
		}
		return nil, err
	}
	var out []Snapshot
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		if snap, err := inspectSnapshot(filepath.Join(backupDir, e.Name()), false); err == nil {
			out = append(out, snap)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

func splitPGPassword(dsn string) (safeDSN, password string) {
	u, err := url.Parse(strings.TrimSpace(dsn))
	if err != nil || u.User == nil {
		return dsn, ""
	}
	pw, hasPw := u.User.Password()
	if !hasPw || pw == "" {
		return dsn, ""
	}
	cp := *u
	cp.User = url.User(u.User.Username())
	return cp.String(), pw
}

func readSidecarSHA256(sqlPath string) string {
	raw, err := os.ReadFile(sqlPath + ".sha256")
	if err != nil {
		return ""
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 || len(fields[0]) != 64 {
		return ""
	}
	if _, err := hex.DecodeString(fields[0]); err != nil {
		return ""
	}
	return strings.ToLower(fields[0])
}

func inspectSnapshot(path string, forceHash bool) (Snapshot, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return Snapshot{}, err
	}
	sumHex := ""
	if !forceHash {
		sumHex = readSidecarSHA256(path)
	}
	if sumHex == "" {
		f, err := os.Open(path)
		if err != nil {
			return Snapshot{}, err
		}
		defer f.Close()
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return Snapshot{}, err
		}
		sumHex = hex.EncodeToString(h.Sum(nil))
		_ = os.WriteFile(path+".sha256", []byte(sumHex+"  "+filepath.Base(path)+"\n"), 0o600)
	}
	return Snapshot{
		Filename:  filepath.Base(path),
		Path:      path,
		SizeBytes: fi.Size(),
		SHA256:    sumHex,
		CreatedAt: fi.ModTime(),
	}, nil
}

func pruneOld(dir string, keepDays int) int {
	if keepDays <= 0 {
		keepDays = 14
	}
	cutoff := time.Now().Add(-time.Duration(keepDays) * 24 * time.Hour)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	pruned := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			p := filepath.Join(dir, e.Name())
			if os.Remove(p) == nil {
				_ = os.Remove(p + ".sha256")
				pruned++
			}
		}
	}
	return pruned
}
