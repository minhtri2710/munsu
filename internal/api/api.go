// Package api serves the local operator API.
package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

type taskView struct {
	ID      string `json:"id"`
	UUID    string `json:"uuid"`
	Project string `json:"project"`
	Layout  string `json:"layout"`
	Host    string `json:"host"`
	Parent  string `json:"parent,omitempty"`
	State   string `json:"state"`
	// Unreviewed is the sha of a hand-in no round reviews, which is not a PASS.
	Unreviewed string `json:"unreviewed,omitempty"`
}

func view(t *task.Task, state string) taskView {
	v := taskView{ID: t.ID, UUID: t.UUID, Project: t.Project, Layout: t.Layout.Name, Host: t.Host, Parent: t.Parent, State: state}
	v.Unreviewed, _ = t.Unreviewed()
	return v
}

type server struct {
	home     store.Home
	load     func() (task.Env, error)
	log      *log.Logger
	now      func() time.Time
	receipts *ledger
	// tick paces a followed event stream's reads of its journal.
	tick time.Duration
}

// Keys are serve's credentials: the API token, and the webhook signing secret when any
// receiver is set.
type Keys struct{ Token, Secret string }

// Creds holds the current Keys; a reload stores new ones while requests and deliveries read.
type Creds struct{ p atomic.Pointer[Keys] }

func NewCreds(k Keys) *Creds {
	c := &Creds{}
	c.Store(k)
	return c
}

func (c *Creds) Load() Keys { return *c.p.Load() }

func (c *Creds) Store(k Keys) { c.p.Store(&k) }

// Handler loads the current config before each mutation so plugin trust changes take effect.
func Handler(home store.Home, creds *Creds, load func() (task.Env, error), log *log.Logger) http.Handler {
	return handler(&server{home: home, load: load, log: log, now: time.Now, receipts: newLedger(home), tick: time.Second}, creds)
}

func handler(s *server, creds *Creds) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/health", route(http.MethodGet, s.health))
	list, start := route(http.MethodGet, s.list, http.MethodPost), s.idempotent(s.start)
	mux.HandleFunc("/v1/tasks", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			start(w, r)
			return
		}
		list(w, r)
	})
	mux.HandleFunc("/v1/tasks/{id}", route(http.MethodGet, s.get))
	mux.HandleFunc("/v1/tasks/{id}/seats/{seat}", route(http.MethodGet, s.seat))
	mux.HandleFunc("/v1/tasks/{id}/events", route(http.MethodGet, s.events))
	mux.HandleFunc("/v1/activity", route(http.MethodGet, s.activity))
	mux.HandleFunc("/v1/cost", route(http.MethodGet, s.cost))
	mux.HandleFunc("/v1/tasks/{id}/stop", route(http.MethodPost, s.idempotent(s.stop)))
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusNotFound, "route not found", nil)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		values := r.Header.Values("Authorization")
		if creds != nil && len(values) == 1 {
			scheme, value, ok := strings.Cut(values[0], " ")
			token := creds.Load().Token
			if ok && value != "" && token != "" {
				h, want := sha256.Sum256([]byte(value)), sha256.Sum256([]byte(token))
				if strings.EqualFold(scheme, "Bearer") && subtle.ConstantTimeCompare(h[:], want[:]) == 1 {
					mux.ServeHTTP(w, r)
					return
				}
			}
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="munsu"`)
		fail(w, http.StatusUnauthorized, "valid bearer token required", nil)
	})
}

func route(method string, next http.HandlerFunc, others ...string) http.HandlerFunc {
	allow := method
	if method == http.MethodGet {
		allow += ", HEAD"
	}
	if len(others) > 0 {
		allow += ", " + strings.Join(others, ", ")
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == method || method == http.MethodGet && r.Method == http.MethodHead {
			next(w, r)
			return
		}
		w.Header().Set("Allow", allow)
		fail(w, http.StatusMethodNotAllowed, "method not allowed", nil)
	}
}

type problem struct {
	Error string    `json:"error"`
	Task  *taskView `json:"task,omitempty"`
}

func send(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func fail(w http.ResponseWriter, status int, msg string, t *taskView) {
	send(w, status, problem{Error: msg, Task: t})
}

func (s *server) taskError(w http.ResponseWriter, err error, t *taskView) {
	var refusalErr *refusal.Refusal
	switch {
	case t == nil && errors.As(err, new(*store.NoTask)):
		fail(w, http.StatusNotFound, "task not found", nil)
	case t == nil && errors.As(err, &refusalErr):
		fail(w, http.StatusConflict, refusalErr.Error(), nil)
	default:
		s.log.Print(err)
		msg := "operation failed; see munsu serve logs"
		if t != nil {
			msg = "task state changed, but the operation did not finish; see munsu serve logs"
		}
		fail(w, http.StatusInternalServerError, msg, t)
	}
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if contentType != "application/json" {
		fail(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json", nil)
		return false
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, bodyLimit))
	d.DisallowUnknownFields()
	err := d.Decode(dst)
	if err == nil {
		err = d.Decode(new(any))
		if err == io.EOF {
			return true
		}
	}
	if r.ContentLength > bodyLimit || errors.As(err, new(*http.MaxBytesError)) {
		fail(w, http.StatusRequestEntityTooLarge, "JSON body exceeds 64 KiB", nil)
	} else {
		fail(w, http.StatusBadRequest, "expected one JSON object with the documented fields", nil)
	}
	return false
}

func (s *server) watcher() string {
	w, _ := beat.Readiness(s.home, proc.Probe, time.Now())
	return w
}

func (s *server) health(w http.ResponseWriter, _ *http.Request) {
	state, b := beat.Readiness(s.home, proc.Probe, time.Now())
	send(w, http.StatusOK, struct {
		Status  string    `json:"status"`
		Watcher string    `json:"watcher"`
		Beat    time.Time `json:"watcher_beat,omitzero"`
		Ready   time.Time `json:"watcher_ready,omitzero"`
	}{"ok", state, b.Time.UTC(), b.Ready.UTC()})
}

func (s *server) list(w http.ResponseWriter, _ *http.Request) {
	ts, bad, err := task.Scan(task.Env{Home: s.home})
	if err != nil {
		s.taskError(w, err, nil)
		return
	}
	tasks := make([]taskView, 0, len(ts))
	for _, t := range ts {
		tasks = append(tasks, view(t, "live"))
	}
	send(w, http.StatusOK, struct {
		Tasks   []taskView `json:"tasks"`
		Skipped int        `json:"skipped"`
	}{tasks, len(bad)})
}

func (s *server) get(w http.ResponseWriter, r *http.Request) {
	e, id := task.Env{Home: s.home}, r.PathValue("id")
	t, err := task.Load(e, id)
	if err == nil {
		send(w, http.StatusOK, view(t, "live"))
		return
	}
	if errors.As(err, new(*store.NoTask)) {
		rec, recErr := task.Stopped(e, id)
		switch {
		case recErr != nil:
			err = recErr
		case rec != nil:
			send(w, http.StatusOK, view(rec.Task, "stopped"))
			return
		}
	}
	s.taskError(w, err, nil)
}

// seat serves task.Inspect: the live run's seat, else its newest record's, or that of run uuid.
func (s *server) seat(w http.ResponseWriter, r *http.Request) {
	in, err := task.Inspect(task.Env{Home: s.home, Environ: os.Environ()}, r.PathValue("id")+"/"+r.PathValue("seat"), r.URL.Query().Get("uuid"))
	if err != nil {
		s.taskError(w, err, nil)
		return
	}
	send(w, http.StatusOK, in)
}

func (s *server) env(w http.ResponseWriter) (task.Env, bool) {
	e, err := s.load()
	if err != nil {
		s.log.Print(err)
		fail(w, http.StatusServiceUnavailable, "config.yaml does not load; see munsu serve logs", nil)
	}
	return e, err == nil
}

func (s *server) start(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID      string `json:"id"`
		Project string `json:"project"`
		Brief   string `json:"brief"`
		Layout  string `json:"layout"`
		Harness string `json:"harness"`
	}
	if !decode(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.ID) == "" || strings.TrimSpace(in.Project) == "" || strings.TrimSpace(in.Brief) == "" {
		fail(w, http.StatusBadRequest, "id, project and brief are required", nil)
		return
	}
	e, ok := s.env(w)
	if !ok {
		return
	}
	if e.Config.Projects[in.Project].Path == "" {
		fail(w, http.StatusBadRequest, "project is not configured", nil)
		return
	}
	if state := s.watcher(); state != beat.WatcherReady {
		fail(w, http.StatusServiceUnavailable, "watcher is "+state+"; run munsu watch or install the watcher service", nil)
		return
	}
	uuid := task.NewUUID()
	if !s.ran(w, opStart, in.ID, uuid) {
		return
	}
	t, err := task.Start(r.Context(), e, task.StartOpts{ID: in.ID, UUID: uuid, Project: in.Project, Brief: in.Brief, Layout: in.Layout, Harness: in.Harness, BriefGiven: true})
	switch {
	case err == nil && t.Queued != nil:
		send(w, http.StatusAccepted, view(t, "queued"))
	case err == nil:
		w.Header().Set("Location", "/v1/tasks/"+t.ID)
		send(w, http.StatusCreated, view(t, "live"))
	case t != nil:
		result := view(t, "live")
		s.taskError(w, err, &result)
	default:
		s.taskError(w, err, nil)
	}
}

func (s *server) stop(w http.ResponseWriter, r *http.Request) {
	var in struct {
		UUID string `json:"uuid"`
	}
	if !decode(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.UUID) == "" {
		fail(w, http.StatusBadRequest, "uuid is required", nil)
		return
	}
	id := r.PathValue("id")
	t, err := task.Load(task.Env{Home: s.home}, id)
	if err != nil {
		s.taskError(w, err, nil)
		return
	}
	if t.UUID != in.UUID {
		fail(w, http.StatusConflict, "task UUID has changed; read the task again", nil)
		return
	}
	e, ok := s.env(w)
	if !ok {
		return
	}
	if !s.ran(w, opStop, id, in.UUID) {
		return
	}
	result, err := task.Stop(r.Context(), e, id, task.StopOpts{UUID: in.UUID})
	switch {
	case result.Moved != nil:
		stopped := view(result.Moved, "stopped")
		if err != nil {
			s.taskError(w, err, &stopped)
			return
		}
		send(w, http.StatusOK, stopped)
	case err != nil:
		s.taskError(w, err, nil)
	default:
		fail(w, http.StatusConflict, "task is no longer live; read the task again", nil)
	}
}
