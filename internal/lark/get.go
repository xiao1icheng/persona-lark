package lark

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	messageID    = regexp.MustCompile(`^om_[A-Za-z0-9_-]+$`)
	reactionCode = regexp.MustCompile(`^[A-Za-z0-9_]{1,40}$`)
)

// FetchMessageAsUser reads a single Lark message by message_id as the authorized user (read-only).
// Used to resolve quoted/replied-to parent messages that fell outside the recent history window.
func (c *CLIClient) FetchMessageAsUser(ctx context.Context, id string) (PrivateMessage, bool) {
	id = strings.TrimSpace(id)
	if !messageID.MatchString(id) {
		return PrivateMessage{}, false
	}
	raw, err := c.runJSON(ctx, "", "api", "GET", "/open-apis/im/v1/messages/"+id, "--as", "user")
	if err != nil || raw["identity"] != "user" {
		return PrivateMessage{}, false
	}
	data, _ := raw["data"].(map[string]any)
	items, _ := data["items"].([]any)
	if len(items) != 1 {
		return PrivateMessage{}, false
	}
	item, _ := items[0].(map[string]any)
	if item == nil || item["deleted"] == true {
		return PrivateMessage{}, false
	}
	var pm PrivateMessage
	pm.ID, _ = item["message_id"].(string)
	pm.Chat, _ = item["chat_id"].(string)
	pm.Kind, _ = item["msg_type"].(string)
	if sender, _ := item["sender"].(map[string]any); sender != nil {
		pm.Sender.ID, _ = sender["id"].(string)
		pm.Sender.Type, _ = sender["sender_type"].(string)
		if ag, ok := sender["is_agent"].(bool); ok {
			pm.Sender.Agent = ag
		}
	}
	if body, _ := item["body"].(map[string]any); body != nil {
		rawContent, _ := body["content"].(string)
		txt, _ := ParseMediaRefs(pm.Kind, rawContent)
		pm.Content = strings.TrimSpace(txt)
	}
	if pm.ID != id || pm.Chat == "" {
		return PrivateMessage{}, false
	}
	if (pm.Kind == "text" || pm.Kind == "post" || pm.Kind == "") && pm.Content == "" {
		return PrivateMessage{}, false
	}
	return pm, true
}

// FreshPrivate checks the exact creation time because search timestamps are rounded to minutes.
func (c *CLIClient) FreshPrivate(ctx context.Context, msg PrivateMessage, owner string, since time.Time) (bool, error) {
	if !messageID.MatchString(msg.ID) {
		return false, nil
	}
	raw, err := c.runJSON(ctx, "", "api", "GET", "/open-apis/im/v1/messages/"+msg.ID, "--as", "user")
	data, _ := raw["data"].(map[string]any)
	items, _ := data["items"].([]any)
	if err != nil || raw["identity"] != "user" || len(items) != 1 {
		return false, errors.New("无法核实原私聊")
	}
	original, _ := items[0].(map[string]any)
	sender, _ := original["sender"].(map[string]any)
	stamp, _ := original["create_time"].(string)
	ms, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil || ms < since.UnixMilli() || ms > time.Now().UnixMilli()+1000 || original["message_id"] != msg.ID || original["chat_id"] != msg.Chat || original["deleted"] != false || sender["id"] != msg.Sender.ID || sender["sender_type"] != "user" || sender["is_agent"] == true || sender["id"] == owner {
		return false, nil
	}

	return true, nil
}

func (c *CLIClient) GetNeeded(ctx context.Context, msg PrivateMessage, owner string, since time.Time) (bool, error) {
	if ok, err := c.FreshPrivate(ctx, msg, owner, since); err != nil || !ok {
		return false, err
	}
	params, _ := json.Marshal(map[string]string{"message_id": msg.ID, "reaction_type": "Get", "user_id_type": "open_id"})
	res, err := c.runJSON(ctx, "", "im", "reactions", "list", "--as", "user", "--params", string(params))
	data, _ := res["data"].(map[string]any)
	reactions, ok := data["items"].([]any)
	if err != nil || res["identity"] != "user" || !ok || data["has_more"] != false {
		return false, errors.New("无法核实已有 Get 表情")
	}
	for _, r := range reactions {
		record, _ := r.(map[string]any)
		operator, _ := record["operator"].(map[string]any)
		if operator["operator_id"] == owner {
			return false, nil
		}
	}
	return true, nil
}

// AddUserReaction attaches an emoji reaction (e.g. "OK", "Get") to a message as the authorized user and verifies the operator.
func (c *CLIClient) AddUserReaction(ctx context.Context, id, owner, emojiType string) error {
	id = strings.TrimSpace(id)
	emojiType = strings.TrimSpace(emojiType)
	if !messageID.MatchString(id) || !reactionCode.MatchString(emojiType) {
		return errors.New("非法消息 ID 或表情类型")
	}
	params, _ := json.Marshal(map[string]string{"message_id": id})
	body, _ := json.Marshal(map[string]any{"reaction_type": map[string]string{"emoji_type": emojiType}})
	res, err := c.runJSON(ctx, "", "im", "reactions", "create", "--as", "user", "--params", string(params), "--data", string(body))
	data, _ := res["data"].(map[string]any)
	operator, _ := data["operator"].(map[string]any)
	reaction, _ := data["reaction_type"].(map[string]any)
	if err != nil || res["identity"] != "user" || operator["operator_id"] != owner || reaction["emoji_type"] != emojiType {
		return errors.New(emojiType + " 表情结果未确认，不重复发送")
	}
	return nil
}

func (c *CLIClient) AddGet(ctx context.Context, id, owner string) error {
	return c.AddUserReaction(ctx, id, owner, "Get")
}
