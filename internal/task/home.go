package task

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"syscall"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// IsTask reports that tasks/<name> is a task: a name without a leading dot that is a real dir,
// not a link, holding task.yaml. A task.yaml that cannot be checked counts, so it stays loud.
func IsTask(h store.Home, name string) bool {
	if strings.HasPrefix(name, ".") {
		return false
	}
	if fi, err := os.Lstat(h.Tasks(name)); err != nil || !fi.IsDir() {
		return false
	}
	_, err := os.Lstat(taskdir.Dir(h.Tasks(name)).TaskYAML())
	return !errors.Is(err, fs.ErrNotExist)
}

// Starting probes, without blocking, for the flock a start holds on tasks/<name> while it
// writes its task.
func Starting(h store.Home, name string) bool {
	return store.Held(h.Tasks(name), syscall.O_DIRECTORY)
}

// Spawning probes, without blocking, for tasks/<name>/start.lock, which a start of task name
// holds while it spawns its seats; other holders of the task's flock never take it.
func Spawning(h store.Home, name string) bool {
	return store.Held(taskdir.Dir(h.Tasks(name)).StartLock(), 0)
}

// Strays lists, sorted, the names without a leading dot in tasks/ that are neither tasks nor
// held by a start.
func Strays(h store.Home) ([]string, error) {
	ents, err := os.ReadDir(h.Tasks())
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
