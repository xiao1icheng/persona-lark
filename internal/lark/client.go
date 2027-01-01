package lark

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/redact"
)

// BotVerifyResult contains verified bot identity fetched from Lark Open Platform.
type BotVerifyResult struct {
	OK        bool   `json:"ok"`
	AppID     string `json:"app_id"`
	BotOpenID string `json:"bot_open_id"`
	BotName   string `json:"bot_name"`
	Domain    string `json:"domain"`
	Error     string `json:"error,omitempty"`
}

// WikiSpaceItem represents a discovered Lark Wiki space.
type WikiSpaceItem struct {
	SpaceID     string `json:"space_id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// InspectedLink identifies a pasted Lark URL's resource type and token.
type InspectedLink struct {
	Type  string `json:"type"` // wiki_space | docx | drive_folder | base | sheets | slides | unknown
	Token string `json:"token"`
	Title string `json:"title"`
	URL   string `json:"url"`
}

// CLIClient wraps lark-cli for a specific bot profile (command-bot or digest-bot).
type CLIClient struct {
	Bin     string
	Profile string
	Timeout time.Duration
}

// NewCLIClient constructs a lark-cli wrapper, automatically resolving nvm/Homebrew PATH if bare name is given.
func NewCLIClient(bin, profile string) *CLIClient {
	if strings.TrimSpace(bin) == "" {
		bin = "lark-cli"
	}
	return &CLIClient{
		Bin:     config.ResolveBinary(bin),
		Profile: strings.TrimSpace(profile),
		Timeout: 40 * time.Second,
	}
}

func (c *CLIClient) runJSON(ctx context.Context, stdinBody string, args ...string) (map[string]any, error) {
	return c.runJSONInDir(ctx, "", stdinBody, args...)
}

func (c *CLIClient) runJSONInDir(ctx context.Context, workDir, stdinBody string, args ...string) (map[string]any, error) {
	runCtx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()

	fullArgs := make([]string, 0, len(args)+2)
	if c.Profile != "" {
		fullArgs = append(fullArgs, "--profile", c.Profile)
	}
	fullArgs = append(fullArgs, args...)

	cmd := exec.CommandContext(runCtx, c.Bin, fullArgs...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	if stdinBody != "" {
		cmd.Stdin = strings.NewReader(stdinBody)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	outStr := strings.TrimSpace(stdout.String())
	errStr := strings.TrimSpace(stderr.String())

	var parsed map[string]any
	for _, chunk := range []string{outStr, errStr} {
		if chunk == "" {
			continue
		}
		var cand map[string]any
		if json.Unmarshal([]byte(chunk), &cand) == nil && cand != nil {
			parsed = cand
			if ok, _ := cand["ok"].(bool); ok {
				break
			}
		}
	}
	if err == nil && parsed != nil {
		if ok, hasOK := parsed["ok"].(bool); !hasOK || ok {
			return parsed, nil
		}
	}
	detail := errStr
	if detail == "" {
		detail = outStr
	}
	if detail == "" && err != nil {
		detail = err.Error()
	}
	return parsed, fmt.Errorf("lark-cli failed: %s", redact.Text(detail))
}

// Ping verifies bot connectivity via /open-apis/bot/v3/info.
func (c *CLIClient) Ping(ctx context.Context) (string, error) {
	data, err := c.runJSON(ctx, "", "api", "GET", "/open-apis/bot/v3/info", "--as", "bot")
	if err != nil {
		return "", err
	}
	if d, ok := data["data"].(map[string]any); ok {
		if bot, ok := d["bot"].(map[string]any); ok {
			if name, _ := bot["app_name"].(string); name != "" {
				return name, nil
			}
		}
	}
	return "connected", nil
}

func targetFlag(targetID string) string {
	if strings.HasPrefix(strings.TrimSpace(targetID), "ou_") {
		return "--user-id"
	}
	return "--chat-id"
}

func marshalCard(card map[string]any) ([]byte, error) {
	b, err := json.Marshal(card)
	if len(b) > cards.MaxCardBytes {
		return nil, fmt.Errorf("卡片超过 %d 字节，已阻止发送", cards.MaxCardBytes)
	}
	return b, err
}

// SendCard sends a Card 2.0 interactive message to chatID (oc_...), user open_id (ou_...), or tenant-wide union_id (on_...) and returns message_id.
func (c *CLIClient) SendCard(ctx context.Context, chatID string, card map[string]any) (string, error) {
	b, err := marshalCard(card)
	if err != nil {
		return "", err
	}
	target := strings.TrimSpace(chatID)
	if strings.HasPrefix(target, "on_") {
		body, err := json.Marshal(map[string]string{
			"receive_id": target,
			"msg_type":   "interactive",
			"content":    string(b),
		})
		if err != nil {
			return "", err
		}
		res, err := c.runJSON(ctx, "", "api", "POST", "/open-apis/im/v1/messages", "--as", "bot", "--params", `{"receive_id_type":"union_id"}`, "--data", string(body))
		if err != nil {
			return "", err
		}
		return extractMessageID(res), nil
	}
	res, err := c.runJSON(ctx, string(b), "im", "+messages-send", "--as", "bot", targetFlag(target), target, "--msg-type", "interactive", "--content", "-")
	if err != nil {
		return "", err
	}
	return extractMessageID(res), nil
}

// ReplyCard replies to messageID with a Card 2.0 interactive card.
func (c *CLIClient) ReplyCard(ctx context.Context, messageID string, card map[string]any, inThread bool) (string, error) {
	b, err := marshalCard(card)
	if err != nil {
		return "", err
	}
	args := []string{"im", "+messages-reply", "--as", "bot", "--message-id", messageID}
	if inThread {
		args = append(args, "--reply-in-thread")
	}
	args = append(args, "--msg-type", "interactive", "--content", "-")
	res, err := c.runJSON(ctx, string(b), args...)
	if err != nil {
		return "", err
	}
	return extractMessageID(res), nil
}

// SendText sends a plain text message to a chat (oc_...), user open_id (ou_...), or tenant-wide union_id (on_...).
func (c *CLIClient) SendText(ctx context.Context, chatID, text string) (string, error) {
	target := strings.TrimSpace(chatID)
	if strings.HasPrefix(target, "on_") {
		contentBytes, err := json.Marshal(map[string]string{"text": text})
		if err != nil {
			return "", err
		}
		body, err := json.Marshal(map[string]string{
			"receive_id": target,
			"msg_type":   "text",
			"content":    string(contentBytes),
		})
		if err != nil {
			return "", err
		}
		res, err := c.runJSON(ctx, "", "api", "POST", "/open-apis/im/v1/messages", "--as", "bot", "--params", `{"receive_id_type":"union_id"}`, "--data", string(body))
		if err != nil {
			return "", err
		}
		return extractMessageID(res), nil
	}
	res, err := c.runJSON(ctx, "", "im", "+messages-send", "--as", "bot", targetFlag(target), target, "--text", text)
	if err != nil {
		return "", err
	}
	return extractMessageID(res), nil
}

// SendMarkdown sends a rich-text Markdown message as bot to a chat (oc_...) or user open_id (ou_...).
func (c *CLIClient) SendMarkdown(ctx context.Context, chatID, markdown string) (string, error) {
	target := strings.TrimSpace(chatID)
	if target == "" {
		return "", errors.New("chat_id is required")
	}
	res, err := c.runJSON(ctx, "", "im", "+messages-send", "--as", "bot", targetFlag(target), target, "--markdown", markdown)
	if err != nil {
		return "", err
	}
	return extractMessageID(res), nil
}

// ReplyMarkdown replies to messageID with a rich-text Markdown message as bot.
func (c *CLIClient) ReplyMarkdown(ctx context.Context, messageID, markdown string, inThread bool) (string, error) {
	mid := strings.TrimSpace(messageID)
	if mid == "" {
		return "", errors.New("message_id is required")
	}
	args := []string{"im", "+messages-reply", "--as", "bot", "--message-id", mid}
	if inThread {
		args = append(args, "--reply-in-thread")
	}
	args = append(args, "--markdown", markdown)
	res, err := c.runJSON(ctx, "", args...)
	if err != nil {
		return "", err
	}
	return extractMessageID(res), nil
}

// PatchCard updates an already sent Card 2.0 message in place.
func (c *CLIClient) PatchCard(ctx context.Context, messageID string, card map[string]any) error {
	mid := strings.TrimSpace(messageID)
	if mid == "" || strings.ContainsAny(mid, "/\\?# \t\r\n") {
		return errors.New("invalid message_id for PatchCard")
	}
	cardBytes, err := marshalCard(card)
	if err != nil {
		return err
	}
	bodyBytes, err := json.Marshal(map[string]string{"content": string(cardBytes)})
	if err != nil {
		return err
	}
	_, err = c.runJSON(ctx, "", "api", "PATCH", fmt.Sprintf("/open-apis/im/v1/messages/%s", url.PathEscape(mid)), "--as", "bot", "--data", string(bodyBytes))
	return err
}

// AddReaction attaches a bot emoji reaction (e.g. "OK", "OnIt") to messageID as an instant receipt.
func (c *CLIClient) AddReaction(ctx context.Context, messageID, emojiType string) error {
	mid := strings.TrimSpace(messageID)
	emoji := strings.TrimSpace(emojiType)
	if mid == "" {
		return errors.New("message_id is required")
	}
	if emoji == "" {
		emoji = "OK"
	}
	bodyBytes, err := json.Marshal(map[string]any{
		"reaction_type": map[string]string{"emoji_type": emoji},
	})
	if err != nil {
		return err
	}
	_, err = c.runJSON(ctx, "", "api", "POST", fmt.Sprintf("/open-apis/im/v1/messages/%s/reactions", url.PathEscape(mid)), "--as", "bot", "--data", string(bodyBytes))
	return err
}

// GetMessage reads back a single message by message_id using bot identity (requires im:message:readonly or im:message).
func (c *CLIClient) GetMessage(ctx context.Context, messageID string) (map[string]any, error) {
	mid := strings.TrimSpace(messageID)
	if mid == "" {
		return nil, errors.New("message_id is required")
	}
	return c.runJSON(ctx, "", "api", "GET", fmt.Sprintf("/open-apis/im/v1/messages/%s", url.PathEscape(mid)), "--as", "bot")
}

// VerifyMessage performs post-send readback verification for a delivered message ID.
// Returns (exists, scopeMissing, err). If bot lacks im:message:readonly (99991672),
// scopeMissing=true so callers can record unverified delivery transparently without duplicate retries.
func (c *CLIClient) VerifyMessage(ctx context.Context, messageID string) (bool, bool, error) {
	mid := strings.TrimSpace(messageID)
	if mid == "" {
		return false, false, errors.New("empty message_id")
	}
	res, err := c.GetMessage(ctx, mid)
	if err != nil {
		low := strings.ToLower(err.Error())
		if strings.Contains(low, "99991672") || strings.Contains(low, "im:message:readonly") || strings.Contains(low, "missing scope") || strings.Contains(low, "access denied") {
			return false, true, err
		}
		if strings.Contains(low, "230001") || strings.Contains(low, "230011") || strings.Contains(low, "not found") || strings.Contains(low, "deleted") {
			return false, false, nil
		}
		return false, false, err
	}
	data, _ := res["data"].(map[string]any)
	if items, ok := data["items"].([]any); ok {
		for _, it := range items {
			m, ok := it.(map[string]any)
			if !ok {
				continue
			}
			id, _ := m["message_id"].(string)
			del, _ := m["deleted"].(bool)
			if id == mid {
				return !del, false, nil
			}
		}
		return false, false, nil
	}
	if id, _ := data["message_id"].(string); id == mid {
		del, _ := data["deleted"].(bool)
		return !del, false, nil
	}
	return false, false, errors.New("unexpected get_message payload")
}

// ListChatMessages lists recent messages in a chat (oc_...) or P2P user (ou_...) for triage / catch-up.
func (c *CLIClient) ListChatMessages(ctx context.Context, chatID string, since time.Time) ([]map[string]any, error) {
	start := since.Format(time.RFC3339)
	target := strings.TrimSpace(chatID)
	res, err := c.runJSON(ctx, "", "im", "+chat-messages-list", "--as", "bot", targetFlag(target), target, "--start", start, "--order", "asc", "--no-reactions", "--page-size", "50")
	if err != nil {
		return nil, err
	}
	data, _ := res["data"].(map[string]any)
	rawList, _ := data["messages"].([]any)
	out := make([]map[string]any, 0, len(rawList))
	for _, it := range rawList {
		if m, ok := it.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out, nil
}

// ListWikiSpaces enumerates accessible Lark Wiki spaces reusing logged-in lark-cli auth (zero extra keys).
func (c *CLIClient) ListWikiSpaces(ctx context.Context) ([]WikiSpaceItem, error) {
	res, err := c.runJSON(ctx, "", "wiki", "+space-list")
	if err != nil {
		return nil, err
	}
	data, _ := res["data"].(map[string]any)
	rawItems, _ := data["items"].([]any)
	if len(rawItems) == 0 {
		rawItems, _ = data["spaces"].([]any)
	}
	out := make([]WikiSpaceItem, 0, len(rawItems))
	for _, item := range rawItems {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		sid, _ := m["space_id"].(string)
		name, _ := m["name"].(string)
		desc, _ := m["description"].(string)
		if sid != "" {
			out = append(out, WikiSpaceItem{SpaceID: sid, Name: name, Description: desc})
		}
	}
	return out, nil
}

var (
	reWikiURL   = regexp.MustCompile(`/wiki/([A-Za-z0-9_-]+)`)
	reDocxURL   = regexp.MustCompile(`/docx/([A-Za-z0-9_-]+)`)
	reFolderURL = regexp.MustCompile(`/drive/folder/([A-Za-z0-9_-]+)`)
	reBaseURL   = regexp.MustCompile(`/base/([A-Za-z0-9_-]+)`)
	reSheetsURL = regexp.MustCompile(`/sheets/([A-Za-z0-9_-]+)`)
)

// ParseLink classifies a pasted Lark/Feishu URL purely from path pattern without requiring network access.
func ParseLink(rawURL string) InspectedLink {
	u := strings.TrimSpace(rawURL)
	out := InspectedLink{URL: u, Type: "unknown"}
	switch {
	case reWikiURL.MatchString(u):
		out.Type = "wiki_space"
		out.Token = reWikiURL.FindStringSubmatch(u)[1]
		out.Title = "Wiki 节点 " + out.Token[:min(8, len(out.Token))]
	case reDocxURL.MatchString(u):
		out.Type = "docx"
		out.Token = reDocxURL.FindStringSubmatch(u)[1]
		out.Title = "云文档 " + out.Token[:min(8, len(out.Token))]
	case reFolderURL.MatchString(u):
		out.Type = "drive_folder"
		out.Token = reFolderURL.FindStringSubmatch(u)[1]
		out.Title = "云盘文件夹 " + out.Token[:min(8, len(out.Token))]
	case reBaseURL.MatchString(u):
		out.Type = "base"
		out.Token = reBaseURL.FindStringSubmatch(u)[1]
		out.Title = "多维表格 " + out.Token[:min(8, len(out.Token))]
	case reSheetsURL.MatchString(u):
		out.Type = "sheets"
		out.Token = reSheetsURL.FindStringSubmatch(u)[1]
		out.Title = "电子表格 " + out.Token[:min(8, len(out.Token))]
	default:
		if parsed, err := url.Parse(u); err == nil && parsed.Path != "" {
			out.Token = strings.Trim(parsed.Path, "/")
			out.Title = out.Token
		}
	}
	return out
}

// VerifyBotCredentials verifies AppID + AppSecret directly against the official Lark/Feishu Open API
// and retrieves bot_open_id and app_name without persisting plaintext secrets to disk.
func VerifyBotCredentials(ctx context.Context, domain, appID, appSecret string) BotVerifyResult {
	domain = strings.TrimSpace(domain)
	if domain != "feishu.cn" {
		domain = "larksuite.com"
	}
	appID = strings.TrimSpace(appID)
	appSecret = strings.TrimSpace(appSecret)
	if appID == "" || appSecret == "" {
		return BotVerifyResult{OK: false, Domain: domain, Error: "App ID 与 App Secret 均不能为空"}
	}
	apiBase := "https://open." + domain
	httpClient := &http.Client{Timeout: 12 * time.Second}

	tokReqBody, _ := json.Marshal(map[string]string{
		"app_id":     appID,
		"app_secret": appSecret,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiBase+"/open-apis/auth/v3/tenant_access_token/internal", bytes.NewReader(tokReqBody))
	if err != nil {
		return BotVerifyResult{OK: false, AppID: appID, Domain: domain, Error: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return BotVerifyResult{OK: false, AppID: appID, Domain: domain, Error: "连接开放平台失败：" + redact.Text(err.Error(), appSecret)}
	}
	defer resp.Body.Close()
	rawTok, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var tokResp struct {
		Code              int    `json:"code"`
		Msg               string `json:"msg"`
		TenantAccessToken string `json:"tenant_access_token"`
	}
	if err := json.Unmarshal(rawTok, &tokResp); err != nil || tokResp.Code != 0 || tokResp.TenantAccessToken == "" {
		return BotVerifyResult{OK: false, AppID: appID, Domain: domain, Error: fmt.Sprintf("开放平台鉴权失败（code=%d %s）", tokResp.Code, tokResp.Msg)}
	}

	infoReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, apiBase+"/open-apis/bot/v3/info", nil)
	infoReq.Header.Set("Authorization", "Bearer "+tokResp.TenantAccessToken)
	infoResp, err := httpClient.Do(infoReq)
	if err != nil {
		return BotVerifyResult{OK: false, AppID: appID, Domain: domain, Error: "获取 Bot 信息失败：" + redact.Text(err.Error(), appSecret, tokResp.TenantAccessToken)}
	}
	defer infoResp.Body.Close()
	rawInfo, _ := io.ReadAll(io.LimitReader(infoResp.Body, 1<<20))
	var botInfo struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Bot  struct {
			OpenID  string `json:"open_id"`
			AppName string `json:"app_name"`
		} `json:"bot"`
	}
	if err := json.Unmarshal(rawInfo, &botInfo); err != nil || botInfo.Code != 0 {
		return BotVerifyResult{OK: false, AppID: appID, Domain: domain, Error: fmt.Sprintf("读取 Bot 身份失败（code=%d %s），请确认应用已启用机器人能力", botInfo.Code, botInfo.Msg)}
	}
	return BotVerifyResult{
		OK:        true,
		AppID:     appID,
		BotOpenID: botInfo.Bot.OpenID,
		BotName:   botInfo.Bot.AppName,
		Domain:    domain,
	}
}

// EventStream runs `lark-cli event consume <eventKey> --as bot` with exponential backoff and open stdin.
type EventStream struct {
	Bin      string
	Profile  string
	EventKey string
}

// Run streams parsed JSON events to handler until ctx is canceled.
func (s *EventStream) Run(ctx context.Context, handler func(map[string]any)) error {
	if strings.TrimSpace(s.Bin) == "" {
		s.Bin = "lark-cli"
	}
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		started := time.Now()
		err := s.runOnce(ctx, handler)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Since(started) > 30*time.Second {
			backoff = time.Second
		}
		if err != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			backoff *= 2
			if backoff > 60*time.Second {
				backoff = 60 * time.Second
			}
		}
	}
}

func (s *EventStream) runOnce(ctx context.Context, handler func(map[string]any)) error {
	args := []string{}
	if s.Profile != "" {
		args = append(args, "--profile", s.Profile)
	}
	args = append(args, "event", "consume", s.EventKey, "--as", "bot")
	cmd := exec.CommandContext(ctx, s.Bin, args...)
	// Keep stdin open: lark-cli treats stdin EOF as a stop signal.
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer stdinPipe.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(line), &ev) == nil && ev != nil {
			handler(ev)
		}
	}
	waitErr := cmd.Wait()
	if scanErr := sc.Err(); scanErr != nil && !errors.Is(scanErr, io.EOF) {
		return scanErr
	}
	return waitErr
}

// InitCLIProfile binds a named lark-cli profile non-interactively via --app-secret-stdin
// so the App Secret never appears in process arguments or logs.
func InitCLIProfile(ctx context.Context, bin, profile, domain, appID, appSecret string) error {
	if strings.TrimSpace(bin) == "" {
		bin = "lark-cli"
	}
	profile = strings.TrimSpace(profile)
	appID = strings.TrimSpace(appID)
	appSecret = strings.TrimSpace(appSecret)
	if profile == "" || appID == "" || appSecret == "" {
		return errors.New("profile、app_id 与 app_secret 均不能为空")
	}
	brand := "lark"
	if strings.TrimSpace(domain) == "feishu.cn" {
		brand = "feishu"
	}
	runCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin,
		"config", "init",
		"--name", profile,
		"--app-id", appID,
		"--app-secret-stdin",
		"--brand", brand,
		"--force-init",
	)
	cmd.Stdin = strings.NewReader(appSecret + "\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("初始化 lark-cli profile %q 失败：%s", profile, redact.Text(err.Error()+" "+string(out), appSecret))
	}
	return nil
}

// CheckCLIProfile inspects whether a named lark-cli profile is configured and readable.
func CheckCLIProfile(ctx context.Context, bin, profile string) (bool, string) {
	if strings.TrimSpace(bin) == "" {
		bin = "lark-cli"
	}
	if strings.TrimSpace(profile) == "" {
		return false, "未设置 profile 名称"
	}
	runCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	out, err := exec.CommandContext(runCtx, bin, "--profile", profile, "config", "show").CombinedOutput()
	if err != nil {
		return false, "尚未在 lark-cli 中初始化该 profile"
	}
	txt := strings.TrimSpace(string(out))
	if txt == "" || strings.Contains(strings.ToLower(txt), "not configured") {
		return false, "profile 未完成配置"
	}
	return true, "lark-cli profile 已就绪"
}

// RecommendedScopesJSON returns minimal Feishu/Lark Open Platform scope JSON for Command & Digest bots.
func RecommendedScopesJSON() map[string]any {
	return map[string]any{
		"command_bot_scopes": []string{
			"im:message",
			"im:message.p2p_msg:readonly",
			"im:message.group_at_msg:readonly",
			"im:message:send_as_bot",
			"im:message:update",
			"im:message.reactions:write_only",
			"im:resource",
			"wiki:wiki:readonly",
			"docx:document:readonly",
			"drive:drive:readonly",
		},
		"digest_bot_scopes": []string{
			"im:message:send_as_bot",
			"im:message:update",
		},
		"events": []string{
			"im.message.receive_v1",
			"card.action.trigger",
		},
	}
}

func extractMessageID(res map[string]any) string {
	if d, ok := res["data"].(map[string]any); ok {
		if mid, _ := d["message_id"].(string); mid != "" {
			return mid
		}
	}
	return ""
}
