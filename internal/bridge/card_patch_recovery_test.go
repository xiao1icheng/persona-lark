// Author: xiaolicheng
package bridge

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

type scriptedPatchBot struct {
	monitorFakeBot
	patchMu    sync.Mutex
	patchCalls int
	patchFn    func(call int, msgID string, card map[string]any) error
}

func (b *scriptedPatchBot) PatchCard(ctx context.Context, msgID string, card map[string]any) error {
	b.patchMu.Lock()
	b.patchCalls++
	call := b.patchCalls
	fn := b.patchFn
	b.patchMu.Unlock()
	if fn != nil {
		if err := fn(call, msgID, card); err != nil {
			return err
		}
	}
	return b.monitorFakeBot.PatchCard(ctx, msgID, card)
}

func (b *scriptedPatchBot) PatchCallCount() int {
	b.patchMu.Lock()
	defer b.patchMu.Unlock()
	return b.patchCalls
}

func newScriptedPatchTestEngine(t *testing.T, bot *scriptedPatchBot, p PersonaAPI) (*Engine, *store.Store) {
	t.Helper()
	eng, st, _ := newMonitorTestEngine(t, &bot.monitorFakeBot, p)
	eng.commandBot = NewGuardedMessenger(bot, st, eng.LeaderEpoch)
	eng.digestBot = eng.commandBot
	return eng, st
}

func newTwoQuestionTestInteraction(id string) persona.Interaction {
	return persona.Interaction{
		ID:           id,
		SessionID:    "agy-test-form-session",
		SessionTitle: "停用 3 名离职员工 Lark 账号",
		Kind:         "question",
		Questions: []map[string]any{
			{
				"question": "是否需要补发英文确认？",
				"options": []any{
					map[string]any{"label": "A · 发送补发草稿"},
					map[string]any{"label": "B · 不补发"},
				},
			},
			{
				"question": "是否登记入飞书台账？",
				"options": []any{
					map[string]any{"label": "A · 不入台账"},
					map[string]any{"label": "B · 记 1 条运维工单"},
				},
			},
		},
	}
}

// TestAnswerFormPatchFailureRecoversOnRepeatClickWithoutDoubleWriteback reproduces the
// exact production incident where Persona writeback succeeded, PatchCard transiently failed,
// and subsequent clicks inside the 2-minute recentlyResolved window previously returned nil silently.
func TestAnswerFormPatchFailureRecoversOnRepeatClickWithoutDoubleWriteback(t *testing.T) {
	bot := &scriptedPatchBot{
		monitorFakeBot: monitorFakeBot{
			sentCh:    make(chan fakeCardEvent, 8),
			patchedCh: make(chan fakeCardEvent, 8),
		},
	}
	var failPatches atomic.Bool
	failPatches.Store(true)
	bot.patchFn = func(call int, msgID string, card map[string]any) error {
		if failPatches.Load() {
			return errors.New("lark-cli failed: Post EOF")
		}
		return nil
	}

	p := newGlobalApprovalPersona()
	p.interactions = []persona.Interaction{newTwoQuestionTestInteraction("ix_form_patch_fail_1")}
	var resolveCalls atomic.Int32
	p.resolveIxHook = func(ixID string) {
		resolveCalls.Add(1)
	}

	eng, st := newScriptedPatchTestEngine(t, bot, p)
	eng.patchRetryDelay = time.Millisecond
	t0 := time.Date(2026, 12, 29, 12, 46, 27, 0, time.Local)
	eng.nowFn = func() time.Time { return t0 }

	if sent := eng.RunMonitorTick(t.Context(), t0); sent != 1 {
		t.Fatalf("expected 1 form card sent, got %d", sent)
	}
	sentEv := waitCardEvent(t, bot.sentCh, 500*time.Millisecond, "initial 2-question form card")

	// Click #1: Persona writeback succeeds, but initial PatchCard + immediate retry both fail.
	t1 := t0.Add(83 * time.Second)
	eng.nowFn = func() time.Time { return t1 }
	err := eng.HandleCardAction(t.Context(), CardAction{
		EventID:      "ev_submit_1",
		SenderOpenID: "ou_owner",
		ChatID:       "oc_owner",
		MessageID:    sentEv.msgID,
		Kind:         "answer_form",
		QuestionID:   "ix_form_patch_fail_1",
		FormValues:   map[string]any{"q_0": "0", "q_1": "1"},
	})
	if err != nil {
		t.Fatalf("first submit should succeed on Persona writeback despite PatchCard error, got %v", err)
	}
	if got := resolveCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 Persona ResolveInteraction call, got %d", got)
	}
	if got := bot.PatchCallCount(); got != 2 {
		t.Fatalf("expected initial PatchCard + 1 immediate retry = 2 calls, got %d", got)
	}
	eng.mu.Lock()
	_, queued := eng.pendingResolvedPatches["ix_form_patch_fail_1"]
	eng.mu.Unlock()
	if !queued {
		t.Fatal("expected failed terminal PatchCard to be queued in pendingResolvedPatches")
	}

	// Restore Lark PatchCard availability.
	failPatches.Store(false)

	// Click #2 within the 2-minute recentlyResolved window: MUST recover the real answered card
	// WITHOUT calling ResolveInteraction again!
	t2 := t1.Add(15 * time.Second)
	eng.nowFn = func() time.Time { return t2 }
	err = eng.HandleCardAction(t.Context(), CardAction{
		EventID:      "ev_submit_2",
		SenderOpenID: "ou_owner",
		ChatID:       "oc_owner",
		MessageID:    sentEv.msgID,
		Kind:         "answer_form",
		QuestionID:   "ix_form_patch_fail_1",
		FormValues:   map[string]any{"q_0": "0", "q_1": "1"},
	})
	if err != nil {
		t.Fatalf("second submit recovery failed: %v", err)
	}
	if got := resolveCalls.Load(); got != 1 {
		t.Fatalf("repeat click MUST NOT call ResolveInteraction a second time, got %d", got)
	}
	recoveredEv := waitCardEvent(t, bot.patchedCh, 500*time.Millisecond, "recovered answered card")
	recoveredRaw := marshalBridgeCardUnescaped(t, recoveredEv.card)
	if !strings.Contains(recoveredRaw, "发送补发草稿") || !strings.Contains(recoveredRaw, "记 1 条运维工单") {
		t.Fatalf("recovered card should preserve user's selected choices rather than generic external notice, got:\n%s", recoveredRaw)
	}
	if strings.Contains(recoveredRaw, "已在其他端处理") {
		t.Fatalf("recovered card must not falsely claim handled on another client:\n%s", recoveredRaw)
	}

	// Queue must now be cleared, and audit must record both pending & recovered events.
	eng.mu.Lock()
	_, stillQueued := eng.pendingResolvedPatches["ix_form_patch_fail_1"]
	eng.mu.Unlock()
	if stillQueued {
		t.Fatal("expected pendingResolvedPatches entry removed after recovery")
	}
	audits := st.ListAudit(20)
	sawPending, sawRecovered := false, false
	for _, a := range audits {
		if a.Kind == "card_patch_retry_pending" {
			sawPending = true
		}
		if a.Kind == "card_patch_recovered" {
			sawRecovered = true
		}
	}
	if !sawPending || !sawRecovered {
		t.Fatalf("expected card_patch_retry_pending & card_patch_recovered audits, got %+v", audits)
	}

	// Click #3 after successful recovery inside recentlyResolved window: MUST stay silent (zero double-patch).
	patchesBefore := bot.PatchCallCount()
	err = eng.HandleCardAction(t.Context(), CardAction{
		EventID:      "ev_submit_3",
		SenderOpenID: "ou_owner",
		ChatID:       "oc_owner",
		MessageID:    sentEv.msgID,
		Kind:         "answer_form",
		QuestionID:   "ix_form_patch_fail_1",
		FormValues:   map[string]any{"q_0": "0", "q_1": "1"},
	})
	if err != nil {
		t.Fatalf("third click should return nil, got %v", err)
	}
	if got := bot.PatchCallCount(); got != patchesBefore {
		t.Fatalf("already-patched card must NOT double-patch on click #3: before=%d after=%d", patchesBefore, got)
	}
}

func TestBackgroundMonitorTickDrainsPendingResolvedCardPatch(t *testing.T) {
	bot := &scriptedPatchBot{
		monitorFakeBot: monitorFakeBot{
			sentCh:    make(chan fakeCardEvent, 8),
			patchedCh: make(chan fakeCardEvent, 8),
		},
	}
	var failPatches atomic.Bool
	failPatches.Store(true)
	bot.patchFn = func(call int, msgID string, card map[string]any) error {
		if failPatches.Load() {
			return errors.New("temporary network timeout")
		}
		return nil
	}

	p := newGlobalApprovalPersona()
	p.interactions = []persona.Interaction{newTwoQuestionTestInteraction("ix_bg_patch_recover_1")}
	eng, _ := newScriptedPatchTestEngine(t, bot, p)
	eng.patchRetryDelay = time.Millisecond
	t0 := time.Date(2026, 12, 29, 12, 50, 0, 0, time.Local)
	eng.nowFn = func() time.Time { return t0 }

	if sent := eng.RunMonitorTick(t.Context(), t0); sent != 1 {
		t.Fatalf("expected 1 form card sent, got %d", sent)
	}
	sentEv := waitCardEvent(t, bot.sentCh, 500*time.Millisecond, "form card")

	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID:      "ev_bg_1",
		SenderOpenID: "ou_owner",
		ChatID:       "oc_owner",
		MessageID:    sentEv.msgID,
		Kind:         "answer_form",
		QuestionID:   "ix_bg_patch_recover_1",
		FormValues:   map[string]any{"q_0": "1", "q_1": "0"},
	}); err != nil {
		t.Fatalf("HandleCardAction failed: %v", err)
	}

	// Network recovers, user does NOT click again; next background sync tick automatically patches the card!
	failPatches.Store(false)
	eng.RunMonitorTick(t.Context(), t0.Add(10*time.Second))

	ev := waitCardEvent(t, bot.patchedCh, 500*time.Millisecond, "background recovered answered card")
	raw := marshalBridgeCardUnescaped(t, ev.card)
	if !strings.Contains(raw, "不补发") || !strings.Contains(raw, "不入台账") {
		t.Fatalf("expected background recovery to patch exact answered selections, got:\n%s", raw)
	}
	eng.mu.Lock()
	rem := len(eng.pendingResolvedPatches)
	eng.mu.Unlock()
	if rem != 0 {
		t.Fatalf("expected pendingResolvedPatches drained, remaining=%d", rem)
	}
}

func TestImmediateRetryHealsSingleTransientPatchFailureAndConcurrentClicksNoDoublePatch(t *testing.T) {
	// Part A: single transient failure heals immediately on 2nd attempt without queuing.
	botA := &scriptedPatchBot{
		monitorFakeBot: monitorFakeBot{
			sentCh:    make(chan fakeCardEvent, 8),
			patchedCh: make(chan fakeCardEvent, 8),
		},
	}
	botA.patchFn = func(call int, msgID string, card map[string]any) error {
		if call == 1 {
			return errors.New("transient EOF")
		}
		return nil
	}
	pA := newGlobalApprovalPersona()
	pA.interactions = []persona.Interaction{newTwoQuestionTestInteraction("ix_heal_once")}
	engA, _ := newScriptedPatchTestEngine(t, botA, pA)
	engA.patchRetryDelay = time.Millisecond
	t0 := time.Date(2026, 12, 29, 12, 55, 0, 0, time.Local)
	engA.nowFn = func() time.Time { return t0 }

	_ = engA.RunMonitorTick(t.Context(), t0)
	sentEvA := waitCardEvent(t, botA.sentCh, 500*time.Millisecond, "form card A")
	if err := engA.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_a1", SenderOpenID: "ou_owner", ChatID: "oc_owner",
		MessageID: sentEvA.msgID, Kind: "answer_form", QuestionID: "ix_heal_once",
		FormValues: map[string]any{"q_0": "0", "q_1": "0"},
	}); err != nil {
		t.Fatal(err)
	}
	_ = waitCardEvent(t, botA.patchedCh, 500*time.Millisecond, "healed card A")
	engA.mu.Lock()
	remA := len(engA.pendingResolvedPatches)
	engA.mu.Unlock()
	if remA != 0 || botA.PatchCallCount() != 2 {
		t.Fatalf("expected 1 retry heal with empty pending queue, rem=%d calls=%d", remA, botA.PatchCallCount())
	}

	// Part B (adversarial concurrency): while recovery PatchCard is in-flight, 5 concurrent clicks + background poll
	// must execute PatchCard strictly ONCE under -race.
	patchStarted := make(chan struct{})
	releasePatch := make(chan struct{})
	var startOnce sync.Once
	botB := &scriptedPatchBot{
		monitorFakeBot: monitorFakeBot{patchedCh: make(chan fakeCardEvent, 8)},
	}
	botB.patchFn = func(call int, msgID string, card map[string]any) error {
		startOnce.Do(func() { close(patchStarted) })
		<-releasePatch
		return nil
	}
	engB, _ := newScriptedPatchTestEngine(t, botB, newGlobalApprovalPersona())
	engB.nowFn = func() time.Time { return t0 }
	engB.recordPendingResolvedPatch(t.Context(), "sa-conc-1", "om_sa_1", map[string]any{"title": "已确认"}, t0)

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_ = engB.HandleCardAction(t.Context(), CardAction{
				EventID:      "",
				SenderOpenID: "ou_owner",
				ChatID:       "oc_owner",
				MessageID:    "om_sa_1",
				Kind:         "answer",
				QuestionID:   "sa-conc-1",
				Label:        "只读",
			})
		}(i)
	}
	<-patchStarted
	// Also trigger background drainer while click recovery is in-flight.
	engB.retryAllPendingResolvedPatches(t.Context(), t0)
	close(releasePatch)
	wg.Wait()

	if got := botB.PatchCallCount(); got != 1 {
		t.Fatalf("concurrent clicks + background retry must patch strictly once, got %d", got)
	}
}
