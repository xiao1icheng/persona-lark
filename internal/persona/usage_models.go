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

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
)

// QuotaWindow represents one real, privacy-redacted provider quota window from ~/.persona/usage/windows.json.
type QuotaWindow struct {
	Provider      string  `json:"provider"`
	Plan          string  `json:"plan"`
	Label         string  `json:"label"` // e.g. "5h" | "7d"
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
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Launcher    string `json:"launcher"`
	Model       string `json:"model"`
	ReadOnly    bool   `json:"readonly"`
	Description string `json:"description,omitempty"`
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
		Provider  string `json:"provider"`
		Plan      string `json:"plan"`
		SampledAt string `json:"sampled_at"`
		Windows   []struct {
			Label         string  `json:"label"`
			WindowMinutes int     `json:"window_minutes"`
			UsedPercent   float64 `json:"used_percent"`
			ResetsAt      string  `json:"resets_at"`
		} `json:"windows"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, err
	}
	out := make([]QuotaWindow, 0, len(entries))
	for _, entry := range entries {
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
				Plan:          strings.TrimSpace(entry.Plan),
				Label:         strings.TrimSpace(w.Label),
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
			DisplayName string `json:"display_name"`
			Launcher    string `json:"launcher"`
			Model       string `json:"model"`
			ReadOnly    bool   `json:"readonly"`
			Description string `json:"description"`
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
			ID:          k,
			DisplayName: r.DisplayName,
			Launcher:    r.Launcher,
			Model:       r.Model,
			ReadOnly:    r.ReadOnly,
			Description: r.Description,
		})
	}
	return out, nil
}

// SyncRoleModelsToPersona attempts to update matching roles in Persona Hub via PUT /api/v1/model-roles
// while preserving Persona's existing prompts and non-matching fields. Returns synced count and whether Hub accepted the write.
func (c *Client) SyncRoleModelsToPersona(ctx context.Context, studioRoles []config.RoleModel) (int, bool, error) {
	var raw map[string]any
	if _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/model-roles", nil, &raw); err != nil {
		return 0, false, err
	}
	rolesMap, ok := raw["roles"].(map[string]any)
	if !ok || len(rolesMap) == 0 {
		return 0, false, nil
	}
	byID := map[string]config.RoleModel{}
	for _, sr := range studioRoles {
		byID[sr.Role] = sr
	}
	// Map studio canonical roles onto Persona roles where IDs match directly or by common aliases.
	aliasToStudio := map[string]string{
		"pm": "planner", "design": "planner",
		"dev1": "worker", "dev2": "worker",
		"dev3": "worker_alt", "dev4": "worker_alt",
		"review1": "primary_review", "review2": "second_review",
		"supervise": "observer",
	}
	changed := 0
	for k, v := range rolesMap {
		entry, ok := v.(map[string]any)
		if !ok {
			continue
		}
		target, found := byID[k]
		if !found {
			if mapped, ok := aliasToStudio[k]; ok {
				target, found = byID[mapped]
			}
		}
		if !found || target.Provider == "" || target.Model == "" {
			continue
		}
		if entry["launcher"] != target.Provider || entry["model"] != target.Model {
			entry["launcher"] = target.Provider
			entry["model"] = target.Model
			changed++
		}
	}
	if changed == 0 {
		return 0, true, nil
	}
	payload := map[string]any{
		"revision":     raw["revision"],
		"default_role": raw["default_role"],
		"roles":        rolesMap,
	}
	code, err := c.doJSON(ctx, http.MethodPut, "/api/v1/model-roles", payload, nil)
	if err != nil {
		if code == http.StatusMethodNotAllowed || code == http.StatusNotFound {
			return 0, false, nil
		}
		return 0, false, err
	}
	return changed, true, nil
}
