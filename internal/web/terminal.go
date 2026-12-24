package web

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/task"
)

// The seat terminal's defaults: how often a stream reads the seat's screen, and how long typing
// may pause before its session ends and the hold it put on comes off.
const (
	termPoll = 250 * time.Millisecond
	termIdle = 5 * time.Second
	// termMax is the most bytes one input post types.
	termMax = 16 << 10
)

// terms holds the open views of seat terminals, each one window's channel, and the seats
// they show. Every view of a seat shares its task.Terminal, so one typing session, and its
// hold, spans them; the session ends when it idles, or when every view that typed in it, or
// every view of the seat, has gone. The last view's leave closes the terminal, so input that
// raced it types nothing, and a new view of the seat waits for that close.
type terms struct {
	mu    sync.Mutex
	views map[string]*view
	seats map[string]*seatTerm
}

type seatTerm struct {
	tm     *task.Terminal
	views  int
	typers map[string]bool
	// closed is set once the last view left, and closed once the terminal is.
	closed chan struct{}
}

// view is one channel: its seat, and the principal that opened it.
type view struct {
	id, key string
	p       who
	seat    *seatTerm
}

func newTerms() *terms { return &terms{views: map[string]*view{}, seats: map[string]*seatTerm{}} }

func (ts *terms) open(tm *task.Terminal, p who) *view {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	key := tm.ID + "/" + tm.Seat + " " + tm.UUID
	st := ts.seats[key]
	for st != nil && st.closed != nil {
		ts.mu.Unlock()
		<-st.closed
		ts.mu.Lock()
		st = ts.seats[key]
	}
	// A restarted seat may still have a view releasing the old generation's hold.
	if st != nil && st.tm.Gen != tm.Gen {
		return nil
	}
	if st == nil {
		st = &seatTerm{tm: tm, typers: map[string]bool{}}
		ts.seats[key] = st
	}
	st.views++
	v := &view{id: rand.Text(), key: key, p: p, seat: st}
	ts.views[v.id] = v
	return v
}

// mine is view id when it shows seat tag to p; a view is posted to only by its own principal.
func (ts *terms) mine(id, tag string, p who) *view {
	v := ts.views[id]
	if v == nil || v.p != p || v.seat.tm.ID+"/"+v.seat.tm.Seat != tag {
		return nil
	}
	return v
}

// typer marks view id, of seat tag and p, as typing, and returns its seat's terminal.
func (ts *terms) typer(id, tag string, p who) *task.Terminal {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	v := ts.mine(id, tag, p)
	if v == nil {
		return nil
	}
	v.seat.typers[id] = true
	return v.seat.tm
}

func (ts *terms) has(id, tag string, p who) bool {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.mine(id, tag, p) != nil
}

// leave closes view id, and for end ends the typing session of its seat when it ends with the
// view; the seat's last view closes its terminal.
func (ts *terms) leave(e task.Env, id, end string) (*task.Terminal, error) {
	ts.mu.Lock()
	v := ts.views[id]
	if v == nil {
		ts.mu.Unlock()
		return nil, nil
	}
	delete(ts.views, id)
	st := v.seat
	typed := st.typers[id]
	delete(st.typers, id)
	if st.views--; st.views > 0 {
		endTyping := typed && len(st.typers) == 0
		ts.mu.Unlock()
		if endTyping {
			return st.tm, st.tm.EndTyping(e, end)
		}
		return st.tm, nil
	}
	st.closed = make(chan struct{})
	ts.mu.Unlock()
	err := st.tm.Close(e, end)
	ts.mu.Lock()
	delete(ts.seats, v.key)
	close(st.closed)
	ts.mu.Unlock()
	return st.tm, err
}

// typing reports whether a typing session of this process holds seat id/seat now. A workbench
// hold that none does is one a serve that ended left behind, which only munsu hold --off ends.
func (ts *terms) typing(id, seat string) bool {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	for _, st := range ts.seats {
		if st.tm.ID == id && st.tm.Seat == seat && len(st.typers) > 0 {
			return true
		}
	}
	return false
}

// idle clears the typers of seat st, whose session idled.
func (ts *terms) idle(st *seatTerm) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	clear(st.typers)
}

func (s *server) termPaths(w http.ResponseWriter, r *http.Request) (id, seat string, ok bool) {
	id, ok = s.taskID(w, r)
	if !ok {
		return "", "", false
	}
	seat = r.PathValue("seat")
	if seat == "" || strings.ContainsAny(seat, "/ ") {
		s.render(w, r, http.StatusNotFound, notFoundPage())
		return "", "", false
	}
	return id, seat, true
}

// terminal is a seat's terminal tab, which the workspace draws.
func (s *server) terminal(w http.ResponseWriter, r *http.Request) {
	id, seat, ok := s.termPaths(w, r)
	if !ok {
		return
	}
	s.workspace(w, r, "Seat "+id+"/"+seat)
}

// screen is one frame of a seat's screen as its channel sends it.
type screen struct {
	Lines []string `json:"lines"`
	Rows  int      `json:"rows"`
	Cols  int      `json:"cols,omitempty"`
	X     int      `json:"x"`
	Y     int      `json:"y"`
}

// notice is a channel's word on why it shows no screen, a refusal's why and step.
type notice struct {
	Why  string `json:"why"`
	Step string `json:"step,omitempty"`
}

func must(b []byte, _ error) []byte { return b }

func frameOf(v pane.View) screen {
	return screen{Lines: v.Lines, Rows: v.Rows, Cols: v.Cols, X: v.CursorX, Y: v.CursorY}
}

// leaveView closes view id and ends its seat's typing session when it ends with the view.
func (s *server) leaveView(e task.Env, id, end string) {
	if tm, err := s.terms.leave(e, id, end); err != nil {
		s.cfg.Log.Printf("web: terminal %s: end of typing: %v", tm.ID+"/"+tm.Seat, err)
	}
}

// termForm parses an input or leave post: its view, and data, the bytes to type.
func (s *server) termForm(w http.ResponseWriter, r *http.Request, max int64) (view string, ok bool) {
	r.Body = http.MaxBytesReader(w, r.Body, max)
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]notice{"error": {Why: "the post did not parse", Step: "reload the page"}})
		return "", false
	}
	view = r.PostForm.Get("view")
	if view == "" {
		writeJSON(w, http.StatusBadRequest, map[string]notice{"error": {Why: "the post names no view", Step: "reload the page"}})
		return "", false
	}
	return view, true
}

// input types a post's data into the seat as its keys, through the view the window's channel holds. The
// first input of a session puts the seat on hold, which task.Terminal.Type does.
func (s *server) input(w http.ResponseWriter, r *http.Request) {
	id, seat, ok := s.termPaths(w, r)
	if !ok {
		return
	}
	vid, ok := s.termForm(w, r, 4*termMax)
	if !ok {
		return
	}
	data := r.PostForm.Get("data")
	if len(data) > termMax {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]notice{"error": {Why: fmt.Sprintf("one post types at most %d bytes", termMax), Step: "type it in parts"}})
		return
	}
	tm := s.terms.typer(vid, id+"/"+seat, whoOf(r))
	if tm == nil {
		writeJSON(w, http.StatusConflict, map[string]notice{"refused": {Why: "this page's view of seat " + id + "/" + seat + " is closed", Step: "reload the page"}})
		return
	}
	e, err := s.cfg.Load()
	if err != nil {
		s.cfg.Log.Printf("web: %s: config.yaml does not load: %v", r.URL.Path, err)
		writeJSON(w, http.StatusInternalServerError, map[string]notice{"error": {Why: "config.yaml does not load, so nothing was typed", Step: "fix it; munsu doctor names the step"}})
		return
	}
	e.Warn = func(m string) { s.cfg.Log.Printf("web: terminal %s/%s: %s", id, seat, m) }
	if err := tm.Type(e, []byte(data)); err != nil {
		status, o := s.classify(r, "Typing", err)
		key := "refused"
		if o.Kind != kindRefused {
			key = "error"
		}
		writeJSON(w, status, map[string]notice{key: {o.Why, o.Step}})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// leave closes a page's view as it goes, which ends the typing session it typed in.
func (s *server) leave(w http.ResponseWriter, r *http.Request) {
	id, seat, ok := s.termPaths(w, r)
	if !ok {
		return
	}
	vid, ok := s.termForm(w, r, 4<<10)
	if !ok {
		return
	}
	if !s.terms.has(vid, id+"/"+seat, whoOf(r)) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	e, err := s.cfg.Load()
	if err != nil {
		s.cfg.Log.Printf("web: %s: config.yaml does not load: %v", r.URL.Path, err)
		e = task.Env{Home: s.cfg.Home, Sys: task.OS()}
	}
	e.Warn = func(m string) { s.cfg.Log.Printf("web: terminal %s/%s: %s", id, seat, m) }
	s.leaveView(e, vid, task.TypingLeft)
	w.WriteHeader(http.StatusNoContent)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
