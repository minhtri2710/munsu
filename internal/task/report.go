package task

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
)

// StatusCap is the byte cap on a seat's status line.
const StatusCap = 200

// SeatStatus is rw/status, a seat's own report of its progress (munsu status).
type SeatStatus struct {
	Text    string `yaml:"text,omitempty"`
	Percent *int   `yaml:"percent,omitempty"`
}

// Status is the seat side of munsu status: it replaces the seat's rw/status whole. No text and
// no percent clears it.
func Status(e Env, text string, percent *int) error {
	switch {
	case e.Seat == "":
		return errors.New("munsu status runs inside a seat; read the seats' status with munsu ls")
	case percent != nil && (*percent < 0 || *percent > 100):
		return fmt.Errorf("--percent is %d; give 0 to 100", *percent)
	case strings.ContainsAny(text, "\r\n"):
		return errors.New("the -m text holds a line break; a status is one line, so send the rest with munsu send lead")
	case len(text) > StatusCap:
		return fmt.Errorf("the -m text is %d bytes, over the %d-byte cap; shorten it", len(text), StatusCap)
	}
	err := store.WriteYAML(e.Home.Path("tasks", e.Task, "seats", e.Seat, "rw", "status"), SeatStatus{text, percent})
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("seat %s/%s no longer exists, so there is no status to set; check the task with munsu ls", plugin.Strip(e.Task), plugin.Strip(e.Seat))
	}
	return err
}

// ReadStatus reads a seat's rw/status, which the seat may also write by hand: a file that does
// not parse reads as none, the text keeps its first line within the cap, stripped of control
// bytes, and a percent outside 0..100 is dropped.
func ReadStatus(h store.Home, id, seat string) SeatStatus {
	var s SeatStatus
	if store.ReadYAML(h.Path("tasks", id, "seats", seat, "rw", "status"), 1<<10, &s) != nil {
		return SeatStatus{}
	}
	line, _, _ := strings.Cut(plugin.Strip(s.Text), "\n")
	s.Text = strings.TrimSpace(strings.ToValidUTF8(line[:min(len(line), StatusCap)], ""))
	if s.Percent != nil && (*s.Percent < 0 || *s.Percent > 100) {
		s.Percent = nil
	}
	return s
}

// Section is the text under a body's `## <name>` heading, up to the next level 1 or 2 heading.
func Section(body, name string) string {
	in, _ := split(body, name)
	return strings.TrimSpace(in)
}

// Without is the body with its `## <name>` sections, headings included, left out.
func Without(body, name string) string {
	_, out := split(body, name)
	return out
}

// split parts a body's lines into those of its `## <name>` sections, headings dropped, and the
// rest, in order. A level 1 or 2 heading ends a section.
func split(body, name string) (in, out string) {
	var ins, outs []string
	inside := false
	for _, l := range strings.Split(body, "\n") {
		if strings.HasPrefix(l, "# ") || strings.HasPrefix(l, "## ") {
			if inside = strings.TrimSpace(l) == "## "+name; inside {
				continue
			}
		}
		if inside {
			ins = append(ins, l)
		} else {
			outs = append(outs, l)
		}
	}
	return strings.Join(ins, "\n"), strings.Join(outs, "\n")
}

// NextLines are the first nine lines of a body's `## Next` section, one action each, list
// markers removed and stripped of control bytes.
func NextLines(body string) []string {
	var out []string
	for _, l := range strings.Split(plugin.Strip(Section(body, "Next")), "\n") {
		l = strings.TrimSpace(l)
		if n, rest, ok := strings.Cut(l, ". "); ok && n != "" && strings.Trim(n, "0123456789") == "" {
			l = rest
		} else if rest, ok := strings.CutPrefix(l, "- "); ok {
			l = rest
		} else if rest, ok := strings.CutPrefix(l, "* "); ok {
			l = rest
		}
		if l = strings.TrimSpace(l); l != "" && len(out) < 9 {
			out = append(out, l)
		}
	}
	return out
}

// LatestBody is the seat's newest hand-in, verdict or synthesis body in seats/<s>/files/.
func LatestBody(h store.Home, id, seat string) string {
	dir := h.Path("tasks", id, "seats", seat, "files")
	ents, _ := os.ReadDir(dir)
	var newest os.FileInfo
	for _, d := range ents {
		if fi, err := d.Info(); err == nil && fi.Mode().IsRegular() && (newest == nil || fi.ModTime().After(newest.ModTime())) {
			newest = fi
		}
	}
	if newest == nil {
		return ""
	}
	b, _ := store.ReadNoFollow(filepath.Join(dir, newest.Name()), 256<<10)
	return string(b)
}
