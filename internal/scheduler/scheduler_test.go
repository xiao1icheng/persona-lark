package scheduler

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

func TestSchedulerDailyDeduplicationAndWeeklyTrigger(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.Triage.MorningTime = "09:00"
	cfg.Triage.EveningTime = "20:00"
	cfg.Triage.WeeklyDay = "Friday"
	cfg.Backup.Schedule = "03:30"

	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var morning, evening, weekly, bk, cli atomic.Int32
	s := New(cfg, st, JobHandlers{
		RunMorningTriage: func(context.Context) error { morning.Add(1); return nil },
		RunEveningDigest: func(context.Context) error { evening.Add(1); return nil },
		RunWeeklyDigest:  func(context.Context) error { weekly.Add(1); return nil },
		RunBackup:        func(context.Context) error { bk.Add(1); return nil },
		RunCLIUpdate:     func(context.Context) error { cli.Add(1); return nil },
	})

	// Friday 09:00 ticked twice -> morning runs strictly once
	friMorning := time.Date(2026, 12, 18, 9, 0, 10, 0, time.Local)
	s.nowFn = func() time.Time { return friMorning }
	s.Tick(context.Background())
	s.Tick(context.Background())
	time.Sleep(50 * time.Millisecond)
	if morning.Load() != 1 {
		t.Fatalf("expected morning job to run once, got %d", morning.Load())
	}

	// Friday 20:00 -> triggers both evening and weekly digests once
	friEvening := time.Date(2026, 12, 18, 20, 0, 5, 0, time.Local)
	s.nowFn = func() time.Time { return friEvening }
	s.Tick(context.Background())
	s.Tick(context.Background())
	time.Sleep(50 * time.Millisecond)
	if evening.Load() != 1 || weekly.Load() != 1 {
		t.Fatalf("expected evening=1 weekly=1, got evening=%d weekly=%d", evening.Load(), weekly.Load())
	}

	// Saturday 03:30 -> triggers PG backup once; 04:00 -> triggers CLI update once
	s.nowFn = func() time.Time { return time.Date(2026, 12, 19, 3, 30, 0, 0, time.Local) }
	s.Tick(context.Background())
	s.nowFn = func() time.Time { return time.Date(2026, 12, 19, 4, 0, 0, 0, time.Local) }
	s.Tick(context.Background())
	time.Sleep(50 * time.Millisecond)
	if bk.Load() != 1 || cli.Load() != 1 {
		t.Fatalf("expected backup=1 cli=1, got bk=%d cli=%d", bk.Load(), cli.Load())
	}
}
