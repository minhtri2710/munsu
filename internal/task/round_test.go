package task

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestTally: a council decides by majority once every advisor is in; any other round waits for
// every reader, fails on one FAIL, and passes only on a PASS from each.
func TestTally(t *testing.T) {
	for _, tc := range []struct {
		council     bool
		n, p, f, in int
		want        taskdir.Outcome
	}{
		{true, 3, 2, 0, 2, taskdir.RoundOpen}, {true, 3, 2, 1, 3, taskdir.RoundPass}, {true, 3, 1, 2, 3, taskdir.RoundFail}, {true, 3, 1, 1, 3, taskdir.RoundStalled},
		{true, 4, 2, 0, 4, taskdir.RoundStalled}, {true, 4, 0, 2, 4, taskdir.RoundFail}, {true, 5, 3, 2, 5, taskdir.RoundPass},
		{false, 3, 2, 0, 2, taskdir.RoundOpen}, {false, 3, 0, 1, 1, taskdir.RoundOpen}, {false, 3, 2, 1, 3, taskdir.RoundFail}, {false, 3, 3, 0, 3, taskdir.RoundPass},
		{false, 3, 2, 0, 3, taskdir.RoundStalled}, {false, 1, 0, 1, 1, taskdir.RoundFail}, {false, 1, 1, 0, 1, taskdir.RoundPass}, {false, 0, 0, 0, 0, taskdir.RoundStalled},
	} {
		if got := Tally(tc.council, tc.n, tc.p, tc.f, tc.in); got != tc.want {
			t.Errorf("council %v N=%d P=%d F=%d in=%d: %q, want %q", tc.council, tc.n, tc.p, tc.f, tc.in, got, tc.want)
		}
	}
}

// TestRoundsUp: only hand-ins whose round ended FAIL count toward max_rounds, each once.
func TestRoundsUp(t *testing.T) {
	const F, S, P, O = taskdir.RoundFail, taskdir.RoundStalled, taskdir.RoundPass, taskdir.RoundOpen
	for _, tc := range []struct {
		name string
		max  int
		more []string
		rs   []taskdir.Round
		up   bool
	}{
		{"no limit", 0, nil, []taskdir.Round{{N: 1, Sha: "a", Outcome: F}, {N: 2, Sha: "b", Outcome: F}}, false},
		{"at it", 2, nil, []taskdir.Round{{N: 1, Sha: "a", Outcome: F}, {N: 2, Sha: "b", Outcome: F}}, true},
		{"the same hand-in twice", 2, nil, []taskdir.Round{{N: 1, Sha: "a", Outcome: F}, {N: 2, Sha: "a", Outcome: F}}, false},
		{"stalled, passed and open", 2, nil, []taskdir.Round{{N: 1, Sha: "a", Outcome: F}, {N: 2, Sha: "b", Outcome: S}, {N: 3, Sha: "c", Outcome: P}, {N: 4, Sha: "d", Outcome: O}}, false},
		{"one more", 1, []string{"a"}, []taskdir.Round{{N: 1, Sha: "a", Outcome: F}}, false},
		{"one more used", 1, []string{"a"}, []taskdir.Round{{N: 1, Sha: "a", Outcome: F}, {N: 2, Sha: "b", Outcome: F}}, true},
	} {
		tk := &Task{ID: "t1", dir: taskdir.Dir(t.TempDir()), Layout: &layout.Layout{Limits: layout.Limits{MaxRounds: tc.max}}, MoreRounds: tc.more}
		if err := tk.roundsUp(tc.rs); errors.Is(err, ErrRounds) != tc.up || !tc.up && err != nil {
			t.Errorf("%s: %v, want up %v", tc.name, err, tc.up)
		}
	}
}

const tri = "name: tri\nroles:\n  soldier:  {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md}\n  reviewer: {harness: fake, count: 3, access: read, prompt: reviewer.md}\n"

func TestReviewSupersedes(t *testing.T) {
	t.Parallel()
	// The open round a review supersedes is the last round of the round file, as Rounds reads
	// a jumbled one.
	jumbled := &Task{place: place{dir: taskdir.Dir(t.TempDir())}}
	noErr(t, os.WriteFile(jumbled.dir.Round(), []byte("1 aa open\n1 aa FAIL\n1 aa PASS\n3 cc open\n2 bb open\n2 bb STALLED\n3 cc open\n"), 0o600))
	if r, ok, err := jumbled.CurrentRound(); err != nil || !ok || r.N != 3 {
		t.Fatalf("open round %+v %v", r, ok)
	}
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
		// writes the round file or any verdict, as it does with refused, on a FAIL its supersede
		// decides on the head.
		unreadable, refused string
	}{
		{"no verdict", nil, "", "STALLED", []string{"reviewer-1.r1", "reviewer-2.r1", "reviewer-3.r1"}, "", "", "", ""},
		{"a PASS vote is kept but the round stalls", map[string]taskdir.Mark{"reviewer-1.r1": {Verdict: taskdir.VerdictPass, Rest: "q1"}}, "", "STALLED", []string{"reviewer-2.r1", "reviewer-3.r1"}, "", "", "", ""},
		{"two PASS votes and an absent reader stall it", map[string]taskdir.Mark{"reviewer-1.r1": {Verdict: taskdir.VerdictPass, Rest: "q1"}, "reviewer-2.r1": {Verdict: taskdir.VerdictPass, Rest: "q2"}}, "", "STALLED", []string{"reviewer-3.r1"}, "", "", "", ""},
		{"one FAIL decides the unwritten tally, which refuses a round on its sha", map[string]taskdir.Mark{"reviewer-1.r1": {Verdict: taskdir.VerdictFail, Rest: "q1"}, "reviewer-2.r1": {Verdict: taskdir.VerdictPass, Rest: "q2"}}, "", "", nil, "", "", "", "round 1 of t1 ended FAIL on"},
		{"a round already decided", nil, "PASS", "PASS", nil, "", "", "", ""},
		{"a reader that was never spawned", nil, "", "STALLED", []string{"reviewer-1.r1", "reviewer-2.r1"}, "reviewer-3.r1", "", "", ""},
		{"a reader whose kill fails", nil, "", "STALLED", []string{"reviewer-1.r1", "reviewer-2.r1", "reviewer-3.r1"}, "", "reviewer-1.r1", "", ""},
		{"a verdict that cannot be read", map[string]taskdir.Mark{"reviewer-1.r1": {Verdict: taskdir.VerdictPass, Rest: "q1"}}, "", "", nil, "", "", "reviewer-2.r1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			os.WriteFile(f.e.Home.Layouts("tri.yaml"), []byte(tri), 0o600)
			tk, err := Start(context.Background(), f.e, StartOpts{ID: "t1", Brief: "do it", Project: "p", Layout: "tri"})
			noErr(t, err)
			f.work(tk)
			if _, _, err := Review(context.Background(), f.e, "t1", ""); err != nil {
				t.Fatal(err)
			}
			tk, _ = Load(f.e, "t1")
			if tc.unspawned != "" {
				noErr(t, os.RemoveAll(string(tk.SeatDir(tc.unspawned))))
			}
			for r, m := range tc.verdicts {
				tk.SeatDir(r).WriteMark(m)
			}
			if tc.unreadable != "" || tc.refused != "" {
				if tc.unreadable != "" {
					noErr(t, os.Mkdir(tk.SeatDir(tc.unreadable).Verdict(), 0o700))
				}
				before, _ := os.ReadFile(tk.dir.Round())
				_, _, err := Review(context.Background(), f.e, "t1", "")
				after, _ := os.ReadFile(tk.dir.Round())
				m, _ := tk.SeatDir("reviewer-3.r1").ReadMark()
				if err == nil || !strings.Contains(err.Error(), cmp.Or(tc.unreadable, tc.refused)) || string(after) != string(before) || m != (taskdir.Mark{}) || len(f.host.killed) > 0 || slices.ContainsFunc(f.host.spawned, func(s string) bool { return strings.HasSuffix(s, ".r2") }) {
					t.Fatalf("review: %v, round file %q, was %q, reviewer-3.r1 %q, killed %v, spawned %v", err, after, before, m, f.host.killed, f.host.spawned)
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
			// The new round's readers launch after it opens, once each, and nothing else follows.
			var launched []string
			for len(evs) > 0 && evs[len(evs)-1].Kind == taskdir.EventSeatLaunched && evs[len(evs)-1].Round == 2 {
				launched, evs = append(launched, evs[len(evs)-1].Seat), evs[:len(evs)-1]
			}
			wantLaunched := tk.Readers(2)
			if tc.killFails != "" {
				wantLaunched = nil
			}
			if !slices.Equal(slices.Sorted(slices.Values(launched)), slices.Sorted(slices.Values(wantLaunched))) {
				t.Fatalf("round 2 launched %v, want %v", launched, wantLaunched)
			}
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

// TestDismiss: only the lead dismisses, with a reason, the FAIL of a reader of the latest round,
// ended FAIL on the sha given; the verdicts stay, the dismissal is written once, and the round
// passes on that sha once each FAIL is dismissed and every other reader passed. A BLOCKED still
// holds it, and no dismissal carries to a later round.
func TestDismiss(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	os.WriteFile(f.e.Home.Layouts("tri.yaml"), []byte(tri), 0o600)
	os.WriteFile(f.e.Home.Layouts("board.yaml"), []byte(board), 0o600)
	tk, err := Start(context.Background(), f.e, StartOpts{ID: "t1", Brief: "do it", Project: "p", Layout: "tri"})
	noErr(t, err)
	_, err = Start(context.Background(), f.e, StartOpts{ID: "t2", Brief: "which way?", Project: "p", Layout: "board"})
	noErr(t, err)
	f.work(tk)
	_, _, err = Review(context.Background(), f.e, "t1", "")
	noErr(t, err)
	rd, _, _ := tk.CurrentRound()
	seat := f.e
	seat.Task, seat.Seat = "t1", "soldier-1"
	vote := func(n int, vs ...taskdir.Verdict) {
		for i, v := range vs {
			tk.SeatDir(fmt.Sprintf("reviewer-%d.r%d", i+1, n)).WriteMark(taskdir.Mark{Verdict: v, Rest: fmt.Sprintf("q%d", i+1)})
		}
	}
	vote(1, taskdir.VerdictFail, taskdir.VerdictPass, taskdir.VerdictFail)
	end := func() {
		r, _, _ := tk.CurrentRound()
		noErr(t, tk.dir.AppendRounds(taskdir.Round{N: r.N, Sha: r.Sha, Outcome: taskdir.RoundFail}))
	}
	for _, tc := range []struct {
		name          string
		e             Env
		id, seat, sha string
		reason        string
		prep          func()
		err           string
		passed        bool
		holding       []string
	}{
		{"while the round is open", f.e, "t1", "reviewer-1.r1", rd.Sha, "fine", nil, "round 1 of t1 is still open", false, nil},
		{"a seat dismisses", seat, "t1", "reviewer-1.r1", rd.Sha, "fine", end, "only the lead dismisses a FAIL", false, nil},
		{"no reason", f.e, "t1", "reviewer-1.r1", rd.Sha, "  ", nil, "a dismissal needs a reason", false, nil},
		{"another sha", f.e, "t1", "reviewer-1.r1", tk.BaseSha, "fine", nil, "reviewed " + rd.Sha + ", not " + tk.BaseSha, false, nil},
		{"a PASS", f.e, "t1", "reviewer-2.r1", rd.Sha, "fine", nil, "verdict is PASS, not FAIL", false, nil},
		{"a seat that reads no round", f.e, "t1", "soldier-1", rd.Sha, "fine", nil, "no reader of a round", false, nil},
		{"a council", f.e, "t2", "advisor-1.r1", rd.Sha, "fine", nil, "t2 is a council", false, nil},
		{"the lead dismisses one FAIL of two, which no review hides", f.e, "t1", "reviewer-1.r1", rd.Sha, "the loop is the retry the brief asks for", func() {
			_, _, err := Review(context.Background(), f.e, "t1", "")
			want(t, err, "round 1 of t1 ended FAIL on "+rd.Sha+", and no new round reviews that sha; dismiss each FAIL")
		}, "", false, []string{"reviewer-3.r1 FAIL"}},
		{"the same FAIL again", f.e, "t1", "reviewer-1.r1", rd.Sha, "again", nil, "dismissed t1/reviewer-1.r1's FAIL already", false, nil},
		{"the last FAIL, its dismissal written before a crash", f.e, "t1", "reviewer-3.r1", rd.Sha, "the lock is held", func() {
			noErr(t, tk.SeatDir("reviewer-3.r1").WriteDismissal(taskdir.Dismissal{UUID: tk.UUID, Round: 1, Sha: rd.Sha, Seat: "reviewer-3.r1", Request: "q3", Reason: "the lock is held"}))
		}, "", true, nil},
		{"a round that passed", f.e, "t1", "reviewer-1.r1", rd.Sha, "fine", nil, "ended PASS, not FAIL", false, nil},
		{"a FAIL beside a BLOCKED", f.e, "t1", "reviewer-1.r2", rd.Sha, "fine", func() {
			_, _, err := Review(context.Background(), f.e, "t1", "")
			noErr(t, err)
			vote(2, taskdir.VerdictFail, taskdir.VerdictFail, taskdir.VerdictBlocked)
			end()
		}, "", false, []string{"reviewer-2.r2 FAIL", "reviewer-3.r2 BLOCKED"}},
		{"a FAIL of a round no longer the latest", f.e, "t1", "reviewer-1.r1", rd.Sha, "fine", nil, "round 1 of t1 is not its latest", false, nil},
	} {
		if tc.prep != nil {
			tc.prep()
		}
		r, err := Dismiss(tc.e, tc.id, tc.seat, tc.sha, tc.reason)
		want(t, err, tc.err)
		if err == nil && (r.Passed != tc.passed || !slices.Equal(r.Holding, tc.holding)) {
			t.Fatalf("%s: %+v", tc.name, r)
		}
	}
	rs, _ := tk.dir.Rounds()
	data, _ := os.ReadFile(tk.dir.Round())
	if len(rs) != 2 || rs[0].Outcome != taskdir.RoundPass || rs[1].Outcome != taskdir.RoundFail || !strings.Contains(string(data), "1 "+rd.Sha+" FAIL\n1 "+rd.Sha+" DISMISSED\n") {
		t.Fatalf("rounds %+v, file %q", rs, data)
	}
	// Round 2's FAIL on the sha round 1 passed voids that PASS, and stands against a third round.
	if p, _, err := tk.Passed(); err != nil || len(p) != 0 {
		t.Fatalf("passed %+v beside a FAIL on its sha", p)
	}
	_, _, err = Review(context.Background(), f.e, "t1", "")
	want(t, err, "round 2 of t1 ended FAIL on "+rd.Sha)
	if m, _ := tk.SeatDir("reviewer-1.r1").ReadMark(); m.Verdict != taskdir.VerdictFail {
		t.Fatalf("a dismissed verdict was rewritten: %q", m)
	}
	evs, _ := tk.dir.ReadEvents(0)
	n := 0
	for _, ev := range evs {
		if ev.Kind == taskdir.EventFailDismissed || ev.Kind == taskdir.EventRoundClosed && ev.Detail == "PASS dismissed" {
			n++
		}
	}
	if n != 3 {
		t.Fatalf("events %+v", evs)
	}
	// Two dismissals of one FAIL at once: one writes it, the other is refused.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Go(func() { _, errs[i] = Dismiss(f.e, "t1", "reviewer-2.r2", rd.Sha, "at once") })
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("simultaneous dismissals: %v", errs)
	}
	// ResumeRoundReaders returns an error if the round file is corrupt/unreadable.
	tk2 := &Task{ID: "t2", Layout: tk.Layout, place: place{dir: taskdir.Dir(t.TempDir())}}
	noErr(t, os.MkdirAll(string(tk2.SeatDir("reviewer-1.r1")), 0o700))
	noErr(t, os.WriteFile(tk2.dir.Round(), []byte("corrupt round line\n"), 0o600))
	if err := tk2.ResumeRoundReaders(context.Background(), f.e, 1); err == nil {
		t.Fatalf("ResumeRoundReaders on corrupt round file returned nil, want error")
	}
}

// TestDismissFinding verifies per-finding dismissal: blanket dismissal is refused when multiple
// structured findings exist, unknown finding IDs and stale SHAs are refused, seat callers are
// refused, and dismissing every structured finding lifts the round to PASS while keeping the
// original FAIL verdict and body intact.
func TestDismissFinding(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tk := f.mustStart("t1")
	f.work(tk)
	sha, err := tk.Tip(context.Background(), f.e, "soldier-1")
	noErr(t, err)
	noErr(t, tk.dir.AppendRounds(
		taskdir.Round{N: 1, Sha: sha, Outcome: taskdir.RoundOpen},
		taskdir.Round{N: 1, Sha: sha, Outcome: taskdir.RoundFail},
	))
	noErr(t, tk.dir.Mkdir(tk.SeatDir("reviewer-1.r1").Files()))
	noErr(t, tk.dir.Mkdir(string(tk.SeatDir("reviewer-2.r1"))))
	body := "FINDING F1: missing check\nFINDING F2: style nit\n"
	noErr(t, tk.dir.WriteFile(tk.SeatDir("reviewer-1.r1").Body("q1"), []byte(body), 0o600))
	noErr(t, tk.SeatDir("reviewer-1.r1").WriteMark(taskdir.Mark{Verdict: taskdir.VerdictFail, Rest: "q1"}))
	noErr(t, tk.SeatDir("reviewer-2.r1").WriteMark(taskdir.Mark{Verdict: taskdir.VerdictPass, Rest: "q2"}))

	// Blanket dismissal refused when >1 structured findings exist.
	if _, err := Dismiss(f.e, "t1", "reviewer-1.r1", sha, "ignore all"); err == nil || !strings.Contains(err.Error(), "blanket dismissal is refused") || !strings.Contains(err.Error(), "F1, F2") {
		t.Fatalf("blanket Dismiss = %v, want refusal naming F1, F2", err)
	}
	// Unknown finding refused.
	if _, err := DismissFinding(f.e, "t1", "reviewer-1.r1", sha, "F99", "not real"); err == nil || !strings.Contains(err.Error(), "does not report finding F99") {
		t.Fatalf("unknown finding DismissFinding = %v, want refusal", err)
	}
	// Path-traversal finding ID refused.
	if _, err := DismissFinding(f.e, "t1", "reviewer-1.r1", sha, "../evil", "nope"); err == nil || !strings.Contains(err.Error(), "not valid") {
		t.Fatalf("bad finding id = %v, want refusal", err)
	}
	// Seat caller refused.
	seatEnv := f.e
	seatEnv.Task, seatEnv.Seat = "t1", "soldier-1"
	if _, err := DismissFinding(seatEnv, "t1", "reviewer-1.r1", sha, "F1", "ok"); err == nil || !strings.Contains(err.Error(), "only the lead dismisses") {
		t.Fatalf("seat DismissFinding = %v, want refusal", err)
	}
	// A run other than the live one dismisses nothing, though it names the same round and sha.
	replaced, same := f.e, f.e
	replaced.Run, same.Run = NewUUID(), tk.UUID
	if _, err := DismissFinding(replaced, "t1", "reviewer-1.r1", sha, "F1", "ok"); err == nil || !strings.Contains(err.Error(), "not the live run") {
		t.Fatalf("DismissFinding of a replaced run = %v, want refusal", err)
	}
	if n, _, err := Review(context.Background(), replaced, "t1", ""); n != 0 || err == nil || !strings.Contains(err.Error(), "not the live run") {
		t.Fatalf("Review of a replaced run = %d, %v, want refusal", n, err)
	}
	if _, err := tk.SeatDir("reviewer-1.r1").ReadFindingDismissal("F1"); err == nil {
		t.Fatal("a refused run wrote a dismissal")
	}
	// Dismiss F1: round still held by reviewer-1.r1 until F2 is dismissed.
	r1, err := DismissFinding(same, "t1", "reviewer-1.r1", sha, "F1", "covered by invariant")
	noErr(t, err)
	if r1.Passed || r1.Finding != "F1" || len(r1.Holding) != 1 {
		t.Fatalf("after F1: %+v", r1)
	}
	report, err := HandInEvidence(f.e, tk.ID, tk.UUID, sha)
	noErr(t, err)
	if items := report.Reviews[0].Findings; len(items) != 2 || items[0].State != "dismissed" || items[1].State != "unresolved" {
		t.Fatalf("partial dismissal: %+v", items)
	}
	// Duplicate F1 dismissal refused.
	if _, err := DismissFinding(f.e, "t1", "reviewer-1.r1", sha, "F1", "again"); err == nil || !strings.Contains(err.Error(), "dismissed finding F1") {
		t.Fatalf("duplicate F1 = %v, want refusal", err)
	}
	// Dismiss F2: all findings dismissed -> round lifts to PASS; original verdict and body remain.
	r2, err := DismissFinding(f.e, "t1", "reviewer-1.r1", sha, "F2", "acceptable")
	noErr(t, err)
	if !r2.Passed || r2.Finding != "F2" {
		t.Fatalf("after F2: %+v", r2)
	}
	m, err := tk.SeatDir("reviewer-1.r1").ReadMark()
	noErr(t, err)
	if m.Verdict != taskdir.VerdictFail {
		t.Fatalf("original verdict mutated: %+v", m)
	}
	rs, err := tk.dir.Rounds()
	noErr(t, err)
	if len(rs) != 1 || rs[0].Outcome != taskdir.RoundPass {
		t.Fatalf("rounds after lifting = %+v", rs)
	}

	// Round 2: unstructured FAIL verdict refuses --finding and writes no dismissal or event.
	noErr(t, tk.dir.AppendRounds(
		taskdir.Round{N: 2, Sha: sha, Outcome: taskdir.RoundOpen},
		taskdir.Round{N: 2, Sha: sha, Outcome: taskdir.RoundFail},
	))
	noErr(t, tk.dir.Mkdir(tk.SeatDir("reviewer-1.r2").Files()))
	noErr(t, tk.dir.Mkdir(string(tk.SeatDir("reviewer-2.r2"))))
	noErr(t, tk.dir.WriteFile(tk.SeatDir("reviewer-1.r2").Body("q1"), []byte("plain unstructured failure\n"), 0o600))
	noErr(t, tk.SeatDir("reviewer-1.r2").WriteMark(taskdir.Mark{Verdict: taskdir.VerdictFail, Rest: "q1"}))
	noErr(t, tk.SeatDir("reviewer-2.r2").WriteMark(taskdir.Mark{Verdict: taskdir.VerdictPass, Rest: "q2"}))
	evsBefore, err := tk.dir.ReadEvents(0)
	noErr(t, err)
	if _, err := DismissFinding(f.e, "t1", "reviewer-1.r2", sha, "F999", "bogus"); err == nil || !strings.Contains(err.Error(), "no structured findings") {
		t.Fatalf("unstructured FAIL DismissFinding = %v, want no structured findings refusal", err)
	}
	if all, err := tk.SeatDir("reviewer-1.r2").ReadDismissals(); err != nil || len(all) != 0 {
		t.Fatalf("dismissals after refused unstructured DismissFinding = %+v, %v", all, err)
	}
	evsAfter, err := tk.dir.ReadEvents(0)
	noErr(t, err)
	if len(evsAfter) != len(evsBefore) {
		t.Fatalf("events grew from %d to %d on refused unstructured DismissFinding", len(evsBefore), len(evsAfter))
	}

	// Round 3: case-distinct finding IDs (F1 and f1) require both dismissals to lift the round.
	noErr(t, tk.dir.AppendRounds(
		taskdir.Round{N: 3, Sha: sha, Outcome: taskdir.RoundOpen},
		taskdir.Round{N: 3, Sha: sha, Outcome: taskdir.RoundFail},
	))
	noErr(t, tk.dir.Mkdir(tk.SeatDir("reviewer-1.r3").Files()))
	noErr(t, tk.dir.Mkdir(string(tk.SeatDir("reviewer-2.r3"))))
	noErr(t, tk.dir.WriteFile(tk.SeatDir("reviewer-1.r3").Body("q1"), []byte("FINDING F1: upper\nFINDING f1: lower\n"), 0o600))
	noErr(t, tk.SeatDir("reviewer-1.r3").WriteMark(taskdir.Mark{Verdict: taskdir.VerdictFail, Rest: "q1"}))
	noErr(t, tk.SeatDir("reviewer-2.r3").WriteMark(taskdir.Mark{Verdict: taskdir.VerdictPass, Rest: "q2"}))
	c1, err := DismissFinding(f.e, "t1", "reviewer-1.r3", sha, "F1", "upper ok")
	noErr(t, err)
	if c1.Passed || len(c1.Holding) != 1 {
		t.Fatalf("after F1 only = %+v, want not passed", c1)
	}
	c2, err := DismissFinding(f.e, "t1", "reviewer-1.r3", sha, "f1", "lower ok")
	noErr(t, err)
	if !c2.Passed {
		t.Fatalf("after F1 and f1 = %+v, want Passed=true", c2)
	}

	// Round 4: an unreadable FAIL body (e.g. escaping symlink) fails closed instead of allowing
	// blanket dismissal.
	noErr(t, tk.dir.AppendRounds(
		taskdir.Round{N: 4, Sha: sha, Outcome: taskdir.RoundOpen},
		taskdir.Round{N: 4, Sha: sha, Outcome: taskdir.RoundFail},
	))
	noErr(t, tk.dir.Mkdir(tk.SeatDir("reviewer-1.r4").Files()))
	noErr(t, tk.dir.Mkdir(string(tk.SeatDir("reviewer-2.r4"))))
	outside := t.TempDir()
	noErr(t, os.WriteFile(filepath.Join(outside, "q1.md"), []byte("FINDING F1: a\nFINDING F2: b\n"), 0o600))
	noErr(t, os.Symlink(filepath.Join(outside, "q1.md"), tk.SeatDir("reviewer-1.r4").Body("q1")))
	noErr(t, tk.SeatDir("reviewer-1.r4").WriteMark(taskdir.Mark{Verdict: taskdir.VerdictFail, Rest: "q1"}))
	noErr(t, tk.SeatDir("reviewer-2.r4").WriteMark(taskdir.Mark{Verdict: taskdir.VerdictPass, Rest: "q2"}))
	if _, err := Dismiss(f.e, "t1", "reviewer-1.r4", sha, "try blanket"); err == nil {
		t.Fatal("Dismiss succeeded with symlinked unreadable FAIL body, want fail-closed error")
	}
	report, err = HandInEvidence(f.e, tk.ID, tk.UUID, sha)
	noErr(t, err)
	if !slices.Contains(report.Partial, "reviewer-1.r4: unreadable FAIL body") || !slices.Contains(report.Partial, "reviewer-1.r2: unstructured FAIL") {
		t.Fatalf("missing gaps: %+v", report)
	}
}
