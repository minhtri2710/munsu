package proc

import (
	"bytes"
	"os"
	"os/exec"
	"sync"
	"time"
)

// Output runs c, whose Stdout and Stderr must be unset, and returns what it wrote to them and
// Wait's error. A child c leaves behind can hold the pipes open past c's exit, so the read ends
// at EOF or grace after c exits, whichever is first: a held pipe neither hangs Output, whatever
// c's context, nor fails a c that exited 0, and what reaches it later is dropped.
func Output(c *exec.Cmd, grace time.Duration) (stdout, stderr []byte, err error) {
	var rs, ws [2]*os.File
	for i := range rs {
		if rs[i], ws[i], err = os.Pipe(); err != nil {
			for _, w := range ws[:i] {
				w.Close()
			}
			return nil, nil, err
		}
		defer rs[i].Close()
	}
	c.Stdout, c.Stderr = ws[0], ws[1]
	err = c.Start()
	ws[0].Close()
	ws[1].Close()
	if err != nil {
		return nil, nil, err
	}
	var bufs [2]bytes.Buffer
	var wg sync.WaitGroup
	for i := range rs {
		wg.Go(func() { bufs[i].ReadFrom(rs[i]) })
	}
	read := make(chan struct{})
	go func() { wg.Wait(); close(read) }()
	err = c.Wait()
	select {
	case <-read:
	case <-time.After(grace):
		for _, r := range rs {
			r.SetReadDeadline(time.Unix(1, 0))
		}
		<-read
	}
	return bufs[0].Bytes(), bufs[1].Bytes(), err
}
