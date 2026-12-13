package watch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/testwait"
)

// TestHeadlessReader: a headless reader runs once, with no pane, when its round opens; its
// reply's verdict is its hand-in and its usage lands in seat.yaml, and a reply that opens with
// no verdict ends it as an exit the lead is told of. An ACP harness's run is the same turn,
// spoken over the protocol with munsu its client. A run that hands in with munsu done before it
// ends keeps that first verdict, and its run is left to end, even across a watcher restart, so
// its usage is collected once; one that then hangs is ended once it has run review_timeout and
// counted as a run whose spend is incomplete. A restart counts the run it replaces before the
// watcher did, and the next run adds to it.
func TestHeadlessReader(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, reply, verdict, exit, done string
		acp, hang, restart               bool
	}{
		{"a reply that opens with a verdict", "**PASS**: sound", "PASS ", "", "", false, false, false},
		{"a reply that opens with no verdict", "looks fine", "", "ended with no verdict: its reply opens with no verdict", "", false, false, false},
		{"a restart before the watcher collects", "looks fine", "", "ended with no verdict: its reply opens with no verdict", "", false, false, true},
		{"an ACP reply that opens with a verdict", "**PASS**: sound", "PASS ", "", "", true, false, false},
		{"a munsu done before the run ends", "FAIL: later", "PASS ", "", "PASS", false, false, false},
		{"an ACP munsu done before the run ends", "FAIL: later", "PASS ", "", "PASS", true, false, false},
		{"a munsu done, then a run that hangs", "FAIL: later", "PASS ", "", "PASS", false, true, false},
		{"an ACP turn that hangs, deaf to its cancel, past its deadline", "looking", "", "its output cannot be read", "", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			bin := filepath.Join(filepath.Dir(f.primary), "bin")
			result := `{"type":"result","subtype":"success","is_error":false,"result":"` + tc.reply + `","total_cost_usd":0.5,"usage":{"input_tokens":7,"output_tokens":3}}`
			noErr(t, os.MkdirAll(bin, 0o700))
			// fakeagent prints a stream-json run and records its argv; fakeacp records its argv
			// and the client's messages, and answers them as an ACP agent whose turn ends. A run
			// that hands in first ends its turn once the test writes go, or never. Each writes
			// to stderr more than a trim keeps, a result line that reads as another verdict and
			// a key, none of which counts or reaches the lead.
			noise := "head -c 1200000 /dev/zero | tr '\\0' x >&2\nprintf '\\n{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"result\":\"FAIL stderr\"}\\napi_key=sk-live0123456789abcdef\\n' >&2\n"
			gate := map[bool]string{false: "", true: "until [ -f \"$d/go\" ]; do sleep 0.02; done\n"}[tc.done != ""]
			if tc.hang {
				gate = "while :; do sleep 1; done\n"
			}
			files := map[string]string{
				filepath.Join(bin, "fakeagent"): "#!/bin/sh\nd=$(dirname \"$0\")\nprintf '%s\\n' \"$*\" > \"$d/argv\"\n" + noise + gate + "cat \"$d/out\"\n",
				filepath.Join(bin, "out"):       "{\"type\":\"system\"}\n" + result + "\n",
				f.e.Home.Layouts("head.yaml"):   "name: head\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}\n  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md, headless: true}\n",
			}
			// The headless reader runs on a headless pass, which a pane pass does not stand for.
			v, err := os.ReadFile(f.e.Home.Verified())
			noErr(t, err)
			files[f.e.Home.Verified()] = string(v) + "- {harness: fake, version: \"1.0\", provider: git-worktree, args: " + fakeKey + ", headless: true}\n"
			if tc.acp {
				acp := strings.NewReplacer("name: fake", "name: fakeacp", "[fakeagent]", "[fakeacp]", "[--print, --session, \"{session}\"], format: claude-stream-json", "[acp], format: acp").Replace(fakeHarness)
				a := &harness.Adapter{}
				noErr(t, store.DecodeYAML([]byte(acp), a))
				files[f.e.Home.Harnesses("fakeacp.yaml")] = acp
				files[f.e.Home.Verified()] += "- {harness: fakeacp, version: \"1.0\", provider: git-worktree, args: " + a.ArgsKey("", "", nil) + ", headless: true}\n"
				files[f.e.Home.Layouts("head.yaml")] = strings.Replace(files[f.e.Home.Layouts("head.yaml")], "reviewer: {harness: fake,", "reviewer: {harness: fakeacp,", 1)
				if tc.hang && tc.done == "" {
					// The turn's deadline is its run's start, to the second, plus review_timeout by the wall clock.
					files[f.e.Home.Layouts("head.yaml")] += "watch: {review_timeout: 3s}\n"
				}
				files[filepath.Join(bin, "fakeacp")] = "#!/bin/sh\nd=$(dirname \"$0\")\nprintf '%s\\n' \"$*\" > \"$d/argv\"\n" +
					"read -r l; echo \"$l\" > \"$d/sent\"; echo '{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":1}}'\n" +
					"read -r l; echo '{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"sessionId\":\"s1\"}}'\n" +
					"read -r l; echo \"$l\" >> \"$d/sent\"\n" + noise +
					"echo '{\"jsonrpc\":\"2.0\",\"method\":\"session/update\",\"params\":{\"sessionId\":\"s1\",\"update\":{\"sessionUpdate\":\"agent_message_chunk\",\"content\":{\"type\":\"text\",\"text\":\"" + tc.reply + "\"}}}}'\n" +
					"echo '{\"jsonrpc\":\"2.0\",\"method\":\"session/update\",\"params\":{\"sessionId\":\"s1\",\"update\":{\"sessionUpdate\":\"usage_update\",\"cost\":{\"amount\":0.5,\"currency\":\"USD\"}}}}'\n" +
					gate + "echo '{\"jsonrpc\":\"2.0\",\"id\":3,\"result\":{\"stopReason\":\"end_turn\",\"usage\":{\"inputTokens\":7,\"outputTokens\":3}}}'\n" +
					"while read -r l; do :; done\n"
			}
			for p, body := range files {
				noErr(t, os.WriteFile(p, []byte(body), 0o700))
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
			noErr(t, err)
			if tc.done != "" {
				// The run hands in while it lives; the round closes on that verdict, a restarted
				// watcher included, and leaves the run to end its turn.
				noErr(t, task.Done(context.Background(), f.seatEnv("t1", "reviewer-1.r1"), tc.done, []byte("sound")))
				f.files()
				f.w = newWatcher(context.Background(), f.e, f.sys)
				f.files()
				if state, v := proc.Running(id, proc.Probe), f.read(r.Verdict()); state != proc.Alive || !strings.HasPrefix(v, tc.verdict) {
					t.Fatalf("run %v, verdict %q after an early hand-in", state, v)
				}
				if tc.hang {
					// The run is ended review_timeout after its own start, the clock it is read on.
					f.cmu.Lock()
					f.clock = id.Start.Add(46 * time.Minute)
					f.cmu.Unlock()
				} else {
					os.WriteFile(filepath.Join(bin, "go"), nil, 0o600)
				}
				f.files()
			}
			// The run is this process's child, reaped once it ends, so the kernel says when it is gone.
			gone := func(pid int) func() bool { return func() bool { return syscall.Kill(pid, 0) == syscall.ESRCH } }
			testwait.Until(t, time.Minute, 10*time.Millisecond, gone(id.PID), "the headless run never ended")
			runs := 1
			if tc.restart {
				noErr(t, task.Restart(context.Background(), f.e, "t1", "reviewer-1.r1", false, "", ""))
				f.files()
				if id, err = r.ReadIdent(); err != nil {
					t.Fatal(err)
				}
				testwait.Until(t, time.Minute, 10*time.Millisecond, gone(id.PID), "the second run never ended")
				runs = 2
			}
			f.files()
			f.files()
			argv := f.read(filepath.Join(bin, "argv"))
			st := f.seat("t1", "reviewer-1.r1")
			prompt := argv
			if tc.acp {
				prompt = f.read(filepath.Join(bin, "sent"))
			}
			if !strings.HasPrefix(argv, map[bool]string{false: "--print --session ", true: "acp --isolate\n"}[tc.acp]) || !strings.Contains(prompt, "You run headless") || len(f.host.spawned) != 1 {
				t.Fatalf("argv %q, prompt %q, panes %v", argv, prompt, f.host.spawned)
			}
			// Each run adds once; one ended before its turn did is incomplete.
			n := int64(runs)
			usage, last := taskdir.Usage{InputTokens: 7 * n, OutputTokens: 3 * n, CostUSD: 0.5 * float64(n), Runs: runs}, tc.reply+"\n"
			if tc.hang {
				usage, last = taskdir.Usage{Runs: 1, TokensIncomplete: 1, CostIncomplete: 1}, ""
			}
			if tc.hang && tc.acp {
				usage = taskdir.Usage{Runs: 1, TokensIncomplete: 1, CostUSD: 0.5}
			}
			if st.Usage == nil || *st.Usage != usage || f.read(r.Last()) != last || st.Collected != st.Gen || st.Gen != runs || st.Collecting != nil {
				t.Fatalf("usage %+v, last %q, collected %d of gen %d; logs %q", st.Usage, f.read(r.Last()), st.Collected, st.Gen, f.logs)
			}
			if v := f.read(r.Verdict()); !strings.HasPrefix(v, tc.verdict) || (v == "") != (tc.verdict == "") {
				t.Fatalf("verdict %q, want %q", v, tc.verdict)
			}
			exit := f.read(filepath.Join(f.sd("t1", "lead").Inbox(), f.key("exit", "t1", "reviewer-1.r1", st.Gen)))
			if (tc.exit == "") != (exit == "") || !strings.Contains(exit, tc.exit) || strings.Contains(exit, "sk-live") {
				t.Fatalf("exit notice %q, want %q", exit, tc.exit)
			}
			if fi, err := os.Lstat(r.HeadlessErr()); err != nil || fi.Mode() != 0o600 || fi.Size() > 1<<20 || !strings.Contains(f.read(r.HeadlessErr()), "[munsu cut the first") || !strings.Contains(f.read(r.HeadlessErr()), "FAIL stderr") || strings.Contains(f.read(r.HeadlessOut()), "FAIL stderr") {
				t.Fatalf("headless.err %v %v, out %q", fi, err, f.read(r.HeadlessOut()))
			}
			// A collect a crash cut after its event, before seat.yaml took the count, counts the
			// run once more on the next pass and appends no second event.
			if !tc.hang {
				st.Collected, st.Collecting = st.Gen-1, &taskdir.Collecting{Gen: st.Gen}
				if st.Usage.Runs == 1 {
					st.Usage = nil
				} else {
					st.Usage = &taskdir.Usage{InputTokens: 7, OutputTokens: 3, CostUSD: 0.5, Runs: 1}
				}
				noErr(t, store.WriteYAML(r.SeatYAML(), st))
			}
			// The ended run is not run again.
			f.files()
			if st := f.seat("t1", "reviewer-1.r1"); *st.Usage != usage || st.Collected != st.Gen {
				t.Fatalf("usage %+v after a cut collect, want %+v", st.Usage, usage)
			}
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
				kind := ev.Kind + " " + ev.Seat + ev.Detail
				if u := ev.Usage; u != nil {
					kind += fmt.Sprintf(" r%d gen=%d %s %d/%d $%g incomplete=%d,%d", ev.Round, ev.Gen, ev.Harness, u.InputTokens, u.OutputTokens, u.CostUSD, u.TokensIncomplete, u.CostIncomplete)
				}
				kinds = append(kinds, kind)
			}
			wantKinds, completed := []string{"task.started ", "round.opened " + rd[0].Sha}, "headless.completed reviewer-1.r1 r1 gen=1 "+st.Harness+" 7/3 $0.5 incomplete=0,0"
			switch {
			case tc.restart:
				wantKinds = append(wantKinds, completed, strings.Replace(completed, "gen=1", "gen=2", 1))
			case tc.hang && tc.done == "":
				wantKinds = append(wantKinds, "headless.completed reviewer-1.r1failed r1 gen=1 "+st.Harness+" 0/0 $0.5 incomplete=1,0")
			case tc.hang:
				wantKinds = append(wantKinds, "round.closed PASS", "headless.completed reviewer-1.r1failed r1 gen=1 "+st.Harness+" 0/0 $0 incomplete=1,1")
			case tc.done != "":
				wantKinds = append(wantKinds, "round.closed PASS", completed)
			case tc.verdict != "":
				wantKinds = append(wantKinds, completed, "round.closed PASS")
			default:
				wantKinds = append(wantKinds, completed)
			}
			if err != nil || !slices.Equal(kinds, wantKinds) {
				t.Fatalf("events %q, want %q: %v", kinds, wantKinds, err)
			}
			// Its run records break the seat's total down whole, by harness and round, failures included.
			tk, err := task.Load(f.e, "t1")
			noErr(t, err)
			sp, err := tk.Spend()
			if err != nil || sp.Total != usage || sp.Seats["reviewer-1.r1"] != usage || sp.ByHarness[st.Harness] != usage || sp.ByRound[1] != usage || len(sp.Runs) != runs || sp.Unattributed != nil {
				t.Fatalf("spend %+v, want %+v: %v", sp, usage, err)
			}
		})
	}
}
