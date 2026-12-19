package task

import (
	"cmp"
	"context"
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

// StopReason is what stopped a task, which its tasks/.done record keeps in Dir.StopReason: one of
// the constants, a managed stop's request and requesting seat, or ByPlugin's.
type StopReason string

const (
	StopCommand StopReason = "stop"
	StopDiscard StopReason = "discard"
	StopCouncil StopReason = "council"
	StopParent  StopReason = "parent"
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
	StopCommand: "stopped with munsu stop",
	StopDiscard: "stopped with munsu stop --discard",
	StopCouncil: "council concluded; its notice was read",
	StopParent:  "stopped with its parent task, munsu stop <parent> --children stop",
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

// Records are the tasks/.done records of id, newest first. The id is matched whole: a.b.<seconds>
// is not a's.
func Records(e Env, id string) ([]DoneRecord, error) {
	recs, err := doneRecords(e, id)
	return recs[id], err
}

// Sparse index directory and sentinel names under tasks/.done/. All are dot-prefixed so
// scans of tasks/.done/ skip them and never treat them as task records.
const (
	doneIndexedFile     = ".indexed"
	doneByIDDir         = ".by-id"
	doneMailDir         = ".mail"
	doneHooksDir        = ".hooks"
	donePendingApplyDir = ".pending-apply"
)

func isDoneMeta(name string) bool { return strings.HasPrefix(name, ".") }

// openDoneRoot opens tasks/.done/ as an os.Root confined under tasks/, refusing symlinks
// that escape tasks/.
func openDoneRoot(e Env) (*os.Root, error) {
	tasks, err := os.OpenRoot(e.Home.Tasks())
	if err != nil {
		return nil, err
	}
	defer tasks.Close()
	return tasks.OpenRoot(".done")
}

// doneIndexed reports whether tasks/.done/.indexed exists as a regular file inside tasks/.done/.
func doneIndexed(rt *os.Root) bool {
	fi, err := rt.Lstat(doneIndexedFile)
	return err == nil && fi.Mode().IsRegular()
}

// ensureDoneIndex creates the sparse index directories under tasks/.done/ and, on first
// creation (when .indexed is absent), lists every existing record in them before writing
// .indexed, all fsynced, so a reader that finds .indexed finds each record listed.
func ensureDoneIndex(e Env) (*os.Root, error) {
	if err := os.MkdirAll(e.Home.Done(), 0o700); err != nil {
		return nil, err
	}
	rt, err := openDoneRoot(e)
	if err != nil {
		return nil, err
	}
	if doneIndexed(rt) {
		return rt, nil
	}
	for _, sub := range []string{doneByIDDir, doneMailDir, doneHooksDir, donePendingApplyDir} {
		if err := rt.MkdirAll(sub, 0o700); err != nil {
			rt.Close()
			return nil, err
		}
	}
	store.SyncDir(e.Home.Done())
	names, err := readRootDirNames(rt, ".")
	for _, name := range names {
		if isDoneMeta(name) {
			continue
		}
		rid, _, ok := doneName(name)
		if !ok {
			continue
		}
		if fi, lerr := rt.Lstat(name); lerr != nil || !fi.IsDir() {
			continue
		}
		if err = cmp.Or(err, indexDone(rt, rid, name)); err == nil {
			settleDone(rt, e, rid, name)
		}
	}
	if err = cmp.Or(err, store.WriteFileAt(rt, doneIndexedFile, []byte("1\n"), 0o600)); err != nil {
		rt.Close()
		return nil, err
	}
	return rt, nil
}

// indexDone lists record name of task id in every sparse index, fsynced, whether or not it holds
// lead mail, notice hooks or a pending apply: a stop lists a record before its move, so no crash
// leaves a record the index misses, then settleDone drops what the record does not need; an
// entry left by a crash between them costs a reader one look, which drops it.
func indexDone(rt *os.Root, id, name string) error {
	for _, rel := range []string{filepath.Join(doneByIDDir, id, name), filepath.Join(doneMailDir, name),
		filepath.Join(doneHooksDir, name), filepath.Join(donePendingApplyDir, name)} {
		if err := markDoneAt(rt, rel); err != nil {
			return err
		}
	}
	return nil
}

// settleDone drops the entries indexDone listed for record name of task id that it does not
// need: lead mail it does not hold, notice hooks or a pending apply it has none of. An entry it
// cannot drop stays, which costs a reader one look.
func settleDone(rt *os.Root, e Env, id, name string) {
	d := taskdir.Dir(e.Home.Done(name))
	rec := Task{place: recordPlace(e, id, string(d))}
	if mail, err := rec.UnackedMail(taskdir.Lead); len(mail) == 0 && err == nil {
		_ = rt.Remove(filepath.Join(doneMailDir, name))
	}
	if hf, err := os.Open(d.Hooks()); errors.Is(err, fs.ErrNotExist) {
		_ = rt.Remove(filepath.Join(doneHooksDir, name))
	} else if err == nil {
		ms, _ := hf.Readdirnames(1)
		_ = hf.Close()
		if len(ms) == 0 {
			_ = rt.Remove(filepath.Join(doneHooksDir, name))
		}
	}
	if _, err := os.Lstat(d.PendingApply()); errors.Is(err, fs.ErrNotExist) {
		_ = rt.Remove(filepath.Join(donePendingApplyDir, name))
	}
}

// markDoneAt writes the index entry rel under rt, and its dir, fsynced.
func markDoneAt(rt *os.Root, rel string) error {
	if err := rt.MkdirAll(filepath.Dir(rel), 0o700); err != nil {
		return err
	}
	store.SyncDir(filepath.Join(rt.Name(), filepath.Dir(filepath.Dir(rel))))
	return store.WriteFileAt(rt, rel, nil, 0o600)
}

// removeDoneIndex removes recName (for task id) from every sparse index under tasks/.done/.
func removeDoneIndex(e Env, id, recName string) {
	rt, err := openDoneRoot(e)
	if err != nil {
		return
	}
	defer rt.Close()
	if id != "" {
		_ = rt.Remove(filepath.Join(doneByIDDir, id, recName))
		_ = rt.Remove(filepath.Join(doneByIDDir, id))
	}
	_ = rt.Remove(filepath.Join(doneMailDir, recName))
	_ = rt.Remove(filepath.Join(doneHooksDir, recName))
	_ = rt.Remove(filepath.Join(donePendingApplyDir, recName))
}

func markDoneSubIndex(e Env, sub, rec string) {
	if _, _, ok := doneName(rec); !ok {
		return
	}
	rt, err := openDoneRoot(e)
	if err != nil {
		return
	}
	defer rt.Close()
	if !doneIndexed(rt) {
		return
	}
	_ = markDoneAt(rt, filepath.Join(sub, rec))
}

func clearDoneSubIndex(e Env, sub, rec string) {
	if _, _, ok := doneName(rec); !ok {
		return
	}
	rt, err := openDoneRoot(e)
	if err != nil {
		return
	}
	defer rt.Close()
	_ = rt.Remove(filepath.Join(sub, rec))
}

// MarkDoneMailIndex records rec in tasks/.done/.mail/ when the sparse index is active.
func MarkDoneMailIndex(e Env, rec string) { markDoneSubIndex(e, doneMailDir, rec) }

// ClearDoneMailIndex removes rec from tasks/.done/.mail/.
func ClearDoneMailIndex(e Env, rec string) { clearDoneSubIndex(e, doneMailDir, rec) }

// MarkDoneHookIndex records rec in tasks/.done/.hooks/ when the sparse index is active.
func MarkDoneHookIndex(e Env, rec string) { markDoneSubIndex(e, doneHooksDir, rec) }

// ClearDoneHookIndex removes rec from tasks/.done/.hooks/.
func ClearDoneHookIndex(e Env, rec string) { clearDoneSubIndex(e, doneHooksDir, rec) }

// MarkDonePendingApplyIndex records rec in tasks/.done/.pending-apply/ when the sparse index is active.
func MarkDonePendingApplyIndex(e Env, rec string) { markDoneSubIndex(e, donePendingApplyDir, rec) }

// ClearDonePendingApplyIndex removes rec from tasks/.done/.pending-apply/.
func ClearDonePendingApplyIndex(e Env, rec string) { clearDoneSubIndex(e, donePendingApplyDir, rec) }

// syncDoneMailIndex updates tasks/.done/.mail/<rec> when dir is a tasks/.done/<rec> record.
func syncDoneMailIndex(e Env, id, dir string) {
	if filepath.Dir(dir) != e.Home.Done() {
		return
	}
	recName := filepath.Base(dir)
	if _, _, ok := doneName(recName); !ok {
		return
	}
	rec := Task{place: recordPlace(e, id, dir)}
	if mail, err := rec.UnackedMail(taskdir.Lead); len(mail) > 0 || err != nil {
		MarkDoneMailIndex(e, recName)
	} else {
		ClearDoneMailIndex(e, recName)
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

// DoneHooks returns the sorted tasks/.done/ record names that may have notice hooks pending.
// When the sparse index is active it reads only tasks/.done/.hooks/ in O(k); otherwise it
// falls back to scanning tasks/.done/.
func DoneHooks(e Env) ([]string, error) {
	rt, err := openDoneRoot(e)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer rt.Close()
	if doneIndexed(rt) {
		names, err := readRootDirNames(rt, doneHooksDir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err == nil {
			var out []string
			for _, name := range names {
				if _, _, ok := doneName(name); !ok {
					continue
				}
				fi, lerr := rt.Lstat(name)
				if lerr != nil || !fi.IsDir() {
					_ = rt.Remove(filepath.Join(doneHooksDir, name))
					continue
				}
				out = append(out, name)
			}
			slices.Sort(out)
			return out, nil
		}
	}
	return scanDoneHooks(e)
}

func scanDoneHooks(e Env) ([]string, error) {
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
	var out []string
	for _, name := range names {
		if isDoneMeta(name) {
			continue
		}
		if _, _, ok := doneName(name); !ok {
			continue
		}
		p := e.Home.Done(name)
		fi, err := os.Lstat(p)
		if err != nil || !fi.IsDir() {
			continue
		}
		hf, err := os.Open(taskdir.Dir(p).Hooks())
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			out = append(out, name)
			continue
		}
		ms, rerr := hf.Readdirnames(1)
		_ = hf.Close()
		if rerr != nil || len(ms) > 0 {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out, nil
}

// DonePendingApply returns the sorted tasks/.done/ record names that hold a pending-apply.yaml.
// When the sparse index is active it reads only tasks/.done/.pending-apply/ in O(k); otherwise
// it falls back to scanning tasks/.done/.
func DonePendingApply(e Env) ([]string, error) {
	rt, err := openDoneRoot(e)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer rt.Close()
	if doneIndexed(rt) {
		names, err := readRootDirNames(rt, donePendingApplyDir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err == nil {
			var out []string
			for _, name := range names {
				if _, _, ok := doneName(name); !ok {
					continue
				}
				fi, lerr := rt.Lstat(name)
				if lerr != nil || !fi.IsDir() {
					_ = rt.Remove(filepath.Join(donePendingApplyDir, name))
					continue
				}
				if _, perr := os.Lstat(taskdir.Dir(e.Home.Done(name)).PendingApply()); errors.Is(perr, fs.ErrNotExist) {
					_ = rt.Remove(filepath.Join(donePendingApplyDir, name))
					continue
				}
				out = append(out, name)
			}
			slices.Sort(out)
			return out, nil
		}
	}
	return scanDonePendingApply(e)
}

func scanDonePendingApply(e Env) ([]string, error) {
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
	var out []string
	for _, name := range names {
		if isDoneMeta(name) {
			continue
		}
		if _, _, ok := doneName(name); !ok {
			continue
		}
		p := e.Home.Done(name)
		fi, err := os.Lstat(p)
		if err != nil || !fi.IsDir() {
			continue
		}
		if _, err := os.Lstat(taskdir.Dir(p).PendingApply()); err == nil {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out, nil
}

// doneRecords are the tasks/.done records by id, each newest first, of id alone or, when id is
// empty, of every id, from one read of the dir (or O(1) via tasks/.done/.by-id/<id> when id is
// non-empty and the sparse index is active).
func doneRecords(e Env, id string) (map[string][]DoneRecord, error) {
	if id != "" && ValidateID(id) == nil {
		if rt, err := openDoneRoot(e); err == nil {
			if doneIndexed(rt) {
				if names, rerr := readRootDirNames(rt, filepath.Join(doneByIDDir, id)); rerr == nil {
					var recs []DoneRecord
					for _, name := range names {
						rid, sec, ok := doneName(name)
						if !ok || rid != id {
							continue
						}
						fi, lerr := rt.Lstat(name)
						if lerr != nil || !fi.IsDir() {
							_ = rt.Remove(filepath.Join(doneByIDDir, id, name))
							continue
						}
						recs = append(recs, DoneRecord{time.Unix(sec, 0).UTC(), e.Home.Done(name)})
					}
					if len(recs) > 0 {
						rt.Close()
						slices.SortFunc(recs, func(x, y DoneRecord) int { return y.At.Compare(x.At) })
						return map[string][]DoneRecord{id: recs}, nil
					}
					_ = rt.Remove(filepath.Join(doneByIDDir, id))
				}
			}
			rt.Close()
		}
	}
	f, err := os.Open(e.Home.Done())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	if err != nil {
		return nil, err
	}
	out := map[string][]DoneRecord{}
	prefix := ""
	if id != "" {
		prefix = id + "."
	}
	for _, name := range names {
		if isDoneMeta(name) {
			continue
		}
		if prefix != "" && !strings.HasPrefix(name, prefix) {
			continue
		}
		rid, sec, ok := doneName(name)
		if !ok || (id != "" && rid != id) {
			continue
		}
		p := e.Home.Done(name)
		fi, err := os.Lstat(p)
		if err != nil || !fi.IsDir() {
			continue
		}
		out[rid] = append(out[rid], DoneRecord{time.Unix(sec, 0).UTC(), p})
	}
	for _, recs := range out {
		slices.SortFunc(recs, func(x, y DoneRecord) int { return y.At.Compare(x.At) })
	}
	return out, nil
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
	id, _, ok := doneName(name)
	if !ok {
		return nil, fmt.Errorf("%s is not named <id>.<UTC seconds>", e.Home.Done(name))
	}
	return loadAt(recordPlace(e, id, e.Home.Done(name)), id)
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
	return &refusal.Refusal{Why: fmt.Sprintf("task %s stopped%s", r.ID, why), Step: "its lead mail is in " + r.SeatDir(taskdir.Lead).Inbox() + "/"}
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
