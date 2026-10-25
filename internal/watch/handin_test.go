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
// what munsu done accepts, is recorded late and told to its seat; once the round has ended, which
// it has before a chair is concluded, the seat is not posted to.
func TestLateVerdictNotice(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		again, ended, absent bool
		chair                bool
		want                 string
	}{
		{"first verdict", false, false, false, false, ""},
		{"second verdict in the open round", true, false, false, false, "your later verdict FAIL for round 1 was ignored; a reader's first verdict is final"},
		{"verdict from a reader recorded absent", true, false, true, false, "your verdict FAIL for round 1 was ignored: you were recorded absent (review_timeout)"},
		{"second verdict after the round ended", true, true, false, false, ""},
		{"second synthesis from a concluded chair", true, true, false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			seat := "reviewer-1.r1"
			if tc.chair {
				seat = "chair-1.r1"
				f.start("t1", "board")
				f.vote("t1", "advisor-1.r1", "PASS")
				f.vote("t1", "advisor-2.r1", "PASS")
				f.w.files()
				f.w.absent(f.load("t1"), "advisor-3.r1", "review_timeout")
				f.w.files()
				if err := task.Done(f.seatEnv("t1", seat), "", []byte("the synthesis")); err != nil {
					t.Fatal(err)
				}
				f.w.files()
			} else {
				f.start("t1", "")
				f.handIn("t1")
				f.w.files()
				if tc.absent {
					os.WriteFile(f.path("t1", "seats", seat, "verdict"), []byte("ABSENT review_timeout\n"), 0o600)
				} else {
					f.vote("t1", seat, "PASS")
					f.w.files()
				}
				if tc.ended {
					f.vote("t1", "reviewer-2.r1", "PASS")
					f.w.files()
				}
			}
			if tc.again {
				verdict := "FAIL"
				if tc.chair {
					verdict = ""
				}
				f.writeDone("t1", seat, task.Handin{Verdict: verdict, Body: "later"})
				f.w.files()
			}
			var late []string
			for _, n := range f.inbox("t1", seat) {
				if strings.HasPrefix(n, "late_t1_"+seat+"_") {
					late = append(late, n)
				}
			}
			if (tc.want == "") != (len(late) == 0) || len(late) > 1 || tc.want != "" && !strings.Contains(f.read("t1", "seats", seat, "inbox", late[0]), tc.want) {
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
