package tui

import (
	"testing"
	"time"
)

func TestUsageRangeStartsAtLocalMidnight(t *testing.T) {
	for _, tt := range []struct{ zone, now, want string }{
		{"UTC", "2026-09-20 00:00", "2026-09-14 00:00"},
		{"UTC", "2026-09-20 12:00", "2026-09-14 00:00"},
		{"UTC", "2026-03-03 23:59", "2026-02-25 00:00"},               // over a month boundary
		{"Europe/Prague", "2026-03-30 12:00", "2026-03-24 00:00"},     // clocks went forward
		{"Europe/Prague", "2026-10-26 12:00", "2026-10-20 00:00"},     // clocks went back
		{"America/Sao_Paulo", "2018-11-10 12:00", "2018-11-04 01:00"}, // that day began at 01:00
	} {
		zone, err := time.LoadLocation(tt.zone)
		if err != nil {
			t.Skip(err)
		}
		now, err := time.ParseInLocation("2006-01-02 15:04", tt.now, zone)
		if err != nil {
			t.Fatal(err)
		}
		if got := usageRangeLast7.since(now).Format("2006-01-02 15:04"); got != tt.want {
			t.Errorf("%s in %s: from %s, want %s", tt.now, tt.zone, got, tt.want)
		}
	}
}
