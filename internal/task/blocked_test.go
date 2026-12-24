package task

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestBlockedHandin is the hand-in the checks hold back: the last answered one, refused, whose
// gate still fails. A passing re-run, a later hand-in or round, another run and a refusal with
// passing checks each leave none.
func TestBlockedHandin(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tk := f.mustStart("t1")
	sha := f.work(tk)
	f.e.Config.Projects["p"] = config.Project{Path: f.primary, RequiredChecks: []config.RequiredCheck{{Name: "lint", Command: []string{"lint"}, Timeout: time.Minute}}}
	record := func(ok bool) {
		noErr(t, tk.Dir().WriteChecks(taskdir.CheckRecord{UUID: tk.UUID, Sha: sha, Passed: ok, Results: []taskdir.CheckResult{{Name: "lint", Command: []string{"lint"}, OK: ok, ExitCode: map[bool]int{false: 2}[ok]}}}))
	}
	answers := tk.SeatDir(tk.HandinSeat()).AnsweredHandin()
	at := time.Now().Add(-time.Hour)
	answer := func(name, result string) {
		noErr(t, tk.Dir().Mkdir(answers))
		p := filepath.Join(answers, name)
		noErr(t, tk.Dir().WriteYAML(p, taskdir.Answer{Handin: taskdir.Handin{Sha: sha}, Result: result}))
		at = at.Add(time.Minute)
		noErr(t, os.Chtimes(p, at, at))
	}
	blocked := func(uuid string) *Blocked {
		b, err := BlockedHandin(f.e, "t1", uuid)
		noErr(t, err)
		return b
	}
	if b := blocked(tk.UUID); b != nil {
		t.Fatalf("nothing answered: %+v", b)
	}
	record(false)
	answer("a", "refused: required checks blocked it")
	if b := blocked(tk.UUID); b == nil || b.Sha != sha || len(b.Checks) != 1 || b.Checks[0] != "lint (exit 2)" {
		t.Fatalf("blocked: %+v", b)
	}
	if b := blocked(NewUUID()); b != nil {
		t.Errorf("another run: %+v", b)
	}
	record(true)
	if b := blocked(tk.UUID); b != nil {
		t.Errorf("a passing re-run: %+v", b)
	}
	record(false)
	answer("b", "ok")
	if b := blocked(tk.UUID); b != nil {
		t.Errorf("a later hand-in taken: %+v", b)
	}
	answer("c", "refused: required checks blocked it")
	if blocked(tk.UUID) == nil {
		t.Fatal("blocked again")
	}
	_, err := tk.Dir().AppendEvent(taskdir.Event{Kind: taskdir.EventRoundOpened, Round: 1, Detail: sha})
	noErr(t, err)
	if b := blocked(tk.UUID); b != nil {
		t.Errorf("a round opened since: %+v", b)
	}
}
