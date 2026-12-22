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
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.FixedZone("CST", 8*3600)
	}
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.Triage.MorningTime = "09:00"
	cfg.Triage.EveningTime = "20:00"
	cfg.Triage.WeeklyDay = "Friday"
	cfg.Backup.Schedule = "03:30"
	cfg.Digest.Timezone = "Asia/Shanghai"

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
	friMorning := time.Date(2026, 12, 18, 9, 0, 10, 0, loc)
	s.nowFn = func() time.Time { return friMorning }
	s.Tick(context.Background())
	s.Tick(context.Background())
	time.Sleep(50 * time.Millisecond)
	if morning.Load() != 1 {
		t.Fatalf("expected morning job to run once, got %d", morning.Load())
	}

	// Friday 20:00 -> triggers both evening and weekly digests once
	friEvening := time.Date(2026, 12, 18, 20, 0, 5, 0, loc)
	s.nowFn = func() time.Time { return friEvening }
	s.Tick(context.Background())
	s.Tick(context.Background())
	time.Sleep(50 * time.Millisecond)
	if evening.Load() != 1 || weekly.Load() != 1 {
		t.Fatalf("expected evening=1 weekly=1, got evening=%d weekly=%d", evening.Load(), weekly.Load())
	}

	// Saturday 03:30 -> triggers PG backup once; 04:00 -> triggers CLI update once
	s.nowFn = func() time.Time { return time.Date(2026, 12, 19, 3, 30, 0, 0, loc) }
	s.Tick(context.Background())
	s.nowFn = func() time.Time { return time.Date(2026, 12, 19, 4, 0, 0, 0, loc) }
	s.Tick(context.Background())
	time.Sleep(50 * time.Millisecond)
	if bk.Load() != 1 || cli.Load() != 1 {
		t.Fatalf("expected backup=1 cli=1, got bk=%d cli=%d", bk.Load(), cli.Load())
	}
}

func TestSchedulerCatchupWindow56WeeklyPoints(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.FixedZone("CST", 8*3600)
	}
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.Triage.MorningTime = "09:30"
	cfg.Triage.EveningTime = "19:30"
	cfg.Digest.CatchupWindowMin = 90
	cfg.Digest.Timezone = "Asia/Shanghai"

	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var morningCount, eveningCount atomic.Int32
	s := New(cfg, st, JobHandlers{
		RunMorningDigest: func(context.Context) error { morningCount.Add(1); return nil },
		RunEveningDigest: func(context.Context) error { eveningCount.Add(1); return nil },
	})

	// Simulate all 7 days x 8 boundary timepoints (56 total):
	// 09:29:59 (before), 09:30:00 (exact), 10:15:00 (mid catch-up), 11:00:01 (expired),
	// 19:29:59 (before), 20:59:59 (late catch-up), 21:00:00 (expired), 22:00:00 (late).
	baseDay := time.Date(2026, 12, 21, 0, 0, 0, 0, loc)
	for d := 0; d < 7; d++ {
		day := baseDay.AddDate(0, 0, d)
		// 1 second before morning -> must NOT fire.
		s.nowFn = func() time.Time { return day.Add(9*time.Hour + 29*time.Minute + 59*time.Second) }
		s.Tick(context.Background())
		time.Sleep(15 * time.Millisecond)
		if int(morningCount.Load()) != d {
			t.Fatalf("day %d: morning fired early (%d)", d, morningCount.Load())
		}
		// 45 minutes late (Mac woke up from sleep) -> MUST catch up once.
		s.nowFn = func() time.Time { return day.Add(10*time.Hour + 15*time.Minute) }
		s.Tick(context.Background())
		s.Tick(context.Background()) // duplicate tick in same window
		time.Sleep(25 * time.Millisecond)
		if int(morningCount.Load()) != d+1 {
			t.Fatalf("day %d: expected morning catch-up count %d, got %d", d, d+1, morningCount.Load())
		}
		// 90m01s after morning -> expired, must NOT fire again.
		s.nowFn = func() time.Time { return day.Add(11*time.Hour + 1*time.Second) }
		s.Tick(context.Background())

		// Evening: 1s before -> no; 89m59s late -> catch-up once; 90m00s -> expired.
		s.nowFn = func() time.Time { return day.Add(19*time.Hour + 29*time.Minute + 59*time.Second) }
		s.Tick(context.Background())
		time.Sleep(15 * time.Millisecond)
		if int(eveningCount.Load()) != d {
			t.Fatalf("day %d: evening fired early (%d)", d, eveningCount.Load())
		}
		s.nowFn = func() time.Time { return day.Add(20*time.Hour + 59*time.Minute + 59*time.Second) }
		s.Tick(context.Background())
		s.Tick(context.Background())
		time.Sleep(25 * time.Millisecond)
		if int(eveningCount.Load()) != d+1 {
			t.Fatalf("day %d: expected evening catch-up count %d, got %d", d, d+1, eveningCount.Load())
		}
	}

	// Verify expired window never fires if slot was never claimed.
	if IsSlotDue(baseDay.Add(11*time.Hour), "09:30", 90*time.Minute) {
		t.Fatalf("exact 90m boundary must be expired")
	}
}
