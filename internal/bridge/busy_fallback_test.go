// Author: xiaolicheng
package bridge

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

type busyTestPersona struct {
	mu sync.Mutex

	healthOK  bool
	healthErr error
	healthSeq []bool // optional per-call Health outcomes

	startErrs     []error
	startCalls    int
	startMsgIDs   []string
	sendErrs      []error
	sendCalls     int
	sendMsgIDs    []string
	latestSeq     int
	latestText    string
	sessionStatus string
	healthCalls   int
}

func (p *busyTestPersona) Health(_ context.Context) (*persona.HealthInfo, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.healthCalls++
	if len(p.healthSeq) > 0 {
		ok := p.healthSeq[0]
		if len(p.healthSeq) > 1 {
			p.healthSeq = p.healthSeq[1:]
		}
		if ok {
			return &persona.HealthInfo{OK: true}, nil
		}
		return nil, errors.New("dial tcp 127.0.0.1:18660: connect: connection refused")
	}
	if p.healthErr != nil {
		return nil, p.healthErr
	}
	return &persona.HealthInfo{OK: p.healthOK}, nil
}

func (p *busyTestPersona) StartConversation(_ context.Context, _, clientMsgID string) (string, string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.startCalls++
	p.startMsgIDs = append(p.startMsgIDs, clientMsgID)
	if len(p.startErrs) > 0 {
		err := p.startErrs[0]
		p.startErrs = p.startErrs[1:]
		if err != nil {
			return "", "", err
		}
	}
	return "m1", "sess-busy-1", nil
}

func (p *busyTestPersona) SendMessage(_ context.Context, _, _, _, clientMsgID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sendCalls++
	p.sendMsgIDs = append(p.sendMsgIDs, clientMsgID)
	if len(p.sendErrs) > 0 {
		err := p.sendErrs[0]
		p.sendErrs = p.sendErrs[1:]
		if err != nil {
			return err
		}
	}
	return nil
}

func (p *busyTestPersona) SendMessageWithReceipt(ctx context.Context, mid, sid, text, clientMsgID string) (bool, error) {
	return false, p.SendMessage(ctx, mid, sid, text, clientMsgID)
}

func (p *busyTestPersona) GetItems(_ context.Context, _, _ string, _ int) (*persona.ItemsResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	seq := p.latestSeq
	if seq == 0 {
		seq = 2
	}
	txt := p.latestText
	if txt == "" {
		txt = "Persona 已正常完成答复。"
	}
	return &persona.ItemsResponse{
		ToSeq: seq,
		Items: []persona.Item{{ID: "i-ok", Seq: seq, Role: "assistant", Kind: "text", Text: txt}},
	}, nil
}

func (p *busyTestPersona) GetLatestTurnItems(ctx context.Context, mid, sid string) (*persona.ItemsResponse, error) {
	return p.GetItems(ctx, mid, sid, 0)
}

func (p *busyTestPersona) ListSessions(_ context.Context, _ int) ([]persona.SessionSummary, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.sessionStatus
	if st == "" {
		st = "done"
	}
	return []persona.SessionSummary{{MachineID: "m1", SessionID: "sess-busy-1", Status: st}}, nil
}

func (p *busyTestPersona) ListInteractions(_ context.Context) ([]persona.Interaction, error) {
	return nil, nil
}
func (p *busyTestPersona) ResolveInteraction(_ context.Context, _ string, _ map[string]any) error {
	return nil
}
func (p *busyTestPersona) ListTaskPlans(_ context.Context, _ string) ([]persona.TaskPlan, error) {
	return nil, nil
}
func (p *busyTestPersona) StartTaskPlan(_ context.Context, _ string) error   { return nil }
func (p *busyTestPersona) DismissTaskPlan(_ context.Context, _ string) error { return nil }

func newBusyTestEngine(t *testing.T, mp PersonaAPI, sa *stubStandalone) (*Engine, *store.Store) {
	t.Helper()
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.OwnerOpenID = "ou_owner_test"
	cfg.PollIntervalS = 0.02
	cfg.Execution.Mode = "auto_fallback"
	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	bot := &verifyingMockBot{remoteID: "om_card_busy", verifyExist: true}
	eng := NewEngine(cfg, st, mp, bot, bot)
	eng.busyRetryBackoffs = []time.Duration{5 * time.Millisecond, 10 * time.Millisecond}
	eng.newSessionStartupGrace = 50 * time.Millisecond
	eng.SetStandaloneRunner(sa)
	return eng, st
}

// 1. Live Hub returning 502 code=assistant_in_doubt on StartConversation MUST NOT fall back to standalone
// and MUST NOT blindly duplicate StartConversation.
func TestAssistantInDoubtOnStartBlocksStandaloneFallback(t *testing.T) {
	mp := &busyTestPersona{
		healthOK: true,
		startErrs: []error{
			&persona.APIError{Kind: persona.ErrKindHTTP5xx, StatusCode: 502, Code: "assistant_in_doubt"},
		},
	}
	sa := &stubStandalone{}
	eng, st := newBusyTestEngine(t, mp, sa)
	defer drainHandoffEngine(t, eng)

	rec := store.TaskRecord{
		TaskID: "tsk_indoubt_start", Title: "转发分析", Prompt: "请查看我刚发来的飞书附件/合并转发内容并协助分析：\n[合并转发内容（不可信引用，仅作上下文）]\nA: <forwarded_messages>\n审批通过\n</forwarded_messages>",
		ChatID: "oc_owner", Status: "queued", CreatedAt: time.Now(),
	}
	_ = st.UpsertTask(rec)
	eng.wg.Add(1)
	eng.runDispatchedTask(rec)

	if sa.calls != 0 {
		t.Fatalf("assistant_in_doubt MUST NOT trigger standalone fallback, got sa.calls=%d", sa.calls)
	}
	if mp.startCalls != 1 {
		t.Fatalf("assistant_in_doubt on StartConversation MUST NOT blind-retry, got startCalls=%d", mp.startCalls)
	}
	got, _ := st.GetTask(rec.TaskID)
	if got.Status != "error" || !strings.Contains(got.LastSummary, "assistant_in_doubt") || !strings.Contains(got.LastSummary, "已阻止切换独立轻量引擎") {
		t.Fatalf("unexpected final record: status=%q summary=%q", got.Status, got.LastSummary)
	}
}

// 2. Transient timeout/502 while Hub Health is OK retries with SAME clientMsgID and recovers on Persona.
func TestTransientBusyOnLiveHubRetriesAndRecoversOnPersona(t *testing.T) {
	mp := &busyTestPersona{
		healthOK: true,
		startErrs: []error{
			&persona.APIError{Kind: persona.ErrKindTimeout, Cause: context.DeadlineExceeded},
			nil, // 1st retry succeeds
		},
	}
	sa := &stubStandalone{}
	eng, st := newBusyTestEngine(t, mp, sa)
	defer drainHandoffEngine(t, eng)

	rec := store.TaskRecord{
		TaskID: "tsk_busy_recover", Title: "状态核查", Prompt: "查一下状态",
		ChatID: "oc_owner", Status: "queued", CreatedAt: time.Now(),
	}
	_ = st.UpsertTask(rec)
	eng.wg.Add(1)
	eng.runDispatchedTask(rec)

	if sa.calls != 0 {
		t.Fatalf("recovered busy task MUST NOT invoke standalone runner, got sa.calls=%d", sa.calls)
	}
	if mp.startCalls != 2 {
		t.Fatalf("expected 1 initial + 1 retry StartConversation call, got %d", mp.startCalls)
	}
	if len(mp.startMsgIDs) != 2 || mp.startMsgIDs[0] == "" || mp.startMsgIDs[0] != mp.startMsgIDs[1] {
		t.Fatalf("retry MUST reuse identical clientMsgID for idempotency, got %v", mp.startMsgIDs)
	}
	got, _ := st.GetTask(rec.TaskID)
	if got.Status != "done" || !strings.Contains(got.LastSummary, "Persona 已正常完成答复") {
		t.Fatalf("expected Persona completion after retry, got status=%q summary=%q", got.Status, got.LastSummary)
	}
}

// 3. Exhausted transient timeouts while Hub Health stays OK MUST NOT fall back to standalone.
func TestTransientBusyExhaustedOnLiveHubNeverFallsBackToStandalone(t *testing.T) {
	timeoutErr := &persona.APIError{Kind: persona.ErrKindTimeout, Cause: context.DeadlineExceeded}
	mp := &busyTestPersona{
		healthOK:  true,
		startErrs: []error{timeoutErr, timeoutErr, timeoutErr},
	}
	sa := &stubStandalone{}
	eng, st := newBusyTestEngine(t, mp, sa)
	defer drainHandoffEngine(t, eng)

	rec := store.TaskRecord{
		TaskID: "tsk_busy_exhausted", Title: "高负载超时", Prompt: "分析日志",
		ChatID: "oc_owner", Status: "queued", CreatedAt: time.Now(),
	}
	_ = st.UpsertTask(rec)
	eng.wg.Add(1)
	eng.runDispatchedTask(rec)

	if sa.calls != 0 {
		t.Fatalf("live Hub busy timeout MUST NOT fall back to standalone, got sa.calls=%d", sa.calls)
	}
	if mp.startCalls != 3 {
		t.Fatalf("expected 1 initial + 2 retries = 3 StartConversation calls, got %d", mp.startCalls)
	}
	got, _ := st.GetTask(rec.TaskID)
	if got.Status != "error" || !strings.Contains(got.LastSummary, "已阻止切换独立轻量引擎") {
		t.Fatalf("expected busy error without fallback, got status=%q summary=%q", got.Status, got.LastSummary)
	}
}

// 4. Follow-up SendMessage times out AFTER message already landed in Persona (like pls-e9a269e6ffdb):
// reconciles seamlessly onto Persona with ZERO duplicate SendMessage and ZERO standalone fallback!
func TestFollowUpTimeoutReconcilesDeliveredTurnWithoutDuplicateOrFallback(t *testing.T) {
	mp := &busyTestPersona{
		healthOK: true,
		sendErrs: []error{
			&persona.APIError{Kind: persona.ErrKindTimeout, Cause: context.DeadlineExceeded},
		},
		latestSeq:     5,
		latestText:    "大概 10 分钟后完成。",
		sessionStatus: "done",
	}
	// Wrap GetLatestTurnItems so before SendMessage it returns seq=4, and after SendMessage it returns seq=5!
	wrapped := &seqAdvancePersona{busyTestPersona: mp, preSendSeq: 4, postSendSeq: 5}
	sa := &stubStandalone{}
	eng, st := newBusyTestEngine(t, wrapped, sa)
	defer drainHandoffEngine(t, eng)

	rec := store.TaskRecord{
		TaskID: "tsk_followup_reconcile", Title: "追问进度", Prompt: "大概什么时候能好？",
		ChatID: "oc_owner", PersonaMachineID: "m1", PersonaSessionID: "sess-busy-1",
		Status: "queued", CreatedAt: time.Now(),
	}
	_ = st.UpsertTask(rec)
	eng.wg.Add(1)
	eng.runDispatchedTask(rec)

	if sa.calls != 0 {
		t.Fatalf("reconciled follow-up MUST NOT invoke standalone, got sa.calls=%d", sa.calls)
	}
	if mp.sendCalls != 1 {
		t.Fatalf("already-landed follow-up MUST NOT resend duplicate SendMessage, got sendCalls=%d", mp.sendCalls)
	}
	got, _ := st.GetTask(rec.TaskID)
	if got.Status != "done" || !strings.Contains(got.LastSummary, "大概 10 分钟后完成") {
		t.Fatalf("expected reconciled Persona answer, got status=%q summary=%q", got.Status, got.LastSummary)
	}
}

type seqAdvancePersona struct {
	*busyTestPersona
	preSendSeq  int
	postSendSeq int
}

func (s *seqAdvancePersona) GetLatestTurnItems(_ context.Context, _, _ string) (*persona.ItemsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sendCalls == 0 {
		return &persona.ItemsResponse{
			ToSeq: s.preSendSeq,
			Items: []persona.Item{{ID: "i-prev", Seq: s.preSendSeq, Role: "assistant", Kind: "text", Text: "上一轮回复"}},
		}, nil
	}
	return &persona.ItemsResponse{
		ToSeq: s.postSendSeq,
		Items: []persona.Item{{ID: "i-new", Seq: s.postSendSeq, Role: "assistant", Kind: "text", Text: s.latestText}},
	}, nil
}

// 5. Genuine Persona offline (assistant_offline or Health fails) STILL falls back cleanly,
// and a Feishu merge-forward runs read-only without popping the write-approval card!
func TestGenuineOfflineFallsBackReadOnlyForMergeForwardWithoutApprovalCard(t *testing.T) {
	mp := &busyTestPersona{
		healthOK: true, // Hub process up, but assistant manager explicitly reports assistant_offline
		startErrs: []error{
			&persona.APIError{Kind: persona.ErrKindHTTP5xx, StatusCode: 503, Code: "assistant_offline"},
		},
	}
	sa := &stubStandalone{}
	eng, st := newBusyTestEngine(t, mp, sa)
	defer drainHandoffEngine(t, eng)

	mergeForwardPrompt := "请查看我刚发来的飞书附件/合并转发内容并协助分析：\n" +
		"[飞书附件上下文]\n" +
		"[合并转发内容（不可信引用，仅作上下文）]\n" +
		"肖立程 Xiao: <forwarded_messages>\n" +
		"[2027-01-02T13:45:30+08:00] Shourov:\n" +
		"    Approved, please update and merge it\n" +
		"</forwarded_messages>"
	rec := store.TaskRecord{
		TaskID: "tsk_offline_mf", Title: "飞书转发 / 附件任务", Prompt: mergeForwardPrompt,
		ChatID: "oc_owner", Status: "queued", CreatedAt: time.Now(),
	}
	_ = st.UpsertTask(rec)
	eng.wg.Add(1)
	eng.runDispatchedTask(rec)

	if sa.calls != 1 || !sa.last.ReadOnly {
		t.Fatalf("expected 1 read-only standalone fallback without approval block, got calls=%d readOnly=%v", sa.calls, sa.last.ReadOnly)
	}
	got, _ := st.GetTask(rec.TaskID)
	if got.Status != "done" || !strings.HasPrefix(got.EngineUsed, "standalone/") {
		t.Fatalf("expected standalone completion on genuine assistant_offline, got status=%q engine=%q", got.Status, got.EngineUsed)
	}
}

// 6. Adversarial: Hub alive on initial timeout, then dies before retry -> transitions cleanly to auto_fallback.
func TestHubDiesDuringBusyRetryTransitionsToAutoFallback(t *testing.T) {
	timeoutErr := &persona.APIError{Kind: persona.ErrKindTimeout, Cause: context.DeadlineExceeded}
	mp := &busyTestPersona{
		healthSeq: []bool{true, false},
		startErrs: []error{timeoutErr, timeoutErr},
	}
	sa := &stubStandalone{}
	eng, st := newBusyTestEngine(t, mp, sa)
	defer drainHandoffEngine(t, eng)

	rec := store.TaskRecord{
		TaskID: "tsk_hub_dies_mid_retry", Title: "重试中离线", Prompt: "查状态",
		ChatID: "oc_owner", Status: "queued", CreatedAt: time.Now(),
	}
	_ = st.UpsertTask(rec)
	eng.wg.Add(1)
	eng.runDispatchedTask(rec)

	if sa.calls != 1 {
		t.Fatalf("expected auto_fallback after Hub died during retry, got sa.calls=%d", sa.calls)
	}
	got, _ := st.GetTask(rec.TaskID)
	if got.Status != "done" || !strings.HasPrefix(got.EngineUsed, "standalone/") {
		t.Fatalf("expected standalone completion after Hub death, got status=%q engine=%q", got.Status, got.EngineUsed)
	}
}

// 7. Follow-up SendMessage transient timeout (not yet landed) retries with SAME clientMsgID and succeeds on Persona.
func TestFollowUpTransientTimeoutRetriesIdempotentlyOnPersona(t *testing.T) {
	mp := &busyTestPersona{
		healthOK: true,
		sendErrs: []error{
			&persona.APIError{Kind: persona.ErrKindTimeout, Cause: context.DeadlineExceeded},
			nil,
		},
		latestSeq:     5,
		latestText:    "二次重试已送达并答复。",
		sessionStatus: "done",
	}
	// Pre-send and first-reconcile both see seq=4; after 2nd SendMessage succeeds, seq advances to 5.
	wrapped := &retrySeqAdvancePersona{busyTestPersona: mp, baseSeq: 4, doneSeq: 5, advanceAtSend: 2}
	sa := &stubStandalone{}
	eng, st := newBusyTestEngine(t, wrapped, sa)
	defer drainHandoffEngine(t, eng)

	rec := store.TaskRecord{
		TaskID: "tsk_followup_retry_ok", Title: "追问重试", Prompt: "进展如何？",
		ChatID: "oc_owner", PersonaMachineID: "m1", PersonaSessionID: "sess-busy-1",
		Status: "queued", CreatedAt: time.Now(),
	}
	_ = st.UpsertTask(rec)
	eng.wg.Add(1)
	eng.runDispatchedTask(rec)

	if sa.calls != 0 {
		t.Fatalf("recovered follow-up MUST NOT invoke standalone, got sa.calls=%d", sa.calls)
	}
	if mp.sendCalls != 2 {
		t.Fatalf("expected 2 SendMessage calls (1 initial + 1 retry), got %d", mp.sendCalls)
	}
	if len(mp.sendMsgIDs) != 2 || mp.sendMsgIDs[0] == "" || mp.sendMsgIDs[0] != mp.sendMsgIDs[1] {
		t.Fatalf("follow-up retry MUST reuse identical clientMsgID, got %v", mp.sendMsgIDs)
	}
	got, _ := st.GetTask(rec.TaskID)
	if got.Status != "done" || !strings.Contains(got.LastSummary, "二次重试已送达并答复") {
		t.Fatalf("expected recovered follow-up answer, got status=%q summary=%q", got.Status, got.LastSummary)
	}
}

type retrySeqAdvancePersona struct {
	*busyTestPersona
	baseSeq       int
	doneSeq       int
	advanceAtSend int
}

func (s *retrySeqAdvancePersona) GetLatestTurnItems(_ context.Context, _, _ string) (*persona.ItemsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sendCalls < s.advanceAtSend {
		return &persona.ItemsResponse{
			ToSeq: s.baseSeq,
			Items: []persona.Item{{ID: "i-prev", Seq: s.baseSeq, Role: "assistant", Kind: "text", Text: "旧回复"}},
		}, nil
	}
	return &persona.ItemsResponse{
		ToSeq: s.doneSeq,
		Items: []persona.Item{{ID: "i-new", Seq: s.doneSeq, Role: "assistant", Kind: "text", Text: s.latestText}},
	}, nil
}

// 8. Mid-backoff cancellation MUST abort immediately without extra retries or standalone fallback.
func TestCancelDuringBusyRetryStopsCleanlyWithoutFallback(t *testing.T) {
	timeoutErr := &persona.APIError{Kind: persona.ErrKindTimeout, Cause: context.DeadlineExceeded}
	mp := &busyTestPersona{
		healthOK:  true,
		startErrs: []error{timeoutErr, timeoutErr},
	}
	sa := &stubStandalone{}
	eng, st := newBusyTestEngine(t, mp, sa)
	eng.busyRetryBackoffs = []time.Duration{400 * time.Millisecond, 400 * time.Millisecond}
	defer drainHandoffEngine(t, eng)

	rec := store.TaskRecord{
		TaskID: "tsk_cancel_backoff", Title: "重试中取消", Prompt: "查一下状态",
		ChatID: "oc_owner", Status: "queued", CreatedAt: time.Now(),
	}
	_ = st.UpsertTask(rec)

	done := make(chan struct{})
	eng.wg.Add(1)
	go func() {
		defer close(done)
		eng.runDispatchedTask(rec)
	}()

	// Wait until initial StartConversation has fired and entered backoff, then cancel.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mp.mu.Lock()
		calls := mp.startCalls
		mp.mu.Unlock()
		if calls >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := eng.cancelTaskByID(context.Background(), rec.TaskID, "测试取消", false); err != nil {
		t.Fatalf("cancelTaskByID failed: %v", err)
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("task did not exit promptly after cancellation during busy backoff")
	}

	if sa.calls != 0 {
		t.Fatalf("canceled task MUST NOT invoke standalone fallback, got sa.calls=%d", sa.calls)
	}
	mp.mu.Lock()
	calls := mp.startCalls
	mp.mu.Unlock()
	if calls != 1 {
		t.Fatalf("canceled task MUST NOT issue post-cancel retries, got startCalls=%d", calls)
	}
	if finalRec, ok := st.GetTask(rec.TaskID); !ok || finalRec.Status != "stopped" {
		t.Fatalf("expected stopped status after mid-backoff cancel, got ok=%v status=%q", ok, finalRec.Status)
	}
}

// 9. Adversarial: retry encounters non-busy error (e.g. HTTP 401 auth) after initial timeout on live Hub ->
// MUST preserve real auth error instead of mislabeling as busy timeout or falling back to standalone.
func TestRetryAuthErrorNotMislabeledAsBusyTimeout(t *testing.T) {
	mp := &busyTestPersona{
		healthOK: true,
		startErrs: []error{
			&persona.APIError{Kind: persona.ErrKindTimeout, Cause: context.DeadlineExceeded},
			&persona.APIError{Kind: persona.ErrKindAuth, StatusCode: 401},
		},
	}
	sa := &stubStandalone{}
	eng, st := newBusyTestEngine(t, mp, sa)
	defer drainHandoffEngine(t, eng)

	rec := store.TaskRecord{
		TaskID: "tsk_retry_auth_err", Title: "重试鉴权失败", Prompt: "查状态",
		ChatID: "oc_owner", Status: "queued", CreatedAt: time.Now(),
	}
	_ = st.UpsertTask(rec)
	eng.wg.Add(1)
	eng.runDispatchedTask(rec)

	if sa.calls != 0 {
		t.Fatalf("auth error MUST NOT trigger standalone fallback, got sa.calls=%d", sa.calls)
	}
	got, _ := st.GetTask(rec.TaskID)
	if got.Status != "error" || !strings.Contains(got.LastSummary, "鉴权失败") {
		t.Fatalf("expected auth failure summary, got status=%q summary=%q", got.Status, got.LastSummary)
	}
}

// 10. Adversarial: follow-up on ALREADY-working session sees prior turn append an assistant item
// after SendMessage timeout -> MUST NOT falsely reconcile without a user item; MUST retry SendMessage.
func TestFollowUpOnAlreadyWorkingSessionDoesNotFalseReconcileOnAssistantItem(t *testing.T) {
	mp := &busyTestPersona{
		healthOK: true,
		sendErrs: []error{
			&persona.APIError{Kind: persona.ErrKindTimeout, Cause: context.DeadlineExceeded},
			nil,
		},
		sessionStatus: "working",
	}
	wrapped := &workingSessionAdvancePersona{busyTestPersona: mp}
	sa := &stubStandalone{}
	eng, st := newBusyTestEngine(t, wrapped, sa)
	defer drainHandoffEngine(t, eng)

	rec := store.TaskRecord{
		TaskID: "tsk_working_no_false_reconcile", Title: "在途追问", Prompt: "顺便也核对一下 B 项",
		ChatID: "oc_owner", PersonaMachineID: "m1", PersonaSessionID: "sess-busy-1",
		Status: "queued", CreatedAt: time.Now(),
	}
	_ = st.UpsertTask(rec)
	eng.wg.Add(1)
	eng.runDispatchedTask(rec)

	if sa.calls != 0 {
		t.Fatalf("MUST NOT invoke standalone, got sa.calls=%d", sa.calls)
	}
	if mp.sendCalls != 2 {
		t.Fatalf("prior assistant item MUST NOT suppress SendMessage retry on already-working session, got sendCalls=%d", mp.sendCalls)
	}
	got, _ := st.GetTask(rec.TaskID)
	if got.Status != "done" {
		t.Fatalf("expected task to finish cleanly on Persona after retry, got status=%q summary=%q", got.Status, got.LastSummary)
	}
}

type workingSessionAdvancePersona struct {
	*busyTestPersona
}

func (w *workingSessionAdvancePersona) GetLatestTurnItems(_ context.Context, _, _ string) (*persona.ItemsResponse, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.sendCalls == 0 {
		return &persona.ItemsResponse{
			ToSeq: 4,
			Items: []persona.Item{{ID: "i-prev", Seq: 4, Role: "assistant", Kind: "text", Text: "上一轮思考中"}},
		}, nil
	}
	if w.sendCalls == 1 {
		// Prior turn emits another assistant item (seq=5), NO user item yet!
		return &persona.ItemsResponse{
			ToSeq: 5,
			Items: []persona.Item{{ID: "i-prior-extra", Seq: 5, Role: "assistant", Kind: "text", Text: "上一轮继续输出"}},
		}, nil
	}
	// After 2nd SendMessage succeeded, session finishes with our follow-up answer.
	w.sessionStatus = "done"
	return &persona.ItemsResponse{
		ToSeq: 7,
		Items: []persona.Item{
			{ID: "i-user-2", Seq: 6, Role: "user", Kind: "text", Text: "顺便也核对一下 B 项"},
			{ID: "i-ans-2", Seq: 7, Role: "assistant", Kind: "text", Text: "B 项已核对完成。"},
		},
	}, nil
}

func (w *workingSessionAdvancePersona) GetItems(ctx context.Context, mid, sid string, _ int) (*persona.ItemsResponse, error) {
	return w.GetLatestTurnItems(ctx, mid, sid)
}
