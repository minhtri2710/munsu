package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
	"go.yaml.in/yaml/v3"
)

// killWatcher kills the rig's watcher by its proven identity, once one runs, and waits until
// the controller's next one is ready.
func (r *rig) killWatcher() {
	r.t.Helper()
	var id pane.Ident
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

// TestLocalLoop is the local loop with no plugins: a hand-in opens a round, the PASS
// reaches the lead, and stop holds unmerged work until its branch is merged into main. A
// watcher stopped mid-task leaves the seat running, and the watcher outlives the last task.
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
		seatIdent := func() pane.Ident {
			var id pane.Ident
			data, err := os.ReadFile(r.path("h", ".munsu", "tasks", "loop1", "seats", "soldier-1", "ident"))
			if err == nil {
				err = yaml.Unmarshal(data, &id)
			}
			if err != nil || id.PID <= 0 || id.Start.IsZero() {
				t.Fatalf("soldier-1's ident %q: %v", data, err)
			}
			return id
		}
		seat := seatIdent()
		if state(seat) != pane.Alive {
			t.Fatalf("soldier-1 pid %d is not alive before the stop\n%s", seat.PID, r.evidence())
		}
		first, err := watcher(r.home)
		if err == nil {
			err = syscall.Kill(first.PID, syscall.SIGTERM)
		}
		if err != nil {
			t.Fatal(err)
		}
		r.ready(first.PID)
		if now := seatIdent(); now != seat || state(seat) != pane.Alive {
			t.Fatalf("stopping watcher pid %d ended soldier-1 pid %d (ident now %+v)\n%s", first.PID, seat.PID, now, r.evidence())
		}
		if err := os.WriteFile(r.fake("loop1", "soldier-1", "release"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		r.waitFor("round 1 outcome", 2*time.Minute, func() bool { o, _ := r.outcome("loop1", 1); return o != "" })
		const branch = "munsu/loop1-soldier-1"
		o, sha := r.outcome("loop1", 1)
		if tip := r.git(r.repo, "rev-parse", branch); o != "PASS" || sha != tip {
			t.Fatalf("round 1 %s at %s, branch tip %s\n%s", o, sha, tip, r.evidence())
		}
		// The decide notice lands after the outcome, and each read acks what it prints.
		var inbox string
		r.waitFor("a lead notice naming "+sha, 30*time.Second, func() bool {
			inbox += r.must("inbox")
			return strings.Contains(inbox, sha)
		})
		wid, err := watcher(r.home)
		if err != nil {
			t.Fatal(err)
		}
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
		if done, _ := filepath.Glob(r.path("h", ".munsu", "tasks", ".done", "loop1.*")); len(done) != 1 {
			t.Fatalf("tasks/.done holds %v", done)
		}
		if out := r.git(r.repo, "branch", "--list", branch); out != "" {
			t.Fatalf("branch %s survived stop", branch)
		}
		after := time.Now()
		r.waitFor("a beat after the last stop from the same watcher", 45*time.Second, func() bool {
			var b struct {
				Ident pane.Ident
				Time  time.Time
			}
			data, err := os.ReadFile(r.path("h", ".munsu", "watch.beat"))
			return err == nil && yaml.Unmarshal(data, &b) == nil && b.Ident.PID == wid.PID && b.Time.After(after) && state(wid) == pane.Alive
		})
	})
}

// TestResumeMidWork kills a soldier mid-work, and the watcher with it. munsu start must
// resume the same session, which finishes the unfinished step and hands in a passing
// round. A respawn without resume is a new session that redoes step 1, and fails here.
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
		if err := os.WriteFile(r.fake("resume1", "soldier-1", "release"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		r.waitFor("round 1 outcome", 2*time.Minute, func() bool { o, _ := r.outcome("resume1", 1); return o != "" })

		lines := strings.Split(strings.TrimSpace(read(log)), "\n")
		s, _, _ := strings.Cut(lines[0], " ")
		var want []string
		for _, l := range []string{"start new", "step 1 begin", "step 1 rc=0", "step 2 begin",
			"start resume", "step 2 begin", "step 2 rc=0", "step 3 begin", "step 3 rc=0"} {
			want = append(want, s+" "+l)
		}
		o, sha := r.outcome("resume1", 1)
		if !slices.Equal(lines, want) || o != "PASS" {
			t.Fatalf("round 1 %s; soldier log:\n%s\nwant:\n%s\n%s", o, read(log), strings.Join(want, "\n"), r.evidence())
		}
		if got := r.git(r.repo, "show", sha+":part1.txt") + r.git(r.repo, "show", sha+":part2.txt"); got != "onetwo" {
			t.Fatalf("round sha %s holds %q", sha, got)
		}
	})
}

// TestDoorbellLadder: a seat that never acks its mail is rung four times, 90s apart, then the
// lead gets one undelivered notice. A seat that reads its mail is rung once. On tmux, a
// read-only client stays attached to deaf1's window throughout.
func TestDoorbellLadder(t *testing.T) {
	hosts(t, func(t *testing.T, r *rig) {
		for _, id := range []string{"deaf1", "hear1"} {
			r.must("start", id, "-m", "soldier: true")
			r.waitFor(id+"'s step done", time.Minute, func() bool { return strings.Contains(read(r.fake(id, "soldier-1", "log")), " step 1 rc=0") })
		}
		if err := os.WriteFile(r.fake("deaf1", "soldier-1", "deaf"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		attached := func() bool { return true }
		if r.host == "tmux" {
			c := exec.Command(r.path("bin", "tmux"), "-S", r.path(seatRel), "-C", "attach", "-r", "-t", r.paneOf("deaf1/soldier-1"))
			c.Env = r.env
			_, err := c.StdinPipe()
			if err == nil {
				err = c.Start()
			}
			if err != nil {
				t.Fatal(err)
			}
			pid := strconv.Itoa(c.Process.Pid)
			t.Cleanup(func() { c.Process.Signal(syscall.SIGTERM); c.Wait() })
			attached = func() bool {
				return slices.Contains(strings.Split(r.seats("list-clients", "-F", "#{client_pid} #{client_readonly}"), "\n"), pid+" 1")
			}
			r.waitFor("a read-only client on deaf1's window", 10*time.Second, attached)
		}
		r.must("send", "deaf1/soldier-1", "hello deaf1")
		r.must("send", "hear1/soldier-1", "hello hear1")
		var inbox string
		r.waitFor("the undelivered notice", 11*time.Minute, func() bool {
			inbox += r.must("inbox")
			return strings.Contains(inbox, "messages to deaf1/soldier-1 are undelivered: rung four times without an ack")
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
		// up to 150s and the notice on a pass 90s to 120s after ring 4 make 10m, a minute short of 11.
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
			r.write("repo/.munsu/"+f, body)
		}
		if err := os.Chmod(r.path("repo", ".munsu", "plugins", "fake", "run"), 0o755); err != nil {
			t.Fatal(err)
		}
		r.git(r.repo, "add", ".munsu")
		r.git(r.repo, "commit", "-qm", "plant .munsu")
		r.must("start", "plant1", "-m", strings.Join([]string{
			"soldier: test -x .munsu/plugins/fake/run && printf 'p\\n' > p.txt && git add p.txt && git commit -qm p && munsu done -m p",
			"reviewer: test -f .munsu/config.yaml && munsu done PASS -m ok",
		}, "\n"))
		r.waitFor("round 1 outcome", 2*time.Minute, func() bool { o, _ := r.outcome("plant1", 1); return o != "" })
		_, err := os.Lstat(planted)
		if o, _ := r.outcome("plant1", 1); o != "PASS" || err == nil || len(r.calls("done ")) != 1 {
			t.Fatalf("round 1 %s, planted exec ran %v, done calls %q\n%s", o, err == nil, r.calls("done "), r.evidence())
		}
	})
}
