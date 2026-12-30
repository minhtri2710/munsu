package web

import (
	"encoding/json"
	"html"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/snapshot"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// repairing writes a run of one claimed repair of 2 on build.2, whose review failed its hand-in
// and whose writer is still at the claimed generation.
func repairing(t *testing.T, h store.Home) formula.Run {
	t.Helper()
	sha := strings.Repeat("c", 40)
	run := formula.Run{ID: task.NewUUID(), Formula: "fix", Project: "app", Steps: []formula.RunStep{
		{Step: formula.Step{ID: "build", Brief: "b", Repair: 2}, Attempts: []formula.Attempt{{N: 1, Task: "build.2", UUID: "u2", Queued: true}}},
		{Step: formula.Step{ID: "rv", Kind: formula.KindReview, Of: "build", Trigger: true}},
		{Step: formula.Step{ID: "go", Kind: formula.KindApproval, Of: "build", Needs: []string{"rv"}}},
		{Step: formula.Step{ID: "lint", Kind: formula.KindCheck, Of: "build", Trigger: true}},
	}}
	run.Steps[0].Repairs = []formula.Repair{{UUID: "u2", Sha: sha, Tree: sha, Gen: 1}}
	noErr(t, os.MkdirAll(h.FormulaRuns(run.ID), 0o700))
	run.Branch, run.Base, run.Head = "munsu/run-"+run.ID, strings.Repeat("b", 40), strings.Repeat("b", 40)
	noErr(t, store.WriteYAML(h.FormulaRuns(run.ID, "run.yaml"), run))
	d := taskdir.Dir(h.Tasks("build.2"))
	noErr(t, os.MkdirAll(string(d.Seat("writer-1")), 0o700))
	noErr(t, store.WriteYAML(d.TaskYAML(), task.Task{ID: "build.2", UUID: "u2", Project: "app", Workflow: run.ID + "/build"}))
	noErr(t, os.WriteFile(d.LayoutYAML(), []byte("name: hw\nreview_on_demand: true\nroles:\n  writer: {count: 1, access: write, hand_in: true, headless: true, worktree: git-worktree}\n  reviewer: {count: 1, access: read}\n"), 0o600))
	noErr(t, store.WriteYAML(d.Seat("writer-1").SeatYAML(), taskdir.Seat{Role: "writer", Gen: 1, Collected: 1}))
	noErr(t, d.WriteHandedIn(sha))
	noErr(t, os.WriteFile(d.Round(), []byte("1 "+sha+" open\n1 "+sha+" FAIL\n"), 0o600))
	return run
}

// TestWorkflows reads formula runs and decides an approval step from the run
// page: a decision is a request munsu binds and expires, applied only by its confirmation. Each
// refusal (a moved hand-in, another attempt, a form without its binding, a forged or replaced
// request, a cross-origin post) sits beside the decision that holds, which runs
// once; reading a run decides nothing.
func TestWorkflows(t *testing.T) {
	r := newActionRig(t)
	browser := client(t)
	same := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin"}
	hx := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin", "HX-Request": "true"}
	cross := map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}
	if res, body := do(t, browser, r.srv, call{"GET", "/workflows", nil, nil}); res.StatusCode != 200 || !strings.Contains(body, "No workflow runs") {
		t.Fatalf("no runs: %d %s", res.StatusCode, body)
	}

	// A run whose task step build is live as build.1 and handed in sha; its approval step go
	// awaits the lead on that hand-in.
	sha := strings.Repeat("a", 40)
	run := formula.Run{ID: task.NewUUID(), Formula: "gated", Project: "app", Steps: []formula.RunStep{
		{Step: formula.Step{ID: "build", Brief: "b"}, Attempts: []formula.Attempt{{N: 1, Task: "build.1", UUID: "u1", Queued: true}}},
		{Step: formula.Step{ID: "go", Kind: formula.KindApproval, Of: "build"}},
	}}
	noErr(t, os.MkdirAll(r.h.FormulaRuns(run.ID), 0o700))
	run.Branch, run.Base, run.Head = "munsu/run-"+run.ID, strings.Repeat("b", 40), strings.Repeat("b", 40)
	noErr(t, store.WriteYAML(r.h.FormulaRuns(run.ID, "run.yaml"), run))
	d := taskdir.Dir(r.h.Tasks("build.1"))
	noErr(t, os.MkdirAll(string(d), 0o700))
	noErr(t, store.WriteYAML(d.TaskYAML(), task.Task{ID: "build.1", UUID: "u1", Project: "app", Workflow: run.ID + "/go"}))
	noErr(t, os.WriteFile(d.LayoutYAML(), []byte("name: solo\nreview_on_demand: true\nroles:\n  writer: {count: 1, access: write, hand_in: true}\n  reviewer: {count: 1, access: read}\n"), 0o600))
	noErr(t, d.WriteHandedIn(sha))
	page := "/workflows/" + run.ID
	decide := page + "/steps/go/decide"

	confirm := page + "/steps/go/confirm"
	res, body := do(t, browser, r.srv, call{"GET", page, nil, nil})
	if res.StatusCode != 200 || !strings.Contains(body, "data-decision=\"go\"") {
		t.Fatalf("run page: %d %s", res.StatusCode, body)
	}
	form := func(change ...string) url.Values {
		v := url.Values{"decision": {"approve"}, "task": {"build.1"}, "sha": {sha}, "revision": {"0"}}
		for i := 0; i+1 < len(change); i += 2 {
			v.Set(change[i], change[i+1])
		}
		return v
	}
	reqRE := regexp.MustCompile(`name="request" value="([^"]+)"`)
	// request asks for a decision and returns the request id its confirmation carries.
	request := func(change ...string) string {
		t.Helper()
		res, body := do(t, browser, r.srv, call{"POST", decide, hx, form(change...)})
		m := reqRE.FindStringSubmatch(body)
		if res.StatusCode != 200 || m == nil || !strings.Contains(body, "/steps/go/confirm") {
			t.Fatalf("request: %d, no confirmation: %s", res.StatusCode, body)
		}
		return m[1]
	}
	replaced := request("decision", "reject")
	approve := request()
	if replaced == approve {
		t.Fatalf("two requests share id %s", approve)
	}
	conf := func(id string) url.Values { return url.Values{"request": {id}} }
	for _, c := range []struct {
		name   string
		c      call
		code   int
		want   []string
		absent []string
	}{
		{"the list counts what awaits the lead", call{"GET", "/workflows", nil, nil}, 200,
			[]string{"data-workflow=\"" + run.ID + "\"", "1 awaiting you"}, nil},
		{"beside its state, in that state's tone", call{"GET", "/workflows", nil, nil}, 200, []string{"pill-live\">running<"}, []string{"pill-warn\">running<", ">needs you<"}},
		{"the run page shows the graph and the bound confirmation", call{"GET", page, nil, nil}, 200,
			[]string{"data-step=\"build\"", "data-box=\"go\"", "aria-label=\"go, approval, awaiting you\"", "data-run-state=\"running\">awaiting you<", "data-step=\"go\" data-state=\"running\" data-outcome=\"\"", "gates</dt><dd>build", "href=\"/tasks/build.1?uuid=u1\"",
				"href=\"/tasks/build.1/handin/" + sha + "?uuid=u1\"", "name=\"revision\" value=\"0\"", "name=\"task\" value=\"build.1\"", "Approve aaaaaaa", "Reject aaaaaaa", "data-sig="}, nil},
		{"the task's next step is the decision, not a review", call{"GET", "/tasks/build.1", nil, nil}, 200,
			[]string{"Step go of a workflow awaits your decision on aaaaaaa", ">Open the hand-in</a>", "class=\"quiet\">Open a review round"}, nil},
		{"so is the first need its row shows", call{"GET", "/ui/tree", nil, nil}, 200, []string{"\"needs\":[\"step go of a workflow awaits your decision on aaaaaaa\""}, nil},
		{"a refresh is the state alone", call{"GET", page, map[string]string{"HX-Request": "true"}, nil}, 200, []string{"id=\"workflow-state\""}, []string{"<html"}},
		{"an id no run can have is 404", call{"GET", "/workflows/nope", nil, nil}, 404, []string{"Nothing here"}, nil},
		{"a run that is not there is 404", call{"GET", "/workflows/" + task.NewUUID(), nil, nil}, 404, []string{"Nothing here"}, nil},
		{"a cross-origin decision is refused", call{"POST", decide, cross, form()}, 403, nil, nil},
		{"a decision without its revision is 400", call{"POST", decide, hx, form("revision", "")}, 400, []string{"revision"}, nil},
		{"a decision that is neither is 400", call{"POST", decide, hx, form("decision", "maybe")}, 400, []string{"approve or reject"}, nil},
		{"a decision on another hand-in is refused", call{"POST", decide, hx, form("sha", strings.Repeat("b", 40))}, 409, []string{"not " + strings.Repeat("b", 40)}, nil},
		{"a decision on another attempt is refused", call{"POST", decide, hx, form("task", "build.2")}, 409, []string{"not build.2"}, nil},
		{"a decision on a task step is refused", call{"POST", page + "/steps/build/decide", hx, form()}, 409, []string{"only an approval step"}, nil},
		{"a confirmation without its request is 400", call{"POST", confirm, hx, conf("")}, 400, []string{"request"}, nil},
		{"a forged request is refused", call{"POST", confirm, hx, conf(task.NewUUID())}, 409, []string{"outcome-refused", "no pending request"}, nil},
		{"a request a newer one replaced is refused", call{"POST", confirm, hx, conf(replaced)}, 409, []string{"no pending request " + replaced}, nil},
		{"the bound confirmation approves", call{"POST", confirm, hx, conf(approve)}, 200, []string{"Approved go", "build.1", "aaaaaaa"}, nil},
		{"the same confirmation again is refused", call{"POST", confirm, same, conf(approve)}, 409,
			[]string{"<!doctype html>", "not awaiting", "href=\"" + page + "\""}, nil},
		{"a new request after the decision is refused", call{"POST", decide, hx, form("revision", "1")}, 409, []string{"not awaiting"}, nil},
		{"the run shows the decision", call{"GET", page, nil, nil}, 200,
			[]string{"data-step=\"go\" data-state=\"done\" data-outcome=\"approved\"", "No step awaits a decision"}, []string{"name=\"revision\""}},
	} {
		res, body := do(t, browser, r.srv, c.c)
		if res.StatusCode != c.code {
			t.Errorf("%s: status %d, want %d: %s", c.name, res.StatusCode, c.code, body)
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(body, w) {
				t.Errorf("%s: body lacks %q", c.name, w)
			}
		}
		for _, w := range c.absent {
			if strings.Contains(body, w) {
				t.Errorf("%s: body has %q", c.name, w)
			}
		}
		if c.name == "a run that is not there is 404" {
			// Every read and refusal so far left the run undecided.
			got, err := formula.ReadRun(task.Env{Home: r.h}, run.ID)
			noErr(t, err)
			if g := got.Steps[1]; len(g.Attempts) != 0 || g.Pending == nil || g.Pending.ID != approve {
				t.Fatalf("reading the run changed its decisions: %+v", g)
			}
		}
	}
	if bad := unsafeIDs(body); len(bad) > 0 {
		t.Errorf("run page ids %v", bad)
	}
	// What a step's task does now: its time and agent, what waits on the Human, and the way there.
	noErr(t, os.MkdirAll(string(d.Seat("writer-1")), 0o700))
	noErr(t, store.WriteYAML(d.Seat("writer-1").SeatYAML(), taskdir.Seat{Role: "writer", Harness: "fake", Gen: 1}))
	for _, ev := range []taskdir.Event{{Kind: taskdir.EventTaskStarted, Time: time.Now().Add(-125 * time.Minute)}, {Kind: taskdir.EventSeatLaunched, Seat: "writer-1", Harness: "fake"}} {
		_, err := d.AppendEvent(ev)
		noErr(t, err)
	}
	do(t, browser, r.srv, call{"GET", "/ui/tree", nil, nil})
	_, body = do(t, browser, r.srv, call{"GET", page, nil, nil})
	for _, want := range []string{"aria-label=\"build, task, needs you, fake · 2h 5m\"", "data-need=\"build\"", "href=\"/tasks/build.1/seats/writer-1/chat\">writer-1 exited</a>",
		"href=\"/tasks/build.1/seats/writer-1/terminal\"", "href=\"/tasks/build.1/handin/" + sha + "?uuid=u1\" aria-label=\"Changes of build\"", "aria-label=\"go, approval, done approved\""} {
		if !strings.Contains(body, want) {
			t.Errorf("run page of a live step lacks %q: %s", want, body)
		}
	}
	if strings.Contains(body, "awaits your decision on") {
		t.Error("the build step repeats what its approval step says")
	}
	fix := repairing(t, r.h)
	if _, body := do(t, browser, r.srv, call{"GET", "/workflows/" + fix.ID, nil, nil}); !strings.Contains(body, "data-repair>1 of 2 used, due: a repair is in progress or was interrupted<") {
		t.Errorf("run page lacks the repair: %s", body)
	}

	const create = "/workflows/new/ship"
	noErr(t, os.MkdirAll(r.h.Formulas(), 0700))
	path := r.h.Formulas("ship.yaml")
	definition := "name: ship\nvars: {topic: {}, tag: {default: alpha}}\nsteps: [{id: build, brief: 'Build ${topic} [${tag}]'}, {id: ok, kind: approval, of: build}]\n"
	noErr(t, os.WriteFile(path, []byte(definition), 0600))
	noErr(t, os.WriteFile(r.h.Formulas("broken.yaml"), []byte("["), 0600))
	noErr(t, os.WriteFile(r.h.Formulas("plan-1.yaml"), []byte("name: plan-1\nplan: {id: 838a01ea-7517-4c05-a4f8-c92aba805da1, project: app, goal: 'fix <it>'}\nsteps: [{id: build, brief: b}, {id: ok, kind: approval, of: build}]\n"), 0600))
	if _, list := do(t, browser, r.srv, call{"GET", "/workflows", nil, nil}); !strings.Contains(list[max(0, strings.Index(list, "data-plans")):], "Run plan-1</a> <a class=\"link end\" href=\"/workflows/edit/plan-1\" aria-label=\"Edit plan-1\">Edit</a></p><p>fix &lt;it&gt;</p>") || strings.Count(list, "Run plan-1") != 1 {
		t.Fatalf("plans are not listed apart: %s", list)
	}
	// One that had its run can be neither run again nor saved.
	had := formula.Run{ID: "838a01ea-7517-4c05-a4f8-c92aba805da1", Formula: "plan-1", Project: "app", Branch: "munsu/run-838a01ea-7517-4c05-a4f8-c92aba805da1", Base: sha, Head: sha,
		Steps: []formula.RunStep{{Step: formula.Step{ID: "build", Brief: "b"}, Attempts: []formula.Attempt{{N: 1, Task: "build.3", UUID: "u3", Queued: true}}}}}
	noErr(t, os.MkdirAll(r.h.FormulaRuns(had.ID), 0o700))
	noErr(t, store.WriteYAML(r.h.FormulaRuns(had.ID, "run.yaml"), had))
	if _, list := do(t, browser, r.srv, call{"GET", "/workflows", nil, nil}); !strings.Contains(list, "href=\"/workflows/"+had.ID+"\">Open the run of plan-1</a>") || strings.Contains(list, "/new/plan-1") || strings.Contains(list, "/edit/plan-1") {
		t.Fatalf("a plan that had its run: %s", list)
	}
	if _, list := do(t, browser, r.srv, call{"GET", "/workflows", nil, nil}); !strings.Contains(list, create) || !strings.Contains(list, "broken:") || strings.Contains(list, "/new/broken") {
		t.Fatalf("formula list %s", list)
	}
	// The page a plan is started from shows what is approved: the digest it posts is of that text.
	const key = "ghp_0123456789abcdefghij"
	hostile := "ship <b>it</b> \\e[31m" + key
	noErr(t, os.WriteFile(r.h.Formulas("plan-2.yaml"), []byte("name: plan-2\nplan: {id: "+task.NewUUID()+", project: zed, goal: \"the goal: "+hostile+"\"}\nsteps:\n"+
		"  - {id: a, brief: \"short: "+hostile+"\", layout: \"solo \\e[31m"+key+"\", profile: fast}\n  - {id: b, needs: [a], brief: \""+strings.Repeat("long ", briefOpen/5)+hostile+"\"}\n  - {id: c, needs: [a, b], join: any, brief: c}\n  - {id: ok, kind: approval, of: a}\n"), 0o600))
	d2, err := formula.Load(r.h, "plan-2")
	noErr(t, err)
	_, planPage := do(t, browser, r.srv, call{"GET", "/workflows/new/plan-2", nil, nil})
	for _, want := range []string{"the goal: ship &lt;b&gt;it&lt;/b&gt; [redacted]</p>", "<details class=\"brief\" open><summary>Brief of a</summary>", "short: ship &lt;b&gt;it&lt;/b&gt; [redacted]</pre>",
		"<details class=\"brief\"><summary>Brief of b</summary>", "long ship &lt;b&gt;", "<dt>layout</dt><dd>solo [redacted]<", "a, b (any)", "<dt>profile</dt><dd>fast<", "waits for your decision", "value=\"" + d2.Digest + "\"", "<option value=\"zed\">"} {
		if !strings.Contains(planPage, want) {
			t.Errorf("the page of a plan lacks %q: %s", want, planPage)
		}
	}
	for _, no := range []string{key, "\x1b", "<b>", "<dt>repairs", "<dt>retries", "<option value=\"app\""} {
		if strings.Contains(planPage, no) {
			t.Errorf("the page of a plan has %q: %s", no, planPage)
		}
	}
	noErr(t, os.Remove(r.h.Formulas("plan-2.yaml")))
	_, pageBody := do(t, browser, r.srv, call{"GET", create, nil, nil})
	id, digest := hiddenField(t, pageBody, "id"), hiddenField(t, pageBody, "digest")
	if !strings.Contains(pageBody, "alpha") || !strings.Contains(pageBody, "required") {
		t.Fatal("missing variable defaults or required marker")
	}
	retry := "/workflows/" + id + "/steps/build/retry"
	for _, route := range []string{create, retry} {
		if res, _ := do(t, browser, r.srv, call{"POST", route, cross, nil}); res.StatusCode != 403 {
			t.Errorf("cross-origin %s: %d", route, res.StatusCode)
		}
	}
	noErr(t, os.WriteFile(r.h.Harnesses("other.yaml"), []byte("name: other\nversion_cmd: [echo, 1.2.3]\ncommand: [other]\nisolate: {argv: [--isolated]}\n"), 0600))
	r.down()
	cfg, err := os.ReadFile(r.h.Config())
	noErr(t, err)
	noErr(t, os.WriteFile(r.h.Config(), append(cfg, "    worktree: git-worktree\n"...), 0o600))
	unfinished := task.NewUUID()
	noErr(t, os.MkdirAll(r.h.FormulaRuns(unfinished), 0700))
	input := url.Values{"id": {id}, "digest": {digest}, "project": {"app"}, "harness": {"fake"}, "var.topic": {"<private>"}, "var.tag": {""}}
	for _, tc := range []struct {
		key, value string
		code       int
		want       []string
	}{
		{"id", "", 400, []string{"invalid"}},
		{"var.topic", "", 400, []string{"missing variable"}},
		{"project", "", 400, []string{"&lt;private&gt;"}},
		{"harness", "other", 409, []string{"live pass"}},
		{"var.tag", "", 201, []string{"watcher is stopped"}},
		{"id", unfinished, 201, []string{"/workflows/" + unfinished}},
		{"id", id, 200, []string{"already submitted", "/workflows/" + id}},
	} {
		old := input.Get(tc.key)
		input.Set(tc.key, tc.value)
		res, out := do(t, browser, r.srv, call{"POST", create, same, input})
		input.Set(tc.key, old)
		if res.StatusCode != tc.code || strings.Contains(out, "<private>") || strings.Contains(out, "/workflows/"+unfinished) != (tc.value == unfinished) {
			t.Fatalf("%s want %d got %d %s", tc.key, tc.code, res.StatusCode, out)
		}
		for _, token := range tc.want {
			if !strings.Contains(out, token) {
				t.Errorf("%s: body lacks %q", tc.key, token)
			}
		}
	}
	noErr(t, os.WriteFile(path, []byte(definition+"# edited\n"), 0600))
	input.Set("id", task.NewUUID())
	if res, out := do(t, browser, r.srv, call{"POST", create, hx, input}); res.StatusCode != 409 || !strings.Contains(out, "open the form again") {
		t.Fatalf("changed %d %s", res.StatusCode, out)
	}
	e := task.Env{Home: r.h}
	created, err := formula.ReadRun(e, id)
	noErr(t, err)
	if created.Steps[0].Brief != "Build <private> []" || strings.Contains(r.logs.String(), "private") {
		t.Fatal("variable lost or logged")
	}
	noErr(t, task.CancelQueued(e, created.Steps[0].Task))
	_, failed := do(t, browser, r.srv, call{"GET", "/workflows/" + id, nil, nil})
	attempt := hiddenField(t, failed, "attempt")
	// serve reaches the project's pane host here; the watcher, which starts the step, does not.
	cfg, err = os.ReadFile(r.h.Config())
	noErr(t, err)
	noErr(t, os.WriteFile(r.h.Config(), append(cfg, "    host: rex\n"...), 0o600))
	r.up(t)
	b, err := beat.ReadBeat(r.h)
	noErr(t, err)
	noErr(t, os.MkdirAll(r.h.Layouts(), 0o700))
	noErr(t, os.WriteFile(r.h.Layouts("quiet.yaml"), []byte("name: quiet\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md, headless: true, worktree: git-worktree}\n"), 0o600))
	e.Config, err = config.Load(r.h)
	noErr(t, err)
	refused := beat.Host{At: b.Time, Why: "no rex for the watcher", Step: "start it there"}
	old := refused
	old.At = b.Time.Add(-beat.StaleAfter - time.Second)
	for _, tc := range []struct {
		name, layout string
		host         beat.Host
		warns        bool
	}{
		{"a host that answered", "", beat.Host{At: b.Time}, false},
		{"an old refusal", "", old, false},
		{"a refusal, all steps headless", "quiet", refused, false},
		{"a refusal, a step in a pane", "", refused, true},
	} {
		b.Hosts = map[string]beat.Host{"rex": tc.host}
		noErr(t, store.WriteYAML(r.h.WatchBeat(), b))
		run := &formula.Run{Project: "app", Steps: []formula.RunStep{{Step: formula.Step{ID: "build", Layout: tc.layout}}}}
		if got := queuedWorkflow(e, &warnings{}, run, "").Warnings; (len(got) > 0) != tc.warns {
			t.Errorf("%s: warnings %q", tc.name, got)
		}
	}
	for _, tc := range []struct {
		attempt string
		code    int
	}{{"", 400}, {task.NewUUID(), 409}, {attempt, 200}, {attempt, 409}} {
		res, out := do(t, browser, r.srv, call{"POST", retry, hx, url.Values{"attempt": {tc.attempt}}})
		if res.StatusCode != tc.code {
			t.Fatalf("retry want %d got %d %s", tc.code, res.StatusCode, out)
		}
		if tc.code == 200 && !strings.Contains(out, "no rex for the watcher; start it there") {
			t.Errorf("the retry does not say what the watcher found: %s", out)
		}
	}
}

func hiddenField(t *testing.T, body, name string) string {
	t.Helper()
	m := regexp.MustCompile(`name="` + name + `" value="([^"]+)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("missing %s in %s", name, body)
	}
	return m[1]
}

// TestStepWaitsForSlot: a step over max_run_tasks shows who holds the slots, on the run page, the
// board and in the tree, and needs nobody.
func TestStepWaitsForSlot(t *testing.T) {
	r := newActionRig(t)
	browser := client(t)
	was, err := os.ReadFile(r.h.Config())
	noErr(t, err)
	noErr(t, os.WriteFile(r.h.Config(), append(was, "max_run_tasks: 1\n"...), 0o600))
	id := task.NewUUID()
	noErr(t, os.MkdirAll(r.h.FormulaRuns(id), 0o700))
	noErr(t, store.WriteYAML(r.h.FormulaRuns(id, "run.yaml"), formula.Run{ID: id, Formula: "ship", Project: "app", Branch: "munsu/run-" + id, Base: r.sha, Head: r.sha, Steps: []formula.RunStep{
		{Step: formula.Step{ID: "build", Brief: "b"}, Attempts: []formula.Attempt{{N: 1, Task: "build.1", UUID: "u1", Queued: true}}},
		{Step: formula.Step{ID: "docs", Brief: "b"}, Attempts: []formula.Attempt{{N: 1, Task: "docs.1", UUID: "u2", Queued: true}}},
	}}))
	d := taskdir.Dir(r.h.Tasks("build.1"))
	noErr(t, os.MkdirAll(string(d), 0o700))
	noErr(t, store.WriteYAML(d.TaskYAML(), task.Task{ID: "build.1", UUID: "u1", Project: "app", Workflow: id + "/build"}))
	noErr(t, os.WriteFile(d.LayoutYAML(), []byte("name: solo\nroles:\n  writer: {count: 1, access: write, hand_in: true}\n"), 0o600))
	noErr(t, store.WriteYAML(r.h.Queue(), []map[string]any{{"id": "docs.1", "uuid": "u2", "brief": "b", "layout": "solo", "project": "app", "host": "tmux", "workflow": id + "/docs"}}))
	const why = "its run is at max_run_tasks 1, with step build live"
	for _, c := range []struct{ path, want, need string }{
		{"/workflows/" + id, "<p class=\"note\">" + why + "</p>", "data-need=\"docs"},
		{"/ui/tree", "\"state\":\"waits: " + why + "\",\"sha\":\"\",\"needs\":[]", "never starts by itself"},
		{"/ui/tree", "\"id\":\"docs.1\",\"uuid\":\"\",\"name\":\"ship · docs (" + id[:6] + ")\"", "\"name\":\"\""},
		{"/tasks", "queued</dt><dd>1<", ">docs.1</a>"},
	} {
		if res, body := do(t, browser, r.srv, call{"GET", c.path, nil, nil}); res.StatusCode != 200 || !strings.Contains(body, c.want) || strings.Contains(body, c.need) {
			t.Errorf("%s: %d, want %q and no %q: %s", c.path, res.StatusCode, c.want, c.need, body)
		}
	}
}

// TestRepairNeeds: a failed round, or a hand-in the checks refuse, that munsu repairs needs nobody on any page, which say what munsu
// does; one it does not take further stays a need, beside a hold of its writer.
func TestRepairNeeds(t *testing.T) {
	r := newActionRig(t)
	browser := client(t)
	run := repairing(t, r.h)
	d := taskdir.Dir(r.h.Tasks("build.2"))
	w, file := d.Seat("writer-1"), r.h.FormulaRuns(run.ID, "run.yaml")
	layout, err := os.ReadFile(d.LayoutYAML())
	noErr(t, err)
	noErr(t, os.MkdirAll(w.AnsweredHandin(), 0o700))
	answer := func(sha, result string) {
		noErr(t, store.WriteYAML(filepath.Join(w.AnsweredHandin(), "a"), taskdir.Answer{Handin: taskdir.Handin{Sha: sha, Gen: 1}, Result: result}))
	}
	config, err := os.ReadFile(r.h.Config())
	noErr(t, err)
	noErr(t, os.WriteFile(r.h.Config(), append(config, "    required_checks: [{name: lint, command: [lint]}]\n"...), 0o600))
	// refuse has the checks refuse a hand-in newer than the failed round's.
	newer := strings.Repeat("d", 40)
	refuse := func(exit int) {
		answer(newer, "refused: required checks blocked it")
		noErr(t, d.WriteChecks(taskdir.CheckRecord{UUID: "u2", Sha: newer, Results: []taskdir.CheckResult{{Name: "lint", Command: []string{"lint"}, ExitCode: exit}}}))
	}
	used := func(s *formula.RunStep) { s.Repair = 1 }
	seat := func(gen, collected int) {
		noErr(t, store.WriteYAML(w.SeatYAML(), taskdir.Seat{Role: "writer", Gen: gen, Collected: collected}))
	}
	unclaimed := func(s *formula.RunStep) { s.Repairs = nil }
	hold := func() { noErr(t, os.WriteFile(w.Hold(), nil, 0o600)) }
	rounds := func() {
		noErr(t, os.WriteFile(d.LayoutYAML(), append(slices.Clone(layout), "limits: {max_rounds: 1}\n"...), 0o600))
	}
	const failed, held, blocked = "round 1 failed on ccccccc", "writer-1 is on hold", "hand-in ddddddd is blocked by required checks: lint (exit "
	for _, c := range []struct {
		name  string
		step  func(*formula.RunStep)
		set   func()
		needs []string
		says  string
	}{
		{"due", nil, nil, nil, "1 of 2 used, due"},
		{"running", nil, func() { seat(2, 1) }, nil, "1 of 2 used, running"},
		{"waiting", unclaimed, func() { seat(1, 0) }, nil, "0 of 2 used, waiting"},
		{"ended", nil, func() { seat(2, 2) }, []string{failed}, ""},
		{"on hold", unclaimed, hold, []string{failed, held}, ""},
		{"stuck", unclaimed, func() { rounds(); hold() }, []string{failed, held}, ""},
		{"refused, due", nil, func() { refuse(2) }, nil, "1 of 2 used, due"},
		{"refused, used up", used, func() { refuse(2) }, []string{blocked + "2)"}, ""},
		{"refused, on hold", nil, func() { refuse(2); hold() }, []string{blocked + "2)", held}, ""},
		{"refused, stuck", nil, func() { refuse(2); rounds() }, []string{blocked + "2)"}, ""},
		{"refused, a check that could not run", nil, func() { refuse(127) }, []string{blocked + "127)"}, ""},
		{"refused, no repair", func(s *formula.RunStep) { s.Repair, s.Repairs = 0, nil }, func() { refuse(2) }, []string{blocked + "2)"}, ""},
		{"refused, a run that does not read", nil, func() { refuse(2); noErr(t, os.WriteFile(file, []byte("["), 0o600)) }, []string{blocked + "2)"}, ""},
		{"refused, the first hand-in", unclaimed, func() { refuse(2); noErr(t, os.Remove(d.Round())); noErr(t, os.Remove(d.HandedIn())) }, nil, "0 of 2 used, due"},
		{"no repair", func(s *formula.RunStep) { s.Repair, s.Repairs = 0, nil }, nil, []string{failed}, ""},
		{"a held step", func(s *formula.RunStep) { s.Attempts[1].Replaced = &formula.Replaced{Error: "it does not stop"} }, nil, []string{failed}, ""},
		{"a run that does not read", nil, func() { noErr(t, os.WriteFile(file, []byte("["), 0o600)) }, []string{failed}, ""},
	} {
		at := run
		at.Steps = slices.Clone(run.Steps)
		at.Steps[0].Attempts = []formula.Attempt{{N: 1, Task: "build.1", UUID: "u1", Withdrawn: true}, {N: 2, Task: "build.2", UUID: "u2", Queued: true}}
		if c.step != nil {
			c.step(&at.Steps[0])
		}
		noErr(t, store.WriteYAML(file, at))
		noErr(t, os.WriteFile(d.LayoutYAML(), layout, 0o600))
		seat(1, 1)
		_ = os.Remove(w.Hold())
		answer(run.Steps[0].Repairs[0].Sha, "ok")
		noErr(t, d.WriteHandedIn(run.Steps[0].Repairs[0].Sha))
		noErr(t, os.WriteFile(d.Round(), []byte("1 "+run.Steps[0].Repairs[0].Sha+" open\n1 "+run.Steps[0].Repairs[0].Sha+" FAIL\n"), 0o600))
		if c.set != nil {
			c.set()
		}
		get := func(path string) string {
			_, body := do(t, browser, r.srv, call{"GET", path, nil, nil})
			return html.UnescapeString(body)
		}
		get("/ui/tree") // read now, as the run page takes a tree up to a second old
		var one treeRun
		noErr(t, json.Unmarshal([]byte(get("/ui/runs/build.2")), &one))
		if !slices.Equal(one.Needs, append([]string{}, c.needs...)) || !strings.Contains(one.State, c.says) {
			t.Errorf("%s: needs %q, state %q, want %q", c.name, one.Needs, one.State, c.needs)
		}
		listed := strings.Join(c.needs, "; ")
		if home := get("/tasks"); strings.Count(home, "data-need=\"build.2\"") != min(1, len(c.needs)) || !strings.Contains(home, listed) {
			t.Errorf("%s: the overview wants %q: %s", c.name, listed, home)
		}
		advice := "munsu repairs it, " + c.says
		if page := get("/tasks/build.2"); strings.Contains(page, advice) != (c.needs == nil) || c.needs == nil && strings.Contains(page, "end the writer what to fix") {
			t.Errorf("%s: the task page says %q wrongly: %s", c.name, advice, page)
		}
		if page := get("/workflows/" + run.ID); !strings.HasSuffix(c.name, "does not read") && strings.Contains(page, "data-need=\"build\"") != (c.needs != nil) {
			t.Errorf("%s: the run page's needs: %s", c.name, page)
		}
	}
	// A repair of another commit, or of none, is not of the hand-in the checks refuse, nor does the
	// failed round before it come up.
	for sha, needs := range map[string]int{newer: 0, strings.Repeat("e", 40): 1, "": 1} {
		c := card{Lane: laneChanges, State: failed, run: &snapshot.Task{Run: &task.Task{}}}
		c.failed(&task.Blocked{Sha: newer}, &formula.RepairStatus{Sha: sha, State: formula.RepairWaiting})
		if got := (&server{}).treeRunOf(c, func(string) bool { return true }).Needs; len(got) != needs || strings.Contains(strings.Join(got, ""), failed) {
			t.Errorf("a repair of %q: needs %q", sha, got)
		}
	}
}

// TestStepsNowSettled: the tree may be older than the run, so what it says of a step that has
// ended since never covers the run's own state.
func TestStepsNowSettled(t *testing.T) {
	s := &server{}
	s.tree.data, s.tree.at = []byte("{}"), time.Now().Add(time.Hour)
	s.tree.runs = []treeRun{{ID: "build.1", UUID: "u1", Live: true, Needs: []string{"writer-1 exited"}}}
	for state, needs := range map[formula.State]int{formula.StateRunning: 1, formula.StateFailed: 0} {
		v := workflowView{Tone: "bad", Steps: []stepView{{ID: "build", Kind: string(formula.KindTask), State: string(state), Shown: string(state), Task: "build.1", uuid: "u1"}}}
		s.stepsNow(task.Env{Home: store.Home{Root: t.TempDir()}}, &v)
		if len(v.Needs) != needs || (v.Tone == "warn") != (needs == 1) || (v.Steps[0].Shown == "needs you") != (needs == 1) {
			t.Errorf("%s step: %+v, want %d needs", state, v, needs)
		}
	}
	// A run that ended keeps its span though its record is gone; a live one is read each time.
	ended := task.Span{Start: time.Now().Add(-3 * time.Hour), End: time.Now(), Harness: "fake", First: true}
	s.spans.m = map[string]task.Span{"u9": ended}
	sv := workflowView{Steps: []stepView{{ID: "look", Kind: string(formula.KindTask), State: "done", Task: "look.1", uuid: "u9"}}}
	s.stepsNow(task.Env{Home: store.Home{Root: t.TempDir()}}, &sv)
	if sv.Steps[0].Took != "3h 0m" || sv.Steps[0].Harness != "first agent fake" {
		t.Errorf("ended step: %+v", sv.Steps[0])
	}
	// A full cache takes the span of another ended run and does not grow past its bound.
	e, name := task.Env{Home: store.Home{Root: t.TempDir()}}, "old.1."+strconv.FormatInt(time.Now().Unix(), 10)
	old := taskdir.Dir(e.Home.Done(name))
	noErr(t, task.IndexDone(e, name))
	noErr(t, os.MkdirAll(string(old), 0o700))
	noErr(t, store.WriteYAML(old.TaskYAML(), task.Task{ID: "old.1", UUID: "u8", Project: "app"}))
	noErr(t, os.WriteFile(old.LayoutYAML(), []byte("name: solo\nroles:\n  writer: {count: 1, access: write, hand_in: true}\n"), 0o600))
	for i := range spansKept {
		s.spans.m["full"+strconv.Itoa(i)] = ended
	}
	delete(s.spans.m, "u9")
	if sp, err := s.spans.of(e, "old.1", "u8"); err != nil || sp.End.IsZero() || s.spans.m["u8"] != sp || len(s.spans.m) > spansKept {
		t.Errorf("a full cache: span %+v, %v, %d kept", sp, err, len(s.spans.m))
	}
	// A step's error is a provider's words or git's: no control and no key of it is shown.
	const key = "ghp_0123456789abcdefghij"
	said := workflowOf(&formula.Run{Steps: []formula.RunStep{{Step: formula.Step{ID: "build"}, State: formula.StateHeld, Error: "refused \x1b[31m" + key}}}, "")
	if all := said.Steps[0].Why + said.Needs[0].Text; strings.Count(all, "refused ") != 2 || strings.Contains(all, "\x1b") || strings.Contains(all, key) {
		t.Errorf("a step's error is shown as %q", all)
	}
	// A held step says itself what it waits for.
	v := workflowOf(&formula.Run{Steps: []formula.RunStep{{Step: formula.Step{ID: "build"}, State: formula.StateHeld, Error: "it\nconflicts"}}}, "")
	if len(v.Needs) != 1 || v.Needs[0].Step != "build" || v.Needs[0].Text != "it conflicts" || v.Tone != "warn" || v.Steps[0].Shown != "needs you" || v.Steps[0].Tone != "warn" {
		t.Errorf("held step: %+v", v)
	}
	// It is not counted as awaiting: the run's row prints its state in that state's tone, and says
	// beside it that the run needs the Human.
	var listed strings.Builder
	noErr(t, workflowsPage(workflowsView{Runs: []workflowRow{v.row()}}).Render(t.Context(), &listed))
	if l := listed.String(); !strings.Contains(l, "pill-live\">running<") || !strings.Contains(l, "pill-warn\">needs you<") {
		t.Errorf("the row of a run with a held step: %s", l[max(0, strings.Index(l, "data-workflow")):])
	}
	// What munsu merged, could not merge or dropped of a run, and which steps fail it.
	sha, merge := strings.Repeat("a", 40), strings.Repeat("d", 40)
	at := []formula.Attempt{{N: 1, Task: "t.1", UUID: "u1"}}
	run := &formula.Run{Branch: "munsu/run-1", Base: sha, Head: merge, Steps: []formula.RunStep{
		{Step: formula.Step{ID: "ok"}, State: formula.StateDone, Attempts: at, Integration: &formula.Integration{UUID: "u1", Sha: sha, Merge: merge, State: formula.Merged}},
		{Step: formula.Step{ID: "clash"}, State: formula.StateHeld, Attempts: at, Error: "it conflicts", Integration: &formula.Integration{UUID: "u1", Sha: sha, State: formula.Merging, Conflicts: []string{"a<b>\x1b[31m.go"}, Error: "it conflicts"}},
		{Step: formula.Step{ID: "again"}, State: formula.StateRunning, Error: "then starts a new attempt", Attempts: at, Integration: &formula.Integration{UUID: "u0", Sha: sha, Merge: merge, State: formula.Merged}},
		{Step: formula.Step{ID: "gone"}, State: formula.StateDropped, Task: "t.1", Attempts: at, Error: "its task still runs", Dropped: &formula.Dropped{UUID: "u1", Sha: sha, Gate: "rv", Outcome: formula.OutcomeFail, Error: "dirty"}},
		{Step: formula.Step{ID: "bad"}, State: formula.StateFailed},
		{Step: formula.Step{ID: "after"}, State: formula.StateBlocked},
	}}
	var out strings.Builder
	v = workflowOf(run, "")
	noErr(t, workflowState(v).Render(t.Context(), &out))
	for _, want := range []string{"munsu/run-1", "title=\"" + merge + "\" data-head>ddddddd<", "data-merge>merged as <span class=\"mono\" title=\"" + merge + "\">ddddddd<", "data-merge>not merged <",
		"<span class=\"mono\">a&lt;b&gt;.go</span>", "data-dropped>rv ended fail: dropped, its work is not in this run&#39;s branch<", "/tasks/t.1/handin/" + sha, "data-need=\"gone\"", "<p class=\"note\">then starts a new attempt</p>", "href=\"#step-bad\">bad</a>"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("run page lacks %q: %s", want, out.String())
		}
	}
	if v.Steps[2].Merge != "" || v.Steps[2].Shown != "running" || !slices.Equal(v.Failed, []string{"bad"}) {
		t.Errorf("an old attempt's merge %q, failed %q", v.Steps[2].Merge, v.Failed)
	}
}

// TestRunResult: a settled run stands among what awaits the Human until its result is approved at
// the sha on the page, with the notes above the button, what it changes as text and then the merge
// command. A read approves nothing.
func TestRunResult(t *testing.T) {
	r := newActionRig(t)
	browser := client(t)
	hx := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin", "HX-Request": "true"}
	id := task.NewUUID()
	c, err := config.Load(r.h)
	noErr(t, err)
	repo := c.Projects["app"].Path
	branch := "munsu/run-" + id
	git(t, repo, "switch", "-q", "-c", branch)
	name := "a <b>\x1b[31m.txt"
	noErr(t, os.WriteFile(filepath.Join(repo, name), []byte("<i>new\x1b[31m\n"), 0o600))
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-q", "-m", "work")
	head := git(t, repo, "rev-parse", "HEAD")
	git(t, repo, "switch", "-q", "main")
	noErr(t, os.MkdirAll(r.h.FormulaRuns(id), 0o700))
	dropped := formula.RunStep{Step: formula.Step{ID: "try", Brief: "b"}, Attempts: []formula.Attempt{{N: 1, Task: "try.1", UUID: "u1", Queued: true}},
		Dropped: &formula.Dropped{UUID: "u1", Sha: strings.Repeat("c", 40), Gate: "rv", Outcome: formula.OutcomeFail}}
	noErr(t, store.WriteYAML(r.h.FormulaRuns(id, "run.yaml"), formula.Run{ID: id, Formula: "ship", Project: "app", Branch: branch, BaseBranch: "main", Base: r.sha, Head: head, Steps: []formula.RunStep{dropped}}))
	page := "/workflows/" + id
	get := func(path string, code int, want ...string) string {
		t.Helper()
		res, body := do(t, browser, r.srv, call{"GET", path, nil, nil})
		if res.StatusCode != code {
			t.Fatalf("%s: %d %s", path, res.StatusCode, body)
		}
		for _, w := range want {
			if !strings.Contains(body, w) {
				t.Fatalf("%s lacks %q: %s", path, w, body)
			}
		}
		if strings.Contains(body, "\x1b") || strings.Contains(body, "<b>") || strings.Contains(body, "<i>new") {
			t.Fatalf("%s holds raw text: %q", path, body)
		}
		return body
	}
	accept := func(sha string, h map[string]string, code int, want string) {
		t.Helper()
		res, body := do(t, browser, r.srv, call{"POST", "/workflows/accept/" + id, h, url.Values{"sha": {sha}}})
		if res.StatusCode != code || !strings.Contains(body, want) {
			t.Fatalf("accept %s: %d %s", sha, res.StatusCode, body)
		}
	}
	get("/workflows", 200, "1 awaiting you", "pill-warn\">awaiting<")
	get("/ui/tree", 200, "\"awaiting\":1", "\"results\":[{\"id\":\""+id+"\"")
	if home := get("/tasks", 200, "<dt>needs you</dt><dd>1</dd>", "href=\"/workflows/"+id+"#result\">ship ("+id[:6]+")</a> <span>"+html.EscapeString(resultWaits)); strings.Count(home, "data-need=") != 1 {
		t.Fatalf("a result that awaits is not listed once: %s", home)
	}
	body := get(page, 200, "data-need=\"result\"", "pill-warn\" data-run-state=\"awaiting\">awaiting you<", "name=\"sha\" value=\""+head+"\"")
	if note := strings.Index(body, "the work of step try is NOT in the result"); note < 0 || note > strings.Index(body, "Approve result") || strings.Contains(body, "data-merge-command") {
		t.Fatalf("the notes are not above the button, or a merge is offered before the approval: %s", body)
	}
	// A note can name the project's path, whose control and key the page does not show.
	const key = "ghp_0123456789abcdefghij"
	was, err := os.ReadFile(r.h.Config())
	noErr(t, err)
	link, dirty := filepath.Join(t.TempDir(), "r\x1b[31m "+key), filepath.Join(repo, "dirty.txt")
	noErr(t, os.Symlink(repo, link))
	noErr(t, os.WriteFile(dirty, []byte("x"), 0o600))
	noErr(t, os.WriteFile(r.h.Config(), []byte("projects:\n  app:\n    path: "+strconv.Quote(link)+"\n"), 0o600))
	if body := get(page, 200, "1 uncommitted or untracked files"); strings.Contains(body, key) {
		t.Fatalf("a note shows a key: %s", body)
	}
	noErr(t, os.Remove(dirty))
	noErr(t, os.WriteFile(r.h.Config(), was, 0o600))
	list := get("/workflows/changes/"+id, 200, "a &lt;b&gt;.txt</a>", "+1 −0")
	file := regexp.MustCompile(`href="([^"]*path=[^"]*)"`).FindStringSubmatch(list)
	if file == nil {
		t.Fatalf("no file link: %s", list)
	}
	diff := html.UnescapeString(file[1])
	get(diff, 200, "data-diff", "+&lt;i&gt;new\n")
	get(strings.Replace(diff, head, r.sha, 1), 409, "is "+head+", not "+r.sha)
	get("/workflows/changes/"+task.NewUUID(), 404)
	accept(head, map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}, 403, "")
	accept("", hx, 400, "lacks the sha")
	accept(r.sha, hx, 409, "not "+r.sha)
	get(page, 200, "Approve result")
	accept(head, hx, 200, "Result approved")
	if home := get("/tasks", 200, "<dt>needs you</dt><dd>0</dd>"); strings.Contains(home, "data-need=") {
		t.Fatalf("an approved result still needs somebody: %s", home)
	}
	if body := get(page, 200, "is approved.", "data-merge-command>git -C ", "merge --no-ff "+head, "branch -D munsu/run-"+id); strings.Index(body, "branch -D") < strings.Index(body, "merge --no-ff") || strings.Contains(body, "Approve result") || strings.Contains(body, "data-need") {
		t.Fatalf("an approved result still awaits: %s", body)
	}
	if run, err := formula.ReadRun(task.Env{Home: r.h, Config: c, Sys: task.OS()}, id); err != nil || run.Approved == nil || run.Approved.Sha != head || git(t, repo, "rev-parse", "main") != r.sha {
		t.Fatalf("approved %+v, %v", run, err)
	}
}
