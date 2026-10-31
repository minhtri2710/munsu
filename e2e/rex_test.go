package e2e

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
)

// TestRexLive is the §8 rex live check, on a private Rex server: a block's label survives its
// program's OSC title writes, Alive and Kill accept only the recorded program, a closed block's
// id never resolves again, a session labelled munsu without the record is never used or touched,
// Kill closes the block, a kept dead block reads its last screen and pid 0, and Read's visible
// part is the block's rows. It posts no notification.
func TestRexLive(t *testing.T) {
	present(t, "rex")
	root, err := os.MkdirTemp(runs, "")
	if err == nil {
		root, err = filepath.EvalSymlinks(root)
	}
	if err != nil {
		t.Fatal(err)
	}
	madeRoot(root)
	if err := record(filepath.Join(root, "owner"), os.Getpid()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := end(root); err != nil {
			t.Errorf("end %s: %v", root, err)
		}
	})
	home := filepath.Join(root, "h")
	bin, _ := exec.LookPath("rex")
	for _, err := range []error{os.MkdirAll(filepath.Join(home, ".munsu"), 0o700), os.MkdirAll(filepath.Join(root, "state"), 0o700),
		os.WriteFile(filepath.Join(root, "empty.lua"), nil, 0o600)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	env := []string{"HOME=" + home, "PATH=/usr/bin:/bin:/usr/sbin:/sbin", "USER=" + os.Getenv("USER"), "LOGNAME=" + os.Getenv("USER"),
		"SHELL=/bin/sh", "TERM=xterm-256color", "LANG=en_US.UTF-8"}
	srv := "unix://" + filepath.Join(root, "s.sock")
	rex := func(args ...string) ([]byte, error) {
		c := exec.Command(bin, append([]string{"-S", srv, "--autostart=false"}, args...)...)
		c.Env = env
		out, err := c.Output()
		if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
			err = fmt.Errorf("rex %s: %w: %s", strings.Join(args, " "), err, ee.Stderr)
		}
		return out, err
	}
	rexJSON := func(v any, args ...string) {
		t.Helper()
		out, err := rex(args...)
		if err == nil {
			err = json.Unmarshal(out, v)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	until := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(15 * time.Second); !ok(); time.Sleep(100 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("no %s within 15s", what)
			}
		}
	}

	c := exec.Command(bin, "server", "run", "--listen", srv, "--state-dir", filepath.Join(root, "state"), "--config", filepath.Join(root, "empty.lua"))
	c.Env, c.Dir = env, home
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	go c.Wait()
	if err := record(filepath.Join(root, "server"), c.Process.Pid); err != nil {
		t.Fatal(err)
	}
	// Registered after end, so it runs first: a stopped server ends its blocks' processes.
	t.Cleanup(func() { rex("server", "stop") })
	// Only this server's own pid in its answer proves no call reaches another server.
	until("an answer from the private rex server", func() bool {
		var who struct{ PID int }
		out, err := rex("whoami", "--json")
		return err == nil && json.Unmarshal(out, &who) == nil && who.PID == c.Process.Pid
	})

	t.Setenv("REX_SERVER", srv)
	host, err := pane.New("rex", filepath.Join(home, ".munsu"))
	if err != nil {
		t.Fatal(err)
	}
	const a, b, d = "live/a", "live/b", "live/d"
	type block struct {
		BlockID string `json:"block_id"`
		Label   string
	}
	blocks := func(session string) (bs []block) {
		var ls struct{ Blocks []block }
		rexJSON(&ls, "block", "ls", "-s", session, "--json")
		return ls.Blocks
	}
	// A session labelled munsu without the record, holding a block under a seat's label.
	var decoy struct {
		SessionID string `json:"session_id"`
		Windows   []struct {
			Blocks []string `json:"block_ids"`
		} `json:"initial_windows"`
	}
	rexJSON(&decoy, "new", "munsu", "-c", root, "--shell=none", "--keep-open", "--json", "--", "/bin/sleep", "600")
	if _, err := rex("block", "rename", "-s", decoy.SessionID, decoy.Windows[0].Blocks[0], a); err != nil {
		t.Fatal(err)
	}
	session := func() string {
		data, _ := os.ReadFile(filepath.Join(home, ".munsu", "rex.yaml"))
		_, s, _ := strings.Cut(string(data), "place: ")
		return strings.TrimSpace(s)
	}
	blockOf := func(tag string) string {
		for _, bl := range blocks(session()) {
			if bl.Label == tag {
				return bl.BlockID
			}
		}
		return ""
	}
	spawn := func(tag, script string) pane.Ident {
		t.Helper()
		pid, err := host.Spawn(tag, root, "", []string{"sh", "-c", script + "; exec sleep 60"})
		if err != nil {
			t.Fatal(err)
		}
		var id pane.Ident
		until("block "+tag+" running sleep", func() bool {
			p, err := host.PanePID(tag, pane.Ident{PID: pid})
			if err == nil {
				id, err = pane.Probe(p)
			}
			return err == nil && strings.HasPrefix(id.Program, "sleep ")
		})
		id.Program = "sleep"
		return id
	}

	id := spawn(a, `i=1; while [ $i -le 100 ]; do echo L$i; i=$((i+1)); done; printf '\033]0;`+b+`\007\033]2;`+b+`\007'`)
	if s := session(); s == "" || s == decoy.SessionID {
		t.Fatalf("seats went into session %q; the unrecorded munsu session is %s", s, decoy.SessionID)
	}
	ba := blockOf(a)
	if pid, err := host.PanePID(a, id); err != nil || pid != id.PID {
		t.Fatalf("label %s after OSC title writes: pid %d, %v", a, pid, err)
	}
	if _, err := host.PanePID(b, id); err == nil {
		t.Fatalf("an OSC title set to %s resolves as that label", b)
	}
	if pid, err := host.PanePID("lead:"+ba, pane.Ident{}); err != nil || pid != id.PID {
		t.Fatalf("lead:%s resolves to pid %d, %v", ba, pid, err)
	}
	var size struct{ Rows int }
	rexJSON(&size, "block", "call", "-s", session(), "-b", ba, "size")
	// The cursor's row below L100 is blank, so the screen shows rows-1 lines, L101-rows to L100.
	if s, err := host.Read(a, id, 0); err != nil || size.Rows < 3 || len(s.Shown()) != size.Rows-1 ||
		s.Shown()[0] != "L"+strconv.Itoa(102-size.Rows) || s.Shown()[size.Rows-2] != "L100" || len(s.Lines) != s.Visible {
		t.Fatalf("Read of %d rows = %q, shown %q, %v; want L%d to L100 shown and no scrollback", size.Rows, s.Lines, s.Shown(), err, 102-size.Rows)
	}
	if s, _ := host.Read(a, id, 5); len(s.Lines) != s.Visible+5 || s.Lines[0] != "L"+strconv.Itoa(97-size.Rows) {
		t.Fatalf("Read with 5 lines of scrollback = %q", s.Lines)
	}
	if st := host.Alive(a, id); st != pane.Alive {
		t.Fatalf("recorded program sleep reads %v", st)
	}
	other := id
	other.Program = "claude"
	if st := host.Alive(a, other); st != pane.Dead {
		t.Fatalf("another program reads %v", st)
	}
	if err := host.Kill(a, other); !errors.Is(err, pane.ErrMismatch) {
		t.Fatalf("Kill with another program: %v", err)
	}
	if err := host.Kill(a, id); err != nil {
		t.Fatal(err)
	}
	if _, err := host.PanePID("lead:"+ba, pane.Ident{}); !errors.Is(err, pane.ErrGone) {
		t.Fatalf("closed block %s resolves: %v", ba, err)
	}
	if blockOf(a) != "" {
		t.Fatalf("Kill left block %s under %s", ba, a)
	}

	idb := spawn(b, "true")
	if bb := blockOf(b); bb == "" || bb == ba {
		t.Fatalf("block %q after %s closed", bb, ba)
	}
	pid, err := host.Spawn(d, root, "", []string{"sh", "-c", "echo last words; exit 3"})
	if err != nil {
		t.Fatal(err)
	}
	until("block "+d+" dead and kept", func() bool { p, err := host.PanePID(d, pane.Ident{PID: pid}); return err == nil && p == 0 })
	if s, err := host.Read(d, pane.Ident{PID: pid}, 10); err != nil || !strings.Contains(strings.Join(s.Lines, "\n"), "last words") {
		t.Fatalf("the dead block's last screen = %q, %v", s.Lines, err)
	}
	if err := host.Kill(d, pane.Ident{PID: pid}); err != nil || blockOf(d) != "" {
		t.Fatalf("Kill of the dead block: %v, block %q left", err, blockOf(d))
	}
	if st := host.Alive(b, idb); st != pane.Alive {
		t.Fatalf("seat %s reads %v after %s and %s were killed", b, st, a, d)
	}
	if err := host.Kill(b, idb); err != nil {
		t.Fatal(err)
	}
	if bs := blocks(decoy.SessionID); len(bs) != 1 || bs[0].BlockID != decoy.Windows[0].Blocks[0] || bs[0].Label != a {
		t.Fatalf("the unrecorded munsu session %s was touched: %+v", decoy.SessionID, bs)
	}
}
