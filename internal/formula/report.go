package formula

import (
	"context"
	"fmt"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/redact"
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
	errorCap   = 2 << 10
	unreadCap  = 512
	pathsShown = 50
	// conflictsKept is how many conflicting paths worktree.MergeTree keeps of a merge.
	conflictsKept = 20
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
// was read for. Error is why the step stands where it does: munsu's sentence, which can end in
// what a launch, a plugin or a file read said, so it is quoted too.
type StepReport struct {
	RunStep
	Sha    string        `json:"sha,omitempty"`
	Error  *Quoted       `json:"error,omitempty"`
	Repair *RepairReport `json:"repair_status,omitempty"`
	// Merge is the current attempt's integration into the run's branch: its sha is the reviewed
	// hand-in, its merge the commit made, where the work is in the branch.
	Merge   *MergeReport         `json:"integration,omitempty"`
	Summary *Quoted              `json:"summary,omitempty"`
	Reasons []Quoted             `json:"reasons,omitempty"`
	Checks  []task.CheckEvidence `json:"checks,omitempty"`
	Files   *Files               `json:"files,omitempty"`
	Report  *Quoted              `json:"report,omitempty"`
	// Drop is the step's dropped hand-in.
	Drop *DropReport `json:"dropped,omitempty"`
	// Handed is what the steps this one needs handed on to its brief when its attempt started.
	Handed []task.HandedOn `json:"handed_on,omitempty"`
	// Unread is what munsu could not read of the attempt, each with the error it got.
	Unread []Quoted `json:"unread,omitempty"`
	Next   []Next   `json:"next,omitempty"`
}

// RepairReport is a RepairStatus whose note, which can hold a reader's finding, is quoted.
type RepairReport struct {
	Used  int     `json:"used"`
	Max   int     `json:"max"`
	Sha   string  `json:"sha,omitempty"`
	State string  `json:"state,omitempty"`
	Note  *Quoted `json:"note,omitempty"`
}

// MergeReport is an Integration whose conflicts, paths of the repository, and error, which can
// hold paths and a check's output, are quoted. Conflicts counts the paths kept, cut when there
// may be more.
type MergeReport struct {
	Sha       string     `json:"sha"`
	By        Kind       `json:"by"`
	From      string     `json:"from"`
	Merge     string     `json:"merge,omitempty"`
	State     MergeState `json:"state"`
	Conflicts *Files     `json:"conflicts,omitempty"`
	Error     *Quoted    `json:"error,omitempty"`
	At        time.Time  `json:"at,omitzero"`
}

// DropReport is a Dropped whose error, which can hold git's words and paths, is quoted.
type DropReport struct {
	Sha     string    `json:"sha"`
	Gate    string    `json:"gate"`
	Outcome Outcome   `json:"outcome"`
	At      time.Time `json:"at"`
	Error   *Quoted   `json:"error,omitempty"`
}

// RunReport is a run as munsu formula status gives it to its lead.
type RunReport struct {
	*Run
	State State        `json:"state"`
	Steps []StepReport `json:"steps"`
	// Merge is how the result goes into the base branch, once every step settled well.
	Merge *MergeCommand `json:"merge,omitempty"`
	// Next is the command that takes the run itself further: the approval of its result.
	Next []Next `json:"next,omitempty"`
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
	return r.report(ctx, e), nil
}

// report is r as read, with what its steps' tasks hold.
func (r *Run) report(ctx context.Context, e task.Env) *RunReport {
	out := &RunReport{Run: r, State: r.State(), Steps: make([]StepReport, len(r.Steps))}
	for i, s := range r.Steps {
		v := StepReport{RunStep: s, Sha: s.Sha, Next: s.next(r.ID)}
		if a, ok := s.current(); ok && s.kind() == KindTask && a.Queued && (s.State == StateRunning || s.State == StateDone || s.State == StateFailed) && !s.last.Absent {
			rec, err := task.StepRecordsOf(ctx, e, a.Task, a.UUID)
			if err != nil {
				rec.Partial = []string{err.Error()}
			}
			v.quote(rec, reportCap/len(r.Steps))
		}
		v.Error = cut(redact.Shown(s.Error), errorCap)
		// A retry's new attempt keeps the old one's integration until its own hand-in is merged.
		v.Integration = nil
		if in := s.Integration; in != nil && in.UUID == s.uuid() {
			v.Merge = &MergeReport{Sha: in.Sha, By: in.By, From: in.From, Merge: in.Merge, State: in.State, Error: cut(redact.Shown(in.Error), errorCap), At: in.At}
			if n := len(in.Conflicts); n > 0 {
				v.Merge.Conflicts = &Files{Count: n, Quoted: []string{}, Cut: n >= conflictsKept}
				for _, p := range in.Conflicts {
					v.Merge.Conflicts.Quoted = append(v.Merge.Conflicts.Quoted, redact.Shown(p))
				}
			}
		}
		if d := s.Dropped; d != nil {
			v.Drop = &DropReport{d.Sha, d.Gate, d.Outcome, d.At, cut(redact.Shown(d.Error), errorCap)}
		}
		if p := s.Repairing; p != nil {
			v.Repair = &RepairReport{p.Used, p.Max, p.Sha, p.State, cut(redact.Shown(p.Note), errorCap)}
		}
		out.Steps[i] = v
	}
	if out.State == StateAwaiting || out.State == StateDone {
		m, err := r.MergeCommand(ctx, e)
		if err != nil {
			m.Notes = append(m.Notes, cut(redact.Shown("munsu cannot read the project's repository: "+err.Error()), errorCap).Quoted)
		}
		out.Merge = &m
	}
	if out.State == StateAwaiting {
		out.Next = []Next{{"munsu formula accept " + r.ID + " --sha " + r.Head, true}}
	}
	return out
}

// cut is s quoted, its first n bytes up to a rune's start when it is longer; nil for no text.
func cut(s string, n int) *Quoted {
	if s == "" {
		return nil
	}
	if len(s) <= n {
		return &Quoted{Quoted: s}
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return &Quoted{s[:n], true}
}

// quote fills v from rec, at most room bytes of the text its seats and repository wrote.
func (v *StepReport) quote(rec task.StepRecords, room int) {
	take := func(s string, n int) *Quoted {
		q := cut(s, min(n, room))
		if q != nil {
			room -= len(q.Quoted)
		}
		return q
	}
	v.Sha, v.Checks, v.Handed = rec.Sha, rec.Checks, rec.Handed
	for _, why := range rec.Partial {
		v.Unread = append(v.Unread, *cut(redact.Shown(why), unreadCap))
	}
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
	switch f := s.SeatFailed; {
	case s.roundsUp != "":
		return []Next{{"munsu review " + task.ShellArg(s.Task) + " --one-more " + s.roundsUp, false}}
	case f != nil && !f.Restarts():
		return nil
	case f != nil:
		return []Next{{"munsu restart " + task.ShellArg(s.Task+"/"+f.Seat) + " --uuid " + s.uuid() + " --gen " + strconv.Itoa(f.Gen), false}}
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
