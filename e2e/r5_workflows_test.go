package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/proc"
)

// mcpCall executes a single JSON-RPC 2.0 tools/call against munsu mcp serve and returns the
// unwrapped text payload from result.content[0].text along with whether result.isError was set.
func (r *rig) mcpCall(extraEnv []string, tool string, argsJSON string) (string, bool) {
	r.t.Helper()
	if argsJSON == "" {
		argsJSON = "{}"
	}
	req := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tool, argsJSON)
	lines, stderr, err := r.mcpExchange(extraEnv, nil, req)
	if err != nil || len(lines) != 1 {
		r.t.Fatalf("mcp %s failed: err=%v lines=%v stderr=%s", tool, err, lines, stderr)
	}
	var resp struct {
		Result *struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &resp); err != nil {
		r.t.Fatalf("decode mcp %s response %q: %v", tool, lines[0], err)
	}
	if resp.Error != nil {
		r.t.Fatalf("mcp %s rpc error: %+v", tool, resp.Error)
	}
	if resp.Result == nil || len(resp.Result.Content) == 0 {
		r.t.Fatalf("mcp %s empty result: %s", tool, lines[0])
	}
	return resp.Result.Content[0].Text, resp.Result.IsError
}

// mcpInboxWait polls the lead's MCP munsu_inbox until ok matches the accumulated text.
func (r *rig) mcpInboxWait(what string, d time.Duration, id string, ok func(string) bool) string {
	r.t.Helper()
	var acc strings.Builder
	args := "{}"
	if id != "" {
		args = fmt.Sprintf(`{"id":%q}`, id)
	}
	r.waitFor(what, d, func() bool {
		text, isErr := r.mcpCall(nil, "munsu_inbox", args)
		if isErr {
			r.t.Fatalf("mcp munsu_inbox error: %s", text)
		}
		acc.WriteString(text)
		acc.WriteByte('\n')
		return ok(acc.String())
	})
	return acc.String()
}

// dashSession wraps a live munsu dashboard running under script(1) on its own PTY.
type dashSession struct {
	cmd    *exec.Cmd
	keys   *os.File
	screen *os.File
	pty    string
	dash   proc.Ident
	exited chan error
}

// startDashboard launches munsu dashboard in a script(1) PTY and waits until it renders wantText.
// Cleanup kills both script and munsu if still alive.
func (r *rig) startDashboard(tag, wantText string) *dashSession {
	r.t.Helper()
	pidFile := r.path("dash-" + tag + ".pid")
	ptyFile := r.path("dash-" + tag + ".pty")
	c := script("stty cols 120 rows 40; echo $$ > " + shq(pidFile) + "; exec " + shq(r.path("bin", "munsu")) + " dashboard")
	c.Env, c.Dir = r.env, r.repo
	in, keys, err := os.Pipe()
	noErr(r.t, err)
	screen, err := os.Create(ptyFile)
	noErr(r.t, err)
	c.Stdin, c.Stdout, c.Stderr = in, screen, screen

	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	r.t.Cleanup(func() { signal.Stop(hup) })

	noErr(r.t, c.Start())
	in.Close()
	exited := make(chan error, 1)
	go func() { exited <- c.Wait() }()

	ds := &dashSession{cmd: c, keys: keys, screen: screen, pty: ptyFile, exited: exited}
	r.t.Cleanup(func() {
		keys.Close()
		screen.Close()
		if c.Process != nil {
			_ = c.Process.Kill()
		}
		if ds.dash.PID > 0 && state(ds.dash) == proc.Alive {
			_ = syscall.Kill(ds.dash.PID, syscall.SIGKILL)
		}
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
		}
	})

	r.waitFor("dashboard "+tag+" showing "+wantText, 15*time.Second, func() bool {
		data, _ := os.ReadFile(ptyFile)
		return bytes.Contains(data, []byte(wantText))
	})
	r.waitFor("dashboard "+tag+" pid recorded", 5*time.Second, func() bool {
		data, _ := os.ReadFile(pidFile)
		pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
		if pid <= 0 {
			return false
		}
		id, err := proc.Probe(pid)
		if err != nil {
			return false
		}
		ds.dash = id
		return true
	})
	return ds
}

// close sends 'q' (or kills script if hangup is true) and waits for munsu dashboard to exit cleanly.
func (ds *dashSession) close(t testing.TB, hangup bool) {
	t.Helper()
	if hangup {
		_ = ds.cmd.Process.Kill()
	} else {
		_, _ = ds.keys.WriteString("q")
	}
	if !notAlive(ds.dash, 10*time.Second) {
		t.Fatalf("munsu dashboard pid %d did not exit within 10s (hangup=%v)", ds.dash.PID, hangup)
	}
	select {
	case <-ds.exited:
	case <-time.After(10 * time.Second):
		_ = ds.cmd.Process.Kill()
		<-ds.exited
	}
	_ = ds.keys.Close()
	_ = ds.screen.Close()
}

// stopViewer sends SIGTERM (or SIGKILL) to a munsu view process and waits for it to exit.
func stopViewer(t testing.TB, c *exec.Cmd) {
	t.Helper()
	if c == nil || c.Process == nil {
		return
	}
	_ = c.Process.Signal(syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = c.Process.Kill()
		<-done
	}
}

func TestR5ViewerIndependentWorkflows(t *testing.T) {
	t.Parallel()
	present(t, "tmux")

	// 1. Default built-in "writer" layout (no defaults.layout set), writer self-review refusals
	// over CLI and MCP, munsu stop refusal on unreviewed hand-in, and explicit --layout solo
	// preserving automatic round 1 on hand-in.
	t.Run("DefaultWriterNoSelfReviewAndExplicitLayouts", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, "tmux")

		// Omit defaults.layout so munsu start resolves to built-in "writer" (review_on_demand: true).
		// Built-in writer omits harness on its roles, so defaults.roles assigns fake.
		r.write(munsuOf(r.home).Config(), fmt.Sprintf(`defaults:
  host: tmux
  worktree: git-worktree
  roles:
    soldier: {harness: fake}
    reviewer: {harness: fake}
labels: {lead: general}
projects:
  app: {path: %s, plugin_keys: {fake: {remote: %s}}}
`, r.repo, r.path("remote.git")))

		r.must("harness", "verify", "fake", "--project", "app")

		// Start without --layout: dry-run and real start must resolve to built-in "writer" (review_on_demand: true).
		wBrief := strings.Join([]string{
			`soldier: printf 'draft-v1\n' > draft.txt && git add draft.txt && git commit -qm draft1`,
			`soldier: until [ -e "$FAKE_DIR/handin" ]; do sleep 0.2; done`,
			`soldier: munsu done -m "draft v1 ready"`,
			`reviewer: munsu done PASS -m "reviewed"`,
		}, "\n")
		var wDry struct {
			Layout string `json:"layout"`
			Plan   struct {
				OnDemand bool `json:"review_on_demand"`
			} `json:"plan"`
		}
		noErr(t, json.Unmarshal([]byte(r.must("start", "wdef1", "-m", wBrief, "--dry-run")), &wDry))
		if wDry.Layout != "writer" || !wDry.Plan.OnDemand {
			t.Fatalf("default dry-run = %+v, want layout=writer review_on_demand=true", wDry)
		}
		var wStarted struct {
			Layout string   `json:"layout"`
			Seats  []string `json:"seats"`
		}
		noErr(t, json.Unmarshal([]byte(r.must("start", "wdef1", "-m", wBrief)), &wStarted))
		if wStarted.Layout != "writer" || !slices.Equal(wStarted.Seats, []string{"soldier-1"}) {
			t.Fatalf("default start = %+v, want layout=writer seats=[soldier-1]", wStarted)
		}

		// Wait until soldier-1 has committed draft.txt and is waiting to hand in.
		r.waitFor("wdef1/soldier-1 committed draft.txt", 30*time.Second, func() bool {
			return r.git(r.repo, "rev-parse", "munsu/wdef1-soldier-1") != r.git(r.repo, "rev-parse", "main")
		})

		// Writer self-review CLI refusal: munsu done PASS must be refused.
		_, stderr, err := r.munsuAsSeat("wdef1", "soldier-1", "done", "PASS", "-m", "self approve")
		assertRefused(t, "writer CLI self-review (munsu done PASS)", err, stderr, "verdict")

		// Writer self-review MCP refusals: tools/list omits munsu_review & munsu_dismiss;
		// calling munsu_review returns a scope error.
		writerEnv := []string{"MUNSU_TASK=wdef1", "MUNSU_SEAT=soldier-1"}
		mcpLines, mcpStderr, err := r.mcpExchange(writerEnv, nil,
			`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"munsu_review","arguments":{"id":"wdef1"}}}`,
		)
		if err != nil || len(mcpLines) != 2 {
			t.Fatalf("writer MCP exchange failed: err=%v lines=%v stderr=%s", err, mcpLines, mcpStderr)
		}
		if strings.Contains(mcpLines[0], "munsu_review") || strings.Contains(mcpLines[0], "munsu_dismiss") || !strings.Contains(mcpLines[0], "munsu_done") {
			t.Fatalf("writer tools/list = %s, want munsu_done present and munsu_review/munsu_dismiss absent", mcpLines[0])
		}
		if !strings.Contains(mcpLines[1], `"error":`) || !strings.Contains(mcpLines[1], "not in a writer's scope") {
			t.Fatalf("writer MCP munsu_review not refused: %s", mcpLines[1])
		}

		// Release writer to hand in via munsu done -m.
		noErr(t, os.WriteFile(r.fake("wdef1", "soldier-1", "handin"), nil, 0o600))
		in := r.inbox("wdef1 unreviewed hand-in notice", time.Minute, func(in string) bool {
			return strings.Contains(in, "wdef1") && strings.Contains(in, "unreviewed")
		})
		sha := r.unreviewed("wdef1")
		tk, ok := r.task("wdef1")
		if !ok || len(sha) != 40 || len(tk.Rounds) != 0 || strings.Contains(in, "PASS") {
			t.Fatalf("wdef1 after hand-in: ok=%v unreviewed=%q rounds=%+v inbox=%s", ok, sha, tk.Rounds, in)
		}

		// munsu stop without --discard must refuse to treat an unreviewed hand-in as passed.
		_, err = r.munsu("stop", "wdef1")
		assertRefused(t, "stop unreviewed hand-in without --discard", err, "", "no round passed", "--discard")
		if _, ok := r.task("wdef1"); !ok {
			t.Fatal("wdef1 disappeared after refused stop")
		}
		if got := r.git(r.repo, "rev-parse", "munsu/wdef1-soldier-1"); got != sha {
			t.Fatalf("munsu/wdef1-soldier-1 = %s after refused stop, want %s", got, sha)
		}

		// Cleanly discard wdef1 after verifying stop refusal.
		r.must("stop", "wdef1", "--discard")

		// Explicit --layout solo on a second task must preserve auto-opening round 1 on hand-in.
		soloBrief := strings.Join([]string{
			`soldier: printf 'solo-ok\n' > solo.txt && git add solo.txt && git commit -qm solo1 && munsu done -m "solo hand-in"`,
			`reviewer: [ "$(cat solo.txt)" = "solo-ok" ] && munsu done PASS -m "solo verified" || munsu done FAIL -m "missing solo.txt"`,
		}, "\n")
		var soloDry struct {
			Layout string `json:"layout"`
			Plan   struct {
				OnDemand bool `json:"review_on_demand"`
			} `json:"plan"`
		}
		noErr(t, json.Unmarshal([]byte(r.must("start", "solo1", "--layout", "solo", "-m", soloBrief, "--dry-run")), &soloDry))
		if soloDry.Layout != "solo" || soloDry.Plan.OnDemand {
			t.Fatalf("solo dry-run = %+v, want layout=solo review_on_demand=false", soloDry)
		}
		var soloStarted struct {
			Layout string `json:"layout"`
		}
		noErr(t, json.Unmarshal([]byte(r.must("start", "solo1", "--layout", "solo", "-m", soloBrief)), &soloStarted))
		if soloStarted.Layout != "solo" {
			t.Fatalf("solo start = %+v, want layout=solo", soloStarted)
		}

		// Without calling munsu review, round 1 opens automatically and reaches PASS.
		o, soloSHA := r.outcome("solo1", 1)
		if o != "PASS" || len(soloSHA) != 40 {
			t.Fatalf("solo1 round 1 = (%s, %s), want PASS", o, soloSHA)
		}
		r.git(r.repo, "merge", "-q", "--ff-only", soloSHA)
		r.must("stop", "solo1")
		if head := r.git(r.repo, "rev-parse", "main"); head != soloSHA {
			t.Fatalf("main at %s after solo1 merge, want %s", head, soloSHA)
		}
	})

	// 2. Headless full repair loop across CLI, MCP, and local Git with dashboard/view churn.
	t.Run("HeadlessFullRepairLoopViaCLIAndMCPWithViewerChurn", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, "tmux")

		r.write(munsuOf(r.home).Layouts("r5hl.yaml"), hwLayout("r5hl", 1, true))
		r.must("harness", "verify", "fake", "--project", "app", "--layout", "r5hl", "--headless")

		// Writer turn 1 commits value=1 and hands in via MCP munsu_done.
		// Writer turn 2 (after restart) reads routed FAIL from its inbox, commits value=2 on top of SHA1, and hands in via MCP munsu_done.
		// Reviewer inspects val.txt: value=1 -> FAIL with FINDING F1; value=2 -> PASS.
		mcpDone1 := `printf '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"munsu_done","arguments":{"message":"v1 hand-in"}}}\n' | munsu mcp serve > "$FAKE_DIR/mcp_done1" 2>&1`
		mcpDone2 := `printf '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"munsu_done","arguments":{"message":"v2 fix hand-in"}}}\n' | munsu mcp serve > "$FAKE_DIR/mcp_done2" 2>&1`
		brief := strings.Join([]string{
			`soldier: if [ -e val.txt ]; then munsu inbox > "$FAKE_DIR/soldier_inbox2" && grep -q 'FINDING F1: expected value 2' "$FAKE_DIR/soldier_inbox2" && printf '2\n' > val.txt && git add val.txt && git commit -qm v2 && ` + mcpDone2 + `; else printf '1\n' > val.txt && git add val.txt && git commit -qm v1 && ` + mcpDone1 + `; fi`,
			`reviewer: if [ "$(cat val.txt)" = "2" ]; then echo 'PASS value is 2'; else echo 'FAIL FINDING F1: expected value 2'; fi > "$FAKE_DIR/reply"`,
		}, "\n")

		r.must("start", "hl1", "--layout", "r5hl", "-m", brief)

		// Lead observes unreviewed SHA1 via MCP munsu_inbox and munsu_ls.
		in1 := r.mcpInboxWait("hl1 unreviewed SHA1 via MCP inbox", 2*time.Minute, "hl1", func(s string) bool {
			return strings.Contains(s, "unreviewed")
		})
		lsText1, isErr := r.mcpCall(nil, "munsu_ls", `{"id":"hl1"}`)
		if isErr {
			t.Fatalf("mcp munsu_ls hl1 error: %s", lsText1)
		}
		var ls1 struct {
			Tasks []struct {
				ID         string `json:"id"`
				Unreviewed string `json:"unreviewed"`
				Rounds     []any  `json:"rounds"`
			} `json:"tasks"`
		}
		noErr(t, json.Unmarshal([]byte(lsText1), &ls1))
		if len(ls1.Tasks) != 1 || len(ls1.Tasks[0].Unreviewed) != 40 || len(ls1.Tasks[0].Rounds) != 0 {
			t.Fatalf("mcp munsu_ls hl1 = %s, want 1 task with 40-char unreviewed and 0 rounds", lsText1)
		}
		sha1 := ls1.Tasks[0].Unreviewed
		if !strings.Contains(in1, sha1) {
			t.Fatalf("mcp inbox did not name sha1 %s:\n%s", sha1, in1)
		}

		// Wait for writer run 1 to finish cleanly before opening round 1.
		r.waitFor("hl1/soldier-1 run 1 dead", time.Minute, func() bool {
			tk, ok := r.task("hl1")
			return ok && len(tk.Seats) == 1 && tk.Seats[0].State == "dead"
		})

		// Viewer churn #1: open dashboard (PTY) and munsu view, observe output, close them,
		// open review round 1 via MCP munsu_review, and reopen dashboard + view.
		dash1 := r.startDashboard("hl-1a", "hl1")
		view1 := r.viewer("hl1/soldier-1", r.path("hl-view-1a"))
		r.waitFor("hl-view-1a output", 15*time.Second, func() bool {
			return strings.Contains(read(r.path("hl-view-1a")), "soldier-1")
		})
		dash1.close(t, false)
		stopViewer(t, view1)

		rev1Text, isErr := r.mcpCall(nil, "munsu_review", `{"id":"hl1"}`)
		var rev1 struct {
			Round int    `json:"round"`
			Task  string `json:"task"`
		}
		if isErr || json.Unmarshal([]byte(rev1Text), &rev1) != nil || rev1.Round != 1 || rev1.Task != "hl1" {
			t.Fatalf("mcp munsu_review round 1: isErr=%v text=%s", isErr, rev1Text)
		}

		dash1b := r.startDashboard("hl-1b", "hl1")
		view1b := r.viewer("hl1/soldier-1", r.path("hl-view-1b"))

		// Turn 2: Reviewer inspects SHA1 and returns FAIL with FINDING F1.
		o1, rsha1 := r.outcome("hl1", 1)
		if o1 != "FAIL" || rsha1 != sha1 {
			t.Fatalf("hl1 round 1 = (%s, %s), want (FAIL, %s)\n%s", o1, rsha1, sha1, r.evidence())
		}
		inFail := r.mcpInboxWait("hl1 FAIL notice via MCP inbox", time.Minute, "hl1", func(s string) bool {
			return strings.Contains(s, "FAIL") && strings.Contains(s, "FINDING F1: expected value 2")
		})
		if !strings.Contains(inFail, sha1) {
			t.Fatalf("FAIL inbox missing sha1 %s:\n%s", sha1, inFail)
		}

		// Close viewers from churn #1 before Turn 3.
		dash1b.close(t, true)
		stopViewer(t, view1b)

		// Turn 3: Lead restarts writer via CLI; writer reads routed FAIL, commits SHA2 on top of SHA1, hands in.
		r.must("restart", "hl1/soldier-1")
		r.waitFor("hl1 SHA2 unreviewed hand-in", 2*time.Minute, func() bool {
			u := r.unreviewed("hl1")
			return len(u) == 40 && u != sha1
		})
		sha2 := r.unreviewed("hl1")
		if r.git(r.repo, "merge-base", "--is-ancestor", sha1, sha2) != "" {
			t.Fatalf("sha2 %s is not a descendant of sha1 %s", sha2, sha1)
		}
		if got := r.git(r.repo, "show", sha2+":val.txt"); got != "2" {
			t.Fatalf("sha2 val.txt = %q, want 2", got)
		}
		r.waitFor("hl1/soldier-1 run 2 dead", time.Minute, func() bool {
			tk, ok := r.task("hl1")
			if !ok {
				return false
			}
			i := slices.IndexFunc(tk.Seats, func(s struct{ Name, State, Attention string }) bool { return s.Name == "soldier-1" })
			return i >= 0 && tk.Seats[i].State == "dead"
		})

		// Viewer churn #2 + Turn 4: open fresh review round 2 via MCP munsu_review while churning viewers.
		view2a := r.viewer("hl1/soldier-1", r.path("hl-view-2a"))
		dash2a := r.startDashboard("hl-2a", "hl1")
		rev2Text, isErr := r.mcpCall(nil, "munsu_review", `{"id":"hl1"}`)
		var rev2 struct {
			Round int    `json:"round"`
			Task  string `json:"task"`
		}
		if isErr || json.Unmarshal([]byte(rev2Text), &rev2) != nil || rev2.Round != 2 || rev2.Task != "hl1" {
			t.Fatalf("mcp munsu_review round 2: isErr=%v text=%s", isErr, rev2Text)
		}
		dash2a.close(t, false)
		stopViewer(t, view2a)

		dash2b := r.startDashboard("hl-2b", "hl1")
		view2b := r.viewer("hl1/soldier-1", r.path("hl-view-2b"))

		o2, rsha2 := r.outcome("hl1", 2)
		if o2 != "PASS" || rsha2 != sha2 {
			t.Fatalf("hl1 round 2 = (%s, %s), want (PASS, %s)\n%s", o2, rsha2, sha2, r.evidence())
		}
		inPass := r.mcpInboxWait("hl1 PASS notice via MCP inbox", time.Minute, "hl1", func(s string) bool {
			return strings.Contains(s, "PASS") && strings.Contains(s, sha2)
		})
		if !strings.Contains(inPass, sha2) {
			t.Fatalf("PASS inbox missing sha2 %s:\n%s", sha2, inPass)
		}

		dash2b.close(t, false)
		stopViewer(t, view2b)

		// Merge exact passed SHA2 into main locally and stop cleanly.
		r.git(r.repo, "merge", "-q", "--ff-only", sha2)
		if head := r.git(r.repo, "rev-parse", "main"); head != sha2 {
			t.Fatalf("main = %s after merge, want %s", head, sha2)
		}
		r.must("stop", "hl1")
		if _, ok := r.task("hl1"); ok {
			t.Fatal("hl1 still live after munsu stop")
		}
		rec := r.stopped("hl1")
		if rec.Stopped == nil || rec.Stopped.Path == "" {
			t.Fatalf("hl1 missing stopped archive record: %+v", rec)
		}
		if head := r.git(r.repo, "rev-parse", "main"); head != sha2 {
			t.Fatalf("main = %s after stop, want %s", head, sha2)
		}
		if got := r.git(r.repo, "show", "main:val.txt"); got != "2" {
			t.Fatalf("main:val.txt = %q, want 2", got)
		}
	})

	// 3. Interactive pane/tmux mode full repair loop with viewer churn proving the live writer
	// pane and process PID survive dashboard/view close and reopen uninterrupted.
	t.Run("InteractivePaneFullRepairLoopWithViewerChurn", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, "tmux")

		r.write(munsuOf(r.home).Layouts("r5pane.yaml"), `name: r5pane
roles:
  soldier:  {harness: fake, count: 1, access: write, hand_in: true, worktree: git-worktree, prompt: soldier.md}
  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md}
limits: {max_seats: 2}
review_on_demand: true
`)
		r.must("harness", "verify", "fake", "--project", "app", "--layout", "r5pane")

		// Step 1 holds on $FAKE_DIR/go1 so we can record PID/pane and churn viewers while the writer
		// runs uninterrupted. After round 1 FAIL is routed to soldier-1's inbox, munsu restart --fresh
		// starts a fresh session that reads the routed FAIL from its inbox (via --all if already acked
		// by the doorbell or unacked if unread), commits v2, and hands in.
		brief := strings.Join([]string{
			`soldier: until [ -e "$FAKE_DIR/go1" ]; do sleep 0.2; done`,
			`soldier: if [ -e item.txt ]; then munsu inbox --all > "$FAKE_DIR/inbox_r2" && grep -q 'FINDING P1: need v2' "$FAKE_DIR/inbox_r2" && printf 'v2\n' > item.txt && git add item.txt && git commit -qm item2 && munsu done -m "pane v2"; else printf 'v1\n' > item.txt && git add item.txt && git commit -qm item1 && munsu done -m "pane v1"; fi`,
			`reviewer: if [ "$(cat item.txt)" = "v2" ]; then munsu done PASS -m "pane v2 clean"; else munsu done FAIL -m "FINDING P1: need v2"; fi`,
		}, "\n")

		r.must("start", "pane1", "--layout", "r5pane", "-m", brief)
		r.waitFor("pane1/soldier-1 in step 1", time.Minute, func() bool {
			return strings.Contains(read(r.fake("pane1", "soldier-1", "log")), " step 1 begin")
		})

		paneBefore := r.paneOf("pane1/soldier-1")
		if paneBefore == "" {
			t.Fatalf("no tmux pane for pane1/soldier-1\n%s", r.evidence())
		}
		identBefore, err := r.seatDir("pane1", "soldier-1").ReadIdent()
		if err != nil || identBefore.PID <= 0 || state(identBefore) != proc.Alive {
			t.Fatalf("pane1/soldier-1 ident before churn = %+v (err=%v, state=%v)", identBefore, err, state(identBefore))
		}

		// Viewer churn while writer pane is actively running: open dashboard + view, close them, reopen them.
		dash1 := r.startDashboard("pane-1a", "pane1")
		view1 := r.viewer("pane1/soldier-1", r.path("pane-view-1a"))
		r.waitFor("pane-view-1a output", 15*time.Second, func() bool {
			return strings.Contains(read(r.path("pane-view-1a")), "pane1/soldier-1")
		})
		dash1.close(t, false)
		stopViewer(t, view1)

		dash2 := r.startDashboard("pane-1b", "pane1")
		view2 := r.viewer("pane1/soldier-1", r.path("pane-view-1b"))
		r.waitFor("pane-view-1b output", 15*time.Second, func() bool {
			return strings.Contains(read(r.path("pane-view-1b")), "pane1/soldier-1")
		})

		// Verify writer pane ID and process identity are completely unchanged after viewer churn.
		paneAfter := r.paneOf("pane1/soldier-1")
		identAfter, err := r.seatDir("pane1", "soldier-1").ReadIdent()
		if err != nil || paneAfter != paneBefore || identAfter != identBefore || state(identAfter) != proc.Alive {
			t.Fatalf("writer seat disrupted by viewer churn: pane %s->%s, ident %+v->%+v (err=%v, state=%v)",
				paneBefore, paneAfter, identBefore, identAfter, err, state(identAfter))
		}

		dash2.close(t, true)
		stopViewer(t, view2)

		// Release writer to commit SHA1 and hand in.
		noErr(t, os.WriteFile(r.fake("pane1", "soldier-1", "go1"), nil, 0o600))
		r.inbox("pane1 unreviewed SHA1", time.Minute, func(in string) bool {
			return strings.Contains(in, "pane1") && strings.Contains(in, "unreviewed")
		})
		sha1 := r.unreviewed("pane1")
		if len(sha1) != 40 {
			t.Fatalf("pane1 unreviewed sha1 = %q", sha1)
		}

		// Round 1 via CLI munsu review -> reviewer returns FAIL.
		r.must("review", "pane1")
		o1, rsha1 := r.outcome("pane1", 1)
		if o1 != "FAIL" || rsha1 != sha1 {
			t.Fatalf("pane1 round 1 = (%s, %s), want (FAIL, %s)\n%s", o1, rsha1, sha1, r.evidence())
		}
		r.inbox("pane1 FAIL notice", time.Minute, func(in string) bool {
			return strings.Contains(in, "FAIL") && strings.Contains(in, "FINDING P1: need v2")
		})

		// Restart writer with --fresh so fake runs a new session; go1 gate is already present so
		// restarted writer reads routed FAIL from its inbox, commits SHA2 (v2), and hands in.
		r.must("restart", "pane1/soldier-1", "--fresh")
		r.waitFor("pane1 SHA2 unreviewed hand-in", 2*time.Minute, func() bool {
			u := r.unreviewed("pane1")
			return len(u) == 40 && u != sha1
		})
		sha2 := r.unreviewed("pane1")
		if r.git(r.repo, "merge-base", "--is-ancestor", sha1, sha2) != "" {
			t.Fatalf("pane1 sha2 %s is not a descendant of sha1 %s", sha2, sha1)
		}

		// Round 2 via CLI munsu review -> reviewer returns PASS.
		r.must("review", "pane1")
		o2, rsha2 := r.outcome("pane1", 2)
		if o2 != "PASS" || rsha2 != sha2 {
			t.Fatalf("pane1 round 2 = (%s, %s), want (PASS, %s)\n%s", o2, rsha2, sha2, r.evidence())
		}
		r.inbox("pane1 PASS notice", time.Minute, func(in string) bool {
			return strings.Contains(in, "PASS") && strings.Contains(in, sha2)
		})

		// Merge exact passed SHA2 into main and stop cleanly.
		r.git(r.repo, "merge", "-q", "--ff-only", sha2)
		r.must("stop", "pane1")
		if _, ok := r.task("pane1"); ok {
			t.Fatal("pane1 still live after munsu stop")
		}
		if head := r.git(r.repo, "rev-parse", "main"); head != sha2 {
			t.Fatalf("main = %s, want %s", head, sha2)
		}
		if got := r.git(r.repo, "show", "main:item.txt"); got != "v2" {
			t.Fatalf("main:item.txt = %q, want v2", got)
		}
	})
}
