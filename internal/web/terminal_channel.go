package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

// termOpened is a terminal channel's first event: the view its posts name, where they go, and why
// nothing can be typed. A read-only seat has no Input and no Leave.
type termOpened struct {
	View     string  `json:"view"`
	Input    string  `json:"input,omitempty"`
	Leave    string  `json:"leave,omitempty"`
	Headless bool    `json:"headless,omitempty"`
	ReadOnly *notice `json:"readOnly,omitempty"`
}

// termNotice is why a seat's screen cannot be shown: a refusal's own words, else only a pointer
// to the log, which alone gets the error.
func (s *server) termNotice(tag string, err error) notice {
	if errors.As(err, new(*refusal.Refusal)) || errors.As(err, new(*store.NoTask)) {
		_, o := s.classify(nil, "", err) // only an internal fault reads the request
		return notice{o.Why, o.Step}
	}
	s.cfg.Log.Printf("web: terminal %s: %v", tag, err)
	return notice{Why: "the screen cannot be read; see the munsu serve logs"}
}

// openTerminal opens a view of the seat's terminal for the run and generation c names. The
// channel sends "view" first, then "screen" each time the screen differs from the last one sent,
// "notice" while it cannot be read, "last" with what it last showed once its process ended, "typing" each time a typing session of the seat, and with it
// the workbench's hold, opens or ends, and "end" once the task stops or the seat restarts. Each
// tick also ends a typing session that idled. The view leaves when the channel ends.
func (s *server) openTerminal(_ context.Context, p who, c channel) (feed, *notice) {
	id, seat := c.Task, c.Seat
	tag := id + "/" + seat
	e, err := s.cfg.Load()
	if err != nil {
		s.cfg.Log.Printf("web: terminal %s: config.yaml does not load: %v", tag, err)
		return feed{}, &notice{Why: "config.yaml does not load", Step: "munsu doctor names the step"}
	}
	e.Warn = func(m string) { s.cfg.Log.Printf("web: terminal %s: %s", tag, m) }
	tm, err := task.OpenTerminal(e, tag)
	if err != nil {
		n := s.termNotice(tag, err)
		return feed{}, &n
	}
	if c.UUID != tm.UUID || !tm.Headless && c.Gen != tm.Gen {
		return feed{}, &notice{Why: "the terminal is not for this run and seat generation", Step: "open the seat's terminal again"}
	}
	v := s.terms.open(tm, p)
	if v == nil {
		return feed{}, &notice{Why: "the previous seat generation still has an open view", Step: "open the seat's terminal again"}
	}
	// What the view may do is what the seat allows now, not what it did when another view
	// opened the seat's shared terminal.
	first := termOpened{View: v.id, Headless: tm.Headless}
	if tm.ReadOnly != nil {
		n := s.termNotice(tag, tm.ReadOnly)
		first.ReadOnly = &n
	} else {
		base := "/tasks/" + url.PathEscape(id) + "/seats/" + url.PathEscape(seat) + "/terminal"
		first.Input, first.Leave = base+"/input", base+"/leave"
	}
	return feed{run: func(ctx context.Context, send func(string, any) bool) {
		defer func() {
			end := task.TypingLeft
			if !s.live(p) {
				end = task.TypingExpired
			}
			s.leaveView(e, v.id, end)
		}()
		if send("view", first) {
			s.watchScreen(ctx, e, v, send)
		}
	}}, nil
}

// lastOf is what an ended seat last showed: the screen its kept pane still holds, else the one
// munsu saved, and why that one could not be read.
func (s *server) lastOf(e task.Env, tm *task.Terminal, kept pane.View, gone error) (lastScreen, error) {
	out := lastScreen{screen: frameOf(kept), notice: s.termNotice(tm.ID+"/"+tm.Seat, gone)}
	var err error
	if len(kept.Lines) == 0 {
		var lines []string
		lines, err = tm.LastScreen(e)
		out.screen, out.Unread = frameOf(pane.View{Lines: lines, Rows: len(lines), CursorY: -1}), err != nil
	}
	out.Y = -1
	return out, err
}

// watchScreen reads v's screen every tick until ctx ends or the seat's terminal is over.
func (s *server) watchScreen(ctx context.Context, e task.Env, v *view, send func(string, any) bool) {
	tm := v.seat.tm
	tag := tm.ID + "/" + tm.Seat
	tick := time.NewTicker(s.poll)
	defer tick.Stop()
	var last string
	typing := false
	for ctx.Err() == nil {
		if ended, err := s.terms.idle(e, v.seat, s.idle); ended {
			if err != nil {
				s.cfg.Log.Printf("web: terminal %s: end of idle typing: %v", tag, err)
			}
		}
		if now := tm.Typing(); now != typing {
			if !send("typing", map[string]bool{"typing": now}) {
				return
			}
			typing = now
		}
		pv, err := v.seat.screen(e, s.poll)
		event, data := "screen", any(frameOf(pv))
		var unread error
		switch {
		case errors.Is(err, task.ErrStopped):
			send("end", notice{Why: "task " + tm.ID + " stopped", Step: "its task page keeps the record (in a terminal, munsu ls " + tm.ID + ")"})
			return
		case errors.Is(err, task.ErrRestarted):
			send("end", notice{Why: "seat " + tag + " restarted", Step: "open its terminal again"})
			return
		case errors.Is(err, task.ErrExited):
			event = "last"
			data, unread = s.lastOf(e, tm, pv, err)
		case err != nil:
			event, data = "notice", s.termNotice(tag, err)
		}
		frame := must(json.Marshal(data))
		if now := event + string(frame); now != last {
			// Logged with the frame that says it, not at each tick's read.
			if unread != nil {
				s.cfg.Log.Printf("web: terminal %s: the saved screen: %v", tag, unread)
			}
			if !send(event, json.RawMessage(frame)) {
				return
			}
			last = now
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
}
