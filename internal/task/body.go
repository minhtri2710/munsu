package task

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// A body's sections: `## Next` holds the actions it hands on, `## Remember` what reaches only
// the lead.
const (
	NextSection     = "Next"
	RememberSection = "Remember"
)

// section is the text under a body's `## <name>` heading, up to the next level 1 or 2 heading.
func section(body, name string) string {
	in, _ := split(body, name)
	return strings.TrimSpace(in)
}

func Remember(body string) string { return section(body, RememberSection) }

// Shared is a body without its `## Remember` section: what notices and other seats get.
func Shared(body string) string {
	_, out := split(body, RememberSection)
	return out
}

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

// NextLines are the first nine lines of a body's `## Next` section, one action each.
func NextLines(body string) []string {
	var out []string
	for _, l := range strings.Split(esc.Strip(section(body, NextSection)), "\n") {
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

// LatestBody is the seat's newest body in files/, "" when it has none; err is a files/ or body
// that cannot be read.
func LatestBody(d taskdir.SeatDir) (string, error) {
	dir := d.Files()
	ents, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	var newest os.FileInfo
	for _, d := range ents {
		if fi, err := d.Info(); err == nil && fi.Mode().IsRegular() && (newest == nil || fi.ModTime().After(newest.ModTime())) {
			newest = fi
		}
	}
	if newest == nil {
		return "", nil
	}
	b, err := store.ReadNoFollow(filepath.Join(dir, newest.Name()), taskdir.MaxBody)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return string(b), err
}
