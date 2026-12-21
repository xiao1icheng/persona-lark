package redact

import (
	"regexp"
	"strings"
)

var (
	reBearer   = regexp.MustCompile(`(?i)(Bearer\s+)[A-Za-z0-9._\-+/=]{8,}`)
	reDSN      = regexp.MustCompile(`(postgres(?:ql)?://[^:\s/]+:)([^@\s/]+)(@)`)
	reKVSecret = regexp.MustCompile(`(?i)((?:token|secret|password|passwd|api[_-]?key|app[_-]?secret|authorization)\s*[:=]\s*["']?)([^\s"',;}{]{6,})`)
	reLarkID   = regexp.MustCompile(`\b(ou|cli|oc)_[a-fA-F0-9]{12,}\b`)
	reToken    = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|sk-(?:proj-|ant-)?[A-Za-z0-9_-]{20,}|xox[baprs]-[A-Za-z0-9-]{16,}|AIza[0-9A-Za-z_-]{20,})\b`)
	rePEM      = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]+ PRIVATE KEY-----.*?-----END [A-Z0-9 ]+ PRIVATE KEY-----`)
)

// Text redacts secrets, tokens, DSN passwords, PEM keys, and Lark IDs from logs or user-facing strings.
func Text(input string, extraSecrets ...string) string {
	out := input
	for _, sec := range extraSecrets {
		if len(sec) >= 4 {
			out = strings.ReplaceAll(out, sec, "***")
		}
	}
	out = rePEM.ReplaceAllString(out, "[REDACTED_PRIVATE_KEY]")
	out = reBearer.ReplaceAllString(out, "${1}***")
	out = reDSN.ReplaceAllString(out, "${1}***${3}")
	out = reKVSecret.ReplaceAllString(out, "${1}***")
	out = reToken.ReplaceAllString(out, "[REDACTED_TOKEN]")
	out = reLarkID.ReplaceAllStringFunc(out, func(s string) string {
		if len(s) <= 8 {
			return s[:3] + "***"
		}
		return s[:6] + "***" + s[len(s)-3:]
	})
	return out
}

// MaskTail returns a safe preview showing only configured state and last 4 chars.
func MaskTail(secret string) string {
	s := strings.TrimSpace(secret)
	if s == "" {
		return ""
	}
	if len(s) <= 6 {
		return "******"
	}
	return "••••" + s[len(s)-4:]
}
