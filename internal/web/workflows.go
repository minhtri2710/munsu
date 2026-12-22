package web

import (
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/task"
)

// workflowsShown bounds the runs the list reads, newest first.
const workflowsShown = 50

type workflowsView struct {
	Runs            []workflowRow
	Total, Awaiting int
}

type workflowRow struct {
	ID, Formula, Project, State, Tone, Err string
	Done, Steps, Awaiting                  int
}

type workflowView struct {
	ID, Formula, Project, State, Tone, Note string
	Steps                                   []stepView
	Decisions                               []decisionForm
}

// stepView is one step of a run as the page shows it: its place in the graph, its state, its
// current attempt or revision, the task and hand-in it is on, why it waits and what runs next.
type stepView struct {
	ID, Kind, State, Outcome, Tone string
	Needs, When, Of                string
	Task, TaskHref                 string
	Attempt, Revision              string
	Sha, Handin                    string
	Why, Next, Repair              string
	Warn                           bool
}

// decisionForm is an approval step awaiting the lead: it carries the run, step, attempt,
// hand-in sha and revision formula.Request checks again, so a form left open while the run
// moved is refused, never applied to what the lead did not see.
type decisionForm struct {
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
	for _, l := range runs {
		row := workflowRow{ID: l.ID}
		if l.Err != nil {
			row.State, row.Tone, row.Err = "unreadable", "bad", oneLine(l.Err.Error())
		} else {
			wv := workflowOf(l.Run, "")
			row.Formula, row.Project, row.State, row.Tone, row.Steps, row.Awaiting = wv.Formula, wv.Project, wv.State, wv.Tone, len(wv.Steps), len(wv.Decisions)
			for _, st := range wv.Steps {
				if st.State == string(formula.StateDone) || st.State == string(formula.StateSkipped) {
					row.Done++
				}
			}
		}
		v.Awaiting += row.Awaiting
		v.Runs = append(v.Runs, row)
	}
	s.render(w, r, http.StatusOK, workflowsPage(v))
}

// workflow is one run: its step graph and states, and the decisions it awaits.
func (s *server) workflow(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !formula.ValidRunID(id) {
		s.render(w, r, http.StatusNotFound, notFoundPage())
		return
	}
	e, note := s.readEnv(r)
	run, err := formula.ReadRun(e, id)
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
	if r.Header.Get("HX-Request") != "" {
		s.render(w, r, http.StatusOK, workflowState(v))
		return
	}
	s.render(w, r, http.StatusOK, workflowPage(v))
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

// workflowOf is the view of run.
func workflowOf(run *formula.Run, note string) workflowView {
	st := run.State()
	v := workflowView{ID: run.ID, Formula: run.Formula, Project: run.Project, State: string(st), Tone: stepTone(st, ""), Note: note}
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
			Needs: strings.Join(s.Needs, ", "), Of: s.Of, Task: s.Task, Sha: s.Sha, Why: s.Error,
			Warn: s.State == formula.StateFailed || s.State == formula.StateBlocked}
		if s.Join == formula.JoinAny {
			sv.Needs += " (any)"
		}
		if s.When != nil {
			sv.When = s.When.Step + " is " + string(s.When.Outcome)
		}
		if p := s.Repairing; p != nil {
			sv.Repair = strconv.Itoa(p.Used) + " of " + strconv.Itoa(p.Max) + " used"
			if p.State != "" {
				sv.Repair += ", " + p.State
			}
			if p.Note != "" {
				sv.Repair += ": " + p.Note
			}
		}
		uuid := ""
		if kind == formula.KindTask {
			if n := len(s.Attempts); n > 0 {
				sv.Attempt, uuid = strconv.Itoa(n), s.Attempts[n-1].UUID
				if s.Retry > 0 {
					sv.Attempt += " (retries " + strconv.Itoa(s.Retry) + " on its own)"
				}
			}
			if s.State == formula.StateFailed {
				sv.Next = "munsu formula retry " + run.ID + " " + s.ID
			}
		} else {
			sv.Revision = strconv.Itoa(len(s.Attempts))
			if o := byID[s.Of]; len(o.Attempts) > 0 {
				uuid = o.Attempts[len(o.Attempts)-1].UUID
			}
		}
		if s.Task != "" {
			sv.TaskHref = pinned("/tasks/"+url.PathEscape(s.Task), uuid)
		}
		if s.Sha != "" && s.Task != "" {
			sv.Handin = pinned("/tasks/"+url.PathEscape(s.Task)+"/handin/"+url.PathEscape(s.Sha), uuid)
		}
		v.Steps = append(v.Steps, sv)
		if kind == formula.KindApproval && s.State == formula.StateRunning && s.Sha != "" && s.Task != "" {
			rev := len(s.Attempts)
			v.Decisions = append(v.Decisions, decisionForm{Run: run.ID, Step: s.ID, Of: s.Of,
				Task: s.Task, TaskHref: sv.TaskHref, Sha: s.Sha, Handin: sv.Handin, Revision: rev})
		}
	}
	return v
}

// stepTone is the pill tone of a state; a gate that ended its other outcome warns.
func stepTone(s formula.State, o formula.Outcome) string {
	switch {
	case s == formula.StateFailed || s == formula.StateBlocked:
		return "bad"
	case s == formula.StateDone && (o == formula.OutcomeFail || o == formula.OutcomeRejected):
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
