package task

import (
	"cmp"
	"os"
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
	}{
		{"no seat", "", "each", "q", nil, 0, "asks 1 to 8 seats, not 0"},
		{"one seat", "", "each", "q", []string{"t4/soldier-1"}, 0, ""},
		{"nine seats", "", "each", "q", make([]string, 9), 0, "asks 1 to 8 seats, not 9"},
		{"a seat twice", "", "each", "q", []string{"t4/soldier-1", "t4/soldier-1"}, 0, "t4/soldier-1 is asked twice"},
		{"two seats", "", "all", "q", []string{"t4/soldier-1", "t4/helper-1"}, 0, ""},
		{"an unknown return", "", "some", "q", []string{"t4/soldier-1"}, 0, `--return is "some"; give each or all`},
		{"a negative deadline", "", "each", "q", []string{"t4/soldier-1"}, -time.Minute, "--within is -1m0s; give a positive duration"},
		{"a deadline", "", "each", "q", []string{"t4/soldier-1"}, time.Minute, ""},
		{"an empty question", "", "each", " \n", []string{"t4/soldier-1"}, 0, "the exchange asks nothing"},
		{"a question over the cap", "", "each", strings.Repeat("x", taskdir.ExchangeText+1), []string{"t4/soldier-1"}, 0, "over the 4 KiB cap"},
		{"a question at the cap", "", "each", strings.Repeat("x", taskdir.ExchangeText), []string{"t4/soldier-1"}, 0, ""},
		{"a lead", "", "each", "q", []string{"t4/lead"}, 0, "t4/lead is a lead; send it a message with munsu send t4/lead TEXT"},
		{"seats of two tasks", "", "each", "q", []string{"t4/soldier-1", "t1/soldier-1"}, 0, "t1/soldier-1 is not of task t4; open one exchange per task"},
		{"a writer to a reader", "soldier-1", "each", "q", []string{"reviewer-1.r1"}, 0, "reviewer-1.r1 is a reader; only lead reaches it"},
		{"a writer to its worker", "soldier-1", "each", "q", []string{"helper-1"}, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.mustStart("t1")
			trioT4(f, nil)
			tk, err := Load(f.e, "t4")
			if err != nil {
				t.Fatal(err)
			}
			if tc.from != "" {
				f.work(tk)
				if _, _, err := Review(t.Context(), f.e, "t4", ""); err != nil {
					t.Fatal(err)
				}
			}
			f.e.Sys.now = func() time.Time { return opened }
			e := f.e
			if tc.from != "" {
				e.Task, e.Seat = "t4", tc.from
			}
			x, err := OpenExchange(e, ExchangeOpts{To: tc.to, Text: tc.text, Return: taskdir.Return(tc.ret), Within: tc.within})
			want(t, err, tc.err)
			ids, _ := tk.dir.ExchangeIDs()
			if tc.err != "" {
				if x.ID != "" || len(ids) != 0 {
					t.Fatalf("a refused open recorded exchange %q, dir holds %v", x.ID, ids)
				}
				return
			}
			rec, err := tk.dir.ReadExchange(x.ID)
			if err != nil || len(ids) != 1 || ids[0] != x.ID || rec.From != cmp.Or(tc.from, taskdir.Lead) || len(rec.To) != len(tc.to) || !rec.Opened.Equal(opened) ||
				rec.Deadline.IsZero() != (tc.within == 0) || tc.within > 0 && rec.Deadline.Sub(opened) != tc.within {
				t.Fatalf("record from %s to %v opened %v deadline %v (%v), ids %v", rec.From, rec.To, rec.Opened, rec.Deadline, err, ids)
			}
		})
	}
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
			if err != nil {
				t.Fatal(err)
			}
			e := f.e
			e.Task, e.Seat = "t4", tc.seat
			if tc.replied {
				if err := ReplyExchange(e, x.ID, "a"); err != nil {
					t.Fatal(err)
				}
			}
			f.e.Sys.now = func() time.Time { return opened.Add(tc.at) }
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
		})
	}
}
