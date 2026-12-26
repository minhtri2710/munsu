package task

import (
	"cmp"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestExchange holds one blocking row and its nearest valid row per refusal of munsu exchange
// open and reply. t4 is a trio task: helper-1 reports to soldier-1, and reviewer is a reader.
func TestExchange(t *testing.T) {
	t.Parallel()
	opened := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		// from is the opener's seat of t4, "" for the lead; to, ret, within and text its ask.
		from, ret, text string
		to              []string
		within          time.Duration
		err             string
		// root, when not -1, is the budget of an exchange the lead opens first, asking t4/soldier-1
		// within 10m; child opens this one as its child; budget is this one's; tamper moves the
		// root to another task's uuid; race opens it twice at once, of which one may succeed.
		root, budget        int
		child, tamper, race bool
	}{
		{"no seat", "", "each", "q", nil, 0, "asks 1 to 8 seats, not 0", -1, 0, false, false, false},
		{"one seat", "", "each", "q", []string{"t4/soldier-1"}, 0, "", -1, 0, false, false, false},
		{"nine seats", "", "each", "q", make([]string, 9), 0, "asks 1 to 8 seats, not 9", -1, 0, false, false, false},
		{"a seat twice", "", "each", "q", []string{"t4/soldier-1", "t4/soldier-1"}, 0, "t4/soldier-1 is asked twice", -1, 0, false, false, false},
		{"two seats", "", "all", "q", []string{"t4/soldier-1", "t4/helper-1"}, 0, "", -1, 0, false, false, false},
		{"an unknown return", "", "some", "q", []string{"t4/soldier-1"}, 0, `--return is "some"; give each or all`, -1, 0, false, false, false},
		{"a negative deadline", "", "each", "q", []string{"t4/soldier-1"}, -time.Minute, "--within is -1m0s; give a positive duration", -1, 0, false, false, false},
		{"a deadline", "", "each", "q", []string{"t4/soldier-1"}, time.Minute, "", -1, 0, false, false, false},
		{"an empty question", "", "each", " \n", []string{"t4/soldier-1"}, 0, "the exchange asks nothing", -1, 0, false, false, false},
		{"a question over the cap", "", "each", strings.Repeat("x", taskdir.ExchangeText+1), []string{"t4/soldier-1"}, 0, "over the 4 KiB cap", -1, 0, false, false, false},
		{"a question at the cap", "", "each", strings.Repeat("x", taskdir.ExchangeText), []string{"t4/soldier-1"}, 0, "", -1, 0, false, false, false},
		{"a lead", "", "each", "q", []string{"t4/lead"}, 0, "t4/lead is a lead; send it a message with munsu send t4/lead TEXT", -1, 0, false, false, false},
		{"seats of two tasks", "", "each", "q", []string{"t4/soldier-1", "t1/soldier-1"}, 0, "t1/soldier-1 is not of task t4; open one exchange per task", -1, 0, false, false, false},
		{"a writer to a reader", "soldier-1", "each", "q", []string{"reviewer-1.r1"}, 0, "reviewer-1.r1 is a reader; only lead reaches it", -1, 0, false, false, false},
		{"a writer to its worker", "soldier-1", "each", "q", []string{"helper-1"}, 0, "", -1, 0, false, false, false},
		{"a budget under its legs", "", "each", "q", []string{"t4/soldier-1", "t4/helper-1"}, 0, "--budget is 1; give at least the 2 legs", -1, 1, false, false, false},
		{"a budget at its legs", "", "each", "q", []string{"t4/soldier-1", "t4/helper-1"}, 0, "", -1, 2, false, false, false},
		{"a child that sets a budget", "soldier-1", "each", "q", []string{"helper-1"}, 0, "drop --budget", 3, 1, true, false, false},
		{"a child of the lead", "", "each", "q", []string{"t4/helper-1"}, 0, "the lead is asked by none", 3, 0, true, false, false},
		{"a child by a seat its parent did not ask", "helper-1", "each", "q", []string{"soldier-1"}, 0, "did not ask helper-1", 3, 0, true, false, false},
		{"a child of a parent of another task", "soldier-1", "each", "q", []string{"helper-1"}, 0, "task t4 has no exchange", 3, 0, true, true, false},
		{"a child past its chain's budget", "soldier-1", "each", "q", []string{"helper-1"}, 0, "its chain has 0 legs of budget left, and it asks 1", 1, 0, true, false, false},
		{"a child within its chain's budget, keeping the earlier deadline", "soldier-1", "each", "q", []string{"helper-1"}, time.Hour, "", 2, 0, true, false, false},
		{"a child of an unbudgeted chain", "soldier-1", "each", "q", []string{"helper-1"}, 0, "", 0, 0, true, false, false},
		{"two children racing for the last leg", "soldier-1", "each", "q", []string{"helper-1"}, 0, "its chain has 0 legs of budget left", 2, 0, true, false, true},
		{"an unlinked exchange inside a budgeted chain", "soldier-1", "each", "q", []string{"helper-1"}, 0, "open it as its child with --parent", 3, 0, false, false, false},
		{"an unlinked exchange inside an unbudgeted one", "soldier-1", "each", "q", []string{"helper-1"}, 0, "", 0, 0, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.mustStart("t1")
			trioT4(f, nil)
			tk, err := Load(f.e, "t4")
			noErr(t, err)
			if tc.from != "" {
				f.work(tk)
				if _, _, err := Review(t.Context(), f.e, "t4", ""); err != nil {
					t.Fatal(err)
				}
			}
			f.e.Sys.now = func() time.Time { return opened }
			var root taskdir.Exchange
			if tc.root >= 0 {
				if root, err = OpenExchange(f.e, ExchangeOpts{To: []string{"t4/soldier-1"}, Text: "r", Return: taskdir.ReturnEach, Within: 10 * time.Minute, Budget: tc.root}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.tamper {
				root.Task = NewUUID()
				noErr(t, tk.dir.WriteYAML(tk.dir.Exchange(root.ID), root))
			}
			e := f.e
			if tc.from != "" {
				e.Task, e.Seat = "t4", tc.from
			}
			o := ExchangeOpts{To: tc.to, Text: tc.text, Return: taskdir.Return(tc.ret), Within: tc.within, Budget: tc.budget}
			if tc.child {
				o.Parent = root.ID
			}
			var x taskdir.Exchange
			if tc.race {
				// Only one of two siblings opened at once gets the chain's last leg.
				res := make(chan error, 2)
				for range 2 {
					go func() { _, err := OpenExchange(e, o); res <- err }()
				}
				err = errors.Join(<-res, <-res)
			} else {
				x, err = OpenExchange(e, o)
			}
			want(t, err, tc.err)
			ids, _ := tk.dir.ExchangeIDs(false)
			ids = slices.DeleteFunc(ids, func(id string) bool { return id == root.ID })
			if tc.race {
				xs, err := TraceExchange(f.e, "t4", root.ID)
				if len(ids) != 1 || err != nil || *xs[0].Left != 0 {
					t.Fatalf("racing children recorded %v, root %+v %v", ids, xs, err)
				}
				return
			}
			if tc.err != "" {
				if x.ID != "" || len(ids) != 0 {
					t.Fatalf("a refused open recorded exchange %q, dir holds %v", x.ID, ids)
				}
				if tc.root > 0 {
					if s, err := tk.dir.Spent(root.ID); s != 0 || err != nil {
						t.Fatalf("a refused child spent %d (%v)", s, err)
					}
				}
				return
			}
			deadline := opened.Add(tc.within)
			if tc.within == 0 {
				deadline = time.Time{}
			}
			if tc.child && (deadline.IsZero() || root.Deadline.Before(deadline)) {
				deadline = root.Deadline
			}
			rec, err := tk.dir.ReadExchange(x.ID)
			if err != nil || len(ids) != 1 || ids[0] != x.ID || rec.From != cmp.Or(tc.from, taskdir.Lead) || len(rec.To) != len(tc.to) || !rec.Opened.Equal(opened) ||
				!rec.Deadline.Equal(deadline) || rec.Task != tk.UUID || rec.Budget != tc.budget {
				t.Fatalf("record from %s to %v opened %v deadline %v (%v), ids %v", rec.From, rec.To, rec.Opened, rec.Deadline, err, ids)
			}
			if tc.child != (rec.Parent == root.ID && rec.Root == root.ID && rec.Depth == 1) {
				t.Fatalf("chain parent %q root %q depth %d, want child of %s", rec.Parent, rec.Root, rec.Depth, root.ID)
			}
			// The trace shows the chain, and what a budgeted root has left once its child spends.
			if xs, err := TraceExchange(f.e, "t4", cmp.Or(root.ID, x.ID)); tc.root > 0 && (err != nil || xs[0].Left == nil || *xs[0].Left != tc.root-2) {
				t.Fatalf("root trace %+v: %v", xs, err)
			}
		})
	}
	t.Run("unreadable exchange fails closed in unbudgeted", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		trioT4(f, nil)
		tk, err := Load(f.e, "t4")
		noErr(t, err)
		root, err := OpenExchange(f.e, ExchangeOpts{To: []string{"t4/soldier-1"}, Text: "r", Return: taskdir.ReturnEach, Budget: 2})
		noErr(t, err)
		noErr(t, os.WriteFile(tk.dir.Exchange(root.ID), []byte("{"), 0o600))
		e := f.e
		e.Task, e.Seat = "t4", "soldier-1"
		if _, err := OpenExchange(e, ExchangeOpts{To: []string{"helper-1"}, Text: "q", Return: taskdir.ReturnEach}); err == nil {
			t.Fatal("OpenExchange succeeded past corrupt exchange, want fail-closed error")
		}
	})
}

// TestReplyExchange: a lead's exchange asks t4/soldier-1 by a deadline; each refusal row is
// followed by the nearest reply that fills the leg.
func TestReplyExchange(t *testing.T) {
	t.Parallel()
	opened := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, seat, id, text string
		// at is how long after the open the reply runs; replied fills soldier-1's leg first.
		at      time.Duration
		replied bool
		err     string
	}{
		{"outside a seat", "", "", "a", 0, false, "runs inside a seat an exchange asked"},
		{"an empty reply", "soldier-1", "", " ", 0, false, "the reply is empty"},
		{"a reply over the cap", "soldier-1", "", strings.Repeat("x", taskdir.ExchangeText+1), 0, false, "over the 4 KiB cap"},
		{"an exchange the task has not", "soldier-1", "11111111-1111-4111-8111-111111111111", "a", 0, false, "task t4 has no exchange 11111111"},
		{"an id that is no uuid", "soldier-1", "../../seats", "a", 0, false, "task t4 has no exchange ../../seats"},
		{"a seat the exchange did not ask", "helper-1", "", "a", 0, false, "did not ask helper-1; answer soldier-1 with munsu send soldier-1 TEXT"},
		{"the seat it asked", "soldier-1", "", strings.Repeat("x", taskdir.ExchangeText), 0, false, ""},
		{"a second reply", "soldier-1", "", "b", 0, true, "your leg of exchange…is already settled replied"},
		{"a reply at the deadline", "soldier-1", "", "a", 10 * time.Minute, false, "deadline passed at 2026-10-19T12:10:00Z"},
		{"a reply just before the deadline", "soldier-1", "", "a", 10*time.Minute - time.Second, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			trioT4(f, nil)
			f.e.Sys.now = func() time.Time { return opened }
			x, err := OpenExchange(f.e, ExchangeOpts{To: []string{"t4/soldier-1"}, Text: "which config wins?", Return: taskdir.ReturnEach, Within: 10 * time.Minute})
			noErr(t, err)
			e := f.e
			e.Task, e.Seat = "t4", tc.seat
			if tc.replied {
				noErr(t, ReplyExchange(e, x.ID, "a"))
			}
			f.e.Sys.now = func() time.Time { return opened.Add(tc.at) }
			// The open and a first reply woke the watcher; only this reply may wake it now.
			os.Remove(f.e.Home.WatchWake())
			err = ReplyExchange(e, cmp.Or(tc.id, x.ID), tc.text)
			want(t, err, tc.err)
			tk, _ := Load(f.e, "t4")
			l, lerr := tk.dir.ReadLeg(x.ID, "soldier-1")
			switch {
			case tc.replied:
				if l.Text != "a" {
					t.Fatalf("the second reply replaced the first: %+v", l)
				}
			case tc.err != "":
				if !os.IsNotExist(lerr) {
					t.Fatalf("a refused reply settled the leg: %+v %v", l, lerr)
				}
			case l.State != taskdir.LegReplied || l.Text != tc.text:
				t.Fatalf("leg %+v (%v)", l, lerr)
			}
			// A reply wakes the watcher, which settles the exchange; a refused one does not.
			if _, err := os.Stat(f.e.Home.WatchWake()); (err == nil) != (tc.err == "") {
				t.Fatalf("watch.wake after the reply: %v", err)
			}
			// The trace shows soldier-1's leg as the reply left it, else open.
			xs, err := TraceExchange(f.e, "t4", x.ID)
			wantLeg := LegTrace{Seat: "soldier-1", State: LegOpen}
			if lerr == nil {
				wantLeg = LegTrace{Seat: "soldier-1", State: string(l.State), At: l.At, Reply: l.Text}
			}
			if err != nil || len(xs) != 1 || xs[0].From != taskdir.Lead || xs[0].Closed || len(xs[0].Legs) != 1 || xs[0].Legs[0] != wantLeg {
				t.Fatalf("trace %+v: %v", xs, err)
			}
		})
	}
}

// TestTraceExchange holds one blocking row and its nearest valid row per refusal of munsu
// exchange trace: t4's lead asked soldier-1, and soldier-1 asked helper-1.
func TestTraceExchange(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.mustStart("t1")
	trioT4(f, nil)
	tk, err := Load(f.e, "t4")
	noErr(t, err)
	opened := time.Now()
	f.e.Sys.now = func() time.Time { return opened }
	byLead, err := OpenExchange(f.e, ExchangeOpts{To: []string{"t4/soldier-1"}, Text: "which config wins?", Return: taskdir.ReturnEach})
	noErr(t, err)
	f.e.Sys.now = func() time.Time { return opened.Add(time.Second) }
	seat := f.e
	seat.Task, seat.Seat = "t4", "soldier-1"
	bySeat, err := OpenExchange(seat, ExchangeOpts{To: []string{"helper-1"}, Text: "is the cache warm?", Return: taskdir.ReturnAll})
	noErr(t, err)
	noErr(t, tk.dir.CloseExchange(byLead.ID))
	for _, tc := range []struct {
		name, seat, id, xid string
		want                []string // the exchange ids traced, in order
		err                 string
	}{
		{"an unknown task", "", "t9", "", nil, "no task t9"},
		{"a live task", "", "t4", "", []string{byLead.ID, bySeat.ID}, ""},
		{"an exchange the task has not", "", "t4", "11111111-1111-4111-8111-111111111111", nil, "task t4 has no exchange 11111111"},
		{"an id that is no uuid", "", "t4", "../../seats", nil, "task t4 has no exchange ../../seats"},
		{"a closed exchange", "", "t4", byLead.ID, []string{byLead.ID}, ""},
		{"a seat tracing another task", "soldier-1", "t1", "", nil, "traces only the exchanges it opened in task t4"},
		{"a seat tracing its task", "soldier-1", "t4", "", []string{bySeat.ID}, ""},
		{"a seat tracing the lead's exchange", "soldier-1", "t4", byLead.ID, nil, "task t4 has no exchange " + byLead.ID},
		{"a seat tracing its own exchange", "soldier-1", "t4", bySeat.ID, []string{bySeat.ID}, ""},
		{"a stopped task", "", "t1", "", []string{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "a stopped task" {
				toDone(f, "t1")
			}
			e := f.e
			if tc.seat != "" {
				e.Task, e.Seat = "t4", tc.seat
			}
			xs, err := TraceExchange(e, tc.id, tc.xid)
			want(t, err, tc.err)
			var got []string
			for _, x := range xs {
				got = append(got, x.ID)
			}
			if !slices.Equal(got, tc.want) || tc.err == "" && xs == nil {
				t.Fatalf("traced %v, want %v", got, tc.want)
			}
			if tc.xid == byLead.ID && tc.err == "" && (!xs[0].Closed || xs[0].Text != "which config wins?" || xs[0].Legs[0].State != LegOpen) {
				t.Fatalf("closed exchange %+v", xs[0])
			}
		})
	}
	t.Run("a child of its parent's second whose id sorts first", func(t *testing.T) {
		dir := taskdir.Dir(t.TempDir())
		child, parent := "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
		noErr(t, dir.OpenExchange(taskdir.Exchange{ID: parent, Opened: opened}))
		noErr(t, dir.OpenExchange(taskdir.Exchange{ID: child, Root: parent, Parent: parent, Depth: 1, Opened: opened}))
		xs, err := Traces(dir, []string{child, parent})
		if err != nil || len(xs) != 2 || xs[0].ID != parent || xs[1].ID != child {
			t.Fatalf("traced %+v: %v, want the parent, then its child", xs, err)
		}
	})
}
