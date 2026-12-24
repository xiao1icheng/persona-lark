// Author: xiaolicheng
package codexpool

import (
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
)

// ErrorKind classifies Codex execution errors for differentiated cooldown scheduling.
type ErrorKind string

const (
	ErrorQuota       ErrorKind = "quota"       // 30m
	ErrorAuth        ErrorKind = "auth"        // 60m
	ErrorUnavailable ErrorKind = "unavailable" // 5m
	ErrorTemporary   ErrorKind = "temporary"   // 1m
)

// CooldownDuration returns the default cooldown window for a classified error kind.
func CooldownDuration(kind ErrorKind) time.Duration {
	return CooldownDurationForFailures(kind, 1)
}

// CooldownDurationForFailures applies progressive backoff on repeated consecutive failures
// so an exhausted or persistently broken account never spins in a tight 1-minute retry loop.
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

// ClassifyError maps Codex CLI stderr/stdout errors into differentiated cooldown buckets.
func ClassifyError(errText string) ErrorKind {
	low := strings.ToLower(errText)
	for _, kw := range []string{
		"429", "rate limit", "rate_limit", "too many requests",
		"quota", "usage limit", "usage_limit", "exceeded your current quota",
		"credit balance", "out of credits", "out_of_credits", "insufficient credits",
		"insufficient_quota", "capacity limit",
		"limit reached", "weekly limit", "daily limit", "plan limit",
		"hit your usage", "hit your limit", "out of quota", "quota exhausted",
		"billing", "try again at", "resets at", "resets in", "resets on",
		"额度", "配额", "限流",
	} {
		if strings.Contains(low, kw) {
			return ErrorQuota
		}
	}
	for _, kw := range []string{
		"401", "403", "unauthorized", "forbidden", "invalid_api_key",
		"token expired", "login required", "not logged in", "authentication failed",
		"refresh token", "sign in", "re-authenticate",
	} {
		if strings.Contains(low, kw) {
			return ErrorAuth
		}
	}
	for _, kw := range []string{
		"502", "503", "504", "bad gateway", "service unavailable",
		"overloaded", "gateway timeout", "temporarily unavailable",
		"context deadline exceeded", "timed out", "connection reset",
	} {
		if strings.Contains(low, kw) {
			return ErrorUnavailable
		}
	}
	return ErrorTemporary
}

// extractErrorSnippet skips noisy Codex startup banners so LastError surfaces the actual failure line.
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
		// Prefer the tail lines where CLI error diagnostics actually appear.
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

// AccountState represents one Codex account home and its live cooldown health.
type AccountState struct {
	ID              string     `json:"id"`
	Label           string     `json:"label"`
	Home            string     `json:"home"`         // expanded path on local machine (never leaked to Lark)
	DisplayHome     string     `json:"display_home"` // redacted basename for UI/cards (e.g. ~/.codex-second)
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

// Snapshot is the sanitized telemetry view returned to Studio UI and digest cards.
type Snapshot struct {
	Total    int            `json:"total"`
	Healthy  int            `json:"healthy"`
	Cooling  int            `json:"cooling"`
	Disabled int            `json:"disabled"`
	Accounts []AccountState `json:"accounts"`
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

// Pool manages multi-account CODEX_HOME rotation with cross-process flock persistence.
type Pool struct {
	mu       sync.Mutex
	path     string
	lockPath string
	userHome string
	cfg      config.CodexPoolConfig
}

// Open opens a Codex multi-account pool persisted under studioHome/codex-pool.json.
func Open(studioHome string, cfg config.CodexPoolConfig) *Pool {
	uh, _ := os.UserHomeDir()
	return OpenWithUserHome(studioHome, uh, cfg)
}

// OpenWithUserHome allows tests to isolate userHome discovery cleanly.
func OpenWithUserHome(studioHome, userHome string, cfg config.CodexPoolConfig) *Pool {
	if strings.TrimSpace(studioHome) == "" {
		studioHome = config.DefaultHome()
	}
	studioHome = config.ExpandHome(studioHome)
	p := filepath.Join(studioHome, "codex-pool.json")
	return &Pool{
		path:     p,
		lockPath: p + ".lock",
		userHome: strings.TrimSpace(userHome),
		cfg:      cfg,
	}
}

func displayHomePath(absHome, userHome string) string {
	clean := filepath.Clean(absHome)
	if userHome != "" {
		uh := filepath.Clean(userHome)
		if rel, err := filepath.Rel(uh, clean); err == nil && !strings.HasPrefix(rel, "..") {
			return "~/" + filepath.ToSlash(rel)
		}
	}
	return filepath.Base(clean)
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

func (p *Pool) discoverAccounts() []AccountState {
	seenHome := map[string]bool{}
	var accounts []AccountState

	addAcc := func(id, label, home string, priority int, enabled, auto bool) {
		abs := filepath.Clean(expandWithUserHome(home, p.userHome))
		if abs == "" || seenHome[abs] {
			return
		}
		seenHome[abs] = true
		if id == "" {
			id = sanitizeAccountID(filepath.Base(abs))
		}
		if label == "" {
			label = id
		}
		accounts = append(accounts, AccountState{
			ID:             id,
			Label:          label,
			Home:           abs,
			DisplayHome:    displayHomePath(abs, p.userHome),
			Priority:       priority,
			Enabled:        enabled,
			AutoDiscovered: auto,
		})
	}

	for idx, a := range p.cfg.Accounts {
		prio := a.Priority
		if prio <= 0 {
			prio = idx + 1
		}
		addAcc(a.ID, a.Label, a.Home, prio, a.Enabled, false)
	}

	if p.cfg.AutoDiscover && p.userHome != "" {
		entries, err := os.ReadDir(p.userHome)
		if err == nil {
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
					id = "codex-" + sanitizeAccountID(suffix)
					label = fmt.Sprintf("Codex 备号（%s）", name)
				}
				addAcc(id, label, filepath.Join(p.userHome, name), 100+idx, true, true)
			}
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

func expandWithUserHome(p, userHome string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if (p == "~" || strings.HasPrefix(p, "~/")) && userHome != "" {
		if p == "~" {
			return userHome
		}
		return filepath.Join(userHome, p[2:])
	}
	return config.ExpandHome(p)
}

func sanitizeAccountID(s string) string {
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
		return "codex"
	}
	return out
}

func (p *Pool) loadDiskLocked() diskState {
	st := diskState{Health: map[string]persistedHealth{}}
	raw, err := os.ReadFile(p.path)
	if err != nil || len(raw) == 0 {
		return st
	}
	_ = json.Unmarshal(raw, &st)
	if st.Health == nil {
		st.Health = map[string]persistedHealth{}
	}
	return st
}

func (p *Pool) saveDiskLocked(st diskState) error {
	if err := os.MkdirAll(filepath.Dir(p.path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d.%d", p.path, os.Getpid(), time.Now().UnixNano())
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
	return os.Rename(tmp, p.path)
}

func mergeHealth(accounts []AccountState, disk diskState, now time.Time) []AccountState {
	out := make([]AccountState, 0, len(accounts))
	for _, a := range accounts {
		if h, ok := disk.Health[a.ID]; ok {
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

// Snapshot returns sanitized live health of all discovered/configured Codex accounts.
func (p *Pool) Snapshot(now time.Time) Snapshot {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	lf, err := lockFile(p.lockPath, false)
	if err == nil {
		defer unlockFile(lf)
	}
	accounts := mergeHealth(p.discoverAccounts(), p.loadDiskLocked(), now)
	snap := Snapshot{
		Total:    len(accounts),
		Accounts: accounts,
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

// SelectOrdered returns candidate accounts ordered with healthy accounts first (by priority, then fewest failures).
// Cooled accounts are appended only when allowCooledFallback is true (ordered by soonest cooldown expiry).
func (p *Pool) SelectOrdered(now time.Time, allowCooledFallback bool) []AccountState {
	snap := p.Snapshot(now)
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
	sort.SliceStable(healthy, func(i, j int) bool {
		if healthy[i].Priority != healthy[j].Priority {
			return healthy[i].Priority < healthy[j].Priority
		}
		if healthy[i].Failures != healthy[j].Failures {
			return healthy[i].Failures < healthy[j].Failures
		}
		return healthy[i].ID < healthy[j].ID
	})
	if !allowCooledFallback {
		return healthy
	}
	sort.SliceStable(cooling, func(i, j int) bool {
		return cooling[i].CooldownRemainS < cooling[j].CooldownRemainS
	})
	return append(healthy, cooling...)
}

// RecordSuccess clears any cooldown/failure count for accountID and increments success telemetry.
func (p *Pool) RecordSuccess(accountID string, now time.Time) error {
	if strings.TrimSpace(accountID) == "" {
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
	h := st.Health[accountID]
	h.CooldownUntil = nil
	h.LastErrorKind = ""
	h.LastError = ""
	h.Failures = 0
	h.Successes++
	t := now.UTC()
	h.LastUsedAt = &t
	st.Health[accountID] = h
	return p.saveDiskLocked(st)
}

// RecordFailure classifies errText and puts accountID into differentiated progressive cooldown.
func (p *Pool) RecordFailure(accountID, errText string, now time.Time) (ErrorKind, time.Time, error) {
	if strings.TrimSpace(accountID) == "" {
		return ErrorTemporary, time.Time{}, errors.New("empty account id")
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
	h := st.Health[accountID]
	h.Failures++
	until := now.UTC().Add(CooldownDurationForFailures(kind, h.Failures))
	h.CooldownUntil = &until
	h.LastErrorKind = kind
	h.LastError = extractErrorSnippet(errText)
	t := now.UTC()
	h.LastUsedAt = &t
	st.Health[accountID] = h
	return kind, until, p.saveDiskLocked(st)
}

// ResetCooldown clears cooldown for one account (or all accounts when accountID == "" or "all").
func (p *Pool) ResetCooldown(accountID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	lf, err := lockFile(p.lockPath, true)
	if err != nil {
		return err
	}
	defer unlockFile(lf)
	st := p.loadDiskLocked()
	if accountID == "" || strings.EqualFold(accountID, "all") {
		for k, h := range st.Health {
			h.CooldownUntil = nil
			h.LastErrorKind = ""
			h.LastError = ""
			h.Failures = 0
			st.Health[k] = h
		}
	} else if h, ok := st.Health[accountID]; ok {
		h.CooldownUntil = nil
		h.LastErrorKind = ""
		h.LastError = ""
		h.Failures = 0
		st.Health[accountID] = h
	}
	return p.saveDiskLocked(st)
}
