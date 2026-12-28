// Author: xiaolicheng
package models

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

const (
	launcherReconcilerKVKey = "models:persona_launcher_reconciler"
	refreshMinInterval      = 5 * time.Minute
)

// PersonaReconcilerAPI abstracts the Persona Hub calls needed to automatically suspend
// exhausted launchers and restore them once their quota resets.
type PersonaReconcilerAPI interface {
	ListLaunchers(ctx context.Context) ([]persona.LauncherInfo, error)
	GetUsageAccounts(ctx context.Context) ([]persona.UsageAccount, error)
	GetLauncherHealth(ctx context.Context) ([]persona.LauncherHealthRecord, error)
	RefreshUsageWindows(ctx context.Context) error
	GetModelRolesRaw(ctx context.Context) (*persona.ModelRolesRaw, error)
	PutModelRole(ctx context.Context, roleID string, revision int, entry map[string]any) (int, int, error)
}

// PersonaPurposeReconcilerAPI is an optional extension of PersonaReconcilerAPI for reconciling
// Persona Hub /api/v1/model-config purpose bindings (e.g. assistant, agent.new, review.code).
type PersonaPurposeReconcilerAPI interface {
	GetModelConfigPurposes(ctx context.Context) ([]persona.ModelPurpose, error)
	PatchModelConfigPurpose(ctx context.Context, purposeID string, revision int, override map[string]any) (int, error)
}

// RoleBaseline preserves the canonical pre-eviction default primary & candidate priority order
// for one Persona role so chained multi-level evictions always restore strictly by default priority.
type RoleBaseline struct {
	PrimaryLauncher string           `json:"primary_launcher,omitempty"`
	PrimaryModel    string           `json:"primary_model,omitempty"`
	PrimaryEffort   string           `json:"primary_effort,omitempty"`
	Candidates      []map[string]any `json:"candidates,omitempty"`
	CapturedAt      time.Time        `json:"captured_at,omitempty"`
}

// SuspendedPurpose records a Persona model-config purpose temporarily redirected off an exhausted
// launcher so it automatically returns to its exact original override once quota resets.
type SuspendedPurpose struct {
	PurposeID           string         `json:"purpose_id"`
	OriginalLauncher    string         `json:"original_launcher"`
	OriginalOverride    map[string]any `json:"original_override"`
	ReplacementLauncher string         `json:"replacement_launcher,omitempty"`
	Reason              string         `json:"reason,omitempty"`
	ResetsAt            string         `json:"resets_at,omitempty"`
	SuspendedAt         time.Time      `json:"suspended_at"`
}

// SuspendedCandidate records a launcher candidate temporarily evicted from a Persona role
// so it can be restored to its exact original slot and primary position once quota resets.
type SuspendedCandidate struct {
	RoleID        string         `json:"role_id"`
	Launcher      string         `json:"launcher"`
	Candidate     map[string]any `json:"candidate"`
	OriginalIdx   int            `json:"original_idx"`
	AfterAnchor   string         `json:"after_anchor,omitempty"`
	BeforeAnchor  string         `json:"before_anchor,omitempty"`
	WasPrimary    bool           `json:"was_primary,omitempty"`
	PrimaryModel  string         `json:"primary_model,omitempty"`
	PrimaryEffort string         `json:"primary_effort,omitempty"`
	Reason        string         `json:"reason,omitempty"`
	ResetsAt      string         `json:"resets_at,omitempty"`
	SuspendedAt   time.Time      `json:"suspended_at"`
}

// ReconcilerState persists suspended candidates, role default baselines, suspended purposes,
// and sanitized telemetry across daemon restarts.
type ReconcilerState struct {
	Suspended         map[string]SuspendedCandidate `json:"suspended"`
	Baselines         map[string]RoleBaseline       `json:"baselines,omitempty"`
	SuspendedPurposes map[string]SuspendedPurpose   `json:"suspended_purposes,omitempty"`
	SentAlertKeys     map[string]time.Time          `json:"sent_alert_keys,omitempty"`
	LastCheckedAt     *time.Time                    `json:"last_checked_at,omitempty"`
	LastRefreshAt     *time.Time                    `json:"last_refresh_at,omitempty"`
	LastChangedAt     *time.Time                    `json:"last_changed_at,omitempty"`
	LastSummary       string                        `json:"last_summary,omitempty"`
	LauncherSummary   map[string]string             `json:"launcher_summary,omitempty"`
}

// ReconcileChange describes one concrete suspend or restore mutation applied to Persona Hub.
type ReconcileChange struct {
	Action   string `json:"action"` // suspend | restore
	RoleID   string `json:"role_id"`
	Launcher string `json:"launcher"`
	Reason   string `json:"reason,omitempty"`
	ResetsAt string `json:"resets_at,omitempty"`
}

// ReconcileResult summarizes one evaluation cycle of Persona launcher auto-eviction & auto-restoration.
type ReconcileResult struct {
	Evaluated        bool              `json:"evaluated"`
	RefreshedUsage   bool              `json:"refreshed_usage,omitempty"`
	SuspendedChanges []ReconcileChange `json:"suspended_changes,omitempty"`
	RestoredChanges  []ReconcileChange `json:"restored_changes,omitempty"`
	Errors           []string          `json:"errors,omitempty"`
	State            ReconcilerState   `json:"state"`
}

func suspendedKey(roleID, launcher string) string {
	return strings.ToLower(strings.TrimSpace(roleID)) + "::" + strings.ToLower(strings.TrimSpace(launcher))
}

// LoadReconcilerState loads persisted launcher reconciler state from Store.
func LoadReconcilerState(st *store.Store) ReconcilerState {
	out := ReconcilerState{
		Suspended:         map[string]SuspendedCandidate{},
		Baselines:         map[string]RoleBaseline{},
		SuspendedPurposes: map[string]SuspendedPurpose{},
		SentAlertKeys:     map[string]time.Time{},
		LauncherSummary:   map[string]string{},
	}
	if st == nil {
		return out
	}
	_, _ = st.GetJSON(launcherReconcilerKVKey, &out)
	if out.Suspended == nil {
		out.Suspended = map[string]SuspendedCandidate{}
	}
	if out.Baselines == nil {
		out.Baselines = map[string]RoleBaseline{}
	}
	if out.SuspendedPurposes == nil {
		out.SuspendedPurposes = map[string]SuspendedPurpose{}
	}
	if out.SentAlertKeys == nil {
		out.SentAlertKeys = map[string]time.Time{}
	}
	if out.LauncherSummary == nil {
		out.LauncherSummary = map[string]string{}
	}
	return out
}

// SaveReconcilerState atomically persists launcher reconciler state under Store's flock.
func SaveReconcilerState(st *store.Store, state ReconcilerState) error {
	if st == nil {
		return nil
	}
	if state.Suspended == nil {
		state.Suspended = map[string]SuspendedCandidate{}
	}
	if state.Baselines == nil {
		state.Baselines = map[string]RoleBaseline{}
	}
	if state.SuspendedPurposes == nil {
		state.SuspendedPurposes = map[string]SuspendedPurpose{}
	}
	if state.SentAlertKeys == nil {
		state.SentAlertKeys = map[string]time.Time{}
	}
	return st.SetJSON(launcherReconcilerKVKey, state)
}

// SeedSuspendedCandidates registers already-evicted launcher candidates (e.g. removed manually before
// automation started) so the reconciler will automatically restore them once their quota resets.
func SeedSuspendedCandidates(st *store.Store, entries []SuspendedCandidate) (int, error) {
	if st == nil {
		return 0, nil
	}
	state := LoadReconcilerState(st)
	added := 0
	for _, e := range entries {
		if strings.TrimSpace(e.RoleID) == "" || strings.TrimSpace(e.Launcher) == "" || len(e.Candidate) == 0 {
			continue
		}
		k := suspendedKey(e.RoleID, e.Launcher)
		if _, exists := state.Suspended[k]; exists {
			continue
		}
		if e.SuspendedAt.IsZero() {
			e.SuspendedAt = time.Now().UTC()
		}
		state.Suspended[k] = e
		added++
	}
	if added > 0 {
		if err := SaveReconcilerState(st, state); err != nil {
			return 0, err
		}
	}
	return added, nil
}

func extraCodexHomesFromConfig(cfg *config.Config) map[string]string {
	out := map[string]string{}
	if cfg == nil {
		return out
	}
	pools := cfg.EffectiveAccountPools()
	if pools.Codex != nil {
		for _, acc := range pools.Codex.Accounts {
			if strings.TrimSpace(acc.Launcher) != "" && strings.TrimSpace(acc.Home) != "" {
				out[strings.ToLower(strings.TrimSpace(acc.Launcher))] = acc.Home
			}
		}
	}
	return out
}

func candidateLauncher(cand map[string]any) string {
	s, _ := cand["launcher"].(string)
	return strings.TrimSpace(s)
}

func candidateModel(cand map[string]any) string {
	s, _ := cand["model"].(string)
	return strings.TrimSpace(s)
}

func candidateEffort(cand map[string]any) string {
	s, _ := cand["effort"].(string)
	return strings.TrimSpace(s)
}

func cloneMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func extractCandidates(role map[string]any) ([]map[string]any, bool) {
	raw, ok := role["candidates"]
	if !ok || raw == nil {
		return nil, false
	}
	switch typed := raw.(type) {
	case []any:
		out := make([]map[string]any, 0, len(typed))
		for _, item := range typed {
			if m, ok := item.(map[string]any); ok {
				out = append(out, cloneMap(m))
			}
		}
		return out, true
	case []map[string]any:
		out := make([]map[string]any, 0, len(typed))
		for _, item := range typed {
			out = append(out, cloneMap(item))
		}
		return out, true
	default:
		return nil, false
	}
}

func setCandidates(role map[string]any, cands []map[string]any) {
	arr := make([]any, len(cands))
	for i, c := range cands {
		arr[i] = cloneMap(c)
	}
	role["candidates"] = arr
}

func hasCandidateLauncher(cands []map[string]any, launcher string) bool {
	for _, c := range cands {
		if strings.EqualFold(candidateLauncher(c), launcher) {
			return true
		}
	}
	return false
}

func insertCandidateAtAnchor(cands []map[string]any, sc SuspendedCandidate) []map[string]any {
	if hasCandidateLauncher(cands, sc.Launcher) {
		return cands
	}
	item := cloneMap(sc.Candidate)
	if item == nil {
		item = map[string]any{"launcher": sc.Launcher}
	}
	insertIdx := -1
	if sc.AfterAnchor != "" {
		for i, c := range cands {
			if strings.EqualFold(candidateLauncher(c), sc.AfterAnchor) {
				insertIdx = i + 1
				break
			}
		}
	}
	if insertIdx < 0 && sc.BeforeAnchor != "" {
		for i, c := range cands {
			if strings.EqualFold(candidateLauncher(c), sc.BeforeAnchor) {
				insertIdx = i
				break
			}
		}
	}
	if insertIdx < 0 {
		insertIdx = sc.OriginalIdx
		if insertIdx < 0 {
			insertIdx = 0
		}
		if insertIdx > len(cands) {
			insertIdx = len(cands)
		}
	}
	out := make([]map[string]any, 0, len(cands)+1)
	out = append(out, cands[:insertIdx]...)
	out = append(out, item)
	out = append(out, cands[insertIdx:]...)
	return out
}

func cloneCandidates(src []map[string]any) []map[string]any {
	if len(src) == 0 {
		return nil
	}
	out := make([]map[string]any, len(src))
	for i, c := range src {
		out[i] = cloneMap(c)
	}
	return out
}

func captureRoleBaseline(roleMap map[string]any, cands []map[string]any, now time.Time) RoleBaseline {
	primLauncher, _ := roleMap["launcher"].(string)
	primModel, _ := roleMap["model"].(string)
	primEffort, _ := roleMap["effort"].(string)
	return RoleBaseline{
		PrimaryLauncher: strings.TrimSpace(primLauncher),
		PrimaryModel:    strings.TrimSpace(primModel),
		PrimaryEffort:   strings.TrimSpace(primEffort),
		Candidates:      cloneCandidates(cands),
		CapturedAt:      now,
	}
}

// reconstructRoleBaseline rebuilds a canonical baseline for roles that already had suspended entries
// before baseline tracking existed, by replaying evictions in reverse chronological (LIFO) order.
func reconstructRoleBaseline(roleMap map[string]any, liveCands []map[string]any, roleSusp []SuspendedCandidate, now time.Time) RoleBaseline {
	rebuilt := cloneCandidates(liveCands)
	undoOrder := append([]SuspendedCandidate(nil), roleSusp...)
	sort.SliceStable(undoOrder, func(i, j int) bool {
		if !undoOrder[i].SuspendedAt.Equal(undoOrder[j].SuspendedAt) {
			return undoOrder[i].SuspendedAt.After(undoOrder[j].SuspendedAt)
		}
		return undoOrder[i].OriginalIdx > undoOrder[j].OriginalIdx
	})
	for _, sc := range undoOrder {
		rebuilt = insertCandidateAtAnchor(rebuilt, sc)
	}
	// The earliest evicted WasPrimary entry is the true pre-degradation default primary.
	chronoOrder := append([]SuspendedCandidate(nil), roleSusp...)
	sort.SliceStable(chronoOrder, func(i, j int) bool {
		if !chronoOrder[i].SuspendedAt.Equal(chronoOrder[j].SuspendedAt) {
			return chronoOrder[i].SuspendedAt.Before(chronoOrder[j].SuspendedAt)
		}
		return chronoOrder[i].OriginalIdx < chronoOrder[j].OriginalIdx
	})
	primLauncher, _ := roleMap["launcher"].(string)
	primModel, _ := roleMap["model"].(string)
	primEffort, _ := roleMap["effort"].(string)
	for _, sc := range chronoOrder {
		if sc.WasPrimary {
			primLauncher = sc.Launcher
			primModel = sc.PrimaryModel
			if primModel == "" {
				primModel = candidateModel(sc.Candidate)
			}
			primEffort = sc.PrimaryEffort
			if primEffort == "" {
				primEffort = candidateEffort(sc.Candidate)
			}
			break
		}
	}
	return RoleBaseline{
		PrimaryLauncher: strings.TrimSpace(primLauncher),
		PrimaryModel:    strings.TrimSpace(primModel),
		PrimaryEffort:   strings.TrimSpace(primEffort),
		Candidates:      rebuilt,
		CapturedAt:      now,
	}
}

func baselineRankMap(base RoleBaseline) map[string]int {
	ranks := make(map[string]int, len(base.Candidates))
	for i, c := range base.Candidates {
		if k := strings.ToLower(candidateLauncher(c)); k != "" {
			if _, exists := ranks[k]; !exists {
				ranks[k] = i
			}
		}
	}
	return ranks
}

func insertCandidateByBaseline(cands []map[string]any, sc SuspendedCandidate, base RoleBaseline) []map[string]any {
	if hasCandidateLauncher(cands, sc.Launcher) {
		return cands
	}
	ranks := baselineRankMap(base)
	scRank, hasRank := ranks[strings.ToLower(strings.TrimSpace(sc.Launcher))]
	if !hasRank {
		return insertCandidateAtAnchor(cands, sc)
	}
	item := cloneMap(sc.Candidate)
	if item == nil {
		item = map[string]any{"launcher": sc.Launcher}
	}
	insertIdx := len(cands)
	for i, c := range cands {
		if r, ok := ranks[strings.ToLower(candidateLauncher(c))]; ok && r > scRank {
			insertIdx = i
			break
		}
	}
	out := make([]map[string]any, 0, len(cands)+1)
	out = append(out, cands[:insertIdx]...)
	out = append(out, item)
	out = append(out, cands[insertIdx:]...)
	return out
}

func applyPrimaryWithBaseline(role map[string]any, cand map[string]any, base RoleBaseline) bool {
	wantLauncher := candidateLauncher(cand)
	if wantLauncher == "" {
		return false
	}
	wantModel := candidateModel(cand)
	wantEffort := candidateEffort(cand)
	if base.PrimaryLauncher != "" && strings.EqualFold(wantLauncher, base.PrimaryLauncher) {
		if base.PrimaryModel != "" {
			wantModel = base.PrimaryModel
		}
		if base.PrimaryEffort != "" {
			wantEffort = base.PrimaryEffort
		}
	}
	curLauncher, _ := role["launcher"].(string)
	curModel, _ := role["model"].(string)
	curEffort, _ := role["effort"].(string)
	if strings.EqualFold(strings.TrimSpace(curLauncher), wantLauncher) &&
		strings.TrimSpace(curModel) == wantModel &&
		strings.TrimSpace(curEffort) == wantEffort {
		return false
	}
	role["launcher"] = wantLauncher
	if wantModel != "" {
		role["model"] = wantModel
	}
	if wantEffort != "" {
		role["effort"] = wantEffort
	} else {
		delete(role, "effort")
	}
	return true
}

func needsUsageRefresh(state ReconcilerState, usageMap map[string]persona.UsageAccount, healthMap map[string]persona.LauncherHealthRecord, now time.Time) bool {
	if state.LastRefreshAt != nil && now.Sub(*state.LastRefreshAt) < refreshMinInterval {
		return false
	}
	// Check suspended entries whose resets_at has arrived or whose cached window is stale.
	for _, sc := range state.Suspended {
		lk := strings.ToLower(strings.TrimSpace(sc.Launcher))
		if sc.ResetsAt != "" {
			if rt, err := time.Parse(time.RFC3339Nano, sc.ResetsAt); err == nil && !rt.After(now) {
				if acc, ok := usageMap[lk]; ok {
					eval := persona.EvaluateLauncherQuota(&acc, lookupHealth(healthMap, lk), candidateModel(sc.Candidate), now)
					if !eval.Recovered {
						return true
					}
				} else {
					return true
				}
			}
		}
		if acc, ok := usageMap[lk]; ok {
			eval := persona.EvaluateLauncherQuota(&acc, lookupHealth(healthMap, lk), candidateModel(sc.Candidate), now)
			if eval.NeedsRefresh {
				return true
			}
		}
	}
	for _, sp := range state.SuspendedPurposes {
		lk := strings.ToLower(strings.TrimSpace(sp.OriginalLauncher))
		modelHint, _ := sp.OriginalOverride["model"].(string)
		if sp.ResetsAt != "" {
			if rt, err := time.Parse(time.RFC3339Nano, sp.ResetsAt); err == nil && !rt.After(now) {
				if acc, ok := usageMap[lk]; ok {
					eval := persona.EvaluateLauncherQuota(&acc, lookupHealth(healthMap, lk), modelHint, now)
					if !eval.Recovered {
						return true
					}
				} else {
					return true
				}
			}
		}
		if acc, ok := usageMap[lk]; ok {
			eval := persona.EvaluateLauncherQuota(&acc, lookupHealth(healthMap, lk), modelHint, now)
			if eval.NeedsRefresh {
				return true
			}
		}
	}
	return false
}

func lookupHealth(m map[string]persona.LauncherHealthRecord, launcherKey string) *persona.LauncherHealthRecord {
	if rec, ok := m[launcherKey]; ok {
		cp := rec
		return &cp
	}
	return nil
}

// RunPersonaLauncherReconciler checks live Persona Hub usage windows & launcher health,
// automatically suspends exhausted launchers from model-roles candidates (promoting a healthy backup if primary),
// and automatically restores suspended launchers back to their original slots once quota resets.
func RunPersonaLauncherReconciler(
	ctx context.Context,
	cfg *config.Config,
	st *store.Store,
	api PersonaReconcilerAPI,
	userHome string,
	notifyFn func(title, body string),
	now time.Time,
) ReconcileResult {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()
	state := LoadReconcilerState(st)
	res := ReconcileResult{State: state}
	if api == nil {
		return res
	}
	if cfg != nil && !cfg.Models.AutoFailoverEnabled {
		return res
	}

	launchers, _ := api.ListLaunchers(ctx)
	accounts, accErr := api.GetUsageAccounts(ctx)
	healthList, _ := api.GetLauncherHealth(ctx)
	if accErr != nil && len(healthList) == 0 {
		res.Errors = append(res.Errors, accErr.Error())
		return res
	}

	healthMap := make(map[string]persona.LauncherHealthRecord, len(healthList))
	for _, h := range healthList {
		if k := strings.ToLower(strings.TrimSpace(h.Launcher)); k != "" {
			healthMap[k] = h
		}
	}
	extraHomes := extraCodexHomesFromConfig(cfg)
	usageMap := persona.ResolveLauncherUsageMap(accounts, launchers, userHome, extraHomes)

	// Trigger upstream usage refresh when a suspended launcher has passed its reset window.
	if needsUsageRefresh(state, usageMap, healthMap, now) {
		tRef := now
		state.LastRefreshAt = &tRef
		if err := api.RefreshUsageWindows(ctx); err == nil {
			res.RefreshedUsage = true
			if freshAccs, err2 := api.GetUsageAccounts(ctx); err2 == nil {
				accounts = freshAccs
				usageMap = persona.ResolveLauncherUsageMap(accounts, launchers, userHome, extraHomes)
			}
			if freshHealth, err3 := api.GetLauncherHealth(ctx); err3 == nil {
				healthMap = make(map[string]persona.LauncherHealthRecord, len(freshHealth))
				for _, h := range freshHealth {
					if k := strings.ToLower(strings.TrimSpace(h.Launcher)); k != "" {
						healthMap[k] = h
					}
				}
			}
		}
	}

	rawRoles, err := api.GetModelRolesRaw(ctx)
	if err != nil || rawRoles == nil || len(rawRoles.Roles) == 0 {
		if err != nil {
			res.Errors = append(res.Errors, err.Error())
		}
		return res
	}

	res.Evaluated = true
	tCheck := now
	state.LastCheckedAt = &tCheck

	// Build sanitized per-launcher quota telemetry summary (never contains emails or tokens).
	summary := make(map[string]string, len(usageMap)+len(healthMap))
	seenSummary := map[string]bool{}
	for lk, acc := range usageMap {
		seenSummary[lk] = true
		cp := acc
		ev := persona.EvaluateLauncherQuota(&cp, lookupHealth(healthMap, lk), "", now)
		if ev.Exhausted {
			if ev.ResetsAt != "" {
				summary[lk] = fmt.Sprintf("exhausted (%.0f%%, resets %s)", ev.MaxUsedPct, ev.ResetsAt)
			} else {
				summary[lk] = fmt.Sprintf("exhausted (%.0f%%)", ev.MaxUsedPct)
			}
		} else if ev.Known {
			summary[lk] = fmt.Sprintf("healthy (used %.1f%%)", ev.MaxUsedPct)
		}
	}
	for lk, h := range healthMap {
		if seenSummary[lk] {
			continue
		}
		ev := persona.EvaluateLauncherQuota(nil, &h, "", now)
		if ev.Exhausted {
			summary[lk] = "exhausted (usage_limit)"
		} else {
			summary[lk] = "healthy"
		}
	}
	state.LauncherSummary = summary

	roleIDs := make([]string, 0, len(rawRoles.Roles))
	for rid := range rawRoles.Roles {
		roleIDs = append(roleIDs, rid)
	}
	sort.Strings(roleIDs)

	rev := rawRoles.Revision

	reconcileSingleRole := func(roleID string, roleMap map[string]any) (updated map[string]any, dirty bool, baseline RoleBaseline, toAdd []SuspendedCandidate, toDelete []string, susp []ReconcileChange, rest []ReconcileChange) {
		cands, hasCands := extractCandidates(roleMap)
		if !hasCands || len(cands) == 0 {
			return nil, false, RoleBaseline{}, nil, nil, nil, nil
		}
		updated = cloneMap(roleMap)

		// Collect suspended entries for this role in original index order so multiple restorations keep exact ordering.
		var roleSusp []SuspendedCandidate
		for _, sc := range state.Suspended {
			if strings.EqualFold(sc.RoleID, roleID) {
				roleSusp = append(roleSusp, sc)
			}
		}
		sort.Slice(roleSusp, func(i, j int) bool {
			if roleSusp[i].OriginalIdx != roleSusp[j].OriginalIdx {
				return roleSusp[i].OriginalIdx < roleSusp[j].OriginalIdx
			}
			return roleSusp[i].Launcher < roleSusp[j].Launcher
		})

		// Maintain an immutable default baseline while any launcher for this role is suspended;
		// refresh the baseline from live config only when the role is completely healthy (0 suspended).
		baseKey := strings.ToLower(strings.TrimSpace(roleID))
		if len(roleSusp) == 0 {
			baseline = captureRoleBaseline(roleMap, cands, now)
		} else if existing, ok := state.Baselines[baseKey]; ok && len(existing.Candidates) > 0 {
			baseline = existing
		} else {
			baseline = reconstructRoleBaseline(roleMap, cands, roleSusp, now)
		}

		// Step A: Restore any suspended candidate whose launcher has recovered (< 95% and not cooling).
		for _, sc := range roleSusp {
			lk := strings.ToLower(strings.TrimSpace(sc.Launcher))
			var accPtr *persona.UsageAccount
			if a, ok := usageMap[lk]; ok {
				cp := a
				accPtr = &cp
			}
			ev := persona.EvaluateLauncherQuota(accPtr, lookupHealth(healthMap, lk), candidateModel(sc.Candidate), now)
			if !ev.Known || !ev.Recovered {
				continue
			}
			alreadyPresent := hasCandidateLauncher(cands, sc.Launcher)
			if !alreadyPresent {
				cands = insertCandidateByBaseline(cands, sc, baseline)
				dirty = true
			}
			toDelete = append(toDelete, suspendedKey(roleID, sc.Launcher))
			if !alreadyPresent || sc.WasPrimary || strings.EqualFold(baseline.PrimaryLauncher, sc.Launcher) {
				rest = append(rest, ReconcileChange{
					Action:   "restore",
					RoleID:   roleID,
					Launcher: sc.Launcher,
					Reason:   ev.Reason,
				})
			}
		}

		// Step B: Suspend any currently exhausted candidate while guaranteeing at least 1 candidate remains.
		type candEval struct {
			idx       int
			cand      map[string]any
			launcher  string
			exhausted bool
			eval      persona.LauncherQuotaEval
		}
		evals := make([]candEval, len(cands))
		healthyCount := 0
		for i, c := range cands {
			ln := candidateLauncher(c)
			lk := strings.ToLower(ln)
			var accPtr *persona.UsageAccount
			if a, ok := usageMap[lk]; ok {
				cp := a
				accPtr = &cp
			}
			ev := persona.EvaluateLauncherQuota(accPtr, lookupHealth(healthMap, lk), candidateModel(c), now)
			evals[i] = candEval{idx: i, cand: c, launcher: ln, exhausted: ev.Exhausted, eval: ev}
			if !ev.Exhausted {
				healthyCount++
			}
		}

		// Safety guardrail: never empty a role's candidates; if every candidate is exhausted, keep current list intact.
		primaryEvicted := false
		if healthyCount > 0 {
			curPrimary, _ := updated["launcher"].(string)
			curModel, _ := updated["model"].(string)
			curEffort, _ := updated["effort"].(string)

			remaining := make([]map[string]any, 0, len(cands))
			for i, ce := range evals {
				if !ce.exhausted {
					remaining = append(remaining, ce.cand)
					continue
				}
				afterAnchor := ""
				if i > 0 {
					afterAnchor = evals[i-1].launcher
				}
				beforeAnchor := ""
				if i+1 < len(evals) {
					beforeAnchor = evals[i+1].launcher
				}
				wasPrimary := strings.EqualFold(curPrimary, ce.launcher)
				if wasPrimary {
					primaryEvicted = true
				}
				sc := SuspendedCandidate{
					RoleID:       roleID,
					Launcher:     ce.launcher,
					Candidate:    cloneMap(ce.cand),
					OriginalIdx:  i,
					AfterAnchor:  afterAnchor,
					BeforeAnchor: beforeAnchor,
					WasPrimary:   wasPrimary,
					Reason:       ce.eval.Reason,
					ResetsAt:     ce.eval.ResetsAt,
					SuspendedAt:  now,
				}
				if wasPrimary {
					sc.PrimaryModel = curModel
					sc.PrimaryEffort = curEffort
				}
				toAdd = append(toAdd, sc)
				susp = append(susp, ReconcileChange{
					Action:   "suspend",
					RoleID:   roleID,
					Launcher: ce.launcher,
					Reason:   ce.eval.Reason,
					ResetsAt: ce.eval.ResetsAt,
				})
				dirty = true
			}
			if len(toAdd) > 0 {
				cands = remaining
			}
		}

		// Step C: Align primary strictly by baseline priority whenever the primary was evicted OR the role
		// is currently off its baseline primary and a higher-priority healthy candidate is now available.
		// This prevents a secondary backup from stealing primary from the true default on out-of-order recovery
		// and guarantees higher-priority backups auto-promote before the top primary resets.
		if len(cands) > 0 {
			if primaryEvicted {
				if applyPrimaryWithBaseline(updated, cands[0], baseline) {
					dirty = true
				}
			} else if baseline.PrimaryLauncher != "" {
				curPrimary, _ := updated["launcher"].(string)
				if !strings.EqualFold(strings.TrimSpace(curPrimary), baseline.PrimaryLauncher) {
					ranks := baselineRankMap(baseline)
					topLauncher := strings.ToLower(candidateLauncher(cands[0]))
					curKey := strings.ToLower(strings.TrimSpace(curPrimary))
					topRank, topKnown := ranks[topLauncher]
					curRank, curKnown := ranks[curKey]
					if topKnown && (!curKnown || topRank < curRank) {
						if applyPrimaryWithBaseline(updated, cands[0], baseline) {
							dirty = true
						}
					}
				}
			}
		}

		if dirty {
			setCandidates(updated, cands)
		}
		return updated, dirty, baseline, toAdd, toDelete, susp, rest
	}

	for _, roleID := range roleIDs {
		roleMap := rawRoles.Roles[roleID]
		baseKey := strings.ToLower(strings.TrimSpace(roleID))
		updated, dirty, baseline, toAdd, toDelete, susp, rest := reconcileSingleRole(roleID, roleMap)
		if len(baseline.Candidates) > 0 {
			state.Baselines[baseKey] = baseline
		}
		if !dirty && len(toDelete) == 0 {
			continue
		}
		if !dirty {
			// User already restored the launcher manually; clean up stale suspended tracking without PUT.
			for _, k := range toDelete {
				delete(state.Suspended, k)
			}
			continue
		}

		newRev, code, putErr := api.PutModelRole(ctx, roleID, rev, updated)
		if putErr != nil && code == http.StatusConflict {
			// Optimistic lock retry once on latest revision.
			if fresh, ferr := api.GetModelRolesRaw(ctx); ferr == nil && fresh != nil {
				rev = fresh.Revision
				if latestRole, ok := fresh.Roles[roleID]; ok {
					updated, dirty, baseline, toAdd, toDelete, susp, rest = reconcileSingleRole(roleID, latestRole)
					if len(baseline.Candidates) > 0 {
						state.Baselines[baseKey] = baseline
					}
					if dirty {
						newRev, code, putErr = api.PutModelRole(ctx, roleID, rev, updated)
					} else {
						newRev = rev
						putErr = nil
					}
				}
			}
		}
		if putErr != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("role %s: %v", roleID, putErr))
			continue
		}
		if newRev > 0 {
			rev = newRev
		}
		for _, k := range toDelete {
			delete(state.Suspended, k)
		}
		for _, sc := range toAdd {
			state.Suspended[suspendedKey(roleID, sc.Launcher)] = sc
		}
		res.SuspendedChanges = append(res.SuspendedChanges, susp...)
		res.RestoredChanges = append(res.RestoredChanges, rest...)
	}

	// Also reconcile Persona Hub /api/v1/model-config purposes (assistant, agent.new, review.code, etc.)
	// when the API client supports it, so exhausted defaults redirect to healthy backups and auto-restore on reset.
	if pAPI, ok := api.(PersonaPurposeReconcilerAPI); ok {
		pSusp, pRest, pErrs := reconcileModelConfigPurposes(ctx, pAPI, &state, launchers, rawRoles.Roles, usageMap, healthMap, now)
		res.SuspendedChanges = append(res.SuspendedChanges, pSusp...)
		res.RestoredChanges = append(res.RestoredChanges, pRest...)
		res.Errors = append(res.Errors, pErrs...)
	}

	if len(res.SuspendedChanges) > 0 || len(res.RestoredChanges) > 0 {
		tCh := now
		state.LastChangedAt = &tCh
		summaryMsg := formatReconcileSummary(res.SuspendedChanges, res.RestoredChanges, now)
		state.LastSummary = summaryMsg
		if st != nil {
			_ = st.AddAudit("launcher_reconcile", summaryMsg)
		}
		if notifyFn != nil {
			notifySusp, notifyRest := filterUnnotifiedReconcileChanges(&state, res.SuspendedChanges, res.RestoredChanges, now)
			if len(notifySusp) > 0 || len(notifyRest) > 0 {
				title := "多模型号池自动调优通知"
				if len(notifyRest) > 0 && len(notifySusp) == 0 {
					title = "额度重置自动恢复通知"
				} else if len(notifySusp) > 0 && len(notifyRest) == 0 {
					title = "耗尽账号自动摘除通知"
				}
				notifyFn(title, formatReconcileSummary(notifySusp, notifyRest, now))
			}
		}
	}

	if len(res.SuspendedChanges) == 0 && len(res.RestoredChanges) == 0 && st != nil {
		// Merge with latest persisted Suspended entries on noop runs so a manual CLI probe never
		// clobbers concurrent suspend/restore writes from the background bridge leader.
		latest := LoadReconcilerState(st)
		state.Suspended = latest.Suspended
		state.SuspendedPurposes = latest.SuspendedPurposes
		state.SentAlertKeys = latest.SentAlertKeys
		for rk, lb := range latest.Baselines {
			if _, exists := state.Baselines[rk]; !exists {
				state.Baselines[rk] = lb
			}
		}
		if latest.LastChangedAt != nil && (state.LastChangedAt == nil || latest.LastChangedAt.After(*state.LastChangedAt)) {
			state.LastChangedAt = latest.LastChangedAt
			state.LastSummary = latest.LastSummary
		}
	}

	_ = SaveReconcilerState(st, state)
	res.State = state
	return res
}

var managedModelPurposes = map[string]bool{
	"assistant":           true,
	"agent.new":           true,
	"assistant.supervise": true,
	"review.code":         true,
	"review.plan":         true,
	"inbox.agent":         true,
	"agent.delegate":      true,
	"kb":                  true,
}

func launcherFamilyTag(name, agent string) string {
	for _, raw := range []string{agent, name} {
		s := strings.ToLower(strings.TrimSpace(raw))
		if s == "" {
			continue
		}
		if norm := config.NormalizePoolProvider(s); norm != "" {
			return norm
		}
		for _, pair := range []struct {
			prefix string
			family string
		}{
			{"agy", "gemini"},
			{"gemini", "gemini"},
			{"codex", "codex"},
			{"claude", "claude"},
			{"glm", "glm"},
			{"zhipu", "glm"},
		} {
			if strings.HasPrefix(s, pair.prefix) {
				if len(s) == len(pair.prefix) {
					return pair.family
				}
				next := s[len(pair.prefix)]
				if next == '@' || next == '-' || next == '_' || next == '.' || (next >= '0' && next <= '9') {
					return pair.family
				}
			}
		}
	}
	return ""
}

func purposeAllowsProvider(p persona.ModelPurpose, providerID string) bool {
	if len(p.ProviderIDs) == 0 {
		return true
	}
	for _, allowed := range p.ProviderIDs {
		if strings.EqualFold(strings.TrimSpace(allowed), strings.TrimSpace(providerID)) {
			return true
		}
	}
	return false
}

func pickHealthyPurposeReplacement(
	p persona.ModelPurpose,
	curLauncher string,
	excludeLaunchers map[string]bool,
	launchers []persona.LauncherInfo,
	roles map[string]map[string]any,
	usageMap map[string]persona.UsageAccount,
	healthMap map[string]persona.LauncherHealthRecord,
	now time.Time,
) (string, map[string]any, bool) {
	curFamily := launcherFamilyTag(curLauncher, "")
	curModel, _ := p.Override["model"].(string)

	isHealthy := func(launcher, modelHint string) bool {
		lk := strings.ToLower(strings.TrimSpace(launcher))
		if lk == "" || strings.EqualFold(lk, curLauncher) || excludeLaunchers[lk] {
			return false
		}
		if !purposeAllowsProvider(p, "launcher."+launcher) {
			return false
		}
		var accPtr *persona.UsageAccount
		if a, ok := usageMap[lk]; ok {
			cp := a
			accPtr = &cp
		}
		ev := persona.EvaluateLauncherQuota(accPtr, lookupHealth(healthMap, lk), modelHint, now)
		return !ev.Exhausted
	}

	// 1. Prefer a healthy same-family launcher (preserves exact model, effort, permission_mode).
	if curFamily != "" {
		type famCand struct {
			name string
			used float64
		}
		var sameFam []famCand
		for _, l := range launchers {
			if strings.EqualFold(l.Name, curLauncher) || launcherFamilyTag(l.Name, l.Agent) != curFamily {
				continue
			}
			if !isHealthy(l.Name, curModel) {
				continue
			}
			used := 50.0
			if a, ok := usageMap[strings.ToLower(l.Name)]; ok {
				cp := a
				ev := persona.EvaluateLauncherQuota(&cp, lookupHealth(healthMap, strings.ToLower(l.Name)), curModel, now)
				if ev.Known {
					used = ev.MaxUsedPct
				}
			}
			sameFam = append(sameFam, famCand{name: l.Name, used: used})
		}
		sort.Slice(sameFam, func(i, j int) bool {
			if sameFam[i].used != sameFam[j].used {
				return sameFam[i].used < sameFam[j].used
			}
			return sameFam[i].name < sameFam[j].name
		})
		if len(sameFam) > 0 {
			repl := cloneMap(p.Override)
			if repl == nil {
				repl = map[string]any{}
			}
			repl["provider"] = "launcher." + sameFam[0].name
			return sameFam[0].name, repl, true
		}
	}

	// 2. Cross-family fallback from matching Persona role candidates (guarantees valid model/effort pairing).
	// Critically, evaluate candidate health using the EXACT model that will be written to repl["model"]
	// (empty for purposes like agent.new that omit model), preventing ping-pong loops where Step 2 checks
	// with a permissive role model hint while Step B later evaluates the persisted override with model="".
	roleOrder := []string{"dev1", "dev3", "review1", "review2", "fast"}
	switch p.ID {
	case "review.code", "review.plan":
		roleOrder = []string{"review2", "review1", "dev3", "dev1"}
	case "kb", "agent.delegate", "inbox.agent":
		roleOrder = []string{"fast", "dev3", "dev1"}
	}
	for _, rid := range roleOrder {
		rm, ok := roles[rid]
		if !ok {
			continue
		}
		cands, has := extractCandidates(rm)
		if !has {
			continue
		}
		for _, c := range cands {
			ln := candidateLauncher(c)
			cm := candidateModel(c)
			effectiveModel := cm
			if p.ID == "agent.new" || !purposeAllowsField(p, "model") {
				effectiveModel = ""
			}
			if !isHealthy(ln, effectiveModel) {
				continue
			}
			repl := map[string]any{"provider": "launcher." + ln}
			if effectiveModel != "" {
				repl["model"] = effectiveModel
			}
			if eff := candidateEffort(c); eff != "" && p.ID != "agent.new" && purposeAllowsField(p, "effort") {
				repl["effort"] = eff
			}
			if pm, ok := p.Override["permission_mode"].(string); ok && strings.TrimSpace(pm) != "" {
				repl["permission_mode"] = strings.TrimSpace(pm)
			}
			return ln, repl, true
		}
	}
	return "", nil, false
}

func purposeAllowsField(p persona.ModelPurpose, field string) bool {
	if len(p.Fields) == 0 {
		return true
	}
	for _, f := range p.Fields {
		if strings.EqualFold(strings.TrimSpace(f), field) {
			return true
		}
	}
	return false
}

// buildPurposePatchPayload converts a desired full override map into a Persona Hub PATCH payload.
// Persona Hub PATCH /api/v1/model-config/purposes/{id} merges keys and requires explicit JSON null
// to clear previously set fields (such as stale effort/model left over from cross-family fallback).
func buildPurposePatchPayload(p persona.ModelPurpose, targetOverride map[string]any) map[string]any {
	patch := map[string]any{}
	for k, v := range targetOverride {
		if k == "revision" || !purposeAllowsField(p, k) {
			continue
		}
		if s, ok := v.(string); ok {
			s = strings.TrimSpace(s)
			if s == "" {
				patch[k] = nil
			} else {
				patch[k] = s
			}
			continue
		}
		patch[k] = v
	}
	for k := range p.Override {
		if k == "revision" || !purposeAllowsField(p, k) {
			continue
		}
		if _, kept := patch[k]; !kept {
			patch[k] = nil
		}
	}
	return patch
}

func reconcileModelConfigPurposes(
	ctx context.Context,
	api PersonaPurposeReconcilerAPI,
	state *ReconcilerState,
	launchers []persona.LauncherInfo,
	roles map[string]map[string]any,
	usageMap map[string]persona.UsageAccount,
	healthMap map[string]persona.LauncherHealthRecord,
	now time.Time,
) (suspended []ReconcileChange, restored []ReconcileChange, errs []string) {
	purposes, err := api.GetModelConfigPurposes(ctx)
	if err != nil || len(purposes) == 0 {
		return nil, nil, nil
	}
	if state.SuspendedPurposes == nil {
		state.SuspendedPurposes = map[string]SuspendedPurpose{}
	}

	patchWithRetry := func(p persona.ModelPurpose, override map[string]any) error {
		payload := buildPurposePatchPayload(p, override)
		code, perr := api.PatchModelConfigPurpose(ctx, p.ID, p.Revision, payload)
		if perr != nil && code == http.StatusConflict {
			if fresh, ferr := api.GetModelConfigPurposes(ctx); ferr == nil {
				for _, fp := range fresh {
					if fp.ID == p.ID {
						_, perr = api.PatchModelConfigPurpose(ctx, p.ID, fp.Revision, buildPurposePatchPayload(fp, override))
						break
					}
				}
			}
		}
		return perr
	}

	for _, p := range purposes {
		if !managedModelPurposes[p.ID] {
			continue
		}
		// Step A: Restore originally suspended purpose once its original launcher recovers.
		if sp, exists := state.SuspendedPurposes[p.ID]; exists {
			lk := strings.ToLower(strings.TrimSpace(sp.OriginalLauncher))
			origModel, _ := sp.OriginalOverride["model"].(string)
			var accPtr *persona.UsageAccount
			if a, ok := usageMap[lk]; ok {
				cp := a
				accPtr = &cp
			}
			ev := persona.EvaluateLauncherQuota(accPtr, lookupHealth(healthMap, lk), origModel, now)
			if ev.Known && ev.Recovered {
				if perr := patchWithRetry(p, sp.OriginalOverride); perr != nil {
					errs = append(errs, fmt.Sprintf("purpose %s restore: %v", p.ID, perr))
					continue
				}
				delete(state.SuspendedPurposes, p.ID)
				restored = append(restored, ReconcileChange{
					Action:   "restore",
					RoleID:   "purpose:" + p.ID,
					Launcher: sp.OriginalLauncher,
					Reason:   ev.Reason,
				})
				p.Override = cloneMap(sp.OriginalOverride)
				p.Revision++
				continue
			}
		}

		// Step B: Redirect explicit exhausted launcher override to a healthy backup while preserving the original override.
		curProv, _ := p.Override["provider"].(string)
		if !strings.HasPrefix(curProv, "launcher.") {
			continue
		}
		curLauncher := strings.TrimSpace(strings.TrimPrefix(curProv, "launcher."))
		curModel, _ := p.Override["model"].(string)
		lk := strings.ToLower(curLauncher)
		var accPtr *persona.UsageAccount
		if a, ok := usageMap[lk]; ok {
			cp := a
			accPtr = &cp
		}
		ev := persona.EvaluateLauncherQuota(accPtr, lookupHealth(healthMap, lk), curModel, now)
		if !ev.Exhausted {
			continue
		}
		// Never re-select the purpose's still-suspended original launcher (whose resets_at has not recovered)
		// or any launcher actively suspended with an unexpired resets_at matching this purpose's check.
		excludeLaunchers := map[string]bool{lk: true}
		if existing, already := state.SuspendedPurposes[p.ID]; already {
			if origLK := strings.ToLower(strings.TrimSpace(existing.OriginalLauncher)); origLK != "" {
				excludeLaunchers[origLK] = true
			}
		}
		replLauncher, replOverride, found := pickHealthyPurposeReplacement(p, curLauncher, excludeLaunchers, launchers, roles, usageMap, healthMap, now)
		if !found {
			continue
		}
		if perr := patchWithRetry(p, replOverride); perr != nil {
			errs = append(errs, fmt.Sprintf("purpose %s suspend: %v", p.ID, perr))
			continue
		}
		if existing, already := state.SuspendedPurposes[p.ID]; already {
			// Preserve the true initial default override across chained multi-level redirects.
			existing.ReplacementLauncher = replLauncher
			state.SuspendedPurposes[p.ID] = existing
		} else {
			state.SuspendedPurposes[p.ID] = SuspendedPurpose{
				PurposeID:           p.ID,
				OriginalLauncher:    curLauncher,
				OriginalOverride:    cloneMap(p.Override),
				ReplacementLauncher: replLauncher,
				Reason:              ev.Reason,
				ResetsAt:            ev.ResetsAt,
				SuspendedAt:         now,
			}
		}
		suspended = append(suspended, ReconcileChange{
			Action:   "suspend",
			RoleID:   "purpose:" + p.ID,
			Launcher: curLauncher,
			Reason:   ev.Reason,
			ResetsAt: ev.ResetsAt,
		})
	}
	return suspended, restored, errs
}

func filterUnnotifiedReconcileChanges(state *ReconcilerState, suspended, restored []ReconcileChange, now time.Time) (notifySusp, notifyRest []ReconcileChange) {
	if state.SentAlertKeys == nil {
		state.SentAlertKeys = map[string]time.Time{}
	}
	// Prune expired alert dedup entries while keeping active multi-day resets_at locks intact.
	for k, ts := range state.SentAlertKeys {
		if strings.HasPrefix(k, "suspend:") {
			restPart := strings.TrimPrefix(k, "suspend:")
			if idx := strings.IndexByte(restPart, ':'); idx >= 0 {
				rStr := restPart[idx+1:]
				if rt, err := time.Parse(time.RFC3339Nano, rStr); err == nil {
					if now.After(rt.Add(24 * time.Hour)) {
						delete(state.SentAlertKeys, k)
					}
					continue
				}
			}
		}
		if now.Sub(ts) > 48*time.Hour {
			delete(state.SentAlertKeys, k)
		}
	}
	for _, c := range restored {
		lk := strings.ToLower(strings.TrimSpace(c.Launcher))
		if lk == "" {
			continue
		}
		// Clear prior suspend alert locks for this launcher once it genuinely recovers.
		prefix := "suspend:" + lk + ":"
		for k := range state.SentAlertKeys {
			if strings.HasPrefix(k, prefix) {
				delete(state.SentAlertKeys, k)
			}
		}
		rk := "restore:" + lk
		if prev, ok := state.SentAlertKeys[rk]; ok && now.Sub(prev) < 10*time.Minute {
			continue
		}
		notifyRest = append(notifyRest, c)
	}
	for _, c := range notifyRest {
		lk := strings.ToLower(strings.TrimSpace(c.Launcher))
		if lk != "" {
			state.SentAlertKeys["restore:"+lk] = now
		}
	}
	// Deduplicate suspend alerts per (launcher, resets_at) so the same exhaustion window never spams repeated cards.
	markSuspendKeys := map[string]bool{}
	for _, c := range suspended {
		lk := strings.ToLower(strings.TrimSpace(c.Launcher))
		if lk == "" {
			continue
		}
		r := strings.TrimSpace(c.ResetsAt)
		if r != "" {
			sk := "suspend:" + lk + ":" + r
			if _, seen := state.SentAlertKeys[sk]; seen {
				continue
			}
			markSuspendKeys[sk] = true
		} else {
			sk := "suspend:" + lk + ":noreset"
			if prev, seen := state.SentAlertKeys[sk]; seen && now.Sub(prev) < 30*time.Minute {
				continue
			}
			markSuspendKeys[sk] = true
		}
		notifySusp = append(notifySusp, c)
	}
	for _, c := range notifySusp {
		if lk := strings.ToLower(strings.TrimSpace(c.Launcher)); lk != "" {
			delete(state.SentAlertKeys, "restore:"+lk)
		}
	}
	for sk := range markSuspendKeys {
		state.SentAlertKeys[sk] = now
	}
	return notifySusp, notifyRest
}

func formatResetTimeDisplay(raw string, now time.Time) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	rt, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		rt, err = time.Parse(time.RFC3339, s)
		if err != nil {
			return s
		}
	}
	localRT := rt.In(time.Local)
	localNow := now.In(time.Local)
	if localRT.Year() == localNow.Year() && localRT.YearDay() == localNow.YearDay() {
		return "今天 " + localRT.Format("15:04")
	}
	tomorrow := localNow.AddDate(0, 0, 1)
	if localRT.Year() == tomorrow.Year() && localRT.YearDay() == tomorrow.YearDay() {
		return "明天 " + localRT.Format("15:04")
	}
	return localRT.Format("01-02 15:04")
}

func formatTargetLabel(roleID string) string {
	if strings.HasPrefix(roleID, "purpose:") {
		return "用途 " + strings.TrimPrefix(roleID, "purpose:")
	}
	return "@" + roleID
}

func formatReconcileSummary(suspended, restored []ReconcileChange, now time.Time) string {
	var parts []string
	if len(restored) > 0 {
		byLauncher := map[string][]string{}
		for _, c := range restored {
			byLauncher[c.Launcher] = append(byLauncher[c.Launcher], formatTargetLabel(c.RoleID))
		}
		lNames := make([]string, 0, len(byLauncher))
		for k := range byLauncher {
			lNames = append(lNames, k)
		}
		sort.Strings(lNames)
		for _, l := range lNames {
			parts = append(parts, fmt.Sprintf("已自动恢复 `%s` 回 %d 项配置（%s）", l, len(byLauncher[l]), strings.Join(byLauncher[l], "、")))
		}
	}
	if len(suspended) > 0 {
		byLauncher := map[string][]string{}
		resetMap := map[string]string{}
		for _, c := range suspended {
			byLauncher[c.Launcher] = append(byLauncher[c.Launcher], formatTargetLabel(c.RoleID))
			if c.ResetsAt != "" && resetMap[c.Launcher] == "" {
				resetMap[c.Launcher] = c.ResetsAt
			}
		}
		lNames := make([]string, 0, len(byLauncher))
		for k := range byLauncher {
			lNames = append(lNames, k)
		}
		sort.Strings(lNames)
		for _, l := range lNames {
			extra := ""
			if r := resetMap[l]; r != "" {
				extra = fmt.Sprintf("，额度重置（%s）后自动恢复", formatResetTimeDisplay(r, now))
			}
			parts = append(parts, fmt.Sprintf("已暂时摘除耗尽账号 `%s`（涉及 %d 项配置：%s%s）", l, len(byLauncher[l]), strings.Join(byLauncher[l], "、"), extra))
		}
	}
	return strings.Join(parts, "；")
}
