// Author: xiaolicheng
package persona

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/xiao1icheng/persona-lark/internal/config"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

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
			Timeout:   65 * time.Second,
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
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
	if readErr != nil || len(raw) > 4<<20 {
		return resp.StatusCode, &APIError{Kind: ErrKindDecodeSchema, StatusCode: resp.StatusCode}
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return resp.StatusCode, &APIError{Kind: ErrKindAuth, StatusCode: resp.StatusCode}
	}
	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		if receipt, ok := out.(*deliveryReceipt); ok {
			if json.Unmarshal(raw, receipt) != nil {
				*receipt = deliveryReceipt{Error: strings.TrimSpace(string(raw))}
			}
		}
	}
	if resp.StatusCode >= 400 {
		kind := ErrKindHTTP4xx
		if resp.StatusCode >= 500 {
			kind = ErrKindHTTP5xx
		}
		var errMeta struct {
			Code string `json:"code"`
		}
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &errMeta)
		}
		return resp.StatusCode, &APIError{
			Kind:       kind,
			StatusCode: resp.StatusCode,
			Code:       allowlistedHubErrorCode(errMeta.Code),
		}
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

type pageCursor struct {
	Next string `json:"next_cursor"`
	More *bool  `json:"has_more"`
}

func (p pageCursor) cursor() (string, bool) {
	next := p.Next // A missing or null cursor denotes the last page unless has_more says otherwise.
	return next, strings.TrimSpace(next) == next && (p.More == nil || *p.More == (next != ""))
}

// ListAllSessions is reserved for ownership checks. Never expose a partial registry.
func (c *Client) ListAllSessions(ctx context.Context) ([]SessionSummary, error) {
	var all []SessionSummary
	seen := map[string]bool{}
	path := "/api/v1/sessions?limit=50"
	for range 20 {
		var page struct {
			deliveryReceipt
			Sessions []SessionSummary `json:"sessions"`
			pageCursor
		}
		if _, err := c.doJSON(ctx, http.MethodGet, path, nil, &page); err != nil {
			return nil, err
		}
		next, valid := page.cursor()
		if !valid || page.failed() || len(page.Sessions) == 0 || seen[next] {
			return nil, &APIError{Kind: ErrKindDecodeSchema}
		}
		for _, s := range page.Sessions {
			id := s.ResolvedID()
			if id == "" || strings.TrimSpace(id) != id || (s.ID != "" && s.ID != id) {
				return nil, &APIError{Kind: ErrKindDecodeSchema}
			}
		}
		all = append(all, page.Sessions...)
		if next == "" {
			return all, nil
		}
		seen[next] = true
		path = "/api/v1/sessions?limit=50&cursor=" + url.QueryEscape(next)
	}
	return nil, errors.New("Persona session list exceeds 20 pages")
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

type deliveryReceipt struct {
	OK       *bool  `json:"ok"`
	Error    string `json:"error"`
	Code     string `json:"code"`
	Status   string `json:"status"`
	Delivery string `json:"answer_delivery"`
	Already  bool   `json:"already"`
	Queued   bool   `json:"queued"`
	Durable  bool   `json:"queued_durable"`
}

func (r deliveryReceipt) failed() bool { return r.Error != "" || (r.OK != nil && !*r.OK) }

// SendMessageDetailed only acknowledges an explicit receipt. It does not confirm task progress.
func (c *Client) SendMessageDetailed(ctx context.Context, machineID, sessionID, text, id string) (bool, error) {
	path := fmt.Sprintf("/api/v1/sessions/%s/%s/messages", url.PathEscape(machineID), url.PathEscape(sessionID))
	var r deliveryReceipt
	code, err := c.doJSON(ctx, http.MethodPost, path, map[string]string{"text": text, "client_msg_id": id}, &r)
	for _, block := range []string{"conflict", "already_answered"} {
		if r.Code == block || r.Status == block || r.Error == block {
			return false, &APIError{Kind: ErrKindConflict, StatusCode: code, DecisionBlock: block}
		}
	}
	if err != nil {
		return false, err
	}
	queued := r.Queued || r.Durable || r.Status == "queued"
	known := r.Status == "delivered" || r.Status == "queued" || r.Status == "sent" || r.Status == "ok"
	if code == http.StatusAccepted && !queued || r.failed() || r.Already || r.Code != "" || r.Delivery != "" || r.Status != "" && !known || r.OK == nil && !queued && !known {
		return false, &APIError{Kind: ErrKindDecodeSchema, StatusCode: code}
	}
	return queued, nil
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
		deliveryReceipt
		Interactions []Interaction `json:"interactions"`
		pageCursor
	}
	_, err := c.doJSON(ctx, http.MethodGet, "/api/v1/interactions", nil, &out)
	if err != nil {
		return nil, err
	}
	if next, valid := out.cursor(); !valid || out.failed() || next != "" || out.Interactions == nil {
		return nil, &APIError{Kind: ErrKindDecodeSchema}
	}
	seen := map[string]bool{}
	for _, ix := range out.Interactions {
		if strings.TrimSpace(ix.ID) == "" || ix.ID != strings.TrimSpace(ix.ID) || seen[ix.ID] {
			return nil, &APIError{Kind: ErrKindDecodeSchema}
		}
		seen[ix.ID] = true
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

var queuedConflict = regexp.MustCompile(`(^|[[:space:]:,;])answer_queued($|[[:space:]:,;])`)

// ResolveInteraction answers a question/permission/plan interaction.
// It distinguishes immediate delivery from HTTP 202 / status="queued" (e.g. Codex native_unavailable),
// 404/410 already-handled closures, and 409 active conflicts.
func (c *Client) ResolveInteraction(ctx context.Context, ixID string, payload map[string]any) error {
	path := fmt.Sprintf("/api/v1/interactions/%s/resolve", url.PathEscape(ixID))
	var r deliveryReceipt
	code, err := c.doJSON(ctx, http.MethodPost, path, payload, &r)
	if code == http.StatusConflict && (r.Code == "answer_queued" || queuedConflict.MatchString(r.Error) || r.Status == "answer_queued") {
		return &APIError{Kind: ErrKindConflict, StatusCode: code, Cause: ErrInteractionQueued, QueuePreexisting: true}
	}
	if err == nil {
		if r.failed() || r.Code != "" && r.Code != "answer_queued" {
			return ErrInteractionConflict
		}
		if code == http.StatusAccepted || r.Queued || r.Durable || r.Code == "answer_queued" ||
			r.Status == "queued" || r.Status == "answer_queued" || r.Delivery == "queued" {
			return &APIError{Kind: ErrKindConflict, StatusCode: code, Cause: ErrInteractionQueued, QueuePreexisting: r.Already}
		}
		if r.OK == nil || (r.Status != "" && r.Status != "ok" && r.Status != "resolved" && r.Status != "delivered") || (r.Delivery != "" && r.Delivery != "delivered") {
			return &APIError{Kind: ErrKindDecodeSchema, StatusCode: code}
		}
		if r.Already {
			return &APIError{Kind: ErrKindConflict, StatusCode: code, Cause: ErrInteractionAlreadyHandled}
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
