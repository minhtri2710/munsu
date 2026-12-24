package taskdir

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"go.yaml.in/yaml/v3"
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
// line after it on that same sha ends it. A later "n sha DISMISSED" passes round n, ended FAIL on that same sha,
// once the lead dismissed each FAIL that failed it (Lift). A d not yet written, as a dry run's,
// has no round file.
func (d Dir) Rounds() ([]Round, error) {
	if d == "" {
		return nil, nil
	}
	data, err := d.ReadFile(d.Round(), 1<<20)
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
		case n >= 1 && n <= len(rs) && rs[n-1].Outcome == RoundOpen && rs[n-1].Sha == f[1] && out != RoundOpen && out != lifted:
			rs[n-1].Outcome = out
		case out == lifted && n >= 1 && n <= len(rs) && rs[n-1].Outcome == RoundFail && rs[n-1].Sha == f[1]:
			rs[n-1].Outcome = RoundPass
		}
	}
	return rs, err
}

// HandedIn holds the sha of the latest hand-in the watcher took in a review_on_demand layout,
// which no round opened on by itself.
func (d Dir) HandedIn() string { return d.at("handed-in") }

// ReadHandedIn is HandedIn's sha, "" when none was taken, as in a d not yet written.
func (d Dir) ReadHandedIn() (string, error) {
	if d == "" {
		return "", nil
	}
	data, err := d.readNoFollow(d.HandedIn(), 128)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return strings.TrimSpace(string(data)), err
}

func (d Dir) WriteHandedIn(sha string) error {
	return d.WriteFile(d.HandedIn(), []byte(sha+"\n"), 0o600)
}

// lifted is the word of the line that passes a round ended FAIL (Lift).
const lifted Outcome = "DISMISSED"

// Lift passes round r, which ended FAIL on r.Sha, once the lead dismissed each FAIL that failed
// it; the FAIL line stays.
func (d Dir) Lift(r Round) error { return d.AppendRounds(Round{r.N, r.Sha, lifted}) }

func (d Dir) AppendRounds(rs ...Round) error {
	data, err := d.ReadFile(d.Round(), 1<<20)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, r := range rs {
		data = append(data, r.line()...)
	}
	return d.WriteFile(d.Round(), data, 0o600)
}

// MoveRoundOpened sets RoundOpened to at.
func (d Dir) MoveRoundOpened(at time.Time) error {
	return d.do(func(rt *os.Root, r []string) error { return rt.Chtimes(r[0], at, at) }, d.Round())
}

// RoundOpened is when the latest round opened: the round file's mtime, which the watcher moves
// on by the time the machine slept since.
func (d Dir) RoundOpened() (time.Time, error) {
	if d == "" {
		return time.Time{}, fs.ErrNotExist
	}
	fi, err := d.stat(d.Round())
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
	v, err := d.task().ReadFile(d.Verdict(), 1<<10)
	f := strings.Fields(string(v))
	if len(f) == 0 {
		return Mark{}, err
	}
	return Mark{Verdict(f[0]), strings.Join(f[1:], " ")}, err
}

func (d SeatDir) WriteMark(m Mark) error {
	return d.task().WriteFile(d.Verdict(), []byte(m.String()+"\n"), 0o600)
}

// Dismissal is the lead's dismissal of reader Seat's FAIL, the verdict of its hand-in Request,
// in round Round of task UUID on Sha, for Reason. When Finding is set, it dismisses that single
// finding ID; otherwise it is a whole-reader dismissal. It sits beside the verdict, which stays.
type Dismissal struct {
	UUID    string    `yaml:"uuid"`
	Round   int       `yaml:"round"`
	Sha     string    `yaml:"sha"`
	Seat    string    `yaml:"seat"`
	Request string    `yaml:"request"`
	Finding string    `yaml:"finding,omitempty"`
	Reason  string    `yaml:"reason"`
	At      time.Time `yaml:"at"`
}

// MaxReason is the most bytes of a dismissal's reason.
const MaxReason = 4 << 10

var findingIDRE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
})

// ValidFindingID reports whether id is a safe per-finding identifier (no path traversal).
func ValidFindingID(id string) bool {
	return id != "." && id != ".." && findingIDRE().MatchString(id)
}

var findingLineRE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)^(?:[-*]\s+)?(?:FINDING\s+([A-Za-z0-9._-]{1,64})\s*:|\[(F[A-Za-z0-9._-]{1,63})\]|finding:([A-Za-z0-9._-]{1,64}))`)
})

// Finding is one reader-declared item. Only ID participates in dismissal.
type Finding struct {
	ID       string `json:"id"`
	Blocking bool   `json:"blocking"`
	Path     string `json:"path,omitempty"`
	Line     int    `json:"line,omitempty"`
	Text     string `json:"text,omitempty"`
}

var findingLocation = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^([^\s:]+):([1-9][0-9]*):?(?:\s+|$)`)
})

// Findings extracts unique structured findings from a reader's FAIL verdict body in
// order of appearance. Supported line prefixes are:
//   - "FINDING <id>:" (case-insensitive, optional leading "- " or "* ")
//   - "[F<id>]" (optional leading "- " or "* ")
//   - "finding:<id>" (case-insensitive, optional leading "- " or "* ")
func Findings(body string) []Finding {
	var out []Finding
	seen := map[string]bool{}
	re := findingLineRE()
	for _, raw := range strings.Split(body, "\n") {
		line := strings.TrimSpace(raw)
		m := re.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		id := m[1]
		if id == "" {
			id = m[2]
		}
		if id == "" {
			id = m[3]
		}
		if !ValidFindingID(id) || seen[id] {
			continue
		}
		seen[id] = true
		text := strings.TrimSpace(line[len(m[0]):])
		text, nonblocking := strings.CutPrefix(text, "[nonblocking]")
		text = strings.TrimSpace(strings.TrimPrefix(text, "[blocking]"))
		f := Finding{ID: id, Blocking: !nonblocking, Text: text}
		if loc := findingLocation().FindStringSubmatch(text); loc != nil {
			if n, err := strconv.Atoi(loc[2]); err == nil {
				f.Path, f.Line, f.Text = loc[1], n, strings.TrimSpace(text[len(loc[0]):])
			}
		}
		out = append(out, f)
	}
	return out
}

func (d SeatDir) Dismissed() string  { return d.at("dismissed") }
func (d SeatDir) Dismissals() string { return d.at("dismissals") }

func (d SeatDir) FindingDismissed(finding string) string {
	if !ValidFindingID(finding) {
		return ""
	}
	return d.at("dismissals", hex.EncodeToString([]byte(finding))+".yaml")
}

// ReadDismissal reads the seat's whole-reader dismissal; one never written is fs.ErrNotExist.
func (d SeatDir) ReadDismissal() (Dismissal, error) {
	p := d.Dismissed()
	data, err := d.task().ReadFile(p, 2*MaxReason)
	if err != nil {
		return Dismissal{}, err
	}
	var x Dismissal
	if err := store.DecodeYAML(data, &x); err != nil {
		return Dismissal{}, &store.ParseError{Path: p, Err: err}
	}
	return x, nil
}

// WriteDismissal writes x once; a second is fs.ErrExist.
func (d SeatDir) WriteDismissal(x Dismissal) error {
	data, err := yaml.Marshal(x)
	if err != nil {
		return err
	}
	return d.task().WriteFileExcl(d.Dismissed(), data, 0o600)
}

// ReadFindingDismissal reads the per-finding dismissal for finding; one never written is fs.ErrNotExist.
func (d SeatDir) ReadFindingDismissal(finding string) (Dismissal, error) {
	p := d.FindingDismissed(finding)
	if p == "" {
		return Dismissal{}, fmt.Errorf("invalid finding id %q", finding)
	}
	data, err := d.task().ReadFile(p, 2*MaxReason)
	if err != nil {
		return Dismissal{}, err
	}
	var x Dismissal
	if err := store.DecodeYAML(data, &x); err != nil {
		return Dismissal{}, &store.ParseError{Path: p, Err: err}
	}
	return x, nil
}

// ReadDismissals reads all per-finding dismissals for the seat in filename order.
func (d SeatDir) ReadDismissals() ([]Dismissal, error) {
	ents, err := d.task().readDir(d.Dismissals())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Dismissal
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		raw, err := hex.DecodeString(strings.TrimSuffix(e.Name(), ".yaml"))
		if err != nil || !ValidFindingID(string(raw)) {
			continue
		}
		x, err := d.ReadFindingDismissal(string(raw))
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, nil
}

// WriteFindingDismissal writes a per-finding dismissal once; a second is fs.ErrExist.
func (d SeatDir) WriteFindingDismissal(finding string, x Dismissal) error {
	p := d.FindingDismissed(finding)
	if p == "" {
		return fmt.Errorf("invalid finding id %q", finding)
	}
	x.Finding = finding
	if err := d.task().Mkdir(filepath.Dir(p)); err != nil {
		return err
	}
	data, err := yaml.Marshal(x)
	if err != nil {
		return err
	}
	return d.task().WriteFileExcl(p, data, 0o600)
}
