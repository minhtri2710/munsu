package watch

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

// TestHandinAtBase holds one blocking row and its nearest valid row for a hand-in at the task's
// base sha: it is refused through the hand-in refusal path before any done hook runs.
func TestHandinAtBase(t *testing.T) {
	for _, tc := range []struct {
		name   string
		commit bool
		result string
	}{
		{"hand-in at the base sha", false, "refused: hand-in BASE is the task's base sha: soldier-1 has no commit since the task started; commit your work, then run munsu done again"},
		{"hand-in past the base sha", true, "ok"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			dir := f.plugin("forge", "done", nil)
			tk := f.start("t1", "")
			sha := tk.BaseSha
			if tc.commit {
				sha = f.handIn("t1")
			} else {
				store.WriteYAML(f.path("t1", "seats", "soldier-1", "rw", "done"), task.Handin{Sha: sha, Body: "x"})
			}
			f.w.files()
			if rs := f.handins("t1", "soldier-1"); !slices.Equal(rs, []string{strings.ReplaceAll(tc.result, "BASE", sha)}) {
				t.Fatalf("results %v, want %q; logs %v", rs, tc.result, f.logs)
			}
			_, rerr := os.Stat(f.path("t1", "round"))
			_, herr := os.Stat(filepath.Join(dir, "done.all"))
			refused := tc.result != "ok"
			if (rerr == nil) == refused || (herr == nil) == refused {
				t.Fatalf("round file %v, done hook ran %v, refused %v", rerr, herr == nil, refused)
			}
			if got := len(f.inbox("t1", "soldier-1")); got != map[bool]int{true: 1, false: 0}[refused] {
				t.Fatalf("seat inbox %v", f.inbox("t1", "soldier-1"))
			}
			if got := len(f.inbox("t1", "lead")); got != map[bool]int{true: 1, false: 0}[refused] {
				t.Fatalf("lead inbox %v", f.inbox("t1", "lead"))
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
