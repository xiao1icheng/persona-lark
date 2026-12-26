package persona

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
)

// ErrorKind classifies Persona Hub API failures into fixed, bounded diagnostic categories.
type ErrorKind string

const (
	ErrKindAuth         ErrorKind = "auth"
	ErrKindHTTP4xx      ErrorKind = "http_4xx"
	ErrKindHTTP5xx      ErrorKind = "http_5xx"
	ErrKindNetwork      ErrorKind = "network"
	ErrKindTimeout      ErrorKind = "timeout"
	ErrKindCanceled     ErrorKind = "canceled"
	ErrKindConflict     ErrorKind = "conflict"
	ErrKindDecodeSchema ErrorKind = "decode_schema"
	ErrKindUnknown      ErrorKind = "unknown"
)

var (
	// ErrPlanAlreadyHandled indicates the plan returned 404/409 because it was already resolved
	// elsewhere and its exact terminal state could not be confirmed as matching the requested action.
	ErrPlanAlreadyHandled = errors.New("计划已在 Persona 客户端处理")

	// ErrPlanStateConflict indicates the requested action contradicts the plan's actual terminal state
	// (e.g., Start requested on a dismissed/withdrawn plan, or Dismiss requested on a started/completed plan).
	ErrPlanStateConflict = errors.New("计划状态已变更，当前操作与实际终态不一致")

	// ErrPlanStillPending indicates a 404/409 conflict occurred while the plan is still waiting
	// for start approval (e.g., transient lock/revision conflict), so the owner can retry safely.
	ErrPlanStillPending = errors.New("计划仍处于待启动状态，请稍后重试")

	// ErrInteractionQueued indicates Persona accepted the answer into a delivery queue
	// (HTTP 202 or status="queued", e.g. Codex native_unavailable) rather than delivering immediately.
	ErrInteractionQueued = errors.New("回答已排队等待原客户端接收，请回客户端确认")

	// ErrInteractionAlreadyHandled indicates the interaction returned 404/410 (or 409 verified gone)
	// because it was already resolved or withdrawn in Persona/client.
	ErrInteractionAlreadyHandled = errors.New("该确认项已在 Persona 客户端处理")

	// ErrInteractionConflict indicates the interaction returned 409 Conflict while still pending
	// (or liveness could not be confirmed), so the caller must NOT swallow it as resolved.
	ErrInteractionConflict = errors.New("该确认项状态冲突或正被原客户端占用，请在客户端确认")
)

func normalizeErrorKind(k ErrorKind) ErrorKind {
	switch k {
	case ErrKindAuth, ErrKindHTTP4xx, ErrKindHTTP5xx, ErrKindNetwork, ErrKindTimeout, ErrKindCanceled, ErrKindConflict, ErrKindDecodeSchema, ErrKindUnknown:
		return k
	default:
		return ErrKindUnknown
	}
}

// APIError represents a structured, sanitized Persona Hub error without raw upstream free text.
type APIError struct {
	Kind       ErrorKind
	StatusCode int
	Cause      error // optional fixed sentinel (context.Canceled / context.DeadlineExceeded / ErrPlanAlreadyHandled / ErrPlanStateConflict)
}

func (e *APIError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	if errors.Is(e.Cause, ErrPlanStateConflict) {
		return ErrPlanStateConflict.Error()
	}
	if errors.Is(e.Cause, ErrPlanStillPending) {
		return ErrPlanStillPending.Error()
	}
	if errors.Is(e.Cause, ErrPlanAlreadyHandled) {
		return ErrPlanAlreadyHandled.Error()
	}
	if errors.Is(e.Cause, ErrInteractionQueued) {
		return ErrInteractionQueued.Error()
	}
	if errors.Is(e.Cause, ErrInteractionAlreadyHandled) {
		return ErrInteractionAlreadyHandled.Error()
	}
	if errors.Is(e.Cause, ErrInteractionConflict) {
		return ErrInteractionConflict.Error()
	}
	switch normalizeErrorKind(e.Kind) {
	case ErrKindAuth:
		return "Persona 鉴权失败，请检查 ~/.persona/hub.json 令牌"
	case ErrKindHTTP4xx, ErrKindHTTP5xx:
		if e.StatusCode > 0 {
			return fmt.Sprintf("Persona 返回错误：HTTP %d", e.StatusCode)
		}
		return fmt.Sprintf("Persona 返回错误（%s）", normalizeErrorKind(e.Kind))
	case ErrKindTimeout:
		return "连接 Persona 超时（timeout）"
	case ErrKindCanceled:
		return "请求已取消（canceled）"
	case ErrKindConflict:
		if e.StatusCode > 0 {
			return fmt.Sprintf("Persona 状态冲突（HTTP %d）", e.StatusCode)
		}
		return "Persona 状态冲突"
	case ErrKindNetwork:
		return "连接 Persona 失败（network unavailable）"
	case ErrKindDecodeSchema:
		if e.StatusCode > 0 {
			return fmt.Sprintf("解析 Persona 响应结构失败（HTTP %d）", e.StatusCode)
		}
		return "解析 Persona 响应结构失败"
	default:
		return "Persona 请求失败"
	}
}

func extractHTTPStatusCode(s string) int {
	for i := 0; i < len(s); i++ {
		if s[i] < '4' || s[i] > '5' {
			continue
		}
		if i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
			continue
		}
		if i+2 >= len(s) {
			break
		}
		if s[i+1] < '0' || s[i+1] > '9' || s[i+2] < '0' || s[i+2] > '9' {
			continue
		}
		if i+3 < len(s) && s[i+3] >= '0' && s[i+3] <= '9' {
			continue
		}
		if code, err := strconv.Atoi(s[i : i+3]); err == nil && code >= 400 && code < 600 {
			return code
		}
	}
	return 0
}

// ClassifyError maps any error into a strictly whitelisted ErrorKind and optional HTTP status code without exposing free text.
func ClassifyError(err error) (ErrorKind, int) {
	if err == nil {
		return "", 0
	}
	if errors.Is(err, context.Canceled) {
		return ErrKindCanceled, 0
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrKindTimeout, 0
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr != nil {
		return normalizeErrorKind(apiErr.Kind), apiErr.StatusCode
	}
	if errors.Is(err, ErrPlanStateConflict) || errors.Is(err, ErrPlanAlreadyHandled) || errors.Is(err, ErrPlanStillPending) ||
		errors.Is(err, ErrInteractionQueued) || errors.Is(err, ErrInteractionAlreadyHandled) || errors.Is(err, ErrInteractionConflict) {
		return ErrKindConflict, 0
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return ErrKindTimeout, 0
		}
		return ErrKindNetwork, 0
	}
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &syntaxErr) || errors.As(err, &typeErr) {
		return ErrKindDecodeSchema, 0
	}
	low := strings.ToLower(err.Error())
	if strings.Contains(low, "context canceled") || strings.Contains(low, "canceled") {
		return ErrKindCanceled, 0
	}
	if strings.Contains(low, "timeout") || strings.Contains(low, "deadline exceeded") || strings.Contains(low, "超时") {
		return ErrKindTimeout, 0
	}
	if strings.Contains(low, "connection refused") || strings.Contains(low, "dial ") || strings.Contains(low, "eof") || strings.Contains(low, "network") || strings.Contains(low, "no such host") {
		return ErrKindNetwork, 0
	}
	if strings.Contains(low, "unauthorized") || strings.Contains(low, "forbidden") || strings.Contains(low, "鉴权") {
		return ErrKindAuth, extractHTTPStatusCode(low)
	}
	if code := extractHTTPStatusCode(low); code > 0 {
		if code == http.StatusUnauthorized || code == http.StatusForbidden {
			return ErrKindAuth, code
		}
		if code >= 500 {
			return ErrKindHTTP5xx, code
		}
		return ErrKindHTTP4xx, code
	}
	if strings.Contains(low, "schema") || strings.Contains(low, "unmarshal") || strings.Contains(low, "解析") || strings.Contains(low, "json") {
		return ErrKindDecodeSchema, 0
	}
	return ErrKindUnknown, 0
}

// HealthInfo summarizes GET /api/v1/health.
type HealthInfo struct {
	OK       bool     `json:"ok"`
	Version  string   `json:"version"`
	Channel  string   `json:"channel"`
	HubID    string   `json:"hub_id"`
	HubName  string   `json:"hub_name"`
	Features []string `json:"features"`
}

// AssistantInfo summarizes GET /api/v1/assistant.
type AssistantInfo struct {
	MachineID string `json:"machine_id"`
	Launcher  string `json:"launcher"`
}

// LauncherInfo summarizes one registered launcher from GET /api/v1/launchers.
type LauncherInfo struct {
	Name        string   `json:"name"`
	DisplayName string   `json:"display_name,omitempty"`
	Agent       string   `json:"agent,omitempty"`
	Source      string   `json:"source,omitempty"`
	Model       string   `json:"model,omitempty"`
	HasKey      bool     `json:"has_key,omitempty"`
	Machines    []string `json:"machines,omitempty"`
}

// AgyProfileInfo summarizes one Antigravity multi-account profile from GET /api/v1/machines/{id}/agy-profiles.
type AgyProfileInfo struct {
	Launcher       string  `json:"launcher"`
	Enabled        bool    `json:"enabled"`
	SignedIn       bool    `json:"signed_in"`
	ActiveSessions int     `json:"active_sessions"`
	IsolationMode  string  `json:"isolation_mode,omitempty"`
	PoolMode       string  `json:"pool_mode,omitempty"`
	Gemini5h       float64 `json:"gemini_5h,omitempty"`
	ClaudeGPT5h    float64 `json:"claude_gpt_5h,omitempty"`
}

// UsageAccountWindow represents one quota window on a Persona usage account.
type UsageAccountWindow struct {
	Label         string  `json:"label"`
	WindowMinutes int     `json:"window_minutes"`
	UsedPercent   float64 `json:"used_percent"`
	ResetsAt      string  `json:"resets_at,omitempty"`
	Model         string  `json:"model,omitempty"`
}

// UsageAccountUse reflects Persona's active/standby/cooling state for an account.
type UsageAccountUse struct {
	State        string `json:"state,omitempty"`
	CoolingUntil string `json:"cooling_until,omitempty"`
}

// UsageAccount represents one account entry from GET /api/v1/usage/windows.
// AccountLabel is kept strictly in memory for local Codex home matching and must never be persisted or shown to users.
type UsageAccount struct {
	ID               string               `json:"id"`
	Provider         string               `json:"provider"`
	Name             string               `json:"name"`
	Plan             string               `json:"plan,omitempty"`
	AccountLabel     string               `json:"account_label,omitempty"`
	SampledAt        string               `json:"sampled_at,omitempty"`
	StaleAt          string               `json:"stale_at,omitempty"`
	Use              *UsageAccountUse     `json:"use,omitempty"`
	Windows          []UsageAccountWindow `json:"windows"`
	MachineLaunchers map[string][]string  `json:"machine_launchers,omitempty"`
}

// LauncherHealthRecord represents one launcher's runtime health record from GET /api/v1/launchers/health.
type LauncherHealthRecord struct {
	Machine     string   `json:"machine,omitempty"`
	Launcher    string   `json:"launcher"`
	State       string   `json:"state"`
	Kind        string   `json:"kind,omitempty"`
	Error       string   `json:"error,omitempty"`
	Model       string   `json:"model,omitempty"`
	ResetsAt    string   `json:"resets_at,omitempty"`
	CheckedAt   string   `json:"checked_at,omitempty"`
	LimitModels []string `json:"limit_models,omitempty"`
}

// ModelRolesRaw preserves the full unmodeled JSON fields of GET /api/v1/model-roles
// so per-role PUT /api/v1/model-roles/{role} updates never drop prompts or Persona internal keys.
type ModelRolesRaw struct {
	Revision    int                       `json:"revision"`
	DefaultRole string                    `json:"default_role"`
	Roles       map[string]map[string]any `json:"roles"`
}

// SessionSummary describes a Persona session from GET /api/v1/sessions.
type SessionSummary struct {
	Launcher            string `json:"launcher"`
	SessionID           string `json:"session_id"`
	ID                  string `json:"id"`
	MachineID           string `json:"machine_id"`
	Machine             string `json:"machine"`
	Title               string `json:"title"`
	Status              string `json:"status"`
	State               string `json:"state"`
	Activity            string `json:"activity"`
	CurrentSummary      string `json:"current_summary"`
	ActivitySummary     string `json:"activity_summary"`
	Assistant           bool   `json:"assistant"`
	PendingInteractions int    `json:"pending_interactions"`
	UpdatedAt           string `json:"updated_at"`
}

func (s SessionSummary) ResolvedID() string {
	if s.SessionID != "" {
		return s.SessionID
	}
	return s.ID
}

func (s SessionSummary) ResolvedMachine() string {
	if s.MachineID != "" {
		return s.MachineID
	}
	return s.Machine
}

// ResolvedActivity returns the most descriptive human-readable activity summary reported by Persona Hub.
func (s SessionSummary) ResolvedActivity() string {
	for _, cand := range []string{s.CurrentSummary, s.Activity, s.ActivitySummary} {
		if t := strings.TrimSpace(cand); t != "" {
			return t
		}
	}
	return ""
}

// Item represents one message or tool event in /sessions/{mid}/{sid}/items.
type Item struct {
	ID          string         `json:"id"`
	Seq         int            `json:"seq"`
	Role        string         `json:"role"`
	Kind        string         `json:"kind"`
	Text        string         `json:"text"`
	ClientMsgID string         `json:"client_msg_id"`
	ToolName    string         `json:"tool_name"`
	Name        string         `json:"name"`
	Summary     string         `json:"summary"`
	Title       string         `json:"title"`
	Input       map[string]any `json:"input"`
}

// ItemsResponse wraps items returned by Persona.
type ItemsResponse struct {
	History string `json:"history"`
	ToSeq   int    `json:"to_seq"`
	Items   []Item `json:"items"`
}

// InteractionDialogOption represents one selectable menu item inside a Persona kind=="screen" dialog.
type InteractionDialogOption struct {
	Key    string   `json:"key"`
	Label  string   `json:"label"`
	Detail string   `json:"detail,omitempty"`
	Kind   string   `json:"kind,omitempty"`
	Keys   []string `json:"keys,omitempty"`
}

// InteractionDialog carries structured prompt & menu options detected from a terminal screen interaction.
type InteractionDialog struct {
	Question string                    `json:"question,omitempty"`
	Detail   string                    `json:"detail,omitempty"`
	Multi    bool                      `json:"multi,omitempty"`
	Rev      string                    `json:"rev,omitempty"`
	Options  []InteractionDialogOption `json:"options,omitempty"`
}

// Interaction represents a pending question, permission, plan, or terminal screen approval.
type Interaction struct {
	ID            string             `json:"id"`
	MachineID     string             `json:"machine_id,omitempty"`
	SessionID     string             `json:"session_id"`
	SessionTitle  string             `json:"session_title,omitempty"`
	TaskTitle     string             `json:"task_title,omitempty"`
	CWD           string             `json:"cwd,omitempty"`
	Kind             string             `json:"kind"` // question | permission | plan | screen | elicitation
	Agent            string             `json:"agent,omitempty"`
	AgentLabel       string             `json:"agent_label,omitempty"`
	AnswerDelivery   string             `json:"answer_delivery,omitempty"`
	AnswerWaitReason string             `json:"answer_wait_reason,omitempty"`
	CanQueueAnswer   bool               `json:"can_queue_answer,omitempty"`
	CreatedAt        string             `json:"created_at,omitempty"`
	DecisionClass string             `json:"decision_class,omitempty"`
	Summary       string             `json:"summary"`
	ToolTitle     string             `json:"tool_title"`
	ToolName      string             `json:"tool_name"`
	Command       string             `json:"command"`
	Reason        string             `json:"reason"`
	Screen        string             `json:"screen,omitempty"`
	Dialog        *InteractionDialog `json:"dialog,omitempty"`
	Secret        bool               `json:"secret,omitempty"`
	Questions     []map[string]any   `json:"questions"`
	ToolInput     map[string]any     `json:"tool_input"`
}

// TaskPlan represents a multi-step plan waiting for owner confirmation.
type TaskPlan struct {
	ID                      string           `json:"id"`
	PlanID                  string           `json:"plan_id,omitempty"`
	State                   string           `json:"state"`
	Status                  string           `json:"status,omitempty"`
	Phase                   string           `json:"phase,omitempty"`
	Title                   string           `json:"title,omitempty"`
	ConversationID          string           `json:"conversation_id,omitempty"`
	Conversation            string           `json:"conversation,omitempty"`
	SessionID               string           `json:"session_id,omitempty"`
	NeedsStart              *bool            `json:"needs_start,omitempty"`
	AwaitingStart           *bool            `json:"awaiting_start,omitempty"`
	WaitingForStart         *bool            `json:"waiting_for_start,omitempty"`
	RequiresApproval        *bool            `json:"requires_approval,omitempty"`
	CanStart                *bool            `json:"can_start,omitempty"`
	Pending                 *bool            `json:"pending,omitempty"`
	StartedAt               string           `json:"started_at,omitempty"`
	DismissedAt             string           `json:"dismissed_at,omitempty"`
	WithdrawnAt             string           `json:"withdrawn_at,omitempty"`
	CancelledAt             string           `json:"cancelled_at,omitempty"`
	RejectedAt              string           `json:"rejected_at,omitempty"`
	ExpiredAt               string           `json:"expired_at,omitempty"`
	CompletedAt             string           `json:"completed_at,omitempty"`
	UpdatedAt               string           `json:"updated_at,omitempty"`
	Tasks                   []map[string]any `json:"tasks"`
	KnownKeys               []string         `json:"-"`
	UnknownKeyCount         int              `json:"-"`
	ExtraStates             []string         `json:"-"` // preserves nested/merged state values so terminal states are never shadowed
	NestedHasStarted        bool             `json:"-"` // preserves nested subtask started/terminal evidence when outer also has tasks
	SkippedMalformedInBatch int              `json:"-"` // count of malformed sibling entries skipped in the same ListTaskPlans batch
}

var knownTaskPlanKeys = map[string]bool{
	"id": true, "plan_id": true, "planId": true, "plan": true,
	"state": true, "status": true, "phase": true,
	"title": true, "name": true, "summary": true,
	"conversation_id": true, "conversationId": true, "conversation": true,
	"session_id": true, "sessionId": true,
	"needs_start": true, "needsStart": true,
	"awaiting_start": true, "awaitingStart": true,
	"waiting_for_start": true, "waitingForStart": true,
	"requires_approval": true, "requiresApproval": true,
	"can_start": true, "canStart": true,
	"pending":    true,
	"started_at": true, "startedAt": true,
	"dismissed_at": true, "dismissedAt": true,
	"withdrawn_at": true, "withdrawnAt": true,
	"cancelled_at": true, "cancelledAt": true, "canceled_at": true, "canceledAt": true,
	"rejected_at": true, "rejectedAt": true,
	"expired_at": true, "expiredAt": true,
	"completed_at": true, "completedAt": true,
	"updated_at": true, "updatedAt": true,
	"created_at": true, "createdAt": true,
	"tasks": true, "items": true, "steps": true,
}

// FilterKnownTaskPlanKeys returns a sorted slice containing only whitelisted TaskPlan JSON field names.
func FilterKnownTaskPlanKeys(keys []string) []string {
	if len(keys) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(keys))
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if knownTaskPlanKeys[k] && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func extractJSONString(raw map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		b, ok := raw[k]
		if !ok {
			continue
		}
		tb := bytes.TrimSpace(b)
		if len(tb) == 0 || bytes.Equal(tb, []byte("null")) {
			continue
		}
		var s string
		if json.Unmarshal(tb, &s) == nil {
			if t := strings.TrimSpace(s); t != "" {
				return t
			}
		}
	}
	return ""
}

func extractJSONStringOrNestedID(raw map[string]json.RawMessage, key string) string {
	b, ok := raw[key]
	if !ok {
		return ""
	}
	tb := bytes.TrimSpace(b)
	if len(tb) == 0 || bytes.Equal(tb, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(tb, &s) == nil {
		return strings.TrimSpace(s)
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(tb, &obj) == nil && obj != nil {
		return extractJSONString(obj, "id", "session_id", "sessionId", "conversation_id", "conversationId")
	}
	return ""
}

// extractJSONBool preserves JSON tri-state semantics (absent / null -> nil, true -> &true, false -> &false)
// so JSON null never decodes as false and never masks subsequent synonym keys.
func extractJSONBool(raw map[string]json.RawMessage, keys ...string) *bool {
	for _, k := range keys {
		b, ok := raw[k]
		if !ok {
			continue
		}
		tb := bytes.TrimSpace(b)
		if len(tb) == 0 || bytes.Equal(tb, []byte("null")) {
			continue
		}
		var v bool
		if json.Unmarshal(tb, &v) == nil {
			return &v
		}
	}
	return nil
}

// UnmarshalJSON decodes TaskPlan tolerantly across Persona Hub field/casing/envelope variants.
func (p *TaskPlan) UnmarshalJSON(data []byte) error {
	tbData := bytes.TrimSpace(data)
	if len(tbData) == 0 || bytes.Equal(tbData, []byte("null")) || tbData[0] != '{' {
		return &APIError{Kind: ErrKindDecodeSchema}
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(tbData, &raw); err != nil {
		return &APIError{Kind: ErrKindDecodeSchema}
	}
	if len(raw) == 0 {
		return &APIError{Kind: ErrKindDecodeSchema}
	}
	knownKeys := make([]string, 0, len(raw))
	unknownKeyCount := 0
	for k := range raw {
		if knownTaskPlanKeys[k] {
			knownKeys = append(knownKeys, k)
		} else {
			unknownKeyCount++
		}
	}
	if len(knownKeys) == 0 {
		return &APIError{Kind: ErrKindDecodeSchema}
	}
	sort.Strings(knownKeys)

	out := TaskPlan{
		KnownKeys:       knownKeys,
		UnknownKeyCount: unknownKeyCount,
	}
	out.ID = extractJSONString(raw, "id", "plan_id", "planId", "plan")
	out.PlanID = extractJSONString(raw, "plan_id", "planId")
	out.State = extractJSONString(raw, "state")
	out.Status = extractJSONString(raw, "status")
	out.Phase = extractJSONString(raw, "phase")
	out.Title = extractJSONString(raw, "title", "name", "summary")
	out.ConversationID = extractJSONString(raw, "conversation_id", "conversationId")
	out.Conversation = extractJSONStringOrNestedID(raw, "conversation")
	out.SessionID = extractJSONString(raw, "session_id", "sessionId")
	out.NeedsStart = extractJSONBool(raw, "needs_start", "needsStart")
	out.AwaitingStart = extractJSONBool(raw, "awaiting_start", "awaitingStart")
	out.WaitingForStart = extractJSONBool(raw, "waiting_for_start", "waitingForStart")
	out.RequiresApproval = extractJSONBool(raw, "requires_approval", "requiresApproval")
	out.CanStart = extractJSONBool(raw, "can_start", "canStart")
	out.Pending = extractJSONBool(raw, "pending")
	out.StartedAt = extractJSONString(raw, "started_at", "startedAt")
	out.DismissedAt = extractJSONString(raw, "dismissed_at", "dismissedAt")
	out.WithdrawnAt = extractJSONString(raw, "withdrawn_at", "withdrawnAt")
	out.CancelledAt = extractJSONString(raw, "cancelled_at", "cancelledAt", "canceled_at", "canceledAt")
	out.RejectedAt = extractJSONString(raw, "rejected_at", "rejectedAt")
	out.ExpiredAt = extractJSONString(raw, "expired_at", "expiredAt")
	out.CompletedAt = extractJSONString(raw, "completed_at", "completedAt")
	out.UpdatedAt = extractJSONString(raw, "updated_at", "updatedAt")

	for _, tk := range []string{"tasks", "items", "steps"} {
		if b, ok := raw[tk]; ok && len(b) > 0 && string(bytes.TrimSpace(b)) != "null" {
			var tasks []map[string]any
			if json.Unmarshal(b, &tasks) == nil {
				out.Tasks = tasks
				break
			}
		}
	}

	if b, ok := raw["plan"]; ok {
		tb := bytes.TrimSpace(b)
		if len(tb) > 0 && tb[0] == '{' {
			var nested TaskPlan
			if err := json.Unmarshal(tb, &nested); err != nil {
				return &APIError{Kind: ErrKindDecodeSchema}
			}
			if out.ID == "" {
				out.ID = nested.ResolvedID()
			}
			if out.PlanID == "" {
				out.PlanID = nested.PlanID
			}
			// Always preserve ALL nested states alongside outer states so terminal states on either side win.
			out.ExtraStates = appendUniqueNonEmpty(out.ExtraStates, nested.allStateValues()...)
			if out.State == "" {
				out.State = nested.State
			}
			if out.Status == "" {
				out.Status = nested.Status
			}
			if out.Phase == "" {
				out.Phase = nested.Phase
			}
			if out.Title == "" {
				out.Title = nested.Title
			}
			if out.ConversationID == "" {
				out.ConversationID = nested.ConversationID
			}
			if out.Conversation == "" {
				out.Conversation = nested.Conversation
			}
			if out.SessionID == "" {
				out.SessionID = nested.SessionID
			}
			if len(out.Tasks) == 0 && len(nested.Tasks) > 0 {
				out.Tasks = nested.Tasks
			} else if nested.HasStartedOrTerminalEvidence() {
				out.NestedHasStarted = true
			}
			// Merge tri-state boolean flags: explicit false on nested also wins if outer did not set it (or if outer only had stale pending wrapper).
			mergeNestedBool := func(dst **bool, src *bool) {
				if src == nil {
					return
				}
				if *dst == nil || (!*src && **dst) {
					v := *src
					*dst = &v
				}
			}
			mergeNestedBool(&out.NeedsStart, nested.NeedsStart)
			mergeNestedBool(&out.AwaitingStart, nested.AwaitingStart)
			mergeNestedBool(&out.WaitingForStart, nested.WaitingForStart)
			mergeNestedBool(&out.RequiresApproval, nested.RequiresApproval)
			mergeNestedBool(&out.CanStart, nested.CanStart)
			mergeNestedBool(&out.Pending, nested.Pending)
			if out.StartedAt == "" {
				out.StartedAt = nested.StartedAt
			}
			if out.DismissedAt == "" {
				out.DismissedAt = nested.DismissedAt
			}
			if out.WithdrawnAt == "" {
				out.WithdrawnAt = nested.WithdrawnAt
			}
			if out.CancelledAt == "" {
				out.CancelledAt = nested.CancelledAt
			}
			if out.RejectedAt == "" {
				out.RejectedAt = nested.RejectedAt
			}
			if out.ExpiredAt == "" {
				out.ExpiredAt = nested.ExpiredAt
			}
			if out.CompletedAt == "" {
				out.CompletedAt = nested.CompletedAt
			}
			if out.UpdatedAt == "" {
				out.UpdatedAt = nested.UpdatedAt
			}
			out.KnownKeys = FilterKnownTaskPlanKeys(append(out.KnownKeys, nested.KnownKeys...))
			out.UnknownKeyCount += nested.UnknownKeyCount
		}
	}

	if out.State == "" && out.Status != "" {
		out.State = out.Status
	}
	*p = out
	return nil
}

func normalizePlanState(s string) string {
	low := strings.ToLower(strings.TrimSpace(s))
	low = strings.ReplaceAll(low, "-", "_")
	low = strings.ReplaceAll(low, " ", "_")
	return low
}

// ResolvedID returns the canonical plan ID from id / plan_id.
func (p TaskPlan) ResolvedID() string {
	if s := strings.TrimSpace(p.ID); s != "" {
		return s
	}
	return strings.TrimSpace(p.PlanID)
}

// ResolvedConversationID returns the conversation/session ID associated with this plan, if present.
func (p TaskPlan) ResolvedConversationID() string {
	for _, cand := range []string{p.ConversationID, p.Conversation, p.SessionID} {
		if s := strings.TrimSpace(cand); s != "" {
			return s
		}
	}
	return ""
}

func isClosedPlanState(st string) bool {
	switch st {
	case "dismissed", "cancelled", "canceled", "withdrawn", "rejected", "declined", "expired", "aborted", "superseded", "archived":
		return true
	default:
		return false
	}
}

func isCompletedPlanState(st string) bool {
	switch st {
	case "done", "completed", "finished", "succeeded", "closed", "failed", "error":
		return true
	default:
		return false
	}
}

func isExplicitNonPendingPlanState(st string) bool {
	if isClosedPlanState(st) || isCompletedPlanState(st) {
		return true
	}
	switch st {
	case "started", "running", "active", "working", "executing", "in_progress",
		"dispatched", "launched", "queued", "approved", "accepted", "applied",
		"partially_started":
		return true
	default:
		return false
	}
}

func isStrictPendingPlanState(st string) bool {
	switch st {
	case "pending", "proposed", "draft",
		"waiting", "waiting_start", "waiting_for_start",
		"waiting_approval", "waiting_for_approval",
		"waiting_confirmation", "waiting_for_confirmation",
		"waiting_user", "waiting_for_user", "waiting_owner", "waiting_for_owner",
		"awaiting_start", "awaiting_approval", "awaiting_confirmation", "awaiting_user", "awaiting_owner",
		"pending_start", "pending_approval", "pending_confirmation", "pending_user",
		"needs_start", "needs_approval", "needs_confirmation", "needs_you", "needs_user",
		"unstarted", "unconfirmed":
		return true
	default:
		return false
	}
}

func isSoftPendingPlanState(st string) bool {
	switch st {
	case "open", "ready", "created", "planned":
		return true
	default:
		return false
	}
}

func (p TaskPlan) allStateValues() []string {
	states := make([]string, 0, 3+len(p.ExtraStates))
	for _, cand := range []string{p.State, p.Status, p.Phase} {
		if s := normalizePlanState(cand); s != "" {
			states = append(states, s)
		}
	}
	for _, cand := range p.ExtraStates {
		if s := normalizePlanState(cand); s != "" {
			states = append(states, s)
		}
	}
	return states
}

// ResolvedState returns the normalized plan state across state / status / phase / nested states,
// prioritizing closed and terminal/non-pending states over pending states.
func (p TaskPlan) ResolvedState() string {
	states := p.allStateValues()
	for _, s := range states {
		if isClosedPlanState(s) {
			return s
		}
	}
	for _, s := range states {
		if isExplicitNonPendingPlanState(s) {
			return s
		}
	}
	for _, s := range states {
		if isStrictPendingPlanState(s) {
			return s
		}
	}
	for _, s := range states {
		if isSoftPendingPlanState(s) {
			return s
		}
	}
	if len(states) > 0 {
		return states[0]
	}
	return ""
}

// IsClosed reports whether the plan was dismissed, cancelled, withdrawn, rejected, or expired.
// Closed evidence across any state/status/phase/nested state or timestamp always takes precedence over pending labels.
func (p TaskPlan) IsClosed() bool {
	if strings.TrimSpace(p.DismissedAt) != "" ||
		strings.TrimSpace(p.WithdrawnAt) != "" ||
		strings.TrimSpace(p.CancelledAt) != "" ||
		strings.TrimSpace(p.RejectedAt) != "" ||
		strings.TrimSpace(p.ExpiredAt) != "" {
		return true
	}
	for _, s := range p.allStateValues() {
		if isClosedPlanState(s) {
			return true
		}
	}
	return false
}

// IsCompleted reports whether the plan has reached a completed/failed terminal state.
func (p TaskPlan) IsCompleted() bool {
	if strings.TrimSpace(p.CompletedAt) != "" {
		return true
	}
	for _, s := range p.allStateValues() {
		if isCompletedPlanState(s) {
			return true
		}
	}
	return false
}

// HasExplicitNoStart reports whether the plan explicitly declares false on a start-approval boolean flag
// (excluding JSON null/unset, which decode as nil).
func (p TaskPlan) HasExplicitNoStart() bool {
	for _, flag := range []*bool{p.NeedsStart, p.AwaitingStart, p.WaitingForStart, p.RequiresApproval, p.Pending, p.CanStart} {
		if flag != nil {
			return !*flag
		}
	}
	return false
}

func taskMapAlreadyStartedOrClosed(t map[string]any) bool {
	if t == nil {
		return false
	}
	for _, sk := range []string{"state", "status", "phase"} {
		if s, ok := t[sk].(string); ok {
			if isExplicitNonPendingPlanState(normalizePlanState(s)) {
				return true
			}
		}
	}
	for _, idk := range []string{
		"todo_id", "todoId",
		"started_at", "startedAt",
		"completed_at", "completedAt",
		"dismissed_at", "dismissedAt",
		"withdrawn_at", "withdrawnAt",
		"cancelled_at", "cancelledAt", "canceled_at", "canceledAt",
	} {
		if s, ok := t[idk].(string); ok && strings.TrimSpace(s) != "" {
			return true
		}
	}
	return false
}

func taskMapWaitingForStart(t map[string]any) bool {
	if t == nil || taskMapAlreadyStartedOrClosed(t) {
		return false
	}
	for _, bk := range []string{"needs_start", "needsStart", "awaiting_start", "awaitingStart", "waiting_for_start", "waitingForStart", "requires_approval", "requiresApproval", "pending", "can_start", "canStart"} {
		if b, ok := t[bk].(bool); ok {
			return b
		}
	}
	for _, sk := range []string{"state", "status", "phase"} {
		if s, ok := t[sk].(string); ok {
			if isStrictPendingPlanState(normalizePlanState(s)) {
				return true
			}
		}
	}
	return false
}

// HasStartedOrTerminalEvidence reports whether the plan carries any terminal/closed state
// or evidence that execution has already started (started_at, nested evidence, or any running/completed/dispatched subtask).
func (p TaskPlan) HasStartedOrTerminalEvidence() bool {
	if p.IsClosed() || p.IsCompleted() || p.NestedHasStarted || strings.TrimSpace(p.StartedAt) != "" {
		return true
	}
	for _, s := range p.allStateValues() {
		if isExplicitNonPendingPlanState(s) {
			return true
		}
	}
	for _, t := range p.Tasks {
		if taskMapAlreadyStartedOrClosed(t) {
			return true
		}
	}
	return false
}

// NeedsStartApproval reports whether the plan is waiting for the owner to approve/start it.
// Terminal states and started evidence always take absolute precedence over pending flags/states.
func (p TaskPlan) NeedsStartApproval() bool {
	if p.ResolvedID() == "" {
		return false
	}
	if p.HasStartedOrTerminalEvidence() {
		return false
	}
	for _, flag := range []*bool{p.NeedsStart, p.AwaitingStart, p.WaitingForStart, p.RequiresApproval, p.Pending, p.CanStart} {
		if flag != nil {
			return *flag
		}
	}
	st := p.ResolvedState()
	if isStrictPendingPlanState(st) || isSoftPendingPlanState(st) {
		return true
	}
	for _, t := range p.Tasks {
		if taskMapWaitingForStart(t) {
			return true
		}
	}
	return false
}

// HasUnrecognizedState reports whether a plan could not be classified as either
// waiting-for-Start, explicit no-start, or a known started/terminal state (even when tasks is empty).
func (p TaskPlan) HasUnrecognizedState() bool {
	if p.NeedsStartApproval() || p.HasStartedOrTerminalEvidence() {
		return false
	}
	for _, flag := range []*bool{p.NeedsStart, p.AwaitingStart, p.WaitingForStart, p.RequiresApproval, p.Pending, p.CanStart} {
		if flag != nil && !*flag {
			return false
		}
	}
	if p.ResolvedID() == "" {
		return len(p.Tasks) > 0 || len(p.KnownKeys) > 0
	}
	st := p.ResolvedState()
	if st == "" {
		return true
	}
	return !isExplicitNonPendingPlanState(st) && !isStrictPendingPlanState(st) && !isSoftPendingPlanState(st)
}

// TaskNeeds describes why a Persona background task is waiting on the owner (phase == "needs_you").
type TaskNeeds struct {
	Kind  string `json:"kind"`
	Since string `json:"since"`
}

// TaskWorking describes live execution metadata on a working Persona task.
type TaskWorking struct {
	Reason string `json:"reason,omitempty"` // running | reviewing | ...
	Since  string `json:"since,omitempty"`
}

// TaskWait describes why a Persona task is waiting on an external party or upstream dependency.
type TaskWait struct {
	Kind   string `json:"kind,omitempty"` // external | dependency | ...
	Reason string `json:"reason,omitempty"`
	WakeAt string `json:"wake_at,omitempty"`
	Until  string `json:"until,omitempty"`
}

// TaskPipelineSeat captures one verification seat inside a parallel review stage.
type TaskPipelineSeat struct {
	Role  string `json:"role,omitempty"`
	State string `json:"state,omitempty"`
}

// TaskPipelineStage describes one stage inside a Persona role_pipeline.
type TaskPipelineStage struct {
	ID          string             `json:"id,omitempty"`
	Kind        string             `json:"kind,omitempty"`
	Role        string             `json:"role,omitempty"`
	Runtime     string             `json:"runtime,omitempty"`
	Current     bool               `json:"current,omitempty"`
	Done        bool               `json:"done,omitempty"`
	SentBack    bool               `json:"sent_back,omitempty"`
	VerifySeats []TaskPipelineSeat `json:"verify_seats,omitempty"`
}

// TaskRolePipeline captures multi-stage role pipeline progress on a Persona task.
type TaskRolePipeline struct {
	State           string              `json:"state,omitempty"`
	EffectiveState  string              `json:"effective_state,omitempty"`
	Revision        int                 `json:"revision,omitempty"`
	Current         int                 `json:"current,omitempty"`
	Total           int                 `json:"total,omitempty"`
	ReworkRounds    int                 `json:"rework_rounds,omitempty"`
	MaxReworkRounds int                 `json:"max_rework_rounds,omitempty"`
	Stages          []TaskPipelineStage `json:"stages,omitempty"`
	UpdatedAt       string              `json:"updated_at,omitempty"`
}

// TaskSummary summarizes one task from GET /api/v1/tasks.
type TaskSummary struct {
	ID           string            `json:"id"`
	Manager      string            `json:"manager,omitempty"`
	Title        string            `json:"title"`
	Phase        string            `json:"phase"`
	CreatedAt    string            `json:"created_at,omitempty"`
	UpdatedAt    string            `json:"updated_at,omitempty"`
	Project      string            `json:"project,omitempty"`
	Priority     string            `json:"priority,omitempty"`
	AskPending   bool              `json:"ask_pending,omitempty"`
	Needs        *TaskNeeds        `json:"needs,omitempty"`
	Working      *TaskWorking      `json:"working,omitempty"`
	Wait         *TaskWait         `json:"wait,omitempty"`
	RolePipeline *TaskRolePipeline `json:"role_pipeline,omitempty"`
	Supervisor   string            `json:"supervisor,omitempty"`
	Conversation string            `json:"conversation,omitempty"`
	Supervision  *TaskSupervision  `json:"supervision,omitempty"`
}

// IsTerminal reports whether the Persona task has finished or been closed.
func (t TaskSummary) IsTerminal() bool {
	switch strings.ToLower(strings.TrimSpace(t.Phase)) {
	case "done", "completed", "cancelled", "canceled", "archived", "dismissed", "closed":
		return true
	default:
		return false
	}
}

// NeedsOwnerApproval reports whether this live Persona task is explicitly waiting on an owner decision
// (as opposed to waiting on an external colleague or upstream dependency).
func (t TaskSummary) NeedsOwnerApproval() bool {
	if t.IsTerminal() {
		return false
	}
	phaseLow := strings.ToLower(strings.TrimSpace(t.Phase))
	if phaseLow == "needs_you" || phaseLow == "needs_user" {
		return true
	}
	if t.AskPending {
		return true
	}
	if t.Needs != nil && strings.TrimSpace(t.Needs.Kind) != "" {
		return true
	}
	if t.RolePipeline != nil {
		eff := strings.ToLower(strings.TrimSpace(t.RolePipeline.EffectiveState))
		if eff == "" {
			eff = strings.ToLower(strings.TrimSpace(t.RolePipeline.State))
		}
		if eff == "needs_user" || eff == "needs_you" {
			return true
		}
	}
	return false
}

// IsRunning reports whether this Persona task is actively executing in the background.
func (t TaskSummary) IsRunning() bool {
	if t.IsTerminal() || t.NeedsOwnerApproval() {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(t.Phase), "working")
}

// CurrentStage returns the currently active role_pipeline stage when available.
func (t TaskSummary) CurrentStage() *TaskPipelineStage {
	if t.RolePipeline == nil || len(t.RolePipeline.Stages) == 0 {
		return nil
	}
	for i := range t.RolePipeline.Stages {
		if t.RolePipeline.Stages[i].Current {
			return &t.RolePipeline.Stages[i]
		}
	}
	idx := t.RolePipeline.Current
	if idx >= 0 && idx < len(t.RolePipeline.Stages) {
		return &t.RolePipeline.Stages[idx]
	}
	return nil
}

// CurrentRoleSummary returns a concise human-readable role/runtime label for kanban rows.
func (t TaskSummary) CurrentRoleSummary() string {
	st := t.CurrentStage()
	if st == nil {
		return "Persona 后台"
	}
	var activeSeats []string
	for _, seat := range st.VerifySeats {
		if strings.EqualFold(strings.TrimSpace(seat.State), "running") && strings.TrimSpace(seat.Role) != "" {
			activeSeats = append(activeSeats, strings.TrimSpace(seat.Role))
		}
	}
	if len(activeSeats) > 0 {
		return strings.Join(activeSeats, "/")
	}
	role := strings.TrimSpace(st.Role)
	rt := strings.TrimSpace(st.Runtime)
	switch {
	case role != "" && rt != "":
		return fmt.Sprintf("%s (%s)", role, rt)
	case role != "":
		return role
	case rt != "":
		return rt
	default:
		return "Persona 后台"
	}
}

// ProgressSummary returns a single-line human-readable progress text for the queue board.
func (t TaskSummary) ProgressSummary() string {
	if t.NeedsOwnerApproval() {
		if t.Needs != nil && strings.TrimSpace(t.Needs.Kind) != "" {
			return "等待拍板（" + strings.TrimSpace(t.Needs.Kind) + "）"
		}
		return "等待拍板确认"
	}
	if rp := t.RolePipeline; rp != nil && rp.Total > 0 {
		cur := rp.Current + 1
		if cur < 1 {
			cur = 1
		}
		if cur > rp.Total {
			cur = rp.Total
		}
		eff := strings.ToLower(strings.TrimSpace(rp.EffectiveState))
		if eff == "" {
			eff = strings.ToLower(strings.TrimSpace(rp.State))
		}
		prefix := fmt.Sprintf("阶段 %d/%d", cur, rp.Total)
		if eff == "rework" && rp.ReworkRounds > 0 {
			if rp.MaxReworkRounds > 0 {
				prefix = fmt.Sprintf("返工第 %d/%d 轮 · %s", rp.ReworkRounds, rp.MaxReworkRounds, prefix)
			} else {
				prefix = fmt.Sprintf("返工第 %d 轮 · %s", rp.ReworkRounds, prefix)
			}
		}
		roleStr := t.CurrentRoleSummary()
		if roleStr != "" && roleStr != "Persona 后台" {
			return prefix + " · " + roleStr
		}
		return prefix + " · 执行中"
	}
	if t.Working != nil {
		switch strings.ToLower(strings.TrimSpace(t.Working.Reason)) {
		case "reviewing":
			return "Persona 后台复核评审中"
		case "running", "":
			return "Persona 后台执行中"
		default:
			return "Persona 后台：" + strings.TrimSpace(t.Working.Reason)
		}
	}
	return "Persona 后台执行中"
}

// PipelineDetailMarkdown renders a concise stage breakdown for the task detail view.
func (t TaskSummary) PipelineDetailMarkdown() string {
	if t.RolePipeline == nil || len(t.RolePipeline.Stages) == 0 {
		return ""
	}
	rp := t.RolePipeline
	lines := make([]string, 0, len(rp.Stages)+2)
	eff := strings.TrimSpace(rp.EffectiveState)
	if eff == "" {
		eff = strings.TrimSpace(rp.State)
	}
	header := fmt.Sprintf("流水线状态：`%s`（共 %d 阶段", eff, rp.Total)
	if rp.ReworkRounds > 0 {
		header += fmt.Sprintf("，已返工 %d/%d 轮", rp.ReworkRounds, rp.MaxReworkRounds)
	}
	header += "）"
	lines = append(lines, header)
	for i, st := range rp.Stages {
		icon := "⏳"
		switch {
		case st.Current:
			icon = "🔄"
		case st.Done:
			icon = "✅"
		case st.SentBack:
			icon = "↩️"
		}
		label := strings.TrimSpace(st.ID)
		if label == "" {
			label = fmt.Sprintf("stage-%d", i+1)
		}
		rolePart := strings.TrimSpace(st.Role)
		if rt := strings.TrimSpace(st.Runtime); rt != "" {
			if rolePart != "" {
				rolePart += " / " + rt
			} else {
				rolePart = rt
			}
		}
		seatNotes := []string{}
		for _, seat := range st.VerifySeats {
			if strings.TrimSpace(seat.Role) != "" {
				seatNotes = append(seatNotes, fmt.Sprintf("%s:%s", seat.Role, seat.State))
			}
		}
		line := fmt.Sprintf("- %s **%d. %s**", icon, i+1, label)
		if rolePart != "" {
			line += "（" + rolePart + "）"
		}
		if len(seatNotes) > 0 {
			line += " · " + strings.Join(seatNotes, "，")
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func appendUniqueNonEmpty(dst []string, vals ...string) []string {
	for _, raw := range vals {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		dup := false
		for _, ex := range dst {
			if ex == s {
				dup = true
				break
			}
		}
		if !dup {
			dst = append(dst, s)
		}
	}
	return dst
}

// ExplicitSupervisor returns ONLY an explicit supervisor session ID from the task summary
// (never falling back to origin conversation, so writeback replies cannot be misrouted).
func (t TaskSummary) ExplicitSupervisor() string {
	if t.Supervision != nil {
		if s := strings.TrimSpace(t.Supervision.Supervisor); s != "" {
			return s
		}
	}
	return strings.TrimSpace(t.Supervisor)
}

// PlanDiscoveryConversations returns read-only candidate conversation IDs from the task summary
// (including both explicit supervisor and origin conversation for plan discovery).
func (t TaskSummary) PlanDiscoveryConversations() []string {
	var out []string
	if t.Supervision != nil {
		out = appendUniqueNonEmpty(out, t.Supervision.Supervisor)
	}
	out = appendUniqueNonEmpty(out, t.Supervisor, t.Conversation)
	return out
}

// TaskReviewOption describes one owner decision choice inside a supervisor needs_user review.
type TaskReviewOption struct {
	Label         string `json:"label"`
	LeadsTo       string `json:"leads_to,omitempty"`
	GrantsExecute bool   `json:"grants_execute,omitempty"`
}

// TaskReview captures one supervisor review record from GET /api/v1/tasks/{id}.
type TaskReview struct {
	At             string             `json:"at,omitempty"`
	Headline       string             `json:"headline,omitempty"`
	Reason         string             `json:"reason,omitempty"`
	EvidenceDetail string             `json:"evidence_detail,omitempty"`
	CostOfWaiting  string             `json:"cost_of_waiting,omitempty"`
	Recommend      string             `json:"recommend,omitempty"`
	Verdict        string             `json:"verdict,omitempty"`
	WhyOwner       string             `json:"why_owner,omitempty"`
	Options        []TaskReviewOption `json:"options,omitempty"`
}

// TaskSupervision carries supervisor session metadata and review entries for a task.
type TaskSupervision struct {
	Supervisor string       `json:"supervisor,omitempty"`
	MachineID  string       `json:"machine_id,omitempty"`
	Machine    string       `json:"machine,omitempty"`
	State      string       `json:"state,omitempty"`
	Reviews    []TaskReview `json:"reviews,omitempty"`
}

// TaskBrief holds origin conversation metadata from GET /api/v1/tasks/{id}.
type TaskBrief struct {
	Conversation string `json:"conversation,omitempty"`
}

// TaskAgentRef identifies one worker session linked to a Persona task.
type TaskAgentRef struct {
	MachineID string `json:"machine_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

// TaskReviewMeta carries top-level review supervisor routing metadata on GET /api/v1/tasks/{id}.
type TaskReviewMeta struct {
	Supervisor string `json:"supervisor,omitempty"`
	MachineID  string `json:"machine_id,omitempty"`
	Machine    string `json:"machine,omitempty"`
}

// TaskDetail represents the detailed response from GET /api/v1/tasks/{id}.
type TaskDetail struct {
	Task struct {
		ID          string           `json:"id"`
		Title       string           `json:"title"`
		Phase       string           `json:"phase"`
		UpdatedAt   string           `json:"updated_at,omitempty"`
		AskPending  bool             `json:"ask_pending,omitempty"`
		Needs       *TaskNeeds       `json:"needs,omitempty"`
		Brief       *TaskBrief       `json:"brief,omitempty"`
		Supervision *TaskSupervision `json:"supervision,omitempty"`
		Agents      []TaskAgentRef   `json:"agents,omitempty"`
	} `json:"task"`
	Review *TaskReviewMeta `json:"review,omitempty"`
}

// ExplicitSupervisorTarget returns ONLY an explicit supervisor session ID (from supervision.supervisor or
// review.supervisor) and its matching machine ID (never brief.conversation and never an unrelated worker's machine ID).
func (d *TaskDetail) ExplicitSupervisorTarget() (sessionID, machineID string) {
	if d == nil {
		return "", ""
	}
	if d.Task.Supervision != nil {
		if s := strings.TrimSpace(d.Task.Supervision.Supervisor); s != "" {
			sessionID = s
			if m := strings.TrimSpace(d.Task.Supervision.MachineID); m != "" {
				machineID = m
			} else if m := strings.TrimSpace(d.Task.Supervision.Machine); m != "" {
				machineID = m
			}
		}
	}
	if sessionID == "" && d.Review != nil {
		if s := strings.TrimSpace(d.Review.Supervisor); s != "" {
			sessionID = s
			if m := strings.TrimSpace(d.Review.MachineID); m != "" {
				machineID = m
			} else if m := strings.TrimSpace(d.Review.Machine); m != "" {
				machineID = m
			}
		}
	}
	if sessionID != "" && machineID == "" {
		// Only match an agent entry whose session_id equals the supervisor session_id itself.
		for _, ag := range d.Task.Agents {
			if strings.TrimSpace(ag.SessionID) == sessionID && strings.TrimSpace(ag.MachineID) != "" {
				machineID = strings.TrimSpace(ag.MachineID)
				break
			}
		}
	}
	return sessionID, machineID
}

// PlanDiscoveryConversations returns read-only candidate conversation IDs from a task detail
// (explicit supervisor first, followed by brief.conversation for plan discovery only).
func (d *TaskDetail) PlanDiscoveryConversations() []string {
	if d == nil {
		return nil
	}
	var out []string
	if d.Task.Supervision != nil {
		out = appendUniqueNonEmpty(out, d.Task.Supervision.Supervisor)
	}
	if d.Review != nil {
		out = appendUniqueNonEmpty(out, d.Review.Supervisor)
	}
	if d.Task.Brief != nil {
		out = appendUniqueNonEmpty(out, d.Task.Brief.Conversation)
	}
	return out
}

// Client talks to a local or HTTPS Persona Hub using official headers and no proxy hijacking.
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// ResolveHubToken loads the auth token from ~/.persona/hub.json without exposing it in errors.
func ResolveHubToken(personaHome string) (string, error) {
	home := config.ExpandHome(personaHome)
	if home == "" {
		home = config.ExpandHome("~/.persona")
	}
	hubPath := filepath.Join(home, "hub.json")
	raw, err := os.ReadFile(hubPath)
	if err != nil {
		return "", fmt.Errorf("未找到 Persona 配置文件（%s），请先初始化 Persona Hub", hubPath)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return "", errors.New("无法解析 Persona hub.json")
	}
	tok, _ := obj["token"].(string)
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return "", errors.New("Persona hub.json 缺少访问令牌")
	}
	return tok, nil
}

// ResolveDatabaseURL reads the local Persona database_url for pg_dump backup (never returned to UI).
func ResolveDatabaseURL(personaHome string) (string, error) {
	home := config.ExpandHome(personaHome)
	if home == "" {
		home = config.ExpandHome("~/.persona")
	}
	raw, err := os.ReadFile(filepath.Join(home, "hub.json"))
	if err != nil {
		return "", err
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return "", err
	}
	dsn, _ := obj["database_url"].(string)
	return strings.TrimSpace(dsn), nil
}

// NewClient constructs a Persona Hub client with loopback safety checks and proxy bypass.
func NewClient(baseURL, token string) (*Client, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, errors.New("Persona 地址配置无效")
	}
	host := strings.ToLower(u.Hostname())
	if u.Scheme == "http" && host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return nil, errors.New("为保护令牌安全，非本机 Persona 地址必须使用 https://")
	}
	tr := &http.Transport{
		Proxy:               nil, // never let system HTTP_PROXY hijack 127.0.0.1
		MaxIdleConns:        16,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 8 * time.Second,
	}
	return &Client{
		BaseURL: baseURL,
		Token:   strings.TrimSpace(token),
		HTTP: &http.Client{
			Transport: tr,
			Timeout:   30 * time.Second,
		},
	}, nil
}

// NewFromConfig builds a client from Persona Lark Config using dynamic Hub port discovery.
func NewFromConfig(cfg *config.Config) (*Client, error) {
	tok, err := ResolveHubToken(cfg.PersonaHome)
	if err != nil {
		return nil, err
	}
	hubURL, _ := ResolveHubURL(cfg.PersonaHome, cfg.PersonaURL)
	return NewClient(hubURL, tok)
}

func (c *Client) doJSON(ctx context.Context, method, path string, body any, out any) (int, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rdr)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept-Language", "zh-Hans")
	req.Header.Set("X-Persona-Client", "web/1")
	req.Header.Set("X-Persona-Client-Protocol", "2")
	req.Header.Set("X-Persona-Min-Hub-Protocol", "1")
	req.Header.Set("X-Persona-Manager", "assistant")
	req.Header.Set("X-Persona-Features", "managers,persona_contracts_v1,model_configuration,typed_models,model_roles,client_msg_id")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return 0, &APIError{Kind: ErrKindCanceled, Cause: context.Canceled}
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return 0, &APIError{Kind: ErrKindTimeout, Cause: context.DeadlineExceeded}
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return 0, &APIError{Kind: ErrKindTimeout}
		}
		return 0, &APIError{Kind: ErrKindNetwork}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return resp.StatusCode, &APIError{Kind: ErrKindAuth, StatusCode: resp.StatusCode}
	}
	if resp.StatusCode >= 400 {
		kind := ErrKindHTTP4xx
		if resp.StatusCode >= 500 {
			kind = ErrKindHTTP5xx
		}
		return resp.StatusCode, &APIError{Kind: kind, StatusCode: resp.StatusCode}
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, &APIError{Kind: ErrKindDecodeSchema, StatusCode: resp.StatusCode}
		}
	}
	return resp.StatusCode, nil
}

// IssuedWebToken represents a dedicated per-browser credential issued by POST /api/v1/auth/tokens.
// It is revocable individually in Persona Settings -> Devices and never exposes the hub master key.
type IssuedWebToken struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Role  string `json:"role,omitempty"`
	Token string `json:"token"`
}

// IssueWebToken exchanges the local hub auth token for a dedicated, revocable browser token (jd_...).
// It refuses any non-jd_ response to guarantee the hub master key is never placed into a login URL.
func (c *Client) IssueWebToken(ctx context.Context, deviceName string) (*IssuedWebToken, error) {
	if strings.TrimSpace(c.Token) == "" {
		return nil, errors.New("本机缺少 Persona 访问令牌（~/.persona/hub.json），无法自动签发浏览器凭据")
	}
	name := strings.TrimSpace(deviceName)
	if name == "" {
		name = "Persona Lark · 浏览器"
	}
	if len([]rune(name)) > 64 {
		name = string([]rune(name)[:64])
	}
	var resp IssuedWebToken
	_, err := c.doJSON(ctx, http.MethodPost, "/api/v1/auth/tokens", map[string]any{
		"name": name,
		"kind": "web",
	}, &resp)
	if err != nil {
		return nil, err
	}
	resp.Token = strings.TrimSpace(resp.Token)
	resp.ID = strings.TrimSpace(resp.ID)
	if resp.Token == "" || !strings.HasPrefix(resp.Token, "jd_") {
		return nil, errors.New("Persona 未返回标准浏览器专属凭据（jd_），已中止自动换票以保护主密钥")
	}
	return &resp, nil
}

// BuildAutoLoginURL constructs a local/HTTPS Persona Web auto-login URL carrying a dedicated jd_ token
// in the URL fragment (#token=...), which Persona Web consumes immediately and strips via history.replaceState.
func BuildAutoLoginURL(hubURL, webToken string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(hubURL), "/")
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", errors.New("Persona 地址无效")
	}
	if u.Scheme == "http" && !IsLoopbackURL(base) {
		return "", errors.New("非本机 Persona 地址必须使用 https://")
	}
	tok := strings.TrimSpace(webToken)
	if !strings.HasPrefix(tok, "jd_") {
		return "", errors.New("拒绝将非浏览器专属凭据拼入登录链接")
	}
	return base + "/#token=" + url.QueryEscape(tok), nil
}

// Health queries /api/v1/health.
func (c *Client) Health(ctx context.Context) (*HealthInfo, error) {
	var info HealthInfo
	_, err := c.doJSON(ctx, http.MethodGet, "/api/v1/health", nil, &info)
	if err != nil {
		return nil, err
	}
	return &info, nil
}

// Assistant queries /api/v1/assistant to validate token and retrieve default machine_id.
func (c *Client) Assistant(ctx context.Context) (*AssistantInfo, error) {
	var info AssistantInfo
	_, err := c.doJSON(ctx, http.MethodGet, "/api/v1/assistant", nil, &info)
	if err != nil {
		return nil, err
	}
	return &info, nil
}

// ListSessions lists recent sessions.
func (c *Client) ListSessions(ctx context.Context, limit int) ([]SessionSummary, error) {
	if limit <= 0 {
		limit = 50
	}
	var resp struct {
		Sessions []SessionSummary `json:"sessions"`
	}
	_, err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/api/v1/sessions?limit=%d", limit), nil, &resp)
	if err != nil {
		return nil, err
	}
	return resp.Sessions, nil
}

// ConversationOptions specifies optional execution overrides when starting an assistant conversation.
type ConversationOptions struct {
	Launcher string
	Model    string
	Effort   string
}

// StartConversation opens a new Persona assistant conversation.
func (c *Client) StartConversation(ctx context.Context, prompt, clientMsgID string) (machineID, sessionID string, err error) {
	return c.StartConversationWithOptions(ctx, prompt, clientMsgID, ConversationOptions{})
}

// StartConversationWithOptions opens a new Persona assistant conversation with optional model/launcher overrides.
func (c *Client) StartConversationWithOptions(ctx context.Context, prompt, clientMsgID string, opts ConversationOptions) (machineID, sessionID string, err error) {
	var raw map[string]any
	body := map[string]any{
		"prompt":        prompt,
		"client_msg_id": clientMsgID,
	}
	if strings.TrimSpace(opts.Launcher) != "" {
		body["launcher"] = strings.TrimSpace(opts.Launcher)
	}
	if strings.TrimSpace(opts.Model) != "" {
		body["model"] = strings.TrimSpace(opts.Model)
	}
	if strings.TrimSpace(opts.Effort) != "" {
		body["effort"] = strings.TrimSpace(opts.Effort)
	}
	_, err = c.doJSON(ctx, http.MethodPost, "/api/v1/assistant/conversations", body, &raw)
	if err != nil {
		return "", "", err
	}
	sess := raw
	if sub, ok := raw["session"].(map[string]any); ok {
		sess = sub
	}
	mid := firstNonEmpty(sess, "machine_id", "machine")
	sid := firstNonEmpty(sess, "session_id", "id")
	if mid == "" || sid == "" {
		return "", "", errors.New("Persona 未返回有效的会话标识")
	}
	return mid, sid, nil
}

// ResolveRoleExecution looks up a Persona collaboration role's launcher/model/effort via GET /api/v1/model-roles.
func (c *Client) ResolveRoleExecution(ctx context.Context, roleHandle string) (launcher, model, effort string, ok bool) {
	roleHandle = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(roleHandle)), "@")
	if roleHandle == "" {
		return "", "", "", false
	}
	var raw struct {
		Roles map[string]struct {
			Launcher string `json:"launcher"`
			Model    string `json:"model"`
			Effort   string `json:"effort"`
		} `json:"roles"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/model-roles", nil, &raw); err != nil {
		return "", "", "", false
	}
	r, exists := raw.Roles[roleHandle]
	if !exists || strings.TrimSpace(r.Launcher) == "" {
		return "", "", "", false
	}
	return strings.TrimSpace(r.Launcher), strings.TrimSpace(r.Model), strings.TrimSpace(r.Effort), true
}

// SendMessage appends a follow-up turn to an existing Persona session.
func (c *Client) SendMessage(ctx context.Context, machineID, sessionID, text, clientMsgID string) error {
	_, err := c.SendMessageWithReceipt(ctx, machineID, sessionID, text, clientMsgID)
	return err
}

// SendMessageWithReceipt appends a follow-up turn and reports whether Persona queued it
// behind an already-working turn on the target session.
func (c *Client) SendMessageWithReceipt(ctx context.Context, machineID, sessionID, text, clientMsgID string) (bool, error) {
	body := map[string]any{
		"text":          text,
		"client_msg_id": clientMsgID,
	}
	path := fmt.Sprintf("/api/v1/sessions/%s/%s/messages", url.PathEscape(machineID), url.PathEscape(sessionID))
	var out struct {
		Queued        bool `json:"queued"`
		QueuedDurable bool `json:"queued_durable"`
	}
	_, err := c.doJSON(ctx, http.MethodPost, path, body, &out)
	if err != nil {
		return false, err
	}
	return out.Queued || out.QueuedDurable, nil
}

// InterruptSession interrupts an in-flight Persona turn so clicking Stop actually halts execution.
func (c *Client) InterruptSession(ctx context.Context, machineID, sessionID string) error {
	if strings.TrimSpace(machineID) == "" || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	path := fmt.Sprintf("/api/v1/sessions/%s/%s/interrupt", url.PathEscape(machineID), url.PathEscape(sessionID))
	code, err := c.doJSON(ctx, http.MethodPost, path, map[string]any{}, nil)
	if err != nil && (code == http.StatusNotFound || code == http.StatusConflict) {
		return nil // already idle or closed
	}
	return err
}

// GetItems fetches incremental items after seq.
func (c *Client) GetItems(ctx context.Context, machineID, sessionID string, afterSeq int) (*ItemsResponse, error) {
	path := fmt.Sprintf("/api/v1/sessions/%s/%s/items?after_seq=%d", url.PathEscape(machineID), url.PathEscape(sessionID), afterSeq)
	var out ItemsResponse
	_, err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// GetLatestTurnItems fetches turns=1 snapshot (handles compacted/rotated logical history safely).
func (c *Client) GetLatestTurnItems(ctx context.Context, machineID, sessionID string) (*ItemsResponse, error) {
	path := fmt.Sprintf("/api/v1/sessions/%s/%s/items?turns=1", url.PathEscape(machineID), url.PathEscape(sessionID))
	var out ItemsResponse
	_, err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// IsMatchingUserItem reports whether an item represents the user prompt identified by
// clientMsgID or sentText. When both clientMsgID and it.ClientMsgID are present, exact ID
// matching is required so identical repeated prompts from older turns never false-match.
func IsMatchingUserItem(it Item, clientMsgID, sentText string) bool {
	if it.Role != "user" || it.Kind != "text" {
		return false
	}
	if clientMsgID != "" && it.ClientMsgID != "" {
		return it.ClientMsgID == clientMsgID
	}
	want := strings.TrimSpace(sentText)
	utxt := strings.TrimSpace(it.Text)
	if want != "" && utxt != "" && (utxt == want || strings.HasSuffix(utxt, want) || strings.Contains(utxt, want)) {
		return true
	}
	return false
}

// HasMatchingUserTurn reports whether the latest turn snapshot already contains the user
// message identified by clientMsgID or sentText.
func HasMatchingUserTurn(resp *ItemsResponse, clientMsgID, sentText string) bool {
	if resp == nil || len(resp.Items) == 0 {
		return false
	}
	if clientMsgID != "" {
		for i := len(resp.Items) - 1; i >= 0; i-- {
			it := resp.Items[i]
			if it.Role == "user" && it.Kind == "text" && it.ClientMsgID == clientMsgID {
				return true
			}
		}
	}
	want := strings.TrimSpace(sentText)
	if want == "" {
		return false
	}
	for i := len(resp.Items) - 1; i >= 0; i-- {
		it := resp.Items[i]
		if it.Role != "user" || it.Kind != "text" {
			continue
		}
		if clientMsgID != "" && it.ClientMsgID != "" {
			return it.ClientMsgID == clientMsgID
		}
		utxt := strings.TrimSpace(it.Text)
		return utxt != "" && (utxt == want || strings.HasSuffix(utxt, want) || strings.Contains(utxt, want))
	}
	return false
}

// ExtractLatestTurnText safely pulls the final assistant text for the matching clientMsgID or prompt,
// avoiding cross-turn leakage when history is compacted.
func ExtractLatestTurnText(resp *ItemsResponse, clientMsgID, sentText string) string {
	if resp == nil || len(resp.Items) == 0 {
		return ""
	}
	start := -1
	if clientMsgID != "" {
		for i := len(resp.Items) - 1; i >= 0; i-- {
			it := resp.Items[i]
			if it.Role == "user" && it.Kind == "text" && it.ClientMsgID == clientMsgID {
				start = i
				break
			}
		}
	}
	if start < 0 {
		want := strings.TrimSpace(sentText)
		for i := len(resp.Items) - 1; i >= 0; i-- {
			it := resp.Items[i]
			if it.Role != "user" || it.Kind != "text" {
				continue
			}
			utxt := strings.TrimSpace(it.Text)
			// Match either the sent prompt, an explicit wildcard (both clientMsgID & sentText empty),
			// or a Persona interaction-answer relay notice so post-decision turns are always recovered.
			if want == "" && clientMsgID == "" {
				start = i
			} else if utxt != "" && ((want != "" && (utxt == want || strings.HasSuffix(utxt, want) || strings.Contains(utxt, want))) ||
				strings.Contains(utxt, `<persona-context kind="message-source"`) ||
				strings.Contains(utxt, "用户在卡片上回答了")) {
				start = i
			}
			break // only check the latest user node so we never leak a previous turn
		}
	}
	if start < 0 {
		return ""
	}
	var last string
	for _, it := range resp.Items[start+1:] {
		if it.Role == "assistant" && it.Kind == "text" && strings.TrimSpace(it.Text) != "" {
			last = strings.TrimSpace(it.Text)
		}
	}
	return last
}

// ListInteractions returns pending interactions across sessions.
func (c *Client) ListInteractions(ctx context.Context) ([]Interaction, error) {
	var out struct {
		Interactions []Interaction `json:"interactions"`
	}
	_, err := c.doJSON(ctx, http.MethodGet, "/api/v1/interactions", nil, &out)
	if err != nil {
		return nil, err
	}
	return out.Interactions, nil
}

func (c *Client) classifyInteractionConflict(ctx context.Context, ixID string, code int) error {
	if ixList, err := c.ListInteractions(ctx); err == nil {
		for _, ix := range ixList {
			if ix.ID == ixID {
				return &APIError{Kind: ErrKindConflict, StatusCode: code, Cause: ErrInteractionConflict}
			}
		}
		return &APIError{Kind: ErrKindConflict, StatusCode: code, Cause: ErrInteractionAlreadyHandled}
	}
	// Fail closed when liveness cannot be verified so real conflicts are never swallowed as resolved.
	return &APIError{Kind: ErrKindConflict, StatusCode: code, Cause: ErrInteractionConflict}
}

// ResolveInteraction answers a question/permission/plan interaction.
// It distinguishes immediate delivery from HTTP 202 / status="queued" (e.g. Codex native_unavailable),
// 404/410 already-handled closures, and 409 active conflicts.
func (c *Client) ResolveInteraction(ctx context.Context, ixID string, payload map[string]any) error {
	path := fmt.Sprintf("/api/v1/interactions/%s/resolve", url.PathEscape(ixID))
	var respObj struct {
		Status  string `json:"status"`
		Already bool   `json:"already"`
	}
	code, err := c.doJSON(ctx, http.MethodPost, path, payload, &respObj)
	if code == http.StatusAccepted {
		return &APIError{Kind: ErrKindConflict, StatusCode: code, Cause: ErrInteractionQueued}
	}
	if err == nil {
		if strings.EqualFold(strings.TrimSpace(respObj.Status), "queued") {
			return &APIError{Kind: ErrKindConflict, StatusCode: code, Cause: ErrInteractionQueued}
		}
		return nil
	}
	if code == http.StatusNotFound || code == http.StatusGone {
		return &APIError{Kind: ErrKindConflict, StatusCode: code, Cause: ErrInteractionAlreadyHandled}
	}
	if code == http.StatusConflict {
		return c.classifyInteractionConflict(ctx, ixID, code)
	}
	return err
}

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

// ListTasks fetches Persona Hub tasks from GET /api/v1/tasks.
func (c *Client) ListTasks(ctx context.Context) ([]TaskSummary, error) {
	var out struct {
		Tasks []TaskSummary `json:"tasks"`
	}
	_, err := c.doJSON(ctx, http.MethodGet, "/api/v1/tasks", nil, &out)
	if err != nil {
		return nil, err
	}
	return out.Tasks, nil
}

// GetTask fetches full details (including supervision reviews and options) for one task from GET /api/v1/tasks/{id}.
func (c *Client) GetTask(ctx context.Context, taskID string) (*TaskDetail, error) {
	id := strings.TrimSpace(taskID)
	if id == "" {
		return nil, errors.New("task id is required")
	}
	var out TaskDetail
	path := fmt.Sprintf("/api/v1/tasks/%s", url.PathEscape(id))
	_, err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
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
