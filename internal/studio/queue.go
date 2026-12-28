// Author: xiaolicheng
package studio

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

// queueTaskView extends store.TaskRecord with optional live Persona task metadata while preserving
// full wire compatibility with existing /api/queue consumers.
type queueTaskView struct {
	store.TaskRecord
	ReadOnlyQueue bool   `json:"read_only_queue,omitempty"`
	ExternalURL   string `json:"external_url,omitempty"`
	PersonaPhase  string `json:"persona_phase,omitempty"`
}

func parsePersonaTaskTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return ts
	}
	if ts, err := time.Parse(time.RFC3339, s); err == nil {
		return ts
	}
	return time.Time{}
}

func mapPersonaPriority(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "p0", "high", "urgent":
		return "P0"
	case "p2", "low":
		return "P2"
	default:
		return "P1"
	}
}

func wrapLocalQueueTasks(items []store.TaskRecord) []queueTaskView {
	out := make([]queueTaskView, 0, len(items))
	for _, it := range items {
		out = append(out, queueTaskView{TaskRecord: it})
	}
	return out
}

func personaTaskToQueueView(pt persona.TaskSummary, status, hubURL string) queueTaskView {
	cwd := strings.TrimSpace(pt.Project)
	if cwd == "" {
		cwd = "Persona 后台"
	}
	updatedAt := parsePersonaTaskTime(pt.UpdatedAt)
	if updatedAt.IsZero() && pt.RolePipeline != nil {
		updatedAt = parsePersonaTaskTime(pt.RolePipeline.UpdatedAt)
	}
	createdAt := parsePersonaTaskTime(pt.CreatedAt)
	if createdAt.IsZero() {
		createdAt = updatedAt
	}
	extURL := ""
	if base := strings.TrimRight(strings.TrimSpace(hubURL), "/"); base != "" && strings.TrimSpace(pt.ID) != "" {
		extURL = base + "/todos/" + url.PathEscape(strings.TrimSpace(pt.ID))
	}
	return queueTaskView{
		TaskRecord: store.TaskRecord{
			TaskID:      strings.TrimSpace(pt.ID),
			Title:       redact.Text(clipTextRunes(strings.TrimSpace(pt.Title), 80)),
			CWD:         redact.Text(cwd),
			Role:        redact.Text(pt.CurrentRoleSummary()),
			Priority:    mapPersonaPriority(pt.Priority),
			Source:      "persona",
			Status:      status,
			CurrentStep: redact.Text(pt.ProgressSummary()),
			LastSummary: redact.Text(pt.PipelineDetailMarkdown()),
			EngineUsed:  "persona",
			CreatedAt:   createdAt,
			UpdatedAt:   updatedAt,
		},
		ReadOnlyQueue: true,
		ExternalURL:   extURL,
		PersonaPhase:  strings.TrimSpace(pt.Phase),
	}
}

const (
	personaQueueFetchTimeout = 5 * time.Second
	personaQueueCacheTTL     = 60 * time.Second
)

type personaLiveSnapshot struct {
	HubURL         string
	Online         bool
	Stale          bool
	ErrorSummary   string
	SyncedAt       time.Time
	Tasks          []persona.TaskSummary
	Sessions       []persona.SessionSummary
	Interactions   []persona.Interaction
	Plans          []persona.TaskPlan
	TasksOK        bool
	SessionsOK     bool
	InteractionsOK bool
	PlansOK        bool
}

type personaLiveCache struct {
	snap     personaLiveSnapshot
	cachedAt time.Time
}

type mergedPersonaQueue struct {
	queued                []queueTaskView
	running               []queueTaskView
	waiting               []queueTaskView
	personaQueued         int
	personaQueuedTasks    int
	personaRunning        int
	personaWaiting        int
	personaDeferred       int
	personaRunningTasks   int
	personaActiveSessions int
	personaWaitingTasks   int
	personaInteractions   int
	personaPlans          int
}

func personaSessionExternalURL(hubURL, machineID, sessionID string) string {
	base := strings.TrimRight(strings.TrimSpace(hubURL), "/")
	if base == "" {
		return ""
	}
	mid := strings.TrimSpace(machineID)
	sid := strings.TrimSpace(sessionID)
	if mid != "" && sid != "" {
		return base + "/s/" + url.PathEscape(mid) + "/" + url.PathEscape(sid)
	}
	return base
}

func personaInteractionToQueueView(ix persona.Interaction, hubURL string) queueTaskView {
	cwd := strings.TrimSpace(ix.CWD)
	if cwd == "" {
		cwd = "Persona 会话"
	}
	role := strings.TrimSpace(ix.AgentLabel)
	if role == "" {
		role = strings.TrimSpace(ix.Agent)
	}
	if role == "" {
		role = "Persona 确认"
	}
	createdAt := parsePersonaTaskTime(ix.CreatedAt)
	summaryParts := []string{}
	if s := strings.TrimSpace(ix.Summary); s != "" {
		summaryParts = append(summaryParts, s)
	}
	if r := strings.TrimSpace(ix.Reason); r != "" && r != strings.TrimSpace(ix.Summary) {
		summaryParts = append(summaryParts, r)
	}
	if ix.Dialog != nil && strings.TrimSpace(ix.Dialog.Question) != "" {
		summaryParts = append(summaryParts, strings.TrimSpace(ix.Dialog.Question))
	}
	return queueTaskView{
		TaskRecord: store.TaskRecord{
			TaskID:           "ix:" + strings.TrimSpace(ix.ID),
			Title:            redact.Text(clipTextRunes(ix.DisplayTitle(), 80)),
			CWD:              redact.Text(cwd),
			Role:             redact.Text(role),
			Priority:         "P0",
			Source:           "persona_interaction",
			Status:           "waiting",
			CurrentStep:      "等待拍板 · " + ix.KindLabel(),
			LastSummary:      redact.Text(clipTextRunes(strings.Join(summaryParts, "\n"), 300)),
			EngineUsed:       "persona",
			PersonaMachineID: strings.TrimSpace(ix.MachineID),
			PersonaSessionID: strings.TrimSpace(ix.SessionID),
			CreatedAt:        createdAt,
			UpdatedAt:        createdAt,
		},
		ReadOnlyQueue: true,
		ExternalURL:   personaSessionExternalURL(hubURL, ix.MachineID, ix.SessionID),
		PersonaPhase:  "interaction:" + strings.ToLower(strings.TrimSpace(ix.Kind)),
	}
}

func personaPlanToQueueView(pl persona.TaskPlan, hubURL string) queueTaskView {
	title := strings.TrimSpace(pl.Title)
	if title == "" {
		title = "待批准启动的任务计划"
	}
	stepCount := len(pl.Tasks)
	stepText := "待批准启动"
	if stepCount > 0 {
		stepText = fmt.Sprintf("待批准启动（共 %d 步）", stepCount)
	}
	updatedAt := parsePersonaTaskTime(pl.UpdatedAt)
	extURL := strings.TrimRight(strings.TrimSpace(hubURL), "/")
	return queueTaskView{
		TaskRecord: store.TaskRecord{
			TaskID:           "plan:" + pl.ResolvedID(),
			Title:            redact.Text(clipTextRunes(title, 80)),
			CWD:              "Persona 计划",
			Role:             "Persona 计划",
			Priority:         "P0",
			Source:           "persona_plan",
			Status:           "waiting",
			CurrentStep:      stepText,
			EngineUsed:       "persona",
			PersonaSessionID: pl.ResolvedConversationID(),
			CreatedAt:        updatedAt,
			UpdatedAt:        updatedAt,
		},
		ReadOnlyQueue: true,
		ExternalURL:   extURL,
		PersonaPhase:  "plan_pending",
	}
}

func personaSessionToQueueView(sess persona.SessionSummary, hubURL string) queueTaskView {
	title := strings.TrimSpace(sess.Title)
	if title == "" {
		title = "Persona 活跃会话"
	}
	role := strings.TrimSpace(sess.Launcher)
	if role == "" {
		role = "Persona 会话"
	}
	step := strings.TrimSpace(sess.ResolvedActivity())
	if step == "" {
		step = "Persona 活跃会话执行中"
	}
	updatedAt := parsePersonaTaskTime(sess.UpdatedAt)
	return queueTaskView{
		TaskRecord: store.TaskRecord{
			TaskID:           "sess:" + strings.TrimSpace(sess.ResolvedID()),
			Title:            redact.Text(clipTextRunes(title, 80)),
			CWD:              "Persona 会话",
			Role:             redact.Text(role),
			Priority:         "P1",
			Source:           "persona_session",
			Status:           "running",
			CurrentStep:      redact.Text(clipTextRunes(step, 120)),
			EngineUsed:       "persona",
			PersonaMachineID: strings.TrimSpace(sess.ResolvedMachine()),
			PersonaSessionID: strings.TrimSpace(sess.ResolvedID()),
			CreatedAt:        updatedAt,
			UpdatedAt:        updatedAt,
		},
		ReadOnlyQueue: true,
		ExternalURL:   personaSessionExternalURL(hubURL, sess.ResolvedMachine(), sess.ResolvedID()),
		PersonaPhase:  "session_working",
	}
}

func (s *Server) getSharedPersonaClient(cfg *config.Config) (*persona.Client, string, error) {
	hubURL, _ := persona.ResolveHubURL(cfg.PersonaHome, cfg.PersonaURL)
	tok, err := persona.ResolveHubToken(cfg.PersonaHome)
	if err != nil {
		return nil, hubURL, err
	}
	s.personaClientMu.Lock()
	defer s.personaClientMu.Unlock()
	if s.personaClient != nil && s.personaClientURL == hubURL && s.personaClientTok == tok {
		return s.personaClient, hubURL, nil
	}
	pc, err := persona.NewClient(hubURL, tok)
	if err != nil {
		return nil, hubURL, err
	}
	s.personaClient = pc
	s.personaClientURL = hubURL
	s.personaClientTok = tok
	return pc, hubURL, nil
}

func classifyShortErrLabel(err error) string {
	kind, code := persona.ClassifyError(err)
	switch kind {
	case persona.ErrKindTimeout:
		return "超时"
	case persona.ErrKindAuth:
		return "鉴权失败"
	case persona.ErrKindNetwork:
		return "连接失败"
	case persona.ErrKindHTTP4xx, persona.ErrKindHTTP5xx:
		if code > 0 {
			return fmt.Sprintf("HTTP %d", code)
		}
		return "接口错误"
	default:
		return "拉取失败"
	}
}

func (s *Server) cachedPersonaLiveFallback(hubURL, errSummary string) personaLiveSnapshot {
	s.personaQueueCacheMu.Lock()
	cached := s.personaQueueCache
	s.personaQueueCacheMu.Unlock()
	if cached != nil && time.Since(cached.cachedAt) <= personaQueueCacheTTL {
		out := cached.snap
		if out.HubURL == "" {
			out.HubURL = hubURL
		}
		out.Online = false
		out.Stale = true
		ageSec := int(time.Since(cached.cachedAt).Seconds())
		if ageSec < 1 {
			ageSec = 1
		}
		out.ErrorSummary = fmt.Sprintf("%s，当前展示 %d 秒前缓存", errSummary, ageSec)
		return out
	}
	return personaLiveSnapshot{
		HubURL:       hubURL,
		Online:       false,
		Stale:        false,
		ErrorSummary: errSummary,
	}
}

func (s *Server) fetchPersonaLiveSnapshot(ctx context.Context) personaLiveSnapshot {
	if s.fetchPersonaLive != nil {
		return s.fetchPersonaLive(ctx)
	}
	if s.listPersonaTasks != nil {
		tasks, hubURL, online := s.listPersonaTasks(ctx)
		snap := personaLiveSnapshot{
			HubURL:   hubURL,
			Online:   online,
			Tasks:    tasks,
			TasksOK:  online,
			SyncedAt: time.Now().UTC(),
		}
		if !online {
			snap.ErrorSummary = "Persona 后台暂不可达"
		}
		return snap
	}
	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()
	pc, hubURL, err := s.getSharedPersonaClient(&cfg)
	if err != nil {
		return s.cachedPersonaLiveFallback(hubURL, "未连接到本机 Persona Hub")
	}
	return s.fetchPersonaLiveSnapshotWithClient(ctx, pc, hubURL)
}

func (s *Server) fetchPersonaLiveSnapshotWithClient(ctx context.Context, pc *persona.Client, hubURL string) personaLiveSnapshot {
	if s.fetchPersonaLive != nil {
		return s.fetchPersonaLive(ctx)
	}
	if s.listPersonaTasks != nil {
		tasks, urlOut, online := s.listPersonaTasks(ctx)
		if urlOut == "" {
			urlOut = hubURL
		}
		snap := personaLiveSnapshot{
			HubURL:   urlOut,
			Online:   online,
			Tasks:    tasks,
			TasksOK:  online,
			SyncedAt: time.Now().UTC(),
		}
		if !online {
			snap.ErrorSummary = "Persona 后台暂不可达"
		}
		return snap
	}
	if pc == nil {
		return s.cachedPersonaLiveFallback(hubURL, "Persona Hub 未连接")
	}

	tctx, cancel := context.WithTimeout(ctx, personaQueueFetchTimeout)
	defer cancel()

	var (
		wg       sync.WaitGroup
		tasks    []persona.TaskSummary
		tasksErr error
		sessions []persona.SessionSummary
		sessErr  error
		ixList   []persona.Interaction
		ixErr    error
		plans    []persona.TaskPlan
		plansErr error
	)
	wg.Add(4)
	go func() {
		defer wg.Done()
		tasks, tasksErr = pc.ListTasks(tctx)
	}()
	go func() {
		defer wg.Done()
		sessions, sessErr = pc.ListSessions(tctx, 100)
	}()
	go func() {
		defer wg.Done()
		ixList, ixErr = pc.ListInteractions(tctx)
	}()
	go func() {
		defer wg.Done()
		plans, plansErr = pc.ListTaskPlans(tctx, "")
	}()
	wg.Wait()

	tasksOK := tasksErr == nil
	sessOK := sessErr == nil
	ixOK := ixErr == nil
	plansOK := plansErr == nil

	var errParts []string
	if tasksErr != nil {
		errParts = append(errParts, "后台任务"+classifyShortErrLabel(tasksErr))
	}
	if sessErr != nil {
		errParts = append(errParts, "活跃会话"+classifyShortErrLabel(sessErr))
	}
	if ixErr != nil {
		errParts = append(errParts, "待确认交互"+classifyShortErrLabel(ixErr))
	}
	if plansErr != nil {
		errParts = append(errParts, "待启动计划"+classifyShortErrLabel(plansErr))
	}

	if !tasksOK && !sessOK && !ixOK && !plansOK {
		reason := "拉取 Persona 实时状态失败"
		if len(errParts) > 0 {
			reason = "拉取 Persona 实时状态失败（" + strings.Join(errParts, "、") + "）"
		}
		return s.cachedPersonaLiveFallback(hubURL, reason)
	}

	now := time.Now().UTC()
	snap := personaLiveSnapshot{
		HubURL:         hubURL,
		Online:         true,
		SyncedAt:       now,
		Tasks:          tasks,
		Sessions:       sessions,
		Interactions:   ixList,
		Plans:          plans,
		TasksOK:        tasksOK,
		SessionsOK:     sessOK,
		InteractionsOK: ixOK,
		PlansOK:        plansOK,
	}
	if len(errParts) > 0 {
		snap.ErrorSummary = "部分 Persona 数据拉取异常（" + strings.Join(errParts, "、") + "）"
	}

	s.personaQueueCacheMu.Lock()
	s.personaQueueCache = &personaLiveCache{snap: snap, cachedAt: now}
	s.personaQueueCacheMu.Unlock()
	return snap
}

func mergePersonaLiveQueue(snap store.QueueSnapshot, live personaLiveSnapshot) mergedPersonaQueue {
	localQueued := wrapLocalQueueTasks(snap.Queued)
	running := wrapLocalQueueTasks(snap.Running)
	waiting := wrapLocalQueueTasks(snap.Waiting)

	seenIDs := make(map[string]bool, len(localQueued)+len(running)+len(waiting)+len(live.Tasks))
	localRunningSess := make(map[string]bool, len(running))
	localWaitingSess := make(map[string]bool, len(waiting))
	for _, q := range localQueued {
		seenIDs[q.TaskID] = true
	}
	for _, r := range running {
		seenIDs[r.TaskID] = true
		if sid := strings.TrimSpace(r.PersonaSessionID); sid != "" {
			localRunningSess[sid] = true
		}
	}
	for _, w := range waiting {
		seenIDs[w.TaskID] = true
		if sid := strings.TrimSpace(w.PersonaSessionID); sid != "" {
			localWaitingSess[sid] = true
		}
	}

	todoRunningSess := map[string]bool{}
	todoWaitingSess := map[string]bool{}
	var personaQueuedViews []queueTaskView
	out := mergedPersonaQueue{}

	// 1. Persona background tasks (/api/v1/tasks)
	for _, pt := range live.Tasks {
		pid := strings.TrimSpace(pt.ID)
		if pid == "" || seenIDs[pid] || pt.IsTerminal() {
			continue
		}
		if pt.NeedsOwnerApproval() {
			waiting = append(waiting, personaTaskToQueueView(pt, "waiting", live.HubURL))
			seenIDs[pid] = true
			out.personaWaiting++
			out.personaWaitingTasks++
			for _, sid := range pt.PlanDiscoveryConversations() {
				todoWaitingSess[sid] = true
			}
			for _, ag := range pt.Agents {
				if sid := strings.TrimSpace(ag.SessionID); sid != "" {
					todoWaitingSess[sid] = true
				}
			}
		} else if pt.IsRunning() {
			running = append(running, personaTaskToQueueView(pt, "running", live.HubURL))
			seenIDs[pid] = true
			out.personaRunning++
			out.personaRunningTasks++
			for _, sid := range pt.PlanDiscoveryConversations() {
				todoRunningSess[sid] = true
			}
			for _, ag := range pt.Agents {
				if sid := strings.TrimSpace(ag.SessionID); sid != "" {
					todoRunningSess[sid] = true
				}
			}
		} else if pt.IsQueued() {
			personaQueuedViews = append(personaQueuedViews, personaTaskToQueueView(pt, "queued", live.HubURL))
			seenIDs[pid] = true
			out.personaQueued++
			out.personaQueuedTasks++
		} else if pt.IsExternalWait() {
			out.personaDeferred++
		}
	}

	// 2. Persona pending interactions (/api/v1/interactions)
	interactionPlanSess := map[string]bool{}
	for _, ix := range live.Interactions {
		id := strings.TrimSpace(ix.ID)
		if id == "" || persona.IsNoiseScreenInteraction(ix) {
			continue
		}
		key := "ix:" + id
		if seenIDs[key] {
			continue
		}
		sid := strings.TrimSpace(ix.SessionID)
		if sid != "" && (localWaitingSess[sid] || todoWaitingSess[sid]) {
			continue
		}
		waiting = append(waiting, personaInteractionToQueueView(ix, live.HubURL))
		seenIDs[key] = true
		out.personaWaiting++
		out.personaInteractions++
		if sid != "" && strings.EqualFold(strings.TrimSpace(ix.Kind), "plan") {
			interactionPlanSess[sid] = true
		}
	}

	// 3. Persona pending task plans (/api/v1/task-plans)
	for _, pl := range live.Plans {
		pid := pl.ResolvedID()
		if pid == "" || !pl.NeedsStartApproval() || pl.IsClosed() || pl.HasStartedOrTerminalEvidence() {
			continue
		}
		key := "plan:" + pid
		if seenIDs[key] {
			continue
		}
		cid := pl.ResolvedConversationID()
		if cid != "" && (localWaitingSess[cid] || todoWaitingSess[cid] || interactionPlanSess[cid]) {
			continue
		}
		waiting = append(waiting, personaPlanToQueueView(pl, live.HubURL))
		seenIDs[key] = true
		out.personaWaiting++
		out.personaPlans++
	}

	// 4. Persona actively working standalone/worker sessions (/api/v1/sessions)
	for _, sess := range live.Sessions {
		sid := strings.TrimSpace(sess.ResolvedID())
		if sid == "" || !sess.IsRunning() {
			continue
		}
		key := "sess:" + sid
		if seenIDs[key] || localRunningSess[sid] || localWaitingSess[sid] || todoRunningSess[sid] || todoWaitingSess[sid] {
			continue
		}
		if tid := sess.ResolvedTodoID(); tid != "" && seenIDs[tid] {
			continue
		}
		running = append(running, personaSessionToQueueView(sess, live.HubURL))
		seenIDs[key] = true
		out.personaRunning++
		out.personaActiveSessions++
	}

	sort.Slice(personaQueuedViews, func(i, j int) bool {
		if !personaQueuedViews[i].UpdatedAt.Equal(personaQueuedViews[j].UpdatedAt) {
			return personaQueuedViews[i].UpdatedAt.After(personaQueuedViews[j].UpdatedAt)
		}
		return personaQueuedViews[i].TaskID < personaQueuedViews[j].TaskID
	})
	queued := append(localQueued, personaQueuedViews...)

	sort.Slice(running, func(i, j int) bool {
		if !running[i].UpdatedAt.Equal(running[j].UpdatedAt) {
			return running[i].UpdatedAt.After(running[j].UpdatedAt)
		}
		return running[i].TaskID < running[j].TaskID
	})
	sort.Slice(waiting, func(i, j int) bool {
		if !waiting[i].UpdatedAt.Equal(waiting[j].UpdatedAt) {
			return waiting[i].UpdatedAt.After(waiting[j].UpdatedAt)
		}
		return waiting[i].TaskID < waiting[j].TaskID
	})

	out.queued = queued
	out.running = running
	out.waiting = waiting
	return out
}

func (s *Server) queueConfigDefaults() (maxConc, maxQueue int, defaultCWD string, workspaces map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	maxConc = s.cfg.MaxConcurrent
	if maxConc < 1 || maxConc > 16 {
		maxConc = 3
	}
	maxQueue = s.cfg.EffectiveQueue().MaxQueueSize
	defaultCWD = s.cfg.DefaultCWD
	workspaces = make(map[string]string, len(s.cfg.Workspaces))
	for k, v := range s.cfg.Workspaces {
		workspaces[k] = v
	}
	return maxConc, maxQueue, defaultCWD, workspaces
}

func (s *Server) queueSerializeSameCWDDefault() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.EffectiveNotifications().SerializeSameCWD
}

func (s *Server) availableQueueRoles() []map[string]any {
	s.mu.Lock()
	roles := s.cfg.EffectiveWorkRoles()
	s.mu.Unlock()
	out := []map[string]any{
		{"id": "main", "label": "main · 主脑编排", "read_only": false, "group": "main"},
	}
	for _, r := range roles {
		if !r.Enabled {
			continue
		}
		lbl := strings.TrimSpace(r.DisplayName)
		if lbl == "" {
			lbl = "@" + r.ID
		} else if !strings.Contains(lbl, "@"+r.ID) {
			lbl = "@" + r.ID + " · " + lbl
		}
		out = append(out, map[string]any{
			"id":        r.ID,
			"label":     lbl,
			"read_only": r.ReadOnly,
			"group":     r.Group,
			"provider":  r.Provider,
		})
	}
	return out
}

func (s *Server) buildQueueResponse(ctx context.Context) map[string]any {
	defConc, defCap, defaultCWD, workspaces := s.queueConfigDefaults()
	defSerialize := s.queueSerializeSameCWDDefault()
	snap := s.store.GetQueueSnapshot(defConc, defCap, 50)
	effectiveSerialize := snap.Control.EffectiveSerializeSameCWD(defSerialize)
	vSer := effectiveSerialize
	snap.Control.SerializeSameCWD = &vSer

	bridgeActiveSlots := len(snap.Running)
	shrinking := bridgeActiveSlots > snap.Control.MaxConcurrent

	live := s.fetchPersonaLiveSnapshot(ctx)
	merged := mergePersonaLiveQueue(snap, live)

	syncedAt := ""
	if !live.SyncedAt.IsZero() {
		syncedAt = live.SyncedAt.UTC().Format(time.RFC3339)
	}

	return map[string]any{
		"ok":                      true,
		"control":                 snap.Control,
		"serialize_same_cwd":      effectiveSerialize,
		"active_slots":            bridgeActiveSlots,
		"bridge_active_slots":     bridgeActiveSlots,
		"persona_queued":          merged.personaQueued,
		"persona_queued_tasks":    merged.personaQueuedTasks,
		"persona_running":         merged.personaRunning,
		"persona_waiting":         merged.personaWaiting,
		"persona_deferred":        merged.personaDeferred,
		"persona_running_tasks":   merged.personaRunningTasks,
		"persona_active_sessions": merged.personaActiveSessions,
		"persona_waiting_tasks":   merged.personaWaitingTasks,
		"persona_interactions":    merged.personaInteractions,
		"persona_plans":           merged.personaPlans,
		"persona_online":          live.Online,
		"persona_stale":           live.Stale,
		"persona_error":           live.ErrorSummary,
		"persona_synced_at":       syncedAt,
		"persona_url":             live.HubURL,
		"shrinking":               shrinking,
		"default_cwd":             defaultCWD,
		"workspaces":              workspaces,
		"available_roles":         s.availableQueueRoles(),
		"counts": map[string]int{
			"backlog":                 len(snap.Backlog),
			"queued":                  len(merged.queued),
			"bridge_queued":           len(snap.Queued),
			"persona_queued":          merged.personaQueued,
			"persona_queued_tasks":    merged.personaQueuedTasks,
			"running":                 len(merged.running),
			"bridge_running":          bridgeActiveSlots,
			"persona_running":         merged.personaRunning,
			"persona_running_tasks":   merged.personaRunningTasks,
			"persona_active_sessions": merged.personaActiveSessions,
			"waiting":                 len(merged.waiting),
			"persona_waiting":         merged.personaWaiting,
			"persona_waiting_tasks":   merged.personaWaitingTasks,
			"persona_interactions":    merged.personaInteractions,
			"persona_plans":           merged.personaPlans,
			"persona_deferred":        merged.personaDeferred,
			"finished":                len(snap.Finished),
		},
		"backlog":  snap.Backlog,
		"queued":   merged.queued,
		"running":  merged.running,
		"waiting":  merged.waiting,
		"finished": snap.Finished,
	}
}

func (s *Server) resolveQueueCWD(raw string) string {
	raw = strings.TrimSpace(raw)
	_, _, defaultCWD, workspaces := s.queueConfigDefaults()
	if raw == "" {
		return defaultCWD
	}
	if p, ok := workspaces[raw]; ok && strings.TrimSpace(p) != "" {
		return config.ExpandHome(p)
	}
	if strings.HasPrefix(raw, "@") {
		if p, ok := workspaces[strings.TrimPrefix(raw, "@")]; ok && strings.TrimSpace(p) != "" {
			return config.ExpandHome(p)
		}
	}
	return config.ExpandHome(raw)
}

func (s *Server) normalizeQueueRole(role string) (roleName, roleHandle string, readOnly bool) {
	norm := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(role), "@"))
	if norm == "" || norm == "main" {
		return "main", "", false
	}
	s.mu.Lock()
	cfgCopy := *s.cfg.Clone()
	s.mu.Unlock()
	if wr, ok := cfgCopy.FindWorkRole(norm); ok && wr.Enabled {
		return wr.ID, wr.ID, wr.ReadOnly
	}
	// Group aliases (e.g. "dev" -> first enabled dev role, "review" -> first enabled review role)
	if g := config.NormalizeWorkRoleGroup(norm); g != "" {
		if list := cfgCopy.EnabledWorkRolesByGroup(g); len(list) > 0 {
			return list[0].ID, list[0].ID, list[0].ReadOnly
		}
	}
	return normalizeQueueRole(role)
}

func normalizeQueueRole(role string) (roleName, roleHandle string, readOnly bool) {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "fast", "@fast":
		return "fast", "fast", true
	case "pm", "@pm":
		return "pm", "pm", false
	case "design", "@design":
		return "design", "design", false
	case "dev", "dev1", "@dev":
		return "dev1", "dev1", false
	case "review", "review1", "@review":
		return "review1", "review1", true
	default:
		return "main", "", false
	}
}

func (s *Server) handleQueue(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "GET required"})
		return
	}
	writeJSON(w, http.StatusOK, s.buildQueueResponse(r.Context()))
}

func (s *Server) handleQueueSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		MaxConcurrent    *int  `json:"max_concurrent"`
		MaxQueueSize     *int  `json:"max_queue_size"`
		Paused           *bool `json:"paused"`
		SerializeSameCWD *bool `json:"serialize_same_cwd"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	if req.MaxConcurrent == nil && req.MaxQueueSize == nil && req.Paused == nil && req.SerializeSameCWD == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请至少提供一项待修改参数"})
		return
	}

	defConc, defCap, _, _ := s.queueConfigDefaults()
	ctrl, err := s.store.UpdateQueueControlWithCWDLock(defConc, defCap, req.MaxConcurrent, req.MaxQueueSize, req.Paused, req.SerializeSameCWD)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	// Sync persistent config.json so both fresh restarts and bridge config reloads match.
	if req.MaxConcurrent != nil || req.MaxQueueSize != nil || req.SerializeSameCWD != nil {
		s.mu.Lock()
		if req.MaxConcurrent != nil {
			s.cfg.MaxConcurrent = *req.MaxConcurrent
		}
		if req.MaxQueueSize != nil {
			if s.cfg.Queue == nil {
				s.cfg.Queue = config.DefaultQueue()
			}
			s.cfg.Queue.MaxQueueSize = *req.MaxQueueSize
		}
		if req.SerializeSameCWD != nil {
			n := s.cfg.EffectiveNotifications()
			n.SerializeSameCWD = *req.SerializeSameCWD
			s.cfg.Notifications = &n
		}
		studioHome := s.cfg.StudioHome
		s.mu.Unlock()
		if strings.TrimSpace(studioHome) != "" {
			if _, statErr := os.Stat(config.ConfigPath(studioHome)); statErr == nil {
				_, _, _ = config.Update(studioHome, func(disk *config.Config) error {
					if req.MaxConcurrent != nil {
						disk.MaxConcurrent = *req.MaxConcurrent
					}
					if req.MaxQueueSize != nil {
						if disk.Queue == nil {
							disk.Queue = config.DefaultQueue()
						}
						disk.Queue.MaxQueueSize = *req.MaxQueueSize
					}
					if req.SerializeSameCWD != nil {
						n := disk.EffectiveNotifications()
						n.SerializeSameCWD = *req.SerializeSameCWD
						disk.Notifications = &n
					}
					return nil
				})
			}
		}
	}

	parts := []string{}
	if req.MaxConcurrent != nil {
		parts = append(parts, fmt.Sprintf("并发上限=%d", ctrl.MaxConcurrent))
	}
	if req.MaxQueueSize != nil {
		if ctrl.MaxQueueSize == 0 {
			parts = append(parts, "等待上限=不限")
		} else {
			parts = append(parts, fmt.Sprintf("等待上限=%d条", ctrl.MaxQueueSize))
		}
	}
	if req.Paused != nil {
		if ctrl.Paused {
			parts = append(parts, "队列派发=已暂停")
		} else {
			parts = append(parts, "队列派发=运行中")
		}
	}
	if req.SerializeSameCWD != nil {
		if *req.SerializeSameCWD {
			parts = append(parts, "同目录写锁=已开启")
		} else {
			parts = append(parts, "同目录写锁=已关闭（允许并行）")
		}
	}
	msg := "已更新队列配置：" + strings.Join(parts, " · ")
	_ = s.store.AddAudit("queue_settings", msg)

	resp := s.buildQueueResponse(r.Context())
	resp["message"] = msg
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleQueueTasks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		Title    string `json:"title"`
		Prompt   string `json:"prompt"`
		CWD      string `json:"cwd"`
		Role     string `json:"role"`
		Priority string `json:"priority"`
		Target   string `json:"target"` // queued (default) | backlog
		Source   string `json:"source"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32768)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	prompt := strings.TrimSpace(req.Prompt)
	title := strings.TrimSpace(req.Title)
	if prompt == "" && title == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "任务标题与执行指令不能同时为空"})
		return
	}
	if prompt == "" {
		prompt = title
	}
	if title == "" {
		title = clipTextRunes(prompt, 48)
	}
	roleName, roleHandle, readOnly := s.normalizeQueueRole(req.Role)
	cwd := s.resolveQueueCWD(req.CWD)
	status := "queued"
	if strings.EqualFold(strings.TrimSpace(req.Target), "backlog") {
		status = "backlog"
	}
	src := strings.TrimSpace(req.Source)
	if src == "" {
		src = "studio"
	}

	defConc, defCap, _, _ := s.queueConfigDefaults()
	ctrl := s.store.GetQueueControl(defConc, defCap)
	step := "已加入排队队列，等待空闲槽位开工"
	if status == "backlog" {
		step = "已存入暂存区，待手动入队"
	} else if ctrl.Paused {
		step = "队列当前暂停派发，已排入队列等待恢复"
	}

	s.mu.Lock()
	ownerChat := s.cfg.OwnerChatID
	s.mu.Unlock()

	rec := store.TaskRecord{
		ChatID:      ownerChat,
		Title:       redact.Text(clipTextRunes(title, 80)),
		Prompt:      prompt,
		CWD:         cwd,
		Role:        roleName,
		RoleHandle:  roleHandle,
		ReadOnly:    readOnly,
		Priority:    store.NormalizePriority(req.Priority),
		Source:      src,
		Status:      status,
		CurrentStep: step,
	}
	created, overflowed, err := s.store.CreateQueuedTask(rec, ctrl.MaxQueueSize)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	msg := fmt.Sprintf("已创建任务 %s 并加入排队队列（%s · %s）", created.TaskID, created.Priority, filepath.Base(created.CWD))
	if created.Status == "backlog" {
		if overflowed {
			msg = fmt.Sprintf("等待队列已满（上限 %d 条），任务 %s 已安全转入暂存区", ctrl.MaxQueueSize, created.TaskID)
		} else {
			msg = fmt.Sprintf("已将任务 %s 存入暂存区（%s）", created.TaskID, created.Priority)
		}
	}
	_ = s.store.AddAudit("queue_create", msg+"："+created.Title)
	resp := s.buildQueueResponse(r.Context())
	resp["task"] = created
	resp["overflowed"] = overflowed
	resp["message"] = msg
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleQueueTaskAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "POST required"})
		return
	}
	var req struct {
		TaskID   string `json:"task_id"`
		Action   string `json:"action"`
		Title    string `json:"title"`
		Prompt   string `json:"prompt"`
		CWD      string `json:"cwd"`
		Role     string `json:"role"`
		Priority string `json:"priority"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32768)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	_, defCap, _, _ := s.queueConfigDefaults()
	mut := store.TaskMutation{
		Title:        redact.Text(clipTextRunes(strings.TrimSpace(req.Title), 80)),
		Prompt:       strings.TrimSpace(req.Prompt),
		Priority:     req.Priority,
		MaxQueueSize: defCap,
	}
	if strings.TrimSpace(req.CWD) != "" {
		mut.CWD = s.resolveQueueCWD(req.CWD)
	}
	if strings.TrimSpace(req.Role) != "" {
		rn, rh, ro := s.normalizeQueueRole(req.Role)
		mut.Role = rn
		mut.RoleHandle = rh
		mut.ReadOnly = &ro
	}

	updated, err := s.store.MutateQueueTask(req.TaskID, req.Action, mut)
	if err != nil {
		tidTrim := strings.TrimSpace(req.TaskID)
		isPersonaID := strings.HasPrefix(tidTrim, "todo_") ||
			strings.HasPrefix(tidTrim, "ix:") ||
			strings.HasPrefix(tidTrim, "plan:") ||
			strings.HasPrefix(tidTrim, "sess:")
		if isPersonaID && strings.Contains(err.Error(), "未找到") {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok":    false,
				"error": "该任务由 Persona 后台托管执行，请在 Persona 左侧「任务」或对应会话页查看详情与确认",
			})
			return
		}
		code := http.StatusBadRequest
		if strings.Contains(err.Error(), "队列已满") {
			code = http.StatusConflict
		}
		writeJSON(w, code, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	actLabel := map[string]string{
		"enqueue":      "已移入排队队列",
		"defer":        "已放回暂存区",
		"move_top":     "已置顶为 P0 优先执行",
		"move_up":      "已上移顺位",
		"move_down":    "已下移顺位",
		"set_priority": "已更新优先级为 " + updated.Priority,
		"edit":         "已更新任务内容",
		"cancel":       "已请求停止/取消任务",
		"stop":         "已请求停止/取消任务",
		"retry":        "已重新加入队列",
		"delete":       "已从看板删除任务",
	}[strings.ToLower(strings.TrimSpace(req.Action))]
	if actLabel == "" {
		actLabel = "操作已生效"
	}
	_ = s.store.AddAudit("queue_action", fmt.Sprintf("%s：%s（%s）", actLabel, updated.TaskID, updated.Title))
	resp := s.buildQueueResponse(r.Context())
	resp["task"] = updated
	resp["message"] = actLabel
	writeJSON(w, http.StatusOK, resp)
}

func clipTextRunes(s string, maxRunes int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxRunes {
		return string(r)
	}
	return string(r[:maxRunes]) + "…"
}
