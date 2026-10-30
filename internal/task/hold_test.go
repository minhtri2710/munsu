package task

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

// runLead runs Lead with a harness of lead_args beside the fixture's, and checks what it would exec:
// command, lead_args with the asset written under ~/.munsu/lead/cfg, the caller's args, and the
// two variables the asset reads.
func runLead(e Env, name string) error {
	for n, v := range map[string][2]string{"leadfake": {"1.0", "1.0"}, "leadlow": {"1.0", "1.1"}, "leadold": {"2.0", "1.0"}} {
		os.WriteFile(e.Home.Path("harnesses", n+".yaml"), []byte("name: "+n+"\nversion_cmd: [echo, \"1.0\"]\nmin_version: \""+v[0]+"\"\ncommand: [fakeagent]\nlead_args: [--settings, \"{asset:claude-lead.json}\"]\nlead_min_version: \""+v[1]+"\"\n"), 0o600)
	}
	var argv, env []string
	e.Sys.execve = func(_ string, a, en []string) error { argv, env = a, en; return nil }
	if err := Lead(e, name, []string{"--model", "x"}); err != nil {
		return err
	}
	asset := e.Home.Path("lead", "cfg", "claude-lead.json")
	self, _ := os.Executable()
	if _, err := os.Stat(asset); err != nil || !slices.Equal(argv, []string{"fakeagent", "--settings", asset, "--model", "x"}) ||
		!slices.Contains(env, LeadBin+"="+self) || !slices.Contains(env, LeadPID+"="+strconv.Itoa(os.Getpid())) {
		return fmt.Errorf("exec %q, asset %v, env without %s=%s or %s=%d", argv, err, LeadBin, self, LeadPID, os.Getpid())
	}
	return nil
}

// TestLeadOnly holds the blocking and nearest valid rows of the lead-only commands.
func TestLeadOnly(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, seat, err string
		run             func(e Env) error
	}{
		{"hold in a seat", "soldier-1", "munsu hold runs only from the lead, never in a seat; ask the lead with munsu send lead TEXT", func(e Env) error { return Hold(e, "t1/soldier-1", true) }},
		{"hold from the lead", "", "", func(e Env) error { return Hold(e, "t1/soldier-1", true) }},
		{"release in a seat", "soldier-1", "munsu release runs only from the lead, never in a seat; ask the lead with munsu send lead TEXT", func(e Env) error {
			_, err := Release(e, "t1/soldier-1")
			return err
		}},
		{"release from the lead", "", "", func(e Env) error {
			_, err := Release(e, "t1/soldier-1")
			return err
		}},
		{"lead in a seat", "soldier-1", "munsu lead runs only in the Human's own terminal…never in a seat", func(e Env) error { return runLead(e, "leadfake") }},
		{"lead from the lead", "", "", func(e Env) error { return runLead(e, "leadfake") }},
		{"lead of a harness with no lead_args", "", "fake has no lead_args…munsu lead runs claude, leadfake", func(e Env) error { return runLead(e, "fake") }},
		{"lead of a harness below min_version", "", "below min_version 2.0", func(e Env) error { return runLead(e, "leadold") }},
		{"lead of a harness below lead_min_version, at min_version", "", "below lead_min_version 1.1", func(e Env) error { return runLead(e, "leadlow") }},
		{"lead of a harness that is no adapter", "", `unknown harness "nope"…munsu lead runs claude, leadfake, leadlow, leadold, omp, pi`, func(e Env) error { return runLead(e, "nope") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.mustStart("t1")
			e := f.e
			if tc.seat != "" {
				e.Task, e.Seat = "t1", tc.seat
			}
			want(t, tc.run(e), tc.err)
		})
	}
}

// TestLeadBellTwoPolls: the waiter's poll claims only a message it saw unacked on the poll
// before, so one a reader acks in between never rings.
func TestLeadBellTwoPolls(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tk := f.mustStart("t1")
	in := tk.seatDir("lead", "inbox")
	os.MkdirAll(in, 0o700)
	for _, m := range []string{"m1", "m2"} {
		os.WriteFile(filepath.Join(in, m), []byte("from: t1/x\n\nhi"), 0o600)
	}
	_, seen, err := leadBell(f.e, map[string]bool{})
	if err != nil || len(seen) != 2 {
		t.Fatalf("first poll saw %v, %v", seen, err)
	}
	os.MkdirAll(tk.seatDir("lead", "ack"), 0o700)
	os.WriteFile(filepath.Join(tk.seatDir("lead", "ack"), "m1"), nil, 0o600)
	rang, _, err := leadBell(f.e, seen)
	ents, _ := os.ReadDir(tk.seatDir("lead", "rung"))
	if !rang || err != nil || len(ents) != 1 || ents[0].Name() != "m2" {
		t.Fatalf("second poll rang %v, %v, claimed %v; want m2 only", rang, err, ents)
	}
}
