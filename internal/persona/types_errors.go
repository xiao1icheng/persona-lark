// Author: xiaolicheng
package persona

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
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
	ErrInteractionQueued = errors.New("回答已排队，等待原客户端接收，请勿重复提交")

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

func allowlistedHubErrorCode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "assistant_in_doubt":
		return "assistant_in_doubt"
	case "assistant_offline":
		return "assistant_offline"
	case "timeout":
		return "timeout"
	default:
		return ""
	}
}

// ErrorCode returns the allowlisted Persona Hub machine code when err wraps an *APIError.
func ErrorCode(err error) string {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr != nil {
		return allowlistedHubErrorCode(apiErr.Code)
	}
	return ""
}

// APIError represents a structured, sanitized Persona Hub error without raw upstream free text.
type APIError struct {
	DecisionBlock    string // allowlisted decision conflict, never upstream free text
	Code             string // allowlisted Persona Hub machine code (e.g. assistant_in_doubt / assistant_offline / timeout), never upstream free text
	Kind             ErrorKind
	StatusCode       int
	QueuePreexisting bool  // the Hub already held a queued answer
	Cause            error // optional fixed sentinel (context.Canceled / context.DeadlineExceeded / ErrPlanAlreadyHandled / ErrPlanStateConflict)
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
	switch allowlistedHubErrorCode(e.Code) {
	case "assistant_in_doubt":
		return "Persona 响应超时（连接在发送途中断开，可能已送达，code=assistant_in_doubt）"
	case "assistant_offline":
		return "Persona 助理离线（code=assistant_offline）"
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
	Assistant           bool            `json:"assistant"`
	PendingInteractions int             `json:"pending_interactions"`
	TodoID              string          `json:"todo_id,omitempty"`
	Todo                json.RawMessage `json:"todo,omitempty"`
	TaskID              string          `json:"task_id,omitempty"`
	UpdatedAt           string          `json:"updated_at"`
}

func (s SessionSummary) ResolvedTodoID() string {
	for _, cand := range []string{s.TodoID, s.TaskID} {
		if t := strings.TrimSpace(cand); t != "" {
			return t
		}
	}
	raw := strings.TrimSpace(string(s.Todo))
	if raw == "" || raw == "null" {
		return ""
	}
	var str string
	if json.Unmarshal(s.Todo, &str) == nil && strings.TrimSpace(str) != "" {
		return strings.TrimSpace(str)
	}
	var obj struct {
		ID     string `json:"id"`
		TodoID string `json:"todo_id"`
	}
	if json.Unmarshal(s.Todo, &obj) == nil {
		if t := strings.TrimSpace(obj.ID); t != "" {
			return t
		}
		if t := strings.TrimSpace(obj.TodoID); t != "" {
			return t
		}
	}
	return ""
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

// IsRunning reports whether this Persona session is actively executing a turn right now.
func (s SessionSummary) IsRunning() bool {
	for _, cand := range []string{s.Status, s.State} {
		switch strings.ToLower(strings.TrimSpace(cand)) {
		case "working", "running", "in_progress", "executing":
			return true
		}
	}
	return false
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
	Queued           bool               `json:"queued,omitempty"`
	QueuedDurable    bool               `json:"queued_durable,omitempty"`
	Code             string             `json:"code,omitempty"`
	TaskID           string             `json:"task_id,omitempty"`
	TodoID           string             `json:"todo_id,omitempty"`
	Status           string             `json:"status,omitempty"`
	ID               string             `json:"id"`
	MachineID        string             `json:"machine_id,omitempty"`
	SessionID        string             `json:"session_id"`
	SessionTitle     string             `json:"session_title,omitempty"`
	TaskTitle        string             `json:"task_title,omitempty"`
	CWD              string             `json:"cwd,omitempty"`
	Kind             string             `json:"kind"` // question | permission | plan | screen | elicitation
	Agent            string             `json:"agent,omitempty"`
	AgentLabel       string             `json:"agent_label,omitempty"`
	AnswerDelivery   string             `json:"answer_delivery,omitempty"`
	AnswerWaitReason string             `json:"answer_wait_reason,omitempty"`
	CanQueueAnswer   bool               `json:"can_queue_answer,omitempty"`
	CreatedAt        string             `json:"created_at,omitempty"`
	ExpiresAt        string             `json:"expires_at,omitempty"`
	Reversible       *bool              `json:"reversible,omitempty"`
	DecisionClass    string             `json:"decision_class,omitempty"`
	Summary          string             `json:"summary"`
	ToolTitle        string             `json:"tool_title"`
	ToolName         string             `json:"tool_name"`
	Command          string             `json:"command"`
	Reason           string             `json:"reason"`
	Screen           string             `json:"screen,omitempty"`
	Dialog           *InteractionDialog `json:"dialog,omitempty"`
	Secret           bool               `json:"secret,omitempty"`
	Questions        []map[string]any   `json:"questions"`
	ToolInput        map[string]any     `json:"tool_input"`
}

// KindLabel returns a concise human-readable Chinese label for the interaction kind.
func (ix Interaction) KindLabel() string {
	switch strings.ToLower(strings.TrimSpace(ix.Kind)) {
	case "question":
		return "提问确认"
	case "permission":
		return "权限确认"
	case "plan":
		return "计划确认"
	case "screen":
		return "终端确认"
	case "elicitation":
		return "信息补充"
	default:
		return "待确认"
	}
}

// DisplayTitle picks the most informative human-readable title available on an Interaction.
func (ix Interaction) DisplayTitle() string {
	for _, cand := range []string{
		ix.TaskTitle,
		ix.SessionTitle,
		ix.Summary,
		ix.ToolTitle,
		ix.Reason,
	} {
		if t := strings.TrimSpace(cand); t != "" {
			return t
		}
	}
	if ix.Dialog != nil && strings.TrimSpace(ix.Dialog.Question) != "" {
		return strings.TrimSpace(ix.Dialog.Question)
	}
	for _, q := range ix.Questions {
		for _, k := range []string{"question", "title", "prompt", "header"} {
			if s, ok := q[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	if strings.TrimSpace(ix.ToolName) != "" {
		return strings.TrimSpace(ix.ToolName)
	}
	return "Persona 待确认项"
}

func tailNonEmptyLines(raw string, maxLines int) string {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var clean []string
	for _, l := range lines {
		if t := strings.TrimSpace(l); t != "" {
			clean = append(clean, t)
		}
	}
	if len(clean) > maxLines {
		clean = clean[len(clean)-maxLines:]
	}
	return strings.Join(clean, "\n")
}

// IsNoiseScreenInteraction reports whether a terminal screen interaction is a non-blocking
// CLI rate-limit/upsell menu rather than a real owner decision.
func IsNoiseScreenInteraction(ix Interaction) bool {
	if !strings.EqualFold(strings.TrimSpace(ix.Kind), "screen") {
		return false
	}
	var parts []string
	if ix.Dialog != nil {
		parts = append(parts, ix.Dialog.Question, ix.Dialog.Detail)
		for _, opt := range ix.Dialog.Options {
			parts = append(parts, opt.Label, opt.Detail)
		}
	}
	if len(parts) == 0 && strings.TrimSpace(ix.Screen) != "" {
		parts = append(parts, tailNonEmptyLines(ix.Screen, 12))
	}
	combined := strings.ToLower(strings.Join(parts, "\n"))
	if strings.Contains(combined, "approaching rate limits") &&
		(strings.Contains(combined, "keep current model") ||
			strings.Contains(combined, "lower credit usage") ||
			strings.Contains(combined, "switch to ")) {
		return true
	}
	if strings.Contains(combined, "hide future rate limit reminders about switching models") {
		return true
	}
	return false
}
