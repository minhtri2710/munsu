package task

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/plugin/hook"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/redact"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/worktree"
	"go.yaml.in/yaml/v3"
)

type StartOpts struct {
	ID, Brief, Layout, Project string
	// UUID is a new task's UUID; empty makes one.
	UUID string
	// BriefGiven is set when the caller passed a brief, even an empty one.
	BriefGiven bool
	// Harness is start --harness: the harness of roles that resolve to none.
	Harness string
	// Profile names the config profile whose harness, model and effort the write roles run.
	Profile string
	// Again is the command that repeats this start as its caller gave it, for the step of a
	// refusal of a new task; a seat's request has none, and its refusal reaches the seat
	// without the step.
	Again string
	// Pick asks the Human to choose one of choices, or takes the only one; nil when there is no
	// terminal.
	Pick func(choices []string) (string, error)
	// Unattended is set on a start nobody typed: the step that gives its roles a harness, since the
	// processes above it are not its caller's and there is no one to ask.
	Unattended string
	DryRun     bool
	After      []string
	// Gate refuses on the task, once it is resolved and before anything is written or resumed.
	Gate func(*Task) error
	// set by Child: the requesting seat and its harness.
	parent, seatHarness, budgetRun string
	queued                         *queuedStart
	// set by Fork.
	fork *forkPlan
}

func (o StartOpts) queueUUID() string {
	if o.queued != nil {
		return o.queued.UUID
	}
	return ""
}

// noProject refuses a project config.yaml does not record; an empty name means the cwd's
// repo is no project's.
func noProject(e Env, name string) error {
	if name == "" {
		return &refusal.Refusal{Why: fmt.Sprintf("cwd %s is not inside any project", e.Cwd), Step: "cd to a git repository and run munsu init there, or pass --project"}
	}
	return &refusal.Refusal{Why: fmt.Sprintf("no project %q in config.yaml", name), Step: "pass --project with a project munsu init recorded"}
}

// taskExists refuses an id that names a task already, in any project. A task still being
// written has no task.yaml yet, so its project is unnamed.
func taskExists(e Env, id string) error {
	in := ""
	if t, err := Load(e, id); err == nil && t.Project != "" {
		in = " in project " + t.Project
	}
	return &refusal.Refusal{Why: fmt.Sprintf("task %s exists%s (task ids are global)", id, in), Step: fmt.Sprintf("resume it with munsu start %s, or pick another id", id)}
}

func retire(ctx context.Context, e Env, k *Task, dryRun bool) error {
	if !dryRun {
		r, err := k.Retire(ctx, e)
		e.PrintNotices(r.Notices)
		for _, u := range r.Unread {
			e.warn(u.String())
		}
		return err
	}
	e.warn(fmt.Sprintf("council %s has concluded and its notice was read, so this start would stop it first, then create a new council", k.ID))
	r, err := Stop(ctx, e, k.ID, StopOpts{By: StopCouncil, UUID: k.UUID, DryRun: true})
	for _, u := range r.Unread {
		e.warn(u.Would())
	}
	return err
}

func (o StartOpts) newLayout(e Env) (*layout.Layout, error) {
	proj, key := e.Config.Projects[o.Project], DefaultLayoutKey+" in config.yaml"
	switch {
	case o.Layout != "":
		key = "--layout"
	case proj.Layout != "":
		key = LayoutKey(o.Project) + " in config.yaml"
	}
	l, err := layout.Load(cmp.Or(o.Layout, e.Config.Layout(o.Project)), e.Home.Layouts())
	if errors.Is(err, layout.ErrNoLayout) {
		return nil, refusal.Lead(key+": ", err, "")
	}
	if err != nil {
		return nil, refusal.Lead("", err, LayoutStep(err))
	}
	return l, nil
}

// applied is raw as o starts it: with the project's settings, then o's profile.
func (o StartOpts) applied(e Env, raw *layout.Layout) (*layout.Layout, error) {
	l := raw.Apply(e.Config, o.Project)
	if o.Profile == "" {
		return l, nil
	}
	p, ok := e.Config.Profiles[o.Profile]
	if !ok {
		return nil, NoProfile(o.Profile)
	}
	return l.Profile(o.Profile, p)
}

// fixCheck is the step for a user file that does not load, whose errors munsu check names.
const fixCheck = "fix it, then run munsu check"

// LayoutStep is the step after err, a layout that did not load: a mismatched name: text gives its
// own, so none; any other error is fixCheck.
func LayoutStep(err error) string {
	if errors.As(err, new(layout.NameMismatch)) {
		return ""
	}
	return fixCheck
}

func loadHarness(e Env, h string) (*harness.Adapter, error) {
	a, err := harness.Load(h, e.Home.Harnesses())
	if err != nil && !errors.Is(err, harness.ErrNoHarness) {
		return nil, refusal.Lead("", err, fixCheck)
	}
	return a, err
}

// Start creates a task from a brief, or, when no brief is given, resumes an existing one or queues
// again one whose queued start failed.
// Every refusal runs before the first write. A read council's stop is a write that only
// the start hooks' refusals, a child's re-checks under its parent's flock and a direct task's
// re-check, which removes what it wrote, follow; a seat that fails to spawn after that is
// retried by resuming.
func Start(ctx context.Context, e Env, o StartOpts) (*Task, error) {
	if err := ValidateID(o.ID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(o.Brief) == "" {
		o.Brief = ""
	}
	if len(o.After) != 0 && o.Brief == "" {
		return nil, &refusal.Refusal{Why: "--after is for a new task", Step: "give it a brief with -m or --brief, or drop --after to resume"}
	}
	if o.Brief == "" && !o.BriefGiven && o.Harness == "" && o.Layout == "" && o.parent == "" {
		if t, err := retryQueued(e, o); t != nil || err != nil {
			return t, err
		}
	}
	q, err := readQueue(e.Home)
	if err != nil {
		return nil, err
	}
	if err := reserved(q, o.ID, o.queueUUID()); err != nil {
		return nil, err
	}
	// A create in flight holds its dir's flock to its end, through every seat spawn, so wait it
	// out.
	if held, err := starting(e.Home, o.ID); err != nil {
		return nil, err
	} else if held {
		if lk, err := store.LockTasks(e.Home, []string{o.ID}); err == nil {
			lk.Unlock()
		}
	}
	// A council whose notice was read is stopped, so its id starts a new council: a bare start
	// stops it and says so, and a start with a brief stops it once the create has passed every
	// check it can make before writing.
	var council *Task
	k, kerr := Load(e, o.ID)
	if kerr == nil && k.noticeRead(e) {
		if o.queued != nil {
			return nil, taskExists(e, o.ID)
		}
		if o.Brief == "" {
			if err := retire(ctx, e, k, o.DryRun); err != nil {
				return nil, err
			}
			return nil, &refusal.Refusal{Why: fmt.Sprintf("council %s has concluded and its notice was read, so a start stops it and never resumes it", o.ID), Step: "run it again with " + k.CouncilRerun()}
		}
		council = k
	}
	if _, err := os.Lstat(e.Home.Tasks(o.ID)); err == nil && council == nil {
		if !(o.Brief != "" && abandonedCreating(e, e.Home.Tasks(o.ID), o.DryRun)) {
			return startExisting(ctx, e, o, k, kerr)
		}
	}
	if o.Brief == "" && o.BriefGiven {
		return nil, &refusal.Refusal{Why: fmt.Sprintf("the brief for task %s is empty", o.ID), Step: fmt.Sprintf("give it text with munsu start %s -m TEXT", o.ID)}
	}
	if o.Brief == "" {
		if recs, _ := Records(e, o.ID); len(recs) > 0 {
			if err := refusePending(e, o.ID); err != nil {
				return nil, err
			}
			return nil, &refusal.Refusal{Why: fmt.Sprintf("task %s is stopped, so there is nothing to resume; its record is %s", o.ID, recs[0].Dir), Step: fmt.Sprintf("start it again with a brief: munsu start %s -m TEXT", o.ID)}
		}
		return nil, &refusal.Refusal{Why: fmt.Sprintf("task %s does not exist", o.ID), Step: fmt.Sprintf("give it a brief with munsu start %s -m TEXT", o.ID)}
	}
	if err := refusePending(e, o.ID); err != nil {
		return nil, err
	}
	p, err := planStart(e, o)
	if err != nil {
		return nil, err
	}
	if o.fork != nil {
		// A fork is of the source as it is now, so it is never queued.
		dry := o
		dry.DryRun = true
		if err := queueStart(e, p.t, dry, p.harness, false); err != nil {
			return nil, err
		}
		if p.t.Queued != nil {
			return nil, unforkable(strings.Join(p.t.Queued.Blocked, "; "))
		}
	} else if p.t.Parent == "" && o.queued == nil {
		if err := queueStart(e, p.t, o, p.harness, false); err != nil {
			return nil, err
		}
		if p.t.Queued != nil {
			return p.t, nil
		}
	}
	return createStart(ctx, e, o, p, council)
}

// startExisting resumes task o.ID, which exists, k as Load read it with err; a dry run only
// gates it.
func startExisting(ctx context.Context, e Env, o StartOpts, k *Task, err error) (*Task, error) {
	if !IsTask(e.Home, o.ID) {
		return nil, &refusal.Refusal{Why: fmt.Sprintf("%s is not a task, so task %s cannot start there", e.Home.Tasks(o.ID), o.ID), Step: "munsu doctor names the step"}
	}
	if o.Brief != "" {
		return nil, taskExists(e, o.ID)
	}
	if o.Harness != "" || o.Layout != "" {
		e.warn(fmt.Sprintf("task %s exists, so --harness and --layout change nothing: its layout.yaml keeps its layout and harnesses; switch one seat with munsu restart %s/<seat> --harness H", o.ID, o.ID))
	}
	if err == nil && o.Project != "" && o.Project != k.Project {
		e.warn(fmt.Sprintf("task %s is in project %s, so --project %s changes nothing: a task keeps its project", o.ID, k.Project, o.Project))
	}
	if !o.DryRun {
		return resume(ctx, e, o.ID, o.parent, o.Gate)
	}
	if err == nil && o.Gate != nil {
		err = o.Gate(k)
	}
	return k, err
}

// startPlan is a new task that passed every check planStart makes before a write.
type startPlan struct {
	t       *Task
	host    pane.Host
	path    string
	again   string
	ly      []byte
	prompts map[string][]byte
	harness string
}

// planStart builds and checks task o.ID from its layout, harnesses and prompts, and writes nothing.
func planStart(e Env, o StartOpts) (*startPlan, error) {
	again := cmp.Or(o.Again, "munsu start "+o.ID+" again")
	proj, ok := e.Config.Projects[o.Project]
	if !ok || proj.Path == "" {
		return nil, noProject(e, o.Project)
	}
	// t gets its dir once the council at its id, if any, is stopped; a dry run's never does.
	t := &Task{ID: o.ID, UUID: cmp.Or(o.UUID, NewUUID()), Project: o.Project, Host: e.Config.Host(o.Project), Parent: o.parent, BudgetRun: o.budgetRun,
		Plugins: e.Plugins.Active(o.Project)}
	if o.queued != nil {
		t.UUID, t.Host, t.Lead, t.Workflow, t.Handed = o.queued.UUID, o.queued.Host, o.queued.Lead, o.queued.Workflow, o.queued.handed
	}
	var err error
	if o.fork != nil {
		t.Layout, t.Profile = o.fork.layout, o.fork.profile
	} else if t.Layout, err = o.newLayout(e); err != nil {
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
	raw := t.Layout
	// A fork keeps the source's snapshot, which was applied when the source started.
	if o.fork == nil {
		if t.Layout, err = o.applied(e, raw); err != nil {
			return nil, err
		}
		t.Profile = o.Profile
	}
	// The config can have changed since the run was made.
	if o.queued != nil && o.queued.Workflow != "" {
		if err := t.canStep(e); err != nil {
			return nil, err
		}
	}
	if o.queued != nil && t.Layout.Limits.MaxRounds == 0 {
		l := *t.Layout
		l.Limits.MaxRounds, t.Layout = o.queued.MaxRounds, &l
	}
	if caps := t.scopes(e, []string{""}); len(caps) > 0 && t.startsInPane() {
		return nil, budgetStop(caps[0].Scope, "unknown spend for unmetered pane in "+t.ID, "use a headless layout")
	}
	host, err := e.leadHost(t, t.startsInPane())
	if err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(t.Layout.Roles)) {
		for _, h := range t.Layout.Roles[name].Harness {
			if _, err := loadHarness(e, h); err != nil {
				return nil, refusal.Lead("role "+name+": ", err, "")
			}
		}
	}
	resolvedHarness, fell, err := lead(e, t.Layout, o, "munsu start")
	if err != nil {
		return nil, err
	}
	if len(fell) > 0 {
		t.Harness = o.Harness
	}
	for _, s := range t.Layout.Seats() {
		if _, r, _ := t.role(s); r.Access == layout.AccessWrite {
			if _, _, err := t.provider(e, "", s, t.deliver(e)); err != nil {
				return nil, err
			}
		}
	}
	if err := t.Layout.Validate(&facts{e: e}); err != nil {
		// munsu check validates the layout file as written, so it names this only when the file itself fails.
		step := ""
		if raw.Validate(&facts{e: e}) != nil {
			step = fixCheck
		}
		return nil, refusal.Lead("", fmt.Errorf("layout %s does not validate\n%w", t.Layout.Name, err), step)
	}
	ly, err := yaml.Marshal(t.Layout)
	if err != nil {
		return nil, err
	}
	if err := t.verify(e, fell, false); err != nil {
		return nil, err
	}
	prompts := map[string][]byte{}
	for name, r := range t.Layout.Roles {
		if o.fork != nil {
			prompts[name] = o.fork.prompts[name]
			continue
		}
		if prompts[name], err = layout.Prompt(r.Prompt, e.Home.Layouts()); err != nil {
			return nil, refusal.Lead("role "+name+" prompt: ", err, "")
		}
		if prompts[name], err = e.rolePrompt(name, prompts[name]); err != nil {
			return nil, err
		}
	}
	return &startPlan{t: t, host: host, path: proj.Path, again: again, ly: ly, prompts: prompts, harness: resolvedHarness}, nil
}

// createStart makes p's task: the last checks, then the read council's stop, the start hooks
// under a parent's flock, the write and the spawns.
func createStart(ctx context.Context, e Env, o StartOpts, p *startPlan, council *Task) (*Task, error) {
	t, again := p.t, p.again
	var err error
	if err := e.headroom(again); err != nil {
		return nil, err
	}
	direct := t.direct(e)
	if o.fork != nil && direct {
		return nil, unforkable("a writer of layout " + t.Layout.Name + " works in the primary checkout, which takes no second branch")
	}
	// A fork's base is the source's, which startBase checks by its branch and must not move.
	var configured string
	if o.fork != nil {
		configured = o.fork.baseBranch
	}
	if t.Workflow != "" {
		err = t.runBase(ctx, e, again)
	} else {
		err = t.startBase(ctx, e, configured, again)
	}
	if err != nil {
		return nil, err
	}
	if o.fork != nil {
		t.BaseSha = o.fork.baseSha
	}
	if _, err := e.Copied(ctx, t.Project, t.BaseSha); err != nil {
		return nil, err
	}
	if n := len(e.Config.Projects[t.Project].CopyIgnored); direct && n > 0 {
		e.warn(fmt.Sprintf("copy_ignored of project %s copies nothing for a writer in the primary checkout, which has the files itself", t.Project))
	}
	if council != nil {
		if err := retire(ctx, e, council, o.DryRun); err != nil {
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
	t.place = placeOf(e.Home, o.ID)
	chain := []string{t.ID}
	if pid, _, ok := strings.Cut(t.Parent, "/"); ok {
		chain = []string{pid, t.ID}
	} else if o.queued == nil {
		if t.Lead, err = e.adopt(p.host); err != nil {
			return nil, err
		}
	}
	// A child's start hooks run and it is written under its parent's flock, so a racing stop or
	// retire of the parent either sees the child or wins before any hook runs.
	if len(chain) > 1 {
		lk, err := store.LockTasks(e.Home, chain[:1])
		if err != nil {
			return nil, err
		}
		defer lk.Unlock()
		if _, err := os.Lstat(placeOf(e.Home, chain[0]).dir.TaskYAML()); err != nil {
			return nil, fmt.Errorf("parent task %s is gone", chain[0])
		}
		if err := retired(e, t.Parent); err != nil {
			return nil, err
		}
		if _, err := os.Lstat(string(t.dir)); err == nil && !abandonedCreating(e, string(t.dir), false) {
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
	for _, r := range e.Plugins.Run(ctx, t.Plugins, plugin.Call{Hook: hook.Start, Event: hook.Start.Event(t.UUID, "create"), Project: t.Project,
		Context: t.startContext(p.path)}) {
		ns = append(ns, r.Notices...)
		switch {
		case r.OK || refused != nil:
		case r.Failed != nil:
			refused = e.Plugins.Crash(r, "")
		default:
			refused = plugin.Refused(r.Plugin, "start", r.Refuse, again)
		}
	}
	if refused != nil {
		return nil, refused
	}
	if err := os.MkdirAll(e.Home.Tasks(), 0o700); err != nil {
		return nil, err
	}
	made, held, err := makeStartDir(e, t, o)
	if err != nil {
		return nil, err
	}
	defer made.Close()
	// A start that fails before its task is written takes back only the dir it made.
	undo := func() { discard(e.Home.Tasks(), string(t.dir), made) }
	wake := false
	defer func() {
		if wake {
			store.WakeWatch(e.Home)
		}
	}()
	defer store.Unflock(held)
	e.Sys.hook(beforeSeatClaim)
	release, err := t.markSpawning(t.Layout.Seats()...)
	if err != nil {
		undo()
		return nil, err
	}
	defer release()
	var forked map[string]*taskdir.Seat
	if o.fork != nil {
		forked = map[string]*taskdir.Seat{o.fork.seat: o.fork.record}
	}
	if err := t.written(e, direct, o.Brief, p.ly, p.prompts, forked, undo); err != nil {
		if errors.Is(err, errQueueCapacity) && o.fork != nil {
			return nil, unforkable(err.Error())
		}
		if errors.Is(err, errQueueCapacity) && o.queued == nil {
			if err := queueStart(e, t, o, p.harness, true); err != nil {
				return nil, err
			}
			return t, nil
		}
		return nil, err
	}
	written = true
	e.event(t.dir, taskdir.Event{Kind: taskdir.EventTaskStarted})
	t.notices(e, ns)
	var errs []error
	for _, s := range t.Layout.Seats() {
		errs = append(errs, spawnErr(s, t.spawn(ctx, e, p.host, s, false, true)))
	}
	err = errors.Join(append(errs, t.convene(ctx, e))...)
	wake = true
	if err != nil {
		return t, t.unstarted(err)
	}
	return t, nil
}

// startBaseFast resolves the base branch, base commit SHA, and absence of any seat branch
// directly from the primary repository's .git directory in pure Go, avoiding git subprocesses
// on the common path. Any non-standard layout (linked worktree, packed object, packed-refs
// collision, missing loose object, or existing seat branch) returns false so startBase falls
// back to git for exact error and refusal parity.
func (t *Task) startBaseFast(primary, configuredBase string) (branch, sha string, ok bool) {
	gitDir := filepath.Join(primary, ".git")
	fi, err := os.Lstat(gitDir)
	if err != nil || !fi.IsDir() {
		return "", "", false
	}
	branch = configuredBase
	if branch == "" {
		b, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
		if err != nil {
			return "", "", false
		}
		ref, isSym := strings.CutPrefix(strings.TrimSpace(string(b)), "ref: refs/heads/")
		if !isSym || ref == "" || strings.HasPrefix(ref, "/") || strings.Contains(ref, "..") {
			return "", "", false
		}
		branch = ref
	} else if strings.HasPrefix(branch, "/") || strings.Contains(branch, "..") {
		return "", "", false
	}
	baseRef := "refs/heads/" + branch
	// Resolve baseRef from loose ref first, then packed-refs.
	if rb, err := os.ReadFile(filepath.Join(gitDir, filepath.FromSlash(baseRef))); err == nil {
		sha = strings.TrimSpace(string(rb))
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", "", false
	}
	// Check packed-refs both for baseRef (if not loose) and for any conflicting seat branch.
	seatPrefix := "refs/heads/" + seatBranch(t.ID, "")
	if pb, err := os.ReadFile(filepath.Join(gitDir, "packed-refs")); err == nil {
		for line := range strings.Lines(string(pb)) {
			if line == "" || line[0] == '#' || line[0] == '^' {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			if sha == "" && fields[1] == baseRef {
				sha = fields[0]
			}
			if strings.HasPrefix(fields[1], seatPrefix) {
				if short, cut := strings.CutPrefix(fields[1], "refs/heads/"); cut && isSeatBranch(t.ID, short) {
					return "", "", false
				}
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", "", false
	}
	if !worktree.ShaRE.MatchString(sha) {
		return "", "", false
	}
	// Verify the loose commit object exists; if it is packed, fall back to git to confirm type==commit.
	ofi, err := os.Stat(filepath.Join(gitDir, "objects", sha[:2], sha[2:]))
	if err != nil || !ofi.Mode().IsRegular() {
		return "", "", false
	}
	// Check loose refs/heads/munsu/ for any existing seat branch of t.ID.
	munsuDir := filepath.Join(gitDir, "refs", "heads", "munsu")
	if f, err := os.Open(munsuDir); err == nil {
		names, rerr := f.Readdirnames(-1)
		_ = f.Close()
		if rerr != nil {
			return "", "", false
		}
		prefix := t.ID + "-"
		for _, n := range names {
			if strings.HasPrefix(n, prefix) && isSeatBranch(t.ID, "munsu/"+n) {
				return "", "", false
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", "", false
	}
	return branch, sha, true
}

// Base is the branch a task of project started now is based on, and its commit.
func Base(ctx context.Context, e Env, project, again string) (branch, sha string, err error) {
	t := &Task{Project: project, Layout: &layout.Layout{}}
	err = t.startBase(ctx, e, "", again)
	return t.BaseBranch, t.BaseSha, err
}

// runBase is startBase of a step of a formula run: the commit the run recorded, while its branch in
// git is there. A merge can move both between the two reads, so a difference is read again once.
func (t *Task) runBase(ctx context.Context, e Env, again string) error {
	for try := 0; ; try++ {
		h, err := t.runHead(e)
		if err != nil {
			return err
		}
		t.BaseSha = ""
		if err := t.startBase(ctx, e, h.Branch, again); err != nil && t.BaseSha != "" {
			return err
		}
		if t.BaseSha != "" && (t.BaseSha == h.Sha || t.BaseSha == h.Next) {
			t.BaseSha = h.Sha
			return nil
		}
		if try > 0 {
			return h.Moved(e, t.Project, t.BaseSha, "run "+again)
		}
	}
}

// Moved is the refusal of a run branch of project found at tip, "" when it is gone, in place of the
// commit munsu left it at; then is what to do once it is back.
func (h RunHead) Moved(e Env, project, tip, then string) *refusal.Refusal {
	at, drops := "is at "+tip, ", which drops what is there now"
	if tip == "" {
		at, drops = "is gone", ""
	}
	return &refusal.Refusal{Why: fmt.Sprintf("branch %s %s, and munsu left it at %s, so something else moved it", h.Branch, at, h.Sha),
		Step: fmt.Sprintf("put it back with git -C %s update-ref --no-deref refs/heads/%s %s%s, then %s", ShellArg(e.Config.Projects[project].Path), h.Branch, h.Sha, drops, then)}
}

// startBase sets t's base, branch base or else the project's, and refuses a seat branch of t.ID.
func (t *Task) startBase(ctx context.Context, e Env, base, again string) error {
	proj := e.Config.Projects[t.Project]
	base = cmp.Or(base, proj.Base)
	direct := t.direct(e)
	if !direct {
		if branch, sha, ok := t.startBaseFast(proj.Path, base); ok {
			t.BaseBranch, t.BaseSha = branch, sha
			return nil
		}
	}
	gctx, g := context.WithoutCancel(ctx), e.Git(proj.Path, proj.CacheEnv)
	var err error
	if direct {
		if err := t.primaryFree(gctx, e, again); err != nil {
			return err
		}
	} else if t.BaseBranch = base; t.BaseBranch == "" {
		var detached bool
		if t.BaseBranch, detached, err = g.Branch(gctx); detached {
			return &refusal.Refusal{Why: fmt.Sprintf("the primary %s is on a detached HEAD, so the task has no base branch", proj.Path), Step: fmt.Sprintf("check out the branch tasks should base on with git -C %s switch <branch>, or set projects.%s.base with %s, then run %s", ShellArg(proj.Path), t.Project, EditConfig, again)}
		} else if err != nil {
			return t.gone(e, err)
		}
	}
	baseRef := "refs/heads/" + t.BaseBranch
	out, err := g.Run(gctx, "for-each-ref", "--format=%(refname) %(objectname) %(objecttype)", baseRef, "refs/heads/"+seatBranch(t.ID, "*"))
	if err != nil {
		return t.gone(e, err)
	}
	var seatRef string
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		ref, obj, typ := fields[0], fields[1], fields[2]
		if ref == baseRef && typ == "commit" {
			t.BaseSha = obj
			continue
		}
		if short, ok := strings.CutPrefix(ref, "refs/heads/"); ok && isSeatBranch(t.ID, short) && seatRef == "" {
			seatRef = short
		}
	}
	if t.BaseSha == "" {
		return &refusal.Refusal{Why: fmt.Sprintf("branch %s of project %s does not exist or has no commit yet", t.BaseBranch, t.Project), Step: fmt.Sprintf("commit on it in %s, or set projects.%s.base with %s, then run %s", proj.Path, t.Project, EditConfig, again)}
	}
	// The first seat branch, in refname order, is the one named.
	if seatRef == "" {
		return nil
	}
	n, cerr := g.Count(gctx, "refs/heads/"+seatRef, "^"+t.BaseSha)
	if cerr == nil && n == "0" {
		return &refusal.Refusal{Why: "branch " + seatRef + " exists", Step: "delete it or pick another task id"}
	}
	return &refusal.Refusal{Why: fmt.Sprintf("branch %s exists and has %s past %s", seatRef, commits(n, cerr), t.BaseBranch), Step: "pick another task id, or delete it, which drops that work"}
}

// unstarted is the error of a written task whose seats did not all start: each such seat with
// its cause and, for a reader of the open round, when that round counts it absent. A round
// that cannot be read is named too, never read as no open round.
func (t *Task) unstarted(err error) error {
	r, open, rerr := t.CurrentRound()
	var due time.Time
	if open {
		due, rerr = t.RoundDue()
	}
	var errs []error
	// A seat whose launch is uncertain is one no start respawns; its own error names its restart.
	respawns := rerr != nil || len(Unspawned(err)) > 0
	for _, f := range SpawnFailures(err) {
		at := ""
		if open && rerr == nil && slices.Contains(t.Readers(r.N), f.Seat) {
			at = fmt.Sprintf("; round %d counts it absent at %s", r.N, due.UTC().Format(time.RFC3339))
		}
		errs = append(errs, fmt.Errorf("%s did not start: %w%s", t.tag(f.Seat), f, at))
		respawns = respawns || !errors.As(f, new(*UncertainLaunch))
	}
	joined := errors.Join(append(append(errs, rerr), Unspawned(err)...)...)
	if !respawns {
		return fmt.Errorf("task %s is live, but %w", t.ID, joined)
	}
	return fmt.Errorf("task %s is live, but %w\nfix it, then run munsu start %s, which respawns it", t.ID, joined, t.ID)
}

// written writes a new task and runs undo, which takes back its dir, on failure. Per-task files
// (roles, seat records, layout.yaml, brief.md) are written before taking spawn.lock while t.dir
// is exclusively held by the task flock; capacity/direct/child checks and an atomic no-sync task.yaml write (which makes
// the task visible to Scan/countLiveTasks) run under spawn.lock, and task.yaml + t.dir are
// fsynced immediately after releasing spawn.lock while the per-task flock is still held.
func (t *Task) written(e Env, direct bool, b string, ly []byte, prompts map[string][]byte, records map[string]*taskdir.Seat, undo func()) error {
	if err := t.writePrep(b, ly, prompts, records); err != nil {
		undo()
		return err
	}
	child := t.Parent != ""
	seats := t.Layout.Seats()
	if t.Layout.Council {
		seats = append(seats, t.Readers(1)...)
	}
	err := t.admit(e, seats, "task does not start", func() error {
		if !child {
			if err := rootCapacity(e); err != nil {
				return err
			}
		}
		if err := t.dir.WriteYAMLNoSync(t.dir.TaskYAML(), t); err != nil {
			return err
		}
		if direct {
			if err := t.shared(e); err != nil {
				return err
			}
		}
		if child {
			return t.fits(e)
		}
		return nil
	})
	if err != nil {
		undo()
		return err
	}
	if err := t.syncTaskYAML(); err != nil {
		undo()
		return err
	}
	_ = t.dir.Remove(filepath.Join(string(t.dir), creatingMarker))
	return nil
}

func (t *Task) syncTaskYAML() error {
	f, err := t.dir.OpenFile(t.dir.TaskYAML(), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	serr := f.Sync()
	cerr := f.Close()
	if err := cmp.Or(serr, cerr); err != nil {
		return err
	}
	_ = store.SyncDir(string(t.dir))
	return nil
}

// writePrep writes a new task's files; a seat in records starts from that seat.yaml.
func (t *Task) writePrep(b string, ly []byte, prompts map[string][]byte, records map[string]*taskdir.Seat) error {
	rt, err := t.dir.Root()
	if err != nil {
		return err
	}
	defer rt.Close()
	if err := mkdirAt(rt, t.dir, t.dir.Roles()); err != nil {
		return err
	}
	for name, p := range prompts {
		if err := writeFileAtNoSync(rt, t.dir, t.dir.Role(name), p, 0o600); err != nil {
			return err
		}
	}
	for _, s := range t.Layout.Seats() {
		role, _, err := t.role(s)
		if err != nil {
			return err
		}
		if err := mkdirAt(rt, t.dir, string(t.SeatDir(s))); err != nil {
			return err
		}
		// A record is synced now: a seat.yaml lost to a crash would start the seat blank.
		write, record := writeYAMLAtNoSync, &taskdir.Seat{Role: role}
		if r := records[s]; r != nil {
			write, record = writeYAMLAt, r
		}
		if err := write(rt, t.dir, t.SeatDir(s).SeatYAML(), record); err != nil {
			return err
		}
	}
	return errors.Join(
		writeFileAtNoSync(rt, t.dir, t.dir.LayoutYAML(), ly, 0o600),
		writeFileAtNoSync(rt, t.dir, t.dir.Brief(), []byte(protocol+strings.TrimPrefix(b, protocol)+"\n"), 0o600),
	)
}

// resume, under the task flock (or lockFor's for by, the seat of a start request), once gate, if
// any, accepts the loaded task, adopts a root task's lead, respawns each seat spawn does not skip,
// and opens a council's first round; a standing task then resumes its children depth-first,
// taking their flocks after its own, each child's error a KidError.
func resume(ctx context.Context, e Env, id, by string, gate func(*Task) error) (*Task, error) {
	wake := false
	defer func() {
		if wake {
			store.WakeWatch(e.Home)
		}
	}()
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
	// Readers a round file that cannot be read leaves out may run in a pane, so the host is needed.
	spawns, serr := t.Spawns()
	host, err := e.leadHost(t, serr != nil || t.InPane(spawns...))
	if err != nil {
		return nil, err
	}
	// A round file that cannot be read leaves out the readers; convene returns its error.
	seats, _ := t.seats()
	gens := map[string]int{}
	for _, s := range seats {
		if st, err := t.seat(s); err == nil {
			gens[s] = st.Gen
		}
	}
	var pending []string
	alive := map[string]bool{}
	for _, name := range spawns {
		if !t.capped(e, name) {
			continue
		}
		st, err := t.seat(name)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if t.resumeSkips(name, st) {
			continue
		}
		if id, err := t.ident(name); err == nil {
			switch t.SeatAlive(e, host, name, id) {
			case proc.Alive:
				alive[name] = true
				continue
			case proc.Unknown:
				return nil, unknownSeat(t, name)
			}
			// Its spawn refuses it, so no generation is admitted for it.
			if e.notLeft(t, host, name) != nil {
				continue
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, refusal.Lead("seat "+t.tag(name)+": ", err, "not respawned")
		}
		pending = append(pending, name)
	}
	if err := t.ensureAdmission(e, pending, "seats do not resume"); err != nil {
		return nil, err
	}
	release, err := t.markSpawning(seats...)
	if err != nil {
		return nil, err
	}
	if t.Parent == "" {
		if t.Lead, err = e.adopt(host); err == nil {
			err = t.save()
		}
		if err != nil {
			release()
			return nil, err
		}
	}
	var errs []error
	for _, s := range seats {
		if !alive[s] {
			errs = append(errs, spawnErr(s, t.spawn(ctx, e, host, s, true, false)))
		}
	}
	err = errors.Join(append(errs, t.convene(ctx, e))...)
	release()
	wake = true
	// A council's first readers, which convene opened, are in the report too.
	if now, rerr := t.seats(); rerr == nil {
		seats = now
	}
	t.Resumed = t.resumed(e, seats, gens, err)
	if err != nil {
		errs = []error{t.unstarted(err)}
	} else {
		t.revived(host, "")
		errs = nil
	}
	if t.Layout.Standing {
		kids, err := t.kids(e, "")
		errs = append(errs, err)
		for _, k := range kids {
			if _, err := resume(ctx, e, k.ID, "", nil); err != nil {
				errs = append(errs, &KidError{k.ID, err})
			}
		}
	}
	return t, errors.Join(errs...)
}

// SeatResume is what one resume did to a seat, read from its spawn's error and seat.yaml:
// resumed (the same conversation), fresh (a new one), queued (a headless run the watcher has not started), running (left as it was), uncertain (a
// launch no one could prove; Note is its restart) or failed (Note is the refusal's first line).
type SeatResume struct {
	Seat    string `json:"seat"`
	Outcome string `json:"outcome"`
	Note    string `json:"note,omitempty"`
}

// resumed reports each of seats but a retired one, gens holding each one's generation before
// the resume and err its spawns' joined error.
func (t *Task) resumed(e Env, seats []string, gens map[string]int, err error) []SeatResume {
	failed := map[string]*SpawnError{}
	for _, f := range SpawnFailures(err) {
		failed[f.Seat] = f
	}
	head := func(err error) string { l, _, _ := strings.Cut(err.Error(), "\n"); return l }
	out := []SeatResume{}
	for _, name := range seats {
		// As spawn, a seat.yaml not written yet is a seat of generation 0.
		st, serr := t.seat(name)
		if errors.Is(serr, fs.ErrNotExist) {
			serr = nil
		}
		r := SeatResume{Seat: name}
		// A launch record is read as the watcher reads it: an ident written late clears it, and a
		// pending one whose starter died is uncertain. The caller holds the flock.
		pending := false
		if serr == nil && st.Launch != nil && st.Launch.Gen == st.Gen {
			_, ierr := t.ident(name)
			if _, changed := t.CheckLaunch(e, name, st, ierr); changed {
				serr = t.dir.WriteYAML(t.SeatDir(name).SeatYAML(), st)
			}
			pending = st.Launch != nil && st.Launch.State != taskdir.LaunchUncertain
		}
		switch f := failed[name]; {
		case f != nil && errors.As(f, new(*UncertainLaunch)), f == nil && serr == nil && st.HasUncertainLaunch():
			r.Outcome, r.Note = "uncertain", "munsu restart "+t.tag(name)
		case f != nil:
			r.Outcome, r.Note = "failed", head(f)
		case serr != nil:
			r.Outcome, r.Note = "failed", head(serr)
		case st.Retired:
			continue
		case queued(t, name, st):
			r.Outcome, r.Note = "queued", "the watcher starts its run"
		case st.Gen != gens[name] && st.Resume && t.resumes(e, st):
			r.Outcome = "resumed"
			if st.Adopted != nil {
				r.Note = st.Adopted.Note()
			}
		case st.Gen != gens[name]:
			r.Outcome = "fresh"
			if st.Forking() {
				r.Note = "forks " + st.Fork.From()
			}
		default:
			// Left as it was: alive, flagged, a reader with its verdict, or a launch another
			// start is still making.
			r.Outcome = "running"
			if st.Attention != "" {
				r.Note = "attention " + st.Attention
			} else if pending {
				r.Note = "launch pending"
			}
		}
		out = append(out, r)
	}
	return out
}

// queued reports whether headless seat name, read as st, has no run yet and waits for the
// watcher to start one, as the watcher reads it.
func queued(t *Task, name string, st *taskdir.Seat) bool {
	_, ierr := t.ident(name)
	why, xerr := t.SeatDir(name).ExitWhy(st.Gen)
	return xerr == nil && t.RunWaits(name, st, ierr, why)
}

// resumes reports whether st's harness takes its session back: an adapter with no
// session_resume, as codex's, starts a new conversation however the seat was respawned.
func (t *Task) resumes(e Env, st *taskdir.Seat) bool {
	a, err := harness.Load(st.Harness, e.Home.Harnesses())
	return err == nil && a.Resumes()
}

// ErrRetired stops a seat request's action when its seat retired after the watcher consumed
// the request. It is checked under the requester task's flock, which retiring a seat takes.
var ErrRetired = errors.New("the requesting seat is retired")

// ResumeChild is a replayed start request's action from seat by: it resumes child id, and
// starts nothing, only while id is a live task descending from by, checked under the flocks
// the resume holds; otherwise it fails with ErrNotDescendant.
func ResumeChild(ctx context.Context, e Env, by, id string) (*Task, error) {
	if err := ValidateID(id); err != nil {
		return nil, err
	}
	return resume(ctx, e, id, by, nil)
}

// Child serves a kind: start request from seat by, "<task>/<seat>". The
// caller has stopped a council at the id whose notice was read (Retire).
func Child(ctx context.Context, e Env, by string, o StartOpts) (*Task, error) {
	if err := ValidateID(o.ID); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(e.Home.Tasks(o.ID)); err == nil {
		if !(o.Brief != "" && abandonedCreating(e, e.Home.Tasks(o.ID), o.DryRun)) {
			if !descends(e, o.ID, by) {
				return nil, &refusal.Refusal{Why: fmt.Sprintf("task %s exists and does not descend from %s", o.ID, by), Step: "pick another id"}
			}
			return resume(ctx, e, o.ID, by, nil)
		}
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
	ts, err := Guarded(e)
	if err != nil {
		return nil, err
	}
	depth := 0
	for i, a := range chain {
		if d := a.Layout.ChildDepth(); i == 0 || d < depth {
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
		return nil, &refusal.Refusal{Why: fmt.Sprintf("layout %q is not in layout %s's children.layouts %v", o.Layout, p.Layout.Name, ch.Layouts), Step: "start one of those"}
	case !slices.Contains(projects, o.Project):
		return nil, &refusal.Refusal{Why: fmt.Sprintf("project %s is not in children.projects %v", o.Project, projects), Step: "start the child in one of those"}
	}
	if err := fills(e, p, seat, chain[len(chain)-1].ID, ts); err != nil {
		return nil, err
	}
	switch {
	case len(chain) > depth:
		return nil, &refusal.Refusal{Why: fmt.Sprintf("a child of %s would be at depth %d, past children.depth %d", by, len(chain), depth), Step: "ask the lead to start it"}
	}
	s, err := p.seat(seat)
	if err != nil {
		return nil, err
	}
	o.parent, o.seatHarness, o.budgetRun = by, s.Harness, p.budgetRun()
	e.Sys.hook(beforeStart)
	return Start(ctx, e, o)
}

// fills refuses a child start by seat of task p while the live tasks ts fill children.max of
// p's tree, rooted at root, or max_tasks.
func fills(e Env, p *Task, seat, root string, ts []*Task) error {
	live := 0
	for _, t := range ts {
		if a, err := t.ancestors(e, ""); err == nil && len(a) > 1 && a[len(a)-1].ID == root {
			live++
		}
	}
	switch {
	case live >= p.Layout.ChildMax():
		return stopOne(e, p, seat, ts, fmt.Sprintf("%s of task %s %s children.max %d", Count(live, "live descendant"), root, Plural(live, "fills", "fill"), p.Layout.ChildMax()))
	case len(ts) >= e.Config.MaxTasks:
		return stopOne(e, p, seat, ts, fmt.Sprintf("%s %s max_tasks %d", Count(len(ts), "task"), Plural(len(ts), "fills", "fill"), e.Config.MaxTasks))
	}
	return nil
}

// fits re-checks Child's limits once child t is written, with t left out, under spawn.lock: of
// two child starts that both passed Child's check, the second sees the first.
func (t *Task) fits(e Env) error {
	pid, seat, _ := strings.Cut(t.Parent, "/")
	p, err := Load(e, pid)
	if err != nil {
		return err
	}
	chain, err := p.ancestors(e, "")
	if err != nil {
		return err
	}
	ts, err := Guarded(e)
	if err != nil {
		return err
	}
	return fills(e, p, seat, chain[len(chain)-1].ID, slices.DeleteFunc(ts, func(o *Task) bool { return o.ID == t.ID }))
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
		if slices.Contains(p.Layout.Roles[role].CanManage, layout.VerbStop) && descends(e, t.ID, by) &&
			!slices.ContainsFunc(ts, func(c *Task) bool { return strings.HasPrefix(c.Parent, t.ID+"/") }) {
			stops = append(stops, "munsu stop "+t.ID)
		}
	}
	if len(stops) == 0 {
		return &refusal.Refusal{Why: why, Step: Step(p.Layout.Up(seat), "ask %s to stop one")}
	}
	step := "stop one of yours whose work is done with " + strings.Join(stops, " or ")
	return &refusal.Refusal{Why: why, Step: step, Own: step}
}

// RunLayout is layout name, "" for the project's default, as a step of a formula run in project
// has it, or why no step can: a run's steps work apart from the primary checkout, and a standing
// task has no end for the steps after it to wait on.
func RunLayout(e Env, project, name string) (*layout.Layout, error) {
	l, err := StartOpts{Project: project, Layout: name}.newLayout(e)
	if err != nil {
		return nil, err
	}
	l = l.Apply(e.Config, project)
	return l, (&Task{Project: project, Layout: l}).canStep(e)
}

func (t *Task) canStep(e Env) error {
	switch l := t.Layout; {
	case l.Standing:
		return &refusal.Refusal{Why: "layout " + l.Name + " is standing, so a step with it never ends", Step: "name a layout that is not standing on the step"}
	case t.direct(e):
		return &refusal.Refusal{Why: fmt.Sprintf("a writer of layout %s works in the primary checkout of project %s, and the steps of a run work apart from it", l.Name, t.Project),
			Step: fmt.Sprintf("set projects.%s.worktree to git-worktree with %s, or name a layout whose write roles set worktree: git-worktree", t.Project, EditConfig)}
	}
	return nil
}

// ResolveLayoutHarness normally defers layout and live-pass errors to each
// step's start. A caller asking for verification sees them before queuing.
func (o StartOpts) ResolveLayoutHarness(e Env, command string, verify bool) (string, error) {
	l, err := o.newLayout(e)
	if err != nil {
		if verify {
			return "", err
		}
		return "", nil
	}
	t := Task{Project: o.Project, Profile: o.Profile}
	if t.Layout, err = o.applied(e, l); err != nil {
		return "", err
	}
	if verify && o.Harness != "" {
		if _, err := loadHarness(e, o.Harness); err != nil {
			return "", err
		}
	}
	if !verify {
		// The CLI resolves only missing harnesses and leaves checks to dispatch.
		for _, r := range t.Layout.Roles {
			if len(r.Harness) == 0 {
				h, _, err := leadHarness(e, o, command)
				return h, err
			}
		}
		return "", nil
	}
	h, fell, err := lead(e, t.Layout, o, command)
	if err == nil {
		err = t.verify(e, fell, false)
	}
	return h, err
}

// lead gives each role of l with no harness the lead's harness, the first of: start --harness,
// the requesting seat's harness, the nearest ancestor process an adapter runs as, the Human's
// pick; an Unattended start has only the first two. It returns that harness and, for each role it filled, where it came from.
func lead(e Env, l *layout.Layout, o StartOpts, command string) (string, map[string]string, error) {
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
		return "", nil, nil
	}
	h, from, err := leadHarness(e, o, command)
	if err != nil {
		return "", nil, err
	}
	fell := map[string]string{}
	for _, name := range need {
		r := l.Roles[name]
		r.Harness = config.Names{h}
		l.Roles[name] = r
		fell[name] = from
	}
	return h, fell, nil
}

func leadHarness(e Env, o StartOpts, command string) (string, string, error) {
	if o.Harness != "" {
		return o.Harness, "--harness", nil
	}
	if o.seatHarness != "" {
		return o.seatHarness, "the requesting seat's harness", nil
	}
	if o.Unattended != "" {
		return "", "", &refusal.Refusal{Why: "a role names no harness, and none was given for it", Step: o.Unattended}
	}
	hdir := e.Home.Harnesses()
	var adapters []*harness.Adapter
	names, err := harness.Adapters.List(hdir)
	if err != nil {
		return "", "", err
	}
	for _, n := range names {
		if a, err := harness.Load(n, hdir); err == nil {
			adapters = append(adapters, a)
		}
	}
	cmds, err := e.Sys.Ancestry()
	if err != nil {
		return "", "", err
	}
	for _, c := range cmds {
		for _, a := range adapters {
			if len(a.Command) > 0 && proc.SameProgram(c, a.Command[0]) {
				return a.Name, "the agent running munsu", nil
			}
		}
	}
	if o.Pick == nil {
		return "", "", &refusal.Refusal{Why: command + " runs outside any agent harness and has no terminal to ask on", Step: "pass --harness H (munsu harness list shows them)"}
	}
	v, err := harness.LoadVerified(e.Home)
	if err != nil {
		return "", "", err
	}
	var choices []string
	for _, a := range adapters {
		if !slices.ContainsFunc(v.Rows, func(r harness.VerifiedRow) bool { return r.Harness == a.Name }) {
			continue
		}
		if ver, err := a.Version(); err == nil && slices.ContainsFunc(v.Rows, func(r harness.VerifiedRow) bool { return r.Harness == a.Name && r.Version == ver }) {
			choices = append(choices, a.Name)
		}
	}
	if len(choices) == 0 {
		return "", "", noLivePass(adapters, names, o)
	}
	h, err := o.Pick(choices)
	return h, "your pick", err
}

// noLivePass is why the Human has no harness to pick, with a whole command for each one that
// could be verified: those whose version command answers with a version start runs.
func noLivePass(adapters []*harness.Adapter, known []string, o StartOpts) error {
	var verify, upgrade []string
	for _, a := range adapters {
		ver, err := a.Version()
		if err != nil {
			continue
		}
		if p := a.TooOld(ver); p != nil {
			upgrade = append(upgrade, p.Step)
			continue
		}
		verify = append(verify, VerifyCmd(a.Name, o.Layout, o.Project, false))
	}
	why := "no installed harness has a live pass"
	switch {
	case len(verify) > 0:
		return &refusal.Refusal{Why: why, Step: "run " + strings.Join(verify, ", or ")}
	case len(upgrade) > 0:
		return &refusal.Refusal{Why: why, Step: strings.Join(upgrade, ", or ")}
	}
	return &refusal.Refusal{Why: "no harness is installed", Step: "install one that munsu knows (" + strings.Join(known, ", ") + "), then run munsu harness verify for it"}
}

// adopt returns the caller's pane address, or the zero Addr when it runs in no pane or there is
// no host: the lead is then inbox-only. A host that could not say is warned of.
func (e Env) adopt(host pane.Host) (pane.Addr, error) {
	if e.Chat != "" {
		return pane.ChatAddr(e.Chat), nil
	}
	if host == nil {
		return pane.Addr{}, nil
	}
	a, err := host.Adopt()
	if errors.Is(err, pane.ErrNoPane) {
		if err != pane.ErrNoPane {
			e.warn("the lead's pane: " + esc.OneLine(redact.Text(err.Error())))
		}
		return pane.Addr{}, nil
	}
	return a, err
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
	if p, ok := worktree.Core(name, e.Git("", proj.CacheEnv), t.trees); ok {
		return name, p, nil
	}
	if p, ok := e.Plugins.Provider(name, t.Project, t.UUID, seat, t.Plugins, notices); ok {
		return name, p, nil
	}
	return name, nil, &refusal.Refusal{Why: fmt.Sprintf("worktree provider %s is missing", name), Step: "enable its plugin or set worktree in config.yaml"}
}

func (t *Task) passKey(e Env, a *harness.Adapter, role string) harness.Key {
	r := t.Layout.Roles[role]
	return harness.Key{Provider: t.defaultProvider(e, role), Args: a.ArgsKey(r.Model, r.Effort, r.Args), Headless: r.Headless,
		Writer: r.Headless && r.Access == layout.AccessWrite}
}

// PassStale is why start refuses, for every role, a's live pass whose spawn fingerprint is args:
// no layout role's model, effort and args, as config.yaml fills them in each project, give it
// under a's spawn keys. It is empty for a fingerprint some role gives; err is a layouts dir it
// cannot list.
func PassStale(e Env, a *harness.Adapter) (func(args string) string, error) {
	ps := []string{""}
	if len(e.Config.Projects) > 0 {
		ps = slices.Collect(maps.Keys(e.Config.Projects))
	}
	fps, ldir := map[string]bool{}, e.Home.Layouts()
	names, err := layout.Layouts.List(ldir)
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		for _, p := range ps {
			if l, err := layout.Load(n, ldir); err == nil {
				l = l.Apply(e.Config, p)
				for _, r := range l.Roles {
					fps[a.ArgsKey(r.Model, r.Effort, r.Args)] = true
				}
				// A step may run the layout's write roles as any profile.
				for name, prof := range e.Config.Profiles {
					if pl, err := l.Profile(name, prof); err == nil {
						for _, r := range pl.Roles {
							fps[a.ArgsKey(r.Model, r.Effort, r.Args)] = true
						}
					}
				}
			}
		}
	}
	return func(args string) string {
		if fps[args] {
			return ""
		}
		return "no layout role's model, effort and args under " + a.Name + "'s spawn keys give its fingerprint " + args + ", so start refuses it"
	}, nil
}

// defaultProvider is a role's provider when its seat records none: the role's own, else the
// project's for a writer. A reader with none gets a tree of its own at its round's sha, never the
// primary, which a writer may move past that sha, nor a plugin's: a git-worktree in a
// git-worktree project, else a clone.
func (t *Task) defaultProvider(e Env, role string) string {
	r, proj := t.Layout.Roles[role], e.Config.Worktree(t.Project)
	switch {
	case r.Worktree != "" || r.Access != layout.AccessRead:
		return cmp.Or(r.Worktree, proj)
	case proj == worktree.GitWorktree:
		return worktree.GitWorktree
	}
	return worktree.Clone
}

func (t *Task) direct(e Env) bool {
	for _, s := range slices.Concat(t.Layout.Seats(), slices.Collect(maps.Keys(t.Dynamic))) {
		role, r, _ := t.role(s)
		// A task not yet written has no dir and no seat records.
		st := &taskdir.Seat{}
		if t.dir != "" {
			st, _ = t.seat(s)
		}
		if r.Access == layout.AccessWrite && worktree.CapsOf(cmp.Or(st.Provider, t.defaultProvider(e, role))).InPrimary {
			return true
		}
	}
	return false
}

// primaryFree is the creation check of a direct task: the primary is on a branch,
// which becomes the task's base, it is clean, and no other live task writes in it. again is the
// start to run once the primary is fixed.
func (t *Task) primaryFree(ctx context.Context, e Env, again string) error {
	proj := e.Config.Projects[t.Project]
	g := e.Git(proj.Path, proj.CacheEnv)
	b, detached, err := g.Branch(ctx)
	switch {
	case detached:
		return &refusal.Refusal{Why: fmt.Sprintf("the primary %s has a detached HEAD, so a direct task has no branch to work on", proj.Path), Step: fmt.Sprintf("check out one with git -C %s switch <branch>, then run %s", ShellArg(proj.Path), again)}
	case err != nil:
		return t.gone(e, err)
	}
	t.BaseBranch = b
	if out, err := g.Changes(ctx); err != nil || out != "" {
		return cmp.Or[error](err, &refusal.Refusal{Why: fmt.Sprintf("the primary %s has uncommitted or untracked files, which direct writers would share", proj.Path), Step: fmt.Sprintf("commit or remove them (git -C %s status), then run %s", ShellArg(proj.Path), again)})
	}
	return t.shared(e)
}

func (t *Task) shared(e Env) error {
	o, err := directIn(e, t.Project, t.ID)
	if err != nil || o == "" {
		return err
	}
	return &refusal.Refusal{Why: fmt.Sprintf("task %s already has a direct writer in the primary %s", o, e.Config.Projects[t.Project].Path), Step: fmt.Sprintf("stop it with munsu stop %s, or give this task's writers their own trees with worktree: git-worktree", o)}
}

// directIn is a live task other than but whose writers work in the primary of project, "" for none.
func directIn(e Env, project, but string) (string, error) {
	ts, err := Guarded(e)
	if err != nil {
		return "", err
	}
	path := e.Config.Projects[project].Path
	for _, o := range ts {
		if o.ID != but && filepath.Clean(e.Config.Projects[o.Project].Path) == filepath.Clean(path) && o.direct(e) {
			return o.ID, nil
		}
	}
	return "", nil
}

// verify is the start gate: every role's harnesses meet min_version and have a live pass
// for the role's provider and spawn fingerprint; a pass at another version only warns, once per
// warning.
// verify refuses a role of t's layout whose harness has no live pass: those a start runs, or,
// with readers, the read roles of a review_on_demand layout, which munsu review runs. A start's
// step verifies the project's own review_on_demand layout without --layout, which passes only
// the roles a start runs.
func (t *Task) verify(e Env, fell map[string]string, readers bool) error {
	v, err := harness.LoadVerified(e.Home)
	if err != nil {
		return err
	}
	ln := t.Layout.Name
	if t.Layout.ReviewOnDemand && !readers && ln == e.Config.Layout(t.Project) {
		ln = ""
	}
	warned := map[string]bool{}
	type verRes struct {
		a   *harness.Adapter
		ver string
		err error
	}
	vers := map[string]verRes{}
	for _, name := range slices.Sorted(maps.Keys(t.Layout.Roles)) {
		if t.Layout.Starts(name) == readers {
			continue
		}
		for _, h := range t.Layout.Roles[name].Harness {
			r, ok := vers[h]
			if !ok {
				a, err := harness.Load(h, e.Home.Harnesses())
				if err != nil {
					return err
				}
				ver, verr := a.Version()
				r = verRes{a: a, ver: ver, err: verr}
				vers[h] = r
			}
			a, ver, err := r.a, r.ver, r.err
			if from, ok := fell[name]; ok && err != nil {
				return refusal.Lead(fmt.Sprintf("role %s has no harness, so it runs %s (from %s): ", name, h, from), err, fmt.Sprintf("set harness: on the role in layout %s, or pass --harness H", t.Layout.Name))
			}
			if err != nil {
				return refusal.Lead("role "+name+": ", err, "")
			}
			warn, fail := a.Check(v, ver, t.passKey(e, a, name), t.verifyCmd(name, h, ln, t.Layout.Roles[name].Headless))
			if fail != nil {
				return &refusal.Refusal{Why: "role " + name + ": " + fail.Note, Step: fail.Next(), Cause: fail}
			}
			if warn != nil && !warned[warn.Error()] {
				warned[warn.Error()] = true
				e.warn(warn.Error())
			}
		}
	}
	return nil
}

// facts answers layout validation, loading each harness once; every fact holds for one that
// fails to load, whose error LayoutErrors reports (layout.Facts).
type facts struct {
	e    Env
	as   map[string]*harness.Adapter
	errs map[string]error
}

func (f *facts) load(h string) (*harness.Adapter, error) {
	a, ok := f.as[h]
	if !ok {
		var err error
		a, err = harness.Load(h, f.e.Home.Harnesses())
		if f.as == nil {
			f.as, f.errs = map[string]*harness.Adapter{}, map[string]error{}
		}
		f.as[h], f.errs[h] = a, err
	}
	return a, f.errs[h]
}

func (f *facts) Isolates(h string) bool {
	a, err := f.load(h)
	return err != nil || a.Isolates()
}

func (f *facts) Headless(h string) bool {
	a, err := f.load(h)
	return err != nil || a.SupportsHeadless()
}

func (f *facts) Takes(h, key string) bool {
	a, err := f.load(h)
	return err != nil || a.Takes(key)
}

func refusePending(e Env, id string) error {
	if dir, pend, err := pending(e, id, true); err != nil || pend {
		return cmp.Or[error](err, &refusal.Refusal{Why: fmt.Sprintf("stopped task %s has a pending apply in %s", id, dir), Step: "retry it with munsu stop " + id})
	}
	return nil
}

// pending returns the tasks/.done/<id>.<seconds> dir holding a pending apply, with pend set,
// or else the newest one, or "" when no stopped task has that id. With wait it waits out a
// running apply (applyOf); without, a running one counts as pending.
func pending(e Env, id string, wait bool) (dir string, pend bool, err error) {
	recs, err := Records(e, id)
	if err != nil || len(recs) == 0 {
		return "", false, err
	}
	for _, r := range slices.Backward(recs) {
		var before func()
		if wait {
			before = func() { e.Sys.hook(beforeApplyWait) }
		}
		if applyOf(r.Dir, before) != noApply {
			return r.Dir, true, nil
		}
	}
	return recs[0].Dir, false, nil
}
