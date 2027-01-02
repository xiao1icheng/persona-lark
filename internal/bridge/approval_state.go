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
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	globalApprovalsKVKey         = "bridge:global_approvals_v1"
	permissionGracePeriod        = 15 * time.Second
	pollErrorLogCooldown         = 10 * time.Minute
	maxTaskSupervisorInspect     = 8
	maxPlanFallbackSessions      = 12
	minNewCandidateRotationSlots = 2
	taskSupervisorCacheTTL       = 5 * time.Minute
	recentStoreSessionWindow     = 24 * time.Hour
	globalApprovalSyncTimeout    = 25 * time.Second
	recentlyResolvedTTL          = 2 * time.Minute
	maxApprovalTerminals         = 2048
	maxAutoQueuedProbes          = 2
	pendingResolvedPatchTTL      = 10 * time.Minute
	interactionLoopWindow        = 5 * time.Minute
	maxExternalPatchRetries      = 10
	maxResolvedPatchRetries      = 6
	defaultPatchRetryDelay       = 250 * time.Millisecond
)

type pendingResolvedCardPatch struct {
	chatID           string
	msgID            string
	card             map[string]any
	queuedAt         time.Time
	attempts         int
	inFlight         bool
	isConflictNotice bool
}

var (
	errSupervisorUnavailable      = errors.New("未找到对应督办会话，请在 Persona 客户端确认")
	errLegacyTaskNeedClientClick  = fmt.Errorf("该待拍板记录需在 Persona 客户端处理：%w", errSupervisorUnavailable)
	errScreenOptionUnmatched      = errors.New("未匹配到终端弹窗选项，请在 Persona 客户端确认")
	errUnsupportedInteractionKind = errors.New("暂不支持在飞书直接回写该类型交互，请在 Persona 客户端确认")
	errDesktopClientClickRequired = errors.New("该交互属于桌面客户端原生弹窗，请回到原客户端完成确认")
	errFormIncomplete             = errors.New("尚有必选问题未选择，请补全后再提交")
	errFormOtherMissingNote       = errors.New("选择了「其他」，请在该题下方的补充说明输入框填写你的具体决定")
)

type resolvedFingerprintEntry struct {
	chatID    string
	at        time.Time
	lastID    string
	cardMsgID string
	title     string
}

type cachedTaskSupervisor struct {
	updatedAt      string
	discoveryConvs []string
	cachedAt       time.Time
}

type roundTaskDetailFetch struct {
	detail *persona.TaskDetail
	err    error
}

// GlobalTaskInspector is an optional PersonaAPI capability implemented by *persona.Client
// to discover background Persona tasks waiting on owner decisions (phase == "needs_you").
type GlobalTaskInspector interface {
	ListTasks(ctx context.Context) ([]persona.TaskSummary, error)
	GetTask(ctx context.Context, taskID string) (*persona.TaskDetail, error)
}

type globalApprovalRecord struct {
	Version    string   `json:"ver,omitempty"`
	Restricted []string `json:"restricted,omitempty"`
	Reassign   bool     `json:"reassign,omitempty"`
	Receipt    string   `json:"receipt,omitempty"`
	TimedOut   bool     `json:"timed_out,omitempty"`

	ChoiceHash               string                   `json:"choice_hash,omitempty"`
	Round                    string                   `json:"round,omitempty"`
	Since                    string                   `json:"since,omitempty"`
	DegradeReason            string                   `json:"degrade_reason,omitempty"`
	AlreadySubmitted         bool                     `json:"already_submitted,omitempty"`
	AutoQueuedOrigin         bool                     `json:"auto_queued_origin,omitempty"`
	AutoQueuedProbes         int                      `json:"auto_queued_probes,omitempty"`
	AutoQueuedPreexisting    bool                     `json:"auto_queued_preexisting,omitempty"`
	ConflictNoticePending    bool                     `json:"conflict_notice_pending,omitempty"`
	ConflictNotice           string                   `json:"conflict_notice,omitempty"`
	SubmittedAt              time.Time                `json:"submitted_at,omitempty"`
	ExpiresAt                string                   `json:"expires_at,omitempty"`
	Void                     bool                     `json:"void,omitempty"`
	NeedsPatch               bool                     `json:"needs_patch,omitempty"`
	Key                      string                   `json:"key"`                                  // ix:<id> | plan:<id> | taskneed:<id>@<since>
	Kind                     string                   `json:"kind"`                                 // interaction | plan | task_need
	QuestionID               string                   `json:"question_id,omitempty"`                // card button id (ixID, plan:<id>, taskask:<id>@<since>)
	Title                    string                   `json:"title"`                                // human-readable card title
	TaskTitle                string                   `json:"task_title,omitempty"`                 // reminder summary title
	ChatID                   string                   `json:"chat_id"`                              // Lark chat where the card was sent
	CardMsgID                string                   `json:"card_msg_id,omitempty"`                // Lark message_id for in-place PatchCard
	ConversationID           string                   `json:"conversation_id,omitempty"`            // Persona conversation/session owning this plan
	ContextMeta              string                   `json:"context_meta,omitempty"`               // compact source/session/dir meta strip
	PromptSummary            string                   `json:"prompt_summary,omitempty"`             // redacted summary retained for answered/reminder cards
	Deadline                 string                   `json:"deadline,omitempty"`                   // human-readable validity time e.g. "12/28 14:26 前有效"
	Options                  []string                 `json:"options,omitempty"`                    // interactive choices (empty when client-only)
	OptionDetails            []cards.ApprovalOption   `json:"option_details,omitempty"`             // structured labels/descriptions/recommended flags
	Questions                []cards.ApprovalQuestion `json:"questions,omitempty"`                  // structured questions for multi-question / multi-select forms
	IsForm                   bool                     `json:"is_form,omitempty"`                    // true when rendered as a Card 2.0 interactive form
	RequiresClientClick      bool                     `json:"requires_client_click,omitempty"`      // true when grants_execute or desktop native dialog requires client
	ClientTarget             string                   `json:"client_target,omitempty"`              // codex | antigravity | persona
	SessionURL               string                   `json:"session_url,omitempty"`                // validated Persona session/todo URL for open_url button
	ClientHint               string                   `json:"client_hint,omitempty"`                // client-specific guidance when RequiresClientClick is true
	Fingerprint              string                   `json:"fingerprint,omitempty"`                // stable logical interaction fingerprint across ID rotations
	LoopBreakEligible        bool                     `json:"loop_break_eligible,omitempty"`        // true when post-resolve re-appearance with new ID should trip loop breaker
	SupervisorTargetVerified bool                     `json:"supervisor_target_verified,omitempty"` // true only when explicit supervisor + machine ownership passed verification
	PendingExternalPatch     bool                     `json:"pending_external_patch,omitempty"`     // true after external resolution until PatchCard succeeds
	ExternalPatchAttempts    int                      `json:"external_patch_attempts,omitempty"`    // bounded retry counter for pending external-resolution PatchCard
	TaskID                   string                   `json:"task_id,omitempty"`                    // Persona todo_xxx id
	SupervisorSessionID      string                   `json:"supervisor_session_id,omitempty"`      // explicit supervisor session id for non-escalation reply
	SupervisorMachineID      string                   `json:"supervisor_machine_id,omitempty"`      // verified machine id matching SupervisorSessionID
	SentAt                   time.Time                `json:"sent_at"`
	LastRemindedAt           time.Time                `json:"last_reminded_at,omitempty"`
}

// isReadOnlyLiveConflict reports whether r tracks a non-task_need live conflict
// strictly read-only across polls (including group-chat active-turn cards),
// with no actionable buttons or form controls.
func (r globalApprovalRecord) isReadOnlyLiveConflict() bool {
	return r.Kind != "task_need" && r.DegradeReason == "conflict" && r.RequiresClientClick && len(r.Options) == 0 && !r.IsForm
}

// approvalUnchangedForExternalClose reports whether two snapshots represent the
// exact same tracked approval state for external-closure retirement. Any record
// created or mutated after the poll fetched its upstream snapshot must not be
// retired by that stale snapshot.
func approvalUnchangedForExternalClose(before, after globalApprovalRecord) bool {
	return before.Key == after.Key &&
		before.Kind == after.Kind &&
		before.QuestionID == after.QuestionID &&
		before.ChatID == after.ChatID &&
		before.CardMsgID == after.CardMsgID &&
		before.ConversationID == after.ConversationID &&
		before.DegradeReason == after.DegradeReason &&
		before.AlreadySubmitted == after.AlreadySubmitted &&
		before.AutoQueuedOrigin == after.AutoQueuedOrigin &&
		before.AutoQueuedProbes == after.AutoQueuedProbes &&
		before.RequiresClientClick == after.RequiresClientClick &&
		before.PendingExternalPatch == after.PendingExternalPatch &&
		before.Version == after.Version &&
		before.Fingerprint == after.Fingerprint &&
		before.SentAt.Equal(after.SentAt) &&
		before.SubmittedAt.Equal(after.SubmittedAt)
}

// A closed bridge action is not proof that the underlying operation succeeded.
// Legacy versions stored auto-approved HTTP 202 receipts in Terminal as well;
// upgraded builds intentionally keep existing Terminal entries read-only and
// never migrate or replay them automatically so already-consumed actions cannot
// be executed twice.
type approvalTerminal struct {
	At       int64  `json:"at"`
	Conflict bool   `json:"conflict,omitempty"`
	CardRef  string `json:"card_ref,omitempty"`
	SeenLive bool   `json:"seen_live,omitempty"`
}

func hasTrimmableTerminalOverflow(st globalApprovalsState) bool {
	nonLive := 0
	for _, t := range st.Terminal {
		if !t.SeenLive {
			nonLive++
			if nonLive > maxApprovalTerminals {
				return true
			}
		}
	}
	return false
}

// autoQueuedApproval tracks an auto-approved interaction whose Hub writeback
// returned HTTP 202 / answer_queued (or a preexisting 409 answer_queued).
// Unlike approvalTerminal (confirmed closed), a fresh queued receipt may be
// dropped by the Hub and revert to pending after approvalWait; a preexisting
// receipt (Preexisting=true) belongs to another actor and must never be replayed
// or re-armed as a clickable manual card.
type autoQueuedApproval struct {
	QueuedAt    time.Time `json:"queued_at"`
	Probes      int       `json:"probes,omitempty"`
	Fallback    bool      `json:"fallback,omitempty"`
	Preexisting bool      `json:"preexisting,omitempty"`
	// In-memory-only markers used inside e.pendingAutoQueued when a terminal
	// finishApproval write failed transiently and must be retried safely.
	PendingTerminal  bool   `json:"-"`
	TerminalConflict bool   `json:"-"`
	TerminalExternal bool   `json:"-"`
	TerminalCardRef  string `json:"-"`
}

func (q autoQueuedApproval) expired(now time.Time) bool {
	if q.QueuedAt.IsZero() {
		return true
	}
	return now.Sub(q.QueuedAt) >= approvalWait
}

func (q autoQueuedApproval) equal(other autoQueuedApproval) bool {
	return q.QueuedAt.Equal(other.QueuedAt) &&
		q.Probes == other.Probes &&
		q.Fallback == other.Fallback &&
		q.Preexisting == other.Preexisting &&
		q.PendingTerminal == other.PendingTerminal &&
		q.TerminalConflict == other.TerminalConflict &&
		q.TerminalExternal == other.TerminalExternal &&
		q.TerminalCardRef == other.TerminalCardRef
}

func hasRedundantAutoQueued(st globalApprovalsState) bool {
	for key := range st.AutoQueued {
		if _, closed := st.Terminal[key]; closed {
			return true
		}
		if _, tracked := st.Items[key]; tracked {
			return true
		}
	}
	return false
}

func pruneSafeAutoQueued(st *globalApprovalsState) {
	for key := range st.AutoQueued {
		if _, closed := st.Terminal[key]; closed {
			delete(st.AutoQueued, key)
			continue
		}
		if _, tracked := st.Items[key]; tracked {
			delete(st.AutoQueued, key)
		}
	}
}

func isRetirableAutoQueuedItem(r globalApprovalRecord) bool {
	return !r.PendingExternalPatch && (r.AutoQueuedPreexisting || (r.AutoQueuedOrigin && r.AlreadySubmitted))
}

func autoQueuedActiveCount(st globalApprovalsState) int {
	n := 0
	for key := range st.AutoQueued {
		if _, closed := st.Terminal[key]; closed {
			continue
		}
		if _, tracked := st.Items[key]; tracked {
			continue
		}
		n++
	}
	for key, rec := range st.Items {
		if _, closed := st.Terminal[key]; closed {
			continue
		}
		if isRetirableAutoQueuedItem(rec) {
			n++
		}
	}
	return n
}

type globalApprovalsState struct {
	Terminal    map[string]approvalTerminal     `json:"terminal,omitempty"`
	AutoQueued  map[string]autoQueuedApproval   `json:"auto_queued,omitempty"`
	PatchReview []string                        `json:"patch_review,omitempty"`
	Rounds      []*roundLock                    `json:"rounds,omitempty"`
	Items       map[string]globalApprovalRecord `json:"items"`
}

func (e *Engine) approvals(edit func(*globalApprovalsState) error) (st globalApprovalsState, err error) {
	if e.store == nil {
		return st, errors.New("missing approval store")
	}
	err = e.store.MutateApprovalsFenced(globalApprovalsKVKey, e.LeaderEpoch(), e.LeaderOwner, func(raw string) (any, map[string]string, error) {
		if raw == "" {
			st.Items = map[string]globalApprovalRecord{}
		} else if err := json.Unmarshal([]byte(raw), &st); err != nil || st.Items == nil {
			return nil, nil, errors.New("invalid approval state")
		}
		// Migrate phase-one cards before even the first poll or callback can see them.
		legacy := len(st.Rounds) == 0
		if legacy {
			for k, r := range st.Items {
				if _, err := st.guard(&r, e.now()); err != nil {
					return nil, nil, err
				}
				st.Items[k] = r
			}
		}
		if edit != nil {
			if err := edit(&st); err != nil {
				return nil, nil, err
			}
		} else if (!legacy || len(st.Rounds) == 0) && !hasTrimmableTerminalOverflow(st) && !hasRedundantAutoQueued(st) {
			return nil, nil, nil
		}
		if len(st.Terminal) > maxApprovalTerminals {
			keys := make([]string, 0, len(st.Terminal))
			for key, term := range st.Terminal {
				// Never evict terminal records (including legacy 202 entries) that a
				// Hub snapshot still observes as live/pending, and never let live-pinned
				// guards evict freshly written non-live terminals.
				if term.SeenLive {
					continue
				}
				keys = append(keys, key)
			}
			if len(keys) > maxApprovalTerminals {
				sort.Slice(keys, func(i, j int) bool {
					a, b := st.Terminal[keys[i]].At, st.Terminal[keys[j]].At
					return a < b || a == b && keys[i] < keys[j]
				})
				for _, key := range keys[:len(keys)-maxApprovalTerminals] {
					delete(st.Terminal, key)
				}
			}
		}
		// Never evict active/in-flight auto_queued guards (evicting them causes replay
		// storms); only drop entries already superseded by Terminal or Items.
		pruneSafeAutoQueued(&st)
		reasons := map[string]string{}
		for key, r := range st.Items {
			reasons[key] = r.DegradeReason
		}
		return st, reasons, nil
	})
	if errors.Is(err, errRoundCapacity) {
		_ = e.store.AddAudit("approval_capacity", errRoundCapacity.Error())
	}
	if err != nil {
		return globalApprovalsState{}, err
	}
	return st, nil
}

func (e *Engine) loadGlobalApprovalsState() globalApprovalsState {
	st, _ := e.approvals(nil)
	return st
}

// Recheck the lease, recipient and observed record after slow upstream reads.
func (e *Engine) currentApproval(r globalApprovalRecord, chat string) bool {
	st, err := e.approvals(nil)
	cur := st.Items[r.Key]
	if err != nil || chat == "" || chat != e.resolveGlobalApprovalTargetChat() || r.CardMsgID != "" && r.ChatID != chat || !cur.LastRemindedAt.Equal(r.LastRemindedAt) {
		return false
	}
	r.LastRemindedAt = cur.LastRemindedAt // JSON drops the monotonic clock.
	return reflect.DeepEqual(cur, r)
}

var errApprovalChanged = errors.New("拍板状态已变化，请查看原卡")

// Compare only the observed key, including its message identity. Never replace
// another process's snapshot or delete the replacement card on a late retry.
func (e *Engine) swapApproval(prev globalApprovalRecord, next *globalApprovalRecord) error {
	_, err := e.approvals(func(st *globalApprovalsState) error {
		if !reflect.DeepEqual(st.Items[prev.Key], prev) {
			return errApprovalChanged
		}
		if next == nil || prev.Key != next.Key {
			delete(st.Items, prev.Key)
			if next == nil {
				return nil
			}
			if _, exists := st.Items[next.Key]; exists {
				return errApprovalChanged
			}
		}
		st.Items[next.Key] = *next
		return nil
	})
	return err
}

func (e *Engine) retireAutoQueuedItem(prev globalApprovalRecord, fallback bool) (autoQueuedApproval, bool, error) {
	var retired autoQueuedApproval
	wrote := false
	now := e.now()
	_, err := e.approvals(func(st *globalApprovalsState) error {
		cur, ok := st.Items[prev.Key]
		if !ok || !reflect.DeepEqual(cur, prev) {
			return errApprovalChanged
		}
		delete(st.Items, prev.Key)
		if _, closed := st.Terminal[prev.Key]; closed {
			return nil
		}
		if cur.AutoQueuedPreexisting {
			if st.AutoQueued == nil {
				st.AutoQueued = make(map[string]autoQueuedApproval)
			}
			ts := cur.SubmittedAt
			if ts.IsZero() {
				ts = now
			}
			retired = autoQueuedApproval{
				QueuedAt:    ts,
				Probes:      maxAutoQueuedProbes,
				Preexisting: true,
			}
			st.AutoQueued[prev.Key] = retired
			wrote = true
			return nil
		}
		if cur.AutoQueuedOrigin && cur.AlreadySubmitted {
			if st.AutoQueued == nil {
				st.AutoQueued = make(map[string]autoQueuedApproval)
			}
			probes := cur.AutoQueuedProbes
			if probes < 1 {
				probes = 1
			}
			fb := fallback
			if fb && probes < maxAutoQueuedProbes {
				probes = maxAutoQueuedProbes
			}
			retired = autoQueuedApproval{
				QueuedAt: cur.SubmittedAt,
				Probes:   probes,
				Fallback: fb,
			}
			st.AutoQueued[prev.Key] = retired
			wrote = true
		}
		return nil
	})
	return retired, wrote, err
}

func (e *Engine) needsPreWriteTerminalLivenessSync() bool {
	if e.store == nil || e.persona == nil {
		return false
	}
	st := e.loadGlobalApprovalsState()
	if len(st.Terminal) < maxApprovalTerminals {
		return false
	}
	for k, term := range st.Terminal {
		if strings.HasPrefix(k, "ix:") && !term.SeenLive {
			return true
		}
	}
	return false
}

func (e *Engine) preSyncTerminalLiveness(ctx context.Context, now time.Time) {
	if e.store == nil || e.persona == nil || ctx == nil {
		return
	}
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	ixList, err := e.persona.ListInteractions(listCtx)
	cancel()
	if err != nil {
		return
	}
	liveIx := make(map[string]bool, len(ixList))
	for _, ix := range ixList {
		if strings.TrimSpace(ix.ID) == "" || isNoiseScreenInteraction(ix) {
			continue
		}
		liveIx["ix:"+ix.ID] = true
	}
	if st := e.loadGlobalApprovalsState(); len(st.Terminal) > 0 {
		e.syncTerminalLiveness(st.Terminal, liveIx, true, nil, false, now)
	}
}

func (e *Engine) syncTerminalLiveness(initial map[string]approvalTerminal, liveIx map[string]bool, ixOK bool, livePlan map[string]bool, planComplete bool, now time.Time) {
	if len(initial) == 0 || (!ixOK && !planComplete) {
		return
	}
	if now.IsZero() {
		now = e.now()
	}
	cutoff := now.Add(-7 * 24 * time.Hour).Unix()
	var toDelete []string
	toUpdate := map[string]bool{}
	for key, term := range initial {
		var relevant, isLive bool
		if strings.HasPrefix(key, "ix:") && ixOK {
			relevant = true
			isLive = liveIx[key]
		} else if strings.HasPrefix(key, "plan:") && planComplete {
			relevant = true
			isLive = livePlan[key]
		}
		if !relevant {
			continue
		}
		if isLive {
			if !term.SeenLive {
				toUpdate[key] = true
			}
		} else if term.At < cutoff {
			toDelete = append(toDelete, key)
		} else if term.SeenLive {
			toUpdate[key] = false
		}
	}
	if len(toDelete) == 0 && len(toUpdate) == 0 {
		return
	}
	_, _ = e.approvals(func(st *globalApprovalsState) error {
		for _, key := range toDelete {
			if st.Terminal[key] == initial[key] {
				delete(st.Terminal, key)
			}
		}
		for key, seenLive := range toUpdate {
			if cur, ok := st.Terminal[key]; ok && cur == initial[key] {
				cur.SeenLive = seenLive
				st.Terminal[key] = cur
			}
		}
		return nil
	})
}

func (e *Engine) clearConflictNoticePending(qid, mid string) {
	if e.store == nil {
		return
	}
	norm := normalizeResolvedPatchKey(qid)
	mid = strings.TrimSpace(mid)
	if norm == "" && mid == "" {
		return
	}
	_, _ = e.approvals(func(st *globalApprovalsState) error {
		if norm != "" {
			key := approvalKey(norm)
			if cur, ok := st.Items[key]; ok && cur.ConflictNoticePending && (mid == "" || cur.CardMsgID == mid) {
				cur.ConflictNoticePending = false
				cur.ConflictNotice = ""
				if cur.AutoQueuedPreexisting {
					cur.NeedsPatch = false
				}
				st.Items[key] = cur
				return nil
			}
		}
		if mid != "" {
			for k, cur := range st.Items {
				if cur.CardMsgID == mid && cur.ConflictNoticePending {
					cur.ConflictNoticePending = false
					cur.ConflictNotice = ""
					if cur.AutoQueuedPreexisting {
						cur.NeedsPatch = false
					}
					st.Items[k] = cur
				}
			}
		}
		return nil
	})
}

func (e *Engine) isActiveSession(sessionID string) bool {
	sid := strings.TrimSpace(sessionID)
	if sid == "" || e.store == nil {
		return false
	}
	for _, rec := range e.store.ListActiveTasks() {
		if (rec.Status == "running" || rec.Status == "waiting") && strings.TrimSpace(rec.PersonaSessionID) == sid {
			return true
		}
	}
	return false
}

func (e *Engine) retireAbsentAutoQueued(initial map[string]autoQueuedApproval, liveIx map[string]bool, now time.Time) {
	if len(initial) == 0 {
		return
	}
	if now.IsZero() {
		now = e.now()
	}
	var closedQueued []string
	for key := range initial {
		if !liveIx[key] {
			closedQueued = append(closedQueued, key)
		}
	}
	if len(closedQueued) == 0 {
		return
	}
	_, _ = e.approvals(func(st *globalApprovalsState) error {
		for _, key := range closedQueued {
			if cur, ok := st.AutoQueued[key]; ok && cur.equal(initial[key]) {
				delete(st.AutoQueued, key)
				if st.Terminal == nil {
					st.Terminal = make(map[string]approvalTerminal)
				}
				if _, already := st.Terminal[key]; !already {
					st.Terminal[key] = approvalTerminal{At: now.Unix(), Conflict: cur.Preexisting}
				}
			}
		}
		return nil
	})
}

// isNoiseScreenInteraction returns true for non-blocking terminal CLI nag/upsell prompts
// (such as Codex's "Approaching rate limits / Switch to <cheap model>") that must not spam Lark approval cards.
func isNoiseScreenInteraction(ix persona.Interaction) bool {
	return persona.IsNoiseScreenInteraction(ix)
}

func tailNonEmptyLines(raw string, maxLines int) string {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var clean []string
	for _, l := range lines {
		if t := strings.TrimSpace(l); t != "" {
			clean = append(clean, t)
		}
	}
	if len(clean) > maxLines {
		clean = clean[len(clean)-maxLines:]
	}
	return strings.Join(clean, "\n")
}

func resolveScreenOptionKey(ix persona.Interaction, ans string) (key string, dismiss bool, ok bool) {
	want := strings.TrimSpace(ans)
	if want == "" {
		return "", false, false
	}
	if want == "忽略" || want == "取消" || strings.EqualFold(want, "dismiss") {
		return "", true, true
	}
	if ix.Dialog == nil {
		return "", false, false
	}
	for _, opt := range ix.Dialog.Options {
		lbl := strings.TrimSpace(opt.Label)
		k := strings.TrimSpace(opt.Key)
		if k == "" {
			continue
		}
		if strings.EqualFold(want, lbl) || strings.EqualFold(want, k) || (lbl != "" && want == k+". "+lbl) {
			return k, false, true
		}
	}
	return "", false, false
}

func cloneApprovalQuestions(src []cards.ApprovalQuestion) []cards.ApprovalQuestion {
	if len(src) == 0 {
		return nil
	}
	out := make([]cards.ApprovalQuestion, len(src))
	for i, q := range src {
		q.Options = append([]cards.ApprovalOption(nil), q.Options...)
		out[i] = q
	}
	return out
}

func (e *Engine) snapshotGlobalApprovalsState() globalApprovalsState {
	return e.loadGlobalApprovalsState()
}

func (e *Engine) isGlobalApprovalTracked(key string) bool {
	if strings.TrimSpace(key) == "" {
		return false
	}
	e.globalApprovalsMu.Lock()
	defer e.globalApprovalsMu.Unlock()
	r, err := e.trackedApproval(key)
	return err != nil || r != nil
}

func (e *Engine) pruneRecentlyResolvedLocked(now time.Time) {
	for k, ts := range e.recentlyResolved {
		if now.Sub(ts) >= recentlyResolvedTTL {
			delete(e.recentlyResolved, k)
		}
	}
}

func (e *Engine) prunePendingPatches(now time.Time) {
	var expired []string
	e.mu.Lock()
	for k, rec := range e.pendingResolvedPatches {
		if !rec.inFlight && (now.Sub(rec.queuedAt) >= pendingResolvedPatchTTL || rec.attempts >= maxResolvedPatchRetries) {
			expired = append(expired, rec.msgID)
			delete(e.pendingResolvedPatches, k)
		}
	}
	e.mu.Unlock()
	for _, mid := range expired {
		e.warnUnpatched(mid)
	}
}

func (e *Engine) isRecentlyResolvedLocked(key string, now time.Time) bool {
	k := strings.TrimSpace(key)
	if k == "" || len(e.recentlyResolved) == 0 {
		return false
	}
	ts, ok := e.recentlyResolved[k]
	return ok && now.Sub(ts) < recentlyResolvedTTL
}

// markRecentlyResolved records round-qualified/unique approval keys (NEVER bare taskask:<id>)
// so slow background snapshots cannot resurrect recently completed cards and late callbacks cannot double-patch.
func (e *Engine) markRecentlyResolved(now time.Time, keys ...string) {
	if now.IsZero() {
		now = e.now()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.recentlyResolved == nil {
		e.recentlyResolved = map[string]time.Time{}
	}
	e.pruneRecentlyResolvedLocked(now)
	for _, raw := range keys {
		k := strings.TrimSpace(raw)
		if k == "" {
			continue
		}
		// Guard against ever storing bare taskask:<id> without round suffix so consecutive rounds are never swallowed.
		if strings.HasPrefix(k, "taskask:") && !strings.Contains(k, "@") {
			continue
		}
		e.recentlyResolved[k] = now
	}
}

func (e *Engine) isRecentlyResolved(qid string, now time.Time) bool {
	k := strings.TrimSpace(qid)
	if k == "" {
		return false
	}
	if now.IsZero() {
		now = e.now()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pruneRecentlyResolvedLocked(now)
	if e.isRecentlyResolvedLocked(k, now) {
		return true
	}
	if !strings.HasPrefix(k, "ix:") && !strings.HasPrefix(k, "plan:") && !strings.HasPrefix(k, "taskask:") && !strings.HasPrefix(k, "taskneed:") {
		if e.isRecentlyResolvedLocked("ix:"+k, now) {
			return true
		}
	}
	return false
}

// tryClaimApprovalSend atomically verifies that neither globalApprovalsState, pendingQ,
// claimingQIDs, resolvingQIDs, nor recentlyResolved already own/resolved this approval item,
// and claims claimKey in-flight. Lock order strictly follows globalApprovalsMu -> mu.
func (e *Engine) tryClaimApprovalSend(claimKey, pendingQKey, globalStateKey string) bool {
	return e.tryClaimApprovalSendAt(e.now(), claimKey, pendingQKey, globalStateKey)
}

func (e *Engine) tryClaimApprovalSendAt(now time.Time, claimKey, pendingQKey, globalStateKey string) bool {
	if strings.TrimSpace(claimKey) == "" {
		return false
	}
	if now.IsZero() {
		now = e.now()
	}
	e.globalApprovalsMu.Lock()
	defer e.globalApprovalsMu.Unlock()
	st, err := e.approvals(nil)
	if err != nil {
		return false
	}
	if globalStateKey != "" {
		if _, exists := st.Items[globalStateKey]; exists {
			return false
		}
		if _, closed := st.Terminal[globalStateKey]; closed {
			return false
		}
		if q, queued := st.AutoQueued[globalStateKey]; queued && (q.Preexisting || (!q.Fallback && !q.expired(now))) {
			return false
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pruneRecentlyResolvedLocked(now)
	if e.claimingQIDs == nil {
		e.claimingQIDs = map[string]bool{}
	}
	if e.claimingQIDs[claimKey] {
		return false
	}
	if e.isRecentlyResolvedLocked(claimKey, now) ||
		(pendingQKey != "" && e.isRecentlyResolvedLocked(pendingQKey, now)) ||
		(globalStateKey != "" && e.isRecentlyResolvedLocked(globalStateKey, now)) {
		return false
	}
	if pendingQKey != "" {
		if _, exists := e.pendingQ[pendingQKey]; exists {
			return false
		}
		if e.resolvingQIDs[pendingQKey] {
			return false
		}
	}
	if globalStateKey != "" {
		if e.resolvingQIDs[globalStateKey] {
			return false
		}
		if _, pendingPersist := e.pendingAutoQueued[globalStateKey]; pendingPersist {
			return false
		}
	}
	e.claimingQIDs[claimKey] = true
	return true
}

func (e *Engine) releaseApprovalClaim(claimKey string) {
	if strings.TrimSpace(claimKey) == "" {
		return
	}
	e.mu.Lock()
	delete(e.claimingQIDs, claimKey)
	e.mu.Unlock()
}

func (e *Engine) invalidateCard(ctx context.Context, mid string) {
	card := cards.AnsweredCardWithSpec(cards.AnsweredCardSpec{Title: "卡片已失效", IsVoid: true})
	if _, err := e.approvals(nil); err == nil && ctx.Err() == nil {
		if err := e.commandBot.PatchCard(ctx, mid, card); err == nil || isPermanentLarkMessageGoneError(err) {
			e.clearPendingResolvedPatch("", mid)
			return
		}
	}
	e.recordPendingResolvedPatch(ctx, "", mid, card, e.now())
}

func (e *Engine) finishSend(ctx context.Context, claim string, r globalApprovalRecord) error {
	err := e.commitGlobalApprovalSent(claim, r)
	if err != nil && r.CardMsgID != "" {
		e.invalidateCard(ctx, r.CardMsgID)
	}
	return err
}

func (e *Engine) commitGlobalApprovalSent(claimKey string, rec globalApprovalRecord) error {
	defer e.releaseApprovalClaim(claimKey)
	e.globalApprovalsMu.Lock()
	defer e.globalApprovalsMu.Unlock()
	// Snapshot before taking the store lock, but let durable closure win:
	// finishSend must invalidate a card that arrived after its approval closed.
	recent := e.isRecentlyResolved(rec.QuestionID, e.now()) || e.isRecentlyResolved(rec.Key, e.now())
	_, err := e.approvals(func(st *globalApprovalsState) error {
		if terminal, closed := st.Terminal[rec.Key]; closed {
			// A callback can finish before SendCard returns. Preserve its
			// result on that exact card, but void any other late delivery.
			if rec.CardMsgID != "" && terminal.CardRef == safeAuditRef(rec.CardMsgID) {
				return nil
			}
			return errApprovalChanged
		}
		if recent {
			return nil
		}
		if cur, ok := st.Items[rec.Key]; ok {
			if cur.CardMsgID != rec.CardMsgID {
				return errApprovalChanged
			}
			return nil
		}
		if q, hasQ := st.AutoQueued[rec.Key]; hasQ {
			if q.Preexisting {
				return errApprovalChanged
			}
			if rec.AlreadySubmitted && !rec.AutoQueuedOrigin {
				rec.AutoQueuedOrigin = true
				if q.Probes > rec.AutoQueuedProbes {
					rec.AutoQueuedProbes = q.Probes
				}
				if !q.QueuedAt.IsZero() {
					rec.SubmittedAt = q.QueuedAt
				}
				if q.expired(e.now()) {
					rec.timeout()
				}
			}
		}
		if _, err := st.guard(&rec, e.now()); err != nil {
			return err
		}
		delete(st.AutoQueued, rec.Key)
		st.Items[rec.Key] = rec
		return nil
	})
	return err
}

func (e *Engine) backfillTrackedPlanConversation(key, convID string) {
	if strings.TrimSpace(key) == "" || strings.TrimSpace(convID) == "" {
		return
	}
	e.globalApprovalsMu.Lock()
	defer e.globalApprovalsMu.Unlock()
	st := e.loadGlobalApprovalsState()
	existing, ok := st.Items[key]
	e.mu.Lock()
	resolving := e.resolvingQIDs[key] || e.resolvingQIDs[existing.QuestionID]
	e.mu.Unlock()
	if resolving || !ok || existing.PendingExternalPatch || strings.TrimSpace(existing.ConversationID) != "" {
		return
	}
	existing.ConversationID = strings.TrimSpace(convID)
	_ = e.swapApproval(st.Items[key], &existing)
}

func (e *Engine) clearResolvingQID(qid string) {
	if strings.TrimSpace(qid) == "" {
		return
	}
	e.mu.Lock()
	delete(e.resolvingQIDs, qid)
	e.mu.Unlock()
}

func (e *Engine) pruneRecentlyResolvedFPsLocked(now time.Time) {
	if len(e.recentResolvedFPs) == 0 {
		return
	}
	for fp, ent := range e.recentResolvedFPs {
		if now.Sub(ent.at) >= interactionLoopWindow {
			delete(e.recentResolvedFPs, fp)
		}
	}
}

func (e *Engine) markRecentlyResolvedFP(now time.Time, fp, ixID, chatID, cardMsgID, title string) {
	fp = strings.TrimSpace(fp)
	if fp == "" {
		return
	}
	if now.IsZero() {
		now = e.now()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.recentResolvedFPs == nil {
		e.recentResolvedFPs = map[string]resolvedFingerprintEntry{}
	}
	e.pruneRecentlyResolvedFPsLocked(now)
	e.recentResolvedFPs[fp] = resolvedFingerprintEntry{
		at:     now,
		chatID: chatID, lastID: strings.TrimSpace(ixID),
		cardMsgID: strings.TrimSpace(cardMsgID),
		title:     strings.TrimSpace(title),
	}
}

func (e *Engine) lookupRecentResolvedFP(fp, currentID string, now time.Time) (resolvedFingerprintEntry, bool) {
	fp = strings.TrimSpace(fp)
	if fp == "" {
		return resolvedFingerprintEntry{}, false
	}
	if now.IsZero() {
		now = e.now()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pruneRecentlyResolvedFPsLocked(now)
	ent, ok := e.recentResolvedFPs[fp]
	if !ok {
		return resolvedFingerprintEntry{}, false
	}
	if strings.TrimSpace(currentID) != "" && ent.lastID == strings.TrimSpace(currentID) {
		return resolvedFingerprintEntry{}, false
	}
	return ent, true
}

func (e *Engine) degradeTrackedApprovalToClientOnly(key, clientHint string) error {
	if strings.TrimSpace(key) == "" {
		return nil
	}
	e.globalApprovalsMu.Lock()
	defer e.globalApprovalsMu.Unlock()
	st := e.loadGlobalApprovalsState()
	rec, ok := st.Items[key]
	if !ok || rec.PendingExternalPatch {
		return nil
	}
	rec.RequiresClientClick = true
	rec.DegradeReason = "desktop_native"
	rec.IsForm = false
	rec.Options = nil
	rec.OptionDetails = nil
	if strings.TrimSpace(clientHint) != "" {
		rec.ClientHint = strings.TrimSpace(clientHint)
	}
	return e.swapApproval(st.Items[key], &rec)
}

// migrateTrackedInteractionOnRotation atomically moves an existing tracked interaction record
// from oldKey to newKey when upstream rotates the interaction ID (e.g. antigravity-desktop-<hash>-1 -> -2)
// for the exact same logical fingerprint. It returns the updated record and whether an interactive
// button card just tripped the loop circuit breaker (requiring an in-place downgrade patch).
func (e *Engine) migrateTrackedInteractionOnRotation(oldKey string, newIx persona.Interaction, clientHint string) (globalApprovalRecord, bool, bool) {
	newKey := "ix:" + strings.TrimSpace(newIx.ID)
	if strings.TrimSpace(oldKey) == "" || newKey == "ix:" || oldKey == newKey {
		return globalApprovalRecord{}, false, false
	}
	e.globalApprovalsMu.Lock()
	defer e.globalApprovalsMu.Unlock()
	st := e.loadGlobalApprovalsState()
	cur, ok := st.Items[oldKey]
	if !ok || cur.PendingExternalPatch || cur.AlreadySubmitted || (cur.blocked() && !cur.isReadOnlyLiveConflict()) {
		return globalApprovalRecord{}, false, false
	}
	if !cur.LoopBreakEligible || strings.TrimSpace(cur.Fingerprint) == "" || cur.Fingerprint != interactionFingerprint(newIx) || !shouldLoopBreakOnFingerprint(newIx) {
		return globalApprovalRecord{}, false, false
	}
	if cur.ConversationID != "" && strings.TrimSpace(newIx.SessionID) != "" && cur.ConversationID != strings.TrimSpace(newIx.SessionID) {
		return globalApprovalRecord{}, false, false
	}
	if _, exists := st.Items[newKey]; exists {
		return globalApprovalRecord{}, false, false
	}
	if _, closed := st.Terminal[newKey]; closed {
		return globalApprovalRecord{}, false, false
	}
	if _, queued := st.AutoQueued[newKey]; queued {
		return globalApprovalRecord{}, false, false
	}
	e.mu.Lock()
	_, pendingNew := e.pendingQ[newIx.ID]
	_, pendingNewKey := e.pendingQ[newKey]
	inFlight := pendingNew || pendingNewKey ||
		e.resolvingQIDs[cur.QuestionID] || e.resolvingQIDs[oldKey] ||
		e.resolvingQIDs[newIx.ID] || e.resolvingQIDs[newKey] ||
		e.claimingQIDs[newKey] || e.claimingQIDs[newIx.ID]
	e.mu.Unlock()
	if inFlight {
		return globalApprovalRecord{}, false, false
	}
	trippedLoop := !cur.RequiresClientClick
	cur.Key = newKey
	cur.QuestionID = newIx.ID
	if trippedLoop {
		cur.RequiresClientClick = true
		cur.DegradeReason = "loop_breaker"
		cur.IsForm = false
		cur.Options = nil
		cur.OptionDetails = nil
		if strings.TrimSpace(clientHint) != "" {
			cur.ClientHint = strings.TrimSpace(clientHint)
		}
	}
	if e.swapApproval(st.Items[oldKey], &cur) != nil {
		return globalApprovalRecord{}, false, false
	}
	return cur, trippedLoop, true
}

func isAllASCIIUint(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isQuestionMultiSelect(q map[string]any) bool {
	if q == nil {
		return false
	}
	for _, k := range []string{"multi_select", "is_multi_select", "multiSelect"} {
		if b, ok := q[k].(bool); ok && b {
			return true
		}
	}
	return false
}

func isAntigravityDesktopInteraction(ix persona.Interaction) bool {
	id := strings.ToLower(strings.TrimSpace(ix.ID))
	sid := strings.ToLower(strings.TrimSpace(ix.SessionID))
	agent := strings.ToLower(strings.TrimSpace(ix.Agent))
	return strings.HasPrefix(id, "antigravity-desktop-") ||
		strings.HasPrefix(sid, "desktop-agy-") ||
		agent == "antigravity-desktop"
}

var desktopThreadID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

func isCodexDesktopInteraction(ix persona.Interaction) bool {
	id := strings.ToLower(strings.TrimSpace(ix.ID))
	sid := strings.ToLower(strings.TrimSpace(ix.SessionID))
	agent := strings.ToLower(strings.TrimSpace(ix.Agent))
	if agent == "codex-desktop" || strings.HasPrefix(id, "codex-desktop-") || strings.HasPrefix(sid, "desktop-codex-") {
		return true
	}
	// Older Codex Desktop versions identify native questions by a raw UUID thread.
	return strings.HasPrefix(id, "cxq_") && desktopThreadID.MatchString(sid)
}

func isMultiQuestionOrMultiSelect(ix persona.Interaction) bool {
	if !strings.EqualFold(strings.TrimSpace(ix.Kind), "question") && strings.TrimSpace(ix.Kind) != "" {
		return false
	}
	if len(ix.Questions) > 1 {
		return true
	}
	for _, q := range ix.Questions {
		if isQuestionMultiSelect(q) {
			return true
		}
	}
	return false
}

// interactionClientTarget returns the whitelisted desktop client identifier for client-handoff actions.
func interactionClientTarget(ix persona.Interaction) string {
	if isAntigravityDesktopInteraction(ix) {
		return "antigravity"
	}
	if isCodexDesktopInteraction(ix) {
		return "codex"
	}
	return "persona"
}

func interactionSessionURL(personaURL string, ix persona.Interaction) string {
	base := strings.TrimRight(strings.TrimSpace(personaURL), "/")
	if base == "" || strings.TrimSpace(ix.MachineID) == "" || strings.TrimSpace(ix.SessionID) == "" {
		return ""
	}
	return ValidatePersonaSessionURL(base, fmt.Sprintf("%s/s/%s/%s", base, ix.MachineID, ix.SessionID))
}

// interactionClientOnlyGuidance determines whether an interaction cannot be reliably resolved via
// Lark interactive controls (single-click buttons or Card 2.0 forms) and returns clear native-client guidance.
// Multi-question and multi-select prompts on Persona-managed sessions are handled directly via Card 2.0 forms.
func interactionClientOnlyGuidance(ix persona.Interaction) (bool, string) {
	if isAntigravityDesktopInteraction(ix) {
		return true, "Antigravity 桌面端原生弹窗暂不支持从飞书直接回写（点选不会生效且会反复重弹）。请回到 **Antigravity 桌面端** 完成确认，处理后本卡片会自动同步为已处理。"
	}
	if isCodexDesktopInteraction(ix) {
		return true, "Codex 桌面端原生弹窗暂不支持从飞书或网页端直接回写（会卡在排队态）。请回到 **Codex 桌面端** 完成确认，处理后本卡片会自动同步为已处理。"
	}
	return false, ""
}

// interactionFingerprint returns a stable logical key across ID rotations
// (e.g. antigravity-desktop-<hex>-1 -> -2 -> -5, or re-emitted question prompts with a new ID).
func interactionFingerprint(ix persona.Interaction) string {
	lowID := strings.ToLower(strings.TrimSpace(ix.ID))
	if strings.HasPrefix(lowID, "antigravity-desktop-") {
		if idx := strings.LastIndex(lowID, "-"); idx > len("antigravity-desktop-") {
			tail := lowID[idx+1:]
			if isAllASCIIUint(tail) {
				return lowID[:idx]
			}
		}
		return lowID
	}
	sid := strings.TrimSpace(ix.SessionID)
	kind := strings.ToLower(strings.TrimSpace(ix.Kind))
	if sid == "" {
		return ""
	}
	parts := []string{sid, kind}
	switch kind {
	case "question", "":
		for _, q := range ix.Questions {
			if s, ok := q["question"].(string); ok && strings.TrimSpace(s) != "" {
				parts = append(parts, strings.TrimSpace(s))
			}
		}
		if len(parts) == 2 && strings.TrimSpace(ix.Summary) != "" {
			parts = append(parts, strings.TrimSpace(ix.Summary))
		}
	case "permission":
		p := strings.TrimSpace(ix.ToolName + "|" + ix.ToolTitle + "|" + ix.Command + "|" + ix.Summary)
		if p != "|||" {
			parts = append(parts, p)
		}
	case "plan":
		if strings.TrimSpace(ix.Summary) != "" {
			parts = append(parts, strings.TrimSpace(ix.Summary))
		}
	case "screen":
		if ix.Dialog != nil && strings.TrimSpace(ix.Dialog.Question) != "" {
			parts = append(parts, strings.TrimSpace(ix.Dialog.Question))
		} else if tail := tailNonEmptyLines(ix.Screen, 6); tail != "" {
			parts = append(parts, tail)
		}
	default:
		if strings.TrimSpace(ix.Summary) != "" {
			parts = append(parts, strings.TrimSpace(ix.Summary))
		}
	}
	if len(parts) <= 2 {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "fp:" + hex.EncodeToString(sum[:8])
}

// shouldLoopBreakOnFingerprint reports whether re-appearance of the same logical fingerprint
// with a new ID shortly after a Lark resolve indicates a broken writeback loop.
// Non-desktop permission prompts are excluded because an agent may legitimately ask twice for the same tool.
func shouldLoopBreakOnFingerprint(ix persona.Interaction) bool {
	if isAntigravityDesktopInteraction(ix) {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(ix.Kind)) {
	case "question", "", "plan", "screen":
		return true
	default:
		return false
	}
}

var immediatePermissionTools = map[string]bool{
	"watch_source":      true,
	"schedule_routine":  true,
	"delete_routine":    true,
	"schedule_followup": true,
	"cancel_followup":   true,
	"larkx_send":        true,
	"larkx_send_dm":     true,
	"larkx_edit":        true,
	"larkx_react":       true,
	"larkx_mark_read":   true,
	"larkx_recall":      true,
	"send_email":        true,
	"mail_send":         true,
	"imessage_send":     true,
}

var immediatePermissionTitleMarkers = []string{
	"盯事规则",
	"定时任务",
	"发送飞书",
	"编辑飞书",
	"撤回飞书",
	"watch rule",
	"watch source",
}

func normalizePermissionToolBase(toolName string) string {
	low := strings.ToLower(strings.TrimSpace(toolName))
	if low == "" {
		return ""
	}
	for _, sep := range []string{"__", "/", ":", "."} {
		if idx := strings.LastIndex(low, sep); idx >= 0 && idx+len(sep) < len(low) {
			low = low[idx+len(sep):]
		}
	}
	return strings.TrimSpace(low)
}

func isAssistantSessionCWD(cwd string) bool {
	norm := strings.ToLower(strings.ReplaceAll(strings.TrimRight(strings.TrimSpace(cwd), "/\\"), "\\", "/"))
	return norm == ".persona/assistant" || strings.HasSuffix(norm, "/.persona/assistant")
}

// isImmediatePermissionInteraction reports whether a permission prompt comes from the Persona
// assistant conversation itself or an explicit owner-approval tool (e.g. watch_source / routine /
// outbound messaging) that will never be auto-approved by a background supervisor and must be
// forwarded to Lark immediately without waiting for permissionGracePeriod.
func isImmediatePermissionInteraction(ix persona.Interaction, assistantSessions map[string]bool) bool {
	if sid := strings.TrimSpace(ix.SessionID); sid != "" && assistantSessions[sid] {
		return true
	}
	if isAssistantSessionCWD(ix.CWD) {
		return true
	}
	if base := normalizePermissionToolBase(ix.ToolName); base != "" && immediatePermissionTools[base] {
		return true
	}
	titleLow := strings.ToLower(strings.TrimSpace(ix.ToolTitle))
	if titleLow != "" {
		for _, marker := range immediatePermissionTitleMarkers {
			if strings.Contains(titleLow, marker) {
				return true
			}
		}
	}
	return false
}

func parseInteractionCreatedAt(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// isKnownGroupChat reports whether chatID is a configured group chat or read-only team feed chat.
func (e *Engine) isKnownGroupChat(chatID string) bool {
	cid := strings.TrimSpace(chatID)
	if cid == "" || e.cfg == nil {
		return false
	}
	if e.cfg.IsTeamFeedChat(cid) {
		return true
	}
	for _, gid := range e.cfg.AllowedGroupIDs {
		if strings.TrimSpace(gid) == cid {
			return true
		}
	}
	return false
}

// resolveGlobalApprovalTargetChat returns ONLY the verified owner private P2P chat ID
// (auto-learned commandP2PChatIDKey from p2p messages, or configured OwnerChatID).
// It NEVER borrows chat IDs from activeTasks so group tasks can never leak private background approvals.
func (e *Engine) resolveGlobalApprovalTargetChat() string {
	if e.store != nil {
		if cached := strings.TrimSpace(e.store.GetKV(commandP2PChatIDKey)); strings.HasPrefix(cached, "oc_") && !e.isKnownGroupChat(cached) {
			return cached
		}
	}
	if e.cfg != nil {
		if owner := strings.TrimSpace(e.cfg.OwnerChatID); owner != "" && !e.isKnownGroupChat(owner) {
			return owner
		}
	}
	return ""
}

const cancelledQIDKVPrefix = "bridge:cancelled_qid:"

// invalidatePendingApprovalsForTask cancels and patches any Lark approval cards still awaiting
// confirmation for a stopped/steered task, and records their question IDs so late clicks on
// orphaned cards can never execute StartTaskPlan / ResolveInteraction.
func (e *Engine) invalidatePendingApprovalsForTask(ctx context.Context, taskID, reason string) {
	if strings.TrimSpace(taskID) == "" {
		return
	}
	if strings.TrimSpace(reason) == "" {
		reason = "所属任务已终止，该确认卡片已失效"
	}
	type staleCard struct {
		qid           string
		cardTitle     string
		cardMsgID     string
		contextMeta   string
		promptSummary string
	}
	var stale []staleCard
	e.mu.Lock()
	if e.cancelledQIDs == nil {
		e.cancelledQIDs = map[string]string{}
	}
	for qid, pq := range e.pendingQ {
		if pq != nil && pq.taskID == taskID {
			pq.claimed = true
			stale = append(stale, staleCard{
				qid:           qid,
				cardTitle:     pq.cardTitle,
				cardMsgID:     pq.cardMsgID,
				contextMeta:   pq.contextMeta,
				promptSummary: pq.promptSummary,
			})
			delete(e.pendingQ, qid)
			e.cancelledQIDs[qid] = reason
		}
	}
	e.mu.Unlock()

	if len(stale) == 0 {
		return
	}
	patchCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	for _, sc := range stale {
		if e.store != nil {
			_ = e.store.SetKV(cancelledQIDKVPrefix+sc.qid, reason)
		}
		if e.commandBot != nil && sc.cardMsgID != "" {
			title := sc.cardTitle
			if title == "" {
				title = "审批确认"
			}
			_ = e.commandBot.PatchCard(patchCtx, sc.cardMsgID, cards.AnsweredCardWithSpec(cards.AnsweredCardSpec{
				Title:         title + " · 已失效",
				Choice:        reason,
				ContextMeta:   sc.contextMeta,
				PromptSummary: sc.promptSummary,
				SourceLabel:   "Lark 卡片",
				RecordedAt:    e.now(),
				IsVoid:        true,
			}))
		}
	}
}

func (e *Engine) isApprovalCancelled(qid string) (string, bool) {
	qid = strings.TrimSpace(qid)
	if qid == "" {
		return "", false
	}
	e.mu.Lock()
	reason, ok := e.cancelledQIDs[qid]
	e.mu.Unlock()
	if ok {
		return reason, true
	}
	if e.store != nil {
		if persisted := strings.TrimSpace(e.store.GetKV(cancelledQIDKVPrefix + qid)); persisted != "" {
			return persisted, true
		}
	}
	return "", false
}
