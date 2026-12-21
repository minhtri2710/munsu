package harness

import (
	"cmp"
	"context"
	"os"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/proc"
)

// HeadlessRun describes one headless process execution owned by (*Adapter).StartHeadlessProcess.
type HeadlessRun struct {
	Argv       []string
	Env        []string
	Cwd        string
	Prompt     string
	Out        *os.File
	Diag       *os.File
	RunDue     func(proc.Ident) time.Time
	Probe      func(int) (proc.Ident, error)
	Kill       func(int, syscall.Signal) error
	HangupWait time.Duration
	OnStarted  func(pid int)
	OnIdent    func(proc.Ident) error
}

// StartHeadlessProcess starts a headless run of a in its own process group. For a plain headless
// format, stdout goes directly to r.Out and the returned wait function reaps the process. For
// FormatACP, stdin/stdout are wired through pipes, the returned wait function runs RunACP until
// r.RunDue(id) or ctx cancellation, writes ACPLine and syncs r.Out before closing it, then tears
// down the process group with SIGTERM -> r.HangupWait -> SIGKILL.
//
// StartHeadlessProcess takes ownership of closing r.Out (either immediately for non-ACP runs, on
// error, or when wait finishes for ACP runs). The caller keeps ownership of r.Diag.
func (a *Adapter) StartHeadlessProcess(ctx context.Context, r HeadlessRun) (func() error, error) {
	acp := a.HeadlessFormat() == FormatACP
	// pipes are the run's stdin and stdout ends, then munsu's: written, read.
	var pipes [4]*os.File
	closeAll := func() {
		for _, p := range append(pipes[:], r.Out) {
			if p != nil {
				p.Close()
			}
		}
	}
	var err error
	stdin, stdout := (*os.File)(nil), r.Out
	if acp {
		if pipes[0], pipes[2], err = os.Pipe(); err == nil {
			pipes[3], pipes[1], err = os.Pipe()
		}
		if err != nil {
			closeAll()
			return nil, err
		}
		stdin, stdout = pipes[0], pipes[1]
	}
	pid, reap, err := proc.Start(r.Argv, r.Env, r.Cwd, stdin, stdout, r.Diag)
	if err != nil {
		closeAll()
		return nil, err
	}
	if r.OnStarted != nil {
		r.OnStarted(pid)
	}
	id, err := r.Probe(pid)
	if err == nil {
		id.Program = a.Command[0]
		if r.OnIdent != nil {
			err = r.OnIdent(id)
		}
	}
	if err != nil {
		r.Kill(-pid, syscall.SIGKILL)
		closeAll()
		reap()
		return nil, err
	}
	if !acp {
		if r.Out != nil {
			r.Out.Close()
		}
		return reap, nil
	}
	pipes[0].Close()
	pipes[1].Close()
	return func() error {
		defer r.Out.Close()
		turn, cancel := context.WithDeadline(ctx, r.RunDue(id))
		res, err := RunACP(turn, pipes[3], pipes[2], r.Out, r.Cwd, r.Prompt, r.HangupWait)
		cancel()
		_, werr := r.Out.Write(ACPLine(res, err))
		serr := r.Out.Sync()
		pipes[2].Close()
		pipes[3].Close()
		// The run's exit status is that of the teardown munsu sends once the turn ends, so the
		// turn's own end is the run's.
		rerr := endHeadlessGroup(r.Kill, r.HangupWait, pid, reap)
		if _, exited := proc.ExitCode(rerr); exited {
			rerr = nil
		}
		return cmp.Or(err, werr, serr, rerr)
	}, nil
}

func endHeadlessGroup(kill func(int, syscall.Signal) error, hangupWait time.Duration, pid int, reap func() error) error {
	kill(-pid, syscall.SIGTERM)
	reaped := make(chan error, 1)
	go func() { reaped <- reap() }()
	select {
	case err := <-reaped:
		kill(-pid, syscall.SIGKILL)
		return err
	case <-time.After(hangupWait):
	}
	kill(-pid, syscall.SIGKILL)
	return <-reaped
}
