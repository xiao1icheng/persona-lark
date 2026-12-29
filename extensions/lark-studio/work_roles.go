// Author: xiaolicheng
package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
)

type studioWorkRole struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Group       string `json:"group"`
	Provider    string `json:"provider"`
	Launcher    string `json:"launcher,omitempty"`
	Model       string `json:"model,omitempty"`
	Effort      string `json:"effort,omitempty"`
	ReadOnly    bool   `json:"read_only,omitempty"`
	Worktree    bool   `json:"worktree,omitempty"`
	Enabled     bool   `json:"enabled"`
	Description string `json:"description,omitempty"`
	Prompt      string `json:"prompt,omitempty"`
	Protected   bool   `json:"protected,omitempty"`
	InPersona   bool   `json:"in_persona,omitempty"`
}

type studioWorkRolesResponse struct {
	OK            bool             `json:"ok"`
	Error         string           `json:"error"`
	Message       string           `json:"message"`
	Roles         []studioWorkRole `json:"roles"`
	Templates     []studioWorkRole `json:"templates"`
	EnabledCount  int              `json:"enabled_count"`
	TotalCount    int              `json:"total_count"`
	MaxConcurrent int              `json:"max_concurrent"`
	CapacityHint  string           `json:"capacity_hint"`
	PersonaOnline bool             `json:"persona_online"`
	PersonaSynced bool             `json:"persona_synced"`
}

func workRoleGroupTitle(g string) string {
	switch strings.ToLower(strings.TrimSpace(g)) {
	case "pm":
		return "产品"
	case "design":
		return "设计"
	case "dev":
		return "研发"
	case "review":
		return "对抗审核"
	case "fast":
		return "快手只读"
	default:
		return "自定义专项"
	}
}

func (a *app) workRolesTabSections(ctx context.Context, r *ext.UIRequest, s accountPoolState) ([]wire.Section, *studioWorkRolesResponse) {
	var wrResp studioWorkRolesResponse
	if err := a.callStudioAPI(ctx, http.MethodGet, "/api/work-roles", nil, &wrResp); err != nil {
		return []wire.Section{{
			Title: "工作角色团队",
			Items: []wire.Component{
				{Type: wire.ComponentEmpty, Title: "读取工作角色列表失败", Subtitle: err.Error(), Icon: "warning"},
				{Type: wire.ComponentButton, Title: "刷新重试", Action: &wire.Action{ID: "refresh"}},
			},
		}}, nil
	}

	syncLabel := "仅本地（独立模式）"
	syncTone := wire.ToneNeutral
	if wrResp.PersonaOnline {
		syncLabel = "双向同步在线"
		syncTone = wire.TonePositive
	}
	summaryItems := []wire.Component{
		{
			Type: wire.ComponentStatGrid,
			Stats: []wire.Stat{
				{Label: "启用角色", Value: fmt.Sprintf("%d/%d", wrResp.EnabledCount, wrResp.TotalCount), Tone: wire.TonePositive},
				{Label: "并发槽位", Value: fmt.Sprint(wrResp.MaxConcurrent)},
				{Label: "Persona 同步", Value: syncLabel, Tone: syncTone},
			},
		},
		{
			Type:  wire.ComponentText,
			Style: wire.TextStyleSecondary,
			Text:  "可自由增删、启停或一键扩容任意工作角色。新增 @dev5 / @qa / @dba 后，飞书直接发 /dev5 或 /qa、任务队列下拉及 Persona 总管都会立刻生效。",
		},
	}
	if strings.TrimSpace(wrResp.CapacityHint) != "" {
		summaryItems = append(summaryItems, wire.Component{
			Type:  wire.ComponentText,
			Style: wire.TextStyleSecondary,
			Text:  "💡 " + wrResp.CapacityHint,
		})
	}

	// Quick scale & templates section
	quickItems := []wire.Component{
		{
			Type:     wire.ComponentRow,
			Key:      "wr_scale_dev",
			Title:    "+ 新增 1 位技术开发（自动异构配模）",
			Subtitle: "自动顺延编号（如 @dev5/@dev6），开启独立 worktree 隔离并交替匹配 Gemini/Codex",
			Icon:     "plus",
			Action:   &wire.Action{ID: "wr_scale:dev"},
		},
		{
			Type:     wire.ComponentRow,
			Key:      "wr_scale_review",
			Title:    "+ 新增 1 位对抗审核（硬只读）",
			Subtitle: "自动顺延编号（如 @review3），默认只读终审并交替匹配异构模型",
			Icon:     "shield",
			Action:   &wire.Action{ID: "wr_scale:review"},
		},
		{
			Type:     wire.ComponentRow,
			Key:      "wr_tpl_qa",
			Title:    "+ 专项模板：测试验收 (@qa)",
			Subtitle: "端到端验收、对抗反例与自动化测试补齐",
			Icon:     "check",
			Action:   &wire.Action{ID: "wr_tpl:qa"},
		},
		{
			Type:     wire.ComponentRow,
			Key:      "wr_tpl_dba",
			Title:    "+ 专项模板：数据库核查 (@dba · 只读)",
			Subtitle: "SQL 审校、表结构与锁表回滚风险评估",
			Icon:     "code",
			Action:   &wire.Action{ID: "wr_tpl:dba"},
		},
		{
			Type:     wire.ComponentRow,
			Key:      "wr_tpl_ops",
			Title:    "+ 专项模板：运维发版 (@ops · 只读)",
			Subtitle: "SOP 核对、日志排障与环境体检",
			Icon:     "settings",
			Action:   &wire.Action{ID: "wr_tpl:ops"},
		},
		{
			Type:     wire.ComponentRow,
			Key:      "wr_tpl_doc",
			Title:    "+ 专项模板：文档汇报 (@doc)",
			Subtitle: "验收手册、周报与技术方案整理",
			Icon:     "list",
			Action:   &wire.Action{ID: "wr_tpl:doc"},
		},
		{
			Type:     wire.ComponentRow,
			Key:      "wr_tpl_office",
			Title:    "+ 专项模板：办公与表格 (@office)",
			Subtitle: "Excel/Word/PPT/PDF 办公文档、报价单与数据汇总整理",
			Icon:     "list",
			Action:   &wire.Action{ID: "wr_tpl:office"},
		},
		{
			Type:     wire.ComponentRow,
			Key:      "wr_tpl_oncall",
			Title:    "+ 专项模板：排障值守 (@oncall · 只读)",
			Subtitle: "线上告警分析、日志定位与故障只读排查",
			Icon:     "bell",
			Action:   &wire.Action{ID: "wr_tpl:oncall"},
		},
		{
			Type:   wire.ComponentButton,
			Title:  "应用高配 13 人团队预设（6技术+3审核+QA）",
			Action: &wire.Action{ID: "wr_preset:high", Confirm: "确认切换为高配 13 人团队预设？（将重置为 6 技术 + 1 产品 + 1 设计 + 3 审核 + 1 测试 + 1 快手，并同步 Persona）"},
		},
		{
			Type:   wire.ComponentButton,
			Title:  "恢复标准 9 人预设（4技术+2审核）",
			Action: &wire.Action{ID: "wr_preset:standard", Confirm: "确认恢复标准 9 人默认预设？"},
		},
		{
			Type:   wire.ComponentButton,
			Title:  "立即与 Persona Hub 双向同步",
			Action: &wire.Action{ID: "wr_sync"},
		},
	}

	// Active role list
	roleItems := make([]wire.Component, 0, len(wrResp.Roles)+1)
	for _, role := range wrResp.Roles {
		badge := &wire.Badge{Text: "启用", Tone: wire.TonePositive}
		if !role.Enabled {
			badge = &wire.Badge{Text: "已暂停", Tone: wire.ToneNeutral}
		} else if role.ReadOnly {
			badge = &wire.Badge{Text: "只读", Tone: wire.ToneCaution}
		}
		subParts := []string{
			"@" + role.ID,
			workRoleGroupTitle(role.Group),
			nonEmpty(role.Launcher, role.Provider),
		}
		if role.Model != "" {
			subParts = append(subParts, role.Model)
		}
		if role.Worktree {
			subParts = append(subParts, "worktree")
		}
		if role.InPersona {
			subParts = append(subParts, "已同步Persona")
		}
		detailState := accountPoolState{PageTab: "roles", Tab: s.Tab, AddMode: s.AddMode, OpenRole: role.ID}
		row := wire.Component{
			Type:     wire.ComponentRow,
			Key:      "wr_item:" + role.ID,
			Title:    nonEmpty(role.DisplayName, "@"+role.ID),
			Subtitle: strings.Join(subParts, " · "),
			Icon:     "person",
			Badge:    badge,
			Action:   ext.Open("wr_open:"+role.ID, "", detailState, nonEmpty(role.DisplayName, "@"+role.ID)),
		}
		if r.UIVersion >= 6 && !role.Protected {
			toggleLbl := "暂停"
			if !role.Enabled {
				toggleLbl = "启用"
			}
			row.Actions = []wire.RowAction{
				{Title: toggleLbl, Swipe: true, Action: wire.Action{ID: "wr_toggle:" + role.ID}},
				{Title: "删除", Role: wire.ButtonRoleDestructive, Action: wire.Action{ID: "wr_delete:" + role.ID, Confirm: "确认删除工作角色 @" + role.ID + "？（若 Persona 在线将同步移除）"}},
			}
		}
		roleItems = append(roleItems, row)
	}
	if len(roleItems) == 0 {
		roleItems = append(roleItems, wire.Component{
			Type:  wire.ComponentEmpty,
			Title: "暂无工作角色，可在上方一键新增或应用预设。",
			Icon:  "person",
		})
	}

	// Custom create form
	createItems := []wire.Component{
		{Type: wire.ComponentField, Name: "wr_id", Label: "角色代号（全小写，如 dev5 / sec / arch）", Kind: wire.FieldKindText, Placeholder: "建好后飞书直接发 /dev5 即可派活"},
		{Type: wire.ComponentField, Name: "wr_name", Label: "显示名称", Kind: wire.FieldKindText, Placeholder: "例如：安全审计 / 技术 5 (Claude)"},
		{
			Type:  wire.ComponentField,
			Name:  "wr_group",
			Label: "所属工种组",
			Kind:  wire.FieldKindChoice,
			Value: "dev",
			Choices: []wire.Choice{
				{Value: "dev", Title: "研发（默认独立 worktree）"},
				{Value: "review", Title: "对抗审核（默认硬只读）"},
				{Value: "pm", Title: "产品"},
				{Value: "design", Title: "设计"},
				{Value: "fast", Title: "快手只读"},
				{Value: "custom", Title: "自定义专项"},
			},
		},
		{
			Type:  wire.ComponentField,
			Name:  "wr_provider",
			Label: "首选模型引擎",
			Kind:  wire.FieldKindChoice,
			Value: "agy",
			Choices: []wire.Choice{
				{Value: "agy", Title: "Gemini (AGY)"},
				{Value: "codex", Title: "Codex"},
				{Value: "claude", Title: "Claude"},
				{Value: "glm", Title: "智谱 GLM"},
				{Value: "codebuddy", Title: "CodeBuddy"},
			},
		},
		{Type: wire.ComponentField, Name: "wr_launcher", Label: "Persona Launcher（选填，如 agy@backup1 / codex-second）", Kind: wire.FieldKindText, Placeholder: "留空自动使用所选引擎默认 Launcher"},
		{Type: wire.ComponentField, Name: "wr_model", Label: "指定模型名（选填）", Kind: wire.FieldKindText, Placeholder: "如 gemini-4-neon-high / gpt-6.3-astra / claude-sonnet"},
		{
			Type:  wire.ComponentField,
			Name:  "wr_readonly",
			Label: "权限约束",
			Kind:  wire.FieldKindChoice,
			Value: "auto",
			Choices: []wire.Choice{
				{Value: "auto", Title: "按工种默认（审核/快手只读，研发可写）"},
				{Value: "true", Title: "严格只读（禁止改代码）"},
				{Value: "false", Title: "允许工作区读写"},
			},
		},
		{
			Type:  wire.ComponentField,
			Name:  "wr_worktree",
			Label: "独立 git worktree 隔离",
			Kind:  wire.FieldKindChoice,
			Value: "auto",
			Choices: []wire.Choice{
				{Value: "auto", Title: "按工种默认（研发开启）"},
				{Value: "true", Title: "开启独立 worktree"},
				{Value: "false", Title: "不创建独立 worktree"},
			},
		},
		{Type: wire.ComponentField, Name: "wr_prompt", Label: "职责说明 / Prompt（选填，留空套用工种模板）", Kind: wire.FieldKindMultiline, Placeholder: "写明该角色负责什么、边界是什么"},
		{Type: wire.ComponentButton, Title: "保存自定义角色（并同步 Persona）", Action: &wire.Action{ID: "wr_create", Submit: true}},
	}

	return []wire.Section{
		{Title: "虚拟团队总览", Items: summaryItems},
		{Title: "一键扩容与专项模板", Items: quickItems},
		{Title: fmt.Sprintf("全部工作角色（%d 个）", len(wrResp.Roles)), Items: roleItems},
		{Title: "新建自定义工作角色", Items: createItems},
	}, &wrResp
}

func (a *app) workRoleDetailView(ctx context.Context, r *ext.UIRequest, s accountPoolState) (*wire.View, error) {
	var wrResp studioWorkRolesResponse
	if err := a.callStudioAPI(ctx, http.MethodGet, "/api/work-roles", nil, &wrResp); err != nil {
		return &wire.View{
			Title:    "角色详情",
			State:    ext.EncodeState(s),
			NoCache:  true,
			Sections: []wire.Section{backendErrorSection(err, "连接本地后台", err.Error(), "refresh")},
		}, nil
	}
	var target *studioWorkRole
	for i := range wrResp.Roles {
		if strings.EqualFold(wrResp.Roles[i].ID, s.OpenRole) {
			cp := wrResp.Roles[i]
			target = &cp
			break
		}
	}
	if target == nil {
		items := []wire.Component{{Type: wire.ComponentEmpty, Title: "未找到该工作角色 @" + s.OpenRole, Icon: "info"}}
		if r.UIVersion < 3 {
			items = append(items, wire.Component{Type: wire.ComponentButton, Title: "返回列表", Action: &wire.Action{ID: "back"}})
		}
		return &wire.View{Title: "角色详情", State: ext.EncodeState(s), NoCache: true, Sections: []wire.Section{{Items: items}}}, nil
	}

	roVal := "false"
	if target.ReadOnly {
		roVal = "true"
	}
	wtVal := "false"
	if target.Worktree {
		wtVal = "true"
	}
	enVal := "false"
	if target.Enabled {
		enVal = "true"
	}

	items := []wire.Component{
		{Type: wire.ComponentText, Text: fmt.Sprintf("角色代号：@%s（飞书可直接发 `/%s <指令>` 派活）", target.ID, target.ID)},
		{Type: wire.ComponentField, Name: "wr_name", Label: "显示名称", Kind: wire.FieldKindText, Value: target.DisplayName},
		{
			Type:  wire.ComponentField,
			Name:  "wr_group",
			Label: "所属工种组",
			Kind:  wire.FieldKindChoice,
			Value: nonEmpty(target.Group, "custom"),
			Choices: []wire.Choice{
				{Value: "pm", Title: "产品"},
				{Value: "design", Title: "设计"},
				{Value: "dev", Title: "研发"},
				{Value: "review", Title: "对抗审核"},
				{Value: "fast", Title: "快手只读"},
				{Value: "custom", Title: "自定义专项"},
			},
		},
		{
			Type:  wire.ComponentField,
			Name:  "wr_provider",
			Label: "首选模型引擎",
			Kind:  wire.FieldKindChoice,
			Value: nonEmpty(target.Provider, "agy"),
			Choices: []wire.Choice{
				{Value: "agy", Title: "Gemini (AGY)"},
				{Value: "codex", Title: "Codex"},
				{Value: "claude", Title: "Claude"},
				{Value: "glm", Title: "智谱 GLM"},
				{Value: "codebuddy", Title: "CodeBuddy"},
			},
		},
		{Type: wire.ComponentField, Name: "wr_launcher", Label: "Persona Launcher（选填）", Kind: wire.FieldKindText, Value: target.Launcher},
		{Type: wire.ComponentField, Name: "wr_model", Label: "指定模型名（选填）", Kind: wire.FieldKindText, Value: target.Model},
		{
			Type:  wire.ComponentField,
			Name:  "wr_enabled",
			Label: "启用状态",
			Kind:  wire.FieldKindChoice,
			Value: enVal,
			Choices: []wire.Choice{
				{Value: "true", Title: "启用"},
				{Value: "false", Title: "暂停（保留配置）"},
			},
		},
		{
			Type:  wire.ComponentField,
			Name:  "wr_readonly",
			Label: "权限约束",
			Kind:  wire.FieldKindChoice,
			Value: roVal,
			Choices: []wire.Choice{
				{Value: "true", Title: "严格只读"},
				{Value: "false", Title: "允许工作区读写"},
			},
		},
		{
			Type:  wire.ComponentField,
			Name:  "wr_worktree",
			Label: "独立 git worktree 隔离",
			Kind:  wire.FieldKindChoice,
			Value: wtVal,
			Choices: []wire.Choice{
				{Value: "true", Title: "开启独立 worktree"},
				{Value: "false", Title: "不创建独立 worktree"},
			},
		},
		{Type: wire.ComponentField, Name: "wr_desc", Label: "简短路由简介", Kind: wire.FieldKindText, Value: target.Description},
		{Type: wire.ComponentField, Name: "wr_prompt", Label: "职责说明 / Prompt", Kind: wire.FieldKindMultiline, Value: target.Prompt},
		{Type: wire.ComponentButton, Title: "保存修改（并同步 Persona）", Action: &wire.Action{ID: "wr_save_detail", Submit: true}},
	}
	if !target.Protected {
		items = append(items, wire.Component{
			Type:   wire.ComponentButton,
			Title:  "删除此角色",
			Role:   wire.ButtonRoleDestructive,
			Action: &wire.Action{ID: "wr_delete_detail", Confirm: "确认删除工作角色 @" + target.ID + "？（若 Persona 在线将同步移除）"},
		})
	}
	if r.UIVersion < 3 {
		items = append(items, wire.Component{Type: wire.ComponentButton, Title: "返回角色列表", Action: &wire.Action{ID: "back"}})
	}
	return &wire.View{
		Title:    nonEmpty(target.DisplayName, "@"+target.ID),
		State:    ext.EncodeState(s),
		NoCache:  true,
		Sections: []wire.Section{{Title: "编辑工作角色", Items: items}},
	}, nil
}

func (a *app) handleWorkRoleAction(ctx context.Context, r *ext.UIRequest, s *accountPoolState) (handled bool, toast string, pop bool) {
	act := r.Action
	switch {
	case strings.HasPrefix(act, "wr_open:"):
		s.OpenRole = strings.TrimPrefix(act, "wr_open:")
		s.PageTab = "roles"
		return true, "", false

	case strings.HasPrefix(act, "wr_scale:"):
		grp := strings.TrimPrefix(act, "wr_scale:")
		var resp studioWorkRolesResponse
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/work-roles", map[string]any{
			"action": "scale",
			"group":  grp,
		}, &resp); err != nil {
			return true, "扩容失败：" + err.Error(), false
		}
		return true, nonEmpty(resp.Message, "已扩容新增角色"), false

	case strings.HasPrefix(act, "wr_tpl:"):
		tpl := strings.TrimPrefix(act, "wr_tpl:")
		var resp studioWorkRolesResponse
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/work-roles", map[string]any{
			"action":   "template",
			"template": tpl,
		}, &resp); err != nil {
			return true, "添加模板失败：" + err.Error(), false
		}
		return true, nonEmpty(resp.Message, "已按模板添加角色"), false

	case strings.HasPrefix(act, "wr_preset:"):
		preset := strings.TrimPrefix(act, "wr_preset:")
		var resp studioWorkRolesResponse
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/work-roles", map[string]any{
			"action": "preset",
			"preset": preset,
		}, &resp); err != nil {
			return true, "切换预设失败：" + err.Error(), false
		}
		return true, nonEmpty(resp.Message, "已应用团队预设"), false

	case act == "wr_sync":
		var resp studioWorkRolesResponse
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/work-roles", map[string]any{"action": "sync"}, &resp); err != nil {
			return true, "同步失败：" + err.Error(), false
		}
		return true, nonEmpty(resp.Message, "同步完成"), false

	case strings.HasPrefix(act, "wr_toggle:"):
		id := strings.TrimPrefix(act, "wr_toggle:")
		var resp studioWorkRolesResponse
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/work-roles", map[string]any{
			"action": "toggle",
			"id":     id,
		}, &resp); err != nil {
			return true, "切换启停失败：" + err.Error(), false
		}
		return true, nonEmpty(resp.Message, "已更新角色状态"), false

	case strings.HasPrefix(act, "wr_delete:"):
		id := strings.TrimPrefix(act, "wr_delete:")
		var resp studioWorkRolesResponse
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/work-roles", map[string]any{
			"action": "delete",
			"id":     id,
		}, &resp); err != nil {
			return true, "删除失败：" + err.Error(), false
		}
		return true, nonEmpty(resp.Message, "已删除角色"), false

	case act == "wr_create":
		id := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(r.Values["wr_id"]), "@"))
		if id == "" {
			return true, "请填写角色代号（如 dev5 / qa）", false
		}
		grp := nonEmpty(strings.TrimSpace(r.Values["wr_group"]), "custom")
		ro := grp == "review" || grp == "fast"
		if v := strings.TrimSpace(r.Values["wr_readonly"]); v == "true" {
			ro = true
		} else if v == "false" {
			ro = false
		}
		wt := grp == "dev"
		if v := strings.TrimSpace(r.Values["wr_worktree"]); v == "true" {
			wt = true
		} else if v == "false" {
			wt = false
		}
		role := studioWorkRole{
			ID:          id,
			DisplayName: nonEmpty(strings.TrimSpace(r.Values["wr_name"]), "@"+id),
			Group:       grp,
			Provider:    nonEmpty(strings.TrimSpace(r.Values["wr_provider"]), "agy"),
			Launcher:    strings.TrimSpace(r.Values["wr_launcher"]),
			Model:       strings.TrimSpace(r.Values["wr_model"]),
			ReadOnly:    ro,
			Worktree:    wt,
			Enabled:     true,
			Prompt:      strings.TrimSpace(r.Values["wr_prompt"]),
		}
		var resp studioWorkRolesResponse
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/work-roles", map[string]any{
			"action": "upsert",
			"role":   role,
		}, &resp); err != nil {
			return true, "创建角色失败：" + err.Error(), false
		}
		return true, nonEmpty(resp.Message, "已创建工作角色"), false

	case act == "wr_save_detail":
		if s.OpenRole == "" {
			return true, "缺少角色代号", false
		}
		role := studioWorkRole{
			ID:          s.OpenRole,
			DisplayName: nonEmpty(strings.TrimSpace(r.Values["wr_name"]), "@"+s.OpenRole),
			Group:       nonEmpty(strings.TrimSpace(r.Values["wr_group"]), "custom"),
			Provider:    nonEmpty(strings.TrimSpace(r.Values["wr_provider"]), "agy"),
			Launcher:    strings.TrimSpace(r.Values["wr_launcher"]),
			Model:       strings.TrimSpace(r.Values["wr_model"]),
			Enabled:     strings.TrimSpace(r.Values["wr_enabled"]) != "false",
			ReadOnly:    strings.TrimSpace(r.Values["wr_readonly"]) == "true",
			Worktree:    strings.TrimSpace(r.Values["wr_worktree"]) == "true",
			Description: strings.TrimSpace(r.Values["wr_desc"]),
			Prompt:      strings.TrimSpace(r.Values["wr_prompt"]),
		}
		var resp studioWorkRolesResponse
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/work-roles", map[string]any{
			"action": "upsert",
			"role":   role,
		}, &resp); err != nil {
			return true, "保存失败：" + err.Error(), false
		}
		return true, nonEmpty(resp.Message, "已保存修改"), false

	case act == "wr_delete_detail":
		if s.OpenRole == "" {
			return true, "缺少角色代号", false
		}
		var resp studioWorkRolesResponse
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/work-roles", map[string]any{
			"action": "delete",
			"id":     s.OpenRole,
		}, &resp); err != nil {
			return true, "删除失败：" + err.Error(), false
		}
		s.OpenRole = ""
		return true, nonEmpty(resp.Message, "已删除工作角色"), true
	}
	return false, "", false
}
