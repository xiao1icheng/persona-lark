// Author: xiaolicheng
package digest

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/redact"
)

// HookSection is an optional read-only digest section supplied by an external local hook
// (~/.persona-lark-studio/hooks/digest) without putting business rules into the repository.
type HookSection struct {
	Title     string   `json:"title"`
	Summary   string   `json:"summary,omitempty"`
	Lines     []string `json:"lines,omitempty"`
	Collapsed bool     `json:"collapsed,omitempty"`
}

type hookResponse struct {
	Sections []HookSection `json:"sections"`
}

// RunDigestHook invokes an optional executable local read-only hook with JSON stdin/stdout.
// Returns nil cleanly when no hook is installed.
func RunDigestHook(ctx context.Context, studioHome, configuredPath, slot string, windowHours int) []HookSection {
	hookPath := strings.TrimSpace(configuredPath)
	if hookPath == "" && strings.TrimSpace(studioHome) != "" {
		hookPath = filepath.Join(config.ExpandHome(studioHome), "hooks", "digest")
	} else if hookPath != "" {
		hookPath = config.ExpandHome(hookPath)
	}
	if hookPath == "" {
		return nil
	}
	fi, err := os.Stat(hookPath)
	if err != nil || fi.IsDir() || fi.Mode()&0o111 == 0 {
		return nil
	}
	runCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	reqBytes, _ := json.Marshal(map[string]any{
		"slot":         slot,
		"window_hours": windowHours,
		"read_only":    true,
	})
	cmd := exec.CommandContext(runCtx, hookPath)
	cmd.Stdin = bytes.NewReader(reqBytes)
	out, err := cmd.Output()
	if err != nil || len(out) == 0 {
		return nil
	}
	var resp hookResponse
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil
	}
	clean := make([]HookSection, 0, len(resp.Sections))
	for _, s := range resp.Sections {
		title := strings.TrimSpace(redact.Text(s.Title))
		if title == "" {
			continue
		}
		sec := HookSection{
			Title:     title,
			Summary:   strings.TrimSpace(redact.Text(s.Summary)),
			Collapsed: s.Collapsed,
		}
		for _, l := range s.Lines {
			if t := strings.TrimSpace(redact.Text(l)); t != "" {
				sec.Lines = append(sec.Lines, t)
			}
		}
		clean = append(clean, sec)
	}
	return clean
}
