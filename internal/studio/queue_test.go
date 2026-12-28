// Author: xiaolicheng
package studio

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/secrets"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

func newQueueTestStudio(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default(dir)
	cfg.PersonaHome = filepath.Join(dir, "persona-isolated")
	cfg.Workspaces = map[string]string{"demo": filepath.Join(dir, "demo")}
	cfg.DefaultCWD = cfg.Workspaces["demo"]
	if _, err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	v, err := secrets.New(filepath.Join(dir, "secrets"), false)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer("test", cfg, v, st, "", "")
	if err != nil {
		t.Fatal(err)
	}
	srv.listPersonaTasks = func(context.Context) ([]persona.TaskSummary, string, bool) {
		return nil, "", false
	}
	return srv, srv.Handler()
}

func doQueueJSON(t *testing.T, h http.Handler, token, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, "http://127.0.0.1:18770"+path, &buf)
	req.Host = "127.0.0.1:18770"
	req.Header.Set("X-Studio-Token", token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	var out map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out
}

func TestStudioQueueEndpointsLifecycleAndValidation(t *testing.T) {
	srv, h := newQueueTestStudio(t)
	tok := srv.SessionToken()

	// 1. Hot-adjust concurrency & queue cap & pause via /api/queue/settings.
	code, resp := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/settings", map[string]any{
		"max_concurrent": 5,
		"max_queue_size": 1,
		"paused":         true,
	})
	if code != 200 || resp["ok"] != true {
		t.Fatalf("settings update failed: code=%d resp=%+v", code, resp)
	}
	ctrl := resp["control"].(map[string]any)
	if int(ctrl["max_concurrent"].(float64)) != 5 || int(ctrl["max_queue_size"].(float64)) != 1 || ctrl["paused"] != true {
		t.Fatalf("unexpected control payload: %+v", ctrl)
	}
	// Verify persisted to config.json too.
	reloadedCfg, err := config.Load(srv.cfg.StudioHome)
	if err != nil || reloadedCfg.MaxConcurrent != 5 || reloadedCfg.EffectiveQueue().MaxQueueSize != 1 {
		t.Fatalf("config.json not updated: cfg=%+v err=%v", reloadedCfg, err)
	}

	// Invalid bounds must return 400.
	if c, _ := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/settings", map[string]any{"max_concurrent": 99}); c != 400 {
		t.Fatalf("expected 400 for max_concurrent=99, got %d", c)
	}
	if c, _ := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/settings", map[string]any{"max_queue_size": 500}); c != 400 {
		t.Fatalf("expected 400 for max_queue_size=500, got %d", c)
	}

	// 2. Create first task -> queued; second task -> overflows into backlog (cap=1).
	code, r1 := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/tasks", map[string]any{
		"title": "队列任务A", "prompt": "check A", "cwd": "@demo", "role": "fast", "priority": "P1", "target": "queued",
	})
	if code != 200 || r1["overflowed"] != false {
		t.Fatalf("create task A failed: %d %+v", code, r1)
	}
	tidA := r1["task"].(map[string]any)["task_id"].(string)

	code, r2 := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/tasks", map[string]any{
		"title": "队列任务B", "prompt": "check B", "cwd": "@demo", "role": "dev1", "priority": "P0", "target": "queued",
	})
	if code != 200 || r2["overflowed"] != true {
		t.Fatalf("expected task B to overflow into backlog, got %d %+v", code, r2)
	}
	tidB := r2["task"].(map[string]any)["task_id"].(string)

	// 3. Explicit enqueue of B while queue is full must return 409 Conflict.
	if c, _ := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/tasks/action", map[string]any{
		"task_id": tidB, "action": "enqueue",
	}); c != http.StatusConflict {
		t.Fatalf("expected 409 on full queue enqueue, got %d", c)
	}

	// 4. Defer A -> backlog, enqueue B -> queued, edit & delete A.
	if c, _ := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/tasks/action", map[string]any{"task_id": tidA, "action": "defer"}); c != 200 {
		t.Fatalf("defer A failed: %d", c)
	}
	if c, _ := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/tasks/action", map[string]any{"task_id": tidB, "action": "enqueue"}); c != 200 {
		t.Fatalf("enqueue B failed: %d", c)
	}
	if c, _ := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/tasks/action", map[string]any{"task_id": tidA, "action": "delete"}); c != 200 {
		t.Fatalf("delete A failed: %d", c)
	}

	// 5. GET /api/queue reflects final clean state.
	code, snap := doQueueJSON(t, h, tok, http.MethodGet, "/api/queue", nil)
	if code != 200 || len(snap["queued"].([]any)) != 1 || len(snap["backlog"].([]any)) != 0 {
		t.Fatalf("unexpected final /api/queue snapshot: %d %+v", code, snap)
	}
}

func TestStudioQueueMergesLivePersonaTasksAndFiltersNoise(t *testing.T) {
	srv, h := newQueueTestStudio(t)
	tok := srv.SessionToken()

	// Seed 1 local bridge running task (max_concurrent default is 3).
	if err := srv.store.UpsertTask(store.TaskRecord{
		TaskID:      "tsk_local_run",
		Title:       "本地桥接执行任务",
		Status:      "running",
		Source:      "lark",
		Role:        "main",
		CWD:         srv.cfg.DefaultCWD,
		CurrentStep: "正在推进",
	}); err != nil {
		t.Fatal(err)
	}

	// Stub live Persona Hub /api/v1/tasks covering working pipelines, rework, stale state vs effective_state,
	// owner approval, external/dependency wait (must NOT leak into waiting), and terminal dirty flag.
	srv.listPersonaTasks = func(context.Context) ([]persona.TaskSummary, string, bool) {
		return []persona.TaskSummary{
			{
				ID:        "todo_pipe_review",
				Title:     "DPSG-1181全量阻断修复与双红队复审",
				Phase:     "working",
				Project:   "tiger-odoo",
				UpdatedAt: "2026-12-26T07:07:42Z",
				Working:   &persona.TaskWorking{Reason: "running"},
				RolePipeline: &persona.TaskRolePipeline{
					State:          "running",
					EffectiveState: "running",
					Current:        1,
					Total:          2,
					Stages: []persona.TaskPipelineStage{
						{ID: "stage-1-implement", Role: "@dev3", Runtime: "codex", Done: true},
						{
							ID: "stage-2-review", Role: "@review1", Runtime: "agy", Current: true,
							VerifySeats: []persona.TaskPipelineSeat{
								{Role: "@review1", State: "running"},
								{Role: "@review2", State: "running"},
							},
						},
					},
				},
			},
			{
				ID:        "todo_rework",
				Title:     "DPSG-1157 OP前端返工",
				Phase:     "working",
				Project:   "tiger-op",
				UpdatedAt: "2026-12-26T07:01:12Z",
				Working:   &persona.TaskWorking{Reason: "running"},
				RolePipeline: &persona.TaskRolePipeline{
					State:           "rework",
					EffectiveState:  "rework",
					Current:         0,
					Total:           3,
					ReworkRounds:    2,
					MaxReworkRounds: 2,
					Stages: []persona.TaskPipelineStage{
						{ID: "stage-1-implement", Role: "@dev1", Runtime: "agy", Current: true},
						{ID: "stage-2-verify", Role: "@dev3", Runtime: "codex", SentBack: true},
					},
				},
			},
			{
				ID:        "todo_stale_state",
				Title:     "DPSG-1300 OP后端开发审验",
				Phase:     "working",
				Project:   "crm-线索与回访",
				UpdatedAt: "2026-12-26T06:56:06Z",
				Working:   &persona.TaskWorking{Reason: "running"},
				RolePipeline: &persona.TaskRolePipeline{
					State:          "needs_user",
					EffectiveState: "running", // effective_state overrides stale state
					Current:        0,
					Total:          3,
					Stages:         []persona.TaskPipelineStage{{ID: "stage-1", Role: "@dev3", Runtime: "codex", Current: true}},
				},
			},
			{
				ID:        "todo_reviewing",
				Title:     "DPSG-1300 原型实跑合理性走查",
				Phase:     "working",
				Project:   "crm-线索与回访",
				UpdatedAt: "2026-12-26T06:50:00Z",
				Working:   &persona.TaskWorking{Reason: "reviewing"},
			},
			{
				ID:        "todo_needs_owner",
				Title:     "DPSG-1200 方案待拍板",
				Phase:     "needs_you",
				Project:   "crm-线索与回访",
				Priority:  "high",
				Needs:     &persona.TaskNeeds{Kind: "decision"},
				UpdatedAt: "2026-12-26T07:05:00Z",
			},
			{
				ID:        "todo_wait_external",
				Title:     "等 Yiwei 回复银行回放",
				Phase:     "waiting",
				Wait:      &persona.TaskWait{Kind: "external", Reason: "等外部回复"},
				UpdatedAt: "2026-12-26T06:00:00Z",
			},
			{
				ID:        "todo_wait_dep",
				Title:     "等上游任务完成后红队2复验",
				Phase:     "waiting",
				Wait:      &persona.TaskWait{Kind: "dependency"},
				UpdatedAt: "2026-12-26T06:01:00Z",
			},
			{
				ID:         "todo_done_dirty",
				Title:      "已完工脏标记任务",
				Phase:      "done",
				AskPending: true,
				UpdatedAt:  "2026-12-26T06:02:00Z",
			},
		}, "http://127.0.0.1:18660", true
	}

	code, resp := doQueueJSON(t, h, tok, http.MethodGet, "/api/queue", nil)
	if code != 200 || resp["ok"] != true {
		t.Fatalf("GET /api/queue failed: code=%d resp=%+v", code, resp)
	}
	// Bridge active_slots stays 1 (does NOT mis-trigger shrinking when Persona has 4 background tasks).
	if got := int(resp["active_slots"].(float64)); got != 1 {
		t.Fatalf("expected active_slots=1, got %d", got)
	}
	if resp["shrinking"] != false {
		t.Fatalf("persona background tasks must NOT trigger bridge shrinking=true")
	}
	if got := int(resp["persona_running"].(float64)); got != 4 {
		t.Fatalf("expected persona_running=4, got %d", got)
	}
	if got := int(resp["persona_waiting"].(float64)); got != 1 {
		t.Fatalf("expected persona_waiting=1, got %d", got)
	}
	running := resp["running"].([]any)
	if len(running) != 5 {
		t.Fatalf("expected 5 merged running tasks (1 bridge + 4 persona), got %d: %+v", len(running), running)
	}
	waiting := resp["waiting"].([]any)
	if len(waiting) != 1 {
		t.Fatalf("expected exactly 1 waiting-for-owner task (filtering external/dep/done), got %d: %+v", len(waiting), waiting)
	}

	// Verify metadata formatting on Persona pipeline task.
	foundPipe := false
	for _, item := range running {
		m := item.(map[string]any)
		if m["task_id"] == "todo_pipe_review" {
			foundPipe = true
			if m["source"] != "persona" || m["read_only_queue"] != true {
				t.Fatalf("expected persona read_only_queue metadata, got %+v", m)
			}
			if m["external_url"] != "http://127.0.0.1:18660/todos/todo_pipe_review" {
				t.Fatalf("unexpected external_url: %v", m["external_url"])
			}
			if !strings.Contains(m["role"].(string), "@review1/@review2") {
				t.Fatalf("expected parallel verify seats in role, got %q", m["role"])
			}
			if !strings.Contains(m["current_step"].(string), "阶段 2/2") {
				t.Fatalf("expected stage 2/2 progress summary, got %q", m["current_step"])
			}
		}
		if m["task_id"] == "todo_rework" {
			if !strings.Contains(m["current_step"].(string), "返工第 2/2 轮") {
				t.Fatalf("expected rework round in current_step, got %q", m["current_step"])
			}
		}
	}
	if !foundPipe {
		t.Fatalf("todo_pipe_review not found in running list")
	}

	// Attempting bridge stop action on a Persona-managed todo_* ID must return a clear guidance error.
	actCode, actResp := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/tasks/action", map[string]any{
		"task_id": "todo_pipe_review",
		"action":  "stop",
	})
	if actCode != http.StatusBadRequest || !strings.Contains(actResp["error"].(string), "Persona 后台") {
		t.Fatalf("expected friendly Persona-managed rejection, got code=%d resp=%+v", actCode, actResp)
	}

	// /api/overview queue_summary must also include live Persona counts.
	ovCode, ovResp := doQueueJSON(t, h, tok, http.MethodGet, "/api/overview", nil)
	if ovCode != 200 {
		t.Fatalf("GET /api/overview failed: %d", ovCode)
	}
	qs := ovResp["queue_summary"].(map[string]any)
	if int(qs["running"].(float64)) != 5 || int(qs["persona_running"].(float64)) != 4 || int(qs["waiting"].(float64)) != 1 {
		t.Fatalf("unexpected overview queue_summary: %+v", qs)
	}
}

func TestStudioQueueAggregatesAllFourPersonaSourcesDeduplicatesAndCaches(t *testing.T) {
	var failAll atomic.Bool
	personaMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failAll.Load() {
			http.Error(w, "upstream overloaded", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/health":
			_, _ = w.Write([]byte(`{"ok":true,"version":"0.26.0"}`))
		case "/api/v1/tasks":
			_, _ = w.Write([]byte(`{"tasks":[
				{"id":"todo_work_1","title":"DPSG-958 异构复审","phase":"working","project":"tiger-odoo","conversation":"sess_todo_1","agents":[{"machine_id":"m1","session_id":"sess_todo_worker_1"}],"updated_at":"2026-12-28T01:00:00Z"},
				{"id":"todo_prep_2","title":"DPSG-1317 准备构建","phase":"preparing","project":"tiger-op","updated_at":"2026-12-28T00:59:00Z"},
				{"id":"todo_need_3","title":"DPSG-1200 方案待拍板","phase":"needs_you","project":"crm","conversation":"sess_need_3","needs":{"kind":"decision"},"updated_at":"2026-12-28T00:58:00Z"},
				{"id":"todo_ext_4","title":"等外部回复","phase":"waiting","wait":{"kind":"external"},"updated_at":"2026-12-28T00:57:00Z"}
			]}`))
		case "/api/v1/sessions":
			_, _ = w.Write([]byte(`{"sessions":[
				{"session_id":"sess_todo_1","machine_id":"m1","title":"已由todo覆盖","status":"working","launcher":"codex-second","updated_at":"2026-12-28T01:00:00Z"},
				{"session_id":"sess_todo_worker_1","machine_id":"m1","title":"已由todo.agents覆盖","status":"working","launcher":"agy@backup1","updated_at":"2026-12-28T01:00:00Z"},
				{"session_id":"sess_todo_by_field","machine_id":"m1","title":"已由todo_id字段覆盖","todo_id":"todo_prep_2","status":"working","launcher":"agy@backup1","updated_at":"2026-12-28T01:00:00Z"},
				{"session_id":"sess_todo_by_obj","machine_id":"m1","title":"已由todo对象覆盖","todo":{"id":"todo_work_1","title":"DPSG-958"},"status":"working","launcher":"agy@backup1","updated_at":"2026-12-28T01:00:00Z"},
				{"session_id":"sess_standalone_run","machine_id":"m1","title":"独立主脑调研会话","status":"working","launcher":"agy@backup1","activity":"正在分析日志","updated_at":"2026-12-28T01:01:00Z"},
				{"session_id":"sess_idle_ignore","machine_id":"m1","title":"保活空闲会话","status":"idle","launcher":"codex-second","updated_at":"2026-12-28T00:10:00Z"}
			]}`))
		case "/api/v1/interactions":
			_, _ = w.Write([]byte(`{"interactions":[
				{"id":"ix_real_q","machine_id":"m1","session_id":"sess_detached_q","kind":"question","task_title":"DPSG-1317 推送确认","summary":"是否放行推送？","agent_label":"@dev3","created_at":"2026-12-28T01:02:00Z"},
				{"id":"ix_dup_need","machine_id":"m1","session_id":"sess_need_3","kind":"question","task_title":"重复确认","summary":"已由todo_need_3覆盖"},
				{"id":"ix_noise_screen","machine_id":"m1","session_id":"sess_other","kind":"screen","dialog":{"question":"Approaching rate limits","options":[{"label":"Keep current model"}]}}
			]}`))
		case "/api/v1/task-plans":
			_, _ = w.Write([]byte(`{"plans":[
				{"id":"plan_pending_1","state":"pending","title":"OP前端修复计划","conversation_id":"sess_plan_1","tasks":[{"title":"step1"},{"title":"step2"}],"updated_at":"2026-12-28T01:03:00Z"},
				{"id":"plan_closed_2","state":"dismissed","title":"已拒绝计划","conversation_id":"sess_plan_2","tasks":[{"title":"step1"}]}
			]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer personaMock.Close()

	srv, h := newQueueTestStudio(t)
	srv.listPersonaTasks = nil // use REAL HTTP concurrent 4-source fetch!
	if err := os.MkdirAll(srv.cfg.PersonaHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srv.cfg.PersonaHome, "hub.json"), []byte(`{"token":"test-hub-tok"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	srv.cfg.PersonaURL = personaMock.URL
	tok := srv.SessionToken()

	code, resp := doQueueJSON(t, h, tok, http.MethodGet, "/api/queue", nil)
	if code != 200 || resp["ok"] != true {
		t.Fatalf("GET /api/queue failed: %d %+v", code, resp)
	}
	if resp["persona_online"] != true || resp["persona_stale"] != false || resp["persona_error"] != "" {
		t.Fatalf("expected healthy live persona state, got online=%v stale=%v err=%q", resp["persona_online"], resp["persona_stale"], resp["persona_error"])
	}
	// Running = 2 todos (working + preparing) + 1 standalone working session (deduplicated sess_todo_1, excluded idle) = 3
	if got := int(resp["persona_running"].(float64)); got != 3 {
		t.Fatalf("expected persona_running=3, got %d (running=%+v)", got, resp["running"])
	}
	if got := int(resp["persona_active_sessions"].(float64)); got != 1 {
		t.Fatalf("expected persona_active_sessions=1, got %d", got)
	}
	// Waiting = 1 needs_you todo + 1 real interaction (filtered noise screen & deduplicated ix_dup_need) + 1 pending plan = 3
	if got := int(resp["persona_waiting"].(float64)); got != 3 {
		t.Fatalf("expected persona_waiting=3, got %d (waiting=%+v)", got, resp["waiting"])
	}
	if got := int(resp["persona_interactions"].(float64)); got != 1 || int(resp["persona_plans"].(float64)) != 1 {
		t.Fatalf("expected interactions=1 plans=1, got %v / %v", resp["persona_interactions"], resp["persona_plans"])
	}
	if got := int(resp["persona_deferred"].(float64)); got != 1 {
		t.Fatalf("expected persona_deferred=1 (external wait), got %d", got)
	}

	// Verify /api/overview queue_summary agrees with /api/queue 100%.
	ovCode, ovResp := doQueueJSON(t, h, tok, http.MethodGet, "/api/overview", nil)
	if ovCode != 200 {
		t.Fatalf("GET /api/overview failed: %d", ovCode)
	}
	qs := ovResp["queue_summary"].(map[string]any)
	if int(qs["persona_running"].(float64)) != 3 || int(qs["persona_waiting"].(float64)) != 3 || int(qs["persona_deferred"].(float64)) != 1 {
		t.Fatalf("overview queue_summary mismatch: %+v", qs)
	}

	// Persona-managed interaction/plan/session IDs must be rejected gracefully on bridge task actions.
	for _, pid := range []string{"ix:ix_real_q", "plan:plan_pending_1", "sess:sess_standalone_run"} {
		ac, ar := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/tasks/action", map[string]any{"task_id": pid, "action": "stop"})
		if ac != http.StatusBadRequest || !strings.Contains(ar["error"].(string), "Persona 后台") {
			t.Fatalf("expected friendly Persona-managed rejection for %s, got code=%d resp=%+v", pid, ac, ar)
		}
	}

	// Adversarial failure test: Persona Hub starts returning 503 on all endpoints.
	// Must NOT silently drop counts to 0 -> must serve cached snapshot with persona_stale=true + persona_error!
	failAll.Store(true)
	code2, resp2 := doQueueJSON(t, h, tok, http.MethodGet, "/api/queue", nil)
	if code2 != 200 || resp2["ok"] != true {
		t.Fatalf("degraded GET /api/queue failed: %d %+v", code2, resp2)
	}
	if resp2["persona_online"] != false || resp2["persona_stale"] != true || strings.TrimSpace(resp2["persona_error"].(string)) == "" {
		t.Fatalf("expected stale cache warning on upstream failure, got online=%v stale=%v err=%q", resp2["persona_online"], resp2["persona_stale"], resp2["persona_error"])
	}
	if int(resp2["persona_running"].(float64)) != 3 || int(resp2["persona_waiting"].(float64)) != 3 {
		t.Fatalf("stale cache must preserve last-known-good counts (3/3), got %v/%v", resp2["persona_running"], resp2["persona_waiting"])
	}
}

func TestStudioQueueSettingsTogglesSerializeSameCWDAndPreservesAcrossUpdates(t *testing.T) {
	srv, h := newQueueTestStudio(t)
	tok := srv.SessionToken()

	// Toggle serialize_same_cwd -> false via /api/queue/settings.
	code, resp := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/settings", map[string]any{
		"serialize_same_cwd": false,
	})
	if code != 200 || resp["ok"] != true || resp["serialize_same_cwd"] != false {
		t.Fatalf("failed to disable serialize_same_cwd: code=%d resp=%+v", code, resp)
	}
	reloaded, err := config.Load(srv.cfg.StudioHome)
	if err != nil || reloaded.EffectiveNotifications().SerializeSameCWD {
		t.Fatalf("config.json not persisted with serialize_same_cwd=false: cfg=%+v err=%v", reloaded, err)
	}

	// Updating max_concurrent alone must NOT clobber serialize_same_cwd back to true!
	code, resp = doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/settings", map[string]any{
		"max_concurrent": 8,
	})
	if code != 200 || resp["serialize_same_cwd"] != false {
		t.Fatalf("max_concurrent update clobbered serialize_same_cwd: %+v", resp)
	}
	ctrl := resp["control"].(map[string]any)
	if int(ctrl["max_concurrent"].(float64)) != 8 || ctrl["serialize_same_cwd"] != false {
		t.Fatalf("unexpected control state: %+v", ctrl)
	}
}

func TestStudioQueueSurfacesPersonaQueuedTasksAndPaginates(t *testing.T) {
	personaMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/health":
			_, _ = w.Write([]byte(`{"ok":true,"version":"0.26.0"}`))
		case "/api/v1/tasks":
			if r.URL.Query().Get("cursor") == "" {
				// Page 1: queued by phase, queued by execution_state+idle, external wait, plus cursor to page 2.
				_, _ = w.Write([]byte(`{"tasks":[
					{"id":"todo_q_phase","title":"拉取归档云效缺陷","phase":"queued","project":"tiger-op","queue_reason":"交换区已用 10.8 GiB（上限 10.2 GiB）","updated_at":"2026-12-28T04:17:02Z"},
					{"id":"todo_q_exec","title":"DPSG-1301 Day 1 核验","phase":"idle","execution_state":"queued","idle":{"reason":"admission","detail":"等待本机 Swap 释放"},"project":"tiger-odoo","updated_at":"2026-12-28T04:18:40Z"},
					{"id":"todo_ext_only","title":"等财务书面确认","phase":"waiting","wait":{"kind":"external","reason":"等回复"},"updated_at":"2026-12-28T03:00:00Z"}
				],"next_cursor":"page-2"}`))
				return
			}
			if r.URL.Query().Get("cursor") == "page-2" {
				// Page 2: queued by wait.kind=admission + running rework task + duplicate ID that must be deduplicated.
				_, _ = w.Write([]byte(`{"tasks":[
					{"id":"todo_q_phase","title":"重复项应被去重","phase":"queued","updated_at":"2026-12-28T04:17:02Z"},
					{"id":"todo_q_wait_adm","title":"第2页准入排队任务","phase":"waiting","wait":{"kind":"assistant-tasks.admission_swap_memory","reason":"Swap 超限"},"project":"tiger-op","updated_at":"2026-12-28T04:19:00Z"},
					{"id":"todo_done_err","title":"已完工但带旧报错不应入排队","phase":"done","start_error":"old err","updated_at":"2026-12-28T04:19:30Z"},
					{"id":"todo_stale_done_at","title":"历史已结start_failed不应入排队","phase":"idle","idle":{"reason":"start_failed"},"done_at":"2026-12-24T11:07:34Z","updated_at":"2026-12-24T11:07:34Z"},
					{"id":"todo_rework_p2","title":"第2页返工任务","phase":"rework","project":"tiger-odoo","updated_at":"2026-12-28T04:20:00Z"}
				],"next_cursor":""}`))
				return
			}
			_, _ = w.Write([]byte(`{"tasks":[]}`))
		case "/api/v1/sessions":
			_, _ = w.Write([]byte(`{"sessions":[]}`))
		case "/api/v1/interactions":
			_, _ = w.Write([]byte(`{"interactions":[]}`))
		case "/api/v1/task-plans":
			_, _ = w.Write([]byte(`{"plans":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer personaMock.Close()

	srv, h := newQueueTestStudio(t)
	srv.listPersonaTasks = nil
	if err := os.MkdirAll(srv.cfg.PersonaHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srv.cfg.PersonaHome, "hub.json"), []byte(`{"token":"test-hub-tok"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	srv.cfg.PersonaURL = personaMock.URL
	tok := srv.SessionToken()

	// Seed 1 local bridge queued task to verify merged ordering (bridge first, then Persona queued desc).
	if _, _, err := srv.store.CreateQueuedTask(store.TaskRecord{
		TaskID:   "tsk_local_q1",
		Title:    "本地桥接排队任务",
		Prompt:   "run local",
		CWD:      "/tmp/demo",
		Priority: "P0",
		Status:   "queued",
	}, 20); err != nil {
		t.Fatal(err)
	}

	code, resp := doQueueJSON(t, h, tok, http.MethodGet, "/api/queue", nil)
	if code != 200 || resp["ok"] != true {
		t.Fatalf("GET /api/queue failed: %d %+v", code, resp)
	}
	if got := int(resp["persona_queued"].(float64)); got != 3 {
		t.Fatalf("expected persona_queued=3 (deduped across 2 pages), got %d (queued=%+v)", got, resp["queued"])
	}
	if got := int(resp["persona_running"].(float64)); got != 1 {
		t.Fatalf("expected persona_running=1 (page-2 rework task), got %d", got)
	}
	if got := int(resp["persona_deferred"].(float64)); got != 1 {
		t.Fatalf("expected persona_deferred=1 (external wait only), got %d", got)
	}
	queued := resp["queued"].([]any)
	if len(queued) != 4 {
		t.Fatalf("expected 4 total queued tasks (1 bridge + 3 persona), got %d", len(queued))
	}
	first := queued[0].(map[string]any)
	if first["task_id"] != "tsk_local_q1" {
		t.Fatalf("bridge queued task must remain ordered first, got %v", first["task_id"])
	}
	counts := resp["counts"].(map[string]any)
	if int(counts["queued"].(float64)) != 4 || int(counts["bridge_queued"].(float64)) != 1 || int(counts["persona_queued"].(float64)) != 3 {
		t.Fatalf("unexpected counts breakdown: %+v", counts)
	}

	// Verify /api/overview queue_summary agrees on queued counts.
	ovCode, ovResp := doQueueJSON(t, h, tok, http.MethodGet, "/api/overview", nil)
	if ovCode != 200 {
		t.Fatalf("GET /api/overview failed: %d", ovCode)
	}
	qs := ovResp["queue_summary"].(map[string]any)
	if int(qs["queued"].(float64)) != 4 || int(qs["bridge_queued"].(float64)) != 1 || int(qs["persona_queued"].(float64)) != 3 {
		t.Fatalf("overview queue_summary mismatch: %+v", qs)
	}

	// Persona-managed queued todo must reject bridge cancel action cleanly.
	ac, ar := doQueueJSON(t, h, tok, http.MethodPost, "/api/queue/tasks/action", map[string]any{"task_id": "todo_q_phase", "action": "cancel"})
	if ac != http.StatusBadRequest || !strings.Contains(ar["error"].(string), "Persona 后台") {
		t.Fatalf("expected friendly Persona-managed rejection for queued todo, got %d %+v", ac, ar)
	}
}
