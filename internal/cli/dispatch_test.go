package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/task"
)

func goodOffer() *offer {
	caps := map[string][]harness.Capability{
		harness.ModePane: {{Name: "resume", State: harness.CapSupported}, {Name: "lineage", State: harness.CapRestricted}, {Name: "cost", State: harness.CapUnsupported}}}
	return &offer{At: time.Now(), Project: "app", Recorded: true, Watcher: "ready", Load: loadOK, Tasks: offerTasks{Known: true, Live: 1, Max: 2},
		Budgets:   offerBudgets{Known: true},
		Plan:      &startPlan{Roles: []planRole{{Role: "soldier", Count: 1, Access: layout.AccessWrite, Harness: []string{"fake"}}}},
		Harnesses: []harnessCaps{{Harness: "fake", Installed: true, Modes: caps}}}
}

// TestJudge: each reason that makes an offer not eligible, beside the nearest offer that is.
func TestJudge(t *testing.T) {
	for _, tc := range []struct {
		name string
		f    func(o *offer, w *wanted)
		want string // "" is eligible
	}{
		{"a full offer", func(*offer, *wanted) {}, ""},
		{"an empty offer", func(o *offer, _ *wanted) { *o = offer{} }, "budgets are unknown"},
		{"project not recorded", func(o *offer, _ *wanted) { o.Recorded = false }, "not recorded"},
		{"watcher stale", func(o *offer, _ *wanted) { o.Watcher = "stale" }, "watcher is stale"},
		{"host busy", func(o *offer, _ *wanted) { o.Load = "host_busy: x" }, "host_busy"},
		{"live tasks unknown", func(o *offer, _ *wanted) { o.Tasks.Known = false }, "live tasks are unknown"},
		{"max_tasks full queues", func(o *offer, _ *wanted) { o.Tasks.Live = 2 }, ""},
		{"budgets unknown", func(o *offer, _ *wanted) { o.Budgets.Known = false }, "budgets are unknown"},
		{"budget spent", func(o *offer, _ *wanted) {
			o.Plan.Roles[0].Headless = true
			o.Budgets.Scopes = []task.BudgetScope{{Scope: "project", State: task.BudgetCostSpent}}
		}, "project budget is"},
		{"budget under, headless", func(o *offer, _ *wanted) {
			o.Plan.Roles[0].Headless = true
			o.Harnesses[0].Modes[harness.ModeHeadless] = o.Harnesses[0].Modes[harness.ModePane]
			o.Budgets = offerBudgets{Known: true, PaneCap: true, Scopes: []task.BudgetScope{{Scope: "project", State: task.BudgetUnder}}}
		}, ""},
		{"budget under, pane", func(o *offer, _ *wanted) { o.Budgets.PaneCap = true }, "a budget there refuses"},
		{"no layout", func(o *offer, _ *wanted) { o.Plan, o.PlanError = nil, "it has no layout" }, "it has no layout"},
		{"role with no harness", func(o *offer, _ *wanted) { o.Plan.Roles[0].Harness = nil }, "pass --harness"},
		{"harness missing", func(o *offer, _ *wanted) { o.Harnesses = nil }, "no harness fake"},
		{"harness not installed", func(o *offer, _ *wanted) { o.Harnesses[0].Installed = false }, "not installed"},
		{"harness invalid", func(o *offer, _ *wanted) { o.Harnesses[0].Invalid = "does not load" }, "does not load"},
		{"mode the harness lacks", func(o *offer, _ *wanted) { o.Plan.Roles[0].Headless = true }, "no headless mode"},
		{"mode asked for", func(_ *offer, w *wanted) { w.mode = harness.ModePane }, ""},
		{"other mode asked for", func(_ *offer, w *wanted) { w.mode = harness.ModeHeadless }, "runs in mode pane"},
		{"need supported", func(_ *offer, w *wanted) { w.needs = []string{"resume"} }, ""},
		{"need restricted", func(_ *offer, w *wanted) { w.needs = []string{"lineage"} }, "lineage is restricted"},
		{"need unsupported", func(_ *offer, w *wanted) { w.needs = []string{"cost"} }, "cost is unsupported"},
		{"need not stated", func(_ *offer, w *wanted) { w.needs = []string{"usage"} }, "usage is unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, w := goodOffer(), wanted{}
			tc.f(o, &w)
			got, _ := o.judge(w)
			if all := strings.Join(got, "; "); (tc.want == "") != (len(got) == 0) || !strings.Contains(all, tc.want) {
				t.Errorf("reasons %q, want %q", all, tc.want)
			}
		})
	}
}

func TestHomeOffer(t *testing.T) {
	r := newRig(t, false)
	repo := startable(t, r)
	ask := func(project string) *offer {
		t.Helper()
		if code := r.run("offer", "--project", project); code != 0 {
			t.Fatalf("exit %d: %s", code, r.err.String())
		}
		for _, p := range []string{r.home, repo} {
			if strings.Contains(r.out.String(), p) {
				t.Errorf("the offer names path %s: %s", p, r.out.String())
			}
		}
		var o offer
		noErr(t, json.Unmarshal(r.out.Bytes(), &o))
		return &o
	}
	if code := r.run("offer"); code != 1 || r.out.Len() != 0 || !strings.Contains(r.err.String(), "pass --project") {
		t.Errorf("with no project: exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	if no, _ := ask("app").judge(wanted{}); len(no) != 1 || !strings.Contains(no[0], "watcher is stopped") {
		t.Errorf("with no watcher: %q", no)
	}
	r.watcher(t)
	if no, _ := ask("app").judge(wanted{needs: []string{"resume"}}); len(no) != 0 {
		t.Errorf("want eligible: %q", no)
	}
	if o := ask("other"); o.Recorded {
		t.Error("project other is not recorded")
	}
	c := config.Config{Defaults: config.Defaults{Host: "tmux", Layout: "solo"}, Projects: map[string]config.Project{"app": {Path: repo}}}
	c.Budgets.Workspace.MaxTokens = 5
	write(t, r.h.Config(), c)
	if o := ask("app"); !o.Budgets.Known || !o.Budgets.PaneCap || len(o.Budgets.Scopes) != 1 {
		t.Errorf("budgets %+v", o.Budgets)
	}
}

// remotes puts a fake ssh and a fake remote munsu on PATH. The munsu logs "<host> <verb>" to
// calls, prints offer.<host> or fails as one with no offer command, keeps start's words in start
// and runs the start.sh and ls.sh a row writes, with the run's uuid in $uuid.
func remotes(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("REMOTE", dir)
	for name, script := range map[string]string{
		"ssh": `#!/bin/sh
while [ "$1" != -- ]; do
  [ "$#" -gt 0 ] || exit 255
  shift
done
[ "$#" -eq 3 ] || exit 255
FAKE_HOST=$2 exec sh -c "$3"
`,
		"munsu": `#!/bin/sh
echo "$FAKE_HOST $1" >> "$REMOTE/calls"
verb=$1
[ "$verb" != start ] || printf '<%s>\n' "$@" > "$REMOTE/start"
while [ "$#" -gt 0 ]; do
  [ "$1" != --uuid ] || uuid=$2
  shift
done
fail() { printf '{\n  "error": "%s"\n}\n' "$1" >&2; exit 1; }
result() { printf '{"task":"fix.login","uuid":"%s","state":"%s","seats":["soldier-1"],"blocked":[]}\n' "$uuid" "$1"; }
found() { printf '{"id":"fix.login","uuid":"%s","state":"%s"}\n' "$uuid" "$1"; }
if [ "$verb" = offer ]; then
  [ -f "$REMOTE/offer.$FAKE_HOST" ] || fail 'unknown command offer for munsu'
  exec cat "$REMOTE/offer.$FAKE_HOST"
fi
. "$REMOTE/$verb.sh"
`,
	} {
		noErr(t, os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700))
	}
	b, err := json.Marshal(goodOffer())
	noErr(t, err)
	noErr(t, os.WriteFile(filepath.Join(dir, "offer.app-builder"), b, 0o600))
	return dir
}

func calls(t *testing.T, dir, verb string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Count(string(b), " "+verb+"\n")
}

// TestDispatchCompares: without --on every machine is judged, with its reason, and none starts.
func TestDispatchCompares(t *testing.T) {
	r := newRig(t, false)
	dir := remotes(t)
	write(t, r.h.Config(), config.Config{})
	if code := r.run("dispatch", "fix.login", "--project", "app", "-m", "x"); code != 1 || r.out.Len() != 0 || !strings.Contains(r.err.String(), "names no machines") {
		t.Errorf("with no machines: exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	write(t, r.h.Config(), config.Config{Machines: map[string]string{"builder": "app-builder", "old": "app-old", "long": "app-long", "stale": "app-stale", "unsafe": "-option"}})
	noErr(t, os.WriteFile(filepath.Join(dir, "offer.app-long"), []byte(strings.Repeat("x", maxReply+1)), 0o600))
	stale := goodOffer()
	stale.Watcher = "stopped\x1b[31m\u202e"
	b, err := json.Marshal(stale)
	noErr(t, err)
	noErr(t, os.WriteFile(filepath.Join(dir, "offer.app-stale"), b, 0o600))
	if code := r.run("dispatch", "fix.login", "--project", "app", "-m", "x"); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	var cs []candidate
	noErr(t, json.Unmarshal(r.out.Bytes(), &cs))
	want := map[string][2]string{"builder": {candidateEligible, ""}, "old": {outcomeUnknown, "unknown command offer"}, "long": {outcomeUnknown, "more output"},
		"stale": {candidateIneligible, "its watcher is stopped"}, "unsafe": {candidateIneligible, "SSH host or alias"}}
	for _, c := range cs {
		if w := want[c.Machine]; c.State != w[0] || !strings.Contains(strings.Join(c.Reasons, "; "), w[1]) {
			t.Errorf("%s is %s %q, want %q", c.Machine, c.State, c.Reasons, w)
		}
		if c.Machine == "stale" && c.Reasons[0] != "its watcher is stopped" {
			t.Errorf("remote text kept a control character: %q", c.Reasons[0])
		}
	}
	if len(cs) != len(want) || calls(t, dir, "offer") != 4 || calls(t, dir, "start") != 0 {
		t.Errorf("%d candidates, %d offers and %d starts", len(cs), calls(t, dir, "offer"), calls(t, dir, "start"))
	}
}

// TestDispatchOn: the start is sent at most once, whatever comes back, and the outcome claims no
// more than the answers show.
func TestDispatchOn(t *testing.T) {
	const brief = "fix Alice's redirect; $(touch \"$REMOTE/injected\")\nthen verify"
	on := []string{"--project", "app", "-m", brief, "--on", "builder"}
	for _, tc := range []struct {
		name, seat, start, ls string
		args                  []string
		code, starts, looks   int
		outcome, stderr       string
	}{
		{"started", "", "result started", "", on, 0, 1, 0, "started", ""},
		{"queued", "", "result queued", "", on, 0, 1, 0, "queued", ""},
		{"partial start", "", "result started; fail 'soldier-2 did not spawn'", "", on, 1, 1, 0, "started", "soldier-2 did not spawn"},
		{"refused", "", "echo 'warning: x' >&2; fail 'host_busy'", "found absent", on, 1, 1, 1, "refused", "host_busy"},
		{"error, yet it runs", "", "fail 'broken pipe'", "found live", on, 1, 1, 1, "started", "broken pipe"},
		{"error, and the lookup fails", "", "fail 'host_busy'", "exit 255", on, 1, 1, 1, "unknown", "lookup failed"},
		{"error, and a start in progress", "", "fail 'x'", "found starting", on, 1, 1, 1, "unknown", "found it starting"},
		{"error, and the lookup names another run", "", "fail 'x'", "uuid=other; found live", on, 1, 1, 1, "unknown", "not a run"},
		{"reply lost after the start", "", "exit 255", "found live", on, 1, 1, 1, "started", "255"},
		{"255 and no run", "", "exit 255", "found absent", on, 1, 1, 1, "unknown", "--uuid"},
		{"timeout", "", "exec sleep 30", "found absent", on, 1, 1, 1, "unknown", "no answer within"},
		{"garbage", "", "echo hello", "found absent", on, 1, 1, 1, "unknown", "not a start result"},
		{"oversized reply", "", fmt.Sprintf("head -c %d /dev/zero | tr '\\0' x", maxReply+1), "found absent", on, 1, 1, 1, "unknown", "more output"},
		{"another run's result", "", "uuid=other; result started", "found absent", on, 1, 1, 1, "unknown", "not a start result"},
		{"munsu with no offer", "", "result started", "", []string{"--project", "app", "-m", "x", "--on", "old"}, 1, 0, 0, "", "nothing was started"},
		{"not eligible", "", "result started", "", append([]string{"--need", "cost"}, on...), 1, 0, 0, "", "cost is unsupported"},
		{"eligible with a need", "", "result started", "", append([]string{"--need", "resume"}, on...), 0, 1, 0, "started", ""},
		{"unknown machine", "", "", "", []string{"--project", "app", "-m", "x", "--on", "missing"}, 1, 0, 0, "", "no machine"},
		{"from a seat", "soldier-1", "", "", on, 1, 0, 0, "", "only the lead"},
		{"no project", "", "", "", []string{"-m", "x", "--on", "builder"}, 1, 0, 0, "", "pass --project"},
		{"no brief", "", "", "", []string{"--project", "app", "--on", "builder"}, 1, 0, 0, "", "-m TEXT"},
		{"no such capability", "", "", "", append([]string{"--need", "magic"}, on...), 1, 0, 0, "", "no capability"},
		{"no such mode", "", "", "", append([]string{"--mode", "window"}, on...), 1, 0, 0, "", "--mode is"},
		{"NUL byte in the brief", "", "", "", []string{"--project", "app", "-m", "a\x00b", "--on", "builder"}, 1, 0, 0, "", "NUL byte"},
		{"brief too long", "", "", "", []string{"--project", "app", "-m", strings.Repeat("x", maxRemote), "--on", "builder"}, 1, 0, 0, "", "too long"},
		{"longest brief", "", "result started", "", []string{"--project", "app", "-m", strings.Repeat("x", maxRemote-1024), "--on", "builder"}, 0, 1, 0, "started", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			dir := remotes(t)
			write(t, r.h.Config(), config.Config{Machines: map[string]string{"builder": "app-builder", "old": "app-old"}})
			t.Setenv("MUNSU_SEAT", tc.seat)
			noErr(t, os.WriteFile(filepath.Join(dir, "start.sh"), []byte(tc.start+"\n"), 0o600))
			noErr(t, os.WriteFile(filepath.Join(dir, "ls.sh"), []byte(tc.ls+"\n"), 0o600))
			if tc.name == "timeout" {
				r.a.dispatchWait = 2 * time.Second
			}
			code := r.run(append([]string{"dispatch", "fix.login"}, tc.args...)...)
			if code != tc.code || !strings.Contains(r.err.String(), tc.stderr) {
				t.Errorf("exit %d, want %d and %q: %s%s", code, tc.code, tc.stderr, r.out.String(), r.err.String())
			}
			if s, l := calls(t, dir, "start"), calls(t, dir, "ls"); s != tc.starts || l != tc.looks {
				t.Errorf("%d starts and %d lookups, want %d and %d", s, l, tc.starts, tc.looks)
			}
			if tc.outcome == "" {
				if r.out.Len() != 0 {
					t.Errorf("a refusal printed %s", r.out.String())
				}
				return
			}
			var d dispatched
			noErr(t, json.Unmarshal(r.out.Bytes(), &d))
			if d.Outcome != tc.outcome || !task.ValidUUID(d.UUID) || d.Check != "munsu machine builder -- ls fix.login --uuid "+d.UUID {
				t.Errorf("got %+v, want outcome %s", d, tc.outcome)
			}
			sent, err := os.ReadFile(filepath.Join(dir, "start"))
			noErr(t, err)
			if !strings.Contains(string(sent), "<--uuid>\n<"+d.UUID+">") || tc.args[len(tc.args)-3] == brief && !strings.Contains(string(sent), "<-m>\n<"+brief+">") {
				t.Errorf("start was sent %.400q", sent)
			}
			if _, err := os.Stat(filepath.Join(dir, "injected")); !os.IsNotExist(err) {
				t.Errorf("the brief ran in the remote shell: %v", err)
			}
		})
	}
}
