package formula

import (
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// Evidence is what munsu's records hold of a run's result, never what an agent says of it. Checks
// ran on the very commit the result is; those of Steps ran on a step's hand-in, before it was merged.
type Evidence struct {
	Checks []task.CheckEvidence
	Steps  []StepEvidence
}

// StepEvidence is of the hand-in Sha of a step whose work is in the result, and By the kind of gate
// that let it in. Votes are of its latest review round, and Err is why its task cannot be read.
type StepEvidence struct {
	ID, Sha string
	By      Kind
	Checks  []task.CheckEvidence
	Votes   []task.ReviewEvidence
	Err     error
}

// Evidence reads the evidence of r's result.
func (r *Run) Evidence(e task.Env) (ev Evidence) {
	for i := range r.Steps {
		s := &r.Steps[i]
		in := s.Integration
		if in == nil || in.State != Merged || in.UUID != s.uuid() || s.Dropped != nil {
			continue
		}
		if in.Merge == r.Head && len(in.Checks) > 0 {
			ev.Checks = in.Checks
		}
		st := StepEvidence{ID: s.ID, Sha: in.Sha, By: in.By}
		a, _ := s.current()
		var rec task.EvidenceReport
		if rec, st.Err = task.HandInEvidence(e, a.Task, in.UUID, in.Sha); st.Err == nil {
			st.Checks = rec.Results
			last := 0
			for _, v := range rec.Reviews {
				if v.Round > last {
					last, st.Votes = v.Round, nil
				}
				st.Votes = append(st.Votes, v)
			}
		}
		ev.Steps = append(ev.Steps, st)
	}
	return ev
}

// Passed counts the votes that pass s, and Against those that fail it and were not dismissed.
func (s StepEvidence) Passed() (n int) {
	for _, v := range s.Votes {
		if v.Verdict == taskdir.VerdictPass {
			n++
		}
	}
	return n
}

func (s StepEvidence) Against() (n int) {
	for _, v := range s.Votes {
		if v.Verdict == taskdir.VerdictFail && !v.Dismissed {
			n++
		}
	}
	return n
}
