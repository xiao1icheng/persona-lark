package persona

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/xiao1icheng/persona-lark/internal/config"
)

// QuotaWindow represents one real, privacy-redacted provider quota window from ~/.persona/usage/windows.json.
type QuotaWindow struct {
	Provider      string  `json:"provider"`
	AccountKey    string  `json:"account_key,omitempty"`
	Plan          string  `json:"plan"`
	Label         string  `json:"label"` // e.g. "5h" | "7d"
	Model         string  `json:"model,omitempty"`
	WindowMinutes int     `json:"window_minutes"`
	UsedPercent   float64 `json:"used_percent"`
	RemainingPct  int     `json:"remaining_pct"`
	ResetsAt      string  `json:"resets_at,omitempty"`
	SampledAt     string  `json:"sampled_at,omitempty"`
}

// UsageSummary holds real token/request metrics from GET /api/v1/usage and /api/v1/usage/day.
type UsageSummary struct {
	LiveAvailable bool          `json:"live_available"`
	TPM           int64         `json:"tpm"`
	TotalTokens   int64         `json:"total_tokens"`
	Requests      int64         `json:"requests"`
	DayDate       string        `json:"day_date,omitempty"`
	DayRequests   int64         `json:"day_requests"`
	Windows       []QuotaWindow `json:"windows"`
	Source        string        `json:"source"` // persona-windows | persona-api | unavailable
}

// PersonaModelRole mirrors one role entry in GET /api/v1/model-roles.
type PersonaModelRole struct {
	ID               string `json:"id"`
	DisplayName      string `json:"display_name"`
	Launcher         string `json:"launcher"`
	Model            string `json:"model"`
	Effort           string `json:"effort,omitempty"`
	ReadOnly         bool   `json:"readonly"`
	PipelineKind     string `json:"pipeline_kind,omitempty"`
	PipelineWorktree bool   `json:"pipeline_worktree,omitempty"`
	Description      string `json:"description,omitempty"`
	Prompt           string `json:"prompt,omitempty"`
}

// ModelRolesSnapshot holds the live roles returned by Persona Hub.
type ModelRolesSnapshot struct {
	Revision             int                `json:"revision"`
	DefaultRole          string             `json:"default_role"`
	EffectiveDefaultRole string             `json:"effective_default_role"`
	Roles                []PersonaModelRole `json:"roles"`
}

// ReadQuotaWindows parses ~/.persona/usage/windows.json into sanitized QuotaWindow entries (never exposes account emails).
func ReadQuotaWindows(personaHome string) ([]QuotaWindow, error) {
	home := config.ExpandHome(personaHome)
	if home == "" {
		home = config.ExpandHome("~/.persona")
	}
	raw, err := os.ReadFile(filepath.Join(home, "usage", "windows.json"))
	if err != nil {
		return nil, err
	}
	var entries map[string]struct {
		Provider   string `json:"provider"`
		AccountKey string `json:"account_key"`
		Plan       string `json:"plan"`
		SampledAt  string `json:"sampled_at"`
		Windows    []struct {
			Label         string  `json:"label"`
			Model         string  `json:"model"`
			WindowMinutes int     `json:"window_minutes"`
			UsedPercent   float64 `json:"used_percent"`
			ResetsAt      string  `json:"resets_at"`
		} `json:"windows"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, err
	}
	out := make([]QuotaWindow, 0, len(entries))
	for entryKey, entry := range entries {
		acctKey := strings.TrimSpace(entry.AccountKey)
		if acctKey == "" {
			acctKey = strings.TrimSpace(entryKey)
		}
		for _, w := range entry.Windows {
			rem := int(math.Round(100.0 - w.UsedPercent))
			if rem < 0 {
				rem = 0
			}
			if rem > 100 {
				rem = 100
			}
			out = append(out, QuotaWindow{
				Provider:      strings.ToLower(strings.TrimSpace(entry.Provider)),
				AccountKey:    acctKey,
				Plan:          strings.TrimSpace(entry.Plan),
				Label:         strings.TrimSpace(w.Label),
				Model:         strings.TrimSpace(w.Model),
				WindowMinutes: w.WindowMinutes,
				UsedPercent:   math.Round(w.UsedPercent*10) / 10,
				RemainingPct:  rem,
				ResetsAt:      w.ResetsAt,
				SampledAt:     entry.SampledAt,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		return out[i].WindowMinutes < out[j].WindowMinutes
	})
	return out, nil
}

// GetUsage fetches real token usage from Persona Hub and combines it with ~/.persona/usage/windows.json.
func (c *Client) GetUsage(ctx context.Context, personaHome string) UsageSummary {
	sum := UsageSummary{Source: "unavailable"}

	if wins, err := ReadQuotaWindows(personaHome); err == nil && len(wins) > 0 {
		sum.Windows = wins
		sum.LiveAvailable = true
		sum.Source = "persona-windows"
	}

	if c != nil {
		var uResp struct {
			Usage struct {
				TPM      int64 `json:"tpm"`
				Tokens   int64 `json:"tokens"`
				Requests int64 `json:"requests"`
			} `json:"usage"`
		}
		if _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/usage", nil, &uResp); err == nil {
			sum.TPM = uResp.Usage.TPM
			sum.TotalTokens = uResp.Usage.Tokens
			sum.Requests = uResp.Usage.Requests
			sum.LiveAvailable = true
			if sum.Source == "unavailable" {
				sum.Source = "persona-api"
			}
		}

		var dResp struct {
			Usage struct {
				Date  string `json:"date"`
				Total struct {
					Req int64 `json:"req"`
				} `json:"total"`
			} `json:"usage"`
		}
		if _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/usage/day", nil, &dResp); err == nil {
			sum.DayDate = dResp.Usage.Date
			sum.DayRequests = dResp.Usage.Total.Req
		}
	}
	return sum
}

// GetModelRoles fetches real role definitions from GET /api/v1/model-roles.
func (c *Client) GetModelRoles(ctx context.Context) (*ModelRolesSnapshot, error) {
	var raw struct {
		Revision             int    `json:"revision"`
		DefaultRole          string `json:"default_role"`
		EffectiveDefaultRole string `json:"effective_default_role"`
		Roles                map[string]struct {
			DisplayName      string `json:"display_name"`
			Launcher         string `json:"launcher"`
			Model            string `json:"model"`
			Effort           string `json:"effort"`
			ReadOnly         bool   `json:"readonly"`
			PipelineKind     string `json:"pipeline_kind"`
			PipelineWorktree bool   `json:"pipeline_worktree"`
			Description      string `json:"description"`
			Prompt           string `json:"prompt"`
		} `json:"roles"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/model-roles", nil, &raw); err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(raw.Roles))
	for k := range raw.Roles {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := &ModelRolesSnapshot{
		Revision:             raw.Revision,
		DefaultRole:          raw.DefaultRole,
		EffectiveDefaultRole: raw.EffectiveDefaultRole,
		Roles:                make([]PersonaModelRole, 0, len(keys)),
	}
	for _, k := range keys {
		r := raw.Roles[k]
		out.Roles = append(out.Roles, PersonaModelRole{
			ID:               k,
			DisplayName:      r.DisplayName,
			Launcher:         r.Launcher,
			Model:            r.Model,
			Effort:           r.Effort,
			ReadOnly:         r.ReadOnly,
			PipelineKind:     r.PipelineKind,
			PipelineWorktree: r.PipelineWorktree,
			Description:      r.Description,
			Prompt:           r.Prompt,
		})
	}
	return out, nil
}

// inferRoleGroup guesses a Persona role's canonical group from its handle or pipeline kind.
func inferRoleGroup(id, pipelineKind string, readOnly bool) string {
	low := strings.ToLower(strings.TrimSpace(id))
	switch {
	case low == "pm" || strings.HasPrefix(low, "pm") || pipelineKind == "plan":
		return "pm"
	case low == "design" || strings.HasPrefix(low, "design") || pipelineKind == "design":
		return "design"
	case strings.HasPrefix(low, "dev") || pipelineKind == "implement":
		return "dev"
	case strings.HasPrefix(low, "review") || pipelineKind == "review":
		return "review"
	case low == "fast" || strings.HasPrefix(low, "fast") || low == "supervise":
		return "fast"
	case readOnly:
		return "custom"
	default:
		return "custom"
	}
}

func pipelineKindForGroup(group string) string {
	switch config.NormalizeWorkRoleGroup(group) {
	case "pm":
		return "investigate"
	case "design":
		return "design"
	case "dev":
		return "implement"
	case "review":
		return "review"
	case "fast":
		return "investigate"
	default:
		return "implement"
	}
}

// UpsertModelRoleToPersona creates or updates one custom collaboration role in Persona Hub via PUT /api/v1/model-roles
// while preserving unrelated roles, existing fields, and sibling group fallback candidates.
func (c *Client) UpsertModelRoleToPersona(ctx context.Context, role config.WorkRole) (bool, error) {
	if err := config.ValidateWorkRole(role); err != nil {
		return false, err
	}
	var raw map[string]any
	if code, err := c.doJSON(ctx, http.MethodGet, "/api/v1/model-roles", nil, &raw); err != nil {
		if code == http.StatusNotFound || code == http.StatusMethodNotAllowed {
			return false, nil
		}
		return false, err
	}
	rolesMap, ok := raw["roles"].(map[string]any)
	if !ok || rolesMap == nil {
		rolesMap = map[string]any{}
	}

	id := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(role.ID), "@"))
	entry, _ := rolesMap[id].(map[string]any)
	if entry == nil {
		entry = map[string]any{
			"role_kind":        "worker",
			"delegation_mode":  "always",
			"candidate_policy": "ordered",
		}
		// Inherit fallback candidates from an existing peer role in the same group so users don't hand-craft chains.
		wantGroup := config.NormalizeWorkRoleGroup(role.Group)
		for peerID, peerRaw := range rolesMap {
			peerMap, ok := peerRaw.(map[string]any)
			if !ok {
				continue
			}
			pk, _ := peerMap["pipeline_kind"].(string)
			pro, _ := peerMap["readonly"].(bool)
			if inferRoleGroup(peerID, pk, pro) == wantGroup {
				if cands, hasCands := peerMap["candidates"]; hasCands && cands != nil {
					entry["candidates"] = cands
				}
				break
			}
		}
	}

	launcher := strings.TrimSpace(role.Launcher)
	if launcher == "" {
		launcher = config.NormalizeWorkRoleProvider(role.Provider)
	}
	entry["display_name"] = strings.TrimSpace(role.DisplayName)
	if launcher != "" {
		entry["launcher"] = launcher
	}
	if strings.TrimSpace(role.Model) != "" {
		entry["model"] = strings.TrimSpace(role.Model)
	}
	if strings.TrimSpace(role.Effort) != "" {
		entry["effort"] = strings.TrimSpace(role.Effort)
	}
	entry["readonly"] = role.ReadOnly
	entry["pipeline_worktree"] = role.Worktree
	if _, hasPK := entry["pipeline_kind"]; !hasPK {
		entry["pipeline_kind"] = pipelineKindForGroup(role.Group)
	}
	if strings.TrimSpace(role.Description) != "" {
		entry["description"] = strings.TrimSpace(role.Description)
	}
	if strings.TrimSpace(role.Prompt) != "" {
		entry["prompt"] = strings.TrimSpace(role.Prompt)
	}
	rolesMap[id] = entry

	payload := map[string]any{
		"revision":     raw["revision"],
		"default_role": raw["default_role"],
		"roles":        rolesMap,
	}
	code, err := c.doJSON(ctx, http.MethodPut, "/api/v1/model-roles", payload, nil)
	if err != nil {
		if code == http.StatusMethodNotAllowed || code == http.StatusNotFound {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// DeleteModelRoleFromPersona removes a custom collaboration role from Persona Hub via PUT /api/v1/model-roles.
func (c *Client) DeleteModelRoleFromPersona(ctx context.Context, roleID string) (bool, error) {
	id := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(roleID), "@"))
	if id == "" || id == "main" || id == "supervise" {
		return false, nil
	}
	var raw map[string]any
	if code, err := c.doJSON(ctx, http.MethodGet, "/api/v1/model-roles", nil, &raw); err != nil {
		if code == http.StatusNotFound || code == http.StatusMethodNotAllowed {
			return false, nil
		}
		return false, err
	}
	rolesMap, ok := raw["roles"].(map[string]any)
	if !ok || rolesMap == nil {
		return false, nil
	}
	if _, exists := rolesMap[id]; !exists {
		return true, nil
	}
	delete(rolesMap, id)
	defaultRole, _ := raw["default_role"].(string)
	if strings.EqualFold(defaultRole, id) {
		defaultRole = ""
		for k := range rolesMap {
			if k != "supervise" && k != "fast" {
				defaultRole = k
				break
			}
		}
	}
	payload := map[string]any{
		"revision":     raw["revision"],
		"default_role": defaultRole,
		"roles":        rolesMap,
	}
	code, err := c.doJSON(ctx, http.MethodPut, "/api/v1/model-roles", payload, nil)
	if err != nil {
		if code == http.StatusMethodNotAllowed || code == http.StatusNotFound {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// SyncRoleModelsToPersona attempts to update matching roles in Persona Hub via per-role PUT /api/v1/model-roles/{role}
// while preserving Persona's existing prompts, multi-account candidate chains, and non-matching fields.
// Roles that already declare explicit `candidates` are managed by RunPersonaLauncherReconciler and are left untouched
// so coarse Studio presets never overwrite fine-grained multi-account Persona models.
func (c *Client) SyncRoleModelsToPersona(ctx context.Context, studioRoles []config.RoleModel) (int, bool, error) {
	rawRoles, err := c.GetModelRolesRaw(ctx)
	if err != nil {
		return 0, false, err
	}
	if rawRoles == nil || len(rawRoles.Roles) == 0 {
		return 0, false, nil
	}
	byID := map[string]config.RoleModel{}
	for _, sr := range studioRoles {
		byID[sr.Role] = sr
	}
	// Map studio canonical roles onto Persona roles where IDs match directly, by alias, or by dynamic scaled prefix.
	aliasToStudio := map[string]string{
		"pm": "planner", "design": "planner",
		"dev1": "worker", "dev2": "worker",
		"dev3": "worker_alt", "dev4": "worker_alt",
		"review1": "primary_review", "review2": "second_review",
		"supervise": "observer",
	}
	roleIDs := make([]string, 0, len(rawRoles.Roles))
	for k := range rawRoles.Roles {
		roleIDs = append(roleIDs, k)
	}
	sort.Strings(roleIDs)

	rev := rawRoles.Revision
	changed := 0
	for _, k := range roleIDs {
		entry := rawRoles.Roles[k]
		if entry == nil {
			continue
		}
		// Never clobber multi-account candidate-managed Persona roles with coarse Studio presets.
		if rawCands, hasCands := entry["candidates"]; hasCands {
			if list, ok := rawCands.([]any); ok && len(list) > 0 {
				continue
			}
		}
		target, found := byID[k]
		if !found {
			if mapped, ok := aliasToStudio[k]; ok {
				target, found = byID[mapped]
			}
		}
		if !found {
			low := strings.ToLower(k)
			switch {
			case strings.HasPrefix(low, "dev"):
				if len(low) > 3 && (low[len(low)-1]-'0')%2 == 0 {
					target, found = byID["worker_alt"]
				} else {
					target, found = byID["worker"]
				}
			case strings.HasPrefix(low, "review"):
				if len(low) > 6 && (low[len(low)-1]-'0')%2 == 0 {
					target, found = byID["second_review"]
				} else {
					target, found = byID["primary_review"]
				}
			case strings.HasPrefix(low, "pm") || strings.HasPrefix(low, "design"):
				target, found = byID["planner"]
			case strings.HasPrefix(low, "fast"):
				target, found = byID["observer"]
			}
		}
		if !found || target.Provider == "" || target.Model == "" {
			continue
		}
		if entry["launcher"] == target.Provider && entry["model"] == target.Model {
			continue
		}
		entry["launcher"] = target.Provider
		entry["model"] = target.Model
		newRev, code, putErr := c.PutModelRole(ctx, k, rev, entry)
		if putErr != nil {
			if code == http.StatusMethodNotAllowed || code == http.StatusNotFound {
				return changed, false, nil
			}
			return changed, false, putErr
		}
		rev = newRev
		changed++
	}
	return changed, true, nil
}
