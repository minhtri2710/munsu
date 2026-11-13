package task

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/refusal"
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

// What ends the name of a Gone for a trash dir an earlier gc left, which this gc finishes, with
// its count of unacked lead mails read or not.
const (
	leftoverNote   = " (left by an earlier gc)"
	unreadableNote = " (left by an earlier gc; its task.yaml is gone, so its unacked lead mail count cannot be read)"
)

// GC removes the tasks/.done dirs of tasks stopped more than older ago. It first finishes each
// <record>.gc dir an earlier gc moved aside and could not delete, of any age. It skips a running
// apply, any name not of the form <id>.<UTC seconds> or whose task.yaml names another id, and
// links, and returns the task id of each record it removed, with its stop time where two share
// one, and how many of its lead mails were never acked; dry removes nothing. A record holding a
// pending apply is returned as skipped. A record is moved to <record>.gc before it is deleted, so
// a failed move touches nothing. A failed delete leaves the record listed as removed, with the
// count read before the move, and gc goes on; the error it returns at the end names each dir to
// delete by hand. A leftover whose delete fails is not listed. A leftover whose task.yaml is
// gone has its count unreadable, and its name says so.
func GC(e Env, older time.Duration, dry bool) (gone []Gone, skipped []Skipped, err error) {
	dir := e.Home.Done()
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	var names, held, stuck []string
	unacked, why, note := map[string]int{}, map[string]string{}, map[string]string{}
	// remove deletes p, naming it in stuck when it cannot, and reports whether it did.
	remove := func(p string) bool {
		if err := store.RemoveAll(e.Home.Tasks(), p); err != nil {
			stuck = append(stuck, fmt.Sprintf("%s could not be deleted: %v", p, err))
			return false
		}
		return true
	}
	for _, d := range ents {
		rec, ok := strings.CutSuffix(d.Name(), trashSuffix)
		id, _, ok2 := doneName(rec)
		if !ok || !ok2 || !d.IsDir() {
			continue
		}
		p, t := filepath.Join(dir, d.Name()), Task{}
		if store.ReadYAML(taskdir.Dir(p).TaskYAML(), 1<<20, &t) == nil && t.ID == id {
			t.place = recordPlace(e, id, p)
			unacked[d.Name()], note[d.Name()] = len(t.UnackedMail("lead")), leftoverNote
		} else {
			note[d.Name()] = unreadableNote
		}
		if dry || remove(p) {
			names = append(names, d.Name())
		}
	}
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
				stuck = append(stuck, err.Error())
				break
			}
			remove(trash)
		}
		names = append(names, d.Name())
	}
	if len(stuck) > 0 {
		err = &refusal.Refusal{Why: "gc did not finish: " + strings.Join(stuck, "; "), Step: "fix what it names, then run munsu gc again"}
	}
	return records(names, unacked, note), skip(held, why), err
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

func records(names []string, unacked map[string]int, note map[string]string) []Gone {
	var out []Gone
	for i, label := range labels(names) {
		out = append(out, Gone{label + note[names[i]], unacked[names[i]]})
	}
	return out
}

// labels is the task id of each record name, with its stop time where two names share one id.
func labels(names []string) []string {
	n := map[string]int{}
	for _, name := range names {
		id, _, _ := doneName(strings.TrimSuffix(name, trashSuffix))
		n[id]++
	}
	var out []string
	for _, name := range names {
		id, sec, _ := doneName(strings.TrimSuffix(name, trashSuffix))
		if n[id] > 1 {
			id += " stopped " + time.Unix(sec, 0).UTC().Format(time.RFC3339)
		}
		out = append(out, id)
	}
	return out
}
