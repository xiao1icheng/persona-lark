// Author: xiaolicheng
package inbox

import (
	"context"
	"encoding/json"
	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/lark"
	"log"
	"slices"
	"strings"
	"time"
)

func (m *Monitor) card(ctx context.Context, ev map[string]any) {
	if ev["operator_id"] != m.data.Owner || ev["action_tag"] != "button" || ev["type"] != "card.action.trigger" {
		return
	}
	var action struct {
		Inbox  string `json:"inbox"`
		Choice string `json:"choice"`
		Action string `json:"action"`
		TodoID string `json:"todo_id"`
		Source string `json:"source"`
	}
	raw, _ := ev["action_value"].(string)
	id, _ := ev["message_id"].(string)
	if id == "" || json.Unmarshal([]byte(raw), &action) != nil {
		return
	}
	if action.Inbox != "" {
		editedText := ""
		if action.Choice == "send_edited" {
			editedText = extractFormText(ev, "custom_reply")
		}
		if _, err := m.DecideWithText(ctx, action.Inbox, action.Choice, id, editedText); err != nil {
			log.Print("私聊确认未完成，请检查 Studio")
		}
		return
	}
	switch action.Action {
	case "inbox_pause", "inbox_resume", "inbox_group_on", "inbox_group_off", "inbox_auto_on", "inbox_auto_off", "inbox_vip_on", "inbox_vip_off":
		switch action.Action {
		case "inbox_pause", "inbox_resume":
			_ = m.SetPaused(action.Action == "inbox_pause")
		case "inbox_group_on", "inbox_group_off":
			_ = m.SetGroupAtMe(action.Action == "inbox_group_on")
		case "inbox_auto_on", "inbox_auto_off":
			_ = m.SetAutoReply(action.Action == "inbox_auto_on")
		case "inbox_vip_on", "inbox_vip_off":
			_ = m.SetVipWatchEnabled(action.Action == "inbox_vip_on")
		}
		s := m.StatusSummary()
		_ = m.cli.PatchCard(ctx, id, cards.InboxStatusCardEx(cards.InboxStatusMeta{
			Paused:            s.Paused,
			Pending:           s.Pending,
			Snoozed:           s.Snoozed,
			DebounceSec:       s.Learning.DebounceSec,
			Coalesced:         s.Learning.CoalescedSaved,
			Samples:           s.Learning.ExamplesCount,
			AdoptionPct:       s.Learning.AdoptionRatePct,
			GroupAtMe:         s.GroupAtMe,
			GroupSkipAtAll:    s.GroupSkipAtAll,
			GroupFocusMode:    s.GroupFocusMode,
			GroupAckMode:      s.GroupAckMode,
			FocusChatsCount:   s.FocusChatsCount,
			AutoReply:         s.AutoReply,
			AutoReplyNotice:   s.AutoReplyNotice,
			AlwaysReviewCount: s.AlwaysReviewCount,
			VipWatchEnabled:   s.VipWatchEnabled,
			VipWatchCount:     s.VipWatchCount,
			VipUrgentAfterMin: s.VipUrgentAfterMin,
			VipFoldedCount:    s.VipFoldedCount,
		}))
	case "complete_todo":
		if action.TodoID != "" {
			_ = m.CompleteTodo(ctx, action.TodoID, action.Source)
		}
	}
}

func (m *Monitor) groupAckModeLocked() string {
	switch strings.ToLower(strings.TrimSpace(m.data.GroupAckMode)) {
	case "react", "reply", "manual":
		return strings.ToLower(strings.TrimSpace(m.data.GroupAckMode))
	default:
		if m.data.AutoReply {
			return "react"
		}
		return "manual"
	}
}

// resolveQuotedMessage resolves the parent message referenced by history[0].ReplyTo (from local history first,
// then via read-only user API if it fell outside the recent window), strictly enforcing same-chat and redaction guards.
func (m *Monitor) resolveQuotedMessage(ctx context.Context, history []lark.PrivateMessage, ownerID string) string {
	if len(history) == 0 {
		return ""
	}
	last := history[0]
	parentID := strings.TrimSpace(last.ReplyTo)
	if !strings.HasPrefix(parentID, "om_") || parentID == last.ID {
		return ""
	}
	var parent lark.PrivateMessage
	found := false
	for _, msg := range history[1:] {
		if msg.ID == parentID {
			parent = msg
			found = true
			break
		}
	}
	if !found && m.cli != nil {
		qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if pm, ok := m.cli.FetchMessageAsUser(qctx, parentID); ok {
			parent = pm
			found = true
		}
	}
	if !found || parent.Deleted || (last.Chat != "" && parent.Chat != last.Chat) {
		return ""
	}
	if sensitive.MatchString(parent.Content) || credential.MatchString(parent.Content) {
		return ""
	}
	var text string
	switch parent.Kind {
	case "text", "post", "":
		text = cleanText(parent.Content)
	case "file", "image":
		text = "[被引用消息是附件，内容未读取]"
	case "interactive":
		text = "[被引用消息是卡片]"
	case "merge_forward":
		text = "[被引用消息是合并转发]"
	case "audio", "media":
		text = "[被引用消息是语音/媒体]"
	default:
		text = "[被引用消息为非文本]"
	}
	text = clipRunes(strings.TrimSpace(text), 300)
	if text == "" {
		return ""
	}
	speaker := ""
	switch {
	case ownerID != "" && parent.Sender.ID == ownerID:
		speaker = "我"
	case strings.TrimSpace(parent.Sender.Name) != "":
		speaker = cleanText(parent.Sender.Name)
	case parent.Sender.ID != "" && parent.Sender.ID == last.Sender.ID:
		speaker = "对方"
	}
	if speaker != "" {
		return speaker + "：" + text
	}
	return text
}

func (m *Monitor) groupSkipAtAllLocked() bool {
	if m.data.GroupSkipAtAll == nil {
		return true
	}
	return *m.data.GroupSkipAtAll
}

func (m *Monitor) autoReplyNoticeLocked() bool {
	if m.data.AutoReplyNotice == nil {
		return true
	}
	return *m.data.AutoReplyNotice
}

func (m *Monitor) isGroupAllowedRealtimeLocked(chatID string) bool {
	if !m.data.GroupFocusMode {
		return true
	}
	if chatID == "" || len(m.data.FocusChats) == 0 {
		return false
	}
	_, ok := m.data.FocusChats[chatID]
	return ok
}

func (m *Monitor) isMutedLocked(chatID, senderID string) bool {
	if chatID != "" && m.data.MutedChats != nil {
		if _, ok := m.data.MutedChats[chatID]; ok {
			return true
		}
	}
	if senderID != "" && m.data.MutedSenders != nil {
		if _, ok := m.data.MutedSenders[senderID]; ok {
			return true
		}
	}
	return false
}

func (m *Monitor) Snapshot() any {
	m.mu.Lock()
	paused := m.data.Paused
	groupAtMe := m.data.GroupAtMe
	groupSkipAtAll := m.groupSkipAtAllLocked()
	groupFocusMode := m.data.GroupFocusMode
	groupAckMode := m.groupAckModeLocked()
	autoReply := m.data.AutoReply
	autoReplyNotice := m.autoReplyNoticeLocked()
	mutedSenders := make(map[string]string, len(m.data.MutedSenders))
	for k, v := range m.data.MutedSenders {
		mutedSenders[k] = v
	}
	mutedChats := make(map[string]string, len(m.data.MutedChats))
	for k, v := range m.data.MutedChats {
		mutedChats[k] = v
	}
	focusChats := make(map[string]string, len(m.data.FocusChats))
	for k, v := range m.data.FocusChats {
		focusChats[k] = v
	}
	alwaysReview := make(map[string]string, len(m.data.AlwaysReviewSenders))
	for k, v := range m.data.AlwaysReviewSenders {
		alwaysReview[k] = v
	}
	vipEnabled := m.data.VipWatchEnabled
	vipUrgentMin := m.vipUrgentAfterMinLocked()
	vipAlertProfile := m.data.VipAlertBotProfile
	vipFocusTopics := m.data.VipFocusTopics
	vipSenders := make(map[string]string, len(m.data.VipWatchSenders))
	for k, v := range m.data.VipWatchSenders {
		vipSenders[k] = v
	}
	vipMutedChats := make(map[string]string, len(m.data.VipWatchMutedChats))
	for k, v := range m.data.VipWatchMutedChats {
		vipMutedChats[k] = v
	}
	vipFoldedRecent := make([]VipFoldedEntry, len(m.data.VipFoldedLog))
	copy(vipFoldedRecent, m.data.VipFoldedLog)
	for i, j := 0, len(vipFoldedRecent)-1; i < j; i, j = i+1, j-1 {
		vipFoldedRecent[i], vipFoldedRecent[j] = vipFoldedRecent[j], vipFoldedRecent[i]
	}
	quietEnabled, quietStart, quietEnd, quietWeekends := m.quietWindowLocked()
	quietActiveNow := m.isQuietNowLocked(time.Now())
	quietDeferredCount := 0
	var list []Draft
	for _, d := range m.data.Drafts {
		if d.QuietDeferred && d.Status == "pending" {
			quietDeferredCount++
		}
		list = append(list, d)
	}
	warning := m.warning
	cursor := m.data.Cursor
	m.mu.Unlock()
	slices.SortFunc(list, func(a, b Draft) int { return b.Created.Compare(a.Created) })
	return map[string]any{
		"drafts":                list,
		"warning":               warning,
		"cursor":                cursor,
		"paused":                paused,
		"group_at_me":           groupAtMe,
		"group_skip_at_all":     groupSkipAtAll,
		"group_focus_mode":      groupFocusMode,
		"group_ack_mode":        groupAckMode,
		"focus_chats":           focusChats,
		"auto_reply":            autoReply,
		"auto_reply_notice":     autoReplyNotice,
		"always_review_senders": alwaysReview,
		"muted_senders":         mutedSenders,
		"muted_chats":           mutedChats,
		"vip_watch_enabled":     vipEnabled,
		"vip_watch_senders":     vipSenders,
		"vip_watch_muted_chats": vipMutedChats,
		"vip_urgent_after_min":  vipUrgentMin,
		"vip_alert_bot_profile": vipAlertProfile,
		"vip_focus_topics":      vipFocusTopics,
		"vip_folded_recent":     vipFoldedRecent,
		"quiet_hours_enabled":   quietEnabled,
		"quiet_start":           quietStart,
		"quiet_end":             quietEnd,
		"quiet_weekends":        quietWeekends,
		"quiet_active_now":      quietActiveNow,
		"quiet_deferred_count":  quietDeferredCount,
		"peer_tones":            m.style.PeerTonesMap(),
		"todos":                 m.todos.ListOpen(),
		"learning":              m.style.Summary(int(debounceWindow() / time.Second)),
	}
}

// Claim each message before the external write. A timeout or a restart must never
// re-add a reaction that the owner removed.
func (m *Monitor) acknowledge(ctx context.Context, msg lark.PrivateMessage, now time.Time) error {
	since := now.Add(-5 * time.Minute)
	if since.Before(m.getSince) {
		since = m.getSince
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	needed, err := m.cli.GetNeeded(ctx, msg, m.data.Owner, since)
	if err != nil {
		return err
	}
	m.mu.Lock()
	if _, done := m.data.GetHandled[msg.ID]; done {
		m.mu.Unlock()
		return nil
	}
	m.data.GetHandled[msg.ID] = now
	if needed {
		err = m.save()
	}
	m.mu.Unlock()
	if err != nil || !needed {
		return err
	}
	if err = m.check(ctx); err != nil {
		return err
	}
	return m.cli.AddGet(ctx, msg.ID, m.data.Owner)
}
