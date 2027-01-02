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
	toolBase, matched := matchAutoApprovePermission(cfg, ix)
	if !matched {
		return autoApproveNotMatched
	}

	result, nextProbes := e.claimAutoApproval(ctx, ix.ID, now, e.autoApprovePermFailures, maxAutoApprovePermissionAttempts)
	if result != autoApproveClaimed {
		return result
	}
	defer e.releaseAutoApproval(ix.ID)

	writeCtx, cancel := context.WithTimeout(ctx, autoApprovalWriteTimeout)
	defer cancel()
	err := e.persona.ResolveInteraction(writeCtx, ix.ID, map[string]any{"allow": true, "always": false})
	if terminalApprovalResult(err) {
		e.completeAutoApprovedTrackedItem(ctx, ix.ID, err, now)
		e.mu.Lock()
		delete(e.autoApprovePermFailures, ix.ID)
		e.mu.Unlock()
		if approvalConflict(err) {
			return autoApproveConflict
		}
		if err == nil {
			if e.store != nil {
				_ = e.store.AddAudit("auto_approve_permission", fmt.Sprintf("按本地工具策略自动放行操作审批（tool=%s ref=%s）", toolBase, safeAuditRef(ix.ID)))
			}
			fmt.Fprintf(os.Stderr, "[bridge] auto-approved local permission interaction ref=%s tool=%s\n", safeAuditRef(ix.ID), toolBase)
		}
		return autoApproveResolved
	}
	if isPreexistingQueuedError(err) {
		updatedItem, intendedProbes, recErr := e.recordAutoQueuedApproval(ix.ID, now, true, maxAutoQueuedProbes)
		if recErr != nil {
			e.auditGlobalApprovalError(ix.ID, recErr)
			e.rememberPendingAutoQueuedPersist(ix.ID, now, true, intendedProbes)
		} else {
			e.mu.Lock()
			delete(e.autoApprovePermFailures, ix.ID)
			e.mu.Unlock()
			if updatedItem != nil {
				_ = e.patchDecision(ctx, *updatedItem)
			}
		}
		if e.store != nil {
			kind, code := persona.ClassifyError(err)
			_ = e.store.AddAudit("global_approval_poll_error", fmt.Sprintf("自动审批遇既有排队回执已去重锁定（source=ResolveInteraction(auto-perm) ref=%s kind=%s status=%d）", safeAuditRef(ix.ID), kind, code))
		}
		return autoApproveConflict
	}
	if errors.Is(err, persona.ErrInteractionQueued) {
		updatedItem, intendedProbes, recErr := e.recordAutoQueuedApproval(ix.ID, now, false, nextProbes)
		if recErr != nil {
			e.auditGlobalApprovalError(ix.ID, recErr)
			e.rememberPendingAutoQueuedPersist(ix.ID, now, false, intendedProbes)
		} else {
			e.mu.Lock()
			delete(e.autoApprovePermFailures, ix.ID)
			e.mu.Unlock()
			if updatedItem != nil {
				_ = e.patchDecision(ctx, *updatedItem)
			}
		}
		return autoApproveRetryLater
	}

	return e.autoApprovalFailed("ResolveInteraction(auto-perm)", ix.ID, e.autoApprovePermFailures, maxAutoApprovePermissionAttempts, err, now)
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
	e.flushPendingAutoQueuedPersist(ctx)
	var initialState globalApprovalsState
	var hasInitialState bool
	if e.store != nil {
		if st, sErr := e.approvals(nil); sErr == nil {
			initialState = st
			hasInitialState = true
		}
	}
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	ixList, err := e.persona.ListInteractions(listCtx)
	cancel()
	if err != nil {
		return 0
	}
	if now.IsZero() {
		now = e.now()
	}
	if hasInitialState && (len(initialState.AutoQueued) > 0 || len(initialState.Terminal) > 0) {
		liveIx := make(map[string]bool, len(ixList))
		for _, ix := range ixList {
			if strings.TrimSpace(ix.ID) == "" || isNoiseScreenInteraction(ix) {
				continue
			}
			liveIx["ix:"+ix.ID] = true
		}
		if len(initialState.Terminal) > 0 {
			e.syncTerminalLiveness(initialState.Terminal, liveIx, true, nil, false, now)
		}
		if len(initialState.AutoQueued) > 0 {
			e.retireAbsentAutoQueued(initialState.AutoQueued, liveIx, now)
		}
	}
	resolved := 0
	for _, ix := range ixList {
		if hasInitialState && strings.TrimSpace(ix.ID) != "" {
			key := approvalKey(ix.ID)
			if _, closed := initialState.Terminal[key]; closed {
				continue
			}
			if q, queued := initialState.AutoQueued[key]; queued && (q.Preexisting || (!q.Fallback && !q.expired(now))) {
				continue
			}
		}
		if e.tryAutoApprovePermission(ctx, ix, now) == autoApproveResolved {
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
