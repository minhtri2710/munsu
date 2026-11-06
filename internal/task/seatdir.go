package task

import (
	"os"
	"path/filepath"
	"time"

	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/store"
)

// TaskDir is tasks/<id>.
func TaskDir(h store.Home, id string) string { return h.Path("tasks", id) }

// SeatsDir holds the seat dirs of the task dir dir: tasks/<id>, a tasks/.done record or a
// verify task's.
func SeatsDir(dir string) string { return filepath.Join(dir, "seats") }

// SeatAt is seat's dir in the task dir dir.
func SeatAt(dir, seat string) SeatDir { return SeatDir(filepath.Join(SeatsDir(dir), seat)) }

// SeatNames lists the seat dirs in the task dir dir, the lead's excepted; a dir whose name is not
// a seat name munsu could have made is no seat.
func SeatNames(dir string) []string {
	ents, _ := os.ReadDir(SeatsDir(dir))
	var s []string
	for _, d := range ents {
		if d.IsDir() && layout.SeatRE.MatchString(d.Name()) {
			s = append(s, d.Name())
		}
	}
	return s
}

// SeatDir is seat's dir in t's dir.
func (t *Task) SeatDir(seat string) SeatDir { return SeatAt(t.dir, seat) }

// SeatDir is a seat's dir, seats/<seat>; each method is the path of one file or dir in it.
type SeatDir string

func (d SeatDir) at(elem ...string) string {
	return filepath.Join(append([]string{string(d)}, elem...)...)
}

// lead is whether d is the lead's, which keeps its ack and outbox outside rw/.
func (d SeatDir) lead() bool { return filepath.Base(string(d)) == "lead" }

func (d SeatDir) SeatYAML() string   { return d.at("seat.yaml") }
func (d SeatDir) Ident() string      { return d.at("ident") }
func (d SeatDir) Hold() string       { return d.at("hold") }
func (d SeatDir) Held() string       { return d.at("held") }
func (d SeatDir) Released() string   { return d.at("released") }
func (d SeatDir) Exit() string       { return d.at("exit") }
func (d SeatDir) Last() string       { return d.at("last.txt") }
func (d SeatDir) Screen() string     { return d.at("screen.txt") }
func (d SeatDir) Transcript() string { return d.at("transcript") }
func (d SeatDir) Brief() string      { return d.at("brief.md") }
func (d SeatDir) Work() string       { return d.at("work") }
func (d SeatDir) Cfg() string        { return d.at("cfg") }
func (d SeatDir) GitConfig() string  { return d.at("gitconfig") }
func (d SeatDir) Inbox() string      { return d.at("inbox") }
func (d SeatDir) Handin() string     { return d.at("handin") }
func (d SeatDir) Req() string        { return d.at("req") }
func (d SeatDir) Retry() string      { return d.at("retry") }
func (d SeatDir) Files() string      { return d.at("files") }
func (d SeatDir) Verdict() string    { return d.at("verdict") }
func (d SeatDir) Rung() string       { return d.at("rung") }
func (d SeatDir) Busy() string       { return d.at("rw", "busy") }
func (d SeatDir) Done() string       { return d.at("rw", "done") }
func (d SeatDir) Status() string     { return d.at("rw", "status") }

// AnsweredHandin is answered/handin, where the watcher keeps the seat's answered hand-ins.
func (d SeatDir) AnsweredHandin() string { return d.at("answered", "handin") }

// ReqIn is rw/req, where the seat's munsu writes its requests.
func (d SeatDir) ReqIn() string { return d.at("rw", "req") }

// Ack is rw/ack, or the lead's ack.
func (d SeatDir) Ack() string {
	if d.lead() {
		return d.at("ack")
	}
	return d.at("rw", "ack")
}

// Outbox is rw/outbox, or the lead's outbox.
func (d SeatDir) Outbox() string {
	if d.lead() {
		return d.at("outbox")
	}
	return d.at("rw", "outbox")
}

// ReadSeat reads d's seat.yaml, then its ident, and nothing more: the watcher's read on each
// tick.
func (d SeatDir) ReadSeat() (*Seat, pane.Ident, error) {
	st, id := &Seat{}, pane.Ident{}
	err := store.ReadYAML(d.SeatYAML(), 1<<20, st)
	if err == nil {
		err = store.ReadYAML(d.Ident(), 1<<20, &id)
	}
	return st, id, err
}

// SeatState is what ls and attach read of a seat's dir. Each Err is its read's error, a missing
// file's included, so the caller decides; Hold and Done are whether hold and rw/done exist.
// Status is ReadStatus's, which reads a status that does not parse as none.
type SeatState struct {
	Seat     Seat
	SeatErr  error
	Ident    pane.Ident
	IdentErr error
	Hold     bool
	HoldErr  error
	Held     int
	HeldErr  error
	Busy     []byte
	BusyErr  error
	Done     bool
	DoneErr  error
	Status   SeatStatus
	// Last is last.txt's mod time.
	Last    time.Time
	LastErr error
}

// Read reads d's SeatState.
func (d SeatDir) Read() SeatState {
	var s SeatState
	s.SeatErr = store.ReadYAML(d.SeatYAML(), 1<<20, &s.Seat)
	s.IdentErr = store.ReadYAML(d.Ident(), 1<<20, &s.Ident)
	_, s.HoldErr = os.Lstat(d.Hold())
	held, err := os.ReadDir(d.Held())
	s.Held, s.HeldErr = len(held), err
	s.Busy, s.BusyErr = store.ReadNoFollow(d.Busy(), 256)
	_, s.DoneErr = os.Lstat(d.Done())
	s.Hold, s.Done = s.HoldErr == nil, s.DoneErr == nil
	s.Status = ReadStatus(d)
	if fi, err := os.Stat(d.Last()); err == nil {
		s.Last = fi.ModTime()
	} else {
		s.LastErr = err
	}
	return s
}
