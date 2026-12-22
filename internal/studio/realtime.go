package studio

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/bridge"
	"github.com/xiao1icheng/persona-lark-studio/internal/lark"
	"github.com/xiao1icheng/persona-lark-studio/internal/redact"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

func (s *Server) resolveLogPath(source string) (string, string, bool) {
	s.mu.Lock()
	home := s.cfg.StudioHome
	s.mu.Unlock()
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "", "inbox":
		return "inbox", filepath.Join(home, "inbox.log"), true
	case "bridge", "bridge_err":
		return "bridge", filepath.Join(home, "logs", "bridge.err.log"), true
	case "bridge_out":
		return "bridge_out", filepath.Join(home, "logs", "bridge.out.log"), true
	default:
		return "", "", false
	}
}

func readRedactedLogTail(path string, maxLines int) ([]string, time.Time, bool, error) {
	if maxLines <= 0 {
		maxLines = 120
	}
	if maxLines > 300 {
		maxLines = 300
	}
	fi, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{}, time.Time{}, false, nil
		}
		return nil, time.Time{}, false, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fi.ModTime(), true, err
	}
	defer f.Close()

	const maxBytes int64 = 128 * 1024
	size := fi.Size()
	start := int64(0)
	if size > maxBytes {
		start = size - maxBytes
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil, fi.ModTime(), true, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return nil, fi.ModTime(), true, err
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	if start > 0 {
		if idx := strings.IndexByte(text, '\n'); idx >= 0 {
			text = text[idx+1:]
		}
	}
	rawLines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(rawLines) == 1 && rawLines[0] == "" {
		return []string{}, fi.ModTime(), true, nil
	}
	if len(rawLines) > maxLines {
		rawLines = rawLines[len(rawLines)-maxLines:]
	}
	out := make([]string, 0, len(rawLines))
	for _, line := range rawLines {
		out = append(out, redact.Text(line))
	}
	return out, fi.ModTime().UTC(), true, nil
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET required"})
		return
	}
	src, path, ok := s.resolveLogPath(r.URL.Query().Get("source"))
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "不支持的日志源（仅支持 inbox / bridge / bridge_out）"})
		return
	}
	linesN := 120
	if raw := strings.TrimSpace(r.URL.Query().Get("lines")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			linesN = n
		}
	}
	lines, modAt, exists, err := readRedactedLogTail(path, linesN)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	var updated string
	if !modAt.IsZero() {
		updated = modAt.Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"source":     src,
		"exists":     exists,
		"updated_at": updated,
		"lines":      lines,
	})
}

func (s *Server) handleOutboxAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		Action string `json:"action"` // retry | verify | mark_verified | discard
		ID     string `json:"id"`
		Force  bool   `json:"force"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	id := strings.TrimSpace(req.ID)
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "缺少 Outbox ID"})
		return
	}
	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "retry":
		item, found, err := s.store.RetryOutbox(id, req.Force)
		if errors.Is(err, store.ErrOutboxUnknownRequiresForce) {
			writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": err.Error(), "requires_force": true, "item": item})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "未找到该 Outbox 条目"})
			return
		}
		_ = s.store.AddAudit("outbox_retry", fmt.Sprintf("手动触发 Outbox 立即重试：%s（force=%v）", id, req.Force))
		msg := "已重置为立即重发状态"
		if !s.store.WriteGateStatus().Open {
			msg = "已重置为待重发状态（当前紧急外发写闸门处于只读冻结态，恢复放行后将自动发出）"
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg, "item": item})
	case "verify":
		it, ok := s.store.GetOutbox(id)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "未找到该 Outbox 条目"})
			return
		}
		s.mu.Lock()
		cfg := *s.cfg
		s.mu.Unlock()
		profile := cfg.CommandBot.Profile
		if it.Lane == "digest" && cfg.DigestBot.Profile != "" {
			profile = cfg.DigestBot.Profile
		}
		bot := lark.NewCLIClient(cfg.LarkBin, profile)
		updated, msg, vErr := bridge.VerifyOutboxItem(r.Context(), s.store, bot, id)
		if vErr != nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": msg, "error": redact.Text(vErr.Error()), "item": updated})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg, "item": updated})
	case "mark_verified":
		it, ok := s.store.GetOutbox(id)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "未找到该 Outbox 条目"})
			return
		}
		if err := s.store.MarkOutboxVerified(id, it.RemoteMessageID); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		_ = s.store.AddAudit("outbox_manual_verified", "负责人手动确认已送达："+id)
		cur, _ := s.store.GetOutbox(id)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已手动标记为 verified（不再重发）", "item": cur})
	case "discard":
		found, err := s.store.DeleteOutbox(id)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "未找到该 Outbox 条目"})
			return
		}
		_ = s.store.AddAudit("outbox_discard", "手动丢弃 Outbox 条目："+id)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已丢弃该 Outbox 条目"})
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "不支持的操作（仅支持 retry / verify / mark_verified / discard）"})
	}
}

func (s *Server) handleInboxPrefs(w http.ResponseWriter, r *http.Request) {
	if s.Inbox == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "disabled": true, "error": "私聊监控未启用"})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		Action     string `json:"action"` // group_at_me | group_skip_at_all | group_focus_mode | group_ack_mode | focus_chat | unfocus_chat | auto_reply | auto_reply_notice | always_review_sender | remove_always_review_sender | mute_sender | unmute_sender | mute_chat | unmute_chat | peer_tone | vip_watch_enabled | vip_watch_sender | remove_vip_watch_sender | vip_sync_always_review | vip_urgent_after_min | vip_alert_bot_profile | vip_focus_topics | mute_vip_chat | unmute_vip_chat
		Enabled    bool   `json:"enabled"`
		SenderID   string `json:"sender_id"`
		ChatID     string `json:"chat_id"`
		Name       string `json:"name"`
		Preset     string `json:"preset"`
		Mode       string `json:"mode"`
		CustomHint string `json:"custom_hint"`
		Minutes    int    `json:"minutes"`
		Profile    string `json:"profile"`
		Topics     string `json:"topics"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	var (
		err error
		msg string
	)
	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "group_at_me":
		err = s.Inbox.SetGroupAtMe(req.Enabled)
		if req.Enabled {
			msg = "已开启群聊 @我 拟稿确认"
		} else {
			msg = "已关闭群聊 @我 拟稿确认"
		}
	case "group_skip_at_all":
		err = s.Inbox.SetGroupSkipAtAll(req.Enabled)
		if req.Enabled {
			msg = "已开启过滤 @所有人 广播消息"
		} else {
			msg = "已关闭过滤 @所有人（群广播也会生成草稿）"
		}
	case "group_focus_mode":
		err = s.Inbox.SetGroupFocusMode(req.Enabled)
		if req.Enabled {
			msg = "已切为仅核心群实时弹卡（其余群走定时/手动 /triage 汇总）"
		} else {
			msg = "已切为全部未静音群实时弹卡"
		}
	case "group_ack_mode":
		modeVal := strings.TrimSpace(req.Mode)
		if modeVal == "" {
			modeVal = strings.TrimSpace(req.Preset)
		}
		err = s.Inbox.SetGroupAckMode(modeVal)
		switch strings.ToLower(modeVal) {
		case "react":
			msg = "群聊纯确认已切换为：自动点 OK 表情（0 LLM 调用、不刷群聊）"
		case "reply":
			msg = "群聊纯确认已切换为：极短礼貌直回（0 LLM 调用，如「好，辛苦了」）"
		case "manual":
			msg = "群聊纯确认已切换为：全部人工审核确认"
		default:
			msg = "群聊纯确认已恢复跟随自动直回开关（开启时自动点 OK，关闭时人工审）"
		}
	case "focus_chat":
		err = s.Inbox.AddFocusChat(req.ChatID, req.Name)
		msg = "已加入核心群白名单"
	case "unfocus_chat":
		err = s.Inbox.RemoveFocusChat(req.ChatID)
		msg = "已移出核心群白名单"
	case "auto_reply":
		err = s.Inbox.SetAutoReply(req.Enabled)
		if req.Enabled {
			msg = "已开启私聊智能直回（红线兜底，群聊与必审联系人始终人工审核）"
		} else {
			msg = "已关闭私聊智能直回，恢复全人工确认"
		}
	case "auto_reply_notice":
		err = s.Inbox.SetAutoReplyNotice(req.Enabled)
		if req.Enabled {
			msg = "已开启自动直回极简飞书留痕回执"
		} else {
			msg = "已关闭飞书留痕回执（仅 Studio 记录）"
		}
	case "always_review_sender":
		err = s.Inbox.AddAlwaysReviewSender(req.SenderID, req.Name)
		msg = "已加入必审联系人（绝不自动直回）"
	case "remove_always_review_sender":
		err = s.Inbox.RemoveAlwaysReviewSender(req.SenderID)
		msg = "已移出必审联系人"
	case "mute_sender":
		err = s.Inbox.MuteSender(req.SenderID, req.Name)
		msg = "已静音该联系人，后续不再生成草稿"
	case "unmute_sender":
		err = s.Inbox.UnmuteSender(req.SenderID)
		msg = "已取消静音该联系人"
	case "mute_chat":
		err = s.Inbox.MuteChat(req.ChatID, req.Name)
		msg = "已静音该会话，后续不再生成草稿"
	case "unmute_chat":
		err = s.Inbox.UnmuteChat(req.ChatID)
		msg = "已取消静音该会话"
	case "peer_tone":
		err = s.Inbox.SetPeerTone(req.SenderID, req.Name, req.Preset, req.CustomHint)
		msg = "已保存该联系人的专属语气配置"
	case "vip_watch_enabled":
		err = s.Inbox.SetVipWatchEnabled(req.Enabled)
		if req.Enabled {
			msg = "已开启老板全群需求与不满雷达（未 @你 也会隐身研判推送）"
		} else {
			msg = "已关闭老板全群雷达"
		}
	case "vip_watch_sender":
		err = s.Inbox.AddVipWatchSender(req.SenderID, req.Name)
		msg = "已加入老板全群雷达名单（同步加入必审保护）"
	case "remove_vip_watch_sender":
		err = s.Inbox.RemoveVipWatchSender(req.SenderID)
		msg = "已移出老板全群雷达名单"
	case "vip_sync_always_review":
		var n int
		n, err = s.Inbox.SyncVipFromAlwaysReview()
		msg = fmt.Sprintf("已从必审名单同步（新增 %d 位）", n)
	case "vip_urgent_after_min":
		err = s.Inbox.SetVipUrgentAfterMin(req.Minutes)
		if req.Minutes == 0 {
			msg = "已关闭老板 P0 超时自动加急 DING"
		} else {
			msg = fmt.Sprintf("已设置老板 P0 未回复超 %d 分钟自动应用内加急 DING", req.Minutes)
		}
	case "vip_alert_bot_profile":
		err = s.Inbox.SetVipAlertBotProfile(req.Profile)
		if strings.TrimSpace(req.Profile) == "" {
			msg = "老板雷达已恢复复用默认提醒 Bot 通道"
		} else {
			msg = "老板雷达已绑定独立提醒 Bot Profile：" + strings.TrimSpace(req.Profile)
		}
	case "vip_focus_topics":
		err = s.Inbox.SetVipFocusTopics(req.Topics)
		msg = "已保存重点关注业务关键词"
	case "mute_vip_chat":
		err = s.Inbox.MuteVipChat(req.ChatID, req.Name)
		msg = "已将该群移出老板雷达监控（不影响常规 @我）"
	case "unmute_vip_chat":
		err = s.Inbox.UnmuteVipChat(req.ChatID)
		msg = "已恢复该群的老板雷达监控"
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "不支持的偏好操作"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": msg})
}

func (s *Server) handleInboxChats(w http.ResponseWriter, r *http.Request) {
	if s.Inbox == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "disabled": true, "chats": []any{}})
		return
	}
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET required"})
		return
	}
	chats, err := s.Inbox.ListKnownGroups(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": redact.Text(err.Error()), "chats": []any{}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "chats": chats})
}

func (s *Server) liveFingerprint() (ovSig, inboxSig, logSig string) {
	tasks := s.store.ListTasks(1)
	audits := s.store.ListAudit(1)
	outbox := s.store.ListOutbox(1)
	var tTS, aTS, oTS int64
	if len(tasks) > 0 {
		tTS = tasks[0].UpdatedAt.UnixNano()
	}
	if len(audits) > 0 {
		aTS = audits[0].Time.UnixNano()
	}
	if len(outbox) > 0 {
		oTS = outbox[0].UpdatedAt.UnixNano()
	}
	ovSig = fmt.Sprintf("%d:%d:%d:%d:%d:%d", s.store.PendingOutboxCount(), s.store.UnknownOutboxCount(), len(s.store.ListOutbox(200)), tTS, aTS, oTS)

	s.mu.Lock()
	home := s.cfg.StudioHome
	s.mu.Unlock()
	statSig := func(p string) string {
		if fi, err := os.Stat(p); err == nil {
			return fmt.Sprintf("%d:%d", fi.Size(), fi.ModTime().UnixNano())
		}
		return "0:0"
	}
	inboxSig = statSig(filepath.Join(home, "inbox.json")) + "|" + statSig(filepath.Join(home, "style_memory.json"))
	logSig = statSig(filepath.Join(home, "inbox.log")) + "|" + statSig(filepath.Join(home, "logs", "bridge.err.log"))
	return ovSig, inboxSig, logSig
}

// handleEvents streams Server-Sent Events (SSE) over authenticated X-Studio-Token fetch streams.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET required"})
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "streaming unsupported"})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	lastOv, lastInbox, lastLog := s.liveFingerprint()
	fmt.Fprintf(w, "event: ready\ndata: {\"ok\":true,\"ts\":%d}\n\n", time.Now().Unix())
	flusher.Flush()

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	keepAlive := time.NewTicker(20 * time.Second)
	defer keepAlive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepAlive.C:
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		case <-ticker.C:
			ov, inb, lg := s.liveFingerprint()
			ovChg := ov != lastOv
			inbChg := inb != lastInbox
			lgChg := lg != lastLog
			if ovChg || inbChg || lgChg {
				lastOv, lastInbox, lastLog = ov, inb, lg
				fmt.Fprintf(w, "event: pulse\ndata: {\"overview\":%v,\"inbox\":%v,\"logs\":%v,\"ts\":%d}\n\n",
					ovChg, inbChg, lgChg, time.Now().Unix())
				flusher.Flush()
			}
		}
	}
}
