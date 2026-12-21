package task

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// Observed is observed/<name>.yaml: a pane on the Human's own server that munsu reads and focuses
// and did not launch, with the process in its foreground when it was claimed. munsu types nothing
// into it and never closes it: it has no ident, hook, fence or verified args, so it is no seat.
// While that pane's foreground is another process, the entry reads gone; it is never bound to it.
type Observed struct {
	Host    string     `yaml:"host"`
	Pane    pane.Addr  `yaml:"pane"`
	Where   string     `yaml:"where"`
	Cwd     string     `yaml:"cwd"`
	Ident   proc.Ident `yaml:"ident"`
	Adapter string     `yaml:"adapter"`
	At      time.Time  `yaml:"at"`
}

// The states of an observed entry: its claimed process still runs in its pane's foreground, the
// pane or that process is gone, or the host cannot say.
const (
	ObsLive    = "observed"
	ObsGone    = "gone"
	ObsUnknown = "unknown"
)

// An observed name holds no hyphen, so it is never a seat's, <role>-<index>.
var obsName = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-z][a-z0-9]{0,23}$`) })

func validObserved(name string) bool { return name != taskdir.Lead && obsName().MatchString(name) }

// Found is a live pane of the Human's tmux server: Adapter is the harness adapter whose command
// its foreground program runs, "" for none, and Owner what of munsu holds it: "lead of <id>",
// "a munsu lead", "a munsu seat", or "<id>/<name>" for an entry observing its process.
type Found struct {
	pane.Pane
	Adapter, Owner string
}

// Discover lists the agent panes of the Human's tmux server, those whose foreground program a
// harness adapter runs. Only tmux lists the Human's panes.
func Discover(e Env) ([]Found, error) {
	fs, err := e.panes()
	return slices.DeleteFunc(fs, func(f Found) bool { return f.Adapter == "" }), err
}

func (e Env) panes() ([]Found, error) {
	if e.Seat != "" {
		return nil, &refusal.Refusal{Why: "a seat cannot read the Human's panes", Step: Step(e.Up(), "ask %s")}
	}
	h, err := e.Host(pane.Tmux)
	if err != nil {
		return nil, err
	}
	list := h.Can().Panes
	if list == nil {
		return nil, &refusal.Refusal{Why: "pane host tmux cannot list your panes", Step: "focus the pane yourself"}
	}
	ps, err := list()
	if err != nil {
		return nil, err
	}
	ads := e.adapters()
	ts, err := List(e)
	if err != nil {
		return nil, err
	}
	var out []Found
	for _, p := range ps {
		f := Found{Pane: p}
		for _, a := range ads {
			if proc.SameProgram(p.Fg.Program, a.Command[0]) {
				f.Adapter = a.Name
				break
			}
		}
		switch {
		case p.Seat:
			f.Owner = "a munsu seat"
		case !p.Lead.IsZero():
			f.Owner = "a munsu lead"
		}
		for _, t := range ts {
			if !p.Lead.IsZero() && t.Lead == p.Lead {
				f.Owner = "lead of " + t.ID
			}
			// An entry that cannot be read could own this pane, so no pane is read as unowned past it.
			names, err := t.ObservedNames()
			if err != nil {
				return nil, fmt.Errorf("task %s: observed entries unreadable: %w", t.ID, err)
			}
			for _, n := range names {
				o, err := t.Observed(n)
				if errors.As(err, new(*refusal.Refusal)) {
					continue // dropped since the listing
				}
				if err != nil {
					return nil, fmt.Errorf("task %s: observed entry %s unreadable, so no pane can be told unowned; fix or remove it: %w", t.ID, n, err)
				}
				if o.Pane == p.Addr && o.Ident.PID == p.Fg.PID && o.Ident.SameStart(p.Fg) {
					f.Owner = t.ID + "/" + n
				}
			}
		}
		out = append(out, f)
	}
	return out, nil
}

// adapters are the harness adapters that load, the user's over the built-ins of the same name.
func (e Env) adapters() []*harness.Adapter {
	names, _ := harness.Adapters.List(e.Home.Harnesses())
	var out []*harness.Adapter
	for _, n := range names {
		if a, err := harness.Load(n, e.Home.Harnesses()); err == nil {
			out = append(out, a)
		}
	}
	return out
}

// Observe claims pane p of the Human's tmux server, its id or its session:window.pane, for task id
// as observed/<as>.yaml, as Discover finds it; with as "" the name is its adapter's.
func Observe(e Env, id, p, as string) (string, Observed, error) {
	if e.Seat != "" {
		return "", Observed{}, &refusal.Refusal{Why: "only the lead observes a pane", Step: Step(e.Up(), "ask %s")}
	}
	if err := ValidateID(id); err != nil {
		return "", Observed{}, err
	}
	if as != "" && !validObserved(as) {
		return "", Observed{}, &refusal.Refusal{Why: fmt.Sprintf("--as %q is not a valid name", as), Step: "use 1-24 lowercase letters and digits, starting with a letter, such as claude"}
	}
	fl, err := e.lockForeign()
	if err != nil {
		return "", Observed{}, err
	}
	defer store.Unflock(fl)
	lk, err := lockFor(e, id, "", "")
	if err != nil {
		return "", Observed{}, stopped(e, id, err)
	}
	defer lk.Unlock()
	t, err := loadLocked(e, id)
	if err != nil {
		return "", Observed{}, err
	}
	fs, err := e.panes()
	if err != nil {
		return "", Observed{}, err
	}
	i := slices.IndexFunc(fs, func(f Found) bool { return f.ID == p || f.Where == p || f.Addr.String() == p })
	if i < 0 {
		return "", Observed{}, &refusal.Refusal{Why: fmt.Sprintf("no live pane %s on your tmux server", p), Step: "list the agent panes with munsu discover"}
	}
	f := fs[i]
	switch {
	case f.Seat:
		return "", Observed{}, &refusal.Refusal{Why: "pane " + f.ID + " is a munsu seat's", Step: "reach its seat as munsu ls lists it"}
	case !f.Lead.IsZero():
		return "", Observed{}, &refusal.Refusal{Why: "pane " + f.ID + " is a munsu lead's", Step: "focus it with munsu attach <id>/lead"}
	case f.Adapter == "":
		return "", Observed{}, &refusal.Refusal{Why: fmt.Sprintf("pane %s runs %s, which no harness adapter runs", f.ID, cmp.Or(firstWord(f.Fg.Program), "nothing")), Step: "observe an agent pane; munsu discover lists them"}
	case f.Owner != "":
		return "", Observed{}, &refusal.Refusal{Why: "pane " + f.ID + " is observed already, as " + f.Owner, Step: "see it with munsu ls " + strings.Split(f.Owner, "/")[0]}
	}
	names, err := t.ObservedNames()
	if err != nil {
		return "", Observed{}, err
	}
	name := as
	if name == "" {
		name = f.Adapter
		for n := 2; slices.Contains(names, name); n++ {
			name = f.Adapter + strconv.Itoa(n)
		}
		// An adapter's name need not be an observed one: a seat's, with its hyphen, never is.
		if !validObserved(name) {
			return "", Observed{}, &refusal.Refusal{Why: fmt.Sprintf("adapter %s gives no valid name for an observed pane", f.Adapter), Step: "name it with --as, 1-24 lowercase letters and digits, starting with a letter"}
		}
	} else if slices.Contains(names, name) {
		return "", Observed{}, &refusal.Refusal{Why: id + "/" + name + " is observed already", Step: "name it another way with --as, or drop the old one with munsu observe --off " + id + "/" + name}
	}
	if t.isSeat(name) {
		return "", Observed{}, &refusal.Refusal{Why: id + "/" + name + " names a seat", Step: "name it another way with --as"}
	}
	o := Observed{Host: pane.Tmux, Pane: f.Addr, Where: f.Where, Cwd: f.Cwd, Ident: f.Fg, Adapter: f.Adapter, At: e.Sys.now().UTC().Truncate(time.Second)}
	if err := t.dir.Mkdir(t.dir.Observed()); err != nil {
		return "", Observed{}, err
	}
	return name, o, t.dir.WriteYAML(t.dir.ObservedYAML(name), o)
}

// foreignLockWait bounds lockForeign's wait: long enough for a child forked while the lock was
// held to exec, which closes its copy of the descriptor, and far shorter than an adoption.
const foreignLockWait = time.Second

// lockForeign serializes the claims on panes of the Human's own server across tasks: an
// observe's owner check and its write, and an adoption from its first check to its seat. It
// waits foreignLockWait at most for a holder, which an adoption can be for minutes, and is taken
// before any task's flock.
func (e Env) lockForeign() (*os.File, error) {
	open := func() (*os.File, error) {
		return os.OpenFile(e.Home.ForeignLock(), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	}
	f, err := store.LockFile(syscall.LOCK_EX|syscall.LOCK_NB, open)
	for end := time.Now().Add(foreignLockWait); errors.Is(err, syscall.EWOULDBLOCK) && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
		f, err = store.LockFile(syscall.LOCK_EX|syscall.LOCK_NB, open)
	}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, &refusal.Refusal{Why: "another munsu observe or adopt is claiming a pane of your tmux server; nothing changed", Step: "run this again once it ends"}
	}
	return f, err
}

// Unobserve removes observed entry addr, <id>/<name>; munsu never touched its pane.
func Unobserve(e Env, addr string) error {
	if e.Seat != "" {
		return &refusal.Refusal{Why: "only the lead drops an observed pane", Step: Step(e.Up(), "ask %s")}
	}
	id, name, ok := strings.Cut(addr, "/")
	if !ok {
		return &refusal.Refusal{Why: addr + " names no observed pane", Step: "name it as <id>/<name>, as munsu ls lists it"}
	}
	if err := ValidateID(id); err != nil {
		return err
	}
	lk, err := lockFor(e, id, "", "")
	if err != nil {
		return stopped(e, id, err)
	}
	defer lk.Unlock()
	t, err := loadLocked(e, id)
	if err != nil {
		return err
	}
	if _, err := t.Observed(name); err != nil {
		return err
	}
	return t.dir.Remove(t.dir.ObservedYAML(name))
}

// ObservedNames lists t's observed entries, sorted; a missing observed dir holds none.
func (t *Task) ObservedNames() ([]string, error) {
	ents, err := os.ReadDir(t.dir.Observed())
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	var out []string
	for _, d := range ents {
		if n, ok := strings.CutSuffix(d.Name(), ".yaml"); ok && validObserved(n) {
			out = append(out, n)
		}
	}
	return out, err
}

// Observed reads t's observed entry name.
func (t *Task) Observed(name string) (Observed, error) {
	var o Observed
	if !validObserved(name) {
		return o, t.noObserved(name)
	}
	p := t.dir.ObservedYAML(name)
	data, err := t.dir.ReadFile(p, 64<<10)
	if errors.Is(err, fs.ErrNotExist) {
		return o, t.noObserved(name)
	}
	if err == nil {
		if err = store.DecodeYAML(data, &o); err != nil {
			err = &store.ParseError{Path: p, Err: err}
		}
	}
	return o, err
}

func (t *Task) noObserved(name string) error {
	return &refusal.Refusal{Why: fmt.Sprintf("task %s has no observed pane %s", t.ID, name), Step: "list them with munsu ls " + t.ID}
}

// notLaunched is the refusal of a seat command on t's observed entry name, nil when it has none.
func (t *Task) notLaunched(name string) error {
	if !validObserved(name) {
		return nil
	}
	if _, err := os.Lstat(t.dir.ObservedYAML(name)); err != nil {
		return nil
	}
	return &refusal.Refusal{Why: t.ID + "/" + name + " is not a seat: munsu did not launch it, so it types, rings, restarts and closes nothing there",
		Step: "focus it with munsu attach " + t.ID + "/" + name + ", or take its conversation over as a seat with munsu adopt"}
}

// Watched reads the state of observed entry o: whether the process it claimed still runs in its
// pane's foreground. err is why the host cannot say.
func (e Env) Watched(o Observed) (string, error) {
	h, err := e.Host(o.Host)
	if err != nil {
		return ObsUnknown, err
	}
	fg := h.Can().Foreground
	if fg == nil {
		return ObsUnknown, fmt.Errorf("pane host %s cannot read a pane munsu did not launch", o.Host)
	}
	got, err := fg(o.Pane)
	switch {
	case errors.Is(err, pane.ErrGone) || errors.Is(err, proc.ErrNoProcess):
		return ObsGone, nil
	case err != nil:
		return ObsUnknown, err
	case got.PID != o.Ident.PID || !got.SameStart(o.Ident):
		return ObsGone, nil
	}
	return ObsLive, nil
}

func firstWord(s string) string {
	f := strings.Fields(s)
	if len(f) == 0 {
		return ""
	}
	return f[0]
}
