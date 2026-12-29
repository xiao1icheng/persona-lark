// Author: xiaolicheng
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
)

type accountPoolState struct {
	PageTab  string `json:"page_tab,omitempty"`  // pools | roles
	Tab      string `json:"tab,omitempty"`       // all | gemini | codex | claude | glm
	AddMode  string `json:"add_mode,omitempty"`  // gemini_oauth | codex_oauth | claude_oauth | codex_key | glm_key | claude_key
	OpenKey  string `json:"open_key,omitempty"`  // provider:accountID
	OpenRole string `json:"open_role,omitempty"` // custom work role ID
}

type studioAccountState struct {
	Provider        string `json:"provider"`
	ID              string `json:"id"`
	Label           string `json:"label"`
	AuthMode        string `json:"auth_mode"`
	Launcher        string `json:"launcher"`
	DisplaySource   string `json:"display_source"`
	Priority        int    `json:"priority"`
	Enabled         bool   `json:"enabled"`
	AutoDiscovered  bool   `json:"auto_discovered"`
	Healthy         bool   `json:"healthy"`
	CooldownRemainS int    `json:"cooldown_remain_s"`
	LastErrorKind   string `json:"last_error_kind"`
	LastError       string `json:"last_error"`
	Failures        int    `json:"failures"`
	Successes       int    `json:"successes"`
}

type studioProviderSnap struct {
	Provider     string               `json:"provider"`
	DisplayName  string               `json:"display_name"`
	Strategy     string               `json:"strategy"`
	AutoDiscover bool                 `json:"auto_discover"`
	Total        int                  `json:"total"`
	Healthy      int                  `json:"healthy"`
	Cooling      int                  `json:"cooling"`
	Disabled     int                  `json:"disabled"`
	Accounts     []studioAccountState `json:"accounts"`
}

type studioPoolsResponse struct {
	OK      bool   `json:"ok"`
	Error   string `json:"error"`
	Message string `json:"message"`
	Pools   struct {
		Total     int                           `json:"total"`
		Healthy   int                           `json:"healthy"`
		Cooling   int                           `json:"cooling"`
		Disabled  int                           `json:"disabled"`
		Providers map[string]studioProviderSnap `json:"providers"`
	} `json:"pools"`
}

type studioOAuthJob struct {
	ID          string `json:"id"`
	Provider    string `json:"provider"`
	Alias       string `json:"alias"`
	Label       string `json:"label"`
	DisplayHome string `json:"display_home"`
	Launcher    string `json:"launcher"`
	Status      string `json:"status"` // running | done | error | cancelled
	Message     string `json:"message"`
	AuthURL     string `json:"auth_url"`
	DeviceCode  string `json:"device_code"`
	CommandHint string `json:"command_hint"`
}

type studioOAuthResponse struct {
	OK      bool             `json:"ok"`
	Error   string           `json:"error"`
	Message string           `json:"message"`
	Job     *studioOAuthJob  `json:"job"`
	Jobs    []studioOAuthJob `json:"jobs"`
	Latest  *studioOAuthJob  `json:"latest"`
}

var (
	launchAddrRe  = regexp.MustCompile(`http://(127\.0\.0\.1|localhost):\d+`)
	launchTokenRe = regexp.MustCompile(`#token=([0-9a-fA-F]+)`)
)

func (a *app) resolveStudioEndpoint() (baseURL, token string, err error) {
	if strings.TrimSpace(a.studioURL) != "" {
		return strings.TrimRight(strings.TrimSpace(a.studioURL), "/"), strings.TrimSpace(a.studioToken), nil
	}
	home := a.resolveHome()
	if raw, rerr := os.ReadFile(filepath.Join(home, "studio-runtime.json")); rerr == nil && len(raw) > 0 {
		var rt struct {
			URL   string `json:"url"`
			Token string `json:"token"`
		}
		if json.Unmarshal(raw, &rt) == nil && strings.TrimSpace(rt.URL) != "" && strings.TrimSpace(rt.Token) != "" {
			if isLoopbackHTTP(rt.URL) {
				return strings.TrimRight(strings.TrimSpace(rt.URL), "/"), strings.TrimSpace(rt.Token), nil
			}
		}
	}
	if raw, rerr := os.ReadFile(filepath.Join(home, "launch.txt")); rerr == nil && len(raw) > 0 {
		txt := string(raw)
		addr := launchAddrRe.FindString(txt)
		tm := launchTokenRe.FindStringSubmatch(txt)
		if addr != "" && len(tm) == 2 && isLoopbackHTTP(addr) {
			return strings.TrimRight(addr, "/"), tm[1], nil
		}
	}
	return "", "", errors.New("未检测到运行中的本地 Persona Lark 后台（动态回环端口）")
}

func isLoopbackHTTP(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "http" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func (a *app) callStudioAPI(ctx context.Context, method, path string, body any, out any) error {
	baseURL, token, err := a.resolveStudioEndpoint()
	if err != nil {
		return err
	}
	var rdr io.Reader
	if body != nil {
		b, merr := json.Marshal(body)
		if merr != nil {
			return merr
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, rdr)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("X-Studio-Token", token)
	}
	client := &http.Client{
		Transport: &http.Transport{Proxy: nil},
		Timeout:   15 * time.Second,
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("连接本地 Studio 失败：%w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if out != nil && len(raw) > 0 {
		_ = json.Unmarshal(raw, out)
	}
	if resp.StatusCode >= 400 {
		var errObj struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &errObj)
		if strings.TrimSpace(errObj.Error) != "" {
			return errors.New(strings.TrimSpace(errObj.Error))
		}
		return fmt.Errorf("Studio 返回 HTTP %d", resp.StatusCode)
	}
	return nil
}

func normalizePoolPageTab(t string) string {
	if strings.EqualFold(strings.TrimSpace(t), "roles") {
		return "roles"
	}
	return "pools"
}

func normalizePoolTab(tab string) string {
	switch strings.ToLower(strings.TrimSpace(tab)) {
	case "gemini", "codex", "claude", "glm":
		return strings.ToLower(strings.TrimSpace(tab))
	default:
		return "all"
	}
}

func normalizeAddMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "gemini_oauth", "codex_oauth", "claude_oauth", "codex_key", "glm_key", "claude_key":
		return strings.ToLower(strings.TrimSpace(mode))
	default:
		return "gemini_oauth"
	}
}

func safeHTTPSURL(raw string) string {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "https://") {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return ""
	}
	return s
}

func (a *app) accountPoolView(ctx context.Context, r *ext.UIRequest) (*wire.View, error) {
	var s accountPoolState
	if err := r.DecodeState(&s); err != nil {
		return nil, err
	}
	s.PageTab = normalizePoolPageTab(s.PageTab)
	s.Tab = normalizePoolTab(s.Tab)
	s.AddMode = normalizeAddMode(s.AddMode)

	var poolsResp studioPoolsResponse
	if err := a.callStudioAPI(ctx, http.MethodGet, "/api/account-pool", nil, &poolsResp); err != nil {
		return &wire.View{
			Title:   "多模型与工作角色",
			State:   ext.EncodeState(s),
			NoCache: true,
			Sections: []wire.Section{
				backendErrorSection(err, "等待连接本地飞书协同后台", "未连接到本地飞书协同后台", "refresh"),
			},
		}, nil
	}

	if s.OpenRole != "" {
		return a.workRoleDetailView(ctx, r, s)
	}
	if s.OpenKey != "" {
		return a.accountPoolDetailView(r, s, poolsResp), nil
	}

	attachPageTabs := func(v *wire.View) *wire.View {
		if r.UIVersion >= 3 {
			v.Tabs = &wire.Tabs{
				Name:  "page_tab",
				Value: s.PageTab,
				Items: []wire.Tab{
					{Value: "pools", Title: "多模型账号池"},
					{Value: "roles", Title: "工作角色团队"},
				},
				Action: wire.Action{ID: "switch_page_tab", Submit: true},
			}
		} else {
			switcher := wire.Section{
				Items: []wire.Component{{
					Type:  wire.ComponentSegmented,
					Name:  "page_tab",
					Value: s.PageTab,
					Choices: []wire.Choice{
						{Value: "pools", Title: "多模型账号池"},
						{Value: "roles", Title: "工作角色团队"},
					},
					Action: &wire.Action{ID: "switch_page_tab", Submit: true},
				}},
			}
			v.Sections = append([]wire.Section{switcher}, v.Sections...)
		}
		return v
	}

	if s.PageTab == "roles" {
		roleSecs, _ := a.workRolesTabSections(ctx, r, s)
		return attachPageTabs(&wire.View{
			Title:        "多模型与工作角色",
			State:        ext.EncodeState(s),
			NoCache:      true,
			RefreshAfter: 30,
			Sections:     roleSecs,
		}), nil
	}

	var oauthResp studioOAuthResponse
	_ = a.callStudioAPI(ctx, http.MethodGet, "/api/account-pool/oauth", nil, &oauthResp)

	provs := poolsResp.Pools.Providers
	statFor := func(key, label string) wire.Stat {
		ps := provs[key]
		return wire.Stat{Label: label, Value: fmt.Sprintf("%d/%d", ps.Healthy, ps.Total)}
	}

	overviewItems := []wire.Component{
		{
			Type: wire.ComponentStatGrid,
			Stats: []wire.Stat{
				statFor("gemini", "Gemini (AGY)"),
				statFor("codex", "Codex"),
				statFor("claude", "Claude"),
				statFor("glm", "智谱 GLM"),
			},
		},
		{
			Type:  wire.ComponentText,
			Style: wire.TextStyleSecondary,
			Text:  fmt.Sprintf("共纳管 %d 个账号（可用 %d · 冷却中 %d · 已停用 %d）。同模型优先切备号，全耗尽后自动跨模型降级。", poolsResp.Pools.Total, poolsResp.Pools.Healthy, poolsResp.Pools.Cooling, poolsResp.Pools.Disabled),
		},
	}

	if latest := oauthResp.Latest; latest != nil && latest.Status != "" {
		prefix := "登录状态："
		switch latest.Status {
		case "running":
			prefix = "⏳ 正在等待浏览器完成授权："
		case "done":
			prefix = "✅ "
		case "error":
			prefix = "⚠️ "
		case "cancelled":
			prefix = "已取消："
		}
		overviewItems = append(overviewItems, wire.Component{
			Type: wire.ComponentText,
			Text: prefix + latest.Message,
		})
		if latest.DeviceCode != "" {
			overviewItems = append(overviewItems, wire.Component{
				Type:  wire.ComponentText,
				Style: wire.TextStyleCode,
				Text:  "一次性授权码：" + latest.DeviceCode,
			})
		}
		if u := safeHTTPSURL(latest.AuthURL); u != "" {
			overviewItems = append(overviewItems, wire.Component{
				Type:  wire.ComponentLink,
				Title: "未自动弹出浏览器？点此打开官方授权页",
				URL:   u,
			})
		}
		if latest.Status == "running" {
			overviewItems = append(overviewItems,
				wire.Component{Type: wire.ComponentButton, Title: "我已授权，立即刷新", Action: &wire.Action{ID: "refresh"}},
				wire.Component{Type: wire.ComponentButton, Title: "取消当前登录", Action: &wire.Action{ID: "oauth_cancel"}},
			)
		}
	}

	addSection := wire.Section{
		Title: "一键添加备号（无需敲终端命令）",
		Items: []wire.Component{
			{
				Type:  wire.ComponentField,
				Name:  "add_mode",
				Label: "平台与登录方式",
				Kind:  wire.FieldKindChoice,
				Value: s.AddMode,
				Choices: []wire.Choice{
					{Value: "gemini_oauth", Title: "Gemini (AGY) · 弹浏览器登录（自动互通 Persona）"},
					{Value: "codex_oauth", Title: "Codex · 弹浏览器登录"},
					{Value: "claude_oauth", Title: "Claude · 弹浏览器登录"},
					{Value: "codex_key", Title: "Codex · 填 OpenAI API Key（加密入保险箱）"},
					{Value: "glm_key", Title: "智谱 GLM · 填 API Key（加密入保险箱）"},
					{Value: "claude_key", Title: "Claude · 填 API Key（加密入保险箱）"},
				},
			},
			{
				Type:        wire.ComponentField,
				Name:        "add_label",
				Label:       "备注名（可选，留空自动编号如 备号 2）",
				Kind:        wire.FieldKindText,
				Placeholder: "例如：Gemini 备号 2 / 智谱备号 2",
			},
			{
				Type:        wire.ComponentField,
				Name:        "add_api_key",
				Label:       "API Key（仅选择 GLM / Claude API Key 时填写）",
				Kind:        wire.FieldKindSecret,
				Placeholder: "密文直存本地保险箱，永不回显",
			},
			{
				Type:   wire.ComponentButton,
				Title:  "一键添加并登录 / 保存",
				Action: &wire.Action{ID: "quick_add", Submit: true},
			},
		},
	}

	curStrategy := "priority"
	if s.Tab != "all" {
		if ps, ok := provs[s.Tab]; ok && ps.Strategy != "" {
			curStrategy = ps.Strategy
		}
	} else if ps, ok := provs["gemini"]; ok && ps.Strategy != "" {
		curStrategy = ps.Strategy
	}
	if curStrategy != "priority" && curStrategy != "round_robin" {
		curStrategy = "priority"
	}

	listItems := []wire.Component{
		{
			Type:  wire.ComponentSegmented,
			Name:  "tab",
			Value: s.Tab,
			Choices: []wire.Choice{
				{Value: "all", Title: "全部"},
				{Value: "gemini", Title: "Gemini"},
				{Value: "codex", Title: "Codex"},
				{Value: "claude", Title: "Claude"},
				{Value: "glm", Title: "GLM"},
			},
			Action: &wire.Action{ID: "switch_tab", Submit: true},
		},
		{
			Type:  wire.ComponentField,
			Name:  "strategy",
			Label: "切号策略（对当前筛选或全部平台生效）",
			Kind:  wire.FieldKindChoice,
			Value: curStrategy,
			Choices: []wire.Choice{
				{Value: "priority", Title: "顺序优先（主号用完再切备号）"},
				{Value: "round_robin", Title: "轮询均摊（多号均匀分摊额度）"},
			},
		},
		{Type: wire.ComponentButton, Title: "应用策略", Action: &wire.Action{ID: "set_strategy", Submit: true}},
		{Type: wire.ComponentButton, Title: "全部解除冷却", Action: &wire.Action{ID: "reset_all"}},
		{Type: wire.ComponentButton, Title: "刷新列表", Action: &wire.Action{ID: "refresh"}},
	}

	order := []string{"gemini", "codex", "claude", "glm"}
	if s.Tab != "all" {
		order = []string{s.Tab}
	}
	rowCount := 0
	for _, provKey := range order {
		ps, ok := provs[provKey]
		if !ok {
			continue
		}
		for _, acc := range ps.Accounts {
			rowCount++
			badge := &wire.Badge{Text: "可用", Tone: wire.TonePositive}
			if !acc.Enabled {
				badge = &wire.Badge{Text: "已停用", Tone: wire.ToneNeutral}
			} else if !acc.Healthy {
				mins := (acc.CooldownRemainS + 59) / 60
				if mins < 1 {
					mins = 1
				}
				badge = &wire.Badge{Text: fmt.Sprintf("冷却 %dm", mins), Tone: wire.ToneCaution}
			}
			subParts := []string{strings.ToUpper(acc.Provider)}
			if acc.DisplaySource != "" {
				subParts = append(subParts, acc.DisplaySource)
			}
			if acc.Launcher != "" {
				subParts = append(subParts, acc.Launcher)
			}
			subParts = append(subParts, fmt.Sprintf("成功 %d / 失败 %d", acc.Successes, acc.Failures))
			detailState := accountPoolState{Tab: s.Tab, AddMode: s.AddMode, OpenKey: acc.Provider + ":" + acc.ID}
			listItems = append(listItems, wire.Component{
				Type:     wire.ComponentRow,
				Title:    acc.Label,
				Subtitle: strings.Join(subParts, " · "),
				Icon:     "plug",
				Badge:    badge,
				Action:   ext.Open("open:"+acc.Provider+":"+acc.ID, "", detailState, acc.Label),
			})
		}
	}
	if rowCount == 0 {
		listItems = append(listItems, wire.Component{
			Type:  wire.ComponentEmpty,
			Title: "当前筛选下暂无账号节点，可直接在上方一键添加。",
			Icon:  "plug",
		})
	}

	return attachPageTabs(&wire.View{
		Title:        "多模型与工作角色",
		State:        ext.EncodeState(s),
		NoCache:      true,
		RefreshAfter: 30,
		Sections: []wire.Section{
			{Title: "四模型号池总览", Items: overviewItems},
			addSection,
			{Title: "已纳管账号与策略", Items: listItems},
		},
	}), nil
}

func (a *app) accountPoolDetailView(r *ext.UIRequest, s accountPoolState, poolsResp studioPoolsResponse) *wire.View {
	prov, accID, _ := strings.Cut(s.OpenKey, ":")
	var target *studioAccountState
	if ps, ok := poolsResp.Pools.Providers[prov]; ok {
		for i := range ps.Accounts {
			if ps.Accounts[i].ID == accID {
				cp := ps.Accounts[i]
				target = &cp
				break
			}
		}
	}
	if target == nil {
		items := []wire.Component{{Type: wire.ComponentEmpty, Title: "该账号节点已不存在", Icon: "info"}}
		if r.UIVersion < 3 {
			items = append(items, wire.Component{Type: wire.ComponentButton, Title: "返回列表", Action: &wire.Action{ID: "back"}})
		}
		return &wire.View{Title: "账号详情", State: ext.EncodeState(s), NoCache: true, Sections: []wire.Section{{Items: items}}}
	}

	statusStr := "可用"
	if !target.Enabled {
		statusStr = "已停用"
	} else if !target.Healthy {
		statusStr = fmt.Sprintf("冷却中（剩余约 %d 分钟 · %s）", (target.CooldownRemainS+59)/60, nonEmpty(target.LastErrorKind, "unknown"))
	}
	md := fmt.Sprintf("**%s**\n\n- **平台**：`%s`\n- **账号 ID**：`%s`\n- **状态**：%s\n- **凭据来源**：`%s`\n- **Persona Launcher**：`%s`\n- **累计调用**：成功 %d 次 / 失败 %d 次",
		target.Label, target.Provider, target.ID, statusStr, nonEmpty(target.DisplaySource, "default"), nonEmpty(target.Launcher, "-"), target.Successes, target.Failures)
	if strings.TrimSpace(target.LastError) != "" {
		md += "\n- **最近报错**：" + target.LastError
	}

	items := []wire.Component{
		{Type: wire.ComponentMarkdown, Text: md},
		{Type: wire.ComponentButton, Title: "解除冷却", Action: &wire.Action{ID: "reset_one"}},
	}
	canToggle := !target.AutoDiscovered || (target.Provider == "gemini" && strings.HasPrefix(strings.ToLower(target.Launcher), "agy@"))
	if canToggle {
		btnTitle := "停用此账号"
		if !target.Enabled {
			btnTitle = "重新启用此账号"
		}
		items = append(items, wire.Component{
			Type:   wire.ComponentButton,
			Title:  btnTitle,
			Action: &wire.Action{ID: "toggle_one"},
		})
	}
	if !target.AutoDiscovered {
		items = append(items, wire.Component{
			Type:   wire.ComponentButton,
			Title:  "删除此账号节点",
			Action: &wire.Action{ID: "remove_one", Confirm: "确认删除该账号节点？（关联加密密钥将同步删除）"},
		})
	}
	if r.UIVersion < 3 {
		items = append(items, wire.Component{Type: wire.ComponentButton, Title: "返回列表", Action: &wire.Action{ID: "back"}})
	}
	return &wire.View{
		Title:    target.Label,
		State:    ext.EncodeState(s),
		NoCache:  true,
		Sections: []wire.Section{{Items: items}},
	}
}

func (a *app) accountPoolAction(ctx context.Context, r *ext.UIRequest) (*wire.ActionResult, error) {
	var s accountPoolState
	_ = r.DecodeState(&s)
	s.PageTab = normalizePoolPageTab(s.PageTab)
	s.Tab = normalizePoolTab(s.Tab)
	s.AddMode = normalizeAddMode(s.AddMode)

	renderWithToast := func(toast, openURL string) (*wire.ActionResult, error) {
		r.State = ext.EncodeState(s)
		v, err := a.accountPoolView(ctx, r)
		if err != nil {
			return nil, err
		}
		res := &wire.ActionResult{Toast: toast, View: v}
		if u := safeHTTPSURL(openURL); u != "" {
			res.OpenURL = u
		}
		return res, nil
	}

	switch {
	case r.Action == "start_studio":
		msg, err := a.startLocalStudioBackend(ctx)
		if err != nil {
			return renderWithToast(err.Error(), "")
		}
		return renderWithToast(msg, "")

	case r.Action == "refresh":
		r.State = ext.EncodeState(s)
		return nil, nil

	case r.Action == "back":
		s.OpenKey = ""
		s.OpenRole = ""
		r.State = ext.EncodeState(s)
		return nil, nil

	case strings.HasPrefix(r.Action, "wr_"):
		handled, toast, pop := a.handleWorkRoleAction(ctx, r, &s)
		if handled {
			r.State = ext.EncodeState(s)
			if pop && r.UIVersion >= 3 {
				return &wire.ActionResult{Toast: toast, Pop: true}, nil
			}
			if toast != "" {
				return renderWithToast(toast, "")
			}
			return nil, nil
		}

	case strings.HasPrefix(r.Action, "open:"):
		s.OpenKey = strings.TrimPrefix(r.Action, "open:")
		r.State = ext.EncodeState(s)
		return nil, nil

	case r.Action == "switch_page_tab":
		s.PageTab = normalizePoolPageTab(r.Values["page_tab"])
		s.OpenKey = ""
		s.OpenRole = ""
		r.State = ext.EncodeState(s)
		return nil, nil

	case r.Action == "switch_tab":
		s.Tab = normalizePoolTab(r.Values["tab"])
		s.OpenKey = ""
		s.OpenRole = ""
		r.State = ext.EncodeState(s)
		return nil, nil

	case r.Action == "quick_add":
		mode := normalizeAddMode(r.Values["add_mode"])
		s.AddMode = mode
		label := strings.TrimSpace(r.Values["add_label"])
		apiKey := strings.TrimSpace(r.Values["add_api_key"])

		if mode == "glm_key" || mode == "claude_key" || mode == "codex_key" {
			if apiKey == "" {
				return renderWithToast("请先在「API Key」框中粘贴密钥再保存", "")
			}
			prov := "glm"
			switch mode {
			case "claude_key":
				prov = "claude"
			case "codex_key":
				prov = "codex"
			}
			var resp studioPoolsResponse
			err := a.callStudioAPI(ctx, http.MethodPost, "/api/account-pool", map[string]any{
				"action":   "add",
				"provider": prov,
				"label":    label,
				"api_key":  apiKey,
				"priority": 10,
			}, &resp)
			if err != nil {
				return renderWithToast("保存失败："+err.Error(), "")
			}
			return renderWithToast(nonEmpty(resp.Message, "已加密保存并生效"), "")
		}

		prov := strings.TrimSuffix(mode, "_oauth")
		var oresp studioOAuthResponse
		err := a.callStudioAPI(ctx, http.MethodPost, "/api/account-pool/oauth", map[string]any{
			"action":   "start",
			"provider": prov,
			"label":    label,
		}, &oresp)
		if err != nil {
			return renderWithToast("拉起登录失败："+err.Error(), "")
		}
		openURL := ""
		toastMsg := nonEmpty(oresp.Message, "已拉起浏览器登录，请完成授权后点击刷新")
		if oresp.Job != nil {
			openURL = oresp.Job.AuthURL
			if oresp.Job.Message != "" {
				toastMsg = oresp.Job.Message
			}
		}
		return renderWithToast(toastMsg, openURL)

	case r.Action == "oauth_cancel":
		var oresp studioOAuthResponse
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/account-pool/oauth", map[string]any{"action": "cancel"}, &oresp); err != nil {
			return renderWithToast("取消失败："+err.Error(), "")
		}
		return renderWithToast("已取消当前登录流程", "")

	case r.Action == "set_strategy":
		strat := strings.TrimSpace(r.Values["strategy"])
		targetProv := ""
		if s.Tab != "all" {
			targetProv = s.Tab
		}
		var resp studioPoolsResponse
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/account-pool", map[string]any{
			"action":   "set_strategy",
			"provider": targetProv,
			"strategy": strat,
		}, &resp); err != nil {
			return renderWithToast("更新策略失败："+err.Error(), "")
		}
		return renderWithToast(nonEmpty(resp.Message, "已更新切号策略"), "")

	case r.Action == "reset_all":
		targetProv := "all"
		if s.Tab != "all" {
			targetProv = s.Tab
		}
		var resp studioPoolsResponse
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/account-pool", map[string]any{
			"action":     "reset",
			"provider":   targetProv,
			"account_id": "all",
		}, &resp); err != nil {
			return renderWithToast("解除冷却失败："+err.Error(), "")
		}
		return renderWithToast(nonEmpty(resp.Message, "已解除冷却"), "")

	case r.Action == "reset_one":
		prov, accID, _ := strings.Cut(s.OpenKey, ":")
		var resp studioPoolsResponse
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/account-pool", map[string]any{
			"action":     "reset",
			"provider":   prov,
			"account_id": accID,
		}, &resp); err != nil {
			return renderWithToast("解除冷却失败："+err.Error(), "")
		}
		return renderWithToast(nonEmpty(resp.Message, "已解除该账号冷却"), "")

	case r.Action == "toggle_one":
		prov, accID, _ := strings.Cut(s.OpenKey, ":")
		// Determine current enabled state first so we flip accurately.
		var cur studioPoolsResponse
		enabledNow := true
		if a.callStudioAPI(ctx, http.MethodGet, "/api/account-pool", nil, &cur) == nil {
			if ps, ok := cur.Pools.Providers[prov]; ok {
				for _, acc := range ps.Accounts {
					if acc.ID == accID {
						enabledNow = acc.Enabled
						break
					}
				}
			}
		}
		var resp studioPoolsResponse
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/account-pool", map[string]any{
			"action":     "set_enabled",
			"provider":   prov,
			"account_id": accID,
			"enabled":    !enabledNow,
		}, &resp); err != nil {
			return renderWithToast("切换启停失败："+err.Error(), "")
		}
		return renderWithToast(nonEmpty(resp.Message, "已更新启用状态"), "")

	case r.Action == "remove_one":
		prov, accID, _ := strings.Cut(s.OpenKey, ":")
		var resp studioPoolsResponse
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/account-pool", map[string]any{
			"action":     "remove",
			"provider":   prov,
			"account_id": accID,
		}, &resp); err != nil {
			return renderWithToast("删除失败："+err.Error(), "")
		}
		s.OpenKey = ""
		r.State = ext.EncodeState(s)
		if r.UIVersion >= 3 {
			return &wire.ActionResult{Toast: nonEmpty(resp.Message, "已删除账号节点"), Pop: true}, nil
		}
		return renderWithToast(nonEmpty(resp.Message, "已删除账号节点"), "")
	}

	r.State = ext.EncodeState(s)
	return nil, nil
}
