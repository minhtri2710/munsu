package proc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/minhtri2710/munsu/internal/testwait"
)

func put(t *testing.T, root, name, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestParseProcessTable(t *testing.T) {
	id, err := parsePS(7, []byte("Mon Oct  5 09:01:02 2026     Ss   /usr/local/bin/node /x/bin/pi --flag\n"))
	want := Ident{PID: 7, Start: time.Date(2026, 10, 5, 9, 1, 2, 0, time.Local), Program: "/usr/local/bin/node /x/bin/pi --flag"}
	if err != nil || !id.SameStart(want) || id.Program != want.Program {
		t.Fatalf("parsePS = %+v, %v", id, err)
	}
	for _, c := range []struct {
		stat, command string
		want          bool
	}{{"RE", "(sh)", true}, {"RE", "sh -c x", false}, {"Z", "<defunct>", true}, {"Ss", "sh -c x", false}} {
		if id, err := parsePS(7, []byte("Mon Oct  5 09:01:02 2026     "+c.stat+"   "+c.command+"\n")); err != nil || id.Defunct != c.want {
			t.Errorf("parsePS of a process in state %s running %s = %+v, %v; want defunct %v", c.stat, c.command, id, err, c.want)
		}
	}
	for _, bad := range []string{"garbage\n", "Mon Oct 45 09:01:02 2026 S /bin/pi\n", "Mon Oct  5 09:01:02 2026 /bin/pi\n"} {
		if _, err := parsePS(7, []byte(bad)); err == nil || !strings.Contains(err.Error(), "read process table") {
			t.Errorf("parsePS(%q) = %v, want a process-table error", bad, err)
		}
	}
	root := t.TempDir()
	fake := procTable{root, readStat}
	// thread is the state of pid 7's thread 8, which reads pi: E is S and exiting; "" is no thread
	// but the main one.
	proc := func(btime, boot, state string, flags, ticks int, cmdline, thread string) {
		put(t, root, "stat", "cpu 1 2\nbtime "+btime+"\n")
		put(t, root, "sys/kernel/random/boot_id", boot+"\n")
		put(t, root, "7/stat", fmt.Sprintf("7 (we(ird) x) %s 1 7 7 0 -1 %d 0 0 0 0 0 0 0 0 20 0 1 0 %d 0 0\n", state, flags, ticks))
		put(t, root, "7/cmdline", cmdline)
		if err := os.RemoveAll(filepath.Join(root, "7", "task")); err != nil {
			t.Fatal(err)
		}
		if thread != "" {
			tflags := 0
			if thread == "E" {
				thread, tflags = "S", pfExiting
			}
			put(t, root, "7/task/8/stat", fmt.Sprintf("8 (we(ird) x) %s 1 7 7 0 -1 %d 0 0 0 0 0 0 0 0 20 0 1 0 %d 0 0\n", thread, tflags, ticks))
			put(t, root, "7/task/8/cmdline", "pi\x00")
		}
	}
	proc("1000", "b1", "S", 0, 250, "/usr/local/bin/node\x00/x/bin/pi\x00--flag\x00", "")
	rec, err := fake.probe(7)
	if want := (Ident{PID: 7, Start: time.Unix(1002, 0), Boot: "b1", Ticks: 250, Program: "/usr/local/bin/node /x/bin/pi --flag"}); err != nil || rec != want {
		t.Fatalf("probe = %+v, %v; want %+v", rec, err, want)
	}
	if ps, err := fake.procs(); err != nil || len(ps) != 1 || ps[7] != (Proc{Ident{PID: 7, Start: time.Unix(1002, 0), Boot: "b1", Ticks: 250, Program: "we(ird) x"}, 7}) {
		t.Fatalf("procs = %+v, %v", ps, err)
	}
	// A command line past MaxProgram is cut at a rune boundary, keeping the executable and its
	// script, and still matches the process it came from.
	long := "/usr/local/bin/node\x00/x/bin/pi\x00" + strings.Repeat("é\x00", MaxProgram)
	proc("1000", "b1", "S", 0, 250, long, "")
	if got, err := bounded(fake.probe(7)); err != nil || len(got.Program) > MaxProgram || !strings.HasPrefix(got.Program, "/usr/local/bin/node /x/bin/pi é") || !utf8.ValidString(got.Program) {
		t.Fatalf("probe of a huge command line = %d bytes, %v", len(got.Program), err)
	}
	proc("1000", "b1", "S", 0, 250, "/usr/local/bin/node\x00/x/bin/pi\x00--flag\x00", "")
	rec.Program = "pi"
	for _, r := range []struct {
		name, btime, boot, state string
		flags, ticks             int
		cmdline, program, comm   string
		same                     bool
		want                     State
		thread                   string
	}{
		{"the wall clock stepped 3s", "1003", "b1", "S", 0, 250, "pi\x00", "pi", "we(ird) x", true, Alive, ""},
		{"another start", "1000", "b1", "S", 0, 251, "pi\x00", "pi", "we(ird) x", false, Dead, ""},
		{"another boot", "1000", "b2", "S", 0, 250, "pi\x00", "pi", "we(ird) x", false, Dead, ""},
		{"a zombie, as ps names it, its cmdline read before it died", "1000", "b1", "Z", 0, 250, "pi\x00", "[we(ird) x] <defunct>", "we(ird) x <defunct>", true, Dead, ""},
		{"a process that is exiting, its memory freed", "1000", "b1", "S", 0x4, 250, "", "[we(ird) x] <defunct>", "we(ird) x", true, Dead, ""},
		{"a process that is exiting, its memory kept", "1000", "b1", "S", 0x4, 250, "pi\x00", "pi", "we(ird) x", true, Alive, ""},
		{"an interpreter runs the program's script", "1000", "b1", "S", 0, 250, "node\x00/x/bin/pi\x00", "node /x/bin/pi", "we(ird) x", true, Alive, ""},
		{"a program of another name takes the program's name as an argument", "1000", "b1", "S", 0, 250, "vim\x00pi\x00", "vim pi", "we(ird) x", true, Dead, ""},
		{"a main thread exited alone, another thread runs", "1000", "b1", "Z", 0x4, 250, "", "pi", "we(ird) x", true, Alive, "S"},
		{"a main thread exited, its other thread a zombie too", "1000", "b1", "Z", 0x4, 250, "", "[we(ird) x] <defunct>", "we(ird) x <defunct>", true, Dead, "Z"},
		{"a main thread exited, its other thread exiting too", "1000", "b1", "Z", 0x4, 250, "", "[we(ird) x] <defunct>", "we(ird) x <defunct>", true, Dead, "E"},
	} {
		proc(r.btime, r.boot, r.state, r.flags, r.ticks, r.cmdline, r.thread)
		got, err := fake.probe(7)
		ps, perr := fake.procs()
		if err != nil || perr != nil || got.Program != r.program || got.DefunctOf(rec) != strings.HasSuffix(r.program, "<defunct>") || got.Defunct && Replaced(rec, fake.probe) != "" || ps[7].Program != r.comm || got.SameStart(rec) != r.same || !ps[7].SameStart(got) || Running(rec, fake.probe) != r.want {
			t.Errorf("%s: probe = %+v, %v; procs = %+v, %v; Running = %v, want %v", r.name, got, err, ps[7], perr, Running(rec, fake.probe), r.want)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "8"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := fake.probe(8); !errors.Is(err, ErrNoProcess) {
		t.Errorf("probe(gone) = %v, want ErrNoProcess", err)
	}
	if ps, err := fake.procs(); err != nil || len(ps) != 1 {
		t.Errorf("procs with pid 8 gone = %+v, %v; want pid 7 alone", ps, err)
	}
	// A chmod 000 stat reads as root, so pid 9's stat, readable, is refused as EACCES would be.
	put(t, root, "9/stat", "9 (x) S 1 9 9 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 250 0 0\n")
	denied := func(root string, pid int) (procStat, error) {
		if pid == 9 {
			return procStat{}, procErr(&fs.PathError{Op: "open", Path: "9/stat", Err: syscall.EACCES})
		}
		return readStat(root, pid)
	}
	if ps, err := (procTable{root, denied}).procs(); err != nil || len(ps) != 1 {
		t.Errorf("procs with pid 9's stat denied = %+v, %v; want pid 7 alone", ps, err)
	}
	if ps, err := fake.procs(); err != nil || len(ps) != 2 {
		t.Errorf("procs with pid 9 readable = %+v, %v; want pids 7 and 9", ps, err)
	}
	put(t, root, "7/stat", "7 (x) S 1\n")
	if _, err := fake.probe(7); err == nil || errors.Is(err, ErrNoProcess) || !strings.Contains(err.Error(), "read process table") {
		t.Errorf("probe(short stat) = %v, want a process-table error", err)
	}
	if _, err := fake.procs(); err == nil || !strings.Contains(err.Error(), "read process table") {
		t.Errorf("procs(short stat) = %v, want a process-table error", err)
	}
	if _, err := fake.ancestry(7); err == nil || !strings.Contains(err.Error(), "read process table") {
		t.Errorf("ancestry(short stat) = %v, want a process-table error", err)
	}
}

func TestProbe(t *testing.T) {
	id, err := Probe(os.Getpid())
	if err != nil || !SameProgram(id.Program, os.Args[0]) || time.Since(id.Start) > time.Hour {
		t.Fatalf("Probe(self) = %+v, %v", id, err)
	}
	if ps, err := Procs(); err != nil || !ps[os.Getpid()].SameStart(id) {
		t.Fatalf("Procs()[self] = %+v, %v; want the start of %+v", ps[os.Getpid()], err, id)
	}
	c := exec.Command("true")
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	if _, err := Probe(c.Process.Pid); !errors.Is(err, ErrNoProcess) {
		t.Fatalf("Probe(exited) = %v, want ErrNoProcess", err)
	}
}

func TestProbePSFailures(t *testing.T) {
	rows := []struct {
		name, script string
		gone         bool
	}{
		{"silent exit 1 is no such process", "exit 1", true},
		{"exit 1 with stderr is a table error", "echo 'ps: proc table unavailable' >&2; exit 1", false},
		{"exit 2 is a table error", "exit 2", false},
		{"killed by a signal is a table error", "kill -9 $$", false},
		{"ps not installed is a table error", "", false},
		{"a ps that does not answer is a table error", "exec /bin/sleep 30", false},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			dir := t.TempDir()
			if r.script != "" {
				for _, name := range []string{"ps", "sysctl"} {
					if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+r.script+"\n"), 0o755); err != nil {
						t.Fatal(err)
					}
				}
			}
			t.Setenv("PATH", dir)
			// A ps that answers gets a budget load cannot use up; the one that hangs is cut at 1s,
			// well before its sleep ends.
			hung, wait := strings.Contains(r.name, "does not answer"), time.Minute
			if hung {
				wait = time.Second
			}
			ps := psTable{wait}
			start := time.Now()
			_, err := ps.probe(4242)
			if errors.Is(err, ErrNoProcess) != r.gone || err == nil {
				t.Fatalf("probe = %v, want no-such-process %v", err, r.gone)
			}
			if !r.gone && !strings.Contains(err.Error(), "read process table") || r.script == "" && !errors.Is(err, exec.ErrNotFound) || hung != strings.Contains(err.Error(), "did not answer within 1s") || hung && time.Since(start) > 15*time.Second {
				t.Fatalf("probe = %v, want a process-table error", err)
			}
			start = time.Now()
			_, perr := ps.procs()
			_, aerr := ps.ancestry(os.Getppid())
			for _, err := range []error{perr, aerr} {
				if err == nil || !strings.Contains(err.Error(), "read process table") || hung != strings.Contains(err.Error(), "did not answer within 1s") || hung && time.Since(start) > 25*time.Second {
					t.Fatalf("procs, ancestry = %v, %v after %s, want process-table errors", perr, aerr, time.Since(start))
				}
			}
			start = time.Now()
			if _, err := ps.loadAvg(); err == nil || hung != strings.Contains(err.Error(), "sysctl did not answer within 1s") || hung && time.Since(start) > 15*time.Second {
				t.Fatalf("loadAvg = %v after %s, want an error, cut at 1s when sysctl hangs", err, time.Since(start))
			}
		})
	}
}

func TestAncestry(t *testing.T) {
	table := []byte("  1     0 /sbin/launchd\n 40     1 /Users/u/.local/bin/claude --resume x\n 41    40 /bin/zsh -c munsu start\n 50    50 loop\nbad line\n")
	root := t.TempDir()
	for _, p := range []struct {
		pid, ppid     int
		comm, cmdline string
	}{
		{1, 0, "launchd", "/sbin/launchd\x00"},
		{40, 1, "claude", "/Users/u/.local/bin/claude\x00--resume\x00x\x00"},
		{41, 40, "zsh", "/bin/zsh\x00-c\x00munsu start\x00"},
		{50, 50, "loop", "loop\x00"},
		{60, 0, "kthreadd", ""},
	} {
		put(t, root, fmt.Sprintf("%d/stat", p.pid), fmt.Sprintf("%d (%s) S %d %d %d 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 250 0 0\n", p.pid, p.comm, p.ppid, p.pid, p.pid))
		put(t, root, fmt.Sprintf("%d/cmdline", p.pid), p.cmdline)
	}
	for _, c := range []struct {
		pid  int
		want []ancestor
	}{
		{41, []ancestor{{41, "/bin/zsh -c munsu start"}, {40, "/Users/u/.local/bin/claude --resume x"}, {1, "/sbin/launchd"}}},
		{50, []ancestor{{50, "loop"}}},
		{99, nil},
	} {
		if got := ancestry(c.pid, table); !slices.Equal(got, c.want) {
			t.Errorf("ancestry(%d) = %v, want %v", c.pid, got, c.want)
		}
		if got, err := (procTable{root, readStat}).ancestry(c.pid); err != nil || !slices.Equal(got, c.want) {
			t.Errorf("procfs ancestry(%d) = %v, %v; want %v", c.pid, got, err, c.want)
		}
	}
	if got, err := (procTable{root, readStat}).ancestry(60); err != nil || !slices.Equal(got, []ancestor{{60, "[kthreadd]"}}) {
		t.Errorf("procfs ancestry(60) = %v, %v; want [kthreadd]", got, err)
	}
	if cmds, err := Ancestry(); err != nil || len(cmds) == 0 {
		t.Fatalf("Ancestry() = %q, %v", cmds, err)
	}
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { child.Process.Kill(); child.Wait() }()
	for pid, want := range map[int]bool{os.Getpid(): true, os.Getppid(): true, child.Process.Pid: false, 0: false} {
		if got, err := Within(pid); err != nil || got != want {
			t.Errorf("Within(%d) = %v, %v; want %v", pid, got, err, want)
		}
	}
}

// TestLoadAvgReadsHost reads this host's load the way max_load does: /proc/loadavg on linux,
// sysctl vm.loadavg on darwin, in any locale of the caller.
func TestLoadAvgReadsHost(t *testing.T) {
	for _, lc := range []string{"C", "de_DE.UTF-8"} {
		t.Run(lc, func(t *testing.T) {
			t.Setenv("LC_ALL", lc)
			if l, err := LoadAvg(); err != nil || l < 0 {
				t.Fatalf("load %v: %v", l, err)
			}
		})
	}
	// A sysctl that exited 0 has answered, though a child of it holds its stdout.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sysctl"), []byte("#!/bin/sh\n"+testwait.NewHold(t, "").Sh+"echo '{ 1.50 1.20 1.00 }'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	start := time.Now()
	if b, err := (psTable{time.Minute}).loadAvg(); err != nil || !strings.HasPrefix(string(b), "{ 1.50") || time.Since(start) > 3*time.Second {
		t.Fatalf("loadAvg = %q, %v after %s, want the load within 3s", b, err, time.Since(start))
	}
}

// slow is a writer that stalls once it holds all but tail bytes of want, so the copy is still
// stalled when the command exits and its grace ends, with the rest of its output in the pipe. It
// has no ReadFrom, so io.Copy goes through its Write.
type slow struct {
	b          bytes.Buffer
	want, tail int
	stall      time.Duration
	stalled    bool
}

func (s *slow) String() string { return s.b.String() }

func (s *slow) Len() int { return s.b.Len() }

func (s *slow) Write(p []byte) (int, error) {
	n, err := s.b.Write(p)
	if !s.stalled && s.Len() >= s.want-s.tail {
		s.stalled = true
		time.Sleep(s.stall)
	}
	return n, err
}

var errFailing = errors.New("disk full")

// failing is a writer whose every write fails with err, or with no err writes one byte short.
type failing struct{ err error }

func (f failing) Write(p []byte) (int, error) {
	if f.err != nil {
		return 0, f.err
	}
	return len(p) - 1, nil
}

// badReader is a reader that fails at once and counts reads.
type badReader struct{ reads *int }

func (b badReader) Read([]byte) (int, error) {
	if b.reads != nil {
		*b.reads++
	}
	return 0, errFailing
}

// TestRun: a command that exited 0 has all its own output, however late the copy reads it, and
// Run returns about grace after it though a child holds the pipe; what the child writes later
// is dropped.
func TestRun(t *testing.T) {
	const size = 200 << 10
	want := strings.Repeat("abcdefg\n", size/8)
	c := exec.Command("/bin/sh", "-c", testwait.NewHold(t, "echo late").Sh+"/usr/bin/yes abcdefg | /usr/bin/head -c 204800")
	out := &slow{want: size, tail: 8 << 10, stall: 2 * time.Second}
	c.Stdout = out
	start := time.Now()
	if err := Run(c, 500*time.Millisecond); err != nil || out.String() != want || time.Since(start) > 2500*time.Millisecond+2*time.Second {
		t.Fatalf("Run = %v after %s with %d of %d bytes, equal %v", err, time.Since(start), out.Len(), size, out.String() == want)
	}

	// A writer that fails ends the copy and Run returns its error, though the command still
	// writes: its pipe is closed, so it gets EPIPE instead of blocking, and exits 0 here. An
	// error that wraps a deadline is the writer's too, and a short write is one.
	// The context only ends a command that blocks, so a Run that does not close fails, not hangs.
	for _, f := range []failing{{errFailing}, {fmt.Errorf("upload: %w", os.ErrDeadlineExceeded)}, {}} {
		want := f.err
		if want == nil {
			want = io.ErrShortWrite
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		c = exec.CommandContext(ctx, "/bin/sh", "-c", "trap '' PIPE; /usr/bin/head -c 4194304 /dev/zero; exit 0")
		c.Stdout = f
		start = time.Now()
		err := Run(c, 30*time.Second)
		cancel()
		if !errors.Is(err, want) || time.Since(start) > 3*time.Second {
			t.Fatalf("Run with a writer failing %v = %v after %s, want it at once", want, err, time.Since(start))
		}
	}

	// A stdin that fails to read is Run's error, as exec's is.
	c = exec.Command("/bin/sh", "-c", "/bin/cat >/dev/null")
	c.Stdin = badReader{}
	if err := Run(c, 500*time.Millisecond); !errors.Is(err, errFailing) {
		t.Fatalf("Run with a failing stdin = %v, want %v", err, errFailing)
	}
	// A non-file stdin on a command that fails to start returns the start error without reading stdin or hanging.
	reads := 0
	c = exec.Command("/nonexistent-munsu-binary-for-test")
	c.Stdin = badReader{reads: &reads}
	if err := Run(c, 500*time.Millisecond); err == nil || errors.Is(err, errFailing) || reads != 0 {
		t.Fatalf("Run with non-file stdin and missing binary = %v, reads = %d; want start error and 0 reads", err, reads)
	}

	// A failed command's stderr keeps its first and last 32 KiB, however much it writes.
	c = exec.Command("/bin/sh", "-c", "echo HEAD >&2; /usr/bin/yes x | /usr/bin/head -c 4194304 >&2; echo TAIL >&2; exit 3")
	_, err := Output(c, 500*time.Millisecond)
	ee := &exec.ExitError{}
	if !errors.As(err, &ee) || len(ee.Stderr) > 70<<10 || !bytes.HasPrefix(ee.Stderr, []byte("HEAD\n")) ||
		!bytes.HasSuffix(ee.Stderr, []byte("TAIL\n")) || !bytes.Contains(ee.Stderr, []byte("\n... omitting ")) {
		t.Fatalf("Output = %v with %d bytes of stderr, want its ends", err, len(ee.Stderr))
	}

	// A command its context stops keeps the grace, counted from the stop, for what a child that
	// holds its pipe writes, as exec's WaitDelay does. The child writes only once the command is
	// reaped, so Run is past its Wait and holds the pipe for the grace alone.
	h := testwait.NewHold(t, "echo late")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := filepath.Join(t.TempDir(), "ready")
	c = exec.CommandContext(ctx, "/bin/sh", "-c", h.Sh+"echo $$ > \"$0.tmp\"; /bin/mv \"$0.tmp\" \"$0\"; "+h.Block, ready)
	var held bytes.Buffer
	c.Stdout = &held
	go func() {
		// Run reaps the command in its Wait; until then its pid names it or its zombie. A wait that
		// runs out lets the holder go anyway, and the row fails on the output.
		defer h.Release()
		pid := 0
		for i := 0; i < 1000 && pid == 0; i++ {
			b, _ := os.ReadFile(ready)
			if pid, _ = strconv.Atoi(strings.TrimSpace(string(b))); pid == 0 {
				time.Sleep(10 * time.Millisecond)
			}
		}
		cancel()
		for i := 0; i < 500 && pid > 0 && syscall.Kill(pid, 0) == nil; i++ {
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if err := Run(c, time.Second); err == nil || held.String() != "late\n" {
		t.Fatalf("Run stopped = %v with %q, want an error and the child's late output", err, held.String())
	}

	// A command that exits without reading a stdin larger than a pipe, whose child holds its
	// stdin, ends Run in about grace, not when the child lets the write go.
	// A background job of sh reads /dev/null as its stdin, so the holder keeps the pipe as fd 3.
	c = exec.Command("/bin/sh", "-c", "exec 3<&0; "+testwait.NewHold(t, "").Sh+"exit 0")
	c.Stdin = bytes.NewReader(make([]byte, 1<<20))
	start = time.Now()
	if err := Run(c, 500*time.Millisecond); err != nil || time.Since(start) > 3*time.Second {
		t.Fatalf("Run with unread stdin = %v after %s, want nil within 3s", err, time.Since(start))
	}
}

// FuzzProcTable feeds raw to parsePS and readStat, which must not panic, and reads comm back from
// a stat whose fields after it are known: a ')' in comm must not shift them.
func FuzzProcTable(f *testing.F) {
	f.Add("we(ird) x", []byte("Mon Oct  5 09:01:02 2026     Ss   /usr/local/bin/node /x/bin/pi --flag\n"))
	f.Add("x", []byte("7 (x) S 1\n"))
	f.Add("a) Z 9 9 9", []byte("9 (x) S 1 9 9 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 250 0 0\n"))
	root := f.TempDir()
	f.Fuzz(func(t *testing.T, comm string, raw []byte) {
		_, _ = parsePS(7, raw)
		put(t, root, "7/stat", string(raw))
		_, _ = readStat(root, 7)
		if strings.ContainsRune(comm, 0) {
			return
		}
		put(t, root, "7/stat", "7 ("+comm+") S 1 7 7 0 -1 4 0 0 0 0 0 0 0 0 20 0 1 0 250 0 0\n")
		want := procStat{comm: comm, exiting: true, ppid: 1, pgid: 7, tpgid: -1, ticks: 250}
		if got, err := readStat(root, 7); err != nil || got != want {
			t.Fatalf("readStat of comm %q = %+v, %v", comm, got, err)
		}
	})
}
