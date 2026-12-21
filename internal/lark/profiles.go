// Author: xiaolicheng
package lark

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/redact"
)

// CLIProfileInfo describes one local lark-cli profile from `lark-cli profile list`.
type CLIProfileInfo struct {
	Name         string `json:"name"`
	AppID        string `json:"appId"`
	Brand        string `json:"brand"`
	Active       bool   `json:"active"`
	Effective    bool   `json:"effective"`
	User         string `json:"user,omitempty"`
	TokenStatus  string `json:"tokenStatus,omitempty"`
	HasUserLogin bool   `json:"has_user_login"`
}

func cleanCLIEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		if strings.HasPrefix(kv, "LARKSUITE_CLI_NO_UPDATE_NOTIFIER=") || strings.HasPrefix(kv, "LARKSUITE_CLI_NO_SKILLS_NOTIFIER=") {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "LARKSUITE_CLI_NO_UPDATE_NOTIFIER=1", "LARKSUITE_CLI_NO_SKILLS_NOTIFIER=1")
	return out
}

// ListCLIProfiles enumerates configured local lark-cli profiles and flags which ones hold a valid user session.
func ListCLIProfiles(ctx context.Context, bin string) ([]CLIProfileInfo, error) {
	if strings.TrimSpace(bin) == "" {
		bin = "lark-cli"
	}
	resolved := config.ResolveBinary(bin)
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(runCtx, resolved, "profile", "list")
	cmd.Env = cleanCLIEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail == "" {
			detail = err.Error()
		}
		return nil, fmt.Errorf("lark-cli profile list failed: %s", redact.Text(detail))
	}
	raw := strings.TrimSpace(stdout.String())
	if raw == "" {
		return []CLIProfileInfo{}, nil
	}
	start := strings.Index(raw, "[")
	end := strings.LastIndex(raw, "]")
	if start >= 0 && end > start {
		raw = raw[start : end+1]
	}
	var items []CLIProfileInfo
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return nil, fmt.Errorf("parse lark-cli profile list: %w", err)
	}
	for i := range items {
		items[i].HasUserLogin = strings.TrimSpace(items[i].User) != "" && strings.EqualFold(strings.TrimSpace(items[i].TokenStatus), "valid")
	}
	return items, nil
}

// DetectUserProfile returns the best local lark-cli profile that has an active valid user token.
func DetectUserProfile(ctx context.Context, bin string) string {
	profiles, err := ListCLIProfiles(ctx, bin)
	if err != nil {
		return ""
	}
	for _, p := range profiles {
		if p.HasUserLogin && (p.Effective || p.Active) {
			return p.Name
		}
	}
	for _, p := range profiles {
		if p.HasUserLogin {
			return p.Name
		}
	}
	return ""
}

// RunRawJSON executes lark-cli with the client's profile, clean notifier-suppressed env,
// and tolerant JSON extraction (supports both object envelopes and raw JSON payloads).
func (c *CLIClient) RunRawJSON(ctx context.Context, timeout time.Duration, args ...string) (map[string]any, error) {
	if strings.HasPrefix(strings.TrimSpace(c.Profile), "-") {
		return nil, errors.New("invalid_profile")
	}
	if timeout <= 0 {
		timeout = c.Timeout
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fullArgs := make([]string, 0, len(args)+2)
	if p := strings.TrimSpace(c.Profile); p != "" {
		fullArgs = append(fullArgs, "--profile", p)
	}
	fullArgs = append(fullArgs, args...)

	cmd := exec.CommandContext(runCtx, c.Bin, fullArgs...)
	cmd.Env = cleanCLIEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	outStr := strings.TrimSpace(stdout.String())
	errStr := strings.TrimSpace(stderr.String())

	parsed := extractJSONObject(outStr)
	if runErr == nil && parsed != nil {
		if okVal, hasOK := parsed["ok"].(bool); !hasOK || okVal {
			return parsed, nil
		}
	}
	errObj := extractJSONObject(errStr)
	if errObj == nil {
		errObj = parsed
	}
	if errObj != nil {
		if eMap, ok := errObj["error"].(map[string]any); ok {
			code := fmt.Sprint(eMap["code"])
			if code == "" || code == "<nil>" {
				code = fmt.Sprint(eMap["type"])
			}
			msg := fmt.Sprint(eMap["message"])
			if msg == "<nil>" {
				msg = ""
			}
			if code != "" && code != "<nil>" {
				if msg != "" {
					return parsed, fmt.Errorf("%s: %s", code, redact.Text(msg))
				}
				return parsed, errors.New(code)
			}
		}
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return parsed, errors.New("timeout")
	}
	detail := errStr
	if detail == "" {
		detail = outStr
	}
	if detail == "" && runErr != nil {
		detail = runErr.Error()
	}
	return parsed, fmt.Errorf("lark-cli failed: %s", redact.Text(detail))
}

func extractJSONObject(raw string) map[string]any {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var obj map[string]any
	if json.Unmarshal([]byte(raw), &obj) == nil && obj != nil {
		return obj
	}
	start := strings.Index(raw, "{")
	end := strings.LastIndex(raw, "}")
	if start >= 0 && end > start {
		if json.Unmarshal([]byte(raw[start:end+1]), &obj) == nil && obj != nil {
			return obj
		}
	}
	return nil
}

// SendMarkdownIdempotent broadcasts a Markdown message to a chat using an idempotency key (for read-only team feed).
func (c *CLIClient) SendMarkdownIdempotent(ctx context.Context, chatID, identity, markdown, idempotencyKey string) error {
	identity = strings.ToLower(strings.TrimSpace(identity))
	if identity != "user" && identity != "bot" {
		identity = "user"
	}
	args := []string{
		"im", "+messages-send",
		"--chat-id", strings.TrimSpace(chatID),
		"--as", identity,
		"--markdown", markdown,
	}
	if strings.TrimSpace(idempotencyKey) != "" {
		args = append(args, "--idempotency-key", strings.TrimSpace(idempotencyKey))
	}
	_, err := c.RunRawJSON(ctx, 15*time.Second, args...)
	return err
}
