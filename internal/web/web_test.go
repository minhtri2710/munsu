package web

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/device"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// workbench serves New on a plain httptest.Server over a home holding live task fix.login and
// one task dir that does not load.
func workbench(t *testing.T) (*httptest.Server, *strings.Builder) {
	t.Helper()
	h := store.Home{Root: t.TempDir()}
	ly, _, err := layout.Source("solo", h.Layouts())
	noErr(t, err)
	d := taskdir.Dir(h.Tasks("fix.login"))
	noErr(t, os.MkdirAll(string(d), 0o700))
	noErr(t, store.WriteYAML(d.TaskYAML(), task.Task{ID: "fix.login", UUID: "u-1", Project: "app", Host: "tmux"}))
	noErr(t, os.WriteFile(d.LayoutYAML(), ly, 0o600))
	noErr(t, os.MkdirAll(d.Observed(), 0o700))
	noErr(t, store.WriteYAML(d.ObservedYAML("claude"), task.Observed{Host: "tmux", Pane: pane.ForeignAddr("%7:/tmp/h"), Where: "main:0.0", Adapter: "claude", Ident: proc.Ident{PID: 7}}))
	bad := taskdir.Dir(h.Tasks("broken"))
	noErr(t, os.MkdirAll(string(bad), 0o700))
	noErr(t, os.WriteFile(bad.TaskYAML(), []byte("id: [\n"), 0o600))

	logs := &strings.Builder{}
	handler, err := New(Config{Home: h, Load: func() (task.Env, error) { return task.Env{}, errors.New("unused") },
		Log: log.New(logs, "", 0)})
	noErr(t, err)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv, logs
}

func client(t *testing.T) *http.Client {
	jar, err := cookiejar.New(nil)
	noErr(t, err)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// phone pairs a device named phone and gives a browser that holds its cookie, and its id.
func phone(t *testing.T, base string, devices *device.Store) (*http.Client, string) {
	t.Helper()
	d, secret, err := devices.Add("phone")
	noErr(t, err)
	c := client(t)
	u, err := url.Parse(base)
	noErr(t, err)
	c.Jar.SetCookies(u, []*http.Cookie{{Name: deviceCookie, Value: secret, Path: "/"}})
	return c, d.ID
}

type call struct {
	method, path string
	header       map[string]string
	form         url.Values
}

func do(t *testing.T, c *http.Client, base string, in call) (*http.Response, string) {
	t.Helper()
	var body io.Reader
	if in.form != nil {
		body = strings.NewReader(in.form.Encode())
	}
	req, err := http.NewRequest(in.method, base+in.path, body)
	noErr(t, err)
	if in.form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range in.header {
		req.Header.Set(k, v)
	}
	res, err := c.Do(req)
	noErr(t, err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	noErr(t, err)
	return res, string(b)
}

// TestWorkbench: what a browser on this machine gets at each kind of address, with no sign-in and
// no cookie; TestAdmission has who is refused.
func TestWorkbench(t *testing.T) {
	srv, _ := workbench(t)

	for _, c := range []struct {
		name   string
		in     call
		code   int
		want   []string
		header [2]string
	}{
		{"the overview lists tasks", call{"GET", "/tasks", nil, nil}, 200,
			[]string{"active tasks</dt><dd>1<", "1 task dir does", `href="/static/`}, [2]string{"Content-Security-Policy", "default-src 'self'"}},
		{"worker is revalidated", call{"GET", "/sw.js", nil, nil}, 200, []string{assetURL("ui/shell.js")}, [2]string{"Cache-Control", "no-cache"}},
		{"the workspace", call{"GET", "/", map[string]string{"Sec-Fetch-Mode": "navigate"}, nil}, 200, []string{`<div id="app">`, assetURL("ui/shell.js")}, [2]string{}},
		{"task page reads the task while config.yaml does not load", call{"GET", "/tasks/fix.login", nil, nil}, 200,
			[]string{"fix.login", "config.yaml", "Observed", `data-observed="claude"`, "pill-warn", ">unknown<"}, [2]string{}},
		{"an action while config.yaml does not load says so", call{"POST", "/tasks/fix.login/review", map[string]string{"HX-Request": "true"}, nil}, 500,
			[]string{"config.yaml does not load", "Next step", "munsu doctor"}, [2]string{}},
		{"an id no task can have is 404", call{"POST", "/tasks/BAD..id/review", nil, nil}, 404,
			[]string{"Nothing here"}, [2]string{}},
		{"an unknown page opened by a browser is the workspace, as 404", call{"GET", "/nowhere", map[string]string{"Sec-Fetch-Mode": "navigate"}, nil}, 404, []string{`<div id="app">`}, [2]string{}},
		{"an unknown page the workspace asks for", call{"GET", "/nowhere", nil, nil}, 404, []string{"Nothing here"}, [2]string{}},
	} {
		res, body := do(t, client(t), srv.URL, c.in)
		if res.StatusCode != c.code {
			t.Errorf("%s: status %d, want %d: %s", c.name, res.StatusCode, c.code, body)
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(body, w) {
				t.Errorf("%s: body lacks %q", c.name, w)
			}
		}
		if k := c.header[0]; k != "" && !strings.Contains(res.Header.Get(k), c.header[1]) {
			t.Errorf("%s: %s is %q, want %q", c.name, k, res.Header.Get(k), c.header[1])
		}
		if len(res.Cookies()) > 0 {
			t.Errorf("%s: set %v", c.name, res.Cookies())
		}
	}

	// A content-addressed asset is cached for a year; another hash for the same path is not served.
	res, body := do(t, client(t), srv.URL, call{"GET", assetURL("vendor/htm/standalone.module.js"), nil, nil})
	if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Cache-Control"), "immutable") || !strings.Contains(body, "useState") {
		t.Errorf("asset: %d %v", res.StatusCode, res.Header)
	}
	if res, _ := do(t, client(t), srv.URL, call{"GET", "/static/0000000000000000/vendor/htm/standalone.module.js", nil, nil}); res.StatusCode != 404 {
		t.Errorf("asset at a stale hash: %d, want 404", res.StatusCode)
	}

	// New refuses a Config missing a field, each row beside its nearest valid one.
	home := store.Home{Root: t.TempDir()}
	load := func() (task.Env, error) { return task.Env{}, errors.New("unused") }
	lg := log.New(io.Discard, "", 0)
	lan := &LAN{Devices: device.NewStore(home), Pairing: device.NewPairing(time.Minute), URL: "https://192.168.1.20:7373"}
	for _, c := range []struct {
		name string
		cfg  Config
		want string
	}{
		{"no Load", Config{Home: home, Log: lg}, "Config needs Home, Load and Log"},
		{"no Home", Config{Load: load, Log: lg}, "Config needs Home, Load and Log"},
		{"every field", Config{Home: home, Load: load, Log: lg}, ""},
		{"LAN without a URL", Config{Home: home, Load: load, Log: lg, LAN: &LAN{Devices: lan.Devices, Pairing: lan.Pairing}}, "LAN needs Devices, Pairing and URL"},
		{"LAN without Devices", Config{Home: home, Load: load, Log: lg, LAN: &LAN{Pairing: lan.Pairing, URL: lan.URL}}, "LAN needs Devices, Pairing and URL"},
		{"LAN with every field", Config{Home: home, Load: load, Log: lg, LAN: lan}, ""},
	} {
		h, err := New(c.cfg)
		if c.want == "" && (err != nil || h == nil) || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want) || h != nil) {
			t.Errorf("%s: New = %v, %v; want %q", c.name, h, err, c.want)
		}
	}
}

// TestThemeColor: the browser's own bars and an installed app's first screen have the page's colour.
func TestThemeColor(t *testing.T) {
	css := string(assets().files["ui/base.css"].data)
	page := regexp.MustCompile(`--page: (#\w+);`).FindAllStringSubmatch(css, -1)
	if len(page) != 2 {
		t.Fatalf("ui/base.css sets --page %d times, want once for dark, then for light", len(page))
	}
	dark, light := page[0][1], page[1][1]
	srv, _ := workbench(t)
	_, body := do(t, client(t), srv.URL, call{"GET", "/", map[string]string{"Sec-Fetch-Mode": "navigate"}, nil})
	for scheme, want := range map[string]string{"dark": dark, "light": light} {
		if m := `media="(prefers-color-scheme: ` + scheme + `)" content="` + want + `"`; !strings.Contains(body, m) {
			t.Errorf("no theme-color with %s", m)
		}
	}
	if m := string(assets().files["app.webmanifest"].data); strings.Count(m, `_color": "`+dark+`"`) != 2 {
		t.Errorf("the manifest's colours are not %s: %s", dark, m)
	}
}

// TestStreamEnds: a followed journal stream, of one task or of every run's activity, ends once its
// device signs out.
func TestStreamEnds(t *testing.T) {
	home := store.Home{Root: t.TempDir()}
	devices := device.NewStore(home)
	ended := make(chan string, 1)
	stream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
		ended <- r.URL.Path
	})
	evHandler, err := New(Config{Home: home, Load: func() (task.Env, error) { return task.Env{}, errors.New("unused") },
		LAN: &LAN{Devices: devices, Pairing: device.NewPairing(time.Minute), URL: lanURL}, Log: log.New(io.Discard, "", 0), TermPoll: 10 * time.Millisecond,
		Events: stream, Activity: stream})
	noErr(t, err)
	evSrv := httptest.NewServer(evHandler)
	defer evSrv.Close()
	for _, path := range []string{"/tasks/t1/events", "/activity/events"} {
		evClient, _ := phone(t, evSrv.URL, devices)
		evSame := map[string]string{"Origin": evSrv.URL, "Sec-Fetch-Site": "same-origin"}
		evCtx, evCancel := context.WithTimeout(context.Background(), 5*time.Second)
		evReq, err := http.NewRequestWithContext(evCtx, "GET", evSrv.URL+path+"?follow=1", nil)
		noErr(t, err)
		evReq.Header.Set("Accept", "text/event-stream")
		evRes, err := evClient.Do(evReq)
		noErr(t, err)
		if evRes.StatusCode != 200 {
			t.Fatalf("%s stream: %d", path, evRes.StatusCode)
		}
		if res, _ := do(t, evClient, evSrv.URL, call{"POST", "/logout", evSame, nil}); res.StatusCode != 303 {
			t.Fatalf("ev logout: %d", res.StatusCode)
		}
		select {
		case got := <-ended:
			if got != path {
				t.Errorf("ended %s, want %s", got, path)
			}
		case <-time.After(3 * time.Second):
			t.Errorf("%s stayed open after sign-out", path)
		}
		evRes.Body.Close()
		evCancel()
	}
}

func noErr(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
