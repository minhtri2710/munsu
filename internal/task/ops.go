package task

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
)

// loadAvg reads the 1-minute load average: /proc/loadavg on linux, vm.loadavg on darwin.
var loadAvg = func() (float64, error) {
	var b []byte
	var err error
	if runtime.GOOS == "linux" {
		b, err = os.ReadFile("/proc/loadavg")
	} else {
		cmd := exec.Command("sysctl", "-n", "vm.loadavg")
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		b, err = cmd.Output()
	}
	if err != nil {
		return 0, err
	}
	return strconv.ParseFloat(append(strings.Fields(strings.TrimLeft(string(b), "{ ")), "")[0], 64)
}

// headroom is the host_busy refusal (§3 Start): with max_load set, new work waits while the
// load per CPU is over it or cannot be read.
func (e Env) headroom(next string) error {
	if e.Config.MaxLoad == 0 {
		return nil
	}
	l, err := loadAvg()
	if err != nil {
		return leadWhy(fmt.Sprintf("host_busy: the load average is unreadable (%v) and max_load is %g", err, e.Config.MaxLoad), "fix it or unset max_load in config.yaml, then run "+next)
	}
	if per := l / float64(runtime.NumCPU()); per > e.Config.MaxLoad {
		return fmt.Errorf("host_busy: load %.2f per CPU is over max_load %g; wait for the host to quiet down, then run %s", per, e.Config.MaxLoad, next)
	}
	return nil
}

// rolePrompt appends to p each config prompts file that names role (§3 Start).
func (e Env) rolePrompt(role string, p []byte) ([]byte, error) {
	for _, u := range e.Config.Prompts {
		for _, r := range u.Roles {
			if r != role {
				continue
			}
			b, err := userPrompt(e.Home, u.File)
			switch {
			case errors.Is(err, fs.ErrNotExist), errors.Is(err, store.ErrNotRegular):
				return nil, fmt.Errorf("config.yaml prompts file %s for role %s: %w", u.File, role, err)
			case err != nil:
				return nil, fmt.Errorf("config.yaml prompts file %s for role %s: %w; fix it, then run munsu check", u.File, role, err)
			}
			p = fmt.Appendf(p, "\n## %s\n\n%s", u.File, b)
		}
	}
	return p, nil
}

func userPrompt(h store.Home, file string) ([]byte, error) {
	if file != filepath.Base(file) || strings.HasPrefix(file, ".") {
		return nil, fmt.Errorf("%q is not a plain file name in %s", file, h.Path("prompts"))
	}
	b, err := store.ReadNoFollow(h.Path("prompts", file), 1<<20)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, noPrompt{file, h.Path("prompts")}
	}
	return b, err
}

type noPrompt struct{ file, dir string }

// NoPromptStep ends the error for a prompts file that is not in the prompts dir.
const NoPromptStep = "add it there, or drop it from prompts with munsu config edit"

func (e noPrompt) Error() string {
	return e.file + " is not in " + e.dir + "/; " + NoPromptStep
}

func (noPrompt) Is(target error) bool { return target == fs.ErrNotExist }

// doneName splits a tasks/.done entry named <id>.<UTC seconds>.
func doneName(name string) (id string, sec int64, ok bool) {
	i := strings.LastIndex(name, ".")
	if i < 0 || strings.Trim(name[i+1:], "0123456789") != "" {
		return "", 0, false
	}
	sec, err := strconv.ParseInt(name[i+1:], 10, 64)
	return name[:i], sec, err == nil && checkID(name[:i]) == nil
}

// GC removes the tasks/.done dirs of tasks stopped more than older ago. It skips a pending
// apply, any name not of the form <id>.<UTC seconds> or whose task.yaml names another id,
// and links, and returns what it removed; dry removes nothing.
func GC(e Env, older time.Duration, dry bool) ([]string, error) {
	dir := e.Home.Path("tasks", ".done")
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var gone []string
	for _, d := range ents {
		id, sec, ok := doneName(d.Name())
		p, t := filepath.Join(dir, d.Name()), Task{}
		if !ok || !d.IsDir() || !time.Unix(sec, 0).Before(time.Now().Add(-older)) ||
			store.ReadYAML(filepath.Join(p, "task.yaml"), 1<<20, &t) != nil || t.ID != id {
			continue
		}
		if _, err := os.Lstat(filepath.Join(p, "pending-apply.yaml")); !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if !dry {
			if err := store.RemoveAll(e.Home.Path("tasks"), p); err != nil {
				return gone, fmt.Errorf("%w; check %s, then run munsu gc again", err, dir)
			}
		}
		gone = append(gone, d.Name())
	}
	return gone, err
}

// CheckFiles validates every user file in the home offline: config.yaml and its prompts entries,
// user layouts with their prompt files and harnesses, adapter files, verified.yaml and plugin
// manifests. It runs no harness, host or plugin (§10 check).
func CheckFiles(h store.Home) (errs, warns []string) {
	c, err := store.LoadConfig(h)
	return checkFiles(h, c, err, nil)
}

// CheckConfig is CheckFiles with data as the content of config.yaml, so a config can be
// validated before it is written.
func CheckConfig(h store.Home, data []byte) (errs, warns []string) {
	c, err := store.ParseConfig(h, data)
	return checkFiles(h, c, err, nil)
}

// CheckLayout is CheckFiles with data as the content of the user layout name, so a layout can
// be validated before it is written.
func CheckLayout(h store.Home, name string, data []byte) (errs, warns []string) {
	c, err := store.LoadConfig(h)
	return checkFiles(h, c, err, map[string][]byte{name: data})
}

// checkFiles checks the home, reading each user layout in over from there instead of its file.
func checkFiles(h store.Home, c *store.Config, cerr error, over map[string][]byte) (errs, warns []string) {
	bad := func(at string, err error) {
		for _, l := range strings.Split(err.Error(), "\n") {
			errs = append(errs, at+": "+l)
		}
	}
	// named is bad for an error whose first line already names its file.
	named := func(at string, err error) {
		first, rest, more := strings.Cut(err.Error(), "\n")
		errs = append(errs, first)
		if more {
			bad(at, errors.New(rest))
		}
	}
	if cerr != nil {
		named(h.Path("config.yaml"), cerr)
		c = &store.Config{}
	}
	v, err := harness.LoadVerified(h)
	if err != nil {
		named(h.Path("verified.yaml"), err)
		v = &harness.Verified{}
	}
	e, ldir, hdir := Env{Home: h, Config: c}, h.Path("layouts"), h.Path("harnesses")
	roles, harnesses := map[string]bool{}, map[string]bool{}
	names := layout.List(ldir)
	for n := range over {
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	for _, n := range names {
		path := filepath.Join(ldir, n+".yaml")
		_, uerr := os.Lstat(path)
		l, err := layout.Load(n, ldir)
		if data, ok := over[n]; ok {
			uerr = nil
			if l, err = layout.Parse(data); err != nil {
				l, err = nil, fmt.Errorf("layout %s: %w", n, err)
			}
		}
		if err == nil && uerr == nil {
			err = l.Validate(facts{e})
		}
		if err != nil && uerr == nil {
			bad(path, err)
		}
		if l == nil {
			continue
		}
		l.AddChair()
		for rn := range l.Roles {
			roles[rn] = true
		}
		for _, p := range configProjects(c) {
			applied := *l
			applied.Roles = maps.Clone(l.Roles)
			applied.Apply(c, p)
			for _, rn := range slices.Sorted(maps.Keys(applied.Roles)) {
				r := applied.Roles[rn]
				for _, key := range []string{"model", "effort"} {
					if from := map[string]string{"model": r.ModelFrom, "effort": r.EffortFrom}[key]; from != "" {
						for _, hn := range r.Harness {
							if a, err := harness.Load(hn, hdir); err == nil && !a.Takes(key) {
								// A warning: start refuses it, but a write that would add it must not fail.
								if w := h.Path("config.yaml") + ": " + from + ": " + r.KeyMissing(l.Name, rn, hn, key); !slices.Contains(warns, w) {
									warns = append(warns, w)
								}
							}
						}
					}
				}
			}
		}
		if uerr == nil {
			perrs, hs := roleProblems(e, l)
			for _, err := range perrs {
				bad(path, err)
			}
			for _, hn := range hs {
				harnesses[hn] = true
			}
		}
	}
	files, _ := filepath.Glob(filepath.Join(hdir, "*.yaml"))
	for _, f := range files {
		harnesses[strings.TrimSuffix(filepath.Base(f), ".yaml")] = true
	}
	for _, n := range slices.Sorted(maps.Keys(harnesses)) {
		if _, err := harness.Load(n, hdir); errors.Is(err, harness.ErrNoHarness) {
			bad(hdir, err)
		} else if err != nil {
			named(filepath.Join(hdir, n+".yaml"), err)
		} else if !slices.ContainsFunc(v.Rows, func(r harness.VerifiedRow) bool { return r.Harness == n }) {
			warns = append(warns, fmt.Sprintf("harness %s has no live pass; run munsu harness verify %s", n, n))
		}
	}
	errs = append(errs, PromptErrors(h, c)...)
	for i, p := range c.Prompts {
		at := fmt.Sprintf("%s: prompts[%d] (%s)", h.Path("config.yaml"), i, p.File)
		for _, r := range p.Roles {
			if !roles[r] {
				warns = append(warns, fmt.Sprintf("%s: no layout has role %s", at, r))
			}
		}
	}
	checkRoles := func(key string, rs map[string]store.Role) {
		for _, rn := range slices.Sorted(maps.Keys(rs)) {
			r, at := rs[rn], fmt.Sprintf("%s: %s.%s", h.Path("config.yaml"), key, rn)
			for _, hn := range r.Harness {
				if _, err := harness.Load(hn, hdir); err != nil {
					bad(at, err)
				}
			}
			for _, o := range [][2]string{{"model", r.Model}, {"effort", r.Effort}} {
				if o[1] != "" && !layout.TokenRE.MatchString(o[1]) {
					bad(at, fmt.Errorf("%s %q must match %s", o[0], o[1], layout.TokenRE))
				}
			}
			if !roles[rn] {
				warns = append(warns, fmt.Sprintf("%s: no layout has role %s", at, rn))
			}
		}
	}
	checkRoles("defaults.roles", c.Defaults.Roles)
	for _, p := range slices.Sorted(maps.Keys(c.Projects)) {
		checkRoles("projects."+p+".roles", c.Projects[p].Roles)
	}
	host := plugin.Open(h, c)
	for _, p := range slices.Sorted(maps.Keys(c.Projects)) {
		pc, levels := c.Projects[p], host.FenceLevels(p)
		inactive, unreadable := host.FenceSources(p)
		inactiveNames := slices.Sorted(maps.Keys(inactive))
		set := map[string]string{"fence": pc.Fence}
		for r, l := range pc.FenceRoles {
			set["fence_roles."+r] = l
		}
		for _, k := range slices.Sorted(maps.Keys(set)) {
			l := set[k]
			if l == "" || slices.Contains(levels, l) {
				continue
			}
			at := h.Path("config.yaml")
			by := slices.IndexFunc(inactiveNames, func(n string) bool { return slices.Contains(inactive[n], l) })
			switch {
			case by >= 0:
				name, enable := inactiveNames[by], ""
				if cur, _ := host.Isolation(host.Active(p)); cur != "" {
					enable = fmt.Sprintf("munsu plugin disable %s --project %s, then ", cur, p)
				}
				warns = append(warns, fmt.Sprintf("%s: projects.%s.%s %q is a level of plugin %s, which is not active for project %s; a seat does not get that level until it is: run %smunsu plugin enable %s --project %s, or pick another with munsu config edit --project %s", at, p, k, l, name, p, enable, name, p, p))
			case len(unreadable) > 0:
				warns = append(warns, fmt.Sprintf("%s: projects.%s.%s %q is not one of %s; it cannot be checked until the manifest of %s can be read: install or fix it", at, p, k, l, strings.Join(levels, ", "), strings.Join(unreadable, ", ")))
			default:
				bad(at, fmt.Errorf("projects.%s.%s %q is not one of %s; pick one with munsu config edit --project %s", p, k, l, strings.Join(levels, ", "), p))
			}
		}
	}
	ps := host.List()
	for _, s := range ps {
		if s.State == "quarantined" {
			bad("plugin "+s.Name, fmt.Errorf("%s; fix it, then run munsu plugin enable %s", s.Cause, s.Name))
		}
	}
	dirs, _ := os.ReadDir(h.Path("plugins"))
	for _, d := range dirs {
		var m plugin.Manifest
		if plugin.Reserved(d.Name()) {
			warns = append(warns, fmt.Sprintf("%s is ignored: %s is a built-in plugin name", h.Path("plugins", d.Name()), d.Name()))
		} else if !slices.ContainsFunc(ps, func(s plugin.Status) bool {
			return s.Name == d.Name() && (s.State == "enabled" || s.State == "quarantined")
		}) {
			if err := store.ReadYAML(h.Path("plugins", d.Name(), "plugin.yaml"), 64<<10, &m); err != nil {
				bad("plugin "+d.Name(), err)
			}
		}
	}
	return errs, warns
}

// PromptErrors are the config.yaml prompts entries of c whose file is not a readable plain file
// in the home's prompts dir, one line per problem.
func PromptErrors(h store.Home, c *store.Config) (errs []string) {
	for i, p := range c.Prompts {
		if _, err := userPrompt(h, p.File); err != nil {
			for _, l := range strings.Split(err.Error(), "\n") {
				errs = append(errs, fmt.Sprintf("%s: prompts[%d] (%s): %s", h.Path("config.yaml"), i, p.File, l))
			}
		}
	}
	return errs
}

// configProjects are the projects of c, or the defaults alone when it has none.
func configProjects(c *store.Config) []string {
	if len(c.Projects) == 0 {
		return []string{""}
	}
	return slices.Sorted(maps.Keys(c.Projects))
}

// roleProblems are the errors in the prompt file and the harness names of each role of l, which
// has its chair, and the harnesses to look at further.
func roleProblems(e Env, l *layout.Layout) (errs []error, harnesses []string) {
	ldir, hdir := e.Home.Path("layouts"), e.Home.Path("harnesses")
	for _, rn := range slices.Sorted(maps.Keys(l.Roles)) {
		if _, err := layout.Prompt(l.Roles[rn].Prompt, ldir); err != nil {
			errs = append(errs, fmt.Errorf("role %s prompt: %w", rn, err))
		}
		for _, hn := range l.Roles[rn].Harness {
			if _, err := harness.Load(hn, hdir); errors.Is(err, harness.ErrNoHarness) {
				errs = append(errs, fmt.Errorf("role %s: %w", rn, err))
			} else {
				harnesses = append(harnesses, hn)
			}
		}
	}
	return errs, harnesses
}

// LayoutErrors are the errors munsu check reports for the user layout l, one per line and
// without the layout's path.
func LayoutErrors(e Env, l *layout.Layout) []string {
	errs := []error{l.Validate(facts{e})}
	withChair := *l
	withChair.Roles = maps.Clone(l.Roles)
	withChair.AddChair()
	perrs, _ := roleProblems(e, &withChair)
	var out []string
	for _, err := range append(errs, perrs...) {
		if err != nil {
			out = append(out, strings.Split(err.Error(), "\n")...)
		}
	}
	return out
}

// Finding is one stuck state munsu doctor reports, with the command to run next.
type Finding struct {
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
	Next   string `json:"next"`
}

// Diagnose reports stuck state and changes nothing (§10 doctor). Pane hosts are only read, and
// not at all from a seat, whose tmux cannot reach munsu's pane server.
func Diagnose(e Env) ([]Finding, error) {
	ts, err := List(e)
	if err != nil {
		return nil, err
	}
	fs := []Finding{}
	add := func(kind, next, format string, a ...any) {
		fs = append(fs, Finding{kind, fmt.Sprintf(format, a...), next})
	}
	probed := map[string]bool{}
	orphan := func(host pane.Host, tag, why string) {
		if probed[tag] {
			return
		}
		probed[tag] = true
		if _, err := host.PanePID(tag); err != nil {
			return
		}
		next, err := host.AttachCmd(tag)
		if err != nil {
			next = "find the pane by hand"
		}
		add("orphan_pane", next+", then close the pane", "a pane is tagged %s, but %s", tag, why)
	}
	ids := make([]string, len(ts))
	for i, t := range ts {
		ids[i] = t.ID
	}
	live, deadReaders := map[string]bool{}, false
	for _, t := range ts {
		live[t.ID] = true
		host, err := e.Host(t.Host)
		if err != nil {
			continue
		}
		p := t.probeSeats(e, host, func(s string) { orphan(host, t.tag(s), "seat "+t.tag(s)+" is retired") })
		deadReaders = deadReaders || len(t.openReaders(p.unreported)) > 0
		exited, all := p.exited()
		if all {
			add("all_seats_dead", t.AllDeadStep(exited), "every seat of task %s reads dead at once, as when munsu's pane server is gone", t.ID)
			continue
		}
		for _, s := range exited {
			step, _ := t.DeadStep(s)
			add("dead_seat", step, "seat %s exited and was never reported", t.tag(s))
		}
	}
	if Watcher(e.Home) == pane.Dead {
		for _, t := range ts {
			start := "munsu start " + t.ID
			add("no_watcher", WakeStep(ids, deadReaders), "task %s is live and no watcher runs%s", t.ID, t.waitingOnWatcher())
			fi, err := os.Stat(filepath.Join(t.dir, "round"))
			if r, open := t.CurrentRound(); open && err == nil && time.Since(fi.ModTime()) > t.Layout.Watch.ReviewTimeout {
				add("round_timeout", start, "round %d of task %s is open past review_timeout %s", r.N, t.ID, t.Layout.Watch.ReviewTimeout)
			}
			reqs, _ := filepath.Glob(t.seatDir("*", "req", "*"))
			for _, p := range reqs {
				var c struct{ Request, Result string }
				if store.ReadYAML(p, 1<<20, &c) != nil || c.Result == "" {
					add("unanswered_request", start, "request %s was consumed and has no result", p)
				}
			}
		}
	}
	ents, _ := os.ReadDir(e.Home.Path("tasks", ".done"))
	for _, d := range ents {
		id, _, ok := doneName(d.Name())
		dir, t := e.Home.Path("tasks", ".done", d.Name()), Task{}
		if !ok || !d.IsDir() {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, "pending-apply.yaml")); err == nil {
			add("pending_apply", "munsu stop "+id, "stopped task %s has a pending apply in %s", id, dir)
		}
		if live[id] || store.ReadYAML(filepath.Join(dir, "task.yaml"), 1<<20, &t) != nil {
			continue
		}
		host, err := e.Host(t.Host)
		seats, _ := os.ReadDir(filepath.Join(dir, "seats"))
		for _, s := range seats {
			if err == nil && s.Name() != "lead" {
				orphan(host, id+"/"+s.Name(), "task "+id+" is stopped")
			}
		}
	}
	return fs, nil
}

// DeadReaderSteps are the lead's steps for the dead readers of ts that a starting watcher would
// mark absent for good: a reader of an open round that reads dead with no verdict, attention
// code or exit notice. A dead writer is not one, since its exit is noticed and it can still be
// restarted. It asks the hosts, and none means a watcher may start.
func DeadReaderSteps(e Env, ts []*Task) []string {
	var steps []string
	for _, t := range ts {
		host, err := e.Host(t.Host)
		if err != nil {
			continue
		}
		for _, s := range t.openReaders(t.probeSeats(e, host, nil).unreported) {
			step, _ := t.DeadStep(s)
			steps = append(steps, step)
		}
	}
	return steps
}

// openReaders are the seats among seats that still owe a verdict, a reader of the open round or
// the chair, and have not voted: a rw/done not yet consumed is a vote the watcher records before
// it looks at panes.
func (t *Task) openReaders(seats []string) []string {
	return slices.DeleteFunc(slices.Clone(seats), func(s string) bool {
		_, open := t.readerRound(s)
		_, voting := os.Lstat(t.seatDir(s, "rw", "done"))
		return !(open || s == t.Layout.ChairSeat()) || voting == nil
	})
}

// seatProbe is what the host says of t's seats: the probed ones that read dead, the dead ones
// never reported (no verdict, attention code or exit notice), and how many were probed.
type seatProbe struct {
	dead, unreported []string
	probed           int
}

// exited are the seats doctor reports: all the probed seats when two or more of them read dead at
// once (all is true), else each dead seat never reported.
func (p seatProbe) exited() (seats []string, all bool) {
	// The rule of ls: two or more probed seats that all read dead are one finding, reported
	// or not, since the host cannot tell a lost pane server from seats that all exited.
	if len(p.dead) >= 2 && len(p.dead) == p.probed {
		return p.dead, true
	}
	return p.unreported, false
}

// probeSeats asks host about each seat of t; retired, when not nil, is called for each retired seat.
func (t *Task) probeSeats(e Env, host pane.Host, retired func(seat string)) seatProbe {
	inbox := filepath.Join(t.dir, "seats", "lead", "inbox")
	if t.Parent != "" {
		inbox = ""
		if pid, ps, ok := t.ParentSeat(); ok {
			inbox = e.Home.Path("tasks", pid, "seats", ps, "inbox")
		}
	}
	var p seatProbe
	for _, s := range t.seats() {
		st, err := t.seat(s)
		if err == nil && st.Retired && retired != nil {
			retired(s)
		}
		id, ierr := t.ident(s)
		_, verr := os.Lstat(t.seatDir(s, "verdict"))
		nerr := os.ErrNotExist
		if inbox != "" {
			_, nerr = os.Lstat(filepath.Join(inbox, fmt.Sprintf("exit_%s_%s_%d", t.ID, s, st.Gen)))
		}
		if err != nil || ierr != nil || st.Retired {
			continue
		}
		p.probed++
		if host.Alive(t.tag(s), id) != pane.Dead {
			continue
		}
		p.dead = append(p.dead, s)
		if st.Attention == "" && verr != nil && nerr != nil {
			p.unreported = append(p.unreported, s)
		}
	}
	return p
}

// waitingOnWatcher names, as "; waiting for it: ...", the seat hand-ins, outbox messages and
// unconsumed requests in t's files that only a watcher moves on, or is empty when there are none.
func (t *Task) waitingOnWatcher() string {
	count := func(elem ...string) int {
		m, _ := filepath.Glob(filepath.Join(append([]string{t.dir, "seats", "*"}, elem...)...))
		return len(slices.DeleteFunc(m, func(p string) bool { return strings.HasPrefix(filepath.Base(p), ".tmp-") }))
	}
	var parts []string
	for _, c := range []struct {
		n    int
		what string
	}{
		{count("rw", "done"), "seat hand-in"},
		{count("rw", "outbox", "*") + count("outbox", "*"), "outbox message"},
		{count("rw", "req", "*"), "request"},
	} {
		if c.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s%s", c.n, c.what, map[bool]string{true: "s"}[c.n != 1]))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "; waiting for it: " + strings.Join(parts, ", ")
}

// WakeStep is the lead call that starts a stopped watcher for the live tasks ids: a wait on the
// inbox of the one task, or of every live task. A starting watcher marks a dead reader of an open
// round absent, so with deadReaders in any live task those are restarted first.
func WakeStep(ids []string, deadReaders bool) string {
	step := "munsu inbox --wait"
	if len(ids) == 1 {
		step = "munsu inbox " + ids[0] + " --wait"
	}
	if deadReaders {
		return "restart the dead readers first (a starting watcher marks a dead reader of an open round absent), then " + step
	}
	return step
}

// Watcher checks the watch.beat ident with the §5 identity rule and takes no lock: a missing
// beat or a process that is gone or another reads as dead, an unreadable one as unknown.
func Watcher(h store.Home) pane.State {
	var b struct {
		Ident   pane.Ident
		Version string
		Time    time.Time
	}
	if err := store.ReadYAML(h.Path("watch.beat"), 4<<10, &b); errors.Is(err, fs.ErrNotExist) {
		return pane.Dead
	} else if err != nil {
		return pane.Unknown
	}
	got, err := probe(b.Ident.PID)
	switch {
	case errors.Is(err, pane.ErrNoProcess):
		return pane.Dead
	case err != nil:
		return pane.Unknown
	case !got.Start.Equal(b.Ident.Start) || got.Program != b.Ident.Program:
		return pane.Dead
	}
	return pane.Alive
}
