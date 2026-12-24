package desktop

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var localAddress = regexp.MustCompile(`^Open the workbench: (http://127[.]0[.]0[.]1:([1-9][0-9]{0,4})/)$`)

// Run starts the sibling serve on its own ephemeral loopback port. The launcher alone
// holds the write end of stdin, so serve also stops if its parent dies without notice.
func Run(ctx context.Context) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return err
	}
	opener := "xdg-open"
	if goos == "darwin" {
		opener = "/usr/bin/open"
	}
	return launch(ctx, filepath.Join(filepath.Dir(exe), "munsu"), opener)
}

func launch(ctx context.Context, binary, opener string) error {
	childCtx, stop := context.WithCancel(ctx)
	defer stop()
	cmd := exec.CommandContext(childCtx, binary, "serve", "--listen", "127.0.0.1:0", "--parent-stdin")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	// serve sends diagnostics to stderr and its address to stdout.
	cmd.Stderr = os.Stderr
	parent, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer parent.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer out.Close()
	if err := cmd.Start(); err != nil {
		return err
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		stop()
		return errors.Join(errors.New("serve did not report a local address"), cmd.Wait())
	}
	exited := make(chan error, 1)
	go func() {
		_, _ = io.Copy(io.Discard, out)
		exited <- cmd.Wait()
	}()
	at, err := address(strings.TrimSpace(line))
	if err != nil {
		stop()
		return errors.Join(err, <-exited)
	}
	fmt.Fprintln(os.Stderr, "munsu desktop:", at, "(run the watcher separately)")
	opened := make(chan error, 1)
	go func() { opened <- exec.CommandContext(childCtx, opener, at).Run() }()
	select {
	case err = <-exited:
		stop()
		<-opened
	case err = <-opened:
		if err != nil {
			stop()
		}
		err = errors.Join(err, <-exited)
	}
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// address is the workbench's address in the line serve prints of it.
func address(line string) (string, error) {
	match := localAddress.FindStringSubmatch(line)
	if match == nil {
		return "", errors.New("invalid local workbench address")
	}
	if _, err := strconv.ParseUint(match[2], 10, 16); err != nil {
		return "", errors.New("invalid local port")
	}
	return match[1], nil
}
