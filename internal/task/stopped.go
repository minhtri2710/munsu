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
)

// whys are the ls texts of the stop reasons a tasks/.done record names in whyFile.
var whys = map[string]string{
	"stop":    "stopped with munsu stop",
	"discard": "stopped with munsu stop --discard",
	"council": "council concluded; its notice was read",
	"parent":  "stopped with its parent task, munsu stop <parent> --children stop",
	"request": "stopped at a lead's request",
}

// Record is the newest tasks/.done entry of a stopped task. Why is empty for a record with no
// whyFile.
type Record struct {
	*Task
	Dir   string
	At    time.Time
	Older int
	Why   string
}

// Stopped returns the newest tasks/.done record of id, with how many older ones there are, or
// nil when id is live or has no record. The id is matched whole: a.b.<seconds> is not a's.
func Stopped(e Env, id string) (*Record, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(e.Home.Path("tasks", id)); err == nil {
		return nil, nil
	}
	ents, err := os.ReadDir(e.Home.Path("tasks", ".done"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var newest string
	var at int64
	var n int
	for _, d := range ents {
		if rid, sec, ok := doneName(d.Name()); ok && rid == id && d.IsDir() {
			if n++; sec >= at {
				newest, at = d.Name(), sec
			}
		}
	}
	if newest == "" {
		return nil, nil
	}
	dir := e.Home.Path("tasks", ".done", newest)
	t, err := loadAt(dir, id)
	if err != nil {
		return nil, err
	}
	r := &Record{Task: t, Dir: dir, At: time.Unix(at, 0).UTC(), Older: n - 1}
	why, _ := store.ReadNoFollow(filepath.Join(dir, whyFile), 64)
	reason := strings.TrimSpace(string(why))
	r.Why = whys[reason]
	if parent, _, _ := strings.Cut(t.Parent, "/"); reason == "parent" {
		r.Why = strings.ReplaceAll(r.Why, "<parent>", parent)
	}
	return r, nil
}

// CouncilNotice names t's council notice and the dirs it sits in and the lead acks it in: the
// lead's, or the parent seat's for a child task. ok is false for a task that is not a council
// or has no round yet, and for a parent that is not a task and seat name: that one still has
// its name but no dirs.
func (t *Task) CouncilNotice(e Env) (name, inbox, ack string, ok bool) {
	rs, _ := t.Rounds()
	if t.Layout.Council == nil || len(rs) == 0 {
		return "", "", "", false
	}
	name, inbox, ack = fmt.Sprintf("council_%s_%d", t.ID, rs[0].N), t.seatDir("lead", "inbox"), t.seatDir("lead", "ack")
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
// no ack: the watcher stops the council once the lead reads it (§4 council).
func (t *Task) CouncilNoticeUnacked(e Env) bool {
	name, inbox, ack, ok := t.CouncilNotice(e)
	if !ok {
		return false
	}
	_, ierr := os.Lstat(filepath.Join(inbox, name))
	_, aerr := os.Lstat(filepath.Join(ack, name))
	return ierr == nil && aerr != nil
}
