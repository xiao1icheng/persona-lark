// Author: xiaolicheng
package studio

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/kbsync"
	"github.com/xiao1icheng/persona-lark/internal/lark"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"github.com/xiao1icheng/persona-lark/internal/teamcollab"
)

func (s *Server) handleLarkProfiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET required"})
		return
	}
	s.mu.Lock()
	bin := s.cfg.LarkBin
	s.mu.Unlock()
	profiles, err := lark.ListCLIProfiles(r.Context(), bin)
	recommended := ""
	for _, p := range profiles {
		if p.HasUserLogin && p.Active {
			recommended = p.Name
			break
		}
	}
	if recommended == "" {
		for _, p := range profiles {
			if p.HasUserLogin {
				recommended = p.Name
				break
			}
		}
	}
	resp := map[string]any{
		"ok":                       err == nil,
		"profiles":                 profiles,
		"recommended_user_profile": recommended,
	}
	if err != nil {
		resp["error"] = redact.Text(err.Error())
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleKBStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET required"})
		return
	}
	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()
	st := kbsync.Status(&cfg)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"status":         st,
		"knowledge_sync": cfg.EffectiveKnowledgeSync(),
	})
}

func (s *Server) handleKBProfileSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		Enabled   *bool  `json:"enabled"`
		Profile   string `json:"profile"`
		StaleDays int    `json:"stale_days"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	prof := strings.TrimSpace(req.Profile)
	if strings.HasPrefix(prof, "-") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "lark-cli profile 不能以 '-' 开头"})
		return
	}
	s.mu.Lock()
	next := *s.cfg.Clone()
	ks := next.EffectiveKnowledgeSync()
	if req.Enabled != nil {
		b := *req.Enabled
		ks.Enabled = &b
	}
	ks.Profile = prof
	if req.StaleDays > 0 {
		ks.StaleDays = req.StaleDays
	}
	next.KnowledgeSync = &ks
	if err := next.Validate(); err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	bak, err := config.Save(&next)
	if err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	*s.cfg = *next.Clone()
	s.mu.Unlock()
	_ = s.store.AddAudit("kb_profile_save", fmt.Sprintf("更新云端知识库同步配置（profile=%s, stale_days=%d）", ks.Profile, ks.StaleDays))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "knowledge_sync": ks, "backup": bak})
}

func (s *Server) handleKBSync(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	if !s.kbSyncMu.TryLock() {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "kb_sync_busy", "message": "云端知识库同步正在进行中，请稍后再试"})
		return
	}
	defer s.kbSyncMu.Unlock()

	var req struct {
		SourceID string `json:"source_id"`
		Profile  string `json:"profile"`
		DryRun   bool   `json:"dry_run"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req)
	}
	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()

	res := kbsync.Sync(r.Context(), &cfg, kbsync.SyncOptions{
		OnlySourceID: strings.TrimSpace(req.SourceID),
		Profile:      strings.TrimSpace(req.Profile),
		DryRun:       req.DryRun,
	})
	if !req.DryRun {
		_ = s.store.AddAudit("kb_sync", fmt.Sprintf("云端知识库同步完成（ok=%v, fetched=%d, unchanged=%d, redactions=%d）", res.OK, res.Fetched, res.Unchanged, res.Redactions))
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleKBQuery(w http.ResponseWriter, r *http.Request) {
	var opts kbsync.QueryOptions
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		opts.Query = strings.TrimSpace(q.Get("q"))
		if opts.Query == "" {
			opts.Query = strings.TrimSpace(q.Get("query"))
		}
		opts.Scope = strings.TrimSpace(q.Get("scope"))
		opts.Role = strings.TrimSpace(q.Get("role"))
		if n, err := strconv.Atoi(strings.TrimSpace(q.Get("top_k"))); err == nil {
			opts.TopK = n
		}
		if n, err := strconv.Atoi(strings.TrimSpace(q.Get("stale_days"))); err == nil {
			opts.StaleDays = n
		}
	case http.MethodPost:
		var req struct {
			Query     string `json:"query"`
			Scope     string `json:"scope"`
			Role      string `json:"role"`
			TopK      int    `json:"top_k"`
			StaleDays int    `json:"stale_days"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
			return
		}
		opts = kbsync.QueryOptions{
			Query:     req.Query,
			Scope:     req.Scope,
			Role:      req.Role,
			TopK:      req.TopK,
			StaleDays: req.StaleDays,
		}
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET or POST required"})
		return
	}

	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()
	res := kbsync.Query(&cfg, opts)
	code := http.StatusOK
	if !res.OK {
		code = http.StatusBadRequest
	}
	writeJSON(w, code, res)
}

func (s *Server) handleTeamStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET required"})
		return
	}
	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"status": teamcollab.Status(&cfg),
		"config": cfg.EffectiveTeamCollab(),
	})
}

func (s *Server) handleTeamSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req config.TeamCollabConfig
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	req.Profile = strings.TrimSpace(req.Profile)
	req.MemberName = strings.TrimSpace(req.MemberName)
	req.HubLabel = strings.TrimSpace(req.HubLabel)
	req.FeedChatID = strings.TrimSpace(req.FeedChatID)
	req.BaseAppToken = strings.TrimSpace(req.BaseAppToken)
	req.BaseURL = strings.TrimSpace(req.BaseURL)
	req.Tables.ActiveWork = strings.TrimSpace(req.Tables.ActiveWork)
	req.Tables.Pitfalls = strings.TrimSpace(req.Tables.Pitfalls)
	req.Tables.Releases = strings.TrimSpace(req.Tables.Releases)
	req.Identity = strings.TrimSpace(req.Identity)
	if req.Identity == "" {
		req.Identity = "user"
	}
	if req.StaleLockHours <= 0 {
		req.StaleLockHours = teamcollab.DefaultStaleLockHours
	}
	req.UpdatedAt = time.Now().UTC().Format(time.RFC3339)

	s.mu.Lock()
	next := *s.cfg.Clone()
	next.TeamCollab = &req
	if err := next.Validate(); err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	bak, err := config.Save(&next)
	if err != nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	*s.cfg = *next.Clone()
	s.mu.Unlock()

	_ = s.store.AddAudit("team_collab_save", fmt.Sprintf("保存 A2A 团队通气协同配置（enabled=%v, member=%s）", req.Enabled, req.MemberName))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"backup": bak,
		"status": teamcollab.Status(&next),
		"config": next.EffectiveTeamCollab(),
	})
}

func (s *Server) handleTeamInitBase(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	if !s.teamInitMu.TryLock() {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "team_init_busy", "message": "正在创建共享 Base，请稍候"})
		return
	}
	defer s.teamInitMu.Unlock()

	var req struct {
		Name        string `json:"name"`
		Profile     string `json:"profile"`
		WriteConfig *bool  `json:"write_config"`
		Force       bool   `json:"force"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req)
	}
	writeCfg := true
	if req.WriteConfig != nil {
		writeCfg = *req.WriteConfig
	}

	s.mu.Lock()
	cfgCopy := *s.cfg.Clone()
	s.mu.Unlock()

	res := teamcollab.InitBase(r.Context(), &cfgCopy, teamcollab.InitBaseOptions{
		Name:        strings.TrimSpace(req.Name),
		Profile:     strings.TrimSpace(req.Profile),
		WriteConfig: false,
		Force:       req.Force,
	})
	if res.OK && writeCfg {
		s.mu.Lock()
		next := *s.cfg.Clone()
		tc := next.EffectiveTeamCollab()
		tc.Enabled = true
		if prof := strings.TrimSpace(req.Profile); prof != "" {
			tc.Profile = prof
		} else if tc.Profile == "" {
			tc.Profile = teamcollab.ResolveProfile(r.Context(), &next, "")
		}
		tc.BaseAppToken = res.BaseAppToken
		tc.BaseURL = res.BaseURL
		tc.Tables = res.Tables
		tc.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		next.TeamCollab = &tc
		if _, sErr := config.Save(&next); sErr != nil {
			s.mu.Unlock()
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "config_save_failed:" + sErr.Error(), "base_app_token": res.BaseAppToken, "tables": res.Tables})
			return
		}
		*s.cfg = *next.Clone()
		s.mu.Unlock()
		_ = s.store.AddAudit("team_init_base", "已创建 A2A 团队共享 Base 并写入配置")
	}
	code := http.StatusOK
	if !res.OK {
		code = http.StatusBadRequest
	}
	writeJSON(w, code, res)
}

func (s *Server) handleTeamFeed(w http.ResponseWriter, r *http.Request) {
	var opts teamcollab.FeedOptions
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		if h, err := strconv.Atoi(strings.TrimSpace(q.Get("hours"))); err == nil && h > 0 {
			opts.Hours = h
		}
		opts.Refresh = q.Get("refresh") == "1" || strings.EqualFold(q.Get("refresh"), "true")
		opts.Profile = strings.TrimSpace(q.Get("profile"))
	case http.MethodPost:
		var req struct {
			Hours   int    `json:"hours"`
			Refresh bool   `json:"refresh"`
			Profile string `json:"profile"`
		}
		if r.Body != nil {
			_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req)
		}
		opts.Hours = req.Hours
		opts.Refresh = req.Refresh
		opts.Profile = strings.TrimSpace(req.Profile)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET or POST required"})
		return
	}

	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()
	res := teamcollab.FetchFeed(r.Context(), &cfg, opts)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleTeamConflicts(w http.ResponseWriter, r *http.Request) {
	var opts teamcollab.ConflictOptions
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		opts.Repo = strings.TrimSpace(q.Get("repo"))
		opts.Branch = strings.TrimSpace(q.Get("branch"))
		opts.Module = strings.TrimSpace(q.Get("module"))
		opts.Refresh = q.Get("refresh") == "1" || strings.EqualFold(q.Get("refresh"), "true")
		opts.Profile = strings.TrimSpace(q.Get("profile"))
	case http.MethodPost:
		var req struct {
			Repo    string `json:"repo"`
			Branch  string `json:"branch"`
			Module  string `json:"module"`
			Refresh bool   `json:"refresh"`
			Profile string `json:"profile"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
			return
		}
		opts = teamcollab.ConflictOptions{
			Repo:    strings.TrimSpace(req.Repo),
			Branch:  strings.TrimSpace(req.Branch),
			Module:  strings.TrimSpace(req.Module),
			Refresh: req.Refresh,
			Profile: strings.TrimSpace(req.Profile),
		}
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET or POST required"})
		return
	}

	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()
	res := teamcollab.CheckConflict(r.Context(), &cfg, opts)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleTeamClaimWork(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		Repo       string `json:"repo"`
		Branch     string `json:"branch"`
		Module     string `json:"module"`
		Status     string `json:"status"`
		Summary    string `json:"summary"`
		NotifyFeed bool   `json:"notify_feed"`
		Profile    string `json:"profile"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()
	res := teamcollab.ClaimWork(r.Context(), &cfg, teamcollab.ClaimWorkInput{
		Repo:       req.Repo,
		Branch:     req.Branch,
		Module:     req.Module,
		Status:     req.Status,
		Summary:    req.Summary,
		NotifyFeed: req.NotifyFeed,
		Profile:    req.Profile,
	})
	if res.OK {
		_ = s.store.AddAudit("team_claim_work", fmt.Sprintf("登记在改分支锁：%s@%s (%s)", req.Repo, req.Branch, req.Status))
	}
	code := http.StatusOK
	if !res.OK {
		code = http.StatusBadRequest
	}
	writeJSON(w, code, res)
}

func (s *Server) handleTeamPostPitfall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		Title       string `json:"title"`
		Tags        string `json:"tags"`
		Symptom     string `json:"symptom"`
		RootCause   string `json:"root_cause"`
		Fix         string `json:"fix"`
		EvidenceURL string `json:"evidence_url"`
		NotifyFeed  bool   `json:"notify_feed"`
		Profile     string `json:"profile"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()
	res := teamcollab.PostPitfall(r.Context(), &cfg, teamcollab.PitfallInput{
		Title:       req.Title,
		Tags:        req.Tags,
		Symptom:     req.Symptom,
		RootCause:   req.RootCause,
		Fix:         req.Fix,
		EvidenceURL: req.EvidenceURL,
		NotifyFeed:  req.NotifyFeed,
		Profile:     req.Profile,
	})
	if res.OK {
		_ = s.store.AddAudit("team_post_pitfall", "登记团队踩坑速记："+redact.Text(req.Title))
	}
	code := http.StatusOK
	if !res.OK {
		code = http.StatusBadRequest
	}
	writeJSON(w, code, res)
}

func (s *Server) handleTeamPostRelease(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		Project    string `json:"project"`
		Version    string `json:"version"`
		Env        string `json:"env"`
		Summary    string `json:"summary"`
		URL        string `json:"url"`
		NotifyFeed bool   `json:"notify_feed"`
		Profile    string `json:"profile"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()
	res := teamcollab.PostRelease(r.Context(), &cfg, teamcollab.ReleaseInput{
		Project:    req.Project,
		Version:    req.Version,
		Env:        req.Env,
		Summary:    req.Summary,
		URL:        req.URL,
		NotifyFeed: req.NotifyFeed,
		Profile:    req.Profile,
	})
	if res.OK {
		_ = s.store.AddAudit("team_post_release", fmt.Sprintf("登记发版通告：%s %s (%s)", req.Project, req.Version, req.Env))
	}
	code := http.StatusOK
	if !res.OK {
		code = http.StatusBadRequest
	}
	writeJSON(w, code, res)
}
