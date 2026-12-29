package formula

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/minhtri2710/munsu/internal/redact"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/task"
)

// Approval is the final yes to a run's result: the head of its branch, whole.
type Approval struct {
	Sha string    `yaml:"sha" json:"sha"`
	At  time.Time `yaml:"at" json:"at"`
}

// ApproveRun records the final approval of sha, the head of run id, once every step settled well.
// It moves no ref: the merge into the project's branch is the Human's, by MergeCommand or MergeRun.
func ApproveRun(ctx context.Context, e task.Env, id, sha string) (*Run, error) {
	if err := leadOnly(e, "approves a run's result"); err != nil {
		return nil, err
	}
	var out *Run
	err := locked(e, id, func(r *Run) error {
		if err := r.read(e); err != nil {
			return err
		}
		out = r
		if sha != r.Head {
			return r.stale(sha)
		}
		switch st := r.State(); st {
		case StateDone:
			return nil
		case StateAwaiting:
		default:
			return &refusal.Refusal{Why: fmt.Sprintf("formula run %s is %s, and only the result of one that is awaiting is approved", id, st), Step: "run munsu formula status " + id}
		}
		if err := r.known(e); err != nil {
			return err
		}
		tip, err := r.branch().Tip(ctx, e)
		if err != nil {
			return err
		}
		if tip != r.Head {
			return task.RunHead{Branch: r.Branch, Sha: r.Head}.Moved(e, r.Project, tip, "approve it again")
		}
		r.Approved = &Approval{sha, time.Now().UTC().Truncate(time.Second)}
		// Told before it is recorded: after a kill between the two the run still awaits, and approving it
		// again writes that same message.
		r.tellAgent(e, "approval", "its result "+sha+" is approved", "nothing is merged: that stays the Human's to do or to ask for")
		return r.write(e)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// MergeRun merges sha, the approved result of run id, into its base branch, at base, in the project's
// checkout, as the Human's button does and no command. Merged already, it does nothing.
func MergeRun(ctx context.Context, e task.Env, id, sha, base string) (*Run, error) {
	if err := leadOnly(e, "merges a run's result"); err != nil {
		return nil, err
	}
	var out *Run
	err := locked(e, id, func(r *Run) error {
		if err := r.read(e); err != nil {
			return err
		}
		out = r
		switch st := r.State(); {
		case sha != r.Head:
			return r.stale(sha)
		case st != StateDone || r.Approved == nil:
			return &refusal.Refusal{Why: fmt.Sprintf("the result of formula run %s is not approved", id), Step: "approve it first"}
		}
		if err := r.known(e); err != nil {
			return err
		}
		if p, err := r.branch().Primary(ctx, e, r.BaseBranch, sha); err != nil || p.Held {
			return err
		}
		tip, err := r.branch().Tip(ctx, e)
		if err != nil {
			return err
		}
		if tip != sha {
			return task.RunHead{Branch: r.Branch, Sha: sha}.Moved(e, r.Project, tip, "merge it again")
		}
		merge, err := r.branch().Land(ctx, e, id, r.BaseBranch, base, sha)
		if err != nil {
			return err
		}
		r.tellAgent(e, "merge", "its result "+sha+" is merged into "+r.BaseBranch+" as "+merge, "on this machine alone: nothing is pushed")
		if err := r.write(e); err != nil && e.Warn != nil {
			e.Warn("it is merged, and munsu could not record that its agent was told: " + err.Error())
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (r *Run) stale(sha string) error {
	return &refusal.Refusal{Why: fmt.Sprintf("the result of formula run %s is %s, not %s", r.ID, r.Head, sha), Step: "read the run again with munsu formula status " + r.ID}
}

// MergeCommand is how the Human takes a run's result into its base branch: Command, "" until the
// result is approved, while the branch is gone or the checkout is on none, and once the branch holds
// the result, Notes, what to know before, and After, what can go once Command has run.
type MergeCommand struct {
	Command string   `json:"command,omitempty"`
	Notes   []string `json:"notes,omitempty"`
	After   string   `json:"after,omitempty"`
	// Base is where the base branch is, "" for gone, and Held whether it holds the result. Then Lost
	// are the Notes that warn of work it does not hold, and Spare deletes the run's branch.
	Base  string   `json:"-"`
	Held  bool     `json:"-"`
	Lost  []string `json:"-"`
	Spare string   `json:"-"`
}

// MergeCommand reads how r's result, once every step settled well, goes into its base branch.
func (r *Run) MergeCommand(ctx context.Context, e task.Env) (m MergeCommand, err error) {
	st := r.State()
	if st != StateAwaiting && st != StateDone {
		return m, nil
	}
	note := func(format string, args ...any) { m.Notes = append(m.Notes, fmt.Sprintf(format, args...)) }
	for _, s := range r.Steps {
		if d := s.Dropped; d != nil {
			runs := ""
			if d.Error != "" {
				runs = fmt.Sprintf("; its task still runs, and munsu formula retry %s %s stops it", r.ID, s.ID)
			}
			note("the work of step %s is NOT in the result: %s ended %s on %s%s", s.ID, d.Gate, d.Outcome, d.Sha, runs)
		}
	}
	if err := r.known(e); err != nil {
		return m, err
	}
	p, err := r.branch().Primary(ctx, e, r.BaseBranch, r.Head)
	if err != nil {
		return m, err
	}
	m.Base, m.Held = p.Base, p.Held
	git, base, name := "git -C "+task.ShellArg(p.Path), task.ShellArg(r.BaseBranch), redact.Shown(r.BaseBranch)
	if p.Held {
		m.Lost = slices.Clone(m.Notes)
		note("%s holds %s, so there is nothing to merge", name, r.Head)
		if st == StateDone {
			m.Spare = fmt.Sprintf("%s branch -D %s", git, r.Branch)
			note("the run's branch can go: %s", m.Spare)
		}
		return m, nil
	}
	if p.Base == "" {
		note("branch %s is gone from %s; make it again first, then munsu gives the merge command", name, p.Path)
	} else if p.Base != r.Base {
		note("%s moved from %s to %s since the run began, so the merge can conflict and its result was not checked", name, r.Base, p.Base)
	}
	if p.On == "" {
		note("%s is on no branch, so a switch would leave commits made there behind; put them on one with %s switch -c NAME, or leave them with %s switch %s, then munsu gives the merge command", p.Path, git, git, base)
	} else if p.On != r.BaseBranch {
		note("%s is on %s, not %s; the command switches it", p.Path, redact.Shown(p.On), name)
	}
	if p.Dirty > 0 {
		note("%s has %d uncommitted or untracked files; commit them first", p.Path, p.Dirty)
	}
	// A switch to a branch that is gone can make one from a remote's of that name.
	if st == StateDone && p.Base != "" && p.On != "" {
		m.Command = fmt.Sprintf("%s switch %s && %[1]s merge --no-ff %[3]s", git, base, r.Head)
		m.After = fmt.Sprintf("once it is merged the run's branch can go: %s branch -D %s", git, r.Branch)
	}
	return m, nil
}

// RunChanges is what a run's branch changes, from Base to Sha. Cut says the list is not whole.
type RunChanges struct {
	Base  string             `json:"base"`
	Sha   string             `json:"sha"`
	Files []task.ChangedFile `json:"files"`
	Cut   string             `json:"cut,omitempty"`
}

// Changes lists the files that run id changes, up to its recorded head.
func Changes(ctx context.Context, e task.Env, id string) (c RunChanges, err error) {
	r, err := result(e, id)
	if err != nil {
		return c, err
	}
	c.Base, c.Sha = r.Base, r.Head
	c.Files, c.Cut, err = r.branch().Changes(ctx, e, r.Base, r.Head)
	return c, err
}

// Diff is the diff of one of the files Changes listed at sha, refused once the run's head is another.
func Diff(ctx context.Context, e task.Env, id, sha, file string) (task.FileDiff, error) {
	r, err := result(e, id)
	if err != nil {
		return task.FileDiff{}, err
	}
	if sha != r.Head {
		return task.FileDiff{}, r.stale(sha)
	}
	d, err := r.branch().Diff(ctx, e, r.Base, sha, file)
	d.UUID = r.ID
	return d, err
}

func result(e task.Env, id string) (*Run, error) {
	if err := leadOnly(e, "reads a run's changes"); err != nil {
		return nil, err
	}
	r, err := ReadRun(e, id)
	if err != nil {
		return nil, err
	}
	return r, r.known(e)
}
