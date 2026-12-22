// Author: xiaolicheng
package studio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/archive"
	"github.com/xiao1icheng/persona-lark-studio/internal/bridge"
	"github.com/xiao1icheng/persona-lark-studio/internal/codexpool"
	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/digest"
	"github.com/xiao1icheng/persona-lark-studio/internal/lark"
	"github.com/xiao1icheng/persona-lark-studio/internal/models"
	"github.com/xiao1icheng/persona-lark-studio/internal/persona"
	"github.com/xiao1icheng/persona-lark-studio/internal/redact"
	"github.com/xiao1icheng/persona-lark-studio/internal/scheduler"
	"github.com/xiao1icheng/persona-lark-studio/internal/secondreview"
	"github.com/xiao1icheng/persona-lark-studio/internal/standalone"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

func (s *Server) buildDigestDeps(ctx context.Context, cfg *config.Config, pc *persona.Client) scheduler.DigestDeps {
	return scheduler.DigestDeps{
		Vault:   s.vault,
		Persona: pc,
		InboxSummary: func(c context.Context) *digest.InboxDigestSummary {
			if s.Inbox == nil {
				return nil
			}
			sum := s.Inbox.StatusSummary()
			todos, _ := s.Inbox.ListOpenTodos(c)
			var titles []string
			for i, td := range todos {
				if i >= 5 {
					break
				}
				titles = append(titles, td.Summary)
			}
			return &digest.InboxDigestSummary{
				Enabled:       true,
				Paused:        sum.Paused,
				PendingDrafts: sum.Pending,
				SnoozedDrafts: sum.Snoozed,
				OpenTodos:     len(todos),
				TopTodoTitles: titles,
			}
		},
		SystemHealth: func(c context.Context) *digest.SystemDigestHealth {
			q, _ := s.resolveQuota(c, cfg, pc)
			pool := codexpool.Open(cfg.StudioHome, cfg.EffectiveCodexPool()).Snapshot(time.Now().UTC())
			fo := models.LoadFailoverState(s.store)
			dwellStr := ""
			if fo.DwellUntil != nil {
				dwellStr = fo.DwellUntil.Format(time.RFC3339)
			}
			return &digest.SystemDigestHealth{
				RoutingMode:        cfg.Models.Mode,
				RemainingQuotaPct:  q.RemainingPct,
				QuotaWindowLabel:   q.WindowLabel,
				FailoverActive:     fo.Active,
				FailoverDwellUntil: dwellStr,
				CodexPoolHealthy:   pool.Healthy,
				CodexPoolTotal:     pool.Total,
			}
		},
	}
}

func (s *Server) handleDigest(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.mu.Lock()
		cfg := *s.cfg
		s.mu.Unlock()
		dcfg := cfg.EffectiveDigest()
		tokMeta := s.vault.Status([]string{dcfg.Yunxiao.TokenKey})
		configured := len(tokMeta) > 0 && tokMeta[0].Configured
		preview := ""
		if len(tokMeta) > 0 {
			preview = tokMeta[0].Preview
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":               true,
			"digest":           dcfg,
			"morning_time":     cfg.Triage.MorningTime,
			"evening_time":     cfg.Triage.EveningTime,
			"weekly_day":       cfg.Triage.WeeklyDay,
			"triage_enabled":   cfg.Triage.Enabled,
			"token_configured": configured,
			"token_preview":    preview,
		})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET or POST required"})
		return
	}
	var req struct {
		Action                string `json:"action"` // save | preview | send
		Slot                  string `json:"slot"`   // morning | evening | weekly
		Confirmed             bool   `json:"confirmed"`
		MorningTime           string `json:"morning_time"`
		EveningTime           string `json:"evening_time"`
		CatchupWindowMin      int    `json:"catchup_window_min"`
		Timezone              string `json:"timezone"`
		IncludeWeekends       *bool  `json:"include_weekends"`
		YunxiaoEnabled        *bool  `json:"yunxiao_enabled"`
		YunxiaoAutoInProgress *bool  `json:"yunxiao_auto_in_progress"`
		YunxiaoAPIBase        string `json:"yunxiao_api_base"`
		YunxiaoOrgID          string `json:"yunxiao_org_id"`
		YunxiaoAssignee       string `json:"yunxiao_assignee_id"`
		YunxiaoToken          string `json:"yunxiao_token"`
		HookPath              string `json:"hook_path"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}

	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "save":
		s.mu.Lock()
		next := *s.cfg
		d := next.EffectiveDigest()
		if strings.TrimSpace(req.MorningTime) != "" {
			if !scheduler.IsValidHHMM(req.MorningTime) {
				s.mu.Unlock()
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "早报时间格式无效（应为 HH:MM，如 09:30）"})
				return
			}
			next.Triage.MorningTime = strings.TrimSpace(req.MorningTime)
		}
		if strings.TrimSpace(req.EveningTime) != "" {
			if !scheduler.IsValidHHMM(req.EveningTime) {
				s.mu.Unlock()
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "晚报时间格式无效（应为 HH:MM，如 19:30）"})
				return
			}
			next.Triage.EveningTime = strings.TrimSpace(req.EveningTime)
		}
		if req.CatchupWindowMin > 0 {
			d.CatchupWindowMin = req.CatchupWindowMin
		}
		if strings.TrimSpace(req.Timezone) != "" {
			d.Timezone = strings.TrimSpace(req.Timezone)
		}
		if req.IncludeWeekends != nil {
			v := *req.IncludeWeekends
			d.IncludeWeekends = &v
		}
		if req.YunxiaoEnabled != nil {
			d.Yunxiao.Enabled = *req.YunxiaoEnabled
		}
		if req.YunxiaoAutoInProgress != nil {
			v := *req.YunxiaoAutoInProgress
			d.Yunxiao.AutoMarkReqInProgress = &v
		}
		if strings.TrimSpace(req.YunxiaoAPIBase) != "" {
			d.Yunxiao.APIBase = strings.TrimSpace(req.YunxiaoAPIBase)
		}
		if strings.TrimSpace(req.YunxiaoOrgID) != "" {
			d.Yunxiao.OrgID = strings.TrimSpace(req.YunxiaoOrgID)
		}
		if strings.TrimSpace(req.YunxiaoAssignee) != "" {
			d.Yunxiao.AssigneeID = strings.TrimSpace(req.YunxiaoAssignee)
		}
		if req.HookPath != "" {
			d.HookPath = strings.TrimSpace(req.HookPath)
		}
		next.Digest = &d
		bak, err := config.Save(&next)
		if err != nil {
			s.mu.Unlock()
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		*s.cfg = next
		s.mu.Unlock()
		if strings.TrimSpace(req.YunxiaoToken) != "" {
			if err := s.vault.Set(d.Yunxiao.TokenKey, strings.TrimSpace(req.YunxiaoToken)); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "云效 Token 写入保险箱失败：" + err.Error()})
				return
			}
		}
		_ = s.store.AddAudit("digest_save", fmt.Sprintf("保存四合一早晚报配置（早=%s / 晚=%s / 补跑=%dm / 云效=%v）",
			next.Triage.MorningTime, next.Triage.EveningTime, d.CatchupWindowMin, d.Yunxiao.Enabled))
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已保存早晚报与云效只读配置", "backup": bak, "digest": d})

	case "preview", "send":
		slot := strings.ToLower(strings.TrimSpace(req.Slot))
		title, window := "每日早报", 24*time.Hour
		switch slot {
		case "evening":
			title = "每日晚报"
		case "weekly":
			title, window = "每周工作周报", 7*24*time.Hour
		default:
			slot = "morning"
		}
		s.mu.Lock()
		cfg := *s.cfg
		s.mu.Unlock()
		var pc *persona.Client
		if c, err := persona.NewFromConfig(&cfg); err == nil {
			pc = c
		}
		deps := s.buildDigestDeps(r.Context(), &cfg, pc)
		if req.Action == "preview" {
			res := scheduler.BuildUnifiedDigest(r.Context(), &cfg, s.store, deps, slot, title, window, time.Now())
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
			return
		}
		if !req.Confirmed {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "立即推送飞书早晚报需要 confirmed=true 二次确认"})
			return
		}
		if !cfg.DigestBot.Enabled || strings.TrimSpace(cfg.OwnerChatID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请先启用只读日报 Bot 并配置 OwnerChatID"})
			return
		}
		digBot := lark.NewCLIClient(cfg.LarkBin, cfg.DigestBot.Profile)
		err := scheduler.PushUnifiedDigest(r.Context(), &cfg, s.store, digBot, deps, slot, title, window, time.Now())
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, bridge.ErrDeliveryUnknown) || errors.Is(err, store.ErrWriteGateClosed) || errors.Is(err, store.ErrIdempotencyPayloadConflict) {
				status = http.StatusConflict
			}
			writeJSON(w, status, map[string]any{"ok": false, "error": redact.Text(err.Error())})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已通过只读日报 Bot 发送并回读核验：" + title})

	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "不支持的操作（仅支持 save / preview / send）"})
	}
}

func (s *Server) handleCodexPool(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	studioHome := s.cfg.StudioHome
	poolCfg := s.cfg.EffectiveCodexPool()
	s.mu.Unlock()
	pool := codexpool.Open(studioHome, poolCfg)

	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"config": poolCfg,
			"pool":   pool.Snapshot(time.Now().UTC()),
		})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET or POST required"})
		return
	}
	var req struct {
		Action       string `json:"action"` // reset | add | remove | toggle_autodiscover
		AccountID    string `json:"account_id"`
		Label        string `json:"label"`
		Home         string `json:"home"`
		Priority     int    `json:"priority"`
		AutoDiscover bool   `json:"auto_discover"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}

	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "reset":
		target := strings.TrimSpace(req.AccountID)
		if target == "" {
			target = "all"
		}
		if err := pool.ResetCooldown(target); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		_ = s.store.AddAudit("codex_pool_reset", "手动重置 Codex 账号池冷却："+target)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已解除冷却：" + target, "pool": pool.Snapshot(time.Now().UTC())})

	case "add":
		if strings.TrimSpace(req.Home) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请填写 CODEX_HOME 目录路径"})
			return
		}
		s.mu.Lock()
		cp := s.cfg.EffectiveCodexPool()
		id := strings.TrimSpace(req.AccountID)
		if id == "" {
			id = fmt.Sprintf("codex-%d", len(cp.Accounts)+1)
		}
		lbl := strings.TrimSpace(req.Label)
		if lbl == "" {
			lbl = id
		}
		updated := false
		for i := range cp.Accounts {
			if cp.Accounts[i].ID == id {
				cp.Accounts[i].Label = lbl
				cp.Accounts[i].Home = strings.TrimSpace(req.Home)
				cp.Accounts[i].Priority = req.Priority
				cp.Accounts[i].Enabled = true
				updated = true
				break
			}
		}
		if !updated {
			cp.Accounts = append(cp.Accounts, config.CodexAccountConfig{
				ID: id, Label: lbl, Home: strings.TrimSpace(req.Home), Priority: req.Priority, Enabled: true,
			})
		}
		s.cfg.CodexPool = &cp
		_, err := config.Save(s.cfg)
		s.mu.Unlock()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		pool = codexpool.Open(studioHome, cp)
		_ = s.store.AddAudit("codex_pool_add", "保存 Codex 账号池节点："+id)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已保存 Codex 账号节点", "pool": pool.Snapshot(time.Now().UTC())})

	case "remove":
		id := strings.TrimSpace(req.AccountID)
		s.mu.Lock()
		cp := s.cfg.EffectiveCodexPool()
		var kept []config.CodexAccountConfig
		for _, a := range cp.Accounts {
			if a.ID != id {
				kept = append(kept, a)
			}
		}
		cp.Accounts = kept
		s.cfg.CodexPool = &cp
		_, err := config.Save(s.cfg)
		s.mu.Unlock()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		pool = codexpool.Open(studioHome, cp)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已移除配置账号：" + id, "pool": pool.Snapshot(time.Now().UTC())})

	case "toggle_autodiscover":
		s.mu.Lock()
		cp := s.cfg.EffectiveCodexPool()
		cp.AutoDiscover = req.AutoDiscover
		s.cfg.CodexPool = &cp
		_, err := config.Save(s.cfg)
		s.mu.Unlock()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		pool = codexpool.Open(studioHome, cp)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已更新自动发现开关", "pool": pool.Snapshot(time.Now().UTC())})

	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "不支持的操作"})
	}
}

func (s *Server) handleModelsFailover(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.mu.Lock()
		m := s.cfg.Models
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":       true,
			"state":    models.LoadFailoverState(s.store),
			"enabled":  m.AutoFailoverEnabled,
			"dwell":    m.MinDwellMin,
			"recovery": m.RecoveryPct,
			"backup":   m.BackupMode,
		})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET or POST required"})
		return
	}
	var req struct {
		Action              string `json:"action"` // evaluate | recover | save_policy
		AutoFailoverEnabled *bool  `json:"auto_failover_enabled"`
		MinDwellMin         int    `json:"min_dwell_min"`
		RecoveryPct         int    `json:"recovery_pct"`
		BackupMode          string `json:"backup_mode"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}

	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "save_policy":
		s.mu.Lock()
		if req.AutoFailoverEnabled != nil {
			s.cfg.Models.AutoFailoverEnabled = *req.AutoFailoverEnabled
		}
		if req.MinDwellMin >= 5 && req.MinDwellMin <= 720 {
			s.cfg.Models.MinDwellMin = req.MinDwellMin
		}
		if req.RecoveryPct >= 10 && req.RecoveryPct <= 95 {
			s.cfg.Models.RecoveryPct = req.RecoveryPct
		}
		if req.BackupMode == "codex" || req.BackupMode == "agy" {
			s.cfg.Models.BackupMode = req.BackupMode
		}
		bak, err := config.Save(s.cfg)
		m := s.cfg.Models
		s.mu.Unlock()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		_ = s.store.AddAudit("failover_policy", fmt.Sprintf("更新自动熔断策略（启用=%v / 驻留=%dm / 恢复=%d%% / 备用=%s）",
			m.AutoFailoverEnabled, m.MinDwellMin, m.RecoveryPct, m.BackupMode))
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已保存配额自动熔断与防抖驻留策略", "backup": bak, "models": m})

	case "evaluate":
		s.mu.Lock()
		cfgCopy := *s.cfg
		s.mu.Unlock()
		var pc *persona.Client
		if c, err := persona.NewFromConfig(&cfgCopy); err == nil {
			pc = c
		}
		res := models.RunQuotaGuard(r.Context(), &cfgCopy, s.store, pc, nil, time.Now().UTC())
		if res.Decision.Changed {
			s.mu.Lock()
			s.cfg.Models = cfgCopy.Models
			s.mu.Unlock()
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})

	case "recover":
		s.mu.Lock()
		cfgCopy := *s.cfg
		s.mu.Unlock()
		var pc *persona.Client
		if c, err := persona.NewFromConfig(&cfgCopy); err == nil {
			pc = c
		}
		res, err := models.ForceRecoverFailover(r.Context(), &cfgCopy, s.store, pc, time.Now().UTC())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		s.mu.Lock()
		s.cfg.Models = cfgCopy.Models
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": res.Decision.Reason, "result": res})

	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "不支持的操作"})
	}
}

func (s *Server) handleArchive(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	cfg := *s.cfg
	s.mu.Unlock()
	arch := archive.Open(cfg.StudioHome)

	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"config": cfg.EffectiveArchive(),
			"stats":  arch.Stats(),
		})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET or POST required"})
		return
	}
	var req struct {
		Action        string   `json:"action"` // sync | prune
		ChatIDs       []string `json:"chat_ids"`
		LookbackHours int      `json:"lookback_hours"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req)
	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "prune":
		n, err := arch.Prune(cfg.EffectiveArchive().RetentionDays)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": n, "stats": arch.Stats()})
	default:
		chatIDs := req.ChatIDs
		if len(chatIDs) == 0 {
			chatIDs = cfg.Triage.WatchChatIDs
		}
		if len(chatIDs) == 0 {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "未配置关注群列表（triage.watch_chat_ids），跳过同步", "stats": arch.Stats()})
			return
		}
		lookback := 24 * time.Hour
		if req.LookbackHours > 0 {
			lookback = time.Duration(req.LookbackHours) * time.Hour
		}
		cli := lark.NewCLIClient(cfg.LarkBin, cfg.CommandBot.Profile)
		rep := arch.SyncAll(r.Context(), cli, chatIDs, lookback)
		_ = s.store.AddAudit("archive_sync", fmt.Sprintf("群消息增量归档完成：群=%d / 新增=%d / 修订=%d", rep.ChatsSynced, rep.TotalAdded, rep.TotalRevised))
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "report": rep, "stats": arch.Stats()})
	}
}

func (s *Server) handleSecondReview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		Repo     string `json:"repo"`
		Base     string `json:"base"`
		Head     string `json:"head"`
		Provider string `json:"provider"`
		Force    bool   `json:"force"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	s.mu.Lock()
	studioHome := s.cfg.StudioHome
	defCWD := strings.TrimSpace(s.cfg.DefaultCWD)
	poolCfg := s.cfg.EffectiveCodexPool()
	s.mu.Unlock()
	if strings.TrimSpace(req.Repo) == "" {
		if defCWD != "" {
			req.Repo = defCWD
		} else {
			req.Repo = "."
		}
	}
	rep, err := secondreview.Run(r.Context(), secondreview.Options{
		RepoDir:    config.ExpandHome(req.Repo),
		BaseRef:    req.Base,
		HeadRef:    req.Head,
		Provider:   req.Provider,
		Force:      req.Force,
		StudioHome: studioHome,
		PoolCfg:    poolCfg,
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": redact.Text(err.Error()), "report": rep})
		return
	}
	_ = s.store.AddAudit("second_review", fmt.Sprintf("独立异构二审完成（%s / 档位=%s / 引擎=%s / 发现=%d）",
		rep.Verdict, rep.DiffReport.Tier, rep.ProviderUsed, len(rep.Findings)))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "report": rep})
}

func (s *Server) handleExecution(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.mu.Lock()
		execCfg := s.cfg.EffectiveExecution()
		s.mu.Unlock()
		totalHandoffs := 0
		for _, t := range s.store.ListTasks(100) {
			totalHandoffs += t.HandoffCount
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                   true,
			"execution":            execCfg,
			"standalone_providers": standalone.ProbeProviders(),
			"total_handoffs":       totalHandoffs,
		})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET or POST required"})
		return
	}
	var req struct {
		Mode                 string   `json:"mode"`
		AutoHandoff          *bool    `json:"auto_handoff"`
		MaxHandoffs          int      `json:"max_handoffs"`
		StandaloneProviders  []string `json:"standalone_providers"`
		StandaloneAllowWrite *bool    `json:"standalone_allow_write"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	s.mu.Lock()
	next := *s.cfg
	ec := next.EffectiveExecution()
	if m := strings.ToLower(strings.TrimSpace(req.Mode)); m != "" {
		if m != "persona" && m != "auto_fallback" && m != "standalone" {
			s.mu.Unlock()
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "不支持的执行模式（仅支持 persona / auto_fallback / standalone）"})
			return
		}
		ec.Mode = m
	}
	if req.AutoHandoff != nil {
		ec.AutoHandoff = *req.AutoHandoff
	}
	if req.MaxHandoffs > 0 {
		if req.MaxHandoffs > 4 {
			req.MaxHandoffs = 4
		}
		ec.MaxHandoffs = req.MaxHandoffs
	}
	if len(req.StandaloneProviders) > 0 {
		var clean []string
		for _, p := range req.StandaloneProviders {
			p = strings.ToLower(strings.TrimSpace(p))
			if p == "codex" || p == "agy" || p == "claude" || p == "codebuddy" {
				clean = append(clean, p)
			}
		}
		if len(clean) > 0 {
			ec.StandaloneProviders = clean
		}
	}
	if req.StandaloneAllowWrite != nil {
		ec.StandaloneAllowWrite = *req.StandaloneAllowWrite
	}
	next.Execution = &ec
	bak, err := config.Save(&next)
	if err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	*s.cfg = next
	s.mu.Unlock()
	_ = s.store.AddAudit("execution_save", fmt.Sprintf("更新执行模式与续办策略（mode=%s / auto_handoff=%v / max=%d）", ec.Mode, ec.AutoHandoff, ec.MaxHandoffs))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已保存执行引擎与自动续办策略", "backup": bak, "execution": ec})
}

func (s *Server) handleOutboxJournal(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET required"})
		return
	}
	q := r.URL.Query()
	limit := 50
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	recs, err := s.store.QueryJournal(store.JournalFilter{
		Lane:           strings.TrimSpace(q.Get("lane")),
		State:          strings.TrimSpace(q.Get("state")),
		Event:          strings.TrimSpace(q.Get("event")),
		OutboxID:       strings.TrimSpace(q.Get("outbox_id")),
		IdempotencyKey: strings.TrimSpace(q.Get("idempotency_key")),
		Query:          strings.TrimSpace(q.Get("q")),
		Limit:          limit,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	resp := map[string]any{
		"ok":             true,
		"records":        recs,
		"count":          len(recs),
		"outbox_metrics": s.store.OutboxStats(),
		"write_gate":     s.store.WriteGateStatus(),
		"leader_lease":   s.store.CurrentLease(),
	}
	if q.Get("verify") == "1" || strings.EqualFold(q.Get("verify"), "true") {
		rep, vErr := s.store.VerifyJournalChain()
		if vErr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": vErr.Error()})
			return
		}
		resp["verify"] = rep
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleOutboxWriteGate(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":             true,
			"write_gate":     s.store.WriteGateStatus(),
			"leader_lease":   s.store.CurrentLease(),
			"outbox_metrics": s.store.OutboxStats(),
		})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET or POST required"})
		return
	}
	var req struct {
		Open   bool   `json:"open"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		if req.Open {
			reason = "studio_manual_resume"
		} else {
			reason = "studio_manual_freeze"
		}
	}
	wg, err := s.store.SetWriteGate(req.Open, reason)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	stateText := "已恢复外发写闸门（允许自动投递）"
	if !wg.Open {
		stateText = "已关闭紧急外发写闸门（进入只读冻结态，仅保留后台只读回读核验）"
	}
	_ = s.store.AddAudit("write_gate", fmt.Sprintf("%s · reason=%s", stateText, reason))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"message":        stateText,
		"write_gate":     wg,
		"outbox_metrics": s.store.OutboxStats(),
	})
}
