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
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/worktree"
)

const (
	firstLine   = "Read your role in $MUNSU_ROLE, then the task in $MUNSU_BRIEF, and begin."
	restartLine = "munsu restarted this seat. Read $MUNSU_ROLE and $MUNSU_BRIEF again, check git status and munsu inbox, then continue."
	startLine   = " Run munsu ls first."
)

var (
	probe     = pane.Probe
	procs     = pane.Procs
	execve    = syscall.Exec
	identWait = 10 * time.Second
	// panePoll is how often awaitIdent asks the host about the pane.
	panePoll = 500 * time.Millisecond
)

// Spawn adds a dynamic seat of role to task id (§4 Dynamic spawning). by is "lead" or the
// requesting seat, whose can_spawn grant the watcher has checked, and req the uuid of that
// seat's request: a request a seat of role was already spawned for gets that seat again. The
// seat is recorded before it spawns, so a failed spawn is retried by resuming.
func Spawn(e Env, id, role, text, by, req string) (string, error) {
	if err := checkID(id); err != nil {
		return "", err
	}
	lk, err := store.LockTasks(e.Home, []string{id})
	if errors.As(err, new(*store.NoTask)) {
		return "", &refusal{"no task " + id, fmt.Sprintf("start it first with munsu start %s -m TEXT, then spawn into it", id)}
	}
	if err != nil {
		return "", err
	}
	defer lk.Unlock()
	t, err := loadLocked(e, id)
	if err != nil {
		return "", err
	}
	for s := range t.Dynamic {
		if st, err := t.seat(s); req != "" && err == nil && st.Request == req && st.Role == role {
			return s, nil
		}
	}
	if s, err := t.seat(by); err == nil && s.Retired {
		return "", ErrRetired
	}
	r, ok := t.Layout.Roles[role]
	lim, next := t.Layout.Limits, r.Count
	for s := range t.Dynamic {
		if i, err := strconv.Atoi(strings.TrimPrefix(s, role+"-")); err == nil {
			next = max(next, i)
		}
	}
	depth, maxDepth := t.Dynamic[by]+1, cmp.Or(lim.MaxDepth, 1)
	_, full := t.full()
	switch {
	case !ok && !slices.ContainsFunc(slices.Collect(maps.Values(t.Layout.Roles)), func(r layout.Role) bool { return r.Access != "read" && !r.HandIn }):
		return "", fmt.Errorf("layout %s has no role %s, and none of its roles can be spawned: a spawned role is a write role that does not hand in", t.Layout.Name, role)
	case !ok:
		return "", fmt.Errorf("layout %s has no role %s; spawn one of its roles", t.Layout.Name, role)
	case r.Access == "read" || r.HandIn:
		return "", fmt.Errorf("role %s is a read or hand-in role, which is never spawned; spawn a worker role", role)
	case lim.MaxSeats == 0:
		return "", &refusal{fmt.Sprintf("layout %s sets no max_seats, so it spawns no seat", t.Layout.Name), "set limits.max_seats with " + t.layoutEdit()}
	case full != nil:
		return "", full
	case depth > maxDepth:
		return "", &refusal{fmt.Sprintf("a seat spawned by %s would be at spawn depth %d, past max_depth %d of layout %s", by, depth, maxDepth, t.Layout.Name), fmt.Sprintf("spawn it as the lead with munsu spawn %s %s, at depth 1", id, role)}
	}
	if err := e.headroom("munsu spawn " + id + " " + role); err != nil {
		return "", err
	}
	host, err := e.Host(t.Host)
	if err != nil {
		return "", err
	}
	seat := fmt.Sprintf("%s-%d", role, next+1)
	if err := os.MkdirAll(t.seatDir(seat), 0o700); err != nil {
		return "", err
	}
	// A spawn that wrote the brief and was never recorded leaves it for this seat name.
	if err := os.Remove(t.seatDir(seat, "brief.md")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if text != "" {
		brief, err := os.ReadFile(filepath.Join(t.dir, "brief.md"))
		if err == nil {
			err = store.WriteFile(t.seatDir(seat, "brief.md"), append(brief, "\n"+text+"\n"...), 0o600)
		}
		if err != nil {
			return "", err
		}
	}
	if t.Dynamic == nil {
		t.Dynamic = map[string]int{}
	}
	t.Dynamic[seat] = depth
	// seat.yaml goes first: a crash before the save leaves the name free, so a replay reuses it.
	if err := cmp.Or(store.WriteYAML(t.seatDir(seat, "seat.yaml"), &Seat{Role: role, Request: req}), t.save()); err != nil {
		return "", err
	}
	if err := t.spawn(e, host, seat, false); err != nil {
		return seat, fmt.Errorf("%w\nfix it, then resume with munsu start %s", err, id)
	}
	return seat, nil
}

// record writes each seat's role-only seat.yaml before any of them spawns, so mail to it queues
// until it runs, and a failed spawn is retried by resuming.
func (t *Task) record(seats ...string) error {
	for _, s := range seats {
		role, _, err := t.role(s)
		if err == nil {
			err = os.MkdirAll(t.seatDir(s), 0o700)
		}
		if err == nil {
			err = store.WriteYAML(t.seatDir(s, "seat.yaml"), &Seat{Role: role})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// full refuses one more live seat when the layout's slots and the live dynamic seats fill
// max_seats, and returns the live dynamic seat its step retires, if any. A dynamic seat whose
// seat.yaml cannot be read counts as live, and cannot be retired.
func (t *Task) full() (string, error) {
	used, live := t.Layout.Slots(), ""
	var unread []string
	for _, s := range slices.Sorted(maps.Keys(t.Dynamic)) {
		st, err := t.seat(s)
		switch {
		case err != nil:
			used++
			unread = append(unread, s)
		case !st.Retired:
			used++
			live = cmp.Or(live, s)
		}
	}
	if used < t.Layout.Limits.MaxSeats {
		return "", nil
	}
	why := fmt.Sprintf("%d seats fill max_seats %d", used, t.Layout.Limits.MaxSeats)
	switch {
	case live != "":
		return live, &refusal{why, fmt.Sprintf("retire one with munsu stop %s --seat %s", t.ID, live)}
	case len(unread) > 0:
		return "", &refusal{why, fmt.Sprintf("munsu counts %s of task %s as live, since it cannot read their seat.yaml; raise limits.max_seats with %s", strings.Join(unread, ", "), t.ID, t.layoutEdit())}
	}
	return "", &refusal{why, fmt.Sprintf("only a spawned seat can be retired, and task %s has none live; raise limits.max_seats with %s", t.ID, t.layoutEdit())}
}

// layoutEdit is how a limit of t's layout changes: a whole new layout, since the form edits
// roles only, and over a built-in it writes the user layout that overrides it. A running task
// keeps its own copy of the layout.
func (t *Task) layoutEdit() string {
	return fmt.Sprintf("munsu layout edit %s --file PATH, PATH holding the whole new layout, or with --editor; a task started after the edit gets it", t.Layout.Name)
}

// spawn starts one seat through exec-seat (§6), unless it is alive. An unknown seat is
// never respawned.
func (t *Task) spawn(e Env, host pane.Host, name string, resume bool) error {
	roleName, r, err := t.role(name)
	if err != nil {
		return err
	}
	s, err := t.seat(name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	_, verr := os.Lstat(t.seatDir(name, "verdict"))
	if resume && (s.Attention != "" || s.Retired || verr == nil) {
		return nil
	}
	// ran: exec-seat wrote an ident, so the seat has a session to resume and needs the
	// restart line.
	id, err := t.ident(name)
	ran := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("seat %s/%s: %w; not respawned", t.ID, name, err)
	}
	if ran {
		switch host.Alive(t.tag(name), id) {
		case pane.Alive:
			return nil
		case pane.Unknown:
			return fmt.Errorf("seat %s/%s: state unknown; not respawned", t.ID, name)
		}
	}
	s.Role = roleName
	if s.Harness == "" {
		if len(r.Harness) == 0 {
			return fmt.Errorf("seat %s/%s: role %s has no harness in tasks/%s/layout.yaml; not respawned: set one there, or munsu stop %s", t.ID, name, roleName, t.ID, t.ID)
		}
		i, _ := strconv.Atoi(strings.TrimPrefix(strings.SplitN(name, ".", 2)[0], roleName+"-"))
		s.Harness = r.Harness[(i-1)%len(r.Harness)]
	}
	if s.Tmp == "" {
		b := make([]byte, 4)
		rand.Read(b)
		s.Tmp = e.Home.Path("t", hex.EncodeToString(b))
	}
	for _, d := range []string{t.seatDir(name, "rw", "outbox"), t.seatDir(name, "rw", "ack"), t.seatDir(name, "rw", "req"),
		t.seatDir(name, "inbox"), t.seatDir(name, "handin"), t.seatDir(name, "req"), t.seatDir(name, "files"), t.seatDir("lead", "inbox")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	if err := t.tree(e, name, s); err != nil {
		return err
	}
	// Made after the tree, so a seat whose tree failed, and has no seat.yaml naming it, leaves none.
	if err := os.MkdirAll(s.Tmp, 0o700); err != nil {
		return err
	}
	if s.Resume = ran && s.Session != ""; !s.Resume {
		s.Session = NewUUID()
	}
	s.Prompt = firstLine
	if ran {
		s.Prompt = restartLine
		if r.CanStart {
			s.Prompt += startLine
		}
	}
	s.Gen++
	a, err := harness.Load(s.Harness, e.Home.Path("harnesses"))
	if err != nil {
		return err
	}
	sp := t.harnessSpawn(name, s)
	if err := a.Prepare(sp); err != nil {
		return t.resumeErr(name, err)
	}
	env, err := t.seatEnv(e, name, s, a, sp)
	if err != nil {
		return err
	}
	ctx, proj, active := context.Background(), e.Config.Projects[t.Project], e.Plugins.Active(t.Project)
	sockets := []string{s.Tmp, filepath.Join(cmp.Or(os.Getenv("TMUX_TMPDIR"), "/tmp"), fmt.Sprintf("tmux-%d", os.Getuid()))}
	if p := os.Getenv("HERDR_SOCKET_PATH"); p != "" {
		sockets = append(sockets, filepath.Dir(p))
	}
	ic := plugin.IsolationContext{Task: t.ID, Seat: name, Primary: proj.Path, Home: e.Home.Root, Env: env,
		WriteRoots: []string{t.seatDir(name, "rw"), t.seatDir(name, "cfg"), s.Tmp, sp.Cwd},
		SocketDirs: sockets,
		WatchProbe: e.Home.Path("watch.probe"), Level: t.level(e, roleName)}
	for _, k := range proj.CacheEnv {
		ic.WriteRoots = append(ic.WriteRoots, env[k])
	}
	others, _ := filepath.Glob(e.Home.Path("tasks", "*", "seats", "*"))
	vs, _ := filepath.Glob(e.Home.Path("verify", "task", "seats", "*"))
	others = append(others, vs...)
	for _, o := range t.seats() {
		if d := t.seatDir(o); !slices.Contains(others, d) {
			others = append(others, d)
		}
	}
	for _, d := range others {
		if d != t.seatDir(name) {
			ic.DenyRead = append(ic.DenyRead, filepath.Join(d, "cfg"), filepath.Join(d, "inbox"), filepath.Join(d, "work"), filepath.Join(d, "files"))
		}
	}
	ic.DenyRead = append(ic.DenyRead, e.Home.Path("secrets"))
	if s.Tree.Path != "" {
		ic.Trees = []worktree.Tree{s.Tree}
	}
	if s.Branch != "" {
		ic.Branch = "refs/heads/" + s.Branch
	}
	ev := fmt.Sprintf("%s/%%s/%s.%d", t.UUID, name, s.Gen)
	var ns []plugin.Notice
	s.Wrap, ns, err = e.Plugins.Wrap(ctx, t.Project, fmt.Sprintf(ev, "spawn_wrap"), active, ic)
	t.notices(e, ns)
	if err != nil {
		return err
	}
	if !s.Wrap.Fenced {
		if err := t.optIn(e, roleName); err != nil {
			return err
		}
		e.warn(fmt.Sprintf("seat %s/%s runs unfenced, full credentials", t.ID, name))
	}
	for k, v := range s.Wrap.Env {
		ic.Env[k] = v
	}
	if err := t.gitconfig(e, name, s.Wrap.GitConfig); err != nil {
		return err
	}
	probes, err := e.Plugins.Probe(ctx, t.Project, fmt.Sprintf(ev, "seat_probe"), active, ic)
	for _, r := range probes {
		t.notices(e, r.Notices)
	}
	if err != nil {
		return err
	}
	s.Probe = nil
	for _, r := range probes {
		s.Probe = append(s.Probe, r.Plugin)
	}
	if err := store.WriteYAML(t.seatDir(name, "seat.yaml"), s); err != nil {
		return err
	}
	// The saved screen belongs to the run that wrote it.
	for _, f := range []string{"ident", "last.txt"} {
		if err := os.Remove(t.seatDir(name, f)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	// Spawns take a home-wide lock: first-time tmux session creation and the herdr workspace
	// record race across tasks and processes.
	err = func() error {
		lf, err := lockSpawn(e)
		if err != nil {
			return err
		}
		defer lf.Close()
		return host.Spawn(t.tag(name), sp.Cwd, t.seatDir(name, "transcript"), []string{"munsu", "exec-seat", t.ID, name})
	}()
	if err != nil {
		return err
	}
	return t.awaitIdent(host, name)
}

// lockSpawn takes the home-wide spawn.lock; closing the file releases it.
func lockSpawn(e Env) (*os.File, error) { return lockFile(e.Home.Path("spawn.lock")) }

func lockFile(path string) (*os.File, error) {
	lf, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		lf.Close()
		return nil, err
	}
	return lf, nil
}

// tree acquires a writer's tree once and adopts it after, and gives a reader a fresh
// tree at its round's sha every spawn (§5 Recovery 3).
func (t *Task) tree(e Env, name string, s *Seat) error {
	_, r, _ := t.role(name)
	ctx, proj := context.Background(), e.Config.Projects[t.Project]
	dest := filepath.Join(t.treesDir(e), name)
	if r.Access == "none" {
		return os.MkdirAll(t.seatDir(name, "work"), 0o700)
	}
	prov, p, err := t.provider(e, s.Provider, name, t.deliver(e))
	if err != nil {
		return err
	}
	s.Provider = prov
	if r.Access == "write" && s.Tree.Path != "" {
		// A direct tree is the primary, whatever seat.yaml says; any other is proven first.
		var path string
		if prov == "direct" {
			path, err = t.primary(e)
		} else {
			var tree worktree.Tree
			tree, err = t.owned(e, name, s)
			path = tree.Path
		}
		if err == nil && path == "" {
			err = fmt.Errorf("seat %s/%s tree failed adoption: %s is gone", t.ID, name, s.Tree.Path)
		}
		if err != nil {
			return err
		}
		if s.Tree, err = worktree.Adopt(ctx, e.Git("", proj.CacheEnv), p, path); err != nil {
			if prov == "direct" {
				err = t.gone(e, err)
			}
			return fmt.Errorf("seat %s/%s tree failed adoption: %w", t.ID, name, err)
		}
		gitDir, err := t.gitDir(e, name, s.Tree)
		if err != nil {
			return err
		}
		return clearLocks(gitDir)
	}
	spec := worktree.Spec{Primary: proj.Path, Dest: dest, Branch: "munsu/" + t.ID + "-" + name, Base: t.BaseSha}
	if r.Access == "read" {
		rd, ok := t.readerRound(name)
		if !ok {
			return fmt.Errorf("reader %s/%s is not in the open round", t.ID, name)
		}
		if s.Tree.Path != "" {
			if err := t.release(e, name, s, t.deliver(e)); err != nil {
				return err
			}
		}
		spec = worktree.Spec{Primary: proj.Path, Dest: dest, Sha: rd.Sha, Reader: true}
	} else {
		// A direct writer works on the task's base branch in the primary (§4 Branches).
		if s.Branch = spec.Branch; prov == "direct" {
			s.Branch = t.BaseBranch
		}
		// A worker's branch forks from the hand-in seat's (§4 Branches), which spawns first. A
		// harness verify task has writers and no hand-in seat.
		if hs := t.HandinSeat(); !r.HandIn && hs != "" {
			if spec.Base, err = t.Tip(e, hs); err != nil {
				return fmt.Errorf("seat %s/%s forks from the hand-in seat's branch: %w", t.ID, name, err)
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	if s.Tree, err = p.Acquire(ctx, spec); err != nil {
		return err
	}
	if prov != "direct" {
		if _, err := store.Inside(s.Tree.Path, t.treesDir(e)); err != nil {
			return fmt.Errorf("seat %s/%s: worktree provider %s returned a tree munsu cannot release: %w; nothing recorded; remove that tree by hand, and have %s place it at %s", t.ID, name, prov, err, prov, dest)
		}
	}
	return store.WriteYAML(t.seatDir(name, "seat.yaml"), s)
}

// clearLocks removes the tree's git lock files older than boot (§5 Recovery 4).
func clearLocks(gitDir string) error {
	boot, err := probe(1)
	if err != nil {
		return err
	}
	locks, _ := filepath.Glob(filepath.Join(gitDir, "*.lock"))
	for _, l := range locks {
		if fi, err := os.Lstat(l); err == nil && fi.ModTime().Before(boot.Start) {
			if err := store.RemoveAll(gitDir, l); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *Task) harnessSpawn(name string, s *Seat) harness.Spawn {
	_, r, _ := t.role(name)
	return harness.Spawn{Session: s.Session, Cwd: cmp.Or(s.Tree.Path, t.seatDir(name, "work")), Prompt: s.Prompt,
		CfgDir: t.seatDir(name, "cfg"), Resume: s.Resume, Isolate: r.Access != "write" || !r.ProjectConfig, RoleArgs: r.Args,
		Model: r.Model, Effort: r.Effort}
}

// resumeErr names the seat in a resume refusal and gives the fresh restart.
func (t *Task) resumeErr(name string, err error) error {
	if errors.Is(err, harness.ErrNoSession) {
		return fmt.Errorf("seat %s/%s: %w; start it fresh with munsu restart %s/%s --fresh", t.ID, name, err, t.ID, name)
	}
	return err
}

var envAllow = []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TERM", "LANG", "TZ"}

// seatEnv is the one core seat env (§6 exec-seat 2): the spawner hands it to spawn_wrap
// and seat_probe, and exec-seat execs with it.
func (t *Task) seatEnv(e Env, name string, s *Seat, a *harness.Adapter, sp harness.Spawn) (map[string]string, error) {
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, _ := strings.Cut(kv, "="); slices.Contains(envAllow, k) || strings.HasPrefix(k, "LC_") {
			env[k] = v
		}
	}
	proj := e.Config.Projects[t.Project]
	for _, k := range proj.CacheEnv {
		env[k] = e.Home.Path("cache", t.ID, name, k)
		if err := os.MkdirAll(env[k], 0o700); err != nil {
			return nil, err
		}
	}
	if slices.Contains(proj.CacheEnv, "GOMODCACHE") {
		home, _ := os.UserHomeDir()
		mc := cmp.Or(os.Getenv("GOMODCACHE"), filepath.Join(cmp.Or(os.Getenv("GOPATH"), filepath.Join(home, "go")), "pkg", "mod"))
		env["GOPROXY"] = "file://" + mc + "/cache/download," + cmp.Or(os.Getenv("GOPROXY"), "https://proxy.golang.org,direct")
		env["GOFLAGS"] = "-modcacherw"
	}
	ae, err := a.Env(sp)
	for k, v := range ae {
		env[k] = v
	}
	env["MUNSU_TASK"], env["MUNSU_SEAT"], env["MUNSU_GEN"] = t.ID, name, strconv.Itoa(s.Gen)
	env["MUNSU_BRIEF"], env["MUNSU_ROLE"] = t.seatDir(name, "brief.md"), filepath.Join(t.dir, "roles", s.Role+".md")
	if _, err := os.Lstat(env["MUNSU_BRIEF"]); errors.Is(err, fs.ErrNotExist) {
		env["MUNSU_BRIEF"] = filepath.Join(t.dir, "brief.md")
	} else if err != nil {
		return nil, err
	}
	env["MUNSU_BUSY"] = t.seatDir(name, "rw", "busy")
	env["TMPDIR"], env["TMUX_TMPDIR"] = s.Tmp, s.Tmp
	env["HERDR_SOCKET_PATH"] = filepath.Join(s.Tmp, "herdr.sock")
	env["GIT_CONFIG_NOSYSTEM"], env["GIT_CONFIG_GLOBAL"] = "1", t.seatDir(name, "gitconfig")
	if t.Layout.Roles[s.Role].Access == "write" {
		n, m := t.Identity(name)
		env["GIT_AUTHOR_NAME"], env["GIT_AUTHOR_EMAIL"], env["GIT_COMMITTER_NAME"], env["GIT_COMMITTER_EMAIL"] = n, m, n, m
	}
	env["PATH"] = store.FilteredPATH(env["PATH"], e.Roots())
	return env, err
}

// gitconfig writes the munsu-made gitconfig: the Human's identity and aliases, the
// credential.helper reset and gc.auto=0, then the spawn_wrap entries.
func (t *Task) gitconfig(e Env, name string, extra []plugin.KV) error {
	out, _ := e.Git("", nil).Run(context.Background(), "config", "--global", "--get-regexp", `^(user\.(name|email)|alias\..*)$`)
	var kv []plugin.KV
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, " "); ok {
			kv = append(kv, plugin.KV{Key: k, Value: v})
		}
	}
	kv = append(append(kv, plugin.KV{Key: "credential.helper"}, plugin.KV{Key: "gc.auto", Value: "0"}), extra...)
	path := t.seatDir(name, "gitconfig")
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, c := range kv {
		if _, err := e.Git("", nil).Run(context.Background(), "config", "--file", path, "--add", c.Key, c.Value); err != nil {
			return err
		}
	}
	return nil
}

// SpawnError is the failed spawn of one seat.
type SpawnError struct {
	Seat string
	Err  error
}

func (e *SpawnError) Error() string { return e.Err.Error() }
func (e *SpawnError) Unwrap() error { return e.Err }

func spawnErr(seat string, err error) error {
	if err == nil {
		return nil
	}
	return &SpawnError{seat, err}
}

// SpawnFailures lists the seat spawns inside err, however it joins or wraps them.
func SpawnFailures(err error) []*SpawnError {
	switch e := err.(type) {
	case *SpawnError:
		return []*SpawnError{e}
	case interface{ Unwrap() []error }:
		var out []*SpawnError
		for _, c := range e.Unwrap() {
			out = append(out, SpawnFailures(c)...)
		}
		return out
	case interface{ Unwrap() error }:
		return SpawnFailures(e.Unwrap())
	}
	return nil
}

// Unspawned lists the errors in err that are not a seat's failed spawn, each whole.
func Unspawned(err error) []error {
	switch e := err.(type) {
	case nil, *SpawnError:
		return nil
	case interface{ Unwrap() []error }:
		var out []error
		for _, c := range e.Unwrap() {
			out = append(out, Unspawned(c)...)
		}
		return out
	case interface{ Unwrap() error }:
		if len(SpawnFailures(e.Unwrap())) > 0 {
			return Unspawned(e.Unwrap())
		}
	}
	return []error{err}
}

// awaitIdent checks the ident exec-seat writes against the host's pane pid (§6). A seat
// whose process has already exited is the watcher's to report as an exit (§7). One whose pane
// died with no ident never ran its harness: exec-seat refused, and the pane's last screen, its
// wrapped lines joined where the host can, holds why, and is saved as the seat's last.txt, the
// screen ls reads. The pane, asked at most every panePoll, is read before the ident, so a seat
// that wrote one and then exited is not taken for one that never ran; an ident found is
// checked against a fresh ask.
func (t *Task) awaitIdent(host pane.Host, name string) error {
	var died bool
	var asked time.Time
	for end := time.Now().Add(identWait); ; time.Sleep(50 * time.Millisecond) {
		if time.Since(asked) >= panePoll {
			pid, err := host.PanePID(t.tag(name))
			died, asked = errors.Is(err, pane.ErrGone) || err == nil && pid == 0, time.Now()
		}
		if id, err := t.ident(name); err == nil {
			pid, err := host.PanePID(t.tag(name))
			if err == nil && pid != id.PID {
				err = fmt.Errorf("seat %s/%s: ident pid %d is not the pane pid %d", t.ID, name, id.PID, pid)
			}
			if err != nil {
				if _, perr := probe(id.PID); errors.Is(perr, pane.ErrNoProcess) {
					return nil
				}
			}
			return err
		}
		if died {
			read := host.Read
			if j, ok := host.(pane.JoinedReader); ok {
				read = j.ReadJoined
			}
			screen, err := read(t.tag(name), 200)
			if err != nil || len(screen) == 0 {
				return fmt.Errorf("seat %s/%s exited before it wrote its ident, and its pane closed with it, so munsu could not read why", t.ID, name)
			}
			store.WriteFile(t.seatDir(name, "last.txt"), []byte(strings.Join(screen, "\n")+"\n"), 0o600)
			ev := Evidence(screen)
			if ev == "" {
				return fmt.Errorf("seat %s/%s exited before it wrote its ident, and its screen is empty, so munsu could not read why", t.ID, name)
			}
			return fmt.Errorf("seat %s/%s exited before it wrote its ident:%s", t.ID, name, ev)
		}
		if time.Now().After(end) {
			return fmt.Errorf("seat %s/%s wrote no ident within %s; look with munsu attach %s/%s", t.ID, name, identWait, t.ID, name)
		}
	}
}

// ExecSeat is the hidden exec-seat (§6): refuse inside a fence, build the allowlisted env,
// apply the composed spawn_wrap, write ident, then exec the harness.
func ExecSeat(e Env, id, name string) error {
	os.Setenv("PATH", store.FilteredPATH(os.Getenv("PATH"), e.Roots()))
	f, err := os.OpenFile(e.Home.Path("watch.probe"), os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("exec-seat refuses to run inside a fence: cannot create %s: %w", e.Home.Path("watch.probe"), err)
	}
	f.Close()
	t, err := Load(e, id)
	if err != nil {
		return err
	}
	s, err := t.seat(name)
	if err != nil {
		return err
	}
	a, err := harness.Load(s.Harness, e.Home.Path("harnesses"))
	if err != nil {
		return err
	}
	sp := t.harnessSpawn(name, s)
	env, err := t.seatEnv(e, name, s, a, sp)
	if err != nil {
		return err
	}
	for k, v := range s.Wrap.Env {
		if _, core := env[k]; !core {
			env[k] = v
		}
	}
	argv, err := a.Argv(sp)
	if err != nil {
		return err
	}
	argv = append(slices.Clone(s.Wrap.Prefix), argv...)
	bin, err := exec.LookPath(argv[0])
	if err != nil {
		return fmt.Errorf("seat %s/%s cannot run %s, which is not an executable on the filtered PATH; install it, then run munsu restart %s/%s", t.ID, name, argv[0], t.ID, name)
	}
	me, err := probe(os.Getpid())
	if err != nil {
		return err
	}
	me.Program = a.Command[0]
	if err := store.WriteYAML(t.seatDir(name, "ident"), me); err != nil {
		return err
	}
	var list []string
	for k, v := range env {
		list = append(list, k+"="+v)
	}
	return execve(bin, argv, list)
}

// Kill closes the seat's pane, then ends what the seat started, which a seat that ignored its
// pane's hangup, or a member of its group that did, leaves running. The group is ended after
// the close: the close proves the pane's process by its identity, which a process killed
// first would no longer have.
func (t *Task) Kill(e Env, host pane.Host, name string) error {
	group, err := t.group(name)
	if err != nil {
		return fmt.Errorf("seat %s: %w", t.tag(name), err)
	}
	if err := t.closePane(e, host, name); err != nil {
		return err
	}
	if err := t.endGroup(name, group); err != nil {
		return fmt.Errorf("seat %s: %w", t.tag(name), err)
	}
	return nil
}

// closePane saves the screen and closes the seat's pane when its identity matches. A dead
// seat, or one that wrote no ident, only has a kept pane closed: an empty ident matches no
// live process, and a pane running another process is left open with a warning. An unknown
// one refuses.
func (t *Task) closePane(e Env, host pane.Host, name string) error {
	id, err := t.ident(name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	state := pane.Dead
	if err == nil {
		state = host.Alive(t.tag(name), id)
	}
	switch state {
	case pane.Dead:
		if err := host.Kill(t.tag(name), id); !errors.Is(err, pane.ErrMismatch) {
			return err
		}
		cmd, err := host.AttachCmd(t.tag(name))
		if err != nil {
			cmd = err.Error()
		}
		e.warn(fmt.Sprintf("seat %s: its pane runs a process that is not the seat's, so munsu left the pane open; close it by hand: %s", t.tag(name), cmd))
		return nil
	case pane.Unknown:
		return fmt.Errorf("seat %s/%s: identity unknown; nothing signalled or deleted", t.ID, name)
	}
	if lines, err := host.Read(t.tag(name), 200); err == nil {
		store.WriteFile(t.seatDir(name, "last.txt"), []byte(strings.Join(lines, "\n")+"\n"), 0o600)
	}
	return host.Kill(t.tag(name), id)
}

// killGroup ends every process of the process group led by pid.
var killGroup = func(pid int) error {
	if err := syscall.Kill(-pid, syscall.SIGKILL); !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

// proven reads the seat's ident and reports whether it proves the seat's pid is still the
// seat's process; a pid that is gone or held by another process proves nothing about its group.
func (t *Task) proven(name string) (pane.Ident, bool, error) {
	id, err := t.ident(name)
	if errors.Is(err, fs.ErrNotExist) {
		return id, false, nil
	}
	return id, err == nil && pane.Running(id, probe) == pane.Alive, err
}

// group snapshots the members of the seat's process group while its identity proves its pid.
func (t *Task) group(name string) ([]pane.Ident, error) {
	id, ok, err := t.proven(name)
	if !ok || err != nil {
		return nil, err
	}
	ps, err := procs()
	var g []pane.Ident
	for _, p := range ps {
		if p.PGID == id.PID {
			g = append(g, p.Ident)
		}
	}
	return g, err
}

// hangupWait bounds how long a closed seat's group gets to exit on the hangup.
var hangupWait = 3 * time.Second

// endGroup gives the seat's group hangupWait to exit on the hangup, then ends what is left,
// on the last read: the seat's process group while its identity proves it, or while a member
// of group, the snapshot taken before the close, keeps its start time and is still in the
// seat's group, an exec'd one included, since it keeps the seat's pid in use as a group id;
// then, by pid, each member that keeps its start time and name, one that left the group
// included. Missed: a member that left the group and exec'd, and a late fork whose group holds
// no member.
func (t *Task) endGroup(name string, group []pane.Ident) error {
	var id pane.Ident
	var ok, held bool
	var left []pane.Ident
	err := waitFor(hangupWait, 50*time.Millisecond, func() (bool, error) {
		var err error
		if id, ok, err = t.proven(name); err != nil {
			return false, err
		}
		held, left = false, nil
		if len(group) > 0 {
			ps, err := procs()
			if err != nil {
				return false, err
			}
			for _, m := range group {
				p, live := ps[m.PID]
				if !live || !p.Start.Equal(m.Start) {
					continue
				}
				// An ident gone since the snapshot reads pid 0, and kill(0) is munsu's own group.
				held = held || id.PID > 0 && p.PGID == id.PID
				if p.Program == m.Program {
					left = append(left, m)
				}
			}
		}
		return !ok && !held && len(left) == 0, nil
	})
	if err != nil && !errors.Is(err, errNotWithin) {
		return err
	}
	if ok || held {
		if err := killGroup(id.PID); err != nil {
			return err
		}
	}
	for _, m := range left {
		if err := syscall.Kill(m.PID, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
	}
	return nil
}
