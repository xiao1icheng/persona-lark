// Author: xiaolicheng
package accountpool

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"github.com/xiao1icheng/persona-lark/internal/secrets"
)

// AllProviders lists the four supported multi-account model providers in canonical order.
var AllProviders = []string{"codex", "claude", "gemini", "glm"}

// Strategy constants govern healthy account ordering within one provider.
const (
	StrategyPriority   = "priority"
	StrategyRoundRobin = "round_robin"
)

// DefaultGLMBaseURL is Zhipu BigModel's Anthropic-compatible endpoint.
const DefaultGLMBaseURL = "https://open.bigmodel.cn/api/anthropic"

// ErrorKind classifies execution errors for differentiated progressive cooldown scheduling.
type ErrorKind string

const (
	ErrorQuota       ErrorKind = "quota"       // 30m -> 60m -> 120m
	ErrorAuth        ErrorKind = "auth"        // 60m -> 120m
	ErrorUnavailable ErrorKind = "unavailable" // 5m -> 15m -> 30m
	ErrorTemporary   ErrorKind = "temporary"   // 1m -> 5m -> 15m -> 30m
)

// ProviderDisplayName returns a concise human-readable label for UI, CLI, and digests.
func ProviderDisplayName(provider string) string {
	switch config.NormalizePoolProvider(provider) {
	case "codex":
		return "Codex"
	case "claude":
		return "Claude"
	case "gemini":
		return "Gemini (AGY)"
	case "glm":
		return "智谱 GLM"
	default:
		return strings.TrimSpace(provider)
	}
}

// CooldownDuration returns the default first-failure cooldown window for kind.
func CooldownDuration(kind ErrorKind) time.Duration {
	return CooldownDurationForFailures(kind, 1)
}

// CooldownDurationForFailures applies progressive backoff on repeated consecutive failures.
func CooldownDurationForFailures(kind ErrorKind, consecutiveFailures int) time.Duration {
	if consecutiveFailures < 1 {
		consecutiveFailures = 1
	}
	switch kind {
	case ErrorQuota:
		switch {
		case consecutiveFailures == 1:
			return 30 * time.Minute
		case consecutiveFailures == 2:
			return 60 * time.Minute
		default:
			return 120 * time.Minute
		}
	case ErrorAuth:
		if consecutiveFailures >= 2 {
			return 120 * time.Minute
		}
		return 60 * time.Minute
	case ErrorUnavailable:
		switch {
		case consecutiveFailures == 1:
			return 5 * time.Minute
		case consecutiveFailures == 2:
			return 15 * time.Minute
		default:
			return 30 * time.Minute
		}
	default:
		switch {
		case consecutiveFailures == 1:
			return 1 * time.Minute
		case consecutiveFailures == 2:
			return 5 * time.Minute
		case consecutiveFailures == 3:
			return 15 * time.Minute
		default:
			return 30 * time.Minute
		}
	}
}

// ClassifyError maps CLI/API errors from Codex, Claude, Gemini/AGY, and GLM into differentiated cooldown buckets.
func ClassifyError(errText string) ErrorKind {
	low := strings.ToLower(errText)
	for _, kw := range []string{
		"429", "rate limit", "rate_limit", "rate_limit_error", "too many requests",
		"quota", "usage limit", "usage_limit", "exceeded your current quota",
		"credit balance", "out of credits", "out_of_credits", "insufficient credits",
		"insufficient_quota", "capacity limit", "resource_exhausted",
		"individual quota reached", "limit reached", "weekly limit", "daily limit", "plan limit",
		"hit your usage", "hit your limit", "out of quota", "quota exhausted", "quota exceeded",
		"billing", "try again at", "resets at", "resets in", "resets on",
		"余额不足", "额度不足", "额度", "配额", "限流", "并发限制", "账户已欠费",
		`"code":"1113"`, `"code":1113`, `"code":"1302"`, `"code":1302`,
		`"code":"1303"`, `"code":1303`, `"code":"1305"`, `"code":1305`,
	} {
		if strings.Contains(low, kw) {
			return ErrorQuota
		}
	}
	for _, kw := range []string{
		"401", "403", "unauthorized", "forbidden", "invalid_api_key", "authentication_error",
		"token expired", "login required", "not logged in", "not signed in", "please sign in",
		"authentication failed", "refresh token", "sign in", "re-authenticate", "invalid x-api-key",
		`"code":"1001"`, `"code":1001`, `"code":"1002"`, `"code":1002`,
		`"code":"1003"`, `"code":1003`, `"code":"1004"`, `"code":1004`,
	} {
		if strings.Contains(low, kw) {
			return ErrorAuth
		}
	}
	for _, kw := range []string{
		"502", "503", "504", "529", "bad gateway", "service unavailable",
		"overloaded", "overloaded_error", "gateway timeout", "temporarily unavailable",
		"context deadline exceeded", "timed out", "connection reset", "connection refused",
	} {
		if strings.Contains(low, kw) {
			return ErrorUnavailable
		}
	}
	return ErrorTemporary
}

// extractErrorSnippet skips noisy startup banners so LastError surfaces the actual failure line.
func extractErrorSnippet(errText string) string {
	redacted := strings.TrimSpace(redact.Text(errText))
	if redacted == "" {
		return ""
	}
	lines := strings.Split(redacted, "\n")
	var meaningful []string
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || line == "--------" || line == "user" {
			continue
		}
		low := strings.ToLower(line)
		if strings.HasPrefix(low, "openai codex v") ||
			strings.HasPrefix(low, "workdir:") ||
			strings.HasPrefix(low, "model:") ||
			strings.HasPrefix(low, "provider:") ||
			strings.HasPrefix(low, "approval:") ||
			strings.HasPrefix(low, "sandbox:") ||
			strings.HasPrefix(low, "reasoning effort:") ||
			strings.HasPrefix(low, "reasoning summaries:") ||
			strings.HasPrefix(low, "session id:") {
			continue
		}
		meaningful = append(meaningful, line)
	}
	summary := redacted
	if len(meaningful) > 0 {
		if len(meaningful) > 3 {
			meaningful = meaningful[len(meaningful)-3:]
		}
		summary = strings.Join(meaningful, " | ")
	}
	runes := []rune(summary)
	if len(runes) > 160 {
		summary = string(runes[:160]) + "…"
	}
	return summary
}

// AccountState represents one isolated account slot and its live cooldown health.
type AccountState struct {
	Provider        string     `json:"provider"`
	ID              string     `json:"id"`
	Label           string     `json:"label"`
	AuthMode        string     `json:"auth_mode"`                  // dir | settings | vault_key | default
	Home            string     `json:"home,omitempty"`             // local isolated dir (never leaked to Lark)
	SettingsFile    string     `json:"settings_file,omitempty"`    // local settings json path (never leaked to Lark)
	SecretKey       string     `json:"secret_key,omitempty"`       // Vault key name (never plaintext secret)
	BaseURL         string     `json:"base_url,omitempty"`
	Model           string     `json:"model,omitempty"`
	Launcher        string     `json:"launcher,omitempty"`         // optional Persona launcher name
	DisplaySource   string     `json:"display_source"`             // sanitized display source for UI/cards
	DisplayHome     string     `json:"display_home"`               // alias for legacy codex-pool UI compatibility
	Priority        int        `json:"priority"`
	Enabled         bool       `json:"enabled"`
	AutoDiscovered  bool       `json:"auto_discovered,omitempty"`
	Healthy         bool       `json:"healthy"`
	CooldownUntil   *time.Time `json:"cooldown_until,omitempty"`
	CooldownRemainS int        `json:"cooldown_remain_s"`
	LastErrorKind   ErrorKind  `json:"last_error_kind,omitempty"`
	LastError       string     `json:"last_error,omitempty"`
	Failures        int        `json:"failures"`
	Successes       int        `json:"successes"`
	LastUsedAt      *time.Time `json:"last_used_at,omitempty"`
}

// ProviderSnapshot is the sanitized live health summary for one model provider.
type ProviderSnapshot struct {
	Provider     string         `json:"provider"`
	DisplayName  string         `json:"display_name"`
	Strategy     string         `json:"strategy"`
	AutoDiscover bool           `json:"auto_discover"`
	Total        int            `json:"total"`
	Healthy      int            `json:"healthy"`
	Cooling      int            `json:"cooling"`
	Disabled     int            `json:"disabled"`
	Accounts     []AccountState `json:"accounts"`
}

// MultiSnapshot aggregates sanitized live health across all four model providers.
type MultiSnapshot struct {
	Total     int                         `json:"total"`
	Healthy   int                         `json:"healthy"`
	Cooling   int                         `json:"cooling"`
	Disabled  int                         `json:"disabled"`
	Providers map[string]ProviderSnapshot `json:"providers"`
}

type persistedHealth struct {
	CooldownUntil *time.Time `json:"cooldown_until,omitempty"`
	LastErrorKind ErrorKind  `json:"last_error_kind,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
	Failures      int        `json:"failures"`
	Successes     int        `json:"successes"`
	LastUsedAt    *time.Time `json:"last_used_at,omitempty"`
}

type diskState struct {
	Health map[string]persistedHealth `json:"health"`
}

// Pool manages unified multi-account rotation across codex, claude, gemini, and glm with cross-process flock persistence.
type Pool struct {
	mu              sync.Mutex
	studioHome      string
	path            string
	lockPath        string
	legacyCodexPath string
	userHome        string
	cfg             config.AccountPoolsConfig
}

// Open opens the unified multi-provider account pool persisted under studioHome/account-pool.json.
func Open(studioHome string, cfg config.AccountPoolsConfig) *Pool {
	uh, _ := os.UserHomeDir()
	return OpenWithUserHome(studioHome, uh, cfg)
}

// OpenWithUserHome allows tests to isolate userHome discovery cleanly.
func OpenWithUserHome(studioHome, userHome string, cfg config.AccountPoolsConfig) *Pool {
	if strings.TrimSpace(studioHome) == "" {
		studioHome = config.DefaultHome()
	}
	studioHome = config.ExpandHome(studioHome)
	p := filepath.Join(studioHome, "account-pool.json")
	return &Pool{
		studioHome:      studioHome,
		path:            p,
		lockPath:        p + ".lock",
		legacyCodexPath: filepath.Join(studioHome, "codex-pool.json"),
		userHome:        strings.TrimSpace(userHome),
		cfg:             normalizePoolsConfig(cfg),
	}
}

// OpenFromConfig resolves studioHome and unified AccountPools from cfg (or defaults if cfg is nil).
func OpenFromConfig(cfg *config.Config) *Pool {
	if cfg == nil {
		return Open(config.DefaultHome(), *config.DefaultAccountPools())
	}
	return Open(cfg.StudioHome, cfg.EffectiveAccountPools())
}

// FromLegacyCodexConfig wraps a legacy CodexPoolConfig into a unified AccountPoolsConfig.
func FromLegacyCodexConfig(codexCfg config.CodexPoolConfig) config.AccountPoolsConfig {
	pools := *config.DefaultAccountPools()
	cp := config.ProviderPoolConfig{
		AutoDiscover: codexCfg.AutoDiscover,
		Strategy:     StrategyPriority,
	}
	for _, a := range codexCfg.Accounts {
		cp.Accounts = append(cp.Accounts, config.ProviderAccountConfig{
			ID:       a.ID,
			Label:    a.Label,
			Home:     a.Home,
			Priority: a.Priority,
			Enabled:  a.Enabled,
		})
	}
	pools.Codex = &cp
	return pools
}

func normalizePoolsConfig(cfg config.AccountPoolsConfig) config.AccountPoolsConfig {
	fix := func(p *config.ProviderPoolConfig) *config.ProviderPoolConfig {
		if p == nil {
			return config.DefaultProviderPool()
		}
		cp := *p
		if cp.Strategy != StrategyRoundRobin {
			cp.Strategy = StrategyPriority
		}
		if len(p.Accounts) > 0 {
			cp.Accounts = append([]config.ProviderAccountConfig(nil), p.Accounts...)
		}
		return &cp
	}
	return config.AccountPoolsConfig{
		Codex:  fix(cfg.Codex),
		Claude: fix(cfg.Claude),
		Gemini: fix(cfg.Gemini),
		GLM:    fix(cfg.GLM),
	}
}

func (p *Pool) providerCfg(provider string) config.ProviderPoolConfig {
	switch config.NormalizePoolProvider(provider) {
	case "codex":
		if p.cfg.Codex != nil {
			return *p.cfg.Codex
		}
	case "claude":
		if p.cfg.Claude != nil {
			return *p.cfg.Claude
		}
	case "gemini":
		if p.cfg.Gemini != nil {
			return *p.cfg.Gemini
		}
	case "glm":
		if p.cfg.GLM != nil {
			return *p.cfg.GLM
		}
	}
	return *config.DefaultProviderPool()
}

func healthKey(provider, accountID string) string {
	return config.NormalizePoolProvider(provider) + ":" + strings.TrimSpace(accountID)
}

func displayPath(absPath, userHome string) string {
	if strings.TrimSpace(absPath) == "" {
		return ""
	}
	clean := filepath.Clean(absPath)
	if userHome != "" {
		uh := filepath.Clean(userHome)
		if rel, err := filepath.Rel(uh, clean); err == nil && !strings.HasPrefix(rel, "..") {
			if rel == "." {
				return "~"
			}
			return "~/" + filepath.ToSlash(rel)
		}
	}
	return filepath.Base(clean)
}

func expandWithUserHome(raw, userHome string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if (raw == "~" || strings.HasPrefix(raw, "~/")) && userHome != "" {
		if raw == "~" {
			return userHome
		}
		return filepath.Join(userHome, raw[2:])
	}
	return config.ExpandHome(raw)
}

// SanitizeAccountID normalizes an account identifier into safe lowercase [a-z0-9_-].
func SanitizeAccountID(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var sb strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('-')
		}
	}
	out := strings.Trim(sb.String(), "-")
	if out == "" {
		return "account"
	}
	return out
}

func isValidCodexHome(dir string) bool {
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		return false
	}
	for _, marker := range []string{"auth.json", "config.toml", "sessions", "version.json"} {
		if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
			return true
		}
	}
	return false
}

func isValidClaudeDir(dir string) bool {
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		return false
	}
	for _, marker := range []string{".credentials.json", ".claude.json", "settings.json", "settings.local.json", "projects", "sessions"} {
		if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
			return true
		}
	}
	return false
}

// isSignedInGeminiHome verifies an isolated AGY/Gemini home contains a non-empty OAuth token file
// so newly created unsigned-in Persona agy-profiles slots are never falsely registered as healthy.
func isSignedInGeminiHome(homeDir string) bool {
	geminiDir := filepath.Join(homeDir, ".gemini")
	for _, rel := range []string{
		"jetski-standalone-oauth-token-unified",
		filepath.Join("antigravity-cli", "antigravity-oauth-token-unified"),
	} {
		info, err := os.Stat(filepath.Join(geminiDir, rel))
		if err == nil && !info.IsDir() && info.Size() > 0 {
			return true
		}
	}
	return false
}

func isSafePersonaProfileID(id string) bool {
	if id == "" || id == "." || id == ".." || id == "default" || id == "native" {
		return false
	}
	if strings.HasPrefix(id, ".") || strings.ContainsAny(id, `/\`) {
		return false
	}
	return filepath.Base(id) == id
}

func isValidGeminiHome(homeDir string) bool {
	geminiDir := filepath.Join(homeDir, ".gemini")
	fi, err := os.Stat(geminiDir)
	if err != nil || !fi.IsDir() {
		return false
	}
	for _, marker := range []string{"jetski-standalone-oauth-token-unified", "antigravity", "antigravity-cli", "config"} {
		if _, err := os.Stat(filepath.Join(geminiDir, marker)); err == nil {
			return true
		}
	}
	return false
}

// inspectGLMSettings validates a GLM Claude settings JSON file and returns a non-secret key fingerprint for dedup.
func inspectGLMSettings(path string) (fingerprint string, baseURL string, model string, ok bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() > 256*1024 {
		return "", "", "", false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", "", "", false
	}
	var doc struct {
		Env map[string]string `json:"env"`
	}
	if json.Unmarshal(raw, &doc) != nil || len(doc.Env) == 0 {
		return "", "", "", false
	}
	baseURL = strings.TrimSpace(doc.Env["ANTHROPIC_BASE_URL"])
	lowURL := strings.ToLower(baseURL)
	if lowURL != "" && !strings.Contains(lowURL, "bigmodel.cn") && !strings.Contains(lowURL, "z.ai") && !strings.Contains(lowURL, "glm") {
		return "", "", "", false
	}
	token := strings.TrimSpace(doc.Env["ANTHROPIC_AUTH_TOKEN"])
	if token == "" {
		token = strings.TrimSpace(doc.Env["ANTHROPIC_API_KEY"])
	}
	if token == "" {
		return "", "", "", false
	}
	sum := sha256.Sum256([]byte(baseURL + "\x00" + token))
	model = strings.TrimSpace(doc.Env["ANTHROPIC_MODEL"])
	return hex.EncodeToString(sum[:8]), baseURL, model, true
}

func (p *Pool) discoverProviderAccounts(provider string) []AccountState {
	prov := config.NormalizePoolProvider(provider)
	if prov == "" {
		return nil
	}
	pcfg := p.providerCfg(prov)

	seenID := map[string]bool{}
	seenSource := map[string]bool{}
	seenGLMFingerprint := map[string]bool{}
	var accounts []AccountState

	addAcc := func(a AccountState) {
		a.Provider = prov
		if strings.TrimSpace(a.ID) == "" {
			a.ID = prov + "-" + SanitizeAccountID(a.DisplaySource)
		}
		if seenID[a.ID] {
			return
		}
		sourceKey := a.AuthMode + "|" + a.Home + "|" + a.SettingsFile + "|" + a.SecretKey
		if sourceKey != "default|||" && seenSource[sourceKey] {
			return
		}
		seenID[a.ID] = true
		if sourceKey != "default|||" {
			seenSource[sourceKey] = true
		}
		if a.Label == "" {
			a.Label = a.ID
		}
		if a.DisplaySource == "" {
			switch {
			case a.Home != "":
				a.DisplaySource = displayPath(a.Home, p.userHome)
			case a.SettingsFile != "":
				a.DisplaySource = displayPath(a.SettingsFile, p.userHome)
			case a.SecretKey != "":
				a.DisplaySource = "vault:" + a.SecretKey
			default:
				a.DisplaySource = "default"
			}
		}
		a.DisplayHome = a.DisplaySource
		accounts = append(accounts, a)
	}

	// 1. Explicitly configured accounts first (highest priority).
	for idx, cfgAcc := range pcfg.Accounts {
		prio := cfgAcc.Priority
		if prio <= 0 {
			prio = idx + 1
		}
		home := ""
		if strings.TrimSpace(cfgAcc.Home) != "" {
			home = filepath.Clean(expandWithUserHome(cfgAcc.Home, p.userHome))
		}
		settingsFile := ""
		if strings.TrimSpace(cfgAcc.SettingsFile) != "" {
			settingsFile = filepath.Clean(expandWithUserHome(cfgAcc.SettingsFile, p.userHome))
		}
		secretKey := strings.TrimSpace(cfgAcc.SecretKey)
		authMode := "default"
		switch {
		case settingsFile != "":
			authMode = "settings"
			if prov == "glm" {
				if fp, _, _, ok := inspectGLMSettings(settingsFile); ok && fp != "" {
					seenGLMFingerprint[fp] = true
				}
			}
		case secretKey != "":
			authMode = "vault_key"
		case home != "":
			authMode = "dir"
		}
		id := strings.TrimSpace(cfgAcc.ID)
		if id == "" {
			id = fmt.Sprintf("%s-%d", prov, idx+1)
		}
		addAcc(AccountState{
			ID:           id,
			Label:        strings.TrimSpace(cfgAcc.Label),
			AuthMode:     authMode,
			Home:         home,
			SettingsFile: settingsFile,
			SecretKey:    secretKey,
			BaseURL:      strings.TrimSpace(cfgAcc.BaseURL),
			Model:        strings.TrimSpace(cfgAcc.Model),
			Launcher:     strings.TrimSpace(cfgAcc.Launcher),
			Priority:     prio,
			Enabled:      cfgAcc.Enabled,
		})
	}

	// 2. Local auto-discovery when enabled.
	if pcfg.AutoDiscover && p.userHome != "" {
		switch prov {
		case "codex":
			p.discoverCodex(addAcc)
		case "claude":
			p.discoverClaude(addAcc)
		case "gemini":
			p.discoverGemini(addAcc)
		case "glm":
			p.discoverGLM(addAcc, seenGLMFingerprint)
		}
	}

	sort.SliceStable(accounts, func(i, j int) bool {
		if accounts[i].Priority != accounts[j].Priority {
			return accounts[i].Priority < accounts[j].Priority
		}
		return accounts[i].ID < accounts[j].ID
	})
	return accounts
}

func (p *Pool) discoverCodex(addAcc func(AccountState)) {
	entries, err := os.ReadDir(p.userHome)
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if name == ".codex" || strings.HasPrefix(name, ".codex-") {
			if isValidCodexHome(filepath.Join(p.userHome, name)) {
				names = append(names, name)
			}
		}
	}
	sort.Slice(names, func(i, j int) bool {
		if names[i] == ".codex" {
			return true
		}
		if names[j] == ".codex" {
			return false
		}
		return names[i] < names[j]
	})
	for idx, name := range names {
		id := "codex-primary"
		label := "Codex 主号（.codex）"
		if name != ".codex" {
			suffix := strings.TrimPrefix(name, ".codex-")
			id = "codex-" + SanitizeAccountID(suffix)
			label = fmt.Sprintf("Codex 备号（%s）", name)
		}
		addAcc(AccountState{
			ID:             id,
			Label:          label,
			AuthMode:       "dir",
			Home:           filepath.Join(p.userHome, name),
			Priority:       100 + idx,
			Enabled:        true,
			AutoDiscovered: true,
		})
	}
}

func (p *Pool) discoverClaude(addAcc func(AccountState)) {
	type cand struct {
		id, label, dir string
		prio           int
	}
	var cands []cand
	entries, err := os.ReadDir(p.userHome)
	if err == nil {
		var names []string
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			name := e.Name()
			if name == ".claude" || strings.HasPrefix(name, ".claude-") {
				dir := filepath.Join(p.userHome, name)
				if isValidClaudeDir(dir) || (name == ".claude" && fileExists(filepath.Join(p.userHome, ".claude.json"))) {
					names = append(names, name)
				}
			}
		}
		sort.Slice(names, func(i, j int) bool {
			if names[i] == ".claude" {
				return true
			}
			if names[j] == ".claude" {
				return false
			}
			return names[i] < names[j]
		})
		for idx, name := range names {
			id := "claude-primary"
			label := "Claude 主号（.claude）"
			if name != ".claude" {
				suffix := strings.TrimPrefix(name, ".claude-")
				id = "claude-" + SanitizeAccountID(suffix)
				label = fmt.Sprintf("Claude 备号（%s）", name)
			}
			cands = append(cands, cand{id: id, label: label, dir: filepath.Join(p.userHome, name), prio: 100 + idx})
		}
	}
	// Also scan studioHome/accounts/claude/*
	if subEntries, err := os.ReadDir(filepath.Join(p.studioHome, "accounts", "claude")); err == nil {
		sort.Slice(subEntries, func(i, j int) bool { return subEntries[i].Name() < subEntries[j].Name() })
		for idx, e := range subEntries {
			if !e.IsDir() {
				continue
			}
			dir := filepath.Join(p.studioHome, "accounts", "claude", e.Name())
			if isValidClaudeDir(dir) {
				cands = append(cands, cand{
					id:    "claude-" + SanitizeAccountID(e.Name()),
					label: fmt.Sprintf("Claude 备号（%s）", e.Name()),
					dir:   dir,
					prio:  150 + idx,
				})
			}
		}
	}
	for _, c := range cands {
		addAcc(AccountState{
			ID:             c.id,
			Label:          c.label,
			AuthMode:       "dir",
			Home:           c.dir,
			Priority:       c.prio,
			Enabled:        true,
			AutoDiscovered: true,
		})
	}
}

func (p *Pool) discoverGemini(addAcc func(AccountState)) {
	// Primary default AGY/Gemini home (empty Home means inherit user default HOME without overriding).
	if isValidGeminiHome(p.userHome) {
		addAcc(AccountState{
			ID:             "gemini-primary",
			Label:          "Gemini/AGY 主号（默认）",
			AuthMode:       "default",
			Home:           "",
			DisplaySource:  "~/.gemini",
			Launcher:       "agy",
			Priority:       100,
			Enabled:        true,
			AutoDiscovered: true,
		})
	}
	nextPrio := p.discoverPersonaAgyProfiles(addAcc, 101)
	scanRoots := []string{
		filepath.Join(p.userHome, ".agy-accounts"),
		filepath.Join(p.studioHome, "accounts", "gemini"),
	}
	for _, root := range scanRoots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			dir := filepath.Join(root, e.Name())
			if !isValidGeminiHome(dir) {
				continue
			}
			addAcc(AccountState{
				ID:             "gemini-" + SanitizeAccountID(e.Name()),
				Label:          fmt.Sprintf("Gemini/AGY 备号（%s）", e.Name()),
				AuthMode:       "dir",
				Home:           dir,
				Priority:       nextPrio,
				Enabled:        true,
				AutoDiscovered: true,
			})
			nextPrio++
		}
	}
	// Also scan top-level ~/.agy-* isolated homes containing .gemini/
	if entries, err := os.ReadDir(p.userHome); err == nil {
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			name := e.Name()
			if !strings.HasPrefix(name, ".agy-") || name == ".agy-accounts" {
				continue
			}
			dir := filepath.Join(p.userHome, name)
			if !isValidGeminiHome(dir) {
				continue
			}
			suffix := strings.TrimPrefix(name, ".agy-")
			addAcc(AccountState{
				ID:             "gemini-" + SanitizeAccountID(suffix),
				Label:          fmt.Sprintf("Gemini/AGY 备号（%s）", name),
				AuthMode:       "dir",
				Home:           dir,
				Priority:       nextPrio,
				Enabled:        true,
				AutoDiscovered: true,
			})
			nextPrio++
		}
	}
}

func (p *Pool) discoverPersonaAgyProfiles(addAcc func(AccountState), startPrio int) int {
	profilesRoot := filepath.Join(p.userHome, ".persona", "agy-profiles")
	type meta struct {
		id          string
		displayName string
		enabled     bool
		priority    int
	}
	byID := map[string]meta{}

	if raw, err := os.ReadFile(filepath.Join(profilesRoot, "profiles.json")); err == nil && len(raw) > 0 {
		var entries []struct {
			ID          string `json:"id"`
			DisplayName string `json:"display_name"`
			Enabled     *bool  `json:"enabled"`
			Priority    int    `json:"priority"`
		}
		if json.Unmarshal(raw, &entries) == nil {
			for _, e := range entries {
				id := strings.TrimSpace(e.ID)
				if !isSafePersonaProfileID(id) {
					continue
				}
				enabled := true
				if e.Enabled != nil {
					enabled = *e.Enabled
				}
				byID[id] = meta{
					id:          id,
					displayName: strings.TrimSpace(e.DisplayName),
					enabled:     enabled,
					priority:    e.Priority,
				}
			}
		}
	}
	if dirEntries, err := os.ReadDir(profilesRoot); err == nil {
		for _, e := range dirEntries {
			if !e.IsDir() {
				continue
			}
			id := strings.TrimSpace(e.Name())
			if !isSafePersonaProfileID(id) {
				continue
			}
			if _, exists := byID[id]; !exists {
				byID[id] = meta{id: id, enabled: true, priority: 1000}
			}
		}
	}
	if len(byID) == 0 {
		return startPrio
	}
	ordered := make([]meta, 0, len(byID))
	for _, m := range byID {
		ordered = append(ordered, m)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].priority != ordered[j].priority {
			return ordered[i].priority < ordered[j].priority
		}
		return ordered[i].id < ordered[j].id
	})

	nextPrio := startPrio
	for _, prof := range ordered {
		homeDir := filepath.Join(profilesRoot, prof.id, "home")
		if !isSignedInGeminiHome(homeDir) {
			continue
		}
		sanitized := SanitizeAccountID(prof.id)
		accID := "gemini-" + sanitized
		if sanitized == "primary" {
			accID = "gemini-agy-primary"
		}
		label := fmt.Sprintf("Gemini/AGY 备号（agy@%s）", prof.id)
		if prof.displayName != "" {
			label = fmt.Sprintf("%s（agy@%s）", prof.displayName, prof.id)
		}
		addAcc(AccountState{
			ID:             accID,
			Label:          label,
			AuthMode:       "dir",
			Home:           homeDir,
			Launcher:       "agy@" + prof.id,
			Priority:       nextPrio,
			Enabled:        prof.enabled,
			AutoDiscovered: true,
		})
		nextPrio++
	}
	return nextPrio
}

func (p *Pool) discoverGLM(addAcc func(AccountState), seenFP map[string]bool) {
	type cand struct {
		id, label, path, launcher string
		prio                      int
	}
	var cands []cand
	// 1. Primary Persona GLM launcher settings first.
	personaSettingsDir := filepath.Join(p.userHome, ".persona", "launcher-settings")
	primaryFile := filepath.Join(personaSettingsDir, "glm-settings.json")
	if fileExists(primaryFile) {
		cands = append(cands, cand{id: "glm-primary", label: "GLM 主号（Persona）", path: primaryFile, launcher: "glm", prio: 100})
	}
	// 2. Additional distinct GLM settings files under ~/.persona/launcher-settings/glm*.json
	if entries, err := os.ReadDir(personaSettingsDir); err == nil {
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for idx, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if !strings.HasPrefix(name, "glm") || !strings.HasSuffix(name, ".json") {
				continue
			}
			// Skip known Persona internal mirror settings of the primary launcher.
			if name == "glm-settings.json" || name == "glm-auth-settings.json" || name == "glm-check-settings.json" || name == "glm-env-settings.json" {
				continue
			}
			stem := strings.TrimSuffix(name, ".json")
			stem = strings.TrimSuffix(stem, "-settings")
			cands = append(cands, cand{
				id:       "glm-" + SanitizeAccountID(strings.TrimPrefix(stem, "glm-")),
				label:    fmt.Sprintf("GLM 备号（%s）", stem),
				path:     filepath.Join(personaSettingsDir, name),
				launcher: stem,
				prio:     110 + idx,
			})
		}
	}
	// 3. Dedicated Studio GLM account settings under studioHome/accounts/glm/*.json
	glmDir := filepath.Join(p.studioHome, "accounts", "glm")
	if entries, err := os.ReadDir(glmDir); err == nil {
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for idx, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			stem := strings.TrimSuffix(e.Name(), ".json")
			cands = append(cands, cand{
				id:    "glm-" + SanitizeAccountID(stem),
				label: fmt.Sprintf("GLM 备号（%s）", stem),
				path:  filepath.Join(glmDir, e.Name()),
				prio:  140 + idx,
			})
		}
	}
	for _, c := range cands {
		fp, baseURL, model, ok := inspectGLMSettings(c.path)
		if !ok {
			continue
		}
		if fp != "" && seenFP[fp] {
			continue
		}
		if fp != "" {
			seenFP[fp] = true
		}
		addAcc(AccountState{
			ID:             c.id,
			Label:          c.label,
			AuthMode:       "settings",
			SettingsFile:   c.path,
			BaseURL:        baseURL,
			Model:          model,
			Launcher:       c.launcher,
			Priority:       c.prio,
			Enabled:        true,
			AutoDiscovered: true,
		})
	}
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func (p *Pool) loadDiskLocked() diskState {
	st := diskState{Health: map[string]persistedHealth{}}
	if raw, err := os.ReadFile(p.path); err == nil && len(raw) > 0 {
		_ = json.Unmarshal(raw, &st)
		if st.Health == nil {
			st.Health = map[string]persistedHealth{}
		}
	}
	// Backwards-compatible fold of legacy codex-pool.json health if not yet present in account-pool.json.
	if raw, err := os.ReadFile(p.legacyCodexPath); err == nil && len(raw) > 0 {
		var legacy diskState
		if json.Unmarshal(raw, &legacy) == nil {
			for id, h := range legacy.Health {
				k := healthKey("codex", id)
				if _, exists := st.Health[k]; !exists {
					st.Health[k] = h
				}
			}
		}
	}
	return st
}

func (p *Pool) saveDiskLocked(st diskState, mirrorCodex bool) error {
	if err := atomicWriteJSON(p.path, st); err != nil {
		return err
	}
	if mirrorCodex {
		legacy := diskState{Health: map[string]persistedHealth{}}
		for k, h := range st.Health {
			if strings.HasPrefix(k, "codex:") {
				legacy.Health[strings.TrimPrefix(k, "codex:")] = h
			}
		}
		_ = atomicWriteJSON(p.legacyCodexPath, legacy)
	}
	return nil
}

func atomicWriteJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d.%d", path, os.Getpid(), time.Now().UnixNano())
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	_ = f.Sync()
	_ = f.Close()
	_ = os.Chmod(tmp, 0o600)
	return os.Rename(tmp, path)
}

func mergeHealth(provider string, accounts []AccountState, disk diskState, now time.Time) []AccountState {
	out := make([]AccountState, 0, len(accounts))
	for _, a := range accounts {
		if h, ok := disk.Health[healthKey(provider, a.ID)]; ok {
			a.CooldownUntil = h.CooldownUntil
			a.LastErrorKind = h.LastErrorKind
			a.LastError = h.LastError
			a.Failures = h.Failures
			a.Successes = h.Successes
			a.LastUsedAt = h.LastUsedAt
		}
		if a.Enabled {
			if a.CooldownUntil != nil && a.CooldownUntil.After(now) {
				a.Healthy = false
				a.CooldownRemainS = int(a.CooldownUntil.Sub(now).Seconds())
				if a.CooldownRemainS < 1 {
					a.CooldownRemainS = 1
				}
			} else {
				a.Healthy = true
				a.CooldownRemainS = 0
				a.CooldownUntil = nil
			}
		} else {
			a.Healthy = false
		}
		out = append(out, a)
	}
	return out
}

// SnapshotProvider returns sanitized live health for one provider (or alias such as agy).
func (p *Pool) SnapshotProvider(provider string, now time.Time) ProviderSnapshot {
	prov := config.NormalizePoolProvider(provider)
	if now.IsZero() {
		now = time.Now().UTC()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	lf, err := lockFile(p.lockPath, false)
	if err == nil {
		defer unlockFile(lf)
	}
	return p.snapshotProviderLocked(prov, p.loadDiskLocked(), now)
}

func (p *Pool) snapshotProviderLocked(prov string, disk diskState, now time.Time) ProviderSnapshot {
	pcfg := p.providerCfg(prov)
	accounts := mergeHealth(prov, p.discoverProviderAccounts(prov), disk, now)
	snap := ProviderSnapshot{
		Provider:     prov,
		DisplayName:  ProviderDisplayName(prov),
		Strategy:     pcfg.Strategy,
		AutoDiscover: pcfg.AutoDiscover,
		Total:        len(accounts),
		Accounts:     accounts,
	}
	for _, a := range accounts {
		switch {
		case !a.Enabled:
			snap.Disabled++
		case a.Healthy:
			snap.Healthy++
		default:
			snap.Cooling++
		}
	}
	return snap
}

// SnapshotAll returns sanitized live health across codex, claude, gemini, and glm.
func (p *Pool) SnapshotAll(now time.Time) MultiSnapshot {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	lf, err := lockFile(p.lockPath, false)
	if err == nil {
		defer unlockFile(lf)
	}
	disk := p.loadDiskLocked()
	out := MultiSnapshot{
		Providers: make(map[string]ProviderSnapshot, len(AllProviders)),
	}
	for _, prov := range AllProviders {
		ps := p.snapshotProviderLocked(prov, disk, now)
		out.Providers[prov] = ps
		out.Total += ps.Total
		out.Healthy += ps.Healthy
		out.Cooling += ps.Cooling
		out.Disabled += ps.Disabled
	}
	return out
}

// SelectOrdered returns candidate accounts for provider ordered according to its strategy (priority or round_robin).
func (p *Pool) SelectOrdered(provider string, now time.Time, allowCooledFallback bool) []AccountState {
	snap := p.SnapshotProvider(provider, now)
	var healthy, cooling []AccountState
	for _, a := range snap.Accounts {
		if !a.Enabled {
			continue
		}
		if a.Healthy {
			healthy = append(healthy, a)
		} else {
			cooling = append(cooling, a)
		}
	}
	if snap.Strategy == StrategyRoundRobin {
		sort.SliceStable(healthy, func(i, j int) bool {
			li, lj := healthy[i].LastUsedAt, healthy[j].LastUsedAt
			if li == nil && lj != nil {
				return true
			}
			if li != nil && lj == nil {
				return false
			}
			if li != nil && lj != nil && !li.Equal(*lj) {
				return li.Before(*lj)
			}
			if healthy[i].Priority != healthy[j].Priority {
				return healthy[i].Priority < healthy[j].Priority
			}
			return healthy[i].ID < healthy[j].ID
		})
	} else {
		sort.SliceStable(healthy, func(i, j int) bool {
			if healthy[i].Priority != healthy[j].Priority {
				return healthy[i].Priority < healthy[j].Priority
			}
			if healthy[i].Failures != healthy[j].Failures {
				return healthy[i].Failures < healthy[j].Failures
			}
			return healthy[i].ID < healthy[j].ID
		})
	}
	if !allowCooledFallback {
		return healthy
	}
	sort.SliceStable(cooling, func(i, j int) bool {
		return cooling[i].CooldownRemainS < cooling[j].CooldownRemainS
	})
	return append(healthy, cooling...)
}

// RecordSuccess clears cooldown/failure count for provider+accountID and updates LastUsedAt (driving round-robin fairness).
func (p *Pool) RecordSuccess(provider, accountID string, now time.Time) error {
	prov := config.NormalizePoolProvider(provider)
	if prov == "" || strings.TrimSpace(accountID) == "" {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	lf, err := lockFile(p.lockPath, true)
	if err != nil {
		return err
	}
	defer unlockFile(lf)
	st := p.loadDiskLocked()
	k := healthKey(prov, accountID)
	h := st.Health[k]
	h.CooldownUntil = nil
	h.LastErrorKind = ""
	h.LastError = ""
	h.Failures = 0
	h.Successes++
	t := now.UTC()
	h.LastUsedAt = &t
	st.Health[k] = h
	return p.saveDiskLocked(st, prov == "codex")
}

// RecordFailure classifies errText and puts provider+accountID into differentiated progressive cooldown.
func (p *Pool) RecordFailure(provider, accountID, errText string, now time.Time) (ErrorKind, time.Time, error) {
	prov := config.NormalizePoolProvider(provider)
	if prov == "" || strings.TrimSpace(accountID) == "" {
		return ErrorTemporary, time.Time{}, errors.New("empty provider or account id")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	kind := ClassifyError(errText)

	p.mu.Lock()
	defer p.mu.Unlock()
	lf, err := lockFile(p.lockPath, true)
	if err != nil {
		return kind, now.UTC().Add(CooldownDuration(kind)), err
	}
	defer unlockFile(lf)
	st := p.loadDiskLocked()
	k := healthKey(prov, accountID)
	h := st.Health[k]
	h.Failures++
	until := now.UTC().Add(CooldownDurationForFailures(kind, h.Failures))
	h.CooldownUntil = &until
	h.LastErrorKind = kind
	h.LastError = extractErrorSnippet(errText)
	t := now.UTC()
	h.LastUsedAt = &t
	st.Health[k] = h
	return kind, until, p.saveDiskLocked(st, prov == "codex")
}

// ResetCooldown clears cooldown for one account, one provider (accountID=="" or "all"), or all providers (provider=="" or "all").
func (p *Pool) ResetCooldown(provider, accountID string) error {
	prov := config.NormalizePoolProvider(provider)
	allProviders := strings.TrimSpace(provider) == "" || strings.EqualFold(strings.TrimSpace(provider), "all")
	allAccounts := strings.TrimSpace(accountID) == "" || strings.EqualFold(strings.TrimSpace(accountID), "all")

	p.mu.Lock()
	defer p.mu.Unlock()
	lf, err := lockFile(p.lockPath, true)
	if err != nil {
		return err
	}
	defer unlockFile(lf)
	st := p.loadDiskLocked()
	clearEntry := func(k string, h persistedHealth) {
		h.CooldownUntil = nil
		h.LastErrorKind = ""
		h.LastError = ""
		h.Failures = 0
		st.Health[k] = h
	}
	touchedCodex := false
	for k, h := range st.Health {
		if allProviders {
			if allAccounts || strings.HasSuffix(k, ":"+accountID) {
				clearEntry(k, h)
				if strings.HasPrefix(k, "codex:") {
					touchedCodex = true
				}
			}
			continue
		}
		if prov != "" && strings.HasPrefix(k, prov+":") {
			if allAccounts || k == healthKey(prov, accountID) {
				clearEntry(k, h)
				if prov == "codex" {
					touchedCodex = true
				}
			}
		}
	}
	return p.saveDiskLocked(st, touchedCodex || allProviders || prov == "codex")
}

// FormatSummary renders a concise multi-provider pool status line for digests and CLI summaries.
func FormatSummary(snap MultiSnapshot) string {
	var parts []string
	for _, prov := range AllProviders {
		ps, ok := snap.Providers[prov]
		if !ok || ps.Total == 0 {
			continue
		}
		short := strings.ToUpper(prov)
		switch prov {
		case "codex":
			short = "Codex"
		case "claude":
			short = "Claude"
		case "gemini":
			short = "Gemini"
		case "glm":
			short = "GLM"
		}
		parts = append(parts, fmt.Sprintf("%s %d/%d", short, ps.Healthy, ps.Total))
	}
	return strings.Join(parts, " · ")
}

// ReplaceEnv returns a copy of env with key set to val, removing any duplicate entries of key.
func ReplaceEnv(env []string, key, val string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, prefix+val)
}

// MaterializeGLMSettings returns a settings JSON path suitable for `claude --settings <path> --setting-sources ""`.
// For vault-backed GLM API keys, it writes a transient 0600 file in a temp dir and returns a cleanup callback.
func MaterializeGLMSettings(acc AccountState, vault *secrets.Vault) (settingsPath string, cleanup func(), err error) {
	noop := func() {}
	if strings.TrimSpace(acc.SettingsFile) != "" {
		if !fileExists(acc.SettingsFile) {
			return "", noop, fmt.Errorf("GLM settings file not found: %s", acc.DisplaySource)
		}
		return acc.SettingsFile, noop, nil
	}
	if strings.TrimSpace(acc.SecretKey) == "" {
		return "", noop, errors.New("GLM account missing settings_file and secret_key")
	}
	if vault == nil {
		return "", noop, errors.New("secrets vault unavailable for GLM account")
	}
	apiKey, err := vault.Get(acc.SecretKey)
	if err != nil || strings.TrimSpace(apiKey) == "" {
		return "", noop, fmt.Errorf("GLM secret %q not configured in vault", acc.SecretKey)
	}
	baseURL := strings.TrimSpace(acc.BaseURL)
	if baseURL == "" {
		baseURL = DefaultGLMBaseURL
	}
	model := strings.TrimSpace(acc.Model)
	if model == "" {
		model = "glm-5.4"
	}
	dir, err := os.MkdirTemp("", "persona-glm-settings-")
	if err != nil {
		return "", noop, err
	}
	_ = os.Chmod(dir, 0o700)
	payload := map[string]any{
		"disableAllHooks": true,
		"enableArtifact":  false,
		"env": map[string]string{
			"ANTHROPIC_API_KEY":                        apiKey,
			"ANTHROPIC_AUTH_TOKEN":                     apiKey,
			"ANTHROPIC_BASE_URL":                       baseURL,
			"ANTHROPIC_MODEL":                          model,
			"ANTHROPIC_SMALL_FAST_MODEL":               "glm-5.3-flash",
			"ANTHROPIC_DEFAULT_SONNET_MODEL":           model,
			"ANTHROPIC_DEFAULT_OPUS_MODEL":             model,
			"ANTHROPIC_DEFAULT_HAIKU_MODEL":            "glm-5.3-flash",
			"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
			"CLAUDE_CODE_DISABLE_REFUSAL_FALLBACK":     "1",
		},
	}
	b, err := json.Marshal(payload)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", noop, err
	}
	p := filepath.Join(dir, "glm-settings.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", noop, err
	}
	return p, func() { _ = os.RemoveAll(dir) }, nil
}

// ResolveVaultSecret retrieves a transient API key from vault when acc.SecretKey is set.
func ResolveVaultSecret(acc AccountState, vault *secrets.Vault) (string, error) {
	if strings.TrimSpace(acc.SecretKey) == "" {
		return "", nil
	}
	if vault == nil {
		return "", errors.New("secrets vault unavailable")
	}
	val, err := vault.Get(acc.SecretKey)
	if err != nil || strings.TrimSpace(val) == "" {
		return "", fmt.Errorf("vault secret %q unavailable", acc.SecretKey)
	}
	return strings.TrimSpace(val), nil
}
