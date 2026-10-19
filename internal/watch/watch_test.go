package watch

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

// fakeHost writes the ident exec-seat would write, and records rings, notifies and kills.
type fakeHost struct {
	f        *fixture
	state    map[string]pane.State
	screen   map[string][]string
	spawned  []string
	killed   []string
	rings    []string
	notifies []string
	start    time.Time
}

func (h *fakeHost) Spawn(tag, cwd string, argv []string) error {
	h.spawned = append(h.spawned, tag)
	h.state[tag] = pane.Alive
	id, seat, _ := strings.Cut(tag, "/")
	return store.WriteYAML(h.f.e.Home.Path("tasks", id, "seats", seat, "ident"), pane.Ident{PID: os.Getpid(), Start: h.start, Program: "fakeagent"})
}
func (h *fakeHost) PanePID(string) (int, error)               { return os.Getpid(), nil }
func (h *fakeHost) Alive(tag string, _ pane.Ident) pane.State { return h.state[tag] }
func (h *fakeHost) Read(tag string, _ int) ([]string, error)  { return h.screen[tag], nil }
func (h *fakeHost) Ring(tag string) error                     { h.rings = append(h.rings, tag); return nil }
func (h *fakeHost) Notify(tag, _ string) error                { h.notifies = append(h.notifies, tag); return nil }
func (h *fakeHost) Attach(string) error                       { return nil }
func (h *fakeHost) Adopt() (string, error)                    { return "lead:%1", nil }
func (h *fakeHost) Kill(tag string, _ pane.Ident) error {
	h.killed = append(h.killed, tag)
	h.state[tag] = pane.Dead
	return nil
}

const fakeHarness = `name: fake
version_cmd: [echo, "1.0"]
command: [fakeagent]
session_new: [--session, "{session}"]
session_resume: [--resume, "{session}"]
isolate: {argv: [--isolate]}
prompt_arg: ["{prompt}"]
ready: [READY]
composer: {border: "---", empty: [EMPTY], pending: [PENDING]}
attention:
  trust_gate: ["TRUST?"]
  session_not_found: [NOSESSION]
`

const duo = `name: duo
roles:
  soldier:  {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}
  reviewer: {harness: fake, count: 2, access: read, prompt: reviewer.md}
`

const stand = `name: stand
standing: true
roles:
  captain: {harness: fake, count: 1, access: none, prompt: soldier.md, can_start: true, can_manage: [restart, review]}
`

// fakeScript answers each hook with <hook>.out, or ok, and appends every stdin to <hook>.all.
const fakeScript = `#!/bin/sh
d=$(dirname "$0")
cat >> "$d/$2.all"
echo >> "$d/$2.all"
cat "$d/$2.out" 2>/dev/null || echo '{"ok":true}'
`

type fixture struct {
	t       *testing.T
	e       task.Env
	host    *fakeHost
	primary string
	clock   time.Time
	logs    []string
	w       *watcher
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newFixture(t *testing.T) *fixture {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gc := filepath.Join(dir, "gitconfig")
	os.WriteFile(gc, []byte("[user]\n\tname = Human\n\temail = h@x\n"), 0o600)
	t.Setenv("HOME", dir)
	t.Setenv("GIT_CONFIG_GLOBAL", gc)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	primary := filepath.Join(dir, "repo")
	git(t, dir, "init", "-q", "-b", "main", primary)
	os.WriteFile(filepath.Join(primary, "a.txt"), []byte("a\n"), 0o644)
	git(t, primary, "add", "a.txt")
	git(t, primary, "commit", "-q", "-m", "init")
	h := store.Home{Root: filepath.Join(dir, ".munsu")}
	for f, body := range map[string]string{"harnesses/fake.yaml": fakeHarness, "layouts/duo.yaml": duo, "layouts/stand.yaml": stand,
		"verified.yaml": "rows:\n- {harness: fake, version: \"1.0\", provider: git-worktree, level: \"off\"}\n- {harness: fake, version: \"1.0\", provider: clone, level: \"off\"}\n"} {
		os.MkdirAll(filepath.Dir(h.Path(f)), 0o700)
		os.WriteFile(h.Path(f), []byte(body), 0o600)
	}
	c := &store.Config{Defaults: store.Defaults{Host: "fake", Layout: "duo"},
		Projects: map[string]store.Project{"p": {Path: primary, Fence: "off", FenceRoles: map[string]string{"reviewer": "off", "captain": "off"}}}}
	f := &fixture{t: t, primary: primary, clock: time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)}
	f.host = &fakeHost{f: f, state: map[string]pane.State{}, screen: map[string][]string{}}
	f.e = task.Env{Home: h, Config: c, Plugins: plugin.Open(h, c), Host: func(name string) (pane.Host, error) {
		if name != "fake" {
			return nil, os.ErrNotExist
		}
		return f.host, nil
	}}
	now, sleep = func() time.Time { return f.clock }, func(time.Duration) {}
	t.Cleanup(func() { now, sleep, probe, detach = time.Now, time.Sleep, pane.Probe, startDetached })
	f.w = newWatcher(f.e)
	f.w.log = func(s string) { f.logs = append(f.logs, s) }
	return f
}

func (f *fixture) start(id, layout string) *task.Task {
	f.t.Helper()
	tk, err := task.Start(f.e, task.StartOpts{ID: id, Brief: "do it", Project: "p", Layout: layout})
	if err != nil {
		f.t.Fatal(err)
	}
	return tk
}

func (f *fixture) seatEnv(id, seat string) task.Env {
	e := f.e
	e.Task, e.Seat = id, seat
	return e
}

func (f *fixture) path(elem ...string) string {
	return f.e.Home.Path(append([]string{"tasks"}, elem...)...)
}

func (f *fixture) read(elem ...string) string {
	data, _ := os.ReadFile(f.path(elem...))
	return string(data)
}

func (f *fixture) seat(id, s string) *task.Seat {
	st := &task.Seat{}
	if err := store.ReadYAML(f.path(id, "seats", s, "seat.yaml"), 1<<20, st); err != nil {
		f.t.Fatal(err)
	}
	return st
}

// handIn commits in the writer's tree and runs munsu done there.
func (f *fixture) handIn(id string) string {
	f.t.Helper()
	tree := f.seat(id, "soldier-1").Tree.Path
	os.WriteFile(filepath.Join(tree, "b.txt"), []byte(f.clock.String()), 0o644)
	git(f.t, tree, "add", "b.txt")
	git(f.t, tree, "commit", "-q", "-m", "b")
	if err := task.Done(f.seatEnv(id, "soldier-1"), "", []byte("summary")); err != nil {
		f.t.Fatal(err)
	}
	return git(f.t, tree, "rev-parse", "HEAD")
}

func (f *fixture) vote(id, seat, v string) {
	f.t.Helper()
	if err := task.Done(f.seatEnv(id, seat), v, []byte("reasons of "+seat)); err != nil {
		f.t.Fatal(err)
	}
}

// inbox lists the names in a seat's inbox.
func (f *fixture) inbox(id, seat string) []string {
	ents, _ := os.ReadDir(f.path(id, "seats", seat, "inbox"))
	var n []string
	for _, d := range ents {
		n = append(n, d.Name())
	}
	return n
}

func (f *fixture) plugin(name, hooks string, outs map[string]string) string {
	f.t.Helper()
	dir := f.e.Home.Path("plugins", name)
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "plugin.yaml"), []byte("name: "+name+"\nexec: run\nplatforms: [darwin, linux]\nhooks: ["+hooks+"]\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "run"), []byte(fakeScript), 0o700)
	for hook, out := range outs {
		os.WriteFile(filepath.Join(dir, hook+".out"), []byte(out), 0o600)
	}
	if err := f.e.Plugins.Enable(name, ""); err != nil {
		f.t.Fatal(err)
	}
	return dir
}

// handins lists each consumed hand-in's result for a seat.
func (f *fixture) handins(id, s string) []string {
	ents, _ := os.ReadDir(f.path(id, "seats", s, "handin"))
	var rs []string
	for _, d := range ents {
		var h handin
		store.ReadYAML(f.path(id, "seats", s, "handin", d.Name()), 1<<20, &h)
		rs = append(rs, h.Result)
	}
	return rs
}

func TestTally(t *testing.T) {
	for _, tc := range []struct {
		n, p, f, a int
		want       Outcome
	}{
		{1, 1, 0, 0, Pass}, {1, 0, 1, 0, Fail}, {1, 0, 0, 1, Stalled}, {1, 0, 0, 0, Open},
		{2, 1, 0, 0, Open}, {2, 2, 0, 0, Pass}, {2, 0, 1, 0, Fail}, {2, 1, 0, 1, Stalled},
		{3, 2, 0, 0, Pass}, {3, 1, 1, 0, Open}, {3, 0, 2, 0, Fail}, {3, 1, 1, 1, Stalled},
		{4, 2, 0, 2, Stalled}, {4, 3, 0, 0, Pass}, {4, 0, 2, 0, Fail}, {4, 2, 1, 1, Stalled},
		{5, 3, 0, 0, Pass}, {5, 2, 2, 1, Stalled}, {5, 0, 3, 0, Fail}, {5, 2, 2, 0, Open},
	} {
		if got := Tally(tc.n, tc.p, tc.f, tc.p+tc.f+tc.a == tc.n); got != tc.want {
			t.Errorf("N=%d P=%d F=%d absent=%d: %q, want %q", tc.n, tc.p, tc.f, tc.a, got, tc.want)
		}
	}
	// Every mix for N=1..5 against the rule as written in §3.
	for n := 1; n <= 5; n++ {
		for p := 0; p <= n; p++ {
			for fl := 0; p+fl <= n; fl++ {
				for a := 0; p+fl+a <= n; a++ {
					want := Open
					switch {
					case float64(p) > float64(n)/2:
						want = Pass
					case fl >= n-n/2:
						want = Fail
					case p+fl+a == n:
						want = Stalled
					}
					if got := Tally(n, p, fl, p+fl+a == n); got != want {
						t.Errorf("N=%d P=%d F=%d absent=%d: %q, want %q", n, p, fl, a, got, want)
					}
				}
			}
		}
	}
}

// TestRoundLifecycle: a hand-in opens round 1 on its sha, a FAIL ends it at once, the lead
// and the hand-in seat get decide with every reason, readers are killed, a late verdict is
// ignored, and the ended round never respawns.
func TestRoundLifecycle(t *testing.T) {
	f := newFixture(t)
	f.start("t1", "")
	sha := f.handIn("t1")
	f.w.files()
	if r := f.read("t1", "round"); r != "1 "+sha+" open\n" {
		t.Fatalf("round %q", r)
	}
	if rs := f.handins("t1", "soldier-1"); !slices.Equal(rs, []string{"ok"}) {
		t.Fatalf("hand-in results %v", rs)
	}
	if err := task.Done(f.seatEnv("t1", "soldier-1"), "", []byte("again")); err != nil {
		t.Fatal(err)
	}
	f.vote("t1", "reviewer-1.r1", "FAIL")
	f.w.files()
	r := f.read("t1", "round")
	if !strings.HasSuffix(r, "1 "+sha+" FAIL\n") || strings.Count(r, "FAIL") != 1 {
		t.Fatalf("round %q", r)
	}
	if rs := f.handins("t1", "soldier-1"); !slices.Contains(rs, "duplicate") {
		t.Fatalf("hand-in results %v", rs)
	}
	if !slices.Contains(f.host.killed, "t1/reviewer-1.r1") || !slices.Contains(f.host.killed, "t1/reviewer-2.r1") {
		t.Fatalf("killed %v", f.host.killed)
	}
	for _, s := range []string{"lead", "soldier-1"} {
		if !slices.Contains(f.inbox("t1", s), "decide_t1_1") {
			t.Fatalf("%s inbox %v", s, f.inbox("t1", s))
		}
	}
	if n := f.read("t1", "seats", "lead", "inbox", "decide_t1_1"); !strings.Contains(n, "reasons of reviewer-1.r1") || !strings.Contains(n, "seat-authored data") {
		t.Fatalf("decide %q", n)
	}
	f.vote("t1", "reviewer-2.r1", "PASS")
	spawned := len(f.host.spawned)
	f.w.files()
	f.w.panes()
	if rs := f.handins("t1", "reviewer-2.r1"); !slices.Equal(rs, []string{"late"}) {
		t.Fatalf("late verdict %v", rs)
	}
	if _, err := task.Start(f.e, task.StartOpts{ID: "t1"}); err != nil || len(f.host.spawned) != spawned {
		t.Fatalf("resume %v respawned %v", err, f.host.spawned[spawned:])
	}
	if r := f.read("t1", "round"); strings.Count(r, "\n") != 2 {
		t.Fatalf("round %q", r)
	}
}

// TestHandinRefusals: one blocking and one nearest valid row per hand-in check.
func TestHandinRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(f *fixture) string // writes the hand-in, returns the seat
		result string
	}{
		{"sha is not the tip", func(f *fixture) string {
			f.handIn("t1")
			store.WriteYAML(f.path("t1", "seats", "soldier-1", "rw", "done"), task.Handin{Sha: strings.Repeat("a", 40), Body: "x"})
			return "soldier-1"
		}, "refused: hand-in aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa is not the tip of munsu/t1-soldier-1"},
		{"sha is the tip", func(f *fixture) string { f.handIn("t1"); return "soldier-1" }, "ok"},
		{"body over the cap", func(f *fixture) string {
			sha := f.handIn("t1")
			store.WriteYAML(f.path("t1", "seats", "soldier-1", "rw", "done"), task.Handin{Sha: sha, Body: strings.Repeat("x", maxBody+1)})
			return "soldier-1"
		}, "refused: the body is over the 256 KiB cap"},
		{"body at the cap", func(f *fixture) string {
			sha := f.handIn("t1")
			store.WriteYAML(f.path("t1", "seats", "soldier-1", "rw", "done"), task.Handin{Sha: sha, Body: strings.Repeat("x", maxBody)})
			return "soldier-1"
		}, "ok"},
		{"done is a symlink", func(f *fixture) string {
			f.handIn("t1")
			p := f.path("t1", "seats", "soldier-1", "rw", "done")
			os.Rename(p, p+".real")
			os.Symlink(p+".real", p)
			return "soldier-1"
		}, "refused: "},
		{"unknown field", func(f *fixture) string {
			f.handIn("t1")
			os.WriteFile(f.path("t1", "seats", "soldier-1", "rw", "done"), []byte("body: x\nbogus: 1\n"), 0o600)
			return "soldier-1"
		}, "refused: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.start("t1", "")
			s := tc.setup(f)
			f.w.files()
			rs := f.handins("t1", s)
			if len(rs) != 1 || !strings.HasPrefix(rs[0], tc.result) {
				t.Fatalf("results %v, want %q", rs, tc.result)
			}
			_, err := os.Stat(f.path("t1", "round"))
			if (tc.result == "ok") != (err == nil) {
				t.Fatalf("round file %v", err)
			}
			if refused := slices.ContainsFunc(f.inbox("t1", s), func(n string) bool { return strings.HasPrefix(n, "refused_t1_soldier-1_") }); refused == (tc.result == "ok") {
				t.Fatalf("seat inbox %v", f.inbox("t1", s))
			}
		})
	}
}

// TestDoneHooks: a refusal stops the round and is recorded; a retry backs off from 30s,
// doubling to 10m, is not recorded, tells the lead after an hour, and is re-asked with the
// same event id, also by a new watcher after a restart.
func TestDoneHooks(t *testing.T) {
	t.Run("refuse", func(t *testing.T) {
		f := newFixture(t)
		f.plugin("forge", "done", map[string]string{"done": `{"refuse":"no PR repo"}`})
		f.start("t1", "")
		f.handIn("t1")
		f.w.files()
		if rs := f.handins("t1", "soldier-1"); len(rs) != 1 || !strings.Contains(rs[0], "plugin forge refused hand-in") || !strings.Contains(rs[0], "no PR repo") {
			t.Fatalf("results %v", rs)
		}
		if _, err := os.Stat(f.path("t1", "round")); err == nil {
			t.Fatal("a refused hand-in opened a round")
		}
		if len(f.inbox("t1", "lead")) != 1 || len(f.inbox("t1", "soldier-1")) != 1 {
			t.Fatalf("lead %v seat %v", f.inbox("t1", "lead"), f.inbox("t1", "soldier-1"))
		}
	})
	t.Run("retry", func(t *testing.T) {
		f := newFixture(t)
		dir := f.plugin("forge", "done", map[string]string{"done": `{"retry":true}`})
		f.start("t1", "")
		f.handIn("t1")
		var delays []time.Duration
		for range 11 {
			f.w.files()
			for _, b := range f.w.backs {
				delays = append(delays, b.delay)
				f.clock = b.next
			}
		}
		want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute, 10 * time.Minute, 10 * time.Minute, 10 * time.Minute, 10 * time.Minute}
		if !slices.Equal(delays, want) {
			t.Fatalf("delays %v", delays)
		}
		if rs := f.handins("t1", "soldier-1"); !slices.Equal(rs, []string{""}) {
			t.Fatalf("a retry was recorded: %v", rs)
		}
		if n := f.inbox("t1", "lead"); len(n) != 1 || !strings.HasPrefix(n[0], "retrying_t1_soldier-1_") {
			t.Fatalf("lead inbox %v", n)
		}
		all, _ := os.ReadFile(filepath.Join(dir, "done.all"))
		events := map[string]bool{}
		for _, l := range strings.Split(string(all), "\n") {
			if i := strings.Index(l, `"event":"`); i >= 0 {
				events[l[i+9:i+9+strings.Index(l[i+9:], `"`)]] = true
			}
		}
		if len(events) != 1 || strings.Count(string(all), `"event":`) != 11 {
			t.Fatalf("events %v calls %d", events, strings.Count(string(all), `"event":`))
		}
		os.Remove(filepath.Join(dir, "done.out"))
		f.w = newWatcher(f.e)
		f.w.files()
		all2, _ := os.ReadFile(filepath.Join(dir, "done.all"))
		var event string
		for event = range events {
		}
		if rs := f.handins("t1", "soldier-1"); !slices.Equal(rs, []string{"ok"}) || !strings.Contains(string(all2[len(all):]), event) {
			t.Fatalf("redelivery: results %v", rs)
		}
	})
}

// TestRecoverStopApply: a stop apply with no terminal result is re-delivered after a
// restart, and recovery never replays tick.
func TestRecoverStopApply(t *testing.T) {
	f := newFixture(t)
	dir := f.plugin("forge", "stop, tick", map[string]string{"stop": `{"refuse":"remote down"}`})
	f.start("t1", "")
	if err := task.Stop(f.e, "t1", task.StopOpts{Discard: true}); err == nil {
		t.Fatal("apply should fail")
	}
	os.Remove(filepath.Join(dir, "stop.out"))
	f.w.recover()
	if recs, _ := filepath.Glob(f.path(".done", "t1.*", "pending-apply.yaml")); len(recs) != 0 {
		t.Fatalf("pending apply left %v", recs)
	}
	if _, err := os.Stat(filepath.Join(dir, "tick.all")); err == nil {
		t.Fatal("recovery ran tick")
	}
}

func (f *fixture) child() {
	f.start("boss", "stand")
	f.start("kid", "")
	var tk task.Task
	store.ReadYAML(f.path("kid", "task.yaml"), 1<<20, &tk)
	tk.Lead, tk.Parent = "", "boss/captain-1"
	store.WriteYAML(f.path("kid", "task.yaml"), &tk)
}

const validReq = "kind: manage\nverb: restart\ntarget: kid/soldier-1\n"

// TestRequestRefusals: one blocking and one nearest valid row per request check (§4). A
// refusal restarts nothing and answers refused; a valid request is managed.
func TestRequestRefusals(t *testing.T) {
	name := "0b0c3f5e-1d2a-4c3b-8e4f-5a6b7c8d9e0f.yaml"
	for _, tc := range []struct {
		row, file, body, why string
		link                 bool
	}{
		{"non-UUID name", "restart.yaml", validReq, "the file name is not <uuid>.yaml", false},
		{"UUID name", name, validReq, "", false},
		{"symlink", name, validReq, "", true},
		{"over 64 KiB", name, validReq + "#" + strings.Repeat("x", 64<<10-len(validReq)) + "\n", "over 65536 bytes", false},
		{"at 64 KiB", name, validReq + "#" + strings.Repeat("x", 64<<10-len(validReq)-2) + "\n", "", false},
		{"unknown field", name, validReq + "bogus: 1\n", "field bogus not found", false},
		{"missing grant", name, "kind: manage\nverb: stop\ntarget: kid\n", "role captain may not manage stop", false},
		{"granted verb", name, "kind: manage\nverb: review\ntarget: kid\n", "", false},
		{"not a descendant", name, "kind: manage\nverb: restart\ntarget: other/soldier-1\n", "task other does not descend from boss/captain-1", false},
		{"closed flags", name, "kind: manage\nverb: review\ntarget: kid\nseat: soldier-1\n", "flags are closed", false},
	} {
		t.Run(tc.row, func(t *testing.T) {
			f := newFixture(t)
			f.child()
			f.start("other", "")
			dir := f.path("boss", "seats", "captain-1", "rw", "req")
			p := filepath.Join(dir, tc.file)
			if tc.link {
				os.WriteFile(filepath.Join(dir, "..", "real"), []byte(tc.body), 0o600)
				os.Symlink(filepath.Join(dir, "..", "real"), p)
				tc.why = "too many levels of symbolic links"
			} else {
				os.WriteFile(p, []byte(tc.body), 0o600)
			}
			spawned := len(f.host.spawned)
			f.w.files()
			var c consumed
			if err := store.ReadYAML(f.path("boss", "seats", "captain-1", "req", tc.file), 1<<20, &c); err != nil {
				t.Fatal(err)
			}
			kind := "managed"
			if tc.why != "" {
				kind = "refused"
				if !strings.HasPrefix(c.Result, "refused") || !strings.Contains(c.Result, tc.why) || len(f.host.spawned) != spawned {
					t.Fatalf("result %q spawned %v", c.Result, f.host.spawned[spawned:])
				}
			} else if c.Result != "managed" || len(f.host.spawned) == spawned {
				t.Fatalf("result %q spawned %v", c.Result, f.host.spawned[spawned:])
			}
			if n := f.inbox("boss", "captain-1"); len(n) != 1 || !strings.HasPrefix(n[0], kind+"_boss_captain-1_") {
				t.Fatalf("requester inbox %v", n)
			}
			if _, err := os.Lstat(p); err == nil {
				t.Fatal("request not consumed")
			}
			f.w.files()
			if len(f.logs) > 1 {
				t.Fatalf("refusal logged %d times: %v", len(f.logs), f.logs)
			}
		})
	}
}

// TestRequestInterrupted: a consumed request with no result gets refused ("interrupted").
func TestRequestInterrupted(t *testing.T) {
	f := newFixture(t)
	f.child()
	name := "0b0c3f5e-1d2a-4c3b-8e4f-5a6b7c8d9e0f.yaml"
	os.MkdirAll(f.path("boss", "seats", "captain-1", "req"), 0o700)
	os.WriteFile(f.path("boss", "seats", "captain-1", "req", name), []byte(validReq), 0o600)
	os.WriteFile(f.path("boss", "seats", "captain-1", "req", "done.yaml"), []byte("result: managed\n"), 0o600)
	f.w.recover()
	var c consumed
	store.ReadYAML(f.path("boss", "seats", "captain-1", "req", name), 1<<20, &c)
	if c.Result != "refused interrupted" || c.Request != validReq {
		t.Fatalf("consumed %+v", c)
	}
	if n := f.inbox("boss", "captain-1"); len(n) != 1 {
		t.Fatalf("inbox %v", n)
	}
}

// TestRoute: the watcher links a message once its route checks; a forged sender, a reader
// route or a non-regular file is refused and logged once, and the loop goes on.
func TestRoute(t *testing.T) {
	f := newFixture(t)
	f.start("t1", "")
	if _, err := task.Send(f.e, "t1/soldier-1", []byte("hello"), false); err != nil {
		t.Fatal(err)
	}
	out := f.path("t1", "seats", "soldier-1", "rw", "outbox")
	os.WriteFile(filepath.Join(out, "forged"), []byte("from: lead\nto: t1/soldier-1\n\nx"), 0o600)
	os.WriteFile(filepath.Join(out, "reader"), []byte("from: t1/soldier-1\nto: t1/reviewer-1.r1\n\nx"), 0o600)
	os.WriteFile(filepath.Join(out, "up"), []byte("from: t1/soldier-1\nto: t1/lead\n\nq"), 0o600)
	syscall.Mkfifo(filepath.Join(out, "fifo"), 0o600)
	os.WriteFile(filepath.Join(out, ".tmp-1"), nil, 0o600)
	f.w.files()
	f.w.files()
	if n := f.inbox("t1", "soldier-1"); len(n) != 1 || !strings.Contains(f.read("t1", "seats", "soldier-1", "inbox", n[0]), "hello") {
		t.Fatalf("soldier inbox %v", n)
	}
	if n := f.inbox("t1", "lead"); !slices.Equal(n, []string{"up"}) {
		t.Fatalf("lead inbox %v", n)
	}
	ents, _ := os.ReadDir(out)
	if len(ents) != 1 || ents[0].Name() != ".tmp-1" || len(f.logs) != 3 {
		t.Fatalf("outbox %v logs %v", ents, f.logs)
	}
	for i, want := range []string{"does not name the outbox's owner", "not a regular file", "only lead reaches it"} {
		if !strings.Contains(strings.Join(f.logs, "\n"), want) {
			t.Fatalf("log %d: %v", i, f.logs)
		}
	}
}

// TestPluginNotices: a notice reaches the hand-in seat or the lead, never a reader.
func TestPluginNotices(t *testing.T) {
	for _, tc := range []struct {
		to, inbox string
		ok        bool
	}{{"reviewer-1.r1", "reviewer-1.r1", false}, {"soldier-1", "soldier-1", true}, {"", "lead", true}} {
		f := newFixture(t)
		tk := f.start("t1", "")
		f.w.pluginNotices(tk, plugin.Result{Plugin: "forge", Output: plugin.Output{Notices: []plugin.Notice{{Kind: "ci/red", To: tc.to, Text: "red"}}}})
		if n := f.inbox("t1", tc.inbox); (len(n) == 1 && strings.HasPrefix(n[0], "cired_t1_")) != tc.ok {
			t.Fatalf("to %q: inbox %v logs %v", tc.to, n, f.logs)
		}
	}
}

// TestRingGuards: no ring before the first hook state or ready marker, while an attention
// marker shows, or while the composer is pending; the lead is rung only when its composer is
// proven empty, and gets Notify otherwise.
func TestRingGuards(t *testing.T) {
	for _, tc := range []struct {
		row, seat, busy string
		screen          []string
		ring, notify    int
	}{
		{"no first state", "soldier-1", "", []string{"hi"}, 0, 0},
		{"hook state", "soldier-1", "gen=1 state=idle", []string{"hi"}, 1, 0},
		{"ready marker", "soldier-1", "", []string{"READY"}, 1, 0},
		{"attention showing", "soldier-1", "gen=1 state=idle", []string{"TRUST?"}, 0, 0},
		{"composer pending", "soldier-1", "gen=1 state=idle", []string{"---", "PENDING"}, 0, 0},
		{"composer pending above the border", "soldier-1", "gen=1 state=idle", []string{"PENDING", "---", "EMPTY"}, 1, 0},
		{"busy", "soldier-1", "gen=1 state=busy", []string{"READY"}, 0, 0},
		{"lead composer not proven empty", "lead", "", []string{"---", "typing"}, 0, 1},
		{"lead composer empty", "lead", "", []string{"---", "EMPTY"}, 1, 0},
	} {
		t.Run(tc.row, func(t *testing.T) {
			f := newFixture(t)
			f.start("t1", "")
			if tc.seat == "lead" {
				f.host.screen["lead:%1"] = tc.screen
				os.WriteFile(f.path("t1", "seats", "lead", "inbox", "m"), []byte("from: t1/soldier-1\n\nx"), 0o600)
			} else {
				f.host.screen["t1/"+tc.seat] = tc.screen
				os.WriteFile(f.path("t1", "seats", tc.seat, "rw", "busy"), []byte(tc.busy), 0o600)
				os.WriteFile(f.path("t1", "seats", tc.seat, "inbox", "m"), []byte("from: lead\n\nx"), 0o600)
			}
			f.w.files()
			if len(f.host.rings) != tc.ring || len(f.host.notifies) != tc.notify {
				t.Fatalf("rings %v notifies %v", f.host.rings, f.host.notifies)
			}
		})
	}
}

// TestLadder: the first ring and three re-rings 90s apart, then undelivered to the lead, at
// most once per seat per hour; a dead endpoint escalates at once; an ack stops the ladder.
func TestLadder(t *testing.T) {
	f := newFixture(t)
	f.start("t1", "")
	f.host.screen["t1/soldier-1"] = []string{"READY"}
	os.WriteFile(f.path("t1", "seats", "soldier-1", "inbox", "m1"), []byte("from: lead\n\nx"), 0o600)
	for range 4 {
		f.w.files()
		f.clock = f.clock.Add(89 * time.Second)
		f.w.files()
		f.clock = f.clock.Add(time.Second)
	}
	if len(f.host.rings) != 4 || len(f.inbox("t1", "lead")) != 0 {
		t.Fatalf("rings %v lead %v", f.host.rings, f.inbox("t1", "lead"))
	}
	f.w.files()
	if n := f.inbox("t1", "lead"); len(n) != 1 || !strings.HasPrefix(n[0], "undelivered_t1_soldier-1_") || len(f.host.rings) != 4 {
		t.Fatalf("lead %v rings %v", n, f.host.rings)
	}
	os.WriteFile(f.path("t1", "seats", "soldier-1", "inbox", "m2"), []byte("from: lead\n\nx"), 0o600)
	for range 6 {
		f.clock = f.clock.Add(90 * time.Second)
		f.w.files()
	}
	if n := f.inbox("t1", "lead"); len(n) != 1 || len(f.host.rings) != 8 {
		t.Fatalf("second undelivered within the hour: lead %v rings %d", n, len(f.host.rings))
	}
	f.clock = f.clock.Add(time.Hour)
	f.host.state["t1/soldier-1"] = pane.Dead
	os.WriteFile(f.path("t1", "seats", "soldier-1", "inbox", "m3"), []byte("from: lead\n\nx"), 0o600)
	f.w.files()
	if n := f.inbox("t1", "lead"); len(n) != 2 {
		t.Fatalf("dead endpoint: lead %v", n)
	}
	for _, m := range []string{"m1", "m2", "m3"} {
		os.WriteFile(f.path("t1", "seats", "soldier-1", "rw", "ack", m), nil, 0o600)
	}
	f.w.files()
	if f.w.bells["t1/soldier-1"] != nil {
		t.Fatalf("bells %v", f.w.bells)
	}
}

// TestBusyHold: a busy seat is not rung, and its mail escalates after silent_after.
func TestBusyHold(t *testing.T) {
	f := newFixture(t)
	f.start("t1", "")
	os.WriteFile(f.path("t1", "seats", "soldier-1", "rw", "busy"), []byte("gen=1 state=busy"), 0o600)
	os.WriteFile(f.path("t1", "seats", "soldier-1", "inbox", "m1"), []byte("from: lead\n\nx"), 0o600)
	f.w.files()
	f.clock = f.clock.Add(19 * time.Minute)
	f.w.files()
	if len(f.inbox("t1", "lead")) != 0 {
		t.Fatal("escalated before silent_after")
	}
	f.clock = f.clock.Add(time.Minute)
	f.w.files()
	if n := f.inbox("t1", "lead"); len(n) != 1 || len(f.host.rings) != 0 {
		t.Fatalf("lead %v rings %v", n, f.host.rings)
	}
}

// TestPanes: attention sets seat.yaml and tells the lead; a reader at attention, past
// review_timeout, or exited without a verdict is absent; a quick exit retries fresh twice in
// a row, then the lead gets exit; a quiet, non-idle seat gets silent once.
func TestPanes(t *testing.T) {
	t.Run("attention", func(t *testing.T) {
		f := newFixture(t)
		f.start("t1", "")
		f.handIn("t1")
		f.w.files()
		f.host.screen["t1/soldier-1"] = []string{"TRUST?"}
		f.host.screen["t1/reviewer-1.r1"] = []string{"TRUST?"}
		f.w.panes()
		if s := f.seat("t1", "soldier-1"); s.Attention != "trust_gate" {
			t.Fatalf("seat %+v", s)
		}
		if v := f.read("t1", "seats", "reviewer-1.r1", "verdict"); v != "ABSENT attention_required trust_gate\n" {
			t.Fatalf("verdict %q", v)
		}
		if n := f.inbox("t1", "lead"); !slices.Contains(n, "attention_t1_soldier-1_1") || !slices.Contains(n, "attention_t1_reviewer-1.r1_1") {
			t.Fatalf("lead %v", n)
		}
		if err := task.Restart(f.e, "t1", "soldier-1", false, ""); err != nil || f.seat("t1", "soldier-1").Attention != "" {
			t.Fatalf("restart %v", err)
		}
	})
	t.Run("absence", func(t *testing.T) {
		f := newFixture(t)
		f.start("t1", "")
		f.handIn("t1")
		f.w.files()
		f.host.state["t1/reviewer-1.r1"] = pane.Dead
		os.Chtimes(f.path("t1", "round"), f.clock, f.clock)
		f.clock = f.clock.Add(44 * time.Minute)
		f.w.panes()
		if v := f.read("t1", "seats", "reviewer-2.r1", "verdict"); v != "" {
			t.Fatalf("timed out early: %q", v)
		}
		f.clock = f.clock.Add(time.Minute)
		f.w.panes()
		if a, b := f.read("t1", "seats", "reviewer-1.r1", "verdict"), f.read("t1", "seats", "reviewer-2.r1", "verdict"); a != "ABSENT exited without a verdict\n" || b != "ABSENT review_timeout\n" {
			t.Fatalf("verdicts %q %q", a, b)
		}
		if r := f.read("t1", "round"); !strings.HasSuffix(r, "STALLED\n") || !slices.Contains(f.inbox("t1", "lead"), "stalled_t1_1") {
			t.Fatalf("round %q lead %v", r, f.inbox("t1", "lead"))
		}
	})
	t.Run("quick exit", func(t *testing.T) {
		f := newFixture(t)
		f.host.start = f.clock
		f.start("t1", "")
		for i := range 3 {
			f.host.state["t1/soldier-1"] = pane.Dead
			f.clock = f.clock.Add(10 * time.Second)
			f.w.files()
			if s := f.seat("t1", "soldier-1"); i < 2 && (s.Retries != i+1 || s.Gen != i+2) {
				t.Fatalf("retry %d: seat %+v", i, s)
			}
			f.host.start = f.clock
		}
		if n := f.inbox("t1", "lead"); len(n) != 1 || n[0] != "exit_t1_soldier-1_3" {
			t.Fatalf("lead %v", n)
		}
		f.clock = f.clock.Add(time.Minute)
		f.w.files()
		if len(f.host.spawned) != 3 {
			t.Fatalf("spawned %v", f.host.spawned)
		}
	})
	t.Run("slow exit", func(t *testing.T) {
		f := newFixture(t)
		f.host.start = f.clock
		f.start("t1", "")
		f.clock = f.clock.Add(31 * time.Second)
		f.host.state["t1/soldier-1"] = pane.Dead
		f.w.panes()
		if n := f.inbox("t1", "lead"); !slices.Equal(n, []string{"exit_t1_soldier-1_1"}) || len(f.host.spawned) != 1 {
			t.Fatalf("lead %v spawned %v", n, f.host.spawned)
		}
	})
	t.Run("session not found", func(t *testing.T) {
		f := newFixture(t)
		f.start("t1", "")
		f.host.screen["t1/soldier-1"] = []string{"NOSESSION"}
		f.w.panes()
		if s := f.seat("t1", "soldier-1"); s.Retries != 1 || s.Gen != 2 || !slices.Contains(f.host.killed, "t1/soldier-1") {
			t.Fatalf("seat %+v killed %v", s, f.host.killed)
		}
	})
	t.Run("silent", func(t *testing.T) {
		f := newFixture(t)
		f.start("t1", "")
		f.host.screen["t1/soldier-1"] = []string{"working"}
		f.w.panes()
		f.clock = f.clock.Add(20 * time.Minute)
		f.w.panes()
		f.w.panes()
		if n := f.inbox("t1", "lead"); len(n) != 1 || !strings.HasPrefix(n[0], "silent_t1_soldier-1_1_") {
			t.Fatalf("lead %v", n)
		}
		if l := f.read("t1", "seats", "soldier-1", "last.txt"); l != "working\n" {
			t.Fatalf("last.txt %q", l)
		}
		os.WriteFile(f.path("t1", "seats", "soldier-1", "rw", "busy"), []byte("gen=1 state=idle"), 0o600)
		f.clock = f.clock.Add(time.Hour)
		f.w.panes()
		if len(f.inbox("t1", "lead")) != 1 {
			t.Fatal("an idle seat went silent")
		}
	})
}

// TestTick: status is written per plugin, and notices are delivered.
func TestTick(t *testing.T) {
	f := newFixture(t)
	f.plugin("forge", "tick", map[string]string{"tick": `{"ok":true,"status":"PR 7 green","notices":[{"kind":"ci","to":"soldier-1","text":"red"}]}`})
	f.start("t1", "")
	f.w.panes()
	if s := f.read("t1", "status", "forge"); s != "PR 7 green\n" || len(f.inbox("t1", "soldier-1")) != 1 {
		t.Fatalf("status %q inbox %v", s, f.inbox("t1", "soldier-1"))
	}
}

// TestRunProbe: the watcher exits at once when it cannot create watch.probe.
func TestRunProbe(t *testing.T) {
	for _, blocked := range []bool{true, false} {
		f := newFixture(t)
		os.MkdirAll(f.e.Home.Root, 0o700)
		if blocked {
			os.Symlink(filepath.Join(f.e.Home.Root, "nowhere"), f.e.Home.Path("watch.probe"))
		}
		err := Run(f.e, true)
		if blocked != (err != nil && strings.Contains(err.Error(), "cannot create")) {
			t.Fatalf("blocked=%v: %v", blocked, err)
		}
		if _, err := os.Stat(f.e.Home.Path("watch.beat")); blocked == (err == nil) {
			t.Fatalf("blocked=%v: beat %v", blocked, err)
		}
	}
}

// TestEnsure: a running watcher of the same version is left alone; another version is
// signalled and restarted only when its identity matches; none running starts one; a seat
// never starts it.
func TestEnsure(t *testing.T) {
	for _, tc := range []struct {
		row            string
		running, match bool
		ver, seat      string
		started        bool
		err            string
	}{
		{"none running", false, true, "", "", true, ""},
		{"from a seat", false, true, "", "soldier-1", false, ""},
		{"same version", true, true, "v1", "", false, ""},
		{"other version", true, true, "v0", "", true, ""},
		{"other version, identity mismatch", true, false, "v0", "", false, "does not match its identity; not signalled"},
	} {
		t.Run(tc.row, func(t *testing.T) {
			f := newFixture(t)
			version = func() string { return "v1" }
			t.Cleanup(func() { version = binaryVersion })
			started := false
			detach = func(store.Home) error { started = true; return nil }
			os.MkdirAll(f.e.Home.Root, 0o700)
			old := exec.Command("sleep", "30")
			old.Start()
			t.Cleanup(func() { old.Process.Kill() })
			exited := make(chan struct{})
			go func() { old.Wait(); close(exited) }()
			if tc.running {
				lk, _ := os.OpenFile(f.e.Home.Path("watch.lock"), os.O_CREATE|os.O_RDWR, 0o600)
				syscall.Flock(int(lk.Fd()), syscall.LOCK_EX)
				go func() { <-exited; lk.Close() }()
				t.Cleanup(func() { lk.Close() })
				id, _ := pane.Probe(old.Process.Pid)
				if !tc.match {
					id.Start = id.Start.Add(-time.Hour)
				}
				store.WriteYAML(f.e.Home.Path("watch.beat"), beat{id, tc.ver, f.clock})
			}
			e := f.e
			e.Seat = tc.seat
			sleep = func(time.Duration) { time.Sleep(10 * time.Millisecond) }
			now = time.Now
			err := Ensure(e)
			if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) || started != tc.started {
				t.Fatalf("err %v started %v", err, started)
			}
			select {
			case <-exited:
				if tc.ver != "v0" || !tc.match {
					t.Fatal("a watcher was signalled")
				}
			default:
				if tc.ver == "v0" && tc.match {
					t.Fatal("the old watcher was not signalled")
				}
			}
		})
	}
}
