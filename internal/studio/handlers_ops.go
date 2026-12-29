// Author: xiaolicheng
package studio

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/xiao1icheng/persona-lark/internal/accountpool"
	"github.com/xiao1icheng/persona-lark/internal/alerts"
	"github.com/xiao1icheng/persona-lark/internal/archive"
	"github.com/xiao1icheng/persona-lark/internal/backup"
	"github.com/xiao1icheng/persona-lark/internal/cliupd"
	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/difftier"
	"github.com/xiao1icheng/persona-lark/internal/diskgc"
	"github.com/xiao1icheng/persona-lark/internal/doctor"
	"github.com/xiao1icheng/persona-lark/internal/envcheck"
	"github.com/xiao1icheng/persona-lark/internal/kbsync"
	"github.com/xiao1icheng/persona-lark/internal/lark"
	"github.com/xiao1icheng/persona-lark/internal/localkb"
	"github.com/xiao1icheng/persona-lark/internal/models"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"github.com/xiao1icheng/persona-lark/internal/scheduler"
	"github.com/xiao1icheng/persona-lark/internal/service"
	"github.com/xiao1icheng/persona-lark/internal/standalone"
	"github.com/xiao1icheng/persona-lark/internal/teamcollab"
	"github.com/xiao1icheng/persona-lark/internal/triage"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func (s *Server) resolveQuota(ctx context.Context, cfg *config.Config, pc *persona.Client) (models.QuotaSnapshot, persona.UsageSummary) {
	usage := pc.GetUsage(ctx, cfg.PersonaHome)
	s.mu.Lock()
	sim := s.simQuotaPct
	s.mu.Unlock()
	if sim >= 0 {
		q := models.BuildQuotaSnapshot(cfg.Models, sim)
		q.LiveSource = "simulation"
		q.Simulated = true
		return q, usage
	}
	wantProvider := "agy"
	if cfg.Models.Mode == "codex" {
		wantProvider = "codex"
	}
	var picked *persona.QuotaWindow
	for i := range usage.Windows {
		w := &usage.Windows[i]
		if w.Provider == wantProvider {
			if picked == nil || w.WindowMinutes < picked.WindowMinutes {
				picked = w
			}
		}
	}
	if picked == nil && len(usage.Windows) > 0 {
		picked = &usage.Windows[0]
	}
	if picked == nil {
		q := models.BuildQuotaSnapshot(cfg.Models, -1)
		q.LiveSource = usage.Source
		return q, usage
	}
	q := models.BuildQuotaSnapshot(cfg.Models, picked.RemainingPct)
	q.LiveSource = usage.Source
	q.WindowLabel = fmt.Sprintf("%s %s", picked.Provider, picked.Label)
	q.ResetsAt = picked.ResetsAt
	return q, usage
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	personaOnline := false
	personaVer := ""
	var pc *persona.Client
	if c, err := persona.NewFromConfig(&cfg); err == nil {
		pc = c
		if h, err := c.Health(ctx); err == nil && h.OK {
			personaOnline = true
			personaVer = h.Version
		}
	}

	quotaSnap, usageSum := s.resolveQuota(ctx, &cfg, pc)
	services := service.ProbeAll(ctx, &cfg, personaOnline)
	onlineServices := 0
	for _, sv := range services {
		if sv.Running {
			onlineServices++
		}
	}
	clis := s.cliMgr.CheckAll(ctx)
	cliInstalled := 0
	for _, c := range clis {
		if c.Installed {
			cliInstalled++
		}
	}
	snaps, _ := backup.ListSnapshots(cfg.Backup.BackupDir)
	dcfg := cfg.EffectiveDigest()
	vaultMeta := s.vault.Status([]string{"command_bot_secret", "digest_bot_secret", "tracker_token", dcfg.Yunxiao.TokenKey})
	scheds := scheduler.New(&cfg, s.store, scheduler.JobHandlers{}).ListStatus()
	accountSnap := accountpool.Open(cfg.StudioHome, cfg.EffectiveAccountPools()).SnapshotAll(time.Now().UTC())
	codexSnap := accountSnap.Providers["codex"]
	failoverState := models.LoadFailoverState(s.store)
	archiveStats := archive.Open(cfg.StudioHome).Stats()
	qSnap := s.store.GetQueueSnapshot(cfg.MaxConcurrent, cfg.EffectiveQueue().MaxQueueSize, 1)
	effectiveSerialize := qSnap.Control.EffectiveSerializeSameCWD(cfg.EffectiveNotifications().SerializeSameCWD)
	hubURL, hubSource := persona.ResolveHubURL(cfg.PersonaHome, cfg.PersonaURL)
	personaQueued, personaRunning, personaWaiting, personaDeferred := 0, 0, 0, 0
	personaRunningTasks, personaActiveSessions := 0, 0
	personaQueueErr := ""
	personaQueueStale := false
	if personaOnline || s.listPersonaTasks != nil || s.fetchPersonaLive != nil {
		live := s.fetchPersonaLiveSnapshotWithClient(ctx, pc, hubURL)
		merged := mergePersonaLiveQueue(qSnap, live)
		personaQueued = merged.personaQueued
		personaRunning = merged.personaRunning
		personaRunningTasks = merged.personaRunningTasks
		personaActiveSessions = merged.personaActiveSessions
		personaWaiting = merged.personaWaiting
		personaDeferred = merged.personaDeferred
		personaQueueErr = live.ErrorSummary
		personaQueueStale = live.Stale
	}
	workRoles := cfg.EffectiveWorkRoles()
	workRolesEnabled := 0
	for _, wr := range workRoles {
		if wr.Enabled {
			workRolesEnabled++
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"version": s.version,
		"queue_summary": map[string]any{
			"max_concurrent":          qSnap.Control.MaxConcurrent,
			"max_queue_size":          qSnap.Control.MaxQueueSize,
			"paused":                  qSnap.Control.Paused,
			"serialize_same_cwd":      effectiveSerialize,
			"running":                 len(qSnap.Running) + personaRunning,
			"bridge_running":          len(qSnap.Running),
			"persona_running":         personaRunning,
			"persona_running_tasks":   personaRunningTasks,
			"persona_active_sessions": personaActiveSessions,
			"waiting":                 len(qSnap.Waiting) + personaWaiting,
			"persona_waiting":         personaWaiting,
			"persona_deferred":        personaDeferred,
			"persona_stale":           personaQueueStale,
			"persona_error":           personaQueueErr,
			"queued":                  len(qSnap.Queued) + personaQueued,
			"bridge_queued":           len(qSnap.Queued),
			"persona_queued":          personaQueued,
			"backlog":                 len(qSnap.Backlog),
		},
		"persona_online":       personaOnline,
		"persona_version":      personaVer,
		"persona_url":          hubURL,
		"persona_url_source":   hubSource,
		"lark_sidebar_applink": persona.LarkSidebarAppLink(cfg.CommandBot.Domain, hubURL),
		"work_roles_count":     len(workRoles),
		"work_roles_enabled":   workRolesEnabled,
		"services":             services,
		"services_online":      onlineServices,
		"services_total":       len(services),
		"clis_installed":       cliInstalled,
		"clis_total":           len(clis),
		"quota":                quotaSnap,
		"usage":                usageSum,
		"schedules":            scheds,
		"models":               cfg.Models,
		"codex_pool":           codexSnap,
		"account_pools":        accountSnap,
		"failover":             failoverState,
		"digest":               dcfg,
		"archive":              archiveStats,
		"execution":            cfg.EffectiveExecution(),
		"standalone_providers": standalone.ProbeProviders(),
		"knowledge_count":      len(cfg.Knowledge),
		"kb_sync":              kbsync.Status(&cfg),
		"team_collab":          teamcollab.Status(&cfg),
		"backup_count":         len(snaps),
		"vault":                vaultMeta,
		"vault_backend":        s.vault.BackendName(),
		"tasks":                s.store.ListTasks(15),
		"outbox_pending":       s.store.PendingOutboxCount(),
		"outbox_unknown":       s.store.UnknownOutboxCount(),
		"outbox_metrics":       s.store.OutboxStats(),
		"write_gate":           s.store.WriteGateStatus(),
		"leader_lease":         s.store.CurrentLease(),
		"outbox":               s.store.ListOutbox(15),
		"disk_watermark":       diskgc.CheckWatermark(cfg.StudioHome),
		"resolved_lark_bin":    config.ResolveBinary(cfg.LarkBin),
		"allow_group_at":       cfg.AllowGroupAt,
		"allowed_group_ids":    cfg.AllowedGroupIDs,
		"catchup_interval_s":   cfg.CatchupIntervalS,
		"triage_items":         s.store.ListTriageItems(10),
		"audit":                s.store.ListAudit(20),
		"preset":               cfg.PresetName,
		"command_bot":          cfg.CommandBot,
		"digest_bot":           cfg.DigestBot,
		"owner_configured":     cfg.OwnerOpenID != "",
	})
}

func (s *Server) handleEnv(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()
	rep := envcheck.Run(r.Context(), &cfg)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "report": rep})
}

func (s *Server) handleCLIs(w http.ResponseWriter, r *http.Request) {
	list := s.cliMgr.CheckAll(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "items": list})
}

func (s *Server) handleCLIUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		ID     string `json:"id"`
		DryRun bool   `json:"dry_run"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	if req.ID == "" || req.ID == "all" {
		res := s.cliMgr.UpdateAll(r.Context(), req.DryRun)
		_ = s.store.AddAudit("cli_update", fmt.Sprintf("执行 6-CLI 统一检查/更新（dry_run=%v）", req.DryRun))
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "results": res})
		return
	}
	one := s.cliMgr.UpdateOne(r.Context(), req.ID, req.DryRun)
	_ = s.store.AddAudit("cli_update", fmt.Sprintf("CLI %s 更新状态：%s", req.ID, one.Status))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "results": []cliupd.UpdateOutcome{one}})
}

func (s *Server) handleServiceInstall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	s.mu.Lock()
	home := s.cfg.StudioHome
	s.mu.Unlock()
	unitPath, err := service.Install(r.Context(), s.binPath, home)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	studioUnit, studioErr := service.InstallStudio(r.Context(), s.binPath, home, strings.TrimSpace(os.Getenv("STUDIO_INBOX_PROFILE")))
	_ = s.store.AddAudit("service_install", "已注册并启动后台常驻服务："+unitPath)
	resp := map[string]any{"ok": true, "unit_path": unitPath}
	if studioErr == nil && studioUnit != "" {
		resp["studio_unit_path"] = studioUnit
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleServiceUninstall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	if err := service.Uninstall(r.Context()); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	_ = s.store.AddAudit("service_uninstall", "已卸载后台常驻服务（全部数据与配置已完整保留）")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已停止并移除后台自启项，所有配置、备份与知识库均完整保留"})
}

func (s *Server) handleServiceDrain(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	s.mu.Lock()
	home := s.cfg.StudioHome
	s.mu.Unlock()
	msg, err := service.TriggerDrain(home)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	_ = s.store.AddAudit("service_drain", msg)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg})
}

func (s *Server) handleDoctor(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()
	rep := doctor.Run(r.Context(), &cfg, s.vault)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "report": rep})
}

func (s *Server) handleDoctorTestCard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		Lane string `json:"lane"` // command | digest
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()
	mid, err := doctor.SendAcceptanceCard(r.Context(), &cfg, req.Lane, s.version)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": redact.Text(err.Error())})
		return
	}
	_ = s.store.AddAudit("test_card", "已发送 Card 2.0 验收测试卡（lane="+req.Lane+"）")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message_id": mid})
}

func (s *Server) handleTriageRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		Items      []triage.RawInboxItem `json:"items"`
		PushToChat bool                  `json:"push_to_chat"`
		UsePersona bool                  `json:"use_persona"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	if len(req.Items) == 0 {
		req.Items = []triage.RawInboxItem{
			{Source: "group", Title: "接口联调字段对齐", Body: "需要确认新版字段映射是否找接口负责人直接对齐？", EvidenceHint: "对应 PR 尚未合并，需负责人确认"},
			{Source: "dm", Title: "昨日缺陷回归确认", Body: "测试已验证通过，状态已解决并关单。", AlreadyDone: true, EvidenceHint: "流水线已绿并关闭"},
			{Source: "alert", Title: "晚间灰度发布窗口审批", Body: "请批准今晚 20:00 灰度窗口是否按计划放量。", EvidenceHint: "只读预检全部通过"},
		}
	}
	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()
	var commandClient *lark.CLIClient
	if req.PushToChat && cfg.CommandBot.Enabled {
		commandClient = lark.NewCLIClient(cfg.LarkBin, cfg.CommandBot.Profile)
	}
	var verifier triage.BatchVerifier
	if req.UsePersona {
		if pc, err := persona.NewFromConfig(&cfg); err == nil {
			verifier = triage.NewPersonaBatchVerifier(pc, &cfg, time.Second)
		}
	}
	runner := triage.NewRunner(&cfg, s.store, commandClient, verifier)
	rep, err := runner.Run(r.Context(), req.Items, req.PushToChat)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": redact.Text(err.Error()), "report": rep})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "report": rep})
}

func (s *Server) handleSchedules(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()
	jobs := scheduler.New(&cfg, s.store, scheduler.JobHandlers{}).ListStatus()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "schedules": jobs})
}

func (s *Server) handleAlertIncident(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var payload alerts.IncidentPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效告警 JSON"})
		return
	}
	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()
	var digestClient *lark.CLIClient
	if cfg.DigestBot.Enabled {
		digestClient = lark.NewCLIClient(cfg.LarkBin, cfg.DigestBot.Profile)
	}
	res, err := alerts.HandleIncident(r.Context(), &cfg, s.store, digestClient, payload)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": redact.Text(err.Error()), "result": res})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleBackupsList(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	bk := s.cfg.Backup
	s.mu.Unlock()
	snaps, err := backup.ListSnapshots(bk.BackupDir)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": bk, "snapshots": snaps})
}

func (s *Server) handleBackupsRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()
	res := backup.RunOnce(r.Context(), &cfg)
	if res.OK {
		s.mu.Lock()
		s.cfg.Backup.LastRunAt = time.Now().Format(time.RFC3339)
		s.cfg.Backup.LastStatus = "ok"
		_, _ = config.Save(s.cfg)
		s.mu.Unlock()
		_ = s.store.AddAudit("backup", res.Message)
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleInbox(w http.ResponseWriter, r *http.Request) {
	mon, starting, initErr := s.inboxState()
	if mon == nil {
		if starting {
			writeJSON(w, 200, map[string]any{
				"disabled":     false,
				"initializing": true,
				"warning":      "个人飞书消息监控正在后台初始化，请稍候点击刷新",
				"drafts":       []any{},
			})
			return
		}
		if initErr != "" {
			writeJSON(w, 200, map[string]any{
				"disabled": true,
				"warning":  "个人飞书消息监控初始化失败：" + initErr,
			})
			return
		}
		writeJSON(w, 200, map[string]bool{"disabled": true})
		return
	}
	if r.Method == "GET" {
		writeJSON(w, 200, mon.Snapshot())
		return
	}
	var a struct {
		Key    string `json:"key"`
		Choice string `json:"choice"`
		Text   string `json:"text"`
	}
	if r.Method != "POST" || json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384)).Decode(&a) != nil {
		http.Error(w, "invalid decision", 400)
		return
	}
	status, err := mon.DecideWithText(r.Context(), a.Key, a.Choice, "", a.Text)
	if err != nil {
		writeJSON(w, 409, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]string{"status": status})
}

func (s *Server) handleTodos(w http.ResponseWriter, r *http.Request) {
	mon := s.currentInbox()
	if mon == nil {
		writeJSON(w, 200, map[string]any{"disabled": true, "items": []any{}})
		return
	}
	if r.Method == "GET" {
		items, note := mon.ListOpenTodos(r.Context())
		writeJSON(w, 200, map[string]any{"items": items, "note": note})
		return
	}
	var req struct {
		Action      string `json:"action"`
		ID          string `json:"id"`
		Source      string `json:"source"`
		Summary     string `json:"summary"`
		Description string `json:"description"`
		Due         string `json:"due"`
	}
	if r.Method != "POST" || json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req) != nil {
		http.Error(w, "invalid todo action", 400)
		return
	}
	switch req.Action {
	case "complete":
		if err := mon.CompleteTodo(r.Context(), req.ID, req.Source); err != nil {
			writeJSON(w, 409, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]string{"status": "待办已标记完成"})
	case "create":
		item, msg, err := mon.CreateManualTodo(r.Context(), req.Summary, req.Description, req.Due)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"item": item, "status": msg})
	default:
		http.Error(w, "unsupported todo action", 400)
	}
}

func (s *Server) handleDiffTier(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "method not allowed", 405)
		return
	}
	var req struct {
		Repo string `json:"repo"`
		Base string `json:"base"`
		Head string `json:"head"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req) != nil {
		http.Error(w, "invalid request", 400)
		return
	}
	if strings.TrimSpace(req.Repo) == "" {
		s.mu.Lock()
		defCWD := strings.TrimSpace(s.cfg.DefaultCWD)
		s.mu.Unlock()
		if defCWD != "" {
			req.Repo = defCWD
		} else {
			req.Repo = "."
		}
	}
	rep, err := difftier.ClassifyGitRepo(r.Context(), config.ExpandHome(req.Repo), req.Base, req.Head)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, rep)
}

func (s *Server) handleDiskGC(w http.ResponseWriter, r *http.Request) {
	apply := false
	days := diskgc.DefaultMaxAgeDays
	if r.Method == http.MethodPost {
		var req struct {
			Apply bool `json:"apply"`
			Days  int  `json:"days"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req)
		apply = req.Apply
		if req.Days > 0 {
			days = req.Days
		}
	} else if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.mu.Lock()
	studioHome := s.cfg.StudioHome
	s.mu.Unlock()
	rep, err := diskgc.Run(studioHome, days, apply)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

func (s *Server) handleLocalKBSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeJSON(w, http.StatusOK, map[string]any{"query": "", "hits": []any{}, "total_chunks": 0})
		return
	}
	limit := 10
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			if n > 50 {
				n = 50
			}
			limit = n
		}
	}
	s.mu.Lock()
	studioHome := s.cfg.StudioHome
	seen := map[string]bool{}
	var roots []string
	addRoot := func(p string) {
		p = config.ExpandHome(p)
		if p == "" {
			return
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if seen[p] {
			return
		}
		if _, err := os.Stat(p); err == nil {
			seen[p] = true
			roots = append(roots, p)
		}
	}
	for _, wsPath := range s.cfg.Workspaces {
		addRoot(wsPath)
	}
	for _, ks := range s.cfg.Knowledge {
		if ks.Enabled && ks.Type == "local_md" {
			if strings.TrimSpace(ks.Token) != "" {
				addRoot(ks.Token)
			} else if strings.TrimSpace(ks.URL) != "" {
				addRoot(ks.URL)
			}
		}
	}
	if s.cfg.EffectiveArchive().IndexToKB {
		addRoot(archive.Open(studioHome).MarkdownDir())
	}
	s.mu.Unlock()
	if home, err := os.UserHomeDir(); err == nil {
		assistDir := filepath.Join(home, ".persona", "assistant")
		addRoot(filepath.Join(home, ".claude", "projects", claudeProjectKey(assistDir), "memory"))
		addRoot(filepath.Join(assistDir, "memory"))
	}
	sort.Strings(roots)
	hits, totalChunks, err := localkb.Search(roots, filepath.Join(studioHome, "local-kb-index.json"), q, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if hits == nil {
		hits = []localkb.SearchHit{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"query": q, "total_chunks": totalChunks, "hits": hits})
}

func claudeProjectKey(dir string) string {
	return strings.NewReplacer("/", "-", "_", "-", ".", "-").Replace(filepath.ToSlash(dir))
}
