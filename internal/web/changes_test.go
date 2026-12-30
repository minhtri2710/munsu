package web

import (
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestChangesRoutes reads a hand-in as the Changes panel does: its files, checks and awaiting
// approval, and one file's diff, all of one run and sha. A decision shows only while an approval
// step of the task's workflow awaits it. Each refusal sits beside the request that answers.
func TestChangesRoutes(t *testing.T) {
	r := newActionRig(t)
	browser := client(t)
	same := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin"}
	if res, body := do(t, browser, r.srv, call{"POST", "/tasks", same, url.Values{"id": {"fix.login"}, "project": {"app"}, "brief": {"fix it"}, "harness": {"fake"}}}); res.StatusCode != 201 {
		t.Fatalf("start: %d %s", res.StatusCode, body)
	}
	e := task.Env{Home: r.h, Sys: task.OS()}
	tk, err := task.Load(e, "fix.login")
	noErr(t, err)
	st, err := tk.SeatDir("soldier-1").Seat()
	noErr(t, err)
	page := "/tasks/fix.login/changes"
	get := func(path string) (int, changesBody, string) {
		t.Helper()
		res, body := do(t, browser, r.srv, call{"GET", path, nil, nil})
		var b changesBody
		if res.StatusCode == 200 {
			noErr(t, json.Unmarshal([]byte(body), &b))
		}
		return res.StatusCode, b, body
	}
	if code, b, body := get(page); code != 200 || b.Sha != "" || len(b.Files) != 0 || b.Checks != nil {
		t.Fatalf("no hand-in: %d %s", code, body)
	}
	// A hand-in the checks hold back is the newest thing the board and the tree say of the run:
	// not that there is none yet, and not an earlier round's failure.
	config, err := os.ReadFile(r.h.Config())
	noErr(t, err)
	noErr(t, os.WriteFile(r.h.Config(), []byte(string(config)+"    required_checks:\n      - {name: lint, command: [lint, it]}\n"), 0o600))
	held, early := strings.Repeat("d", 40), tk.SeatDir("soldier-1").AnsweredHandin()
	noErr(t, tk.Dir().Mkdir(early))
	noErr(t, tk.Dir().WriteChecks(taskdir.CheckRecord{UUID: tk.UUID, Sha: held, Results: []taskdir.CheckResult{{Name: "lint", Command: []string{"lint", "it"}, ExitCode: 2}}}))
	for _, c := range []struct {
		name, old string
		set       func()
	}{
		{"no hand-in before it", "no hand-in yet", func() {}},
		{"a failed round before it", "round 1 failed", func() {
			noErr(t, tk.Dir().AppendRounds(taskdir.Round{N: 1, Sha: strings.Repeat("c", 40), Outcome: taskdir.RoundOpen}, taskdir.Round{N: 1, Sha: strings.Repeat("c", 40), Outcome: taskdir.RoundFail}))
		}},
	} {
		c.set()
		noErr(t, tk.Dir().WriteYAML(filepath.Join(early, "h1"), taskdir.Answer{Handin: taskdir.Handin{Sha: held}, Result: "refused: required checks blocked it"}))
		for _, path := range []string{"/tasks", "/ui/tree"} {
			_, body := do(t, browser, r.srv, call{"GET", path, nil, nil})
			if !strings.Contains(body, "is blocked by required checks") || strings.Contains(body, c.old) || strings.Count(body, "hand-in ddddddd is blocked") > 2 {
				t.Errorf("%s: %s: want the blocked line and not %q: %s", c.name, path, c.old, body)
			}
		}
	}
	noErr(t, os.RemoveAll(early))
	noErr(t, os.Remove(tk.Dir().Round()))
	noErr(t, os.WriteFile(r.h.Config(), config, 0o600))

	noErr(t, os.WriteFile(filepath.Join(st.Tree.Path, "login.go"), []byte("package login\n"), 0o600))
	git(t, st.Tree.Path, "add", "login.go")
	git(t, st.Tree.Path, "commit", "-q", "-m", "fix")
	sha := git(t, st.Tree.Path, "rev-parse", "HEAD")
	noErr(t, tk.TakeHandin(e, sha))
	noErr(t, tk.Dir().WriteChecks(taskdir.CheckRecord{UUID: tk.UUID, Sha: sha, Results: []taskdir.CheckResult{
		{Name: "lint", Command: []string{"sh", "-c", "lint it"}, ExitCode: 3, Output: "<script>x</script>"}}}))

	code, b, body := get(page)
	if code != 200 || b.Sha != sha || b.UUID != tk.UUID || len(b.Files) != 1 || b.Files[0].Path != "login.go" ||
		b.Checks.Passed || b.Checks.Results[0].Exit != 3 || b.Checks.Results[0].Command != "sh -c 'lint it'" || len(b.Decisions) != 0 {
		t.Fatalf("hand-in: %d %s", code, body)
	}

	// The state is the review gate's: a pass counts until the project's command changes, and the
	// record still says what it said.
	noErr(t, tk.Dir().WriteChecks(taskdir.CheckRecord{UUID: tk.UUID, Sha: sha, Passed: true, At: time.Now(), Results: []taskdir.CheckResult{
		{Name: "lint", Command: []string{"lint", "it"}, OK: true}}}))
	for _, c := range []struct{ command, state string }{{"[lint, it]", "passed"}, {"[lint, all]", "stale"}} {
		noErr(t, os.WriteFile(r.h.Config(), []byte(string(config)+"    required_checks:\n      - {name: lint, command: "+c.command+"}\n"), 0o600))
		if code, b, body = get(page); code != 200 || b.Checks.State != c.state || !b.Checks.Passed || b.Checks.At == "" {
			t.Errorf("required %s: %d %s, want the gate %s over a passed record", c.command, code, body, c.state)
		}
	}
	// A hand-in the checks hold back shows on the task page, the tree and the panel until they pass.
	noErr(t, os.WriteFile(r.h.Config(), []byte(string(config)+"    required_checks:\n      - {name: lint, command: [lint, it]}\n"), 0o600))
	answered := tk.SeatDir("soldier-1").AnsweredHandin()
	noErr(t, tk.Dir().Mkdir(answered))
	noErr(t, tk.Dir().WriteYAML(filepath.Join(answered, "r1"), taskdir.Answer{Handin: taskdir.Handin{Sha: sha}, Result: "refused: required checks blocked it"}))
	for _, c := range []struct {
		name string
		ok   bool
	}{{"blocked", false}, {"passed", true}} {
		noErr(t, tk.Dir().WriteChecks(taskdir.CheckRecord{UUID: tk.UUID, Sha: sha, Passed: c.ok, Results: []taskdir.CheckResult{{Name: "lint", Command: []string{"lint", "it"}, OK: c.ok, ExitCode: map[bool]int{false: 2}[c.ok]}}}))
		why := "blocked by required checks: lint (exit 2)"
		for path, mark := range map[string]string{"/tasks/fix.login": why, "/ui/tree": why, "/tasks": why, page: "\"blocked\":{"} {
			_, body := do(t, browser, r.srv, call{"GET", path, nil, nil})
			if strings.Contains(body, mark) == c.ok {
				t.Errorf("%s: %s shows %q: %v", c.name, path, mark, !c.ok)
			}
		}
	}
	noErr(t, os.WriteFile(r.h.Config(), config, 0o600))

	// An approval step of the task's workflow now awaits the lead on this hand-in.
	run := formula.Run{ID: task.NewUUID(), Formula: "gated", Project: "app", Steps: []formula.RunStep{
		{Step: formula.Step{ID: "build", Brief: "b"}, Attempts: []formula.Attempt{{N: 1, Task: "fix.login", UUID: tk.UUID, Queued: true}}},
		{Step: formula.Step{ID: "go", Kind: formula.KindApproval, Of: "build"}},
	}}
	noErr(t, os.MkdirAll(r.h.FormulaRuns(run.ID), 0o700))
	run.Branch, run.Base, run.Head = "munsu/run-"+run.ID, strings.Repeat("b", 40), strings.Repeat("b", 40)
	noErr(t, store.WriteYAML(r.h.FormulaRuns(run.ID, "run.yaml"), run))
	tk.Workflow = run.ID + "/build"
	noErr(t, store.WriteYAML(taskdir.Dir(r.h.Tasks("fix.login")).TaskYAML(), tk))
	code, b, body = get(page + "?uuid=" + tk.UUID + "&sha=" + sha)
	// Several things of one task wait: the overview and the tree count the task once.
	_, overview := do(t, browser, r.srv, call{"GET", "/tasks", nil, nil})
	_, tree := do(t, browser, r.srv, call{"GET", "/ui/tree", nil, nil})
	var seen treeView
	noErr(t, json.Unmarshal([]byte(tree), &seen))
	if len(seen.Runs) != 1 || len(seen.Runs[0].Needs) < 2 || !strings.Contains(overview, "<dt>needs you</dt><dd>1</dd>") ||
		strings.Count(overview, "data-need=") != 1 || !strings.Contains(overview, "<span>"+html.EscapeString(strings.Join(seen.Runs[0].Needs, "; "))+"</span>") {
		t.Errorf("the overview does not show the one task that waits as the tree does: %v: %s", seen.Runs, overview)
	}
	// A time on a page is serve's local time with its offset, its datetime the instant.
	if _, body := do(t, browser, r.srv, call{"GET", "/activity", nil, nil}); !regexp.MustCompile(`datetime="[^"]+">\d{4}-\d\d-\d\d \d\d:\d\d:\d\d [+-]\d\d:\d\d</time>`).MatchString(body) || !strings.Contains(body, "data-zone=\"") {
		t.Errorf("activity times: %s", body)
	}
	// The overview, reviews and agents show the name, with the id in the title; a task of no
	// workflow shows its id, as the rows of TestTaskActions assert.
	for _, path := range []string{"/tasks", "/reviews", "/agents"} {
		if _, body := do(t, browser, r.srv, call{"GET", path, nil, nil}); !strings.Contains(body, "title=\"fix.login\"") || !strings.Contains(body, ">gated · build ("+run.ID[:6]+")</a>") {
			t.Errorf("%s does not name the run: %s", path, body)
		}
	}
	// The workflow's task is named by its formula and step, and a retry and another run differ.
	want := "gated · build (" + run.ID[:6] + ")"
	for _, path := range []string{"/ui/tree", "/ui/runs/fix.login"} {
		if _, body := do(t, browser, r.srv, call{"GET", path, nil, nil}); !strings.Contains(body, "\"name\":\""+want+"\"") {
			t.Errorf("%s does not name the run %q: %s", path, want, body)
		}
	}
	names := map[string]string{}
	workflowNames(&formula.Run{ID: run.ID, Formula: "gated", Steps: []formula.RunStep{
		{Step: formula.Step{ID: "build"}, Attempts: []formula.Attempt{{N: 1, UUID: "a"}, {N: 2, UUID: "b"}}},
		{Step: formula.Step{ID: "go", Kind: formula.KindApproval, Of: "build"}, Attempts: []formula.Attempt{{N: 1, UUID: "a"}}},
	}}, names)
	if names["a"] != want || names["b"] != "gated · build #2 ("+run.ID[:6]+")" {
		t.Errorf("names: %q", names)
	}
	if code != 200 || len(b.Decisions) != 1 || b.Decisions[0] != (decisionBody{run.ID, "go", sha, 0}) {
		t.Fatalf("awaiting: %d %s", code, body)
	}

	// An older hand-in's view offers no decision on the one that awaits.
	noErr(t, tk.Dir().AppendRounds(taskdir.Round{N: 1, Sha: tk.BaseSha, Outcome: taskdir.RoundOpen}))
	if code, b, body = get(page + "?sha=" + tk.BaseSha); code != 200 || b.Sha != tk.BaseSha || len(b.Decisions) != 0 {
		t.Fatalf("an older hand-in: %d %s", code, body)
	}

	file := page + "/file?uuid=" + tk.UUID + "&sha=" + sha + "&path="
	for _, c := range []struct {
		name, path string
		code       int
		want       string
	}{
		{"a listed file's diff", file + "login.go", 200, "\"package login\""},
		{"a file the hand-in does not change", file + "README", 409, "not a changed file"},
		{"a diff without its sha", page + "/file?uuid=" + tk.UUID + "&path=login.go", 400, "run, hand-in and file"},
		{"a diff without its run", page + "/file?sha=" + sha + "&path=login.go", 400, "run, hand-in and file"},
		{"a diff of another run", page + "/file?uuid=" + task.NewUUID() + "&sha=" + sha + "&path=login.go", 404, "why"},
	} {
		if code, _, body := get(c.path); code != c.code || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d %s, want %d with %q", c.name, code, body, c.code, c.want)
		}
	}
}

// TestChangesHandIns shows a live task's hand-ins as the panel reads them: each file with how it
// changed and its counts, its diff lines, the checks record with each check's pass or fail, exit
// and output tail, the empty state with no record, a seat's markup carried as data with its
// escapes stripped, and refusals of a sha that is no hand-in (409), of no sha (400), of an
// unknown task (404). The old hand-in URL opens the workspace.
func TestChangesHandIns(t *testing.T) {
	r := newActionRig(t)
	browser := client(t)
	same := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin"}
	if res, body := do(t, browser, r.srv, call{"POST", "/tasks", same, url.Values{"id": {"fix.login"}, "project": {"app"}, "brief": {"fix it"}, "harness": {"fake"}}}); res.StatusCode != 201 {
		t.Fatalf("start: %d %s", res.StatusCode, body)
	}
	e := task.Env{Home: r.h, Sys: task.OS()}
	tk, err := task.Load(e, "fix.login")
	noErr(t, err)
	st, err := tk.SeatDir("soldier-1").Seat()
	noErr(t, err)
	commit := func(file, body, msg string) string {
		noErr(t, os.WriteFile(filepath.Join(st.Tree.Path, file), []byte(body), 0o600))
		git(t, st.Tree.Path, "add", file)
		git(t, st.Tree.Path, "commit", "-q", "-m", msg)
		return git(t, st.Tree.Path, "rev-parse", "HEAD")
	}
	first := commit("login.go", "package login\n\nfunc Redirect() string { return \"/home\" }\n", "fix the redirect")
	noErr(t, tk.TakeHandin(e, first))
	read := func(path string, v any) {
		t.Helper()
		res, body := do(t, browser, r.srv, call{"GET", path, nil, nil})
		if res.StatusCode != 200 || res.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("%s: %d %s %s", path, res.StatusCode, res.Header.Get("Content-Type"), body)
		}
		noErr(t, json.Unmarshal([]byte(body), v))
	}
	added := func(sha, path string) string {
		t.Helper()
		var d task.FileDiff
		read("/tasks/fix.login/changes/file?uuid="+tk.UUID+"&sha="+sha+"&path="+path, &d)
		var out []string
		for _, l := range d.Lines {
			if l.K == "add" {
				out = append(out, l.T)
			}
		}
		if d.Cut != "" {
			t.Errorf("%s is cut: %s", path, d.Cut)
		}
		return strings.Join(out, "\n")
	}

	var b changesBody
	read("/tasks/fix.login/changes?sha="+first, &b)
	if b.Sha != first || b.Base != tk.BaseSha || b.UUID != tk.UUID || b.Evidence == nil || !strings.Contains(strings.Join(b.Evidence.Partial, " "), "no review round") ||
		len(b.Files) != 1 || b.Files[0] != (task.ChangedFile{Path: "login.go", Status: "added", Add: 3}) ||
		b.Checks.At != "" || b.Checks.Passed || len(b.Checks.Results) != 0 || b.Checks.Note != "" {
		t.Errorf("a hand-in without checks: %+v", b)
	}
	if got := added(first, "login.go"); !strings.Contains(got, "func Redirect() string { return \"/home\" }") {
		t.Errorf("login.go adds %q", got)
	}

	var out strings.Builder
	for i := 1; i <= 50; i++ {
		fmt.Fprintf(&out, "lint line %d\n", i)
	}
	fmt.Fprintf(&out, "login.go:3: <script>alert(1)</script>")
	second := commit("README", "app\nlogin fixed\n", "note the fix")
	noErr(t, tk.Dir().AppendRounds(taskdir.Round{N: 1, Sha: second, Outcome: taskdir.RoundOpen}, taskdir.Round{N: 1, Sha: second, Outcome: taskdir.RoundFail}))
	d := tk.SeatDir("reviewer-1.r1")
	noErr(t, tk.Dir().Mkdir(d.Files()))
	noErr(t, d.WriteMark(taskdir.Mark{Verdict: taskdir.VerdictFail, Rest: "q"}))
	noErr(t, tk.Dir().WriteFile(d.Body("q"), []byte("FINDING F1: login.go:3 <script>bad()</script>\x1b[2J"), 0o600))
	noErr(t, tk.TakeHandin(e, second))
	noErr(t, tk.Dir().WriteChecks(taskdir.CheckRecord{UUID: tk.UUID, Sha: second, Passed: false, At: time.Now(), Results: []taskdir.CheckResult{
		{Name: "unit", Command: []string{"go", "test", "./..."}, OK: true, Output: "ok  app/login 0.01s"},
		{Name: "lint", Command: []string{"sh", "-c", "lint it"}, ExitCode: 3, Output: out.String()},
	}}))
	b = changesBody{}
	read("/tasks/fix.login/changes", &b)
	if b.Sha != second || b.Latest != second || len(b.Files) != 2 || b.Files[0] != (task.ChangedFile{Path: "README", Status: "modified", Add: 1}) {
		t.Errorf("the second hand-in: %+v", b)
	}
	if got := added(second, "README"); got != "login fixed" {
		t.Errorf("README adds %q", got)
	}
	c := b.Checks
	// The project requires no check, so the gate is none, and the record still says it failed.
	if c.State != "none" || c.At == "" || c.Passed || len(c.Results) != 2 || c.Results[0].Name != "unit" || c.Results[0].Command != "go test ./..." ||
		!c.Results[0].OK || c.Results[0].Tail != "ok  app/login 0.01s" {
		t.Fatalf("checks: %+v", c)
	}
	if l := c.Results[1]; l.Name != "lint" || l.OK || l.Exit != 3 || l.Command != "sh -c 'lint it'" || l.TailNote != "last 40 of 51 recorded lines" ||
		!strings.Contains(l.Tail, "lint line 50") || strings.Contains(l.Tail, "lint line 10\n") || !strings.HasSuffix(l.Tail, "<script>alert(1)</script>") {
		t.Errorf("lint: %+v", l)
	}
	if len(b.Rounds) != 1 || len(b.Rounds[0].Verdicts) == 0 || b.Evidence == nil || len(b.Evidence.Reviews) == 0 || len(b.Evidence.Reviews[0].Findings) != 1 {
		t.Fatalf("review: %+v %+v", b.Rounds, b.Evidence)
	}
	if text := b.Evidence.Reviews[0].Findings[0].Text; !strings.Contains(text, "<script>bad()</script>") || strings.Contains(text, "\x1b") {
		t.Errorf("finding text: %q", text)
	}

	for _, c := range []struct {
		name, path string
		code       int
		want       []string
	}{
		{"a sha superseded with no round on it", "/tasks/fix.login/changes?sha=" + first, 409, []string{"is not a hand-in of task fix.login", "open one of its hand-ins"}},
		{"the task's base", "/tasks/fix.login/changes?sha=" + tk.BaseSha, 409, []string{"is not a hand-in"}},
		{"a short sha", "/tasks/fix.login/changes?sha=" + first[:7], 400, []string{"full 40-hex commit sha"}},
		{"an unknown task", "/tasks/no.such/changes?sha=" + first, 404, []string{"\"why\"", "no.such"}},
		{"the task page still links the hand-in", "/tasks/fix.login", 200, []string{"href=\"/tasks/fix.login/handin/" + second + "\""}},
		{"the hand-in URL answers with the workspace", "/tasks/fix.login/handin/" + second + "?uuid=" + tk.UUID, 200, []string{"<!doctype html>", "ui/shell.js"}},
	} {
		res, body := do(t, browser, r.srv, call{"GET", c.path, nil, nil})
		for _, w := range c.want {
			if res.StatusCode != c.code || !strings.Contains(body, w) && !strings.Contains(html.UnescapeString(body), w) {
				t.Errorf("%s: %d %s, want %d with %q", c.name, res.StatusCode, body, c.code, w)
			}
		}
	}
}

// TestOverviewWaiting says that nothing waits only when no task, no line of no task and no unread
// workflow runs stand against it.
func TestOverviewWaiting(t *testing.T) {
	r := newActionRig(t)
	browser := client(t)
	same := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin"}
	if res, body := do(t, browser, r.srv, call{"POST", "/tasks", same, url.Values{"id": {"fix.login"}, "project": {"app"}, "brief": {"fix it"}, "harness": {"fake"}}}); res.StatusCode != 201 {
		t.Fatalf("start: %d %s", res.StatusCode, body)
	}
	var two strings.Builder
	noErr(t, stoppedMail(heldMails([]task.Gone{{Task: "a.one", Unacked: 1}, {Task: "2ad583.1", UUID: "u2", Unacked: 2}}, map[string]string{"u2": "notes · write (2ad583)"})).Render(t.Context(), &two))
	if got := oneLine(regexp.MustCompile("<[^>]*>").ReplaceAllString(two.String(), "")); !strings.Contains(got, "mail: a.one (1), notes · write (2ad583) (2)") {
		t.Errorf("two stopped runs read %q", got)
	}
	const none = "Nothing waits on you"
	var inbox, run string
	hx := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin", "HX-Request": "true"}
	get := func(path string) call { return call{"GET", path, hx, nil} }
	say := func(c call, code int, want, not []string) (body string) {
		t.Helper()
		res, body := do(t, browser, r.srv, c)
		for _, w := range want {
			if !strings.Contains(body, w) {
				t.Errorf("%s %s lacks %q: %s", c.method, c.path, w, body)
			}
		}
		for _, n := range not {
			if strings.Contains(body, n) {
				t.Errorf("%s %s has %q: %s", c.method, c.path, n, body)
			}
		}
		if res.StatusCode != code {
			t.Errorf("%s %s: %d, want %d: %s", c.method, c.path, res.StatusCode, code, body)
		}
		return body
	}
	for _, c := range []struct {
		name string
		set  func()
		want []string
		calm bool
	}{
		{"neither", func() {}, nil, true},
		{"only a watcher that does not run", r.down, []string{"no watcher runs, so hand-ins and mail wait; run munsu service install", "<dt>needs you</dt><dd>0</dd>"}, false},
		{"workflow runs that do not read", func() {
			r.up(t)
			noErr(t, os.WriteFile(r.h.FormulaRuns(), nil, 0o600))
		}, []string{"a decision may wait unseen"}, false},
		{"only a stopped run's mail", func() {
			noErr(t, os.Remove(r.h.FormulaRuns()))
			// As the watcher delivers a seat's mail to the lead.
			inbox = filepath.Join(r.h.Tasks("fix.login"), "seats", "lead", "inbox")
			noErr(t, os.MkdirAll(inbox, 0o700))
			noErr(t, os.WriteFile(filepath.Join(inbox, "11111111-1111-4111-8111-111111111111"), []byte("from: soldier-1\nto: lead\n\nread me\n"), 0o600))
			tk, err := task.Load(task.Env{Home: r.h}, "fix.login")
			noErr(t, err)
			run = tk.UUID
			if res, body := do(t, browser, r.srv, call{"POST", "/tasks/fix.login/stop", same, url.Values{"uuid": {tk.UUID}, "discard": {"1"}}}); res.StatusCode != 200 {
				t.Fatalf("stop: %d %s", res.StatusCode, body)
			}
			say(get("/ui/tree"), 200, []string{`"mail":[{"text":"fix.login (1)","href":"/tasks/fix.login?uuid=` + run + `"`}, nil)
			// The run's page has the section, and so has the newest record's; an open page's refresh, which
			// names no run, says the way there.
			for _, path := range []string{"/tasks/fix.login?uuid=" + run, "/tasks/fix.login"} {
				say(call{"GET", path, nil, nil}, 200, []string{"hx-get=\"/tasks/fix.login/inbox?uuid=" + run + "\""}, []string{"action=\"/send\""})
			}
			say(get("/tasks/fix.login/inbox"), 200, []string{"data-ended", "href=\"/tasks/fix.login?uuid=" + run + "\""}, []string{"read me"})
			say(get("/tasks/fix.login/inbox?uuid="+run), 200, []string{"read me", "name=\"uuid\" value=\"" + run + "\"", "inbox?all=1&amp;uuid=" + run}, []string{"every 5s", "Act on the task page"})
			say(call{"GET", "/tasks/fix.login/inbox?uuid=" + run, nil, nil}, 200, []string{"read me"}, []string{"action=\"/send\""})
			say(get("/tasks/fix.login/inbox?uuid="+task.NewUUID()), 409, []string{"has no run"}, []string{"read me", "every 5s"})
			// An inbox that cannot be read may hold mail, so the ways to it stay.
			dirs, err := filepath.Glob(r.h.Done("fix.login.*", "seats", "lead", "inbox"))
			noErr(t, err)
			noErr(t, os.Chmod(dirs[0], 0))
			say(get("/tasks/fix.login/inbox"), 200, []string{"data-ended", "href=\"/tasks/fix.login?uuid=" + run + "\""}, nil)
			say(call{"GET", "/tasks/fix.login?uuid=" + run, nil, nil}, 200, []string{"id=\"inbox\""}, nil)
			say(get("/tasks/fix.login/inbox?uuid="+run), 500, []string{"outcome-error"}, []string{"No unacked messages", "every 5s"})
			noErr(t, os.Chmod(dirs[0], 0o700))
			local := regexp.MustCompile(`(?:"at":"|"state":"stopped |stopped )\d{4}-\d\d-\d\d \d\d:\d\d:\d\d [+-]\d\d:\d\d`)
			for _, path := range []string{"/ui/tree", "/ui/runs/fix.login?uuid=" + tk.UUID, "/tasks/fix.login?uuid=" + tk.UUID} {
				if _, body := do(t, browser, r.srv, call{"GET", path, nil, nil}); !local.MatchString(body) {
					t.Errorf("%s does not say in local time when the run stopped: %s", path, body)
				}
			}
		}, []string{"data-stopped-mail", "href=\"/tasks/fix.login?uuid={run}\"", ">fix.login (1)<"}, false},
		{"that mail acked, by its run alone", func() {
			// A later task has the id, and mail of its own.
			if res, body := do(t, browser, r.srv, call{"POST", "/tasks", same, url.Values{"id": {"fix.login"}, "project": {"app"}, "brief": {"again"}, "harness": {"fake"}}}); res.StatusCode != 201 {
				t.Fatalf("start: %d %s", res.StatusCode, body)
			}
			ack := func(uuid string) call {
				return call{"POST", "/inbox/ack", hx, url.Values{"task": {"fix.login"}, "uuid": {uuid}, "id": {run + ":lead:11111111-1111-4111-8111-111111111111"}}}
			}
			say(ack(""), 409, []string{"Refused"}, nil)
			say(ack(task.NewUUID()), 409, []string{"has no run"}, nil)
			say(ack(run), 200, []string{"Acked 1 message", "read me"}, nil)
			say(get("/ui/tree"), 200, []string{`"mail":[]`}, nil)
			say(get("/tasks/fix.login/inbox?uuid="+run), 200, []string{"No unacked messages"}, []string{"read me"})
			say(call{"GET", "/tasks/fix.login?uuid=" + run, nil, nil}, 200, nil, []string{"id=\"inbox\""})
		}, nil, true},
	} {
		c.set()
		_, body := do(t, browser, r.srv, call{"GET", "/tasks", nil, nil})
		for _, w := range c.want {
			if w = strings.ReplaceAll(w, "{run}", run); !strings.Contains(body, w) {
				t.Errorf("%s: the overview lacks %q", c.name, w)
			}
		}
		if strings.Contains(body, none) != c.calm {
			t.Errorf("%s: says %q: %v", c.name, none, !c.calm)
		}
	}
}
