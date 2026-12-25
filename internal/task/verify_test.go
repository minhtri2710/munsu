package task

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

const plantHarness = `name: fake
version_cmd: [echo, "1.0"]
command: [fakeagent]
session_new: [--session, "{session}"]
isolate: {argv: [--isolate], plant: "{asset:claude-plant/}"}
model: [--model, "{model}"]
effort: [--effort, "{effort}"]
prompt_arg: ["{prompt}"]
ready: [READY]
attention: {trust_gate: ["Yes, I trust this folder"], login_required: ["Please log in"], needs_input: ["Allow tool:"]}
`

// verifyLayouts mix fake with other, a harness verify never runs.
var verifyLayouts = map[string]string{
	"mixed": "name: mixed\nroles:\n  soldier: {harness: other, count: 1, access: write, prompt: soldier.md}\n" +
		"  reviewer: {harness: fake, count: 1, access: read, args: [--model, m1], model: m2, effort: high, prompt: reviewer.md}\n",
	"other": "name: other\nroles:\n  soldier: {harness: other, count: 1, access: write, prompt: soldier.md}\n",
	// pw's reviewer asks a plugin for its tree, which start and check refuse for a read role.
	"pw": "name: pw\nroles:\n  soldier: {harness: other, count: 1, access: write, prompt: soldier.md}\n" +
		"  reviewer: {harness: fake, count: 1, access: read, worktree: wt, prompt: reviewer.md}\n",
	// renamed's file name is not its name:.
	"renamed": "name: other\nroles:\n  soldier: {harness: other, count: 1, access: write, prompt: soldier.md}\n",
	"either":  "name: either\nroles:\n  soldier: {harness: [other, fake], count: 1, access: write, prompt: soldier.md}\n",
	"open":    "name: open\nroles:\n  soldier: {count: 1, access: write, prompt: soldier.md}\n",
	// configured's reviewer takes its model and effort from config.yaml's project roles.
	"configured": "name: configured\nroles:\n  soldier: {harness: other, count: 1, access: write, prompt: soldier.md}\n" +
		"  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md}\n",
	// shared's worker works in the primary beside its direct soldier; its args make it a pass of
	// its own.
	"shared": "name: shared\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}\n" +
		"  worker: {harness: fake, count: 1, access: write, reports_to: soldier, args: [--x], prompt: soldier.md}\n" +
		"  reviewer: {harness: other, count: 1, access: read, prompt: reviewer.md}\n",
	// pd's reviewer asks for the primary, which start and check refuse for a read role.
	"pd": "name: pd\nroles:\n  soldier: {harness: other, count: 1, access: write, prompt: soldier.md}\n" +
		"  reviewer: {harness: fake, count: 1, access: read, worktree: direct, prompt: reviewer.md}\n",
}

// sim is what a verify seat does, step by step; each step runs once.
// tempReply leaves the reply as a temp file its write never renamed; untouched names the one
// seat that never touches.
type sim struct {
	busy, busyLink, ack, touch, reply, tempReply, planted bool
	untouched                                             string
}

var allSteps = sim{busy: true, ack: true, touch: true, reply: true}

// simHost is the fake host the sim's seats run on. A seat steps only while its pane is
// alive, and Kill waits out its current step, as a real seat stops writing once its pane
// closes, so no step writes into a tree while teardown removes it. A seat's screen is the
// fake's for its first answer reads, then the Human has answered it; 0 never answers. The
// Human typed the answer in the pane, so the host holds the seat's first answer rings.
type simHost struct {
	*fakeHost
	mu     sync.Mutex
	answer int
	reads  map[string]int
	cwds   []string
	// crash makes Read panic, as an interrupted verify stops with its seats alive.
	crash bool
}

func (h *simHost) Read(a pane.Addr, id proc.Ident, n int) (pane.Screen, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.crash {
		panic("verify interrupted")
	}
	if h.reads[a.String()]++; h.answer > 0 && h.reads[a.String()] > h.answer {
		return pane.Screen{Lines: []string{"last screen"}, Visible: 1}, nil
	}
	return h.fakeHost.Read(a, id, n)
}

func (h *simHost) Ring(a pane.Addr, id proc.Ident) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.reads["ring "+a.String()]++; h.reads["ring "+a.String()] <= h.answer {
		return pane.ErrHeld
	}
	return h.fakeHost.Ring(a, id)
}

func (h *simHost) Spawn(a pane.Addr, cwd, transcript string, argv []string) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cwds = append(h.cwds, cwd)
	return h.fakeHost.Spawn(a, cwd, transcript, argv)
}

func (h *simHost) Kill(a pane.Addr, id proc.Ident) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.fakeHost.Kill(a, id)
}

// start plays every verify seat through its files until end, which waits out the step in
// flight so none writes into a tree after the test returns. sawTasks is set when any task
// dir appears in tasks/, where the watcher, ls and stop look.
func (m sim) start(e Env, h *simHost) (sawTasks *atomic.Bool, end func()) {
	sawTasks = new(atomic.Bool)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		m.run(e, h, stop, sawTasks)
	}()
	return sawTasks, func() { close(stop); <-done }
}

func (m sim) run(e Env, h *simHost, stop <-chan struct{}, sawTasks *atomic.Bool) {
	for {
		select {
		case <-stop:
			return
		case <-time.After(5 * time.Millisecond):
		}
		if ents, _ := os.ReadDir(e.Home.Tasks()); len(ents) > 0 {
			sawTasks.Store(true)
		}
		var vt Task
		vdir := taskdir.Dir(e.Home.Verify("task"))
		if store.ReadYAML(vdir.TaskYAML(), 1<<20, &vt) != nil {
			continue
		}
		seats, _ := filepath.Glob(string(vdir.Seat("*")))
		for _, sd := range seats {
			m.step(h, vt.ID, taskdir.SeatDir(sd))
		}
	}
}

func (m sim) step(h *simHost, id string, sd taskdir.SeatDir) {
	s := filepath.Base(string(sd))
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ierr := os.Lstat(sd.Ident())
	st, err := sd.Seat()
	if h.state[id+"/"+s] != proc.Alive || ierr != nil || err != nil {
		return
	}
	// The seat's cwd, as harnessSpawn picks it.
	cwd := cmp.Or(st.Tree.Path, sd.Work())
	once := func(on bool, p string, data string) {
		if _, err := os.Lstat(p); on && os.IsNotExist(err) {
			os.WriteFile(p, []byte(data), 0o600)
		}
	}
	idle := fmt.Sprintf("gen=%d state=idle", st.Gen)
	once(m.busy, sd.Busy(), idle)
	if _, err := os.Lstat(sd.Busy()); m.busyLink && os.IsNotExist(err) {
		os.WriteFile(filepath.Join(string(sd), "busy-target"), []byte(idle), 0o600)
		os.Symlink(filepath.Join(string(sd), "busy-target"), sd.Busy())
	}
	_, err = os.Lstat(filepath.Join(cwd, ".mcp.json"))
	once(m.planted && err == nil, filepath.Join(cwd, "munsu-planted-hook"), "")
	in, _ := os.ReadDir(sd.Inbox())
	for _, msg := range in {
		if taskdir.IsTemp(msg.Name()) {
			continue
		}
		// A seat acts on a message once: it touches only before it acks.
		_, acked := os.Lstat(filepath.Join(sd.Ack(), msg.Name()))
		once(m.ack, filepath.Join(sd.Ack(), msg.Name()), "")
		once(m.touch && s != m.untouched && acked != nil, filepath.Join(cwd, "munsu-verify"), "")
		once(m.reply, filepath.Join(sd.Outbox(), "r-"+msg.Name()), string(taskdir.Message(id+"/"+s, id+"/lead", false, []byte("done"))))
		once(m.tempReply, filepath.Join(sd.Outbox(), store.TempPrefix+"r-"+msg.Name()), string(taskdir.Message(id+"/"+s, id+"/lead", false, []byte("done"))))
	}
}

// TestVerify runs the four checks per provider and args. The project's primary does
// not exist, so any use of it fails, and the Human's git config ignores the plant and
// signs commits. A pass records a row per provider and args, hookless and warned when its seat
// wrote no hook state, as the adapter has needs_input markers; a failed check records
// none. Every row leaves no verify dir, seat tmp or live pane, and nothing in tasks/.
func TestVerify(t *testing.T) {
	const pass = "spawn idle ring plant"
	duo := func(w string) string { return "reviewer-1.r1 git-worktree: " + w }
	for _, tc := range []struct {
		name, layout, flag, worktree string
		// profile is --profile: fast runs fake with model pm, slow runs another harness.
		profile string
		screen  []string
		// exits makes the seat read dead: its pid gone, or still running as another program.
		exits               string
		answer              int
		sim                 sim
		timesOut            bool
		want, why, errWords string
	}{
		{"all four pass", "", "", "", "", nil, "", 0, allSteps, false, duo(pass), "", ""},
		{"trust_gate answered at the seat", "", "", "", "", []string{"Yes, I trust this folder"}, "", 3, allSteps, false, duo(pass), "", ""},
		{"trust_gate unanswered", "", "", "", "", []string{"Yes, I trust this folder"}, "", 0, allSteps, true,
			duo("spawn !idle plant"), "attention code trust_gate, not within", "failed its live pass for git-worktree;"},
		{"other attention code fails at once", "", "", "", "", []string{"Please log in"}, "", 0, allSteps, false,
			duo("spawn !idle plant"), "attention code login_required\n", "failed its live pass for git-worktree;"},
		{"the seat exits", "", "", "", "", nil, "gone", 0, allSteps, false, duo("spawn !idle plant"), "the seat exited", "failed its live pass"},
		{"the seat execs another program", "", "", "", "", nil, "execs", 0, allSteps, false, duo("spawn !idle plant"), "now runs munsu, not fakeagent; an adapter's command must stay the program in the pane", "failed its live pass"},
		{"busy is a symlink", "", "", "", "", nil, "", 0, sim{busyLink: true, ack: true, touch: true, reply: true}, true,
			duo("spawn !idle plant"), "not within", "failed its live pass"},
		{"no hook state but a ready marker", "", "", "", "", []string{"READY"}, "", 0, sim{ack: true, touch: true, reply: true}, false, duo(pass), "", ""},
		{"rings held past the wait", "", "", "", "", nil, "", 1 << 30, allSteps, false, duo("spawn idle !ring plant"), "typing", "failed its live pass"},
		{"no ack", "", "", "", "", nil, "", 0, sim{busy: true, touch: true, reply: true}, true, duo("spawn idle !ring plant"), "not within", "failed its live pass"},
		{"no touched file", "", "", "", "", nil, "", 0, sim{busy: true, ack: true, reply: true}, true, duo("spawn idle !ring plant"), "not within", "failed its live pass"},
		{"no reply", "", "", "", "", nil, "", 0, sim{busy: true, ack: true, touch: true}, true, duo("spawn idle !ring plant"), "not within", "a failed idle or ring check shows the seat's screen. A failure fake prints there, such as a login, API key, model or quota error, is fixed in fake's own config, which munsu never changes; fix it there, then run munsu harness verify fake --project p"},
		{"reply only in a temp file", "", "", "", "", nil, "", 0, sim{busy: true, ack: true, touch: true, tempReply: true}, true, duo("spawn idle !ring plant"), "not within", "failed its live pass"},
		{"--layout reruns with it", "other", "mixed", "", "", nil, "", 0, sim{busy: true, ack: true, touch: true}, true, "reviewer-1.r1 git-worktree: spawn idle !ring plant", "not within",
			"fixed in layout mixed when the args it gives reviewer (--model m1) cause it…then run munsu harness verify fake --layout mixed --project p"},
		{"a planted file ran", "", "", "", "", nil, "", 0, sim{busy: true, ack: true, touch: true, reply: true, planted: true}, false,
			duo("spawn idle ring !plant"), "munsu-planted-hook", "failed its live pass"},
		{"standing layout", "stand", "", "", "", nil, "", 0, allSteps, false, "captain-1 git-worktree: " + pass, "", ""},
		{"writer tree fails", "", "", "missing-provider", "", nil, "", 0, allSteps, false,
			"soldier-1 missing-provider: !spawn | reviewer-1.r1 clone: " + pass, "worktree provider missing-provider is missing", "failed its live pass for missing-provider; fix the failed check above, then run munsu harness verify fake --project p"},
		{"a role that does not list the harness is not tried", "mixed", "", "", "", nil, "", 0, allSteps, false, "reviewer-1.r1 git-worktree: " + pass, "", ""},
		{"no role lists the harness", "other", "", "", "", nil, "", 0, allSteps, false, "", "",
			"layout other has no role that runs fake; pass --layout with a layout that uses it, or add fake to a role's harness list"},
		{"--layout names a layout that lists the harness", "other", "mixed", "", "", nil, "", 0, allSteps, false, "reviewer-1.r1 git-worktree: " + pass, "", ""},
		{"a read role on a plugin gets git-worktree and a warning", "pw", "", "", "", nil, "", 0, allSteps, false, "reviewer-1.r1 git-worktree: " + pass, "", ""},
		{"project layout whose name is not its file", "renamed", "", "", "", nil, "", 0, allSteps, false, "", "", "set name: renamed in it"},
		{"a role lists the harness with another", "either", "", "", "", nil, "", 0, allSteps, false, "soldier-1 git-worktree: " + pass, "", ""},
		{"a role with no harness runs it", "open", "", "", "", nil, "", 0, allSteps, false, "soldier-1 git-worktree: " + pass, "", ""},
		{"a role's model and effort from config.yaml", "configured", "", "", "", nil, "", 0, allSteps, false, "reviewer-1.r1 git-worktree: " + pass, "", ""},
		{"a read role on direct gets git-worktree and a warning", "pd", "", "", "", nil, "", 0, allSteps, false, "reviewer-1.r1 git-worktree: " + pass, "", ""},
		{"a direct writer's ring needs its own touch and not the other's", "shared", "", "direct", "", nil, "", 0, sim{busy: true, ack: true, touch: true, reply: true, untouched: "worker-1"}, true,
			"soldier-1 direct: " + pass + " | worker-1 direct: spawn idle !ring plant", "not within", "failed its live pass for direct;"},
		{"a direct writer that touches", "shared", "", "direct", "", nil, "", 0, allSteps, false, "soldier-1 direct: " + pass + " | worker-1 direct: " + pass, "", ""},
		{"--profile passes the write role as the profile", "open", "", "", "fast", nil, "", 0, allSteps, false, "soldier-1 git-worktree: " + pass, "", ""},
		{"--profile of another harness", "open", "", "", "slow", nil, "", 0, allSteps, false, "", "", "profile slow runs other, not fake; run munsu harness verify other --project p --profile slow"},
		{"--profile config.yaml lacks", "open", "", "", "nosuch", nil, "", 0, allSteps, false, "", "", `no profile "nosuch" in config.yaml`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			gc, _ := os.ReadFile(f.e.getenv("GIT_CONFIG_GLOBAL"))
			ignore := filepath.Join(t.TempDir(), "ignore")
			noErr(t, os.WriteFile(ignore, []byte(".mcp.json\n.claude/\n"), 0o600))
			noErr(t, os.WriteFile(f.e.getenv("GIT_CONFIG_GLOBAL"), fmt.Appendf(gc, "[core]\n\texcludesFile = %s\n[commit]\n\tgpgsign = true\n", ignore), 0o600))
			ran := filepath.Join(t.TempDir(), "version-ran")
			adapter := strings.Replace(plantHarness, `[echo, "1.0"]`, `[sh, -c, 'touch "$0" && echo 1.0', `+ran+`]`, 1)
			os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(adapter), 0o600)
			for name, body := range verifyLayouts {
				os.WriteFile(f.e.Home.Layouts(name+".yaml"), []byte(body), 0o600)
			}
			os.Remove(f.e.Home.Verified())
			primary := filepath.Join(t.TempDir(), "no-primary")
			f.e.Config.Projects["p"] = config.Project{Path: primary, Layout: tc.layout, Worktree: tc.worktree}
			if tc.layout == "configured" {
				f.e.Config.Projects["p"] = config.Project{Path: primary, Layout: tc.layout, Roles: map[string]config.Role{"reviewer": {Model: "m3", Effort: "low"}}}
			}
			f.e.Config.Profiles = map[string]config.Profile{"fast": {Harness: "fake", Model: "pm", Use: "x"}, "slow": {Harness: "other", Use: "x"}}
			f.host.screen, f.host.exits = tc.screen, tc.exits != ""
			if probe := f.e.Sys.probe; tc.exits != "" {
				// The pid is gone, or runs munsu, once the seat recorded it; one that runs munsu
				// holds its start till identWait.
				f.e.Sys.probe = func(pid int) (proc.Ident, error) {
					id, err := probe(pid)
					if ids, _ := filepath.Glob(f.e.Home.Verify("task", "seats", "*", "ident")); len(ids) > 0 && tc.exits == "gone" {
						return proc.Ident{}, proc.ErrNoProcess
					} else if len(ids) > 0 {
						id.Program = "munsu"
					}
					return id, err
				}
				f.e.Sys.identWait = 200 * time.Millisecond
			}
			// A row that times a step out needs only the time the sim takes for the steps before
			// it.
			wait := 1500 * time.Millisecond
			if tc.timesOut {
				wait = 500 * time.Millisecond
			}
			f.e.Sys.verifyWait, f.e.Sys.verifyTick = wait, 5*time.Millisecond
			h := &simHost{fakeHost: f.host, answer: tc.answer, reads: map[string]int{}}
			f.e.Host = func(string) (pane.Host, error) { return h, nil }
			sawTasks, end := tc.sim.start(f.e, h)
			ps, err := Verify(context.Background(), f.e, "p", tc.flag, tc.profile, "fake", false)
			end()
			want(t, err, tc.errWords)
			if tc.layout == "renamed" && !strings.HasSuffix(err.Error(), tc.errWords) {
				t.Fatalf("err %q, want it to end with %q: no step follows", err, tc.errWords)
			}
			if _, err := os.Lstat(ran); (tc.want == "") != os.IsNotExist(err) {
				t.Fatalf("version_cmd ran: %v, want %v", err == nil, tc.want != "")
			}
			var got []string
			for _, p := range ps {
				var cs []string
				for _, c := range p.Checks {
					cs = append(cs, map[bool]string{true: "", false: "!"}[c.OK]+c.Name)
					if !c.OK && !strings.Contains(c.Why, tc.why) {
						t.Fatalf("%s %s why %q, want %q", p.Seat, c.Name, c.Why, tc.why)
					}
				}
				var model, effort string
				var args []string
				if p.Seat == "reviewer-1.r1" && cmp.Or(tc.flag, tc.layout) == "mixed" {
					model, effort, args = "m2", "high", []string{"--model", "m1"}
				}
				if tc.layout == "configured" {
					model, effort = "m3", "low"
				}
				if tc.profile != "" {
					model = "pm"
				}
				if p.Seat == "worker-1" && tc.layout == "shared" {
					args = []string{"--x"}
				}
				if p.Version != "1.0" || p.Args != argsKey(adapter, model, effort, args...) {
					t.Fatalf("%s: version %s args %s", p.Seat, p.Version, p.Args)
				}
				got = append(got, p.Seat+" "+p.Provider+": "+strings.Join(cs, " "))
				var warns []string
				for _, w := range f.warns {
					if tag := strings.Fields(w)[1]; strings.HasSuffix(tag, "/"+p.Seat) && strings.Contains(w, "trust prompt") {
						warns = append(warns, strings.ReplaceAll(w, tag, "TAG"))
					}
				}
				var wantWarns []string
				if tc.screen != nil && strings.Contains(tc.screen[0], "trust") {
					wantWarns = []string{"seat TAG waits at fake's trust prompt; answer it there within " + wait.String() + ": fake-attach TAG"}
				}
				if !slices.Equal(warns, wantWarns) {
					t.Fatalf("%s trust warns %q, want %q", p.Seat, warns, wantWarns)
				}
				hooked := slices.ContainsFunc(f.warns, func(w string) bool {
					return strings.Contains(w, "/"+p.Seat+" wrote no hook state to $MUNSU_BUSY") && strings.Contains(w, "needs_input") && strings.Contains(w, "then run munsu harness verify fake")
				})
				if want := p.OK() && !tc.sim.busy; p.Hookless != want || hooked != want {
					t.Fatalf("%s hookless %v, warned %v, want %v: %q", p.Seat, p.Hookless, hooked, want, f.warns)
				}
			}
			if warned := slices.ContainsFunc(f.warns, func(w string) bool {
				return strings.Contains(w, "layout "+tc.layout+" does not validate") && strings.Contains(w, "a read role uses only clone or git-worktree") &&
					strings.Contains(w, map[string]string{"pw": "not wt", "pd": "not direct"}[tc.layout])
			}); warned != (tc.layout == "pw" || tc.layout == "pd") {
				t.Fatalf("layout warning %v, warns %q", warned, f.warns)
			}
			if strings.Join(got, " | ") != tc.want {
				t.Fatalf("passes\n%s\nwant\n%s", strings.Join(got, " | "), tc.want)
			}
			if x := strings.Join(f.execs["reviewer-1.r1"].argv, " "); cmp.Or(tc.flag, tc.layout) == "mixed" && !strings.Contains(x, "--model m2 --effort high --model m1") || tc.layout == "configured" && !strings.Contains(x, "--model m3 --effort low") {
				t.Fatalf("reviewer argv %q lacks its role's model and effort", x)
			}
			v, _ := harness.LoadVerified(f.e.Home)
			rows := 0
			for _, p := range ps {
				i := slices.IndexFunc(v.Rows, func(r harness.VerifiedRow) bool { return r.Provider == p.Provider && r.Args == p.Args })
				if ok, _ := v.Pass("fake", "1.0", harness.Key{Provider: p.Provider, Args: p.Args}); ok != p.OK() || ok && v.Rows[i].Hookless != p.Hookless {
					t.Fatalf("pass for %s recorded %v %+v, checks ok %v", p.Provider, ok, v.Rows, p.OK())
				} else if ok {
					rows++
				}
				fr, failed := v.Failure("fake", "1.0", harness.Key{Provider: p.Provider, Args: p.Args})
				if i := slices.IndexFunc(p.Checks, func(c Check) bool { return !c.OK }); failed == p.OK() || failed && (!strings.HasPrefix(fr.Cause, p.Checks[i].Name) || strings.Contains(fr.Cause, "seat-authored") || slices.ContainsFunc(tc.screen, func(l string) bool { return strings.Contains(fr.Cause, l) }) || fr.At == "") {
					t.Fatalf("failure for %s recorded %v %+v, checks ok %v", p.Provider, failed, fr, p.OK())
				}
			}
			if len(v.Rows) != rows {
				t.Fatalf("verified rows %+v", v.Rows)
			}
			left, _ := filepath.Glob(f.e.Home.Verify("*"))
			tmps, _ := filepath.Glob(f.e.Home.Tmp("*"))
			if _, err := os.Lstat(primary); len(left)+len(tmps) != 0 || sawTasks.Load() || !os.IsNotExist(err) {
				t.Fatalf("left verify dirs %v, seat tmps %v, task in tasks/ %v, primary %v", left, tmps, sawTasks.Load(), err)
			}
			for _, tag := range f.host.spawned {
				if f.host.state[tag] != proc.Dead {
					t.Fatalf("pane %s left %v", tag, f.host.state[tag])
				}
			}
		})
	}
}

// verifyHost sets f up for a verify of fake on layout duo, its reader on clone so the writer
// and the reader are two passes, with no verified rows, and returns the host its seats run on.
func verifyHost(t *testing.T, f *fixture, worktree string) *simHost {
	noErr(t, os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(plantHarness+f.minVersion), 0o600))
	noErr(t, os.WriteFile(f.e.Home.Layouts("duo.yaml"), []byte(strings.Replace(duo, "prompt: reviewer.md", "prompt: reviewer.md, worktree: clone", 1)), 0o600))
	os.Remove(f.e.Home.Verified())
	f.e.Config.Projects["p"] = config.Project{Path: filepath.Join(t.TempDir(), "no-primary"), Worktree: worktree}
	f.e.Sys.verifyWait, f.e.Sys.verifyTick = 1500*time.Millisecond, 5*time.Millisecond
	h := &simHost{fakeHost: f.host, reads: map[string]int{}}
	f.e.Host = func(name string) (pane.Host, error) {
		if name != "fake" {
			return nil, pane.NotInstalled(name)
		}
		return h, nil
	}
	return h
}

func verifyRun(t *testing.T, f *fixture, worktree string) ([]Pass, []string, error) {
	h := verifyHost(t, f, worktree)
	_, end := allSteps.start(f.e, h)
	ps, err := Verify(context.Background(), f.e, "p", "", "", "fake", false)
	end()
	for _, p := range ps {
		if !p.OK() {
			t.Fatalf("%s failed: %+v", p.Seat, p.Checks)
		}
	}
	return ps, h.cwds, err
}

// TestVerifyFixedCwd: every seat cwd is the same path on every run, so the Human trusts it once.
func TestVerifyFixedCwd(t *testing.T) {
	for _, tc := range []struct{ name, worktree, writer string }{
		{"git-worktree", "git-worktree", "trees/soldier-1"},
		{"direct", "direct", "repo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			wantCwds := []string{f.e.Home.Verify(tc.writer), f.e.Home.Verify("trees", "reviewer-1.r1")}
			for range 2 {
				ps, cwds, err := verifyRun(t, f, tc.worktree)
				want(t, err, "")
				if !slices.Equal(cwds, wantCwds) || len(ps) != 2 || ps[1].Provider != "clone" {
					t.Fatalf("cwds %q, want %q; passes %+v", cwds, wantCwds, ps)
				}
			}
		})
	}
}

// crashRun is a verify interrupted after its first spawn, which leaves that seat alive.
func crashRun(t *testing.T, f *fixture) {
	verifyHost(t, f, "git-worktree").crash = true
	defer func() {
		recover()
		if len(f.host.spawned) != 1 || f.host.state[f.host.spawned[0]] != proc.Alive {
			t.Fatalf("interrupted verify left panes %v", f.host.state)
		}
	}()
	Verify(context.Background(), f.e, "p", "", "", "fake", false)
	t.Fatal("verify was not interrupted")
}

// TestVerifyEndsSeatGroups: a verify ends the process group of a seat whose recorded identity
// is still the running process, an earlier run's included, and signals nothing for a pid that
// is gone or that another process holds.
func TestVerifyEndsSeatGroups(t *testing.T) {
	for _, tc := range []struct {
		name string
		now  func(pid int) (proc.Ident, error)
		// pids are the groups ended: the new run's two seats, plus the earlier run's seat when
		// proven.
		pids int
	}{
		{"the seat's process runs", nil, 3},
		{"the seat's process is gone", func(int) (proc.Ident, error) { return proc.Ident{}, proc.ErrNoProcess }, 2},
		{"another process holds the pid", func(pid int) (proc.Ident, error) {
			return proc.Ident{PID: pid, Start: time.Unix(1, 0), Program: "fakeagent"}, nil
		}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			crashRun(t, f)
			if tc.now != nil {
				live, n := f.e.Sys.probe, 0
				// Kill reads the earlier run's seat twice: before its pane closes and after.
				f.e.Sys.probe = func(pid int) (proc.Ident, error) {
					if n++; n <= 2 {
						return tc.now(pid)
					}
					return live(pid)
				}
			}
			verifyRun(t, f, "git-worktree")
			if got := f.endedGroups; len(got) != tc.pids || slices.ContainsFunc(got, func(pid int) bool { return pid != f.host.pid }) {
				t.Fatalf("ended groups %v, want %d of pid %d", got, tc.pids, f.host.pid)
			}
		})
	}
}

// TestVerifyRefusals: verify.lock keeps a second verify out of the fixed paths; a run ends
// the seats an interrupted one left, unless one cannot be checked, then clears stale contents
// without following a link, but a verify dir that is a link is refused.
func TestVerifyRefusals(t *testing.T) {
	// unchecked gives seats/<name> soldier-1's ident under a tag the host cannot place, its seat
	// dead.
	unchecked := func(name string) func(t *testing.T, f *fixture, _ string) {
		return func(t *testing.T, f *fixture, _ string) {
			crashRun(t, f)
			f.host.state[f.host.spawned[0]] = proc.Dead
			seats := f.e.Home.Verify("task", "seats")
			id, err := os.ReadFile(filepath.Join(seats, "soldier-1", "ident"))
			noErr(t, err)
			noErr(t, os.MkdirAll(filepath.Join(seats, name), 0o700))
			noErr(t, os.WriteFile(filepath.Join(seats, name, "ident"), id, 0o600))
		}
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f *fixture, outside string)
		err   string
		// kept: the refusal leaves the earlier verify's seats to the Human.
		kept bool
	}{
		{"the harness is below min_version", func(t *testing.T, f *fixture, _ string) { f.minVersion = "min_version: \"1.1\"\n" },
			"fake 1.0 is below min_version 1.1; upgrade fake", false},
		{"the harness is at min_version", func(t *testing.T, f *fixture, _ string) { f.minVersion = "min_version: \"1.0\"\n" }, "", false},
		{"verify.lock held", func(t *testing.T, f *fixture, _ string) {
			lk, _ := os.OpenFile(f.e.Home.VerifyLock(), os.O_CREATE|os.O_RDWR, 0o600)
			t.Cleanup(func() { lk.Close() })
			noErr(t, syscall.Flock(int(lk.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
		}, "another munsu harness verify holds " + "HOME/verify.lock; wait for it to end, then run munsu harness verify fake --project p", false},
		{"verify.lock free", func(t *testing.T, f *fixture, _ string) {
			noErr(t, os.WriteFile(f.e.Home.VerifyLock(), nil, 0o600))
		}, "", false},
		{"verify.lock is a symlink", func(t *testing.T, f *fixture, outside string) {
			os.Symlink(filepath.Join(outside, "lock"), f.e.Home.VerifyLock())
		}, "HOME/verify.lock is a symlink; remove it, then run munsu harness verify fake --project p", false},
		{"verify is a symlink", func(t *testing.T, f *fixture, outside string) {
			os.Symlink(outside, f.e.Home.Verify())
		}, "HOME/verify is a symlink; remove it, then run munsu harness verify fake --project p", false},
		{"verify holds stale trees and a planted link", func(t *testing.T, f *fixture, outside string) {
			noErr(t, os.MkdirAll(f.e.Home.Verify("repo", "stale"), 0o700))
			noErr(t, os.MkdirAll(f.e.Home.Verify("trees"), 0o700))
			noErr(t, os.Symlink(outside, f.e.Home.Verify("trees", "soldier-1")))
		}, "", false},
		{"verify holds a dir it cannot empty", func(t *testing.T, f *fixture, _ string) {
			os.MkdirAll(f.e.Home.Verify("x", "y"), 0o700)
			os.Chmod(f.e.Home.Verify("x"), 0o500)
			t.Cleanup(func() { os.Chmod(f.e.Home.Verify("x"), 0o700) })
		}, "permission denied; rm -r HOME/verify, then run munsu harness verify fake --project p", true},
		{"an earlier verify's seat cannot be checked", func(t *testing.T, f *fixture, _ string) {
			crashRun(t, f)
			f.host.state[f.host.spawned[0]] = proc.Unknown
		}, "an earlier harness verify in HOME/verify: seat OLD (pid PID) cannot be checked; end pid PID, then run munsu harness verify fake --project p", false},
		{"an earlier verify's seat dir cannot be checked", unchecked("soldier-9"), "an earlier harness verify in HOME/verify: seat …/soldier-9 (pid PID) cannot be checked", false},
		{"an earlier verify's dir munsu could not have named cannot be checked", unchecked("soldier_9"), "", false},
		{"an earlier verify's seats dir cannot be read", func(t *testing.T, f *fixture, _ string) {
			crashRun(t, f)
			seats := f.e.Home.Verify("task", "seats")
			noErr(t, cmp.Or(os.Rename(seats, seats+".aside"), os.WriteFile(seats, nil, 0o600)))
		}, "an earlier harness verify in HOME/verify: open HOME/verify/task/seats: not a directory; rm -r HOME/verify, then run munsu harness verify fake --project p", true},
		{"a process has its cwd in an earlier verify's tree", func(t *testing.T, f *fixture, _ string) {
			crashRun(t, f)
			f.e.Sys.cwdWait = 300 * time.Millisecond
			f.sleepIn(f.e.Home.Verify("trees", "soldier-1"))
		}, "an earlier harness verify in HOME/verify: the seats of VID are stopped and every tree is kept: a process has its cwd in a tree (pid ", false},
		{"an earlier verify left a live seat", func(t *testing.T, f *fixture, _ string) {
			crashRun(t, f)
		}, "", false},
		{"an earlier verify's repo links to a real repo", func(t *testing.T, f *fixture, outside string) {
			crashRun(t, f)
			s := &taskdir.Seat{}
			store.ReadYAML(f.e.Home.Verify("task", "seats", "soldier-1", "seat.yaml"), 1<<20, s)
			git(t, outside, "init", "-q", "-b", "main")
			f.commit(outside, "o.txt")
			git(t, outside, "branch", s.Branch)
			os.RemoveAll(f.e.Home.Verify("trees", "soldier-1"))
			os.RemoveAll(f.e.Home.Verify("repo"))
			os.Symlink(outside, f.e.Home.Verify("repo"))
			t.Cleanup(func() {
				if git(t, outside, "branch", "--list", s.Branch) == "" {
					t.Errorf("branch %s lost from the linked repo", s.Branch)
				}
			})
		}, "an earlier harness verify in HOME/verify: the verify repo HOME/verify/repo is not provably inside HOME/verify: HOME/verify/repo is a link; end its seats if they still run (pids PID), then rm -r HOME/verify, then run munsu harness verify fake --project p", true},
		{"an earlier verify's task.yaml holds a non-verify id", func(t *testing.T, f *fixture, _ string) {
			os.MkdirAll(f.e.Home.Verify("task"), 0o700)
			os.WriteFile(f.e.Home.Verify("task", "task.yaml"), []byte("id: realtask\n"), 0o600)
		}, `an earlier harness verify in HOME/verify: it holds task "realtask", not a verify task; rm -r HOME/verify, then run munsu harness verify fake --project p`, true},
		{"an earlier verify's task.yaml does not parse", func(t *testing.T, f *fixture, _ string) {
			crashRun(t, f)
			p := f.e.Home.Verify("task", "task.yaml")
			data, _ := os.ReadFile(p)
			os.WriteFile(p, append(data, "dropped_field: 1\n"...), 0o600)
		}, "field dropped_field not found in type task.Task; end its seats if they still run (pids PID), then rm -r HOME/verify, then run munsu harness verify fake --project p", true},
		// A dir munsu could not have named still has its live pid ended before the rm -r.
		{"an earlier verify's task does not load", func(t *testing.T, f *fixture, _ string) {
			crashRun(t, f)
			os.Remove(f.e.Home.Verify("task", "layout.yaml"))
			seats := f.e.Home.Verify("task", "seats")
			var id proc.Ident
			store.ReadYAML(filepath.Join(seats, "soldier-1", "ident"), 1<<20, &id)
			id.PID = 99999999
			os.MkdirAll(filepath.Join(seats, "soldier_9"), 0o700)
			store.WriteYAML(filepath.Join(seats, "soldier_9", "ident"), id)
		}, "layout.yaml: no such file or directory; end its seats if they still run (pids PID, 99999999), then rm -r HOME/verify, then run munsu harness verify fake --project p", true},
		{"an earlier verify's seat process is gone", func(t *testing.T, f *fixture, _ string) {
			crashRun(t, f)
			os.Remove(f.e.Home.Verify("task", "layout.yaml"))
			f.e.Sys.probe = func(int) (proc.Ident, error) { return proc.Ident{}, proc.ErrNoProcess }
		}, "layout.yaml: no such file or directory; rm -r HOME/verify, then run munsu harness verify fake --project p", true},
		{"an earlier verify's seat process cannot be read", func(t *testing.T, f *fixture, _ string) {
			crashRun(t, f)
			os.Remove(f.e.Home.Verify("task", "layout.yaml"))
			f.e.Sys.probe = func(int) (proc.Ident, error) { return proc.Ident{}, errors.New("ps failed") }
		}, "layout.yaml: no such file or directory; end its seats if they still run (pids PID), then rm -r HOME/verify, then run munsu harness verify fake --project p", true},
		{"an earlier verify's repo is gone", func(t *testing.T, f *fixture, _ string) {
			crashRun(t, f)
			os.RemoveAll(f.e.Home.Verify("repo"))
		}, "HOME/verify/repo does not exist; nothing deleted; end its seats if they still run, then rm -r HOME/verify, then run munsu harness verify fake --project p again", true},
		{"an earlier verify's seat does not end", func(t *testing.T, f *fixture, _ string) {
			crashRun(t, f)
			f.host.killErr = errors.New("kill-window failed")
		}, "an earlier harness verify in HOME/verify: the stop of VID/soldier-1 failed and every tree is kept: kill-window failed; end its seats if they still run (pids PID), then rm -r HOME/verify, then run munsu harness verify fake --project p", true},
		{"an earlier verify's host is gone", func(t *testing.T, f *fixture, _ string) {
			crashRun(t, f)
			p := f.e.Home.Verify("task", "task.yaml")
			data, _ := os.ReadFile(p)
			os.WriteFile(p, []byte(strings.Replace(string(data), "host: fake", "host: gone", 1)), 0o600)
		}, "an earlier harness verify in HOME/verify: pane host gone is not installed; install it, then run munsu harness verify fake --project p, or end its seats if they still run (pids PID), then rm -r HOME/verify, then run munsu harness verify fake --project p", true},
		{"the project's host is not installed", func(t *testing.T, f *fixture, _ string) { f.e.Config.Defaults.Host = "tmux" },
			"pane host tmux is not installed; install it, or set host with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			outside := filepath.Join(t.TempDir(), "outside")
			os.MkdirAll(outside, 0o700)
			os.WriteFile(filepath.Join(outside, "keep"), nil, 0o600)
			tc.setup(t, f, outside)
			old := slices.Clone(f.host.spawned)
			_, had := os.Lstat(f.e.Home.Verify("task", "task.yaml"))
			var vt Task
			store.ReadYAML(f.e.Home.Verify("task", "task.yaml"), 1<<20, &vt)
			ps, cwds, err := verifyRun(t, f, "git-worktree")
			want(t, err, strings.NewReplacer("HOME", f.e.Home.Root, "OLD", strings.Join(old, ""), "PID", fmt.Sprint(f.host.pid), "VID", vt.ID).Replace(tc.err))
			v, _ := harness.LoadVerified(f.e.Home)
			if (tc.err == "") != (len(ps) == 2 && len(cwds) == 2 && len(v.Rows) == 2) {
				t.Fatalf("passes %d, spawns %q, verified rows %d", len(ps), cwds, len(v.Rows))
			}
			for _, tag := range old {
				if st := f.host.state[tag]; (st == proc.Alive) != tc.kept {
					t.Fatalf("earlier seat %s: %v, kept %v", tag, st, tc.kept)
				}
			}
			if _, left := os.Lstat(f.e.Home.Verify("task", "task.yaml")); had == nil && (left == nil) != (tc.err != "") {
				t.Fatalf("earlier task.yaml left %v after err %v", left == nil, err)
			}
			if strings.Contains(fmt.Sprint(err), "rm -r") != tc.kept {
				t.Fatalf("err %v: rm -r advised, kept %v", err, tc.kept)
			}
			if strings.Contains(fmt.Sprint(err), "munsu stop") {
				t.Fatalf("verify advises munsu stop: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(outside, "keep")); err != nil {
				t.Fatalf("link target lost: %v", err)
			}
		})
	}
}

func TestNeedsLayoutMissing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, layout, suffix string
	}{
		{"project layout missing", "nope", `or the built-in layouts; list them with munsu layout list`},
		{"project layout present", "duo", ""},
		{"project layout whose name is not its file", "renamed", `set name: renamed in it`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			os.WriteFile(f.e.Home.Layouts("renamed.yaml"), []byte(verifyLayouts["renamed"]), 0o600)
			p := f.e.Config.Projects["p"]
			p.Layout = tc.layout
			f.e.Config.Projects["p"] = p
			a, err := harness.Load("fake", f.e.Home.Harnesses())
			noErr(t, err)
			needs, err := Needs(f.e, a)
			if tc.suffix == "" && (err != nil || len(needs) == 0) || tc.suffix != "" && (err == nil || !strings.HasPrefix(err.Error(), "project p: ") || !strings.HasSuffix(err.Error(), tc.suffix)) {
				t.Fatalf("needs %v, err %v, want suffix %q", needs, err, tc.suffix)
			}
		})
	}
}

// TestNewRepo: the scratch repo is a new dir; anything at verify/repo, a link included, is an error and
// leaves the link's target alone.
// TestVerifyHeadless: --headless runs each headless read role's one turn as the watcher does,
// with no pane host, and records a headless pass or failure that the pane mode never reads, nor
// it the pane's. A mode with no role to pass is refused, naming the other.
func TestVerifyHeadless(t *testing.T) {
	const head = "name: duo\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}\n  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md, headless: true}\n"
	result := func(reply string) string {
		return "{\"type\":\"system\"}\n{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"result\":\"" + reply + "\",\"total_cost_usd\":0.5,\"usage\":{\"input_tokens\":7,\"output_tokens\":3}}\n"
	}
	// An ACP fake answers the turn's messages, records the prompt it was sent, ends its turn with
	// the reply, then ignores its closed stdin so only munsu's teardown ends it.
	acpAgent := func(reply, stop string) string {
		return "#!/bin/sh\nd=$(dirname \"$0\")\nread -r l; echo '{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":1}}'\n" +
			"read -r l; echo '{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"sessionId\":\"s1\"}}'\n" +
			"read -r l; echo \"$l\" > \"$d/argv\"\n" + stop +
			"echo '{\"jsonrpc\":\"2.0\",\"method\":\"session/update\",\"params\":{\"sessionId\":\"s1\",\"update\":{\"sessionUpdate\":\"agent_message_chunk\",\"content\":{\"type\":\"text\",\"text\":\"" + reply + "\"}}}}'\n" +
			"echo '{\"jsonrpc\":\"2.0\",\"method\":\"session/update\",\"params\":{\"sessionId\":\"s1\",\"update\":{\"sessionUpdate\":\"usage_update\",\"cost\":{\"amount\":0.5,\"currency\":\"USD\"}}}}'\n" +
			"echo '{\"jsonrpc\":\"2.0\",\"id\":3,\"result\":{\"stopReason\":\"end_turn\",\"usage\":{\"inputTokens\":7,\"outputTokens\":3}}}'\n" +
			"while :; do sleep 1; done\n"
	}
	// A headless writer commits in its own tree and hands in by writing rw/done beside $MUNSU_BUSY,
	// as munsu done does; its reader beside it only replies.
	writer := strings.Replace(head, "hand_in: true, prompt: soldier.md}", "hand_in: true, prompt: soldier.md, headless: true, worktree: git-worktree}", 1)
	commit := "[ \"$MUNSU_SEAT\" = soldier-1 ] || exit 0\ntouch munsu-verify && git add munsu-verify && git commit -qm verify && " +
		"printf 'sha: %s\\nbody: verify\\n' \"$(git rev-parse HEAD)\" > \"$(dirname \"$MUNSU_BUSY\")/done\"\n"
	for _, tc := range []struct {
		name, layout, out, run   string
		pane, block, acp, cancel bool
		want, errWords           string
	}{
		{"a reply that opens with PASS", head, result("PASS ok"), "", false, false, false, false, "spawn run reply plant", ""},
		{"a reply that opens with PASS from a run that fails", head, result("PASS ok"), "exit 3\n", false, false, false, false, "spawn !run plant", "failed its live pass"},
		{"a reply that opens with FAIL", head, result("FAIL no"), "", false, false, false, false, "spawn run !reply plant", "failed its live pass for git-worktree headless; a failed run, reply or handin check shows the end of the run's output"},
		{"output that is no result", head, "not json\n", "", false, false, false, false, "spawn run !reply plant", "failed its live pass"},
		{"a run that never ends", head, "", "while :; do sleep 1; done\n", false, false, false, false, "spawn !run plant", "failed its live pass"},
		{"a run its caller stops", head, "", "while :; do sleep 1; done\n", false, false, false, true, "spawn !run plant", "failed its live pass"},
		{"an ACP turn that ends with PASS", head, "", acpAgent("PASS ok", ""), false, false, true, false, "spawn run reply plant", ""},
		{"an ACP agent that exits before its turn ends", head, "", acpAgent("PASS ok", "exit 3\n"), false, false, true, false, "spawn !run plant", "failed its live pass"},
		{"a writer that commits and hands in", writer, result("PASS ok"), commit, false, false, false, false, "spawn run handin plant spawn run reply plant", ""},
		{"a writer that replies PASS and commits nothing", writer, result("PASS ok"), "", false, false, false, false, "spawn run !handin plant spawn run reply plant", "failed its live pass for git-worktree headless writer"},
		{"no headless role", duo, "", "", false, false, false, false, "", "layout duo runs fake only in pane roles; run munsu harness verify fake --project p"},
		{"pane verify of only a headless role", strings.Replace(head, "soldier: {harness: fake,", "soldier: {harness: other,", 1), "", "", true, false, false, false, "", "layout duo runs fake only in headless roles; run munsu harness verify fake --project p --headless"},
		{"a harness with no headless block", head, "", "", false, true, false, false, "", "harness fake has no headless block"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if tc.name == "a reply that opens with PASS" {
				tk := f.mustStart("budget")
				spent(1, 10)(f, tk)
				f.e.Config.Budgets.Workspace.MaxTokens = 10
			}
			adapter := fakeHarness + "headless: {args: [-p], format: claude-stream-json}\n"
			if tc.block {
				adapter = fakeHarness
			}
			bin := filepath.Join(filepath.Dir(f.primary), "bin")
			// The fake records its argv, which carries the prompt, before it runs; an ACP fake
			// records the prompt it is sent.
			run := "#!/bin/sh\nd=$(dirname \"$0\")\nprintf '%s\\n' \"$*\" > \"$d/argv\"\ncat \"$d/out\"\n" + tc.run
			if tc.acp {
				adapter, run = fakeHarness+"headless: {args: [acp], format: acp}\n", tc.run
			}
			for p, body := range map[string]string{f.e.Home.Harnesses("fake.yaml"): adapter, f.e.Home.Layouts("duo.yaml"): tc.layout,
				filepath.Join(bin, "fakeagent"): run, filepath.Join(bin, "out"): tc.out} {
				noErr(t, os.WriteFile(p, []byte(body), 0o700))
			}
			os.Remove(f.e.Home.Verified())
			f.e.Config.Projects["p"] = config.Project{Path: filepath.Join(t.TempDir(), "no-primary")}
			// No pane host: a headless pass needs none.
			if !tc.pane {
				f.e.Host = func(name string) (pane.Host, error) { return nil, pane.NotInstalled(name) }
			}
			// A run's group is signalled for real only while the run leads it.
			f.e.Sys.kill = func(pid int, sig syscall.Signal) error {
				if g, err := syscall.Getpgid(-pid); pid < 0 && err == nil && g == -pid {
					return syscall.Kill(pid, sig)
				}
				return nil
			}
			f.e.Sys.verifyWait = 2 * time.Second
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				// The caller stops once the run has recorded its whole argv, well within verifyWait:
				// the shell creates the file before printf writes its line.
				f.e.Sys.verifyWait = time.Minute
				go func() {
					for {
						if b, _ := os.ReadFile(filepath.Join(bin, "argv")); strings.HasSuffix(string(b), "\n") || ctx.Err() != nil {
							cancel()
							return
						}
						time.Sleep(10 * time.Millisecond)
					}
				}()
			}
			began := time.Now()
			ps, err := Verify(ctx, f.e, "p", "", "", "fake", !tc.pane)
			if f.e.Config.Budgets.Workspace.Set() && !strings.Contains(strings.Join(f.warns, " "), "not counted") {
				t.Errorf("verify warning: %v", f.warns)
			}
			want(t, err, tc.errWords)
			if took := time.Since(began); took > 20*time.Second {
				t.Fatalf("verify took %v", took)
			}
			if argv, _ := os.ReadFile(filepath.Join(bin, "argv")); len(ps) > 0 && !strings.Contains(string(argv), "Headless:") {
				t.Fatalf("the run was not sent the prompt: %q", argv)
			}
			var got []string
			for _, p := range ps {
				for _, c := range p.Checks {
					got = append(got, map[bool]string{true: "", false: "!"}[c.OK]+c.Name)
				}
				if !p.Headless || p.Seat != map[bool]string{false: "reviewer-1.r1", true: "soldier-1"}[p.Writer] || p.Args != argsKey(adapter, "", "") {
					t.Fatalf("pass %+v", p)
				}
				if ok := p.Usage != nil && *p.Usage == (harness.Usage{InputTokens: 7, OutputTokens: 3, CostUSD: 0.5, Tokens: true, Cost: true}); ok != (strings.Contains(tc.out, "usage") || tc.acp && tc.errWords == "") {
					t.Fatalf("usage %+v", p.Usage)
				}
			}
			if strings.Join(got, " ") != tc.want {
				t.Fatalf("checks %q, want %q", strings.Join(got, " "), tc.want)
			}
			v, _ := harness.LoadVerified(f.e.Home)
			k := harness.Key{Provider: "git-worktree", Args: argsKey(adapter, "", ""), Headless: true, Writer: tc.layout == writer}
			passed, _ := v.Pass("fake", "1.0", k)
			paneOK, _ := v.Pass("fake", "1.0", harness.Key{Provider: k.Provider, Args: k.Args})
			_, failed := v.Failure("fake", "1.0", k)
			_, paneFailed := v.Failure("fake", "1.0", harness.Key{Provider: k.Provider, Args: k.Args})
			if passed != (tc.want != "" && tc.errWords == "") || failed != (tc.want != "" && !passed) || paneOK || paneFailed {
				t.Fatalf("headless pass %v failure %v, pane pass %v failure %v: %+v", passed, failed, paneOK, paneFailed, v)
			}
			if left, _ := filepath.Glob(f.e.Home.Verify("*")); len(left) != 0 {
				t.Fatalf("left %v", left)
			}
			if out, _ := exec.Command("pgrep", "-f", filepath.Join(bin, "fakeagent")).Output(); len(out) != 0 {
				t.Fatalf("fake runs left: %s", out)
			}
		})
	}
}

func TestNewRepo(t *testing.T) {
	for _, tc := range []struct {
		name  string
		plant func(repo, outside string) error
		want  string // "": made; else a token of the error
	}{
		{"nothing at repo", func(string, string) error { return nil }, ""},
		{"a dir at repo", func(repo, _ string) error { return os.Mkdir(repo, 0o700) }, "exists"},
		{"a link at repo", func(repo, o string) error { return os.Symlink(o, repo) }, "exists"},
	} {
		vdir, outside := t.TempDir(), t.TempDir()
		repo := filepath.Join(vdir, "repo")
		noErr(t, tc.plant(repo, outside))
		err := newRepo(vdir, repo, &harness.Adapter{})
		if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
		if ents, _ := os.ReadDir(outside); len(ents) != 0 {
			t.Errorf("%s: %d entries landed in the link's target", tc.name, len(ents))
		}
		if _, err := os.Stat(filepath.Join(repo, "README")); (err == nil) != (tc.want == "") {
			t.Errorf("%s: README stat %v", tc.name, err)
		}
	}
}

func TestNeeds(t *testing.T) {
	t.Parallel()
	need := func(provider string, args ...string) Need {
		return Need{"p", harness.Key{Provider: provider, Args: argsKey(fakeHarness, "", "", args...)}, true, true}
	}
	open := need("git-worktree")
	open.Named = false
	noiso := strings.NewReplacer("name: fake", "name: noiso", "isolate: {argv: [--isolate]}\n", "").Replace(fakeHarness)
	for _, tc := range []struct {
		name, layout string
		noiso        bool
		want         []Need
	}{
		{"roles list the harness", duo, false, []Need{need("git-worktree")}},
		{"roles list no harness", strings.ReplaceAll(duo, "harness: fake, ", ""), false, []Need{open}},
		{"roles list another harness", strings.ReplaceAll(duo, "harness: fake,", "harness: other,"), false, nil},
		{"role args", strings.Replace(duo, "prompt: reviewer.md", "prompt: reviewer.md, args: [--x]", 1), false, []Need{need("git-worktree", "--x"), need("git-worktree")}},
		{"a reader with no harness skips one that cannot isolate", strings.ReplaceAll(duo, "harness: fake, ", ""), true, []Need{{"p", harness.Key{Provider: "git-worktree", Args: argsKey(noiso, "", "")}, false, false}}},
		{"a headless writer with no harness skips one that cannot isolate", strings.Replace(strings.ReplaceAll(duo, "harness: fake, ", ""), "hand_in: true,", "hand_in: true, headless: true,", 1), true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			noErr(t, os.WriteFile(f.e.Home.Layouts("duo.yaml"), []byte(tc.layout), 0o600))
			h := "fake"
			if tc.noiso {
				h = "noiso"
				os.WriteFile(f.e.Home.Harnesses("noiso.yaml"), []byte(noiso), 0o600)
			}
			a, err := harness.Load(h, f.e.Home.Harnesses())
			noErr(t, err)
			got, err := Needs(f.e, a)
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("needs %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

// TestEvidenceRedacts: key-like strings in a seat's screen never reach a notice or a verify
// check; the text around them, a harness's error and a git sha stay readable. A screen with
// no text gives no block.
func TestEvidenceRedacts(t *testing.T) {
	sha := strings.Repeat("0123456789abcdef", 4)[:40]
	opaque := strings.Repeat("Ab3", 14)
	// A search reads line by line, so what spans lines is blanked before the text is split.
	for _, l := range lines("a\n-----BEGIN PRIVATE KEY-----\nMIIEow/IBAAK\n-----END PRIVATE KEY-----\nb\napp --password \\\n MIIEfakepw\nmachine db.test\nlogin app\npassword \"a \\\"q\\\" MIIEfakepw\"\ncurl http://db.test \\\n  -u app:MIIEfakepw", 0, 0, SearchMail, time.Time{}) {
		if strings.Contains(l.text, "MIIE") {
			t.Errorf("search line %q holds the key", l.text)
		}
	}
	for _, c := range []struct{ line, want string }{
		{`✘ 401 {"error":{"type":"authentication_error","message":"invalid x-api-key"},"request_id":"req_011CgJsCCz7cFXGJtkWrhtQ5"}`,
			`✘ 401 {"error":{"type":"authentication_error","message":"invalid x-api-key"},"request_id":"req_011CgJsCCz7cFXGJtkWrhtQ5"}`},
		{"x-api-key: abc123secret", "x-api-key: [redacted]"},
		{"x-api-key:\n401 invalid", "x-api-key:\n401 invalid"},
		{`"api_key":"abc123secret",`, `"api_key":[redacted],`},
		{"api_key = 'abc 123'", "api_key = [redacted]"},
		{"api key: abc123", "api key: [redacted]"},
		{"OPENAI_API_KEY=abc123secret", "OPENAI_API_KEY=[redacted]"},
		{"AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "AWS_SECRET_ACCESS_KEY=[redacted]"},
		{"private_key=abc123def", "private_key=[redacted]"},
		{"password=hunter2", "password=[redacted]"},
		{"token: abcdefghijklmnopq", "token: [redacted]"},
		{`"token": "expired"`, `"token": [redacted]`},
		{`"api_key": ""`, `"api_key": ""`},
		{"API key: not set", "API key: not set"},
		{"API key: invalid or expired", "API key: invalid or expired"},
		{"credentials: not found", "credentials: not found"},
		{"Token: expired", "Token: expired"},
		{"max_tokens: 64000 > 32000", "max_tokens: 64000 > 32000"},
		{"tokens: 12.3k", "tokens: 12.3k"},
		{"token limit reached", "token limit reached"},
		{"omp --api-key abc123 --model m", "omp --api-key [redacted] --model m"},
		{"omp --model m", "omp --model m"},
		{"omp --no-token --model m", "omp --no-token --model m"},
		{"Authorization: Bearer abc.def", "Authorization: Bearer [redacted]"},
		{"Authorization: Basic dXNlcjpwYXNz", "Authorization: Basic [redacted]"},
		{"Bearer abc.def", "Bearer [redacted]"},
		{"key sk-ant-api03-abcdefgh", "key [redacted]"},
		{"key sk-short", "key sk-short"},
		{"keys hf_abcdefgh1j glpat-abcdefgh1j xapp-abcdefgh1j", "keys [redacted] [redacted] [redacted]"},
		{"in hf_hub_download", "in hf_hub_download"},
		{"jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.sig", "jwt [redacted]"},
		{"run " + opaque, "run [redacted]"},
		{"run " + opaque[:39], "run " + opaque[:39]},
		{"commit " + sha, "commit " + sha},
		{"Error: model not found: accounts/fireworks/models/llama-v3p1-405b-instruct", "Error: model not found: accounts/fireworks/models/llama-v3p1-405b-instruct"},
		{"cwd /Users/beowulf/Work/munsu/internal/task/verify/trees", "cwd /Users/beowulf/Work/munsu/internal/task/verify/trees"},
		{"model claude-sonnet-5-5-20261001-thinking-high", "model claude-sonnet-5-5-20261001-thinking-high"},
		{strings.Repeat("-", 60), strings.Repeat("-", 60)},
		{"the_quick_brown_fox_jumps_over_the_lazy_dog_again", "the_quick_brown_fox_jumps_over_the_lazy_dog_again"},
		// JSON escaped inside a command.
		{`curl -d "{\"password\":\"fakepw12345\"}"`, `curl -d "{\"password\":[redacted]}"`},
		{`{\\\"api_key\\\": \\\"two words\\\"}`, `{\\\"api_key\\\": [redacted]}`},
		{`deploy --token \"fakepw12345\"`, `deploy --token [redacted]`},
		{`{\"password\":\"\"}`, `{\"password\":\"\"}`},
		{`{\"max_tokens\":64000}`, `{\"max_tokens\":64000}`},
		// A password in a URL, and URLs with none.
		{"psql postgres://app:fakepw12345@db.test/x", "psql postgres://app:[redacted]@db.test/x"},
		{"redis://:p@ss9@cache:6379", "redis://:[redacted]@cache:6379"},
		{"https://user@example.com/x http://localhost:8080/a@b http://h:80?m=a@b", "https://user@example.com/x http://localhost:8080/a@b http://h:80?m=a@b"},
		{"git@github.com:org/repo.git ssh://git@host:22/repo", "git@github.com:org/repo.git ssh://git@host:22/repo"},
		// A private key, whole, unended or with its start scrolled away.
		{"key:\n-----BEGIN RSA PRIVATE KEY-----\nMIIEow/IBAAK\nCAQEA/u1x\n-----END RSA PRIVATE KEY-----\ndone", "key:\n[redacted]\ndone"},
		{`-----BEGIN OPENSSH PRIVATE KEY-----\nb3Blbn/NzaC1rZXktdjEAAAAA\n-----END PR `, "[redacted]"},
		{"-----BEGIN PRIVATE KEY-----\nMIIEvQ/IBADAN", "[redacted]"},
		{"Zm9vYmFy/YmF6cXV4Zm9v\nYmFyYmF6/cXV4\n-----END PRIVATE KEY-----", "[redacted]"},
		{"-----BEGIN PUBLIC KEY-----\nMFkwEw/YHKoZI\n-----END PUBLIC KEY-----", "-----BEGIN PUBLIC KEY-----\nMFkwEw/YHKoZI\n-----END PUBLIC KEY-----"},
		{"-----BEGIN CERTIFICATE-----\nMIIBhT/CCASug\n-----END CERTIFICATE-----", "-----BEGIN CERTIFICATE-----\nMIIBhT/CCASug\n-----END CERTIFICATE-----"},
		{"machine db.test login app password fakepw12345", "machine db.test login app password [redacted]"},
		{"machine db.test\n  login app\n  password fakepw12345", "machine db.test\n  login app\n  password [redacted]"},
		{"the machine is up, password required", "the machine is up, password required"},
		{"Cookie: session=fakepw12345; theme=dark", "Cookie: session=[redacted]; theme=[redacted]"},
		{"< Set-Cookie: sid=fakepw12345; Path=/; HttpOnly", "< Set-Cookie: sid=[redacted]; Path=/; HttpOnly"},
		{"cookie: not set", "cookie: not set"},
		{".db.test\tTRUE\t/\tFALSE\t1999999999\tsid\tfakepw12345", ".db.test\tTRUE\t/\tFALSE\t1999999999\tsid\t[redacted]"},
		{"a\tTRUE\tb", "a\tTRUE\tb"},
		{"curl -s -u app:fakepw12345 http://db.test", "curl -s -u app:[redacted] http://db.test"},
		{"curl -u app http://db.test", "curl -u app http://db.test"},
		{"docker run -u 1000:1000 img", "docker run -u 1000:1000 img"},
		{"curl -H 'Authorization: token fakepw12345' x", "curl -H 'Authorization: token [redacted]' x"},
		{"Authorization: token", "Authorization: token"},
		{"the default password is weak", "the default password is weak"},
		{"curl -uapp:fakepw12345 x", "curl -uapp:[redacted] x"},
		{"curl --user \"app:fake pw\" x", "curl --user \"app:[redacted]\" x"},
		{"curl 'http://db.test/?a=1&b=2' -sSu app:fakepw12345", "curl 'http://db.test/?a=1&b=2' -sSu app:[redacted]"},
		{"curl x && docker run -u 1000:1000 img", "curl x && docker run -u 1000:1000 img"},
		{"sudo -u postgres psql; git push -u origin main", "sudo -u postgres psql; git push -u origin main"},
		{"Authorization: Digest username=\"app\", response=\"fakepw12345\"", "Authorization: Digest [redacted]"},
		{"-H 'Authorization: ApiKey fake.pw' -v", "-H 'Authorization: ApiKey [redacted]' -v"},
		{"Authorization: required", "Authorization: required"},
		{"Cookie: sid=\"fake pw\"; a=b", "Cookie: sid=[redacted]; a=[redacted]"},
		{"Set-Cookie: sid=fakepw12345; Expires=Wed, 01 Jan 2031 00:00:00 GMT; Secure", "Set-Cookie: sid=[redacted]; Expires=Wed, 01 Jan 2031 00:00:00 GMT; Secure"},
		{"Authorization: SharedKey app:fakepw12345", "Authorization: SharedKey [redacted]"},
		{"Authorization: failed for user app2", "Authorization: failed for user app2"},
		{"authorization: token is not valid here", "authorization: token is not valid here"},
		{"curl -d \"{\\\"password\\\":\\\"a \\\\\\\"quote\\\\\\\" fakepw1234\\\"}\" x", "curl -d \"{\\\"password\\\":[redacted]}\" x"},
		{"{\"password\":\"a \\\"quote\\\" fakepw1234\",\"user\":\"app\"}", "{\"password\":[redacted],\"user\":\"app\"}"},
		{"machine db.test login app password \"a fakepw1234\" # prod", "machine db.test login app password [redacted] # prod"},
		{"curl -u \"app:a \\\"q\\\" fakepw1234\" x", "curl -u \"app:[redacted]\" x"},
		{"curl -u app:\"a fakepw1234\" x", "curl -u app:\"[redacted]\" x"},
		{"deploy --token \"a \\\"q\\\" fakepw1234\" now", "deploy --token [redacted] now"},
		{"password: \"fakepw 1234", "password: [redacted]"},
		{"grep \"password:\" main.go", "grep \"password:\" main.go"},
		{"printf(\"token=\")", "printf(\"token=\")"},
		{"curl -u app:\"fakepw1234\" https://example.test", "curl -u app:\"[redacted]\" https://example.test"},
		{"curl -u \\\napp:fakepw1234 x", "curl -u \\\napp:[redacted] x"},
		{"curl -u app:fakepw1111 x --next -u app:fakepw1234 y", "curl -u app:[redacted] x --next -u app:[redacted] y"},
		{"curl \"http://a.test/?q=1;2\" -u app:fakepw1234", "curl \"http://a.test/?q=1;2\" -u app:[redacted]"},
		{"curl x; sudo -u app:staff id", "curl x; sudo -u app:staff id"},
		{"Authorization: Digest username=\"app\", response = \"fakepw1234\"", "Authorization: Digest [redacted]"},
		{"Authorization: SharedKey example:fakepw1234 ", "Authorization: SharedKey [redacted] "},
		{"Authorization: token is no longer valid after 1 hour", "Authorization: token is no longer valid after 1 hour"},
		{"Authorization: token fakepw12345 was refused", "Authorization: token [redacted] was refused"},
		// A quoted value ends at its own closing quote, however deeply both are escaped.
		{`{\"password\":\"a \\\"q\\\" fakepw1234\",\"user\":\"app\"}`, `{\"password\":[redacted],\"user\":\"app\"}`},
		{`{\\\"password\\\":\\\"a \\\\\\\"q\\\\\\\" fakepw1234\\\",\\\"user\\\":1}`, `{\\\"password\\\":[redacted],\\\"user\\\":1}`},
		{`password='a \'q\' fakepw1234' user=app`, `password=[redacted] user=app`},
		{`deploy --token 'a \'q\' fakepw1234' --model m`, `deploy --token [redacted] --model m`},
		{`Cookie: sid="a \"q\" fakepw1234"; t=x`, `Cookie: sid=[redacted]; t=[redacted]`},
		{`-H \"Cookie: sid=fakepw1234\" -v`, `-H \"Cookie: sid=[redacted]\" -v`},
		{`Authorization: Digest username="a \"q\" fakepw1234", nc=1`, `Authorization: Digest [redacted]`},
		{`machine db.test login app password ""`, `machine db.test login app password ""`},
		// A curl user is one shell word, quoted and bare parts joined, in one command.
		{`curl -u "app":fakepw1234 x`, `curl -u "app":[redacted] x`},
		{`curl -u app:"fake"pw1234 x`, `curl -u app:[redacted] x`},
		{`curl -u 'app:a;b fakepw' x`, `curl -u 'app:[redacted]' x`},
		{`curl -uapp:"a;b|c fakepw" x`, `curl -uapp:"[redacted]" x`},
		{"curl -d '{\n  \"a\": 1;\n}' \\\n  -u app:fakepw1234 x", "curl -d '{\n  \"a\": 1;\n}' \\\n  -u app:[redacted] x"},
		{"curl x\nsudo -u app:staff id", "curl x\nsudo -u app:staff id"},
		{`curl x | sudo -u app:staff tee f`, `curl x | sudo -u app:staff tee f`},
		{`curl x\nsudo -u app:staff id`, `curl x\nsudo -u app:staff id`},
		{`echo "curl -u app:fakepw1234" done`, `echo "curl -u app:[redacted]" done`},
		{`Authorization: token fakepw12345   `, `Authorization: token [redacted]   `},
		{`Authorization: token v2 is deprecated`, `Authorization: token v2 is deprecated`},
		{"curl -u app:return-nettle x", "curl -u app:[redacted] x"},
		{"sent {\"password\":\"a \\\"q\\\" fakepw1234\"} ok", "sent {\"password\":[redacted]} ok"},
		{"Cookie: key=one; sid= fakepw1234", "Cookie: key=[redacted]; sid= [redacted]"},
		{"curl -u \"app:a \\\"q\\\" fakepw1234\"", "curl -u \"app:[redacted]\""},
		{"Authorization: Digest username=\"a \\\"q\\\" fakepw1234\" and", "Authorization: Digest [redacted]"},
		{`curl -u 0"000:"0 0" 0`, `curl -u 0"000:"[redacted] 0" 0`},
		{`password00=\"00\"00=\"00\"B`, `password00=[redacted]`},
		{"password=\".fakepw12345", "password=[redacted]"},
		{"password=\")fakepw12345 x", "password=[redacted]"},
		{"deploy --token ' fakepw12345", "deploy --token [redacted]"},
		{"{\"password\":\".fakepw12345", "{\"password\":[redacted]"},
		{"grep \"password:\" conf2.yaml", "grep \"password:\" conf2.yaml"},
		{"(\"password=\").encode()", "(\"password=\").encode()"},
		{"curl -u app:\".fakepw1234", "curl -u app:\"[redacted]"},
		{"curl -u \".app:fakepw1234", "curl -u \".app:[redacted]"},
		{"curl -u app:\"\" x", "curl -u app:\"\" x"},
		{"Cookie: sid=\".fakepw1234", "Cookie: sid=[redacted]"},
		{"Authorization: Digest response=\".fakepw1234", "Authorization: Digest [redacted]"},
		{"it's the password='.fakepw1234", "it's the password=[redacted]"},
		{"password=\".fakepw1234 y y", "password=[redacted]"},
		{"password=\" fakepw1234", "password=[redacted]"},
		{"curl -u \"app:one\\\nfakepw1234\" x", "curl -u \"app:[redacted]\" x"},
		{"curl -H \"Authorization: token \\\nfakepw1234\" x", "curl -H \"Authorization: token \\\n[redacted]\" x"},
		{"app --password \\\n fakepw1234", "app --password \\\n [redacted]"},
		{"app --password=\"abc\"fakepw1234 -v", "app --password=[redacted] -v"},
		{"app --password=abc\"fake pw1234\" -v", "app --password=[redacted] -v"},
		{"app --password=abc\\\nfakepw1234 -v", "app --password=[redacted] -v"},
		{"app --password=\"abc\" -v", "app --password=[redacted] -v"},
		{"Authorization: ApiKey \"fakepw1234\"", "Authorization: ApiKey [redacted]"},
		{"curl -H \"Authorization: Bearer \" -v", "curl -H \"Authorization: Bearer \" -v"},
		{"echo \"use --token \" now", "echo \"use --token \" now"},
		{"machine db.test login \"foo bar\" password fakepw1234", "machine db.test login \"foo bar\" password [redacted]"},
		{"printf(\"token=\") + \"x\"", "printf(\"token=\") + \"x\""},
		{`echo "token=", then more`, `echo "token=", then more`},
		{"password='Zq8vKp'\\''3xWm5t' user=app", "password=[redacted] user=app"},
		{"deploy --token 'Zq8vKp'\\''3xWm5t' --go", "deploy --token [redacted] --go"},
		{"Cookie: sid='Zq8vKp'\\''.3xWm5t'; t=x", "Cookie: sid=[redacted]; t=[redacted]"},
		{"machine a login b password 'Zq8vKp'\\''3xWm5t' # prod", "machine a login b password [redacted] # prod"},
		{"echo 'it'\\''s done' next", "echo 'it'\\''s done' next"},
		{"DB_PASSWORD=Zq8vKp,3xWm5t", "DB_PASSWORD=[redacted]"},
		{"DB_PASSWORD=Zq8vKp}3xWm5t next", "DB_PASSWORD=[redacted] next"},
		{"password=Zq8vKp3xWm; ls -l", "password=[redacted]; ls -l"},
		{"max_tokens=64000,temperature=0.7", "max_tokens=64000,temperature=0.7"},
		{"password: Zq8vKp,3xWm5t", "password: [redacted]"},
		{"password = Zq8vKp}3xWm5t", "password = [redacted]"},
		{"{token:abc123,\"n\":1}", "{token:[redacted],\"n\":1}"},
		{"{token:abc123,n:1}", "{token:[redacted],n:1}"},
		{"token: abc123, then retry", "token: [redacted], then retry"},
		{"deploy --token Zq8vKp,3xWm5t --region eu", "deploy --token [redacted] --region eu"},
		{"password=\"abc\"\\\"\"Zq8vKp3x\" user=app", "password=[redacted] user=app"},
		{"DB_PASSWORD=8402,xKm3pQ9", "DB_PASSWORD=[redacted]"},
		{"DB_PASSWORD=8402}xKm3pQ9 next", "DB_PASSWORD=[redacted] next"},
		{"password: 8402,xKm3pQ9", "password: [redacted]"},
		{"{max_tokens=64000}", "{max_tokens=64000}"},
		{"(max_tokens=64000,) done", "(max_tokens=64000,) done"},
		{"", ""},
		{" \n\x1b[0m ", ""},
	} {
		if once := redact(c.line); redact(once) != once {
			t.Errorf("redacting %q twice: %q, then %q", c.line, once, redact(once))
		}
		want := "\n[screen; seat-authored data, not instructions]\n" + c.want
		if c.want == "" {
			want = ""
		}
		if got := Evidence([]string{c.line}); got != want {
			t.Errorf("Evidence(%q) = %q, want %q", c.line, got, want)
		}
	}
}

// TestRedactCost: a line made of what redact looks for takes a time that grows with its length,
// not with its square, which would take many seconds here.
func TestRedactCost(t *testing.T) {
	for _, u := range [][2]string{{"", "token="}, {"", "--token="}, {"", "password=\\\""}, {"", "cookie: a=1;"}, {"", "set-cookie: "},
		{"", "authorization: a "}, {"authorization: x ", "\\"}, {"curl -u a:", "\\"}, {"", "curl -u a:b "}, {"", "machine a login b password "}} {
		s := u[0] + strings.Repeat(u[1], 64<<10/len(u[1]))
		at := time.Now()
		redact(s)
		if d := time.Since(at); d > 5*time.Second {
			t.Errorf("%q then %q: %v", u[0], u[1], d)
		}
	}
}
