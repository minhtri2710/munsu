package web

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plan"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/task"
)

// chatWork is what the agent of a chat proposed and started, by munsu's records alone: nothing in it
// is taken from what the agent says. Its live tasks are in the tree. Its text is stripped and redacted.
type chatWork struct {
	Plans   []planCard   `json:"plans"`
	Results []resultCard `json:"results"`
	Runs    []chatRun    `json:"runs"`
	// Needs counts what of it waits on the Human.
	Needs int `json:"needs"`
	// Note is what kept some of it from being read.
	Note string `json:"note,omitempty"`
}

type planCard struct {
	Name    string     `json:"name"`
	Digest  string     `json:"digest"`
	At      time.Time  `json:"at"`
	Project string     `json:"project"`
	Goal    string     `json:"goal"`
	Waves   []planWave `json:"waves"`
	// State is a plan.Proposal's, Why the reason of a no and Run the run once it has one.
	State string `json:"state"`
	Why   string `json:"why"`
	Run   string `json:"run"`
	// Said is the message munsu sent the agent for his yes or no, as the conversation shows it, and
	// Decided the time from which that message can stand there.
	Said    string    `json:"said,omitempty"`
	Decided time.Time `json:"decided,omitzero"`
	Yes     bool      `json:"yes"`
}

// planWave is a formula.Wave of a plan.
type planWave struct {
	Steps    []planStep `json:"steps"`
	Branched bool       `json:"branched"`
}

type planStep struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	// After says what it waits on, "" where that is all of the wave before.
	After   string `json:"after"`
	Layout  string `json:"layout"`
	Profile string `json:"profile"`
	Brief   string `json:"brief"`
}

type resultCard struct {
	Run      string    `json:"run"`
	Name     string    `json:"name"`
	At       time.Time `json:"at"`
	Branch   string    `json:"branch"`
	Base     string    `json:"base"`
	Sha      string    `json:"sha"`
	Approved bool      `json:"approved"`
}

// resultMore is what the page of a result card reads once it shows, as git says it.
type resultMore struct {
	Files []task.ChangedFile `json:"files"`
	Cut   string             `json:"cut"`
	Notes []string           `json:"notes"`
	Merge string             `json:"merge"`
	After string             `json:"after"`
}

// chatRun is a run as the board of its chat draws it, or a plan that has none yet, whose digest Plan is.
type chatRun struct {
	ID    string      `json:"id"`
	Plan  string      `json:"plan,omitempty"`
	Name  string      `json:"name"`
	State string      `json:"state"`
	Tone  string      `json:"tone"`
	Steps []boardStep `json:"steps"`
	// Failed is the steps that fail it.
	Failed []string `json:"failed"`
	// At is when it was proposed or, a run, started.
	At time.Time `json:"at"`
}

// The parts of the board, from top to bottom.
const (
	partDone = "done"
	partNow  = "now"
	partNext = "next"
)

// boardStep is a step in its place on the board. The agents of its task are in the tree.
type boardStep struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Part  string `json:"part"`
	State string `json:"state"`
	Tone  string `json:"tone"`
	Task  string `json:"task"`
	// Needs is the steps it waits on, the one it judges and the one it branches on, and After says so.
	Needs []string `json:"needs"`
	After string   `json:"after"`
	// Lines is why it stands where it does and what munsu does about it.
	Lines []line `json:"lines"`
}

func emptyWork() chatWork {
	return chatWork{Plans: []planCard{}, Results: []resultCard{}, Runs: []chatRun{}}
}

// readWork is the work of c by the board v. Of the runs, those of its plans are all there, and any other
// while it is among the newest the board has.
func (s *server) readWork(e task.Env, v boardView, c task.Chat) chatWork {
	w := emptyWork()
	w.Note = v.RunsNote
	runs, goals := slices.Clone(v.runs), map[string]string{}
	ps, err := plan.Proposals(s.cfg.Home, c.ID)
	for _, p := range ps {
		st, serr := p.State(s.cfg.Home)
		if serr != nil {
			err = serr
			continue
		}
		card := planOf(p, st)
		w.Plans = append(w.Plans, card)
		if st == plan.Waiting || st == plan.Approved {
			w.Runs = append(w.Runs, chatRun{ID: p.Plan.Plan.ID, Plan: p.Digest, At: p.At, Name: card.Goal, State: st, Failed: []string{}, Steps: placed(p.Plan.Steps, func(int) boardStep {
				return boardStep{Part: partNext, State: notStarted}
			})})
		}
		switch st {
		case plan.Waiting:
			w.Needs++
		case plan.Ran:
			goals[card.Run] = card.Goal
			if !slices.ContainsFunc(runs, func(l formula.Listed) bool { return l.ID == card.Run }) {
				r, rerr := formula.ReadRun(e, card.Run)
				runs = append(runs, formula.Listed{ID: card.Run, Run: r, Err: rerr})
			}
		}
	}
	if err != nil {
		s.cfg.Log.Printf("web: the plans of chat %s: %v", c.ID, err)
		w.Note = "a plan of this chat cannot be read; see the munsu serve logs"
	}
	told := map[string]bool{}
	for _, l := range runs {
		if l.Err != nil || task.ChatOf(l.Run.Lead) != c.ID {
			continue
		}
		r, waits := chatRunOf(l.Run, goals[l.ID])
		if w.Runs = append(w.Runs, r); waits {
			w.Needs++
			for _, st := range r.Steps {
				told[st.Task] = true
			}
		}
		if at := l.Run.ResultTold(); !at.IsZero() {
			w.Results = append(w.Results, resultCard{Run: l.ID, Name: r.Name, At: at, Branch: l.Run.Branch, Base: task.Redacted(l.Run.BaseBranch), Sha: l.Run.Head, Approved: l.Run.State() == formula.StateDone})
		}
	}
	// What waits in a run that waits itself is one thing.
	for _, r := range v.Runs {
		if r.Chat == c.ID && len(r.Needs) > 0 && !told[r.ID] {
			w.Needs++
		}
	}
	if !c.Closed.IsZero() {
		w.Needs = 0 // it goes on in a terminal
	}
	return w
}

func planOf(p plan.Proposal, state string) planCard {
	c := planCard{Name: p.Plan.Name, Digest: p.Digest, At: p.At, Project: p.Plan.Plan.Project, Goal: task.Redacted(p.Plan.Plan.Goal), Waves: []planWave{}, State: state, Why: task.Redacted(p.Why)}
	if state == plan.Ran {
		c.Run = p.Plan.Plan.ID
	}
	if !p.Decided.IsZero() {
		c.Said, c.Decided, c.Yes = task.Redacted(answerOf(p)), p.Decided, p.Yes
	}
	var before []string
	for _, wave := range formula.Waves(p.Plan.Steps) {
		w, ids := planWave{Branched: wave.Branched}, []string{}
		for _, i := range wave.Steps {
			s := p.Plan.Steps[i]
			st := planStep{ID: s.ID, Kind: kindName(s), After: afterOf(s), Layout: s.Layout, Profile: s.Profile, Brief: task.Redacted(s.Brief)}
			if s.Of == "" && s.When == nil && s.Join != formula.JoinAny && len(s.Needs) == len(before) && !slices.ContainsFunc(s.Needs, func(id string) bool { return !slices.Contains(before, id) }) {
				st.After = ""
			}
			w.Steps, ids = append(w.Steps, st), append(ids, s.ID)
		}
		c.Waves, before = append(c.Waves, w), ids
	}
	return c
}

// chatRunOf is run as the board shows it, by goal, that of the plan it came from, or its formula, and
// whether something of it waits on the Human.
func chatRunOf(run *formula.Run, goal string) (r chatRun, waits bool) {
	v := workflowOf(run, "")
	r = chatRun{ID: v.ID, At: run.At, Name: goal, State: v.State, Tone: v.Tone, Failed: append([]string{}, v.Failed...)}
	if goal == "" {
		r.Name = oneLine(v.Formula)
	}
	defs, at := make([]formula.Step, len(run.Steps)), map[string]string{}
	for i, s := range run.Steps {
		defs[i], at[s.ID] = s.Step, partOf(s)
	}
	r.Steps = placed(defs, func(i int) boardStep {
		s, sv := run.Steps[i], v.Steps[i]
		b := boardStep{Part: at[s.ID], State: sv.Shown, Tone: sv.Tone, Task: sv.Task}
		switch {
		case s.State == formula.StatePending:
			b.State = "queued"
		case b.Part == partNext && s.State != formula.StateBlocked:
			b.State, b.Tone = notStarted, "quiet"
		case sv.Outcome != "":
			b.State = sv.Outcome
		}
		// A verdict is of one hand-in, and the step it judges may still give another.
		if o := at[s.Of]; b.Part == partDone && o != "" {
			b.Part = o
		}
		say := func(text string, warn bool) {
			if text = shaRE.ReplaceAllString(oneLine(text), "$1"); text != "" {
				b.Lines = append(b.Lines, line{Text: text, Warn: warn})
			}
		}
		if i := slices.IndexFunc(v.Decisions, func(d decisionForm) bool { return d.Step == s.ID }); i >= 0 {
			say(decideNeed(v.Decisions[i]), true)
		} else if s.State != formula.StateRunning || b.Part == partNow {
			say(sv.Why, sv.Warn)
		}
		if s.State == formula.StateRunning && sv.Merge != "" && sv.MergeSha == "" {
			say("its hand-in: "+sv.Merge, false)
		}
		if sv.Repair != "" {
			say("repair: "+sv.Repair, false)
		}
		return b
	})
	return r, len(v.Needs)+len(v.Decisions) > 0
}

const notStarted = "not started"

// shaRE finds a commit's id and its start, which is enough of it to read.
var shaRE = regexp.MustCompile(`\b([0-9a-f]{7})[0-9a-f]{33}\b`)

// partOf is where s stands by its state alone. A gate reads as running before there is a hand-in to
// judge, and a dropped step whose task did not stop still waits on the Human.
func partOf(s formula.RunStep) string {
	switch s.State {
	case formula.StateDone, formula.StateFailed, formula.StateSkipped:
		return partDone
	case formula.StateDropped:
		if s.Dropped == nil || s.Dropped.Error == "" {
			return partDone
		}
		return partNow
	case formula.StateHeld:
		return partNow
	case formula.StateRunning:
		if s.Of == "" || s.Sha != "" {
			return partNow
		}
	}
	return partNext
}

// placed puts steps, each as at gives it, in the order the board shows them: by their part, then each
// after what it waits on.
func placed(steps []formula.Step, at func(int) boardStep) []boardStep {
	g := formula.Layout(steps)
	out, layer := make([]boardStep, len(steps)), map[string]int{}
	for i, s := range steps {
		b := at(i)
		b.ID, b.Kind, b.After, b.Needs = s.ID, kindName(s), afterOf(s), []string{}
		if b.Lines == nil {
			b.Lines = []line{}
		}
		out[i], layer[s.ID] = b, g.Boxes[i].Layer
	}
	for _, e := range g.Edges {
		out[e.To].Needs = append(out[e.To].Needs, steps[e.From].ID)
	}
	parts := []string{partDone, partNow, partNext}
	slices.SortStableFunc(out, func(a, b boardStep) int {
		return cmp.Or(cmp.Compare(slices.Index(parts, a.Part), slices.Index(parts, b.Part)), cmp.Compare(layer[a.ID], layer[b.ID]))
	})
	return out
}

// afterOf says in words what s waits on.
func afterOf(s formula.Step) string {
	var says []string
	if s.Of != "" {
		says = append(says, "judges "+s.Of)
	}
	needs := slices.DeleteFunc(slices.Clone(s.Needs), func(id string) bool { return s.When != nil && s.When.Step == id })
	if len(needs) > 0 {
		after := "after "
		if s.Join == formula.JoinAny {
			after = "after any of "
		}
		says = append(says, after+strings.Join(needs, ", "))
	}
	if s.When != nil {
		says = append(says, "if "+s.When.Step+" ends "+string(s.When.Outcome))
	}
	return strings.Join(says, ", ")
}

// workOf is the work of c, no older than the tree a stream sends.
func (s *server) workOf(c task.Chat) chatWork {
	s.treeRead(treePoll)
	s.tree.mu.Lock()
	defer s.tree.mu.Unlock()
	w, ok := s.tree.work[c.ID]
	if !ok {
		e, err := s.cfg.Load()
		if err != nil {
			e = task.Env{Home: s.cfg.Home, Sys: task.OS(), Host: func(string) (pane.Host, error) { return nil, err }}
		}
		w = s.readWork(e, s.tree.board, c)
		s.tree.work[c.ID] = w
	}
	return w
}

// treeMoved has the next look at the tree read it again, and each chat's work looked at now.
func (s *server) treeMoved() {
	s.tree.mu.Lock()
	s.tree.at = time.Time{}
	close(s.tree.moved)
	s.tree.moved = make(chan struct{})
	s.tree.mu.Unlock()
}

// openWork is the "work" channel of chat c.Task. It is not the chat's own, so that a slow read of the
// tasks never holds up a reply.
func (s *server) openWork(_ context.Context, p who, c channel) (feed, *notice) {
	return s.chatFeed(p, func(ctx context.Context, send func(string, any) bool) {
		tick := time.NewTicker(2 * s.poll)
		defer tick.Stop()
		var shown *chatWork
		for {
			ch, err := task.LoadChat(s.cfg.Home, c.Task)
			if err != nil {
				send("end", *noticeOf(err))
				return
			}
			s.tree.mu.Lock()
			moved := s.tree.moved
			s.tree.mu.Unlock()
			if w := s.workOf(ch); shown == nil || !reflect.DeepEqual(w, *shown) {
				if !send("work", w) {
					return
				}
				shown = &w
			}
			select {
			case <-ctx.Done():
				return
			case <-moved:
			case <-tick.C:
			}
		}
	})
}

// answerOf is the message that tells the agent of the Human's yes or no to p.
func answerOf(p plan.Proposal) string {
	if p.Yes {
		return fmt.Sprintf("I approve plan %s at digest %s. Run exactly that one:\nmunsu formula run %[1]s --project %[3]s --digest %[2]s", p.Plan.Name, p.Digest, task.ShellArg(p.Plan.Plan.Project))
	}
	text := fmt.Sprintf("I decline plan %s at digest %s. Do not run it.", p.Plan.Name, p.Digest)
	if p.Why != "" {
		text += "\nWhy: " + p.Why
	}
	return text
}

// decidePlan takes the Human's yes or no to exactly the plan at digest and sends it to the agent of
// chat id as his message. The same answer again does nothing.
func (s *server) decidePlan(ctx context.Context, id, digest string, yes bool, why string) error {
	s.deciding.Lock()
	defer s.deciding.Unlock()
	defer s.treeMoved()
	ps, err := plan.Proposals(s.cfg.Home, id)
	i := slices.IndexFunc(ps, func(p plan.Proposal) bool { return p.Digest == digest })
	if i < 0 {
		if err != nil {
			return err
		}
		return &refusal.Refusal{Why: "this chat proposed no such plan", Step: "decide on a plan it shows"}
	}
	p := ps[i]
	name, no := p.Plan.Name, "declined"
	if p.Yes {
		no = "approved"
	}
	switch st, err := p.State(s.cfg.Home); {
	case err != nil:
		return err
	case !p.Decided.IsZero() && p.Yes == yes:
		return nil
	case !p.Decided.IsZero():
		return &refusal.Refusal{Why: "you already " + no + " " + name, Step: "tell the agent in a message what you want now"}
	case st == plan.Ran:
		return &refusal.Refusal{Why: name + " has its run already", Step: "open the run"}
	case st != plan.Waiting:
		return &refusal.Refusal{Why: name + " is no longer the plan you were shown", Step: "read the plan as it is now, which this chat shows, and decide on that one"}
	}
	p.Decided, p.Yes, p.Why = time.Now().UTC(), yes, why
	// Sent before it is recorded: a serve that dies between leaves the card open, never an answer the
	// agent did not get.
	if err := s.cfg.Chats.Send(ctx, id, answerOf(p), false); err != nil {
		return err
	}
	return plan.Record(s.cfg.Home, id, p)
}

// chatResult is GET /ui/chats/{id}/results/{run}: what a result card shows beside the records.
func (s *server) chatResult(w http.ResponseWriter, r *http.Request) {
	e, _ := s.readEnv(r)
	id := r.PathValue("run")
	run, err := formula.ReadRun(e, id)
	if err != nil || task.ChatOf(run.Lead) != r.PathValue("id") {
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			s.cfg.Log.Printf("web: read formula run %s: %v", task.Redacted(id), err)
		}
		writeJSON(w, http.StatusNotFound, notice{"this chat has no such run", "reload the page"})
		return
	}
	out := resultMore{Files: []task.ChangedFile{}, Notes: []string{}}
	c, err := formula.Changes(r.Context(), e, id)
	if err != nil {
		s.chatFail(w, r, err)
		return
	}
	for _, f := range c.Files {
		f.Path, f.Old = task.Redacted(f.Path), task.Redacted(f.Old)
		out.Files = append(out.Files, f)
	}
	m, err := run.MergeCommand(r.Context(), e)
	if err != nil {
		m.Notes = append(m.Notes, "munsu cannot read the project's repository: "+oneLine(err.Error()))
	}
	out.Cut, out.Notes, out.Merge = c.Cut, append(out.Notes, redacted(m.Notes)...), m.Command
	out.After = task.Redacted(m.After)
	writeJSON(w, http.StatusOK, out)
}
