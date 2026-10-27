package task

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/store"
)

// IsTask reports that tasks/<name> is a task: a name without a leading dot that is a real dir,
// not a link, holding task.yaml. A task.yaml that cannot be checked counts, so it stays loud.
func IsTask(h store.Home, name string) bool {
	if strings.HasPrefix(name, ".") {
		return false
	}
	if fi, err := os.Lstat(h.Path("tasks", name)); err != nil || !fi.IsDir() {
		return false
	}
	_, err := os.Lstat(h.Path("tasks", name, "task.yaml"))
	return !errors.Is(err, fs.ErrNotExist)
}

// Starting probes, without blocking, for the flock a start holds on tasks/<name> while it
// writes its task.
func Starting(h store.Home, name string) bool {
	return held(h.Path("tasks", name), syscall.O_DIRECTORY)
}

// Spawning probes, without blocking, for tasks/<name>/start.lock, which a start of task name
// holds while it spawns its seats; other holders of the task's flock never take it.
func Spawning(h store.Home, name string) bool {
	return held(h.Path("tasks", name, "start.lock"), 0)
}

func held(path string, flag int) bool {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|flag, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	return errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK)
}

// Strays lists, sorted, the names without a leading dot in tasks/ that are neither tasks nor
// held by a start.
func Strays(h store.Home) ([]string, error) {
	ents, err := os.ReadDir(h.Path("tasks"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var s []string
	for _, d := range ents {
		if !strings.HasPrefix(d.Name(), ".") && !IsTask(h, d.Name()) && !Starting(h, d.Name()) {
			s = append(s, d.Name())
		}
	}
	return s, err
}

// IsRefusal reports a refusal munsu wrote, whose text its inputs fix, unlike an I/O error's.
func IsRefusal(err error) bool {
	var r *refusal
	return errors.As(err, &r)
}

// BinaryVersion is a hash of the running executable, so any rebuild reads as a new version.
func BinaryVersion() string {
	bin, err := os.Executable()
	if err != nil {
		return ""
	}
	f, err := os.Open(bin)
	if err != nil {
		return ""
	}
	defer f.Close()
	sum := sha256.New()
	io.Copy(sum, f)
	return hex.EncodeToString(sum.Sum(nil)[:8])
}

// Beat is watch.beat: the watcher's identity, the binary version it started with and its last
// heartbeat.
type Beat struct {
	Ident   pane.Ident
	Version string
	Time    time.Time
}

func ReadBeat(h store.Home) (Beat, error) {
	var b Beat
	err := store.ReadYAML(h.Path("watch.beat"), 4<<10, &b)
	return b, err
}
