package formula

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/minhtri2710/munsu/internal/task"
)

// maxRepairs bounds a task step's repair.
const maxRepairs = 8

// Repair is a claim, written before the writer is restarted on the failed Sha of task run UUID:
// Tree is what that commit holds and Gen the writer's generation the restart replaces. A later
// generation means it started; it is never claimed again.
type Repair struct {
	UUID string `yaml:"uuid"`
	Sha  string `yaml:"sha"`
	Tree string `yaml:"tree"`
	Gen  int    `yaml:"gen"`
}

// RepairEnd is an end of the repair of Sha that only git or the task flock could tell.
type RepairEnd struct {
	UUID string `yaml:"uuid"`
	Sha  string `yaml:"sha"`
	Why  string `yaml:"why"`
}

// RepairStatus is where a task step's repair stands, read from its claims and the task's records.
type RepairStatus struct {
	Used  int    `json:"used"`
	Max   int    `json:"max"`
	Sha   string `json:"sha,omitempty"`
	State string `json:"state,omitempty"`
	Note  string `json:"note,omitempty"`
	// kind tells apart the lead's notices of an end or a pass, and tidy is that a repair left a
	// reservation or a brief to take back.
	kind string
	tidy bool
	// stuck is that it waits on the lead alone: it cannot be judged, or its rounds are used up.
	stuck bool
	// onHold is that it waits for the lead to release its writer.
	onHold bool
}

// Acting is whether munsu itself takes the repair further; else what failed waits on the lead.
func (p *RepairStatus) Acting() bool {
	return p != nil && !p.stuck && !p.onHold && (p.State == RepairDue || p.State == RepairWaiting || p.State == RepairRunning)
}

// The states of a RepairStatus: due has a job for the watcher, the others only report.
const (
	RepairDue     = "due"
	RepairWaiting = "waiting"
	RepairRunning = "running"
	RepairEnded   = "ended"
	RepairPassed  = "passed"
)

// validateRepair checks the chain a task step with repair needs.
func validateRepair(steps []Step, s Step) error {
	triggered := false
	for _, g := range steps {
		if g.Of != s.ID {
			continue
		}
		triggered = triggered || g.Trigger
		if g.kind() == KindApproval {
			continue
		}
		for _, n := range steps {
			if n.When != nil && *n.When == (When{g.ID, OutcomeFail}) {
				return fmt.Errorf("step %q has repair, so step %q cannot branch on the fail of its gate %q; drop that when or the repair", s.ID, n.ID, g.ID)
			}
		}
	}
	if !triggered {
		return fmt.Errorf("step %q has repair but no check or review step of it with trigger: true; add one", s.ID)
	}
	return nil
}

// triggered are the gates of task step id the watcher runs on its own.
func (r *Run) triggered(id string) []Step {
	var out []Step
	for _, g := range r.Steps {
		if g.Of == id && g.Trigger && g.State != StateSkipped {
			out = append(out, g.Step)
		}
	}
	return out
}

func (s *RunStep) claim(uuid, sha string) *Repair {
	i := slices.IndexFunc(s.Repairs, func(c Repair) bool { return c.UUID == uuid && c.Sha == sha })
	if i < 0 {
		return nil
	}
	return &s.Repairs[i]
}

// failedAt is the commit of t a repair is for, "" for none: the writer's latest answered hand-in
// when it never became the current one and its recorded checks failed, else the current hand-in
// a triggered gate fails. A check that could not run is nobody's to repair.
func failedAt(e task.Env, t *task.Task, gates []Step) (string, error) {
	w, err := t.RepairWriter()
	if err != nil {
		return "", err
	}
	hand, err := t.HandInSha()
	if err != nil {
		return "", err
	}
	if w.Refused && w.LastSha != hand {
		if !shaRE().MatchString(w.LastSha) || !slices.ContainsFunc(gates, func(g Step) bool { return g.kind() == KindCheck }) || t.Gate(e, w.LastSha).State != task.GateFailed {
			return "", nil
		}
		return repairable(t, w.LastSha)
	}
	if hand == "" {
		return "", nil
	}
	for _, g := range gates {
		if o, _ := judge(e, g.kind(), t, hand); o == OutcomeFail {
			return repairable(t, hand)
		}
	}
	return "", nil
}

func repairable(t *task.Task, sha string) (string, error) {
	_, notRun, err := t.FailedChecks(sha)
	if err != nil || notRun {
		return "", err
	}
	return sha, nil
}

// briefHolds is whether a repair brief still names what failed: the step's latest claim of run
// uuid is of the commit a repair is for now.
func (s *RunStep) briefHolds(uuid, sha string) bool {
	n := len(s.Repairs)
	return n > 0 && s.Repairs[n-1].UUID == uuid && s.Repairs[n-1].Sha == sha
}

// repairs reads where each task step's repair stands and sets the launch of the job it needs.
func (r *Run) repairs(e task.Env) {
	for i := range r.Steps {
		s := &r.Steps[i]
		s.Repairing = nil
		if s.Repair == 0 {
			continue
		}
		p := &RepairStatus{Used: len(s.Repairs), Max: s.Repair}
		s.Repairing = p
		a, ok := s.current()
		if !ok || s.State != StateRunning || a.Replaced != nil {
			continue
		}
		if err := r.assess(e, s, a, p); err != nil {
			p.State, p.stuck, p.Note = RepairWaiting, true, fmt.Sprintf("repair of task %s cannot be judged: %v", a.Task, err)
			continue
		}
		if p.State == RepairDue || p.kind != "" && !told(e, a, p) || p.tidy {
			s.launch = &Launch{Run: r.ID, Step: s.ID, Task: a.Task, UUID: a.UUID, Sha: p.Sha, Kind: KindTask}
		}
	}
}

// told is whether the lead has the notice of p's end or pass, so no job posts it again.
func told(e task.Env, a Attempt, p *RepairStatus) bool {
	t, err := task.LoadAs(e, a.Task, a.UUID)
	return err == nil && t.Told(e, p.Sha, p.kind)
}

func (r *Run) assess(e task.Env, s *RunStep, a Attempt, p *RepairStatus) error {
	t, err := task.LoadAs(e, a.Task, a.UUID)
	if err != nil || t.Dir() != task.DirOf(e.Home, a.Task) {
		return err
	}
	gates := r.triggered(s.ID)
	sha, err := failedAt(e, t, gates)
	if err != nil {
		return err
	}
	w, err := t.RepairWriter()
	if err != nil {
		return err
	}
	p.tidy = w.Reserved > w.Gen || w.Briefed && !w.Busy && !s.briefHolds(a.UUID, sha)
	claimed := slices.ContainsFunc(s.Repairs, func(c Repair) bool { return c.UUID == a.UUID })
	if sha == "" {
		hand, err := t.HandInSha()
		if err != nil {
			return err
		}
		// The gates were read before the hand-in: a FAIL that a new one or a dismissal overtook since
		// is judged again at the next pass, and until then what it blocks is no news.
		if slices.ContainsFunc(gates, func(g Step) bool {
			at := r.Steps[stepIndex(r.Steps, g.ID)]
			o, _ := judge(e, g.kind(), t, hand)
			return at.State == StateDone && at.Outcome == OutcomeFail && o != OutcomeFail
		}) {
			p.State, p.Note = RepairWaiting, "the hand-in changed; its gates judge it again"
			return nil
		}
		if !claimed {
			return nil
		}
		if w.Refused && w.LastSha != hand && !w.Busy {
			// The lead has the refusal's notice already.
			p.Sha, p.State, p.Note = w.LastSha, RepairEnded, "the writer's new hand-in was refused; see its refusal notice"
			return nil
		}
		if hand == "" {
			return nil
		}
		// A claimed commit that passes had its FAIL dismissed: nothing repaired it.
		if s.claim(a.UUID, hand) != nil || w.Busy {
			return nil
		}
		// The run says so only once it recorded every triggered gate's pass, so the approval
		// after them reads as awaiting the lead.
		for _, g := range gates {
			if at := r.Steps[stepIndex(r.Steps, g.ID)]; at.State != StateDone || at.Outcome != OutcomePass || at.Sha != hand {
				return nil
			}
		}
		p.Sha, p.State, p.Note = hand, RepairPassed, "the repaired commit passes its triggered gates"
		// Only an approval step running at this commit awaits the lead: another gate it needs may
		// still be out, or the lead has decided.
		if slices.ContainsFunc(r.Steps, func(g RunStep) bool {
			return g.Of == s.ID && g.kind() == KindApproval && g.State == StateRunning && g.Sha == hand
		}) {
			p.kind, p.Note = "passed", "the repaired commit passes and awaits your approval; see munsu formula status "+r.ID
		}
		return nil
	}
	p.Sha = sha
	c := s.claim(a.UUID, sha)
	if end := s.Ended; end != nil && end.UUID == a.UUID && end.Sha == sha && (c == nil || w.Gen == c.Gen) {
		p.State, p.Note = RepairEnded, end.Why
		return nil
	}
	restart := "munsu restart " + a.Task + "/" + w.Seat
	ended := func(kind, why string) {
		p.State, p.kind, p.Note = RepairEnded, kind, why+"; fix it yourself or run "+restart
	}
	if c != nil {
		switch {
		case w.Gen == c.Gen:
			p.State, p.Note = RepairDue, "a repair is in progress or was interrupted"
		case w.Busy:
			p.State, p.Note = RepairRunning, "waiting for the writer's run to start or end"
		default:
			ended("nonew", "the repair's turn ended with no new commit handed in; its exit notice says why")
		}
		return nil
	}
	repeated, err := t.RepeatedFail(sha)
	if err != nil {
		return err
	}
	_, open, err := t.CurrentRound()
	if err != nil {
		return err
	}
	up := t.RoundsUp()
	if up != nil && !errors.Is(up, task.ErrRounds) {
		return up
	}
	switch {
	case up != nil:
		// The FAIL's notice told the lead.
		p.State, p.stuck, p.Note = RepairWaiting, true, up.Error()
	case len(s.Repairs) >= s.Repair:
		ended("limit", fmt.Sprintf("%d of %d repairs are used", len(s.Repairs), s.Repair))
	case w.Gen > w.LastGen:
		p.State, p.Note = RepairEnded, "the writer was restarted after it handed this commit in; repair goes on from its next hand-in"
	case repeated != "":
		ended("repeated", repeated)
	case w.Held:
		p.State, p.onHold, p.Note = RepairWaiting, true, "the writer is on hold; releasing it starts the repair, and dismissing the FAIL or stopping the task prevents it"
	case open:
		p.State, p.Note = RepairWaiting, "a review round is open"
	case w.Busy:
		p.State, p.Note = RepairWaiting, "the writer's run or hand-in is not settled"
	case s.Budget != nil && s.Budget.UUID == a.UUID && s.Budget.Sha == sha && s.Budget.Waiting(e):
		p.State, p.Note = RepairWaiting, s.Budget.String()
	default:
		p.State = RepairDue
	}
	return nil
}

// repair is Start of a launch of a task step: it restarts the writer on the failed commit, or
// tells the lead how its repair ended.
func (l Launch) repair(ctx context.Context, e task.Env) error {
	var gates []Step
	var trees []string
	var claimed int
	var p *RepairStatus
	step := func(f func(r *Run, s *RunStep, a Attempt) error) error { return l.step(e, f) }
	err := step(func(r *Run, s *RunStep, a Attempt) error {
		if s.launch == nil || *s.launch != l {
			return nil
		}
		p, gates = s.Repairing, r.triggered(s.ID)
		for _, c := range s.Repairs {
			trees = append(trees, c.Tree)
		}
		if c := s.claim(l.UUID, l.Sha); c != nil {
			claimed = c.Gen
		}
		return nil
	})
	if err != nil || p == nil || ctx.Err() != nil {
		return err
	}
	ref, workflow := task.TaskRef{ID: l.Task, UUID: l.UUID}, l.Run+"/"+l.Step
	if p.tidy {
		err := task.TidyRepair(e, ref, workflow, func(t *task.Task) (ok bool, err error) {
			sha, err := failedAt(e, t, gates)
			if err != nil {
				return false, err
			}
			// step sets ok, so it runs before ok is read.
			err = step(func(_ *Run, s *RunStep, a Attempt) error {
				ok = s.briefHolds(a.UUID, sha)
				return nil
			})
			return ok, err
		})
		if errors.Is(err, task.ErrRepairWait) {
			return nil
		}
		if err != nil || p.State != RepairDue && p.kind == "" {
			// The tidying was the whole job.
			return err
		}
	}
	tell := func(kind, text string) error {
		t, err := task.LoadAs(e, l.Task, l.UUID)
		if err != nil {
			return err
		}
		used, allowed := 0, 0
		if err := step(func(_ *Run, s *RunStep, _ Attempt) error {
			used, allowed = len(s.Repairs), s.Repair
			return nil
		}); err != nil {
			return err
		}
		return t.TellLead(e, l.Sha, kind, fmt.Sprintf("formula run %s step %s, commit %s, repairs %d of %d used: %s", l.Run, l.Step, l.Sha, used, allowed, text))
	}
	if p.State != RepairDue {
		return tell(p.kind, p.Note)
	}
	wait := task.BudgetTimer(e)
	err = task.RepairHandIn(ctx, e, task.RepairAsk{
		Ref: ref, Workflow: workflow, Sha: l.Sha, Claimed: claimed, Trees: trees,
		Failing: func(t *task.Task) (bool, error) {
			sha, err := failedAt(e, t, gates)
			if err != nil || sha != l.Sha {
				return false, err
			}
			repeated, err := t.RepeatedFail(sha)
			return repeated == "", err
		},
		Claim: func(tree string, gen int) error {
			done := false
			err := step(func(r *Run, s *RunStep, _ Attempt) error {
				if s.State != StateRunning || s.claim(l.UUID, l.Sha) != nil || len(s.Repairs) >= s.Repair {
					return nil
				}
				s.Repairs = append(s.Repairs, Repair{l.UUID, l.Sha, tree, gen})
				s.Budget, done = nil, true
				return r.write(e)
			})
			if err == nil && !done {
				err = task.ErrRepairWait
			}
			return err
		},
	})
	var end *task.RepairEnded
	switch {
	case errors.Is(err, task.ErrRepairWait):
		return nil
	case errors.As(err, &end):
		// The notice goes first: a crash before the end is stored posts it again, once.
		kind := "blocked"
		if claimed != 0 {
			kind = "interrupted"
		}
		if err := step(func(r *Run, s *RunStep, _ Attempt) error {
			if s.claim(l.UUID, l.Sha) != nil {
				kind = "interrupted"
			}
			return nil
		}); err != nil {
			return err
		}
		if err := tell(kind, end.Why); err != nil {
			return err
		}
		return step(func(r *Run, s *RunStep, _ Attempt) error {
			s.Ended = &RepairEnd{l.UUID, l.Sha, end.Why}
			return r.write(e)
		})
	case errors.Is(err, task.ErrBudget):
		why, again := "", false
		if serr := step(func(r *Run, s *RunStep, _ Attempt) error {
			again = s.Budget != nil && s.Budget.UUID == l.UUID && s.Budget.Sha == l.Sha
			s.Budget = &gateWait{l, *wait(err)}
			why = s.Budget.Reason
			return r.write(e)
		}); serr != nil {
			return serr
		}
		// A pending run is counted within the first wait; only a refusal that lasts is told.
		if again {
			return tell("budget", "the repair waits for budget: "+why)
		}
		return nil
	}
	return err
}
