package snapshot

import (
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
	}{
		{"unchanged", func(*Compact) {}, cur, nil, ""},
		{"one seat's status", func(c *Compact) { c.Tasks[0].Seats[1].Status = "tests green" }, cur, []string{"seat soldier-1"}, ""},
		{"attention and the round", func(c *Compact) {
			c.Tasks[0].Seats[2].Attention, c.Tasks[0].Round.Outcome = "permission", taskdir.RoundPass
			c.Steps = []string{"t1/reviewer-1.r1 needs you"}
		}, cur, []string{"head", "round", "seat reviewer-1.r1"}, ""},
		{"a new seat", func(c *Compact) { c.Tasks[0].Seats = append(c.Tasks[0].Seats, CompactSeat{Name: "soldier-2"}) }, cur, []string{"seat soldier-2"}, ""},
		{"a seat gone", func(c *Compact) { c.Tasks[0].Seats = c.Tasks[0].Seats[:2] }, cur, nil, "is gone"},
		{"an id reused by a new task", func(c *Compact) { c.Tasks[0].UUID = "u2" }, cur, nil, "another task"},
		{"a corrupt cursor", func(*Compact) {}, cur[:len(cur)-2] + "AA", nil, "not one munsu"},
		{"a cursor over the bound", func(*Compact) {}, strings.Repeat("A", maxCursor+1), nil, "not one munsu"},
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
			if ch.Reset != "" || !slices.Equal(ch.Changed, tc.changed) || ch.Unchanged != (tc.changed == nil) || !slices.Equal(seats, want) || ch.Cursor != Cursor(c) {
				t.Fatalf("changes %+v, seats %v", ch, seats)
			}
			if again := Since(c, ch.Cursor); !again.Unchanged {
				t.Fatalf("a read at the new cursor %+v", again)
			}
		})
	}
}
