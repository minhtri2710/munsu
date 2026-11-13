package task

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

func doneName(name string) (id string, sec int64, ok bool) {
	id, sec, ok = taskdir.ParseRecord(name)
	return id, sec, ok && checkID(id) == nil
}

// trashSuffix names a record gc moved out of its listing before deleting it; no record name ends
// in it, so nothing reads the dir as a record.
const trashSuffix = ".gc"

// GC removes the tasks/.done dirs of tasks stopped more than older ago. It skips a running apply,
// any name not of the form <id>.<UTC seconds> or whose task.yaml names another id, and links, and
// returns the task id of each record it removed, with its stop time where two share one, and how
// many of its lead mails were never acked; dry removes nothing. A record holding a pending apply
// is returned as skipped. A record is first moved to <record>.gc, so a failed move touches
// nothing and is the error; a failed delete after it leaves the record removed and its leftover
// dir named in warns.
func GC(e Env, older time.Duration, dry bool) (gone []Gone, skipped []Skipped, warns []string, err error) {
	dir := e.Home.Done()
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil, nil
	}
	var names, held []string
	unacked, why := map[string]int{}, map[string]string{}
	for _, d := range ents {
		id, sec, ok := doneName(d.Name())
		p, t := filepath.Join(dir, d.Name()), Task{}
		if !ok || !d.IsDir() || !time.Unix(sec, 0).Before(time.Now().Add(-older)) ||
			store.ReadYAML(taskdir.Dir(p).TaskYAML(), 1<<20, &t) != nil || t.ID != id {
			continue
		}
		switch applyOf(p, nil) {
		case applyRunning:
			continue
		case applyPending:
			pa, _ := readPending(p)
			held, why[d.Name()] = append(held, d.Name()), "its stop apply of "+strings.Join(pa.Plugins, ", ")+" is pending"
			continue
		}
		t.place = recordPlace(e, id, p)
		unacked[d.Name()] = len(t.UnackedMail("lead"))
		if !dry {
			trash := p + trashSuffix
			if err := store.Rename(e.Home.Tasks(), p, trash); err != nil {
				return records(names, unacked), skip(held, why), warns, fmt.Errorf("%w; check %s, then run munsu gc again", err, dir)
			}
			if err := store.RemoveAll(e.Home.Tasks(), trash); err != nil {
				warns = append(warns, fmt.Sprintf("%s was removed from the list, but its dir %s could not be deleted: %v; delete %s by hand", d.Name(), trash, err, trash))
			}
		}
		names = append(names, d.Name())
	}
	return records(names, unacked), skip(held, why), warns, nil
}

// Gone is a task gc removed, or with --dry-run would remove, and the lead mail it held unacked.
type Gone struct {
	Task    string `json:"task"`
	Unacked int    `json:"unacked"`
}

// Skipped is a task gc left alone, why, and the step that lets a later gc remove it.
type Skipped struct {
	Task string `json:"task"`
	Why  string `json:"why"`
	Next string `json:"next"`
}

func skip(names []string, why map[string]string) []Skipped {
	var out []Skipped
	for i, label := range labels(names) {
		id, _, _ := doneName(names[i])
		out = append(out, Skipped{label, why[names[i]], "munsu stop " + id})
	}
	return out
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
	var out []Gone
	for i, label := range labels(names) {
		out = append(out, Gone{label, unacked[names[i]]})
	}
	return out
}

// labels is the task id of each record name, with its stop time where two names share one id.
func labels(names []string) []string {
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
