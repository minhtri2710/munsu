package task

import (
	"os"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/store"
)

const trio = `name: trio
roles:
  soldier:  {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}
  helper:   {harness: fake, count: 1, access: write, reports_to: soldier, prompt: soldier.md, worktree: clone}
  reviewer: {harness: fake, count: 1, access: read, prompt: reviewer.md}
`

// TestDoneAtBase holds one blocking row and its nearest valid row for the hand-in seat's base
// sha refusal; a worker and a head equal to the latest round's sha are valid.
func TestDoneAtBase(t *testing.T) {
	for _, tc := range []struct {
		name, seat string
		commit     bool
		review     bool
		err        string
	}{
		{"hand-in seat at the base sha", "soldier-1", false, false, "HEAD BASE is the task's base sha, so there is nothing to review; commit your work, then run munsu done again, or tell the lead with munsu send lead"},
		{"hand-in seat past the base sha", "soldier-1", true, false, ""},
		{"hand-in seat at the latest round's sha", "soldier-1", true, true, ""},
		{"worker at the base sha", "helper-1", false, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			os.WriteFile(f.e.Home.Path("layouts", "trio.yaml"), []byte(trio), 0o600)
			tk, err := Start(f.e, StartOpts{ID: "t1", Brief: "do it", Project: "p", Layout: "trio"})
			if err != nil {
				t.Fatal(err)
			}
			s, _ := tk.seat(tc.seat)
			if tc.commit {
				f.commit(s.Tree.Path, "b.txt")
			}
			if tc.review {
				if _, _, err := Review(f.e, "t1", false); err != nil {
					t.Fatal(err)
				}
			}
			e := f.e
			e.Task, e.Seat = "t1", tc.seat
			err = Done(e, "", []byte("summary"))
			want(t, err, strings.ReplaceAll(tc.err, "BASE", tk.BaseSha))
			if _, rerr := os.Lstat(tk.seatDir(tc.seat, "rw", "done")); (rerr == nil) != (tc.err == "") {
				t.Fatalf("rw/done after %v: %v", err, rerr)
			}
		})
	}
}

// TestDoneVerdictFinal holds one blocking row and its nearest valid row for a read seat's
// final first verdict, the chair's included; a writer's second hand-in replaces the first.
func TestDoneVerdictFinal(t *testing.T) {
	type step struct{ verdict, body string }
	for _, tc := range []struct {
		name, seat string
		board      bool
		recorded   bool
		steps      []step
		err        string
		wantDone   step
	}{
		{"first verdict", "reviewer-1.r1", false, false, []step{{"PASS", "one"}}, "", step{"PASS", "one"}},
		{"second verdict while the first waits", "reviewer-1.r1", false, false, []step{{"PASS", "one"}, {"FAIL", "two"}},
			"your verdict PASS waits for the watcher, and a reader's first verdict is final; tell the lead anything more with munsu send lead", step{"PASS", "one"}},
		{"verdict already recorded", "reviewer-1.r1", false, true, []step{{"FAIL", "two"}},
			"seat reviewer-1.r1 already gave its verdict for round 1, and a reader's first verdict is final; tell the lead anything more with munsu send lead", step{}},
		{"chair's first synthesis", "chair-1.r1", true, false, []step{{"", "one"}}, "", step{"", "one"}},
		{"chair's second synthesis while the first waits", "chair-1.r1", true, false, []step{{"", "one"}, {"", "two"}},
			"your verdict waits for the watcher, and a reader's first verdict is final; tell the lead anything more with munsu send lead", step{"", "one"}},
		{"chair's synthesis already recorded", "chair-1.r1", true, true, []step{{"", "two"}},
			"seat chair-1.r1 already gave its verdict for round 1, and a reader's first verdict is final", step{}},
		{"writer's second hand-in replaces the first", "soldier-1", false, false, []step{{"", "one"}, {"", "two"}}, "", step{"", "two"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			var tk *Task
			var err error
			if tc.board {
				os.WriteFile(f.e.Home.Path("layouts", "board.yaml"), []byte(board), 0o600)
				f.e.Config.Projects["p"] = store.Project{Path: f.primary, Fence: "off", FenceRoles: map[string]string{"advisor": "off", "chair": "off"}}
				tk, err = Start(f.e, StartOpts{ID: "t1", Brief: "which way?", Project: "p", Layout: "board"})
				conclude(t, f, tk, "")
			} else {
				tk, err = Start(f.e, StartOpts{ID: "t1", Brief: "do it", Project: "p"})
				if err == nil && tc.seat != "soldier-1" {
					_, _, err = Review(f.e, "t1", false)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.recorded {
				os.WriteFile(tk.seatDir(tc.seat, "verdict"), []byte("PASS req1\n"), 0o600)
			}
			s, _ := tk.seat(tc.seat)
			e := f.e
			e.Task, e.Seat = "t1", tc.seat
			for i, st := range tc.steps {
				if tc.seat == "soldier-1" {
					f.commit(s.Tree.Path, "b"+string(rune('0'+i))+".txt")
				}
				err = Done(e, st.verdict, []byte(st.body))
				if i < len(tc.steps)-1 && err != nil {
					t.Fatal(err)
				}
			}
			want(t, err, tc.err)
			var h Handin
			store.ReadYAML(tk.seatDir(tc.seat, "rw", "done"), 1<<20, &h)
			if got := (step{h.Verdict, h.Body}); got != tc.wantDone {
				t.Fatalf("rw/done holds %+v, want %+v", got, tc.wantDone)
			}
		})
	}
}
