package watch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"io"
	"log"
	"runtime"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/redact"
	"github.com/minhtri2710/munsu/internal/search"
	"github.com/minhtri2710/munsu/internal/snapshot"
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
		{"a turn its provider refuses", "FAIL: 401 rate limit, key sk-live0123456789abcdef", "", "ended with no verdict: its harness reported a failed turn, a refused login: log in to the harness again.", "", false, false, false},
		{"an ACP turn that hangs, deaf to its cancel, past its deadline", "looking", "", "its output cannot be read", "", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			bin := filepath.Join(filepath.Dir(f.primary), "bin")
			result := `{"type":"result","subtype":"success","is_error":false,"result":"` + tc.reply + `","total_cost_usd":0.5,"usage":{"input_tokens":7,"output_tokens":3}}`
			refused := strings.Contains(tc.name, "refuses")
			if refused {
				result = strings.Replace(result, `"is_error":false`, `"is_error":true,"api_error_status":401`, 1)
			}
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
			if !strings.HasPrefix(argv, map[bool]string{false: "--print --session ", true: "acp --isolate\n"}[tc.acp]) || !strings.Contains(prompt, "Headless:") || len(f.host.spawned) != 1 {
				t.Fatalf("argv %q, prompt %q, panes %v", argv, prompt, f.host.spawned)
			}
			// Each run adds once; one ended before its turn did is incomplete.
			n := int64(runs)
			usage, last := taskdir.Usage{InputTokens: 7 * n, OutputTokens: 3 * n, CostUSD: 0.5 * float64(n), Runs: runs}, tc.reply+"\n"
			if refused {
				last = ""
			}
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
				if p := ev.Policy; p != nil {
					kind = fmt.Sprintf("%s %s gen=%d %s %s %s isolated=%v resumed=%v", ev.Kind, ev.Seat, ev.Gen, ev.Harness, p.Mode, p.Access, p.Isolated, p.Resumed)
				}
				// Only a run munsu is the client of tells what was denied, here nothing.
				if ev.Usage != nil && (ev.Denied != nil) != tc.acp || ev.Denied != nil && *ev.Denied != 0 {
					t.Fatalf("event %+v has denials %v", ev, ev.Denied)
				}
				if u := ev.Usage; u != nil {
					kind += fmt.Sprintf(" r%d gen=%d %s %d/%d $%g incomplete=%d,%d", ev.Round, ev.Gen, ev.Harness, u.InputTokens, u.OutputTokens, u.CostUSD, u.TokensIncomplete, u.CostIncomplete)
				}
				kinds = append(kinds, kind)
			}
			launched := "seat.launched reviewer-1.r1 gen=1 " + st.Harness + " headless read isolated=true resumed=false"
			wantKinds, completed := []string{"task.started ", "seat.launched soldier-1 gen=1 fake pane write isolated=true resumed=false", "round.opened " + rd[0].Sha, launched}, "headless.completed reviewer-1.r1 r1 gen=1 "+st.Harness+" 7/3 $0.5 incomplete=0,0"
			switch {
			case tc.restart:
				wantKinds = append(wantKinds, completed, strings.Replace(launched, "gen=1", "gen=2", 1), strings.Replace(completed, "gen=1", "gen=2", 1))
			case tc.hang && tc.done == "":
				wantKinds = append(wantKinds, "headless.completed reviewer-1.r1failed r1 gen=1 "+st.Harness+" 0/0 $0.5 incomplete=1,0")
			case tc.hang:
				wantKinds = append(wantKinds, "round.closed PASS", "headless.completed reviewer-1.r1failed r1 gen=1 "+st.Harness+" 0/0 $0 incomplete=1,1")
			case tc.done != "":
				wantKinds = append(wantKinds, "round.closed PASS", completed)
			case refused:
				wantKinds = append(wantKinds, strings.Replace(completed, "reviewer-1.r1 ", "reviewer-1.r1failed ", 1))
			case tc.verdict != "":
				wantKinds = append(wantKinds, completed, "round.closed PASS")
			default:
				wantKinds = append(wantKinds, completed)
			}
			if err != nil || !slices.Equal(kinds, wantKinds) {
				t.Fatalf("events %q, want %q: %v", kinds, wantKinds, err)
			}
			// Search reads a reply handed in as the review it became, and one never handed in, with
			// the exit notice that says why, only as conversation.
			found := func(text string, conversations bool) (kinds []string) {
				p, err := search.Find(context.Background(), f.e, search.Query{Text: text, Conversations: conversations})
				noErr(t, err)
				for _, x := range p.Hits {
					kinds = append(kinds, x.Kind)
				}
				slices.Sort(kinds)
				return slices.Compact(kinds)
			}
			switch {
			case tc.done == "" && tc.verdict != "":
				if got := found("sound", false); !slices.Contains(got, search.KindReview) {
					t.Fatalf("promoted reply found as %q", got)
				}
			case tc.exit != "":
				reply := tc.reply
				if tc.hang {
					// A turn that hangs leaves no reply, only the reason in the notice.
					reply = "cannot be read"
				} else if refused {
					reply = "a refused login"
				}
				if got, all := found(reply, false), found(reply, true); got != nil || !slices.Equal(all, []string{search.KindConversation}) {
					t.Fatalf("%q, never handed in, found as %q, with conversations %q", reply, got, all)
				}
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

// TestHeadlessOnly: a task whose seats all run headless needs no pane host: it starts, a restart
// ends its live run and runs it again, whose reply votes and closes the round, a resume finds it
// whole, and its stop ends it, with the host not installed and never asked for, by the commands
// or the watcher's passes.
func TestHeadlessOnly(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	bin := filepath.Join(filepath.Dir(f.primary), "bin")
	noErr(t, os.MkdirAll(bin, 0o700))
	result := `{"type":"result","subtype":"success","is_error":false,"result":"PASS sound","usage":{"input_tokens":7,"output_tokens":3}}`
	v, err := os.ReadFile(f.e.Home.Verified())
	noErr(t, err)
	for p, body := range map[string]string{
		filepath.Join(bin, "fakeagent"): "#!/bin/sh\nuntil [ -f \"$(dirname \"$0\")/go\" ]; do sleep 0.02; done\necho '" + result + "'\n",
		f.e.Home.Layouts("ask.yaml"):    "name: ask\nroles:\n  advisor: {harness: fake, count: 1, access: read, prompt: reviewer.md, headless: true}\ncouncil: true\nlimits: {max_seats: 1}\n",
		f.e.Home.Verified():             string(v) + "- {harness: fake, version: \"1.0\", provider: git-worktree, args: " + fakeKey + ", headless: true}\n",
	} {
		noErr(t, os.WriteFile(p, []byte(body), 0o700))
	}
	for i, kv := range f.e.Environ {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			f.e.Environ[i] = "PATH=" + bin + ":" + v
		}
	}
	var asked atomic.Int32
	f.e.Host = func(name string) (pane.Host, error) { asked.Add(1); return nil, pane.NotInstalled(name) }
	f.w.e = f.e
	f.start("t1", "ask")
	r := f.sd("t1", "advisor-1.r1")
	gone := func(pid int) func() bool { return func() bool { return syscall.Kill(pid, 0) == syscall.ESRCH } }
	f.files()
	first, err := r.ReadIdent()
	noErr(t, err)
	noErr(t, task.Restart(context.Background(), f.e, "t1", "advisor-1.r1", false, "", ""))
	testwait.Until(t, time.Minute, 10*time.Millisecond, gone(first.PID), "the restart left the first run")
	noErr(t, os.WriteFile(filepath.Join(bin, "go"), nil, 0o600))
	f.files()
	second, err := r.ReadIdent()
	noErr(t, err)
	testwait.Until(t, time.Minute, 10*time.Millisecond, gone(second.PID), "the second run never ended")
	f.files()
	if v, st := f.read(r.Verdict()), f.seat("t1", "advisor-1.r1"); !strings.HasPrefix(v, "PASS") || st.Gen != 2 || !strings.Contains(f.read(f.dir("t1").Round()), " PASS\n") {
		t.Fatalf("verdict %q, gen %d, round %q, logs %q", v, st.Gen, f.read(f.dir("t1").Round()), f.logs)
	}
	_, err = task.Start(context.Background(), f.e, task.StartOpts{ID: "t1"})
	noErr(t, err)
	f.files()
	if _, err := task.Stop(context.Background(), f.e, "t1", task.StopOpts{}); err != nil || len(f.host.spawned)+len(f.host.killed) != 0 || exists(f.path("t1")) || asked.Load() != 0 {
		t.Fatalf("stop %v, panes spawned %v killed %v, host asked %d times", err, f.host.spawned, f.host.killed, asked.Load())
	}
	f.files()
	if asked.Load() != 0 {
		t.Fatalf("the passes after the stop asked the host %d times", asked.Load())
	}
}

// TestHeadlessWriter: a headless hand-in writer runs once, with no pane host, in a tree of its
// own: a run that commits and hands in with munsu done opens a round on that sha, whose headless
// reader passes it, and is never run again. A run that ends with no munsu done, its reply alone,
// hands in nothing and the lead is told, as of one ended past review_timeout; mail waits for the
// next run, which only a restart starts. Each run's usage counts on the seat.
func TestHeadlessWriter(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, mode, exit, again string }{
		{"a run that commits and hands in", "commit", "", ""},
		{"a reply with no munsu done, then a restart that commits", "reply", "ended with no hand-in: its run made no munsu done", "commit"},
		{"a reply its lead's inbox cannot take, then a new watcher", "reply", "ended with no hand-in: its run made no munsu done", ""},
		{"a run that slept past review_timeout, then ran past it", "hang", "ended with no hand-in: munsu ended its run once it had run review_timeout", ""},
		{"a run that slept past review_timeout, then replied", "reply", "ended with no hand-in: its run made no munsu done", ""},
		{"a run past review_timeout", "hang", "ended with no hand-in: munsu ended its run once it had run review_timeout", ""},
		{"a provider's limit, then a restart that commits, told by a new watcher", "limit", "ended with no hand-in: its run made no munsu done; its harness reported a failed turn, a rate, usage or load limit: wait until it ends.", "commit"},
		// The first run's answer, its mtime past the restart, is not the second run's.
		{"a run that commits, then a restart that only replies", "commit", "", "reply"},
		{"a run that commits, then a restart that hands the same sha in", "commit", "", "same"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			bin := filepath.Join(filepath.Dir(f.primary), "bin")
			noErr(t, os.MkdirAll(bin, 0o700))
			// The writer, by its mode file, commits in its tree and hands in by writing rw/done as
			// munsu done does, hangs, or only replies; every run replies PASS, which hands in
			// nothing for a writer.
			agent := "#!/bin/sh\nd=$(dirname \"$0\")\n" +
				"echo '{\"type\":\"assistant\",\"message\":{\"content\":[{\"type\":\"text\",\"text\":\"sk-live-SECRET123456\"},{\"type\":\"tool_use\",\"name\":\"Bash\",\"input\":{\"command\":\"cat sk-live-SECRET123456\"}}]}}'\ncase \"$(cat \"$d/mode-$MUNSU_SEAT\" 2>/dev/null)\" in\n" +
				"hang) while :; do sleep 1; done;;\n" +
				"limit) echo '{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":true,\"api_error_status\":429,\"result\":\"over \\u001b[31mthe limit, Authorization: Bearer sk-ant-0123456789abcdef0123456789" + strings.Repeat(" wait", 1000) + "\",\"usage\":{\"input_tokens\":7,\"output_tokens\":3}}'; exit 1;;\n" +
				"same) printf 'sha: %s\\ngen: %s\\nbody: again\\n' \"$(git rev-parse HEAD)\" \"$MUNSU_GEN\" > \"$(dirname \"$MUNSU_BUSY\")/done\";;\n" +
				"commit) date > work.txt && git add work.txt && git commit -qm work && printf 'sha: %s\\ngen: %s\\nbody: did it\\n' \"$(git rev-parse HEAD)\" \"$MUNSU_GEN\" > \"$(dirname \"$MUNSU_BUSY\")/done\";;\nesac\n" +
				"echo '{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"result\":\"PASS done\",\"usage\":{\"input_tokens\":7,\"output_tokens\":3}}'\n"
			v, err := os.ReadFile(f.e.Home.Verified())
			noErr(t, err)
			for p, body := range map[string]string{
				filepath.Join(bin, "fakeagent"):      agent,
				filepath.Join(bin, "mode-soldier-1"): tc.mode,
				f.e.Home.Layouts("hw.yaml"):          "name: hw\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true, headless: true, worktree: git-worktree, prompt: soldier.md}\n  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md, headless: true}\n",
				f.e.Home.Verified():                  string(v) + "- {harness: fake, version: \"1.0\", provider: git-worktree, args: " + fakeKey + ", headless: true}\n- {harness: fake, version: \"1.0\", provider: git-worktree, args: " + fakeKey + ", headless: true, writer: true}\n",
			} {
				noErr(t, os.WriteFile(p, []byte(body), 0o700))
			}
			for i, kv := range f.e.Environ {
				if v, ok := strings.CutPrefix(kv, "PATH="); ok {
					f.e.Environ[i] = "PATH=" + bin + ":" + v
				}
			}
			var asked atomic.Int32
			f.e.Host = func(name string) (pane.Host, error) { asked.Add(1); return nil, pane.NotInstalled(name) }
			f.w.e = f.e
			f.start("t1", "hw")
			w := f.sd("t1", "soldier-1")
			gone := func(pid int) func() bool { return func() bool { return syscall.Kill(pid, 0) == syscall.ESRCH } }
			// view reads the writer as munsu view does, with fd: what its runs showed since fd's
			// last read, and its state.
			view := func(fd *snapshot.Feed) ([]string, snapshot.SeatState) {
				t.Helper()
				s, err := snapshot.One(f.e, fd, "t1", "soldier-1")
				noErr(t, err)
				if all := strings.Join(s.Activity, "\n"); s.ActivityNote != "" || strings.Contains(all, "SECRET") || strings.Contains(all, "cat ") {
					t.Fatalf("activity %q, note %q", s.Activity, s.ActivityNote)
				}
				return fd.Take(), s.Tasks[0].Seats[0].State
			}
			feed := func() *snapshot.Feed { fd := &snapshot.Feed{}; fd.Follow("t1/soldier-1"); return fd }
			kept := feed()
			want := []string{"run 1", "reply", "tool Bash", "ended, 7 in · 3 out tokens"}
			if tc.mode == "limit" {
				want[3] = "failed, 7 in · 3 out tokens"
			}
			run := func() proc.Ident {
				t.Helper()
				f.files()
				id, err := w.ReadIdent()
				noErr(t, err)
				if strings.HasPrefix(tc.name, "a run that slept") {
					f.advance(id.Start.Sub(f.clock))
					f.sleep(46 * time.Minute)
					if tc.mode == "hang" {
						f.files()
						if gone(id.PID)() {
							t.Fatal("a run that slept was ended")
						}
					}
				}
				if tc.mode == "hang" && f.seat("t1", "soldier-1").Gen == 1 {
					// A view of the live run shows what it did so far; closing it mid-run leaves
					// the run be.
					var got []string
					testwait.Until(t, time.Minute, 10*time.Millisecond, func() bool {
						l, st := view(kept)
						got = append(got, l...)
						return st == snapshot.SeatAlive && slices.Contains(got, "tool Bash")
					}, "a view of the live run never showed its tool call")
					want, kept = want[:3], feed()
					f.cmu.Lock()
					f.clock = id.Start.Add(46*time.Minute + f.asleep)
					f.cmu.Unlock()
					f.files()
				}
				testwait.Until(t, time.Minute, 10*time.Millisecond, gone(id.PID), "the writer's run never ended")
				for range 3 {
					f.files()
				}
				return id
			}
			in, cut := f.sd("t1", "lead").Inbox(), strings.HasSuffix(tc.name, "a new watcher")
			if cut {
				noErr(t, errors.Join(os.MkdirAll(in, 0o700), os.Chmod(in, 0o500)))
			}
			first := run()
			if cut {
				noErr(t, os.Chmod(in, 0o700))
				f.w = newWatcher(context.Background(), f.e, f.sys)
				f.files()
			}
			lead := func() string {
				tk, err := task.Load(f.e, "t1")
				noErr(t, err)
				m, err := tk.UnackedMail("lead")
				return fmt.Sprint(m, err, f.seat("t1", "soldier-1").Gen)
			}
			before := lead()
			// Two views at once of the ended run each read it whole, and leave it, its mail and
			// its generation as they were.
			var wg sync.WaitGroup
			for _, fd := range []*snapshot.Feed{kept, feed()} {
				wg.Go(func() {
					if got, _ := view(fd); !slices.Equal(got, want) {
						t.Errorf("a view read %q, want %q", got, want)
					}
				})
			}
			wg.Wait()
			if after := lead(); after != before {
				t.Fatalf("lead mail and gen %s after views, want %s", after, before)
			}
			exit := f.read(filepath.Join(f.sd("t1", "lead").Inbox(), f.key("exit", "t1", "soldier-1", 1)))
			if (tc.exit == "") != (exit == "") || !strings.Contains(exit, tc.exit) {
				t.Fatalf("exit notice %q, want %q; logs %q", exit, tc.exit, f.logs)
			}
			// The provider's words come only in the evidence frame, with no key.
			head, said, _ := strings.Cut(exit, redact.ScreenFrame)
			failed := f.seat("t1", "soldier-1").Failed()
			if limit := tc.mode == "limit"; limit != strings.Contains(said, "over the limit") || strings.Contains(head, "over the limit") || strings.Contains(exit, "0123456789abcdef") || limit != (failed != nil) ||
				limit && (failed.Class != harness.FailedLimit || len(failed.Text) != 2<<10 || strings.Contains(failed.Text, "0123456789abcdef") || !strings.Contains(failed.Text, "over the limit") || strings.Contains(exit, "\x1b") || strings.Contains(said, "Bash")) {
				t.Fatalf("exit notice %q, failure %+v", exit, failed)
			}
			// The ended run is never run again by a pass; a message to it waits for a restart.
			if again, err := w.ReadIdent(); err != nil || again != first || f.seat("t1", "soldier-1").Gen != 1 {
				t.Fatalf("ident %+v %v after later passes, want %+v", again, err, first)
			}
			if tc.again != "" {
				_, err := task.Send(f.e, "t1/soldier-1", []byte("commit it"), false, false)
				noErr(t, err)
				if note := f.e.DeadNote("t1/soldier-1"); !strings.Contains(note, "runs headless") || !strings.Contains(note, "munsu restart t1/soldier-1") {
					t.Fatalf("send note %q", note)
				}
				noErr(t, os.WriteFile(filepath.Join(bin, "mode-soldier-1"), []byte(tc.again), 0o600))
				answers, _ := os.ReadDir(w.AnsweredHandin())
				chmod := func(mode os.FileMode) {
					for _, d := range answers {
						noErr(t, os.Chmod(filepath.Join(w.AnsweredHandin(), d.Name()), mode))
					}
				}
				for _, d := range answers {
					later := time.Now().Add(time.Hour)
					noErr(t, os.Chtimes(filepath.Join(w.AnsweredHandin(), d.Name()), later, later))
				}
				noErr(t, task.Restart(context.Background(), f.e, "t1", "soldier-1", false, "", ""))
				if failed := f.seat("t1", "soldier-1").Failed(); failed != nil {
					t.Fatalf("a seat started again still has failure %+v", failed)
				}
				if tc.again == "reply" {
					// An answer that cannot be read keeps no end and tells nothing; a pass once it
					// can tells it.
					chmod(0)
				}
				id := run()
				if tc.again == "reply" {
					if why, _ := w.ExitWhy(2); why != "" || !slices.ContainsFunc(f.logs, func(l string) bool { return strings.Contains(l, "read its hand-in answers") }) {
						t.Fatalf("exit %q with an unreadable answer; logs %q", why, f.logs)
					}
					chmod(0o600)
					f.files()
				}
				exit := f.read(filepath.Join(f.sd("t1", "lead").Inbox(), f.key("exit", "t1", "soldier-1", 2)))
				if why, _ := w.ExitWhy(2); why == "" || (tc.again == "reply") != strings.Contains(exit, "ended with no hand-in: its run made no munsu done.") || id.PID == first.PID || f.seat("t1", "soldier-1").Failed() != nil {
					t.Fatalf("second run's exit %q, notice %q", why, exit)
				}
				// The view kept open reads the new generation's run alone.
				want[3] = "ended, 7 in · 3 out tokens"
				if got, _ := view(kept); !slices.Equal(got, append([]string{"run 2"}, want[1:]...)) {
					t.Fatalf("the kept view read %q after a restart", got)
				}
			}
			committed := tc.mode == "commit" || tc.again == "commit"
			answers := map[string]int{"": 1, "reply": 1, "commit": 1, "same": 2}[tc.again]
			if committed {
				r := f.sd("t1", "reviewer-1.r1")
				id, err := r.ReadIdent()
				noErr(t, err)
				testwait.Until(t, time.Minute, 10*time.Millisecond, gone(id.PID), "the reader's run never ended")
				f.files()
			}
			rs, err := f.dir("t1").Rounds()
			noErr(t, err)
			tip := git(t, f.seat("t1", "soldier-1").Tree.Path, "rev-parse", "HEAD")
			handins, _ := os.ReadDir(w.AnsweredHandin())
			if committed != (len(rs) == 1 && rs[0].Sha == tip && rs[0].Outcome == taskdir.RoundPass && len(handins) == answers) || !committed && len(rs)+len(handins) != 0 {
				t.Fatalf("rounds %+v, tip %s, hand-ins %d; logs %q", rs, tip, len(handins), f.logs)
			}
			runs := map[bool]int{false: 1, true: 2}[tc.again != ""]
			if st := f.seat("t1", "soldier-1"); st.Usage == nil || st.Usage.Runs != runs || st.Collected != st.Gen || st.Gen != runs {
				t.Fatalf("writer usage %+v, collected %d of gen %d", st.Usage, st.Collected, st.Gen)
			}
			if _, err := task.Stop(context.Background(), f.e, "t1", task.StopOpts{Discard: true}); err != nil || exists(f.path("t1")) || asked.Load() != 0 {
				t.Fatalf("stop %v, host asked %d times; logs %q", err, asked.Load(), f.logs)
			}
		})
	}
}

// TestOnDemandPaneReader: a headless writer whose pane reader only munsu review opens starts and
// resumes with no pane host, its lead then inbox-only, else adopted; the review that needs the
// reader's pane is refused while the host is missing and opens the pane once it is not.
func TestOnDemandPaneReader(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		missing bool
		lead    string
		err     string
	}{
		{"the host is missing", true, "", "pane host fake is not installed"},
		{"the host is there", false, "lead:%1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			v, err := os.ReadFile(f.e.Home.Verified())
			noErr(t, err)
			for p, body := range map[string]string{
				f.e.Home.Layouts("od.yaml"): "name: od\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true, headless: true, worktree: git-worktree, prompt: soldier.md}\n  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md}\nreview_on_demand: true\n",
				f.e.Home.Verified():         string(v) + "- {harness: fake, version: \"1.0\", provider: git-worktree, args: " + fakeKey + ", headless: true, writer: true}\n",
			} {
				noErr(t, os.WriteFile(p, []byte(body), 0o600))
			}
			host := f.e.Host
			f.e.Host = func(name string) (pane.Host, error) {
				if tc.missing {
					return nil, pane.NotInstalled(name)
				}
				return host(name)
			}
			f.w.e = f.e
			tk := f.start("t1", "od")
			_, err = task.Start(context.Background(), f.e, task.StartOpts{ID: "t1"})
			noErr(t, err)
			if got := f.about("t1").Lead.String(); got != tc.lead {
				t.Fatalf("lead %q, want %q", got, tc.lead)
			}
			st := f.seat("t1", "soldier-1")
			git(t, st.Tree.Path, "commit", "-q", "--allow-empty", "-m", "work")
			noErr(t, tk.TakeHandin(f.e, git(t, st.Tree.Path, "rev-parse", "HEAD")))
			_, _, err = task.Review(context.Background(), f.e, "t1", "")
			if tc.err == "" {
				noErr(t, err)
			} else if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("review: %v, want %q", err, tc.err)
			}
			if rs, _ := f.dir("t1").Rounds(); (len(rs) == 1) != (tc.err == "") || slices.Contains(f.host.spawned, "t1/reviewer-1.r1") != (tc.err == "") {
				t.Fatalf("rounds %+v, panes spawned %v", rs, f.host.spawned)
			}
		})
	}
}

// TestHeadlessUncertainLaunch: a headless seat with LaunchPending and a dead owner transitions
// to LaunchUncertain, posts NoticeUncertain once, never double-launches, and fails closed on
// budget (Uncollected == 1).
func TestHeadlessUncertainLaunch(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	v, err := os.ReadFile(f.e.Home.Verified())
	noErr(t, err)
	noErr(t, os.WriteFile(f.e.Home.Layouts("head.yaml"), []byte(
		"name: head\nlimits: {max_tokens: 100}\nroles:\n"+
			"  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}\n"+
			"  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md, headless: true}\n"), 0o600))
	noErr(t, os.WriteFile(f.e.Home.Verified(), []byte(string(v)+"- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+fakeKey+", headless: true}\n"), 0o600))
	tk := f.start("t1", "head")
	f.handIn("t1")
	f.files()
	// Simulate crash between writing LaunchPending and writing ident: owner PID 0/dead.
	r := f.sd("t1", "reviewer-1.r1")
	st := f.seat("t1", "reviewer-1.r1")
	st.Launch = &taskdir.Launch{
		Gen:   st.Gen,
		At:    time.Unix(1700000000, 0).UTC(),
		Owner: proc.Ident{PID: os.Getpid(), Start: time.Unix(1000000000, 0).UTC(), Program: "munsu"},
		State: taskdir.LaunchPending,
	}
	noErr(t, store.WriteYAML(r.SeatYAML(), st))

	f.files()
	f.files()
	after := f.seat("t1", "reviewer-1.r1")
	if !after.HasUncertainLaunch() {
		t.Fatalf("launch = %+v, want LaunchUncertain", after.Launch)
	}
	if _, ierr := r.ReadIdent(); !os.IsNotExist(ierr) {
		t.Fatalf("watcher double-launched uncertain seat; ident err = %v", ierr)
	}
	noticeKey := tk.NoticeKey(task.NoticeUncertain, "reviewer-1.r1", after.Gen).String()
	var matched []string
	for _, n := range f.inbox("t1", "lead") {
		if n == noticeKey {
			matched = append(matched, n)
		}
	}
	if len(matched) != 1 {
		t.Fatalf("uncertain notices = %v, want 1 (%s)", matched, noticeKey)
	}
	if body := f.read(filepath.Join(f.sd("t1", "lead").Inbox(), noticeKey)); !strings.Contains(body, "uncertain") || !strings.Contains(body, "munsu restart t1/reviewer-1.r1") {
		t.Fatalf("uncertain notice body = %q", body)
	}
	// Budget fails closed: Uncollected == 1 refuses opening a new round or restarting.
	u, err := tk.Usage()
	noErr(t, err)
	if u.Uncollected != 1 {
		t.Fatalf("usage.Uncollected = %d, want 1", u.Uncollected)
	}
	if err := task.Restart(context.Background(), f.e, "t1", "reviewer-1.r1", false, "", ""); err == nil || !strings.Contains(err.Error(), "not yet counted") {
		t.Fatalf("restart under budget with uncertain launch: %v, want uncollected budget refusal", err)
	}
	// Pre-flock read in fastStartHeadless must not pollute ps.seats under w.try.
	st.Launch.State = taskdir.LaunchPending
	noErr(t, store.WriteYAML(r.SeatYAML(), st))
	f.w.mu.Lock()
	ps := &pass{}
	f.w.fastStartHeadless([]*task.Task{tk}, ps)
	f.w.mu.Unlock()
	if len(ps.seats) != 0 {
		t.Fatalf("fastStartHeadless polluted ps.seats with pre-flock state: %v", ps.seats)
	}
	// collectDead must decrement w.starting even when w.ctx is canceled before the job runs.
	cctx, ccancel := context.WithCancel(context.Background())
	cw := newWatcher(cctx, f.e, f.sys)
	ccancel()
	cw.mu.Lock()
	cw.collectDead(tk, "reviewer-1.r1", st.Gen, proc.Ident{PID: 1})
	cw.mu.Unlock()
	cw.jobs.Wait()
	cw.mu.Lock()
	leftStarting, leftBusy := len(cw.starting), len(cw.busy)
	cw.mu.Unlock()
	if leftStarting != 0 || leftBusy != 0 {
		t.Fatalf("collectDead leaked state on canceled ctx: starting=%d busy=%d", leftStarting, leftBusy)
	}
}

// TestLingerFlockSafety: watcher.linger acquires the task flock before checking and killing, so
// it waits for a concurrent flock holder (such as Restart) and skips killing once gen advances.
func TestLingerFlockSafety(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	v, err := os.ReadFile(f.e.Home.Verified())
	noErr(t, err)
	noErr(t, os.WriteFile(f.e.Home.Layouts("head.yaml"), []byte(
		"name: head\nroles:\n"+
			"  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}\n"+
			"  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md, headless: true}\n"), 0o600))
	noErr(t, os.WriteFile(f.e.Home.Verified(), []byte(string(v)+"- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+fakeKey+", headless: true}\n"), 0o600))
	tk := f.start("t1", "head")
	f.handIn("t1")
	f.files()
	r := f.sd("t1", "reviewer-1.r1")
	st := f.seat("t1", "reviewer-1.r1")
	id := proc.Ident{PID: 424242, Start: f.clock, Program: "fakeagent"}
	noErr(t, store.WriteYAML(r.Ident(), id))

	lk, err := store.LockTasks(f.e.Home, []string{"t1"})
	noErr(t, err)
	f.cmu.Lock()
	f.clock = id.Start.Add(46 * time.Minute)
	f.cmu.Unlock()
	f.w.mu.Lock()
	f.w.linger(tk, "reviewer-1.r1", st.Gen, id)
	f.w.mu.Unlock()
	// Advance gen while holding the flock; linger must observe gen change once released and not kill.
	st.Gen++
	noErr(t, store.WriteYAML(r.SeatYAML(), st))
	lk.Unlock()
	f.w.jobs.Wait()
	if got := f.seat("t1", "reviewer-1.r1").Gen; got != st.Gen {
		t.Fatalf("gen = %d, want %d", got, st.Gen)
	}
}

// TestHeadlessStartingSkipsContention: while a task has an in-flight headless-start job, files()
// skips trying its flock and does not report flock contention, avoiding 15ms retry spins.
func TestHeadlessStartingSkipsContention(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.start("t1", "duo")
	lk, err := store.LockTasks(f.e.Home, []string{"t1"})
	noErr(t, err)
	defer lk.Unlock()
	f.w.mu.Lock()
	f.w.starting["t1"] = 1
	f.w.mu.Unlock()
	active, contended := f.w.files()
	if !active || contended {
		t.Fatalf("files() with starting[t1]=1: active=%v contended=%v, want active=true contended=false", active, contended)
	}
	f.w.mu.Lock()
	delete(f.w.starting, "t1")
	f.w.mu.Unlock()
	_, contended = f.w.files()
	if !contended {
		t.Fatalf("files() with held flock and no starting[t1]: contended=false, want true")
	}
}

// TestHeadlessConcurrentStartOffMu verifies that multiple headless-start jobs run concurrently
// off w.mu without racing while w.files() is repeatedly running in parallel.
func TestHeadlessConcurrentStartOffMu(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	v, err := os.ReadFile(f.e.Home.Verified())
	noErr(t, err)
	noErr(t, os.WriteFile(f.e.Home.Layouts("hw.yaml"), []byte(
		"name: hw\nroles:\n"+
			"  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md, headless: true, worktree: git-worktree}\n"+
			"  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md, headless: true}\n"), 0o600))
	noErr(t, os.WriteFile(f.e.Home.Verified(), []byte(string(v)+"- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+fakeKey+", headless: true}\n- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+fakeKey+", headless: true, writer: true}\n"), 0o600))
	bin := filepath.Join(filepath.Dir(f.primary), "bin")
	noErr(t, os.MkdirAll(bin, 0o700))
	noErr(t, os.WriteFile(filepath.Join(bin, "fakeagent"), []byte("#!/bin/sh\necho ok\n"), 0o700))
	for i, kv := range f.e.Environ {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			f.e.Environ[i] = "PATH=" + bin + ":" + v
		}
	}
	f.w.e.Environ = f.e.Environ

	const n = 6
	for i := range n {
		f.start(fmt.Sprintf("h%d", i), "hw")
	}
	// A seat whose exit reason cannot be read is not started; the others are.
	noErr(t, os.Mkdir(f.sd("h0", "soldier-1").Exit(), 0o700))
	stopFiles := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopFiles:
				return
			default:
				f.w.files()
			}
		}
	}()
	testwait.Until(t, 10*time.Second, 10*time.Millisecond, func() bool {
		for i := 1; i < n; i++ {
			if _, err := os.Lstat(f.sd(fmt.Sprintf("h%d", i), "soldier-1").Ident()); err != nil {
				return false
			}
		}
		return true
	}, "all headless seats started")
	close(stopFiles)
	wg.Wait()
	f.w.jobs.Wait()
	if _, err := os.Lstat(f.sd("h0", "soldier-1").Ident()); !os.IsNotExist(err) {
		t.Fatalf("seat with an unreadable exit reason started: ident %v", err)
	}
	if logs := strings.Join(f.logs, "\n"); !strings.Contains(logs, "read why h0/soldier-1 stopped") {
		t.Fatalf("logs %q, want the unreadable exit reason named", logs)
	}
}

// TestHeadlessBurstAckToActLatency measures ack -> act latency (from a task becoming visible and
// waking the watcher to its headless seat ident being written) under a 50-task burst arriving over
// ~500ms with the real kqueue waker loop.
func TestHeadlessBurstAckToActLatency(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("its bounds were measured on darwin only")
	}
	f := newFixture(t)
	v, err := os.ReadFile(f.e.Home.Verified())
	noErr(t, err)
	noErr(t, os.WriteFile(f.e.Home.Layouts("hw.yaml"), []byte(
		"name: hw\nroles:\n"+
			"  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md, headless: true, worktree: git-worktree}\n"+
			"  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md, headless: true}\n"), 0o600))
	noErr(t, os.WriteFile(f.e.Home.Verified(), []byte(string(v)+"- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+fakeKey+", headless: true}\n- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+fakeKey+", headless: true, writer: true}\n"), 0o600))
	bin := filepath.Join(filepath.Dir(f.primary), "bin")
	noErr(t, os.MkdirAll(bin, 0o700))
	noErr(t, os.WriteFile(filepath.Join(bin, "fakeagent"), []byte("#!/bin/sh\nsleep 1\n"), 0o700))
	for i, kv := range f.e.Environ {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			f.e.Environ[i] = "PATH=" + bin + ":" + v
		}
	}

	const n = 50
	stage := filepath.Join(t.TempDir(), "stage")
	noErr(t, os.MkdirAll(stage, 0o700))
	f.start("seed", "hw")
	seedDir := f.path("seed")
	seedTaskYAML, err := os.ReadFile(filepath.Join(seedDir, "task.yaml"))
	noErr(t, err)
	seedLayoutYAML, err := os.ReadFile(filepath.Join(seedDir, "layout.yaml"))
	noErr(t, err)
	seedSeatYAML, err := os.ReadFile(f.sd("seed", "soldier-1").SeatYAML())
	noErr(t, err)
	seedPrompt, err := os.ReadFile(filepath.Join(seedDir, "roles", "soldier.md"))
	noErr(t, err)
	seedBrief, err := os.ReadFile(filepath.Join(seedDir, "brief.md"))
	noErr(t, err)
	noErr(t, os.RemoveAll(seedDir))

	workDir := filepath.Join(t.TempDir(), "wt")
	noErr(t, os.MkdirAll(workDir, 0o700))
	var seatTemplate taskdir.Seat
	noErr(t, store.DecodeYAML(seedSeatYAML, &seatTemplate))
	seatTemplate.Tree.Path = workDir
	for i := range n {
		id := fmt.Sprintf("b%02d", i)
		d := taskdir.Dir(filepath.Join(stage, id))
		noErr(t, os.MkdirAll(d.Roles(), 0o700))
		sd := d.Seat("soldier-1")
		noErr(t, os.MkdirAll(sd.Inbox(), 0o700))
		noErr(t, os.MkdirAll(sd.Outbox(), 0o700))
		noErr(t, os.MkdirAll(sd.Handin(), 0o700))
		noErr(t, os.MkdirAll(sd.ReqIn(), 0o700))
		ty := strings.ReplaceAll(string(seedTaskYAML), "id: seed", "id: "+id)
		ty = strings.ReplaceAll(ty, "uuid: ", fmt.Sprintf("uuid: u%02d-", i))
		noErr(t, os.WriteFile(d.TaskYAML(), []byte(ty), 0o600))
		noErr(t, os.WriteFile(d.LayoutYAML(), seedLayoutYAML, 0o600))
		noErr(t, store.WriteYAML(sd.SeatYAML(), &seatTemplate))
		noErr(t, os.WriteFile(d.Role("soldier"), seedPrompt, 0o600))
		noErr(t, os.WriteFile(d.Brief(), seedBrief, 0o600))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := realSys()
	s.log = log.New(io.Discard, "", 0)
	done := make(chan error, 1)
	go func() {
		_, err := run(ctx, f.e, s, false)
		done <- err
	}()
	testwait.Until(t, 5*time.Second, 5*time.Millisecond, func() bool {
		b, err := beat.ReadBeat(f.e.Home)
		return err == nil && !b.Ready.IsZero()
	}, "watcher never became ready")
	time.Sleep(30 * time.Millisecond)

	ackAt := make([]time.Time, n)
	actAt := make([]time.Time, n)
	var actMu sync.Mutex
	var remaining atomic.Int32
	remaining.Store(n)

	stopPoll := make(chan struct{})
	go func() {
		for {
			select {
			case <-stopPoll:
				return
			default:
			}
			now := time.Now()
			actMu.Lock()
			for i := range n {
				if !actAt[i].IsZero() {
					continue
				}
				id := fmt.Sprintf("b%02d", i)
				if _, err := os.Lstat(f.sd(id, "soldier-1").Ident()); err == nil {
					actAt[i] = now
					remaining.Add(-1)
				}
			}
			actMu.Unlock()
			if remaining.Load() == 0 {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()

	for i := range n {
		id := fmt.Sprintf("b%02d", i)
		noErr(t, os.Rename(filepath.Join(stage, id), f.path(id)))
		ackAt[i] = time.Now()
		store.WakeWatch(f.e.Home)
		time.Sleep(10 * time.Millisecond)
	}

	testwait.Until(t, 10*time.Second, 5*time.Millisecond, func() bool {
		return remaining.Load() == 0
	}, "all 50 headless seats did not start")
	close(stopPoll)

	var lats []time.Duration
	actMu.Lock()
	for i := range n {
		lats = append(lats, actAt[i].Sub(ackAt[i]))
	}
	actMu.Unlock()
	slices.Sort(lats)
	p50 := lats[len(lats)/2]
	p95 := lats[(len(lats)*95)/100]
	maxLat := lats[len(lats)-1]
	t.Logf("A=%d ack->act: p50=%s p95=%s max=%s", n, p50, p95, maxLat)
	if p50 >= 250*time.Millisecond {
		t.Fatalf("ack->act p50=%s (p95=%s max=%s), want <250ms", p50, p95, maxLat)
	}

	cancel()
	noErr(t, <-done)
	// Each run outlives the watcher; once all are reaped, none wakes the watcher that ended.
	noErr(t, os.Remove(f.e.Home.WatchWake()))
	testwait.Until(t, 10*time.Second, 10*time.Millisecond, func() bool {
		for i := range n {
			id, err := f.sd(fmt.Sprintf("b%02d", i), "soldier-1").ReadIdent()
			noErr(t, err)
			if _, err := proc.Probe(id.PID); !errors.Is(err, proc.ErrNoProcess) {
				return false
			}
		}
		return true
	}, "the headless runs did not end")
	time.Sleep(50 * time.Millisecond)
	if _, err := os.Lstat(f.e.Home.WatchWake()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("watch.wake after the watcher ended: %v, want none", err)
	}
}
