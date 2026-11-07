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
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"go.yaml.in/yaml/v3"
)

// Host is a pane host. A seat's pane is the pane tagged tag whose process has id's pid: herdr
// can hold another pane under the same tag, as after its server restarts, and that pane is
// never the seat's. When none matches, the seat has no pane (ErrGone). Before the seat wrote
// its ident, id is the pid Spawn returned. tmux keeps one pane per tag and ignores id; a lead's
// tag names its pane alone, and its id is the zero proc.Ident.
type Host interface {
	// Spawn runs argv in a new pane tagged tag and returns the pid of the pane's process, which
	// the seat keeps through its exec. tmux appends the pane's output to the file transcript;
	// herdr keeps none.
	Spawn(tag, cwd, transcript string, argv []string) (int, error)
	PanePID(tag string, id proc.Ident) (int, error)
	Alive(tag string, id proc.Ident) proc.State
	// Read returns up to lines of the pane's scrollback, then its screen.
	Read(tag string, id proc.Ident, lines int) (Screen, error)
	Ring(tag string, id proc.Ident) error
	Notify(tag, text string) error
	// Report shows a seat's summary and progress beside its pane, and ReportNeeds how many
	// seats need the Human beside munsu's workspace; "" clears one. Only herdr has a sidebar.
	Report(tag string, id proc.Ident, summary, progress string) error
	ReportNeeds(text string) error
	Kill(tag string, id proc.Ident) error
	Attach(tag string, id proc.Ident) error
	// AttachCmd is the shell line that does what Attach does.
	AttachCmd(tag string, id proc.Ident) (string, error)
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
	ReadJoined(tag string, id proc.Ident, lines int) ([]string, error)
}

// HuskLister is implemented by a host that can hold panes under a seat's tag whose process is
// not the seat's: herdr. Husks lists them, each as the shell line
// that focuses it, so munsu can report them; it never touches them.
type HuskLister interface {
	Husks(tag string, id proc.Ident) ([]string, error)
}

// TerminalAttacher is implemented by a host whose Attach hands the caller's terminal over, so
// it needs stdin and stdout to be terminals. herdr's Attach focuses the seat's tab through its
// own CLI and does not implement it.
type TerminalAttacher interface{ AttachHandsOverTerminal() }

// Doorbell is the only line munsu types into a running pane.
const Doorbell = ": munsu message waiting, run munsu inbox"

var (
	ErrMismatch = error(&refusal.Refusal{Why: "process identity does not match the recorded seat", Step: "not signalled"})
	ErrNoPane   = errors.New("not running in a pane of this host")
	ErrGone     = errors.New("pane not found")
	errBadTag   = errors.New("empty or malformed pane tag")
)

const leadPrefix = "lead:"

// runner runs args[0] with args[1:]. With tty it hands over the terminal and returns no output.
type runner func(tty bool, args ...string) ([]byte, error)

type deps struct {
	run   runner
	probe func(pid int) (proc.Ident, error)
	env   func(string) string
	now   func() time.Time
}

// ErrNotInstalled matches the error for a pane host whose binary is not on PATH.
var ErrNotInstalled = errors.New("pane host not installed")

// NotInstalled is the error for pane host name whose binary is not on PATH.
func NotInstalled(name string) error {
	return &refusal.Refusal{Why: "pane host " + name + " is not installed", Step: "install it", Cause: ErrNotInstalled}
}

// The pane hosts, in the order a picker offers them.
const (
	Herdr = "herdr"
	Tmux  = "tmux"
	Rex   = "rex"
)

var Hosts = []string{Herdr, Tmux, Rex}

// New opens host name. h is the munsu home, which holds the tmux seat server's socket and
// herdr's and rex's ownership records.
func New(name string, h store.Home) (Host, error) {
	if !slices.Contains(Hosts, name) {
		return nil, &refusal.Refusal{Why: fmt.Sprintf("unknown pane host %q", name), Step: "use tmux, herdr or rex"}
	}
	bin, err := exec.LookPath(name)
	if errors.Is(err, exec.ErrNotFound) {
		return nil, NotInstalled(name)
	}
	if err != nil {
		return nil, fmt.Errorf("pane host %s: %w", name, err)
	}
	d := deps{execRun(callWait), proc.Probe, os.Getenv, time.Now}
	switch name {
	case Tmux:
		sock := h.TmuxSock()
		// sun_path holds the path and its terminating NUL.
		if len(sock) > len(syscall.RawSockaddrUnix{}.Path)-1 {
			return nil, &refusal.Refusal{Why: "home path too long for a tmux socket", Step: "use a shorter home"}
		}
		return &tmux{d, bin, sock}, nil
	case Rex:
		srv := d.env("REX_SERVER")
		if srv == "" {
			return nil, &refusal.Refusal{Why: "pane host rex needs REX_SERVER, the Rex server its seats run on", Step: "run munsu from a Rex terminal"}
		}
		return &rex{d, rexRecord(h.RexRecord()), srv}, nil
	}
	return &herdr{d, herdrRecord(h.HerdrRecord())}, nil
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
		return o, &refusal.Refusal{Why: fmt.Sprintf("%s does not say which %s is munsu's: %v", r.path, r.place, err), Step: "once no munsu seat runs, remove it"}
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
		return Rex
	}
	if _, err := exec.LookPath(Herdr); err == nil {
		return Herdr
	}
	return Tmux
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

// check compares the pane's pid and the live process with the recorded ident.
func check(panePID int, err error, id proc.Ident, probe func(int) (proc.Ident, error)) proc.State {
	if errors.Is(err, ErrGone) {
		return proc.Dead
	}
	if err != nil {
		return proc.Unknown
	}
	if panePID != id.PID {
		return proc.Dead
	}
	return proc.Running(id, probe)
}

// killable gates Kill after a successful resolve: only a verified process may be closed.
func killable(panePID int, id proc.Ident, probe func(int) (proc.Ident, error)) error {
	switch check(panePID, nil, id, probe) {
	case proc.Alive:
		return nil
	case proc.Unknown:
		return &refusal.Refusal{Why: "cannot read the seat process", Step: "not signalled"}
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
