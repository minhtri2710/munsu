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
	prepare := func(w *watcher) {
		w.jobs = &pool{slots: make(chan struct{}, workers), queue: map[string][]func(){}}
		w.busy = map[key]bool{}
	}
	for _, tt := range []struct {
		name                                                               string
		paused, live, fail, first, blocked, concurrent, newer, force, next bool
		startingAge                                                        time.Duration
		calls                                                              int
	}{
		{name: "due", calls: 1}, {name: "paused", paused: true}, {name: "live", live: true}, {name: "failure", fail: true, calls: 1}, {name: "first seen", first: true},
		{name: "blocked start", blocked: true, calls: 1},
		{name: "forced run during start", blocked: true, concurrent: true, force: true, calls: 1},
		{name: "next window during start", blocked: true, concurrent: true, next: true, calls: 1},
		{name: "fresh marker", startingAge: 14 * time.Minute},
		{name: "stale marker", startingAge: 15 * time.Minute, calls: 1},
		{name: "pass during start", blocked: true, concurrent: true, calls: 1},
		{name: "newer outcome during start", blocked: true, concurrent: true, newer: true, calls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := store.Home{Root: t.TempDir()}
			if err := os.MkdirAll(h.Schedules(), 0o700); err != nil {
				t.Fatal(err)
			}
			now := time.Date(2026, 1, 2, 9, 0, 0, 0, time.Local)
			spec := schedule.Spec{Name: "daily", Cron: "@daily", Project: "app", Brief: "review", Paused: tt.paused}
			if tt.next {
				spec.Cron = "* * * * *"
			}
			if err := store.WriteYAML(h.Schedules("daily.yaml"), spec); err != nil {
				t.Fatal(err)
			}
			if !tt.first {
				initial := schedule.State{FirstSeen: now.AddDate(0, 0, -10), LastTask: "previous"}
				if tt.startingAge > 0 {
					initial.Starting = now.Add(-tt.startingAge)
				}
				if err := store.WriteYAML(h.Schedules("daily.state.yaml"), initial); err != nil {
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
			nowCalls := 0
			started, release := make(chan struct{}), make(chan struct{})
			var logs []string
			w := &watcher{ctx: context.Background(), e: task.Env{Home: h}, sys: &sys{now: func() time.Time { nowCalls++; return now }, startSchedule: func(_ context.Context, s schedule.Spec, id string) error {
				calls++
				if tt.blocked {
					close(started)
					<-release
				}
				if s.Project != "app" || id != "daily.20260102-0900" {
					t.Fatalf("start %v %s", s, id)
				}
				if tt.fail {
					return errors.New("start failed")
				}
				return nil
			}}, log: func(s string) { logs = append(logs, s) }}
			prepare(w)
			w.schedules()
			if tt.blocked {
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					t.Fatal("start did not run")
				}
				if !w.mu.TryLock() {
					close(release)
					w.jobs.Wait()
					t.Fatal("start holds watcher mutex")
				}
				w.mu.Unlock()
				if tt.concurrent {
					passed := make(chan struct{})
					replayed := false
					secondNow := now
					if tt.next {
						secondNow = now.Add(time.Minute)
					}
					var second schedule.State
					var secondErr error
					go func() {
						engine := schedule.Engine{Home: h, Now: func() time.Time { return secondNow }, Live: func(string) bool { return false }, Start: func(context.Context, schedule.Spec, string) error {
							replayed = true
							return errors.New("unexpected replay")
						}}
						if tt.force || tt.next {
							second, secondErr = engine.Fire(context.Background(), "daily", tt.force)
						} else {
							engine.Pass(context.Background())
						}
						close(passed)
					}()
					select {
					case <-passed:
					case <-time.After(5 * time.Second):
						close(release)
						w.jobs.Wait()
						<-passed
						t.Fatal("pass blocked on a starting Fire")
					}
					if replayed {
						t.Error("pass replayed the claimed window")
					}
					if (tt.force || tt.next) && (secondErr != nil || !second.Skipped || !strings.Contains(second.LastError, "live")) {
						t.Errorf("in-flight Fire did not skip: %+v %v", second, secondErr)
					}
					claimed, err := schedule.ReadState(h, "daily", now)
					if err != nil || !claimed.LastFire.Equal(secondNow) || claimed.LastTask != "daily.20260102-0900" || !claimed.Starting.Equal(now) {
						t.Errorf("claim not persisted before start: %+v %v", claimed, err)
					}
					if tt.newer {
						lock, err := store.LockDir(h.Schedules())
						if err != nil {
							t.Fatal(err)
						}
						claimed.LastFire, claimed.LastError = now.Add(time.Minute), "newer outcome"
						claimed.Starting = now.Add(time.Minute)
						err = store.WriteYAML(h.Schedules("daily.state.yaml"), claimed)
						lock.Unlock()
						if err != nil {
							t.Error(err)
						}
					}
				}
			} else {
				w.jobs.Wait()
			}
			w.schedules()
			if tt.blocked {
				close(release)
			}
			w.jobs.Wait()
			if tt.blocked && nowCalls != 1 {
				t.Fatalf("schedule passes stacked: %d", nowCalls)
			}
			if calls != tt.calls {
				t.Fatalf("calls=%d want=%d", calls, tt.calls)
			}
			st, err := schedule.ReadState(h, "daily", now)
			if err != nil {
				t.Fatal(err)
			}
			wantLast := now
			if tt.next {
				wantLast = now.Add(time.Minute)
			}
			if tt.newer {
				wantLast = now.Add(time.Minute)
				if st.LastError != "newer outcome" {
					t.Errorf("newer outcome overwritten: %+v", st)
				}
			}
			if !tt.paused && !tt.first && !st.LastFire.Equal(wantLast) {
				t.Fatalf("last fire=%s", st.LastFire)
			}
			fresh := tt.startingAge > 0 && tt.startingAge < 15*time.Minute
			if st.Skipped != (tt.live || fresh || tt.force || tt.next) {
				t.Fatalf("skipped=%t", st.Skipped)
			}
			wantStarting := time.Time{}
			if fresh {
				wantStarting = now.Add(-tt.startingAge)
			}
			if tt.newer {
				wantStarting = now.Add(time.Minute)
			}
			if !st.Starting.Equal(wantStarting) {
				t.Fatalf("starting=%s want=%s", st.Starting, wantStarting)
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
		prepare(w)
		w.schedules()
		w.jobs.Wait()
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
		prepare(w)
		w.schedules()
		w.jobs.Wait()
		if len(logs) != 1 || !strings.Contains(logs[0], "cron") {
			t.Fatalf("logs=%v", logs)
		}
	})
}
