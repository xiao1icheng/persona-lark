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
	Outbox map[string]struct {
		ID    string `json:"id"`
		State string `json:"state"`
	} `json:"outbox"`
}

type studioInbox struct {
	Paused    bool `json:"Paused"`
	GroupAtMe bool `json:"GroupAtMe"`
	Drafts    map[string]struct {
		Status string `json:"Status"`
	} `json:"Drafts"`
}

type localKBChunk struct {
	Path    string `json:"path"`
	Title   string `json:"title"`
	Heading string `json:"heading"`
	Snippet string `json:"snippet"`
}

type localKBIndex struct {
	Files map[string]struct {
		Chunks []localKBChunk `json:"chunks"`
	} `json:"files"`
}

type studioMetrics struct {
	PendingDrafts  int
	OutboxPending  int
	LocalKBChunks  int
	GroupAtMe      bool
	InboxPaused    bool
	IndexedChunks  []localKBChunk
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

func (a *app) loadData() (studioConfig, studioState, studioMetrics, bool) {
	home := a.resolveHome()
	var cfg studioConfig
	var st studioState
	var met studioMetrics
	rawCfg, err := os.ReadFile(filepath.Join(home, "config.json"))
	configured := err == nil && json.Unmarshal(rawCfg, &cfg) == nil
	if cfg.Models.Mode == "" {
		cfg.Models.Mode = "auto"
	}
	if rawSt, err := os.ReadFile(filepath.Join(home, "state.json")); err == nil {
		if json.Unmarshal(rawSt, &st) == nil {
			for _, ob := range st.Outbox {
				if ob.State == "pending" || ob.State == "dead" {
					met.OutboxPending++
				}
			}
		}
	}
	if rawInb, err := os.ReadFile(filepath.Join(home, "inbox.json")); err == nil {
		var inb studioInbox
		if json.Unmarshal(rawInb, &inb) == nil {
			met.GroupAtMe = inb.GroupAtMe
			met.InboxPaused = inb.Paused
			for _, d := range inb.Drafts {
				if d.Status == "pending" || d.Status == "redrafting" || d.Status == "investigating" {
					met.PendingDrafts++
				}
			}
		}
	}
	if rawIdx, err := os.ReadFile(filepath.Join(home, "local-kb-index.json")); err == nil {
		var idx localKBIndex
		if json.Unmarshal(rawIdx, &idx) == nil {
			for _, f := range idx.Files {
				met.IndexedChunks = append(met.IndexedChunks, f.Chunks...)
			}
			met.LocalKBChunks = len(met.IndexedChunks)
		}
	}
	return cfg, st, met, configured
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
	cfg, st, met, configured := a.loadData()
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

	botSummary = fmt.Sprintf("%s · 待拍板 %d · 累计任务 %d", botSummary, pendingDecisions, len(st.Tasks))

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
							{Label: "待确认草稿", Value: fmt.Sprint(met.PendingDrafts)},
							{Label: "Outbox 队列", Value: fmt.Sprint(met.OutboxPending)},
							{Label: "知识源/切片", Value: fmt.Sprintf("%d / %d", len(cfg.Knowledge), met.LocalKBChunks)},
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
	cfg, st, met, _ := a.loadData()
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
					{Label: "待确认草稿", Value: fmt.Sprint(met.PendingDrafts)},
					{Label: "Outbox 待重发", Value: fmt.Sprint(met.OutboxPending)},
					{Label: "待拍板/切片", Value: fmt.Sprintf("%d / %d", pending, met.LocalKBChunks)},
					{Label: "模型路由", Value: cfg.Models.Mode},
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
	cfg, st, met, configured := a.loadData()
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
		text := fmt.Sprintf("Persona Lark Studio v1.6.0 状态：configured=%v, routing_mode=%s, pending_drafts=%d, group_at_me=%v, outbox_pending=%d, knowledge_sources=%d, local_kb_chunks=%d, pending_decisions=%d, total_tasks=%d",
			configured, cfg.Models.Mode, met.PendingDrafts, met.GroupAtMe, met.OutboxPending, len(cfg.Knowledge), met.LocalKBChunks, pending, len(st.Tasks))
		return wire.MCPToolCallResult{Text: text}, nil

	case "larkstudio_local_kb_search":
		var args struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		if len(p.Args) > 0 {
			_ = json.Unmarshal(p.Args, &args)
		}
		q := strings.ToLower(strings.TrimSpace(args.Query))
		if q == "" {
			return wire.MCPToolCallResult{Text: "请提供检索关键词 query。"}, nil
		}
		limit := args.Limit
		if limit <= 0 {
			limit = 5
		}
		if limit > 15 {
			limit = 15
		}
		terms := strings.Fields(q)
		var lines []string
		for _, ch := range met.IndexedChunks {
			hay := strings.ToLower(ch.Title + " " + ch.Heading + " " + ch.Snippet)
			matched := true
			for _, t := range terms {
				if !strings.Contains(hay, t) {
					matched = false
					break
				}
			}
			if !matched {
				continue
			}
			snip := strings.TrimSpace(ch.Snippet)
			if r := []rune(snip); len(r) > 200 {
				snip = string(r[:200]) + "…"
			}
			lines = append(lines, fmt.Sprintf("- **%s** (%s)\n  %s", nonEmpty(ch.Heading, ch.Title), ch.Path, snip))
			if len(lines) >= limit {
				break
			}
		}
		if len(lines) == 0 {
			return wire.MCPToolCallResult{Text: fmt.Sprintf("本地知识库中未命中「%s」（已索引 %d 个切片）。", args.Query, met.LocalKBChunks)}, nil
		}
		return wire.MCPToolCallResult{Text: fmt.Sprintf("本地知识库命中 %d 条（共 %d 个切片）：\n%s", len(lines), met.LocalKBChunks, strings.Join(lines, "\n"))}, nil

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
