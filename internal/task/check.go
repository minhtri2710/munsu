package task

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
)

// CheckFiles validates every user file in the home offline: config.yaml and its prompts entries,
// user layouts with their prompt files and harnesses, adapter files, verified.yaml and plugin
// manifests. It runs no harness, host or plugin.
func CheckFiles(e Env) (errs, warns []string) {
	c, err := config.Load(e.Home)
	return checkFiles(e, c, err, nil)
}

// NoLeadHarness warns of what a start refuses for roles that set no harness: for each project's
// own layout, that the harness they would run here cannot run them or has no live pass; and once,
// for the home, that no harness has one. Each is the refusal start gives. It reads the process
// table and runs version_cmds, so only munsu check, munsu doctor and munsu init ask it.
func NoLeadHarness(e Env, c *config.Config) []string {
	var warns []string
	e.Config, e.Warn = c, nil
	f := &facts{e: e}
	for _, p := range slices.Sorted(maps.Keys(c.Projects)) {
		l, err := layout.Load(c.Layout(p), e.Home.Layouts())
		if err != nil {
			continue
		}
		// checkFiles names what is wrong in the layout itself.
		if l = l.Apply(c, p); l.Validate(f) != nil {
			continue
		}
		var bare []string
		for _, rn := range slices.Sorted(maps.Keys(l.Roles)) {
			if len(l.Roles[rn].Harness) == 0 {
				bare = append(bare, rn)
			}
		}
		if len(bare) == 0 {
			continue
		}
		// An answer no harness gives is the same for every project. Which of several a person
		// would pick is not known, so those are not checked further.
		several := false
		h, from, err := leadHarness(e, StartOpts{Project: p, Pick: func(c []string) (string, error) { several = len(c) > 1; return c[0], nil }}, "munsu start")
		if err != nil {
			return append(warns, err.Error())
		}
		if several {
			continue
		}
		fell := map[string]string{}
		for _, rn := range bare {
			r := l.Roles[rn]
			r.Harness = config.Names{h}
			l.Roles[rn], fell[rn] = r, from
		}
		if err = l.Validate(f); err == nil {
			maps.DeleteFunc(l.Roles, func(rn string, _ layout.Role) bool { return fell[rn] == "" })
			err = (&Task{Project: p, Layout: l}).verify(e, fell, false)
		}
		if err != nil {
			warns = append(warns, "project "+p+": "+err.Error())
		}
	}
	return warns
}

// CheckConfig is CheckFiles with data as the content of config.yaml, so a config can be
// validated before it is written.
func CheckConfig(e Env, data []byte) (errs, warns []string) {
	c, err := config.Parse(e.Home, data)
	return checkFiles(e, c, err, nil)
}

// CheckLayout is CheckFiles with data as the content of the user layout name, so a layout can
// be validated before it is written.
func CheckLayout(e Env, name string, data []byte) (errs, warns []string) {
	c, err := config.Load(e.Home)
	return checkFiles(e, c, err, map[string][]byte{name: data})
}

// checkFiles checks the home, reading each user layout in over from there instead of its file.
func checkFiles(e Env, c *config.Config, cerr error, over map[string][]byte) (errs, warns []string) {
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
		named(h.Config(), cerr)
		c = &config.Config{}
	}
	if c.MaxTasks < 0 {
		// A warning, so a config write that holds it is not refused.
		warns = append(warns, fmt.Sprintf("%s: max_tasks %d is not a number >= 1, so every child start is refused; set one such as 16, or remove it, with %s", h.Config(), c.MaxTasks, EditConfig))
	}
	v, err := harness.LoadVerified(h)
	if err != nil {
		named(h.Verified(), err)
		v = &harness.Verified{}
	}
	e.Config = c
	hdir := h.Harnesses()
	roles, harnesses, loaded, broken := map[string]bool{}, map[string]bool{}, map[string]*layout.Layout{}, map[string]*layout.Layout{}
	rs, err := readLayouts(e, over)
	if err != nil {
		bad(h.Layouts(), err)
	}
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
		if !r.ok() {
			if r.user {
				broken[n] = l
			}
			continue
		}
		loaded[n] = l
		for _, p := range configProjects(c) {
			applied := l.Apply(c, p)
			for _, rn := range slices.Sorted(maps.Keys(applied.Roles)) {
				r := applied.Roles[rn]
				for _, key := range []string{"model", "effort"} {
					if _, from := r.Key(key); from != "" {
						for _, hn := range r.Harness {
							if a, err := harness.Load(hn, hdir); err == nil && !a.Takes(key) {
								// A warning: start refuses it, but a write that would add it must
								// not fail.
								if w := h.Config() + ": " + from + ": " + r.KeyMissing(l.Name, rn, hn, key); !slices.Contains(warns, w) {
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
	for _, n := range slices.Sorted(maps.Keys(c.Profiles)) {
		p := c.Profiles[n]
		harnesses[p.Harness] = true
		a, err := harness.Load(p.Harness, hdir)
		for _, o := range [][2]string{{"model", p.Model}, {"effort", p.Effort}} {
			if err == nil && o[1] != "" && !a.Takes(o[0]) {
				warns = append(warns, fmt.Sprintf("%s: profiles.%s: harness %s has no %s key, so a step that names the profile is refused; drop %s there or pick a harness that has one", h.Config(), n, p.Harness, o[0], o[0]))
			}
		}
	}
	// Only user files join the set; a dir that exists but cannot be listed is an error.
	ents, err := os.ReadDir(hdir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		bad(hdir, err)
	}
	for _, d := range ents {
		if n, ok := strings.CutSuffix(d.Name(), ".yaml"); ok {
			harnesses[n] = true
		}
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
			if i := slices.IndexFunc(v.Rows, func(r harness.VerifiedRow) bool { return r.Harness == n }); i >= 0 && v.Rows[i].Hookless && a.NeedsBusyHook() {
				warns = append(warns, noBusyHook(a, "harness "+n+"'s latest live pass saw no hook state written to $"+harness.BusyEnv, VerifyCmd(n, "", "", false)))
			}
		}
	}
	for _, r := range PromptErrors(h, c) {
		errs = append(errs, r.Error())
	}
	okLayout := map[string]bool{}
	for _, r := range rs {
		okLayout[r.name] = r.ok()
	}
	for _, l := range DanglingLayouts(c, names, func(n string) bool { return !okLayout[n] }) {
		bad(h.Config(), errors.New(l.String()+"; "+DanglingLayoutStep))
	}
	for i, p := range c.Prompts {
		at := fmt.Sprintf("%s: prompts[%d] (%s)", h.Config(), i, p.File)
		for _, r := range p.Roles {
			if !roles[r] {
				warns = append(warns, fmt.Sprintf("%s: no layout has role %s", at, r))
			}
		}
	}
	checkRoles := func(key string, rs map[string]config.Role) {
		for _, rn := range slices.Sorted(maps.Keys(rs)) {
			r, at := rs[rn], fmt.Sprintf("%s: %s.%s", h.Config(), key, rn)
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
	checkRoles(config.DefaultRoles, c.Defaults.Roles)
	for _, p := range slices.Sorted(maps.Keys(c.Projects)) {
		checkRoles(config.ProjectRoles(p), c.Projects[p].Roles)
	}
	ps := plugin.Configured(h, c)
	for _, s := range ps {
		if s.State == plugin.Quarantined {
			bad("plugin "+s.Name, fmt.Errorf("%s; %s", s.Cause, plugin.EnableStep(s.Name)))
		}
	}
	dirs, err := os.ReadDir(h.Plugins())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		bad(h.Plugins(), err)
	}
	for _, d := range dirs {
		if plugin.IsBuiltin(d.Name()) {
			warns = append(warns, fmt.Sprintf("%s is ignored: %s is a built-in plugin name", h.Plugins(d.Name()), d.Name()))
		} else if !slices.ContainsFunc(ps, func(s plugin.Status) bool {
			return s.Name == d.Name() && (s.State == plugin.Enabled || s.State == plugin.Quarantined)
		}) {
			if err := plugin.Unreadable(h, d.Name()); err != nil {
				bad("plugin "+d.Name(), err)
			} else if err := plugin.ExecProblem(h, d.Name()); err != nil {
				// A warning, since enable is what refuses it.
				warns = append(warns, err.Error()+"; "+plugin.EnableStep(d.Name()))
			}
		}
	}
	return errs, warns
}

// GoneProjects are the projects of c whose path does not exist, which start refuses; the Step of
// each is the config fix start names.
func GoneProjects(c *config.Config) (rs []*refusal.Refusal) {
	for _, p := range slices.Sorted(maps.Keys(c.Projects)) {
		if GoneProject(c, p) {
			rs = append(rs, &refusal.Refusal{Why: noPath(c.Projects[p].Path, p), Step: noPathStep})
		}
	}
	return rs
}

// GoneProject is whether project p of c is named and its path does not exist.
func GoneProject(c *config.Config, p string) bool {
	pr, ok := c.Projects[p]
	if !ok {
		return false
	}
	_, err := os.Stat(pr.Path)
	return errors.Is(err, fs.ErrNotExist)
}

// PromptErrors are the config.yaml prompts entries of c whose file is not a readable plain file
// in the home's prompts dir.
func PromptErrors(h store.Home, c *config.Config) (rs []*refusal.Refusal) {
	for i, p := range c.Prompts {
		_, err := userPrompt(h, p.File)
		if err == nil {
			continue
		}
		why, step := err.Error(), ""
		if r := (*refusal.Refusal)(nil); errors.As(err, &r) && errors.Is(r.Cause, fs.ErrNotExist) {
			why, step = r.Why, r.Step
		}
		for _, l := range strings.Split(why, "\n") {
			rs = append(rs, &refusal.Refusal{Why: fmt.Sprintf("%s: prompts[%d] (%s): %s", h.Config(), i, p.File, l)})
		}
		rs[len(rs)-1].Step = step
	}
	return rs
}

// DanglingLayoutStep ends check's error for a layout key that names no layout.
const DanglingLayoutStep = "pick one from munsu layout list and set it with " + EditConfig

// DefaultLayoutKey is the config key of the default layout.
const DefaultLayoutKey = "defaults.layout"

// LayoutKey is the config key of project's layout.
func LayoutKey(project string) string { return "projects." + project + ".layout" }

// DanglingLayout is a layout key of a config that start would refuse: Value names no layout in
// names, or, with Refused, one that does not load or fails validation.
type DanglingLayout struct {
	Key, Value string
	Refused    bool
}

func (d DanglingLayout) String() string {
	if d.Refused {
		return fmt.Sprintf("%s %q names a layout that does not load or fails validation; munsu layout show %s says why", d.Key, d.Value, d.Value)
	}
	return fmt.Sprintf("%s %q names no built-in or user layout", d.Key, d.Value)
}

// JoinDangling joins ds' texts with "; ".
func JoinDangling(ds []DanglingLayout) string {
	s := make([]string, len(ds))
	for i, d := range ds {
		s[i] = d.String()
	}
	return strings.Join(s, "; ")
}

// DanglingLayouts are the layout keys of c that start would refuse, sorted by key.
func DanglingLayouts(c *config.Config, names []string, refused func(name string) bool) []DanglingLayout {
	keys := map[string]string{DefaultLayoutKey: c.Defaults.Layout}
	for p, pc := range c.Projects {
		keys[LayoutKey(p)] = pc.Layout
	}
	var out []DanglingLayout
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		switch v := keys[k]; {
		case v == "":
		case !slices.Contains(names, v):
			out = append(out, DanglingLayout{Key: k, Value: v})
		case refused(v):
			out = append(out, DanglingLayout{Key: k, Value: v, Refused: true})
		}
	}
	return out
}

// LayoutRefused is DanglingLayouts' refused for the layouts of e's home, read as LoadChecked does.
func LayoutRefused(e Env) func(name string) bool {
	return func(n string) bool { _, err := LoadChecked(e, n); return err != nil }
}

// LoadChecked loads layout name and fails when it does not load or, for a user layout, fails
// validation.
func LoadChecked(e Env, name string) (*layout.Layout, error) {
	dir := e.Home.Layouts()
	l, err := layout.Load(name, dir)
	if err != nil {
		return nil, err
	}
	if l.Builtin {
		return l, nil
	}
	if errs := LayoutErrors(e, l); len(errs) > 0 {
		return nil, fmt.Errorf("%s: %s", filepath.Join(dir, name+".yaml"), strings.Join(errs, "; "))
	}
	return l, nil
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

// readLayouts reads every layout it can; err is a layouts dir it cannot list.
func readLayouts(e Env, over map[string][]byte) (out []layoutRead, err error) {
	ldir := e.Home.Layouts()
	names, err := layout.Layouts.List(ldir)
	for n := range over {
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	out = make([]layoutRead, len(names))
	for i, n := range names {
		r := layoutRead{name: n, path: filepath.Join(ldir, n+".yaml")}
		_, uerr := os.Lstat(r.path)
		r.l, r.load = layout.Load(n, ldir)
		if data, ok := over[n]; ok {
			uerr = nil
			if r.l, r.load = layout.ParseNamed(n, data); r.load != nil {
				r.l, r.load = nil, fmt.Errorf("%s: %w", r.path, r.load)
			}
		}
		if r.user = uerr == nil; r.user && r.load == nil {
			r.bad = r.l.Validate(&facts{e: e})
			r.perrs, r.hs = roleProblems(e, r.l)
		}
		out[i] = r
	}
	return out, err
}

// noPass is check's warning for harness a with no live pass that start would want.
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
		if slices.ContainsFunc(ps, func(p string) bool { _, ok := uses(e, broken[ln], ln, p, a); return ok }) {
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
		t, ok := uses(e, loaded[ln], ln, p, a)
		if !ok {
			return harness.Key{}, false
		}
		keys := t.verifyRoles(e, a, false)
		for _, rn := range slices.Sorted(maps.Keys(keys)) {
			if !v.Covers(h, keys[rn]) {
				return keys[rn], true
			}
		}
		return harness.Key{}, false
	}
	for _, p := range ps {
		if k, ok := uncovered(p, e.Config.Layout(p)); ok {
			return k, VerifyCmd(h, "", p, k.Headless), true
		}
	}
	for _, ln := range slices.Sorted(maps.Keys(loaded)) {
		for _, p := range ps {
			if k, ok := uncovered(p, ln); ok {
				return k, VerifyCmd(h, ln, p, k.Headless), true
			}
		}
	}
	return harness.Key{}, "", false
}

func VerifyStep(e Env, a *harness.Adapter) string {
	v, err := harness.LoadVerified(e.Home)
	if err != nil {
		v = &harness.Verified{}
	}
	loaded := map[string]*layout.Layout{}
	rs, _ := readLayouts(e, nil)
	for _, r := range rs {
		if r.ok() {
			loaded[r.name] = r.l
		}
	}
	if _, step, ok := verifyStep(e, v, loaded, a); ok {
		return step
	}
	return VerifyCmd(a.Name, "", "", false)
}

func uses(e Env, l *layout.Layout, ln, p string, a *harness.Adapter) (*Task, bool) {
	if l == nil {
		return nil, false
	}
	c := l.Apply(e.Config, p)
	return &Task{Project: p, Layout: c}, slices.ContainsFunc(slices.Collect(maps.Values(c.Roles)), func(r layout.Role) bool {
		return ln == e.Config.Layout(p) && runs(r, a) || slices.Contains(r.Harness, a.Name)
	})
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
		l, err := layout.Load(name, e.Home.Layouts())
		if err != nil {
			return nil
		}
		l = l.Apply(e.Config, p)
		t := &Task{Project: p, Layout: l}
		var hs []string
		for _, r := range l.Roles {
			hs = append(hs, r.Harness...)
		}
		slices.Sort(hs)
		for _, h := range slices.Compact(hs) {
			a, err := harness.Load(h, e.Home.Harnesses())
			if err != nil {
				continue
			}
			for _, headless := range []bool{false, true} {
				keys := slices.DeleteFunc(slices.Collect(maps.Values(t.verifyRoles(e, a, false))), func(k harness.Key) bool { return k.Headless != headless })
				if slices.ContainsFunc(keys, func(k harness.Key) bool { return !v.Covers(h, k) && !slices.Contains(listed[h], k) }) {
					steps = append(steps, VerifyCmd(h, name, p, headless))
					listed[h] = append(listed[h], keys...)
				}
			}
		}
	}
	return steps
}

func configProjects(c *config.Config) []string {
	if len(c.Projects) == 0 {
		return []string{""}
	}
	return slices.Sorted(maps.Keys(c.Projects))
}

func roleProblems(e Env, l *layout.Layout) (errs []error, harnesses []string) {
	ldir, hdir := e.Home.Layouts(), e.Home.Harnesses()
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
	f := &facts{e: e}
	errs := []error{l.Validate(f)}
	perrs, _ := roleProblems(e, l)
	errs = append(errs, perrs...)
	// start refuses a harness that exists but does not load (Task.verify). Name it here, so that
	// layout show and list, the init and config pickers and LoadChecked refuse the layout as start
	// does, instead of offering it as valid; roleProblems names only a harness that does not exist.
	for _, rn := range slices.Sorted(maps.Keys(l.Roles)) {
		for _, hn := range l.Roles[rn].Harness {
			if _, err := f.load(hn); err != nil && !errors.Is(err, harness.ErrNoHarness) {
				errs = append(errs, fmt.Errorf("role %s: %w", rn, err))
			}
		}
	}
	var out []string
	for _, err := range errs {
		if err != nil {
			out = append(out, strings.Split(err.Error(), "\n")...)
		}
	}
	return out
}
