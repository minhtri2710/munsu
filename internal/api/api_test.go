package api

import (
	"errors"
	"io"
	"log"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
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
