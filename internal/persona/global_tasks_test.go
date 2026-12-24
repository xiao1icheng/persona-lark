// Author: xiaolicheng
package persona

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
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
