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
	// Hosts is what the watcher's own process last found of each pane host a project uses.
	Hosts map[string]Host `yaml:",omitempty"`
}

// Host is a pane host as the watcher found it at At: reached, or why not and the step.
type Host struct {
	At        time.Time
	Why, Step string `yaml:",omitempty"`
}

// Host is what b says of pane host name; ok is false, so nothing is known, when b has no result
// for it or an old one.
func (b Beat) Host(name string, now time.Time) (h Host, ok bool) {
	h, ok = b.Hosts[name]
	return h, ok && now.Sub(h.At) <= StaleAfter
}

// Exe is an executable file's identity: a file moved over it has another inode, and one
// rewritten in place another size or mtime.
type Exe struct {
	Dev, Ino uint64
	Size     int64
	MTime    int64
}

func ExeOf(path string) (Exe, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return Exe{}, err
	}
	st := fi.Sys().(*syscall.Stat_t)
	return Exe{Dev: uint64(st.Dev), Ino: st.Ino, Size: fi.Size(), MTime: fi.ModTime().UnixNano()}, nil
}

func ReadBeat(h store.Home) (Beat, error) {
	var b Beat
	err := store.ReadYAML(h.WatchBeat(), 4<<10, &b)
	if err == nil && b.Exe == (Exe{}) {
		err = errors.New("watch.beat names no executable")
	}
	return b, err
}

const Interval = 30 * time.Second

const StaleAfter = 3 * Interval

// ServiceEnv names the service that runs a watcher, set in its env by that service.
const ServiceEnv = "MUNSU_SERVICE"

// Holder is the pid in watch.pid, which names the watcher that holds watch.lock; ok is false
// when it names none. err is a watch.pid that exists and cannot be read.
func Holder(h store.Home) (pid int, ok bool, err error) {
	b, err := store.ReadNoFollow(h.WatchPID(), 64)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	pid, perr := strconv.Atoi(strings.TrimSpace(string(b)))
	return pid, perr == nil, err
}

const (
	WatcherReady    = "ready"
	WatcherStarting = "starting"
	WatcherStale    = "stale"
	WatcherStopped  = "stopped"
	WatcherUnknown  = "unknown"
)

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
	case !got.SameStart(b.Ident) || got.Program != b.Ident.Program:
		return WatcherStopped, b
	}
	if held, err := store.Held(h.WatchLock(), 0); err != nil {
		return WatcherUnknown, b
	} else if !held {
		return WatcherStopped, b
	}
	switch {
	case b.Ready.IsZero():
		return WatcherStarting, b
	case now.Sub(b.Time) > StaleAfter:
		return WatcherStale, b
	}
	return WatcherReady, b
}
