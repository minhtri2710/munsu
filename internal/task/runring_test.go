package task

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestRunRings: a formula run's message rings its lead once, whenever munsu died, and munsu stops
// at run_rings unread rings until the lead reads.
func TestRunRings(t *testing.T) {
	t.Parallel()
	zero, one := 0, 1
	for _, tc := range []struct {
		name     string
		limit    *int
		rings, n int // the rings of n messages, each with a pass after it
		quiet    bool
	}{
		{name: "absent is 5", rings: 5, n: 7, quiet: true},
		{name: "below the limit", rings: 4, n: 4},
		{name: "a limit of 1", limit: &one, rings: 1, n: 2, quiet: true},
		{name: "0 rings never and is no limit", limit: &zero, n: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.e.Config.Defaults.RunRings = tc.limit
			id, n := NewUUID(), 0
			noErr(t, os.MkdirAll(f.e.Home.FormulaRuns(id), 0o700))
			tell := func() {
				t.Helper()
				noErr(t, TellRun(f.e, id, "app", "lead:%1", n, strconv.Itoa(n)))
			}
			// ring is a pass of a watcher that has just started: it holds no count of its own.
			ring := func() int {
				t.Helper()
				rs, err := RunRings(f.e)
				noErr(t, err)
				for _, r := range rs {
					if r.ID != id || r.Lead.String() != "lead:%1" {
						t.Fatalf("ring %+v", r)
					}
					noErr(t, r.Claim(f.e))
				}
				return len(rs)
			}
			quiet := func(want bool) {
				t.Helper()
				if fs, err := QuietRuns(f.e); err != nil || (len(fs) == 1) != want {
					t.Fatalf("quiet runs %+v, %v; want one: %v", fs, err, want)
				}
			}
			rings := 0
			for range tc.n {
				n++
				tell()
				rings += ring()
				// The same message again, as after a crash before its run recorded it.
				if tell(); ring() != 0 {
					t.Fatalf("message %d rang again", n)
				}
			}
			if rings != tc.rings {
				t.Fatalf("%d rings, want %d", rings, tc.rings)
			}
			quiet(tc.quiet)
			_, err := LookInbox(f.e, "", "", true)
			noErr(t, err)
			quiet(tc.quiet)
			msgs, err := Inbox(f.e, "", "", false, true)
			if noErr(t, err); len(msgs) != tc.n {
				t.Fatalf("%d messages, want %d", len(msgs), tc.n)
			}
			quiet(false)
			if ring() != 0 {
				t.Fatal("rang for mail already read")
			}
			want := min(tc.rings, 1)
			n++
			if tell(); ring() != want {
				t.Fatalf("a new message after the read: want %d rings", want)
			}
			n++
			tell()
			_, err = WaitInbox(f.e, "", "", false, true, 0, time.Millisecond)
			if noErr(t, err); ring() != 0 {
				t.Fatal("rang for mail a wait read")
			}
			quiet(false)
			// Acked at the workbench, whose look is no read of the lead.
			n++
			tell()
			msgs, err = LookInbox(f.e, "", "", false)
			noErr(t, err)
			_, err = Ack(f.e, "", "", []string{msgs[len(msgs)-1].ID})
			if noErr(t, err); ring() != 0 {
				t.Fatal("rang for acked mail")
			}
			n++
			tell()
			n++
			if tell(); ring() != want {
				t.Fatalf("two messages of one pass: want %d rings", want)
			}
		})
	}
	t.Run("the message is written after its ring", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		id := NewUUID()
		noErr(t, os.MkdirAll(f.e.Home.FormulaRuns(id), 0o700))
		noErr(t, TellRun(f.e, id, "app", "lead:%1", 1, "x"))
		in, _ := RunInbox(f.e.Home, id)
		told, err := taskdir.SendOrder(in)
		noErr(t, err)
		mail, away := filepath.Join(in, told[0].Name()), filepath.Join(t.TempDir(), "m")
		noErr(t, os.Rename(mail, away))
		if rs, err := RunRings(f.e); err != nil || len(rs) != 0 {
			t.Fatalf("rings before the message is there: %+v, %v", rs, err)
		}
		_, err = Inbox(f.e, "", "", false, true)
		noErr(t, err)
		noErr(t, os.Rename(away, mail))
		if rs, err := RunRings(f.e); err != nil || len(rs) != 1 {
			t.Fatalf("rings once it is there: %+v, %v", rs, err)
		}
	})
	t.Run("mail acked at the limit without a read", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		one := 1
		f.e.Config.Defaults.RunRings = &one
		id := NewUUID()
		noErr(t, os.MkdirAll(f.e.Home.FormulaRuns(id), 0o700))
		noErr(t, TellRun(f.e, id, "app", "lead:%1", 1, "x"))
		rs, err := RunRings(f.e)
		if noErr(t, err); len(rs) != 1 {
			t.Fatalf("rings %+v", rs)
		}
		noErr(t, rs[0].Claim(f.e))
		quiet := func(want int) {
			t.Helper()
			if fs, err := QuietRuns(f.e); err != nil || len(fs) != want {
				t.Fatalf("quiet runs %+v, %v; want %d", fs, err, want)
			}
		}
		quiet(1)
		msgs, err := LookInbox(f.e, "", "", false)
		noErr(t, err)
		_, err = Ack(f.e, "", "", []string{msgs[0].ID})
		noErr(t, err)
		quiet(0)
	})
	t.Run("a run led from no pane", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		id := NewUUID()
		noErr(t, os.MkdirAll(f.e.Home.FormulaRuns(id), 0o700))
		noErr(t, TellRun(f.e, id, "app", "", 1, "x"))
		if rs, err := RunRings(f.e); err != nil || len(rs) != 0 {
			t.Fatalf("rings %+v, %v", rs, err)
		}
	})
}
