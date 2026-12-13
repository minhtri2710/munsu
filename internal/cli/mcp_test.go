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
		{"a reader seat", "fix.login", "reviewer-1.r1", nil, 0, []string{"munsu_status", "is not in a reader's scope"}, []string{"munsu_ls", "munsu_review", `"name":"munsu_done"`}, ""},
		{"--task without --seat", "", "", []string{"--task", "fix.login"}, 1, []string{"--task and --seat go together"}, nil, ""},
		{"a reader bound by flags", "", "", []string{"--task", "fix.login", "--seat", "reviewer-1.r1"}, 0, []string{"is not in a reader's scope"}, []string{"munsu_ls"}, ""},
		{"a seat binding another seat", "fix.login", "reviewer-1.r1", []string{"--task", "fix.login", "--seat", "soldier-1"}, 1, []string{"serves only its own tools"}, nil, ""},
		{"a seat binding itself", "fix.login", "reviewer-1.r1", []string{"--task", "fix.login", "--seat", "reviewer-1.r1"}, 0, []string{"is not in a reader's scope"}, nil, ""},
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
