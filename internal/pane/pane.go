package pane

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"go.yaml.in/yaml/v3"
)

type State int

const (
	Unknown State = iota
	Alive
	Dead
)

// Ident is a process's identity: its pid, its start and its program. Start is when it started by
// the wall clock, to the second. On Linux, Boot and Ticks are its start: the boot id and the
// clock ticks since that boot, which a step of the wall clock never moves, while Start, read
// against the kernel's btime, moves with every step. Elsewhere Boot is "" and Start is its start.
type Ident struct {
	PID     int
	Start   time.Time
	Boot    string
	Ticks   uint64
	Program string
}

// SameStart says whether id and o started at the same time: by Boot and Ticks on Linux, by Start
// elsewhere.
func (id Ident) SameStart(o Ident) bool {
	return id.Boot == o.Boot && id.Ticks == o.Ticks && (id.Boot != "" || id.Start.Equal(o.Start))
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
	// Read returns up to lines of the pane's scrollback, then its screen.
	Read(tag string, id Ident, lines int) (Screen, error)
	Ring(tag string, id Ident) error
	Notify(tag, text string) error
	// Report shows a seat's summary and progress beside its pane, and ReportNeeds how many
	// seats need the Human beside munsu's workspace; "" clears one. Only herdr has a sidebar.
	Report(tag string, id Ident, summary, progress string) error
	ReportNeeds(text string) error
	Kill(tag string, id Ident) error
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

// Shown is the visible screen, the only part markers match.
func (s Screen) Shown() []string { return s.Lines[len(s.Lines)-s.Visible:] }

// LeadRinger is implemented by a host whose own API reads its lead waiting for input and types a
// whole line; a host without it gives its lead Notify alone. LeadRead holds,
// Held "", only while the host's agent state reads the lead waiting for input; LeadRing types the
// doorbell and Enter as one submission, ErrHeld when it typed nothing.
type LeadRinger interface {
	LeadRead(tag string) (Lead, error)
	LeadRing(tag string, l Lead) error
}

// Lead is one LeadRead of a lead's pane. Held is why it holds, for the log; "" rings once the
// adapter of Agent, the harness the host recognizes in it, proves Lines, its visible screen with
// SGR, empty. pane is the host's own: the pane it read.
type Lead struct {
	Held  string
	Agent string
	Lines []string
	pane  string
}

// ErrHeld is Ring or LeadRing held by the host: the host typed nothing.
var ErrHeld = errors.New("the host typed nothing")

// JoinedReader is implemented by a host that can read a pane's screen with its wrapped lines
// joined, as the program printed them. Read keeps the lines as drawn, which screen matching
// relies on.
type JoinedReader interface {
	ReadJoined(tag string, id Ident, lines int) ([]string, error)
}

// HuskLister is implemented by a host that can hold panes under a seat's tag whose process is
// not the seat's: herdr. Husks lists them, each as the shell line
// that focuses it, so munsu can report them; it never touches them.
type HuskLister interface {
	Husks(tag string, id Ident) ([]string, error)
}

// TerminalAttacher is implemented by a host whose Attach hands the caller's terminal over, so
// it needs stdin and stdout to be terminals. herdr's Attach focuses the seat's tab through its
// own CLI and does not implement it.
type TerminalAttacher interface{ AttachHandsOverTerminal() }

// Doorbell is the only line munsu types into a running pane.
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
	now   func() time.Time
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
// herdr's and rex's ownership records.
func New(name, home string) (Host, error) {
	if name != "tmux" && name != "herdr" && name != "rex" {
		return nil, fmt.Errorf("unknown pane host %q; use tmux, herdr or rex", name)
	}
	bin, err := exec.LookPath(name)
	if errors.Is(err, exec.ErrNotFound) {
		return nil, NotInstalled(name)
	}
	if err != nil {
		return nil, fmt.Errorf("pane host %s: %w", name, err)
	}
	d := deps{execRun(callWait), Probe, os.Getenv, time.Now}
	switch name {
	case "tmux":
		sock := filepath.Join(home, "tmux.sock")
		// sun_path holds the path and its terminating NUL.
		if len(sock) > len(syscall.RawSockaddrUnix{}.Path)-1 {
			return nil, errors.New("home path too long for a tmux socket; use a shorter home")
		}
		return &tmux{d, bin, sock}, nil
	case "rex":
		srv := d.env("REX_SERVER")
		if srv == "" {
			return nil, errors.New("pane host rex needs REX_SERVER, the Rex server its seats run on; run munsu from a Rex terminal")
		}
		return &rex{d, rexRecord(filepath.Join(home, "rex.yaml")), srv}, nil
	}
	return &herdr{d, herdrRecord(filepath.Join(home, "herdr.yaml"))}, nil
}

// record is a host's ownership record: for each server munsu ran seats on, the one place,
// a herdr workspace or a rex session, munsu created there. Only the record proves which place
// is munsu's; a place's "munsu" label is for readers.
type record struct{ path, format, place string }

type ownership struct {
	Format string  `yaml:"format"`
	Owned  []owned `yaml:"owned"`
}

// owned is the place munsu created on the server Server names: HERDR_SOCKET_PATH ("" for
// herdr's default server) or REX_SERVER.
type owned struct {
	Server string `yaml:"server"`
	Place  string `yaml:"place"`
}

func herdrRecord(path string) record { return record{path, "munsu-herdr/1", "herdr workspace"} }
func rexRecord(path string) record   { return record{path, "munsu-rex/1", "rex session"} }

// read reads the record. No record owns nothing. A record that does not parse proves nothing,
// so every seat call fails rather than guess.
func (r record) read() (ownership, error) {
	var o ownership
	data, err := store.ReadNoFollow(r.path, 64<<10)
	if errors.Is(err, fs.ErrNotExist) {
		return ownership{Format: r.format}, nil
	}
	if err == nil {
		err = store.DecodeYAML(data, &o)
	}
	if err == nil && o.Format != r.format {
		err = fmt.Errorf("format %q, want %s", o.Format, r.format)
	}
	seen := map[string]bool{}
	for _, w := range o.Owned {
		if err == nil && (w.Place == "" || seen[w.Server]) {
			err = fmt.Errorf("the entry for server %q is empty or repeated", w.Server)
		}
		seen[w.Server] = true
	}
	if err != nil {
		return o, fmt.Errorf("%s does not say which %s is munsu's: %v; once no munsu seat runs, remove it", r.path, r.place, err)
	}
	return o, nil
}

// lookup returns the place recorded for server, or "" when there is none.
func (r record) lookup(server string) (string, error) {
	o, err := r.read()
	if i := slices.IndexFunc(o.Owned, func(w owned) bool { return w.Server == server }); err == nil && i >= 0 {
		return o.Owned[i].Place, nil
	}
	return "", err
}

// own records place as server's, replacing a gone one.
func (r record) own(server, place string) error {
	o, err := r.read()
	if err != nil {
		return err
	}
	o.Owned = append(slices.DeleteFunc(o.Owned, func(w owned) bool { return w.Server == server }), owned{server, place})
	data, err := yaml.Marshal(o)
	if err == nil {
		err = store.WriteFile(r.path, data, 0o600)
	}
	return err
}

// Detect is the host init picks: rex in a Rex terminal, else herdr when it is installed, else
// tmux.
func Detect() string {
	if os.Getenv("REX_BLOCK") != "" {
		return "rex"
	}
	if _, err := exec.LookPath("herdr"); err == nil {
		return "herdr"
	}
	return "tmux"
}

// callWait bounds every host call but the terminal hand-over.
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

// Probe reads pid's start and command line, the same source exec-seat records in ident before
// it execs: /proc on Linux, ps elsewhere.
func Probe(pid int) (Ident, error) {
	if runtime.GOOS == "linux" {
		return probeProc("/proc", pid)
	}
	return probePS(pid, callWait)
}

// probePS reads pid from ps, which reports the start time to the second. On macOS that is the
// start xnu records once, at fork, which a step of the wall clock never moves. A ps that does not
// answer within wait is an error, as a host call's is.
func probePS(pid int, wait time.Duration) (Ident, error) {
	out, err := readPS(wait, "-ww", "-o", "lstart=,command=", "-p", strconv.Itoa(pid))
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

// Procs reads every process's pid, process group, start and command name, never its
// arguments: /proc on Linux, ps elsewhere.
func Procs() (map[int]Proc, error) {
	if runtime.GOOS == "linux" {
		return procsProc("/proc", readStat)
	}
	return procsPS(callWait)
}

func procsPS(wait time.Duration) (map[int]Proc, error) {
	out, err := readPS(wait, "-A", "-ww", "-o", "pid=,pgid=,lstart=,comm=")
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

// Ancestry lists the commands of this process's ancestors, nearest first, from one read of
// the process table.
func Ancestry() ([]string, error) { return ancestryPS(callWait) }

func ancestryPS(wait time.Duration) ([]string, error) {
	out, err := readPS(wait, "-A", "-ww", "-o", "pid=,ppid=,command=")
	if err != nil {
		return nil, fmt.Errorf("read process table: %w", err)
	}
	return ancestry(os.Getppid(), out), nil
}

// readPS runs ps with args in the C locale. A ps that does not answer within wait is an error,
// as a host call's is.
func readPS(wait time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	c := exec.CommandContext(ctx, "ps", args...)
	c.Env = append(os.Environ(), "LC_ALL=C")
	c.WaitDelay = time.Second
	out, err := c.Output()
	if ctx.Err() != nil {
		return nil, fmt.Errorf("ps did not answer within %s", wait)
	}
	return out, err
}

func ancestry(pid int, out []byte) []string {
	type proc struct {
		ppid int
		cmd  string
	}
	procs := map[int]proc{}
	for l := range strings.Lines(string(out)) {
		f := strings.Fields(l)
		if len(f) < 3 {
			continue
		}
		p, err := strconv.Atoi(f[0])
		pp, perr := strconv.Atoi(f[1])
		if err == nil && perr == nil {
			procs[p] = proc{pp, strings.Join(f[2:], " ")}
		}
	}
	var cmds []string
	for seen := map[int]bool{}; !seen[pid]; {
		p, ok := procs[pid]
		if !ok {
			break
		}
		seen[pid] = true
		cmds = append(cmds, p.cmd)
		pid = p.ppid
	}
	return cmds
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

// check compares the pane's pid and the live process with the recorded ident.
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
// Only a command that ends the seat takes the second, and only through its pane.
func Now(id Ident, probe func(int) (Ident, error)) (Ident, State) {
	got, err := probe(id.PID)
	tok := strings.Fields(got.Program)
	switch {
	case errors.Is(err, ErrNoProcess):
		return id, Dead
	case err != nil:
		return id, Unknown
	case !got.SameStart(id) || len(tok) == 0:
		return id, Dead
	case SameProgram(got.Program, id.Program):
		return id, Alive
	}
	if len(tok) > 1 && strings.Contains(tok[1], "/") && !strings.HasPrefix(tok[1], "-") {
		tok = tok[1:]
	}
	id.Program = filepath.Base(tok[0])
	return id, Alive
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
