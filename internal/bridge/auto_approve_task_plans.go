// Author: xiaolicheng
package bridge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

const maxAutoApproveTaskPlanAttempts = 2

func (e *Engine) effectiveAutoApproveTaskPlans() config.AutoApproveTaskPlansConfig {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg.EffectiveAutoApproveTaskPlans()
}

// tryAutoApproveTaskPlan starts an eligible pending Persona task plan directly against Persona Hub
// without sending a redundant "执行计划待启动" Lark confirmation card to the owner.
// Honors leader epoch fencing and the emergency WriteGate; degrades to manual confirmation after
// repeated StartTaskPlan failures so pending plans are never silently dropped.
func (e *Engine) tryAutoApproveTaskPlan(ctx context.Context, pl persona.TaskPlan, now time.Time) autoApproveResult {
	if e.persona == nil {
		return autoApproveNotMatched
	}
	if now.IsZero() {
		now = e.now()
	}
	cfg := e.effectiveAutoApproveTaskPlans()
	if !cfg.Enabled {
		return autoApproveNotMatched
	}
	planID := pl.ResolvedID()
	if planID == "" || !pl.NeedsStartApproval() {
		return autoApproveNotMatched
	}

	// Enforce the same leader-lease and emergency WriteGate fencing as outbound bot writes.
	if e.LeaderEpoch() == store.StandbyEpoch {
		return autoApproveRetryLater
	}
	if e.store != nil && !e.store.WriteGateStatus().Open {
		return autoApproveRetryLater
	}

	qid := "plan:" + planID
	if e.store != nil && e.isGlobalApprovalTracked(qid) {
		return autoApproveNotMatched
	}

	e.mu.Lock()
	e.pruneRecentlyResolvedLocked(now)
	if e.isRecentlyResolvedLocked(qid, now) {
		e.mu.Unlock()
		return autoApproveResolved
	}
	if e.autoApprovePlanFailures[planID] >= maxAutoApproveTaskPlanAttempts {
		e.mu.Unlock()
		return autoApproveFallbackManual
	}
	if e.claimingQIDs == nil {
		e.claimingQIDs = map[string]bool{}
	}
	if e.resolvingQIDs == nil {
		e.resolvingQIDs = map[string]bool{}
	}
	if e.claimingQIDs[qid] || e.resolvingQIDs[qid] {
		e.mu.Unlock()
		return autoApproveRetryLater
	}
	if _, pending := e.pendingQ[qid]; pending {
		e.mu.Unlock()
		return autoApproveRetryLater
	}
	e.claimingQIDs[qid] = true
	e.resolvingQIDs[qid] = true
	e.mu.Unlock()

	defer func() {
		e.mu.Lock()
		delete(e.claimingQIDs, qid)
		delete(e.resolvingQIDs, qid)
		e.mu.Unlock()
	}()

	rawStartErr := e.persona.StartTaskPlan(ctx, planID)
	writeErr := e.refinePlanConflictError(ctx, pl.ResolvedConversationID(), planID, true, rawStartErr)
	if writeErr == nil || errors.Is(writeErr, persona.ErrPlanAlreadyHandled) || errors.Is(writeErr, persona.ErrPlanStateConflict) {
		e.markRecentlyResolved(now, qid)
		e.mu.Lock()
		delete(e.autoApprovePlanFailures, planID)
		e.mu.Unlock()
		if rawStartErr == nil {
			if e.store != nil {
				_ = e.store.AddAudit("auto_approve_task_plan", fmt.Sprintf("按自动启动策略放行 Persona 执行计划（ref=%s tasks=%d）", safeAuditRef(planID), len(pl.Tasks)))
			}
			fmt.Fprintf(os.Stderr, "[bridge] auto-approved task plan ref=%s tasks=%d\n", safeAuditRef(planID), len(pl.Tasks))
		}
		return autoApproveResolved
	}

	e.mu.Lock()
	if e.autoApprovePlanFailures == nil {
		e.autoApprovePlanFailures = map[string]int{}
	}
	e.autoApprovePlanFailures[planID]++
	attempts := e.autoApprovePlanFailures[planID]
	e.mu.Unlock()

	e.recordGlobalPollError("StartTaskPlan(auto)", writeErr, now)
	if attempts >= maxAutoApproveTaskPlanAttempts {
		return autoApproveFallbackManual
	}
	return autoApproveRetryLater
}

// RunTaskPlanAutoApprovePass performs a lightweight local-only scan of Persona Hub task plans
// and auto-starts pending plans when auto_approve_task_plans is enabled.
func (e *Engine) RunTaskPlanAutoApprovePass(ctx context.Context, now time.Time) int {
	if e.persona == nil {
		return 0
	}
	cfg := e.effectiveAutoApproveTaskPlans()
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
	plans, err := e.persona.ListTaskPlans(passCtx, "")
	if err != nil {
		return 0
	}
	plans = dedupeAndMergePlans(plans)
	if now.IsZero() {
		now = e.now()
	}
	resolved := 0
	for _, pl := range plans {
		if pl.HasUnrecognizedState() || !pl.NeedsStartApproval() {
			continue
		}
		if e.tryAutoApproveTaskPlan(passCtx, pl, now) == autoApproveResolved {
			resolved++
		}
	}
	return resolved
}

func (e *Engine) pruneAutoApprovePlanFailures(livePlanIDs map[string]bool) {
	e.mu.Lock()
	for id := range e.autoApprovePlanFailures {
		if !livePlanIDs[id] {
			delete(e.autoApprovePlanFailures, id)
		}
	}
	e.mu.Unlock()
}
