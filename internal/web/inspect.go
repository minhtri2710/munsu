package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/harness"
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

// inspect is a seat's page, or for htmx its state section, which refreshes on the run it shows.
func (s *server) inspect(w http.ResponseWriter, r *http.Request) {
	id, seat, ok := s.termPaths(w, r)
	if !ok {
		return
	}
	in, err := task.Inspect(task.Env{Home: s.cfg.Home}, id+"/"+seat, r.URL.Query().Get("uuid"))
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

func capTone(c harness.CapState) string {
	switch c {
	case harness.CapSupported:
		return "live"
	case harness.CapRestricted, harness.CapUnknown:
		return "warn"
	}
	return "quiet"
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
