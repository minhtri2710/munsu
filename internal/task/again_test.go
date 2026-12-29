package task

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"go.yaml.in/yaml/v3"
)

// TestToldAgain restarts a seat whose last run read m1, then m2. Times are seconds after that
// run's start: m1 is read at 10 and m2 at 30.
func TestToldAgain(t *testing.T) {
	t.Parallel()
	const m1, m2 = "0b0c3f5e-1d2a-4c3b-8e4f-5a6b7c8d9e01", "0b0c3f5e-1d2a-4c3b-8e4f-5a6b7c8d9e02"
	for _, tc := range []struct {
		name     string
		line     string // the state of rw/busy, written at at
		at, end  int    // end is when rw/busy.end was touched, 0 for never
		stopped  int    // when munsu's Stop ended the turn, 0 for never
		headless string // the output of a headless run
		adapter  string // more of the fake adapter
		dies     bool   // the harness reports its turn done as the restart kills it
		want     []string
		warn     string
	}{
		{name: "died in its second turn", line: "busy", at: 20, end: 15, want: []string{m2}},
		{name: "a dialog wrote the line after the read", line: "input", at: 35, end: 15, want: []string{m2}},
		{name: "died in its first turn", line: "busy", at: 5, want: []string{m1, m2}},
		{name: "its turn ended", line: "done", at: 40, end: 40},
		{name: "an error ended its turn", line: "failed", at: 40, end: 40},
		{name: "a new turn has read nothing", line: "busy", at: 50, end: 40},
		{name: "munsu stopped the turn", line: "busy", at: 20, end: 15, stopped: 40},
		{name: "the kill makes it say done", line: "busy", at: 20, end: 15, dies: true, want: []string{m2}},
		{name: "ends alone, in the first turn", adapter: "args: [state=done]\n", want: []string{m1, m2}},
		{name: "ends alone, one before m2", line: "done", at: 20, adapter: "args: [state=done]\n", want: []string{m2}},
		{name: "no turn end reported", warn: "reports no turn end, so munsu cannot tell whether seat t1/soldier-1 was done with the 2 messages"},
		{name: "a headless run cut", headless: "{", want: []string{m1, m2}},
		{name: "a headless run with its result", headless: `{"type":"result","subtype":"success","is_error":false,"result":"ok"}` + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tk := f.mustStart("t1")
			if tc.headless != "" {
				tc.adapter = "headless: {args: [-p], format: claude-stream-json}\n"
				r := tk.Layout.Roles["soldier"]
				r.Headless = true
				tk.Layout.Roles["soldier"] = r
				ly, err := yaml.Marshal(tk.Layout)
				noErr(t, errors.Join(err, os.WriteFile(tk.dir.LayoutYAML(), ly, 0o600)))
			}
			noErr(t, os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(fakeHarness+tc.adapter), 0o600))
			withSessionDir("fake", "s.jsonl")(f, tk)
			sd := tk.SeatDir("soldier-1")
			e := f.e
			e.Task, e.Seat = "t1", "soldier-1"
			born := time.Now().Add(-time.Hour)
			put := func(p, text string, at int) {
				t.Helper()
				when := born.Add(time.Duration(at) * time.Second)
				noErr(t, errors.Join(os.WriteFile(p, []byte(text), 0o600), os.Chtimes(p, when, when)))
			}
			read := func() (got []string) {
				t.Helper()
				ms, err := Inbox(e, "", "", false, false)
				noErr(t, err)
				for _, m := range ms {
					if !m.Again || !m.Compact().Again || strings.Count(m.Text, againLine) != 1 || !strings.HasSuffix(m.Text, "\ndo it") {
						t.Fatalf("not marked as maybe handled: %+v", m)
					}
					got = append(got, filepath.Base(m.Path))
				}
				return got
			}
			restart := func() {
				t.Helper()
				noErr(t, Restart(context.Background(), f.e, "t1", "soldier-1", false, "", ""))
			}
			for i, m := range []string{m1, m2} {
				put(filepath.Join(sd.Inbox(), m), "from: lead\nto: t1/soldier-1\n\ndo it", i)
			}
			if ms, err := Inbox(e, "", "", false, false); err != nil || len(ms) != 2 || ms[0].Again || strings.Contains(ms[0].Text, againLine) {
				t.Fatalf("first read %+v: %v", ms, err)
			}
			put(filepath.Join(sd.Ack(), m1), "", 10)
			put(filepath.Join(sd.Ack(), m2), "", 30)
			noErr(t, os.Chtimes(sd.Ident(), born, born))
			s, err := tk.seat("soldier-1")
			noErr(t, err)
			if tc.line != "" {
				put(sd.Busy(), fmt.Sprintf("gen=%d state=%s\n", s.Gen, tc.line), tc.at)
			}
			if tc.end > 0 {
				put(sd.TurnEnd(), "", tc.end)
			}
			if tc.stopped > 0 {
				data, at, err := sd.HookLine()
				noErr(t, errors.Join(err, sd.MarkInterrupted(data, at)))
				when := born.Add(time.Duration(tc.stopped) * time.Second)
				noErr(t, os.Chtimes(sd.Interrupted(), when, when))
			}
			if tc.headless != "" {
				put(sd.HeadlessOut(), tc.headless, 40)
				// Its pid is another process's now, so the run reads dead.
				id, err := sd.ReadIdent()
				id.Start = born
				noErr(t, errors.Join(err, store.WriteYAML(sd.Ident(), id), os.Chtimes(sd.Ident(), born, born)))
			}
			if tc.dies {
				f.host.killing = func(string) {
					put(sd.Busy(), fmt.Sprintf("gen=%d state=done\n", s.Gen), 60)
					put(sd.TurnEnd(), "", 60)
				}
			}
			restart()
			if warned := slices.ContainsFunc(f.warns, func(w string) bool { return tc.warn != "" && strings.Contains(w, tc.warn) }); warned != (tc.warn != "") || !warned && len(f.warns) > 0 {
				t.Fatalf("warned %q, want %q", f.warns, tc.warn)
			}
			if got := read(); !slices.Equal(got, tc.want) {
				t.Fatalf("told again %q, want %q", got, tc.want)
			}
			if got := read(); got != nil {
				t.Fatalf("read again in one run: %q", got)
			}
			if tc.want == nil || tc.headless != "" {
				return
			}
			// The turn that read it again ends, so the next restart tells nothing.
			f.host.killing = nil
			put(sd.Busy(), fmt.Sprintf("gen=%d state=done\n", s.Gen+1), 3700)
			restart()
			if got := read(); got != nil {
				t.Fatalf("told again %q once handled", got)
			}
		})
	}
}
