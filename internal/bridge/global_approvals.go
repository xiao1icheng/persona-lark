// Package bridge global Persona approval forwarding & writeback across background/supervisor sessions.
// Author: xiaolicheng
package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/redact"
)

const (
	globalApprovalsKVKey         = "bridge:global_approvals_v1"
	permissionGracePeriod        = 35 * time.Second
	pollErrorLogCooldown         = 10 * time.Minute
	maxTaskSupervisorInspect     = 8
	maxPlanFallbackSessions      = 12
	minNewCandidateRotationSlots = 2
	taskSupervisorCacheTTL       = 5 * time.Minute
	recentStoreSessionWindow     = 24 * time.Hour
	globalApprovalSyncTimeout    = 25 * time.Second
	recentlyResolvedTTL          = 2 * time.Minute
	interactionLoopWindow        = 5 * time.Minute
	maxExternalPatchRetries      = 10
)

var (
	errSupervisorUnavailable      = errors.New("未找到对应督办会话，请在 Persona 客户端确认")
	errLegacyTaskNeedClientClick  = fmt.Errorf("该待拍板记录需在 Persona 客户端处理：%w", errSupervisorUnavailable)
	errScreenOptionUnmatched      = errors.New("未匹配到终端弹窗选项，请在 Persona 客户端确认")
	errUnsupportedInteractionKind = errors.New("暂不支持在飞书直接回写该类型交互，请在 Persona 客户端确认")
	errDesktopClientClickRequired = errors.New("该交互属于桌面客户端会话或包含多题/多选，请回到原客户端完成确认")
)

type resolvedFingerprintEntry struct {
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
	Key                      string    `json:"key"`                                  // ix:<id> | plan:<id> | taskneed:<id>@<since>
	Kind                     string    `json:"kind"`                                 // interaction | plan | task_need
	QuestionID               string    `json:"question_id,omitempty"`                // card button id (ixID, plan:<id>, taskask:<id>@<since>)
	Title                    string    `json:"title"`                                // human-readable card title
	TaskTitle                string    `json:"task_title,omitempty"`                 // reminder summary title
	ChatID                   string    `json:"chat_id"`                              // Lark chat where the card was sent
	CardMsgID                string    `json:"card_msg_id,omitempty"`                // Lark message_id for in-place PatchCard
	ConversationID           string    `json:"conversation_id,omitempty"`            // Persona conversation/session owning this plan
	Options                  []string  `json:"options,omitempty"`                    // interactive choices (empty when client-only)
	RequiresClientClick      bool      `json:"requires_client_click,omitempty"`      // true when grants_execute or unverified target requires Persona client
	ClientHint               string    `json:"client_hint,omitempty"`                // client-specific guidance when RequiresClientClick is true
	Fingerprint              string    `json:"fingerprint,omitempty"`                // stable logical interaction fingerprint across ID rotations
	LoopBreakEligible        bool      `json:"loop_break_eligible,omitempty"`        // true when post-resolve re-appearance with new ID should trip loop breaker
	SupervisorTargetVerified bool      `json:"supervisor_target_verified,omitempty"` // true only when explicit supervisor + machine ownership passed verification
	PendingExternalPatch     bool      `json:"pending_external_patch,omitempty"`     // true after external resolution until PatchCard succeeds
	ExternalPatchAttempts    int       `json:"external_patch_attempts,omitempty"`    // bounded retry counter for pending external-resolution PatchCard
	TaskID                   string    `json:"task_id,omitempty"`                    // Persona todo_xxx id
	SupervisorSessionID      string    `json:"supervisor_session_id,omitempty"`      // explicit supervisor session id for non-escalation reply
	SupervisorMachineID      string    `json:"supervisor_machine_id,omitempty"`      // verified machine id matching SupervisorSessionID
	SentAt                   time.Time `json:"sent_at"`
	LastRemindedAt           time.Time `json:"last_reminded_at,omitempty"`
}

type globalApprovalsState struct {
	Items map[string]globalApprovalRecord `json:"items"`
}

func (e *Engine) loadGlobalApprovalsState() globalApprovalsState {
	st := globalApprovalsState{Items: map[string]globalApprovalRecord{}}
	if e.store == nil {
		return st
	}
	_, _ = e.store.GetJSON(globalApprovalsKVKey, &st)
	if st.Items == nil {
		st.Items = map[string]globalApprovalRecord{}
	}
	return st
}

func (e *Engine) saveGlobalApprovalsState(st globalApprovalsState) {
	if e.store == nil {
		return
	}
	if st.Items == nil {
		st.Items = map[string]globalApprovalRecord{}
	}
	_ = e.store.SetJSON(globalApprovalsKVKey, st)
}

// isNoiseScreenInteraction returns true for non-blocking terminal CLI nag/upsell prompts
// (such as Codex's "Approaching rate limits / Switch to <cheap model>") that must not spam Lark approval cards.
func isNoiseScreenInteraction(ix persona.Interaction) bool {
	if !strings.EqualFold(strings.TrimSpace(ix.Kind), "screen") {
		return false
	}
	var parts []string
	if ix.Dialog != nil {
		parts = append(parts, ix.Dialog.Question, ix.Dialog.Detail)
		for _, opt := range ix.Dialog.Options {
			parts = append(parts, opt.Label, opt.Detail)
		}
	}
	if len(parts) == 0 && strings.TrimSpace(ix.Screen) != "" {
		parts = append(parts, tailNonEmptyLines(ix.Screen, 12))
	}
	combined := strings.ToLower(strings.Join(parts, "\n"))
	if strings.Contains(combined, "approaching rate limits") &&
		(strings.Contains(combined, "keep current model") ||
			strings.Contains(combined, "lower credit usage") ||
			strings.Contains(combined, "switch to ")) {
		return true
	}
	if strings.Contains(combined, "hide future rate limit reminders about switching models") {
		return true
	}
	return false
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

func interactionContextHeader(ix persona.Interaction) string {
	var parts []string
	if t := strings.TrimSpace(ix.TaskTitle); t != "" {
		parts = append(parts, fmt.Sprintf("**来源任务**：%s", redact.Text(t)))
	}
	if s := strings.TrimSpace(ix.SessionTitle); s != "" && !strings.EqualFold(s, strings.TrimSpace(ix.TaskTitle)) {
		parts = append(parts, fmt.Sprintf("**会话**：%s", clipRunes(redact.Text(s), 60)))
	}
	if c := strings.TrimSpace(ix.CWD); c != "" {
		parts = append(parts, fmt.Sprintf("**目录**：`%s`", cwdDisplayName(c)))
	}
	return strings.Join(parts, "\n")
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

func (e *Engine) snapshotGlobalApprovalsState() globalApprovalsState {
	e.globalApprovalsMu.Lock()
	defer e.globalApprovalsMu.Unlock()
	st := e.loadGlobalApprovalsState()
	cp := globalApprovalsState{Items: make(map[string]globalApprovalRecord, len(st.Items))}
	for k, v := range st.Items {
		v.Options = append([]string(nil), v.Options...)
		cp.Items[k] = v
	}
	return cp
}

func (e *Engine) isGlobalApprovalTracked(key string) bool {
	if strings.TrimSpace(key) == "" {
		return false
	}
	e.globalApprovalsMu.Lock()
	defer e.globalApprovalsMu.Unlock()
	st := e.loadGlobalApprovalsState()
	if _, exists := st.Items[key]; exists {
		return true
	}
	for _, rec := range st.Items {
		if rec.QuestionID == key {
			return true
		}
	}
	return false
}

func (e *Engine) pruneRecentlyResolvedLocked(now time.Time) {
	if len(e.recentlyResolved) == 0 {
		return
	}
	for k, ts := range e.recentlyResolved {
		if now.Sub(ts) >= recentlyResolvedTTL {
			delete(e.recentlyResolved, k)
		}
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
	if strings.TrimSpace(claimKey) == "" {
		return false
	}
	now := e.now()
	e.globalApprovalsMu.Lock()
	defer e.globalApprovalsMu.Unlock()
	st := e.loadGlobalApprovalsState()
	if globalStateKey != "" {
		if _, exists := st.Items[globalStateKey]; exists {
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
	if globalStateKey != "" && e.resolvingQIDs[globalStateKey] {
		return false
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

func (e *Engine) commitGlobalApprovalSent(claimKey string, rec globalApprovalRecord) {
	e.globalApprovalsMu.Lock()
	defer e.globalApprovalsMu.Unlock()
	st := e.loadGlobalApprovalsState()
	st.Items[rec.Key] = rec
	e.saveGlobalApprovalsState(st)
	e.mu.Lock()
	delete(e.claimingQIDs, claimKey)
	e.mu.Unlock()
}

func (e *Engine) backfillTrackedPlanConversation(key, convID string) {
	if strings.TrimSpace(key) == "" || strings.TrimSpace(convID) == "" {
		return
	}
	e.globalApprovalsMu.Lock()
	defer e.globalApprovalsMu.Unlock()
	st := e.loadGlobalApprovalsState()
	existing, ok := st.Items[key]
	if !ok || existing.PendingExternalPatch || strings.TrimSpace(existing.ConversationID) != "" {
		return
	}
	existing.ConversationID = strings.TrimSpace(convID)
	st.Items[key] = existing
	e.saveGlobalApprovalsState(st)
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

func (e *Engine) markRecentlyResolvedFP(now time.Time, fp, ixID, cardMsgID, title string) {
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
		at:        now,
		lastID:    strings.TrimSpace(ixID),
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

func (e *Engine) degradeTrackedApprovalToClientOnly(key, clientHint string) {
	if strings.TrimSpace(key) == "" {
		return
	}
	e.globalApprovalsMu.Lock()
	defer e.globalApprovalsMu.Unlock()
	st := e.loadGlobalApprovalsState()
	rec, ok := st.Items[key]
	if !ok || rec.PendingExternalPatch {
		return
	}
	rec.RequiresClientClick = true
	rec.Options = nil
	if strings.TrimSpace(clientHint) != "" {
		rec.ClientHint = strings.TrimSpace(clientHint)
	}
	st.Items[key] = rec
	e.saveGlobalApprovalsState(st)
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
	if !ok || cur.PendingExternalPatch {
		return globalApprovalRecord{}, false, false
	}
	if _, exists := st.Items[newKey]; exists {
		return globalApprovalRecord{}, false, false
	}
	e.mu.Lock()
	inFlight := e.resolvingQIDs[cur.QuestionID] || e.resolvingQIDs[oldKey] || e.claimingQIDs[newKey]
	e.mu.Unlock()
	if inFlight {
		return globalApprovalRecord{}, false, false
	}
	trippedLoop := !cur.RequiresClientClick
	cur.Key = newKey
	cur.QuestionID = newIx.ID
	if trippedLoop {
		cur.RequiresClientClick = true
		cur.Options = nil
		if strings.TrimSpace(clientHint) != "" {
			cur.ClientHint = strings.TrimSpace(clientHint)
		}
	}
	delete(st.Items, oldKey)
	st.Items[newKey] = cur
	e.saveGlobalApprovalsState(st)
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

func isCodexDesktopOrQueuedInteraction(ix persona.Interaction) bool {
	id := strings.ToLower(strings.TrimSpace(ix.ID))
	sid := strings.ToLower(strings.TrimSpace(ix.SessionID))
	agent := strings.ToLower(strings.TrimSpace(ix.Agent))
	if agent == "codex-desktop" || strings.HasPrefix(id, "codex-desktop-") || strings.HasPrefix(sid, "desktop-codex-") {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(ix.AnswerDelivery), "queued") ||
		strings.TrimSpace(ix.AnswerWaitReason) != "" {
		return true
	}
	// Codex Desktop App sessions use raw UUID thread IDs (not CLI c0de-* session IDs);
	// their cxq_* native dialogs fail remote writeback with native_unavailable / HTTP 202 queued.
	if strings.HasPrefix(id, "cxq_") && sid != "" && !strings.HasPrefix(sid, "c0de-") {
		return true
	}
	return false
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

// interactionClientOnlyGuidance determines whether an interaction cannot be reliably resolved via
// single-click Lark buttons and returns clear native-client guidance.
func interactionClientOnlyGuidance(ix persona.Interaction) (bool, string) {
	if isAntigravityDesktopInteraction(ix) {
		return true, "⚠️ **Antigravity 桌面端会话限制**：受 Persona 桌面桥接限制，在浏览器或飞书点选此类拍板不会生效并会反复重弹。请直接回到 **Antigravity 客户端** 完成选择；处理后本卡片会自动同步为已处理。"
	}
	if isCodexDesktopOrQueuedInteraction(ix) {
		return true, "⚠️ **Codex 桌面端会话限制**：Codex 客户端原生拍板弹窗当前无法通过飞书直接回写（会卡在排队态）。请直接回到 **Codex 客户端** 完成选择；处理后本卡片会自动同步为已处理。"
	}
	if isMultiQuestionOrMultiSelect(ix) {
		return true, "⚠️ **多题 / 多选拍板**：飞书单次按钮无法完整提交多道题或多选结果，请打开 **Persona 客户端** 完成全部选择；处理后本卡片会自动同步为已处理。"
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

// syncGlobalPersonaApprovals polls Persona Hub globally for pending interactions, pending task plans,
// and background tasks in phase == "needs_you" across ALL sessions (including detached/supervisor threads
// whose original Lark turn already finished). Network I/O runs strictly outside globalApprovalsMu so
// concurrent Lark button callbacks are never blocked by slow upstream calls.
func (e *Engine) syncGlobalPersonaApprovals(ctx context.Context, now time.Time) int {
	if e.persona == nil || e.commandBot == nil {
		return 0
	}
	if !e.globalApprovalsSyncMu.TryLock() {
		return 0
	}
	defer e.globalApprovalsSyncMu.Unlock()

	syncCtx, cancel := context.WithTimeout(ctx, globalApprovalSyncTimeout)
	defer cancel()

	targetChat := e.resolveGlobalApprovalTargetChat()
	if targetChat == "" {
		return 0
	}

	activeTasks := e.store.ListActiveTasks()
	activeSessions := map[string]bool{}
	for _, rec := range activeTasks {
		if (rec.Status == "running" || rec.Status == "waiting") && strings.TrimSpace(rec.PersonaSessionID) != "" {
			activeSessions[strings.TrimSpace(rec.PersonaSessionID)] = true
		}
	}

	initialState := e.snapshotGlobalApprovalsState()
	sent := 0

	// Track which keys are still live per source so we only clear resolved records when that source succeeded.
	liveIx := map[string]bool{}
	livePlan := map[string]bool{}
	liveTaskNeed := map[string]bool{}
	ixOK, taskOK := false, false

	// 1. Global pending interactions (ask_user / plan / long-stuck permission).
	if ixList, err := e.persona.ListInteractions(syncCtx); err == nil {
		ixOK = true
		seenPermIDs := map[string]bool{}
		liveByFP := map[string]persona.Interaction{}
		for _, ix := range ixList {
			if strings.TrimSpace(ix.ID) == "" || isNoiseScreenInteraction(ix) {
				continue
			}
			key := "ix:" + ix.ID
			liveIx[key] = true
			if fp := interactionFingerprint(ix); fp != "" {
				if _, exists := liveByFP[fp]; !exists {
					liveByFP[fp] = ix
				}
			}
		}

		// Migrate tracked interactions whose upstream ID rotated (e.g. antigravity-desktop-<hash>-1 -> -2)
		// for the exact same logical fingerprint so we never false-patch "已处理" and spam duplicate cards.
		// Only migrate loop-eligible interactions (excludes non-desktop permissions where two consecutive
		// approvals for the same command are legitimate).
		initKeys := make([]string, 0, len(initialState.Items))
		for k := range initialState.Items {
			initKeys = append(initKeys, k)
		}
		sort.Strings(initKeys)
		for _, oldKey := range initKeys {
			rec := initialState.Items[oldKey]
			if rec.Kind != "interaction" || rec.PendingExternalPatch || !rec.LoopBreakEligible || strings.TrimSpace(rec.Fingerprint) == "" || liveIx[oldKey] {
				continue
			}
			newIx, ok := liveByFP[rec.Fingerprint]
			if !ok || newIx.ID == rec.QuestionID || !shouldLoopBreakOnFingerprint(newIx) {
				continue
			}
			const loopHint = "⚠️ **检测到重复弹出（已熔断）**：远程拍板未生效并已重新弹出，请直接回到原客户端完成确认；处理后本卡片会自动同步为已处理。"
			migrated, trippedLoop, didMigrate := e.migrateTrackedInteractionOnRotation(oldKey, newIx, loopHint)
			if !didMigrate {
				continue
			}
			if trippedLoop {
				if migrated.CardMsgID != "" {
					title, prompt, _, _ := formatInteractionPromptWithMode(newIx, true)
					if strings.TrimSpace(prompt) == "" {
						prompt = migrated.Title
					}
					lines := []string{prompt, "", loopHint}
					if base := strings.TrimRight(strings.TrimSpace(e.cfg.PersonaURL), "/"); base != "" && newIx.MachineID != "" && newIx.SessionID != "" {
						lines = append(lines, fmt.Sprintf("直达路径：`%s/s/%s/%s`", base, newIx.MachineID, newIx.SessionID))
					}
					_ = e.commandBot.PatchCard(syncCtx, migrated.CardMsgID, cards.TaskAlertCard(title+" · 请回原客户端确认", "warn", lines, ""))
				}
				_ = e.store.AddAudit("global_approval_loop_broken", fmt.Sprintf("检测到同指纹确认项重复弹出，已熔断并降级为客户端处理（kind=%s ref=%s）", safeInteractionKind(newIx.Kind), safeAuditRef(newIx.ID)))
			}
		}

		for _, ix := range ixList {
			if strings.TrimSpace(ix.ID) == "" {
				continue
			}
			// Suppress non-blocking CLI rate-limit/upsell terminal menus so they never spam Lark approval cards.
			if isNoiseScreenInteraction(ix) {
				continue
			}
			key := "ix:" + ix.ID

			if ix.SessionID != "" && activeSessions[ix.SessionID] {
				continue
			}
			if e.isGlobalApprovalTracked(key) {
				continue
			}
			// Internal worker permissions are usually auto-approved by Persona's supervisor within seconds.
			// Wait a short grace period before forwarding raw permission prompts to Lark to avoid noise storms.
			if ix.Kind == "permission" {
				seenPermIDs[ix.ID] = true
				e.mu.Lock()
				if e.permFirstSeen == nil {
					e.permFirstSeen = map[string]time.Time{}
				}
				first, ok := e.permFirstSeen[ix.ID]
				if !ok {
					e.permFirstSeen[ix.ID] = now
					e.mu.Unlock()
					continue
				}
				waited := now.Sub(first)
				e.mu.Unlock()
				if waited < permissionGracePeriod {
					continue
				}
			}

			if !e.tryClaimApprovalSend(key, ix.ID, key) {
				continue
			}
			fp := interactionFingerprint(ix)
			loopEligible := shouldLoopBreakOnFingerprint(ix)
			prevFP, loopBroken := resolvedFingerprintEntry{}, false
			if loopEligible && fp != "" {
				prevFP, loopBroken = e.lookupRecentResolvedFP(fp, ix.ID, now)
			}

			title, prompt, _, opts := formatInteractionPromptWithMode(ix, loopBroken)
			if strings.TrimSpace(prompt) == "" {
				prompt = "Persona 后台会话正在等待你的确认，请打开 Persona 客户端查看详情。"
			}
			clientOnly, clientGuidance := interactionClientOnlyGuidance(ix)
			if loopBroken {
				clientOnly = true
				opts = nil
				clientGuidance = "⚠️ **检测到重复弹出（已熔断）**：上次在飞书点选后原客户端未能接收生效，请直接回到对应客户端完成确认；处理后本卡片会自动同步为已处理。"
			}
			requiresClientClick := clientOnly || len(opts) == 0
			if requiresClientClick && strings.TrimSpace(clientGuidance) == "" {
				clientGuidance = "请打开 **Persona 客户端** 处理该终端/表单交互；处理后本卡片会自动同步为已处理。"
			}

			var card map[string]any
			if requiresClientClick {
				cardTitle := title
				if loopBroken && !strings.Contains(cardTitle, "请回原客户端") {
					cardTitle = title + " · 请回原客户端确认"
				}
				lines := []string{prompt, "", clientGuidance}
				if base := strings.TrimRight(strings.TrimSpace(e.cfg.PersonaURL), "/"); base != "" && ix.MachineID != "" && ix.SessionID != "" {
					lines = append(lines, fmt.Sprintf("直达路径：`%s/s/%s/%s`", base, ix.MachineID, ix.SessionID))
				}
				card = cards.TaskAlertCard(cardTitle, "warn", lines, "")
			} else {
				card = cards.ApprovalCard(title, "orange", ix.ID, prompt, opts)
			}

			var msgID string
			var sendErr error
			if loopBroken && prevFP.cardMsgID != "" {
				if pErr := e.commandBot.PatchCard(syncCtx, prevFP.cardMsgID, card); pErr == nil {
					msgID = prevFP.cardMsgID
				} else {
					msgID, sendErr = e.commandBot.SendCard(syncCtx, targetChat, card)
				}
			} else {
				msgID, sendErr = e.commandBot.SendCard(syncCtx, targetChat, card)
			}
			if sendErr != nil {
				e.releaseApprovalClaim(key)
				continue
			}
			taskTitle := strings.TrimSpace(ix.TaskTitle)
			if taskTitle == "" {
				taskTitle = title
			}
			e.commitGlobalApprovalSent(key, globalApprovalRecord{
				Key:                 key,
				Kind:                "interaction",
				QuestionID:          ix.ID,
				Title:               title,
				TaskTitle:           taskTitle,
				ChatID:              targetChat,
				CardMsgID:           msgID,
				Options:             append([]string(nil), opts...),
				RequiresClientClick: requiresClientClick,
				ClientHint:          clientGuidance,
				Fingerprint:         fp,
				LoopBreakEligible:   loopEligible,
				SentAt:              now,
			})
			sent++
			if loopBroken {
				_ = e.store.AddAudit("global_approval_loop_broken", fmt.Sprintf("检测到同指纹确认项回写后重弹，已熔断并降级为客户端处理（kind=%s ref=%s）", safeInteractionKind(ix.Kind), safeAuditRef(ix.ID)))
			} else {
				_ = e.store.AddAudit("global_approval_push", fmt.Sprintf("转发 Persona 后台确认卡到飞书（kind=%s ref=%s）", safeInteractionKind(ix.Kind), safeAuditRef(ix.ID)))
			}
		}
		// Prune stale entries from permFirstSeen so the map stays bounded.
		e.mu.Lock()
		for pid := range e.permFirstSeen {
			if !seenPermIDs[pid] {
				delete(e.permFirstSeen, pid)
			}
		}
		e.mu.Unlock()
	} else {
		e.recordGlobalPollError("ListInteractions", err, now)
	}

	// Fetch tasks once so both task-plan fallback (discovering candidate sessions) and needs_you forwarding share it.
	inspector, hasInspector := e.persona.(GlobalTaskInspector)
	var allTasks []persona.TaskSummary
	if hasInspector {
		if tasks, err := inspector.ListTasks(syncCtx); err == nil {
			taskOK = true
			allTasks = tasks
		} else {
			e.recordGlobalPollError("ListTasks", err, now)
		}
	}

	// Shared per-round TaskDetail cache (caches BOTH success and failure outcomes by taskID).
	fetchedTaskDetails := map[string]roundTaskDetailFetch{}

	// 2. Global + per-conversation fallback pending task plans.
	planRes, cachedSessions, hasCachedSessions := e.collectGlobalTaskPlans(
		syncCtx, now, initialState, activeSessions, allTasks, taskOK, inspector, hasInspector, fetchedTaskDetails,
	)
	for _, pl := range planRes.plans {
		planID := pl.ResolvedID()
		if pl.HasUnrecognizedState() {
			e.recordPlanSchemaDiagnostic("syncGlobalPersonaApprovals", pl, now)
			// Keep already-tracked plan cards alive so unrecognized future hub states never falsely clear them.
			if planID != "" {
				livePlan["plan:"+planID] = true
			}
			continue
		}
		if planID == "" || !pl.NeedsStartApproval() {
			continue
		}
		qid := "plan:" + planID
		key := qid
		livePlan[key] = true

		convID := pl.ResolvedConversationID()
		if convID != "" && activeSessions[convID] {
			continue
		}
		if e.isGlobalApprovalTracked(key) {
			if convID != "" {
				e.backfillTrackedPlanConversation(key, convID)
			}
			continue
		}
		if !e.tryClaimApprovalSend(qid, qid, key) {
			continue
		}

		title, prompt := formatTaskPlanPrompt(pl)
		opts := []string{"确认启动（推荐）", "暂不启动"}
		card := cards.ApprovalCard(title, "turquoise", qid, prompt, opts)
		msgID, sendErr := e.commandBot.SendCard(syncCtx, targetChat, card)
		if sendErr != nil {
			e.releaseApprovalClaim(qid)
			continue
		}
		e.commitGlobalApprovalSent(qid, globalApprovalRecord{
			Key:            key,
			Kind:           "plan",
			QuestionID:     qid,
			Title:          title,
			TaskTitle:      title,
			ChatID:         targetChat,
			CardMsgID:      msgID,
			ConversationID: convID,
			Options:        opts,
			SentAt:         now,
		})
		sent++
		_ = e.store.AddAudit("global_plan_push", fmt.Sprintf("转发 Persona 待启动计划卡到飞书（ref=%s tasks=%d）", safeAuditRef(planID), len(pl.Tasks)))
	}

	// 3. Global background tasks waiting on owner decision (phase == "needs_you").
	if hasInspector && taskOK {
		for _, t := range allTasks {
			if strings.TrimSpace(t.ID) == "" || strings.ToLower(strings.TrimSpace(t.Phase)) != "needs_you" {
				continue
			}
			since := ""
			if t.Needs != nil {
				since = strings.TrimSpace(t.Needs.Since)
			}
			if since == "" {
				since = strings.TrimSpace(t.UpdatedAt)
			}
			key := "taskneed:" + t.ID + "@" + since
			liveTaskNeed[key] = true

			if e.isGlobalApprovalTracked(key) {
				continue
			}
			if !e.tryClaimApprovalSend(key, "", key) {
				continue
			}

			rec, card, skip := e.buildTaskNeedCard(syncCtx, inspector, t, targetChat, key, since, now, fetchedTaskDetails, &cachedSessions, &hasCachedSessions)
			if skip {
				e.releaseApprovalClaim(key)
				continue
			}
			msgID, sendErr := e.commandBot.SendCard(syncCtx, targetChat, card)
			if sendErr != nil {
				e.releaseApprovalClaim(key)
				continue
			}
			rec.CardMsgID = msgID
			e.commitGlobalApprovalSent(key, rec)
			sent++
			_ = e.store.AddAudit("global_task_need_push", fmt.Sprintf("转发 Persona 后台待拍板任务到飞书（ref=%s client_click=%v）", safeAuditRef(t.ID), rec.RequiresClientClick))
		}
	}

	// 4. Sync external resolutions (with durable pending-patch retry) & re-remind unanswered cards.
	// Re-snapshot latest state under lock so we never clobber concurrent HandleCardAction mutations.
	ncfg := e.cfg.EffectiveNotifications()
	remindDur := time.Duration(ncfg.ApprovalRemindMin) * time.Minute
	const remindCooldown = 30 * time.Minute

	latestSnap := e.snapshotGlobalApprovalsState()
	keys := make([]string, 0, len(latestSnap.Items))
	for k := range latestSnap.Items {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		rec := latestSnap.Items[k]

		// Pending external-resolution patch retry: skip liveness/reminders, retry PatchCard until it succeeds.
		if rec.PendingExternalPatch {
			e.retryExternalResolutionPatch(syncCtx, k, rec, now)
			continue
		}

		stillLive := true
		switch rec.Kind {
		case "interaction":
			if ixOK && !liveIx[k] {
				stillLive = false
			}
		case "plan":
			if canClearTrackedPlan(rec, planRes) && !livePlan[k] {
				stillLive = false
			}
		case "task_need":
			if taskOK && !liveTaskNeed[k] {
				stillLive = false
			}
		}

		if !stillLive {
			// Atomically mark PendingExternalPatch=true (or delete immediately if no CardMsgID) BEFORE PatchCard
			// so a timeout/transient PatchCard error is durably retried and buttons can never re-write to Persona.
			var patchRec globalApprovalRecord
			shouldPatch := false

			e.globalApprovalsMu.Lock()
			st := e.loadGlobalApprovalsState()
			curRec, stillPresent := st.Items[k]
			if stillPresent {
				e.mu.Lock()
				inFlightResolve := e.resolvingQIDs[curRec.QuestionID] || e.resolvingQIDs[k]
				if !inFlightResolve {
					if e.recentlyResolved == nil {
						e.recentlyResolved = map[string]time.Time{}
					}
					e.pruneRecentlyResolvedLocked(now)
					e.recentlyResolved[k] = now
					if curRec.QuestionID != "" && (!strings.HasPrefix(curRec.QuestionID, "taskask:") || strings.Contains(curRec.QuestionID, "@")) {
						e.recentlyResolved[curRec.QuestionID] = now
					}
				}
				e.mu.Unlock()
				if !inFlightResolve {
					if curRec.CardMsgID == "" {
						delete(st.Items, k)
						e.saveGlobalApprovalsState(st)
					} else {
						curRec.PendingExternalPatch = true
						st.Items[k] = curRec
						e.saveGlobalApprovalsState(st)
						patchRec = curRec
						shouldPatch = true
					}
				}
			}
			e.globalApprovalsMu.Unlock()

			if shouldPatch {
				e.retryExternalResolutionPatch(syncCtx, k, patchRec, now)
			}
			continue
		}

		if remindDur > 0 && !rec.SentAt.IsZero() {
			waited := now.Sub(rec.SentAt)
			if waited >= remindDur && (rec.LastRemindedAt.IsZero() || now.Sub(rec.LastRemindedAt) >= remindCooldown) {
				// Re-verify record still exists & isn't resolving/pending-patch before persisting LastRemindedAt.
				// Always migrate ChatID to the verified private P2P targetChat (never reuse legacy group ChatID).
				var remindRec globalApprovalRecord
				shouldRemind := false
				e.globalApprovalsMu.Lock()
				st := e.loadGlobalApprovalsState()
				if curRec, ok := st.Items[k]; ok && !curRec.PendingExternalPatch {
					e.mu.Lock()
					inFlightResolve := e.resolvingQIDs[curRec.QuestionID] || e.resolvingQIDs[k]
					e.mu.Unlock()
					if !inFlightResolve && (curRec.LastRemindedAt.IsZero() || now.Sub(curRec.LastRemindedAt) >= remindCooldown) {
						curRec.LastRemindedAt = now
						curRec.ChatID = targetChat
						st.Items[k] = curRec
						e.saveGlobalApprovalsState(st)
						remindRec = curRec
						shouldRemind = true
					}
				}
				e.globalApprovalsMu.Unlock()

				if !shouldRemind {
					continue
				}
				// Strictly route all global approval reminders to verified owner P2P targetChat.
				// Hash key in idempotency token so outbox_sent audits never record raw upstream IDs.
				chat := targetChat
				remindIdemKey := fmt.Sprintf("remind:global-approval:%s:%d", safeAuditRef(k), now.Unix()/1800)
				if remindRec.RequiresClientClick || len(remindRec.Options) == 0 {
					clientHint := strings.TrimSpace(remindRec.ClientHint)
					if clientHint == "" {
						clientHint = "该项涉及权限解锁，请打开 **Persona 客户端** 在对应待办卡片上直接点选确认按钮。"
						if remindRec.Kind == "interaction" {
							clientHint = "该项需在 **Persona 客户端** 处理，请打开 Persona 客户端完成确认。"
						}
					}
					lines := []string{
						fmt.Sprintf("**任务**：%s", remindRec.TaskTitle),
						fmt.Sprintf("**等待时长**：已等你拍板 **%s**。", fmtDurSimple(waited)),
						clientHint,
					}
					card := cards.TaskAlertCard("待拍板催办 · "+remindRec.Title, "warn", lines, "")
					e.sendCardDurable(syncCtx, chat, remindIdemKey, card)
				} else {
					card := cards.ApprovalReminderCard(remindRec.Title, remindRec.QuestionID, remindRec.TaskTitle, waited, remindRec.Options)
					e.sendCardDurable(syncCtx, chat, remindIdemKey, card)
				}
				sent++
			}
		}
	}

	return sent
}

func (e *Engine) deleteTrackedApprovalRecord(key string) {
	if strings.TrimSpace(key) == "" {
		return
	}
	e.globalApprovalsMu.Lock()
	defer e.globalApprovalsMu.Unlock()
	st := e.loadGlobalApprovalsState()
	if _, ok := st.Items[key]; ok {
		delete(st.Items, key)
		e.saveGlobalApprovalsState(st)
	}
}

func (e *Engine) retryExternalResolutionPatch(ctx context.Context, key string, rec globalApprovalRecord, now time.Time) {
	if rec.CardMsgID == "" {
		e.deleteTrackedApprovalRecord(key)
		return
	}
	err := e.commandBot.PatchCard(ctx, rec.CardMsgID, cards.AnsweredCard(rec.Title+" · 已处理", "已在 Persona 客户端完成确认"))
	if err == nil {
		e.deleteTrackedApprovalRecord(key)
		return
	}
	e.recordGlobalPollError("PatchCard(external)", err, now)
	if isPermanentLarkMessageGoneError(err) {
		e.deleteTrackedApprovalRecord(key)
		return
	}
	e.globalApprovalsMu.Lock()
	defer e.globalApprovalsMu.Unlock()
	st := e.loadGlobalApprovalsState()
	cur, ok := st.Items[key]
	if !ok || !cur.PendingExternalPatch {
		return
	}
	cur.ExternalPatchAttempts++
	if cur.ExternalPatchAttempts >= maxExternalPatchRetries {
		delete(st.Items, key)
	} else {
		st.Items[key] = cur
	}
	e.saveGlobalApprovalsState(st)
}

type planPollResult struct {
	plans            []persona.TaskPlan
	globalOK         bool
	globalMultiConv  bool
	fallbackRan      bool
	fallbackComplete bool
	queriedConvOK    map[string]bool
	queriedConvErr   map[string]bool
}

func canClearTrackedPlan(rec globalApprovalRecord, res planPollResult) bool {
	convID := strings.TrimSpace(rec.ConversationID)
	if convID != "" {
		if res.queriedConvErr[convID] {
			return false
		}
		if res.queriedConvOK[convID] {
			return true
		}
		if res.globalOK && res.globalMultiConv {
			return true
		}
		return false
	}
	// Legacy/unowned tracked plan without ConversationID:
	// Never clear when global query failed, or when fallback queried 0 background conversations / skipped active sessions.
	if !res.globalOK {
		return false
	}
	if res.globalMultiConv {
		return true
	}
	return res.fallbackRan && res.fallbackComplete
}

func planLifecycleRank(p persona.TaskPlan) int {
	switch {
	case p.IsClosed():
		return 5
	case p.IsCompleted():
		return 4
	case p.HasStartedOrTerminalEvidence():
		return 3
	case p.HasExplicitNoStart():
		return 2
	case p.NeedsStartApproval():
		return 1
	default:
		return 0
	}
}

func comparePlanTimestamp(a, b string) int {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return 0
	}
	parse := func(s string) (time.Time, bool) {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t, true
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t, true
		}
		return time.Time{}, false
	}
	ta, oka := parse(a)
	tb, okb := parse(b)
	if oka && okb {
		if ta.After(tb) {
			return 1
		}
		if ta.Before(tb) {
			return -1
		}
		return 0
	}
	if a > b {
		return 1
	}
	if a < b {
		return -1
	}
	return 0
}

// mergeTaskPlan merges two snapshots of the same plan.ID (e.g., global list vs fresher scoped conversation query),
// prioritizing terminal/started lifecycle state, explicit needs_start=false over stale pending, newer timestamps,
// and scoped freshness while backfilling missing metadata.
func mergeTaskPlan(prev, next persona.TaskPlan, nextIsScoped bool) persona.TaskPlan {
	prevRank := planLifecycleRank(prev)
	nextRank := planLifecycleRank(next)

	chooseNext := false
	switch {
	case prevRank >= 3 || nextRank >= 3:
		// Monotonic terminal/started states always beat non-terminal states regardless of timestamp.
		if nextRank > prevRank {
			chooseNext = true
		} else if prevRank > nextRank {
			chooseNext = false
		} else if cmp := comparePlanTimestamp(next.UpdatedAt, prev.UpdatedAt); cmp != 0 {
			chooseNext = cmp > 0
		} else {
			chooseNext = nextIsScoped || len(next.Tasks) > len(prev.Tasks)
		}
	case prevRank != nextRank:
		// Between explicit no-start (2), pending (1), and unknown (0): honor strictly newer timestamp if both present,
		// otherwise prefer the higher rank (e.g., explicit needs_start=false beats stale pending).
		if cmp := comparePlanTimestamp(next.UpdatedAt, prev.UpdatedAt); cmp != 0 && prevRank > 0 && nextRank > 0 {
			chooseNext = cmp > 0
		} else {
			chooseNext = nextRank > prevRank
		}
	default:
		if cmp := comparePlanTimestamp(next.UpdatedAt, prev.UpdatedAt); cmp > 0 {
			chooseNext = true
		} else if cmp < 0 {
			chooseNext = false
		} else if nextIsScoped {
			chooseNext = true
		} else if len(next.Tasks) > len(prev.Tasks) {
			chooseNext = true
		}
	}

	winner, fallback := prev, next
	if chooseNext {
		winner, fallback = next, prev
	}

	if strings.TrimSpace(winner.ID) == "" {
		winner.ID = fallback.ResolvedID()
	}
	if strings.TrimSpace(winner.PlanID) == "" {
		winner.PlanID = fallback.PlanID
	}
	if strings.TrimSpace(winner.Title) == "" {
		winner.Title = fallback.Title
	}
	if winner.ResolvedConversationID() == "" {
		winner.ConversationID = fallback.ResolvedConversationID()
	}
	if strings.TrimSpace(winner.UpdatedAt) == "" {
		winner.UpdatedAt = fallback.UpdatedAt
	}
	if len(winner.Tasks) == 0 && len(fallback.Tasks) > 0 {
		winner.Tasks = fallback.Tasks
	}
	// Monotonically preserve closed/completed/started timestamps and nested evidence if present on fallback.
	if strings.TrimSpace(winner.DismissedAt) == "" {
		winner.DismissedAt = fallback.DismissedAt
	}
	if strings.TrimSpace(winner.WithdrawnAt) == "" {
		winner.WithdrawnAt = fallback.WithdrawnAt
	}
	if strings.TrimSpace(winner.CancelledAt) == "" {
		winner.CancelledAt = fallback.CancelledAt
	}
	if strings.TrimSpace(winner.RejectedAt) == "" {
		winner.RejectedAt = fallback.RejectedAt
	}
	if strings.TrimSpace(winner.ExpiredAt) == "" {
		winner.ExpiredAt = fallback.ExpiredAt
	}
	if strings.TrimSpace(winner.CompletedAt) == "" {
		winner.CompletedAt = fallback.CompletedAt
	}
	if strings.TrimSpace(winner.StartedAt) == "" {
		winner.StartedAt = fallback.StartedAt
	}
	if fallback.NestedHasStarted {
		winner.NestedHasStarted = true
	}
	if fallback.HasStartedOrTerminalEvidence() {
		winner.ExtraStates = append(append([]string(nil), winner.ExtraStates...), fallback.ExtraStates...)
		for _, st := range []string{fallback.State, fallback.Status, fallback.Phase} {
			if s := strings.TrimSpace(st); s != "" {
				winner.ExtraStates = append(winner.ExtraStates, s)
			}
		}
	}
	winner.KnownKeys = persona.FilterKnownTaskPlanKeys(append(winner.KnownKeys, fallback.KnownKeys...))
	if fallback.UnknownKeyCount > winner.UnknownKeyCount {
		winner.UnknownKeyCount = fallback.UnknownKeyCount
	}
	return winner
}

// dedupeAndMergePlans merges duplicate plan IDs inside a single ListTaskPlans slice before processing or counting.
func dedupeAndMergePlans(plans []persona.TaskPlan) []persona.TaskPlan {
	if len(plans) <= 1 {
		return plans
	}
	out := make([]persona.TaskPlan, 0, len(plans))
	indexByID := make(map[string]int, len(plans))
	for _, pl := range plans {
		pid := pl.ResolvedID()
		if pid == "" {
			out = append(out, pl)
			continue
		}
		if idx, exists := indexByID[pid]; exists {
			out[idx] = mergeTaskPlan(out[idx], pl, true)
			continue
		}
		indexByID[pid] = len(out)
		out = append(out, pl)
	}
	return out
}

// collectGlobalTaskPlans polls Persona task plans globally and falls back to bounded per-conversation
// polling (tracked plans, open-task discovery candidates, recent assistant sessions, recent Lark sessions)
// when the bare /api/v1/task-plans endpoint errors, returns empty, or only covers one conversation.
func (e *Engine) collectGlobalTaskPlans(
	ctx context.Context,
	now time.Time,
	state globalApprovalsState,
	activeSessions map[string]bool,
	allTasks []persona.TaskSummary,
	taskOK bool,
	inspector GlobalTaskInspector,
	hasInspector bool,
	fetchedTaskDetails map[string]roundTaskDetailFetch,
) (planPollResult, []persona.SessionSummary, bool) {
	res := planPollResult{
		queriedConvOK:  map[string]bool{},
		queriedConvErr: map[string]bool{},
	}
	planIndexByID := map[string]int{}
	seenGlobalConvs := map[string]bool{}

	upsertPlan := func(pl persona.TaskPlan, fromConv bool) {
		pid := pl.ResolvedID()
		if pid == "" {
			res.plans = append(res.plans, pl)
			return
		}
		if idx, exists := planIndexByID[pid]; exists {
			res.plans[idx] = mergeTaskPlan(res.plans[idx], pl, fromConv)
			return
		}
		planIndexByID[pid] = len(res.plans)
		res.plans = append(res.plans, pl)
	}

	globalHasMalformed := false
	globalPlans, globalErr := e.persona.ListTaskPlans(ctx, "")
	if globalErr != nil {
		e.recordGlobalPollError("ListTaskPlans(global)", globalErr, now)
	} else {
		res.globalOK = true
		if skipped := maxSkippedMalformedInBatch(globalPlans); skipped > 0 {
			globalHasMalformed = true
			e.recordMalformedPlanSkippedDiagnostic("ListTaskPlans(global)", skipped, len(globalPlans), now)
		}
		for _, pl := range globalPlans {
			if cid := pl.ResolvedConversationID(); cid != "" {
				seenGlobalConvs[cid] = true
			}
			upsertPlan(pl, false)
		}
		if len(seenGlobalConvs) >= 2 && !globalHasMalformed {
			res.globalMultiConv = true
		}
	}

	if res.globalOK && res.globalMultiConv {
		return res, nil, false
	}

	// Build Priority 1 (active tracked plan conversations, excluding already-resolved pending-patch rows)
	// and deduplicated rotation pool for remaining candidates.
	var trackedConvs []string
	trackedSet := map[string]bool{}
	var trackedKeys []string
	for k, rec := range state.Items {
		if rec.Kind == "plan" && !rec.PendingExternalPatch && strings.TrimSpace(rec.ConversationID) != "" {
			trackedKeys = append(trackedKeys, k)
		}
	}
	sort.Strings(trackedKeys)
	for _, k := range trackedKeys {
		cid := strings.TrimSpace(state.Items[k].ConversationID)
		if cid != "" && !trackedSet[cid] {
			trackedSet[cid] = true
			trackedConvs = append(trackedConvs, cid)
		}
	}

	var pool []string
	poolSet := map[string]bool{}
	skippedActive := false
	addPool := func(cid string) {
		cid = strings.TrimSpace(cid)
		if cid == "" || trackedSet[cid] || poolSet[cid] {
			return
		}
		if activeSessions[cid] {
			skippedActive = true
			return
		}
		poolSet[cid] = true
		pool = append(pool, cid)
	}

	discoveryOK := true
	truncated := false

	// Priority 2: open Persona tasks split into:
	//   Pass 2A: zero-cost inline/cached discovery conversations across ALL open tasks (deduplicated).
	//            Tasks that only carry origin Conversation (no ExplicitSupervisor) STILL enter Pass 2B so their
	//            real supervision.supervisor is not missed!
	//   Pass 2B: separate GetTask detail budget (maxTaskSupervisorInspect) with rotation.
	if hasInspector {
		if !taskOK {
			discoveryOK = false
		} else {
			openTasks := make([]persona.TaskSummary, 0, len(allTasks))
			for _, t := range allTasks {
				if strings.TrimSpace(t.ID) == "" || isTerminalTaskPhase(t.Phase) {
					continue
				}
				openTasks = append(openTasks, t)
			}
			sort.Slice(openTasks, func(i, j int) bool {
				if openTasks[i].UpdatedAt != openTasks[j].UpdatedAt {
					return openTasks[i].UpdatedAt > openTasks[j].UpdatedAt
				}
				return openTasks[i].ID < openTasks[j].ID
			})

			e.globalApprovalsMu.Lock()
			if e.taskSupervisorCache == nil {
				e.taskSupervisorCache = map[string]cachedTaskSupervisor{}
			}
			cacheSnap := make(map[string]cachedTaskSupervisor, len(e.taskSupervisorCache))
			for tid, c := range e.taskSupervisorCache {
				cacheSnap[tid] = c
			}
			e.globalApprovalsMu.Unlock()

			var needDetailTasks []persona.TaskSummary
			for _, t := range openTasks {
				// Always harvest any inline discovery conversations (supervisor + origin) first.
				for _, cid := range t.PlanDiscoveryConversations() {
					addPool(cid)
				}
				// If summary already carries an explicit supervisor, no GetTask needed for discovery.
				if t.ExplicitSupervisor() != "" {
					continue
				}
				if cached, ok := cacheSnap[t.ID]; ok &&
					cached.updatedAt == t.UpdatedAt &&
					now.Sub(cached.cachedAt) < taskSupervisorCacheTTL {
					for _, cid := range cached.discoveryConvs {
						addPool(cid)
					}
					continue
				}
				needDetailTasks = append(needDetailTasks, t)
			}

			// Pass 2B: apply GetTask detail budget strictly to tasks lacking an explicit inline/cached supervisor.
			selectedDetailTasks := needDetailTasks
			if len(needDetailTasks) > maxTaskSupervisorInspect {
				truncated = true
				e.globalApprovalsMu.Lock()
				offset := e.taskDetailCursor % len(needDetailTasks)
				e.taskDetailCursor = (offset + maxTaskSupervisorInspect) % len(needDetailTasks)
				e.globalApprovalsMu.Unlock()
				selectedDetailTasks = make([]persona.TaskSummary, 0, maxTaskSupervisorInspect)
				for i := 0; i < maxTaskSupervisorInspect; i++ {
					selectedDetailTasks = append(selectedDetailTasks, needDetailTasks[(offset+i)%len(needDetailTasks)])
				}
			}

			newCacheEntries := map[string]cachedTaskSupervisor{}
			for _, t := range selectedDetailTasks {
				detail, err := inspector.GetTask(ctx, t.ID)
				if fetchedTaskDetails != nil && (err == nil || !isTransientGetTaskError(err)) {
					fetchedTaskDetails[t.ID] = roundTaskDetailFetch{detail: detail, err: err}
				}
				if err != nil {
					discoveryOK = false
					e.recordGlobalPollError("GetTask", err, now)
					continue
				}
				convs := detail.PlanDiscoveryConversations()
				newCacheEntries[t.ID] = cachedTaskSupervisor{
					updatedAt:      t.UpdatedAt,
					discoveryConvs: convs,
					cachedAt:       now,
				}
				for _, cid := range convs {
					addPool(cid)
				}
			}

			if len(newCacheEntries) > 0 {
				e.globalApprovalsMu.Lock()
				if e.taskSupervisorCache == nil {
					e.taskSupervisorCache = map[string]cachedTaskSupervisor{}
				}
				for tid, entry := range newCacheEntries {
					e.taskSupervisorCache[tid] = entry
				}
				if len(e.taskSupervisorCache) > 200 {
					for tid, c := range e.taskSupervisorCache {
						if now.Sub(c.cachedAt) >= taskSupervisorCacheTTL {
							delete(e.taskSupervisorCache, tid)
						}
					}
				}
				e.globalApprovalsMu.Unlock()
			}
		}
	}

	// Priority 3: recent assistant sessions from ListSessions.
	var cachedSessions []persona.SessionSummary
	hasCachedSessions := false
	if sessions, err := e.persona.ListSessions(ctx, 50); err == nil {
		cachedSessions = sessions
		hasCachedSessions = true
		var assistantSessions []persona.SessionSummary
		for _, s := range sessions {
			if s.Assistant && strings.TrimSpace(s.ResolvedID()) != "" {
				assistantSessions = append(assistantSessions, s)
			}
		}
		sort.Slice(assistantSessions, func(i, j int) bool {
			if assistantSessions[i].UpdatedAt != assistantSessions[j].UpdatedAt {
				return assistantSessions[i].UpdatedAt > assistantSessions[j].UpdatedAt
			}
			return assistantSessions[i].ResolvedID() < assistantSessions[j].ResolvedID()
		})
		for _, s := range assistantSessions {
			addPool(s.ResolvedID())
		}
	} else {
		discoveryOK = false
		e.recordGlobalPollError("ListSessions", err, now)
	}

	// Priority 4: recent Lark-bound Persona sessions from local store.
	if e.store != nil {
		for _, rec := range e.store.ListTasks(40) {
			sid := strings.TrimSpace(rec.PersonaSessionID)
			if sid == "" {
				continue
			}
			ts := rec.UpdatedAt
			if ts.IsZero() {
				ts = rec.CreatedAt
			}
			if !ts.IsZero() && now.Sub(ts) > recentStoreSessionWindow {
				continue
			}
			addPool(sid)
		}
	}

	// Select up to maxPlanFallbackSessions (12) candidates while reserving at least 1-2 rotation slots
	// for new pool candidates even when trackedConvs >= 12 (prevents permanent 13th-session starvation).
	candidates := make([]string, 0, maxPlanFallbackSessions)
	poolReserve := 0
	if len(pool) > 0 {
		poolReserve = minNewCandidateRotationSlots
		if len(pool) < poolReserve {
			poolReserve = len(pool)
		}
	}
	trackedLimit := maxPlanFallbackSessions - poolReserve
	if len(trackedConvs) <= trackedLimit {
		candidates = append(candidates, trackedConvs...)
	} else {
		truncated = true
		e.globalApprovalsMu.Lock()
		offset := e.trackedFallbackCursor % len(trackedConvs)
		e.trackedFallbackCursor = (offset + trackedLimit) % len(trackedConvs)
		e.globalApprovalsMu.Unlock()
		for i := 0; i < trackedLimit; i++ {
			candidates = append(candidates, trackedConvs[(offset+i)%len(trackedConvs)])
		}
	}

	rem := maxPlanFallbackSessions - len(candidates)
	if rem > 0 && len(pool) > 0 {
		if len(pool) <= rem {
			candidates = append(candidates, pool...)
		} else {
			truncated = true
			e.globalApprovalsMu.Lock()
			offset := e.planFallbackCursor % len(pool)
			e.planFallbackCursor = (offset + rem) % len(pool)
			e.globalApprovalsMu.Unlock()
			for i := 0; i < rem; i++ {
				candidates = append(candidates, pool[(offset+i)%len(pool)])
			}
		}
	} else if len(pool) > 0 {
		truncated = true
	}

	anyFallbackErr := globalHasMalformed
	for _, convID := range candidates {
		cPlans, cErr := e.persona.ListTaskPlans(ctx, convID)
		if cErr != nil {
			anyFallbackErr = true
			res.queriedConvErr[convID] = true
			e.recordGlobalPollError("ListTaskPlans(conversation)", cErr, now)
			continue
		}
		if skipped := maxSkippedMalformedInBatch(cPlans); skipped > 0 {
			anyFallbackErr = true
			res.queriedConvErr[convID] = true
			e.recordMalformedPlanSkippedDiagnostic("ListTaskPlans(conversation)", skipped, len(cPlans), now)
		} else {
			res.queriedConvOK[convID] = true
		}
		for _, pl := range cPlans {
			if pl.ResolvedConversationID() == "" {
				pl.ConversationID = convID
			}
			upsertPlan(pl, true)
		}
	}

	res.fallbackRan = true
	// Require actual coverage of >=1 background conversation with zero active-session skips and zero truncation.
	res.fallbackComplete = res.globalOK && discoveryOK && !anyFallbackErr && !truncated && !skippedActive && len(res.queriedConvOK) > 0
	return res, cachedSessions, hasCachedSessions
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
		qid       string
		cardTitle string
		cardMsgID string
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
				qid:       qid,
				cardTitle: pq.cardTitle,
				cardMsgID: pq.cardMsgID,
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
			_ = e.commandBot.PatchCard(patchCtx, sc.cardMsgID, cards.AnsweredCard(title+" · 已失效", reason))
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

// resolveGlobalOrDetachedAnswer handles Lark Card 2.0 button callbacks that are not bound to an active
// in-memory askOwner waiter (e.g. globally forwarded background approvals or post-restart callbacks).
func (e *Engine) resolveGlobalOrDetachedAnswer(ctx context.Context, qid, ans string) (baseTitle, patchMsgID string, retryOpts []string, handledExternally bool, err error) {
	if reason, cancelled := e.isApprovalCancelled(qid); cancelled {
		_ = e.store.AddAudit("approval_cancelled_blocked", fmt.Sprintf("拦截已取消任务的孤儿审批卡点击（ref=%s）", safeAuditRef(qid)))
		return "审批确认", "", nil, true, errors.New(reason)
	}
	if e.persona == nil || strings.HasPrefix(qid, "sa-") {
		return "", "", nil, false, nil
	}

	// Acquire resolvingQIDs defensively if caller invoked resolveGlobalOrDetachedAnswer directly.
	e.mu.Lock()
	if e.resolvingQIDs == nil {
		e.resolvingQIDs = map[string]bool{}
	}
	ownedHere := false
	if !e.resolvingQIDs[qid] {
		e.resolvingQIDs[qid] = true
		ownedHere = true
	}
	e.mu.Unlock()
	if ownedHere {
		defer e.clearResolvingQID(qid)
	}

	// Look up matching globally tracked approval record (if any) without holding the lock across HTTP I/O.
	var matched *globalApprovalRecord
	var matchedKey string
	e.globalApprovalsMu.Lock()
	st := e.loadGlobalApprovalsState()
	for k, rec := range st.Items {
		if rec.QuestionID == qid || k == qid || k == "ix:"+qid {
			cp := rec
			matched = &cp
			matchedKey = k
			break
		}
	}
	e.globalApprovalsMu.Unlock()

	if matched != nil {
		baseTitle = matched.Title
		patchMsgID = matched.CardMsgID
		retryOpts = append([]string(nil), matched.Options...)

		// If Persona already resolved this card externally and only PatchCard retry is pending,
		// forbid re-executing any Persona writeback and complete the external-resolved card patch instead.
		if matched.PendingExternalPatch {
			e.retryExternalResolutionPatch(ctx, matchedKey, *matched, e.now())
			return baseTitle, patchMsgID, nil, true, nil
		}
	}

	var writeErr error
	if strings.HasPrefix(qid, "taskask:") {
		// Refuse writeback for legacy unverified records or client-click-only escalations with a clear client-action hint.
		if matched != nil && (matched.RequiresClientClick || !matched.SupervisorTargetVerified) {
			return baseTitle, patchMsgID, nil, false, errLegacyTaskNeedClientClick
		}
		if matched == nil || matched.SupervisorSessionID == "" || matched.SupervisorMachineID == "" {
			return baseTitle, patchMsgID, nil, false, errSupervisorUnavailable
		}
		replyText := fmt.Sprintf("我在飞书确认卡上对任务「%s」选择了：%s。请按此决定直接推进，无需再发确认卡。", matched.TaskTitle, ans)
		msgID := fmt.Sprintf("lark-taskask-%s-%d", matched.TaskID, e.now().UnixNano())
		writeErr = e.persona.SendMessage(ctx, matched.SupervisorMachineID, matched.SupervisorSessionID, replyText, msgID)
	} else {
		writeErr = e.resolveDetachedAnswer(ctx, qid, ans)
		if strings.HasPrefix(qid, "plan:") {
			planID := strings.TrimPrefix(qid, "plan:")
			wantStart := strings.HasPrefix(ans, "确认启动")
			convID := ""
			if matched != nil {
				convID = matched.ConversationID
			}
			writeErr = e.refinePlanConflictError(ctx, convID, planID, wantStart, writeErr)
		}
	}

	if errors.Is(writeErr, persona.ErrInteractionQueued) {
		if matchedKey != "" {
			e.degradeTrackedApprovalToClientOnly(matchedKey, "回答已排队等待原客户端接收，请回到 **Codex / 原客户端** 直接点选确认；处理后本卡片会自动同步为已处理。")
		}
		return baseTitle, patchMsgID, nil, false, writeErr
	}
	if errors.Is(writeErr, errDesktopClientClickRequired) {
		if matchedKey != "" {
			e.degradeTrackedApprovalToClientOnly(matchedKey, "该交互属于桌面客户端会话或包含多题/多选，请回到原客户端完成确认；处理后本卡片会自动同步为已处理。")
		}
		return baseTitle, patchMsgID, nil, false, writeErr
	}

	terminalOutcome := writeErr == nil ||
		errors.Is(writeErr, persona.ErrPlanAlreadyHandled) ||
		errors.Is(writeErr, persona.ErrPlanStateConflict) ||
		errors.Is(writeErr, persona.ErrInteractionAlreadyHandled)
	if !terminalOutcome {
		return baseTitle, patchMsgID, retryOpts, false, writeErr
	}

	// Mark resolved BEFORE deleting from persisted state so slow background snapshots cannot resurrect the card.
	now := e.now()
	var resolvedKeys []string
	if matchedKey != "" {
		resolvedKeys = append(resolvedKeys, matchedKey)
	}
	if matched != nil && matched.QuestionID != "" {
		resolvedKeys = append(resolvedKeys, matched.QuestionID)
	}
	resolvedKeys = append(resolvedKeys, qid)
	e.markRecentlyResolved(now, resolvedKeys...)

	if writeErr == nil && matched != nil && matched.Kind == "interaction" && matched.LoopBreakEligible && strings.TrimSpace(matched.Fingerprint) != "" {
		e.markRecentlyResolvedFP(now, matched.Fingerprint, qid, patchMsgID, baseTitle)
	}

	if matchedKey != "" {
		e.deleteTrackedApprovalRecord(matchedKey)
	}
	if writeErr == nil {
		_ = e.store.AddAudit("global_approval_resolved", fmt.Sprintf("飞书按钮已回写 Persona 确认项（type=%s ref=%s）", approvalRefKind(qid), safeAuditRef(qid)))
	}
	return baseTitle, patchMsgID, retryOpts, false, writeErr
}
