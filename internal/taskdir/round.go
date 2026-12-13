package taskdir

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

// Outcome is how a review round ended: PASS, FAIL or STALLED, or RoundOpen while it has no
// outcome. Each is its word in the round file.
type Outcome string

const (
	RoundOpen    Outcome = "open"
	RoundPass    Outcome = "PASS"
	RoundFail    Outcome = "FAIL"
	RoundStalled Outcome = "STALLED"
)

type Round struct {
	N       int
	Sha     string
	Outcome Outcome
}

func (r Round) line() string { return fmt.Sprintf("%d %s %s\n", r.N, r.Sha, r.Outcome) }

// Rounds parses the round file: "n sha open" opens round n, and the first "n sha OUTCOME"
// line after it ends it. A d not yet written, as a dry run's, has no round file.
func (d Dir) Rounds() ([]Round, error) {
	if d == "" {
		return nil, nil
	}
	data, err := os.ReadFile(d.Round())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var rs []Round
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 {
			continue
		}
		n, _ := strconv.Atoi(f[0])
		switch out := Outcome(f[2]); {
		case out == RoundOpen && n == len(rs)+1:
			rs = append(rs, Round{n, f[1], RoundOpen})
		case n >= 1 && n <= len(rs) && rs[n-1].Outcome == RoundOpen && out != RoundOpen:
			rs[n-1].Outcome = out
		}
	}
	return rs, err
}

func (d Dir) AppendRounds(rs ...Round) error {
	data, err := os.ReadFile(d.Round())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, r := range rs {
		data = append(data, r.line()...)
	}
	return d.WriteFile(d.Round(), data, 0o600)
}

// RoundOpened is when the latest round opened: the round file's mtime.
func (d Dir) RoundOpened() (time.Time, error) {
	fi, err := os.Stat(d.Round())
	if err != nil {
		return time.Time{}, err
	}
	return fi.ModTime(), nil
}

// Verdict is the first word of a reader's verdict file: PASS, FAIL or BLOCKED from munsu done,
// or ABSENT for a reader munsu counted absent.
type Verdict string

const (
	VerdictPass    Verdict = "PASS"
	VerdictFail    Verdict = "FAIL"
	VerdictBlocked Verdict = "BLOCKED"
	VerdictAbsent  Verdict = "ABSENT"
)

// Verdicts are the verdicts a reader ends with.
var Verdicts = []Verdict{VerdictPass, VerdictFail, VerdictBlocked}

// Opening is the verdict a headless reply opens with, its first word past markdown marks and
// punctuation.
func Opening(text string) (Verdict, bool) {
	f := strings.Fields(strings.TrimLeft(text, "#*_` \t\n"))
	if len(f) == 0 {
		return "", false
	}
	v := Verdict(strings.TrimRight(f[0], "*_`:.,;-"))
	return v, slices.Contains(Verdicts, v)
}

// Mark is a reader's verdict file, one line: its Verdict, then Rest, the request id of the
// hand-in a munsu done verdict came in, or why an ABSENT reader is absent. A zero Mark is none.
type Mark struct {
	Verdict Verdict
	Rest    string
}

func Absent(why string) Mark { return Mark{VerdictAbsent, why} }

// SupersededBy is the mark OpenRound gives each reader with none of the round that round n
// supersedes.
func SupersededBy(n int) Mark { return Absent(fmt.Sprintf("superseded by round %d", n)) }

// Superseded is whether m is the mark OpenRound gave a reader of round n.
func (m Mark) Superseded(n int) bool { return m == SupersededBy(n+1) }

func (m Mark) String() string {
	if m.Rest == "" {
		return string(m.Verdict)
	}
	return string(m.Verdict) + " " + m.Rest
}

func (d SeatDir) ReadMark() (Mark, error) {
	v, err := store.ReadNoFollow(d.Verdict(), 1<<10)
	f := strings.Fields(string(v))
	if len(f) == 0 {
		return Mark{}, err
	}
	return Mark{Verdict(f[0]), strings.Join(f[1:], " ")}, err
}

func (d SeatDir) WriteMark(m Mark) error {
	return d.task().WriteFile(d.Verdict(), []byte(m.String()+"\n"), 0o600)
}
