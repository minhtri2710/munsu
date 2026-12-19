package task

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

func doneName(name string) (id string, sec int64, ok bool) {
	id, sec, ok = taskdir.ParseRecord(name)
	return id, sec, ok && ValidateID(id) == nil
}

// trashSuffix names a record gc moved out of its listing before deleting it; no record name ends
// in it, so nothing reads the dir as a record.
const trashSuffix = ".gc"

// trashed is the task id of d when d is a <record>.gc dir an earlier gc moved aside.
func trashed(d fs.DirEntry) (id string, ok bool) {
	rec, ok := strings.CutSuffix(d.Name(), trashSuffix)
	id, _, ok2 := doneName(rec)
	return id, ok && ok2 && d.IsDir()
}

// The Note of a Removed for a trash dir an earlier gc left, which this gc finishes, with
// its count of unacked lead mails read or not.
const (
	leftoverNote   = "left by an earlier gc"
	unreadableNote = "left by an earlier gc; its task.yaml is gone"
)

// GC removes the tasks/.done dirs of tasks stopped more than older ago. It first finishes each
// <record>.gc dir an earlier gc moved aside and could not delete, of any age. It skips a running
// apply, any name not of the form <id>.<UTC seconds> or whose task.yaml names another id, and
// links, and returns the task id and stop time of each record it removed, and how many of its
// lead mails were never acked; dry removes nothing. A record holding a pending apply is returned
// as skipped. A record is moved to <record>.gc before it is deleted, so
// a failed move touches nothing. A failed delete leaves the record listed as removed, with the
// count read before the move, and gc goes on; the error it returns at the end names each dir to
// delete by hand. A record or leftover whose delete failed carries Left, the dir still on disk. A
// leftover whose task.yaml is gone has no count, and its Note says so.
func GC(e Env, older time.Duration, dry bool) (gone []Removed, skipped []Skipped, err error) {
	if e.Seat != "" {
		return nil, nil, &refusal.Refusal{
			Why:  fmt.Sprintf("only the lead runs gc, and %s/%s is a seat", e.Task, e.Seat),
			Step: "ask the lead to run munsu gc",
		}
	}
	dir := e.Home.Done()
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if !dry {
		lk, err := lockFile(e.Home.QueueLock())
		if err != nil {
			return nil, nil, err
		}
		defer store.Unflock(lk)
	}
	q, err := readQueue(e.Home)
	if err != nil {
		return nil, nil, err
	}
	referenced := map[TaskRef]bool{}
	for _, k := range q {
		referenced[TaskRef{k.ID, k.UUID}] = true
		for _, d := range k.After {
			referenced[d] = true
		}
	}
	var names, held, stuck []string
	unacked, why, note, left := map[string]*int{}, map[string]string{}, map[string]string{}, map[string]string{}
	count := func(t Task) *int {
		mail, err := t.UnackedMail(taskdir.Lead)
		if err != nil {
			return nil
		}
		return new(len(mail))
	}
	// remove deletes p, naming it in stuck when it cannot, and reports whether it did.
	remove := func(p string) bool {
		if err := store.RemoveAll(e.Home.Tasks(), p); err != nil {
			at, cause := p, err.Error()
			if pe := (*fs.PathError)(nil); errors.As(err, &pe) {
				cause = pe.Err.Error()
			}
			if q := refused(p); q != "" {
				at += ", at " + q
			}
			stuck = append(stuck, fmt.Sprintf("%s could not be deleted: %s", at, cause))
			return false
		}
		return true
	}
	for _, d := range ents {
		if isDoneMeta(d.Name()) {
			continue
		}
		id, ok := trashed(d)
		if !ok {
			continue
		}
		p := filepath.Join(dir, d.Name())
		if t, ok := readRecord(e, id, p); ok {
			unacked[d.Name()], note[d.Name()] = count(t), leftoverNote
		} else {
			note[d.Name()] = unreadableNote
		}
		if !dry {
			removeDoneIndex(e, id, strings.TrimSuffix(d.Name(), trashSuffix))
			if !remove(p) {
				left[d.Name()] = p
			}
		}
		names = append(names, d.Name())
	}
	for _, d := range ents {
		if isDoneMeta(d.Name()) {
			continue
		}
		id, sec, ok := doneName(d.Name())
		if !ok || !d.IsDir() || !time.Unix(sec, 0).Before(time.Now().Add(-older)) {
			continue
		}
		p := filepath.Join(dir, d.Name())
		t, ok := readRecord(e, id, p)
		if !ok {
			continue
		}
		if referenced[TaskRef{id, t.UUID}] {
			held, why[d.Name()] = append(held, d.Name()), "referenced by the task queue"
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
		unacked[d.Name()] = count(t)
		if !dry {
			trash := p + trashSuffix
			if err := store.Rename(e.Home.Tasks(), p, trash); err != nil {
				stuck = append(stuck, err.Error())
				break
			}
			removeDoneIndex(e, id, d.Name())
			if !remove(trash) {
				left[d.Name()] = trash
			}
		}
		names = append(names, d.Name())
	}
	if len(stuck) > 0 {
		err = &refusal.Refusal{Why: "gc did not finish: " + strings.Join(stuck, "; "), Step: "fix what it names, then run munsu gc again"}
	}
	return records(names, unacked, note, left), skip(held, why), err
}

// Removed is a task gc removed, or with --dry-run would remove, and the lead mail it held unacked,
// nil where that count cannot be read. Left is the dir of a record or leftover whose delete
// failed, which is still on disk.
type Removed struct {
	Task string `json:"task"`
	// At is the record's stop time, as ls prints it.
	At      string `json:"at"`
	Note    string `json:"note,omitempty"`
	Unacked *int   `json:"unacked"`
	Left    string `json:"left,omitempty"`
}

// Gone is a tasks/.done record that holds unacked lead mail: its task id, stop time as ls prints
// it, dir, and the count. Unreadable is why its lead inbox cannot be read, which may hold more.
type Gone struct {
	Task       string `json:"task"`
	At         string `json:"at"`
	Path       string `json:"path"`
	Unacked    int    `json:"unacked"`
	Unreadable string `json:"unreadable,omitempty"`
}

// refused is the first entry left under p in walk order after a failed delete, one that could not be
// deleted: an entry that cannot be read, a file or link, or an empty dir. It is "" when nothing is left.
func refused(p string) (at string) {
	filepath.WalkDir(p, func(q string, d fs.DirEntry, err error) error {
		if q == p {
			return nil
		}
		if err != nil || !d.IsDir() {
			at = q
			return fs.SkipAll
		}
		if es, err := os.ReadDir(q); err != nil || len(es) == 0 {
			at = q
			return fs.SkipAll
		}
		return nil
	})
	return at
}

// Skipped is a task gc left alone, why, and the step that lets a later gc remove it.
type Skipped struct {
	Task string `json:"task"`
	At   string `json:"at"`
	Why  string `json:"why"`
	Next string `json:"next"`
}

func skip(names []string, why map[string]string) []Skipped {
	var out []Skipped
	for _, name := range names {
		id, at := recordAt(name)
		out = append(out, Skipped{id, at, why[name], "munsu stop " + id})
	}
	return out
}

// recordAt is the task id and stop time, as ls prints it, of a record name or its trash name.
func recordAt(name string) (id, at string) {
	id, sec, _ := doneName(strings.TrimSuffix(name, trashSuffix))
	return id, time.Unix(sec, 0).UTC().Format(time.RFC3339)
}

// readRecord is the task of the tasks/.done dir p, read from its task.yaml alone, which must
// name task id. gc and StoppedMail count mail with it, so each sees the records the other does.
func readRecord(e Env, id, p string) (t Task, ok bool) {
	if store.ReadYAML(taskdir.Dir(p).TaskYAML(), 1<<20, &t) != nil || t.ID != id {
		return Task{}, false
	}
	t.place = recordPlace(e, id, p)
	return t, true
}

// StoppedMail is each tasks/.done record that holds unacked lead mail, or whose lead inbox
// cannot be read, of any age and whether or not its id is live again. A record whose task.yaml
// cannot be read, as gc reads it, is left out: munsu ls <id> names its error. Lead mail reads
// nothing of task.yaml, so only a record that may hold some has its task.yaml read. A
// tasks/.done that cannot be read is its error, never no records.
func StoppedMail(e Env) (out []Gone, err error) {
	if rt, rerr := openDoneRoot(e); rerr == nil {
		if doneIndexed(rt) {
			names, merr := readRootDirNames(rt, doneMailDir)
			if errors.Is(merr, fs.ErrNotExist) {
				rt.Close()
				return nil, nil
			}
			if merr == nil {
				for _, name := range names {
					id, _, ok := doneName(name)
					if !ok {
						continue
					}
					fi, lerr := rt.Lstat(name)
					if lerr != nil || !fi.IsDir() {
						_ = rt.Remove(filepath.Join(doneMailDir, name))
						continue
					}
					p := e.Home.Done(name)
					rec := Task{place: recordPlace(e, id, p)}
					mail, uerr := rec.UnackedMail(taskdir.Lead)
					if len(mail) == 0 && uerr == nil {
						_ = rt.Remove(filepath.Join(doneMailDir, name))
						continue
					}
					if _, ok := readRecord(e, id, p); ok {
						_, at := recordAt(name)
						g := Gone{Task: id, At: at, Path: p, Unacked: len(mail)}
						if uerr != nil {
							g.Unreadable = esc.OneLine(uerr.Error())
						}
						out = append(out, g)
					}
				}
				rt.Close()
				slices.SortFunc(out, func(a, b Gone) int { return strings.Compare(a.Path, b.Path) })
				return out, nil
			}
		}
		rt.Close()
	}
	f, err := os.Open(e.Home.Done())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		if isDoneMeta(name) {
			continue
		}
		id, _, ok := doneName(name)
		if !ok {
			continue
		}
		p := e.Home.Done(name)
		fi, err := os.Lstat(p)
		if err != nil || !fi.IsDir() {
			continue
		}
		rec := Task{place: recordPlace(e, id, p)}
		mail, err := rec.UnackedMail(taskdir.Lead)
		if len(mail) == 0 && err == nil {
			continue
		}
		if _, ok := readRecord(e, id, p); ok {
			_, at := recordAt(name)
			g := Gone{Task: id, At: at, Path: p, Unacked: len(mail)}
			if err != nil {
				g.Unreadable = esc.OneLine(err.Error())
			}
			out = append(out, g)
		}
	}
	slices.SortFunc(out, func(a, b Gone) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

func records(names []string, unacked map[string]*int, note, left map[string]string) []Removed {
	var out []Removed
	for _, name := range names {
		id, at := recordAt(name)
		out = append(out, Removed{id, at, note[name], unacked[name], left[name]})
	}
	return out
}
