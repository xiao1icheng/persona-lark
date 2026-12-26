// Author: xiaolicheng
package lark

import "github.com/xiao1icheng/persona-lark/internal/channel"

// Compile-time assertions confirming *CLIClient satisfies the pluggable channel contracts.
var (
	_ channel.Messenger       = (*CLIClient)(nil)
	_ channel.ReactionWriter  = (*CLIClient)(nil)
	_ channel.MessageVerifier = (*CLIClient)(nil)
	_ channel.HistoryReader   = (*CLIClient)(nil)
)

// ChannelAdapter exposes *CLIClient through the standard multi-channel channel.Adapter contract.
type ChannelAdapter struct {
	client *CLIClient
}

// NewChannelAdapter wraps a Lark CLIClient as a registered channel.Adapter.
func NewChannelAdapter(c *CLIClient) channel.Adapter {
	return &ChannelAdapter{client: c}
}

func (a *ChannelAdapter) Name() string { return "lark" }

func (a *ChannelAdapter) Capabilities() channel.Capabilities {
	return channel.Capabilities{
		InteractiveCards: true,
		InPlaceCardPatch: true,
		ThreadReplies:    true,
		Reactions:        true,
		ReadbackVerify:   true,
		HistoryCatchup:   true,
	}
}

func (a *ChannelAdapter) Messenger() channel.Messenger {
	if a == nil || a.client == nil {
		return nil
	}
	return a.client
}
