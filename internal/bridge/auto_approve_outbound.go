// Author: xiaolicheng
package bridge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

const maxAutoApproveOutboundAttempts = 2

type autoApproveResult int

const (
	autoApproveNotMatched autoApproveResult = iota
	autoApproveResolved
	autoApproveRetryLater
	autoApproveFallbackManual
	autoApproveClaimed
	autoApproveConflict
)

const autoApprovalWriteTimeout = 15 * time.Second

// Serialize the durable check and claim with card sends, but never hold the
// locks across a Hub request. The fast, global and active-turn polls race here.
func (e *Engine) claimAutoApproval(ctx context.Context, qid string, now time.Time, failures map[string]int, limit int) autoApproveResult {
	if ctx.Err() != nil || e.LeaderEpoch() == store.StandbyEpoch || e.store != nil && !e.store.WriteGateStatus().Open {
		return autoApproveRetryLater
	}
	key := approvalKey(qid)
	e.globalApprovalsMu.Lock()
	defer e.globalApprovalsMu.Unlock()
	if e.store != nil {
		st, err := e.approvals(nil)
		if err != nil {
			return autoApproveRetryLater
		}
		if terminal, ok := st.Terminal[key]; ok {
			if terminal.Conflict {
				return autoApproveConflict
			}
			return autoApproveResolved
		}
		if _, ok := st.Items[key]; ok {
			return autoApproveNotMatched
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pruneRecentlyResolvedLocked(now)
	if e.isRecentlyResolvedLocked(key, now) || e.isRecentlyResolvedLocked(qid, now) {
		return autoApproveResolved
	}
	if failures[strings.TrimPrefix(qid, "plan:")] >= limit {
		return autoApproveFallbackManual
	}
	if _, pending := e.pendingQ[qid]; pending || e.claimingQIDs[key] || e.resolvingQIDs[qid] || e.resolvingQIDs[key] {
		return autoApproveRetryLater
	}
	e.claimingQIDs[key] = true
	e.resolvingQIDs[qid] = true
	return autoApproveClaimed
}

func (e *Engine) releaseAutoApproval(qid string) {
	e.mu.Lock()
	delete(e.claimingQIDs, approvalKey(qid))
	delete(e.resolvingQIDs, qid)
	e.mu.Unlock()
}

func (e *Engine) autoApprovalFailed(source, id string, failures map[string]int, limit int, err error, now time.Time) autoApproveResult {
	kind, code := persona.ClassifyError(err)
	if approvalConflict(err) || errors.Is(err, persona.ErrInteractionConflict) || errors.Is(err, persona.ErrPlanStillPending) {
		// The fast poll must also yield to the next manual pass, without a second POST.
		e.mu.Lock()
		failures[id] = limit
		e.mu.Unlock()
		// Poll diagnostics are throttled per source. Each manual handoff needs its own audit.
		if e.store != nil {
			_ = e.store.AddAudit("global_approval_poll_error", fmt.Sprintf("自动审批转人工（source=%s ref=%s kind=%s status=%d）", sanitizePollSource(source), safeAuditRef(id), kind, code))
		}
		return autoApproveFallbackManual
	}
	e.recordGlobalPollError(source, err, now)
	e.mu.Lock()
	defer e.mu.Unlock()
	if kind == persona.ErrKindTimeout || kind == persona.ErrKindCanceled {
		// The Hub may already have accepted this write. Re-read before
		// falling back to manual confirmation, never auto-submit it again.
		failures[id] = limit
		return autoApproveRetryLater
	}
	failures[id]++
	if failures[id] >= limit {
		return autoApproveFallbackManual
	}
	return autoApproveRetryLater
}

func (e *Engine) effectiveAutoApproveOutbound() config.AutoApproveOutboundConfig {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg.EffectiveAutoApproveOutbound()
}

func inspectToolInputMedia(input map[string]any) (hasMedia bool, invalid bool) {
	if input == nil {
		return false, false
	}
	for _, key := range []string{"image", "file"} {
		v, exists := input[key]
		if !exists || v == nil {
			continue
		}
		s, ok := v.(string)
		if !ok {
			// Fail closed on unexpected non-string types for media keys.
			return true, true
		}
		if strings.TrimSpace(s) != "" {
			hasMedia = true
		}
	}
	return hasMedia, false
}

func isASCIIAlphaNum(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

// matchesBlockedNameToken performs a case-insensitive boundary-aware match for a protected name.
// For names of length >= 5, a following uppercase ASCII letter (CamelCase like "AliceChen") is
// also treated as a boundary so concatenated names cannot bypass protection, while short aliases
// avoid false positives on unrelated English words (e.g. "ali" in "valid").
func matchesBlockedNameToken(haystack string, blockedNames []string) bool {
	if strings.TrimSpace(haystack) == "" || len(blockedNames) == 0 {
		return false
	}
	lowerHay := strings.ToLower(haystack)
	for _, raw := range blockedNames {
		needle := strings.ToLower(strings.TrimSpace(raw))
		if len([]rune(needle)) < 2 {
			continue
		}
		firstRune, _ := utf8.DecodeRuneInString(needle)
		lastRune, _ := utf8.DecodeLastRuneInString(needle)
		needleStartsAlphaNum := isASCIIAlphaNum(firstRune)
		needleEndsAlphaNum := isASCIIAlphaNum(lastRune)
		needleRunes := len([]rune(needle))

		searchFrom := 0
		for searchFrom < len(lowerHay) {
			idx := strings.Index(lowerHay[searchFrom:], needle)
			if idx < 0 {
				break
			}
			absStart := searchFrom + idx
			absEnd := absStart + len(needle)

			leftOK := true
			if needleStartsAlphaNum && absStart > 0 {
				prevRune, _ := utf8.DecodeLastRuneInString(lowerHay[:absStart])
				if isASCIIAlphaNum(prevRune) {
					leftOK = false
				}
			}
			rightOK := true
			if needleEndsAlphaNum && absEnd < len(lowerHay) {
				nextLowerRune, _ := utf8.DecodeRuneInString(lowerHay[absEnd:])
				if isASCIIAlphaNum(nextLowerRune) {
					rightOK = false
					// Allow CamelCase boundary for longer full names (e.g. "AliceChen") when original byte length aligns.
					if needleRunes >= 5 && len(haystack) == len(lowerHay) && absEnd < len(haystack) {
						origNext, _ := utf8.DecodeRuneInString(haystack[absEnd:])
						if origNext >= 'A' && origNext <= 'Z' {
							rightOK = true
						}
					}
				}
			}
			if leftOK && rightOK {
				return true
			}
			_, step := utf8.DecodeRuneInString(lowerHay[absStart:])
			if step <= 0 {
				step = 1
			}
			searchFrom = absStart + step
		}
	}
	return false
}

// containsExplicitAtBlockedName reports whether text contains an explicit @ / ＠ mention of any
// protected name (ignoring ordinary email addresses like ops@example.com).
func containsExplicitAtBlockedName(text string, blockedNames []string) bool {
	if strings.TrimSpace(text) == "" || len(blockedNames) == 0 {
		return false
	}
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == '@' || r == '＠' {
			// Skip email addresses where an ASCII alphanumeric character immediately precedes '@'.
			isEmail := false
			if r == '@' && i > 0 {
				prev, _ := utf8.DecodeLastRuneInString(text[:i])
				if isASCIIAlphaNum(prev) {
					isEmail = true
				}
			}
			if !isEmail {
				rest := text[i+size:]
				// Allow optional horizontal spaces / NBSP / zero-width chars right after '@' (e.g. "@ Alice").
				trimmed := strings.TrimLeftFunc(rest, func(ch rune) bool {
					return ch == ' ' || ch == '\t' || ch == '\u00a0' || ch == '\u200b' || ch == '\ufeff'
				})
				if trimmed != "" {
					lowerTrimmed := strings.ToLower(trimmed)
					for _, raw := range blockedNames {
						needle := strings.ToLower(strings.TrimSpace(raw))
						if len([]rune(needle)) < 2 {
							continue
						}
						if !strings.HasPrefix(lowerTrimmed, needle) {
							continue
						}
						end := len(needle)
						if end == len(lowerTrimmed) {
							return true
						}
						lastRune, _ := utf8.DecodeLastRuneInString(needle)
						if !isASCIIAlphaNum(lastRune) {
							return true
						}
						nextLower, _ := utf8.DecodeRuneInString(lowerTrimmed[end:])
						if !isASCIIAlphaNum(nextLower) {
							return true
						}
						if len([]rune(needle)) >= 5 && len(trimmed) == len(lowerTrimmed) && end < len(trimmed) {
							origNext, _ := utf8.DecodeRuneInString(trimmed[end:])
							if origNext >= 'A' && origNext <= 'Z' {
								return true
							}
						}
					}
				}
			}
		}
		i += size
	}
	return false
}

// mentionsHitBlocked inspects structured ToolInput["mentions"].
// Fails closed (returns blocked=true) if mentions is present with an unexpected schema, or if
// any mention matches blockedUsers (by exact id) or blockedNames (by display name).
func mentionsHitBlocked(input map[string]any, blockedUsers map[string]bool, blockedNames []string) bool {
	if input == nil {
		return false
	}
	raw, exists := input["mentions"]
	if !exists || raw == nil {
		return false
	}
	checkItem := func(m map[string]any) bool {
		if m == nil {
			return true
		}
		if idVal, hasID := m["id"]; hasID && idVal != nil {
			idStr, ok := idVal.(string)
			if !ok {
				return true
			}
			if blockedUsers[strings.TrimSpace(idStr)] {
				return true
			}
		}
		if nameVal, hasName := m["name"]; hasName && nameVal != nil {
			nameStr, ok := nameVal.(string)
			if !ok {
				return true
			}
			if matchesBlockedNameToken(nameStr, blockedNames) {
				return true
			}
		}
		return false
	}

	switch typed := raw.(type) {
	case []any:
		for _, elem := range typed {
			m, ok := elem.(map[string]any)
			if !ok || checkItem(m) {
				return true
			}
		}
		return false
	case []map[string]any:
		for _, m := range typed {
			if checkItem(m) {
				return true
			}
		}
		return false
	default:
		// Unexpected type for mentions -> fail closed.
		return true
	}
}

// extractSummaryTargetHeader returns the first "发给：..." line from the header section of a
// larkx_send / larkx_send_dm summary (strictly before "内容（全文）：" / "内容：" body markers).
func extractSummaryTargetHeader(summary string) string {
	for _, line := range strings.Split(summary, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "内容（全文）：") || strings.HasPrefix(trimmed, "内容：") {
			break
		}
		if strings.HasPrefix(trimmed, "发给：") {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, "发给："))
		}
	}
	return ""
}

// extractSummaryQuotedTitle extracts the 『title』 target from the first line of a larkx_edit or
// larkx_react summary.
func extractSummaryQuotedTitle(summary string) string {
	firstLine := summary
	if idx := strings.IndexByte(summary, '\n'); idx >= 0 {
		firstLine = summary[:idx]
	}
	start := strings.Index(firstLine, "『")
	if start < 0 {
		return ""
	}
	rest := firstLine[start+len("『"):]
	end := strings.Index(rest, "』")
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(rest[:end])
}

func isUnknownDMTarget(target string) bool {
	return strings.Contains(target, "未知私聊") || strings.Contains(target, "还不知道是谁")
}

// looksLikeDirectTitle heuristically distinguishes a 1:1 DM display title from a multi-person
// business group title for larkx_edit / larkx_react summary fallback checks.
func looksLikeDirectTitle(title string) bool {
	t := strings.TrimSpace(title)
	if t == "" {
		return false
	}
	if strings.ContainsAny(t, ",，、") {
		return false
	}
	lower := strings.ToLower(t)
	for _, groupMarker := range []string{"group", " and ", "more", "群", "对接", "专项", "小分队", "沟通", "crm", "tech"} {
		if strings.Contains(lower, groupMarker) {
			return false
		}
	}
	// Strip control chars; unusually long titles are group descriptions.
	cleanLen := 0
	for _, r := range t {
		if !unicode.IsControl(r) {
			cleanLen++
		}
	}
	return cleanLen <= 48
}

// normalizeOutboundLarkxTool strips known trusted MCP namespaces (mcp__persona__, mcp__larkx__,
// mcp__jarvis__) from a tool name while remaining fail-closed for arbitrary unknown prefixes.
func normalizeOutboundLarkxTool(raw string) string {
	s := strings.TrimSpace(raw)
	for _, prefix := range []string{"mcp__persona__", "mcp__larkx__", "mcp__jarvis__"} {
		if strings.HasPrefix(s, prefix) {
			return strings.TrimPrefix(s, prefix)
		}
	}
	return s
}

// matchAutoApproveOutboundAllowlist evaluates an interaction against explicit opt-in allowlist
// rules. Every check fails closed: only exact larkx_send permission prompts targeting a
// whitelisted chat ID (and matching optional session title filters, with no media attachments
// unless explicitly allowed) return ok=true.
func matchAutoApproveOutboundAllowlist(cfg config.AutoApproveOutboundConfig, ix persona.Interaction) (string, string, bool) {
	if len(cfg.Rules) == 0 {
		return "", "", false
	}
	tool := normalizeOutboundLarkxTool(ix.ToolName)
	if tool != "larkx_send" {
		return "", "", false
	}
	rawChat, ok := ix.ToolInput["chat"].(string)
	if !ok {
		return "", "", false
	}
	chatID := strings.TrimSpace(rawChat)
	if chatID == "" {
		return "", "", false
	}
	hasMedia, invalidMedia := inspectToolInputMedia(ix.ToolInput)
	if invalidMedia {
		return "", "", false
	}
	if !hasMedia {
		rawText, ok := ix.ToolInput["text"].(string)
		if !ok || strings.TrimSpace(rawText) == "" {
			return "", "", false
		}
	} else if textVal, exists := ix.ToolInput["text"]; exists && textVal != nil {
		if _, ok := textVal.(string); !ok {
			return "", "", false
		}
	}
	sessionTitle := strings.TrimSpace(ix.SessionTitle)
	if sessionTitle == "" {
		sessionTitle = strings.TrimSpace(ix.TaskTitle)
	}

	for _, rule := range cfg.Rules {
		rTool := strings.TrimSpace(rule.ToolName)
		if rTool == "" {
			rTool = "larkx_send"
		}
		if rTool != "larkx_send" || tool != rTool {
			continue
		}
		rChat := strings.TrimSpace(rule.ChatID)
		if rChat == "" || rChat == "*" || chatID != rChat {
			continue
		}
		if hasMedia && !rule.AllowMedia {
			continue
		}
		if len(rule.SessionTitleContains) > 0 {
			matchedTitle := false
			for _, sub := range rule.SessionTitleContains {
				needle := strings.TrimSpace(sub)
				if needle != "" && strings.Contains(sessionTitle, needle) {
					matchedTitle = true
					break
				}
			}
			if !matchedTitle {
				continue
			}
		}
		return rTool, chatID, true
	}
	return "", "", false
}

// matchAutoApproveOutboundBlocklist evaluates an interaction under blocklist mode:
// explicitly allowed Feishu tools auto-approve UNLESS targeting a protected user/chat,
// an unknown DM, a protected DM display name, or explicitly mentioning a protected user/name.
func matchAutoApproveOutboundBlocklist(cfg config.AutoApproveOutboundConfig, ix persona.Interaction) (string, string, bool) {
	tool := normalizeOutboundLarkxTool(ix.ToolName)
	if !config.IsValidOutboundBlocklistTool(tool) {
		return "", "", false
	}
	toolAllowed := false
	for _, t := range cfg.AllowedTools {
		if strings.TrimSpace(t) == tool {
			toolAllowed = true
			break
		}
	}
	if !toolAllowed {
		return "", "", false
	}

	blockedUsers := make(map[string]bool, len(cfg.BlockedUserIDs))
	for _, id := range cfg.BlockedUserIDs {
		if s := strings.TrimSpace(id); s != "" {
			blockedUsers[s] = true
		}
	}
	blockedChats := make(map[string]bool, len(cfg.BlockedChatIDs))
	for _, id := range cfg.BlockedChatIDs {
		if s := strings.TrimSpace(id); s != "" {
			blockedChats[s] = true
		}
	}
	blockedNames := make([]string, 0, len(cfg.BlockedNames))
	for _, n := range cfg.BlockedNames {
		if s := strings.ToLower(strings.TrimSpace(n)); len([]rune(s)) >= 2 {
			blockedNames = append(blockedNames, s)
		}
	}
	// Fail closed if blocklist has no protection entries at all.
	if len(blockedUsers)+len(blockedChats)+len(blockedNames) == 0 {
		return "", "", false
	}
	requireConfirmOnAt := cfg.EffectiveRequireConfirmOnAt()

	switch tool {
	case "larkx_send":
		rawChat, ok := ix.ToolInput["chat"].(string)
		if !ok {
			return "", "", false
		}
		chatID := strings.TrimSpace(rawChat)
		if chatID == "" {
			return "", "", false
		}
		hasMedia, invalidMedia := inspectToolInputMedia(ix.ToolInput)
		if invalidMedia || (hasMedia && !cfg.AllowMedia) {
			return "", "", false
		}
		var text string
		if textVal, exists := ix.ToolInput["text"]; exists && textVal != nil {
			s, ok := textVal.(string)
			if !ok {
				return "", "", false
			}
			text = s
		}
		if !hasMedia && strings.TrimSpace(text) == "" {
			return "", "", false
		}
		if blockedChats[chatID] {
			return "", "", false
		}
		// Fallback guard on summary target line for unknown/new DM chats.
		if targetHeader := extractSummaryTargetHeader(ix.Summary); targetHeader != "" {
			if isUnknownDMTarget(targetHeader) {
				return "", "", false
			}
			if strings.Contains(targetHeader, "〔私聊〕") || strings.Contains(strings.ToLower(targetHeader), "[dm]") {
				dmName := strings.TrimSpace(strings.TrimSuffix(targetHeader, "〔私聊〕"))
				if matchesBlockedNameToken(dmName, blockedNames) {
					return "", "", false
				}
			}
		}
		if requireConfirmOnAt {
			if mentionsHitBlocked(ix.ToolInput, blockedUsers, blockedNames) {
				return "", "", false
			}
			if containsExplicitAtBlockedName(text, blockedNames) {
				return "", "", false
			}
		}
		return tool, chatID, true

	case "larkx_send_dm":
		rawUser, ok := ix.ToolInput["user"].(string)
		if !ok {
			return "", "", false
		}
		userID := strings.TrimSpace(rawUser)
		if userID == "" {
			return "", "", false
		}
		hasMedia, invalidMedia := inspectToolInputMedia(ix.ToolInput)
		if invalidMedia || (hasMedia && !cfg.AllowMedia) {
			return "", "", false
		}
		var text string
		if textVal, exists := ix.ToolInput["text"]; exists && textVal != nil {
			s, ok := textVal.(string)
			if !ok {
				return "", "", false
			}
			text = s
		}
		if !hasMedia && strings.TrimSpace(text) == "" {
			return "", "", false
		}
		if blockedUsers[userID] {
			return "", "", false
		}
		if targetHeader := extractSummaryTargetHeader(ix.Summary); targetHeader != "" {
			if isUnknownDMTarget(targetHeader) {
				return "", "", false
			}
			dmName := strings.TrimSpace(strings.TrimSuffix(targetHeader, "〔私聊〕"))
			if matchesBlockedNameToken(dmName, blockedNames) {
				return "", "", false
			}
		}
		return tool, userID, true

	case "larkx_edit":
		rawChat, ok := ix.ToolInput["chat"].(string)
		if !ok {
			return "", "", false
		}
		chatID := strings.TrimSpace(rawChat)
		rawMsgID, ok := ix.ToolInput["message_id"].(string)
		if !ok || strings.TrimSpace(rawMsgID) == "" {
			return "", "", false
		}
		text, ok := ix.ToolInput["text"].(string)
		if !ok || strings.TrimSpace(text) == "" {
			return "", "", false
		}
		if chatID == "" || blockedChats[chatID] {
			return "", "", false
		}
		if title := extractSummaryQuotedTitle(ix.Summary); title != "" {
			if isUnknownDMTarget(title) || (looksLikeDirectTitle(title) && matchesBlockedNameToken(title, blockedNames)) {
				return "", "", false
			}
		}
		if requireConfirmOnAt {
			if mentionsHitBlocked(ix.ToolInput, blockedUsers, blockedNames) {
				return "", "", false
			}
			if containsExplicitAtBlockedName(text, blockedNames) {
				return "", "", false
			}
		}
		return tool, chatID, true

	case "larkx_react":
		rawChat, ok := ix.ToolInput["chat"].(string)
		if !ok {
			return "", "", false
		}
		chatID := strings.TrimSpace(rawChat)
		rawMsgID, ok := ix.ToolInput["message_id"].(string)
		if !ok || strings.TrimSpace(rawMsgID) == "" {
			return "", "", false
		}
		rawKey, ok := ix.ToolInput["key"].(string)
		if !ok || strings.TrimSpace(rawKey) == "" {
			return "", "", false
		}
		if _, ok := ix.ToolInput["active"].(bool); !ok {
			return "", "", false
		}
		if chatID == "" || blockedChats[chatID] {
			return "", "", false
		}
		if title := extractSummaryQuotedTitle(ix.Summary); title != "" {
			if isUnknownDMTarget(title) || (looksLikeDirectTitle(title) && matchesBlockedNameToken(title, blockedNames)) {
				return "", "", false
			}
		}
		return tool, chatID, true
	}

	return "", "", false
}

// matchAutoApproveOutbound evaluates an interaction against the configured outbound auto-approval policy.
func matchAutoApproveOutbound(cfg config.AutoApproveOutboundConfig, ix persona.Interaction) (string, string, bool) {
	if !cfg.Enabled {
		return "", "", false
	}
	if strings.TrimSpace(ix.ID) == "" || isQueued(ix) {
		return "", "", false
	}
	if !strings.EqualFold(strings.TrimSpace(ix.Kind), "permission") {
		return "", "", false
	}
	if ix.ToolInput == nil {
		return "", "", false
	}
	switch cfg.EffectiveMode() {
	case config.AutoApproveOutboundModeBlocklist:
		return matchAutoApproveOutboundBlocklist(cfg, ix)
	case config.AutoApproveOutboundModeAllowlist:
		return matchAutoApproveOutboundAllowlist(cfg, ix)
	default:
		return "", "", false
	}
}

// tryAutoApproveOutbound resolves an eligible outbound permission interaction directly against
// Persona Hub without sending a Lark confirmation card to the owner.
// Honors leader epoch fencing and the emergency WriteGate; degrades to manual approval after
// repeated resolution failures so messages are never silently dropped.
func (e *Engine) tryAutoApproveOutbound(ctx context.Context, ix persona.Interaction, now time.Time) autoApproveResult {
	if e.persona == nil {
		return autoApproveNotMatched
	}
	if now.IsZero() {
		now = e.now()
	}
	cfg := e.effectiveAutoApproveOutbound()
	toolName, targetRef, matched := matchAutoApproveOutbound(cfg, ix)
	if !matched {
		return autoApproveNotMatched
	}

	if result := e.claimAutoApproval(ctx, ix.ID, now, e.autoApproveFailures, maxAutoApproveOutboundAttempts); result != autoApproveClaimed {
		return result
	}
	defer e.releaseAutoApproval(ix.ID)

	writeCtx, cancel := context.WithTimeout(ctx, autoApprovalWriteTimeout)
	defer cancel()
	err := e.persona.ResolveInteraction(writeCtx, ix.ID, map[string]any{"allow": true})
	if terminalApprovalResult(err) || errors.Is(err, persona.ErrInteractionQueued) && !approvalConflict(err) {
		e.finishUntrackedApproval(ix.ID, err)
		e.mu.Lock()
		delete(e.autoApproveFailures, ix.ID)
		e.mu.Unlock()
		if approvalConflict(err) {
			return autoApproveConflict
		}
		if err == nil {
			if e.store != nil {
				_ = e.store.AddAudit("auto_approve_outbound", fmt.Sprintf("按外发策略自动放行（mode=%s tool=%s target=%s ref=%s）", cfg.EffectiveMode(), toolName, safeAuditRef(targetRef), safeAuditRef(ix.ID)))
			}
			fmt.Fprintf(os.Stderr, "[bridge] auto-approved outbound interaction mode=%s ref=%s tool=%s target=%s\n", cfg.EffectiveMode(), safeAuditRef(ix.ID), toolName, safeAuditRef(targetRef))
		}
		return autoApproveResolved
	}

	return e.autoApprovalFailed("ResolveInteraction(auto)", ix.ID, e.autoApproveFailures, maxAutoApproveOutboundAttempts, err, now)
}

// RunOutboundAutoApprovePass performs a lightweight local-only scan of Persona Hub interactions
// and auto-approves only those matching the outbound auto-approval policy. Non-matching prompts
// (e.g. protected contacts or ask_user questions) are untouched for the normal approval pipeline.
func (e *Engine) RunOutboundAutoApprovePass(ctx context.Context, now time.Time) int {
	if e.persona == nil {
		return 0
	}
	cfg := e.effectiveAutoApproveOutbound()
	if !cfg.Enabled {
		return 0
	}
	if e.LeaderEpoch() == store.StandbyEpoch {
		return 0
	}
	if e.store != nil && !e.store.WriteGateStatus().Open {
		return 0
	}
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	ixList, err := e.persona.ListInteractions(listCtx)
	cancel()
	if err != nil {
		return 0
	}
	if now.IsZero() {
		now = e.now()
	}
	resolved := 0
	for _, ix := range ixList {
		if e.tryAutoApproveOutbound(ctx, ix, now) == autoApproveResolved {
			resolved++
		}
	}
	return resolved
}

// StartOutboundAutoApproveLoop runs a fast loopback-only poll so auto-approved outbound sends
// and auto-approved pending task plans resolve within ~1.5s even for detached/background or
// Persona-App-initiated conversations.
func (e *Engine) StartOutboundAutoApproveLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 1500 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := e.now()
			e.RunOutboundAutoApprovePass(ctx, now)
			e.RunPermissionAutoApprovePass(ctx, now)
			e.RunTaskPlanAutoApprovePass(ctx, now)
		}
	}
}

func (e *Engine) pruneAutoApproveFailures(liveIDs map[string]bool) {
	e.mu.Lock()
	for id := range e.autoApproveFailures {
		if !liveIDs[id] {
			delete(e.autoApproveFailures, id)
		}
	}
	e.mu.Unlock()
}
