package schedule

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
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
}
