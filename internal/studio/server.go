// Author: xiaolicheng
package studio

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/xiao1icheng/persona-lark/internal/cliupd"
	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/inbox"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/secrets"
	"github.com/xiao1icheng/persona-lark/internal/store"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Server hosts the 127.0.0.1 loopback API backend for the Persona sidebar extension and bridge daemon,
// protected by a per-launch random session token and Host/Origin checks.
type Server struct {
	Inbox              *inbox.Monitor
	mu                 sync.Mutex
	kbSyncMu           sync.Mutex
	teamInitMu         sync.Mutex
	version            string
	cfg                *config.Config
	vault              *secrets.Vault
	store              *store.Store
	cliMgr             *cliupd.Manager
	sessionToken       string
	binPath            string
	presetsDir         string
	simQuotaPct        int // < 0 means use real Persona quota windows (never fake)
	oauthMgr            *oauthLoginManager
	handoffs            *personaHandoffStore
	personaClientMu     sync.Mutex
	personaClient       *persona.Client
	personaClientURL    string
	personaClientTok    string
	personaQueueCacheMu sync.Mutex
	personaQueueCache   *personaLiveCache
	issuePersonaWebURL  func(ctx context.Context, hubURL, deviceName string) (string, error)
	dispatchPersona     func(ctx context.Context, prompt, clientMsgID string) (machineID, sessionID string, err error)
	listPersonaTasks    func(ctx context.Context) (tasks []persona.TaskSummary, hubURL string, online bool)
	fetchPersonaLive    func(ctx context.Context) personaLiveSnapshot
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

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// ErrPortInUse is returned when the requested loopback port cannot be bound.
var ErrPortInUse = errors.New("port already in use")
