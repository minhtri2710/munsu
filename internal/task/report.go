package task

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// Status is the seat side of munsu status: it replaces the seat's rw/status whole. No text and
// no percent clears it.
func Status(e Env, text string, percent *int) error {
	switch {
	case e.Seat == "":
		return errors.New("munsu status runs inside a seat; read the seats' status with munsu ls")
	case percent != nil && (*percent < 0 || *percent > 100):
		return fmt.Errorf("--percent is %d; give 0 to 100", *percent)
	case strings.ContainsAny(text, "\r\n"):
		return fmt.Errorf("the -m text holds a line break; a status is one line, so send the rest with munsu send %s TEXT", e.Up())
	case len(text) > taskdir.StatusCap:
		return fmt.Errorf("the -m text is %d bytes, over the %d-byte cap; shorten it", len(text), taskdir.StatusCap)
	}
	err := store.WriteYAML(taskdir.Dir(e.Home.Tasks(e.Task)).Seat(e.Seat).Status(), taskdir.SeatStatus{Text: text, Percent: percent})
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("seat %s/%s no longer exists, so there is no status to set; check the task with munsu ls", esc.Strip(e.Task), esc.Strip(e.Seat))
	}
	return err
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
	for _, l := range strings.Split(esc.Strip(Section(body, "Next")), "\n") {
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

// LatestBody is the seat's newest hand-in or verdict body in its files/.
func LatestBody(d taskdir.SeatDir) string {
	dir := d.Files()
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
	b, _ := store.ReadNoFollow(filepath.Join(dir, newest.Name()), taskdir.MaxBody)
	return string(b)
}
