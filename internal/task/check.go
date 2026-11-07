package task

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
)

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
				warns = append(warns, noBusyHook(a, "harness "+n+"'s latest live pass saw no hook state written to $"+harness.BusyEnv, "munsu harness verify "+n))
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
		if plugin.IsBuiltin(d.Name()) {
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
	names := layout.Layouts.List(ldir)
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
