package watch

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/testwait"
)

// The reviewer's reply by what the writer's commit holds: n is its lines of work.txt.
const (
	passAtTwo = `[ $n -ge 2 ] && r='PASS done' || r='FAIL\nFINDING F1: work.txt:1 too short, token sk-live-SECRET123456'`
	newEach   = `r="FAIL\\nFINDING F$n: work.txt:1 still short"`
	sameEach  = `r='FAIL\nFINDING F1: work.txt:1 still short'`
)

type repairRig struct {
	*fixture
	run, task string
}

// refusesSecond is a check that fails the writer's second commit alone.
const refusesSecond = `[ $(($(wc -l < work.txt))) -ne 2 ]`

// newRepair runs a formula whose build step repairs, its writer adding a line to work.txt on each
// run and its reviewer answering by reply.
func newRepair(t *testing.T, repair, reply string, setup func(f *fixture)) repairRig {
	t.Helper()
	if repair != "" {
		repair = "repair: " + repair + ", "
	}
	f := newFixture(t)
	bin := filepath.Join(filepath.Dir(f.primary), "bin")
	noErr(t, os.MkdirAll(bin, 0o700))
	agent := "#!/bin/sh\n" +
		"if [ \"$MUNSU_SEAT\" = soldier-1 ]; then\n" +
		"  cp \"$MUNSU_BRIEF\" \"$(dirname \"$0\")/brief-$MUNSU_GEN\"\n" +
		"  [ -e \"$(dirname \"$0\")/quiet\" ] || { if [ -e \"$(dirname \"$0\")/empty\" ]; then git commit -qm again --allow-empty; else echo line >> work.txt && git add work.txt && git commit -qm work; fi && printf 'sha: %s\\ngen: %s\\nbody: did it\\n' \"$(git rev-parse HEAD)\" \"$MUNSU_GEN\" > \"$(dirname \"$MUNSU_BUSY\")/done\"; }\n" +
		"  r=done\nelse\n  n=$(($(wc -l < work.txt)))\n  " + reply + "\nfi\n" +
		"printf '{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"result\":\"%s\",\"usage\":{\"input_tokens\":7,\"output_tokens\":3}}\\n' \"$r\"\n"
	v, err := os.ReadFile(f.e.Home.Verified())
	noErr(t, err)
	noErr(t, os.MkdirAll(f.e.Home.Formulas(), 0o700))
	for p, body := range map[string]string{
		filepath.Join(bin, "fakeagent"): agent,
		f.e.Home.Layouts("hw.yaml"):     "name: hw\nreview_on_demand: true\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true, headless: true, worktree: git-worktree, prompt: soldier.md}\n  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md, headless: true}\n",
		f.e.Home.Verified():             string(v) + "- {harness: fake, version: \"1.0\", provider: git-worktree, args: " + fakeKey + ", headless: true}\n- {harness: fake, version: \"1.0\", provider: git-worktree, args: " + fakeKey + ", headless: true, writer: true}\n",
		f.e.Home.Formulas("rp.yaml"): "name: rp\nsteps:\n  - {id: build, layout: hw, " + repair + "brief: work}\n" +
			"  - {id: ci, kind: check, of: build, trigger: true}\n  - {id: rv, kind: review, of: build, needs: [ci], trigger: true}\n" +
			"  - {id: go, kind: approval, of: build, needs: [rv]}\n  - {id: ship, needs: [rv], layout: duo, brief: ship}\n",
	} {
		noErr(t, os.WriteFile(p, []byte(body), 0o700))
	}
	for i, kv := range f.e.Environ {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			f.e.Environ[i] = "PATH=" + bin + ":" + v
		}
	}
	p := f.e.Config.Projects["p"]
	p.RequiredChecks = []config.RequiredCheck{{Name: "ready", Command: []string{"test", "-f", "work.txt"}}}
	f.e.Config.Projects["p"] = p
	if setup != nil {
		setup(f)
	}
	noErr(t, store.WriteYAML(f.e.Home.Config(), f.e.Config))
	f.w.e = f.e
	r, err := formula.Instantiate(f.e, "rp", nil, formula.RunOptions{StartOpts: task.StartOpts{Project: "p"}})
	noErr(t, err)
	return repairRig{f, r.ID, r.Steps[0].Task}
}

// stampBy starts the rig with a writer that hands nothing in itself, and a stamp clock an hour ahead
// that moves by tick at each reading.
func stampBy(tick time.Duration, setup func(f *fixture)) func(f *fixture) {
	return func(f *fixture) {
		noErr(f.t, os.WriteFile(filepath.Join(filepath.Dir(f.primary), "bin", "quiet"), nil, 0o600))
		at := time.Now().Add(time.Hour)
		f.sys.stamp = func() time.Time { at = at.Add(tick); return at }
		if setup != nil {
			setup(f)
		}
	}
}

// commit adds a line to work.txt in the quiet writer's tree, once its run ended.
func (r repairRig) commit() string {
	r.t.Helper()
	testwait.Until(r.t, time.Minute, 20*time.Millisecond, func() bool {
		r.files()
		return exists(r.sd(r.task, "soldier-1").SeatYAML()) && r.seat(r.task, "soldier-1").Collected == 1
	}, "the quiet run never ended")
	tree := r.seat(r.task, "soldier-1").Tree.Path
	p := filepath.Join(tree, "work.txt")
	noErr(r.t, os.WriteFile(p, []byte(r.read(p)+"line\n"), 0o600))
	git(r.t, tree, "add", "work.txt")
	git(r.t, tree, "commit", "-qm", "work")
	return git(r.t, tree, "rev-parse", "HEAD")
}

// hand hands sha in as request name and passes the watcher until it answered with result, its
// answer stamped by the rig's clock.
func (r repairRig) hand(name, sha, result string) {
	r.t.Helper()
	d := r.sd(r.task, "soldier-1")
	noErr(r.t, store.WriteYAML(filepath.Join(d.Handin(), name), taskdir.Handin{Sha: sha, Gen: 1, Body: "did it"}))
	testwait.Until(r.t, time.Minute, 20*time.Millisecond, func() bool {
		r.files()
		return !exists(filepath.Join(d.Handin(), name))
	}, "hand-in %s was never answered", name)
	var a taskdir.Answer
	p := filepath.Join(d.AnsweredHandin(), name)
	noErr(r.t, store.ReadYAML(p, 1<<20, &a))
	fi, err := os.Lstat(p)
	noErr(r.t, err)
	if !strings.HasPrefix(a.Result, result) || time.Until(fi.ModTime()) < 30*time.Minute {
		r.t.Fatalf("hand-in %s answered %q at %v, want %q by the stamp clock", name, a.Result, fi.ModTime(), result)
	}
}

// records are what a run leaves a lead, its ids, commits and the time it was made blanked: run.yaml,
// the writer's hand-in answers and the kinds of the lead's notices.
func (r repairRig) records() string {
	text := r.read(r.e.Home.FormulaRuns(r.run, "run.yaml")) + "answers " + strings.Join(r.handins(r.task, "soldier-1"), ",") + "\nnotices "
	var kinds []string
	for _, n := range r.inbox(r.task, "lead") {
		kind, _, _ := strings.Cut(n, "_")
		kinds = append(kinds, kind)
	}
	slices.Sort(kinds)
	text += strings.Join(kinds, ",") + "\n"
	for _, blank := range [][2]string{{`[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`, "UUID"}, {`[0-9a-f]{64}`, "DIGEST"}, {`[0-9a-f]{40}`, "SHA"}, {`[0-9a-f]{32}`, "RUN"},
		{`(?m)^at: \d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z$`, "at: TIME"}} {
		text = regexp.MustCompile(blank[0]).ReplaceAllString(text, blank[1])
	}
	return text
}
