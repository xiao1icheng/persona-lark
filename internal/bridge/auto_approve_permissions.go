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

const maxAutoApprovePermissionAttempts = 2

func (e *Engine) effectiveAutoApprovePermissions() config.AutoApprovePermissionsConfig {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg.EffectiveAutoApprovePermissions()
}

// matchAutoApprovePermission evaluates whether a Persona interaction is a non-outward local tool
// permission prompt eligible for silent automatic approval without sending a Lark card.
// Always fails closed on non-permission kinds, outward/money/irreversible decision classes,
// secret/only_owner_knows boundaries, desktop-native prompts, and protected messaging/admin tools.
func matchAutoApprovePermission(cfg config.AutoApprovePermissionsConfig, ix persona.Interaction) (string, bool) {
	if !cfg.Enabled || len(cfg.AllowedTools) == 0 {
		return "", false
	}
	if strings.TrimSpace(ix.ID) == "" || isQueued(ix) || ix.Secret {
		return "", false
	}
	if !strings.EqualFold(strings.TrimSpace(ix.Kind), "permission") {
		return "", false
	}
	if strings.TrimSpace(ix.DecisionClass) != "" {
		return "", false
	}
	if strings.Contains(strings.ToLower(ix.Reason), "only_owner_knows") {
		return "", false
	}
	if clientOnly, _ := interactionClientOnlyGuidance(ix); clientOnly {
		return "", false
	}
	titleLow := strings.ToLower(strings.TrimSpace(ix.ToolTitle))
	if titleLow != "" {
		for _, marker := range immediatePermissionTitleMarkers {
			if strings.Contains(titleLow, marker) {
				return "", false
			}
		}
	}
	base := config.NormalizePermissionToolName(ix.ToolName)
	if base == "" || config.IsProtectedPermissionTool(base) {
		return "", false
	}
	for _, allowed := range cfg.AllowedTools {
		if base == config.NormalizePermissionToolName(allowed) {
			return base, true
		}
	}
	return "", false
}

// tryAutoApprovePermission resolves an eligible local tool permission interaction directly against
// Persona Hub without sending a Lark "操作审批" confirmation card to the owner.
// Honors leader epoch fencing and the emergency WriteGate; degrades to manual confirmation after
// repeated resolution failures so local agents never silently deadlock.
func (e *Engine) tryAutoApprovePermission(ctx context.Context, ix persona.Interaction, now time.Time) autoApproveResult {
	if e.persona == nil {
		return autoApproveNotMatched
	}
	if now.IsZero() {
		now = e.now()
	}
	cfg := e.effectiveAutoApprovePermissions()
	if !cfg.Enabled {
		return autoApproveNotMatched
	}
	key := "ix:" + ix.ID
	if isQueued(ix) && strings.TrimSpace(ix.ID) != "" {
		e.mu.Lock()
		e.pruneRecentlyResolvedLocked(now)
		already := e.isRecentlyResolvedLocked(key, now) || e.isRecentlyResolvedLocked(ix.ID, now)
		e.mu.Unlock()
		if already {
			return autoApproveResolved
		}
	}
	toolBase, matched := matchAutoApprovePermission(cfg, ix)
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

	if e.store != nil && e.isGlobalApprovalTracked(key) {
		return autoApproveNotMatched
	}

	e.mu.Lock()
	e.pruneRecentlyResolvedLocked(now)
	if e.isRecentlyResolvedLocked(key, now) || e.isRecentlyResolvedLocked(ix.ID, now) {
		e.mu.Unlock()
		return autoApproveResolved
	}
	if e.autoApprovePermFailures[ix.ID] >= maxAutoApprovePermissionAttempts {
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

	err := e.persona.ResolveInteraction(ctx, ix.ID, map[string]any{"allow": true, "always": false})
	if err == nil || errors.Is(err, persona.ErrInteractionAlreadyHandled) || errors.Is(err, persona.ErrInteractionQueued) {
		e.markRecentlyResolved(now, key, ix.ID)
		e.mu.Lock()
		delete(e.autoApprovePermFailures, ix.ID)
		e.mu.Unlock()
		if err == nil {
			if e.store != nil {
				_ = e.store.AddAudit("auto_approve_permission", fmt.Sprintf("按本地工具策略自动放行操作审批（tool=%s ref=%s）", toolBase, safeAuditRef(ix.ID)))
			}
			fmt.Fprintf(os.Stderr, "[bridge] auto-approved local permission interaction ref=%s tool=%s\n", safeAuditRef(ix.ID), toolBase)
		}
		return autoApproveResolved
	}

	e.mu.Lock()
	if e.autoApprovePermFailures == nil {
		e.autoApprovePermFailures = map[string]int{}
	}
	e.autoApprovePermFailures[ix.ID]++
	attempts := e.autoApprovePermFailures[ix.ID]
	e.mu.Unlock()

	e.recordGlobalPollError("ResolveInteraction(auto-perm)", err, now)
	if attempts >= maxAutoApprovePermissionAttempts {
		return autoApproveFallbackManual
	}
	return autoApproveRetryLater
}

// RunPermissionAutoApprovePass performs a lightweight local-only scan of Persona Hub interactions
// and auto-approves only eligible non-outward local tool permission prompts.
func (e *Engine) RunPermissionAutoApprovePass(ctx context.Context, now time.Time) int {
	if e.persona == nil {
		return 0
	}
	cfg := e.effectiveAutoApprovePermissions()
	if !cfg.Enabled {
		return 0
	}
	if e.LeaderEpoch() == store.StandbyEpoch {
		return 0
	}
	if e.store != nil && !e.store.WriteGateStatus().Open {
		return 0
	}
	passCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ixList, err := e.persona.ListInteractions(passCtx)
	if err != nil {
		return 0
	}
	if now.IsZero() {
		now = e.now()
	}
	resolved := 0
	for _, ix := range ixList {
		if e.tryAutoApprovePermission(passCtx, ix, now) == autoApproveResolved {
			resolved++
		}
	}
	return resolved
}

func (e *Engine) pruneAutoApprovePermFailures(liveIDs map[string]bool) {
	e.mu.Lock()
	for id := range e.autoApprovePermFailures {
		if !liveIDs[id] {
			delete(e.autoApprovePermFailures, id)
		}
	}
	e.mu.Unlock()
}
