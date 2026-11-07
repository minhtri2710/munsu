package task

import (
	"crypto/rand"
	_ "embed"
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

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/worktree"
)

//go:embed protocol.md
var protocol string

type Env struct {
	Home    store.Home
	Config  *config.Config
	Plugins *plugin.Host
	Host    func(name string) (pane.Host, error)
	// Task and Seat are the caller's MUNSU_TASK and MUNSU_SEAT; both are empty for the lead.
	Task, Seat string
	// Cwd is the caller's working directory, whose repo names the project of a command without one.
	Cwd string
	// Environ is the env munsu started with, its PATH filtered; every child env munsu builds
	// comes from it.
	Environ []string
	Warn    func(string)
	// Refused takes each refused plugin notice of a hook that ran for t; nil warns it. The watcher
	// logs it once per task and Class.
	Refused func(t *Task, r Routed)
	// Ancestry lists the caller's ancestor commands, nearest first; nil is proc.Ancestry.
	Ancestry func() ([]string, error)
	Sys      *Sys
}

// Sys is what munsu reaches past its home, the process table, signals, exec and the host's
// load, with the waits that bound them, and the hooks tests run inside a race window.
type Sys struct {
	probe     func(pid int) (proc.Ident, error)
	procs     func() (map[int]proc.Proc, error)
	execve    func(bin string, argv, env []string) error
	killGroup func(pid int) error
	loadAvg   func() (float64, error)
	// identWait bounds a spawn's wait for its ident, hangupWait how long closed seats' groups get
	// to exit on the hangup, cwdWait how long killed seats get to leave their trees, and
	// verifyWait and verifyTick a verify's checks.
	identWait, hangupWait, cwdWait, verifyWait, verifyTick time.Duration
	// beforeLock runs between lockFor's first walk and its flocks, beforeStart between Child's
	// existence check and Start's, beforeStartLock after a create's task flock and before its
	// start.lock, beforeStopLock between a stop's first load and its flocks, beforeClaim
	// between an inbox read and its claim, beforeApplyWait between pending's find of a
	// pending-apply record and its wait on that record's flock, beforeApplyLock between a retry's
	// look that its apply is pending and that record's flock, and beforeParentLock between a
	// stop's move and its flock of the parent for the stopped notice.
	beforeLock, beforeStart, beforeStartLock, beforeStopLock, beforeClaim, beforeApplyWait, beforeApplyLock, beforeParentLock func()
}

// OS is the real Sys.
func OS() *Sys {
	nop := func() {}
	return &Sys{probe: proc.Probe, procs: proc.Procs, execve: syscall.Exec, killGroup: killGroup, loadAvg: loadAvg,
		identWait: 10 * time.Second, hangupWait: 3 * time.Second, cwdWait: 5 * time.Second, verifyWait: 3 * time.Minute, verifyTick: 500 * time.Millisecond,
		beforeLock: nop, beforeStart: nop, beforeStartLock: nop, beforeStopLock: nop, beforeClaim: nop, beforeApplyWait: nop, beforeApplyLock: nop, beforeParentLock: nop}
}

func (e Env) getenv(k string) string {
	v, _ := store.LookupEnv(e.Environ, k)
	return v
}

func (e Env) warn(s string) {
	if e.Warn != nil {
		e.Warn(s)
	}
}

var verifyRE = regexp.MustCompile(`^verify-[0-9a-f]{8}$`)

// taskDir is tasks/<id>, or verify/task for a harness verify task, whose id form no task id
// can take, so stop, ls and the watcher never see it.
func (e Env) taskDir(id string) (string, error) {
	if verifyRE.MatchString(id) {
		return e.Home.Verify("task"), nil
	}
	return TaskDir(e.Home, id), checkID(id)
}

// treesDir holds the task's trees; a verify task keeps them in its verify dir.
func (t *Task) treesDir(e Env) string {
	if verifyRE.MatchString(t.ID) {
		return filepath.Join(filepath.Dir(t.dir), "trees")
	}
	return e.Home.Trees(t.ID)
}

// primary is the repo munsu runs git in for t: the configured primary, or for a harness
// verify the scratch repo, which must be a real dir inside the verify dir.
func (t *Task) primary(e Env) (string, error) {
	p := e.Config.Projects[t.Project].Path
	if !verifyRE.MatchString(t.ID) {
		return p, nil
	}
	if _, err := store.Inside(p, filepath.Dir(t.dir)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("the verify repo %w", err)
	}
	return p, nil
}

// gone names the project whose configured path no longer exists, and the fix.
func (t *Task) gone(e Env, err error) error {
	if errors.Is(err, worktree.ErrNoDir) {
		return &refusal{fmt.Sprintf("path %s of project %s does not exist", e.Config.Projects[t.Project].Path, t.Project), "fix it with " + EditConfig + ", then run the command again"}
	}
	return err
}

// configHost adds the config fix to a missing pane host that config.yaml chose; a task's
// recorded host cannot be changed there.
func configHost(err error) error {
	if errors.Is(err, pane.ErrNotInstalled) {
		return fmt.Errorf("%w, or set host with %s", err, EditConfig)
	}
	return err
}

// Git runs git in dir with e's env, its PATH filtered of relative entries and of entries under
// the seat-writable roots, and the strip variables (cache_env names) removed.
func (e Env) Git(dir string, strip []string) worktree.Git {
	path, _ := store.LookupEnv(e.Environ, "PATH")
	var env []string
	for _, kv := range e.Environ {
		name, _, _ := strings.Cut(kv, "=")
		if name != "PATH" && !slices.Contains(strip, name) {
			env = append(env, kv)
		}
	}
	return worktree.Git{Dir: dir, Env: append(env, "PATH="+store.FilteredPATH(path, e.Home.SeatRoots()))}
}

// Task is task.yaml. Lead is the lead's pane tag; a child task has Parent "<task>/<seat>" instead.
type Task struct {
	ID         string   `yaml:"id"`
	UUID       string   `yaml:"uuid"`
	Project    string   `yaml:"project"`
	Host       string   `yaml:"host"`
	BaseBranch string   `yaml:"base_branch"`
	BaseSha    string   `yaml:"base_sha"`
	Lead       string   `yaml:"lead,omitempty"`
	Parent     string   `yaml:"parent,omitempty"`
	Plugins    []string `yaml:"plugins"`
	// Harness is start's --harness when it gave a role its harness, so a rerun passes it again.
	Harness string `yaml:"harness,omitempty"`
	// Dynamic maps each spawned seat, retired ones included, to its spawn depth.
	Dynamic map[string]int `yaml:"dynamic,omitempty"`

	Layout *layout.Layout `yaml:"-"`
	dir    string
}

// Seat is the watcher-owned seats/<s>/seat.yaml.
type Seat struct {
	Role      string        `yaml:"role"`
	Harness   string        `yaml:"harness"`
	Provider  string        `yaml:"provider,omitempty"`
	Tree      worktree.Tree `yaml:"tree,omitempty"`
	Branch    string        `yaml:"branch,omitempty"`
	Session   string        `yaml:"session"`
	Resume    bool          `yaml:"resume"`
	Prompt    string        `yaml:"prompt"`
	Gen       int           `yaml:"gen"`
	Tmp       string        `yaml:"tmp"`
	Attention string        `yaml:"attention,omitempty"`
	// AttentionAt is when Attention was set: it keys the code's notice, and only progress after
	// it clears the code.
	AttentionAt time.Time `yaml:"attention_at,omitempty"`
	// AttentionHash is the sha256, in hex, of the visible screen Attention was set on; a
	// needs_input flag clears by screen only on screens that differ from it.
	AttentionHash string `yaml:"attention_hash,omitempty"`
	Retired       bool   `yaml:"retired,omitempty"`
	// Request is the uuid of the seat request that spawned it.
	Request string `yaml:"request,omitempty"`
}

// Caps are the capabilities of the seat's recorded provider.
func (s *Seat) Caps() worktree.Caps { return worktree.CapsOf(s.Provider) }

var (
	idRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,39}$`)
	// badID is a doubled or trailing separator, or a name git refuses in a ref.
	badID = regexp.MustCompile(`[.-][.-]|[.-]$|\.lock`)
)

func checkID(id string) error {
	if verifyRE.MatchString(id) {
		return fmt.Errorf("task id %s is reserved for munsu harness verify; pick another id, for example %s", id, suggest(id))
	}
	if idRE.MatchString(id) && !badID.MatchString(id) {
		return nil
	}
	return fmt.Errorf("task id %q is not valid; use 1-40 lowercase letters, digits, dots and hyphens, starting with a letter or digit, with no doubled, trailing or .lock separators, for example %s", id, suggest(id))
}

// ParentSeat splits t.Parent into the parent task id and seat. ok is false for a task with no
// parent and for a parent that is not a task id and a seat name, so no path is built from it.
func (t *Task) ParentSeat() (pid, ps string, ok bool) {
	pid, ps, ok = strings.Cut(t.Parent, "/")
	if !ok || checkID(pid) != nil || ps != "lead" && !layout.SeatRE.MatchString(ps) {
		return "", "", false
	}
	return pid, ps, true
}

// badParent refuses t's parent that ParentSeat does not split.
func (t *Task) badParent() *refusal {
	return &refusal{fmt.Sprintf("task %s: parent %q in its task.yaml is not <task>/<seat>", t.ID, t.Parent), "fix that line, or end the task with munsu stop " + t.ID}
}

// suggest turns id into one checkID accepts: any other character becomes a separator, a run of
// separators becomes its first, and the ends lose theirs.
func suggest(id string) string {
	var b strings.Builder
	sep := rune(0)
	for _, r := range strings.ToLower(id) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			if sep != 0 && b.Len() > 0 {
				b.WriteRune(sep)
			}
			sep = 0
			b.WriteRune(r)
		case sep == 0:
			sep = '-'
			if r == '.' {
				sep = '.'
			}
		}
	}
	s := strings.ReplaceAll(b.String(), ".lock", ".lk")
	s = strings.TrimRight(s[:min(len(s), 40)], ".-")
	if s == "" {
		return "task1"
	}
	if verifyRE.MatchString(s) {
		return strings.Replace(s, "-", ".", 1)
	}
	return s
}

// Load loads task id. A stray in its tasks/ entry is refused as start
// refuses it, naming doctor.
func Load(e Env, id string) (*Task, error) { return load(e, id, false) }

// loadLocked is Load for a caller that holds id's flock, so no start holds its dir and a dir
// without task.yaml is a stray.
func loadLocked(e Env, id string) (*Task, error) { return load(e, id, true) }

func load(e Env, id string, locked bool) (*Task, error) {
	dir, err := e.taskDir(id)
	if err != nil {
		return nil, err
	}
	t, err := loadAt(dir, id)
	if err != nil && dir == TaskDir(e.Home, id) && !IsTask(e.Home, id) && (locked || !Starting(e.Home, id)) {
		if _, lerr := os.Lstat(dir); lerr == nil {
			return nil, &refusal{dir + " is not a task", "munsu doctor names the step"}
		}
	}
	return t, err
}

// loadAt loads the task id from dir: tasks/<id>, or a tasks/.done record of it.
func loadAt(dir, id string) (*Task, error) {
	t := &Task{dir: dir}
	if err := store.ReadYAML(filepath.Join(t.dir, "task.yaml"), 1<<20, t); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, &store.NoTask{ID: id}
		}
		return nil, err
	}
	if t.ID != id {
		return nil, fmt.Errorf("no task %s: %s holds task %s; the seat that asked outlived its task, so end it", id, t.dir, t.ID)
	}
	data, err := store.ReadNoFollow(filepath.Join(t.dir, "layout.yaml"), 1<<20)
	if err == nil {
		t.Layout, err = layout.Parse(data)
	}
	return t, err
}

func (t *Task) save() error { return store.WriteYAML(filepath.Join(t.dir, "task.yaml"), t) }

func (t *Task) tag(seat string) string { return t.ID + "/" + seat }

// Answered is where the watcher keeps consumed hand-in or request p, in a seat's handin/ or
// req/, once it is answered: seats/<s>/answered/<handin|req>/<name>. A p left beside its answer
// is answered too.
func Answered(p string) string {
	dir, name := filepath.Split(p)
	seat, kind := filepath.Split(filepath.Clean(dir))
	return filepath.Join(seat, "answered", kind, name)
}

// RequestKind is a seat request's kind: key.
type RequestKind string

const (
	RequestSpawn  RequestKind = "spawn"
	RequestStart  RequestKind = "start"
	RequestManage RequestKind = "manage"
)

// ManageReq is a kind: manage request: one can_manage verb over a descendant.
type ManageReq struct {
	Kind    RequestKind `yaml:"kind"`
	Verb    string      `yaml:"verb"`
	Target  string      `yaml:"target"`
	Fresh   bool        `yaml:"fresh,omitempty"`
	Harness string      `yaml:"harness,omitempty"`
	Seat    string      `yaml:"seat,omitempty"`
	// DryRun, Discard and Children are the lead's: a seat's munsu writes them so the watcher
	// refuses them with the step to ask up.
	DryRun   bool   `yaml:"dry_run,omitempty"`
	Discard  bool   `yaml:"discard,omitempty"`
	Children string `yaml:"children,omitempty"`
}

// SpawnReq is a kind: spawn request: munsu spawn <id> <role> [-m T] in a seat.
type SpawnReq struct {
	Kind RequestKind `yaml:"kind"`
	ID   string      `yaml:"id"`
	Role string      `yaml:"role"`
	Text string      `yaml:"text,omitempty"`
}

// StartReq is a kind: start request: munsu start <id> --layout L -m T [--project P]
// [--harness H] in a can_start seat.
type StartReq struct {
	Kind    RequestKind `yaml:"kind"`
	ID      string      `yaml:"id"`
	Layout  string      `yaml:"layout"`
	Project string      `yaml:"project,omitempty"`
	Harness string      `yaml:"harness,omitempty"`
	Text    string      `yaml:"text,omitempty"`
	// BriefGiven is set when the seat passed -m or --brief, even an empty one.
	BriefGiven bool `yaml:"brief_given,omitempty"`
	// DryRun is the lead's, as ManageReq's is.
	DryRun bool `yaml:"dry_run,omitempty"`
}

// PaneGone, ExitedOwn and RunsOther are why a seat stopped: its pane is gone, the host kept it
// after the seat exited, or the seat's process still runs but as another program.
const (
	PaneGone  = "its pane is gone"
	ExitedOwn = "it exited on its own"
	RunsOther = "its process runs another program, not the adapter's command"
)

// CommandRule is the step for a seat whose process runs another program.
const CommandRule = "an adapter's command must stay the program in the pane: a wrapper runs the harness as its child, never execs it"

// RestartCloses is what Restart does for a seat whose process runs another program in its pane.
const RestartCloses = "which closes its open pane and starts the seat again"

// RestartStep is step, which restarts seat, as the seat's process stands:
// while the seat's pane still holds its pid, which runs another program, Restart closes that
// pane, so step says so; once no pane holds that pid, munsu never signals it, so step names it
// to be ended first.
func (e Env) RestartStep(t *Task, seat, step string) string {
	id, ierr := t.ident(seat)
	host, herr := e.Host(t.Host)
	st, serr := t.seat(seat)
	if ierr != nil || herr != nil || serr != nil {
		return step
	}
	left, open := e.left(t, host, seat, id)
	switch {
	case open && e.DeadWhy(t, seat, st.Gen, id) == RunsOther:
		return step + ", " + RestartCloses
	case left != "":
		s := left + ", then " + strings.ToLower(step[:1]) + step[1:]
		if step[:1] != strings.ToLower(step[:1]) {
			s = strings.ToUpper(s[:1]) + s[1:]
		}
		return s
	}
	return step
}

// left names seat's recorded pid while it keeps its start time as another program, as after an
// exec, and no pane under the seat's tag holds it: it runs on in the seat's tree, outside
// munsu's sight, and is never signalled. It is "" otherwise. open is whether the seat's pane
// holds that pid.
func (e Env) left(t *Task, host pane.Host, seat string, id proc.Ident) (string, bool) {
	pid, err := host.PanePID(t.tag(seat), id)
	open := err == nil && pid == id.PID
	r := proc.Replaced(id, e.Sys.probe)
	if open || r == "" || err != nil && !errors.Is(err, pane.ErrGone) {
		return "", open
	}
	return fmt.Sprintf("the seat's %s, in its tree with its pane gone, outside munsu's sight; munsu never signals it, so end it with kill %d", r, id.PID), false
}

// ExitWhy is the reason the watcher's first read of seat's dead pane kept for generation gen in
// seats/<seat>/exit, "" before one.
func (t *Task) ExitWhy(seat string, gen int) string {
	data, _ := store.ReadNoFollow(t.SeatDir(seat).Exit(), 256)
	g, why, _ := strings.Cut(strings.TrimSuffix(string(data), "\n"), " ")
	if g != strconv.Itoa(gen) || !slices.Contains([]string{PaneGone, ExitedOwn, RunsOther}, why) {
		return ""
	}
	return why
}

// DeadWhy is why seat's dead generation gen stopped: the reason the watcher kept, else
// RunsOther while its process id still runs as another program, else "".
func (e Env) DeadWhy(t *Task, seat string, gen int, id proc.Ident) string {
	if why := t.ExitWhy(seat, gen); why != "" || proc.Replaced(id, e.Sys.probe) == "" {
		return why
	}
	return RunsOther
}

func (t *Task) role(seat string) (string, layout.Role, error) {
	name, err := t.Layout.SeatRole(seat)
	return name, t.Layout.Roles[name], err
}

func (t *Task) seat(name string) (*Seat, error) {
	s := &Seat{}
	return s, store.ReadYAML(t.SeatDir(name).SeatYAML(), 1<<20, s)
}

func (t *Task) ident(seat string) (proc.Ident, error) {
	var id proc.Ident
	return id, store.ReadYAML(t.SeatDir(seat).Ident(), 1<<20, &id)
}

// Round is one review round; Outcome is RoundOpen while it is open.
type Round struct {
	N       int
	Sha     string
	Outcome Outcome
}

// Rounds parses the round file: "n sha open" opens round n, and the first "n sha OUTCOME"
// line after it ends it.
func (t *Task) Rounds() ([]Round, error) {
	// A task not yet written, as a dry run's, has no dir and no round file.
	if t.dir == "" {
		return nil, nil
	}
	data, err := os.ReadFile(filepath.Join(t.dir, "round"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var rs []Round
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 {
			continue
		}
		n, _ := strconv.Atoi(f[0])
		switch out := Outcome(f[2]); {
		case out == RoundOpen && n == len(rs)+1:
			rs = append(rs, Round{n, f[1], RoundOpen})
		case n >= 1 && n <= len(rs) && rs[n-1].Outcome == RoundOpen && out != RoundOpen:
			rs[n-1].Outcome = out
		}
	}
	return rs, err
}

// CurrentRound is the open round, if there is one.
func (t *Task) CurrentRound() (Round, bool) {
	rs, _ := t.Rounds()
	if len(rs) == 0 || rs[len(rs)-1].Outcome != RoundOpen {
		return Round{}, false
	}
	return rs[len(rs)-1], true
}

// ReaderDone reports whether reader seat is past its turn, so the watcher no longer checks it:
// it has a verdict or is not in the open round.
func (t *Task) ReaderDone(seat string) bool {
	if t.voted(seat) {
		return true
	}
	_, ok := t.readerRound(seat)
	return !ok
}

// readerRound is the open round, if reader seat belongs to it.
func (t *Task) readerRound(seat string) (Round, bool) {
	r, ok := t.CurrentRound()
	return r, ok && strings.HasSuffix(seat, fmt.Sprintf(".r%d", r.N))
}

func (t *Task) Readers(n int) []string {
	var s []string
	for _, name := range slices.Sorted(maps.Keys(t.Layout.Roles)) {
		for i := 1; i <= t.Layout.Roles[name].Count && t.Layout.Roles[name].Access == "read"; i++ {
			s = append(s, fmt.Sprintf("%s-%d.r%d", name, i, n))
		}
	}
	return s
}

// seats is the recovery seat set: the layout's seats, the dynamic seats and the open round's
// readers.
func (t *Task) seats() []string {
	s := append(t.Layout.Seats(), slices.Sorted(maps.Keys(t.Dynamic))...)
	if r, ok := t.CurrentRound(); ok {
		s = append(s, t.Readers(r.N)...)
	}
	return s
}

// Spawns lists the task's seats as start sees them: the recovery set, plus a council's first
// readers while it has no round, as convene opens one. A resume skips the live and finished ones.
func (t *Task) Spawns() []string {
	s := t.seats()
	if rs, _ := t.Rounds(); len(rs) == 0 && t.Layout.Council {
		s = append(s, t.Readers(1)...)
	}
	return s
}

// kids lists t's live children; with seat set, only that seat's.
func (t *Task) kids(e Env, seat string) ([]*Task, error) {
	ts, err := List(e)
	var out []*Task
	for _, c := range ts {
		if p, s, _ := strings.Cut(c.Parent, "/"); p == t.ID && (seat == "" || s == seat) {
			out = append(out, c)
		}
	}
	return out, err
}

// ancestors returns t and its parents up to the root, or up to the child of task top. A parent
// that is not <task>/<seat> is refused.
func (t *Task) ancestors(e Env, top string) ([]*Task, error) {
	chain := []*Task{t}
	for range 32 {
		if t.Parent == "" {
			return chain, nil
		}
		id, _, ok := t.ParentSeat()
		if !ok {
			return nil, t.badParent()
		}
		if id == top {
			return chain, nil
		}
		var err error
		if t, err = Load(e, id); err != nil {
			return nil, err
		}
		chain = append(chain, t)
	}
	return nil, fmt.Errorf("task %s: the parent chain is over 32 links", chain[0].ID)
}

// ErrNotDescendant matches lockFor's refusal of an id that, under the flocks, is not a live
// task descending from the seat.
var ErrNotDescendant = errors.New("not a live descendant")

type notDescendant struct{ error }

func (notDescendant) Is(target error) bool { return target == ErrNotDescendant }

func (n notDescendant) Unwrap() error { return n.error }

// lockFor flocks task id for the action of a seat's manage request, by "<task>/<seat>", or of
// the lead's own command when by is "". A managed action flocks every live task from by's task
// down to id, which retiring that seat and reparenting a child take, and acts only while the
// seat is not retired and the chain it re-reads under the flocks is the one it flocked. rec is
// the tasks/.done record of a stopped id, whose parent links it reads, or "" for a live id.
func lockFor(e Env, id, by, rec string) (*store.Lock, error) {
	if by == "" {
		return store.LockTasks(e.Home, []string{id})
	}
	pid, seat, _ := strings.Cut(by, "/")
	// chain is by's task, then id and its ancestors below it, root first and a stopped id left
	// out; nil when id does not descend from by or a link cannot be read.
	chain := func() ([]string, error) {
		t, err := Load(e, id)
		if rec != "" {
			t, err = loadAt(rec, id)
		}
		if err != nil {
			return nil, err
		}
		a, err := t.ancestors(e, pid)
		if err != nil || a[len(a)-1].Parent != by {
			return nil, nil
		}
		ids := []string{pid}
		for _, k := range slices.Backward(a) {
			if k.ID != id || rec == "" {
				ids = append(ids, k.ID)
			}
		}
		return ids, nil
	}
	held, _ := chain()
	if held == nil {
		held = []string{pid}
	}
	e.Sys.beforeLock()
	lk, err := store.LockTasks(e.Home, held)
	if err != nil {
		return nil, err
	}
	now, err := chain()
	s := &Seat{}
	switch {
	case store.ReadYAML(SeatAt(TaskDir(e.Home, pid), seat).SeatYAML(), 1<<20, s) == nil && s.Retired:
		err = ErrRetired
	case err != nil:
		err = notDescendant{err}
	case !slices.Equal(now, held):
		err = notDescendant{fmt.Errorf("task %s does not descend from %s", id, by)}
	}
	if err != nil {
		lk.Unlock()
		return nil, err
	}
	return lk, nil
}

// Descends reports whether task id's parent links reach exactly seat ("<task>/<seat>").
func Descends(e Env, id, seat string) bool {
	t, err := Load(e, id)
	if err != nil {
		return false
	}
	chain, _ := t.ancestors(e, "")
	return slices.ContainsFunc(chain, func(a *Task) bool { return a.Parent == seat })
}

func NewUUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
