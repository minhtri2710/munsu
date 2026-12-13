package cli

import (
	"strings"
	"testing"
)

// TestMCPServe: munsu mcp serve resolves its role from the seat it runs in, or --task and
// --seat outside one, and lists that role's tools alone; each refusal row is followed by the
// nearest valid binding.
func TestMCPServe(t *testing.T) {
	const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n"
	const done = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"munsu_done","arguments":{}}}` + "\n"
	for _, c := range []struct {
		name, task, seat string
		args             []string
		code             int
		want, not        []string
	}{
		{"the lead", "", "", nil, 0, []string{"munsu_ls", "munsu_review", "munsu_inbox", "munsu_send", "munsu_exchange_trace", "is not in a lead's scope"}, []string{`"name":"munsu_done"`, "munsu_status"}},
		{"a writer seat", "fix.login", "soldier-1", nil, 0, []string{`"name":"munsu_done"`, "munsu_status", "munsu_inbox", "munsu_send"}, []string{"munsu_ls", "munsu_review"}},
		{"a reader seat", "fix.login", "reviewer-1.r1", nil, 0, []string{"munsu_status", "is not in a reader's scope"}, []string{"munsu_ls", "munsu_review", `"name":"munsu_done"`}},
		{"--task without --seat", "", "", []string{"--task", "fix.login"}, 1, []string{"--task and --seat go together"}, nil},
		{"a reader bound by flags", "", "", []string{"--task", "fix.login", "--seat", "reviewer-1.r1"}, 0, []string{"is not in a reader's scope"}, []string{"munsu_ls"}},
		{"a seat binding another seat", "fix.login", "reviewer-1.r1", []string{"--task", "fix.login", "--seat", "soldier-1"}, 1, []string{"serves only its own tools"}, nil},
		{"a seat binding itself", "fix.login", "reviewer-1.r1", []string{"--task", "fix.login", "--seat", "reviewer-1.r1"}, 0, []string{"is not in a reader's scope"}, nil},
		{"a seat the task does not have", "", "", []string{"--task", "fix.login", "--seat", "reviewer-9.r1"}, 1, []string{"fix.login/reviewer-9.r1 is not a seat"}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			t.Setenv("MUNSU_TASK", c.task)
			t.Setenv("MUNSU_SEAT", c.seat)
			r.a.in = strings.NewReader(list + done)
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
