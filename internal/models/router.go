package models

import (
	"errors"
	"fmt"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
)

// QuotaSnapshot describes current quota headroom and whether fallback is active.
type QuotaSnapshot struct {
	PrimaryProvider   string `json:"primary_provider"`
	RemainingPct      int    `json:"remaining_pct"`
	FallbackThreshold int    `json:"fallback_threshold_pct"`
	FallbackActive    bool   `json:"fallback_active"`
	EffectiveMode     string `json:"effective_mode"`
	ActiveFallback    string `json:"active_fallback_model"`
	LiveSource        string `json:"live_source,omitempty"`
	WindowLabel       string `json:"window_label,omitempty"`
	ResetsAt          string `json:"resets_at,omitempty"`
	Simulated         bool   `json:"simulated"`
}

// SwitchMode updates the single-source-of-truth routing mode (auto | agy | codex | claude)
// and re-aligns primary roles without losing custom fallback or read-only flags.
func SwitchMode(cfg *config.ModelRoutingConfig, mode string) error {
	if cfg == nil {
		return errors.New("model config is nil")
	}
	switch mode {
	case "auto", "agy", "codex", "claude":
	default:
		return fmt.Errorf("不支持的路由模式：%s（仅支持 auto / agy / codex / claude）", mode)
	}
	cfg.Mode = mode
	for i := range cfg.Roles {
		r := &cfg.Roles[i]
		switch mode {
		case "agy":
			if r.Role == "main" || r.Role == "worker" || r.Role == "primary_review" || r.Role == "digest" {
				r.Provider = "agy"
			}
		case "codex":
			if r.Role == "main" || r.Role == "worker" || r.Role == "second_review" {
				r.Provider = "codex"
				r.Model = "codex-latest"
			}
		case "claude":
			switch r.Role {
			case "main", "planner", "primary_review":
				r.Provider = "claude"
				r.Model = "claude-opus"
			case "worker", "worker_alt", "second_review":
				r.Provider = "claude"
				r.Model = "claude-sonnet"
			case "observer", "digest", "fallback":
				r.Provider = "claude"
				r.Model = "claude-haiku"
			}
		case "auto":
			switch r.Role {
			case "main", "planner", "primary_review":
				r.Provider = "agy"
				r.Model = "gemini-pro-high"
			case "worker":
				r.Provider = "agy"
				r.Model = "gemini-flash-high"
			case "worker_alt", "second_review":
				r.Provider = "codex"
				r.Model = "codex-latest"
			case "observer", "digest":
				r.Provider = "agy"
				r.Model = "gemini-flash"
			case "fallback":
				r.Provider = "codebuddy"
				r.Model = "free-flash-fallback"
			}
		}
	}
	return nil
}

// ResolveEffectiveRole chooses the active provider/model for role, transparently falling back
// to the free fallback model when remainingPct <= threshold and AutoFallbackFree is enabled.
func ResolveEffectiveRole(cfg config.ModelRoutingConfig, role string, remainingPct int) (config.RoleModel, bool) {
	var found config.RoleModel
	var fb config.RoleModel
	hasRole := false
	hasFB := false
	for _, r := range cfg.Roles {
		if r.Role == role {
			found = r
			hasRole = true
		}
		if r.Role == "fallback" {
			fb = r
			hasFB = true
		}
	}
	if !hasRole {
		if hasFB {
			return fb, true
		}
		return config.RoleModel{Role: role, Provider: "agy", Model: "gemini-flash"}, false
	}
	// Never downgrade main orchestration silently unless fallback threshold is critically low;
	// auxiliary / second_review / digest / observer roles fall back seamlessly first.
	if cfg.AutoFallbackFree && hasFB && remainingPct <= cfg.FallbackThreshold && role != "fallback" {
		if role == "digest" || role == "observer" || role == "second_review" || remainingPct <= 5 {
			return config.RoleModel{
				Role:     found.Role,
				Label:    found.Label + "（已回落免费替补）",
				Provider: fb.Provider,
				Model:    fb.Model,
				ReadOnly: found.ReadOnly,
			}, true
		}
	}
	return found, false
}

// CheckDrift verifies all 9 required roles exist and have non-empty provider & model.
func CheckDrift(cfg config.ModelRoutingConfig) []string {
	required := []string{"main", "planner", "worker", "worker_alt", "primary_review", "second_review", "observer", "digest", "fallback"}
	byRole := map[string]config.RoleModel{}
	for _, r := range cfg.Roles {
		byRole[r.Role] = r
	}
	var issues []string
	for _, req := range required {
		r, ok := byRole[req]
		if !ok {
			issues = append(issues, "缺少角色映射："+req)
			continue
		}
		if r.Provider == "" || r.Model == "" {
			issues = append(issues, "角色配置不完整："+req)
		}
	}
	return issues
}

// BuildQuotaSnapshot builds telemetry for the Studio dashboard.
// remainingPct < 0 means live quota data is currently unavailable.
func BuildQuotaSnapshot(cfg config.ModelRoutingConfig, remainingPct int) QuotaSnapshot {
	fbModel := "codebuddy/free-flash-fallback"
	for _, r := range cfg.Roles {
		if r.Role == "fallback" {
			fbModel = r.Provider + "/" + r.Model
			break
		}
	}
	fbActive := remainingPct >= 0 && cfg.AutoFallbackFree && remainingPct <= cfg.FallbackThreshold
	return QuotaSnapshot{
		PrimaryProvider:   cfg.Mode,
		RemainingPct:      remainingPct,
		FallbackThreshold: cfg.FallbackThreshold,
		FallbackActive:    fbActive,
		EffectiveMode:     cfg.Mode,
		ActiveFallback:    fbModel,
	}
}
