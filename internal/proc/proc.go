package proc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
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
// Defunct is a probe's read of a process that exited and is not yet reaped, or is exiting with its
// arguments gone; it is never recorded.
type Ident struct {
	PID     int
	Start   time.Time
	Boot    string
	Ticks   uint64
	Program string
	Defunct bool `yaml:"-" json:"-"`
}

func (id Ident) SameStart(o Ident) bool {
	return id.Boot == o.Boot && id.Ticks == o.Ticks && (id.Boot != "" || id.Start.Equal(o.Start))
}

var ErrNoProcess = errors.New("no such process")

type Proc struct {
	Ident
	PGID int
}

type table interface {
	probe(pid int) (Ident, error)
	procs() (map[int]Proc, error)
	// ancestry is pid and the processes above it, nearest first, as far as they can be seen.
	ancestry(pid int) ([]ancestor, error)
	loadAvg() ([]byte, error)
	// tpgid is the foreground process group of pid's controlling terminal, 0 or less with none.
	tpgid(pid int) (int, error)
}

type ancestor struct {
	pid int
	cmd string
}

const psWait = 10 * time.Second

var sys = newSys()

// Probe reads pid's start and command line, the same source exec-seat records in ident before
// it execs.
func Probe(pid int) (Ident, error) { return bounded(sys.probe(pid)) }

// MaxProgram is the most bytes of a command line an Ident keeps: an executable and its script
// argument sit well inside it, and an Ident, which ident.yaml and observed entries hold, stays far
// under the 64 KiB their readers cap. Probe and Foreground cut at it, on a rune boundary, so a
// record and the read it is matched against hold the same program.
const MaxProgram = 4 << 10

func bounded(id Ident, err error) (Ident, error) {
	if len(id.Program) > MaxProgram {
		n := MaxProgram
		for n > 0 && !utf8.RuneStart(id.Program[n]) {
			n--
		}
		id.Program = id.Program[:n]
	}
	return id, err
}

func Procs() (map[int]Proc, error) { return sys.procs() }

// Foreground probes the leader of the foreground process group of pid's terminal: the program a
// shell in a pane runs now, or the shell itself at its prompt. It is ErrNoProcess when pid or
// that leader is gone, and an error when pid has no terminal.
func Foreground(pid int) (Ident, error) {
	g, err := sys.tpgid(pid)
	if err != nil {
		return Ident{}, err
	}
	if g <= 0 {
		return Ident{}, fmt.Errorf("process %d has no terminal", pid)
	}
	return bounded(sys.probe(g))
}

func Ancestry() ([]string, error) {
	above, err := sys.ancestry(os.Getppid())
	var cmds []string
	for _, a := range above {
		cmds = append(cmds, a.cmd)
	}
	return cmds, err
}

// Within reports whether this process is pid or runs below it. A chain cut short, as by a parent
// that exited or a pid namespace, proves nothing past the cut, so it reads false.
func Within(pid int) (bool, error) {
	chain, err := sys.ancestry(os.Getpid())
	return pid > 0 && slices.ContainsFunc(chain, func(a ancestor) bool { return a.pid == pid }), err
}

// LoadAvg reads the 1-minute load average: /proc/loadavg on linux, vm.loadavg elsewhere.
func LoadAvg() (float64, error) {
	b, err := sys.loadAvg()
	if err != nil {
		return 0, err
	}
	return strconv.ParseFloat(append(strings.Fields(strings.TrimLeft(string(b), "{ ")), "")[0], 64)
}

type psTable struct{ wait time.Duration }

// probe reads pid from ps, which reports the start time to the second. On macOS that is the
// start xnu records once, at fork, which a step of the wall clock never moves.
func (t psTable) probe(pid int) (Ident, error) {
	out, err := output(t.wait, "ps", "-ww", "-o", "lstart=,stat=,command=", "-p", strconv.Itoa(pid))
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

func (t psTable) procs() (map[int]Proc, error) {
	out, err := output(t.wait, "ps", "-A", "-ww", "-o", "pid=,pgid=,lstart=,stat=,comm=")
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

func (t psTable) ancestry(pid int) ([]ancestor, error) {
	out, err := output(t.wait, "ps", "-A", "-ww", "-o", "pid=,ppid=,command=")
	if err != nil {
		return nil, fmt.Errorf("read process table: %w", err)
	}
	return ancestry(pid, out), nil
}

func (t psTable) loadAvg() ([]byte, error) { return output(t.wait, "sysctl", "-n", "vm.loadavg") }

func (t psTable) tpgid(pid int) (int, error) {
	out, err := output(t.wait, "ps", "-o", "tpgid=", "-p", strconv.Itoa(pid))
	if ee := (*exec.ExitError)(nil); errors.As(err, &ee) && ee.ExitCode() == 1 && len(bytes.TrimSpace(out)) == 0 {
		return 0, ErrNoProcess
	}
	if err != nil {
		return 0, fmt.Errorf("read process table: %w", err)
	}
	g, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("read process table: unexpected ps output %q", out)
	}
	return g, nil
}

func output(wait time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	c := exec.CommandContext(ctx, name, args...)
	c.Env = append(os.Environ(), "LC_ALL=C")
	out, err := Output(c, time.Second)
	if ctx.Err() != nil {
		return nil, fmt.Errorf("%s did not answer within %s", name, wait)
	}
	return out, err
}

func ancestry(pid int, out []byte) []ancestor {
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
	var above []ancestor
	for seen := map[int]bool{}; !seen[pid]; {
		p, ok := procs[pid]
		if !ok {
			break
		}
		seen[pid] = true
		above = append(above, ancestor{pid, p.cmd})
		pid = p.ppid
	}
	return above
}

func parsePS(pid int, out []byte) (Ident, error) {
	f := strings.Fields(string(out))
	if len(f) < 7 {
		return Ident{}, fmt.Errorf("read process table: unexpected ps output %q", out)
	}
	t, err := time.ParseInLocation("Mon Jan 2 15:04:05 2006", strings.Join(f[:5], " "), time.Local)
	if err != nil {
		return Ident{}, fmt.Errorf("read process table: %w", err)
	}
	// stat's first letter is the run state, Z a zombie; an E after it marks a process that is
	// exiting, which darwin's ps names (comm) once its arguments are gone.
	program := strings.Join(f[6:], " ")
	return Ident{PID: pid, Start: t, Program: program, Defunct: f[5][0] == 'Z' || strings.ContainsRune(f[5], 'E') && strings.HasPrefix(program, "(")}, nil
}

// SameProgram matches the recorded program against the first command token, or the second
// when an interpreter runs a script (node /x/bin/pi): the second counts only as a script path
// after an interpreter, so an editor open on a file named for a harness (vim /tmp/claude) is
// not that harness.
func SameProgram(command, recorded string) bool {
	name := filepath.Base(recorded)
	tok := strings.Fields(command)
	return len(tok) > 0 && (filepath.Base(tok[0]) == name || len(tok) > 1 && interpreter(tok[0]) && scriptPath(tok[1]) && filepath.Base(tok[1]) == name)
}

func scriptPath(tok string) bool { return strings.Contains(tok, "/") && !strings.HasPrefix(tok, "-") }

// interpreter is whether program runs a script its next argument names: a shell or a script
// runtime, a version suffix (python3.12, node22) aside.
func interpreter(program string) bool {
	switch strings.TrimRight(filepath.Base(program), "0123456789.") {
	case "sh", "bash", "dash", "zsh", "ksh", "node", "nodejs", "bun", "deno", "python", "perl", "ruby":
		return true
	}
	return false
}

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
	if len(tok) > 1 && interpreter(tok[0]) && scriptPath(tok[1]) {
		tok = tok[1:]
	}
	id.Program = filepath.Base(tok[0])
	return id, Alive
}

// DefunctOf is whether got, a probe of id's pid, is id's process, exiting or exited and not yet reaped.
func (got Ident) DefunctOf(id Ident) bool { return got.Defunct && got.SameStart(id) }

// Replaced names the program id's pid runs in its place, as after an exec; it is "" while the pid
// runs id's program, is gone, is defunct, as a process that exits runs no program, or cannot be
// read.
func Replaced(id Ident, probe func(int) (Ident, error)) string {
	got, err := probe(id.PID)
	if err == nil && got.DefunctOf(id) {
		return ""
	}
	now, s := Now(id, func(int) (Ident, error) { return got, err })
	if s != Alive || now.Program == id.Program {
		return ""
	}
	return fmt.Sprintf("pid %d now runs %s, not %s", id.PID, now.Program, filepath.Base(id.Program))
}
