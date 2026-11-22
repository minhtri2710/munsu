package watch

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/schedule"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

func TestSchedules(t *testing.T) {
	for _, tt := range []struct {
		name                      string
		paused, live, fail, first bool
		calls                     int
	}{
		{name: "due", calls: 1}, {name: "paused", paused: true}, {name: "live", live: true}, {name: "failure", fail: true, calls: 1}, {name: "first seen", first: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := store.Home{Root: t.TempDir()}
			if err := os.MkdirAll(h.Schedules(), 0o700); err != nil {
				t.Fatal(err)
			}
			now := time.Date(2026, 1, 2, 9, 0, 0, 0, time.Local)
			spec := schedule.Spec{Name: "daily", Cron: "@daily", Project: "app", Brief: "review", Paused: tt.paused}
			if err := store.WriteYAML(h.Schedules("daily.yaml"), spec); err != nil {
				t.Fatal(err)
			}
			if !tt.first {
				if err := store.WriteYAML(h.Schedules("daily.state.yaml"), schedule.State{FirstSeen: now.AddDate(0, 0, -10), LastTask: "previous"}); err != nil {
					t.Fatal(err)
				}
			}
			if tt.live {
				if err := os.MkdirAll(h.Tasks("previous"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := store.WriteYAML(h.Tasks("previous", "task.yaml"), task.Task{ID: "previous"}); err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			var logs []string
			w := &watcher{ctx: context.Background(), e: task.Env{Home: h}, sys: &sys{now: func() time.Time { return now }, startSchedule: func(_ context.Context, s schedule.Spec, id string) error {
				calls++
				if s.Project != "app" || id != "daily.20260102-0900" {
					t.Fatalf("start %v %s", s, id)
				}
				if tt.fail {
					return errors.New("start failed")
				}
				return nil
			}}, log: func(s string) { logs = append(logs, s) }}
			w.schedules()
			w.schedules()
			if calls != tt.calls {
				t.Fatalf("calls=%d want=%d", calls, tt.calls)
			}
			st, err := schedule.ReadState(h, "daily", now)
			if err != nil {
				t.Fatal(err)
			}
			if !tt.paused && !tt.first && !st.LastFire.Equal(now) {
				t.Fatalf("last fire=%s", st.LastFire)
			}
			if st.Skipped != tt.live {
				t.Fatalf("skipped=%t", st.Skipped)
			}
			if tt.fail && !strings.Contains(st.LastError, "start failed") {
				t.Fatalf("error=%s", st.LastError)
			}
			if (tt.calls > 0 || tt.live) && len(logs) == 0 {
				t.Fatal("missing outcome log")
			}
		})
	}
	t.Run("empty", func(t *testing.T) {
		w := &watcher{ctx: context.Background(), e: task.Env{Home: store.Home{Root: t.TempDir()}}, sys: &sys{now: time.Now}, log: func(s string) { t.Error(s) }}
		w.schedules()
	})
	t.Run("invalid", func(t *testing.T) {
		h := store.Home{Root: t.TempDir()}
		if err := os.MkdirAll(h.Schedules(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := store.WriteYAML(h.Schedules("bad.yaml"), schedule.Spec{Name: "bad", Cron: "wrong"}); err != nil {
			t.Fatal(err)
		}
		var logs []string
		w := &watcher{ctx: context.Background(), e: task.Env{Home: h}, sys: &sys{now: time.Now}, log: func(s string) { logs = append(logs, s) }}
		w.schedules()
		if len(logs) != 1 || !strings.Contains(logs[0], "cron") {
			t.Fatalf("logs=%v", logs)
		}
	})
}
