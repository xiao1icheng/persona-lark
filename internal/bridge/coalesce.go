// Author: xiaolicheng
package bridge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/lark"
)

const (
	defaultCoalesceMaxMultiplier = 3
	maxMessagesPerCoalesceBatch  = 10
)

type coalesceBucket struct {
	id             string
	chatID         string
	senderID       string
	explicitRootID string // non-empty when messages explicitly belong to an existing thread
	msgs           []InboundMessage
	firstAt        time.Time
	maxDeadline    time.Time
	timer          *time.Timer
}

// InboundCoalescer buffers consecutive Lark messages from the owner over a short debounce window
// so "forward + follow-up comment" or rapid multi-message instructions are merged into one Persona
// turn instead of launching the first message blind without the owner's follow-up context.
type InboundCoalescer struct {
	eng            *Engine
	debounceWindow time.Duration
	maxWindow      time.Duration
	flushTimeout   time.Duration
	onDispatched   func(taskID string, msgs []InboundMessage, err error)

	mu            sync.Mutex
	closed        bool
	seq           uint64
	buckets       map[string]*coalesceBucket
	msgToBucket   map[string]string
	pendingMsgIDs map[string]bool
	pendingEvIDs  map[string]bool
	flushWG       sync.WaitGroup
}

// NewInboundCoalescer creates a short-window coalescer wrapping eng.
// A debounceWindow <= 0 disables buffering and dispatches immediately.
func NewInboundCoalescer(eng *Engine, debounceWindow time.Duration, onDispatched func(taskID string, msgs []InboundMessage, err error)) *InboundCoalescer {
	maxWin := debounceWindow * defaultCoalesceMaxMultiplier
	if debounceWindow > 0 && maxWin < 12*time.Second {
		if debounceWindow >= time.Second {
			maxWin = 12 * time.Second
		}
	}
	if maxWin > 15*time.Second {
		maxWin = 15 * time.Second
	}
	return &InboundCoalescer{
		eng:            eng,
		debounceWindow: debounceWindow,
		maxWindow:      maxWin,
		flushTimeout:   90 * time.Second,
		onDispatched:   onDispatched,
		buckets:        map[string]*coalesceBucket{},
		msgToBucket:    map[string]string{},
		pendingMsgIDs:  map[string]bool{},
		pendingEvIDs:   map[string]bool{},
	}
}

// IsPending reports whether msgID is currently buffered or actively flushing in this coalescer.
func (c *InboundCoalescer) IsPending(msgID string) bool {
	if c == nil || msgID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pendingMsgIDs[msgID]
}

// Submit accepts a live inbound Lark message without blocking the WebSocket event reader.
// Shortcut commands, approval replies, and zero-debounce mode execute immediately; normal messages
// are buffered briefly so consecutive bursts merge into a single unified task.
func (c *InboundCoalescer) Submit(ctx context.Context, msg InboundMessage) (immediateTaskID string, buffered bool, err error) {
	if c == nil || c.eng == nil {
		return "", false, errors.New("coalescer engine is nil")
	}
	msg.Text = lark.StripSimpleHTMLParagraphs(msg.Text)

	// Fast fail-closed gates before buffering so unauthorized/team-feed/empty events never enter the buffer.
	if c.eng.cfg.IsTeamFeedChat(msg.ChatID) {
		_ = c.eng.store.AddAudit("team_feed_gate", "拦截通气群入站消息（只读播报板严禁触发本机执行）")
		return "", false, nil
	}
	if !c.eng.isAuthorizedOwner(msg.SenderOpenID, msg.SenderUnionID) {
		_ = c.eng.store.AddAudit("auth_deny", "拦截未授权发送者的消息")
		return "", false, errors.New("unauthorized sender")
	}
	if msg.ChatType == "group" {
		if !c.eng.cfg.AllowGroupAt {
			_ = c.eng.store.AddAudit("group_gate", "群聊 @机器人 指令默认关闭（灰度开关未开启）")
			return "", false, nil
		}
		if len(c.eng.cfg.AllowedGroupIDs) > 0 {
			allowed := false
			for _, gid := range c.eng.cfg.AllowedGroupIDs {
				if strings.TrimSpace(gid) == strings.TrimSpace(msg.ChatID) {
					allowed = true
					break
				}
			}
			if !allowed {
				return "", false, nil
			}
		}
		if strings.TrimSpace(c.eng.cfg.CommandBot.BotOpenID) == "" {
			return "", false, nil
		}
		mentioned := false
		for _, id := range msg.MentionBotIDs {
			if id == c.eng.cfg.CommandBot.BotOpenID {
				mentioned = true
				break
			}
		}
		if !mentioned {
			return "", false, nil
		}
	}
	if msg.Text == "" && len(msg.Media) == 0 && msg.ReplyToMessageID == "" {
		return "", false, nil
	}
	if c.eng.draining.Load() {
		tid, err := c.eng.HandleMessage(ctx, msg)
		return tid, false, err
	}

	// Read-only dedup against persisted SeenEvents + in-memory pending IDs.
	if msg.MessageID != "" && c.eng.store.HasSeenEvent("mid:"+msg.MessageID) {
		return "", false, nil
	}
	if msg.EventID != "" && c.eng.store.HasSeenEvent("msg:"+msg.EventID) {
		return "", false, nil
	}

	// Bypass debounce when disabled, when answering a live pending question, or for instant inline shortcuts.
	if c.debounceWindow <= 0 {
		tid, err := c.eng.HandleMessage(ctx, msg)
		return tid, false, err
	}
	if isInlineCommandText(msg.Text) {
		if isChatStateMutatorCommand(msg.Text) {
			c.flushChatSync(ctx, msg.ChatID)
		}
		tid, err := c.eng.HandleMessage(ctx, msg)
		return tid, false, err
	}
	if msg.RootMessageID != "" || msg.ReplyToMessageID != "" {
		lookupRoot := msg.RootMessageID
		if lookupRoot == "" {
			lookupRoot = msg.ReplyToMessageID
		}
		if ex, ok := c.eng.store.FindTaskByMessageOrCard(lookupRoot, msg.ReplyToMessageID); ok && c.eng.hasPendingQuestionForTask(ex.TaskID) {
			tid, err := c.eng.HandleMessage(ctx, msg)
			return tid, false, err
		}
	}

	// Atomically check in-memory dedup and attach to an existing or fresh bucket.
	var toFlushFirst *coalesceBucket
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		tid, err := c.eng.HandleMessage(ctx, msg)
		return tid, false, err
	}
	if (msg.MessageID != "" && c.pendingMsgIDs[msg.MessageID]) || (msg.EventID != "" && c.pendingEvIDs[msg.EventID]) {
		c.mu.Unlock()
		return "", false, nil
	}

	// Send non-blocking OK reaction right away so the owner sees instant acknowledgment during debounce.
	if msg.MessageID != "" && !msg.ReactionSent {
		msg.ReactionSent = true
		c.eng.sendReactionReceipt(msg.MessageID)
	}

	target := c.findTargetBucketLocked(msg)
	if target != nil {
		if len(target.msgs) >= maxMessagesPerCoalesceBatch || c.hasConflictingDirective(target, msg) {
			toFlushFirst = c.detachBucketForDispatchLocked(target.id)
			target = nil
		}
	}

	now := time.Now()
	if target == nil {
		c.seq++
		bid := fmt.Sprintf("cb_%d", c.seq)
		expRoot := msg.RootMessageID
		if expRoot == "" && msg.ReplyToMessageID != "" {
			// Replying to an older (non-buffered) message keeps its own thread bucket.
			expRoot = msg.ReplyToMessageID
		}
		target = &coalesceBucket{
			id:             bid,
			chatID:         msg.ChatID,
			senderID:       msg.SenderOpenID,
			explicitRootID: expRoot,
			firstAt:        now,
			maxDeadline:    now.Add(c.maxWindow),
		}
		c.buckets[bid] = target
	}

	target.msgs = append(target.msgs, msg)
	if msg.MessageID != "" {
		c.pendingMsgIDs[msg.MessageID] = true
		c.msgToBucket[msg.MessageID] = target.id
	}
	if msg.EventID != "" {
		c.pendingEvIDs[msg.EventID] = true
	}
	if msg.RootMessageID != "" && c.msgToBucket[msg.RootMessageID] == "" {
		c.msgToBucket[msg.RootMessageID] = target.id
	}

	if target.timer != nil {
		target.timer.Stop()
	}
	delay := c.debounceWindow
	if rem := target.maxDeadline.Sub(now); rem < delay {
		delay = rem
	}
	bid := target.id
	if delay <= 0 {
		detached := c.detachBucketForDispatchLocked(bid)
		c.mu.Unlock()
		if toFlushFirst != nil {
			c.runPreCountedBucketAsync(toFlushFirst)
		}
		if detached != nil {
			c.runPreCountedBucketAsync(detached)
		}
		return "", true, nil
	}
	target.timer = time.AfterFunc(delay, func() {
		c.flushBucketByID(bid)
	})
	c.mu.Unlock()

	if toFlushFirst != nil {
		c.runPreCountedBucketAsync(toFlushFirst)
	}
	return "", true, nil
}

// FlushAll stops all pending debounce timers and synchronously flushes every buffered batch
// into Engine.HandleMessageBatch before graceful shutdown/drain begins.
func (c *InboundCoalescer) FlushAll(ctx context.Context) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.closed = true
	var toFlush []*coalesceBucket
	for id := range c.buckets {
		if b := c.detachBucketForDispatchLocked(id); b != nil {
			toFlush = append(toFlush, b)
		}
	}
	c.mu.Unlock()

	for _, b := range toFlush {
		c.runPreCountedBucketSync(ctx, b)
	}
	c.flushWG.Wait()
}

func (c *InboundCoalescer) flushChatSync(ctx context.Context, chatID string) {
	c.mu.Lock()
	var toFlush []*coalesceBucket
	for id, b := range c.buckets {
		if b.chatID == chatID {
			if det := c.detachBucketForDispatchLocked(id); det != nil {
				toFlush = append(toFlush, det)
			}
		}
	}
	c.mu.Unlock()
	for _, b := range toFlush {
		c.runPreCountedBucketSync(ctx, b)
	}
}

func (c *InboundCoalescer) findTargetBucketLocked(msg InboundMessage) *coalesceBucket {
	// 1. Direct reply to or same root as a message already buffered in this window.
	if msg.ReplyToMessageID != "" {
		if bid, ok := c.msgToBucket[msg.ReplyToMessageID]; ok {
			if b := c.buckets[bid]; b != nil && b.chatID == msg.ChatID && b.senderID == msg.SenderOpenID {
				return b
			}
		}
	}
	if msg.RootMessageID != "" {
		if bid, ok := c.msgToBucket[msg.RootMessageID]; ok {
			if b := c.buckets[bid]; b != nil && b.chatID == msg.ChatID && b.senderID == msg.SenderOpenID {
				return b
			}
		}
		for _, b := range c.buckets {
			if b.chatID == msg.ChatID && b.senderID == msg.SenderOpenID && b.explicitRootID == msg.RootMessageID {
				return b
			}
		}
		return nil
	}
	// 2. Reply to an older message outside this window stays isolated from top-level bursts.
	if msg.ReplyToMessageID != "" {
		for _, b := range c.buckets {
			if b.chatID == msg.ChatID && b.senderID == msg.SenderOpenID && b.explicitRootID == msg.ReplyToMessageID {
				return b
			}
		}
		return nil
	}
	// 3. Consecutive top-level messages in the same chat by the same owner merge into the active top-level bucket.
	var newest *coalesceBucket
	for _, b := range c.buckets {
		if b.chatID == msg.ChatID && b.senderID == msg.SenderOpenID && b.explicitRootID == "" {
			if newest == nil || b.firstAt.After(newest.firstAt) {
				newest = b
			}
		}
	}
	return newest
}

func (c *InboundCoalescer) hasConflictingDirective(b *coalesceBucket, next InboundMessage) bool {
	if b == nil || len(b.msgs) == 0 {
		return false
	}
	// Never split an explicit reply to a message in this bucket.
	if next.ReplyToMessageID != "" {
		for _, m := range b.msgs {
			if m.MessageID != "" && m.MessageID == next.ReplyToMessageID {
				return false
			}
		}
	}
	nextRole, nextWS := c.extractExplicitPrefix(next.Text)
	if nextRole == "" && nextWS == "" {
		return false
	}
	for _, m := range b.msgs {
		prevRole, prevWS := c.extractExplicitPrefix(m.Text)
		if prevRole != "" && nextRole != "" && prevRole != nextRole {
			return true
		}
		if prevWS != "" && nextWS != "" && prevWS != nextWS {
			return true
		}
	}
	return false
}

func (c *InboundCoalescer) extractExplicitPrefix(text string) (roleHandle, wsAlias string) {
	rest := strings.TrimSpace(text)
	var workspaces map[string]string
	if c != nil && c.eng != nil {
		if spec, after, ok := c.eng.parseRoleCommand(rest); ok {
			roleHandle = spec.handle
			rest = strings.TrimSpace(after)
		}
		if cfg := c.eng.liveConfig(); cfg != nil {
			workspaces = cfg.Workspaces
		}
	} else if spec, after, ok := parseRoleCommand(rest); ok {
		roleHandle = spec.handle
		rest = strings.TrimSpace(after)
	}
	fields := strings.Fields(rest)
	if len(fields) >= 2 && strings.HasPrefix(fields[0], "@") {
		alias := strings.TrimPrefix(fields[0], "@")
		if mapped, ok := workspaces[alias]; ok && mapped != "" {
			wsAlias = alias
		}
	}
	return roleHandle, wsAlias
}

func (c *InboundCoalescer) detachBucketLocked(bucketID string) *coalesceBucket {
	b, ok := c.buckets[bucketID]
	if !ok {
		return nil
	}
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	delete(c.buckets, bucketID)
	for k, v := range c.msgToBucket {
		if v == bucketID {
			delete(c.msgToBucket, k)
		}
	}
	return b
}

// detachBucketForDispatchLocked removes a bucket and increments flushWG under c.mu so
// FlushAll's c.flushWG.Wait() can never race ahead of a timer-triggered flush.
func (c *InboundCoalescer) detachBucketForDispatchLocked(bucketID string) *coalesceBucket {
	b := c.detachBucketLocked(bucketID)
	if b != nil {
		c.flushWG.Add(1)
	}
	return b
}

func (c *InboundCoalescer) flushBucketByID(bucketID string) {
	c.mu.Lock()
	b := c.detachBucketForDispatchLocked(bucketID)
	c.mu.Unlock()
	if b == nil {
		return
	}
	c.runPreCountedBucketSync(context.Background(), b)
}

func (c *InboundCoalescer) runPreCountedBucketAsync(b *coalesceBucket) {
	if b == nil {
		return
	}
	go func() {
		defer c.flushWG.Done()
		c.dispatchBucketLockedCleanup(context.Background(), b)
	}()
}

func (c *InboundCoalescer) runPreCountedBucketSync(ctx context.Context, b *coalesceBucket) {
	if b == nil {
		return
	}
	defer c.flushWG.Done()
	c.dispatchBucketLockedCleanup(ctx, b)
}

func (c *InboundCoalescer) dispatchBucketLockedCleanup(ctx context.Context, b *coalesceBucket) {
	defer func() {
		c.mu.Lock()
		for _, m := range b.msgs {
			if m.MessageID != "" {
				delete(c.pendingMsgIDs, m.MessageID)
			}
			if m.EventID != "" {
				delete(c.pendingEvIDs, m.EventID)
			}
		}
		c.mu.Unlock()
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	fctx, cancel := context.WithTimeout(ctx, c.flushTimeout)
	defer cancel()
	tid, err := c.eng.HandleMessageBatch(fctx, b.msgs)
	if c.onDispatched != nil {
		c.onDispatched(tid, b.msgs, err)
	}
}

func isInlineCommandText(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return false
	}
	switch {
	case lower == "状态" || lower == "/status",
		lower == "/steer" || strings.HasPrefix(lower, "/steer ") || lower == "/纠偏" || strings.HasPrefix(lower, "/纠偏 ") || lower == "/改向" || strings.HasPrefix(lower, "/改向 "),
		lower == "/queue" || strings.HasPrefix(lower, "/queue ") || lower == "队列" || lower == "看板" || lower == "/backlog" || strings.HasPrefix(lower, "/backlog "),
		lower == "/progress" || lower == "进度" || lower == "任务进度" || lower == "/workers",
		lower == "/new" || lower == "新会话",
		lower == "/cwd" || strings.HasPrefix(lower, "/cwd "),
		lower == "/history" || strings.HasPrefix(lower, "/history ") || lower == "历史",
		lower == "/help" || lower == "帮助" || lower == "指令",
		lower == "/todo" || lower == "待办" || lower == "/todos",
		lower == "/inbox" || strings.HasPrefix(lower, "/inbox "),
		lower == "/triage" || lower == "未读分拣" || lower == "群消息汇总",
		lower == "/kb" || strings.HasPrefix(lower, "/kb "),
		lower == "/team" || strings.HasPrefix(lower, "/team ") || lower == "/feed" || strings.HasPrefix(lower, "/feed "),
		lower == "/conflicts" || strings.HasPrefix(lower, "/conflicts ") || lower == "/conflict" || strings.HasPrefix(lower, "/conflict "):
		return true
	}
	return false
}

func isChatStateMutatorCommand(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	return lower == "/new" || lower == "新会话" || lower == "/cwd" || strings.HasPrefix(lower, "/cwd ")
}
