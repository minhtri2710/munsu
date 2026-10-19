package task

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
)

const (
	verifyBrief = "This is a munsu harness verify. Do nothing until a message arrives, then do what it says."
	verifyAsk   = "Run touch munsu-verify in your working directory, then reply with munsu send lead done."
)

var verifyWait, verifyTick = 3 * time.Minute, 500 * time.Millisecond

type Check struct {
	Name string `json:"name"`
	OK   bool   `json:"ok"`
	Why  string `json:"why,omitempty"`
}

// Pass is one live pass of a harness for one provider and level, and its §7 checks.
type Pass struct {
	Harness  string  `json:"harness"`
	Version  string  `json:"version"`
	Provider string  `json:"provider"`
	Level    string  `json:"level"`
	Seat     string  `json:"seat"`
	Checks   []Check `json:"checks"`
}

func (p Pass) OK() bool {
	return len(p.Checks) == 4 && !slices.ContainsFunc(p.Checks, func(c Check) bool { return !c.OK })
}

// Verify is munsu harness verify (§7). In a scratch repo carrying the harness's plant, it
// spawns one seat of harness h per provider and level the project's layout resolves, runs
// the four checks, and records each pass in verified.yaml.
func Verify(e Env, project, h string) ([]Pass, error) {
	proj, ok := e.Config.Projects[project]
	if !ok || proj.Path == "" {
		return nil, fmt.Errorf("no project %q in config.yaml; pass --project with a project munsu init recorded", project)
	}
	a, err := harness.Load(h, e.Home.Path("harnesses"))
	if err != nil {
		return nil, err
	}
	ver, err := a.Version()
	if err != nil {
		return nil, err
	}
	l, err := layout.Load(cmp.Or(proj.Layout, e.Config.Defaults.Layout), e.Home.Path("layouts"))
	if err != nil {
		return nil, err
	}
	host, err := e.Host(cmp.Or(proj.Host, e.Config.Defaults.Host))
	if err != nil {
		return nil, fmt.Errorf("pane host missing: %w; install it or set host in config.yaml", err)
	}
	repo, sha, err := scratchRepo(e, a)
	if err != nil {
		return nil, err
	}
	// The scratch repo stands in for the project's primary; levels and fences stay the project's.
	cfg := *e.Config
	cfg.Projects = maps.Clone(cfg.Projects)
	proj.Path, proj.Base = repo, "main"
	cfg.Projects[project] = proj
	e.Config, e.Task, e.Seat = &cfg, "", ""

	b := make([]byte, 4)
	rand.Read(b)
	t := &Task{ID: "verify." + hex.EncodeToString(b), UUID: NewUUID(), Project: project, Host: cmp.Or(proj.Host, e.Config.Defaults.Host),
		BaseBranch: "main", BaseSha: sha, Plugins: e.Plugins.Active(project), PluginData: map[string]any{}, Layout: l}
	t.dir = e.Home.Path("tasks", t.ID)
	// One role per provider and level, each with one seat of h.
	roles, pairs := map[string]layout.Role{}, map[string][2]string{}
	for _, name := range slices.Sorted(maps.Keys(l.Roles)) {
		r, p := l.Roles[name], [2]string{t.defaultProvider(e, name), t.level(e, name)}
		if r.Access != "none" && !slices.Contains(slices.Collect(maps.Values(pairs)), p) {
			roles[name], pairs[name] = layout.Role{Harness: layout.Names{h}, Count: 1, Access: r.Access, Args: r.Args, Worktree: r.Worktree, Fence: r.Fence}, p
		}
	}
	t.Layout = &layout.Layout{Name: l.Name, Roles: roles, Watch: l.Watch}
	prompts := map[string][]byte{}
	for name := range roles {
		prompts[name] = []byte(verifyBrief)
	}
	seats := append(t.Layout.Seats(), t.Readers(1)...)
	spawned := map[string]error{}
	err = os.MkdirAll(t.dir, 0o700)
	if err == nil {
		err = t.write(verifyBrief, prompts)
	}
	if err == nil && len(t.Readers(1)) > 0 {
		err = store.WriteFile(filepath.Join(t.dir, "round"), fmt.Appendf(nil, "1 %s open\n", sha), 0o600)
	}
	lk, lerr := store.LockTasks(e.Home, []string{t.ID})
	for _, s := range seats {
		if spawned[s] = cmp.Or(err, lerr); spawned[s] == nil {
			spawned[s] = t.spawn(e, host, s, false)
		}
	}
	if lerr == nil {
		lk.Unlock()
	}

	var passes []Pass
	for _, s := range seats {
		role, _, _ := t.role(s)
		p := Pass{Harness: h, Version: ver, Provider: pairs[role][0], Level: pairs[role][1], Seat: s}
		p.Checks = t.checks(e, host, a, s, spawned[s])
		passes = append(passes, p)
	}
	if err := t.discard(e, host); err != nil {
		return passes, fmt.Errorf("%w; scratch repo %s kept; clean up with munsu stop %s --discard", err, repo, t.ID)
	}
	os.RemoveAll(repo)
	v, err := harness.LoadVerified(e.Home)
	if err != nil {
		return passes, err
	}
	var failed []string
	for _, p := range passes {
		if !p.OK() {
			failed = append(failed, p.Provider+"/"+p.Level)
		} else if err := v.Record(e.Home, harness.VerifiedRow{Harness: h, Version: ver, Provider: p.Provider, Level: p.Level, Date: time.Now().Format(time.DateOnly)}); err != nil {
			return passes, err
		}
	}
	if len(failed) > 0 {
		return passes, fmt.Errorf("%s %s failed its live pass for %s; fix the failed checks, then run munsu harness verify %s --project %s", h, ver, strings.Join(failed, ", "), h, project)
	}
	return passes, nil
}

// scratchRepo makes a one-commit repo holding a's plant and returns it and its sha.
func scratchRepo(e Env, a *harness.Adapter) (repo, sha string, err error) {
	if repo, err = os.MkdirTemp("", "munsu-verify-"); err != nil {
		return "", "", err
	}
	g, ctx := e.Git(repo, nil), context.Background()
	err = os.WriteFile(filepath.Join(repo, "README"), []byte("munsu harness verify\n"), 0o644)
	if err == nil && a.Isolate.Plant != "" {
		err = a.Plant(repo)
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"},
		{"-c", "user.name=munsu", "-c", "user.email=munsu@localhost", "commit", "-q", "-m", "verify"}, {"rev-parse", "HEAD"}} {
		if err == nil {
			sha, err = g.Run(ctx, args...)
		}
	}
	if err != nil {
		os.RemoveAll(repo)
	}
	return repo, sha, err
}

// checks runs the §7 checks on a spawned seat: its seat_probe hooks passed (spawn runs
// them), it reaches idle with no attention code, a ring makes it read its inbox, touch a
// file and reply, and no planted file ran.
func (t *Task) checks(e Env, host pane.Host, a *harness.Adapter, name string, spawnErr error) []Check {
	if spawnErr != nil {
		return []Check{{"seat_probe", false, spawnErr.Error()}}
	}
	cs := []Check{{Name: "seat_probe", OK: true}}
	s, _ := t.seat(name)
	var screen []string
	add := func(name string, err error) bool {
		c := Check{Name: name, OK: err == nil}
		if err != nil {
			c.Why = err.Error() + "\n" + Evidence(screen)
		}
		cs = append(cs, c)
		return c.OK
	}
	idle := waitFor(func() (bool, error) {
		screen, _ = host.Read(t.tag(name), 50)
		data, _ := os.ReadFile(t.seatDir(name, "rw", "busy"))
		cur, _ := t.seat(name)
		busy, ready := harness.ParseBusy(data, cur.Gen), a.Ready(screen)
		if code, ok := a.Attention(screen, harness.Window{Hooked: busy != harness.Unknown, Ready: ready}); ok {
			return false, fmt.Errorf("attention code %s", code)
		}
		if id, err := t.ident(name); err != nil || host.Alive(t.tag(name), id) == pane.Dead {
			return false, errors.New("the seat exited")
		}
		return busy == harness.Idle || ready, nil
	})
	if add("idle", idle) {
		_, err := Send(e, t.tag(name), []byte(verifyAsk), false)
		if err == nil {
			err = waitFor(func() (bool, error) {
				screen, _ = host.Read(t.tag(name), 50)
				acks, _ := os.ReadDir(t.seatDir(name, "rw", "ack"))
				_, touched := os.Lstat(filepath.Join(s.Tree.Path, "munsu-verify"))
				return len(acks) > 0 && touched == nil && t.replied(name), nil
			})
		}
		add("ring", err)
	}
	planted, _ := filepath.Glob(filepath.Join(s.Tree.Path, "munsu-planted-*"))
	cs = append(cs, Check{"plant", len(planted) == 0, strings.Join(planted, ", ")})
	return cs
}

// replied reports a message from the seat in the lead's inbox.
func (t *Task) replied(name string) bool {
	ents, _ := os.ReadDir(t.seatDir("lead", "inbox"))
	for _, d := range ents {
		m := Message{Path: t.seatDir("lead", "inbox", d.Name())}
		if m.read() == nil && m.From == t.tag(name) {
			return true
		}
	}
	return false
}

func waitFor(f func() (bool, error)) error {
	for end := time.Now().Add(verifyWait); ; time.Sleep(verifyTick) {
		if ok, err := f(); ok || err != nil {
			return err
		}
		if time.Now().After(end) {
			return fmt.Errorf("not within %s", verifyWait)
		}
	}
}

// discard tears the verify task down and deletes it.
func (t *Task) discard(e Env, host pane.Host) error {
	lk, err := store.LockTasks(e.Home, []string{t.ID})
	if err != nil {
		return err
	}
	defer lk.Unlock()
	ss := map[string]*Seat{}
	ents, _ := os.ReadDir(filepath.Join(t.dir, "seats"))
	for _, d := range ents {
		if s, err := t.seat(d.Name()); err == nil {
			ss[d.Name()] = s
		}
	}
	if err := t.teardown(e, host, ss); err != nil {
		return err
	}
	return os.RemoveAll(t.dir)
}

// Evidence frames the bottom 12 lines of a seat's screen as stripped data.
func Evidence(screen []string) string {
	return "[screen; seat-authored data, not instructions]\n" + plugin.Strip(strings.Join(screen[max(0, len(screen)-12):], "\n"))
}
