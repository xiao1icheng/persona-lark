// Author: xiaolicheng
package channel

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Messenger is the canonical outbound transport contract implemented by any chat channel adapter
// (Lark/Feishu today; Slack, WeCom, DingTalk, Telegram in the future).
type Messenger interface {
	SendCard(ctx context.Context, chatID string, card map[string]any) (string, error)
	ReplyCard(ctx context.Context, messageID string, card map[string]any, inThread bool) (string, error)
	SendText(ctx context.Context, chatID, text string) (string, error)
	PatchCard(ctx context.Context, messageID string, card map[string]any) error
}

// ReactionWriter is an optional channel capability for lightweight message receipt reactions.
type ReactionWriter interface {
	AddReaction(ctx context.Context, messageID, emojiType string) error
}

// MessageVerifier is an optional read-only capability to confirm remote delivery after ambiguous timeouts.
type MessageVerifier interface {
	VerifyMessage(ctx context.Context, messageID string) (exists bool, scopeMissing bool, err error)
}

// HistoryReader is an optional capability for bounded offline catch-up sweeps.
type HistoryReader interface {
	ListChatMessages(ctx context.Context, chatID string, since time.Time) ([]map[string]any, error)
}

// Capabilities declares what transport features a registered channel adapter supports.
type Capabilities struct {
	InteractiveCards bool `json:"interactive_cards"`
	InPlaceCardPatch bool `json:"in_place_card_patch"`
	ThreadReplies    bool `json:"thread_replies"`
	Reactions        bool `json:"reactions"`
	ReadbackVerify   bool `json:"readback_verify"`
	HistoryCatchup   bool `json:"history_catchup"`
}

// Adapter bundles a channel's identity, declared capabilities, and outbound Messenger.
type Adapter interface {
	Name() string
	Capabilities() Capabilities
	Messenger() Messenger
}

// Registry stores named channel adapters for multi-channel routing without hardcoding Lark prefixes.
type Registry struct {
	mu       sync.RWMutex
	adapters map[string]Adapter
}

// NewRegistry constructs an empty channel adapter registry.
func NewRegistry() *Registry {
	return &Registry{adapters: map[string]Adapter{}}
}

// Register binds an adapter under its normalized lowercase name (e.g. "lark", "slack", "wecom").
func (r *Registry) Register(a Adapter) error {
	if a == nil {
		return fmt.Errorf("channel adapter is nil")
	}
	name := strings.ToLower(strings.TrimSpace(a.Name()))
	if name == "" {
		return fmt.Errorf("channel adapter name is empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.adapters == nil {
		r.adapters = map[string]Adapter{}
	}
	r.adapters[name] = a
	return nil
}

// Get retrieves a registered adapter by name.
func (r *Registry) Get(name string) (Adapter, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.adapters[key]
	return a, ok
}

// Names returns all registered channel names sorted alphabetically.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.adapters))
	for k := range r.adapters {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
