package studio

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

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
	"github.com/xiao1icheng/persona-lark/internal/inbox"
	"github.com/xiao1icheng/persona-lark/internal/kb"
	"github.com/xiao1icheng/persona-lark/internal/kbsync"
	"github.com/xiao1icheng/persona-lark/internal/lark"
	"github.com/xiao1icheng/persona-lark/internal/localkb"
	"github.com/xiao1icheng/persona-lark/internal/models"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"github.com/xiao1icheng/persona-lark/internal/scheduler"
	"github.com/xiao1icheng/persona-lark/internal/secrets"
	"github.com/xiao1icheng/persona-lark/internal/service"
	"github.com/xiao1icheng/persona-lark/internal/standalone"
	"github.com/xiao1icheng/persona-lark/internal/store"
	"github.com/xiao1icheng/persona-lark/internal/teamcollab"
	"github.com/xiao1icheng/persona-lark/internal/triage"
)

// Server hosts the 127.0.0.1 loopback API backend for the Persona sidebar extension and bridge daemon,
// protected by a per-launch random session token and Host/Origin checks.
type Server struct {
	Inbox        *inbox.Monitor
	mu           sync.Mutex
	kbSyncMu     sync.Mutex
	teamInitMu   sync.Mutex
	version      string
	cfg          *config.Config
	vault        *secrets.Vault
	store        *store.Store
	cliMgr       *cliupd.Manager
	sessionToken string
	binPath      string
	presetsDir      string
	simQuotaPct        int // < 0 means use real Persona quota windows (never fake)
	oauthMgr           *oauthLoginManager
	handoffs           *personaHandoffStore
	issuePersonaWebURL func(ctx context.Context, hubURL, deviceName string) (string, error)
	dispatchPersona    func(ctx context.Context, prompt, clientMsgID string) (machineID, sessionID string, err error)
	listPersonaTasks   func(ctx context.Context) (tasks []persona.TaskSummary, hubURL string, online bool)
}

// NewServer initializes the local Studio control center server.
func NewServer(version string, cfg *config.Config, vault *secrets.Vault, st *store.Store, binPath, presetsDir string) (*Server, error) {
	tokBytes := make([]byte, 32)
	if _, err := rand.Read(tokBytes); err != nil {
		return nil, err
	}
	return &Server{
		version:      version,
		cfg:          cfg,
		vault:        vault,
		store:        st,
		cliMgr:       cliupd.NewManager(),
		sessionToken: hex.EncodeToString(tokBytes),
		binPath:      binPath,
		presetsDir:   presetsDir,
		simQuotaPct:  -1,
		oauthMgr:     newOAuthLoginManager(),
		handoffs:     newPersonaHandoffStore(),
	}, nil
}

// SessionToken returns the transient launch token written to studio-runtime.json for local clients.
func (s *Server) SessionToken() string { return s.sessionToken }

// Handler returns the hardened HTTP handler chain.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Standalone web UI has been removed; reject non-API browser hits cleanly.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"ok":    false,
			"error": "独立网页控制台已下线，请通过 Persona 侧边栏「飞书协同」扩展操作",
		})
	})

	// Local single-use Persona auto-login handoff (strictly loopback-guarded by hostGuard;
	// keeps Persona credentials out of external applink.larksuite.com / applink.feishu.cn URLs).
	mux.HandleFunc("/open-persona", s.handleOpenPersona)

	// Protected API routes
	mux.HandleFunc("/api/persona/handoff", s.authed(s.handlePersonaHandoffCreate))
	mux.HandleFunc("/api/events", s.authed(s.handleEvents))
	mux.HandleFunc("/api/queue", s.authed(s.handleQueue))
	mux.HandleFunc("/api/queue/settings", s.authed(s.handleQueueSettings))
	mux.HandleFunc("/api/queue/tasks", s.authed(s.handleQueueTasks))
	mux.HandleFunc("/api/queue/tasks/action", s.authed(s.handleQueueTaskAction))
	mux.HandleFunc("/api/logs", s.authed(s.handleLogs))
	mux.HandleFunc("/api/outbox/action", s.authed(s.handleOutboxAction))
	mux.HandleFunc("/api/outbox/journal", s.authed(s.handleOutboxJournal))
	mux.HandleFunc("/api/outbox/write-gate", s.authed(s.handleOutboxWriteGate))
	mux.HandleFunc("/api/inbox", s.authed(s.handleInbox))
	mux.HandleFunc("/api/inbox/prefs", s.authed(s.handleInboxPrefs))
	mux.HandleFunc("/api/inbox/chats", s.authed(s.handleInboxChats))
	mux.HandleFunc("/api/inbox/contacts", s.authed(s.handleInboxContacts))
	mux.HandleFunc("/api/inbox/dispatch", s.authed(s.handleInboxDispatch))
	mux.HandleFunc("/api/inbox/styles", s.authed(s.handleInboxStyles))
	mux.HandleFunc("/api/todos", s.authed(s.handleTodos))
	mux.HandleFunc("/api/diff-tier", s.authed(s.handleDiffTier))
	mux.HandleFunc("/api/second-review", s.authed(s.handleSecondReview))
	mux.HandleFunc("/api/digest", s.authed(s.handleDigest))
	mux.HandleFunc("/api/account-pool", s.authed(s.handleAccountPool))
	mux.HandleFunc("/api/account-pool/oauth", s.authed(s.handleAccountPoolOAuth))
	mux.HandleFunc("/api/codex-pool", s.authed(s.handleCodexPool))
	mux.HandleFunc("/api/models/failover", s.authed(s.handleModelsFailover))
	mux.HandleFunc("/api/execution", s.authed(s.handleExecution))
	mux.HandleFunc("/api/archive", s.authed(s.handleArchive))
	mux.HandleFunc("/api/disk-gc", s.authed(s.handleDiskGC))
	mux.HandleFunc("/api/kb/search", s.authed(s.handleLocalKBSearch))
	mux.HandleFunc("/api/lark/profiles", s.authed(s.handleLarkProfiles))
	mux.HandleFunc("/api/kb/status", s.authed(s.handleKBStatus))
	mux.HandleFunc("/api/kb/profile", s.authed(s.handleKBProfileSave))
	mux.HandleFunc("/api/kb/sync", s.authed(s.handleKBSync))
	mux.HandleFunc("/api/kb/query", s.authed(s.handleKBQuery))
	mux.HandleFunc("/api/team/status", s.authed(s.handleTeamStatus))
	mux.HandleFunc("/api/team/save", s.authed(s.handleTeamSave))
	mux.HandleFunc("/api/team/init-base", s.authed(s.handleTeamInitBase))
	mux.HandleFunc("/api/team/feed", s.authed(s.handleTeamFeed))
	mux.HandleFunc("/api/team/conflicts", s.authed(s.handleTeamConflicts))
	mux.HandleFunc("/api/team/claim-work", s.authed(s.handleTeamClaimWork))
	mux.HandleFunc("/api/team/post-pitfall", s.authed(s.handleTeamPostPitfall))
	mux.HandleFunc("/api/team/post-release", s.authed(s.handleTeamPostRelease))
	mux.HandleFunc("/api/overview", s.authed(s.handleOverview))
	mux.HandleFunc("/api/env", s.authed(s.handleEnv))
	mux.HandleFunc("/api/clis", s.authed(s.handleCLIs))
	mux.HandleFunc("/api/clis/update", s.authed(s.handleCLIUpdate))
	mux.HandleFunc("/api/bots/scopes", s.authed(s.handleBotScopes))
	mux.HandleFunc("/api/bots/verify", s.authed(s.handleBotVerify))
	mux.HandleFunc("/api/bots/save", s.authed(s.handleBotSave))
	mux.HandleFunc("/api/kb", s.authed(s.handleKBList))
	mux.HandleFunc("/api/kb/discover", s.authed(s.handleKBDiscover))
	mux.HandleFunc("/api/kb/parse-link", s.authed(s.handleKBParseLink))
	mux.HandleFunc("/api/kb/toggle-role", s.authed(s.handleKBToggleRole))
	mux.HandleFunc("/api/kb/save", s.authed(s.handleKBSave))
	mux.HandleFunc("/api/models", s.authed(s.handleModelsGet))
	mux.HandleFunc("/api/models/mode", s.authed(s.handleModelsMode))
	mux.HandleFunc("/api/models/save", s.authed(s.handleModelsSave))
	mux.HandleFunc("/api/work-roles", s.authed(s.handleWorkRoles))
	mux.HandleFunc("/api/quota/simulate", s.authed(s.handleQuotaSimulate))
	mux.HandleFunc("/api/service/install", s.authed(s.handleServiceInstall))
	mux.HandleFunc("/api/service/uninstall", s.authed(s.handleServiceUninstall))
	mux.HandleFunc("/api/service/drain", s.authed(s.handleServiceDrain))
	mux.HandleFunc("/api/doctor", s.authed(s.handleDoctor))
	mux.HandleFunc("/api/doctor/test-card", s.authed(s.handleDoctorTestCard))
	mux.HandleFunc("/api/triage/run", s.authed(s.handleTriageRun))
	mux.HandleFunc("/api/schedules", s.authed(s.handleSchedules))
	mux.HandleFunc("/api/alerts/incident", s.authed(s.handleAlertIncident))
	mux.HandleFunc("/api/backups", s.authed(s.handleBackupsList))
	mux.HandleFunc("/api/backups/run", s.authed(s.handleBackupsRun))
	mux.HandleFunc("/api/presets", s.authed(s.handlePresetsList))
	mux.HandleFunc("/api/presets/apply", s.authed(s.handlePresetsApply))
	mux.HandleFunc("/api/config", s.authed(s.handleConfigGetSave))

	return s.hostGuard(mux)
}

// ListenAndServe binds strictly to 127.0.0.1:port (never 0.0.0.0).
// If preferred port > 0 is already occupied by another process, it automatically falls forward
// across nearby loopback ports (port+1 .. port+29, then ephemeral :0) and records the live URL in studio-runtime.json.
func (s *Server) ListenAndServe(ctx context.Context, port int) (string, error) {
	ln, err := listenLoopbackWithFallback(port)
	if err != nil {
		return "", err
	}
	actualAddr := ln.Addr().String()
	if profile := strings.TrimSpace(os.Getenv("STUDIO_INBOX_PROFILE")); profile != "" {
		s.Inbox, err = inbox.Open(ctx, s.cfg.StudioHome, profile)
		if err != nil {
			ln.Close()
			return "", err
		}
		go s.Inbox.Run(ctx)
	}
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	_ = WriteRuntimeInfo(s.cfg.StudioHome, "http://"+actualAddr, s.sessionToken)
	go func() {
		<-ctx.Done()
		if s.oauthMgr != nil {
			s.oauthMgr.Close()
		}
		RemoveRuntimeInfo(s.cfg.StudioHome)
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()
	go func() {
		_ = srv.Serve(ln)
	}()
	return actualAddr, nil
}

func listenLoopbackWithFallback(port int) (net.Listener, error) {
	if port <= 0 {
		return net.Listen("tcp", "127.0.0.1:0")
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err == nil {
		return ln, nil
	}
	low := strings.ToLower(err.Error())
	if !strings.Contains(low, "address already in use") && !strings.Contains(low, "only one usage of each socket address") && !strings.Contains(low, "bind:") {
		return nil, err
	}
	for offset := 1; offset <= 29; offset++ {
		cand := port + offset
		if cand > 65535 {
			break
		}
		if fln, ferr := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", cand)); ferr == nil {
			return fln, nil
		}
	}
	return net.Listen("tcp", "127.0.0.1:0")
}

// hostGuard blocks DNS rebinding and cross-origin write requests.
func (s *Server) hostGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(r.Host)
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if host != "127.0.0.1" && host != "localhost" && host != "::1" {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
				u, err := url.Parse(origin)
				if err != nil {
					http.Error(w, "forbidden origin", http.StatusForbidden)
					return
				}
				oh := strings.ToLower(u.Hostname())
				if oh != "127.0.0.1" && oh != "localhost" && oh != "::1" {
					http.Error(w, "forbidden origin", http.StatusForbidden)
					return
				}
			}
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) authed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimSpace(r.Header.Get("X-Studio-Token"))
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.sessionToken)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "会话令牌无效，请确认本地后台服务状态"})
			return
		}
		if r.Body != nil && r.Method != http.MethodGet && r.Method != http.MethodHead {
			r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
		}
		next(w, r)
	}
}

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
	hubURL, hubSource := persona.ResolveHubURL(cfg.PersonaHome, cfg.PersonaURL)
	personaRunning, personaWaiting := 0, 0
	if personaOnline || s.listPersonaTasks != nil {
		pTasks, _, _ := s.fetchLivePersonaTasksWithClient(ctx, pc, hubURL)
		for _, pt := range pTasks {
			if pt.NeedsOwnerApproval() {
				personaWaiting++
			} else if pt.IsRunning() {
				personaRunning++
			}
		}
	}
	workRoles := cfg.EffectiveWorkRoles()
	workRolesEnabled := 0
	for _, wr := range workRoles {
		if wr.Enabled {
			workRolesEnabled++
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"version":          s.version,
		"queue_summary": map[string]any{
			"max_concurrent":  qSnap.Control.MaxConcurrent,
			"max_queue_size":  qSnap.Control.MaxQueueSize,
			"paused":          qSnap.Control.Paused,
			"running":         len(qSnap.Running) + personaRunning,
			"bridge_running":  len(qSnap.Running),
			"persona_running": personaRunning,
			"waiting":         len(qSnap.Waiting) + personaWaiting,
			"persona_waiting": personaWaiting,
			"queued":          len(qSnap.Queued),
			"backlog":         len(qSnap.Backlog),
		},
		"persona_online":       personaOnline,
		"persona_version":      personaVer,
		"persona_url":          hubURL,
		"persona_url_source":   hubSource,
		"lark_sidebar_applink": persona.LarkSidebarAppLink(cfg.CommandBot.Domain, hubURL),
		"work_roles_count":     len(workRoles),
		"work_roles_enabled":   workRolesEnabled,
		"services":         services,
		"services_online":  onlineServices,
		"services_total":   len(services),
		"clis_installed":   cliInstalled,
		"clis_total":       len(clis),
		"quota":            quotaSnap,
		"usage":            usageSum,
		"schedules":        scheds,
		"models":           cfg.Models,
		"codex_pool":       codexSnap,
		"account_pools":    accountSnap,
		"failover":         failoverState,
		"digest":               dcfg,
		"archive":              archiveStats,
		"execution":            cfg.EffectiveExecution(),
		"standalone_providers": standalone.ProbeProviders(),
		"knowledge_count":  len(cfg.Knowledge),
		"kb_sync":          kbsync.Status(&cfg),
		"team_collab":      teamcollab.Status(&cfg),
		"backup_count":     len(snaps),
		"vault":            vaultMeta,
		"vault_backend":    s.vault.BackendName(),
		"tasks":            s.store.ListTasks(15),
		"outbox_pending":   s.store.PendingOutboxCount(),
		"outbox_unknown":   s.store.UnknownOutboxCount(),
		"outbox_metrics":   s.store.OutboxStats(),
		"write_gate":       s.store.WriteGateStatus(),
		"leader_lease":     s.store.CurrentLease(),
		"outbox":           s.store.ListOutbox(15),
		"disk_watermark":   diskgc.CheckWatermark(cfg.StudioHome),
		"resolved_lark_bin": config.ResolveBinary(cfg.LarkBin),
		"allow_group_at":   cfg.AllowGroupAt,
		"allowed_group_ids": cfg.AllowedGroupIDs,
		"catchup_interval_s": cfg.CatchupIntervalS,
		"triage_items":     s.store.ListTriageItems(10),
		"audit":            s.store.ListAudit(20),
		"preset":           cfg.PresetName,
		"command_bot":      cfg.CommandBot,
		"digest_bot":       cfg.DigestBot,
		"owner_configured": cfg.OwnerOpenID != "",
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
	var digestClient *lark.CLIClient
	if req.PushToChat && cfg.DigestBot.Enabled {
		digestClient = lark.NewCLIClient(cfg.LarkBin, cfg.DigestBot.Profile)
	}
	var verifier triage.BatchVerifier
	if req.UsePersona {
		if pc, err := persona.NewFromConfig(&cfg); err == nil {
			verifier = triage.NewPersonaBatchVerifier(pc, &cfg, time.Second)
		}
	}
	runner := triage.NewRunner(&cfg, s.store, digestClient, verifier)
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

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// ErrPortInUse is returned when the requested loopback port cannot be bound.
var ErrPortInUse = errors.New("port already in use")

func (s *Server) handleInbox(w http.ResponseWriter, r *http.Request) {
	if s.Inbox == nil {
		writeJSON(w, 200, map[string]bool{"disabled": true})
		return
	}
	if r.Method == "GET" {
		writeJSON(w, 200, s.Inbox.Snapshot())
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
	status, err := s.Inbox.DecideWithText(r.Context(), a.Key, a.Choice, "", a.Text)
	if err != nil {
		writeJSON(w, 409, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]string{"status": status})
}

func (s *Server) handleTodos(w http.ResponseWriter, r *http.Request) {
	if s.Inbox == nil {
		writeJSON(w, 200, map[string]any{"disabled": true, "items": []any{}})
		return
	}
	if r.Method == "GET" {
		items, note := s.Inbox.ListOpenTodos(r.Context())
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
		if err := s.Inbox.CompleteTodo(r.Context(), req.ID, req.Source); err != nil {
			writeJSON(w, 409, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]string{"status": "待办已标记完成"})
	case "create":
		item, msg, err := s.Inbox.CreateManualTodo(r.Context(), req.Summary, req.Description, req.Due)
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
