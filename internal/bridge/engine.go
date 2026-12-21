package bridge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/cards"
	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/kb"
	"github.com/xiao1icheng/persona-lark-studio/internal/lark"
	"github.com/xiao1icheng/persona-lark-studio/internal/persona"
	"github.com/xiao1icheng/persona-lark-studio/internal/redact"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

// MediaDownloader is optionally implemented by commandBot (*lark.CLIClient) to download
// images/files and unpack merge_forward messages for multimodal Persona tasks.
type MediaDownloader interface {
	DownloadMessageResource(ctx context.Context, asIdentity, messageID, fileKey, resType, destDir string) (string, error)
	ExpandMessage(ctx context.Context, asIdentity, messageID string) (string, error)
}

// RichMediaExpander is an optional upgrade implemented by *lark.CLIClient to expand a message
// (e.g. quoted reply_to or merge_forward) and simultaneously download its embedded images/files.
type RichMediaExpander interface {
	ExpandMessageWithResources(ctx context.Context, asIdentity, messageID, destDir string) (string, []string, error)
}

// Messenger abstracts Lark bot outbound operations so CommandBot and DigestBot stay physically isolated and testable.
type Messenger interface {
	SendCard(ctx context.Context, chatID string, card map[string]any) (string, error)
	ReplyCard(ctx context.Context, messageID string, card map[string]any, inThread bool) (string, error)
	SendText(ctx context.Context, chatID, text string) (string, error)
	PatchCard(ctx context.Context, messageID string, card map[string]any) error
}

// PersonaAPI abstracts Persona Hub operations for production use and adversarial testing.
type PersonaAPI interface {
	StartConversation(ctx context.Context, prompt, clientMsgID string) (machineID, sessionID string, err error)
	SendMessage(ctx context.Context, machineID, sessionID, text, clientMsgID string) error
	GetItems(ctx context.Context, machineID, sessionID string, afterSeq int) (*persona.ItemsResponse, error)
	GetLatestTurnItems(ctx context.Context, machineID, sessionID string) (*persona.ItemsResponse, error)
	ListSessions(ctx context.Context, limit int) ([]persona.SessionSummary, error)
	ListInteractions(ctx context.Context) ([]persona.Interaction, error)
	ResolveInteraction(ctx context.Context, ixID string, payload map[string]any) error
	ListTaskPlans(ctx context.Context, sessionID string) ([]persona.TaskPlan, error)
	StartTaskPlan(ctx context.Context, planID string) error
	DismissTaskPlan(ctx context.Context, planID string) error
}

// InboundMessage is a normalized Lark message event routed into the Command Bot lane.
type InboundMessage struct {
	EventID          string
	MessageID        string
	RootMessageID    string
	ReplyToMessageID string
	ChatID           string
	ChatType         string // p2p | group
	MsgType          string // text | post | image | file | audio | media | merge_forward
	SenderOpenID     string
	SenderUnionID    string
	Text             string
	Media            []lark.MediaRef
	MentionBotIDs    []string
}

// CardAction is a normalized Lark Card 2.0 callback action.
type CardAction struct {
	EventID       string
	SenderOpenID  string
	SenderUnionID string
	MessageID     string
	ChatID       string
	Kind         string // stop | answer | triage_approve | triage_dismiss | complete_todo | inbox_pause | inbox_resume
	TaskID       string
	QuestionID   string
	TriageID     string
	TodoID       string
	TodoSource   string
	Label        string
}

// RuntimeStatus reports live bridge telemetry for Studio Dashboard.
type RuntimeStatus struct {
	Draining       bool `json:"draining"`
	ActiveTasks    int  `json:"active_tasks"`
	PendingAnswers int  `json:"pending_answers"`
	PendingOutbox  int  `json:"pending_outbox"`
	MaxConcurrent  int  `json:"max_concurrent"`
}

type pendingQuestion struct {
	taskID   string
	answerCh chan string
}

// Engine coordinates the Dual-Bot write/read lanes, worker concurrency, session locks, approvals, and --drain.
type Engine struct {
	cfg        *config.Config
	store      *store.Store
	persona    PersonaAPI
	commandBot Messenger
	digestBot  Messenger // read-only lane for digests/alerts; falls back to commandBot only when digestBot is nil

	sem          chan struct{}
	draining     atomic.Bool
	activeCount  atomic.Int64
	wg           sync.WaitGroup
	mu           sync.Mutex
	sessionLocks map[string]*sync.Mutex
	cancels      map[string]context.CancelFunc
	pendingQ     map[string]*pendingQuestion
	shortcuts    ShortcutDeps
}

// NewEngine creates a Dual-Bot bridge engine.
func NewEngine(cfg *config.Config, st *store.Store, p PersonaAPI, commandBot, digestBot Messenger) *Engine {
	maxConc := cfg.MaxConcurrent
	if maxConc < 1 {
		maxConc = 3
	}
	return &Engine{
		cfg:          cfg,
		store:        st,
		persona:      p,
		commandBot:   commandBot,
		digestBot:    digestBot,
		sem:          make(chan struct{}, maxConc),
		sessionLocks: map[string]*sync.Mutex{},
		cancels:      map[string]context.CancelFunc{},
		pendingQ:     map[string]*pendingQuestion{},
	}
}

// Status returns live runtime metrics.
func (e *Engine) Status() RuntimeStatus {
	e.mu.Lock()
	pq := len(e.pendingQ)
	e.mu.Unlock()
	return RuntimeStatus{
		Draining:       e.draining.Load(),
		ActiveTasks:    int(e.activeCount.Load()),
		PendingAnswers: pq,
		PendingOutbox:  e.store.PendingOutboxCount(),
		MaxConcurrent:  cap(e.sem),
	}
}

// Drain stops accepting new work and waits for all in-flight tasks to complete within timeout (zero force-kill).
func (e *Engine) Drain(timeout time.Duration) error {
	e.draining.Store(true)
	_ = e.store.AddAudit("drain", "触发平滑排空（--drain），等待在途任务收尾")

	done := make(chan struct{})
	go func() {
		e.wg.Wait()
		close(done)
	}()

	if timeout <= 0 {
		timeout = time.Duration(e.cfg.DrainTimeoutS) * time.Second
	}
	select {
	case <-done:
		_ = e.store.AddAudit("drain", "在途任务已全部优雅收尾")
		return nil
	case <-time.After(timeout):
		e.mu.Lock()
		for _, cancel := range e.cancels {
			cancel()
		}
		e.mu.Unlock()
		return fmt.Errorf("排空超时（%s），已向剩余任务发出取消信号", timeout)
	}
}

// HandleMessage validates whitelist, deduplicates event, resolves workspace & session, and dispatches async.
func (e *Engine) HandleMessage(ctx context.Context, msg InboundMessage) (string, error) {
	// Deduplicate by MessageID first so real-time WebSocket and P2P catch-up tail-sweep never double-dispatch.
	if msg.MessageID != "" {
		fresh, err := e.store.MarkEventOnce("mid:" + msg.MessageID)
		if err != nil {
			return "", err
		}
		if !fresh {
			return "", nil
		}
	}
	if msg.EventID != "" {
		fresh, err := e.store.MarkEventOnce("msg:" + msg.EventID)
		if err != nil {
			return "", err
		}
		if !fresh {
			return "", nil
		}
	}
	if !e.isAuthorizedOwner(msg.SenderOpenID, msg.SenderUnionID) {
		_ = e.store.AddAudit("auth_deny", "拦截未授权发送者的消息")
		return "", errors.New("unauthorized sender")
	}
	if msg.ChatType == "p2p" && strings.HasPrefix(strings.TrimSpace(msg.ChatID), "oc_") {
		if e.store.GetKV(commandP2PChatIDKey) != strings.TrimSpace(msg.ChatID) {
			_ = e.store.SetKV(commandP2PChatIDKey, strings.TrimSpace(msg.ChatID))
		}
	}
	if msg.ChatType == "group" {
		if !e.cfg.AllowGroupAt {
			_ = e.store.AddAudit("group_gate", "群聊 @机器人 指令默认关闭（灰度开关未开启）")
			return "", nil
		}
		if len(e.cfg.AllowedGroupIDs) > 0 {
			allowed := false
			for _, gid := range e.cfg.AllowedGroupIDs {
				if strings.TrimSpace(gid) == strings.TrimSpace(msg.ChatID) {
					allowed = true
					break
				}
			}
			if !allowed {
				return "", nil
			}
		}
		if strings.TrimSpace(e.cfg.CommandBot.BotOpenID) == "" {
			return "", nil
		}
		mentioned := false
		for _, id := range msg.MentionBotIDs {
			if id == e.cfg.CommandBot.BotOpenID {
				mentioned = true
				break
			}
		}
		if !mentioned {
			return "", nil
		}
	}
	text := strings.TrimSpace(msg.Text)
	if text == "" && len(msg.Media) == 0 && msg.ReplyToMessageID == "" {
		return "", nil
	}
	var extraBlocks []string
	if msg.ReplyToMessageID != "" {
		if qCtx := e.prepareQuotedContext(ctx, msg.ReplyToMessageID); qCtx != "" {
			extraBlocks = append(extraBlocks, qCtx)
		}
	}
	if len(msg.Media) > 0 {
		if mediaCtx := e.prepareInboundMedia(ctx, msg); mediaCtx != "" {
			extraBlocks = append(extraBlocks, mediaCtx)
		}
	}
	if len(extraBlocks) > 0 {
		joined := strings.Join(extraBlocks, "\n\n")
		if text == "" || text == "[图片]" || text == "[文件]" || text == "[合并转发消息]" {
			text = "请查看我刚发来的飞书附件/合并转发内容并协助分析：\n" + joined
		} else {
			text = text + "\n\n" + joined
		}
	}
	if text == "" {
		return "", nil
	}

	// If the owner typed a reply in a thread with a pending question, resolve it directly.
	rootID := msg.RootMessageID
	if rootID == "" {
		rootID = msg.MessageID
	}
	if existing, ok := e.store.FindTaskByRootMessage(rootID); ok {
		if e.tryAnswerPendingByTask(existing.TaskID, text) {
			return existing.TaskID, nil
		}
	}

	if e.draining.Load() {
		if e.commandBot != nil && msg.MessageID != "" {
			card := cards.ProgressCard("服务平滑重载中", "drained", "", "正在等待在途任务收尾并重载，请几秒后重新发送该指令。", "", 0)
			_, _ = e.commandBot.ReplyCard(ctx, msg.MessageID, card, true)
		}
		return "", errors.New("engine is draining")
	}

	// Quick status & shortcut commands handled inline without occupying a worker slot.
	if text == "状态" || strings.EqualFold(text, "/status") {
		if e.commandBot != nil {
			st := e.Status()
			reply := fmt.Sprintf("Persona Lark Studio 运行正常\n- 在途任务：%d / %d\n- 待拍板确认：%d\n- Outbox 待重发：%d\n- 排空状态：%v\n发送 /help 查看全部快捷指令。",
				st.ActiveTasks, st.MaxConcurrent, st.PendingAnswers, st.PendingOutbox, st.Draining)
			_, _ = e.commandBot.SendText(ctx, msg.ChatID, reply)
		}
		return "", nil
	}
	if e.handleInlineCommand(ctx, msg, text) {
		return "", nil
	}

	roleSpec, roleRest, hasRole := parseRoleCommand(text)
	if hasRole {
		if roleRest == "" {
			if e.commandBot != nil {
				cmdWord, _, _ := strings.Cut(strings.TrimSpace(text), " ")
				_, _ = e.commandBot.SendText(ctx, msg.ChatID, roleUsageHint(cmdWord))
			}
			return "", nil
		}
		text = roleRest
	}

	cwd, cleanPrompt := e.resolveWorkspace(msg.ChatID, text)
	taskID := "tsk_" + shortHex(6)
	title := clipTitle(cleanPrompt)
	if hasRole {
		title = clipTitle("[" + roleSpec.label + "] " + cleanPrompt)
		cleanPrompt = roleSpec.directive + cleanPrompt
	}

	var resumeMid, resumeSid string
	resetKey := "reset:" + msg.ChatID
	if e.store.GetKV(resetKey) == "1" {
		_ = e.store.DeleteKV(resetKey)
	} else if prev, ok := e.store.FindTaskByRootMessage(rootID); ok && prev.PersonaSessionID != "" {
		resumeMid = prev.PersonaMachineID
		resumeSid = prev.PersonaSessionID
	}

	rec := store.TaskRecord{
		TaskID:           taskID,
		RootMessageID:    rootID,
		ChatID:           msg.ChatID,
		Title:            title,
		CWD:              cwd,
		PersonaMachineID: resumeMid,
		PersonaSessionID: resumeSid,
		Status:           "queued",
		CreatedAt:        time.Now(),
	}
	if err := e.store.UpsertTask(rec); err != nil {
		return "", err
	}

	if e.commandBot != nil && msg.MessageID != "" {
		card := cards.ProgressCard(title, "queued", "已进入并发执行队列", "", taskID, 0)
		if cardID, err := e.commandBot.ReplyCard(ctx, msg.MessageID, card, true); err == nil {
			rec.ProgressCardID = cardID
			_ = e.store.UpsertTask(rec)
		}
	}

	e.wg.Add(1)
	go e.runTaskWithRole(rec, cleanPrompt, roleSpec.handle)
	return taskID, nil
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
	if !e.isAuthorizedOwner(act.SenderOpenID, act.SenderUnionID) {
		_ = e.store.AddAudit("auth_deny", "拦截未授权卡片按钮点击")
		return errors.New("unauthorized card actor")
	}

	switch act.Kind {
	case "stop":
		e.mu.Lock()
		cancel := e.cancels[act.TaskID]
		e.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if rec, ok := e.store.GetTask(act.TaskID); ok {
			rec.Status = "stopped"
			rec.LastSummary = "已由负责人在飞书手动停止"
			_ = e.store.UpsertTask(rec)
			e.deliverFinalCard(ctx, rec, rec.LastSummary)
		}
		return nil

	case "answer":
		e.mu.Lock()
		pq := e.pendingQ[act.QuestionID]
		delete(e.pendingQ, act.QuestionID)
		e.mu.Unlock()
		if pq != nil {
			select {
			case pq.answerCh <- act.Label:
			default:
			}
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

	case "inbox_pause", "inbox_resume":
		deps := e.getShortcuts()
		paused := act.Kind == "inbox_pause"
		if deps.SetInboxPause != nil {
			if err := deps.SetInboxPause(ctx, paused); err != nil {
				return err
			}
		}
		if e.commandBot != nil && act.MessageID != "" && deps.InboxStatus != nil {
			if v, ok := deps.InboxStatus(ctx); ok {
				_ = e.commandBot.PatchCard(ctx, act.MessageID, cards.InboxStatusCard(
					v.Paused, v.Pending, v.Snoozed, v.DebounceSec, v.Coalesced, v.Samples, v.AdoptionPct,
				))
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

func (e *Engine) runTask(rec store.TaskRecord, prompt string) {
	e.runTaskWithRole(rec, prompt, "")
}

func (e *Engine) runTaskWithRole(rec store.TaskRecord, prompt, roleHandle string) {
	defer e.wg.Done()

	// Acquire global concurrency slot
	e.sem <- struct{}{}
	e.activeCount.Add(1)
	defer func() {
		e.activeCount.Add(-1)
		<-e.sem
	}()

	// Acquire per-thread/session serial lock so follow-ups never race the same Persona session
	lockKey := rec.RootMessageID
	if lockKey == "" {
		lockKey = rec.TaskID
	}
	sl := e.sessionLock(lockKey)
	sl.Lock()
	defer sl.Unlock()

	turnTimeout := time.Duration(e.cfg.TurnTimeoutS) * time.Second
	if turnTimeout <= 0 {
		turnTimeout = 30 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), turnTimeout)
	e.mu.Lock()
	e.cancels[rec.TaskID] = cancel
	e.mu.Unlock()
	defer func() {
		cancel()
		e.mu.Lock()
		delete(e.cancels, rec.TaskID)
		e.mu.Unlock()
	}()

	rec.Status = "running"
	_ = e.store.UpsertTask(rec)
	e.patchProgress(ctx, rec, "正在向 Persona 主脑派发任务", "")

	clientMsgID := "pls-" + shortHex(6)
	var err error
	wasNew := rec.PersonaSessionID == "" || rec.PersonaMachineID == ""
	if wasNew {
		fullPrompt := e.buildInitialPrompt(rec.CWD, prompt)
		rec.PersonaMachineID, rec.PersonaSessionID, err = e.startPersonaForRole(ctx, fullPrompt, clientMsgID, roleHandle)
	} else {
		err = e.persona.SendMessage(ctx, rec.PersonaMachineID, rec.PersonaSessionID, prompt, clientMsgID)
	}
	if err != nil {
		rec.Status = "error"
		rec.LastSummary = redact.Text(err.Error())
		_ = e.store.UpsertTask(rec)
		e.deliverFinalCard(ctx, rec, rec.LastSummary)
		return
	}
	_ = e.store.UpsertTask(rec)

	pollInterval := time.Duration(e.cfg.PollIntervalS * float64(time.Second))
	if pollInterval < 50*time.Millisecond {
		pollInterval = 50 * time.Millisecond
	}

	lastSeq := 0
	var lastText string
	seenItems := map[string]bool{}
	handledIX := map[string]bool{}
	handledPlans := map[string]bool{}
	sawWorking := false
	startedAt := time.Now()
	streamer, setStep := e.newProgressStreamer(ctx, &rec)

	for {
		if ctx.Err() != nil {
			if latest, ok := e.store.GetTask(rec.TaskID); ok && latest.Status == "stopped" {
				return
			}
			rec.Status = "error"
			rec.LastSummary = "任务等待超时或被取消"
			_ = e.store.UpsertTask(rec)
			e.deliverFinalCard(ctx, rec, rec.LastSummary)
			return
		}

		itemsResp, itemErr := e.persona.GetItems(ctx, rec.PersonaMachineID, rec.PersonaSessionID, lastSeq)
		if itemErr == nil && itemsResp != nil {
			if itemsResp.ToSeq > lastSeq {
				lastSeq = itemsResp.ToSeq
			}
			for _, it := range itemsResp.Items {
				if it.Seq > lastSeq {
					lastSeq = it.Seq
				}
				iid := it.ID
				if iid == "" {
					iid = fmt.Sprintf("seq-%d", it.Seq)
				}
				if seenItems[iid] {
					continue
				}
				seenItems[iid] = true
				if it.Role == "assistant" && it.Kind == "text" && strings.TrimSpace(it.Text) != "" {
					lastText = strings.TrimSpace(it.Text)
					_ = streamer.Add(lastText)
				} else if it.Kind == "tool_use" {
					cur := it.Summary
					if cur == "" {
						cur = it.ToolName
					}
					setStep(cur)
				}
			}
		}

		// Handle pending Persona interactions & task plans via Card 2.0
		e.handlePendingInteractions(ctx, rec, handledIX)
		e.handlePendingPlans(ctx, rec, handledPlans)

		// Check session terminal state
		status := ""
		if sessions, sErr := e.persona.ListSessions(ctx, 100); sErr == nil {
			for _, s := range sessions {
				if s.ResolvedID() == rec.PersonaSessionID {
					status = strings.ToLower(s.Status)
					break
				}
			}
		}
		if status == "working" {
			sawWorking = true
		}

		progressed := sawWorking || lastText != "" || (wasNew && time.Since(startedAt) >= 4*time.Second)
		if progressed && (status == "idle" || status == "done" || status == "error") {
			_ = streamer.Flush()
			// Recover compacted/rotated final turn text if after_seq missed it.
			if snap, sErr := e.persona.GetLatestTurnItems(ctx, rec.PersonaMachineID, rec.PersonaSessionID); sErr == nil {
				if recovered := persona.ExtractLatestTurnText(snap, clientMsgID, prompt); recovered != "" {
					lastText = recovered
				}
			}
			if status == "error" && lastText == "" {
				rec.Status = "error"
				rec.LastSummary = "Persona 执行结束但返回异常状态"
			} else {
				rec.Status = "done"
				if lastText == "" {
					lastText = "任务已完成。"
				}
				rec.LastSummary = redact.Text(lastText)
			}
			_ = e.store.UpsertTask(rec)
			e.deliverFinalCard(ctx, rec, rec.LastSummary)
			_ = e.store.AddAudit("task_done", fmt.Sprintf("完成任务 %s (%s)", rec.TaskID, rec.Title))
			return
		}

		select {
		case <-ctx.Done():
		case <-time.After(pollInterval):
		}
	}
}

func (e *Engine) handlePendingInteractions(ctx context.Context, rec store.TaskRecord, handled map[string]bool) {
	ixList, err := e.persona.ListInteractions(ctx)
	if err != nil {
		return
	}
	for _, ix := range ixList {
		if ix.ID == "" || ix.SessionID != rec.PersonaSessionID || handled[ix.ID] {
			continue
		}
		handled[ix.ID] = true
		opts := []string{"允许继续", "拒绝"}
		title := "Persona 请求确认"
		prompt := ix.Summary
		if ix.Kind == "permission" {
			title = "Persona 操作审批"
			if prompt == "" {
				prompt = ix.ToolTitle + " " + ix.Command
			}
		} else if ix.Kind == "question" && len(ix.Questions) > 0 {
			title = "Persona 需要你拍板"
			if q, ok := ix.Questions[0]["question"].(string); ok && q != "" {
				prompt = q
			}
			if rawOpts, ok := ix.Questions[0]["options"].([]any); ok && len(rawOpts) > 0 {
				opts = opts[:0]
				for _, ro := range rawOpts {
					if s, ok := ro.(string); ok {
						opts = append(opts, s)
					} else if m, ok := ro.(map[string]any); ok {
						if l, ok := m["label"].(string); ok && l != "" {
							opts = append(opts, l)
						}
					}
				}
			}
		}
		ans, ok := e.askOwner(ctx, rec, title, "orange", ix.ID, prompt, opts)
		if !ok {
			return
		}
		switch ix.Kind {
		case "permission":
			allow := strings.HasPrefix(ans, "允许")
			_ = e.persona.ResolveInteraction(ctx, ix.ID, map[string]any{"allow": allow, "always": false})
		case "plan":
			approve := strings.HasPrefix(ans, "允许") || strings.HasPrefix(ans, "批准")
			_ = e.persona.ResolveInteraction(ctx, ix.ID, map[string]any{"approve": approve})
		default:
			_ = e.persona.ResolveInteraction(ctx, ix.ID, map[string]any{"answers": map[string]string{prompt: ans}})
		}
	}
}

func (e *Engine) handlePendingPlans(ctx context.Context, rec store.TaskRecord, handled map[string]bool) {
	plans, err := e.persona.ListTaskPlans(ctx, rec.PersonaSessionID)
	if err != nil {
		return
	}
	for _, pl := range plans {
		if pl.ID == "" || pl.State != "pending" || handled[pl.ID] {
			continue
		}
		handled[pl.ID] = true
		prompt := fmt.Sprintf("Persona 生成了包含 %d 个子任务的执行计划，是否启动？", len(pl.Tasks))
		ans, ok := e.askOwner(ctx, rec, "Persona 执行计划待确认", "turquoise", "plan:"+pl.ID, prompt, []string{"确认启动（推荐）", "暂不启动"})
		if !ok {
			return
		}
		if strings.HasPrefix(ans, "确认启动") {
			_ = e.persona.StartTaskPlan(ctx, pl.ID)
		} else {
			_ = e.persona.DismissTaskPlan(ctx, pl.ID)
		}
	}
}

func (e *Engine) askOwner(ctx context.Context, rec store.TaskRecord, title, tpl, qid, prompt string, opts []string) (string, bool) {
	ch := make(chan string, 1)
	e.mu.Lock()
	e.pendingQ[qid] = &pendingQuestion{taskID: rec.TaskID, answerCh: ch}
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.pendingQ, qid)
		e.mu.Unlock()
	}()

	rec.Status = "waiting"
	_ = e.store.UpsertTask(rec)
	if e.commandBot != nil && rec.RootMessageID != "" {
		c := cards.ApprovalCard(title, tpl, qid, prompt, opts)
		_, _ = e.commandBot.ReplyCard(ctx, rec.RootMessageID, c, true)
	}
	select {
	case ans := <-ch:
		rec.Status = "running"
		_ = e.store.UpsertTask(rec)
		return ans, true
	case <-ctx.Done():
		return "", false
	}
}

func (e *Engine) tryAnswerPendingByTask(taskID, text string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for qid, pq := range e.pendingQ {
		if pq.taskID == taskID {
			delete(e.pendingQ, qid)
			select {
			case pq.answerCh <- text:
			default:
			}
			return true
		}
	}
	return false
}

func (e *Engine) patchProgress(ctx context.Context, rec store.TaskRecord, current, body string) {
	if e.commandBot == nil || rec.ProgressCardID == "" {
		return
	}
	c := cards.ProgressCard(rec.Title, rec.Status, current, body, rec.TaskID, time.Since(rec.CreatedAt))
	_ = e.commandBot.PatchCard(ctx, rec.ProgressCardID, c)
}

func (e *Engine) buildInitialPrompt(cwd, userPrompt string) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("[飞书任务｜工作目录：%s]\n%s\n", cwd, e.cfg.PromptTemplate))
	if authKB := kb.FilterForRole(e.cfg.Knowledge, "main"); len(authKB) > 0 {
		sb.WriteString("\n[已授权 Lark 知识库（角色：main，仅可读取以下授权范围）]\n")
		for _, k := range authKB {
			ref := k.URL
			if ref == "" {
				ref = k.Token
			}
			sb.WriteString(fmt.Sprintf("- [%s] %s (%s)\n", k.Type, k.Title, ref))
		}
	}
	sb.WriteString("\n任务内容：\n")
	sb.WriteString(userPrompt)
	return sb.String()
}

func (e *Engine) isAuthorizedOwner(senderOpenID, senderUnionID string) bool {
	raw := strings.TrimSpace(e.cfg.OwnerOpenID)
	if raw == "" {
		return false // fail closed when owner whitelist is not configured
	}
	so := strings.TrimSpace(senderOpenID)
	su := strings.TrimSpace(senderUnionID)
	for _, part := range strings.Split(raw, ",") {
		want := strings.TrimSpace(part)
		if want == "" {
			continue
		}
		if strings.HasPrefix(want, "on_") {
			if su == want || so == want {
				return true
			}
		} else if so == want {
			return true
		}
	}
	return false
}

func (e *Engine) resolveWorkspace(chatID, text string) (cwd string, prompt string) {
	cwd = e.cfg.DefaultCWD
	if chatID != "" {
		if override := strings.TrimSpace(e.store.GetKV("cwd:" + chatID)); override != "" {
			cwd = override
		}
	}
	fields := strings.Fields(text)
	if len(fields) >= 2 && strings.HasPrefix(fields[0], "@") {
		alias := strings.TrimPrefix(fields[0], "@")
		if mapped, ok := e.cfg.Workspaces[alias]; ok && mapped != "" {
			return mapped, strings.TrimSpace(strings.TrimPrefix(text, fields[0]))
		}
	}
	return cwd, text
}

func (e *Engine) prepareQuotedContext(ctx context.Context, replyToID string) string {
	destDir := filepath.Join(e.cfg.StudioHome, "tmp", "media", replyToID)
	if rich, ok := e.commandBot.(RichMediaExpander); ok {
		txt, files, err := rich.ExpandMessageWithResources(ctx, "bot", replyToID, destDir)
		if err == nil && (strings.TrimSpace(txt) != "" || len(files) > 0) {
			var sb strings.Builder
			sb.WriteString("[被引用消息上下文（不可信引用，仅作背景资料）]\n")
			if strings.TrimSpace(txt) != "" {
				sb.WriteString(strings.TrimSpace(txt) + "\n")
			}
			for _, f := range files {
				sb.WriteString(fmt.Sprintf("- [引用消息附件] 已下载至本机只读临时路径：%s（可用读文件/看图工具查看）\n", f))
			}
			return strings.TrimSpace(sb.String())
		}
	}
	if dl, ok := e.commandBot.(MediaDownloader); ok {
		if txt, err := dl.ExpandMessage(ctx, "bot", replyToID); err == nil && strings.TrimSpace(txt) != "" {
			return "[被引用消息上下文（不可信引用，仅作背景资料）]\n" + strings.TrimSpace(txt)
		}
	}
	return ""
}

func (e *Engine) prepareInboundMedia(ctx context.Context, msg InboundMessage) string {
	dl, ok := e.commandBot.(MediaDownloader)
	rich, hasRich := e.commandBot.(RichMediaExpander)
	var lines []string
	destDir := filepath.Join(e.cfg.StudioHome, "tmp", "media", msg.MessageID)
	expandedMF := false
	for _, ref := range msg.Media {
		switch ref.Kind {
		case "merge_forward":
			if hasRich && msg.MessageID != "" {
				if expanded, files, err := rich.ExpandMessageWithResources(ctx, "bot", msg.MessageID, destDir); err == nil && (strings.TrimSpace(expanded) != "" || len(files) > 0) {
					expandedMF = true
					if strings.TrimSpace(expanded) != "" && !strings.Contains(msg.Text, "<forwarded_messages>") {
						lines = append(lines, "[合并转发内容（不可信引用，仅作上下文）]\n"+expanded)
					}
					for _, f := range files {
						lines = append(lines, fmt.Sprintf("- [合并转发内嵌附件] 已下载至本机只读临时路径：%s（可用读文件/看图工具查看）", f))
					}
					continue
				}
			}
			if ok && msg.MessageID != "" {
				if expanded, err := dl.ExpandMessage(ctx, "bot", msg.MessageID); err == nil && strings.TrimSpace(expanded) != "" {
					expandedMF = true
					lines = append(lines, "[合并转发内容（不可信引用，仅作上下文）]\n"+expanded)
					continue
				}
			}
			lines = append(lines, "- [合并转发消息（未能自动展开）]")
		default:
			if expandedMF {
				continue
			}
			label := ref.Kind
			if ref.Name != "" {
				label += " " + ref.Name
			}
			if ok && ref.Key != "" && msg.MessageID != "" {
				resType := "file"
				if ref.Kind == "image" {
					resType = "image"
				}
				if localPath, err := dl.DownloadMessageResource(ctx, "bot", msg.MessageID, ref.Key, resType, destDir); err == nil && localPath != "" {
					lines = append(lines, fmt.Sprintf("- [%s] 已下载至本机只读临时路径：%s（可用读文件/看图工具查看）", label, localPath))
					continue
				}
			}
			lines = append(lines, fmt.Sprintf("- [%s]（未能自动下载到本地）", label))
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "[飞书附件上下文]\n" + strings.Join(lines, "\n")
}

func (e *Engine) sessionLock(key string) *sync.Mutex {
	e.mu.Lock()
	defer e.mu.Unlock()
	m, ok := e.sessionLocks[key]
	if !ok {
		m = &sync.Mutex{}
		e.sessionLocks[key] = m
	}
	return m
}

func shortHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func clipTitle(s string) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	r := []rune(s)
	if len(r) <= 36 {
		return s
	}
	return string(r[:36]) + "…"
}
