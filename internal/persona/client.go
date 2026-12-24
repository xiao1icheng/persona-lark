package persona

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/redact"
)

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
	Kind          string             `json:"kind"` // question | permission | plan | screen | elicitation
	CreatedAt     string             `json:"created_at,omitempty"`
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
	ID             string           `json:"id"`
	State          string           `json:"state"`
	Title          string           `json:"title,omitempty"`
	ConversationID string           `json:"conversation_id,omitempty"`
	SessionID      string           `json:"session_id,omitempty"`
	Tasks          []map[string]any `json:"tasks"`
}

// ResolvedConversationID returns the conversation/session ID associated with this plan, if present.
func (p TaskPlan) ResolvedConversationID() string {
	if s := strings.TrimSpace(p.ConversationID); s != "" {
		return s
	}
	return strings.TrimSpace(p.SessionID)
}

// TaskNeeds describes why a Persona background task is waiting on the owner (phase == "needs_you").
type TaskNeeds struct {
	Kind  string `json:"kind"`
	Since string `json:"since"`
}

// TaskSummary summarizes one task from GET /api/v1/tasks.
type TaskSummary struct {
	ID         string     `json:"id"`
	Manager    string     `json:"manager,omitempty"`
	Title      string     `json:"title"`
	Phase      string     `json:"phase"`
	UpdatedAt  string     `json:"updated_at,omitempty"`
	AskPending bool       `json:"ask_pending,omitempty"`
	Needs      *TaskNeeds `json:"needs,omitempty"`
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
	State      string       `json:"state,omitempty"`
	Reviews    []TaskReview `json:"reviews,omitempty"`
}

// TaskAgentRef identifies one worker session linked to a Persona task.
type TaskAgentRef struct {
	MachineID string `json:"machine_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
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
		Supervision *TaskSupervision `json:"supervision,omitempty"`
		Agents      []TaskAgentRef   `json:"agents,omitempty"`
	} `json:"task"`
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
		return 0, fmt.Errorf("连接 Persona 失败（%s）：%s", c.BaseURL, redact.Text(err.Error(), c.Token))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return resp.StatusCode, errors.New("Persona 鉴权失败，请检查 ~/.persona/hub.json 令牌")
	}
	if resp.StatusCode >= 400 {
		msg := fmt.Sprintf("HTTP %d", resp.StatusCode)
		var errObj map[string]any
		if json.Unmarshal(raw, &errObj) == nil {
			if s, _ := errObj["error"].(string); s != "" {
				msg = redact.Text(s, c.Token)
			} else if s, _ := errObj["message"].(string); s != "" {
				msg = redact.Text(s, c.Token)
			}
		}
		return resp.StatusCode, fmt.Errorf("Persona 返回错误：%s", msg)
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, fmt.Errorf("解析 Persona 响应失败: %w", err)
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

// ResolveInteraction answers a question/permission/plan interaction.
func (c *Client) ResolveInteraction(ctx context.Context, ixID string, payload map[string]any) error {
	path := fmt.Sprintf("/api/v1/interactions/%s/resolve", url.PathEscape(ixID))
	code, err := c.doJSON(ctx, http.MethodPost, path, payload, nil)
	if err != nil && (code == http.StatusNotFound || code == http.StatusConflict) {
		return nil // already handled directly in Persona app
	}
	return err
}

// ListTaskPlans returns task plans bound to a conversation, or all global plans when sessionID is empty.
func (c *Client) ListTaskPlans(ctx context.Context, sessionID string) ([]TaskPlan, error) {
	var out struct {
		Plans []TaskPlan `json:"plans"`
	}
	path := "/api/v1/task-plans"
	if sid := strings.TrimSpace(sessionID); sid != "" {
		path = fmt.Sprintf("/api/v1/task-plans?conversation=%s", url.QueryEscape(sid))
	}
	_, err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	if err != nil {
		return nil, err
	}
	return out.Plans, nil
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

// StartTaskPlan approves and starts a pending task plan.
func (c *Client) StartTaskPlan(ctx context.Context, planID string) error {
	path := fmt.Sprintf("/api/v1/task-plans/%s/start", url.PathEscape(planID))
	code, err := c.doJSON(ctx, http.MethodPost, path, map[string]any{}, nil)
	if err != nil && (code == http.StatusNotFound || code == http.StatusConflict) {
		return nil
	}
	return err
}

// DismissTaskPlan rejects a pending task plan.
func (c *Client) DismissTaskPlan(ctx context.Context, planID string) error {
	path := fmt.Sprintf("/api/v1/task-plans/%s/dismiss", url.PathEscape(planID))
	code, err := c.doJSON(ctx, http.MethodPost, path, map[string]any{}, nil)
	if err != nil && (code == http.StatusNotFound || code == http.StatusConflict) {
		return nil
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
