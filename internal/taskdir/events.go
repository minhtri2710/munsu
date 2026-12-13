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
	fi, err := f.Stat()
	if err != nil {
		return Event{}, err
	}
	n := min(fi.Size(), eventTail)
	tail := make([]byte, n)
	if _, err := f.ReadAt(tail, fi.Size()-n); err != nil && !errors.Is(err, io.EOF) {
		return Event{}, err
	}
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
	f, err := store.OpenNoFollow(d.Events())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Event
	r := bufio.NewReaderSize(f, eventLine)
	for {
		line, err := r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = r.ReadSlice('\n')
			}
			continue
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			return out, err
		}
		var ev Event
		if json.Unmarshal(line, &ev) == nil && ev.Seq > after {
			out = append(out, ev)
		}
	}
}

// capUTF8 cuts s to at most n bytes at a rune start.
func capUTF8(s string, n int) string {
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}
