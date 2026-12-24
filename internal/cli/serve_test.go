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
	"github.com/minhtri2710/munsu/internal/device"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/web"
)

// TestServeHandler: serve sends /v1/ to the API and the rest to the workbench, and both check the
// token creds holds now, so a reload refuses the old token at sign-in and admits the new one.
func TestServeHandler(t *testing.T) {
	const old, next = "old-token-000000000000000000000000", "new-token-000000000000000000000000"
	r := newRig(t, false)
	creds := api.NewCreds(api.Keys{Token: old})
	h, err := serveHandler(r.h, creds, nil, device.NewPairing(device.PairTTL), func() (task.Env, error) { return task.Env{}, errors.New("unused") }, log.New(io.Discard, "", 0))
	noErr(t, err)
	get := func(path, auth string) (int, string, string) {
		req := httptest.NewRequest("GET", path, nil)
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code, w.Header().Get("Content-Type"), w.Body.String()
	}
	var session *http.Cookie
	signIn := func(token string) int {
		req := httptest.NewRequest("POST", "/login", strings.NewReader(url.Values{"token": {token}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if cs := w.Result().Cookies(); len(cs) > 0 {
			session = cs[0]
		}
		return w.Code
	}
	withSession := func() int {
		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Set("HX-Request", "true")
		req.AddCookie(session)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	for _, c := range []struct {
		path, auth string
		code       int
		ctype      string
		want       string
	}{
		{"/v1/health", "", 401, "application/json", "bearer"},
		{"/v1/health", old, 200, "application/json", `"status":"ok"`},
		{"/v1/no-route", old, 404, "application/json", "route not found"},
		{"/", "", 303, "", ""},
		{"/", old, 200, "text/html", "No live tasks"},
		{"/login", "", 200, "text/html", `name="token"`},
		{"/tasks/no.such/events", old, 404, "application/json", "task not found"},
	} {
		code, ctype, body := get(c.path, c.auth)
		if code != c.code || !strings.HasPrefix(ctype, c.ctype) || !strings.Contains(body, c.want) {
			t.Errorf("GET %s: %d %s %q; want %d %s and %q", c.path, code, ctype, body, c.code, c.ctype, c.want)
		}
	}
	if got := signIn(old); got != 303 || withSession() != 200 {
		t.Errorf("sign-in with the current token: %d, want 303 and a session that admits", got)
	}
	// The one-click link: a live code opens a session once, a used or unknown code opens none, and
	// a reload ends the session it opened.
	codes := device.NewPairing(device.PairTTL)
	h, err = serveHandler(r.h, creds, nil, codes, func() (task.Env, error) { return task.Env{}, errors.New("unused") }, log.New(io.Discard, "", 0))
	noErr(t, err)
	open := func(code string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/open?code="+code, nil))
		if cs := w.Result().Cookies(); len(cs) > 0 {
			session = cs[0]
		}
		return w
	}
	code, _ := codes.Mint()
	if w := open("wrong"); w.Code != 401 || len(w.Result().Cookies()) > 0 {
		t.Errorf("open with a wrong code: %d %v", w.Code, w.Result().Cookies())
	}
	if w := open(code); w.Code != 200 || !strings.Contains(w.Body.String(), `content="0;url=/"`) || withSession() != 200 {
		t.Errorf("open with a live code: %d, want a refresh to / and a session that admits", w.Code)
	}
	if w := open(code); w.Code != 401 || len(w.Result().Cookies()) > 0 {
		t.Errorf("open with a used code: %d %v", w.Code, w.Result().Cookies())
	}
	// A reload ends the sessions the old token opened, and one the new token opens admits.
	creds.Store(api.Keys{Token: next})
	if got := withSession(); got != 401 {
		t.Errorf("old token's session after reload: %d, want 401", got)
	}
	if a, b := signIn(old), signIn(next); a != 401 || b != 303 || withSession() != 200 {
		t.Errorf("after reload: old token %d, new token %d; want 401 and 303, and the new session admits", a, b)
	}
}

// TestServeLANHandler: with --lan, /v1/ answers only loopback, whatever the token.
func TestServeLANHandler(t *testing.T) {
	const tok = "lan-token-0000000000000000000000000"
	r := newRig(t, false)
	lan := &web.LAN{Devices: device.NewStore(r.h), Pairing: device.NewPairing(device.PairTTL), URL: "https://192.168.1.20:7373"}
	h, err := serveHandler(r.h, api.NewCreds(api.Keys{Token: tok}), lan, device.NewPairing(device.PairTTL), func() (task.Env, error) { return task.Env{}, errors.New("unused") }, log.New(io.Discard, "", 0))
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
	out0, errs0, at, stop := startServe(t, r, "--listen", "127.0.0.1:0")
	if m := regexp.MustCompile(`(http://127\.0\.0\.1:\d+)/open\?code=([A-Z2-7]{26})`).FindStringSubmatch(out0.String()); m == nil || m[1] != at ||
		strings.Contains(errs0.String(), m[2]) {
		t.Errorf("default serve printed no open link for %s, or logged its code: %s", at, out0)
	} else if res, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Get(m[0]); err != nil || res.StatusCode != 200 || len(res.Cookies()) == 0 {
		t.Errorf("printed open link: %v %v", res, err)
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
	if !regexp.MustCompile(`https://127\.0\.0\.1:\d+/open\?code=[A-Z2-7]{26}`).MatchString(text) {
		t.Errorf("serve --lan printed no local open link:\n%s", text)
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
	if res, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + base + "/login"); err == nil {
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
		{"HTTPS sign-in page with the stored cert", "GET", "/login", nil, 200, "munsu"},
		{"confirm page", "GET", "/pair?code=" + code, nil, 200, `name="code"`},
		{"first pair", "POST", "/pair", url.Values{"code": {code}, "name": {"test phone"}}, 303, ""},
		{"paired device lists tasks", "GET", "/", nil, 200, "No live tasks"},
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

	// munsu device list and revoke, while serve runs.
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
	if got, _ := do("GET", "/", nil, htmx); got != 401 {
		t.Errorf("revoked device: %d, want 401", got)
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
