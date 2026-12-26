// Author: xiaolicheng
package bridge

import (
	"context"
	"errors"
	"fmt"
	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"strings"
	"time"
)

func (e *Engine) effectiveCardActionTimeout() time.Duration {
	if e.cardActionTimeout > 0 {
		return e.cardActionTimeout
	}
	return defaultCardActionWritebackTimeout
}

// DispatchCardActionAsync executes a Lark Card 2.0 callback without blocking the EventStream reader.
// Stop actions execute immediately without waiting behind slow Hub writebacks; other actions run
// with bounded concurrency so one hung upstream request cannot stall unrelated card clicks.
func (e *Engine) DispatchCardActionAsync(ctx context.Context, act CardAction, onErr func(error)) {
	run := func() {
		if err := e.HandleCardAction(ctx, act); err != nil && onErr != nil {
			onErr(err)
		}
	}
	if act.Kind == "stop" {
		go run()
		return
	}
	sem := e.cardActionSem
	go func() {
		if sem != nil {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				if onErr != nil {
					onErr(ctx.Err())
				}
				return
			}
		}
		run()
	}()
}

// HandleCardAction handles button callbacks on Card 2.0 (stop task, answer interaction, approve triage).
func (e *Engine) HandleCardAction(ctx context.Context, act CardAction) error {
	if act.EventID != "" {
		fresh, err := e.store.MarkEventOnce("card:" + act.EventID)
		if err != nil {
			return err
		}
		if !fresh {
			return nil
		}
	}
	if e.cfg.IsTeamFeedChat(act.ChatID) {
		_ = e.store.AddAudit("team_feed_gate", "拦截通气群卡片回调（只读播报板严禁触发本机执行）")
		return nil
	}
	if !e.isAuthorizedOwner(act.SenderOpenID, act.SenderUnionID) {
		_ = e.store.AddAudit("auth_deny", "拦截未授权卡片按钮点击")
		return errors.New("unauthorized card actor")
	}

	switch act.Kind {
	case "stop":
		e.cancelTaskByID(ctx, act.TaskID, "已由负责人在飞书手动停止")
		return nil

	case "queue_pause", "queue_resume":
		paused := act.Kind == "queue_pause"
		if _, err := e.SetQueuePaused(paused); err != nil {
			return err
		}
		if e.commandBot != nil && act.MessageID != "" {
			_ = e.commandBot.PatchCard(ctx, act.MessageID, e.buildQueueBoardCard())
		}
		return nil

	case "answer":
		e.mu.Lock()
		if e.resolvingQIDs == nil {
			e.resolvingQIDs = map[string]bool{}
		}
		if act.QuestionID != "" && e.resolvingQIDs[act.QuestionID] {
			e.mu.Unlock()
			return nil
		}
		pq := e.pendingQ[act.QuestionID]
		var pqCardTitle, pqCardMsgID string
		var pqAnswerCh chan string
		var pqWritebackCh chan error
		var pqDeferPatch bool
		var pqOpts []string
		heldResolving := false
		if pq != nil && !pq.claimed {
			pq.claimed = true
			delete(e.pendingQ, act.QuestionID)
			pqCardTitle = pq.cardTitle
			pqCardMsgID = pq.cardMsgID
			pqAnswerCh = pq.answerCh
			pqWritebackCh = pq.writebackCh
			pqDeferPatch = pq.deferPatch
			pqOpts = append([]string(nil), pq.options...)
			if pqDeferPatch && act.QuestionID != "" {
				e.resolvingQIDs[act.QuestionID] = true
				heldResolving = true
			}
		} else {
			pq = nil
			if act.QuestionID != "" && !strings.HasPrefix(act.QuestionID, "sa-") {
				e.resolvingQIDs[act.QuestionID] = true
				heldResolving = true
			}
		}
		e.mu.Unlock()
		if heldResolving {
			defer e.clearResolvingQID(act.QuestionID)
		}

		baseTitle := "已收到拍板结果"
		patchMsgID := act.MessageID
		if pqAnswerCh != nil {
			if pqCardTitle != "" {
				baseTitle = pqCardTitle
			}
			if patchMsgID == "" {
				patchMsgID = pqCardMsgID
			}
			select {
			case pqAnswerCh <- act.Label:
			default:
			}
			if pqDeferPatch && pqWritebackCh != nil {
				wbCtx, wbCancel := context.WithTimeout(ctx, e.effectiveCardActionTimeout())
				var writeErr error
				select {
				case writeErr = <-pqWritebackCh:
				case <-wbCtx.Done():
					writeErr = wbCtx.Err()
				}
				wbCancel()
				patchCtx, patchCancel := context.WithTimeout(ctx, defaultCardPatchTimeout)
				defer patchCancel()
				return e.finalizeApprovalCardPatch(patchCtx, patchMsgID, baseTitle, act.QuestionID, act.Label, pqOpts, writeErr)
			}
			if e.commandBot != nil && patchMsgID != "" && act.Label != "" {
				cardTitle := baseTitle
				if pqCardTitle != "" {
					cardTitle = pqCardTitle + " · 已确认"
				}
				_ = e.commandBot.PatchCard(ctx, patchMsgID, cards.AnsweredCard(cardTitle, act.Label))
			}
			return nil
		} else if act.QuestionID != "" {
			if reason, cancelled := e.isApprovalCancelled(act.QuestionID); cancelled {
				if e.commandBot != nil && patchMsgID != "" {
					_ = e.commandBot.PatchCard(ctx, patchMsgID, cards.AnsweredCard("审批确认 · 已失效", reason))
				}
				_ = e.store.AddAudit("approval_cancelled_blocked", fmt.Sprintf("拦截已取消任务的孤儿审批卡点击（ref=%s）", safeAuditRef(act.QuestionID)))
				return nil
			}
			if e.isRecentlyResolved(act.QuestionID, e.now()) && !e.isGlobalApprovalTracked(act.QuestionID) {
				return nil
			}
			// Restart-safe & global-approval fallback: resolve directly against Persona Hub with
			// an independent timeout so a stalled Hub call cannot hang card callbacks indefinitely.
			wbCtx, wbCancel := context.WithTimeout(ctx, e.effectiveCardActionTimeout())
			gTitle, gMsgID, gOpts, handledExternally, resolveErr := e.resolveGlobalOrDetachedAnswer(wbCtx, act.QuestionID, act.Label)
			wbCancel()
			if gTitle != "" {
				baseTitle = gTitle
			}
			if patchMsgID == "" && gMsgID != "" {
				patchMsgID = gMsgID
			}
			if handledExternally {
				return nil
			}
			patchCtx, patchCancel := context.WithTimeout(ctx, defaultCardPatchTimeout)
			defer patchCancel()
			return e.finalizeApprovalCardPatch(patchCtx, patchMsgID, baseTitle, act.QuestionID, act.Label, gOpts, resolveErr)
		}
		return nil

	case "triage_approve":
		item, ok := e.store.GetTriageItem(act.TriageID)
		if !ok {
			return errors.New("triage item not found")
		}
		if item.Executed {
			return nil
		}
		item.Approved = true
		if item.TargetChatID != "" && item.ProposedReply != "" && e.commandBot != nil {
			if _, err := e.commandBot.SendText(ctx, item.TargetChatID, item.ProposedReply); err != nil {
				return err
			}
		}
		item.Executed = true
		_ = e.store.UpsertTriageItem(item)
		_ = e.store.AddAudit("triage_send", "负责人确认后已代发对接消息："+redact.Text(item.Title))
		return nil

	case "triage_dismiss":
		item, ok := e.store.GetTriageItem(act.TriageID)
		if !ok {
			return nil
		}
		item.Category = "resolved"
		_ = e.store.UpsertTriageItem(item)
		return nil

	case "complete_todo":
		deps := e.getShortcuts()
		if deps.CompleteTodo != nil && act.TodoID != "" {
			if err := deps.CompleteTodo(ctx, act.TodoID, act.TodoSource); err != nil {
				return err
			}
			if e.commandBot != nil && act.MessageID != "" && deps.ListTodos != nil {
				items, note := deps.ListTodos(ctx)
				st := e.Status()
				_ = e.commandBot.PatchCard(ctx, act.MessageID, cards.TodoListCard("今日待办与在途任务", items, st.ActiveTasks, note))
			}
		}
		return nil

	case "inbox_pause", "inbox_resume", "inbox_group_on", "inbox_group_off", "inbox_auto_on", "inbox_auto_off", "inbox_vip_on", "inbox_vip_off":
		deps := e.getShortcuts()
		switch act.Kind {
		case "inbox_pause", "inbox_resume":
			if deps.SetInboxPause != nil {
				if err := deps.SetInboxPause(ctx, act.Kind == "inbox_pause"); err != nil {
					return err
				}
			}
		case "inbox_group_on", "inbox_group_off":
			if deps.SetInboxGroup != nil {
				if err := deps.SetInboxGroup(ctx, act.Kind == "inbox_group_on"); err != nil {
					return err
				}
			}
		case "inbox_auto_on", "inbox_auto_off":
			if deps.SetInboxAuto != nil {
				if err := deps.SetInboxAuto(ctx, act.Kind == "inbox_auto_on"); err != nil {
					return err
				}
			}
		case "inbox_vip_on", "inbox_vip_off":
			if deps.SetInboxVip != nil {
				if err := deps.SetInboxVip(ctx, act.Kind == "inbox_vip_on"); err != nil {
					return err
				}
			}
		}
		if e.commandBot != nil && act.MessageID != "" && deps.InboxStatus != nil {
			if v, ok := deps.InboxStatus(ctx); ok {
				_ = e.commandBot.PatchCard(ctx, act.MessageID, cards.InboxStatusCardEx(cards.InboxStatusMeta{
					Paused:            v.Paused,
					Pending:           v.Pending,
					Snoozed:           v.Snoozed,
					DebounceSec:       v.DebounceSec,
					Coalesced:         v.Coalesced,
					Samples:           v.Samples,
					AdoptionPct:       v.AdoptionPct,
					GroupAtMe:         v.GroupAtMe,
					GroupSkipAtAll:    v.GroupSkipAtAll,
					GroupFocusMode:    v.GroupFocusMode,
					GroupAckMode:      v.GroupAckMode,
					FocusChatsCount:   v.FocusChatsCount,
					AutoReply:         v.AutoReply,
					AutoReplyNotice:   v.AutoReplyNotice,
					AlwaysReviewCount: v.AlwaysReviewCount,
					VipWatchEnabled:   v.VipWatchEnabled,
					VipWatchCount:     v.VipWatchCount,
					VipUrgentAfterMin: v.VipUrgentAfterMin,
					VipFoldedCount:    v.VipFoldedCount,
				}))
			}
		}
		return nil
	}
	return nil
}

// SendDigest pushes read-only digests/alerts strictly through DigestBot (isolated from CommandBot).
func (e *Engine) SendDigest(ctx context.Context, chatID string, card map[string]any) (string, error) {
	bot := e.digestBot
	if bot == nil {
		return "", errors.New("只读日报 Bot 未配置或未启用（拒绝混用指挥 Bot 发送日报）")
	}
	return bot.SendCard(ctx, chatID, card)
}
