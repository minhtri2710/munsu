// Package beat reads a home's watcher: its watch.beat, its readiness, its cadence, the holder in
// watch.pid, and ExeOf, the executable identity the watcher writes into its beat.
package beat

import (
	"errors"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
)

// Beat is watch.beat: the watcher's identity, the service that runs it ("" when none does), the
// end of its first pass on a loaded config.yaml (zero before it), its last heartbeat and the
// executable it started from.
type Beat struct {
	Ident   proc.Ident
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
	err := store.ReadYAML(h.WatchBeat(), 4<<10, &b)
	if err == nil && b.Exe == (Exe{}) {
		err = errors.New("watch.beat names no executable")
	}
	return b, err
}

// Interval is how often a watcher beats, and polls the panes, as it beats.
const Interval = 30 * time.Second

// StaleAfter is how old a ready watcher's last beat may be: three beats.
const StaleAfter = 3 * Interval

// ServiceEnv names the service that runs a watcher, set in its env by that service.
const ServiceEnv = "MUNSU_SERVICE"

// Holder is the pid in watch.pid, which names the watcher that holds watch.lock.
func Holder(h store.Home) (int, bool) {
	b, _ := store.ReadNoFollow(h.WatchPID(), 64)
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	return pid, err == nil
}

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
func Readiness(h store.Home, probe func(pid int) (proc.Ident, error), now time.Time) (string, Beat) {
	b, err := ReadBeat(h)
	if errors.Is(err, fs.ErrNotExist) {
		return WatcherStopped, b
	} else if err != nil {
		return WatcherUnknown, b
	}
	got, err := probe(b.Ident.PID)
	switch {
	case errors.Is(err, proc.ErrNoProcess):
		return WatcherStopped, b
	case err != nil:
		return WatcherUnknown, b
	case !got.SameStart(b.Ident) || got.Program != b.Ident.Program || !store.Held(h.WatchLock(), 0):
		return WatcherStopped, b
	case b.Ready.IsZero():
		return WatcherStarting, b
	case now.Sub(b.Time) > StaleAfter:
		return WatcherStale, b
	}
	return WatcherReady, b
}
