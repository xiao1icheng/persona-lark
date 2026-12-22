// Author: xiaolicheng
package inbox

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	defaultQuietStart = "22:30"
	defaultQuietEnd   = "08:30"
)

func parseClockMinutes(hhmm string) (int, bool) {
	s := strings.TrimSpace(hhmm)
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0, false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

func normalizeQuietClock(raw, fallback string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback, nil
	}
	mins, ok := parseClockMinutes(s)
	if !ok {
		return "", fmt.Errorf("免打扰时间格式无效（应为 24 小时制 HH:MM，例如 22:30）")
	}
	return fmt.Sprintf("%02d:%02d", mins/60, mins%60), nil
}

// IsQuietHours reports whether now falls inside configured quiet hours (including optional weekends).
// Overnight windows such as 22:30 -> 08:30 wrap cleanly across midnight.
func IsQuietHours(now time.Time, enabled bool, startHHMM, endHHMM string, weekends bool) bool {
	if !enabled {
		return false
	}
	local := now.Local()
	if weekends {
		wd := local.Weekday()
		if wd == time.Saturday || wd == time.Sunday {
			return true
		}
	}
	if strings.TrimSpace(startHHMM) == "" {
		startHHMM = defaultQuietStart
	}
	if strings.TrimSpace(endHHMM) == "" {
		endHHMM = defaultQuietEnd
	}
	startM, ok1 := parseClockMinutes(startHHMM)
	endM, ok2 := parseClockMinutes(endHHMM)
	if !ok1 || !ok2 || startM == endM {
		return false
	}
	curM := local.Hour()*60 + local.Minute()
	if startM < endM {
		return curM >= startM && curM < endM
	}
	// Overnight range (e.g. 22:30 -> 08:30)
	return curM >= startM || curM < endM
}

// ShouldPenetrateQuietHours returns true only for P0 VIP boss radar alerts or critical incident signals.
// All other drafts (normal P2P, normal group @me, P1 VIP) are saved silently without buzzing Lark.
func ShouldPenetrateQuietHours(d Draft) bool {
	if d.IsVipRadar && d.VipPriority == "P0" {
		return true
	}
	if incident.MatchString(d.Preview) || incident.MatchString(d.VipSummary) {
		return true
	}
	return false
}

func (m *Monitor) quietWindowLocked() (enabled bool, start, end string, weekends bool) {
	start = strings.TrimSpace(m.data.QuietStart)
	if start == "" {
		start = defaultQuietStart
	}
	end = strings.TrimSpace(m.data.QuietEnd)
	if end == "" {
		end = defaultQuietEnd
	}
	return m.data.QuietHoursEnabled, start, end, m.data.QuietWeekends
}

func (m *Monitor) isQuietNowLocked(now time.Time) bool {
	en, st, ed, wk := m.quietWindowLocked()
	return IsQuietHours(now, en, st, ed, wk)
}

// SetQuietHours updates Quiet Hours preferences atomically.
func (m *Monitor) SetQuietHours(enabled bool, startHHMM, endHHMM string, weekends bool) error {
	st, err := normalizeQuietClock(startHHMM, defaultQuietStart)
	if err != nil {
		return err
	}
	ed, err := normalizeQuietClock(endHHMM, defaultQuietEnd)
	if err != nil {
		return err
	}
	if st == ed && !weekends && enabled {
		return errors.New("开始时间与结束时间不能相同（除非开启周末全天免打扰）")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data.QuietHoursEnabled = enabled
	m.data.QuietStart = st
	m.data.QuietEnd = ed
	m.data.QuietWeekends = weekends
	return m.save()
}
