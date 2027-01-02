// Author: xiaolicheng
package inbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/lark"
	"slices"
	"strings"
	"time"
)

func (m *Monitor) prepare(ctx context.Context, chat string, msgs []lark.PrivateMessage) error {
	return m.prepareAt(ctx, chat, msgs, time.Now().Truncate(time.Second))
}

func (m *Monitor) prepareAt(ctx context.Context, chat string, msgs []lark.PrivateMessage, now time.Time) error {
	return m.prepareAtWithVip(ctx, chat, msgs, nil, now)
}

func (m *Monitor) prepareAtWithVip(ctx context.Context, chat string, msgs []lark.PrivateMessage, vipMsgIDs map[string]bool, now time.Time) error {
	chatTypeHint := "p2p"
	for i := range msgs {
		if msgs[i].Chat == chat && msgs[i].Type == "group" {
			chatTypeHint = "group"
			break
		}
	}
	if chatTypeHint != "group" {
		m.mu.Lock()
		for _, d := range m.data.Drafts {
			if d.Chat == chat && d.ChatType == "group" && d.Status == "pending" {
				chatTypeHint = "group"
				break
			}
		}
		m.mu.Unlock()
	}
	history, err := m.cli.RecentFor(ctx, chat, chatTypeHint)
	if err != nil {
		return err
	}
	if len(history) == 0 {
		m.mu.Lock()
		delete(m.deferred, chat)
		m.mu.Unlock()
		return nil
	}
	last := history[0]
	if last.Sender.ID == m.data.Owner {
		var replied []Draft
		m.mu.Lock()
		delete(m.deferred, chat)
		for id, d := range m.data.Drafts {
			if d.Chat == chat && d.Status == "pending" {
				d.Status = "你已回复，未代发"
				m.data.Drafts[id] = d
				replied = append(replied, d)
				if d.Card != "" {
					_ = m.alertClient(d.AlertProfile).PatchCard(ctx, d.Card, m.renderDraftCard(d, d.Status))
				}
			}
		}
		saveErr := m.save()
		m.mu.Unlock()
		for _, d := range replied {
			m.style.RecordOwnerReply(d, last)
		}
		return saveErr
	}
	// In a group chat, the owner may have replied and another colleague spoke afterward.
	// Mark any older pending draft resolved if an owner reply sits newer than that draft's source.
	if chatTypeHint == "group" {
		type ownerPair struct {
			draft Draft
			reply lark.PrivateMessage
		}
		var resolved []ownerPair
		m.mu.Lock()
		changed := false
		for id, d := range m.data.Drafts {
			if d.Chat == chat && d.Status == "pending" {
				if ownMsg, ok := ownerRepliedSince(d, history, m.data.Owner); ok {
					d.Status = "你已回复，未代发"
					m.data.Drafts[id] = d
					changed = true
					resolved = append(resolved, ownerPair{d, ownMsg})
					if d.Card != "" {
						_ = m.alertClient(d.AlertProfile).PatchCard(ctx, d.Card, m.renderDraftCard(d, d.Status))
					}
				}
			}
		}
		if changed {
			_ = m.save()
		}
		m.mu.Unlock()
		for _, p := range resolved {
			m.style.RecordOwnerReply(p.draft, p.reply)
		}
	}
	m.mu.Lock()
	groupAtMe := m.data.GroupAtMe
	skipAtAll := m.groupSkipAtAllLocked()
	groupFocusMode := m.data.GroupFocusMode
	mutedChat := m.isMutedLocked(chat, "")
	vipMutedChat := m.isVipChatMutedLocked(chat)
	m.mu.Unlock()
	hasVipForChat := false
	if !vipMutedChat && len(vipMsgIDs) > 0 {
		for i := range msgs {
			if msgs[i].Chat == chat && msgs[i].Type == "group" && vipMsgIDs[msgs[i].ID] {
				hasVipForChat = true
				break
			}
		}
	}
	if mutedChat && !hasVipForChat {
		m.mu.Lock()
		delete(m.deferred, chat)
		m.mu.Unlock()
		return nil
	}
	matchIdx := -1
	var matchedMsg *lark.PrivateMessage
	matchedVip := false
	m.mu.Lock()
	// Prioritize VIP group messages first so a boss's complaint is never delayed behind a colleague's @me in the same scan.
	for _, vipPass := range []bool{true, false} {
		if vipPass && !hasVipForChat {
			continue
		}
		for idx, cand := range history {
			if cand.Sender.ID == m.data.Owner {
				break // owner already replied newer than any older message in this chat
			}
			for i := range msgs {
				v := &msgs[i]
				isVip := v.Type == "group" && vipMsgIDs[v.ID]
				if vipPass != isVip {
					continue
				}
				allowedType := v.Type == "p2p" || (groupAtMe && v.Type == "group") || isVip
				if idx > 0 && v.Type != "group" {
					continue // P2P always requires latest message; group allows newer chatter by others
				}
				if isVip {
					if vipMutedChat {
						continue
					}
					if _, folded := m.data.VipFolded[cand.ID]; folded {
						continue
					}
				} else {
					if mutedChat {
						continue
					}
					if v.Type == "group" && skipAtAll && v.IsAtAll(m.data.Owner) {
						continue
					}
					if v.Type == "group" && groupFocusMode && !m.isGroupAllowedRealtimeLocked(v.Chat) {
						continue
					}
				}
				if allowedType && v.Sender.Type == "user" && strings.HasPrefix(v.ID, "om_") && v.ID == cand.ID && v.Chat == chat && v.Sender.ID == cand.Sender.ID && strings.HasPrefix(v.Sender.ID, "ou_") && !v.Deleted {
					if !isVip && m.isMutedLocked(chat, cand.Sender.ID) {
						continue
					}
					// For group chats, skip already-drafted messages so another colleague's or VIP's message in the same scan is not dropped.
					if v.Type == "group" {
						if _, already := m.data.Drafts[cand.ID]; already {
							continue
						}
					}
					matchIdx = idx
					matchedMsg = v
					matchedVip = isVip
					break
				}
			}
			if matchedMsg != nil {
				break
			}
		}
		if matchedMsg != nil {
			break
		}
	}
	m.mu.Unlock()
	if matchIdx > 0 {
		history = history[matchIdx:]
		last = history[0]
	}
	if last.Deleted || last.Sender.Agent || last.Sender.Type != "user" || matchedMsg == nil {
		m.mu.Lock()
		delete(m.deferred, chat)
		m.mu.Unlock()
		return nil
	}
	chatType := matchedMsg.Type
	if chatType == "" {
		chatType = "p2p"
	}
	chatName := strings.TrimSpace(matchedMsg.ChatName)
	history[0].Type = chatType
	if chatName != "" {
		history[0].ChatName = chatName
	}
	m.mu.Lock()
	_, exists := m.data.Drafts[last.ID]
	m.mu.Unlock()
	if exists {
		m.mu.Lock()
		delete(m.deferred, chat)
		m.mu.Unlock()
		return nil
	}
	if debounce := debounceWindow(); debounce > 0 {
		h := fingerprint(last)
		maxWait := debounce * 3
		if maxWait < 45*time.Second {
			maxWait = 45 * time.Second
		}
		var coalescedID string
		shouldWait := false
		m.mu.Lock()
		def, ok := m.deferred[chat]
		switch {
		case !ok:
			m.deferred[chat] = deferredChat{msgID: last.ID, hash: h, firstSeen: now, lastSeen: now}
			shouldWait = true
		case def.msgID != last.ID || def.hash != h:
			if now.Sub(def.firstSeen) < maxWait {
				if def.msgID != last.ID {
					coalescedID = def.msgID
				}
				def.msgID = last.ID
				def.hash = h
				def.lastSeen = now
				m.deferred[chat] = def
				shouldWait = true
			} else {
				delete(m.deferred, chat)
			}
		case now.Sub(def.lastSeen) < debounce:
			shouldWait = true
		default:
			delete(m.deferred, chat)
		}
		m.mu.Unlock()
		if coalescedID != "" {
			m.style.RecordCoalesced(coalescedID)
		}
		if shouldWait {
			return nil
		}
	}
	simple := ""
	if chatType == "p2p" {
		simple = simpleReply(history, m.data.Owner)
		if !slices.ContainsFunc(msgs, func(msg lark.PrivateMessage) bool {
			return msg.Type == "p2p" && !msg.Deleted && !msg.Updated && !msg.Sender.Agent && msg.Sender.Type == "user" && fingerprint(msg) == fingerprint(last)
		}) {
			simple = ""
		}
	}
	// Preserve multi-person context for group chats; keep strict 2-party truncation for P2P.
	if chatType != "group" {
		for i, msg := range history {
			if msg.Sender.ID != last.Sender.ID && msg.Sender.ID != m.data.Owner {
				history = history[:i]
				break
			}
		}
	}
	// Enrich multimodal attachments & merge_forward messages (read-only, redacted).
	var attachments []string
	_, mediaRefs := lark.ParseMediaRefs(last.Kind, last.Content)
	for _, ref := range mediaRefs {
		switch ref.Kind {
		case "merge_forward":
			if expanded, err := m.cli.ExpandMessage(ctx, "user", last.ID); err == nil && strings.TrimSpace(expanded) != "" {
				history[0].Kind = "text"
				history[0].Content = "[合并转发摘要]\n" + expanded
				attachments = append(attachments, "合并转发已展开")
			} else {
				attachments = append(attachments, "合并转发")
			}
		case "image":
			attachments = append(attachments, "图片")
		case "file":
			if ref.Name != "" {
				attachments = append(attachments, "文件: "+ref.Name)
			} else {
				attachments = append(attachments, "文件")
			}
		case "audio":
			attachments = append(attachments, "语音")
		case "media":
			if ref.Name != "" {
				attachments = append(attachments, "媒体: "+ref.Name)
			} else {
				attachments = append(attachments, "媒体")
			}
		}
	}
	name := last.Sender.Name
	if name == "" {
		name = "联系人 " + last.Sender.ID[max(0, len(last.Sender.ID)-5):]
	}
	displayName := name
	if chatType == "group" {
		if chatName != "" {
			displayName = fmt.Sprintf("[群·%s] %s", clipRunes(chatName, 18), name)
		} else {
			displayName = "[群聊@我] " + name
		}
	}
	preview := burstPreview(history)

	// VIP/Boss full-group radar lane: handles both non-@me dissatisfaction/feedback and @me from watched VIPs.
	if matchedVip && chatType == "group" {
		burst := vipBurstMessages(history)
		burstAtts := collectBurstAttachments(burst)
		for _, a := range burstAtts {
			if !slices.Contains(attachments, a) {
				attachments = append(attachments, a)
			}
		}
		vipPreview := preview
		if len(burstAtts) > 0 && !strings.Contains(vipPreview, "[") {
			vipPreview = "[" + strings.Join(burstAtts, "/") + "]\n" + vipPreview
		}
		vipDisplayName := name
		if chatName != "" {
			vipDisplayName = fmt.Sprintf("[群·%s] %s", clipRunes(chatName, 18), name)
		} else {
			vipDisplayName = "[群·雷达] " + name
		}
		m.mu.Lock()
		ownerID := m.data.Owner
		focusTopics := m.defaultFocusTopicsLocked()
		alertProf := strings.TrimSpace(m.data.VipAlertBotProfile)
		urgentMin := m.vipUrgentAfterMinLocked()
		m.mu.Unlock()
		quoted := m.resolveQuotedMessage(ctx, history, ownerID)
		triageRes := m.vipTriage(ctx, history, vipTriageOpts{
			OwnerID:       ownerID,
			QuotedMessage: quoted,
			Attachments:   attachments,
			FocusTopics:   focusTopics,
		})
		if triageRes.Level == "P2" {
			m.mu.Lock()
			m.recordVipFoldedLocked(last, vipPreview, triageRes.Summary, now)
			for _, bm := range burst {
				if bm.ID != "" {
					m.data.VipFolded[bm.ID] = now
				}
			}
			saveErr := m.save()
			m.mu.Unlock()
			return saveErr
		}
		if hasModelDrafter() {
			current, e := m.cli.RecentFor(ctx, chat, "group")
			if e != nil {
				return e
			}
			if _, replied := ownerRepliedSince(Draft{ChatType: "group", Source: last.ID}, current, ownerID); replied {
				return nil
			}
		}
		if err = m.check(ctx); err != nil {
			return err
		}
		nonce := make([]byte, 16)
		if _, err = rand.Read(nonce); err != nil {
			return err
		}
		d := Draft{
			Key:          hex.EncodeToString(nonce),
			Name:         vipDisplayName,
			SenderID:     last.Sender.ID,
			ChatType:     "group",
			ChatName:     chatName,
			Attachments:  attachments,
			IsVipRadar:   true,
			VipPriority:  triageRes.Level,
			VipSummary:   triageRes.Summary,
			VipCategory:  triageRes.Category,
			AlertProfile: alertProf,
			Chat:         chat,
			Source:       last.ID,
			Hash:         fingerprint(last),
			Preview:      vipPreview,
			Reply:        triageRes.Reply,
			Evidence:     triageRes.Evidence,
			Created:      now,
			Status:       "pending",
		}
		if d.VipPriority == "P0" && urgentMin > 0 {
			d.UrgentDueAt = now.Add(time.Duration(urgentMin) * time.Minute)
		}
		if d.Evidence == "" {
			d.Evidence = "老板全群雷达研判"
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if _, exists := m.data.Drafts[last.ID]; exists {
			return nil
		}
		var supersededIDs []string
		for id, prev := range m.data.Drafts {
			if prev.Chat == chat && prev.Status == "pending" && prev.SenderID == last.Sender.ID {
				prev.Status = "新消息已到，草稿失效"
				m.data.Drafts[id] = prev
				supersededIDs = append(supersededIDs, prev.Source)
				if prev.Card != "" {
					_ = m.alertClient(prev.AlertProfile).PatchCard(ctx, prev.Card, m.renderDraftCard(prev, prev.Status))
				}
			}
		}
		m.data.Drafts[last.ID] = d
		if err = m.save(); err != nil {
			delete(m.data.Drafts, last.ID)
			return err
		}
		for _, sid := range supersededIDs {
			m.style.RecordSuperseded(sid)
		}
		if m.isQuietNowLocked(now) && !ShouldPenetrateQuietHours(d) {
			d.QuietDeferred = true
			d.Evidence = strings.TrimSpace(d.Evidence + "\n· 免打扰时段静默暂存（未弹飞书卡片，可在 Persona 待处理查看）")
			m.data.Drafts[last.ID] = d
			return m.save()
		}
		d.Card, err = m.alertClient(alertProf).PrivateCard(ctx, ownerID, "vip-"+d.Key, m.renderDraftCard(d, ""))
		m.data.Drafts[last.ID] = d
		if saveErr := m.save(); saveErr != nil {
			return saveErr
		}
		return err
	}

	// Fast-path for ultra-short, zero-risk group @me pure-acknowledgement/in-progress closing replies
	// (e.g. "@Alice 好的 正在看"): react with OK or send a fixed micro-courtesy reply with 0 LLM calls.
	groupAckFallbackNote := ""
	if chatType == "group" {
		m.mu.Lock()
		ackMode := m.groupAckModeLocked()
		ownerID := m.data.Owner
		alwaysReview := make(map[string]string, len(m.data.AlwaysReviewSenders))
		for k, v := range m.data.AlwaysReviewSenders {
			alwaysReview[k] = v
		}
		m.mu.Unlock()
		if ackMode != "manual" {
			if matched, shortReply, ackReason := isGroupPureAck(last, attachments, ownerID, alwaysReview); matched {
				nonce := make([]byte, 16)
				if _, err = rand.Read(nonce); err != nil {
					return err
				}
				if err = m.check(ctx); err != nil {
					return err
				}
				switch ackMode {
				case "react":
					m.mu.Lock()
					_, already := m.data.Drafts[last.ID]
					m.mu.Unlock()
					if already {
						return nil
					}
					rctx, rcancel := context.WithTimeout(ctx, 8*time.Second)
					reactErr := m.cli.AddUserReaction(rctx, last.ID, ownerID, "OK")
					rcancel()
					if reactErr == nil {
						d := Draft{
							Key:         hex.EncodeToString(nonce),
							Name:        displayName,
							SenderID:    last.Sender.ID,
							ChatType:    chatType,
							ChatName:    chatName,
							AutoReason:  ackReason,
							Attachments: attachments,
							Chat:        chat,
							Source:      last.ID,
							Hash:        fingerprint(last),
							Preview:     preview,
							Reply:       "[OK 表情]",
							Evidence:    "群聊纯确认 · 自动点 OK 表情（0 LLM 调用）：" + ackReason,
							Created:     time.Now(),
							Status:      "已自动点OK",
						}
						m.mu.Lock()
						if _, exists := m.data.Drafts[last.ID]; exists {
							m.mu.Unlock()
							return nil
						}
						var supersededIDs []string
						var toPatch []Draft
						for id, prev := range m.data.Drafts {
							if prev.Chat == chat && prev.Status == "pending" && (prev.SenderID == "" || prev.SenderID == last.Sender.ID) {
								prev.Status = "新消息已到，草稿失效"
								m.data.Drafts[id] = prev
								supersededIDs = append(supersededIDs, prev.Source)
								if prev.Card != "" {
									toPatch = append(toPatch, prev)
								}
							}
						}
						m.data.Drafts[last.ID] = d
						saveErr := m.save()
						notify := m.autoReplyNoticeLocked()
						m.mu.Unlock()
						for _, prev := range toPatch {
							_ = m.cli.PatchCard(ctx, prev.Card, cards.PrivateReply(prev.Name, "", prev.Reply, prev.Key, prev.Status))
						}
						for _, sid := range supersededIDs {
							m.style.RecordSuperseded(sid)
						}
						if saveErr != nil {
							return saveErr
						}
						if notify {
							oneLinePrev := clipRunes(strings.ReplaceAll(strings.TrimSpace(d.Preview), "\n", " "), 80)
							notice := fmt.Sprintf("👌 已在群聊自动点 OK【%s】（%s）\n对方：%s\n如需改为人工审核，可在 Studio 切换「群纯确认」模式。", d.Name, ackReason, oneLinePrev)
							_, _ = m.cli.PrivateNotice(ctx, ownerID, "groupack-"+d.Key, notice)
						}
						return nil
					}
					groupAckFallbackNote = "群纯确认自动点 OK 失败，已转人工确认"
				case "reply":
					d := Draft{
						Key:         hex.EncodeToString(nonce),
						Name:        displayName,
						SenderID:    last.Sender.ID,
						ChatType:    chatType,
						ChatName:    chatName,
						AutoReason:  ackReason,
						Attachments: attachments,
						Chat:        chat,
						Source:      last.ID,
						Hash:        fingerprint(last),
						Preview:     preview,
						Reply:       shortReply,
						Evidence:    "群聊纯确认 · 极短礼貌直回（0 LLM 调用）：" + ackReason,
						Created:     time.Now(),
						Status:      "pending",
					}
					m.mu.Lock()
					if _, exists := m.data.Drafts[last.ID]; exists {
						m.mu.Unlock()
						return nil
					}
					var supersededIDs []string
					var toPatch []Draft
					for id, prev := range m.data.Drafts {
						if prev.Chat == chat && prev.Status == "pending" && (prev.SenderID == "" || prev.SenderID == last.Sender.ID) {
							prev.Status = "新消息已到，草稿失效"
							m.data.Drafts[id] = prev
							supersededIDs = append(supersededIDs, prev.Source)
							if prev.Card != "" {
								toPatch = append(toPatch, prev)
							}
						}
					}
					wantNotice := m.autoReplyNoticeLocked()
					m.mu.Unlock()
					for _, prev := range toPatch {
						_ = m.cli.PatchCard(ctx, prev.Card, cards.PrivateReply(prev.Name, "", prev.Reply, prev.Key, prev.Status))
					}
					sendErr := m.sendDraftOffLock(ctx, &d, "已自动直回")
					notify := d.Status == "已自动直回" && wantNotice
					for _, sid := range supersededIDs {
						m.style.RecordSuperseded(sid)
					}
					if sendErr != nil {
						return sendErr
					}
					if notify {
						oneLinePrev := clipRunes(strings.ReplaceAll(strings.TrimSpace(d.Preview), "\n", " "), 80)
						notice := fmt.Sprintf("🤖 已在群聊自动直回【%s】（%s）\n对方：%s\n回复：%s\n如需改为点 OK 或人工审核，可在 Studio 调整「群纯确认」模式。", d.Name, ackReason, oneLinePrev, clipRunes(d.Reply, 120))
						_, _ = m.cli.PrivateNotice(ctx, ownerID, "groupack-"+d.Key, notice)
					}
					return nil
				}
			}
		}
	}

	var draft proposal
	if simple != "" {
		draft = proposal{Reply: simple, Evidence: "独立寒暄或致谢。", AutoSafe: true, AutoWhy: "独立寒暄或致谢", ModelTier: "courtesy"}
	} else {
		draft = m.generate(ctx, history)
	}
	if draft.Evidence == "" {
		return errors.New("缺少拟稿或依据")
	}
	if groupAckFallbackNote != "" {
		draft.Evidence = strings.TrimSpace(draft.Evidence + "\n· " + groupAckFallbackNote)
	}
	nonce := make([]byte, 16)
	if _, err = rand.Read(nonce); err != nil {
		return err
	}
	d := Draft{
		Key:         hex.EncodeToString(nonce),
		Name:        displayName,
		SenderID:    last.Sender.ID,
		ChatType:    chatType,
		ChatName:    chatName,
		Attachments: attachments,
		Chat:        chat,
		Source:      last.ID,
		Hash:        fingerprint(last),
		Preview:     preview,
		Reply:       draft.Reply,
		Evidence:    draft.Evidence,
		Created:     time.Now(),
		Status:      "pending",
	}
	cardStatus := ""
	if draft.Reply == "" {
		d.Status = draft.Evidence
		cardStatus = d.Status
	}
	if simple == "" && hasModelDrafter() {
		current, e := m.cli.RecentFor(ctx, chat, chatType)
		if e != nil {
			return e
		}
		if !draftStillFresh(d, current, m.data.Owner) {
			return nil
		}
	}
	if err = m.check(ctx); err != nil {
		return err
	}
	// Evaluate simple courtesy auto-reply outside m.mu so FreshPrivate/Recent network I/O never stalls readers.
	simpleEligible := simple != "" && m.allowSimpleOffLock(ctx, history, simple)

	m.mu.Lock()
	if _, exists := m.data.Drafts[last.ID]; exists {
		m.mu.Unlock()
		return nil
	}
	ownerID := m.data.Owner
	if simpleEligible {
		// Re-check in-memory invariants under lock before committing simple auto-reply.
		if _, _, _, stillOK := m.canConsiderSimpleLocked(history); stillOK {
			d.Evidence = "自动回复 · 仅独立寒暄或致谢。"
			m.mu.Unlock()
			return m.sendDraftOffLock(ctx, &d, "已自动回复")
		}
	}
	// Smart auto-reply for low-risk P2P DMs (strictly enforced by deterministic hard red-lines).
	if m.data.AutoReply && chatType == "p2p" && draft.Reply != "" {
		recentAuto := 0
		if lastAt, ok := m.data.AutoReplyLog[chat]; ok && time.Since(lastAt) < 10*time.Minute {
			recentAuto = 1
		}
		if autoOK, blockWhy := canAutoSend(d, draft, history, m.data.AlwaysReviewSenders, recentAuto); autoOK {
			why := strings.TrimSpace(draft.AutoWhy)
			if why == "" {
				why = "低风险常规私聊"
			}
			d.AutoReason = why
			d.Evidence = strings.TrimSpace(d.Evidence + "\n· 智能直回：" + why)
			var toPatch []Draft
			for id, prev := range m.data.Drafts {
				if prev.Chat == chat && prev.Status == "pending" {
					prev.Status = "新消息已到，草稿失效"
					m.data.Drafts[id] = prev
					if prev.Card != "" {
						toPatch = append(toPatch, prev)
					}
				}
			}
			if m.data.AutoReplyLog == nil {
				m.data.AutoReplyLog = map[string]time.Time{}
			}
			m.data.AutoReplyLog[chat] = time.Now()
			wantNotice := m.autoReplyNoticeLocked()
			m.mu.Unlock()

			for _, prev := range toPatch {
				_ = m.cli.PatchCard(ctx, prev.Card, cards.PrivateReply(prev.Name, "", prev.Reply, prev.Key, prev.Status))
			}
			if err := m.sendDraftOffLock(ctx, &d, "已自动直回"); err != nil {
				return err
			}
			if d.Status == "已自动直回" && wantNotice {
				oneLinePrev := clipRunes(strings.ReplaceAll(strings.TrimSpace(d.Preview), "\n", " "), 80)
				notice := fmt.Sprintf("🤖 已自动直回【%s】（%s）\n对方：%s\n回复：%s\n如需补充或撤回请直接看原聊天；发 /inbox 可随时关停。", d.Name, why, oneLinePrev, clipRunes(d.Reply, 160))
				_, _ = m.cli.PrivateNotice(ctx, ownerID, "autonotice-"+d.Key, notice)
			}
			return nil
		} else if blockWhy != "" {
			d.Evidence = strings.TrimSpace(d.Evidence + "\n· 转人工审核：" + blockWhy)
		}
	}
	var supersededIDs []string
	var toPatch []Draft
	for id, prev := range m.data.Drafts {
		if prev.Chat == chat && prev.Status == "pending" {
			if chatType == "group" && prev.SenderID != "" && prev.SenderID != last.Sender.ID {
				continue // in groups, do not wipe another colleague's pending @me draft
			}
			prev.Status = "新消息已到，草稿失效"
			m.data.Drafts[id] = prev
			supersededIDs = append(supersededIDs, prev.Source)
			if prev.Card != "" {
				toPatch = append(toPatch, prev)
			}
		}
	}
	m.data.Drafts[last.ID] = d
	if err = m.save(); err != nil {
		delete(m.data.Drafts, last.ID)
		m.mu.Unlock()
		return err
	}
	quietDeferred := m.isQuietNowLocked(now) && !ShouldPenetrateQuietHours(d)
	if quietDeferred {
		d.QuietDeferred = true
		d.Evidence = strings.TrimSpace(d.Evidence + "\n· 免打扰时段静默暂存（未弹飞书卡片，可在 Persona 待处理查看）")
		m.data.Drafts[last.ID] = d
		saveErr := m.save()
		m.mu.Unlock()
		for _, prev := range toPatch {
			_ = m.alertClient(prev.AlertProfile).PatchCard(ctx, prev.Card, m.renderDraftCard(prev, prev.Status))
		}
		for _, sid := range supersededIDs {
			m.style.RecordSuperseded(sid)
		}
		return saveErr
	}
	m.mu.Unlock()

	for _, prev := range toPatch {
		_ = m.alertClient(prev.AlertProfile).PatchCard(ctx, prev.Card, m.renderDraftCard(prev, prev.Status))
	}
	for _, sid := range supersededIDs {
		m.style.RecordSuperseded(sid)
	}

	cardID, cardErr := m.cli.PrivateCard(ctx, ownerID, "card-"+d.Key, cards.PrivateReply(displayName, preview, d.Reply, d.Key, cardStatus, d.Evidence))
	m.mu.Lock()
	if cur, ok := m.data.Drafts[last.ID]; ok {
		cur.Card = cardID
		m.data.Drafts[last.ID] = cur
	}
	saveErr := m.save()
	m.mu.Unlock()
	if saveErr != nil {
		return saveErr
	}
	return cardErr
}
