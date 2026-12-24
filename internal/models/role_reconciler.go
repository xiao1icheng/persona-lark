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

// ReconcilerState persists suspended candidates and sanitized telemetry across daemon restarts.
type ReconcilerState struct {
	Suspended       map[string]SuspendedCandidate `json:"suspended"`
	LastCheckedAt   *time.Time                    `json:"last_checked_at,omitempty"`
	LastRefreshAt   *time.Time                    `json:"last_refresh_at,omitempty"`
	LastChangedAt   *time.Time                    `json:"last_changed_at,omitempty"`
	LastSummary     string                        `json:"last_summary,omitempty"`
	LauncherSummary map[string]string             `json:"launcher_summary,omitempty"`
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
		Suspended:       map[string]SuspendedCandidate{},
		LauncherSummary: map[string]string{},
	}
	if st == nil {
		return out
	}
	_, _ = st.GetJSON(launcherReconcilerKVKey, &out)
	if out.Suspended == nil {
		out.Suspended = map[string]SuspendedCandidate{}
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

func applyPrimaryFromCandidate(role map[string]any, cand map[string]any) {
	if l := candidateLauncher(cand); l != "" {
		role["launcher"] = l
	}
	if m := candidateModel(cand); m != "" {
		role["model"] = m
	}
	if eff := candidateEffort(cand); eff != "" {
		role["effort"] = eff
	} else {
		delete(role, "effort")
	}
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

	reconcileSingleRole := func(roleID string, roleMap map[string]any) (updated map[string]any, dirty bool, toAdd []SuspendedCandidate, toDelete []string, susp []ReconcileChange, rest []ReconcileChange) {
		cands, hasCands := extractCandidates(roleMap)
		if !hasCands || len(cands) == 0 {
			return nil, false, nil, nil, nil, nil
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
				cands = insertCandidateAtAnchor(cands, sc)
				dirty = true
			}
			if sc.WasPrimary {
				curPrimary, _ := updated["launcher"].(string)
				if !strings.EqualFold(curPrimary, sc.Launcher) {
					updated["launcher"] = sc.Launcher
					if sc.PrimaryModel != "" {
						updated["model"] = sc.PrimaryModel
					} else if cm := candidateModel(sc.Candidate); cm != "" {
						updated["model"] = cm
					}
					if sc.PrimaryEffort != "" {
						updated["effort"] = sc.PrimaryEffort
					} else {
						delete(updated, "effort")
					}
					dirty = true
				}
			}
			toDelete = append(toDelete, suspendedKey(roleID, sc.Launcher))
			if !alreadyPresent || sc.WasPrimary {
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
		if healthyCount > 0 {
			curPrimary, _ := updated["launcher"].(string)
			curModel, _ := updated["model"].(string)
			curEffort, _ := updated["effort"].(string)

			remaining := make([]map[string]any, 0, len(cands))
			primaryEvicted := false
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
				// Only promote the first remaining healthy candidate when the evicted launcher was this role's primary.
				if primaryEvicted && len(cands) > 0 {
					applyPrimaryFromCandidate(updated, cands[0])
				}
			}
		}

		if dirty {
			setCandidates(updated, cands)
		}
		return updated, dirty, toAdd, toDelete, susp, rest
	}

	for _, roleID := range roleIDs {
		roleMap := rawRoles.Roles[roleID]
		updated, dirty, toAdd, toDelete, susp, rest := reconcileSingleRole(roleID, roleMap)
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
					updated, dirty, toAdd, toDelete, susp, rest = reconcileSingleRole(roleID, latestRole)
					if dirty {
						newRev, code, putErr = api.PutModelRole(ctx, roleID, rev, updated)
					} else {
						putErr = nil
					}
				}
			}
		}
		if putErr != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("role %s: %v", roleID, putErr))
			continue
		}
		rev = newRev
		for _, k := range toDelete {
			delete(state.Suspended, k)
		}
		for _, sc := range toAdd {
			state.Suspended[suspendedKey(roleID, sc.Launcher)] = sc
		}
		res.SuspendedChanges = append(res.SuspendedChanges, susp...)
		res.RestoredChanges = append(res.RestoredChanges, rest...)
	}

	if len(res.SuspendedChanges) > 0 || len(res.RestoredChanges) > 0 {
		tCh := now
		state.LastChangedAt = &tCh
		summaryMsg := formatReconcileSummary(res.SuspendedChanges, res.RestoredChanges)
		state.LastSummary = summaryMsg
		if st != nil {
			_ = st.AddAudit("launcher_reconcile", summaryMsg)
		}
		if notifyFn != nil {
			title := "多模型号池自动调优通知"
			if len(res.RestoredChanges) > 0 && len(res.SuspendedChanges) == 0 {
				title = "额度重置自动恢复通知"
			} else if len(res.SuspendedChanges) > 0 && len(res.RestoredChanges) == 0 {
				title = "耗尽账号自动摘除通知"
			}
			notifyFn(title, summaryMsg)
		}
	}

	if len(res.SuspendedChanges) == 0 && len(res.RestoredChanges) == 0 && st != nil {
		// Merge with latest persisted Suspended entries on noop runs so a manual CLI probe never
		// clobbers concurrent suspend/restore writes from the background bridge leader.
		latest := LoadReconcilerState(st)
		state.Suspended = latest.Suspended
		if latest.LastChangedAt != nil && (state.LastChangedAt == nil || latest.LastChangedAt.After(*state.LastChangedAt)) {
			state.LastChangedAt = latest.LastChangedAt
			state.LastSummary = latest.LastSummary
		}
	}

	_ = SaveReconcilerState(st, state)
	res.State = state
	return res
}

func formatReconcileSummary(suspended, restored []ReconcileChange) string {
	var parts []string
	if len(restored) > 0 {
		byLauncher := map[string][]string{}
		for _, c := range restored {
			byLauncher[c.Launcher] = append(byLauncher[c.Launcher], "@"+c.RoleID)
		}
		lNames := make([]string, 0, len(byLauncher))
		for k := range byLauncher {
			lNames = append(lNames, k)
		}
		sort.Strings(lNames)
		for _, l := range lNames {
			parts = append(parts, fmt.Sprintf("已自动恢复 `%s` 回 %d 个角色（%s）", l, len(byLauncher[l]), strings.Join(byLauncher[l], "、")))
		}
	}
	if len(suspended) > 0 {
		byLauncher := map[string][]string{}
		resetMap := map[string]string{}
		for _, c := range suspended {
			byLauncher[c.Launcher] = append(byLauncher[c.Launcher], "@"+c.RoleID)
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
				extra = fmt.Sprintf("，额度重置（%s）后自动加回", r)
			}
			parts = append(parts, fmt.Sprintf("已暂时摘除耗尽账号 `%s`（涉及 %d 个角色：%s%s）", l, len(byLauncher[l]), strings.Join(byLauncher[l], "、"), extra))
		}
	}
	return strings.Join(parts, "；")
}
