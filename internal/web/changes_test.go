package web

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	if res, _ := do(t, browser, r.srv, call{"POST", "/login", same, url.Values{"token": {token}}}); res.StatusCode != 303 {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}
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

	// An approval step of the task's workflow now awaits the lead on this hand-in.
	run := formula.Run{ID: task.NewUUID(), Formula: "gated", Project: "app", Steps: []formula.RunStep{
		{Step: formula.Step{ID: "build", Brief: "b"}, Attempts: []formula.Attempt{{N: 1, Task: "fix.login", UUID: tk.UUID, Queued: true}}},
		{Step: formula.Step{ID: "go", Kind: formula.KindApproval, Of: "build"}},
	}}
	noErr(t, os.MkdirAll(r.h.FormulaRuns(run.ID), 0o700))
	noErr(t, store.WriteYAML(r.h.FormulaRuns(run.ID, "run.yaml"), run))
	tk.Workflow = run.ID + "/build"
	noErr(t, store.WriteYAML(taskdir.Dir(r.h.Tasks("fix.login")).TaskYAML(), tk))
	code, b, body = get(page + "?uuid=" + tk.UUID + "&sha=" + sha)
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
		{"a short sha", page + "?sha=" + sha[:7], 400, "40-hex"},
		{"a sha that is no hand-in", page + "?sha=" + strings.Repeat("e", 40), 409, "not a hand-in"},
		{"an unknown task", "/tasks/no.such/changes", 404, "why"},
	} {
		if code, _, body := get(c.path); code != c.code || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d %s, want %d with %q", c.name, code, body, c.code, c.want)
		}
	}
	if res, _ := do(t, client(t), r.srv, call{"GET", page, nil, nil}); res.StatusCode != 303 && res.StatusCode != 401 {
		t.Errorf("changes without a session: %d", res.StatusCode)
	}
}
