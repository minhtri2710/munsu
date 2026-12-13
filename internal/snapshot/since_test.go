package snapshot

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/taskdir"
)

func TestSince(t *testing.T) {
	base := func() Compact {
		return Compact{Watcher: "ready", Tasks: []CompactTask{{ID: "t1", UUID: "u1", State: "live", Rounds: 1,
			Round: &Round{N: 1, Sha: "a", Outcome: taskdir.RoundOpen},
			Seats: []CompactSeat{{Name: "lead"}, {Name: "soldier-1", State: SeatAlive}, {Name: "reviewer-1.r1", State: SeatAlive}}}}}
	}
	cur := Cursor(base())
	for _, tc := range []struct {
		name    string
		edit    func(c *Compact)
		cursor  string
		changed []string
		reset   string
		ended   []string
	}{
		{"unchanged", func(*Compact) {}, cur, nil, "", nil},
		{"one seat's status", func(c *Compact) { c.Tasks[0].Seats[1].Status = "tests green" }, cur, []string{"seat soldier-1"}, "", nil},
		{"attention and the round", func(c *Compact) {
			c.Tasks[0].Seats[2].Attention, c.Tasks[0].Round.Outcome = "permission", taskdir.RoundPass
			c.Steps = []string{"t1/reviewer-1.r1 needs you"}
		}, cur, []string{"head", "round", "seat reviewer-1.r1"}, "", nil},
		{"a new seat", func(c *Compact) { c.Tasks[0].Seats = append(c.Tasks[0].Seats, CompactSeat{Name: "soldier-2"}) }, cur, []string{"seat soldier-2"}, "", nil},
		{"a seat gone", func(c *Compact) { c.Tasks[0].Seats = c.Tasks[0].Seats[:2] }, cur, nil, "is gone", nil},
		{"a seat ended with nothing pending", func(c *Compact) {
			c.Tasks[0].Seats, c.Tasks[0].Ended, c.Tasks[0].ended = c.Tasks[0].Seats[:2], 1, []string{"reviewer-1.r1"}
		}, cur, []string{"task"}, "", []string{"reviewer-1.r1"}},
		{"an id reused by a new task", func(c *Compact) { c.Tasks[0].UUID = "u2" }, cur, nil, "another task", nil},
		{"a corrupt cursor", func(*Compact) {}, cur[:len(cur)-2] + "AA", nil, "not one munsu", nil},
		{"a cursor over the bound", func(*Compact) {}, strings.Repeat("A", maxCursor+1), nil, "not one munsu", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := base()
			tc.edit(&c)
			ch := Since(c, tc.cursor)
			if tc.reset != "" {
				if !strings.Contains(ch.Reset, tc.reset) || ch.Task == nil || len(ch.Task.Seats) != len(c.Tasks[0].Seats) || ch.Cursor != Cursor(c) {
					t.Fatalf("reset %+v", ch)
				}
				return
			}
			var seats []string
			if ch.Task != nil {
				for _, s := range ch.Task.Seats {
					seats = append(seats, "seat "+s.Name)
				}
			}
			want := slices.DeleteFunc(slices.Clone(tc.changed), func(k string) bool { return !strings.HasPrefix(k, "seat ") })
			next := ch.Cursor
			if ch.Unchanged {
				next = tc.cursor
			}
			if ch.Reset != "" || !slices.Equal(ch.Changed, tc.changed) || !slices.Equal(ch.Ended, tc.ended) || ch.Unchanged != (tc.changed == nil) || !slices.Equal(seats, want) || next != Cursor(c) || ch.Unchanged == (ch.Cursor != "") {
				t.Fatalf("changes %+v, seats %v", ch, seats)
			}
			if again := Since(c, next); !again.Unchanged {
				t.Fatalf("a read at the new cursor %+v", again)
			}
		})
	}
	// At and past maxSections sections the cursor stays in bound; a change past the first
	// maxSections-1 resets once, and the cursor of the reset reads unchanged.
	for _, n := range []int{maxSections, maxSections + 1, 2 * maxSections} {
		c := base()
		for i := len(sections(c)); i < n; i++ {
			c.Tasks[0].Seats = append(c.Tasks[0].Seats, CompactSeat{Name: fmt.Sprintf("x-%04d", i)})
		}
		cur := Cursor(c)
		last := &c.Tasks[0].Seats[len(c.Tasks[0].Seats)-1]
		last.Status = "moved"
		ch := Since(c, cur)
		if len(cur) > maxCursor || n > maxSections != (ch.Reset != "") || n == maxSections && !slices.Equal(ch.Changed, []string{"seat " + last.Name}) || !Since(c, ch.Cursor).Unchanged {
			t.Fatalf("%d sections: cursor %d bytes of %d, changes %v %q", n, len(cur), maxCursor, ch.Changed, ch.Reset)
		}
	}
}
