package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/api"
	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/device"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/testwait"
	"github.com/minhtri2710/munsu/internal/web"
)

// TestServeHandler: serve sends /v1/ to the API, which alone asks for the token creds holds now, so
// a reload refuses the old one and admits the new, and the rest to the workbench, which takes a
// loopback address for its credential. No answer lets another origin read it.
func TestServeHandler(t *testing.T) {
	const old, next = "old-token-000000000000000000000000", "new-token-000000000000000000000000"
	r := newRig(t, false)
	creds := api.NewCreds(api.Keys{Token: old})
	h, err := serveHandler(r.h, creds, nil, nil, func() (task.Env, error) { return task.Env{}, errors.New("unused") }, log.New(io.Discard, "", 0))
	noErr(t, err)
	for _, c := range []struct {
		method, path, auth string
		code               int
		ctype              string
		want               string
	}{
		{"GET", "/v1/health", "", 401, "application/json", "bearer"},
		{"GET", "/v1/health", old, 200, "application/json", `"status":"ok"`},
		{"OPTIONS", "/v1/health", "", 401, "application/json", ""},
		{"GET", "/v1/no-route", old, 404, "application/json", "route not found"},
		{"GET", "/tasks", "", 200, "text/html", "No live tasks"},
		{"GET", "/tasks/no.such/events", "", 404, "application/json", "task not found"},
		{"reload", "", next, 0, "", ""},
		{"GET", "/v1/health", old, 401, "application/json", "bearer"},
		{"GET", "/v1/health", next, 200, "application/json", `"status":"ok"`},
	} {
		if c.method == "reload" {
			creds.Store(api.Keys{Token: c.auth})
			continue
		}
		req := httptest.NewRequest(c.method, "http://127.0.0.1:7373"+c.path, nil)
		req.RemoteAddr = "127.0.0.1:5000"
		req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7373}))
		if c.auth != "" {
			req.Header.Set("Authorization", "Bearer "+c.auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != c.code || !strings.HasPrefix(w.Header().Get("Content-Type"), c.ctype) || !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("%s %s: %d %s %q; want %d %s and %q", c.method, c.path, w.Code, w.Header().Get("Content-Type"), w.Body, c.code, c.ctype, c.want)
		}
		for k := range w.Header() {
			if strings.HasPrefix(k, "Access-Control-") {
				t.Errorf("%s %s: answers %s", c.method, c.path, k)
			}
		}
	}
}

// TestServeLANHandler: with --lan, /v1/ answers only loopback, whatever the token.
func TestServeLANHandler(t *testing.T) {
	const tok = "lan-token-0000000000000000000000000"
	r := newRig(t, false)
	lan := &web.LAN{Devices: device.NewStore(r.h), Pairing: device.NewPairing(device.PairTTL), URL: "https://192.168.1.20:7373"}
	h, err := serveHandler(r.h, api.NewCreds(api.Keys{Token: tok}), lan, nil, func() (task.Env, error) { return task.Env{}, errors.New("unused") }, log.New(io.Discard, "", 0))
	noErr(t, err)
	for _, c := range []struct {
		name, from string
		code       int
	}{
		{"/v1 from the LAN", "192.168.1.50:5000", 401},
		{"/v1 from loopback", "127.0.0.1:5000", 200},
	} {
		req := httptest.NewRequest("GET", "/v1/health", nil)
		req.RemoteAddr = c.from
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != c.code {
			t.Errorf("%s: %d, want %d: %s", c.name, w.Code, c.code, w.Body)
		}
	}
}

// lockedBuf is a buffer serve writes from its goroutine while the test reads it.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// startServe runs munsu serve with args on the rig's home until the test's cleanup, and returns
// its stdout and stderr once its log says it listens, and that address.
func startServe(t *testing.T, r *rig, args ...string) (out, errs *lockedBuf, at string, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	out, errs = &lockedBuf{}, &lockedBuf{}
	a := *r.a
	a.out, a.err, a.ctx, a.environ = out, errs, ctx, os.Environ()
	done := make(chan int, 1)
	go func() { done <- a.run(append([]string{"serve"}, args...)) }()
	stop = sync.OnceFunc(func() {
		cancel()
		select {
		case code := <-done:
			if code != 0 {
				t.Errorf("serve %v exit %d: %s", args, code, errs)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("serve %v did not stop", args)
		}
	})
	t.Cleanup(stop)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, rest, ok := strings.Cut(errs.String(), "listening on "); ok {
			at, _, _ = strings.Cut(rest, "\n")
			return out, errs, at, stop
		}
		select {
		case code := <-done:
			t.Fatalf("serve %v exited %d: %s", args, code, errs)
		default:
		}
	}
	t.Fatalf("serve %v never listened: %s", args, errs)
	return
}

// TestChatIdentityEnds: a munsu that a chat's agent runs acts as its chat, and so does what it
// starts, but a watcher and a serve the agent runs act for every lead, so nothing they start is told
// of the chat. Each finishes a stopped task's pending stop, whose hook writes down the chat it got.
func TestChatIdentityEnds(t *testing.T) {
	const id = "0a1b2c3d-1111-4111-8111-111111111111"
	for _, tc := range []struct {
		name, want string
		run        func(t *testing.T, r *rig)
	}{
		{"the agent's own command", id, func(t *testing.T, r *rig) {
			if code := r.run("stop", "pend"); code != 0 {
				t.Fatalf("exit %d: %s", code, r.err.String())
			}
		}},
		{"a watcher it runs", "", func(t *testing.T, r *rig) {
			if code := r.run("watch", "--once"); code != 0 {
				t.Fatalf("exit %d: %s", code, r.err.String())
			}
		}},
		{"a serve it runs", "", func(t *testing.T, r *rig) {
			_, _, at, _ := startServe(t, r, "--listen", "127.0.0.1:0")
			req, err := http.NewRequest("POST", at+"/tasks/pend/stop", strings.NewReader("uuid=u-pend"))
			noErr(t, err)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Origin", at)
			res, err := http.DefaultClient.Do(req)
			noErr(t, err)
			defer res.Body.Close()
			if b, _ := io.ReadAll(res.Body); res.StatusCode != 200 {
				t.Fatalf("stop: %d %s", res.StatusCode, b)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.installPlugin(t, "tidy", "hooks: [stop]\n")
			write(t, r.h.Plugins("tidy", "run"), []byte("#!/bin/sh\nprintf 'chat=%s' \"$MUNSU_CHAT\" > \"$HOME/told\"\necho '{\"ok\": true}'\n"))
			write(t, r.h.Config(), config.Config{Defaults: config.Defaults{Host: "tmux"}, Projects: map[string]config.Project{"app": {Path: r.home}}})
			if code := r.run("plugin", "enable", "tidy"); code != 0 {
				t.Fatalf("enable: %s", r.err.String())
			}
			d := taskdir.Dir(doneRec(t, r.h, "pend.100"))
			l, err := layout.Load("solo", t.TempDir())
			noErr(t, err)
			write(t, d.TaskYAML(), task.Task{ID: "pend", UUID: "u-pend", Project: "app", Host: "tmux", Plugins: []string{"tidy"}})
			write(t, d.LayoutYAML(), l)
			write(t, d.StopReason(), []byte("stop\n"))
			write(t, d.PendingApply(), []byte("plugins: [tidy]\nevent: u-pend/stop/apply\n"))
			task.MarkDonePendingApplyIndex(task.Env{Home: r.h}, "pend.100")
			// The test process stands for the chat's agent.
			self, err := proc.Probe(os.Getpid())
			noErr(t, err)
			write(t, task.ChatIdent(r.h, id), self)
			t.Setenv(harness.ChatEnv, id)
			tc.run(t, r)
			if got, err := os.ReadFile(filepath.Join(r.home, "told")); string(got) != "chat="+tc.want {
				t.Errorf("the hook was told %q (%v), want chat=%s", got, err, tc.want)
			}
		})
	}
}

// TestServeAsService: the munsu serve a web service runs waits for its port instead of ending, logs
// to serve.log, is found by its beat once it answers, and tells nothing it starts of the service. A
// serve by hand, or one whose environment names the watcher's service, writes no beat.
func TestServeAsService(t *testing.T) {
	const label = "munsu.web.0123456789abcdef"
	for _, tc := range []struct{ name, svc string }{{"by hand", ""}, {"beside the watcher's label", "munsu.watch.0123456789abcdef"}, {"by the web service", label}} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			t.Setenv(beat.ServiceEnv, tc.svc)
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			noErr(t, err)
			defer ln.Close()
			args := []string{"--listen", ln.Addr().String()}
			if tc.svc != label {
				noErr(t, ln.Close())
				startServe(t, r, args...)
				if w, _ := beat.Serve(r.h, proc.Probe); w != beat.WatcherStopped || os.Getenv(beat.ServiceEnv) != "" {
					t.Errorf("web %s, with %q left in the environment", w, os.Getenv(beat.ServiceEnv))
				}
				return
			}
			ctx, cancel := context.WithCancel(t.Context())
			a := *r.a
			a.out, a.err, a.ctx, a.environ = io.Discard, &lockedBuf{}, ctx, os.Environ()
			done := make(chan int, 1)
			go func() { done <- a.run(append([]string{"serve"}, args...)) }()
			logged := func(want string) func() bool {
				return func() bool { b, _ := os.ReadFile(r.h.ServeLog()); return strings.Contains(string(b), want) }
			}
			testwait.Until(t, 10*time.Second, 10*time.Millisecond, logged("waits for it"), "it never waited for its port: %s", a.err)
			if w, _ := beat.Serve(r.h, proc.Probe); w != beat.WatcherStopped {
				t.Errorf("web %s while another program has its port", w)
			}
			noErr(t, ln.Close())
			testwait.Until(t, 10*time.Second, 10*time.Millisecond, func() bool { w, _ := beat.Serve(r.h, proc.Probe); return w == beat.WatcherReady }, "it never got ready")
			b, err := beat.ReadServe(r.h)
			if err != nil || b.Service != label || b.Ident.PID != os.Getpid() || b.Addr != args[1] || !logged("listening on")() || os.Getenv(beat.ServiceEnv) != "" {
				t.Errorf("beat %+v, %v; %q left in the environment", b, err, os.Getenv(beat.ServiceEnv))
			}
			cancel()
			if code := <-done; code != 0 {
				t.Errorf("exit %d", code)
			}
		})
	}
}

// TestServeListeners runs the real serve path. By default it listens on loopback over plain
// HTTP. With --lan it serves HTTPS only on one listener: plain HTTP to it gets no workbench, a
// pairing code printed as a QR code pairs a device once, munsu device revoke ends it, the
// certificate is reused across starts and made again for a new host, and no token or code
// reaches the logs or the home.
func TestServeListeners(t *testing.T) {
	const tok = "serve-token-000000000000000000000000"
	r := newRig(t, false)
	write(t, r.h.Secrets("api-token"), []byte(tok+"\n"))
	defer func(d time.Duration) { pairTTL = d }(pairTTL)
	pairTTL = time.Minute

	if def := r.a.serveCmd().Flags().Lookup("listen").DefValue; !netip.MustParseAddrPort(def).Addr().IsLoopback() {
		t.Errorf("--listen defaults to %s, not loopback", def)
	}
	// The desktop launcher holds a pipe open. Only a pipe qualifies, and EOF alone
	// must stop serve even when the launcher cannot send a signal.
	for _, pipe := range []bool{false, true} {
		a := *r.a
		a.out, a.err, a.environ = io.Discard, &lockedBuf{}, os.Environ()
		in, w, err := os.Pipe()
		noErr(t, err)
		defer in.Close()
		a.in = in
		if !pipe {
			dev, err := os.Open(os.DevNull)
			noErr(t, err)
			defer dev.Close()
			a.in = dev
		}
		noErr(t, w.Close())
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		a.ctx = ctx
		code := a.run([]string{"serve", "--listen", "127.0.0.1:0", "--parent-stdin"})
		if a.ctx.Err() != nil || pipe && code != 0 || !pipe && (code == 0 || !strings.Contains(a.err.(*lockedBuf).String(), "pipe")) {
			t.Errorf("parent pipe %t: exit %d: %v", pipe, code, a.err)
		}
		cancel()
	}
	out0, _, at, stop := startServe(t, r, "--listen", "127.0.0.1:0")
	if text := out0.String(); text != "Open the workbench: "+at+"/\n\n" {
		t.Errorf("default serve on %s printed %q", at, text)
	} else if res, err := http.Get(at + "/"); err != nil || res.StatusCode != 200 {
		t.Errorf("printed address: %v %v", res, err)
	}
	if u, err := url.Parse(at); err != nil || u.Scheme != "http" || !netip.MustParseAddrPort(u.Host).Addr().IsLoopback() {
		t.Errorf("default serve listens on %q, want http on loopback", at)
	}
	// A second serve on a taken port is told why and how to pick another; the free port above is
	// the nearest valid case.
	if code := r.run("serve", "--listen", strings.TrimPrefix(at, "http://")); code == 0 || !strings.Contains(r.err.String(), "may be running") || !strings.Contains(r.err.String(), "--listen") {
		t.Errorf("serve on a taken port: exit %d: %s", code, r.err.String())
	}
	stop()

	out, errs, at, stop := startServe(t, r, "--lan", "--listen", "127.0.0.1:0")
	base, _ := strings.CutPrefix(at, "https://")
	text := out.String()
	link := regexp.MustCompile(`https://127\.0\.0\.1:\d+/pair\?code=([A-Z2-7]{26})`).FindStringSubmatch(text)
	fp := regexp.MustCompile(`SHA-256 ([0-9A-F:]{95})`).FindStringSubmatch(text)
	if link == nil || fp == nil || !strings.Contains(text, "█") || !strings.HasPrefix(at, "https://127.0.0.1:") {
		t.Fatalf("serve --lan printed no QR code, link or fingerprint, or listens on %q:\n%s", at, text)
	}
	code := link[1]
	if !strings.Contains(text, "Open the workbench: "+at+"/\n") {
		t.Errorf("serve --lan printed no address for this machine:\n%s", text)
	}

	pem, err := os.ReadFile(r.h.TLS("cert.pem"))
	noErr(t, err)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pem)
	jar, err := cookiejar.New(nil)
	noErr(t, err)
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Jar: jar, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	do := func(method, path string, form url.Values, header map[string]string) (int, string) {
		t.Helper()
		var body io.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		}
		req, err := http.NewRequest(method, "https://"+base+path, body)
		noErr(t, err)
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Origin", "https://"+base)
		}
		for k, v := range header {
			req.Header.Set(k, v)
		}
		res, err := client.Do(req)
		noErr(t, err)
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}

	// Plain HTTP to the TLS port gets Go's 400 at most, never the workbench.
	if res, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + base + "/"); err == nil {
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 400 || strings.Contains(string(b), "munsu") {
			t.Errorf("plain HTTP to the TLS port: %d %s", res.StatusCode, b)
		}
	}
	htmx := map[string]string{"HX-Request": "true"}
	for _, c := range []struct {
		name, method, path string
		form               url.Values
		code               int
		want               string
	}{
		{"this machine with the stored cert", "GET", "/devices", nil, 200, "devices/pair"},
		{"confirm page", "GET", "/pair?code=" + code, nil, 200, `name="code"`},
		{"first pair", "POST", "/pair", url.Values{"code": {code}, "name": {"test phone"}}, 303, ""},
		{"paired device lists tasks", "GET", "/tasks", nil, 200, "No live tasks"},
		{"paired device mints no code", "POST", "/devices/pair", url.Values{}, 403, "this machine"},
		{"reused code", "POST", "/pair", url.Values{"code": {code}, "name": {"again"}}, 401, "not valid"},
	} {
		if got, body := do(c.method, c.path, c.form, htmx); got != c.code || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d, want %d and %q: %s", c.name, got, c.code, c.want, body)
		}
	}
	if got, _ := do("GET", "/v1/health", nil, map[string]string{"Authorization": "Bearer " + tok}); got != 200 {
		t.Errorf("/v1 from loopback over TLS: %d", got)
	}
	var token string
	for _, c := range jar.Cookies(&url.URL{Scheme: "https", Host: base}) {
		if c.Name == "munsu_device" {
			token = c.Value
		}
	}
	if token == "" {
		t.Fatal("no device cookie after pairing")
	}

	// munsu device list and revoke, while serve runs. This test is on serve's own machine, which
	// needs no cookie; through a proxy the device's cookie alone admits it.
	proxied := map[string]string{"HX-Request": "true", "X-Forwarded-For": "192.0.2.1"}
	if got, _ := do("GET", "/", nil, proxied); got != 200 {
		t.Errorf("paired device through a proxy: %d, want 200", got)
	}
	r.run("--json", "device", "list")
	var ds []device.Device
	noErr(t, json.Unmarshal(r.out.Bytes(), &ds))
	if len(ds) != 1 || ds[0].Name != "test phone" || strings.Contains(r.out.String(), token) {
		t.Fatalf("device list: %s", r.out.String())
	}
	for _, c := range []struct {
		id   string
		code int
		want string
	}{
		{"000000000000", 1, "munsu device list"},
		{ds[0].ID, 0, "revoked"},
	} {
		if got := r.run("device", "revoke", c.id); got != c.code || !strings.Contains(r.out.String()+r.err.String(), c.want) {
			t.Errorf("device revoke %s: exit %d, want %d and %q: %s%s", c.id, got, c.code, c.want, r.out.String(), r.err.String())
		}
	}
	if got, _ := do("GET", "/", nil, proxied); got != 403 {
		t.Errorf("revoked device through a proxy: %d, want 403", got)
	}
	stop()

	// No token or pairing code in the logs or anywhere in the home.
	logs := errs.String()
	for _, secret := range []string{token, code, tok} {
		if strings.Contains(logs, secret) {
			t.Errorf("serve's log holds a secret:\n%s", logs)
		}
	}
	noErr(t, filepath.WalkDir(r.h.Root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Base(p) == "api-token" {
			return err
		}
		b, err := os.ReadFile(p)
		if err == nil && (strings.Contains(string(b), token) || strings.Contains(string(b), code)) {
			t.Errorf("%s holds a device token or pairing code", p)
		}
		return err
	}))

	// The certificate is reused by the next start and made again for another advertised host.
	for _, c := range []struct {
		name string
		args []string
		same bool
	}{
		{"same host", []string{"--lan", "--listen", "127.0.0.1:0"}, true},
		{"another host", []string{"--lan", "--listen", "127.0.0.1:0", "--lan-host", "munsu.test"}, false},
	} {
		out, _, _, stop := startServe(t, r, c.args...)
		next := regexp.MustCompile(`SHA-256 ([0-9A-F:]{95})`).FindStringSubmatch(out.String())
		stop()
		if next == nil || (next[1] == fp[1]) != c.same {
			t.Errorf("%s: fingerprint %v, first %s, want same %v", c.name, next, fp[1], c.same)
		}
	}
}
