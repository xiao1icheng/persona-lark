// Author: xiaolicheng
package studio

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
)

// workRoleItem augments config.WorkRole with sync metadata for UI rendering.
type workRoleItem struct {
	config.WorkRole
	InPersona bool `json:"in_persona"`
}

func (s *Server) mergeWorkRolesWithPersona(ctx context.Context, cfg *config.Config) (items []workRoleItem, personaOnline bool, syncedFromPersona int) {
	localRoles := cfg.EffectiveWorkRoles()
	byID := map[string]int{}
	items = make([]workRoleItem, 0, len(localRoles))
	for _, r := range localRoles {
		byID[strings.ToLower(r.ID)] = len(items)
		items = append(items, workRoleItem{WorkRole: r})
	}

	pc, err := persona.NewFromConfig(cfg)
	if err != nil {
		return items, false, 0
	}
	snap, err := pc.GetModelRoles(ctx)
	if err != nil || snap == nil {
		return items, false, 0
	}
	personaOnline = true
	for _, pr := range snap.Roles {
		pid := strings.ToLower(strings.TrimSpace(pr.ID))
		if pid == "" || pid == "supervise" {
			continue
		}
		if idx, exists := byID[pid]; exists {
			items[idx].InPersona = true
			if items[idx].Launcher == "" && pr.Launcher != "" {
				items[idx].Launcher = pr.Launcher
			}
			if items[idx].Model == "" && pr.Model != "" {
				items[idx].Model = pr.Model
			}
			continue
		}
		// Surface custom roles created directly in Persona Hub so both sides stay bi-directionally visible.
		group := "custom"
		switch {
		case strings.HasPrefix(pid, "dev") || pr.PipelineKind == "implement":
			group = "dev"
		case strings.HasPrefix(pid, "review") || pr.PipelineKind == "review":
			group = "review"
		case strings.HasPrefix(pid, "pm"):
			group = "pm"
		case strings.HasPrefix(pid, "design") || pr.PipelineKind == "design":
			group = "design"
		case strings.HasPrefix(pid, "fast"):
			group = "fast"
		}
		prov := config.NormalizeWorkRoleProvider(strings.Split(pr.Launcher, "@")[0])
		if prov == "" {
			prov = "agy"
		}
		wr := config.WorkRole{
			ID:          pid,
			DisplayName: strings.TrimSpace(pr.DisplayName),
			Group:       group,
			Provider:    prov,
			Launcher:    pr.Launcher,
			Model:       pr.Model,
			Effort:      pr.Effort,
			ReadOnly:    pr.ReadOnly,
			Worktree:    pr.PipelineWorktree,
			Enabled:     true,
			Description: pr.Description,
			Prompt:      pr.Prompt,
		}
		if wr.DisplayName == "" {
			wr.DisplayName = "@" + pid
		}
		byID[pid] = len(items)
		items = append(items, workRoleItem{WorkRole: wr, InPersona: true})
		syncedFromPersona++
	}
	return items, personaOnline, syncedFromPersona
}

func (s *Server) buildWorkRolesResponse(ctx context.Context) map[string]any {
	s.mu.Lock()
	cfgCopy := *s.cfg.Clone()
	s.mu.Unlock()

	items, personaOnline, _ := s.mergeWorkRolesWithPersona(ctx, &cfgCopy)
	enabledCount := 0
	for _, it := range items {
		if it.Enabled {
			enabledCount++
		}
	}
	qSnap := s.store.GetQueueSnapshot(cfgCopy.MaxConcurrent, cfgCopy.EffectiveQueue().MaxQueueSize, 1)
	maxConc := qSnap.Control.MaxConcurrent
	capacityHint := ""
	if enabledCount > maxConc {
		capacityHint = fmt.Sprintf("当前启用了 %d 个工作角色，但同时执行并发槽位为 %d；如需同时跑更多角色，可在「任务队列看板」调高并发数。", enabledCount, maxConc)
	}
	return map[string]any{
		"ok":             true,
		"roles":          items,
		"templates":      config.WorkRoleTemplates(),
		"enabled_count":  enabledCount,
		"total_count":    len(items),
		"max_concurrent": maxConc,
		"capacity_hint":  capacityHint,
		"persona_online": personaOnline,
	}
}

func (s *Server) handleWorkRoles(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.buildWorkRolesResponse(r.Context()))
	case http.MethodPost:
		s.handleWorkRolesAction(w, r)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET or POST required"})
	}
}

func (s *Server) handleWorkRolesAction(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Action   string          `json:"action"` // upsert | scale | template | toggle | delete | preset | sync
		Role     config.WorkRole `json:"role"`
		ID       string          `json:"id"`
		Group    string          `json:"group"`
		Template string          `json:"template"`
		Preset   string          `json:"preset"`
		Enabled  *bool           `json:"enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32768)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}

	action := strings.ToLower(strings.TrimSpace(req.Action))
	var (
		msg        string
		upsertList []config.WorkRole
		deleteID   string
	)

	s.mu.Lock()
	nextCfg := *s.cfg.Clone()
	nextCfg.WorkRoles = nextCfg.EffectiveWorkRoles()

	switch action {
	case "upsert":
		role := req.Role
		if strings.TrimSpace(role.Group) == "" {
			role.Group = "custom"
		}
		if strings.TrimSpace(role.Provider) == "" {
			role.Provider = "agy"
		}
		if err := nextCfg.UpsertWorkRole(role); err != nil {
			s.mu.Unlock()
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		saved, _ := nextCfg.FindWorkRole(role.ID)
		upsertList = append(upsertList, saved)
		msg = fmt.Sprintf("已保存工作角色 @%s（%s）", saved.ID, saved.DisplayName)

	case "scale":
		group := config.NormalizeWorkRoleGroup(req.Group)
		if group == "" {
			group = "dev"
		}
		scaled := nextCfg.NextScaledWorkRole(group)
		if err := nextCfg.UpsertWorkRole(scaled); err != nil {
			s.mu.Unlock()
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		upsertList = append(upsertList, scaled)
		msg = fmt.Sprintf("已扩容新增 @%s（%s · %s）", scaled.ID, scaled.DisplayName, scaled.Provider)

	case "template":
		tplID := strings.ToLower(strings.TrimSpace(req.Template))
		var chosen *config.WorkRole
		for _, t := range config.WorkRoleTemplates() {
			if t.ID == tplID {
				cp := t
				chosen = &cp
				break
			}
		}
		if chosen == nil {
			s.mu.Unlock()
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "未找到该角色模板：" + tplID})
			return
		}
		// If template ID already exists, clone as numbered variant (e.g. qa2).
		if _, exists := nextCfg.FindWorkRole(chosen.ID); exists {
			base := chosen.ID
			for i := 2; i <= 32; i++ {
				cand := fmt.Sprintf("%s%d", base, i)
				if _, taken := nextCfg.FindWorkRole(cand); !taken {
					chosen.ID = cand
					chosen.DisplayName = strings.ReplaceAll(chosen.DisplayName, "@"+base, "@"+cand)
					chosen.Prompt = strings.ReplaceAll(chosen.Prompt, "@"+base, "@"+cand)
					break
				}
			}
		}
		if err := nextCfg.UpsertWorkRole(*chosen); err != nil {
			s.mu.Unlock()
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		upsertList = append(upsertList, *chosen)
		msg = fmt.Sprintf("已按模板新增 @%s（%s）", chosen.ID, chosen.DisplayName)

	case "toggle":
		id := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(req.ID), "@"))
		cur, ok := nextCfg.FindWorkRole(id)
		if !ok {
			s.mu.Unlock()
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "未找到角色 @" + id})
			return
		}
		if req.Enabled != nil {
			cur.Enabled = *req.Enabled
		} else {
			cur.Enabled = !cur.Enabled
		}
		if err := nextCfg.UpsertWorkRole(cur); err != nil {
			s.mu.Unlock()
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if cur.Enabled {
			upsertList = append(upsertList, cur)
			msg = fmt.Sprintf("已启用工作角色 @%s", cur.ID)
		} else {
			msg = fmt.Sprintf("已暂停工作角色 @%s（保留配置，随时可恢复）", cur.ID)
		}

	case "delete":
		id := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(req.ID), "@"))
		if err := nextCfg.DeleteWorkRole(id); err != nil {
			s.mu.Unlock()
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		deleteID = id
		msg = fmt.Sprintf("已删除工作角色 @%s", id)

	case "preset":
		roles, err := config.WorkRolePreset(req.Preset)
		if err != nil {
			s.mu.Unlock()
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		nextCfg.WorkRoles = roles
		upsertList = append(upsertList, roles...)
		msg = fmt.Sprintf("已应用团队规模预设「%s」（共 %d 个工作角色）", req.Preset, len(roles))

	case "sync":
		// Pull any custom Persona roles into local config and push all enabled local roles to Persona Hub.
		s.mu.Unlock()
		items, online, pulled := s.mergeWorkRolesWithPersona(r.Context(), &nextCfg)
		if !online {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":             true,
				"persona_synced": false,
				"message":        "当前未检测到在线 Persona Hub，已保持本地工作角色配置",
				"data":           s.buildWorkRolesResponse(r.Context()),
			})
			return
		}
		s.mu.Lock()
		merged := make([]config.WorkRole, 0, len(items))
		for _, it := range items {
			merged = append(merged, it.WorkRole)
		}
		nextCfg.WorkRoles = merged
		s.cfg.WorkRoles = merged
		_, saveErr := config.Save(s.cfg)
		cfgCopy := *s.cfg.Clone()
		s.mu.Unlock()
		if saveErr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": saveErr.Error()})
			return
		}
		pushed := 0
		if pc, err := persona.NewFromConfig(&cfgCopy); err == nil {
			for _, wr := range merged {
				if !wr.Enabled {
					continue
				}
				if ok, _ := pc.UpsertModelRoleToPersona(r.Context(), wr); ok {
					pushed++
				}
			}
		}
		_ = s.store.AddAudit("work_roles_sync", fmt.Sprintf("双向同步工作角色（拉入 %d 个，推送 %d 个）", pulled, pushed))
		resp := s.buildWorkRolesResponse(r.Context())
		resp["persona_synced"] = true
		resp["message"] = fmt.Sprintf("已完成与 Persona Hub 双向同步（拉入 %d 个，同步 %d 个）", pulled, pushed)
		writeJSON(w, http.StatusOK, resp)
		return

	default:
		s.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "不支持的操作：" + action})
		return
	}

	s.cfg.WorkRoles = nextCfg.WorkRoles
	_, err := config.Save(s.cfg)
	cfgCopy := *s.cfg.Clone()
	s.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	personaSynced := false
	if pc, pErr := persona.NewFromConfig(&cfgCopy); pErr == nil {
		if deleteID != "" {
			if ok, _ := pc.DeleteModelRoleFromPersona(r.Context(), deleteID); ok {
				personaSynced = true
			}
		}
		for _, wr := range upsertList {
			if ok, _ := pc.UpsertModelRoleToPersona(r.Context(), wr); ok {
				personaSynced = true
			}
		}
	}
	if personaSynced {
		msg += "（已同步至 Persona Hub）"
	}
	_ = s.store.AddAudit("work_roles_"+action, msg)

	resp := s.buildWorkRolesResponse(r.Context())
	resp["persona_synced"] = personaSynced
	resp["message"] = msg
	writeJSON(w, http.StatusOK, resp)
}
