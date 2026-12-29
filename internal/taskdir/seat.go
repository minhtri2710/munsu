package taskdir

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/worktree"
)

const Lead = "lead"

const RolePattern = `[a-z][a-z0-9]{0,15}`

var nameRE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^(` + RolePattern + `)-([1-9][0-9]*)(?:\.r([1-9][0-9]*))?$`)
})

// Name is a seat name: <role>-<index>, with .r<round> for a reader. Round is 0 for a writer or
// access none seat.
type Name struct {
	Role         string
	Index, Round int
}

// ParseName parses a seat name; the lead's is none. An index or round too large for an int
// reads as the largest.
func ParseName(s string) (Name, bool) {
	m := nameRE().FindStringSubmatch(s)
	if m == nil {
		return Name{}, false
	}
	n := Name{Role: m[1]}
	n.Index, _ = strconv.Atoi(m[2])
	if m[3] != "" {
		n.Round, _ = strconv.Atoi(m[3])
	}
	return n, true
}

func (n Name) String() string {
	if n.Round > 0 {
		return fmt.Sprintf("%s-%d.r%d", n.Role, n.Index, n.Round)
	}
	return fmt.Sprintf("%s-%d", n.Role, n.Index)
}

// SeatDir is a seat's dir, seats/<seat>; each method is the path of one file or dir in it.
type SeatDir string

func (d SeatDir) at(elem ...string) string {
	return filepath.Join(append([]string{string(d)}, elem...)...)
}

// task is the task dir that holds d, which is two dirs below it.
func (d SeatDir) task() Dir { return Dir(filepath.Dir(filepath.Dir(string(d)))) }

// lead is whether d is the lead's, which keeps its ack and outbox outside rw/.
func (d SeatDir) lead() bool { return filepath.Base(string(d)) == Lead }

func (d SeatDir) SeatYAML() string   { return d.at("seat.yaml") }
func (d SeatDir) Cut() string        { return d.at("rewind.jsonl") }
func (d SeatDir) Ident() string      { return d.at("ident") }
func (d SeatDir) Hold() string       { return d.at("hold") }
func (d SeatDir) Held() string       { return d.at("held") }
func (d SeatDir) Released() string   { return d.at("released") }
func (d SeatDir) Exit() string       { return d.at("exit") }
func (d SeatDir) Last() string       { return d.at("last.txt") }
func (d SeatDir) Screen() string     { return d.at("screen.txt") }
func (d SeatDir) Transcript() string { return d.at("transcript") }
func (d SeatDir) Brief() string      { return d.at("brief.md") }
func (d SeatDir) Work() string       { return d.at("work") }
func (d SeatDir) Cfg() string        { return d.at("cfg") }
func (d SeatDir) GitConfig() string  { return d.at("gitconfig") }
func (d SeatDir) Inbox() string      { return d.at("inbox") }
func (d SeatDir) Handin() string     { return d.at("handin") }
func (d SeatDir) Req() string        { return d.at("req") }
func (d SeatDir) Retry() string      { return d.at("retry") }
func (d SeatDir) Files() string      { return d.at("files") }
func (d SeatDir) Verdict() string    { return d.at("verdict") }

// HeadlessOut is a headless seat's run's output, the one source of its result: its stdout, or
// for an ACP run the line its client writes once the turn ends.
func (d SeatDir) HeadlessOut() string { return d.at("headless.out") }

// HeadlessErr is a headless seat's run's stderr, diagnostics that never count as its result.
func (d SeatDir) HeadlessErr() string { return d.at("headless.err") }

// Body is files/<req>.md, the body of the seat's hand-in or verdict req.
func (d SeatDir) Body(req string) string { return d.at("files", req+".md") }

func (d SeatDir) Rung() string { return d.at("rung") }

// Interrupted is interrupted, the hook state line munsu's interrupt ended; see MarkInterrupted.
func (d SeatDir) Interrupted() string { return d.at("interrupted") }
func (d SeatDir) Busy() string        { return d.at("rw", "busy") }

// TurnEnd is rw/busy.end, which a hook touches as it reports a turn's end: the next turn's line
// takes the place of the end in rw/busy, and a turn may write its own line more than once.
func (d SeatDir) TurnEnd() string { return d.Busy() + ".end" }
func (d SeatDir) Done() string    { return d.at("rw", "done") }
func (d SeatDir) Status() string  { return d.at("rw", "status") }

// AnsweredHandin is answered/handin, where the watcher keeps the seat's answered hand-ins.
func (d SeatDir) AnsweredHandin() string { return d.at("answered", "handin") }

// AnsweredReq is answered/req, where the watcher keeps the seat's answered requests.
func (d SeatDir) AnsweredReq() string { return d.at("answered", "req") }

// ReqIn is rw/req, where the seat's munsu writes its requests.
func (d SeatDir) ReqIn() string { return d.at("rw", "req") }

func (d SeatDir) Ack() string {
	if d.lead() {
		return d.at("ack")
	}
	return d.at("rw", "ack")
}

// Again is rw/again, which names the messages the seat read in a turn that never ended: each was
// made unread again, and reads as maybe handled already.
func (d SeatDir) Again() string { return d.at("rw", "again") }

func (d SeatDir) Outbox() string {
	if d.lead() {
		return d.at("outbox")
	}
	return d.at("rw", "outbox")
}

// Seat is the watcher-owned seats/<s>/seat.yaml.
type Seat struct {
	Role      string        `yaml:"role"`
	Harness   string        `yaml:"harness"`
	Provider  string        `yaml:"provider,omitempty"`
	Tree      worktree.Tree `yaml:"tree,omitempty"`
	Branch    string        `yaml:"branch,omitempty"`
	Session   string        `yaml:"session"`
	Resume    bool          `yaml:"resume"`
	Prompt    string        `yaml:"prompt"`
	Gen       int           `yaml:"gen"`
	Tmp       string        `yaml:"tmp"`
	Attention string        `yaml:"attention,omitempty"`
	// AttentionAt is when Attention was set: it keys the code's notice, and only progress after
	// it clears the code.
	AttentionAt time.Time `yaml:"attention_at,omitempty"`
	// AttentionHash is the sha256, in hex, of the visible screen Attention was set on; a
	// needs_input flag clears by screen only on screens that differ from it.
	AttentionHash string `yaml:"attention_hash,omitempty"`
	Retired       bool   `yaml:"retired,omitempty"`
	// Request is the uuid of the seat request that spawned it.
	Request string `yaml:"request,omitempty"`
	// Ran is whether Session has run: a spawn saw its ident, which it then deletes, so a spawn
	// that fails before the next ident still resumes it.
	Ran bool `yaml:"ran,omitempty"`
	// Usage is what every collected run of a headless seat spent, each generation's once.
	Usage *Usage `yaml:"usage,omitempty"`
	// Collected is the last generation whose headless run is counted in Usage, whether or not
	// it gave the seat's verdict.
	Collected int `yaml:"collected,omitempty"`
	// Collecting is set while generation Gen's collect has not yet counted it: its
	// headless.completed event, if one was appended, lies past byte Offset of the journal.
	Collecting *Collecting `yaml:"collecting,omitempty"`
	// Failure is the failed turn the harness reported at the end of headless generation
	// Failure.Gen, set by its collect, so it is the seat's only while Gen is.
	Failure *Failure `yaml:"failure,omitempty"`
	// Launch records a pre-launch intent or uncertain launch outcome for generation Gen, so a
	// crash between persisting intent and writing ident still fails closed on spend and recovery.
	Launch *Launch `yaml:"launch,omitempty"`
	// Adopted is where munsu adopt took Session from, while the seat resumes it.
	Adopted *Adopted `yaml:"adopted,omitempty"`
	// Fork is the seat munsu fork made this one from.
	Fork *Fork `yaml:"fork,omitempty"`
	// Rewinds are the seat's rewinds, oldest first.
	Rewinds []Rewind `yaml:"rewinds,omitempty"`
}

// Failure is a failed turn: its harness.RunFailed class, and Text, the harness's or provider's
// words, stripped, redacted and cut.
type Failure struct {
	Gen   int    `yaml:"gen"`
	Class string `yaml:"class"`
	Text  string `yaml:"text"`
}

// Failed is the failure of the seat's own generation, or nil.
func (s *Seat) Failed() *Failure {
	if s.Failure != nil && s.Failure.Gen == s.Gen {
		return s.Failure
	}
	return nil
}

// Rewind is one munsu rewind: the seat went from conversation From to Session, a copy of it that
// ends at entry Point. From is left as it was.
type Rewind struct {
	From    string    `yaml:"from"`
	Session string    `yaml:"session"`
	Point   string    `yaml:"point"`
	At      time.Time `yaml:"at"`
	// Conversation is where the copy stands: one of the Fork constants. A pending one is a copy
	// the harness has yet to make from the seat dir's cut file.
	Conversation string `yaml:"conversation"`
	// Gen is the first generation that started on the copy, 0 before one has.
	Gen int `yaml:"gen,omitempty"`
}

// LastRewind is the seat's latest rewind, or nil.
func (s *Seat) LastRewind() *Rewind {
	if len(s.Rewinds) == 0 {
		return nil
	}
	return &s.Rewinds[len(s.Rewinds)-1]
}

// Rewound is the latest rewind while the seat takes its copy and no launch on it has started,
// which the launch is told of, or nil.
func (s *Seat) Rewound() *Rewind {
	if r := s.LastRewind(); r != nil && r.Session == s.Session && (r.Conversation == ForkPending || r.Gen == 0 && s.Resume) {
		return r
	}
	return nil
}

// Rewinding is the latest rewind while its copy is not yet made, or nil.
func (s *Seat) Rewinding() *Rewind {
	if r := s.LastRewind(); r != nil && r.Conversation == ForkPending {
		return r
	}
	return nil
}

// Fork is the source of a forked seat: the run, seat and generation, the conversation its own
// starts as a copy of, with the harness and dir that hold it, and the commit its branch starts at.
type Fork struct {
	Task    string `yaml:"task"`
	UUID    string `yaml:"uuid"`
	Seat    string `yaml:"seat"`
	Gen     int    `yaml:"gen"`
	Harness string `yaml:"harness"`
	Session string `yaml:"session"`
	Cwd     string `yaml:"cwd"`
	Tip     string `yaml:"tip"`
	// Conversation is where the copy stands: one of the Fork constants.
	Conversation string `yaml:"conversation"`
}

const (
	// ForkPending is a copy no spawn has found in the harness's store yet, so the next forks again.
	ForkPending = "pending"
	ForkCopied  = "copied"
	// ForkDropped is a seat that took another conversation before the copy was made.
	ForkDropped = "dropped"
)

// Forking reports whether the seat's next conversation is a copy of its fork's source.
func (s *Seat) Forking() bool { return s.Fork != nil && s.Fork.Conversation == ForkPending }

// From names the seat f was forked from.
func (f *Fork) From() string { return f.Task + "/" + f.Seat }

// Adopted is the pane, one munsu did not launch, whose conversation a seat took over, and when.
type Adopted struct {
	Pane string    `yaml:"pane"`
	At   time.Time `yaml:"at"`
}

// Note is the provenance a resume report shows.
func (a *Adopted) Note() string {
	return "adopted from " + a.Pane + " at " + a.At.UTC().Format(time.RFC3339)
}

const (
	LaunchPending   = "launching"
	LaunchUncertain = "uncertain"
)

type Launch struct {
	Gen   int        `yaml:"gen"`
	At    time.Time  `yaml:"at"`
	Owner proc.Ident `yaml:"owner"`
	State string     `yaml:"state"`
}

type Collecting struct {
	Gen    int   `yaml:"gen"`
	Offset int64 `yaml:"offset"`
}

// Usage is what headless runs spent: Runs collected runs, of which TokensIncomplete did not
// report their tokens whole and CostIncomplete their cost, so the sums hold only what those
// reported; Uncollected, never stored, counts runs started and not yet collected, whose spend is
// unknown. A usage with any of the three is incomplete, its sums a floor. A sum that would pass
// its type's largest value stays there and counts as incomplete.
type Usage struct {
	InputTokens      int64   `yaml:"input_tokens" json:"input_tokens"`
	OutputTokens     int64   `yaml:"output_tokens" json:"output_tokens"`
	CostUSD          float64 `yaml:"cost_usd" json:"cost_usd"`
	Runs             int     `yaml:"runs" json:"runs"`
	TokensIncomplete int     `yaml:"tokens_incomplete,omitempty" json:"tokens_incomplete,omitempty"`
	CostIncomplete   int     `yaml:"cost_incomplete,omitempty" json:"cost_incomplete,omitempty"`
	Uncollected      int     `yaml:"-" json:"uncollected,omitempty"`
}

// Incomplete reports whether u's sums leave out spend.
func (u Usage) Incomplete() bool { return u.TokensIncomplete+u.CostIncomplete+u.Uncollected > 0 }

// Add is u with v's spend and runs added.
func (u Usage) Add(v Usage) Usage {
	s := Usage{Runs: u.Runs + v.Runs, TokensIncomplete: u.TokensIncomplete + v.TokensIncomplete, CostIncomplete: u.CostIncomplete + v.CostIncomplete,
		Uncollected: u.Uncollected + v.Uncollected}
	var over bool
	if s.InputTokens, over = addCount(u.InputTokens, v.InputTokens); over {
		s.TokensIncomplete = max(s.TokensIncomplete, 1)
	}
	if s.OutputTokens, over = addCount(u.OutputTokens, v.OutputTokens); over {
		s.TokensIncomplete = max(s.TokensIncomplete, 1)
	}
	if s.CostUSD = u.CostUSD + v.CostUSD; math.IsInf(s.CostUSD, 0) {
		s.CostUSD, s.CostIncomplete = math.MaxFloat64, max(s.CostIncomplete, 1)
	}
	return s
}

// addCount is a+b, both 0 or more, or math.MaxInt64 and over when that is less.
func addCount(a, b int64) (int64, bool) {
	if b > math.MaxInt64-a {
		return math.MaxInt64, true
	}
	return a + b, false
}

// Check is why u cannot be a stored usage: a negative count or a cost that is negative or not
// finite.
func (u Usage) Check() error {
	if u.InputTokens < 0 || u.OutputTokens < 0 || u.Runs < 0 || u.TokensIncomplete < 0 || u.CostIncomplete < 0 ||
		u.CostUSD < 0 || math.IsNaN(u.CostUSD) || math.IsInf(u.CostUSD, 0) {
		return fmt.Errorf("usage %+v holds a negative or non-finite number", u)
	}
	return nil
}

// Sum adds up us, nil ones left out; nil when all are.
func Sum(us ...*Usage) *Usage {
	var sum *Usage
	for _, u := range us {
		if u != nil {
			s := *u
			if sum != nil {
				s = sum.Add(*u)
			}
			sum = &s
		}
	}
	return sum
}

// Spent is what seat s spent, the one reading of it that seat, round, task, ls and a budget
// share: its collected runs, and its run not yet collected, when it is headless and either ran
// (an ident of its generation on disk) or has a Launch record for its generation, past Collected.
// nil for none.
func (s *Seat) Spent(headless, ran bool) *Usage {
	if headless && s.Launch != nil && s.Launch.Gen == s.Gen && s.Collected < s.Gen {
		ran = true
	}
	if !headless || !ran || s.Collected >= s.Gen {
		return Sum(s.Usage)
	}
	return Sum(s.Usage, &Usage{Uncollected: 1})
}

func (s *Seat) ClearLaunch() { s.Launch = nil }

func (s *Seat) HasUncertainLaunch() bool {
	return s.Launch != nil && s.Launch.Gen == s.Gen && s.Launch.State == LaunchUncertain
}

func (s *Seat) Caps() worktree.Caps { return worktree.CapsOf(s.Provider) }

// SetAttention flags the seat with attention code, set at at on the screen whose hash is hash.
func (s *Seat) SetAttention(code string, at time.Time, hash string) {
	s.Attention, s.AttentionAt, s.AttentionHash = code, at, hash
}

func (s *Seat) ClearAttention() { s.SetAttention("", time.Time{}, "") }

// Seat reads d's seat.yaml; on an error the seat holds what decoded.
func (d SeatDir) Seat() (*Seat, error) {
	s := &Seat{}
	err := d.task().readYAML(d.SeatYAML(), 1<<20, s)
	if err == nil && s.Usage != nil {
		if uerr := s.Usage.Check(); uerr != nil {
			err = &store.ParseError{Path: d.SeatYAML(), Err: uerr}
		}
	}
	return s, err
}

func (d SeatDir) ReadIdent() (proc.Ident, error) {
	var id proc.Ident
	return id, d.task().readYAML(d.Ident(), 1<<20, &id)
}

// ReadSeat reads d's seat.yaml, then its ident, and nothing more: the watcher's read on each
// tick.
func (d SeatDir) ReadSeat() (*Seat, proc.Ident, error) {
	st, err := d.Seat()
	id := proc.Ident{}
	if err == nil {
		id, err = d.ReadIdent()
	}
	return st, id, err
}

// SeatState is what ls and attach read of a seat's dir. Each Err is its read's error, a missing
// file's included, so the caller decides; Hold and Done are whether hold and rw/done exist.
// Status is ReadStatus's, which reads a status that does not parse as none.
type SeatState struct {
	Seat     Seat
	SeatErr  error
	Ident    proc.Ident
	IdentErr error
	Hold     bool
	HoldErr  error
	Held     int
	HeldErr  error
	Busy     []byte
	BusyErr  error
	Done     bool
	DoneErr  error
	Status   SeatStatus
	Last     time.Time
	LastErr  error
}

func (d SeatDir) Read() SeatState {
	var s SeatState
	task := d.task()
	st, err := d.Seat()
	s.Seat, s.SeatErr = *st, err
	s.Ident, s.IdentErr = d.ReadIdent()
	_, s.HoldErr = task.lstat(d.Hold())
	held, err := task.readDir(d.Held())
	s.Held, s.HeldErr = len(held), err
	s.Busy, s.BusyErr = d.ReadBusy()
	_, s.DoneErr = task.lstat(d.Done())
	s.Hold, s.Done = s.HoldErr == nil, s.DoneErr == nil
	s.Status = d.ReadStatus()
	if fi, err := task.stat(d.Last()); err == nil {
		s.Last = fi.ModTime()
	} else {
		s.LastErr = err
	}
	return s
}

// BusyCap is the most of rw/busy a read takes.
const BusyCap = 256

// ReadBusy reads the rw/busy in d, which a harness hook writes, as BusyLine does.
func (d SeatDir) ReadBusy() ([]byte, error) {
	data, _, err := d.BusyLine()
	return data, err
}

// BusyLine is the hook state line of d and when the hook wrote it. A line MarkInterrupted marked
// reads as idle until the hook writes again, as a harness may run no hook on an interrupt. With
// no readable mark of exactly this line and time, it is rw/busy as it stands.
func (d SeatDir) BusyLine() ([]byte, time.Time, error) {
	data, at, err := d.HookLine()
	if err != nil {
		return data, at, err
	}
	if mark, merr := d.task().readNoFollow(d.Interrupted(), BusyCap+32); merr == nil && !at.IsZero() && bytes.Equal(mark, interruptMark(data, at)) {
		gen, _, _ := bytes.Cut(data, []byte(" "))
		return append(slices.Clone(gen), " state=idle\n"...), at, nil
	}
	return data, at, nil
}

// HookLine is rw/busy as the hook wrote it, and when, both of the one file it opens. A file
// written while it is read gives the zero time, which no mark matches.
func (d SeatDir) HookLine() ([]byte, time.Time, error) {
	f, err := d.task().openRegular(d.Busy())
	if err != nil {
		return nil, time.Time{}, err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		return nil, time.Time{}, err
	}
	data, err := readBounded(f, d.Busy(), BusyCap)
	if err != nil {
		return nil, time.Time{}, err
	}
	after, err := f.Stat()
	if err != nil {
		return nil, time.Time{}, err
	}
	if !after.ModTime().Equal(before.ModTime()) {
		return data, time.Time{}, nil
	}
	return data, before.ModTime(), nil
}

// MarkInterrupted records that the turn of the hook line data, written at, was interrupted. It
// never writes rw/busy, which is the hook's: a later write there, of the same text too, has
// another time and so is read as it stands. It refuses the zero time, which names no one write.
func (d SeatDir) MarkInterrupted(data []byte, at time.Time) error {
	if at.IsZero() {
		return fmt.Errorf("%s changed while it was read", d.Busy())
	}
	return d.task().WriteFile(d.Interrupted(), interruptMark(data, at), 0o600)
}

func interruptMark(data []byte, at time.Time) []byte {
	return append(strconv.AppendInt(nil, at.UnixNano(), 10), append([]byte("\n"), data...)...)
}

const StatusCap = 200

// SeatStatus is rw/status, a seat's own report of its progress (munsu status).
type SeatStatus struct {
	Text    string `yaml:"text,omitempty"`
	Percent *int   `yaml:"percent,omitempty"`
}

// ReadStatus reads the rw/status in d, which the seat may also write by hand.
func (d SeatDir) ReadStatus() SeatStatus {
	var s SeatStatus
	if d.task().readYAML(d.Status(), 1<<10, &s) != nil {
		return SeatStatus{}
	}
	line, _, _ := strings.Cut(esc.Strip(s.Text), "\n")
	s.Text = strings.TrimSpace(strings.ToValidUTF8(line[:min(len(line), StatusCap)], ""))
	if s.Percent != nil && (*s.Percent < 0 || *s.Percent > 100) {
		s.Percent = nil
	}
	return s
}

// PaneGone, ExitedOwn and RunsOther are why a seat stopped: its pane is gone, the host kept it
// after the seat exited, or the seat's process still runs but as another program.
const (
	PaneGone  = "its pane is gone"
	ExitedOwn = "it exited on its own"
	RunsOther = "its process runs another program, not the adapter's command"
)

// ExitWhy is the reason the watcher's first read of d's dead pane kept for generation gen in
// exit, "" before one; err is why exit cannot be read.
func (d SeatDir) ExitWhy(gen int) (string, error) {
	data, err := d.task().readNoFollow(d.Exit(), 256)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	g, why, _ := strings.Cut(strings.TrimSuffix(string(data), "\n"), " ")
	if g != strconv.Itoa(gen) || why != PaneGone && why != ExitedOwn && why != RunsOther {
		return "", nil
	}
	return why, nil
}

func (d SeatDir) KeepExit(gen int, why string) error {
	return d.task().WriteFile(d.Exit(), fmt.Appendf(nil, "%d %s\n", gen, why), 0o600)
}
