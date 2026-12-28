package web

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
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

// lanRig is a workbench, with LAN pairing on unless pairing is nil, driven with requests whose RemoteAddr says where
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
	p := device.NewPairing(device.PairTTL)
	l := newLone(t, h, &LAN{Devices: device.NewStore(h), Pairing: p, URL: lanURL})
	l.pairing = p
	return l
}

func newLone(t *testing.T, h store.Home, lan *LAN) *lanRig {
	logs := &strings.Builder{}
	journal := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "[]") })
	handler, err := New(Config{Home: h, Load: func() (task.Env, error) { return task.Env{}, errors.New("unused") },
		Log: log.New(logs, "", 0), LAN: lan, Events: journal, Activity: journal})
	noErr(t, err)
	return &lanRig{t: t, h: handler, home: h, logs: logs}
}

const (
	lanPeer  = "192.168.1.50:51000"
	loopPeer = "127.0.0.1:51000"
)

// loopHost is the address of the rig's listener on loopback.
const loopHost = "127.0.0.1:7373"

// lanReq is one request: from is its RemoteAddr. Its Host is the listener's at that address and a
// POST is same-origin, unless header says else.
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
	host := strings.TrimPrefix(lanURL, "https://")
	if device.Loopback(in.from) {
		host = loopHost
	}
	req := httptest.NewRequest(in.method, "https://"+host+in.path, body)
	req.RemoteAddr = in.from
	req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.IPv4zero, Port: 7373}))
	if in.form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if in.method == "POST" {
		req.Header.Set("Origin", "https://"+host)
	}
	for k, v := range in.header {
		if k == "Host" {
			req.Host = v
			continue
		}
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

// TestLANDevices: a paired device's cookie admits it from the LAN until it is revoked, only this
// machine mints a pairing code, and every refusal has its nearest valid case. TestAdmission has
// who is let in at all.
func TestLANDevices(t *testing.T) {
	l := newLAN(t)
	phone, tablet := l.pair("phone"), l.pair("tablet")
	if !phone.HttpOnly || !phone.Secure || phone.SameSite != http.SameSiteStrictMode || phone.MaxAge < 300*24*3600 || phone.Path != "/" {
		t.Errorf("device cookie %+v; want HttpOnly, Secure, SameSite=Strict, a long Max-Age", phone)
	}
	htmx := map[string]string{"HX-Request": "true"}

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

	// Minting: only this machine; a device, wherever it connects from, or the LAN may not.
	const noRun = "00000000-0000-4000-8000-000000000000"
	for _, c := range []struct {
		name string
		in   lanReq
		code int
	}{
		{"device mints", lanReq{method: "POST", path: "/devices/pair", from: lanPeer, cookies: []*http.Cookie{tablet}}, 403},
		{"device mints from loopback", lanReq{method: "POST", path: "/devices/pair", from: loopPeer, cookies: []*http.Cookie{tablet}}, 403},
		{"cross-origin revoke", lanReq{method: "POST", path: "/devices/" + phoneID + "/revoke", from: lanPeer, header: map[string]string{"Origin": "https://evil.example"}, cookies: []*http.Cookie{tablet}}, 403},
		{"cross-site mint", lanReq{method: "POST", path: "/devices/pair", from: loopPeer, header: map[string]string{"Sec-Fetch-Site": "cross-site"}}, 403},
		{"cross-origin merge", lanReq{method: "POST", path: "/workflows/merge/" + noRun, from: lanPeer, header: map[string]string{"Origin": "https://evil.example"}, cookies: []*http.Cookie{tablet}}, 403},
		{"LAN merges", lanReq{method: "POST", path: "/workflows/merge/" + noRun, from: lanPeer}, 401},
		{"device merges as it approves, with the commits named", lanReq{method: "POST", path: "/workflows/merge/" + noRun, from: lanPeer, header: map[string]string{"Accept": "application/json"}, cookies: []*http.Cookie{tablet}}, 400},
		{"LAN mints", lanReq{method: "POST", path: "/devices/pair", from: lanPeer}, 401},
		{"this machine mints", lanReq{method: "POST", path: "/devices/pair", from: loopPeer}, 200},
		{"this machine has no sign-in to end", lanReq{method: "POST", path: "/logout", from: loopPeer}, 404},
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
		{"this machine", lanReq{method: "GET", path: "/devices", from: loopPeer}, true},
	} {
		if got := strings.Contains(l.do(c.in).Body.String(), `action="/devices/pair"`); got != c.want {
			t.Errorf("%s: pair button shown %v, want %v", c.name, got, c.want)
		}
	}

	// Its own sign-out unpairs the tablet, and only then is its page's cookie refused.
	if w := l.do(lanReq{method: "POST", path: "/logout", from: lanPeer, cookies: []*http.Cookie{tablet}}); w.Code != 303 || w.Header().Get("Location") != "/" || cookieNamed(w, deviceCookie) == nil {
		t.Errorf("sign-out: %d %v", w.Code, w.Header())
	}
	if w := l.do(lanReq{method: "GET", path: "/", from: lanPeer, header: htmx, cookies: []*http.Cookie{tablet}}); w.Code != 401 {
		t.Errorf("signed-out device: %d, want 401", w.Code)
	}

	// Secrets stay out of the log and the devices file.
	data, err := os.ReadFile(l.home.Devices())
	noErr(t, err)
	for _, secret := range []string{phone.Value, tablet.Value} {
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

}
