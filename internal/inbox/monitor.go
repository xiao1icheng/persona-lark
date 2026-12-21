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
	"syscall"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/cards"
	"github.com/xiao1icheng/persona-lark-studio/internal/lark"
	"github.com/xiao1icheng/persona-lark-studio/internal/redact"
)

type Draft struct {
	Key, Chat, Source, Hash, Name, Preview, Reply, Card, Status, Evidence string
	SenderID                                                              string    `json:",omitempty"`
	ChatType                                                              string    `json:",omitempty"` // p2p | group
	Attachments                                                           []string  `json:",omitempty"`
	Created                                                               time.Time
	SnoozeUntil                                                           time.Time `json:",omitempty"`
	TaskCreated                                                           string    `json:",omitempty"`
	TierOffset                                                            int       `json:",omitempty"`
}
type state struct {
	Owner, Profile string
	Start, Cursor  time.Time
	Drafts         map[string]Draft
	GetHandled     map[string]time.Time `json:",omitempty"`
	Paused         bool                 `json:",omitempty"`
	GroupAtMe      bool                 `json:",omitempty"`
	MutedSenders   map[string]string    `json:",omitempty"`
	MutedChats     map[string]string    `json:",omitempty"`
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
		path:        filepath.Join(home, "inbox.json"),
		cli:         lark.NewCLIClient("", profile),
		deferred:    map[string]deferredChat{},
		style:       style,
		todos:       todos,
		investigate: investigateWithPersona,
		generate: func(ctx context.Context, history []lark.PrivateMessage) proposal {
			peerID := ""
			if len(history) > 0 {
				peerID = history[0].Sender.ID
			}
			return generateWithStyle(ctx, history, style.PromptContextForPeer(peerID))
		},
		redraft: func(ctx context.Context, history []lark.PrivateMessage, opts RedraftOpts) proposal {
			peerID := ""
			if len(history) > 0 {
				peerID = history[0].Sender.ID
			}
			return generateWithOpts(ctx, history, style.PromptContextForPeer(peerID), opts)
		},
	}
	owner, err := m.cli.User(ctx)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(m.path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_NB|syscall.LOCK_EX) != nil {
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
	if os.Getenv("STUDIO_INBOX_GROUP_AT_ME") == "1" {
		m.data.GroupAtMe = true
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
	interval := 30 * time.Second
	if !m.getSince.IsZero() {
		interval = 10 * time.Second
	}
	stream := lark.EventStream{Profile: m.data.Profile, EventKey: "card.action.trigger"}
	go stream.Run(ctx, func(ev map[string]any) { m.card(ctx, ev) })
	for {
		err := m.scan(ctx, time.Now().Truncate(time.Second))
		m.mu.Lock()
		m.warning = ""
		if err != nil {
			m.warning = err.Error()
			log.Print("私聊扫描未完成，稍后重试")
		}
		m.mu.Unlock()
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
	m.mu.Unlock()
	if groupAtMe {
		if gmsgs, gerr := m.cli.SearchGroupAtMe(ctx, start, now); gerr == nil {
			msgs = append(msgs, gmsgs...)
		} else {
			log.Print("群聊 @我 检索跳过（可能缺少群消息搜索权限或网络抖动）")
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
				_ = m.cli.PatchCard(ctx, d.Card, cards.PrivateReply(d.Name, "", d.Reply, d.Key, d.Status))
			}
		}
		if d.Status == "pending" && now.Sub(d.Created) > 24*time.Hour {
			d.Status = "已过期，未发送"
			m.data.Drafts[k] = d
		}
		if now.Sub(d.Created) > 25*time.Hour && (d.Status != "snoozed" || d.SnoozeUntil.IsZero() || !now.Before(d.SnoozeUntil)) {
			delete(m.data.Drafts, k)
		}
	}
	for _, msg := range msgs {
		isAllowedType := msg.Type == "p2p" || (groupAtMe && msg.Type == "group")
		if !isAllowedType || msg.Deleted || msg.Sender.Type != "user" || !strings.HasPrefix(msg.Sender.ID, "ou_") || !strings.HasPrefix(msg.ID, "om_") || !strings.HasPrefix(msg.Chat, "oc_") {
			continue
		}
		if m.isMutedLocked(msg.Chat, msg.Sender.ID) {
			continue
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
		if err := m.prepareAt(ctx, chat, msgs, now); err != nil {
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
	m.data.Cursor = now
	return m.save()
}

func (m *Monitor) prepare(ctx context.Context, chat string, msgs []lark.PrivateMessage) error {
	return m.prepareAt(ctx, chat, msgs, time.Now().Truncate(time.Second))
}

func (m *Monitor) prepareAt(ctx context.Context, chat string, msgs []lark.PrivateMessage, now time.Time) error {
	history, err := m.cli.Recent(ctx, chat)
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
					_ = m.cli.PatchCard(ctx, d.Card, cards.PrivateReply(d.Name, "", d.Reply, d.Key, d.Status))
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
	m.mu.Lock()
	groupAtMe := m.data.GroupAtMe
	muted := m.isMutedLocked(chat, last.Sender.ID)
	m.mu.Unlock()
	if muted {
		m.mu.Lock()
		delete(m.deferred, chat)
		m.mu.Unlock()
		return nil
	}
	matchIdx := -1
	var matchedMsg *lark.PrivateMessage
	for idx, cand := range history {
		if cand.Sender.ID == m.data.Owner {
			break // owner already replied newer than any older @me in this chat
		}
		for i := range msgs {
			v := &msgs[i]
			allowedType := v.Type == "p2p" || (groupAtMe && v.Type == "group")
			if idx > 0 && v.Type != "group" {
				continue // P2P always requires latest message; group @me allows newer chatter by others
			}
			if allowedType && v.Sender.Type == "user" && strings.HasPrefix(v.ID, "om_") && v.ID == cand.ID && v.Chat == chat && v.Sender.ID == cand.Sender.ID && strings.HasPrefix(v.Sender.ID, "ou_") && !v.Deleted {
				matchIdx = idx
				matchedMsg = v
				break
			}
		}
		if matchedMsg != nil {
			break
		}
	}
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
	for i, msg := range history {
		if msg.Sender.ID != last.Sender.ID && msg.Sender.ID != m.data.Owner {
			history = history[:i]
			break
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
	var draft proposal
	if simple != "" {
		draft = proposal{simple, "独立寒暄或致谢。"}
	} else {
		draft = m.generate(ctx, history)
	}
	if draft.Evidence == "" {
		return errors.New("缺少拟稿或依据")
	}
	nonce := make([]byte, 16)
	if _, err = rand.Read(nonce); err != nil {
		return err
	}
	name := last.Sender.Name
	if name == "" {
		name = "联系人 " + last.Sender.ID[max(0, len(last.Sender.ID)-5):]
	}
	displayName := name
	if chatType == "group" {
		displayName = "[群聊@我] " + name
	}
	preview := burstPreview(history)
	d := Draft{
		Key:         hex.EncodeToString(nonce),
		Name:        displayName,
		SenderID:    last.Sender.ID,
		ChatType:    chatType,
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
		current, e := m.cli.Recent(ctx, chat)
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
	var supersededIDs []string
	for id, prev := range m.data.Drafts {
		if prev.Chat == chat && prev.Status == "pending" {
			prev.Status = "新消息已到，草稿失效"
			m.data.Drafts[id] = prev
			supersededIDs = append(supersededIDs, prev.Source)
			if prev.Card != "" {
				_ = m.cli.PatchCard(ctx, prev.Card, cards.PrivateReply(prev.Name, "", prev.Reply, prev.Key, prev.Status))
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
	case "inbox_pause", "inbox_resume":
		_ = m.SetPaused(action.Action == "inbox_pause")
		s := m.StatusSummary()
		_ = m.cli.PatchCard(ctx, id, cards.InboxStatusCard(
			s.Paused, s.Pending, s.Snoozed, s.Learning.DebounceSec, s.Learning.CoalescedSaved, s.Learning.ExamplesCount, s.Learning.AdoptionRatePct,
		))
	case "complete_todo":
		if action.TodoID != "" {
			_ = m.CompleteTodo(ctx, action.TodoID, action.Source)
		}
	}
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
	mutedSenders := make(map[string]string, len(m.data.MutedSenders))
	for k, v := range m.data.MutedSenders {
		mutedSenders[k] = v
	}
	mutedChats := make(map[string]string, len(m.data.MutedChats))
	for k, v := range m.data.MutedChats {
		mutedChats[k] = v
	}
	var list []Draft
	for _, d := range m.data.Drafts {
		list = append(list, d)
	}
	warning := m.warning
	cursor := m.data.Cursor
	m.mu.Unlock()
	slices.SortFunc(list, func(a, b Draft) int { return b.Created.Compare(a.Created) })
	return map[string]any{
		"drafts":        list,
		"warning":       warning,
		"cursor":        cursor,
		"paused":        paused,
		"group_at_me":   groupAtMe,
		"muted_senders": mutedSenders,
		"muted_chats":   mutedChats,
		"peer_tones":    m.style.PeerTonesMap(),
		"todos":         m.todos.ListOpen(),
		"learning":      m.style.Summary(int(debounceWindow() / time.Second)),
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
