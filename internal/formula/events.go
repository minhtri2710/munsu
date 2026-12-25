package formula

import (
	"fmt"
	"slices"
	"strings"

	"github.com/minhtri2710/munsu/internal/task"
)

// Told is what the lead was last told of a run: N counts the messages, and Marks is what stood then.
type Told struct {
	N     int      `yaml:"n"`
	Marks []string `yaml:"marks,omitempty"`
}

// marks is what of r the lead must know now, a line each, in munsu's words and ids alone: what a
// seat, a check or a provider said is read with munsu formula status.
func (r *Run) marks() (out []string) {
	// What a FAIL blocks is no news while a repair may still turn it.
	repair := slices.ContainsFunc(r.Steps, func(s RunStep) bool {
		p := s.Repairing
		return p != nil && (p.State == RepairWaiting || p.State == RepairRunning || s.launch != nil && s.launch.Kind == KindTask)
	})
	for _, s := range r.Steps {
		a, _ := s.current()
		at := ""
		if a.N > 0 {
			at = fmt.Sprintf(", attempt %d", a.N)
		}
		switch {
		case s.State == StateBlocked && repair:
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
		case s.kind() == KindApproval && s.awaits(r.ID) == nil:
			out = append(out, fmt.Sprintf("step %s awaits your decision on %s, revision %d", s.ID, s.Sha, len(s.Attempts)))
		}
	}
	switch st := r.State(); {
	case st == StateAwaiting:
		out = append(out, "the run is awaiting your approval of "+r.Head)
	case st == StateFailed:
		out = append(out, "the run ended failed")
	}
	return out
}

// tell writes the lead one message with what is new since the last one. What it tells follows from
// r's records, so a watcher that died before it tells the same later; one that died after the
// message, before the write, writes that message's name again, which is there.
func (r *Run) tell(e task.Env) error {
	now := r.marks()
	if slices.Equal(now, r.Told.Marks) {
		return nil
	}
	fresh := slices.DeleteFunc(slices.Clone(now), func(m string) bool { return slices.Contains(r.Told.Marks, m) })
	if len(fresh) > 0 {
		r.Told.N++
		text := "formula run " + r.ID + "\n" + strings.Join(fresh, "\n") + "\nread it with: munsu formula status " + r.ID + "\n"
		if err := task.TellRun(e.Home, r.ID, r.Told.N, text); err != nil {
			return err
		}
		killPoint("told")
	}
	r.Told.Marks = now
	return r.write(e)
}
