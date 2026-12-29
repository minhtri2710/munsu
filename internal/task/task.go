package task

import (
	"cmp"
	"context"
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
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/worktree"
)

//go:embed protocol.md
var protocol string

// TaskEnv and SeatEnv name the env vars spawn sets in a seat: its task id and seat name.
const (
	TaskEnv = "MUNSU_TASK"
	SeatEnv = "MUNSU_SEAT"
)

type Env struct {
	Home    store.Home
	Config  *config.Config
	Plugins *plugin.Host
	Host    func(name string) (pane.Host, error)
	// Task and Seat are the caller's MUNSU_TASK and MUNSU_SEAT; both are empty for the lead.
	Task, Seat string
	// Chat is the chat whose agent calls, which leads what it starts; "" for any other caller.
	Chat string
	// Run is the uuid of the task run a review or dismissal was read from, which refuses another
	// run of that id. It is empty from the CLI, MCP and the watcher, which act on the live one.
	Run string
	// Cwd is the caller's working directory, whose repo names the project of a command without one.
	Cwd string
	// Environ is the env munsu started with, its PATH filtered; every child env munsu builds
	// comes from it.
	Environ []string
	Warn    func(string)
	// Refused takes each refused plugin notice of a hook that ran for t; nil warns it. The watcher
	// logs it once per task and Class.
	Refused func(t *Task, r Routed)
	// RunHead reads where formula run's branch stands; nil when this process reads no runs.
	RunHead func(e Env, run string) (RunHead, error)
	// StepNeeds is what the steps a task of formula run workflow, <run>/<step>, needs handed on
	// to it: a block for the end of its brief, and where each part came from; nil when this
	// process reads no runs.
	StepNeeds func(ctx context.Context, e Env, workflow string) (string, []HandedOn, error)
	Sys       *Sys
}

// Sys is what munsu reaches past its home, the process table, signals, exec and the host's
// load, with the waits that bound them, and the hooks tests run inside a race window.
type Sys struct {
	probe  func(pid int) (proc.Ident, error)
	procs  func() (map[int]proc.Proc, error)
	execve func(bin string, argv, env []string) error
	// kill signals pid, or the process group -pid.
	kill    func(pid int, sig syscall.Signal) error
	pgid    func(pid int) (int, error)
	loadAvg func() (float64, error)
	// now and sleep are the clock every wait reads and paces itself by.
	now   func() time.Time
	sleep func(time.Duration)
	// Ancestry lists the caller's ancestor commands, nearest first.
	Ancestry func() ([]string, error)
	// identWait and identTick bound and pace a spawn's wait for its ident, hangupWait how long
	// closed seats' groups get to exit on the hangup, cwdWait and cwdTick how long killed seats get
	// to leave their trees, and verifyWait and verifyTick a verify's checks.
	identWait, identTick, hangupWait, cwdWait, cwdTick, verifyWait, verifyTick time.Duration
	// rewindWait bounds a rewind's cut command, and its wait for a harness to write the copy it
	// was launched with.
	rewindWait time.Duration
	// adoptGap parts the two screen reads that find a pane munsu adopt takes over idle.
	adoptGap time.Duration

	hook func(point)
}

// point is a race window, where Sys.hook runs.
type point int

const (
	// beforeLock is between lockFor's first walk and its flocks.
	beforeLock point = iota
	// beforeStart is between Child's existence check and Start's.
	beforeStart
	// beforeHeldLook is between isStray's look for task.yaml and its look for a holder.
	beforeHeldLook
	// betweenCreatingLooks is between creating's look at the staged dirs and its look at tasks/<id>.
	betweenCreatingLooks
	// afterStartDir is right after makeStartDir's rename puts a start's dir at tasks/<id>.
	afterStartDir
	// beforeSeatClaim is after a create's task flock and before it claims its seats.
	beforeSeatClaim
	// beforeStopLock is between a stop's first load and its flocks.
	beforeStopLock
	// beforeClaim is between an inbox read and its claim.
	beforeClaim
	// beforeApplyWait is between pending's find of a pending-apply record and its wait on that
	// record's flock.
	beforeApplyWait
	// beforeApplyLock is between a retry's look that its apply is pending and that record's flock.
	beforeApplyLock
	// beforeParentLock is between a stop's move and its flock of the parent for the stopped
	// notice.
	beforeParentLock
	// beforeEntryWrite is between the mkdir of an index entry's dir and the entry's write.
	beforeEntryWrite
	// beforeUnindex is before each index entry removeDoneIndex removes.
	beforeUnindex
	// beforeDropEntry is between dropDone's look that a record needs no entry and its removal.
	beforeDropEntry
	// beforeRecordLock is between an ack's open of a record's dir and its flock.
	beforeRecordLock
)

// HandedOn is one needed step of a formula run as a later step's brief was given it: its state
// then, the hand-in that was reviewed and the commit that holds it in the run's branch, both ""
// for a step that handed nothing in.
type HandedOn struct {
	Step  string `yaml:"step" json:"step"`
	State string `yaml:"state" json:"state"`
	Sha   string `yaml:"sha,omitempty" json:"sha,omitempty"`
	Merge string `yaml:"merge,omitempty" json:"merge,omitempty"`
}

// RunHead is a formula run's branch and the commit the run recorded there: the branch in git is a
// copy a seat can move. Next is the merge the watcher is moving it to, "" for none.
type RunHead struct{ Branch, Sha, Next, Base string }

// runHead is where the branch of t's formula run stands.
func (t *Task) runHead(e Env) (RunHead, error) {
	run, _, _ := strings.Cut(t.Workflow, "/")
	if e.RunHead == nil {
		return RunHead{}, &refusal.Refusal{Why: fmt.Sprintf("task %s is a step of formula run %s, which this munsu cannot read", t.ID, run), Step: "run the command from munsu itself"}
	}
	return e.RunHead(e, run)
}

func OS() *Sys {
	return &Sys{probe: proc.Probe, procs: proc.Procs, execve: proc.Exec, kill: syscall.Kill, pgid: syscall.Getpgid, loadAvg: proc.LoadAvg, Ancestry: proc.Ancestry,
		now: time.Now, sleep: time.Sleep,
		identWait: 10 * time.Second, identTick: 50 * time.Millisecond, hangupWait: 3 * time.Second, cwdWait: 5 * time.Second, cwdTick: 100 * time.Millisecond, verifyWait: 3 * time.Minute, verifyTick: 500 * time.Millisecond, adoptGap: harness.ScreenClear, rewindWait: time.Minute,
		hook: func(point) {}}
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

// event appends ev to dir's journal, stamped by e's clock; a journal that cannot be written is
// warned of and changes nothing else.
func (e Env) event(dir taskdir.Dir, ev taskdir.Event) {
	ev.Time = e.Sys.now()
	if _, err := dir.AppendEvent(ev); err != nil {
		e.warn(fmt.Sprintf("event %s: %v", ev.Kind, err))
	}
}

var verifyRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^verify-[0-9a-f]{8}$`) })

// verifyID is whether id has the form of a harness verify task's id, which no task id can take.
func verifyID(id string) bool { return verifyRE().MatchString(id) }

// place is where a task lives: dir, its task dir, tasks/<id> or the tasks/.done record a stop
// moved it to; trees, the dir its trees go in; and vdir, for a harness verify task only, the
// verify dir that holds both and the scratch repo standing in for the primary. A verify task
// has no lead inbox, so whoever ran the command gets its notices.
type place struct {
	dir   taskdir.Dir
	trees string
	vdir  string
}

// placeOf is where task id lives: tasks/<id>, or verify/task for a harness verify task, whose
// id form no task id can take, so stop, ls and the watcher never see it.
func placeOf(h store.Home, id string) place {
	if verifyID(id) {
		return place{taskdir.Dir(h.Verify("task")), h.Verify("trees"), h.Verify()}
	}
	return place{taskdir.Dir(h.Tasks(id)), h.Trees(id), ""}
}

func (p place) repo() string { return filepath.Join(p.vdir, "repo") }

func (e Env) place(id string) (place, error) {
	p := placeOf(e.Home, id)
	if p.vdir != "" {
		return p, nil
	}
	return p, ValidateID(id)
}

// primary is the repo munsu runs git in for t: the configured primary, or for a harness
// verify the scratch repo, which must be a real dir inside the verify dir.
func (t *Task) primary(e Env) (string, error) {
	p := e.Config.Projects[t.Project].Path
	if t.vdir == "" {
		return p, nil
	}
	if _, err := store.Inside(p, t.vdir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("the verify repo %w", err)
	}
	return p, nil
}

const noPathStep = "fix it with " + EditConfig

func noPath(path, project string) string {
	return fmt.Sprintf("path %s of project %s does not exist", path, project)
}

func (t *Task) gone(e Env, err error) error {
	if errors.Is(err, worktree.ErrNoDir) {
		return &refusal.Refusal{Why: noPath(e.Config.Projects[t.Project].Path, t.Project), Step: noPathStep + ", then run the command again"}
	}
	if errors.Is(err, worktree.ErrNotRepo) {
		return &refusal.Refusal{Why: fmt.Sprintf("path %s of project %s is not a git repository", e.Config.Projects[t.Project].Path, t.Project), Step: "fix it with " + EditConfig + ", or run git init there, then run the command again"}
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

// treeGit is Git in the tree at dir of a seat of project.
func (e Env) treeGit(project, dir string) worktree.Git {
	p := e.Config.Projects[project]
	g := e.Git(dir, p.CacheEnv)
	g.Local = p.CopyIgnored
	return g
}

// Copied reads the files project's copy_ignored names, for a tree of it at sha.
func (e Env) Copied(ctx context.Context, project, sha string) ([]worktree.Local, error) {
	p := e.Config.Projects[project]
	ls, err := worktree.ReadLocal(ctx, e.Git(p.Path, p.CacheEnv), sha, p.CopyIgnored)
	if err != nil {
		return nil, refusal.Lead(fmt.Sprintf("copy_ignored of project %s names a file munsu cannot copy from %s: ", project, p.Path), err,
			fmt.Sprintf("make it a file git ignores there, or take it out of projects.%s.copy_ignored with %s", project, EditConfig))
	}
	return ls, nil
}

// AgentEnv is e's environment for an agent munsu runs in a project beside its seats: its git starts
// no maintenance there.
func (e Env) AgentEnv() []string {
	set, _ := store.LookupEnv(e.Environ, worktree.ConfigEnv)
	env := slices.DeleteFunc(slices.Clone(e.Environ), func(kv string) bool { return strings.HasPrefix(kv, worktree.ConfigEnv+"=") })
	return append(env, worktree.ConfigEnv+"="+strings.TrimSpace(set+" '"+worktree.NoMaintenance+"'"))
}

// Task is task.yaml. Lead is the lead's pane address; a child task has Parent "<task>/<seat>"
// instead.
type Task struct {
	ID         string    `yaml:"id"`
	UUID       string    `yaml:"uuid"`
	Project    string    `yaml:"project"`
	Host       string    `yaml:"host"`
	BaseBranch string    `yaml:"base_branch"`
	BaseSha    string    `yaml:"base_sha"`
	Lead       pane.Addr `yaml:"lead,omitempty"`
	Parent     string    `yaml:"parent,omitempty"`
	Plugins    []string  `yaml:"plugins"`
	// Harness is start's --harness when it gave a role its harness, so a rerun passes it again.
	Harness string `yaml:"harness,omitempty"`
	// Profile is the config profile its write roles were started with.
	Profile string `yaml:"profile,omitempty"`
	// Dynamic maps each spawned seat, retired ones included, to its spawn depth.
	Dynamic map[string]int `yaml:"dynamic,omitempty"`
	// Workflow is the formula run and step, <run>/<step>, this task is an attempt of: it starts from
	// the run's branch and munsu merges it there.
	Workflow string `yaml:"workflow,omitempty"`
	// Handed is what the steps this one needs handed on to its brief when it started.
	Handed []HandedOn `yaml:"handed,omitempty"`
	// BudgetRun is the formula run a task a step started counts its spend to.
	BudgetRun string `yaml:"budget_run,omitempty"`
	// MoreRounds are the hand-ins the lead allowed one more review round on, past max_rounds.
	MoreRounds []string `yaml:"more_rounds,omitempty"`
	// Admitted binds a headless launch reservation to one seat generation.
	Admitted map[string]int `yaml:"admitted,omitempty"`

	Layout *layout.Layout `yaml:"-"`
	Queued *QueueItem     `yaml:"-"`
	// Resumed is what the resume that returned this Task did to each seat; nil for any other start.
	Resumed []SeatResume `yaml:"-"`
	place   `yaml:"-"`
	// claims holds the marker of each seat a claim of this Task has not released.
	claims map[string]*os.File
	// cut is the turn a restart found its seat in before it killed it.
	cut map[string]openTurn
}

var (
	idRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,39}$`) })
	// badID is a doubled or trailing separator, or a name git refuses in a ref.
	badID = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`[.-][.-]|[.-]$|\.lock`) })
)

func ValidateID(id string) error {
	if verifyID(id) {
		return &refusal.Refusal{Why: "task id " + id + " is reserved for munsu harness verify", Step: "pick another id, for example " + suggest(id)}
	}
	if idRE().MatchString(id) && !badID().MatchString(id) {
		return nil
	}
	return &refusal.Refusal{Why: fmt.Sprintf("task id %q is not valid", id), Step: "use 1-40 lowercase letters, digits, dots and hyphens, starting with a letter or digit, with no doubled, trailing or .lock separators, for example " + suggest(id)}
}

// parentSeat splits t.Parent into the parent task id and seat. ok is false for a task with no
// parent and for a parent that is not a task id and a seat name, so no path is built from it.
func (t *Task) parentSeat() (pid, ps string, ok bool) {
	pid, ps, ok = strings.Cut(t.Parent, "/")
	if _, seat := taskdir.ParseName(ps); !ok || ValidateID(pid) != nil || ps != taskdir.Lead && !seat {
		return "", "", false
	}
	return pid, ps, true
}

func (t *Task) badParent() *refusal.Refusal {
	return &refusal.Refusal{Why: fmt.Sprintf("task %s: parent %q in its task.yaml is not <task>/<seat>", t.ID, t.Parent), Step: "fix that line, or end the task with munsu stop " + t.ID}
}

// suggest turns id into one ValidateID accepts.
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
	if verifyID(s) {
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
	p, err := e.place(id)
	if err != nil {
		return nil, err
	}
	t, err := loadAt(p, id)
	if err == nil || p.vdir != "" {
		return t, err
	}
	stray := locked && !IsTask(e.Home, id)
	if !locked {
		var serr error
		if stray, serr = isStray(e, id); serr != nil {
			return nil, serr
		}
	}
	if _, lerr := os.Lstat(string(p.dir)); lerr == nil && stray {
		return nil, &refusal.Refusal{Why: string(p.dir) + " is not a task", Step: "munsu doctor names the step"}
	}
	// A start may have written the task since the read that found none.
	if errors.As(err, new(*store.NoTask)) && IsTask(e.Home, id) {
		return loadAt(p, id)
	}
	return t, err
}

func loadAt(p place, id string) (*Task, error) {
	t := &Task{place: p}
	if err := store.ReadYAML(t.dir.TaskYAML(), 1<<20, t); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, store.Missing(id)
		}
		if pe := (*store.ParseError)(nil); errors.As(err, &pe) {
			return nil, &refusal.Refusal{Why: pe.Path + " does not parse: " + pe.Err.Error(), Step: recordStep(err, string(t.dir)), Cause: pe}
		}
		return nil, err
	}
	if t.ID != id {
		return nil, &refusal.Refusal{Why: fmt.Sprintf("no task %s: %s holds task %s", id, t.dir, t.ID), Step: "if a seat asked, it outlived its task, so end it; otherwise " + recordStep(idMismatch{t.ID}, string(t.dir)), Cause: idMismatch{t.ID}}
	}
	data, err := store.ReadNoFollow(t.dir.LayoutYAML(), 1<<20)
	if err == nil {
		t.Layout, err = layout.Parse(data)
	}
	if err != nil {
		err = layoutError{err}
	}
	return t, err
}

// idMismatch is a task.yaml that holds task Held, in a dir of another name.
type idMismatch struct{ Held string }

func (e idMismatch) Error() string { return "task.yaml holds task " + e.Held }

// layoutError is a layout.yaml that cannot be read or parsed; its text is the cause's.
type layoutError struct{ error }

func (e layoutError) Unwrap() error { return e.error }

// recordStep is the step for the tasks/ dir whose record failed to load with err. munsu never
// edits or moves the record, and a live task's seats run untracked once it is out of tasks/, so
// moving it is the step only when no seat runs.
func recordStep(err error, dir string) string {
	away := fmt.Sprintf("only if its seats no longer run, move %s out of %s", dir, filepath.Dir(dir))
	switch pe, le, im := (*store.ParseError)(nil), (layoutError{}), (idMismatch{}); {
	case errors.As(err, &im):
		tasks := filepath.Dir(dir)
		switch _, serr := os.Lstat(filepath.Join(tasks, im.Held)); {
		case ValidateID(im.Held) != nil:
			return away
		case serr == nil:
			return fmt.Sprintf("it is a copy of task %s, whose own record stays; move %s out of %s", im.Held, dir, tasks)
		}
		return fmt.Sprintf("if it is task %s's own record, rename it to %s; otherwise %s", im.Held, filepath.Join(tasks, im.Held), away)
	case errors.As(err, &le):
		return fmt.Sprintf("fix or restore %s; %s", filepath.Join(dir, "layout.yaml"), away)
	case errors.As(err, &pe):
		return fmt.Sprintf("fix or restore %s; %s", filepath.Join(dir, "task.yaml"), away)
	}
	return fmt.Sprintf("fix what keeps munsu from reading %s, then run the command again", dir)
}

// DirOf is the dir Load reads task id from.
func DirOf(h store.Home, id string) taskdir.Dir { return placeOf(h, id).dir }

// Clone is a copy of t a caller may change without changing t: its maps, plugins and layout are
// its own, and it holds no claim of t's.
func (t *Task) Clone() *Task {
	c := *t
	c.Admitted = maps.Clone(t.Admitted)
	c.Plugins, c.Dynamic, c.claims = slices.Clone(t.Plugins), maps.Clone(t.Dynamic), nil
	if t.Layout != nil {
		l := *t.Layout
		l.Roles = maps.Clone(l.Roles)
		c.Layout = &l
	}
	return &c
}

func (t *Task) save() error { return t.dir.WriteYAML(t.dir.TaskYAML(), t) }

func (t *Task) tag(seat string) string { return t.ID + "/" + seat }

func (t *Task) addr(seat string) pane.Addr { return pane.SeatAddr(t.tag(seat)) }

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
	host, herr := e.PaneHost(t, t.InPane(seat))
	st, serr := t.seat(seat)
	if ierr != nil || herr != nil || serr != nil {
		return step
	}
	why, werr := e.deadWhy(t, seat, st.Gen, id)
	if werr != nil {
		return step
	}
	left, open := e.left(t, host, seat, id)
	switch {
	case open && why == taskdir.RunsOther:
		return step + ", " + RestartCloses
	case left != nil:
		s := left.String() + ", then " + strings.ToLower(step[:1]) + step[1:]
		if step[:1] != strings.ToLower(step[:1]) {
			s = strings.ToUpper(s[:1]) + s[1:]
		}
		return s
	}
	return step
}

// leftover is a seat's recorded process that runs on as another program with its pane gone: why
// munsu leaves it, and the step that ends it.
type leftover struct{ why, step string }

func (l *leftover) String() string { return l.why + ", so " + l.step }

// notLeft refuses to start seat again while its old process is left running, which a second one
// would share its tree with, and which no kill proves the seat's (proof). An ident it cannot read
// is refused where the seat is spawned.
func (e Env) notLeft(t *Task, host pane.Host, seat string) error {
	id, err := t.ident(seat)
	if err != nil {
		return nil
	}
	left, _ := e.left(t, host, seat, id)
	if left == nil {
		return nil
	}
	if _, ends, _ := t.proof(e, host, seat); !ends {
		return &refusal.Refusal{Why: "seat " + t.tag(seat) + " is not started again: " + left.why, Step: left.step + ", then try again"}
	}
	return nil
}

// left names seat's recorded pid while it keeps its start time as another program, as after an
// exec, and no pane under the seat's tag holds it: it runs on in the seat's tree, outside
// munsu's sight, and is never signalled. It is nil otherwise, as for a headless seat, which has
// no pane and whose run is its process whatever it execs. open is whether the seat's pane holds
// that pid.
func (e Env) left(t *Task, host pane.Host, seat string, id proc.Ident) (*leftover, bool) {
	if t.Headless(seat) {
		return nil, false
	}
	pid, err := host.PanePID(t.addr(seat), id)
	open := err == nil && pid == id.PID
	r := proc.Replaced(id, e.Sys.probe)
	if open || r == "" || err != nil && !errors.Is(err, pane.ErrGone) {
		return nil, open
	}
	return &leftover{fmt.Sprintf("the seat's %s, in its tree with its pane gone, outside munsu's sight; munsu never signals it", r), fmt.Sprintf("end it with kill %d", id.PID)}, false
}

// deadWhy is why seat stopped in generation gen: the reason kept, else RunsOther while its pid
// runs another program, else "". A kept reason that cannot be read wins over the pid, so it is
// "" with err.
func (e Env) deadWhy(t *Task, seat string, gen int, id proc.Ident) (string, error) {
	why, err := t.SeatDir(seat).ExitWhy(gen)
	if why != "" || err != nil || proc.Replaced(id, e.Sys.probe) == "" {
		return why, err
	}
	return taskdir.RunsOther, nil
}

func (t *Task) role(seat string) (string, layout.Role, error) {
	name, err := t.Layout.SeatRole(seat)
	if err != nil {
		err = cmp.Or(t.notLaunched(seat), err)
	}
	return name, t.Layout.Roles[name], err
}

func (t *Task) SeatDir(seat string) taskdir.SeatDir { return t.dir.Seat(seat) }

func (t *Task) seat(name string) (*taskdir.Seat, error) { return t.SeatDir(name).Seat() }

func (t *Task) ident(seat string) (proc.Ident, error) { return t.SeatDir(seat).ReadIdent() }

// CurrentRound is the open round, if the latest round is open; err is why the round file cannot
// be read.
func (t *Task) CurrentRound() (taskdir.Round, bool, error) {
	rs, err := t.dir.Rounds()
	if err != nil || len(rs) == 0 || rs[len(rs)-1].Outcome != taskdir.RoundOpen {
		return taskdir.Round{}, false, err
	}
	return rs[len(rs)-1], true, nil
}

func (t *Task) RoundDue() (time.Time, error) {
	at, err := t.dir.RoundOpened()
	return at.Add(t.Layout.Watch.ReviewTimeout), err
}

// readerDone reports whether reader seat is past its turn, so the watcher no longer checks it:
// it has a verdict or is not in the open round. While the round file cannot be read it is not
// done, so the watcher keeps checking it.
func (t *Task) readerDone(seat string) bool {
	if t.voted(seat) {
		return true
	}
	_, ok, err := t.ReaderRound(seat)
	return !ok && err == nil
}

// ReaderFinal reports whether seat, read as st, is a reader the watcher no longer polls: it has
// attention, or it is past its turn.
func (t *Task) ReaderFinal(seat string, st *taskdir.Seat) bool {
	return t.Layout.Roles[st.Role].Access == layout.AccessRead && (st.Attention != "" || t.readerDone(seat))
}

// CanGoSilent reports whether seat, read as st with busy its hook state, is one the lead is told
// about once its screen stays the same for silent_after: it has access, no attention and is not
// a final reader, is not idle, and its turn did not fail, which gets failed instead. The caller
// keeps the clock.
func (t *Task) CanGoSilent(seat string, st *taskdir.Seat, busy []byte) bool {
	return t.Layout.Roles[st.Role].Access != layout.AccessNone && st.Attention == "" && !t.ReaderFinal(seat, st) &&
		harness.ParseBusy(busy, st.Gen) != harness.Idle && !harness.Failed(busy, st.Gen)
}

// ReaderRound is the open round, and whether seat is one of its readers; err is why the round
// file cannot be read.
func (t *Task) ReaderRound(seat string) (taskdir.Round, bool, error) {
	r, ok, err := t.CurrentRound()
	n, _ := taskdir.ParseName(seat)
	return r, ok && n.Round == r.N, err
}

func (t *Task) Readers(n int) []string {
	var s []string
	for _, name := range slices.Sorted(maps.Keys(t.Layout.Roles)) {
		for i := 1; i <= t.Layout.Roles[name].Count && t.Layout.Roles[name].Access == layout.AccessRead; i++ {
			s = append(s, taskdir.Name{Role: name, Index: i, Round: n}.String())
		}
	}
	return s
}

// seats is the recovery seat set: the layout's seats, the dynamic seats and the open round's
// readers; err is why the round file cannot be read, when the set lacks those readers.
func (t *Task) seats() ([]string, error) {
	s := append(t.Layout.Seats(), slices.Sorted(maps.Keys(t.Dynamic))...)
	r, ok, err := t.CurrentRound()
	if ok {
		s = append(s, t.Readers(r.N)...)
	}
	return s, err
}

// Spawns lists the task's seats as start sees them: the recovery set, plus a council's first
// readers while it has no round, as convene opens one. A resume skips the live and finished ones.
func (t *Task) Spawns() ([]string, error) {
	s, err := t.seats()
	if err != nil {
		return nil, err
	}
	rs, err := t.dir.Rounds()
	if len(rs) == 0 && err == nil && t.Layout.Council {
		s = append(s, t.Readers(1)...)
	}
	return s, err
}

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
	seen := map[string]bool{t.ID: true}
	for range 32 {
		if t.Parent == "" {
			return chain, nil
		}
		id, _, ok := t.parentSeat()
		if !ok {
			return nil, t.badParent()
		}
		if seen[id] {
			return nil, fmt.Errorf("task %s: parent cycle through task %s", chain[0].ID, id)
		}
		if id == top {
			return chain, nil
		}
		var err error
		if t, err = Load(e, id); err != nil {
			return nil, err
		}
		seen[id] = true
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
	pid, _, _ := strings.Cut(by, "/")
	// chain is by's task, then id and its ancestors below it, root first and a stopped id left
	// out; nil when id does not descend from by or a link cannot be read.
	chain := func() ([]string, error) {
		t, err := Load(e, id)
		if rec != "" {
			t, err = loadAt(recordPlace(e, id, rec), id)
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
			if k.ID == pid || slices.Contains(ids, k.ID) {
				return nil, nil
			}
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
	e.Sys.hook(beforeLock)
	lk, err := store.LockTasks(e.Home, held)
	if err != nil {
		return nil, err
	}
	now, err := chain()
	switch rerr := retired(e, by); {
	case rerr != nil:
		err = rerr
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

func retired(e Env, by string) error {
	pid, seat, _ := strings.Cut(by, "/")
	if s, err := placeOf(e.Home, pid).dir.Seat(seat).Seat(); err == nil && s.Retired {
		return ErrRetired
	}
	return nil
}

// descends reports whether task id's parent links reach exactly seat ("<task>/<seat>").
func descends(e Env, id, seat string) bool {
	t, err := Load(e, id)
	if err != nil {
		return false
	}
	chain, _ := t.ancestors(e, "")
	return slices.ContainsFunc(chain, func(a *Task) bool { return a.Parent == seat })
}

func NewUUID() string {
	b := random(16)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// random is n random bytes; rand.Read never fails.
func random(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}
