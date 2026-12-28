// Package web serves munsu's browser workbench: server-rendered templ pages, htmx and the workspace's modules
// assets embedded in the binary. It admits the machine it runs on and paired devices. It knows
// nothing of the CLI or of serve's listener, so any host can mount the handler New returns.
package web

//go:generate go run github.com/a-h/templ/cmd/templ@v0.3.1118 generate
//go:generate sh -c "touch -c *_templ.go"

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/a-h/templ"
	"github.com/minhtri2710/munsu/internal/chat"
	"github.com/minhtri2710/munsu/internal/device"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

// Config is what a host gives the workbench: the munsu home, the loader of the current task.Env
// for actions and the logger. Events, when set, serves a task's journal as the API's
// /v1/tasks/{id}/events does; the workbench mounts it behind its own admission at
// /tasks/{id}/events, and a task page streams it.
type Config struct {
	Home   store.Home
	Load   func() (task.Env, error)
	Log    *log.Logger
	Events http.Handler
	// Activity, when set, serves the follow of every run's events as the API's /v1/activity
	// does; the workbench mounts it behind its admission at /activity/events.
	Activity http.Handler
	// TermPoll is how often a seat terminal reads the seat's screen, and TermIdle how long its
	// typing may pause before the hold it put on the seat comes off; zero takes the defaults.
	TermPoll, TermIdle time.Duration
	// LAN, when set, turns on pairing of devices on the LAN; nil admits this machine alone.
	LAN *LAN
	// Chats runs the Human's own agents that chats talk to; nil is a host without chats.
	Chats *chat.Manager
}

// LAN is device pairing: the paired devices, the live pairing codes and the https://host:port
// a pairing code's link opens. With it a paired device's cookie admits a request from anywhere;
// only this machine may mint a pairing code.
type LAN struct {
	Devices *device.Store
	Pairing *device.Pairing
	URL     string
}

type server struct {
	cfg        Config
	terms      *terms
	poll, idle time.Duration
	// searches holds a slot for each search serve reads for.
	searches chan struct{}
	uploads  uploads
	// talks indexes the session files whose conversations pages read.
	talks task.Transcripts
	// access is who else than this machine reads conversations.
	access accessCache
	hub    hub
	tree   treeCache
	spans  spanCache
	// deciding holds one answer to a plan at a time.
	deciding sync.Mutex
	// channels are the live views a workspace window can open, by kind.
	channels map[string]opener
}

// New returns the workbench handler. It refuses a Config missing any field.
func New(c Config) (http.Handler, error) {
	_, h, err := newServer(c)
	return h, err
}

func newServer(c Config) (*server, http.Handler, error) {
	if c.Home.Root == "" || c.Load == nil || c.Log == nil {
		return nil, nil, errors.New("web: Config needs Home, Load and Log")
	}
	if l := c.LAN; l != nil && (l.Devices == nil || l.Pairing == nil || l.URL == "") {
		return nil, nil, errors.New("web: LAN needs Devices, Pairing and URL")
	}
	s := &server{cfg: c, tree: treeCache{moved: make(chan struct{})}, terms: newTerms(), searches: make(chan struct{}, searchSlots), poll: cmp.Or(c.TermPoll, termPoll), idle: cmp.Or(c.TermIdle, termIdle),
		hub: hub{conns: map[string]*conn{}}, channels: map[string]opener{}}
	s.channels["terminal"] = s.openTerminal
	s.channels["conversation"] = s.openConversation
	s.channels["chats"] = s.openChats
	s.channels["chat"] = s.openChat
	s.channels["work"] = s.openWork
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
	// data is what only the workspace reads, so no navigation gets it: another site's link opens
	// a page, never a stream, a lock or a git read.
	data := func(pattern string, content http.HandlerFunc) {
		private.HandleFunc("GET "+pattern, func(w http.ResponseWriter, r *http.Request) {
			if navigates(r) {
				http.Error(w, "refused: this address is not a page; open the workbench at /", http.StatusForbidden)
				return
			}
			content(w, r)
		})
	}
	page("/{$}", whole)
	page("/chats/{id}", whole)
	page("/chats/{id}/diagrams/{name}", s.chatted(s.chatDiagram))
	page("/tasks", s.home)
	page("/settings", whole)
	page("/tasks/{id}/seats/{seat}/chat", whole)
	data("/ui/tree", s.treePage)
	data("/ui/runs/{id}", s.runJSON)
	data("/ui/events", s.events)
	private.HandleFunc("POST /ui/events/{conn}", s.setChannels)
	data("/ui/workflows", s.workflowNames)
	data("/ui/chats/openers", s.chatted(s.openers))
	data("/ui/chats/{id}/conversation", s.chatted(s.chatConversation))
	data("/ui/chats/{id}/results/{run}", s.chatted(s.chatResult))
	private.HandleFunc("POST /ui/chats", s.chatted(s.newChat))
	private.HandleFunc("POST /ui/chats/{id}/{action}", s.chatted(s.chatAct))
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
	data("/tasks/{id}/seats/{seat}/rewind", s.rewindTurns)
	private.HandleFunc("POST /tasks/{id}/seats/{seat}/rewind", s.rewindSeat)
	page("/tasks/{id}/seats/{seat}/terminal", whole)
	private.HandleFunc("POST /tasks/{id}/seats/{seat}/terminal/input", s.input)
	private.HandleFunc("POST /tasks/{id}/seats/{seat}/terminal/leave", s.leave)
	data("/tasks/{id}/seats/{seat}/composer", s.composerGet)
	private.HandleFunc("POST /tasks/{id}/seats/{seat}/attachments", s.composerAttach)
	private.HandleFunc("POST /tasks/{id}/seats/{seat}/files", s.composerFiles)
	private.HandleFunc("POST /tasks/{id}/seats/{seat}/interrupt", s.composerStop)
	data("/tasks/{id}/seats/{seat}/conversation", s.conversation)
	data("/ui/conversation/access", s.getConversationAccess)
	private.HandleFunc("POST /ui/conversation/access", s.setConversationAccess)
	page("/inbox", s.leadInbox)
	page("/tasks/{id}/inbox", s.leadInbox)
	page("/tasks/{id}/seats/{seat}/inbox", s.seatInbox)
	private.HandleFunc("POST /inbox/ack", s.ack)
	private.HandleFunc("POST /send", s.send)
	private.HandleFunc("GET /tasks/{id}/handin/{sha}", whole)
	data("/tasks/{id}/changes", s.changes)
	data("/tasks/{id}/changes/file", s.changesFile)
	if c.Events != nil {
		data("/tasks/{id}/events", s.liveEvents(c.Events))
		s.channels["journal"] = relay(c.Events, journalPath)
	}
	page("/activity", s.activity)
	if c.Activity != nil {
		data("/activity/events", s.liveEvents(c.Activity))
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
	page("/workflows/changes/{id}", s.runChanges)
	private.HandleFunc("POST /workflows/accept/{id}", s.accept)
	private.HandleFunc("POST /workflows/merge/{id}", s.mergeResult)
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
	if c.LAN != nil {
		mux.HandleFunc("GET /pair", s.pairPage)
		mux.HandleFunc("POST /pair", s.pair)
	}
	mux.Handle("/", s.authed(private))
	return s, secure(http.NewCrossOriginProtection().Handler(s.gate(mux))), nil
}

const csp = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; " +
	"font-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// liveEvents runs the mounted journal handler and cancels its request context if the principal
// is revoked while an event stream is open.
func (s *server) liveEvents(next http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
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
	}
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
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

// workspace is what every page's URL answers to a browser: one document, which opens the tab its
// address names.
func (s *server) workspace(w http.ResponseWriter, r *http.Request, status int) {
	p := whoOf(r)
	s.render(w, r, status, workspacePage(s.marker(p), p.device != ""))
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
