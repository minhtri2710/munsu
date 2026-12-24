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

const token = "operator-token-0123456789abcdef0123"

// workbench serves New on a plain httptest.Server over a home holding live task fix.login and
// one task dir that does not load, with a policy that accepts token.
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
		Auth: func(s string) bool { return s == token }, Log: log.New(logs, "", 0)})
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

// TestWorkbench: the task list renders behind auth; sign-in, sign-out and the CSRF check each
// refuse their blocking case and admit the nearest valid one; tokens and session ids stay out
// of the logs.
func TestWorkbench(t *testing.T) {
	srv, logs := workbench(t)
	same := map[string]string{"Origin": srv.URL, "Sec-Fetch-Site": "same-origin"}
	cross := map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}
	browser := client(t)

	for _, c := range []struct {
		name   string
		c      *http.Client
		in     call
		code   int
		want   []string
		header [2]string
	}{
		{"page without auth goes to sign-in", client(t), call{"GET", "/", map[string]string{"Sec-Fetch-Mode": "navigate"}, nil}, 303, nil, [2]string{"Location", "/login"}},
		{"htmx without auth is 401", client(t), call{"GET", "/", map[string]string{"HX-Request": "true"}, nil}, 401, []string{"sign in"}, [2]string{"HX-Redirect", "/login"}},
		{"activity stream without auth is 401", client(t), call{"GET", "/activity/events?follow=1", map[string]string{"Accept": "text/event-stream"}, nil}, 401, nil, [2]string{}},
		{"agents without auth goes to sign-in", client(t), call{"GET", "/agents?project=app", map[string]string{"Sec-Fetch-Mode": "navigate"}, nil}, 303, nil, [2]string{"Location", "/login"}},
		{"wrong bearer is 401", client(t), call{"GET", "/", map[string]string{"Authorization": "Bearer wrong"}, nil}, 401, []string{"bearer"}, [2]string{"WWW-Authenticate", "Bearer"}},
		{"valid bearer lists tasks", client(t), call{"GET", "/", map[string]string{"Authorization": "Bearer " + token}, nil}, 200,
			[]string{"active tasks</dt><dd>1<", "1 task dir does", `href="/static/`}, [2]string{"Content-Security-Policy", "default-src 'self'"}},
		{"worker is public and revalidated", client(t), call{"GET", "/sw.js", nil, nil}, 200, []string{assetURL("ui/shell.js")}, [2]string{"Cache-Control", "no-cache"}},
		{"sign-in page is public", client(t), call{"GET", "/login", nil, nil}, 200, []string{`name="token"`}, [2]string{}},
		{"wrong token is refused", browser, call{"POST", "/login", same, url.Values{"token": {"wrong-token"}}}, 401, []string{"not valid"}, [2]string{}},
		{"cross-origin sign-in is refused", browser, call{"POST", "/login", cross, url.Values{"token": {token}}}, 403, nil, [2]string{}},
		{"same-origin sign-in opens a session", browser, call{"POST", "/login", same, url.Values{"token": {token}}}, 303, nil, [2]string{"Location", "/"}},
		{"session opens the workspace", browser, call{"GET", "/", map[string]string{"Sec-Fetch-Mode": "navigate"}, nil}, 200, []string{`<div id="app">`, assetURL("ui/shell.js")}, [2]string{}},
		{"cross-origin sign-out is refused", browser, call{"POST", "/logout", cross, nil}, 403, nil, [2]string{}},
		{"session survives the refused sign-out", browser, call{"GET", "/ui/tree", nil, nil}, 200, []string{"fix.login"}, [2]string{}},
		{"same-origin sign-out ends the session", browser, call{"POST", "/logout", same, nil}, 303, nil, [2]string{"Location", "/login"}},
		{"ended session is 401", browser, call{"GET", "/", map[string]string{"HX-Request": "true"}, nil}, 401, nil, [2]string{}},
		{"task page reads the task while config.yaml does not load", client(t), call{"GET", "/tasks/fix.login", map[string]string{"Authorization": "Bearer " + token}, nil}, 200,
			[]string{"fix.login", "config.yaml", "Observed", `data-observed="claude"`, "pill-warn", ">unknown<"}, [2]string{}},
		{"an action while config.yaml does not load says so", client(t), call{"POST", "/tasks/fix.login/review", map[string]string{"Authorization": "Bearer " + token, "HX-Request": "true"}, nil}, 500,
			[]string{"config.yaml does not load", "Next step", "munsu doctor"}, [2]string{}},
		{"an id no task can have is 404", client(t), call{"POST", "/tasks/BAD..id/review", map[string]string{"Authorization": "Bearer " + token}, nil}, 404,
			[]string{"Nothing here"}, [2]string{}},
		{"an unknown page opened by a browser is the workspace, as 404", client(t), call{"GET", "/nowhere", map[string]string{"Authorization": "Bearer " + token, "Sec-Fetch-Mode": "navigate"}, nil}, 404, []string{`<div id="app">`}, [2]string{}},
		{"unknown page needs auth", client(t), call{"GET", "/nowhere", map[string]string{"Authorization": "Bearer " + token}, nil}, 404, []string{"Nothing here"}, [2]string{}},
	} {
		res, body := do(t, c.c, srv.URL, c.in)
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
		if c.name == "same-origin sign-in opens a session" {
			var ck *http.Cookie
			for _, x := range res.Cookies() {
				if x.Name == sessionCookiePrefix+res.Request.URL.Port() {
					ck = x
				}
			}
			if ck == nil || !ck.HttpOnly || ck.SameSite != http.SameSiteStrictMode || ck.Path != "/" || ck.Secure || ck.Value == token || len(ck.Value) < 26 {
				t.Errorf("session cookie %+v; want HttpOnly, SameSite=Strict, Path=/, not Secure over plain HTTP, a random id", ck)
			} else if strings.Contains(logs.String(), ck.Value) {
				t.Error("logs hold the session id")
			}
		}
		if c.name == "wrong token is refused" && len(res.Cookies()) > 0 {
			t.Errorf("a refused sign-in set %v", res.Cookies())
		}
	}
	if strings.Contains(logs.String(), token) {
		t.Error("logs hold the token")
	}
	// Cookies do not include the port. A desktop launch and a fixed-port serve must
	// stay signed in independently in one browser, including when one signs out.
	other, _ := workbench(t)
	for _, tc := range []struct {
		base, method, path string
		status             int
	}{
		{srv.URL, "POST", "/login", 303},
		{other.URL, "POST", "/login", 303},
		{srv.URL, "GET", "/", 200},
		{other.URL, "GET", "/", 200},
		{other.URL, "POST", "/logout", 303},
		{other.URL, "GET", "/", 401},
		{srv.URL, "GET", "/", 200},
	} {
		in := call{method: tc.method, path: tc.path, header: map[string]string{"HX-Request": "true", "Origin": tc.base}}
		if tc.path == "/login" {
			in.form = url.Values{"token": {token}}
		}
		if res, _ := do(t, browser, tc.base, in); res.StatusCode != tc.status {
			t.Errorf("two serves: %s %s%s: %d, want %d", tc.method, tc.base, tc.path, res.StatusCode, tc.status)
		}
	}

	// Repeated failed sign-in attempts from one address are throttled with 429; the table above
	// already recorded one failed try from loopback, so loginMaxFails-1 more reach the limit.
	brute := client(t)
	for i := range loginMaxFails - 2 {
		if res, _ := do(t, brute, srv.URL, call{"POST", "/login", same, url.Values{"token": {"bad"}}}); res.StatusCode != 401 {
			t.Fatalf("failed login %d: %d, want 401", i+1, res.StatusCode)
		}
	}
	if res, _ := do(t, brute, srv.URL, call{"POST", "/login", same, url.Values{"token": {"bad"}}}); res.StatusCode != 401 {
		t.Fatalf("final pre-throttle login: %d, want 401", res.StatusCode)
	}
	if res, _ := do(t, brute, srv.URL, call{"POST", "/login", same, url.Values{"token": {token}}}); res.StatusCode != 429 || res.Header.Get("Retry-After") == "" {
		t.Errorf("throttled login: %d Retry-After=%q, want 429", res.StatusCode, res.Header.Get("Retry-After"))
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
	auth := func(string) bool { return false }
	lg := log.New(io.Discard, "", 0)
	lan := &LAN{Devices: device.NewStore(home), Pairing: device.NewPairing(time.Minute), URL: "https://192.168.1.20:7373"}
	for _, c := range []struct {
		name string
		cfg  Config
		want string
	}{
		{"no Load or Auth", Config{Home: home, Log: lg}, "Config needs Home, Load, Auth and Log"},
		{"no Home", Config{Load: load, Auth: auth, Log: lg}, "Config needs Home, Load, Auth and Log"},
		{"every field", Config{Home: home, Load: load, Auth: auth, Log: lg}, ""},
		{"LAN without a URL", Config{Home: home, Load: load, Auth: auth, Log: lg, LAN: &LAN{Devices: lan.Devices, Pairing: lan.Pairing}}, "LAN needs Devices, Pairing and URL"},
		{"LAN without Devices", Config{Home: home, Load: load, Auth: auth, Log: lg, LAN: &LAN{Pairing: lan.Pairing, URL: lan.URL}}, "LAN needs Devices, Pairing and URL"},
		{"LAN with every field", Config{Home: home, Load: load, Auth: auth, Log: lg, LAN: lan}, ""},
	} {
		h, err := New(c.cfg)
		if c.want == "" && (err != nil || h == nil) || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want) || h != nil) {
			t.Errorf("%s: New = %v, %v; want %q", c.name, h, err, c.want)
		}
	}
}

// TestOpen: /open signs a local address in once with a live code and is refused otherwise, each
// refusal beside its nearest valid row; a refusal from the LAN leaves the code alone, and a
// session it opened ends with the token it was bound to.
func TestOpen(t *testing.T) {
	home := store.Home{Root: t.TempDir()}
	codes := device.NewPairing(time.Minute)
	current := token
	lan := &LAN{Devices: device.NewStore(home), Pairing: device.NewPairing(time.Minute), URL: "https://192.168.1.20:7373"}
	handler, err := New(Config{Home: home, Load: func() (task.Env, error) { return task.Env{}, errors.New("unused") }, LAN: lan,
		Auth: func(s string) bool { return s == current }, Log: log.New(io.Discard, "", 0),
		Open: &LocalOpen{Codes: codes, Token: func() string { return current }}})
	noErr(t, err)
	get := func(from, code string, session *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/open?code="+code, nil)
		req.RemoteAddr = from
		if session != nil {
			req = httptest.NewRequest("GET", "/", nil)
			req.RemoteAddr = from
			req.Header.Set("HX-Request", "true")
			req.AddCookie(session)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	code, _ := codes.Mint()
	for _, c := range []struct {
		name, from, code string
		status           int
		cookie           bool
	}{
		{"wrong code", "127.0.0.1:5000", "wrong", 401, false},
		{"empty code", "127.0.0.1:5000", "", 401, false},
		{"live code from the LAN", "192.168.1.50:5000", code, 401, false},
		{"live code from loopback", "[::1]:5000", code, 200, true},
		{"used code", "127.0.0.1:5000", code, 401, false},
	} {
		w := get(c.from, c.code, nil)
		h := w.Header()
		// A link a loopback browser could not use says so, alike for every bad code, and only
		// there; the LAN is told of no token file.
		body, loop := w.Body.String(), c.from != "192.168.1.50:5000"
		if strings.Contains(body, "used, expired or not valid") != (loop && !c.cookie) || strings.Contains(body, "api-token") && !loop {
			t.Errorf("%s: says of the link: %s", c.name, body)
		}
		if w.Code != c.status || (len(w.Result().Cookies()) > 0) != c.cookie || c.cookie && (!strings.Contains(w.Body.String(), `content="0;url=/"`) || strings.Contains(w.Body.String(), code)) ||
			h.Get("Referrer-Policy") != "no-referrer" || h.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %v %v; want %d, cookie %v, no-referrer and no-store", c.name, w.Code, w.Result().Cookies(), h, c.status, c.cookie)
		}
		if c.cookie {
			ck := w.Result().Cookies()[0]
			if ck.Name != sessionCookiePrefix+"0" || !ck.HttpOnly || ck.SameSite != http.SameSiteStrictMode || ck.Value == code {
				t.Errorf("%s: cookie %+v", c.name, ck)
			}
			if got := get("127.0.0.1:5000", "", ck).Code; got != 200 {
				t.Errorf("session from /open: %d, want 200", got)
			}
			current = "rotated-token-0123456789abcdef0123"
			if got := get("127.0.0.1:5000", "", ck).Code; got != 401 {
				t.Errorf("session after the token rotated: %d, want 401", got)
			}
		}
	}

	// The sign-in page by itself says nothing of a link; a source that failed too often is told to
	// wait, and nothing of the codes it tried.
	plain := httptest.NewRequest("GET", "/login", nil)
	plain.RemoteAddr = "127.0.0.1:5000"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, plain)
	if body := w.Body.String(); w.Code != 200 || strings.Contains(body, "used, expired") || strings.Contains(body, "wait a minute") {
		t.Errorf("GET /login: %d %s", w.Code, body)
	}
	for range 5 {
		get("127.0.0.2:5000", "wrong", nil)
	}
	w = get("127.0.0.2:5000", "wrong", nil)
	if body := w.Body.String(); w.Code != 429 || w.Header().Get("Retry-After") != "60" || !strings.Contains(body, "wait a minute") || strings.Contains(body, "used, expired") {
		t.Errorf("throttled link: %d %v %s", w.Code, w.Header(), body)
	}

	// A followed journal stream, of one task or of every run's activity, ends once its session
	// signs out.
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
		Auth: func(s string) bool { return s == token }, Log: log.New(io.Discard, "", 0), TermPoll: 10 * time.Millisecond,
		Events: stream, Activity: stream})
	noErr(t, err)
	evSrv := httptest.NewServer(evHandler)
	defer evSrv.Close()
	for _, path := range []string{"/tasks/t1/events", "/activity/events"} {
		evClient := client(t)
		evSame := map[string]string{"Origin": evSrv.URL, "Sec-Fetch-Site": "same-origin"}
		if res, _ := do(t, evClient, evSrv.URL, call{"POST", "/login", evSame, url.Values{"token": {token}}}); res.StatusCode != 303 {
			t.Fatalf("ev sign-in: %d", res.StatusCode)
		}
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

	// New refuses an Open missing a field, beside the nearest valid one.
	for _, c := range []struct {
		name string
		open *LocalOpen
		want string
	}{
		{"no Token", &LocalOpen{Codes: codes}, "Open needs Codes and Token"},
		{"Codes and Token", &LocalOpen{Codes: codes, Token: func() string { return token }}, ""},
	} {
		_, err := New(Config{Home: home, Load: func() (task.Env, error) { return task.Env{}, nil }, Auth: func(string) bool { return false }, Log: log.New(io.Discard, "", 0), Open: c.open})
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: New = %v, want %q", c.name, err, c.want)
		}
	}
}

func noErr(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
