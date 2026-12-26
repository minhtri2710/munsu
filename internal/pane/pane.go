package pane

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"go.yaml.in/yaml/v3"
)

// Host is a pane host. A seat's pane is the pane tagged with its address whose process has id's
// pid: herdr can hold another pane under the same tag, as after its server restarts, and that
// pane is never the seat's. When none matches, the seat has no pane (ErrGone). Before the seat
// wrote its ident, id is the pid Spawn returned. tmux keeps one pane per tag and ignores id; a
// lead's address names its pane alone, and its id is the zero proc.Ident.
type Host interface {
	// Spawn runs argv in a new pane tagged with seat address a and returns the pid of the pane's
	// process, which the seat keeps through its exec. tmux appends the pane's output to the file
	// transcript; herdr keeps none.
	Spawn(a Addr, cwd, transcript string, argv []string) (int, error)
	PanePID(a Addr, id proc.Ident) (int, error)
	Alive(a Addr, id proc.Ident) proc.State
	Read(a Addr, id proc.Ident, lines int) (Screen, error)
	Ring(a Addr, id proc.Ident) error
	Notify(a Addr, text string) error
	Kill(a Addr, id proc.Ident) error
	Attach(a Addr, id proc.Ident) error
	AttachCmd(a Addr, id proc.Ident) (string, error)
	Adopt() (Addr, error)
	Can() Caps
}

// Caps is what a host can do beyond Host; a nil func is an ability it lacks.
type Caps struct {
	// Reach asks the server Spawn would use to answer, and changes nothing there. Its refusal holds
	// no server address and nothing the host printed. A host without it starts its own server.
	Reach func() error
	// Report shows a seat's summary and progress beside its pane, and ReportNeeds how many seats
	// need the Human beside munsu's workspace; "" clears one. Only herdr has a sidebar.
	Report      func(a Addr, id proc.Ident, summary, progress string) error
	ReportNeeds func(text string) error
	// LeadRead reads a lead's pane through the host's own API; LeadRing types the doorbell and
	// Enter as one submission, ErrHeld when it typed nothing. A host without them gives its lead
	// Notify alone. See lead.go.
	LeadRead func(a Addr) (LeadScreen, error)
	LeadRing func(a Addr, l LeadScreen) error
	// ReadJoined reads a pane's screen with its wrapped lines joined, as the program printed
	// them. Read keeps the lines as drawn, which screen matching relies on.
	ReadJoined func(a Addr, id proc.Ident, lines int) ([]string, error)
	// Husks lists the panes under a seat's tag whose process is not the seat's, each as the shell
	// line that focuses it, so munsu can report them; it never touches them. Only herdr holds
	// such panes.
	Husks func(a Addr, id proc.Ident) ([]string, error)
	// Terminal is an Attach that hands the caller's terminal over, so it needs stdin and stdout
	// to be terminals. herdr's Attach focuses the seat's tab through its own CLI.
	Terminal bool
	// Type types input into a seat's pane as a terminal's keys would: every byte as it is,
	// control and escape sequences included, in order. It types nothing into a dead pane
	// (proc.ErrNoProcess) and finds no pane as Read does (ErrGone).
	Type func(a Addr, id proc.Ident, input []byte) error
	// View reads a pane's screen to draw it: its rows with their colors, below up to lines of
	// scrollback. Read keeps the text alone, which screen matching relies on.
	View func(a Addr, id proc.Ident, lines int) (View, error)
	// Panes lists the live panes of the Human's own server, which munsu did not launch, each with
	// the process in its foreground, and Foreground probes that process of a's pane: ErrGone when
	// the pane is gone, proc.ErrNoProcess when its process exited. Only tmux has them.
	Panes      func() ([]Pane, error)
	Foreground func(a Addr) (proc.Ident, error)
	// Close closes foreign pane a, which munsu adopt took a conversation from, only while fg is
	// its foreground process still: ErrMismatch once another runs there. It is the one close of
	// a pane munsu did not launch, run on the Human's explicit --close.
	Close func(a Addr, fg proc.Ident) error
}

// Pane is a live pane on the Human's own server. Addr is its foreign address, ID the host's id
// for it and Where its place, as session:window.pane. Lead is its lead address when it is tagged
// as a lead's, and Seat says it is tagged as a seat's. Fg is the process in its foreground: the
// program its shell runs now, or the shell at its prompt.
type Pane struct {
	Addr      Addr
	ID, Where string
	Cwd       string
	Lead      Addr
	Seat      bool
	Fg        proc.Ident
}

// View is a pane's screen as a terminal draws it. Lines are its rows, scrollback first, each
// holding text and SGR escapes (see sgrOnly), and on rex also its blank cells' erase (CSI n X)
// and move right (CSI n C); the last Rows of them are the visible screen, Cols wide, 0 when the host
// does not say. CursorX and CursorY are the cursor's column and row on the visible screen;
// CursorY is -1 when the cursor is hidden or the host does not say where it is. Dead is a pane
// kept open after its process exited, which shows its last screen.
type View struct {
	Lines            []string
	Rows, Cols       int
	CursorX, CursorY int
	Dead             bool
}

// RingsLead reports whether host name rings a lead's pane, which its Can().LeadRead says once
// the host is open.
func RingsLead(name string) bool { return name == Herdr }

// Fence is the env that keeps a seat whose temp dir is tmp off every host's server: tmux's
// default socket dir, herdr's socket and rex's server and its fallback.
func Fence(tmp string) map[string]string {
	return map[string]string{"TMUX_TMPDIR": tmp, herdrServer: filepath.Join(tmp, "herdr.sock"),
		rexServer: noRex, "REX_HOME": noRex, "REX_RUNTIME_DIR": "/dev/null/rex"}
}

// herdrServer and rexServer are the env keys that name the herdr or Rex server a host reaches.
const (
	herdrServer = "HERDR_SOCKET_PATH"
	rexServer   = "REX_SERVER"
)

// ServerEnvKeys are the env keys that name the herdr or Rex server munsu reaches.
func ServerEnvKeys() []string { return []string{herdrServer, rexServer} }

// noRex is a Rex endpoint under /dev/null, where no server can listen. rex falls back from an
// unreachable REX_SERVER to the server under REX_RUNTIME_DIR.
const noRex = "unix:///dev/null/rex.sock"

type Screen struct {
	Lines   []string
	Visible int
}

// Shown is the visible screen, the only part markers match.
func (s Screen) Shown() []string { return s.Lines[len(s.Lines)-s.Visible:] }

var ErrHeld = errors.New("the host typed nothing")

// Doorbell is the only line munsu types into a running pane.
const Doorbell = ": munsu message waiting, run munsu inbox"

var (
	ErrMismatch = error(&refusal.Refusal{Why: "process identity does not match the recorded seat", Step: "not signalled"})
	// ErrForeign refuses every call that would type into or close a pane munsu did not launch.
	ErrForeign = error(&refusal.Refusal{Why: "munsu did not launch this pane, so it types nothing into it and closes it only on munsu adopt --close", Step: "type in it yourself with munsu attach"})
	ErrNoPane  = errors.New("not running in a pane of this host")
	ErrGone    = errors.New("pane not found")
	errBadTag  = errors.New("empty or malformed pane tag")
)

// Addr is a pane's address on its host: a seat's pane by its tag, a lead's by the host's own
// id for the pane Adopt found, or a foreign pane, one on the Human's own server that munsu did not
// launch, by the host's own id for it. A lead with no pane, an agent the workbench runs, has its
// chat's id, which no host is given. Its text, "lead:<id>" for a lead, "pane:<id>" for a foreign
// pane and "chat:<id>" for a chat, is how task.yaml and an observed entry record it.
type Addr struct {
	lead, foreign, chat bool
	id                  string
}

func SeatAddr(tag string) Addr { return Addr{id: tag} }

func LeadAddr(id string) Addr { return Addr{lead: true, id: id} }

func ForeignAddr(id string) Addr { return Addr{foreign: true, id: id} }

func ChatAddr(id string) Addr { return Addr{chat: true, id: id} }

// Chat is the id of the chat a names, "" for a pane.
func (a Addr) Chat() string {
	if a.chat {
		return a.id
	}
	return ""
}

const (
	leadPrefix    = "lead:"
	foreignPrefix = "pane:"
	chatPrefix    = "chat:"
)

func (a Addr) String() string {
	switch {
	case a.lead:
		return leadPrefix + a.id
	case a.foreign:
		return foreignPrefix + a.id
	case a.chat:
		return chatPrefix + a.id
	}
	return a.id
}

func (a Addr) IsZero() bool { return a == Addr{} }

// Foreign reports whether a is a pane munsu did not launch.
func (a Addr) Foreign() bool { return a.foreign }

func (a Addr) MarshalText() ([]byte, error) { return []byte(a.String()), nil }

func (a *Addr) UnmarshalText(b []byte) error {
	s := string(b)
	*a = Addr{}
	for prefix, is := range map[string]*bool{leadPrefix: &a.lead, foreignPrefix: &a.foreign, chatPrefix: &a.chat} {
		if id, ok := strings.CutPrefix(s, prefix); ok {
			a.id, *is = id, true
			return nil
		}
	}
	a.id = s
	return nil
}

type runner func(tty bool, args ...string) ([]byte, error)

// feeder runs args with input on its stdin, which unlike argv no other process can read.
type feeder func(input []byte, args ...string) error

type deps struct {
	run   runner
	probe func(pid int) (proc.Ident, error)
	env   func(string) string
	now   func() time.Time
	// fg probes the process in the foreground of pid's terminal.
	fg   func(pid int) (proc.Ident, error)
	feed feeder
	// within reports whether this munsu is process pid or runs below it.
	within func(pid int) (bool, error)
}

// inside is nil once the pane the env names, whose process is pid, is proven the caller's own. A
// daemon started in a pane hands the pane's variables to all it starts, so the env alone proves
// nothing. What cannot be proven, err included, is ErrNoPane.
func (d deps) inside(pid int, err error) error {
	ok := false
	if err == nil {
		ok, err = d.within(pid)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNoPane, err)
	}
	if !ok {
		return ErrNoPane
	}
	return nil
}

var ErrNotInstalled = errors.New("pane host not installed")

func unreached(why, step string, err error) error {
	if err == nil {
		return nil
	}
	return &refusal.Refusal{Why: why, Step: step, Cause: err}
}

func NotInstalled(name string) error {
	return &refusal.Refusal{Why: "pane host " + name + " is not installed", Step: "install it", Cause: ErrNotInstalled}
}

const (
	Herdr = "herdr"
	Tmux  = "tmux"
	Rex   = "rex"
)

var Hosts = []string{Herdr, Tmux, Rex}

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
	d := deps{execRun(callWait), proc.Probe, os.Getenv, time.Now, proc.Foreground, execFeed(callWait), proc.Within}
	switch name {
	case Tmux:
		sock := h.TmuxSock()
		// sun_path holds the path and its terminating NUL.
		if len(sock) > len(syscall.RawSockaddrUnix{}.Path)-1 {
			return nil, &refusal.Refusal{Why: "home path too long for a tmux socket", Step: "use a shorter home"}
		}
		return &tmux{deps: d, bin: bin, sock: sock}, nil
	case Rex:
		srv := d.env(rexServer)
		if srv == "" {
			return nil, &refusal.Refusal{Why: "pane host rex needs REX_SERVER, the Rex server its seats run on", Step: "run munsu from a Rex terminal"}
		}
		return &rex{d, rexRecord(h.RexRecord()), srv}, nil
	}
	return &herdr{d, herdrRecord(h.HerdrRecord()), h.Harnesses()}, nil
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

func (r record) lookup(server string) (string, error) {
	o, err := r.read()
	if i := slices.IndexFunc(o.Owned, func(w owned) bool { return w.Server == server }); err == nil && i >= 0 {
		return o.Owned[i].Place, nil
	}
	return "", err
}

// own records place as munsu's on server, serializing the read-modify-write through a lock file
// beside r.path so concurrent spawns never clobber each other's entries.
func (r record) own(server, place string) error {
	lk, err := store.LockFile(syscall.LOCK_EX, func() (*os.File, error) {
		return os.OpenFile(r.path+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	})
	if err != nil {
		return err
	}
	defer store.Unflock(lk)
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

// REX_BLOCK is set in a Rex terminal.
func Detect() string {
	if os.Getenv("REX_BLOCK") != "" {
		return Rex
	}
	if _, err := exec.LookPath(Herdr); err == nil {
		return Herdr
	}
	return Tmux
}

const callWait = 10 * time.Second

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
		return hostCall(wait, nil, args)
	}
}

func execFeed(wait time.Duration) feeder {
	return func(input []byte, args ...string) error {
		_, err := hostCall(wait, bytes.NewReader(input), args)
		return err
	}
}

func hostCall(wait time.Duration, stdin io.Reader, args []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	c := exec.CommandContext(ctx, args[0], args[1:]...)
	var stderr bytes.Buffer
	c.Stdin, c.Stderr = stdin, &stderr
	out, err := proc.Output(c, time.Second)
	if ctx.Err() != nil {
		return out, fmt.Errorf("%s did not answer within %s", strings.Join(args[:min(4, len(args))], " "), wait)
	}
	if err != nil {
		return out, &callError{args, err, string(bytes.TrimSpace(stderr.Bytes()))}
	}
	return out, nil
}

// callError is a host call that ran and failed: what it ran, how it failed and what it wrote to
// stderr, the only part of its text the host wrote. Each host decodes it once, in its own call.
type callError struct {
	argv   []string
	err    error
	stderr string
}

func (e *callError) Error() string {
	return fmt.Sprintf("%s: %v: %s", strings.Join(e.argv[:min(2, len(e.argv))], " "), e.err, e.stderr)
}

func (e *callError) Unwrap() error { return e.err }

func stderr(err error) string {
	if c, ok := errors.AsType[*callError](err); ok {
		return c.stderr
	}
	return ""
}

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

// sgrOnly is line with every escape sequence but SGR (CSI ... m) and every control character
// but tab removed, so drawing it only colors text: no sequence in a pane's output can move a
// viewer's cursor, retitle it or ask its terminal to answer, as a query does.
func sgrOnly(line string) string {
	var b strings.Builder
	for i := 0; i < len(line); {
		c := line[i]
		switch {
		case c == 0x1b && i+1 < len(line) && line[i+1] == '[':
			j := i + 2
			for j < len(line) && line[j] >= 0x30 && line[j] <= 0x3f {
				j++
			}
			for j < len(line) && line[j] >= 0x20 && line[j] <= 0x2f {
				j++
			}
			if j < len(line) && line[j] == 'm' && strings.Trim(line[i+2:j], "0123456789;:") == "" {
				b.WriteString(line[i : j+1])
			}
			i = min(j+1, len(line))
		case c == 0x1b && i+1 < len(line) && (line[i+1] == ']' || line[i+1] == 'P' || line[i+1] == '_' || line[i+1] == '^' || line[i+1] == 'X'):
			// A string sequence runs to BEL or ST.
			j := i + 2
			for j < len(line) && line[j] != 0x07 && !(line[j] == 0x1b && j+1 < len(line) && line[j+1] == '\\') {
				j++
			}
			if j < len(line) && line[j] == 0x1b {
				j++
			}
			i = j + 1
		case c == 0x1b:
			i += 2
		case c < 0x20 && c != '\t', c == 0x7f:
			i++
		default:
			r, n := utf8.DecodeRuneInString(line[i:])
			if r >= 0x80 && r <= 0x9f || r == utf8.RuneError && n == 1 {
				i += n
				continue
			}
			b.WriteString(line[i : i+n])
			i += n
		}
	}
	return b.String()
}

func sgrLines(lines []string) []string {
	for i, l := range lines {
		lines[i] = sgrOnly(l)
	}
	return lines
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
