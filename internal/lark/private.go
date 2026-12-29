package lark

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
)

// Mention represents one @mention entry returned by lark-cli message shortcuts.
type Mention struct {
	ID   string `json:"id"`
	Key  string `json:"key"`
	Name string `json:"name"`
}

// ChatItem summarizes a Lark chat returned by +chat-list for group management.
type ChatItem struct {
	ChatID      string `json:"chat_id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	External    bool   `json:"external,omitempty"`
}

type PrivateMessage struct {
	ID       string    `json:"message_id"`
	Chat     string    `json:"chat_id"`
	ChatName string    `json:"chat_name"`
	Type     string    `json:"chat_type"`
	Kind     string    `json:"msg_type"`
	Content  string    `json:"content"`
	Created  string    `json:"create_time"`
	Updated  bool      `json:"updated"`
	ReplyTo  string    `json:"reply_to"`
	Deleted  bool      `json:"deleted"`
	Mentions []Mention `json:"mentions"`
	Sender   struct {
		ID, Name string
		Type     string `json:"sender_type"`
		Agent    bool   `json:"is_agent"`
	} `json:"sender"`
}

// MentionsUser reports whether the message explicitly @mentions the given user open_id.
func (m PrivateMessage) MentionsUser(openID string) bool {
	openID = strings.TrimSpace(openID)
	if openID == "" {
		return false
	}
	for _, mn := range m.Mentions {
		if strings.TrimSpace(mn.ID) == openID {
			return true
		}
	}
	return false
}

// IsAtAll reports whether a group message is an @all / @everyone broadcast that does NOT explicitly @mention ownerOpenID.
func (m PrivateMessage) IsAtAll(ownerOpenID string) bool {
	if m.Type != "group" {
		return false
	}
	if m.MentionsUser(ownerOpenID) {
		return false
	}
	for _, mn := range m.Mentions {
		if strings.EqualFold(strings.TrimSpace(mn.ID), "all") || strings.EqualFold(strings.TrimSpace(mn.Key), "@_all") {
			return true
		}
	}
	if strings.Contains(m.Content, "@_all") {
		return true
	}
	if len(m.Mentions) == 0 {
		low := strings.ToLower(m.Content)
		if strings.Contains(m.Content, "@所有人") || strings.Contains(low, "@everyone") {
			return true
		}
	}
	return false
}

func (c *CLIClient) User(ctx context.Context) (string, error) {
	r, err := c.runJSON(ctx, "", "auth", "status", "--json")
	ids, _ := r["identities"].(map[string]any)
	u, _ := ids["user"].(map[string]any)
	id, _ := u["openId"].(string)
	if err != nil || !strings.HasPrefix(id, "ou_") || u["status"] == "missing" {
		return "", errors.New("请检查 Lark 用户登录")
	}
	return id, nil
}

func (c *CLIClient) privatePage(ctx context.Context, args ...string) ([]PrivateMessage, string, error) {
	r, err := c.runJSON(ctx, "", append(args, "--as", "user", "--no-reactions")...)
	data, _ := r["data"].(map[string]any)
	raw, _ := json.Marshal(data["messages"])
	var msgs []PrivateMessage
	next, _ := data["page_token"].(string)
	if err != nil || r["identity"] != "user" || json.Unmarshal(raw, &msgs) != nil || msgs == nil || (data["has_more"] == true && next == "") {
		return nil, "", errors.New("私聊读取失败，请检查用户授权或限流")
	}
	if data["has_more"] != true {
		next = ""
	}
	return msgs, next, nil
}

func (c *CLIClient) SearchPrivate(ctx context.Context, start, end time.Time) ([]PrivateMessage, error) {
	return c.searchMessages(ctx, "p2p", false, nil, start, end)
}

// SearchGroupAtMe searches group messages where someone @mentioned the current user.
func (c *CLIClient) SearchGroupAtMe(ctx context.Context, start, end time.Time) ([]PrivateMessage, error) {
	return c.searchMessages(ctx, "group", true, nil, start, end)
}

// SearchGroupBySenders searches all group messages sent by specific user open_ids (no @me required).
func (c *CLIClient) SearchGroupBySenders(ctx context.Context, senderIDs []string, start, end time.Time) ([]PrivateMessage, error) {
	var clean []string
	seen := map[string]bool{}
	for _, raw := range senderIDs {
		id := strings.TrimSpace(raw)
		if strings.HasPrefix(id, "ou_") && !seen[id] {
			seen[id] = true
			clean = append(clean, id)
		}
	}
	if len(clean) == 0 {
		return nil, nil
	}
	return c.searchMessages(ctx, "group", false, clean, start, end)
}

// ChatAppLink builds the official Lark/Feishu deep link to open a joined chat directly.
func ChatAppLink(chatID, domain string) string {
	cid := strings.TrimSpace(chatID)
	if !strings.HasPrefix(cid, "oc_") {
		return ""
	}
	host := "applink.larksuite.com"
	if strings.Contains(strings.ToLower(strings.TrimSpace(domain)), "feishu") {
		host = "applink.feishu.cn"
	}
	return "https://" + host + "/client/chat/open?openChatId=" + cid
}

// MessageAppLink builds the official Lark/Feishu deep link to jump directly to a message.
func MessageAppLink(chatID, messageID, domain string) string {
	mid := strings.TrimSpace(messageID)
	if !strings.HasPrefix(mid, "om_") {
		return ""
	}
	host := "applink.larksuite.com"
	if strings.Contains(strings.ToLower(strings.TrimSpace(domain)), "feishu") {
		host = "applink.feishu.cn"
	}
	cid := strings.TrimSpace(chatID)
	if strings.HasPrefix(cid, "oc_") {
		return "https://" + host + "/client/message/open?openChatId=" + cid + "&openMessageId=" + mid
	}
	return "https://" + host + "/client/message/open?openMessageId=" + mid
}

func (c *CLIClient) searchMessages(ctx context.Context, chatType string, atMe bool, senderIDs []string, start, end time.Time) ([]PrivateMessage, error) {
	args := []string{"im", "+messages-search", "--chat-type", chatType, "--sender-type", "user", "--page-size", "50", "--start", start.Format(time.RFC3339), "--end", end.Format(time.RFC3339)}
	if atMe {
		args = append(args, "--is-at-me")
	}
	if len(senderIDs) > 0 {
		args = append(args, "--sender", strings.Join(senderIDs, ","))
	}
	var out []PrivateMessage
	seen := map[string]bool{}
	base := args
	for {
		page, next, err := c.privatePage(ctx, args...)
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		if next == "" {
			return out, nil
		}
		if seen[next] {
			return nil, errors.New("消息分页异常")
		}
		seen[next] = true
		args = append(base, "--page-token", next)
	}
}

func (c *CLIClient) Recent(ctx context.Context, chat string) ([]PrivateMessage, error) {
	return c.RecentN(ctx, chat, 12)
}

// RecentN fetches up to pageSize (1..50) latest messages in a chat as the authorized user.
func (c *CLIClient) RecentN(ctx context.Context, chat string, pageSize int) ([]PrivateMessage, error) {
	if pageSize <= 0 {
		pageSize = 12
	}
	if pageSize > 50 {
		pageSize = 50
	}
	ms, _, err := c.privatePage(ctx, "im", "+chat-messages-list", "--order", "desc", "--page-size", strconv.Itoa(pageSize), "--chat-id", chat)
	if err != nil || len(ms) == 0 || ms[0].Chat != chat {
		return nil, errors.New("无法核对最新消息")
	}
	return ms, nil
}

// RecentFor fetches a wider history window (40 for busy group chats, 24 for P2P chats).
func (c *CLIClient) RecentFor(ctx context.Context, chat, chatType string) ([]PrivateMessage, error) {
	if chatType == "group" {
		return c.RecentN(ctx, chat, 40)
	}
	return c.RecentN(ctx, chat, 24)
}

// UserSearchHit represents one user returned by `lark-cli contact +search-user --as user`
// or resolved from local known inbox contacts.
type UserSearchHit struct {
	OpenID          string `json:"open_id"`
	Name            string `json:"name"`
	Department      string `json:"department,omitempty"`
	EnterpriseEmail string `json:"enterprise_email,omitempty"`
	HasChatted      bool   `json:"has_chatted,omitempty"`
	Source          string `json:"source,omitempty"` // lark | local
}

// SearchUsers searches tenant/contact users by keyword using user identity (`contact +search-user`).
func (c *CLIClient) SearchUsers(ctx context.Context, query string, pageSize int) ([]UserSearchHit, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, errors.New("缺少搜索关键词")
	}
	if len([]rune(q)) > 50 {
		q = string([]rune(q)[:50])
	}
	if pageSize <= 0 {
		pageSize = 12
	}
	if pageSize > 30 {
		pageSize = 30
	}
	r, err := c.runJSON(ctx, "", "contact", "+search-user", "--as", "user", "--query", q, "--page-size", strconv.Itoa(pageSize))
	if err != nil {
		return nil, err
	}
	data, _ := r["data"].(map[string]any)
	raw, _ := json.Marshal(data["users"])
	var rows []struct {
		OpenID          string `json:"open_id"`
		LocalizedName   string `json:"localized_name"`
		Name            string `json:"name"`
		Department      string `json:"department"`
		EnterpriseEmail string `json:"enterprise_email"`
		HasChatted      bool   `json:"has_chatted"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	out := make([]UserSearchHit, 0, len(rows))
	for _, u := range rows {
		oid := strings.TrimSpace(u.OpenID)
		if !strings.HasPrefix(oid, "ou_") {
			continue
		}
		name := strings.TrimSpace(u.LocalizedName)
		if name == "" {
			name = strings.TrimSpace(u.Name)
		}
		if name == "" {
			name = oid
		}
		out = append(out, UserSearchHit{
			OpenID:          oid,
			Name:            name,
			Department:      strings.TrimSpace(u.Department),
			EnterpriseEmail: strings.TrimSpace(u.EnterpriseEmail),
			HasChatted:      u.HasChatted,
			Source:          "lark",
		})
	}
	return out, nil
}

// ListUserGroups lists group chats the authorized user belongs to (up to pageSize, max 100).
func (c *CLIClient) ListUserGroups(ctx context.Context, pageSize int) ([]ChatItem, error) {
	if pageSize <= 0 {
		pageSize = 50
	}
	if pageSize > 100 {
		pageSize = 100
	}
	r, err := c.runJSON(ctx, "", "im", "+chat-list", "--as", "user", "--types", "group", "--page-size", strconv.Itoa(pageSize))
	if err != nil {
		return nil, err
	}
	data, _ := r["data"].(map[string]any)
	raw, _ := json.Marshal(data["chats"])
	var items []ChatItem
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	return items, nil
}

func (c *CLIClient) PrivateCard(ctx context.Context, owner, key string, card map[string]any) (string, error) {
	b, _ := json.Marshal(card)
	r, err := c.runJSON(ctx, string(b), "im", "+messages-send", "--as", "bot", "--user-id", owner, "--msg-type", "interactive", "--content", "-", "--idempotency-key", key)
	if err != nil || extractMessageID(r) == "" {
		return "", errors.New("卡片投递未确认，请在 Studio 处理")
	}
	return extractMessageID(r), nil
}

// PrivateNotice sends a compact plain-text audit receipt to the owner without interactive buttons.
func (c *CLIClient) PrivateNotice(ctx context.Context, owner, key, text string) (string, error) {
	r, err := c.runJSON(ctx, text, "im", "+messages-send", "--as", "bot", "--user-id", owner, "--text", "-", "--idempotency-key", key)
	if err != nil || extractMessageID(r) == "" {
		return "", errors.New("自动回复回执投递失败")
	}
	return extractMessageID(r), nil
}

func (c *CLIClient) ReplyAsUser(ctx context.Context, id, text, key string) error {
	r, err := c.runJSON(ctx, text, "im", "+messages-reply", "--as", "user", "--message-id", id, "--text", "-", "--idempotency-key", key)
	if err != nil || r["identity"] != "user" || extractMessageID(r) == "" {
		return errors.New("发送结果未知，请核对原聊天，系统不会重发")
	}
	return nil
}

// SendTextAsUser sends a plain text message to chatID (oc_...) or user open_id (ou_...) as the authenticated owner user.
func (c *CLIClient) SendTextAsUser(ctx context.Context, chatID, text, key string) error {
	target := strings.TrimSpace(chatID)
	if target == "" || strings.HasPrefix(target, "on_") {
		return errors.New("目标会话 ID 无效，无法以本人身份发送")
	}
	args := []string{"im", "+messages-send", "--as", "user", targetFlag(target), target, "--text", "-"}
	if strings.TrimSpace(key) != "" {
		args = append(args, "--idempotency-key", strings.TrimSpace(key))
	}
	r, err := c.runJSON(ctx, text, args...)
	if err != nil || r["identity"] != "user" || extractMessageID(r) == "" {
		return errors.New("发送结果未知，请核对原聊天，系统不会重发")
	}
	return nil
}

// SendCardAsUser sends a Lark Card 2.0 interactive card to chatID (oc_...) or user open_id (ou_...)
// using the authenticated user's own identity (`--as user` + `im:message.send_as_user`).
func (c *CLIClient) SendCardAsUser(ctx context.Context, targetID string, card map[string]any, key string) (string, error) {
	target := strings.TrimSpace(targetID)
	if (!strings.HasPrefix(target, "oc_") && !strings.HasPrefix(target, "ou_")) || strings.HasPrefix(target, "on_") {
		return "", errors.New("目标会话或用户 ID 无效（仅支持 oc_ 或 ou_），无法以本人身份发送卡片")
	}
	if len(card) == 0 {
		return "", errors.New("卡片内容为空，无法发送")
	}
	b, err := json.Marshal(card)
	if err != nil {
		return "", errors.New("卡片 JSON 序列化失败")
	}
	if len(b) > 30000 {
		return "", errors.New("卡片体积超过飞书 30 KB 上限，已阻止发送")
	}
	args := []string{"im", "+messages-send", "--as", "user", targetFlag(target), target, "--msg-type", "interactive", "--content", "-"}
	if strings.TrimSpace(key) != "" {
		args = append(args, "--idempotency-key", strings.TrimSpace(key))
	}
	r, err := c.runJSON(ctx, string(b), args...)
	if err != nil || r["identity"] != "user" || extractMessageID(r) == "" {
		return "", errors.New("个人身份发卡结果未知，请核对原聊天，系统不会重发")
	}
	return extractMessageID(r), nil
}

// ReplyCardAsUser replies to an existing message with a Lark Card 2.0 interactive card using the user's own identity.
func (c *CLIClient) ReplyCardAsUser(ctx context.Context, messageID string, card map[string]any, key string, replyInThread bool) (string, error) {
	mid := strings.TrimSpace(messageID)
	if !strings.HasPrefix(mid, "om_") {
		return "", errors.New("原消息 ID 无效，无法以本人身份回复卡片")
	}
	if len(card) == 0 {
		return "", errors.New("卡片内容为空，无法回复")
	}
	b, err := json.Marshal(card)
	if err != nil {
		return "", errors.New("卡片 JSON 序列化失败")
	}
	if len(b) > 30000 {
		return "", errors.New("卡片体积超过飞书 30 KB 上限，已阻止发送")
	}
	args := []string{"im", "+messages-reply", "--as", "user", "--message-id", mid, "--msg-type", "interactive", "--content", "-"}
	if replyInThread {
		args = append(args, "--reply-in-thread")
	}
	if strings.TrimSpace(key) != "" {
		args = append(args, "--idempotency-key", strings.TrimSpace(key))
	}
	r, err := c.runJSON(ctx, string(b), args...)
	if err != nil || r["identity"] != "user" || extractMessageID(r) == "" {
		return "", errors.New("个人身份回复卡片结果未知，请核对原聊天，系统不会重发")
	}
	return extractMessageID(r), nil
}
