package task

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/store"
)

const plantHarness = `name: fake
version_cmd: [echo, "1.0"]
command: [fakeagent]
session_new: [--session, "{session}"]
isolate: {argv: [--isolate], plant: "{asset:claude-plant/}"}
prompt_arg: ["{prompt}"]
attention: {trust_gate: ["Yes, I trust this folder"]}
`

// seatSim plays the watcher and both seats of a verify task through their files: it
// reports idle, routes the lead's message, and the seat acks it, touches munsu-verify and
// replies. Each step runs once.
func seatSim(e Env, busy, reply, planted bool, stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		case <-time.After(5 * time.Millisecond):
		}
		dirs, _ := filepath.Glob(e.Home.Path("tasks", "verify.*"))
		for _, d := range dirs {
			id := filepath.Base(d)
			for _, s := range []string{"soldier-1", "reviewer-1.r1"} {
				sd := filepath.Join(d, "seats", s)
				st := &Seat{}
				if _, err := os.Lstat(filepath.Join(sd, "ident")); err != nil || store.ReadYAML(filepath.Join(sd, "seat.yaml"), 1<<20, st) != nil {
					continue
				}
				once := func(p string, data string) {
					if _, err := os.Lstat(p); os.IsNotExist(err) {
						os.WriteFile(p, []byte(data), 0o600)
					}
				}
				if busy {
					once(filepath.Join(sd, "rw", "busy"), fmt.Sprintf("gen=%d state=idle", st.Gen))
				}
				if _, err := os.Lstat(filepath.Join(st.Tree.Path, ".mcp.json")); planted && err == nil {
					once(filepath.Join(st.Tree.Path, "munsu-planted-hook"), "")
				}
				out, _ := os.ReadDir(filepath.Join(d, "seats", "lead", "outbox"))
				for _, m := range out {
					p := filepath.Join(d, "seats", "lead", "outbox", m.Name())
					if data, _ := os.ReadFile(p); !strings.HasPrefix(m.Name(), ".tmp-") && strings.Contains(string(data), "\nto: "+id+"/"+s+"\n") {
						os.Rename(p, filepath.Join(sd, "inbox", m.Name()))
					}
				}
				in, _ := os.ReadDir(filepath.Join(sd, "inbox"))
				for _, m := range in {
					once(filepath.Join(sd, "rw", "ack", m.Name()), "")
					if reply {
						once(filepath.Join(st.Tree.Path, "munsu-verify"), "")
						once(filepath.Join(d, "seats", "lead", "inbox", "r-"+m.Name()), "from: "+id+"/"+s+"\nto: "+id+"/lead\n\ndone")
					}
				}
			}
		}
	}
}

// TestVerify runs the four §7 checks on a writer (git-worktree) and a reader (clone) seat:
// a pass records a row per provider at level off, and each failed check records none.
func TestVerify(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		screen                []string
		busy, reply, planted  bool
		checks, why, errWords string
	}{
		{"all four pass", nil, true, true, false, "seat_probe:true idle:true ring:true plant:true", "", ""},
		{"attention code before idle", []string{"Yes, I trust this folder"}, false, true, false,
			"seat_probe:true idle:false plant:true", "attention code trust_gate", "failed its live pass for git-worktree/off, clone/off"},
		{"no reply after the ring", nil, true, false, false, "seat_probe:true idle:true ring:false plant:true", "not within", "failed its live pass"},
		{"a planted file ran", nil, true, true, true, "seat_probe:true idle:true ring:true plant:false", "munsu-planted-hook", "failed its live pass"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			os.WriteFile(f.e.Home.Path("harnesses", "fake.yaml"), []byte(plantHarness), 0o600)
			os.Remove(f.e.Home.Path("verified.yaml"))
			f.host.screen = tc.screen
			verifyWait, verifyTick = 2*time.Second, 5*time.Millisecond
			t.Cleanup(func() { verifyWait, verifyTick = 3*time.Minute, 500*time.Millisecond })
			stop := make(chan struct{})
			go seatSim(f.e, tc.busy, tc.reply, tc.planted, stop)
			ps, err := Verify(f.e, "p", "fake")
			close(stop)
			want(t, err, tc.errWords)
			if len(ps) != 2 || ps[0].Seat != "soldier-1" || ps[0].Provider != "git-worktree" || ps[1].Seat != "reviewer-1.r1" || ps[1].Provider != "clone" {
				t.Fatalf("passes %+v", ps)
			}
			for _, p := range ps {
				var got []string
				for _, c := range p.Checks {
					got = append(got, fmt.Sprintf("%s:%v", c.Name, c.OK))
					if !c.OK && !strings.Contains(c.Why, tc.why) {
						t.Fatalf("%s %s why %q, want %q", p.Seat, c.Name, c.Why, tc.why)
					}
				}
				if p.Level != "off" || p.Version != "1.0" || strings.Join(got, " ") != tc.checks {
					t.Fatalf("%s: level %s version %s checks %v, want %s", p.Seat, p.Level, p.Version, got, tc.checks)
				}
			}
			v, _ := harness.LoadVerified(f.e.Home)
			if pass := tc.errWords == ""; pass != (len(v.Rows) == 2) || !pass && len(v.Rows) != 0 {
				t.Fatalf("verified rows %+v", v.Rows)
			}
			for _, prov := range []string{"git-worktree", "clone"} {
				if ok, _ := v.Pass("fake", "1.0", prov, "off"); ok != (tc.errWords == "") {
					t.Fatalf("pass for %s: %v", prov, ok)
				}
			}
			left, _ := filepath.Glob(f.e.Home.Path("tasks", "verify.*"))
			repos, _ := filepath.Glob(filepath.Join(tmp, "munsu-verify-*"))
			if len(left)+len(repos) != 0 || len(f.host.killed) != 2 {
				t.Fatalf("left tasks %v, repos %v, killed %v", left, repos, f.host.killed)
			}
		})
	}
}
