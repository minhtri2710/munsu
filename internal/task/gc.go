package task

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

// doneName splits a tasks/.done entry named <id>.<UTC seconds>.
func doneName(name string) (id string, sec int64, ok bool) {
	i := strings.LastIndex(name, ".")
	if i < 0 || strings.Trim(name[i+1:], "0123456789") != "" {
		return "", 0, false
	}
	sec, err := strconv.ParseInt(name[i+1:], 10, 64)
	return name[:i], sec, err == nil && checkID(name[:i]) == nil
}

// GC removes the tasks/.done dirs of tasks stopped more than older ago. It skips a pending or
// running apply, any name not of the form <id>.<UTC seconds> or whose task.yaml names another id,
// and links, and returns the task id of each record it removed, with its stop time where two
// share one; dry removes nothing.
func GC(e Env, older time.Duration, dry bool) ([]string, error) {
	dir := e.Home.Path("tasks", ".done")
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var gone []string
	for _, d := range ents {
		id, sec, ok := doneName(d.Name())
		p, t := filepath.Join(dir, d.Name()), Task{}
		if !ok || !d.IsDir() || !time.Unix(sec, 0).Before(time.Now().Add(-older)) ||
			store.ReadYAML(filepath.Join(p, "task.yaml"), 1<<20, &t) != nil || t.ID != id {
			continue
		}
		if applyOf(p, nil) != noApply {
			continue
		}
		if !dry {
			if err := store.RemoveAll(e.Home.Path("tasks"), p); err != nil {
				return records(gone), fmt.Errorf("%w; check %s, then run munsu gc again", err, dir)
			}
		}
		gone = append(gone, d.Name())
	}
	return records(gone), err
}

// records names each tasks/.done entry in names by its task id, adding its stop time where
// two share one.
func records(names []string) []string {
	n := map[string]int{}
	for _, name := range names {
		id, _, _ := doneName(name)
		n[id]++
	}
	var out []string
	for _, name := range names {
		id, sec, _ := doneName(name)
		if n[id] > 1 {
			id += " stopped " + time.Unix(sec, 0).UTC().Format(time.RFC3339)
		}
		out = append(out, id)
	}
	return out
}
