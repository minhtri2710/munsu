package task

import (
	"fmt"
	"os"
	"syscall"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
)

// Headless reports whether seat's role runs with no pane: the watcher runs its harness's
// headless mode, and the seat hands in with munsu done as a pane seat does.
func (t *Task) Headless(seat string) bool {
	_, r, err := t.role(seat)
	return err == nil && r.Headless
}

// SeatAlive is seat name's state with id its ident: a headless seat's by its process alone, as
// it has no pane, and a pane seat's as its host reads it.
func (t *Task) SeatAlive(e Env, host pane.Host, name string, id proc.Ident) proc.State {
	// A run that execs another program, as a launcher does, is still the run.
	if t.Headless(name) {
		got, err := e.Sys.probe(id.PID)
		if err == nil && got.DefunctOf(id) {
			return proc.Dead
		}
		_, s := proc.Now(id, func(int) (proc.Ident, error) { return got, err })
		return s
	}
	return host.Alive(t.addr(name), id)
}

// StartHeadless runs headless seat name's harness once, its own process group, in the seat's
// tree with the seat's env, its stdout and stderr to the seat's headless.out, and writes its
// ident. The caller holds the task's flock and reaps the run with wait.
func StartHeadless(e Env, t *Task, name string) (wait func() error, err error) {
	s, err := t.seat(name)
	if err != nil {
		return nil, err
	}
	a, err := harness.Load(s.Harness, e.Home.Harnesses())
	if err != nil {
		return nil, err
	}
	sp := t.harnessSpawn(name, s)
	env, err := t.seatEnv(e, name, s, a, sp)
	if err != nil {
		return nil, err
	}
	argv, err := a.Argv(sp)
	if err != nil {
		return nil, err
	}
	if argv[0], err = store.LookPath(argv[0], env["PATH"]); err != nil {
		return nil, &refusal.Refusal{Why: fmt.Sprintf("seat %s cannot run %s, which is not an executable on the filtered PATH", t.tag(name), a.Command[0]), Step: "install it, then run munsu restart " + t.tag(name)}
	}
	f, err := t.dir.OpenFile(t.SeatDir(name).HeadlessOut(), os.O_CREATE|os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var list []string
	for k, v := range env {
		list = append(list, k+"="+v)
	}
	pid, wait, err := proc.Start(argv, list, sp.Cwd, f)
	if err != nil {
		return nil, err
	}
	id, err := e.Sys.probe(pid)
	if err == nil {
		id.Program = a.Command[0]
		err = t.dir.WriteYAML(t.SeatDir(name).Ident(), id)
	}
	if err != nil {
		e.Sys.kill(-pid, syscall.SIGKILL)
		wait()
		return nil, err
	}
	return wait, nil
}
