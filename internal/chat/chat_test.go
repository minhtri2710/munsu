package chat

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/testwait"
)

func noErr(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// fakeBin holds e2e/testdata/fakelead, the agent of every test here.
var fakeBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "munsu-chat")
	if err == nil {
		var out []byte
		if out, err = exec.Command("go", "build", "-o", filepath.Join(dir, "fakelead"), "../../e2e/testdata/fakelead").CombinedOutput(); err != nil {
			err = fmt.Errorf("%w: %s", err, out)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fakeBin = dir
	if h := os.Getenv("CHAT_TEST_SERVE"); h != "" {
		os.RemoveAll(dir)
		fakeBin = os.Getenv("CHAT_TEST_BIN")
		serveProcess(h)
		os.Exit(0)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// rig is a home with project app and one chat of it.
type rig struct {
	*testing.T
	h, repo, id string
	home        store.Home
	env         []string
	m           *Manager
	stop        func()
	logs        *syncLog
	// model is config.yaml's defaults.chat_model.
	model atomic.Value
	guard harness.LiveGuard
}

type syncLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func newRig(t *testing.T, env ...string) *rig {
	h, err := filepath.EvalSymlinks(t.TempDir())
	noErr(t, err)
	r := &rig{T: t, h: h, repo: filepath.Join(h, "repo"), home: store.Home{Root: filepath.Join(h, ".munsu")}, logs: &syncLog{}}
	// An agent in a turn outlives its serve, but no test.
	t.Cleanup(func() {
		var id proc.Ident
		if store.ReadYAML(task.ChatIdent(r.home, r.id), 64<<10, &id) == nil {
			harness.EndLive(id, time.Second)
		}
	})
	r.env = append([]string{"HOME=" + h, "PATH=" + fakeBin + ":/usr/bin:/bin"}, env...)
	noErr(t, os.MkdirAll(r.home.Harnesses(), 0o700))
	noErr(t, os.MkdirAll(r.home.Tasks(), 0o700))
	noErr(t, os.MkdirAll(r.repo, 0o700))
	yml, err := os.ReadFile("../../e2e/testdata/fakelead.yaml")
	noErr(t, err)
	noErr(t, os.WriteFile(r.home.Harnesses("fakelead.yaml"), yml, 0o600))
	r.serve()
	c, err := r.m.New("app", "fakelead")
	noErr(t, err)
	r.id = c.ID
	return r
}

func (r *rig) load() (task.Env, error) {
	model, _ := r.model.Load().(string)
	return task.Env{Home: r.home, Sys: task.OS(), Environ: r.env, Config: &config.Config{Defaults: config.Defaults{ChatModel: model}, Projects: map[string]config.Project{"app": {Path: r.repo}}}}, nil
}

// serve runs the chats as a munsu serve does; r.stop ends it.
func (r *rig) serve() {
	r.Helper()
	m := New(r.home, r.load, log.New(r.logs, "", 0))
	m.guard = r.guard
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()
	r.m, r.stop = m, sync.OnceFunc(func() { cancel(); <-done })
	r.Cleanup(r.stop)
	r.until("an owner", func() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.owner })
}

func (r *rig) until(what string, ok func() bool) {
	r.Helper()
	testwait.Until(r, 30*time.Second, 20*time.Millisecond, ok, "no %s; the agent and serve said:\n%v%v", what, stringer(r.said), stringer(func() string {
		r.logs.mu.Lock()
		defer r.logs.mu.Unlock()
		return r.logs.b.String()
	}))
}

// stringer is a text read only once it is printed.
type stringer func() string

func (s stringer) String() string { return s() }

// said is what the fake agent logged: each start and each message it took.
func (r *rig) said() string {
	b, _ := os.ReadFile(filepath.Join(r.h, "fakelead.log"))
	return strings.ReplaceAll(string(b), r.id+" ", "")
}

func (r *rig) send(text string) {
	r.Helper()
	noErr(r, r.m.Send(r.Context(), r.id, text, false))
}

func (r *rig) turn(state string) task.Chat {
	r.Helper()
	var c task.Chat
	r.until("turn "+state, func() bool {
		var err error
		c, err = task.LoadChat(r.home, r.id)
		return err == nil && c.Turn.State == state
	})
	return c
}

// task makes a live task the chat leads.
func (r *rig) task(id string) taskdir.Dir {
	r.Helper()
	d := taskdir.Dir(r.home.Tasks(id))
	noErr(r, os.MkdirAll(d.Seat(taskdir.Lead).Inbox(), 0o700))
	ly, _, err := layout.Source("solo", r.home.Layouts())
	noErr(r, err)
	noErr(r, os.WriteFile(d.LayoutYAML(), ly, 0o600))
	noErr(r, store.WriteYAML(d.TaskYAML(), task.Task{ID: id, UUID: task.NewUUID(), Project: "app", Host: "tmux", Lead: pane.ChatAddr(r.id)}))
	return d
}

func (r *rig) mail(d taskdir.Dir, text string) {
	r.Helper()
	noErr(r, d.Put(d.Seat(taskdir.Lead).Inbox(), task.NewUUID(), taskdir.Message("t/soldier-1", taskdir.Lead, false, []byte(text)), time.Now()))
}

func (r *rig) wakes() int { return strings.Count(r.said(), "took "+task.ChatWake) }

// still fails when the agent is woken again within two passes.
func (r *rig) still(n int) {
	r.Helper()
	time.Sleep(2*poll + poll/2)
	if got := r.wakes(); got != n {
		r.Fatalf("%d wakes, want %d:\n%s", got, n, r.said())
	}
}

// pid is the agent's process as the chat's record names it.
func (r *rig) pid() proc.Ident {
	r.Helper()
	var id proc.Ident
	noErr(r, store.ReadYAML(task.ChatIdent(r.home, r.id), 64<<10, &id))
	return id
}

func (r *rig) gone(id proc.Ident) {
	r.Helper()
	r.until(fmt.Sprintf("end of agent %d", id.PID), func() bool {
		now, err := proc.Probe(id.PID)
		return err != nil || !now.SameStart(id) || now.Defunct
	})
}

// inbox is what munsu inbox gives the chat's agent, or with chat "" any other lead.
func (r *rig) inbox(chat string) string {
	r.Helper()
	e, _ := r.load()
	e.Chat = chat
	ms, err := task.Inbox(e, "", "", false, false)
	noErr(r, err)
	var b strings.Builder
	for _, m := range ms {
		// The first line frames who said it.
		_, body, framed := strings.Cut(strings.TrimSpace(m.Text), "\n")
		if !framed {
			body = m.Text
		}
		fmt.Fprintln(&b, strings.TrimSpace(body))
	}
	return b.String()
}

func TestTurns(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.send("say hi\nand more")
	if c := r.turn(task.TurnDone); c.Title != "say hi" || c.Seen.Size == 0 {
		t.Fatalf("chat %+v", c)
	}
	first := r.pid()
	r.send("hold")
	r.turn(task.TurnRunning)
	r.send("later")
	r.until("the queue kept", func() bool { c, _ := task.LoadChat(r.home, r.id); return len(c.Queue) == 1 })
	q, err := r.m.Stop(t.Context(), r.id)
	if noErr(t, err); len(q) != 1 || q[0] != "later" {
		t.Fatalf("queued %q", q)
	}
	if c := r.turn(task.TurnStopped); len(c.Queue) != 0 {
		t.Fatalf("queue %q", c.Queue)
	}
	// A command's notice shows with no turn going. A turn's end drops it and the other ordinary
	// ones, and keeps the warnings and errors.
	notes := func(want ...Note) {
		t.Helper()
		st, _, err := r.m.State(r.id)
		if noErr(t, err); !slices.Equal(st.Notes, want) {
			t.Fatalf("notes %+v, want %+v", st.Notes, want)
		}
	}
	r.send("/notify info said")
	notes(Note{Text: "said"})
	r.send("notify info one;warning two;error three")
	r.turn(task.TurnDone)
	notes(Note{"two", true}, Note{"three", true})
	r.send("fail")
	if c := r.turn(task.TurnFailed); !strings.Contains(c.Turn.Why, "429") {
		t.Fatalf("turn %+v", c.Turn)
	}
	r.send("ask confirm")
	r.until("the dialog", func() bool { st, _, err := r.m.State(r.id); return err == nil && len(st.Dialogs) == 1 })
	st, _, _ := r.m.State(r.id)
	noErr(t, r.m.Answer(r.id, st.Dialogs[0].ID, Answer{Yes: true}))
	r.turn(task.TurnDone)
	if now := r.pid(); now.PID != first.PID {
		t.Fatalf("a second process, %d after %d", now.PID, first.PID)
	}
	r.send("crash")
	if c := r.turn(task.TurnCut); c.Turn.Why == "" {
		t.Fatalf("turn %+v", c.Turn)
	}
	r.until("why it ended", func() bool {
		st, _, _ := r.m.State(r.id)
		return st.Err != nil && !st.On && strings.Contains(st.Err.Error(), "boom")
	})
	// The next message goes on with the same session, in a new process.
	r.send("again")
	r.turn(task.TurnDone)
	if n := strings.Count(r.said(), "start pid"); n != 2 {
		t.Fatalf("%d starts:\n%s", n, r.said())
	}
	if n := strings.Count(r.said(), "git 'maintenance.auto=false'"); n != 2 {
		t.Fatalf("%d starts whose git runs no maintenance beside the seats, want 2:\n%s", n, r.said())
	}
	if err := r.m.Send(t.Context(), r.id, " \n", false); err == nil {
		t.Fatal("an empty message was sent")
	}
}

func TestWake(t *testing.T) {
	t.Parallel()
	t.Run("once a message, between turns", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		d := r.task("fix")
		r.mail(d, "one")
		r.until("the wake", func() bool { return r.wakes() == 1 })
		r.turn(task.TurnDone)
		// It is woken once, whether it reads the mail or not.
		r.still(1)
		if got := r.inbox(r.id); got != "one\n" {
			t.Fatalf("inbox %q", got)
		}
		r.send("hold")
		r.turn(task.TurnRunning)
		r.mail(d, "two")
		e, _ := r.load()
		noErr(t, task.TellLead(e, "tmux", pane.ChatAddr(r.id), "a word of its own"))
		r.still(1)
		_, err := r.m.Stop(t.Context(), r.id)
		noErr(t, err)
		r.until("the wake after the turn", func() bool { return r.wakes() == 2 })
		r.still(2)
		if got := r.inbox(""); got != "" {
			t.Fatalf("another lead took the chat's mail: %q", got)
		}
		if got := r.inbox(r.id); !strings.Contains(got, "two") || !strings.Contains(got, "a word of its own") {
			t.Fatalf("inbox %q", got)
		}
		// A formula run's mail wakes it too, and mail read in time does not.
		run := task.NewUUID()
		noErr(t, os.MkdirAll(r.home.FormulaRuns(run), 0o700))
		noErr(t, task.TellRun(e, run, "app", pane.ChatAddr(r.id).String(), 1, "run done"))
		r.until("the run's wake", func() bool { return r.wakes() == 3 })
		r.still(3)
		if got := r.inbox(""); got != "" {
			t.Fatalf("another lead took the run's mail: %q", got)
		}
		if got := r.inbox(r.id); got != "run done\n" {
			t.Fatalf("inbox %q", got)
		}
	})
	t.Run("a serve that ends loses none", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.stop()
		r.mail(r.task("fix"), "one")
		r.serve()
		r.until("the wake", func() bool { return r.wakes() == 1 })
		r.turn(task.TurnDone)
		r.stop()
		r.serve()
		r.still(1)
	})
	t.Run("an agent that cannot start is not tried without end", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		noErr(t, os.Rename(r.repo, r.repo+".gone"))
		d := r.task("fix")
		r.mail(d, "one")
		r.until("the reason", func() bool {
			st, _, _ := r.m.State(r.id)
			return st.Err != nil && strings.Contains(st.Err.Error(), "gone")
		})
		noErr(t, os.Rename(r.repo+".gone", r.repo))
		r.still(0)
		r.send("hi")
		r.until("the wake after his message", func() bool { return r.wakes() == 1 })
	})
}

func TestOwner(t *testing.T) {
	t.Parallel()
	t.Run("one serve at a time, and the next goes on with the agent", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.send("hold")
		r.turn(task.TurnRunning)
		id := r.pid()
		first := r.stop
		m := New(r.home, r.load, log.New(r.logs, "", 0))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); m.Run(ctx) }()
		t.Cleanup(func() { cancel(); <-done })
		time.Sleep(poll)
		if err := m.Send(t.Context(), r.id, "hi", false); err == nil || !strings.Contains(err.Error(), "another munsu serve") {
			t.Fatalf("a second owner: %v", err)
		}
		first()
		r.until("the second to take over", func() bool { return m.Send(t.Context(), r.id, "hi", true) == nil })
		r.turn(task.TurnDone)
		if now := r.pid(); now != id || strings.Count(r.said(), "start pid") != 1 {
			t.Fatalf("agent %+v after %+v:\n%s", now, id, r.said())
		}
	})
	t.Run("what a killed serve left is ended", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.stop()
		// Its group is its own, and it hears neither the end of stdin nor SIGTERM.
		argv := []string{filepath.Join(fakeBin, "fakelead"), "--session-id", r.id}
		pid, wait, err := proc.Start(argv, append(r.env, "FAKELEAD_DEAF=1"), r.repo, nil, nil, nil)
		noErr(t, err)
		go wait()
		t.Cleanup(func() { syscall.Kill(-pid, syscall.SIGKILL) })
		r.until("the deaf agent", func() bool { return strings.Contains(r.said(), "start pid "+strconv.Itoa(pid)) })
		time.Sleep(200 * time.Millisecond)
		id, err := proc.Probe(pid)
		noErr(t, err)
		noErr(t, store.WriteYAML(task.ChatIdent(r.home, r.id), id))
		noErr(t, r.m.update(r.id, func(c *task.Chat) { c.Turn.State = task.TurnRunning }))
		r.serve()
		r.gone(id)
		r.turn(task.TurnCut)
		if _, err := os.Stat(task.ChatIdent(r.home, r.id)); !os.IsNotExist(err) {
			t.Fatalf("ident: %v", err)
		}
		// Another process under a recorded pid is left alone.
		r.stop()
		id.PID = os.Getpid()
		noErr(t, store.WriteYAML(task.ChatIdent(r.home, r.id), id))
		r.serve()
	})
}

func TestClose(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.send("hold")
	r.until("the turn", func() bool { st, _, _ := r.m.State(r.id); return st.Busy })
	if _, err := r.m.Close(r.id); err == nil || !strings.Contains(err.Error(), "stop the turn") {
		t.Fatalf("closed in a turn: %v", err)
	}
	if _, err := r.m.Stop(t.Context(), r.id); err != nil {
		t.Fatal(err)
	}
	r.turn(task.TurnStopped)
	id := r.pid()
	line, err := r.m.Close(r.id)
	noErr(t, err)
	if want := "cd " + r.repo + " && fakelead --session-id " + r.id; line != want {
		t.Fatalf("resume line %q, want %q", line, want)
	}
	r.gone(id)
	d := r.task("fix")
	r.mail(d, "one")
	r.still(0)
	if err := r.m.Send(t.Context(), r.id, "hi", false); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("a closed chat: %v", err)
	}
	// Its session goes on in a terminal there, whose lead reads the mail.
	time.Sleep(time.Second)
	c := exec.Command("/bin/sh", "-c", strings.Replace(line, "fakelead", filepath.Join(fakeBin, "fakelead"), 1))
	c.Env = r.env
	in, err := c.StdinPipe()
	noErr(t, err)
	noErr(t, c.Start())
	fmt.Fprintln(in, `{"id":"1","type":"prompt","message":"in the terminal"}`)
	r.until("the terminal's turn", func() bool { return strings.Contains(r.said(), "in the terminal") })
	if got := r.inbox(""); got != "one\n" {
		t.Fatalf("the terminal's inbox %q", got)
	}
	if err := r.m.Reopen(r.id); err == nil || !strings.Contains(err.Error(), "pid ") {
		t.Fatalf("reopened under a terminal that holds it: %v", err)
	}
	in.Close()
	noErr(t, c.Wait())
	noErr(t, r.m.Reopen(r.id))
	r.send("back")
	r.turn(task.TurnDone)
}

// TestRefused: why the agent took no message is told until it takes one, also once its idle process has
// ended, and what says nothing of the agent is not told so.
func TestRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	file := filepath.Join(r.h, "fakelead.refuse")
	refuse := func(why string) {
		t.Helper()
		noErr(t, os.WriteFile(file, []byte(why), 0o600))
	}
	send := func(text, want string) {
		t.Helper()
		var ref *refusal.Refusal
		if err := r.m.Send(t.Context(), r.id, text, false); !errors.As(err, &ref) || !strings.Contains(ref.Why, want) || ref.Step == "" {
			t.Errorf("%v, want a refusal of %q", err, want)
		}
	}
	state := func(on bool, want string) {
		t.Helper()
		st, _, err := r.m.State(r.id)
		if noErr(t, err); st.On != on || (st.Err != nil) != (want != "") || want != "" && !strings.Contains(st.Err.Error(), want) {
			t.Errorf("on %v, err %v; want %v, %q", st.On, st.Err, on, want)
		}
	}
	refuse("No API key found. Use /login")
	send("first", "No API key found")
	state(true, "No API key found")
	first := r.pid()
	noErr(t, os.Remove(file))
	r.send("first")
	r.turn(task.TurnDone)
	state(true, "")
	if now := r.pid(); now.PID != first.PID {
		t.Fatalf("a second process, %d after %d", now.PID, first.PID)
	}

	send(" \n", "is empty")
	send(strings.Repeat("a", maxWaiting+1), "1 MiB")
	state(true, "")
	r.send("hold")
	r.until("the turn", func() bool { st, _, _ := r.m.State(r.id); return st.Busy })
	refuse("not while it compacts")
	send("later", "not while it compacts")
	state(true, "")
	_, err := r.m.Stop(t.Context(), r.id)
	noErr(t, err)
	r.turn(task.TurnStopped)

	send("again", "not while it compacts")
	a, err := r.m.agent(r.id)
	noErr(t, err)
	a.mu.Lock()
	a.used = time.Now().Add(-2 * idleEnd)
	a.mu.Unlock()
	r.until("its idle end", func() bool { st, _, _ := r.m.State(r.id); return !st.On })
	state(false, "not while it compacts")
	_, err = r.m.Close(r.id)
	noErr(t, err)
	noErr(t, r.m.Reopen(r.id))
	state(false, "")
}

// TestModel: every start of a chat's agent has the model defaults.chat_model names then, and one it
// cannot run is refused before it gets a message.
func TestModel(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	n := 0
	// started sends a message, which starts the agent with args, or finds it running with "same".
	started := func(when, args string) {
		t.Helper()
		if args != "same" {
			n++
		}
		r.send(when)
		r.until(when, func() bool {
			c, err := task.LoadChat(r.home, r.id)
			return err == nil && c.Turn.State == task.TurnDone && c.Turn.Said == when
		})
		starts := regexp.MustCompile("start pid [0-9]+(.*)\n").FindAllStringSubmatch(r.said(), -1)
		if len(starts) != n || args != "same" && starts[n-1][1] != args {
			t.Fatalf("%s: starts %q, want %d, the last with %q", when, starts, n, args)
		}
	}
	started("unset", "")
	r.model.Store("p/m")
	started("changed", " --model p/m")
	started("a second message", "same")
	if st, _, _ := r.m.State(r.id); st.Model != "p/m" {
		t.Fatalf("state %+v", st)
	}
	r.send("crash")
	r.until("its end", func() bool { st, _, _ := r.m.State(r.id); return st.Err != nil && !st.On })
	started("restarted", " --model p/m")
	line, err := r.m.Close(r.id)
	if noErr(t, err); !strings.HasSuffix(line, " --session-id "+r.id+" --model p/m") {
		t.Fatalf("resume line %q", line)
	}
	noErr(t, r.m.Reopen(r.id))
	started("reopened", " --model p/m")

	for model, why := range map[string]string{"m": "would run p/m", "p/m:fast": "would run p/m", "none/m": "Model not found", "out/m": "No API key found"} {
		r.model.Store(model)
		var ref *refusal.Refusal
		if err := r.m.Send(t.Context(), r.id, "lost", false); !errors.As(err, &ref) || !strings.Contains(ref.Why, why) || !strings.Contains(ref.Why, model) || !strings.Contains(ref.Step, "defaults.chat_model") {
			t.Errorf("%s: %v, want a refusal of %q", model, err, why)
		}
		n++
	}
	r.model.Store("p/m:high")
	started("with an effort", " --model p/m:high")

	yml, err := os.ReadFile(r.home.Harnesses("fakelead.yaml"))
	noErr(t, err)
	noErr(t, os.WriteFile(r.home.Harnesses("fakelead.yaml"), regexp.MustCompile("(?m)^model: .*\n").ReplaceAll(yml, nil), 0o600))
	line, err = r.m.Close(r.id)
	if noErr(t, err); strings.Contains(line, "--model") {
		t.Fatalf("a harness that takes no model: %q", line)
	}
	noErr(t, r.m.Reopen(r.id))
	if err := r.m.Send(t.Context(), r.id, "lost", false); err == nil || !strings.Contains(err.Error(), "takes no model") {
		t.Fatalf("a harness that takes no model: %v", err)
	}
	if strings.Contains(r.said(), "took lost") {
		t.Fatalf("a refused message was taken:\n%s", r.said())
	}
}

// TestCallerChat: a munsu run by the chat's agent is the chat's, and one that only carries its
// variable is not.
func TestCallerChat(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	self, err := proc.Probe(os.Getpid())
	noErr(t, err)
	env := []string{harness.ChatEnv + "=" + r.id}
	if got := task.CallerChat(r.home, env); got != "" {
		t.Fatalf("a chat with no process: %q", got)
	}
	noErr(t, store.WriteYAML(task.ChatIdent(r.home, r.id), self))
	if got := task.CallerChat(r.home, env); got != r.id {
		t.Fatalf("under the agent: %q", got)
	}
	c := exec.Command("sleep", "60")
	noErr(t, c.Start())
	t.Cleanup(func() { c.Process.Kill(); c.Wait() })
	other, err := proc.Probe(c.Process.Pid)
	noErr(t, err)
	noErr(t, store.WriteYAML(task.ChatIdent(r.home, r.id), other))
	if got := task.CallerChat(r.home, env); got != "" {
		t.Fatalf("beside the agent: %q", got)
	}
	noErr(t, os.Remove(task.ChatIdent(r.home, r.id)))
}
