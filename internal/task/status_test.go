package task

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/minhtri2710/munsu/internal/taskdir"
)

func TestStatus(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, seat   string
		gone, verify bool
		err          string
	}{
		{"seat gone", "soldier-1", true, false, "seat t1/soldier-1 no longer exists, so there is no status to set; check the task with munsu ls"},
		{"seat name with an escape", "soldier-1\x1b[2J", false, false, "seat t1/soldier-1 no longer exists"},
		{"live seat", "soldier-1", false, false, ""},
		{"harness verify seat", "soldier-1", false, true, ""},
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
			p := tk.SeatDir("soldier-1").Status()
			if tc.verify {
				e.Task, p = "verify-0123abcd", taskdir.Dir(f.e.Home.Verify("task")).Seat("soldier-1").Status()
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			want(t, Status(e, "working", nil), tc.err)
			if _, err := os.Lstat(p); tc.err == "" && err != nil {
				t.Fatal(err)
			}
		})
	}
}
