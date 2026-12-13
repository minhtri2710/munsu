package watch

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/testwait"
)

// TestHeadlessReader: a headless reader runs once, with no pane, when its round opens; its
// reply's verdict is its hand-in and its usage lands in seat.yaml, and a reply that opens with
// no verdict ends it as an exit the lead is told of. An ACP harness's run is the same turn,
// spoken over the protocol with munsu its client.
func TestHeadlessReader(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, reply, verdict, exit string
		acp                        bool
	}{
		{"a reply that opens with a verdict", "**PASS**: sound", "PASS ", "", false},
		{"a reply that opens with no verdict", "looks fine", "", "ended with no verdict: its reply opens with no verdict", false},
		{"an ACP reply that opens with a verdict", "**PASS**: sound", "PASS ", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			bin := filepath.Join(filepath.Dir(f.primary), "bin")
			result := `{"type":"result","subtype":"success","is_error":false,"result":"` + tc.reply + `","total_cost_usd":0.5,"usage":{"input_tokens":7,"output_tokens":3}}`
			if err := os.MkdirAll(bin, 0o700); err != nil {
				t.Fatal(err)
			}
			// fakeagent prints a stream-json run and records its argv; fakeacp records its argv
			// and the client's messages, and answers them as an ACP agent whose turn ends.
			files := map[string]string{
				filepath.Join(bin, "fakeagent"): "#!/bin/sh\nprintf '%s\\n' \"$*\" > \"$(dirname \"$0\")/argv\"\ncat \"$(dirname \"$0\")/out\"\n",
				filepath.Join(bin, "out"):       "{\"type\":\"system\"}\n" + result + "\n",
				f.e.Home.Layouts("head.yaml"):   "name: head\nroles:\n  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}\n  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md, headless: true}\n",
			}
			if tc.acp {
				acp := strings.NewReplacer("name: fake", "name: fakeacp", "[fakeagent]", "[fakeacp]", "[--print, --session, \"{session}\"], format: claude-stream-json", "[acp], format: acp").Replace(fakeHarness)
				a := &harness.Adapter{}
				if err := store.DecodeYAML([]byte(acp), a); err != nil {
					t.Fatal(err)
				}
				v, err := os.ReadFile(f.e.Home.Verified())
				if err != nil {
					t.Fatal(err)
				}
				files[f.e.Home.Harnesses("fakeacp.yaml")] = acp
				files[f.e.Home.Verified()] = string(v) + "- {harness: fakeacp, version: \"1.0\", provider: git-worktree, args: " + a.ArgsKey("", "", nil) + "}\n"
				files[f.e.Home.Layouts("head.yaml")] = strings.Replace(files[f.e.Home.Layouts("head.yaml")], "reviewer: {harness: fake,", "reviewer: {harness: fakeacp,", 1)
				files[filepath.Join(bin, "fakeacp")] = "#!/bin/sh\nd=$(dirname \"$0\")\nprintf '%s\\n' \"$*\" > \"$d/argv\"\n" +
					"read -r l; echo \"$l\" > \"$d/sent\"; echo '{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":1}}'\n" +
					"read -r l; echo '{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"sessionId\":\"s1\"}}'\n" +
					"read -r l; echo \"$l\" >> \"$d/sent\"\n" +
					"echo '{\"jsonrpc\":\"2.0\",\"method\":\"session/update\",\"params\":{\"sessionId\":\"s1\",\"update\":{\"sessionUpdate\":\"agent_message_chunk\",\"content\":{\"type\":\"text\",\"text\":\"" + tc.reply + "\"}}}}'\n" +
					"echo '{\"jsonrpc\":\"2.0\",\"method\":\"session/update\",\"params\":{\"sessionId\":\"s1\",\"update\":{\"sessionUpdate\":\"usage_update\",\"cost\":{\"amount\":0.5,\"currency\":\"USD\"}}}}'\n" +
					"echo '{\"jsonrpc\":\"2.0\",\"id\":3,\"result\":{\"stopReason\":\"end_turn\",\"usage\":{\"inputTokens\":7,\"outputTokens\":3}}}'\n" +
					"echo 'agent log' >&2\nwhile read -r l; do :; done\n"
			}
			for p, body := range files {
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
			prompt := argv
			if tc.acp {
				prompt = f.read(filepath.Join(bin, "sent"))
			}
			if !strings.HasPrefix(argv, map[bool]string{false: "--print --session ", true: "acp --isolate\n"}[tc.acp]) || !strings.Contains(prompt, "You run headless") || len(f.host.spawned) != 1 {
				t.Fatalf("argv %q, prompt %q, panes %v", argv, prompt, f.host.spawned)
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
