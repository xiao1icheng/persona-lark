// Author: xiaolicheng
package bridge

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

type stubReliableBot struct {
	sendCalls    atomic.Int32
	verifyCalls  atomic.Int32
	searchCalls  atomic.Int32
	sendErr      error
	sendRemoteID string
	verifyExists bool
	verifyScope  bool
	verifyErr    error
	chatTail     []map[string]any
	chatTailErr  error
}

func (b *stubReliableBot) SendCard(ctx context.Context, chatID string, card map[string]any) (string, error) {
	b.sendCalls.Add(1)
	return b.sendRemoteID, b.sendErr
}
func (b *stubReliableBot) ReplyCard(ctx context.Context, messageID string, card map[string]any, inThread bool) (string, error) {
	b.sendCalls.Add(1)
	return b.sendRemoteID, b.sendErr
}
func (b *stubReliableBot) SendText(ctx context.Context, chatID, text string) (string, error) {
	b.sendCalls.Add(1)
	return b.sendRemoteID, b.sendErr
}
func (b *stubReliableBot) PatchCard(ctx context.Context, messageID string, card map[string]any) error {
	b.sendCalls.Add(1)
	return b.sendErr
}
func (b *stubReliableBot) VerifyMessage(ctx context.Context, messageID string) (bool, bool, error) {
	b.verifyCalls.Add(1)
	return b.verifyExists, b.verifyScope, b.verifyErr
}
func (b *stubReliableBot) ListChatMessages(ctx context.Context, chatID string, since time.Time) ([]map[string]any, error) {
	b.searchCalls.Add(1)
	return b.chatTail, b.chatTailErr
}

func TestBridgeLeaderEpochFencingBlocksZombieSend(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	base := time.Now().UTC()
	_, _, _ = st.AcquireOrRenewLease("leader-old", 10, 1*time.Second, base.Add(-10*time.Second))
	lNew, won, _ := st.AcquireOrRenewLease("leader-new", 20, 60*time.Second, base)
	if !won || lNew.Epoch != 2 {
		t.Fatalf("expected leader-new epoch 2, got %+v won=%v", lNew, won)
	}

	bot := &stubReliableBot{sendRemoteID: "om_should_not_send", verifyExists: true}
	cfg := config.Default(t.TempDir())
	engOld := NewEngine(cfg, st, nil, bot, bot)
	engOld.SetLeaderEpoch(1) // stale zombie leader!

	_, _, err = st.EnqueueOutbox(store.OutboxItem{
		ID:             "ob-zombie-1",
		IdempotencyKey: "k-zombie-1",
		Lane:           "command",
		Op:             "send_text",
		TargetID:       "oc_chat_1",
		Text:           "must not double send",
	})
	if err != nil {
		t.Fatalf("EnqueueOutbox: %v", err)
	}

	if got := engOld.ProcessOutboxOnce(context.Background()); got != 0 || bot.sendCalls.Load() != 0 {
		t.Fatalf("stale leader must send 0 messages, delivered=%d sendCalls=%d", got, bot.sendCalls.Load())
	}

	// Active leader at epoch 2 succeeds and verifies.
	engNew := NewEngine(cfg, st, nil, bot, bot)
	engNew.SetLeaderEpoch(2)
	if got := engNew.ProcessOutboxOnce(context.Background()); got != 1 || bot.sendCalls.Load() != 1 {
		t.Fatalf("active leader should deliver 1 message, delivered=%d sendCalls=%d", got, bot.sendCalls.Load())
	}
	it, _ := st.GetOutbox("ob-zombie-1")
	if it.State != "verified" || it.LeaderEpoch != 2 {
		t.Fatalf("expected verified at epoch 2, got %+v", it)
	}

	// Standby process (StandbyEpoch = -1) must be fenced even when current leader epoch is 2.
	_, _, _ = st.EnqueueOutbox(store.OutboxItem{
		ID:             "ob-standby-1",
		IdempotencyKey: "k-standby-1",
		Lane:           "command",
		Op:             "send_text",
		TargetID:       "oc_chat_1",
		Text:           "standby must not deliver",
	})
	engStandby := NewEngine(cfg, st, nil, bot, bot)
	engStandby.SetLeaderEpoch(store.StandbyEpoch)
	if got := engStandby.ProcessOutboxOnce(context.Background()); got != 0 || bot.sendCalls.Load() != 1 {
		t.Fatalf("standby engine must send 0 messages, delivered=%d sendCalls=%d", got, bot.sendCalls.Load())
	}
}

func TestBridgeWriteGateBlocksSendWhileReconcilerStillVerifiesUnknown(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// Close emergency write-gate!
	if _, err := st.SetWriteGate(false, "maintenance_freeze"); err != nil {
		t.Fatalf("SetWriteGate: %v", err)
	}
	// Item 1: pending (must NOT be sent while gate closed).
	_, _, _ = st.EnqueueOutbox(store.OutboxItem{
		ID:             "ob-pending-frozen",
		IdempotencyKey: "k-frozen",
		Lane:           "command",
		Op:             "send_text",
		TargetID:       "oc_chat_2",
		Text:           "hold while frozen",
	})
	// Item 2: unknown with RemoteMessageID (read-only reconciler MUST still verify it!).
	_, _, _ = st.EnqueueOutbox(store.OutboxItem{
		ID:             "ob-unknown-verify",
		IdempotencyKey: "k-unknown-v",
		Lane:           "command",
		Op:             "send_text",
		TargetID:       "oc_chat_2",
		Text:           "already sent before timeout",
	})
	_ = st.MarkOutboxUnknown("ob-unknown-verify", "om_already_there", "readback transient 502")
	// Re-stamp NextVerifyAt into past via RecordOutboxVerifyAttempt? Better: simulate crash reconcile sets NextVerifyAt=now.
	// Wait: MarkOutboxUnknown sets NextVerifyAt = now+5s, let's check via Claim -> ReconcileSendingOutbox or short test helper!
	// Even cleaner: use a sending item reconciled at startup which sets NextVerifyAt=now.
	_, _, _ = st.EnqueueOutbox(store.OutboxItem{
		ID:             "ob-crash-unknown",
		IdempotencyKey: "k-crash-u",
		Lane:           "command",
		Op:             "send_card",
		TargetID:       "oc_chat_2",
		Card: map[string]any{
			"header": map[string]any{
				"title": map[string]any{"content": "今日研发巡检汇总卡片"},
			},
			"body": map[string]any{
				"elements": []any{
					map[string]any{"tag": "markdown", "content": "全量任务进度正常，发现 2 条云效高优待处理缺陷"},
				},
			},
		},
	})
	// Temporarily open gate to claim sending, then close gate & reconcile crash!
	_, _ = st.SetWriteGate(true, "prep")
	_, _, _ = st.ClaimOutboxSending("ob-crash-unknown")
	_, _ = st.SetWriteGate(false, "maintenance_freeze")
	if promoted, err := st.ReconcileSendingOutbox(); err != nil || len(promoted) != 1 {
		t.Fatalf("ReconcileSendingOutbox: promoted=%d err=%v", len(promoted), err)
	}

	bot := &stubReliableBot{
		verifyExists: true,
		chatTail: []map[string]any{
			{
				"message_id": "om_tail_recovered_88",
				"deleted":    false,
				"sender":     map[string]any{"sender_type": "app"},
				"body": map[string]any{
					"content": `{"title":"今日研发巡检汇总卡片","content":"全量任务进度正常，发现 2 条云效高优待处理缺陷"}`,
				},
			},
		},
	}
	eng := NewEngine(config.Default(t.TempDir()), st, nil, bot, bot)

	// ProcessOutboxOnce must send 0 while gate is closed.
	if sent := eng.ProcessOutboxOnce(context.Background()); sent != 0 || bot.sendCalls.Load() != 0 {
		t.Fatalf("write gate closed should block sends, sent=%d sendCalls=%d", sent, bot.sendCalls.Load())
	}

	// ReconcileOutboxOnce is read-only and MUST recover ob-crash-unknown via chat-tail fingerprint matching!
	if rec := eng.ReconcileOutboxOnce(context.Background()); rec != 1 {
		t.Fatalf("expected 1 item recovered by read-only reconciler under closed gate, got %d", rec)
	}
	if bot.sendCalls.Load() != 0 {
		t.Fatalf("reconciler must NEVER send messages, got sendCalls=%d", bot.sendCalls.Load())
	}
	got, _ := st.GetOutbox("ob-crash-unknown")
	if got.State != "verified" || got.RemoteMessageID != "om_tail_recovered_88" {
		t.Fatalf("expected chat-tail recovery to verified om_tail_recovered_88, got %+v", got)
	}
	// Pending frozen item stays pending.
	frozen, _ := st.GetOutbox("ob-pending-frozen")
	if frozen.State != "pending" {
		t.Fatalf("expected frozen pending item untouched, got %+v", frozen)
	}
}

func TestReliableSendPayloadConflictAndTimeoutRecovery(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// First send times out ambiguously -> enters "unknown" with empty RemoteMessageID.
	bot := &stubReliableBot{
		sendErr: context.DeadlineExceeded,
		chatTail: []map[string]any{
			{
				"message_id": "om_timeout_actually_delivered",
				"deleted":    false,
				"sender":     map[string]any{"sender_type": "app"},
				"body":       map[string]any{"content": `{"text":"唯一幂等巡检消息-2026-12-21-alpha"}`},
			},
		},
	}
	item, err := ReliableSend(context.Background(), st, bot, "digest", "idem-timeout-1", "send_text", "oc_chat_9", false, nil, "唯一幂等巡检消息-2026-12-21-alpha")
	if !errors.Is(err, ErrDeliveryUnknown) || item.State != "unknown" {
		t.Fatalf("expected ErrDeliveryUnknown + unknown state, got state=%s err=%v", item.State, err)
	}

	// Same key with DIFFERENT payload must fail with ErrIdempotencyPayloadConflict (never resend).
	_, err = ReliableSend(context.Background(), st, bot, "digest", "idem-timeout-1", "send_text", "oc_chat_9", false, nil, "篡改后的不同内容-beta")
	if !errors.Is(err, store.ErrIdempotencyPayloadConflict) {
		t.Fatalf("expected ErrIdempotencyPayloadConflict, got %v", err)
	}
	if bot.sendCalls.Load() != 1 {
		t.Fatalf("must not resend on conflict, sendCalls=%d", bot.sendCalls.Load())
	}

	// Manual VerifyOutboxItem on missing RemoteMessageID uses chat-tail recovery -> verified!
	vItem, msg, err := VerifyOutboxItem(context.Background(), st, bot, item.ID)
	if err != nil || vItem.State != "verified" || vItem.RemoteMessageID != "om_timeout_actually_delivered" {
		t.Fatalf("expected VerifyOutboxItem chat-tail recovery, got item=%+v msg=%q err=%v", vItem, msg, err)
	}
	if bot.sendCalls.Load() != 1 {
		t.Fatalf("VerifyOutboxItem must remain strictly read-only, sendCalls=%d", bot.sendCalls.Load())
	}
}
