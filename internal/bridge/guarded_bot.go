// Author: xiaolicheng
package bridge

import (
	"context"

	"github.com/xiao1icheng/persona-lark/internal/store"
)

// GuardedMessenger wraps a Messenger and enforces the emergency WriteGate and Leader Epoch Fencing
// on every direct outbound write call (SendCard/ReplyCard/PatchCard/SendText), closing all bypasses.
type GuardedMessenger struct {
	inner   Messenger
	store   *store.Store
	epochFn func() int64
}

// NewGuardedMessenger wraps bot with WriteGate and StandbyEpoch checks.
// Returns nil when bot is nil so nil-bot checks in callers and tests remain intact.
func NewGuardedMessenger(bot Messenger, st *store.Store, epochFn func() int64) Messenger {
	if bot == nil {
		return nil
	}
	if gm, ok := bot.(*GuardedMessenger); ok {
		return gm
	}
	return &GuardedMessenger{
		inner:   bot,
		store:   st,
		epochFn: epochFn,
	}
}

// Unwrap returns the underlying Messenger for read-only optional interface checks
// (MessageVerifier, HistoryLister, MediaDownloader, etc.).
func (g *GuardedMessenger) Unwrap() Messenger {
	if g == nil {
		return nil
	}
	return g.inner
}

func unwrapMessenger(m Messenger) Messenger {
	if gm, ok := m.(*GuardedMessenger); ok {
		return gm.Unwrap()
	}
	return m
}

func (g *GuardedMessenger) checkWriteAllowed() error {
	if g.epochFn != nil && g.epochFn() == store.StandbyEpoch {
		return store.ErrStaleLeaderEpoch
	}
	if g.store != nil && !g.store.WriteGateStatus().Open {
		return store.ErrWriteGateClosed
	}
	return nil
}

func (g *GuardedMessenger) SendCard(ctx context.Context, chatID string, card map[string]any) (string, error) {
	if err := g.checkWriteAllowed(); err != nil {
		return "", err
	}
	return g.inner.SendCard(ctx, chatID, card)
}

func (g *GuardedMessenger) ReplyCard(ctx context.Context, messageID string, card map[string]any, inThread bool) (string, error) {
	if err := g.checkWriteAllowed(); err != nil {
		return "", err
	}
	return g.inner.ReplyCard(ctx, messageID, card, inThread)
}

func (g *GuardedMessenger) SendText(ctx context.Context, chatID, text string) (string, error) {
	if err := g.checkWriteAllowed(); err != nil {
		return "", err
	}
	return g.inner.SendText(ctx, chatID, text)
}

func (g *GuardedMessenger) PatchCard(ctx context.Context, messageID string, card map[string]any) error {
	if err := g.checkWriteAllowed(); err != nil {
		return err
	}
	return g.inner.PatchCard(ctx, messageID, card)
}
