package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/proc"
)

// A live agent speaks through files in LiveRun.RunDir, not through pipes of munsu's, so that it
// works on when munsu ends and the next munsu takes it back:
//
//	in    a FIFO, its stdin. The agent has it open for writing too, so it never ends.
//	out   its stdout, only ever appended to, which munsu follows by offset.
//	err   its stderr.
//	here  a FIFO munsu has open for reading while it drives the agent. To open it for writing
//	      fails with ENXIO once that munsu is gone, however it went.
const (
	liveIn   = "in"
	liveOut  = "out"
	liveErr  = "err"
	liveHere = "here"
)

const (
	// livePoll is how often out is looked at.
	livePoll = 50 * time.Millisecond
	// liveProbe is how often an agent that is no child of this munsu is looked for.
	liveProbe = 500 * time.Millisecond
	// liveKeep is how much is read before the mark moves and the disk of what is read is given back.
	liveKeep = 8 << 20
	// liveBlock is what a hole in out is a multiple of.
	liveBlock = 64 << 10
	// liveErrMax bounds err, whose end alone is ever read.
	liveErrMax = 1 << 20
)

// LiveEnv holds the LiveGuard of a live agent as JSON, in its environment.
const LiveEnv = "MUNSU_LIVE"

// LiveGuard bounds an agent that no munsu drives, and the agent holds itself to it, as no other
// process is sure to be there: pi by munsu's own extension pi-live.ts. Each Tick it looks whether
// Dir/here has a reader, and ends itself with SIGTERM once it had none for Idle with no turn
// going, or for All whatever it does, or once its output takes more than Bytes of disk.
// The times are in milliseconds.
type LiveGuard struct {
	Dir   string `json:"dir"`
	Idle  int64  `json:"idle"`
	All   int64  `json:"all"`
	Tick  int64  `json:"tick"`
	Bytes int64  `json:"bytes"`
}

var liveGuard = LiveGuard{Idle: (10 * time.Minute).Milliseconds(), All: (24 * time.Hour).Milliseconds(), Tick: 5000, Bytes: 512 << 20}

func (g LiveGuard) env(dir string) string {
	if g == (LiveGuard{}) {
		g = liveGuard
	}
	g.Dir = dir
	b, _ := json.Marshal(g)
	return LiveEnv + "=" + string(b)
}

// LiveMark is how far munsu has taken an agent's output, and what of it is still open there.
type LiveMark struct {
	Offset int64
	Busy   bool
	// Failed is why the agent's last answer failed.
	Failed  string
	Dialogs []Dialog
	// Answering is the title of a dialog whose answer was going out: the agent may have it or not.
	Answering string
}

// makeRunDir makes dir anew with its two FIFOs and its two empty files.
func makeRunDir(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	for _, n := range []string{liveIn, liveHere} {
		if err := syscall.Mkfifo(filepath.Join(dir, n), 0o600); err != nil {
			return &fs.PathError{Op: "mkfifo", Path: filepath.Join(dir, n), Err: err}
		}
	}
	for _, n := range []string{liveOut, liveErr} {
		f, err := os.OpenFile(filepath.Join(dir, n), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		f.Close()
	}
	return nil
}

// openRun opens name in dir with flag. It follows no link, and takes only what makeRunDir made:
// this user's alone, and of the kind it should be.
func openRun(dir, name string, flag int) (*os.File, error) {
	ours := func(fi fs.FileInfo, want fs.FileMode, p string) error {
		if st, ok := fi.Sys().(*syscall.Stat_t); fi.Mode() != want || !ok || int(st.Uid) != os.Getuid() {
			return fmt.Errorf("%s is not what munsu made there: mode %v, want %v of this user", p, fi.Mode(), want)
		}
		return nil
	}
	fi, err := os.Lstat(dir)
	if err == nil {
		err = ours(fi, fs.ModeDir|0o700, dir)
	}
	if err != nil {
		return nil, err
	}
	p, want := filepath.Join(dir, name), fs.FileMode(0o600)
	if name == liveIn || name == liveHere {
		want |= fs.ModeNamedPipe
	}
	f, err := os.OpenFile(p, flag|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if fi, err = f.Stat(); err == nil {
		err = ours(fi, want, p)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// liveFiles are munsu's own ends of an agent's files.
type liveFiles struct{ in, out, err, here *os.File }

func (l *liveFiles) close() {
	for _, f := range []*os.File{l.in, l.out, l.err, l.here} {
		if f != nil {
			f.Close()
		}
	}
}

// openLive opens munsu's ends in dir. An agent that is gone has no reader for in, so none is
// opened then.
func openLive(dir string, gone bool) (f liveFiles, err error) {
	open := func(to **os.File, name string, flag int) {
		if err == nil {
			*to, err = openRun(dir, name, flag)
		}
	}
	open(&f.out, liveOut, os.O_RDWR)
	open(&f.err, liveErr, os.O_RDWR)
	if !gone {
		open(&f.here, liveHere, os.O_RDONLY)
		open(&f.in, liveIn, os.O_WRONLY)
	}
	if err != nil {
		f.close()
	}
	return f, err
}

// stdio opens the agent's ends in dir.
func stdio(dir string) (in, out, errs *os.File, err error) {
	if in, err = openRun(dir, liveIn, os.O_RDWR); err == nil {
		if out, err = openRun(dir, liveOut, os.O_WRONLY|os.O_APPEND); err == nil {
			errs, err = openRun(dir, liveErr, os.O_WRONLY|os.O_APPEND)
		}
	}
	if err == nil {
		// The agent reads its stdin as a harness reads any pipe: waiting.
		err = syscall.SetNonblock(int(in.Fd()), false)
	}
	return in, out, errs, err
}

// feed writes all of b to the FIFO f within wait. It never blocks in the write: on darwin a reader
// that waits in kqueue is not woken by a writer blocked on a full FIFO.
func feed(f *os.File, b []byte, wait time.Duration) error {
	for until := time.Now().Add(wait); ; time.Sleep(5 * time.Millisecond) {
		// Where the runtime polls the FIFO itself, its write waits to the deadline too.
		f.SetWriteDeadline(until)
		n, err := f.Write(b)
		if b = b[n:]; len(b) == 0 {
			return nil
		}
		if !errors.Is(err, syscall.EAGAIN) || time.Now().After(until) {
			return err
		}
	}
}

// runs reports whether id's process is there still. It errs when that cannot be told.
func runs(id proc.Ident) (bool, error) {
	now, err := proc.Probe(id.PID)
	if errors.Is(err, proc.ErrNoProcess) {
		return false, nil
	}
	return err == nil && now.SameStart(id) && !now.Defunct, err
}

// leads reports whether id's process is there still, and errs too when it does not lead its own
// process group, as each agent does.
func leads(id proc.Ident) (bool, error) {
	on, err := runs(id)
	if err != nil || !on {
		return false, err
	}
	if g, err := syscall.Getpgid(id.PID); err != nil || g != id.PID {
		return false, fmt.Errorf("pid %d is not the leader of its own process group", id.PID)
	}
	return true, nil
}
