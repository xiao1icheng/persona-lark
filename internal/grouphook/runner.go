// Author: xiaolicheng
package grouphook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/lark"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

const (
	maxHookOutputBytes = 1 << 20
	defaultWaitDelay   = 10 * time.Second
)

// Mention describes one @-mentioned entity in an inbound group message.
type Mention struct {
	ID   string `json:"id"`
	Key  string `json:"key,omitempty"`
	Name string `json:"name,omitempty"`
}

// InboundEvent is a strictly validated group message event parsed from Lark im.message.receive_v1.
type InboundEvent struct {
	EventID       string    `json:"event_id,omitempty"`
	MessageID     string    `json:"message_id"`
	RootID        string    `json:"root_id,omitempty"`
	ReplyTo       string    `json:"reply_to,omitempty"`
	ChatID        string    `json:"chat_id"`
	ChatType      string    `json:"chat_type"`
	MsgType       string    `json:"msg_type"`
	SenderOpenID  string    `json:"sender_open_id"`
	SenderType    string    `json:"sender_type"`
	Text          string    `json:"text"`
	Mentions      []Mention `json:"mentions,omitempty"`
	HasMentionAll bool      `json:"has_mention_all,omitempty"`
	CreateTime    time.Time `json:"create_time,omitempty"`
}

// Payload is written as UTF-8 JSON to the local hook command's stdin.
type Payload struct {
	HookID       string    `json:"hook_id"`
	EventID      string    `json:"event_id,omitempty"`
	MessageID    string    `json:"message_id"`
	RootID       string    `json:"root_id,omitempty"`
	ReplyTo      string    `json:"reply_to,omitempty"`
	ChatID       string    `json:"chat_id"`
	ChatType     string    `json:"chat_type"`
	MsgType      string    `json:"msg_type"`
	SenderOpenID string    `json:"sender_open_id"`
	Text         string    `json:"text"`
	Mentions     []Mention `json:"mentions,omitempty"`
	BotProfile   string    `json:"bot_profile"`
	BotOpenID    string    `json:"bot_open_id,omitempty"`
	CreateTime   string    `json:"create_time,omitempty"`
}

// HookResult is the structured JSON response emitted by a hook command on stdout.
type HookResult struct {
	Status             string `json:"status"`
	GroupReplySent     bool   `json:"group_reply_sent"`
	GroupReplyMarkdown string `json:"group_reply_markdown,omitempty"`
	OwnerNoticeTitle   string `json:"owner_notice_title,omitempty"`
	OwnerNoticeLevel   string `json:"owner_notice_level,omitempty"`
	OwnerNoticeBody    string `json:"owner_notice_body,omitempty"`
	AuditSummary       string `json:"audit_summary,omitempty"`
}

// Messenger sends group replies and reactions under the hook's dedicated bot identity.
type Messenger interface {
	ReplyMarkdown(ctx context.Context, messageID, markdown string, inThread bool) (string, error)
	SendMarkdown(ctx context.Context, chatID, markdown string) (string, error)
	AddReaction(ctx context.Context, messageID, emojiType string) error
}

// OwnerNotifier forwards concise hook summaries or escalation notices to the owner channel.
type OwnerNotifier func(ctx context.Context, hookID, title, level, body, idempotencyKey string)

// ExecFunc executes a configured hook command with stdin payload and returns stdout, stderr, and error.
type ExecFunc func(ctx context.Context, hook config.GroupCommandHookConfig, stdinJSON []byte) ([]byte, []byte, error)

// Deps groups external dependencies for Manager.
type Deps struct {
	Store         *store.Store
	MessengerFor  func(profile string) Messenger
	NotifyOwner   OwnerNotifier
	Exec          ExecFunc
	Now           func() time.Time
	Log           func(format string, args ...any)
}

// Manager dispatches allowlisted group bot @-mentions exclusively to configured local commands,
// completely isolated from any general AI or Persona conversation execution channel.
type Manager struct {
	hooks        []config.GroupCommandHookConfig
	store        *store.Store
	messengerFor func(profile string) Messenger
	notifyOwner  OwnerNotifier
	execFn       ExecFunc
	now          func() time.Time
	logf         func(format string, args ...any)

	mu       sync.Mutex
	inFlight map[string]int
	seenMem  map[string]time.Time
	wg       sync.WaitGroup
}

// NewManager creates an isolated group command hook manager.
func NewManager(hooks []config.GroupCommandHookConfig, deps Deps) *Manager {
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	execFn := deps.Exec
	if execFn == nil {
		execFn = defaultExecHook
	}
	logFn := deps.Log
	if logFn == nil {
		logFn = func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, "[grouphook] "+format+"\n", args...)
		}
	}
	cp := make([]config.GroupCommandHookConfig, len(hooks))
	copy(cp, hooks)
	return &Manager{
		hooks:        cp,
		store:        deps.Store,
		messengerFor: deps.MessengerFor,
		notifyOwner:  deps.NotifyOwner,
		execFn:       execFn,
		now:          nowFn,
		logf:         logFn,
		inFlight:     make(map[string]int),
		seenMem:      make(map[string]time.Time),
	}
}

// Profiles returns the deduplicated bot profiles that need im.message.receive_v1 event streams.
func (m *Manager) Profiles() []string {
	seen := make(map[string]bool)
	var out []string
	for _, h := range m.hooks {
		if !h.Enabled {
			continue
		}
		p := strings.TrimSpace(h.BotProfile)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// Wait blocks until all in-flight hook executions finish or timeout elapses.
func (m *Manager) Wait(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	if timeout <= 0 {
		<-done
		return true
	}
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// ParseGroupEvent strictly parses a Lark im.message.receive_v1 payload (flat lark-cli NDJSON or
// nested V2 envelope) and accepts ONLY human-authored group messages.
func ParseGroupEvent(ev map[string]any) (InboundEvent, bool) {
	if ev == nil {
		return InboundEvent{}, false
	}
	str := func(m map[string]any, k string) string {
		if m == nil {
			return ""
		}
		s, _ := m[k].(string)
		return strings.TrimSpace(s)
	}

	var out InboundEvent
	var rawMentions []any

	// 1. Flat lark-cli event consume NDJSON format.
	if str(ev, "type") == "im.message.receive_v1" || (str(ev, "message_id") != "" && str(ev, "chat_id") != "") {
		out.EventID = str(ev, "event_id")
		out.MessageID = str(ev, "message_id")
		if out.MessageID == "" {
			out.MessageID = str(ev, "id")
		}
		out.RootID = str(ev, "root_id")
		out.ReplyTo = str(ev, "reply_to")
		out.ChatID = str(ev, "chat_id")
		out.ChatType = strings.ToLower(str(ev, "chat_type"))
		out.MsgType = strings.ToLower(str(ev, "message_type"))
		if out.MsgType == "" {
			out.MsgType = strings.ToLower(str(ev, "msg_type"))
		}
		out.SenderOpenID = str(ev, "sender_id")
		out.SenderType = strings.ToLower(str(ev, "sender_type"))
		text, _ := lark.ParseMediaRefs(out.MsgType, str(ev, "content"))
		out.Text = strings.TrimSpace(text)
		out.CreateTime = parseTimestampMS(ev["create_time"])
		if out.CreateTime.IsZero() {
			out.CreateTime = parseTimestampMS(ev["timestamp"])
		}
		if rm, ok := ev["mentions"].([]any); ok {
			rawMentions = rm
		}
	} else {
		// 2. Raw nested Lark V2 event envelope fallback.
		header, _ := ev["header"].(map[string]any)
		body, _ := ev["event"].(map[string]any)
		if body == nil {
			body = ev
		}
		msg, _ := body["message"].(map[string]any)
		sender, _ := body["sender"].(map[string]any)
		if msg == nil || sender == nil {
			return InboundEvent{}, false
		}
		senderIDs, _ := sender["sender_id"].(map[string]any)
		out.EventID = str(header, "event_id")
		out.MessageID = str(msg, "message_id")
		out.RootID = str(msg, "root_id")
		out.ReplyTo = str(msg, "parent_id")
		if out.ReplyTo == "" {
			out.ReplyTo = str(msg, "reply_to")
		}
		out.ChatID = str(msg, "chat_id")
		out.ChatType = strings.ToLower(str(msg, "chat_type"))
		out.MsgType = strings.ToLower(str(msg, "message_type"))
		if out.MsgType == "" {
			out.MsgType = strings.ToLower(str(msg, "msg_type"))
		}
		out.SenderOpenID = str(senderIDs, "open_id")
		out.SenderType = strings.ToLower(str(sender, "sender_type"))
		text, _ := lark.ParseMediaRefs(out.MsgType, str(msg, "content"))
		out.Text = strings.TrimSpace(text)
		out.CreateTime = parseTimestampMS(msg["create_time"])
		if out.CreateTime.IsZero() {
			out.CreateTime = parseTimestampMS(header["create_time"])
		}
		if rm, ok := msg["mentions"].([]any); ok {
			rawMentions = rm
		}
	}

	// Hard gates: group chat + human sender + valid identifiers.
	if out.ChatType != "group" {
		return InboundEvent{}, false
	}
	if out.SenderType != "user" {
		return InboundEvent{}, false
	}
	if out.MessageID == "" || out.ChatID == "" || out.SenderOpenID == "" {
		return InboundEvent{}, false
	}

	for _, item := range rawMentions {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		key := str(m, "key")
		name := str(m, "name")
		oid := str(m, "id")
		if oid == "" {
			if idObj, ok := m["id"].(map[string]any); ok {
				oid = str(idObj, "open_id")
			}
		}
		if strings.EqualFold(key, "@_all") || strings.EqualFold(oid, "all") {
			out.HasMentionAll = true
		}
		if oid != "" || key != "" || name != "" {
			out.Mentions = append(out.Mentions, Mention{ID: oid, Key: key, Name: name})
		}
	}
	return out, true
}

func parseTimestampMS(v any) time.Time {
	switch t := v.(type) {
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return time.Time{}
		}
		if ms, err := strconv.ParseInt(s, 10, 64); err == nil && ms > 0 {
			if ms > 1e12 {
				return time.UnixMilli(ms).UTC()
			}
			return time.Unix(ms, 0).UTC()
		}
		if parsed, err := time.Parse(time.RFC3339, s); err == nil {
			return parsed.UTC()
		}
	case float64:
		if t > 0 {
			iv := int64(t)
			if iv > 1e12 {
				return time.UnixMilli(iv).UTC()
			}
			return time.Unix(iv, 0).UTC()
		}
	case int64:
		if t > 0 {
			if t > 1e12 {
				return time.UnixMilli(t).UTC()
			}
			return time.Unix(t, 0).UTC()
		}
	}
	return time.Time{}
}

// HandleEvent validates an inbound raw event for botProfile and dispatches matching hooks asynchronously.
// Returns the number of hooks dispatched.
func (m *Manager) HandleEvent(ctx context.Context, botProfile string, rawEvent map[string]any) int {
	return m.dispatch(ctx, botProfile, rawEvent, true)
}

// HandleEventSync validates and executes matching hooks synchronously (intended for deterministic tests).
func (m *Manager) HandleEventSync(ctx context.Context, botProfile string, rawEvent map[string]any) int {
	return m.dispatch(ctx, botProfile, rawEvent, false)
}

func (m *Manager) dispatch(ctx context.Context, botProfile string, rawEvent map[string]any, async bool) int {
	ev, ok := ParseGroupEvent(rawEvent)
	if !ok {
		return 0
	}
	profile := strings.TrimSpace(botProfile)
	now := m.now()
	dispatched := 0

	for _, hook := range m.hooks {
		if !hook.Enabled || !strings.EqualFold(strings.TrimSpace(hook.BotProfile), profile) {
			continue
		}
		if !chatAllowed(hook.AllowedChatIDs, ev.ChatID) {
			continue
		}
		if !botMentionMatched(hook.BotOpenID, ev) {
			continue
		}
		if !ev.CreateTime.IsZero() && hook.SkipOlderThanS > 0 {
			age := now.Sub(ev.CreateTime)
			if age > time.Duration(hook.SkipOlderThanS)*time.Second {
				m.logf("hook=%s skipped stale message=%s age=%s", hook.ID, ev.MessageID, age.Round(time.Second))
				continue
			}
		}
		if !m.claimOnce(hook.ID, ev.MessageID, now) {
			continue
		}
		if !m.acquireSlot(hook.ID, hook.MaxConcurrent) {
			m.logf("hook=%s busy message=%s chat=%s", hook.ID, ev.MessageID, ev.ChatID)
			if hook.BusyReply != "" {
				m.sendGroupReply(ctx, hook.BotProfile, ev, hook.BusyReply)
			}
			m.audit("group_hook_busy", fmt.Sprintf("hook=%s chat=%s msg=%s 达到并发上限", hook.ID, ev.ChatID, ev.MessageID))
			continue
		}
		dispatched++
		h := hook
		if async {
			m.wg.Add(1)
			go func() {
				defer m.wg.Done()
				defer m.releaseSlot(h.ID)
				m.executeHook(ctx, h, ev)
			}()
		} else {
			func() {
				defer m.releaseSlot(h.ID)
				m.executeHook(ctx, h, ev)
			}()
		}
	}
	return dispatched
}

func chatAllowed(allowlist []string, chatID string) bool {
	if len(allowlist) == 0 {
		return false
	}
	target := strings.TrimSpace(chatID)
	for _, cid := range allowlist {
		if strings.TrimSpace(cid) == target {
			return true
		}
	}
	return false
}

func botMentionMatched(botOpenID string, ev InboundEvent) bool {
	target := strings.TrimSpace(botOpenID)
	if target == "" {
		// When BotOpenID is omitted, reject bare @all-only notifications to prevent unintended group broadcasts.
		if ev.HasMentionAll && len(ev.Mentions) == 0 {
			return false
		}
		return true
	}
	for _, m := range ev.Mentions {
		if strings.TrimSpace(m.ID) == target {
			return true
		}
	}
	return false
}

func (m *Manager) claimOnce(hookID, messageID string, now time.Time) bool {
	key := fmt.Sprintf("grouphook:%s:%s", hookID, messageID)
	m.mu.Lock()
	if _, exists := m.seenMem[key]; exists {
		m.mu.Unlock()
		return false
	}
	// Prune expired in-memory entries opportunistically so long-lived daemons stay bounded.
	if len(m.seenMem) > 2048 {
		cutoff := now.Add(-24 * time.Hour)
		for k, ts := range m.seenMem {
			if ts.Before(cutoff) {
				delete(m.seenMem, k)
			}
		}
	}
	m.seenMem[key] = now
	m.mu.Unlock()

	if m.store != nil {
		fresh, err := m.store.MarkEventOnce(key)
		if err == nil && !fresh {
			return false
		}
	}
	return true
}

func (m *Manager) acquireSlot(hookID string, maxConc int) bool {
	if maxConc <= 0 {
		maxConc = 4
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.inFlight[hookID] >= maxConc {
		return false
	}
	m.inFlight[hookID]++
	return true
}

func (m *Manager) releaseSlot(hookID string) {
	m.mu.Lock()
	if m.inFlight[hookID] > 0 {
		m.inFlight[hookID]--
	}
	m.mu.Unlock()
}

func (m *Manager) executeHook(ctx context.Context, hook config.GroupCommandHookConfig, ev InboundEvent) {
	if hook.ReactionEmoji != "" {
		if bot := m.botFor(hook.BotProfile); bot != nil {
			rCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_ = bot.AddReaction(rCtx, ev.MessageID, hook.ReactionEmoji)
			cancel()
		}
	}

	payload := Payload{
		HookID:       hook.ID,
		EventID:      ev.EventID,
		MessageID:    ev.MessageID,
		RootID:       ev.RootID,
		ReplyTo:      ev.ReplyTo,
		ChatID:       ev.ChatID,
		ChatType:     ev.ChatType,
		MsgType:      ev.MsgType,
		SenderOpenID: ev.SenderOpenID,
		Text:         ev.Text,
		Mentions:     ev.Mentions,
		BotProfile:   hook.BotProfile,
		BotOpenID:    hook.BotOpenID,
	}
	if !ev.CreateTime.IsZero() {
		payload.CreateTime = ev.CreateTime.Format(time.RFC3339)
	}
	stdinBytes, err := json.Marshal(payload)
	if err != nil {
		m.logf("hook=%s marshal payload failed: %v", hook.ID, err)
		return
	}

	timeout := time.Duration(hook.TimeoutS) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	stdout, stderr, execErr := m.execFn(runCtx, hook, stdinBytes)
	res, parsed := parseHookResult(stdout)

	if execErr != nil {
		errSummary := redact.Text(strings.TrimSpace(string(stderr)))
		if errSummary == "" {
			errSummary = redact.Text(execErr.Error())
		}
		if len(errSummary) > 300 {
			errSummary = errSummary[:300] + "…"
		}
		m.logf("hook=%s message=%s exited with error: %v (%s)", hook.ID, ev.MessageID, execErr, errSummary)
		m.audit("group_hook_error", fmt.Sprintf("hook=%s chat=%s msg=%s err=%s", hook.ID, ev.ChatID, ev.MessageID, errSummary))
		if !parsed || !res.GroupReplySent {
			replyText := strings.TrimSpace(res.GroupReplyMarkdown)
			if replyText == "" {
				if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
					replyText = "本次指令执行超时，已中止并通知管理员排查。"
				} else {
					replyText = "本次指令执行失败，已记录日志并通知管理员排查。"
				}
			}
			m.sendGroupReply(context.Background(), hook.BotProfile, ev, replyText)
		}
		if hook.NotifyOwner && m.notifyOwner != nil {
			title := strings.TrimSpace(res.OwnerNoticeTitle)
			if title == "" {
				title = fmt.Sprintf("群指令执行异常（%s）", hook.ID)
			}
			body := strings.TrimSpace(res.OwnerNoticeBody)
			if body == "" {
				body = fmt.Sprintf("群消息 `%s` 执行失败：%s", ev.MessageID, errSummary)
			}
			m.notifyOwner(context.Background(), hook.ID, title, "red", body, fmt.Sprintf("grouphook:%s:%s:err", hook.ID, ev.MessageID))
		}
		return
	}

	if parsed && !res.GroupReplySent && strings.TrimSpace(res.GroupReplyMarkdown) != "" {
		m.sendGroupReply(context.Background(), hook.BotProfile, ev, strings.TrimSpace(res.GroupReplyMarkdown))
	}

	summary := strings.TrimSpace(res.AuditSummary)
	if summary == "" {
		status := strings.TrimSpace(res.Status)
		if status == "" {
			status = "ok"
		}
		summary = fmt.Sprintf("hook=%s chat=%s msg=%s status=%s", hook.ID, ev.ChatID, ev.MessageID, status)
	}
	m.audit("group_hook", redact.Text(summary))

	if hook.NotifyOwner && m.notifyOwner != nil && strings.TrimSpace(res.OwnerNoticeBody) != "" {
		title := strings.TrimSpace(res.OwnerNoticeTitle)
		if title == "" {
			title = fmt.Sprintf("群指令回执（%s）", hook.ID)
		}
		level := strings.TrimSpace(res.OwnerNoticeLevel)
		if level == "" {
			switch strings.ToLower(strings.TrimSpace(res.Status)) {
			case "blocked_prod", "warning", "warn":
				level = "orange"
			case "error", "failed":
				level = "red"
			case "ok", "success":
				level = "green"
			default:
				level = "blue"
			}
		}
		m.notifyOwner(context.Background(), hook.ID, title, level, strings.TrimSpace(res.OwnerNoticeBody), fmt.Sprintf("grouphook:%s:%s:notice", hook.ID, ev.MessageID))
	}
}

func parseHookResult(stdout []byte) (HookResult, bool) {
	trimmed := strings.TrimSpace(string(stdout))
	if trimmed == "" {
		return HookResult{}, false
	}
	var res HookResult
	if json.Unmarshal([]byte(trimmed), &res) == nil && (res.Status != "" || res.GroupReplySent || res.GroupReplyMarkdown != "" || res.OwnerNoticeBody != "" || res.AuditSummary != "") {
		return res, true
	}
	lines := strings.Split(trimmed, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "{") || !strings.HasSuffix(line, "}") {
			continue
		}
		var cand HookResult
		if json.Unmarshal([]byte(line), &cand) == nil && (cand.Status != "" || cand.GroupReplySent || cand.GroupReplyMarkdown != "" || cand.OwnerNoticeBody != "" || cand.AuditSummary != "") {
			return cand, true
		}
	}
	return HookResult{}, false
}

func (m *Manager) botFor(profile string) Messenger {
	if m.messengerFor == nil {
		return nil
	}
	return m.messengerFor(profile)
}

func (m *Manager) sendGroupReply(ctx context.Context, profile string, ev InboundEvent, markdown string) {
	bot := m.botFor(profile)
	if bot == nil || strings.TrimSpace(markdown) == "" {
		return
	}
	rCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	if ev.MessageID != "" {
		if _, err := bot.ReplyMarkdown(rCtx, ev.MessageID, markdown, false); err == nil {
			return
		}
	}
	if ev.ChatID != "" {
		if _, err := bot.SendMarkdown(rCtx, ev.ChatID, markdown); err != nil {
			m.logf("send fallback group reply failed chat=%s err=%v", ev.ChatID, redact.Text(err.Error()))
		}
	}
}

func (m *Manager) audit(event, detail string) {
	if m.store != nil {
		_ = m.store.AddAudit(event, detail)
	}
}

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.buf.Len() < l.max {
		rem := l.max - l.buf.Len()
		if len(p) > rem {
			_, _ = l.buf.Write(p[:rem])
		} else {
			_, _ = l.buf.Write(p)
		}
	}
	return len(p), nil
}

func defaultExecHook(ctx context.Context, hook config.GroupCommandHookConfig, stdinJSON []byte) ([]byte, []byte, error) {
	// Never invoke through a shell: pass argv directly and untrusted message data via stdin JSON only.
	cmd := exec.CommandContext(ctx, hook.Command, hook.Args...)
	// Request graceful interrupt first so child hooks can run finally/worktree cleanup before WaitDelay force-kills.
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	cmd.WaitDelay = defaultWaitDelay
	if hook.WorkDir != "" {
		cmd.Dir = hook.WorkDir
	}
	if len(hook.Env) > 0 {
		env := append([]string(nil), os.Environ()...)
		for k, v := range hook.Env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}
	cmd.Stdin = bytes.NewReader(stdinJSON)
	stdout := &limitedBuffer{max: maxHookOutputBytes}
	stderr := &limitedBuffer{max: maxHookOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if err != nil {
		if stderr.buf.Len() == 0 && errors.Is(err, io.EOF) {
			return stdout.buf.Bytes(), nil, err
		}
	}
	return stdout.buf.Bytes(), stderr.buf.Bytes(), err
}
