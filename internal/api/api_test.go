package api

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

func TestRoutes(t *testing.T) {
	const bearer = "Bearer operator-token"
	h := Handler(store.Home{Root: t.TempDir()}, NewCreds(Keys{Token: "operator-token"}), func() (task.Env, error) {
		return task.Env{}, errors.New("bad config")
	}, log.New(io.Discard, "", 0))
	for _, c := range []struct {
		method, path, auth, mime, body string
		code                           int
		want                           string
	}{
		{"GET", "/v1/health", "", "", "", 401, "bearer"},
		{"GET", "/v1/health", "Bearer wrong", "", "", 401, "bearer"},
		{"GET", "/v1/health", bearer, "", "", 200, `{"status":"ok","watcher":"stopped"}`},
		{"GET", "/v1/tasks", bearer, "", "", 200, `"tasks":[]`},
		{"GET", "/v1/tasks/not-here", bearer, "", "", 404, "task not found"},
		{"GET", "/v1/tasks/not-here/events", bearer, "", "", 404, "task not found"},
		{"GET", "/v1/activity", "", "", "", 401, "bearer"},
		{"GET", "/v1/activity", bearer, "", "", 200, `"events":[]`},
		{"GET", "/v1/cost", "", "", "", 401, "bearer"},
		{"GET", "/v1/cost", bearer, "", "", 200, `"groups":[]`},
		{"GET", "/v1/no-route", bearer, "", "", 404, "route not found"},
		{"DELETE", "/v1/tasks", bearer, "", "", 405, "method"},
		{"POST", "/v1/tasks", bearer, "text/plain", "{}", 415, "Content-Type"},
		{"POST", "/v1/tasks", bearer, "application/json", "{}{}", 400, "one JSON object"},
		{"POST", "/v1/tasks", bearer, "application/json", `{"unknown":true}`, 400, "documented fields"},
		{"POST", "/v1/tasks", bearer, "application/json", `{}` + strings.Repeat(" ", 64<<10), 413, "64 KiB"},
		{"POST", "/v1/tasks", bearer, "application/json", `{"id":"test"}`, 400, "required"},
		{"POST", "/v1/tasks", bearer, "application/json", `{"id":"test","project":"app","brief":"work"}`, 503, "config.yaml"},
		{"POST", "/v1/tasks/test/stop", bearer, "application/json", `{"uuid":"old","discard":true}`, 400, "documented fields"},
		{"POST", "/v1/tasks/test/stop", bearer, "application/json", `{}`, 400, "uuid is required"},
		{"POST", "/v1/tasks/test/stop", bearer, "application/json", `{"uuid":"old"}`, 404, "task not found"},
	} {
		t.Run(c.method+" "+c.path+" "+c.want, func(t *testing.T) {
			req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
			req.Header.Set("Authorization", c.auth)
			req.Header.Set("Content-Type", c.mime)
			req.ContentLength = -1
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != c.code || !strings.Contains(w.Body.String(), c.want) || w.Header().Get("Content-Type") != "application/json" {
				t.Fatalf("%d %v %s; want %d and %q", w.Code, w.Header(), w.Body.String(), c.code, c.want)
			}
			if w.Code == 401 && w.Header().Get("WWW-Authenticate") == "" || w.Code == 405 && w.Header().Get("Allow") != "GET, HEAD, POST" {
				t.Fatalf("missing or wrong HTTP header: %v", w.Header())
			}
		})
	}
	// Empty credentials fail closed even against "Bearer ".
	empty := Handler(store.Home{Root: t.TempDir()}, NewCreds(Keys{}), func() (task.Env, error) {
		return task.Env{}, errors.New("unused")
	}, log.New(io.Discard, "", 0))
	req := httptest.NewRequest("GET", "/v1/health", nil)
	req.Header.Set("Authorization", "Bearer ")
	w := httptest.NewRecorder()
	empty.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Fatalf("empty token accepted: %d %s", w.Code, w.Body)
	}
}

// doneRec is the dir of tasks/.done record name, listed in the index as a stop lists the record
// it moves.
func doneRec(t *testing.T, h store.Home, name string) string {
	t.Helper()
	noErr(t, task.IndexDone(task.Env{Home: h}, name))
	return h.Done(name)
}

func TestTaskReadAndGuards(t *testing.T) {
	const bearer = "Bearer operator-token"
	h := store.Home{Root: t.TempDir()}
	ly, _, err := layout.Source("solo", h.Layouts())
	noErr(t, err)
	writeTask := func(dir, id, uuid string) {
		t.Helper()
		d := taskdir.Dir(dir)
		noErr(t, os.MkdirAll(dir, 0o700))
		noErr(t, store.WriteYAML(d.TaskYAML(), task.Task{ID: id, UUID: uuid, Project: "app", Host: "tmux"}))
		noErr(t, os.WriteFile(d.LayoutYAML(), ly, 0o600))
	}
	writeTask(h.Tasks("live-one"), "live-one", "u-live")
	writeTask(doneRec(t, h, "stopped-one.100"), "stopped-one", "u-stopped")
	for _, k := range []string{taskdir.EventTaskStarted, taskdir.EventRoundOpened} {
		if _, err := taskdir.Dir(h.Tasks("live-one")).AppendEvent(taskdir.Event{Kind: k}); err != nil {
			t.Fatal(err)
		}
	}

	sd := taskdir.Dir(h.Tasks("live-one")).Seat("soldier-1")
	noErr(t, os.MkdirAll(string(sd), 0o700))
	noErr(t, store.WriteYAML(sd.SeatYAML(), taskdir.Seat{Role: "soldier", Harness: "claude", Gen: 1}))

	cfg := &config.Config{Projects: map[string]config.Project{"app": {Path: t.TempDir()}}}
	handler := Handler(h, NewCreds(Keys{Token: "operator-token"}), func() (task.Env, error) {
		return task.Env{Home: h, Config: cfg}, nil
	}, log.New(io.Discard, "", 0))

	for _, c := range []struct {
		method, path, body string
		code               int
		want               string
	}{
		{"GET", "/v1/tasks", "", 200, `"id":"live-one"`},
		{"GET", "/v1/tasks/live-one", "", 200, `"state":"live"`},
		{"GET", "/v1/tasks/stopped-one", "", 200, `"state":"stopped"`},
		{"GET", "/v1/tasks/live-one/events?after=x", "", 400, "seq"},
		{"GET", "/v1/tasks/live-one/events?after=1", "", 200, `{"events":[{"seq":2,`},
		{"GET", "/v1/tasks/live-one/events?after=-1", "", 400, "seq"},
		{"GET", "/v1/tasks/live-one/events", "", 200, `{"events":[{"seq":1,`},
		{"GET", "/v1/tasks/live-one/events?follow=yes", "", 400, "follow"},
		{"GET", "/v1/tasks/live-one/events?limit=1001", "", 400, "limit"},
		{"GET", "/v1/tasks/live-one/events?limit=1", "", 200, `{"events":[{"seq":1,`},
		{"GET", "/v1/tasks/live-one/events?limit=1", "", 200, `}],"more":true,"uuid":"u-live"}`},
		{"GET", "/v1/tasks/live-one/events?after=1&limit=1", "", 200, `"more":false`},
		{"GET", "/v1/tasks/live-one/events?uuid=u-stopped", "", 404, "task not found"},
		{"GET", "/v1/tasks/stopped-one/events?uuid=u-stopped", "", 200, `{"events":[],"more":false,"uuid":"u-stopped"}`},
		{"GET", "/v1/tasks/live-one/seats/soldier-1", "", 200, `"uuid":"u-live","seat":"soldier-1","gen":1,"sessions":[{"gen":1,"harness":"claude","launch_unknown":true,"outcome":"waiting"`},
		{"GET", "/v1/tasks/live-one/seats/soldier-1?uuid=u-live", "", 200, `"state":"live"`},
		{"GET", "/v1/tasks/live-one/seats/soldier-1?uuid=u-stopped", "", 404, "task not found"},
		{"GET", "/v1/tasks/live-one/seats/nobody", "", 409, "has no seat nobody"},
		{"POST", "/v1/tasks/live-one/seats/soldier-1", "", 405, "method not allowed"},
		{"GET", "/v1/activity?limit=1", "", 200, `"task":"live-one","uuid":"u-live","project":"app","live":true,"seq":2`},
		{"GET", "/v1/activity?task=live-one&kind=task.started", "", 200, `"seq":1,`},
		{"GET", "/v1/activity?kind=task.exploded", "", 400, "not an event kind"},
		{"GET", "/v1/activity?limit=201", "", 400, "limit"},
		{"GET", "/v1/activity?before=forged", "", 400, "resync"},
		{"GET", "/v1/activity?after=1", "", 400, "follow=1"},
		{"POST", "/v1/activity", "", 405, "method not allowed"},
		{"GET", "/v1/cost?by=project&window=7d", "", 200, `"runs":[{"task":"live-one","uuid":"u-live","project":"app","live":true,`},
		{"GET", "/v1/cost?by=project", "", 200, `"task":"stopped-one"`},
		{"GET", "/v1/cost?window=1y", "", 400, "window"},
		{"POST", "/v1/tasks", `{"id":"new-one","project":"other","brief":"work"}`, 400, "project is not configured"},
		{"POST", "/v1/tasks", `{"id":"new-one","project":"app","brief":"work"}`, 503, "watcher is stopped"},
		{"POST", "/v1/tasks/live-one/stop", `{"uuid":"stale-uuid"}`, 409, "UUID has changed"},
	} {
		t.Run(c.method+" "+c.path+" "+c.want, func(t *testing.T) {
			req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
			req.Header.Set("Authorization", bearer)
			if c.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != c.code || !strings.Contains(w.Body.String(), c.want) {
				t.Fatalf("%d %s; want %d and %q", w.Code, w.Body.String(), c.code, c.want)
			}
		})
	}
}

// deadHost reports every seat dead, so a stop has no pane to end.
type deadHost struct{ pane.Host }

func (deadHost) Alive(pane.Addr, proc.Ident) proc.State { return proc.Dead }
func (deadHost) Kill(pane.Addr, proc.Ident) error       { return nil }

func TestIdempotencyKey(t *testing.T) {
	h := store.Home{Root: t.TempDir()}
	ly, _, err := layout.Source("solo", h.Layouts())
	noErr(t, err)
	for _, id := range []string{"one", "two", "three", "four"} {
		d := taskdir.Dir(h.Tasks(id))
		noErr(t, os.MkdirAll(string(d), 0o700))
		noErr(t, store.WriteYAML(d.TaskYAML(), task.Task{ID: id, UUID: "u-" + id, Project: "app", Host: "tmux"}))
		noErr(t, os.WriteFile(d.LayoutYAML(), ly, 0o600))
	}
	cfg := &config.Config{Projects: map[string]config.Project{"app": {Path: t.TempDir()}}}
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	// This serve is pid 1000, another live serve 2000; any other pid has ended.
	self, other := proc.Ident{PID: 1000, Start: now}, proc.Ident{PID: 2000, Start: now}
	probe := func(pid int) (proc.Ident, error) {
		switch pid {
		case os.Getpid():
			return self, nil
		case other.PID:
			return other, nil
		}
		return proc.Ident{}, proc.ErrNoProcess
	}
	failKey := ""
	write := func(p string, v any) error {
		if slices.ContainsFunc(v.(receipts).Receipts, func(r receipt) bool { return r.Key == failKey && r.Status != 0 }) {
			return errors.New("disk full")
		}
		return store.WriteYAML(p, v)
	}
	ledgerOf := func() *ledger { l := newLedger(h); l.probe, l.write = probe, write; return l }
	seed := func(key, path, body string, owner proc.Ident, op, id, uuid string) func() {
		return func() {
			noErr(t, ledgerOf().change(now, func(rs []receipt) ([]receipt, error) {
				return append(rs, receipt{Key: key, Fingerprint: fingerprint("POST", path, []byte(body)), At: now, Owner: &owner, Op: op, Task: id, UUID: uuid}), nil
			}))
		}
	}
	dead := proc.Ident{PID: 3000, Start: now}
	serve := func() http.Handler {
		return handler(&server{home: h, log: log.New(io.Discard, "", 0), now: func() time.Time { return now }, receipts: ledgerOf(),
			load: func() (task.Env, error) {
				return task.Env{Home: h, Config: cfg, Sys: task.OS(), Host: func(string) (pane.Host, error) { return deadHost{}, nil }}, nil
			}}, NewCreds(Keys{Token: "operator-token"}))
	}
	hd := serve()
	for _, c := range []struct {
		name, path, key, body string
		code                  int
		want                  string
		replayed              bool
		then                  func()
	}{
		{"a key with a space is refused", "/v1/tasks/one/stop", "a b", `{"uuid":"u-one"}`, 400, "Idempotency-Key", false, nil},
		{"a key over 255 characters is refused", "/v1/tasks/one/stop", strings.Repeat("k", 256), `{"uuid":"u-one"}`, 400, "Idempotency-Key", false, nil},
		{"a key of 255 characters runs", "/v1/tasks/one/stop", strings.Repeat("k", 255), `{"uuid":"u-one"}`, 200, `"state":"stopped"`, false, nil},
		{"its retry replays, though the task is gone", "/v1/tasks/one/stop", strings.Repeat("k", 255), `{ "uuid": "u-one" }`, 200, `"state":"stopped"`, true, nil},
		{"no key runs again", "/v1/tasks/one/stop", "", `{"uuid":"u-one"}`, 404, "task not found", false, nil},
		{"the key with another request is refused", "/v1/tasks/two/stop", strings.Repeat("k", 255), `{"uuid":"u-two"}`, 409, "different request", false, nil},
		{"a refusal before the stop keeps no receipt", "/v1/tasks/two/stop", "k2", `{"uuid":"stale"}`, 409, "UUID has changed", false, nil},
		{"so its key then runs another request", "/v1/tasks/two/stop", "k2", `{"uuid":"u-two"}`, 200, `"state":"stopped"`, false, func() { hd = serve() }},
		{"a restarted serve replays it", "/v1/tasks/two/stop", "k2", `{"uuid":"u-two"}`, 200, `"state":"stopped"`, true, func() { now = now.Add(receiptTTL - time.Second) }},
		{"until its last second", "/v1/tasks/two/stop", "k2", `{"uuid":"u-two"}`, 200, `"state":"stopped"`, true, func() { now = now.Add(time.Second) }},
		{"an expired receipt is dropped and the request runs", "/v1/tasks/two/stop", "k2", `{"uuid":"u-two"}`, 404, "task not found", false, nil},
		{"a start with a key runs", "/v1/tasks", "s1", `{"id":"new","project":"app","brief":"work"}`, 503, "watcher is stopped", false, func() { failKey = "w1" }},
		{"a stop whose receipt cannot be kept is answered as indeterminate", "/v1/tasks/three/stop", "w1", `{"uuid":"u-three"}`, 500, "indeterminate", false, func() { failKey = "" }},
		{"its retry gets the outcome its stopped task proves", "/v1/tasks/three/stop", "w1", `{"uuid":"u-three"}`, 200, `"uuid":"u-three"`, true,
			seed("s2", "/v1/tasks", `{"id":"new","project":"app","brief":"work"}`, other, "", "", "")},
		{"a key another live serve runs is refused", "/v1/tasks", "s2", `{"id":"new","project":"app","brief":"work"}`, 409, "still running", false,
			seed("s3", "/v1/tasks", `{"id":"new","project":"app","brief":"work"}`, dead, "", "", "")},
		{"a key whose serve ended before its start ran runs here", "/v1/tasks", "s3", `{"id":"new","project":"app","brief":"work"}`, 503, "watcher is stopped", false,
			seed("s4", "/v1/tasks", `{"id":"four","project":"app","brief":"work"}`, dead, opStart, "four", "u-reused")},
		{"a start whose task id was reused is indeterminate", "/v1/tasks", "s4", `{"id":"four","project":"app","brief":"work"}`, 409, "indeterminate", false,
			seed("s5", "/v1/tasks", `{"id":"four","project":"app","brief":"work"}`, dead, opStart, "four", "u-four")},
		{"a start its live task proves is replayed", "/v1/tasks", "s5", `{"id":"four","project":"app","brief":"work"}`, 201, `"uuid":"u-four"`, true, nil},
		{"and its receipt is kept", "/v1/tasks", "s5", `{"id":"four","project":"app","brief":"work"}`, 201, `"state":"live"`, true, nil},
	} {
		req := httptest.NewRequest("POST", c.path, strings.NewReader(c.body))
		req.Header.Set("Authorization", "Bearer operator-token")
		req.Header.Set("Content-Type", "application/json")
		if c.key != "" {
			req.Header.Set("Idempotency-Key", c.key)
		}
		w := httptest.NewRecorder()
		hd.ServeHTTP(w, req)
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.want) || (w.Header().Get("Idempotent-Replayed") == "true") != c.replayed {
			t.Fatalf("%s: %d %v %s; want %d and %q, replayed %v", c.name, w.Code, w.Header(), w.Body.String(), c.code, c.want, c.replayed)
		}
		if c.then != nil {
			c.then()
		}
	}
	kept, err := ledgerOf().read(now)
	if err != nil || slices.ContainsFunc(kept, func(r receipt) bool {
		return r.Key == "k2" || r.Key == "s1" || r.Key == "s3" || r.Status == 0 && r.Key != "s2" && r.Key != "s4"
	}) || index(kept, "s4") < 0 {
		t.Fatalf("receipts kept: %+v: %v", kept, err)
	}
	// A key whose request runs is refused to a second request until the first settles.
	l := ledgerOf()
	if _, running, err := l.claim("k3", "f", now); running || err != nil {
		t.Fatalf("first claim: running %v: %v", running, err)
	}
	if _, running, _ := l.claim("k3", "f", now); !running {
		t.Fatal("a second claim while k3 runs was not refused")
	}
	if _, running, _ := ledgerOf().claim("k3", "f", now); !running {
		t.Fatal("a second serve's claim while k3 runs was not refused")
	}
	noErr(t, l.settle("k3", nil, now))
	if _, running, _ := l.claim("k3", "f", now); running {
		t.Fatal("k3 still runs after it settled")
	}
	var rs []receipt
	for i := range receiptCap + 1 {
		rs = append(rs, receipt{Key: strconv.Itoa(i), Status: 200, At: now.Add(time.Duration(i) * time.Second)})
	}
	rs = append(rs, receipt{Key: "claim", At: now.Add(-2 * receiptTTL)})
	if got := prune(rs, now.Add(receiptCap*time.Second)); len(got) != receiptCap+1 || got[0].Key != "claim" || got[1].Key != "1" {
		t.Fatalf("prune kept %d receipts from %s", len(got), got[0].Key)
	}
}

// TestEventStream: a followed stream replays the journal past Last-Event-ID, sends an event
// appended while it is open, and ends once its run stops; a bad Last-Event-ID is refused.
func TestEventStream(t *testing.T) {
	h := store.Home{Root: t.TempDir()}
	ly, _, err := layout.Source("solo", h.Layouts())
	noErr(t, err)
	d := taskdir.Dir(h.Tasks("t1"))
	noErr(t, errors.Join(os.MkdirAll(string(d), 0o700), store.WriteYAML(d.TaskYAML(), task.Task{ID: "t1", UUID: "u1", Project: "app", Host: "tmux"}),
		os.WriteFile(d.LayoutYAML(), ly, 0o600)))
	for _, k := range []string{taskdir.EventTaskStarted, taskdir.EventRoundOpened} {
		if _, err := d.AppendEvent(taskdir.Event{Kind: k}); err != nil {
			t.Fatal(err)
		}
	}
	const tick = 100 * time.Millisecond
	srv := httptest.NewServer(handler(&server{home: h, log: log.New(io.Discard, "", 0), now: time.Now, tick: tick}, NewCreds(Keys{Token: "operator-token"})))
	defer srv.Close()
	get := func(last string) *http.Response {
		req, err := http.NewRequestWithContext(t.Context(), "GET", srv.URL+"/v1/tasks/t1/events?follow=1", nil)
		noErr(t, err)
		req.Header.Set("Authorization", "Bearer operator-token")
		req.Header.Set("Last-Event-ID", last)
		resp, err := srv.Client().Do(req)
		noErr(t, err)
		return resp
	}
	if resp := get("one"); resp.StatusCode != 400 {
		t.Fatalf("Last-Event-ID one: %d", resp.StatusCode)
	}
	// HEAD on follow=1 writes SSE headers and returns without blocking in the stream loop.
	headReq, err := http.NewRequestWithContext(t.Context(), "HEAD", srv.URL+"/v1/tasks/t1/events?follow=1", nil)
	noErr(t, err)
	headReq.Header.Set("Authorization", "Bearer operator-token")
	headResp, err := srv.Client().Do(headReq)
	noErr(t, err)
	headResp.Body.Close()
	if headResp.StatusCode != 200 || headResp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("HEAD follow=1: %d %v", headResp.StatusCode, headResp.Header)
	}
	resp := get("1")
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("%d %v", resp.StatusCode, resp.Header)
	}
	r := bufio.NewReader(resp.Body)
	next := func() string {
		t.Helper()
		var b strings.Builder
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				t.Fatalf("stream ended after %q: %v", b.String(), err)
			}
			if line == "\n" {
				return b.String()
			}
			b.WriteString(line)
		}
	}
	if ev := next(); !strings.HasPrefix(ev, "id: 2\nevent: round.opened\ndata: {\"seq\":2,") {
		t.Fatalf("replayed %q", ev)
	}
	if _, err := d.AppendEvent(taskdir.Event{Kind: taskdir.EventRoundClosed, Round: 1, Detail: "PASS"}); err != nil {
		t.Fatal(err)
	}
	if ev := next(); !strings.HasPrefix(ev, "id: 3\nevent: round.closed\n") || !strings.Contains(ev, `"detail":"PASS"`) {
		t.Fatalf("live %q", ev)
	}
	// A stop moves the dir into its record, then appends its event; the stream reads the record
	// for it stopGrace ticks more, sends it and ends. The append comes a tick in, mostly after the
	// stream has read the run stopped, with 4 ticks to spare for a loaded machine.
	noErr(t, os.Rename(string(d), doneRec(t, h, "t1.100")))
	time.Sleep(tick)
	if _, err := taskdir.Dir(h.Done("t1.100")).AppendEvent(taskdir.Event{Kind: taskdir.EventTaskStopped}); err != nil {
		t.Fatal(err)
	}
	if ev := next(); !strings.HasPrefix(ev, "id: 4\nevent: task.stopped\n") {
		t.Fatalf("stop %q", ev)
	}
	if rest, err := io.ReadAll(r); err != nil || strings.Contains(string(rest), "id:") {
		t.Fatalf("after the stop: %q %v", rest, err)
	}
	// A replay longer than a page streams every event once, in order, across pages.
	for range pageMax + 200 {
		if _, err := taskdir.Dir(h.Done("t1.100")).AppendEvent(taskdir.Event{Kind: taskdir.EventRoundOpened}); err != nil {
			t.Fatal(err)
		}
	}
	long := get("0")
	defer long.Body.Close()
	all, err := io.ReadAll(long.Body)
	text := "\n" + string(all)
	ids := strings.Count(text, "\nid: ")
	if err != nil || ids != pageMax+204 || !strings.Contains(text, "\nid: 1\n") || !strings.Contains(text, "\nid: 1204\nevent: round.opened") || strings.Index(text, "\nid: 1000\n") > strings.Index(text, "\nid: 1001\n") {
		t.Fatalf("a long replay sent %d events: %v", ids, err)
	}
	// The activity of every run streams the same events with a cursor for each; a reconnect from
	// one resumes after it, a forged one resyncs from now, and leaving ends the stream.
	d2 := taskdir.Dir(h.Tasks("t2"))
	noErr(t, errors.Join(os.MkdirAll(string(d2), 0o700), store.WriteYAML(d2.TaskYAML(), task.Task{ID: "t2", UUID: "u2", Project: "app", Host: "tmux"}),
		os.WriteFile(d2.LayoutYAML(), ly, 0o600)))
	deadline, stop := context.WithTimeout(t.Context(), 20*time.Second)
	defer stop()
	actx, acancel := context.WithCancel(deadline)
	follow := func(ctx context.Context, last string) (*http.Response, func() string) {
		req, err := http.NewRequestWithContext(ctx, "GET", srv.URL+"/v1/activity?follow=1&task=t2", nil)
		noErr(t, err)
		req.Header.Set("Authorization", "Bearer operator-token")
		req.Header.Set("Last-Event-ID", last)
		resp, err := srv.Client().Do(req)
		noErr(t, err)
		ar := bufio.NewReader(resp.Body)
		return resp, func() string {
			t.Helper()
			var b strings.Builder
			for {
				line, err := ar.ReadString('\n')
				if err != nil {
					t.Fatalf("activity ended after %q: %v", b.String(), err)
				}
				if line == "\n" {
					return b.String()
				}
				b.WriteString(line)
			}
		}
	}
	forged, fnext := follow(actx, "forged")
	if ev := fnext(); forged.StatusCode != 200 || !strings.Contains(ev, "event: resync\n") || !strings.Contains(ev, "resync") {
		t.Fatalf("forged cursor: %d %q", forged.StatusCode, ev)
	}
	if _, err := d2.AppendEvent(taskdir.Event{Kind: taskdir.EventChecksPassed}); err != nil {
		t.Fatal(err)
	}
	ev := fnext()
	cur, _, _ := strings.Cut(strings.TrimPrefix(ev, "id: "), "\n")
	if !strings.Contains(ev, "event: activity\n") || !strings.Contains(ev, `"task":"t2","uuid":"u2"`) || !strings.Contains(ev, `"seq":1,`) {
		t.Fatalf("activity live %q", ev)
	}
	acancel()
	if _, err := io.ReadAll(forged.Body); err == nil {
		t.Fatal("the activity stream did not end with its request")
	}
	forged.Body.Close()
	for range 2 {
		if _, err := d2.AppendEvent(taskdir.Event{Kind: taskdir.EventRoundOpened}); err != nil {
			t.Fatal(err)
		}
	}
	again, anext := follow(deadline, cur)
	if ev := anext(); !strings.Contains(ev, `"seq":2,`) {
		t.Fatalf("reconnect after seq 1 read %q, want seq 2 next", ev)
	}
	again.Body.Close()
}

func noErr(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
