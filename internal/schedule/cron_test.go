package schedule

import (
	"testing"
	"time"
)

func TestCron(t *testing.T) {
	for _, tt := range []struct{ spec, after, want string }{
		{"* * * * *", "2026-12-31T23:59:30Z", "2027-01-01T00:00:00Z"},
		{"@hourly", "2026-01-31T23:01:00Z", "2026-02-01T00:00:00Z"},
		{"@daily", "2026-12-31T01:00:00Z", "2027-01-01T00:00:00Z"},
		{"@weekly", "2026-01-03T12:00:00Z", "2026-01-04T00:00:00Z"},
		{"@monthly", "2026-01-31T12:00:00Z", "2026-02-01T00:00:00Z"},
		{"@yearly", "2026-01-01T00:00:00Z", "2027-01-01T00:00:00Z"},
		{"*/15 9-17/2 * JAN,MAR mon-fri", "2026-01-02T09:00:00Z", "2026-01-02T09:15:00Z"},
		{"0 0 1 * mon", "2026-01-01T00:00:00Z", "2026-01-05T00:00:00Z"},
		{"0 0 1 * mon", "2026-01-31T00:00:00Z", "2026-02-01T00:00:00Z"},
		{"0 0 * * 7", "2026-01-03T00:00:00Z", "2026-01-04T00:00:00Z"},
		{"0 0 29 feb *", "2025-03-01T00:00:00Z", "2028-02-29T00:00:00Z"},
		{"1,7,59 23 * * *", "2026-01-01T23:07:00Z", "2026-01-01T23:59:00Z"},
	} {
		t.Run(tt.spec+tt.after, func(t *testing.T) {
			c, err := Parse(tt.spec)
			if err != nil {
				t.Fatal(err)
			}
			after, _ := time.Parse(time.RFC3339, tt.after)
			if got := c.Next(after).Format(time.RFC3339); got != tt.want {
				t.Fatalf("next=%s want=%s", got, tt.want)
			}
		})
	}
	for _, spec := range []string{"", "@sometimes", "* * * *", "60 * * * *", "0 24 * * *", "0 0 0 * *", "0 0 * 13 *", "0 0 * * 8", "*/0 * * * *", "*/-1 * * * *", "1/2 * * * *", "5-2 * * * *", "* * * wat *", "* * * * sun-foo", "1,,2 * * * *", "1-2/3/4 * * * *"} {
		t.Run("invalid "+spec, func(t *testing.T) {
			if _, err := Parse(spec); err == nil {
				t.Fatal("accepted invalid cron")
			}
		})
	}
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	c, _ := Parse("30 2 * * *")
	if got := c.Next(time.Date(2026, 3, 8, 1, 59, 0, 0, loc)); got.Day() != 9 || got.Hour() != 2 || got.Location() != loc {
		t.Fatalf("DST next=%s", got)
	}
}
