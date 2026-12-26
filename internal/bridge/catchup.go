package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/lark"
)

// HistoryLister is an optional Messenger extension implemented by *lark.CLIClient
// for bounded P2P command tail-sweep catch-up after sleep or transient disconnects.
type HistoryLister interface {
	ListChatMessages(ctx context.Context, chatID string, since time.Time) ([]map[string]any, error)
}

const (
	catchupSinceKey      = "bridge:catchup:since"
	commandP2PChatIDKey  = "bridge:command_p2p_chat_id"
)

// StartCatchupLoop periodically performs bounded P2P tail-sweep catch-up on cfg.OwnerChatID
// so owner commands sent while the laptop slept or WebSocket reconnected are never silently missed.
func (e *Engine) StartCatchupLoop(ctx context.Context) {
	if e.commandBot == nil {
		return
	}
	if _, ok := unwrapMessenger(e.commandBot).(HistoryLister); !ok {
		return
	}
	// Anchor initial catch-up watermark at bridge startup so historical chats are never replayed.
	hadWatermark := e.store.GetKV(catchupSinceKey) != ""
	if !hadWatermark {
		_ = e.store.SetKV(catchupSinceKey, time.Now().UTC().Format(time.RFC3339))
	}
	if hadWatermark {
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
			if n, err := e.RunCatchupOnce(ctx); err != nil {
				fmt.Fprintf(os.Stderr, "[bridge] startup catchup error: %v\n", err)
			} else if n > 0 {
				fmt.Fprintf(os.Stderr, "[bridge] startup catchup dispatched %d missed command(s)\n", n)
			}
		}
	}
	interval := time.Duration(e.cfg.CatchupIntervalS) * time.Second
	if interval < 15*time.Second {
		interval = 45 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if n, err := e.RunCatchupOnce(ctx); err != nil {
				fmt.Fprintf(os.Stderr, "[bridge] catchup error: %v\n", err)
			} else if n > 0 {
				fmt.Fprintf(os.Stderr, "[bridge] catchup dispatched %d missed command(s)\n", n)
			}
		}
	}
}

// RunCatchupOnce sweeps recent P2P owner messages from cfg.OwnerChatID since the persisted watermark
// (with a 60s overlap window) and dispatches any unseen commands idempotently through HandleMessage.
func (e *Engine) RunCatchupOnce(ctx context.Context) (int, error) {
	if e.draining.Load() || e.commandBot == nil {
		return 0, nil
	}
	// Bot +chat-messages-list requires an oc_ chat_id (never ou_ or on_).
	// Prefer auto-learned Command Bot P2P chat_id, falling back to cfg.OwnerChatID when it is an oc_ chat_id.
	chatID := strings.TrimSpace(e.store.GetKV(commandP2PChatIDKey))
	if !strings.HasPrefix(chatID, "oc_") {
		if cand := strings.TrimSpace(e.cfg.OwnerChatID); strings.HasPrefix(cand, "oc_") {
			chatID = cand
		} else {
			chatID = ""
		}
	}
	if chatID == "" || strings.TrimSpace(e.cfg.OwnerOpenID) == "" {
		return 0, nil
	}
	lister, ok := unwrapMessenger(e.commandBot).(HistoryLister)
	if !ok {
		return 0, nil
	}

	now := time.Now().UTC()
	since := now.Add(-2 * time.Minute)
	if raw := strings.TrimSpace(e.store.GetKV(catchupSinceKey)); raw != "" {
		if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
			since = parsed
		}
	}
	// Apply a 60s overlap window to protect against minute-precision lark-cli timestamps and clock skew;
	// mid:<MessageID> deduplication guarantees zero duplicate execution across the overlap.
	querySince := since.Add(-60 * time.Second)
	msgs, err := lister.ListChatMessages(ctx, chatID, querySince)
	if err != nil {
		return 0, err
	}

	// Collect any message IDs already quoted by a newer reply_to in this same batch so we don't
	// fire a redundant standalone task for a forwarded message that the owner immediately commented on.
	quotedInBatch := map[string]bool{}
	parsed := make([]struct {
		im      InboundMessage
		msgTime time.Time
	}, 0, len(msgs))
	for _, raw := range msgs {
		im, msgTime, ok := parseHistoryMessage(raw, chatID)
		if !ok {
			continue
		}
		if im.ReplyToMessageID != "" {
			quotedInBatch[im.ReplyToMessageID] = true
		}
		parsed = append(parsed, struct {
			im      InboundMessage
			msgTime time.Time
		}{im: im, msgTime: msgTime})
	}

	dispatched := 0
	newest := since
	for _, item := range parsed {
		im, msgTime := item.im, item.msgTime
		if !msgTime.IsZero() && msgTime.After(newest) {
			newest = msgTime
		}
		if !msgTime.IsZero() && msgTime.Before(querySince) {
			continue
		}
		if !e.isAuthorizedOwner(im.SenderOpenID, im.SenderUnionID) {
			continue
		}
		if e.isInboundPending(im.MessageID) {
			continue
		}
		if quotedInBatch[im.MessageID] {
			_, _ = e.store.MarkEventOnce("mid:" + im.MessageID)
			continue
		}
		taskID, hErr := e.HandleMessage(ctx, im)
		if hErr == nil && taskID != "" {
			dispatched++
		}
	}
	if newest.After(since) {
		_ = e.store.SetKV(catchupSinceKey, newest.UTC().Format(time.RFC3339))
	} else {
		_ = e.store.SetKV(catchupSinceKey, now.Format(time.RFC3339))
	}
	if dispatched > 0 {
		_ = e.store.AddAudit("p2p_catchup", fmt.Sprintf("断线尾扫补采到 %d 条未处理私聊指令", dispatched))
	}
	return dispatched, nil
}

func parseHistoryMessage(raw map[string]any, defaultChatID string) (InboundMessage, time.Time, bool) {
	if raw == nil {
		return InboundMessage{}, time.Time{}, false
	}
	if deleted, _ := raw["deleted"].(bool); deleted {
		return InboundMessage{}, time.Time{}, false
	}
	msgID := firstNonEmptyStr(raw["message_id"], raw["id"])
	if msgID == "" {
		return InboundMessage{}, time.Time{}, false
	}
	senderType := strings.ToLower(strings.TrimSpace(firstNonEmptyStr(raw["sender_type"])))
	senderID := strings.TrimSpace(firstNonEmptyStr(raw["sender_id"]))
	senderUnionID := strings.TrimSpace(firstNonEmptyStr(raw["union_id"], raw["sender_union_id"]))
	if sender, ok := raw["sender"].(map[string]any); ok {
		if senderType == "" {
			senderType = strings.ToLower(strings.TrimSpace(firstNonEmptyStr(sender["sender_type"])))
		}
		if senderID == "" {
			senderID = strings.TrimSpace(firstNonEmptyStr(sender["id"], sender["open_id"]))
		}
		if senderUnionID == "" {
			senderUnionID = strings.TrimSpace(firstNonEmptyStr(sender["union_id"]))
		}
	}
	if senderType == "app" || senderType == "bot" || senderID == "" {
		return InboundMessage{}, time.Time{}, false
	}
	chatID := firstNonEmptyStr(raw["chat_id"], defaultChatID)
	rootID := firstNonEmptyStr(raw["root_id"], raw["root_message_id"])
	replyTo := firstNonEmptyStr(raw["reply_to"], raw["parent_id"])
	msgType := strings.ToLower(firstNonEmptyStr(raw["msg_type"], raw["message_type"]))
	rawContent := firstNonEmptyStr(raw["content"])
	if rawContent == "" {
		if body, ok := raw["body"].(map[string]any); ok {
			rawContent = firstNonEmptyStr(body["content"])
		}
	}
	var media []lark.MediaRef
	text := extractHistoryText(raw)
	if rawContent != "" && msgType != "" && msgType != "text" {
		parsedTxt, refs := lark.ParseMediaRefs(msgType, rawContent)
		media = refs
		if text == "" {
			text = strings.TrimSpace(parsedTxt)
		}
	}
	// Preserve media-only messages (screenshots, files, audio, merge_forward) during offline catch-up.
	if text == "" && len(media) == 0 {
		switch msgType {
		case "image", "file", "audio", "media", "merge_forward":
			media = append(media, lark.MediaRef{Kind: msgType})
		default:
			return InboundMessage{}, time.Time{}, false
		}
	}
	ts := parseHistoryTime(raw["create_time"])

	return InboundMessage{
		EventID:          "catchup:" + msgID,
		MessageID:        msgID,
		RootMessageID:    rootID,
		ReplyToMessageID: replyTo,
		ChatID:           chatID,
		ChatType:         "p2p",
		MsgType:          msgType,
		SenderOpenID:     senderID,
		SenderUnionID:    senderUnionID,
		Text:             text,
		Media:            media,
	}, ts, true
}

func extractHistoryText(raw map[string]any) string {
	if s, ok := raw["text"].(string); ok && strings.TrimSpace(s) != "" {
		return lark.StripSimpleHTMLParagraphs(s)
	}
	content := firstNonEmptyStr(raw["content"])
	if content == "" {
		if body, ok := raw["body"].(map[string]any); ok {
			content = firstNonEmptyStr(body["content"])
		}
	}
	if content == "" {
		return ""
	}
	var obj map[string]any
	if json.Unmarshal([]byte(content), &obj) == nil {
		if t, ok := obj["text"].(string); ok {
			return lark.StripSimpleHTMLParagraphs(t)
		}
	}
	return lark.StripSimpleHTMLParagraphs(content)
}

func parseHistoryTime(v any) time.Time {
	s := strings.TrimSpace(firstNonEmptyStr(v))
	if s == "" {
		return time.Time{}
	}
	if ms, err := strconv.ParseInt(s, 10, 64); err == nil {
		if ms > 1e12 {
			return time.UnixMilli(ms).UTC()
		}
		return time.Unix(ms, 0).UTC()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC()
	}
	// lark-cli prints naive timestamps in the host's local timezone (e.g. "2026-12-21 09:18:56").
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func firstNonEmptyStr(vals ...any) string {
	for _, v := range vals {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}
