// Author: xiaolicheng
package bridge

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/redact"
)

const approvalWait = 5 * time.Minute

type decisionAPI interface {
	GlobalTaskInspector
	ListAllSessions(context.Context) ([]persona.SessionSummary, error)
	SendMessageDetailed(context.Context, string, string, string, string) (bool, error)
}

func reasonNotice(reason string) string {
	switch reason {
	case "inactive_round":
		return "本轮已失效，请在 Persona 查看最新状态。"
	case "already_answered":
		return "本轮已有答复，请在 Persona 查看最新状态。"
	case "conflict":
		return "当前轮次信息冲突，已暂停拍板，请在 Persona 查看最新状态。"
	case "grants_execute":
		return "涉及只读权限解锁，请在 Persona 客户端 → 待你处理 点选授权。"
	case "missing_supervisor":
		return "暂未找到督办会话，请在 Persona 客户端确认。"
	case "missing_machine":
		return "尚未核实督办所在机器，请在 Persona 客户端确认。"
	case "machine_conflict":
		return "督办归属信息冲突，已暂停飞书答复，请在 Persona 客户端确认。"
	case "unconfirmed_round":
		return "当前轮次或选项尚未核实，请在 Persona 客户端确认。"
	case "missing_options":
		return "尚无可用选项，请在 Persona 客户端确认。"
	case "desktop_native":
		return "桌面端原生弹窗，请回到原客户端确认。"
	case "queued_timeout":
		return "等待接收超时，请在原客户端核实，勿重复提交。"
	case "loop_breaker":
		return "检测到重复弹出，已熔断，请在原客户端确认。"
	case "upstream_error":
		return "暂时无法核实 Persona 状态，请在客户端查看。"
	case "live_interaction":
		return "已转到运行时交互，请在原交互卡或客户端确认。"
	default:
		return "请在原客户端查看并确认。"
	}
}

func supervisorRoute(t persona.TaskSummary, d *persona.TaskDetail, load func() ([]persona.SessionSummary, error)) (string, string, string) {
	var sid, mid string
	merge := func(dst *string, ids ...string) bool {
		for _, id := range ids {
			if id == "" {
				continue
			}
			if strings.TrimSpace(id) != id || (*dst != "" && *dst != id) {
				return false
			}
			*dst = id
		}
		return true
	}
	conflict := "machine_conflict"
	if !merge(&sid, t.Supervisor, d.Task.Supervisor) {
		return "", "", conflict
	}
	for _, sv := range []*persona.TaskSupervision{t.Supervision, d.Task.Supervision, d.Supervision} {
		if sv != nil && (!merge(&sid, sv.Supervisor) || !merge(&mid, sv.MachineID, sv.Machine)) {
			return "", "", conflict
		}
	}
	if rv := d.Review; rv != nil && (!merge(&sid, rv.Supervisor) || !merge(&mid, rv.MachineID, rv.Machine)) {
		return "", "", conflict
	}
	if sid == "" {
		return "", "", "missing_supervisor"
	}
	for _, agents := range [][]persona.TaskAgentRef{t.Agents, d.Task.Agents} {
		for _, a := range agents {
			if a.SessionID == sid && !merge(&mid, a.MachineID) {
				return sid, "", conflict
			}
		}
	}
	sessions, err := load()
	if err != nil {
		return sid, "", "upstream_error"
	}
	found := false
	for _, s := range sessions {
		if s.ResolvedID() != sid {
			continue
		}
		if s.ResolvedMachine() == "" {
			return sid, "", "missing_machine"
		}
		if found || !merge(&mid, s.MachineID, s.Machine) {
			return sid, "", conflict
		}
		found = true
	}
	if !found {
		return sid, "", "missing_machine"
	}
	return sid, mid, ""
}

func linkedInteraction(tid string, x persona.LiveTaskAsk, ixs []persona.Interaction) bool {
	for _, ix := range ixs {
		if ix.TaskID == tid || ix.TodoID == tid || x.InteractionID != "" && ix.ID == x.InteractionID {
			return true
		}
	}
	return false
}

func (r globalApprovalRecord) blocked() bool {
	return r.DegradeReason == "conflict" || r.DegradeReason == "already_answered" || r.DegradeReason == "inactive_round"
}

func (r *globalApprovalRecord) disable(reason string) {
	r.DegradeReason, r.RequiresClientClick, r.SupervisorTargetVerified = reason, true, false
	if r.blocked() {
		r.ClientHint = ""
	}
	r.Restricted, r.Options, r.OptionDetails = nil, nil, nil
}

func digest(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return fmt.Sprintf("%x", sum[:16])
}

func (e *Engine) decision(t persona.TaskSummary, d *persona.TaskDetail, x persona.LiveTaskAsk, ixs []persona.Interaction, load func() ([]persona.SessionSummary, error), prev globalApprovalRecord) globalApprovalRecord {
	r := globalApprovalRecord{TaskID: t.ID, Kind: "task_need", Since: x.Since, Round: x.Token, ExpiresAt: x.ExpiresAt, DegradeReason: x.Reason}
	r.Key, r.QuestionID, r.CardMsgID = prev.Key, prev.QuestionID, prev.CardMsgID
	r.SentAt, r.LastRemindedAt, r.ChatID = prev.SentAt, prev.LastRemindedAt, prev.ChatID
	if x.Token == "" && prev.Key != "" {
		r.Round, r.Since = prev.Round, prev.Since
	}
	r.TaskTitle = cmp.Or(redact.Text(strings.TrimSpace(t.Title)), t.ID)
	r.Title = "请你决定 · " + clipTitle(r.TaskTitle)
	r.ContextMeta = "后台任务：" + clipRunes(r.TaskTitle, 64)
	r.PromptSummary = persistPromptSummary(strings.TrimSpace(strings.Join([]string{x.Review.Headline, x.Review.Reason, x.Review.CostOfWaiting}, "\n")))
	r.SessionURL = ValidatePersonaSessionURL(e.cfg.PersonaURL, strings.TrimRight(e.cfg.PersonaURL, "/")+"/todos/"+t.ID)
	r.ClientTarget = "persona"
	switch {
	case x.Block != "":
		r.disable(x.Block)
	case d == nil:
		r.disable("upstream_error")
	case linkedInteraction(t.ID, x, ixs):
		r.disable("live_interaction")
	case x.Reason != "" && x.Reason != "grants_execute":
		r.disable(x.Reason)
	default:
		sid, mid, reason := supervisorRoute(t, d, load)
		r.SupervisorSessionID, r.SupervisorMachineID = sid, mid
		for i, o := range x.Review.Options {
			label := strings.TrimSpace(o.Label)
			if label == "" {
				label = fmt.Sprintf("选项 %d", i+1)
			}
			if x.Review.GrantsExecute == persona.GrantYes || o.GrantsExecute == persona.GrantYes {
				r.Restricted = append(r.Restricted, redact.Text(label+" · "+o.LeadsTo))
				continue
			}
			ref := "opt:" + digest(o.Value)
			r.Options = append(r.Options, ref)
			r.OptionDetails = append(r.OptionDetails, cards.ApprovalOption{Label: redact.Text(label), Value: ref, Description: redact.Text(o.LeadsTo), Recommended: label == x.Review.Recommend})
		}
		if x.Review.GrantsExecute == persona.GrantYes && len(r.Restricted) == 0 {
			r.Restricted = []string{"本轮涉及执行权限"}
		}
		if reason != "" {
			if len(r.Restricted) > 0 {
				r.ClientHint = reasonNotice("grants_execute")
			}
			r.disable(reason)
		} else {
			r.SupervisorTargetVerified = true
		}
	}
	// Legacy reviews also carry expiry. The round lock guards it separately,
	// so a shorter valid deadline alone does not change the question.
	x.Review.ExpiresAt = ""
	r.Version = digest([]any{t.ID, x.Token, x.Since, x.Review, r.SupervisorSessionID, r.SupervisorMachineID})
	return r
}

func (r globalApprovalRecord) receiptText() string {
	if r.blocked() {
		if strings.TrimSpace(r.ConflictNotice) != "" {
			return r.ConflictNotice
		}
		return reasonNotice(r.DegradeReason)
	}
	text := "回答已排队未送达，等待原客户端接收，请勿重复提交。"
	if r.Kind == "task_need" {
		text = "答复"
		if r.Reassign {
			text = "改派方案请求"
		}
		switch r.Receipt {
		case "queued":
			text += "已排队，尚未送达督办。"
		case "delivered":
			text += "已送达，已通知督办处理中。"
		default:
			text += "的督办回执尚未核实，请勿重复提交。"
		}
		if r.TimedOut || r.DegradeReason == "queued_timeout" {
			text += "等待进展超时，请在客户端核实。"
		}
		if r.Reassign {
			text += "未授权执行，改派结果请以督办回复为准。"
		} else {
			text += "任务进展以 Persona 为准。"
		}
	} else if r.DegradeReason != "" {
		text = reasonNotice(r.DegradeReason)
	}
	return text
}

func (r globalApprovalRecord) waitingCard() map[string]any {
	return cards.TaskAlertCard(r.Title, "warn", []string{r.receiptText()}, "")
}

func (r globalApprovalRecord) taskCard() map[string]any {
	if r.blocked() {
		return cards.TaskAlertCard("拍板状态已更新", "warn", []string{reasonNotice(r.DegradeReason)}, "")
	}
	if r.AlreadySubmitted {
		return r.waitingCard()
	}
	if !r.SupervisorTargetVerified || r.RequiresClientClick {
		template := "orange"
		if r.CardMsgID != "" {
			template = "grey"
		}
		return cards.ClientHandoffCardWithSpec(cards.ClientHandoffCardSpec{
			Title: r.Title, Version: r.Version, Subtitle: "请回 Persona 客户端确认", Template: template, QuestionID: r.Key,
			ContextMeta: r.ContextMeta, Preview: r.PromptSummary, ReasonNotice: r.ClientHint + reasonNotice(r.DegradeReason),
			FocusClient: "persona", FocusButtonText: "在 Mac 打开 Persona",
			SessionURL: r.SessionURL, URLButtonText: "打开 Persona 待办页",
		})
	}
	return cards.ApprovalCardWithSpec(cards.ApprovalCardSpec{
		Title: r.Title, Subtitle: "请核对后决定", Version: r.Version, Restricted: r.Restricted, SessionURL: r.SessionURL, FooterHint: "点击后向督办发送一次消息，任务状态以 Persona 为准。", Template: "blue", QuestionID: r.QuestionID,
		ContextMeta: r.ContextMeta, Body: r.PromptSummary, Options: r.OptionDetails,
	})
}

func olderRound(prev, next string) bool {
	a, old, _ := strings.Cut(prev, "#")
	b, current, _ := strings.Cut(next, "#")
	i, _ := strconv.Atoi(old)
	j, _ := strconv.Atoi(current)
	return a == b && j > 0 && j < i
}

func sameRound(r globalApprovalRecord, x persona.LiveTaskAsk) bool {
	id, since := anchors(r)
	if id != "" {
		return x.Token == id && (since == "" || since == x.Since)
	}
	return since != "" && since == x.Since
}

func (e *Engine) retireDecision(prev globalApprovalRecord, void bool, now time.Time) bool {
	_, err := e.approvals(func(st *globalApprovalsState) error {
		r := st.Items[prev.Key]
		if prev.CardMsgID != r.CardMsgID || r.Round != prev.Round || r.PendingExternalPatch || r.Key == "" {
			return errApprovalChanged
		}
		r.PendingExternalPatch, r.SupervisorTargetVerified, r.Void = true, false, void
		st.Items[r.Key] = r
		return nil
	})
	if err != nil {
		return false
	}
	e.markRecentlyResolved(now, prev.Key, prev.QuestionID)
	return true
}

// Keep the original key as the idempotency anchor when since gains an ask ID.
// A changed round retires the previous card even while its callback is reading upstream.
func (e *Engine) syncTaskDecisions(ctx context.Context, now time.Time, chat string, tasks []persona.TaskSummary, ixs []persona.Interaction, taskOK, ixOK bool, initial globalApprovalsState, details map[string]roundTaskDetailFetch) int {
	api, ok := e.persona.(decisionAPI)
	if !ok {
		return 0
	}
	load := sync.OnceValues(func() ([]persona.SessionSummary, error) { return api.ListAllSessions(ctx) })
	complete := taskOK && ixOK
	byID := map[string]persona.TaskSummary{}
	if taskOK {
		for _, t := range tasks {
			byID[t.ID] = t
		}
	}
	old := map[string]globalApprovalRecord{}
	for _, r := range initial.Items {
		if r.Kind != "task_need" || r.PendingExternalPatch {
			continue
		}
		old[r.TaskID] = r
		t, seen := byID[r.TaskID]
		if r.blocked() {
			if r.NeedsPatch {
				_ = e.patchDecision(ctx, r)
			}
			if !complete || t.Duplicate {
				continue
			}
		}
		if seen && t.Duplicate {
			r.disable("conflict")
			e.refreshDecision(ctx, old[r.TaskID], r)
		} else if !complete && r.AlreadySubmitted && (!seen || !persona.IsDecisionPhase(t.Phase) || t.IsTerminal()) {
			e.watchQueue(ctx, r, now)
		} else if complete && (!seen || !persona.IsDecisionPhase(t.Phase) || t.IsTerminal()) {
			phase := strings.ToLower(strings.TrimSpace(t.Phase))
			progress := phase == "working" || phase == "running" || phase == "done" || phase == "completed"
			uncertain := t.IsCancelled() || t.AskPending || t.ActiveAsk != nil || t.Ask != nil || linkedInteraction(t.ID, persona.LiveTaskAsk{}, ixs)
			e.retireDecision(r, !progress || uncertain, now)
		}
	}
	if !taskOK {
		return 0
	}
	sent := 0
	rounds := map[string]persona.LiveTaskAsk{}
	for _, t := range tasks {
		if t.ID == "" || t.Duplicate || !persona.IsDecisionPhase(t.Phase) || t.IsTerminal() {
			continue
		}
		prev, tracked := old[t.ID]
		f, cached := details[t.ID]
		if !cached {
			f.detail, f.err = api.GetTask(ctx, t.ID)
		}
		if f.err != nil {
			e.recordGlobalPollError("GetTask", f.err, now)
			if prev.AlreadySubmitted {
				e.watchQueue(ctx, prev, now)
				continue
			}
			if !tracked && isTransientGetTaskError(f.err) {
				continue
			}
			f.detail = nil
		}
		x := persona.ResolveLiveTaskAsk(t, f.detail, now)
		nextAt, _ := time.Parse(time.RFC3339Nano, x.Since)
		stale := func(round, since string) bool {
			at, _ := time.Parse(time.RFC3339Nano, since)
			return olderRound(round, x.Token) || !nextAt.IsZero() && !at.IsZero() && nextAt.Before(at)
		}
		if !tracked && slices.ContainsFunc(initial.Rounds, func(g *roundLock) bool {
			return g != nil && g.Task == t.ID && stale(g.Round, g.Since)
		}) {
			continue
		}
		// A legacy snapshot cannot supersede an already known structured identity.
		lostID := x.Token != "" && strings.Contains(prev.Round, "#") && x.Token == persona.CanonicalTime(prev.Since) && x.Since == persona.CanonicalTime(prev.Since)
		changedSince := prev.Round == x.Token && prev.Since != "" && persona.CanonicalTime(prev.Since) != x.Since
		if tracked && (lostID || changedSince || stale(prev.Round, prev.Since)) {
			x = persona.LiveTaskAsk{Reason: "unconfirmed_round"}
		}
		if x.Reason != "unconfirmed_round" || x.Block != "" {
			rounds[t.ID] = x
		}
		if x.Token != "" && (x.ExpiresAt != "" || x.Block != "" || strings.Contains(x.Token, "#") && !strings.Contains(prev.Round, "#")) {
			if _, err := e.observeRound(&prev, t.ID, x, now); err != nil {
				e.recordGlobalPollError("syncGlobalPersonaApprovals", err, now)
				continue
			}
		}
		if !ixOK && (!tracked || !sameRound(prev, x) || x.Block == "") {
			if tracked && prev.AlreadySubmitted && !prev.blocked() {
				e.watchQueue(ctx, prev, now)
			}
			continue
		}
		if tracked && x.Token != "" && !sameRound(prev, x) {
			if !e.retireDecision(prev, true, now) {
				continue
			}
			prev, tracked = globalApprovalRecord{}, false
		}
		if x.Closed {
			if tracked {
				e.retireDecision(prev, !x.Accepted || linkedInteraction(t.ID, x, ixs), now)
			}
			continue
		}
		if prev.AlreadySubmitted && confirmedReceipt(prev.Receipt) && x.Block == "" {
			e.watchQueue(ctx, prev, now)
			continue
		}
		r := e.decision(t, f.detail, x, ixs, load, prev)
		if tracked {
			r.TimedOut = prev.AlreadySubmitted && !r.blocked() && now.Sub(prev.SubmittedAt) >= approvalWait
			if r.QuestionID == "" {
				r.QuestionID = "taskask:" + strings.TrimPrefix(r.Key, "taskneed:")
			}
			if err := e.refreshDecision(ctx, prev, r); err != nil {
				e.recordGlobalPollError("syncGlobalPersonaApprovals", err, now)
			}
			continue
		}
		if r.DegradeReason == "live_interaction" {
			continue
		}
		token := cmp.Or(x.Token, x.Since)
		r.Key = "taskneed:" + t.ID + "@" + token
		r.QuestionID = "taskask:" + t.ID + "@" + token
		r.SentAt, r.ChatID = now, chat
		if _, err := e.approvals(func(st *globalApprovalsState) error { _, err := st.guard(&r, now); return err }); err != nil {
			e.recordGlobalPollError("syncGlobalPersonaApprovals", err, now)
			continue
		}
		if chat == "" || chat != e.resolveGlobalApprovalTargetChat() || !e.tryClaimApprovalSend(r.Key, r.QuestionID, r.Key) {
			continue
		}
		if r.SupervisorTargetVerified && expiredApproval(r, e.now()) {
			r.disable("unconfirmed_round")
		}
		mid, err := e.commandBot.SendCard(ctx, chat, r.taskCard())
		if err != nil || mid == "" {
			e.releaseApprovalClaim(r.Key)
			continue
		}
		r.CardMsgID = mid
		if e.finishSend(ctx, r.Key, r) == nil {
			sent++
		}
	}
	if _, err := e.approvals(func(st *globalApprovalsState) error {
		for _, g := range st.Rounds {
			if g != nil && g.finished(byID[g.Task], rounds[g.Task], old[g.Task]) {
				g.Closed = now
			}
		}
		return nil
	}); err != nil {
		e.recordGlobalPollError("syncGlobalPersonaApprovals", err, now)
	}
	return sent
}

// Persist revocation before patching. Failed patches are retried on the same message.
func (e *Engine) refreshDecision(ctx context.Context, prev, r globalApprovalRecord) error {
	_, err := e.approvals(func(st *globalApprovalsState) error {
		if prev.PendingExternalPatch || !reflect.DeepEqual(st.Items[r.Key], prev) {
			return errApprovalChanged
		}
		if _, err := st.guard(&r, e.now()); err != nil {
			return err
		}
		r.NeedsPatch = r.NeedsPatch || prev.NeedsPatch || !reflect.DeepEqual(st.Items[r.Key], r)
		st.Items[r.Key] = r
		return nil
	})
	if err != nil || !r.NeedsPatch {
		return err
	}
	return e.patchDecision(ctx, r)
}

// Never hold the state lock across Lark I/O. A concurrent retirement or refresh
// keeps its own durable pending flag; only acknowledge the exact card rendered.
func (e *Engine) patchDecision(ctx context.Context, ref globalApprovalRecord) error {
	if e.commandBot == nil || ref.CardMsgID == "" {
		return nil
	}
	if _, busy := e.decisionPatches.LoadOrStore(ref.CardMsgID, true); busy {
		return nil
	}
	defer e.decisionPatches.Delete(ref.CardMsgID)
	for range 2 {
		st, err := e.approvals(nil)
		if err != nil {
			return err
		}
		r := st.Items[ref.Key]
		activeGroupQueued := r.AutoQueuedOrigin && r.AlreadySubmitted && r.ConversationID != "" && e.isActiveSession(r.ConversationID)
		if r.CardMsgID == ref.CardMsgID && !r.isReadOnlyLiveConflict() && !activeGroupQueued && (r.ChatID == "" || r.ChatID != e.resolveGlobalApprovalTargetChat()) {
			if r.AutoQueuedPreexisting || (r.AutoQueuedOrigin && r.AlreadySubmitted) {
				if _, _, err := e.retireAutoQueuedItem(r, false); err != nil {
					return err
				}
			} else if err := e.swapApproval(r, nil); err != nil {
				return err
			}
			e.invalidateCard(ctx, r.CardMsgID)
			return nil
		}
		if !r.NeedsPatch || r.PendingExternalPatch || r.CardMsgID != ref.CardMsgID {
			return nil
		}
		if r.Kind == "task_need" && r.SupervisorTargetVerified && expiredApproval(r, e.now()) {
			prev := r
			r.disable("unconfirmed_round")
			if err := e.swapApproval(prev, &r); err != nil {
				return err
			}
		}
		card := r.waitingCard()
		if r.Kind == "task_need" {
			card = r.taskCard()
		}
		if err := e.commandBot.PatchCard(ctx, r.CardMsgID, card); err != nil {
			if isPermanentLarkMessageGoneError(err) {
				if r.AutoQueuedPreexisting || (r.AutoQueuedOrigin && r.AlreadySubmitted) {
					_, _, retErr := e.retireAutoQueuedItem(r, false)
					return retErr
				}
				return e.swapApproval(r, nil)
			}
			return err
		}
		next := r
		next.NeedsPatch = false
		if next.AutoQueuedPreexisting {
			next.ConflictNoticePending = false
			next.ConflictNotice = ""
		}
		if err := e.swapApproval(r, &next); !errors.Is(err, errApprovalChanged) {
			return err
		}
	}
	return nil
}

// Record the earliest deadline before interaction and session reads can fail.
func (e *Engine) observeRound(prev *globalApprovalRecord, tid string, x persona.LiveTaskAsk, now time.Time) (globalApprovalRecord, error) {
	observed := globalApprovalRecord{TaskID: tid, Kind: "task_need", Round: x.Token, Since: x.Since, ExpiresAt: x.ExpiresAt, DegradeReason: x.Block}
	st, err := e.approvals(func(st *globalApprovalsState) error {
		if current := st.Items[prev.Key]; current.Round != prev.Round || current.CardMsgID != prev.CardMsgID {
			return errApprovalChanged
		}
		_, err := st.guard(&observed, now)
		return err
	})
	prev.Round = st.Items[prev.Key].Round
	return observed, err
}

// Serialize both actions per task, including all live reads, without blocking
// revocations, other tasks, or a different process taking over the lease.
func (e *Engine) submitDecision(ctx context.Context, a CardAction) error {
	api, ok := e.persona.(decisionAPI)
	if !ok || !strings.HasPrefix(a.QuestionID, "taskask:") {
		return errSupervisorUnavailable
	}
	tid, _, _ := strings.Cut(strings.TrimPrefix(a.QuestionID, "taskask:"), "@")
	done := make(chan struct{})
	for {
		ch, busy := e.decisionLocks.LoadOrStore(tid, done)
		if !busy {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch.(chan struct{}):
		}
	}
	defer close(done)
	defer e.decisionLocks.Delete(tid)
	st, err := e.approvals(nil)
	if err != nil {
		return err
	}
	var prev globalApprovalRecord
	for _, r := range st.Items {
		if r.Kind == "task_need" && r.TaskID == tid && r.QuestionID == a.QuestionID {
			prev = r
		}
	}
	dm := e.resolveGlobalApprovalTargetChat()
	if prev.CardMsgID != "" && prev.CardMsgID == a.MessageID && (prev.ChatID == "" || prev.ChatID != dm) {
		if e.swapApproval(prev, nil) == nil {
			e.invalidateCard(ctx, prev.CardMsgID)
		}
		return errSupervisorUnavailable
	}
	if dm == "" || prev.Key == "" || prev.ChatID != a.ChatID || prev.CardMsgID == "" || prev.CardMsgID != a.MessageID || prev.PendingExternalPatch {
		return errLegacyTaskNeedClientClick
	}
	if prev.AlreadySubmitted {
		return errors.Join(errors.New(prev.receiptText()), e.patchDecision(ctx, prev))
	}
	if prev.Version != "" && !prev.SupervisorTargetVerified && a.Version != "" {
		return errLegacyTaskNeedClientClick
	}
	revoke := func(reason string, cause error) error {
		r := prev
		r.disable(reason)
		return errors.Join(cause, e.refreshDecision(ctx, prev, r))
	}
	tasks, err := api.ListTasks(ctx)
	if err != nil {
		return revoke("upstream_error", err)
	}
	for _, t := range tasks {
		if t.ID != tid {
			continue
		}
		if t.Duplicate {
			return revoke("conflict", errSupervisorUnavailable)
		}
		d, err := api.GetTask(ctx, tid)
		if err != nil {
			return revoke("upstream_error", err)
		}
		x := persona.ResolveLiveTaskAsk(t, d, e.now())
		if !sameRound(prev, x) {
			return revoke("unconfirmed_round", errSupervisorUnavailable)
		}
		observed, err := e.observeRound(&prev, tid, x, e.now())
		if err != nil {
			return err
		}
		if x.Block != "" || x.Closed {
			live := e.decision(t, d, x, nil, nil, prev)
			return errors.Join(errSupervisorUnavailable, e.refreshDecision(ctx, prev, live))
		}
		ixs, err := e.persona.ListInteractions(ctx)
		if err != nil {
			return revoke("upstream_error", err)
		}
		live := e.decision(t, d, x, ixs, func() ([]persona.SessionSummary, error) { return api.ListAllSessions(ctx) }, prev)
		reassign := a.Kind == "taskask_reassign"
		if a.Version == "" || prev.Version != a.Version || live.Version != a.Version || !live.SupervisorTargetVerified || !prev.SupervisorTargetVerified || prev.NeedsPatch || observed.RequiresClientClick {
			live.NeedsPatch = true
			return errors.Join(errSupervisorUnavailable, e.refreshDecision(ctx, prev, live))
		}
		value, prefix := "", "lark-taskask-"
		if reassign {
			if len(prev.Restricted) == 0 || len(live.Restricted) == 0 {
				return errSupervisorUnavailable
			}
			prefix += "reassign-"
		} else {
			if !slices.Contains(prev.Options, a.Label) || !slices.Contains(live.Options, a.Label) {
				return errSupervisorUnavailable
			}
			for _, o := range x.Review.Options {
				if "opt:"+digest(o.Value) == a.Label {
					value = o.Value
				}
			}
			if value == "" {
				return errSupervisorUnavailable
			}
		}
		text := fmt.Sprintf("我在飞书确认卡上对任务「%s」选择了：%s。此消息不授予执行权。", live.TaskTitle, value)
		if reassign {
			text = fmt.Sprintf("任务「%s」（%s）：仅请督办拟定改派方案供正常流程确认，不授予执行权，未获本人授权前不得自动取消旧只读单或自启可写任务。", live.TaskTitle, tid)
		}
		hash := digest([]string{prev.Key, value})
		if _, cancelled := e.isApprovalCancelled(a.QuestionID); cancelled || a.ChatID != e.resolveGlobalApprovalTargetChat() {
			return errSupervisorUnavailable
		}
		_, err = e.approvals(func(st *globalApprovalsState) error {
			if !reflect.DeepEqual(st.Items[prev.Key], prev) {
				return errApprovalChanged
			}
			now := e.now()
			g, err := st.guard(&live, now)
			if err != nil {
				return err
			}
			if g == nil || live.AlreadySubmitted || !live.SupervisorTargetVerified || ctx.Err() != nil {
				return errApprovalChanged
			}
			g.Submitted, g.Reassign, g.Receipt = now, reassign, "unknown"
			live.AlreadySubmitted, live.SubmittedAt, live.Reassign, live.Receipt = true, now, reassign, "unknown"
			live.SupervisorTargetVerified, live.NeedsPatch = false, true
			st.Items[live.Key] = live
			return nil
		})
		if err != nil {
			return err
		}
		// The flush can outlive the deadline. Check the persisted reservation
		// and its independent earliest deadline again before any network write.
		st, err = e.approvals(nil)
		if err != nil {
			return err
		}
		check := st.Items[live.Key]
		_, cancelled := e.isApprovalCancelled(a.QuestionID)
		dm = e.resolveGlobalApprovalTargetChat()
		var lock *roundLock
		if !check.PendingExternalPatch {
			lock, err = st.guard(&check, e.now())
		}
		attempt := err == nil && lock.covers(live) && check.CardMsgID == live.CardMsgID && check.Version == live.Version &&
			check.SubmittedAt.Equal(live.SubmittedAt) && check.Reassign == reassign && !check.RequiresClientClick &&
			!cancelled && dm == a.ChatID && check.ChatID == dm && ctx.Err() == nil
		queued, sendErr := false, cmp.Or(ctx.Err(), err, errLegacyTaskNeedClientClick)
		if attempt {
			queued, sendErr = api.SendMessageDetailed(ctx, live.SupervisorMachineID, live.SupervisorSessionID, text, prefix+hash)
			e.auditGlobalApprovalError(a.QuestionID, sendErr)
		}
		var updated []globalApprovalRecord
		_, err = e.approvals(func(st *globalApprovalsState) error {
			var g *roundLock
			for _, v := range st.Rounds {
				if v.covers(live) {
					if g != nil {
						return errApprovalChanged
					}
					g = v
				}
			}
			if g == nil {
				return errApprovalChanged
			}
			var reject *persona.APIError
			rejected := !attempt
			if errors.As(sendErr, &reject) {
				if reject.DecisionBlock != "" && g.Block != "conflict" {
					g.Block = reject.DecisionBlock
				}
				rejected = reject.DecisionBlock != "" && reject.StatusCode == 409 ||
					(reject.Kind == persona.ErrKindHTTP4xx || reject.Kind == persona.ErrKindAuth || reject.DecisionBlock != "") &&
						slices.Contains([]int{400, 401, 403, 404, 405, 410, 422}, reject.StatusCode)
			}
			if rejected {
				g.Submitted, g.Receipt, g.Reassign, g.Hash = time.Time{}, "", false, ""
			} else if sendErr == nil {
				g.Hash, g.Receipt = hash, "delivered"
				if queued {
					g.Receipt = "queued"
				}
			}
			// A rebound DM card can inherit this reservation, even under a new key.
			for _, cur := range st.Items {
				if !cur.AlreadySubmitted || cur.TaskID != live.TaskID || !g.matches(anchors(cur)) || !cur.SubmittedAt.Equal(live.SubmittedAt) || cur.Reassign != reassign {
					continue
				}
				cur.AlreadySubmitted, cur.SubmittedAt, cur.Reassign, cur.ChoiceHash, cur.Receipt = !g.Submitted.IsZero(), g.Submitted, g.Reassign, g.Hash, g.Receipt
				cur.TimedOut = cur.TimedOut && cur.AlreadySubmitted
				if !cur.AlreadySubmitted && !cur.RequiresClientClick && !cur.PendingExternalPatch {
					if !attempt || cur.Version != live.Version || cur.CardMsgID != live.CardMsgID {
						cur.disable("unconfirmed_round")
					} else {
						cur.SupervisorTargetVerified, cur.DegradeReason = true, live.DegradeReason
					}
				}
				if _, err := st.guard(&cur, e.now()); err != nil {
					return err
				}
				cur.NeedsPatch = true
				st.Items[cur.Key] = cur
				updated = append(updated, cur)
			}
			return nil
		})
		if err != nil {
			return errors.Join(sendErr, err)
		}
		patch, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultCardPatchTimeout)
		defer cancel()
		for _, cur := range updated {
			sendErr = errors.Join(sendErr, e.patchDecision(patch, cur))
		}
		return sendErr
	}
	r := prev
	r.disable("unconfirmed_round")
	r.ClientHint = "需在 Persona 客户端处理。"
	return errors.Join(errLegacyTaskNeedClientClick, e.refreshDecision(ctx, prev, r))
}
