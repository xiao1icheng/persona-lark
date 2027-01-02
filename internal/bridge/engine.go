// Author: xiaolicheng
package bridge

import (
	"context"
	"errors"
	"fmt"
	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/channel"
	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/lark"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/prompts"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"github.com/xiao1icheng/persona-lark/internal/standalone"
	"github.com/xiao1icheng/persona-lark/internal/store"
	"strings"
	"sync"
	"sync/atomic"
	"time"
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

// Messenger aliases channel.Messenger so any registered chat channel adapter
// (Lark/Feishu, Slack, WeCom, DingTalk, etc.) plugs directly into Bridge with zero wrapper overhead.
type Messenger = channel.Messenger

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

// SessionInterrupter is an optional PersonaAPI capability implemented by *persona.Client
// to interrupt an active Persona turn when the owner clicks Stop in Lark.
type SessionInterrupter interface {
	InterruptSession(ctx context.Context, machineID, sessionID string) error
}

// QueueAwarePersonaAPI is an optional PersonaAPI capability implemented by *persona.Client
// that reports whether SendMessage was queued behind an already-running turn on the session.
type QueueAwarePersonaAPI interface {
	SendMessageWithReceipt(ctx context.Context, machineID, sessionID, text, clientMsgID string) (queued bool, err error)
}

// HealthCheckPersonaAPI is an optional PersonaAPI capability implemented by *persona.Client
// used to distinguish a genuinely offline Persona Hub from a live Hub under transient local load.
type HealthCheckPersonaAPI interface {
	Health(ctx context.Context) (*persona.HealthInfo, error)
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
	ReactionSent     bool
}

// CardAction is a normalized Lark Card 2.0 callback action.
type CardAction struct {
	Version       string
	EventID       string
	SenderOpenID  string
	SenderUnionID string
	MessageID     string
	ChatID        string
	Kind          string // stop | answer | answer_form | focus_client | triage_approve | triage_dismiss | complete_todo | inbox_pause | inbox_resume
	TaskID        string
	QuestionID    string
	TriageID      string
	TodoID        string
	TodoSource    string
	Label         string
	Client        string
	TargetLane    string
	FormValues    map[string]any
}

type formAnswerSubmission struct {
	answers    map[string]string
	customNote string
	choices    []cards.AnsweredChoiceItem
}

// RuntimeStatus reports live bridge telemetry for Studio Dashboard.
type RuntimeStatus struct {
	Draining         bool  `json:"draining"`
	ActiveTasks      int   `json:"active_tasks"`
	PendingAnswers   int   `json:"pending_answers"`
	PendingOutbox    int   `json:"pending_outbox"`
	MaxConcurrent    int   `json:"max_concurrent"`
	DualLaneEnabled  bool  `json:"dual_lane_enabled,omitempty"`
	DevActiveTasks   int   `json:"dev_active_tasks,omitempty"`
	DevMaxConcurrent int   `json:"dev_max_concurrent,omitempty"`
	OpsActiveTasks   int   `json:"ops_active_tasks,omitempty"`
	OpsMaxConcurrent int   `json:"ops_max_concurrent,omitempty"`
	MaxQueueSize     int   `json:"max_queue_size,omitempty"`
	QueuePaused      bool  `json:"queue_paused,omitempty"`
	SerializeSameCWD bool  `json:"serialize_same_cwd"`
	Shrinking        bool  `json:"shrinking,omitempty"`
	QueuedTasks      int   `json:"queued_tasks,omitempty"`
	BacklogTasks     int   `json:"backlog_tasks,omitempty"`
	LeaderEpoch      int64 `json:"leader_epoch,omitempty"`
	WriteGateOpen    bool  `json:"write_gate_open"`
}

type pendingQuestion struct {
	taskID            string
	taskTitle         string
	chatID            string
	conversationID    string
	fingerprint       string
	loopBreakEligible bool
	cardTitle         string
	cardMsgID         string
	contextMeta       string
	promptSummary     string
	deadline          string
	options           []string
	optionDetails     []cards.ApprovalOption
	questions         []cards.ApprovalQuestion
	isForm            bool
	askedAt           time.Time
	lastRemindedAt    time.Time
	answerCh          chan string
	formAnswerCh      chan formAnswerSubmission
	cardSentCh        chan struct{} // closed once SendCard/ReplyCard returns and cardMsgID is set
	deferPatch        bool          // when true, HandleCardAction waits for writebackCh before patching card
	writebackCh       chan error    // buffered(1): writeback outcome for deferred-patch plan cards
	claimed           bool          // guarded by e.mu: arbitrates between Lark click, thread reply, and external poll
}

// Engine coordinates the Dual-Bot write/read lanes, worker concurrency, session locks, approvals, and --drain.
type Engine struct {
	cfg        *config.Config
	store      *store.Store
	persona    PersonaAPI
	standalone StandaloneExecutor
	commandBot Messenger
	digestBot  Messenger // read-only lane for digests/alerts; falls back to commandBot only when digestBot is nil

	slotPool                *DynamicSlotPool
	opsSlotPool             *DynamicSlotPool
	draining                atomic.Bool
	queuePaused             atomic.Bool
	maxQueueSize            atomic.Int64
	lastConfigMod           atomic.Int64
	leaderEpoch             atomic.Int64
	LeaderOwner             string // set once before starting the leader runtime
	decisionLocks           sync.Map
	activeSteerCoordinators atomic.Int64
	wg                      sync.WaitGroup
	mu                      sync.Mutex
	sessionLocks            map[string]*sync.Mutex
	cwdLocks                map[string]chan struct{}
	cwdOwners               map[string]string
	inFlight                map[string]bool
	inFlightCWD             map[string]string
	inFlightThread          map[string]string
	taskHoldingSlot         map[string]bool
	taskSlotLane            map[string]string
	switchingTasks          map[string]bool
	laneClassifier          LaneClassifier
	taskMeta                map[string]*taskRuntimeMeta
	cancels                 map[string]context.CancelFunc
	steeredTasks            map[string]bool
	pendingQ                map[string]*pendingQuestion
	cancelledQIDs           map[string]string
	claimingQIDs            map[string]bool
	permFirstSeen           map[string]time.Time
	autoApproveFailures     map[string]int
	autoApprovePlanFailures map[string]int
	autoApprovePermFailures map[string]int
	autoApprovalInFlight    map[string]bool
	pendingAutoQueued       map[string]autoQueuedApproval
	resolvingQIDs           map[string]bool
	resolvingTriageIDs      map[string]bool
	recentlyResolved        map[string]time.Time
	pendingResolvedPatches  map[string]pendingResolvedCardPatch
	recentResolvedFPs       map[string]resolvedFingerprintEntry
	pollErrLastLogged       map[string]time.Time
	taskSupervisorCache     map[string]cachedTaskSupervisor
	planFallbackCursor      int
	trackedFallbackCursor   int
	taskDetailCursor        int
	globalApprovalsSyncMu   sync.Mutex
	globalApprovalsMu       sync.Mutex
	decisionPatches         sync.Map // message IDs with a Lark patch in flight
	shortcuts               ShortcutDeps
	pendingInboundCheck     func(msgID string) bool
	reactionBackoffUntil    time.Time
	nowFn                   func() time.Time
	focusClientFn           func(ctx context.Context, client, validatedURL string) error
	cardActionTimeout       time.Duration
	cardActionSem           chan struct{}
	patchRetryDelay         time.Duration
	newSessionStartupGrace  time.Duration
	busyRetryBackoffs       []time.Duration
}

// NewEngine creates a Dual-Bot bridge engine.
func NewEngine(cfg *config.Config, st *store.Store, p PersonaAPI, commandBot, digestBot Messenger) *Engine {
	maxConc := cfg.MaxConcurrent
	if maxConc < 1 {
		maxConc = 3
	}
	laneCfg := cfg.EffectiveQueue().EffectiveLanes()
	devInit := maxConc
	if laneCfg.Enabled {
		devInit = laneCfg.DevMaxConcurrent
	}
	eng := &Engine{
		cfg:                     cfg,
		store:                   st,
		persona:                 p,
		slotPool:                NewDynamicSlotPool(devInit),
		opsSlotPool:             NewDynamicSlotPool(laneCfg.OpsMaxConcurrent),
		sessionLocks:            map[string]*sync.Mutex{},
		cwdLocks:                map[string]chan struct{}{},
		cwdOwners:               map[string]string{},
		inFlight:                map[string]bool{},
		inFlightCWD:             map[string]string{},
		inFlightThread:          map[string]string{},
		taskHoldingSlot:         map[string]bool{},
		taskSlotLane:            map[string]string{},
		switchingTasks:          map[string]bool{},
		taskMeta:                map[string]*taskRuntimeMeta{},
		cancels:                 map[string]context.CancelFunc{},
		steeredTasks:            map[string]bool{},
		pendingQ:                map[string]*pendingQuestion{},
		cancelledQIDs:           map[string]string{},
		claimingQIDs:            map[string]bool{},
		permFirstSeen:           map[string]time.Time{},
		autoApproveFailures:     map[string]int{},
		autoApprovePlanFailures: map[string]int{},
		autoApprovePermFailures: map[string]int{},
		autoApprovalInFlight:    map[string]bool{},
		pendingAutoQueued:       map[string]autoQueuedApproval{},
		resolvingQIDs:           map[string]bool{},
		resolvingTriageIDs:      map[string]bool{},
		recentlyResolved:        map[string]time.Time{},
		pendingResolvedPatches:  map[string]pendingResolvedCardPatch{},
		recentResolvedFPs:       map[string]resolvedFingerprintEntry{},
		pollErrLastLogged:       map[string]time.Time{},
		taskSupervisorCache:     map[string]cachedTaskSupervisor{},
		cardActionSem:           make(chan struct{}, 16),
	}
	eng.commandBot = NewGuardedMessenger(commandBot, st, eng.LeaderEpoch)
	eng.digestBot = NewGuardedMessenger(digestBot, st, eng.LeaderEpoch)
	if st != nil {
		qc := st.GetQueueControl(maxConc, cfg.EffectiveQueue().MaxQueueSize)
		if laneCfg.Enabled {
			dLim := laneCfg.DevMaxConcurrent
			if qc.DevMaxConcurrent >= 1 && qc.DevMaxConcurrent <= 16 {
				dLim = qc.DevMaxConcurrent
			}
			oLim := laneCfg.OpsMaxConcurrent
			if qc.OpsMaxConcurrent >= 1 && qc.OpsMaxConcurrent <= 16 {
				oLim = qc.OpsMaxConcurrent
			}
			eng.slotPool.SetLimit(dLim)
			eng.opsSlotPool.SetLimit(oLim)
		} else {
			eng.slotPool.SetLimit(qc.MaxConcurrent)
		}
		eng.maxQueueSize.Store(int64(qc.MaxQueueSize))
		eng.queuePaused.Store(qc.Paused)
	}
	return eng
}

// SetStandaloneRunner attaches the zero-Persona lightweight CLI runner used for standalone mode
// and automatic hot-fallback when Persona Hub is offline or exhausted.
func (e *Engine) SetStandaloneRunner(r StandaloneExecutor) {
	e.mu.Lock()
	e.standalone = r
	e.mu.Unlock()
}

func (e *Engine) standaloneRunner() StandaloneExecutor {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.standalone
}

// SetPendingInboundChecker registers an optional callback (typically InboundCoalescer.IsPending)
// so P2P catch-up skips messages currently buffered inside the live short-window coalescer.
func (e *Engine) SetPendingInboundChecker(fn func(msgID string) bool) {
	e.mu.Lock()
	e.pendingInboundCheck = fn
	e.mu.Unlock()
}

func (e *Engine) isInboundPending(msgID string) bool {
	if msgID == "" {
		return false
	}
	e.mu.Lock()
	fn := e.pendingInboundCheck
	e.mu.Unlock()
	return fn != nil && fn(msgID)
}

// Status returns live runtime metrics.
func (e *Engine) Status() RuntimeStatus {
	e.mu.Lock()
	pq := len(e.pendingQ)
	serCWD := e.cfg.EffectiveNotifications().SerializeSameCWD
	dual := e.effectiveLanesLocked().Enabled
	e.mu.Unlock()
	snap := e.store.GetQueueSnapshot(e.slotPool.Limit(), int(e.maxQueueSize.Load()), 1)
	active := e.slotPool.InUse()
	maxConc := e.slotPool.Limit()
	shrinking := e.slotPool.IsShrinking()
	var devActive, devMax, opsActive, opsMax int
	if dual && e.opsSlotPool != nil {
		devActive, devMax = e.slotPool.InUse(), e.slotPool.Limit()
		opsActive, opsMax = e.opsSlotPool.InUse(), e.opsSlotPool.Limit()
		active = devActive + opsActive
		maxConc = devMax + opsMax
		shrinking = e.slotPool.IsShrinking() || e.opsSlotPool.IsShrinking()
	}
	return RuntimeStatus{
		Draining:         e.draining.Load(),
		ActiveTasks:      active,
		PendingAnswers:   pq,
		PendingOutbox:    e.store.PendingOutboxCount(),
		MaxConcurrent:    maxConc,
		DualLaneEnabled:  dual,
		DevActiveTasks:   devActive,
		DevMaxConcurrent: devMax,
		OpsActiveTasks:   opsActive,
		OpsMaxConcurrent: opsMax,
		MaxQueueSize:     snap.Control.MaxQueueSize,
		QueuePaused:      e.queuePaused.Load(),
		SerializeSameCWD: snap.Control.EffectiveSerializeSameCWD(serCWD),
		Shrinking:        shrinking,
		QueuedTasks:      len(snap.Queued),
		BacklogTasks:     len(snap.Backlog),
		LeaderEpoch:      e.leaderEpoch.Load(),
		WriteGateOpen:    e.store.WriteGateStatus().Open,
	}
}

// Drain stops accepting new work and waits for all in-flight tasks to complete within timeout (zero force-kill).
func (e *Engine) Drain(timeout time.Duration) error {
	// Establish happens-before with dispatchReadyTasks / launchReservedSteerTask under e.mu
	// so no goroutine can call e.wg.Add(1) after e.wg.Wait() starts.
	e.mu.Lock()
	e.draining.Store(true)
	e.mu.Unlock()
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
	return e.HandleMessageBatch(ctx, []InboundMessage{msg})
}

func isPlaceholderMessageText(s string) bool {
	switch strings.TrimSpace(s) {
	case "", "[图片]", "[文件]", "[合并转发消息]":
		return true
	default:
		return false
	}
}

// HandleMessageBatch validates, deduplicates, merges a coalesced burst of consecutive messages
// into a single unified task (preserving per-message attachment IDs and thread bindings), and dispatches async.
func (e *Engine) HandleMessageBatch(ctx context.Context, msgs []InboundMessage) (string, error) {
	if len(msgs) == 0 {
		return "", nil
	}

	valid := make([]InboundMessage, 0, len(msgs))
	for _, msg := range msgs {
		// Deduplicate by MessageID first so real-time WebSocket and P2P catch-up tail-sweep never double-dispatch.
		if msg.MessageID != "" {
			fresh, err := e.store.MarkEventOnce("mid:" + msg.MessageID)
			if err != nil {
				return "", err
			}
			if !fresh {
				continue
			}
		}
		if msg.EventID != "" {
			fresh, err := e.store.MarkEventOnce("msg:" + msg.EventID)
			if err != nil {
				return "", err
			}
			if !fresh {
				continue
			}
		}
		if e.cfg.IsTeamFeedChat(msg.ChatID) {
			_ = e.store.AddAudit("team_feed_gate", "拦截通气群入站消息（只读播报板严禁触发本机执行）")
			continue
		}
		if !e.isAuthorizedOwner(msg.SenderOpenID, msg.SenderUnionID) {
			_ = e.store.AddAudit("auth_deny", "拦截未授权发送者的消息")
			if len(msgs) == 1 {
				return "", errors.New("unauthorized sender")
			}
			continue
		}
		if msg.ChatType == "p2p" && strings.HasPrefix(strings.TrimSpace(msg.ChatID), "oc_") {
			if e.store.GetKV(commandP2PChatIDKey) != strings.TrimSpace(msg.ChatID) {
				_ = e.store.SetKV(commandP2PChatIDKey, strings.TrimSpace(msg.ChatID))
			}
		}
		if msg.ChatType == "group" {
			if !e.cfg.AllowGroupAt {
				_ = e.store.AddAudit("group_gate", "群聊 @机器人 指令默认关闭（灰度开关未开启）")
				continue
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
					continue
				}
			}
			if strings.TrimSpace(e.cfg.CommandBot.BotOpenID) == "" {
				continue
			}
			mentioned := false
			for _, id := range msg.MentionBotIDs {
				if id == e.cfg.CommandBot.BotOpenID {
					mentioned = true
					break
				}
			}
			if !mentioned {
				continue
			}
		}
		msg.Text = lark.StripSimpleHTMLParagraphs(msg.Text)
		if msg.Text == "" && len(msg.Media) == 0 && msg.ReplyToMessageID == "" {
			continue
		}
		valid = append(valid, msg)
	}
	if len(valid) == 0 {
		return "", nil
	}

	// Instant non-blocking emoji receipt only after owner + group/@mention + non-empty gates pass.
	for _, msg := range valid {
		if msg.MessageID != "" && !msg.ReactionSent {
			e.sendReactionReceipt(msg.MessageID)
		}
	}

	first := valid[0]
	last := valid[len(valid)-1]
	inBatchIDs := make(map[string]bool, len(valid))
	for _, m := range valid {
		if m.MessageID != "" {
			inBatchIDs[m.MessageID] = true
		}
	}

	rootID := ""
	primaryReplyTo := ""
	for _, m := range valid {
		if rootID == "" && m.RootMessageID != "" {
			rootID = m.RootMessageID
		}
		if primaryReplyTo == "" && m.ReplyToMessageID != "" && !inBatchIDs[m.ReplyToMessageID] {
			primaryReplyTo = m.ReplyToMessageID
		}
	}
	if rootID == "" && primaryReplyTo != "" {
		if matched, ok := e.store.FindTaskByMessageOrCard(primaryReplyTo, primaryReplyTo); ok && matched.RootMessageID != "" {
			rootID = matched.RootMessageID
		}
	}
	if rootID == "" {
		rootID = first.MessageID
	}

	existingTask, hasExistingTask := e.store.FindTaskByMessageOrCard(rootID, primaryReplyTo)
	if hasExistingTask && existingTask.RootMessageID != "" && rootID == first.MessageID && existingTask.RootMessageID != rootID {
		rootID = existingTask.RootMessageID
	}
	resetPending := e.store.GetKV("reset:"+first.ChatID) == "1"

	// Render each message in the batch using its own MessageID for attachment downloads and deduplicating external quotes.
	type renderedMsg struct {
		msg         InboundMessage
		rawText     string
		extraBlocks []string
	}
	rendered := make([]renderedMsg, 0, len(valid))
	expandedExternalQuotes := map[string]bool{}
	hasAnyExtra := false

	for _, m := range valid {
		rm := renderedMsg{
			msg:     m,
			rawText: strings.TrimSpace(m.Text),
		}
		if m.ReplyToMessageID != "" && !inBatchIDs[m.ReplyToMessageID] && !expandedExternalQuotes[m.ReplyToMessageID] {
			skipThreadQuote := hasExistingTask &&
				(m.RootMessageID != "" || existingTask.ProgressCardID == m.ReplyToMessageID || existingTask.FinalCardID == m.ReplyToMessageID) &&
				(m.ReplyToMessageID == rootID ||
					m.ReplyToMessageID == existingTask.RootMessageID ||
					(m.ReplyToMessageID == existingTask.ProgressCardID && standalone.IsAPIError(existingTask.LastSummary))) &&
				existingTask.PersonaSessionID != "" &&
				!resetPending
			if !skipThreadQuote {
				expandedExternalQuotes[m.ReplyToMessageID] = true
				if qCtx := e.prepareQuotedContext(ctx, m.ReplyToMessageID); qCtx != "" {
					rm.extraBlocks = append(rm.extraBlocks, qCtx)
					hasAnyExtra = true
				}
			}
		}
		if len(m.Media) > 0 {
			if mediaCtx := e.prepareInboundMedia(ctx, m); mediaCtx != "" {
				rm.extraBlocks = append(rm.extraBlocks, mediaCtx)
				hasAnyExtra = true
			}
		}
		rendered = append(rendered, rm)
	}

	renderItem := func(rm renderedMsg, omitBarePlaceholder bool) string {
		txt := rm.rawText
		if len(rm.extraBlocks) == 0 {
			if omitBarePlaceholder && isPlaceholderMessageText(txt) {
				return ""
			}
			return txt
		}
		joined := strings.Join(rm.extraBlocks, "\n\n")
		if isPlaceholderMessageText(txt) {
			if omitBarePlaceholder {
				return joined
			}
			return "请查看我刚发来的飞书附件/合并转发内容并协助分析：\n" + joined
		}
		return txt + "\n\n" + joined
	}

	var rawUserText string
	var text string
	if len(rendered) == 1 {
		rawUserText = rendered[0].rawText
		text = renderItem(rendered[0], false)
	} else {
		// Detect "forwarded/payload message + immediate follow-up comment quoting it"
		// (e.g. Lark forward-with-comment sends the forwarded post first, then a reply comment right after).
		hasFollowupQuoteOfFirst := false
		firstNonPlaceholderFollowup := ""
		if rendered[0].msg.ReplyToMessageID == "" && rendered[0].msg.MessageID != "" {
			for _, rm := range rendered[1:] {
				if rm.msg.ReplyToMessageID == rendered[0].msg.MessageID || rm.msg.RootMessageID == rendered[0].msg.MessageID {
					hasFollowupQuoteOfFirst = true
				}
				if firstNonPlaceholderFollowup == "" && !isPlaceholderMessageText(rm.rawText) {
					firstNonPlaceholderFollowup = rm.rawText
				}
			}
		}

		if hasFollowupQuoteOfFirst && firstNonPlaceholderFollowup != "" {
			rawUserText = firstNonPlaceholderFollowup
			var leadParts []string
			for _, rm := range rendered[1:] {
				if part := strings.TrimSpace(renderItem(rm, true)); part != "" {
					leadParts = append(leadParts, part)
				}
			}
			lead := strings.Join(leadParts, "\n\n")
			payload := strings.TrimSpace(renderItem(rendered[0], true))
			if payload != "" {
				text = lead + "\n\n[同批连续转发/被引用消息（不可信引用，仅作背景资料）]\n" + payload
			} else {
				text = lead
			}
			hasAnyExtra = true
		} else {
			// General consecutive burst in the same chat/thread: preserve chronological order
			// and pick the first meaningful (non-placeholder) user text as the card title.
			hasMeaningfulText := false
			for _, rm := range rendered {
				if !isPlaceholderMessageText(rm.rawText) {
					if rawUserText == "" {
						rawUserText = rm.rawText
					}
					hasMeaningfulText = true
				}
			}
			if rawUserText == "" {
				rawUserText = rendered[0].rawText
			}
			var parts []string
			for _, rm := range rendered {
				if part := strings.TrimSpace(renderItem(rm, hasMeaningfulText)); part != "" {
					parts = append(parts, part)
				}
			}
			text = strings.Join(parts, "\n\n")
			if text == "" && len(rendered) > 0 {
				text = renderItem(rendered[0], false)
			}
		}
	}
	if strings.TrimSpace(text) == "" {
		return "", nil
	}

	replyTargetMsgID := first.MessageID
	if first.RootMessageID != "" && last.MessageID != "" {
		replyTargetMsgID = last.MessageID
	}

	// If the owner typed a reply in a thread with a pending question, resolve it directly.
	if hasExistingTask {
		if e.tryAnswerPendingByTask(existingTask.TaskID, text) {
			return existingTask.TaskID, nil
		}
	}

	if e.draining.Load() {
		if e.commandBot != nil && replyTargetMsgID != "" {
			card := cards.ProgressCard("服务平滑重载中", "drained", "", "正在等待在途任务收尾并重载，请几秒后重新发送该指令。", "", 0)
			_, _ = e.commandBot.ReplyCard(ctx, replyTargetMsgID, card, true)
		}
		return "", errors.New("engine is draining")
	}

	// Quick status & shortcut commands handled inline without occupying a worker slot.
	if len(valid) == 1 {
		if text == "状态" || strings.EqualFold(text, "/status") {
			if e.commandBot != nil {
				summary, items := e.buildMultiTaskView(e.now())
				_, _ = e.commandBot.SendCard(ctx, first.ChatID, cards.EngineStatusCard(summary, items))
			}
			return "", nil
		}
		if e.handleInlineCommand(ctx, first, text) {
			return "", nil
		}
	}

	// Mid-flight steering fast-lane:
	//   1) Explicit /steer (/纠偏 /改向) command
	//   2) Direct reply inside a running/waiting task thread with a redirect/amend cue
	//   3) Standalone message referencing active in-flight tasks with a steer cue (bypasses full slotPool)
	threadTarget, hasThreadTarget := existingTask, hasExistingTask
	if hasExistingTask {
		if activeInThread, ok := e.findSteerableThreadTask(rootID, primaryReplyTo); ok {
			threadTarget, hasThreadTarget = activeInThread, true
		}
	}
	if _, _, isSteerCmd := parseSteerCommand(text); isSteerCmd {
		return e.handleExplicitSteer(ctx, first, replyTargetMsgID, hasThreadTarget, threadTarget, text, rawUserText)
	}
	_, _, isLaneCmd := ParseLanePrefix(text)
	_, _, isRoleCmd := e.parseRoleCommand(text)
	if hasThreadTarget && !resetPending && !isRoleCmd && !isLaneCmd &&
		(threadTarget.Status == "running" || threadTarget.Status == "waiting") &&
		!e.hasPendingQuestionForTask(threadTarget.TaskID) &&
		HasSteerCue(rawUserText) && !IsProgressQueryOnly(rawUserText) {
		return e.steerSingleTask(ctx, threadTarget, text, rawUserText, first, replyTargetMsgID, "线程回复中途纠偏")
	}
	if !hasExistingTask && !isRoleCmd && !isLaneCmd && !ShouldAutoRouteFast(rawUserText) {
		active := e.listInFlightSteerableTasks()
		if len(active) > 0 && hasRunningOrWaitingTask(active) && ShouldAutoMultiTaskSteer(rawUserText, active) {
			if target, exact := findUniqueExplicitTaskID(rawUserText, active); exact {
				return e.steerSingleTask(ctx, target, text, rawUserText, first, replyTargetMsgID, "自然语言定向中途纠偏")
			}
			return e.launchMultiTaskSteerCoordinator(ctx, first, replyTargetMsgID, text, rawUserText, active, false)
		}
	}

	explicitLane, laneRest, hasLanePrefix := ParseLanePrefix(text)
	if hasLanePrefix {
		if laneRest == "" {
			if e.commandBot != nil {
				_, _ = e.commandBot.SendText(ctx, first.ChatID, "用法：`/ops <线上业务排查内容>`（进业务快车道）或 `/code <研发需求/修Bug内容>`（进研发编码轨）")
			}
			return "", nil
		}
		text = laneRest
		if _, rawLaneRest, ok := ParseLanePrefix(rawUserText); ok && rawLaneRest != "" {
			rawUserText = rawLaneRest
		}
	}

	roleSpec, roleRest, hasRole := e.parseRoleCommand(text)
	titleSrc := rawUserText
	if hasRole {
		if roleRest == "" {
			if e.commandBot != nil {
				cmdWord, _, _ := strings.Cut(strings.TrimSpace(text), " ")
				_, _ = e.commandBot.SendText(ctx, first.ChatID, roleUsageHint(cmdWord))
			}
			return "", nil
		}
		text = roleRest
		if _, rawRest, ok := e.parseRoleCommand(rawUserText); ok {
			titleSrc = rawRest
		}
	}

	cwd, cleanPrompt := e.resolveWorkspace(first.ChatID, text)
	_, cleanTitleSrc := e.resolveWorkspace(first.ChatID, titleSrc)
	taskID := "tsk_" + shortHex(6)
	title := cleanTaskTitle(cleanTitleSrc)
	if hasRole {
		title = clipTitle("[" + roleSpec.label + "] " + title)
		cleanPrompt = roleSpec.directive + cleanPrompt
	}

	var resumeMid, resumeSid string
	var freshSession bool
	resetKey := "reset:" + first.ChatID
	if e.store.GetKV(resetKey) == "1" {
		_ = e.store.DeleteKV(resetKey)
		freshSession = true
	} else if prev, ok := e.store.FindTaskByMessageOrCard(rootID, primaryReplyTo); ok && prev.PersonaSessionID != "" {
		resumeMid = prev.PersonaMachineID
		resumeSid = prev.PersonaSessionID
		if prev.RootMessageID != "" && rootID == first.MessageID {
			rootID = prev.RootMessageID
		}
	}

	roleName := "main"
	roleHandle := roleSpec.handle
	readOnly := false
	if hasRole {
		roleName = roleSpec.handle
		readOnly = roleSpec.readOnly || roleSpec.handle == "fast" || roleSpec.handle == "review1"
	} else if resumeSid == "" && !hasAnyExtra && len(valid) == 1 && explicitLane != LaneDev && ShouldAutoRouteFast(cleanPrompt) {
		roleName = "fast"
		roleHandle = "fast"
		readOnly = true
		title = clipTitle("[⚡@fast] " + title)
		cleanPrompt = prompts.FastDirective + cleanPrompt
	}
	qc := e.SyncQueueControl()

	laneDecision := e.resolveMessageLane(ctx, cleanPrompt, rawUserText, hasExistingTask, existingTask.Lane, resetPending, explicitLane, roleHandle, readOnly)
	taskLane := ""
	routeReason := ""
	priority := "P1"
	if e.lanesEnabled() {
		taskLane = laneDecision.Lane
		routeReason = laneDecision.Reason
		if taskLane == LaneOps {
			priority = "P0"
		}
		if hasExistingTask && !resetPending && explicitLane != "" && existingTask.Lane != "" && store.NormalizeLane(existingTask.Lane) != taskLane {
			// Owner explicitly forced a different lane inside an existing thread -> start a clean session on that lane.
			resumeMid = ""
			resumeSid = ""
			freshSession = true
		}
	}

	activeBefore := e.store.ListActiveTasks()
	queuedBefore := 0
	for _, t := range activeBefore {
		if t.Status == "queued" {
			if !e.lanesEnabled() || store.NormalizeLane(t.Lane) == store.NormalizeLane(taskLane) {
				queuedBefore++
			}
		}
	}
	qPos := queuedBefore + 1
	e.mu.Lock()
	targetPool, _ := e.poolForLaneLocked(taskLane)
	e.mu.Unlock()
	inUse := targetPool.InUse()
	limit := targetPool.Limit()
	lanePrefixMsg := ""
	if e.lanesEnabled() {
		if taskLane == LaneOps {
			lanePrefixMsg = "业务快车道 · "
		} else {
			lanePrefixMsg = "研发编码 · "
		}
	}
	initStep := fmt.Sprintf("%s已接单排队（当前槽位 %d/%d，目录 `%s`）", lanePrefixMsg, inUse, limit, cwdDisplayName(cwd))
	if qc.Paused {
		initStep = fmt.Sprintf("队列已暂停派发，已排第 %d 位等待恢复", qPos)
	} else if inUse >= limit {
		initStep = fmt.Sprintf("%s并发槽位已满（%d/%d），排第 %d 位等待开工", lanePrefixMsg, inUse, limit, qPos)
	}

	// Reserve taskID in e.inFlight while creating the initial progress card so the 1s background
	// StartQueueDispatcher cannot grab the queued task before ProgressCardID is persisted.
	e.mu.Lock()
	e.inFlight[taskID] = true
	e.mu.Unlock()
	reserved := true
	releaseInitReservation := func() {
		if !reserved {
			return
		}
		reserved = false
		e.mu.Lock()
		delete(e.inFlight, taskID)
		e.mu.Unlock()
	}
	defer releaseInitReservation()

	var coalescedIDs []string
	if len(valid) > 1 {
		for _, m := range valid {
			if m.MessageID != "" && m.MessageID != rootID {
				coalescedIDs = append(coalescedIDs, m.MessageID)
			}
		}
	}

	now := e.now()
	rec := store.TaskRecord{
		TaskID:              taskID,
		RootMessageID:       rootID,
		ChatID:              first.ChatID,
		CoalescedMessageIDs: coalescedIDs,
		Title:               title,
		Prompt:              cleanPrompt,
		CWD:                 cwd,
		Role:                roleName,
		RoleHandle:          roleHandle,
		ReadOnly:            readOnly,
		FreshSession:        freshSession,
		Priority:            priority,
		Source:              "lark",
		Lane:                taskLane,
		RouteReason:         routeReason,
		CurrentStep:         initStep,
		QueuePos:            qPos,
		PersonaMachineID:    resumeMid,
		PersonaSessionID:    resumeSid,
		Status:              "queued",
		LastActivityAt:      now,
		CreatedAt:           now,
	}
	created, overflowed, err := e.store.CreateQueuedTask(rec, qc.MaxQueueSize)
	if err != nil {
		return "", err
	}
	rec = created

	if len(valid) > 1 {
		_ = e.store.AddAudit("inbound_coalesced", fmt.Sprintf("已自动合并同批连续 %d 条飞书消息为单任务 %s（%s）", len(valid), taskID, title))
	}

	if e.commandBot != nil && replyTargetMsgID != "" {
		cardStatus := rec.Status
		cardStep := rec.CurrentStep
		cardBody := ""
		if overflowed {
			cardStatus = "queued"
			cardBody = fmt.Sprintf("当前等待队列已达上限（%d 条），已自动存入看板「暂存区（backlog）」，不会丢失。发送 `/queue` 查看队列或调整上限。", qc.MaxQueueSize)
		}
		card := cards.ProgressCardWithOptions(title, cardStatus, cardStep, cardBody, taskID, 0, e.progressCardOptions(rec))
		if cardID, err := e.commandBot.ReplyCard(ctx, replyTargetMsgID, card, true); err == nil {
			rec.ProgressCardID = cardID
			_ = e.store.SetTaskCardIDs(rec.TaskID, cardID, "")
		} else {
			// Persist initial receipt card into durable outbox so transient network errors never drop receipts.
			_, _, _ = e.store.EnqueueOutbox(store.OutboxItem{
				ID:             "obx_" + shortHex(6),
				IdempotencyKey: "receipt:init:" + taskID,
				Lane:           "command",
				Op:             "reply_card",
				TargetID:       replyTargetMsgID,
				InThread:       true,
				Card:           card,
				NextRetryAt:    time.Now().UTC().Add(retryBackoff(0)),
				LastError:      redact.Text(err.Error()),
			})
		}
	}

	releaseInitReservation()
	if !overflowed && !qc.Paused {
		e.dispatchReadyTasks()
	}
	return taskID, nil
}

const (
	defaultCardActionWritebackTimeout = 15 * time.Second
	defaultCardPatchTimeout           = 10 * time.Second
)
