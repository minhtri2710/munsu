package web

import (
	"fmt"
	"html"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestHandinView shows a live task's hand-ins as task.HandIn reads them: the change from the
// task's base with its stat and lines, the checks record with each check's pass or fail, exit
// and output tail, the empty state with no record, and refusals of a sha that is no hand-in
// (409), of no sha (400) and of an unknown task (404).
func TestHandinView(t *testing.T) {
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
	tree := st.Tree.Path
	commit := func(file, body, msg string) string {
		noErr(t, os.WriteFile(filepath.Join(tree, file), []byte(body), 0o600))
		git(t, tree, "add", file)
		git(t, tree, "commit", "-q", "-m", msg)
		return git(t, tree, "rev-parse", "HEAD")
	}
	first := commit("login.go", "package login\n\nfunc Redirect() string { return \"/home\" }\n", "fix the redirect")
	noErr(t, tk.TakeHandin(e, first))
	page := "/tasks/fix.login/handin/"

	var out strings.Builder
	for i := 1; i <= 50; i++ {
		fmt.Fprintf(&out, "lint line %d\n", i)
	}
	fmt.Fprintf(&out, "login.go:3: <script>alert(1)</script>")
	second := ""
	for _, c := range []struct {
		name   string
		before func()
		path   func() string
		code   int
		want   []string
		absent []string
	}{
		{"task page links the hand-in", nil, func() string { return "/tasks/fix.login" }, 200,
			[]string{"href=\"" + page + first + "\""}, nil},
		{"hand-in without checks shows its diff and the empty state", nil, func() string { return page + first }, 200,
			[]string{first, tk.BaseSha, tk.UUID, "Partial:", "no review round", "login.go | 3 +++", "1 file changed", "+func Redirect() string { return \"/home\" }", "dl-add", "No checks recorded",
				"href=\"#file__login_2ego\"", "id=\"file__login_2ego\"", "data-file=\"login.go\"", ">added<", ">+3<"},
			[]string{"diff-cut", "checks passed", "checks failed"}},
		{"hand-in with a checks record shows each check", func() {
			second = commit("README", "app\nlogin fixed\n", "note the fix")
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
		}, func() string { return page + second }, 200,
			[]string{"checks failed", "data-check=\"unit\"", "go test ./...", "ok  app/login 0.01s", "data-check=\"lint\"", "exit 3",
				"sh -c 'lint it'", "last 40 of 51 recorded lines", "lint line 50", "&lt;script&gt;alert(1)&lt;/script&gt;",
				"&lt;script&gt;bad()&lt;/script&gt;", "+login fixed", "README   | 1 +", "2 files changed", "id=\"file__README\"", "data-file=\"README\"", ">modified<"},
			[]string{"lint line 10\n", "<script>alert(1)", "<script>bad()"}},
		{"a sha superseded with no round on it is refused", nil, func() string { return page + first }, 409,
			[]string{">Why<", "is not a hand-in of task fix.login", ">Next step<", "open one of its hand-ins"}, nil},
		{"the task's base is no hand-in", nil, func() string { return page + tk.BaseSha }, 409,
			[]string{">Why<", "is not a hand-in", ">Next step<"}, nil},
		{"a short sha is 400", nil, func() string { return page + first[:7] }, 400, []string{"full 40-hex commit sha"}, nil},
		{"an unknown task is 404", nil, func() string { return "/tasks/no.such/handin/" + first }, 404, []string{"No such task"}, nil},
	} {
		if c.before != nil {
			c.before()
		}
		res, body := do(t, browser, r.srv, call{"GET", c.path(), nil, nil})
		if res.StatusCode != c.code {
			t.Errorf("%s: status %d, want %d: %s", c.name, res.StatusCode, c.code, body)
			continue
		}
		if bad := unsafeIDs(body); len(bad) > 0 {
			t.Errorf("%s: ids or targets htmx cannot look up: %v", c.name, bad)
		}
		for _, w := range c.want {
			// Each token is matched as the page shows it, escaped markup apart.
			if !strings.Contains(body, w) && !strings.Contains(html.UnescapeString(body), w) {
				t.Errorf("%s: body lacks %q", c.name, w)
			}
		}
		for _, w := range c.absent {
			if strings.Contains(body, w) {
				t.Errorf("%s: body has %q", c.name, w)
			}
		}
	}
	anon := client(t)
	if res, _ := do(t, anon, r.srv, call{"GET", page + second, map[string]string{"HX-Request": "true"}, nil}); res.StatusCode != 401 {
		t.Errorf("hand-in without a session: %d, want 401", res.StatusCode)
	}
}
