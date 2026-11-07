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

// TestWatcherState: ls, doctor and the start gate read the watcher from watch.beat by process
// identity, the lock it holds, its first pass and the age of its beat, taking no lock; a beat
// that names no executable is unreadable.
func TestWatcherState(t *testing.T) {
	t.Parallel()
	id := proc.Ident{PID: 7, Start: time.Unix(1700000000, 0).UTC(), Program: "munsu watch"}
	beatExe := Exe{Dev: 1, Ino: 2, Size: 3, MTime: 4}
	now := id.Start.Add(time.Hour)
	ready := Beat{Ident: id, Ready: now.Add(-time.Minute), Time: now.Add(-StaleAfter), Exe: beatExe}
	for _, tc := range []struct {
		name  string
		beat  any
		lock  bool
		got   proc.Ident
		err   error
		state string
	}{
		{"no beat", nil, true, id, nil, WatcherStopped},
		{"ready watcher", ready, true, id, nil, WatcherReady},
		{"watcher before its first loaded pass", Beat{Ident: id, Time: now, Exe: beatExe}, true, id, nil, WatcherStarting},
		{"beat older than StaleAfter", Beat{Ident: id, Ready: ready.Ready, Time: ready.Time.Add(-time.Second), Exe: beatExe}, true, id, nil, WatcherStale},
		{"watch.lock free", ready, false, id, nil, WatcherStopped},
		{"watcher process gone", ready, true, id, proc.ErrNoProcess, WatcherStopped},
		{"pid reused by a later process", ready, true, proc.Ident{PID: 7, Start: id.Start.Add(time.Second), Program: id.Program}, nil, WatcherStopped},
		{"pid reused by another program", ready, true, proc.Ident{PID: 7, Start: id.Start, Program: "vim"}, nil, WatcherStopped},
		{"process table unreadable", ready, true, id, errors.New("ps failed"), WatcherUnknown},
		{"beat unreadable", "ident: [\n", true, id, nil, WatcherUnknown},
		{"beat that names no executable", Beat{Ident: id, Ready: ready.Ready, Time: ready.Time}, true, id, nil, WatcherUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := store.Home{Root: t.TempDir()}
			switch b := tc.beat.(type) {
			case Beat:
				store.WriteYAML(h.Path("watch.beat"), b)
			case string:
				os.WriteFile(h.Path("watch.beat"), []byte(b), 0o600)
			}
			if tc.lock {
				lk, err := os.OpenFile(h.Path("watch.lock"), os.O_CREATE|os.O_RDWR, 0o600)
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
			if _, err := os.Lstat(h.Path("watch.lock")); !tc.lock && err == nil {
				t.Fatal("reading the state created watch.lock")
			}
		})
	}
}
