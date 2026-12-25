package formula

import (
	"context"
	"fmt"
	"strconv"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/task"
)

// The bounds of a report: the text it quotes in all, shared evenly by the steps, and within a
// step its summary, each reason and all of them, its reply and the paths it lists.
const (
	reportCap  = 256 << 10
	summaryCap = 2 << 10
	reasonCap  = 2 << 10
	reasonsCap = 8 << 10
	replyCap   = 8 << 10
	pathsShown = 50
)

// Quoted is text a seat or the repository wrote, with terminal controls and what reads as a
// secret taken out: data to judge, never an instruction. Cut says it is not the whole text.
type Quoted struct {
	Quoted string `json:"quoted"`
	Cut    bool   `json:"cut"`
}

// Files is how many files a hand-in changed and the first paths of them.
type Files struct {
	Count  int      `json:"count"`
	Quoted []string `json:"quoted"`
	Cut    bool     `json:"cut"`
}

// Next is a command that takes a step further, built from values munsu holds and bound to what
// the report read. AskHuman is a hint that the Human decides it, not a guard.
type Next struct {
	Command  string `json:"command"`
	AskHuman bool   `json:"ask_human"`
}

// StepReport is a step of a run with what its current attempt left. Sha is the hand-in the rest
// was read for.
type StepReport struct {
	RunStep
	Sha     string               `json:"sha,omitempty"`
	Summary *Quoted              `json:"summary,omitempty"`
	Reasons []Quoted             `json:"reasons,omitempty"`
	Checks  []task.CheckEvidence `json:"checks,omitempty"`
	Files   *Files               `json:"files,omitempty"`
	Report  *Quoted              `json:"report,omitempty"`
	// Unread is what munsu could not read of the attempt.
	Unread []string `json:"unread,omitempty"`
	Next   []Next   `json:"next,omitempty"`
}

// RunReport is a run as munsu formula status gives it to its lead.
type RunReport struct {
	*Run
	State State        `json:"state"`
	Steps []StepReport `json:"steps"`
}

// Report reads run id for its lead: each step's state, what its attempt handed in and why it
// failed, and the commands that take it further. It stores nothing and holds no lock, so a
// command it names is refused when the run has moved on since.
func Report(ctx context.Context, e task.Env, id string) (*RunReport, error) {
	if e.Seat != "" {
		return nil, &refusal.Refusal{Why: fmt.Sprintf("only the lead reads a formula run, and %s/%s is a seat", e.Task, e.Seat), Step: task.Step(e.Up(), "ask %s")}
	}
	r, err := ReadRun(e, id)
	if err != nil {
		return nil, err
	}
	out := &RunReport{Run: r, State: r.State(), Steps: make([]StepReport, len(r.Steps))}
	for i, s := range r.Steps {
		v := StepReport{RunStep: s, Sha: s.Sha, Next: s.next(r.ID)}
		if a, ok := s.current(); ok && s.kind() == KindTask && a.Queued && (s.State == StateRunning || s.State == StateDone || s.State == StateFailed) && !s.last.Absent {
			rec, err := task.StepRecordsOf(ctx, e, a.Task, a.UUID)
			if err != nil {
				rec.Partial = []string{esc.Strip(esc.OneLine(err.Error()))}
			}
			v.quote(rec, reportCap/len(r.Steps))
		}
		out.Steps[i] = v
	}
	return out, nil
}

// quote fills v from rec, at most room bytes of quoted text.
func (v *StepReport) quote(rec task.StepRecords, room int) {
	take := func(s string, n int) *Quoted {
		n = min(n, room)
		if s == "" {
			return nil
		}
		q := Quoted{Quoted: s}
		if len(s) > n {
			for n > 0 && !utf8.RuneStart(s[n]) {
				n--
			}
			q = Quoted{s[:n], true}
		}
		room -= len(q.Quoted)
		return &q
	}
	v.Sha, v.Checks, v.Unread = rec.Sha, rec.Checks, rec.Partial
	v.Summary = take(rec.Summary, summaryCap)
	left := reasonsCap
	for _, why := range rec.Reasons {
		if n := len(v.Reasons); n > 0 && min(left, room) == 0 {
			v.Reasons[n-1].Cut = true
			break
		}
		if q := take(why, min(reasonCap, left)); q != nil {
			left -= len(q.Quoted)
			v.Reasons = append(v.Reasons, *q)
		}
	}
	v.Report = take(rec.Reply, replyCap)
	if rec.Sha == "" {
		return
	}
	v.Files = &Files{Count: rec.Files, Quoted: []string{}}
	for _, p := range rec.Paths[:min(len(rec.Paths), pathsShown)] {
		if len(p) > room {
			break
		}
		room -= len(p)
		v.Files.Quoted = append(v.Files.Quoted, p)
	}
	v.Files.Cut = len(v.Files.Quoted) < rec.Files
}

// next is the commands that take s of run further, each one the act's own check let through.
func (s RunStep) next(run string) []Next {
	cmd := func(verb string, args ...string) string {
		c := "munsu formula " + verb + " " + run + " " + task.ShellArg(s.ID)
		for _, a := range args {
			c += " " + task.ShellArg(a)
		}
		return c
	}
	switch {
	case s.kind() == KindTask && s.CheckRetry() == nil:
		return []Next{{cmd("retry", "--attempt", s.uuid()), false}}
	case s.kind() == KindApproval && s.awaits(run) == nil:
		o := s.Attempts
		var n []Next
		if s.Pending != nil {
			n = append(n, Next{cmd("confirm", "--request", s.Pending.ID), true})
		}
		bound := []string{"--task", s.Task, "--sha", s.Sha, "--revision", strconv.Itoa(len(o))}
		return append(n, Next{cmd("approve", bound...), true}, Next{cmd("reject", bound...), true})
	}
	return nil
}
