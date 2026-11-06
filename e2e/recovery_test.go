package e2e

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/store"
	"go.yaml.in/yaml/v3"
)

// uuid reads task id's uuid from its task.yaml.
func (r *rig) uuid(id string) string {
	r.t.Helper()
	var tk struct{ UUID string }
	if err := yaml.Unmarshal([]byte(read(r.path("h", ".munsu", "tasks", id, "task.yaml"))), &tk); err != nil || tk.UUID == "" {
		r.t.Fatalf("task %s uuid %q: %v", id, tk.UUID, err)
	}
	return tk.UUID
}

// calls returns the fake plugin's logged calls that start with prefix.
func (r *rig) calls(prefix string) []string {
	var out []string
	for _, l := range strings.Split(read(r.path("h", ".munsu", "plugins", "calls.log")), "\n") {
		if strings.HasPrefix(l, prefix) {
			out = append(out, l)
		}
	}
	return out
}

// TestDoneReplay kills the watcher inside the done hook, after the plugin's work and
// before munsu records its result. The next watcher the controller runs re-delivers the same
// done event, with no lead call, and the round opens once.
func TestDoneReplay(t *testing.T) {
	hosts(t, func(t *testing.T, r *rig) {
		r.plugin()
		marker := r.path("h", ".munsu", "plugins", "fake", "kill-watcher-at-done")
		r.write("h/.munsu/plugins/fake/kill-watcher-at-done", "")
		r.must("start", "replay1", "-m", strings.Join([]string{
			"soldier: printf 'r\\n' > r.txt && git add r.txt && git commit -qm r && munsu done -m r",
			"reviewer: munsu done PASS -m ok",
		}, "\n"))
		uuid := r.uuid("replay1")
		r.waitFor("the watcher killed in the done hook", time.Minute, func() bool { _, err := os.Lstat(marker); return err != nil })
		r.waitFor("round 1 outcome", 2*time.Minute, func() bool { o, _ := r.outcome("replay1", 1); return o != "" })
		done := r.calls("done " + uuid + "/done/")
		opens := strings.Count(read(r.path("h", ".munsu", "tasks", "replay1", "round")), " open\n")
		if o, _ := r.outcome("replay1", 1); o != "PASS" || len(done) != 2 || done[0] != done[1] || opens != 1 {
			t.Fatalf("round 1 %s, opened %d times; done calls %q\n%s", o, opens, done, r.evidence())
		}
	})
}

// TestStopApplyRetry fails the stop apply once. The task still moves to tasks/.done with a
// pending-apply record, and the retry runs only the apply, with the same event id: through
// munsu stop, or through the watcher the controller runs after a crash.
func TestStopApplyRetry(t *testing.T) {
	hosts(t, func(t *testing.T, r *rig) {
		r.plugin()
		for _, tc := range []struct {
			name, id  string
			byWatcher bool
		}{
			{"munsu stop retries the apply", "apply1", false},
			{"a restarted watcher re-delivers the apply", "apply2", true},
		} {
			r.must("start", tc.id, "-m", "no steps")
			uuid := r.uuid(tc.id)
			r.write("h/.munsu/plugins/fake/fail.stop.once", "")
			if _, err := r.munsu("stop", tc.id, "--discard"); err == nil || !strings.Contains(err.Error(), "retry it with munsu stop "+tc.id) {
				t.Fatalf("%s: the failed apply: %v", tc.name, err)
			}
			pending, _ := filepath.Glob(r.path("h", ".munsu", "tasks", ".done", tc.id+".*", "pending-apply.yaml"))
			if len(pending) != 1 {
				t.Fatalf("%s: pending-apply records %v", tc.name, pending)
			}
			if tc.byWatcher {
				r.killWatcher()
			} else {
				r.must("stop", tc.id)
			}
			r.waitFor(tc.name, 30*time.Second, func() bool { _, err := os.Lstat(pending[0]); return err != nil })
			apply := r.calls("stop " + uuid + "/stop/apply ")
			if len(apply) != 2 || apply[0] != apply[1] {
				t.Fatalf("%s: stop calls %q", tc.name, r.calls("stop "+uuid))
			}
		}
	})
}

// TestEarlyExitEvidence: a harness that exits at once leaves its last line in the lead's exit
// notice on tmux, which keeps the dead pane until the watcher has read it; herdr closes the
// pane with its process, so there the notice comes without it. Either way the seat is not
// restarted and no pane is left.
func TestEarlyExitEvidence(t *testing.T) {
	hosts(t, func(t *testing.T, r *rig) {
		r.write("h/.munsu/layouts/dies.yaml", `name: dies
roles:
  soldier:  {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md, args: [--die, "unknown option --nope"]}
  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md}
`)
		// A seat with the soldier's args dies at once, so no live pass can be taken for them;
		// copies of the rig's passes stand in.
		h := store.Home{Root: r.path("h", ".munsu")}
		v, err := harness.LoadVerified(h)
		if err != nil {
			t.Fatal(err)
		}
		a, err := harness.Load("fake", h.Path("harnesses"))
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range slices.Clone(v.Rows) {
			row.Args = a.ArgsKey("", "", []string{"--die", "unknown option --nope"})
			if err := v.Record(h, row); err != nil {
				t.Fatal(err)
			}
		}
		r.must("start", "die1", "--layout", "dies", "-m", "soldier: true")
		// herdr closes a pane with its process, so munsu cannot tell the exit from a close.
		want := "seat die1/soldier-1 exited on its own"
		if r.host == "herdr" {
			want = "the pane of seat die1/soldier-1 is gone"
		}
		var inbox string
		r.waitFor("the exit notice", time.Minute, func() bool {
			inbox += r.must("inbox")
			return strings.Contains(inbox, want)
		})
		if r.host == "tmux" && !strings.Contains(inbox, "fake: unknown option --nope") {
			t.Fatalf("exit notice without the harness's last line:\n%s\n%s", inbox, r.evidence())
		}
		r.waitFor("the exited pane closed", 30*time.Second, func() bool { return r.paneOf("die1/soldier-1") == "" })
		if y := read(r.path("h", ".munsu", "tasks", "die1", "seats", "soldier-1", "seat.yaml")); !strings.Contains(y, "\ngen: 1\n") {
			t.Fatalf("the seat was restarted:\n%s", y)
		}
	})
}

// TestAttentionScrolled: a tmux seat shows a code, is answered in its pane and clears its
// screen, which tmux's scroll-on-clear pushes into the history, kept in last.txt. Markers match
// only the visible screen, so the one that goes on is unflagged and the lead told answered, and
// the one that exits gets exit, not attention. An idle seat's needs_input dialog, answered with no
// hook state written after it, is unflagged once it has been off the screen for ScreenClear, and
// the mail held while it showed rings once.
func TestAttentionScrolled(t *testing.T) {
	t.Parallel()
	present(t, "tmux")
	r := newRig(t, "tmux")
	seat := func(id, file string) string {
		return read(r.path("h", ".munsu", "tasks", id, "seats", "soldier-1", file))
	}
	for _, c := range [][3]string{{"scr1", "attn: ATTN trust this folder?", "trust_gate"}, {"scr2", "attn: ATTN trust this folder?", "trust_gate"}, {"scr3", "need: NEED approve the tool call?", "needs_input"}} {
		r.must("start", c[0], "-m", c[1]+"\nsoldier: true")
		r.waitFor(c[0]+" flagged", time.Minute, func() bool { return strings.Contains(seat(c[0], "seat.yaml"), "attention: "+c[2]) })
	}
	r.must("send", "scr3/soldier-1", "hello scr3")
	mail := r.path("h", ".munsu", "tasks", "scr3", "seats", "soldier-1", "inbox")
	r.waitFor("scr3's mail delivered", 30*time.Second, func() bool {
		ents, _ := os.ReadDir(mail)
		return slices.ContainsFunc(ents, func(d os.DirEntry) bool { return strings.Contains(read(filepath.Join(mail, d.Name())), "hello scr3") })
	})
	// The beat is written as each 30s pane pass is queued, not once it has run, so two beats after
	// the delivery span at least one 30s pane cycle, while the 1s doorbell steps hold the ring.
	beat := func() time.Time {
		var b struct{ Time time.Time }
		yaml.Unmarshal([]byte(read(r.path("h", ".munsu", "watch.beat"))), &b)
		return b.Time
	}
	for after, i := time.Now(), 0; i < 2; i++ {
		r.waitFor("beat "+strconv.Itoa(i+1)+" after scr3's mail", time.Minute, func() bool { return beat().After(after) })
		after = beat()
	}
	bells := func() int { return len(strings.Fields(read(r.fake("scr3", "soldier-1", "bells")))) }
	hook, err := os.Lstat(r.path("h", ".munsu", "tasks", "scr3", "seats", "soldier-1", "rw", "busy"))
	if err != nil || bells() != 0 {
		t.Fatalf("scr3 rung %d times while its dialog showed, hook state %v\n%s", bells(), err, r.evidence())
	}
	r.seats("send-keys", "-t", r.paneOf("scr1/soldier-1"), "ok", "Enter")
	r.seats("send-keys", "-t", r.paneOf("scr2/soldier-1"), "exit", "Enter")
	r.seats("send-keys", "-t", r.paneOf("scr3/soldier-1"), "ok", "Enter")
	answered := time.Now()
	r.waitFor("scr3 unflagged", 30*time.Second, func() bool { return !strings.Contains(seat("scr3", "seat.yaml"), "attention:") })
	t.Logf("scr3 unflagged %s after its answer", time.Since(answered).Round(time.Second))
	r.waitFor("scr3's held mail rung", time.Minute, func() bool { return bells() > 0 })
	var inbox string
	r.waitFor("the answered and exit notices", 2*time.Minute, func() bool {
		inbox += r.must("inbox")
		return strings.Contains(inbox, "seat scr1/soldier-1 went on past trust_gate") && strings.Contains(inbox, "seat scr2/soldier-1 exited on its own") && strings.Contains(inbox, "seat scr3/soldier-1 went on past needs_input")
	})
	// fake writes a hook state only once rung, after the date it logs for the bell.
	rung, _ := strconv.ParseInt(strings.Fields(read(r.fake("scr3", "soldier-1", "bells")))[0], 10, 64)
	if fi, err := os.Lstat(r.path("h", ".munsu", "tasks", "scr3", "seats", "soldier-1", "rw", "busy")); err != nil || !fi.ModTime().Equal(hook.ModTime()) && fi.ModTime().Unix() < rung || bells() != 1 || !strings.Contains(read(r.fake("scr3", "soldier-1", "inbox")), "hello scr3") {
		t.Fatalf("scr3: hook state written before its ring (%v), rung %d times\n%s", err, bells(), r.evidence())
	}
	if strings.Contains(inbox, "exited while") || strings.Contains(seat("scr1", "seat.yaml"), "attention:") || strings.Contains(seat("scr2", "seat.yaml"), "attention:") {
		t.Fatalf("a scrolled-off code still counts; lead inbox:\n%s\n%s", inbox, r.evidence())
	}
	for _, id := range []string{"scr1", "scr2"} {
		if l := seat(id, "last.txt"); !strings.Contains(l, "ATTN trust this folder?") {
			t.Fatalf("%s last.txt lost the scrolled-off code:\n%s", id, l)
		}
	}
}

// TestFleetRecovery kills a fleet mid-work: the watcher, the captain's pane and its child's
// soldier pane. munsu start on the fleet resumes the captain, then the child, each in its
// own session. The captain does not start the child again, the child's unfinished work
// passes, and its result reaches the captain.
func TestFleetRecovery(t *testing.T) {
	hosts(t, func(t *testing.T, r *rig) {
		r.write("h/.munsu/layouts/fleet.yaml", `name: fleet
standing: true
roles:
  captain: {harness: fake, count: 1, access: none, prompt: captain.md, reports_to: lead,
            can_start: true, can_manage: [review, restart, stop]}
children: {layouts: [solo], max: 4, depth: 1}
`)
		r.write("kid.md", strings.Join([]string{
			"soldier: printf 'one\\n' > part1.txt",
			`soldier: until [ -e "$FAKE_DIR/release" ]; do sleep 0.2; done`,
			"soldier: printf 'two\\n' > part2.txt && git add part1.txt part2.txt && git commit -qm parts && munsu done -m parts",
			"reviewer: munsu done PASS -m both",
		}, "\n")+"\n")
		r.must("start", "fleet1", "--layout", "fleet", "-m", "captain: munsu start kid1 --layout solo --brief "+r.path("kid.md"))
		captain, soldier := r.fake("fleet1", "captain-1", "log"), r.fake("kid1", "soldier-1", "log")
		r.waitFor("the child's step 2 under way", 2*time.Minute, func() bool { return strings.Contains(read(soldier), " step 2 begin") })

		r.killWatcher()
		for _, tag := range []string{"fleet1/captain-1", "kid1/soldier-1"} {
			r.closePane(tag)
		}

		r.must("start", "fleet1")
		r.waitFor("both restarts", time.Minute, func() bool {
			return strings.Count(read(captain), " start ") == 2 && strings.Count(read(soldier), " start ") == 2
		})
		if err := os.WriteFile(r.fake("kid1", "soldier-1", "release"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		r.waitFor("kid1 round 1 outcome", 2*time.Minute, func() bool { o, _ := r.outcome("kid1", 1); return o != "" })
		o, sha := r.outcome("kid1", 1)
		r.waitFor("the child's result in the captain's inbox", time.Minute, func() bool {
			return strings.Contains(read(r.fake("fleet1", "captain-1", "inbox")), sha)
		})
		for _, c := range []struct {
			log   string
			steps []string
		}{
			{captain, []string{"start new", "step 1 begin", "step 1 rc=0", "start resume"}},
			{soldier, []string{"start new", "step 1 begin", "step 1 rc=0", "step 2 begin",
				"start resume", "step 2 begin", "step 2 rc=0", "step 3 begin", "step 3 rc=0"}},
		} {
			lines := strings.Split(strings.TrimSpace(read(c.log)), "\n")
			s, _, _ := strings.Cut(lines[0], " ")
			var want []string
			for _, l := range c.steps {
				want = append(want, s+" "+l)
			}
			if !slices.Equal(lines, want) || o != "PASS" {
				t.Fatalf("kid1 round 1 %s; %s:\n%s\nwant:\n%s\n%s", o, c.log, read(c.log), strings.Join(want, "\n"), r.evidence())
			}
		}
	})
}
