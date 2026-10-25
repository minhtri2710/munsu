package watch

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/task"
)

// TestLateVerdictNotice: a second verdict that reaches the watcher while its round is open, past
// what munsu done accepts, is recorded late and told to its seat; once the round has ended the
// seat is not posted to.
func TestLateVerdictNotice(t *testing.T) {
	for _, tc := range []struct {
		name   string
		again  bool
		ended  bool
		absent bool
		want   string
	}{
		{"first verdict", false, false, false, ""},
		{"second verdict in the open round", true, false, false, "your later verdict FAIL for round 1 was ignored; a reader's first verdict is final"},
		{"verdict from a reader recorded absent", true, false, true, "your verdict FAIL for round 1 was ignored: you were recorded absent (review_timeout)"},
		{"second verdict after the round ended", true, true, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.start("t1", "")
			f.handIn("t1")
			f.w.files()
			if tc.absent {
				os.WriteFile(f.path("t1", "seats", "reviewer-1.r1", "verdict"), []byte("ABSENT review_timeout\n"), 0o600)
			} else {
				f.vote("t1", "reviewer-1.r1", "PASS")
				f.w.files()
			}
			if tc.ended {
				f.vote("t1", "reviewer-2.r1", "PASS")
				f.w.files()
			}
			if tc.again {
				f.writeDone("t1", "reviewer-1.r1", task.Handin{Verdict: "FAIL", Body: "later"})
				f.w.files()
			}
			var late []string
			for _, n := range f.inbox("t1", "reviewer-1.r1") {
				if strings.HasPrefix(n, "late_t1_reviewer-1.r1_") {
					late = append(late, n)
				}
			}
			if (tc.want == "") != (len(late) == 0) || len(late) > 1 || tc.want != "" && !strings.Contains(f.read("t1", "seats", "reviewer-1.r1", "inbox", late[0]), tc.want) {
				t.Fatalf("late notices %v, want %q", late, tc.want)
			}
			if rs := f.handins("t1", "reviewer-1.r1"); tc.again != slices.Contains(rs, "late") {
				t.Fatalf("results %v", rs)
			}
		})
	}
}

// TestDoneDuplicateRace: two hand-ins of one sha whose done hook asks to retry both come due in
// one pass, and only the first opens a round; the other is a duplicate.
func TestDoneDuplicateRace(t *testing.T) {
	f := newFixture(t)
	dir := f.plugin("forge", "done", map[string]string{"done": `{"retry":true}`})
	f.start("t1", "")
	f.handIn("t1")
	f.w.files()
	f.clock = f.clock.Add(time.Second)
	if err := task.Done(f.seatEnv("t1", "soldier-1"), "", []byte("again")); err != nil {
		t.Fatal(err)
	}
	f.w.files()
	os.Remove(filepath.Join(dir, "done.out"))
	f.clock = f.clock.Add(time.Hour)
	f.w.files()
	tk, _ := task.Load(f.e, "t1")
	rs, _ := tk.Rounds()
	got := f.handins("t1", "soldier-1")
	slices.Sort(got)
	if len(rs) != 1 || !slices.Equal(got, []string{"duplicate", "ok"}) {
		t.Fatalf("rounds %+v, results %v", rs, got)
	}
}
