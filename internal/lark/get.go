package lark

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"time"
)

var messageID = regexp.MustCompile(`^om_[A-Za-z0-9_-]+$`)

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

func (c *CLIClient) AddGet(ctx context.Context, id, owner string) error {
	params, _ := json.Marshal(map[string]string{"message_id": id})
	res, err := c.runJSON(ctx, "", "im", "reactions", "create", "--as", "user", "--params", string(params), "--data", `{"reaction_type":{"emoji_type":"Get"}}`)
	data, _ := res["data"].(map[string]any)
	operator, _ := data["operator"].(map[string]any)
	reaction, _ := data["reaction_type"].(map[string]any)
	if err != nil || res["identity"] != "user" || operator["operator_id"] != owner || reaction["emoji_type"] != "Get" {
		return errors.New("Get 表情结果未确认，不重复发送")
	}
	return nil
}
