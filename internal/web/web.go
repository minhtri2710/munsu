// Package web serves munsu's browser workbench: server-rendered templ pages, htmx, the workspace's modules and xterm.js
// assets embedded in the binary, and browser sign-in on top of the host's token check. It knows
// nothing of the CLI or of serve's listener, so any host can mount the handler New returns.
package web

//go:generate go run github.com/a-h/templ/cmd/templ@v0.3.1118 generate
//go:generate sh -c "touch -c *_templ.go"

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/minhtri2710/munsu/internal/device"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

// AuthPolicy reports whether token is a credential the host accepts. The workbench calls it for
// a bearer header and for a token pasted on the sign-in page; it never stores or logs the token.
type AuthPolicy func(token string) bool

// Config is what a host gives the workbench: the munsu home, the loader of the current task.Env
// for actions, the token check and the logger. Events, when set, serves a task's journal as the
// API's /v1/tasks/{id}/events does; the workbench mounts it behind its own sign-in at
// /tasks/{id}/events, and a task page streams it.
type Config struct {
	Home   store.Home
	Load   func() (task.Env, error)
	Auth   AuthPolicy
	Log    *log.Logger
	Events http.Handler
	// Activity, when set, serves the follow of every run's events as the API's /v1/activity
	// does; the workbench mounts it behind its sign-in at /activity/events.
	Activity http.Handler
	// TermPoll is how often a seat terminal reads the seat's screen, and TermIdle how long its
	// typing may pause before the hold it put on the seat comes off; zero takes the defaults.
	TermPoll, TermIdle time.Duration
	// LAN, when set, turns on pairing of devices on the LAN; nil leaves every request as a
	// loopback-only host serves it.
	LAN *LAN
	// Open, when set, serves GET /open, the one-click sign-in link of a local address.
	Open *LocalOpen
}

// LocalOpen is the one-click sign-in: the live one-time codes /open takes, and the API token in
// force now, which a session it opens is bound to so a reload that rotates the token ends it.
type LocalOpen struct {
	Codes *device.Pairing
	Token func() string
}

// LAN is device pairing: the paired devices, the live pairing codes and the https://host:port
// a pairing code's link opens. With it the API token, bearer or sign-in, admits only a request
// from a loopback address, a paired device's cookie admits one from anywhere, and only a
// loopback sign-in may mint a pairing code.
type LAN struct {
	Devices *device.Store
	Pairing *device.Pairing
	URL     string
}

type server struct {
	cfg        Config
	sessions   *sessions
	loginFails *failLimiter
	terms      *terms
	poll, idle time.Duration
	// searches holds a slot for each search serve reads for.
	searches chan struct{}
	uploads  uploads
	// talks indexes the session files whose conversations pages read.
	talks task.Transcripts
	// access is who else than loopback reads conversations.
	access accessCache
	hub    hub
	// markerKey keys marker.
	markerKey []byte
	tree      treeCache
	// channels are the live views a workspace window can open, by kind.
	channels map[string]opener
}

// New returns the workbench handler. It refuses a Config missing any field.
func New(c Config) (http.Handler, error) {
	_, h, err := newServer(c)
	return h, err
}

func newServer(c Config) (*server, http.Handler, error) {
	if c.Home.Root == "" || c.Load == nil || c.Auth == nil || c.Log == nil {
		return nil, nil, errors.New("web: Config needs Home, Load, Auth and Log")
	}
	if l := c.LAN; l != nil && (l.Devices == nil || l.Pairing == nil || l.URL == "") {
		return nil, nil, errors.New("web: LAN needs Devices, Pairing and URL")
	}
	if o := c.Open; o != nil && (o.Codes == nil || o.Token == nil) {
		return nil, nil, errors.New("web: Open needs Codes and Token")
	}
	s := &server{cfg: c, sessions: newSessions(c.Auth), loginFails: newFailLimiter(), terms: newTerms(), searches: make(chan struct{}, searchSlots), poll: cmp.Or(c.TermPoll, termPoll), idle: cmp.Or(c.TermIdle, termIdle),
		hub: hub{conns: map[string]*conn{}}, channels: map[string]opener{}, markerKey: make([]byte, 32)}
	rand.Read(s.markerKey)
	s.channels["conversation"] = s.openConversation
	s.channels["terminal"] = s.openTerminal
	private := http.NewServeMux()
	// A page's URL answers a browser with the workspace, which opens it as a tab, and the
	// workspace with the page's own content.
	page := func(pattern string, content http.HandlerFunc) {
		private.HandleFunc("GET "+pattern, func(w http.ResponseWriter, r *http.Request) {
			if navigates(r) {
				s.workspace(w, r, http.StatusOK)
				return
			}
			content(w, r)
		})
	}
	whole := func(w http.ResponseWriter, r *http.Request) { s.workspace(w, r, http.StatusOK) }
	page("/{$}", s.home)
	page("/settings", whole)
	page("/tasks/{id}/seats/{seat}/chat", whole)
	private.HandleFunc("GET /ui/tree", s.treePage)
	private.HandleFunc("GET /ui/runs/{id}", s.runJSON)
	private.HandleFunc("GET /ui/events", s.events)
	private.HandleFunc("POST /ui/events/{conn}", s.setChannels)
	page("/reviews", s.reviews)
	page("/agents", s.agents)
	private.HandleFunc("POST /tasks", s.start)
	page("/tasks/{id}", s.detail)
	private.HandleFunc("POST /tasks/{id}/stop/preview", s.stopPreview)
	private.HandleFunc("POST /tasks/{id}/stop", s.stopConfirm)
	private.HandleFunc("POST /tasks/{id}/review", s.review)
	private.HandleFunc("POST /tasks/{id}/dismiss", s.dismiss)
	page("/tasks/{id}/seats/{seat}", s.inspect)
	private.HandleFunc("POST /tasks/{id}/seats/{seat}/hold", s.holdSeat)
	private.HandleFunc("POST /tasks/{id}/seats/{seat}/release", s.releaseSeat)
	private.HandleFunc("POST /tasks/{id}/seats/{seat}/restart", s.restartSeat)
	private.HandleFunc("POST /tasks/{id}/seats/{seat}/fork", s.forkSeat)
	private.HandleFunc("GET /tasks/{id}/seats/{seat}/rewind", s.rewindTurns)
	private.HandleFunc("POST /tasks/{id}/seats/{seat}/rewind", s.rewindSeat)
	page("/tasks/{id}/seats/{seat}/terminal", s.terminal)
	private.HandleFunc("GET /tasks/{id}/seats/{seat}/terminal/stream", s.stream)
	private.HandleFunc("POST /tasks/{id}/seats/{seat}/terminal/input", s.input)
	private.HandleFunc("POST /tasks/{id}/seats/{seat}/terminal/leave", s.leave)
	private.HandleFunc("GET /tasks/{id}/seats/{seat}/composer", s.composerGet)
	private.HandleFunc("POST /tasks/{id}/seats/{seat}/attachments", s.composerAttach)
	private.HandleFunc("POST /tasks/{id}/seats/{seat}/files", s.composerFiles)
	private.HandleFunc("POST /tasks/{id}/seats/{seat}/interrupt", s.composerStop)
	private.HandleFunc("GET /tasks/{id}/seats/{seat}/conversation", s.conversation)
	private.HandleFunc("GET /ui/conversation/access", s.getConversationAccess)
	private.HandleFunc("POST /ui/conversation/access", s.setConversationAccess)
	page("/inbox", s.leadInbox)
	page("/tasks/{id}/inbox", s.leadInbox)
	page("/tasks/{id}/seats/{seat}/inbox", s.seatInbox)
	private.HandleFunc("POST /inbox/ack", s.ack)
	private.HandleFunc("POST /send", s.send)
	private.HandleFunc("GET /tasks/{id}/handin/{sha}", whole)
	private.HandleFunc("GET /tasks/{id}/changes", s.changes)
	private.HandleFunc("GET /tasks/{id}/changes/file", s.changesFile)
	if c.Events != nil {
		private.Handle("GET /tasks/{id}/events", s.liveEvents(c.Events))
		s.channels["journal"] = relay(c.Events, journalPath)
	}
	page("/activity", s.activity)
	if c.Activity != nil {
		private.Handle("GET /activity/events", s.liveEvents(c.Activity))
		s.channels["activity"] = relay(c.Activity, activityPath)
	}
	page("/cost", s.cost)
	page("/search", s.search)
	page("/schedules", s.schedules)
	private.HandleFunc("POST /schedules", s.addSchedule)
	private.HandleFunc("POST /schedules/{name}/{action}", s.changeSchedule)
	page("/workflows", s.workflows)
	page("/workflows/new/{name}", s.newWorkflow)
	private.HandleFunc("POST /workflows/new/{name}", s.runWorkflow)
	page("/workflows/create", s.createWorkflow)
	page("/workflows/edit/{name}", s.editWorkflow)
	private.HandleFunc("POST /workflows/editor", s.postWorkflow)
	private.HandleFunc("POST /workflows/{id}/steps/{step}/retry", s.retryWorkflow)
	page("/workflows/{id}", s.workflow)
	private.HandleFunc("POST /workflows/{id}/steps/{step}/decide", s.decide)
	private.HandleFunc("POST /workflows/{id}/steps/{step}/confirm", s.confirm)
	page("/devices", s.devices)
	private.HandleFunc("POST /devices/pair", s.mint)
	private.HandleFunc("POST /devices/{id}/revoke", s.revoke)
	private.HandleFunc("POST /logout", s.logout)
	private.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if navigates(r) {
			s.workspace(w, r, http.StatusNotFound)
			return
		}
		s.render(w, r, http.StatusNotFound, notFoundPage())
	})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /static/{hash}/{path...}", serveAsset)
	mux.HandleFunc("GET /sw.js", serveWorker)
	mux.HandleFunc("GET /login", func(w http.ResponseWriter, r *http.Request) {
		s.render(w, r, http.StatusOK, loginPage(false, !s.local(r)))
	})
	mux.HandleFunc("POST /login", s.login)
	if c.Open != nil {
		mux.HandleFunc("GET /open", s.open)
	}
	if c.LAN != nil {
		mux.HandleFunc("GET /pair", s.pairPage)
		mux.HandleFunc("POST /pair", s.pair)
	}
	mux.Handle("/", s.authed(private))
	return s, secure(http.NewCrossOriginProtection().Handler(mux)), nil
}

const csp = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; " +
	"font-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// liveEvents runs the mounted journal handler and cancels its request context if the principal
// is revoked, logged out or rotated while an event stream is open.
func (s *server) liveEvents(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("follow") != "1" {
			next.ServeHTTP(w, r)
			return
		}
		p := whoOf(r)
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		done := make(chan struct{})
		defer close(done)
		go func() {
			tick := time.NewTicker(s.poll)
			defer tick.Stop()
			for {
				select {
				case <-done:
					return
				case <-ctx.Done():
					return
				case <-tick.C:
					if !s.live(p) {
						cancel()
						return
					}
				}
			}
		}()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// secure sets the headers every workbench response carries; an asset overrides Cache-Control.
func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// workspace is what every page's URL answers to a browser: one document, which opens the tab its
// address names.
func (s *server) workspace(w http.ResponseWriter, r *http.Request, status int) {
	s.render(w, r, status, workspacePage(s.marker(whoOf(r))))
}

// navigates is whether r is a browser opening a page, not the workspace or a script reading one.
func navigates(r *http.Request) bool {
	if r.Header.Get("HX-Request") != "" || r.Header.Get("X-Requested-With") != "" {
		return false
	}
	mode := r.Header.Get("Sec-Fetch-Mode")
	return mode == "navigate" || mode == "" && strings.Contains(r.Header.Get("Accept"), "text/html")
}

func (s *server) render(w http.ResponseWriter, r *http.Request, status int, c templ.Component) {
	var buf bytes.Buffer
	if err := c.Render(r.Context(), &buf); err != nil {
		s.cfg.Log.Printf("web: render %s: %v", r.URL.Path, err)
		http.Error(w, "the page did not render; see munsu serve logs", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}
