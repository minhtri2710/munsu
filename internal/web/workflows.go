package web

import (
	"cmp"
	"errors"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plan"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/redact"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// workflowsShown bounds the runs the list reads, newest first.
const workflowsShown = 50

type workflowsView struct {
	Formulas, Plans []formulaRow
	Runs            []workflowRow
	Total, Awaiting int
}

// workflowRow is a run in the list. Tone is that of its State, which the row prints; Awaiting counts
// the decisions and the result that wait on the Human, and Needs says that something else does.
type workflowRow struct {
	ID, Formula, Project, State, Tone, Err string
	Done, Steps, Awaiting                  int
	Needs                                  bool
}

type workflowView struct {
	ID, Formula, Project, State, Tone, Note string
	// Goal is that of a plan with no run yet, whose steps v then has.
	Goal      string
	Steps     []stepView
	Decisions []decisionForm
	// Branch and Head are of what munsu merged of the run, and Failed the steps that fail it.
	Branch, Head string
	Failed       []string
	// Result is whether every step settled well, so that Sha awaits the Human's yes or, Approved,
	// has it. Notes are what to know before the merge, and Merge its command.
	Result, Approved bool
	Sha, Merge       string
	After            string // what can go once Merge has run
	Notes            []string
	// Needs are the steps that wait on the Human or its lead.
	Needs   []stepNeed
	Diagram diagramView
}

type stepNeed struct{ Step, Text, Href string }

// stepAgent is a live seat of a step's task; Terminal is "" for a headless one.
type stepAgent struct{ Name, Harness, Label, Chat, Terminal string }

// stepView is one step of a run as the page shows it: its place in the graph, its state, its
// current attempt or revision, the task and hand-in it is on, why it waits and what runs next.
type stepView struct {
	ID, Kind, State, Outcome, Tone string
	// Shown is State in words: an approval step with a decision open awaits you.
	Shown              string
	Brief              string // of a plan's step
	Needs, When, Of    string
	Task, TaskHref     string
	Attempt, Revision  string
	Sha, Handin        string
	Why, Retry, Repair string
	Warn               bool
	// Agents and Changes are of a live task, and Harness and Took of one that started.
	Agents                 []stepAgent
	Changes, Harness, Took string
	// Merge is where the hand-in's merge into the run's branch is, MergeSha the commit it made and
	// Conflicts the paths that stopped it. Dropped says that a hand-in will not be merged.
	Merge, MergeSha, Dropped string
	Conflicts                []string
	uuid                     string
}

// spanCache keeps the span of each run that ended, which nothing changes, by its uuid.
type spanCache struct {
	mu sync.Mutex
	m  map[string]task.Span
}

const spansKept = 1000

func (c *spanCache) of(e task.Env, id, uuid string) (task.Span, error) {
	c.mu.Lock()
	sp, ok := c.m[uuid]
	c.mu.Unlock()
	if ok {
		return sp, nil
	}
	sp, err := task.SpanOf(e, id, uuid)
	if err == nil && !sp.End.IsZero() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.m == nil || len(c.m) >= spansKept {
			c.m = map[string]task.Span{}
		}
		c.m[uuid] = sp
	}
	return sp, err
}

// decisionForm is an approval step awaiting the lead: it carries the run, step, attempt,
// hand-in sha and revision formula.Request checks again, so a form left open while the run
// moved is refused, never applied to what the lead did not see.
type decisionForm struct {
	// UUID is the run of Task that handed Sha in.
	UUID                                       string
	Run, Step, Of, Task, TaskHref, Sha, Handin string
	Revision                                   int
}

// readEnv is the Env a read of runs takes: the loaded one, or, while config.yaml does not load,
// the home alone with a note that says what that hides.
func (s *server) readEnv(r *http.Request) (task.Env, string) {
	e, err := s.cfg.Load()
	if err != nil {
		s.cfg.Log.Printf("web: %s: config.yaml does not load: %v", r.URL.Path, err)
		return task.Env{Home: s.cfg.Home, Sys: task.OS(), Host: func(string) (pane.Host, error) { return nil, err }},
			"config.yaml does not load, so check gates cannot be read; munsu doctor names the step"
	}
	return e, ""
}

// workflows lists the newest runs, each with its state and the decisions it awaits.
func (s *server) workflows(w http.ResponseWriter, r *http.Request) {
	e, _ := s.readEnv(r)
	runs, total, err := formula.Runs(e, workflowsShown)
	if err != nil {
		s.cfg.Log.Printf("web: list formula runs: %v", err)
		s.render(w, r, http.StatusInternalServerError, errorPage("Workflows", "The workflow runs did not load; see munsu serve logs."))
		return
	}
	v := workflowsView{Total: total}
	if v.Formulas, v.Plans, err = formulasOf(e); err != nil {
		s.render(w, r, 500, errorPage("Workflows", "The formulas could not be listed."))
		return
	}
	for _, l := range runs {
		row := workflowRow{ID: l.ID}
		if l.Err != nil {
			row.State, row.Tone, row.Err = "unreadable", "bad", oneLine(l.Err.Error())
		} else {
			row = workflowOf(l.Run, "").row()
		}
		v.Awaiting += row.Awaiting
		v.Runs = append(v.Runs, row)
	}
	s.render(w, r, http.StatusOK, workflowsPage(v))
}

// formulasOf is the home's formulas, and its plans apart.
func formulasOf(e task.Env) (formulas, plans []formulaRow, err error) {
	names, err := formula.List(e.Home)
	for _, name := range names {
		row := formulaRow{Name: name}
		d, invalid, err := formula.Open(e.Home, name)
		row.Edit = err == nil
		if err := cmp.Or(err, invalid); err != nil {
			row.Err = err.Error()
		}
		if d.Plan != nil {
			row.Goal = redact.Shown(oneLine(d.Plan.Goal))
			if errors.Is(d.Ran(e.Home), formula.ErrPlanRan) {
				row.Run = d.Plan.ID
			}
			plans = append(plans, row)
			continue
		}
		formulas = append(formulas, row)
	}
	return formulas, plans, err
}

// workflowNames is GET /ui/workflows: the names of the workflows the editor opens.
func (s *server) workflowNames(w http.ResponseWriter, r *http.Request) {
	e, _ := s.readEnv(r)
	formulas, _, err := formulasOf(e)
	if err != nil {
		s.cfg.Log.Printf("web: list formulas: %v", err)
		writeJSON(w, http.StatusInternalServerError, notice{"the workflows could not be listed", "see the munsu serve logs"})
		return
	}
	names := []string{}
	for _, f := range formulas {
		if f.Edit {
			names = append(names, f.Name)
		}
	}
	writeJSON(w, http.StatusOK, names)
}

// workflow is one run: its step graph and states, and the decisions it awaits. A plan with no run yet
// has the address its run will have.
func (s *server) workflow(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !formula.ValidRunID(id) {
		s.render(w, r, http.StatusNotFound, notFoundPage())
		return
	}
	e, note := s.readEnv(r)
	show := func(v workflowView) {
		if r.Header.Get("HX-Request") != "" {
			s.render(w, r, http.StatusOK, workflowState(v))
			return
		}
		s.render(w, r, http.StatusOK, workflowPage(v))
	}
	run, err := formula.ReadRun(e, id)
	if errors.Is(err, fs.ErrNotExist) {
		var d formula.Definition
		if d, err = plan.Of(e.Home, id); err == nil {
			show(planView(d))
			return
		}
	}
	if errors.Is(err, fs.ErrNotExist) {
		s.render(w, r, http.StatusNotFound, notFoundPage())
		return
	}
	if err != nil {
		s.cfg.Log.Printf("web: read formula run %s: %v", id, err)
		s.render(w, r, http.StatusInternalServerError, errorPage("Workflow", "formula run "+id+" does not read: "+oneLine(err.Error())))
		return
	}
	v := workflowOf(run, note)
	s.stepsNow(e, &v)
	if v.Result {
		m, err := run.MergeCommand(r.Context(), e)
		if err != nil {
			m.Notes = append(m.Notes, "munsu cannot read the project's repository: "+oneLine(err.Error()))
		}
		for _, n := range m.Notes {
			v.Notes = append(v.Notes, redact.Shown(n))
		}
		v.Merge, v.After = m.Command, redact.Shown(m.After)
	}
	defs := make([]formula.Step, len(run.Steps))
	for i, s := range run.Steps {
		defs[i] = s.Step
	}
	v.draw(defs)
	show(v)
}

// planView is plan d as the page of its run shows it before there is one.
func planView(d formula.Definition) workflowView {
	run := formula.Run{ID: d.Plan.ID, Formula: d.Name, Project: d.Plan.Project}
	for _, s := range d.Steps {
		run.Steps = append(run.Steps, formula.RunStep{Step: s, State: formula.StateWaiting})
	}
	v := workflowOf(&run, "")
	v.Goal, v.State, v.Tone = redact.Shown(d.Plan.Goal), notStarted, "quiet"
	for i := range v.Steps {
		v.Steps[i].Shown, v.Steps[i].Brief = notStarted, redact.Shown(d.Steps[i].Brief)
	}
	v.draw(d.Steps)
	return v
}

// runChanges is what a run's branch changes, and of the file path names its diff at the sha that
// listed it.
func (s *server) runChanges(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !formula.ValidRunID(id) {
		s.render(w, r, http.StatusNotFound, notFoundPage())
		return
	}
	e, _ := s.readEnv(r)
	v := runChangesView{ID: id}
	c, err := formula.Changes(r.Context(), e, id)
	if q := r.URL.Query(); err == nil && q.Get("path") != "" {
		v.Diff = new(task.FileDiff)
		*v.Diff, err = formula.Diff(r.Context(), e, id, q.Get("sha"), q.Get("path"))
	}
	if errors.Is(err, fs.ErrNotExist) {
		s.render(w, r, http.StatusNotFound, notFoundPage())
		return
	}
	if err != nil {
		status, o := s.classify(r, "Changes", err)
		s.render(w, r, status, errorPage("Changes", o.Why+"; "+o.Step))
		return
	}
	v.RunChanges = c
	s.render(w, r, http.StatusOK, runChangesPage(v))
}

type runChangesView struct {
	ID string
	formula.RunChanges
	Diff *task.FileDiff
}

func (v runChangesView) href(path string) string {
	return "/workflows/changes/" + v.ID + "?" + url.Values{"sha": {v.Sha}, "path": {path}}.Encode()
}

// diffText is d as unified text without terminal controls.
func diffText(d *task.FileDiff) string {
	var b strings.Builder
	for _, l := range d.Lines {
		b.WriteString(map[string]string{"add": "+", "del": "-", "ctx": " "}[l.K] + redact.Shown(l.T) + "\n")
	}
	return b.String()
}

// accept is munsu formula accept of the sha the run page showed.
func (s *server) accept(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !formula.ValidRunID(id) {
		s.render(w, r, http.StatusNotFound, notFoundPage())
		return
	}
	title, back := "Approve the result", "/workflows/"+id
	if !s.form(w, r, title, back) {
		return
	}
	sha := field(r, "sha")
	if !taskdir.ValidSHA(sha) {
		s.respond(w, r, http.StatusBadRequest, title, back, bad("the approval lacks the sha it is for", "open the run again and approve from its page"))
		return
	}
	ws := &warnings{}
	e, ok := s.env(w, r, title, back, ws)
	if !ok {
		return
	}
	_, err := formula.ApproveRun(r.Context(), e, id, sha)
	if errors.Is(err, fs.ErrNotExist) {
		s.render(w, r, http.StatusNotFound, notFoundPage())
		return
	}
	if err != nil {
		s.fail(w, r, title, back, err, ws)
		return
	}
	s.treeMoved()
	s.respond(w, r, http.StatusOK, title, back, outcome{Kind: kindDone, Title: "Result approved", Lines: []line{{Subject: short(sha), Text: " is approved; the run page gives the command that merges it"}},
		Warnings: ws.all(), Link: back, LinkText: "Back to the run"})
}

// mergeResult merges the approved result into the base branch at the commit the card showed.
func (s *server) mergeResult(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !formula.ValidRunID(id) {
		s.render(w, r, http.StatusNotFound, notFoundPage())
		return
	}
	title, back := "Merge the result", "/workflows/"+id
	if !s.form(w, r, title, back) {
		return
	}
	sha, base := field(r, "sha"), field(r, "base")
	if !taskdir.ValidSHA(sha) || !taskdir.ValidSHA(base) {
		s.respond(w, r, http.StatusBadRequest, title, back, bad("the merge lacks the commits it is of", "open the chat again and merge from the card"))
		return
	}
	ws := &warnings{}
	e, ok := s.env(w, r, title, back, ws)
	if !ok {
		return
	}
	run, err := formula.MergeRun(r.Context(), e, id, sha, base)
	if errors.Is(err, fs.ErrNotExist) {
		s.render(w, r, http.StatusNotFound, notFoundPage())
		return
	}
	if err != nil {
		s.fail(w, r, title, back, err, ws)
		return
	}
	s.treeMoved()
	s.respond(w, r, http.StatusOK, title, back, outcome{Kind: kindDone, Title: "Result merged", Lines: []line{{Subject: short(sha), Text: " is in " + redact.Shown(run.BaseBranch) + " on this machine; nothing was pushed"}},
		Warnings: ws.all(), Link: back, LinkText: "Back to the run"})
}

// decide is munsu formula approve|reject on the attempt, hand-in and revision the run page
// showed: it records the request, which decides nothing, and answers with its confirmation.
func (s *server) decide(w http.ResponseWriter, r *http.Request) {
	id, step := r.PathValue("id"), r.PathValue("step")
	if !formula.ValidRunID(id) {
		s.render(w, r, http.StatusNotFound, notFoundPage())
		return
	}
	title, back := "Decide "+step, "/workflows/"+id
	if !s.form(w, r, title, back) {
		return
	}
	ask := formula.Ask{Run: id, Step: step, Task: field(r, "task"), Sha: field(r, "sha")}
	switch field(r, "decision") {
	case "approve":
		ask.Approve = true
	case "reject":
	default:
		s.respond(w, r, http.StatusBadRequest, title, back, bad("a decision is approve or reject", "use the run page's Approve or Reject"))
		return
	}
	rev, err := strconv.Atoi(field(r, "revision"))
	if err != nil || rev < 0 || ask.Task == "" || ask.Sha == "" {
		s.respond(w, r, http.StatusBadRequest, title, back, bad("the decision lacks its attempt, hand-in or revision", "open the run again and decide from its page"))
		return
	}
	ask.Revision = rev
	ws := &warnings{}
	e, ok := s.env(w, r, title, back, ws)
	if !ok {
		return
	}
	p, err := formula.Request(e, ask, time.Now)
	if errors.Is(err, fs.ErrNotExist) {
		s.render(w, r, http.StatusNotFound, notFoundPage())
		return
	}
	if err != nil {
		s.fail(w, r, title, back, err, ws)
		return
	}
	verb := map[formula.Outcome]string{formula.OutcomeApproved: "Approve", formula.OutcomeRejected: "Reject"}[p.Outcome]
	s.respond(w, r, http.StatusOK, title, back, outcome{Kind: kindDone, Title: verb + " " + step + "?",
		Lines:    []line{{Subject: step, Text: " would be " + string(p.Outcome) + " on " + p.Task + " at " + short(p.Sha) + ", revision " + strconv.Itoa(p.Revision)}},
		Warnings: ws.all(), Decide: &decideConfirm{Run: id, Step: step, ID: p.ID, Verb: verb, Sha: p.Sha, Until: p.Expires.Local().Format("15:04:05")}})
}

// confirm is munsu formula confirm: it applies the request decide recorded, by its id.
func (s *server) confirm(w http.ResponseWriter, r *http.Request) {
	id, step := r.PathValue("id"), r.PathValue("step")
	if !formula.ValidRunID(id) {
		s.render(w, r, http.StatusNotFound, notFoundPage())
		return
	}
	title, back := "Decide "+step, "/workflows/"+id
	if !s.form(w, r, title, back) {
		return
	}
	req := field(r, "request")
	if req == "" {
		s.respond(w, r, http.StatusBadRequest, title, back, bad("a confirmation names the request it applies", "approve or reject from the run page first"))
		return
	}
	ws := &warnings{}
	e, ok := s.env(w, r, title, back, ws)
	if !ok {
		return
	}
	run, err := formula.Confirm(e, id, step, req, time.Now)
	if errors.Is(err, fs.ErrNotExist) {
		s.render(w, r, http.StatusNotFound, notFoundPage())
		return
	}
	if err != nil {
		s.fail(w, r, title, back, err, ws)
		return
	}
	g := run.Steps[slices.IndexFunc(run.Steps, func(x formula.RunStep) bool { return x.ID == step })]
	a := g.Attempts[len(g.Attempts)-1]
	verb := map[formula.Outcome]string{formula.OutcomeApproved: "Approved", formula.OutcomeRejected: "Rejected"}[a.Outcome]
	s.respond(w, r, http.StatusOK, title, back, outcome{Kind: kindDone, Title: verb + " " + step,
		Lines:    []line{{Subject: step, Text: " is " + string(a.Outcome) + " on " + a.Task + " at " + short(a.Sha) + "; the run is " + string(run.State())}},
		Warnings: ws.all(), Link: back, LinkText: "Back to the run"})
}

// stepsNow adds what the task of each step does now, in the workspace tree's words.
func (s *server) stepsNow(e task.Env, v *workflowView) {
	_, runs := s.treeRead(treePoll / 2)
	for i := range v.Steps {
		st := &v.Steps[i]
		if st.Kind != string(formula.KindTask) || st.Task == "" {
			continue
		}
		sp, err := s.spans.of(e, st.Task, st.uuid)
		if err != nil {
			s.cfg.Log.Printf("web: read the times of %s: %v", st.Task, err)
		}
		if !sp.Start.IsZero() {
			end := sp.End
			if end.IsZero() {
				end = time.Now()
			}
			st.Harness, st.Took = sp.Harness, took(end.Sub(sp.Start))
			if sp.First && sp.Harness != "" {
				st.Harness = "first agent " + sp.Harness
			}
		}
		at := slices.IndexFunc(runs, func(r treeRun) bool { return r.Live && r.UUID == st.uuid })
		if at < 0 {
			continue
		}
		r, base := runs[at], "/tasks/"+url.PathEscape(st.Task)
		seat := func(name string) string { return base + "/seats/" + url.PathEscape(name) }
		if r.Sha != "" {
			st.Changes = pinned(base+"/handin/"+url.PathEscape(r.Sha), st.uuid)
		}
		for _, a := range r.Seats {
			sa := stepAgent{Name: a.Name, Harness: a.Harness, Label: a.Label, Chat: seat(a.Name) + "/chat"}
			if !a.Headless {
				sa.Terminal = seat(a.Name) + "/terminal"
			}
			st.Agents = append(st.Agents, sa)
		}
		// An approval step says itself whether it waits, and the tree may be older than the run.
		needs := slices.DeleteFunc(slices.Clone(r.Needs), func(n string) bool {
			return slices.ContainsFunc(v.Steps, func(g stepView) bool {
				return g.Kind == string(formula.KindApproval) && g.Of == st.ID && (n == decideNeed(decisionForm{Step: g.ID, Sha: g.Sha}) || n == unreviewedNeed(g.Sha))
			})
		})
		// Nor does a step wait that ended since the tree was read.
		if len(needs) == 0 || st.State != string(formula.StateRunning) {
			continue
		}
		need := stepNeed{st.ID, needs[0], base}
		if r.Lead != "" {
			need.Href = seat(r.Lead) + "/chat"
		} else if r.Mail > 0 && len(needs) == 1 {
			need.Href = base + "/inbox"
		}
		v.Needs = append(v.Needs, need)
		st.Shown, st.Tone, v.Tone = "needs you", "warn", "warn"
	}
}

func took(d time.Duration) string {
	switch m := int(d.Minutes()); {
	case m < 1:
		return "<1m"
	case m < 60:
		return itoa(m) + "m"
	case m < 24*60:
		return itoa(m/60) + "h " + itoa(m%60) + "m"
	default:
		return itoa(m/(24*60)) + "d " + itoa(m/60%24) + "h"
	}
}

// draw lays out the diagram of defs, whose steps v shows.
func (v *workflowView) draw(defs []formula.Step) {
	v.Diagram = diagramOf(defs, func(i int) (string, string) {
		s := v.Steps[i]
		return strings.TrimSpace(s.Shown + " " + s.Outcome), s.Tone
	})
	for i, s := range v.Steps {
		if s.Took != "" && i < len(v.Diagram.Nodes) {
			n := &v.Diagram.Nodes[i]
			n.Run = strings.TrimPrefix(s.Harness+" · "+s.Took, " · ")
			n.Label += ", " + n.Run
		}
	}
}

// workflowOf is the view of run.
func workflowOf(run *formula.Run, note string) workflowView {
	st := run.State()
	v := workflowView{ID: run.ID, Formula: run.Formula, Project: run.Project, State: string(st), Tone: stepTone(st, ""), Note: note, Branch: run.Branch, Failed: run.Failed()}
	if run.Head != run.Base {
		v.Head = run.Head
	}
	if v.Result = st == formula.StateAwaiting || st == formula.StateDone; v.Result {
		v.Sha, v.Approved = run.Head, st == formula.StateDone
	}
	if st == formula.StateAwaiting {
		v.Needs = append(v.Needs, stepNeed{"result", resultWaits, "#result"})
	}
	byID := map[string]formula.RunStep{}
	for _, s := range run.Steps {
		byID[s.ID] = s
	}
	for _, s := range run.Steps {
		kind := s.Kind
		if kind == "" {
			kind = formula.KindTask
		}
		sv := stepView{ID: s.ID, Kind: string(kind), State: string(s.State), Outcome: string(s.Outcome), Tone: stepTone(s.State, s.Outcome),
			Needs: strings.Join(s.Needs, ", "), Of: s.Of, Task: s.Task, Sha: s.Sha, Why: redact.Shown(s.Error),
			Warn: s.State == formula.StateFailed || s.State == formula.StateBlocked}
		if s.Join == formula.JoinAny {
			sv.Needs += " (any)"
		}
		if s.When != nil {
			sv.When = s.When.Step + " is " + string(s.When.Outcome)
		}
		if p := s.Repairing; p != nil {
			sv.Repair = repairLine(p)
		}
		uuid := ""
		if kind == formula.KindTask {
			if n := len(s.Attempts); n > 0 {
				sv.Attempt, uuid = strconv.Itoa(n), s.Attempts[n-1].UUID
				if s.Retry > 0 {
					sv.Attempt += " (retries " + strconv.Itoa(s.Retry) + " on its own)"
				}
			}
			if s.CheckRetry() == nil {
				sv.Retry = uuid
			}
		} else {
			sv.Revision = strconv.Itoa(len(s.Attempts))
			if o := byID[s.Of]; len(o.Attempts) > 0 {
				uuid = o.Attempts[len(o.Attempts)-1].UUID
			}
		}
		sv.uuid = uuid
		if s.Task != "" {
			sv.TaskHref = pinned("/tasks/"+url.PathEscape(s.Task), uuid)
		}
		if s.Sha != "" && s.Task != "" {
			sv.Handin = pinned("/tasks/"+url.PathEscape(s.Task)+"/handin/"+url.PathEscape(s.Sha), uuid)
		}
		if in := s.Integration; in != nil && in.UUID == uuid {
			sv.Merge = map[formula.MergeState]string{formula.Merging: "merging", formula.Checking: "running the required checks", formula.Moving: "moving the branch", formula.Merged: "merged as"}[in.State]
			if in.State == formula.Merged {
				sv.MergeSha = in.Merge
			} else if in.Error != "" {
				sv.Merge = "not merged"
			}
			for _, p := range in.Conflicts {
				sv.Conflicts = append(sv.Conflicts, redact.Shown(p))
			}
		}
		if d := s.Dropped; d != nil {
			sv.Sha, sv.Handin = d.Sha, pinned("/tasks/"+url.PathEscape(s.Task)+"/handin/"+url.PathEscape(d.Sha), uuid)
			sv.Dropped = d.Gate + " ended " + string(d.Outcome) + ": dropped, its work is not in this run's branch"
			if d.Error != "" {
				sv.Warn, v.Tone = true, "warn"
				v.Needs = append(v.Needs, stepNeed{s.ID, oneLine(sv.Why), sv.TaskHref})
			}
		}
		sv.Shown = sv.State
		if s.State == formula.StateHeld {
			sv.Shown, sv.Tone, sv.Warn, v.Tone = "needs you", "warn", true, "warn"
			v.Needs = append(v.Needs, stepNeed{s.ID, oneLine(sv.Why), sv.TaskHref})
		}
		if kind == formula.KindApproval && s.State == formula.StateRunning && s.Sha != "" && s.Task != "" {
			sv.Shown, sv.Tone, v.Tone = "awaiting you", "warn", "warn"
			rev := len(s.Attempts)
			v.Decisions = append(v.Decisions, decisionForm{UUID: uuid, Run: run.ID, Step: s.ID, Of: s.Of,
				Task: s.Task, TaskHref: sv.TaskHref, Sha: s.Sha, Handin: sv.Handin, Revision: rev})
		}
		v.Steps = append(v.Steps, sv)
	}
	return v
}

const resultWaits = "the run's result awaits your approval"

// awaiting counts what of the run only the Human's decision ends.
// row is v as the list of runs shows it.
func (v workflowView) row() workflowRow {
	row := workflowRow{ID: v.ID, Formula: v.Formula, Project: v.Project, State: v.State, Tone: stepTone(formula.State(v.State), ""), Steps: len(v.Steps), Awaiting: v.awaiting()}
	row.Needs = row.Awaiting == 0 && len(v.Needs) > 0
	for _, st := range v.Steps {
		if st.State == string(formula.StateDone) || st.State == string(formula.StateSkipped) || st.State == string(formula.StateDropped) {
			row.Done++
		}
	}
	return row
}

func (v workflowView) awaiting() int {
	n := len(v.Decisions)
	if v.Result && !v.Approved {
		n++
	}
	return n
}

// stepTone is the pill tone of a state; a gate that ended its other outcome warns.
func stepTone(s formula.State, o formula.Outcome) string {
	switch {
	case s == formula.StateFailed || s == formula.StateBlocked:
		return "bad"
	case s == formula.StateDropped, s == formula.StateAwaiting, s == formula.StateDone && (o == formula.OutcomeFail || o == formula.OutcomeRejected):
		return "warn"
	case s == formula.StateDone:
		return "notice"
	case s == formula.StateRunning:
		return "live"
	case s == formula.StateSkipped:
		return "stopped"
	}
	return "quiet"
}

type formulaRow struct {
	Name, Err string
	// Goal is a plan's, and Run its run once it has one, which refuses another and any edit.
	Goal, Run string
	// Edit is whether the editor can open it: it reads as a definition.
	Edit bool
}

// briefOpen is the longest brief, in bytes, the page of a new run shows unfolded.
const briefOpen = 800

type workflowForm struct {
	Definition           formula.Definition
	ID, Project, Harness string
	Projects             []string
	Variables            []variableInput
	Error                *outcome
}

type variableInput struct {
	Name, Value string
	Required    bool
}

func (s *server) newWorkflow(w http.ResponseWriter, r *http.Request) {
	e, ok := s.env(w, r, "Run workflow", "/workflows", &warnings{})
	if !ok {
		return
	}
	d, err := formula.Load(e.Home, r.PathValue("name"))
	if err != nil {
		s.render(w, r, 404, errorPage(unopened(e.Home, r.PathValue("name"), "Run workflow"), err.Error()))
		return
	}
	id := task.NewUUID()
	if d.Plan != nil {
		id = d.Plan.ID
	}
	s.workflowForm(w, r, e, d, id, 200, nil)
}

// unopened is the title of the page for formula name that did not open: title, or that it is not there.
func unopened(h store.Home, name, title string) string {
	if _, err := os.Lstat(h.Formulas(name + ".yaml")); errors.Is(err, fs.ErrNotExist) {
		return notFound
	}
	return title
}

func (s *server) workflowForm(w http.ResponseWriter, r *http.Request, e task.Env, d formula.Definition, id string, status int, problem *outcome) {
	v := workflowForm{Definition: d, ID: id, Projects: slices.Sorted(maps.Keys(e.Config.Projects)), Project: cmp.Or(field(r, "project"), r.URL.Query().Get("project")), Harness: field(r, "harness"), Error: problem}
	if d.Plan != nil {
		v.Projects = []string{d.Plan.Project} // it runs in no other
	}
	for _, key := range slices.Sorted(maps.Keys(d.Vars)) {
		def := d.Vars[key].Default
		value := r.PostForm.Get("var." + key)
		if def != nil && !r.PostForm.Has("var."+key) {
			value = *def
		}
		v.Variables = append(v.Variables, variableInput{key, value, def == nil})
	}
	s.render(w, r, status, workflowFormPage(v))
}

func (s *server) runWorkflow(w http.ResponseWriter, r *http.Request) {
	const title, back = "Run workflow", "/workflows"
	if !s.form(w, r, title, back) {
		return
	}
	name, id, digest := r.PathValue("name"), field(r, "id"), field(r, "digest")
	if !formula.ValidRunID(id) || digest == "" {
		s.respond(w, r, 400, title, back, bad("missing or invalid run id or definition", "open the form again"))
		return
	}
	ws := &warnings{}
	e, ok := s.env(w, r, title, back, ws)
	if !ok {
		return
	}
	var vars []string
	for key, values := range r.PostForm {
		if variable, ok := strings.CutPrefix(key, "var."); ok {
			for _, value := range values {
				vars = append(vars, variable+"="+value)
			}
		}
	}
	opts := formula.RunOptions{ID: id, Digest: digest, CheckHarness: true, RequireNonEmptyVars: true,
		StartOpts: task.StartOpts{Project: field(r, "project"), Harness: field(r, "harness")}}
	run, err := formula.Instantiate(e, name, vars, opts)
	status, label := http.StatusCreated, "Created workflow"
	switch {
	case errors.Is(err, formula.ErrRunExists):
		if run, err = formula.ReadRun(e, id); err != nil {
			s.respond(w, r, http.StatusConflict, title, back, outcome{Kind: kindRefused, Title: "Workflow not confirmed",
				Why: "The first submit is still in progress or failed.", Step: "Check Workflows, then open the form again.", Link: back, LinkText: "Workflows"})
			return
		}
		status, label = http.StatusOK, "Workflow already submitted"
	case errors.Is(err, formula.ErrChanged):
		s.respond(w, r, 409, title, back, bad("formula changed", "open the form again"))
		return
	case err != nil && run != nil:
		s.respond(w, r, 500, title, back, outcome{Kind: kindError, Title: "Workflow queued but not fully recorded", Link: "/workflows/" + id, LinkText: "Open run"})
		return
	case err != nil:
		code, o := http.StatusBadRequest, bad(err.Error(), "correct the fields and run again")
		if errors.As(err, new(*refusal.Refusal)) {
			code, o = s.classify(r, title, err)
		} else if errors.As(err, new(*fs.PathError)) {
			code, o = http.StatusInternalServerError, outcome{Kind: kindError, Title: "Workflow unavailable", Why: "could not read or write the workflow", Step: "check the home with munsu doctor"}
		}
		if r.Header.Get("HX-Request") == "" {
			if d, err := formula.Load(e.Home, name); err == nil && d.Digest == digest {
				s.workflowForm(w, r, e, d, id, code, &o)
				return
			}
		}
		s.respond(w, r, code, title, back, o)
		return
	}
	s.respond(w, r, status, title, back, queuedWorkflow(e, ws, run, label))
}

// inPane reports whether a task step of run has a role that runs in a pane.
func inPane(e task.Env, run *formula.Run) bool {
	return slices.ContainsFunc(run.Steps, func(s formula.RunStep) bool {
		return (s.Kind == "" || s.Kind == formula.KindTask) && e.LayoutInPane(run.Project, s.Layout)
	})
}

// queuedWorkflow warns of what keeps run's steps from starting, as the watcher, which starts them,
// finds it: serve may reach a pane host the watcher cannot.
func queuedWorkflow(e task.Env, ws *warnings, run *formula.Run, label string) outcome {
	now := time.Now()
	if state, b := beat.Readiness(e.Home, proc.Probe, now); state != beat.WatcherReady {
		ws.add("the watcher is " + state + ", so queued tasks wait; " + watcherStep)
	} else if h, ok := b.Host(e.Config.Host(run.Project), now); ok && h.Why != "" && inPane(e, run) {
		ws.add("the watcher cannot start a step in a pane: " + h.Why + "; " + h.Step)
	}
	return outcome{Kind: kindDone, Title: label, Warnings: ws.all(), Link: "/workflows/" + run.ID, LinkText: "Open run"}
}

func (s *server) retryWorkflow(w http.ResponseWriter, r *http.Request) {
	id, step := r.PathValue("id"), r.PathValue("step")
	if !formula.ValidRunID(id) {
		s.render(w, r, 404, notFoundPage())
		return
	}
	title, back := "Retry "+step, "/workflows/"+id
	if !s.form(w, r, title, back) {
		return
	}
	attempt := field(r, "attempt")
	if attempt == "" {
		s.respond(w, r, 400, title, back, bad("missing attempt", "open the run again"))
		return
	}
	ws := &warnings{}
	e, ok := s.env(w, r, title, back, ws)
	if !ok {
		return
	}
	run, err := formula.Retry(e, id, step, attempt, "")
	if err != nil {
		s.respond(w, r, 409, title, back, outcome{Kind: kindRefused, Title: "Retry refused", Why: err.Error(), Step: "refresh the run and review this step"})
		return
	}
	s.respond(w, r, 200, title, back, queuedWorkflow(e, ws, run, "Retry queued"))
}
