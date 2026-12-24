package schedule

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/refusal"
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
			if _, err := e.Fire(context.Background(), "daily", false, nil); err != nil {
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
	for _, change := range []string{"unchanged", "changed", "re-added", "already fired", "no state", "broken edited", "broken unchanged"} {
		t.Run(change, func(t *testing.T) {
			h := store.Home{Root: t.TempDir()}
			s := Spec{Name: "daily", Cron: "@daily", Project: "app", Brief: "x"}
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			add := func() {
				t.Helper()
				must(os.MkdirAll(h.Schedules(), 0o700))
				must(store.WriteYAML(h.Schedules("daily.yaml"), s))
				must(store.WriteYAML(h.Schedules("daily.state.yaml"), State{FirstSeen: time.Now()}))
			}
			add()
			if change == "no state" {
				must(os.Remove(h.Schedules("daily.state.yaml")))
			}
			if strings.HasPrefix(change, "broken") {
				must(os.WriteFile(h.Schedules("daily.yaml"), []byte("["), 0600))
			}
			entries, err := List(h, time.Now())
			must(err)
			shown := entries[0].Version
			var starts atomic.Int32
			e := Engine{Home: h, Now: time.Now, Live: func(string) bool { return false }, Start: func(context.Context, Spec, string) error { starts.Add(1); return nil }}
			fire := func() error { _, err := e.Fire(t.Context(), s.Name, true, &shown); return err }
			stale := func(err error) {
				t.Helper()
				var r *refusal.Refusal
				if !errors.As(err, &r) || r.Step == "" || !strings.Contains(r.Why, "changed") {
					t.Fatalf("want stale refusal, got %v", err)
				}
			}
			switch change {
			case "changed":
				must(Pause(h, s.Name, &shown))
			case "re-added":
				must(Remove(h, s.Name, &shown))
				add()
			case "already fired":
				must(fire())
			case "broken edited":
				must(os.WriteFile(h.Schedules("daily.yaml"), []byte("[["), 0600))
			case "broken unchanged":
				must(Remove(h, s.Name, &shown))
				return
			default:
				results := make(chan error, 2)
				for range 2 {
					go func() { results <- fire() }()
				}
				first, second := <-results, <-results
				if first != nil {
					first, second = second, first
				}
				must(first)
				stale(second)
				if starts.Load() != 1 {
					t.Fatalf("starts = %d", starts.Load())
				}
				return
			}
			stale(fire())
			stale(Resume(h, s.Name, &shown))
			stale(Remove(h, s.Name, &shown))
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
			st2, err := e2.Fire(ctx, "min", false, nil)
			if err != nil || !st2.Skipped {
				t.Fatalf("concurrent Fire = (%+v, %v), want skipped", st2, err)
			}
			return nil
		}
		st1, err := e1.Fire(context.Background(), "min", false, nil)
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
		fitRerun := strings.Repeat("a", 24)  // 24 + 14 + 2 = 40 (nearest valid same-minute rerun)
		overRerun := strings.Repeat("a", 25) // 25 + 14 + 2 = 41 (refuses same-minute rerun; never trims)
		fitFold := strings.Repeat("b", 25)   // 25 + 15 = 40 (nearest valid DST repeated hour)
		overFold := strings.Repeat("b", 26)  // 26 + 15 = 41 (refuses DST repeated hour; never trims)
		for _, name := range []string{"daily", fitRerun, overRerun, fitFold, overFold} {
			if err := store.WriteYAML(h.Schedules(name+".yaml"), Spec{Name: name, Cron: "@hourly", Project: "app", Brief: "x"}); err != nil {
				t.Fatal(err)
			}
		}
		// Forced runs in the same minute: normal name advances .2/.3; 24-char fits .2; 25-char fails closed without trimming.
		now := time.Date(2026, 1, 2, 9, 0, 10, 0, time.UTC)
		for _, tc := range []struct {
			name    string
			fires   int
			want    []string
			wantErr bool
		}{
			{"daily", 3, []string{"daily.20260102-0900", "daily.20260102-0900.2", "daily.20260102-0900.3"}, false},
			{fitRerun, 2, []string{fitRerun + ".20260102-0900", fitRerun + ".20260102-0900.2"}, false},
			{overRerun, 2, []string{overRerun + ".20260102-0900"}, true},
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
			var lastErr error
			for range tc.fires {
				_, lastErr = e.Fire(context.Background(), tc.name, true, nil)
			}
			if (lastErr != nil) != tc.wantErr {
				t.Fatalf("Fire(%s) err = %v, wantErr = %t", tc.name, lastErr, tc.wantErr)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("%s ids = %v, want %v", tc.name, got, tc.want)
			}
			if tc.wantErr {
				st, err := ReadState(h, tc.name, now)
				if err != nil || st.LastTask != tc.want[0] || st.LastError == "" {
					t.Fatalf("%s state after refused rerun = (%+v, %v), want LastTask=%q and LastError set", tc.name, st, err, tc.want[0])
				}
			}
		}
		// DST fall-back repeated local hour: non-adjacent fires across the repeated hour
		// (01:00 EDT -> 01:30 EDT -> 01:00 EST -> 01:30 EST) and the nearest non-repeated
		// hour (02:00 EST) produce distinct valid ids; 25-char fits "r" (40 chars), 26-char fails closed.
		ny, err := time.LoadLocation("America/New_York")
		if err != nil {
			t.Fatal(err)
		}
		t0100EDT := time.Date(2026, 11, 1, 5, 0, 0, 0, time.UTC).In(ny)
		t0130EDT := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC).In(ny)
		t0100EST := time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC).In(ny)
		t0100EST2 := time.Date(2026, 11, 1, 6, 0, 30, 0, time.UTC).In(ny)
		t0130EST := time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC).In(ny)
		t0200EST := time.Date(2026, 11, 1, 7, 0, 0, 0, time.UTC).In(ny)
		for _, tc := range []struct {
			name    string
			at      []time.Time
			want    []string
			wantErr bool
		}{
			{
				name: "daily",
				at:   []time.Time{t0100EDT, t0130EDT, t0100EST, t0100EST2, t0130EST, t0200EST},
				want: []string{
					"daily.20261101-0100",
					"daily.20261101-0130",
					"daily.20261101-0100r",
					"daily.20261101-0100r.2",
					"daily.20261101-0130r",
					"daily.20261101-0200",
				},
			},
			{
				name: fitFold,
				at:   []time.Time{t0100EDT, t0100EST, t0200EST},
				want: []string{fitFold + ".20261101-0100", fitFold + ".20261101-0100r", fitFold + ".20261101-0200"},
			},
			{
				name:    overFold,
				at:      []time.Time{t0100EDT, t0100EST},
				want:    []string{overFold + ".20261101-0100"},
				wantErr: true,
			},
		} {
			var got []string
			seen := map[string]bool{}
			var lastErr error
			for _, at := range tc.at {
				e := Engine{
					Home: h,
					Now:  func() time.Time { return at },
					Live: func(string) bool { return false },
					Start: func(_ context.Context, _ Spec, id string) error {
						if err := task.ValidateID(id); err != nil {
							t.Errorf("invalid task id %q: %v", id, err)
						}
						if seen[id] {
							t.Errorf("duplicate task id %q at %s", id, at)
						}
						seen[id] = true
						got = append(got, id)
						return nil
					},
				}
				_, lastErr = e.Fire(context.Background(), tc.name, true, nil)
			}
			if (lastErr != nil) != tc.wantErr {
				t.Fatalf("DST Fire(%s) err = %v, wantErr = %t", tc.name, lastErr, tc.wantErr)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("DST %s ids = %v, want %v", tc.name, got, tc.want)
			}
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
