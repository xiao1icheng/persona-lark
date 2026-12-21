package lark

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

type PrivateMessage struct {
	ID      string `json:"message_id"`
	Chat    string `json:"chat_id"`
	Type    string `json:"chat_type"`
	Kind    string `json:"msg_type"`
	Content string `json:"content"`
	Created string `json:"create_time"`
	Updated bool   `json:"updated"`
	ReplyTo string `json:"reply_to"`
	Deleted bool   `json:"deleted"`
	Sender  struct {
		ID, Name string
		Type     string `json:"sender_type"`
		Agent    bool   `json:"is_agent"`
	} `json:"sender"`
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
	return c.searchMessages(ctx, "p2p", false, start, end)
}

// SearchGroupAtMe searches group messages where someone @mentioned the current user.
func (c *CLIClient) SearchGroupAtMe(ctx context.Context, start, end time.Time) ([]PrivateMessage, error) {
	return c.searchMessages(ctx, "group", true, start, end)
}

func (c *CLIClient) searchMessages(ctx context.Context, chatType string, atMe bool, start, end time.Time) ([]PrivateMessage, error) {
	args := []string{"im", "+messages-search", "--chat-type", chatType, "--sender-type", "user", "--page-size", "50", "--start", start.Format(time.RFC3339), "--end", end.Format(time.RFC3339)}
	if atMe {
		args = append(args, "--is-at-me")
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
	ms, _, err := c.privatePage(ctx, "im", "+chat-messages-list", "--order", "desc", "--page-size", "12", "--chat-id", chat)
	if err != nil || len(ms) == 0 || ms[0].Chat != chat {
		return nil, errors.New("无法核对最新消息")
	}
	return ms, nil
}

func (c *CLIClient) PrivateCard(ctx context.Context, owner, key string, card map[string]any) (string, error) {
	b, _ := json.Marshal(card)
	r, err := c.runJSON(ctx, string(b), "im", "+messages-send", "--as", "bot", "--user-id", owner, "--msg-type", "interactive", "--content", "-", "--idempotency-key", key)
	if err != nil || extractMessageID(r) == "" {
		return "", errors.New("卡片投递未确认，请在 Studio 处理")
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
