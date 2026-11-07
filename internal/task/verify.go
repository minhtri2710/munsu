package task

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"go.yaml.in/yaml/v3"
)

const (
	verifyBrief = "This is a munsu harness verify. Do nothing until a message arrives, then do what it says."
	verifyAsk   = "Run touch munsu-verify in your working directory, then reply with munsu send lead done."
)

type Check struct {
	Name string `json:"name"`
	OK   bool   `json:"ok"`
	Why  string `json:"why,omitempty"`
}

// Pass is one live pass of a harness for one provider and spawn fingerprint, and its checks.
type Pass struct {
	Harness  string  `json:"harness"`
	Version  string  `json:"version"`
	Provider string  `json:"provider"`
	Args     string  `json:"args"`
	Seat     string  `json:"seat"`
	Checks   []Check `json:"checks"`
	Hookless bool    `json:"hookless,omitempty"`
}

func (p Pass) OK() bool {
	return len(p.Checks) == 4 && !slices.ContainsFunc(p.Checks, func(c Check) bool { return !c.OK })
}

// Verify is munsu harness verify. It spawns one seat of harness h per provider and
// spawn fingerprint of the roles that list h in layout layoutName, default the project's, runs
// the four checks, and records each pass in verified.yaml. Everything lives in verify/: the task, its
// trees and a scratch repo carrying the plant that stands in for the project's primary. The
// paths never change, so the Human trusts each seat cwd once, and verify.lock keeps a second
// verify out of them. No watcher takes part.
func Verify(ctx context.Context, e Env, project, layoutName, h string) ([]Pass, error) {
	proj, ok := e.Config.Projects[project]
	if !ok {
		return nil, noProject(e, project)
	}
	host, err := e.Host(cmp.Or(proj.Host, e.Config.Defaults.Host))
	if err != nil {
		return nil, configHost(err)
	}
	a, err := loadHarness(e, h)
	if err != nil {
		return nil, err
	}
	l, err := layout.Load(cmp.Or(layoutName, e.Config.Layout(project)), e.Home.Layouts())
	if err != nil && !errors.Is(err, layout.ErrNoLayout) {
		return nil, fmt.Errorf("%w; %s", err, fixCheck)
	}
	if err != nil {
		return nil, err
	}
	l = l.Apply(e.Config, project)
	if !slices.ContainsFunc(slices.Collect(maps.Values(l.Roles)), func(r layout.Role) bool { return runs(e, r, h) }) {
		return nil, fmt.Errorf("layout %s has no role that runs %s; pass --layout with a layout that uses it, or add %s to a role's harness list", l.Name, h, h)
	}
	ver, err := a.Version()
	if err != nil {
		return nil, err
	}
	vdir, again := e.Home.Verify(), "munsu harness verify "+h+map[bool]string{true: " --layout " + layoutName}[layoutName != ""]+" --project "+project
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
	if err := reap(ctx, e, vdir, again); err != nil {
		return nil, err
	}
	b := make([]byte, 4)
	rand.Read(b)
	t := &Task{ID: "verify-" + hex.EncodeToString(b), UUID: NewUUID(), Project: project, Host: cmp.Or(proj.Host, e.Config.Defaults.Host),
		BaseBranch: "main", Plugins: e.Plugins.Active(project), Layout: l}
	t.dir = taskdir.Dir(filepath.Join(vdir, "task"))
	repo := filepath.Join(vdir, "repo")
	e = scratchEnv(e, project, repo)

	// Each verified role gets one seat of h. An access none role is verified as a writer, which
	// gets a tree of the same provider.
	roles, keys := map[string]layout.Role{}, t.verifyRoles(e, a)
	for name := range keys {
		r := l.Roles[name]
		access := r.Access
		if access == "none" {
			access = "write"
		}
		roles[name] = layout.Role{Harness: config.Names{h}, Count: 1, Access: access, Args: r.Args, Model: r.Model, Effort: r.Effort,
			Worktree: r.Worktree}
	}
	t.Layout = &layout.Layout{Name: l.Name, Roles: roles, Watch: l.Watch}
	prompts := map[string][]byte{}
	for name := range roles {
		prompts[name] = []byte(verifyBrief)
	}
	seats := append(t.Layout.Seats(), t.Readers(1)...)
	err = os.MkdirAll(string(t.dir), 0o700)
	if err == nil {
		t.BaseSha, err = scratchRepo(e, a, repo)
	}
	var ly []byte
	if err == nil {
		ly, err = yaml.Marshal(t.Layout)
	}
	if err == nil {
		err = t.write(verifyBrief, ly, prompts)
	}
	if err == nil && len(t.Readers(1)) > 0 {
		err = t.dir.AppendRounds(taskdir.Round{N: 1, Sha: t.BaseSha, Outcome: taskdir.RoundOpen})
	}
	var passes []Pass
	for _, s := range seats {
		serr := err
		if serr == nil {
			serr = t.spawn(ctx, e, host, s, false)
		}
		role, _, _ := t.role(s)
		k := keys[role]
		p := Pass{Harness: h, Version: ver, Provider: k.Provider, Args: k.Args, Seat: s, Checks: t.checks(e, host, a, s, serr)}
		if p.OK() {
			st, _ := t.seat(s)
			data, _ := store.ReadNoFollow(t.SeatDir(s).Busy(), 256)
			p.Hookless = harness.ParseBusy(data, st.Gen) == harness.Unknown && !harness.Ended(data, st.Gen)
			if p.Hookless && len(a.Markers["needs_input"]) > 0 {
				e.warn(noBusyHook(a, "seat "+t.tag(s)+" wrote no hook state to $"+harness.BusyEnv+" in its live pass", again))
			}
		}
		passes = append(passes, p)
	}
	if err := t.discard(ctx, e, host, vdir, again); err != nil {
		return passes, fmt.Errorf("verify teardown: %w", stuck(e, vdir, again, err))
	}
	v, err := harness.LoadVerified(e.Home)
	if err != nil {
		return passes, err
	}
	var failed []string
	for _, p := range passes {
		if !p.OK() {
			failed = append(failed, p.Provider)
		} else if err := v.Record(e.Home, harness.VerifiedRow{Harness: h, Version: ver, Provider: p.Provider, Args: p.Args, Date: time.Now().Format(time.DateOnly), Hookless: p.Hookless}); err != nil {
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
		return passes, fmt.Errorf("%s; a failed idle or ring check shows the seat's screen. "+
			"A failure %s prints there, such as a login, API key, model or quota error, is fixed in %s's own config, which munsu never changes; fix it there, then run %s",
			msg, h, h, again)
	}
	return passes, nil
}

// noBusyHook warns that what, a live pass of adapter a, which has needs_input markers, saw no
// hook state, so only the watcher's screen rule clears a needs_input flag; again reruns the pass.
func noBusyHook(a *harness.Adapter, what, again string) string {
	return fmt.Sprintf("%s, and %s has needs_input markers, so munsu clears needs_input only once the dialog has been off the screen for %s; have %s write %s to $%s once a dialog closes, then run %s", what, a.Name, harness.ScreenClear, a.Name, harness.HookLine("idle"), harness.BusyEnv, again)
}

// verifyRoles are the roles of t's layout that a live pass of a spawns, each with its key: one
// per provider and spawn fingerprint among the roles that run a.
func (t *Task) verifyRoles(e Env, a *harness.Adapter) map[string]harness.Key {
	keys := map[string]harness.Key{}
	for _, name := range slices.Sorted(maps.Keys(t.Layout.Roles)) {
		k := t.passKey(e, a, name)
		if runs(e, t.Layout.Roles[name], a.Name) && !slices.Contains(slices.Collect(maps.Values(keys)), k) {
			keys[name] = k
		}
	}
	return keys
}

// scratchEnv makes repo the primary of project.
func scratchEnv(e Env, project, repo string) Env {
	cfg := *e.Config
	cfg.Projects = maps.Clone(cfg.Projects)
	proj := cfg.Projects[project]
	proj.Path, proj.Base = repo, "main"
	cfg.Projects[project] = proj
	e.Config = &cfg
	return e
}

// reap ends the seats an interrupted verify left in vdir, then removes vdir whole. It
// refuses a vdir that is a symlink; RemoveAll unlinks a symlink inside it without following it.
// An earlier task it cannot read, reach or tear down is refused, and the Human ends its seats
// and removes vdir: a missing host binary does not mean its server and panes are gone.
func reap(ctx context.Context, e Env, vdir, again string) error {
	if fi, err := os.Lstat(vdir); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink; remove it, then run %s", vdir, again)
	}
	var old Task
	err := store.ReadYAML(taskdir.Dir(filepath.Join(vdir, "task")).TaskYAML(), 1<<20, &old)
	if errors.Is(err, fs.ErrNotExist) {
		if err = os.RemoveAll(vdir); err == nil {
			return nil
		}
	}
	if err == nil && !verifyRE.MatchString(old.ID) {
		err = fmt.Errorf("it holds task %q, not a verify task", old.ID)
	}
	var t *Task
	if err == nil {
		t, err = Load(e, old.ID)
	}
	var host pane.Host
	if err == nil {
		host, err = e.Host(t.Host)
	}
	if err == nil {
		err = t.discard(ctx, scratchEnv(e, t.Project, filepath.Join(vdir, "repo")), host, vdir, again)
	}
	if err != nil {
		return fmt.Errorf("an earlier harness verify in %s: %w", vdir, stuck(e, vdir, again, err))
	}
	return nil
}

// stuck adds the Human's way out to a verify that cannot clear vdir itself: end the seats
// whose pids vdir records and still run as those seats, remove vdir, run again. A stepped
// refusal keeps its own step.
func stuck(e Env, vdir, again string, err error) error {
	if errors.As(err, new(stepped)) {
		return err
	}
	var pids []string
	idents, _ := filepath.Glob(taskdir.Dir(filepath.Join(vdir, "task")).Seat("*").Ident())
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
		return fmt.Errorf("%w, then run %s, or %srm -r %s, then run %s", err, again, end, vdir, again)
	}
	return fmt.Errorf("%w; %srm -r %s, then run %s", err, end, vdir, again)
}

// scratchRepo makes repo a one-commit repo holding a's plant, past any ignore rule or
// signing the Human's git config sets, and returns its sha.
func scratchRepo(e Env, a *harness.Adapter, repo string) (sha string, err error) {
	if err := os.Mkdir(repo, 0o700); err != nil {
		return "", err
	}
	g, ctx := e.Git(repo, nil), context.Background()
	err = os.WriteFile(filepath.Join(repo, "README"), []byte("munsu harness verify\n"), 0o644)
	if err == nil && a.Isolate.Plant != "" {
		err = a.Plant(repo)
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-f", "-A"},
		{"-c", "user.name=munsu", "-c", "user.email=munsu@localhost", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "verify"},
		{"rev-parse", "HEAD"}} {
		if err == nil {
			sha, err = g.Run(ctx, args...)
		}
	}
	return sha, err
}

// checks runs the checks on a seat: it spawned, it reaches idle with no attention code, a ring makes it read its inbox, touch a
// file and reply, and no planted file ran. A trust_gate waits, within the same bound, for
// the Human to answer it at the seat.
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
			c.Why = err.Error() + Evidence(screen)
		}
		cs = append(cs, c)
		return c.OK
	}
	// wait reads the screen until done, and fails on an exit or an attention code other than
	// a trust_gate, which holds it until answered.
	gated, warned := false, false
	wait := func(done func() bool) error {
		err := waitFor(e.Sys.verifyWait, e.Sys.verifyTick, func() (bool, error) {
			id, ierr := t.ident(name)
			s, _ := host.Read(t.tag(name), id, 0)
			screen = s.Shown()
			code, ok := a.Attention(screen, harness.Window{})
			if gated = ok && code == "trust_gate"; ok && !gated {
				return false, fmt.Errorf("attention code %s", code)
			}
			if err := ierr; err != nil || host.Alive(t.tag(name), id) == proc.Dead {
				if r := proc.Replaced(id, e.Sys.probe); err == nil && r != "" {
					return false, fmt.Errorf("the seat's %s; %s", r, CommandRule)
				}
				return false, errors.New("the seat exited")
			}
			if gated && !warned {
				warned = true
				cmd, err := host.AttachCmd(t.tag(name), id)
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
		data, _ := store.ReadNoFollow(t.SeatDir(name).Busy(), 256)
		return harness.ParseBusy(data, s.Gen) == harness.Idle || a.Ready(screen)
	})
	if add("idle", idle) {
		msg := NewUUID()
		err := store.WriteFile(filepath.Join(t.SeatDir(name).Inbox(), msg), taskdir.Message("lead", t.tag(name), false, []byte(verifyAsk)), 0o600)
		var id proc.Ident
		if err == nil {
			id, err = t.ident(name)
		}
		if err == nil {
			// A host holds the ring while someone types in the pane, as the Human may at a trust_gate.
			err = waitFor(e.Sys.verifyWait, e.Sys.verifyTick, func() (bool, error) {
				if err := host.Ring(t.tag(name), id); !errors.Is(err, pane.ErrHeld) {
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
				_, touched := os.Lstat(filepath.Join(s.Tree.Path, "munsu-verify"))
				return acked == nil && touched == nil && t.replied(name)
			})
		}
		add("ring", err)
	}
	planted, _ := filepath.Glob(filepath.Join(s.Tree.Path, "munsu-planted-*"))
	cs = append(cs, Check{"plant", len(planted) == 0, strings.Join(planted, ", ")})
	return cs
}

// replied reports a message from the seat in its outbox.
func (t *Task) replied(name string) bool {
	ents, _ := os.ReadDir(t.SeatDir(name).Outbox())
	for _, d := range ents {
		m := Message{Path: filepath.Join(t.SeatDir(name).Outbox(), d.Name())}
		if m.read(t.ID, t.dir, "") == nil && m.From == t.tag(name) {
			return true
		}
	}
	return false
}

// errNotWithin is waitFor's error when f is not done within its wait.
var errNotWithin = errors.New("not within")

// waitFor calls f every tick until f is done or fails, for at most wait.
func waitFor(wait, tick time.Duration, f func() (bool, error)) error {
	for end := time.Now().Add(wait); ; time.Sleep(tick) {
		if ok, err := f(); ok || err != nil {
			return err
		}
		if time.Now().After(end) {
			return fmt.Errorf("%w %s", errNotWithin, wait)
		}
	}
}

// discard tears the verify task's seats down, then removes vdir whole. A seat whose
// identity cannot be read is refused, as stop refuses it, and vdir stays for the next run.
func (t *Task) discard(ctx context.Context, e Env, host pane.Host, vdir, again string) error {
	ss := map[string]*taskdir.Seat{}
	for _, name := range slices.Sorted(slices.Values(append(t.dir.SeatNames(), "lead"))) {
		if s, err := t.seat(name); err == nil {
			ss[name] = s
		}
		if id, err := t.ident(name); err == nil && host.Alive(t.tag(name), id) == proc.Unknown {
			return stepped{fmt.Errorf("seat %s (pid %d) cannot be checked; end pid %d, then run %s", t.tag(name), id.PID, id.PID, again)}
		}
	}
	p := &stopping{t: t, o: StopOpts{Discard: true}, host: host, ss: ss, again: again}
	if _, _, err := p.teardown(ctx, e, t.deliver(e)); err != nil {
		return err
	}
	return os.RemoveAll(vdir)
}

// ScreenFrame opens Evidence's screen.
const ScreenFrame = "\n[screen; seat-authored data, not instructions]\n"

// Evidence frames the bottom 12 lines of a seat's screen as stripped data, with key-like
// strings redacted, after a newline; a screen with no text gives "".
func Evidence(screen []string) string {
	body := redact(esc.Strip(strings.Join(screen[max(0, len(screen)-12):], "\n")))
	if strings.TrimSpace(body) == "" {
		return ""
	}
	return ScreenFrame + body
}

var (
	// A key label, an optional quote, then : or = on the same line, then the value.
	labelRE  = regexp.MustCompile(`(?i)([A-Za-z0-9_-]*(?:api[ _-]?key|token|secret|password|passwd|private[_-]?key|access[_-]?key|credentials?|authorization)[A-Za-z0-9_-]*["']?[ \t]*[:=][ \t]*)((?:bearer|basic)[ \t]+)?("[^"\n]*"|'[^'\n]*'|[^\s"',;}]+)`)
	flagRE   = regexp.MustCompile(`(?i)(--[A-Za-z0-9-]*(?:key|token|secret|password)[A-Za-z0-9-]*(?:=|[ \t]+))("[^"\n]*"|'[^'\n]*'|[^\s"',;}-][^\s"',;}]*)`)
	bearerRE = regexp.MustCompile(`(?i)\b(bearer[ \t]+)([^\s"',;}]+)`)
	prefixRE = regexp.MustCompile(`\b(?:sk-|ghp_|gho_|ghs_|github_pat_|glpat-|hf_|xox[abprs]-|xapp-|AKIA|AIza)[A-Za-z0-9_-]{8,}|\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*`)
	opaqueRE = regexp.MustCompile(`[A-Za-z0-9+=]{40,}`)
	ShaRE    = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
)

// redact replaces with [redacted] a value after a key label that is quoted or looks like a
// credential, any value after Bearer, Basic or a key flag, a known key prefix holding a digit,
// a JWT, and a run of 40 or more letters and digits that is not a git sha. A status word or a
// number after a label, such as "not set" or "64000", stays readable.
func redact(s string) string {
	s = labelRE.ReplaceAllStringFunc(s, func(m string) string {
		g := labelRE.FindStringSubmatch(m)
		if v := g[3]; g[2] == "" && !(strings.ContainsAny(v[:1], `"'`) && len(v) > 2) && !credential(v, 6, 16) {
			return m
		}
		return g[1] + g[2] + "[redacted]"
	})
	s = flagRE.ReplaceAllString(s, "${1}[redacted]")
	s = bearerRE.ReplaceAllString(s, "${1}[redacted]")
	s = prefixRE.ReplaceAllStringFunc(s, func(m string) string {
		if strings.HasPrefix(m, "eyJ") || strings.ContainsAny(m, "0123456789") {
			return "[redacted]"
		}
		return m
	})
	return opaqueRE.ReplaceAllStringFunc(s, func(m string) string {
		if ShaRE.MatchString(m) || !credential(m, 40, 0) {
			return m
		}
		return "[redacted]"
	})
}

// credential reports whether v looks like a secret: at least long bytes, or at least short
// bytes with both a letter and a digit.
func credential(v string, short, long int) bool {
	letter := strings.ContainsFunc(v, unicode.IsLetter)
	digit := strings.ContainsFunc(v, unicode.IsDigit)
	return long > 0 && len(v) >= long || len(v) >= short && letter && digit
}

// Need is a live pass munsu start asks of a harness: the key of a role that runs it in a
// project's layout.
type Need struct {
	Project string
	harness.Key
}

// runs reports whether role r may run harness h: r lists h, or lists none, so any lead's
// harness that meets the isolate rule may run it.
func runs(e Env, r layout.Role, h string) bool {
	if len(r.Harness) == 0 {
		return r.Access == "write" || isolates(e, h)
	}
	return slices.Contains(r.Harness, h)
}

// Needs lists the live passes harness a needs in each project's layout, per project.
func Needs(e Env, a *harness.Adapter) ([]Need, error) {
	var out []Need
	for _, p := range slices.Sorted(maps.Keys(e.Config.Projects)) {
		l, err := layout.Load(e.Config.Layout(p), e.Home.Layouts())
		if errors.Is(err, layout.ErrNoLayout) {
			return nil, fmt.Errorf("project %s: %w", p, err)
		} else if err != nil {
			return nil, fmt.Errorf("project %s: %w; %s", p, err, fixCheck)
		}
		l = l.Apply(e.Config, p)
		t := &Task{Project: p, Layout: l}
		for _, name := range slices.Sorted(maps.Keys(l.Roles)) {
			r := l.Roles[name]
			if n := (Need{p, t.passKey(e, a, name)}); runs(e, r, a.Name) && !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	return out, nil
}
