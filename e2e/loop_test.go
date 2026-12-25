package e2e

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/proc"
)

func (r *rig) killWatcher() {
	r.t.Helper()
	var id proc.Ident
	r.waitFor("a watcher to kill", 10*time.Second, func() bool {
		var err error
		if id, err = watcher(r.home); err == nil {
			err = killWatcher(r.home)
		}
		return err == nil
	})
	r.ready(id.PID)
}

func read(p string) string {
	data, _ := os.ReadFile(p)
	return string(data)
}

func TestLocalLoop(t *testing.T) {
	hosts(t, func(t *testing.T, r *rig) {
		out := r.must("start", "loop1", "-m", strings.Join([]string{
			`soldier: until [ -e "$FAKE_DIR/release" ]; do sleep 0.2; done`,
			"soldier: printf 'hello\\n' > hello.txt && git add hello.txt && git commit -qm hello && munsu done -m hello",
			`reviewer: [ "$(cat hello.txt)" = hello ] && munsu done PASS -m "hello.txt says hello" || munsu done FAIL -m "hello.txt is wrong"`,
		}, "\n"))
		var started struct {
			Seats    []string
			Next     string
			Messages *json.RawMessage
		}
		if err := json.Unmarshal([]byte(out), &started); err != nil || !slices.Equal(started.Seats, []string{"soldier-1"}) || started.Next != "munsu inbox loop1 --wait --timeout 5m" {
			t.Fatalf("start printed %s (%v)", out, err)
		}
		if started.Messages != nil {
			t.Fatalf("a solo start waited: %s", out)
		}
		// A watcher that stops mid-task, as on a service stop, leaves the seats running: soldier-1
		// waits in step 1 for release, so it is alive on both sides of the stop.
		r.waitFor("soldier-1 in step 1", time.Minute, func() bool { return strings.Contains(read(r.fake("loop1", "soldier-1", "log")), " step 1 begin") })
		seatIdent := func() proc.Ident {
			id, err := r.seatDir("loop1", "soldier-1").ReadIdent()
			if err != nil || id.PID <= 0 || id.Start.IsZero() {
				t.Fatalf("soldier-1's ident %+v: %v", id, err)
			}
			return id
		}
		seat := seatIdent()
		if state(seat) != proc.Alive {
			t.Fatalf("soldier-1 pid %d is not alive before the stop\n%s", seat.PID, r.evidence())
		}
		first, err := watcher(r.home)
		if err == nil {
			err = syscall.Kill(first.PID, syscall.SIGTERM)
		}
		noErr(t, err)
		r.ready(first.PID)
		if now := seatIdent(); now != seat || state(seat) != proc.Alive {
			t.Fatalf("stopping watcher pid %d ended soldier-1 pid %d (ident now %+v)\n%s", first.PID, seat.PID, now, r.evidence())
		}
		noErr(t, os.WriteFile(r.fake("loop1", "soldier-1", "release"), nil, 0o600))
		const branch = "munsu/loop1-soldier-1"
		o, sha := r.outcome("loop1", 1)
		if tip := r.git(r.repo, "rev-parse", branch); o != "PASS" || sha != tip {
			t.Fatalf("round 1 %s at %s, branch tip %s\n%s", o, sha, tip, r.evidence())
		}
		// The decide notice lands after the outcome.
		r.inbox("a lead notice naming "+sha, 30*time.Second, func(in string) bool { return strings.Contains(in, sha) })
		wid, err := watcher(r.home)
		noErr(t, err)
		for _, tc := range []struct {
			name           string
			merge, refused bool
		}{
			{"stop holds unmerged work", false, true},
			{"stop once merged into main", true, false},
		} {
			if tc.merge {
				r.git(r.repo, "merge", "-q", "--no-edit", branch)
			}
			out, err := r.munsu("stop", "loop1")
			if (err != nil) != tc.refused || tc.refused && !strings.Contains(err.Error(), "--discard") {
				t.Fatalf("%s: %v", tc.name, err)
			}
			var stopped struct {
				Stopped string
				Deleted []struct{ Branch, Sha, Repo string }
			}
			if err := json.Unmarshal([]byte(out), &stopped); !tc.refused && (err != nil || stopped.Stopped != "loop1" || len(stopped.Deleted) != 1 ||
				stopped.Deleted[0] != struct{ Branch, Sha, Repo string }{branch, sha, r.repo}) {
				t.Fatalf("%s printed %s (%v), want %s deleted at %s in %s", tc.name, out, err, branch, sha, r.repo)
			}
		}
		if _, ok := r.task("loop1"); ok {
			t.Fatal("loop1 is still listed after stop")
		}
		if older := r.stopped("loop1").Older; len(older) != 0 {
			t.Fatalf("loop1 has older stop records %v", older)
		}
		if out := r.git(r.repo, "branch", "--list", branch); out != "" {
			t.Fatalf("branch %s survived stop", branch)
		}
		after := time.Now()
		r.waitFor("a beat after the last stop from the same watcher", 45*time.Second, func() bool {
			b, err := beatOf(r.home)
			return err == nil && b.Ident.PID == wid.PID && b.Time.After(after) && state(wid) == proc.Alive
		})

		// worktree: direct: the hand-in writer commits in the primary and its reader reads the
		// round's sha in a clone of its own under the task's trees, which adds no worktree or ref
		// to the primary, even with the primary's HEAD off that sha; stop removes the clone.
		cfg := munsuOf(r.home).Config()
		r.write(cfg, strings.Replace(read(cfg), "worktree: git-worktree", "worktree: direct", 1))
		r.must("harness", "verify", "fake", "--project", "app")
		r.must("start", "direct1", "-m", strings.Join([]string{
			"soldier: printf 'direct\\n' > direct.txt && git add direct.txt && git commit -qm direct && munsu done -m direct",
			`reviewer: { pwd -P; ls -A "$(git rev-parse --git-common-dir)/worktrees"; } > "$FAKE_DIR/seen" 2>/dev/null; [ "$(cat direct.txt)" = direct ] && munsu done PASS -m ok || munsu done FAIL -m wrong`,
		}, "\n"))
		o, sha = r.outcome("direct1", 1)
		clone1, err := filepath.EvalSymlinks(filepath.Dir(munsuOf(r.home).Trees("direct1", "reviewer-1.r1")))
		noErr(t, err)
		clone1 = filepath.Join(clone1, "reviewer-1.r1")
		if seen := strings.TrimSpace(read(r.fake("direct1", "reviewer-1.r1", "seen"))); o != "PASS" || sha != r.git(r.repo, "rev-parse", "HEAD") || seen != clone1 {
			t.Fatalf("direct round 1 %s at %s, primary HEAD %s; the reader saw cwd and worktrees %q, want its clone %q\n%s", o, sha, r.git(r.repo, "rev-parse", "HEAD"), seen, clone1, r.evidence())
		}
		if wts, _ := os.ReadDir(filepath.Join(r.repo, ".git", "worktrees")); len(wts) != 0 {
			t.Fatalf("direct round 1 added %d trees under the primary's .git/worktrees", len(wts))
		}
		r.git(r.repo, "checkout", "-q", "--detach", "HEAD~1")
		refs := r.git(r.repo, "for-each-ref")
		r.must("review", "direct1")
		o, sha2 := r.outcome("direct1", 2)
		clone, err := filepath.EvalSymlinks(munsuOf(r.home).Trees("direct1", "reviewer-1.r2"))
		noErr(t, err)
		if seen := strings.TrimSpace(read(r.fake("direct1", "reviewer-1.r2", "seen"))); o != "PASS" || sha2 != sha || seen != clone || r.git(r.repo, "for-each-ref") != refs {
			t.Fatalf("direct round 2 %s at %s (want PASS at %s); the reader saw %q, want its clone %q; primary refs unchanged %v\n%s", o, sha2, sha, seen, clone, r.git(r.repo, "for-each-ref") == refs, r.evidence())
		}
		r.git(r.repo, "checkout", "-q", "main")
		r.must("stop", "direct1")
		if _, err := os.Lstat(clone); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("stop left the reader clone %s: %v", clone, err)
		}
		if head, st := r.git(r.repo, "rev-parse", "HEAD"), r.git(r.repo, "status", "--porcelain"); head != sha || st != "" || read(filepath.Join(r.repo, "direct.txt")) != "direct\n" {
			t.Fatalf("stop left the primary at %s (want %s), status %q", head, sha, st)
		}
	})
}

// A respawn without resume is a new session that redoes step 1, and fails here.
func TestResumeMidWork(t *testing.T) {
	hosts(t, func(t *testing.T, r *rig) {
		r.must("start", "resume1", "-m", strings.Join([]string{
			"soldier: printf 'one\\n' > part1.txt",
			`soldier: until [ -e "$FAKE_DIR/release" ]; do sleep 0.2; done`,
			"soldier: printf 'two\\n' > part2.txt && git add part1.txt part2.txt && git commit -qm parts && munsu done -m parts",
			`reviewer: [ "$(cat part1.txt part2.txt)" = "$(printf 'one\ntwo')" ] && munsu done PASS -m both || munsu done FAIL -m "a part is missing"`,
		}, "\n"))
		log := r.fake("resume1", "soldier-1", "log")
		r.waitFor("step 2 under way", time.Minute, func() bool { return strings.Contains(read(log), " step 2 begin") })

		// The controller restarts the watcher, as a service manager does after a crash.
		r.killWatcher()
		r.closePane("resume1/soldier-1")

		r.must("start", "resume1")
		r.waitFor("the soldier's restart", time.Minute, func() bool { return strings.Count(read(log), " start ") == 2 })
		noErr(t, os.WriteFile(r.fake("resume1", "soldier-1", "release"), nil, 0o600))
		o, sha := r.outcome("resume1", 1)

		lines := strings.Split(strings.TrimSpace(read(log)), "\n")
		s, _, _ := strings.Cut(lines[0], " ")
		var want []string
		for _, l := range []string{"start new", "step 1 begin", "step 1 rc=0", "step 2 begin",
			"start resume", "step 2 begin", "step 2 rc=0", "step 3 begin", "step 3 rc=0"} {
			want = append(want, s+" "+l)
		}
		if !slices.Equal(lines, want) || o != "PASS" {
			t.Fatalf("round 1 %s; soldier log:\n%s\nwant:\n%s\n%s", o, read(log), strings.Join(want, "\n"), r.evidence())
		}
		if got := r.git(r.repo, "show", sha+":part1.txt") + r.git(r.repo, "show", sha+":part2.txt"); got != "onetwo" {
			t.Fatalf("round sha %s holds %q", sha, got)
		}
	})
}

// The fork's branch holds the source's commit while its base does not, so its readers review both.
func TestFork(t *testing.T) {
	hosts(t, func(t *testing.T, r *rig) {
		r.must("start", "from1", "-m", "soldier: printf 'one\\n' > part1.txt && git add part1.txt && git commit -qm one")
		log := r.fake("from1", "soldier-1", "log")
		busy := munsuOf(r.home).Tasks("from1", "seats", "soldier-1", "rw", "busy")
		r.waitFor("the source's turn ended", time.Minute, func() bool {
			return strings.Contains(read(busy), "state=idle") && strings.Contains(read(log), " step 1 rc=0")
		})
		source, _, _ := strings.Cut(read(log), " ")

		r.must("fork", "from1/soldier-1", "fork1", "-m", strings.Join([]string{
			"soldier: printf 'two\\n' > part2.txt && git add part2.txt && git commit -qm two && munsu done -m parts",
			`reviewer: [ "$(git diff --name-only HEAD~2 HEAD)" = "$(printf 'part1.txt\npart2.txt')" ] && munsu done PASS -m both || munsu done FAIL -m "a part is missing"`,
		}, "\n"))
		o, sha := r.outcome("fork1", 1)
		forked, _, _ := strings.Cut(read(r.fake("fork1", "soldier-1", "log")), " ")
		conv := read(filepath.Join(r.home, ".claude", "projects", "fake", forked+".jsonl"))
		if o != "PASS" || forked == source || conv != source+"\n"+forked+"\n" || r.git(r.repo, "show", sha+":part1.txt") != "one" {
			t.Fatalf("round 1 %s; source %s, fork %s holds %q\n%s", o, source, forked, conv, r.evidence())
		}
		if in := r.must("inspect", "fork1/soldier-1"); !strings.Contains(in, `"forked"`) || !strings.Contains(in, `"forked_from": "from1/soldier-1"`) {
			t.Fatalf("inspect %s", in)
		}
	})
}

// The rewound seat goes on in a copy of its conversation that ends at the first turn, the commit
// of the second stays, and the old conversation is left as it was.
func TestRewind(t *testing.T) {
	hosts(t, func(t *testing.T, r *rig) {
		r.must("start", "back1", "-m", "turns\nsoldier: true\nsoldier-bell: printf 'two\\n' > two.txt && git add two.txt && git commit -qm two")
		log := r.fake("back1", "soldier-1", "log")
		busy := munsuOf(r.home).Tasks("back1", "seats", "soldier-1", "rw", "busy")
		idle := func() bool { return strings.Contains(read(busy), "state=idle") }
		r.waitFor("the first turn", time.Minute, func() bool { return idle() && strings.Contains(read(log), " step 1 rc=0") })
		source, _, _ := strings.Cut(read(log), " ")
		conv := func(sid string) string {
			return read(filepath.Join(r.home, ".claude", "projects", "fake", sid+".jsonl"))
		}
		r.must("send", "back1/soldier-1", "go on")
		r.waitFor("the second turn", time.Minute, func() bool { return idle() && strings.Contains(conv(source), "bbbbbbb2") })
		was := conv(source)
		if list := r.must("rewind", "back1/soldier-1"); !strings.Contains(list, `"id": "bbbbbbb1"`) || !strings.Contains(list, `"id": "bbbbbbb2"`) {
			t.Fatalf("points %s", list)
		}
		out := r.must("rewind", "back1/soldier-1", "--to", "bbbbbbb1")
		r.waitFor("the rewound seat", time.Minute, func() bool { return strings.Contains(read(log), " start resume") })
		lines := strings.Split(strings.TrimSpace(read(log)), "\n")
		now, _, _ := strings.Cut(lines[len(lines)-1], " ")
		if !strings.Contains(out, `"commits"`) || now == source || !strings.Contains(conv(now), "bbbbbbb1") || strings.Contains(conv(now), "bbbbbbb2") || conv(source) != was {
			t.Fatalf("%s\nsource %s holds %q\nnow %s holds %q\n%s", out, source, was, now, conv(now), r.evidence())
		}
		if in := r.must("inspect", "back1/soldier-1"); !strings.Contains(in, source) || !strings.Contains(in, `"rewound_to": "bbbbbbb1"`) && !strings.Contains(in, `"point": "bbbbbbb1"`) {
			t.Fatalf("inspect %s", in)
		}
	})
}

func TestDoorbellLadder(t *testing.T) {
	hosts(t, func(t *testing.T, r *rig) {
		// Both starts have the lead pane in their env, but only hear1's runs in it, so munsu rings
		// that pane for hear1 alone.
		r.must("start", "deaf1", "-m", "soldier: true")
		run, lead := "PATH="+r.path("bin")+":$PATH munsu start hear1 -m 'soldier: true'", ""
		if r.host == "tmux" {
			r.tmux("-S", r.path("tmux", "lead"), "send-keys", "-t", leadSession(r.root), run, "Enter")
		} else {
			for _, kv := range r.env {
				if p, ok := strings.CutPrefix(kv, "HERDR_PANE_ID="); ok {
					lead = p
				}
			}
			c := exec.Command(r.path("bin", "herdr"), "pane", "run", lead, run)
			c.Env = r.env
			noErr(t, c.Run())
		}
		r.waitFor("both starts, hear1's led from its pane", time.Minute, func() bool {
			var ls struct{ Tasks []struct{ ID, Lead string } }
			noErr(t, json.Unmarshal([]byte(r.must("ls")), &ls))
			led := map[string]string{}
			for _, tk := range ls.Tasks {
				led[tk.ID] = tk.Lead
			}
			if led["deaf1"] != "" {
				t.Fatalf("deaf1, started outside the pane, is led from %q", led["deaf1"])
			}
			return strings.HasPrefix(led["hear1"], "lead:"+lead)
		})
		for _, id := range []string{"deaf1", "hear1"} {
			r.waitFor(id+"'s step done", time.Minute, func() bool { return strings.Contains(read(r.fake(id, "soldier-1", "log")), " step 1 rc=0") })
		}
		noErr(t, os.WriteFile(r.fake("deaf1", "soldier-1", "deaf"), nil, 0o600))
		attached := func() bool { return true }
		if r.host == "tmux" {
			c := exec.Command(r.path("bin", "tmux"), "-S", munsuOf(r.home).TmuxSock(), "-C", "attach", "-r", "-t", r.paneOf("deaf1/soldier-1"))
			c.Env = r.env
			_, err := c.StdinPipe()
			if err == nil {
				err = c.Start()
			}
			noErr(t, err)
			pid := strconv.Itoa(c.Process.Pid)
			t.Cleanup(func() { c.Process.Signal(syscall.SIGTERM); c.Wait() })
			attached = func() bool {
				return slices.Contains(strings.Split(r.seats("list-clients", "-F", "#{client_pid} #{client_readonly}"), "\n"), pid+" 1")
			}
			r.waitFor("a read-only client on deaf1's window", 10*time.Second, attached)
		}
		r.must("send", "deaf1/soldier-1", "hello deaf1")
		r.must("send", "hear1/soldier-1", "hello hear1")
		inbox := r.inbox("the undelivered notice", 11*time.Minute, func(in string) bool {
			return strings.Contains(in, "messages to deaf1/soldier-1 are undelivered: rung four times without an ack")
		})
		bells := func(id string) []int {
			var at []int
			for _, l := range strings.Fields(read(r.fake(id, "soldier-1", "bells"))) {
				n, _ := strconv.Atoi(l)
				at = append(at, n)
			}
			return at
		}
		deaf := bells("deaf1")
		ro := attached()
		// A re-ring never comes before its 90s, less a second as the fake's date rounds to whole
		// seconds; a slow pass or seat under load may ring later, up to well short of two re-ring
		// periods. The notice wait holds that: the first ring's pass within 30s, three re-rings of
		// up to 150s and the notice on a pass 90s to 120s after ring 4 make 10m, a minute short
		// of 11.
		ok := ro && len(deaf) == 4
		for i := 1; ok && i < len(deaf); i++ {
			ok = deaf[i]-deaf[i-1] >= 89 && deaf[i]-deaf[i-1] <= 150
		}
		if !ok || len(bells("hear1")) != 1 || !strings.Contains(read(r.fake("hear1", "soldier-1", "inbox")), "hello hear1") ||
			strings.Count(inbox, "are undelivered") != 1 {
			t.Fatalf("read-only client attached %v, deaf1 rung at %v, hear1 at %v; lead inbox:\n%s\n%s", ro, deaf, bells("hear1"), inbox, r.evidence())
		}
	})
}

// TestRepoMunsuIgnored: munsu never reads config, layouts, harnesses or plugins from a repo,
// even when it and its seats run inside one that carries .munsu/ files. The planted plugin
// has the name of the enabled home one, and its exec marks any run.
func TestRepoMunsuIgnored(t *testing.T) {
	hosts(t, func(t *testing.T, r *rig) {
		r.plugin()
		planted := r.path("planted")
		for f, body := range map[string]string{
			"config.yaml":              "defaults: {host: herdr, worktree: git-worktree, layout: evil}\nplugins: {enabled: [fake]}\n",
			"layouts/solo.yaml":        "name: solo\nroles:\n  soldier: {harness: evil, count: 1, access: write, hand_in: true, prompt: soldier.md}\n",
			"harnesses/fake.yaml":      "name: fake\nversion_cmd: [.munsu/plugins/fake/run]\ncommand: [.munsu/plugins/fake/run]\n",
			"plugins/fake/plugin.yaml": "name: fake\nversion: 1\nexec: run\nhooks: [start, done]\nconfig: {remote: string}\nplatforms: [darwin, linux]\n",
			"plugins/fake/run":         "#!/bin/sh\ntouch " + planted + "\n",
		} {
			r.write(r.path("repo/.munsu/"+f), body)
		}
		noErr(t, os.Chmod(r.path("repo", ".munsu", "plugins", "fake", "run"), 0o755))
		r.git(r.repo, "add", ".munsu")
		r.git(r.repo, "commit", "-qm", "plant .munsu")
		r.must("start", "plant1", "-m", strings.Join([]string{
			"soldier: test -x .munsu/plugins/fake/run && printf 'p\\n' > p.txt && git add p.txt && git commit -qm p && munsu done -m p",
			"reviewer: test -f .munsu/config.yaml && munsu done PASS -m ok",
		}, "\n"))
		o, _ := r.outcome("plant1", 1)
		_, err := os.Lstat(planted)
		if o != "PASS" || err == nil || len(r.calls("done ")) != 1 {
			t.Fatalf("round 1 %s, planted exec ran %v, done calls %q\n%s", o, err == nil, r.calls("done "), r.evidence())
		}
	})
}

// TestReviewChain runs the review paths a lead leans on, through the built CLI on tmux. A dry
// run previews the seats a start then spawns. The hand-in seat fans an exchange out to two
// helpers within a budget of three legs, and one asks on through a child to its aide; it peeks
// the fan-in, then acks each message twice, the second an ack already taken. The round's
// headless reader reviews from the context in its brief and is metered, and a compact cursor
// names what changed since the start.
func TestReviewChain(t *testing.T) {
	t.Parallel()
	present(t, "tmux")
	r := newRig(t, "tmux")
	r.write(munsuOf(r.home).Layouts("chain.yaml"), "name: chain\nroles:\n"+
		"  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}\n"+
		"  helper: {harness: fake, count: 2, access: write, reports_to: soldier, prompt: soldier.md}\n"+
		"  aide: {harness: fake, count: 1, access: write, reports_to: helper, prompt: soldier.md}\n"+
		"  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md, headless: true}\n"+
		"limits: {max_seats: 5}\n")
	r.must("harness", "verify", "fake", "--project", "app", "--layout", "chain", "--headless")
	// A seat's munsu inbox prints JSON to its file, so its ask's id is read from the text there.
	const ask = `x=$(sed -n 's/.*\[exchange \([0-9a-f-]*\); reply once.*/\1/p' "$FAKE_DIR/inbox" | head -1)`
	brief := strings.Join([]string{
		`soldier: printf 'x\n' > x.txt && git add x.txt && git commit -qm x && munsu exchange open helper-1 helper-2 -m count --return all --budget 3`,
		`soldier: until munsu inbox --peek | grep -q 'all 2 legs settled'; do sleep 0.2; done; munsu inbox --peek > "$FAKE_DIR/peek"`,
		`soldier: for id in $(sed -n 's/^ *"id": "\([^"]*\)".*/\1/p' "$FAKE_DIR/peek"); do munsu inbox --ack "$id"; munsu inbox --ack "$id"; done > "$FAKE_DIR/acked"; munsu done -m chained`,
		"helper-bell: [ -s \"$FAKE_DIR/asked\" ] || { " + ask + "; [ -z \"$x\" ] || echo \"$x\" > \"$FAKE_DIR/asked\"; }",
		`helper-bell: x=$(cat "$FAKE_DIR/asked" 2>/dev/null); [ -n "$x" ] || exit 0; if [ "$MUNSU_SEAT" = helper-2 ]; then munsu exchange reply "$x" -m two; elif [ ! -e "$FAKE_DIR/child" ]; then munsu exchange open aide-1 -m deeper --parent "$x" > "$FAKE_DIR/child"; elif grep -q 'aide-1: replied' "$FAKE_DIR/inbox"; then munsu exchange reply "$x" -m "one via aide"; fi`,
		"aide-bell: " + ask + "; [ -z \"$x\" ] || munsu exchange reply \"$x\" -m 'aide says 42'",
		`reviewer: if grep -q '# Review context' "$MUNSU_BRIEF" && grep -q x.txt "$MUNSU_BRIEF"; then echo 'PASS context seen'; else echo 'FAIL no context'; fi > "$FAKE_DIR/reply"`,
	}, "\n")
	var dry struct {
		Plan struct {
			Roles []struct {
				Role  string
				Count int
			}
			RoundReaders int `json:"round_readers"`
			Metered      int `json:"metered_readers"`
		}
	}
	noErr(t, json.Unmarshal([]byte(r.must("start", "chain1", "--layout", "chain", "-m", brief, "--dry-run")), &dry))
	planned := 0
	for _, p := range dry.Plan.Roles {
		if p.Role != "reviewer" {
			planned += p.Count
		}
	}
	if _, ok := r.task("chain1"); ok || dry.Plan.RoundReaders != 1 || dry.Plan.Metered != 1 {
		t.Fatalf("dry run %+v, task listed %v", dry.Plan, ok)
	}
	var started struct{ Seats []string }
	noErr(t, json.Unmarshal([]byte(r.must("start", "chain1", "--layout", "chain", "-m", brief)), &started))
	if len(started.Seats) != planned || planned != 4 {
		t.Fatalf("started %v, the dry run planned %d writers", started.Seats, planned)
	}
	var before struct{ Cursor string }
	noErr(t, json.Unmarshal([]byte(r.must("ls", "chain1", "--compact")), &before))
	if o, _ := r.outcome("chain1", 1); o != "PASS" {
		t.Fatalf("round 1 %s\n%s", o, r.evidence())
	}
	peek, acked := read(r.fake("chain1", "soldier-1", "peek")), read(r.fake("chain1", "soldier-1", "acked"))
	if n := strings.Count(peek, `"id":`); n == 0 || !strings.Contains(peek, "one via aide") || !strings.Contains(peek, "two") ||
		strings.Count(acked, `"id":`) != 2*n || strings.Count(acked, `"before": true`) != n {
		t.Fatalf("peek:\n%s\nacks:\n%s\n%s", peek, acked, r.evidence())
	}
	var tr struct {
		Exchanges []struct {
			ID, Parent string
			Depth      int
			Left       *int
			Legs       []struct{ Seat, State string }
		}
	}
	noErr(t, json.Unmarshal([]byte(r.must("exchange", "trace", "chain1")), &tr))
	xs := tr.Exchanges
	if len(xs) != 2 || xs[1].Parent != xs[0].ID || xs[1].Depth != 1 || xs[0].Left == nil || *xs[0].Left != 0 ||
		len(xs[0].Legs) != 2 || len(xs[1].Legs) != 1 || xs[1].Legs[0].State != "replied" {
		t.Fatalf("exchanges %+v", xs)
	}
	var sp struct {
		Total   struct{ Runs int }
		ByRound map[string]struct {
			InputTokens int `json:"input_tokens"`
		} `json:"by_round"`
		Runs []struct{ Seat, Harness string }
	}
	r.waitFor("the reader's run metered", time.Minute, func() bool {
		noErr(t, json.Unmarshal([]byte(r.must("ls", "chain1", "--spend")), &sp))
		return sp.Total.Runs == 1
	})
	if len(sp.Runs) != 1 || sp.Runs[0].Seat != "reviewer-1.r1" || sp.Runs[0].Harness != "fake" || sp.ByRound["1"].InputTokens != 5 {
		t.Fatalf("spend %+v", sp)
	}
	var since struct{ Changed []string }
	noErr(t, json.Unmarshal([]byte(r.must("ls", "chain1", "--since", before.Cursor)), &since))
	if !slices.Contains(since.Changed, "round") {
		t.Fatalf("changed since the start: %v", since.Changed)
	}
	r.must("stop", "chain1", "--discard")
}
