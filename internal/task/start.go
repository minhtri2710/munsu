package task

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/worktree"
	"go.yaml.in/yaml/v3"
)

type StartOpts struct {
	ID, Brief, Layout, Project string
	// BriefGiven is set when the caller passed a brief, even an empty one.
	BriefGiven bool
	// Harness is start --harness: the harness of roles that resolve to none (§3 Start).
	Harness string
	// Again is the command that repeats this start as its caller gave it, for the step of a
	// refusal of a new task; a seat's request has none, and its refusal reaches the seat
	// without the step.
	Again string
	// Pick asks the Human to choose one of choices; nil when there is no terminal.
	Pick   func(choices []string) (string, error)
	DryRun bool
	// Gate refuses on the task, once it is resolved and before anything is written or resumed.
	Gate func(*Task) error
	// set by Child: the requesting seat and its harness.
	parent, seatHarness string
}

// noProject refuses a project config.yaml does not record; an empty name means the cwd's
// repo is no project's.
func noProject(e Env, name string) error {
	if name == "" {
		return &refusal{fmt.Sprintf("cwd %s is not inside any project", e.Cwd), "run munsu init there or pass --project"}
	}
	return &refusal{fmt.Sprintf("no project %q in config.yaml", name), "pass --project with a project munsu init recorded"}
}

// taskExists refuses an id that names a task already, in any project. A task still being
// written has no task.yaml yet, so its project is unnamed.
func taskExists(e Env, id string) error {
	in := ""
	if t, err := Load(e, id); err == nil && t.Project != "" {
		in = " in project " + t.Project
	}
	return fmt.Errorf("task %s exists%s (task ids are global); resume it with munsu start %s, or pick another id", id, in, id)
}

// retire stops council k, whose notice was read, or on a dry run says what that stop would do.
func retire(e Env, k *Task, dryRun bool) error {
	if !dryRun {
		r, err := k.Retire(e)
		e.PrintNotices(r.Notices)
		for _, u := range r.Unread {
			e.warn(u.String())
		}
		return err
	}
	e.warn(fmt.Sprintf("council %s has concluded and its notice was read, so this start would stop it first, then create a new council", k.ID))
	r, err := Stop(e, k.ID, StopOpts{By: "council", UUID: k.UUID, DryRun: true})
	for _, u := range r.Unread {
		e.warn(u.Would())
	}
	return err
}

// newLayout is the layout of the task o creates: --layout, else its project's, else the
// defaults'.
func (o StartOpts) newLayout(e Env) (*layout.Layout, error) {
	proj, key := e.Config.Projects[o.Project], "defaults.layout in config.yaml"
	switch {
	case o.Layout != "":
		key = "--layout"
	case proj.Layout != "":
		key = "projects." + o.Project + ".layout in config.yaml"
	}
	l, err := layout.Load(cmp.Or(o.Layout, proj.Layout, e.Config.Defaults.Layout), e.Home.Path("layouts"))
	if errors.Is(err, layout.ErrNoLayout) {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	if err != nil {
		return nil, fmt.Errorf("%w; %s", err, fixCheck)
	}
	return l, nil
}

// fixCheck is the step for a user file that does not load, whose errors munsu check names.
const fixCheck = "fix it, then run munsu check"

// loadHarness is harness.Load, its refusal for an adapter file that does not load naming the
// fixCheck step.
func loadHarness(e Env, h string) (*harness.Adapter, error) {
	a, err := harness.Load(h, e.Home.Path("harnesses"))
	if err != nil && !errors.Is(err, harness.ErrNoHarness) {
		return nil, fmt.Errorf("%w; %s", err, fixCheck)
	}
	return a, err
}

// Start creates a task from a brief, or resumes an existing one when no brief is given (§3,
// §5). Every refusal runs before the first write. A read council's stop is a write that only
// the start hooks' refusals, a child's re-checks under its parent's flock and a direct task's
// re-check, which removes what it wrote, follow; a seat that fails to spawn after that is
// retried by resuming.
func Start(e Env, o StartOpts) (*Task, error) {
	if err := checkID(o.ID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(o.Brief) == "" {
		o.Brief = ""
	}
	// A create in flight holds its dir's flock to its end, through every seat spawn, so wait it out.
	if Starting(e.Home, o.ID) {
		if lk, err := store.LockTasks(e.Home, []string{o.ID}); err == nil {
			lk.Unlock()
		}
	}
	// A council whose notice was read is stopped, so its id starts a new council: a bare start
	// stops it and says so, and a start with a brief stops it once the create has passed every
	// check it can make before writing.
	var council *Task
	if k, err := Load(e, o.ID); err == nil && k.noticeRead(e) {
		if o.Brief == "" {
			if err := retire(e, k, o.DryRun); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("council %s has concluded and its notice was read, so a start stops it and never resumes it; run it again with %s", o.ID, k.CouncilRerun())
		}
		council = k
	}
	if _, err := os.Lstat(e.Home.Path("tasks", o.ID)); err == nil && council == nil {
		if !IsTask(e.Home, o.ID) {
			return nil, &refusal{fmt.Sprintf("%s is not a task, so task %s cannot start there", e.Home.Path("tasks", o.ID), o.ID), "munsu doctor names the step"}
		}
		if o.Brief != "" {
			return nil, taskExists(e, o.ID)
		}
		if o.Harness != "" || o.Layout != "" {
			e.warn(fmt.Sprintf("task %s exists, so --harness and --layout change nothing: its layout.yaml keeps its layout and harnesses; switch one seat with munsu restart %s/<seat> --harness H", o.ID, o.ID))
		}
		if k, err := Load(e, o.ID); err == nil && o.Project != "" && o.Project != k.Project {
			e.warn(fmt.Sprintf("task %s is in project %s, so --project %s changes nothing: a task keeps its project", o.ID, k.Project, o.Project))
		}
		if !o.DryRun {
			return resume(e, o.ID, o.parent, o.Gate)
		}
		t, err := Load(e, o.ID)
		if err == nil && o.Gate != nil {
			err = o.Gate(t)
		}
		return t, err
	}
	if o.Brief == "" && o.BriefGiven {
		return nil, fmt.Errorf("the brief for task %s is empty; give it text with munsu start %s -m TEXT", o.ID, o.ID)
	}
	if o.Brief == "" {
		return nil, fmt.Errorf("task %s does not exist; give it a brief with munsu start %s -m TEXT", o.ID, o.ID)
	}
	if err := refusePending(e, o.ID); err != nil {
		return nil, err
	}
	again := cmp.Or(o.Again, "munsu start "+o.ID+" again")
	if err := e.headroom(again); err != nil {
		return nil, err
	}
	proj, ok := e.Config.Projects[o.Project]
	if !ok || proj.Path == "" {
		return nil, noProject(e, o.Project)
	}
	// t gets its dir once the council at its id, if any, is stopped; a dry run's never does.
	t := &Task{ID: o.ID, UUID: NewUUID(), Project: o.Project, Host: cmp.Or(proj.Host, e.Config.Defaults.Host), Parent: o.parent,
		Plugins: e.Plugins.Active(o.Project)}
	host, err := e.Host(t.Host)
	if err != nil {
		return nil, configHost(err)
	}
	if t.Layout, err = o.newLayout(e); err != nil {
		return nil, err
	}
	if o.Gate != nil {
		if err := o.Gate(t); err != nil {
			return nil, err
		}
	}
	if o.Harness != "" {
		if _, err := loadHarness(e, o.Harness); err != nil {
			return nil, err
		}
	}
	ctx, g := context.Background(), e.Git(proj.Path, proj.CacheEnv)
	direct := t.direct(e)
	if direct {
		if err := t.primaryFree(e, again); err != nil {
			return nil, err
		}
	} else if t.BaseBranch = proj.Base; t.BaseBranch == "" {
		// -q makes a detached HEAD alone exit with no message; any other failure prints one.
		if t.BaseBranch, err = g.Run(ctx, "symbolic-ref", "--short", "-q", "HEAD"); errors.As(err, new(*exec.ExitError)) {
			return nil, &refusal{fmt.Sprintf("the primary %s is on a detached HEAD, so the task has no base branch", proj.Path),
				fmt.Sprintf("check out the branch tasks should base on with git -C %s switch <branch>, or set projects.%s.base with %s, then run %s", proj.Path, o.Project, EditConfig, again)}
		} else if err != nil {
			return nil, t.gone(e, err)
		}
	}
	if t.BaseSha, err = g.Run(ctx, "rev-parse", "--verify", "refs/heads/"+t.BaseBranch+"^{commit}"); err != nil {
		return nil, t.gone(e, err)
	}
	refs, err := g.Run(ctx, "for-each-ref", "--format=%(refname:short)", "refs/heads/munsu/"+o.ID+"-*")
	if err != nil {
		return nil, err
	}
	for _, ref := range strings.Fields(refs) {
		if !layout.SeatRE.MatchString(strings.TrimPrefix(ref, "munsu/"+o.ID+"-")) {
			continue
		}
		n, cerr := g.Run(ctx, "rev-list", "--count", "refs/heads/"+ref, "^"+t.BaseSha)
		count := n + " commits"
		switch {
		case cerr == nil && n == "0":
			return nil, fmt.Errorf("branch %s exists; delete it or pick another task id", ref)
		case cerr != nil:
			count = fmt.Sprintf("commits that git cannot count (%v)", cerr)
		case n == "1":
			count = "1 commit"
		}
		return nil, fmt.Errorf("branch %s exists and has %s past %s; pick another task id, or delete it, which drops that work", ref, count, t.BaseBranch)
	}
	t.Layout.Apply(e.Config, o.Project)
	for _, name := range slices.Sorted(maps.Keys(t.Layout.Roles)) {
		for _, h := range t.Layout.Roles[name].Harness {
			if _, err := loadHarness(e, h); err != nil {
				return nil, fmt.Errorf("role %s: %w", name, err)
			}
		}
	}
	fell, err := lead(e, t.Layout, o)
	if err != nil {
		return nil, err
	}
	if len(fell) > 0 {
		t.Harness = o.Harness
	}
	for _, s := range t.Layout.Seats() {
		if _, r, _ := t.role(s); r.Access == "write" {
			if _, _, err := t.provider(e, "", s, t.deliver(e)); err != nil {
				return nil, err
			}
		}
	}
	if err := t.Layout.Validate(&facts{e: e}); err != nil {
		return nil, fmt.Errorf("layout %s does not validate\n%w", t.Layout.Name, err)
	}
	ly, err := yaml.Marshal(t.Layout)
	if err != nil {
		return nil, err
	}
	if err := t.verify(e, fell); err != nil {
		return nil, err
	}
	prompts := map[string][]byte{}
	for name, r := range t.Layout.Roles {
		if prompts[name], err = layout.Prompt(r.Prompt, e.Home.Path("layouts")); err != nil {
			return nil, fmt.Errorf("role %s prompt: %w", name, err)
		}
		if prompts[name], err = e.rolePrompt(name, prompts[name]); err != nil {
			return nil, err
		}
	}
	if council != nil {
		if err := retire(e, council, o.DryRun); err != nil {
			return nil, err
		}
		// The watcher may have stopped the council since the check above, its apply left pending.
		if err := refusePending(e, o.ID); err != nil {
			return nil, err
		}
	}
	if o.DryRun {
		return t, nil
	}
	t.dir = e.Home.Path("tasks", o.ID)
	chain := []string{t.ID}
	if pid, _, ok := strings.Cut(t.Parent, "/"); ok {
		chain = []string{pid, t.ID}
	} else if err = e.adopt(t, host); err != nil {
		return nil, err
	}
	// A child's start hooks run and it is written under its parent's flock, so a racing stop or
	// retire of the parent either sees the child or wins before any hook runs.
	if len(chain) > 1 {
		lk, err := store.LockTasks(e.Home, chain[:1])
		if err != nil {
			return nil, err
		}
		defer lk.Unlock()
		_, seat, _ := strings.Cut(t.Parent, "/")
		s := &Seat{}
		if _, err := os.Lstat(e.Home.Path("tasks", chain[0], "task.yaml")); err != nil {
			return nil, fmt.Errorf("parent task %s is gone", chain[0])
		}
		if store.ReadYAML(e.Home.Path("tasks", chain[0], "seats", seat, "seat.yaml"), 1<<20, s) == nil && s.Retired {
			return nil, ErrRetired
		}
		if _, err := os.Lstat(t.dir); err == nil {
			return nil, taskExists(e, o.ID)
		}
	}
	// The start hooks' notices go to the task once it is written; a start that writes none
	// gives them to whoever asked for it.
	var ns []plugin.Notice
	var refused error
	written := false
	defer func() {
		if !written {
			t.unwritten(e, ns)
		}
	}()
	for _, r := range e.Plugins.Run(ctx, t.Plugins, plugin.Call{Hook: "start", Event: t.UUID + "/start/create", Project: t.Project,
		Context: map[string]any{"task": t.ID, "project": t.Project, "primary": proj.Path, "base_branch": t.BaseBranch, "base_sha": t.BaseSha, "layout": t.Layout.Name}}) {
		ns = append(ns, r.Notices...)
		if !r.OK && refused == nil {
			refused = fmt.Errorf("plugin %s refused start: %s", r.Plugin, r.Refuse)
		}
	}
	if refused != nil {
		return nil, refused
	}
	if err := os.MkdirAll(e.Home.Path("tasks"), 0o700); err != nil {
		return nil, err
	}
	if err := os.Mkdir(t.dir, 0o700); err != nil {
		return nil, taskExists(e, o.ID)
	}
	lk, err := store.LockTasks(e.Home, []string{t.ID})
	if err != nil {
		os.Remove(t.dir)
		return nil, err
	}
	defer lk.Unlock()
	e.Sys.beforeStartLock()
	sl, err := lockFile(filepath.Join(t.dir, "start.lock"))
	if err != nil {
		os.RemoveAll(t.dir)
		return nil, err
	}
	defer store.Unflock(sl)
	if err := t.written(e, direct, o.Brief, ly, prompts); err != nil {
		return nil, err
	}
	written = true
	t.notices(e, ns)
	var errs []error
	for _, s := range t.Layout.Seats() {
		errs = append(errs, spawnErr(s, t.spawn(e, host, s, false)))
	}
	if err := errors.Join(append(errs, t.convene(e))...); err != nil {
		return t, t.unstarted(err)
	}
	return t, nil
}

// unstarted is the error of a written task whose seats did not all start: each such seat with
// its cause and, for a reader of the open round, when that round counts it absent.
func (t *Task) unstarted(err error) error {
	r, open := t.CurrentRound()
	fi, ferr := os.Stat(filepath.Join(t.dir, "round"))
	var errs []error
	for _, f := range SpawnFailures(err) {
		at := ""
		if open && ferr == nil && slices.Contains(t.Readers(r.N), f.Seat) {
			at = fmt.Sprintf("; round %d counts it absent at %s", r.N, fi.ModTime().Add(t.Layout.Watch.ReviewTimeout).UTC().Format(time.RFC3339))
		}
		errs = append(errs, fmt.Errorf("%s did not start: %w%s", t.tag(f.Seat), f, at))
	}
	return fmt.Errorf("task %s is live, but %w\nfix it, then run munsu start %s, which respawns it", t.ID, errors.Join(append(errs, Unspawned(err)...)...), t.ID)
}

// written writes a new task and removes its dir on failure. A direct one writes, re-checks the
// primary and is removed under spawn.lock, taken after the task flocks as spawn takes it, so
// of two starts on one primary the second sees the first, and never a first that refused.
func (t *Task) written(e Env, direct bool, b string, ly []byte, prompts map[string][]byte) error {
	var lf *os.File
	var err error
	if direct {
		lf, err = lockSpawn(e)
	}
	if err == nil {
		err = t.write(b, ly, prompts)
	}
	if err == nil && direct {
		err = t.shared(e)
	}
	if err != nil {
		os.RemoveAll(t.dir)
	}
	if lf != nil {
		store.Unflock(lf)
	}
	return err
}

func (t *Task) write(b string, ly []byte, prompts map[string][]byte) error {
	if err := os.MkdirAll(filepath.Join(t.dir, "roles"), 0o700); err != nil {
		return err
	}
	for name, p := range prompts {
		if err := store.WriteFile(filepath.Join(t.dir, "roles", name+".md"), p, 0o600); err != nil {
			return err
		}
	}
	if err := t.record(t.Layout.Seats()...); err != nil {
		return err
	}
	return errors.Join(store.WriteFile(filepath.Join(t.dir, "layout.yaml"), ly, 0o600),
		store.WriteFile(filepath.Join(t.dir, "brief.md"), []byte(protocol+strings.TrimPrefix(b, protocol)+"\n"), 0o600), t.save())
}

// resume is §5 Recovery 1-5 under the task flock, or lockFor's for by, the seat of a start
// request, after gate, if any, accepts the loaded task; a standing task then resumes its
// children depth-first, taking their flocks after its own.
func resume(e Env, id, by string, gate func(*Task) error) (*Task, error) {
	lk, err := lockFor(e, id, by, "")
	if err != nil {
		return nil, err
	}
	defer lk.Unlock()
	t, err := loadLocked(e, id)
	if err == nil && gate != nil {
		err = gate(t)
	}
	if err != nil {
		return nil, err
	}
	host, err := e.Host(t.Host)
	if err != nil {
		return nil, err
	}
	sl, err := lockFile(filepath.Join(t.dir, "start.lock"))
	if err != nil {
		return nil, err
	}
	if t.Parent == "" {
		if err = e.adopt(t, host); err == nil {
			err = t.save()
		}
		if err != nil {
			store.Unflock(sl)
			return nil, err
		}
	}
	var errs []error
	for _, s := range t.seats() {
		errs = append(errs, spawnErr(s, t.spawn(e, host, s, true)))
	}
	err = errors.Join(append(errs, t.convene(e))...)
	store.Unflock(sl)
	if err != nil {
		errs = []error{t.unstarted(err)}
	} else {
		errs = nil
	}
	if t.Layout.Standing {
		kids, err := t.kids(e, "")
		errs = append(errs, err)
		for _, k := range kids {
			_, err := resume(e, k.ID, "", nil)
			errs = append(errs, err)
		}
	}
	return t, errors.Join(errs...)
}

// ErrRetired stops a seat request's action when its seat retired after the watcher consumed
// the request. It is checked under the requester task's flock, which retiring a seat takes.
var ErrRetired = errors.New("the requesting seat is retired")

// ResumeChild is a replayed start request's action from seat by: it resumes child id, and
// starts nothing, only while id is a live task descending from by, checked under the flocks
// the resume holds; otherwise it fails with ErrNotDescendant.
func ResumeChild(e Env, by, id string) (*Task, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	return resume(e, id, by, nil)
}

// Child serves a kind: start request from seat by, "<task>/<seat>" (§4 Starting a child). The
// caller has stopped a council at the id whose notice was read (Retire).
func Child(e Env, by string, o StartOpts) (*Task, error) {
	if err := checkID(o.ID); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(e.Home.Path("tasks", o.ID)); err == nil {
		if !Descends(e, o.ID, by) {
			return nil, fmt.Errorf("task %s exists and does not descend from %s; pick another id", o.ID, by)
		}
		return resume(e, o.ID, by, nil)
	}
	pid, seat, _ := strings.Cut(by, "/")
	p, err := Load(e, pid)
	if err != nil {
		return nil, err
	}
	chain, err := p.ancestors(e, "")
	if err != nil {
		return nil, err
	}
	ts, err := List(e)
	if err != nil {
		return nil, err
	}
	live := 0
	for _, t := range ts {
		if a, err := t.ancestors(e, ""); err == nil && len(a) > 1 && a[len(a)-1].ID == chain[len(chain)-1].ID {
			live++
		}
	}
	depth := 0
	for i, a := range chain {
		if d := cmp.Or(cmp.Or(a.Layout.Children, &layout.Children{}).Depth, 1); i == 0 || d < depth {
			depth = d
		}
	}
	ch := cmp.Or(p.Layout.Children, &layout.Children{})
	o.Project = cmp.Or(o.Project, p.Project)
	projects := ch.Projects
	if len(projects) == 0 {
		projects = []string{p.Project}
	}
	switch {
	case o.Layout == "":
		return nil, fmt.Errorf("start needs --layout naming one of layout %s's children.layouts %v", p.Layout.Name, ch.Layouts)
	case !slices.Contains(ch.Layouts, o.Layout):
		return nil, fmt.Errorf("layout %q is not in layout %s's children.layouts %v; start one of those", o.Layout, p.Layout.Name, ch.Layouts)
	case !slices.Contains(projects, o.Project):
		return nil, fmt.Errorf("project %s is not in children.projects %v; start the child in one of those", o.Project, projects)
	case live >= cmp.Or(ch.Max, 4):
		return nil, stopOne(e, p, seat, ts, fmt.Sprintf("%d live descendants of task %s fill children.max %d", live, chain[len(chain)-1].ID, cmp.Or(ch.Max, 4)))
	case len(ts) >= e.Config.MaxTasks:
		return nil, stopOne(e, p, seat, ts, fmt.Sprintf("%d tasks fill max_tasks %d", len(ts), e.Config.MaxTasks))
	case len(chain) > depth:
		return nil, fmt.Errorf("a child of %s would be at depth %d, past children.depth %d; ask the lead to start it", by, len(chain), depth)
	}
	s, err := p.seat(seat)
	if err != nil {
		return nil, err
	}
	o.parent, o.seatHarness = by, s.Harness
	e.Sys.beforeStart()
	return Start(e, o)
}

// stopOne is the refusal why of a child start by seat of task p that a stop would lift, out of
// the live tasks ts. A seat whose role may manage stop names the stops it can request itself: of
// its descendants with no live child, since a seat's stop never takes --children. Any other seat
// asks the seat it reports to.
func stopOne(e Env, p *Task, seat string, ts []*Task, why string) error {
	by := p.ID + "/" + seat
	role, _ := p.Layout.SeatRole(seat)
	var stops []string
	for _, t := range ts {
		if slices.Contains(p.Layout.Roles[role].CanManage, "stop") && Descends(e, t.ID, by) &&
			!slices.ContainsFunc(ts, func(c *Task) bool { return strings.HasPrefix(c.Parent, t.ID+"/") }) {
			stops = append(stops, "munsu stop "+t.ID)
		}
	}
	if len(stops) == 0 {
		return fmt.Errorf("%s; %s", why, Step(p.Layout.Up(seat), "ask %s to stop one"))
	}
	return &OwnStep{why, "stop one of yours whose work is done with " + strings.Join(stops, " or ")}
}

// lead gives each role of l with no harness the lead's harness, the first of: start --harness,
// the requesting seat's harness, the nearest ancestor process an adapter runs as, the Human's
// pick (§3 Start). It returns, for each role it filled, where that harness came from.
func lead(e Env, l *layout.Layout, o StartOpts) (map[string]string, error) {
	var need []string
	for name, r := range l.Roles {
		if len(r.Harness) == 0 {
			need = append(need, name)
		}
	}
	if len(need) == 0 {
		if o.Harness != "" {
			var from []string
			for _, name := range slices.Sorted(maps.Keys(l.Roles)) {
				f := "the layout"
				if k := l.Roles[name].HarnessFrom; k != "" {
					f = k + " in config.yaml"
				}
				if !slices.Contains(from, f) {
					from = append(from, f)
				}
			}
			e.warn(fmt.Sprintf("every role of layout %s has its harness, from %s, so --harness %s changes nothing", l.Name, strings.Join(from, " and "), o.Harness))
		}
		return nil, nil
	}
	h, from, err := leadHarness(e, o, e.Home.Path("harnesses"))
	if err != nil {
		return nil, err
	}
	fell := map[string]string{}
	for _, name := range need {
		r := l.Roles[name]
		r.Harness = store.Names{h}
		l.Roles[name] = r
		fell[name] = from
	}
	return fell, nil
}

// leadHarness is the lead's harness and where it came from.
func leadHarness(e Env, o StartOpts, hdir string) (string, string, error) {
	if o.Harness != "" {
		return o.Harness, "--harness", nil
	}
	if o.seatHarness != "" {
		return o.seatHarness, "the requesting seat's harness", nil
	}
	adapters := loadAdapters(hdir)
	if _, a, err := e.ancestorHarness(adapters); err != nil {
		return "", "", err
	} else if a != nil {
		return a.Name, "the agent running munsu", nil
	}
	if o.Pick == nil {
		return "", "", errors.New("munsu start runs outside any agent harness and has no terminal to ask on; pass --harness H (munsu harness list shows them)")
	}
	v, err := harness.LoadVerified(e.Home)
	if err != nil {
		return "", "", err
	}
	var choices []string
	for _, a := range adapters {
		// Only an adapter with some pass runs its version_cmd.
		if !slices.ContainsFunc(v.Rows, func(r harness.VerifiedRow) bool { return r.Harness == a.Name }) {
			continue
		}
		if ver, err := a.Version(); err == nil && slices.ContainsFunc(v.Rows, func(r harness.VerifiedRow) bool { return r.Harness == a.Name && r.Version == ver }) {
			choices = append(choices, a.Name)
		}
	}
	if len(choices) == 0 {
		return "", "", &refusal{"no installed adapter has a live pass", "run munsu harness verify <name>"}
	}
	h, err := o.Pick(choices)
	return h, "your pick", err
}

func loadAdapters(hdir string) []*harness.Adapter {
	var adapters []*harness.Adapter
	for _, n := range harness.List(hdir) {
		if a, err := harness.Load(n, hdir); err == nil {
			adapters = append(adapters, a)
		}
	}
	return adapters
}

// ancestorHarness is the nearest ancestor of the caller whose command is an adapter's, with that
// adapter; a nil adapter when none is.
func (e Env) ancestorHarness(adapters []*harness.Adapter) (pane.Ancestor, *harness.Adapter, error) {
	ancestry := e.Ancestry
	if ancestry == nil {
		ancestry = pane.Ancestry
	}
	as, err := ancestry()
	if err != nil {
		return pane.Ancestor{}, nil, err
	}
	for _, an := range as {
		for _, a := range adapters {
			if len(a.Command) > 0 && pane.SameProgram(an.Command, a.Command[0]) {
				return an, a, nil
			}
		}
	}
	return pane.Ancestor{}, nil, nil
}

// adopt records the caller's pane tag as t's lead, "" when it runs in no pane, so the lead is
// inbox-only, and the harness process that runs the lead there (§3 Start).
func (e Env) adopt(t *Task, host pane.Host) error {
	tag, err := host.Adopt()
	if errors.Is(err, pane.ErrNoPane) {
		tag, err = "", nil
	}
	if err != nil {
		return err
	}
	t.Lead, t.LeadProc = tag, e.leadProc(host, tag)
	return nil
}

// leadProc is the harness process the lead runs in pane tag: the nearest ancestor whose command
// is an adapter's, only while its terminal is the pane's. Anything unproven records none, and
// the lead gets only Notify.
func (e Env) leadProc(host pane.Host, tag string) *LeadProc {
	if tag == "" {
		return nil
	}
	an, a, err := e.ancestorHarness(loadAdapters(e.Home.Path("harnesses")))
	if err != nil || a == nil || an.TTY == "" {
		return nil
	}
	if tty, err := host.TTY(tag); err != nil || tty != an.TTY {
		return nil
	}
	id, err := e.Sys.probe(an.PID)
	if err != nil {
		return nil
	}
	id.Program = a.Command[0]
	return &LeadProc{Ident: id, Harness: a.Name, TTY: an.TTY}
}

// provider returns a seat's worktree provider: the recorded one, else the role's, the
// project's or the default, from the core or the task's plugin snapshot. A plugin provider
// hands each call's notices to notices.
func (t *Task) provider(e Env, name, seat string, notices func([]plugin.Notice)) (string, worktree.Provider, error) {
	proj := e.Config.Projects[t.Project]
	if name == "" {
		role, _, _ := t.role(seat)
		name = t.defaultProvider(e, role)
	}
	if p, ok := worktree.Core(name, e.Git("", proj.CacheEnv)); ok {
		return name, p, nil
	}
	if p, ok := e.Plugins.Provider(name, t.Project, t.UUID+"/worktree/"+seat, t.Plugins, notices); ok {
		return name, p, nil
	}
	return name, nil, &refusal{fmt.Sprintf("worktree provider %s is missing", name), "enable its plugin or set worktree in config.yaml"}
}

// passKey is the key of the live pass the §7 start gate wants for a seat of role running a.
func (t *Task) passKey(e Env, a *harness.Adapter, role string) harness.Key {
	return harness.Key{Provider: t.defaultProvider(e, role), Args: a.ArgsKey(t.Layout.Roles[role].Args)}
}

func (t *Task) defaultProvider(e Env, role string) string {
	r := t.Layout.Roles[role]
	if r.Access == "read" {
		return cmp.Or(r.Worktree, "git-worktree")
	}
	return cmp.Or(r.Worktree, e.Config.Projects[t.Project].Worktree, e.Config.Defaults.Worktree, "direct")
}

// direct reports whether a writer of t works in the primary, by its recorded provider or the
// one it would get.
func (t *Task) direct(e Env) bool {
	for _, s := range slices.Concat(t.Layout.Seats(), slices.Collect(maps.Keys(t.Dynamic))) {
		role, r, _ := t.role(s)
		// A task not yet written has no dir and no seat records.
		st := &Seat{}
		if t.dir != "" {
			st, _ = t.seat(s)
		}
		if r.Access == "write" && cmp.Or(st.Provider, t.defaultProvider(e, role)) == "direct" {
			return true
		}
	}
	return false
}

// primaryFree is the creation check of a direct task (§3 Start): the primary is on a branch,
// which becomes the task's base, it is clean, and no other live task writes in it. again is the
// start to run once the primary is fixed.
func (t *Task) primaryFree(e Env, again string) error {
	ctx, proj := context.Background(), e.Config.Projects[t.Project]
	g := e.Git(proj.Path, proj.CacheEnv)
	var err error
	if t.BaseBranch, err = g.Run(ctx, "symbolic-ref", "--short", "-q", "HEAD"); errors.Is(err, worktree.ErrNoDir) {
		return t.gone(e, err)
	} else if err != nil {
		return &refusal{fmt.Sprintf("the primary %s has a detached HEAD, so a direct task has no branch to work on", proj.Path), fmt.Sprintf("check out one with git -C %s switch <branch>, then run %s", proj.Path, again)}
	}
	if out, err := g.Run(ctx, "--no-optional-locks", "status", "--porcelain", "--untracked-files=normal"); err != nil || out != "" {
		return cmp.Or[error](err, &refusal{fmt.Sprintf("the primary %s has uncommitted or untracked files, which direct writers would share", proj.Path), fmt.Sprintf("commit or remove them (git -C %s status), then run %s", proj.Path, again)})
	}
	return t.shared(e)
}

// shared refuses while another live task has a direct writer in the same primary.
func (t *Task) shared(e Env) error {
	ts, err := List(e)
	if err != nil {
		return err
	}
	path := e.Config.Projects[t.Project].Path
	for _, o := range ts {
		if o.ID != t.ID && filepath.Clean(e.Config.Projects[o.Project].Path) == filepath.Clean(path) && o.direct(e) {
			return &refusal{fmt.Sprintf("task %s already has a direct writer in the primary %s", o.ID, path), fmt.Sprintf("stop it with munsu stop %s, or give this task's writers their own trees with worktree: git-worktree", o.ID)}
		}
	}
	return nil
}

// verify is the §7 start gate: every role's harnesses meet min_version and have a live pass
// for the role's provider and spawn fingerprint; a pass at another version only warns, once per
// warning.
func (t *Task) verify(e Env, fell map[string]string) error {
	v, err := harness.LoadVerified(e.Home)
	if err != nil {
		return err
	}
	warned := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(t.Layout.Roles)) {
		for _, h := range t.Layout.Roles[name].Harness {
			a, err := harness.Load(h, e.Home.Path("harnesses"))
			if err != nil {
				return err
			}
			ver, err := a.Version()
			if from, ok := fell[name]; ok && err != nil {
				return fmt.Errorf("role %s has no harness, so it runs %s (from %s): %w; set harness: on the role in layout %s, or pass --harness H", name, h, from, err, t.Layout.Name)
			}
			if err != nil {
				return fmt.Errorf("role %s: %w", name, err)
			}
			warn, err := a.Check(v, ver, t.passKey(e, a, name), fmt.Sprintf("munsu harness verify %s --layout %s --project %s", h, t.Layout.Name, t.Project))
			if err != nil {
				return fmt.Errorf("role %s: %w", name, err)
			}
			if warn != "" && !warned[warn] {
				warned[warn] = true
				e.warn(warn)
			}
		}
	}
	return nil
}

// facts answers layout validation, loading each harness once; one that fails to load is nil,
// and every fact holds for it (layout.Facts).
type facts struct {
	e  Env
	as map[string]*harness.Adapter
}

func (f *facts) load(h string) *harness.Adapter {
	a, ok := f.as[h]
	if !ok {
		a, _ = harness.Load(h, f.e.Home.Path("harnesses"))
		if f.as == nil {
			f.as = map[string]*harness.Adapter{}
		}
		f.as[h] = a
	}
	return a
}

func (f *facts) Isolates(h string) bool {
	a := f.load(h)
	return a == nil || len(a.Isolate.Argv) > 0
}

// isolates is the §4 isolate rule for a harness name, which restart and verify share; one that
// does not load cannot isolate.
func isolates(e Env, h string) bool {
	a, _ := harness.Load(h, e.Home.Path("harnesses"))
	return a != nil && len(a.Isolate.Argv) > 0
}

func (f *facts) Takes(h, key string) bool {
	a := f.load(h)
	return a == nil || a.Takes(key)
}

// refusePending refuses an id whose stopped task's stop apply is pending (§3 Start).
func refusePending(e Env, id string) error {
	if dir, pend, err := pending(e, id, true); err != nil || pend {
		return cmp.Or[error](err, &refusal{fmt.Sprintf("stopped task %s has a pending apply in %s", id, dir), "retry it with munsu stop " + id})
	}
	return nil
}

// pending returns the tasks/.done/<id>.<seconds> dir holding a pending apply, with pend set,
// or else the newest one, or "" when no stopped task has that id. With wait it waits out a
// running apply (applyOf); without, a running one counts as pending.
func pending(e Env, id string, wait bool) (dir string, pend bool, err error) {
	h := e.Home
	ents, err := os.ReadDir(h.Path("tasks", ".done"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	for _, d := range ents {
		sec, ok := strings.CutPrefix(d.Name(), id+".")
		if !ok || sec == "" || strings.Trim(sec, "0123456789") != "" {
			continue
		}
		dir = h.Path("tasks", ".done", d.Name())
		var before func()
		if wait {
			before = e.Sys.beforeApplyWait
		}
		if applyOf(dir, before) != noApply {
			return dir, true, nil
		}
	}
	return dir, false, err
}
