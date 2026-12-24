package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// seatView is one seat of one run, as munsu inspect reads it. Its forms post the run and the
// generation it shows, so an action lands on what the lead read or is refused.
type seatView struct {
	task.Inspection
	Live bool
	// Typing is a hold the workbench put on while the lead types in the seat's terminal.
	Typing bool
}

// pinQuery names the run and generation the page shows.
func (v seatView) pinQuery() string {
	return url.Values{"uuid": {v.UUID}, "gen": {strconv.Itoa(v.Gen)}}.Encode()
}

// path is the seat's own path, then sub.
func (v seatView) path(sub string) string { return seatPath(v.Task, v.Seat) + sub }

func seatPath(id, seat string) string {
	return "/tasks/" + url.PathEscape(id) + "/seats/" + url.PathEscape(seat)
}

// Sig changes with what the page's outcomes answer to: the run, its generation and its holds.
func (v seatView) Sig() string {
	sig := fmt.Sprint(v.UUID, " ", v.State, " ", v.Gen, " ", v.Hold, " ", v.Held)
	if len(v.Sessions) > 0 {
		sig += " " + string(v.Sessions[0].Outcome)
	}
	return sig
}

// inspect is a seat's page, or for a refresh its state section, which refreshes on the run it shows.
func (s *server) inspect(w http.ResponseWriter, r *http.Request) {
	id, seat, ok := s.termPaths(w, r)
	if !ok {
		return
	}
	// The environment names the harness's session store, which tells whether a fork's copy exists.
	in, err := task.Inspect(task.Env{Home: s.cfg.Home, Environ: os.Environ()}, id+"/"+seat, r.URL.Query().Get("uuid"))
	if err != nil {
		s.fail(w, r, "Seat "+id+"/"+seat, "/tasks/"+id, err, &warnings{})
		return
	}
	v := seatView{Inspection: in, Live: in.State == "live"}
	v.Typing = v.Live && in.Hold && task.HeldByWorkbench(taskdir.Dir(s.cfg.Home.Tasks(id)), seat) && s.terms.typing(id, seat)
	if r.Header.Get("HX-Request") != "" {
		s.render(w, r, http.StatusOK, seatState(v))
		return
	}
	s.render(w, r, http.StatusOK, seatPage(v))
}

// seatAct runs act on the seat of the path at the run and generation the posted form shows; a form
// that names either not is a 400, and task refuses a seat that has moved on.
func (s *server) seatAct(w http.ResponseWriter, r *http.Request, verb string, act func(e task.Env, tag string, p task.Pin) (outcome, bool, error)) {
	id, seat, ok := s.termPaths(w, r)
	if !ok {
		return
	}
	tag, back := id+"/"+seat, seatPath(id, seat)
	title := verb + " " + tag
	if !s.form(w, r, title, back) {
		return
	}
	gen, err := strconv.Atoi(field(r, "gen"))
	p := task.Pin{UUID: field(r, "uuid"), Gen: gen}
	if err != nil || p.Gen < 1 || p.UUID == "" {
		s.respond(w, r, http.StatusBadRequest, title, back, bad("the form names no run and generation of the seat", "send it from the seat's page"))
		return
	}
	ws := &warnings{}
	e, ok := s.env(w, r, title, back, ws)
	if !ok {
		return
	}
	o, answered, err := act(e, tag, p)
	if answered {
		return
	}
	if err != nil {
		s.fail(w, r, title, back, err, ws)
		return
	}
	o.Kind, o.Warnings = kindDone, ws.all()
	s.respond(w, r, http.StatusOK, title, back, o)
}

// holdSeat is munsu hold [--off] <id>/<seat> --uuid U --gen N.
func (s *server) holdSeat(w http.ResponseWriter, r *http.Request) {
	s.seatAct(w, r, "Hold", func(e task.Env, tag string, p task.Pin) (outcome, bool, error) {
		off := field(r, "off") != ""
		// A typing session keeps taking keys, so munsu must not ring the pane under it.
		if id, seat := r.PathValue("id"), r.PathValue("seat"); off && s.terms.typing(id, seat) {
			return outcome{}, false, &refusal.Refusal{Why: "the lead is typing in the terminal of seat " + tag + ", so its hold stays on",
				Step: "stop typing there or leave it, then take the hold off if it is still on"}
		}
		title, text := tag+" is on hold", "munsu rings nothing into it, and its mail waits until the hold comes off"
		if off {
			title, text = tag+" is off hold", "its waiting mail rings again"
		}
		return outcome{Title: title, Lines: []line{{Text: text}}}, false, task.HoldAt(e, tag, p, !off)
	})
}

// releaseSeat is munsu release <id>/<seat> --uuid U --gen N.
func (s *server) releaseSeat(w http.ResponseWriter, r *http.Request) {
	s.seatAct(w, r, "Release", func(e task.Env, tag string, p task.Pin) (outcome, bool, error) {
		n, err := task.ReleaseAt(e, tag, p)
		o := outcome{Title: tag + " had no held messages"}
		if n > 0 {
			o = outcome{Title: tag + " released " + task.Count(n, "held message"), Lines: []line{{Text: "the watcher delivers them"}}}
			if state, _ := beat.Readiness(e.Home, proc.Probe, time.Now()); state != beat.WatcherReady {
				o.Lines = []line{{Text: "the home's watcher is " + state + ", so they wait for it; " + watcherStep, Warn: true}}
			}
		}
		return o, false, err
	})
}

// restartSeat is munsu restart <id>/<seat> [--fresh] --uuid U --gen N, once the lead confirmed
// that it ends the seat's process.
func (s *server) restartSeat(w http.ResponseWriter, r *http.Request) {
	s.seatAct(w, r, "Restart", func(e task.Env, tag string, p task.Pin) (outcome, bool, error) {
		title, back := "Restart "+tag, seatPath(r.PathValue("id"), r.PathValue("seat"))
		if field(r, "confirm") == "" {
			s.respond(w, r, http.StatusBadRequest, title, back, bad("a restart ends the seat's process", "check the box that says so, then restart"))
			return outcome{}, true, nil
		}
		if !s.ready(w, r, e.Home, title, back) {
			return outcome{}, true, nil
		}
		fresh := field(r, "fresh") != ""
		err := task.RestartAt(context.WithoutCancel(r.Context()), e, r.PathValue("id"), r.PathValue("seat"), p, fresh, "", "")
		return outcome{Title: tag + " restarted", Lines: []line{{Text: fmt.Sprintf("generation %d ended; the seat is at a new one", p.Gen)}}}, false, err
	})
}

func sessionTone(o task.SessionOutcome) string {
	switch o {
	case task.SessionCompleted, task.SessionOpen:
		return "live"
	case task.SessionFailed, task.SessionExited:
		return "bad"
	case task.SessionUncertain:
		return "warn"
	}
	return "quiet"
}

func capTone(state string) string {
	switch state {
	case "supported":
		return "live"
	case "restricted", "unknown":
		return "warn"
	}
	return "quiet"
}

// forkSeat is munsu fork <id>/<seat> <new> [-m BRIEF] --uuid U --gen N, once the lead confirmed
// it; an empty brief keeps the source's.
func (s *server) forkSeat(w http.ResponseWriter, r *http.Request) {
	s.seatAct(w, r, "Fork", func(e task.Env, tag string, p task.Pin) (outcome, bool, error) {
		title, back := "Fork "+tag, seatPath(r.PathValue("id"), r.PathValue("seat"))
		refuse := func(why, step string) (outcome, bool, error) {
			s.respond(w, r, http.StatusBadRequest, title, back, bad(why, step))
			return outcome{}, true, nil
		}
		id, brief := field(r, "new"), r.PostForm.Get("brief")
		if field(r, "confirm") == "" {
			return refuse("a fork starts another agent", "check the box that says so, then fork")
		}
		if id == "" {
			return refuse("a fork needs the new task's id", "fill it in")
		}
		var rf *refusal.Refusal
		if err := task.ValidateID(id); errors.As(err, &rf) {
			return refuse(rf.Why, rf.Step)
		}
		if !s.ready(w, r, e.Home, title, back) {
			return outcome{}, true, nil
		}
		ws := &warnings{}
		e.Warn = ws.add
		f, err := task.Fork(context.WithoutCancel(r.Context()), e, task.ForkOpts{From: tag, ID: id, Pin: p, Brief: brief, BriefGiven: strings.TrimSpace(brief) != ""})
		if f == nil {
			s.fail(w, r, title, back, err, ws)
			return outcome{}, true, nil
		}
		o := outcome{Kind: kindDone, Title: "Forked " + id, Lines: []line{{Text: "its " + f.Seat + " starts from a copy of " + tag + " at " + f.Tip}},
			Warnings: ws.all(), Link: "/tasks/" + id, LinkText: "Open " + id}
		status := http.StatusCreated
		if err != nil {
			// The task is written but not every seat started; it is live, so its page names the rest.
			var failed outcome
			status, failed = s.classify(r, title, err)
			o.Kind, o.Title, o.Why, o.Step = failed.Kind, "Forked "+id+", not every seat", failed.Why, failed.Step
		}
		s.respond(w, r, status, title, back, o)
		return outcome{}, true, nil
	})
}

// rewindTurns is munsu rewind <id>/<seat>, the list, at the run and generation the query names.
// It is read only when the lead asks, as it reads the whole conversation.
func (s *server) rewindTurns(w http.ResponseWriter, r *http.Request) {
	id, seat, ok := s.termPaths(w, r)
	if !ok {
		return
	}
	title, back := "Turns of "+id+"/"+seat, seatPath(id, seat)
	gen, err := strconv.Atoi(r.URL.Query().Get("gen"))
	p := task.Pin{UUID: r.URL.Query().Get("uuid"), Gen: gen}
	if err != nil || p.Gen < 1 || p.UUID == "" {
		s.respond(w, r, http.StatusBadRequest, title, back, bad("the request names no run and generation of the seat", "ask from the seat's page"))
		return
	}
	ws := &warnings{}
	e, ok := s.env(w, r, title, back, ws)
	if !ok {
		return
	}
	l, err := task.RewindPoints(r.Context(), e, id, seat, p)
	if err != nil {
		s.fail(w, r, title, back, err, ws)
		return
	}
	// A turn's prompt is conversation text; the turn stays choosable without it.
	hidden := s.conversationRefusal(whoOf(r))
	if hidden != nil {
		for i := range l.Points {
			l.Points[i].Prompt = ""
		}
	}
	s.render(w, r, http.StatusOK, turnsForm(l, hidden))
}

// rewindSeat is munsu rewind <id>/<seat> --to POINT --uuid U --gen N, once the lead confirmed it.
func (s *server) rewindSeat(w http.ResponseWriter, r *http.Request) {
	s.seatAct(w, r, "Rewind", func(e task.Env, tag string, p task.Pin) (outcome, bool, error) {
		title, back := "Rewind "+tag, seatPath(r.PathValue("id"), r.PathValue("seat"))
		refuse := func(why, step string) (outcome, bool, error) {
			s.respond(w, r, http.StatusBadRequest, title, back, bad(why, step))
			return outcome{}, true, nil
		}
		point := field(r, "point")
		if point == "" {
			return refuse("a rewind needs the turn to go back to", "pick one from the list")
		}
		if field(r, "confirm") == "" {
			return refuse("a rewind ends the seat's process and its later turns leave the conversation", "check the box that says so, then rewind")
		}
		if !s.ready(w, r, e.Home, title, back) {
			return outcome{}, true, nil
		}
		ws := &warnings{}
		e.Warn = ws.add
		res, err := task.Rewind(context.WithoutCancel(r.Context()), e, r.PathValue("id"), r.PathValue("seat"), point, p, false)
		if res == nil {
			s.fail(w, r, title, back, err, ws)
			return outcome{}, true, nil
		}
		after := "its conversation ends after: " + res.Point.Prompt
		if s.conversationRefusal(whoOf(r)) != nil {
			after = "its conversation ends at the turn of " + sessionAt(res.Point.At)
		}
		o := outcome{Kind: kindDone, Title: tag + " rewound", Lines: []line{{Text: after}, {Text: sinceLine(res.Point.Since)}}, Warnings: ws.all()}
		status := http.StatusOK
		if err != nil {
			// The seat is on the cut copy, and its launch is not proven.
			var failed outcome
			status, failed = s.classify(r, title, err)
			o.Kind, o.Title, o.Why, o.Step = failed.Kind, tag+" rewound, its launch unproven", failed.Why, failed.Step
		}
		s.respond(w, r, status, title, back, o)
		return outcome{}, true, nil
	})
}

// turnLabel is one turn's choice: when it ended, the commits newer than it and its prompt.
func turnLabel(p task.TurnPoint) string {
	s := sessionAt(p.At)
	if p.Since != nil {
		s += " · " + task.Count(p.Since.Commits, "newer commit")
	}
	if p.Prompt != "" {
		s += " · " + p.Prompt
	}
	return s
}

// sinceLine says what of the seat's tree a rewind leaves newer than its conversation.
func sinceLine(s *task.SinceRewind) string {
	if s == nil {
		return "only the conversation goes back"
	}
	return fmt.Sprintf("files and commits stay: %s committed after that turn by commit time, %s", task.Count(s.Commits, "commit"), task.Count(s.Uncommitted, "uncommitted file"))
}

// can reports whether the seat's harness and mode have capability name, and why not; both are
// empty when its capabilities are unknown.
func (v seatView) can(name string) (bool, string) {
	for _, c := range v.Capabilities {
		if c.Name == name {
			return c.State == "supported", c.Detail
		}
	}
	return false, ""
}

// sessionSpent is what a generation's counted run spent; one no run was counted for is unknown.
func sessionSpent(s task.Session) string {
	if s.Usage == nil {
		return "unknown"
	}
	return usageCost(*s.Usage) + ", " + usageTokens(*s.Usage)
}

func sessionDenied(s task.Session) string {
	if s.Denied == nil {
		return "unknown"
	}
	return strconv.Itoa(*s.Denied)
}

// sessionAt is t in the lead's zone, "unknown" when no record holds it.
func sessionAt(t time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	return t.Local().Format("2006-01-02 15:04:05")
}
