package pane

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type State int

const (
	Unknown State = iota
	Alive
	Dead
)

type Ident struct {
	PID     int
	Start   time.Time
	Program string
}

// Host is a pane host. A seat's pane is the pane tagged tag whose process has id's pid: herdr
// can hold another pane under the same tag, as after its server restarts, and that pane is
// never the seat's. When none matches, the seat has no pane (ErrGone). Before the seat wrote
// its ident, id is the pid Spawn returned. tmux keeps one pane per tag and ignores id; a lead's
// tag names its pane alone, and its id is the zero Ident.
type Host interface {
	// Spawn runs argv in a new pane tagged tag and returns the pid of the pane's process, which
	// the seat keeps through its exec. tmux appends the pane's output to the file transcript;
	// herdr keeps none.
	Spawn(tag, cwd, transcript string, argv []string) (int, error)
	PanePID(tag string, id Ident) (int, error)
	Alive(tag string, id Ident) State
	// Read returns up to lines of the pane's scrollback, then its screen (§5 Screens).
	Read(tag string, id Ident, lines int) (Screen, error)
	Ring(tag string, id Ident) error
	Notify(tag, text string) error
	// Report shows a seat's summary and progress beside its pane, and ReportNeeds how many
	// seats need the Human beside munsu's workspace; "" clears one. Only herdr has a sidebar.
	Report(tag string, id Ident, summary, progress string) error
	ReportNeeds(text string) error
	Kill(tag string, id Ident) error
	// TTY is the terminal of a lead's pane, as ps names it.
	TTY(tag string) (string, error)
	// LeadRead reads a lead's pane for §6 Ring guards, and LeadRing types the doorbell into it
	// in one host call that refuses before any byte when the pane is not as that read found it.
	LeadRead(tag string) (LeadScreen, error)
	LeadRing(tag string, s LeadScreen) error
	Attach(tag string, id Ident) error
	// AttachCmd is the shell line that does what Attach does.
	AttachCmd(tag string, id Ident) (string, error)
	Adopt() (tag string, err error)
}

// Screen is a pane read without its trailing blank lines: scrollback, then the visible screen,
// whose line count is Visible.
type Screen struct {
	Lines   []string
	Visible int
}

// Shown is the visible screen, the only part markers match (§5 Screens).
func (s Screen) Shown() []string { return s.Lines[len(s.Lines)-s.Visible:] }

// LeadScreen is one read of a lead's pane: its visible lines, with SGR on tmux, and the cursor's
// row in them, -1 where the host shows none. Held is why keys would not reach its composer now,
// as the host shows it; Agent is the harness herdr recognizes in it; Input is the latest key a
// client viewing it sent, zero where the host shows none.
type LeadScreen struct {
	Lines  []string
	Cursor int
	Held   string
	Agent  string
	Input  time.Time
	guard  string
	paneID string
}

// ErrHeld is LeadRing finding the pane changed since its read: nothing was typed.
var ErrHeld = errors.New("the lead's pane changed since it was read; nothing typed")

// JoinedReader is implemented by a host that can read a pane's screen with its wrapped lines
// joined, as the program printed them. Read keeps the lines as drawn, which screen matching
// relies on.
type JoinedReader interface {
	ReadJoined(tag string, id Ident, lines int) ([]string, error)
}

// HuskLister is implemented by a host that can hold panes under a seat's tag whose process is
// not the seat's: herdr (§8 herdr restart says how). Husks lists them, each as the shell line
// that focuses it, so munsu can report them; it never touches them.
type HuskLister interface {
	Husks(tag string, id Ident) ([]string, error)
}

// TerminalAttacher is implemented by a host whose Attach hands the caller's terminal over, so
// it needs stdin and stdout to be terminals. herdr's Attach focuses the seat's tab through its
// own CLI and does not implement it.
type TerminalAttacher interface{ AttachHandsOverTerminal() }

// Doorbell is the only line munsu types into a running pane (§6).
const Doorbell = ": munsu message waiting, run munsu inbox"

var (
	ErrMismatch  = errors.New("process identity does not match the recorded seat; not signalled")
	ErrNoProcess = errors.New("no such process")
	ErrNoPane    = errors.New("not running in a pane of this host")
	ErrGone      = errors.New("pane not found")
	errBadTag    = errors.New("empty or malformed pane tag")
)

const leadPrefix = "lead:"

// runner runs args[0] with args[1:]. With tty it hands over the terminal and returns no output.
type runner func(tty bool, args ...string) ([]byte, error)

type deps struct {
	run   runner
	probe func(pid int) (Ident, error)
	env   func(string) string
}

// ErrNotInstalled matches the error for a pane host whose binary is not on PATH.
var ErrNotInstalled = errors.New("pane host not installed")

// NotInstalled is the error for pane host name whose binary is not on PATH.
type NotInstalled string

func (n NotInstalled) Error() string {
	return "pane host " + string(n) + " is not installed; install it"
}

func (NotInstalled) Is(target error) bool { return target == ErrNotInstalled }

// New opens host name. home is the munsu home, which holds the tmux seat server's socket and
// herdr's workspace record.
func New(name, home string) (Host, error) {
	if name != "tmux" && name != "herdr" {
		return nil, fmt.Errorf("unknown pane host %q; use tmux or herdr", name)
	}
	bin, err := exec.LookPath(name)
	if errors.Is(err, exec.ErrNotFound) {
		return nil, NotInstalled(name)
	}
	if err != nil {
		return nil, fmt.Errorf("pane host %s: %w", name, err)
	}
	d := deps{execRun(callWait), Probe, os.Getenv}
	if name == "tmux" {
		sock := filepath.Join(home, "tmux.sock")
		// sun_path holds the path and its terminating NUL.
		if len(sock) > len(syscall.RawSockaddrUnix{}.Path)-1 {
			return nil, errors.New("home path too long for a tmux socket; use a shorter home")
		}
		return &tmux{d, bin, sock}, nil
	}
	return &herdr{d, filepath.Join(home, "herdr.yaml")}, nil
}

func Detect() string {
	if _, err := exec.LookPath("herdr"); err == nil {
		return "herdr"
	}
	return "tmux"
}

// callWait bounds every host call but the terminal hand-over (§8).
const callWait = 10 * time.Second

// execRun is the runner whose host calls answer within wait.
func execRun(wait time.Duration) runner {
	return func(tty bool, args ...string) ([]byte, error) {
		if tty {
			c := exec.Command(args[0], args[1:]...)
			c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
			for _, kv := range os.Environ() {
				if !strings.HasPrefix(kv, "TMUX=") {
					c.Env = append(c.Env, kv)
				}
			}
			return nil, c.Run()
		}
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		c := exec.CommandContext(ctx, args[0], args[1:]...)
		c.WaitDelay = time.Second
		var stderr bytes.Buffer
		c.Stderr = &stderr
		out, err := c.Output()
		if ctx.Err() != nil {
			return out, fmt.Errorf("%s did not answer within %s", strings.Join(args[:min(4, len(args))], " "), wait)
		}
		if err != nil {
			return out, fmt.Errorf("%s: %w: %s", strings.Join(args[:min(2, len(args))], " "), err, bytes.TrimSpace(stderr.Bytes()))
		}
		return out, nil
	}
}

// Probe reads pid's start time and command line. ps reports the start time to the second,
// the same source exec-seat records in ident before it execs.
func Probe(pid int) (Ident, error) {
	c := exec.Command("ps", "-ww", "-o", "lstart=,command=", "-p", strconv.Itoa(pid))
	c.Env = append(os.Environ(), "LC_ALL=C")
	out, err := c.Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		stderr := bytes.TrimSpace(ee.Stderr)
		if ee.ExitCode() == 1 && len(bytes.TrimSpace(out)) == 0 && len(stderr) == 0 {
			return Ident{}, ErrNoProcess
		}
		return Ident{}, fmt.Errorf("read process table: %w: %s", err, stderr)
	}
	if err != nil {
		return Ident{}, fmt.Errorf("read process table: %w", err)
	}
	return parsePS(pid, out)
}

// Proc is one process table row: the process's identity, with its command name as Program,
// and its process group.
type Proc struct {
	Ident
	PGID int
}

// Procs reads every process's pid, process group, start time and command name, never its
// arguments.
func Procs() (map[int]Proc, error) {
	c := exec.Command("ps", "-A", "-ww", "-o", "pid=,pgid=,lstart=,comm=")
	c.Env = append(os.Environ(), "LC_ALL=C")
	out, err := c.Output()
	if err != nil {
		return nil, fmt.Errorf("read process table: %w", err)
	}
	ps := map[int]Proc{}
	for l := range strings.Lines(string(out)) {
		f := strings.Fields(l)
		if len(f) < 3 {
			continue
		}
		pid, perr := strconv.Atoi(f[0])
		pgid, gerr := strconv.Atoi(f[1])
		id, ierr := parsePS(pid, []byte(strings.Join(f[2:], " ")))
		if perr == nil && gerr == nil && ierr == nil {
			ps[pid] = Proc{id, pgid}
		}
	}
	return ps, nil
}

// Ancestor is one ancestor process: its pid, its controlling terminal ("" for none) and its
// command line.
type Ancestor struct {
	PID     int
	TTY     string
	Command string
}

// Ancestry lists this process's ancestors, nearest first, from one read of the process table.
func Ancestry() ([]Ancestor, error) {
	c := exec.Command("ps", "-A", "-ww", "-o", "pid=,ppid=,tty=,command=")
	c.Env = append(os.Environ(), "LC_ALL=C")
	out, err := c.Output()
	if err != nil {
		return nil, fmt.Errorf("read process table: %w", err)
	}
	return ancestry(os.Getppid(), out), nil
}

func ancestry(pid int, out []byte) []Ancestor {
	type proc struct {
		ppid int
		Ancestor
	}
	procs := map[int]proc{}
	for l := range strings.Lines(string(out)) {
		f := strings.Fields(l)
		if len(f) < 4 {
			continue
		}
		p, err := strconv.Atoi(f[0])
		pp, perr := strconv.Atoi(f[1])
		if err == nil && perr == nil {
			procs[p] = proc{pp, Ancestor{p, TTYName(f[2]), strings.Join(f[3:], " ")}}
		}
	}
	var as []Ancestor
	for seen := map[int]bool{}; !seen[pid]; {
		p, ok := procs[pid]
		if !ok {
			break
		}
		seen[pid] = true
		as = append(as, p.Ancestor)
		pid = p.ppid
	}
	return as
}

// TTYName is a terminal as ps names it, "" for none: tmux's /dev/ttys003 is ttys003.
func TTYName(s string) string {
	s = strings.TrimPrefix(strings.TrimSpace(s), "/dev/")
	if strings.Trim(s, "?-") == "" {
		return ""
	}
	return s
}

// Term is a process's controlling terminal and whether it is in that terminal's foreground
// process group, so keys typed there reach it.
type Term struct {
	TTY        string
	Foreground bool
}

// TermOf reads pid's terminal and process groups from the process table.
func TermOf(pid int) (Term, error) {
	c := exec.Command("ps", "-o", "tty=,pgid=,tpgid=", "-p", strconv.Itoa(pid))
	c.Env = append(os.Environ(), "LC_ALL=C")
	out, err := c.Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 && len(bytes.TrimSpace(out)) == 0 {
		return Term{}, ErrNoProcess
	}
	if err != nil {
		return Term{}, fmt.Errorf("read process table: %w", err)
	}
	return parseTerm(out)
}

func parseTerm(out []byte) (Term, error) {
	f := strings.Fields(string(out))
	if len(f) != 3 {
		return Term{}, fmt.Errorf("read process table: unexpected ps output %q", out)
	}
	pg, err := strconv.Atoi(f[1])
	tp, terr := strconv.Atoi(f[2])
	if err != nil || terr != nil {
		return Term{}, fmt.Errorf("read process table: unexpected ps output %q", out)
	}
	return Term{TTYName(f[0]), pg > 0 && pg == tp}, nil
}

func parsePS(pid int, out []byte) (Ident, error) {
	f := strings.Fields(string(out))
	if len(f) < 6 {
		return Ident{}, fmt.Errorf("read process table: unexpected ps output %q", out)
	}
	t, err := time.ParseInLocation("Mon Jan 2 15:04:05 2006", strings.Join(f[:5], " "), time.Local)
	if err != nil {
		return Ident{}, fmt.Errorf("read process table: %w", err)
	}
	return Ident{PID: pid, Start: t, Program: strings.Join(f[5:], " ")}, nil
}

// SameProgram matches the recorded program against the first command token, or the second
// when an interpreter runs a script (node <script>).
func SameProgram(command, recorded string) bool {
	name := filepath.Base(recorded)
	tok := strings.Fields(command)
	return len(tok) > 0 && (filepath.Base(tok[0]) == name || (len(tok) > 1 && filepath.Base(tok[1]) == name))
}

// check compares the pane's pid and the live process with the recorded ident (§5).
func check(panePID int, err error, id Ident, probe func(int) (Ident, error)) State {
	if errors.Is(err, ErrGone) {
		return Dead
	}
	if err != nil {
		return Unknown
	}
	if panePID != id.PID {
		return Dead
	}
	return Running(id, probe)
}

// Running reads the process id records: Dead when it is gone or another process, Unknown
// when the process table cannot be read.
func Running(id Ident, probe func(int) (Ident, error)) State {
	now, s := Now(id, probe)
	if s == Alive && now.Program != id.Program {
		return Dead
	}
	return s
}

// Now reads the process id records, with the ident that proves it now: id while it runs id's
// program, else, while its pid keeps id's start time as another program, as after an exec, id
// with that program, its command's first token, or its second when an interpreter runs a script.
// Only a command that ends the seat takes the second, and only through its pane (§5 Process
// identity).
func Now(id Ident, probe func(int) (Ident, error)) (Ident, State) {
	got, err := probe(id.PID)
	tok := strings.Fields(got.Program)
	switch {
	case errors.Is(err, ErrNoProcess):
		return id, Dead
	case err != nil:
		return id, Unknown
	case !got.Start.Equal(id.Start) || len(tok) == 0:
		return id, Dead
	case SameProgram(got.Program, id.Program):
		return id, Alive
	}
	if len(tok) > 1 && strings.Contains(tok[1], "/") && !strings.HasPrefix(tok[1], "-") {
		tok = tok[1:]
	}
	return Ident{PID: id.PID, Start: id.Start, Program: filepath.Base(tok[0])}, Alive
}

// Replaced says, for a process id records that is still running, by pid and start time, but
// as another program, as after an exec: "pid N now runs X, not Y". It is "" otherwise.
func Replaced(id Ident, probe func(int) (Ident, error)) string {
	now, s := Now(id, probe)
	if s != Alive || now.Program == id.Program {
		return ""
	}
	return fmt.Sprintf("pid %d now runs %s, not %s", id.PID, now.Program, filepath.Base(id.Program))
}

// killable gates Kill after a successful resolve: only a verified process may be closed.
func killable(panePID int, id Ident, probe func(int) (Ident, error)) error {
	switch check(panePID, nil, id, probe) {
	case Alive:
		return nil
	case Unknown:
		return errors.New("cannot read the seat process; not signalled")
	}
	return ErrMismatch
}

func shellLine(cmds [][]string, err error) (string, error) {
	var l []string
	for _, c := range cmds {
		l = append(l, shellJoin(c))
	}
	return strings.Join(l, " && "), err
}

func screenLines(text string) []string {
	return strings.Split(strings.TrimRight(text, "\n "), "\n")
}

// split reads text, rows each ending in a newline whose last height rows are the visible
// screen. A trimmed trailing blank row is a visible one, so trimming never moves scrollback
// into the visible part.
func split(text string, height int) Screen {
	l := screenLines(text)
	return Screen{l, min(len(l), max(0, height-(strings.Count(text, "\n")-len(l))))}
}

func randHex() string {
	b := make([]byte, 4)
	rand.Read(b)
	return hex.EncodeToString(b)
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_./=:@%+-]+$`)

func shellJoin(argv []string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		if plainWord.MatchString(a) {
			q[i] = a
		} else {
			q[i] = quote(a)
		}
	}
	return strings.Join(q, " ")
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
