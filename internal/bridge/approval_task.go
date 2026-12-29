// Author: xiaolicheng
package bridge

import (
	"context"
	"crypto/sha256"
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
		if !merge(&mid, s.MachineID, s.Machine) {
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

func taskDecision(t persona.TaskSummary, d *persona.TaskDetail, ixs []persona.Interaction, load func() ([]persona.SessionSummary, error), now time.Time) (globalApprovalRecord, persona.LiveTaskAsk) {
	x := persona.ResolveLiveTaskAsk(t, d, now)
	r := globalApprovalRecord{TaskID: t.ID, Kind: "task_need", Since: x.Since, Round: x.Token, DegradeReason: x.Reason}
	if linkedInteraction(t.ID, x, ixs) {
		r.DegradeReason = "live_interaction"
	} else if r.DegradeReason == "" {
		r.SupervisorSessionID, r.SupervisorMachineID, r.DegradeReason = supervisorRoute(t, d, load)
	}
	r.RequiresClientClick = r.DegradeReason != ""
	r.SupervisorTargetVerified = !r.RequiresClientClick
	for _, o := range x.Review.Options {
		r.Options = append(r.Options, o.Value)
		r.OptionDetails = append(r.OptionDetails, cards.ApprovalOption{Label: o.Label, Value: o.Value, Description: o.LeadsTo, Recommended: o.Label == x.Review.Recommend})
	}
	return r, x
}

func (r globalApprovalRecord) waitingCard() map[string]any {
	text := "回答已排队未送达，等待原客户端接收，请勿重复提交。"
	if r.Kind == "task_need" {
		text = "已通知督办处理中，等待任务进展。"
		if r.ChoiceHash == "" {
			text = "督办回执尚未核实，请在客户端查看。"
		}
	}
	if r.DegradeReason != "" {
		text = reasonNotice(r.DegradeReason)
	}
	return cards.TaskAlertCard(r.Title, "warn", []string{text}, "")
}

func (r globalApprovalRecord) taskCard() map[string]any {
	if r.AlreadySubmitted && (r.DegradeReason == "" || r.DegradeReason == "queued_timeout") {
		return r.waitingCard()
	}
	if r.AlreadySubmitted || r.RequiresClientClick {
		template := "orange"
		if r.CardMsgID != "" {
			template = "grey"
		}
		return cards.ClientHandoffCardWithSpec(cards.ClientHandoffCardSpec{
			Title: r.Title, Subtitle: "请回 Persona 客户端确认", Template: template, QuestionID: r.Key,
			ContextMeta: r.ContextMeta, Preview: r.PromptSummary, ReasonNotice: reasonNotice(r.DegradeReason),
			FocusClient: "persona", FocusButtonText: "在 Mac 打开 Persona",
			SessionURL: r.SessionURL, URLButtonText: "打开 Persona 待办页",
		})
	}
	return cards.ApprovalCardWithSpec(cards.ApprovalCardSpec{
		Title: r.Title, Subtitle: "请选择一项", Template: "blue", QuestionID: r.QuestionID,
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
	token := r.Round
	if token == "" {
		_, token, _ = strings.Cut(r.Key, "@")
	}
	return token != "" && (token == x.Token && (r.Since == "" || r.Since == x.Since) || token == x.Since && strings.Contains(x.Token, "#"))
}

// Persist the old round's retirement before any network call for its successor.
// The normal external-resolution pass will patch this message in place.
func (e *Engine) retireDecision(prev globalApprovalRecord, void bool, now time.Time) bool {
	e.globalApprovalsMu.Lock()
	defer e.globalApprovalsMu.Unlock()
	st := e.loadGlobalApprovalsState()
	r, ok := st.Items[prev.Key]
	if !ok || r.CardMsgID != prev.CardMsgID || r.Round != prev.Round || r.PendingExternalPatch {
		return false
	}
	r.PendingExternalPatch, r.SupervisorTargetVerified, r.Void = true, false, void
	st.Items[r.Key] = r
	if e.saveGlobalApprovalsState(st) != nil {
		return false
	}
	e.markRecentlyResolved(now, r.Key, r.QuestionID)
	return true
}

// Keep the original key as the idempotency anchor when since gains an ask ID.
// A changed round retires the previous card even while its callback is reading upstream.
func (e *Engine) syncTaskDecisions(ctx context.Context, now time.Time, chat string, tasks []persona.TaskSummary, ixs []persona.Interaction, complete bool, initial globalApprovalsState, details map[string]roundTaskDetailFetch) int {
	api, ok := e.persona.(decisionAPI)
	if !ok {
		return 0
	}
	load := sync.OnceValues(func() ([]persona.SessionSummary, error) { return api.ListAllSessions(ctx) })
	byID := map[string]persona.TaskSummary{}
	if complete {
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
		if (!complete || t.Duplicate) && r.AlreadySubmitted && now.Sub(r.SubmittedAt) >= approvalWait {
			r.DegradeReason = "queued_timeout"
			e.refreshDecision(ctx, old[r.TaskID], r)
		} else if seen && t.Duplicate {
			r.DegradeReason, r.RequiresClientClick, r.SupervisorTargetVerified = "unconfirmed_round", true, false
			e.refreshDecision(ctx, old[r.TaskID], r)
		} else if seen && (!persona.IsDecisionPhase(t.Phase) || t.IsTerminal()) {
			phase := strings.ToLower(strings.TrimSpace(t.Phase))
			progress := phase == "working" || phase == "running" || phase == "done" || phase == "completed"
			uncertain := t.IsCancelled() || t.AskPending || t.ActiveAsk != nil || t.Ask != nil || linkedInteraction(t.ID, persona.LiveTaskAsk{}, ixs)
			e.retireDecision(r, !progress || uncertain, now)
		} else if complete && !seen {
			e.retireDecision(r, true, now)
		}
	}
	if !complete {
		return 0
	}
	sent := 0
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
			if !tracked && isTransientGetTaskError(f.err) {
				continue
			}
			f.detail = nil
		}
		r, x := taskDecision(t, f.detail, ixs, load, now)
		if f.detail == nil {
			r.DegradeReason = "upstream_error"
		}
		// A legacy snapshot cannot supersede an already known structured identity.
		lostID := x.Token != "" && strings.Contains(prev.Round, "#") && x.Token == prev.Since && x.Since == prev.Since
		changedSince := prev.Round == x.Token && prev.Since != "" && prev.Since != x.Since
		prevAt, _ := time.Parse(time.RFC3339Nano, prev.Since)
		nextAt, _ := time.Parse(time.RFC3339Nano, x.Since)
		if tracked && (lostID || changedSince || olderRound(prev.Round, x.Token) || !nextAt.IsZero() && nextAt.Before(prevAt)) {
			x.Token, x.Closed = "", false
			r.DegradeReason, r.RequiresClientClick, r.SupervisorTargetVerified = "unconfirmed_round", true, false
		}
		if tracked && x.Token != "" && !sameRound(prev, x) {
			if !e.retireDecision(prev, true, now) {
				continue
			}
			tracked = false
		}
		if x.Closed {
			if tracked {
				e.retireDecision(prev, !x.Accepted || r.DegradeReason == "live_interaction", now)
			}
			continue
		}
		if !tracked && r.DegradeReason == "live_interaction" {
			continue
		}
		r.TaskTitle = strings.TrimSpace(t.Title)
		if r.TaskTitle == "" {
			r.TaskTitle = t.ID
		}
		r.Title = "请你决定 · " + clipTitle(redact.Text(r.TaskTitle))
		r.ContextMeta = "后台任务：" + clipRunes(redact.Text(r.TaskTitle), 64)
		r.PromptSummary = persistPromptSummary(strings.TrimSpace(strings.Join([]string{x.Review.Headline, x.Review.Reason, x.Review.CostOfWaiting}, "\n")))
		r.SessionURL = ValidatePersonaSessionURL(e.cfg.PersonaURL, strings.TrimRight(e.cfg.PersonaURL, "/")+"/todos/"+t.ID)
		r.ClientTarget = "persona"
		if tracked {
			r.Key, r.QuestionID, r.CardMsgID = prev.Key, prev.QuestionID, prev.CardMsgID
			r.SentAt, r.LastRemindedAt, r.ChatID = prev.SentAt, prev.LastRemindedAt, prev.ChatID
			if x.Token == "" {
				r.Round, r.Since = prev.Round, prev.Since
			}
			if prev.AlreadySubmitted {
				r.AlreadySubmitted, r.SubmittedAt, r.ChoiceHash = true, prev.SubmittedAt, prev.ChoiceHash
				r.SupervisorTargetVerified = false
				if now.Sub(r.SubmittedAt) >= approvalWait {
					r.DegradeReason = "queued_timeout"
				} else if r.DegradeReason == "upstream_error" {
					r.DegradeReason = ""
				}
			}
			if r.QuestionID == "" {
				r.QuestionID = "taskask:" + strings.TrimPrefix(r.Key, "taskneed:")
			}
			e.refreshDecision(ctx, prev, r)
			continue
		}
		token := x.Token
		if token == "" {
			token = x.Since
		}
		r.Key = "taskneed:" + t.ID + "@" + token
		r.QuestionID = "taskask:" + t.ID + "@" + token
		r.SentAt, r.ChatID = now, chat
		if !e.tryClaimApprovalSend(r.Key, r.QuestionID, r.Key) {
			continue
		}
		mid, err := e.commandBot.SendCard(ctx, chat, r.taskCard())
		if err != nil || mid == "" {
			e.releaseApprovalClaim(r.Key)
			continue
		}
		r.CardMsgID = mid
		if e.commitGlobalApprovalSent(r.Key, r) == nil {
			sent++
		}
	}
	return sent
}

// Persist revocation before patching. Failed patches are retried on the same message.
func (e *Engine) refreshDecision(ctx context.Context, prev, r globalApprovalRecord) error {
	e.globalApprovalsMu.Lock()
	st := e.loadGlobalApprovalsState()
	if prev.PendingExternalPatch || !reflect.DeepEqual(st.Items[r.Key], prev) || !r.NeedsPatch && reflect.DeepEqual(prev, r) {
		e.globalApprovalsMu.Unlock()
		return nil
	}
	r.NeedsPatch = true
	st.Items[r.Key] = r
	err := e.saveGlobalApprovalsState(st)
	e.globalApprovalsMu.Unlock()
	if err != nil {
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
	r := e.snapshotGlobalApprovalsState().Items[ref.Key]
	if !r.NeedsPatch || r.PendingExternalPatch || r.CardMsgID != ref.CardMsgID {
		return nil
	}
	card := r.waitingCard()
	if r.Kind == "task_need" {
		card = r.taskCard()
	}
	if err := e.commandBot.PatchCard(ctx, r.CardMsgID, card); err != nil {
		return err
	}
	e.globalApprovalsMu.Lock()
	defer e.globalApprovalsMu.Unlock()
	st := e.loadGlobalApprovalsState()
	if !reflect.DeepEqual(st.Items[r.Key], r) {
		return nil
	}
	r.NeedsPatch = false
	st.Items[r.Key] = r
	return e.saveGlobalApprovalsState(st)
}

func sameOptions(a, b globalApprovalRecord) bool {
	if len(a.OptionDetails) != len(b.OptionDetails) {
		return false
	}
	for _, opt := range a.OptionDetails {
		if !slices.Contains(b.OptionDetails, opt) {
			return false
		}
	}
	return len(a.OptionDetails) > 0
}

type decisionBlocked string

func (d decisionBlocked) Error() string { return reasonNotice(string(d)) }
func (d decisionBlocked) Unwrap() error { return errSupervisorUnavailable }

func (e *Engine) submitDecision(ctx context.Context, r globalApprovalRecord, value string) error {
	api, ok := e.persona.(decisionAPI)
	if !ok || r.Kind != "task_need" || r.NeedsPatch || r.DegradeReason != "" || r.AlreadySubmitted ||
		r.RequiresClientClick || !r.SupervisorTargetVerified || r.CardMsgID == "" || !slices.Contains(r.Options, value) {
		return errSupervisorUnavailable
	}
	tasks, err := api.ListTasks(ctx)
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if t.ID != r.TaskID {
			continue
		}
		d, err := api.GetTask(ctx, t.ID)
		if err != nil {
			return err
		}
		ixs, err := e.persona.ListInteractions(ctx)
		if err != nil {
			return err
		}
		live, x := taskDecision(t, d, ixs, func() ([]persona.SessionSummary, error) { return api.ListAllSessions(ctx) }, e.now())
		if sameRound(r, x) && live.DegradeReason != "" {
			return decisionBlocked(live.DegradeReason)
		}
		if !sameRound(r, x) || !sameOptions(r, live) || !live.SupervisorTargetVerified ||
			r.SupervisorSessionID != live.SupervisorSessionID || r.SupervisorMachineID != live.SupervisorMachineID ||
			!slices.Contains(live.Options, value) {
			return errSupervisorUnavailable
		}
		e.globalApprovalsMu.Lock()
		defer e.globalApprovalsMu.Unlock()
		st := e.loadGlobalApprovalsState()
		if !reflect.DeepEqual(st.Items[r.Key], r) || persona.ResolveLiveTaskAsk(t, d, e.now()).Reason != "" {
			return errors.New("拍板状态已变化，请查看原卡")
		}
		_, anchor, _ := strings.Cut(r.Key, "@")
		sum := sha256.Sum256([]byte(fmt.Sprintf("%q/%q/%q", r.TaskID, anchor, value)))
		text := fmt.Sprintf("我在飞书确认卡上对任务「%s」选择了：%s。请按此决定直接推进，无需再发确认卡。", r.TaskTitle, value)
		// Reserve the action on disk before writing. A failed reservation must issue zero POSTs.
		original := r
		r.Round, r.Since = x.Token, x.Since
		r.SupervisorTargetVerified = false
		r.AlreadySubmitted, r.SubmittedAt = true, e.now()
		r.NeedsPatch = true
		st.Items[r.Key] = r
		if err = e.saveGlobalApprovalsState(st); err != nil {
			return err
		}
		if _, err = api.SendMessageDetailed(ctx, r.SupervisorMachineID, r.SupervisorSessionID, text, fmt.Sprintf("lark-taskask-%x", sum[:16])); err != nil {
			// Release only on a definite rejection. Timeouts, conflicts, malformed
			// receipts and transport errors may follow a successful upstream write.
			var apiErr *persona.APIError
			if errors.As(err, &apiErr) && (apiErr.Kind == persona.ErrKindHTTP4xx || apiErr.Kind == persona.ErrKindAuth) {
				switch apiErr.StatusCode {
				case 400, 401, 403, 404, 405, 410, 422:
					st.Items[r.Key] = original
					return errors.Join(err, e.saveGlobalApprovalsState(st))
				}
			}
			return err
		}
		r.ChoiceHash = fmt.Sprintf("%x", sum[:16])
		st.Items[r.Key] = r
		return e.saveGlobalApprovalsState(st)
	}
	return errSupervisorUnavailable
}
