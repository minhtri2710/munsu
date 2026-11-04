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

	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
)

// whys are the ls texts of the stop reasons a tasks/.done record names in whyFile.
var whys = map[string]string{
	"stop":    "stopped with munsu stop",
	"discard": "stopped with munsu stop --discard",
	"council": "council concluded; its notice was read",
	"parent":  "stopped with its parent task, munsu stop <parent> --children stop",
}

// Record is the newest tasks/.done entry of a stopped task. Why is empty for a record with no
// whyFile.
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
	ents, err := os.ReadDir(e.Home.Path("tasks", ".done"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var out []DoneRecord
	for _, d := range ents {
		if rid, sec, ok := doneName(d.Name()); ok && rid == id && d.IsDir() {
			out = append(out, DoneRecord{time.Unix(sec, 0).UTC(), e.Home.Path("tasks", ".done", d.Name())})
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
	if _, err := os.Lstat(e.Home.Path("tasks", id)); err == nil {
		return nil, nil
	}
	recs, err := Records(e, id)
	if err != nil || len(recs) == 0 {
		return nil, err
	}
	return record(id, recs, 0)
}

// stoppedAs returns the tasks/.done record of id that holds the task with uuid, or nil.
func stoppedAs(e Env, id, uuid string) (*Record, error) {
	recs, err := Records(e, id)
	for i := range recs {
		if r, err := record(id, recs, i); err == nil && r.UUID == uuid {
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
		err = &store.NoTask{ID: id}
	}
	return nil, err
}

// LoadRecord loads the task that tasks/.done entry name holds.
func LoadRecord(e Env, name string) (*Task, error) {
	id, _, ok := doneName(name)
	if !ok {
		return nil, fmt.Errorf("%s is not named <id>.<UTC seconds>", e.Home.Path("tasks", ".done", name))
	}
	return loadAt(e.Home.Path("tasks", ".done", name), id)
}

// record loads recs[i], a record of id, with the records older than it.
func record(id string, recs []DoneRecord, i int) (*Record, error) {
	dir := recs[i].Dir
	t, err := loadAt(dir, id)
	if err != nil {
		return nil, err
	}
	r := &Record{Task: t, Dir: dir, At: recs[i].At, Older: recs[i+1:]}
	var reason string
	if f, err := store.OpenNoFollow(filepath.Join(dir, whyFile)); err == nil {
		why, _ := io.ReadAll(io.LimitReader(f, 4<<10))
		f.Close()
		reason = strings.TrimSpace(string(why))
	}
	r.Why = whyText(reason, t.Parent)
	return r, nil
}

// whyText is the ls text of a whyFile reason for a task whose parent link is parent.
func whyText(reason, parent string) string {
	// A command too long for the 4 KiB read leaves its quote open, so only the plugin scans.
	var name, command string
	switch n, _ := fmt.Sscanf(reason, pluginWhy, &name, &command); n {
	case 1:
		return oneLine("stopped by plugin " + name)
	case 2:
		return oneLine(fmt.Sprintf("stopped by plugin %s after munsu %s", name, command))
	}
	if seat, ok := strings.CutPrefix(reason, "request "); ok {
		return oneLine("stopped at the request of seat " + seat)
	}
	pid, _, _ := strings.Cut(parent, "/")
	return strings.ReplaceAll(whys[reason], "<parent>", pid)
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

// oneLine is s stripped for a terminal, with each run of spaces, tabs and newlines one space.
func oneLine(s string) string { return strings.Join(strings.Fields(plugin.Strip(s)), " ") }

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
	return fmt.Errorf("task %s stopped%s; its lead mail is in %s/", r.ID, why, filepath.Join(r.Dir, "seats", "lead", "inbox"))
}

// CouncilNotice names t's council notice and the dirs it sits in and the lead acks it in: the
// lead's, or the parent seat's for a child task. ok is false for a task that is not a council
// or has no round yet, and for a parent that is not a task and seat name: that one still has
// its name but no dirs.
func (t *Task) CouncilNotice(e Env) (name, inbox, ack string, ok bool) {
	rs, _ := t.Rounds()
	if !t.Layout.Council || len(rs) == 0 {
		return "", "", "", false
	}
	name, inbox, ack = t.NoticeKey("council", rs[0].N), t.seatDir("lead", "inbox"), t.seatDir("lead", "ack")
	if t.Parent != "" {
		pid, ps, ok := t.ParentSeat()
		if !ok {
			return name, "", "", false
		}
		inbox, ack = e.Home.Path("tasks", pid, "seats", ps, "inbox"), e.Home.Path("tasks", pid, "seats", ps, "rw", "ack")
		if ps == "lead" {
			ack = e.Home.Path("tasks", pid, "seats", ps, "ack")
		}
	}
	return name, inbox, ack, true
}

// CouncilNoticeUnacked reports whether t is a council whose notice sits in its lead's inbox with
// no ack: the watcher stops the council once the lead reads it.
func (t *Task) CouncilNoticeUnacked(e Env) bool {
	name, inbox, ack, ok := t.CouncilNotice(e)
	if !ok {
		return false
	}
	_, ierr := os.Lstat(filepath.Join(inbox, name))
	_, aerr := os.Lstat(filepath.Join(ack, name))
	return ierr == nil && aerr != nil
}

// noticeRead reports whether t is a council whose lead has acked its council notice.
func (t *Task) noticeRead(e Env) bool {
	name, _, ack, ok := t.CouncilNotice(e)
	if !ok {
		return false
	}
	_, err := os.Lstat(filepath.Join(ack, name))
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
	return Stop(ctx, e, t.ID, StopOpts{By: "council", UUID: t.UUID})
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
