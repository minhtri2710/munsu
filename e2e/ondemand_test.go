package e2e

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// hwLayout is a layout whose writer and readers all run headless, in no pane: readers readers
// per round, and a hand-in that waits for munsu review when onDemand.
func hwLayout(name string, readers int, onDemand bool) string {
	return fmt.Sprintf("name: %s\nroles:\n"+
		"  soldier: {harness: fake, count: 1, access: write, hand_in: true, headless: true, worktree: git-worktree, prompt: soldier.md}\n"+
		"  reviewer: {harness: fake, count: %d, access: read, prompt: reviewer.md, headless: true}\n"+
		"limits: {max_seats: %d}\nreview_on_demand: %v\n", name, readers, readers+1, onDemand)
}

// viewer runs munsu view on tag off a terminal, its JSON lines into file out.
func (r *rig) viewer(tag, out string) *exec.Cmd {
	r.t.Helper()
	f, err := os.Create(out)
	noErr(r.t, err)
	c := exec.Command(r.path("bin", "munsu"), "view", tag)
	c.Env, c.Dir, c.Stdout, c.Stderr = r.env, r.repo, f, f
	noErr(r.t, c.Start())
	f.Close()
	r.t.Cleanup(func() { c.Process.Kill(); c.Wait() })
	return c
}

// unreviewed is task id's unreviewed hand-in as munsu ls shows it.
func (r *rig) unreviewed(id string) string {
	r.t.Helper()
	var ls struct{ Tasks []struct{ Unreviewed string } }
	noErr(r.t, json.Unmarshal([]byte(r.must("ls", id)), &ls))
	if len(ls.Tasks) != 1 {
		r.t.Fatalf("munsu ls %s: %+v", id, ls.Tasks)
	}
	return ls.Tasks[0].Unreviewed
}

// TestHeadlessOnDemand runs the single-writer flow with a headless writer through the built
// CLI: the writer runs in no pane and its hand-in waits unreviewed, never a PASS and never
// pushed, while two views follow it and one is killed with no effect; munsu review then opens a
// round on the handed-in sha after the writer ended, whose FAIL blocks the stop and the sha. A
// restart of the writer reads the FAIL from its inbox and hands a fix in, a new sha, whose fresh
// round fails on a nit until the lead dismisses it, and the passed sha merges and stops the task
// with no commit lost.
func TestHeadlessOnDemand(t *testing.T) {
	t.Parallel()
	present(t, "tmux")
	r := newRig(t, "tmux")
	r.write(munsuOf(r.home).Layouts("hw.yaml"), hwLayout("hw", 1, true))
	r.must("harness", "verify", "fake", "--project", "app", "--layout", "hw", "--headless")
	brief := strings.Join([]string{
		"soldier: if [ -e hw.txt ]; then munsu inbox | grep -q 'lacks a test' && printf 't\\n' > hw_test.txt && git add hw_test.txt && git commit -qm test && munsu done -m test; " +
			"else printf 'hw\\n' > hw.txt && git add hw.txt && git commit -qm hw && munsu done -m hw; fi",
		`reviewer: if [ -e hw_test.txt ]; then echo 'FAIL rename hw_test.txt'; else echo 'FAIL hw.txt lacks a test'; fi > "$FAKE_DIR/reply"`,
	}, "\n")
	var started struct{ Seats []string }
	noErr(t, json.Unmarshal([]byte(r.must("start", "hw1", "--layout", "hw", "-m", brief)), &started))
	killed := r.viewer("hw1/soldier-1", r.path("view-killed"))
	follow := r.viewer("hw1/soldier-1", r.path("view-follow"))
	in := r.inbox("the unreviewed hand-in notice", 2*time.Minute, func(in string) bool { return strings.Contains(in, "unreviewed") })
	sha := r.unreviewed("hw1")
	tk, _ := r.task("hw1")
	// No seat runs in a pane: the seats' tmux server, which verify's pane seats used, runs none.
	lp := exec.Command(r.path("bin", "tmux"), "-S", munsuOf(r.home).TmuxSock(), "list-panes", "-a", "-F", "#{@munsu_seat}")
	lp.Env = r.env
	panes, _ := lp.CombinedOutput()
	if !slices.Equal(started.Seats, []string{"soldier-1"}) || len(sha) != 40 || len(tk.Rounds) != 0 || strings.Contains(string(panes), "soldier") ||
		!strings.Contains(in, "munsu review hw1") || strings.Contains(in, "PASS") {
		t.Fatalf("seats %v, unreviewed %q, rounds %+v, panes %q, inbox:\n%s\n%s", started.Seats, sha, tk.Rounds, panes, in, r.evidence())
	}
	// No round passed it: stop keeps its branch, and nothing reached the remote.
	if _, err := r.munsu("stop", "hw1"); err == nil || !strings.Contains(err.Error(), "no round passed") ||
		r.git(r.root, "--git-dir", "remote.git", "for-each-ref", "refs/heads/munsu") != "" {
		t.Fatalf("stop of an unreviewed hand-in: %v\n%s", err, r.evidence())
	}
	noErr(t, killed.Process.Kill())
	killed.Wait()
	r.waitFor("the writer's run to end", time.Minute, func() bool {
		tk, _ := r.task("hw1")
		return len(tk.Seats) == 1 && tk.Seats[0].State == "dead"
	})
	r.must("review", "hw1")
	if o, rsha := r.outcome("hw1", 1); o != "FAIL" || rsha != sha {
		t.Fatalf("round 1 %s on %s, handed in %s\n%s", o, rsha, sha, r.evidence())
	}
	if _, err := r.munsu("stop", "hw1"); err == nil {
		t.Fatalf("stop after a FAIL went through\n%s", r.evidence())
	}
	if _, err := r.munsu("review", "hw1"); err == nil || !strings.Contains(err.Error(), "ended FAIL on "+sha) {
		t.Fatalf("a review of the failed sha again: %v", err)
	}
	r.must("restart", "hw1/soldier-1")
	r.waitFor("the fix's hand-in", 2*time.Minute, func() bool { return r.unreviewed("hw1") != "" })
	fix := r.unreviewed("hw1")
	r.waitFor("the fixing run to end", time.Minute, func() bool {
		tk, _ := r.task("hw1")
		i := slices.IndexFunc(tk.Seats, func(s struct{ Name, State, Attention string }) bool { return s.Name == "soldier-1" })
		return i >= 0 && tk.Seats[i].State == "dead"
	})
	r.must("review", "hw1")
	if o, rsha := r.outcome("hw1", 2); o != "FAIL" || rsha != fix || fix == sha || r.git(r.repo, "merge-base", "--is-ancestor", sha, fix) != "" {
		t.Fatalf("round 2 %s on %s, fix %s on %s\n%s", o, rsha, fix, sha, r.evidence())
	}
	if _, err := r.munsu("dismiss", "hw1/reviewer-1.r1", "--sha", sha, "-m", "stale"); err == nil || !strings.Contains(err.Error(), "not its latest") {
		t.Fatalf("a dismissal of the superseded round: %v", err)
	}
	r.must("dismiss", "hw1/reviewer-1.r2", "--sha", fix, "-m", "the name is the brief's")
	if o, _ := r.outcome("hw1", 2); o != "PASS" || r.unreviewed("hw1") != "" {
		t.Fatalf("round 2 %s after the dismissal, unreviewed %q", o, r.unreviewed("hw1"))
	}
	sha = fix
	var sp struct{ Total struct{ Runs int } }
	noErr(t, json.Unmarshal([]byte(r.must("ls", "hw1", "--spend")), &sp))
	r.git(r.repo, "merge", "-q", "--ff-only", sha)
	r.must("stop", "hw1")
	done := make(chan error, 1)
	go func() { done <- follow.Wait() }()
	select {
	case err := <-done:
		if v := read(r.path("view-follow")); err != nil || sp.Total.Runs != 4 || !strings.Contains(v, "stopped, so the view ends") || !strings.Contains(v, "run 2") {
			t.Fatalf("view exit %v, runs %d, view:\n%s", err, sp.Total.Runs, v)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("the view did not end with its task:\n%s", read(r.path("view-follow")))
	}
	if head := r.git(r.repo, "rev-parse", "main"); head != sha {
		t.Fatalf("main at %s, passed %s", head, sha)
	}
}

// BenchmarkReviewModes runs one fixture task per op, a headless writer's one commit, in three
// layouts: the single writer whose hand-in ends the op unreviewed, and one and three headless
// readers that each hand-in's round runs. It reports per op the model runs (fake starts), the
// seats, the bytes of the prompts the seats read and of the lead's commands and outputs, and
// the CPU a munsu view of the writer took, a cost no model shares. The fake's tokens and price
// are fixed, so it says nothing of billing or model quality.
func BenchmarkReviewModes(b *testing.B) {
	present(b, "tmux")
	for _, mode := range []struct {
		name     string
		readers  int
		onDemand bool
	}{{"writer", 1, true}, {"reviewer", 1, false}, {"reviewers-3", 3, false}} {
		b.Run(mode.name, func(b *testing.B) {
			r := newRig(b, "tmux")
			r.write(munsuOf(r.home).Layouts("bm.yaml"), hwLayout("bm", mode.readers, mode.onDemand))
			r.must("harness", "verify", "fake", "--project", "app", "--layout", "bm", "--headless")
			var runs, seats, prompt, lead int
			var view time.Duration
			n := 0
			for b.Loop() {
				n++
				id := fmt.Sprintf("bm%d", n)
				brief := "soldier: printf '" + id + "\\n' > " + id + ".txt && git add " + id + ".txt && git commit -qm " + id + " && munsu done -m " + id
				cmds := [][]string{{"start", id, "--layout", "bm", "-m", brief}}
				out := r.must(cmds[0]...)
				v := r.viewer(id+"/soldier-1", r.path("view-"+id))
				r.waitFor(id+"'s outcome", 2*time.Minute, func() bool {
					o := r.must("inbox")
					out += o
					cmds = append(cmds, []string{"inbox"})
					return strings.Contains(o, "unreviewed") || strings.Contains(o, "PASS")
				})
				cmds = append(cmds, []string{"stop", id, "--discard"})
				out += r.must(cmds[len(cmds)-1]...)
				noErr(b, v.Wait())
				view += v.ProcessState.UserTime() + v.ProcessState.SystemTime()
				for _, c := range cmds {
					lead += len("munsu " + strings.Join(c, " "))
				}
				lead += len(out)
				rec := r.stopped(id).Stopped.Path
				logs, _ := filepath.Glob(filepath.Join(rec, "seats", "*", "cfg", "log"))
				for _, l := range logs {
					runs += strings.Count(read(l), " start ")
				}
				seats += len(logs)
				// Each seat reads the task's brief, or its own, and its role.
				for _, l := range logs {
					seat := filepath.Dir(filepath.Dir(l))
					role := strings.SplitN(filepath.Base(seat), "-", 2)[0]
					prompt += len(cmp.Or(read(filepath.Join(seat, "brief.md")), read(filepath.Join(rec, "brief.md")))) + len(read(filepath.Join(rec, "roles", role+".md")))
				}
			}
			for name, v := range map[string]float64{"model-runs": float64(runs), "seats": float64(seats), "prompt-bytes": float64(prompt), "lead-bytes": float64(lead), "view-cpu-ms": float64(view.Milliseconds())} {
				b.ReportMetric(v/float64(n), name+"/op")
			}
		})
	}
}
