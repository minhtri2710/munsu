package web

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/task"
)

// uploadTime is how long an upload's body may take, past serve's read timeout.
const uploadTime = 2 * time.Minute

// uploads keeps the record of each attached file no message has taken yet. It is in memory, where
// no seat can rewrite it, so a serve that restarts asks for the file again.
type uploads struct {
	mu   sync.Mutex
	held map[string]upload
}

type upload struct {
	task.Attachment
	by who
	at time.Time
}

func (u *uploads) add(by who, a task.Attachment) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.held == nil {
		u.held = map[string]upload{}
	}
	for name, h := range u.held {
		if time.Since(h.at) > 2*time.Hour {
			delete(u.held, name)
		}
	}
	u.held[a.Name] = upload{a, by, time.Now()}
}

// take removes the records of names that by uploaded, so one send alone uses each, and reports
// whether it held them all; else it takes none.
func (u *uploads) take(by who, names []string) ([]upload, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	var out []upload
	for _, n := range names {
		h, ok := u.held[n]
		if !ok || h.by != by {
			for _, o := range out {
				u.held[o.Name] = o
			}
			return nil, false
		}
		delete(u.held, n)
		out = append(out, h)
	}
	return out, true
}

// back keeps the records a send that sent nothing took.
func (u *uploads) back(hs []upload) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, h := range hs {
		u.held[h.Name] = h
	}
}

type composerWhy struct {
	Why  string `json:"why"`
	Step string `json:"step,omitempty"`
}

type composerFlag struct {
	OK  bool   `json:"ok"`
	Why string `json:"why,omitempty"`
}

type composerTurn struct {
	ID    string `json:"id"`
	State string `json:"state"`
}

type composerState struct {
	UUID    string       `json:"uuid"`
	Gen     int          `json:"gen"`
	Steer   composerFlag `json:"steer"`
	Blocked *composerWhy `json:"blocked"`
	Notes   []line       `json:"notes"`
	Stop    composerFlag `json:"stop"`
	Turn    composerTurn `json:"turn"`
	// Starting is a seat being spawned, to which nothing can be sent yet.
	Starting bool `json:"starting,omitempty"`
	Stale    bool `json:"stale,omitempty"`
	// Shows is whether this principal reads conversations, so sees there what it sent.
	Shows bool `json:"shows"`
}

func composerJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// composerEnv is the Env of a composer request, or its JSON failure.
func (s *server) composerEnv(w http.ResponseWriter, r *http.Request) (task.Env, bool) {
	e, fail := s.loadEnv(r, &warnings{})
	if fail != nil {
		composerJSON(w, http.StatusInternalServerError, composerWhy{fail.Why, fail.Step})
		return e, false
	}
	return e, true
}

func (s *server) composerFail(w http.ResponseWriter, r *http.Request, title string, err error) {
	status, o := s.msgClassify(r, title, err)
	if errors.Is(err, task.ErrTooLarge) {
		status = http.StatusRequestEntityTooLarge
	}
	composerJSON(w, status, composerWhy{o.Why, o.Step})
}

// composerBody reads a JSON request of at most 4 KiB into v.
func composerBody(w http.ResponseWriter, r *http.Request, v any) bool {
	err := errors.New("not JSON")
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		err = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(v)
	}
	switch {
	case errors.As(err, new(*http.MaxBytesError)):
		composerJSON(w, http.StatusRequestEntityTooLarge, composerWhy{"the request is over 4 KiB", "shorten it"})
	case err != nil:
		composerJSON(w, http.StatusBadRequest, composerWhy{"the request does not parse", "reload the page"})
	}
	return err == nil
}

func (s *server) composerGet(w http.ResponseWriter, r *http.Request) {
	e, ok := s.composerEnv(w, r)
	if !ok {
		return
	}
	id, seat := r.PathValue("id"), r.PathValue("seat")
	c, err := task.ComposerOf(e, id, seat, r.URL.Query().Get("uuid"))
	if err != nil {
		s.composerFail(w, r, "Read the composer", err)
		return
	}
	v := composerState{UUID: c.UUID, Gen: c.Gen, Starting: c.Starting, Steer: composerFlag{OK: true}, Stop: composerFlag{OK: c.NoStop == nil}, Turn: composerTurn{c.Turn.ID, c.Turn.State}, Notes: append([]line{}, s.mailNotes(e, id+"/"+seat)...)}
	v.Shows = s.conversationRefusal(whoOf(r)) == nil
	if c.Headless {
		v.Steer = composerFlag{Why: "a headless run takes no message mid-turn; it waits for the next run"}
	}
	if c.StaleBusy {
		v.Stale = true
		v.Notes = append(v.Notes, line{Text: "the turn was interrupted but the seat's hook still reads busy, so a queued message waits; send it with Steer", Warn: true})
	}
	if c.NoStop != nil {
		v.Stop.Why = c.NoStop.Why + "; " + c.NoStop.Step
	}
	if c.Blocked != nil {
		v.Blocked = &composerWhy{c.Blocked.Why, c.Blocked.Step}
	}
	composerJSON(w, http.StatusOK, v)
}

// sendFrom sends what /send posted. A uuid binds it to that run of the seat, and each
// attachment names a file uploaded for it.
func (s *server) sendFrom(r *http.Request, e task.Env, to string, text []byte, dry, steer bool) (string, error) {
	uuid, names := field(r, "uuid"), r.PostForm["attachment"]
	if uuid == "" && len(names) == 0 {
		return task.Send(e, to, text, dry, steer)
	}
	id, seat, addr := strings.Cut(to, "/")
	if uuid == "" || !addr || dry {
		return "", &refusal.Refusal{Why: "a message to one run or with files names its seat as <id>/<seat> and its run, and is not a route check", Step: "reload the page"}
	}
	held, ok := s.uploads.take(whoOf(r), names)
	if !ok {
		return "", &refusal.Refusal{Why: "an attached file is no longer held: it was sent already, or serve restarted, so nothing was sent", Step: "check the conversation, then attach it again"}
	}
	files := make([]task.Attachment, len(held))
	for i, h := range held {
		files[i] = h.Attachment
	}
	why, err := task.SendAt(e, id, seat, uuid, text, files, steer)
	if err != nil {
		s.uploads.back(held)
	}
	return why, err
}

func (s *server) composerAttach(w http.ResponseWriter, r *http.Request) {
	e, ok := s.composerEnv(w, r)
	if !ok {
		return
	}
	label, err := url.PathUnescape(r.Header.Get("X-Munsu-Name"))
	if err != nil {
		composerJSON(w, http.StatusBadRequest, composerWhy{"the file name does not decode", "attach it again"})
		return
	}
	// A writer with no deadline to set, as a test's recorder, keeps serve's.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(uploadTime))
	a, err := task.SaveAttachment(e, r.PathValue("id"), r.PathValue("seat"), r.Header.Get("X-Munsu-Run"), label, r.Body)
	if errors.Is(err, fs.ErrNotExist) {
		err = &refusal.Refusal{Why: "the task stopped while the file arrived", Step: "reload the page"}
	}
	if err != nil {
		s.composerFail(w, r, "Attach a file", err)
		return
	}
	s.uploads.add(whoOf(r), a)
	composerJSON(w, http.StatusOK, struct {
		Name  string `json:"name"`
		Label string `json:"label"`
		Size  int64  `json:"size"`
	}{a.Name, a.Label, a.Size})
}

func (s *server) composerFiles(w http.ResponseWriter, r *http.Request) {
	var in struct{ UUID, Q string }
	if !composerBody(w, r, &in) {
		return
	}
	e, ok := s.composerEnv(w, r)
	if !ok {
		return
	}
	v := struct {
		Files []string `json:"files"`
		Seats []string `json:"seats"`
		Why   string   `json:"why,omitempty"`
		Cut   bool     `json:"cut,omitempty"`
	}{Files: []string{}, Seats: []string{}}
	id, seat := r.PathValue("id"), r.PathValue("seat")
	seats, err := task.SeatNames(e, id, seat, in.UUID, in.Q)
	if err != nil {
		s.composerFail(w, r, "List files", err)
		return
	}
	v.Seats = append(v.Seats, seats...)
	files, cut, err := task.SeatFiles(r.Context(), e, id, seat, in.UUID, in.Q)
	var rf *refusal.Refusal
	switch {
	case errors.As(err, &rf):
		v.Why = rf.Why
	case err != nil:
		s.composerFail(w, r, "List files", err)
		return
	}
	v.Files, v.Cut = append(v.Files, files...), cut
	composerJSON(w, http.StatusOK, v)
}

func (s *server) composerStop(w http.ResponseWriter, r *http.Request) {
	var in struct {
		UUID, Turn string
		Gen        int
	}
	if !composerBody(w, r, &in) {
		return
	}
	e, ok := s.composerEnv(w, r)
	if !ok {
		return
	}
	proven, err := task.Interrupt(r.Context(), e, r.PathValue("id"), r.PathValue("seat"), in.UUID, in.Gen, in.Turn)
	if err != nil {
		s.composerFail(w, r, "Stop the turn", err)
		return
	}
	text := "The interrupt key was sent, but the session file does not show that the turn stopped."
	if proven {
		text = "Stopped."
	}
	composerJSON(w, http.StatusOK, struct {
		Stopped bool   `json:"stopped"`
		Text    string `json:"text"`
	}{proven, text})
}
