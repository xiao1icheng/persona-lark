// Author: xiaolicheng
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/accountpool"
	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/models"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/standalone"
)

// ModelSetupReport describes live AI model readiness, installed CLIs, account pool counts, and work roles.
type ModelSetupReport struct {
	Ready               bool                         `json:"ready"`
	Summary             string                       `json:"summary"`
	ExecMode            string                       `json:"exec_mode"`
	RoutingMode         string                       `json:"routing_mode"`
	PrimaryProvider     string                       `json:"primary_provider"`
	StandaloneProviders []string                     `json:"standalone_providers"`
	CLIs                []standalone.ProviderStatus  `json:"clis"`
	AccountTotal        int                          `json:"account_total"`
	AccountHealthy      int                          `json:"account_healthy"`
	ProviderAccounts    map[string]int               `json:"provider_accounts"`
	WorkRolesCount      int                          `json:"work_roles_count"`
	WorkRolesEnabled    int                          `json:"work_roles_enabled"`
	WorkRoles           []config.WorkRole            `json:"work_roles"`
	Message             string                       `json:"message,omitempty"`
}

func runSetupModel(args []string) {
	if err := runSetupModelWithIO(context.Background(), args, os.Stdout); err != nil {
		fatalf("%v", err)
	}
}

func buildModelSetupReport(cfg *config.Config, message string) ModelSetupReport {
	execCfg := cfg.EffectiveExecution()
	clis := standalone.ProbeProviders()
	snap := accountpool.Open(cfg.StudioHome, cfg.EffectiveAccountPools()).SnapshotAll(time.Now().UTC())
	provAcc := map[string]int{}
	for k, ps := range snap.Providers {
		provAcc[k] = ps.Total
	}
	installedCLIs := []string{}
	for _, c := range clis {
		if c.Installed {
			installedCLIs = append(installedCLIs, c.ID)
		}
	}
	primary := ""
	if len(execCfg.StandaloneProviders) > 0 {
		primary = execCfg.StandaloneProviders[0]
	}
	roles := cfg.EffectiveWorkRoles()
	enabledRoles := 0
	for _, r := range roles {
		if r.Enabled {
			enabledRoles++
		}
	}

	ready := len(installedCLIs) > 0 || snap.Total > 0
	summary := ""
	switch {
	case snap.Total > 0 && len(installedCLIs) > 0:
		summary = fmt.Sprintf("已就绪：首选 %s（本地 CLI：%s · 已配账号 %d 个 · %d 个工作角色）",
			displayPrimaryProvider(primary, cfg.Models.Mode), strings.Join(installedCLIs, "/"), snap.Total, enabledRoles)
	case len(installedCLIs) > 0:
		summary = fmt.Sprintf("已检测到本地 CLI（%s），首选 %s；如需多号轮转或 API Key 可在此补充配置",
			strings.Join(installedCLIs, "/"), displayPrimaryProvider(primary, cfg.Models.Mode))
	case snap.Total > 0:
		summary = fmt.Sprintf("已加密保存 %d 个模型账号（首选 %s）；请确认本机已安装对应的 CLI（如 claude / codex / agy）",
			snap.Total, displayPrimaryProvider(primary, cfg.Models.Mode))
	default:
		summary = "尚未检测到可用 AI 模型 CLI 或 API Key，请选择首选模型并登录 CLI 或填写 API Key"
	}

	return ModelSetupReport{
		Ready:               ready,
		Summary:             summary,
		ExecMode:            execCfg.Mode,
		RoutingMode:         cfg.Models.Mode,
		PrimaryProvider:     primary,
		StandaloneProviders: execCfg.StandaloneProviders,
		CLIs:                clis,
		AccountTotal:        snap.Total,
		AccountHealthy:      snap.Healthy,
		ProviderAccounts:    provAcc,
		WorkRolesCount:      len(roles),
		WorkRolesEnabled:    enabledRoles,
		WorkRoles:           roles,
		Message:             message,
	}
}

func displayPrimaryProvider(primary, routingMode string) string {
	switch strings.ToLower(strings.TrimSpace(primary)) {
	case "codex":
		return "Codex"
	case "claude":
		return "Claude"
	case "agy", "gemini":
		return "Gemini (AGY)"
	case "glm":
		return "智谱 GLM"
	case "codebuddy":
		return "CodeBuddy"
	}
	if routingMode != "" {
		return routingMode
	}
	return "auto"
}

func reorderStandaloneProviders(current []string, primary string) []string {
	norm := strings.ToLower(strings.TrimSpace(primary))
	if norm == "gemini" {
		norm = "agy"
	}
	valid := map[string]bool{"codex": true, "agy": true, "claude": true, "glm": true, "codebuddy": true}
	if !valid[norm] {
		return current
	}
	base := current
	if len(base) == 0 {
		base = []string{"codex", "agy", "claude", "glm", "codebuddy"}
	}
	out := []string{norm}
	seen := map[string]bool{norm: true}
	for _, p := range base {
		p = strings.ToLower(strings.TrimSpace(p))
		if valid[p] && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, fallback := range []string{"codex", "agy", "claude", "glm", "codebuddy"} {
		if !seen[fallback] {
			seen[fallback] = true
			out = append(out, fallback)
		}
	}
	return out
}

func runSetupModelWithIO(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("setup-model", flag.ContinueOnError)
	fs.SetOutput(out)
	home := fs.String("home", "", "Persona Lark 数据目录（默认 ~/.persona-lark，兼容 ~/.persona-lark-studio）")
	statusOnly := fs.Bool("status", false, "仅查询当前模型与 CLI 就绪状态，不修改配置")
	asJSON := fs.Bool("json", false, "以 JSON 格式输出")
	execMode := fs.String("exec-mode", "", "执行引擎模式：standalone | auto_fallback | persona")
	routingMode := fs.String("routing-mode", "", "多角色路由模式：auto | codex | claude | agy")
	primaryProvider := fs.String("primary-provider", "", "首选 AI 模型引擎：codex | claude | agy | glm | codebuddy")
	provider := fs.String("provider", "", "要写入 API Key 的模型平台：codex | claude | gemini | glm")
	apiKeyEnv := fs.String("api-key-env", "", "读取 API Key 的环境变量名（写入系统加密保险箱，绝不明文落盘）")
	baseURL := fs.String("base-url", "", "可选自定义 API Base URL（智谱 GLM 默认 https://open.bigmodel.cn/api/anthropic）")
	modelName := fs.String("model", "", "可选自定义模型名")
	label := fs.String("label", "", "可选账号备注名")
	rolePreset := fs.String("role-preset", "", "切换工作角色团队规模预设：minimal | standard | high")
	scaleRole := fs.String("scale-role", "", "按工种一键 +1 扩容工作角色：pm | design | dev | review | fast | custom")
	addTemplate := fs.String("add-template", "", "一键按模板新增专项工作角色：qa | dba | ops | doc | office | oncall")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, vault, st := loadCore(*home)
	if *statusOnly {
		rep := buildModelSetupReport(cfg, "")
		return writeModelSetupReport(out, rep, *asJSON)
	}

	var notes []string
	changed := false

	if m := strings.ToLower(strings.TrimSpace(*execMode)); m != "" {
		switch m {
		case "standalone", "auto_fallback", "persona":
		default:
			return fmt.Errorf("无效执行模式 %q（仅支持 standalone / auto_fallback / persona）", m)
		}
		ec := cfg.EffectiveExecution()
		ec.Mode = m
		cfg.Execution = &ec
		changed = true
		notes = append(notes, "执行模式="+m)
	}

	if p := strings.ToLower(strings.TrimSpace(*primaryProvider)); p != "" {
		if p == "gemini" {
			p = "agy"
		}
		switch p {
		case "codex", "claude", "agy", "glm", "codebuddy":
		default:
			return fmt.Errorf("无效首选模型 %q（仅支持 codex / claude / agy / glm / codebuddy）", p)
		}
		ec := cfg.EffectiveExecution()
		ec.StandaloneProviders = reorderStandaloneProviders(ec.StandaloneProviders, p)
		cfg.Execution = &ec
		changed = true
		notes = append(notes, "首选模型="+displayPrimaryProvider(p, cfg.Models.Mode))
		// Align routing mode when user did not explicitly specify --routing-mode.
		if strings.TrimSpace(*routingMode) == "" {
			switch p {
			case "codex", "claude", "agy":
				_ = models.SwitchMode(&cfg.Models, p)
			case "glm":
				_ = models.SwitchMode(&cfg.Models, "claude")
			}
		}
	}

	if rm := strings.ToLower(strings.TrimSpace(*routingMode)); rm != "" {
		if err := models.SwitchMode(&cfg.Models, rm); err != nil {
			return err
		}
		changed = true
		notes = append(notes, "路由模式="+rm)
	}

	if envName := strings.TrimSpace(*apiKeyEnv); envName != "" {
		apiKey := strings.TrimSpace(os.Getenv(envName))
		if apiKey == "" {
			return fmt.Errorf("环境变量 %s 为空，未读取到 API Key", envName)
		}
		normProv := config.NormalizePoolProvider(*provider)
		if normProv == "" && strings.TrimSpace(*primaryProvider) != "" {
			normProv = config.NormalizePoolProvider(*primaryProvider)
		}
		if normProv == "" {
			return errors.New("写入 API Key 时请指定 --provider（codex | claude | gemini | glm）")
		}
		pcfg := cfg.EffectiveProviderPool(normProv)
		accID := normProv + "-primary"
		lbl := strings.TrimSpace(*label)
		if lbl == "" {
			lbl = accountpool.ProviderDisplayName(normProv) + " · 主账号"
		}
		secretKey := fmt.Sprintf("pool_%s_%s_key", normProv, accID)
		if err := vault.Set(secretKey, apiKey); err != nil {
			return fmt.Errorf("写入加密保险箱失败：%w", err)
		}
		bURL := strings.TrimSpace(*baseURL)
		if normProv == "glm" && bURL == "" {
			bURL = accountpool.DefaultGLMBaseURL
		}
		entry := config.ProviderAccountConfig{
			ID:        accID,
			Label:     lbl,
			SecretKey: secretKey,
			BaseURL:   bURL,
			Model:     strings.TrimSpace(*modelName),
			Priority:  1,
			Enabled:   true,
		}
		replaced := false
		for i := range pcfg.Accounts {
			if pcfg.Accounts[i].ID == accID {
				pcfg.Accounts[i] = entry
				replaced = true
				break
			}
		}
		if !replaced {
			pcfg.Accounts = append([]config.ProviderAccountConfig{entry}, pcfg.Accounts...)
		}
		cfg.SetProviderPool(normProv, pcfg)
		changed = true
		notes = append(notes, fmt.Sprintf("已加密写入 %s API Key", accountpool.ProviderDisplayName(normProv)))
	}

	var syncedRoles []config.WorkRole
	if rp := strings.TrimSpace(*rolePreset); rp != "" {
		roles, err := config.WorkRolePreset(rp)
		if err != nil {
			return err
		}
		cfg.WorkRoles = roles
		syncedRoles = append(syncedRoles, roles...)
		changed = true
		notes = append(notes, fmt.Sprintf("团队预设=%s(%d角色)", rp, len(roles)))
	}

	if sg := strings.TrimSpace(*scaleRole); sg != "" {
		scaled := cfg.NextScaledWorkRole(sg)
		if err := cfg.UpsertWorkRole(scaled); err != nil {
			return err
		}
		syncedRoles = append(syncedRoles, scaled)
		changed = true
		notes = append(notes, fmt.Sprintf("已扩容角色=@%s", scaled.ID))
	}

	if tpl := strings.ToLower(strings.TrimSpace(*addTemplate)); tpl != "" {
		var chosen *config.WorkRole
		for _, t := range config.WorkRoleTemplates() {
			if t.ID == tpl {
				cp := t
				chosen = &cp
				break
			}
		}
		if chosen == nil {
			return fmt.Errorf("不支持的模板 %q（支持 qa / dba / ops / doc / office / oncall）", tpl)
		}
		if _, exists := cfg.FindWorkRole(chosen.ID); exists {
			base := chosen.ID
			for i := 2; i <= 32; i++ {
				cand := fmt.Sprintf("%s%d", base, i)
				if _, taken := cfg.FindWorkRole(cand); !taken {
					chosen.ID = cand
					chosen.DisplayName = strings.ReplaceAll(chosen.DisplayName, "@"+base, "@"+cand)
					break
				}
			}
		}
		if err := cfg.UpsertWorkRole(*chosen); err != nil {
			return err
		}
		syncedRoles = append(syncedRoles, *chosen)
		changed = true
		notes = append(notes, fmt.Sprintf("已新增模板角色=@%s", chosen.ID))
	}

	msg := "模型配置未变更"
	if changed {
		if _, err := config.Save(cfg); err != nil {
			return fmt.Errorf("保存模型配置失败：%w", err)
		}
		// Best-effort sync to live Persona Hub if reachable.
		if pc, err := persona.NewFromConfig(cfg); err == nil {
			if strings.TrimSpace(*routingMode) != "" {
				_, _, _ = pc.SyncRoleModelsToPersona(ctx, cfg.Models.Roles)
			}
			for _, wr := range syncedRoles {
				_, _ = pc.UpsertModelRoleToPersona(ctx, wr)
			}
		}
		msg = "已保存：" + strings.Join(notes, "，")
		_ = st.AddAudit("setup_model", msg)
	}

	rep := buildModelSetupReport(cfg, msg)
	return writeModelSetupReport(out, rep, *asJSON)
}

func writeModelSetupReport(out io.Writer, rep ModelSetupReport, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	if rep.Message != "" {
		fmt.Fprintln(out, rep.Message)
	}
	fmt.Fprintf(out, "AI 模型状态：%s\n", rep.Summary)
	fmt.Fprintf(out, "执行模式：%s | 路由模式：%s | 优先顺序：%s\n",
		rep.ExecMode, rep.RoutingMode, strings.Join(rep.StandaloneProviders, " → "))
	fmt.Fprintf(out, "工作角色：已启用 %d / 共 %d 个\n", rep.WorkRolesEnabled, rep.WorkRolesCount)
	return nil
}
