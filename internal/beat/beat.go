// Package beat reads a home's watcher: its watch.beat and its readiness, with ServiceStep and
// InstallStep, the step for a watcher that is not ready, and ExeOf, the executable identity the
// watcher writes into its beat.
package beat

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/store"
)

// Beat is watch.beat: the watcher's identity, the service that runs it ("" when none does), the
// end of its first pass on a loaded config.yaml (zero before it), its last heartbeat and the
// executable it started from.
type Beat struct {
	Ident   pane.Ident
	Service string
	Ready   time.Time
	Time    time.Time
	Exe     Exe
}

// Exe is an executable file's identity: a file moved over it has another inode, and one
// rewritten in place another size or mtime.
type Exe struct {
	Dev, Ino uint64
	Size     int64
	MTime    int64
}

// ExeOf is the identity of the file at path.
func ExeOf(path string) (Exe, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return Exe{}, err
	}
	st := fi.Sys().(*syscall.Stat_t)
	return Exe{Dev: uint64(st.Dev), Ino: st.Ino, Size: fi.Size(), MTime: fi.ModTime().UnixNano()}, nil
}

// ReadBeat reads watch.beat; one without its executable reads as unreadable.
func ReadBeat(h store.Home) (Beat, error) {
	var b Beat
	err := store.ReadYAML(h.Path("watch.beat"), 4<<10, &b)
	if err == nil && b.Exe == (Exe{}) {
		err = errors.New("watch.beat names no executable")
	}
	return b, err
}

// StaleAfter is how old a ready watcher's last beat may be: three pane polls.
const StaleAfter = 90 * time.Second

// The states of a home's watcher.
const (
	WatcherReady    = "ready"
	WatcherStarting = "starting"
	WatcherStale    = "stale"
	WatcherStopped  = "stopped"
	WatcherUnknown  = "unknown"
)

// Readiness judges the home's watcher at now from watch.beat and watch.lock and takes no lock. It
// is stopped when no beat names a process that the process-identity rule proves while watch.lock is
// held, unknown when the beat or the process cannot be read, starting before its first pass on a
// loaded config.yaml, stale when its last beat is older than StaleAfter, else ready.
func Readiness(h store.Home, probe func(pid int) (pane.Ident, error), now time.Time) (string, Beat) {
	b, err := ReadBeat(h)
	if errors.Is(err, fs.ErrNotExist) {
		return WatcherStopped, b
	} else if err != nil {
		return WatcherUnknown, b
	}
	got, err := probe(b.Ident.PID)
	switch {
	case errors.Is(err, pane.ErrNoProcess):
		return WatcherStopped, b
	case err != nil:
		return WatcherUnknown, b
	case !got.SameStart(b.Ident) || got.Program != b.Ident.Program || !store.Held(h.Path("watch.lock"), 0):
		return WatcherStopped, b
	case b.Ready.IsZero():
		return WatcherStarting, b
	case now.Sub(b.Time) > StaleAfter:
		return WatcherStale, b
	}
	return WatcherReady, b
}

// ServiceStep is the step for a watcher in state that is not ready: a registered service is
// restarted, which loads the registration as it is and so keeps the servers it was installed
// with, where install would write the caller's env over it. A stale watcher with no registration,
// which install could never replace while it holds watch.lock, is ended by its pid first, by the
// caller, since munsu signals no watcher, and a stopped process takes a TERM only once
// continued; any other is installed. With no registration, a foreground munsu watch is named too.
func ServiceStep(state string, pid int, registered bool) string {
	if registered {
		return "munsu service restart"
	}
	if state == WatcherStale {
		return fmt.Sprintf("end watcher pid %d yourself with kill -CONT %[1]d && kill %[1]d, then %s", pid, InstallStep)
	}
	return InstallStep
}

// InstallStep is the step for a home with no registration: install installs the service with the
// real user's manager whatever HOME is, so a foreground munsu watch is named too.
const InstallStep = "munsu service install, or munsu watch in the foreground where no user manager should run it"
