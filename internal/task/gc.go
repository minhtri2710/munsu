package task

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

func doneName(name string) (id string, sec int64, ok bool) {
	id, sec, ok = taskdir.ParseRecord(name)
	return id, sec, ok && checkID(id) == nil
}

// GC removes the tasks/.done dirs of tasks stopped more than older ago. It skips a pending or
// running apply, any name not of the form <id>.<UTC seconds> or whose task.yaml names another id,
// and links, and returns the task id of each record it removed, with its stop time where two
// share one, and how many of its lead mails were never acked; dry removes nothing.
func GC(e Env, older time.Duration, dry bool) ([]Gone, error) {
	dir := e.Home.Done()
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var gone []string
	unacked := map[string]int{}
	for _, d := range ents {
		id, sec, ok := doneName(d.Name())
		p, t := filepath.Join(dir, d.Name()), Task{}
		if !ok || !d.IsDir() || !time.Unix(sec, 0).Before(time.Now().Add(-older)) ||
			store.ReadYAML(taskdir.Dir(p).TaskYAML(), 1<<20, &t) != nil || t.ID != id {
			continue
		}
		if applyOf(p, nil) != noApply {
			continue
		}
		t.place = recordPlace(e, id, p)
		unacked[d.Name()] = len(t.UnackedMail("lead"))
		if !dry {
			if err := store.RemoveAll(e.Home.Tasks(), p); err != nil {
				return records(gone, unacked), fmt.Errorf("%w; check %s, then run munsu gc again", err, dir)
			}
		}
		gone = append(gone, d.Name())
	}
	return records(gone, unacked), err
}

// Gone is a task gc removed, or with --dry-run would remove, and the lead mail it held unacked.
type Gone struct {
	Task    string `json:"task"`
	Unacked int    `json:"unacked"`
}

// StoppedMail is each stopped task, newest record only, that holds unacked lead mail, by id. A
// record that cannot be read is left out: munsu ls <id> names its error.
func StoppedMail(e Env) (out []Gone) {
	ents, _ := os.ReadDir(e.Home.Done())
	seen := map[string]bool{}
	for _, d := range ents {
		id, _, ok := doneName(d.Name())
		if !ok || seen[id] {
			continue
		}
		seen[id] = true
		if r, err := Stopped(e, id); err == nil && r != nil {
			if n := len(r.UnackedMail("lead")); n > 0 {
				out = append(out, Gone{id, n})
			}
		}
	}
	return out
}

func records(names []string, unacked map[string]int) []Gone {
	n := map[string]int{}
	for _, name := range names {
		id, _, _ := doneName(name)
		n[id]++
	}
	var out []Gone
	for _, name := range names {
		id, sec, _ := doneName(name)
		if n[id] > 1 {
			id += " stopped " + time.Unix(sec, 0).UTC().Format(time.RFC3339)
		}
		out = append(out, Gone{id, unacked[name]})
	}
	return out
}
