package bridge

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/cards"
	"github.com/xiao1icheng/persona-lark-studio/internal/redact"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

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

// ProcessOutboxOnce attempts delivery of all currently due outbox entries.
func (e *Engine) ProcessOutboxOnce(ctx context.Context) int {
	due := e.store.DueOutbox(time.Now().UTC(), 20)
	delivered := 0
	for _, it := range due {
		if ctx.Err() != nil {
			break
		}
		bot := e.commandBot
		if it.Lane == "digest" {
			bot = e.digestBot
		}
		if bot == nil {
			_ = e.store.MarkOutboxFailed(it.ID, "target bot unavailable", retryBackoff(it.Attempts))
			continue
		}
		var err error
		switch it.Op {
		case "patch_card":
			err = bot.PatchCard(ctx, it.TargetID, it.Card)
		case "send_card":
			_, err = bot.SendCard(ctx, it.TargetID, it.Card)
		case "reply_card":
			_, err = bot.ReplyCard(ctx, it.TargetID, it.Card, it.InThread)
		case "send_text":
			_, err = bot.SendText(ctx, it.TargetID, it.Text)
		default:
			err = fmt.Errorf("unsupported outbox op %q", it.Op)
		}
		if err == nil {
			_ = e.store.MarkOutboxSent(it.ID)
			delivered++
			_ = e.store.AddAudit("outbox_sent", fmt.Sprintf("断线补偿发送成功（%s → %s）", it.Op, it.IdempotencyKey))
		} else {
			_ = e.store.MarkOutboxFailed(it.ID, redact.Text(err.Error()), retryBackoff(it.Attempts))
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
			if _, err := e.commandBot.ReplyCard(ctx, rec.RootMessageID, card, true); err != nil {
				_, _, _ = e.store.EnqueueOutbox(store.OutboxItem{
					ID:             "obx_" + shortHex(6),
					IdempotencyKey: idemKey + ":bottom",
					Lane:           "command",
					Op:             "reply_card",
					TargetID:       rec.RootMessageID,
					InThread:       true,
					Card:           card,
					NextRetryAt:    time.Now().UTC().Add(retryBackoff(0)),
					LastError:      redact.Text(err.Error()),
				})
			}
		}
		return
	}
	if rec.ChatID != "" {
		if _, err := e.commandBot.SendCard(ctx, rec.ChatID, card); err != nil {
			_, _, _ = e.store.EnqueueOutbox(store.OutboxItem{
				ID:             "obx_" + shortHex(6),
				IdempotencyKey: idemKey,
				Lane:           "command",
				Op:             "send_card",
				TargetID:       rec.ChatID,
				Card:           card,
				NextRetryAt:    time.Now().UTC().Add(retryBackoff(0)),
				LastError:      redact.Text(err.Error()),
			})
			_ = e.store.AddAudit("outbox_queued", fmt.Sprintf("终态发卡暂失败，已入持久化重试队列（%s）", rec.TaskID))
		}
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
