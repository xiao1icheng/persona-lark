// Author: xiaolicheng
package bridge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

const maxAutoApproveOutboundAttempts = 2

type autoApproveResult int

const (
	autoApproveNotMatched autoApproveResult = iota
	autoApproveResolved
	autoApproveRetryLater
	autoApproveFallbackManual
)

func (e *Engine) effectiveAutoApproveOutbound() config.AutoApproveOutboundConfig {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg.EffectiveAutoApproveOutbound()
}

func hasNonEmptyToolInputMedia(input map[string]any, key string) bool {
	if input == nil {
		return false
	}
	v, exists := input[key]
	if !exists || v == nil {
		return false
	}
	s, ok := v.(string)
	if !ok {
		// Fail closed on unexpected non-string types for media keys.
		return true
	}
	return strings.TrimSpace(s) != ""
}

// matchAutoApproveOutboundRule evaluates an interaction against explicit opt-in outbound
// auto-approval rules. Every check fails closed: only exact larkx_send permission prompts
// targeting a whitelisted chat ID (and matching optional session title filters, with no media
// attachments unless explicitly allowed) return ok=true.
func matchAutoApproveOutboundRule(cfg config.AutoApproveOutboundConfig, ix persona.Interaction) (config.AutoApproveOutboundRule, string, bool) {
	if !cfg.Enabled || len(cfg.Rules) == 0 {
		return config.AutoApproveOutboundRule{}, "", false
	}
	if strings.TrimSpace(ix.ID) == "" || isQueued(ix) {
		return config.AutoApproveOutboundRule{}, "", false
	}
	if !strings.EqualFold(strings.TrimSpace(ix.Kind), "permission") {
		return config.AutoApproveOutboundRule{}, "", false
	}
	tool := strings.TrimSpace(ix.ToolName)
	if tool != "larkx_send" {
		return config.AutoApproveOutboundRule{}, "", false
	}
	if ix.ToolInput == nil {
		return config.AutoApproveOutboundRule{}, "", false
	}
	rawChat, ok := ix.ToolInput["chat"].(string)
	if !ok {
		return config.AutoApproveOutboundRule{}, "", false
	}
	chatID := strings.TrimSpace(rawChat)
	if chatID == "" {
		return config.AutoApproveOutboundRule{}, "", false
	}
	hasMedia := hasNonEmptyToolInputMedia(ix.ToolInput, "image") || hasNonEmptyToolInputMedia(ix.ToolInput, "file")
	if !hasMedia {
		rawText, ok := ix.ToolInput["text"].(string)
		if !ok || strings.TrimSpace(rawText) == "" {
			return config.AutoApproveOutboundRule{}, "", false
		}
	}
	sessionTitle := strings.TrimSpace(ix.SessionTitle)
	if sessionTitle == "" {
		sessionTitle = strings.TrimSpace(ix.TaskTitle)
	}

	for _, rule := range cfg.Rules {
		rTool := strings.TrimSpace(rule.ToolName)
		if rTool == "" {
			rTool = "larkx_send"
		}
		if rTool != "larkx_send" || tool != rTool {
			continue
		}
		rChat := strings.TrimSpace(rule.ChatID)
		if rChat == "" || rChat == "*" || chatID != rChat {
			continue
		}
		if hasMedia && !rule.AllowMedia {
			continue
		}
		if len(rule.SessionTitleContains) > 0 {
			matchedTitle := false
			for _, sub := range rule.SessionTitleContains {
				needle := strings.TrimSpace(sub)
				if needle != "" && strings.Contains(sessionTitle, needle) {
					matchedTitle = true
					break
				}
			}
			if !matchedTitle {
				continue
			}
		}
		return rule, chatID, true
	}
	return config.AutoApproveOutboundRule{}, "", false
}

// tryAutoApproveOutbound resolves a whitelisted outbound permission interaction directly against
// Persona Hub without sending a Lark confirmation card to the owner.
// Honors leader epoch fencing and the emergency WriteGate; degrades to manual approval after
// repeated resolution failures so alerts are never silently dropped.
func (e *Engine) tryAutoApproveOutbound(ctx context.Context, ix persona.Interaction, now time.Time) autoApproveResult {
	if e.persona == nil {
		return autoApproveNotMatched
	}
	if now.IsZero() {
		now = e.now()
	}
	cfg := e.effectiveAutoApproveOutbound()
	rule, chatID, matched := matchAutoApproveOutboundRule(cfg, ix)
	if !matched {
		return autoApproveNotMatched
	}

	// Enforce the same leader-lease and emergency WriteGate fencing as outbound bot writes.
	if e.LeaderEpoch() == store.StandbyEpoch {
		return autoApproveRetryLater
	}
	if e.store != nil && !e.store.WriteGateStatus().Open {
		return autoApproveRetryLater
	}

	key := "ix:" + ix.ID
	if e.store != nil && e.isGlobalApprovalTracked(key) {
		return autoApproveNotMatched
	}

	e.mu.Lock()
	e.pruneRecentlyResolvedLocked(now)
	if e.isRecentlyResolvedLocked(key, now) || e.isRecentlyResolvedLocked(ix.ID, now) {
		e.mu.Unlock()
		return autoApproveResolved
	}
	if e.autoApproveFailures[ix.ID] >= maxAutoApproveOutboundAttempts {
		e.mu.Unlock()
		return autoApproveFallbackManual
	}
	if e.claimingQIDs == nil {
		e.claimingQIDs = map[string]bool{}
	}
	if e.resolvingQIDs == nil {
		e.resolvingQIDs = map[string]bool{}
	}
	if e.claimingQIDs[key] || e.resolvingQIDs[ix.ID] || e.resolvingQIDs[key] {
		e.mu.Unlock()
		return autoApproveRetryLater
	}
	if _, pending := e.pendingQ[ix.ID]; pending {
		e.mu.Unlock()
		return autoApproveRetryLater
	}
	e.claimingQIDs[key] = true
	e.resolvingQIDs[ix.ID] = true
	e.mu.Unlock()

	defer func() {
		e.mu.Lock()
		delete(e.claimingQIDs, key)
		delete(e.resolvingQIDs, ix.ID)
		e.mu.Unlock()
	}()

	err := e.persona.ResolveInteraction(ctx, ix.ID, map[string]any{"allow": true})
	if err == nil || errors.Is(err, persona.ErrInteractionAlreadyHandled) {
		e.markRecentlyResolved(now, key, ix.ID)
		e.mu.Lock()
		delete(e.autoApproveFailures, ix.ID)
		e.mu.Unlock()
		if err == nil {
			if e.store != nil {
				_ = e.store.AddAudit("auto_approve_outbound", fmt.Sprintf("按白名单自动放行外发消息（tool=%s chat=%s ref=%s）", rule.ToolName, safeAuditRef(chatID), safeAuditRef(ix.ID)))
			}
			fmt.Fprintf(os.Stderr, "[bridge] auto-approved outbound interaction ref=%s tool=%s chat=%s\n", safeAuditRef(ix.ID), rule.ToolName, safeAuditRef(chatID))
		}
		return autoApproveResolved
	}

	e.mu.Lock()
	if e.autoApproveFailures == nil {
		e.autoApproveFailures = map[string]int{}
	}
	e.autoApproveFailures[ix.ID]++
	attempts := e.autoApproveFailures[ix.ID]
	e.mu.Unlock()

	e.recordGlobalPollError("ResolveInteraction(auto)", err, now)
	if attempts >= maxAutoApproveOutboundAttempts {
		return autoApproveFallbackManual
	}
	return autoApproveRetryLater
}

func (e *Engine) pruneAutoApproveFailures(liveIDs map[string]bool) {
	e.mu.Lock()
	for id := range e.autoApproveFailures {
		if !liveIDs[id] {
			delete(e.autoApproveFailures, id)
		}
	}
	e.mu.Unlock()
}
