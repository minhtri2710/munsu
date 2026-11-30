package api

import (
	"errors"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/layout"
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
}

func TestTaskReadAndGuards(t *testing.T) {
	const bearer = "Bearer operator-token"
	h := store.Home{Root: t.TempDir()}
	ly, _, err := layout.Source("solo", h.Layouts())
	if err != nil {
		t.Fatal(err)
	}
	writeTask := func(dir, id, uuid string) {
		t.Helper()
		d := taskdir.Dir(dir)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := store.WriteYAML(d.TaskYAML(), task.Task{ID: id, UUID: uuid, Project: "app", Host: "tmux"}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(d.LayoutYAML(), ly, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeTask(h.Tasks("live-one"), "live-one", "u-live")
	writeTask(h.Done("stopped-one.100"), "stopped-one", "u-stopped")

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
