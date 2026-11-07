package task

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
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

// requestWhy and pluginWhy are the forms of a managed stop's reason and a plugin command's.
const (
	requestWhy = "request "
	pluginWhy  = "plugin %q %q"
)

// stopRequest is the reason of a stop the manage request of seat, "<task>/<seat>", asks for.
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

// write records r in task dir dir's stop-reason.
func (r StopReason) write(dir taskdir.Dir) error {
	return store.WriteFile(dir.StopReason(), []byte(r+"\n"), 0o600)
}

// readReason is the StopReason the record at dir keeps, empty when it has none.
func readReason(dir taskdir.Dir) StopReason {
	f, err := store.OpenNoFollow(dir.StopReason())
	if err != nil {
		return ""
	}
	defer f.Close()
	why, _ := io.ReadAll(io.LimitReader(f, 4<<10))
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
	Dir   string
	At    time.Time
	Older []DoneRecord
	Why   string
}

// DoneRecord is a tasks/.done record of an id: when it stopped and where its state is kept.
type DoneRecord struct {
	At  time.Time
	Dir string
}

// Records are the tasks/.done records of id, newest first. The id is matched whole: a.b.<seconds>
// is not a's.
func Records(e Env, id string) ([]DoneRecord, error) {
	ents, err := os.ReadDir(e.Home.Done())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var out []DoneRecord
	for _, d := range ents {
		if rid, sec, ok := doneName(d.Name()); ok && rid == id && d.IsDir() {
			out = append(out, DoneRecord{time.Unix(sec, 0).UTC(), e.Home.Done(d.Name())})
		}
	}
	slices.SortFunc(out, func(x, y DoneRecord) int { return y.At.Compare(x.At) })
	return out, nil
}

// Stopped returns the newest tasks/.done record of id, with the older ones, or nil when id is
// live or has no record.
func Stopped(e Env, id string) (*Record, error) {
	if err := checkID(id); err != nil {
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

// stoppedAs returns the tasks/.done record of id that holds the task with uuid, or nil.
func stoppedAs(e Env, id, uuid string) (*Record, error) {
	recs, err := Records(e, id)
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
	t, err := Load(e, id)
	if err == nil && t.UUID == uuid {
		return t, nil
	}
	if r, _ := stoppedAs(e, id, uuid); r != nil {
		return r.Task, nil
	}
	if err == nil {
		err = store.Missing(id)
	}
	return nil, err
}

// LoadRecord loads the task that tasks/.done entry name holds.
func LoadRecord(e Env, name string) (*Task, error) {
	id, _, ok := doneName(name)
	if !ok {
		return nil, fmt.Errorf("%s is not named <id>.<UTC seconds>", e.Home.Done(name))
	}
	return loadAt(recordPlace(e, id, e.Home.Done(name)), id)
}

// recordPlace is the place of task id's record in dir: id's own, with dir for its task dir.
func recordPlace(e Env, id, dir string) place {
	p := placeOf(e.Home, id)
	p.dir = taskdir.Dir(dir)
	return p
}

// record loads recs[i], a record of id, with the records older than it.
func record(e Env, id string, recs []DoneRecord, i int) (*Record, error) {
	dir := recs[i].Dir
	t, err := loadAt(recordPlace(e, id, dir), id)
	if err != nil {
		return nil, err
	}
	r := &Record{Task: t, Dir: dir, At: recs[i].At, Older: recs[i+1:]}
	r.Why = readReason(t.dir).Text(t.Parent)
	return r, nil
}

// PendingApply is the plugins whose stop apply r's record holds pending, which munsu stop runs;
// none while that apply runs.
func (r *Record) PendingApply() []string {
	if applyOf(r.Dir, nil) != applyPending {
		return nil
	}
	p, _ := readPending(r.Dir)
	return p.Plugins
}

// StoppedWhy is the refusal of a verb on id that only a live task takes, when id has stopped:
// where its record is read. It is empty when id is live or has no record.
func StoppedWhy(e Env, id string) string {
	if r, _ := Stopped(e, id); r == nil {
		return ""
	}
	return fmt.Sprintf("task %s is stopped: read its record with munsu ls %[1]s", id)
}

// stopped is err, or, when err is that id has no task dir and id has a record, StoppedWhy.
func stopped(e Env, id string, err error) error {
	if !errors.As(err, new(*store.NoTask)) {
		return err
	}
	if why := StoppedWhy(e, id); why != "" {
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
	return fmt.Errorf("task %s stopped%s; its lead mail is in %s/", r.ID, why, r.SeatDir("lead").Inbox())
}

// CouncilNotice keys t's council notice and names the dirs it sits in and the lead acks it in:
// the lead's, or the parent seat's for a child task. ok is false for a task that is not a council
// or has no round yet, and for a parent that is not a task and seat name: that one still has
// its key but no dirs.
func (t *Task) CouncilNotice(e Env) (key NoticeKey, inbox, ack string, ok bool) {
	rs, _ := t.dir.Rounds()
	if !t.Layout.Council || len(rs) == 0 {
		return NoticeKey{}, "", "", false
	}
	key, box := t.NoticeKey(NoticeCouncil, "", rs[0].N), t.SeatDir("lead")
	if t.Parent != "" {
		pid, ps, ok := t.ParentSeat()
		if !ok {
			return key, "", "", false
		}
		box = taskdir.Dir(e.Home.Tasks(pid)).Seat(ps)
	}
	return key, box.Inbox(), box.Ack(), true
}

// OutcomeKey keys the lead's notice of round n of a task that is not a council, which ended in
// o: stalled for a stall, else decide.
func (t *Task) OutcomeKey(n int, o taskdir.Outcome) NoticeKey {
	if o == taskdir.RoundStalled {
		return t.NoticeKey(NoticeStalled, "", n)
	}
	return t.NoticeKey(NoticeDecide, "", n)
}

// OutcomeStep reports whether msgs hold the outcome notice of t's latest such round, of either
// kind, that round is the task's latest, and it passed or stalled, so that waiting on the inbox
// helps no more; step names what the lead does instead. A FAIL goes back to the hand-in seat,
// which hands in again, and a later round is already under way, so neither counts.
func (t *Task) OutcomeStep(msgs []Message) (step string, ok bool) {
	rs, _ := t.dir.Rounds()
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
		return "", false
	}
	switch held.Outcome {
	case taskdir.RoundPass:
		return fmt.Sprintf("round %d passed; integrate the passed sha %s as the notice says, then munsu stop %s", held.N, held.Sha, t.ID), true
	case taskdir.RoundStalled:
		return fmt.Sprintf("round %d stalled; open a new round with munsu review %s, or munsu stop %s", held.N, t.ID, t.ID), true
	}
	return "", false
}

// CouncilNoticeUnacked reports whether t is a council whose notice sits in its lead's inbox with
// no ack: the watcher stops the council once the lead reads it.
func (t *Task) CouncilNoticeUnacked(e Env) bool {
	key, inbox, ack, ok := t.CouncilNotice(e)
	if !ok {
		return false
	}
	_, ierr := os.Lstat(filepath.Join(inbox, key.String()))
	_, aerr := os.Lstat(filepath.Join(ack, key.String()))
	return ierr == nil && aerr != nil
}

// noticeRead reports whether t is a council whose lead has acked its council notice.
func (t *Task) noticeRead(e Env) bool {
	key, _, ack, ok := t.CouncilNotice(e)
	if !ok {
		return false
	}
	_, err := os.Lstat(filepath.Join(ack, key.String()))
	return err == nil
}

// Retire stops council t once its lead acks its notice: a council ends with stop, and its result
// must reach the lead before the task moves to tasks/.done. The watcher calls it as
// t's job, and a start of t's id first, so a rerun right after the read never meets the old council.
// The stop is for t alone: once a rerun holds the id, it stops nothing and says nothing.
func (t *Task) Retire(ctx context.Context, e Env) (StopResult, error) {
	k, err := Load(e, t.ID)
	if err != nil || k.UUID != t.UUID || !k.noticeRead(e) {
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
