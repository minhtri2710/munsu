package web

import (
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/device"
	"github.com/minhtri2710/munsu/internal/store"
)

// TestAdmission is who the workbench lets in, each refusal beside its nearest valid case. This
// machine is a loopback peer that names the listener, 127.0.0.1:7373, by a loopback address;
// "lone" rows run without LAN pairing, the others with it.
func TestAdmission(t *testing.T) {
	lan := newLAN(t)
	lone := newLone(t, store.Home{Root: t.TempDir()}, nil)
	paired := []*http.Cookie{lan.pair("phone")}
	type h = map[string]string
	fetch := func(site string) h {
		return h{"Sec-Fetch-Site": site, "Sec-Fetch-Mode": "cors", "Sec-Fetch-Dest": "empty"}
	}
	open := func(site, dest string) h {
		return h{"Sec-Fetch-Site": site, "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": dest}
	}
	with := func(from string, header h, cookies ...*http.Cookie) lanReq {
		return lanReq{method: "GET", path: "/ui/tree", from: from, header: header, cookies: cookies}
	}
	at := func(method, path string, header h) lanReq {
		return lanReq{method: method, path: path, from: loopPeer, header: header}
	}
	host := func(name string) lanReq { return with(loopPeer, h{"Host": name}) }
	const evil = "https://evil.example"
	for _, c := range []struct {
		name string
		rig  *lanRig
		in   lanReq
		code int
	}{
		{"lone: LAN peer", lone, with(lanPeer, h{"Host": loopHost}), 403},
		{"lone: loopback peer", lone, with(loopPeer, nil), 200},
		{"lone: IPv6 loopback peer", lone, with("[::1]:51000", nil), 200},
		{"lone: device cookie", lone, with(lanPeer, nil, paired...), 403},
		{"LAN peer that says it is local", lan, with(lanPeer, h{"Host": loopHost}), 401},
		{"LAN peer with a loopback X-Forwarded-For", lan, with(lanPeer, h{"X-Forwarded-For": "127.0.0.1"}), 401},
		{"loopback peer", lan, with(loopPeer, nil), 200},

		{"Host: none", lone, host(""), 403},
		{"Host: no port", lone, host("127.0.0.1"), 403},
		{"Host: localhost, no port", lone, host("localhost"), 403},
		{"Host: another port", lone, host("127.0.0.1:7374"), 403},
		{"Host: localhost, another port", lone, host("localhost:7374"), 403},
		{"Host: 127.0.0.1", lone, host("127.0.0.1:7373"), 200},
		{"Host: elsewhere in 127.0.0.0/8", lone, host("127.8.9.10:7373"), 200},
		{"Host: [::1]", lone, host("[::1]:7373"), 200},
		{"Host: localhost", lone, host("localhost:7373"), 200},
		{"Host: LocalHost", lone, host("LocalHost:7373"), 200},
		{"Host: localhost with a dot", lone, host("localhost.:7373"), 403},
		{"Host: under localhost", lone, host("x.localhost:7373"), 403},
		{"Host: begins as localhost", lone, host("localhost.evil.example:7373"), 403},
		{"Host: 0.0.0.0", lone, host("0.0.0.0:7373"), 403},
		{"Host: [::]", lone, host("[::]:7373"), 403},
		{"Host: short form", lone, host("127.1:7373"), 403},
		{"Host: one number", lone, host("2130706433:7373"), 403},
		{"Host: hex", lone, host("0x7f.1:7373"), 403},
		{"Host: IPv4 in IPv6", lone, host("[::ffff:127.0.0.1]:7373"), 403},
		{"Host: IPv6 with a zone", lone, host("[::1%lo0]:7373"), 403},
		{"Host: IPv4 in brackets", lone, host("[127.0.0.1]:7373"), 403},
		{"Host: a name that resolves to loopback", lone, host("lvh.me:7373"), 403},
		{"Host: a name that begins as the address", lone, host("127.0.0.1.nip.io:7373"), 403},
		{"Host: userinfo", lone, host("user@127.0.0.1:7373"), 403},
		{"Host: a path", lone, host("127.0.0.1:7373/x"), 403},
		{"Host: the machine's LAN address", lan, host("192.168.1.20:7373"), 403},
		{"static file, foreign Host", lan, at("GET", assetURL("ui/shell.js"), h{"Host": "lvh.me:7373"}), 403},
		{"static file", lan, at("GET", assetURL("ui/shell.js"), nil), 200},
		{"sw.js, foreign Host", lan, at("GET", "/sw.js", h{"Host": "lvh.me:7373"}), 403},
		{"sw.js", lan, at("GET", "/sw.js", nil), 200},
		{"pairing page, foreign Host", lan, at("GET", "/pair?code=x", h{"Host": "lvh.me:7373"}), 403},

		{"forwarded: Forwarded", lone, with(loopPeer, h{"Forwarded": "for=192.0.2.1"}), 403},
		{"forwarded: X-Forwarded-For", lone, with(loopPeer, h{"X-Forwarded-For": "127.0.0.1"}), 403},
		{"forwarded: X-Forwarded-Host", lone, with(loopPeer, h{"X-Forwarded-Host": loopHost}), 403},
		{"forwarded: X-Real-IP", lone, with(loopPeer, h{"X-Real-IP": "127.0.0.1"}), 403},
		{"forwarded: Via", lone, with(loopPeer, h{"Via": "1.1 proxy"}), 403},
		{"forwarded: empty", lone, with(loopPeer, h{"X-Forwarded-For": ""}), 403},

		{"same-origin fetch", lone, with(loopPeer, fetch("same-origin")), 200},
		{"cross-site fetch, as from localhost to 127.0.0.1", lone, with(loopPeer, fetch("cross-site")), 403},
		{"same-site fetch, as from another local port", lone, with(loopPeer, fetch("same-site")), 403},
		{"no Fetch Metadata", lone, with(loopPeer, nil), 200},
		{"no Fetch Metadata, foreign Origin", lone, with(loopPeer, h{"Origin": evil}), 403},
		{"no Fetch Metadata, Origin of another port", lone, with(loopPeer, h{"Origin": "http://127.0.0.1:7374"}), 403},
		{"no Fetch Metadata, opaque Origin", lone, with(loopPeer, h{"Origin": "null"}), 403},
		{"no Fetch Metadata, its own Origin", lone, with(loopPeer, h{"Origin": "https://" + loopHost}), 200},
		{"typed address", lone, at("GET", "/", open("none", "document")), 200},
		{"link on another site", lone, at("GET", "/", open("cross-site", "document")), 200},
		{"link on another local port", lone, at("GET", "/", open("same-site", "document")), 200},
		{"iframe on another site", lone, at("GET", "/", open("cross-site", "iframe")), 403},
		{"iframe on another local port", lone, at("GET", "/", open("same-site", "iframe")), 403},
		{"script tag on another site", lone, at("GET", assetURL("ui/shell.js"), h{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "no-cors", "Sec-Fetch-Dest": "script"}), 403},
		{"HEAD from another site", lone, at("HEAD", "/", fetch("cross-site")), 403},
		{"link to the event stream", lone, at("GET", "/ui/events", open("cross-site", "document")), 403},
		{"typed address of the event stream", lone, at("GET", "/ui/events", open("none", "document")), 403},
		{"the workspace's event stream", lone, at("HEAD", "/ui/events", fetch("same-origin")), 200},
		{"cross-origin post", lone, at("POST", "/ui/conversation/access", h{"Origin": evil, "Sec-Fetch-Site": "cross-site"}), 403},
		{"form post from another local port", lone, at("POST", "/ui/conversation/access", h{"Origin": "http://127.0.0.1:7374", "Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}), 403},
		{"same-origin post that lacks its value", lone, at("POST", "/ui/conversation/access", h{"Sec-Fetch-Site": "same-origin"}), 400},
		{"same-origin form post under no-referrer", lone, at("POST", "/ui/conversation/access", h{"Origin": "null", "Sec-Fetch-Site": "same-origin"}), 400},

		{"unpaired device", lan, with(lanPeer, nil), 401},
		{"unpaired device opens a page", lan, lanReq{method: "GET", path: "/tasks/x", from: lanPeer, header: open("none", "document")}, 401},
		{"forged device cookie", lan, with(lanPeer, nil, &http.Cookie{Name: deviceCookie, Value: "forged"}), 401},
		{"paired device", lan, with(lanPeer, nil, paired...), 200},
		{"paired device through a proxy here", lan, with(loopPeer, h{"Host": "munsu.example", "X-Forwarded-For": "192.0.2.1"}, paired...), 200},
		{"unpaired device through a proxy here", lan, with(loopPeer, h{"Host": "munsu.example", "X-Forwarded-For": "192.0.2.1"}), 403},
		{"paired device, cross-site fetch", lan, with(lanPeer, fetch("same-site"), paired...), 403},
		{"this machine with a stale device cookie", lan, with(loopPeer, nil, &http.Cookie{Name: deviceCookie, Value: "stale"}), 200},
	} {
		w := c.rig.do(c.in)
		if w.Code != c.code {
			t.Errorf("%s: %d, want %d: %s", c.name, w.Code, c.code, w.Body)
		}
		if c.name == "unpaired device opens a page" && !strings.Contains(w.Body.String(), "scan the pairing code") {
			t.Errorf("%s: %s", c.name, w.Body)
		}
	}

	// A page drops what it holds once another principal answers: this machine and a device differ.
	here, there := lan.do(with(loopPeer, nil)).Header().Get(principalHeader), lan.do(with(loopPeer, nil, paired...)).Header().Get(principalHeader)
	if here == "" || there == "" || here == there || strings.Contains(there, paired[0].Value) {
		t.Errorf("markers: this machine %q, a device %q", here, there)
	}
	// A restart of serve on the same home keeps both; another home's serve on the same port has its own.
	again := newLone(t, lan.home, &LAN{Devices: device.NewStore(lan.home), Pairing: lan.pairing, URL: lanURL})
	for _, c := range []struct {
		name string
		rig  *lanRig
		in   lanReq
		mark string
		same bool
	}{
		{"this machine after a restart", again, with(loopPeer, nil), here, true},
		{"a device after a restart", again, with(loopPeer, nil, paired...), there, true},
		{"this machine on another home", lone, with(loopPeer, nil), here, false},
	} {
		if got := c.rig.do(c.in).Header().Get(principalHeader); got == "" || (got == c.mark) != c.same {
			t.Errorf("marker of %s: %q, before %q", c.name, got, c.mark)
		}
	}
}

// TestRoutes asks every route New mounts, as web.go names them: each sits behind the admission,
// answers no other origin with a CORS header, and gives another site's link a page or nothing.
func TestRoutes(t *testing.T) {
	src, err := os.ReadFile("web.go")
	noErr(t, err)
	l := newLAN(t)
	found := regexp.MustCompile(`(page|data|HandleFunc|Handle)\("(?:(GET|POST) )?(/[^"]*)"`).FindAllStringSubmatch(string(src), -1)
	if len(found) < 60 {
		t.Fatalf("web.go names only %d routes", len(found))
	}
	foreign := map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "cors",
		"Access-Control-Request-Method": "POST", "Access-Control-Request-Private-Network": "true"}
	link := map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}
	for _, m := range found {
		method, path := m[2], strings.ReplaceAll(m[3], "{$}", "")
		if method == "" {
			method = "GET"
		}
		public := strings.HasPrefix(path, "/static/") || path == "/sw.js" || path == "/pair"
		if strings.HasPrefix(path, "/static/") {
			path = assetURL("ui/shell.js")
		}
		path = regexp.MustCompile(`\{\w+\}`).ReplaceAllString(path, "x")
		ask := func(method, from string, header map[string]string) int {
			t.Helper()
			w := l.do(lanReq{method: method, path: path, from: from, header: header, form: url.Values{}})
			for k := range w.Header() {
				if strings.HasPrefix(k, "Access-Control-") {
					t.Errorf("%s %s: answers %s", method, path, k)
				}
			}
			if h := w.Header(); h.Get("Cross-Origin-Resource-Policy") != "same-origin" || h.Get("Cross-Origin-Opener-Policy") != "same-origin" ||
				h.Get("X-Frame-Options") != "DENY" || h.Get("Content-Security-Policy") != csp {
				t.Errorf("%s %s: headers %v", method, path, h)
			}
			return w.Code
		}
		// HEAD runs the handler of a GET and ends where a stream would go on.
		own := strings.Replace(method, "GET", "HEAD", 1)
		if got := ask(own, loopPeer, nil); path != "/pair" && (got == 401 || got == 403) {
			t.Errorf("%s %s from this machine: %d", method, path, got)
		}
		if got := ask(own, loopPeer, map[string]string{"Host": "lvh.me:7373"}); got != 403 {
			t.Errorf("%s %s with a foreign Host: %d, want 403", method, path, got)
		}
		if got := ask(own, lanPeer, nil); !public && got != 401 {
			t.Errorf("%s %s from an unpaired device: %d, want 401", method, path, got)
		}
		for _, method := range []string{method, "OPTIONS"} {
			if got := ask(method, loopPeer, foreign); got != 403 {
				t.Errorf("%s %s from another site: %d, want 403", method, path, got)
			}
		}
		if method == "GET" && !public {
			w := l.do(lanReq{method: "GET", path: path, from: loopPeer, header: link})
			if shell := strings.Contains(w.Body.String(), `<div id="app">`); shell == (m[1] == "data") || !shell && w.Code != 403 {
				t.Errorf("%s from another site's link: %d, the workspace %v", path, w.Code, shell)
			}
		}
	}
}
