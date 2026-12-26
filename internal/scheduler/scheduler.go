// Author: xiaolicheng
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/backup"
	"github.com/xiao1icheng/persona-lark/internal/bridge"
	"github.com/xiao1icheng/persona-lark/internal/cliupd"
	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/digest"
	"github.com/xiao1icheng/persona-lark/internal/diskgc"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/secrets"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

// JobHandlers plugs concrete executors into the daily/weekly background scheduler.
type JobHandlers struct {
	RunMorningTriage func(ctx context.Context) error
	RunMorningDigest func(ctx context.Context) error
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

// DigestDeps provides optional live providers to enrich the 4-in-1 digest card.
type DigestDeps struct {
	Vault        *secrets.Vault
	Persona      *persona.Client
	InboxSummary func(ctx context.Context) *digest.InboxDigestSummary
	SystemHealth func(ctx context.Context) *digest.SystemDigestHealth
}

// Scheduler runs inside the bridge daemon and executes daily/weekly maintenance and digest jobs
// with configurable catch-up windows (default 90 min) and atomic cross-process per-day deduplication.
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

// DefaultHandlers wires 4-in-1 morning/evening/weekly digests (via verified DigestBot Outbox),
// PG backup, busy-aware CLI update, and conservative disk GC.
func DefaultHandlers(cfg *config.Config, st *store.Store, digestBot bridge.Messenger, morningFn func(context.Context) error) JobHandlers {
	return DefaultHandlersWithDeps(cfg, st, digestBot, morningFn, DigestDeps{})
}

// DefaultHandlersWithDeps wires full 4-in-1 digests with Vault/Persona/Inbox/Health providers.
func DefaultHandlersWithDeps(cfg *config.Config, st *store.Store, digestBot bridge.Messenger, morningFn func(context.Context) error, deps DigestDeps) JobHandlers {
	return JobHandlers{
		RunMorningTriage: morningFn,
		RunMorningDigest: func(ctx context.Context) error {
			return PushUnifiedDigest(ctx, cfg, st, digestBot, deps, "morning", "每日早报", 24*time.Hour, time.Now())
		},
		RunEveningDigest: func(ctx context.Context) error {
			return PushUnifiedDigest(ctx, cfg, st, digestBot, deps, "evening", "每日晚报", 24*time.Hour, time.Now())
		},
		RunWeeklyDigest: func(ctx context.Context) error {
			return PushUnifiedDigest(ctx, cfg, st, digestBot, deps, "weekly", "每周工作周报", 7*24*time.Hour, time.Now())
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

// BuildUnifiedDigest gathers all 4 live read-only data sources and builds the Card 2.0 digest without sending.
func BuildUnifiedDigest(ctx context.Context, cfg *config.Config, st *store.Store, deps DigestDeps, slot, title string, window time.Duration, now time.Time) digest.Result {
	dcfg := cfg.EffectiveDigest()
	loc := resolveLocation(dcfg.Timezone, now.Location())
	localNow := now.In(loc)

	var sessions []persona.SessionSummary
	if deps.Persona != nil {
		if sList, err := deps.Persona.ListSessions(ctx, 40); err == nil {
			sessions = sList
		}
	}

	var yx *digest.YunxiaoSummary
	if dcfg.Yunxiao.Enabled {
		tok := ""
		if deps.Vault != nil {
			tok, _ = deps.Vault.Get(dcfg.Yunxiao.TokenKey)
		}
		sum := digest.FetchYunxiao(ctx, digest.YunxiaoConfig{
			APIBase:    dcfg.Yunxiao.APIBase,
			OrgID:      dcfg.Yunxiao.OrgID,
			AssigneeID: dcfg.Yunxiao.AssigneeID,
			Token:      tok,
		})
		yx = &sum
	}

	var inboxSum *digest.InboxDigestSummary
	if deps.InboxSummary != nil {
		inboxSum = deps.InboxSummary(ctx)
	}
	var sysHealth *digest.SystemDigestHealth
	if deps.SystemHealth != nil {
		sysHealth = deps.SystemHealth(ctx)
	}

	hookSecs := digest.RunDigestHook(ctx, cfg.StudioHome, dcfg.HookPath, slot, int(window.Hours()))

	return digest.BuildUnifiedCard(digest.Inputs{
		Slot:            slot,
		Title:           title,
		Window:          window,
		Now:             localNow,
		Tasks:           st.ListTasks(100),
		TriageItems:     st.ListTriageItems(50),
		Outbox:          st.ListOutbox(100),
		PersonaSessions: sessions,
		Inbox:           inboxSum,
		Health:          sysHealth,
		Yunxiao:         yx,
		HookSections:    hookSecs,
	})
}

// ErrDigestNotConfigured indicates DigestBot or OwnerChatID is not yet configured,
// allowing Scheduler to release the slot so it can still catch up once configured.
var ErrDigestNotConfigured = errors.New("digest bot or owner_chat_id not configured")

// PushUnifiedDigest builds and sends the 4-in-1 digest through verified idempotent Outbox delivery.
func PushUnifiedDigest(ctx context.Context, cfg *config.Config, st *store.Store, digestBot bridge.Messenger, deps DigestDeps, slot, title string, window time.Duration, now time.Time) error {
	return PushUnifiedDigestFenced(ctx, cfg, st, digestBot, deps, slot, title, window, now, 0)
}

// PushUnifiedDigestFenced builds and sends the 4-in-1 digest with explicit leader epoch fencing.
func PushUnifiedDigestFenced(ctx context.Context, cfg *config.Config, st *store.Store, digestBot bridge.Messenger, deps DigestDeps, slot, title string, window time.Duration, now time.Time, expectedEpoch int64) error {
	if digestBot == nil || strings.TrimSpace(cfg.OwnerChatID) == "" {
		return ErrDigestNotConfigured
	}
	dcfg := cfg.EffectiveDigest()
	loc := resolveLocation(dcfg.Timezone, now.Location())
	localNow := now.In(loc)
	res := BuildUnifiedDigest(ctx, cfg, st, deps, slot, title, window, localNow)

	idemKey := fmt.Sprintf("digest:%s:%s", slot, localNow.Format("2006-01-02"))
	item, err := bridge.ReliableSendFenced(ctx, st, digestBot, "digest", idemKey, "send_card", cfg.OwnerChatID, false, res.Card, "", expectedEpoch)
	if err == nil {
		_ = st.AddAudit("sched_digest", fmt.Sprintf("已通过只读日报 Bot 发送%s（状态=%s · %s · %d B）", title, item.State, res.Preview, res.ByteSize))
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

func resolveLocation(tz string, fallback *time.Location) *time.Location {
	if strings.TrimSpace(tz) != "" {
		if loc, err := time.LoadLocation(strings.TrimSpace(tz)); err == nil {
			return loc
		}
	}
	if fallback != nil {
		return fallback
	}
	return time.Local
}

// IsValidHHMM reports whether s is a valid 24-hour "HH:MM" clock string.
func IsValidHHMM(s string) bool {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 2 || len(parts[0]) < 1 || len(parts[0]) > 2 || len(parts[1]) != 2 {
		return false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	return err1 == nil && err2 == nil && h >= 0 && h <= 23 && m >= 0 && m <= 59
}

// IsSlotDue checks whether now falls within [scheduledHHMM, scheduledHHMM + catchupWindow).
func IsSlotDue(now time.Time, schedHHMM string, catchupWindow time.Duration) bool {
	parts := strings.Split(strings.TrimSpace(schedHHMM), ":")
	if len(parts) != 2 {
		return false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return false
	}
	if catchupWindow <= 0 {
		catchupWindow = time.Minute
	}
	target := time.Date(now.Year(), now.Month(), now.Day(), h, m, 0, 0, now.Location())
	if now.Before(target) {
		return false
	}
	return now.Sub(target) < catchupWindow
}

// Tick evaluates all configured schedules against current time (with 90-minute catch-up window)
// and triggers due jobs strictly once per day via cross-process atomic slot claiming.
func (s *Scheduler) Tick(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()

	dcfg := s.cfg.EffectiveDigest()
	rawNow := s.nowFn()
	now := rawNow.In(resolveLocation(dcfg.Timezone, rawNow.Location()))
	dayKey := now.Format("2006-01-02")
	digestWindow := time.Duration(dcfg.CatchupWindowMin) * time.Minute
	maintWindow := 15 * time.Minute

	includeWeekends := dcfg.IncludeWeekends == nil || *dcfg.IncludeWeekends
	isWeekend := now.Weekday() == time.Saturday || now.Weekday() == time.Sunday

	tryRun := func(id, sched string, enabled bool, window time.Duration, fn func(context.Context) error) {
		if !enabled || fn == nil || strings.TrimSpace(sched) == "" {
			return
		}
		if !IsSlotDue(now, sched, window) {
			return
		}
		won, err := s.store.ClaimScheduleSlot(id, dayKey)
		if err != nil || !won {
			return
		}
		go func() {
			runCtx, cancel := context.WithTimeout(ctx, 8*time.Minute)
			defer cancel()
			if err := fn(runCtx); err != nil {
				if errors.Is(err, ErrDigestNotConfigured) {
					_ = s.store.ReleaseScheduleSlot(id, dayKey)
					return
				}
				_ = s.store.AddAudit("sched_err", fmt.Sprintf("定时任务 %s 执行失败：%v", id, err))
			}
		}()
	}

	digestAllowedToday := s.cfg.Triage.Enabled && (includeWeekends || !isWeekend)
	tryRun("morning_triage", s.cfg.Triage.MorningTime, digestAllowedToday, digestWindow, s.handlers.RunMorningTriage)
	tryRun("morning_digest", s.cfg.Triage.MorningTime, digestAllowedToday, digestWindow, s.handlers.RunMorningDigest)
	tryRun("evening_digest", s.cfg.Triage.EveningTime, digestAllowedToday, digestWindow, s.handlers.RunEveningDigest)
	if s.cfg.Triage.Enabled && strings.EqualFold(now.Weekday().String(), strings.TrimSpace(s.cfg.Triage.WeeklyDay)) {
		tryRun("weekly_digest", s.cfg.Triage.EveningTime, true, digestWindow, s.handlers.RunWeeklyDigest)
	}
	tryRun("pg_backup", s.cfg.Backup.Schedule, s.cfg.Backup.Enabled, maintWindow, s.handlers.RunBackup)
	tryRun("cli_update", "04:00", true, maintWindow, s.handlers.RunCLIUpdate)
	tryRun("disk_gc", "04:30", true, maintWindow, s.handlers.RunDiskGC)
}

// ListStatus reports configured jobs and their last run dates.
func (s *Scheduler) ListStatus() []JobStatus {
	dcfg := s.cfg.EffectiveDigest()
	winLabel := fmt.Sprintf("（含 %d 分钟补跑窗口）", dcfg.CatchupWindowMin)
	return []JobStatus{
		{ID: "morning_digest", Name: "四合一早报（含云效/私聊/待办）", Schedule: "每日 " + s.cfg.Triage.MorningTime + winLabel, Enabled: s.cfg.Triage.Enabled, LastRunOn: s.store.GetKV("sched:last:morning_digest")},
		{ID: "morning_triage", Name: "早间未读实证分拣", Schedule: "每日 " + s.cfg.Triage.MorningTime + winLabel, Enabled: s.cfg.Triage.Enabled, LastRunOn: s.store.GetKV("sched:last:morning_triage")},
		{ID: "evening_digest", Name: "四合一晚报（含云效/私聊/待办）", Schedule: "每日 " + s.cfg.Triage.EveningTime + winLabel, Enabled: s.cfg.Triage.Enabled, LastRunOn: s.store.GetKV("sched:last:evening_digest")},
		{ID: "weekly_digest", Name: "每周工作周报", Schedule: "每周 " + s.cfg.Triage.WeeklyDay + " " + s.cfg.Triage.EveningTime, Enabled: s.cfg.Triage.Enabled, LastRunOn: s.store.GetKV("sched:last:weekly_digest")},
		{ID: "pg_backup", Name: "PostgreSQL 逻辑快照", Schedule: "每日 " + s.cfg.Backup.Schedule, Enabled: s.cfg.Backup.Enabled, LastRunOn: s.store.GetKV("sched:last:pg_backup")},
		{ID: "cli_update", Name: "6-CLI 忙时跳过更新", Schedule: "每日 04:00", Enabled: true, LastRunOn: s.store.GetKV("sched:last:cli_update")},
		{ID: "disk_gc", Name: "保守磁盘 GC 与空间水位巡检", Schedule: "每日 04:30", Enabled: true, LastRunOn: s.store.GetKV("sched:last:disk_gc")},
	}
}
