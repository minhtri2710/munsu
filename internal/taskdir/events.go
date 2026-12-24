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
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/store"
)

// Event kinds a task's journal records.
const (
	EventTaskStarted      = "task.started"
	EventHandinUnreviewed = "handin.unreviewed"
	EventRoundOpened      = "round.opened"
	EventRoundClosed      = "round.closed"
	EventFailDismissed    = "fail.dismissed"
	EventChecksPassed     = "checks.passed"
	EventChecksFailed     = "checks.failed"
	EventDeliveryRetried  = "delivery.retried"
	EventExchangeOpened   = "exchange.opened"
	EventExchangeSettled  = "exchange.settled"
	// EventSeatLaunched is one generation of a seat, recorded once its seat.yaml names it and
	// before its process starts.
	EventSeatLaunched      = "seat.launched"
	EventHeadlessCompleted = "headless.completed"
	EventTaskStopped       = "task.stopped"
	// EventTerminalTyping and EventTerminalTyped begin and end one session of typing into a
	// seat's pane from the workbench. Their detail holds counts, never what was typed.
	EventTerminalTyping = "terminal.typing"
	EventTerminalTyped  = "terminal.typed"
	// EventSeatInterrupted is the workbench pressing a seat's interrupt key, and then whether
	// the session file showed the turn stopped.
	EventSeatInterrupted = "seat.interrupted"
)

// EventKinds are every kind a journal records.
var EventKinds = []string{EventTaskStarted, EventHandinUnreviewed, EventRoundOpened, EventRoundClosed, EventFailDismissed,
	EventChecksPassed, EventChecksFailed, EventDeliveryRetried, EventExchangeOpened, EventExchangeSettled, EventSeatLaunched, EventHeadlessCompleted,
	EventTerminalTyping, EventTerminalTyped, EventSeatInterrupted, EventTaskStopped}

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
	// Gen and Harness are a seat.launched or headless.completed event's: the seat generation it
	// is of and the harness that runs it. A seat.interrupted event has Gen too, and Turn, the
	// turn its key was sent into.
	Turn    string `json:"turn,omitempty"`
	Gen     int    `json:"gen,omitempty"`
	Harness string `json:"harness,omitempty"`
	// Usage is what a headless.completed event's run reported spending, and Denied how many of
	// its agent's requests munsu denied, nil when the run's output does not tell.
	Usage  *Usage `json:"usage,omitempty"`
	Denied *int   `json:"denied,omitempty"`
	// Policy is what a seat.launched event's generation was launched under.
	Policy *Policy `json:"policy,omitempty"`
}

// Policy is what munsu launched one generation of a seat under. It holds no argument or path,
// and no conversation id but the one a rewind left, any of which a journal reader has no need of.
type Policy struct {
	Mode   string `json:"mode"`
	Access string `json:"access"`
	// Isolated is whether the harness runs without the project's own agent config.
	Isolated bool `json:"isolated"`
	// Resumed is whether the generation takes the seat's conversation back.
	Resumed bool `json:"resumed"`
	// ForkedFrom is the <task>/<seat> whose conversation the generation starts as a copy of.
	ForkedFrom string `json:"forked_from,omitempty"`
	// RewoundFrom is the conversation a rewind left, and RewoundTo the entry it cut the copy the
	// generation starts on at.
	RewoundFrom string `json:"rewound_from,omitempty"`
	RewoundTo   string `json:"rewound_to,omitempty"`
	Model       string `json:"model,omitempty"`
	Effort      string `json:"effort,omitempty"`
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
	seq, size, needsNL, err := journalTail(f)
	if err != nil {
		return Event{}, err
	}
	ev.Seq = seq + 1
	line, err := json.Marshal(ev)
	if err != nil {
		return Event{}, err
	}
	if needsNL {
		line = append([]byte{'\n'}, line...)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		return Event{}, fmt.Errorf("append to %s: %w", d.Events(), err)
	}
	if err := f.Sync(); err != nil {
		return Event{}, fmt.Errorf("sync %s: %w", d.Events(), err)
	}
	if size == 0 {
		_ = store.SyncDir(filepath.Dir(d.Events()))
	}
	return ev, nil
}

// journalTail is the last whole event's seq (0 for none), f's size before append, and whether
// f is non-empty without a trailing newline. It reads eventTail bytes first and only walks
// backward in chunks when a torn or non-event tail spans more than eventTail bytes.
func journalTail(f *os.File) (seq, size int64, needsNL bool, err error) {
	fi, err := f.Stat()
	if err != nil {
		return 0, 0, false, err
	}
	size = fi.Size()
	if size == 0 {
		return 0, 0, false, nil
	}
	end := size
	buf := make([]byte, min(size, eventTail))
	var carry []byte
	for end > 0 {
		start := max(int64(0), end-int64(len(buf)))
		chunk := buf[:end-start]
		if _, err := f.ReadAt(chunk, start); err != nil && !errors.Is(err, io.EOF) {
			return 0, 0, false, err
		}
		if end == size {
			needsNL = chunk[len(chunk)-1] != '\n'
		}
		nl := bytes.LastIndexByte(chunk, '\n')
		if nl < 0 {
			// No newline in this chunk: prepend to carry if we already saw a terminating newline,
			// capped so an arbitrarily long non-event line stays bounded in memory.
			if carry != nil && len(chunk)+len(carry) <= eventLine {
				carry = append(append(make([]byte, 0, len(chunk)+len(carry)), chunk...), carry...)
			} else {
				carry = nil
			}
			if start == 0 && len(carry) > 0 {
				if seq := eventSeq(carry); seq > 0 {
					return seq, size, needsNL, nil
				}
			}
			end = start
			continue
		}
		// The suffix after the last newline in chunk pairs with carry (which ends at a newline
		// in a later chunk); before the first newline is seen, carry is nil so a torn tail is skipped.
		if carry != nil {
			suffix := chunk[nl+1:]
			if len(suffix)+len(carry) <= eventLine {
				line := make([]byte, 0, len(suffix)+len(carry))
				line = append(line, suffix...)
				line = append(line, carry...)
				if seq := eventSeq(line); seq > 0 {
					return seq, size, needsNL, nil
				}
			}
		}
		// Whole lines terminated within chunk[:nl+1].
		lines := bytes.Split(chunk[:nl], []byte("\n"))
		first := 1
		if start == 0 {
			first = 0
		}
		for i := len(lines) - 1; i >= first; i-- {
			if seq := eventSeq(lines[i]); seq > 0 {
				return seq, size, needsNL, nil
			}
		}
		// lines[0] is terminated by a newline in this chunk, so carry it left (even when empty,
		// so the previous chunk's suffix after its last newline is known to end at a newline).
		if start > 0 && len(lines[0]) <= eventLine {
			carry = append(make([]byte, 0, len(lines[0])), lines[0]...)
		} else {
			carry = nil
		}
		end = start
	}
	return 0, size, needsNL, nil
}

func eventSeq(line []byte) int64 {
	var ev Event
	if json.Unmarshal(line, &ev) == nil && ev.Seq > 0 {
		return ev.Seq
	}
	return 0
}

// EventsSize is the journal's size in bytes, 0 for none: an offset that every event appended
// later lies past.
func (d Dir) EventsSize() (int64, error) {
	f, err := d.openRegular(d.Events())
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// LastSeq is the seq of the journal's last whole event, 0 for none; ok is false when the task has
// no journal. It reads the journal's end, not its history.
func (d Dir) LastSeq() (seq int64, ok bool, err error) {
	f, err := d.openRegular(d.Events())
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	} else if err != nil {
		return 0, false, err
	}
	defer f.Close()
	seq, _, _, err = journalTail(f)
	return seq, err == nil, err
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
	f, err := d.openRegular(d.Events())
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
	f, err := d.openRegular(d.Events())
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
	r := lineReader(io.NewSectionReader(f, at-1, hi-at+1))
	defer putLineReader(r)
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

// lineReaders keeps the eventLine-sized readers of journal reads, which a page of many runs'
// journals would otherwise allocate one apiece.
var lineReaders = sync.Pool{New: func() any { return bufio.NewReaderSize(nil, eventLine) }}

// lineReader is a pooled reader of f; the caller gives it back with putLineReader once done with
// its lines.
func lineReader(f io.Reader) *bufio.Reader {
	r := lineReaders.Get().(*bufio.Reader)
	r.Reset(f)
	return r
}

// putLineReader gives r back to the pool, holding no file.
func putLineReader(r *bufio.Reader) {
	r.Reset(nil)
	lineReaders.Put(r)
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
	r := lineReader(f)
	defer putLineReader(r)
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
