package web

import (
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/device"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/task"
)

// TestForkAction: the seat page of a harness that forks offers munsu fork, the handler's own
// refusals and task's stale generation show, and a fork starts the new task with its brief. The
// same page then lists the source's turns and rewinds to one.
func TestForkAction(t *testing.T) {
	lan := &LAN{Pairing: device.NewPairing(device.PairTTL), URL: lanURL}
	r := newRig(t, Config{LAN: lan})
	home := t.TempDir()
	t.Setenv("HOME", home)
	noErr(t, os.WriteFile(r.h.Harnesses("fake.yaml"), []byte("name: fake\nversion_cmd: [sh, -c, \"echo fake 1.2.3\"]\ncommand: [fakeagent]\nsession_new: [--session-id, \"{session}\"]\nsession_resume: [--resume, \"{session}\"]\nsession_store: claude\nsession_fork: [--fork, \"{source}\", \"{session}\"]\nsession_rewind: [cut, \"{source}\", \"{point}\", \"{session}\"]\nisolate:\n  argv: [--isolated]\n"), 0o600))
	a, err := harness.Load("fake", r.h.Harnesses())
	noErr(t, err)
	noErr(t, (&harness.Verified{}).Record(r.h, harness.VerifiedRow{Harness: "fake", Version: "1.2.3", Provider: "clone", Args: a.ArgsKey("", "", nil), Date: "2026-12-18"}))
	cfg, err := os.ReadFile(r.h.Config())
	noErr(t, err)
	noErr(t, os.WriteFile(r.h.Config(), append(cfg, "defaults:\n  worktree: clone\n"...), 0o600))
	browser := client(t)
	hx := map[string]string{"HX-Request": "true", "Origin": r.srv, "Sec-Fetch-Site": "same-origin"}
	if res, _ := do(t, browser, r.srv, call{"POST", "/login", hx, url.Values{"token": {token}}}); res.StatusCode != 303 {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}
	res, body := do(t, browser, r.srv, call{"POST", "/tasks", hx, url.Values{"id": {"fix.login"}, "project": {"app"}, "brief": {"fix it"}, "harness": {"fake"}}})
	if res.StatusCode != 201 {
		t.Fatalf("start: %d %s", res.StatusCode, body)
	}
	e := task.Env{Home: r.h}
	src, err := task.Load(e, "fix.login")
	noErr(t, err)
	sd := src.SeatDir("soldier-1")
	s, err := sd.Seat()
	noErr(t, err)
	conv := filepath.Join(home, ".claude", "projects", "-x", s.Session+".jsonl")
	noErr(t, os.MkdirAll(filepath.Dir(conv), 0o700))
	// Two finished turns, the first's prompt markup, and the cut command that copies up to a point.
	noErr(t, os.WriteFile(conv, []byte(`{"type":"user","uuid":"aaaaaaa1","message":{"content":"<img src=x>first"}}
{"type":"assistant","uuid":"bbbbbbb1","parentUuid":"aaaaaaa1","message":{"content":[],"stop_reason":"end_turn"}}
{"type":"user","uuid":"aaaaaaa2","parentUuid":"bbbbbbb1","message":{"content":"second"}}
{"type":"assistant","uuid":"bbbbbbb2","parentUuid":"aaaaaaa2","message":{"content":[],"stop_reason":"end_turn"}}
`), 0o600))
	bin := t.TempDir()
	noErr(t, os.WriteFile(filepath.Join(bin, "fakeagent"), []byte("#!/bin/sh\n[ \"$1\" = --isolated ] && shift\nsed \"/\\\"uuid\\\":\\\"$3\\\"/q\" '"+filepath.Dir(conv)+"'/\"$2\".jsonl > '"+filepath.Dir(conv)+"'/\"$4\".jsonl\n"), 0o700))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	noErr(t, os.MkdirAll(filepath.Dir(sd.Busy()), 0o700))
	noErr(t, os.WriteFile(sd.Busy(), []byte("gen="+strconv.Itoa(s.Gen)+" state=idle\n"), 0o600))
	noErr(t, os.WriteFile(filepath.Join(s.Tree.Path, "loose.txt"), []byte("x\n"), 0o600))

	// fork posts the form with each field of over in place of the valid one.
	fork := func(over ...string) call {
		f := url.Values{"uuid": {src.UUID}, "gen": {"1"}, "new": {"fix.two"}, "brief": {"<script>try</script>"}, "confirm": {"1"}}
		for i := 0; i < len(over); i += 2 {
			f.Set(over[i], over[i+1])
		}
		return call{"POST", "/tasks/fix.login/seats/soldier-1/fork", hx, f}
	}
	turns := func(gen string) call {
		return call{"GET", "/tasks/fix.login/seats/soldier-1/rewind?" + url.Values{"uuid": {src.UUID}, "gen": {gen}}.Encode(), hx, nil}
	}
	rewind := func(over ...string) call {
		f := url.Values{"uuid": {src.UUID}, "gen": {"1"}, "point": {"bbbbbbb1"}, "confirm": {"1"}}
		for i := 0; i < len(over); i += 2 {
			f.Set(over[i], over[i+1])
		}
		return call{"POST", "/tasks/fix.login/seats/soldier-1/rewind", hx, f}
	}
	_, phone, err := lan.Devices.Add("phone")
	noErr(t, err)
	// asDevice is in as a paired device sends it, from loopback: still a device.
	asDevice := func(in call) call {
		h := map[string]string{"Cookie": deviceCookie + "=" + phone}
		for k, v := range in.header {
			h[k] = v
		}
		in.header = h
		return in
	}
	device := client(t)
	for _, c := range []struct {
		name   string
		before func()
		in     call
		code   int
		want   []string
		absent []string
	}{
		{"seat page offers the fork", nil, call{"GET", "/tasks/fix.login/seats/soldier-1", nil, nil}, 200,
			[]string{"data-capability=\"fork\" data-state=\"supported\"", "action=\"/tasks/fix.login/seats/soldier-1/fork\"", "name=\"brief\"", "name=\"new\"", "Uncommitted files are not carried"}, []string{"data-no-fork", "data-forked", "name=\"id\""}},
		{"fork unconfirmed", nil, fork("confirm", ""), 400, []string{"starts another agent"}, nil},
		{"fork with no id", nil, fork("new", " "), 400, []string{"needs the new task&#39;s id"}, nil},
		{"fork with an id no task has", nil, fork("new", "Bad Id"), 400, []string{"is not valid"}, nil},
		{"fork with the watcher down", r.down, fork(), 409, []string{"watcher is stopped"}, nil},
		{"fork from a page of another generation", func() { r.up(t) }, fork("gen", "2"), 409, []string{"generation 1 now, not 2"}, nil},
		{"fork from the page", nil, fork(), 201,
			[]string{"Forked fix.two", "href=\"/tasks/fix.two\"", "warning: 1 uncommitted file"}, []string{"<script>"}},
		{"the same fork again", nil, fork(), 409, []string{"task fix.two exists"}, []string{"<script>"}},
		{"the forked seat's page says where it came from", nil, call{"GET", "/tasks/fix.two/seats/soldier-1", nil, nil}, 200,
			[]string{"data-forked=\"pending\"", "href=\"/tasks/fix.login/seats/soldier-1?uuid=", "forked from fix.login/soldier-1"}, []string{"<script>try"}},
		{"seat page offers the rewind and reads no turn", nil, call{"GET", "/tasks/fix.login/seats/soldier-1", nil, nil}, 200,
			[]string{"data-capability=\"rewind\" data-state=\"supported\"", "hx-get=\"/tasks/fix.login/seats/soldier-1/rewind?gen=1&amp;uuid="}, []string{"data-no-rewind", "data-rewound", "data-turn"}},
		{"turns of another generation", nil, turns("2"), 409, []string{"generation 1 now, not 2"}, []string{"data-turn"}},
		{"turns of no generation", nil, turns(""), 400, []string{"names no run and generation"}, []string{"data-turn"}},
		{"the turns", nil, turns("1"), 200,
			[]string{"data-turn=\"bbbbbbb1\"", "data-turn=\"bbbbbbb2\"", "value=\"bbbbbbb1\"", "&lt;img src=x&gt;first", "1 uncommitted file", "which stays."}, []string{"<img", "value=\"bbbbbbb2\""}},
		{"a device's turns have no prompts", nil, asDevice(turns("1")), 200,
			[]string{"data-turn=\"bbbbbbb1\"", "data-hidden-prompts"}, []string{"first", "second"}},
		{"rewind unconfirmed", nil, rewind("confirm", ""), 400, []string{"later turns leave the conversation"}, nil},
		{"rewind to no turn", nil, rewind("point", ""), 400, []string{"needs the turn to go back to"}, nil},
		{"rewind to where it is", nil, rewind("point", "bbbbbbb2"), 409, []string{"ends at bbbbbbb2 already"}, nil},
		{"rewind from a page of another generation", nil, rewind("gen", "2"), 409, []string{"generation 1 now, not 2"}, nil},
		{"rewind with the watcher down", r.down, rewind(), 409, []string{"watcher is stopped"}, nil},
		{"rewind from the page", func() { r.up(t) }, rewind(), 200,
			[]string{"fix.login/soldier-1 rewound", "1 uncommitted file", "&lt;img src=x&gt;first"}, []string{"<img"}},
		{"the rewound seat's page", nil, call{"GET", "/tasks/fix.login/seats/soldier-1", nil, nil}, 200,
			[]string{"data-rewound=\"copied\"", "bbbbbbb1", s.Session}, []string{"<img"}},
	} {
		if c.before != nil {
			c.before()
		}
		cl := browser
		if c.in.header["Cookie"] != "" {
			cl = device
		}
		res, body := do(t, cl, r.srv, c.in)
		if res.StatusCode != c.code {
			t.Errorf("%s: status %d, want %d: %s", c.name, res.StatusCode, c.code, body)
			continue
		}
		if bad := unsafeIDs(body); len(bad) > 0 {
			t.Errorf("%s: ids or targets htmx cannot look up: %v", c.name, bad)
		}
		for _, w := range c.want {
			if !strings.Contains(strings.ToLower(body), strings.ToLower(w)) {
				t.Errorf("%s: body lacks %q: %s", c.name, w, body)
			}
		}
		for _, w := range c.absent {
			if strings.Contains(strings.ToLower(body), strings.ToLower(w)) {
				t.Errorf("%s: body has %q", c.name, w)
			}
		}
	}
	got, err := task.Load(e, "fix.two")
	noErr(t, err)
	brief, err := os.ReadFile(got.Dir().Brief())
	noErr(t, err)
	if !strings.HasSuffix(string(brief), "<script>try</script>\n") {
		t.Errorf("brief %q", brief)
	}
}
