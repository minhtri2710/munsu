package task

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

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
		"- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+hk+", headless: true, writer: true}\n"+
		"- {harness: fake, version: \"1.0\", provider: git-worktree, args: "+hk+", headless: true}\n"), 0o600))

	return f
}

func TestStartHeadlessWritesIdentAndClearsLaunch(t *testing.T) {
	f := headlessFixture(t)
	tk, err := Start(context.Background(), f.e, StartOpts{ID: "thl", Brief: "do it", Project: "p", Layout: "head"})
	noErr(t, err)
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
	f.e.Sys = OS()
	for _, name := range readers {
		wait, err := StartHeadless(ctx, f.e, tk, name)
		noErr(t, err)
		noErr(t, wait())
		check(2)
	}
	// A collected reader with no verdict needs a new generation on resume.
	f.e.Config.Budgets.Workspace.MaxTokens = 100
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
	k := queuedStart{ID: "next", UUID: NewUUID(), Project: "p", Host: "fake", Brief: "run", Layout: "head", BudgetRun: run}
	prev, err := Start(ctx, f.e, StartOpts{ID: "prev", Project: "p", Brief: "do it", Layout: "head"})
	noErr(t, err)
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
	f.e.Config.Budgets.Workflow.MaxTokens = 6
	noErr(t, DispatchQueue(ctx, f.e))
	if IsTask(f.e.Home, k.ID) {
		t.Fatal("queue retried before deadline")
	}
	noErr(t, store.WriteYAML(f.e.Home.Config(), f.e.Config))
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
	if tk.Workflow != "" || tk.BudgetRun != run || tk.Admitted["soldier-1"] != 1 {
		t.Fatalf("binding: %+v", tk)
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
		})
	}
}
