// Author: xiaolicheng
package bridge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/cards"
	"github.com/xiao1icheng/persona-lark-studio/internal/redact"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

// MessageVerifier is an optional Messenger capability implemented by *lark.CLIClient
// to confirm post-send delivery via Lark message readback (im:message:readonly).
type MessageVerifier interface {
	VerifyMessage(ctx context.Context, messageID string) (exists bool, scopeMissing bool, err error)
}

// ErrDeliveryUnknown indicates an ambiguous transport outcome where Lark may already have
// delivered the message; automatic retries are halted to prevent duplicates.
var ErrDeliveryUnknown = errors.New("delivery outcome unknown; halted automatic retry to avoid duplicate send")

var outboxBackoffs = []time.Duration{
	5 * time.Second,
	15 * time.Second,
	45 * time.Second,
	2 * time.Minute,
	5 * time.Minute,
}

func retryBackoff(attempts int) time.Duration {
	if attempts < 0 {
		attempts = 0
	}
	if attempts >= len(outboxBackoffs) {
		return outboxBackoffs[len(outboxBackoffs)-1]
	}
	return outboxBackoffs[attempts]
}

// isAmbiguousSendError returns true when an error could have occurred AFTER Lark already
// accepted and delivered the message (timeouts, dropped TCP/HTTP2 streams, 502/503/504).
// Clearly pre-delivery errors (429 rate-limit, connection refused, DNS errors, 4xx validation)
// return false so exponential backoff retry can proceed safely.
func isAmbiguousSendError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	low := strings.ToLower(err.Error())
	for _, pre := range []string{
		"429", "rate limit", "too many requests",
		"connection refused", "no such host", "lookup ",
		"invalid", "bad request", "400 ", "401 ", "403 ",
		"99991663", "99991672", "missing scope", "bot unavailable",
	} {
		if strings.Contains(low, pre) {
			return false
		}
	}
	for _, amb := range []string{
		"deadline exceeded", "timeout", "timed out",
		"eof", "connection reset", "broken pipe",
		"502", "503", "504", "bad gateway", "gateway timeout",
		"stream error", "http2", "unexpected end",
	} {
		if strings.Contains(low, amb) {
			return true
		}
	}
	return false
}

// StartOutboxWorker continuously retries durably persisted failed outbound cards/messages
// until delivered (surviving network drops, Lark 429s, sleep/wake, and daemon restarts).
func (e *Engine) StartOutboxWorker(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	e.ProcessOutboxOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.ProcessOutboxOnce(ctx)
		}
	}
}

func (e *Engine) botForLane(lane string) Messenger {
	if lane == "digest" {
		return e.digestBot
	}
	return e.commandBot
}

// DeliverOutboxItem executes a single durable outbox delivery through the
// pending -> sending -> verified/sent/unknown/pending state machine.
func DeliverOutboxItem(ctx context.Context, st *store.Store, bot Messenger, id string) (store.OutboxItem, bool, error) {
	claimed, ok, err := st.ClaimOutboxSending(id)
	if err != nil || !ok {
		cur, _ := st.GetOutbox(id)
		return cur, false, err
	}
	if bot == nil {
		_ = st.MarkOutboxFailed(claimed.ID, "target bot unavailable", retryBackoff(claimed.Attempts))
		cur, _ := st.GetOutbox(claimed.ID)
		return cur, false, errors.New("target bot unavailable")
	}

	var remoteID string
	var sendErr error
	switch claimed.Op {
	case "patch_card":
		sendErr = bot.PatchCard(ctx, claimed.TargetID, claimed.Card)
		if sendErr == nil {
			remoteID = claimed.TargetID
		}
	case "send_card":
		remoteID, sendErr = bot.SendCard(ctx, claimed.TargetID, claimed.Card)
	case "reply_card":
		remoteID, sendErr = bot.ReplyCard(ctx, claimed.TargetID, claimed.Card, claimed.InThread)
	case "send_text":
		remoteID, sendErr = bot.SendText(ctx, claimed.TargetID, claimed.Text)
	default:
		sendErr = fmt.Errorf("unsupported outbox op %q", claimed.Op)
	}

	if sendErr != nil {
		redactedErr := redact.Text(sendErr.Error())
		if claimed.Op != "patch_card" && isAmbiguousSendError(sendErr) {
			_ = st.MarkOutboxUnknown(claimed.ID, "", "发送结果未知（疑似超时/断连），已暂停自动重试防重发："+redactedErr)
			_ = st.AddAudit("outbox_unknown", fmt.Sprintf("外发结果未知已冻结防重发（%s → %s）：%s", claimed.Op, claimed.IdempotencyKey, redactedErr))
			cur, _ := st.GetOutbox(claimed.ID)
			return cur, false, fmt.Errorf("%w: %s", ErrDeliveryUnknown, redactedErr)
		}
		_ = st.MarkOutboxFailed(claimed.ID, redactedErr, retryBackoff(claimed.Attempts))
		cur, _ := st.GetOutbox(claimed.ID)
		return cur, false, sendErr
	}

	// Delivery returned success; run post-send readback verification if supported.
	if remoteID != "" {
		if verifier, ok := bot.(MessageVerifier); ok {
			vctx, cancel := context.WithTimeout(ctx, 12*time.Second)
			exists, scopeMissing, verr := verifier.VerifyMessage(vctx, remoteID)
			cancel()
			switch {
			case verr == nil && exists:
				_ = st.MarkOutboxVerified(claimed.ID, remoteID)
				_ = st.AddAudit("message_sent_verified", fmt.Sprintf("外发并回读核验通过（%s · msg=%s · key=%s）", claimed.Op, remoteID, claimed.IdempotencyKey))
				cur, _ := st.GetOutbox(claimed.ID)
				return cur, true, nil
			case scopeMissing:
				_ = st.MarkOutboxSentWithID(claimed.ID, remoteID, "missing_readback_scope: 未开通 im:message:readonly，无法回读核验")
				_ = st.AddAudit("outbox_sent", fmt.Sprintf("已发送但缺回读权限（%s · msg=%s · key=%s）", claimed.Op, remoteID, claimed.IdempotencyKey))
				cur, _ := st.GetOutbox(claimed.ID)
				return cur, true, nil
			case verr == nil && !exists:
				_ = st.MarkOutboxUnknown(claimed.ID, remoteID, "发后回读未查到该消息 ID，已标为 unknown 待人工复核")
				_ = st.AddAudit("outbox_unknown", fmt.Sprintf("发后回读未见远端消息（msg=%s · key=%s）", remoteID, claimed.IdempotencyKey))
				cur, _ := st.GetOutbox(claimed.ID)
				return cur, false, ErrDeliveryUnknown
			default:
				_ = st.MarkOutboxUnknown(claimed.ID, remoteID, "发后回读失败（消息已拿到远端 ID，暂停重发）："+redact.Text(verr.Error()))
				_ = st.AddAudit("outbox_unknown", fmt.Sprintf("发后回读异常已保留 msg=%s（%s）", remoteID, claimed.IdempotencyKey))
				cur, _ := st.GetOutbox(claimed.ID)
				return cur, false, nil
			}
		}
	}

	if remoteID == "" && claimed.Op != "patch_card" {
		if _, supportsVerify := bot.(MessageVerifier); supportsVerify {
			_ = st.MarkOutboxSentWithID(claimed.ID, "", "missing_remote_message_id: 发送返回成功但未返回 message_id，无法自动回读")
			_ = st.AddAudit("outbox_sent", fmt.Sprintf("已发送但未返回 message_id（%s → %s）", claimed.Op, claimed.IdempotencyKey))
			cur, _ := st.GetOutbox(claimed.ID)
			return cur, true, nil
		}
	}

	_ = st.MarkOutboxSentWithID(claimed.ID, remoteID, "")
	_ = st.AddAudit("outbox_sent", fmt.Sprintf("外发成功（%s → %s）", claimed.Op, claimed.IdempotencyKey))
	cur, _ := st.GetOutbox(claimed.ID)
	return cur, true, nil
}

// VerifyOutboxItem performs a read-only remote verification on an outbox entry that already has a RemoteMessageID.
// Never sends or duplicates a message.
func VerifyOutboxItem(ctx context.Context, st *store.Store, bot Messenger, id string) (store.OutboxItem, string, error) {
	it, ok := st.GetOutbox(id)
	if !ok {
		return store.OutboxItem{}, "", errors.New("未找到该 Outbox 条目")
	}
	if it.State == "verified" {
		return it, "该条目此前已通过回读核验", nil
	}
	if strings.TrimSpace(it.RemoteMessageID) == "" {
		return it, "该条目未记录远端 message_id，无法自动回读；请在飞书会话确认是否已收到后再决定强制重发或标记已送达", nil
	}
	verifier, ok := bot.(MessageVerifier)
	if !ok || bot == nil {
		return it, "当前通道不支持自动回读核验", errors.New("verifier unavailable")
	}
	exists, scopeMissing, err := verifier.VerifyMessage(ctx, it.RemoteMessageID)
	switch {
	case err == nil && exists:
		_ = st.MarkOutboxVerified(it.ID, it.RemoteMessageID)
		_ = st.AddAudit("message_sent_verified", fmt.Sprintf("手动回读核验通过（msg=%s · key=%s）", it.RemoteMessageID, it.IdempotencyKey))
		cur, _ := st.GetOutbox(it.ID)
		return cur, "回读核验通过：飞书远端确认存在该消息，已更新为 verified", nil
	case scopeMissing:
		_ = st.MarkOutboxSentWithID(it.ID, it.RemoteMessageID, "missing_readback_scope: 未开通 im:message:readonly")
		cur, _ := st.GetOutbox(it.ID)
		return cur, "机器人未开通 im:message:readonly，无法回读核验", err
	case err == nil && !exists:
		cur, _ := st.GetOutbox(it.ID)
		return cur, "飞书远端未查到该消息（可能未送达或已撤回），可安全点“强制重发”", nil
	default:
		cur, _ := st.GetOutbox(it.ID)
		return cur, "回读查询暂时失败：" + redact.Text(err.Error()), err
	}
}

// ReliableSend enqueues an outbound delivery by IdempotencyKey and immediately attempts verified delivery.
// If the same IdempotencyKey was already sent/verified, it returns the existing record without duplicating.
// If it is in "unknown" state, it refuses to duplicate and returns ErrDeliveryUnknown.
func ReliableSend(ctx context.Context, st *store.Store, bot Messenger, lane, idemKey, op, targetID string, inThread bool, card map[string]any, text string) (store.OutboxItem, error) {
	if idemKey != "" {
		if ex, ok := st.FindOutboxByKey(idemKey); ok {
			switch ex.State {
			case "verified", "sent":
				return ex, nil
			case "unknown", "sending":
				return ex, ErrDeliveryUnknown
			case "pending":
				out, _, err := DeliverOutboxItem(ctx, st, bot, ex.ID)
				return out, err
			}
		}
	}
	item, created, err := st.EnqueueOutbox(store.OutboxItem{
		ID:             "obx_" + shortHex(6),
		IdempotencyKey: idemKey,
		Lane:           lane,
		Op:             op,
		TargetID:       targetID,
		InThread:       inThread,
		Card:           card,
		Text:           text,
		NextRetryAt:    time.Now().UTC(),
	})
	if err != nil {
		return store.OutboxItem{}, err
	}
	if !created {
		switch item.State {
		case "verified", "sent":
			return item, nil
		case "unknown", "sending":
			return item, ErrDeliveryUnknown
		}
	}
	out, _, err := DeliverOutboxItem(ctx, st, bot, item.ID)
	return out, err
}

// ProcessOutboxOnce attempts delivery of all currently due pending outbox entries.
// Entries in "unknown" state are intentionally skipped to prevent duplicate sends.
func (e *Engine) ProcessOutboxOnce(ctx context.Context) int {
	due := e.store.DueOutbox(time.Now().UTC(), 20)
	delivered := 0
	for _, it := range due {
		if ctx.Err() != nil {
			break
		}
		_, ok, _ := DeliverOutboxItem(ctx, e.store, e.botForLane(it.Lane), it.ID)
		if ok {
			delivered++
		}
	}
	return delivered
}

// deliverFinalCard sends or patches a terminal task card, falling back to durable outbox persistence on transient failure.
func (e *Engine) deliverFinalCard(ctx context.Context, rec store.TaskRecord, body string) {
	e.deliverFinalCardWithNotify(ctx, rec, body, false)
}

// deliverFinalCardWithNotify updates the top progress card and, when notifyBottom is true
// (e.g. after intermediate approval cards pushed the progress card off-screen), also posts a fresh
// completion reply card at the bottom of the thread so mobile Lark notifies the owner immediately.
func (e *Engine) deliverFinalCardWithNotify(ctx context.Context, rec store.TaskRecord, body string, notifyBottom bool) {
	if e.commandBot == nil {
		return
	}
	card := cards.ProgressCard(rec.Title, rec.Status, "", body, rec.TaskID, time.Since(rec.CreatedAt))
	idemKey := fmt.Sprintf("final:%s:%s", rec.TaskID, rec.Status)
	if rec.ProgressCardID != "" {
		if err := e.commandBot.PatchCard(ctx, rec.ProgressCardID, card); err != nil {
			_, _, _ = e.store.EnqueueOutbox(store.OutboxItem{
				ID:             "obx_" + shortHex(6),
				IdempotencyKey: idemKey,
				Lane:           "command",
				Op:             "patch_card",
				TargetID:       rec.ProgressCardID,
				Card:           card,
				NextRetryAt:    time.Now().UTC().Add(retryBackoff(0)),
				LastError:      redact.Text(err.Error()),
			})
			_ = e.store.AddAudit("outbox_queued", fmt.Sprintf("终态刷卡暂失败，已入持久化重试队列（%s）", rec.TaskID))
		}
		if notifyBottom && rec.RootMessageID != "" {
			_, _ = ReliableSend(ctx, e.store, e.commandBot, "command", idemKey+":bottom", "reply_card", rec.RootMessageID, true, card, "")
		}
		return
	}
	if rec.ChatID != "" {
		_, _ = ReliableSend(ctx, e.store, e.commandBot, "command", idemKey, "send_card", rec.ChatID, false, card, "")
	}
}

// newProgressStreamer returns a per-task coalesced Card 2.0 updater backed by cards.DeltaCoalescer
// (flushes first chunk immediately, then batches rapid bursts by 512 runes / 300ms under 28 KB cap).
func (e *Engine) newProgressStreamer(ctx context.Context, rec *store.TaskRecord) (*cards.DeltaCoalescer, func(current string)) {
	var curStep string
	var acc strings.Builder
	coalescer := cards.NewDeltaCoalescer(func(chunk string) error {
		if e.commandBot == nil || rec.ProgressCardID == "" {
			return nil
		}
		if chunk != "" {
			if acc.Len() > 0 && !strings.HasSuffix(acc.String(), "\n") {
				acc.WriteString("\n\n")
			}
			acc.WriteString(chunk)
		}
		c := cards.ProgressCard(rec.Title, rec.Status, curStep, acc.String(), rec.TaskID, time.Since(rec.CreatedAt))
		return e.commandBot.PatchCard(ctx, rec.ProgressCardID, c)
	}, 512, 300*time.Millisecond)

	setStep := func(step string) {
		curStep = strings.TrimSpace(step)
		if e.commandBot == nil || rec.ProgressCardID == "" || curStep == "" {
			return
		}
		c := cards.ProgressCard(rec.Title, rec.Status, curStep, acc.String(), rec.TaskID, time.Since(rec.CreatedAt))
		_ = e.commandBot.PatchCard(ctx, rec.ProgressCardID, c)
	}
	return coalescer, setStep
}
