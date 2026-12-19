package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// ledgerEntry is one atomic line written by the fixture-owned fake harness or delivery plugin
// outside munsu's state directory. Each test reconciles munsu's task state, git commits,
// events.jsonl and spend against this independent ledger.
type ledgerEntry struct {
	Kind         string  `json:"kind"`
	Task         string  `json:"task,omitempty"`
	Seat         string  `json:"seat,omitempty"`
	Gen          int     `json:"gen,omitempty"`
	RunID        string  `json:"run_id,omitempty"`
	SHA          string  `json:"sha,omitempty"`
	InputTokens  int64   `json:"input_tokens,omitempty"`
	OutputTokens int64   `json:"output_tokens,omitempty"`
	CostUSD      float64 `json:"cost_usd,omitempty"`
	Plugin       string  `json:"plugin,omitempty"`
	Event        string  `json:"event,omitempty"`
}

type doctorReport struct {
	Findings []struct {
		Kind, Detail, Next string
	}
}

type spendReport struct {
	Total taskdir.Usage            `json:"total"`
	Seats map[string]taskdir.Usage `json:"seats"`
	Runs  []struct {
		Seat    string        `json:"seat"`
		Gen     int           `json:"gen"`
		Round   int           `json:"round"`
		Harness string        `json:"harness"`
		Failed  bool          `json:"failed"`
		Usage   taskdir.Usage `json:"usage"`
	} `json:"runs"`
	Unattributed map[string]int `json:"unattributed"`
}

func readLedger(t testing.TB, path string) []ledgerEntry {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	noErr(t, err)
	var out []ledgerEntry
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var e ledgerEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("parse ledger line %q: %v", line, err)
		}
		out = append(out, e)
	}
	return out
}

func ledgerRuns(entries []ledgerEntry, taskID, seat string) []ledgerEntry {
	var out []ledgerEntry
	for _, e := range entries {
		if e.Kind != "run" {
			continue
		}
		if taskID != "" && e.Task != taskID {
			continue
		}
		if seat != "" && e.Seat != seat {
			continue
		}
		out = append(out, e)
	}
	return out
}

func ledgerDeliveries(entries []ledgerEntry, pluginName string) []ledgerEntry {
	var out []ledgerEntry
	for _, e := range entries {
		if e.Kind == "delivery" && (pluginName == "" || e.Plugin == pluginName) {
			out = append(out, e)
		}
	}
	return out
}

// deadOwnerIdent returns a process identity proven dead by proc.Probe (its start time cannot
// match any live process at this PID).
func deadOwnerIdent() proc.Ident {
	return proc.Ident{
		PID:     os.Getpid(),
		Start:   time.Unix(1000000000, 0).UTC(),
		Program: "munsu",
	}
}

// installLedgerHarness installs an independent fixture-instrumented headless harness in r's bin
// and munsu harnesses directory. Each invocation atomically appends a JSON line to ledgerPath
// (outside munsu's state) with the run ID, seat, generation, commit SHA (if any), and usage.
func installLedgerHarness(t testing.TB, r *rig, ledgerPath string) {
	t.Helper()
	script := fmt.Sprintf(`#!/bin/sh
set -u
if [ "${1:-}" = "--version" ]; then
	echo "r1fake 1.0"
	exit 0
fi
mode=pane
s=default
while [ $# -gt 0 ]; do
	case $1 in
	--session-id) mode=new; s=$2; shift ;;
	--resume) mode=resume; s=$2; shift ;;
	--headless) mode=headless ;;
	--) break ;;
	esac
	shift
done
ledger=%q
mkdir -p "$FAKE_DIR"
role=${MUNSU_SEAT%%-*}
gen=${MUNSU_GEN:-0}
task_id=${MUNSU_TASK:-}
seat_id=${MUNSU_SEAT:-}
run_id="${task_id}/${seat_id}/g${gen}/p$$"

if [ "$mode" = headless ]; then
	if [ -n "${MUNSU_BRIEF:-}" ] && [ -f "$MUNSU_BRIEF" ]; then
		grep "^$role: " "$MUNSU_BRIEF" | sed "s/^$role: //" | while IFS= read -r cmd; do
			sh -c "$cmd" < /dev/null >> "$FAKE_DIR/out" 2>&1
		done
	fi
	if [ -n "${MUNSU_ROLE:-}" ] && grep -q "touch munsu-verify" "$MUNSU_ROLE" 2>/dev/null; then
		{ touch munsu-verify && git add munsu-verify && git commit -qm verify && munsu done -m verify; } >> "$FAKE_DIR/out" 2>&1
	fi
	sha=""
	if git rev-parse --verify HEAD >/dev/null 2>&1; then
		sha=$(git rev-parse HEAD)
	fi
	# Atomic single-write append to the independent fixture ledger (outside munsu home).
	# Skip munsu's own harness verify probe tasks so the ledger tracks test runs cleanly.
	case "$task_id" in
	_verify.*|verify-*) ;;
	*)
		line=$(printf '{"kind":"run","task":"%%s","seat":"%%s","gen":%%s,"run_id":"%%s","sha":"%%s","input_tokens":5,"output_tokens":2,"cost_usd":0.25}' "$task_id" "$seat_id" "$gen" "$run_id" "$sha")
		printf '%%s\n' "$line" >> "$ledger"
		;;
	esac
	reply=PASS
	[ -s "$FAKE_DIR/reply" ] && reply=$(cat "$FAKE_DIR/reply")
	echo '{"type":"system"}'
	printf '{"type":"result","subtype":"success","is_error":false,"result":"%%s","total_cost_usd":0.25,"usage":{"input_tokens":5,"output_tokens":2}}\n' "$reply"
	exit 0
fi

# Pane mode (only needed if harness verify probes pane mode).
printf 'gen=%%s state=busy\n' "$gen" > "$MUNSU_BUSY"
printf 'gen=%%s state=idle\n' "$gen" > "$MUNSU_BUSY"
echo "r1fake ready"
while IFS= read -r line; do
	case $line in
	*"munsu message waiting"*)
		printf 'gen=%%s state=busy\n' "$gen" > "$MUNSU_BUSY"
		munsu inbox > "$FAKE_DIR/inbox" 2>&1
		if grep -q "touch munsu-verify" "$FAKE_DIR/inbox"; then
			touch munsu-verify && munsu send lead done
		fi
		printf 'gen=%%s state=idle\n' "$gen" > "$MUNSU_BUSY"
		;;
	esac
done
`, ledgerPath)

	r.write(r.path("bin", "r1fake"), script)
	noErr(t, os.Chmod(r.path("bin", "r1fake"), 0o755))

	adapterYAML := `name: r1fake
version_cmd: [r1fake, --version]
command: [r1fake]
session_new: [--session-id, "{session}"]
session_resume: [--resume, "{session}"]
isolate: {argv: [--isolated]}
prompt_arg: [--, "{prompt}"]
ready: ["r1fake ready"]
env: {FAKE_DIR: "{cfg}"}
headless: {args: [--headless], format: claude-stream-json}
`
	r.write(munsuOf(r.home).Harnesses("r1fake.yaml"), adapterYAML)
}

// installDeliveryPlugin installs a standalone delivery-hook plugin that atomically appends every
// delivery invocation to ledgerPath (outside munsu's state) and returns ok+complete.
func installDeliveryPlugin(t testing.TB, r *rig, name, ledgerPath string) {
	t.Helper()
	h := munsuOf(r.home)
	manifest := fmt.Sprintf("name: %s\nversion: 1\nexec: run\nhooks: [delivery]\nplatforms: [darwin, linux]\n", name)
	r.write(h.Plugins(name, "plugin.yaml"), manifest)
	script := fmt.Sprintf(`#!/bin/sh
set -u
ledger=%q
plugin=%q
cat >/dev/null
line=$(printf '{"kind":"delivery","plugin":"%%s","event":"poll"}' "$plugin")
printf '%%s\n' "$line" >> "$ledger"
echo '{"ok":true,"status":"delivered","complete":true}'
`, ledgerPath, name)
	r.write(h.Plugins(name, "run"), script)
	noErr(t, os.Chmod(h.Plugins(name, "run"), 0o755))
	r.must("plugin", "enable", name)
}

func doctorFindings(t testing.TB, r *rig) doctorReport {
	t.Helper()
	out, _ := r.munsu("doctor")
	var rep doctorReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("munsu doctor --json parse: %v\nraw: %s", err, out)
	}
	return rep
}

func hasFinding(rep doctorReport, kind string) bool {
	return slices.ContainsFunc(rep.Findings, func(f struct{ Kind, Detail, Next string }) bool {
		return f.Kind == kind
	})
}

func taskSpend(t testing.TB, r *rig, id string) spendReport {
	t.Helper()
	var sp spendReport
	noErr(t, json.Unmarshal([]byte(r.must("ls", id, "--spend")), &sp))
	return sp
}

func readHeadlessCompletedEvents(t testing.TB, r *rig, id string) []taskdir.Event {
	t.Helper()
	evs, err := r.taskDir(id).ReadEvents(0)
	noErr(t, err)
	var out []taskdir.Event
	for _, ev := range evs {
		if ev.Kind == taskdir.EventHeadlessCompleted {
			out = append(out, ev)
		}
	}
	return out
}

func TestR1FaultMatrix(t *testing.T) {
	t.Parallel()
	present(t, "tmux")

	t.Run("ClaimCrashReclaim", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, "tmux")
		ledger := r.path("r1-ledger.jsonl")
		installLedgerHarness(t, r, ledger)

		r.write(munsuOf(r.home).Layouts("r1solo.yaml"), `name: r1solo
roles:
  soldier:  {harness: r1fake, count: 1, access: write, hand_in: true, headless: true, worktree: git-worktree, prompt: soldier.md}
  reviewer: {harness: r1fake, count: 1, access: read, headless: true, prompt: reviewer.md}
limits: {max_seats: 2}
`)
		r.must("harness", "verify", "r1fake", "--project", "app", "--layout", "r1solo", "--headless")

		// Simulate an interrupted start that left an abandoned tasks/claim1 dir with .creating
		// owned by a dead process and no task.yaml.
		abandonedDir := munsuOf(r.home).Tasks("claim1")
		noErr(t, os.MkdirAll(abandonedDir, 0o700))
		noErr(t, store.WriteYAML(filepath.Join(abandonedDir, ".creating"), deadOwnerIdent()))

		brief := strings.Join([]string{
			"soldier: printf 'claimed\\n' > claimed.txt && git add claimed.txt && git commit -qm claimed && munsu done -m claimed",
			`reviewer: echo 'PASS claimed' > "$FAKE_DIR/reply"`,
		}, "\n")

		// Race concurrent munsu start invocations for the same task ID against the abandoned dir.
		const callers = 4
		errs := make([]error, callers)
		var wg sync.WaitGroup
		startGate := make(chan struct{})
		for i := range callers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startGate
				_, errs[idx] = r.munsu("start", "claim1", "--layout", "r1solo", "-m", brief)
			}(i)
		}
		close(startGate)
		wg.Wait()

		var okCount int
		for _, err := range errs {
			if err == nil {
				okCount++
			}
		}
		if okCount != 1 {
			t.Fatalf("concurrent starts succeeding = %d, want 1; errs=%v", okCount, errs)
		}

		// Abandoned .creating marker must be gone and exactly one task dir must exist.
		if _, err := os.Lstat(filepath.Join(abandonedDir, ".creating")); !os.IsNotExist(err) {
			t.Fatalf(".creating marker survived reclaim: %v", err)
		}
		entries, err := os.ReadDir(munsuOf(r.home).Tasks())
		noErr(t, err)
		var taskDirs []string
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
				taskDirs = append(taskDirs, e.Name())
			}
		}
		if !slices.Equal(taskDirs, []string{"claim1"}) {
			t.Fatalf("task dirs = %v, want [claim1]", taskDirs)
		}

		// Round 1 completes with PASS and confirmed commit SHA.
		o, sha := r.outcome("claim1", 1)
		if o != "PASS" || len(sha) != 40 {
			t.Fatalf("round 1 = (%s, %s), want (PASS, 40-char sha)\n%s", o, sha, r.evidence())
		}
		if got := r.git(r.repo, "show", sha+":claimed.txt"); got != "claimed" {
			t.Fatalf("commit %s content = %q, want claimed", sha, got)
		}

		// Wait until both headless runs are collected so spend and ledger reconcile 1:1.
		r.waitFor("claim1 spend collected", 30*time.Second, func() bool {
			sp := taskSpend(t, r, "claim1")
			return sp.Total.Runs == 2 && sp.Total.Uncollected == 0
		})

		runs := ledgerRuns(readLedger(t, ledger), "claim1", "")
		if len(runs) != 2 {
			t.Fatalf("independent ledger runs = %d (%+v), want 2 (1 soldier + 1 reviewer)", len(runs), runs)
		}
		soldierRuns := ledgerRuns(runs, "claim1", "soldier-1")
		reviewerRuns := ledgerRuns(runs, "claim1", "reviewer-1.r1")
		if len(soldierRuns) != 1 || len(reviewerRuns) != 1 {
			t.Fatalf("soldier runs=%d, reviewer runs=%d, want 1 each", len(soldierRuns), len(reviewerRuns))
		}
		if soldierRuns[0].SHA != sha {
			t.Fatalf("ledger soldier SHA %s != confirmed round SHA %s", soldierRuns[0].SHA, sha)
		}

		sp := taskSpend(t, r, "claim1")
		evs := readHeadlessCompletedEvents(t, r, "claim1")
		if sp.Total.Runs != len(runs) || sp.Total.InputTokens != 10 || sp.Total.OutputTokens != 4 || sp.Total.CostUSD != 0.50 || len(evs) != len(runs) {
			t.Fatalf("reconcile mismatch: spend=%+v events=%d ledger=%d", sp.Total, len(evs), len(runs))
		}
	})

	t.Run("LaunchCrashUncertainNoReplay", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, "tmux")
		ledger := r.path("r1-ledger.jsonl")
		installLedgerHarness(t, r, ledger)

		// Layout with a budget (max_tokens) and a headless reviewer so uncertain launch
		// fails closed on budget (Uncollected == 1) and never replays.
		r.write(munsuOf(r.home).Layouts("r1budget.yaml"), `name: r1budget
roles:
  soldier:  {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}
  reviewer: {harness: r1fake, count: 1, access: read, headless: true, prompt: reviewer.md}
limits: {max_seats: 2, max_tokens: 100}
review_on_demand: true
`)
		r.must("harness", "verify", "r1fake", "--project", "app", "--layout", "r1budget", "--headless")

		brief := strings.Join([]string{
			"soldier: printf 'u\\n' > u.txt && git add u.txt && git commit -qm u && munsu done -m u",
			`reviewer: echo 'PASS ok' > "$FAKE_DIR/reply"`,
		}, "\n")
		r.must("start", "unc1", "--layout", "r1budget", "-m", brief)
		r.waitFor("unc1 unreviewed hand-in", time.Minute, func() bool {
			return r.unreviewed("unc1") != ""
		})
		sha := r.unreviewed("unc1")

		// Hold the task flock while simulating a crash right after OpenRound + LaunchPending
		// before ident was written, with a dead launcher owner.
		lk, err := store.LockTasks(munsuOf(r.home), []string{"unc1"})
		noErr(t, err)
		noErr(t, r.taskDir("unc1").AppendRounds(taskdir.Round{N: 1, Sha: sha, Outcome: taskdir.RoundOpen}))
		revDir := r.seatDir("unc1", "reviewer-1.r1")
		noErr(t, os.MkdirAll(string(revDir), 0o700))
		noErr(t, store.WriteYAML(revDir.SeatYAML(), &taskdir.Seat{
			Role:    "reviewer",
			Harness: "r1fake",
			Gen:     1,
			Launch: &taskdir.Launch{
				Gen:   1,
				At:    time.Unix(1700000000, 0).UTC(),
				Owner: deadOwnerIdent(),
				State: taskdir.LaunchPending,
			},
		}))
		lk.Unlock()

		// Restart the watcher to force fresh recovery of the pending launch.
		r.killWatcher()

		// Watcher must transition LaunchPending -> LaunchUncertain and post NoticeUncertain once.
		r.waitFor("reviewer-1.r1 LaunchUncertain", 30*time.Second, func() bool {
			st, err := revDir.Seat()
			return err == nil && st.HasUncertainLaunch()
		})
		inbox := r.inbox("uncertain launch notice", 30*time.Second, func(in string) bool {
			return strings.Contains(in, "uncertain") && strings.Contains(in, "munsu restart unc1/reviewer-1.r1")
		})
		if n := strings.Count(inbox, "launch was interrupted before ident was recorded"); n != 1 {
			t.Fatalf("uncertain launch notices = %d, want 1\ninbox:\n%s", n, inbox)
		}

		// Ident must not exist and independent fixture ledger must stay at 0 (no blind replay).
		if _, ierr := revDir.ReadIdent(); !os.IsNotExist(ierr) {
			t.Fatalf("watcher blindly re-launched uncertain seat; ident err=%v", ierr)
		}
		if runs := ledgerRuns(readLedger(t, ledger), "unc1", "reviewer-1.r1"); len(runs) != 0 {
			t.Fatalf("independent ledger has %d runs after uncertain launch, want 0: %+v", len(runs), runs)
		}

		// Doctor must report uncertain_launch.
		rep := doctorFindings(t, r)
		if !hasFinding(rep, "uncertain_launch") {
			t.Fatalf("doctor findings = %+v, want uncertain_launch", rep.Findings)
		}

		// Spend must report Uncollected == 1 and budgeted restart must fail closed.
		sp := taskSpend(t, r, "unc1")
		if sp.Total.Uncollected != 1 {
			t.Fatalf("spend Uncollected = %d, want 1 (spend=%+v)", sp.Total.Uncollected, sp)
		}
		if _, err := r.munsu("restart", "unc1/reviewer-1.r1"); err == nil || !strings.Contains(err.Error(), "not yet counted") {
			t.Fatalf("budgeted restart with uncertain launch = %v, want uncollected budget refusal", err)
		}

		// Also verify explicit munsu restart on an unbudgeted task starts a fresh generation cleanly.
		r.write(munsuOf(r.home).Layouts("r1unbudget.yaml"), `name: r1unbudget
roles:
  soldier:  {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}
  reviewer: {harness: r1fake, count: 1, access: read, headless: true, prompt: reviewer.md}
limits: {max_seats: 2}
review_on_demand: true
`)
		r.must("harness", "verify", "r1fake", "--project", "app", "--layout", "r1unbudget", "--headless")
		r.must("start", "unc2", "--layout", "r1unbudget", "-m", brief)
		r.waitFor("unc2 unreviewed hand-in", time.Minute, func() bool {
			return r.unreviewed("unc2") != ""
		})
		sha2 := r.unreviewed("unc2")

		lk2, err := store.LockTasks(munsuOf(r.home), []string{"unc2"})
		noErr(t, err)
		noErr(t, r.taskDir("unc2").AppendRounds(taskdir.Round{N: 1, Sha: sha2, Outcome: taskdir.RoundOpen}))
		rev2 := r.seatDir("unc2", "reviewer-1.r1")
		noErr(t, os.MkdirAll(string(rev2), 0o700))
		noErr(t, store.WriteYAML(rev2.SeatYAML(), &taskdir.Seat{
			Role:    "reviewer",
			Harness: "r1fake",
			Gen:     1,
			Launch: &taskdir.Launch{
				Gen:   1,
				At:    time.Unix(1700000000, 0).UTC(),
				Owner: deadOwnerIdent(),
				State: taskdir.LaunchPending,
			},
		}))
		lk2.Unlock()

		r.waitFor("unc2 reviewer-1.r1 LaunchUncertain", 30*time.Second, func() bool {
			st, err := rev2.Seat()
			return err == nil && st.HasUncertainLaunch()
		})
		if runs := ledgerRuns(readLedger(t, ledger), "unc2", "reviewer-1.r1"); len(runs) != 0 {
			t.Fatalf("unc2 ledger runs before explicit restart = %d, want 0", len(runs))
		}

		// Explicit restart advances generation to 2 and runs the reviewer once cleanly.
		r.must("restart", "unc2/reviewer-1.r1")
		o, rsha := r.outcome("unc2", 1)
		if o != "PASS" || rsha != sha2 {
			t.Fatalf("unc2 round 1 after explicit restart = (%s, %s), want (PASS, %s)\n%s", o, rsha, sha2, r.evidence())
		}
		r.waitFor("unc2 reviewer gen 2 collected", 30*time.Second, func() bool {
			st, err := rev2.Seat()
			return err == nil && st.Gen == 2 && st.Collected == 2 && !st.HasUncertainLaunch()
		})
		runs2 := ledgerRuns(readLedger(t, ledger), "unc2", "reviewer-1.r1")
		if len(runs2) != 1 || runs2[0].Gen != 2 {
			t.Fatalf("unc2 ledger runs after explicit restart = %+v, want 1 run at gen 2", runs2)
		}
	})

	t.Run("HandinCommitAndUsageCrashNoDup", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, "tmux")
		ledger := r.path("r1-ledger.jsonl")
		installLedgerHarness(t, r, ledger)

		r.write(munsuOf(r.home).Layouts("r1handin.yaml"), `name: r1handin
roles:
  soldier:  {harness: r1fake, count: 1, access: write, hand_in: true, headless: true, worktree: git-worktree, prompt: soldier.md}
  reviewer: {harness: r1fake, count: 1, access: read, headless: true, prompt: reviewer.md}
limits: {max_seats: 2}
review_on_demand: true
`)
		r.must("harness", "verify", "r1fake", "--project", "app", "--layout", "r1handin", "--headless")

		brief := strings.Join([]string{
			"soldier: printf 'committed\\n' > work.txt && git add work.txt && git commit -qm work && munsu done -m work",
			`reviewer: echo 'PASS verified' > "$FAKE_DIR/reply"`,
		}, "\n")
		r.must("start", "hc1", "--layout", "r1handin", "-m", brief)

		// Wait for writer to commit, hand in, and finish its run.
		r.waitFor("hc1 writer finished and collected", time.Minute, func() bool {
			st, err := r.seatDir("hc1", "soldier-1").Seat()
			return err == nil && st.Gen == 1 && st.Collected == 1 && r.unreviewed("hc1") != ""
		})
		confirmedSHA := r.unreviewed("hc1")
		if got := r.git(r.repo, "show", confirmedSHA+":work.txt"); got != "committed" {
			t.Fatalf("confirmed commit %s content = %q, want committed", confirmedSHA, got)
		}

		// Phase A: Simulate crash mid-Collect AFTER headless.completed event was appended to
		// events.jsonl, BEFORE seat.yaml updated Collected/Usage.
		lk, err := store.LockTasks(munsuOf(r.home), []string{"hc1"})
		noErr(t, err)
		solDir := r.seatDir("hc1", "soldier-1")
		solSeat, err := solDir.Seat()
		noErr(t, err)
		solSeat.Collected = 0
		solSeat.Usage = nil
		solSeat.Collecting = &taskdir.Collecting{Gen: 1, Offset: 0}
		noErr(t, store.WriteYAML(solDir.SeatYAML(), solSeat))
		lk.Unlock()

		// Kill and restart watcher; Collect must recover usage into seat.yaml without
		// appending a duplicate headless.completed event or re-running soldier-1.
		r.killWatcher()
		r.waitFor("hc1 soldier-1 re-collected cleanly", 30*time.Second, func() bool {
			st, err := solDir.Seat()
			return err == nil && st.Collected == 1 && st.Collecting == nil && st.Usage != nil && st.Usage.Runs == 1
		})

		solEvents := 0
		for _, ev := range readHeadlessCompletedEvents(t, r, "hc1") {
			if ev.Seat == "soldier-1" {
				solEvents++
			}
		}
		if solEvents != 1 {
			t.Fatalf("soldier-1 headless.completed events after mid-collect crash = %d, want 1", solEvents)
		}

		// Phase B: Automatic review layout for crash between AppendRounds and reader spawn.
		r.write(munsuOf(r.home).Layouts("r1auto.yaml"), `name: r1auto
roles:
  soldier:  {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}
  reviewer: {harness: r1fake, count: 1, access: read, headless: true, prompt: reviewer.md}
limits: {max_seats: 2}
`)
		r.must("harness", "verify", "r1fake", "--project", "app", "--layout", "r1auto", "--headless")

		autoBrief := strings.Join([]string{
			`soldier: until [ -e "$FAKE_DIR/go" ]; do sleep 0.1; done`,
			"soldier: printf 'r1work\\n' > r1work.txt && git add r1work.txt && git commit -qm r1work",
			`reviewer: echo 'PASS r1work' > "$FAKE_DIR/reply"`,
		}, "\n")
		r.must("start", "hc2", "--layout", "r1auto", "-m", autoBrief)
		r.waitFor("hc2 soldier in step 1", time.Minute, func() bool {
			return strings.Contains(read(r.fake("hc2", "soldier-1", "log")), " step 1 begin")
		})
		noErr(t, os.WriteFile(r.fake("hc2", "soldier-1", "go"), nil, 0o600))
		r.waitFor("hc2 soldier committed", time.Minute, func() bool {
			return strings.Contains(read(r.fake("hc2", "soldier-1", "log")), " step 2 rc=0")
		})
		hc2SHA := r.git(r.repo, "rev-parse", "munsu/hc2-soldier-1")

		// Hold task flock, write pending hand-in + AppendRounds(RoundOpen) + unspawned reader
		// seat.yaml (Gen == 0, no ident) to simulate crash right after AppendRounds before
		// reader spawn, then kill watcher so the restarted watcher resumes it.
		lk2, err := store.LockTasks(munsuOf(r.home), []string{"hc2"})
		noErr(t, err)
		noErr(t, r.taskDir("hc2").AppendRounds(taskdir.Round{N: 1, Sha: hc2SHA, Outcome: taskdir.RoundOpen}))
		hc2Rev := r.seatDir("hc2", "reviewer-1.r1")
		noErr(t, os.MkdirAll(string(hc2Rev), 0o700))
		noErr(t, store.WriteYAML(hc2Rev.SeatYAML(), &taskdir.Seat{Role: "reviewer"}))
		hc2HandinDir := r.seatDir("hc2", "soldier-1").Handin()
		noErr(t, os.MkdirAll(hc2HandinDir, 0o700))
		noErr(t, store.WriteYAML(filepath.Join(hc2HandinDir, "req-crash.yaml"), taskdir.Handin{
			Sha:  hc2SHA,
			Body: "hand-in before AppendRounds crash",
			Gen:  1,
		}))
		lk2.Unlock()

		r.killWatcher()

		// Restarted watcher must resume spawning reviewer-1.r1, answer hand-in "ok" (not
		// "duplicate"), preserve the confirmed commit SHA, and record usage + event once.
		o, rsha := r.outcome("hc2", 1)
		if o != "PASS" || rsha != hc2SHA {
			t.Fatalf("hc2 round 1 = (%s, %s), want (PASS, %s)\n%s", o, rsha, hc2SHA, r.evidence())
		}
		var ans taskdir.Answer
		noErr(t, store.ReadYAML(filepath.Join(r.seatDir("hc2", "soldier-1").AnsweredHandin(), "req-crash.yaml"), 1<<20, &ans))
		if ans.Result != "ok" {
			t.Fatalf("resumed hand-in result = %q, want ok (not duplicate)", ans.Result)
		}
		r.waitFor("hc2 reviewer collected", 30*time.Second, func() bool {
			sp := taskSpend(t, r, "hc2")
			return sp.Total.Runs == 1 && sp.Total.Uncollected == 0
		})

		// Reconcile both tasks against the independent fixture ledger.
		allLedger := readLedger(t, ledger)
		hc1Ledger := ledgerRuns(allLedger, "hc1", "")
		hc2Ledger := ledgerRuns(allLedger, "hc2", "")
		hc1Spend := taskSpend(t, r, "hc1")
		hc2Spend := taskSpend(t, r, "hc2")
		hc1Evs := readHeadlessCompletedEvents(t, r, "hc1")
		hc2Evs := readHeadlessCompletedEvents(t, r, "hc2")

		if len(hc1Ledger) != 1 || hc1Spend.Total.Runs != 1 || len(hc1Evs) != 1 || hc1Ledger[0].SHA != confirmedSHA {
			t.Fatalf("hc1 reconcile mismatch: ledger=%+v spend=%+v events=%d", hc1Ledger, hc1Spend.Total, len(hc1Evs))
		}
		if len(hc2Ledger) != 1 || hc2Spend.Total.Runs != 1 || len(hc2Evs) != 1 || hc2Spend.Total.InputTokens != 5 || hc2Spend.Total.OutputTokens != 2 {
			t.Fatalf("hc2 reconcile mismatch: ledger=%+v spend=%+v events=%d", hc2Ledger, hc2Spend.Total, len(hc2Evs))
		}
	})

	t.Run("DeliveryCrashUncertainNoBlindReplay", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, "tmux")
		ledger := r.path("r1-ledger.jsonl")
		installDeliveryPlugin(t, r, "r1deliv", ledger)

		brief := strings.Join([]string{
			"soldier: printf 'deliv\\n' > deliv.txt && git add deliv.txt && git commit -qm deliv && munsu done -m deliv",
			"reviewer: munsu done PASS -m ok",
		}, "\n")
		r.must("start", "del1", "-m", brief)
		o, sha := r.outcome("del1", 1)
		if o != "PASS" || len(sha) != 40 {
			t.Fatalf("del1 round 1 = (%s, %s), want PASS", o, sha)
		}

		// Record pre-crash delivery invocation count (0 or 1 if pane pass already polled).
		lk, err := store.LockTasks(munsuOf(r.home), []string{"del1"})
		noErr(t, err)
		preCrashCalls := len(ledgerDeliveries(readLedger(t, ledger), "r1deliv"))

		// Simulate an interrupted delivery attempt left InFlight by a dead owner.
		delivPath := r.taskDir("del1").Delivery("r1deliv")
		noErr(t, os.MkdirAll(filepath.Dir(delivPath), 0o700))
		dead := deadOwnerIdent()
		noErr(t, store.WriteYAML(delivPath, map[string]any{
			"sha":        sha,
			"attempt_id": "crash-attempt-1",
			"in_flight":  dead,
		}))
		lk.Unlock()

		// Restart watcher; its pane pass runs DispatchDelivery and must reconcile InFlight -> Uncertain.
		r.killWatcher()

		type delivState struct {
			Checked   time.Time   `yaml:"checked"`
			SHA       string      `yaml:"sha"`
			Status    string      `yaml:"status"`
			Complete  bool        `yaml:"complete"`
			AttemptID string      `yaml:"attempt_id"`
			InFlight  *proc.Ident `yaml:"in_flight"`
			Uncertain bool        `yaml:"uncertain"`
		}
		r.waitFor("delivery reconciled to Uncertain", 45*time.Second, func() bool {
			var st delivState
			return store.ReadYAML(delivPath, 4<<10, &st) == nil && st.Uncertain && st.InFlight == nil
		})

		// Doctor must report uncertain_delivery.
		rep := doctorFindings(t, r)
		if !hasFinding(rep, "uncertain_delivery") {
			t.Fatalf("doctor findings = %+v, want uncertain_delivery", rep.Findings)
		}

		// Wait for another watcher beat to prove subsequent delivery passes do NOT replay.
		b0, err := beatOf(r.home)
		noErr(t, err)
		r.waitFor("watcher beat after uncertain delivery", 45*time.Second, func() bool {
			b, err := beatOf(r.home)
			return err == nil && b.Time.After(b0.Time)
		})

		postCrashCalls := len(ledgerDeliveries(readLedger(t, ledger), "r1deliv"))
		if postCrashCalls != preCrashCalls {
			t.Fatalf("delivery plugin replayed after crash: pre=%d post=%d (want equal)", preCrashCalls, postCrashCalls)
		}
	})

	t.Run("ConcurrentRetryIdempotency", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, "tmux")
		ledger := r.path("r1-ledger.jsonl")
		installLedgerHarness(t, r, ledger)

		r.write(munsuOf(r.home).Layouts("r1race.yaml"), `name: r1race
roles:
  soldier:  {harness: r1fake, count: 1, access: write, hand_in: true, headless: true, worktree: git-worktree, prompt: soldier.md}
  reviewer: {harness: r1fake, count: 1, access: read, headless: true, prompt: reviewer.md}
limits: {max_seats: 2}
review_on_demand: true
`)
		r.must("harness", "verify", "r1fake", "--project", "app", "--layout", "r1race", "--headless")

		brief := strings.Join([]string{
			`soldier: c=$(git rev-list --count HEAD); printf 'rev-%s\n' "$c" > "rev-${c}.txt" && git add "rev-${c}.txt" && git commit -qm "rev-${c}" && munsu done -m "rev-${c}"`,
			`reviewer: echo 'PASS race' > "$FAKE_DIR/reply"`,
		}, "\n")

		// Phase 1: Concurrent munsu start retries on the same task ID serialize cleanly.
		const startRacers = 5
		startErrs := make([]error, startRacers)
		var wg sync.WaitGroup
		gate := make(chan struct{})
		for i := range startRacers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-gate
				_, startErrs[idx] = r.munsu("start", "race1", "--layout", "r1race", "-m", brief)
			}(i)
		}
		close(gate)
		wg.Wait()

		startOK := 0
		for _, err := range startErrs {
			if err == nil {
				startOK++
			}
		}
		if startOK != 1 {
			t.Fatalf("concurrent start successes = %d, want 1; errs=%v", startOK, startErrs)
		}

		// Wait for initial writer run to commit and collect.
		r.waitFor("race1 initial writer run collected", time.Minute, func() bool {
			st, err := r.seatDir("race1", "soldier-1").Seat()
			return err == nil && st.Gen == 1 && st.Collected == 1 && r.unreviewed("race1") != ""
		})
		firstSHA := r.unreviewed("race1")

		// Phase 2: Concurrent munsu restart calls racing with a live watcher on the same seat.
		const restartRacers = 3
		restartErrs := make([]error, restartRacers)
		rgate := make(chan struct{})
		for i := range restartRacers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-rgate
				_, restartErrs[idx] = r.munsu("restart", "race1/soldier-1")
			}(i)
		}
		close(rgate)
		wg.Wait()

		restartOK := 0
		for _, err := range restartErrs {
			if err == nil {
				restartOK++
			}
		}
		if restartOK < 1 {
			t.Fatalf("all concurrent restarts failed: %v", restartErrs)
		}

		// Wait for the final generation of soldier-1 to finish, collect, and have its
		// hand-in recorded by the watcher.
		wantGen := 1 + restartOK
		r.waitFor("race1 final writer generation collected and handed in", 2*time.Minute, func() bool {
			st, err := r.seatDir("race1", "soldier-1").Seat()
			if err != nil || st.Gen != wantGen || st.Collected != wantGen {
				return false
			}
			tip := r.git(r.repo, "rev-parse", "munsu/race1-soldier-1")
			return len(tip) == 40 && r.unreviewed("race1") == tip
		})
		finalSHA := r.unreviewed("race1")
		if len(finalSHA) != 40 {
			t.Fatalf("final unreviewed SHA = %q, want 40-char sha", finalSHA)
		}
		// Confirmed first commit must remain an ancestor of the final commit (no lost commits).
		if r.git(r.repo, "merge-base", "--is-ancestor", firstSHA, finalSHA) != "" {
			t.Fatalf("first confirmed commit %s is not an ancestor of %s", firstSHA, finalSHA)
		}

		// Open review round and wait for PASS.
		r.must("review", "race1")
		o, rsha := r.outcome("race1", 1)
		if o != "PASS" || rsha != finalSHA {
			t.Fatalf("race1 round 1 = (%s, %s), want (PASS, %s)\n%s", o, rsha, finalSHA, r.evidence())
		}
		r.waitFor("race1 reviewer collected", 30*time.Second, func() bool {
			sp := taskSpend(t, r, "race1")
			return sp.Total.Uncollected == 0 && sp.Seats["reviewer-1.r1"].Runs == 1
		})

		// Reconcile independent fixture ledger against munsu's spend and events.jsonl.
		runs := ledgerRuns(readLedger(t, ledger), "race1", "")
		sp := taskSpend(t, r, "race1")
		evs := readHeadlessCompletedEvents(t, r, "race1")

		var wantIn, wantOut int64
		var wantCost float64
		seenRunIDs := map[string]bool{}
		for _, run := range runs {
			if seenRunIDs[run.RunID] {
				t.Fatalf("duplicate run_id in independent ledger: %s", run.RunID)
			}
			seenRunIDs[run.RunID] = true
			wantIn += run.InputTokens
			wantOut += run.OutputTokens
			wantCost += run.CostUSD
		}

		if sp.Total.Runs != len(runs) || len(evs) != len(runs) ||
			sp.Total.InputTokens != wantIn || sp.Total.OutputTokens != wantOut ||
			strconv.FormatFloat(sp.Total.CostUSD, 'f', 2, 64) != strconv.FormatFloat(wantCost, 'f', 2, 64) ||
			len(sp.Unattributed) != 0 {
			t.Fatalf("concurrent retry reconcile mismatch:\nledger runs=%d (in=%d out=%d cost=%.2f)\nspend=%+v\nevents=%d",
				len(runs), wantIn, wantOut, wantCost, sp, len(evs))
		}
	})
}
