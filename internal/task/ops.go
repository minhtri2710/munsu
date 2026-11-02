package task

import (
	"cmp"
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
func loadAvg() (float64, error) {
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

// headroom is the host_busy refusal: with max_load set, new work waits while the
// load per CPU is over it or cannot be read.
func (e Env) headroom(next string) error {
	if e.Config.MaxLoad == 0 {
		return nil
	}
	l, err := e.Sys.loadAvg()
	if err != nil {
		return &refusal{fmt.Sprintf("host_busy: the load average is unreadable (%v) and max_load is %g", err, e.Config.MaxLoad), "fix it or unset max_load in config.yaml, then run " + next}
	}
	if per := l / float64(runtime.NumCPU()); per > e.Config.MaxLoad {
		return fmt.Errorf("host_busy: load %.2f per CPU is over max_load %g; wait for the host to quiet down, then run %s", per, e.Config.MaxLoad, next)
	}
	return nil
}

// rolePrompt appends to p each config prompts file that names role.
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
				return nil, fmt.Errorf("config.yaml prompts file %s for role %s: %w; %s", u.File, role, err, fixCheck)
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

// EditConfig is how a step changes config.yaml without a terminal: the form needs one.
const EditConfig = "munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor"

// NoPromptStep ends the error for a prompts file that is not in the prompts dir.
const NoPromptStep = "add it there, or drop it from prompts with " + EditConfig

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

// GC removes the tasks/.done dirs of tasks stopped more than older ago. It skips a pending or
// running apply, any name not of the form <id>.<UTC seconds> or whose task.yaml names another id,
// and links, and returns the task id of each record it removed, with its stop time where two
// share one; dry removes nothing.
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
		if applyOf(p, nil) != noApply {
			continue
		}
		if !dry {
			if err := store.RemoveAll(e.Home.Path("tasks"), p); err != nil {
				return records(gone), fmt.Errorf("%w; check %s, then run munsu gc again", err, dir)
			}
		}
		gone = append(gone, d.Name())
	}
	return records(gone), err
}

// records names each tasks/.done entry in names by its task id, adding its stop time where
// two share one.
func records(names []string) []string {
	n := map[string]int{}
	for _, name := range names {
		id, _, _ := doneName(name)
		n[id]++
	}
	var out []string
	for _, name := range names {
		id, sec, _ := doneName(name)
		if n[id] > 1 {
			id += " stopped " + time.Unix(sec, 0).UTC().Format(time.RFC3339)
		}
		out = append(out, id)
	}
	return out
}

// CheckFiles validates every user file in the home offline: config.yaml and its prompts entries,
// user layouts with their prompt files and harnesses, adapter files, verified.yaml and plugin
// manifests. It runs no harness, host or plugin.
func CheckFiles(e Env) (errs, warns []string) {
	c, err := store.LoadConfig(e.Home)
	return checkFiles(e, c, err, nil)
}

// NoLeadHarness warns, for each project, of each role of its own layout that sets no harness
// when the harness that role would run here has a version_cmd not on PATH, which a
// start refuses; each names the step that refusal gives. It runs no harness, but reads the
// process table, so only munsu check and munsu doctor ask it.
func NoLeadHarness(e Env, c *store.Config) []string {
	var warns []string
	hdir := e.Home.Path("harnesses")
	for _, p := range slices.Sorted(maps.Keys(c.Projects)) {
		l, err := layout.Load(cmp.Or(c.Projects[p].Layout, c.Defaults.Layout), e.Home.Path("layouts"))
		if err != nil {
			continue
		}
		l.Apply(c, p)
		var bare []string
		for _, rn := range slices.Sorted(maps.Keys(l.Roles)) {
			if len(l.Roles[rn].Harness) == 0 {
				bare = append(bare, rn)
			}
		}
		if len(bare) == 0 {
			continue
		}
		h, from, err := leadHarness(e, StartOpts{}, hdir)
		if err != nil {
			continue
		}
		a, err := harness.Load(h, hdir)
		if err != nil {
			continue
		}
		if _, err := exec.LookPath(a.VersionCmd[0]); err != nil {
			for _, rn := range bare {
				warns = append(warns, fmt.Sprintf("project %s: role %s has no harness, so it runs %s (from %s): %s: %v; set harness: on the role in layout %s, or pass --harness H", p, rn, h, from, strings.Join(a.VersionCmd, " "), err, l.Name))
			}
		}
	}
	return warns
}

// CheckConfig is CheckFiles with data as the content of config.yaml, so a config can be
// validated before it is written.
func CheckConfig(e Env, data []byte) (errs, warns []string) {
	c, err := store.ParseConfig(e.Home, data)
	return checkFiles(e, c, err, nil)
}

// CheckLayout is CheckFiles with data as the content of the user layout name, so a layout can
// be validated before it is written.
func CheckLayout(e Env, name string, data []byte) (errs, warns []string) {
	c, err := store.LoadConfig(e.Home)
	return checkFiles(e, c, err, map[string][]byte{name: data})
}

// checkFiles checks the home, reading each user layout in over from there instead of its file.
func checkFiles(e Env, c *store.Config, cerr error, over map[string][]byte) (errs, warns []string) {
	h := e.Home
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
	host := plugin.Open(h, c, e.Environ)
	e.Config, e.Plugins = c, host
	hdir := h.Path("harnesses")
	roles, harnesses, loaded, broken := map[string]bool{}, map[string]bool{}, map[string]*layout.Layout{}, map[string]*layout.Layout{}
	rs := readLayouts(e, over)
	names := make([]string, len(rs))
	for i, r := range rs {
		names[i] = r.name
		n, l, path := r.name, r.l, r.path
		if r.load != nil && r.user {
			named(path, r.load)
		}
		if r.bad != nil {
			bad(path, r.bad)
		}
		if l == nil {
			continue
		}
		for rn := range l.Roles {
			roles[rn] = true
		}
		for _, err := range r.perrs {
			bad(path, err)
		}
		// A layout with errors gets no warnings.
		if !r.ok() {
			if r.user {
				broken[n] = l
			}
			continue
		}
		loaded[n] = l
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
		if r.user {
			for _, hn := range r.hs {
				harnesses[hn] = true
			}
			if l.Limits.MaxSeats == 0 || l.Limits.MaxSeats == l.Slots() {
				for _, rn := range slices.Sorted(maps.Keys(l.Roles)) {
					if len(l.Roles[rn].CanSpawn) > 0 {
						warns = append(warns, fmt.Sprintf("%s: role %s can spawn, but max_seats %d leaves no seat past the layout's own %d; raise limits.max_seats with %s", path, rn, l.Limits.MaxSeats, l.Slots(), (&Task{Layout: l}).layoutEdit()))
					}
				}
			}
		}
	}
	files, _ := filepath.Glob(filepath.Join(hdir, "*.yaml"))
	for _, f := range files {
		harnesses[strings.TrimSuffix(filepath.Base(f), ".yaml")] = true
	}
	for _, n := range slices.Sorted(maps.Keys(harnesses)) {
		if a, err := harness.Load(n, hdir); errors.Is(err, harness.ErrNoHarness) {
			bad(hdir, err)
		} else if err != nil {
			named(filepath.Join(hdir, n+".yaml"), err)
		} else {
			if w := noPass(e, v, loaded, broken, a, cerr != nil); w != "" {
				warns = append(warns, w)
			}
			// Record puts a harness's latest pass first.
			if i := slices.IndexFunc(v.Rows, func(r harness.VerifiedRow) bool { return r.Harness == n }); i >= 0 && v.Rows[i].Hookless && len(a.Markers["needs_input"]) > 0 {
				warns = append(warns, noBusyHook(a, "harness "+n+"'s latest live pass saw no hook state written to $MUNSU_BUSY", "munsu harness verify "+n))
			}
		}
	}
	errs = append(errs, PromptErrors(h, c)...)
	for _, l := range DanglingLayouts(c, names) {
		bad(h.Path("config.yaml"), errors.New(l+"; "+DanglingLayoutStep))
	}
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

// DanglingLayoutStep ends check's error for a layout key that names no layout.
const DanglingLayoutStep = "pick one from munsu layout list and set it with " + EditConfig

// DanglingLayouts are the defaults.layout and projects.<p>.layout values of c that name no
// layout in names, one line each.
func DanglingLayouts(c *store.Config, names []string) []string {
	keys := map[string]string{"defaults.layout": c.Defaults.Layout}
	for p, pc := range c.Projects {
		keys["projects."+p+".layout"] = pc.Layout
	}
	var out []string
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		if v := keys[k]; v != "" && !slices.Contains(names, v) {
			out = append(out, fmt.Sprintf("%s %q names no built-in or user layout", k, v))
		}
	}
	return out
}

// layoutRead is one layout as check reads it: from over when over holds it, else from the
// layouts dir or the built-ins; l is nil when it does not load. Only a user layout, a file in the
// dir or one of over, is validated, into bad, and has its roles' prompts and harnesses checked,
// into perrs, with hs the harnesses its roles name that exist.
type layoutRead struct {
	name, path string
	l          *layout.Layout
	user       bool
	load, bad  error
	perrs      []error
	hs         []string
}

// ok is whether the layout loaded with no error; check warns, and names verify steps, only for
// those.
func (r layoutRead) ok() bool { return r.l != nil && r.bad == nil && len(r.perrs) == 0 }

// readLayouts reads every layout check reads, those of over too.
func readLayouts(e Env, over map[string][]byte) []layoutRead {
	ldir := e.Home.Path("layouts")
	names := layout.List(ldir)
	for n := range over {
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	out := make([]layoutRead, len(names))
	for i, n := range names {
		r := layoutRead{name: n, path: filepath.Join(ldir, n+".yaml")}
		_, uerr := os.Lstat(r.path)
		r.l, r.load = layout.Load(n, ldir)
		if data, ok := over[n]; ok {
			uerr = nil
			if r.l, r.load = layout.Parse(data); r.load != nil {
				r.l, r.load = nil, fmt.Errorf("%s: %w", r.path, r.load)
			}
		}
		if r.user = uerr == nil; r.user && r.load == nil {
			r.bad = r.l.Validate(&facts{e: e})
			r.perrs, r.hs = roleProblems(e, r.l)
		}
		out[i] = r
	}
	return out
}

// noPass is check's warning for harness a with no live pass that start would want, ended with
// verifyStep's munsu harness verify. A harness with a pass is named only for a key start wants
// that no pass covers. When only user layouts with errors, in broken, would use a harness with no
// pass, it names them instead. With cfgBad, config.yaml does not load, so it names no step.
func noPass(e Env, v *harness.Verified, loaded, broken map[string]*layout.Layout, a *harness.Adapter, cfgBad bool) string {
	h, none := a.Name, "harness "+a.Name+" has no live pass"
	passed := slices.ContainsFunc(v.Rows, func(r harness.VerifiedRow) bool { return r.Harness == h })
	ps := slices.Sorted(maps.Keys(e.Config.Projects))
	switch {
	case passed && (cfgBad || len(ps) == 0):
		return ""
	case cfgBad:
		return none
	case len(ps) == 0:
		return none + "; record a project with munsu init, then run munsu check"
	}
	if k, step, ok := verifyStep(e, v, loaded, a); ok && passed {
		return none + " for " + k.Describe() + "; run " + step
	} else if ok {
		return none + "; run " + step
	}
	if passed {
		return ""
	}
	var bad []string
	for _, ln := range slices.Sorted(maps.Keys(broken)) {
		if slices.ContainsFunc(ps, func(p string) bool { _, ok := uses(e, broken[ln], ln, p, h); return ok }) {
			bad = append(bad, ln)
		}
	}
	switch len(bad) {
	case 0:
		return none + "; it is unused: no layout's role lists it, and no project's own layout runs it"
	case 1:
		return none + "; layout " + bad[0] + " uses it and has errors; " + fixCheck
	}
	return none + "; layouts " + strings.Join(bad, ", ") + " use it and have errors; fix them, then run munsu check"
}

// verifyStep is the first key, by role, that harness a needs and no pass in v covers, with the
// munsu harness verify that records it run as given: in the first project whose own layout runs
// a, else with the first layout of loaded whose role lists a in a project. Of those layouts,
// every role that runs a counts, one with no harness too, since start gives it the lead's
// harness. ok is false when no layout needs one.
func verifyStep(e Env, v *harness.Verified, loaded map[string]*layout.Layout, a *harness.Adapter) (k harness.Key, step string, ok bool) {
	h := a.Name
	ps := slices.Sorted(maps.Keys(e.Config.Projects))
	uncovered := func(p, ln string) (harness.Key, bool) {
		t, ok := uses(e, loaded[ln], ln, p, h)
		if !ok {
			return harness.Key{}, false
		}
		keys := t.verifyRoles(e, a)
		for _, rn := range slices.Sorted(maps.Keys(keys)) {
			if !v.Covers(h, keys[rn]) {
				return keys[rn], true
			}
		}
		return harness.Key{}, false
	}
	for _, p := range ps {
		if k, ok := uncovered(p, ownLayout(e, p)); ok {
			return k, "munsu harness verify " + h + " --project " + p, true
		}
	}
	for _, ln := range slices.Sorted(maps.Keys(loaded)) {
		for _, p := range ps {
			if k, ok := uncovered(p, ln); ok {
				return k, fmt.Sprintf("munsu harness verify %s --layout %s --project %s", h, ln, p), true
			}
		}
	}
	return harness.Key{}, "", false
}

// VerifyStep is verifyStep's munsu harness verify for harness a over the layouts check loads
// with no error, or munsu harness verify <a> when none needs one.
func VerifyStep(e Env, a *harness.Adapter) string {
	v, err := harness.LoadVerified(e.Home)
	if err != nil {
		v = &harness.Verified{}
	}
	loaded := map[string]*layout.Layout{}
	for _, r := range readLayouts(e, nil) {
		if r.ok() {
			loaded[r.name] = r.l
		}
	}
	if _, step, ok := verifyStep(e, v, loaded, a); ok {
		return step
	}
	return "munsu harness verify " + a.Name
}

// uses is layout l, named ln, applied in project p, and whether it has a role that runs h, when
// it is p's own layout, or else one that lists h.
func uses(e Env, l *layout.Layout, ln, p, h string) (*Task, bool) {
	if l == nil {
		return nil, false
	}
	c := *l
	c.Roles = maps.Clone(l.Roles)
	c.Apply(e.Config, p)
	return &Task{Project: p, Layout: &c}, slices.ContainsFunc(slices.Collect(maps.Values(c.Roles)), func(r layout.Role) bool {
		return ln == ownLayout(e, p) && runs(e, r, h) || slices.Contains(r.Harness, h)
	})
}

// ownLayout is the layout project p starts on.
func ownLayout(e Env, p string) string {
	return cmp.Or(e.Config.Projects[p].Layout, e.Config.Defaults.Layout)
}

// LayoutVerifies are the munsu harness verify commands layout name needs: for each project that
// can start it, each harness its roles get from the layout or config.yaml, unless a pass covers
// every key that verify would record for it, or a verify listed for an earlier project records
// them. A role with neither runs the lead's harness, which only start knows, so it adds none, and
// neither does an adapter that does not load, which check names. With no verified.yaml that
// loads, it names none: verify could not record a pass.
func LayoutVerifies(e Env, name string) []string {
	v, err := harness.LoadVerified(e.Home)
	if err != nil {
		return nil
	}
	var steps []string
	listed := map[string][]harness.Key{}
	for _, p := range slices.Sorted(maps.Keys(e.Config.Projects)) {
		l, err := layout.Load(name, e.Home.Path("layouts"))
		if err != nil {
			return nil
		}
		l.Apply(e.Config, p)
		t := &Task{Project: p, Layout: l}
		var hs []string
		for _, r := range l.Roles {
			hs = append(hs, r.Harness...)
		}
		slices.Sort(hs)
		for _, h := range slices.Compact(hs) {
			a, err := harness.Load(h, e.Home.Path("harnesses"))
			if err != nil {
				continue
			}
			keys := slices.Collect(maps.Values(t.verifyRoles(e, a)))
			if slices.ContainsFunc(keys, func(k harness.Key) bool { return !v.Covers(h, k) && !slices.Contains(listed[h], k) }) {
				steps = append(steps, "munsu harness verify "+h+" --layout "+name+" --project "+p)
				listed[h] = append(listed[h], keys...)
			}
		}
	}
	return steps
}

// configProjects are the projects of c, or the defaults alone when it has none.
func configProjects(c *store.Config) []string {
	if len(c.Projects) == 0 {
		return []string{""}
	}
	return slices.Sorted(maps.Keys(c.Projects))
}

// roleProblems are the errors in the prompt file and the harness names of each role of l, and
// the harnesses to look at further.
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
	errs := []error{l.Validate(&facts{e: e})}
	perrs, _ := roleProblems(e, l)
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

// Diagnose reports stuck state, and notes the pid a dead seat left running outside munsu's
// sight, and changes nothing; registered says whether the home's watcher service is
// registered. Pane hosts are only read, and not at all from a seat, whose tmux cannot reach
// munsu's pane server.
func Diagnose(e Env, registered bool) ([]Finding, []string, error) {
	ts, err := List(e)
	if err != nil {
		return nil, nil, err
	}
	fs, notes := []Finding{}, []string{}
	add := func(kind, next, format string, a ...any) {
		fs = append(fs, Finding{kind, fmt.Sprintf(format, a...), next})
	}
	probed := map[string]bool{}
	// husks reports each pane under tag that id does not prove, once per tag,
	// and says whether this call probed tag.
	husks := func(host pane.Host, tag string, id pane.Ident) bool {
		if probed[tag] {
			return false
		}
		probed[tag] = true
		if hl, ok := host.(pane.HuskLister); ok {
			hs, _ := hl.Husks(tag, id)
			for _, cmd := range hs {
				add("orphan_pane", cmd, "%s is left open and is not this seat's process; close it by hand", tag)
			}
		}
		return true
	}
	// orphan reports the pane of a seat that should have none, the one its ident proves, and
	// its husks.
	orphan := func(host pane.Host, tag string, id pane.Ident, why string) {
		if !husks(host, tag, id) {
			return
		}
		if _, err := host.PanePID(tag, id); err != nil {
			return
		}
		next, err := host.AttachCmd(tag, id)
		if err != nil {
			next = "find the pane by hand"
		}
		add("orphan_pane", next+", then close the pane", "a pane is tagged %s, but %s", tag, why)
	}
	w, b := Readiness(e, time.Now())
	watching, live := w != WatcherStopped && w != WatcherStale, map[string]bool{}
	none := "no watcher runs"
	if w == WatcherStale {
		none = fmt.Sprintf("the watcher (pid %d) last beat at %s", b.Ident.PID, b.Time.UTC().Format(time.RFC3339))
	}
	strays, err := Strays(e.Home)
	if err != nil {
		return nil, nil, err
	}
	for _, n := range strays {
		add("stray_entry", "move it out of "+e.Home.Path("tasks"), "%s is not a task, which is a dir holding task.yaml, so munsu skips it", e.Home.Path("tasks", n))
	}
	if !watching && len(ts) > 0 {
		ids := make([]string, len(ts))
		for i, t := range ts {
			ids[i] = t.ID
		}
		which := "task " + ids[0] + " is"
		if len(ids) > 1 {
			which = "tasks " + strings.Join(ids, ", ") + " are"
		}
		add("no_watcher", ServiceStep(w, b.Ident.PID, registered), "%s live and %s%s", which, none, waitingOnWatcher(ts))
	}
	for _, t := range ts {
		live[t.ID] = true
		start := "munsu start " + t.ID
		if !watching {
			fi, err := os.Stat(filepath.Join(t.dir, "round"))
			if r, open := t.CurrentRound(); open && err == nil && time.Since(fi.ModTime()) > t.Layout.Watch.ReviewTimeout {
				add("round_timeout", start, "round %d of task %s is open past review_timeout %s", r.N, t.ID, t.Layout.Watch.ReviewTimeout)
			}
			reqs, _ := filepath.Glob(t.seatDir("*", "req", "*"))
			for _, p := range reqs {
				if _, err := os.Lstat(Answered(p)); errors.Is(err, os.ErrNotExist) {
					add("unanswered_request", start, "request %s was consumed and has no result", p)
				}
			}
		}
		if s := t.HandinSeat(); s != "" {
			for _, hw := range t.HandinWaits(s) {
				notes = append(notes, hw.Line(t.tag(s)))
			}
		}
		host, err := e.Host(t.Host)
		if err != nil {
			continue
		}
		inbox := filepath.Join(t.dir, "seats", "lead", "inbox")
		if t.Parent != "" {
			inbox = ""
			if pid, ps, ok := t.ParentSeat(); ok {
				inbox = e.Home.Path("tasks", pid, "seats", ps, "inbox")
			}
		}
		var dead []string
		var unreported [][2]string
		probed := 0
		for _, s := range t.seats() {
			st, err := t.seat(s)
			id, ierr := t.ident(s)
			if err == nil && st.Retired {
				orphan(host, t.tag(s), id, "seat "+t.tag(s)+" is retired")
			}
			_, verr := os.Lstat(t.seatDir(s, "verdict"))
			nerr := os.ErrNotExist
			if inbox != "" {
				_, nerr = os.Lstat(filepath.Join(inbox, t.NoticeKey("exit", s, st.Gen)))
			}
			if err != nil || ierr != nil || st.Retired {
				continue
			}
			husks(host, t.tag(s), id)
			probed++
			if host.Alive(t.tag(s), id) != pane.Dead {
				continue
			}
			dead = append(dead, s)
			if left, _ := e.left(t, host, s, id); left != "" {
				notes = append(notes, fmt.Sprintf("seat %s: %s", t.tag(s), left))
			}
			if st.Attention == "" && verr != nil && nerr != nil {
				what := "exited"
				if e.DeadWhy(t, s, st.Gen, id) == RunsOther {
					what = "runs another program, not the adapter's command,"
				}
				unreported = append(unreported, [2]string{s, what})
			}
		}
		// The rule of ls: two or more probed seats that all read dead are one finding, reported
		// or not, since the host cannot tell a lost pane server from seats that all exited.
		if len(dead) >= 2 && len(dead) == probed {
			add("all_seats_dead", t.AllDeadStep(dead), "every seat of task %s reads dead at once, as when munsu's pane server is gone", t.ID)
			continue
		}
		for _, u := range unreported {
			step, _ := e.DeadStep(t, u[0])
			add("dead_seat", step, "seat %s %s and was never reported", t.tag(u[0]), u[1])
		}
	}
	ents, _ := os.ReadDir(e.Home.Path("tasks", ".done"))
	for _, d := range ents {
		id, _, ok := doneName(d.Name())
		dir, t := e.Home.Path("tasks", ".done", d.Name()), Task{}
		if !ok || !d.IsDir() {
			continue
		}
		if applyOf(dir, nil) == applyPending {
			add("pending_apply", "munsu stop "+id, "stopped task %s has a pending apply in %s", id, dir)
		}
		if live[id] || store.ReadYAML(filepath.Join(dir, "task.yaml"), 1<<20, &t) != nil {
			continue
		}
		host, err := e.Host(t.Host)
		seats, _ := os.ReadDir(filepath.Join(dir, "seats"))
		for _, s := range seats {
			if err == nil && s.Name() != "lead" {
				var ident pane.Ident
				store.ReadYAML(filepath.Join(dir, "seats", s.Name(), "ident"), 1<<20, &ident)
				orphan(host, id+"/"+s.Name(), ident, "task "+id+" is stopped")
			}
		}
	}
	return fs, notes, nil
}

// waitingOnWatcher names, as "; waiting for it: ...", the seat hand-ins, verdicts, outbox
// messages and unconsumed requests in the files of ts that only a watcher moves on, or is empty
// when there are none.
func waitingOnWatcher(ts []*Task) string {
	var handins, verdicts, outbox, reqs int
	for _, t := range ts {
		count := func(elem ...string) int {
			m, _ := filepath.Glob(filepath.Join(append([]string{t.dir, "seats", "*"}, elem...)...))
			return len(slices.DeleteFunc(m, func(p string) bool { return strings.HasPrefix(filepath.Base(p), ".tmp-") }))
		}
		dones, _ := filepath.Glob(filepath.Join(t.dir, "seats", "*", "rw", "done"))
		for _, p := range dones {
			if _, r, _ := t.role(filepath.Base(filepath.Dir(filepath.Dir(p)))); r.Access == "read" {
				verdicts++
			} else {
				handins++
			}
		}
		outbox += count("rw", "outbox", "*") + count("outbox", "*")
		reqs += count("rw", "req", "*")
	}
	var parts []string
	for _, c := range []struct {
		n    int
		what string
	}{
		{handins, "seat hand-in"},
		{verdicts, "verdict"},
		{outbox, "outbox message"},
		{reqs, "request"},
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

// StaleAfter is how old a ready watcher's last beat may be: three pane polls.
const StaleAfter = 90 * time.Second

// The states of a home's watcher.
const (
	WatcherReady    = "ready"
	WatcherStarting = "starting"
	WatcherStale    = "stale"
	WatcherStopped  = "stopped"
	WatcherUnknown  = "unknown"
)

// Readiness judges the home's watcher at now from watch.beat and watch.lock and takes no lock. It
// is stopped when no beat names a process that the process-identity rule proves while watch.lock is
// held, unknown when the beat or the process cannot be read, starting before its first pass on a
// loaded config.yaml, stale when its last beat is older than StaleAfter, else ready.
func Readiness(e Env, now time.Time) (string, Beat) {
	b, err := ReadBeat(e.Home)
	if errors.Is(err, fs.ErrNotExist) {
		return WatcherStopped, b
	} else if err != nil {
		return WatcherUnknown, b
	}
	got, err := e.Sys.probe(b.Ident.PID)
	switch {
	case errors.Is(err, pane.ErrNoProcess):
		return WatcherStopped, b
	case err != nil:
		return WatcherUnknown, b
	case !got.Start.Equal(b.Ident.Start) || got.Program != b.Ident.Program || !held(e.Home.Path("watch.lock"), 0):
		return WatcherStopped, b
	case b.Ready.IsZero():
		return WatcherStarting, b
	case now.Sub(b.Time) > StaleAfter:
		return WatcherStale, b
	}
	return WatcherReady, b
}

// ServiceStep is the step for a watcher in state that is not ready: a registered service is
// restarted, which loads the registration as it is and so keeps the servers it was installed
// with, where install would write the caller's env over it. A stale watcher with no registration,
// which install could never replace while it holds watch.lock, is ended by its pid first, by the
// caller, since munsu signals no watcher, and a stopped process takes a TERM only once
// continued; any other is installed. With no registration, a foreground munsu watch is named too.
func ServiceStep(state string, pid int, registered bool) string {
	if registered {
		return "munsu service restart"
	}
	if state == WatcherStale {
		return fmt.Sprintf("end watcher pid %d yourself with kill -CONT %[1]d && kill %[1]d, then %s", pid, InstallStep)
	}
	return InstallStep
}

// InstallStep is the step for a home with no registration: install installs the service with the
// real user's manager whatever HOME is, so a foreground munsu watch is named too.
const InstallStep = "munsu service install, or munsu watch in the foreground where no user manager should run it"
