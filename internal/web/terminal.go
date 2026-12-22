package web

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/a-h/templ"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/task"
)

// The seat terminal's defaults: how often a stream reads the seat's screen, and how long typing
// may pause before its session ends and the hold it put on comes off.
const (
	termPoll = 250 * time.Millisecond
	termIdle = 5 * time.Second
	// termKeepAlive is how long a stream whose screen does not change stays silent.
	termKeepAlive = 15 * time.Second
	// termMax is the most bytes one input post types.
	termMax = 16 << 10
)

// cspTerminal is csp for the seat terminal page: xterm.js sizes and colors its grid with style
// elements it creates, which style-src 'self' would block. Scripts stay 'self' alone.
var cspTerminal = strings.Replace(csp, "style-src 'self'", "style-src 'self' 'unsafe-inline'", 1)

// terms holds the open views of seat terminals, each one page's screen stream, and the seats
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

// view is one stream: its seat, and the browser session that opened it, "" for a bearer.
type view struct {
	id, key, session string
	seat             *seatTerm
}

func newTerms() *terms { return &terms{views: map[string]*view{}, seats: map[string]*seatTerm{}} }

func (ts *terms) open(tm *task.Terminal, session string) *view {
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
	v := &view{id: rand.Text(), key: key, session: session, seat: st}
	ts.views[v.id] = v
	return v
}

// mine is view id when it shows seat tag to session; a view is posted to only by its own.
func (ts *terms) mine(id, tag, session string) *view {
	v := ts.views[id]
	if v == nil || v.session != session || v.seat.tm.ID+"/"+v.seat.tm.Seat != tag {
		return nil
	}
	return v
}

// typer marks view id, of seat tag and session, as typing, and returns its seat's terminal.
func (ts *terms) typer(id, tag, session string) *task.Terminal {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	v := ts.mine(id, tag, session)
	if v == nil {
		return nil
	}
	v.seat.typers[id] = true
	return v.seat.tm
}

func (ts *terms) has(id, tag, session string) bool {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.mine(id, tag, session) != nil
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

// termView is a seat terminal page.
type termView struct {
	ID, Seat, Tag string
	Headless      bool
	// ReadOnly is why nothing can be typed, as a refusal shows it; Kind is "" when the seat
	// takes input.
	ReadOnly outcome
	Stream   string
	Input    string
	Leave    string
}

// termInput is the input and leave routes a seat terminal page names, none for a read-only seat.
func termInput(v termView) templ.Attributes {
	if v.Input == "" {
		return nil
	}
	return templ.Attributes{"data-term-input": v.Input, "data-term-leave": v.Leave}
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

// terminal is the seat terminal page: the seat's screen in xterm.js, and for a seat that takes
// input, the keys that type into it.
func (s *server) terminal(w http.ResponseWriter, r *http.Request) {
	id, seat, ok := s.termPaths(w, r)
	if !ok {
		return
	}
	tag := id + "/" + seat
	title, back := "Seat "+tag, "/tasks/"+id
	ws := &warnings{}
	e, ok := s.env(w, r, title, back, ws)
	if !ok {
		return
	}
	tm, err := task.OpenTerminal(e, tag)
	if err != nil {
		s.fail(w, r, title, back, err, ws)
		return
	}
	base := "/tasks/" + url.PathEscape(id) + "/seats/" + url.PathEscape(seat) + "/terminal"
	q := url.Values{"uuid": {tm.UUID}}
	if !tm.Headless {
		q.Set("gen", strconv.Itoa(tm.Gen))
	}
	v := termView{ID: id, Seat: seat, Tag: tag, Headless: tm.Headless, Stream: base + "/stream?" + q.Encode()}
	if tm.ReadOnly != nil {
		v.ReadOnly = outcome{Kind: kindRefused, Title: "Read-only", Why: tm.ReadOnly.Why, Step: tm.ReadOnly.Step}
	} else {
		v.Input, v.Leave = base+"/input", base+"/leave"
	}
	w.Header().Set("Content-Security-Policy", cspTerminal)
	s.render(w, r, http.StatusOK, terminalPage(v))
}

// screen is one frame of a seat's screen as the stream sends it.
type screen struct {
	Lines []string `json:"lines"`
	Rows  int      `json:"rows"`
	Cols  int      `json:"cols,omitempty"`
	X     int      `json:"x"`
	Y     int      `json:"y"`
}

// notice is a stream's word on why it shows no screen, a refusal's why and step.
type notice struct {
	Why  string `json:"why"`
	Step string `json:"step,omitempty"`
}

// stream sends the seat's screen as server-sent events while the page is open: "view" first,
// naming the view its input posts, then "screen" each time the screen differs from the last
// one sent, "notice" while it cannot be read, "typing" each time a typing session of the seat,
// and with it the workbench's hold, opens or ends, and "end" once the task stops or the
// sign-in ends. Each tick also ends a typing session that idled. When the page goes, its view
// leaves.
func (s *server) stream(w http.ResponseWriter, r *http.Request) {
	id, seat, ok := s.termPaths(w, r)
	if !ok {
		return
	}
	e, err := s.cfg.Load()
	if err != nil {
		s.cfg.Log.Printf("web: %s: config.yaml does not load: %v", r.URL.Path, err)
		http.Error(w, "config.yaml does not load; munsu doctor names the step", http.StatusInternalServerError)
		return
	}
	e.Warn = func(m string) { s.cfg.Log.Printf("web: terminal %s/%s: %s", id, seat, m) }
	tm, err := task.OpenTerminal(e, id+"/"+seat)
	if err != nil {
		status, o := s.classify(r, "Seat "+id+"/"+seat, err)
		writeJSON(w, status, map[string]notice{"refused": {o.Why, o.Step}})
		return
	}
	q := r.URL.Query()
	if q.Get("uuid") == "" || q.Get("uuid") != tm.UUID || !tm.Headless && q.Get("gen") != strconv.Itoa(tm.Gen) {
		writeJSON(w, http.StatusConflict, map[string]notice{"refused": {"the terminal is not for this run and seat generation", "open the seat's terminal again"}})
		return
	}
	p := whoOf(r)
	session := p.key()
	v := s.terms.open(tm, session)
	if v == nil {
		writeJSON(w, http.StatusConflict, map[string]notice{"refused": {"the previous seat generation still has an open view", "open the seat's terminal again"}})
		return
	}
	defer s.leaveView(e, v.id, task.TypingLeft)
	// The stream reads and idles the seat's shared terminal, which input types through; the one
	// opened here holds no session when another view's came first, and is dropped.
	tm = v.seat.tm

	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	send := func(event string, data any) bool {
		b, _ := json.Marshal(data)
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	if !send("view", map[string]string{"view": v.id}) {
		return
	}
	tick := time.NewTicker(s.poll)
	defer tick.Stop()
	var last []byte
	typing := false
	quiet := time.Now()
	for {
		if !s.live(p) {
			s.leaveView(e, v.id, task.TypingExpired)
			send("end", notice{Why: "the sign-in ended", Step: "sign in again"})
			return
		}
		if ended, err := tm.EndIdle(e, s.idle); ended {
			s.terms.idle(v.seat)
			if err != nil {
				s.cfg.Log.Printf("web: terminal %s: end of idle typing: %v", tm.ID+"/"+tm.Seat, err)
			}
		}
		if now := tm.Typing(); now != typing {
			if !send("typing", map[string]bool{"typing": now}) {
				return
			}
			typing, quiet = now, time.Now()
		}
		pv, err := tm.View(e, task.ScreenLines)
		var frame []byte
		event := "screen"
		var rf *refusal.Refusal
		switch {
		case errors.Is(err, task.ErrStopped):
			send("end", notice{Why: "task " + id + " stopped", Step: "its task page keeps the record (in a terminal, munsu ls " + id + ")"})
			return
		case errors.Is(err, task.ErrRestarted):
			send("end", notice{Why: "seat " + id + "/" + seat + " restarted", Step: "open its terminal again"})
			return
		case errors.As(err, &rf):
			_, o := s.classify(r, "", err)
			event, frame = "notice", must(json.Marshal(notice{o.Why, o.Step}))
		case err != nil:
			s.cfg.Log.Printf("web: terminal %s: %v", tm.ID+"/"+tm.Seat, err)
			event, frame = "notice", must(json.Marshal(notice{Why: "the screen cannot be read; see the munsu serve logs"}))
		default:
			frame = must(json.Marshal(frameOf(pv)))
		}
		if string(frame) != string(last) {
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, frame); err != nil || rc.Flush() != nil {
				return
			}
			last, quiet = frame, time.Now()
		} else if time.Since(quiet) >= termKeepAlive {
			if _, err := fmt.Fprint(w, ": keep-alive\n\n"); err != nil || rc.Flush() != nil {
				return
			}
			quiet = time.Now()
		}
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
		}
	}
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

// input types a post's data into the seat as its keys, through the view the page streams. The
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
	p := whoOf(r)
	session := p.key()
	tm := s.terms.typer(vid, id+"/"+seat, session)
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
	p := whoOf(r)
	session := p.key()
	if !s.terms.has(vid, id+"/"+seat, session) {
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
