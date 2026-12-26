package inbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/lark"
	"github.com/xiao1icheng/persona-lark/internal/redact"
)

const (
	conciseRedraftHint = "本次重拟要求：极度精炼，压缩为 1 句自然口语回复（25 字以内），去掉所有客套铺垫，保留核心事实。"
	snoozeDuration     = 30 * time.Minute
)

// InboxStatusSummary describes live private-inbox status for Lark /inbox cards and Studio UI.
type InboxStatusSummary struct {
	Paused            bool         `json:"paused"`
	Pending           int          `json:"pending"`
	Snoozed           int          `json:"snoozed"`
	Learning          StyleSummary `json:"learning"`
	OpenTodos         int          `json:"open_todos"`
	GroupAtMe         bool         `json:"group_at_me"`
	GroupSkipAtAll    bool         `json:"group_skip_at_all"`
	GroupFocusMode    bool         `json:"group_focus_mode"`
	GroupAckMode      string       `json:"group_ack_mode"`
	FocusChatsCount   int          `json:"focus_chats_count"`
	AutoReply         bool         `json:"auto_reply"`
	AutoReplyNotice   bool         `json:"auto_reply_notice"`
	AlwaysReviewCount int          `json:"always_review_count"`
	VipWatchEnabled   bool         `json:"vip_watch_enabled"`
	VipWatchCount     int          `json:"vip_watch_count"`
	VipUrgentAfterMin int          `json:"vip_urgent_after_min"`
	VipFoldedCount    int          `json:"vip_folded_count"`
}

// SetPaused pauses or resumes scanning new private messages.
func (m *Monitor) SetPaused(paused bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data.Paused = paused
	return m.save()
}

// SetGroupAtMe enables or disables scanning group messages where someone @mentions the owner.
func (m *Monitor) SetGroupAtMe(enabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data.GroupAtMe = enabled
	return m.save()
}

// SetGroupSkipAtAll controls whether @all / @everyone broadcasts (without direct @me) are skipped.
func (m *Monitor) SetGroupSkipAtAll(enabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := enabled
	m.data.GroupSkipAtAll = &v
	return m.save()
}

// SetGroupFocusMode switches between all unmuted groups (false) and focus-whitelist groups only (true).
func (m *Monitor) SetGroupFocusMode(enabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data.GroupFocusMode = enabled
	return m.save()
}

// SetGroupAckMode configures how ultra-short group @me pure-acknowledgement replies are handled:
// "react" (auto OK emoji, 0 LLM), "reply" (fixed micro-courtesy reply, 0 LLM), "manual" (always review card),
// or ""/"auto" (react when AutoReply is enabled, manual otherwise).
func (m *Monitor) SetGroupAckMode(mode string) error {
	norm := strings.ToLower(strings.TrimSpace(mode))
	switch norm {
	case "", "auto":
		norm = ""
	case "react", "reply", "manual":
	default:
		return errors.New("不支持的群纯确认模式（仅支持 react / reply / manual / auto）")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data.GroupAckMode = norm
	return m.save()
}

// AddFocusChat marks a group chat_id as a high-priority focus group for real-time @me drafts.
func (m *Monitor) AddFocusChat(chatID, name string) error {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return errors.New("缺少群会话 ID")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data.FocusChats == nil {
		m.data.FocusChats = map[string]string{}
	}
	label := strings.TrimSpace(name)
	if label == "" {
		label = chatID
	}
	m.data.FocusChats[chatID] = label
	return m.save()
}

// RemoveFocusChat removes a group chat_id from the focus-group whitelist.
func (m *Monitor) RemoveFocusChat(chatID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data.FocusChats, strings.TrimSpace(chatID))
	return m.save()
}

// SetAutoReply enables or disables smart auto-reply for low-risk P2P DMs (guarded by hard red-lines).
func (m *Monitor) SetAutoReply(enabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data.AutoReply = enabled
	return m.save()
}

// SetAutoReplyNotice controls whether a minimal plain-text audit receipt is sent to Lark after auto-reply.
func (m *Monitor) SetAutoReplyNotice(enabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := enabled
	m.data.AutoReplyNotice = &v
	return m.save()
}

// AddAlwaysReviewSender adds a VIP/boss contact (by open_id or name) that must ALWAYS go through manual review.
func (m *Monitor) AddAlwaysReviewSender(senderID, name string) error {
	key := strings.TrimSpace(senderID)
	label := strings.TrimSpace(name)
	if key == "" {
		key = label
	}
	if key == "" {
		return errors.New("缺少必审联系人 ID 或姓名")
	}
	if label == "" {
		label = key
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data.AlwaysReviewSenders == nil {
		m.data.AlwaysReviewSenders = map[string]string{}
	}
	m.data.AlwaysReviewSenders[key] = label
	return m.save()
}

// RemoveAlwaysReviewSender removes an entry from the always-review contact list.
func (m *Monitor) RemoveAlwaysReviewSender(senderID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data.AlwaysReviewSenders, strings.TrimSpace(senderID))
	return m.save()
}

// ListKnownGroups lists the owner's Lark group chats merged with any already-tracked focus/muted/draft groups.
func (m *Monitor) ListKnownGroups(ctx context.Context) ([]lark.ChatItem, error) {
	seen := map[string]lark.ChatItem{}
	var order []string
	add := func(it lark.ChatItem) {
		id := strings.TrimSpace(it.ChatID)
		if id == "" {
			return
		}
		if cur, ok := seen[id]; ok {
			if cur.Name == "" || cur.Name == id {
				if it.Name != "" {
					cur.Name = it.Name
					seen[id] = cur
				}
			}
			return
		}
		if strings.TrimSpace(it.Name) == "" {
			it.Name = id
		}
		seen[id] = it
		order = append(order, id)
	}
	var fetchErr error
	if m.cli != nil {
		if groups, err := m.cli.ListUserGroups(ctx, 80); err == nil {
			for _, g := range groups {
				add(g)
			}
		} else {
			fetchErr = err
		}
	}
	m.mu.Lock()
	for cid, cname := range m.data.FocusChats {
		add(lark.ChatItem{ChatID: cid, Name: cname})
	}
	for cid, cname := range m.data.MutedChats {
		add(lark.ChatItem{ChatID: cid, Name: cname})
	}
	for _, d := range m.data.Drafts {
		if d.ChatType == "group" && d.Chat != "" {
			lbl := strings.TrimSpace(d.ChatName)
			if lbl == "" {
				lbl = d.Chat
			}
			add(lark.ChatItem{ChatID: d.Chat, Name: lbl})
		}
	}
	m.mu.Unlock()
	out := make([]lark.ChatItem, 0, len(order))
	for _, id := range order {
		out = append(out, seen[id])
	}
	if len(out) == 0 && fetchErr != nil {
		return nil, fetchErr
	}
	return out, nil
}

// MuteSender adds a sender open_id to the local mute list so future messages skip drafting.
func (m *Monitor) MuteSender(senderID, name string) error {
	senderID = strings.TrimSpace(senderID)
	if senderID == "" {
		return errors.New("缺少联系人 ID")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data.MutedSenders == nil {
		m.data.MutedSenders = map[string]string{}
	}
	label := strings.TrimSpace(name)
	if label == "" {
		label = senderID
	}
	m.data.MutedSenders[senderID] = label
	return m.save()
}

// UnmuteSender removes a sender open_id from the local mute list.
func (m *Monitor) UnmuteSender(senderID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data.MutedSenders, strings.TrimSpace(senderID))
	return m.save()
}

// MuteChat adds a chat_id to the local mute list.
func (m *Monitor) MuteChat(chatID, name string) error {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return errors.New("缺少会话 ID")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data.MutedChats == nil {
		m.data.MutedChats = map[string]string{}
	}
	label := strings.TrimSpace(name)
	if label == "" {
		label = chatID
	}
	m.data.MutedChats[chatID] = label
	return m.save()
}

// UnmuteChat removes a chat_id from the local mute list.
func (m *Monitor) UnmuteChat(chatID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data.MutedChats, strings.TrimSpace(chatID))
	return m.save()
}

// SetPeerTone configures a per-contact tone preset and optional custom hint.
func (m *Monitor) SetPeerTone(senderID, name, preset, customHint string) error {
	return m.style.SetPeerTone(senderID, name, preset, customHint)
}

// IsPaused returns whether private-inbox scanning is currently paused.
func (m *Monitor) IsPaused() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.data.Paused
}

// StatusSummary returns aggregate counts for Lark /inbox cards.
func (m *Monitor) StatusSummary() InboxStatusSummary {
	m.mu.Lock()
	paused := m.data.Paused
	groupAtMe := m.data.GroupAtMe
	groupSkipAtAll := m.groupSkipAtAllLocked()
	groupFocusMode := m.data.GroupFocusMode
	groupAckMode := m.groupAckModeLocked()
	focusCnt := len(m.data.FocusChats)
	autoReply := m.data.AutoReply
	autoNotice := m.autoReplyNoticeLocked()
	alwaysRevCnt := len(m.data.AlwaysReviewSenders)
	vipEnabled := m.data.VipWatchEnabled
	vipCnt := len(m.data.VipWatchSenders)
	vipUrgentMin := m.vipUrgentAfterMinLocked()
	vipFoldedCnt := len(m.data.VipFoldedLog)
	pending, snoozed := 0, 0
	for _, d := range m.data.Drafts {
		switch d.Status {
		case "pending", "redrafting", "investigating":
			pending++
		case "snoozed":
			snoozed++
		}
	}
	m.mu.Unlock()
	openTodos := 0
	if m.todos != nil {
		openTodos = len(m.todos.ListOpen())
	}
	return InboxStatusSummary{
		Paused:            paused,
		Pending:           pending,
		Snoozed:           snoozed,
		Learning:          m.style.Summary(int(debounceWindow() / time.Second)),
		OpenTodos:         openTodos,
		GroupAtMe:         groupAtMe,
		GroupSkipAtAll:    groupSkipAtAll,
		GroupFocusMode:    groupFocusMode,
		GroupAckMode:      groupAckMode,
		FocusChatsCount:   focusCnt,
		AutoReply:         autoReply,
		AutoReplyNotice:   autoNotice,
		AlwaysReviewCount: alwaysRevCnt,
		VipWatchEnabled:   vipEnabled,
		VipWatchCount:     vipCnt,
		VipUrgentAfterMin: vipUrgentMin,
		VipFoldedCount:    vipFoldedCnt,
	}
}

// ListOpenTodos returns combined Lark Tasks (when authorized) + local fallback todos.
func (m *Monitor) ListOpenTodos(ctx context.Context) ([]UnifiedTodo, string) {
	return ListUnifiedTodos(ctx, m.cli, m.todos)
}

// CompleteTodo marks a Lark Task or local fallback todo completed.
func (m *Monitor) CompleteTodo(ctx context.Context, id, source string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("缺少待办 ID")
	}
	if source == "lark" {
		return m.cli.CompleteTask(ctx, id)
	}
	return m.todos.Complete(id)
}

// CreateManualTodo adds a todo directly (used by Studio UI or commands).
func (m *Monitor) CreateManualTodo(ctx context.Context, summary, desc, due string) (UnifiedTodo, string, error) {
	summary = strings.TrimSpace(redact.Text(summary))
	if summary == "" {
		return UnifiedTodo{}, "", errors.New("待办标题不能为空")
	}
	nonce := make([]byte, 6)
	_, _ = rand.Read(nonce)
	if t, err := m.cli.CreateTask(ctx, summary, desc, due, m.data.Owner, "manual-"+hex.EncodeToString(nonce)); err == nil {
		return UnifiedTodo{ID: t.ID, Summary: summary, Source: "lark", Due: due, URL: t.URL}, "已创建飞书待办", nil
	}
	lt, err := m.todos.Add("", summary, desc, due)
	if err != nil {
		return UnifiedTodo{}, "", err
	}
	return UnifiedTodo{ID: lt.ID, Summary: lt.Summary, Source: "local", Due: lt.Due}, "已记入本机待办（飞书任务未授权时自动兜底）", nil
}

// Decide executes a button decision without edited text (preserves existing signature).
func (m *Monitor) Decide(ctx context.Context, key, choice, card string) (string, error) {
	return m.DecideWithText(ctx, key, choice, card, "")
}

// DecideWithText executes card or Studio UI decisions, including inline edit-and-send, redraft, snooze, @fast investigate, and todo creation.
func (m *Monitor) DecideWithText(ctx context.Context, key, choice, card, editedText string) (string, error) {
	switch choice {
	case "pause":
		if err := m.SetPaused(true); err != nil {
			return "", err
		}
		return "私聊监控已暂停", nil
	case "resume":
		if err := m.SetPaused(false); err != nil {
			return "", err
		}
		return "私聊监控已恢复", nil
	case "group_at_me_on":
		if err := m.SetGroupAtMe(true); err != nil {
			return "", err
		}
		return "已开启群聊 @我 拟稿确认", nil
	case "group_at_me_off":
		if err := m.SetGroupAtMe(false); err != nil {
			return "", err
		}
		return "已关闭群聊 @我 拟稿确认", nil
	case "auto_reply_on":
		if err := m.SetAutoReply(true); err != nil {
			return "", err
		}
		return "已开启私聊智能直回（红线兜底）", nil
	case "auto_reply_off":
		if err := m.SetAutoReply(false); err != nil {
			return "", err
		}
		return "已关闭私聊智能直回，恢复全人工审核", nil
	case "vip_watch_on":
		if err := m.SetVipWatchEnabled(true); err != nil {
			return "", err
		}
		return "已开启老板全群需求与不满雷达", nil
	case "vip_watch_off":
		if err := m.SetVipWatchEnabled(false); err != nil {
			return "", err
		}
		return "已关闭老板全群雷达", nil
	case "redraft_short", "redraft_alt":
		return m.handleRedraft(ctx, key, choice, card)
	case "investigate":
		return m.handleInvestigate(ctx, key, card)
	case "todo":
		return m.handleCreateTodo(ctx, key, card)
	}

	m.mu.Lock()
	var targetID string
	var d Draft
	for id, item := range m.data.Drafts {
		if key == "" || item.Key != key || (card != "" && item.Card != card) || item.Status != "pending" {
			continue
		}
		targetID = id
		d = item
		break
	}
	if targetID == "" {
		m.mu.Unlock()
		return "", errors.New("草稿已处理或失效")
	}
	origDraft := d
	ownerID := m.data.Owner

	switch choice {
	case "skip":
		d.Status = "已忽略"
	case "mute_sender":
		if d.SenderID != "" {
			if m.data.MutedSenders == nil {
				m.data.MutedSenders = map[string]string{}
			}
			m.data.MutedSenders[d.SenderID] = strings.TrimPrefix(d.Name, "[群聊@我] ")
		} else if d.Chat != "" {
			if m.data.MutedChats == nil {
				m.data.MutedChats = map[string]string{}
			}
			m.data.MutedChats[d.Chat] = strings.TrimPrefix(d.Name, "[群聊@我] ")
		}
		d.Status = "已忽略并静音此联系人"
	case "mute_chat":
		if d.Chat != "" {
			if m.data.MutedChats == nil {
				m.data.MutedChats = map[string]string{}
			}
			label := strings.TrimSpace(d.ChatName)
			if label == "" {
				label = strings.TrimPrefix(d.Name, "[群聊@我] ")
			}
			m.data.MutedChats[d.Chat] = label
		}
		d.Status = "已忽略并静音此群"
	case "mute_vip_chat":
		if d.Chat != "" {
			if m.data.VipWatchMutedChats == nil {
				m.data.VipWatchMutedChats = map[string]string{}
			}
			label := strings.TrimSpace(d.ChatName)
			if label == "" {
				label = d.Name
			}
			m.data.VipWatchMutedChats[d.Chat] = label
		}
		d.Status = "已忽略并屏蔽此群老板雷达"
	case "snooze_30m":
		until := time.Now().Add(snoozeDuration)
		d.Status = "snoozed"
		d.SnoozeUntil = until
		m.data.Drafts[targetID] = d
		saveErr := m.save()
		m.mu.Unlock()
		if saveErr != nil {
			return "", saveErr
		}
		label := fmt.Sprintf("已延后提醒（预计 %s 重推）", until.Format("15:04"))
		if d.Card != "" {
			_ = m.alertClient(d.AlertProfile).PatchCard(ctx, d.Card, m.renderDraftCard(d, label))
		}
		return label, nil
	case "send", "send_edited":
		finalText := strings.TrimSpace(editedText)
		if choice == "send" {
			if d.Evidence == "" {
				m.mu.Unlock()
				return "", errors.New("旧版草稿失效，未发送")
			}
			if strings.TrimSpace(d.Reply) == "" {
				m.mu.Unlock()
				return "", errors.New("暂无待发草稿，请在输入框填写内容后点「修改并发送」")
			}
		} else {
			if finalText == "" {
				m.mu.Unlock()
				return "", errors.New("修改后的回复内容不能为空")
			}
			if len([]rune(finalText)) > 2000 {
				m.mu.Unlock()
				return "", errors.New("回复内容过长（最多 2000 字）")
			}
			if d.Evidence == "" {
				m.mu.Unlock()
				return "", errors.New("旧版草稿失效，未发送")
			}
		}
		// Claim draft atomically as "sending" before releasing m.mu for network checks & delivery.
		d.Status = "sending"
		m.data.Drafts[targetID] = d
		m.mu.Unlock()

		restorePending := func() {
			m.mu.Lock()
			if cur, ok := m.data.Drafts[targetID]; ok && cur.Status == "sending" {
				cur.Status = "pending"
				m.data.Drafts[targetID] = cur
			}
			m.mu.Unlock()
		}

		if err := m.check(ctx); err != nil {
			restorePending()
			return "", err
		}
		recent, err := m.cli.RecentFor(ctx, d.Chat, d.ChatType)
		if err != nil {
			restorePending()
			return "", err
		}
		if time.Since(d.Created) > 24*time.Hour || !draftStillFresh(d, recent, ownerID) {
			d.Status = "消息已变化或过期，未发送"
			m.mu.Lock()
			m.data.Drafts[targetID] = d
			saveErr := m.save()
			m.mu.Unlock()
			if saveErr != nil {
				return "", saveErr
			}
		} else {
			successStatus := "已发送"
			if choice == "send_edited" {
				d.Reply = finalText
				successStatus = "已修改并发送"
			}
			if err := m.sendDraftOffLock(ctx, &d, successStatus); err != nil {
				return "", err
			}
		}
		switch {
		case choice == "send" && d.Status == "已发送":
			m.style.RecordSent(d)
		case choice == "send_edited" && d.Status == "已修改并发送":
			if strings.TrimSpace(origDraft.Reply) == strings.TrimSpace(d.Reply) {
				m.style.RecordSent(d)
			} else {
				m.style.RecordEditedSend(origDraft, d.Reply)
			}
		}
		if d.Card != "" {
			if err := m.alertClient(d.AlertProfile).PatchCard(ctx, d.Card, m.renderDraftCard(d, d.Status)); err != nil {
				log.Print("私聊卡片状态更新失败")
			}
		}
		return d.Status, nil
	default:
		m.mu.Unlock()
		return "", errors.New("无效操作")
	}

	m.data.Drafts[targetID] = d
	saveErr := m.save()
	m.mu.Unlock()
	if saveErr != nil {
		return "", saveErr
	}
	if choice == "skip" {
		m.style.RecordSkipped(d.Source)
	}
	if d.Card != "" {
		if err := m.alertClient(d.AlertProfile).PatchCard(ctx, d.Card, m.renderDraftCard(d, d.Status)); err != nil {
			log.Print("私聊卡片状态更新失败")
		}
	}
	return d.Status, nil
}

func draftStillFresh(d Draft, recent []lark.PrivateMessage, owner string) bool {
	_, ok := sliceFreshHistory(d, recent, owner)
	return ok
}

// sliceFreshHistory checks draft freshness and returns the history slice anchored at d.Source (history[0] == source).
// For group chats, unrelated messages by other members newer than d.Source are allowed, while an owner reply invalidates it.
func sliceFreshHistory(d Draft, recent []lark.PrivateMessage, owner string) ([]lark.PrivateMessage, bool) {
	if len(recent) == 0 {
		return nil, false
	}
	if d.ChatType != "group" {
		if recent[0].Deleted || fingerprint(recent[0]) != d.Hash {
			return nil, false
		}
		return recent, true
	}
	for idx, msg := range recent {
		if msg.ID == d.Source {
			if msg.Deleted || fingerprint(msg) != d.Hash {
				return nil, false
			}
			sliced := make([]lark.PrivateMessage, len(recent)-idx)
			copy(sliced, recent[idx:])
			sliced[0].Type = "group"
			if d.ChatName != "" {
				sliced[0].ChatName = d.ChatName
			}
			return sliced, true
		}
		if msg.Sender.ID == owner {
			return nil, false
		}
	}
	return nil, false
}

// ownerRepliedSince reports whether the owner sent a message in recent that is newer than d.Source.
func ownerRepliedSince(d Draft, recent []lark.PrivateMessage, owner string) (lark.PrivateMessage, bool) {
	if len(recent) == 0 || owner == "" {
		return lark.PrivateMessage{}, false
	}
	if d.ChatType != "group" {
		if recent[0].Sender.ID == owner {
			return recent[0], true
		}
		return lark.PrivateMessage{}, false
	}
	for _, msg := range recent {
		if msg.ID == d.Source {
			return lark.PrivateMessage{}, false
		}
		if msg.Sender.ID == owner {
			return msg, true
		}
	}
	return lark.PrivateMessage{}, false
}

func (m *Monitor) handleRedraft(ctx context.Context, key, choice, card string) (string, error) {
	m.mu.Lock()
	var targetID string
	var d Draft
	for id, item := range m.data.Drafts {
		if key != "" && item.Key == key && (card == "" || item.Card == card) && item.Status == "pending" {
			targetID = id
			d = item
			item.Status = "redrafting"
			m.data.Drafts[id] = item
			break
		}
	}
	m.mu.Unlock()
	if targetID == "" {
		return "", errors.New("草稿已处理或正在重拟中")
	}

	restorePending := func() {
		m.mu.Lock()
		if cur, ok := m.data.Drafts[targetID]; ok && cur.Status == "redrafting" {
			cur.Status = "pending"
			m.data.Drafts[targetID] = cur
		}
		m.mu.Unlock()
	}

	if err := m.check(ctx); err != nil {
		restorePending()
		return "", err
	}
	recent, err := m.cli.RecentFor(ctx, d.Chat, d.ChatType)
	if err != nil {
		restorePending()
		return "", err
	}
	history, fresh := sliceFreshHistory(d, recent, m.data.Owner)
	if !fresh {
		m.mu.Lock()
		var stale Draft
		var hasStale bool
		if cur, ok := m.data.Drafts[targetID]; ok {
			cur.Status = "消息已变化或过期，未重拟"
			m.data.Drafts[targetID] = cur
			_ = m.save()
			stale = cur
			hasStale = true
		}
		m.mu.Unlock()
		if hasStale && stale.Card != "" {
			_ = m.alertClient(stale.AlertProfile).PatchCard(ctx, stale.Card, m.renderDraftCard(stale, stale.Status))
		}
		return "消息已变化或过期，未重拟", nil
	}

	opts := RedraftOpts{TierOffset: d.TierOffset, OwnerID: m.data.Owner}
	tag := "已精简重拟"
	if choice == "redraft_short" {
		opts.ExtraHint = conciseRedraftHint
	} else {
		opts.TierOffset = d.TierOffset + 1
		tag = "已换档重拟"
	}
	prop := m.redraft(ctx, history, opts)
	if strings.TrimSpace(prop.Reply) == "" {
		restorePending()
		return "", errors.New("重拟未产出有效回复，已保留原草稿")
	}

	m.mu.Lock()
	cur, ok := m.data.Drafts[targetID]
	if !ok || cur.Status != "redrafting" {
		m.mu.Unlock()
		return "", errors.New("草稿状态已变更")
	}
	cur.Reply = prop.Reply
	cur.TierOffset = opts.TierOffset
	cur.Evidence = prop.Evidence + "\n· " + tag
	cur.Status = "pending"
	m.data.Drafts[targetID] = cur
	saveErr := m.save()
	m.mu.Unlock()
	if saveErr != nil {
		return "", saveErr
	}
	if cur.Card != "" {
		_ = m.alertClient(cur.AlertProfile).PatchCard(ctx, cur.Card, m.renderDraftCard(cur, ""))
	}
	return tag, nil
}

func (m *Monitor) handleInvestigate(ctx context.Context, key, card string) (string, error) {
	m.mu.Lock()
	var targetID string
	var d Draft
	for id, item := range m.data.Drafts {
		if key != "" && item.Key == key && (card == "" || item.Card == card) && item.Status == "pending" {
			targetID = id
			d = item
			item.Status = "investigating"
			m.data.Drafts[id] = item
			_ = m.save()
			break
		}
	}
	m.mu.Unlock()
	if targetID == "" {
		return "", errors.New("草稿已处理或正在查证中")
	}
	if d.Card != "" {
		_ = m.alertClient(d.AlertProfile).PatchCard(ctx, d.Card, m.renderDraftCard(d, "正在由 @fast 只读查证中，完成后自动刷新本卡片…"))
	}
	if m.syncInvestigate {
		m.runInvestigate(ctx, targetID)
		return "已完成 @fast 只读查证并刷新草稿", nil
	}
	go m.runInvestigate(context.Background(), targetID)
	return "已转交 @fast 只读查证，完成后自动更新卡片", nil
}

func (m *Monitor) runInvestigate(ctx context.Context, targetID string) {
	runCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	m.mu.Lock()
	d, ok := m.data.Drafts[targetID]
	m.mu.Unlock()
	if !ok || d.Status != "investigating" {
		return
	}

	restoreWithNote := func(note string) {
		m.mu.Lock()
		cur, exists := m.data.Drafts[targetID]
		if !exists || cur.Status != "investigating" {
			m.mu.Unlock()
			return
		}
		cur.Status = "pending"
		if note != "" {
			cur.Evidence = strings.TrimSpace(cur.Evidence + "\n" + note)
		}
		m.data.Drafts[targetID] = cur
		_ = m.save()
		m.mu.Unlock()
		if cur.Card != "" {
			_ = m.alertClient(cur.AlertProfile).PatchCard(ctx, cur.Card, m.renderDraftCard(cur, ""))
		}
	}

	recent, err := m.cli.RecentFor(runCtx, d.Chat, d.ChatType)
	if err != nil || len(recent) == 0 {
		restoreWithNote("@fast 查证前无法核对原聊，已保留原草稿。")
		return
	}
	if ownMsg, replied := ownerRepliedSince(d, recent, m.data.Owner); replied {
		m.mu.Lock()
		cur, exists := m.data.Drafts[targetID]
		if exists {
			cur.Status = "你已回复，未代发"
			m.data.Drafts[targetID] = cur
			_ = m.save()
		}
		m.mu.Unlock()
		if exists {
			if cur.Card != "" {
				_ = m.alertClient(cur.AlertProfile).PatchCard(runCtx, cur.Card, m.renderDraftCard(cur, cur.Status))
			}
			m.style.RecordOwnerReply(cur, ownMsg)
		}
		return
	}
	history, fresh := sliceFreshHistory(d, recent, m.data.Owner)
	if !fresh {
		m.mu.Lock()
		cur, exists := m.data.Drafts[targetID]
		if exists {
			cur.Status = "消息已变化或过期，未发送"
			m.data.Drafts[targetID] = cur
			_ = m.save()
		}
		m.mu.Unlock()
		if exists && cur.Card != "" {
			_ = m.alertClient(cur.AlertProfile).PatchCard(runCtx, cur.Card, m.renderDraftCard(cur, cur.Status))
		}
		return
	}

	findings, err := m.investigate(runCtx, history)
	if err != nil || strings.TrimSpace(findings) == "" {
		msg := "@fast 查证暂不可用，已保留原草稿。"
		if err != nil {
			msg = "@fast 查证未完成（" + clipRunes(redact.Text(err.Error()), 60) + "），已保留原草稿。"
		}
		restoreWithNote(msg)
		return
	}

	proofLine := "@fast 只读查证：" + strings.TrimSpace(findings)
	prop := m.redraft(runCtx, history, RedraftOpts{ExtraProof: proofLine, OwnerID: m.data.Owner})

	m.mu.Lock()
	cur, exists := m.data.Drafts[targetID]
	if !exists || cur.Status != "investigating" {
		m.mu.Unlock()
		return
	}
	if strings.TrimSpace(prop.Reply) != "" {
		cur.Reply = prop.Reply
	}
	if strings.TrimSpace(prop.Evidence) != "" {
		cur.Evidence = prop.Evidence
		if !strings.Contains(cur.Evidence, "@fast 只读查证") {
			cur.Evidence += "\n" + proofLine
		}
	} else {
		cur.Evidence = strings.TrimSpace(cur.Evidence + "\n" + proofLine)
	}
	cur.Status = "pending"
	m.data.Drafts[targetID] = cur
	_ = m.save()
	m.mu.Unlock()

	if cur.Card != "" {
		_ = m.alertClient(cur.AlertProfile).PatchCard(runCtx, cur.Card, m.renderDraftCard(cur, ""))
	}
}

func (m *Monitor) handleCreateTodo(ctx context.Context, key, card string) (string, error) {
	m.mu.Lock()
	var targetID string
	var d Draft
	for id, item := range m.data.Drafts {
		if key != "" && item.Key == key && (card == "" || item.Card == card) {
			targetID = id
			d = item
			break
		}
	}
	m.mu.Unlock()
	if targetID == "" {
		return "", errors.New("未找到对应草稿")
	}
	if d.TaskCreated != "" {
		return "已创建过待办（" + d.TaskCreated + "）", nil
	}

	firstLine := strings.TrimSpace(strings.Split(strings.TrimSpace(d.Preview), "\n")[0])
	if firstLine == "" {
		firstLine = "跟进私聊事项"
	}
	summary := clipRunes(d.Name+"："+firstLine, 80)
	desc := fmt.Sprintf("来自 %s 的私聊：\n%s", d.Name, clipRunes(d.Preview, 300))
	if d.IsVipRadar {
		head := strings.TrimSpace(d.VipSummary)
		if head == "" {
			head = firstLine
		}
		summary = clipRunes("[老板反馈] "+d.Name+"："+head, 80)
		desc = fmt.Sprintf("来自 %s 的群聊反馈（%s）：\n研判：%s\n原话：%s", d.Name, d.VipPriority, head, clipRunes(d.Preview, 300))
	} else if d.ChatType == "group" {
		desc = fmt.Sprintf("来自 %s 的群聊 @我：\n%s", d.Name, clipRunes(d.Preview, 300))
	}

	var taskRef, badge string
	if task, err := m.cli.CreateTask(ctx, summary, desc, "", m.data.Owner, "todo-"+d.Source); err == nil {
		taskRef = "lark:" + task.ID
		badge = "✓ 已建飞书待办"
	} else {
		lt, lErr := m.todos.Add(d.Source, summary, desc, "")
		if lErr != nil {
			return "", lErr
		}
		taskRef = "local:" + lt.ID
		if lark.IsMissingScopeError(err) {
			badge = "✓ 已记入本机待办（授权 task:task:write 后自动同步飞书）"
		} else {
			badge = "✓ 已记入本机待办（飞书任务暂不可用）"
		}
	}

	m.mu.Lock()
	cur, ok := m.data.Drafts[targetID]
	if ok {
		cur.TaskCreated = taskRef
		if !strings.Contains(cur.Evidence, badge) {
			cur.Evidence = strings.TrimSpace(cur.Evidence + "\n" + badge)
		}
		m.data.Drafts[targetID] = cur
		_ = m.save()
	}
	m.mu.Unlock()

	if ok && cur.Card != "" && cur.Status == "pending" {
		_ = m.alertClient(cur.AlertProfile).PatchCard(ctx, cur.Card, m.renderDraftCard(cur, ""))
	}
	return badge, nil
}

// wakeSnoozed checks snoozed drafts whose reminder time has arrived and re-notifies if still unresolved.
func (m *Monitor) wakeSnoozed(ctx context.Context, now time.Time) {
	m.mu.Lock()
	var due []Draft
	for _, d := range m.data.Drafts {
		if d.Status == "snoozed" && !d.SnoozeUntil.IsZero() && !now.Before(d.SnoozeUntil) {
			due = append(due, d)
		}
	}
	m.mu.Unlock()

	for _, d := range due {
		recent, err := m.cli.RecentFor(ctx, d.Chat, d.ChatType)
		if err != nil || len(recent) == 0 {
			continue
		}
		if ownMsg, replied := ownerRepliedSince(d, recent, m.data.Owner); replied {
			m.mu.Lock()
			if cur, ok := m.data.Drafts[d.Source]; ok && cur.Status == "snoozed" {
				cur.Status = "你已回复，未代发"
				cur.SnoozeUntil = time.Time{}
				m.data.Drafts[d.Source] = cur
				_ = m.save()
			}
			m.mu.Unlock()
			m.style.RecordOwnerReply(d, ownMsg)
			continue
		}
		if !draftStillFresh(d, recent, m.data.Owner) {
			m.mu.Lock()
			if cur, ok := m.data.Drafts[d.Source]; ok && cur.Status == "snoozed" {
				cur.Status = "新消息已到，草稿失效"
				cur.SnoozeUntil = time.Time{}
				m.data.Drafts[d.Source] = cur
				_ = m.save()
			}
			m.mu.Unlock()
			m.style.RecordSuperseded(d.Source)
			continue
		}

		nonce := make([]byte, 16)
		_, _ = rand.Read(nonce)
		newKey := hex.EncodeToString(nonce)
		evidence := d.Evidence
		if !strings.HasPrefix(evidence, "【稍后提醒到期】") {
			evidence = "【稍后提醒到期】\n" + evidence
		}
		reDraft := d
		reDraft.Key = newKey
		reDraft.Evidence = evidence
		reDraft.Status = "pending"
		reDraft.SnoozeUntil = time.Time{}
		m.mu.Lock()
		if reDraft.IsVipRadar && reDraft.VipPriority == "P0" && reDraft.UrgentSentAt.IsZero() {
			if uMin := m.vipUrgentAfterMinLocked(); uMin > 0 {
				reDraft.UrgentDueAt = now.Add(time.Duration(uMin) * time.Minute)
			}
		}
		m.mu.Unlock()
		newCard, err := m.alertClient(d.AlertProfile).PrivateCard(ctx, m.data.Owner, "snooze-"+newKey, m.renderDraftCard(reDraft, ""))

		m.mu.Lock()
		if cur, ok := m.data.Drafts[d.Source]; ok && cur.Status == "snoozed" {
			cur.Key = newKey
			cur.Status = "pending"
			cur.SnoozeUntil = time.Time{}
			cur.Evidence = evidence
			if !reDraft.UrgentDueAt.IsZero() {
				cur.UrgentDueAt = reDraft.UrgentDueAt
			}
			if err == nil && newCard != "" {
				cur.Card = newCard
			}
			m.data.Drafts[d.Source] = cur
			_ = m.save()
		}
		m.mu.Unlock()
	}
}

func extractFormText(ev map[string]any, field string) string {
	switch fv := ev["form_value"].(type) {
	case string:
		if strings.TrimSpace(fv) == "" {
			return ""
		}
		var m map[string]any
		if json.Unmarshal([]byte(fv), &m) == nil {
			s, _ := m[field].(string)
			return strings.TrimSpace(s)
		}
	case map[string]any:
		s, _ := fv[field].(string)
		return strings.TrimSpace(s)
	}
	return ""
}
