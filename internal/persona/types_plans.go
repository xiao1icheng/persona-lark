// Author: xiaolicheng
package persona

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"
)

// TaskPlan represents a multi-step plan waiting for owner confirmation.
type TaskPlan struct {
	ID                      string           `json:"id"`
	PlanID                  string           `json:"plan_id,omitempty"`
	State                   string           `json:"state"`
	Status                  string           `json:"status,omitempty"`
	Phase                   string           `json:"phase,omitempty"`
	Title                   string           `json:"title,omitempty"`
	ConversationID          string           `json:"conversation_id,omitempty"`
	Conversation            string           `json:"conversation,omitempty"`
	SessionID               string           `json:"session_id,omitempty"`
	NeedsStart              *bool            `json:"needs_start,omitempty"`
	AwaitingStart           *bool            `json:"awaiting_start,omitempty"`
	WaitingForStart         *bool            `json:"waiting_for_start,omitempty"`
	RequiresApproval        *bool            `json:"requires_approval,omitempty"`
	CanStart                *bool            `json:"can_start,omitempty"`
	Pending                 *bool            `json:"pending,omitempty"`
	StartedAt               string           `json:"started_at,omitempty"`
	DismissedAt             string           `json:"dismissed_at,omitempty"`
	WithdrawnAt             string           `json:"withdrawn_at,omitempty"`
	CancelledAt             string           `json:"cancelled_at,omitempty"`
	RejectedAt              string           `json:"rejected_at,omitempty"`
	ExpiredAt               string           `json:"expired_at,omitempty"`
	CompletedAt             string           `json:"completed_at,omitempty"`
	UpdatedAt               string           `json:"updated_at,omitempty"`
	Tasks                   []map[string]any `json:"tasks"`
	KnownKeys               []string         `json:"-"`
	UnknownKeyCount         int              `json:"-"`
	ExtraStates             []string         `json:"-"` // preserves nested/merged state values so terminal states are never shadowed
	NestedHasStarted        bool             `json:"-"` // preserves nested subtask started/terminal evidence when outer also has tasks
	SkippedMalformedInBatch int              `json:"-"` // count of malformed sibling entries skipped in the same ListTaskPlans batch
}

var knownTaskPlanKeys = map[string]bool{
	"id": true, "plan_id": true, "planId": true, "plan": true,
	"state": true, "status": true, "phase": true,
	"title": true, "name": true, "summary": true,
	"conversation_id": true, "conversationId": true, "conversation": true,
	"session_id": true, "sessionId": true,
	"needs_start": true, "needsStart": true,
	"awaiting_start": true, "awaitingStart": true,
	"waiting_for_start": true, "waitingForStart": true,
	"requires_approval": true, "requiresApproval": true,
	"can_start": true, "canStart": true,
	"pending":    true,
	"started_at": true, "startedAt": true,
	"dismissed_at": true, "dismissedAt": true,
	"withdrawn_at": true, "withdrawnAt": true,
	"cancelled_at": true, "cancelledAt": true, "canceled_at": true, "canceledAt": true,
	"rejected_at": true, "rejectedAt": true,
	"expired_at": true, "expiredAt": true,
	"completed_at": true, "completedAt": true,
	"updated_at": true, "updatedAt": true,
	"created_at": true, "createdAt": true,
	"tasks": true, "items": true, "steps": true,
}

// FilterKnownTaskPlanKeys returns a sorted slice containing only whitelisted TaskPlan JSON field names.
func FilterKnownTaskPlanKeys(keys []string) []string {
	if len(keys) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(keys))
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if knownTaskPlanKeys[k] && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func extractJSONString(raw map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		b, ok := raw[k]
		if !ok {
			continue
		}
		tb := bytes.TrimSpace(b)
		if len(tb) == 0 || bytes.Equal(tb, []byte("null")) {
			continue
		}
		var s string
		if json.Unmarshal(tb, &s) == nil {
			if t := strings.TrimSpace(s); t != "" {
				return t
			}
		}
	}
	return ""
}

func extractJSONStringOrNestedID(raw map[string]json.RawMessage, key string) string {
	b, ok := raw[key]
	if !ok {
		return ""
	}
	tb := bytes.TrimSpace(b)
	if len(tb) == 0 || bytes.Equal(tb, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(tb, &s) == nil {
		return strings.TrimSpace(s)
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(tb, &obj) == nil && obj != nil {
		return extractJSONString(obj, "id", "session_id", "sessionId", "conversation_id", "conversationId")
	}
	return ""
}

// extractJSONBool preserves JSON tri-state semantics (absent / null -> nil, true -> &true, false -> &false)
// so JSON null never decodes as false and never masks subsequent synonym keys.
func extractJSONBool(raw map[string]json.RawMessage, keys ...string) *bool {
	for _, k := range keys {
		b, ok := raw[k]
		if !ok {
			continue
		}
		tb := bytes.TrimSpace(b)
		if len(tb) == 0 || bytes.Equal(tb, []byte("null")) {
			continue
		}
		var v bool
		if json.Unmarshal(tb, &v) == nil {
			return &v
		}
	}
	return nil
}

// UnmarshalJSON decodes TaskPlan tolerantly across Persona Hub field/casing/envelope variants.
func (p *TaskPlan) UnmarshalJSON(data []byte) error {
	tbData := bytes.TrimSpace(data)
	if len(tbData) == 0 || bytes.Equal(tbData, []byte("null")) || tbData[0] != '{' {
		return &APIError{Kind: ErrKindDecodeSchema}
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(tbData, &raw); err != nil {
		return &APIError{Kind: ErrKindDecodeSchema}
	}
	if len(raw) == 0 {
		return &APIError{Kind: ErrKindDecodeSchema}
	}
	knownKeys := make([]string, 0, len(raw))
	unknownKeyCount := 0
	for k := range raw {
		if knownTaskPlanKeys[k] {
			knownKeys = append(knownKeys, k)
		} else {
			unknownKeyCount++
		}
	}
	if len(knownKeys) == 0 {
		return &APIError{Kind: ErrKindDecodeSchema}
	}
	sort.Strings(knownKeys)

	out := TaskPlan{
		KnownKeys:       knownKeys,
		UnknownKeyCount: unknownKeyCount,
	}
	out.ID = extractJSONString(raw, "id", "plan_id", "planId", "plan")
	out.PlanID = extractJSONString(raw, "plan_id", "planId")
	out.State = extractJSONString(raw, "state")
	out.Status = extractJSONString(raw, "status")
	out.Phase = extractJSONString(raw, "phase")
	out.Title = extractJSONString(raw, "title", "name", "summary")
	out.ConversationID = extractJSONString(raw, "conversation_id", "conversationId")
	out.Conversation = extractJSONStringOrNestedID(raw, "conversation")
	out.SessionID = extractJSONString(raw, "session_id", "sessionId")
	out.NeedsStart = extractJSONBool(raw, "needs_start", "needsStart")
	out.AwaitingStart = extractJSONBool(raw, "awaiting_start", "awaitingStart")
	out.WaitingForStart = extractJSONBool(raw, "waiting_for_start", "waitingForStart")
	out.RequiresApproval = extractJSONBool(raw, "requires_approval", "requiresApproval")
	out.CanStart = extractJSONBool(raw, "can_start", "canStart")
	out.Pending = extractJSONBool(raw, "pending")
	out.StartedAt = extractJSONString(raw, "started_at", "startedAt")
	out.DismissedAt = extractJSONString(raw, "dismissed_at", "dismissedAt")
	out.WithdrawnAt = extractJSONString(raw, "withdrawn_at", "withdrawnAt")
	out.CancelledAt = extractJSONString(raw, "cancelled_at", "cancelledAt", "canceled_at", "canceledAt")
	out.RejectedAt = extractJSONString(raw, "rejected_at", "rejectedAt")
	out.ExpiredAt = extractJSONString(raw, "expired_at", "expiredAt")
	out.CompletedAt = extractJSONString(raw, "completed_at", "completedAt")
	out.UpdatedAt = extractJSONString(raw, "updated_at", "updatedAt")

	for _, tk := range []string{"tasks", "items", "steps"} {
		if b, ok := raw[tk]; ok && len(b) > 0 && string(bytes.TrimSpace(b)) != "null" {
			var tasks []map[string]any
			if json.Unmarshal(b, &tasks) == nil {
				out.Tasks = tasks
				break
			}
		}
	}

	if b, ok := raw["plan"]; ok {
		tb := bytes.TrimSpace(b)
		if len(tb) > 0 && tb[0] == '{' {
			var nested TaskPlan
			if err := json.Unmarshal(tb, &nested); err != nil {
				return &APIError{Kind: ErrKindDecodeSchema}
			}
			if out.ID == "" {
				out.ID = nested.ResolvedID()
			}
			if out.PlanID == "" {
				out.PlanID = nested.PlanID
			}
			// Always preserve ALL nested states alongside outer states so terminal states on either side win.
			out.ExtraStates = appendUniqueNonEmpty(out.ExtraStates, nested.allStateValues()...)
			if out.State == "" {
				out.State = nested.State
			}
			if out.Status == "" {
				out.Status = nested.Status
			}
			if out.Phase == "" {
				out.Phase = nested.Phase
			}
			if out.Title == "" {
				out.Title = nested.Title
			}
			if out.ConversationID == "" {
				out.ConversationID = nested.ConversationID
			}
			if out.Conversation == "" {
				out.Conversation = nested.Conversation
			}
			if out.SessionID == "" {
				out.SessionID = nested.SessionID
			}
			if len(out.Tasks) == 0 && len(nested.Tasks) > 0 {
				out.Tasks = nested.Tasks
			} else if nested.HasStartedOrTerminalEvidence() {
				out.NestedHasStarted = true
			}
			// Merge tri-state boolean flags: explicit false on nested also wins if outer did not set it (or if outer only had stale pending wrapper).
			mergeNestedBool := func(dst **bool, src *bool) {
				if src == nil {
					return
				}
				if *dst == nil || (!*src && **dst) {
					v := *src
					*dst = &v
				}
			}
			mergeNestedBool(&out.NeedsStart, nested.NeedsStart)
			mergeNestedBool(&out.AwaitingStart, nested.AwaitingStart)
			mergeNestedBool(&out.WaitingForStart, nested.WaitingForStart)
			mergeNestedBool(&out.RequiresApproval, nested.RequiresApproval)
			mergeNestedBool(&out.CanStart, nested.CanStart)
			mergeNestedBool(&out.Pending, nested.Pending)
			if out.StartedAt == "" {
				out.StartedAt = nested.StartedAt
			}
			if out.DismissedAt == "" {
				out.DismissedAt = nested.DismissedAt
			}
			if out.WithdrawnAt == "" {
				out.WithdrawnAt = nested.WithdrawnAt
			}
			if out.CancelledAt == "" {
				out.CancelledAt = nested.CancelledAt
			}
			if out.RejectedAt == "" {
				out.RejectedAt = nested.RejectedAt
			}
			if out.ExpiredAt == "" {
				out.ExpiredAt = nested.ExpiredAt
			}
			if out.CompletedAt == "" {
				out.CompletedAt = nested.CompletedAt
			}
			if out.UpdatedAt == "" {
				out.UpdatedAt = nested.UpdatedAt
			}
			out.KnownKeys = FilterKnownTaskPlanKeys(append(out.KnownKeys, nested.KnownKeys...))
			out.UnknownKeyCount += nested.UnknownKeyCount
		}
	}

	if out.State == "" && out.Status != "" {
		out.State = out.Status
	}
	*p = out
	return nil
}

func normalizePlanState(s string) string {
	low := strings.ToLower(strings.TrimSpace(s))
	low = strings.ReplaceAll(low, "-", "_")
	low = strings.ReplaceAll(low, " ", "_")
	return low
}

// ResolvedID returns the canonical plan ID from id / plan_id.
func (p TaskPlan) ResolvedID() string {
	if s := strings.TrimSpace(p.ID); s != "" {
		return s
	}
	return strings.TrimSpace(p.PlanID)
}

// ResolvedConversationID returns the conversation/session ID associated with this plan, if present.
func (p TaskPlan) ResolvedConversationID() string {
	for _, cand := range []string{p.ConversationID, p.Conversation, p.SessionID} {
		if s := strings.TrimSpace(cand); s != "" {
			return s
		}
	}
	return ""
}

func isClosedPlanState(st string) bool {
	switch st {
	case "dismissed", "cancelled", "canceled", "withdrawn", "rejected", "declined", "expired", "aborted", "superseded", "archived":
		return true
	default:
		return false
	}
}

func isCompletedPlanState(st string) bool {
	switch st {
	case "done", "completed", "finished", "succeeded", "closed", "failed", "error":
		return true
	default:
		return false
	}
}

func isExplicitNonPendingPlanState(st string) bool {
	if isClosedPlanState(st) || isCompletedPlanState(st) {
		return true
	}
	switch st {
	case "started", "running", "active", "working", "executing", "in_progress",
		"dispatched", "launched", "queued", "approved", "accepted", "applied",
		"partially_started":
		return true
	default:
		return false
	}
}

func isStrictPendingPlanState(st string) bool {
	switch st {
	case "pending", "proposed", "draft",
		"waiting", "waiting_start", "waiting_for_start",
		"waiting_approval", "waiting_for_approval",
		"waiting_confirmation", "waiting_for_confirmation",
		"waiting_user", "waiting_for_user", "waiting_owner", "waiting_for_owner",
		"awaiting_start", "awaiting_approval", "awaiting_confirmation", "awaiting_user", "awaiting_owner",
		"pending_start", "pending_approval", "pending_confirmation", "pending_user",
		"needs_start", "needs_approval", "needs_confirmation", "needs_you", "needs_user",
		"unstarted", "unconfirmed":
		return true
	default:
		return false
	}
}

func isSoftPendingPlanState(st string) bool {
	switch st {
	case "open", "ready", "created", "planned":
		return true
	default:
		return false
	}
}

func (p TaskPlan) allStateValues() []string {
	states := make([]string, 0, 3+len(p.ExtraStates))
	for _, cand := range []string{p.State, p.Status, p.Phase} {
		if s := normalizePlanState(cand); s != "" {
			states = append(states, s)
		}
	}
	for _, cand := range p.ExtraStates {
		if s := normalizePlanState(cand); s != "" {
			states = append(states, s)
		}
	}
	return states
}

// ResolvedState returns the normalized plan state across state / status / phase / nested states,
// prioritizing closed and terminal/non-pending states over pending states.
func (p TaskPlan) ResolvedState() string {
	states := p.allStateValues()
	for _, s := range states {
		if isClosedPlanState(s) {
			return s
		}
	}
	for _, s := range states {
		if isExplicitNonPendingPlanState(s) {
			return s
		}
	}
	for _, s := range states {
		if isStrictPendingPlanState(s) {
			return s
		}
	}
	for _, s := range states {
		if isSoftPendingPlanState(s) {
			return s
		}
	}
	if len(states) > 0 {
		return states[0]
	}
	return ""
}

// IsClosed reports whether the plan was dismissed, cancelled, withdrawn, rejected, or expired.
// Closed evidence across any state/status/phase/nested state or timestamp always takes precedence over pending labels.
func (p TaskPlan) IsClosed() bool {
	if strings.TrimSpace(p.DismissedAt) != "" ||
		strings.TrimSpace(p.WithdrawnAt) != "" ||
		strings.TrimSpace(p.CancelledAt) != "" ||
		strings.TrimSpace(p.RejectedAt) != "" ||
		strings.TrimSpace(p.ExpiredAt) != "" {
		return true
	}
	for _, s := range p.allStateValues() {
		if isClosedPlanState(s) {
			return true
		}
	}
	return false
}

// IsCompleted reports whether the plan has reached a completed/failed terminal state.
func (p TaskPlan) IsCompleted() bool {
	if strings.TrimSpace(p.CompletedAt) != "" {
		return true
	}
	for _, s := range p.allStateValues() {
		if isCompletedPlanState(s) {
			return true
		}
	}
	return false
}

// HasExplicitNoStart reports whether the plan explicitly declares false on a start-approval boolean flag
// (excluding JSON null/unset, which decode as nil).
func (p TaskPlan) HasExplicitNoStart() bool {
	for _, flag := range []*bool{p.NeedsStart, p.AwaitingStart, p.WaitingForStart, p.RequiresApproval, p.Pending, p.CanStart} {
		if flag != nil {
			return !*flag
		}
	}
	return false
}

func taskMapAlreadyStartedOrClosed(t map[string]any) bool {
	if t == nil {
		return false
	}
	for _, sk := range []string{"state", "status", "phase"} {
		if s, ok := t[sk].(string); ok {
			if isExplicitNonPendingPlanState(normalizePlanState(s)) {
				return true
			}
		}
	}
	for _, idk := range []string{
		"todo_id", "todoId",
		"started_at", "startedAt",
		"completed_at", "completedAt",
		"dismissed_at", "dismissedAt",
		"withdrawn_at", "withdrawnAt",
		"cancelled_at", "cancelledAt", "canceled_at", "canceledAt",
	} {
		if s, ok := t[idk].(string); ok && strings.TrimSpace(s) != "" {
			return true
		}
	}
	return false
}

func taskMapWaitingForStart(t map[string]any) bool {
	if t == nil || taskMapAlreadyStartedOrClosed(t) {
		return false
	}
	for _, bk := range []string{"needs_start", "needsStart", "awaiting_start", "awaitingStart", "waiting_for_start", "waitingForStart", "requires_approval", "requiresApproval", "pending", "can_start", "canStart"} {
		if b, ok := t[bk].(bool); ok {
			return b
		}
	}
	for _, sk := range []string{"state", "status", "phase"} {
		if s, ok := t[sk].(string); ok {
			if isStrictPendingPlanState(normalizePlanState(s)) {
				return true
			}
		}
	}
	return false
}

// HasStartedOrTerminalEvidence reports whether the plan carries any terminal/closed state
// or evidence that execution has already started (started_at, nested evidence, or any running/completed/dispatched subtask).
func (p TaskPlan) HasStartedOrTerminalEvidence() bool {
	if p.IsClosed() || p.IsCompleted() || p.NestedHasStarted || strings.TrimSpace(p.StartedAt) != "" {
		return true
	}
	for _, s := range p.allStateValues() {
		if isExplicitNonPendingPlanState(s) {
			return true
		}
	}
	for _, t := range p.Tasks {
		if taskMapAlreadyStartedOrClosed(t) {
			return true
		}
	}
	return false
}

// NeedsStartApproval reports whether the plan is waiting for the owner to approve/start it.
// Terminal states and started evidence always take absolute precedence over pending flags/states.
func (p TaskPlan) NeedsStartApproval() bool {
	if p.ResolvedID() == "" {
		return false
	}
	if p.HasStartedOrTerminalEvidence() {
		return false
	}
	for _, flag := range []*bool{p.NeedsStart, p.AwaitingStart, p.WaitingForStart, p.RequiresApproval, p.Pending, p.CanStart} {
		if flag != nil {
			return *flag
		}
	}
	st := p.ResolvedState()
	if isStrictPendingPlanState(st) || isSoftPendingPlanState(st) {
		return true
	}
	for _, t := range p.Tasks {
		if taskMapWaitingForStart(t) {
			return true
		}
	}
	return false
}

// HasUnrecognizedState reports whether a plan could not be classified as either
// waiting-for-Start, explicit no-start, or a known started/terminal state (even when tasks is empty).
func (p TaskPlan) HasUnrecognizedState() bool {
	if p.NeedsStartApproval() || p.HasStartedOrTerminalEvidence() {
		return false
	}
	for _, flag := range []*bool{p.NeedsStart, p.AwaitingStart, p.WaitingForStart, p.RequiresApproval, p.Pending, p.CanStart} {
		if flag != nil && !*flag {
			return false
		}
	}
	if p.ResolvedID() == "" {
		return len(p.Tasks) > 0 || len(p.KnownKeys) > 0
	}
	st := p.ResolvedState()
	if st == "" {
		return true
	}
	return !isExplicitNonPendingPlanState(st) && !isStrictPendingPlanState(st) && !isSoftPendingPlanState(st)
}
