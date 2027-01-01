// Author: xiaolicheng
package persona

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
)

func decodeTaskPlanSlice(rawArray []byte) ([]TaskPlan, int, error) {
	var rawItems []json.RawMessage
	if err := json.Unmarshal(rawArray, &rawItems); err != nil {
		return nil, 0, &APIError{Kind: ErrKindDecodeSchema}
	}
	if len(rawItems) == 0 {
		return []TaskPlan{}, 0, nil
	}
	out := make([]TaskPlan, 0, len(rawItems))
	skipped := 0
	for _, itemRaw := range rawItems {
		var pl TaskPlan
		if err := json.Unmarshal(itemRaw, &pl); err != nil {
			skipped++
			continue
		}
		out = append(out, pl)
	}
	// Fail closed if EVERY element in a non-empty array was malformed (unrecognized schema).
	if len(out) == 0 && skipped > 0 {
		return nil, skipped, &APIError{Kind: ErrKindDecodeSchema}
	}
	if skipped > 0 {
		for i := range out {
			out[i].SkippedMalformedInBatch = skipped
		}
	}
	return out, skipped, nil
}

func decodeTaskPlansResponse(raw json.RawMessage) ([]TaskPlan, int, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, 0, &APIError{Kind: ErrKindDecodeSchema}
	}
	if trimmed[0] == '[' {
		return decodeTaskPlanSlice(trimmed)
	}
	if trimmed[0] != '{' {
		return nil, 0, &APIError{Kind: ErrKindDecodeSchema}
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return nil, 0, &APIError{Kind: ErrKindDecodeSchema}
	}
	for _, listKey := range []string{"plans", "task_plans", "items"} {
		b, ok := obj[listKey]
		if !ok {
			continue
		}
		tb := bytes.TrimSpace(b)
		if len(tb) == 0 || bytes.Equal(tb, []byte("null")) {
			return []TaskPlan{}, 0, nil
		}
		if tb[0] != '[' {
			return nil, 0, &APIError{Kind: ErrKindDecodeSchema}
		}
		return decodeTaskPlanSlice(tb)
	}
	if b, ok := obj["plan"]; ok {
		tb := bytes.TrimSpace(b)
		if len(tb) == 0 || bytes.Equal(tb, []byte("null")) {
			return []TaskPlan{}, 0, nil
		}
		if tb[0] != '{' {
			return nil, 0, &APIError{Kind: ErrKindDecodeSchema}
		}
		var pl TaskPlan
		if err := json.Unmarshal(tb, &pl); err != nil {
			return nil, 0, &APIError{Kind: ErrKindDecodeSchema}
		}
		if pl.ResolvedID() == "" && len(pl.Tasks) == 0 {
			return nil, 0, &APIError{Kind: ErrKindDecodeSchema}
		}
		return []TaskPlan{pl}, 0, nil
	}
	return nil, 0, &APIError{Kind: ErrKindDecodeSchema}
}

// ListTaskPlans returns task plans bound to a conversation, or all global plans when sessionID is empty.
func (c *Client) ListTaskPlans(ctx context.Context, sessionID string) ([]TaskPlan, error) {
	path := "/api/v1/task-plans"
	sid := strings.TrimSpace(sessionID)
	if sid != "" {
		path = fmt.Sprintf("/api/v1/task-plans?conversation=%s", url.QueryEscape(sid))
	}
	var raw json.RawMessage
	code, err := c.doJSON(ctx, http.MethodGet, path, nil, &raw)
	if err != nil {
		return nil, err
	}
	plans, skipped, err := decodeTaskPlansResponse(raw)
	if err != nil {
		return nil, &APIError{Kind: ErrKindDecodeSchema, StatusCode: code}
	}
	if skipped > 0 {
		fmt.Fprintf(os.Stderr, "[persona] skipped malformed task-plan item(s) while decoding list (skipped=%d valid=%d)\n", skipped, len(plans))
	}
	for i := range plans {
		if plans[i].ID == "" {
			plans[i].ID = plans[i].ResolvedID()
		}
		if sid != "" && plans[i].ResolvedConversationID() == "" {
			plans[i].ConversationID = sid
		}
	}
	return plans, nil
}

// ListTasks returns the pages read so far and a non-nil error for incomplete
// snapshots. Missing tasks only imply resolution after a complete traversal.
func (c *Client) ListTasks(ctx context.Context) ([]TaskSummary, error) {
	const (
		pageLimit = 200
		maxPages  = 5
	)
	var all []TaskSummary
	seenIDs := map[string]int{}
	seenCursors := map[string]bool{}
	cursor := ""
	for page := 0; page < maxPages; page++ {
		path := fmt.Sprintf("/api/v1/tasks?limit=%d", pageLimit)
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		var out struct {
			deliveryReceipt
			Tasks []TaskSummary `json:"tasks"`
			pageCursor
		}
		_, err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
		if err != nil {
			return all, err
		}
		next, valid := out.cursor()
		if !valid || out.failed() || out.Tasks == nil {
			return all, &APIError{Kind: ErrKindDecodeSchema}
		}
		for _, t := range out.Tasks {
			tid := strings.TrimSpace(t.ID)
			if tid == "" || tid != t.ID {
				return all, &APIError{Kind: ErrKindDecodeSchema}
			}
			if idx, ok := seenIDs[tid]; ok {
				all[idx].Duplicate = true
				continue
			}
			seenIDs[tid] = len(all)
			all = append(all, t)
		}
		if next == "" {
			return all, nil
		}
		if seenCursors[next] {
			return all, &APIError{Kind: ErrKindDecodeSchema}
		}
		seenCursors[next] = true
		cursor = next
	}
	return all, fmt.Errorf("Persona task list exceeds %d pages", maxPages)
}

// GetTask fetches full details (including supervision reviews and options) for one task from GET /api/v1/tasks/{id}.
func (c *Client) GetTask(ctx context.Context, taskID string) (*TaskDetail, error) {
	id := strings.TrimSpace(taskID)
	if id == "" {
		return nil, errors.New("task id is required")
	}
	var out struct {
		deliveryReceipt
		TaskDetail
	}
	path := fmt.Sprintf("/api/v1/tasks/%s", url.PathEscape(id))
	_, err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	if err != nil {
		return nil, err
	}
	if out.failed() || out.Task.ID != id {
		return nil, &APIError{Kind: ErrKindDecodeSchema}
	}
	return &out.TaskDetail, nil
}

func (c *Client) classifyPlanConflict(ctx context.Context, planID string, wantStart bool, code int) error {
	if plans, err := c.ListTaskPlans(ctx, ""); err == nil {
		foundClosed := false
		foundStarted := false
		foundPending := false
		for _, pl := range plans {
			if pl.ResolvedID() != planID {
				continue
			}
			if pl.IsClosed() {
				foundClosed = true
			} else if pl.HasStartedOrTerminalEvidence() {
				foundStarted = true
			} else if pl.NeedsStartApproval() {
				foundPending = true
			}
		}
		if foundClosed {
			if wantStart {
				return &APIError{Kind: ErrKindConflict, StatusCode: code, Cause: ErrPlanStateConflict}
			}
			return nil
		}
		if foundStarted {
			if wantStart {
				return nil
			}
			return &APIError{Kind: ErrKindConflict, StatusCode: code, Cause: ErrPlanStateConflict}
		}
		if foundPending {
			return &APIError{Kind: ErrKindConflict, StatusCode: code, Cause: ErrPlanStillPending}
		}
	}
	// A failed or incomplete global lookup cannot prove a 409 plan is gone.
	// The bridge may still be able to verify it in the owning conversation.
	if code == http.StatusConflict {
		return &APIError{Kind: ErrKindConflict, StatusCode: code}
	}
	return &APIError{Kind: ErrKindConflict, StatusCode: code, Cause: ErrPlanAlreadyHandled}
}

// StartTaskPlan approves and starts a pending task plan.
func (c *Client) StartTaskPlan(ctx context.Context, planID string) error {
	path := fmt.Sprintf("/api/v1/task-plans/%s/start", url.PathEscape(planID))
	code, err := c.doJSON(ctx, http.MethodPost, path, map[string]any{}, nil)
	if err != nil && (code == http.StatusNotFound || code == http.StatusConflict) {
		return c.classifyPlanConflict(ctx, planID, true, code)
	}
	return err
}

// DismissTaskPlan rejects a pending task plan.
func (c *Client) DismissTaskPlan(ctx context.Context, planID string) error {
	path := fmt.Sprintf("/api/v1/task-plans/%s/dismiss", url.PathEscape(planID))
	code, err := c.doJSON(ctx, http.MethodPost, path, map[string]any{}, nil)
	if err != nil && (code == http.StatusNotFound || code == http.StatusConflict) {
		return c.classifyPlanConflict(ctx, planID, false, code)
	}
	return err
}

// ListLaunchers fetches registered launchers from GET /api/v1/launchers.
func (c *Client) ListLaunchers(ctx context.Context) ([]LauncherInfo, error) {
	var out struct {
		Launchers []LauncherInfo `json:"launchers"`
	}
	_, err := c.doJSON(ctx, http.MethodGet, "/api/v1/launchers", nil, &out)
	if err != nil {
		return nil, err
	}
	return out.Launchers, nil
}

// ListAgyProfiles fetches Antigravity multi-account profiles on machineID.
func (c *Client) ListAgyProfiles(ctx context.Context, machineID string) ([]AgyProfileInfo, error) {
	if strings.TrimSpace(machineID) == "" {
		return nil, nil
	}
	var out struct {
		Profiles []AgyProfileInfo `json:"profiles"`
	}
	path := fmt.Sprintf("/api/v1/machines/%s/agy-profiles", url.PathEscape(machineID))
	_, err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	if err != nil {
		return nil, err
	}
	return out.Profiles, nil
}

// CreateAgyProfile registers a new Antigravity backup profile slot (agy@<id>) on machineID.
func (c *Client) CreateAgyProfile(ctx context.Context, machineID, id, displayName string) (*AgyProfileInfo, error) {
	if strings.TrimSpace(machineID) == "" || strings.TrimSpace(id) == "" {
		return nil, errors.New("machine_id and profile id are required")
	}
	body := map[string]any{
		"id":           strings.TrimSpace(id),
		"display_name": strings.TrimSpace(displayName),
	}
	path := fmt.Sprintf("/api/v1/machines/%s/agy-profiles", url.PathEscape(machineID))
	var resp struct {
		Profile AgyProfileInfo `json:"profile"`
	}
	_, err := c.doJSON(ctx, http.MethodPost, path, body, &resp)
	if err != nil {
		return nil, err
	}
	return &resp.Profile, nil
}

// SetAgyProfileEnabled toggles an Antigravity profile's enabled flag on machineID.
func (c *Client) SetAgyProfileEnabled(ctx context.Context, machineID, id string, enabled bool) error {
	if strings.TrimSpace(machineID) == "" || strings.TrimSpace(id) == "" {
		return errors.New("machine_id and profile id are required")
	}
	body := map[string]any{
		"id":      strings.TrimSpace(id),
		"enabled": enabled,
	}
	path := fmt.Sprintf("/api/v1/machines/%s/agy-profiles", url.PathEscape(machineID))
	_, err := c.doJSON(ctx, http.MethodPatch, path, body, nil)
	return err
}

// EnsureAgyPoolAutoFallback upgrades Persona's pool_mode from explicit -> auto_fallback without overwriting pooled.
func (c *Client) EnsureAgyPoolAutoFallback(ctx context.Context, machineID string) error {
	if strings.TrimSpace(machineID) == "" {
		return nil
	}
	path := fmt.Sprintf("/api/v1/machines/%s/agy-profiles", url.PathEscape(machineID))
	var cur struct {
		PoolMode string `json:"pool_mode"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, path, nil, &cur); err != nil {
		return err
	}
	if cur.PoolMode != "" && cur.PoolMode != "explicit" {
		return nil
	}
	_, err := c.doJSON(ctx, http.MethodPatch, path, map[string]any{
		"pool_mode":            "auto_fallback",
		"confirm_non_isolated": true,
	}, nil)
	return err
}

// GetUsageAccounts fetches per-account quota windows from GET /api/v1/usage/windows.
func (c *Client) GetUsageAccounts(ctx context.Context) ([]UsageAccount, error) {
	var out struct {
		Accounts []UsageAccount `json:"accounts"`
	}
	_, err := c.doJSON(ctx, http.MethodGet, "/api/v1/usage/windows", nil, &out)
	if err != nil {
		return nil, err
	}
	return out.Accounts, nil
}

// RefreshUsageWindows triggers an upstream quota refresh on Persona Hub via POST /api/v1/usage/windows/refresh.
func (c *Client) RefreshUsageWindows(ctx context.Context) error {
	_, err := c.doJSON(ctx, http.MethodPost, "/api/v1/usage/windows/refresh", map[string]any{}, nil)
	return err
}

// GetLauncherHealth fetches runtime launcher health records from GET /api/v1/launchers/health.
func (c *Client) GetLauncherHealth(ctx context.Context) ([]LauncherHealthRecord, error) {
	var out struct {
		Records []LauncherHealthRecord `json:"records"`
	}
	_, err := c.doJSON(ctx, http.MethodGet, "/api/v1/launchers/health", nil, &out)
	if err != nil {
		return nil, err
	}
	return out.Records, nil
}

// GetModelRolesRaw fetches the raw GET /api/v1/model-roles snapshot preserving every role field.
func (c *Client) GetModelRolesRaw(ctx context.Context) (*ModelRolesRaw, error) {
	var out ModelRolesRaw
	_, err := c.doJSON(ctx, http.MethodGet, "/api/v1/model-roles", nil, &out)
	if err != nil {
		return nil, err
	}
	if out.Roles == nil {
		out.Roles = map[string]map[string]any{}
	}
	return &out, nil
}

// PutModelRole updates a single role via Persona Hub's per-role endpoint PUT /api/v1/model-roles/{role},
// stripping read-only effective_resolved and passing optimistic revision. Returns (newRevision, httpStatus, err).
func (c *Client) PutModelRole(ctx context.Context, roleID string, revision int, entry map[string]any) (int, int, error) {
	id := strings.TrimSpace(roleID)
	if id == "" {
		return revision, 0, errors.New("role id is required")
	}
	payload := make(map[string]any, len(entry)+1)
	for k, v := range entry {
		if k == "effective_resolved" {
			continue
		}
		payload[k] = v
	}
	payload["revision"] = revision

	var resp struct {
		Revision int `json:"revision"`
	}
	path := fmt.Sprintf("/api/v1/model-roles/%s", url.PathEscape(id))
	code, err := c.doJSON(ctx, http.MethodPut, path, payload, &resp)
	if err != nil {
		return revision, code, err
	}
	if resp.Revision > 0 {
		return resp.Revision, code, nil
	}
	return revision + 1, code, nil
}

// ModelPurpose mirrors one purpose entry from GET /api/v1/model-config.
type ModelPurpose struct {
	ID          string         `json:"id"`
	Name        string         `json:"name,omitempty"`
	Group       string         `json:"group,omitempty"`
	Kind        string         `json:"kind,omitempty"`
	Revision    int            `json:"revision"`
	Fields      []string       `json:"fields,omitempty"`
	ProviderIDs []string       `json:"provider_ids,omitempty"`
	Override    map[string]any `json:"override,omitempty"`
	Effective   map[string]any `json:"effective,omitempty"`
}

// GetModelConfigPurposes fetches all purpose bindings from GET /api/v1/model-config.
func (c *Client) GetModelConfigPurposes(ctx context.Context) ([]ModelPurpose, error) {
	var out struct {
		Purposes []ModelPurpose `json:"purposes"`
	}
	_, err := c.doJSON(ctx, http.MethodGet, "/api/v1/model-config", nil, &out)
	if err != nil {
		return nil, err
	}
	return out.Purposes, nil
}

// PatchModelConfigPurpose updates a single purpose override via PATCH /api/v1/model-config/purposes/{id}
// with optimistic revision check. Returns (httpStatus, err).
func (c *Client) PatchModelConfigPurpose(ctx context.Context, purposeID string, revision int, override map[string]any) (int, error) {
	id := strings.TrimSpace(purposeID)
	if id == "" {
		return 0, errors.New("purpose id is required")
	}
	payload := make(map[string]any, len(override)+1)
	for k, v := range override {
		payload[k] = v
	}
	payload["revision"] = revision
	path := fmt.Sprintf("/api/v1/model-config/purposes/%s", url.PathEscape(id))
	return c.doJSON(ctx, http.MethodPatch, path, payload, nil)
}

func firstNonEmpty(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}
