// Author: xiaolicheng
package studio

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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
