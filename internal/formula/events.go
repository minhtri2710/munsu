package formula

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/task"
)

// Told is what the lead was last told of a run: N counts the messages, Marks is what stood
// then, and Result is when the message that named the run's result was written.
type Told struct {
	N      int       `yaml:"n"`
	Marks  []string  `yaml:"marks,omitempty"`
	Result time.Time `yaml:"result,omitempty"`
}

// marks is what of r the lead must know now, a line each, in munsu's words and ids alone: what a
// seat, a check or a provider said is read with munsu formula status.
func (r *Run) marks() (out []string) {
	for _, s := range r.Steps {
		a, _ := s.current()
		at := ""
		if a.N > 0 {
			at = fmt.Sprintf(", attempt %d", a.N)
		}
		switch {
		case s.State == StateBlocked && r.turning(s):
		case s.State == StateDropped && s.Dropped.Error != "":
			out = append(out, fmt.Sprintf("step %s dropped at %s and its task still runs", s.ID, s.Dropped.Sha))
		case s.State == StateDropped:
			out = append(out, fmt.Sprintf("step %s dropped at %s", s.ID, s.Dropped.Sha))
		case s.State == StateHeld && s.SeatFailed != nil:
			out = append(out, fmt.Sprintf("step %s held%s, on seat %s, generation %d", s.ID, at, s.SeatFailed.Seat, s.SeatFailed.Gen))
		case s.State == StateHeld && s.roundsUp != "":
			out = append(out, fmt.Sprintf("step %s held%s, at its max_rounds on %s", s.ID, at, s.roundsUp))
		case s.State == StateHeld && s.Integration != nil && s.Integration.UUID == a.UUID:
			out = append(out, fmt.Sprintf("step %s held%s at %s", s.ID, at, s.Integration.Sha))
		case s.State == StateHeld, s.State == StateFailed, s.State == StateBlocked:
			out = append(out, fmt.Sprintf("step %s %s%s", s.ID, s.State, at))
		case s.State == StateRunning && s.Repairing != nil && s.Repairing.stuck:
			out = append(out, fmt.Sprintf("the repair of step %s%s cannot be judged", s.ID, at))
		case s.kind() == KindApproval && s.awaits(r.ID) == nil:
			out = append(out, fmt.Sprintf("step %s awaits your decision on %s, revision %d", s.ID, s.Sha, len(s.Attempts)))
		}
	}
	switch st := r.State(); {
	case st == StateAwaiting:
		out = append(out, resultMark+r.Head)
	case st == StateFailed:
		out = append(out, "the run ended failed")
	}
	return out
}

// ResultTold is when the lead was told of r's result, zero until then and while it has none.
func (r *Run) ResultTold() time.Time {
	switch st := r.State(); {
	case st == StateDone, st == StateAwaiting && slices.Contains(r.Told.Marks, resultMark+r.Head):
		return r.Told.Result
	}
	return time.Time{}
}

const resultMark = "the run is awaiting your approval of "

// turning is whether s waits on a gate of a step whose repair may still turn that gate, so that what
// its FAIL blocks is no news yet.
func (r *Run) turning(s RunStep) bool {
	return slices.ContainsFunc(s.edges(), func(id string) bool {
		n := r.Steps[stepIndex(r.Steps, id)]
		if n.Of != "" {
			of := r.Steps[stepIndex(r.Steps, n.Of)]
			if p := of.Repairing; p != nil && !p.stuck && (p.State == RepairWaiting || p.State == RepairRunning || of.launch != nil && of.launch.Kind == KindTask) {
				return true
			}
		}
		return r.turning(n)
	})
}

// tell writes the lead one message with what is new since the last one. What it tells follows from
// r's records, so a watcher that died before it tells the same later; one that died after the
// message, before the write, writes that message's name again, which is there, or, when more is new by
// then, a second one with all of it: at a kill the lead may be told twice, never not at all.
func (r *Run) tell(e task.Env) error {
	now := r.marks()
	if slices.Equal(now, r.Told.Marks) {
		return nil
	}
	fresh := slices.DeleteFunc(slices.Clone(now), func(m string) bool { return slices.Contains(r.Told.Marks, m) })
	if len(fresh) > 0 {
		if err := r.send(e, fresh); err != nil {
			return err
		}
		if slices.Contains(fresh, resultMark+r.Head) {
			r.Told.Result = time.Now().UTC().Truncate(time.Second)
		}
		killPoint("told")
	}
	r.Told.Marks = now
	return r.write(e)
}

// send writes the lead the next message of r.
func (r *Run) send(e task.Env, lines []string) error {
	r.Told.N++
	return task.TellRun(e, r.ID, r.Project, r.Lead, r.Told.N, "formula run "+r.ID+"\n"+strings.Join(lines, "\n")+"\nread it with: munsu formula status "+r.ID+"\n")
}

// tellApproved tells the agent of the chat that leads r that sha was approved, unless it did that
// itself. A lead in a terminal, as that of a closed chat is, runs the approval itself or hears of it
// there. The approval stands whether the agent can be told or not.
func (r *Run) tellApproved(e task.Env, sha string) {
	chat := task.ChatOf(r.Lead)
	if chat == "" || chat == e.Chat {
		return
	}
	if c, err := task.LoadChat(e.Home, chat); err == nil && !c.Closed.IsZero() {
		return
	}
	if err := r.send(e, []string{"its result " + sha + " is approved", "nothing is merged: that stays the Human's to do or to ask for"}); err != nil && e.Warn != nil {
		e.Warn("the agent of the chat was not told of the approval, so tell it in a message: " + err.Error())
	}
}
