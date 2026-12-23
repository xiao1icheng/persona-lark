package main

import (
	"testing"
)

func TestParseInboundMessageFlatLarkCLINDJSON(t *testing.T) {
	ev := map[string]any{
		"type":         "im.message.receive_v1",
		"event_id":     "ev_flat_1",
		"message_id":   "om_reply_1",
		"reply_to":     "om_forward_0",
		"chat_id":      "oc_dm_1",
		"chat_type":    "p2p",
		"message_type": "text",
		"content":      "请建单然后处理这个",
		"sender_id":    "ou_owner_flat",
		"sender_type":  "user",
		"mentions": []any{
			map[string]any{"id": "ou_bot_1", "key": "@_user_1", "name": "CmdBot"},
		},
	}
	im, ok := parseInboundMessage(ev)
	if !ok {
		t.Fatal("expected flat lark-cli im.message.receive_v1 event to parse")
	}
	if im.MessageID != "om_reply_1" || im.ReplyToMessageID != "om_forward_0" || im.SenderOpenID != "ou_owner_flat" || im.Text != "请建单然后处理这个" {
		t.Fatalf("unexpected parsed flat InboundMessage: %+v", im)
	}
	if len(im.MentionBotIDs) != 1 || im.MentionBotIDs[0] != "ou_bot_1" {
		t.Fatalf("expected flat mention open_id extracted, got %+v", im.MentionBotIDs)
	}

	// Bot-sent events must be ignored
	ev["sender_type"] = "bot"
	if _, ok := parseInboundMessage(ev); ok {
		t.Fatal("expected bot-sent flat event to be skipped")
	}
}
