// Author: xiaolicheng
package bridge

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/lark"
	"github.com/xiao1icheng/persona-lark-studio/internal/persona"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

type trackingPersona struct {
	mu              sync.Mutex
	startDelay      time.Duration
	workDelay       time.Duration
	startCalls      []string
	sendCalls       []struct{ sessionID, text string }
	sessionStatus   map[string]string
	sessionReply    map[string]string
	sessionSeq      int
	interactions    []persona.Interaction
	resolvedIx      map[string]bool
}

func newTrackingPersona() *trackingPersona {
	return &trackingPersona{
		sessionStatus: map[string]string{},
		sessionReply:  map[string]string{},
		resolvedIx:    map[string]bool{},
	}
}

func (p *trackingPersona) StartConversation(ctx context.Context, prompt, _ string) (string, string, error) {
	if p.startDelay > 0 {
		select {
		case <-time.After(p.startDelay):
		case <-ctx.Done():
			return "", "", ctx.Err()
		}
	}
	p.mu.Lock()
	p.sessionSeq++
	sid := fmt.Sprintf("sess_%d", p.sessionSeq)
	p.startCalls = append(p.startCalls, prompt)
	p.sessionStatus[sid] = "working"
	p.sessionReply[sid] = "已完成:" + sid
	delay := p.workDelay
	hasIx := false
	for _, ix := range p.interactions {
		if ix.SessionID == sid && !p.resolvedIx[ix.ID] {
			hasIx = true
			break
		}
	}
	p.mu.Unlock()

	if !hasIx {
		go func() {
			if delay > 0 {
				time.Sleep(delay)
			}
			p.mu.Lock()
			p.sessionStatus[sid] = "done"
			p.mu.Unlock()
		}()
	}
	return "mac-1", sid, nil
}

func (p *trackingPersona) SendMessage(_ context.Context, _, sessionID, text, _ string) error {
	p.mu.Lock()
	p.sendCalls = append(p.sendCalls, struct{ sessionID, text string }{sessionID: sessionID, text: text})
	p.sessionStatus[sessionID] = "working"
	p.sessionReply[sessionID] = "续聊完成:" + sessionID
	delay := p.workDelay
	p.mu.Unlock()

	go func() {
		if delay > 0 {
			time.Sleep(delay)
		}
		p.mu.Lock()
		p.sessionStatus[sessionID] = "done"
		p.mu.Unlock()
	}()
	return nil
}

func (p *trackingPersona) GetItems(_ context.Context, _, sessionID string, _ int) (*persona.ItemsResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sessionStatus[sessionID] != "done" {
		return &persona.ItemsResponse{ToSeq: 1}, nil
	}
	return &persona.ItemsResponse{
		ToSeq: 2,
		Items: []persona.Item{{ID: "ans_" + sessionID, Seq: 2, Role: "assistant", Kind: "text", Text: p.sessionReply[sessionID]}},
	}, nil
}

func (p *trackingPersona) GetLatestTurnItems(ctx context.Context, mid, sid string) (*persona.ItemsResponse, error) {
	return p.GetItems(ctx, mid, sid, 0)
}

func (p *trackingPersona) ListSessions(_ context.Context, _ int) ([]persona.SessionSummary, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]persona.SessionSummary, 0, len(p.sessionStatus))
	for sid, st := range p.sessionStatus {
		out = append(out, persona.SessionSummary{MachineID: "mac-1", SessionID: sid, Status: st})
	}
	return out, nil
}

func (p *trackingPersona) ListInteractions(_ context.Context) ([]persona.Interaction, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []persona.Interaction
	for _, ix := range p.interactions {
		if !p.resolvedIx[ix.ID] {
			out = append(out, ix)
		}
	}
	return out, nil
}

func (p *trackingPersona) ResolveInteraction(_ context.Context, ixID string, _ map[string]any) error {
	p.mu.Lock()
	p.resolvedIx[ixID] = true
	for _, ix := range p.interactions {
		if ix.ID == ixID {
			p.sessionStatus[ix.SessionID] = "done"
		}
	}
	p.mu.Unlock()
	return nil
}

func (p *trackingPersona) ListTaskPlans(_ context.Context, _ string) ([]persona.TaskPlan, error) {
	return nil, nil
}
func (p *trackingPersona) StartTaskPlan(_ context.Context, _ string) error   { return nil }
func (p *trackingPersona) DismissTaskPlan(_ context.Context, _ string) error { return nil }

type coalesceFakeBot struct {
	mu             sync.Mutex
	replyDelay     time.Duration
	failFirstReply bool
	replyCalls     int
	replyTargets   []string
	sendCardCalls  int
	patchTargets   []string
	reactions      []string
	dlMsgIDs       []string
	expandCalls    int
	historyMsgs    []map[string]any
}

func (b *coalesceFakeBot) SendCard(_ context.Context, _ string, _ map[string]any) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sendCardCalls++
	return fmt.Sprintf("om_sent_card_%d", b.sendCardCalls), nil
}

func (b *coalesceFakeBot) ReplyCard(_ context.Context, targetID string, _ map[string]any, _ bool) (string, error) {
	if b.replyDelay > 0 {
		time.Sleep(b.replyDelay)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.replyCalls++
	b.replyTargets = append(b.replyTargets, targetID)
	if b.failFirstReply && b.replyCalls == 1 {
		return "", fmt.Errorf("transient 429")
	}
	return fmt.Sprintf("om_reply_card_%d", b.replyCalls), nil
}

func (b *coalesceFakeBot) SendText(_ context.Context, _, _ string) (string, error) {
	return "om_txt", nil
}

func (b *coalesceFakeBot) PatchCard(_ context.Context, msgID string, _ map[string]any) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.patchTargets = append(b.patchTargets, msgID)
	return nil
}

func (b *coalesceFakeBot) AddReaction(_ context.Context, msgID, _ string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reactions = append(b.reactions, msgID)
	return nil
}

func (b *coalesceFakeBot) DownloadMessageResource(_ context.Context, _, msgID, fileKey, _, destDir string) (string, error) {
	b.mu.Lock()
	b.dlMsgIDs = append(b.dlMsgIDs, msgID)
	b.mu.Unlock()
	return filepath.Join(destDir, fileKey+".png"), nil
}

func (b *coalesceFakeBot) ExpandMessage(_ context.Context, _, _ string) (string, error) {
	b.mu.Lock()
	b.expandCalls++
	b.mu.Unlock()
	return "EXPANDED_QUOTE_TEXT", nil
}

func (b *coalesceFakeBot) ListChatMessages(_ context.Context, _ string, _ time.Time) ([]map[string]any, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]map[string]any(nil), b.historyMsgs...), nil
}

func newCoalesceTestSetup(t *testing.T, p *trackingPersona, bot *coalesceFakeBot) (*Engine, *store.Store, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	wsOp := filepath.Join(dir, "op")
	wsOdoo := filepath.Join(dir, "odoo")
	_ = os.MkdirAll(wsOp, 0o755)
	_ = os.MkdirAll(wsOdoo, 0o755)

	cfg := config.Default(dir)
	cfg.OwnerOpenID = "ou_owner"
	cfg.OwnerChatID = "oc_p2p"
	cfg.DefaultCWD = dir
	cfg.Workspaces = map[string]string{
		"op":   wsOp,
		"odoo": wsOdoo,
	}
	cfg.PollIntervalS = 0.02
	cfg.DrainTimeoutS = 10
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(cfg, st, p, bot, bot)
	t.Cleanup(func() { _ = eng.Drain(3 * time.Second) })
	return eng, st, cfg
}

// TestCoalescerForwardWithCommentMergesIntoSingleTurn reproduces the real 13:49 incident:
// owner forwards a colleague's message and immediately attaches a quoted "<p>国强发消息来了</p>" comment.
func TestCoalescerForwardWithCommentMergesIntoSingleTurn(t *testing.T) {
	fp := newTrackingPersona()
	fp.workDelay = 30 * time.Millisecond
	bot := &coalesceFakeBot{}
	eng, st, _ := newCoalesceTestSetup(t, fp, bot)

	var dispatchedID string
	var dispatchedMu sync.Mutex
	coalescer := NewInboundCoalescer(eng, 120*time.Millisecond, func(tid string, _ []InboundMessage, _ error) {
		dispatchedMu.Lock()
		dispatchedID = tid
		dispatchedMu.Unlock()
	})
	eng.SetPendingInboundChecker(coalescer.IsPending)

	_, buffered1, err1 := coalescer.Submit(context.Background(), InboundMessage{
		EventID: "ev_1", MessageID: "om_fwd_1", ChatID: "oc_p2p", ChatType: "p2p",
		MsgType: "post", SenderOpenID: "ou_owner",
		Text: "立程，OP 测试环境这边已经就绪了！请按顺序触发 2026-11 v2 和 2026-09 v1。",
	})
	if err1 != nil || !buffered1 {
		t.Fatalf("expected msg1 buffered, got buffered=%v err=%v", buffered1, err1)
	}
	time.Sleep(35 * time.Millisecond)

	_, buffered2, err2 := coalescer.Submit(context.Background(), InboundMessage{
		EventID: "ev_2", MessageID: "om_cmt_2", RootMessageID: "om_fwd_1", ReplyToMessageID: "om_fwd_1",
		ChatID: "oc_p2p", ChatType: "p2p", MsgType: "text", SenderOpenID: "ou_owner",
		Text: "<p>国强发消息来了</p>",
	})
	if err2 != nil || !buffered2 {
		t.Fatalf("expected msg2 buffered, got buffered=%v err=%v", buffered2, err2)
	}

	waitUntil(t, 3*time.Second, func() bool {
		dispatchedMu.Lock()
		tid := dispatchedID
		dispatchedMu.Unlock()
		if tid == "" {
			return false
		}
		rec, ok := st.GetTask(tid)
		return ok && rec.Status == "done"
	}, "expected merged task to finish")

	tasks := st.ListTasks(10)
	if len(tasks) != 1 {
		t.Fatalf("expected exactly 1 merged task, got %d: %+v", len(tasks), tasks)
	}
	rec := tasks[0]
	if rec.Title != "国强发消息来了" {
		t.Fatalf("expected clean follow-up comment as title without <p>, got %q", rec.Title)
	}
	if rec.RootMessageID != "om_fwd_1" {
		t.Fatalf("expected root_message_id=om_fwd_1, got %q", rec.RootMessageID)
	}
	if rec.ProgressCardID == "" {
		t.Fatalf("expected non-empty ProgressCardID")
	}

	fp.mu.Lock()
	starts := append([]string(nil), fp.startCalls...)
	sends := len(fp.sendCalls)
	fp.mu.Unlock()
	if len(starts) != 1 || sends != 0 {
		t.Fatalf("expected exactly 1 StartConversation and 0 SendMessage, got starts=%d sends=%d", len(starts), sends)
	}
	prompt := starts[0]
	idxComment := strings.Index(prompt, "国强发消息来了")
	idxForward := strings.Index(prompt, "OP 测试环境这边已经就绪了")
	if idxComment < 0 || idxForward < 0 || idxComment > idxForward {
		t.Fatalf("expected owner comment before forwarded payload in single prompt, got:\n%s", prompt)
	}
	if strings.Contains(prompt, "<p>") {
		t.Fatalf("prompt must not contain raw <p> tags: %q", prompt)
	}

	bot.mu.Lock()
	expandCalls := bot.expandCalls
	bot.mu.Unlock()
	if expandCalls != 0 {
		t.Fatalf("in-batch quoted message must not trigger redundant ExpandMessage, got %d", expandCalls)
	}
}

// TestCoalescerTopLevelP2PBurstAndPerMessageMedia verifies that two consecutive top-level P2P
// messages (screenshot + instruction without clicking Reply) merge into 1 turn and download
// each attachment using its own owning MessageID.
func TestCoalescerTopLevelP2PBurstAndPerMessageMedia(t *testing.T) {
	fp := newTrackingPersona()
	fp.workDelay = 20 * time.Millisecond
	bot := &coalesceFakeBot{}
	eng, st, _ := newCoalesceTestSetup(t, fp, bot)

	coalescer := NewInboundCoalescer(eng, 100*time.Millisecond, nil)
	_, _, err := coalescer.Submit(context.Background(), InboundMessage{
		EventID: "ev_img_1", MessageID: "om_img_owner_1", ChatID: "oc_p2p", ChatType: "p2p",
		MsgType: "image", SenderOpenID: "ou_owner", Text: "[图片]",
		Media: []lark.MediaRef{{Kind: "image", Key: "img_v3_screen_001"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(25 * time.Millisecond)
	_, _, err = coalescer.Submit(context.Background(), InboundMessage{
		EventID: "ev_txt_2", MessageID: "om_txt_owner_2", ChatID: "oc_p2p", ChatType: "p2p",
		MsgType: "text", SenderOpenID: "ou_owner", Text: "这是国强发来的报错截图，帮我看下",
	})
	if err != nil {
		t.Fatal(err)
	}

	waitUntil(t, 3*time.Second, func() bool {
		ts := st.ListTasks(10)
		return len(ts) == 1 && ts[0].Status == "done"
	}, "expected merged image+text task to complete")

	rec := st.ListTasks(10)[0]
	if rec.Title != "这是国强发来的报错截图，帮我看下" {
		t.Fatalf("expected meaningful text title instead of [图片], got %q", rec.Title)
	}
	bot.mu.Lock()
	dlIDs := append([]string(nil), bot.dlMsgIDs...)
	bot.mu.Unlock()
	if len(dlIDs) != 1 || dlIDs[0] != "om_img_owner_1" {
		t.Fatalf("attachment download must use original image MessageID om_img_owner_1, got %v", dlIDs)
	}
	fp.mu.Lock()
	prompt := fp.startCalls[0]
	fp.mu.Unlock()
	if !strings.Contains(prompt, "img_v3_screen_001.png") || !strings.Contains(prompt, "国强发来的报错截图") {
		t.Fatalf("expected both image path and follow-up text in prompt, got:\n%s", prompt)
	}

	// Follow-up replying specifically to the 2nd message in the coalesced burst (om_txt_owner_2)
	// must still resolve back to the merged thread and continue the exact same Persona session.
	tidFollow, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID: "ev_follow_2nd", MessageID: "om_follow_on_2nd",
		RootMessageID: "om_txt_owner_2", ReplyToMessageID: "om_txt_owner_2",
		ChatID: "oc_p2p", ChatType: "p2p", MsgType: "text", SenderOpenID: "ou_owner",
		Text: "再看下日志详情",
	})
	if err != nil || tidFollow == "" {
		t.Fatalf("follow-up on 2nd coalesced msg failed: %v", err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		r, ok := st.GetTask(tidFollow)
		return ok && r.Status == "done"
	}, "expected follow-up on 2nd coalesced msg to finish")
	rFollow, _ := st.GetTask(tidFollow)
	if rFollow.PersonaSessionID != rec.PersonaSessionID {
		t.Fatalf("expected reply to 2nd coalesced msg to reuse session %q, got %q", rec.PersonaSessionID, rFollow.PersonaSessionID)
	}
}

// TestAdversarialSlowStartConversationFollowUpReusesSameSession proves that even when a follow-up
// arrives AFTER the debounce window while turn 1 is still inside a slow StartConversation call
// (PersonaSessionID still empty on disk), turn 2 re-looks up the bound session after acquiring
// sessionLock and calls SendMessage on turn 1's exact session instead of opening a 2nd session.
func TestAdversarialSlowStartConversationFollowUpReusesSameSession(t *testing.T) {
	fp := newTrackingPersona()
	fp.startDelay = 220 * time.Millisecond
	fp.workDelay = 40 * time.Millisecond
	bot := &coalesceFakeBot{}
	eng, st, _ := newCoalesceTestSetup(t, fp, bot)

	tid1, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID: "ev_s1", MessageID: "om_slow_root", ChatID: "oc_p2p", ChatType: "p2p",
		MsgType: "post", SenderOpenID: "ou_owner", Text: "第一条转发消息",
	})
	if err != nil || tid1 == "" {
		t.Fatalf("msg1 failed: %v", err)
	}

	// Wait until tid1 is actively inside StartConversation (status=running, PersonaSessionID still empty!).
	waitUntil(t, 2*time.Second, func() bool {
		r, ok := st.GetTask(tid1)
		return ok && r.Status == "running" && r.PersonaSessionID == ""
	}, "expected tid1 to enter running state before session ID returns")

	// Now enqueue follow-up msg2 during that exact race window.
	tid2, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID: "ev_s2", MessageID: "om_slow_follow", RootMessageID: "om_slow_root", ReplyToMessageID: "om_slow_root",
		ChatID: "oc_p2p", ChatType: "p2p", MsgType: "text", SenderOpenID: "ou_owner", Text: "<p>国强发消息来了</p>",
	})
	if err != nil || tid2 == "" {
		t.Fatalf("msg2 failed: %v", err)
	}
	if r2, _ := st.GetTask(tid2); r2.PersonaSessionID != "" {
		t.Fatalf("test precondition violated: expected empty session ID at enqueue time, got %q", r2.PersonaSessionID)
	}

	waitUntil(t, 5*time.Second, func() bool {
		r1, ok1 := st.GetTask(tid1)
		r2, ok2 := st.GetTask(tid2)
		return ok1 && ok2 && r1.Status == "done" && r2.Status == "done"
	}, "expected tid1 and queued follow-up tid2 to both finish")

	if err := eng.Drain(5 * time.Second); err != nil {
		t.Fatalf("drain failed: %v", err)
	}

	r1, _ := st.GetTask(tid1)
	r2, _ := st.GetTask(tid2)
	if r1.Status != "done" || r2.Status != "done" {
		t.Fatalf("expected both done, got r1=%s r2=%s", r1.Status, r2.Status)
	}
	if r1.PersonaSessionID == "" || r2.PersonaSessionID != r1.PersonaSessionID {
		t.Fatalf("expected tid2 to reuse tid1 session %q, got %q", r1.PersonaSessionID, r2.PersonaSessionID)
	}
	fp.mu.Lock()
	startCount := len(fp.startCalls)
	sendCalls := append([]struct{ sessionID, text string }(nil), fp.sendCalls...)
	fp.mu.Unlock()
	if startCount != 1 || len(sendCalls) != 1 || sendCalls[0].sessionID != r1.PersonaSessionID {
		t.Fatalf("expected 1 StartConversation + 1 SendMessage on %q, got starts=%d sends=%+v", r1.PersonaSessionID, startCount, sendCalls)
	}
}

// TestAdversarialSlowReplyCardNeverClobberedByDispatcher verifies that a fast background
// StartQueueDispatcher cannot race ahead of ReplyCard and clobber ProgressCardID back to "".
func TestAdversarialSlowReplyCardNeverClobberedByDispatcher(t *testing.T) {
	fp := newTrackingPersona()
	fp.workDelay = 40 * time.Millisecond
	bot := &coalesceFakeBot{replyDelay: 120 * time.Millisecond}
	eng, st, _ := newCoalesceTestSetup(t, fp, bot)

	dispCtx, cancelDisp := context.WithCancel(context.Background())
	defer cancelDisp()
	go eng.StartQueueDispatcher(dispCtx, 10*time.Millisecond)

	tid, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID: "ev_rc1", MessageID: "om_rc_root", ChatID: "oc_p2p", ChatType: "p2p",
		MsgType: "post", SenderOpenID: "ou_owner", Text: "慢发进度卡测试",
	})
	if err != nil || tid == "" {
		t.Fatalf("HandleMessage failed: %v", err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		r, ok := st.GetTask(tid)
		return ok && r.Status == "done"
	}, "expected task to finish")

	rec, _ := st.GetTask(tid)
	if rec.ProgressCardID != "om_reply_card_1" {
		t.Fatalf("ProgressCardID was lost/clobbered: got %q, want om_reply_card_1", rec.ProgressCardID)
	}
	bot.mu.Lock()
	sendCards := bot.sendCardCalls
	patched := append([]string(nil), bot.patchTargets...)
	bot.mu.Unlock()
	if sendCards != 0 {
		t.Fatalf("expected final card to patch ProgressCardID instead of SendCard, got sendCards=%d", sendCards)
	}
	foundPatch := false
	for _, p := range patched {
		if p == "om_reply_card_1" {
			foundPatch = true
			break
		}
	}
	if !foundPatch {
		t.Fatalf("expected om_reply_card_1 to be patched, patched=%v", patched)
	}
}

// TestAdversarialReplyToFinalCardContinuesSameSession verifies that even when initial ReplyCard fails
// and final delivery posts a completion card, replying to that FinalCardID continues the same session.
func TestAdversarialReplyToFinalCardContinuesSameSession(t *testing.T) {
	fp := newTrackingPersona()
	fp.workDelay = 20 * time.Millisecond
	bot := &coalesceFakeBot{failFirstReply: true}
	eng, st, _ := newCoalesceTestSetup(t, fp, bot)

	tid1, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID: "ev_fc1", MessageID: "om_orig_root", ChatID: "oc_p2p", ChatType: "p2p",
		MsgType: "post", SenderOpenID: "ou_owner", Text: "第一次处理",
	})
	if err != nil || tid1 == "" {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		r, ok := st.GetTask(tid1)
		return ok && r.Status == "done"
	}, "expected tid1 done")

	r1, _ := st.GetTask(tid1)
	if r1.FinalCardID == "" {
		t.Fatalf("expected FinalCardID recorded when initial ReplyCard failed, got %+v", r1)
	}
	bot.mu.Lock()
	sendCards := bot.sendCardCalls
	bot.mu.Unlock()
	if sendCards != 0 {
		t.Fatalf("expected fallback final card with RootMessageID to stay in thread via ReplyCard, got sendCards=%d", sendCards)
	}

	// Owner replies directly to FinalCardID without RootMessageID (e.g. quoting bot card).
	tid2, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID: "ev_fc2", MessageID: "om_reply_to_final", ReplyToMessageID: r1.FinalCardID,
		ChatID: "oc_p2p", ChatType: "p2p", MsgType: "text", SenderOpenID: "ou_owner", Text: "你直接回复吧",
	})
	if err != nil || tid2 == "" {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		r, ok := st.GetTask(tid2)
		return ok && r.Status == "done"
	}, "expected tid2 done")

	r2, _ := st.GetTask(tid2)
	if r2.PersonaSessionID != r1.PersonaSessionID || r2.RootMessageID != "om_orig_root" {
		t.Fatalf("reply to FinalCardID broke thread/session: r1=(%s,%s) r2=(%s,%s)", r1.RootMessageID, r1.PersonaSessionID, r2.RootMessageID, r2.PersonaSessionID)
	}
	fp.mu.Lock()
	startCount := len(fp.startCalls)
	sendCount := len(fp.sendCalls)
	fp.mu.Unlock()
	if startCount != 1 || sendCount != 1 {
		t.Fatalf("expected 1 start + 1 send, got starts=%d sends=%d", startCount, sendCount)
	}
}

// TestAdversarialCoalescerIsolationBypassCatchupAndDrain exercises every safety boundary of InboundCoalescer:
// - unrelated threads do not cross-merge
// - conflicting @workspace prefixes split cleanly
// - /new flushes prior buffer first and forces a truly fresh Persona session (never re-inheriting old session)
// - catchup skips buffered messages via IsPending without losing them
// - FlushAll on shutdown persists buffered messages without loss
// - unauthorized sender is rejected immediately without buffering
func TestAdversarialCoalescerIsolationBypassCatchupAndDrain(t *testing.T) {
	t.Run("different_threads_and_conflicting_workspaces_do_not_merge", func(t *testing.T) {
		fp := newTrackingPersona()
		fp.workDelay = 15 * time.Millisecond
		bot := &coalesceFakeBot{}
		eng, st, cfg := newCoalesceTestSetup(t, fp, bot)
		coalescer := NewInboundCoalescer(eng, 120*time.Millisecond, nil)

		// Top-level message + reply to an older unrelated thread must stay separate.
		_, _, _ = coalescer.Submit(context.Background(), InboundMessage{
			EventID: "e1", MessageID: "om_top_a", ChatID: "oc_p2p", ChatType: "p2p",
			SenderOpenID: "ou_owner", Text: "@op 检查订单日志",
		})
		_, _, _ = coalescer.Submit(context.Background(), InboundMessage{
			EventID: "e2", MessageID: "om_other_thread_reply", RootMessageID: "om_old_999", ReplyToMessageID: "om_old_999",
			ChatID: "oc_p2p", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "老话题继续查",
		})
		// Conflicting @odoo directive in same chat must flush @op first and start separate task.
		_, _, _ = coalescer.Submit(context.Background(), InboundMessage{
			EventID: "e3", MessageID: "om_top_b", ChatID: "oc_p2p", ChatType: "p2p",
			SenderOpenID: "ou_owner", Text: "@odoo 核对月度折旧",
		})

		waitUntil(t, 4*time.Second, func() bool {
			ts := st.ListTasks(10)
			if len(ts) < 3 {
				return false
			}
			for _, tk := range ts {
				if tk.Status != "done" {
					return false
				}
			}
			return true
		}, "expected 3 isolated tasks to complete")

		tasks := st.ListTasks(10)
		if len(tasks) != 3 {
			t.Fatalf("expected 3 separate tasks, got %d", len(tasks))
		}
		var sawOp, sawOdoo, sawOld bool
		for _, tk := range tasks {
			switch {
			case strings.Contains(tk.Prompt, "检查订单日志") && tk.CWD == cfg.Workspaces["op"]:
				sawOp = true
			case strings.Contains(tk.Prompt, "核对月度折旧") && tk.CWD == cfg.Workspaces["odoo"]:
				sawOdoo = true
			case strings.Contains(tk.Prompt, "老话题继续查") && tk.RootMessageID == "om_old_999":
				sawOld = true
			}
		}
		if !sawOp || !sawOdoo || !sawOld {
			t.Fatalf("isolation check failed: sawOp=%v sawOdoo=%v sawOld=%v tasks=%+v", sawOp, sawOdoo, sawOld, tasks)
		}
	})

	t.Run("slash_new_flushes_prior_and_blocks_post_lock_session_inheritance", func(t *testing.T) {
		fp := newTrackingPersona()
		fp.workDelay = 20 * time.Millisecond
		bot := &coalesceFakeBot{}
		eng, st, _ := newCoalesceTestSetup(t, fp, bot)
		coalescer := NewInboundCoalescer(eng, 150*time.Millisecond, nil)

		_, _, _ = coalescer.Submit(context.Background(), InboundMessage{
			EventID: "en1", MessageID: "om_thread_x", ChatID: "oc_p2p", ChatType: "p2p",
			SenderOpenID: "ou_owner", Text: "旧话题第一轮",
		})
		// /new arrives before debounce expires -> flushes old message first, then sets reset flag.
		_, bufferedNew, err := coalescer.Submit(context.Background(), InboundMessage{
			EventID: "en2", MessageID: "om_cmd_new", ChatID: "oc_p2p", ChatType: "p2p",
			SenderOpenID: "ou_owner", Text: "/new",
		})
		if err != nil || bufferedNew {
			t.Fatalf("/new must bypass debounce immediately, got buffered=%v err=%v", bufferedNew, err)
		}
		// Next message in SAME thread must NOT reuse session from om_thread_x.
		_, _, _ = coalescer.Submit(context.Background(), InboundMessage{
			EventID: "en3", MessageID: "om_thread_x_2", RootMessageID: "om_thread_x", ReplyToMessageID: "om_thread_x",
			ChatID: "oc_p2p", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "全新问题",
		})

		waitUntil(t, 4*time.Second, func() bool {
			ts := st.ListTasks(10)
			if len(ts) < 2 {
				return false
			}
			for _, tk := range ts {
				if tk.Status != "done" {
					return false
				}
			}
			return true
		}, "expected both pre-new and post-new tasks to finish")

		tasks := st.ListTasks(10)
		var oldSess, newSess string
		for _, tk := range tasks {
			if strings.Contains(tk.Prompt, "旧话题第一轮") {
				oldSess = tk.PersonaSessionID
			}
			if strings.Contains(tk.Prompt, "全新问题") {
				newSess = tk.PersonaSessionID
				if !tk.FreshSession {
					t.Fatalf("expected FreshSession=true on post-/new task")
				}
			}
		}
		if oldSess == "" || newSess == "" || oldSess == newSess {
			t.Fatalf("expected /new to force a distinct Persona session, got old=%q new=%q", oldSess, newSess)
		}
	})

	t.Run("catchup_skips_pending_buffered_message_and_flushall_preserves_on_drain", func(t *testing.T) {
		fp := newTrackingPersona()
		fp.workDelay = 20 * time.Millisecond
		bot := &coalesceFakeBot{}
		eng, st, _ := newCoalesceTestSetup(t, fp, bot)
		_ = st.SetKV(commandP2PChatIDKey, "oc_p2p")
		_ = st.SetKV(catchupSinceKey, time.Now().UTC().Add(-time.Minute).Format(time.RFC3339))

		coalescer := NewInboundCoalescer(eng, 2*time.Second, nil)
		eng.SetPendingInboundChecker(coalescer.IsPending)

		// Unauthorized sender rejected immediately.
		if _, _, err := coalescer.Submit(context.Background(), InboundMessage{
			EventID: "ev_unauth", MessageID: "om_unauth", ChatID: "oc_p2p", ChatType: "p2p",
			SenderOpenID: "ou_stranger", Text: "恶意消息",
		}); err == nil {
			t.Fatal("expected unauthorized sender rejected")
		}

		// Buffer msg1 with long 2s debounce.
		_, buffered, err := coalescer.Submit(context.Background(), InboundMessage{
			EventID: "ev_buf1", MessageID: "om_buf_1", ChatID: "oc_p2p", ChatType: "p2p",
			SenderOpenID: "ou_owner", Text: "正在防抖里的消息",
		})
		if err != nil || !buffered || !coalescer.IsPending("om_buf_1") {
			t.Fatalf("expected om_buf_1 pending in coalescer")
		}

		// Duplicate WebSocket event during debounce must be ignored.
		_, bufDup, errDup := coalescer.Submit(context.Background(), InboundMessage{
			EventID: "ev_buf1_dup", MessageID: "om_buf_1", ChatID: "oc_p2p", ChatType: "p2p",
			SenderOpenID: "ou_owner", Text: "正在防抖里的消息",
		})
		if errDup != nil || bufDup {
			t.Fatalf("duplicate buffered MessageID should be silently ignored: buf=%v err=%v", bufDup, errDup)
		}

		// RunCatchupOnce sees om_buf_1 in history while buffered -> MUST skip without double-dispatch!
		bot.mu.Lock()
		bot.historyMsgs = []map[string]any{{
			"message_id":  "om_buf_1",
			"chat_id":     "oc_p2p",
			"sender_type": "user",
			"sender_id":   "ou_owner",
			"msg_type":    "text",
			"content":     `{"text":"正在防抖里的消息"}`,
			"create_time": fmt.Sprintf("%d", time.Now().UnixMilli()),
		}}
		bot.mu.Unlock()
		if n, err := eng.RunCatchupOnce(context.Background()); err != nil || n != 0 {
			t.Fatalf("catchup must skip pending coalescer msg, got n=%d err=%v", n, err)
		}

		// Simulate graceful shutdown: FlushAll immediately dispatches buffered msg before Drain waits!
		coalescer.FlushAll(context.Background())
		if err := eng.Drain(3 * time.Second); err != nil {
			t.Fatalf("drain failed: %v", err)
		}
		tasks := st.ListTasks(10)
		if len(tasks) != 1 || tasks[0].Status != "done" {
			t.Fatalf("expected FlushAll+Drain to complete exactly 1 task cleanly, got %+v", tasks)
		}
		fp.mu.Lock()
		starts := len(fp.startCalls)
		fp.mu.Unlock()
		if starts != 1 {
			t.Fatalf("expected exactly 1 Persona start across dedup+catchup+flush, got %d", starts)
		}
	})

	t.Run("pending_question_reply_bypasses_debounce_immediately", func(t *testing.T) {
		fp := newTrackingPersona()
		bot := &coalesceFakeBot{}
		eng, st, _ := newCoalesceTestSetup(t, fp, bot)

		// Register an active pending question for task_q in thread om_q_root.
		_ = st.UpsertTask(store.TaskRecord{
			TaskID: "tsk_q", RootMessageID: "om_q_root", ChatID: "oc_p2p",
			PersonaMachineID: "mac-1", PersonaSessionID: "sess_q", Status: "waiting", CreatedAt: time.Now(),
		})
		ansCh := make(chan string, 1)
		eng.mu.Lock()
		eng.pendingQ["ix_q"] = &pendingQuestion{taskID: "tsk_q", chatID: "oc_p2p", answerCh: ansCh}
		eng.mu.Unlock()

		var bypassed atomic.Bool
		coalescer := NewInboundCoalescer(eng, 5*time.Second, nil)
		start := time.Now()
		tid, buffered, err := coalescer.Submit(context.Background(), InboundMessage{
			EventID: "ev_ans", MessageID: "om_ans_1", RootMessageID: "om_q_root", ReplyToMessageID: "om_q_root",
			ChatID: "oc_p2p", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "批准执行",
		})
		if err != nil || buffered || tid != "tsk_q" {
			t.Fatalf("expected immediate approval answer bypass, got tid=%q buffered=%v err=%v", tid, buffered, err)
		}
		if time.Since(start) > time.Second {
			t.Fatalf("pending question reply was delayed by debounce")
		}
		select {
		case got := <-ansCh:
			if got == "批准执行" {
				bypassed.Store(true)
			}
		case <-time.After(time.Second):
		}
		if !bypassed.Load() {
			t.Fatal("expected answer delivered immediately to pendingQ channel")
		}
	})

	t.Run("continuous_burst_respects_max_window_cap", func(t *testing.T) {
		fp := newTrackingPersona()
		fp.workDelay = 10 * time.Millisecond
		bot := &coalesceFakeBot{}
		eng, st, _ := newCoalesceTestSetup(t, fp, bot)

		coalescer := NewInboundCoalescer(eng, 80*time.Millisecond, nil)
		// Default maxWindow = 3 * 80ms = 240ms. Send 5 messages 50ms apart (250ms total)
		// -> must flush by maxWindow instead of sliding infinitely.
		start := time.Now()
		for i := 1; i <= 5; i++ {
			_, _, err := coalescer.Submit(context.Background(), InboundMessage{
				EventID: fmt.Sprintf("ev_cap_%d", i), MessageID: fmt.Sprintf("om_cap_%d", i),
				ChatID: "oc_p2p", ChatType: "p2p", SenderOpenID: "ou_owner",
				Text: fmt.Sprintf("连发第%d句", i),
			})
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(55 * time.Millisecond)
		}
		waitUntil(t, 2*time.Second, func() bool {
			ts := st.ListTasks(10)
			if len(ts) == 0 {
				return false
			}
			for _, tk := range ts {
				if tk.Status != "done" {
					return false
				}
			}
			return true
		}, "expected capped burst tasks to finish")
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("burst flush starved too long: %s", elapsed)
		}
		// Ensure every single sentence made it into Persona (zero dropped messages).
		fp.mu.Lock()
		allPrompts := strings.Join(fp.startCalls, "\n---\n")
		fp.mu.Unlock()
		for i := 1; i <= 5; i++ {
			want := fmt.Sprintf("连发第%d句", i)
			if !strings.Contains(allPrompts, want) {
				t.Fatalf("missing %q in dispatched prompts:\n%s", want, allPrompts)
			}
		}
	})
}
