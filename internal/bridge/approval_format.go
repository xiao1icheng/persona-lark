// Author: xiaolicheng
package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"net/http"
	"os"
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

func (e *Engine) patchApprovalWritebackFailure(ctx context.Context, patchMsgID, qid, label string, retryOpts []string, err error) {
	if e.commandBot == nil || strings.TrimSpace(patchMsgID) == "" {
		return
	}
	safeReason := formatSafeApprovalFailureReason(err)
	var errCard map[string]any
	if errors.Is(err, errLegacyTaskNeedClientClick) {
		errCard = cards.TaskAlertCard("需在 Persona 客户端处理", "warn", []string{
			fmt.Sprintf("**你的选择**：%s", label),
			"**说明**：该旧版持久化待拍板记录无法在飞书直接回写，请打开 **Persona 客户端 → 待你处理** 完成确认。",
		}, "")
	} else if len(retryOpts) > 0 && !errors.Is(err, errSupervisorUnavailable) {
		errBody := fmt.Sprintf("⚠️ **回写失败，可直接重新点击按钮重试**（或在 Persona 客户端确认）\n\n- **你的选择**：%s\n- **失败原因**：%s", label, safeReason)
		errCard = cards.ApprovalCard("拍板回写失败 · 请点击重试", "red", qid, errBody, retryOpts)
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
	if baseTitle == "" {
		baseTitle = "Persona 确认项"
	}
	if errors.Is(writeErr, persona.ErrPlanAlreadyHandled) || errors.Is(writeErr, persona.ErrInteractionAlreadyHandled) {
		if e.commandBot != nil && patchMsgID != "" {
			notice := "该计划已在 Persona 客户端处理，本次操作已自动收口（无需重复操作）。"
			if errors.Is(writeErr, persona.ErrInteractionAlreadyHandled) {
				notice = "该确认项已在 Persona 客户端处理，本次操作已自动收口（无需重复操作）。"
			}
			_ = e.commandBot.PatchCard(ctx, patchMsgID, cards.TaskAlertCard(baseTitle+" · 已在其他端处理", "warn", []string{
				notice,
			}, ""))
		}
		return nil
	}
	if errors.Is(writeErr, persona.ErrInteractionQueued) {
		e.auditGlobalApprovalError(qid, writeErr)
		if e.commandBot != nil && patchMsgID != "" {
			lines := []string{
				"**状态**：Persona 已接收回答但未能直接写入原客户端（当前处于排队等待态）。",
				"请直接回到 **Codex / 原客户端** 点选确认；处理后本卡片会自动同步为已处理。",
			}
			if strings.TrimSpace(label) != "" {
				lines = append([]string{fmt.Sprintf("**你的选择**：%s", label)}, lines...)
			}
			_ = e.commandBot.PatchCard(ctx, patchMsgID, cards.TaskAlertCard(baseTitle+" · 排队未送达，请回客户端确认", "warn", lines, ""))
		}
		return writeErr
	}
	if errors.Is(writeErr, errDesktopClientClickRequired) {
		e.auditGlobalApprovalError(qid, writeErr)
		if e.commandBot != nil && patchMsgID != "" {
			_ = e.commandBot.PatchCard(ctx, patchMsgID, cards.TaskAlertCard(baseTitle+" · 请回原客户端确认", "warn", []string{
				"该交互属于桌面客户端会话或包含多题/多选，无法通过飞书按钮直接回写。",
				"请回到 **Antigravity / Codex / Persona 原客户端** 完成确认；处理后本卡片会自动同步为已处理。",
			}, ""))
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
			e.patchApprovalWritebackFailure(ctx, patchMsgID, qid, label, retryOpts, writeErr)
		}
		return writeErr
	}
	if e.commandBot != nil && patchMsgID != "" && label != "" {
		cardTitle := baseTitle
		if !strings.HasSuffix(cardTitle, "已确认") && cardTitle != "已收到拍板结果" {
			cardTitle += " · 已确认"
		}
		_ = e.commandBot.PatchCard(ctx, patchMsgID, cards.AnsweredCard(cardTitle, label))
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

func isTerminalTaskPhase(phase string) bool {
	switch strings.ToLower(strings.TrimSpace(phase)) {
	case "done", "closed", "completed", "cancelled", "canceled", "archived":
		return true
	default:
		return false
	}
}

// formatInteractionPrompt renders a Persona interaction into card title, markdown body, question key, and button options.
func formatInteractionPrompt(ix persona.Interaction) (title, displayPrompt, questionKey string, opts []string) {
	return formatInteractionPromptWithMode(ix, false)
}

func formatInteractionPromptWithMode(ix persona.Interaction, forceClientOnly bool) (title, displayPrompt, questionKey string, opts []string) {
	opts = []string{"允许继续", "拒绝"}
	title = "Persona 请求确认"
	questionKey = ix.Summary
	displayPrompt = ix.Summary
	ctxHdr := interactionContextHeader(ix)
	prependCtx := func(body string) string {
		body = strings.TrimSpace(body)
		if ctxHdr == "" {
			return body
		}
		if body == "" {
			return ctxHdr
		}
		return ctxHdr + "\n\n" + body
	}

	if ix.Kind == "permission" {
		title = "Persona 操作审批"
		if displayPrompt == "" {
			displayPrompt = strings.TrimSpace(ix.ToolTitle + " " + ix.Command)
		}
		if displayPrompt == "" && ix.ToolName != "" {
			displayPrompt = "请求执行工具：" + ix.ToolName
		}
		if ix.Reason != "" && !strings.Contains(displayPrompt, ix.Reason) {
			displayPrompt = strings.TrimSpace(displayPrompt + "\n\n**说明**：" + ix.Reason)
		}
		questionKey = displayPrompt
		return title, prependCtx(displayPrompt), questionKey, opts
	}
	if ix.Kind == "plan" {
		title = "Persona 方案确认"
		if displayPrompt == "" {
			displayPrompt = "Agent 提交了执行方案等待确认。"
		}
		questionKey = displayPrompt
		return title, prependCtx(displayPrompt), questionKey, []string{"批准执行", "拒绝"}
	}
	if ix.Kind == "screen" {
		title = "Persona 终端确认"
		if t := strings.TrimSpace(ix.TaskTitle); t != "" {
			title = "Persona 终端确认 · " + clipTitle(redact.Text(t))
		} else if s := strings.TrimSpace(ix.SessionTitle); s != "" {
			title = "Persona 终端确认 · " + clipTitle(redact.Text(s))
		}
		var sb strings.Builder
		if ix.Dialog != nil {
			if q := strings.TrimSpace(ix.Dialog.Question); q != "" {
				questionKey = q
				sb.WriteString("**" + redact.Text(q) + "**")
			}
			if d := strings.TrimSpace(ix.Dialog.Detail); d != "" {
				if sb.Len() > 0 {
					sb.WriteString("\n\n")
				}
				sb.WriteString(redact.Text(d))
			}
			var selectable []string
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
				if strings.EqualFold(strings.TrimSpace(opt.Kind), "type_something") {
					hasFreeTextOnly = true
				} else if strings.TrimSpace(opt.Key) != "" {
					selectable = append(selectable, lbl)
				}
				if det := strings.TrimSpace(opt.Detail); det != "" {
					descLines = append(descLines, fmt.Sprintf("- **%s**：%s", redact.Text(lbl), redact.Text(det)))
				} else {
					descLines = append(descLines, fmt.Sprintf("- **%s**", redact.Text(lbl)))
				}
			}
			if len(descLines) > 0 {
				if sb.Len() > 0 {
					sb.WriteString("\n\n**终端选项：**\n")
				}
				sb.WriteString(strings.Join(descLines, "\n"))
			}
			if !ix.Secret && !ix.Dialog.Multi && !hasFreeTextOnly && len(selectable) > 0 && len(selectable) <= 4 {
				opts = selectable
			} else {
				// Requires typing, multi-select, or secret input -> guide owner to Persona client instead of fake buttons.
				opts = nil
			}
		} else {
			opts = nil
			if tail := tailNonEmptyLines(redact.Text(ix.Screen), 10); tail != "" {
				sb.WriteString("**终端最后输出：**\n```text\n" + clipRunes(tail, 600) + "\n```")
			}
		}
		if sb.Len() == 0 {
			sb.WriteString("后台终端会话出现交互提示，需要确认。")
		}
		return title, prependCtx(sb.String()), questionKey, opts
	}
	if ix.Kind == "question" && len(ix.Questions) > 0 {
		q0 := ix.Questions[0]
		title = "Persona 需要你拍板"
		if h, ok := q0["header"].(string); ok && strings.TrimSpace(h) != "" {
			title = "Persona 需要你拍板 · " + strings.TrimSpace(h)
		}
		if q, ok := q0["question"].(string); ok && strings.TrimSpace(q) != "" {
			questionKey = strings.TrimSpace(q)
		}
		clientOnly, _ := interactionClientOnlyGuidance(ix)
		if forceClientOnly {
			clientOnly = true
		}
		multiQ := len(ix.Questions) > 1
		listAllOptions := clientOnly || multiQ || isQuestionMultiSelect(q0)

		var sb strings.Builder
		var firstOpts []string
		for idx, qItem := range ix.Questions {
			if idx > 0 && sb.Len() > 0 {
				sb.WriteString("\n\n---\n\n")
			}
			qText := ""
			if q, ok := qItem["question"].(string); ok {
				qText = strings.TrimSpace(q)
			}
			if qText != "" {
				if multiQ {
					sb.WriteString(fmt.Sprintf("**问题 %d/%d：%s**", idx+1, len(ix.Questions), qText))
				} else {
					sb.WriteString("**" + qText + "**")
				}
			}
			if body, ok := qItem["body"].(string); ok && strings.TrimSpace(body) != "" {
				if sb.Len() > 0 {
					sb.WriteString("\n\n")
				}
				sb.WriteString(strings.TrimSpace(body))
			}
			if rawOpts, ok := qItem["options"].([]any); ok && len(rawOpts) > 0 {
				var qOpts []string
				var descLines []string
				for _, ro := range rawOpts {
					if s, ok := ro.(string); ok && strings.TrimSpace(s) != "" {
						l := strings.TrimSpace(s)
						qOpts = append(qOpts, l)
						if listAllOptions {
							descLines = append(descLines, fmt.Sprintf("- **%s**", l))
						}
					} else if m, ok := ro.(map[string]any); ok {
						l := ""
						if s, ok := m["label"].(string); ok && strings.TrimSpace(s) != "" {
							l = strings.TrimSpace(s)
						} else if s, ok := m["text"].(string); ok && strings.TrimSpace(s) != "" {
							l = strings.TrimSpace(s)
						}
						if l != "" {
							qOpts = append(qOpts, l)
							if d, ok := m["description"].(string); ok && strings.TrimSpace(d) != "" {
								descLines = append(descLines, fmt.Sprintf("- **%s**：%s", l, strings.TrimSpace(d)))
							} else if listAllOptions {
								descLines = append(descLines, fmt.Sprintf("- **%s**", l))
							}
						}
					}
				}
				if idx == 0 {
					firstOpts = qOpts
				}
				if len(descLines) > 0 {
					if sb.Len() > 0 {
						if listAllOptions {
							sb.WriteString("\n\n**可选方案：**\n")
						} else {
							sb.WriteString("\n\n**选项说明：**\n")
						}
					}
					sb.WriteString(strings.Join(descLines, "\n"))
				}
			}
		}
		if sb.Len() > 0 {
			displayPrompt = sb.String()
		}
		if clientOnly || multiQ || isQuestionMultiSelect(q0) {
			opts = nil
		} else if len(firstOpts) > 0 {
			opts = firstOpts
		}
		return title, prependCtx(displayPrompt), questionKey, opts
	}
	if clientOnly, _ := interactionClientOnlyGuidance(ix); clientOnly || forceClientOnly {
		opts = nil
		return title, prependCtx(displayPrompt), questionKey, opts
	}
	// Unknown interaction kind (e.g. elicitation) with no structured choices: never emit a contextless card with fake buttons.
	if ix.Kind != "question" {
		opts = nil
		if strings.TrimSpace(displayPrompt) == "" {
			kindLabel := strings.TrimSpace(ix.Kind)
			if kindLabel == "" {
				kindLabel = "unknown"
			}
			displayPrompt = fmt.Sprintf("后台会话收到 `%s` 类型交互请求，请打开 Persona 客户端查看并确认。", kindLabel)
		}
	}
	return title, prependCtx(displayPrompt), questionKey, opts
}

// formatTaskPlanPrompt renders a pending Persona task plan with concrete subtask titles so the owner can approve safely on mobile.
func formatTaskPlanPrompt(pl persona.TaskPlan) (title, prompt string) {
	title = "Persona 执行计划待确认"
	if t := strings.TrimSpace(pl.Title); t != "" {
		title = "Persona 计划待启动 · " + t
	}
	var lines []string
	lines = append(lines, fmt.Sprintf("Persona 后台生成了包含 **%d** 个任务的执行计划，正在等你点「确认启动」：", len(pl.Tasks)))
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
			lines = append(lines, fmt.Sprintf("- **%d. %s**（目录：`%s`）", i+1, tTitle, cwdDisplayName(cwd)))
		} else {
			lines = append(lines, fmt.Sprintf("- **%d. %s**", i+1, tTitle))
		}
	}
	return title, strings.Join(lines, "\n")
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
	var optDesc []string
	if latestReview != nil {
		for _, o := range latestReview.Options {
			if o.GrantsExecute {
				requiresClientClick = true
			}
			lbl := strings.TrimSpace(o.Label)
			if lbl == "" {
				continue
			}
			opts = append(opts, lbl)
			if strings.TrimSpace(o.LeadsTo) != "" {
				optDesc = append(optDesc, fmt.Sprintf("- **%s**：%s", lbl, strings.TrimSpace(o.LeadsTo)))
			}
		}
	}

	var lines []string
	lines = append(lines, fmt.Sprintf("**后台任务**：%s", taskTitle))
	if latestReview != nil {
		if h := strings.TrimSpace(latestReview.Headline); h != "" {
			lines = append(lines, fmt.Sprintf("**待拍板**：%s", h))
		}
		if r := strings.TrimSpace(latestReview.Reason); r != "" {
			lines = append(lines, fmt.Sprintf("**原因**：%s", r))
		}
		if c := strings.TrimSpace(latestReview.CostOfWaiting); c != "" {
			lines = append(lines, fmt.Sprintf("**等待影响**：%s", c))
		}
		if recOpt := strings.TrimSpace(latestReview.Recommend); recOpt != "" {
			lines = append(lines, fmt.Sprintf("**建议选择**：%s", recOpt))
		}
	} else {
		lines = append(lines, "该后台任务已进入「待你处理」状态，需要你拍板后才能继续推进。")
	}
	if len(optDesc) > 0 {
		lines = append(lines, "", "**可选方案：**")
		lines = append(lines, optDesc...)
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

	rec := globalApprovalRecord{
		Key:                 key,
		Kind:                "task_need",
		Title:               cardTitle,
		TaskTitle:           taskTitle,
		ChatID:              targetChat,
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
		if requiresClientClick {
			lines = append(lines, "", "⚠️ **涉及只读权限解锁**：Persona 安全校验要求直接打开 **Persona 客户端 → 待你处理** 点击原卡片按钮确认（在聊天里回复文字无法解锁）。")
		} else {
			lines = append(lines, "", "请打开 **Persona 客户端 → 待你处理** 完成拍板；处理后本卡片会自动同步为已处理。")
		}
		if base := strings.TrimRight(strings.TrimSpace(e.cfg.PersonaURL), "/"); base != "" {
			lines = append(lines, fmt.Sprintf("直达路径：`%s/todos/%s`", base, t.ID))
		}
		return rec, cards.TaskAlertCard(cardTitle, "critical", lines, ""), false
	}

	roundToken := strings.TrimSpace(since)
	if roundToken == "" {
		roundToken = fmt.Sprintf("%d", now.UnixNano())
	}
	qid := "taskask:" + t.ID + "@" + roundToken
	rec.QuestionID = qid
	rec.SupervisorTargetVerified = true
	rec.Options = append([]string(nil), opts...)
	return rec, cards.ApprovalCard(cardTitle, "orange", qid, strings.Join(lines, "\n"), opts), false
}
