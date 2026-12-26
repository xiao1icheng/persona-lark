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

func (s *Server) fetchLivePersonaTasks(ctx context.Context) ([]persona.TaskSummary, string, bool) {
	if s.listPersonaTasks != nil {
		return s.listPersonaTasks(ctx)
	}
	s.mu.Lock()
	cfg := *s.cfg.Clone()
	s.mu.Unlock()
	hubURL, _ := persona.ResolveHubURL(cfg.PersonaHome, cfg.PersonaURL)
	pc, err := persona.NewFromConfig(&cfg)
	if err != nil {
		return nil, hubURL, false
	}
	return s.fetchLivePersonaTasksWithClient(ctx, pc, hubURL)
}

func (s *Server) fetchLivePersonaTasksWithClient(ctx context.Context, pc *persona.Client, hubURL string) ([]persona.TaskSummary, string, bool) {
	if s.listPersonaTasks != nil {
		return s.listPersonaTasks(ctx)
	}
	if pc == nil {
		return nil, hubURL, false
	}
	tctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tasks, err := pc.ListTasks(tctx)
	if err != nil {
		return nil, hubURL, false
	}
	return tasks, hubURL, true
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
	snap := s.store.GetQueueSnapshot(defConc, defCap, 50)
	bridgeActiveSlots := len(snap.Running)
	shrinking := bridgeActiveSlots > snap.Control.MaxConcurrent

	running := wrapLocalQueueTasks(snap.Running)
	waiting := wrapLocalQueueTasks(snap.Waiting)
	seenIDs := make(map[string]bool, len(running)+len(waiting))
	for _, r := range running {
		seenIDs[r.TaskID] = true
	}
	for _, w := range waiting {
		seenIDs[w.TaskID] = true
	}

	personaRunning := 0
	personaWaiting := 0
	pTasks, hubURL, personaOnline := s.fetchLivePersonaTasks(ctx)
	for _, pt := range pTasks {
		pid := strings.TrimSpace(pt.ID)
		if pid == "" || seenIDs[pid] {
			continue
		}
		if pt.NeedsOwnerApproval() {
			waiting = append(waiting, personaTaskToQueueView(pt, "waiting", hubURL))
			seenIDs[pid] = true
			personaWaiting++
		} else if pt.IsRunning() {
			running = append(running, personaTaskToQueueView(pt, "running", hubURL))
			seenIDs[pid] = true
			personaRunning++
		}
	}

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

	return map[string]any{
		"ok":                  true,
		"control":             snap.Control,
		"active_slots":        bridgeActiveSlots,
		"bridge_active_slots": bridgeActiveSlots,
		"persona_running":     personaRunning,
		"persona_waiting":     personaWaiting,
		"persona_online":      personaOnline,
		"persona_url":         hubURL,
		"shrinking":           shrinking,
		"default_cwd":         defaultCWD,
		"workspaces":          workspaces,
		"available_roles":     s.availableQueueRoles(),
		"counts": map[string]int{
			"backlog":         len(snap.Backlog),
			"queued":          len(snap.Queued),
			"running":         len(running),
			"bridge_running":  bridgeActiveSlots,
			"persona_running": personaRunning,
			"waiting":         len(waiting),
			"persona_waiting": personaWaiting,
			"finished":        len(snap.Finished),
		},
		"backlog":  snap.Backlog,
		"queued":   snap.Queued,
		"running":  running,
		"waiting":  waiting,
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
		MaxConcurrent *int  `json:"max_concurrent"`
		MaxQueueSize  *int  `json:"max_queue_size"`
		Paused        *bool `json:"paused"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求体"})
		return
	}
	if req.MaxConcurrent == nil && req.MaxQueueSize == nil && req.Paused == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请至少提供一项待修改参数"})
		return
	}

	defConc, defCap, _, _ := s.queueConfigDefaults()
	ctrl, err := s.store.UpdateQueueControl(defConc, defCap, req.MaxConcurrent, req.MaxQueueSize, req.Paused)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	// Sync persistent config.json so both fresh restarts and bridge config reloads match.
	if req.MaxConcurrent != nil || req.MaxQueueSize != nil {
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
		if strings.HasPrefix(strings.TrimSpace(req.TaskID), "todo_") && strings.Contains(err.Error(), "未找到") {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok":    false,
				"error": "该任务由 Persona 后台托管执行，请在 Persona 左侧「任务」页查看详情或进行干预",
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
