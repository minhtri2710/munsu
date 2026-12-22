package web

import (
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/device"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

const lanURL = "https://192.168.1.20:7373"

// lanRig is the workbench with LAN pairing on, driven with requests whose RemoteAddr says where
// they come from.
type lanRig struct {
	t       *testing.T
	h       http.Handler
	home    store.Home
	pairing *device.Pairing
	logs    *strings.Builder
}

func newLAN(t *testing.T) *lanRig {
	h := store.Home{Root: t.TempDir()}
	logs := &strings.Builder{}
	p := device.NewPairing(device.PairTTL)
	handler, err := New(Config{Home: h, Load: func() (task.Env, error) { return task.Env{}, errors.New("unused") },
		Auth: func(s string) bool { return s == token }, Log: log.New(logs, "", 0),
		LAN: &LAN{Devices: device.NewStore(h), Pairing: p, URL: lanURL}})
	noErr(t, err)
	return &lanRig{t: t, h: handler, home: h, pairing: p, logs: logs}
}

const (
	lanPeer  = "192.168.1.50:51000"
	loopPeer = "127.0.0.1:51000"
)

// lanReq is one request: from is its RemoteAddr; a POST is same-origin unless header says else.
type lanReq struct {
	method, path, from string
	header             map[string]string
	form               url.Values
	cookies            []*http.Cookie
}

func (l *lanRig) do(in lanReq) *httptest.ResponseRecorder {
	l.t.Helper()
	var body io.Reader
	if in.form != nil {
		body = strings.NewReader(in.form.Encode())
	}
	req := httptest.NewRequest(in.method, lanURL+in.path, body)
	req.RemoteAddr = in.from
	if in.form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if in.method == "POST" {
		req.Header.Set("Origin", lanURL)
	}
	for k, v := range in.header {
		req.Header.Set(k, v)
	}
	for _, c := range in.cookies {
		req.AddCookie(c)
	}
	w := httptest.NewRecorder()
	l.h.ServeHTTP(w, req)
	return w
}

func cookieNamed(w *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// pair runs a pairing link's confirm page and post from the LAN and returns the device cookie.
func (l *lanRig) pair(name string) *http.Cookie {
	l.t.Helper()
	code, _ := l.pairing.Mint()
	if w := l.do(lanReq{method: "GET", path: "/pair?code=" + code, from: lanPeer}); w.Code != 200 || !strings.Contains(w.Body.String(), code) {
		l.t.Fatalf("confirm page: %d %s", w.Code, w.Body)
	}
	w := l.do(lanReq{method: "POST", path: "/pair", from: lanPeer, form: url.Values{"code": {code}, "name": {name}}})
	c := cookieNamed(w, deviceCookie)
	if w.Code != 303 || w.Header().Get("Location") != "/" || c == nil {
		l.t.Fatalf("pair: %d %v", w.Code, w.Header())
	}
	return c
}

// TestLANAuth: with LAN pairing on, the API token admits only loopback requests, a paired
// device's cookie admits it from the LAN until it is revoked, and every refusal has its nearest
// valid case.
func TestLANAuth(t *testing.T) {
	l := newLAN(t)
	phone, tablet := l.pair("phone"), l.pair("tablet")
	if !phone.HttpOnly || !phone.Secure || phone.SameSite != http.SameSiteStrictMode || phone.MaxAge < 300*24*3600 || phone.Path != "/" {
		t.Errorf("device cookie %+v; want HttpOnly, Secure, SameSite=Strict, a long Max-Age", phone)
	}
	login := l.do(lanReq{method: "POST", path: "/login", from: loopPeer, form: url.Values{"token": {token}}})
	session := cookieNamed(login, sessionCookiePrefix+"0")
	if login.Code != 303 || session == nil {
		t.Fatalf("loopback sign-in: %d", login.Code)
	}
	bearer := map[string]string{"Authorization": "Bearer " + token}
	nav := map[string]string{"Sec-Fetch-Mode": "navigate"}
	htmx := map[string]string{"HX-Request": "true"}

	for _, c := range []struct {
		name string
		in   lanReq
		code int
		want string
	}{
		{"LAN page without a cookie goes to sign-in", lanReq{method: "GET", path: "/", from: lanPeer, header: nav}, 303, ""},
		{"LAN htmx without a cookie is 401", lanReq{method: "GET", path: "/", from: lanPeer, header: htmx}, 401, "sign in"},
		{"LAN sign-in page says to scan a pairing code", lanReq{method: "GET", path: "/login", from: lanPeer}, 200, "scan the pairing code"},
		{"loopback sign-in page takes the token", lanReq{method: "GET", path: "/login", from: loopPeer}, 200, `name="token"`},
		{"LAN device cookie lists tasks", lanReq{method: "GET", path: "/", from: lanPeer, cookies: []*http.Cookie{phone}}, 200, "No live tasks"},
		{"LAN API bearer is 401", lanReq{method: "GET", path: "/", from: lanPeer, header: bearer}, 401, "bearer"},
		{"loopback API bearer lists tasks", lanReq{method: "GET", path: "/", from: loopPeer, header: bearer}, 200, "No live tasks"},
		{"LAN sign-in with the API token is 401", lanReq{method: "POST", path: "/login", from: lanPeer, form: url.Values{"token": {token}}}, 401, "scan the pairing code"},
		{"loopback session used from the LAN is 401", lanReq{method: "GET", path: "/", from: lanPeer, header: htmx, cookies: []*http.Cookie{session}}, 401, ""},
		{"loopback session lists tasks", lanReq{method: "GET", path: "/", from: loopPeer, cookies: []*http.Cookie{session}}, 200, "No live tasks"},
		{"forged device cookie is 401", lanReq{method: "GET", path: "/", from: lanPeer, header: htmx, cookies: []*http.Cookie{{Name: deviceCookie, Value: "forged"}}}, 401, ""},
		{"devices page lists both", lanReq{method: "GET", path: "/devices", from: lanPeer, cookies: []*http.Cookie{phone}}, 200, ">tablet<"},
	} {
		w := l.do(c.in)
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("%s: %d, want %d and %q: %s", c.name, w.Code, c.code, c.want, w.Body)
		}
		if c.code == 303 && w.Header().Get("Location") != "/login" {
			t.Errorf("%s: Location %q", c.name, w.Header().Get("Location"))
		}
		if strings.HasPrefix(c.name, "LAN sign-in with") && cookieNamed(w, sessionCookiePrefix+"0") != nil {
			t.Errorf("%s set a session cookie", c.name)
		}
	}

	// The tablet revokes the phone from the devices page; the phone's next request is refused,
	// the tablet's still admitted.
	list := l.do(lanReq{method: "GET", path: "/devices", from: lanPeer, cookies: []*http.Cookie{tablet}}).Body.String()
	ids := regexp.MustCompile(`data-device="([0-9a-f]+)"`).FindAllStringSubmatch(list, -1)
	if len(ids) != 2 {
		t.Fatalf("devices page ids %v", ids)
	}
	phoneID := ids[0][1]
	if w := l.do(lanReq{method: "POST", path: "/devices/" + phoneID + "/revoke", from: lanPeer, cookies: []*http.Cookie{tablet}}); w.Code != 303 {
		t.Fatalf("revoke: %d %s", w.Code, w.Body)
	}
	for _, c := range []struct {
		name   string
		cookie *http.Cookie
		code   int
	}{{"revoked device", phone, 401}, {"other device", tablet, 200}} {
		if w := l.do(lanReq{method: "GET", path: "/", from: lanPeer, header: htmx, cookies: []*http.Cookie{c.cookie}}); w.Code != c.code {
			t.Errorf("%s: %d, want %d", c.name, w.Code, c.code)
		}
	}
	if w := l.do(lanReq{method: "POST", path: "/devices/" + phoneID + "/revoke", from: lanPeer, cookies: []*http.Cookie{tablet}}); w.Code != 404 {
		t.Errorf("revoke of a revoked id: %d, want 404", w.Code)
	}

	// Minting: only a loopback sign-in or bearer; a device or the LAN may not.
	for _, c := range []struct {
		name string
		in   lanReq
		code int
	}{
		{"device mints", lanReq{method: "POST", path: "/devices/pair", from: lanPeer, cookies: []*http.Cookie{tablet}}, 403},
		{"cross-origin revoke", lanReq{method: "POST", path: "/devices/" + phoneID + "/revoke", from: lanPeer, header: map[string]string{"Origin": "https://evil.example"}, cookies: []*http.Cookie{tablet}}, 403},
		{"cross-site mint", lanReq{method: "POST", path: "/devices/pair", from: loopPeer, header: map[string]string{"Sec-Fetch-Site": "cross-site"}, cookies: []*http.Cookie{session}}, 403},
		{"LAN bearer mints", lanReq{method: "POST", path: "/devices/pair", from: lanPeer, header: bearer}, 401},
		{"loopback session mints", lanReq{method: "POST", path: "/devices/pair", from: loopPeer, cookies: []*http.Cookie{session}}, 200},
	} {
		w := l.do(c.in)
		if w.Code != c.code {
			t.Errorf("%s: %d, want %d: %s", c.name, w.Code, c.code, w.Body)
		}
		if c.code == 200 {
			body := w.Body.String()
			code := regexp.MustCompile(lanURL + `/pair\?code=([A-Z2-7]+)`).FindStringSubmatch(body)
			if code == nil || !strings.Contains(body, "<svg") || !strings.Contains(body, "works once") {
				t.Fatalf("mint page lacks the link or the QR code: %s", body)
			}
			if err := l.pairing.Peek(code[1], "test"); err != nil {
				t.Errorf("minted code: %v", err)
			}
		}
	}
	for _, c := range []struct {
		name string
		in   lanReq
		want bool
	}{
		{"device", lanReq{method: "GET", path: "/devices", from: lanPeer, cookies: []*http.Cookie{tablet}}, false},
		{"loopback session", lanReq{method: "GET", path: "/devices", from: loopPeer, cookies: []*http.Cookie{session}}, true},
	} {
		if got := strings.Contains(l.do(c.in).Body.String(), `action="/devices/pair"`); got != c.want {
			t.Errorf("%s: pair button shown %v, want %v", c.name, got, c.want)
		}
	}

	// Secrets stay out of the log and the devices file.
	data, err := os.ReadFile(l.home.Devices())
	noErr(t, err)
	for _, secret := range []string{phone.Value, tablet.Value, session.Value, token} {
		if strings.Contains(l.logs.String(), secret) || strings.Contains(string(data), secret) {
			t.Errorf("a secret is in the log or devices.yaml:\n%s\n%s", l.logs, data)
		}
	}
}

// TestPairFlow: a pairing code works once, from the confirm page's post only; a GET leaves it
// unused; a wrong or used code fails; cross-origin posts are refused before they spend it.
func TestPairFlow(t *testing.T) {
	l := newLAN(t)
	code, _ := l.pairing.Mint()
	post := func(code string, header map[string]string) *httptest.ResponseRecorder {
		return l.do(lanReq{method: "POST", path: "/pair", from: lanPeer, header: header, form: url.Values{"code": {code}, "name": {"phone"}}})
	}
	for range 2 {
		if w := l.do(lanReq{method: "GET", path: "/pair?code=" + code, from: lanPeer, header: map[string]string{"User-Agent": "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0)"}}); w.Code != 200 || !strings.Contains(w.Body.String(), `value="iPhone"`) {
			t.Fatalf("confirm page: %d %s", w.Code, w.Body)
		}
	}
	for _, c := range []struct {
		name   string
		code   string
		header map[string]string
		want   int
	}{
		{"foreign Origin", code, map[string]string{"Origin": "https://evil.example"}, 403},
		{"cross-site fetch", code, map[string]string{"Sec-Fetch-Site": "cross-site"}, 403},
		{"wrong code", "AAAAAAAAAAAAAAAAAAAAAAAAAA", nil, 401},
		{"same-origin first use", code, map[string]string{"Sec-Fetch-Site": "same-origin"}, 303},
		{"reuse", code, nil, 401},
	} {
		w := post(c.code, c.header)
		if w.Code != c.want {
			t.Errorf("%s: %d, want %d: %s", c.name, w.Code, c.want, w.Body)
		}
		if (cookieNamed(w, deviceCookie) != nil) != (c.want == 303) {
			t.Errorf("%s: device cookie %v", c.name, cookieNamed(w, deviceCookie))
		}
		if c.want == 401 && strings.Contains(w.Body.String(), c.code) {
			t.Errorf("%s: the refusal echoes the code", c.name)
		}
	}
	// lanPeer has failed twice (wrong, reuse; a 403 never reaches the code). At four failures a
	// good code still shows its page; the fifth throttles even a good code.
	post("x", nil)
	post("y", nil)
	fresh, _ := l.pairing.Mint()
	if w := l.do(lanReq{method: "GET", path: "/pair?code=" + fresh, from: lanPeer}); w.Code != 200 {
		t.Errorf("one failure below the limit: %d, want 200", w.Code)
	}
	post("z", nil)
	if w := post(fresh, nil); w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Errorf("throttled source: %d, want 429 with Retry-After", w.Code)
	}
	if strings.Contains(l.logs.String(), code) || strings.Contains(l.logs.String(), fresh) {
		t.Error("the log holds a pairing code")
	}

	// With LAN pairing off there is no pairing route, and the API token works from any address
	// the host lets in, as before.
	h, err := New(Config{Home: store.Home{Root: t.TempDir()}, Load: func() (task.Env, error) { return task.Env{}, errors.New("unused") },
		Auth: func(s string) bool { return s == token }, Log: log.New(io.Discard, "", 0)})
	noErr(t, err)
	for _, c := range []struct {
		name, path string
		header     map[string]string
		code       int
	}{
		{"pair route without LAN", "/pair?code=x", nil, 303},
		{"bearer from any address without LAN", "/", map[string]string{"Authorization": "Bearer " + token}, 200},
	} {
		req := httptest.NewRequest("GET", c.path, nil)
		req.RemoteAddr = lanPeer
		for k, v := range c.header {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != c.code {
			t.Errorf("%s: %d, want %d", c.name, w.Code, c.code)
		}
	}
}
