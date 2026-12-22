package desktop

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"html"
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

const lifetime = 5 * time.Minute

var localLink = regexp.MustCompile(`^Open the workbench: (http://127[.]0[.]0[.]1:([1-9][0-9]{0,4}))/open[?]code=[A-Z2-7]{26}$`)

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
	// serve sends diagnostics to stderr and the one-time link only to stdout.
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
	file, err := redirect(strings.TrimSpace(line))
	if err != nil {
		stop()
		return errors.Join(err, <-exited)
	}
	defer os.Remove(file)
	timer := time.AfterFunc(lifetime, func() { os.Remove(file) })
	defer timer.Stop()
	opened := make(chan error, 1)
	go func() { opened <- exec.CommandContext(childCtx, opener, file).Run() }()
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

// Keep the login code off the opener's command line. A file left by an ungraceful
// exit can only name a dead server; reap expired files on the next launch.
func redirect(line string) (string, error) {
	match := localLink.FindStringSubmatch(line)
	if match == nil {
		return "", errors.New("invalid local workbench link")
	}
	if _, err := strconv.ParseUint(match[2], 10, 16); err != nil {
		return "", errors.New("invalid local port")
	}
	dir := filepath.Join(os.TempDir(), fmt.Sprintf("munsu-desktop-%d", os.Getuid()))
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	st, err := os.Lstat(dir)
	if err != nil || !st.IsDir() || st.Mode().Perm() != 0o700 || int(st.Sys().(*syscall.Stat_t).Uid) != os.Getuid() {
		return "", errors.New("desktop temporary directory is not private")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "open-") && strings.HasSuffix(entry.Name(), ".html") {
			if info, err := entry.Info(); err == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) >= lifetime {
				os.Remove(filepath.Join(dir, entry.Name()))
			}
		}
	}
	f, err := os.CreateTemp(dir, "open-*.html")
	if err != nil {
		return "", err
	}
	link := strings.TrimPrefix(line, "Open the workbench: ")
	_, err = fmt.Fprintf(f, `<!doctype html><meta name="referrer" content="no-referrer"><meta http-equiv="refresh" content="0;url=%s"><title>munsu</title>Opening munsu. Run the watcher separately.`, html.EscapeString(link))
	if err = errors.Join(err, f.Close()); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	fmt.Fprintln(os.Stderr, "munsu desktop:", match[1], "(run the watcher separately)")
	return f.Name(), nil
}
