package snapshot

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// feedRead is the most of a run's output one read takes; feedKeep the lines a Feed keeps.
const (
	feedRead = 1 << 20
	feedKeep = task.ScreenLines
)

// Feed follows one headless seat's runs as harness.Activity shows them, for munsu view and the
// dashboard: a Build whose In.Feed follows a seat reads only what its run wrote since the last
// read, from the offset it reached, at most feedRead bytes, so a lag skips the oldest bytes and
// says so, and a line cut between two reads is read whole. A new generation of the seat, or a
// task under the same id with another uuid, starts it over. It writes nothing and acks nothing:
// a Feed dropped mid-run leaves the run as it is. Its methods are safe for concurrent use.
type Feed struct {
	mu sync.Mutex
	feed
}

// feed is a Feed's state, which Follow resets whole.
type feed struct {
	tag, uuid   string
	gen         int
	off         int64
	part        []byte
	skip        bool
	lines       []string
	total, took int
	note        string
	// shown is the seat's state line Changes last gave.
	shown string
}

// Follow points f at seat tag, <id>/<seat>; another seat than the one it followed starts it
// over.
func (f *Feed) Follow(tag string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if tag != f.tag {
		f.feed = feed{tag: tag}
	}
}

// pin binds f to task uuid at its first read and returns the uuid it follows.
func (f *Feed) pin(uuid string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uuid == "" {
		f.uuid = uuid
	}
	return f.uuid
}

// Window is the last lines f read, and why it cannot read the seat's activity, if it cannot.
func (f *Feed) Window() ([]string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.lines...), f.note
}

// Take is the lines f read since the last Take, with a line saying how many it no longer keeps.
func (f *Feed) Take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.total - f.took
	f.took = f.total
	var out []string
	if n > len(f.lines) {
		out, n = append(out, fmt.Sprintf("… %d lines this view did not keep", n-len(f.lines))), len(f.lines)
	}
	return append(out, f.lines[len(f.lines)-n:]...)
}

// Changes is what s, a snapshot Build read with f, shows of f's seat since the last call: its
// state line when its state, exit, usage, step or activity note changed, then the activity read
// since.
func (f *Feed) Changes(s Snapshot) []string {
	f.mu.Lock()
	id, seat, _ := strings.Cut(f.tag, "/")
	line := ""
	for _, t := range s.Tasks {
		if i := slices.IndexFunc(t.Seats, func(sv Seat) bool { return sv.Name == seat }); t.ID == id && i >= 0 {
			sv := t.Seats[i]
			line = string(sv.State)
			for _, p := range []string{sv.Exit, sv.ExitUnreadable, sv.DeadStep, sv.EndStep} {
				if p != "" {
					line += "; " + p
				}
			}
			if sv.Usage != nil {
				line += "; spent " + UsageText(*sv.Usage)
			}
		}
	}
	if s.ActivityNote != "" {
		line += "; " + s.ActivityNote
	}
	var out []string
	if line != f.shown {
		f.shown, out = line, []string{f.tag + " " + line}
	}
	f.mu.Unlock()
	return append(out, f.Take()...)
}

func (f *Feed) add(l string) {
	if f.lines = append(f.lines, l); len(f.lines) > feedKeep {
		f.lines = f.lines[1:]
	}
	f.total++
}

// read reads what seat tag of t, whose dir is d, wrote to its run's output since the last read,
// unless f follows another seat.
func (f *Feed) read(e task.Env, t *task.Task, tag string, d taskdir.SeatDir) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tag != tag {
		return false
	}
	st, err := d.Seat()
	if err != nil {
		f.note = "its activity cannot be read: " + esc.OneLine(err.Error())
		return true
	}
	if f.uuid != t.UUID || f.gen != st.Gen {
		if f.uuid != "" && f.uuid != t.UUID {
			f.add("task " + t.ID + " started anew under the same id")
		}
		f.uuid, f.gen, f.off, f.part, f.skip, f.note = t.UUID, st.Gen, 0, nil, false, ""
		if st.Gen > 0 {
			f.add(fmt.Sprintf("run %d", st.Gen))
		}
	}
	a, err := harness.Load(st.Harness, e.Home.Harnesses())
	switch {
	case err == nil && !a.SupportsHeadless():
		err = fmt.Errorf("harness %s has no headless block", st.Harness)
	case err == nil:
		var out *os.File
		if out, err = store.OpenNoFollow(d.HeadlessOut()); err == nil {
			err = f.scan(out, a.HeadlessFormat())
			out.Close()
		} else if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	}
	f.note = ""
	if err != nil {
		f.note = "its activity cannot be read: " + esc.OneLine(err.Error())
	}
	return true
}

func (f *Feed) scan(out *os.File, format string) error {
	fi, err := out.Stat()
	if err != nil {
		return err
	}
	size := fi.Size()
	if size < f.off {
		f.off, f.part, f.skip = 0, nil, false
		f.add("its output started over")
	}
	if size-f.off > feedRead {
		f.add(fmt.Sprintf("… %d bytes of output skipped", size-feedRead-f.off))
		f.off, f.part, f.skip = size-feedRead, nil, true
	}
	b, err := io.ReadAll(io.NewSectionReader(out, f.off, size-f.off))
	if err != nil {
		return err
	}
	f.off += int64(len(b))
	for {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			break
		}
		line := append(f.part, b[:i]...)
		b, f.part = b[i+1:], nil
		if f.skip {
			f.skip = false
			continue
		}
		for _, l := range harness.Activity(format, line) {
			f.add(l)
		}
	}
	if !f.skip {
		if f.part = append(f.part, b...); len(f.part) > feedRead {
			f.part, f.skip = nil, true
		}
	}
	return nil
}
