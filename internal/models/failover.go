// Author: xiaolicheng
package models

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

const failoverStateKVKey = "models:failover_state"

// FailoverState tracks active quota-driven automatic failover with anti-thrashing dwell protection.
type FailoverState struct {
	Active           bool       `json:"active"`
	OriginMode       string     `json:"origin_mode,omitempty"`
	CurrentMode      string     `json:"current_mode,omitempty"`
	BackupMode       string     `json:"backup_mode,omitempty"`
	SwitchedAt       *time.Time `json:"switched_at,omitempty"`
	DwellUntil       *time.Time `json:"dwell_until,omitempty"`
	Reason           string     `json:"reason,omitempty"`
	LastCheckedAt    *time.Time `json:"last_checked_at,omitempty"`
	LastRemainingPct int        `json:"last_remaining_pct"`
	LastProvider     string     `json:"last_provider,omitempty"`
	LastAction       string     `json:"last_action,omitempty"` // noop | failover | hold_dwell | hold_hysteresis | recover
}

// FailoverDecision describes what action QuotaGuard should take on this evaluation cycle.
type FailoverDecision struct {
	Action     string `json:"action"` // noop | failover | hold_dwell | hold_hysteresis | recover
	TargetMode string `json:"target_mode,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Changed    bool   `json:"changed"`
}

// LoadFailoverState loads persisted automatic failover telemetry from Store.
func LoadFailoverState(st *store.Store) FailoverState {
	out := FailoverState{LastRemainingPct: -1}
	if st == nil {
		return out
	}
	_, _ = st.GetJSON(failoverStateKVKey, &out)
	return out
}

// SaveFailoverState persists automatic failover state atomically under Store's flock.
func SaveFailoverState(st *store.Store, state FailoverState) error {
	if st == nil {
		return nil
	}
	return st.SetJSON(failoverStateKVKey, state)
}

func resolveFailoverParams(m config.ModelRoutingConfig) (threshold, recovery, dwellMin int, backupMode string) {
	threshold = m.FallbackThreshold
	if threshold <= 0 || threshold > 90 {
		threshold = 15
	}
	recovery = m.RecoveryPct
	if recovery <= threshold {
		recovery = threshold + 10
		if recovery > 95 {
			recovery = 95
		}
	}
	dwellMin = m.MinDwellMin
	if dwellMin <= 0 {
		dwellMin = 60
	}
	backupMode = strings.ToLower(strings.TrimSpace(m.BackupMode))
	if backupMode != "codex" && backupMode != "agy" && backupMode != "claude" {
		if m.Mode == "codex" {
			backupMode = "agy"
		} else {
			backupMode = "codex"
		}
	}
	return
}

// EvaluateQuotaFailover runs the deterministic quota-failover + anti-thrashing dwell state machine.
// - Triggers failover when !Active && remainingPct <= threshold.
// - Holds steady during DwellUntil (default 60m) even if quota bounces temporarily.
// - Requires hysteresis (remainingPct >= recoveryPct) AFTER dwell expires before recovering to OriginMode.
func EvaluateQuotaFailover(m config.ModelRoutingConfig, prev FailoverState, remainingPct int, provider string, now time.Time) (FailoverDecision, FailoverState) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	next := prev
	t := now.UTC()
	next.LastCheckedAt = &t
	next.LastRemainingPct = remainingPct
	next.LastProvider = provider

	if !m.AutoFailoverEnabled || remainingPct < 0 {
		next.LastAction = "noop"
		return FailoverDecision{Action: "noop", Reason: "自动熔断未开启或暂无实时配额窗口"}, next
	}

	threshold, recovery, dwellMin, backupMode := resolveFailoverParams(m)

	if !next.Active {
		if remainingPct <= threshold {
			origin := m.Mode
			if origin == "" {
				origin = "auto"
			}
			target := backupMode
			if target == origin {
				if origin == "codex" {
					target = "agy"
				} else {
					target = "codex"
				}
			}
			dwellEnd := t.Add(time.Duration(dwellMin) * time.Minute)
			reason := fmt.Sprintf("主力引擎（%s）剩余配额 %d%% ≤ 阈值 %d%%，自动熔断切换至 %s 并驻留 %d 分钟防抖",
				provider, remainingPct, threshold, target, dwellMin)
			next.Active = true
			next.OriginMode = origin
			next.CurrentMode = target
			next.BackupMode = target
			next.SwitchedAt = &t
			next.DwellUntil = &dwellEnd
			next.Reason = reason
			next.LastAction = "failover"
			return FailoverDecision{
				Action:     "failover",
				TargetMode: target,
				Reason:     reason,
				Changed:    true,
			}, next
		}
		next.CurrentMode = m.Mode
		next.LastAction = "noop"
		return FailoverDecision{Action: "noop"}, next
	}

	// Currently in failover: honor anti-thrashing dwell window first.
	if next.DwellUntil != nil && t.Before(*next.DwellUntil) {
		remMin := int(next.DwellUntil.Sub(t).Minutes()) + 1
		reason := fmt.Sprintf("处于防抖驻留期（剩余约 %d 分钟），维持 %s 模式", remMin, next.CurrentMode)
		next.LastAction = "hold_dwell"
		return FailoverDecision{Action: "hold_dwell", Reason: reason}, next
	}

	// Dwell elapsed: require quota >= recoveryPct (hysteresis) before switching back.
	if remainingPct < recovery {
		reason := fmt.Sprintf("驻留已满但原主力剩余配额 %d%% < 恢复阈值 %d%%，继续保持 %s", remainingPct, recovery, next.CurrentMode)
		next.LastAction = "hold_hysteresis"
		return FailoverDecision{Action: "hold_hysteresis", Reason: reason}, next
	}

	origin := next.OriginMode
	if origin == "" {
		origin = "auto"
	}
	reason := fmt.Sprintf("防抖驻留结束且主力配额已恢复至 %d%%（≥ %d%%），自动回切至 %s 模式", remainingPct, recovery, origin)
	next.Active = false
	next.CurrentMode = origin
	next.DwellUntil = nil
	next.Reason = reason
	next.LastAction = "recover"
	return FailoverDecision{
		Action:     "recover",
		TargetMode: origin,
		Reason:     reason,
		Changed:    true,
	}, next
}

// QuotaGuardResult summarizes one real evaluation + optional Persona sync cycle.
type QuotaGuardResult struct {
	Decision      FailoverDecision `json:"decision"`
	State         FailoverState    `json:"state"`
	PersonaSynced bool             `json:"persona_synced"`
	SyncedCount   int              `json:"synced_count"`
}

// PrimaryRemainingQuota computes the effective remaining quota for the primary/origin provider family.
// Within a single account it takes the tightest applicable window (ignoring auxiliary MCP windows and,
// for Antigravity/AGY accounts, preferring Gemini windows when present); across multiple accounts of the
// same provider family (e.g. agy, agy@backup1, agy@backup2) it takes the healthiest account's remaining
// quota so one exhausted slot never locks failover permanently while a healthy backup slot has headroom.
func PrimaryRemainingQuota(cfg *config.Config, prev FailoverState, usage persona.UsageSummary) (int, string) {
	wantMode := cfg.Models.Mode
	if prev.Active && prev.OriginMode != "" {
		wantMode = prev.OriginMode
	}
	wantProvider := "agy"
	switch wantMode {
	case "codex":
		wantProvider = "codex"
	case "claude":
		wantProvider = "claude"
	}

	isSameProvider := func(p string) bool {
		pl := strings.ToLower(strings.TrimSpace(p))
		if pl == wantProvider {
			return true
		}
		return wantProvider == "agy" && pl == "antigravity"
	}

	// Group matching windows by AccountKey (empty AccountKey collapses into one legacy group).
	byAccount := map[string][]persona.QuotaWindow{}
	for _, w := range usage.Windows {
		if !isSameProvider(w.Provider) {
			continue
		}
		if strings.Contains(strings.ToLower(strings.TrimSpace(w.Model)), "mcp") {
			continue
		}
		ak := strings.TrimSpace(w.AccountKey)
		byAccount[ak] = append(byAccount[ak], w)
	}

	if len(byAccount) > 0 {
		bestRemaining := -1
		for _, wins := range byAccount {
			applicable := wins
			if wantProvider == "agy" {
				var geminiOnly []persona.QuotaWindow
				for _, w := range wins {
					if strings.Contains(strings.ToLower(w.Model), "gemini") {
						geminiOnly = append(geminiOnly, w)
					}
				}
				if len(geminiOnly) > 0 {
					applicable = geminiOnly
				}
			}
			acctMin := -1
			for _, w := range applicable {
				if acctMin < 0 || w.RemainingPct < acctMin {
					acctMin = w.RemainingPct
				}
			}
			if acctMin > bestRemaining {
				bestRemaining = acctMin
			}
		}
		if bestRemaining >= 0 {
			return bestRemaining, wantProvider
		}
	}

	if len(usage.Windows) > 0 {
		return usage.Windows[0].RemainingPct, usage.Windows[0].Provider
	}
	return -1, wantProvider
}

// RunQuotaGuard evaluates live Persona quota windows, applies mode failover/recovery with dwell protection,
// syncs matching role models to Persona Hub, and persists state + audit entry.
func RunQuotaGuard(ctx context.Context, cfg *config.Config, st *store.Store, pc *persona.Client, notifyFn func(title, body string), now time.Time) QuotaGuardResult {
	prev := LoadFailoverState(st)
	var usage persona.UsageSummary
	if pc != nil {
		usage = pc.GetUsage(ctx, cfg.PersonaHome)
	} else if wins, err := persona.ReadQuotaWindows(cfg.PersonaHome); err == nil && len(wins) > 0 {
		usage = persona.UsageSummary{LiveAvailable: true, Windows: wins, Source: "persona-windows"}
	}
	remPct, prov := PrimaryRemainingQuota(cfg, prev, usage)
	dec, next := EvaluateQuotaFailover(cfg.Models, prev, remPct, prov, now)

	res := QuotaGuardResult{Decision: dec, State: next}
	if dec.Changed && dec.TargetMode != "" {
		if err := SwitchMode(&cfg.Models, dec.TargetMode); err == nil {
			if strings.TrimSpace(cfg.StudioHome) != "" {
				// Use cross-process locked partial update so unrelated Studio/Bridge settings are never clobbered.
				_, _, _ = config.Update(cfg.StudioHome, func(disk *config.Config) error {
					return SwitchMode(&disk.Models, dec.TargetMode)
				})
			} else {
				_, _ = config.Save(cfg)
			}
			if pc != nil {
				if n, ok, _ := pc.SyncRoleModelsToPersona(ctx, cfg.Models.Roles); ok {
					res.PersonaSynced = true
					res.SyncedCount = n
				}
			}
			_ = st.AddAudit("quota_"+dec.Action, fmt.Sprintf("%s（Persona同步=%v）", dec.Reason, res.PersonaSynced))
			if notifyFn != nil {
				title := "配额自动熔断切换通知"
				if dec.Action == "recover" {
					title = "配额恢复自动回切通知"
				}
				notifyFn(title, fmt.Sprintf("%s\n- 当前路由模式：`%s`\n- Persona 角色同步：`%v`（%d 项）",
					dec.Reason, dec.TargetMode, res.PersonaSynced, res.SyncedCount))
			}
		}
	}
	_ = SaveFailoverState(st, next)
	return res
}

// ForceRecoverFailover immediately exits failover dwell and restores OriginMode (manual owner override).
func ForceRecoverFailover(ctx context.Context, cfg *config.Config, st *store.Store, pc *persona.Client, now time.Time) (QuotaGuardResult, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	prev := LoadFailoverState(st)
	target := prev.OriginMode
	if target == "" {
		target = "auto"
	}
	if err := SwitchMode(&cfg.Models, target); err != nil {
		return QuotaGuardResult{}, err
	}
	if _, err := config.Save(cfg); err != nil {
		return QuotaGuardResult{}, err
	}
	synced, count := false, 0
	if pc != nil {
		if n, ok, _ := pc.SyncRoleModelsToPersona(ctx, cfg.Models.Roles); ok {
			synced, count = true, n
		}
	}
	t := now.UTC()
	next := prev
	next.Active = false
	next.CurrentMode = target
	next.DwellUntil = nil
	next.LastCheckedAt = &t
	next.Reason = "负责人手动解除配额熔断驻留，已恢复 " + target + " 模式"
	next.LastAction = "recover"
	_ = SaveFailoverState(st, next)
	_ = st.AddAudit("quota_manual_recover", next.Reason)
	return QuotaGuardResult{
		Decision:      FailoverDecision{Action: "recover", TargetMode: target, Reason: next.Reason, Changed: true},
		State:         next,
		PersonaSynced: synced,
		SyncedCount:   count,
	}, nil
}
