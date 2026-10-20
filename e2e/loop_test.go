package e2e

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
)

func read(p string) string {
	data, _ := os.ReadFile(p)
	return string(data)
}

// TestLocalLoop is the local loop with no plugins: a hand-in opens a round, the PASS
// reaches the lead, and stop holds unmerged work until its branch is merged into main.
func TestLocalLoop(t *testing.T) {
	hosts(t, func(t *testing.T, r *rig) {
		r.must("start", "loop1", "-m", strings.Join([]string{
			"soldier: printf 'hello\\n' > hello.txt && git add hello.txt && git commit -qm hello && munsu done -m hello",
			`reviewer: [ "$(cat hello.txt)" = hello ] && munsu done PASS -m "hello.txt says hello" || munsu done FAIL -m "hello.txt is wrong"`,
		}, "\n"))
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
			_, err := r.munsu("stop", "loop1")
			if (err != nil) != tc.refused || tc.refused && !strings.Contains(err.Error(), "--discard") {
				t.Fatalf("%s: %v", tc.name, err)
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

		// No munsu call runs until start, since a lead call would restart the watcher.
		var pid int
		r.waitFor("watch.pid", 10*time.Second, func() bool {
			pid, _ = strconv.Atoi(strings.TrimSpace(read(r.path("h", ".munsu", "watch.pid"))))
			return pid > 0
		})
		if id, err := pane.Probe(pid); err != nil || !strings.Contains(id.Program, r.root) {
			t.Fatalf("watch.pid %d is not this rig's watcher: %v %q", pid, err, id.Program)
		}
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		p := r.paneOf("resume1/soldier-1")
		if p == "" {
			t.Fatalf("no pane labelled resume1/soldier-1\n%s", r.evidence())
		}
		r.herdr(nil, "pane", "close", p)
		r.waitFor("the watcher and soldier gone", 10*time.Second, func() bool {
			_, err := pane.Probe(pid)
			return err != nil && r.paneOf("resume1/soldier-1") == ""
		})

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
