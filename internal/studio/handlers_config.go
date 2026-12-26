// Author: xiaolicheng
package studio

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/kb"
	"github.com/xiao1icheng/persona-lark/internal/kbsync"
	"github.com/xiao1icheng/persona-lark/internal/lark"
	"github.com/xiao1icheng/persona-lark/internal/models"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (s *Server) handleBotScopes(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "scopes": lark.RecommendedScopesJSON()})
}

func (s *Server) handleBotVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		Domain    string `json:"domain"`
		AppID     string `json:"app_id"`
		AppSecret string `json:"app_secret"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	res := lark.VerifyBotCredentials(r.Context(), req.Domain, req.AppID, req.AppSecret)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleBotSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		CommandBot       config.BotConfig `json:"command_bot"`
		DigestBot        config.BotConfig `json:"digest_bot"`
		CommandBotSecret string           `json:"command_bot_secret"`
		DigestBotSecret  string           `json:"digest_bot_secret"`
		OwnerOpenID      string           `json:"owner_open_id"`
		OwnerChatID      string           `json:"owner_chat_id"`
		SyncLarkCLI      bool             `json:"sync_lark_cli"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	s.mu.Lock()
	next := *s.cfg.Clone()
	prevCmd, prevDig := next.CommandBot, next.DigestBot
	next.CommandBot = req.CommandBot
	if next.CommandBot.AppID == prevCmd.AppID {
		if next.CommandBot.BotOpenID == "" {
			next.CommandBot.BotOpenID = prevCmd.BotOpenID
		}
		if next.CommandBot.BotName == "" {
			next.CommandBot.BotName = prevCmd.BotName
		}
	}
	next.DigestBot = req.DigestBot
	if next.DigestBot.AppID == prevDig.AppID {
		if next.DigestBot.BotOpenID == "" {
			next.DigestBot.BotOpenID = prevDig.BotOpenID
		}
		if next.DigestBot.BotName == "" {
			next.DigestBot.BotName = prevDig.BotName
		}
	}
	if req.OwnerOpenID != "" {
		next.OwnerOpenID = strings.TrimSpace(req.OwnerOpenID)
	}
	if req.OwnerChatID != "" {
		next.OwnerChatID = strings.TrimSpace(req.OwnerChatID)
	}
	if err := next.Validate(); err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if strings.TrimSpace(req.CommandBotSecret) != "" {
		if err := s.vault.Set("command_bot_secret", req.CommandBotSecret); err != nil {
			s.mu.Unlock()
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "保存指挥 Bot 凭据失败：" + err.Error()})
			return
		}
	}
	if strings.TrimSpace(req.DigestBotSecret) != "" {
		if err := s.vault.Set("digest_bot_secret", req.DigestBotSecret); err != nil {
			s.mu.Unlock()
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "保存日报 Bot 凭据失败：" + err.Error()})
			return
		}
	}
	bak, err := config.Save(&next)
	if err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	*s.cfg = *next.Clone()
	s.mu.Unlock()

	var cliSyncNotes []string
	if req.SyncLarkCLI {
		if strings.TrimSpace(req.CommandBotSecret) != "" && next.CommandBot.AppID != "" {
			if err := lark.InitCLIProfile(r.Context(), next.LarkBin, next.CommandBot.Profile, next.CommandBot.Domain, next.CommandBot.AppID, req.CommandBotSecret); err != nil {
				cliSyncNotes = append(cliSyncNotes, "指挥 Bot lark-cli 绑定失败："+err.Error())
			} else {
				cliSyncNotes = append(cliSyncNotes, "已写入 lark-cli profile: "+next.CommandBot.Profile)
			}
		}
		if strings.TrimSpace(req.DigestBotSecret) != "" && next.DigestBot.AppID != "" {
			if err := lark.InitCLIProfile(r.Context(), next.LarkBin, next.DigestBot.Profile, next.DigestBot.Domain, next.DigestBot.AppID, req.DigestBotSecret); err != nil {
				cliSyncNotes = append(cliSyncNotes, "日报 Bot lark-cli 绑定失败："+err.Error())
			} else {
				cliSyncNotes = append(cliSyncNotes, "已写入 lark-cli profile: "+next.DigestBot.Profile)
			}
		}
	}
	_ = s.store.AddAudit("bot_save", "已更新飞书双 Bot 配置（密钥已加密落盘，绝不明文保存）")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"backup":         bak,
		"vault":          s.vault.Status([]string{"command_bot_secret", "digest_bot_secret"}),
		"cli_sync_notes": cliSyncNotes,
	})
}

func (s *Server) handleKBList(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	items := kb.Normalize(s.cfg.Knowledge)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "items": items, "roles": kb.ValidRoles})
}

func (s *Server) handleKBDiscover(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()
	prof := kbsync.ResolveProfile(r.Context(), &cfg, "")
	client := lark.NewCLIClient(cfg.LarkBin, prof)
	spaces, err := client.ListWikiSpaces(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "自动枚举失败（请先登录 lark-cli）：" + redact.Text(err.Error()), "spaces": []lark.WikiSpaceItem{}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "spaces": spaces})
}

func (s *Server) handleKBParseLink(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		URL   string   `json:"url"`
		Title string   `json:"title"`
		Roles []string `json:"roles"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	src, err := kb.AddFromURL(req.URL, req.Title, req.Roles)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "source": src})
}

func (s *Server) handleKBToggleRole(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		ID   string `json:"id"`
		Role string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	s.mu.Lock()
	updated, err := kb.ToggleRole(s.cfg.Knowledge, req.ID, req.Role)
	if err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.cfg.Knowledge = updated
	_, saveErr := config.Save(s.cfg)
	s.mu.Unlock()
	if saveErr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": saveErr.Error()})
		return
	}
	_ = s.store.AddAudit("kb_role", fmt.Sprintf("切换知识源 %s 角色授权：%s", req.ID, req.Role))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "items": updated})
}

func (s *Server) handleKBSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		Items []config.KnowledgeSource `json:"items"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	s.mu.Lock()
	s.cfg.Knowledge = kb.Normalize(req.Items)
	bak, err := config.Save(s.cfg)
	items := s.cfg.Knowledge
	s.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	_ = s.store.AddAudit("kb_save", fmt.Sprintf("保存知识库编排（共 %d 个知识源）", len(items)))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "items": items, "backup": bak})
}

func (s *Server) handleModelsGet(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	var pc *persona.Client
	var personaRoles *persona.ModelRolesSnapshot
	if c, err := persona.NewFromConfig(&cfg); err == nil {
		pc = c
		if snap, err := c.GetModelRoles(ctx); err == nil {
			personaRoles = snap
		}
	}
	q, _ := s.resolveQuota(ctx, &cfg, pc)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"models":        cfg.Models,
		"drift":         models.CheckDrift(cfg.Models),
		"quota":         q,
		"persona_roles": personaRoles,
	})
}

func (s *Server) handleModelsMode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		Mode      string `json:"mode"`
		Confirmed bool   `json:"confirmed"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	if !req.Confirmed {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "切换模型路由前需二次确认（confirmed=true）"})
		return
	}
	s.mu.Lock()
	next := s.cfg.Models
	if err := models.SwitchMode(&next, req.Mode); err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.cfg.Models = next
	bak, err := config.Save(s.cfg)
	cfgCopy := *s.cfg.Clone()
	s.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	syncedCount, personaSynced := 0, false
	var pc *persona.Client
	if c, cErr := persona.NewFromConfig(&cfgCopy); cErr == nil {
		pc = c
		if n, ok, _ := c.SyncRoleModelsToPersona(r.Context(), next.Roles); ok {
			syncedCount, personaSynced = n, true
		}
	}
	q, _ := s.resolveQuota(r.Context(), &cfgCopy, pc)
	_ = s.store.AddAudit("model_mode", fmt.Sprintf("切换模型路由模式为：%s（Persona同步=%v）", req.Mode, personaSynced))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"models":         next,
		"backup":         bak,
		"quota":          q,
		"persona_synced": personaSynced,
		"synced_count":   syncedCount,
	})
}

func (s *Server) handleModelsSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		Models    config.ModelRoutingConfig `json:"models"`
		Confirmed bool                      `json:"confirmed"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	if !req.Confirmed {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "保存模型配置矩阵前必须通过二次确认"})
		return
	}
	if drift := models.CheckDrift(req.Models); len(drift) > 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "配置存在漂移：" + strings.Join(drift, "；")})
		return
	}
	s.mu.Lock()
	s.cfg.Models = req.Models
	bak, err := config.Save(s.cfg)
	cfgCopy := *s.cfg.Clone()
	s.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	syncedCount, personaSynced := 0, false
	var pc *persona.Client
	if c, cErr := persona.NewFromConfig(&cfgCopy); cErr == nil {
		pc = c
		if n, ok, _ := c.SyncRoleModelsToPersona(r.Context(), req.Models.Roles); ok {
			syncedCount, personaSynced = n, true
		}
	}
	q, _ := s.resolveQuota(r.Context(), &cfgCopy, pc)
	_ = s.store.AddAudit("model_save", fmt.Sprintf("原子保存 9 角色模型路由矩阵（Persona同步=%v，变更 %d 项）", personaSynced, syncedCount))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"models":         req.Models,
		"backup":         bak,
		"quota":          q,
		"persona_synced": personaSynced,
		"synced_count":   syncedCount,
	})
}

func (s *Server) handleQuotaSimulate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		RemainingPct int  `json:"remaining_pct"`
		ResetLive    bool `json:"reset_live"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || (!req.ResetLive && (req.RemainingPct < 0 || req.RemainingPct > 100)) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "remaining_pct 需在 0~100 之间"})
		return
	}
	s.mu.Lock()
	if req.ResetLive {
		s.simQuotaPct = -1
	} else {
		s.simQuotaPct = req.RemainingPct
	}
	cfgCopy := *s.cfg.Clone()
	s.mu.Unlock()
	var pc *persona.Client
	if c, err := persona.NewFromConfig(&cfgCopy); err == nil {
		pc = c
	}
	q, _ := s.resolveQuota(r.Context(), &cfgCopy, pc)
	effPct := q.RemainingPct
	if effPct < 0 {
		effPct = 100
	}
	effSecond, fbSecond := models.ResolveEffectiveRole(cfgCopy.Models, "second_review", effPct)
	effDigest, fbDigest := models.ResolveEffectiveRole(cfgCopy.Models, "digest", effPct)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"quota":            q,
		"second_review":    effSecond,
		"second_fallback":  fbSecond,
		"digest_effective": effDigest,
		"digest_fallback":  fbDigest,
	})
}

func (s *Server) handlePresetsList(w http.ResponseWriter, _ *http.Request) {
	presets := loadPresets(s.presetsDir)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "presets": presets})
}

func (s *Server) handlePresetsApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		Name   string         `json:"name"`
		Custom *config.Preset `json:"custom"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	var chosen *config.Preset
	if req.Custom != nil {
		chosen = req.Custom
	} else {
		for _, p := range loadPresets(s.presetsDir) {
			if p.Name == req.Name {
				cp := p
				chosen = &cp
				break
			}
		}
	}
	if chosen == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "未找到对应预设模板"})
		return
	}
	s.mu.Lock()
	s.cfg.ApplyPreset(*chosen)
	bak, err := config.Save(s.cfg)
	s.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	_ = s.store.AddAudit("preset", "已导入外部工作流模板："+chosen.Name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "preset": chosen.Name, "backup": bak})
}

func (s *Server) handleConfigGetSave(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.mu.Lock()
		cfg := *s.cfg.Clone()
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": cfg})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET or POST required"})
		return
	}
	var req struct {
		PersonaURL       string            `json:"persona_url"`
		PersonaHome      string            `json:"persona_home"`
		DefaultCWD       string            `json:"default_cwd"`
		Workspaces       map[string]string `json:"workspaces"`
		MaxConcurrent    int               `json:"max_concurrent"`
		PromptTemplate   string            `json:"prompt_template"`
		AllowGroupAt     *bool             `json:"allow_group_at"`
		AllowedGroupIDs  *[]string         `json:"allowed_group_ids"`
		CatchupIntervalS int               `json:"catchup_interval_s"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	s.mu.Lock()
	next := *s.cfg.Clone()
	if req.PersonaURL != "" {
		next.PersonaURL = req.PersonaURL
	}
	if req.PersonaHome != "" {
		next.PersonaHome = req.PersonaHome
	}
	if req.DefaultCWD != "" {
		next.DefaultCWD = req.DefaultCWD
	}
	if req.Workspaces != nil {
		next.Workspaces = req.Workspaces
	}
	if req.MaxConcurrent > 0 {
		next.MaxConcurrent = req.MaxConcurrent
	}
	if req.PromptTemplate != "" {
		next.PromptTemplate = req.PromptTemplate
	}
	if req.AllowGroupAt != nil {
		next.AllowGroupAt = *req.AllowGroupAt
	}
	if req.AllowedGroupIDs != nil {
		var clean []string
		for _, id := range *req.AllowedGroupIDs {
			if s := strings.TrimSpace(id); s != "" {
				clean = append(clean, s)
			}
		}
		next.AllowedGroupIDs = clean
	}
	if req.CatchupIntervalS >= 15 && req.CatchupIntervalS <= 600 {
		next.CatchupIntervalS = req.CatchupIntervalS
	}
	bak, err := config.Save(&next)
	if err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	*s.cfg = *next.Clone()
	s.mu.Unlock()
	if req.MaxConcurrent > 0 && s.store != nil {
		mc := next.MaxConcurrent
		_, _ = s.store.UpdateQueueControl(next.MaxConcurrent, next.EffectiveQueue().MaxQueueSize, &mc, nil, nil)
	}
	_ = s.store.AddAudit("config_save", "更新基础与工作区配置")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "backup": bak, "config": next})
}

func loadPresets(dir string) []config.Preset {
	var out []config.Preset
	if dir != "" {
		if entries, err := os.ReadDir(dir); err == nil {
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
					continue
				}
				if b, err := os.ReadFile(filepath.Join(dir, e.Name())); err == nil {
					var p config.Preset
					if json.Unmarshal(b, &p) == nil && p.Name != "" {
						out = append(out, p)
					}
				}
			}
		}
	}
	if len(out) == 0 {
		out = append(out, config.Preset{
			Name:           "personal-minimal",
			Title:          "个人轻量办公模板",
			Description:    "内置轻量默认模板：飞书派活、未读分拣与早晚报推送。",
			PromptTemplate: config.Default("").PromptTemplate,
		})
	}
	return out
}
