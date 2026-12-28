// Author: xiaolicheng
package persona

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	// ExhaustedUsedPct marks a launcher exhausted when any applicable quota window reaches >= 99.5%.
	ExhaustedUsedPct = 99.5
	// RecoveredUsedPct requires all applicable quota windows to drop below 95.0% before auto-restoring (hysteresis).
	RecoveredUsedPct = 95.0
)

var codexHomeAssignRe = regexp.MustCompile(`(?:^|[\s;])(?:export\s+)?CODEX_HOME=(?:"([^"\n]+)"|'([^'\n]+)'|([^\s'"#;]+))`)

// LauncherQuotaEval summarizes the live exhaustion/recovery judgment for a single Persona launcher.
type LauncherQuotaEval struct {
	Known        bool    `json:"known"`
	Exhausted    bool    `json:"exhausted"`
	Recovered    bool    `json:"recovered"`
	NeedsRefresh bool    `json:"needs_refresh"`
	MaxUsedPct   float64 `json:"max_used_pct"`
	ResetsAt     string  `json:"resets_at,omitempty"`
	Reason       string  `json:"reason,omitempty"`
}

// ResolveLauncherUsageMap maps Persona launcher names (lowercased keys) to their live UsageAccount.
// Handles explicit machine_launchers (e.g. agy, agy@backup1), local Codex auth.json JWT email matching
// (working around Persona v0.26.0 leaving Codex machine_launchers null), and single-account providers (e.g. glm).
func ResolveLauncherUsageMap(
	accounts []UsageAccount,
	launchers []LauncherInfo,
	userHome string,
	extraCodexHomes map[string]string,
) map[string]UsageAccount {
	out := make(map[string]UsageAccount, len(accounts))
	if len(accounts) == 0 {
		return out
	}

	// 1. Direct machine_launchers bindings from Persona Hub.
	for _, acc := range accounts {
		for _, ls := range acc.MachineLaunchers {
			for _, l := range ls {
				key := strings.ToLower(strings.TrimSpace(l))
				if key != "" {
					out[key] = acc
				}
			}
		}
	}

	// Collect Codex accounts that lacked explicit machine_launchers.
	var unmappedCodex []UsageAccount
	providerCounts := map[string]int{}
	providerSingle := map[string]UsageAccount{}
	for _, acc := range accounts {
		prov := strings.ToLower(strings.TrimSpace(acc.Provider))
		providerCounts[prov]++
		providerSingle[prov] = acc
		if len(acc.MachineLaunchers) == 0 && prov == "codex" {
			unmappedCodex = append(unmappedCodex, acc)
		}
	}

	// 2. Match Codex accounts via local CODEX_HOME/auth.json JWT email (strictly in memory).
	if len(unmappedCodex) > 0 {
		codexHomes := discoverCodexLauncherHomes(launchers, userHome, extraCodexHomes)
		// Map email -> ALL matching launcher names so duplicate backup dirs never hijack primary "codex".
		emailToLaunchers := make(map[string][]string, len(codexHomes))
		for lname, home := range codexHomes {
			if _, exists := out[lname]; exists {
				continue
			}
			if em := ReadCodexAuthEmail(home); em != "" {
				emailToLaunchers[em] = append(emailToLaunchers[em], lname)
			}
		}
		for _, acc := range unmappedCodex {
			label := strings.ToLower(strings.TrimSpace(acc.AccountLabel))
			if label == "" {
				continue
			}
			for _, lname := range emailToLaunchers[label] {
				out[lname] = acc
			}
		}
		// Single Codex launcher + single Codex account fallback if auth.json lacked email.
		if len(unmappedCodex) == 1 && len(codexHomes) == 1 {
			for lname := range codexHomes {
				if _, exists := out[lname]; !exists {
					out[lname] = unmappedCodex[0]
				}
			}
		}
	}

	// 3. Single-account provider fallback (e.g. glm, claude) when launcher name matches provider.
	registered := make(map[string]bool, len(launchers))
	for _, l := range launchers {
		if k := strings.ToLower(strings.TrimSpace(l.Name)); k != "" {
			registered[k] = true
		}
	}
	for prov, count := range providerCounts {
		if count != 1 || prov == "" || prov == "antigravity" || prov == "codex" {
			continue
		}
		acc := providerSingle[prov]
		if len(acc.MachineLaunchers) > 0 {
			continue
		}
		if len(registered) == 0 || registered[prov] {
			if _, exists := out[prov]; !exists {
				out[prov] = acc
			}
		}
	}

	return out
}

func discoverCodexLauncherHomes(launchers []LauncherInfo, userHome string, extra map[string]string) map[string]string {
	homes := make(map[string]string)
	addHome := func(launcher, dir string) {
		key := strings.ToLower(strings.TrimSpace(launcher))
		dir = expandHomeDir(dir, userHome)
		if key == "" || dir == "" {
			return
		}
		if _, exists := homes[key]; !exists {
			homes[key] = dir
		}
	}

	for lname, dir := range extra {
		addHome(lname, dir)
	}

	if userHome != "" {
		defaultDir := filepath.Join(userHome, ".codex")
		if fileExistsRegular(filepath.Join(defaultDir, "auth.json")) {
			addHome("codex", defaultDir)
		}
	}

	// Discover custom Codex launchers registered in Persona (e.g. codex-second -> ~/.codex-second).
	for _, l := range launchers {
		lname := strings.ToLower(strings.TrimSpace(l.Name))
		if lname == "" {
			continue
		}
		isCodex := strings.EqualFold(strings.TrimSpace(l.Agent), "codex") ||
			lname == "codex" ||
			strings.HasPrefix(lname, "codex-") ||
			strings.HasPrefix(lname, "codex_") ||
			strings.HasPrefix(lname, "codex@")
		if !isCodex {
			continue
		}
		if _, exists := homes[lname]; exists {
			continue
		}
		// Check ~/.local/bin/<launcher> wrapper script for explicit CODEX_HOME=...
		if userHome != "" {
			if dir := ResolveCodexHomeFromWrapper(filepath.Join(userHome, ".local", "bin", l.Name), userHome); dir != "" {
				addHome(lname, dir)
				continue
			}
			// Conventional isolated directory inside userHome: codex-second -> ~/.codex-second
			cand := filepath.Join(userHome, "."+strings.ReplaceAll(lname, "@", "-"))
			if fileExistsRegular(filepath.Join(cand, "auth.json")) {
				addHome(lname, cand)
				continue
			}
		}
		// Only fall back to host PATH lookup when running against the host userHome (prevents test isolation bleed).
		realHome, _ := os.UserHomeDir()
		if userHome == "" || (realHome != "" && filepath.Clean(userHome) == filepath.Clean(realHome)) {
			if binPath, err := exec.LookPath(l.Name); err == nil && binPath != "" {
				if dir := ResolveCodexHomeFromWrapper(binPath, userHome); dir != "" {
					addHome(lname, dir)
					continue
				}
			}
		}
	}

	// Only scan arbitrary ~/.codex-* directories when Persona's registered launchers list wasn't provided,
	// so unregistered local backup folders (e.g. ~/.codex-backup2) never pollute or shadow registered launchers.
	if len(launchers) == 0 && userHome != "" {
		if entries, err := os.ReadDir(userHome); err == nil {
			for _, e := range entries {
				if !e.IsDir() || !strings.HasPrefix(e.Name(), ".codex-") {
					continue
				}
				lname := strings.TrimPrefix(e.Name(), ".")
				dir := filepath.Join(userHome, e.Name())
				if fileExistsRegular(filepath.Join(dir, "auth.json")) {
					addHome(lname, dir)
				}
			}
		}
	}

	return homes
}

// ResolveCodexHomeFromWrapper extracts CODEX_HOME from a small shell wrapper script without executing it.
func ResolveCodexHomeFromWrapper(scriptPath, userHome string) string {
	info, err := os.Stat(scriptPath)
	if err != nil || info.IsDir() || info.Size() == 0 || info.Size() > 16*1024 {
		return ""
	}
	raw, err := os.ReadFile(scriptPath)
	if err != nil {
		return ""
	}
	// Skip binary executables (ELF / Mach-O / PE).
	for _, b := range raw[:min(len(raw), 256)] {
		if b == 0 {
			return ""
		}
	}
	m := codexHomeAssignRe.FindSubmatch(raw)
	if len(m) < 4 {
		return ""
	}
	val := string(m[1])
	if val == "" {
		val = string(m[2])
	}
	if val == "" {
		val = string(m[3])
	}
	val = strings.TrimSpace(val)
	if val == "" {
		return ""
	}
	if userHome != "" {
		val = strings.ReplaceAll(val, "$HOME", userHome)
		val = strings.ReplaceAll(val, "${HOME}", userHome)
	}
	return expandHomeDir(val, userHome)
}

// ReadCodexAuthEmail extracts the lowercased email claim from <codexHome>/auth.json's JWT id_token in memory.
// Never logs or returns raw tokens.
func ReadCodexAuthEmail(codexHome string) string {
	if strings.TrimSpace(codexHome) == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(codexHome, "auth.json"))
	if err != nil || len(raw) == 0 {
		return ""
	}
	var doc struct {
		Tokens struct {
			IDToken string `json:"id_token"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ""
	}
	parts := strings.Split(strings.TrimSpace(doc.Tokens.IDToken), ".")
	if len(parts) < 2 {
		return ""
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Email string `json:"email"`
	}
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(claims.Email))
}

func expandHomeDir(p, userHome string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		if userHome == "" {
			userHome, _ = os.UserHomeDir()
		}
		if userHome != "" {
			if p == "~" {
				return userHome
			}
			return filepath.Join(userHome, p[2:])
		}
	}
	return filepath.Clean(p)
}

func fileExistsRegular(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}

func windowAppliesToModel(provider, windowModel, modelHint string) bool {
	wm := strings.ToLower(strings.TrimSpace(windowModel))
	if wm == "" {
		return true
	}
	// Ignore MCP-only auxiliary quotas (e.g. GLM 30d MCP window).
	if wm == "mcp" || strings.Contains(wm, "mcp") {
		return false
	}
	prov := strings.ToLower(strings.TrimSpace(provider))
	mh := strings.ToLower(strings.TrimSpace(modelHint))
	if prov == "antigravity" || prov == "agy" {
		if mh != "" {
			if strings.Contains(mh, "gemini") {
				if strings.Contains(wm, "claude") || strings.Contains(wm, "gpt") {
					return false
				}
			} else if strings.Contains(mh, "claude") || strings.Contains(mh, "gpt") {
				if strings.Contains(wm, "gemini") {
					return false
				}
			}
		}
	}
	return true
}

func parseRFC3339Time(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

func modelFamilyOf(name string) string {
	low := strings.ToLower(strings.TrimSpace(name))
	switch {
	case strings.Contains(low, "gemini"):
		return "gemini"
	case strings.Contains(low, "claude"):
		return "claude"
	case strings.Contains(low, "gpt") || strings.Contains(low, "codex") || strings.HasPrefix(low, "o1") || strings.HasPrefix(low, "o3") || strings.HasPrefix(low, "o4"):
		return "openai"
	case strings.Contains(low, "glm"):
		return "glm"
	default:
		return ""
	}
}

func healthLimitAppliesToModel(health *LauncherHealthRecord, modelHint string) bool {
	if health == nil {
		return false
	}
	mh := strings.ToLower(strings.TrimSpace(modelHint))
	if mh == "" {
		return true
	}
	targetFam := modelFamilyOf(mh)
	if len(health.LimitModels) > 0 {
		for _, lm := range health.LimitModels {
			low := strings.ToLower(strings.TrimSpace(lm))
			if low == "" {
				continue
			}
			if low == mh || strings.Contains(low, mh) || strings.Contains(mh, low) {
				return true
			}
			if lf := modelFamilyOf(low); targetFam != "" && lf != "" && lf == targetFam {
				return true
			}
		}
		return false
	}
	if hm := strings.ToLower(strings.TrimSpace(health.Model)); hm != "" {
		if hm == mh || strings.Contains(hm, mh) || strings.Contains(mh, hm) {
			return true
		}
		if hf := modelFamilyOf(hm); targetFam != "" && hf != "" && hf != targetFam {
			return false
		}
	}
	return true
}

// effectiveQuotaModelHint resolves the default model-family filter when no explicit model is given.
// Antigravity (agy) accounts track native Gemini quotas separately from auxiliary Claude/GPT windows;
// when no explicit model is specified and Gemini windows are present, evaluate the native Gemini
// quota so an exhausted Claude/GPT sub-window does not falsely evict healthy Gemini accounts.
func effectiveQuotaModelHint(acc *UsageAccount, modelHint string) string {
	mh := strings.TrimSpace(modelHint)
	if mh != "" || acc == nil {
		return mh
	}
	prov := strings.ToLower(strings.TrimSpace(acc.Provider))
	if prov != "antigravity" && prov != "agy" {
		return ""
	}
	for _, w := range acc.Windows {
		if strings.Contains(strings.ToLower(w.Model), "gemini") {
			return "gemini"
		}
	}
	return ""
}

// EvaluateLauncherQuota evaluates whether a launcher (optionally for a specific candidate model)
// is currently exhausted, recovered, or needs a fresh Persona usage poll.
func EvaluateLauncherQuota(acc *UsageAccount, health *LauncherHealthRecord, modelHint string, now time.Time) LauncherQuotaEval {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()
	modelHint = effectiveQuotaModelHint(acc, modelHint)
	out := LauncherQuotaEval{}

	// 1. Check Persona runtime launcher health (e.g., failing / usage_limit).
	// An expired health record (resets_at <= now) or a limit scoped to a different model family
	// never blocks an unaffected model family or recovery.
	healthLimitActive := false
	healthLimitExpired := false
	healthResetsAt := ""
	if health != nil && strings.EqualFold(strings.TrimSpace(health.State), "failing") &&
		strings.EqualFold(strings.TrimSpace(health.Kind), "usage_limit") {
		if healthLimitAppliesToModel(health, modelHint) {
			rt, hasRT := parseRFC3339Time(health.ResetsAt)
			if !hasRT || rt.After(now) {
				healthLimitActive = true
				healthResetsAt = strings.TrimSpace(health.ResetsAt)
			} else {
				healthLimitExpired = true
			}
		}
	}

	// 2. Check usage windows & cooling state when account data is present.
	if acc != nil {
		sampledAt, hasSampled := parseRFC3339Time(acc.SampledAt)

		coolingActive := false
		coolingUntilStr := ""
		if acc.Use != nil && strings.EqualFold(strings.TrimSpace(acc.Use.State), "cooling") {
			ct, hasCT := parseRFC3339Time(acc.Use.CoolingUntil)
			if !hasCT || ct.After(now) {
				coolingActive = true
				coolingUntilStr = strings.TrimSpace(acc.Use.CoolingUntil)
			} else if !hasSampled || sampledAt.Before(ct) {
				out.NeedsRefresh = true
			}
		}

		applicableCount := 0
		maxUsed := 0.0
		exhaustedWin := false
		exhaustedLabel := ""
		latestReset := ""
		var latestResetTime time.Time

		for _, w := range acc.Windows {
			if !windowAppliesToModel(acc.Provider, w.Model, modelHint) {
				continue
			}
			applicableCount++
			rt, hasRT := parseRFC3339Time(w.ResetsAt)
			// If window reset timestamp is already in the past while Persona's reading was sampled before reset,
			// request a fresh usage refresh instead of blindly treating stale 100% as active or recovered.
			if hasRT && !rt.After(now) {
				if w.UsedPercent >= RecoveredUsedPct && (!hasSampled || sampledAt.Before(rt)) {
					out.NeedsRefresh = true
				}
			}
			if w.UsedPercent > maxUsed {
				maxUsed = w.UsedPercent
			}
			if w.UsedPercent >= ExhaustedUsedPct && (!hasRT || rt.After(now)) {
				exhaustedWin = true
				if exhaustedLabel == "" {
					exhaustedLabel = strings.TrimSpace(w.Label)
				}
				if hasRT && (latestReset == "" || rt.After(latestResetTime)) {
					latestReset = strings.TrimSpace(w.ResetsAt)
					latestResetTime = rt
				}
			}
		}

		if applicableCount > 0 || coolingActive {
			out.Known = true
			out.MaxUsedPct = math.Round(maxUsed*10) / 10
		}

		if exhaustedWin {
			out.Exhausted = true
			out.ResetsAt = latestReset
			if exhaustedLabel != "" {
				out.Reason = fmt.Sprintf("%s 窗口已耗尽（%.0f%%）", exhaustedLabel, out.MaxUsedPct)
			} else {
				out.Reason = fmt.Sprintf("配额已耗尽（%.0f%%）", out.MaxUsedPct)
			}
			return out
		}
		if coolingActive {
			out.Exhausted = true
			out.ResetsAt = coolingUntilStr
			out.Reason = "账号处于 Persona 冷却中（cooling）"
			return out
		}
		if healthLimitActive {
			out.Known = true
			out.Exhausted = true
			out.ResetsAt = healthResetsAt
			out.Reason = "Persona 运行时健康检查报告 usage_limit"
			return out
		}
		if applicableCount > 0 && !out.NeedsRefresh && maxUsed < RecoveredUsedPct {
			out.Recovered = true
			out.Reason = fmt.Sprintf("配额已恢复（当前已用 %.1f%% < %.0f%%）", out.MaxUsedPct, RecoveredUsedPct)
			return out
		}
		return out
	}

	if healthLimitActive {
		out.Known = true
		out.Exhausted = true
		out.ResetsAt = healthResetsAt
		out.Reason = "Persona 运行时健康检查报告 usage_limit"
		return out
	}
	if health != nil {
		st := strings.ToLower(strings.TrimSpace(health.State))
		if st == "healthy" || st == "ok" || st == "ready" || healthLimitExpired {
			out.Known = true
			out.Recovered = true
			out.Reason = "Persona 运行时健康检查已恢复"
		}
	}
	return out
}
