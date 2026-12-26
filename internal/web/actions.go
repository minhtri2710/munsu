package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

// watcherStep is the Human's way to a ready watcher, the step munsu's CLI names for a home whose
// watcher no service runs.
const watcherStep = "run munsu service install, or munsu watch in the foreground where no user manager should run it"

const (
	kindDone    = "done"
	kindRefused = "refused"
	kindError   = "error"
)

// line is one line of an action's result: Subject in bold, Warn in the warning tone.
type line struct {
	Subject string `json:"subject,omitempty"`
	Text    string `json:"text"`
	Warn    bool   `json:"warn,omitempty"`
}

// outcome is what an action did or why it did not: a refusal's Why and Step, or a result's lines.
// Hint is the next step in the browser, which the page shows first, with Step, munsu's CLI step,
// after it as the terminal's way.
type outcome struct {
	Kind     string   `json:"kind"`
	Title    string   `json:"title"`
	Why      string   `json:"why,omitempty"`
	Step     string   `json:"step,omitempty"`
	Hint     string   `json:"hint,omitempty"`
	Lines    []line   `json:"lines,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	// Link is where to go next, LinkText its label.
	Link     string `json:"link,omitempty"`
	LinkText string `json:"linkText,omitempty"`
	// NewTab opens Link beside the page, which holds work it would lose.
	NewTab bool `json:"-"`
	// Confirm, set on a stop preview, is the real stop's form.
	Confirm *stopConfirm `json:"confirm,omitempty"`
	// Decide, set on a requested workflow decision, is the form that confirms it.
	Decide *decideConfirm `json:"decide,omitempty"`
	Remove *removeConfirm `json:"-"`
}

// decideConfirm confirms the request ID on an approval step, which expires at Until.
type decideConfirm struct {
	Run   string `json:"run"`
	Step  string `json:"step"`
	ID    string `json:"request"`
	Verb  string `json:"verb"`
	Sha   string `json:"sha"`
	Until string `json:"until"`
}

type stopConfirm struct {
	ID      string `json:"id"`
	UUID    string `json:"uuid"`
	Discard bool   `json:"discard"`
}

// form parses a posted form of at most 64 KiB; a body that does not parse is a 400 outcome.
func (s *server) form(w http.ResponseWriter, r *http.Request, title, back string) bool {
	return s.formN(w, r, title, back, 64<<10)
}

// formN is form for a form of at most n bytes; a larger one is a 413 outcome.
func (s *server) formN(w http.ResponseWriter, r *http.Request, title, back string, n int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, n)
	err := r.ParseForm()
	if errors.As(err, new(*http.MaxBytesError)) {
		s.respond(w, r, http.StatusRequestEntityTooLarge, title, back, outcome{Kind: kindError, Title: "The form is too large",
			Why: fmt.Sprintf("the form is over %d KiB", n>>10), Step: "shorten it, or write the text to a file and send its path"})
		return false
	}
	if err != nil {
		s.respond(w, r, http.StatusBadRequest, title, back, outcome{Kind: kindError, Title: "The form did not parse", Step: "send it again from the page"})
		return false
	}
	return true
}

// env loads the current task.Env for an action, with its warnings going to ws. A config.yaml
// that does not load is a 500 outcome that says so; its error goes to the log.
func (s *server) env(w http.ResponseWriter, r *http.Request, title, back string, ws *warnings) (task.Env, bool) {
	e, fail := s.loadEnv(r, ws)
	if fail != nil {
		s.respond(w, r, http.StatusInternalServerError, title, back, *fail)
		return e, false
	}
	return e, true
}

// loadEnv is env's load: the Env, or the 500 outcome of a config.yaml that does not load.
func (s *server) loadEnv(r *http.Request, ws *warnings) (task.Env, *outcome) {
	e, err := s.cfg.Load()
	if err != nil {
		s.cfg.Log.Printf("web: %s: config.yaml does not load: %v", r.URL.Path, err)
		return e, &outcome{Kind: kindError, Title: "config.yaml does not load",
			Why: "munsu serve could not load config.yaml, so it runs no action", Step: "fix it; munsu doctor names the step"}
	}
	e.Warn = ws.add
	return e, nil
}

// ready refuses an action that opens seat panes while the home's watcher is not ready, as the
// CLI does before it starts or reviews.
func (s *server) ready(w http.ResponseWriter, r *http.Request, h store.Home, title, back string) bool {
	state, _ := beat.Readiness(h, proc.Probe, time.Now())
	if state == beat.WatcherReady {
		return true
	}
	s.respond(w, r, http.StatusConflict, title, back, outcome{Kind: kindRefused, Title: "Refused",
		Why: "the home's watcher is " + state + ", so munsu opens no seat pane", Step: watcherStep})
	return false
}

// classify maps an action's error to its status and outcome: no task is 404, a refusal 409
// with its why and step, and anything else 500 with its detail only in the log.
func (s *server) classify(r *http.Request, title string, err error) (int, outcome) {
	var rf *refusal.Refusal
	switch {
	case errors.As(err, new(*store.NoTask)):
		return http.StatusNotFound, outcome{Kind: kindError, Title: "No such task", Why: err.Error(), Step: "pick one from the task list"}
	case errors.As(err, &rf):
		why, step := err.Error(), rf.Step
		if cut := "; " + step; step != "" && strings.Contains(why, cut) {
			i := strings.LastIndex(why, cut)
			why = why[:i] + why[i+len(cut):]
		}
		return http.StatusConflict, outcome{Kind: kindRefused, Title: "Refused", Why: why, Step: step}
	}
	return s.internal(r, title, err)
}

// internal is err as a 500 whose detail only the log has.
func (s *server) internal(r *http.Request, title string, err error) (int, outcome) {
	s.cfg.Log.Printf("web: %s %s: %v", r.Method, r.URL.Path, err)
	return http.StatusInternalServerError, outcome{Kind: kindError, Title: title + " did not finish", Why: "munsu hit an error it does not explain here", Step: "see the munsu serve logs"}
}

func (s *server) fail(w http.ResponseWriter, r *http.Request, title, back string, err error, ws *warnings) {
	status, o := s.classify(r, title, err)
	o.Warnings = ws.all()
	s.respond(w, r, status, title, back, o)
}

func bad(why, step string) outcome {
	return outcome{Kind: kindError, Title: "Check the form", Why: why, Step: step}
}

// respond renders o: JSON for a workspace component, the outcome fragment for a
// page's own request, else a whole page that links back. The
// fragment shows in the page it would link back to, so it links only where o says to go next.
func (s *server) respond(w http.ResponseWriter, r *http.Request, status int, title, back string, o outcome) {
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		writeJSON(w, status, o)
		return
	}
	if r.Header.Get("HX-Request") != "" {
		if status < 300 {
			// The task page refreshes its state on a journal event; an action may change it first.
			w.Header().Set("HX-Trigger", "journal")
		}
		s.render(w, r, status, outcomeBlock(o))
		return
	}
	if o.Link == "" {
		o.Link, o.LinkText = back, "Back"
	}
	s.render(w, r, status, outcomePage(title, o))
}

func field(r *http.Request, k string) string { return strings.TrimSpace(r.PostForm.Get(k)) }

// taskID is the {id} of an action's path; an id no task can have is the 404 page.
func (s *server) taskID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if task.ValidateID(id) != nil {
		s.render(w, r, http.StatusNotFound, notFoundPage())
		return "", false
	}
	return id, true
}

// start is munsu start <id> --project P -m BRIEF [--layout L] [--harness H].
func (s *server) start(w http.ResponseWriter, r *http.Request) {
	const title, back = "Start a task", "/tasks"
	if !s.form(w, r, title, back) {
		return
	}
	id, project, brief := field(r, "id"), field(r, "project"), r.PostForm.Get("brief")
	if id == "" || project == "" || strings.TrimSpace(brief) == "" {
		s.respond(w, r, http.StatusBadRequest, title, back, bad("a start needs an id, a project and a brief", "fill in all three"))
		return
	}
	var rf *refusal.Refusal
	if err := task.ValidateID(id); errors.As(err, &rf) {
		s.respond(w, r, http.StatusBadRequest, title, back, bad(rf.Why, rf.Step))
		return
	}
	ws := &warnings{}
	e, ok := s.env(w, r, title, back, ws)
	if !ok || !s.ready(w, r, e.Home, title, back) {
		return
	}
	t, err := task.Start(context.WithoutCancel(r.Context()), e, task.StartOpts{ID: id, Project: project, Brief: brief,
		Layout: field(r, "layout"), Harness: field(r, "harness"), BriefGiven: true})
	switch {
	case err == nil && t.Queued != nil:
		s.respond(w, r, http.StatusAccepted, title, back, outcome{Kind: kindDone, Title: "Queued " + t.ID,
			Lines: []line{{Text: "munsu starts it once the queue admits it"}}, Warnings: ws.all(), Link: "/tasks", LinkText: "Back to tasks"})
	case err == nil:
		s.respond(w, r, http.StatusCreated, title, back, outcome{Kind: kindDone, Title: "Started " + t.ID,
			Warnings: ws.all(), Link: "/tasks/" + t.ID, LinkText: "Open " + t.ID})
	case t != nil:
		// The task is written but not every seat started; it is live, so its page names the rest.
		status, o := s.classify(r, title, err)
		o.Title, o.Warnings, o.Link, o.LinkText = "Started "+t.ID+", not every seat", ws.all(), "/tasks/"+t.ID, "Open "+t.ID
		s.respond(w, r, status, title, back, o)
	default:
		status, o := s.classify(r, title, err)
		o.Warnings = ws.all()
		if _, lerr := task.Load(e, id); status == http.StatusConflict && lerr == nil {
			o.Hint, o.Link, o.LinkText = "open "+id+" to work on it, or pick another id", "/tasks/"+id, "Open "+id
		}
		s.respond(w, r, status, title, back, o)
	}
}

func stopLines(res task.StopResult, dry bool) []line {
	var out []line
	for _, l := range res.Lines(dry) {
		out = append(out, line{Subject: l.Subject, Text: l.Text, Warn: l.Warn})
	}
	return out
}

// stopPreview is munsu stop <id> --dry-run [--discard] on the live run the page shows: what the
// stop would stop and delete, and the form that runs it on that run alone.
func (s *server) stopPreview(w http.ResponseWriter, r *http.Request) {
	id, ok := s.taskID(w, r)
	if !ok {
		return
	}
	title, back := "Stop "+id, "/tasks/"+id
	if !s.form(w, r, title, back) {
		return
	}
	ws := &warnings{}
	e, ok := s.env(w, r, title, back, ws)
	if !ok {
		return
	}
	t, err := task.Load(e, id)
	if err != nil {
		s.fail(w, r, title, back, err, ws)
		return
	}
	discard := r.PostForm.Get("discard") != ""
	res, err := task.Stop(context.WithoutCancel(r.Context()), e, id, task.StopOpts{DryRun: true, Discard: discard, UUID: t.UUID})
	if err != nil {
		s.fail(w, r, title, back, err, ws)
		return
	}
	if res.Already {
		s.respond(w, r, http.StatusOK, title, back, outcome{Kind: kindDone, Title: id + " is already stopped", Warnings: ws.all()})
		return
	}
	s.respond(w, r, http.StatusOK, title, back, outcome{Kind: kindDone, Title: id + " would stop", Lines: stopLines(res, true),
		Warnings: ws.all(), Confirm: &stopConfirm{ID: id, UUID: t.UUID, Discard: discard}})
}

// stopConfirm is munsu stop <id> [--discard] on the run a preview showed, by its uuid.
func (s *server) stopConfirm(w http.ResponseWriter, r *http.Request) {
	id, ok := s.taskID(w, r)
	if !ok {
		return
	}
	title, back := "Stop "+id, "/tasks/"+id
	if !s.form(w, r, title, back) {
		return
	}
	uuid := field(r, "uuid")
	if uuid == "" {
		s.respond(w, r, http.StatusBadRequest, title, back, bad("a stop names the run it stops", "preview the stop first"))
		return
	}
	ws := &warnings{}
	e, ok := s.env(w, r, title, back, ws)
	if !ok {
		return
	}
	if t, err := task.Load(e, id); err == nil && t.UUID != uuid {
		s.respond(w, r, http.StatusConflict, title, back, outcome{Kind: kindRefused, Title: "Refused",
			Why: "task " + id + " is another run than the one the preview showed", Step: "preview the stop again"})
		return
	}
	res, err := task.Stop(context.WithoutCancel(r.Context()), e, id, task.StopOpts{Discard: r.PostForm.Get("discard") != "", UUID: uuid})
	if err != nil {
		status, o := s.classify(r, title, err)
		o.Lines, o.Warnings = stopLines(res, false), ws.all()
		s.respond(w, r, status, title, back, o)
		return
	}
	o := outcome{Kind: kindDone, Title: id + " stopped", Lines: stopLines(res, false), Warnings: ws.all()}
	if res.Already {
		o.Title = id + " was already stopped"
		if len(res.Applied) > 0 {
			o.Lines = append(o.Lines, line{Text: "the pending stop apply of " + strings.Join(res.Applied, ", ") + " ran"})
		}
		if len(res.Pending) > 0 {
			o.Lines = append(o.Lines, line{Text: "the stop apply of " + strings.Join(res.Pending, ", ") + " is pending; stop it again to run it", Warn: true})
		}
	}
	s.respond(w, r, http.StatusOK, title, back, o)
}

// review is munsu review <id>, or with one-more, its --one-more.
func (s *server) review(w http.ResponseWriter, r *http.Request) {
	id, ok := s.taskID(w, r)
	if !ok {
		return
	}
	title, back := "Review "+id, "/tasks/"+id
	if !s.form(w, r, title, back) {
		return
	}
	ws := &warnings{}
	e, ok := s.env(w, r, title, back, ws)
	if !ok || !s.ready(w, r, e.Home, title, back) {
		return
	}
	uuid := field(r, "uuid")
	if uuid == "" {
		s.respond(w, r, http.StatusBadRequest, title, back, bad("a review names the run of the task it is for", "open a review round from the task page"))
		return
	}
	e.Run = uuid
	if sha := field(r, "one-more"); sha != "" {
		if err := task.OneMore(e, id, sha); err != nil {
			s.fail(w, r, title, back, err, ws)
			return
		}
		s.respond(w, r, http.StatusOK, title, back, outcome{Kind: kindDone, Title: "One more round allowed", Warnings: ws.all(),
			Lines: []line{{Text: "it runs on " + short(sha) + " if that waits for one, else on the next hand-in"}}})
		return
	}
	n, sup, err := task.Review(context.WithoutCancel(r.Context()), e, id, "")
	if err != nil && n == 0 {
		status, o := s.classify(r, title, err)
		o.Warnings = ws.all()
		if status == http.StatusConflict {
			o.Hint = "the task page follows the task live: once its Next line names a hand-in to review, open a review round from it"
		}
		s.respond(w, r, status, title, back, o)
		return
	}
	o := outcome{Kind: kindDone, Title: fmt.Sprintf("Round %d opened%s", n, openedOn(e, id, uuid, n)), Warnings: ws.all()}
	if sup.N > 0 {
		o.Lines = append(o.Lines, line{Text: fmt.Sprintf("round %d ended %s, superseded by round %d", sup.N, sup.Outcome, n)})
	}
	status := http.StatusOK
	if err != nil {
		var e outcome
		status, e = s.classify(r, title, err)
		o.Kind, o.Why, o.Step = e.Kind, e.Why, e.Step
	}
	s.respond(w, r, status, title, back, o)
}

// openedOn names the commit round n of run uuid opened on, "" when its rounds do not read.
func openedOn(e task.Env, id, uuid string, n int) string {
	t, err := task.LoadAs(e, id, uuid)
	if err != nil {
		return ""
	}
	rs, err := t.Dir().Rounds()
	if err != nil {
		return ""
	}
	for _, r := range rs {
		if r.N == n {
			return " on " + short(r.Sha)
		}
	}
	return ""
}

// dismiss is munsu dismiss <id>/<reader> --sha SHA [--finding F] -m REASON.
func (s *server) dismiss(w http.ResponseWriter, r *http.Request) {
	id, ok := s.taskID(w, r)
	if !ok {
		return
	}
	title, back := "Dismiss a FAIL of "+id, "/tasks/"+id
	if !s.form(w, r, title, back) {
		return
	}
	uuid, seat, sha := field(r, "uuid"), field(r, "seat"), field(r, "sha")
	if uuid == "" || seat == "" || strings.Contains(seat, "/") || sha == "" {
		s.respond(w, r, http.StatusBadRequest, title, back, bad("a dismissal names the run, the reader and the sha its round reviewed", "dismiss from the reader's FAIL on the task page"))
		return
	}
	ws := &warnings{}
	e, ok := s.env(w, r, title, back, ws)
	if !ok {
		return
	}
	id, seat, err := task.Resolve(e, id+"/"+seat)
	if err != nil {
		s.fail(w, r, title, back, err, ws)
		return
	}
	e.Run = uuid
	d, err := task.DismissFinding(e, id, seat, sha, field(r, "finding"), r.PostForm.Get("reason"))
	if err != nil {
		status, o := s.classify(r, title, err)
		o.Warnings = ws.all()
		if status == http.StatusConflict {
			o.Hint = "the task page offers a Dismiss form on each FAIL of its latest round that can be dismissed, and updates as the round ends"
		}
		s.respond(w, r, status, title, back, o)
		return
	}
	o := outcome{Kind: kindDone, Title: id + "/" + seat + " FAIL dismissed", Warnings: ws.all()}
	if d.Finding != "" {
		o.Title = fmt.Sprintf("%s/%s finding %s dismissed", id, seat, d.Finding)
	}
	if d.Passed {
		o.Lines = append(o.Lines, line{Text: fmt.Sprintf("round %d passed on %s", d.Round, d.Sha)})
	} else {
		o.Lines = append(o.Lines, line{Text: fmt.Sprintf("round %d still fails: %s", d.Round, strings.Join(d.Holding, ", ")), Warn: true})
	}
	o.Lines = append(o.Lines, line{Subject: "next", Text: d.Next})
	s.respond(w, r, http.StatusOK, title, back, o)
}
