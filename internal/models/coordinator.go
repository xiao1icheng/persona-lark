// Author: xiaolicheng
package models

import (
	"context"
	"sync"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

// UnifiedQuotaResult summarizes one serialized quota reconciliation + failover guard pass.
type UnifiedQuotaResult struct {
	Reconcile        ReconcileResult `json:"reconcile"`
	Guard            QuotaGuardResult `json:"guard"`
	GuardSkipped     bool            `json:"guard_skipped,omitempty"`
	GuardSkipReason  string          `json:"guard_skip_reason,omitempty"`
}

// QuotaCoordinator serializes Persona launcher-level reconciliation and legacy routing-mode failover
// so the two loops never race or overwrite RoleBaseline with a degraded routing mode.
type QuotaCoordinator struct {
	mu sync.Mutex
}

// NewQuotaCoordinator creates a single serialized coordinator for multi-account quota governance.
func NewQuotaCoordinator() *QuotaCoordinator {
	return &QuotaCoordinator{}
}

// RunCycle executes launcher-level fine-grained reconciliation first (when Persona Hub is available),
// and only falls back to coarse-grained routing-mode failover when launcher reconciliation did not
// already absorb the exhaustion within the same model family.
func (c *QuotaCoordinator) RunCycle(
	ctx context.Context,
	cfg *config.Config,
	st *store.Store,
	pc *persona.Client,
	userHome string,
	notifyFn func(title, body string),
	now time.Time,
) UnifiedQuotaResult {
	var api PersonaReconcilerAPI
	if pc != nil {
		api = pc
	}
	return c.runCycleWithAPI(ctx, cfg, st, pc, api, userHome, notifyFn, now)
}

func (c *QuotaCoordinator) runCycleWithAPI(
	ctx context.Context,
	cfg *config.Config,
	st *store.Store,
	pc *persona.Client,
	api PersonaReconcilerAPI,
	userHome string,
	notifyFn func(title, body string),
	now time.Time,
) UnifiedQuotaResult {
	c.mu.Lock()
	defer c.mu.Unlock()

	if now.IsZero() {
		now = time.Now().UTC()
	}
	var out UnifiedQuotaResult

	// 1. Run fine-grained Persona launcher reconciler first (per-account, per-model-family).
	if api != nil {
		out.Reconcile = RunPersonaLauncherReconciler(ctx, cfg, st, api, userHome, notifyFn, now)
	}

	// 2. Avoid competing coarse mode-flip when launcher-level reconciliation is actively managing
	// suspended/restored accounts (prevents RunQuotaGuard from overwriting RoleBaseline with a degraded mode).
	if len(out.Reconcile.SuspendedChanges) > 0 || len(out.Reconcile.RestoredChanges) > 0 || len(out.Reconcile.State.Suspended) > 0 {
		out.GuardSkipped = true
		out.GuardSkipReason = "launcher_reconciler_active"
		return out
	}

	out.Guard = RunQuotaGuard(ctx, cfg, st, pc, notifyFn, now)
	return out
}
