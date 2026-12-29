package cli

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestMCPServe: munsu mcp serve resolves its role from the seat it runs in, or --task and
// --seat outside one, and lists that role's tools alone; each refusal row is followed by the
// nearest valid binding.
func TestMCPServe(t *testing.T) {
	const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n"
	const done = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"munsu_done","arguments":{}}}` + "\n"
	call := func(name, args string) string {
		return `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}` + "\n"
	}
	for _, c := range []struct {
		name, task, seat string
		args             []string
		code             int
		want, not        []string
		in               string // after list and done
	}{
		{"the lead", "", "", nil, 0, []string{"munsu_ls", "munsu_review", "munsu_inbox", "munsu_send", "munsu_exchange_trace", "is not in a lead's scope"}, []string{`"name":"munsu_done"`, "munsu_status"}, ""},
		{"a writer seat", "fix.login", "soldier-1", nil, 0, []string{`"name":"munsu_done"`, "munsu_status", "munsu_inbox", "munsu_send"}, []string{"munsu_ls", "munsu_review"}, ""},
		{"a reader seat", "fix.login", "reviewer-1.r1", nil, 0, []string{`"name":"munsu_done"`, "munsu_status", "a reader ends with munsu done PASS|FAIL|BLOCKED"}, []string{"munsu_ls", "munsu_review", "munsu_exchange_open"}, ""},
		{"a seat of no access", "fix.login", "captain-1", nil, 0, []string{"munsu_status", "is not in a coordinator's scope"}, []string{`"name":"munsu_done"`, "munsu_exchange_open"}, ""},
		{"--task without --seat", "", "", []string{"--task", "fix.login"}, 1, []string{"--task and --seat go together"}, nil, ""},
		{"a reader bound by flags", "", "", []string{"--task", "fix.login", "--seat", "reviewer-1.r1"}, 0, []string{"a reader ends with munsu done"}, []string{"munsu_ls"}, ""},
		{"a seat binding another seat", "fix.login", "reviewer-1.r1", []string{"--task", "fix.login", "--seat", "soldier-1"}, 1, []string{"serves only its own tools"}, nil, ""},
		{"a seat binding itself", "fix.login", "reviewer-1.r1", []string{"--task", "fix.login", "--seat", "reviewer-1.r1"}, 0, []string{"a reader ends with munsu done"}, nil, ""},
		{"a seat the task does not have", "", "", []string{"--task", "fix.login", "--seat", "reviewer-9.r1"}, 1, []string{"fix.login/reviewer-9.r1 is not a seat"}, nil, ""},
		{"the lead's compact ls", "", "", nil, 0, []string{`\"uuid\":\"u1\"`, `\"steps\":[`, `\"held\":1`}, []string{`\"plugins\":[`, `\"harness\"`}, call("munsu_ls", `{"id":"fix.login","compact":true}`)},
		{"the lead's compact ls with an unknown key", "", "", nil, 0, []string{"unknown field", "brief", `"isError":true`}, []string{`\"uuid\"`}, call("munsu_ls", `{"compact":true,"brief":true}`)},
		{"the lead's compact inbox", "", "", nil, 0, []string{`\"kind\":\"data\"`, `\"text\":\"hi\"`, `\"kinds\":`}, []string{"whole text", `\"path\"`}, call("munsu_inbox", `{"compact":true}`)},
		{"the lead's since of every task", "", "", nil, 0, []string{"since reads one task", `"isError":true`}, nil, call("munsu_ls", `{"since":"x"}`)},
		{"the lead's since of one task", "", "", nil, 0, []string{`\"reset\":\"the cursor is not one munsu`, `\"cursor\":`}, []string{"since reads one task"}, call("munsu_ls", `{"id":"fix.login","since":"x"}`)},
		{"a reader's compact inbox", "fix.login", "reviewer-1.r1", nil, 0, []string{`\"messages\":[]`}, []string{"munsu_ls is not"}, call("munsu_inbox", `{"compact":true}`)},
		{"the lead's peek", "", "", nil, 0, []string{`\"id\":\"u1:lead:`, `\"text\":\"hi\"`}, []string{`"isError":true`}, call("munsu_inbox", `{"peek":true,"compact":true}`)},
		{"the lead's ack with peek", "", "", nil, 0, []string{"ack takes one or more message ids and no all, compact or peek", `"isError":true`}, nil, call("munsu_inbox", `{"peek":true,"ack":["x"]}`)},
		{"a reader's ack of the lead's id", "fix.login", "reviewer-1.r1", nil, 0, []string{"is not one of seat fix.login/reviewer-1.r1's inbox", `"isError":true`}, nil, call("munsu_inbox", `{"ack":["u1:lead:0b0c3f5e-1d2a-4c3b-8e4f-5a6b7c8d9e0f"]}`)},
		{"a reader's compact ls", "fix.login", "reviewer-1.r1", nil, 0, []string{"tool munsu_ls is not in a reader's scope"}, []string{`\"uuid\"`}, call("munsu_ls", `{"compact":true}`)},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			if c.seat == "captain-1" {
				td := taskdir.Dir(r.h.Tasks("fix.login"))
				write(t, td.LayoutYAML(), []byte("name: standing\nstanding: true\nroles:\n  captain: {harness: claude, count: 1, access: none, prompt: soldier.md, reports_to: lead}\n"))
				write(t, td.Seat(c.seat).SeatYAML(), taskdir.Seat{Role: "captain", Harness: "claude"})
			}
			t.Setenv("MUNSU_TASK", c.task)
			t.Setenv("MUNSU_SEAT", c.seat)
			r.a.in = strings.NewReader(list + done + c.in)
			code := r.run(append([]string{"mcp", "serve"}, c.args...)...)
			got := r.out.String() + r.err.String()
			for _, w := range c.want {
				if code != c.code || !strings.Contains(got, w) {
					t.Errorf("exit %d, want %d and %q in %s", code, c.code, w, got)
				}
			}
			for _, n := range c.not {
				if strings.Contains(got, n) {
					t.Errorf("%q in %s", n, got)
				}
			}
		})
	}
}

// TestMCPVerdict: munsu_done records a reader's verdict as munsu done does, and by its rules.
func TestMCPVerdict(t *testing.T) {
	call := func(args string) string {
		return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"munsu_done","arguments":` + args + "}}\n"
	}
	const ok = `\"done\":true`
	for _, tc := range []struct {
		name, seat, in string
		voted          bool // the watcher took a verdict of this seat before
		want           []string
		rec            taskdir.Handin // what waits for the watcher
	}{
		{"PASS", "reviewer-1.r1", call(`{"verdict":"PASS","message":"sound"}`), false, []string{ok}, taskdir.Handin{Verdict: "PASS", Body: "sound"}},
		{"FAIL", "reviewer-1.r1", call(`{"verdict":"FAIL","message":"loops"}`), false, []string{ok}, taskdir.Handin{Verdict: "FAIL", Body: "loops"}},
		{"BLOCKED", "reviewer-1.r1", call(`{"verdict":"BLOCKED","message":"no build"}`), false, []string{ok}, taskdir.Handin{Verdict: "BLOCKED", Body: "no build"}},
		{"a word that is no verdict", "reviewer-1.r1", call(`{"verdict":"pass"}`), false, []string{`"isError":true`, "PASS|FAIL|BLOCKED"}, taskdir.Handin{}},
		{"a second one while the first waits", "reviewer-1.r1", call(`{"verdict":"FAIL","message":"loops"}`) + call(`{"verdict":"PASS"}`), false, []string{ok, "first verdict is final"}, taskdir.Handin{Verdict: "FAIL", Body: "loops"}},
		{"a second one once the first is taken", "reviewer-1.r1", call(`{"verdict":"PASS"}`), true, []string{`"isError":true`, "first verdict is final"}, taskdir.Handin{}},
		{"a writer's", "soldier-1", call(`{"verdict":"PASS"}`), false, []string{`"isError":true`, "without a verdict"}, taskdir.Handin{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			sd := taskdir.Dir(r.h.Tasks("fix.login")).Seat(tc.seat)
			noErr(t, os.MkdirAll(filepath.Dir(sd.Done()), 0o700))
			if !tc.voted {
				noErr(t, os.RemoveAll(sd.Verdict()))
			}
			t.Setenv("MUNSU_TASK", "fix.login")
			t.Setenv("MUNSU_SEAT", tc.seat)
			r.a.in = strings.NewReader(tc.in)
			if code := r.run("mcp", "serve"); code != 0 {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			for _, w := range tc.want {
				if !strings.Contains(r.out.String(), w) {
					t.Errorf("want %q in %s", w, r.out.String())
				}
			}
			var got taskdir.Handin
			if err := store.ReadYAML(sd.Done(), 1<<20, &got); err != nil && !errors.Is(err, fs.ErrNotExist) || got != tc.rec {
				t.Errorf("%+v, %v waits for the watcher, want %+v", got, err, tc.rec)
			}
		})
	}
}

func TestMCPDismissFinding(t *testing.T) {
	sha := strings.Repeat("a", 40)
	badSha := strings.Repeat("b", 40)
	call := func(args string) string {
		return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"munsu_dismiss","arguments":` + args + `}}` + "\n"
	}
	for _, tc := range []struct {
		name, task, seat string
		in               string
		want             []string
	}{
		{"writer refused", "fix.login", "soldier-1", call(`{"id":"fix.login","seat":"reviewer-1.r1","sha":"` + sha + `","finding":"F1","reason":"ok"}`), []string{"is not in a writer's scope"}},
		{"reader refused", "fix.login", "reviewer-1.r1", call(`{"id":"fix.login","seat":"reviewer-1.r1","sha":"` + sha + `","finding":"F1","reason":"ok"}`), []string{"is not in a reader's scope"}},
		{"missing reason refused", "", "", call(`{"id":"fix.login","seat":"reviewer-1.r1","sha":"` + sha + `","finding":"F1","reason":""}`), []string{"needs a reason", `"isError":true`}},
		{"wrong sha refused", "", "", call(`{"id":"fix.login","seat":"reviewer-1.r1","sha":"` + badSha + `","finding":"F1","reason":"ok"}`), []string{"reviewed " + sha, `"isError":true`}},
		{"unknown finding refused", "", "", call(`{"id":"fix.login","seat":"reviewer-1.r1","sha":"` + sha + `","finding":"F9","reason":"ok"}`), []string{"does not report finding F9", `"isError":true`}},
		{"blanket dismissal of multi-finding FAIL refused", "", "", call(`{"id":"fix.login","seat":"reviewer-1.r1","sha":"` + sha + `","reason":"ok"}`), []string{"blanket dismissal is refused", `"isError":true`}},
		{"per-finding dismissal succeeds", "", "", call(`{"id":"fix.login","seat":"reviewer-1.r1","sha":"`+sha+`","finding":"F1","reason":"intentional"}`) + call(`{"id":"fix.login","seat":"reviewer-1.r1","sha":"`+sha+`","finding":"F2","reason":"tracked"}`), []string{`\"finding\":\"F1\"`, `\"passed\":false`, `\"finding\":\"F2\"`, `\"passed\":true`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			d := r.h.Tasks("fix.login")
			td := taskdir.Dir(d)
			rv := td.Seat("reviewer-1.r1")
			writeRounds(t, d, round(1, sha, taskdir.RoundFail))
			noErr(t, rv.WriteMark(taskdir.Mark{Verdict: taskdir.VerdictFail, Rest: "req1"}))
			write(t, rv.Body("req1"), []byte("# Review\n- [F1] first issue\n- [F2] second issue\n"))
			t.Setenv("MUNSU_TASK", tc.task)
			t.Setenv("MUNSU_SEAT", tc.seat)
			r.a.in = strings.NewReader(tc.in)
			if code := r.run("mcp", "serve"); code != 0 {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			got := r.out.String() + r.err.String()
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("want %q in %s", w, got)
				}
			}
		})
	}
}
