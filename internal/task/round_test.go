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
	// Every mix for N=1..5 against the majority rule.
	for n := 1; n <= 5; n++ {
		for p := 0; p <= n; p++ {
			for fl := 0; p+fl <= n; fl++ {
				for a := 0; p+fl+a <= n; a++ {
					want := taskdir.RoundOpen
					switch {
					case float64(p) > float64(n)/2:
						want = taskdir.RoundPass
					case fl >= n-n/2:
						want = taskdir.RoundFail
					case p+fl+a == n:
						want = taskdir.RoundStalled
					}
					if got := Tally(n, p, fl, p+fl+a == n); got != want {
						t.Errorf("N=%d P=%d F=%d absent=%d: %q, want %q", n, p, fl, a, got, want)
					}
				}
			}
		}
	}
}

// TestReviewSupersedes: a review over an open round ends it, its verdict-less
// readers absent, in the one write that opens the next round; a round already ended gets no
// second outcome line.
func TestReviewSupersedes(t *testing.T) {
	t.Parallel()
	// The open round a review supersedes is the last round of the round file, as Rounds reads
	// a jumbled one.
	jumbled := &Task{place: place{dir: taskdir.Dir(t.TempDir())}}
	if err := os.WriteFile(jumbled.dir.Round(), []byte("1 aa open\n1 aa FAIL\n1 aa PASS\n3 cc open\n2 bb open\n2 bb STALLED\n3 cc open\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r, ok := jumbled.CurrentRound(); !ok || r.N != 3 {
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
	}{
		{"no verdict", nil, "", "STALLED", []string{"reviewer-1.r1", "reviewer-2.r1", "reviewer-3.r1"}, "", ""},
		{"a PASS vote is kept but the round stalls", map[string]taskdir.Mark{"reviewer-1.r1": {Verdict: taskdir.VerdictPass, Rest: "q1"}}, "", "STALLED", []string{"reviewer-2.r1", "reviewer-3.r1"}, "", ""},
		{"two PASS votes decide the unwritten tally", map[string]taskdir.Mark{"reviewer-1.r1": {Verdict: taskdir.VerdictPass, Rest: "q1"}, "reviewer-2.r1": {Verdict: taskdir.VerdictPass, Rest: "q2"}}, "", "PASS", []string{"reviewer-3.r1"}, "", ""},
		{"two FAIL votes decide the unwritten tally", map[string]taskdir.Mark{"reviewer-1.r1": {Verdict: taskdir.VerdictFail, Rest: "q1"}, "reviewer-2.r1": {Verdict: taskdir.VerdictFail, Rest: "q2"}}, "", "FAIL", []string{"reviewer-3.r1"}, "", ""},
		{"a round already decided", nil, "FAIL", "FAIL", nil, "", ""},
		{"a reader that was never spawned", nil, "", "STALLED", []string{"reviewer-1.r1", "reviewer-2.r1"}, "reviewer-3.r1", ""},
		{"a reader whose kill fails", nil, "", "STALLED", []string{"reviewer-1.r1", "reviewer-2.r1", "reviewer-3.r1"}, "", "reviewer-1.r1"},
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
			if tc.decided != "" {
				rd, _ := tk.CurrentRound()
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
			n, sup, err := Review(context.Background(), f.e, "t1", "")
			if (err != nil) != (tc.killFails != "") || n != 2 {
				t.Fatalf("round %d, %v", n, err)
			}
			if tc.killFails != "" && (!strings.Contains(err.Error(), "close failed") || !slices.Contains(f.host.killed, "t1/reviewer-2.r1") || !slices.Contains(f.host.killed, "t1/reviewer-3.r1") ||
				slices.ContainsFunc(f.host.spawned, func(s string) bool { return strings.HasSuffix(s, ".r2") })) {
				t.Fatalf("%v, killed %v, spawned %v", err, f.host.killed, f.host.spawned)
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
