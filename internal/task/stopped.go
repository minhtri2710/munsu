package task

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// StopReason is what stopped a task, which its tasks/.done record keeps in Dir.StopReason: one of
// the constants, a managed stop's request and requesting seat, or ByPlugin's.
type StopReason string

const (
	StopCommand StopReason = "stop"
	StopDiscard StopReason = "discard"
	StopCouncil StopReason = "council"
	StopParent  StopReason = "parent"
	// StopReplaced ends an attempt of a formula step for the next one: the task is not done.
	StopReplaced StopReason = "replaced"
)

const (
	requestWhy = "request "
	pluginWhy  = "plugin %q %q"
)

func stopRequest(seat string) StopReason { return StopReason(requestWhy + seat) }

// ByPlugin is StopOpts.By for a stop that plugin's command asked for with then: stop.
func ByPlugin(plugin, command string) StopReason {
	return StopReason(fmt.Sprintf(pluginWhy, plugin, command))
}

// whys are the ls texts of the constant stop reasons.
var whys = map[StopReason]string{
	StopCommand:  "stopped with munsu stop",
	StopDiscard:  "stopped with munsu stop --discard",
	StopCouncil:  "council concluded; its notice was read",
	StopReplaced: "stopped for a new attempt of its formula step",
	StopParent:   "stopped with its parent task, munsu stop <parent> --children stop",
}

func (r StopReason) write(dir taskdir.Dir) error {
	return dir.WriteFile(dir.StopReason(), []byte(r+"\n"), 0o600)
}

func readReason(dir taskdir.Dir) StopReason {
	why, _, _ := store.ReadPrefixNoFollow(dir.StopReason(), 4<<10)
	return StopReason(strings.TrimSpace(string(why)))
}

// Text is the ls text of r for a task whose parent link is parent.
func (r StopReason) Text(parent string) string {
	// A command too long for the 4 KiB read leaves its quote open, so only the plugin scans.
	var name, command string
	switch n, _ := fmt.Sscanf(string(r), pluginWhy, &name, &command); n {
	case 1:
		return esc.OneLine("stopped by plugin " + name)
	case 2:
		return esc.OneLine(fmt.Sprintf("stopped by plugin %s after munsu %s", name, command))
	}
	if seat, ok := strings.CutPrefix(string(r), requestWhy); ok {
		return esc.OneLine("stopped at the request of seat " + seat)
	}
	pid, _, _ := strings.Cut(parent, "/")
	return strings.ReplaceAll(whys[r], "<parent>", pid)
}

// Record is the newest tasks/.done entry of a stopped task. Why is empty for a record with no
// Dir.StopReason file.
type Record struct {
	*Task
	At     time.Time
	Older  []DoneRecord
	Why    string
	Reason StopReason
}

// DoneRecord is a tasks/.done record of an id: when it stopped and where its state is kept.
type DoneRecord struct {
	At  time.Time
	Dir string
}

// Records are the tasks/.done records of id, newest first, read from its tasks/.done/.by-id/<id>
// entries alone. The id is matched whole: a.b.<seconds> is not a's. An entry whose record is
// not there is skipped and kept: a stop writes it before its move.
func Records(e Env, id string) ([]DoneRecord, error) {
	if ValidateID(id) != nil {
		return nil, nil
	}
	rt, err := openDone(e)
	if rt == nil {
		return nil, err
	}
	defer rt.Close()
	names, err := readRootDirNames(rt, filepath.Join(doneByIDDir, id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var recs []DoneRecord
	for _, name := range names {
		rid, sec, ok := ParseDoneName(name)
		if !ok || rid != id || !doneDir(rt, name) {
			continue
		}
		recs = append(recs, DoneRecord{time.Unix(sec, 0).UTC(), e.Home.Done(name)})
	}
	slices.SortFunc(recs, func(x, y DoneRecord) int { return y.At.Compare(x.At) })
	return recs, nil
}

// The sparse index under tasks/.done/, the one way its records are looked up: .by-id/<id>/<rec>
// lists every record, .mail/, .hooks/ and .pending-apply/ those that may hold unacked lead
// mail, notice hooks or a pending apply. Each name is dot-prefixed, so no record is named so.
const (
	doneByIDDir         = ".by-id"
	doneMailDir         = ".mail"
	doneHooksDir        = ".hooks"
	donePendingApplyDir = ".pending-apply"
)

var doneIndexDirs = []string{doneByIDDir, doneMailDir, doneHooksDir, donePendingApplyDir}

// errNoDoneIndex is the cause of noDoneIndex's refusal, which SetAsideDone acts on.
var errNoDoneIndex = errors.New("tasks/.done has no index")

// noDoneIndex is the refusal of a tasks/.done that has no index, as one made before it had.
func noDoneIndex(e Env) error {
	return &refusal.Refusal{
		Why:   fmt.Sprintf("%s has no index (%s/), so its stopped tasks cannot be read", e.Home.Done(), doneByIDDir),
		Step:  "run munsu gc, which moves it aside; the next stop starts a new one",
		Cause: errNoDoneIndex,
	}
}

// openDone opens tasks/.done/, a real dir, as an os.Root confined under tasks/: nil and no error
// when there is none, so no task has stopped, and noDoneIndex when it has no index.
func openDone(e Env) (*os.Root, error) {
	fi, err := os.Lstat(e.Home.Done())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, err
	case fi.Mode()&fs.ModeSymlink != 0:
		return nil, fmt.Errorf("%s is a link, so not provably inside %s", e.Home.Done(), e.Home.Tasks())
	case !fi.IsDir():
		return nil, &fs.PathError{Op: "open", Path: e.Home.Done(), Err: syscall.ENOTDIR}
	}
	tasks, err := os.OpenRoot(e.Home.Tasks())
	if err != nil {
		return nil, err
	}
	defer tasks.Close()
	rt, err := tasks.OpenRoot(".done")
	if err != nil {
		return nil, err
	}
	if fi, err := rt.Lstat(doneByIDDir); err != nil || !fi.IsDir() {
		rt.Close()
		if err == nil || errors.Is(err, fs.ErrNotExist) {
			return nil, noDoneIndex(e)
		}
		return nil, err
	}
	return rt, nil
}

// ensureDone opens tasks/.done/, first making it with its index when there is none: the dirs are
// made and fsynced in a dot-named dir that is then renamed into place, so no tasks/.done is
// ever without its index. A rename that loses to another stop's opens that one.
func ensureDone(e Env) (*os.Root, error) {
	if rt, err := openDone(e); rt != nil || err != nil {
		return rt, err
	}
	if err := os.MkdirAll(e.Home.Tasks(), 0o700); err != nil {
		return nil, err
	}
	tasks, err := os.OpenRoot(e.Home.Tasks())
	if err != nil {
		return nil, err
	}
	defer tasks.Close()
	tmp := ".done.new." + NewUUID()
	err = tasks.Mkdir(tmp, 0o700)
	for _, sub := range doneIndexDirs {
		err = cmp.Or(err, tasks.Mkdir(filepath.Join(tmp, sub), 0o700))
	}
	if err == nil {
		store.SyncDir(filepath.Join(e.Home.Tasks(), tmp))
		err = store.RenameAt(tasks, tmp, ".done")
	}
	if err != nil {
		_ = tasks.RemoveAll(tmp)
		if rt, oerr := openDone(e); rt != nil {
			return rt, nil
		} else if oerr != nil {
			return nil, oerr
		}
		return nil, err
	}
	return openDone(e)
}

// doneDir reports whether name is a record dir in rt, tasks/.done/.
func doneDir(rt *os.Root, name string) bool {
	fi, err := rt.Lstat(name)
	return err == nil && fi.IsDir()
}

// indexDone lists record name of task id in every sparse index, fsynced, whether or not it holds
// lead mail, notice hooks or a pending apply: a stop lists a record before its move, so no crash
// leaves a record the index misses, then settleDone drops what the record does not need. An
// entry left by a crash between them, or by a move that failed, costs a reader one look.
func indexDone(e Env, rt *os.Root, id, name string) error {
	for _, rel := range []string{filepath.Join(doneByIDDir, id, name), filepath.Join(doneMailDir, name),
		filepath.Join(doneHooksDir, name), filepath.Join(donePendingApplyDir, name)} {
		if err := markDoneAt(e, rt, rel); err != nil {
			return err
		}
	}
	return nil
}

// IndexDone lists tasks/.done record name in every index, as a stop does before its move, making
// tasks/.done with its index when there is none: a record put there another way is read by no
// one until it is listed. The readers drop the entries it does not need.
func IndexDone(e Env, name string) error {
	id, _, ok := ParseDoneName(name)
	if !ok {
		return fmt.Errorf("%s is not named <id>.<UTC seconds>", e.Home.Done(name))
	}
	rt, err := ensureDone(e)
	if err != nil {
		return err
	}
	defer rt.Close()
	return indexDone(e, rt, id, name)
}

// settleDone drops the entries indexDone listed for record name of task id that it does not
// need: lead mail it does not hold, notice hooks or a pending apply it has none of. An entry it
// cannot drop stays, which costs a reader one look.
func settleDone(rt *os.Root, e Env, id, name string) {
	d := taskdir.Dir(e.Home.Done(name))
	dropDone(e, rt, filepath.Join(doneMailDir, name), func() bool { return holdsLeadMail(e, id, string(d)) })
	dropDone(e, rt, filepath.Join(doneHooksDir, name), func() bool { return holdsHooks(d) })
	dropDone(e, rt, filepath.Join(donePendingApplyDir, name), func() bool { return holdsApply(d) })
}

// dropDone removes index entry rel under rt unless its record needs it, as needs says, and
// reports whether it does. What needs looks for may land, and list the record, between the look
// and the removal, so dropDone looks again and puts the entry back: one may be extra, never
// missing.
func dropDone(e Env, rt *os.Root, rel string, needs func() bool) bool {
	if needs() {
		return true
	}
	if e.Sys != nil {
		e.Sys.hook(beforeDropEntry)
	}
	_ = rt.Remove(rel)
	if !needs() {
		return false
	}
	_ = markDoneAt(e, rt, rel)
	return true
}

// holdsLeadMail reports whether record dir of task id holds unacked lead mail, or may, as its
// lead inbox cannot be read.
func holdsLeadMail(e Env, id, dir string) bool {
	rec := Task{place: recordPlace(e, id, dir)}
	mail, err := rec.UnackedMail(taskdir.Lead)
	return len(mail) > 0 || err != nil
}

// holdsHooks reports whether record dir d holds a notice hook's marker, or may, as its hooks/
// cannot be read.
func holdsHooks(d taskdir.Dir) bool {
	f, err := os.Open(d.Hooks())
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	defer f.Close()
	ms, err := f.Readdirnames(1)
	return len(ms) > 0 || !errors.Is(err, io.EOF)
}

func holdsApply(d taskdir.Dir) bool {
	_, err := os.Lstat(d.PendingApply())
	return !errors.Is(err, fs.ErrNotExist)
}

// markDoneAt writes the index entry rel under rt, and its dir, fsynced. gc removes an id's empty
// .by-id dir, which may fall between the two, so a write that finds no dir makes it again.
func markDoneAt(e Env, rt *os.Root, rel string) (err error) {
	for range 3 {
		if err = rt.MkdirAll(filepath.Dir(rel), 0o700); err != nil {
			return err
		}
		store.SyncDir(filepath.Join(rt.Name(), filepath.Dir(filepath.Dir(rel))))
		// An Env that only writes entries, as a mail ack's, has no Sys.
		if e.Sys != nil {
			e.Sys.hook(beforeEntryWrite)
		}
		if err = store.WriteFileAt(rt, rel, nil, 0o600); !errors.Is(err, fs.ErrNotExist) {
			break
		}
	}
	return err
}

// recordNameTaken reports whether record name of task id is still a record's: something is at
// it in rt, tasks/.done/, or .by-id lists it, as it does until gc is wholly done with a record
// (removeDoneIndex). An error looking is returned, never read as free.
func recordNameTaken(rt *os.Root, id, name string) (bool, error) {
	for _, rel := range []string{name, filepath.Join(doneByIDDir, id, name)} {
		if _, err := rt.Lstat(rel); err == nil {
			return true, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

// removeDoneIndex removes recName (for task id) from every sparse index under tasks/.done/. The
// .by-id entry goes last: a stop passes over a listed name, so none takes recName and writes the
// entries this is still removing.
func removeDoneIndex(e Env, id, recName string) {
	rt, _ := openDone(e)
	if rt == nil {
		return
	}
	defer rt.Close()
	for _, sub := range []string{doneMailDir, doneHooksDir, donePendingApplyDir} {
		e.Sys.hook(beforeUnindex)
		_ = rt.Remove(filepath.Join(sub, recName))
	}
	if id != "" {
		e.Sys.hook(beforeUnindex)
		_ = rt.Remove(filepath.Join(doneByIDDir, id, recName))
		_ = rt.Remove(filepath.Join(doneByIDDir, id))
	}
}

func markDoneSubIndex(e Env, sub, rec string) {
	if _, _, ok := ParseDoneName(rec); !ok {
		return
	}
	rt, _ := openDone(e)
	if rt == nil {
		return
	}
	defer rt.Close()
	_ = markDoneAt(e, rt, filepath.Join(sub, rec))
}

func clearDoneSubIndex(e Env, sub, rec string) {
	if _, _, ok := ParseDoneName(rec); !ok {
		return
	}
	rt, _ := openDone(e)
	if rt == nil {
		return
	}
	defer rt.Close()
	_ = rt.Remove(filepath.Join(sub, rec))
}

// MarkDoneMailIndex records rec in tasks/.done/.mail/.
func MarkDoneMailIndex(e Env, rec string) { markDoneSubIndex(e, doneMailDir, rec) }

// MarkDonePendingApplyIndex records rec in tasks/.done/.pending-apply/.
func MarkDonePendingApplyIndex(e Env, rec string) { markDoneSubIndex(e, donePendingApplyDir, rec) }

// ClearDonePendingApplyIndex removes rec from tasks/.done/.pending-apply/.
func ClearDonePendingApplyIndex(e Env, rec string) { clearDoneSubIndex(e, donePendingApplyDir, rec) }

// syncDoneMailIndex updates tasks/.done/.mail/<rec> when dir is a tasks/.done/<rec> record.
func syncDoneMailIndex(e Env, id, dir string) {
	syncDone(e, doneMailDir, dir, func() bool { return holdsLeadMail(e, id, dir) })
}

// SyncDoneHookIndex updates tasks/.done/.hooks/<rec> when d is a tasks/.done/<rec> record. A
// caller writes a marker before it calls this, so a call that ends another marker sees it.
func SyncDoneHookIndex(e Env, d taskdir.Dir) {
	syncDone(e, doneHooksDir, string(d), func() bool { return holdsHooks(d) })
}

// syncDone lists record dir in index sub if it needs an entry, else drops the entry; it does
// nothing for a dir that is no record.
func syncDone(e Env, sub, dir string, needs func() bool) {
	if filepath.Dir(dir) != e.Home.Done() {
		return
	}
	recName := filepath.Base(dir)
	if _, _, ok := ParseDoneName(recName); !ok {
		return
	}
	rt, _ := openDone(e)
	if rt == nil {
		return
	}
	defer rt.Close()
	rel := filepath.Join(sub, recName)
	if dropDone(e, rt, rel, needs) {
		_ = markDoneAt(e, rt, rel)
	}
}

func readRootDirNames(rt *os.Root, rel string) ([]string, error) {
	f, err := rt.Open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Readdirnames(-1)
}

// doneListed is the sorted record names in index sub of tasks/.done/ whose record is there and
// holds what the index is for, as has reports; the entry of one that does not is dropped. An entry whose record is not there is skipped and kept: a stop writes it
// before its move.
func doneListed(e Env, sub string, has func(name string) bool) ([]string, error) {
	rt, err := openDone(e)
	if rt == nil {
		return nil, err
	}
	defer rt.Close()
	names, err := readRootDirNames(rt, sub)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, noDoneIndex(e)
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, name := range names {
		if _, _, ok := ParseDoneName(name); !ok || !doneDir(rt, name) {
			continue
		}
		if dropDone(e, rt, filepath.Join(sub, name), func() bool { return has(name) }) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out, nil
}

// DoneEntry is a record tasks/.done/.by-id lists: its name, task id and stop time.
type DoneEntry struct {
	Name, ID string
	At       time.Time
}

// doneAll is every record tasks/.done/.by-id lists, sorted by name, whether or not its dir is
// there: gc finishes a record whose dir it renamed to <record>.gc, and its entries go last.
func doneAll(e Env) ([]DoneEntry, error) {
	rt, err := openDone(e)
	if rt == nil {
		return nil, err
	}
	defer rt.Close()
	ids, err := readRootDirNames(rt, doneByIDDir)
	if err != nil {
		return nil, err
	}
	var out []DoneEntry
	for _, id := range ids {
		if ValidateID(id) != nil {
			continue
		}
		names, err := readRootDirNames(rt, filepath.Join(doneByIDDir, id))
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			if rid, sec, ok := ParseDoneName(name); ok && rid == id {
				out = append(out, DoneEntry{name, id, time.Unix(sec, 0).UTC()})
			}
		}
	}
	slices.SortFunc(out, func(a, b DoneEntry) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// NewestDone is every record dir in tasks/.done that its .by-id index lists, newest first, ties
// by name: one read of tasks/.done, then a look at each record's entry, lazily, so a page of the
// newest costs one look per record it passes, not a read of every id's index dir. keep, when not
// nil, drops a record before that look.
func NewestDone(e Env, keep func(DoneEntry) bool) (iter.Seq[DoneEntry], error) {
	rt, err := openDone(e)
	if rt == nil {
		return func(func(DoneEntry) bool) {}, err
	}
	names, err := readRootDirNames(rt, ".")
	if err != nil {
		rt.Close()
		return nil, err
	}
	var recs []DoneEntry
	for _, name := range names {
		if id, sec, ok := ParseDoneName(name); ok {
			if r := (DoneEntry{name, id, time.Unix(sec, 0).UTC()}); keep == nil || keep(r) {
				recs = append(recs, r)
			}
		}
	}
	slices.SortFunc(recs, func(a, b DoneEntry) int {
		return cmp.Or(b.At.Compare(a.At), strings.Compare(b.Name, a.Name))
	})
	return func(yield func(DoneEntry) bool) {
		defer rt.Close()
		for _, r := range recs {
			if _, lerr := rt.Lstat(filepath.Join(doneByIDDir, r.ID, r.Name)); lerr == nil && doneDir(rt, r.Name) && !yield(r) {
				return
			}
		}
	}, nil
}

// Archived is a tasks/.done record as a list of stopped runs shows it: its run's id and uuid,
// project and layout, when and why it stopped, and why its task.yaml or layout cannot be read,
// which leaves all but ID and At empty.
type Archived struct {
	ID, UUID, Project, Layout, Why string
	At                             time.Time
	// Dir is the record's dir.
	Dir taskdir.Dir
	Err error
	t   *Task
}

// Archive is one page of the tasks/.done records the index lists, newest first: the n records
// after the first off whose dir is there, and whether older ones follow. It reads tasks/.done's
// names once and looks up the index entry of only the records it passes, loading only the
// page's, so a newest page costs one dir read however many tasks stopped.
func Archive(e Env, off, n int) (page []Archived, more bool, err error) {
	recs, err := NewestDone(e, nil)
	if err != nil {
		return nil, false, err
	}
	seen := 0
	for r := range recs {
		if seen++; seen <= off {
			continue
		}
		if len(page) == n {
			return page, true, nil
		}
		a := Archived{ID: r.ID, At: r.At, Dir: taskdir.Dir(e.Home.Done(r.Name))}
		t, lerr := loadAt(recordPlace(e, r.ID, e.Home.Done(r.Name)), r.ID)
		if lerr != nil {
			a.Err = lerr
		} else {
			a.UUID, a.Project, a.Layout, a.Why, a.t = t.UUID, t.Project, t.Layout.Name, readReason(t.dir).Text(t.Parent), t
		}
		page = append(page, a)
	}
	return page, false, nil
}

// DoneNames is the sorted names of the records tasks/.done/.by-id lists whose dir is there.
func DoneNames(e Env) ([]string, error) {
	recs, err := doneAll(e)
	var out []string
	for _, r := range recs {
		if fi, lerr := os.Lstat(e.Home.Done(r.Name)); lerr == nil && fi.IsDir() {
			out = append(out, r.Name)
		}
	}
	return out, err
}

// DoneHooks returns the sorted tasks/.done/ record names that may have notice hooks pending,
// from tasks/.done/.hooks/.
func DoneHooks(e Env) ([]string, error) {
	return doneListed(e, doneHooksDir, func(name string) bool { return holdsHooks(taskdir.Dir(e.Home.Done(name))) })
}

// DonePendingApply returns the sorted tasks/.done/ record names that hold a pending-apply.yaml,
// from tasks/.done/.pending-apply/.
func DonePendingApply(e Env) ([]string, error) {
	return doneListed(e, donePendingApplyDir, func(name string) bool { return holdsApply(taskdir.Dir(e.Home.Done(name))) })
}

// Stopped returns the newest tasks/.done record of id, with the older ones, or nil when id is
// live or has no record.
func Stopped(e Env, id string) (*Record, error) {
	if err := ValidateID(id); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(e.Home.Tasks(id)); err == nil {
		return nil, nil
	}
	recs, err := Records(e, id)
	if err != nil || len(recs) == 0 {
		return nil, err
	}
	return record(e, id, recs, 0)
}

// StoppedAs finds the archived task with this exact identity, even if its ID has been reused.
func StoppedAs(e Env, id, uuid string) (*Record, error) {
	recs, err := Records(e, id)
	return stoppedIn(e, id, uuid, recs, err)
}

// stoppedIn is StoppedAs over recs, the records of id that a read of tasks/.done gave with err.
func stoppedIn(e Env, id, uuid string, recs []DoneRecord, err error) (*Record, error) {
	for i := range recs {
		if r, err := record(e, id, recs, i); err == nil && r.UUID == uuid {
			return r, nil
		}
	}
	return nil, err
}

// LoadAs loads task id whose uuid is uuid: the live task, or once it stopped, the tasks/.done
// record that holds it.
func LoadAs(e Env, id, uuid string) (*Task, error) {
	return loadAs(e, id, uuid, func() (*Record, error) { return StoppedAs(e, id, uuid) })
}

func loadAs(e Env, id, uuid string, stopped func() (*Record, error)) (*Task, error) {
	t, err := Load(e, id)
	if err == nil && t.UUID == uuid {
		return t, nil
	}
	if r, _ := stopped(); r != nil {
		return r.Task, nil
	}
	if err == nil {
		err = store.Missing(id)
	}
	return nil, err
}

func LoadRecord(e Env, name string) (*Task, error) {
	id, _, ok := ParseDoneName(name)
	if !ok {
		return nil, fmt.Errorf("%s is not named <id>.<UTC seconds>", e.Home.Done(name))
	}
	return loadAt(recordPlace(e, id, e.Home.Done(name)), id)
}

// Span is when a run of a task started and ended, End zero while it is live, and the harness of
// its hand-in seat, or with First, as no role hands in, of its first seat. It is empty for a run
// that has not started.
type Span struct {
	Start, End time.Time
	Harness    string
	First      bool
}

// SpanOf is the Span of run uuid of task id, from its journal.
func SpanOf(e Env, id, uuid string) (sp Span, err error) {
	// A place that holds no task does not hold this run.
	keep := func(lerr error) {
		if !errors.As(lerr, new(*store.NoTask)) {
			err = errors.Join(err, lerr)
		}
	}
	t, lerr := Load(e, id)
	if t == nil || t.UUID != uuid {
		keep(lerr)
		recs, rerr := Records(e, id)
		keep(rerr)
		i := slices.IndexFunc(recs, func(r DoneRecord) bool {
			t, lerr = loadAt(recordPlace(e, id, r.Dir), id)
			keep(lerr)
			return t != nil && t.UUID == uuid
		})
		if i < 0 {
			return Span{}, err
		}
		sp.End = recs[i].At
	}
	seat := t.HandinSeat()
	if sp.First = seat == ""; !sp.First {
		st, serr := t.seat(seat)
		if serr != nil && !errors.Is(serr, fs.ErrNotExist) {
			return Span{}, serr
		}
		sp.Harness = st.Harness
	}
	page, err := t.dir.EventPage(0, 0, 2)
	for _, ev := range page.Events {
		switch ev.Kind {
		case taskdir.EventTaskStarted:
			sp.Start = ev.Time
		case taskdir.EventSeatLaunched:
			if sp.First {
				sp.Harness = ev.Harness
			}
		}
	}
	return sp, err
}

func recordPlace(e Env, id, dir string) place {
	p := placeOf(e.Home, id)
	p.dir = taskdir.Dir(dir)
	return p
}

func record(e Env, id string, recs []DoneRecord, i int) (*Record, error) {
	dir := recs[i].Dir
	t, err := loadAt(recordPlace(e, id, dir), id)
	if err != nil {
		return nil, err
	}
	r := &Record{Task: t, At: recs[i].At, Older: recs[i+1:]}
	r.Reason = readReason(t.dir)
	r.Why = r.Reason.Text(t.Parent)
	return r, nil
}

// PendingApply is the plugins whose stop apply r's record holds pending, which munsu stop runs;
// none while that apply runs.
func (r *Record) PendingApply() []string {
	if applyOf(string(r.dir), nil) != applyPending {
		return nil
	}
	p, _ := readPending(string(r.dir))
	return p.Plugins
}

func (r *Record) StopApplied() bool {
	return applyOf(string(r.dir), nil) == noApply
}

// stoppedWhy is the refusal of a verb on id that only a live task takes, when id has stopped:
// where its record is read. It is empty when id is live or has no record.
func stoppedWhy(e Env, id string) string {
	if r, _ := Stopped(e, id); r == nil {
		return ""
	}
	return fmt.Sprintf("task %s is stopped: read its record with munsu ls %[1]s", id)
}

func stopped(e Env, id string, err error) error {
	if !errors.As(err, new(*store.NoTask)) {
		return err
	}
	if why := stoppedWhy(e, id); why != "" {
		return errors.New(why)
	}
	return err
}

// mailNotice is the refusal of a lead read of a stopped task: it is not live, and its lead mail
// stays in the record.
func (r *Record) mailNotice() error {
	why := ""
	if r.Why != "" {
		why = " (" + r.Why + ")"
	}
	return &refusal.Refusal{Why: fmt.Sprintf("task %s stopped%s", r.ID, why), Step: "read its lead mail with " + StoppedInbox(r.ID, r.UUID)}
}

// StoppedInbox is the command that reads and acks the lead mail of the stopped run uuid of id.
func StoppedInbox(id, uuid string) string { return "munsu inbox " + id + " --uuid " + uuid }

// holdRecord takes the flock of the record dir a lead's ack writes in, and does nothing for a live
// task's dir. A delivery hook holds that flock while it runs, and gc while it moves the record
// away, so a dir no longer at its path once the flock is held is one gc took.
func holdRecord(e Env, id string, dir taskdir.Dir) (release func(), err error) {
	if filepath.Dir(string(dir)) != e.Home.Done() {
		return func() {}, nil
	}
	f, err := store.LockFile(syscall.LOCK_EX|syscall.LOCK_NB, func() (*os.File, error) {
		f, err := os.OpenFile(string(dir), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
		e.Sys.hook(beforeRecordLock)
		return f, err
	})
	if err == nil {
		var held, there fs.FileInfo
		if held, err = f.Stat(); err == nil {
			there, err = os.Lstat(string(dir))
		}
		if err == nil && !os.SameFile(held, there) {
			err = fs.ErrNotExist
		}
		if err == nil {
			return func() { store.Unflock(f) }, nil
		}
		store.Unflock(f)
	}
	switch {
	case errors.Is(err, syscall.EWOULDBLOCK):
		err = &refusal.Refusal{Why: fmt.Sprintf("the record of stopped task %s is in use by a delivery hook, munsu gc or another ack, so nothing was acked", id), Step: "try again shortly"}
	case errors.Is(err, fs.ErrNotExist):
		err = &refusal.Refusal{Why: fmt.Sprintf("munsu gc removed the record of stopped task %s, so nothing was acked", id), Step: "list the stopped mail left with munsu ls"}
	}
	return nil, err
}

// CouncilNotice keys t's council notice and names the dirs it sits in and the lead acks it in:
// the lead's, or the parent seat's for a child task. ok is false for a task that is not a council
// or has no round yet, and for a parent that is not a task and seat name: that one still has
// its key but no dirs. err is why the round file cannot be read.
func (t *Task) CouncilNotice(e Env) (key NoticeKey, inbox, ack string, ok bool, err error) {
	if !t.Layout.Council {
		return NoticeKey{}, "", "", false, nil
	}
	rs, err := t.dir.Rounds()
	if err != nil || len(rs) == 0 {
		return NoticeKey{}, "", "", false, err
	}
	key, box := t.NoticeKey(NoticeCouncil, "", rs[0].N), t.SeatDir(taskdir.Lead)
	if t.Parent != "" {
		pid, ps, ok := t.parentSeat()
		if !ok {
			return key, "", "", false, nil
		}
		box = placeOf(e.Home, pid).dir.Seat(ps)
	}
	return key, box.Inbox(), box.Ack(), true, nil
}

func (t *Task) OutcomeKey(n int, o taskdir.Outcome) NoticeKey {
	if o == taskdir.RoundStalled {
		return t.NoticeKey(NoticeStalled, "", n)
	}
	return t.NoticeKey(NoticeDecide, "", n)
}

// OutcomeStep reports whether msgs hold the outcome notice of t's latest such round, of either
// kind, that round is the task's latest, and it passed or stalled, so that waiting on the inbox
// helps no more; step names what the lead does instead. A FAIL goes back to the hand-in seat,
// which hands in again, and a later round is already under way, so neither counts. err is why
// the round file cannot be read.
func (t *Task) OutcomeStep(msgs []Message) (step string, ok bool, err error) {
	rs, err := t.dir.Rounds()
	if err != nil {
		return "", false, err
	}
	var held taskdir.Round
	for _, r := range rs {
		if slices.ContainsFunc(msgs, func(m Message) bool {
			b := filepath.Base(m.Path)
			return b == t.OutcomeKey(r.N, taskdir.RoundPass).String() || b == t.OutcomeKey(r.N, taskdir.RoundStalled).String()
		}) {
			held = r
		}
	}
	if held.N != len(rs) {
		return "", false, nil
	}
	switch held.Outcome {
	case taskdir.RoundPass:
		return fmt.Sprintf("round %d passed; integrate the passed sha %s as the notice says, then munsu stop %s", held.N, held.Sha, t.ID), true, nil
	case taskdir.RoundStalled:
		return fmt.Sprintf("round %d stalled; open a new round with munsu review %s, or munsu stop %s", held.N, t.ID, t.ID), true, nil
	}
	return "", false, nil
}

// CouncilNoticeUnacked reports whether t is a council whose notice sits in its lead's inbox with
// no ack: the watcher stops the council once the lead reads it.
func (t *Task) CouncilNoticeUnacked(e Env) bool {
	key, inbox, ack, ok, _ := t.CouncilNotice(e)
	if !ok {
		return false
	}
	_, ierr := os.Lstat(filepath.Join(inbox, key.String()))
	_, aerr := os.Lstat(filepath.Join(ack, key.String()))
	return ierr == nil && aerr != nil
}

func (t *Task) noticeRead(e Env) bool {
	key, _, ack, ok, _ := t.CouncilNotice(e)
	if !ok {
		return false
	}
	_, err := os.Lstat(filepath.Join(ack, key.String()))
	return err == nil
}

// Retire stops council t once its lead acks its notice: a council ends with stop, and its result
// must reach the lead before the task moves to tasks/.done. The watcher calls it as t's job, and
// a start of t's id first, so a rerun right after the read never meets the old council. The stop
// is for t alone: once a rerun holds the id, it stops nothing and says nothing. A round file
// that cannot be read stops nothing and returns its error.
func (t *Task) Retire(ctx context.Context, e Env) (StopResult, error) {
	k, err := Load(e, t.ID)
	if err != nil || k.UUID != t.UUID {
		return StopResult{}, nil
	}
	if _, _, _, _, err := k.CouncilNotice(e); err != nil {
		return StopResult{}, err
	}
	if !k.noticeRead(e) {
		return StopResult{}, nil
	}
	return Stop(ctx, e, t.ID, StopOpts{By: StopCouncil, UUID: t.UUID})
}

// CouncilRerun is how council t runs again with the brief its record keeps and the start flags
// it recorded: it has no round to review again.
func (t *Task) CouncilRerun() string {
	h := ""
	if t.Harness != "" {
		h = " --harness " + t.Harness
	}
	return fmt.Sprintf("munsu start %s --layout %s --project %s%s --brief <record>/brief.md, <record> being the record path munsu ls %[1]s prints", t.ID, t.Layout.Name, t.Project, h)
}
