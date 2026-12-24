// Author: xiaolicheng
package persona

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGlobalTaskPlansAndTasksHTTPDeserialization(t *testing.T) {
	var seenPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPaths = append(seenPaths, r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/task-plans":
			_, _ = w.Write([]byte(`{"plans":[{"id":"plan_1","state":"pending","conversation_id":"agy-sup-1","tasks":[{"title":"推送分支"}]}]}`))
		case "/api/v1/tasks":
			_, _ = w.Write([]byte(`{"tasks":[{"id":"todo_1","title":"官网线索重构","phase":"needs_you","ask_pending":true,"needs":{"kind":"decision","since":"2026-12-24T02:43:09Z"}}]}`))
		case "/api/v1/tasks/todo_1":
			_, _ = w.Write([]byte(`{"task":{"id":"todo_1","title":"官网线索重构","phase":"needs_you","agents":[{"machine_id":"mac_1","session_id":"s1"}],"supervision":{"supervisor":"agy-sup-1","state":"needs_user","reviews":[{"at":"2026-12-24T02:43:09Z","verdict":"needs_user","headline":"批准推送","recommend":"批准","options":[{"label":"批准","leads_to":"推送分支","grants_execute":true}]}]}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, "tok_test")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	plansGlobal, err := c.ListTaskPlans(ctx, "")
	if err != nil || len(plansGlobal) != 1 || plansGlobal[0].ResolvedConversationID() != "agy-sup-1" {
		t.Fatalf("ListTaskPlans global failed: plans=%+v err=%v", plansGlobal, err)
	}
	_, err = c.ListTaskPlans(ctx, "agy-sup-1")
	if err != nil {
		t.Fatalf("ListTaskPlans scoped failed: %v", err)
	}
	if len(seenPaths) < 2 || seenPaths[0] != "/api/v1/task-plans" || seenPaths[1] != "/api/v1/task-plans?conversation=agy-sup-1" {
		t.Fatalf("unexpected task-plans request paths: %v", seenPaths)
	}

	tasks, err := c.ListTasks(ctx)
	if err != nil || len(tasks) != 1 || tasks[0].Phase != "needs_you" || tasks[0].Needs == nil || tasks[0].Needs.Since != "2026-12-24T02:43:09Z" {
		t.Fatalf("ListTasks failed: tasks=%+v err=%v", tasks, err)
	}

	detail, err := c.GetTask(ctx, "todo_1")
	if err != nil || detail.Task.Supervision == nil || detail.Task.Supervision.Supervisor != "agy-sup-1" {
		t.Fatalf("GetTask failed: detail=%+v err=%v", detail, err)
	}
	if len(detail.Task.Supervision.Reviews) != 1 || !detail.Task.Supervision.Reviews[0].Options[0].GrantsExecute {
		t.Fatalf("expected GrantsExecute=true parsed from review options, got %+v", detail.Task.Supervision.Reviews)
	}
}
