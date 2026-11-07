package watch

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestLateVerdictNotice: a second verdict that reaches the watcher while its round is open, past
// what munsu done accepts, is recorded late and told to its seat; once the round has ended, the
// seat is not posted to.
func TestLateVerdictNotice(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                 string
		again, ended, absent bool
		want                 string
	}{
		{"first verdict", false, false, false, ""},
		{"second verdict in the open round", true, false, false, "later verdict FAIL for round 1 was ignored"},
		{"verdict from a reader recorded absent", true, false, true, "verdict FAIL for round 1 was ignored: you were recorded absent (review_timeout)"},
		{"second verdict after the round ended", true, true, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			seat := "reviewer-1.r1"
			f.start("t1", "")
			f.handIn("t1")
			f.files()
			if tc.absent {
				f.sd("t1", seat).WriteMark(taskdir.Absent("review_timeout"))
			} else {
				f.vote("t1", seat, "PASS")
				f.files()
			}
			if tc.ended {
				f.vote("t1", "reviewer-2.r1", "PASS")
				f.files()
			}
			if tc.again {
				f.writeDone("t1", seat, taskdir.Handin{Verdict: "FAIL", Body: "later"})
				f.files()
			}
			var late []string
			for _, n := range f.inbox("t1", seat) {
				if strings.HasPrefix(n, f.key("late", "t1", seat)+"_") {
					late = append(late, n)
				}
			}
			if (tc.want == "") != (len(late) == 0) || len(late) > 1 || tc.want != "" && !strings.Contains(f.read(filepath.Join(f.sd("t1", seat).Inbox(), late[0])), tc.want) {
				t.Fatalf("late notices %v, want %q", late, tc.want)
			}
			if rs := f.handins("t1", seat); tc.again != slices.Contains(rs, "late") {
				t.Fatalf("results %v", rs)
			}
		})
	}
}

// TestDoneDuplicateRace: two hand-ins of one sha whose done hook asks to retry both come due in
// one pass, and only the first opens a round; the other is a duplicate.
func TestDoneDuplicateRace(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	dir := f.plugin("forge", "done", map[string]string{"done": `{"retry":true}`})
	f.start("t1", "")
	f.handIn("t1")
	f.files()
	f.clock = f.clock.Add(time.Second)
	if err := task.Done(context.Background(), f.seatEnv("t1", "soldier-1"), "", []byte("again")); err != nil {
		t.Fatal(err)
	}
	f.files()
	os.Remove(filepath.Join(dir, "done.out"))
	f.clock = f.clock.Add(time.Hour)
	f.files()
	tk, _ := task.Load(f.e, "t1")
	rs, _ := tk.Dir().Rounds()
	got := f.handins("t1", "soldier-1")
	slices.Sort(got)
	if len(rs) != 1 || !slices.Equal(got, []string{"duplicate", "ok"}) {
		t.Fatalf("rounds %+v, results %v", rs, got)
	}
}
