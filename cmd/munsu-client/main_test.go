//go:build !windows

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/api"
	"github.com/minhtri2710/munsu/internal/device"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/web"
)

func TestClient(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	home := store.Home{Root: t.TempDir()}
	cert, err := device.LoadCert(home, nil, time.Now())
	check(err)
	log := log.New(io.Discard, "", 0)
	lan := &web.LAN{Devices: device.NewStore(home), Pairing: device.NewPairing(time.Minute), URL: "https://127.0.0.1"}
	dir := taskdir.Dir(home.Tasks("t1"))
	sd := dir.Seat("soldier-1")
	check(os.MkdirAll(string(sd), 0700))
	check(store.WriteYAML(dir.TaskYAML(), task.Task{ID: "t1", UUID: "u1", Project: "app", Host: "tmux"}))
	ly, _, err := layout.Source("solo", home.Layouts())
	check(err)
	check(os.WriteFile(dir.LayoutYAML(), ly, 0600))
	check(store.WriteYAML(sd.SeatYAML(), taskdir.Seat{Role: "soldier", Gen: 1}))
	_, err = dir.AppendEvent(taskdir.Event{Kind: "task.started", Detail: "ok"})
	check(err)
	activity := api.ActivityHandler(home, log)
	var frames atomic.Int32
	// Break the stream mid-frame. Reconnect must use the last complete event's cursor,
	// not the interrupted frame's id, and ignore the duplicate from the test server.
	stream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("follow") == "" {
			activity.ServeHTTP(w, r)
			return
		}
		cursor := r.Header.Get("Last-Event-ID")
		w.Header().Set("Content-Type", "text/event-stream")
		const second = "id: two\nevent: activity\ndata: {\"task\":\"t1\",\"uuid\":\"u1\",\"seq\":2,\"kind\":\"second\"}\n\n"
		switch frames.Add(1) {
		case 1:
			if !strings.Contains(cursor, "u1:1") {
				t.Error("missing page cursor")
			}
			io.WriteString(w, second+"id: three\nevent: activity\ndata: {")
		case 2:
			if cursor != "two" {
				t.Error("lost cursor")
			}
			io.WriteString(w, second+"id: three\nevent: activity\ndata: {\"task\":\"t1\",\"uuid\":\"u1\",\"seq\":3,\"kind\":\"third\",\"detail\":\"\\u001b[31mred\"}\n\nevent: gap\ndata: {}\n\n")
		default:
			w.WriteHeader(401)
		}
	})
	load := func() (task.Env, error) {
		return task.Env{Home: home, Sys: task.OS(), Host: func(string) (pane.Host, error) { return nil, errors.New("no panes") }}, nil
	}
	wb, err := web.New(web.Config{Home: home, Load: load, LAN: lan, Log: log, Activity: stream})
	check(err)
	var lost, redirect atomic.Bool
	var sends atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected auth header")
		}
		// The client is another computer: what this machine's own address admits is not its doing.
		r.RemoteAddr = "192.0.2.1:5000"
		if redirect.Load() {
			http.Redirect(w, r, "https://127.0.0.1:1/", http.StatusSeeOther)
			return
		}
		if r.URL.Path == "/send" {
			sends.Add(1)
			if lost.Load() {
				wb.ServeHTTP(httptest.NewRecorder(), r)
				panic(http.ErrAbortHandler)
			}
		}
		wb.ServeHTTP(w, r)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert.TLS}}
	srv.Config.ErrorLog = log
	srv.StartTLS()
	defer srv.Close()
	path := home.TLS("cert.pem")
	data, err := os.ReadFile(path)
	check(err)
	for _, tc := range []struct {
		origin string
		pem    []byte
		want   bool
	}{
		{"http://localhost", data, false}, {"https://wrong.invalid", data, false}, {srv.URL, append(bytes.Clone(data), []byte("-----BEGIN PRIVATE KEY-----")...), false}, {srv.URL, data, true},
	} {
		if _, err := newClient(tc.origin, tc.pem, io.Discard); (err == nil) != tc.want {
			t.Errorf("%s: valid=%t", tc.origin, err == nil)
		}
	}
	other := store.Home{Root: t.TempDir()}
	_, err = device.LoadCert(other, nil, time.Now())
	check(err)
	code, _ := lan.Pairing.Mint()
	var out bytes.Buffer
	invoke := func(args ...string) error {
		return run(t.Context(), append([]string{srv.URL, path}, args...), strings.NewReader(code+"\nhello\n"), &out)
	}
	if err := run(t.Context(), []string{srv.URL, other.TLS("cert.pem"), "activity"}, strings.NewReader(code+"\n"), io.Discard); err == nil {
		t.Fatal("wrong cert accepted")
	}
	redirect.Store(true)
	if err := invoke("activity"); err == nil || !strings.Contains(err.Error(), "303") {
		t.Fatal("followed redirect")
	}
	redirect.Store(false)
	if err := invoke("activity", "--follow"); err == nil || !strings.Contains(err.Error(), "gap") {
		t.Fatalf("activity: %v", err)
	}
	if !strings.Contains(out.String(), cert.Fingerprint) || strings.Contains(out.String(), code) || strings.Contains(out.String(), "\x1b") || strings.Count(out.String(), "second") != 1 || !strings.Contains(out.String(), "third red") || !strings.Contains(out.String(), "task.started") {
		t.Error("incorrect fingerprint, unsafe output or missing/duplicate event")
	}
	if strings.Count(out.String(), "disconnected") != 1 || strings.Count(out.String(), "reconnected") != 1 {
		t.Error("missing stream status")
	}
	if err := run(t.Context(), []string{srv.URL, path, "send", "t1/soldier-1"}, strings.NewReader(code+"\n"+strings.Repeat("x", 256<<10)+"\n"), io.Discard); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Error("oversized message not refused")
	}
	unspent, _ := lan.Pairing.Mint()
	if err := run(t.Context(), []string{srv.URL, path, "send", "t1/soldier-1"}, strings.NewReader(unspent+"\n\n"), io.Discard); err == nil || !strings.Contains(err.Error(), "empty message") || lan.Pairing.Peek(unspent, "test") != nil {
		t.Errorf("empty message not refused before pairing: %v", err)
	}
	if err := invoke("activity"); err == nil || !strings.Contains(err.Error(), "401") || strings.Contains(err.Error(), code) {
		t.Error("spent code not safely refused")
	}
	for _, tc := range []struct {
		dry, drop bool
		want      int
	}{{true, false, 0}, {false, false, 1}, {false, true, 2}} {
		lost.Store(tc.drop)
		code, _ = lan.Pairing.Mint()
		args := []string{"send", "t1/soldier-1"}
		if tc.dry {
			args = append(args, "--dry-run")
		}
		err := invoke(args...)
		if tc.drop {
			if err == nil || !strings.Contains(err.Error(), "unknown") {
				t.Error("lost reply needs unknown result")
			}
		} else {
			check(err)
		}
		entries, err := os.ReadDir(dir.Seat("lead").Outbox())
		if !os.IsNotExist(err) {
			check(err)
		}
		if len(entries) != tc.want {
			t.Errorf("outbox: got %d want %d", len(entries), tc.want)
		}
	}
	if sends.Load() != 3 {
		t.Error("send retried")
	}
	ds, err := lan.Devices.List()
	check(err)
	if len(ds) != 0 {
		t.Fatal("device left paired")
	}
	c, err := newClient(srv.URL, data, io.Discard)
	check(err)
	defer c.http.CloseIdleConnections()
	code, _ = lan.Pairing.Mint()
	check(c.pair(t.Context(), code))
	ds, err = lan.Devices.List()
	check(err)
	check(lan.Devices.Revoke(ds[0].ID))
	if err := c.activity(context.Background(), io.Discard, false); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("revoked: %v", err)
	}
}
