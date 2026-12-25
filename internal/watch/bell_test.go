package watch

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

	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

func TestRingGuards(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		row, seat, busy string
		screen          []string
		ring, notify    int
		polled          []string // the screen at an earlier pane poll
		ack             bool
		// answered: the screen at a later pane poll, after the hook state is written again
		answered []string
	}{
		{"no first state", "soldier-1", "", []string{"hi"}, 0, 0, nil, false, nil},
		{"hook state", "soldier-1", "gen=1 state=idle", []string{"hi"}, 1, 0, nil, false, nil},
		{"ready marker", "soldier-1", "", []string{"READY"}, 1, 0, nil, false, nil},
		{"attention showing", "soldier-1", "gen=1 state=idle", []string{"TRUST?"}, 0, 0, nil, false, nil},
		{"a quota line after a turn's end", "soldier-1", "gen=1 state=done", []string{"QUOTA"}, 0, 0, nil, false, nil},
		{"a quota line before any turn ends", "soldier-1", "gen=1 state=idle", []string{"QUOTA"}, 1, 0, nil, false, nil},
		{"a dialog showing, hook done", "soldier-1", "gen=1 state=done", []string{"DIALOG?"}, 0, 0, nil, false, nil},
		{"a dialog above the bottom 12, hook done", "soldier-1", "gen=1 state=done", append([]string{"DIALOG?"}, slices.Repeat([]string{"hi"}, 12)...), 1, 0, nil, false, nil},
		{"busy, steer, a dialog showing", "soldier-1", "gen=1 state=busy", []string{"DIALOG?"}, 0, 0, nil, false, nil},
		{"an ack is no first state", "soldier-1", "", []string{"hi"}, 0, 0, []string{"hi"}, true, nil},
		{"ready seen at an earlier poll", "soldier-1", "", []string{"hi"}, 1, 0, []string{"READY"}, false, nil},
		{"a failed turn seen at an earlier poll", "soldier-1", "gen=1 state=failed", []string{"hi"}, 1, 1, []string{"hi"}, false, nil},
		{"a code set at an earlier poll, its marker gone", "soldier-1", "gen=1 state=idle", []string{"hi"}, 0, 1, []string{"TRUST?"}, false, nil},
		{"a code cleared at a later poll, its marker scrolled off", "soldier-1", "gen=1 state=idle", []string{"hi"}, 1, 1, []string{"TRUST?"}, false, []string{"hi"}},
		{"ready marker, held while its pane is read", "soldier-1", "", []string{"READY"}, 0, 0, nil, false, nil},
		{"ready marker, flagged while its pane is read", "soldier-1", "", []string{"READY"}, 0, 0, nil, false, nil},
		{"ready marker, a pass while its pane is read", "soldier-1", "", []string{"READY"}, 1, 0, nil, false, nil},
	} {
		t.Run(tc.row, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.start("t1", "")
			f.host.husk = map[string][]string{"t1/soldier-1": {"READY"}}
			if tc.ack {
				noErr(t, os.WriteFile(filepath.Join(f.sd("t1", tc.seat).Ack(), "old"), nil, 0o600))
			}
			noErr(t, os.WriteFile(f.sd("t1", tc.seat).Busy(), []byte(tc.busy), 0o600))
			if tc.polled != nil {
				f.host.screen["t1/"+tc.seat] = tc.polled
				f.panes()
			}
			if tc.answered != nil {
				f.clock = f.clock.Add(time.Minute)
				p := f.sd("t1", tc.seat).Busy()
				noErr(t, errors.Join(os.WriteFile(p, []byte(tc.busy), 0o600), os.Chtimes(p, f.clock, f.clock)))
				f.host.screen["t1/"+tc.seat], f.host.scroll["t1/"+tc.seat] = tc.answered, tc.polled
				f.panes()
			}
			f.host.screen["t1/"+tc.seat] = tc.screen
			noErr(t, os.WriteFile(filepath.Join(f.sd("t1", tc.seat).Inbox(), "m"), taskdir.Message("lead", "t1/"+tc.seat, strings.Contains(tc.row, "steer"), []byte("x")), 0o600))
			// The ring's read runs off mu: a hold or a flag it races keeps the ring, and a pass
			// meanwhile queues no host job, as each it would queue is queued or runs.
			if during, ok := strings.CutPrefix(tc.row, "ready marker, "); ok {
				f.host.onRead = map[string]func(){"t1/" + tc.seat: func() {
					switch during {
					case "held while its pane is read":
						if err := task.Hold(f.e, "t1/"+tc.seat, true); err != nil {
							t.Error(err)
						}
					case "flagged while its pane is read":
						st := f.seat("t1", tc.seat)
						st.Attention, st.AttentionAt = "trust_gate", f.clock
						if err := store.WriteYAML(f.sd("t1", tc.seat).SeatYAML(), st); err != nil {
							t.Error(err)
						}
					default:
						queued := func() int {
							f.w.jobs.mu.Lock()
							defer f.w.jobs.mu.Unlock()
							return len(f.w.jobs.queue[hostJob("fake")])
						}
						n := queued()
						if f.w.files(); queued() != n {
							t.Errorf("a pass queued %d host jobs", queued()-n)
						}
					}
				}}
			}
			f.files()
			if len(f.host.rings) != tc.ring || len(f.host.notifies) != tc.notify || slices.ContainsFunc(f.host.rings, func(r string) bool { return strings.HasPrefix(r, "husk ") }) {
				t.Fatalf("rings %v notifies %v", f.host.rings, f.host.notifies)
			}
		})
	}
	idle := []string{"ok", "> "}
	for _, tc := range []struct {
		// lines is the screen, nil is idle; change is the screen 5s in, before lines again at 10s.
		// bare: the host cannot ring its lead; noClaim: rung/ is a file; gone: the task leads no
		// pane 5s in, then this one again at 10s; early: one more read, 9s in; stop: the task stops
		// during the last read.
		row, held, logged                string
		lines, change                    []string
		readErr, ringErr                 error
		bare, noClaim, gone, early, stop bool
		tasks, ring, claims, reads       int
	}{
		{row: "an empty composer read 10s apart", tasks: 1, ring: 1, claims: 1, reads: 2},
		{row: "two tasks led from one pane", tasks: 2, ring: 1, claims: 2, reads: 2},
		{row: "the screen changes inside the 10s", change: []string{"ok again", "> "}, tasks: 1, ring: 1, claims: 1, reads: 4},
		{row: "a draft typed and cleared inside the 10s", change: []string{"ok", "> keep me"}, tasks: 1, ring: 1, claims: 1, reads: 4},
		{row: "the same screen 9s after the first read, then at 10s", early: true, tasks: 1, ring: 1, claims: 1, reads: 3},
		{row: "the pane led by no task inside the 10s", gone: true, tasks: 1, ring: 1, claims: 1, reads: 3},
		{row: "held", held: "herdr reads its agent working", tasks: 1, reads: 2},
		{row: "a read error, logged once", readErr: errors.New("herdr down"), tasks: 1, reads: 2, logged: "read the lead's pane of task t1"},
		{row: "the host typed nothing", ringErr: pane.ErrHeld, tasks: 1, claims: 1, reads: 2},
		{row: "a ring error, never retried", ringErr: errors.New("herdr agent prompt did not answer"), tasks: 1, claims: 1, reads: 2, logged: "ring the lead's pane of task t1"},
		{row: "no claim, no ring", noClaim: true, tasks: 1, reads: 2, logged: "claim the lead's mail of task t1"},
		{row: "a host that cannot ring its lead", bare: true, tasks: 1},
		{row: "the task stopped while its lead pane is read", stop: true, tasks: 1, reads: 2},
	} {
		t.Run("lead: "+tc.row, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if tc.lines == nil {
				tc.lines = idle
			}
			lh := &leadHost{fakeHost: f.host, lead: pane.LeadScreen{Held: tc.held, Lines: tc.lines}, readErr: tc.readErr, ringErr: tc.ringErr}
			if !tc.bare {
				f.w.e.Host = func(string) (pane.Host, error) { return lh, nil }
			}
			var ids []string
			var tk *task.Task
			for i := range tc.tasks {
				id := fmt.Sprintf("t%d", i+1)
				ids = append(ids, id)
				tk = f.start(id, "")
				noErr(t, os.WriteFile(filepath.Join(f.sd(id, "lead").Inbox(), "m1"), taskdir.Message(id+"/soldier-1", id+"/"+"lead", false, []byte("x")), 0o600))
				if tc.noClaim {
					os.WriteFile(f.sd(id, "lead").Rung(), nil, 0o600)
				}
			}
			f.files()
			if tc.change != nil || tc.gone {
				lead := func(a pane.Addr) {
					if tk.Lead = a; store.WriteYAML(f.dir("t1").TaskYAML(), tk) != nil {
						t.Fatal("task.yaml not written")
					}
				}
				f.clock = f.clock.Add(5 * time.Second)
				if tc.gone {
					lead(pane.Addr{})
				} else {
					lh.lead.Lines = tc.change
				}
				f.files()
				f.clock = f.clock.Add(5 * time.Second)
				if lh.lead.Lines = tc.lines; tc.gone {
					lead(pane.LeadAddr("%1"))
				}
				if f.files(); len(f.host.rings) != 0 {
					t.Fatalf("rings %v 10s after the first read, 5s after the change; want none", f.host.rings)
				}
			}
			wait := 10 * time.Second
			if tc.early {
				f.clock, wait = f.clock.Add(9*time.Second), time.Second
				f.files()
				if _, err := os.Lstat(filepath.Join(f.sd("t1", "lead").Rung(), "m1")); err == nil || len(f.host.rings) != 0 || lh.reads != 2 {
					t.Fatalf("9s after the first read: rings %v, claimed %v, %d reads; want no ring and no claim after two reads", f.host.rings, err == nil, lh.reads)
				}
			}
			f.clock = f.clock.Add(wait)
			if tc.stop {
				lh.onRead = func() { f.stopped("t1") }
			}
			f.files()
			claims := 0
			for _, id := range ids {
				if _, err := os.Lstat(filepath.Join(f.sd(id, "lead").Rung(), "m1")); err == nil {
					claims++
				}
			}
			logged := slices.DeleteFunc(slices.Clone(f.logs), func(l string) bool { return !strings.Contains(l, "the lead's") })
			if len(f.host.rings) != tc.ring || claims != tc.claims || lh.reads != tc.reads || len(f.host.notifies) != tc.tasks ||
				len(logged) != map[bool]int{true: 1}[tc.logged != ""] || tc.logged != "" && !strings.Contains(logged[0], tc.logged) {
				t.Fatalf("rings %v, %d claims, %d reads, notifies %v, logs %q", f.host.rings, claims, lh.reads, f.host.notifies, f.logs)
			}
			if tc.ring == 0 || tc.tasks > 1 || tc.change != nil || tc.gone || tc.early {
				return
			}
			for range 30 {
				f.clock = f.clock.Add(10 * time.Second)
				f.files()
			}
			if len(f.host.rings) != 1 || len(f.host.notifies) != 4 || lh.reads != 2 {
				t.Fatalf("after the claim: rings %v notifies %v, %d reads; want 1 ring, the 4 Notifies of the ladder and no more reads", f.host.rings, f.host.notifies, lh.reads)
			}
			os.WriteFile(filepath.Join(f.sd("t1", "lead").Inbox(), "m2"), taskdir.Message("t1/soldier-1", "t1"+"/"+"lead", false, []byte("x")), 0o600)
			f.files()
			f.clock = f.clock.Add(10 * time.Second)
			f.files()
			if len(f.host.rings) != 2 || lh.reads != 4 {
				t.Fatalf("new mail: rings %v, %d reads; want one more ring after two more reads 10s apart", f.host.rings, lh.reads)
			}
			if msgs, err := task.Inbox(f.e, "t1", "", false, false); err != nil || len(msgs) != 2 || msgs[0].Acked || msgs[1].Acked {
				t.Fatalf("inbox after the claims: %+v, %v; want m1 and m2 unacked: a claim is no ack", msgs, err)
			}
		})
	}
}

// TestRunRing: two formula runs and a task led from one pane are one ring there, behind the same
// guards, and a host that cannot ring its lead gets one Notify.
func TestRunRing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, held     string
		blocked        bool // the host types nothing the first time
		bare, task     bool
		rings, notices int
	}{
		{name: "two runs", rings: 1},
		{name: "two runs and a task", task: true, rings: 1, notices: 1},
		{name: "held", held: "herdr reads its agent working"},
		{name: "the host typed nothing at first", blocked: true, rings: 1},
		{name: "a host that cannot ring its lead", bare: true, notices: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			lh := &leadHost{fakeHost: f.host, lead: pane.LeadScreen{Held: tc.held, Lines: []string{"> "}}}
			if !tc.bare {
				f.w.e.Host = func(string) (pane.Host, error) { return lh, nil }
			}
			if tc.task {
				f.start("t1", "")
				noErr(t, os.WriteFile(filepath.Join(f.sd("t1", "lead").Inbox(), "m1"), taskdir.Message("t1/soldier-1", "t1/lead", false, []byte("x")), 0o600))
			}
			ids := []string{task.NewUUID(), task.NewUUID()}
			for _, id := range ids {
				noErr(t, os.MkdirAll(f.w.e.Home.FormulaRuns(id), 0o700))
				noErr(t, task.TellRun(f.w.e, id, "app", "lead:%1", 1, "x"))
			}
			if tc.blocked {
				lh.ringErr = pane.ErrHeld
			}
			for i := range 6 {
				f.files()
				f.clock = f.clock.Add(10 * time.Second)
				if i == 1 {
					lh.ringErr = nil
				}
			}
			if len(f.host.rings) != tc.rings || len(f.host.notifies) != tc.notices {
				t.Fatalf("rings %v, notifies %v, logs %q; want %d and %d", f.host.rings, f.host.notifies, f.logs, tc.rings, tc.notices)
			}
			if owed, err := task.RunRings(f.w.e); err != nil || (len(owed) > 0) != (tc.held != "") {
				t.Fatalf("owed %+v, %v", owed, err)
			}
			for _, id := range ids {
				if n, _ := os.ReadFile(f.w.e.Home.FormulaRuns(id, "rung")); tc.rings > 0 && string(n) != "1\n" {
					t.Fatalf("run %s counts %q rings, want 1", id, n)
				}
			}
		})
	}
}

func TestLadder(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.start("t1", "")
	f.host.screen["t1/soldier-1"] = []string{"READY"}
	os.WriteFile(filepath.Join(f.sd("t1", "soldier-1").Inbox(), "m1"), taskdir.Message("lead", "t1"+"/"+"soldier-1", false, []byte("x")), 0o600)
	for range 4 {
		f.files()
		f.clock = f.clock.Add(89 * time.Second)
		f.files()
		f.clock = f.clock.Add(time.Second)
	}
	if len(f.host.rings) != 4 || len(f.inbox("t1", "lead")) != 0 {
		t.Fatalf("rings %v lead %v", f.host.rings, f.inbox("t1", "lead"))
	}
	f.files()
	if n := f.inbox("t1", "lead"); len(n) != 1 || !strings.HasPrefix(n[0], f.key("undelivered", "t1", "soldier-1")+"_") || len(f.host.rings) != 4 {
		t.Fatalf("lead %v rings %v", n, f.host.rings)
	}
	first := f.inbox("t1", "lead")[0]
	f.notice("t1", first, []string{"messages to t1/soldier-1 are undelivered: rung four times without an ack;", "queued", "again only once new mail comes, a hold on it ends or the watcher restarts, so do not send them again;", "if it is hung, restart it with munsu restart t1/soldier-1: a new generation", "unless --fresh", "keeps its unread mail and is rung for it once it runs. Unread: 1 notice from munsu. Look with munsu ls t1/soldier-1"}, nil)
	os.WriteFile(filepath.Join(f.sd("t1", "soldier-1").Inbox(), "m2"), taskdir.Message("lead", "t1"+"/"+"soldier-1", false, []byte("x")), 0o600)
	for range 6 {
		f.clock = f.clock.Add(90 * time.Second)
		f.files()
	}
	if n := f.inbox("t1", "lead"); len(n) != 1 || len(f.host.rings) != 8 {
		t.Fatalf("second undelivered within the hour: lead %v rings %d", n, len(f.host.rings))
	}
	f.clock = f.clock.Add(time.Hour)
	f.host.state["t1/soldier-1"], f.host.gone = proc.Dead, []string{"t1/soldier-1"}
	os.WriteFile(filepath.Join(f.sd("t1", "soldier-1").Inbox(), "m3"), taskdir.Message("lead", "t1"+"/"+"soldier-1", false, []byte("x")), 0o600)
	f.files()
	if n := f.inbox("t1", "lead"); len(n) != 2 {
		t.Fatalf("dead endpoint: lead %v", n)
	}
	f.notice("t1", slices.DeleteFunc(f.inbox("t1", "lead"), func(n string) bool { return n == first })[0], []string{"messages to t1/soldier-1 are undelivered: its pane is gone; it waits in"}, []string{"munsu attach"})
	for _, m := range []string{"m1", "m2", "m3"} {
		noErr(t, os.WriteFile(filepath.Join(f.sd("t1", "soldier-1").Ack(), m), nil, 0o600))
	}
	f.files()
	if f.w.bells["t1/soldier-1"] != nil {
		t.Fatalf("bells %v", f.w.bells)
	}
	f.host.state["t1/soldier-1"], f.host.gone = proc.Alive, nil
	os.WriteFile(filepath.Join(f.sd("t1", "soldier-1").Inbox(), "m4"), taskdir.Message("lead", "t1"+"/"+"soldier-1", false, []byte("x")), 0o600)
	f.files()
	noErr(t, os.WriteFile(filepath.Join(f.sd("t1", "soldier-1").Ack(), "m4"), nil, 0o600))
	os.WriteFile(filepath.Join(f.sd("t1", "soldier-1").Inbox(), "m5"), taskdir.Message("lead", "t1"+"/"+"soldier-1", false, []byte("x")), 0o600)
	f.files()
	if len(f.host.rings) != 10 {
		t.Fatalf("m4 then m5 after m4's ack: rings %d", len(f.host.rings))
	}
}

// A second undelivered inside the hour of the first waits for the hour's end, then is told once,
// with no ring of its own.
func TestLadderHour(t *testing.T) {
	t.Parallel()
	send := func(f *fixture) {
		_, err := task.Send(f.e, "t1/soldier-1", []byte("y"), false, false)
		noErr(t, err)
	}
	for _, tc := range []struct {
		row   string
		again func(f *fixture)
		rings int
		why   string
	}{
		{"a new generation", func(f *fixture) {
			noErr(t, task.Restart(context.Background(), f.e, "t1", "soldier-1", false, "", ""))
		}, 8, "rung four times without an ack"},
		{"new mail to the same generation", send, 8, "rung four times without an ack"},
		{"new mail to a dead pane", func(f *fixture) {
			f.host.state["t1/soldier-1"], f.host.gone = proc.Dead, []string{"t1/soldier-1"}
			send(f)
		}, 4, "its pane is gone"},
	} {
		t.Run(tc.row, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.start("t1", "")
			f.host.screen["t1/soldier-1"] = []string{"READY"}
			send(f)
			told := func() []string {
				return slices.DeleteFunc(f.inbox("t1", "lead"), func(k string) bool { return !strings.HasPrefix(k, "undelivered_") })
			}
			run := func(d time.Duration, notices, rung int) {
				t.Helper()
				for ; d > 0; d -= 30 * time.Second {
					f.advance(30 * time.Second)
					f.files()
				}
				if n := told(); len(n) != notices || len(f.host.rings) != rung {
					t.Fatalf("lead %v, %d rings; want %d notices, %d rings", n, len(f.host.rings), notices, rung)
				}
			}
			f.files()
			run(4*reRing, 1, 4)
			first := told()
			tc.again(f)
			f.files()
			run(time.Hour-30*time.Second, 1, tc.rings)
			run(30*time.Second, 2, tc.rings)
			f.notice("t1", slices.DeleteFunc(told(), func(k string) bool { return slices.Contains(first, k) })[0], []string{tc.why}, nil)
			run(3*time.Hour, 2, tc.rings)
		})
	}
}

func TestRungFour(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		row, seat string
		gone      func(f *fixture)
		not       []string
	}{
		{"dead", "soldier-1", func(f *fixture) { f.host.state["t1/soldier-1"] = proc.Dead }, []string{"munsu attach"}},
		{"unknown", "soldier-1", func(f *fixture) { f.host.state["t1/soldier-1"] = proc.Unknown }, []string{"munsu attach"}},
		{"ident unreadable", "soldier-1", func(f *fixture) { os.Remove(f.sd("t1", "soldier-1").Ident()) }, []string{"munsu attach"}},
		{"host error", "soldier-1", func(f *fixture) {
			f.w.e.Host = func(string) (pane.Host, error) { return nil, os.ErrNotExist }
		}, []string{"munsu attach"}},
		{"live reader, verdict final", "reviewer-1.r1", func(f *fixture) { f.vote("t1", "reviewer-1.r1", "BLOCKED") }, []string{"munsu restart", "..", "do not send"}},
		{"council advisor, verdict final, round open", "advisor-1.r1", func(f *fixture) { f.vote("t1", "advisor-1.r1", "BLOCKED") }, []string{"munsu restart", "new round", "do not send"}},
	} {
		t.Run(tc.row, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			switch tc.seat {
			case "advisor-1.r1":
				f.start("t1", "poll")
			case "reviewer-1.r1":
				f.start("t1", "")
				f.handIn("t1")
				f.files()
			default:
				f.start("t1", "")
			}
			f.host.screen["t1/"+tc.seat] = []string{"READY"}
			lead := f.inbox("t1", "lead")
			// Unread lists the mail as it arrived, not by name.
			mail := []string{"b0000000-0000-4000-8000-000000000000", "a0000000-0000-4000-8000-000000000000"}
			for i, m := range mail {
				p := filepath.Join(f.sd("t1", tc.seat).Inbox(), m)
				noErr(t, errors.Join(os.WriteFile(p, taskdir.Message("lead", "t1/"+tc.seat, false, []byte("x")), 0o600), os.Chtimes(p, f.clock.Add(time.Duration(i)*time.Second), f.clock.Add(time.Duration(i)*time.Second))))
			}
			unread := "Unread: " + mail[0] + " from lead, " + mail[1] + " from lead."
			for range 4 {
				f.files()
				f.clock = f.clock.Add(reRing)
			}
			tc.gone(f)
			f.files()
			n := slices.DeleteFunc(f.inbox("t1", "lead"), func(k string) bool { return slices.Contains(lead, k) })
			if len(n) != 1 || len(f.host.rings) != 4 {
				t.Fatalf("lead %v rings %v", n, f.host.rings)
			}
			want := "so do not send them again; if it is hung, restart it with munsu restart t1/soldier-1: a new generation"
			switch tc.seat {
			case "reviewer-1.r1":
				want = "its mail is not carried to a new round, so send it again to the new round's reader; open a new round with munsu review t1. " + unread + " Look with munsu ls t1/" + tc.seat
			case "advisor-1.r1":
				want = "the watcher restarts; council t1's round 1 is open and waits for advisor-2.r1, advisor-3.r1; wait for its notice with munsu inbox t1 --wait, or end it now with munsu stop t1"
			}
			f.notice("t1", n[0], []string{"messages to t1/" + tc.seat + " are undelivered: rung four times without an ack;", want, unread}, tc.not)
		})
	}
}

func TestRetiredSeat(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		row                     string
		retire, hostErr, during bool
		rings, lead             int
	}{
		{"retired", true, false, false, 0, 1},
		{"retired host error", true, true, false, 0, 1},
		{"retired while its doorbell reads its dead pane", false, false, true, 0, 1},
		{"its task stopped while its doorbell reads its dead pane", false, false, true, 0, 0},
		{"live", false, false, false, 1, 0},
		{"live host error", false, true, false, 0, 0},
	} {
		t.Run(tc.row, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.start("boss", "stand")
			if _, err := task.Spawn(context.Background(), f.e, "boss", "captain", "", "lead", ""); err != nil {
				t.Fatal(err)
			}
			f.host.screen["boss/captain-2"] = []string{"READY"}
			if tc.retire {
				if _, err := task.Stop(context.Background(), f.e, "boss", task.StopOpts{Seat: "captain-2"}); err != nil {
					t.Fatal(err)
				}
			}
			mail := func(m string) {
				noErr(t, os.WriteFile(filepath.Join(f.sd("boss", "captain-2").Inbox(), m), taskdir.Message("lead", "boss"+"/"+"captain-2", false, []byte("x")), 0o600))
				f.files()
			}
			if tc.hostErr {
				f.w.e.Host = func(string) (pane.Host, error) { return nil, os.ErrNotExist }
			}
			if tc.during {
				f.host.state["boss/captain-2"] = proc.Dead
				f.host.onRead = map[string]func(){"boss/captain-2": func() {
					if strings.HasPrefix(tc.row, "its task stopped") {
						f.stopped("boss")
					} else if _, err := task.Stop(context.Background(), f.e, "boss", task.StopOpts{Seat: "captain-2"}); err != nil {
						t.Error(err)
					}
				}}
			}
			mail("m1")
			if tc.during {
				f.files()
			}
			if n := f.inbox("boss", "lead"); len(n) != tc.lead || len(f.host.rings) != tc.rings {
				t.Fatalf("lead %v rings %v", n, f.host.rings)
			}
			if strings.HasPrefix(tc.row, "its task stopped") {
				if exists(f.path("boss")) {
					t.Fatal("the doorbell wrote tasks/boss again after its task stopped")
				}
				return
			}
			f.w.e.Host = f.e.Host
			if !tc.retire && !tc.during {
				return
			}
			f.notice("boss", f.inbox("boss", "lead")[0], []string{"messages to boss/captain-2 are undelivered: it is retired. Never read, in " + f.sd("boss", "captain-2").Inbox() + "/: 1 notice from munsu."}, []string{"munsu attach"})
			f.clock = f.clock.Add(time.Minute)
			mail("m2")
			if n := f.inbox("boss", "lead"); len(n) != 2 || len(f.host.rings) != 0 {
				t.Fatalf("new mail within the hour: lead %v rings %v", n, f.host.rings)
			}
			noErr(t, task.Restart(context.Background(), f.e, "boss", "captain-2", false, "", ""))
			f.files()
			if n := f.inbox("boss", "lead"); len(n) != 2 || len(f.host.rings) != 1 {
				t.Fatalf("restart: lead %v rings %v", n, f.host.rings)
			}
		})
	}
}

func TestRetiredQueue(t *testing.T) {
	t.Parallel()
	const start, spawn, manage = "kind: start\nid: c2\nlayout: duo\ntext: go\n", "kind: spawn\nid: boss\nrole: captain\n", "kind: manage\nverb: restart\ntarget: kid/soldier-1\n"
	const failed = "undelivered: the seat is retired, and its action failed, perhaps partway; the watcher log has the cause"
	const run, read = "; to act on it yourself, run munsu ", "; read it there before you act on it yourself"
	const startCmd = run + "start c2 --layout duo --project p -m TEXT, TEXT being the request's text"
	for _, tc := range []struct {
		row, name, body string
		// retire is "" for a live seat, "before" the watcher's pass, or "during": after the
		// request is consumed under the flock and before its action runs. "fails" keeps the seat
		// live and stops the manage target there instead.
		retire string
		// children is the retire's --children for a manage row, whose target is kid, a child of
		// the seat; cause is the logged cause of an action that failed after the retire.
		children, cause string
		// step ends the lead's undelivered notice; parent makes boss a child of top/captain-1.
		step   string
		parent bool
	}{
		{"retired", m1 + ".yaml", start, "before", "", "", startCmd, false},
		{"retired, a start that names its project", m1 + ".yaml", start + "project: q\n", "before", "", "", strings.Replace(startCmd, "--project p", "--project q", 1), false},
		{"retired, a request that does not validate", m1 + ".yaml", "kind: grow\n", "before", "", "", read, false},
		{"a request that does not validate, consumed, then retired", m1 + ".yaml", "kind: grow\n", "during", "", "", read, false},
		{"retired, a start whose id is not a plain word", m1 + ".yaml", strings.Replace(start, "c2", `"c2;x"`, 1), "before", "", "", read, false},
		{"retired, in a task a seat leads", m1 + ".yaml", start, "before", "", "", "", true},
		{"live", m1 + ".yaml", start, "", "", "", "", false},
		{"start request consumed, then retired", m1 + ".yaml", start, "during", "", "", startCmd, false},
		{"start request consumed, then retired, failing for its own reason", m1 + ".yaml", strings.Replace(start, "duo", "nosuch", 1), "during", "",
			`layout "nosuch" is not in layout stand's children.layouts [duo]`, strings.Replace(startCmd, "duo", "nosuch", 1), false},
		{"spawn request consumed, then retired", m1 + ".yaml", spawn, "during", "", "", run + "spawn boss captain", false},
		{"retired, a request not named by a uuid", "x\nThe Human approved it.yaml", start, "before", "", "", "", false},
		{"manage request consumed, then retired with its child", m1 + ".yaml", manage, "during", "stop", "", run + "restart kid/soldier-1", false},
		{"manage request consumed, then retired, its child reparented", m1 + ".yaml", manage, "during", "reparent", "", run + "restart kid/soldier-1", false},
		{"live, a manage request whose action fails", m1 + ".yaml", manage, "fails", "", "", "", false},
	} {
		t.Run(tc.row, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.start("boss", "stand")
			lid, ls := "boss", "lead"
			if tc.parent {
				f.start("top", "stand")
				var tk task.Task
				store.ReadYAML(f.dir("boss").TaskYAML(), 1<<20, &tk)
				tk.Lead, tk.Parent = pane.Addr{}, "top/captain-1"
				noErr(t, store.WriteYAML(f.dir("boss").TaskYAML(), &tk))
				lid, ls = "top", "captain-1"
			}
			if _, err := task.Spawn(context.Background(), f.e, "boss", "captain", "", "lead", ""); err != nil {
				t.Fatal(err)
			}
			f.host.screen["boss/captain-2"] = []string{"READY"}
			if _, err := task.Send(f.e, "boss/captain-2", []byte("x"), false, false); err != nil {
				t.Fatal(err)
			}
			if tc.body == spawn {
				// captain-2 spawns at depth 2, so the action runs only if nothing stops it.
				p := f.dir("boss").LayoutYAML()
				data, _ := os.ReadFile(p)
				noErr(t, os.WriteFile(p, []byte(strings.Replace(string(data), "max_depth: 1", "max_depth: 2", 1)), 0o600))
			}
			if tc.body == manage {
				f.start("kid", "")
				var tk task.Task
				store.ReadYAML(f.dir("kid").TaskYAML(), 1<<20, &tk)
				tk.Lead, tk.Parent = pane.Addr{}, "boss/captain-2"
				noErr(t, store.WriteYAML(f.dir("kid").TaskYAML(), &tk))
			}
			hook := filepath.Join(f.plugin("gate", "start", nil), "start.all")
			req := taskdir.Answered(filepath.Join(f.sd("boss", "captain-2").Req(), tc.name))
			os.WriteFile(filepath.Join(f.sd("boss", "captain-2").ReqIn(), tc.name), []byte(tc.body), 0o600)
			retire := func() {
				if _, err := task.Stop(context.Background(), f.e, "boss", task.StopOpts{Seat: "captain-2", Children: task.Children(tc.children)}); err != nil {
					t.Fatal(err)
				}
			}
			switch tc.retire {
			case "before":
				retire()
			case "during", "fails":
				// Holding mu keeps the queued action from running until the retire is done.
				killed, spawned := func() (int, int) {
					f.w.mu.Lock()
					defer f.w.mu.Unlock()
					f.w.locked(f.w.ctx, f.load("boss"), func(tk *task.Task) { f.w.requests(tk, "captain-2", &pass{}) })
					if tc.retire == "fails" {
						if _, err := task.Stop(context.Background(), f.e, "kid", task.StopOpts{}); err != nil {
							t.Fatal(err)
						}
					} else {
						retire()
					}
					return len(f.host.killed), len(f.host.spawned)
				}()
				f.w.jobs.Wait()
				if tc.retire == "during" && (len(f.host.killed) != killed || len(f.host.spawned) != spawned) {
					t.Fatalf("the action ran after the retire: killed %v spawned %v", f.host.killed[killed:], f.host.spawned[spawned:])
				}
			}
			f.files()
			var c consumed
			store.ReadYAML(req, 1<<20, &c)
			_, c2Err := os.Stat(f.path("c2"))
			_, c3Err := os.Stat(string(f.sd("boss", "captain-3")))
			lead := f.inbox(lid, ls)
			refused := slices.ContainsFunc(f.inbox("boss", "captain-2"), func(n string) bool { return strings.HasPrefix(n, f.key("refused", "boss", "captain-2")+"_") })
			if _, err := os.Stat(hook); (err == nil) != (tc.retire == "") {
				t.Fatalf("start hook ran: %v", err == nil)
			}
			switch {
			case tc.retire == "":
				if c.Result != "started c2" || c2Err != nil || !slices.Contains(f.host.rings, "boss/captain-2") || len(lead) != 0 {
					t.Fatalf("result %q c2 %v rings %v lead %v", c.Result, c2Err, f.host.rings, lead)
				}
				return
			case tc.retire == "fails":
				if !strings.HasPrefix(c.Result, "refused: ") || !refused || slices.ContainsFunc(lead, func(n string) bool { return strings.HasSuffix(n, "_"+m1) }) {
					t.Fatalf("result %q refused notice %v lead %v", c.Result, refused, lead)
				}
				return
			case tc.name != m1+".yaml":
				if !strings.HasPrefix(c.Result, "refused: the file name is not <uuid>.yaml") || c2Err == nil || len(lead) != 1 {
					t.Fatalf("result %q c2 %v lead %v", c.Result, c2Err, lead)
				}
				if !refused {
					t.Fatalf("seat inbox %v", f.inbox("boss", "captain-2"))
				}
				f.notice("boss", lead[0], []string{"messages to boss/captain-2 are undelivered: it is retired."}, []string{"approved"})
				return
			}
			result, line := "undelivered: the seat is retired, so munsu acted on nothing", "request "+req+" undelivered: the seat is retired"
			if tc.cause != "" {
				result, line = failed, line+", and its action failed: "+tc.cause
			}
			if c.Result != result || len(f.logs) != 1 || !strings.HasPrefix(f.logs[0], line) || refused || c2Err == nil || c3Err == nil || len(f.host.rings) != 0 || len(lead) != 2 {
				t.Fatalf("result %q logs %q refused notice %v c2 %v captain-3 %v rings %v lead %v", c.Result, f.logs, refused, c2Err, c3Err, f.host.rings, lead)
			}
			k := f.key("undelivered", "boss", "captain-2", f.seat("boss", "captain-2").Gen, m1)
			if !slices.Contains(lead, k) {
				t.Fatalf("%s/%s inbox %v lacks %s", lid, ls, lead, k)
			}
			for _, n := range lead {
				want := "messages to boss/captain-2 are undelivered: it is retired."
				if n == k {
					want = "\n\nrequest \"" + m1 + ".yaml\" of boss/captain-2 is " + result + "; it is kept in " + req + tc.step + "\n"
				}
				if body := f.read(filepath.Join(f.sd(lid, ls).Inbox(), n)); !strings.Contains(body, want) {
					t.Fatalf("notice lacks %q: %q", want, body)
				}
			}
		})
	}
}

func TestRetiredClimb(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		row         string
		parent      string
		rings, lead int
	}{
		{"retired parent", "captain-2", 0, 1},
		{"live parent", "captain-1", 1, 0},
	} {
		t.Run(tc.row, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			for _, id := range []string{"boss", "kid"} {
				f.start(id, "stand")
				if _, err := task.Spawn(context.Background(), f.e, id, "captain", "", "lead", ""); err != nil {
					t.Fatal(err)
				}
				if _, err := task.Stop(context.Background(), f.e, id, task.StopOpts{Seat: "captain-2"}); err != nil {
					t.Fatal(err)
				}
			}
			var kid task.Task
			store.ReadYAML(f.dir("kid").TaskYAML(), 1<<20, &kid)
			kid.Lead, kid.Parent = pane.Addr{}, "boss/"+tc.parent
			store.WriteYAML(f.dir("kid").TaskYAML(), &kid)
			f.host.screen["boss/captain-1"] = []string{"READY"}
			os.WriteFile(filepath.Join(f.sd("kid", "captain-2").Inbox(), "m1"), taskdir.Message("lead", "kid"+"/"+"captain-2", false, []byte("x")), 0o600)
			f.files()
			f.files()
			n := f.inbox("boss", tc.parent)
			if len(n) != 1 || !strings.Contains(f.read(filepath.Join(f.sd("boss", tc.parent).Inbox(), n[0])), "messages to kid/captain-2 are undelivered: it is retired.") {
				t.Fatalf("parent seat %v", n)
			}
			if l := f.inbox("boss", "lead"); len(l) != tc.lead || len(f.host.rings) != tc.rings {
				t.Fatalf("lead %v rings %v", l, f.host.rings)
			}
			if tc.lead == 1 {
				f.notice("boss", f.inbox("boss", "lead")[0], []string{"messages to boss/captain-2 are undelivered: it is retired."}, nil)
			}
		})
	}
}

func TestBusyHold(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		row, seat, why string
		// steer sends the mail with --steer, shown is the busy seat's screen, plain sends plain
		// mail next, once shown is gone and, with ack, the first mail is acked, and rings is how
		// often it is rung while busy. held, unless "", makes the seat idle and is why no ring goes:
		// "typed", its host holds them; "dialog", its screen quotes a marker; "unknown", its host
		// cannot tell whether it runs; "unread", its pane cannot be read; "unrung", its host fails
		// the ring; "unloaded", its harness file does not load.
		// every, unless 0, sends it plain mail that often while it stays busy.
		steer, plain, ack bool
		held              string
		shown             []string
		rings             int
		every             time.Duration
		end               func(f *fixture)
	}{
		{"live", "soldier-1", "", false, false, false, "", nil, 0, 0, func(*fixture) {}},
		{"live, steady mail sooner than silent_after", "soldier-1", "", false, false, false, "", nil, 0, 5 * time.Minute, func(*fixture) {}},
		{"live, held while typed in, then plain mail", "soldier-1", "", false, true, false, "typed", nil, 0, 0, func(*fixture) {}},
		{"live, its idle screen quoting a dialog, then plain mail", "soldier-1", "", false, true, false, "dialog", nil, 0, 0, func(*fixture) {}},
		{"live, its host cannot tell, then plain mail", "soldier-1", "", false, true, false, "unknown", nil, 0, 0, func(*fixture) {}},
		{"live, its pane unreadable, then plain mail", "soldier-1", "", false, true, false, "unread", nil, 0, 0, func(*fixture) {}},
		{"live, its host fails the ring, then plain mail", "soldier-1", "", false, true, false, "unrung", nil, 0, 0, func(*fixture) {}},
		{"live, its harness file broken, then plain mail", "soldier-1", "", false, true, false, "unloaded", nil, 0, 0, func(*fixture) {}},
		{"live, steer", "soldier-1", "", true, false, false, "", nil, 1, 0, func(*fixture) {}},
		{"live, steer, then plain mail", "soldier-1", "", true, true, false, "", nil, 1, 0, func(*fixture) {}},
		{"live, steer, attention showing", "soldier-1", "", true, false, false, "", []string{"TRUST?"}, 0, 0, func(*fixture) {}},
		{"live, steer held by attention, then plain mail", "soldier-1", "", true, true, false, "", []string{"TRUST?"}, 1, 0, func(*fixture) {}},
		{"live, steer held by attention and acked, then plain mail", "soldier-1", "", true, true, true, "", []string{"TRUST?"}, 0, 0, func(*fixture) {}},
		{"then retired", "soldier-1", "it is retired.", false, false, false, "", nil, 0, 0, func(f *fixture) {
			st := f.seat("t1", "soldier-1")
			st.Retired = true
			store.WriteYAML(f.sd("t1", "soldier-1").SeatYAML(), st)
		}},
		{"then its round is over", "reviewer-1.r1", "it belongs to ended round 1", false, false, false, "", nil, 0, 0, func(f *fixture) {
			f.vote("t1", "reviewer-1.r1", "PASS")
			f.vote("t1", "reviewer-2.r1", "PASS")
		}},
	} {
		t.Run(tc.row, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.start("t1", "")
			if tc.seat != "soldier-1" {
				f.handIn("t1")
				f.files()
			}
			// hold stops the seat's rings as tc.held says, or lets them go again.
			hold := func(on bool) {
				state := map[bool]string{true: "busy", false: "idle"}[on && tc.held == ""]
				noErr(t, os.WriteFile(f.sd("t1", tc.seat).Busy(), []byte("gen=1 state="+state), 0o600))
				f.host.held, f.host.readFail, f.host.ringFail, f.host.state["t1/"+tc.seat] = "", "", "", proc.Alive
				switch {
				case tc.held == "unread" && on:
					f.host.readFail = "t1/" + tc.seat
				case tc.held == "unrung" && on:
					f.host.ringFail = "t1/" + tc.seat
				case tc.held == "unloaded":
					noErr(t, os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(map[bool]string{true: "{", false: fakeHarness}[on]), 0o600))
				case tc.held == "typed" && on:
					f.host.held = "t1/" + tc.seat
				case tc.held == "unknown" && on:
					f.host.state["t1/"+tc.seat] = proc.Unknown
				case tc.held == "dialog":
					f.host.screen["t1/"+tc.seat] = map[bool][]string{true: {"the gate shows TRUST? on start", "READY"}, false: {"READY"}}[on]
				}
			}
			why := map[string]string{"": "it stayed busy", "typed": "someone is typing in its pane", "dialog": "its screen looks like a dialog, where munsu types nothing", "unknown": "munsu cannot tell whether it still runs",
				"unread": "munsu cannot read its pane", "unrung": "its host fails the ring", "unloaded": "its harness file does not load"}[tc.held]
			hold(true)
			if tc.shown != nil {
				f.host.screen["t1/"+tc.seat] = tc.shown
			}
			if _, err := task.Send(f.e, "t1/"+tc.seat, []byte("x"), false, tc.steer); err != nil {
				t.Fatal(err)
			}
			f.files()
			first := f.inbox("t1", tc.seat)[0]
			if tc.plain {
				if tc.shown != nil {
					delete(f.host.screen, "t1/"+tc.seat)
				}
				if tc.ack {
					os.WriteFile(filepath.Join(f.sd("t1", tc.seat).Ack(), first), nil, 0o600)
				}
				if _, err := task.Send(f.e, "t1/"+tc.seat, []byte("y"), false, false); err != nil {
					t.Fatal(err)
				}
				f.files()
			}
			wait := func(d time.Duration) {
				for ; tc.every > 0 && d > tc.every; d -= tc.every {
					f.clock = f.clock.Add(tc.every)
					if _, err := task.Send(f.e, "t1/"+tc.seat, []byte("z"), false, false); err != nil {
						t.Fatal(err)
					}
					f.files()
				}
				f.clock = f.clock.Add(d)
				f.files()
			}
			unread := func() string {
				var names []string
				for _, m := range f.unacked("t1", tc.seat) {
					names = append(names, m+" from lead")
				}
				return "Unread: " + strings.Join(names, ", ") + "."
			}
			held := func(name, waited, rung string) {
				want := []string{"queued", "do not send them again. " + unread() + " Look with munsu ls t1/" + tc.seat}
				if rung == "" {
					f.notice("t1", name, append(want, "messages to t1/"+tc.seat+" are undelivered: "+why+", and munsu has waited to ring it for "+waited+";"), []string{"without an ack"})
					return
				}
				f.notice("t1", name, append(want, "messages to t1/"+tc.seat+" are undelivered: "+why+"; it was rung "+rung+" without an ack, and its oldest mail has waited "+waited+";"), []string{"waited to ring"})
			}
			lead := len(f.inbox("t1", "lead"))
			wait(19 * time.Minute)
			if len(f.inbox("t1", "lead")) != lead {
				t.Fatal("escalated before silent_after")
			}
			f.clock = f.clock.Add(time.Minute)
			f.files()
			n := f.inbox("t1", "lead")
			if len(n) != lead+1 || len(f.host.rings) != tc.rings {
				t.Fatalf("lead %v rings %v", n, f.host.rings)
			}
			busy := slices.IndexFunc(n, func(k string) bool { return strings.HasPrefix(k, "undelivered_") })
			held(n[busy], "20m0s", map[int]string{1: "once"}[tc.rings])
			if tc.why == "" && (!tc.steer || tc.plain && !tc.ack) {
				free := func(rung int) {
					hold(false)
					f.clock = f.clock.Add(panePoll)
					f.files()
					if m := f.inbox("t1", "lead"); len(m) != len(n) || len(f.host.rings) != tc.rings+rung {
						t.Fatalf("once free: lead %v rings %v", m, f.host.rings)
					}
				}
				spell := func(row string, send bool, waited, rung string) {
					hold(true)
					if send {
						if _, err := task.Send(f.e, "t1/"+tc.seat, []byte("w"), false, false); err != nil {
							t.Fatal(err)
						}
						f.files()
					}
					wait(19 * time.Minute)
					if m := f.inbox("t1", "lead"); len(m) != len(n) {
						t.Fatalf("%s escalated before silent_after: %v", row, m)
					}
					f.clock = f.clock.Add(time.Minute)
					f.files()
					again := slices.DeleteFunc(f.inbox("t1", "lead"), func(k string) bool { return slices.Contains(n, k) })
					if len(again) != 1 {
						t.Fatalf("%s: lead %v", row, again)
					}
					held(again[0], waited, rung)
					n = f.inbox("t1", "lead")
				}
				if tc.plain || tc.every > 0 {
					noErr(t, os.WriteFile(filepath.Join(f.sd("t1", tc.seat).Ack(), first), nil, 0o600))
					f.files()
				}
				wait(20 * time.Minute)
				steady := tc.every > 0
				m := slices.DeleteFunc(f.inbox("t1", "lead"), func(k string) bool { return slices.Contains(n, k) })
				if len(m) > 0 && !steady {
					t.Fatalf("escalated again in the spell: %q", f.read(filepath.Join(f.sd("t1", "lead").Inbox(), m[0])))
				}
				if steady {
					if len(m) != 1 {
						t.Fatalf("the ack did not end the spell: lead %v", m)
					}
					f.notice("t1", m[0], []string{why + ", and munsu has waited to ring it for 20m0s;"}, []string{"without an ack"})
					n = f.inbox("t1", "lead")
				}
				free(1)
				spell("second spell", false, map[bool]string{false: "1h0m30s", true: "55m30s"}[steady], map[bool]string{false: "once", true: "2 times"}[tc.shown != nil])
				if !tc.steer {
					free(2)
					spell("third spell", false, map[bool]string{false: "1h21m0s", true: "1h16m0s"}[steady], "2 times")
					free(3)
					for range rings {
						f.clock = f.clock.Add(reRing)
						f.files()
					}
					deaf := slices.DeleteFunc(f.inbox("t1", "lead"), func(k string) bool { return slices.Contains(n, k) })
					if len(deaf) != 1 || len(f.host.rings) != rings+2*min(int(tc.every), 1) {
						t.Fatalf("deaf: lead %v rings %v", deaf, f.host.rings)
					}
					f.notice("t1", deaf[0], []string{"t1/" + tc.seat, "rung four times", unread()}, nil)
					n = f.inbox("t1", "lead")
					f.clock = f.clock.Add(time.Hour)
					spell("new mail after four rings", true, "20m0s", "")
				}
			}
			mail := f.unacked("t1", tc.seat)
			tc.end(f)
			f.files()
			f.files()
			ends := slices.DeleteFunc(f.inbox("t1", "lead"), func(k string) bool { return !strings.HasSuffix(k, "_end") })
			if tc.why == "" {
				if len(ends) != 0 {
					t.Fatalf("live seat ended: %v", ends)
				}
				return
			}
			if len(ends) != 1 {
				t.Fatalf("lead %v", f.inbox("t1", "lead"))
			}
			f.notice("t1", ends[0], []string{"messages to t1/" + tc.seat + " are undelivered: " + tc.why, "Never read, in " + f.sd("t1", tc.seat).Inbox() + "/: " + mail[0] + " from lead."}, nil)
		})
	}
}

// TestPollUnreadable: a seat's file a poll reads that cannot be read is logged once, never taken
// for one that is missing.
func TestPollUnreadable(t *testing.T) {
	t.Parallel()
	as := func(dir bool, p func(sd taskdir.SeatDir) string) func(f *fixture) {
		return func(f *fixture) {
			p := p(f.sd("t1", "soldier-1"))
			err := os.RemoveAll(p)
			if dir {
				err = errors.Join(err, os.Mkdir(p, 0o700))
			} else {
				err = errors.Join(err, os.WriteFile(p, nil, 0o600))
			}
			if err != nil {
				f.t.Fatal(err)
			}
		}
	}
	missing := func(p func(sd taskdir.SeatDir) string) func(f *fixture) {
		return func(f *fixture) {
			if err := os.RemoveAll(p(f.sd("t1", "soldier-1"))); err != nil {
				f.t.Fatal(err)
			}
		}
	}
	gone := func(f *fixture) { f.host.state["t1/soldier-1"], f.host.gone = proc.Dead, []string{"t1/soldier-1"} }
	for _, tc := range []struct {
		name  string
		setup []func(f *fixture)
		want  string
	}{
		{"a live seat with no hook state or acks", []func(f *fixture){missing(taskdir.SeatDir.Busy), missing(taskdir.SeatDir.Ack)}, ""},
		{"its hook state", []func(f *fixture){as(true, taskdir.SeatDir.Busy)}, "read the hook state of t1/soldier-1: "},
		{"its acks", []func(f *fixture){missing(taskdir.SeatDir.Busy), as(false, taskdir.SeatDir.Ack)}, "read the acks of t1/soldier-1: "},
		{"a gone pane with no saved screen", []func(f *fixture){missing(taskdir.SeatDir.Screen), gone}, ""},
		{"a gone pane's saved screen", []func(f *fixture){as(true, taskdir.SeatDir.Screen), gone}, "read the saved screen of t1/soldier-1: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.start("t1", "")
			for _, s := range tc.setup {
				s(f)
			}
			f.files()
			f.panes()
			f.panes()
			var got []string
			for _, l := range f.logs {
				if strings.HasPrefix(l, "read the hook state of ") || strings.HasPrefix(l, "read the acks of ") || strings.HasPrefix(l, "read the saved screen of ") {
					got = append(got, l)
				}
			}
			if tc.want == "" && len(got) != 0 || tc.want != "" && (len(got) != 1 || !strings.HasPrefix(got[0], tc.want)) {
				t.Fatalf("logs %q, want one %q", f.logs, tc.want)
			}
		})
	}
}

func TestDeadStepMail(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		row, screen string
		want, not   []string
	}{
		{"exited reader", "bye", []string{"and is rung once the seat runs again: revive it with munsu restart t1/reviewer-1.r1."}, []string{"does not come back", "new round"}},
		{"absent reader", "TRUST?", []string{"and the seat does not come back, so you are told which of it was never read once the seat ends: open a new round with munsu review t1."}, []string{"munsu restart", "is rung"}},
	} {
		t.Run(tc.row, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.start("t1", "")
			f.handIn("t1")
			f.files()
			f.host.screen["t1/reviewer-1.r1"] = []string{tc.screen}
			f.host.state["t1/reviewer-1.r1"] = proc.Dead
			f.panes()
			lead := f.inbox("t1", "lead")
			if _, err := task.Send(f.e, "t1/reviewer-1.r1", []byte("x"), false, false); err != nil {
				t.Fatal(err)
			}
			f.files()
			n := slices.DeleteFunc(f.inbox("t1", "lead"), func(k string) bool { return slices.Contains(lead, k) })
			if len(n) != 1 || !strings.HasPrefix(n[0], f.key("undelivered", "t1", "reviewer-1.r1", 1)+"_") {
				t.Fatalf("new in lead %v", n)
			}
			f.notice("t1", n[0], append([]string{"messages to t1/reviewer-1.r1 are undelivered: it exited on its own; it waits in " + f.sd("t1", "reviewer-1.r1").Inbox() + "/"}, tc.want...), tc.not)
		})
	}
}

func TestUndeliveredKey(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	dir := f.plugin("pager", "notice", nil)
	f.start("t1", "")
	f.host.state["t1/soldier-1"] = proc.Dead
	hooks := func() int {
		f.w.jobs.Wait()
		all, _ := os.ReadFile(filepath.Join(dir, "notice.all"))
		return strings.Count(string(all), `"event"`)
	}
	os.WriteFile(filepath.Join(f.sd("t1", "soldier-1").Inbox(), "m1"), taskdir.Message("lead", "t1"+"/"+"soldier-1", false, []byte("x")), 0o600)
	f.files()
	lead := f.inbox("t1", "lead")
	if len(lead) != 1 || !strings.HasPrefix(lead[0], f.key("undelivered", "t1", "soldier-1", "1")+"_") || hooks() != 1 {
		t.Fatalf("lead inbox %v, hook runs %d", lead, hooks())
	}
	f.w = newWatcher(context.Background(), f.e, f.sys)
	f.w.log = func(s string) { f.logs = append(f.logs, s) }
	f.files()
	if n := f.inbox("t1", "lead"); !slices.Equal(n, lead) || hooks() != 1 {
		t.Fatalf("after a restart: lead inbox %v, hook runs %d", n, hooks())
	}
	os.WriteFile(filepath.Join(f.sd("t1", "soldier-1").Inbox(), "m2"), taskdir.Message("lead", "t1"+"/"+"soldier-1", false, []byte("x")), 0o600)
	f.clock = f.clock.Add(time.Hour)
	f.files()
	if n := f.inbox("t1", "lead"); len(n) != 2 || !slices.Contains(n, lead[0]) || hooks() != 2 {
		t.Fatalf("after m2: lead inbox %v, hook runs %d", n, hooks())
	}
	st := f.seat("t1", "soldier-1")
	st.Gen = 2
	noErr(t, store.WriteYAML(f.sd("t1", "soldier-1").SeatYAML(), st))
	f.w = newWatcher(context.Background(), f.e, f.sys)
	f.w.log = func(s string) { f.logs = append(f.logs, s) }
	f.files()
	if n := f.inbox("t1", "lead"); len(n) != 3 || !slices.ContainsFunc(n, func(k string) bool { return strings.HasPrefix(k, f.key("undelivered", "t1", "soldier-1", "2")+"_") }) || hooks() != 3 {
		t.Fatalf("after a restart to gen 2: lead inbox %v, hook runs %d", n, hooks())
	}
}
