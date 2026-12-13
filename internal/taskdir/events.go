package taskdir

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/store"
)

// Event kinds a task's journal records.
const (
	EventTaskStarted       = "task.started"
	EventRoundOpened       = "round.opened"
	EventRoundClosed       = "round.closed"
	EventExchangeOpened    = "exchange.opened"
	EventExchangeSettled   = "exchange.settled"
	EventHeadlessCompleted = "headless.completed"
	EventTaskStopped       = "task.stopped"
)

const (
	// eventDetail is the most bytes of an event's detail.
	eventDetail = 512
	// eventTail is how much of the journal's end an append reads for the last seq; it holds
	// more than one whole line.
	eventTail = 4 << 10
	// eventLine is the longest line a reader takes.
	eventLine = 64 << 10
)

// Event is one line of events.jsonl. Seq starts at 1 and grows by one per append.
type Event struct {
	Seq      int64     `json:"seq"`
	Time     time.Time `json:"time"`
	Kind     string    `json:"kind"`
	Seat     string    `json:"seat,omitempty"`
	Round    int       `json:"round,omitempty"`
	Exchange string    `json:"exchange,omitempty"`
	Detail   string    `json:"detail,omitempty"`
	// Gen, Harness and Usage are a headless.completed event's: the seat generation whose run
	// it counts, the harness that ran it, and what the run reported spending.
	Gen     int    `json:"gen,omitempty"`
	Harness string `json:"harness,omitempty"`
	Usage   *Usage `json:"usage,omitempty"`
}

// Events is events.jsonl, the task's append-only journal; it moves with the task dir into its
// record. Any writer of the task dir appends to it, under the file's own flock, which is taken
// last and held for one write, so it never waits on a task flock.
func (d Dir) Events() string { return d.at("events.jsonl") }

// AppendEvent appends ev with the next seq, stamped now when its Time is zero, and returns it
// as written. A torn last line, from a writer that died mid-write, is ended first and skipped.
func (d Dir) AppendEvent(ev Event) (Event, error) {
	if ev.Time.IsZero() {
		ev.Time = time.Now()
	}
	ev.Time = ev.Time.UTC()
	if ev.Detail = esc.OneLine(ev.Detail); len(ev.Detail) > eventDetail {
		ev.Detail = capUTF8(ev.Detail, eventDetail)
	}
	f, err := store.LockFile(syscall.LOCK_EX, func() (*os.File, error) {
		return d.OpenFile(d.Events(), os.O_RDWR|os.O_CREATE|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	})
	if err != nil {
		return Event{}, err
	}
	defer store.Unflock(f)
	tail, err := readTail(f)
	if err != nil {
		return Event{}, err
	}
	n := len(tail)
	ev.Seq = lastSeq(tail) + 1
	line, err := json.Marshal(ev)
	if err != nil {
		return Event{}, err
	}
	if n > 0 && tail[n-1] != '\n' {
		line = append([]byte{'\n'}, line...)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		return Event{}, fmt.Errorf("append to %s: %w", d.Events(), err)
	}
	return ev, nil
}

// readTail is the last eventTail bytes of f.
func readTail(f *os.File) ([]byte, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	n := min(fi.Size(), eventTail)
	tail := make([]byte, n)
	if _, err := f.ReadAt(tail, fi.Size()-n); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return tail, nil
}

// EventsSize is the journal's size in bytes, 0 for none: an offset that every event appended
// later lies past.
func (d Dir) EventsSize() (int64, error) {
	fi, err := os.Lstat(d.Events())
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	return fi.Size(), err
}

// lastSeq is the seq of the last whole event line in tail, 0 for none.
func lastSeq(tail []byte) int64 {
	lines := bytes.Split(tail, []byte("\n"))
	// The last element follows the last newline: empty, or a torn line.
	for i := len(lines) - 2; i >= 0; i-- {
		var ev Event
		if json.Unmarshal(lines[i], &ev) == nil && ev.Seq > 0 {
			return ev.Seq
		}
	}
	return 0
}

// ReadEvents are the journal's events with a seq past after, in order; a task with no journal
// has none. A line not yet ended, or not an event, is skipped.
func (d Dir) ReadEvents(after int64) ([]Event, error) {
	p, err := d.EventPage(0, after, 0)
	return p.Events, err
}

// EventPage is one read of the journal: its events with a seq past after, oldest first, and
// Next, the byte offset where the next read resumes, just past the last line it took. A line
// not yet ended is left to that read. More is set when a read with a limit stopped at an event
// past it.
type EventPage struct {
	Events []Event
	Next   int64
	More   bool
}

// EventPage reads the journal from byte offset on, a line start such as SeekEvents or an earlier
// page's Next gives: its events with a seq past after, at most limit of them when limit > 0.
func (d Dir) EventPage(offset, after int64, limit int) (EventPage, error) {
	f, err := store.OpenNoFollow(d.Events())
	if errors.Is(err, fs.ErrNotExist) {
		return EventPage{Next: offset}, nil
	} else if err != nil {
		return EventPage{Next: offset}, err
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return EventPage{Next: offset}, err
	}
	return scanEvents(f, offset, after, limit)
}

// SeekEvents is a line start of the journal before its first event with a seq past after, found
// by bisection, since seq grows along the file; a read from it skips the history before after
// without reading it.
func (d Dir) SeekEvents(after int64) (int64, error) {
	f, err := store.OpenNoFollow(d.Events())
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	// Every event before lo has a seq of after or less; hi only bounds the search.
	lo, hi := int64(0), fi.Size()
	for hi-lo > eventTail {
		mid := lo + (hi-lo)/2
		ev, end, err := firstEvent(f, mid, hi)
		if err != nil {
			return 0, err
		}
		if ev.Seq != 0 && ev.Seq <= after {
			lo = end
		} else {
			hi = mid
		}
	}
	return lo, nil
}

// firstEvent is the first whole event line of f that starts at or after at, the line before at
// skipped, and before hi; end is where that line ends. A zero Event is none.
func firstEvent(f io.ReaderAt, at, hi int64) (ev Event, end int64, err error) {
	r := bufio.NewReaderSize(io.NewSectionReader(f, at-1, hi-at+1), eventLine)
	end = at - 1
	for first := true; ; first = false {
		n, line, err := readLine(r)
		end += n
		if errors.Is(err, io.EOF) {
			return Event{}, 0, nil
		} else if err != nil {
			return Event{}, 0, err
		}
		if !first && line != nil && json.Unmarshal(line, &ev) == nil && ev.Seq > 0 {
			return ev, end, nil
		}
	}
}

// readLine reads one line of r ended by a newline, n bytes; line is nil for one longer than
// eventLine. At io.EOF the bytes read are a line not yet ended.
func readLine(r *bufio.Reader) (n int64, line []byte, err error) {
	line, err = r.ReadSlice('\n')
	n = int64(len(line))
	if !errors.Is(err, bufio.ErrBufferFull) {
		return n, line, err
	}
	for errors.Is(err, bufio.ErrBufferFull) {
		line, err = r.ReadSlice('\n')
		n += int64(len(line))
	}
	return n, nil, err
}

// scanEvents reads the lines of f, which is at byte offset off.
func scanEvents(f io.Reader, off, after int64, limit int) (EventPage, error) {
	p := EventPage{Next: off}
	r := bufio.NewReaderSize(f, eventLine)
	for {
		n, line, err := readLine(r)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			return p, err
		}
		var ev Event
		if line != nil && json.Unmarshal(line, &ev) == nil && ev.Seq > after {
			if limit > 0 && len(p.Events) == limit {
				p.More = true
				return p, nil
			}
			p.Events = append(p.Events, ev)
		}
		p.Next += n
	}
}

// capUTF8 cuts s to at most n bytes at a rune start.
func capUTF8(s string, n int) string {
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}
