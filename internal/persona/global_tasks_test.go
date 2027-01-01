// Author: xiaolicheng
package persona

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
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
	if len(detail.Task.Supervision.Reviews) != 1 || detail.Task.Supervision.Reviews[0].Options[0].GrantsExecute != GrantYes {
		t.Fatalf("expected GrantsExecute=true parsed from review options, got %+v", detail.Task.Supervision.Reviews)
	}
}

func TestTaskPlanFlexibleDeserializationAndStartPredicate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("conversation") {
		case "conv-status-proposed":
			_, _ = w.Write([]byte(`{"plans":[{"plan_id":"plan_a","status":"proposed","conversation":"agy-sup-1","tasks":[{"title":"任务A"}]}]}`))
		case "conv-envelope-nested":
			_, _ = w.Write([]byte(`{"task_plans":[{"id":"plan_b","state":"waiting-for-start","conversation":{"id":"agy-sup-2"},"tasks":[{"goal":"任务B"}]}]}`))
		case "conv-array-camel":
			_, _ = w.Write([]byte(`[{"planId":"plan_c","needsStart":true,"tasks":[{"title":"任务C"}]}]`))
		case "conv-task-level":
			_, _ = w.Write([]byte(`{"plans":[{"id":"plan_d","tasks":[{"title":"任务D","status":"awaiting_start"}]}]}`))
		case "conv-nested-plan-obj":
			_, _ = w.Write([]byte(`{"plans":[{"plan":{"id":"plan_nested","status":"awaiting_approval","tasks":[{"title":"嵌套任务"}]}}]}`))
		case "conv-non-pending":
			_, _ = w.Write([]byte(`{"plans":[
				{"id":"plan_started","state":"started","tasks":[{"title":"已启动"}]},
				{"id":"plan_open_started","state":"open","started_at":"2026-12-24T01:00:00Z","tasks":[{"title":"已启动open"}]},
				{"id":"plan_open_todos","state":"open","tasks":[{"title":"已有todo","todo_id":"todo_1"}]},
				{"id":"plan_open_waiting","state":"open","tasks":[{"title":"待启动open"}]},
				{"id":"plan_withdrawn","state":"withdrawn","tasks":[{"title":"已撤回"}]},
				{"id":"plan_mystery","state":"brand_new_hub_state","tasks":[{"title":"未知态"}]},
				{"state":"pending","tasks":[{"title":"缺ID"}]}
			]}`))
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

	plansA, err := c.ListTaskPlans(ctx, "conv-status-proposed")
	if err != nil || len(plansA) != 1 {
		t.Fatalf("conv-status-proposed failed: plans=%+v err=%v", plansA, err)
	}
	if plansA[0].ResolvedID() != "plan_a" || plansA[0].ID != "plan_a" || plansA[0].ResolvedConversationID() != "agy-sup-1" || !plansA[0].NeedsStartApproval() {
		t.Fatalf("expected plan_a waiting for start, got %+v", plansA[0])
	}

	plansB, err := c.ListTaskPlans(ctx, "conv-envelope-nested")
	if err != nil || len(plansB) != 1 || plansB[0].ResolvedID() != "plan_b" || plansB[0].ResolvedConversationID() != "agy-sup-2" || !plansB[0].NeedsStartApproval() {
		t.Fatalf("conv-envelope-nested failed: plans=%+v err=%v", plansB, err)
	}

	plansC, err := c.ListTaskPlans(ctx, "conv-array-camel")
	if err != nil || len(plansC) != 1 || plansC[0].ResolvedID() != "plan_c" || plansC[0].ResolvedConversationID() != "conv-array-camel" || !plansC[0].NeedsStartApproval() {
		t.Fatalf("conv-array-camel failed: plans=%+v err=%v", plansC, err)
	}

	plansD, err := c.ListTaskPlans(ctx, "conv-task-level")
	if err != nil || len(plansD) != 1 || !plansD[0].NeedsStartApproval() {
		t.Fatalf("conv-task-level failed: plans=%+v err=%v", plansD, err)
	}

	plansNested, err := c.ListTaskPlans(ctx, "conv-nested-plan-obj")
	if err != nil || len(plansNested) != 1 || plansNested[0].ResolvedID() != "plan_nested" || !plansNested[0].NeedsStartApproval() {
		t.Fatalf("conv-nested-plan-obj failed: plans=%+v err=%v", plansNested, err)
	}

	plansMixed, err := c.ListTaskPlans(ctx, "conv-non-pending")
	if err != nil || len(plansMixed) != 7 {
		t.Fatalf("conv-non-pending failed: len=%d err=%v", len(plansMixed), err)
	}
	if plansMixed[0].NeedsStartApproval() {
		t.Fatalf("started plan must NOT need start approval")
	}
	if plansMixed[1].NeedsStartApproval() {
		t.Fatalf("open plan with started_at must NOT need start approval")
	}
	if plansMixed[2].NeedsStartApproval() {
		t.Fatalf("open plan whose tasks all have todo_id must NOT need start approval")
	}
	if !plansMixed[3].NeedsStartApproval() {
		t.Fatalf("open plan with unstarted tasks MUST need start approval")
	}
	if plansMixed[4].NeedsStartApproval() || !plansMixed[4].IsClosed() {
		t.Fatalf("withdrawn plan must be closed and NOT need start approval")
	}
	if plansMixed[5].NeedsStartApproval() || !plansMixed[5].HasUnrecognizedState() {
		t.Fatalf("mystery state plan must be flagged as HasUnrecognizedState without false start")
	}
	if plansMixed[6].NeedsStartApproval() || !plansMixed[6].HasUnrecognizedState() {
		t.Fatalf("missing-id plan must be flagged as HasUnrecognizedState without false start")
	}
}

// P1-1: Terminal states and started evidence must strictly take precedence over pending/start flags.
func TestTaskPlanTerminalAndStartedEvidenceBeatPendingFlags(t *testing.T) {
	cases := []struct {
		name       string
		rawJSON    string
		wantStart  bool
		wantClosed bool
	}{
		{
			name:       "pending state with started status",
			rawJSON:    `{"id":"p1","state":"pending","status":"started","needs_start":true,"tasks":[{"title":"t1"}]}`,
			wantStart:  false,
			wantClosed: false,
		},
		{
			name:       "pending state with dismissed phase",
			rawJSON:    `{"id":"p2","state":"pending","phase":"dismissed","needs_start":true,"tasks":[{"title":"t1"}]}`,
			wantStart:  false,
			wantClosed: true,
		},
		{
			name:       "pending state with cancelled status",
			rawJSON:    `{"id":"p3","state":"pending","status":"cancelled","tasks":[{"title":"t1"}]}`,
			wantStart:  false,
			wantClosed: true,
		},
		{
			name:       "pending state with withdrawn_at timestamp",
			rawJSON:    `{"id":"p4","state":"pending","withdrawn_at":"2026-12-24T05:00:00Z","needs_start":true,"tasks":[{"title":"t1"}]}`,
			wantStart:  false,
			wantClosed: true,
		},
		{
			name:       "pending state with started_at timestamp",
			rawJSON:    `{"id":"p5","state":"pending","started_at":"2026-12-24T05:00:00Z","needs_start":true,"tasks":[{"title":"t1"}]}`,
			wantStart:  false,
			wantClosed: false,
		},
		{
			name:       "pending state with one running task and one pending task",
			rawJSON:    `{"id":"p6","state":"pending","tasks":[{"title":"t1","status":"running"},{"title":"t2","status":"pending"}]}`,
			wantStart:  false,
			wantClosed: false,
		},
		{
			name:       "pending state with one completed task",
			rawJSON:    `{"id":"p7","state":"pending","tasks":[{"title":"t1","state":"pending","status":"completed"},{"title":"t2","status":"pending"}]}`,
			wantStart:  false,
			wantClosed: false,
		},
		{
			name:       "pending state with task todo_id",
			rawJSON:    `{"id":"p8","state":"pending","tasks":[{"title":"t1","todo_id":"todo_99"},{"title":"t2"}]}`,
			wantStart:  false,
			wantClosed: false,
		},
		{
			name:       "pending state with completed_at",
			rawJSON:    `{"id":"p9","state":"pending","completed_at":"2026-12-24T05:05:00Z","tasks":[{"title":"t1"}]}`,
			wantStart:  false,
			wantClosed: false,
		},
		{
			name:       "pending state with rejected_at and expired_at",
			rawJSON:    `{"id":"p10","state":"awaiting_start","rejected_at":"2026-12-24T05:05:00Z","tasks":[{"title":"t1"}]}`,
			wantStart:  false,
			wantClosed: true,
		},
		{
			name:       "truly unstarted pending plan",
			rawJSON:    `{"id":"p11","state":"pending","tasks":[{"title":"t1","status":"pending"}]}`,
			wantStart:  true,
			wantClosed: false,
		},
		// R3-1: Bidirectional nested conflicts (outer pending + nested terminal/started, and reverse)
		{
			name:       "outer pending with nested plan started",
			rawJSON:    `{"id":"p12","state":"pending","needs_start":true,"plan":{"id":"p12","state":"started","tasks":[{"title":"t1"}]}}`,
			wantStart:  false,
			wantClosed: false,
		},
		{
			name:       "outer pending with nested plan dismissed",
			rawJSON:    `{"id":"p13","state":"pending","needs_start":true,"plan":{"id":"p13","state":"dismissed","tasks":[{"title":"t1"}]}}`,
			wantStart:  false,
			wantClosed: true,
		},
		{
			name:       "outer pending tasks with nested running subtask",
			rawJSON:    `{"id":"p14","state":"pending","tasks":[{"title":"t1","status":"pending"}],"plan":{"id":"p14","state":"pending","tasks":[{"title":"t1","status":"running"}]}}`,
			wantStart:  false,
			wantClosed: false,
		},
		{
			name:       "outer started with nested plan pending and needs_start true",
			rawJSON:    `{"id":"p15","state":"started","plan":{"id":"p15","state":"pending","needs_start":true,"tasks":[{"title":"t1"}]}}`,
			wantStart:  false,
			wantClosed: false,
		},
		{
			name:       "outer dismissed with nested plan pending",
			rawJSON:    `{"id":"p16","state":"dismissed","plan":{"id":"p16","state":"pending","tasks":[{"title":"t1"}]}}`,
			wantStart:  false,
			wantClosed: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var pl TaskPlan
			if err := pl.UnmarshalJSON([]byte(tc.rawJSON)); err != nil {
				t.Fatalf("unmarshal failed: %v", err)
			}
			if got := pl.NeedsStartApproval(); got != tc.wantStart {
				t.Fatalf("NeedsStartApproval() = %v, want %v (plan=%+v)", got, tc.wantStart, pl)
			}
			if got := pl.IsClosed(); got != tc.wantClosed {
				t.Fatalf("IsClosed() = %v, want %v (plan=%+v)", got, tc.wantClosed, pl)
			}
			if !tc.wantStart && pl.HasUnrecognizedState() {
				t.Fatalf("terminal/started plan must NOT be reported as HasUnrecognizedState")
			}
		})
	}
}

// P1-2: JSON null must preserve tri-state (nil) and NEVER decode as false masking subsequent true synonyms.
func TestTaskPlanJSONNullTriStateSemantics(t *testing.T) {
	cases := []struct {
		name      string
		rawJSON   string
		wantStart bool
		wantNilNS bool
	}{
		{
			name:      "needs_start null does not mask camelCase needsStart true",
			rawJSON:   `{"id":"n1","needs_start":null,"needsStart":true,"tasks":[{"title":"A"}]}`,
			wantStart: true,
			wantNilNS: false,
		},
		{
			name:      "needs_start null does not mask awaiting_start true",
			rawJSON:   `{"id":"n2","needs_start":null,"awaiting_start":true,"tasks":[{"title":"A"}]}`,
			wantStart: true,
			wantNilNS: true,
		},
		{
			name:      "needs_start null does not mask soft pending open state",
			rawJSON:   `{"id":"n3","state":"open","needs_start":null,"awaiting_start":null,"tasks":[{"title":"A"}]}`,
			wantStart: true,
			wantNilNS: true,
		},
		{
			name:      "explicit needs_start false suppresses start approval",
			rawJSON:   `{"id":"n4","state":"open","needs_start":false,"tasks":[{"title":"A"}]}`,
			wantStart: false,
			wantNilNS: false,
		},
		{
			name:      "outer null inherits nested plan needs_start true",
			rawJSON:   `{"needs_start":null,"plan":{"id":"n5","needs_start":true,"tasks":[{"title":"A"}]}}`,
			wantStart: true,
			wantNilNS: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var pl TaskPlan
			if err := pl.UnmarshalJSON([]byte(tc.rawJSON)); err != nil {
				t.Fatalf("unmarshal failed: %v", err)
			}
			if (pl.NeedsStart == nil) != tc.wantNilNS {
				t.Fatalf("NeedsStart nil=%v, want %v", pl.NeedsStart == nil, tc.wantNilNS)
			}
			if got := pl.NeedsStartApproval(); got != tc.wantStart {
				t.Fatalf("NeedsStartApproval() = %v, want %v", got, tc.wantStart)
			}
		})
	}
}

// P1-3 & R3-2: Unrecognized JSON structures, empty objects, and unknown array elements must return ErrKindDecodeSchema.
func TestListTaskPlansUnknownSchemaReturnsErrorNotEmpty(t *testing.T) {
	bodies := map[string]string{
		"empty-obj":         `{}`,
		"unknown-wrapper":   `{"data":[{"id":"p1","state":"pending"}]}`,
		"ok-only":           `{"ok":true}`,
		"bare-null":         `null`,
		"empty-body":        ``,
		"scalar-string":     `"hello"`,
		"wrong-plans-type":  `{"plans":"not-a-list"}`,
		"empty-plan-obj":    `{"plan":{}}`,
		"unknown-plan-obj":  `{"plan":{"mystery_field":123}}`,
		"arr-empty-obj":     `[{}]`,
		"arr-unknown-obj":   `[{"foo":"bar"}]`,
		"arr-null-elem":     `[null]`,
		"plans-empty-obj":   `{"plans":[{}]}`,
		"plans-unknown-obj": `{"plans":[{"foo":123}]}`,
		"plans-null-elem":   `{"plans":[null]}`,
		"valid-empty-arr":   `[]`,
		"valid-empty-env":   `{"plans":[]}`,
		"valid-null-plans":  `{"plans":null}`,
		"valid-null-plan":   `{"plan":null}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body, ok := bodies[r.URL.Query().Get("conversation")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, "tok_test")
	if err != nil {
		t.Fatal(err)
	}

	badCases := []string{
		"empty-obj", "unknown-wrapper", "ok-only", "bare-null", "empty-body",
		"scalar-string", "wrong-plans-type", "empty-plan-obj", "unknown-plan-obj",
		"arr-empty-obj", "arr-unknown-obj", "arr-null-elem",
		"plans-empty-obj", "plans-unknown-obj", "plans-null-elem",
	}
	for _, bad := range badCases {
		plans, err := c.ListTaskPlans(context.Background(), bad)
		if err == nil {
			t.Fatalf("case %s: expected schema error, got plans=%+v err=nil", bad, plans)
		}
		kind, _ := ClassifyError(err)
		if kind != ErrKindDecodeSchema {
			t.Fatalf("case %s: expected ErrKindDecodeSchema, got kind=%q err=%v", bad, kind, err)
		}
	}

	for _, good := range []string{"valid-empty-arr", "valid-empty-env", "valid-null-plans", "valid-null-plan"} {
		plans, err := c.ListTaskPlans(context.Background(), good)
		if err != nil || len(plans) != 0 {
			t.Fatalf("case %s: expected empty valid slice, got plans=%+v err=%v", good, plans, err)
		}
	}

	// Unknown-state plan without tasks must still be flagged as HasUnrecognizedState so callers keep cards alive.
	var noTasksMystery TaskPlan
	if err := noTasksMystery.UnmarshalJSON([]byte(`{"id":"p_mystery_no_tasks","state":"brand_new_future_state"}`)); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if !noTasksMystery.HasUnrecognizedState() || noTasksMystery.NeedsStartApproval() {
		t.Fatalf("unknown-state plan with empty tasks must set HasUnrecognizedState=true and NeedsStartApproval=false")
	}
}

// R3-7C & R3-8 & R3-9: 404/409 plan conflict classification, context.Canceled classification, and ErrorKind allowlisting.
func TestPlanConflictVerificationAndCancelClassification(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/task-plans":
			_, _ = w.Write([]byte(`{"plans":[
				{"id":"plan_dismissed","state":"dismissed","tasks":[{"title":"A"}]},
				{"id":"plan_started","state":"started","tasks":[{"title":"B"}]}
			]}`))
		case "/api/v1/task-plans/plan_dismissed/start",
			"/api/v1/task-plans/plan_started/dismiss",
			"/api/v1/task-plans/plan_started/start",
			"/api/v1/task-plans/plan_dismissed/dismiss":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"conflict"}`))
		case "/api/v1/task-plans/plan_gone/start":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, "tok_test")
	if err != nil {
		t.Fatal(err)
	}

	// Contradictory terminal states MUST return ErrPlanStateConflict (never silent nil)!
	if err := c.StartTaskPlan(context.Background(), "plan_dismissed"); !errors.Is(err, ErrPlanStateConflict) {
		t.Fatalf("StartTaskPlan on dismissed plan must return ErrPlanStateConflict, got %v", err)
	}
	if err := c.DismissTaskPlan(context.Background(), "plan_started"); !errors.Is(err, ErrPlanStateConflict) {
		t.Fatalf("DismissTaskPlan on started plan must return ErrPlanStateConflict, got %v", err)
	}
	// Matching terminal states are idempotent success (nil).
	if err := c.StartTaskPlan(context.Background(), "plan_started"); err != nil {
		t.Fatalf("StartTaskPlan on already-started plan should succeed idempotently, got %v", err)
	}
	if err := c.DismissTaskPlan(context.Background(), "plan_dismissed"); err != nil {
		t.Fatalf("DismissTaskPlan on already-dismissed plan should succeed idempotently, got %v", err)
	}
	// 404 gone returns ErrPlanAlreadyHandled (distinct from verified start success).
	if err := c.StartTaskPlan(context.Background(), "plan_gone"); !errors.Is(err, ErrPlanAlreadyHandled) {
		t.Fatalf("StartTaskPlan on gone 404 plan must return ErrPlanAlreadyHandled, got %v", err)
	}

	// R3-8: Pre-canceled context MUST classify as ErrKindCanceled and preserve errors.Is(err, context.Canceled)!
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = c.ListTaskPlans(cctx, "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled request must preserve context.Canceled, got %v", err)
	}
	if kind, _ := ClassifyError(err); kind != ErrKindCanceled {
		t.Fatalf("canceled request must classify as ErrKindCanceled (never network), got %q", kind)
	}

	// R3-9: Arbitrary non-whitelisted APIError.Kind must normalize to ErrKindUnknown!
	if kind, _ := ClassifyError(&APIError{Kind: ErrorKind("SYNTH_ARBITRARY_KIND_SECRET")}); kind != ErrKindUnknown {
		t.Fatalf("unwhitelisted ErrorKind must normalize to ErrKindUnknown, got %q", kind)
	}
}

// P1-9: HTTP errors never echo upstream free text, and TaskPlan only retains whitelisted KnownKeys.
func TestClientSanitizesUpstreamErrorsAndWhitelistsPlanKeys(t *testing.T) {
	const secretErr = "SYNTH_UPSTREAM_ERR_SECRET_991"
	const secretKey = "SYNTH_UNKNOWN_FIELD_SECRET_992"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("conversation") {
		case "err500":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"` + secretErr + `"}`))
		case "err400":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"message":"` + secretErr + `"}`))
		case "unknown-keys":
			_, _ = w.Write([]byte(`{"plans":[{"id":"p_k1","state":"mystery_raw_state","` + secretKey + `":"val","tasks":[{"title":"t1"}]}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, "tok_test")
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		conv     string
		wantKind ErrorKind
		wantCode int
	}{
		{"err500", ErrKindHTTP5xx, 500},
		{"err400", ErrKindHTTP4xx, 400},
	} {
		_, err := c.ListTaskPlans(context.Background(), tc.conv)
		if err == nil {
			t.Fatalf("%s: expected error", tc.conv)
		}
		if strings.Contains(err.Error(), secretErr) {
			t.Fatalf("%s: API error leaked upstream free text: %s", tc.conv, err.Error())
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Kind != tc.wantKind || apiErr.StatusCode != tc.wantCode {
			t.Fatalf("%s: expected APIError(%s,%d), got %#v", tc.conv, tc.wantKind, tc.wantCode, err)
		}
	}

	plans, err := c.ListTaskPlans(context.Background(), "unknown-keys")
	if err != nil || len(plans) != 1 {
		t.Fatalf("unknown-keys failed: plans=%+v err=%v", plans, err)
	}
	if plans[0].UnknownKeyCount != 1 {
		t.Fatalf("expected UnknownKeyCount=1, got %d", plans[0].UnknownKeyCount)
	}
	for _, k := range plans[0].KnownKeys {
		if k == secretKey {
			t.Fatalf("KnownKeys must NEVER retain unknown raw key %q", secretKey)
		}
	}
	wantKnown := []string{"id", "state", "tasks"}
	if !reflect.DeepEqual(plans[0].KnownKeys, wantKnown) {
		t.Fatalf("KnownKeys = %v, want %v", plans[0].KnownKeys, wantKnown)
	}
}

// P1-11: Strict separation between read-only plan discovery candidates and explicit supervisor writeback targets.
func TestTaskSupervisorVsDiscoverySeparation(t *testing.T) {
	ts := TaskSummary{ID: "todo_1", Conversation: "agy-origin-1"}
	if got := ts.ExplicitSupervisor(); got != "" {
		t.Fatalf("ExplicitSupervisor must NEVER fall back to origin Conversation, got %q", got)
	}
	if got := ts.PlanDiscoveryConversations(); !reflect.DeepEqual(got, []string{"agy-origin-1"}) {
		t.Fatalf("PlanDiscoveryConversations = %v, want [agy-origin-1]", got)
	}
	ts.Supervision = &TaskSupervision{Supervisor: "agy-sup-2"}
	if got := ts.ExplicitSupervisor(); got != "agy-sup-2" {
		t.Fatalf("expected explicit supervision.supervisor, got %q", got)
	}
	if got := ts.PlanDiscoveryConversations(); !reflect.DeepEqual(got, []string{"agy-sup-2", "agy-origin-1"}) {
		t.Fatalf("PlanDiscoveryConversations = %v, want [agy-sup-2 agy-origin-1]", got)
	}

	// TaskDetail with ONLY brief.conversation + worker agent -> discovery includes brief, explicit writeback target is empty!
	var td TaskDetail
	td.Task.Brief = &TaskBrief{Conversation: "agy-from-brief"}
	td.Task.Agents = []TaskAgentRef{{MachineID: "mac_worker_only", SessionID: "worker-1"}}
	if sid, mid := td.ExplicitSupervisorTarget(); sid != "" || mid != "" {
		t.Fatalf("brief.conversation and worker agent must NOT produce writeback target, got sid=%q mid=%q", sid, mid)
	}
	if got := td.PlanDiscoveryConversations(); !reflect.DeepEqual(got, []string{"agy-from-brief"}) {
		t.Fatalf("PlanDiscoveryConversations = %v, want [agy-from-brief]", got)
	}

	// Adding review.supervisor -> writeback target uses review.supervisor, still NEVER steals worker-1's machineID!
	td.Review = &TaskReviewMeta{Supervisor: "agy-from-review"}
	if sid, mid := td.ExplicitSupervisorTarget(); sid != "agy-from-review" || mid != "" {
		t.Fatalf("expected sid=agy-from-review mid=\"\" (must not steal worker machine), got sid=%q mid=%q", sid, mid)
	}

	// Adding supervision.supervisor + matching agent entry -> resolves both session & matching machineID.
	td.Task.Supervision = &TaskSupervision{Supervisor: "agy-from-supervision"}
	td.Task.Agents = append(td.Task.Agents, TaskAgentRef{MachineID: "mac_sup_match", SessionID: "agy-from-supervision"})
	if sid, mid := td.ExplicitSupervisorTarget(); sid != "agy-from-supervision" || mid != "mac_sup_match" {
		t.Fatalf("expected sid=agy-from-supervision mid=mac_sup_match, got sid=%q mid=%q", sid, mid)
	}
	if got := td.PlanDiscoveryConversations(); !reflect.DeepEqual(got, []string{"agy-from-supervision", "agy-from-review", "agy-from-brief"}) {
		t.Fatalf("PlanDiscoveryConversations = %v", got)
	}
}

func TestPlan409UnverifiedIsNotAlreadyHandled(t *testing.T) {
	for _, body := range []string{"", `{"plans":[]}`, `{"plans":[{"id":"p","state":"unknown"}]}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusConflict)
			} else if body == "" {
				w.WriteHeader(http.StatusServiceUnavailable)
			} else {
				fmt.Fprint(w, body)
			}
		}))
		c, err := NewClient(srv.URL, "test")
		if err != nil {
			srv.Close()
			t.Fatal(err)
		}
		for _, call := range []func(context.Context, string) error{c.StartTaskPlan, c.DismissTaskPlan} {
			err := call(t.Context(), "p")
			if kind, code := ClassifyError(err); kind != ErrKindConflict || code != 409 || errors.Is(err, ErrPlanAlreadyHandled) || errors.Is(err, ErrPlanStateConflict) {
				t.Errorf("unverified 409 with %q: %v", body, err)
			}
		}
		srv.Close()
	}
}

func TestPlanConflictStillPendingReturnsRetryableError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/task-plans":
			_, _ = w.Write([]byte(`{"plans":[
				{"id":"plan_still_pend","state":"pending","tasks":[{"title":"等待中"}]},
				{"id":"plan_dup_started","state":"pending","tasks":[{"title":"旧副本"}]},
				{"id":"plan_dup_started","state":"started","tasks":[{"title":"新副本"}]}
			]}`))
		case "/api/v1/task-plans/plan_still_pend/start",
			"/api/v1/task-plans/plan_still_pend/dismiss",
			"/api/v1/task-plans/plan_dup_started/start",
			"/api/v1/task-plans/plan_dup_started/dismiss":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"lock busy"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, "tok_test")
	if err != nil {
		t.Fatal(err)
	}

	// Still-pending 409 MUST return retryable ErrPlanStillPending (never ErrPlanAlreadyHandled).
	errStart := c.StartTaskPlan(context.Background(), "plan_still_pend")
	if !errors.Is(errStart, ErrPlanStillPending) || errors.Is(errStart, ErrPlanAlreadyHandled) || errors.Is(errStart, ErrPlanStateConflict) {
		t.Fatalf("expected ErrPlanStillPending on still-pending start 409, got %v", errStart)
	}
	if kind, code := ClassifyError(errStart); kind != ErrKindConflict || code != http.StatusConflict {
		t.Fatalf("expected ErrKindConflict/409, got kind=%q code=%d", kind, code)
	}

	errDismiss := c.DismissTaskPlan(context.Background(), "plan_still_pend")
	if !errors.Is(errDismiss, ErrPlanStillPending) || errors.Is(errDismiss, ErrPlanAlreadyHandled) {
		t.Fatalf("expected ErrPlanStillPending on still-pending dismiss 409, got %v", errDismiss)
	}

	// Duplicate pending+started entries: started evidence MUST still win over pending!
	if err := c.StartTaskPlan(context.Background(), "plan_dup_started"); err != nil {
		t.Fatalf("expected idempotent nil when started copy coexists with stale pending copy, got %v", err)
	}
	if err := c.DismissTaskPlan(context.Background(), "plan_dup_started"); !errors.Is(err, ErrPlanStateConflict) {
		t.Fatalf("expected ErrPlanStateConflict when dismissing plan with started copy, got %v", err)
	}
}

func TestListTaskPlansSkipsMalformedSiblingAndPreservesValidAndUnknownState(t *testing.T) {
	const secretLeak = "SYNTH_MALFORMED_SECRET_778"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("conversation") {
		case "conv-mixed":
			_, _ = w.Write([]byte(`{"plans":[
				{"id":"plan_valid_1","state":"pending","tasks":[{"title":"正常任务"}]},
				{"` + secretLeak + `":"bad"},
				null,
				"corrupt_scalar",
				{"id":"plan_future_keep","state":"brand_new_state","unknown_col":42}
			]}`))
		case "conv-arr-mixed":
			_, _ = w.Write([]byte(`[{"id":"plan_arr_ok","state":"awaiting_start","tasks":[{"title":"数组正常"}]}, {}]`))
		case "conv-all-bad":
			_, _ = w.Write([]byte(`{"plans":[{"foo":"bar"}, null, {}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, "tok_test")
	if err != nil {
		t.Fatal(err)
	}

	plans, err := c.ListTaskPlans(context.Background(), "conv-mixed")
	if err != nil {
		t.Fatalf("mixed list with valid siblings must NOT fail whole batch, got err=%v", err)
	}
	if len(plans) != 2 {
		t.Fatalf("expected 2 valid/keepalive plans decoded (3 malformed skipped), got %d (%+v)", len(plans), plans)
	}
	if plans[0].ResolvedID() != "plan_valid_1" || !plans[0].NeedsStartApproval() || plans[0].SkippedMalformedInBatch != 3 {
		t.Fatalf("unexpected first plan: %+v", plans[0])
	}
	if plans[1].ResolvedID() != "plan_future_keep" || !plans[1].HasUnrecognizedState() || plans[1].UnknownKeyCount != 1 || plans[1].SkippedMalformedInBatch != 3 {
		t.Fatalf("unknown-state sibling must retain keep-alive & unknown key count: %+v", plans[1])
	}

	arrPlans, err := c.ListTaskPlans(context.Background(), "conv-arr-mixed")
	if err != nil || len(arrPlans) != 1 || arrPlans[0].ResolvedID() != "plan_arr_ok" || arrPlans[0].SkippedMalformedInBatch != 1 {
		t.Fatalf("top-level mixed array failed: plans=%+v err=%v", arrPlans, err)
	}

	// All-malformed list MUST still fail closed with ErrKindDecodeSchema!
	if _, err := c.ListTaskPlans(context.Background(), "conv-all-bad"); err == nil {
		t.Fatalf("all-malformed list must fail closed")
	} else if kind, _ := ClassifyError(err); kind != ErrKindDecodeSchema {
		t.Fatalf("expected ErrKindDecodeSchema for all-malformed list, got %q (%v)", kind, err)
	}
}

func TestTaskPlanFlatAndNestedPayloadPermutations(t *testing.T) {
	cases := []struct {
		name      string
		rawJSON   string
		wantID    string
		wantConv  string
		wantStart bool
		wantClose bool
		wantUnk   bool
	}{
		{
			name:      "flat_standard_pending",
			rawJSON:   `{"id":"flat_1","state":"pending","conversation_id":"conv_f1","tasks":[{"title":"步骤1"}]}`,
			wantID:    "flat_1",
			wantConv:  "conv_f1",
			wantStart: true,
		},
		{
			name:      "flat_camelCase_bool_true",
			rawJSON:   `{"planId":"flat_2","needsStart":true,"conversationId":"conv_f2","tasks":[{"name":"步骤2"}]}`,
			wantID:    "flat_2",
			wantConv:  "conv_f2",
			wantStart: true,
		},
		{
			name:      "flat_explicit_false_overrides_open",
			rawJSON:   `{"id":"flat_3","state":"open","needs_start":false,"tasks":[{"title":"无需启动"}]}`,
			wantID:    "flat_3",
			wantStart: false,
		},
		{
			name:      "nested_outer_null_nested_true",
			rawJSON:   `{"conversation_id":"conv_n1","needs_start":null,"plan":{"id":"nest_1","needs_start":true,"tasks":[{"title":"嵌套待启"}]}}`,
			wantID:    "nest_1",
			wantConv:  "conv_n1",
			wantStart: true,
		},
		{
			name:      "nested_outer_true_nested_false_conservative_false_wins",
			rawJSON:   `{"id":"nest_2","needs_start":true,"plan":{"id":"nest_2","needs_start":false,"tasks":[{"title":"内层已否决"}]}}`,
			wantID:    "nest_2",
			wantStart: false,
		},
		{
			name:      "nested_outer_false_nested_true_conservative_false_wins",
			rawJSON:   `{"id":"nest_3","needs_start":false,"plan":{"id":"nest_3","needs_start":true,"tasks":[{"title":"外层已否决"}]}}`,
			wantID:    "nest_3",
			wantStart: false,
		},
		{
			name:      "nested_outer_true_nested_omitted_stays_true",
			rawJSON:   `{"id":"nest_4","needs_start":true,"conversation":"conv_n4","plan":{"title":"标题在内层","tasks":[{"title":"子任务"}]}}`,
			wantID:    "nest_4",
			wantConv:  "conv_n4",
			wantStart: true,
		},
		{
			name:      "nested_outer_pending_nested_started_at_wins",
			rawJSON:   `{"id":"nest_5","state":"pending","needs_start":true,"plan":{"id":"nest_5","started_at":"2026-12-24T10:00:00Z","tasks":[{"title":"已启动"}]}}`,
			wantID:    "nest_5",
			wantStart: false,
		},
		{
			name:      "nested_outer_pending_nested_withdrawn_wins",
			rawJSON:   `{"id":"nest_6","state":"pending","plan":{"id":"nest_6","status":"withdrawn","tasks":[{"title":"已撤回"}]}}`,
			wantID:    "nest_6",
			wantStart: false,
			wantClose: true,
		},
		{
			name:      "nested_unknown_state_keeps_alive",
			rawJSON:   `{"conversation_id":"conv_n7","plan":{"id":"nest_7","state":"future_review_gate"}}`,
			wantID:    "nest_7",
			wantConv:  "conv_n7",
			wantStart: false,
			wantUnk:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var pl TaskPlan
			if err := pl.UnmarshalJSON([]byte(tc.rawJSON)); err != nil {
				t.Fatalf("unmarshal failed: %v", err)
			}
			if got := pl.ResolvedID(); got != tc.wantID {
				t.Fatalf("ResolvedID() = %q, want %q", got, tc.wantID)
			}
			if tc.wantConv != "" && pl.ResolvedConversationID() != tc.wantConv {
				t.Fatalf("ResolvedConversationID() = %q, want %q", pl.ResolvedConversationID(), tc.wantConv)
			}
			if got := pl.NeedsStartApproval(); got != tc.wantStart {
				t.Fatalf("NeedsStartApproval() = %v, want %v (plan=%+v)", got, tc.wantStart, pl)
			}
			if got := pl.IsClosed(); got != tc.wantClose {
				t.Fatalf("IsClosed() = %v, want %v", got, tc.wantClose)
			}
			if got := pl.HasUnrecognizedState(); got != tc.wantUnk {
				t.Fatalf("HasUnrecognizedState() = %v, want %v", got, tc.wantUnk)
			}
		})
	}
}

func TestResolveInteractionHTTPStatusSemantics(t *testing.T) {
	var listStatus int
	var listBody string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/interactions" {
			if listStatus == 0 {
				listStatus = http.StatusOK
			}
			w.WriteHeader(listStatus)
			_, _ = w.Write([]byte(listBody))
			return
		}
		if r.Method == http.MethodPost {
			switch r.URL.Path {
			case "/api/v1/interactions/ix_ok/resolve":
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true}`))
			case "/api/v1/interactions/ix_queued_202/resolve":
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{"ok":true,"status":"queued"}`))
			case "/api/v1/interactions/ix_queued_202_empty/resolve":
				w.WriteHeader(http.StatusAccepted)
			case "/api/v1/interactions/ix_queued_200/resolve":
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true,"status":"queued"}`))
			case "/api/v1/interactions/ix_gone_404/resolve":
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"not found"}`))
			case "/api/v1/interactions/ix_gone_410/resolve":
				w.WriteHeader(http.StatusGone)
				_, _ = w.Write([]byte(`{"status":"withdrawn"}`))
			case "/api/v1/interactions/ix_conflict_live/resolve",
				"/api/v1/interactions/ix_conflict_gone/resolve",
				"/api/v1/interactions/ix_conflict_list_fail/resolve":
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"codex_answer_busy"}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, "tok_test")
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	ctx := context.Background()

	// Verify ListInteractions deserializes new desktop/queued metadata fields.
	listStatus = http.StatusOK
	listBody = `{"interactions":[{"id":"cxq_meta","session_id":"01a2-desktop","kind":"question","agent":"codex","agent_label":"Codex","answer_delivery":"queued","answer_wait_reason":"native_unavailable","can_queue_answer":true}]}`
	ixs, err := c.ListInteractions(ctx)
	if err != nil || len(ixs) != 1 {
		t.Fatalf("ListInteractions failed: ixs=%+v err=%v", ixs, err)
	}
	if ixs[0].Agent != "codex" || ixs[0].AnswerDelivery != "queued" || ixs[0].AnswerWaitReason != "native_unavailable" || !ixs[0].CanQueueAnswer {
		t.Fatalf("expected desktop/queue metadata fields deserialized, got %+v", ixs[0])
	}

	// 200 OK -> nil
	if err := c.ResolveInteraction(ctx, "ix_ok", map[string]any{"allow": true}); err != nil {
		t.Fatalf("expected nil on 200 OK, got %v", err)
	}
	// 202 Accepted (JSON or empty body) and 200 status=queued -> ErrInteractionQueued
	for _, id := range []string{"ix_queued_202", "ix_queued_202_empty", "ix_queued_200"} {
		err := c.ResolveInteraction(ctx, id, map[string]any{"answers": map[string]string{"q": "a"}})
		if !errors.Is(err, ErrInteractionQueued) {
			t.Fatalf("id=%s expected ErrInteractionQueued, got %v", id, err)
		}
		if kind, _ := ClassifyError(err); kind != ErrKindConflict {
			t.Fatalf("id=%s expected ErrKindConflict classification, got %q", id, kind)
		}
	}
	// 404 / 410 -> ErrInteractionAlreadyHandled
	for _, id := range []string{"ix_gone_404", "ix_gone_410"} {
		if err := c.ResolveInteraction(ctx, id, map[string]any{"allow": true}); !errors.Is(err, ErrInteractionAlreadyHandled) {
			t.Fatalf("id=%s expected ErrInteractionAlreadyHandled, got %v", id, err)
		}
	}
	// 409 while still pending in ListInteractions -> ErrInteractionConflict (MUST NOT be swallowed!)
	listStatus = http.StatusOK
	listBody = `{"interactions":[{"id":"ix_conflict_live","session_id":"c0de-1","kind":"question"}]}`
	if err := c.ResolveInteraction(ctx, "ix_conflict_live", map[string]any{"answers": map[string]string{"q": "a"}}); !errors.Is(err, ErrInteractionConflict) {
		t.Fatalf("expected ErrInteractionConflict when 409 interaction still pending, got %v", err)
	}
	// 409 when absent from ListInteractions -> ErrInteractionAlreadyHandled
	listStatus = http.StatusOK
	listBody = `{"interactions":[]}`
	if err := c.ResolveInteraction(ctx, "ix_conflict_gone", map[string]any{"answers": map[string]string{"q": "a"}}); !errors.Is(err, ErrInteractionAlreadyHandled) {
		t.Fatalf("expected ErrInteractionAlreadyHandled when 409 interaction already gone, got %v", err)
	}
	// 409 when ListInteractions itself errors -> fail closed with ErrInteractionConflict
	listStatus = http.StatusInternalServerError
	listBody = `{"error":"hub overloaded"}`
	if err := c.ResolveInteraction(ctx, "ix_conflict_list_fail", map[string]any{"answers": map[string]string{"q": "a"}}); !errors.Is(err, ErrInteractionConflict) {
		t.Fatalf("expected fail-closed ErrInteractionConflict when 409 verification fails, got %v", err)
	}
}

func TestListTasksIncompletePages(t *testing.T) {
	for _, tc := range []struct {
		name      string
		body      string
		wantPages int
	}{
		{"no task field", `{}`, 2},
		{"missing ID", `{"tasks":[{"phase":"needs_you"}]}`, 2},
		{"repeated cursor", `{"tasks":[],"next_cursor":"1"}`, 2},
		{"page limit", "", 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pages atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				page := pages.Add(1)
				if page == 1 {
					fmt.Fprint(w, `{"tasks":[{"id":"a","phase":"queued"}],"next_cursor":"1"}`)
				} else if tc.body != "" {
					fmt.Fprint(w, tc.body)
				} else {
					fmt.Fprintf(w, `{"tasks":[],"next_cursor":"%d"}`, page)
				}
			}))
			defer server.Close()
			client, err := NewClient(server.URL, "test")
			if err != nil {
				t.Fatal(err)
			}
			tasks, err := client.ListTasks(t.Context())
			if err == nil || len(tasks) != 1 || tasks[0].ID != "a" || int(pages.Load()) != tc.wantPages {
				t.Fatalf("expected partial results and error after %d pages, got %d rows, %d pages, err=%v", tc.wantPages, len(tasks), pages.Load(), err)
			}
		})
	}
}
