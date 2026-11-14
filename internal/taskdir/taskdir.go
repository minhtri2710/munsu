// Package taskdir is the file protocol of a task dir: the files seats, task and the watcher
// exchange there, each with its one writer and reader.
package taskdir

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/minhtri2710/munsu/internal/store"
)

// Dir is a task dir: tasks/<id>, a tasks/.done record or a verify task's. Each method is the path
// of one file or dir in it.
type Dir string

func (d Dir) at(elem ...string) string {
	return filepath.Join(append([]string{string(d)}, elem...)...)
}

func (d Dir) TaskYAML() string     { return d.at("task.yaml") }
func (d Dir) LayoutYAML() string   { return d.at("layout.yaml") }
func (d Dir) Brief() string        { return d.at("brief.md") }
func (d Dir) Roles() string        { return d.at("roles") }
func (d Dir) Round() string        { return d.at("round") }
func (d Dir) PendingApply() string { return d.at("pending-apply.yaml") }
func (d Dir) StopReason() string   { return d.at("stop-reason") }

// StopPending holds the stop that failed or refused after its kills, as a tree's release or the rescue
// fetch does, its command to run again and the seat it was for, written then and removed once a stop of that seat gets past its teardown.
func (d Dir) StopPending() string { return d.at("stop-pending") }
func (d Dir) Seats() string       { return d.at("seats") }

// Spawning is spawning/<seat>, the marker a spawn flocks while the seat is not yet running: a seat
// whose marker is held reads starting. The seat dir may not exist yet, so the marker is not in it.
func (d Dir) Spawning(seat string) string { return d.at("spawning", seat) }

// Role is roles/<role>.md, the role's prompt.
func (d Dir) Role(role string) string { return d.at("roles", role+".md") }

// Status is status/<plugin>, the status line of plugin's last tick.
func (d Dir) Status(plugin string) string { return d.at("status", plugin) }

// Hooks holds the markers of notices whose notice hooks have yet to end, each hooks/<key>
// holding its notice's text; it moves with the task dir into its record.
func (d Dir) Hooks() string { return d.at("hooks") }

func (d Dir) Hook(k string) string { return d.at("hooks", k) }

func (d Dir) Seat(seat string) SeatDir { return SeatDir(d.at("seats", seat)) }

// SeatNames lists the seat dirs in d, the lead's excepted; a dir whose name is not a seat name
// munsu could have made is no seat.
func (d Dir) SeatNames() []string {
	ents, _ := os.ReadDir(d.Seats())
	var s []string
	for _, e := range ents {
		if _, ok := ParseName(e.Name()); e.IsDir() && ok {
			s = append(s, e.Name())
		}
	}
	return s
}

// AllSeatNames is SeatNames, then Lead.
func (d Dir) AllSeatNames() []string { return append(d.SeatNames(), Lead) }

// Mkdir makes p, a dir inside d, one dir below d at a time, but never d, so a call on a task a
// stop moved away fails with fs.ErrNotExist and makes no ghost dir at its old place.
func (d Dir) Mkdir(p string) error {
	rel, err := filepath.Rel(string(d), p)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return fmt.Errorf("%s is not inside task dir %s", p, d)
	}
	root := string(d)
	for _, e := range strings.Split(rel, string(filepath.Separator)) {
		root = filepath.Join(root, e)
		if err := os.Mkdir(root, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return nil
}

// Temp creates a file in dir that readers of dir skip until it is renamed or linked.
func Temp(dir string) (*os.File, error) { return os.CreateTemp(dir, store.TempPrefix+"*") }

func IsTemp(name string) bool { return strings.HasPrefix(name, store.TempPrefix) }

// Answered is where the watcher keeps consumed hand-in or request p, in a seat's handin/ or
// req/, once it is answered: seats/<s>/answered/<handin|req>/<name>. A p left beside its answer
// is answered too.
func Answered(p string) string {
	dir, name := filepath.Split(p)
	seat, kind := filepath.Split(filepath.Clean(dir))
	return filepath.Join(seat, "answered", kind, name)
}

// RecordName is the name of the tasks/.done record of task id stopped at sec, in UTC seconds.
func RecordName(id string, sec int64) string { return fmt.Sprintf("%s.%d", id, sec) }

func ParseRecord(name string) (id string, sec int64, ok bool) {
	i := strings.LastIndex(name, ".")
	if i < 0 || strings.Trim(name[i+1:], "0123456789") != "" {
		return "", 0, false
	}
	sec, err := strconv.ParseInt(name[i+1:], 10, 64)
	return name[:i], sec, err == nil
}
