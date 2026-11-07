package proc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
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

var ErrNoProcess = errors.New("no such process")

// Proc is one process table row: the process's identity, with its command name as Program,
// and its process group.
type Proc struct {
	Ident
	PGID int
}

// table is a reader of the process table.
type table interface {
	probe(pid int) (Ident, error)
	procs() (map[int]Proc, error)
	ancestry(pid int) ([]string, error)
}

// psWait bounds a ps run.
const psWait = 10 * time.Second

// sys is the process table this OS gives: /proc on Linux, ps elsewhere.
var sys = func() table {
	if runtime.GOOS == "linux" {
		return procTable{"/proc", readStat}
	}
	return psTable{psWait}
}()

// Probe reads pid's start and command line, the same source exec-seat records in ident before
// it execs: /proc on Linux, ps elsewhere.
func Probe(pid int) (Ident, error) { return sys.probe(pid) }

// Procs reads every process's pid, process group, start and command name, never its
// arguments: /proc on Linux, ps elsewhere.
func Procs() (map[int]Proc, error) { return sys.procs() }

// Ancestry lists the commands of this process's ancestors, nearest first, from one read of
// the process table.
func Ancestry() ([]string, error) { return sys.ancestry(os.Getppid()) }

// psTable reads the process table from ps. A ps that does not answer within wait is an error,
// as a host call's is.
type psTable struct{ wait time.Duration }

// probe reads pid from ps, which reports the start time to the second. On macOS that is the
// start xnu records once, at fork, which a step of the wall clock never moves.
func (t psTable) probe(pid int) (Ident, error) {
	out, err := readPS(t.wait, "-ww", "-o", "lstart=,command=", "-p", strconv.Itoa(pid))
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
	out, err := readPS(t.wait, "-A", "-ww", "-o", "pid=,pgid=,lstart=,comm=")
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

func (t psTable) ancestry(pid int) ([]string, error) {
	out, err := readPS(t.wait, "-A", "-ww", "-o", "pid=,ppid=,command=")
	if err != nil {
		return nil, fmt.Errorf("read process table: %w", err)
	}
	return ancestry(pid, out), nil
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
