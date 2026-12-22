package proc

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Output runs c as c.Output does, through Run: it returns stdout, and a failed c's stderr, its
// first and last 32 KiB as exec keeps them, is in its ExitError unless c.Stderr takes it.
func Output(c *exec.Cmd, grace time.Duration) ([]byte, error) {
	var out bytes.Buffer
	stderr := &Ends{N: 32 << 10}
	c.Stdout = &out
	kept := c.Stderr == nil
	if kept {
		c.Stderr = stderr
	}
	err := Run(c, grace)
	if ee := (*exec.ExitError)(nil); kept && errors.As(err, &ee) {
		ee.Stderr = stderr.Bytes()
	}
	return out.Bytes(), err
}

// Start starts argv in a process group of its own, in dir with env and the stdio given, a nil
// stdin empty, and returns its pid and the wait that reaps it.
func Start(argv, env []string, dir string, stdin, stdout, stderr *os.File) (int, func() error, error) {
	c := exec.Command(argv[0], argv[1:]...)
	c.Env, c.Dir, c.Stdout, c.Stderr = env, dir, stdout, stderr
	if stdin != nil {
		c.Stdin = stdin
	}
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		return 0, nil, err
	}
	return c.Process.Pid, c.Wait, nil
}

// ErrNotFound is the error, under errors.Is, of a program not on PATH.
var ErrNotFound = exec.ErrNotFound

// LookPath is where name is on PATH, as exec.LookPath finds it.
func LookPath(name string) (string, error) { return exec.LookPath(name) }

// Attached runs argv on the stdio given, as exec.Cmd.Run does: a file among them, such as a
// terminal, is the program's own, so an editor drives the terminal it is given. A nil env is
// munsu's own.
func Attached(ctx context.Context, argv, env []string, stdin io.Reader, stdout, stderr io.Writer) error {
	c := exec.CommandContext(ctx, argv[0], argv[1:]...)
	c.Env, c.Stdin, c.Stdout, c.Stderr = env, stdin, stdout, stderr
	return c.Run()
}

// ErrLongOutput is a Capture whose command wrote more to stdout than its limit.
var ErrLongOutput = errors.New("it wrote more output than munsu reads")

// Capture runs argv through Run with stdin and returns what it wrote: stdout up to limit bytes,
// with ErrLongOutput once it wrote more, and the ends of stderr. The rest is read and dropped, so
// a command that writes too much still runs to its own end.
func Capture(ctx context.Context, argv, env []string, stdin *os.File, limit int, grace time.Duration) (stdout, stderr []byte, err error) {
	c := exec.CommandContext(ctx, argv[0], argv[1:]...)
	out, ends := &capped{n: limit}, &Ends{N: 32 << 10}
	c.Env, c.Stdin, c.Stdout, c.Stderr = env, stdin, out, ends
	err = Run(c, grace)
	if out.over {
		err = errors.Join(ErrLongOutput, err)
	}
	return out.buf, ends.Bytes(), err
}

// capped keeps the first n bytes written to it, and over once there were more.
type capped struct {
	n    int
	buf  []byte
	over bool
}

func (w *capped) Write(p []byte) (int, error) {
	k := min(len(p), w.n-len(w.buf))
	w.buf, w.over = append(w.buf, p[:k]...), w.over || k < len(p)
	return len(p), nil
}

// ExitCode is the status err carries of a program that exited, and whether it carries one; a
// program a signal killed carries -1.
func ExitCode(err error) (int, bool) {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), true
	}
	return 0, false
}

// Exec replaces the calling process with bin, as execve(2) does; it returns only on failure.
func Exec(bin string, argv, env []string) error { return syscall.Exec(bin, argv, env) }

// Cwd is a process's current working directory as lsof lists it.
type Cwd struct{ PID, Dir string }

// Cwds lists every process's cwd with the lsof at bin. lsof can fail on some processes and still
// list the rest, so err is returned only when it listed none.
func Cwds(bin string) ([]Cwd, error) {
	out, err := exec.Command(bin, "-n", "-d", "cwd", "-Fpn").Output()
	if err != nil && len(out) == 0 {
		return nil, err
	}
	var cs []Cwd
	var pid string
	for _, l := range strings.Split(string(out), "\n") {
		if p, ok := strings.CutPrefix(l, "p"); ok {
			pid = p
		} else if n, ok := strings.CutPrefix(l, "n"); ok {
			cs = append(cs, Cwd{pid, n})
		}
	}
	return cs, nil
}

// Ends keeps the first and the last N bytes written to it, as exec.Cmd.Output keeps a failed
// command's stderr, so a command that writes without end holds at most 2N.
type Ends struct {
	N          int
	head, tail []byte
	skipped    int64
}

func (e *Ends) Write(p []byte) (int, error) {
	k := min(len(p), e.N-len(e.head))
	e.head, e.tail = append(e.head, p[:k]...), append(e.tail, p[k:]...)
	if over := len(e.tail) - e.N; over > 0 {
		e.tail, e.skipped = append(e.tail[:0], e.tail[over:]...), e.skipped+int64(over)
	}
	return len(p), nil
}

func (e *Ends) Bytes() []byte {
	if e.skipped == 0 {
		return append(e.head, e.tail...)
	}
	return fmt.Appendf(nil, "%s\n... omitting %d bytes ...\n%s", e.head, e.skipped, e.tail)
}

// Run runs c as c.Run does, copying what it writes to c.Stdout and c.Stderr through pipes of its
// own, one for both when they are one writer, as exec gives them. A child c leaves behind can hold
// the pipes open past c's exit, so the copy waits for EOF at most grace after c exits; then it
// stops and drains what the pipes hold, which is every byte c wrote that the copy has not read
// yet, since c has exited. A held pipe neither hangs Run, whatever c's context, nor fails a c
// that exited 0, and c's own output is whole; what a child writes after the drain is dropped.
// A c.Stdin that is no file is fed through a pipe of Run's own too, which Run closes once c
// exits, so a child holding stdin cannot hold Run on a write c never read. For a c its context
// stopped, grace counts from the stop, as exec's WaitDelay does, so a c deaf to its Cancel and
// then killed is not held a further grace.
func Run(c *exec.Cmd, grace time.Duration) (err error) {
	var inR, in *os.File
	var fed chan struct{}
	var inErr error
	var inSrc io.Reader
	if src := c.Stdin; src != nil {
		if _, ok := src.(*os.File); !ok {
			r, w, err := os.Pipe()
			if err != nil {
				return err
			}
			c.Stdin, inR, in, inSrc = r, r, w, src
		}
	}
	var rs, ws []*os.File
	var dsts []io.Writer
	for i, dst := range []*io.Writer{&c.Stdout, &c.Stderr} {
		if *dst == nil {
			continue
		}
		if i == 1 && len(dsts) == 1 && same(c.Stderr, dsts[0]) {
			c.Stderr = ws[0]
			continue
		}
		r, w, err := os.Pipe()
		if err != nil {
			for _, f := range append(rs, ws...) {
				f.Close()
			}
			if in != nil {
				inR.Close()
				in.Close()
			}
			return err
		}
		rs, ws, dsts = append(rs, r), append(ws, w), append(dsts, *dst)
		*dst = w
	}
	defer func() {
		for _, r := range rs {
			r.Close()
		}
	}()
	var stopped atomic.Int64
	if cancel := c.Cancel; cancel != nil {
		c.Cancel = func() error { stopped.Store(time.Now().UnixNano()); return cancel() }
	}
	err = c.Start()
	for _, w := range ws {
		w.Close()
	}
	if in != nil {
		inR.Close()
	}
	if err != nil {
		if in != nil {
			in.Close()
		}
		return err
	}
	if in != nil {
		fed = make(chan struct{})
		// A write c did not take is not an error; a read of inSrc that fails is.
		go func() { io.Copy(in, &readErr{r: inSrc, err: &inErr}); in.Close(); close(fed) }()
		// On return c has exited and its output is copied: what it did not read is no one's, so a
		// write still blocked on a pipe a child holds stops then.
		defer func() { in.SetWriteDeadline(time.Unix(1, 0)); <-fed; err = cmp.Or(err, inErr) }()
	}
	// A copy whose writer fails closes its pipe, as exec does, so c gets EPIPE rather than
	// blocking on a pipe no one reads; Run returns that error when c's own end does not fail.
	var wg sync.WaitGroup
	errs := make([]error, len(rs))
	outs := make([]*writeErr, len(rs))
	for i, r := range rs {
		outs[i] = &writeErr{w: dsts[i]}
		wg.Go(func() {
			_, err := io.Copy(outs[i], r)
			if outs[i].err != nil {
				errs[i] = outs[i].err
				r.Close()
			} else if !errors.Is(err, os.ErrDeadlineExceeded) {
				errs[i] = err
			}
		})
	}
	copied := make(chan struct{})
	go func() { wg.Wait(); close(copied) }()
	err = c.Wait()
	if at := stopped.Load(); at != 0 {
		grace -= time.Since(time.Unix(0, at))
	}
	select {
	case <-copied:
	case <-time.After(grace):
		for _, r := range rs {
			r.SetReadDeadline(time.Unix(1, 0))
		}
		<-copied
		for i, r := range rs {
			if errs[i] == nil {
				drain(r, outs[i])
				errs[i] = outs[i].err
			}
		}
	}
	return cmp.Or(append([]error{err}, errs...)...)
}

// maxDrain bounds a drain so a child that keeps writing cannot hold it. It is no less than a
// pipe munsu opens: 64 KiB by default on darwin and linux, and munsu never resizes one. Linux
// lets a pipe grow to its pipe-max-size, 1 MiB by default, which this also covers.
const maxDrain = 1 << 20

// drain copies to w what r holds now, reading without blocking until it is empty or at EOF; it
// stops at w's first error.
func drain(r *os.File, w *writeErr) {
	r.SetReadDeadline(time.Time{})
	rc, err := r.SyscallConn()
	if err != nil {
		return
	}
	p := make([]byte, 32<<10)
	rc.Read(func(fd uintptr) bool {
		for n := 0; n < maxDrain; {
			k, err := syscall.Read(int(fd), p)
			if k > 0 {
				if _, err := w.Write(p[:k]); err != nil {
					break
				}
				n += k
				continue
			}
			if err != syscall.EINTR {
				break
			}
		}
		return true
	})
}

// writeErr is w that keeps its first error, a short write being io.ErrShortWrite, so a
// destination's error is told from a read's, whatever it wraps. It has no ReadFrom, so every byte
// goes through Write.
type writeErr struct {
	w   io.Writer
	err error
}

func (e *writeErr) Write(p []byte) (int, error) {
	n, err := e.w.Write(p)
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	if e.err == nil {
		e.err = err
	}
	return n, err
}

// readErr is r that keeps its first error other than EOF in *err.
type readErr struct {
	r   io.Reader
	err *error
}

func (e *readErr) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && err != io.EOF && *e.err == nil {
		*e.err = err
	}
	return n, err
}

// same is whether a and b are one writer, which exec gives one pipe so their order holds; a
// writer of an uncomparable type panics on ==, so it counts as distinct.
func same(a, b io.Writer) (eq bool) {
	defer func() { recover() }()
	return a == b
}
