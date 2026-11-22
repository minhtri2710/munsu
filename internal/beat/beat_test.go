package beat

import (
	"errors"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
)

func TestWatcherState(t *testing.T) {
	t.Parallel()
	id := proc.Ident{PID: 7, Start: time.Unix(1700000000, 0).UTC(), Program: "munsu watch"}
	beatExe := Exe{Dev: 1, Ino: 2, Size: 3, MTime: 4}
	now := id.Start.Add(time.Hour)
	ready := Beat{Ident: id, Ready: now.Add(-time.Minute), Time: now.Add(-StaleAfter), Exe: beatExe}
	for _, tc := range []struct {
		name  string
		beat  any
		lock  string
		got   proc.Ident
		err   error
		state string
	}{
		{"no beat", nil, "held", id, nil, WatcherStopped},
		{"ready watcher", ready, "held", id, nil, WatcherReady},
		{"watcher before its first loaded pass", Beat{Ident: id, Time: now, Exe: beatExe}, "held", id, nil, WatcherStarting},
		{"beat older than StaleAfter", Beat{Ident: id, Ready: ready.Ready, Time: ready.Time.Add(-time.Second), Exe: beatExe}, "held", id, nil, WatcherStale},
		{"watch.lock free", ready, "", id, nil, WatcherStopped},
		{"watch.lock unprobeable", ready, "link", id, nil, WatcherUnknown},
		{"watcher process gone", ready, "held", id, proc.ErrNoProcess, WatcherStopped},
		{"pid reused by a later process", ready, "held", proc.Ident{PID: 7, Start: id.Start.Add(time.Second), Program: id.Program}, nil, WatcherStopped},
		{"pid reused by another program", ready, "held", proc.Ident{PID: 7, Start: id.Start, Program: "vim"}, nil, WatcherStopped},
		{"process table unreadable", ready, "held", id, errors.New("ps failed"), WatcherUnknown},
		{"beat unreadable", "ident: [\n", "held", id, nil, WatcherUnknown},
		{"beat that names no executable", Beat{Ident: id, Ready: ready.Ready, Time: ready.Time}, "held", id, nil, WatcherUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := store.Home{Root: t.TempDir()}
			var err error
			switch b := tc.beat.(type) {
			case Beat:
				err = store.WriteYAML(h.WatchBeat(), b)
			case string:
				err = os.WriteFile(h.WatchBeat(), []byte(b), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			switch tc.lock {
			case "link":
				if err := os.Symlink(h.WatchBeat(), h.WatchLock()); err != nil {
					t.Fatal(err)
				}
			case "held":
				lk, err := os.OpenFile(h.WatchLock(), os.O_CREATE|os.O_RDWR, 0o600)
				if err == nil {
					err = syscall.Flock(int(lk.Fd()), syscall.LOCK_EX)
				}
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { store.Unflock(lk) })
			}
			probe := func(int) (proc.Ident, error) { return tc.got, tc.err }
			if got, _ := Readiness(h, probe, now); got != tc.state {
				t.Fatalf("state %v, want %v", got, tc.state)
			}
			if _, err := os.Lstat(h.WatchLock()); tc.lock == "" && err == nil {
				t.Fatal("reading the state created watch.lock")
			}
		})
	}
}
