// Author: xiaolicheng
package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// safeAuditRef hashes an arbitrary upstream identifier into a fixed 12-hex-char token
// so audit records stay correlatable without ever writing raw upstream IDs or free text.
func safeAuditRef(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "empty"
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:6])
}

func approvalRefKind(qid string) string {
	q := strings.TrimSpace(qid)
	switch {
	case strings.HasPrefix(q, "plan:"):
		return "plan"
	case strings.HasPrefix(q, "taskask:"):
		return "taskask"
	case strings.HasPrefix(q, "taskneed:"):
		return "taskneed"
	case strings.HasPrefix(q, "ix:"):
		return "interaction"
	case q != "":
		return "interaction"
	default:
		return "other"
	}
}

func sanitizePollSource(source string) string {
	switch strings.TrimSpace(source) {
	case "ListInteractions", "ListTasks", "GetTask", "ListSessions",
		"ListTaskPlans(global)", "ListTaskPlans(conversation)", "ListTaskPlans(turn)", "ListTaskPlans(wait)",
		"StartTaskPlan(turn)", "DismissTaskPlan(turn)", "ResolveInteraction(turn)",
		"SendApprovalCard", "PatchCard(external)",
		"syncGlobalPersonaApprovals", "handlePendingPlans", "askOwner":
		return strings.TrimSpace(source)
	default:
		return "unknown"
	}
}

func safeInteractionKind(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "question", "permission", "plan", "screen", "elicitation":
		return strings.ToLower(strings.TrimSpace(kind))
	default:
		return "other"
	}
}

func formatSafeApprovalFailureReason(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, errLegacyTaskNeedClientClick) {
		return "该旧版待拍板记录或权限确认项需在 Persona 客户端处理，请打开 Persona 客户端完成确认"
	}
	if errors.Is(err, errSupervisorUnavailable) {
		return errSupervisorUnavailable.Error()
	}
	if errors.Is(err, errScreenOptionUnmatched) {
		return errScreenOptionUnmatched.Error()
	}
	if errors.Is(err, errUnsupportedInteractionKind) {
		return errUnsupportedInteractionKind.Error()
	}
	if errors.Is(err, errDesktopClientClickRequired) {
		return errDesktopClientClickRequired.Error()
	}
	if errors.Is(err, errFormIncomplete) {
		return errFormIncomplete.Error()
	}
	if errors.Is(err, errFormOtherMissingNote) {
		return errFormOtherMissingNote.Error()
	}
	if errors.Is(err, persona.ErrInteractionQueued) {
		return "Persona 已接收回答但处于排队等待态，尚未写入原客户端，请回客户端确认"
	}
	if errors.Is(err, persona.ErrInteractionAlreadyHandled) {
		return "该确认项已在 Persona 客户端处理"
	}
	if errors.Is(err, persona.ErrInteractionConflict) {
		return "该确认项状态冲突或正被原客户端占用，请在客户端核对"
	}
	if errors.Is(err, persona.ErrPlanStillPending) {
		return "该计划仍处于待启动状态（可能发生短暂冲突），请直接点击按钮重试"
	}
	if errors.Is(err, persona.ErrPlanStateConflict) {
		return "该计划已在 Persona 客户端进入相反终态，请以客户端状态为准"
	}
	if errors.Is(err, persona.ErrPlanAlreadyHandled) {
		return "该计划已在 Persona 客户端处理"
	}
	kind, code := persona.ClassifyError(err)
	switch kind {
	case persona.ErrKindAuth:
		return "Persona 鉴权失败，请检查令牌配置"
	case persona.ErrKindHTTP4xx, persona.ErrKindHTTP5xx:
		if code > 0 {
			return fmt.Sprintf("Persona 服务返回错误（HTTP %d）", code)
		}
		return fmt.Sprintf("Persona 服务返回错误（%s）", kind)
	case persona.ErrKindTimeout:
		return "连接 Persona 超时，请稍后重试"
	case persona.ErrKindCanceled:
		return "操作已取消"
	case persona.ErrKindNetwork:
		return "连接 Persona 网络异常，请稍后重试"
	case persona.ErrKindConflict:
		return "状态已变更，请在 Persona 客户端核对"
	case persona.ErrKindDecodeSchema:
		return "Persona 响应结构异常，请在客户端核对"
	default:
		return "Persona 写回失败，请稍后重试或在 Persona 客户端确认"
	}
}

func (e *Engine) auditGlobalApprovalError(qid string, err error) {
	if e.store == nil || err == nil {
		return
	}
	kind, code := persona.ClassifyError(err)
	msg := fmt.Sprintf("飞书回写 Persona 确认项失败（type=%s ref=%s kind=%s）", approvalRefKind(qid), safeAuditRef(qid), kind)
	if code > 0 {
		msg = fmt.Sprintf("飞书回写 Persona 确认项失败（type=%s ref=%s kind=%s status=%d）", approvalRefKind(qid), safeAuditRef(qid), kind, code)
	}
	_ = e.store.AddAudit("global_approval_error", msg)
}

type formattedApproval struct {
	title           string
	subtitle        string
	template        string
	tag             *cards.HeaderTag
	contextMeta     string
	body            string
	preview         string
	questionKey     string
	deadline        string
	options         []cards.ApprovalOption
	questions       []cards.ApprovalQuestion
	isForm          bool
	readOnlyOptions []string
	clientTarget    string
}

type approvalPatchContext struct {
	contextMeta   string
	promptSummary string
	deadline      string
	options       []cards.ApprovalOption
	questions     []cards.ApprovalQuestion
	isForm        bool
	multiChoices  []cards.AnsweredChoiceItem
	customNote    string
	clientTarget  string
	sessionURL    string
	sourceLabel   string
	recordedAt    time.Time
}

func optionValues(opts []cards.ApprovalOption) []string {
	if len(opts) == 0 {
		return nil
	}
	out := make([]string, 0, len(opts))
	for _, o := range opts {
		v := strings.TrimSpace(o.Value)
		if v == "" {
			v = strings.TrimSpace(o.Label)
		}
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func resolveStructuredOptions(details []cards.ApprovalOption, fallbackLabels []string) []cards.ApprovalOption {
	if len(details) > 0 {
		return cards.NormalizeApprovalOptions(details)
	}
	return cards.OptionsFromStrings(fallbackLabels)
}

func formatDeadlineHint(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Local().Format("01/02 15:04") + " 前有效"
		}
	}
	return ""
}

func interactionContextMetaLine(ix persona.Interaction) string {
	var parts []string
	if t := strings.TrimSpace(ix.TaskTitle); t != "" {
		parts = append(parts, "任务："+clipRunes(redact.Text(t), 48))
	}
	if s := strings.TrimSpace(ix.SessionTitle); s != "" && !strings.EqualFold(s, strings.TrimSpace(ix.TaskTitle)) {
		parts = append(parts, "会话："+clipRunes(redact.Text(s), 44))
	}
	if c := strings.TrimSpace(ix.CWD); c != "" {
		parts = append(parts, "目录："+cwdDisplayName(c))
	}
	return strings.Join(parts, " · ")
}

func persistPromptSummary(body string) string {
	return clipRunes(strings.TrimSpace(redact.Text(body)), 1800)
}

func (e *Engine) patchApprovalWritebackFailure(ctx context.Context, patchMsgID, qid, label string, retryOpts []string, pctx approvalPatchContext, err error) {
	if e.commandBot == nil || strings.TrimSpace(patchMsgID) == "" {
		return
	}
	safeReason := formatSafeApprovalFailureReason(err)
	opts := resolveStructuredOptions(pctx.options, retryOpts)
	var errCard map[string]any
	if errors.Is(err, errLegacyTaskNeedClientClick) {
		errCard = cards.ClientHandoffCardWithSpec(cards.ClientHandoffCardSpec{
			Title:           "需在 Persona 客户端处理",
			Subtitle:        "该旧版待拍板记录需回 Persona 客户端处理",
			Template:        "orange",
			Tag:             &cards.HeaderTag{Text: "需回 Persona", Color: "orange"},
			QuestionID:      qid,
			ContextMeta:     pctx.contextMeta,
			Preview:         fmt.Sprintf("**你的选择**：%s", label),
			ReasonNotice:    "该旧版持久化待拍板记录无法在飞书直接回写，请打开 **Persona 客户端 → 待你处理** 完成确认。",
			FocusClient:     "persona",
			FocusButtonText: "在 Mac 打开 Persona",
			SessionURL:      pctx.sessionURL,
			URLButtonText:   "打开 Persona 会话页",
		})
	} else if pctx.isForm && len(pctx.questions) > 0 && !errors.Is(err, errSupervisorUnavailable) {
		banner := fmt.Sprintf("⚠️ **提交未成功，表单已保留可直接修改后重提**\n- **原因**：%s", safeReason)
		errCard = cards.ApprovalFormCardWithSpec(cards.ApprovalFormCardSpec{
			Title:       "拍板提交失败 · 请修改重试",
			Subtitle:    "回写未成功 · 请核对后重新点击提交",
			Template:    "red",
			Tag:         &cards.HeaderTag{Text: "请重试", Color: "red"},
			QuestionID:  qid,
			ContextMeta: pctx.contextMeta,
			Deadline:    pctx.deadline,
			Questions:   pctx.questions,
			ErrorBanner: banner,
		})
	} else if len(opts) > 0 && !errors.Is(err, errSupervisorUnavailable) {
		errBody := fmt.Sprintf("⚠️ **回写失败，可直接重新点击下方按钮重试**（或在 Persona 客户端确认）\n\n- **你的选择**：%s\n- **失败原因**：%s", label, safeReason)
		if ps := strings.TrimSpace(pctx.promptSummary); ps != "" {
			errBody += "\n\n---\n\n" + clipRunes(ps, 1200)
		}
		errCard = cards.ApprovalCardWithSpec(cards.ApprovalCardSpec{
			Title:       "拍板回写失败 · 请点击重试",
			Subtitle:    "回写未成功 · 选项已保留，可直接重试",
			Template:    "red",
			Tag:         &cards.HeaderTag{Text: "请重试", Color: "red"},
			QuestionID:  qid,
			ContextMeta: pctx.contextMeta,
			Body:        errBody,
			Options:     opts,
		})
	} else {
		errCard = cards.TaskAlertCard("拍板回写失败 · 请重试或在 Persona 确认", "warn", []string{
			fmt.Sprintf("**你的选择**：%s", label),
			fmt.Sprintf("**失败原因**：%s", safeReason),
		}, "")
	}
	_ = e.commandBot.PatchCard(ctx, patchMsgID, errCard)
}

// finalizeApprovalCardPatch applies the final card state according to the real Persona writeback outcome:
//   - nil: green confirmed card
//   - ErrPlanAlreadyHandled: neutral already-handled card (returns nil)
//   - ErrPlanStateConflict: neutral conflict notice card (returns writeErr; never lies green)
//   - other error: sanitized audit + red retry card retaining real buttons (returns writeErr)
func (e *Engine) finalizeApprovalCardPatch(ctx context.Context, patchMsgID, baseTitle, qid, label string, retryOpts []string, writeErr error) error {
	return e.finalizeApprovalCardPatchWithContext(ctx, patchMsgID, baseTitle, qid, label, retryOpts, approvalPatchContext{}, writeErr)
}

func normalizeResolvedPatchKey(qid string) string {
	k := strings.TrimSpace(qid)
	if strings.HasPrefix(k, "ix:") {
		return strings.TrimSpace(strings.TrimPrefix(k, "ix:"))
	}
	return k
}

func (e *Engine) effectivePatchRetryDelay() time.Duration {
	if e.patchRetryDelay > 0 {
		return e.patchRetryDelay
	}
	return defaultPatchRetryDelay
}

func (e *Engine) clearPendingResolvedPatchLocked(qid string) {
	if len(e.pendingResolvedPatches) == 0 {
		return
	}
	raw := strings.TrimSpace(qid)
	norm := normalizeResolvedPatchKey(raw)
	delete(e.pendingResolvedPatches, raw)
	delete(e.pendingResolvedPatches, norm)
	if norm != "" {
		delete(e.pendingResolvedPatches, "ix:"+norm)
	}
}

func (e *Engine) recordPendingResolvedPatch(qid, patchMsgID string, card map[string]any, now time.Time) {
	key := normalizeResolvedPatchKey(qid)
	if key == "" {
		key = "msg:" + strings.TrimSpace(patchMsgID)
	}
	if key == "msg:" || strings.TrimSpace(patchMsgID) == "" || card == nil {
		return
	}
	if now.IsZero() {
		now = e.now()
	}
	e.mu.Lock()
	if e.pendingResolvedPatches == nil {
		e.pendingResolvedPatches = map[string]pendingResolvedCardPatch{}
	}
	e.pruneRecentlyResolvedLocked(now)
	prev := e.pendingResolvedPatches[key]
	attempts := prev.attempts + 1
	if attempts < 1 {
		attempts = 1
	}
	e.pendingResolvedPatches[key] = pendingResolvedCardPatch{
		msgID:    strings.TrimSpace(patchMsgID),
		card:     card,
		queuedAt: now,
		attempts: attempts,
	}
	e.mu.Unlock()
}

// patchAnsweredCardReliable applies the terminal answered/closed card patch with one immediate
// retry on transient errors, and enqueues the card for click-triggered & background recovery if it still fails.
func (e *Engine) patchAnsweredCardReliable(ctx context.Context, qid, patchMsgID string, card map[string]any) {
	mid := strings.TrimSpace(patchMsgID)
	if e.commandBot == nil || mid == "" || card == nil {
		return
	}
	err := e.commandBot.PatchCard(ctx, mid, card)
	if err == nil {
		e.mu.Lock()
		e.clearPendingResolvedPatchLocked(qid)
		e.mu.Unlock()
		return
	}
	if isPermanentLarkMessageGoneError(err) {
		e.mu.Lock()
		e.clearPendingResolvedPatchLocked(qid)
		e.mu.Unlock()
		return
	}
	if ctx.Err() == nil {
		delay := e.effectivePatchRetryDelay()
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
			if retryErr := e.commandBot.PatchCard(ctx, mid, card); retryErr == nil {
				e.mu.Lock()
				e.clearPendingResolvedPatchLocked(qid)
				e.mu.Unlock()
				return
			} else {
				err = retryErr
			}
		}
	}
	if isPermanentLarkMessageGoneError(err) {
		e.mu.Lock()
		e.clearPendingResolvedPatchLocked(qid)
		e.mu.Unlock()
		return
	}
	e.recordPendingResolvedPatch(qid, mid, card, e.now())
	safeErr := redact.Text(err.Error())
	fmt.Fprintf(os.Stderr, "[bridge] card patch failed after writeback (ref=%s msg=%s), queued for retry: %s\n", safeAuditRef(qid), mid, safeErr)
	if e.store != nil {
		_ = e.store.AddAudit("card_patch_retry_pending", fmt.Sprintf("飞书回写成功但刷新卡片失败，已加入自动补刷队列（type=%s ref=%s）", approvalRefKind(qid), safeAuditRef(qid)))
	}
}

// retryPendingResolvedPatchForQID attempts to recover a previously failed terminal PatchCard
// when the owner clicks the stale Feishu card again inside the recentlyResolved deduplication window.
func (e *Engine) retryPendingResolvedPatchForQID(ctx context.Context, qid, fallbackMsgID string) bool {
	if e.commandBot == nil {
		return false
	}
	now := e.now()
	raw := strings.TrimSpace(qid)
	norm := normalizeResolvedPatchKey(raw)

	var (
		matchedKey string
		rec        pendingResolvedCardPatch
		found      bool
	)
	e.mu.Lock()
	e.pruneRecentlyResolvedLocked(now)
	for _, cand := range []string{norm, raw, "ix:" + norm} {
		if cand == "" {
			continue
		}
		if p, ok := e.pendingResolvedPatches[cand]; ok {
			if p.inFlight {
				e.mu.Unlock()
				return true
			}
			p.inFlight = true
			e.pendingResolvedPatches[cand] = p
			matchedKey = cand
			rec = p
			found = true
			break
		}
	}
	e.mu.Unlock()
	if !found {
		return false
	}

	mid := strings.TrimSpace(rec.msgID)
	if mid == "" {
		mid = strings.TrimSpace(fallbackMsgID)
	}
	if mid == "" || rec.card == nil {
		e.mu.Lock()
		delete(e.pendingResolvedPatches, matchedKey)
		e.mu.Unlock()
		return false
	}

	patchCtx, patchCancel := context.WithTimeout(ctx, defaultCardPatchTimeout)
	defer patchCancel()
	err := e.commandBot.PatchCard(patchCtx, mid, rec.card)
	if err == nil {
		nowDone := e.now()
		e.mu.Lock()
		e.clearPendingResolvedPatchLocked(matchedKey)
		if e.recentlyResolved == nil {
			e.recentlyResolved = map[string]time.Time{}
		}
		e.pruneRecentlyResolvedLocked(nowDone)
		if matchedKey != "" {
			e.recentlyResolved[matchedKey] = nowDone
		}
		if raw != "" {
			e.recentlyResolved[raw] = nowDone
		}
		e.mu.Unlock()
		if e.store != nil {
			_ = e.store.AddAudit("card_patch_recovered", fmt.Sprintf("已补刷飞书已确认卡片（type=%s ref=%s）", approvalRefKind(qid), safeAuditRef(qid)))
		}
		return true
	}
	e.mu.Lock()
	if cur, ok := e.pendingResolvedPatches[matchedKey]; ok {
		cur.inFlight = false
		cur.attempts++
		if isPermanentLarkMessageGoneError(err) || cur.attempts >= maxResolvedPatchRetries {
			delete(e.pendingResolvedPatches, matchedKey)
		} else {
			e.pendingResolvedPatches[matchedKey] = cur
		}
	}
	e.mu.Unlock()
	fmt.Fprintf(os.Stderr, "[bridge] card patch retry still failed (ref=%s msg=%s): %s\n", safeAuditRef(qid), mid, redact.Text(err.Error()))
	return true
}

// retryAllPendingResolvedPatches drains any cards whose writeback succeeded but terminal PatchCard failed,
// skipping keys currently in-flight under resolvingQIDs to prevent concurrent double-patching.
func (e *Engine) retryAllPendingResolvedPatches(ctx context.Context, now time.Time) {
	if e.commandBot == nil {
		return
	}
	if now.IsZero() {
		now = e.now()
	}
	type item struct {
		key string
		rec pendingResolvedCardPatch
	}
	var batch []item
	e.mu.Lock()
	e.pruneRecentlyResolvedLocked(now)
	for k, rec := range e.pendingResolvedPatches {
		if rec.inFlight || e.resolvingQIDs[k] || e.resolvingQIDs["ix:"+k] {
			continue
		}
		batch = append(batch, item{key: k, rec: rec})
	}
	e.mu.Unlock()

	for _, it := range batch {
		if ctx.Err() != nil {
			return
		}
		e.mu.Lock()
		if e.resolvingQIDs == nil {
			e.resolvingQIDs = map[string]bool{}
		}
		if e.resolvingQIDs[it.key] || e.resolvingQIDs["ix:"+it.key] {
			e.mu.Unlock()
			continue
		}
		if _, stillPending := e.pendingResolvedPatches[it.key]; !stillPending {
			e.mu.Unlock()
			continue
		}
		e.resolvingQIDs[it.key] = true
		e.mu.Unlock()

		e.retryPendingResolvedPatchForQID(ctx, it.key, it.rec.msgID)
		e.clearResolvingQID(it.key)
	}
}

func (e *Engine) finalizeApprovalCardPatchWithContext(ctx context.Context, patchMsgID, baseTitle, qid, label string, retryOpts []string, pctx approvalPatchContext, writeErr error) error {
	if baseTitle == "" {
		baseTitle = "请你决定"
	}
	if errors.Is(writeErr, persona.ErrPlanAlreadyHandled) || errors.Is(writeErr, persona.ErrInteractionAlreadyHandled) {
		if e.commandBot != nil && patchMsgID != "" {
			notice := "该计划已在 Persona 客户端处理，本次操作已自动收口（无需重复操作）。"
			if errors.Is(writeErr, persona.ErrInteractionAlreadyHandled) {
				notice = "该确认项已在 Persona 客户端处理，本次操作已自动收口（无需重复操作）。"
			}
			e.patchAnsweredCardReliable(ctx, qid, patchMsgID, cards.TaskAlertCard(baseTitle+" · 已在其他端处理", "warn", []string{
				notice,
			}, ""))
		}
		return nil
	}
	if errors.Is(writeErr, persona.ErrInteractionQueued) {
		e.auditGlobalApprovalError(qid, writeErr)
		if e.commandBot != nil && patchMsgID != "" {
			target := NormalizeClientTarget(pctx.clientTarget)
			if target == "" {
				target = "codex"
			}
			preview := pctx.promptSummary
			if strings.TrimSpace(label) != "" {
				preview = fmt.Sprintf("**你的选择**：%s", label)
			}
			_ = e.commandBot.PatchCard(ctx, patchMsgID, cards.ClientHandoffCardWithSpec(cards.ClientHandoffCardSpec{
				Title:           baseTitle,
				Subtitle:        "回答处于排队未送达态 · 请回原客户端点选",
				Template:        "orange",
				Tag:             &cards.HeaderTag{Text: "需回客户端", Color: "orange"},
				QuestionID:      qid,
				ContextMeta:     pctx.contextMeta,
				Preview:         preview,
				DetailBody:      pctx.promptSummary,
				ReasonNotice:    "Persona 已接收回答但未能直接写入原桌面客户端（处于排队等待态）。请直接回到 **Codex / 原客户端** 点选确认，处理后本卡片会自动同步为已处理。",
				FocusClient:     target,
				FocusButtonText: focusButtonLabelForClient(target),
				SessionURL:      pctx.sessionURL,
				URLButtonText:   "打开 Persona 会话页",
			}))
		}
		return writeErr
	}
	if errors.Is(writeErr, errDesktopClientClickRequired) {
		e.auditGlobalApprovalError(qid, writeErr)
		if e.commandBot != nil && patchMsgID != "" {
			target := NormalizeClientTarget(pctx.clientTarget)
			if target == "" {
				target = "persona"
			}
			_ = e.commandBot.PatchCard(ctx, patchMsgID, cards.ClientHandoffCardWithSpec(cards.ClientHandoffCardSpec{
				Title:           baseTitle,
				Subtitle:        "桌面端原生弹窗无法从飞书直接回写 · 请回原客户端处理",
				Template:        "orange",
				Tag:             clientHandoffHeaderTag(target, false),
				QuestionID:      qid,
				ContextMeta:     pctx.contextMeta,
				Preview:         clipRunes(strings.TrimSpace(pctx.promptSummary), 220),
				DetailBody:      pctx.promptSummary,
				ReasonNotice:    "该交互属于桌面客户端原生弹窗，无法通过飞书按钮直接回写。请回到 **" + ClientTargetDisplayName(target) + "** 完成确认，处理后本卡片会自动同步为已处理。",
				FocusClient:     target,
				FocusButtonText: focusButtonLabelForClient(target),
				SessionURL:      pctx.sessionURL,
				URLButtonText:   "打开 Persona 会话页",
			}))
		}
		return writeErr
	}
	if errors.Is(writeErr, persona.ErrPlanStateConflict) {
		e.auditGlobalApprovalError(qid, writeErr)
		if e.commandBot != nil && patchMsgID != "" {
			_ = e.commandBot.PatchCard(ctx, patchMsgID, cards.TaskAlertCard(baseTitle+" · 状态已变更", "warn", []string{
				"该计划已在 Persona 客户端进入相反终态，本次操作未生效，请以 Persona 客户端为准。",
			}, ""))
		}
		return writeErr
	}
	if writeErr != nil {
		e.auditGlobalApprovalError(qid, writeErr)
		if e.commandBot != nil && patchMsgID != "" {
			e.patchApprovalWritebackFailure(ctx, patchMsgID, qid, label, retryOpts, pctx, writeErr)
		}
		return writeErr
	}
	if e.commandBot != nil && patchMsgID != "" && (label != "" || len(pctx.multiChoices) > 0) {
		recordedAt := pctx.recordedAt
		if recordedAt.IsZero() {
			recordedAt = e.now()
		}
		srcLabel := strings.TrimSpace(pctx.sourceLabel)
		if srcLabel == "" {
			if len(pctx.multiChoices) > 0 {
				srcLabel = "Lark 表单"
			} else {
				srcLabel = "Lark 卡片"
			}
		}
		if len(pctx.multiChoices) > 0 {
			e.patchAnsweredCardReliable(ctx, qid, patchMsgID, cards.AnsweredCardWithSpec(cards.AnsweredCardSpec{
				Title:         baseTitle,
				MultiChoices:  pctx.multiChoices,
				CustomNote:    pctx.customNote,
				ContextMeta:   pctx.contextMeta,
				PromptSummary: pctx.promptSummary,
				SourceLabel:   srcLabel,
				RecordedAt:    recordedAt,
			}))
		} else {
			opts := resolveStructuredOptions(pctx.options, retryOpts)
			optKey, matchedTitle, matchedDesc, matched := cards.MatchApprovalOption(opts, label)
			choiceText := label
			if matched && matchedTitle != "" {
				choiceText = matchedTitle
			}
			e.patchAnsweredCardReliable(ctx, qid, patchMsgID, cards.AnsweredCardWithSpec(cards.AnsweredCardSpec{
				Title:             baseTitle,
				Choice:            choiceText,
				ChoiceDescription: matchedDesc,
				OptionKey:         optKey,
				CustomNote:        pctx.customNote,
				ContextMeta:       pctx.contextMeta,
				PromptSummary:     pctx.promptSummary,
				SourceLabel:       srcLabel,
				RecordedAt:        recordedAt,
			}))
		}
	}
	return nil
}

// refinePlanConflictError verifies a 404/409 ErrPlanAlreadyHandled or ErrPlanStillPending against
// the owning conversation's task-plan list when available, distinguishing idempotent success,
// contradictory terminal states, and retryable still-pending conflicts.
func (e *Engine) refinePlanConflictError(ctx context.Context, convID, planID string, wantStart bool, err error) error {
	if (!errors.Is(err, persona.ErrPlanAlreadyHandled) && !errors.Is(err, persona.ErrPlanStillPending)) || e.persona == nil {
		return err
	}
	cid := strings.TrimSpace(convID)
	if cid == "" {
		return err
	}
	plans, lErr := e.persona.ListTaskPlans(ctx, cid)
	if lErr != nil {
		return err
	}
	plans = dedupeAndMergePlans(plans)
	_, statusCode := persona.ClassifyError(err)
	for _, pl := range plans {
		if pl.ResolvedID() != planID {
			continue
		}
		if wantStart {
			if pl.IsClosed() {
				return &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: statusCode, Cause: persona.ErrPlanStateConflict}
			}
			if pl.HasStartedOrTerminalEvidence() {
				return nil
			}
			if pl.NeedsStartApproval() {
				return &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: statusCode, Cause: persona.ErrPlanStillPending}
			}
		} else {
			if pl.IsClosed() {
				return nil
			}
			if pl.HasStartedOrTerminalEvidence() {
				return &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: statusCode, Cause: persona.ErrPlanStateConflict}
			}
			if pl.NeedsStartApproval() {
				return &persona.APIError{Kind: persona.ErrKindConflict, StatusCode: statusCode, Cause: persona.ErrPlanStillPending}
			}
		}
	}
	return err
}

func maxSkippedMalformedInBatch(plans []persona.TaskPlan) int {
	maxSkipped := 0
	for _, pl := range plans {
		if pl.SkippedMalformedInBatch > maxSkipped {
			maxSkipped = pl.SkippedMalformedInBatch
		}
	}
	return maxSkipped
}

// recordMalformedPlanSkippedDiagnostic logs a rate-limited, strictly sanitized diagnostic when
// ListTaskPlans skipped one or more malformed sibling entries without aborting valid entries.
func (e *Engine) recordMalformedPlanSkippedDiagnostic(source string, skipped, valid int, now time.Time) {
	if skipped <= 0 {
		return
	}
	if now.IsZero() {
		now = e.now()
	}
	safeSource := sanitizePollSource(source)
	throttleKey := "plan_schema:" + safeSource + ":malformed_item_skipped"

	e.mu.Lock()
	if e.pollErrLastLogged == nil {
		e.pollErrLastLogged = map[string]time.Time{}
	}
	if last, ok := e.pollErrLastLogged[throttleKey]; ok && now.Sub(last) < pollErrorLogCooldown {
		e.mu.Unlock()
		return
	}
	e.pollErrLastLogged[throttleKey] = now
	e.mu.Unlock()

	msg := fmt.Sprintf("Persona 计划结构诊断（source=%s kind=malformed_item_skipped skipped=%d valid=%d）",
		safeSource, skipped, valid)
	if e.store != nil {
		_ = e.store.AddAudit("global_plan_schema_diag", msg)
	}
	fmt.Fprintf(os.Stderr, "[bridge] %s\n", msg)
}

func isPermanentLarkMessageGoneError(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	if strings.Contains(low, "230001") && strings.Contains(low, "message") {
		return true
	}
	for _, marker := range []string{
		"230011",
		"231003",
		"230072",
		"not found",
		"does not exist",
		"withdrawn",
		"recalled",
		"deleted",
		"消息不存在",
		"消息已撤回",
		"消息已被撤回",
		"消息已删除",
	} {
		if strings.Contains(low, marker) {
			return true
		}
	}
	return false
}

func isTransientGetTaskError(err error) bool {
	if err == nil {
		return false
	}
	kind, code := persona.ClassifyError(err)
	switch kind {
	case persona.ErrKindNetwork, persona.ErrKindTimeout, persona.ErrKindCanceled, persona.ErrKindHTTP5xx:
		return true
	case persona.ErrKindHTTP4xx:
		return code == http.StatusTooManyRequests || code == http.StatusRequestTimeout
	default:
		return false
	}
}

// recordGlobalPollError logs a strictly sanitized, fixed-cardinality diagnostic entry (no upstream free text)
// rate-limited per (fixed source, fixed error classification) over pollErrorLogCooldown.
func (e *Engine) recordGlobalPollError(source string, err error, now time.Time) {
	if err == nil {
		return
	}
	if now.IsZero() {
		now = e.now()
	}
	safeSource := sanitizePollSource(source)
	kind, statusCode := persona.ClassifyError(err)
	if kind == "" {
		kind = persona.ErrKindUnknown
	}
	throttleKey := "poll_err:" + safeSource + ":" + string(kind)

	e.mu.Lock()
	if e.pollErrLastLogged == nil {
		e.pollErrLastLogged = map[string]time.Time{}
	}
	if last, ok := e.pollErrLastLogged[throttleKey]; ok && now.Sub(last) < pollErrorLogCooldown {
		e.mu.Unlock()
		return
	}
	e.pollErrLastLogged[throttleKey] = now
	e.mu.Unlock()

	msg := fmt.Sprintf("Persona 后台审批轮询失败（source=%s kind=%s）", safeSource, kind)
	if statusCode > 0 {
		msg = fmt.Sprintf("Persona 后台审批轮询失败（source=%s kind=%s status=%d）", safeSource, kind, statusCode)
	}
	if e.store != nil {
		_ = e.store.AddAudit("global_approval_poll_error", msg)
	}
	fmt.Fprintf(os.Stderr, "[bridge] %s\n", msg)
}

// recordPlanSchemaDiagnostic logs a strictly sanitized schema diagnostic containing ONLY fixed
// categories, numeric counts, and whitelisted field names (never raw unknown state strings or unknown keys).
func (e *Engine) recordPlanSchemaDiagnostic(source string, pl persona.TaskPlan, now time.Time) {
	if now.IsZero() {
		now = e.now()
	}
	safeSource := sanitizePollSource(source)
	diagKind := "unknown_state"
	if pl.ResolvedID() == "" {
		diagKind = "missing_id"
	} else if pl.ResolvedState() == "" {
		diagKind = "missing_state"
	}
	throttleKey := "plan_schema:" + safeSource + ":" + diagKind

	e.mu.Lock()
	if e.pollErrLastLogged == nil {
		e.pollErrLastLogged = map[string]time.Time{}
	}
	if last, ok := e.pollErrLastLogged[throttleKey]; ok && now.Sub(last) < pollErrorLogCooldown {
		e.mu.Unlock()
		return
	}
	e.pollErrLastLogged[throttleKey] = now
	e.mu.Unlock()

	knownKeys := persona.FilterKnownTaskPlanKeys(pl.KnownKeys)
	keysStr := strings.Join(knownKeys, ",")
	if keysStr == "" {
		keysStr = "none"
	}
	msg := fmt.Sprintf("Persona 计划结构诊断（source=%s kind=%s has_id=%v tasks=%d known_keys=[%s] unknown_keys=%d）",
		safeSource, diagKind, pl.ResolvedID() != "", len(pl.Tasks), keysStr, pl.UnknownKeyCount)
	if e.store != nil {
		_ = e.store.AddAudit("global_plan_schema_diag", msg)
	}
	fmt.Fprintf(os.Stderr, "[bridge] %s\n", msg)
}

// formatInteractionPrompt renders a Persona interaction into card title, markdown body, question key, and button options.
func formatInteractionPrompt(ix persona.Interaction) (title, displayPrompt, questionKey string, opts []string) {
	return formatInteractionPromptWithMode(ix, false)
}

func formatInteractionPromptWithMode(ix persona.Interaction, forceClientOnly bool) (title, displayPrompt, questionKey string, opts []string) {
	fa := formatInteractionCardSpec(ix, forceClientOnly)
	body := fa.body
	if fa.contextMeta != "" {
		if body == "" {
			body = fa.contextMeta
		} else {
			body = fa.contextMeta + "\n\n" + body
		}
	}
	return fa.title, body, fa.questionKey, optionValues(fa.options)
}

func formatInteractionCardSpec(ix persona.Interaction, forceClientOnly bool) formattedApproval {
	deadline := formatDeadlineHint(ix.ExpiresAt)
	meta := interactionContextMetaLine(ix)
	fa := formattedApproval{
		title:       "请你决定",
		template:    "blue",
		contextMeta: meta,
		body:        strings.TrimSpace(ix.Summary),
		questionKey: ix.Summary,
		deadline:    deadline,
		options: []cards.ApprovalOption{
			{Label: "允许继续", Value: "允许继续", Recommended: true},
			{Label: "拒绝", Value: "拒绝"},
		},
	}

	if ix.Kind == "permission" {
		fa.title = "操作审批"
		fa.subtitle = "需要你批准后才能继续执行"
		fa.template = "orange"
		fa.tag = &cards.HeaderTag{Text: "待审批", Color: "orange"}
		if fa.body == "" {
			fa.body = strings.TrimSpace(ix.ToolTitle + " " + ix.Command)
		}
		if fa.body == "" && ix.ToolName != "" {
			fa.body = "请求执行工具：" + ix.ToolName
		}
		if ix.Reason != "" && !strings.Contains(fa.body, ix.Reason) {
			fa.body = strings.TrimSpace(fa.body + "\n\n**说明**：" + ix.Reason)
		}
		fa.questionKey = fa.body
		return fa
	}
	if ix.Kind == "plan" {
		fa.title = "执行方案确认"
		fa.subtitle = "请确认执行方案"
		fa.template = "turquoise"
		fa.tag = &cards.HeaderTag{Text: "待确认", Color: "turquoise"}
		if fa.body == "" {
			fa.body = "Agent 提交了执行方案等待确认。"
		}
		fa.questionKey = fa.body
		fa.options = []cards.ApprovalOption{
			{Label: "批准执行", Value: "批准执行", Recommended: true},
			{Label: "拒绝", Value: "拒绝"},
		}
		return fa
	}
	if ix.Kind == "screen" {
		fa.title = "终端确认"
		if t := strings.TrimSpace(ix.TaskTitle); t != "" {
			fa.title = "终端确认 · " + clipTitle(redact.Text(t))
		} else if s := strings.TrimSpace(ix.SessionTitle); s != "" {
			fa.title = "终端确认 · " + clipTitle(redact.Text(s))
		}
		fa.subtitle = "终端正在等待选择"
		fa.template = "orange"
		fa.tag = &cards.HeaderTag{Text: "终端确认", Color: "orange"}
		var sb strings.Builder
		if ix.Dialog != nil {
			if q := strings.TrimSpace(ix.Dialog.Question); q != "" {
				fa.questionKey = q
				sb.WriteString("**" + redact.Text(q) + "**")
			}
			if d := strings.TrimSpace(ix.Dialog.Detail); d != "" {
				if sb.Len() > 0 {
					sb.WriteString("\n\n")
				}
				sb.WriteString(redact.Text(d))
			}
			var selectable []cards.ApprovalOption
			var descLines []string
			hasFreeTextOnly := false
			for _, opt := range ix.Dialog.Options {
				lbl := strings.TrimSpace(opt.Label)
				if lbl == "" {
					lbl = strings.TrimSpace(opt.Key)
				}
				if lbl == "" {
					continue
				}
				det := strings.TrimSpace(opt.Detail)
				if strings.EqualFold(strings.TrimSpace(opt.Kind), "type_something") {
					hasFreeTextOnly = true
				} else if strings.TrimSpace(opt.Key) != "" {
					selectable = append(selectable, cards.ApprovalOption{
						Label:       lbl,
						Description: det,
						Value:       lbl,
					})
				}
				if det != "" {
					descLines = append(descLines, fmt.Sprintf("- **%s**：%s", redact.Text(lbl), redact.Text(det)))
				} else {
					descLines = append(descLines, fmt.Sprintf("- **%s**", redact.Text(lbl)))
				}
			}
			canSelectOnLark := !forceClientOnly && !ix.Secret && !ix.Dialog.Multi && !hasFreeTextOnly && len(selectable) > 0 && len(selectable) <= 4
			if canSelectOnLark {
				fa.options = selectable
			} else {
				fa.options = nil
				fa.readOnlyOptions = descLines
				if q := strings.TrimSpace(ix.Dialog.Question); q != "" {
					fa.preview = "**" + clipRunes(redact.Text(q), 200) + "**"
				}
			}
		} else {
			fa.options = nil
			if tail := tailNonEmptyLines(redact.Text(ix.Screen), 10); tail != "" {
				sb.WriteString("**终端最后输出：**\n```text\n" + clipRunes(tail, 600) + "\n```")
			}
		}
		if sb.Len() == 0 {
			sb.WriteString("后台终端会话出现交互提示，需要确认。")
		}
		fa.body = sb.String()
		return fa
	}
	if ix.Kind == "question" && len(ix.Questions) > 0 {
		q0 := ix.Questions[0]
		fa.title = "请你决定"
		if h, ok := q0["header"].(string); ok && strings.TrimSpace(h) != "" {
			fa.title = "请你决定 · " + strings.TrimSpace(h)
		}
		fa.subtitle = "请选择一项"
		if ix.Reversible != nil && !*ix.Reversible {
			fa.subtitle = "请选择一项 · 不可逆操作需明确确认"
		}
		fa.template = "blue"
		fa.tag = &cards.HeaderTag{Text: "待拍板", Color: "blue"}

		if q, ok := q0["question"].(string); ok && strings.TrimSpace(q) != "" {
			fa.questionKey = strings.TrimSpace(q)
		}
		clientOnly, _ := interactionClientOnlyGuidance(ix)
		if forceClientOnly {
			clientOnly = true
		}
		fa.clientTarget = interactionClientTarget(ix)
		multiQ := len(ix.Questions) > 1

		var sb strings.Builder
		var structuredQs []cards.ApprovalQuestion
		var readOnlyOpts []string
		for idx, qItem := range ix.Questions {
			if idx > 0 && sb.Len() > 0 {
				sb.WriteString("\n\n---\n\n")
			}
			qHeader := ""
			if h, ok := qItem["header"].(string); ok {
				qHeader = strings.TrimSpace(h)
			}
			qText := ""
			if q, ok := qItem["question"].(string); ok {
				qText = strings.TrimSpace(q)
			}
			qBody := ""
			if body, ok := qItem["body"].(string); ok {
				qBody = strings.TrimSpace(body)
			}
			qMulti := isQuestionMultiSelect(qItem)
			if qText != "" {
				if multiQ {
					sb.WriteString(fmt.Sprintf("**问题 %d/%d：%s**", idx+1, len(ix.Questions), qText))
				} else {
					sb.WriteString("**" + qText + "**")
				}
			}
			if qBody != "" {
				if sb.Len() > 0 {
					sb.WriteString("\n\n")
				}
				sb.WriteString(qBody)
			}
			recLabel := ""
			if r, ok := qItem["recommend"].(string); ok {
				recLabel = strings.TrimSpace(r)
			}
			var qOpts []cards.ApprovalOption
			if rawOpts, ok := qItem["options"].([]any); ok && len(rawOpts) > 0 {
				for _, ro := range rawOpts {
					if s, ok := ro.(string); ok && strings.TrimSpace(s) != "" {
						l := strings.TrimSpace(s)
						isRec := recLabel != "" && cards.IsOptionLabelMatch(l, recLabel)
						qOpts = append(qOpts, cards.ApprovalOption{Label: l, Value: l, Recommended: isRec})
						if clientOnly {
							if multiQ {
								readOnlyOpts = append(readOnlyOpts, fmt.Sprintf("- [Q%d] **%s**", idx+1, l))
							} else {
								readOnlyOpts = append(readOnlyOpts, fmt.Sprintf("- **%s**", l))
							}
						}
					} else if m, ok := ro.(map[string]any); ok {
						l := ""
						if s, ok := m["label"].(string); ok && strings.TrimSpace(s) != "" {
							l = strings.TrimSpace(s)
						} else if s, ok := m["text"].(string); ok && strings.TrimSpace(s) != "" {
							l = strings.TrimSpace(s)
						}
						if l != "" {
							d := ""
							if ds, ok := m["description"].(string); ok {
								d = strings.TrimSpace(ds)
							}
							isRec := recLabel != "" && cards.IsOptionLabelMatch(l, recLabel)
							qOpts = append(qOpts, cards.ApprovalOption{
								Label:       l,
								Description: d,
								Recommended: isRec,
								Value:       l,
							})
							if clientOnly {
								prefix := "- "
								if multiQ {
									prefix = fmt.Sprintf("- [Q%d] ", idx+1)
								}
								if d != "" {
									readOnlyOpts = append(readOnlyOpts, fmt.Sprintf("%s**%s**：%s", prefix, l, d))
								} else {
									readOnlyOpts = append(readOnlyOpts, fmt.Sprintf("%s**%s**", prefix, l))
								}
							}
						}
					}
				}
			}
			qKey := qText
			if qKey == "" {
				qKey = strings.TrimSpace(ix.Summary)
			}
			structuredQs = append(structuredQs, cards.ApprovalQuestion{
				Key:         qKey,
				Header:      qHeader,
				Question:    qText,
				Body:        qBody,
				MultiSelect: qMulti,
				Options:     qOpts,
			})
		}

		if sb.Len() > 0 {
			fa.body = sb.String()
		}
		fa.questions = structuredQs
		fa.readOnlyOptions = readOnlyOpts

		if len(structuredQs) > 0 {
			firstQ := strings.TrimSpace(structuredQs[0].Question)
			if firstQ == "" {
				firstQ = strings.TrimSpace(structuredQs[0].Body)
			}
			if multiQ {
				fa.preview = fmt.Sprintf("**共 %d 道待拍板问题**（首题：%s）", len(structuredQs), clipRunes(firstQ, 140))
			} else if firstQ != "" {
				fa.preview = "**" + clipRunes(firstQ, 220) + "**"
			}
		}

		if clientOnly {
			fa.options = nil
			fa.isForm = false
		} else if len(structuredQs) > 1 || structuredQs[0].MultiSelect || len(structuredQs[0].Options) == 0 {
			fa.isForm = true
			fa.options = nil
			if len(structuredQs) > 1 {
				fa.subtitle = fmt.Sprintf("共 %d 题 · 全部选完后一次提交", len(structuredQs))
				fa.tag = &cards.HeaderTag{Text: fmt.Sprintf("共%d题待拍板", len(structuredQs)), Color: "blue"}
			} else if structuredQs[0].MultiSelect {
				fa.subtitle = "支持多选 · 勾选后点击提交"
				fa.tag = &cards.HeaderTag{Text: "多选待拍板", Color: "blue"}
			} else {
				fa.subtitle = "填写决定后点击提交"
			}
		} else {
			fa.options = structuredQs[0].Options
		}
		return fa
	}
	if clientOnly, _ := interactionClientOnlyGuidance(ix); clientOnly || forceClientOnly {
		fa.options = nil
		return fa
	}
	// Unknown interaction kind (e.g. elicitation) with no structured choices: never emit a contextless card with fake buttons.
	if ix.Kind != "question" {
		fa.options = nil
		if strings.TrimSpace(fa.body) == "" {
			kindLabel := strings.TrimSpace(ix.Kind)
			if kindLabel == "" {
				kindLabel = "unknown"
			}
			fa.body = fmt.Sprintf("后台会话收到 `%s` 类型交互请求，请打开 Persona 客户端查看并确认。", kindLabel)
		}
	}
	return fa
}

// formatTaskPlanPrompt renders a pending Persona task plan with concrete subtask titles so the owner can approve safely on mobile.
func formatTaskPlanPrompt(pl persona.TaskPlan) (title, prompt string) {
	fa := formatTaskPlanCardSpec(pl)
	return fa.title, fa.body
}

func formatTaskPlanCardSpec(pl persona.TaskPlan) formattedApproval {
	title := "执行计划待启动"
	if t := strings.TrimSpace(pl.Title); t != "" {
		title = "计划待启动 · " + t
	}
	subtitle := fmt.Sprintf("共 %d 个子任务待启动 · 确认后立即执行", len(pl.Tasks))
	var lines []string
	lines = append(lines, fmt.Sprintf("已生成包含 **%d** 个子任务的执行计划，确认后立即按序开工：", len(pl.Tasks)))
	for i, t := range pl.Tasks {
		if i >= 6 {
			lines = append(lines, fmt.Sprintf("- … 另有 %d 个子任务", len(pl.Tasks)-i))
			break
		}
		tTitle, _ := t["title"].(string)
		if strings.TrimSpace(tTitle) == "" {
			tTitle, _ = t["name"].(string)
		}
		if strings.TrimSpace(tTitle) == "" {
			tTitle, _ = t["summary"].(string)
		}
		if strings.TrimSpace(tTitle) == "" {
			tTitle, _ = t["goal"].(string)
		}
		tTitle = strings.TrimSpace(tTitle)
		if tTitle == "" {
			tTitle = fmt.Sprintf("子任务 #%d", i+1)
		}
		cwd, _ := t["cwd"].(string)
		if strings.TrimSpace(cwd) != "" {
			lines = append(lines, fmt.Sprintf("%d. **%s**（目录：`%s`）", i+1, tTitle, cwdDisplayName(cwd)))
		} else {
			lines = append(lines, fmt.Sprintf("%d. **%s**", i+1, tTitle))
		}
	}
	return formattedApproval{
		title:    title,
		subtitle: subtitle,
		template: "turquoise",
		tag:      &cards.HeaderTag{Text: "待启动", Color: "turquoise"},
		body:     strings.Join(lines, "\n"),
		options: []cards.ApprovalOption{
			{Label: "确认启动（推荐）", Value: "确认启动（推荐）", Recommended: true},
			{Label: "暂不启动", Value: "暂不启动"},
		},
	}
}

func (e *Engine) buildTaskNeedCard(
	ctx context.Context,
	inspector GlobalTaskInspector,
	t persona.TaskSummary,
	targetChat, key, since string,
	now time.Time,
	fetchedTaskDetails map[string]roundTaskDetailFetch,
	cachedSessions *[]persona.SessionSummary,
	hasCachedSessions *bool,
) (globalApprovalRecord, map[string]any, bool) {
	taskTitle := strings.TrimSpace(t.Title)
	if taskTitle == "" {
		taskTitle = t.ID
	}
	cardTitle := "Persona 任务待拍板 · " + taskTitle
	var latestReview *persona.TaskReview

	// Strictly separate writeback target from read-only origin discovery:
	// ONLY accept explicit supervision.supervisor / review.supervisor (or summary explicit supervisor).
	// NEVER fall back to brief.conversation / t.Conversation and NEVER steal an unrelated worker's machine_id.
	supervisorID := t.ExplicitSupervisor()
	machineID := ""

	var detail *persona.TaskDetail
	if fetched, ok := fetchedTaskDetails[t.ID]; ok {
		detail = fetched.detail
	} else {
		d, err := inspector.GetTask(ctx, t.ID)
		if err == nil && d != nil {
			detail = d
			if fetchedTaskDetails != nil {
				fetchedTaskDetails[t.ID] = roundTaskDetailFetch{detail: d}
			}
		} else if err != nil {
			e.recordGlobalPollError("GetTask", err, now)
			if isTransientGetTaskError(err) {
				// Never cache transient GetTask errors or persist a degraded client-only card for the whole round.
				return globalApprovalRecord{}, nil, true
			}
			if fetchedTaskDetails != nil {
				fetchedTaskDetails[t.ID] = roundTaskDetailFetch{detail: nil, err: err}
			}
		}
	}

	if detail != nil {
		if dSup, dMach := detail.ExplicitSupervisorTarget(); dSup != "" {
			supervisorID = dSup
			machineID = dMach
		}
		if detail.Task.Supervision != nil {
			for i := len(detail.Task.Supervision.Reviews) - 1; i >= 0; i-- {
				rv := detail.Task.Supervision.Reviews[i]
				if rv.Verdict == "needs_user" || rv.Headline != "" || len(rv.Options) > 0 {
					cp := rv
					latestReview = &cp
					break
				}
			}
		}
	}

	requiresClientClick := false
	var opts []string
	var optDetails []cards.ApprovalOption
	var optDesc []string
	recLabel := ""
	if latestReview != nil {
		recLabel = strings.TrimSpace(latestReview.Recommend)
		for _, o := range latestReview.Options {
			if o.GrantsExecute {
				requiresClientClick = true
			}
			lbl := strings.TrimSpace(o.Label)
			if lbl == "" {
				continue
			}
			leadsTo := strings.TrimSpace(o.LeadsTo)
			isRec := recLabel != "" && cards.IsOptionLabelMatch(lbl, recLabel)
			opts = append(opts, lbl)
			optDetails = append(optDetails, cards.ApprovalOption{
				Label:       lbl,
				Description: leadsTo,
				Recommended: isRec,
				Value:       lbl,
			})
			if leadsTo != "" {
				optDesc = append(optDesc, fmt.Sprintf("- **%s**：%s", lbl, leadsTo))
			}
		}
	}

	contextMeta := "后台任务：" + clipRunes(redact.Text(taskTitle), 64)
	var bodyLines []string
	if latestReview != nil {
		if h := strings.TrimSpace(latestReview.Headline); h != "" {
			bodyLines = append(bodyLines, "**"+h+"**")
		}
		if r := strings.TrimSpace(latestReview.Reason); r != "" {
			bodyLines = append(bodyLines, fmt.Sprintf("**原因**：%s", r))
		}
		if c := strings.TrimSpace(latestReview.CostOfWaiting); c != "" {
			bodyLines = append(bodyLines, fmt.Sprintf("**等待影响**：%s", c))
		}
	} else {
		bodyLines = append(bodyLines, "该后台任务已进入「待你处理」状态，需要你拍板后才能继续推进。")
	}

	// Verify or resolve supervisor machine ownership strictly matching supervisorID via Persona sessions.
	if !requiresClientClick && supervisorID != "" {
		if hasCachedSessions != nil && !*hasCachedSessions {
			if s, err := e.persona.ListSessions(ctx, 50); err == nil {
				if cachedSessions != nil {
					*cachedSessions = s
				}
				*hasCachedSessions = true
			} else {
				e.recordGlobalPollError("ListSessions", err, now)
				if machineID == "" && isTransientGetTaskError(err) {
					return globalApprovalRecord{}, nil, true
				}
			}
		}
		var sessions []persona.SessionSummary
		if cachedSessions != nil {
			sessions = *cachedSessions
		}
		for _, s := range sessions {
			if s.ResolvedID() == supervisorID {
				sessMach := strings.TrimSpace(s.ResolvedMachine())
				if sessMach != "" {
					if machineID == "" {
						machineID = sessMach
					} else if machineID != sessMach {
						// Machine ownership conflict between task detail and session registry:
						// do not guess — degrade cleanly to native Persona client click.
						machineID = ""
					}
				}
				break
			}
		}
	}

	bodyText := strings.Join(bodyLines, "\n\n")
	rec := globalApprovalRecord{
		Key:                 key,
		Kind:                "task_need",
		Title:               "请你决定 · " + clipTitle(redact.Text(taskTitle)),
		TaskTitle:           taskTitle,
		ChatID:              targetChat,
		ContextMeta:         contextMeta,
		PromptSummary:       persistPromptSummary(bodyText),
		RequiresClientClick: requiresClientClick,
		TaskID:              t.ID,
		SupervisorSessionID: supervisorID,
		SupervisorMachineID: machineID,
		SentAt:              now,
	}

	// If this decision involves read-only -> execute permission escalation (grants_execute=true),
	// or if explicit supervisor session + verified machine ownership cannot be determined,
	// degrade cleanly to guiding the owner to click in Persona Client.
	if requiresClientClick || supervisorID == "" || machineID == "" || len(opts) == 0 {
		rec.RequiresClientClick = true
		rec.SupervisorTargetVerified = false
		rec.ClientTarget = "persona"
		rec.Title = cardTitle
		todoURL := ""
		if base := strings.TrimRight(strings.TrimSpace(e.cfg.PersonaURL), "/"); base != "" {
			todoURL = ValidatePersonaSessionURL(base, fmt.Sprintf("%s/todos/%s", base, t.ID))
		}
		rec.SessionURL = todoURL

		tpl := "orange"
		tag := &cards.HeaderTag{Text: "需回 Persona", Color: "orange"}
		subtitle := "请回 Persona 客户端完成拍板 · 处理后自动同步"
		reason := "请打开 **Persona 客户端 → 待你处理** 完成拍板；处理后本卡片会自动同步为已处理。"
		if requiresClientClick {
			tpl = "red"
			tag = &cards.HeaderTag{Text: "需客户端授权", Color: "red"}
			subtitle = "涉及只读权限解锁 · 需在 Persona 客户端点选授权"
			reason = "⚠️ **涉及只读权限解锁**：Persona 安全校验要求直接打开 **Persona 客户端 → 待你处理** 点击原卡片按钮确认（在聊天里回复文字无法解锁）。"
		}
		preview := ""
		if len(bodyLines) > 0 {
			preview = bodyLines[0]
		}
		detail := strings.Join(bodyLines, "\n\n")
		if recLabel != "" {
			detail = strings.TrimSpace(detail + "\n\n**建议选择**：" + recLabel)
		}
		return rec, cards.ClientHandoffCardWithSpec(cards.ClientHandoffCardSpec{
			Title:           cardTitle,
			Subtitle:        subtitle,
			Template:        tpl,
			Tag:             tag,
			QuestionID:      key,
			ContextMeta:     contextMeta,
			Preview:         preview,
			DetailBody:      detail,
			ReadOnlyOptions: optDesc,
			ReasonNotice:    reason,
			FocusClient:     "persona",
			FocusButtonText: "在 Mac 打开 Persona",
			SessionURL:      todoURL,
			URLButtonText:   "打开 Persona 待办页",
		}), false
	}

	roundToken := strings.TrimSpace(since)
	if roundToken == "" {
		roundToken = fmt.Sprintf("%d", now.UnixNano())
	}
	qid := "taskask:" + t.ID + "@" + roundToken
	rec.QuestionID = qid
	rec.SupervisorTargetVerified = true
	rec.Options = append([]string(nil), opts...)
	rec.OptionDetails = append([]cards.ApprovalOption(nil), optDetails...)
	return rec, cards.ApprovalCardWithSpec(cards.ApprovalCardSpec{
		Title:       rec.Title,
		Subtitle:    "请选择一项",
		Template:    "blue",
		Tag:         &cards.HeaderTag{Text: "待拍板", Color: "blue"},
		QuestionID:  qid,
		ContextMeta: contextMeta,
		Body:        bodyText,
		Options:     optDetails,
	}), false
}

func focusButtonLabelForClient(target string) string {
	switch NormalizeClientTarget(target) {
	case "codex":
		return "在 Mac 切到 Codex"
	case "antigravity":
		return "在 Mac 切到 Antigravity"
	case "persona":
		return "在 Mac 打开 Persona"
	default:
		return "在 Mac 切到原客户端"
	}
}

func clientHandoffHeaderTag(target string, loopBroken bool) *cards.HeaderTag {
	if loopBroken {
		return &cards.HeaderTag{Text: "已熔断 · 回客户端", Color: "red"}
	}
	switch NormalizeClientTarget(target) {
	case "codex":
		return &cards.HeaderTag{Text: "需回 Codex 桌面端", Color: "orange"}
	case "antigravity":
		return &cards.HeaderTag{Text: "需回 AGY 桌面端", Color: "orange"}
	default:
		return &cards.HeaderTag{Text: "需回 Persona 客户端", Color: "orange"}
	}
}

func buildInteractionClientHandoffCard(fa formattedApproval, ix persona.Interaction, guidance, personaURL string, loopBroken bool) map[string]any {
	target := NormalizeClientTarget(fa.clientTarget)
	if target == "" {
		target = interactionClientTarget(ix)
	}
	sessionURL := interactionSessionURL(personaURL, ix)

	suffix := ""
	if idx := strings.Index(fa.title, "·"); idx >= 0 {
		if tail := strings.TrimSpace(fa.title[idx+len("·"):]); tail != "" && !strings.Contains(tail, "请回原客户端") {
			suffix = clipRunes(tail, 32)
		}
	}

	var cardTitle string
	switch target {
	case "codex":
		cardTitle = "Codex 桌面端等待确认"
	case "antigravity":
		cardTitle = "Antigravity 桌面端等待确认"
	default:
		cardTitle = strings.TrimSpace(fa.title)
		if cardTitle == "" || cardTitle == "请你决定" {
			cardTitle = "Persona 客户端等待确认"
		}
	}
	if suffix != "" && !strings.Contains(cardTitle, suffix) {
		cardTitle += " · " + suffix
	}
	if loopBroken && !strings.Contains(cardTitle, "请回原客户端") {
		cardTitle += " · 请回原客户端确认"
	}

	tpl := "orange"
	subtitle := "此弹窗无法在飞书直接点选 · 请回" + ClientTargetDisplayName(target) + "处理"
	if loopBroken {
		tpl = "red"
		subtitle = "远程回写未生效（已熔断）· 请直接回原客户端确认"
	}

	preview := strings.TrimSpace(fa.preview)
	if preview == "" {
		preview = clipRunes(strings.TrimSpace(fa.body), 220)
	}
	reason := strings.TrimSpace(guidance)
	if reason == "" {
		reason = "请回到 **" + ClientTargetDisplayName(target) + "** 完成确认，处理后本卡片会自动同步为已处理。"
	}

	return cards.ClientHandoffCardWithSpec(cards.ClientHandoffCardSpec{
		Title:           cardTitle,
		Subtitle:        subtitle,
		Template:        tpl,
		Tag:             clientHandoffHeaderTag(target, loopBroken),
		QuestionID:      ix.ID,
		ContextMeta:     fa.contextMeta,
		Preview:         preview,
		DetailBody:      fa.body,
		ReadOnlyOptions: fa.readOnlyOptions,
		ReasonNotice:    reason,
		FocusClient:     target,
		FocusButtonText: focusButtonLabelForClient(target),
		SessionURL:      sessionURL,
		URLButtonText:   "打开 Persona 会话页",
	})
}

func parseFormFieldTokens(raw any) []string {
	switch v := raw.(type) {
	case nil:
		return nil
	case []string:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if t := strings.TrimSpace(item); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				if t := strings.TrimSpace(s); t != "" {
					out = append(out, t)
				}
			}
		}
		return out
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return nil
		}
		if strings.HasPrefix(s, "[") {
			var arr []string
			if json.Unmarshal([]byte(s), &arr) == nil {
				return parseFormFieldTokens(arr)
			}
		}
		return []string{s}
	default:
		return nil
	}
}

func parseMultiSelectTokens(raw any) []string {
	switch v := raw.(type) {
	case []string, []any:
		return parseFormFieldTokens(v)
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return nil
		}
		if strings.HasPrefix(s, "[") {
			var arr []string
			if json.Unmarshal([]byte(s), &arr) == nil {
				return parseFormFieldTokens(arr)
			}
		}
		// Standalone or comma-joined token list from Lark multi_select_static (index values never contain commas).
		parts := strings.Split(s, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if t := strings.TrimSpace(p); t != "" {
				out = append(out, t)
			}
		}
		return out
	default:
		return nil
	}
}

// extractFormSubmissionAnswers maps Lark Card 2.0 form_value fields (q_0..q_n and optional custom_note)
// back to exact Persona ResolveInteraction answers map keys and human-readable answered summary items.
// Multi-select answers are joined with ", " to match Persona's runtime parser exactly.
func extractFormSubmissionAnswers(questions []cards.ApprovalQuestion, formValues map[string]any) (answers map[string]string, customNote string, choices []cards.AnsweredChoiceItem, err error) {
	if len(questions) == 0 {
		return nil, "", nil, errFormIncomplete
	}
	if formValues == nil {
		return nil, "", nil, errFormIncomplete
	}
	if rawNote, ok := formValues["custom_note"].(string); ok {
		customNote = strings.TrimSpace(rawNote)
	}

	answers = make(map[string]string, len(questions))
	choices = make([]cards.AnsweredChoiceItem, 0, len(questions))

	for idx, q := range questions {
		fieldName := fmt.Sprintf("q_%d", idx)
		qKey := strings.TrimSpace(q.Key)
		if qKey == "" {
			qKey = strings.TrimSpace(q.Question)
		}
		if qKey == "" {
			qKey = strings.TrimSpace(q.Header)
		}
		if qKey == "" {
			qKey = fmt.Sprintf("问题 %d", idx+1)
		}
		qDisplay := strings.TrimSpace(q.Question)
		if qDisplay == "" {
			qDisplay = qKey
		}

		opts := cards.NormalizeApprovalOptions(q.Options)
		if len(opts) == 0 {
			toks := parseFormFieldTokens(formValues[fieldName])
			if len(toks) == 0 || strings.TrimSpace(toks[0]) == "" {
				return nil, customNote, nil, errFormIncomplete
			}
			txt := strings.TrimSpace(toks[0])
			answers[qKey] = txt
			choices = append(choices, cards.AnsweredChoiceItem{Question: qDisplay, Choice: txt})
			continue
		}

		if q.MultiSelect {
			rawToks := parseMultiSelectTokens(formValues[fieldName])
			if len(rawToks) == 0 {
				return nil, customNote, nil, errFormIncomplete
			}
			seen := map[string]bool{}
			var resolvedVals []string
			var displayVals []string
			usedOther := false
			for _, tok := range rawToks {
				if tok == cards.ApprovalFormOtherValue {
					usedOther = true
					continue
				}
				val, disp := resolveFormOptionToken(opts, tok)
				if val == "" || seen[val] {
					continue
				}
				seen[val] = true
				resolvedVals = append(resolvedVals, val)
				displayVals = append(displayVals, disp)
			}
			if usedOther {
				if customNote == "" {
					return nil, "", nil, errFormOtherMissingNote
				}
				if !seen[customNote] {
					seen[customNote] = true
					resolvedVals = append(resolvedVals, customNote)
					displayVals = append(displayVals, "其他 · "+customNote)
				}
			}
			if len(resolvedVals) == 0 {
				return nil, customNote, nil, errFormIncomplete
			}
			answers[qKey] = strings.Join(resolvedVals, ", ")
			choices = append(choices, cards.AnsweredChoiceItem{
				Question: qDisplay,
				Choice:   strings.Join(displayVals, "；"),
			})
			continue
		}

		toks := parseFormFieldTokens(formValues[fieldName])
		if len(toks) == 0 {
			return nil, customNote, nil, errFormIncomplete
		}
		tok := strings.TrimSpace(toks[0])
		if tok == "" {
			return nil, customNote, nil, errFormIncomplete
		}
		if tok == cards.ApprovalFormOtherValue {
			if customNote == "" {
				return nil, "", nil, errFormOtherMissingNote
			}
			answers[qKey] = customNote
			choices = append(choices, cards.AnsweredChoiceItem{
				Question: qDisplay,
				Choice:   "其他 · " + customNote,
			})
			continue
		}
		val, disp := resolveFormOptionToken(opts, tok)
		if val == "" {
			return nil, customNote, nil, errFormIncomplete
		}
		answers[qKey] = val
		choices = append(choices, cards.AnsweredChoiceItem{
			Question: qDisplay,
			Choice:   disp,
		})
	}
	return answers, customNote, choices, nil
}

func resolveFormOptionToken(opts []cards.ApprovalOption, tok string) (exactValue, displayLabel string) {
	t := strings.TrimSpace(tok)
	if t == "" {
		return "", ""
	}
	if n, err := strconv.Atoi(t); err == nil && n >= 0 && n < len(opts) {
		o := opts[n]
		letter := string(rune('A' + n))
		if n >= 26 {
			letter = fmt.Sprintf("%d", n+1)
		}
		_, title, _, matched := cards.MatchApprovalOption(opts, o.Value)
		if !matched || title == "" {
			title = o.Label
		}
		return o.Value, letter + " · " + title
	}
	if optKey, title, _, matched := cards.MatchApprovalOption(opts, t); matched {
		for _, o := range opts {
			if strings.EqualFold(o.Value, t) || strings.EqualFold(o.Label, t) || cards.IsOptionLabelMatch(o.Label, t) {
				if optKey != "" {
					return o.Value, optKey + " · " + title
				}
				return o.Value, title
			}
		}
	}
	return t, t
}
