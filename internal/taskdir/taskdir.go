// Package taskdir is the file protocol of a task dir: the files seats, task and the watcher
// exchange there, each with its one writer and reader.
package taskdir

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"go.yaml.in/yaml/v3"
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

func (d Dir) Delivery(plugin string) string { return d.at("delivery", plugin+".yaml") }

var sha40RE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^[0-9a-f]{40}$`)
})

// ValidSHA reports whether sha is a 40-character lowercase hex git object ID.
func ValidSHA(sha string) bool { return sha40RE().MatchString(sha) }

// Checks is checks/<sha>.yaml, the SHA-bound required-check evidence file.
// Returns "" if sha is not a valid 40-hex commit SHA.
func (d Dir) Checks(sha string) string {
	if !ValidSHA(sha) {
		return ""
	}
	return d.at("checks", sha+".yaml")
}

// CheckResult records the outcome of one required check command.
type CheckResult struct {
	Name     string   `yaml:"name" json:"name"`
	Command  []string `yaml:"command" json:"command"`
	OK       bool     `yaml:"ok" json:"ok"`
	ExitCode int      `yaml:"exit_code" json:"exit_code"`
	Output   string   `yaml:"output,omitempty" json:"output,omitempty"`
	// TimedOut is a check munsu ended at its timeout, whatever its exit code.
	TimedOut bool      `yaml:"timed_out,omitempty" json:"timed_out,omitempty"`
	At       time.Time `yaml:"at" json:"at"`
}

// CheckRecord records the SHA-bound required-check evidence for a task commit.
type CheckRecord struct {
	UUID    string        `yaml:"uuid" json:"uuid"`
	Sha     string        `yaml:"sha" json:"sha"`
	Passed  bool          `yaml:"passed" json:"passed"`
	Results []CheckResult `yaml:"results" json:"results"`
	At      time.Time     `yaml:"at" json:"at"`
}

// MaxChecksSize bounds a checks/<sha>.yaml read.
const MaxChecksSize = 1 << 20

// ReadChecks reads checks/<sha>.yaml through os.Root so escaping symlinks are refused.
func (d Dir) ReadChecks(sha string) (CheckRecord, error) {
	p := d.Checks(sha)
	if p == "" {
		return CheckRecord{}, fmt.Errorf("invalid check sha %q", sha)
	}
	data, err := d.ReadFile(p, MaxChecksSize)
	if err != nil {
		return CheckRecord{}, err
	}
	var rec CheckRecord
	if err := store.DecodeYAML(data, &rec); err != nil {
		return CheckRecord{}, &store.ParseError{Path: p, Err: err}
	}
	return rec, nil
}

// WriteChecks writes rec to checks/<rec.Sha>.yaml through os.Root.
func (d Dir) WriteChecks(rec CheckRecord) error {
	p := d.Checks(rec.Sha)
	if p == "" {
		return fmt.Errorf("invalid check sha %q", rec.Sha)
	}
	if err := d.Mkdir(filepath.Dir(p)); err != nil {
		return err
	}
	return d.WriteYAML(p, rec)
}

// Hooks holds the markers of notices whose notice hooks have yet to end, each hooks/<key>
// holding its notice's text; it moves with the task dir into its record.
func (d Dir) Hooks() string { return d.at("hooks") }

func (d Dir) Hook(k string) string { return d.at("hooks", k) }

func (d Dir) Seat(seat string) SeatDir { return SeatDir(d.at("seats", seat)) }

// Observed holds observed/<name>.yaml, each a pane munsu reads and did not launch.
func (d Dir) Observed() string { return d.at("observed") }

func (d Dir) ObservedYAML(name string) string { return d.at("observed", name+".yaml") }

// SeatNames lists the seat dirs in d, the lead's excepted; a dir whose name is not a seat name
// munsu could have made is no seat. A missing seats dir holds none; one that cannot be read
// returns its error, so no caller reads a task's seats as gone.
func (d Dir) SeatNames() ([]string, error) {
	ents, err := d.readDir(d.Seats())
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	var s []string
	for _, e := range ents {
		if _, ok := ParseName(e.Name()); e.IsDir() && ok {
			s = append(s, e.Name())
		}
	}
	return s, err
}

// AllSeatNames is SeatNames, then Lead.
func (d Dir) AllSeatNames() ([]string, error) {
	s, err := d.SeatNames()
	return append(s, Lead), err
}

// A seat writes anywhere in tasks/, so it can swap a dir or file below a task dir for a link
// while munsu works there. Every write and remove munsu makes below a task dir therefore goes
// through an os.Root, which refuses a path that leaves its root by a link, at every step and not
// only when the path was checked.
//
// The root is d, opened in two steps. The first opens the seat root that holds d: tasks/ for a
// task dir or a record (tasks/.done/<rec>), verify/ for a verify task. That dir is in the home,
// which no seat writes, so the path to it is not a seat's to swap. The second is OpenRoot of the
// rest of d's path below it (<id>, or .done/<rec>), which follows only links that stay inside
// the seat root. So a task dir, or the .done/ above a record, swapped for a link out of the
// seat root fails, and a task dir a stop moved away fails with fs.ErrNotExist, making no ghost
// dir at its old place. A link that stays inside the root is followed, and a link at the last
// element of a Link, WriteFileExcl or temp name is fs.ErrExist; a Rename or WriteFile replaces
// it.
//
// Reads, and git's own writes below a task dir, are not covered. A caller that makes many writes
// opens the root once with Root and closes it.
func (d Dir) Root() (*os.Root, error) {
	seatRoot, rest := filepath.Dir(string(d)), filepath.Base(string(d))
	if filepath.Base(seatRoot) == ".done" {
		seatRoot, rest = filepath.Dir(seatRoot), filepath.Join(".done", rest)
	}
	parent, err := os.OpenRoot(seatRoot)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	rt, err := parent.OpenRoot(rest)
	var pe *fs.PathError
	if errors.As(err, &pe) {
		// The error names d, not the path below the seat root.
		return nil, &fs.PathError{Op: pe.Op, Path: string(d), Err: pe.Err}
	}
	return rt, err
}

// named re-wraps a root's error so that it names the full path, not the one relative to the
// task dir; errors.Is on fs.ErrNotExist and fs.ErrExist still matches.
func (d Dir) named(err error) error {
	abs := func(p string) string {
		if filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(string(d), p)
	}
	switch e := err.(type) {
	case *fs.PathError:
		return &fs.PathError{Op: e.Op, Path: abs(e.Path), Err: e.Err}
	case *os.LinkError:
		return &os.LinkError{Op: e.Op, Old: abs(e.Old), New: abs(e.New), Err: e.Err}
	}
	return err
}

// do opens d as a root and runs f on the form relative to d of each path in ps, which must be
// inside d and not d.
func (d Dir) do(f func(rt *os.Root, rels []string) error, ps ...string) error {
	rels := make([]string, len(ps))
	for i, p := range ps {
		rel, err := filepath.Rel(string(d), p)
		if err != nil || rel == "." || !filepath.IsLocal(rel) {
			return fmt.Errorf("%s is not inside task dir %s", p, d)
		}
		rels[i] = rel
	}
	rt, err := d.Root()
	if err != nil {
		return err
	}
	defer rt.Close()
	return d.named(f(rt, rels))
}

// Mkdir makes p, a dir inside d, and the dirs above it, but never d.
func (d Dir) Mkdir(p string) error {
	return d.do(func(rt *os.Root, r []string) error { return rt.MkdirAll(r[0], 0o700) }, p)
}

// MkdirIn makes p, a dir inside root, and the dirs above it, but never root, through an os.Root
// at root, which must be a dir no seat can replace: a seat-writable root such as trees/ or cache/.
func MkdirIn(root, p string) error {
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return fmt.Errorf("%s is not inside %s", p, root)
	}
	rt, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer rt.Close()
	return Dir(root).named(rt.MkdirAll(rel, 0o700))
}

// WriteFile is store.WriteFile for p, a file inside d.
func (d Dir) WriteFile(p string, data []byte, perm fs.FileMode) error {
	return d.do(func(rt *os.Root, r []string) error { return store.WriteFileAt(rt, r[0], data, perm) }, p)
}

// WriteFileNoSync is store.WriteFileAtNoSync for p, a file inside d.
func (d Dir) WriteFileNoSync(p string, data []byte, perm fs.FileMode) error {
	return d.do(func(rt *os.Root, r []string) error { return store.WriteFileAtNoSync(rt, r[0], data, perm) }, p)
}

// WriteFileExcl is store.WriteFileExclAt for p, a file inside d.
func (d Dir) WriteFileExcl(p string, data []byte, perm fs.FileMode) error {
	return d.do(func(rt *os.Root, r []string) error { return store.WriteFileExclAt(rt, r[0], data, perm) }, p)
}

// openRegular opens regular file p inside d through os.Root without following symlinks or
// blocking on a fifo.
func (d Dir) openRegular(p string) (*os.File, error) {
	var out *os.File
	err := d.do(func(rt *os.Root, r []string) error {
		f, err := store.OpenNoFollowAt(rt, r[0], p)
		if err != nil {
			return err
		}
		out = f
		return nil
	}, p)
	return out, err
}

// readNoFollow reads regular file p inside d through os.Root using store.OpenNoFollowAt so
// symlinks and non-regular files return store.ErrNotRegular refusals while staying confined to d.
func (d Dir) readNoFollow(p string, max int64) ([]byte, error) {
	f, err := d.openRegular(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readBounded(f, p, max)
}

// readDirAt lists directory rel inside rt, opening with O_DIRECTORY so non-directories fail
// with an "open" PathError while staying confined to rt.
func readDirAt(rt *os.Root, rel string) ([]fs.DirEntry, error) {
	f, err := rt.OpenFile(rel, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		// os.Root.OpenFile emits Op "openat", whereas os.ReadDir emits "open"; doctor, stop, and
		// verify tests pin the "open <path>: not a directory" error format.
		var pe *fs.PathError
		if errors.As(err, &pe) && pe.Op == "openat" {
			return nil, &fs.PathError{Op: "open", Path: pe.Path, Err: pe.Err}
		}
		return nil, err
	}
	defer f.Close()
	ents, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(ents, func(a, b fs.DirEntry) int { return cmp.Compare(a.Name(), b.Name()) })
	return ents, nil
}

// readDir lists directory p inside d through os.Root so escaping symlinks are refused.
func (d Dir) readDir(p string) ([]fs.DirEntry, error) {
	var ents []fs.DirEntry
	err := d.do(func(rt *os.Root, r []string) error {
		var err error
		ents, err = readDirAt(rt, r[0])
		return err
	}, p)
	return ents, err
}

// ListIn lists the dir rt is open at by name, each entry's info read in rt.
func ListIn(rt *os.Root) ([]fs.DirEntry, error) { return readDirAt(rt, ".") }

// OpenReal opens p, a dir inside d, as a root at the dir that is at p, made first with the dirs
// above it when mk is set. A root's own walk follows a link that stays inside d; here no element
// of p below d may be a link. Each element is opened, then its own Lstat must be the dir opened,
// so a link swapped in before or after the open fails, wrapping store.ErrLink, and the root never
// reaches a dir a link led to. The caller closes it.
func (d Dir) OpenReal(p string, mk bool) (*os.Root, error) {
	var out *os.Root
	err := d.do(func(rt *os.Root, r []string) error {
		cur, at := rt, string(d)
		for _, el := range strings.Split(r[0], string(filepath.Separator)) {
			at = filepath.Join(at, el)
			var err error
			if mk {
				if err = cur.Mkdir(el, 0o700); errors.Is(err, fs.ErrExist) {
					err = nil
				}
			}
			var next *os.Root
			if err == nil {
				next, err = RealDir(cur, el, at)
			}
			if cur != rt {
				cur.Close()
			}
			if err != nil {
				return err
			}
			cur = next
		}
		out = cur
		return nil
	}, p)
	return out, err
}

// RealDir opens el, a name in cur at path at, as a root while el is a real dir: a link there, or
// a dir that is not the one opened, fails.
func RealDir(cur *os.Root, el, at string) (*os.Root, error) {
	next, oerr := cur.OpenRoot(el)
	fi, lerr := cur.Lstat(el)
	err := cmp.Or(lerr, oerr)
	switch {
	case lerr == nil && fi.Mode()&fs.ModeSymlink != 0:
		err = fmt.Errorf("%s %w", at, store.ErrLink)
	case err == nil:
		if st, serr := next.Stat("."); serr != nil || !os.SameFile(fi, st) {
			err = cmp.Or(serr, fmt.Errorf("%s was replaced while munsu opened it", at))
		}
	}
	if err == nil {
		return next, nil
	}
	if next != nil {
		next.Close()
	}
	if pe := (*fs.PathError)(nil); errors.As(err, &pe) {
		err = &fs.PathError{Op: pe.Op, Path: at, Err: pe.Err}
	}
	return nil, err
}

// lstat stats p inside d through os.Root without following a leaf symlink.
func (d Dir) lstat(p string) (fs.FileInfo, error) {
	var fi fs.FileInfo
	err := d.do(func(rt *os.Root, r []string) error {
		var err error
		fi, err = rt.Lstat(r[0])
		return err
	}, p)
	return fi, err
}

// stat stats p inside d through os.Root, following only symlinks that stay inside d.
func (d Dir) stat(p string) (fs.FileInfo, error) {
	var fi fs.FileInfo
	err := d.do(func(rt *os.Root, r []string) error {
		var err error
		fi, err = rt.Stat(r[0])
		return err
	}, p)
	return fi, err
}

// ReadFile reads regular file p inside d through os.Root, refusing escaping symlinks and
// files larger than max bytes (when max > 0), and returning EISDIR for a directory.
func (d Dir) ReadFile(p string, max int64) ([]byte, error) {
	var data []byte
	err := d.do(func(rt *os.Root, r []string) error {
		// O_NONBLOCK: a fifo a seat planted fails the kind check below instead of blocking.
		f, err := rt.OpenFile(r[0], os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		if fi.IsDir() {
			return &fs.PathError{Op: "read", Path: r[0], Err: syscall.EISDIR}
		}
		if !fi.Mode().IsRegular() {
			return &fs.PathError{Op: "read", Path: r[0], Err: fs.ErrInvalid}
		}
		data, err = readBounded(f, p, max)
		return err
	}, p)
	return data, err
}

func readBounded(f *os.File, p string, max int64) ([]byte, error) {
	if max > 0 {
		b, err := io.ReadAll(io.LimitReader(f, max+1))
		if err != nil {
			return nil, err
		}
		if int64(len(b)) > max {
			return nil, fmt.Errorf("%s is over %d bytes", p, max)
		}
		return b, nil
	}
	return io.ReadAll(f)
}

func (d Dir) readYAML(p string, max int64, v any) error {
	data, err := d.readNoFollow(p, max)
	if err != nil {
		return err
	}
	if err := store.DecodeYAML(data, v); err != nil {
		return &store.ParseError{Path: p, Err: err}
	}
	return nil
}

// WriteYAML is store.WriteYAML for p, a file inside d.
func (d Dir) WriteYAML(p string, v any) error {
	data, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	return d.WriteFile(p, data, 0o600)
}

// WriteYAMLNoSync is store.WriteYAMLNoSync for p, a file inside d.
func (d Dir) WriteYAMLNoSync(p string, v any) error {
	data, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	return d.WriteFileNoSync(p, data, 0o600)
}

// OpenFile opens p, a file inside d, through the root as os.OpenFile does.
func (d Dir) OpenFile(p string, flag int, perm fs.FileMode) (f *os.File, err error) {
	// On Darwin, concurrent os.Root.OpenFile calls with O_CREATE (without O_EXCL) racing to
	// create the same new file can spuriously fail with ENOENT; retry a bounded number of times
	// while the parent directory inside the root exists.
	retryCreate := flag&os.O_CREATE != 0 && flag&os.O_EXCL == 0
	err = d.do(func(rt *os.Root, r []string) error {
		for attempt := 0; ; attempt++ {
			f, err = rt.OpenFile(r[0], flag, perm)
			if !retryCreate || !errors.Is(err, fs.ErrNotExist) || attempt >= 7 {
				return err
			}
			if parent := filepath.Dir(r[0]); parent != "." {
				if _, serr := rt.Stat(parent); serr != nil {
					return err
				}
			}
		}
	}, p)
	return f, err
}

// RemoveAll removes p, a file or dir inside d, and what is below it; a missing p, or a missing d,
// is no error.
func (d Dir) RemoveAll(p string) error {
	err := d.do(func(rt *os.Root, r []string) error { return rt.RemoveAll(r[0]) }, p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Remove removes p, a file or empty dir inside d. A link at p is removed, never followed.
func (d Dir) Remove(p string) error {
	return d.do(func(rt *os.Root, r []string) error { return rt.Remove(r[0]) }, p)
}

// Link is store.LinkAt for oldname and newname, both inside d.
func (d Dir) Link(oldname, newname string) error {
	return d.do(func(rt *os.Root, r []string) error { return store.LinkAt(rt, r[0], r[1]) }, oldname, newname)
}

// Rename is store.RenameAt for oldpath and newpath, both inside d.
func (d Dir) Rename(oldpath, newpath string) error {
	return d.do(func(rt *os.Root, r []string) error { return store.RenameAt(rt, r[0], r[1]) }, oldpath, newpath)
}

// Put makes mail dir/name whole with mtime at: written to a temp file readers of dir skip, then
// linked under its name, so a reader never sees it partial and a second Put of name is
// fs.ErrExist.
func (d Dir) Put(dir, name string, data []byte, at time.Time) error {
	return d.place(filepath.Join(dir, name), data, at, store.LinkAt)
}

// WriteAnswer writes v whole to p, a file inside d, with mtime at, as WriteYAML does.
func (d Dir) WriteAnswer(p string, v any, at time.Time) error {
	data, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	return d.place(p, data, at, store.RenameAt)
}

// Stamp is the mtime of the next file of an ordered set: now, kept past *last, which it advances,
// so the set keeps its order where the kernel stamps files coarser than the writes, as Linux does
// by the tick.
func Stamp(now time.Time, last *time.Time) time.Time {
	at := now.Round(0)
	if !at.After(*last) {
		at = last.Add(time.Microsecond)
	}
	*last = at
	return at
}

// place writes data to a fsynced temp file beside p, sets its mtime to at and has put name it p.
func (d Dir) place(p string, data []byte, at time.Time, put func(rt *os.Root, tmp, name string) error) error {
	return d.do(func(rt *os.Root, r []string) error {
		f, tmp, err := store.CreateTempAt(rt, filepath.Dir(r[0]))
		if err != nil {
			return err
		}
		defer rt.Remove(tmp)
		_, err = f.Write(data)
		if err = cmp.Or(err, f.Sync(), f.Close(), rt.Chtimes(tmp, at, at)); err != nil {
			return err
		}
		return put(rt, tmp, r[0])
	}, p)
}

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
