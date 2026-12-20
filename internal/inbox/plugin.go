package inbox

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/lark"
)

// EvidenceHookResult is the structured read-only output returned by an external evidence plugin.
type EvidenceHookResult struct {
	Reply    string `json:"reply"`
	Evidence string `json:"evidence"`
	Verified bool   `json:"verified"`
	Direct   bool   `json:"direct,omitempty"`
}

// resolveEvidenceHook locates an optional local read-only evidence plugin executable.
// Precedence:
//  1. STUDIO_INBOX_EVIDENCE_HOOK="off"|"none" -> disabled
//  2. STUDIO_INBOX_EVIDENCE_HOOK="/path/to/hook" -> explicit path
//  3. <HOME>/.persona-lark-studio/hooks/evidence -> default local hook if executable
func resolveEvidenceHook(home string) string {
	raw := strings.TrimSpace(os.Getenv("STUDIO_INBOX_EVIDENCE_HOOK"))
	switch strings.ToLower(raw) {
	case "off", "none", "0", "false":
		return ""
	}
	cand := raw
	if cand == "" {
		cand = filepath.Join(home, ".persona-lark-studio", "hooks", "evidence")
	}
	info, err := os.Stat(cand)
	if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		return ""
	}
	return cand
}

// runEvidenceHook invokes the optional local read-only evidence plugin via JSON stdin/stdout.
// Models never supply arguments to the hook; the hook inspects only sanitized recent turns.
func (a analyst) runEvidenceHook(ctx context.Context, history []lark.PrivateMessage) EvidenceHookResult {
	hookBin := resolveEvidenceHook(a.home)
	if hookBin == "" || len(history) == 0 {
		return EvidenceHookResult{}
	}
	// Never forward sensitive credentials or oversized content to an external hook.
	last := history[0]
	if credential.MatchString(last.Content) || sensitive.MatchString(last.Content) || len(last.Content) > 12000 {
		return EvidenceHookResult{}
	}
	payload, err := json.Marshal(map[string]any{"history": history})
	if err != nil {
		return EvidenceHookResult{}
	}
	runCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(runCtx, hookBin)
	cmd.Stdin = bytes.NewReader(append(payload, '\n'))
	cmd.Env = safeSubprocessEnv(a.home, os.TempDir())
	out, err := cmd.Output()
	if err != nil {
		return EvidenceHookResult{}
	}
	var res EvidenceHookResult
	if json.Unmarshal(bytes.TrimSpace(out), &res) != nil {
		return EvidenceHookResult{}
	}
	res.Reply = strings.TrimSpace(res.Reply)
	res.Evidence = strings.TrimSpace(res.Evidence)
	return res
}
