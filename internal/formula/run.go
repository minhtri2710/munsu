package formula

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

var shaRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[0-9a-f]{40}$`) })

var runRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`) })

// Run is one instantiation of a formula. Its steps are the rendered definition, frozen when it
// was made: an edit of the formula's YAML never redefines a run.
type Run struct {
	ID      string `yaml:"id" json:"id"`
	Formula string `yaml:"formula" json:"formula"`
	Project string `yaml:"project" json:"project"`
	// Digest is of the definition the run was made from, which a replay of its ID must name.
	Digest string `yaml:"digest" json:"digest"`
	// At is when it was made.
	At time.Time `yaml:"at,omitempty" json:"-"`
	// Asked is of the project, harness and variables a formula was run with, "" for a plan, which
	// is one run whoever asks. A replay must name the same.
	Asked string `yaml:"asked,omitempty" json:"-"`
	// Lead is the pane the run's tasks report to, adopted when the run was made.
	Lead string `yaml:"lead,omitempty" json:"-"`
	// Branch is the run's own, made at Base, where BaseBranch was, and Head the commit munsu moved it
	// to last: the authority, as a seat can move the branch.
	Branch     string    `yaml:"branch" json:"branch"`
	BaseBranch string    `yaml:"base_branch" json:"base_branch"`
	Base       string    `yaml:"base" json:"base"`
	Head       string    `yaml:"head" json:"head"`
	Approved   *Approval `yaml:"approved,omitempty" json:"approved,omitempty"`
	Told       Told      `yaml:"told,omitempty" json:"-"`
	Steps      []RunStep `yaml:"steps" json:"steps"`
}

// RunStep is a frozen step and its attempts, oldest first. A task step's attempt is a queued
// task; a gate step's is its outcome on one hand-in of its of step's task. The fields with no
// yaml key are read from the queue and tasks each time a run is read, never stored.
type RunStep struct {
	Step     `yaml:",inline"`
	Harness  string    `yaml:"harness,omitempty" json:"harness,omitempty"`
	Attempts []Attempt `yaml:"attempts,omitempty" json:"attempts,omitempty"`
	// Fired records the gate launches claimed before doing work, including uncertain ones.
	Fired  []Launch  `yaml:"fired,omitempty" json:"-"`
	Budget *gateWait `yaml:"budget,omitempty" json:"-"`
	// Repairs are a task step's repair claims, oldest first, Budget its wait for one and Ended
	// an end only the lead takes further; Repairing is where it stands, read with the run.
	Repairs   []Repair      `yaml:"repairs,omitempty" json:"-"`
	Ended     *RepairEnd    `yaml:"repair_end,omitempty" json:"-"`
	Repairing *RepairStatus `yaml:"-" json:"repair_status,omitempty"`
	// Integration is the last merge of a task step's hand-in into the run's branch.
	Integration *Integration `yaml:"integration,omitempty" json:"integration,omitempty"`
	Dropped     *Dropped     `yaml:"dropped,omitempty" json:"dropped,omitempty"`
	// Pending is an approval step's decision the lead requested and has not confirmed.
	Pending *Pending `yaml:"pending,omitempty" json:"pending,omitempty"`
	Task    string   `yaml:"-" json:"task,omitempty"`
	State   State    `yaml:"-" json:"state"`
	Outcome Outcome  `yaml:"-" json:"outcome,omitempty"`
	Error   string   `yaml:"-" json:"error,omitempty"`
	// Sha is the hand-in a gate step awaits or judged.
	Sha string `yaml:"-" json:"sha,omitempty"`
	// last is the queue's progress of the current task attempt, as settle read it, withdraw
	// whether that attempt, not started, is to leave the queue, and decided a check or review
	// outcome inspect read on Sha. drops is that s is ready once the work it runs without is dropped.
	last     task.QueueProgress
	withdraw bool
	drops    bool
	decided  Outcome
	launch   *Launch
	// SeatFailed is the failed seat a held step waits on, nil for one held for its merge.
	SeatFailed *task.SeatFailure `yaml:"-" json:"-"`
	// roundsUp is the hand-in a held step waits on the lead for at its max_rounds, "" for none.
	roundsUp string
}

// Attempt is one try of a step. Task and UUID name the task it ran, or for a gate the task of its
// of step it judged at Sha. A gate's outcome counts only while that task is its of step's
// current attempt: a retry of the of step leaves the gate running again.
type Attempt struct {
	N    int    `yaml:"n" json:"n"`
	Task string `yaml:"task" json:"task"`
	UUID string `yaml:"uuid" json:"-"`
	// Queued is set once the task attempt is in the queue; one recorded before is queued by the
	// next pass, and one queued and then gone was cancelled.
	Queued bool `yaml:"queued,omitempty" json:"-"`
	// Withdrawn is a task attempt taken back from the queue before it started, as its step was
	// no longer selected; a step selected again gets a new attempt.
	Withdrawn bool      `yaml:"withdrawn,omitempty" json:"withdrawn,omitempty"`
	Replaced  *Replaced `yaml:"replaced,omitempty" json:"replaced,omitempty"`
	Sha       string    `yaml:"sha,omitempty" json:"sha,omitempty"`
	Outcome   Outcome   `yaml:"outcome,omitempty" json:"outcome,omitempty"`
}

// State is where a step of a run is.
type State string

const (
	// StateWaiting has needs, or a gate's of step, that have not settled.
	StateWaiting State = "waiting"
	// StateReady is a selected task step no attempt has queued yet.
	StateReady   State = "ready"
	StatePending State = "pending"
	// StateRunning is a task that runs or has a stop apply pending, or a gate awaiting its outcome.
	StateRunning State = "running"
	// StateHeld is a task whose passed hand-in munsu could not merge or stop, or that waits on a
	// seat whose harness failed, and Error says why.
	StateHeld   State = "held"
	StateDone   State = "done"
	StateFailed State = "failed"
	// StateBlocked can never run: a need failed or was blocked, or ended a gate's other outcome.
	StateBlocked State = "blocked"
	// StateSkipped is a branch not taken: its when did not hold, or its needs were skipped.
	StateSkipped State = "skipped"
	// StateDropped is a task whose hand-in a gate refused and a step branched on that.
	StateDropped State = "dropped"
	// StateAwaiting is a run alone: every step settled well and its result awaits ApproveRun.
	StateAwaiting State = "awaiting"
)

func (s State) settled() bool {
	return s == StateDone || s == StateFailed || s == StateBlocked || s == StateSkipped || s == StateDropped
}

// static is whether s is queued with the run: a task step that branches on nothing, joins all
// and whose needs are all static, so the queue's own after order runs it as it would a plain
// batch. memo holds each step already judged.
func static(steps []RunStep, s Step, memo map[string]bool) bool {
	if v, ok := memo[s.ID]; ok {
		return v
	}
	v := s.kind() == KindTask && s.When == nil && s.Join != JoinAny
	for _, id := range s.Needs {
		v = v && static(steps, steps[stepIndex(steps, id)].Step, memo)
	}
	memo[s.ID] = v
	return v
}

func stepIndex(steps []RunStep, id string) int {
	for i := range steps {
		if steps[i].ID == id {
			return i
		}
	}
	return -1
}

// maxAttempts bounds a step's attempts, and so its task ids: 32 hex, a step and an attempt
// number fit the 40 characters of a task id.
const maxAttempts = 9

// maxDecisions bounds a gate step's outcomes, one per hand-in it judged.
const maxDecisions = 99

// attemptTask is the task id of attempt n of the step at index i of the run with prefix.
func attemptTask(prefix string, i, n int) string {
	id := prefix + "." + strconv.Itoa(i+1)
	if n > 1 {
		id += "." + strconv.Itoa(n)
	}
	return id
}

var (
	ErrRunExists = errors.New("formula run already exists")
	ErrChanged   = errors.New("formula changed; open the form again")
)

type RunOptions struct {
	task.StartOpts
	ID, Digest          string
	CheckHarness        bool
	RequireNonEmptyVars bool // variables without defaults must be nonempty
}

// Instantiate makes a run of formula name and queues the task steps that need no branch, as one
// batch whose after order is the steps' needs; the watcher queues the rest as they are selected.
func Instantiate(e task.Env, name string, assignments []string, opts RunOptions) (*Run, error) {
	if err := leadOnly(e, "runs a formula"); err != nil {
		return nil, err
	}
	id, asked := opts.ID, askedOf(assignments, opts)
	if id == "" {
		id = task.NewUUID()
	} else {
		if !ValidRunID(id) {
			return nil, fmt.Errorf("invalid formula run ID %q", id)
		}
		// Replays still name the original run after the formula has changed. One that names no digest
		// is compared by the definition as it is now, below.
		if _, err := os.Lstat(e.Home.FormulaRuns(id, "run.yaml")); err == nil && opts.Digest != "" {
			lk, err := lockRun(e, id)
			if err != nil {
				return nil, err
			}
			err = replayed(e, id, opts.Digest, asked)
			store.Unflock(lk)
			if err != nil {
				return nil, err
			}
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	d, err := Load(e.Home, name)
	if opts.Digest != "" && opts.Digest != d.Digest {
		return nil, ErrChanged
	}
	if err != nil {
		return nil, err
	}
	killPoint("loaded")
	if err := d.allows(opts); err != nil {
		return nil, err
	}
	if d.Plan != nil {
		id = d.Plan.ID
	}
	steps, err := d.render(assignments, opts.RequireNonEmptyVars)
	if err != nil {
		return nil, err
	}
	if p, ok := e.Config.Projects[opts.Project]; !ok || p.Path == "" {
		return nil, fmt.Errorf("no project %q in config.yaml; pass --project with a project munsu init recorded", opts.Project)
	}
	r := &Run{ID: id, Formula: name, Project: opts.Project, Digest: d.Digest, At: time.Now().UTC()}
	if d.Plan == nil {
		r.Asked = asked
	}
	// A plan is approved to run as shown, so what cannot start refuses it before anything is queued.
	check := opts.CheckHarness || d.Plan != nil
	harnesses := make(map[[2]string]string)
	var layouts []string
	for _, s := range steps {
		r.Steps = append(r.Steps, RunStep{Step: s})
	}
	handsIn, reviewed := map[string]bool{}, map[string]bool{}
	for i, s := range steps {
		if s.kind() != KindTask {
			continue
		}
		l, err := task.RunLayout(e, opts.Project, s.Layout)
		if err != nil {
			return nil, fmt.Errorf("step %q: %w", s.ID, err)
		}
		for _, role := range l.Roles {
			handsIn[s.ID] = handsIn[s.ID] || role.HandIn
		}
		reviewed[s.ID] = l.Reviews()
		as := [2]string{s.Layout, s.Profile}
		h, ok := harnesses[as]
		if !ok {
			opts.Layout, opts.Profile = s.Layout, s.Profile
			h, err = opts.ResolveLayoutHarness(e, "munsu formula run", check)
			if err != nil {
				return nil, fmt.Errorf("step %q: %w", s.ID, err)
			}
			harnesses[as] = h
			layouts = append(layouts, s.Layout)
			if h != "" {
				opts.Harness = h
			}
		}
		r.Steps[i].Harness = h
		if s.Repair > 0 {
			if err := task.RepairLayout(e, opts.Project, s.Layout); err != nil {
				return nil, fmt.Errorf("step %q: %w", s.ID, err)
			}
		}
	}
	for _, s := range steps {
		if s.kind().gate() && !handsIn[s.Of] {
			return nil, &refusal.Refusal{Why: fmt.Sprintf("step %q gates step %q, whose layout has no hand-in role, so there is no commit to judge", s.ID, s.Of), Step: "drop the gate, or name a layout with a hand-in role on the step"}
		}
	}
	for _, s := range steps {
		if handsIn[s.ID] && !reviewed[s.ID] && !slices.ContainsFunc(steps, func(g Step) bool {
			return g.Of == s.ID && (g.kind() == KindApproval || g.kind() == KindReview && g.Trigger)
		}) {
			return nil, &refusal.Refusal{Why: fmt.Sprintf("the layout of step %q opens no review of its own, so its work would never be merged", s.ID), Step: fmt.Sprintf("add a step with kind: review, of: %s and trigger: true, or one with kind: approval", s.ID)}
		}
	}
	if err := r.base(context.Background(), e); err != nil {
		return nil, err
	}
	if r.Lead, err = task.AdoptLead(e, r.Project, layouts); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(e.Home.FormulaRuns(activeDir), 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(e.Home.FormulaRuns(id), 0o700); err != nil {
		return nil, err
	}
	lk, err := lockRun(e, id)
	if err != nil {
		return nil, err
	}
	defer store.Unflock(lk)
	if err := replayed(e, id, d.Digest, r.Asked); err != nil {
		return nil, err
	}
	if d.Plan != nil {
		// A save of the plan and its run exclude each other, so a plan with a run is never changed.
		fl, err := store.LockDir(e.Home.Formulas())
		if err != nil {
			return nil, err
		}
		defer fl.Unlock()
		if now, err := Load(e.Home, name); err != nil {
			return nil, err
		} else if now.Digest != d.Digest {
			return nil, ErrChanged
		}
	}
	// The run exists once run.yaml does. It is active before that and until after an undo removed
	// it, so a crash anywhere leaves a run the watcher continues, or a marker it drops. The dir and
	// its lock stay: another creation of the ID may wait on them. A run.yaml that cannot be removed
	// is a run, so the caller gets it with the error.
	undo := func(err error) (*Run, error) {
		// A branch that is not where the run made it is not the run's to delete.
		r.branch().Move(context.Background(), e, r.Base, "")
		if rerr := os.Remove(e.Home.FormulaRuns(id, "run.yaml")); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			return r, errors.Join(err, rerr)
		}
		killPoint("undone")
		os.Remove(e.Home.FormulaRuns(activeDir, id))
		return nil, err
	}
	if err := store.WriteFile(e.Home.FormulaRuns(activeDir, id), nil, 0o600); err != nil {
		return undo(err)
	}
	killPoint("active")
	if err := r.write(e); err != nil {
		return undo(err)
	}
	killPoint("recorded")
	// Nothing of the run is queued until this batch is: the queue's write is all or nothing.
	if err := r.advance(e); err != nil {
		if r.queued() {
			return r, err
		}
		return undo(err)
	}
	return r, nil
}

// allows is why opts may not run d: a plan runs only in its project and under its own ID.
func (d Definition) allows(opts RunOptions) error {
	p := d.Plan
	switch {
	case p == nil:
		return nil
	case p.Project != opts.Project:
		return &refusal.Refusal{Why: fmt.Sprintf("plan %s is for project %s, not %q", d.Name, p.Project, opts.Project), Step: "run it with --project " + task.ShellArg(p.Project)}
	case opts.ID != "" && opts.ID != p.ID:
		return &refusal.Refusal{Why: fmt.Sprintf("plan %s runs once, as run %s, not %s", d.Name, p.ID, opts.ID), Step: "open the plan again"}
	}
	return nil
}

// killPoint lets tests end a process, or act, between two steps of a creation.
var killPoint = func(string) {}

// askedOf is a digest of what opts and assignments ask of a formula, whatever the order of the
// variables.
func askedOf(assignments []string, opts RunOptions) string {
	return digestOf(fmt.Appendf(nil, "%q", append([]string{opts.Project, opts.Harness}, slices.Sorted(slices.Values(assignments))...)))
}

// replayed is nil when no run id exists, ErrRunExists when it was made from the definition digest
// names and asked for the same, and else a refusal. The caller holds the run lock.
func replayed(e task.Env, id, digest, asked string) error {
	var r Run
	switch err := store.ReadYAML(e.Home.FormulaRuns(id, "run.yaml"), 32<<20, &r); {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case r.Digest != digest:
		return fmt.Errorf("formula run %s exists and was made from another definition: %w", id, ErrChanged)
	case r.Asked != "" && r.Asked != asked:
		return &refusal.Refusal{Why: "formula run " + id + " exists and was made with another project, harness or variables", Step: "see it with munsu formula status " + id + ", or run the formula again for a new run"}
	}
	return fmt.Errorf("%w: %s", ErrRunExists, id)
}

// unmade drops the active marker of run id, whose creation or undo a crash cut before its
// run.yaml, unless a creation has written it since.
func unmade(e task.Env, id string) error {
	if err := os.MkdirAll(e.Home.FormulaRuns(id), 0o700); err != nil {
		return err
	}
	lk, err := lockRun(e, id)
	if err != nil {
		return err
	}
	defer store.Unflock(lk)
	if _, err := os.Lstat(e.Home.FormulaRuns(id, "run.yaml")); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Remove(e.Home.FormulaRuns(activeDir, id))
}

// activeDir lists the runs that may still move, so the watcher reads no finished run.
const activeDir = ".active"

// ActiveRuns is the dir listing the runs that may still move.
func ActiveRuns(h store.Home) string { return h.FormulaRuns(activeDir) }

func lockRun(e task.Env, id string) (*os.File, error) {
	return lockRunFile(e, id, syscall.LOCK_EX, os.O_CREATE)
}

// lockRunFile locks the run.lock that is there once it has it: gc may have removed the one it waited
// on, and a creation of the same ID made another.
func lockRunFile(e task.Env, id string, how, flag int) (*os.File, error) {
	path := e.Home.FormulaRuns(id, "run.lock")
	for {
		f, err := store.LockFile(how, func() (*os.File, error) {
			f, err := os.OpenFile(path, flag|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
			killPoint("locking")
			return f, err
		})
		if err != nil {
			return nil, err
		}
		held, err := f.Stat()
		if now, serr := os.Lstat(path); err == nil && serr == nil && os.SameFile(held, now) {
			return f, nil
		}
		store.Unflock(f)
		if err != nil {
			return nil, err
		}
	}
}

// ValidRunID is whether id has the form of a run id munsu formula run prints.
func ValidRunID(id string) bool { return runRE().MatchString(id) }

// ReadRun reads run id as it stands: each step settled from the queue and its tasks, and each
// gate's reason to wait read from the records it judges.
func ReadRun(e task.Env, id string) (*Run, error) {
	if !runRE().MatchString(id) {
		return nil, fmt.Errorf("invalid formula run ID %q; use the ID printed by munsu formula run", id)
	}
	var r Run
	if err := store.ReadYAML(e.Home.FormulaRuns(id, "run.yaml"), 32<<20, &r); err != nil {
		return nil, err
	}
	if r.ID != id {
		return nil, fmt.Errorf("formula run %s holds run %s", id, r.ID)
	}
	if err := r.read(e); err != nil {
		return nil, fmt.Errorf("formula run %s: %w", id, err)
	}
	return &r, nil
}

// Listed is one run of Runs: the run, or why its run.yaml does not read.
type Listed struct {
	ID  string
	Run *Run
	Err error
}

// Runs reads the n runs whose run.yaml changed last, newest first, and counts every run; a run
// that does not read is listed with its error, never skipped.
func Runs(e task.Env, n int) ([]Listed, int, error) {
	ents, err := os.ReadDir(e.Home.FormulaRuns())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	type dated struct {
		id string
		at int64
	}
	var ids []dated
	for _, d := range ents {
		if !d.IsDir() || !runRE().MatchString(d.Name()) {
			continue
		}
		fi, err := os.Stat(e.Home.FormulaRuns(d.Name(), "run.yaml"))
		if err != nil {
			continue
		}
		ids = append(ids, dated{d.Name(), fi.ModTime().UnixNano()})
	}
	slices.SortFunc(ids, func(a, b dated) int { return cmp.Or(cmp.Compare(b.at, a.at), strings.Compare(a.id, b.id)) })
	out := make([]Listed, 0, min(n, len(ids)))
	for _, d := range ids[:min(n, len(ids))] {
		r, err := ReadRun(e, d.id)
		out = append(out, Listed{ID: d.id, Run: r, Err: err})
	}
	return out, len(ids), nil
}

// read settles r from the queue's progress of each queued task attempt.
func (r *Run) read(e task.Env) error {
	if err := r.branched(); err != nil {
		return err
	}
	var refs []task.TaskRef
	for _, s := range r.Steps {
		if a, ok := s.current(); ok && s.kind() == KindTask && a.Queued {
			refs = append(refs, task.TaskRef{ID: a.Task, UUID: a.UUID})
		}
	}
	progress, err := task.QueueProgressOf(e, refs)
	if err != nil {
		return err
	}
	by := make(map[task.TaskRef]task.QueueProgress, len(refs))
	for i, ref := range refs {
		by[ref] = progress[i]
	}
	err = r.settle(func(ref task.TaskRef) task.QueueProgress { return by[ref] }, func(ref task.TaskRef) (string, error) {
		t, err := task.LoadAs(e, ref.ID, ref.UUID)
		if err != nil {
			return "", err
		}
		return t.HandInSha()
	}, func(s *RunStep) { r.inspect(e, s) })
	if err != nil {
		return err
	}
	killPoint("settled")
	r.repairs(e)
	r.merges(e)
	r.failures(e)
	return nil
}

// planRounds is the max_rounds of a plan's step whose layout sets none.
const planRounds = 3

// failures holds each running task step that waits on the lead: on a seat whose harness reported
// a failed turn, until it starts it again, or at its max_rounds, until it allows one more.
func (r *Run) failures(e task.Env) {
	for i := range r.Steps {
		s := &r.Steps[i]
		s.SeatFailed, s.roundsUp = nil, ""
		// One with a launch is about to be merged or repaired, as when the Human approved a hand-in
		// its review failed, and waits on nobody, as does one whose attempt was given up.
		if s.kind() != KindTask || s.State != StateRunning || s.launch != nil || s.replacing() {
			continue
		}
		switch f, err := task.StepFailure(e, task.TaskRef{ID: s.Task, UUID: s.uuid()}); {
		case err != nil:
			s.Error = cmp.Or(s.Error, err.Error())
		case f != nil:
			s.State, s.Error, s.SeatFailed = StateHeld, f.Why, f
		default:
			t, err := task.LoadAs(e, s.Task, s.uuid())
			if err == nil {
				err = t.RoundsUp()
			}
			if errors.Is(err, task.ErrRounds) {
				// RoundsUp read that hand-in to refuse.
				if sha, herr := t.HandInSha(); herr == nil {
					s.State, s.roundsUp = StateHeld, sha
				}
			}
			if err != nil {
				s.Error = cmp.Or(s.Error, err.Error())
			}
		}
	}
}

// write saves r, whose run lock the caller holds.
func (r *Run) write(e task.Env) error {
	return store.WriteYAML(e.Home.FormulaRuns(r.ID, "run.yaml"), r)
}

func (r *Run) queued() bool {
	for _, s := range r.Steps {
		for _, a := range s.Attempts {
			if a.Queued {
				return true
			}
		}
	}
	return false
}

// Advance moves each active run one step, as the watcher's pass does: it queues the task steps
// a branch or join selected, retries those a step's retry allows, and drops a run that can no
// longer move from the active list. A run that cannot be read or moved is named in the error and
// left active; the others still move.
// emit receives candidates for the watcher's task jobs, after releasing the run lock.
func Advance(e task.Env, emit func(Launch)) error {
	ents, err := os.ReadDir(e.Home.FormulaRuns(activeDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, d := range ents {
		id := d.Name()
		if !runRE().MatchString(id) {
			continue
		}
		if _, err := os.Lstat(e.Home.FormulaRuns(id, "run.yaml")); errors.Is(err, fs.ErrNotExist) {
			if err := unmade(e, id); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, fmt.Errorf("formula run %s: %w", id, err))
			}
			continue
		}
		var run *Run
		if err := locked(e, id, func(r *Run) error { run = r; return r.advance(e) }); err != nil {
			errs = append(errs, fmt.Errorf("formula run %s: %w", id, err))
		} else if emit != nil {
			for _, s := range run.Steps {
				if s.launch != nil {
					emit(*s.launch)
				}
			}
		}
	}
	return errors.Join(errs...)
}

// locked runs f on run id read under its run lock.
func locked(e task.Env, id string, f func(*Run) error) error {
	if !runRE().MatchString(id) {
		return fmt.Errorf("invalid formula run ID %q; use the ID printed by munsu formula run", id)
	}
	if _, err := os.Stat(e.Home.FormulaRuns(id, "run.yaml")); err != nil {
		return err
	}
	lk, err := lockRun(e, id)
	if err != nil {
		return err
	}
	defer store.Unflock(lk)
	var r Run
	if err := store.ReadYAML(e.Home.FormulaRuns(id, "run.yaml"), 32<<20, &r); err != nil {
		return err
	}
	if r.ID != id {
		return fmt.Errorf("formula run %s holds run %s", id, r.ID)
	}
	return f(&r)
}

// advance is Advance of r, whose run lock the caller holds. A new attempt is written to
// run.yaml before it is queued and marked queued after: a crash between leaves an attempt the
// next pass gives the queue again under the same id and uuid, which EnqueueBatch takes once.
// An attempt not started whose step is no longer selected is withdrawn from the queue first,
// so no task of a branch not taken can start.
func (r *Run) advance(e task.Env) error {
	if err := r.read(e); err != nil {
		return err
	}
	if err := r.record(e); err != nil {
		return err
	}
	prefix := strings.ReplaceAll(r.ID, "-", "")
	// The drop and the attempts of every branch it selects are one write.
	added, unlock, err := r.drop(e)
	defer func() { unlock() }()
	if err != nil {
		return err
	}
	memo := map[string]bool{}
	for i := range r.Steps {
		s := &r.Steps[i]
		if s.kind() != KindTask {
			continue
		}
		a, ok := s.current()
		switch {
		case (!ok || a.Withdrawn) && static(r.Steps, s.Step, memo) && s.State != StateSkipped && s.State != StateBlocked:
			// A step that branches on nothing is queued with the run, after its needs.
			if err := s.again(e, prefix, i); err != nil {
				return err
			}
			added = true
		case s.State == StateReady && !s.drops && (!ok || a.Withdrawn):
			if err := s.again(e, prefix, i); err != nil {
				return err
			}
			added = true
		case s.retries():
			if err := s.again(e, prefix, i); err != nil {
				return err
			}
			added = true
		}
	}
	if added {
		if err := r.write(e); err != nil {
			return err
		}
		killPoint("added")
		if err := r.read(e); err != nil {
			return err
		}
	}
	unlock()
	unlock = func() {}
	withdrawn, starting := false, false
	for i := range r.Steps {
		s := &r.Steps[i]
		if !s.withdraw {
			continue
		}
		a, _ := s.current()
		if !a.Withdrawn {
			s.Attempts[len(s.Attempts)-1].Withdrawn = true
			if err := r.write(e); err != nil {
				return err
			}
		}
		if err := task.Withdraw(e, task.TaskRef{ID: a.Task, UUID: a.UUID}); errors.Is(err, task.ErrStarting) {
			starting = true
			continue
		} else if err != nil {
			return fmt.Errorf("step %q: %w", s.ID, err)
		}
		withdrawn = true
	}
	// A retry of the lead's added its attempt before this pass.
	fresh := slices.ContainsFunc(r.Steps, func(s RunStep) bool {
		a, ok := s.current()
		return ok && s.kind() == KindTask && !a.Queued && !a.Withdrawn
	})
	var batch []task.QueueTask
	for _, s := range r.Steps {
		a, ok := s.current()
		if s.kind() != KindTask || !ok || a.Withdrawn || s.withdraw {
			continue
		}
		// An attempt queued and not started is given again, so a need retried since is its after.
		if a.Queued && !(fresh && !s.last.Absent && (s.last.State == task.QueuePending || s.last.State == task.QueueBlocked)) {
			continue
		}
		k := task.QueueTask{TaskRef: task.TaskRef{ID: a.Task, UUID: a.UUID}, Brief: r.brief(e, &s), Layout: s.Layout, Profile: s.Profile, Harness: s.Harness, Workflow: r.ID + "/" + s.ID}
		if r.Asked == "" {
			k.MaxRounds = planRounds
		}
		for _, id := range s.Needs {
			if n := r.Steps[stepIndex(r.Steps, id)]; n.kind() == KindTask && n.State != StateSkipped && n.State != StateDropped {
				if na, ok := n.current(); ok {
					k.After = append(k.After, task.TaskRef{ID: na.Task, UUID: na.UUID})
				}
			}
		}
		batch = append(batch, k)
	}
	if len(batch) > 0 {
		if !r.queued() {
			if err := r.makeBranch(e); err != nil {
				return err
			}
			killPoint("branched")
		}
		if err := task.EnqueueBatch(e, r.Project, r.Lead, batch); err != nil {
			return err
		}
		for i := range r.Steps {
			if n := len(r.Steps[i].Attempts); n > 0 && r.Steps[i].kind() == KindTask && !r.Steps[i].Attempts[n-1].Withdrawn {
				r.Steps[i].Attempts[n-1].Queued = true
			}
		}
		if err := r.write(e); err != nil {
			return err
		}
	}
	if len(batch) > 0 || withdrawn {
		if err := r.read(e); err != nil {
			return err
		}
	}
	if err := r.tell(e); err != nil {
		return err
	}
	if st := r.State(); !starting && (st == StateAwaiting || st == StateDone || st == StateFailed && !r.retryable()) {
		if err := os.Remove(e.Home.FormulaRuns(activeDir, r.ID)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// record writes the outcome inspect read for each check and review step, bound to the task and
// sha it judged, and settles r again; an approval is recorded only by Confirm.
func (r *Run) record(e task.Env) error {
	n := 0
	for i := range r.Steps {
		s := &r.Steps[i]
		if s.decided == "" {
			continue
		}
		if len(s.Attempts) >= maxDecisions {
			s.Error = fmt.Sprintf("step %q judged %d hand-ins, its most; retry its task step %q", s.ID, maxDecisions, s.Of)
			continue
		}
		o, _ := r.Steps[stepIndex(r.Steps, s.Of)].current()
		s.Attempts = append(s.Attempts, Attempt{N: len(s.Attempts) + 1, Task: o.Task, UUID: o.UUID, Sha: s.Sha, Outcome: s.decided})
		n++
	}
	if n == 0 {
		return nil
	}
	if err := r.write(e); err != nil {
		return err
	}
	return r.read(e)
}

// retries is whether the watcher retries s on its own: its current attempt failed for good,
// the Human did not discard it, and fewer than its retry attempts ran before.
func (s *RunStep) retries() bool {
	// An attempt the lead replaced has its next one and takes none of the step's own.
	ran := 0
	for _, a := range s.Attempts {
		if !a.Withdrawn && a.Replaced == nil {
			ran++
		}
	}
	a, _ := s.current()
	return s.kind() == KindTask && s.State == StateFailed && s.last.Final && (a.Replaced != nil || !s.last.Discarded && ran <= s.Retry)
}

// retryable is whether the watcher would retry a step of r on its next pass.
func (r *Run) retryable() bool {
	return slices.ContainsFunc(r.Steps, func(s RunStep) bool {
		return s.retries()
	})
}

// again adds attempt n+1 of the task step s, at index i, whose current attempt failed for good;
// a launch that failed leaves its queue entry, which goes first.
func (s *RunStep) again(e task.Env, prefix string, i int) error {
	n := len(s.Attempts)
	if n >= maxAttempts {
		return fmt.Errorf("step %q has used all %d attempts", s.ID, maxAttempts)
	}
	if s.last.Launch {
		a, _ := s.current()
		if err := task.DropFailed(e, task.TaskRef{ID: a.Task, UUID: a.UUID}); err != nil {
			return err
		}
	}
	s.Attempts = append(s.Attempts, Attempt{N: n + 1, Task: attemptTask(prefix, i, n+1), UUID: task.NewUUID()})
	return nil
}

// waits is whether s is held for the lead to judge its live attempt: on a failed seat, or at its
// max_rounds.
func (s *RunStep) waits() bool {
	return s.State == StateHeld && (s.SeatFailed != nil || s.roundsUp != "")
}

// CheckRetry reports whether a retry of s needs nothing given up: its attempt ended, or its merge
// or its stop is tried again.
func (s RunStep) CheckRetry() error {
	switch {
	case s.kind() != KindTask:
		return fmt.Errorf("step %q is a %s step; retry the task step %q it gates", s.ID, s.kind(), s.Of)
	case s.waits():
		return fmt.Errorf("step %q keeps its attempt: %s", s.ID, s.Error)
	case s.State == StateHeld || s.State == StateDropped && s.Dropped.Error != "":
		return nil
	case s.State != StateFailed:
		return fmt.Errorf("step %q is %s; only a failed or held task step is retried", s.ID, s.State)
	case !s.last.Final && !s.last.Absent:
		return fmt.Errorf("step %q task %s may still act or cannot be read (%s); munsu ls %s says where it is", s.ID, s.Task, s.last.Error, s.Task)
	}
	if len(s.Attempts) >= maxAttempts {
		return fmt.Errorf("step %q has used all %d attempts", s.ID, maxAttempts)
	}
	return nil
}

// Retry starts a new attempt of the task step step of run id, whose current attempt failed for
// good or is gone, as a cancel leaves it. One held for its merge keeps its attempt and is merged
// again; one that waits on the lead has its live attempt, which attempt must name, replaced. Any
// other that may still act, or whose end cannot be read, is refused. A profile, unless "", is what
// the new attempt and later ones run as.
func Retry(e task.Env, id, step, attempt, profile string) (*Run, error) {
	if err := leadOnly(e, "retries a step"); err != nil {
		return nil, err
	}
	r, err := ReadRun(e, id)
	if err != nil {
		return nil, err
	}
	if i := stepIndex(r.Steps, step); i >= 0 && r.Steps[i].waits() {
		return replace(e, id, step, attempt, profile, func(s *RunStep) error {
			if !s.waits() {
				return fmt.Errorf("step %q is %s and waits on nobody; refresh the run", step, s.State)
			}
			return nil
		})
	}
	as, err := reprofile(e, id, step, profile)
	if err != nil {
		return nil, err
	}
	return change(e, id, step, attempt, func(r *Run, s *RunStep, i int) error {
		if err := s.CheckRetry(); err != nil {
			return err
		}
		switch a, _ := s.current(); {
		case s.replacing():
			a.Replaced.Error = ""
			as(s)
			return nil
		case s.State != StateFailed && profile != "":
			return &refusal.Refusal{Why: fmt.Sprintf("step %q is %s, and a retry of it starts no new attempt that could run profile %s", step, s.State, profile), Step: "retry it without --profile"}
		case s.State == StateHeld:
			return s.Integration.again(r, s)
		case s.State == StateDropped:
			s.Dropped.Error = ""
			return nil
		}
		as(s)
		return s.again(e, strings.ReplaceAll(r.ID, "-", ""), i)
	})
}

// reprofile checks that the write roles of step of run id can run as profile, "" for no change, and
// gives what sets it on the step: its next attempts run it, and the formula or plan stays as it is.
func reprofile(e task.Env, id, step, profile string) (func(*RunStep), error) {
	if profile == "" {
		return func(*RunStep) {}, nil
	}
	r, err := ReadRun(e, id)
	if err != nil {
		return nil, err
	}
	i := stepIndex(r.Steps, step)
	if i < 0 || r.Steps[i].kind() != KindTask {
		return nil, fmt.Errorf("formula run %s has no task step %q", id, step)
	}
	s := r.Steps[i]
	// The step's harness is for the roles that name none; it is no --harness of the lead's to warn of.
	e.Warn = nil
	h, err := task.StartOpts{Project: r.Project, Layout: s.Layout, Profile: profile, Harness: s.Harness}.ResolveLayoutHarness(e, "munsu formula retry", true)
	if err != nil {
		return nil, err
	}
	return func(s *RunStep) { s.Profile, s.Harness = profile, h }, nil
}

// change runs f on step of run id under the run's lock, while attempt, unless "", is its current
// one, then writes the run and moves it on.
func change(e task.Env, id, step, attempt string, f func(r *Run, s *RunStep, i int) error) (*Run, error) {
	var out *Run
	err := locked(e, id, func(r *Run) error {
		if err := r.read(e); err != nil {
			return err
		}
		i := stepIndex(r.Steps, step)
		if i < 0 {
			return fmt.Errorf("formula run %s has no step %q", id, step)
		}
		s := &r.Steps[i]
		if attempt != "" && s.uuid() != attempt {
			return fmt.Errorf("step %q has another attempt; refresh the run", step)
		}
		if err := f(r, s, i); err != nil {
			return err
		}
		if err := r.write(e); err != nil {
			return err
		}
		if err := store.WriteFile(e.Home.FormulaRuns(activeDir, r.ID), nil, 0o600); err != nil {
			return err
		}
		if err := r.advance(e); err != nil {
			return err
		}
		store.WakeWatch(e.Home)
		out = r
		return nil
	})
	return out, err
}

func (s RunStep) current() (Attempt, bool) {
	if len(s.Attempts) == 0 {
		return Attempt{}, false
	}
	return s.Attempts[len(s.Attempts)-1], true
}

// settle gives each step its State, Outcome and Error from its attempts and the progress of
// their tasks, after checking the frozen graph and its attempts again: a run.yaml that does not
// hold together is refused, never read as progress.
func (r *Run) settle(progress func(task.TaskRef) task.QueueProgress, handin func(task.TaskRef) (string, error), inspect func(*RunStep)) error {
	defs := make([]Step, len(r.Steps))
	for i, s := range r.Steps {
		defs[i] = s.Step
	}
	if err := validateGraph(defs); err != nil {
		return err
	}
	for _, s := range r.Steps {
		if limit := map[bool]int{true: maxAttempts, false: maxDecisions}[s.kind() == KindTask]; len(s.Attempts) > limit {
			return fmt.Errorf("step %q has %d attempts, over %d", s.ID, len(s.Attempts), limit)
		}
		if len(s.Repairs) > s.Repair || s.Repair == 0 && s.Ended != nil {
			return fmt.Errorf("step %q holds more repairs than its repair %d allows", s.ID, s.Repair)
		}
		for _, c := range s.Repairs {
			if c.UUID == "" || !shaRE().MatchString(c.Sha) || !shaRE().MatchString(c.Tree) || c.Gen < 1 {
				return fmt.Errorf("step %q holds an invalid repair claim", s.ID)
			}
		}
		if len(s.Fired) > maxDecisions {
			return fmt.Errorf("step %q exceeds the limit on automatic launches", s.ID)
		}
		for _, l := range s.Fired {
			if !s.Trigger || l.Run != r.ID || l.Step != s.ID || l.Kind != s.Kind || l.UUID == "" || !shaRE().MatchString(l.Sha) || task.ValidateID(l.Task) != nil {
				return fmt.Errorf("step %q holds an invalid automatic launch", s.ID)
			}
		}
		if p := s.Pending; p != nil && (s.kind() != KindApproval || !slices.Contains(outcomes[KindApproval], p.Outcome) || !runRE().MatchString(p.ID) ||
			p.UUID == "" || task.ValidateID(p.Task) != nil || !shaRE().MatchString(p.Sha) || p.Revision != len(s.Attempts) || p.Expires.IsZero()) {
			return fmt.Errorf("step %q holds a pending decision not bound to its attempt, commit, revision and expiry", s.ID)
		}
		if !s.validDrop() {
			return fmt.Errorf("step %q holds an invalid drop", s.ID)
		}
		for j, a := range s.Attempts {
			switch {
			case a.N != j+1:
				return fmt.Errorf("step %q attempt %d is numbered %d", s.ID, j+1, a.N)
			case s.kind() == KindTask && (a.Outcome != "" || a.Sha != "" || a.UUID == "" || task.ValidateID(a.Task) != nil):
				return fmt.Errorf("step %q attempt %d is not a task attempt", s.ID, a.N)
			case s.kind() != KindTask && !slices.Contains(outcomes[s.kind()], a.Outcome):
				return fmt.Errorf("step %q attempt %d has outcome %q", s.ID, a.N, a.Outcome)
			case s.kind() != KindTask && (a.UUID == "" || task.ValidateID(a.Task) != nil || !shaRE().MatchString(a.Sha)):
				return fmt.Errorf("step %q attempt %d is not bound to a task and commit", s.ID, a.N)
			}
		}
	}
	done := make(map[string]bool, len(r.Steps))
	var visit func(i int)
	visit = func(i int) {
		if done[r.Steps[i].ID] {
			return
		}
		done[r.Steps[i].ID] = true
		for _, id := range r.Steps[i].edges() {
			visit(stepIndex(r.Steps, id))
		}
		s := &r.Steps[i]
		s.launch = nil
		s.settle(r, progress, handin)
		if inspect != nil && s.kind().gate() && s.Sha != "" && r.Steps[stepIndex(r.Steps, s.Of)].Dropped == nil {
			inspect(s)
		}
	}
	for i := range r.Steps {
		visit(i)
	}
	return nil
}

// settle sets s's state once every step it waits on has its own. The table, in order:
// a need failed or blocked blocks s; a gate need that ended its other outcome blocks s when
// no step branches on that outcome, and otherwise counts as skipped, as a plain need on a gate
// takes only its first outcome; an unsettled need keeps it waiting; a skipped need skips it,
// under join any only once every need was skipped; a when that does not hold skips it. Only
// then is s selected. A task step's attempt that has not started while s is not selected (a
// static step's waits on its needs in the queue), or that was withdrawn, is to be withdrawn; one that started reports its task whatever s's
// selection, so nothing that may act is hidden.
func (s *RunStep) settle(r *Run, progress func(task.TaskRef) task.QueueProgress, handin func(task.TaskRef) (string, error)) {
	s.State, s.Outcome, s.Error, s.Task, s.Sha, s.last, s.withdraw, s.drops, s.decided = "", "", "", "", "", task.QueueProgress{}, false, false, ""
	s.selection(r)
	a, ok := s.current()
	if s.kind() != KindTask {
		if s.State == StateReady {
			s.gate(r, a, ok, handin)
		}
		return
	}
	if !ok {
		return
	}
	p := task.QueueProgress{State: task.QueuePending}
	if a.Queued {
		p = progress(task.TaskRef{ID: a.Task, UUID: a.UUID})
		if a.Replaced != nil && p.State == task.QueueDone {
			// Whoever stopped it, its work is given up.
			p = task.QueueProgress{State: task.QueueFailed, Error: "its task ended for a new attempt", Final: true}
		}
	}
	unstarted := !a.Queued || !p.Absent && (p.State == task.QueuePending || p.State == task.QueueBlocked)
	switch {
	case a.Withdrawn && p.Absent:
		return
	case a.Withdrawn && unstarted:
		s.withdraw = true
		if s.State == StateReady {
			s.State = StateWaiting
		}
	case unstarted && s.State != StateReady && (s.State != StateWaiting || !static(r.Steps, s.Step, map[string]bool{})):
		// The queue holds a static step to its needs; any other runs only while selected.
		s.withdraw = true
	default:
		s.progress(a, p)
	}
	if d := s.Dropped; d != nil {
		s.State, s.withdraw, s.Error = StateDropped, false, cmp.Or(d.Error, fmt.Sprintf("%s ended %s on %s, so its work is not in the run's branch", d.Gate, d.Outcome, d.Sha))
		return
	}
	if s.replacing() {
		if s.Error = "munsu stops its task, then starts a new attempt"; a.Replaced.Error != "" {
			s.State, s.Error = StateHeld, a.Replaced.Error
		}
		return
	}
	if in := s.Integration; s.State == StateRunning && in != nil && in.UUID == a.UUID && in.Error != "" {
		// A new hand-in is judged and merged on its own.
		if sha, err := handin(task.TaskRef{ID: a.Task, UUID: a.UUID}); err != nil || sha == in.Sha {
			s.State, s.Error = StateHeld, in.Error
		}
	}
}

// selection sets s's state from its needs alone: waiting, skipped, blocked, or ready once s runs.
func (s *RunStep) selection(r *Run) {
	of := func(id string) *RunStep { return &r.Steps[stepIndex(r.Steps, id)] }
	waiting, skipped := false, 0
	for _, id := range s.Needs {
		n := of(id)
		switch {
		case n.State == StateFailed || n.State == StateBlocked:
			s.block(id + " " + string(n.State))
			return
		case n.State == StateDone && n.kind().gate() && (s.When == nil || s.When.Step != id) && n.Outcome != outcomes[n.kind()][0]:
			if !r.branches(id, n.Outcome) {
				s.block(fmt.Sprintf("%s ended %s, and no step branches on it", id, n.Outcome))
				return
			}
			skipped++
		case n.State == StateSkipped || n.State == StateDropped:
			skipped++
		case !n.State.settled():
			waiting = true
		case n.kind().gate() && n.Outcome == outcomes[n.kind()][0] && s.buildsOn(n.Step, r.def):
			// What passed is there to build on once it is merged.
			if of(n.Of).State == StateDropped {
				skipped++
			}
			waiting = waiting || !of(n.Of).State.settled()
		}
	}
	switch {
	case waiting:
		s.State = StateWaiting
	case skipped > 0 && (s.Join != JoinAny || skipped == len(s.Needs)):
		s.State, s.Error = StateSkipped, "its needs were skipped"
	case s.When != nil && of(s.When.Step).State == StateSkipped:
		s.State, s.Error = StateSkipped, s.When.Step+" was skipped"
	case s.When != nil && of(s.When.Step).Outcome != s.When.Outcome:
		s.State, s.Error = StateSkipped, fmt.Sprintf("%s ended %s, not %s", s.When.Step, of(s.When.Step).Outcome, s.When.Outcome)
	default:
		s.State = StateReady
		if g, ok := s.refuses(r.def); ok && of(g.Of).Dropped == nil {
			o := of(g.Of)
			s.drops = true
			if in := o.Integration; in != nil && in.UUID == o.uuid() && (in.State == Moving || in.State == Merged) {
				// What is merged is not dropped; the writer hands in again.
				s.State, s.drops, s.Error = StateWaiting, false, "an earlier hand-in of "+g.Of+" is merged, so its work cannot be dropped"
			}
		}
	}
}

// gate sets the state of the selected gate step s from its of step and its current attempt a.
// An outcome holds while it judged the of step's current task at the sha that task handed in
// last: a new attempt or a new hand-in leaves s running again, awaiting its outcome there.
func (s *RunStep) gate(r *Run, a Attempt, ok bool, handin func(task.TaskRef) (string, error)) {
	o := &r.Steps[stepIndex(r.Steps, s.Of)]
	switch {
	case o.State == StateSkipped:
		s.State, s.Error = StateSkipped, s.Of+" was skipped"
		return
	case o.State == StateFailed || o.State == StateBlocked:
		s.block(s.Of + " " + string(o.State))
		return
	case o.Dropped != nil:
		if s.State, s.Error = StateSkipped, s.Of+" was dropped"; ok && a.UUID == o.Dropped.UUID && a.Sha == o.Dropped.Sha {
			s.State, s.Error, s.Task, s.Outcome, s.Sha = StateDone, "", o.Task, a.Outcome, a.Sha
		}
		return
	case o.State != StateRunning && o.State != StateHeld && o.State != StateDone || o.replacing():
		s.State = StateWaiting
		return
	}
	s.State, s.Task = StateRunning, o.Task
	sha, err := handin(task.TaskRef{ID: o.Task, UUID: o.uuid()})
	switch {
	case err != nil:
		s.Error = fmt.Sprintf("the hand-in of %s cannot be read: %v", o.Task, err)
	case sha == "":
		s.Error = o.Task + " has not handed in yet"
	case ok && a.Task == o.Task && a.UUID == o.uuid() && a.Sha == sha:
		s.State, s.Outcome, s.Sha = StateDone, a.Outcome, sha
	default:
		s.Sha = sha
	}
}

// progress sets s's state from the queue's progress of its task attempt a.
func (s *RunStep) progress(a Attempt, p task.QueueProgress) {
	s.Task = a.Task
	s.last = p
	s.Error = p.Error
	switch p.State {
	case task.QueueDone:
		s.State = StateDone
	case task.QueueRunning:
		s.State = StateRunning
	case task.QueueFailed:
		s.State = StateFailed
	case task.QueueBlocked:
		s.State = StateBlocked
	case task.QueuePending, task.QueueReady, task.QueueStarting:
		s.State = StatePending
	default:
		s.State, s.Error = StateFailed, fmt.Sprintf("task %s has no known state %q", a.Task, p.State)
	}
}

// uuid is the task run of s's current attempt.
func (s *RunStep) uuid() string {
	a, _ := s.current()
	return a.UUID
}

// branches is whether a step of r runs when the gate step id ends with outcome.
func (r *Run) branches(id string, outcome Outcome) bool {
	return slices.ContainsFunc(r.Steps, func(n RunStep) bool { return n.When != nil && *n.When == When{id, outcome} })
}

func (s *RunStep) block(why string) { s.State, s.Error = StateBlocked, why }

// fails is whether s fails r by itself: a failed task, or a gate's other outcome no step takes.
func (r *Run) fails(s RunStep) bool {
	return s.State == StateFailed || s.State == StateDone && s.kind().gate() && s.Outcome != outcomes[s.kind()][0] && !r.branches(s.ID, s.Outcome)
}

// Failed are the ids of the steps that fail r, without those they block.
func (r *Run) Failed() (ids []string) {
	for _, s := range r.Steps {
		if r.fails(s) {
			ids = append(ids, s.ID)
		}
	}
	return ids
}

// State is the run's: running while a step may still move, failed once none may and one
// failed or was blocked, or a gate ended its other outcome with no step branching on it; else
// done.
func (r *Run) State() State {
	bad := false
	for _, s := range r.Steps {
		switch s.State {
		case StateFailed, StateBlocked, StateDone:
			bad = bad || s.State == StateBlocked || r.fails(s)
		case StateSkipped:
		case StateDropped:
			if s.stopsDropped() {
				return StateRunning
			}
		default:
			return StateRunning
		}
	}
	if bad {
		return StateFailed
	}
	if r.Approved == nil || r.Approved.Sha != r.Head {
		return StateAwaiting
	}
	return StateDone
}
