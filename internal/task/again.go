package task

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// openTurn is the turn a seat's last run may have ended in: an ack after since is of a message
// read in it. open is whether munsu knows that such a turn never ended; blind that it cannot, as
// the seat's harness reports no turn end.
type openTurn struct {
	since       time.Time
	open, blind bool
	harness     string
}

// openTurn reads the turn the last run of seat name, read as s, was in. A seat that never ran has
// none. A pane seat's turn ended where its hooks last said so. A headless run is one turn, which
// ended if the run gave a result.
func (t *Task) openTurn(e Env, name string, s *taskdir.Seat) openTurn {
	sd := t.SeatDir(name)
	o := openTurn{harness: s.Harness}
	// after moves since on to the time p was written, and reports whether it did.
	after := func(p string) bool {
		fi, err := os.Lstat(p)
		if err != nil || !fi.ModTime().After(o.since) {
			return false
		}
		o.since = fi.ModTime()
		return true
	}
	started := after(sd.Ident())
	if t.Headless(name) {
		if l := s.Launch; !started && l != nil && l.Gen == s.Gen {
			o.since, started = l.At, true
		}
		if started {
			_, _, perr, err := t.Collect(e, name, s)
			o.open = perr != nil || err != nil
		}
		return o
	}
	if !started {
		return o
	}
	said := after(sd.TurnEnd())
	line, at, _ := sd.BusyLine()
	hs := harness.ParseHookState(line, s.Gen)
	if hs.Busy == harness.Idle || hs.Ended {
		// No turn runs since; one munsu's Stop ended is over since its mark.
		if at.After(o.since) {
			o.since = at
		}
		after(sd.Interrupted())
	}
	o.open = said || hs != harness.HookState{}
	if !o.open {
		a, err := harness.Load(s.Harness, e.Home.Harnesses())
		o.open = err == nil && a.ReportsEnds()
		o.blind = !o.open
	}
	return o
}

// tellAgain makes the mail seat name read in turn o unread again, each marked in again/ as maybe
// handled already, so its next run is told of it as of any mail. Reading it acks it again, so only
// another turn that never ends tells it once more. Mail it cannot move stays read, with a warning.
func (t *Task) tellAgain(e Env, name string, o openTurn) {
	if !o.open && !o.blind {
		return
	}
	sd := t.SeatDir(name)
	ents, err := taskdir.SendOrder(sd.Inbox())
	if err != nil {
		e.warn(fmt.Sprintf("munsu cannot read the inbox of seat %s, so mail its last run read in a turn that never ended is not told again: %v", t.tag(name), err))
		return
	}
	n := 0
	for _, d := range ents {
		ack := filepath.Join(sd.Ack(), d.Name())
		if fi, err := os.Lstat(ack); err != nil || !fi.ModTime().After(o.since) {
			continue
		}
		n++
		if o.blind {
			continue
		}
		err := t.dir.Mkdir(sd.Again())
		if err == nil {
			err = t.dir.Rename(ack, filepath.Join(sd.Again(), d.Name()))
		}
		if err != nil {
			e.warn(fmt.Sprintf("seat %s read message %s in a turn that never ended, and munsu cannot tell it again: %v; send it again if it matters", t.tag(name), d.Name(), err))
		}
	}
	if o.blind && n > 0 {
		e.warn(fmt.Sprintf("harness %s reports no turn end, so munsu cannot tell whether seat %s was done with the %s its last run read, and tells it none again; send again what matters", o.harness, t.tag(name), Count(n, "message")))
	}
}
