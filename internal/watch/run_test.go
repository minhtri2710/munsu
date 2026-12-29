package watch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/minhtri2710/munsu/internal/beat"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/schedule"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/testwait"
)

func TestRunWritesPIDFirst(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	dir := f.plugin("forge", "stop", map[string]string{"stop": `{"refuse":"remote down"}`})
	f.start("t1", "")
	task.Stop(context.Background(), f.e, "t1", task.StopOpts{Discard: true})
	os.Remove(filepath.Join(dir, "stop.pid"))
	os.Remove(filepath.Join(dir, "stop.out"))
	if end, err := run(context.Background(), f.e, f.sys, true); end != Ran || err != nil {
		t.Fatal(end, err)
	}
	pid, _ := os.ReadFile(filepath.Join(dir, "stop.pid"))
	if string(pid) != fmt.Sprintf("%d\n", os.Getpid()) {
		t.Fatalf("the apply saw watch.pid %q", pid)
	}
}

func TestRunLogsWarnings(t *testing.T) {
	for _, size := range []int{1<<20 - 1<<10, 1 << 20} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			f := newFixture(t)
			f.start("boss", "stand")
			v, _ := os.ReadFile(f.e.Home.Verified())
			os.WriteFile(f.e.Home.Verified(), bytes.ReplaceAll(v, []byte(`version: "1.0"`), []byte(`version: "0.9"`)), 0o600)
			os.WriteFile(filepath.Join(f.sd("boss", "captain-1").ReqIn(), m1+".yaml"), []byte("kind: start\nid: c2\nlayout: duo\ntext: go\n"), 0o600)
			out, err := openLog(f.e.Home.WatchLog())
			if err == nil {
				_, err = out.Write(bytes.Repeat([]byte("x"), size))
			}
			noErr(t, err)
			f.sys.log.SetOutput(out)
			local := time.Local
			time.Local = time.FixedZone("UTC+5", 5*3600)
			t.Cleanup(func() { debug.SetCrashOutput(nil, debug.CrashOptions{}); time.Local = local })
			if end, err := run(context.Background(), f.e, f.sys, true); end != Ran || err != nil {
				t.Fatal(end, err)
			}
			logs, _ := os.ReadFile(f.e.Home.WatchLog())
			old, oerr := os.ReadFile(f.e.Home.WatchLog() + ".1")
			if rotated := size == 1<<20; rotated != (oerr == nil) || rotated && (!bytes.HasPrefix(old, bytes.Repeat([]byte("x"), size)) || bytes.Contains(logs, []byte("xx"))) {
				t.Fatalf("watch.log.1 %d bytes, %v; watch.log %d bytes", len(old), oerr, len(logs))
			}
			for _, l := range strings.Split(string(logs), "\n") {
				if stamp, rest, ok := strings.Cut(strings.TrimLeft(l, "x"), " warning: "); ok && strings.Contains(rest, "it passed at another version") {
					if at, err := time.ParseInLocation("2006/01/02 15:04:05", stamp, time.Local); err != nil || time.Since(at).Abs() > time.Minute {
						t.Fatalf("stamp %q: %v", stamp, err)
					}
					return
				}
			}
			t.Fatalf("no warning line in %q", logs)
		})
	}
}

// holdOn is a log writer that calls hold at each line holding line.
type holdOn struct {
	line string
	hold func()
}

func (h holdOn) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(h.line)) {
		h.hold()
	}
	return len(p), nil
}

// The first beat is on disk, and not ready, when the watcher reaches the point each row holds it
// at, and the test sees that happen:
//   - a config that does not load: the log line of the failed load, which reload writes. A beat
//     written after reload does not exist yet there, so this row fails when the first beat moves
//     to after the config and plugin load.
//   - a config that loads: the first clock read of the pass after it. The beat must be there with
//     Ready zero, and then Ready is set to the clock, so this row fails when the beat moves to
//     after the pass or is not rewritten ready.
func TestRunBeatsFirst(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		ready        bool
	}{
		{"a config that does not load", "bogus: [\n", false},
		{"a config that loads", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if tc.config != "" {
				os.WriteFile(f.e.Home.Config(), []byte(tc.config), 0o600)
			}
			// A service makes run send its log to the watch log file, which the log hold needs to see.
			service := ""
			if tc.ready {
				service = "munsu.watch.0123456789abcdef"
				f.e.Environ = append(f.e.Environ, "MUNSU_SERVICE="+service)
			}
			t.Cleanup(func() { debug.SetCrashOutput(nil, debug.CrashOptions{}) })
			gate := make(chan struct{})
			var held atomic.Bool
			hold := func() {
				if _, err := beat.ReadBeat(f.e.Home); err == nil {
					held.Store(true)
					<-gate
				}
			}
			if tc.ready {
				now := f.sys.now
				f.sys.now = func() time.Time { hold(); return now() }
			} else {
				f.sys.log = log.New(holdOn{"does not load", hold}, "", 0)
			}
			done := make(chan error, 1)
			go func() { _, err := run(context.Background(), f.e, f.sys, true); done <- err }()
			b, err := beat.ReadBeat(f.e.Home)
			for end := time.Now().Add(time.Minute); err != nil && len(done) == 0 && time.Now().Before(end); b, err = beat.ReadBeat(f.e.Home) {
				time.Sleep(10 * time.Millisecond)
			}
			close(gate)
			select {
			case rerr := <-done:
				after, aerr := beat.ReadBeat(f.e.Home)
				if err != nil || b.Ident.PID != os.Getpid() || !b.Ready.IsZero() || rerr != nil || aerr != nil || after.Ready.IsZero() == tc.ready || tc.ready && !after.Ready.Equal(f.clock) || after.Service != service || !held.Load() {
					t.Fatalf("beat %+v, %v while held; beat %+v, %v after the pass; run %v; held at the point with the beat on disk: %v", b, err, after, aerr, rerr, held.Load())
				}
			case <-time.After(time.Minute):
				t.Fatal("the watcher did not return after the gate opened")
			}
		})
	}
	// A failed watch.beat write cancels the watcher's jobs and still waits for a running one: a due
	// schedule's start, entered before the write fails, sees the cancellation, and until it is
	// released the watcher has not returned, keeps watch.pid and holds watch.lock. The bubble's
	// sleep is fake time and its Wait proves the watcher is blocked, not merely slow; a watcher
	// that never returns, or a start never cancelled, is the bubble's deadlock, never a hang.
	t.Run("watch.beat write error drains in-flight jobs before dropping watch.lock", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		noErr(t, errors.Join(os.MkdirAll(f.e.Home.Schedules(), 0o700),
			store.WriteYAML(f.e.Home.Schedules("daily.yaml"), schedule.Spec{Name: "daily", Cron: "@daily", Project: "p", Brief: "review"}),
			store.WriteYAML(f.e.Home.Schedules("daily.state.yaml"), schedule.State{FirstSeen: f.clock.AddDate(0, 0, -10)})))
		synctest.Test(t, func(t *testing.T) {
			entered, cancelled, release := make(chan string), make(chan struct{}), make(chan struct{})
			var finished atomic.Bool
			f.sys.sleep = time.Sleep
			f.sys.startSchedule = func(ctx context.Context, _ schedule.Spec, id string) error {
				entered <- id
				<-ctx.Done()
				close(cancelled)
				<-release
				finished.Store(true)
				return nil
			}
			type result struct {
				end End
				err error
			}
			done := make(chan result, 1)
			go func() { end, err := run(context.Background(), f.e, f.sys, false); done <- result{end, err} }()
			free := sync.OnceFunc(func() { close(release) })
			defer free()
			if id := <-entered; !strings.HasPrefix(id, "daily.") {
				t.Errorf("started %q, want the daily schedule's task", id)
			}
			// The first pass wrote its ready beat and sleeps; the next beat is due and cannot be written.
			synctest.Wait()
			noErr(t, errors.Join(os.Remove(f.e.Home.WatchBeat()), os.Mkdir(f.e.Home.WatchBeat(), 0o700)))
			f.advance(panePoll)
			<-cancelled
			synctest.Wait()
			select {
			case r := <-done:
				t.Fatalf("run returned %v, %v while its schedule job ran", r.end, r.err)
			default:
			}
			if held, err := store.Held(f.e.Home.WatchLock(), 0); err != nil || !held || !exists(f.e.Home.WatchPID()) {
				t.Fatalf("while the job runs: watch.lock held %v, %v; watch.pid there %v", held, err, exists(f.e.Home.WatchPID()))
			}
			free()
			r := <-done
			if r.end != Ran || r.err == nil || !strings.Contains(r.err.Error(), "watch.beat") || !finished.Load() {
				t.Fatalf("run = (%v, %v), job finished %v; want Ran, the watch.beat write error, after the job", r.end, r.err, finished.Load())
			}
			if held, err := store.Held(f.e.Home.WatchLock(), 0); err != nil || held || exists(f.e.Home.WatchPID()) {
				t.Fatalf("after return: watch.lock held %v, %v; watch.pid there %v", held, err, exists(f.e.Home.WatchPID()))
			}
		})
	})
}

type reachHost struct {
	*fakeHost
	reach func() error
}

func (h reachHost) Can() pane.Caps { return pane.Caps{Reach: h.reach} }

// The beat says what the watcher's own process found of each host, whatever another process
// finds, and a host that does not answer holds up neither the beat nor the other hosts.
func TestRunReach(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// A job that holds mu does not hold up what the beat reads.
	got := make(chan struct{})
	f.w.mu.Lock()
	go func() { f.w.reached(); close(got) }()
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Error("the beat's read of the hosts waits for mu")
	}
	f.w.mu.Unlock()
	c := *f.e.Config
	c.Projects = map[string]config.Project{}
	for _, n := range []string{"rex", "herdr", "tmux", "fake"} {
		c.Projects[n] = config.Project{Path: f.primary, Host: n}
	}
	noErr(t, store.WriteYAML(f.e.Home.Config(), &c))
	var logs bytes.Buffer
	f.sys.log = log.New(&logs, "", 0)
	asked := 0
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		f.sys.now, f.sys.sleep = time.Now, time.Sleep
		f.e.Host = func(name string) (pane.Host, error) {
			switch name {
			case "rex":
				return nil, &refusal.Refusal{Why: "rex needs a server", Step: "run it from Rex"}
			case "herdr":
				return reachHost{f.host, func() error { <-release; return nil }}, nil
			}
			if asked++; asked == 3 {
				return nil, &refusal.Refusal{Why: "tmux is too old", Step: "update it"}
			}
			return nil, fmt.Errorf("open /private/sock, try %d", asked)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { _, err := run(ctx, f.e, f.sys, false); done <- err }()
		free := sync.OnceFunc(func() { close(release) })
		defer func() { free(); cancel(); noErr(t, <-done) }()
		read := func() beat.Beat {
			b, err := beat.ReadBeat(f.e.Home)
			noErr(t, err)
			return b
		}
		time.Sleep(3 * filePoll)
		b := read()
		if h, ok := b.Host("rex", time.Now()); !ok || h.Why != "rex needs a server" || h.Step != "run it from Rex" {
			t.Errorf("rex reads %+v, %v; want its refusal and step", h, ok)
		}
		if h, ok := b.Host("rex", b.Hosts["rex"].At.Add(beat.StaleAfter+1)); ok {
			t.Errorf("an old result reads as known: %+v", h)
		}
		if h, ok := b.Host("tmux", time.Now()); !ok || h.Why == "" || strings.Contains(h.Why+h.Step, "/private") {
			t.Errorf("tmux reads %+v, %v; want a why without the path", h, ok)
		}
		if _, ok := b.Hosts["fake"]; ok {
			t.Error("the beat names a host munsu does not know")
		}
		time.Sleep(2 * panePoll)
		if late := read(); !late.Time.After(b.Time.Add(panePoll)) {
			t.Errorf("the beat stayed at %v while herdr did not answer", late.Time)
		} else if h, ok := late.Host("herdr", time.Now()); ok {
			t.Errorf("herdr reads %+v before it answered", h)
		}
		free()
		time.Sleep(panePoll)
		if h, ok := read().Host("herdr", time.Now()); !ok || h.Why != "" {
			t.Errorf("herdr reads %+v, %v once it answered; want reached", h, ok)
		}
	})
	// Its failures, each with a text of its own, are logged once before its refusal and once after.
	if n := strings.Count(logs.String(), "/private/sock"); asked < 4 || n != 2 {
		t.Errorf("tmux, asked %d times, has %d failures logged; want 2", asked, n)
	}
}

// It is not parallel: Run logs through the default logger.
func TestRunServiceNoHome(t *testing.T) {
	f := newFixture(t)
	os.RemoveAll(f.e.Home.Root)
	f.e.Environ = append(f.e.Environ, beat.ServiceEnv+"=munsu.watch.0123456789abcdef")
	t.Cleanup(func() {
		log.SetOutput(os.Stderr)
		log.SetFlags(log.LstdFlags)
		debug.SetCrashOutput(nil, debug.CrashOptions{})
	})
	end, err := Run(context.Background(), f.e, true)
	logs, _ := os.ReadFile(f.e.Home.WatchLog())
	if end != Ran || err != nil || !bytes.Contains(logs, []byte("for service munsu.watch.0123456789abcdef")) {
		t.Fatalf("Run %v, %v; watch.log %q", end, err, logs)
	}
}

func TestJobLock(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                        string
		held, cancel, must, missing bool
		calls                       int
	}{
		{"free", false, false, false, false, 1},
		{"released", true, false, false, false, 1},
		{"cancelled while held", true, true, false, false, 0},
		{"cancelled before entry", false, true, false, false, 0},
		{"consumed request", true, true, true, false, 1},
		{"missing task", false, false, false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tk := f.start("t1", "")
			lk := &store.Lock{}
			if tc.held {
				var err error
				lk, err = store.LockTasks(f.e.Home, []string{"t1"})
				noErr(t, err)
			}
			defer lk.Unlock()
			if tc.missing {
				f.stopped("t1")
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.w.ctx = ctx
			if tc.cancel && !tc.held {
				cancel()
			}
			entered, done := make(chan struct{}), make(chan struct{})
			calls := 0
			job := func() {
				close(entered)
				wait := ctx
				if tc.must {
					wait = context.WithoutCancel(ctx)
				}
				f.w.locked(wait, tk, func(*task.Task) { calls++ })
			}
			f.w.mu.Lock()
			if tc.must {
				f.w.must("lock", job)
			} else {
				f.w.job("lock", key{}, job)
			}
			f.w.mu.Unlock()
			go func() { f.w.jobs.Wait(); close(done) }()
			if tc.held {
				<-entered
				f.w.mu.Lock()
				if tc.cancel {
					cancel()
				}
				f.w.mu.Unlock()
				if !tc.cancel {
					lk.Unlock()
				}
				if tc.must {
					select {
					case <-done:
						t.Fatal("consumed request abandoned its flock")
					case <-time.After(30 * time.Millisecond):
					}
					lk.Unlock()
				}
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				lk.Unlock()
				<-done
				t.Fatal("job did not finish")
			}
			if calls != tc.calls {
				t.Fatalf("locked action ran %d times, want %d", calls, tc.calls)
			}
		})
	}
}

func TestRunLockHeld(t *testing.T) {
	t.Parallel()
	// pidDir: the holder's watch.pid is a dir, which cannot be read.
	for _, tc := range []struct{ held, fail, wait, probe, pidDir bool }{{true, false, false, false, false}, {false, false, false, false, false}, {false, true, false, false, false}, {true, false, true, false, false}, {true, false, true, false, true}, {false, false, false, true, false}, {false, false, true, true, false}} {
		held := tc.held
		f := newFixture(t)
		os.MkdirAll(f.e.Home.Root, 0o700)
		if tc.fail {
			os.MkdirAll(filepath.Join(f.e.Home.WatchBeat(), "x"), 0o700)
		}
		var lk *os.File
		if held {
			var err error
			lk, err = os.OpenFile(f.e.Home.WatchLock(), os.O_CREATE|os.O_RDWR, 0o600)
			noErr(t, err)
			defer store.Unflock(lk)
			noErr(t, syscall.Flock(int(lk.Fd()), syscall.LOCK_EX))
			if tc.pidDir {
				os.Mkdir(f.e.Home.WatchPID(), 0o700)
			} else {
				os.WriteFile(f.e.Home.WatchPID(), []byte("1\n"), 0o600)
			}
		}
		if tc.probe {
			pr, err := os.OpenFile(f.e.Home.WatchLock(), os.O_CREATE|os.O_RDWR, 0o600)
			noErr(t, err)
			noErr(t, syscall.Flock(int(pr.Fd()), syscall.LOCK_SH))
			if tc.wait {
				defer store.Unflock(pr)
			} else {
				time.AfterFunc(50*time.Millisecond, func() { store.Unflock(pr) })
			}
		}
		if tc.wait && tc.probe {
			ctx, cancel := context.WithCancel(context.Background())
			f.sys.sleep = func(time.Duration) { cancel() }
			var logs strings.Builder
			f.sys.log.SetOutput(&logs)
			done := make(chan error, 1)
			var end End
			go func() {
				var err error
				end, err = run(ctx, f.e, f.sys, false)
				done <- err
			}()
			select {
			case err := <-done:
				if end != Held || err != nil || strings.Contains(logs.String(), "another watcher") {
					t.Fatalf("stuck probe: end %v, err %v, log %q", end, err, logs.String())
				}
			case <-time.After(5 * time.Second):
				t.Fatal("a probe's LOCK_SH never freed kept Run from its ctx")
			}
			continue
		}
		if tc.wait {
			ctx, cancel := context.WithCancel(context.Background())
			sleeps := 0
			f.sys.sleep = func(time.Duration) {
				switch sleeps++; sleeps {
				case 2:
					os.Remove(f.e.Home.WatchPID())
					store.Unflock(lk)
				case 3:
					cancel()
				}
			}
			var logs strings.Builder
			f.sys.log.SetOutput(&logs)
			end, err := run(ctx, f.e, f.sys, false)
			cancel()
			holder := "another watcher (pid 1) holds"
			if tc.pidDir {
				holder = "another watcher (pid unknown: " + f.e.Home.WatchPID()
			}
			if end != Stopped || err != nil || sleeps != 3 || strings.Count(logs.String(), holder) != 1 {
				t.Fatalf("waiting: end %v, err %v, sleeps %d, log %q", end, err, sleeps, logs.String())
			}
			continue
		}
		end, err := run(context.Background(), f.e, f.sys, true)
		beat, _ := os.Stat(f.e.Home.WatchBeat())
		_, pid := os.Lstat(f.e.Home.WatchPID())
		if (err != nil) != tc.fail || (end == Held) != held || (beat != nil && beat.Mode().IsRegular()) == (held || tc.fail) || (pid == nil) != held {
			t.Fatalf("%+v: end %v, err %v, beat %v, watch.pid %v", tc, end, err, beat, pid)
		}
	}
}

func TestRunStaysUp(t *testing.T) {
	t.Parallel()
	// hostWait is pane's callWait, the bound of one host call; routeBound is what a pass that waits
	// on no hung host call meets, and what a command that takes the hung seat's task flock meets.
	const hostWait, routeBound = 10 * time.Second, 3 * time.Second
	for _, tc := range []struct {
		row  string
		step func(f *fixture, sleeps int)
		hung string // the seat whose host call hangs
		call string // the host call that hangs: Read, Alive, Kill or Spawn
		// by is what reaches it after the first pane pass: a second pane pass, with bell the lead's
		// mail to hung rung by the second file pass, with vote a FAIL that ends round 1, open
		// before Run, with hand-in a hand-in that opens round 2.
		by string
		// held: the command that takes hung's task flock waits for the hung call, which OpenRound
		// makes under that flock.
		held bool
	}{
		{"an empty home", nil, "", "", "", false},
		{"the last task stopped", func(f *fixture, sleeps int) {
			if sleeps == 1 {
				f.stopped("t0")
			}
		}, "", "", "", false},
		{"a task appears after an idle stretch", func(f *fixture, sleeps int) {
			if sleeps == 2 {
				f.start("t1", "")
				if _, err := task.Send(f.e, "t1/soldier-1", []byte("hello"), false, false); err != nil {
					f.t.Fatal(err)
				}
			}
		}, "", "", "", false},
		{"mail while a seat's pane read hangs", nil, "t1/soldier-1", "Read", "", false},
		{"mail while a seat's pane state hangs", nil, "t1/soldier-1", "Alive", "", false},
		{"mail while another task's doorbell hangs", nil, "t1/soldier-1", "Alive", "bell", false},
		{"mail while a tally reads a reader's screen", nil, "t1/reviewer-1.r1", "Read", "vote", false},
		{"mail while a tally kills a reader", nil, "t1/reviewer-1.r1", "Kill", "vote", false},
		{"mail while a new round kills the last round's reader", nil, "t1/reviewer-1.r1", "Kill", "hand-in", true},
	} {
		t.Run(tc.row, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			h := f.e.Home
			if tc.row == "the last task stopped" || tc.hung != "" {
				f.start("t0", "")
			}
			id, _, _ := strings.Cut(tc.hung, "/")
			if id != "" {
				f.start(id, "")
			}
			if tc.by == "vote" || tc.by == "hand-in" {
				f.handIn(id)
				f.files()
			}
			// The hung call sends the mail to t0/soldier-1, whose pane calls answer, and a command
			// takes the hung seat's task flock.
			release, sent, flocked := make(chan struct{}), make(chan time.Time, 1), make(chan time.Time, 1)
			var freed time.Time
			free := sync.OnceFunc(func() { freed = time.Now(); close(release) })
			t.Cleanup(free)
			hang := func() {
				if _, err := task.Send(f.e, "t0/soldier-1", []byte("hello"), false, false); err != nil {
					t.Error(err)
				}
				sent <- time.Now()
				go func() {
					lk, err := store.LockTasks(h, []string{id})
					if err != nil {
						t.Error(err)
						return
					}
					flocked <- time.Now()
					lk.Unlock()
				}()
				select {
				case <-release:
				case <-time.After(hostWait):
				}
			}
			// The first pane pass has read hung's pane before the hook is set, so only a later
			// call hangs.
			polled, paned := make(chan struct{}), tc.call == "Read" || tc.call == "Alive"
			if paned {
				f.host.onRead = map[string]func(){tc.hung: func() { close(polled) }}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			sleeps, stopAt, began := 0, 0, time.Now()
			var routed, locked time.Time
			f.sys.sleep = func(time.Duration) {
				sleeps++
				if tc.step != nil {
					tc.step(f, sleeps)
				}
				if tc.hung != "" {
					switch {
					case sleeps == 1:
						if paned {
							select {
							case <-polled:
							case <-time.After(hostWait):
								t.Fatalf("the first pane pass did not read %s within %s", tc.hung, hostWait)
							}
						}
						switch tc.by {
						case "bell":
							if _, err := task.Send(f.e, tc.hung, []byte("hello"), false, false); err != nil {
								t.Error(err)
							}
						case "vote":
							// Every reader votes, so the FAIL ends the round.
							f.vote(id, "reviewer-2.r1", "PASS")
							f.vote(id, "reviewer-1.r1", "FAIL")
						case "hand-in":
							f.advance(time.Second)
							f.handIn(id)
						default:
							f.advance(panePoll)
						}
						f.host.mu.Lock()
						f.host.onRead, f.host.onAlive, f.host.onKill = map[string]func(){}, map[string]func(){}, map[string]func(){}
						map[string]map[string]func(){"Read": f.host.onRead, "Alive": f.host.onAlive, "Kill": f.host.onKill}[tc.call][tc.hung] = hang
						f.host.mu.Unlock()
					default:
						if routed.IsZero() && len(f.inbox("t0", "soldier-1")) > 0 {
							routed = time.Now()
						}
						select {
						case locked = <-flocked:
						default:
						}
						if !routed.IsZero() && (tc.held || !locked.IsZero()) {
							free()
						}
					}
					time.Sleep(10 * time.Millisecond)
				}
				late := time.Since(began) > 2*hostWait
				if sleeps >= 4 && stopAt == 0 && (tc.hung == "" || !routed.IsZero() && !locked.IsZero() || late) {
					stopAt = sleeps
					cancel()
				}
			}
			var logs strings.Builder
			f.sys.log.SetOutput(&logs)
			end, err := run(ctx, f.e, f.sys, false)
			if end != Stopped || err != nil || sleeps != stopAt {
				t.Fatalf("end %v err %v after %d sleeps, cancelled at %d", end, err, sleeps, stopAt)
			}
			if tc.hung != "" {
				var at time.Time
				select {
				case at = <-sent:
				default:
					t.Fatalf("no hung %s of %s ran", tc.call, tc.hung)
				}
				if locked.IsZero() {
					select {
					case locked = <-flocked:
					case <-time.After(hostWait):
					}
				}
				took := func(when time.Time) string {
					if when.IsZero() {
						return "never"
					}
					return when.Sub(at).Round(time.Millisecond).String()
				}
				if routed.IsZero() || routed.Sub(at) > routeBound || locked.IsZero() || !tc.held && locked.Sub(at) > routeBound || tc.held && locked.Before(freed) {
					t.Fatalf("while %s's %s hung, mail was routed after %s and its task flock taken after %s (the call returned after %s), over %s", tc.hung, tc.call, took(routed), took(locked), took(freed), routeBound)
				}
			}
			if st, _ := beat.Readiness(f.e.Home, proc.Probe, f.clock); st != beat.WatcherStopped {
				t.Fatalf("watcher %s after Run returned", st)
			}
			if _, err := os.Lstat(h.WatchPID()); err == nil {
				t.Fatal("watch.pid is left after Run returned")
			}
			if tc.row == "a task appears after an idle stretch" && len(f.inbox("t1", "soldier-1")) != 1 {
				t.Fatalf("the lead's mail was not routed: inbox %v", f.inbox("t1", "soldier-1"))
			}
			exe, _ := os.Executable()
			lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
			start, stop := fmt.Sprintf("watcher pid %d started (%s)", os.Getpid(), exe), fmt.Sprintf("watcher pid %d stops: context canceled", os.Getpid())
			if !strings.HasSuffix(lines[0], start) || !strings.HasSuffix(lines[len(lines)-1], stop) {
				t.Fatalf("watch.log %q, want the start line %q and the last line %q", logs.String(), start, stop)
			}
		})
	}
}

// A real signal must not reach the test binary, so each case runs the watcher in a subprocess,
// this test binary rerun with MUNSU_TEST_SIGTERM naming the dir it reports to: pid once the hook
// runs, pass once a pass after the dead pane's has run.
func TestRunSIGTERM(t *testing.T) {
	if dir := os.Getenv("MUNSU_TEST_SIGTERM"); dir != "" {
		f := newFixture(t)
		f.host.start = f.clock
		f.start("t1", "")
		f.host.screen["t1/soldier-1"] = []string{"bye"}
		hook := os.Getenv("MUNSU_TEST_HOOK")
		if hook != "" {
			pdir := f.plugin("pager", hook, nil)
			os.WriteFile(filepath.Join(pdir, hook+".sh"), []byte("echo $$ > "+dir+"/pid.tmp && mv "+dir+"/pid.tmp "+dir+"/pid\nsleep 30\ntouch "+dir+"/ended\n"), 0o600)
		}
		if hook == "stop" {
			f.child()
			ended, cancel := context.WithCancel(context.Background())
			cancel()
			for _, id := range []string{"gk", "kid"} {
				if _, err := task.Stop(ended, f.e, id, task.StopOpts{}); err == nil {
					t.Fatalf("a stop of %s on an ended ctx ran its apply", id)
				}
			}
		}
		var logged bytes.Buffer
		f.sys.log = log.New(io.MultiWriter(os.Stderr, &logged), "", 0)
		sleeps := 0
		f.sys.sleep = func(time.Duration) {
			sleeps++
			switch sleeps {
			case 1:
				f.host.mu.Lock()
				f.host.state["t1/soldier-1"] = proc.Dead
				f.host.mu.Unlock()
				f.advance(panePoll)
			case 2:
				os.WriteFile(filepath.Join(dir, "pass"), nil, 0o600)
			}
			time.Sleep(10 * time.Millisecond)
		}
		if end, err := serve(context.Background(), f.e, f.sys, false); end != Stopped || err != nil {
			t.Fatalf("Run returned %v, end %v", err, end)
		}
		if hook == "notice" && !strings.Contains(logged.String(), "notice was interrupted") {
			t.Fatal("hook result unlogged when Run returned")
		}
		if recs, _ := filepath.Glob(taskdir.Dir(f.e.Home.Done("*")).PendingApply()); hook == "stop" && (len(recs) != 2 || strings.Contains(logged.String(), "task kid")) {
			t.Fatalf("pending-apply.yaml %q when Run returned; log %q", recs, logged.String())
		}
		return
	}
	t.Parallel()
	for _, tc := range []struct {
		hook string
		sig  syscall.Signal
	}{{"notice", syscall.SIGTERM}, {"", syscall.SIGTERM}, {"notice", syscall.SIGHUP}, {"stop", syscall.SIGTERM}} {
		hook := tc.hook
		t.Run(fmt.Sprint(hook, " ", tc.sig), func(t *testing.T) {
			t.Parallel()
			if !slices.Contains(atStart.Signals(), os.Signal(tc.sig)) {
				t.Skipf("%v was ignored when the test started", tc.sig)
			}
			dir := t.TempDir()
			var out bytes.Buffer
			cmd := exec.Command(os.Args[0], "-test.run=^TestRunSIGTERM$", "-test.count=1")
			cmd.Env = append(os.Environ(), "MUNSU_TEST_SIGTERM="+dir, "MUNSU_TEST_HOOK="+hook)
			cmd.Stdout, cmd.Stderr = &out, &out
			noErr(t, cmd.Start())
			var werr error
			exited := make(chan struct{})
			go func() { werr = cmd.Wait(); close(exited) }()
			fail := func(why string) {
				cmd.Process.Kill()
				<-exited
				t.Fatalf("%s\n%s", why, out.String())
			}
			t.Cleanup(func() { cmd.Process.Kill(); <-exited })
			ready := filepath.Join(dir, map[bool]string{true: "pid", false: "pass"}[hook != ""])
			for deadline := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
				if _, err := os.Stat(ready); err == nil {
					break
				}
				select {
				case <-exited:
					t.Fatalf("the watcher exited before the signal: %v\n%s", werr, out.String())
				default:
				}
				if time.Now().After(deadline) {
					fail("the watcher never reached " + ready)
				}
			}
			noErr(t, cmd.Process.Signal(tc.sig))
			select {
			case <-exited:
			case <-time.After(5 * time.Second):
				fail(fmt.Sprintf("the watcher still runs 5s after its %v", tc.sig))
			}
			if werr != nil {
				t.Fatalf("the watcher exited %v\n%s", werr, out.String())
			}
			if hook == "" {
				return
			}
			if _, err := os.Stat(filepath.Join(dir, "ended")); err == nil {
				t.Fatalf("the hook ran to its end\n%s", out.String())
			}
			data, _ := os.ReadFile(filepath.Join(dir, "pid"))
			pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
			testwait.Gone(t, 2*time.Second, pid, "hook %d outlived the watcher", pid)
		})
	}
}

func TestRunIdleClears(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.start("t1", "")
	st := f.seat("t1", "soldier-1")
	st.Attention = "trust_gate"
	noErr(t, store.WriteYAML(f.sd("t1", "soldier-1").SeatYAML(), st))
	f.host.onNeeds = func() { f.stopped("t1") }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	passes := 0
	f.sys.sleep = func(time.Duration) {
		passes++
		f.host.mu.Lock()
		defer f.host.mu.Unlock()
		if slices.Contains(f.host.reports, "needs ") || passes == 1000 {
			cancel()
		}
		time.Sleep(time.Millisecond)
	}
	if end, err := run(ctx, f.e, f.sys, false); end != Stopped || err != nil {
		t.Fatal(end, err)
	}
	if got := f.host.reports[len(f.host.reports)-2:]; passes < 2 || !slices.Equal(got, []string{"needs 1 need you", "needs "}) {
		t.Fatalf("sleeps %d reports %q", passes, f.host.reports)
	}
	if data, _ := os.ReadFile(f.e.Home.WatchNeeds()); len(data) != 0 {
		t.Fatalf("watch.needs %q", data)
	}
}

func TestConfigReload(t *testing.T) {
	t.Parallel()
	t.Run("an older view runs the hook", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		before, _ := config.Load(f.e.Home)
		dir := f.plugin("logp", "done", nil)
		f.start("t1", "")
		f.handIn("t1")
		f.stale(before)
		if !f.pass() {
			t.Fatal("config did not load")
		}
		all, _ := os.ReadFile(filepath.Join(dir, "done.all"))
		disk, _ := config.Load(f.e.Home)
		if len(all) == 0 || disk.Plugins.Pins["logp"].Quarantine != "" || !slices.Equal(f.handins("t1", "soldier-1"), []string{"ok"}) {
			t.Fatalf("hook input %q, disk pin %+v, results %v, logs %v", all, disk.Plugins.Pins["logp"], f.handins("t1", "soldier-1"), f.logs)
		}
	})
	t.Run("an unpinned disk quarantines, and enabling it clears the quarantine for the next pass", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		dir := f.plugin("logp", "done", nil)
		f.start("t1", "")
		config.Update(f.e.Home, func(c *config.Config) error { delete(c.Plugins.Pins, "logp"); return nil })
		f.handIn("t1")
		f.pass()
		disk, _ := config.Load(f.e.Home)
		if rs := f.handins("t1", "soldier-1"); len(rs) != 1 || !strings.Contains(rs[0], "quarantined: no pin") || disk.Plugins.Pins["logp"].Quarantine != "no pin" {
			t.Fatalf("results %v, disk pin %+v", rs, disk.Plugins.Pins["logp"])
		}
		noErr(t, plugin.Open(f.e.Home, disk, f.e.Environ, f.sys.runner).Enable("logp", "", nil))
		f.clock = f.clock.Add(time.Minute)
		f.handIn("t1")
		f.pass()
		all, _ := os.ReadFile(filepath.Join(dir, "done.all"))
		if rs := f.handins("t1", "soldier-1"); len(rs) != 2 || !slices.Contains(rs, "ok") || len(all) == 0 {
			t.Fatalf("after enable: results %v, hook input %q", rs, all)
		}
	})
	t.Run("a config that does not load keeps the outbox, logs once, and delivers after the fix", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.start("t1", "")
		if _, err := task.Send(f.e, "t1/soldier-1", []byte("hello"), false, false); err != nil {
			t.Fatal(err)
		}
		good, _ := os.ReadFile(f.e.Home.Config())
		os.WriteFile(f.e.Home.Config(), []byte("bogus: [\n"), 0o600)
		for range 2 {
			if f.pass() {
				t.Fatal("a bad config loaded")
			}
		}
		out, _ := os.ReadDir(f.sd("t1", "lead").Outbox())
		if len(out) != 1 || len(f.inbox("t1", "soldier-1")) != 0 || len(f.logs) != 1 || !strings.Contains(f.logs[0], "config.yaml does not load") ||
			!strings.Contains(f.logs[0], "munsu config edit --file PATH") || !strings.Contains(f.logs[0], "munsu config edit --editor") || !strings.Contains(f.logs[0], "munsu check") {
			t.Fatalf("outbox %d, inbox %v, logs %q", len(out), f.inbox("t1", "soldier-1"), f.logs)
		}
		os.WriteFile(f.e.Home.Config(), good, 0o600)
		if !f.pass() || len(f.inbox("t1", "soldier-1")) != 1 || len(f.logs) != 2 || f.logs[1] != "config.yaml loads again" {
			t.Fatalf("after the fix: inbox %v, logs %q", f.inbox("t1", "soldier-1"), f.logs)
		}
		f.pass()
		os.WriteFile(f.e.Home.Config(), []byte("bogus: [\n"), 0o600)
		f.pass()
		f.pass()
		os.WriteFile(f.e.Home.Config(), good, 0o600)
		f.pass()
		if len(f.logs) != 4 || f.logs[2] != f.logs[0] || f.logs[3] != "config.yaml loads again" {
			t.Fatalf("a second break with the same error: logs %q", f.logs)
		}
	})
}

func TestRunBadConfig(t *testing.T) {
	for _, tc := range []struct {
		name   string
		make   func(t *testing.T, path string, good []byte)
		loads  bool
		logged string
	}{
		{"yaml that does not decode", func(t *testing.T, path string, _ []byte) { os.WriteFile(path, []byte("bogus: [\n"), 0o600) }, false, "config.yaml does not load"},
		{"a fifo", func(t *testing.T, path string, _ []byte) {
			noErr(t, errors.Join(os.Remove(path), syscall.Mkfifo(path, 0o600)))
		}, false, "not a regular file"},
		{"a file over config.MaxSize", func(t *testing.T, path string, good []byte) {
			os.WriteFile(path, padded(good, config.MaxSize+1), 0o600)
		}, false, "over 1048576 bytes"},
		{"a file of config.MaxSize", func(t *testing.T, path string, good []byte) { os.WriteFile(path, padded(good, config.MaxSize), 0o600) }, true, ""},
		{"a link to a regular file", func(t *testing.T, path string, good []byte) {
			real := path + ".real"
			noErr(t, errors.Join(os.Remove(path), os.WriteFile(real, good, 0o600), os.Symlink(real, path)))
		}, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.start("t1", "")
			if _, err := task.Send(f.e, "t1/soldier-1", []byte("hello"), false, false); err != nil {
				t.Fatal(err)
			}
			good, _ := os.ReadFile(f.e.Home.Config())
			tc.make(t, f.e.Home.Config(), good)
			var logs strings.Builder
			f.sys.log = log.New(&logs, "", 0)
			type result struct {
				end End
				err error
			}
			done := make(chan result, 1)
			go func() { end, err := run(context.Background(), f.e, f.sys, true); done <- result{end, err} }()
			select {
			case r := <-done:
				if r.end != Ran || r.err != nil {
					t.Fatal(r.end, r.err)
				}
			case <-time.After(time.Minute):
				t.Fatal("the watcher waited on config.yaml")
			}
			if _, err := os.Stat(f.e.Home.WatchBeat()); err != nil || (len(f.inbox("t1", "soldier-1")) == 1) != tc.loads || !strings.Contains(logs.String(), tc.logged) {
				t.Fatalf("beat %v, inbox %v, logs %q", err, f.inbox("t1", "soldier-1"), logs.String())
			}
		})
	}
}

func TestRunRecoversFirst(t *testing.T) {
	f := newFixture(t)
	dir := f.plugin("forge", "stop, done", map[string]string{"stop": `{"refuse":"remote down"}`})
	f.start("t1", "")
	f.start("t2", "")
	if _, err := task.Stop(context.Background(), f.e, "t1", task.StopOpts{Discard: true}); err == nil {
		t.Fatal("apply should fail")
	}
	os.Remove(filepath.Join(dir, "stop.out"))
	for _, hook := range []string{"stop", "done"} {
		os.WriteFile(filepath.Join(dir, hook+".sh"), []byte(`echo `+hook+` >> "$d/order"`+"\n"), 0o600)
	}
	f.handIn("t2")
	good, _ := os.ReadFile(f.e.Home.Config())
	noErr(t, os.WriteFile(f.e.Home.Config(), []byte("bogus: [\n"), 0o600))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sleeps := 0
	f.sys.sleep = func(time.Duration) {
		switch sleeps++; sleeps {
		case 1:
			os.WriteFile(f.e.Home.Config(), good, 0o600)
		case 2:
			for i := 0; i < 500 && !strings.Contains(f.read(f.e.Home.Plugins("forge", "order")), "done"); i++ {
				time.Sleep(10 * time.Millisecond)
			}
			f.stopped("t2")
			cancel()
		case 5:
			t.Fatal("the watcher never stopped")
		}
	}
	if end, err := run(ctx, f.e, f.sys, false); end != Stopped || err != nil {
		t.Fatal(end, err)
	}
	if order, _ := os.ReadFile(filepath.Join(dir, "order")); string(order) != "stop\ndone\n" {
		t.Fatalf("hook order %q", order)
	}
	t.Run("queued tasks survive watcher restarts", func(t *testing.T) {
		f := newFixture(t)
		f.e.Config.MaxTasks = 2
		ctx := context.Background()
		submit := func(id string, after ...string) *task.Task {
			t.Helper()
			k, err := task.Start(ctx, f.e, task.StartOpts{ID: id, Project: "p", Brief: id, After: after})
			noErr(t, err)
			return k
		}
		stop := func(id string, discard bool) {
			t.Helper()
			if _, err := task.Stop(ctx, f.e, id, task.StopOpts{Discard: discard}); err != nil {
				t.Fatal(err)
			}
		}
		first, unused := submit("first"), submit("unused")
		dependent := submit("dependent", "first")
		followUp := submit("followup", "dependent", "first")
		unrelated := submit("unrelated")
		for _, k := range []*task.Task{dependent, followUp, unrelated} {
			if k.Queued == nil || task.IsTask(f.e.Home, k.ID) {
				t.Fatalf("task %s was not queued without a live task", k.ID)
			}
		}
		stop(unused.ID, true)
		f.w = newWatcher(ctx, f.e, f.sys)
		f.files()
		if k, err := task.LoadAs(f.e, unrelated.ID, unrelated.UUID); err != nil || k.Lead != first.Lead {
			t.Fatalf("unrelated task did not bypass blocked entries with its lead: %v, %v", k, err)
		}
		stop(first.ID, false)
		if _, skipped, err := task.GC(f.e, -time.Hour, false); err != nil || len(skipped) != 1 {
			t.Fatalf("GC did not pin prerequisite: skipped %v, err %v", skipped, err)
		}
		record, err := task.Stopped(f.e, first.ID)
		if err != nil || record == nil {
			t.Fatalf("prerequisite record: %v, %v", record, err)
		}
		apply := record.Dir().PendingApply()
		noErr(t, os.WriteFile(apply, []byte("{}\n"), 0o600))
		f.files()
		if task.IsTask(f.e.Home, dependent.ID) {
			t.Fatal("dependent started before the prerequisite's stop apply finished")
		}
		noErr(t, os.Remove(apply))
		f.files()
		if _, err := task.LoadAs(f.e, dependent.ID, dependent.UUID); err != nil {
			t.Fatal(err)
		}
		stop(dependent.ID, true)
		if k := submit(dependent.ID); k.UUID == dependent.UUID {
			t.Fatal("task id reuse did not create a new instance")
		}
		f.files()
		q, err := task.Queue(f.e)
		if err != nil || len(q) != 1 || q[0].ID != followUp.ID || q[0].State != "blocked" || !strings.Contains(strings.Join(q[0].Blocked, " "), "stopped without completing") {
			t.Fatalf("discarded prerequisite was satisfied by id reuse: %v, %v", q, err)
		}
	})
}
