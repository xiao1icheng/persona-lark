package scheduler

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/backup"
	"github.com/xiao1icheng/persona-lark-studio/internal/bridge"
	"github.com/xiao1icheng/persona-lark-studio/internal/cards"
	"github.com/xiao1icheng/persona-lark-studio/internal/cliupd"
	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/diskgc"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

// JobHandlers plugs concrete executors into the daily/weekly background scheduler.
type JobHandlers struct {
	RunMorningTriage func(ctx context.Context) error
	RunEveningDigest func(ctx context.Context) error
	RunWeeklyDigest  func(ctx context.Context) error
	RunBackup        func(ctx context.Context) error
	RunCLIUpdate     func(ctx context.Context) error
	RunDiskGC        func(ctx context.Context) error
}

// JobStatus exposes schedule state to the Studio dashboard.
type JobStatus struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Schedule  string `json:"schedule"`
	Enabled   bool   `json:"enabled"`
	LastRunOn string `json:"last_run_on,omitempty"`
}

// Scheduler runs inside the bridge daemon and executes daily/weekly maintenance and digest jobs
// with per-day deduplication so restarts never spam duplicate cards.
type Scheduler struct {
	cfg      *config.Config
	store    *store.Store
	handlers JobHandlers
	nowFn    func() time.Time
	mu       sync.Mutex
}

// New creates a built-in scheduler.
func New(cfg *config.Config, st *store.Store, handlers JobHandlers) *Scheduler {
	return &Scheduler{
		cfg:      cfg,
		store:    st,
		handlers: handlers,
		nowFn:    time.Now,
	}
}

// DefaultHandlers wires real evening/weekly digests (via DigestBot), PG backup, and busy-aware CLI update.
func DefaultHandlers(cfg *config.Config, st *store.Store, digestBot bridge.Messenger, morningFn func(context.Context) error) JobHandlers {
	return JobHandlers{
		RunMorningTriage: morningFn,
		RunEveningDigest: func(ctx context.Context) error {
			return pushSummaryDigest(ctx, cfg, st, digestBot, "晚间实证日报", 24*time.Hour)
		},
		RunWeeklyDigest: func(ctx context.Context) error {
			return pushSummaryDigest(ctx, cfg, st, digestBot, "每周工作周报", 7*24*time.Hour)
		},
		RunBackup: func(ctx context.Context) error {
			res := backup.RunOnce(ctx, cfg)
			_ = st.AddAudit("sched_backup", res.Message)
			if !res.OK {
				return fmt.Errorf("%s", res.Message)
			}
			return nil
		},
		RunCLIUpdate: func(ctx context.Context) error {
			mgr := cliupd.NewManager()
			outcomes := mgr.UpdateAll(ctx, false)
			updated, deferred := 0, 0
			for _, o := range outcomes {
				switch o.Status {
				case "updated":
					updated++
				case "deferred_busy":
					deferred++
				}
			}
			_ = st.AddAudit("sched_cliupd", fmt.Sprintf("每日 6-CLI 巡检完成：更新 %d，忙时跳过 %d", updated, deferred))
			return nil
		},
		RunDiskGC: func(_ context.Context) error {
			rep, err := diskgc.Run(cfg.StudioHome, diskgc.DefaultMaxAgeDays, true)
			if err != nil {
				return err
			}
			_ = st.AddAudit("sched_diskgc", fmt.Sprintf("每日保守磁盘 GC 完成：清理 %d 个临时文件（回收 %d B），剩余空间 %.1f GiB（%s）",
				rep.DeletedCount, rep.ReclaimedByte, rep.Watermark.FreeGiB, rep.Watermark.Level))
			return nil
		},
	}
}

func pushSummaryDigest(ctx context.Context, cfg *config.Config, st *store.Store, digestBot bridge.Messenger, title string, window time.Duration) error {
	if digestBot == nil || strings.TrimSpace(cfg.OwnerChatID) == "" {
		return nil
	}
	cutoff := time.Now().Add(-window)
	tasks := st.ListTasks(100)
	active, done := 0, 0
	var highlights []string
	for _, t := range tasks {
		if t.UpdatedAt.Before(cutoff) {
			continue
		}
		if t.Status == "done" {
			done++
			if len(highlights) < 6 {
				highlights = append(highlights, fmt.Sprintf("[已完成] %s", t.Title))
			}
		} else if t.Status == "running" || t.Status == "queued" || t.Status == "waiting" {
			active++
			if len(highlights) < 6 {
				highlights = append(highlights, fmt.Sprintf("[推进中] %s", t.Title))
			}
		}
	}
	pendingDec := 0
	for _, it := range st.ListTriageItems(50) {
		if it.Category == "decision" && !it.Executed {
			pendingDec++
		}
	}
	card := cards.DailyDigestCard(title, active, done, pendingDec, highlights)
	_, err := digestBot.SendCard(ctx, cfg.OwnerChatID, card)
	if err == nil {
		_ = st.AddAudit("sched_digest", fmt.Sprintf("已通过只读日报 Bot 发送%s（推进 %d / 结案 %d / 待拍板 %d）", title, active, done, pendingDec))
	}
	return err
}

// Run ticks every 30 seconds until ctx is canceled.
func (s *Scheduler) Run(ctx context.Context) {
	s.Tick(ctx)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.Tick(ctx)
		}
	}
}

// Tick evaluates all configured schedules against current local time and triggers due jobs once per day.
func (s *Scheduler) Tick(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.nowFn()
	dayKey := now.Format("2006-01-02")
	hhmm := now.Format("15:04")

	tryRun := func(id, sched string, enabled bool, fn func(context.Context) error) {
		if !enabled || fn == nil || strings.TrimSpace(sched) == "" {
			return
		}
		if hhmm != strings.TrimSpace(sched) {
			return
		}
		kvKey := "sched:last:" + id
		if s.store.GetKV(kvKey) == dayKey {
			return
		}
		_ = s.store.SetKV(kvKey, dayKey)
		go func() {
			runCtx, cancel := context.WithTimeout(ctx, 8*time.Minute)
			defer cancel()
			if err := fn(runCtx); err != nil {
				_ = s.store.AddAudit("sched_err", fmt.Sprintf("定时任务 %s 执行失败：%v", id, err))
			}
		}()
	}

	tryRun("morning_triage", s.cfg.Triage.MorningTime, s.cfg.Triage.Enabled, s.handlers.RunMorningTriage)
	tryRun("evening_digest", s.cfg.Triage.EveningTime, s.cfg.Triage.Enabled, s.handlers.RunEveningDigest)
	if s.cfg.Triage.Enabled && strings.EqualFold(now.Weekday().String(), strings.TrimSpace(s.cfg.Triage.WeeklyDay)) {
		tryRun("weekly_digest", s.cfg.Triage.EveningTime, true, s.handlers.RunWeeklyDigest)
	}
	tryRun("pg_backup", s.cfg.Backup.Schedule, s.cfg.Backup.Enabled, s.handlers.RunBackup)
	tryRun("cli_update", "04:00", true, s.handlers.RunCLIUpdate)
	tryRun("disk_gc", "04:30", true, s.handlers.RunDiskGC)
}

// ListStatus reports configured jobs and their last run dates.
func (s *Scheduler) ListStatus() []JobStatus {
	return []JobStatus{
		{ID: "morning_triage", Name: "早间未读实证分拣", Schedule: "每日 " + s.cfg.Triage.MorningTime, Enabled: s.cfg.Triage.Enabled, LastRunOn: s.store.GetKV("sched:last:morning_triage")},
		{ID: "evening_digest", Name: "晚间实证日报", Schedule: "每日 " + s.cfg.Triage.EveningTime, Enabled: s.cfg.Triage.Enabled, LastRunOn: s.store.GetKV("sched:last:evening_digest")},
		{ID: "weekly_digest", Name: "每周工作周报", Schedule: "每周 " + s.cfg.Triage.WeeklyDay + " " + s.cfg.Triage.EveningTime, Enabled: s.cfg.Triage.Enabled, LastRunOn: s.store.GetKV("sched:last:weekly_digest")},
		{ID: "pg_backup", Name: "PostgreSQL 逻辑快照", Schedule: "每日 " + s.cfg.Backup.Schedule, Enabled: s.cfg.Backup.Enabled, LastRunOn: s.store.GetKV("sched:last:pg_backup")},
		{ID: "cli_update", Name: "6-CLI 忙时跳过更新", Schedule: "每日 04:00", Enabled: true, LastRunOn: s.store.GetKV("sched:last:cli_update")},
		{ID: "disk_gc", Name: "保守磁盘 GC 与空间水位巡检", Schedule: "每日 04:30", Enabled: true, LastRunOn: s.store.GetKV("sched:last:disk_gc")},
	}
}
