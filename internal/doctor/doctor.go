package doctor

import (
	"context"
	"fmt"
	"strings"

	"github.com/xiao1icheng/persona-lark-studio/internal/cards"
	"github.com/xiao1icheng/persona-lark-studio/internal/cliupd"
	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/kbsync"
	"github.com/xiao1icheng/persona-lark-studio/internal/lark"
	"github.com/xiao1icheng/persona-lark-studio/internal/models"
	"github.com/xiao1icheng/persona-lark-studio/internal/persona"
	"github.com/xiao1icheng/persona-lark-studio/internal/secrets"
	"github.com/xiao1icheng/persona-lark-studio/internal/standalone"
	"github.com/xiao1icheng/persona-lark-studio/internal/teamcollab"
)

// CheckItem is one of the 7 end-to-end health checks in Wizard Step 6.
type CheckItem struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"` // ok | warn | fail
	Detail string `json:"detail"`
}

// Report aggregates all 7 checks.
type Report struct {
	AllGreen bool        `json:"all_green"`
	Passed   int         `json:"passed"`
	Total    int         `json:"total"`
	Items    []CheckItem `json:"items"`
}

var (
	probeStandaloneFn = standalone.ProbeProviders
	checkAllCLIsFn    = func(ctx context.Context) []cliupd.Status {
		return cliupd.NewManager().CheckAll(ctx)
	}
)

// Run executes the 8-point self-check without altering user data.
func Run(ctx context.Context, cfg *config.Config, vault *secrets.Vault) Report {
	items := make([]CheckItem, 0, 8)

	// 1. Model routing zero-drift
	if drift := models.CheckDrift(cfg.Models); len(drift) == 0 {
		items = append(items, CheckItem{
			ID: "models", Name: "模型路由矩阵零漂移", Status: "ok",
			Detail: fmt.Sprintf("9 个角色已就绪（模式：%s，配额回落：%v）", cfg.Models.Mode, cfg.Models.AutoFallbackFree),
		})
	} else {
		items = append(items, CheckItem{
			ID: "models", Name: "模型路由矩阵零漂移", Status: "fail",
			Detail: strings.Join(drift, "；"),
		})
	}

	// 2. Persona Hub reachability + standalone-mode awareness
	execMode := cfg.EffectiveExecution().Mode
	var installedEngines []string
	for _, p := range probeStandaloneFn() {
		if p.Installed {
			installedEngines = append(installedEngines, p.ID)
		}
	}
	if execMode == "standalone" {
		if len(installedEngines) > 0 {
			items = append(items, CheckItem{
				ID: "persona", Name: "执行底座（独立轻量模式）", Status: "ok",
				Detail: fmt.Sprintf("免 Persona 底座，独立引擎已就绪：%s", strings.Join(installedEngines, ", ")),
			})
		} else {
			items = append(items, CheckItem{
				ID: "persona", Name: "执行底座（独立轻量模式）", Status: "fail",
				Detail: "未检测到可用本地 AI CLI（请至少安装 claude / codex / agy / codebuddy 之一）",
			})
		}
	} else if pc, err := persona.NewFromConfig(cfg); err != nil {
		if execMode == "auto_fallback" && len(installedEngines) > 0 {
			items = append(items, CheckItem{
				ID: "persona", Name: "Persona Hub 连通与鉴权", Status: "ok",
				Detail: fmt.Sprintf("未安装/未启动 Persona，已就绪独立轻量引擎：%s（纯 CLI 用户无需安装 Persona）", strings.Join(installedEngines, ", ")),
			})
		} else {
			items = append(items, CheckItem{ID: "persona", Name: "Persona Hub 连通与鉴权", Status: "fail", Detail: err.Error()})
		}
	} else if h, err := pc.Health(ctx); err != nil {
		if execMode == "auto_fallback" && len(installedEngines) > 0 {
			items = append(items, CheckItem{
				ID: "persona", Name: "Persona Hub 连通与鉴权", Status: "ok",
				Detail: fmt.Sprintf("Persona 离线，已就绪独立轻量引擎热降级：%s", strings.Join(installedEngines, ", ")),
			})
		} else {
			items = append(items, CheckItem{ID: "persona", Name: "Persona Hub 连通与鉴权", Status: "fail", Detail: err.Error()})
		}
	} else if a, err := pc.Assistant(ctx); err != nil {
		if execMode == "auto_fallback" && len(installedEngines) > 0 {
			items = append(items, CheckItem{
				ID: "persona", Name: "Persona Hub 连通与鉴权", Status: "ok",
				Detail: fmt.Sprintf("Persona 助理未就绪，已就绪独立轻量引擎热降级：%s", strings.Join(installedEngines, ", ")),
			})
		} else {
			items = append(items, CheckItem{ID: "persona", Name: "Persona Hub 连通与鉴权", Status: "fail", Detail: err.Error()})
		}
	} else {
		items = append(items, CheckItem{
			ID: "persona", Name: "Persona Hub 连通与鉴权", Status: "ok",
			Detail: fmt.Sprintf("Persona %s 在线（节点：%s）", h.Version, a.MachineID),
		})
	}

	// 3. Dual-Bot isolation + lark-cli profile readiness
	cmdProfOK, _ := lark.CheckCLIProfile(ctx, cfg.LarkBin, cfg.CommandBot.Profile)
	digProfOK, _ := lark.CheckCLIProfile(ctx, cfg.LarkBin, cfg.DigestBot.Profile)
	switch {
	case cfg.CommandBot.AppID == "" && cfg.DigestBot.AppID == "":
		items = append(items, CheckItem{ID: "dual_bot", Name: "飞书双 Bot 读写分轨", Status: "warn", Detail: "尚未绑定指挥 Bot 与只读日报 Bot（可在向导步骤 3 一键验真并写入 lark-cli）"})
	case cfg.CommandBot.AppID != "" && cfg.DigestBot.AppID != "" && cfg.CommandBot.AppID == cfg.DigestBot.AppID:
		items = append(items, CheckItem{ID: "dual_bot", Name: "飞书双 Bot 读写分轨", Status: "fail", Detail: "两个 Bot 共用了同一 AppID，未实现读写物理隔离"})
	case cfg.CommandBot.AppID == "" || cfg.DigestBot.AppID == "":
		items = append(items, CheckItem{ID: "dual_bot", Name: "飞书双 Bot 读写分轨", Status: "warn", Detail: "仅绑定了 1 个 Bot，建议补全只读日报 Bot 防刷屏"})
	case !cmdProfOK || !digProfOK:
		items = append(items, CheckItem{ID: "dual_bot", Name: "飞书双 Bot 读写分轨", Status: "warn", Detail: fmt.Sprintf("AppID 已分轨，但 lark-cli profile 尚未全部初始化（指挥=%v，日报=%v）", cmdProfOK, digProfOK)})
	default:
		items = append(items, CheckItem{ID: "dual_bot", Name: "飞书双 Bot 读写分轨", Status: "ok", Detail: "指挥 Bot 与只读日报 Bot 已物理分轨且 lark-cli profile 均已就绪"})
	}

	// 4. Secret vault protection
	if vault == nil {
		items = append(items, CheckItem{ID: "vault", Name: "凭据加密存储（零明文）", Status: "fail", Detail: "密钥保险箱未初始化"})
	} else {
		items = append(items, CheckItem{
			ID: "vault", Name: "凭据加密存储（零明文）", Status: "ok",
			Detail: fmt.Sprintf("后端：%s（0600/钥匙串保护，前端永不回显）", vault.BackendName()),
		})
	}

	// 5. CLI family health (green as long as lark-cli + >=1 AI execution CLI are ready)
	cliStatuses := checkAllCLIsFn(ctx)
	installed := 0
	larkInstalled := false
	var aiInstalled []string
	for _, s := range cliStatuses {
		if !s.Installed {
			continue
		}
		installed++
		switch s.ID {
		case "lark-cli":
			larkInstalled = true
		case "claude", "codex", "agy", "codebuddy":
			aiInstalled = append(aiInstalled, s.ID)
		}
	}
	cliSt := "ok"
	cliDetail := fmt.Sprintf("已检测到 %d / %d 项 CLI", installed, len(cliStatuses))
	switch {
	case installed == 0:
		cliSt = "fail"
	case len(aiInstalled) == 0:
		cliSt = "warn"
		cliDetail = fmt.Sprintf("已检测到 %d / %d 项 CLI，但缺少 AI 执行引擎（请至少安装 claude / codex / agy / codebuddy 之一）", installed, len(cliStatuses))
	case !larkInstalled:
		cliSt = "warn"
		cliDetail = fmt.Sprintf("已检测到 %d / %d 项 CLI（AI 引擎：%s），缺少 lark-cli", installed, len(cliStatuses), strings.Join(aiInstalled, ", "))
	case installed < len(cliStatuses):
		cliDetail = fmt.Sprintf("核心 CLI 已就绪（%d / %d：lark-cli + %s）", installed, len(cliStatuses), strings.Join(aiInstalled, ", "))
	}
	items = append(items, CheckItem{
		ID: "clis", Name: "6-CLI 全家桶健康度", Status: cliSt,
		Detail: cliDetail,
	})

	// 6. Knowledge orchestration & cloud sync cache
	enabledKB := 0
	for _, k := range cfg.Knowledge {
		if k.Enabled {
			enabledKB++
		}
	}
	kbStat := kbsync.Status(cfg)
	kbSt := "ok"
	kbDetail := fmt.Sprintf("已启用 %d 个知识源（已缓存 %d 篇文档", enabledKB, kbStat.CachedDocCount)
	if kbStat.SyncedAt != "" {
		kbDetail += "，最近同步 " + kbStat.SyncedAt
	}
	kbDetail += "）"
	if enabledKB == 0 {
		kbSt = "warn"
		kbDetail = "暂未启用知识源，可在知识库编排页添加 Lark Wiki/Docx"
	}
	items = append(items, CheckItem{ID: "kb", Name: "Lark 云文档知识库编排", Status: kbSt, Detail: kbDetail})

	// 7. Backup & recovery posture
	bkSt := "ok"
	bkDetail := fmt.Sprintf("逻辑备份已开启（每日 %s，保留 %d 天）", cfg.Backup.Schedule, cfg.Backup.KeepDays)
	if !cfg.Backup.Enabled {
		bkSt = "warn"
		bkDetail = "定时逻辑备份未开启，建议开启以防本地误操作"
	}
	items = append(items, CheckItem{ID: "backup", Name: "定时逻辑备份与灾备", Status: bkSt, Detail: bkDetail})

	// 8. A2A team collaboration & read-only feed group isolation
	tcStat := teamcollab.Status(cfg)
	tcSt := "ok"
	tcDetail := "未启用团队协同（可选：可在知识库与团队协同页接入共享 Base 与只读通气群）"
	if !tcStat.OK {
		tcSt = "fail"
		tcDetail = "隔离/配置校验失败：" + strings.Join(tcStat.Errors, "；")
	} else if tcStat.Configured {
		state := "已启用"
		if !tcStat.Enabled {
			state = "已配置（未启用）"
		}
		cacheNote := "待首次刷新"
		if tcStat.CacheUpdatedAt != "" {
			cacheNote = "黑板缓存 " + tcStat.CacheUpdatedAt
		}
		tcDetail = fmt.Sprintf("%s · 成员 %s（%s）· 通气群只读隔离已通过 · %s", state, tcStat.MemberName, tcStat.HubLabel, cacheNote)
	}
	items = append(items, CheckItem{ID: "team_collab", Name: "A2A 团队通气与黑板隔离", Status: tcSt, Detail: tcDetail})

	passed := 0
	allGreen := true
	for _, it := range items {
		if it.Status == "ok" {
			passed++
		} else if it.Status == "fail" {
			allGreen = false
		}
	}
	return Report{
		AllGreen: allGreen && passed == len(items),
		Passed:   passed,
		Total:    len(items),
		Items:    items,
	}
}

// SendAcceptanceCard sends a live Card 2.0 smoke test message through the requested bot lane.
func SendAcceptanceCard(ctx context.Context, cfg *config.Config, lane, version string) (string, error) {
	chatID := strings.TrimSpace(cfg.OwnerChatID)
	if chatID == "" {
		chatID = strings.TrimSpace(cfg.OwnerOpenID)
	}
	if chatID == "" {
		return "", fmt.Errorf("未配置 owner_chat_id 或 owner_open_id，无法发送验收卡片")
	}
	profile := cfg.CommandBot.Profile
	label := "指挥 Bot（写通道）"
	if lane == "digest" {
		profile = cfg.DigestBot.Profile
		label = "只读日报 Bot（读通道）"
	}
	client := lark.NewCLIClient(cfg.LarkBin, profile)
	return client.SendCard(ctx, chatID, cards.SmokeTestCard(label, version))
}
