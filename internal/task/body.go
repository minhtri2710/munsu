package task

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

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
