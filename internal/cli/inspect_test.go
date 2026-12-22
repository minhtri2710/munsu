package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/taskdir"
)

func TestInspect(t *testing.T) {
	for _, c := range []struct {
		name   string
		args   []string
		tty    bool
		inSeat bool
		code   int
		want   []string
	}{
		{"json", []string{"inspect", "fix.login/soldier-1"}, false, false, 0, []string{`"uuid": "u1"`, `"gen": 2`, `"launch_unknown": true`, `"denied": 0`, `"outcome": "completed"`, `"held": 1`, `"capabilities": [`}},
		{"text", []string{"inspect", "fix.login/soldier-1"}, true, false, 0, []string{"generation 2", "run u1", "unknown", "completed", "1 message held", "fork"}},
		{"its run", []string{"inspect", "fix.login/soldier-1", "--uuid", "u1"}, false, false, 0, []string{`"state": "live"`}},
		{"another run", []string{"inspect", "fix.login/soldier-1", "--uuid", "u0"}, false, false, 1, []string{"has no run u0"}},
		{"hold a stale generation", []string{"hold", "fix.login/soldier-1", "--uuid", "u1", "--gen", "1"}, false, false, 1, []string{"generation 2 now, not 1"}},
		{"hold the current generation", []string{"hold", "fix.login/soldier-1", "--uuid", "u1", "--gen", "2"}, false, false, 0, nil},
		{"release a stale run", []string{"release", "fix.login/soldier-1", "--uuid", "u0"}, false, false, 1, []string{"not run u0"}},
		{"release the current run", []string{"release", "fix.login/soldier-1", "--uuid", "u1"}, false, false, 0, nil},
		{"restart a stale generation", []string{"restart", "fix.login/soldier-1", "--uuid", "u1", "--gen", "1"}, false, false, 1, []string{"generation 2 now, not 1"}},
		{"a generation of no run", []string{"hold", "fix.login/soldier-1", "--gen", "2"}, false, false, 1, []string{"--gen", "--uuid"}},
		{"an empty run", []string{"restart", "fix.login/soldier-1", "--uuid", ""}, false, false, 1, []string{"--uuid is empty"}},
		{"a pin in a seat", []string{"restart", "fix.login/soldier-1", "--uuid", "u1"}, false, true, 1, []string{"the lead's"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.tty)
			r.a.width = 160
			r.fixture(t)
			d := taskdir.Dir(r.h.Tasks("fix.login"))
			write(t, d.Seat("soldier-1").SeatYAML(), taskdir.Seat{Role: "soldier", Harness: "claude", Gen: 2})
			none := 0
			_, err := d.AppendEvent(taskdir.Event{Kind: taskdir.EventHeadlessCompleted, Seat: "soldier-1", Gen: 1, Harness: "claude", Usage: &taskdir.Usage{Runs: 1}, Denied: &none})
			noErr(t, err)
			if c.inSeat {
				seat(t, r)
			}
			code := r.run(c.args...)
			out := r.out.String() + r.err.String()
			if code != c.code {
				t.Fatalf("exit %d, want %d: %s", code, c.code, out)
			}
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Errorf("no %q in:\n%s", w, out)
				}
			}
			if !c.tty && c.code == 0 && !json.Valid(r.out.Bytes()) {
				t.Errorf("not JSON: %s", out)
			}
		})
	}
}
