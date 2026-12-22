package watch

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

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

func TestDoneDuplicateRace(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	dir := f.plugin("forge", "done", map[string]string{"done": `{"retry":true}`})
	f.start("t1", "")
	f.handIn("t1")
	f.files()
	f.clock = f.clock.Add(time.Second)
	noErr(t, task.Done(context.Background(), f.seatEnv("t1", "soldier-1"), "", []byte("again")))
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

// TestOpenRoundCrashResumesReaders: if a crash happens after AppendRounds before spawning
// readers, the next watcher pass resumes spawning the unspawned readers instead of marking the
// pending hand-in as "duplicate".
func TestOpenRoundCrashResumesReaders(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tk := f.start("t1", "")
	sha := f.handIn("t1")
	// Simulate crash right after AppendRounds: round 1 is open on sha, readers have Gen == 0 and no ident.
	noErr(t, tk.Dir().AppendRounds(taskdir.Round{N: 1, Sha: sha, Outcome: taskdir.RoundOpen}))
	for _, r := range tk.Readers(1) {
		noErr(t, os.MkdirAll(string(f.sd("t1", r)), 0o700))
		noErr(t, tk.Dir().WriteYAML(f.sd("t1", r).SeatYAML(), &taskdir.Seat{Role: "reviewer"}))
	}

	// A cap added since the crash refuses the readers: the hand-in waits and the lead is told.
	f.e.Config.Budgets.Workspace.MaxTokens = 1
	f.files()
	f.files()
	closes := slices.DeleteFunc(f.inbox("t1", "lead"), func(n string) bool { return !strings.HasPrefix(n, f.key("close", "t1", "r1")+"_") })
	if got := f.handins("t1", "soldier-1"); !slices.Equal(got, []string{""}) || len(closes) != 1 || f.seat("t1", tk.Readers(1)[0]).Gen != 0 {
		t.Fatalf("under a cap: hand-ins %q, lead %v", got, f.inbox("t1", "lead"))
	}
	f.e.Config.Budgets.Workspace.MaxTokens = 0
	noErr(t, store.WriteYAML(f.e.Home.Config(), f.e.Config))

	f.files()
	for _, r := range tk.Readers(1) {
		st := f.seat("t1", r)
		if st.Gen != 1 {
			t.Fatalf("reader %s gen = %d, want 1 (resumed)", r, st.Gen)
		}
		if _, err := f.sd("t1", r).ReadIdent(); err != nil {
			t.Fatalf("reader %s ident err = %v, want spawned", r, err)
		}
	}
	if got := f.handins("t1", "soldier-1"); !slices.Equal(got, []string{"ok"}) {
		t.Fatalf("hand-in results = %v, want [ok] (not duplicate)", got)
	}
}
