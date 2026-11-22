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

// starting probes, without blocking, for the flock a start holds on tasks/<name> while it
// writes its task. An entry that is not a real dir is no start's.
func starting(h store.Home, name string) (bool, error) {
	held, err := store.Held(h.Tasks(name), syscall.O_DIRECTORY)
	if errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
		return false, nil
	}
	return held, err
}

// Claimed probes, without blocking, for seat's marker in task name, which a spawn holds from before
// the seat's state exists until it returns, as a crash drops it too.
func Claimed(h store.Home, name, seat string) (bool, error) {
	return store.Held(placeOf(h, name).dir.Spawning(seat), 0)
}

// strays lists, sorted, the names without a leading dot in tasks/ that are neither tasks nor
// held by a start.
func strays(h store.Home) ([]string, error) {
	ents, err := os.ReadDir(h.Tasks())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var s []string
	for _, d := range ents {
		if strings.HasPrefix(d.Name(), ".") || IsTask(h, d.Name()) {
			continue
		}
		if held, serr := starting(h, d.Name()); serr != nil {
			return nil, serr
		} else if !held {
			s = append(s, d.Name())
		}
	}
	return s, err
}
