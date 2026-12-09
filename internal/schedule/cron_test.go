package schedule

import (
	"testing"
	"time"
)

var (
	cronNext = []struct{ spec, after, want string }{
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
		{"0 0 29 2 *", "2025-03-01T00:00:00Z", "2028-02-29T00:00:00Z"},
		{"0 0 31 2 mon", "2026-01-31T00:00:00Z", "2026-02-02T00:00:00Z"},
		{"0 0 29 2 */7", "2004-02-29T00:00:00Z", "2032-02-29T00:00:00Z"},
		{"1,7,59 23 * * *", "2026-01-01T23:07:00Z", "2026-01-01T23:59:00Z"},
	}
	cronInvalid = []string{"", "@sometimes", "* * * *", "60 * * * *", "0 24 * * *", "0 0 0 * *", "0 0 * 13 *", "0 0 * * 8", "*/0 * * * *", "*/-1 * * * *", "1/2 * * * *", "5-2 * * * *", "* * * wat *", "* * * * sun-foo", "1,,2 * * * *", "1-2/3/4 * * * *", "0 0 31 2 *", "0 0 30 2 *", "0 0 31 4 *", "0 0 31 2 */7"}
)

func TestCron(t *testing.T) {
	local := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = local })
	for _, tt := range cronNext {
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
	for _, spec := range cronInvalid {
		t.Run("invalid "+spec, func(t *testing.T) {
			if _, err := Parse(spec); err == nil {
				t.Fatal("accepted invalid cron")
			}
		})
	}
	for _, tt := range []struct{ zone, spec, after, want string }{
		{"America/New_York", "30 2 * * *", "2026-03-08T01:59:00-05:00", "2026-03-09T02:30:00-04:00"},
		{"Europe/London", "0 9 * * *", "2026-03-28T09:00:00Z", "2026-03-29T09:00:00+01:00"},
		{"Europe/London", "0 9 * * *", "2026-10-24T09:00:00+01:00", "2026-10-25T09:00:00Z"},
		{"America/St_Johns", "30 1 * * *", "2010-03-13T23:30:00-03:30", "2010-03-14T01:30:00-02:30"},
	} {
		t.Run(tt.zone+tt.after, func(t *testing.T) {
			loc, err := time.LoadLocation(tt.zone)
			if err != nil {
				t.Fatal(err)
			}
			local := time.Local
			time.Local = loc
			t.Cleanup(func() { time.Local = local })
			c, err := Parse(tt.spec)
			if err != nil {
				t.Fatal(err)
			}
			after, err := time.Parse(time.RFC3339, tt.after)
			if err != nil {
				t.Fatal(err)
			}
			if got := c.Next(after); got.Format(time.RFC3339) != tt.want || got.Location() != loc {
				t.Fatalf("DST next=%s want=%s", got, tt.want)
			}
		})
	}
}

func FuzzParse(f *testing.F) {
	local := time.Local
	time.Local = time.UTC
	f.Cleanup(func() { time.Local = local })
	for _, tt := range cronNext {
		f.Add(tt.spec)
	}
	for _, spec := range cronInvalid {
		f.Add(spec)
	}
	f.Fuzz(func(t *testing.T, spec string) {
		c, err := Parse(spec)
		if err != nil {
			return
		}
		for _, at := range []string{"2026-12-09T12:34:56Z", "2028-02-29T23:59:00Z", "2099-12-31T23:59:59Z"} {
			after, _ := time.Parse(time.RFC3339, at)
			next := c.Next(after)
			if !next.After(after) {
				t.Fatalf("%q: Next(%s)=%s", spec, at, next)
			}
			if again := c.Next(next); !again.After(next) {
				t.Fatalf("%q: Next(%s)=%s", spec, next, again)
			}
		}
	})
}
