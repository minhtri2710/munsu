package task

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// ParseDoneName is the task id and the stop time, in UTC seconds, that a tasks/.done record is named
// for; ok is false for a name no stop gives one.
func ParseDoneName(name string) (id string, sec int64, ok bool) {
	id, sec, ok = taskdir.ParseRecord(name)
	return id, sec, ok && ValidateID(id) == nil
}

// trashSuffix names a record gc moved out of its listing before deleting it; no record name ends
// in it, so nothing reads the dir as a record.
const trashSuffix = ".gc"

// The Note of a Removed for a trash dir an earlier gc left, which this gc finishes, with
// its count of unacked lead mails read or not.
const (
	leftoverNote   = "left by an earlier gc"
	unreadableNote = "left by an earlier gc; its task.yaml is gone"
)

// SetAsideDone moves a tasks/.done that has no index to the first free tasks/.done.unindexed or
// .done.unindexed.<n>, never onto an existing one, and returns where; the next stop makes a new
// one with its index. With an index, or no tasks/.done, it moves nothing and returns "". It runs
// under queue.lock, as gc does, and refuses while the stop apply of a record in it runs, a stop
// still in flight. A stop's own move refuses a tasks/.done with no index before it writes there.
func SetAsideDone(e Env) (string, error) {
	if e.Seat != "" {
		return "", &refusal.Refusal{
			Why:  fmt.Sprintf("only the lead runs gc, and %s/%s is a seat", e.Task, e.Seat),
			Step: "ask the lead to run munsu gc",
		}
	}
	lk, err := lockFile(e.Home.QueueLock())
	if err != nil {
		return "", err
	}
	defer store.Unflock(lk)
	rt, err := openDone(e)
	if rt != nil {
		rt.Close()
		return "", nil
	}
	if !errors.Is(err, errNoDoneIndex) {
		return "", err
	}
	ents, err := os.ReadDir(e.Home.Done())
	if err != nil {
		return "", err
	}
	for _, d := range ents {
		if _, _, ok := ParseDoneName(d.Name()); ok && d.IsDir() && applyOf(e.Home.Done(d.Name()), nil) == applyRunning {
			return "", &refusal.Refusal{
				Why:  fmt.Sprintf("the stop apply of %s runs, so %s is not moved aside", e.Home.Done(d.Name()), e.Home.Done()),
				Step: "run munsu gc again once it ends",
			}
		}
	}
	for n := 1; ; n++ {
		dest := e.Home.Tasks(".done.unindexed")
		if n > 1 {
			dest += "." + strconv.Itoa(n)
		}
		if _, err := os.Lstat(dest); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if err := store.Rename(e.Home.Tasks(), e.Home.Done(), dest); err != nil {
			return "", err
		}
		return dest, nil
	}
}

// GC removes the tasks/.done dirs of tasks stopped more than older ago. It first finishes each
// <record>.gc dir an earlier gc moved aside and could not delete, of any age. It skips a running
// apply, any name not of the form <id>.<UTC seconds> or whose task.yaml names another id, and
// links, and returns the task id and stop time of each record it removed, and how many of its
// lead mails were never acked; dry removes nothing. A record holding a pending apply is returned
// as skipped. A record is moved to <record>.gc before it is deleted, so
// a failed move touches nothing. A failed delete leaves the record listed as removed, with the
// count read before the move, and gc goes on; the error it returns at the end names each dir to
// delete by hand. A record or leftover whose delete failed carries Left, the dir still on disk. A
// leftover whose task.yaml is gone has no count, and its Note says so. A formula run reads how it
// ended from its tasks' records, so they stay as long as it does, unless it is one of runs, which
// this gc removes too.
func GC(e Env, older time.Duration, dry bool, runs ...string) (gone []Removed, skipped []Skipped, err error) {
	if e.Seat != "" {
		return nil, nil, &refusal.Refusal{
			Why:  fmt.Sprintf("only the lead runs gc, and %s/%s is a seat", e.Task, e.Seat),
			Step: "ask the lead to run munsu gc",
		}
	}
	dir := e.Home.Done()
	if !dry {
		lk, err := lockFile(e.Home.QueueLock())
		if err != nil {
			return nil, nil, err
		}
		defer store.Unflock(lk)
	}
	recs, err := doneAll(e)
	if err != nil {
		return nil, nil, err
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
	// A leftover is still listed: its record's entries go once its dir does. Its name is then
	// free for a stop of the id, so the loop below passes over it.
	leftovers := map[string]bool{}
	for _, r := range recs {
		name := r.Name + trashSuffix
		p := filepath.Join(dir, name)
		if fi, err := os.Lstat(p); err != nil || !fi.IsDir() {
			continue
		}
		leftovers[r.Name] = true
		if t, ok := readRecord(e, r.ID, p); ok {
			unacked[name], note[name] = count(t), leftoverNote
		} else {
			note[name] = unreadableNote
		}
		if !dry {
			if remove(p) {
				removeDoneIndex(e, r.ID, r.Name)
			} else {
				left[name] = p
			}
		}
		names = append(names, name)
	}
	for _, r := range recs {
		p := filepath.Join(dir, r.Name)
		if fi, err := os.Lstat(p); leftovers[r.Name] || err != nil || !fi.IsDir() || !r.At.Before(time.Now().Add(-older)) {
			continue
		}
		t, ok := readRecord(e, r.ID, p)
		if !ok {
			continue
		}
		if run, _, ok := strings.Cut(t.Workflow, "/"); ok && !slices.Contains(runs, run) {
			if _, err := os.Lstat(e.Home.FormulaRuns(run, "run.yaml")); !errors.Is(err, fs.ErrNotExist) {
				continue
			}
		}
		if referenced[TaskRef{r.ID, t.UUID}] {
			held, why[r.Name] = append(held, r.Name), "referenced by the task queue"
			continue
		}
		switch applyOf(p, nil) {
		case applyRunning:
			continue
		case applyPending:
			pa, _ := readPending(p)
			held, why[r.Name] = append(held, r.Name), "its stop apply of "+strings.Join(pa.Plugins, ", ")+" is pending"
			continue
		}
		// A running delivery hook holds the record's dir flock (deliverDone, RetryDelivery).
		recLock, lerr := store.LockFile(syscall.LOCK_EX|syscall.LOCK_NB, func() (*os.File, error) {
			return os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
		})
		if errors.Is(lerr, syscall.EWOULDBLOCK) || errors.Is(lerr, fs.ErrNotExist) {
			continue
		}
		if lerr != nil {
			stuck = append(stuck, lerr.Error())
			continue
		}
		unacked[r.Name] = count(t)
		for _, c := range t.scopes(e, nil) {
			if c.applies(&t, r.At) {
				note[r.Name] = "removing this record releases spend counted by the " + c.Scope + " budget"
				break
			}
		}
		if dry {
			store.Unflock(recLock)
		} else {
			trash := p + trashSuffix
			rerr := store.Rename(e.Home.Tasks(), p, trash)
			store.Unflock(recLock)
			if rerr != nil {
				stuck = append(stuck, rerr.Error())
				break
			}
			if remove(trash) {
				removeDoneIndex(e, r.ID, r.Name)
			} else {
				left[r.Name] = trash
			}
		}
		names = append(names, r.Name)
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
// it, uuid, dir, and the count. Unreadable is why its lead inbox cannot be read, which may hold more.
type Gone struct {
	Task       string `json:"task"`
	At         string `json:"at"`
	UUID       string `json:"uuid"`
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
	id, sec, _ := ParseDoneName(strings.TrimSuffix(name, trashSuffix))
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
	mails := map[string][]string{}
	errs := map[string]error{}
	names, err := doneListed(e, doneMailDir, func(name string) bool {
		id, _, _ := ParseDoneName(name)
		rec := Task{place: recordPlace(e, id, e.Home.Done(name))}
		mails[name], errs[name] = rec.UnackedMail(taskdir.Lead)
		return len(mails[name]) > 0 || errs[name] != nil
	})
	for _, name := range names {
		id, _, _ := ParseDoneName(name)
		p := e.Home.Done(name)
		mail, uerr := mails[name], errs[name]
		if t, ok := readRecord(e, id, p); ok {
			_, at := recordAt(name)
			g := Gone{Task: id, At: at, UUID: t.UUID, Path: p, Unacked: len(mail)}
			if uerr != nil {
				g.Unreadable = esc.OneLine(uerr.Error())
			}
			out = append(out, g)
		}
	}
	slices.SortFunc(out, func(a, b Gone) int { return strings.Compare(a.Path, b.Path) })
	return out, err
}

func records(names []string, unacked map[string]*int, note, left map[string]string) []Removed {
	var out []Removed
	for _, name := range names {
		id, at := recordAt(name)
		out = append(out, Removed{id, at, note[name], unacked[name], left[name]})
	}
	return out
}
