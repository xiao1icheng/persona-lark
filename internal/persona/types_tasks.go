// Author: xiaolicheng
package persona

import (
	"fmt"
	"strings"
)

// TaskNeeds describes why a Persona background task is waiting on the owner (phase == "needs_you").
type TaskNeeds struct {
	AskID         string `json:"ask_id,omitempty"`
	Round         int    `json:"round,omitempty"`
	InteractionID string `json:"interaction_id,omitempty"`
	Kind          string `json:"kind"`
	Since         string `json:"since"`
}

// TaskWorking describes live execution metadata on a working Persona task.
type TaskWorking struct {
	Reason string `json:"reason,omitempty"` // running | reviewing | ...
	Since  string `json:"since,omitempty"`
}

// TaskWait describes why a Persona task is waiting on an external party, upstream dependency, or admission queue.
type TaskWait struct {
	Kind   string `json:"kind,omitempty"` // external | dependency | admission | queued | ...
	Reason string `json:"reason,omitempty"`
	WakeAt string `json:"wake_at,omitempty"`
	Until  string `json:"until,omitempty"`
}

// TaskIdle describes why an open Persona task is idle or queued (e.g. admission/placement queue or failed_start).
type TaskIdle struct {
	Reason string `json:"reason,omitempty"`
	Detail string `json:"detail,omitempty"`
	Since  string `json:"since,omitempty"`
}

// TaskPipelineSeat captures one verification seat inside a parallel review stage.
type TaskPipelineSeat struct {
	Role  string `json:"role,omitempty"`
	State string `json:"state,omitempty"`
}

// TaskPipelineStage describes one stage inside a Persona role_pipeline.
type TaskPipelineStage struct {
	ID          string             `json:"id,omitempty"`
	Kind        string             `json:"kind,omitempty"`
	Role        string             `json:"role,omitempty"`
	Runtime     string             `json:"runtime,omitempty"`
	Current     bool               `json:"current,omitempty"`
	Done        bool               `json:"done,omitempty"`
	SentBack    bool               `json:"sent_back,omitempty"`
	VerifySeats []TaskPipelineSeat `json:"verify_seats,omitempty"`
}

// TaskRolePipeline captures multi-stage role pipeline progress on a Persona task.
type TaskRolePipeline struct {
	State           string              `json:"state,omitempty"`
	EffectiveState  string              `json:"effective_state,omitempty"`
	Revision        int                 `json:"revision,omitempty"`
	Current         int                 `json:"current,omitempty"`
	Total           int                 `json:"total,omitempty"`
	ReworkRounds    int                 `json:"rework_rounds,omitempty"`
	MaxReworkRounds int                 `json:"max_rework_rounds,omitempty"`
	Stages          []TaskPipelineStage `json:"stages,omitempty"`
	UpdatedAt       string              `json:"updated_at,omitempty"`
}

// TaskSummary summarizes one task from GET /api/v1/tasks.
type TaskSummary struct {
	Duplicate bool `json:"-"` // duplicate rows are safe to list but unsafe to approve
	TaskAskSources
	ID             string            `json:"id"`
	Manager        string            `json:"manager,omitempty"`
	Title          string            `json:"title"`
	Phase          string            `json:"phase"`
	ExecutionState string            `json:"execution_state,omitempty"`
	CreatedAt      string            `json:"created_at,omitempty"`
	UpdatedAt      string            `json:"updated_at,omitempty"`
	DoneAt         string            `json:"done_at,omitempty"`
	CancelledAt    string            `json:"cancelled_at,omitempty"`
	Project        string            `json:"project,omitempty"`
	Priority       string            `json:"priority,omitempty"`
	AskPending     bool              `json:"ask_pending,omitempty"`
	Needs          *TaskNeeds        `json:"needs,omitempty"`
	Working        *TaskWorking      `json:"working,omitempty"`
	Wait           *TaskWait         `json:"wait,omitempty"`
	Idle           *TaskIdle         `json:"idle,omitempty"`
	StartError     string            `json:"start_error,omitempty"`
	QueueReason    string            `json:"queue_reason,omitempty"`
	RolePipeline   *TaskRolePipeline `json:"role_pipeline,omitempty"`
	Supervisor     string            `json:"supervisor,omitempty"`
	Conversation   string            `json:"conversation,omitempty"`
	Supervision    *TaskSupervision  `json:"supervision,omitempty"`
	Agents         []TaskAgentRef    `json:"agents,omitempty"`
}

// isNonZeroTimestamp reports whether an RFC3339 timestamp field carries a real non-zero time.
func isNonZeroTimestamp(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "0001-01-01") {
		return false
	}
	return true
}

// IsDecisionPhase accepts only explicit owner-decision phases.
func IsDecisionPhase(phase string) bool {
	switch strings.ToLower(strings.TrimSpace(phase)) {
	case "needs_you", "needs_user":
		return true
	}
	return false
}

func (t TaskSummary) IsCancelled() bool {
	phase := strings.ToLower(strings.TrimSpace(t.Phase))
	return isNonZeroTimestamp(t.CancelledAt) || phase == "cancelled" || phase == "canceled"
}

// IsTerminal reports whether the Persona task has finished or been closed.
func (t TaskSummary) IsTerminal() bool {
	if isNonZeroTimestamp(t.DoneAt) || t.IsCancelled() {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(t.Phase)) {
	case "done", "completed", "archived", "dismissed", "closed":
		return true
	default:
		return false
	}
}

// NeedsOwnerApproval reports whether this live Persona task is explicitly waiting on an owner decision
// (as opposed to waiting on an external colleague or upstream dependency).
func (t TaskSummary) NeedsOwnerApproval() bool {
	if t.IsTerminal() {
		return false
	}
	if IsDecisionPhase(t.Phase) {
		return true
	}
	if t.AskPending {
		return true
	}
	if t.Needs != nil && strings.TrimSpace(t.Needs.Kind) != "" {
		return true
	}
	if t.RolePipeline != nil {
		eff := strings.ToLower(strings.TrimSpace(t.RolePipeline.EffectiveState))
		if eff == "" {
			eff = strings.ToLower(strings.TrimSpace(t.RolePipeline.State))
		}
		if eff == "needs_user" || eff == "needs_you" {
			return true
		}
	}
	return false
}

// IsRunning reports whether this Persona task is actively executing in the background.
func (t TaskSummary) IsRunning() bool {
	if t.IsTerminal() || t.NeedsOwnerApproval() {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(t.Phase)) {
	case "working", "running", "preparing", "reviewing", "in_progress", "executing", "rework":
		return true
	default:
		return false
	}
}

// IsQueued reports whether this Persona task has been dispatched but is waiting in Persona's
// admission/placement queue (or blocked from starting by machine resources like Swap/memory).
func (t TaskSummary) IsQueued() bool {
	if t.IsTerminal() || t.NeedsOwnerApproval() || t.IsRunning() {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(t.Phase)) {
	case "queued", "pending", "starting", "admitting", "placement", "waiting_slot", "start_failed", "failed_start":
		return true
	}
	switch strings.ToLower(strings.TrimSpace(t.ExecutionState)) {
	case "queued", "starting", "start_failed":
		return true
	}
	if t.Idle != nil {
		r := strings.ToLower(strings.TrimSpace(t.Idle.Reason))
		switch r {
		case "queued", "admission", "placement", "starting", "failed_start", "start_failed", "waiting_slot", "capacity", "swap", "memory":
			return true
		}
		if strings.Contains(r, "admission") || strings.Contains(r, "placement") || strings.Contains(r, "queued") || strings.Contains(r, "failed_start") || strings.Contains(r, "start_fail") {
			return true
		}
	}
	if t.Wait != nil {
		k := strings.ToLower(strings.TrimSpace(t.Wait.Kind))
		switch k {
		case "queued", "queue", "admission", "placement", "resource", "slot", "capacity", "swap", "memory", "failed_start", "start_failed":
			return true
		}
		if strings.Contains(k, "admission") || strings.Contains(k, "placement") || strings.Contains(k, "queued") || strings.Contains(k, "failed_start") || strings.Contains(k, "start_fail") {
			return true
		}
	}
	return strings.TrimSpace(t.QueueReason) != "" || strings.TrimSpace(t.StartError) != ""
}

// IsExternalWait reports whether this Persona task is parked waiting on an external party or dependency
// (as opposed to waiting on the owner's own approval or Persona resource admission queue).
func (t TaskSummary) IsExternalWait() bool {
	if t.IsTerminal() || t.NeedsOwnerApproval() || t.IsRunning() || t.IsQueued() {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(t.Phase), "waiting") {
		return true
	}
	return t.Wait != nil && (strings.TrimSpace(t.Wait.Kind) != "" || strings.TrimSpace(t.Wait.Reason) != "")
}

// CurrentStage returns the currently active role_pipeline stage when available.
func (t TaskSummary) CurrentStage() *TaskPipelineStage {
	if t.RolePipeline == nil || len(t.RolePipeline.Stages) == 0 {
		return nil
	}
	for i := range t.RolePipeline.Stages {
		if t.RolePipeline.Stages[i].Current {
			return &t.RolePipeline.Stages[i]
		}
	}
	idx := t.RolePipeline.Current
	if idx >= 0 && idx < len(t.RolePipeline.Stages) {
		return &t.RolePipeline.Stages[idx]
	}
	return nil
}

// CurrentRoleSummary returns a concise human-readable role/runtime label for kanban rows.
func (t TaskSummary) CurrentRoleSummary() string {
	st := t.CurrentStage()
	if st == nil {
		return "Persona 后台"
	}
	var activeSeats []string
	for _, seat := range st.VerifySeats {
		if strings.EqualFold(strings.TrimSpace(seat.State), "running") && strings.TrimSpace(seat.Role) != "" {
			activeSeats = append(activeSeats, strings.TrimSpace(seat.Role))
		}
	}
	if len(activeSeats) > 0 {
		return strings.Join(activeSeats, "/")
	}
	role := strings.TrimSpace(st.Role)
	rt := strings.TrimSpace(st.Runtime)
	switch {
	case role != "" && rt != "":
		return fmt.Sprintf("%s (%s)", role, rt)
	case role != "":
		return role
	case rt != "":
		return rt
	default:
		return "Persona 后台"
	}
}

// ProgressSummary returns a single-line human-readable progress text for the queue board.
func (t TaskSummary) ProgressSummary() string {
	if t.NeedsOwnerApproval() {
		if t.Needs != nil && strings.TrimSpace(t.Needs.Kind) != "" {
			return "等待拍板（" + strings.TrimSpace(t.Needs.Kind) + "）"
		}
		return "等待拍板确认"
	}
	if t.IsQueued() {
		for _, reason := range []string{
			strings.TrimSpace(t.QueueReason),
			strings.TrimSpace(t.StartError),
		} {
			if reason != "" {
				return "Persona 准入排队：" + reason
			}
		}
		if t.Idle != nil {
			if d := strings.TrimSpace(t.Idle.Detail); d != "" {
				return "Persona 准入排队：" + d
			}
			if r := strings.TrimSpace(t.Idle.Reason); r != "" {
				return "Persona 准入排队（" + r + "）"
			}
		}
		if t.Wait != nil && strings.TrimSpace(t.Wait.Reason) != "" {
			return "Persona 准入排队：" + strings.TrimSpace(t.Wait.Reason)
		}
		return "Persona 准入排队等待启动"
	}
	if rp := t.RolePipeline; rp != nil && rp.Total > 0 {
		cur := rp.Current + 1
		if cur < 1 {
			cur = 1
		}
		if cur > rp.Total {
			cur = rp.Total
		}
		eff := strings.ToLower(strings.TrimSpace(rp.EffectiveState))
		if eff == "" {
			eff = strings.ToLower(strings.TrimSpace(rp.State))
		}
		prefix := fmt.Sprintf("阶段 %d/%d", cur, rp.Total)
		if eff == "rework" && rp.ReworkRounds > 0 {
			if rp.MaxReworkRounds > 0 {
				prefix = fmt.Sprintf("返工第 %d/%d 轮 · %s", rp.ReworkRounds, rp.MaxReworkRounds, prefix)
			} else {
				prefix = fmt.Sprintf("返工第 %d 轮 · %s", rp.ReworkRounds, prefix)
			}
		}
		roleStr := t.CurrentRoleSummary()
		if roleStr != "" && roleStr != "Persona 后台" {
			return prefix + " · " + roleStr
		}
		return prefix + " · 执行中"
	}
	if t.Working != nil {
		switch strings.ToLower(strings.TrimSpace(t.Working.Reason)) {
		case "reviewing":
			return "Persona 后台复核评审中"
		case "running", "":
			return "Persona 后台执行中"
		default:
			return "Persona 后台：" + strings.TrimSpace(t.Working.Reason)
		}
	}
	return "Persona 后台执行中"
}

// PipelineDetailMarkdown renders a concise stage breakdown for the task detail view.
func (t TaskSummary) PipelineDetailMarkdown() string {
	if t.RolePipeline == nil || len(t.RolePipeline.Stages) == 0 {
		return ""
	}
	rp := t.RolePipeline
	lines := make([]string, 0, len(rp.Stages)+2)
	eff := strings.TrimSpace(rp.EffectiveState)
	if eff == "" {
		eff = strings.TrimSpace(rp.State)
	}
	header := fmt.Sprintf("流水线状态：`%s`（共 %d 阶段", eff, rp.Total)
	if rp.ReworkRounds > 0 {
		header += fmt.Sprintf("，已返工 %d/%d 轮", rp.ReworkRounds, rp.MaxReworkRounds)
	}
	header += "）"
	lines = append(lines, header)
	for i, st := range rp.Stages {
		icon := "⏳"
		switch {
		case st.Current:
			icon = "🔄"
		case st.Done:
			icon = "✅"
		case st.SentBack:
			icon = "↩️"
		}
		label := strings.TrimSpace(st.ID)
		if label == "" {
			label = fmt.Sprintf("stage-%d", i+1)
		}
		rolePart := strings.TrimSpace(st.Role)
		if rt := strings.TrimSpace(st.Runtime); rt != "" {
			if rolePart != "" {
				rolePart += " / " + rt
			} else {
				rolePart = rt
			}
		}
		seatNotes := []string{}
		for _, seat := range st.VerifySeats {
			if strings.TrimSpace(seat.Role) != "" {
				seatNotes = append(seatNotes, fmt.Sprintf("%s:%s", seat.Role, seat.State))
			}
		}
		line := fmt.Sprintf("- %s **%d. %s**", icon, i+1, label)
		if rolePart != "" {
			line += "（" + rolePart + "）"
		}
		if len(seatNotes) > 0 {
			line += " · " + strings.Join(seatNotes, "，")
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func appendUniqueNonEmpty(dst []string, vals ...string) []string {
	for _, raw := range vals {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		dup := false
		for _, ex := range dst {
			if ex == s {
				dup = true
				break
			}
		}
		if !dup {
			dst = append(dst, s)
		}
	}
	return dst
}

// ExplicitSupervisor returns ONLY an explicit supervisor session ID from the task summary
// (never falling back to origin conversation, so writeback replies cannot be misrouted).
func (t TaskSummary) ExplicitSupervisor() string {
	if t.Supervision != nil {
		if s := strings.TrimSpace(t.Supervision.Supervisor); s != "" {
			return s
		}
	}
	return strings.TrimSpace(t.Supervisor)
}

// PlanDiscoveryConversations returns read-only candidate conversation IDs from the task summary
// (including both explicit supervisor and origin conversation for plan discovery).
func (t TaskSummary) PlanDiscoveryConversations() []string {
	var out []string
	if t.Supervision != nil {
		out = appendUniqueNonEmpty(out, t.Supervision.Supervisor)
	}
	out = appendUniqueNonEmpty(out, t.Supervisor, t.Conversation)
	return out
}

// TaskReviewOption describes one owner decision choice inside a supervisor needs_user review.
type TaskReviewOption struct {
	Value         string    `json:"value,omitempty"`
	Label         string    `json:"label"`
	LeadsTo       string    `json:"leads_to,omitempty"`
	GrantsExecute GrantFlag `json:"grants_execute,omitempty"`
}

// TaskReview captures one supervisor review record from GET /api/v1/tasks/{id}.
type TaskReview struct {
	ExpiresAt      string             `json:"expires_at,omitempty"`
	Question       string             `json:"question,omitempty"`
	GrantsExecute  GrantFlag          `json:"grants_execute,omitempty"`
	At             string             `json:"at,omitempty"`
	Headline       string             `json:"headline,omitempty"`
	Reason         string             `json:"reason,omitempty"`
	EvidenceDetail string             `json:"evidence_detail,omitempty"`
	CostOfWaiting  string             `json:"cost_of_waiting,omitempty"`
	Recommend      string             `json:"recommend,omitempty"`
	Verdict        string             `json:"verdict,omitempty"`
	WhyOwner       string             `json:"why_owner,omitempty"`
	Options        []TaskReviewOption `json:"options,omitempty"`
}

// TaskSupervision carries supervisor session metadata and review entries for a task.
type TaskSupervision struct {
	TaskAskSources
	Supervisor string       `json:"supervisor,omitempty"`
	MachineID  string       `json:"machine_id,omitempty"`
	Machine    string       `json:"machine,omitempty"`
	State      string       `json:"state,omitempty"`
	Reviews    []TaskReview `json:"reviews,omitempty"`
}

// TaskBrief holds origin conversation metadata from GET /api/v1/tasks/{id}.
type TaskBrief struct {
	Conversation string `json:"conversation,omitempty"`
}

// TaskAgentRef identifies one worker session linked to a Persona task.
type TaskAgentRef struct {
	MachineID string `json:"machine_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

// TaskReviewMeta carries top-level review supervisor routing metadata on GET /api/v1/tasks/{id}.
type TaskReviewMeta struct {
	Supervisor string `json:"supervisor,omitempty"`
	MachineID  string `json:"machine_id,omitempty"`
	Machine    string `json:"machine,omitempty"`
}

// TaskDetail represents the detailed response from GET /api/v1/tasks/{id}.
type TaskDetail struct {
	TaskAskSources
	Supervision *TaskSupervision `json:"supervision,omitempty"`
	Task        struct {
		TaskAskSources
		Supervisor  string           `json:"supervisor,omitempty"`
		DoneAt      string           `json:"done_at,omitempty"`
		CancelledAt string           `json:"cancelled_at,omitempty"`
		ID          string           `json:"id"`
		Title       string           `json:"title"`
		Phase       string           `json:"phase"`
		UpdatedAt   string           `json:"updated_at,omitempty"`
		AskPending  bool             `json:"ask_pending,omitempty"`
		Needs       *TaskNeeds       `json:"needs,omitempty"`
		Brief       *TaskBrief       `json:"brief,omitempty"`
		Supervision *TaskSupervision `json:"supervision,omitempty"`
		Agents      []TaskAgentRef   `json:"agents,omitempty"`
	} `json:"task"`
	Review *TaskReviewMeta `json:"review,omitempty"`
}

// ExplicitSupervisorTarget returns ONLY an explicit supervisor session ID (from supervision.supervisor or
// review.supervisor) and its matching machine ID (never brief.conversation and never an unrelated worker's machine ID).
func (d *TaskDetail) ExplicitSupervisorTarget() (sessionID, machineID string) {
	if d == nil {
		return "", ""
	}
	if d.Task.Supervision != nil {
		if s := strings.TrimSpace(d.Task.Supervision.Supervisor); s != "" {
			sessionID = s
			if m := strings.TrimSpace(d.Task.Supervision.MachineID); m != "" {
				machineID = m
			} else if m := strings.TrimSpace(d.Task.Supervision.Machine); m != "" {
				machineID = m
			}
		}
	}
	if sessionID == "" && d.Review != nil {
		if s := strings.TrimSpace(d.Review.Supervisor); s != "" {
			sessionID = s
			if m := strings.TrimSpace(d.Review.MachineID); m != "" {
				machineID = m
			} else if m := strings.TrimSpace(d.Review.Machine); m != "" {
				machineID = m
			}
		}
	}
	if sessionID != "" && machineID == "" {
		// Only match an agent entry whose session_id equals the supervisor session_id itself.
		for _, ag := range d.Task.Agents {
			if strings.TrimSpace(ag.SessionID) == sessionID && strings.TrimSpace(ag.MachineID) != "" {
				machineID = strings.TrimSpace(ag.MachineID)
				break
			}
		}
	}
	return sessionID, machineID
}

// PlanDiscoveryConversations returns read-only candidate conversation IDs from a task detail
// (explicit supervisor first, followed by brief.conversation for plan discovery only).
func (d *TaskDetail) PlanDiscoveryConversations() []string {
	if d == nil {
		return nil
	}
	var out []string
	if d.Task.Supervision != nil {
		out = appendUniqueNonEmpty(out, d.Task.Supervision.Supervisor)
	}
	if d.Review != nil {
		out = appendUniqueNonEmpty(out, d.Review.Supervisor)
	}
	if d.Task.Brief != nil {
		out = appendUniqueNonEmpty(out, d.Task.Brief.Conversation)
	}
	return out
}
