package task

import (
	"context"
	"path/filepath"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

type dirWatch struct{ in *store.Inotify }

// openDirWatch watches the entries of each of dirs, or of its parent for one that does not exist
// yet. It returns nil without inotify or when it can watch none, and wait then is a short sleep.
func openDirWatch(dirs []string) *dirWatch {
	in, err := store.NewInotify()
	if err != nil {
		return nil
	}
	const mask = syscall.IN_CREATE | syscall.IN_DELETE | syscall.IN_MOVED_FROM | syscall.IN_MOVED_TO | syscall.IN_ATTRIB |
		syscall.IN_DELETE_SELF | syscall.IN_MOVE_SELF | syscall.IN_ONLYDIR
	some := false
	for _, d := range dirs {
		some = in.Add(d, mask) == nil || in.Add(filepath.Dir(d), mask) == nil || some
	}
	if !some {
		in.Close()
		return nil
	}
	return &dirWatch{in}
}

func (w *dirWatch) wait(maxWait time.Duration) {
	switch {
	case maxWait <= 0:
	case w == nil:
		time.Sleep(min(maxWait, 25*time.Millisecond))
	default:
		w.in.Wait(context.Background(), maxWait)
	}
}

func (w *dirWatch) close() {
	if w != nil {
		w.in.Close()
	}
}
