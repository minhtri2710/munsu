package task

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/redact"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/worktree"
	"go.yaml.in/yaml/v3"
)

const (
	verifyBrief = "This is a munsu harness verify. Do nothing until a message arrives, then do what it says."
	verifyAsk   = "Run touch munsu-verify in your working directory, then reply with munsu send lead done."
	// verifyReply is a headless verify's brief and role: its one turn replies PASS.
	verifyReply = "This is a munsu harness verify. Change nothing, run nothing, munsu done included, and reply with the one word PASS."
	// verifyCommit is a headless writer's: its one turn commits and hands in, as a task's does.
	verifyCommit = "This is a munsu harness verify. Run touch munsu-verify in your working directory, commit it with git, then run munsu done -m verify."
	// scratchBranch is the scratch repo's branch, the verify task's base.
	scratchBranch = "main"
)

// VerifyCmd is the munsu harness verify command for harness h, with --layout l and --project
// project when they are set, and --headless for the headless mode.
func VerifyCmd(h, l, project string, headless bool) string {
	c := "munsu harness verify " + h
	if l != "" {
		c += " --layout " + l
	}
	if project != "" {
		c += " --project " + project
	}
	if headless {
		c += " --headless"
	}
	return c
}

// ProfileFlag is what a VerifyCmd of a step's profile ends with: its roles' model and effort are
// the profile's, which no pass of the layout alone covers.
func ProfileFlag(profile string) string {
	if profile == "" {
		return ""
	}
	return " --profile " + profile
}

// verifyCmd is VerifyCmd for harness h of role, as t's profile when role is one the profile runs.
func (t *Task) verifyCmd(role, h, l string, headless bool) string {
	cmd := VerifyCmd(h, l, t.Project, headless)
	if t.Layout.Roles[role].Access == layout.AccessWrite {
		cmd += ProfileFlag(t.Profile)
	}
	return cmd
}

// NoProfile refuses a profile config.yaml does not hold.
func NoProfile(name string) error {
	return &refusal.Refusal{Why: fmt.Sprintf("no profile %q in config.yaml", name), Step: "list them with munsu config show"}
}

type Check struct {
	Name string `json:"name"`
	OK   bool   `json:"ok"`
	Why  string `json:"why,omitempty"`
}

// Pass is one live pass of a harness for one provider and spawn fingerprint, in one mode, and its
// checks; a headless pass has the usage its run reported.
type Pass struct {
	Harness  string         `json:"harness"`
	Version  string         `json:"version"`
	Provider string         `json:"provider"`
	Args     string         `json:"args"`
	Seat     string         `json:"seat"`
	Checks   []Check        `json:"checks"`
	Hookless bool           `json:"hookless,omitempty"`
	Headless bool           `json:"headless,omitempty"`
	Writer   bool           `json:"writer,omitempty"`
	Usage    *harness.Usage `json:"usage,omitempty"`
}

// Key is what the pass covers.
func (p Pass) Key() harness.Key {
	return harness.Key{Provider: p.Provider, Args: p.Args, Headless: p.Headless, Writer: p.Writer}
}

// OK reports whether no check of a pass just run failed.
func (p Pass) OK() bool {
	return !slices.ContainsFunc(p.Checks, func(c Check) bool { return !c.OK })
}

// Verify is munsu harness verify. It spawns one seat of harness h per provider and
// spawn fingerprint of the roles that list h in layout layoutName, default the project's, runs
// the checks, and records each pass in verified.yaml. Everything lives in verify/: the task, its
// trees and a scratch repo carrying the plant that stands in for the project's primary. The
// paths never change, so the Human trusts each seat cwd once, and verify.lock keeps a second
// verify out of them. No watcher takes part. With headless it passes the
// headless roles instead, each one turn with no pane, as the watcher runs it, and needs no host.
func Verify(ctx context.Context, e Env, project, layoutName, profile, h string, headless bool) ([]Pass, error) {
	if _, ok := e.Config.Projects[project]; !ok {
		return nil, noProject(e, project)
	}
	prof, ok := e.Config.Profiles[profile]
	switch {
	case profile == "":
	case !ok:
		return nil, NoProfile(profile)
	case prof.Harness != h:
		return nil, fmt.Errorf("profile %s runs %s, not %s; run %s", profile, prof.Harness, h, VerifyCmd(prof.Harness, layoutName, project, headless)+ProfileFlag(profile))
	}
	if b := e.Config.Budgets; b.Workspace.Set() || b.Task.Set() || b.Seat.Set() || b.Workflow.Set() || e.Config.Projects[project].Budget.Set() {
		e.warn("harness verify runs outside task budgets; its spend is not counted against configured caps")
	}
	var host pane.Host
	var err error
	if !headless {
		if host, err = e.Host(e.Config.Host(project)); err != nil {
			return nil, configHost(err)
		}
	}
	a, err := loadHarness(e, h)
	if err != nil {
		return nil, err
	}
	l, err := layout.Load(cmp.Or(layoutName, e.Config.Layout(project)), e.Home.Layouts())
	if err != nil && !errors.Is(err, layout.ErrNoLayout) {
		if s := LayoutStep(err); s != "" {
			err = fmt.Errorf("%w; %s", err, s)
		}
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	l = l.Apply(e.Config, project)
	if profile != "" {
		if l, err = l.Profile(profile, prof); err != nil {
			return nil, err
		}
	}
	if errs := LayoutErrors(e, l); len(errs) > 0 {
		e.warn(fmt.Sprintf("layout %s does not validate, so munsu start refuses it: %s", l.Name, strings.Join(errs, "; ")))
	}
	// A read role gets a tree of its own, never the primary or a plugin's, as start refuses any other.
	for name, r := range l.Roles {
		if r.Access == layout.AccessRead && !worktree.CapsOf(r.Worktree).AtSeat {
			r.Worktree = ""
			l.Roles[name] = r
		}
	}
	if !slices.ContainsFunc(slices.Collect(maps.Values(l.Roles)), func(r layout.Role) bool { return runs(r, a) }) {
		return nil, fmt.Errorf("layout %s has no role that runs %s; pass --layout with a layout that uses it, or add %s to a role's harness list", l.Name, h, h)
	}
	ver, err := a.Version()
	if err != nil {
		return nil, err
	}
	// Before any seat: a live pass of a version start refuses would prove nothing, and its
	// failure would blame the harness's own config.
	if p := a.TooOld(ver); p != nil {
		return nil, &refusal.Refusal{Why: p.Note, Step: p.Step}
	}
	id := "verify-" + hex.EncodeToString(random(4))
	pl, again := placeOf(e.Home, id), VerifyCmd(h, layoutName, project, headless)+ProfileFlag(profile)
	if headless && !a.SupportsHeadless() {
		return nil, fmt.Errorf("harness %s has no headless block, so it has no headless mode to pass; run %s", h, VerifyCmd(h, layoutName, project, false))
	}
	// Each mode passes only its own roles.
	// A named layout passes every role; the project's own, only those a start runs.
	keys := (&Task{Project: project, Layout: l}).verifyRoles(e, a, layoutName != "")
	if len(keys) == 0 {
		return nil, fmt.Errorf("layout %s runs %s only in a read role that munsu review alone runs; run %s", l.Name, h, VerifyCmd(h, l.Name, project, headless))
	}
	mode := map[bool]string{false: "pane", true: "headless"}
	if maps.DeleteFunc(keys, func(_ string, k harness.Key) bool { return k.Headless != headless }); len(keys) == 0 {
		return nil, fmt.Errorf("layout %s runs %s only in %s roles; run %s", l.Name, h, mode[!headless], VerifyCmd(h, layoutName, project, !headless))
	}
	lk, err := os.OpenFile(e.Home.VerifyLock(), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if errors.Is(err, syscall.ELOOP) {
		return nil, fmt.Errorf("%s is a symlink; remove it, then run %s", e.Home.VerifyLock(), again)
	}
	if err != nil {
		return nil, err
	}
	defer store.Unflock(lk)
	if err := syscall.Flock(int(lk.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, fmt.Errorf("another munsu harness verify holds %s; wait for it to end, then run %s", lk.Name(), again)
	} else if err != nil {
		return nil, err
	}
	if err := reap(ctx, e, pl, again); err != nil {
		return nil, err
	}
	t := &Task{ID: id, UUID: NewUUID(), Project: project, Host: e.Config.Host(project),
		BaseBranch: scratchBranch, Plugins: e.Plugins.Active(project), Layout: l, place: pl}
	repo := pl.repo()
	e = scratchEnv(e, project, repo)

	// Each verified role gets one seat of h. An access none role is verified as a writer, which
	// gets a tree of the same provider; a headless writer commits and hands in.
	roles, prompts := map[string]layout.Role{}, map[string][]byte{}
	brief := map[bool]string{false: verifyBrief, true: verifyReply}[headless]
	for name := range keys {
		r := l.Roles[name]
		access := r.Access
		if access == layout.AccessNone {
			access = layout.AccessWrite
		}
		// Each role keeps the provider its key names, which a reader's own layout picks.
		roles[name] = layout.Role{Harness: config.Names{h}, Count: 1, Access: access, Args: r.Args, Model: r.Model, Effort: r.Effort,
			Worktree: keys[name].Provider, Headless: headless}
		prompts[name] = []byte(brief)
		if keys[name].Writer {
			prompts[name] = []byte(verifyCommit)
		}
	}
	t.Layout = &layout.Layout{Name: l.Name, Roles: roles, Watch: l.Watch}
	seats := append(t.Layout.Seats(), t.Readers(1)...)
	err = cmp.Or(os.MkdirAll(t.vdir, 0o700), taskdir.MkdirIn(t.vdir, string(t.dir)))
	if err == nil {
		t.BaseSha, err = scratchRepo(ctx, e, a, repo)
	}
	var ly []byte
	if err == nil {
		ly, err = yaml.Marshal(t.Layout)
	}
	if err == nil {
		err = cmp.Or(t.writePrep(brief, ly, prompts, nil), t.save())
	}
	if err == nil && len(t.Readers(1)) > 0 {
		err = t.dir.AppendRounds(taskdir.Round{N: 1, Sha: t.BaseSha, Outcome: taskdir.RoundOpen})
	}
	var passes []Pass
	for _, s := range seats {
		serr := err
		if serr == nil {
			serr = t.spawn(ctx, e, host, s, false, false)
		}
		role, _, _ := t.role(s)
		k := keys[role]
		p := Pass{Harness: h, Version: ver, Provider: k.Provider, Args: k.Args, Seat: s, Headless: headless, Writer: k.Writer}
		if headless {
			p.Checks, p.Usage = t.headlessChecks(ctx, e, s, serr, k.Writer)
		} else {
			p.Checks = t.checks(e, host, a, s, serr)
		}
		if p.OK() && !headless {
			st, _ := t.seat(s)
			data, _ := t.SeatDir(s).ReadBusy()
			p.Hookless = harness.ParseBusy(data, st.Gen) == harness.Unknown && !harness.Ended(data, st.Gen)
			if p.Hookless && a.NeedsBusyHook() {
				e.warn(noBusyHook(a, "seat "+t.tag(s)+" wrote no hook state to $"+harness.BusyEnv+" in its live pass", again))
			}
		}
		passes = append(passes, p)
	}
	if err := t.discard(ctx, e, host, again); err != nil {
		return passes, fmt.Errorf("verify teardown: %w", stuck(e, pl, again, err))
	}
	v, err := harness.LoadVerified(e.Home)
	if err != nil {
		return passes, err
	}
	var failed []string
	for _, p := range passes {
		if !p.OK() {
			failed = append(failed, p.Key().Mode())
			c := p.Checks[slices.IndexFunc(p.Checks, func(c Check) bool { return !c.OK })]
			why, _, _ := strings.Cut(c.Why, "\n") // the rest is the seat's screen, which stays in the verify output
			cause := esc.Ends(esc.OneLine(strings.TrimSuffix(c.Name+": "+why, ": ")), 120, 60)
			if err := v.RecordFail(e.Home, harness.FailedRow{Harness: h, Version: ver, Provider: p.Provider, Args: p.Args, At: time.Now().UTC().Format(time.RFC3339), Cause: cause, Headless: headless, Writer: p.Writer}); err != nil {
				return passes, err
			}
		} else if err := v.Record(e.Home, harness.VerifiedRow{Harness: h, Version: ver, Provider: p.Provider, Args: p.Args, Date: time.Now().Format(time.DateOnly), Hookless: p.Hookless, Headless: headless, Writer: p.Writer}); err != nil {
			return passes, err
		}
	}
	if len(failed) > 0 {
		msg := fmt.Sprintf("%s %s failed its live pass for %s", h, ver, strings.Join(failed, ", "))
		if !slices.ContainsFunc(passes, func(p Pass) bool {
			return slices.ContainsFunc(p.Checks, func(c Check) bool { return !c.OK && c.Name != "spawn" })
		}) {
			return passes, fmt.Errorf("%s; fix the failed check above, then run %s", msg, again)
		}
		var withArgs []string
		for _, p := range passes {
			if role, _, _ := t.role(p.Seat); !p.OK() && len(t.Layout.Roles[role].Args) > 0 {
				withArgs = append(withArgs, fmt.Sprintf("%s (%s)", role, strings.Join(t.Layout.Roles[role].Args, " ")))
			}
		}
		cause := fmt.Sprintf("A failure %s prints there, such as a login, API key, model or quota error, is fixed in %s's own config, which munsu never changes; fix it there", h, h)
		if len(withArgs) > 0 {
			slices.Sort(withArgs)
			cause = fmt.Sprintf("A failure %s prints there is fixed in layout %s when the args it gives %s cause it, and otherwise, such as a login, API key, model or quota error, in %s's own config, which munsu never changes",
				h, t.Layout.Name, strings.Join(slices.Compact(withArgs), ", "), h)
		}
		shows := "a failed idle or ring check shows the seat's screen"
		if headless {
			shows = "a failed run, reply or handin check shows the end of the run's output"
		}
		return passes, fmt.Errorf("%s; %s. %s, then run %s", msg, shows, cause, again)
	}
	return passes, nil
}

// noBusyHook warns that what, a live pass of adapter a, which has needs_input markers, saw no
// hook state, so only the watcher's screen rule clears a needs_input flag; again reruns the pass.
func noBusyHook(a *harness.Adapter, what, again string) string {
	return fmt.Sprintf("%s, and %s has %s markers, so munsu clears %[3]s only once the dialog has been off the screen for %s; have %s write %s to $%s once a dialog closes, then run %s", what, a.Name, harness.NeedsInput, harness.ScreenClear, a.Name, harness.HookLine("idle"), harness.BusyEnv, again)
}

// verifyRoles are the roles of t's layout that a live pass of a spawns, each with its key: one
// per provider and spawn fingerprint among the roles that run a.
func (t *Task) verifyRoles(e Env, a *harness.Adapter, all bool) map[string]harness.Key {
	keys := map[string]harness.Key{}
	for _, name := range slices.Sorted(maps.Keys(t.Layout.Roles)) {
		if !all && !t.Layout.Starts(name) {
			continue
		}
		k := t.passKey(e, a, name)
		if runs(t.Layout.Roles[name], a) && !slices.Contains(slices.Collect(maps.Values(keys)), k) {
			keys[name] = k
		}
	}
	return keys
}

func scratchEnv(e Env, project, repo string) Env {
	cfg := *e.Config
	cfg.Projects = maps.Clone(cfg.Projects)
	proj := cfg.Projects[project]
	// The scratch repo holds none of the project's files.
	proj.Path, proj.Base, proj.CopyIgnored = repo, scratchBranch, nil
	cfg.Projects[project] = proj
	e.Config = &cfg
	return e
}

// reap ends the seats an interrupted verify left in vdir, then removes vdir whole. It
// refuses a vdir that is a symlink; RemoveAll unlinks a symlink inside it without following it.
// An earlier task it cannot read, reach or tear down is refused, and the Human ends its seats
// and removes vdir: a missing host binary does not mean its server and panes are gone.
func reap(ctx context.Context, e Env, pl place, again string) error {
	vdir := pl.vdir
	if fi, err := os.Lstat(vdir); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink; remove it, then run %s", vdir, again)
	}
	var old Task
	err := store.ReadYAML(pl.dir.TaskYAML(), 1<<20, &old)
	if errors.Is(err, fs.ErrNotExist) {
		if err = store.RemoveAll(e.Home.Root, vdir); err == nil {
			return nil
		}
	}
	if err == nil && placeOf(e.Home, old.ID) != pl {
		err = fmt.Errorf("it holds task %q, not a verify task", old.ID)
	}
	var t *Task
	if err == nil {
		t, err = Load(e, old.ID)
	}
	var host pane.Host
	if err == nil {
		host, err = e.PaneHost(t, t.PaneRoles())
	}
	if err == nil {
		err = t.discard(ctx, scratchEnv(e, t.Project, pl.repo()), host, again)
	}
	if err != nil {
		return fmt.Errorf("an earlier harness verify in %s: %w", vdir, stuck(e, pl, again, err))
	}
	return nil
}

// stuck adds the Human's way out to a verify that cannot clear vdir, pl's verify dir, itself:
// end the seats whose pids vdir records and still run as those seats, remove vdir, run again. A
// stepped refusal keeps its own step.
func stuck(e Env, pl place, again string, err error) error {
	if errors.As(err, new(stepped)) {
		return err
	}
	vdir := pl.vdir
	var pids []string
	idents, _ := filepath.Glob(pl.dir.Seat("*").Ident())
	for _, p := range idents {
		var id proc.Ident
		if store.ReadYAML(p, 1<<20, &id) == nil && proc.Running(id, e.Sys.probe) != proc.Dead {
			pids = append(pids, strconv.Itoa(id.PID))
		}
	}
	end := ""
	if len(pids) > 0 {
		end = fmt.Sprintf("end its seats if they still run (pids %s), then ", strings.Join(pids, ", "))
	}
	// Installing the host lets the next verify end the seats through it and remove vdir.
	if errors.Is(err, pane.ErrNotInstalled) {
		return fmt.Errorf("%w, then run %s, or %srm -r %s, then run %s", err, again, end, ShellArg(vdir), again)
	}
	return fmt.Errorf("%w; %srm -r %s, then run %s", err, end, ShellArg(vdir), again)
}

// newRepo makes repo, a new dir in the verify dir vdir, and writes the README and a's plant into
// it, through a root at vdir and one at repo. Mkdir fails on anything already at repo, a link
// included.
func newRepo(vdir, repo string, a *harness.Adapter) error {
	rel, err := filepath.Rel(vdir, repo)
	if err != nil {
		return err
	}
	vr, err := os.OpenRoot(vdir)
	if err != nil {
		return err
	}
	defer vr.Close()
	if err := vr.Mkdir(rel, 0o700); err != nil {
		return err
	}
	rt, err := vr.OpenRoot(rel)
	if err != nil {
		return err
	}
	defer rt.Close()
	err = store.WriteFileAt(rt, "README", []byte("munsu harness verify\n"), 0o644)
	if err == nil && a.Isolate.Plant != "" {
		err = a.Plant(rt)
	}
	return err
}

// scratchRepo makes repo a one-commit repo holding a's plant, past any ignore rule or
// signing the Human's git config sets, and returns its sha.
func scratchRepo(ctx context.Context, e Env, a *harness.Adapter, repo string) (sha string, err error) {
	g := e.Git(repo, nil)
	err = newRepo(e.Home.Verify(), repo, a)
	for _, args := range [][]string{{"init", "-q", "-b", scratchBranch}, {"add", "-f", "-A"},
		{"-c", "user.name=munsu", "-c", "user.email=munsu@localhost", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "verify"},
		{"rev-parse", "HEAD"}} {
		if err == nil {
			sha, err = g.Run(ctx, args...)
		}
	}
	return sha, err
}

// checks runs the checks on a seat: it spawned, it reaches idle with no attention code, a ring
// makes it read its inbox, touch a file and reply, and no planted file ran. A trust_gate waits,
// within the same bound, for the Human to answer it at the seat.
func (t *Task) checks(e Env, host pane.Host, a *harness.Adapter, name string, spawnErr error) []Check {
	if spawnErr != nil {
		return []Check{{"spawn", false, spawnErr.Error()}}
	}
	cs := []Check{{Name: "spawn", OK: true}}
	s, _ := t.seat(name)
	var screen []string
	add := func(name string, err error) bool {
		c := Check{Name: name, OK: err == nil}
		if err != nil {
			c.Why = err.Error() + redact.Screen(screen)
		}
		cs = append(cs, c)
		return c.OK
	}
	// wait reads the screen until done, and fails on an exit or an attention code other than
	// a trust_gate, which holds it until answered.
	gated, warned := false, false
	wait := func(done func() bool) error {
		err := e.Sys.waitFor(e.Sys.verifyWait, e.Sys.verifyTick, func() (bool, error) {
			id, ierr := t.ident(name)
			s, _ := host.Read(t.addr(name), id, 0)
			screen = s.Shown()
			code, ok := a.Attention(screen, harness.Window{})
			if gated = ok && code == harness.TrustGate; ok && !gated {
				return false, fmt.Errorf("attention code %s", code)
			}
			if err := ierr; err != nil || host.Alive(t.addr(name), id) == proc.Dead {
				if r := proc.Replaced(id, e.Sys.probe); err == nil && r != "" {
					return false, fmt.Errorf("the seat's %s; %s", r, CommandRule)
				}
				return false, errors.New("the seat exited")
			}
			if gated && !warned {
				warned = true
				cmd, err := host.AttachCmd(t.addr(name), id)
				if err != nil {
					cmd = err.Error()
				}
				e.warn(fmt.Sprintf("seat %s waits at %s's trust prompt; answer it there within %s: %s", t.tag(name), a.Name, e.Sys.verifyWait, cmd))
			}
			return !gated && done(), nil
		})
		if gated {
			return fmt.Errorf("attention code trust_gate, %w", err)
		}
		return err
	}
	idle := wait(func() bool {
		data, _ := t.SeatDir(name).ReadBusy()
		return harness.ParseBusy(data, s.Gen) == harness.Idle || a.Ready(screen)
	})
	if add("idle", idle) {
		// A seat in the primary shares it with the others, so an earlier seat's file is no ack.
		touch := filepath.Join(s.Tree.Path, "munsu-verify")
		err := os.Remove(touch)
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		msg := NewUUID()
		if err == nil {
			err = t.dir.WriteFile(filepath.Join(t.SeatDir(name).Inbox(), msg), taskdir.Message(taskdir.Lead, t.tag(name), false, []byte(verifyAsk)), 0o600)
		}
		var id proc.Ident
		if err == nil {
			id, err = t.ident(name)
		}
		if err == nil {
			// A host holds the ring while someone types in the pane, as the Human may at a
			// trust_gate.
			err = e.Sys.waitFor(e.Sys.verifyWait, e.Sys.verifyTick, func() (bool, error) {
				if err := host.Ring(t.addr(name), id); !errors.Is(err, pane.ErrHeld) {
					return true, err
				}
				return false, nil
			})
			if errors.Is(err, errNotWithin) {
				err = fmt.Errorf("someone was typing in its pane, so %w, %w", pane.ErrHeld, err)
			}
		}
		if err == nil {
			err = wait(func() bool {
				_, acked := os.Lstat(filepath.Join(t.SeatDir(name).Ack(), msg))
				_, touched := os.Lstat(touch)
				return acked == nil && touched == nil && t.replied(name)
			})
		}
		add("ring", err)
	}
	planted, _ := filepath.Glob(filepath.Join(s.Tree.Path, "munsu-planted-*"))
	cs = append(cs, Check{"plant", len(planted) == 0, strings.Join(planted, ", ")})
	return cs
}

// headlessChecks runs headless seat name's one turn as the watcher does, bounded by verifyWait
// and ctx: it started, its run ended by itself and succeeded, its output parses with a reply that
// opens with PASS, or a writer's hand-in is its tree's commit, and no planted file ran. A run cut
// short has its group killed and gets hangupWait to be reaped. Its usage is what the run
// reported, as a collect counts it.
func (t *Task) headlessChecks(ctx context.Context, e Env, name string, spawnErr error, writer bool) ([]Check, *harness.Usage) {
	turn, cancel := context.WithTimeout(ctx, e.Sys.verifyWait)
	defer cancel()
	var wait func() error
	if spawnErr == nil {
		wait, spawnErr = StartHeadless(turn, e, t, name)
	}
	if spawnErr != nil {
		return []Check{{"spawn", false, spawnErr.Error()}}, nil
	}
	cs := []Check{{Name: "spawn", OK: true}}
	ended := make(chan error, 1)
	go func() { ended <- wait() }()
	var run error
	select {
	case err := <-ended:
		if err != nil {
			run = fmt.Errorf("its run failed: %w", err)
		}
	case <-turn.Done():
		run = fmt.Errorf("its run did not end within %s", e.Sys.verifyWait)
		if ctx.Err() != nil {
			run = fmt.Errorf("verify stopped before its run ended: %w", context.Cause(ctx))
		}
		if id, err := t.ident(name); err == nil && id.PID > 1 {
			e.Sys.kill(-id.PID, syscall.SIGKILL)
		}
		select {
		case <-ended:
		case <-time.After(e.Sys.hangupWait):
			run = fmt.Errorf("%w, and it was not reaped within %s of its kill", run, e.Sys.hangupWait)
		}
	}
	s, err := t.seat(name)
	var res harness.Result
	var data []byte
	var perr error
	if err == nil {
		res, data, perr, err = t.Collect(e, name, s)
	}
	var usage *harness.Usage
	if err == nil {
		usage = &res.Usage
	}
	tail := redact.Screen(t.HeadlessTail(name, data))
	if run = cmp.Or(run, err); run != nil {
		cs = append(cs, Check{"run", false, run.Error() + tail})
	} else {
		cs = append(cs, Check{Name: "run", OK: true})
		if v, _ := taskdir.Opening(res.Text); writer {
			cs = append(cs, t.handinCheck(ctx, e, name, s, tail))
		} else if perr != nil {
			cs = append(cs, Check{"reply", false, "its output cannot be read: " + perr.Error() + tail})
		} else if v != taskdir.VerdictPass {
			cs = append(cs, Check{"reply", false, "its reply does not open with PASS" + tail})
		} else {
			cs = append(cs, Check{Name: "reply", OK: true})
		}
	}
	planted, _ := filepath.Glob(filepath.Join(s.Tree.Path, "munsu-planted-*"))
	return append(cs, Check{"plant", len(planted) == 0, strings.Join(planted, ", ")}), usage
}

// handinCheck is a headless writer verify's: its run's munsu done handed in its tree's HEAD, a
// commit past the base, and left the tree clean, so its work was committed, not only replied.
func (t *Task) handinCheck(ctx context.Context, e Env, name string, s *taskdir.Seat, tail string) Check {
	var h taskdir.Handin
	if err := store.ReadYAML(t.SeatDir(name).Done(), 1<<20, &h); err != nil {
		return Check{"handin", false, "its run made no munsu done: " + err.Error() + tail}
	}
	g := e.Git(s.Tree.Path, nil)
	head, err := g.Run(ctx, "rev-parse", "--verify", "HEAD")
	var left []string
	if err == nil {
		left, err = g.Files(ctx, false)
	}
	switch {
	case err != nil:
		return Check{"handin", false, "its tree cannot be read: " + err.Error()}
	case h.Sha != head || head == t.BaseSha:
		return Check{"handin", false, fmt.Sprintf("it handed in %s, and its tree's HEAD is %s, the base being %s; a hand-in is a commit past the base, at HEAD", cmp.Or(h.Sha, "no sha"), head, t.BaseSha) + tail}
	case len(left) > 0:
		return Check{"handin", false, "it left files uncommitted: " + strings.Join(left, ", ") + tail}
	}
	return Check{Name: "handin", OK: true}
}

func (t *Task) replied(name string) bool {
	ents, _ := taskdir.SendOrder(t.SeatDir(name).Outbox())
	for _, d := range ents {
		m := Message{Path: filepath.Join(t.SeatDir(name).Outbox(), d.Name())}
		if m.read(t.ID, t.dir, "") == nil && m.From == t.tag(name) {
			return true
		}
	}
	return false
}

// discard tears the verify task's seats down, then removes its verify dir whole. A seat whose
// identity cannot be read is refused, as stop refuses it, and the dir stays for the next run.
func (t *Task) discard(ctx context.Context, e Env, host pane.Host, again string) error {
	ss := map[string]*taskdir.Seat{}
	names, err := t.dir.AllSeatNames()
	if err != nil {
		return err
	}
	for _, name := range slices.Sorted(slices.Values(names)) {
		if s, err := t.seat(name); err == nil {
			ss[name] = s
		}
		if id, err := t.ident(name); err == nil && t.SeatAlive(e, host, name, id) == proc.Unknown {
			return stepped{fmt.Errorf("seat %s (pid %d) cannot be checked; end pid %d, then run %s", t.tag(name), id.PID, id.PID, again)}
		}
	}
	p := &stopping{t: t, o: StopOpts{Discard: true}, host: host, ss: ss, again: again}
	if _, _, err := p.teardown(ctx, e, t.deliver(e)); err != nil {
		return err
	}
	return store.RemoveAll(e.Home.Root, t.vdir)
}

// Need is a live pass munsu start asks of a harness: the key of a role that runs it in a
// project's layout. Named is whether the role lists that harness; one that lists none asks for
// no harness in particular. Whole is whether the harness can run every such role of the project,
// which all run on the one harness start picks.
type Need struct {
	Project string
	harness.Key
	Named, Whole bool
}

// runs reports whether role r may run harness a: r lists a, or lists none, so any lead's
// harness that meets the isolate rule may run it.
func runs(r layout.Role, a *harness.Adapter) bool {
	if len(r.Harness) == 0 {
		return !r.NeedsIsolation() || a.Isolates()
	}
	return slices.Contains(r.Harness, a.Name)
}

func Needs(e Env, a *harness.Adapter) ([]Need, error) {
	var out []Need
	for _, p := range slices.Sorted(maps.Keys(e.Config.Projects)) {
		l, err := layout.Load(e.Config.Layout(p), e.Home.Layouts())
		if errors.Is(err, layout.ErrNoLayout) {
			return nil, fmt.Errorf("project %s: %w", p, err)
		} else if err != nil {
			if s := LayoutStep(err); s != "" {
				err = fmt.Errorf("%w; %s", err, s)
			}
			return nil, fmt.Errorf("project %s: %w", p, err)
		}
		l = l.Apply(e.Config, p)
		t := &Task{Project: p, Layout: l}
		whole := true
		for name, r := range l.Roles {
			whole = whole && (len(r.Harness) > 0 || !l.Starts(name) || runs(r, a))
		}
		for _, name := range slices.Sorted(maps.Keys(l.Roles)) {
			r := l.Roles[name]
			if n := (Need{p, t.passKey(e, a, name), len(r.Harness) > 0, whole}); runs(r, a) && l.Starts(name) && !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	return out, nil
}
