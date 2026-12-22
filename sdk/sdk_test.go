package sdk

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	const hook = `{"v":1,"hook":"tick","event":"U/tick/1","context":{},"config":null,"git_argv":[]}`
	const command = `{"v":1,"command":"pr","event":"U/pr/1","context":{},"config":null,"git_argv":[]}`
	for _, tc := range []struct {
		name, args, in, err string
	}{
		{"hook", "hook tick", hook, ""},
		{"no arguments", "", hook, "usage"},
		{"a hook with a further argument", "hook tick x", hook, "usage"},
		{"a command with a further argument", "command pr x", command, ""},
		{"an unknown kind", "run tick", hook, "usage"},
		{"empty stdin", "hook tick", "", "malformed call"},
		{"two objects", "hook tick", hook + hook, "malformed call"},
		{"a wrong type", "hook tick", `{"v":"1","hook":"tick"}`, "malformed call"},
		{"another version", "hook tick", strings.Replace(hook, `"v":1`, `"v":2`, 1), "version 2"},
		{"another hook than argv's", "hook done", hook, `"tick"`},
		{"a command under argv's hook", "hook pr", command, `"pr"`},
		{"a failing handler", "hook fail", strings.Replace(hook, "tick", "fail", 1), "handler failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			called := false
			err := Run(strings.Fields(tc.args), strings.NewReader(tc.in), &out, func(r Request) (Response, error) {
				called = true
				if r.Hook == "fail" {
					return Response{OK: true}, errors.New("handler failed")
				}
				return Response{OK: true, Status: strings.Join(r.Args, ",")}, nil
			})
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) || out.Len() != 0 || called != (tc.err == "handler failed") {
					t.Fatalf("err %v, want %q; printed %q, handler called %v", err, tc.err, out.String(), called)
				}
				return
			}
			want := `{"ok":true}`
			if strings.HasPrefix(tc.args, "command") {
				want = `{"ok":true,"status":"x"}`
			}
			if err != nil || strings.TrimSpace(out.String()) != want {
				t.Fatalf("printed %q, %v, want %q", out.String(), err, want)
			}
		})
	}
}
