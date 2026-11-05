package task

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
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
	if fi, err := os.Lstat(TaskDir(h, name)); err != nil || !fi.IsDir() {
		return false
	}
	_, err := os.Lstat(filepath.Join(TaskDir(h, name), "task.yaml"))
	return !errors.Is(err, fs.ErrNotExist)
}

// Starting probes, without blocking, for the flock a start holds on tasks/<name> while it
// writes its task.
func Starting(h store.Home, name string) bool {
	return held(TaskDir(h, name), syscall.O_DIRECTORY)
}

// Spawning probes, without blocking, for tasks/<name>/start.lock, which a start of task name
// holds while it spawns its seats; other holders of the task's flock never take it.
func Spawning(h store.Home, name string) bool {
	return held(filepath.Join(TaskDir(h, name), "start.lock"), 0)
}

func held(path string, flag int) bool {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|flag, 0)
	if err != nil {
		return false
	}
	defer store.Unflock(f)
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
