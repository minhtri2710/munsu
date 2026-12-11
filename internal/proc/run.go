package proc

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// Output runs c as c.Output does, through Run: it returns stdout, and a failed c's stderr is in
// its ExitError unless c.Stderr takes it.
func Output(c *exec.Cmd, grace time.Duration) ([]byte, error) {
	var out, stderr bytes.Buffer
	c.Stdout = &out
	kept := c.Stderr == nil
	if kept {
		c.Stderr = &stderr
	}
	err := Run(c, grace)
	if ee := (*exec.ExitError)(nil); kept && errors.As(err, &ee) {
		ee.Stderr = stderr.Bytes()
	}
	return out.Bytes(), err
}

// Run runs c as c.Run does, copying what it writes to c.Stdout and c.Stderr through pipes of its
// own, one for both when they are one writer, as exec gives them. A child c leaves behind can hold
// the pipes open past c's exit, so the copy waits for EOF at most grace after c exits; then it
// stops and drains what the pipes hold, which is every byte c wrote that the copy has not read
// yet, since c has exited. A held pipe neither hangs Run, whatever c's context, nor fails a c
// that exited 0, and c's own output is whole; what a child writes after the drain is dropped.
// A c.Stdin that is no file is fed through a pipe of Run's own too, which Run closes once c
// exits, so a child holding stdin cannot hold Run on a write c never read.
func Run(c *exec.Cmd, grace time.Duration) error {
	var in *os.File
	var fed chan struct{}
	if src := c.Stdin; src != nil {
		if _, ok := src.(*os.File); !ok {
			r, w, err := os.Pipe()
			if err != nil {
				return err
			}
			c.Stdin, in, fed = r, w, make(chan struct{})
			defer r.Close()
			go func() { io.Copy(w, src); w.Close(); close(fed) }()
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
	err := c.Start()
	for _, w := range ws {
		w.Close()
	}
	if in != nil {
		c.Stdin.(*os.File).Close()
		// c has exited or never started: what it did not read is no one's, so a write still
		// blocked on a pipe a child holds stops here.
		defer func() { in.SetWriteDeadline(time.Unix(1, 0)); <-fed }()
	}
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	for i, r := range rs {
		wg.Go(func() { io.Copy(dsts[i], r) })
	}
	copied := make(chan struct{})
	go func() { wg.Wait(); close(copied) }()
	err = c.Wait()
	select {
	case <-copied:
	case <-time.After(grace):
		for _, r := range rs {
			r.SetReadDeadline(time.Unix(1, 0))
		}
		<-copied
		for i, r := range rs {
			drain(r, dsts[i])
		}
	}
	return err
}

// maxDrain bounds a drain: no pipe holds more, so a child that keeps writing cannot hold it.
const maxDrain = 1 << 20

// drain copies to w what r holds now, reading without blocking until it is empty or at EOF.
func drain(r *os.File, w io.Writer) {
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
				w.Write(p[:k])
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

// same is whether a and b are one writer; writers of an uncomparable type are not.
func same(a, b io.Writer) (eq bool) {
	defer func() { recover() }()
	return a == b
}
