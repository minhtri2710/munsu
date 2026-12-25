package task

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/plugin/hook"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"go.yaml.in/yaml/v3"
)

func headlessFixture(t *testing.T) *fixture {
	f := newFixture(t)
	adapter := fakeHarness + "headless: {args: [-p], format: claude-stream-json}\n"
	noErr(t, os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(adapter), 0o600))
	bin := t.TempDir()
	noErr(t, os.WriteFile(filepath.Join(bin, "fakeagent"), []byte("#!/bin/sh\necho '{\"type\":\"result\",\"result\":\"ok\"}'\n"), 0o700))
	f.e.Environ = append(f.e.Environ, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	noErr(t, os.WriteFile(f.e.Home.Layouts("head.yaml"), []byte(
		"name: head\nroles:\n"+
			"  soldier: {harness: fake, count: 1, access: write, hand_in: true, prompt: soldier.md, headless: true, worktree: git-worktree}\n"+
			"  reviewer: {harness: fake, count: 2, access: read, prompt: reviewer.md, headless: true}\n"), 0o600))
	hk := argsKey(adapter, "", "")
	v, err := os.ReadFile(f.e.Home.Verified())
	noErr(t, err)
	noErr(t, os.WriteFile(f.e.Home.Verified(), []byte(string(v)+
		"- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+hk+"}\n"+
		"- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+hk+", headless: true, writer: true}\n"+
		"- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+hk+", headless: true}\n"), 0o600))

	return f
}

func TestStartHeadlessWritesIdentAndClearsLaunch(t *testing.T) {
	f := headlessFixture(t)
	const run = "0f8fad5b-d9cb-469f-a165-70867728950c"
	tk, err := Start(context.Background(), f.e, StartOpts{ID: "thl", UUID: run, Brief: "do it", Project: "p", Layout: "head"})
	noErr(t, err)
	// The run given to the start is the one its record holds, and no other is found.
	if saved, err := Load(f.e, "thl"); err != nil || tk.UUID != run || saved.UUID != run {
		t.Fatalf("started run %s, recorded %+v, %v; want %s", tk.UUID, saved, err, run)
	}
	for uuid, state := range map[string]string{run: RunLive, NewUUID(): RunAbsent} {
		if got, err := FindRun(f.e, "thl", uuid); err != nil || got.State != state {
			t.Fatalf("run %s is %+v, %v; want %s", uuid, got, err, state)
		}
	}
	// A resume reports the runs the watcher has not started as queued, not running.
	resumeReport := func() string {
		got, err := Start(context.Background(), f.e, StartOpts{ID: "thl"})
		noErr(t, err)
		var have []string
		for _, r := range got.Resumed {
			have = append(have, r.Seat+" "+r.Outcome)
		}
		return strings.Join(have, ", ")
	}
	if got := resumeReport(); got != "soldier-1 queued" {
		t.Fatalf("resume report before any run = %q", got)
	}
	// Use OS Sys probe/kill for the real subprocess.
	osSys := OS()
	f.e.Sys.probe = osSys.probe
	f.e.Sys.kill = osSys.kill

	wait, err := StartHeadless(context.Background(), f.e, tk, "soldier-1")
	noErr(t, err)
	noErr(t, wait())
	if got := resumeReport(); !strings.HasPrefix(got, "soldier-1 running") {
		t.Fatalf("resume report once its run started = %q", got)
	}

	id, err := tk.ident("soldier-1")
	noErr(t, err)
	if id.PID <= 0 || id.Program != "fakeagent" {
		t.Fatalf("ident = %+v, want live PID and Program=fakeagent", id)
	}
	s, err := tk.seat("soldier-1")
	noErr(t, err)
	if s.Launch != nil {
		t.Fatalf("seat.Launch = %+v, want nil after StartHeadless", s.Launch)
	}
	if _, err := os.Stat(tk.SeatDir("soldier-1").HeadlessOut()); err != nil {
		t.Fatalf("headless.out missing: %v", err)
	}
	if _, err := os.Stat(tk.SeatDir("soldier-1").HeadlessErr()); err != nil {
		t.Fatalf("headless.err missing: %v", err)
	}
	// RunWaits is false for unspawned (Gen 0) and already-collected (Collected >= Gen) seats,
	// and true for a spawned uncollected seat (Gen 1, Collected 0).
	if tk.RunWaits("soldier-1", &taskdir.Seat{Role: "soldier", Gen: 0}, os.ErrNotExist, "") {
		t.Fatal("RunWaits returned true for unspawned Gen 0 seat")
	}
	if tk.RunWaits("soldier-1", &taskdir.Seat{Role: "soldier", Gen: 1, Collected: 1}, os.ErrNotExist, "") {
		t.Fatal("RunWaits returned true for already-collected generation")
	}
	if !tk.RunWaits("soldier-1", &taskdir.Seat{Role: "soldier", Gen: 1, Collected: 0}, os.ErrNotExist, "") {
		t.Fatal("RunWaits returned false for spawned uncollected seat")
	}
	// Collect reads headless.out confined via os.Root, rejecting an escaping symlink.
	outside := t.TempDir()
	noErr(t, os.WriteFile(filepath.Join(outside, "out"), []byte("{\"type\":\"result\",\"result\":\"forged\"}\n"), 0o600))
	noErr(t, os.Remove(tk.SeatDir("soldier-1").HeadlessOut()))
	noErr(t, os.Symlink(filepath.Join(outside, "out"), tk.SeatDir("soldier-1").HeadlessOut()))
	if _, _, perr, _ := tk.Collect(f.e, "soldier-1", s); perr == nil {
		t.Fatal("Collect accepted symlinked headless.out escaping task dir")
	}
}

func TestBatchAdmission(t *testing.T) {
	f := headlessFixture(t)
	ctx := context.Background()
	f.e.Config.Budgets.Workspace.MaxTokens = 100
	var wg sync.WaitGroup
	var tasks [2]*Task
	var errs [2]error
	for i, id := range []string{"one", "two"} {
		wg.Go(func() {
			tasks[i], errs[i] = Start(ctx, f.e, StartOpts{ID: id, Brief: "do it", Layout: "head", Project: "p"})
		})
	}
	wg.Wait()
	j := 0
	if tasks[0] == nil {
		j = 1
	}
	if tasks[j] == nil || errs[j] != nil || tasks[1-j] != nil || !errors.Is(errs[1-j], ErrBudget) {
		t.Fatalf("competing starts: %v %v", tasks, errs)
	}
	tk, err := Load(f.e, tasks[j].ID)
	noErr(t, err)
	check := func(n int) {
		t.Helper()
		scopes, err := ProjectBudgets(f.e, "p")
		noErr(t, err)
		if len(scopes) != 1 || scopes[0].Spent.Uncollected != n {
			t.Fatalf("pending: %+v, want %d", scopes, n)
		}
	}
	check(1)
	// Restart can replace a reservation that demonstrably never launched.
	noErr(t, Restart(ctx, f.e, tk.ID, "soldier-1", false, "", ""))
	tk, err = Load(f.e, tk.ID)
	noErr(t, err)
	st, err := tk.seat("soldier-1")
	noErr(t, err)
	if st.Gen != 2 || tk.Admitted["soldier-1"] != 2 {
		t.Fatalf("replacement: %+v, %+v", st, tk.Admitted)
	}
	st.Collected = 2
	st.Usage = &taskdir.Usage{Runs: 1, InputTokens: 5}
	noErr(t, tk.dir.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), st))
	check(0)
	// Refusals must precede any generation change, including an unknown dollar spend.
	for _, row := range []struct {
		task, seat int64
		cost       float64
		scope      string
	}{{5, 6, 0, "task "}, {6, 5, 0, "seat "}, {6, 6, 1, "unknown"}, {6, 6, 0, ""}} {
		b := &f.e.Config.Budgets
		b.Task.MaxTokens, b.Seat.MaxTokens, b.Seat.MaxCostUSD = row.task, row.seat, row.cost
		st.Usage.CostIncomplete = 1
		noErr(t, tk.dir.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), st))
		err := Restart(ctx, f.e, tk.ID, "soldier-1", false, "", "")
		want(t, err, row.scope)
		fresh, err := tk.seat("soldier-1")
		noErr(t, err)
		if row.scope != "" && fresh.Gen != st.Gen {
			t.Fatal("refusal changed generation")
		}
		if row.scope == "" {
			st = fresh
		}
	}
	st.Collected = st.Gen
	noErr(t, tk.dir.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), st))
	tk, err = Load(f.e, tk.ID)
	noErr(t, err)
	// Interrupted opening: the first reader is prepared; the second is not.
	readers := tk.Readers(1)
	noErr(t, tk.admit(f.e, readers, "round", nil))
	noErr(t, tk.dir.AppendRounds(taskdir.Round{N: 1, Sha: tk.BaseSha, Outcome: taskdir.RoundOpen}))
	noErr(t, tk.record(readers...))
	noErr(t, tk.spawn(ctx, f.e, nil, readers[0], false, false))
	noErr(t, tk.save())
	check(2)
	tk, err = Load(f.e, tk.ID)
	noErr(t, err)
	f.e.Config.Budgets.Workspace.MaxTokens = 1
	noErr(t, tk.ResumeRoundReaders(ctx, f.e, 1))
	sys := f.e.Sys
	f.e.Sys = OS()
	for _, name := range readers {
		wait, err := StartHeadless(ctx, f.e, tk, name)
		noErr(t, err)
		noErr(t, wait())
		check(2)
	}
	// A cap enabled after launch must not turn a no-op into a new reservation.
	tk.Admitted = nil
	noErr(t, tk.save())
	probe := f.e.Sys.probe
	ids := map[int]proc.Ident{}
	for _, name := range readers {
		id, err := tk.ident(name)
		noErr(t, err)
		ids[id.PID] = id
	}
	f.e.Sys.probe = func(pid int) (proc.Ident, error) { return ids[pid], nil }
	live, err := Start(ctx, f.e, StartOpts{ID: tk.ID})
	noErr(t, err)
	if len(live.Admitted) > 0 {
		t.Fatalf("alive reader: %v", live.Admitted)
	}
	f.e.Sys.probe = probe
	_, err = Start(ctx, f.e, StartOpts{ID: tk.ID})
	want(t, err, "workspace budget")
	// A collected reader with no verdict needs a new generation on resume.
	f.e.Config.Budgets.Workspace.MaxTokens = 100
	sys.probe = probe
	f.e.Sys = sys
	for _, name := range readers {
		st, err := tk.seat(name)
		noErr(t, err)
		st.Collected = st.Gen
		st.Usage = &taskdir.Usage{Runs: 1}
		noErr(t, tk.dir.WriteYAML(tk.SeatDir(name).SeatYAML(), st))
	}
	tk, err = Start(ctx, f.e, StartOpts{ID: tk.ID})
	noErr(t, err)
	for _, name := range readers {
		st, err := tk.seat(name)
		noErr(t, err)
		if st.Gen != 2 || tk.Admitted[name] != 2 {
			t.Fatalf("reader recovery %s gen=%d reservations=%v", name, st.Gen, tk.Admitted)
		}
	}
}

func TestQueueBudgetWait(t *testing.T) {
	f := headlessFixture(t)
	ctx := context.Background()
	run := NewUUID()
	k := queuedStart{ID: "next", UUID: NewUUID(), Project: "p", Host: "fake", Brief: "run", Layout: "head", Workflow: run + "/next"}
	prev, err := Start(ctx, f.e, StartOpts{ID: "prev", Project: "p", Brief: "do it", Layout: "head"})
	noErr(t, err)
	f.e.RunHead = func(Env, string) (RunHead, error) { return RunHead{Branch: "main", Sha: prev.BaseSha}, nil }
	noErr(t, store.WriteYAML(f.e.Home.Queue(), []queuedStart{k}))
	prev.Workflow = run + "/build"
	noErr(t, prev.save())
	f.e.Config.Budgets.Workflow.MaxTokens = 5
	if _, err := StartHeadless(ctx, f.e, prev, "soldier-1"); !errors.Is(err, ErrBudget) || !strings.Contains(err.Error(), "restart") {
		t.Fatalf("unadmitted: %v", err)
	}
	st, err := prev.seat("soldier-1")
	noErr(t, err)
	st.Collected = st.Gen
	st.Usage = &taskdir.Usage{Runs: 1, InputTokens: 5}
	noErr(t, prev.dir.WriteYAML(prev.SeatDir("soldier-1").SeatYAML(), st))
	noErr(t, DispatchQueue(ctx, f.e))
	q, err := Queue(f.e)
	noErr(t, err)
	if len(q) != 1 || q[0].State != QueueBlocked || !strings.Contains(strings.Join(q[0].Blocked, " "), "workflow "+run) {
		t.Fatalf("budget wait: %+v", q)
	}
	// Writing the same settings again is no reason to try: an attempt would move the retry time.
	retryAt := func() time.Time {
		t.Helper()
		q, err := readQueue(f.e.Home)
		noErr(t, err)
		return q[0].BudgetWait.RetryAt
	}
	refused := retryAt()
	noErr(t, store.WriteYAML(f.e.Home.Config(), f.e.Config))
	noErr(t, DispatchQueue(ctx, f.e))
	if IsTask(f.e.Home, k.ID) || !retryAt().Equal(refused) {
		t.Fatal("queue retried before deadline")
	}
	f.e.Config.Budgets.Workflow.MaxTokens = 6
	noErr(t, DispatchQueue(ctx, f.e))
	tk, err := LoadAs(f.e, k.ID, k.UUID)
	noErr(t, err)
	f.e.Config.Budgets.Workspace.MaxTokens = 100
	_, err = Stop(ctx, f.e, k.ID, StopOpts{Discard: true})
	noErr(t, err)
	scopes, err := ProjectBudgets(f.e, "p")
	noErr(t, err)
	if len(scopes) != 1 || scopes[0].State != BudgetUnder {
		t.Fatalf("never launched: %+v", scopes)
	}
	if tk.Workflow != k.Workflow || tk.Admitted["soldier-1"] != 1 {
		t.Fatalf("binding: %+v", tk)
	}
	// A quarantine writes the pins of the config a wait is judged against; -race sees a shared read.
	f.fakePlugin("gate", "hooks: [done]", map[string]string{"done": "{}"})
	wait := BudgetTimer(f.e)(ErrBudget)
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.e.Plugins.Run(ctx, []string{"gate"}, plugin.Call{Hook: hook.Done, Event: hook.Done.Event(k.UUID, "race"), Project: "p"})
	}()
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		if !wait.Waiting(f.e) {
			t.Fatal("a quarantine ended the wait")
		}
	}
	if f.e.Plugins.Quarantine("gate") == "" {
		t.Fatal("no quarantine ran")
	}
}

func TestInterruptedAdmission(t *testing.T) {
	for _, op := range []string{"round", "spawn"} {
		t.Run(op, func(t *testing.T) {
			f := headlessFixture(t)
			ctx := context.Background()
			tk, err := Start(ctx, f.e, StartOpts{ID: "t1", Project: "p", Layout: "head", Brief: "do it"})
			noErr(t, err)
			worker := tk.Layout.Roles["soldier"]
			worker.HandIn = false
			tk.Layout.Roles["worker"] = worker
			tk.Layout.Limits.MaxSeats = 8
			tk.Layout.Limits.MaxTokens = 10
			ly, err := yaml.Marshal(tk.Layout)
			noErr(t, err)
			noErr(t, os.WriteFile(tk.dir.LayoutYAML(), ly, 0600))
			f.e.Config.Budgets.Workspace.MaxTokens = 10
			name := "worker-2"
			if op == "round" {
				name = tk.Readers(1)[0]
			}
			run := func() error {
				if op == "spawn" {
					_, err := Spawn(ctx, f.e, tk.ID, "worker", "", taskdir.Lead, "")
					return err
				}
				a, err := Load(f.e, tk.ID)
				noErr(t, err)
				_, _, err = a.OpenRound(ctx, f.e, a.BaseSha)
				return err
			}
			fail := tk.dir.Spawning(name)
			noErr(t, os.MkdirAll(fail, 0700))
			if err := run(); err == nil {
				t.Fatal("launch ignored marker error")
			}
			_, err = Start(ctx, f.e, StartOpts{ID: "other", Project: "p", Layout: "head", Brief: "try"})
			if !errors.Is(err, ErrBudget) || !strings.Contains(err.Error(), "pending") {
				t.Fatalf("competing start: %v", err)
			}
			noErr(t, os.Remove(fail))
			noErr(t, run())
			st, err := tk.seat(name)
			noErr(t, err)
			if st.Gen != 1 {
				t.Fatalf("gen=%d", st.Gen)
			}
			if op == "spawn" {
				writeTurn(t, f, tk, name, true)
				_, err := Stop(ctx, f.e, tk.ID, StopOpts{Seat: name, Discard: true})
				noErr(t, err)
				st, err = tk.seat(name)
				noErr(t, err)
				if !st.Retired || st.Collected != st.Gen || st.Usage == nil || st.Usage.Runs != 1 {
					t.Fatalf("retired seat: %+v", st)
				}
			}
		})
	}
}

func writeTurn(t *testing.T, f *fixture, tk *Task, name string, whole bool) {
	t.Helper()
	sd := tk.SeatDir(name)
	id, err := f.e.Sys.probe(os.Getpid())
	noErr(t, err)
	noErr(t, tk.dir.WriteYAML(sd.Ident(), id))
	out := `{"type":"result","result":"ok","usage":{"input_tokens":7,"output_tokens":3},"total_cost_usd":0.5}`
	if !whole {
		out = out[:15]
	}
	noErr(t, os.WriteFile(sd.HeadlessOut(), []byte(out+"\n"), 0600))
}

func TestStopAdmission(t *testing.T) {
	for _, kind := range []string{"whole", "cut", "uncertain"} {
		t.Run(kind, func(t *testing.T) {
			f := headlessFixture(t)
			ctx := context.Background()
			cap := &f.e.Config.Budgets.Workspace
			cap.MaxTokens = 11
			start := func(id string) (*Task, error) {
				return Start(ctx, f.e, StartOpts{ID: id, Project: "p", Brief: "work", Layout: "head"})
			}
			tk, err := start("first")
			noErr(t, err)
			name := "soldier-1"
			sd := tk.SeatDir(name)
			if kind == "uncertain" {
				st, err := tk.seat(name)
				noErr(t, err)
				st.Launch = &taskdir.Launch{State: taskdir.LaunchUncertain, Gen: st.Gen}
				noErr(t, tk.dir.WriteYAML(sd.SeatYAML(), st))
			} else {
				writeTurn(t, f, tk, name, kind == "whole")
			}
			want(t, Restart(ctx, f.e, tk.ID, name, false, "", ""), "pending")
			stop := func() error { _, err := Stop(ctx, f.e, tk.ID, StopOpts{Discard: true}); return err }
			if kind == "whole" {
				path := filepath.Join(filepath.Dir(f.primary), "bin", "lsof")
				f.setenv("PATH", filepath.Dir(path)+":"+f.e.getenv("PATH"))
				noErr(t, os.WriteFile(path, []byte("#!/bin/sh\nexit 1\n"), 0700))
				want(t, stop(), "lsof")
				noErr(t, os.Remove(path))
			}
			caps := tk.scopes(f.e, nil)
			snap, err := stoppedSpend(f.e, caps)
			noErr(t, err)
			noErr(t, stop())
			noErr(t, liveSpend(f.e, caps, snap, nil))
			caps[0].finish()
			records, err := Records(f.e, tk.ID)
			noErr(t, err)
			rec := filepath.Base(records[0].Dir)
			if kind == "whole" {
				if c := caps[0]; c.State != BudgetUnder || c.Spent.Runs != 1 || c.Spent.InputTokens != 7 {
					t.Fatalf("concurrent stop: %+v", c)
				}
				cap.MaxTokens = 0
				pane := f.mustStart("pane")
				cap.MaxTokens = 10
				_, err = Stop(ctx, f.e, pane.ID, StopOpts{Discard: true})
				noErr(t, err)
				panes, err := Records(f.e, pane.ID)
				noErr(t, err)
				unmetered := filepath.Base(panes[0].Dir)
				if !strings.Contains(strings.Join(f.warns, " "), unmetered) {
					t.Fatalf("no warning for %s: %v", unmetered, f.warns)
				}
				_, err = start("next")
				want(t, err, "max_tokens 10")
				want(t, err, "raise the cap")
				want(t, err, unmetered)
				cap.MaxTokens = 11
				_, err = start("next")
				want(t, err, unmetered)
				cap.Since = panes[0].At.Add(time.Second)
			} else {
				_, err = start("next")
				want(t, err, rec)
				for _, text := range []string{err.Error(), strings.Join(f.warns, " ")} {
					for _, token := range []string{rec, "workspace", "since", "earlier stopped"} {
						if !strings.Contains(text, token) {
							t.Errorf("%q missing %s", text, token)
						}
					}
				}
				if kind == "uncertain" && caps[0].Spent.Uncollected != 1 {
					t.Fatal("counted uncertain launch")
				}
				cap.Since = records[0].At.Add(time.Second)
			}
			_, err = start("next")
			noErr(t, err)
		})
	}
}
