// Author: xiaolicheng
package main

import (
	"encoding/json"
	"github.com/xiao1icheng/persona-lark/internal/bridge"
	"github.com/xiao1icheng/persona-lark/internal/lark"
	"strings"
)

func parseInboundMessage(ev map[string]any) (bridge.InboundMessage, bool) {
	str := func(m map[string]any, k string) string {
		if m == nil {
			return ""
		}
		s, _ := m[k].(string)
		return s
	}

	// 1. Support lark-cli event consume flat NDJSON format first:
	// {"type":"im.message.receive_v1","message_id":"om_...","chat_id":"oc_...","chat_type":"p2p","message_type":"text","content":"...","sender_id":"ou_...","reply_to":"om_..."}
	if str(ev, "type") == "im.message.receive_v1" || (str(ev, "message_id") != "" && str(ev, "sender_id") != "") {
		if strings.EqualFold(str(ev, "sender_type"), "bot") || strings.EqualFold(str(ev, "sender_type"), "app") {
			return bridge.InboundMessage{}, false
		}
		msgType := str(ev, "message_type")
		if msgType == "" {
			msgType = str(ev, "msg_type")
		}
		text, mediaRefs := lark.ParseMediaRefs(msgType, str(ev, "content"))
		var mentions []string
		if rawMentions, ok := ev["mentions"].([]any); ok {
			for _, rm := range rawMentions {
				if m, ok := rm.(map[string]any); ok {
					if oid, ok := m["id"].(string); ok && oid != "" {
						mentions = append(mentions, oid)
					} else if idObj, ok := m["id"].(map[string]any); ok {
						if oid := str(idObj, "open_id"); oid != "" {
							mentions = append(mentions, oid)
						}
					}
				}
			}
		}
		return bridge.InboundMessage{
			EventID:          str(ev, "event_id"),
			MessageID:        str(ev, "message_id"),
			RootMessageID:    str(ev, "root_id"),
			ReplyToMessageID: str(ev, "reply_to"),
			ChatID:           str(ev, "chat_id"),
			ChatType:         str(ev, "chat_type"),
			MsgType:          msgType,
			SenderOpenID:     str(ev, "sender_id"),
			SenderUnionID:    str(ev, "sender_union_id"),
			Text:             strings.TrimSpace(text),
			Media:            mediaRefs,
			MentionBotIDs:    mentions,
		}, true
	}

	// 2. Fallback: raw nested Lark Open Platform webhook envelope.
	header, _ := ev["header"].(map[string]any)
	event, _ := ev["event"].(map[string]any)
	if event == nil {
		event = ev
	}
	msg, _ := event["message"].(map[string]any)
	sender, _ := event["sender"].(map[string]any)
	if msg == nil || sender == nil {
		return bridge.InboundMessage{}, false
	}
	senderIDs, _ := sender["sender_id"].(map[string]any)
	openID := str(senderIDs, "open_id")
	unionID := str(senderIDs, "union_id")
	eventID := str(header, "event_id")
	mid := str(msg, "message_id")
	rootID := str(msg, "root_id")
	replyTo := str(msg, "parent_id")
	if replyTo == "" {
		replyTo = str(msg, "reply_to")
	}
	chatID := str(msg, "chat_id")
	chatType := str(msg, "chat_type")
	msgType := str(msg, "message_type")
	if msgType == "" {
		msgType = str(msg, "msg_type")
	}

	rawContent := str(msg, "content")
	text, mediaRefs := lark.ParseMediaRefs(msgType, rawContent)
	var mentions []string
	if rawMentions, ok := msg["mentions"].([]any); ok {
		for _, rm := range rawMentions {
			if m, ok := rm.(map[string]any); ok {
				if idObj, ok := m["id"].(map[string]any); ok {
					if oid := str(idObj, "open_id"); oid != "" {
						mentions = append(mentions, oid)
					}
				}
			}
		}
	}
	return bridge.InboundMessage{
		EventID:          eventID,
		MessageID:        mid,
		RootMessageID:    rootID,
		ReplyToMessageID: replyTo,
		ChatID:           chatID,
		ChatType:         chatType,
		MsgType:          msgType,
		SenderOpenID:     openID,
		SenderUnionID:    unionID,
		Text:             strings.TrimSpace(text),
		Media:            mediaRefs,
		MentionBotIDs:    mentions,
	}, true
}

func parseCardAction(ev map[string]any) (bridge.CardAction, bool) {
	str := func(m map[string]any, k string) string {
		if m == nil {
			return ""
		}
		s, _ := m[k].(string)
		return s
	}
	// Support lark-cli event consume flat JSON format first.
	if ev["type"] == "card.action.trigger" && str(ev, "operator_id") != "" {
		rawVal := str(ev, "action_value")
		var val map[string]any
		if rawVal != "" && json.Unmarshal([]byte(rawVal), &val) == nil && val != nil {
			kind := str(val, "kind")
			if kind == "" {
				kind = str(val, "action")
			}
			if kind != "" {
				return bridge.CardAction{
					EventID:       str(ev, "event_id"),
					SenderOpenID:  str(ev, "operator_id"),
					SenderUnionID: str(ev, "operator_union_id"),
					MessageID:     str(ev, "message_id"),
					ChatID:        str(ev, "chat_id"),
					Kind:          kind,
					TaskID:        str(val, "task_id"),
					QuestionID:    str(val, "id"),
					TriageID:      str(val, "triage_id"),
					TodoID:        str(val, "todo_id"),
					TodoSource:    str(val, "source"),
					Label:         str(val, "label"),
				}, true
			}
		}
	}
	// Fallback: raw nested Lark Open Platform callback envelope.
	header, _ := ev["header"].(map[string]any)
	event, _ := ev["event"].(map[string]any)
	if event == nil {
		event = ev
	}
	action, _ := event["action"].(map[string]any)
	operator, _ := event["operator"].(map[string]any)
	ctxObj, _ := event["context"].(map[string]any)
	if action == nil || operator == nil {
		return bridge.CardAction{}, false
	}
	val, _ := action["value"].(map[string]any)
	if val == nil {
		return bridge.CardAction{}, false
	}
	kind := str(val, "kind")
	if kind == "" {
		kind = str(val, "action")
	}
	return bridge.CardAction{
		EventID:       str(header, "event_id"),
		SenderOpenID:  str(operator, "open_id"),
		SenderUnionID: str(operator, "union_id"),
		MessageID:     str(ctxObj, "open_message_id"),
		ChatID:        str(ctxObj, "open_chat_id"),
		Kind:          kind,
		TaskID:        str(val, "task_id"),
		QuestionID:    str(val, "id"),
		TriageID:      str(val, "triage_id"),
		TodoID:        str(val, "todo_id"),
		TodoSource:    str(val, "source"),
		Label:         str(val, "label"),
	}, true
}
