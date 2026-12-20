package leakgate

import (
	"bufio"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Finding describes a single blocked privacy or secret match.
type Finding struct {
	File   string `json:"file"`
	Line   int    `json:"line"`
	Rule   string `json:"rule"`
	Sample string `json:"sample"`
}

// Result summarizes a build-time zero-leak gate scan.
type Result struct {
	Passed       bool      `json:"passed"`
	ScannedFiles int       `json:"scanned_files"`
	Findings     []Finding `json:"findings"`
}

type rule struct {
	name string
	re   *regexp.Regexp
}

var defaultRules = []rule{
	{name: "private_key_pem", re: regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)},
	{name: "postgres_password_dsn", re: regexp.MustCompile(`postgres(?:ql)?://[^:\s/"']+:[^@\s/"']{8,}@`)},
	{name: "lark_real_app_id", re: regexp.MustCompile(`\bcli_[a-f0-9]{16}\b`)},
	{name: "lark_real_open_id", re: regexp.MustCompile(`\bou_[a-f0-9]{32}\b`)},
	{name: "lark_real_chat_id", re: regexp.MustCompile(`\boc_[a-f0-9]{32}\b`)},
	{name: "openai_or_anthropic_key", re: regexp.MustCompile(`\bsk-(?:ant-|proj-)?[A-Za-z0-9_-]{24,}\b`)},
	{name: "github_pat", re: regexp.MustCompile(`\b(?:ghp|gho|github_pat)_[A-Za-z0-9_]{20,}\b`)},
	{name: "macos_hardcoded_user_home", re: regexp.MustCompile(`/Users/[A-Za-z0-9._-]+/`)},
	{name: "linux_hardcoded_user_home", re: regexp.MustCompile(`/home/[A-Za-z0-9._-]+/`)},
	{name: "hardcoded_lan_ip", re: regexp.MustCompile(`\b(?:192\.168|10\.\d{1,3})\.\d{1,3}\.\d{1,3}\b`)},
}

var skipDirs = map[string]bool{
	".git":         true,
	"dist":         true,
	"build":        true,
	"node_modules": true,
	".venv":        true,
}

var skipExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true,
	".ico": true, ".icns": true, ".dmg": true, ".gz": true, ".zip": true,
	".exe": true, ".woff2": true, ".ttf": true, ".pdf": true,
}

// Scan walks root and blocks if any secret, private home path, or custom denylist token appears.
// Extra comma-separated forbidden literals can be provided via extraDeny or LEAKGATE_EXTRA_DENYLIST.
func Scan(root string, extraDeny []string) (Result, error) {
	rules := append([]rule{}, defaultRules...)
	denyLiterals := make([]string, 0, len(extraDeny))
	for _, s := range extraDeny {
		if t := strings.TrimSpace(s); t != "" {
			denyLiterals = append(denyLiterals, t)
		}
	}
	if env := strings.TrimSpace(os.Getenv("LEAKGATE_EXTRA_DENYLIST")); env != "" {
		for _, part := range strings.Split(env, ",") {
			if t := strings.TrimSpace(part); t != "" {
				denyLiterals = append(denyLiterals, t)
			}
		}
	}

	res := Result{Passed: true}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if skipExts[strings.ToLower(filepath.Ext(d.Name()))] {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		// Skip leakgate's own rule definitions and test fixtures explicitly named *_test.go
		if rel == filepath.FromSlash("internal/leakgate/leakgate.go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > 2<<20 {
			return nil
		}
		res.ScannedFiles++
		f, err := os.Open(path)
		if err != nil {
			return nil
		}
		defer f.Close()

		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 32*1024), 2<<20)
		lineNo := 0
		for sc.Scan() {
			lineNo++
			line := sc.Text()
			if strings.Contains(line, "leakgate:ignore") {
				continue
			}
			for _, r := range rules {
				if m := r.re.FindString(line); m != "" {
					res.Passed = false
					res.Findings = append(res.Findings, Finding{
						File:   filepath.ToSlash(rel),
						Line:   lineNo,
						Rule:   r.name,
						Sample: maskSample(m),
					})
				}
			}
			for _, lit := range denyLiterals {
				if strings.Contains(strings.ToLower(line), strings.ToLower(lit)) {
					res.Passed = false
					res.Findings = append(res.Findings, Finding{
						File:   filepath.ToSlash(rel),
						Line:   lineNo,
						Rule:   "custom_denylist",
						Sample: maskSample(lit),
					})
				}
			}
		}
		return nil
	})
	return res, err
}

func maskSample(s string) string {
	if len(s) <= 8 {
		return "****"
	}
	return s[:4] + "…" + s[len(s)-3:]
}
