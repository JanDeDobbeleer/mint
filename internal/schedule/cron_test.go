package schedule

import (
	"testing"
	"time"
)

func TestCronRangesWeekdayAndDSTGap(t *testing.T) {
	cron, err := Parse("30 2 * * *", "Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	next, err := cron.Next(time.Date(2026, 3, 28, 2, 0, 0, 0, time.UTC))
	if err != nil || !next.Equal(time.Date(2026, 3, 30, 0, 30, 0, 0, time.UTC)) {
		t.Fatal("nonexistent local DST time was scheduled")
	}
	cron, err = Parse("*/15 9-17 * * 1-5", "UTC")
	if err != nil || !cron.Match(time.Date(2026, 6, 1, 9, 15, 0, 0, time.UTC)) ||
		cron.Match(time.Date(2026, 6, 6, 9, 15, 0, 0, time.UTC)) {
		t.Fatal("cron step, range or weekday was misinterpreted")
	}
	for _, expression := range []string{"*/0 * * * *", "60 * * * *", "* * 32 * *", "* * * 13 *", "* * * * 8", "0 0 * *"} {
		if _, err := Parse(expression, "UTC"); err == nil {
			t.Fatal("invalid cron expression was accepted")
		}
	}
}
