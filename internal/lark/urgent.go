package lark

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var urgentFallbackOrder = map[string][]string{
	"phone": {"phone", "sms", "app"},
	"sms":   {"sms", "app"},
	"app":   {"app"},
}

// UrgentBuzz sends a Lark urgent DING (app / sms / phone) for a bot-sent message.
// Strictly uses bot identity (`--as bot`) and validates open_id recipients.
func (c *CLIClient) UrgentBuzz(ctx context.Context, messageID string, userOpenIDs []string, channel string) error {
	ch := strings.ToLower(strings.TrimSpace(channel))
	if _, ok := urgentFallbackOrder[ch]; !ok {
		return fmt.Errorf("不支持的加急通道：%q（仅允许 app / sms / phone）", channel)
	}
	mid := strings.TrimSpace(messageID)
	if mid == "" {
		return errors.New("缺少待加急的 message_id")
	}
	var ids []string
	seen := map[string]bool{}
	for _, raw := range userOpenIDs {
		id := strings.TrimSpace(raw)
		if strings.HasPrefix(id, "ou_") && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return errors.New("缺少有效的加急接收人 open_id（需以 ou_ 开头）")
	}
	body, err := json.Marshal(map[string]any{"user_id_list": ids})
	if err != nil {
		return err
	}
	_, err = c.runJSON(ctx, "",
		"im", "messages", "urgent_"+ch,
		"--as", "bot",
		"--message-id", mid,
		"--user-id-type", "open_id",
		"--data", string(body),
		"--json",
	)
	return err
}

// UrgentWithFallback sends a Lark urgent buzz with automatic downgrade (`phone -> sms -> app`).
// Returns the actual channel that succeeded.
func (c *CLIClient) UrgentWithFallback(ctx context.Context, messageID string, userOpenIDs []string, preferred string) (string, error) {
	req := strings.ToLower(strings.TrimSpace(preferred))
	if req == "" || req == "auto" {
		req = "app"
	}
	order, ok := urgentFallbackOrder[req]
	if !ok {
		return "", fmt.Errorf("不支持的加急通道：%q", preferred)
	}
	var lastErr error
	for _, ch := range order {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err := c.UrgentBuzz(ctx, messageID, userOpenIDs, ch); err == nil {
			return ch, nil
		} else {
			lastErr = err
		}
	}
	return "", lastErr
}
