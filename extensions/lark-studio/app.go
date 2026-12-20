package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
)

type app struct {
	name       string
	studioHome string
}

type kbEntry struct {
	ID      string   `json:"id"`
	Title   string   `json:"title"`
	Type    string   `json:"type"`
	Token   string   `json:"token"`
	URL     string   `json:"url"`
	Roles   []string `json:"roles"`
	Enabled bool     `json:"enabled"`
	Notes   string   `json:"notes"`
}

type roleModel struct {
	Role     string `json:"role"`
	Label    string `json:"label"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	ReadOnly bool   `json:"read_only"`
}

type studioConfig struct {
	PresetName string `json:"preset_name"`
	CommandBot struct {
		Enabled bool   `json:"enabled"`
		BotName string `json:"bot_name"`
		Domain  string `json:"domain"`
	} `json:"command_bot"`
	DigestBot struct {
		Enabled bool   `json:"enabled"`
		BotName string `json:"bot_name"`
	} `json:"digest_bot"`
	Models struct {
		Mode             string      `json:"mode"`
		AutoFallbackFree bool        `json:"auto_fallback_free"`
		Roles            []roleModel `json:"roles"`
	} `json:"models"`
	Knowledge []kbEntry `json:"knowledge"`
}

type studioState struct {
	Tasks map[string]struct {
		TaskID string `json:"task_id"`
		Title  string `json:"title"`
		Status string `json:"status"`
	} `json:"tasks"`
	TriageItems map[string]struct {
		ID       string `json:"id"`
		Category string `json:"category"`
		Title    string `json:"title"`
		Summary  string `json:"summary"`
		Executed bool   `json:"executed"`
	} `json:"triage_items"`
}

func (a *app) init(_ context.Context, in *ext.Init, _ *ext.Hub) (map[string]any, error) {
	var c struct {
		StudioHome string `json:"studio_home"`
	}
	if err := in.Config(&c); err != nil {
		return nil, err
	}
	if strings.TrimSpace(c.StudioHome) != "" {
		a.studioHome = expandHome(c.StudioHome)
	}
	return nil, nil
}

func (a *app) resolveHome() string {
	if a.studioHome != "" {
		return expandHome(a.studioHome)
	}
	if env := strings.TrimSpace(os.Getenv("PERSONA_LARK_STUDIO_HOME")); env != "" {
		return expandHome(env)
	}
	return expandHome("~/.persona-lark-studio")
}

func (a *app) loadData() (studioConfig, studioState, bool) {
	home := a.resolveHome()
	var cfg studioConfig
	var st studioState
	rawCfg, err := os.ReadFile(filepath.Join(home, "config.json"))
	configured := err == nil && json.Unmarshal(rawCfg, &cfg) == nil
	if cfg.Models.Mode == "" {
		cfg.Models.Mode = "auto"
	}
	if rawSt, err := os.ReadFile(filepath.Join(home, "state.json")); err == nil {
		_ = json.Unmarshal(rawSt, &st)
	}
	return cfg, st, configured
}

type page struct {
	Q    string `json:"q,omitempty"`
	Open string `json:"open,omitempty"`
}

func (a *app) home(_ context.Context, r *ext.UIRequest) (*wire.View, error) {
	var s page
	if err := r.DecodeState(&s); err != nil {
		return nil, err
	}
	cfg, st, configured := a.loadData()
	if s.Open != "" {
		return a.detail(r, s, cfg)
	}

	pendingDecisions := 0
	for _, it := range st.TriageItems {
		if it.Category == "decision" && !it.Executed {
			pendingDecisions++
		}
	}

	kbRows := []wire.Component{}
	qLower := strings.ToLower(strings.TrimSpace(s.Q))
	for _, k := range cfg.Knowledge {
		if !k.Enabled {
			continue
		}
		if qLower != "" && !strings.Contains(strings.ToLower(k.Title+" "+k.Type+" "+strings.Join(k.Roles, " ")), qLower) {
			continue
		}
		sub := fmt.Sprintf("%s · 角色：%s", k.Type, strings.Join(k.Roles, ", "))
		kbRows = append(kbRows, wire.Component{
			Type:     wire.ComponentRow,
			Title:    k.Title,
			Subtitle: sub,
			Icon:     "doc",
			Action:   ext.Open("open:"+k.ID, "", page{Open: k.ID}, k.Title),
		})
	}
	if len(kbRows) == 0 {
		msg := "尚未配置 Lark 知识源，请打开桌面 Studio 向导编排。"
		if qLower != "" {
			msg = "没有匹配「" + s.Q + "」的知识源"
		}
		kbRows = append(kbRows, wire.Component{Type: wire.ComponentEmpty, Title: msg, Icon: "search"})
	}

	botSummary := "双 Bot 未完成初始化"
	if configured {
		cmdLabel := "指挥 Bot"
		if cfg.CommandBot.BotName != "" {
			cmdLabel = cfg.CommandBot.BotName
		}
		digLabel := "只读日报 Bot"
		if cfg.DigestBot.BotName != "" {
			digLabel = cfg.DigestBot.BotName
		}
		botSummary = fmt.Sprintf("%s（写） / %s（只读） · 模板：%s", cmdLabel, digLabel, nonEmpty(cfg.PresetName, "default"))
	}

	v := &wire.View{
		Title: a.name,
		State: ext.EncodeState(s),
		Sections: []wire.Section{
			{
				Items: []wire.Component{
					{
						Type: wire.ComponentStatGrid,
						Stats: []wire.Stat{
							{Label: "路由策略", Value: cfg.Models.Mode},
							{Label: "知识源", Value: fmt.Sprint(len(cfg.Knowledge))},
							{Label: "待拍板", Value: fmt.Sprint(pendingDecisions)},
							{Label: "累计任务", Value: fmt.Sprint(len(st.Tasks))},
						},
					},
					{Type: wire.ComponentText, Text: botSummary},
				},
			},
			{
				Title: "已授权 Lark 知识库",
				Items: kbRows,
			},
		},
	}

	if r.UIVersion >= 3 {
		v.Search = &wire.Search{Placeholder: "按名称、类型或角色搜索知识源", Value: s.Q, Action: wire.Action{ID: "search"}}
	} else {
		v.Sections[0].Items = append(v.Sections[0].Items,
			wire.Component{Type: wire.ComponentField, Name: "q", Label: "搜索知识源", Kind: wire.FieldKindText, Value: s.Q, Placeholder: "名称或角色"},
			wire.Component{Type: wire.ComponentButton, Title: "搜索", Action: &wire.Action{ID: "search", Submit: true}})
	}
	return v, nil
}

func (a *app) detail(r *ext.UIRequest, s page, cfg studioConfig) (*wire.View, error) {
	for _, k := range cfg.Knowledge {
		if k.ID == s.Open {
			mdText := fmt.Sprintf("**%s**\n\n- **类型**：`%s`\n- **Token**：`%s`\n- **授权角色**：%s\n- **说明**：%s",
				k.Title, k.Type, nonEmpty(k.Token, "-"), nonEmpty(strings.Join(k.Roles, " / "), "无"), nonEmpty(k.Notes, "无"))
			items := []wire.Component{{Type: wire.ComponentMarkdown, Text: mdText}}
			if r.UIVersion < 3 {
				items = append(items, wire.Component{Type: wire.ComponentButton, Title: "返回", Action: &wire.Action{ID: "back"}})
			}
			return &wire.View{Title: k.Title, State: ext.EncodeState(s), Sections: []wire.Section{{Items: items}}}, nil
		}
	}
	return &wire.View{Title: "未找到", Sections: []wire.Section{{Items: []wire.Component{{Type: wire.ComponentEmpty, Title: "该知识源已移除"}}}}}, nil
}

func (a *app) homeAction(_ context.Context, r *ext.UIRequest) (*wire.ActionResult, error) {
	var s page
	_ = r.DecodeState(&s)
	switch r.Action {
	case "search":
		s.Q, s.Open = strings.TrimSpace(r.Values["q"]), ""
	case "back":
		s.Open = ""
	}
	r.State = ext.EncodeState(s)
	return nil, nil
}

func (a *app) today(_ context.Context, _ *ext.UIRequest) (*wire.View, error) {
	cfg, st, _ := a.loadData()
	pending := 0
	for _, it := range st.TriageItems {
		if it.Category == "decision" && !it.Executed {
			pending++
		}
	}
	return &wire.View{
		Sections: []wire.Section{{
			Items: []wire.Component{{
				Type: wire.ComponentStatGrid,
				Stats: []wire.Stat{
					{Label: "模型路由", Value: cfg.Models.Mode},
					{Label: "Lark 知识源", Value: fmt.Sprint(len(cfg.Knowledge))},
					{Label: "待拍板", Value: fmt.Sprint(pending)},
				},
			}},
		}},
	}, nil
}

func expandHome(p string) string {
	p = strings.TrimSpace(p)
	if p == "~" || strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil && h != "" {
			if p == "~" {
				return h
			}
			return filepath.Join(h, p[2:])
		}
	}
	return p
}

func nonEmpty(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

func (a *app) mcpNamespace(_ context.Context, method string, raw json.RawMessage) (any, error) {
	if method != "call" {
		return nil, &ext.Error{Code: wire.ErrorCodeUnknownMethod, Message: "不支持的方法：" + method}
	}
	var p wire.MCPToolCallParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &ext.Error{Code: "invalid", Message: "参数格式无效"}
	}
	cfg, st, configured := a.loadData()
	switch string(p.Contribution) {
	case "larkstudio_knowledge_list":
		var args struct {
			Role string `json:"role"`
		}
		if len(p.Args) > 0 {
			_ = json.Unmarshal(p.Args, &args)
		}
		wantRole := strings.ToLower(strings.TrimSpace(args.Role))
		var lines []string
		for _, k := range cfg.Knowledge {
			if !k.Enabled {
				continue
			}
			if wantRole != "" && !hasRole(k.Roles, wantRole) {
				continue
			}
			ref := nonEmpty(k.URL, k.Token)
			lines = append(lines, fmt.Sprintf("- [%s] %s | ref=%s | roles=%s", k.Type, k.Title, ref, strings.Join(k.Roles, ",")))
		}
		if len(lines) == 0 {
			return wire.MCPToolCallResult{Text: "当前角色下没有已授权的 Lark 知识源。"}, nil
		}
		header := "已授权 Lark 知识源清单："
		if wantRole != "" {
			header = fmt.Sprintf("角色 %s 已授权的 Lark 知识源（共 %d 项）：", wantRole, len(lines))
		}
		return wire.MCPToolCallResult{Text: header + "\n" + strings.Join(lines, "\n")}, nil

	case "larkstudio_status":
		pending := 0
		for _, it := range st.TriageItems {
			if it.Category == "decision" && !it.Executed {
				pending++
			}
		}
		text := fmt.Sprintf("Persona Lark Studio 状态：configured=%v, routing_mode=%s, knowledge_sources=%d, pending_decisions=%d, total_tasks=%d",
			configured, cfg.Models.Mode, len(cfg.Knowledge), pending, len(st.Tasks))
		return wire.MCPToolCallResult{Text: text}, nil

	default:
		return nil, &ext.Error{Code: wire.ErrorCodeNoContribution, Message: "未注册的工具：" + string(p.Contribution)}
	}
}

func hasRole(roles []string, want string) bool {
	for _, r := range roles {
		if strings.EqualFold(strings.TrimSpace(r), want) {
			return true
		}
	}
	return false
}
