// Author: xiaolicheng
package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
)

var lookupEnv = os.LookupEnv

func TestTaskQueuePersonaPageAllVersionsAndActions(t *testing.T) {
	var mu sync.Mutex
	qState := studioQueueResponse{
		OK:             true,
		ActiveSlots:    1,
		PersonaRunning: 1,
		PersonaWaiting: 1,
		PersonaOnline:  true,
		PersonaURL:     "http://127.0.0.1:18660",
		Control: studioQueueControl{
			MaxConcurrent: 3,
			MaxQueueSize:  10,
			Paused:        false,
		},
		DefaultCWD: "/tmp/demo",
		Workspaces: map[string]string{"demo": "/tmp/demo"},
		Queued: []studioQueueTask{
			{TaskID: "tsk_q1", Title: "排查队列延迟", Prompt: "inspect lag", CWD: "/tmp/demo", Role: "fast", Priority: "P0", Status: "queued", QueuePos: 1, CurrentStep: "排第 1 位"},
		},
		Backlog: []studioQueueTask{
			{TaskID: "tsk_b1", Title: "整理周报数据", Prompt: "gen report", CWD: "/tmp/demo", Role: "main", Priority: "P1", Status: "backlog", CurrentStep: "暂存区"},
		},
		Running: []studioQueueTask{
			{TaskID: "tsk_r1", Title: "分析日志异常", Prompt: "check logs", CWD: "/tmp/demo", Role: "main", Priority: "P0", Status: "running", CurrentStep: "正在分析"},
			{TaskID: "todo_p1", Title: "DPSG-1181全量阻断修复与双红队复审", CWD: "tiger-odoo", Role: "@review1/@review2", Priority: "P1", Source: "persona", Status: "running", CurrentStep: "阶段 2/2 · @review1/@review2", LastSummary: "流水线状态：`running`（共 2 阶段）", ReadOnlyQueue: true, ExternalURL: "http://127.0.0.1:18660/todos/todo_p1"},
		},
		Waiting: []studioQueueTask{
			{TaskID: "tsk_w1", Title: "待确认改表方案", Prompt: "schema", CWD: "/tmp/demo", Role: "dev1", Priority: "P0", Status: "waiting", CurrentStep: "等待拍板"},
			{TaskID: "todo_pw1", Title: "DPSG-1300 方案待拍板", CWD: "crm-线索与回访", Role: "Persona 后台", Priority: "P0", Source: "persona", Status: "waiting", CurrentStep: "等待拍板（decision）", ReadOnlyQueue: true, ExternalURL: "http://127.0.0.1:18660/todos/todo_pw1"},
		},
		Finished: []studioQueueTask{
			{TaskID: "tsk_d1", Title: "历史已完成任务", Prompt: "done", CWD: "/tmp/demo", Role: "fast", Priority: "P2", Status: "done", LastSummary: "已完成"},
		},
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/queue":
			_ = json.NewEncoder(w).Encode(qState)
		case "/api/queue/settings":
			var req struct {
				MaxConcurrent    *int  `json:"max_concurrent"`
				MaxQueueSize     *int  `json:"max_queue_size"`
				Paused           *bool `json:"paused"`
				SerializeSameCWD *bool `json:"serialize_same_cwd"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.MaxConcurrent != nil {
				qState.Control.MaxConcurrent = *req.MaxConcurrent
			}
			if req.MaxQueueSize != nil {
				qState.Control.MaxQueueSize = *req.MaxQueueSize
			}
			if req.Paused != nil {
				qState.Control.Paused = *req.Paused
			}
			if req.SerializeSameCWD != nil {
				v := *req.SerializeSameCWD
				qState.Control.SerializeSameCWD = &v
				qState.SerializeSameCWD = &v
			}
			qState.Message = "已更新队列配置"
			_ = json.NewEncoder(w).Encode(qState)
		case "/api/queue/tasks":
			var req struct {
				Title    string `json:"title"`
				Prompt   string `json:"prompt"`
				Priority string `json:"priority"`
				Target   string `json:"target"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			nt := studioQueueTask{TaskID: "tsk_new", Title: req.Title, Prompt: req.Prompt, Priority: req.Priority, Status: req.Target, CWD: "/tmp/demo", Role: "main"}
			if req.Target == "backlog" {
				qState.Backlog = append(qState.Backlog, nt)
			} else {
				qState.Queued = append(qState.Queued, nt)
			}
			qState.Message = "已创建任务"
			_ = json.NewEncoder(w).Encode(qState)
		case "/api/queue/tasks/action":
			var req struct {
				TaskID string `json:"task_id"`
				Action string `json:"action"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			qState.Message = "已执行 " + req.Action
			_ = json.NewEncoder(w).Encode(qState)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	a := &app{name: "飞书协同", studioHome: t.TempDir(), studioURL: ts.URL, studioToken: "test-tok"}

	// Validate strict wire.CheckView across UI versions 1, 3, 6 and all tabs + detail view.
	for _, ver := range []int{1, 3, 6} {
		for _, tab := range []string{"pending", "running", "waiting", "finished"} {
			v, err := a.taskQueueView(context.Background(), &ext.UIRequest{
				UIParams: wire.UIParams{
					UIVersion: ver,
					State:     ext.EncodeState(taskQueueState{Tab: tab}),
				},
			})
			if err != nil {
				t.Fatalf("ver=%d tab=%s error: %v", ver, tab, err)
			}
			if err := wire.CheckView(v); err != nil {
				t.Fatalf("CheckView failed for ver=%d tab=%s: %v", ver, tab, err)
			}
		}
		for _, openID := range []string{"tsk_q1", "todo_p1"} {
			dv, err := a.taskQueueView(context.Background(), &ext.UIRequest{
				UIParams: wire.UIParams{
					UIVersion: ver,
					State:     ext.EncodeState(taskQueueState{Tab: "running", OpenTask: openID}),
				},
			})
			if err != nil {
				t.Fatalf("detail ver=%d open=%s error: %v", ver, openID, err)
			}
			if err := wire.CheckView(dv); err != nil {
				t.Fatalf("detail CheckView failed for ver=%d open=%s: %v", ver, openID, err)
			}
			if openID == "todo_p1" {
				raw, _ := json.Marshal(dv)
				if strings.Contains(string(raw), "qt_act:stop:todo_p1") {
					t.Fatalf("persona-managed detail view must NOT expose broken bridge stop action")
				}
				if !strings.Contains(string(raw), "Persona 后台异步任务") || !strings.Contains(string(raw), "http://127.0.0.1:18660/todos/todo_p1") {
					t.Fatalf("persona-managed detail view missing source label or external URL: %s", string(raw))
				}
			}
		}
	}

	// Verify running tab v6 renders Persona row without destructive bridge stop action and shows total running=2.
	rv6, err := a.taskQueueView(context.Background(), &ext.UIRequest{
		UIParams: wire.UIParams{
			UIVersion: 6,
			State:     ext.EncodeState(taskQueueState{Tab: "running"}),
		},
	})
	if err != nil {
		t.Fatalf("v6 running view error: %v", err)
	}
	rv6JSON, _ := json.Marshal(rv6)
	if strings.Contains(string(rv6JSON), "qt_act:stop:todo_p1") {
		t.Fatalf("persona-managed running row must NOT attach bridge stop action")
	}
	if !strings.Contains(string(rv6JSON), "Persona · 执行中") || !strings.Contains(string(rv6JSON), "另有 1 个 Persona 后台异步任务在跑") {
		t.Fatalf("v6 running view missing Persona badge or capacity hint: %s", string(rv6JSON))
	}

	// Test Stepper hot-resize concurrency -> 6, cap -> 25, pause toggle, create task, and row action.
	res, err := a.taskQueueAction(context.Background(), &ext.UIRequest{
		UIParams: wire.UIParams{
			UIVersion: 6,
			Action:    "q_set_concurrency",
			Values:    map[string]string{"q_max_concurrent": "6"},
		},
	})
	if err != nil || res.View == nil {
		t.Fatalf("q_set_concurrency failed: %v", err)
	}
	if err := wire.CheckView(res.View); err != nil {
		t.Fatalf("post-resize CheckView failed: %v", err)
	}
	if qState.Control.MaxConcurrent != 6 {
		t.Fatalf("expected MaxConcurrent=6, got %d", qState.Control.MaxConcurrent)
	}

	if _, err := a.taskQueueAction(context.Background(), &ext.UIRequest{
		UIParams: wire.UIParams{
			UIVersion: 6,
			Action:    "q_set_cap",
			Values:    map[string]string{"q_max_queue_size": "25"},
		},
	}); err != nil || qState.Control.MaxQueueSize != 25 {
		t.Fatalf("q_set_cap failed: cap=%d err=%v", qState.Control.MaxQueueSize, err)
	}

	if _, err := a.taskQueueAction(context.Background(), &ext.UIRequest{
		UIParams: wire.UIParams{
			UIVersion: 6,
			Action:    "q_toggle_pause",
			Values:    map[string]string{"q_auto_dispatch": "false"},
		},
	}); err != nil || !qState.Control.Paused {
		t.Fatalf("q_toggle_pause failed: paused=%v err=%v", qState.Control.Paused, err)
	}

	if _, err := a.taskQueueAction(context.Background(), &ext.UIRequest{
		UIParams: wire.UIParams{
			UIVersion: 6,
			Action:    "q_create:queued",
			Values:    map[string]string{"new_q_title": "侧边栏新建任务", "new_q_prompt": "verify", "new_q_priority": "P0"},
		},
	}); err != nil || len(qState.Queued) != 2 {
		t.Fatalf("q_create failed: queued=%d err=%v", len(qState.Queued), err)
	}

	if _, err := a.taskQueueAction(context.Background(), &ext.UIRequest{
		UIParams: wire.UIParams{
			UIVersion: 6,
			Action:    "qt_act:move_top:tsk_q1",
		},
	}); err != nil {
		t.Fatalf("qt_act failed: %v", err)
	}

	// Verify 30s auto-refresh is enabled on main view & detail view.
	if rv6.RefreshAfter < 30 {
		t.Fatalf("expected RefreshAfter >= 30 on task queue board, got %d", rv6.RefreshAfter)
	}

	// Toggle同目录写任务串行锁 -> false via q_toggle_cwd_lock and verify CheckView passes.
	cwdRes, err := a.taskQueueAction(context.Background(), &ext.UIRequest{
		UIParams: wire.UIParams{
			UIVersion: 6,
			Action:    "q_toggle_cwd_lock",
			Values:    map[string]string{"q_serialize_same_cwd": "false"},
		},
	})
	if err != nil || cwdRes.View == nil {
		t.Fatalf("q_toggle_cwd_lock failed: %v", err)
	}
	if err := wire.CheckView(cwdRes.View); err != nil {
		t.Fatalf("post-cwd-lock CheckView failed: %v", err)
	}
	if qState.Control.SerializeSameCWD == nil || *qState.Control.SerializeSameCWD != false {
		t.Fatalf("expected SerializeSameCWD=false after toggle, got %v", qState.Control.SerializeSameCWD)
	}

	// Verify degraded/stale Persona warning + new Persona sources (queued/interaction/plan/session) render cleanly across versions.
	mu.Lock()
	qState.PersonaOnline = false
	qState.PersonaStale = true
	qState.PersonaError = "拉取 Persona 实时状态失败（后台任务超时），当前展示 8 秒前缓存"
	qState.PersonaDeferred = 2
	qState.PersonaQueued = 1
	qState.PersonaQueuedTasks = 1
	qState.PersonaRunningTasks = 1
	qState.PersonaActiveSessions = 1
	qState.PersonaRunning = 2
	qState.Queued = append(qState.Queued, studioQueueTask{
		TaskID: "todo_q_swap", Title: "DPSG-1301 Day 1 核验", CWD: "tiger-odoo", Role: "Persona 后台",
		Source: "persona", Status: "queued", CurrentStep: "Persona 准入排队：交换区已用 10.8 GiB", ReadOnlyQueue: true,
	})
	qState.Running = append(qState.Running, studioQueueTask{
		TaskID: "sess:s1", Title: "独立主脑会话", CWD: "Persona 会话", Role: "agy@backup1",
		Source: "persona_session", Status: "running", CurrentStep: "分析中", ReadOnlyQueue: true,
	})
	qState.Waiting = append(qState.Waiting,
		studioQueueTask{
			TaskID: "ix:ix1", Title: "推送确认", CWD: "Persona 会话", Role: "@dev3",
			Source: "persona_interaction", Status: "waiting", CurrentStep: "等待拍板 · 提问确认", ReadOnlyQueue: true,
		},
		studioQueueTask{
			TaskID: "plan:pl1", Title: "待审计划", CWD: "Persona 计划", Role: "Persona 计划",
			Source: "persona_plan", Status: "waiting", CurrentStep: "待批准启动（共 2 步）", ReadOnlyQueue: true,
		},
	)
	mu.Unlock()

	for _, ver := range []int{1, 3, 6, 18} {
		for _, tab := range []string{"pending", "running", "waiting"} {
			v, err := a.taskQueueView(context.Background(), &ext.UIRequest{
				UIParams: wire.UIParams{
					UIVersion: ver,
					State:     ext.EncodeState(taskQueueState{Tab: tab}),
				},
			})
			if err != nil {
				t.Fatalf("degraded ver=%d tab=%s err: %v", ver, tab, err)
			}
			if err := wire.CheckView(v); err != nil {
				t.Fatalf("degraded ver=%d tab=%s failed CheckView: %v", ver, tab, err)
			}
			raw, _ := json.Marshal(v)
			if !strings.Contains(string(raw), "Persona 拉取超时（暂展示缓存）") {
				t.Fatalf("degraded view missing visible stale warning: %s", string(raw))
			}
			if !strings.Contains(string(raw), "Persona 后台有 1 个任务处于准入排队") {
				t.Fatalf("view missing visible Persona queued admission banner: %s", string(raw))
			}
			if tab == "pending" && (!strings.Contains(string(raw), "Persona · 准入排队") || strings.Contains(string(raw), "qt_act:cancel:todo_q_swap")) {
				t.Fatalf("pending tab queued persona badge/actions mismatch: %s", string(raw))
			}
			if tab == "waiting" && (!strings.Contains(string(raw), "Persona · 待启动计划") || strings.Contains(string(raw), "qt_act:stop:ix:ix1")) {
				t.Fatalf("waiting tab badges/actions mismatch: %s", string(raw))
			}
			if tab == "running" && (!strings.Contains(string(raw), "Persona · 活跃会话") || strings.Contains(string(raw), "qt_act:stop:sess:s1")) {
				t.Fatalf("running tab badges/actions mismatch: %s", string(raw))
			}
		}
	}
}

func TestTaskQueueLiveReadOnlyCheckView(t *testing.T) {
	if strings.TrimSpace(t.TempDir()) == "" {
		return
	}
	// Run with STUDIO_LIVE_VERIFY=1 to audit live local Studio + Persona Hub rendering at UIVersion 18.
	if val, ok := lookupEnv("STUDIO_LIVE_VERIFY"); !ok || val != "1" {
		t.Skip("set STUDIO_LIVE_VERIFY=1 to run read-only live CheckView audit against local Studio")
	}
	a := &app{name: "飞书协同", studioHome: "~/.persona-lark-studio"}
	ctx := context.Background()

	var resp studioQueueResponse
	if err := a.callStudioAPI(ctx, http.MethodGet, "/api/queue", nil, &resp); err != nil {
		t.Fatalf("live GET /api/queue failed: %v", err)
	}
	t.Logf("live /api/queue: active_slots=%d persona_running=%d persona_waiting=%d total_running=%d",
		resp.ActiveSlots, resp.PersonaRunning, resp.PersonaWaiting, len(resp.Running))

	for _, tab := range []string{"pending", "running", "waiting", "finished"} {
		v, err := a.taskQueueView(ctx, &ext.UIRequest{
			UIParams: wire.UIParams{
				UIVersion: 18,
				State:     ext.EncodeState(taskQueueState{Tab: tab}),
			},
		})
		if err != nil {
			t.Fatalf("live tab=%s err: %v", tab, err)
		}
		if err := wire.CheckView(v); err != nil {
			t.Fatalf("live tab=%s failed CheckView: %v", tab, err)
		}
		t.Logf("PASS live tab=%s stats=%+v", tab, v.Sections[0].Items[0].Stats)
	}

	for _, rt := range resp.Running {
		dv, err := a.taskQueueView(ctx, &ext.UIRequest{
			UIParams: wire.UIParams{
				UIVersion: 18,
				State:     ext.EncodeState(taskQueueState{Tab: "running", OpenTask: rt.TaskID}),
			},
		})
		if err != nil {
			t.Fatalf("live detail task=%s err: %v", rt.TaskID, err)
		}
		if err := wire.CheckView(dv); err != nil {
			t.Fatalf("live detail task=%s failed CheckView: %v", rt.TaskID, err)
		}
		t.Logf("PASS live detail task=%s title=%q", rt.TaskID, dv.Title)
	}
}
