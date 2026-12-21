package schedule

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

// TestFire: a schedule that is not due writes its state only when it has none yet; a due one
// whose state is removed while it starts does not write it back.
func TestFire(t *testing.T) {
	for _, tt := range []struct {
		name    string
		initial string
		removed bool
	}{
		{"first seen", "", false},
		{"seen before", "first_seen: 2026-01-02T08:00:00Z\nlast_fire: 0001-01-01T00:00:00Z\nlast_task: \"\"\nlast_error: \"\"\nskipped: false\n# kept\n", false},
		{"removed while it starts", "first_seen: 2026-01-01T08:00:00Z\n", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := store.Home{Root: t.TempDir()}
			if err := os.MkdirAll(h.Schedules(), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := store.WriteYAML(h.Schedules("daily.yaml"), Spec{Name: "daily", Cron: "@daily", Project: "app", Brief: "x"}); err != nil {
				t.Fatal(err)
			}
			path := h.Schedules("daily.state.yaml")
			if tt.initial != "" {
				if err := os.WriteFile(path, []byte(tt.initial), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
			e := Engine{Home: h, Now: func() time.Time { return now }, Live: func(string) bool { return false }, Start: func(context.Context, Spec, string) error {
				if !tt.removed {
					t.Fatal("not-due schedule started")
				}
				return os.Remove(path)
			}}
			if _, err := e.Fire(context.Background(), "daily", false); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(path); tt.removed {
				if !os.IsNotExist(err) {
					t.Fatalf("state written back after its removal: %v", err)
				}
				return
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if tt.initial != "" && string(got) != tt.initial || tt.initial == "" && !strings.Contains(string(got), "first_seen: 2026-01-02T09:00:00Z") {
				t.Fatalf("state %q", got)
			}
		})
	}
	t.Run("concurrent skip during start does not double-log or alter starter state", func(t *testing.T) {
		h := store.Home{Root: t.TempDir()}
		if err := os.MkdirAll(h.Schedules(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := store.WriteYAML(h.Schedules("min.yaml"), Spec{Name: "min", Cron: "* * * * *", Project: "app", Brief: "x"}); err != nil {
			t.Fatal(err)
		}
		t1 := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
		t2 := t1.Add(time.Minute)
		if err := store.WriteYAML(h.Schedules("min.state.yaml"), State{FirstSeen: t1.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		var logs []string
		e1 := Engine{Home: h, Now: func() time.Time { return t1 }, Live: func(string) bool { return false }, Log: func(s string) { logs = append(logs, s) }}
		e1.Start = func(ctx context.Context, _ Spec, _ string) error {
			e2 := Engine{Home: h, Now: func() time.Time { return t2 }, Live: func(string) bool { return false }, Log: func(s string) { logs = append(logs, s) }}
			st2, err := e2.Fire(ctx, "min", false)
			if err != nil || !st2.Skipped {
				t.Fatalf("concurrent Fire = (%+v, %v), want skipped", st2, err)
			}
			return nil
		}
		st1, err := e1.Fire(context.Background(), "min", false)
		if err != nil || st1.Skipped {
			t.Fatalf("starter Fire = (%+v, %v), want Skipped=false", st1, err)
		}
		if skips := strings.Count(strings.Join(logs, "\n"), "skipped=true"); skips != 1 {
			t.Fatalf("skip logged %d times in %v, want 1", skips, logs)
		}
		persisted, err := ReadState(h, "min", t2)
		if err != nil || !persisted.Starting.IsZero() || !persisted.Skipped {
			t.Fatalf("persisted state = (%+v, %v), want Starting cleared and Skipped kept", persisted, err)
		}
	})
	t.Run("same-minute forced reruns and DST fallback produce distinct valid task ids", func(t *testing.T) {
		h := store.Home{Root: t.TempDir()}
		if err := os.MkdirAll(h.Schedules(), 0o700); err != nil {
			t.Fatal(err)
		}
		longName := strings.Repeat("a", 26)
		for _, name := range []string{"daily", longName} {
			if err := store.WriteYAML(h.Schedules(name+".yaml"), Spec{Name: name, Cron: "@hourly", Project: "app", Brief: "x"}); err != nil {
				t.Fatal(err)
			}
		}
		// Three forced runs in the same minute for both a normal name and a 26-char max-length name.
		now := time.Date(2026, 1, 2, 9, 0, 10, 0, time.UTC)
		for _, tc := range []struct {
			name string
			want []string
		}{
			{"daily", []string{"daily.20260102-0900", "daily.20260102-0900.2", "daily.20260102-0900.3"}},
			{longName, []string{longName + ".20260102-0900", longName + ".260102-0900.2", longName + ".260102-0900.3"}},
		} {
			var got []string
			e := Engine{
				Home: h,
				Now:  func() time.Time { return now },
				Live: func(string) bool { return false },
				Start: func(_ context.Context, _ Spec, id string) error {
					if err := task.ValidateID(id); err != nil {
						t.Errorf("invalid task id %q: %v", id, err)
					}
					got = append(got, id)
					return nil
				},
			}
			for range tc.want {
				if _, err := e.Fire(context.Background(), tc.name, true); err != nil {
					t.Fatalf("Fire(%s): %v", tc.name, err)
				}
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("%s ids = %v, want %v", tc.name, got, tc.want)
			}
		}
		// DST fall-back repeated local hour: two distinct instants format to the same YYYYMMDD-HHMM.
		ny, err := time.LoadLocation("America/New_York")
		if err != nil {
			t.Fatal(err)
		}
		// 2026-11-01 01:30 EDT (05:30Z) and 01:30 EST (06:30Z).
		first := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC).In(ny)
		second := first.Add(time.Hour)
		if first.Format("20060102-1504") != second.Format("20060102-1504") {
			t.Fatalf("expected repeated local wall time, got %s vs %s", first, second)
		}
		var dstIDs []string
		for _, at := range []time.Time{first, second} {
			e := Engine{
				Home:  h,
				Now:   func() time.Time { return at },
				Live:  func(string) bool { return false },
				Start: func(_ context.Context, _ Spec, id string) error { dstIDs = append(dstIDs, id); return nil },
			}
			if _, err := e.Fire(context.Background(), "daily", true); err != nil {
				t.Fatalf("DST Fire(%s): %v", at, err)
			}
		}
		if len(dstIDs) != 2 || dstIDs[0] != "daily.20261101-0130" || dstIDs[1] != "daily.20261101-0130.2" {
			t.Fatalf("DST ids = %v, want [daily.20261101-0130 daily.20261101-0130.2]", dstIDs)
		}
	})
	t.Run("List degrades per entry on corrupt state file", func(t *testing.T) {
		h := store.Home{Root: t.TempDir()}
		if err := os.MkdirAll(h.Schedules(), 0o700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"broken", "healthy"} {
			if err := store.WriteYAML(h.Schedules(name+".yaml"), Spec{Name: name, Cron: "@daily", Project: "app", Brief: "x"}); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(h.Schedules("broken.state.yaml"), []byte("first_seen: [not-a-time\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
		entries, err := List(h, now)
		if err != nil {
			t.Fatalf("List() returned error %v, want per-entry degradation", err)
		}
		if len(entries) != 2 {
			t.Fatalf("len(entries) = %d, want 2 (%+v)", len(entries), entries)
		}
		if entries[0].Name != "broken" || entries[0].Error == "" || !entries[0].Next.IsZero() || entries[0].Project != "app" {
			t.Fatalf("broken entry = %+v, want Spec preserved, Error set, Next zero", entries[0])
		}
		if entries[1].Name != "healthy" || entries[1].Error != "" || entries[1].Next.IsZero() {
			t.Fatalf("healthy entry = %+v, want healthy entry with Next set", entries[1])
		}
	})
}
