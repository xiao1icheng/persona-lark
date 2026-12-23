package inbox

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/cards"
	"github.com/xiao1icheng/persona-lark-studio/internal/lark"
	"github.com/xiao1icheng/persona-lark-studio/internal/redact"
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
	vipTriage      func(context.Context, []lark.PrivateMessage, vipTriageOpts) vipTriageResult
	alertMu        sync.Mutex
	alertClients   map[string]*lark.CLIClient
	defaultProfile string
	alertProfileCh chan string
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

func (m *Monitor) prepare(ctx context.Context, chat string, msgs []lark.PrivateMessage) error {
	return m.prepareAt(ctx, chat, msgs, time.Now().Truncate(time.Second))
}

func (m *Monitor) prepareAt(ctx context.Context, chat string, msgs []lark.PrivateMessage, now time.Time) error {
	return m.prepareAtWithVip(ctx, chat, msgs, nil, now)
}

func (m *Monitor) prepareAtWithVip(ctx context.Context, chat string, msgs []lark.PrivateMessage, vipMsgIDs map[string]bool, now time.Time) error {
	chatTypeHint := "p2p"
	for i := range msgs {
		if msgs[i].Chat == chat && msgs[i].Type == "group" {
			chatTypeHint = "group"
			break
		}
	}
	if chatTypeHint != "group" {
		m.mu.Lock()
		for _, d := range m.data.Drafts {
			if d.Chat == chat && d.ChatType == "group" && d.Status == "pending" {
				chatTypeHint = "group"
				break
			}
		}
		m.mu.Unlock()
	}
	history, err := m.cli.RecentFor(ctx, chat, chatTypeHint)
	if err != nil {
		return err
	}
	if len(history) == 0 {
		m.mu.Lock()
		delete(m.deferred, chat)
		m.mu.Unlock()
		return nil
	}
	last := history[0]
	if last.Sender.ID == m.data.Owner {
		var replied []Draft
		m.mu.Lock()
		delete(m.deferred, chat)
		for id, d := range m.data.Drafts {
			if d.Chat == chat && d.Status == "pending" {
				d.Status = "你已回复，未代发"
				m.data.Drafts[id] = d
				replied = append(replied, d)
				if d.Card != "" {
					_ = m.alertClient(d.AlertProfile).PatchCard(ctx, d.Card, m.renderDraftCard(d, d.Status))
				}
			}
		}
		saveErr := m.save()
		m.mu.Unlock()
		for _, d := range replied {
			m.style.RecordOwnerReply(d, last)
		}
		return saveErr
	}
	// In a group chat, the owner may have replied and another colleague spoke afterward.
	// Mark any older pending draft resolved if an owner reply sits newer than that draft's source.
	if chatTypeHint == "group" {
		type ownerPair struct {
			draft Draft
			reply lark.PrivateMessage
		}
		var resolved []ownerPair
		m.mu.Lock()
		changed := false
		for id, d := range m.data.Drafts {
			if d.Chat == chat && d.Status == "pending" {
				if ownMsg, ok := ownerRepliedSince(d, history, m.data.Owner); ok {
					d.Status = "你已回复，未代发"
					m.data.Drafts[id] = d
					changed = true
					resolved = append(resolved, ownerPair{d, ownMsg})
					if d.Card != "" {
						_ = m.alertClient(d.AlertProfile).PatchCard(ctx, d.Card, m.renderDraftCard(d, d.Status))
					}
				}
			}
		}
		if changed {
			_ = m.save()
		}
		m.mu.Unlock()
		for _, p := range resolved {
			m.style.RecordOwnerReply(p.draft, p.reply)
		}
	}
	m.mu.Lock()
	groupAtMe := m.data.GroupAtMe
	skipAtAll := m.groupSkipAtAllLocked()
	groupFocusMode := m.data.GroupFocusMode
	mutedChat := m.isMutedLocked(chat, "")
	vipMutedChat := m.isVipChatMutedLocked(chat)
	m.mu.Unlock()
	hasVipForChat := false
	if !vipMutedChat && len(vipMsgIDs) > 0 {
		for i := range msgs {
			if msgs[i].Chat == chat && msgs[i].Type == "group" && vipMsgIDs[msgs[i].ID] {
				hasVipForChat = true
				break
			}
		}
	}
	if mutedChat && !hasVipForChat {
		m.mu.Lock()
		delete(m.deferred, chat)
		m.mu.Unlock()
		return nil
	}
	matchIdx := -1
	var matchedMsg *lark.PrivateMessage
	matchedVip := false
	m.mu.Lock()
	// Prioritize VIP group messages first so a boss's complaint is never delayed behind a colleague's @me in the same scan.
	for _, vipPass := range []bool{true, false} {
		if vipPass && !hasVipForChat {
			continue
		}
		for idx, cand := range history {
			if cand.Sender.ID == m.data.Owner {
				break // owner already replied newer than any older message in this chat
			}
			for i := range msgs {
				v := &msgs[i]
				isVip := v.Type == "group" && vipMsgIDs[v.ID]
				if vipPass != isVip {
					continue
				}
				allowedType := v.Type == "p2p" || (groupAtMe && v.Type == "group") || isVip
				if idx > 0 && v.Type != "group" {
					continue // P2P always requires latest message; group allows newer chatter by others
				}
				if isVip {
					if vipMutedChat {
						continue
					}
					if _, folded := m.data.VipFolded[cand.ID]; folded {
						continue
					}
				} else {
					if mutedChat {
						continue
					}
					if v.Type == "group" && skipAtAll && v.IsAtAll(m.data.Owner) {
						continue
					}
					if v.Type == "group" && groupFocusMode && !m.isGroupAllowedRealtimeLocked(v.Chat) {
						continue
					}
				}
				if allowedType && v.Sender.Type == "user" && strings.HasPrefix(v.ID, "om_") && v.ID == cand.ID && v.Chat == chat && v.Sender.ID == cand.Sender.ID && strings.HasPrefix(v.Sender.ID, "ou_") && !v.Deleted {
					if !isVip && m.isMutedLocked(chat, cand.Sender.ID) {
						continue
					}
					// For group chats, skip already-drafted messages so another colleague's or VIP's message in the same scan is not dropped.
					if v.Type == "group" {
						if _, already := m.data.Drafts[cand.ID]; already {
							continue
						}
					}
					matchIdx = idx
					matchedMsg = v
					matchedVip = isVip
					break
				}
			}
			if matchedMsg != nil {
				break
			}
		}
		if matchedMsg != nil {
			break
		}
	}
	m.mu.Unlock()
	if matchIdx > 0 {
		history = history[matchIdx:]
		last = history[0]
	}
	if last.Deleted || last.Sender.Agent || last.Sender.Type != "user" || matchedMsg == nil {
		m.mu.Lock()
		delete(m.deferred, chat)
		m.mu.Unlock()
		return nil
	}
	chatType := matchedMsg.Type
	if chatType == "" {
		chatType = "p2p"
	}
	chatName := strings.TrimSpace(matchedMsg.ChatName)
	history[0].Type = chatType
	if chatName != "" {
		history[0].ChatName = chatName
	}
	m.mu.Lock()
	_, exists := m.data.Drafts[last.ID]
	m.mu.Unlock()
	if exists {
		m.mu.Lock()
		delete(m.deferred, chat)
		m.mu.Unlock()
		return nil
	}
	if debounce := debounceWindow(); debounce > 0 {
		h := fingerprint(last)
		maxWait := debounce * 3
		if maxWait < 45*time.Second {
			maxWait = 45 * time.Second
		}
		var coalescedID string
		shouldWait := false
		m.mu.Lock()
		def, ok := m.deferred[chat]
		switch {
		case !ok:
			m.deferred[chat] = deferredChat{msgID: last.ID, hash: h, firstSeen: now, lastSeen: now}
			shouldWait = true
		case def.msgID != last.ID || def.hash != h:
			if now.Sub(def.firstSeen) < maxWait {
				if def.msgID != last.ID {
					coalescedID = def.msgID
				}
				def.msgID = last.ID
				def.hash = h
				def.lastSeen = now
				m.deferred[chat] = def
				shouldWait = true
			} else {
				delete(m.deferred, chat)
			}
		case now.Sub(def.lastSeen) < debounce:
			shouldWait = true
		default:
			delete(m.deferred, chat)
		}
		m.mu.Unlock()
		if coalescedID != "" {
			m.style.RecordCoalesced(coalescedID)
		}
		if shouldWait {
			return nil
		}
	}
	simple := ""
	if chatType == "p2p" {
		simple = simpleReply(history, m.data.Owner)
		if !slices.ContainsFunc(msgs, func(msg lark.PrivateMessage) bool {
			return msg.Type == "p2p" && !msg.Deleted && !msg.Updated && !msg.Sender.Agent && msg.Sender.Type == "user" && fingerprint(msg) == fingerprint(last)
		}) {
			simple = ""
		}
	}
	// Preserve multi-person context for group chats; keep strict 2-party truncation for P2P.
	if chatType != "group" {
		for i, msg := range history {
			if msg.Sender.ID != last.Sender.ID && msg.Sender.ID != m.data.Owner {
				history = history[:i]
				break
			}
		}
	}
	// Enrich multimodal attachments & merge_forward messages (read-only, redacted).
	var attachments []string
	_, mediaRefs := lark.ParseMediaRefs(last.Kind, last.Content)
	for _, ref := range mediaRefs {
		switch ref.Kind {
		case "merge_forward":
			if expanded, err := m.cli.ExpandMessage(ctx, "user", last.ID); err == nil && strings.TrimSpace(expanded) != "" {
				history[0].Kind = "text"
				history[0].Content = "[合并转发摘要]\n" + expanded
				attachments = append(attachments, "合并转发已展开")
			} else {
				attachments = append(attachments, "合并转发")
			}
		case "image":
			attachments = append(attachments, "图片")
		case "file":
			if ref.Name != "" {
				attachments = append(attachments, "文件: "+ref.Name)
			} else {
				attachments = append(attachments, "文件")
			}
		case "audio":
			attachments = append(attachments, "语音")
		case "media":
			if ref.Name != "" {
				attachments = append(attachments, "媒体: "+ref.Name)
			} else {
				attachments = append(attachments, "媒体")
			}
		}
	}
	name := last.Sender.Name
	if name == "" {
		name = "联系人 " + last.Sender.ID[max(0, len(last.Sender.ID)-5):]
	}
	displayName := name
	if chatType == "group" {
		if chatName != "" {
			displayName = fmt.Sprintf("[群·%s] %s", clipRunes(chatName, 18), name)
		} else {
			displayName = "[群聊@我] " + name
		}
	}
	preview := burstPreview(history)

	// VIP/Boss full-group radar lane: handles both non-@me dissatisfaction/feedback and @me from watched VIPs.
	if matchedVip && chatType == "group" {
		burst := vipBurstMessages(history)
		burstAtts := collectBurstAttachments(burst)
		for _, a := range burstAtts {
			if !slices.Contains(attachments, a) {
				attachments = append(attachments, a)
			}
		}
		vipPreview := preview
		if len(burstAtts) > 0 && !strings.Contains(vipPreview, "[") {
			vipPreview = "[" + strings.Join(burstAtts, "/") + "]\n" + vipPreview
		}
		vipDisplayName := name
		if chatName != "" {
			vipDisplayName = fmt.Sprintf("[群·%s] %s", clipRunes(chatName, 18), name)
		} else {
			vipDisplayName = "[群·雷达] " + name
		}
		m.mu.Lock()
		ownerID := m.data.Owner
		focusTopics := m.defaultFocusTopicsLocked()
		alertProf := strings.TrimSpace(m.data.VipAlertBotProfile)
		urgentMin := m.vipUrgentAfterMinLocked()
		m.mu.Unlock()
		quoted := m.resolveQuotedMessage(ctx, history, ownerID)
		triageRes := m.vipTriage(ctx, history, vipTriageOpts{
			OwnerID:       ownerID,
			QuotedMessage: quoted,
			Attachments:   attachments,
			FocusTopics:   focusTopics,
		})
		if triageRes.Level == "P2" {
			m.mu.Lock()
			m.recordVipFoldedLocked(last, vipPreview, triageRes.Summary, now)
			for _, bm := range burst {
				if bm.ID != "" {
					m.data.VipFolded[bm.ID] = now
				}
			}
			saveErr := m.save()
			m.mu.Unlock()
			return saveErr
		}
		if hasModelDrafter() {
			current, e := m.cli.RecentFor(ctx, chat, "group")
			if e != nil {
				return e
			}
			if _, replied := ownerRepliedSince(Draft{ChatType: "group", Source: last.ID}, current, ownerID); replied {
				return nil
			}
		}
		if err = m.check(ctx); err != nil {
			return err
		}
		nonce := make([]byte, 16)
		if _, err = rand.Read(nonce); err != nil {
			return err
		}
		d := Draft{
			Key:          hex.EncodeToString(nonce),
			Name:         vipDisplayName,
			SenderID:     last.Sender.ID,
			ChatType:     "group",
			ChatName:     chatName,
			Attachments:  attachments,
			IsVipRadar:   true,
			VipPriority:  triageRes.Level,
			VipSummary:   triageRes.Summary,
			VipCategory:  triageRes.Category,
			AlertProfile: alertProf,
			Chat:         chat,
			Source:       last.ID,
			Hash:         fingerprint(last),
			Preview:      vipPreview,
			Reply:        triageRes.Reply,
			Evidence:     triageRes.Evidence,
			Created:      now,
			Status:       "pending",
		}
		if d.VipPriority == "P0" && urgentMin > 0 {
			d.UrgentDueAt = now.Add(time.Duration(urgentMin) * time.Minute)
		}
		if d.Evidence == "" {
			d.Evidence = "老板全群雷达研判"
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if _, exists := m.data.Drafts[last.ID]; exists {
			return nil
		}
		var supersededIDs []string
		for id, prev := range m.data.Drafts {
			if prev.Chat == chat && prev.Status == "pending" && prev.SenderID == last.Sender.ID {
				prev.Status = "新消息已到，草稿失效"
				m.data.Drafts[id] = prev
				supersededIDs = append(supersededIDs, prev.Source)
				if prev.Card != "" {
					_ = m.alertClient(prev.AlertProfile).PatchCard(ctx, prev.Card, m.renderDraftCard(prev, prev.Status))
				}
			}
		}
		m.data.Drafts[last.ID] = d
		if err = m.save(); err != nil {
			delete(m.data.Drafts, last.ID)
			return err
		}
		for _, sid := range supersededIDs {
			m.style.RecordSuperseded(sid)
		}
		if m.isQuietNowLocked(now) && !ShouldPenetrateQuietHours(d) {
			d.QuietDeferred = true
			d.Evidence = strings.TrimSpace(d.Evidence + "\n· 免打扰时段静默暂存（未弹飞书卡片，可在 Persona 待处理查看）")
			m.data.Drafts[last.ID] = d
			return m.save()
		}
		d.Card, err = m.alertClient(alertProf).PrivateCard(ctx, ownerID, "vip-"+d.Key, m.renderDraftCard(d, ""))
		m.data.Drafts[last.ID] = d
		if saveErr := m.save(); saveErr != nil {
			return saveErr
		}
		return err
	}

	// Fast-path for ultra-short, zero-risk group @me pure-acknowledgement/in-progress closing replies
	// (e.g. "@肖立程 好的 正在看"): react with OK or send a fixed micro-courtesy reply with 0 LLM calls.
	groupAckFallbackNote := ""
	if chatType == "group" {
		m.mu.Lock()
		ackMode := m.groupAckModeLocked()
		ownerID := m.data.Owner
		alwaysReview := make(map[string]string, len(m.data.AlwaysReviewSenders))
		for k, v := range m.data.AlwaysReviewSenders {
			alwaysReview[k] = v
		}
		m.mu.Unlock()
		if ackMode != "manual" {
			if matched, shortReply, ackReason := isGroupPureAck(last, attachments, ownerID, alwaysReview); matched {
				nonce := make([]byte, 16)
				if _, err = rand.Read(nonce); err != nil {
					return err
				}
				if err = m.check(ctx); err != nil {
					return err
				}
				switch ackMode {
				case "react":
					m.mu.Lock()
					_, already := m.data.Drafts[last.ID]
					m.mu.Unlock()
					if already {
						return nil
					}
					rctx, rcancel := context.WithTimeout(ctx, 8*time.Second)
					reactErr := m.cli.AddUserReaction(rctx, last.ID, ownerID, "OK")
					rcancel()
					if reactErr == nil {
						d := Draft{
							Key:         hex.EncodeToString(nonce),
							Name:        displayName,
							SenderID:    last.Sender.ID,
							ChatType:    chatType,
							ChatName:    chatName,
							AutoReason:  ackReason,
							Attachments: attachments,
							Chat:        chat,
							Source:      last.ID,
							Hash:        fingerprint(last),
							Preview:     preview,
							Reply:       "[OK 表情]",
							Evidence:    "群聊纯确认 · 自动点 OK 表情（0 LLM 调用）：" + ackReason,
							Created:     time.Now(),
							Status:      "已自动点OK",
						}
						m.mu.Lock()
						if _, exists := m.data.Drafts[last.ID]; exists {
							m.mu.Unlock()
							return nil
						}
						var supersededIDs []string
						for id, prev := range m.data.Drafts {
							if prev.Chat == chat && prev.Status == "pending" && (prev.SenderID == "" || prev.SenderID == last.Sender.ID) {
								prev.Status = "新消息已到，草稿失效"
								m.data.Drafts[id] = prev
								supersededIDs = append(supersededIDs, prev.Source)
								if prev.Card != "" {
									_ = m.cli.PatchCard(ctx, prev.Card, cards.PrivateReply(prev.Name, "", prev.Reply, prev.Key, prev.Status))
								}
							}
						}
						m.data.Drafts[last.ID] = d
						saveErr := m.save()
						notify := m.autoReplyNoticeLocked()
						m.mu.Unlock()
						for _, sid := range supersededIDs {
							m.style.RecordSuperseded(sid)
						}
						if saveErr != nil {
							return saveErr
						}
						if notify {
							oneLinePrev := clipRunes(strings.ReplaceAll(strings.TrimSpace(d.Preview), "\n", " "), 80)
							notice := fmt.Sprintf("👌 已在群聊自动点 OK【%s】（%s）\n对方：%s\n如需改为人工审核，可在 Studio 切换「群纯确认」模式。", d.Name, ackReason, oneLinePrev)
							_, _ = m.cli.PrivateNotice(ctx, ownerID, "groupack-"+d.Key, notice)
						}
						return nil
					}
					groupAckFallbackNote = "群纯确认自动点 OK 失败，已转人工确认"
				case "reply":
					d := Draft{
						Key:         hex.EncodeToString(nonce),
						Name:        displayName,
						SenderID:    last.Sender.ID,
						ChatType:    chatType,
						ChatName:    chatName,
						AutoReason:  ackReason,
						Attachments: attachments,
						Chat:        chat,
						Source:      last.ID,
						Hash:        fingerprint(last),
						Preview:     preview,
						Reply:       shortReply,
						Evidence:    "群聊纯确认 · 极短礼貌直回（0 LLM 调用）：" + ackReason,
						Created:     time.Now(),
						Status:      "pending",
					}
					m.mu.Lock()
					if _, exists := m.data.Drafts[last.ID]; exists {
						m.mu.Unlock()
						return nil
					}
					var supersededIDs []string
					for id, prev := range m.data.Drafts {
						if prev.Chat == chat && prev.Status == "pending" && (prev.SenderID == "" || prev.SenderID == last.Sender.ID) {
							prev.Status = "新消息已到，草稿失效"
							m.data.Drafts[id] = prev
							supersededIDs = append(supersededIDs, prev.Source)
							if prev.Card != "" {
								_ = m.cli.PatchCard(ctx, prev.Card, cards.PrivateReply(prev.Name, "", prev.Reply, prev.Key, prev.Status))
							}
						}
					}
					sendErr := m.sendLocked(ctx, &d, "已自动直回")
					notify := d.Status == "已自动直回" && m.autoReplyNoticeLocked()
					m.mu.Unlock()
					for _, sid := range supersededIDs {
						m.style.RecordSuperseded(sid)
					}
					if sendErr != nil {
						return sendErr
					}
					if notify {
						oneLinePrev := clipRunes(strings.ReplaceAll(strings.TrimSpace(d.Preview), "\n", " "), 80)
						notice := fmt.Sprintf("🤖 已在群聊自动直回【%s】（%s）\n对方：%s\n回复：%s\n如需改为点 OK 或人工审核，可在 Studio 调整「群纯确认」模式。", d.Name, ackReason, oneLinePrev, clipRunes(d.Reply, 120))
						_, _ = m.cli.PrivateNotice(ctx, ownerID, "groupack-"+d.Key, notice)
					}
					return nil
				}
			}
		}
	}

	var draft proposal
	if simple != "" {
		draft = proposal{Reply: simple, Evidence: "独立寒暄或致谢。", AutoSafe: true, AutoWhy: "独立寒暄或致谢", ModelTier: "courtesy"}
	} else {
		draft = m.generate(ctx, history)
	}
	if draft.Evidence == "" {
		return errors.New("缺少拟稿或依据")
	}
	if groupAckFallbackNote != "" {
		draft.Evidence = strings.TrimSpace(draft.Evidence + "\n· " + groupAckFallbackNote)
	}
	nonce := make([]byte, 16)
	if _, err = rand.Read(nonce); err != nil {
		return err
	}
	d := Draft{
		Key:         hex.EncodeToString(nonce),
		Name:        displayName,
		SenderID:    last.Sender.ID,
		ChatType:    chatType,
		ChatName:    chatName,
		Attachments: attachments,
		Chat:        chat,
		Source:      last.ID,
		Hash:        fingerprint(last),
		Preview:     preview,
		Reply:       draft.Reply,
		Evidence:    draft.Evidence,
		Created:     time.Now(),
		Status:      "pending",
	}
	cardStatus := ""
	if draft.Reply == "" {
		d.Status = draft.Evidence
		cardStatus = d.Status
	}
	if simple == "" && hasModelDrafter() {
		current, e := m.cli.RecentFor(ctx, chat, chatType)
		if e != nil {
			return e
		}
		if !draftStillFresh(d, current, m.data.Owner) {
			return nil
		}
	}
	if err = m.check(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.data.Drafts[last.ID]; exists {
		return nil
	}
	if simple != "" && m.allowSimple(ctx, history, simple) {
		d.Evidence = "自动回复 · 仅独立寒暄或致谢。"
		return m.sendLocked(ctx, &d, "已自动回复")
	}
	// Smart auto-reply for low-risk P2P DMs (strictly enforced by deterministic hard red-lines).
	if m.data.AutoReply && chatType == "p2p" && draft.Reply != "" {
		recentAuto := 0
		if lastAt, ok := m.data.AutoReplyLog[chat]; ok && time.Since(lastAt) < 10*time.Minute {
			recentAuto = 1
		}
		if autoOK, blockWhy := canAutoSend(d, draft, history, m.data.AlwaysReviewSenders, recentAuto); autoOK {
			why := strings.TrimSpace(draft.AutoWhy)
			if why == "" {
				why = "低风险常规私聊"
			}
			d.AutoReason = why
			d.Evidence = strings.TrimSpace(d.Evidence + "\n· 智能直回：" + why)
			for id, prev := range m.data.Drafts {
				if prev.Chat == chat && prev.Status == "pending" {
					prev.Status = "新消息已到，草稿失效"
					m.data.Drafts[id] = prev
					if prev.Card != "" {
						_ = m.cli.PatchCard(ctx, prev.Card, cards.PrivateReply(prev.Name, "", prev.Reply, prev.Key, prev.Status))
					}
				}
			}
			if m.data.AutoReplyLog == nil {
				m.data.AutoReplyLog = map[string]time.Time{}
			}
			m.data.AutoReplyLog[chat] = time.Now()
			if err := m.sendLocked(ctx, &d, "已自动直回"); err != nil {
				return err
			}
			if d.Status == "已自动直回" && m.autoReplyNoticeLocked() {
				oneLinePrev := clipRunes(strings.ReplaceAll(strings.TrimSpace(d.Preview), "\n", " "), 80)
				notice := fmt.Sprintf("🤖 已自动直回【%s】（%s）\n对方：%s\n回复：%s\n如需补充或撤回请直接看原聊天；发 /inbox 可随时关停。", d.Name, why, oneLinePrev, clipRunes(d.Reply, 160))
				_, _ = m.cli.PrivateNotice(ctx, m.data.Owner, "autonotice-"+d.Key, notice)
			}
			return nil
		} else if blockWhy != "" {
			d.Evidence = strings.TrimSpace(d.Evidence + "\n· 转人工审核：" + blockWhy)
		}
	}
	var supersededIDs []string
	for id, prev := range m.data.Drafts {
		if prev.Chat == chat && prev.Status == "pending" {
			if chatType == "group" && prev.SenderID != "" && prev.SenderID != last.Sender.ID {
				continue // in groups, do not wipe another colleague's pending @me draft
			}
			prev.Status = "新消息已到，草稿失效"
			m.data.Drafts[id] = prev
			supersededIDs = append(supersededIDs, prev.Source)
			if prev.Card != "" {
				_ = m.alertClient(prev.AlertProfile).PatchCard(ctx, prev.Card, m.renderDraftCard(prev, prev.Status))
			}
		}
	}
	m.data.Drafts[last.ID] = d
	if err = m.save(); err != nil {
		delete(m.data.Drafts, last.ID)
		return err
	}
	for _, sid := range supersededIDs {
		m.style.RecordSuperseded(sid)
	}
	if m.isQuietNowLocked(now) && !ShouldPenetrateQuietHours(d) {
		d.QuietDeferred = true
		d.Evidence = strings.TrimSpace(d.Evidence + "\n· 免打扰时段静默暂存（未弹飞书卡片，可在 Persona 待处理查看）")
		m.data.Drafts[last.ID] = d
		return m.save()
	}
	d.Card, err = m.cli.PrivateCard(ctx, m.data.Owner, "card-"+d.Key, cards.PrivateReply(displayName, preview, d.Reply, d.Key, cardStatus, d.Evidence))
	m.data.Drafts[last.ID] = d
	if saveErr := m.save(); saveErr != nil {
		return saveErr
	}
	return err
}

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
