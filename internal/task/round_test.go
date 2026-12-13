package task

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/taskdir"
)

func TestTally(t *testing.T) {
	for _, tc := range []struct {
		n, p, f, a int
		want       taskdir.Outcome
	}{
		{1, 1, 0, 0, taskdir.RoundPass}, {1, 0, 1, 0, taskdir.RoundFail}, {1, 0, 0, 1, taskdir.RoundStalled}, {1, 0, 0, 0, taskdir.RoundOpen},
		{2, 1, 0, 0, taskdir.RoundOpen}, {2, 2, 0, 0, taskdir.RoundPass}, {2, 0, 1, 0, taskdir.RoundFail}, {2, 1, 0, 1, taskdir.RoundStalled},
		{3, 2, 0, 0, taskdir.RoundPass}, {3, 1, 1, 0, taskdir.RoundOpen}, {3, 0, 2, 0, taskdir.RoundFail}, {3, 1, 1, 1, taskdir.RoundStalled},
		{4, 2, 0, 2, taskdir.RoundStalled}, {4, 3, 0, 0, taskdir.RoundPass}, {4, 0, 2, 0, taskdir.RoundFail}, {4, 2, 1, 1, taskdir.RoundStalled},
		{5, 3, 0, 0, taskdir.RoundPass}, {5, 2, 2, 1, taskdir.RoundStalled}, {5, 0, 3, 0, taskdir.RoundFail}, {5, 2, 2, 0, taskdir.RoundOpen},
	} {
		if got := Tally(tc.n, tc.p, tc.f, tc.p+tc.f+tc.a == tc.n); got != tc.want {
			t.Errorf("N=%d P=%d F=%d absent=%d: %q, want %q", tc.n, tc.p, tc.f, tc.a, got, tc.want)
		}
	}
}

func TestReviewSupersedes(t *testing.T) {
	t.Parallel()
	// The open round a review supersedes is the last round of the round file, as Rounds reads
	// a jumbled one.
	jumbled := &Task{place: place{dir: taskdir.Dir(t.TempDir())}}
	if err := os.WriteFile(jumbled.dir.Round(), []byte("1 aa open\n1 aa FAIL\n1 aa PASS\n3 cc open\n2 bb open\n2 bb STALLED\n3 cc open\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r, ok, err := jumbled.CurrentRound(); err != nil || !ok || r.N != 3 {
		t.Fatalf("open round %+v %v", r, ok)
	}
	const tri = "name: tri\nroles:\n  soldier:  {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}\n  reviewer: {harness: fake, count: 3, access: read, prompt: reviewer.md}\n"
	for _, tc := range []struct {
		name     string
		verdicts map[string]taskdir.Mark
		decided  string
		want     string
		absent   []string
		// unspawned is a round 1 reader whose seat dir is gone before the second review.
		unspawned string
		// killFails is a round 1 reader whose Kill fails; the later readers are still killed and
		// released, and the review returns the error.
		killFails string
		// unreadable is a round 1 reader whose verdict cannot be read: the review fails before it
		// writes the round file or any verdict.
		unreadable string
	}{
		{"no verdict", nil, "", "STALLED", []string{"reviewer-1.r1", "reviewer-2.r1", "reviewer-3.r1"}, "", "", ""},
		{"a PASS vote is kept but the round stalls", map[string]taskdir.Mark{"reviewer-1.r1": {Verdict: taskdir.VerdictPass, Rest: "q1"}}, "", "STALLED", []string{"reviewer-2.r1", "reviewer-3.r1"}, "", "", ""},
		{"two PASS votes decide the unwritten tally", map[string]taskdir.Mark{"reviewer-1.r1": {Verdict: taskdir.VerdictPass, Rest: "q1"}, "reviewer-2.r1": {Verdict: taskdir.VerdictPass, Rest: "q2"}}, "", "PASS", []string{"reviewer-3.r1"}, "", "", ""},
		{"two FAIL votes decide the unwritten tally", map[string]taskdir.Mark{"reviewer-1.r1": {Verdict: taskdir.VerdictFail, Rest: "q1"}, "reviewer-2.r1": {Verdict: taskdir.VerdictFail, Rest: "q2"}}, "", "FAIL", []string{"reviewer-3.r1"}, "", "", ""},
		{"a round already decided", nil, "FAIL", "FAIL", nil, "", "", ""},
		{"a reader that was never spawned", nil, "", "STALLED", []string{"reviewer-1.r1", "reviewer-2.r1"}, "reviewer-3.r1", "", ""},
		{"a reader whose kill fails", nil, "", "STALLED", []string{"reviewer-1.r1", "reviewer-2.r1", "reviewer-3.r1"}, "", "reviewer-1.r1", ""},
		{"a verdict that cannot be read", map[string]taskdir.Mark{"reviewer-1.r1": {Verdict: taskdir.VerdictPass, Rest: "q1"}}, "", "", nil, "", "", "reviewer-2.r1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			os.WriteFile(f.e.Home.Layouts("tri.yaml"), []byte(tri), 0o600)
			tk, err := Start(context.Background(), f.e, StartOpts{ID: "t1", Brief: "do it", Project: "p", Layout: "tri"})
			if err != nil {
				t.Fatal(err)
			}
			f.work(tk)
			if _, _, err := Review(context.Background(), f.e, "t1", ""); err != nil {
				t.Fatal(err)
			}
			tk, _ = Load(f.e, "t1")
			if tc.unspawned != "" {
				if err := os.RemoveAll(string(tk.SeatDir(tc.unspawned))); err != nil {
					t.Fatal(err)
				}
			}
			for r, m := range tc.verdicts {
				tk.SeatDir(r).WriteMark(m)
			}
			if tc.unreadable != "" {
				if err := os.Mkdir(tk.SeatDir(tc.unreadable).Verdict(), 0o700); err != nil {
					t.Fatal(err)
				}
				before, _ := os.ReadFile(tk.dir.Round())
				_, _, err := Review(context.Background(), f.e, "t1", "")
				after, _ := os.ReadFile(tk.dir.Round())
				m, _ := tk.SeatDir("reviewer-3.r1").ReadMark()
				if err == nil || !strings.Contains(err.Error(), tc.unreadable) || string(after) != string(before) || m != (taskdir.Mark{}) || slices.ContainsFunc(f.host.spawned, func(s string) bool { return strings.HasSuffix(s, ".r2") }) {
					t.Fatalf("review: %v, round file %q, was %q, reviewer-3.r1 %q, spawned %v", err, after, before, m, f.host.spawned)
				}
				return
			}
			if tc.decided != "" {
				rd, _, _ := tk.CurrentRound()
				tk.dir.AppendRounds(taskdir.Round{N: 1, Sha: rd.Sha, Outcome: taskdir.Outcome(tc.decided)})
			}
			var trees []string
			var kept string
			if tc.killFails != "" {
				f.host.killErr, f.host.killAt = errors.New("close failed"), "t1/"+tc.killFails
				s, _ := tk.seat(tc.killFails)
				kept = s.Tree.Path
				for _, r := range tk.Readers(1)[1:] {
					s, _ := tk.seat(r)
					trees = append(trees, s.Tree.Path)
				}
			}
			// Each kill of a round 1 reader happens with every round 2 reader already claimed.
			var kills, unclaimed []string
			f.host.killing = func(tag string) {
				kills = append(kills, tag)
				for _, r := range tk.Readers(2) {
					if !isClaimed(t, f.e.Home, "t1", r) {
						unclaimed = append(unclaimed, tag+": "+r)
					}
				}
			}
			n, sup, err := Review(context.Background(), f.e, "t1", "")
			if len(kills) == 0 || len(unclaimed) > 0 {
				t.Fatalf("killed %v, readers unclaimed at a kill: %q", kills, unclaimed)
			}
			if (err != nil) != (tc.killFails != "") || n != 2 {
				t.Fatalf("round %d, %v", n, err)
			}
			if tc.killFails != "" && (!strings.Contains(err.Error(), "close failed") || !slices.Contains(f.host.killed, "t1/reviewer-2.r1") || !slices.Contains(f.host.killed, "t1/reviewer-3.r1") ||
				slices.ContainsFunc(f.host.spawned, func(s string) bool { return strings.HasSuffix(s, ".r2") })) {
				t.Fatalf("%v, killed %v, spawned %v", err, f.host.killed, f.host.spawned)
			}
			for _, r := range tk.Readers(2) {
				if isClaimed(t, f.e.Home, "t1", r) {
					t.Fatalf("%s is still claimed after the review returned", r)
				}
			}
			if _, err := os.Stat(kept); tc.killFails != "" && (kept == "" || err != nil) {
				t.Fatalf("tree %q of the reader whose kill failed is gone: %v", kept, err)
			}
			for _, p := range trees {
				if _, err := os.Stat(p); p == "" || !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("tree %q of a later reader was not released: %v", p, err)
				}
			}
			if tc.unspawned != "" && (!slices.Contains(f.host.killed, "t1/reviewer-1.r1") || !slices.Contains(f.host.killed, "t1/reviewer-2.r1")) {
				t.Fatalf("killed %v", f.host.killed)
			}
			rs, _ := tk.dir.Rounds()
			if len(rs) != 2 || string(rs[0].Outcome) != tc.want || rs[1].Outcome != taskdir.RoundOpen {
				t.Fatalf("rounds %+v", rs)
			}
			if data, _ := os.ReadFile(tk.dir.Round()); strings.Count(string(data), "\n") != 3 {
				t.Fatalf("round file %q", data)
			}
			if wantSup := (tc.decided == ""); (sup.N == 1) != wantSup || wantSup && string(sup.Outcome) != tc.want {
				t.Fatalf("superseded %+v", sup)
			}
			evs, err := tk.dir.ReadEvents(0)
			closed := slices.IndexFunc(evs, func(ev taskdir.Event) bool { return ev.Kind == taskdir.EventRoundClosed && ev.Round == 1 })
			if last := evs[len(evs)-1]; err != nil || last.Kind != taskdir.EventRoundOpened || last.Round != 2 || (closed >= 0) != (tc.decided == "") ||
				closed >= 0 && evs[closed].Detail != tc.want+" superseded" {
				t.Fatalf("events %+v: %v", evs, err)
			}
			for _, r := range tk.Readers(1) {
				m, _ := tk.SeatDir(r).ReadMark()
				if slices.Contains(tc.absent, r) != (m == taskdir.SupersededBy(2)) {
					t.Fatalf("%s verdict %q", r, m)
				}
				if kept, ok := tc.verdicts[r]; ok && m != kept {
					t.Fatalf("%s verdict %q was rewritten", r, m)
				}
			}
		})
	}
}
