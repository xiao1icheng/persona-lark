// Author: xiaolicheng
package inbox

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/xiao1icheng/persona-lark/internal/lark"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Draft struct {
	Key, Chat, Source, Hash, Name, Preview, Reply, Card, Status, Evidence string
	SenderID                                                              string    `json:",omitempty"`
	ChatType                                                              string    `json:",omitempty"` // p2p | group
	ChatName                                                              string    `json:",omitempty"`
	AutoReason                                                            string    `json:",omitempty"`
	Attachments                                                           []string  `json:",omitempty"`
	IsVipRadar                                                            bool      `json:",omitempty"`
	VipPriority                                                           string    `json:",omitempty"` // P0 | P1
	VipSummary                                                            string    `json:",omitempty"`
	VipCategory                                                           string    `json:",omitempty"`
	UrgentDueAt                                                           time.Time `json:",omitempty"`
	UrgentSentAt                                                          time.Time `json:",omitempty"`
	UrgentChan                                                            string    `json:",omitempty"`
	AlertProfile                                                          string    `json:",omitempty"`
	Created                                                               time.Time
	SnoozeUntil                                                           time.Time `json:",omitempty"`
	TaskCreated                                                           string    `json:",omitempty"`
	TierOffset                                                            int       `json:",omitempty"`
	QuietDeferred                                                         bool      `json:",omitempty"`
	DispatchedSession                                                     string    `json:",omitempty"`
}

type state struct {
	Owner, Profile      string
	Start, Cursor       time.Time
	Drafts              map[string]Draft
	GetHandled          map[string]time.Time `json:",omitempty"`
	Paused              bool                 `json:",omitempty"`
	GroupAtMe           bool                 `json:",omitempty"`
	GroupSkipAtAll      *bool                `json:",omitempty"` // nil defaults to true
	GroupFocusMode      bool                 `json:",omitempty"` // true = only FocusChats get real-time cards
	GroupAckMode        string               `json:",omitempty"` // ""(auto: react if AutoReply else manual) | react | reply | manual
	FocusChats          map[string]string    `json:",omitempty"` // chat_id -> group name
	AutoReply           bool                 `json:",omitempty"` // smart auto-reply for low-risk P2P DMs
	AutoReplyNotice     *bool                `json:",omitempty"` // nil defaults to true
	AlwaysReviewSenders map[string]string    `json:",omitempty"` // open_id (or name) -> display name
	AutoReplyLog        map[string]time.Time `json:",omitempty"` // chat_id -> last auto-reply timestamp
	MutedSenders        map[string]string    `json:",omitempty"`
	MutedChats          map[string]string    `json:",omitempty"`
	VipWatchEnabled     bool                 `json:",omitempty"` // full-group VIP/boss feedback radar (no @me required)
	VipWatchSenders     map[string]string    `json:",omitempty"` // ou_open_id -> display name
	VipWatchMutedChats  map[string]string    `json:",omitempty"` // chat_id -> group name excluded from VIP radar
	VipUrgentAfterMin   *int                 `json:",omitempty"` // nil defaults to 10; 0 disables P0 auto-DING
	VipAlertBotProfile  string               `json:",omitempty"` // optional dedicated alert bot lark-cli profile
	VipFocusTopics      string               `json:",omitempty"` // optional comma-separated focus areas/modules
	VipFolded           map[string]time.Time `json:",omitempty"` // message_id -> foldedAt (dedup P2 noise)
	VipFoldedLog        []VipFoldedEntry     `json:",omitempty"` // recent P2 folded VIP messages (48h)
	QuietHoursEnabled   bool                 `json:",omitempty"` // quiet hours: suppress non-P0 Lark cards
	QuietStart          string               `json:",omitempty"` // HH:MM (default 22:30)
	QuietEnd            string               `json:",omitempty"` // HH:MM (default 08:30)
	QuietWeekends       bool                 `json:",omitempty"` // all-day quiet on Sat/Sun
}

type deferredChat struct {
	msgID     string
	hash      string
	firstSeen time.Time
	lastSeen  time.Time
}

type Monitor struct {
	mu              sync.Mutex
	cli             *lark.CLIClient
	path            string
	lock            *os.File
	data            state
	warning         string
	getSince        time.Time
	simpleSince     time.Time
	deferred        map[string]deferredChat
	style           *styleStore
	todos           *todoStore
	generate        func(context.Context, []lark.PrivateMessage) proposal
	redraft         func(context.Context, []lark.PrivateMessage, RedraftOpts) proposal
	investigate     func(context.Context, []lark.PrivateMessage) (string, error)
	vipTriage       func(context.Context, []lark.PrivateMessage, vipTriageOpts) vipTriageResult
	alertMu         sync.Mutex
	alertClients    map[string]*lark.CLIClient
	defaultProfile  string
	alertProfileCh  chan string
	syncInvestigate bool
}

func debounceWindow() time.Duration {
	raw := strings.TrimSpace(os.Getenv("STUDIO_INBOX_DEBOUNCE_SEC"))
	if raw == "" {
		return 0
	}
	sec, err := strconv.Atoi(raw)
	if err != nil || sec <= 0 {
		return 0
	}
	if sec > 120 {
		sec = 120
	}
	return time.Duration(sec) * time.Second
}

func (m *Monitor) hasDeferred() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.deferred) > 0
}

func burstPreview(history []lark.PrivateMessage) string {
	last := history[0]
	if last.Kind != "text" && last.Kind != "post" {
		txt, refs := lark.ParseMediaRefs(last.Kind, last.Content)
		if txt != "" && txt != last.Content {
			return redact.Text(txt)
		}
		if len(refs) > 0 && refs[0].Name != "" {
			return "[" + refs[0].Kind + ": " + refs[0].Name + "]"
		}
		return "[" + last.Kind + "]"
	}
	var parts []string
	for i, msg := range history {
		if i >= 4 || msg.Chat != last.Chat || msg.Sender.ID != last.Sender.ID || msg.Deleted || (msg.Kind != "text" && msg.Kind != "post") {
			break
		}
		if i > 0 {
			if sensitive.MatchString(msg.Content) || credential.MatchString(msg.Content) {
				break
			}
			if !within(last, msg, 2*time.Minute) {
				break
			}
		}
		if s := strings.TrimSpace(redact.Text(msg.Content)); s != "" {
			parts = append(parts, s)
		}
	}
	if len(parts) == 0 {
		return redact.Text(last.Content)
	}
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	preview := strings.Join(parts, "\n")
	if r := []rune(preview); len(r) > 500 {
		preview = string(r[:500]) + "…"
	}
	return preview
}

func Open(ctx context.Context, home, profile string) (*Monitor, error) {
	style := openStyleStore(resolveStylePath(home))
	todos := openTodoStore(filepath.Join(home, "todos.json"))
	m := &Monitor{
		path:           filepath.Join(home, "inbox.json"),
		cli:            lark.NewCLIClient("", profile),
		deferred:       map[string]deferredChat{},
		style:          style,
		todos:          todos,
		alertClients:   map[string]*lark.CLIClient{},
		defaultProfile: strings.TrimSpace(profile),
		alertProfileCh: make(chan string, 1),
	}
	m.vipTriage = func(ctx context.Context, history []lark.PrivateMessage, opts vipTriageOpts) vipTriageResult {
		peerID := ""
		if len(history) > 0 {
			peerID = history[0].Sender.ID
		}
		return triageVipGroupMessage(ctx, history, style.PromptContextForPeer(peerID), opts)
	}
	m.investigate = func(ctx context.Context, history []lark.PrivateMessage) (string, error) {
		return investigateWithPersonaForOwner(ctx, history, m.data.Owner)
	}
	m.generate = func(ctx context.Context, history []lark.PrivateMessage) proposal {
		peerID, senderName, chatType, chatID := "", "", "p2p", ""
		if len(history) > 0 {
			peerID = history[0].Sender.ID
			senderName = history[0].Sender.Name
			if history[0].Type != "" {
				chatType = history[0].Type
			}
			chatID = history[0].Chat
		}
		m.mu.Lock()
		ownerID := m.data.Owner
		m.mu.Unlock()
		quoted := m.resolveQuotedMessage(ctx, history, ownerID)
		allowAuto := false
		m.mu.Lock()
		if m.data.AutoReply && chatType == "p2p" {
			recentAuto := 0
			if t, ok := m.data.AutoReplyLog[chatID]; ok && time.Since(t) < 10*time.Minute {
				recentAuto = 1
			}
			var attachments []string
			if len(history) > 0 {
				_, refs := lark.ParseMediaRefs(history[0].Kind, history[0].Content)
				if len(refs) > 0 {
					attachments = []string{"media"}
				}
			}
			if ok, _ := precheckAutoEligible(chatType, peerID, senderName, attachments, history, m.data.AlwaysReviewSenders, recentAuto); ok && autoTextRisk(quoted) == "" {
				allowAuto = true
			}
		}
		m.mu.Unlock()
		return generateWithOpts(ctx, history, style.PromptContextForPeer(peerID), RedraftOpts{
			OwnerID:       ownerID,
			AllowAuto:     allowAuto,
			QuotedMessage: quoted,
		})
	}
	m.redraft = func(ctx context.Context, history []lark.PrivateMessage, opts RedraftOpts) proposal {
		peerID := ""
		if len(history) > 0 {
			peerID = history[0].Sender.ID
		}
		if opts.OwnerID == "" {
			opts.OwnerID = m.data.Owner
		}
		if opts.QuotedMessage == "" {
			opts.QuotedMessage = m.resolveQuotedMessage(ctx, history, opts.OwnerID)
		}
		return generateWithOpts(ctx, history, style.PromptContextForPeer(peerID), opts)
	}
	owner, err := m.cli.User(ctx)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(m.path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if tryLockExclusive(f) != nil {
		f.Close()
		return nil, errors.New("私聊监控已在运行")
	}
	m.lock = f
	b, err := os.ReadFile(m.path)
	if os.IsNotExist(err) {
		start := time.Now().Truncate(time.Second).Add(time.Second)
		m.data = state{Owner: owner, Profile: profile, Start: start, Cursor: start, Drafts: map[string]Draft{}}
		err = m.save()
	} else if err == nil {
		err = json.Unmarshal(b, &m.data)
		if m.data.Owner != owner || m.data.Profile != profile || m.data.Drafts == nil || m.data.Start.IsZero() {
			err = errors.New("私聊账号或状态异常，停止处理")
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	if m.data.MutedSenders == nil {
		m.data.MutedSenders = map[string]string{}
	}
	if m.data.MutedChats == nil {
		m.data.MutedChats = map[string]string{}
	}
	if m.data.FocusChats == nil {
		m.data.FocusChats = map[string]string{}
	}
	if m.data.AlwaysReviewSenders == nil {
		m.data.AlwaysReviewSenders = map[string]string{}
	}
	if m.data.AutoReplyLog == nil {
		m.data.AutoReplyLog = map[string]time.Time{}
	}
	if m.data.VipWatchSenders == nil {
		m.data.VipWatchSenders = map[string]string{}
	}
	if m.data.VipWatchMutedChats == nil {
		m.data.VipWatchMutedChats = map[string]string{}
	}
	if m.data.VipFolded == nil {
		m.data.VipFolded = map[string]time.Time{}
	}
	if os.Getenv("STUDIO_INBOX_GROUP_AT_ME") == "1" {
		m.data.GroupAtMe = true
	}
	if os.Getenv("STUDIO_INBOX_AUTO_REPLY") == "1" {
		m.data.AutoReply = true
	}
	if os.Getenv("STUDIO_INBOX_VIP_WATCH") == "1" {
		m.data.VipWatchEnabled = true
	}
	if os.Getenv("STUDIO_INBOX_SIMPLE") == "1" {
		m.simpleSince = time.Now()
	}
	if os.Getenv("STUDIO_INBOX_GET") == "1" {
		m.getSince = time.Now()
		if m.data.GetHandled == nil {
			m.data.GetHandled = make(map[string]time.Time)
		}
	}
	return m, nil
}

func (m *Monitor) save() error {
	b, err := json.Marshal(m.data)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(m.path), ".inbox-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), m.path)
}

func (m *Monitor) Run(ctx context.Context) {
	stream := lark.EventStream{Profile: m.data.Profile, EventKey: "card.action.trigger"}
	go stream.Run(ctx, func(ev map[string]any) { m.card(ctx, ev) })
	go m.runAlertBotCardStream(ctx)
	for {
		err := m.scan(ctx, time.Now().Truncate(time.Second))
		m.mu.Lock()
		m.warning = ""
		if err != nil {
			m.warning = err.Error()
			log.Print("私聊扫描未完成，稍后重试")
		}
		vipActive := m.data.VipWatchEnabled && len(m.data.VipWatchSenders) > 0
		m.mu.Unlock()
		interval := 30 * time.Second
		if vipActive {
			interval = 20 * time.Second
		}
		if !m.getSince.IsZero() {
			interval = 10 * time.Second
		}
		wait := interval
		if m.hasDeferred() {
			if d := debounceWindow(); d > 0 {
				fast := d / 2
				if fast < 2*time.Second {
					fast = 2 * time.Second
				}
				if fast < wait {
					wait = fast
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// runAlertBotCardStream manages an optional secondary card.action.trigger stream whenever
// VipAlertBotProfile is set to a dedicated 3rd bot distinct from the default inbox profile.
func (m *Monitor) runAlertBotCardStream(ctx context.Context) {
	var cancelCur context.CancelFunc
	curProfile := ""
	syncStream := func(target string) {
		target = strings.TrimSpace(target)
		if target == m.defaultProfile {
			target = ""
		}
		if target == curProfile {
			return
		}
		if cancelCur != nil {
			cancelCur()
			cancelCur = nil
		}
		curProfile = target
		if curProfile == "" {
			return
		}
		subCtx, cancel := context.WithCancel(ctx)
		cancelCur = cancel
		stream := lark.EventStream{Profile: curProfile, EventKey: "card.action.trigger"}
		go stream.Run(subCtx, func(ev map[string]any) { m.card(subCtx, ev) })
	}
	m.mu.Lock()
	initial := m.data.VipAlertBotProfile
	m.mu.Unlock()
	syncStream(initial)
	defer func() {
		if cancelCur != nil {
			cancelCur()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case next := <-m.alertProfileCh:
			syncStream(next)
		}
	}
}

func (m *Monitor) check(ctx context.Context) error {
	if id, err := m.cli.User(ctx); err != nil || id != m.data.Owner {
		return errors.New("用户身份不可用或已切换")
	}
	return nil
}

func fingerprint(msg lark.PrivateMessage) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join([]string{msg.ID, msg.Chat, msg.Sender.ID, msg.Kind, msg.Content}, "\x00"))))
}

func (m *Monitor) scan(ctx context.Context, now time.Time) error {
	if err := m.check(ctx); err != nil {
		return err
	}
	if m.IsPaused() {
		return nil
	}
	m.wakeSnoozed(ctx, now)
	m.checkVipUrgentEscalations(ctx, now)
	start := m.data.Cursor.Add(-5 * time.Minute)
	if start.Before(m.data.Start) {
		start = m.data.Start
	}
	if start.Before(now.Add(-24 * time.Hour)) {
		start = now.Add(-24 * time.Hour)
	}
	if !start.Before(now) {
		return nil
	}
	msgs, err := m.cli.SearchPrivate(ctx, start, now)
	if err != nil {
		return err
	}
	m.mu.Lock()
	groupAtMe := m.data.GroupAtMe
	skipAtAll := m.groupSkipAtAllLocked()
	groupFocusMode := m.data.GroupFocusMode
	vipIDs := m.vipSenderIDsLocked()
	m.mu.Unlock()
	seenMsgIDs := map[string]bool{}
	for _, pm := range msgs {
		if pm.ID != "" {
			seenMsgIDs[pm.ID] = true
		}
	}
	vipMsgIDs := map[string]bool{}
	if groupAtMe {
		if gmsgs, gerr := m.cli.SearchGroupAtMe(ctx, start, now); gerr == nil {
			for _, gm := range gmsgs {
				m.mu.Lock()
				isVip := m.isVipSenderLocked(gm.Sender.ID) && !m.isVipChatMutedLocked(gm.Chat)
				allowed := m.isGroupAllowedRealtimeLocked(gm.Chat)
				m.mu.Unlock()
				if isVip {
					vipMsgIDs[gm.ID] = true
				} else {
					if skipAtAll && gm.IsAtAll(m.data.Owner) {
						continue
					}
					if groupFocusMode && !allowed {
						continue
					}
				}
				if !seenMsgIDs[gm.ID] {
					seenMsgIDs[gm.ID] = true
					msgs = append(msgs, gm)
				}
			}
		} else {
			log.Print("群聊 @我 检索跳过（可能缺少群消息搜索权限或网络抖动）")
		}
	}
	if len(vipIDs) > 0 {
		if vmsgs, verr := m.cli.SearchGroupBySenders(ctx, vipIDs, start, now); verr == nil {
			for _, vm := range vmsgs {
				m.mu.Lock()
				vipMuted := m.isVipChatMutedLocked(vm.Chat)
				m.mu.Unlock()
				if vipMuted {
					continue
				}
				vipMsgIDs[vm.ID] = true
				if !seenMsgIDs[vm.ID] {
					seenMsgIDs[vm.ID] = true
					msgs = append(msgs, vm)
				}
			}
		} else {
			log.Print("老板全群雷达检索跳过（可能缺少群消息搜索权限或网络抖动）")
		}
	}
	chats := map[string]bool{}
	var incoming []lark.PrivateMessage
	m.mu.Lock()
	for k, d := range m.data.Drafts {
		if d.Status == "pending" && d.Evidence == "" {
			d.Status = "旧版草稿失效，未发送"
			m.data.Drafts[k] = d
			if d.Card != "" {
				_ = m.alertClient(d.AlertProfile).PatchCard(ctx, d.Card, m.renderDraftCard(d, d.Status))
			}
		}
		if d.Status == "pending" && now.Sub(d.Created) > 24*time.Hour {
			d.Status = "已过期，未发送"
			m.data.Drafts[k] = d
		}
		if d.Status == "pending" && d.ChatType == "group" && d.Chat != "" {
			// Owner replies in groups do not carry --is-at-me, so recheck pending group chats to clear cards promptly.
			chats[d.Chat] = true
		}
		if now.Sub(d.Created) > 25*time.Hour && (d.Status != "snoozed" || d.SnoozeUntil.IsZero() || !now.Before(d.SnoozeUntil)) {
			delete(m.data.Drafts, k)
		}
	}
	for _, msg := range msgs {
		isVip := msg.Type == "group" && vipMsgIDs[msg.ID]
		isAllowedType := msg.Type == "p2p" || (groupAtMe && msg.Type == "group") || isVip
		if !isAllowedType || msg.Deleted || msg.Sender.Type != "user" || !strings.HasPrefix(msg.Sender.ID, "ou_") || !strings.HasPrefix(msg.ID, "om_") || !strings.HasPrefix(msg.Chat, "oc_") {
			continue
		}
		if isVip {
			if m.isVipChatMutedLocked(msg.Chat) {
				continue
			}
			if _, folded := m.data.VipFolded[msg.ID]; folded {
				continue
			}
		} else {
			if msg.Type == "group" && skipAtAll && msg.IsAtAll(m.data.Owner) {
				continue
			}
			if msg.Type == "group" && groupFocusMode && !m.isGroupAllowedRealtimeLocked(msg.Chat) {
				continue
			}
			if m.isMutedLocked(msg.Chat, msg.Sender.ID) {
				continue
			}
		}
		if msg.Sender.ID == m.data.Owner {
			for _, d := range m.data.Drafts {
				if d.Chat == msg.Chat && d.Status == "pending" {
					chats[msg.Chat] = true
					break
				}
			}
			continue
		}
		if msg.Type == "p2p" && !m.getSince.IsZero() && !msg.Sender.Agent && msg.Kind != "" && msg.Kind != "system" {
			if _, ok := m.data.GetHandled[msg.ID]; !ok {
				incoming = append(incoming, msg)
			}
		}
		if _, ok := m.data.Drafts[msg.ID]; !ok {
			chats[msg.Chat] = true
		}
	}
	for chat, def := range m.deferred {
		if now.Sub(def.firstSeen) > 10*time.Minute {
			delete(m.deferred, chat)
			continue
		}
		chats[chat] = true
	}
	m.mu.Unlock()
	for _, msg := range incoming {
		if err := m.acknowledge(ctx, msg, now); err != nil {
			log.Print("Get 表情未确认，继续处理草稿")
		}
	}
	var issue error
	for chat := range chats {
		if err := m.prepareAtWithVip(ctx, chat, msgs, vipMsgIDs, now); err != nil {
			issue = err
		}
	}
	if issue != nil {
		return issue
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, t := range m.data.GetHandled {
		if now.Sub(t) > 25*time.Hour {
			delete(m.data.GetHandled, id)
		}
	}
	for cid, t := range m.data.AutoReplyLog {
		if now.Sub(t) > 24*time.Hour {
			delete(m.data.AutoReplyLog, cid)
		}
	}
	m.pruneVipFoldedLocked(now)
	m.data.Cursor = now
	return m.save()
}
