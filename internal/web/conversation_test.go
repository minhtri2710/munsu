package web

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/device"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

// TestConversationAccess: who reads a conversation and who changes that, by principal, address
// and setting. No task exists here, so a reader that passes the policy gets 404.
func TestConversationAccess(t *testing.T) {
	l := newLAN(t)
	phone := []*http.Cookie{l.pair("phone")}
	session := []*http.Cookie{cookieNamed(l.do(lanReq{method: "POST", path: "/login", from: loopPeer, form: url.Values{"token": {token}}}), sessionCookiePrefix+"0")}
	bearer := map[string]string{"Authorization": "Bearer " + token}
	const page, access = "/tasks/t1/seats/soldier-1/conversation", "/ui/conversation/access"
	get := func(path, from string, c []*http.Cookie) lanReq {
		return lanReq{method: "GET", path: path, from: from, cookies: c}
	}
	set := func(from, v string, c []*http.Cookie) lanReq {
		return lanReq{method: "POST", path: access, from: from, cookies: c, form: url.Values{"paired_devices": {v}}}
	}
	file := l.home.ConversationAccess()
	for _, c := range []struct {
		name   string
		before func()
		in     lanReq
		code   int
		want   string
	}{
		{"loopback session reads", nil, get(page, loopPeer, session), 404, ""},
		{"loopback bearer reads", nil, lanReq{method: "GET", path: page, from: loopPeer, header: bearer}, 404, ""},
		{"device from the LAN is refused", nil, get(page, lanPeer, phone), 403, "paired devices"},
		{"device from loopback is still a device", nil, get(page, loopPeer, phone), 403, "paired devices"},
		{"device sees it may not change", nil, get(access, loopPeer, phone), 200, `{"paired_devices":false,"may_change":false}`},
		{"loopback sees it may", nil, get(access, loopPeer, session), 200, `{"paired_devices":false,"may_change":true}`},
		{"device turns it on", nil, set(loopPeer, "1", phone), 403, "loopback"},
		{"cross-origin turn on", nil, lanReq{method: "POST", path: access, from: loopPeer, cookies: session, header: map[string]string{"Origin": "https://evil.example"}, form: url.Values{"paired_devices": {"1"}}}, 403, ""},
		{"no value", nil, set(loopPeer, "yes", session), 400, "1 or 0"},
		{"loopback turns it on", nil, set(loopPeer, "1", session), 200, `"paired_devices":true`},
		{"device now reads", nil, get(page, lanPeer, phone), 404, ""},
		{"nobody signed in still does not", nil, lanReq{method: "GET", path: page, from: lanPeer, header: map[string]string{"HX-Request": "true"}}, 401, ""},
		{"a setting that does not read is off", func() { noErr(t, os.WriteFile(file, []byte("paired_devices: maybe\n"), 0o600)) }, get(page, lanPeer, phone), 403, "paired devices"},
		{"turned off", nil, set(loopPeer, "0", session), 200, `"paired_devices":false`},
		{"device refused again", nil, get(page, lanPeer, phone), 403, ""},
	} {
		if c.before != nil {
			c.before()
		}
		if w := l.do(c.in); w.Code != c.code || !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("%s: %d %s, want %d holding %q", c.name, w.Code, w.Body, c.code, c.want)
		}
	}
}

// TestConversationChannel: the workspace stream's conversation channel holds to the same policy
// as the page, and an open one ends when the setting goes off or the device is revoked.
func TestConversationChannel(t *testing.T) {
	home := store.Home{Root: t.TempDir()}
	devices := device.NewStore(home)
	_, h, err := newServer(Config{Home: home, Load: func() (task.Env, error) { return task.Env{}, errors.New("unused") },
		Auth: func(k string) bool { return k == token }, Log: log.New(io.Discard, "", 0), TermPoll: 10 * time.Millisecond,
		LAN: &LAN{Devices: devices, Pairing: device.NewPairing(device.PairTTL), URL: lanURL}})
	noErr(t, err)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	paired, secret, err := devices.Add("phone")
	noErr(t, err)
	phone := map[string]string{"Cookie": deviceCookie + "=" + secret, "Origin": srv.URL, "Sec-Fetch-Site": "same-origin"}
	allow := func(on bool) {
		t.Helper()
		noErr(t, store.WriteYAML(home.ConversationAccess(), conversationSetting{on}))
	}
	in, stop := window(t, client(t), srv.URL, phone)
	defer stop()
	conn := connOf(t, nextEvent(t, in, "conn"))
	rev := 0
	// open asks for one more conversation channel; no task exists, so one that opens ends.
	open := func(key string) {
		t.Helper()
		rev++
		b, _ := json.Marshal(map[string]any{"rev": rev, "channels": []channel{{Key: key, Kind: "conversation", Task: "t1", Seat: "soldier-1"}}})
		req, _ := http.NewRequest("POST", srv.URL+"/ui/events/"+conn, strings.NewReader(string(b)))
		for k, v := range phone {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		noErr(t, err)
		res.Body.Close()
	}
	open("off")
	nextEvent(t, in, `"key":"off"`, "refused", "paired devices")
	allow(true)
	open("on")
	nextEvent(t, in, `"key":"on"`, `"event":"end"`)
	noErr(t, devices.Revoke(paired.ID))
	nextEvent(t, in, "end", "signedOut")

	// The feed itself asks again, for the hub to ask at each write.
	s := &server{cfg: Config{Home: home, Log: log.New(io.Discard, "", 0)}}
	f, no := s.openConversation(t.Context(), who{device: "d"}, channel{Task: "t1", Seat: "soldier-1"})
	if no != nil || !f.allowed() {
		t.Fatalf("allowed device: %v", no)
	}
	allow(false)
	if f.allowed() {
		t.Error("the feed stays open with the setting off")
	}
}

// TestConversationChange: what a follower is sent after a page it was shown.
func TestConversationChange(t *testing.T) {
	item := func(id, text string) task.ConversationItem { return task.ConversationItem{ID: id, Text: text} }
	was := task.ConversationPage{Session: "s", Last: "a", Items: []task.ConversationItem{item("a.0", "x")}}
	with := func(f func(*task.ConversationPage)) task.ConversationPage {
		p := was
		f(&p)
		return p
	}
	for _, c := range []struct {
		name  string
		now   task.ConversationPage
		event string
		items int
	}{
		{"nothing new", was, "", 0},
		{"an entry added", with(func(p *task.ConversationPage) { p.Items = []task.ConversationItem{item("a.0", "x"), item("b.0", "y")} }), "items", 1},
		{"a tool finished", with(func(p *task.ConversationPage) { p.Items = []task.ConversationItem{item("a.0", "done")} }), "items", 1},
		{"a rewind", with(func(p *task.ConversationPage) { p.Items = []task.ConversationItem{item("b.0", "y")} }), "page", 1},
		{"a fork or restart", with(func(p *task.ConversationPage) { p.Session = "t" }), "page", 1},
		{"the file gone", with(func(p *task.ConversationPage) { p.Unavailable = &task.NoConversation{Why: "gone"} }), "page", 1},
	} {
		event, data := conversationChange(was, c.now, false)
		n := 0
		switch d := data.(type) {
		case conversationItems:
			n = len(d.Items)
		case task.ConversationPage:
			n = len(d.Items)
		}
		if event != c.event || n != c.items {
			t.Errorf("%s: %q %d, want %q %d", c.name, event, n, c.event, c.items)
		}
	}

	// A follower of a task that is not there is told once and returns.
	s := &server{cfg: Config{Home: store.Home{Root: t.TempDir()}}, poll: time.Millisecond}
	var got []string
	s.followConversation(context.Background(), "t1", "soldier-1", "", func(event string, _ any) bool {
		got = append(got, event)
		return true
	})
	if len(got) != 1 || got[0] != "end" {
		t.Errorf("events %q", got)
	}
}

// TestConversationFollow: the live follower sends a seat's session file as it grows, redacted by
// key as the page is.
func TestConversationFollow(t *testing.T) {
	r := newActionRig(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	noErr(t, os.WriteFile(r.h.Harnesses("fake.yaml"), []byte("name: fake\nversion_cmd: [sh, -c, \"echo fake 1.2.3\"]\ncommand: [fakeagent]\nsession_new: [--session-id, \"{session}\"]\nsession_store: claude\nisolate:\n  argv: [--isolated]\n"), 0o600))
	a, err := harness.Load("fake", r.h.Harnesses())
	noErr(t, err)
	noErr(t, (&harness.Verified{}).Record(r.h, harness.VerifiedRow{Harness: "fake", Version: "1.2.3", Provider: "direct", Args: a.ArgsKey("", "", nil), Date: "2026-12-18"}))
	browser := client(t)
	hx := map[string]string{"HX-Request": "true", "Origin": r.srv, "Sec-Fetch-Site": "same-origin"}
	do(t, browser, r.srv, call{"POST", "/login", hx, url.Values{"token": {token}}})
	if res, body := do(t, browser, r.srv, call{"POST", "/tasks", hx, url.Values{"id": {"talk"}, "project": {"app"}, "brief": {"b"}, "harness": {"fake"}}}); res.StatusCode != 201 {
		t.Fatalf("start: %d %s", res.StatusCode, body)
	}
	tk, err := task.Load(task.Env{Home: r.h}, "talk")
	noErr(t, err)
	seat, err := tk.SeatDir("soldier-1").Seat()
	noErr(t, err)
	path := filepath.Join(home, ".claude", "projects", "-x", seat.Session+".jsonl")
	noErr(t, os.MkdirAll(filepath.Dir(path), 0o700))
	call := func(id, parent, key string) string {
		return `{"version":"2.1.354","type":"assistant","uuid":"` + id + `","parentUuid":"` + parent + `","message":{"content":[{"type":"tool_use","id":"` + id + `","name":"Set","input":{"` + key + `":["alpha bravo"]}}]}}` + "\n"
	}
	noErr(t, os.WriteFile(path, []byte(call("a1", "", "password")), 0o600))

	s := &server{cfg: Config{Home: r.h, Log: log.New(io.Discard, "", 0)}, poll: time.Millisecond}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var events []string
	s.followConversation(ctx, "talk", "soldier-1", "", func(event string, data any) bool {
		b, _ := json.Marshal(data)
		events = append(events, event)
		if strings.Contains(string(b), "bravo") || !strings.Contains(string(b), "[redacted]") {
			t.Errorf("%s: %s", event, b)
		}
		if event == "page" {
			noErr(t, os.WriteFile(path, []byte(call("a1", "", "password")+call("a2", "a1", "api_token")), 0o600))
		}
		return event != "items"
	})
	if !slices.Equal(events, []string{"page", "items"}) {
		t.Errorf("events %q", events)
	}
}
