package watch

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/testwait"
)

// TestHeadlessReader: a headless reader runs once, with no pane, when its round opens; its
// reply's verdict is its hand-in and its usage lands in seat.yaml, and a reply that opens with
// no verdict ends it as an exit the lead is told of.
func TestHeadlessReader(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, reply, verdict, exit string }{
		{"a reply that opens with a verdict", "**PASS**: sound", "PASS ", ""},
		{"a reply that opens with no verdict", "looks fine", "", "ended with no verdict: its reply opens with no verdict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			bin := filepath.Join(filepath.Dir(f.primary), "bin")
			result := `{"type":"result","subtype":"success","is_error":false,"result":"` + tc.reply + `","total_cost_usd":0.5,"usage":{"input_tokens":7,"output_tokens":3}}`
			if err := os.MkdirAll(bin, 0o700); err != nil {
				t.Fatal(err)
			}
			// fakeagent prints a stream-json run and records its argv.
			for p, body := range map[string]string{
				filepath.Join(bin, "fakeagent"): "#!/bin/sh\nprintf '%s\\n' \"$*\" > \"$(dirname \"$0\")/argv\"\ncat \"$(dirname \"$0\")/out\"\n",
				filepath.Join(bin, "out"):       "{\"type\":\"system\"}\n" + result + "\n",
				f.e.Home.Layouts("head.yaml"):   "name: head\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}\n  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md, headless: true}\n",
			} {
				if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for i, kv := range f.e.Environ {
				if v, ok := strings.CutPrefix(kv, "PATH="); ok {
					f.e.Environ[i] = "PATH=" + bin + ":" + v
				}
			}
			f.w.e.Environ = f.e.Environ
			f.start("t1", "head")
			f.handIn("t1")
			f.files()
			r := f.sd("t1", "reviewer-1.r1")
			if _, err := r.ReadIdent(); err == nil || f.read(f.dir("t1").Round()) == "" || len(f.host.spawned) != 1 {
				t.Fatalf("round %q, ident err %v, panes %v", f.read(f.dir("t1").Round()), err, f.host.spawned)
			}
			f.files()
			id, err := r.ReadIdent()
			if err != nil {
				t.Fatal(err)
			}
			testwait.Until(t, time.Minute, 10*time.Millisecond, func() bool { return proc.Running(id, proc.Probe) == proc.Dead }, "the headless run never ended")
			f.files()
			argv := f.read(filepath.Join(bin, "argv"))
			st := f.seat("t1", "reviewer-1.r1")
			if !strings.HasPrefix(argv, "--print --session ") || !strings.Contains(argv, "You run headless") || len(f.host.spawned) != 1 {
				t.Fatalf("argv %q, panes %v", argv, f.host.spawned)
			}
			if st.Usage == nil || *st.Usage != (taskdir.Usage{InputTokens: 7, OutputTokens: 3, CostUSD: 0.5}) || f.read(r.Last()) != tc.reply+"\n" {
				t.Fatalf("usage %+v, last %q", st.Usage, f.read(r.Last()))
			}
			if v := f.read(r.Verdict()); !strings.HasPrefix(v, tc.verdict) || (v == "") != (tc.verdict == "") {
				t.Fatalf("verdict %q, want %q", v, tc.verdict)
			}
			exit := f.read(filepath.Join(f.sd("t1", "lead").Inbox(), f.key("exit", "t1", "reviewer-1.r1", st.Gen)))
			if (tc.exit == "") != (exit == "") || !strings.Contains(exit, tc.exit) {
				t.Fatalf("exit notice %q, want %q", exit, tc.exit)
			}
			// The ended run is not run again.
			f.files()
			if again, err := r.ReadIdent(); err != nil || again != id {
				t.Fatalf("ident %+v %v after a later pass, want %+v", again, err, id)
			}
			var rd []taskdir.Round
			if rd, err = f.dir("t1").Rounds(); err != nil || tc.verdict != "" && rd[0].Outcome != taskdir.RoundPass {
				t.Fatalf("rounds %+v %v", rd, err)
			}
			evs, err := f.dir("t1").ReadEvents(0)
			var kinds []string
			for i, ev := range evs {
				if ev.Seq != int64(i+1) {
					t.Fatalf("event %d has seq %d", i, ev.Seq)
				}
				kinds = append(kinds, ev.Kind+" "+ev.Seat+ev.Detail)
			}
			wantKinds := []string{"task.started ", "round.opened " + rd[0].Sha, "headless.completed reviewer-1.r1input_tokens=7 output_tokens=3 cost_usd=0.5"}
			if tc.verdict != "" {
				wantKinds = append(wantKinds, "round.closed PASS")
			}
			if err != nil || !slices.Equal(kinds, wantKinds) {
				t.Fatalf("events %q, want %q: %v", kinds, wantKinds, err)
			}
		})
	}
}
