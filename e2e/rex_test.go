package e2e

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
)

// rexProfile is the sandbox profile every Rex process of the live check runs under; the rex-host
// proofs read this same file.
const rexProfile = "testdata/rex.sb"

// sandboxExec is the one sandbox-exec the controls and the wrapper run, not whatever PATH finds.
const sandboxExec = "/usr/bin/sandbox-exec"

var humanDirs = regexp.MustCompile(`\((human|darwin-cache|darwin-temp) "(/[^"]+)"\)`)

// humanBases are the Human's dirs the profile's parameters name, by the helper that uses each: the login
// home, from the user database and never $HOME, which a lane may point elsewhere, and the per-user cache
// and temp dirs under /var/folders, which confstr gives whatever HOME and TMPDIR say. Symlinks are
// resolved and there is no trailing slash, as the sandbox matches real paths.
func humanBases() (map[string]string, map[string]string, error) {
	u, err := user.Current()
	if err != nil {
		return nil, nil, fmt.Errorf("the user database has no home for this user: %w", err)
	}
	if u.HomeDir == "" {
		return nil, nil, errors.New("the user database gives an empty home")
	}
	home, err := filepath.EvalSymlinks(u.HomeDir)
	if err != nil {
		return nil, nil, err
	}
	bases, params := map[string]string{"human": home}, map[string]string{"HUMAN_HOME": home}
	for helper, c := range map[string][2]string{"darwin-cache": {"HUMAN_DARWIN_CACHE", "DARWIN_USER_CACHE_DIR"}, "darwin-temp": {"HUMAN_DARWIN_TEMP", "DARWIN_USER_TEMP_DIR"}} {
		out, err := exec.Command("getconf", c[1]).Output()
		if err != nil {
			return nil, nil, fmt.Errorf("getconf %s: %w", c[1], err)
		}
		d, err := filepath.EvalSymlinks(strings.TrimSpace(string(out)))
		if err != nil {
			return nil, nil, err
		}
		bases[helper], params[c[0]] = d, d
	}
	return bases, params, nil
}

// humanRexDirs lists the Human's own Rex dirs and files that the profile fences: the paths of its
// (human "..."), (darwin-cache "...") and (darwin-temp "...") lines below the helper's base.
func humanRexDirs(profile string, bases map[string]string) ([]string, error) {
	data, err := os.ReadFile(profile)
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, m := range humanDirs.FindAllSubmatch(data, -1) {
		if d := bases[string(m[1])] + string(m[2]); !slices.Contains(dirs, d) {
			dirs = append(dirs, d)
		}
	}
	if len(dirs) == 0 {
		return nil, errors.New(profile + " fences no Human dir")
	}
	return dirs, nil
}

// rexWrite is one write control in a Human Rex dir: create, a file named with the run's token made
// directly in it, or modify, zero bytes appended to a regular file already there, so the file gains no
// byte even where the profile lets the write through; were the file removed between the walk and the
// append, the append would recreate it empty, and the control going through still fails the run.
type rexWrite struct {
	control, dir, path string
	refused            bool
	err                error
	out                []byte
}

// rexWrites runs the write controls through run, in order, on each of dirs that exists: create in a
// dir, and modify on the first regular file a sorted walk of it finds, or on the path itself when it is
// a file. A create that went through is removed at once by its path, and no dir after one where a
// control went through is tried. bare lists the dirs that hold no regular file.
func rexWrites(run func(argv ...string) ([]byte, error), dirs []string, token string) (writes []rexWrite, bare []string, err error) {
	sh := func(script, path string) ([]byte, error) { return run("/bin/sh", "-c", script, "sh", path) }
	for _, d := range dirs {
		fi, err := os.Lstat(d)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return writes, bare, err
		}
		if !fi.IsDir() && !fi.Mode().IsRegular() {
			// The profile matches resolved paths, so a deny on a symlink's own path need not cover its target.
			return writes, bare, fmt.Errorf("%s is neither a dir nor a regular file (%s): no write control proves it denied", d, fi.Mode().Type())
		}
		n := len(writes)
		if fi.IsDir() {
			p := filepath.Join(d, token)
			out, err := sh(`set -C; : > "$1"`, p)
			writes = append(writes, rexWrite{"create", d, p, err != nil && strings.Contains(string(out), "not permitted"), err, out})
			if err == nil {
				if err := os.Remove(p); err != nil {
					return writes, bare, fmt.Errorf("the create control in %s went through and %s stays: %w", d, p, err)
				}
			}
		}
		file := ""
		err = filepath.WalkDir(d, func(p string, e fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if e.Type().IsRegular() {
				file = p
				return fs.SkipAll
			}
			return nil
		})
		if err != nil {
			return writes, bare, err
		}
		if file == "" {
			bare = append(bare, d)
		} else {
			out, err := sh(`: >> "$1"`, file)
			writes = append(writes, rexWrite{"modify", d, file, err != nil && strings.Contains(string(out), "not permitted"), err, out})
		}
		for _, w := range writes[n:] {
			if w.err == nil {
				return writes, bare, nil
			}
		}
	}
	return writes, bare, nil
}

// tokenPaths is the paths under dirs whose name contains token: names only, no contents.
func tokenPaths(dirs []string, token string) ([]string, error) {
	var found []string
	for _, d := range dirs {
		err := filepath.WalkDir(d, func(p string, e fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if strings.Contains(e.Name(), token) {
				found = append(found, p)
			}
			return nil
		})
		if err != nil {
			return found, err
		}
	}
	return found, nil
}

var rexName = regexp.MustCompile(`(?i)^(rex|com\.superlogical\.)`)

// TestRexName: the names the profile fences in the darwin cache and temp dirs, and names that start
// with one, match; the temp dirs other tests make there do not.
func TestRexName(t *testing.T) {
	dirs, err := humanRexDirs(rexProfile, map[string]string{"human": "/h", "darwin-cache": "/c", "darwin-temp": "/t"})
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{"REX": true, "rex-4185865139": true, "com.superlogical.rex.4185865139": true,
		"TestDoctorExit4185865139": false, "TestDoctorExitproject_layout_a_built-in4249899124": false,
		"TestRexName123": false, "TestStopRefusalsunmerged_work3871414775": false, "go-build123": false}
	for _, d := range dirs {
		if !strings.HasPrefix(d, "/h/") {
			names[filepath.Base(d)] = true
		}
	}
	for n, want := range names {
		if got := rexName.MatchString(n); got != want {
			t.Errorf("rexName.MatchString(%q) = %v, want %v", n, got, want)
		}
	}
}

// topNames is the names directly in dir: nothing below them and no contents.
func topNames(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names, err
}

// shq quotes s for sh.
func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// TestRexLive is the rex live check, on a private Rex server: a block's label survives its
// program's OSC title writes, Alive and Kill accept only the recorded program, a closed block's
// id never resolves again, a session labelled munsu without the record is never used or touched,
// Kill closes the block, a kept dead block reads its last screen and pid 0, and Read's visible
// part is the block's rows. It posts no notification. The server and every client, the pane host's
// too, run under sandbox-exec with testdata/rex.sb. Before the run, a create and a modify in each of
// the Human's own Rex dirs that exists must be refused, while the same controls under a profile that
// permits writes go through in a scratch dir; after it, no path under those dirs carries the run's
// token.
func TestRexLive(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the rex live check runs under darwin's sandbox-exec; it does not apply on " + runtime.GOOS)
	}
	present(t, "rex")
	if _, err := os.Stat(sandboxExec); err != nil {
		t.Fatalf("%s is missing: %v; no Rex process runs outside it", sandboxExec, err)
	}
	profile, err := filepath.Abs(rexProfile)
	if err != nil {
		t.Fatal(err)
	}
	// Before any private TMPDIR: the profile's parameters come from the Human's own env.
	bases, params, err := humanBases()
	if err != nil {
		t.Fatal(err)
	}
	human := bases["human"]
	var define []string
	for _, k := range slices.Sorted(maps.Keys(params)) {
		define = append(define, "-D", k+"="+params[k])
	}
	dirs, err := humanRexDirs(profile, bases)
	if err != nil {
		t.Fatal(err)
	}
	token := "munsu-e2e-" + rand.Text()
	tops := []string{bases["darwin-cache"], bases["darwin-temp"]}
	topsBefore := map[string][]string{}
	for _, d := range tops {
		if topsBefore[d], err = topNames(d); err != nil {
			t.Fatal(err)
		}
	}
	// Registered first, so it runs last: after the server stopped and the root ended.
	t.Cleanup(func() {
		for _, d := range tops {
			names, err := topNames(d)
			if err != nil {
				t.Errorf("the names in %s after the run: %v", d, err)
			}
			for _, n := range names {
				switch {
				case slices.Contains(topsBefore[d], n):
				case rexName.MatchString(n):
					t.Errorf("%s gained the entry %s, whose name starts with rex or com.superlogical.", d, n)
				default:
					t.Logf("info: %s gained %s; other processes write there", d, n)
				}
			}
		}
		found, err := tokenPaths(dirs, token)
		if err != nil {
			t.Errorf("the names in the Human's Rex dirs after the run: %v", err)
		}
		for _, p := range found {
			t.Errorf("the Human's Rex path %s carries the run's token %s", p, token)
		}
	})
	sandboxed := func(argv ...string) ([]byte, error) {
		return exec.Command(sandboxExec, slices.Concat(define, []string{"-f", profile}, argv)...).CombinedOutput()
	}
	// The profile is in force: launchctl may not run, and the Human's dirs may not be read. A denied
	// path that is absent answers "no such file", so a read control proves its parameter only where the
	// path exists. LaunchAgents must exist: it proves HUMAN_HOME, which is why it is not optional. The
	// cache control exercises the getconf and EvalSymlinks code that HUMAN_DARWIN_TEMP shares, and the
	// names check below catches a created T/rex or T/com.superlogical.rex. No control creates a dir: the
	// write controls run only in a dir that exists, so with the deny off none makes T/rex in the Human's T/.
	ctl := [][]string{{"/bin/launchctl", "help"}}
	launchAgents := filepath.Join(human, "Library", "LaunchAgents")
	if _, err := os.Lstat(launchAgents); err != nil {
		t.Fatalf("%s is missing (%v): nothing proves HUMAN_HOME reaches the profile", launchAgents, err)
	}
	ctl = append(ctl, []string{"/bin/ls", launchAgents})
	for _, d := range []string{filepath.Join(human, "Library", "Application Support", "rex"), filepath.Join(bases["darwin-cache"], "com.superlogical.rex")} {
		if _, err := os.Lstat(d); err == nil {
			ctl = append(ctl, []string{"/bin/ls", d})
		}
	}
	for _, argv := range ctl {
		if out, err := sandboxed(argv...); err == nil || !strings.Contains(string(out), "not permitted") {
			t.Fatalf("%s under %s: not refused (%v): %s", argv[0], rexProfile, err, out)
		}
	}
	if !t.Run("writes go through without the deny", func(t *testing.T) {
		permit, scratch := filepath.Join(t.TempDir(), "permit.sb"), t.TempDir()
		kept := filepath.Join(scratch, "kept")
		for _, err := range []error{os.WriteFile(permit, []byte("(version 1)(allow default)\n"), 0o600), os.WriteFile(kept, []byte("kept"), 0o600)} {
			if err != nil {
				t.Fatal(err)
			}
		}
		writes, bare, err := rexWrites(func(argv ...string) ([]byte, error) {
			return exec.Command(sandboxExec, slices.Concat([]string{"-f", permit}, argv)...).CombinedOutput()
		}, []string{scratch}, token)
		if err != nil || len(bare) != 0 || len(writes) != 2 {
			t.Fatalf("the controls under %s: %+v, bare %v, %v", permit, writes, bare, err)
		}
		for i, c := range []string{"create", "modify"} {
			if w := writes[i]; w.control != c || w.err != nil || w.refused {
				t.Errorf("the %s control under %s did not go through: %s %s (%v): %s", c, permit, w.control, w.path, w.err, w.out)
			}
		}
		if writes[1].path != kept {
			t.Errorf("the modify control wrote %s, not %s", writes[1].path, kept)
		}
		if data, err := os.ReadFile(kept); err != nil || string(data) != "kept" {
			t.Errorf("%s after the modify control = %q, %v", kept, data, err)
		}
		if found, err := tokenPaths([]string{scratch}, token); err != nil || len(found) != 0 {
			t.Errorf("the create control's file was not removed: %v, %v", found, err)
		}
	}) {
		t.FailNow()
	}
	writes, bare, err := rexWrites(sandboxed, dirs, token)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range writes {
		if !w.refused {
			t.Fatalf("the %s control on %s in %s under %s: not refused (%v): %s", w.control, w.path, w.dir, rexProfile, w.err, w.out)
		}
	}
	for _, d := range bare {
		t.Logf("info: %s holds no regular file; the create control alone covers it", d)
	}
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
	rexBin, _ := exec.LookPath("rex")
	for _, err := range []error{os.MkdirAll(munsuOf(home).Root, 0o700), os.MkdirAll(filepath.Join(root, "state"), 0o700),
		os.MkdirAll(filepath.Join(root, "bin"), 0o700), os.MkdirAll(filepath.Join(root, "tmp"), 0o700),
		os.MkdirAll(filepath.Join(root, "run"), 0o700), os.MkdirAll(filepath.Join(root, "xdg"), 0o700),
		os.WriteFile(filepath.Join(root, "empty.lua"), nil, 0o600)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	env := []string{"HOME=" + home, "PATH=/usr/bin:/bin:/usr/sbin:/sbin", "USER=" + os.Getenv("USER"), "LOGNAME=" + os.Getenv("USER"),
		"SHELL=/bin/sh", "TERM=xterm-256color", "LANG=en_US.UTF-8", "TMPDIR=" + filepath.Join(root, "tmp"),
		"REX_RUNTIME_DIR=" + filepath.Join(root, "run"), "XDG_RUNTIME_DIR=" + filepath.Join(root, "xdg")}
	// The one rex this test and the pane host run: sandboxed, with env alone. It execs, so the server's
	// pid is the one Rex reports.
	script := "#!/bin/sh\nexec " + sandboxExec
	for _, a := range define {
		script += " " + shq(a)
	}
	script += " -f " + shq(profile) + " /usr/bin/env -i"
	for _, kv := range env {
		script += " " + shq(kv)
	}
	bin := filepath.Join(root, "bin", "rex")
	if err := os.WriteFile(bin, []byte(script+" "+shq(rexBin)+" \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(bin)+":"+os.Getenv("PATH"))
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
	exited := make(chan struct{})
	go func() { c.Wait(); close(exited) }()
	// Registered after end, so it runs first: a stopped server ends its blocks' processes. The
	// signal goes to the test's own child handle, which no reused pid can answer.
	t.Cleanup(func() {
		select {
		case <-exited:
			t.Errorf("rex server pid %d exited before the cleanup", c.Process.Pid)
			return
		default:
		}
		_, err := rex("server", "stop")
		if err == nil {
			select {
			case <-exited:
				return
			case <-time.After(10 * time.Second):
				err = errors.New("the server still runs 10s after it")
			}
		}
		kerr := c.Process.Kill()
		select {
		case <-exited:
			if kerr != nil {
				t.Errorf("rex server stop failed for server pid %d (%v), and it ended before the kill could signal it (%v)", c.Process.Pid, err, kerr)
			} else {
				t.Errorf("rex server stop did not end server pid %d (%v), so it was killed", c.Process.Pid, err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("rex server stop did not end server pid %d (%v), and it still runs 5s after a kill (%v)", c.Process.Pid, err, kerr)
		}
	})
	// Only this server's own pid in its answer proves no call reaches another server.
	until("an answer from the private rex server", func() bool {
		var who struct{ PID int }
		out, err := rex("whoami", "--json")
		return err == nil && json.Unmarshal(out, &who) == nil && who.PID == c.Process.Pid
	})
	// Recorded only now that the pid runs the Rex server, past the wrapper's execs: a later run's end
	// can end a killed run's server only through a record that proof reads as Alive.
	srvRecord := filepath.Join(root, "server")
	if err := record(srvRecord, c.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if id, err := readIdent(srvRecord); err != nil || state(id) != proc.Alive {
		t.Fatalf("the server record %+v reads %v, not Alive: %v", id, state(id), err)
	}

	t.Setenv("REX_SERVER", srv)
	if p, _ := exec.LookPath("rex"); p != bin {
		t.Fatalf("the pane host would run %s, not the sandboxed %s", p, bin)
	}
	host, err := pane.New("rex", munsuOf(home))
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
		data, _ := os.ReadFile(munsuOf(home).RexRecord())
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
	spawn := func(tag, script string) proc.Ident {
		t.Helper()
		pid, err := host.Spawn(pane.SeatAddr(tag), root, "", []string{"sh", "-c", script + "; exec sleep 60"})
		if err != nil {
			t.Fatal(err)
		}
		var id proc.Ident
		until("block "+tag+" running sleep", func() bool {
			p, err := host.PanePID(pane.SeatAddr(tag), proc.Ident{PID: pid})
			if err == nil {
				id, err = proc.Probe(p)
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
	if pid, err := host.PanePID(pane.SeatAddr(a), id); err != nil || pid != id.PID {
		t.Fatalf("label %s after OSC title writes: pid %d, %v", a, pid, err)
	}
	if _, err := host.PanePID(pane.SeatAddr(b), id); err == nil {
		t.Fatalf("an OSC title set to %s resolves as that label", b)
	}
	if pid, err := host.PanePID(pane.LeadAddr(ba), proc.Ident{}); err != nil || pid != id.PID {
		t.Fatalf("lead:%s resolves to pid %d, %v", ba, pid, err)
	}
	var size struct{ Rows int }
	rexJSON(&size, "block", "call", "-s", session(), "-b", ba, "size")
	// The cursor's row below L100 is blank, so the screen shows rows-1 lines, L101-rows to L100.
	if s, err := host.Read(pane.SeatAddr(a), id, 0); err != nil || size.Rows < 3 || len(s.Shown()) != size.Rows-1 ||
		s.Shown()[0] != "L"+strconv.Itoa(102-size.Rows) || s.Shown()[size.Rows-2] != "L100" || len(s.Lines) != s.Visible {
		t.Fatalf("Read of %d rows = %q, shown %q, %v; want L%d to L100 shown and no scrollback", size.Rows, s.Lines, s.Shown(), err, 102-size.Rows)
	}
	if s, _ := host.Read(pane.SeatAddr(a), id, 5); len(s.Lines) != s.Visible+5 || s.Lines[0] != "L"+strconv.Itoa(97-size.Rows) {
		t.Fatalf("Read with 5 lines of scrollback = %q", s.Lines)
	}
	if st := host.Alive(pane.SeatAddr(a), id); st != proc.Alive {
		t.Fatalf("recorded program sleep reads %v", st)
	}
	other := id
	other.Program = "claude"
	if st := host.Alive(pane.SeatAddr(a), other); st != proc.Dead {
		t.Fatalf("another program reads %v", st)
	}
	if err := host.Kill(pane.SeatAddr(a), other); !errors.Is(err, pane.ErrMismatch) {
		t.Fatalf("Kill with another program: %v", err)
	}
	if err := host.Kill(pane.SeatAddr(a), id); err != nil {
		t.Fatal(err)
	}
	if _, err := host.PanePID(pane.LeadAddr(ba), proc.Ident{}); !errors.Is(err, pane.ErrGone) {
		t.Fatalf("closed block %s resolves: %v", ba, err)
	}
	if blockOf(a) != "" {
		t.Fatalf("Kill left block %s under %s", ba, a)
	}

	idb := spawn(b, "true")
	if bb := blockOf(b); bb == "" || bb == ba {
		t.Fatalf("block %q after %s closed", bb, ba)
	}
	pid, err := host.Spawn(pane.SeatAddr(d), root, "", []string{"sh", "-c", "echo last words; exit 3"})
	if err != nil {
		t.Fatal(err)
	}
	until("block "+d+" dead and kept", func() bool {
		p, err := host.PanePID(pane.SeatAddr(d), proc.Ident{PID: pid})
		return err == nil && p == 0
	})
	if s, err := host.Read(pane.SeatAddr(d), proc.Ident{PID: pid}, 10); err != nil || !strings.Contains(strings.Join(s.Lines, "\n"), "last words") {
		t.Fatalf("the dead block's last screen = %q, %v", s.Lines, err)
	}
	if err := host.Kill(pane.SeatAddr(d), proc.Ident{PID: pid}); err != nil || blockOf(d) != "" {
		t.Fatalf("Kill of the dead block: %v, block %q left", err, blockOf(d))
	}
	if st := host.Alive(pane.SeatAddr(b), idb); st != proc.Alive {
		t.Fatalf("seat %s reads %v after %s and %s were killed", b, st, a, d)
	}
	if err := host.Kill(pane.SeatAddr(b), idb); err != nil {
		t.Fatal(err)
	}
	if bs := blocks(decoy.SessionID); len(bs) != 1 || bs[0].BlockID != decoy.Windows[0].Blocks[0] || bs[0].Label != a {
		t.Fatalf("the unrecorded munsu session %s was touched: %+v", decoy.SessionID, bs)
	}
}
