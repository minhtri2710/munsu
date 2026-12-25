package formula

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/task"
)

// inspect runs before settling downstream steps. A stored pass is not authority to
// launch another task if the records it relied on are missing or no longer pass.
func (r *Run) inspect(e task.Env, s *RunStep) {
	a, _ := r.Steps[stepIndex(r.Steps, s.Of)].current()
	if s.kind() == KindApproval {
		if s.State == StateRunning {
			s.Error = fmt.Sprintf("awaits the lead: munsu formula approve %s %s --task %s --sha %s --revision %d, or reject, then munsu formula confirm", r.ID, s.ID, a.Task, s.Sha, len(s.Attempts))
		}
		return
	}
	t, err := task.LoadAs(e, a.Task, a.UUID)
	if err != nil {
		s.State, s.Outcome, s.Error = StateRunning, "", fmt.Sprintf("task %s cannot be read: %v", a.Task, err)
		return
	}
	o, why := judge(e, s.kind(), t, s.Sha)
	if s.State == StateDone {
		if s.Outcome == o {
			return
		}
		// A changed verdict (including a dismissed FAIL) only counts once recorded.
		s.State, s.Outcome = StateRunning, ""
	}
	s.decided, s.Error = o, why
	if !s.Trigger || o != "" || len(s.Attempts) >= maxDecisions {
		return
	}
	l := Launch{Run: r.ID, Step: s.ID, Task: a.Task, UUID: a.UUID, Sha: s.Sha, Kind: s.Kind}
	if t.Workflow != r.ID+"/"+s.Of || t.Project != r.Project || t.Dir() != task.DirOf(e.Home, a.Task) {
		s.Error = "automatic launch needs the live task of this workflow; " + why
		return
	}
	if s.Kind == KindReview {
		if rd, open, err := t.CurrentRound(); err != nil || open {
			s.Error = fmt.Sprintf("inspect the current round of %s with munsu ls %s", a.Task, a.Task)
			if open {
				s.Error = fmt.Sprintf("waiting for round %d on %s", rd.N, rd.Sha)
			}
			return
		}
		if !t.Layout.ReviewOnDemand {
			s.Error = "automatic launch requires on-demand review; " + why
			return
		}
		if h, err := t.Unreviewed(); err != nil || h != s.Sha {
			return
		}
		if g := t.Gate(e, s.Sha); !g.Green() {
			s.Error = fmt.Sprintf("%v; run munsu check --task %s", g.Err, a.Task)
			return
		}
	} else if g := t.Gate(e, s.Sha); g.State != task.GateMissing && g.State != task.GateStale {
		return
	}
	if w := s.Budget; w != nil && w.Launch == l && w.Waiting(e) {
		s.Error = w.String()
		return
	}
	for _, other := range r.Steps {
		for _, prior := range other.Fired {
			if prior.UUID == l.UUID && prior.Sha == l.Sha && prior.Kind == l.Kind {
				s.Error = "automatic launch in progress or indeterminate; inspect munsu ls " + a.Task + " before retrying manually: " + why
				return
			}
		}
	}
	if len(s.Fired) >= maxDecisions {
		s.Error = "automatic launch limit reached; " + why
		return
	}
	s.launch, s.Error = &l, "waiting for the watcher to run "+string(s.Kind)+"; check munsu doctor if the watcher is not ready"
}

// Launch is a watcher job pinned to one task attempt and hand-in: a triggered gate's, or with
// Kind KindTask a task step's repair. The claim is
// durable before the run lock is dropped; only real task evidence completes it.
type Launch struct {
	Run, Step, Task, UUID, Sha string
	Kind                       Kind
}

type gateWait struct {
	Launch
	task.BudgetWait
}

func (l Launch) Start(ctx context.Context, e task.Env) error {
	if l.Kind == KindTask {
		return l.repair(ctx, e)
	}
	var workflow string
	err := locked(e, l.Run, func(r *Run) error {
		if err := r.read(e); err != nil {
			return err
		}
		for i := range r.Steps {
			s := &r.Steps[i]
			if s.launch != nil && *s.launch == l {
				if err := ctx.Err(); err != nil {
					return err
				}
				s.Budget = nil
				s.Fired = append(s.Fired, l)
				workflow = r.ID + "/" + s.Of
				return r.write(e)
			}
		}
		return nil
	})
	if err != nil || workflow == "" {
		return err
	}
	ref := task.TaskRef{ID: l.Task, UUID: l.UUID}
	if l.Kind == KindReview {
		wait := task.BudgetTimer(e)
		err := task.ReviewHandIn(ctx, e, ref, workflow, l.Sha)
		if !errors.Is(err, task.ErrRoundBudget) {
			return err
		}
		return locked(e, l.Run, func(r *Run) error {
			if readErr := r.read(e); readErr != nil {
				return readErr
			}
			for i := range r.Steps {
				s := &r.Steps[i]
				if s.ID != l.Step {
					continue
				}
				if j := slices.Index(s.Fired, l); j >= 0 {
					s.Fired = slices.Delete(s.Fired, j, j+1)
					if s.Sha == l.Sha && r.Steps[stepIndex(r.Steps, s.Of)].uuid() == l.UUID {
						s.Budget = &gateWait{l, *wait(err)}
					}
					return r.write(e)
				}
			}
			return nil
		})
	}
	return task.CheckHandIn(ctx, e, ref, workflow, l.Sha)
}

// judge is the outcome of the check or review gate kind on t at sha, as its records read now.
func judge(e task.Env, kind Kind, t *task.Task, sha string) (Outcome, string) {
	if kind == KindCheck {
		return checkOutcome(e, t, sha)
	}
	return reviewOutcome(t, sha)
}

// checkOutcome is the required-checks gate of t at sha as task.Gate reads it: pass, fail, or
// none yet with why. A project with no required checks has nothing to pass: it never decides.
func checkOutcome(e task.Env, t *task.Task, sha string) (Outcome, string) {
	g := t.Gate(e, sha)
	switch g.State {
	case task.GatePassed:
		return OutcomePass, ""
	case task.GateFailed:
		return OutcomeFail, g.Err.Error()
	case task.GateNone:
		return "", fmt.Sprintf("project %s has no required_checks; configure them in config.yaml before this step can pass", t.Project)
	case task.GateMissing, task.GateStale:
		return "", fmt.Sprintf("%v; run munsu check --task %s", g.Err, t.ID)
	}
	return "", g.Err.Error()
}

// reviewOutcome is the review of t at sha: pass once a round passed it that no later round
// failed, a FAIL no dismissal lifted fails it, and an open, stalled or missing round waits.
func reviewOutcome(t *task.Task, sha string) (Outcome, string) {
	passed, rs, err := t.Passed()
	if err != nil {
		return "", fmt.Sprintf("the rounds of %s cannot be read: %v", t.ID, err)
	}
	for _, rd := range passed {
		if rd.Sha == sha {
			return OutcomePass, ""
		}
	}
	if err := t.Failed(rs, sha); err != nil {
		return OutcomeFail, err.Error()
	}
	return "", fmt.Sprintf("no round passed %s yet; munsu review %s opens one", sha, t.ID)
}

// confirmTTL is how long a requested decision may be confirmed.
const confirmTTL = 10 * time.Minute

// Pending is a decision the lead requested on an approval step and has not confirmed: the
// outcome, the attempt (task and uuid), hand-in sha and revision it was requested on, and when
// munsu minted it to expire. Only Confirm with its ID applies it, once, before Expires, while
// each binding still holds; a new request replaces it. The expiry bounds the confirmation alone:
// a decision confirmed in time stands until a new attempt or hand-in voids it.
type Pending struct {
	ID       string    `yaml:"id" json:"id"`
	Outcome  Outcome   `yaml:"outcome" json:"outcome"`
	Task     string    `yaml:"task" json:"task"`
	UUID     string    `yaml:"uuid" json:"-"`
	Sha      string    `yaml:"sha" json:"sha"`
	Revision int       `yaml:"revision" json:"revision"`
	Expires  time.Time `yaml:"expires" json:"expires"`
}

// Ask is the lead's request to approve or reject the hand-in an approval step awaits, bound to
// what munsu formula status showed: the attempt's task, the sha and the step's revision.
type Ask struct {
	Run, Step, Task, Sha string
	Revision             int
	Approve              bool
}

// Request records a's decision as the step's pending one, with an id and an expiry munsu mints
// from clock, once a's bindings hold under the run lock.
func Request(e task.Env, a Ask, clock func() time.Time) (*Pending, error) {
	var out *Pending
	err := decision(e, a.Run, a.Step, func(r *Run, s *RunStep, o Attempt) error {
		switch {
		case a.Task != o.Task:
			return stale(a.Run, a.Step, fmt.Sprintf("it awaits attempt %s, not %s", o.Task, a.Task))
		case a.Sha != s.Sha:
			return stale(a.Run, a.Step, fmt.Sprintf("its hand-in is %s, not %s", s.Sha, a.Sha))
		case a.Revision != len(s.Attempts):
			return stale(a.Run, a.Step, fmt.Sprintf("it is at revision %d, not %d", len(s.Attempts), a.Revision))
		}
		s.Pending = &Pending{ID: task.NewUUID(), Outcome: verdict(a.Approve), Task: o.Task, UUID: o.UUID, Sha: s.Sha, Revision: len(s.Attempts),
			Expires: clock().Add(confirmTTL).UTC().Truncate(time.Second)}
		out = s.Pending
		return r.write(e)
	})
	return out, err
}

// Confirm applies the step's pending request id under the run lock, with the clock read once
// that lock is held: the request must be the step's latest, not expired, and still on the
// step's current attempt, hand-in and revision. It is applied once.
func Confirm(e task.Env, run, step, id string, clock func() time.Time) (*Run, error) {
	var out *Run
	err := decision(e, run, step, func(r *Run, s *RunStep, o Attempt) error {
		p := s.Pending
		why := ""
		switch {
		case p == nil || p.ID != id:
			why = "it holds no pending request " + id
		case !clock().Before(p.Expires):
			why = "request " + id + " expired at " + p.Expires.UTC().Format(time.RFC3339)
		case p.Task != o.Task || p.UUID != o.UUID:
			why = fmt.Sprintf("request %s was on attempt %s, and it awaits another run of %s now", id, p.Task, o.Task)
		case p.Sha != s.Sha:
			why = fmt.Sprintf("request %s was on %s, and its hand-in is %s now", id, p.Sha, s.Sha)
		case p.Revision != len(s.Attempts):
			why = fmt.Sprintf("request %s was at revision %d, and it is at %d now", id, p.Revision, len(s.Attempts))
		}
		if why != "" {
			return &refusal.Refusal{Why: fmt.Sprintf("step %s of run %s: %s", step, run, why),
				Step: "read the run again with munsu formula status " + run + " and request the decision again"}
		}
		s.Attempts = append(s.Attempts, Attempt{N: len(s.Attempts) + 1, Task: o.Task, UUID: o.UUID, Sha: p.Sha, Outcome: p.Outcome})
		s.Pending = nil
		if err := r.write(e); err != nil {
			return err
		}
		if err := r.advance(e); err != nil {
			return err
		}
		out = r
		return nil
	})
	return out, err
}

func verdict(approve bool) Outcome {
	if approve {
		return OutcomeApproved
	}
	return OutcomeRejected
}

func stale(run, step, why string) error {
	return &refusal.Refusal{Why: fmt.Sprintf("step %s of run %s: %s", step, run, why), Step: "read the run again with munsu formula status " + run}
}

// decision runs f under the run lock on the approval step that awaits the lead, with the of
// step's current attempt. Only the lead decides; a seat never does.
func decision(e task.Env, run, step string, f func(r *Run, s *RunStep, o Attempt) error) error {
	if e.Seat != "" {
		return &refusal.Refusal{Why: fmt.Sprintf("only the lead approves a formula step, and %s/%s is a seat", e.Task, e.Seat), Step: task.Step(e.Up(), "ask %s")}
	}
	return locked(e, run, func(r *Run) error {
		if err := r.read(e); err != nil {
			return err
		}
		i := stepIndex(r.Steps, step)
		if i < 0 {
			return &refusal.Refusal{Why: fmt.Sprintf("formula run %s has no step %q", run, step), Step: "read the run again with munsu formula status " + run}
		}
		s := &r.Steps[i]
		if err := s.awaits(run); err != nil {
			return err
		}
		o, _ := r.Steps[stepIndex(r.Steps, s.Of)].current()
		return f(r, s, o)
	})
}

// awaits is why step s of run awaits no decision of the lead, nil when it awaits one.
func (s RunStep) awaits(run string) error {
	switch {
	case s.kind() != KindApproval:
		return stale(run, s.ID, fmt.Sprintf("it is a %s step; only an approval step is decided", s.kind()))
	case len(s.Attempts) >= maxDecisions:
		return stale(run, s.ID, fmt.Sprintf("it holds %d decisions, its most; retry its task step %s", maxDecisions, s.Of))
	case s.State != StateRunning:
		return stale(run, s.ID, fmt.Sprintf("it is %s, not awaiting a decision", s.State))
	case s.Sha == "":
		return stale(run, s.ID, s.Error)
	}
	return nil
}

// DeliveryGate is task.Env.WorkflowGate: a delivery of t at sha goes on only while t is its
// step's current attempt and each gate step on that step passed or approved sha itself, and a
// check or review gate's records still pass it.
func DeliveryGate(e task.Env, t *task.Task, sha string) error {
	id, step, ok := strings.Cut(t.Workflow, "/")
	refuse := func(why string) error {
		return &refusal.Refusal{Why: fmt.Sprintf("task %s is not delivered: %s", t.ID, why), Step: "munsu formula status " + id + " names what it waits on"}
	}
	if !ok {
		return refuse(fmt.Sprintf("its workflow %q names no run and step", t.Workflow))
	}
	r, err := ReadRun(e, id)
	if err != nil {
		return refuse(err.Error())
	}
	i := stepIndex(r.Steps, step)
	if i < 0 {
		return refuse(fmt.Sprintf("formula run %s has no step %q", id, step))
	}
	if a, ok := r.Steps[i].current(); !ok || a.Task != t.ID || a.UUID != t.UUID {
		return refuse(fmt.Sprintf("it is not the current attempt of step %s", step))
	}
	var gates []string
	for _, g := range r.Steps {
		if g.Of != step || !g.kind().gate() {
			continue
		}
		gates = append(gates, g.ID)
		a, _ := g.current()
		switch {
		case g.State != StateDone:
			if a.Outcome == OutcomePass && g.Sha == a.Sha {
				return refuse(fmt.Sprintf("gate %s no longer passes %s: %s", g.ID, sha, g.Error))
			}
			return refuse(fmt.Sprintf("gate %s is %s", g.ID, g.State))
		case g.Outcome != outcomes[g.kind()][0]:
			return refuse(fmt.Sprintf("gate %s ended %s", g.ID, g.Outcome))
		case a.Sha != sha:
			return refuse(fmt.Sprintf("gate %s judged %s, not %s", g.ID, a.Sha, sha))
		case g.kind() != KindApproval:
			if o, why := judge(e, g.kind(), t, sha); o != OutcomePass {
				return refuse(fmt.Sprintf("gate %s no longer passes %s: %s", g.ID, sha, why))
			}
		}
	}
	if len(gates) == 0 {
		return refuse(fmt.Sprintf("step %s has no gate", step))
	}
	return nil
}

// gated is whether a gate step judges the task step id, whose tasks then carry their workflow.
func (r *Run) gated(id string) bool {
	return slices.ContainsFunc(r.Steps, func(s RunStep) bool { return s.Of == id && s.kind().gate() })
}
