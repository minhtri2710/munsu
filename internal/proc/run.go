package proc

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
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

// Run runs c as c.Run does, copying what it writes to c.Stdout and c.Stderr, which must be
// distinct writers or nil, through pipes of its own. A child c leaves behind can hold the pipes
// open past c's exit, so the copy ends at EOF or grace after c exits, whichever is first: a held
// pipe neither hangs Run, whatever c's context, nor fails a c that exited 0, and what reaches it
// later is dropped.
func Run(c *exec.Cmd, grace time.Duration) error {
	var rs, ws []*os.File
	var dsts []io.Writer
	for _, dst := range []*io.Writer{&c.Stdout, &c.Stderr} {
		if *dst == nil {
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
	}
	return err
}
