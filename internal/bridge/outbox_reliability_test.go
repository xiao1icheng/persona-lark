// Author: xiaolicheng
package bridge

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

type verifyingMockBot struct {
	sendCalls   int
	verifyCalls int
	sendErr     error
	remoteID    string
	verifyExist bool
	verifyScope bool
	verifyErr   error
}

func (b *verifyingMockBot) SendCard(_ context.Context, _ string, _ map[string]any) (string, error) {
	b.sendCalls++
	if b.sendErr != nil {
		return "", b.sendErr
	}
	return b.remoteID, nil
}
func (b *verifyingMockBot) ReplyCard(_ context.Context, _ string, _ map[string]any, _ bool) (string, error) {
	b.sendCalls++
	if b.sendErr != nil {
		return "", b.sendErr
	}
	return b.remoteID, nil
}
func (b *verifyingMockBot) SendText(_ context.Context, _, _ string) (string, error) {
	b.sendCalls++
	if b.sendErr != nil {
		return "", b.sendErr
	}
	return b.remoteID, nil
}
func (b *verifyingMockBot) PatchCard(_ context.Context, _ string, _ map[string]any) error {
	return b.sendErr
}
func (b *verifyingMockBot) VerifyMessage(_ context.Context, _ string) (bool, bool, error) {
	b.verifyCalls++
	return b.verifyExist, b.verifyScope, b.verifyErr
}

func TestReliableSendReadbackVerifiedAndIdempotent(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	bot := &verifyingMockBot{remoteID: "om_verified_001", verifyExist: true}
	card := map[string]any{"schema": "2.0"}

	item, err := ReliableSend(context.Background(), st, bot, "digest", "digest:morning:2026-12-21", "send_card", "chat-1", false, card, "")
	if err != nil {
		t.Fatalf("first ReliableSend failed: %v", err)
	}
	if item.State != "verified" || item.RemoteMessageID != "om_verified_001" || item.VerifiedAt == nil {
		t.Fatalf("expected verified with remote ID, got %+v", item)
	}
	if bot.sendCalls != 1 || bot.verifyCalls != 1 {
		t.Fatalf("expected 1 send + 1 verify, got send=%d verify=%d", bot.sendCalls, bot.verifyCalls)
	}

	// Second call with same IdempotencyKey MUST be an idempotent no-op.
	again, err := ReliableSend(context.Background(), st, bot, "digest", "digest:morning:2026-12-21", "send_card", "chat-1", false, card, "")
	if err != nil {
		t.Fatalf("idempotent second call failed: %v", err)
	}
	if again.ID != item.ID || bot.sendCalls != 1 {
		t.Fatalf("expected zero duplicate sends, got sendCalls=%d", bot.sendCalls)
	}
}

func TestReliableSendAmbiguousTimeoutFreezesUnknownNoDuplicate(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	bot := &verifyingMockBot{sendErr: context.DeadlineExceeded}
	card := map[string]any{"schema": "2.0"}

	item, err := ReliableSend(context.Background(), st, bot, "digest", "digest:evening:2026-12-21", "send_card", "chat-1", false, card, "")
	if !errors.Is(err, ErrDeliveryUnknown) {
		t.Fatalf("expected ErrDeliveryUnknown on timeout, got %v", err)
	}
	if item.State != "unknown" {
		t.Fatalf("expected state=unknown, got %q", item.State)
	}

	// Background worker MUST NOT retry unknown items.
	cfg := config.Default(t.TempDir())
	eng := NewEngine(cfg, st, nil, bot, bot)
	if delivered := eng.ProcessOutboxOnce(context.Background()); delivered != 0 || bot.sendCalls != 1 {
		t.Fatalf("unknown item must not be auto-retried: delivered=%d sendCalls=%d", delivered, bot.sendCalls)
	}

	// Repeat ReliableSend with same IdempotencyKey MUST stay blocked.
	if _, err := ReliableSend(context.Background(), st, bot, "digest", "digest:evening:2026-12-21", "send_card", "chat-1", false, card, ""); !errors.Is(err, ErrDeliveryUnknown) {
		t.Fatalf("expected ErrDeliveryUnknown on duplicate ReliableSend, got %v", err)
	}
	if bot.sendCalls != 1 {
		t.Fatalf("expected no duplicate send, got %d", bot.sendCalls)
	}
}

func TestReliableSendMissingScopeAndRateLimitRetry(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}

	// Case 1: Missing im:message:readonly -> marks sent with VerifyError, no duplicate retry.
	botNoScope := &verifyingMockBot{
		remoteID:    "om_noscope_002",
		verifyScope: true,
		verifyErr:   errors.New("99991672 missing scope im:message:readonly"),
	}
	it1, err := ReliableSend(context.Background(), st, botNoScope, "digest", "k-noscope", "send_card", "chat-1", false, map[string]any{"schema": "2.0"}, "")
	if err != nil {
		t.Fatalf("missing readback scope should not fail delivery: %v", err)
	}
	if it1.State != "sent" || it1.RemoteMessageID != "om_noscope_002" || it1.VerifyError == "" {
		t.Fatalf("expected sent with verify note, got %+v", it1)
	}

	// Later, owner grants scope and triggers read-only VerifyOutboxItem -> promotes to verified with ZERO resends.
	botNoScope.verifyScope = false
	botNoScope.verifyErr = nil
	botNoScope.verifyExist = true
	verified, _, vErr := VerifyOutboxItem(context.Background(), st, botNoScope, it1.ID)
	if vErr != nil || verified.State != "verified" || botNoScope.sendCalls != 1 {
		t.Fatalf("manual verify failed: state=%q sendCalls=%d err=%v", verified.State, botNoScope.sendCalls, vErr)
	}

	// Case 2: Clear 429 rate-limit -> stays pending for exponential backoff retry (not unknown).
	bot429 := &verifyingMockBot{sendErr: errors.New("lark-cli failed: HTTP 429 too many requests")}
	it2, err := ReliableSend(context.Background(), st, bot429, "command", "k-429", "send_card", "chat-1", false, map[string]any{"schema": "2.0"}, "")
	if err == nil || errors.Is(err, ErrDeliveryUnknown) {
		t.Fatalf("429 should be retryable error, got %v", err)
	}
	if it2.State != "pending" || !it2.NextRetryAt.After(time.Now().UTC().Add(-1*time.Second)) {
		t.Fatalf("expected pending retry state for 429, got %+v", it2)
	}
}
