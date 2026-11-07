package task

import (
	"os"
	"testing"
)

func TestStatus(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, seat string
		gone       bool
		err        string
	}{
		{"seat gone", "soldier-1", true, "seat t1/soldier-1 no longer exists, so there is no status to set; check the task with munsu ls"},
		{"seat name with an escape", "soldier-1\x1b[2J", false, "seat t1/soldier-1 no longer exists"},
		{"live seat", "soldier-1", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tk := f.mustStart("t1")
			if tc.gone {
				os.RemoveAll(string(tk.SeatDir("soldier-1")))
			}
			e := f.e
			e.Task, e.Seat = "t1", tc.seat
			want(t, Status(e, "working", nil), tc.err)
		})
	}
}
