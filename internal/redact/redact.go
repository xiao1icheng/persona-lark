package redact

import (
	"os"
	"regexp"
	"sort"
	"strings"
)

var (
	reBearer     = regexp.MustCompile(`(?i)(Bearer\s+)[A-Za-z0-9._\-+/=]{8,}`)
	reDSN        = regexp.MustCompile(`(postgres(?:ql)?://[^:\s/]+:)([^@\s/]+)(@)`)
	reKVSecret   = regexp.MustCompile(`(?i)((?:x-studio-token|token|secret|password|passwd|api[_-]?key|app[_-]?secret|client[_-]?secret|access[_-]?token|refresh[_-]?token|authorization)\s*[:=]\s*["']?)([^\s"',;}{]{6,})`)
	reLarkID     = regexp.MustCompile(`\b(ou|cli|oc|on)_[a-fA-F0-9]{12,}\b`)
	reToken      = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|sk-(?:proj-|ant-)?[A-Za-z0-9_-]{20,}|pk-[A-Za-z0-9_-]{20,}|xox[baprs]-[A-Za-z0-9-]{16,}|AIza[0-9A-Za-z_-]{20,}|pt-[A-Za-z0-9_-]{16,}|jd_[A-Za-z0-9_-]{12,})\b`)
	reLarkToken  = regexp.MustCompile(`\b(?:t|u)-[A-Za-z0-9_-]{18,}\b`)
	reJWT        = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`)
	rePEM        = regexp.MustCompile(`(?s)-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY-----.*?-----END (?:[A-Z0-9 ]+ )?PRIVATE KEY-----`)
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
	out = reLarkToken.ReplaceAllString(out, "[REDACTED_TOKEN]")
	out = reJWT.ReplaceAllString(out, "[REDACTED_TOKEN]")
	out = reLarkID.ReplaceAllStringFunc(out, func(s string) string {
		if len(s) <= 8 {
			return s[:3] + "***"
		}
		return s[:6] + "***" + s[len(s)-3:]
	})
	return out
}

// SanitizeExternal redacts credentials, Lark/JWT tokens, and local user home paths for shared KB cache
// and team blackboard content while preserving clickable Lark URLs and ordinary IDs.
func SanitizeExternal(input string) (string, int) {
	out := input
	count := 0
	replaceCount := func(re *regexp.Regexp, repl string) {
		matches := re.FindAllStringIndex(out, -1)
		if len(matches) == 0 {
			return
		}
		count += len(matches)
		out = re.ReplaceAllString(out, repl)
	}
	replaceCount(rePEM, "[REDACTED_PRIVATE_KEY]")
	replaceCount(reBearer, "${1}[REDACTED]")
	replaceCount(reDSN, "${1}[REDACTED]${3}")
	replaceCount(reKVSecret, "${1}[REDACTED]")
	replaceCount(reToken, "[REDACTED]")
	replaceCount(reLarkToken, "[REDACTED]")
	replaceCount(reJWT, "[REDACTED]")

	for _, home := range homeVariants() {
		if home == "" {
			continue
		}
		if n := strings.Count(out, home); n > 0 {
			count += n
			out = strings.ReplaceAll(out, home, "~")
		}
	}
	return out, count
}

func homeVariants() []string {
	h, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	h = strings.TrimRight(strings.TrimSpace(h), `/\`)
	if len(h) < 4 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, cand := range []string{h, strings.ReplaceAll(h, `\`, "/"), strings.ReplaceAll(h, "/", `\`)} {
		if cand != "" && !seen[cand] {
			seen[cand] = true
			out = append(out, cand)
		}
	}
	sort.Slice(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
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
