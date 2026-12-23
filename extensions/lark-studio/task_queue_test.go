// Author: xiaolicheng
package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
)

func TestTaskQueuePersonaPageAllVersionsAndActions(t *testing.T) {
	var mu sync.Mutex
	qState := studioQueueResponse{
		OK:          true,
		ActiveSlots: 1,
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
		},
		Waiting: []studioQueueTask{
			{TaskID: "tsk_w1", Title: "待确认改表方案", Prompt: "schema", CWD: "/tmp/demo", Role: "dev1", Priority: "P0", Status: "waiting", CurrentStep: "等待拍板"},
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
				MaxConcurrent *int  `json:"max_concurrent"`
				MaxQueueSize  *int  `json:"max_queue_size"`
				Paused        *bool `json:"paused"`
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
		dv, err := a.taskQueueView(context.Background(), &ext.UIRequest{
			UIParams: wire.UIParams{
				UIVersion: ver,
				State:     ext.EncodeState(taskQueueState{Tab: "pending", OpenTask: "tsk_q1"}),
			},
		})
		if err != nil {
			t.Fatalf("detail ver=%d error: %v", ver, err)
		}
		if err := wire.CheckView(dv); err != nil {
			t.Fatalf("detail CheckView failed for ver=%d: %v", ver, err)
		}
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
}
