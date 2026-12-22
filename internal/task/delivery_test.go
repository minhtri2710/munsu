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

	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestDispatchDelivery: a pass polls only a record whose poll is due, skips a complete or
// SHA-less one before loading it, and reports a record or live task it cannot read.
func TestDispatchDelivery(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	dir := f.fakePlugin("deliverer", "hooks: [delivery]", map[string]string{"delivery": `{"ok":true,"status":"CI pending"}`})
	now := time.Now()
	record := func(name, taskYAML string, state *delivery) {
		t.Helper()
		d := f.stoppedDir(name, "")
		noErr(t, os.WriteFile(filepath.Join(d, "task.yaml"), []byte(taskYAML), 0o600))
		noErr(t, os.WriteFile(filepath.Join(d, "layout.yaml"), []byte(duo), 0o600))
		if state != nil {
			noErr(t, errors.Join(os.Mkdir(filepath.Join(d, "delivery"), 0o700), store.WriteYAML(filepath.Join(d, "delivery", "deliverer.yaml"), state)))
		}
	}
	valid := func(id string) string {
		return "id: " + id + "\nuuid: u-" + id + "\nproject: p\nplugins: [deliverer]\n"
	}
	sha := strings.Repeat("a", 40)
	record("done.100", "{", &delivery{SHA: sha, Complete: true})
	record("nosha.100", "{", nil)
	record("recent.100", "{", &delivery{SHA: sha, Checked: now})
	record("broken.100", "{", &delivery{SHA: sha})
	record("due.100", valid("due"), &delivery{SHA: sha})
	// A later round failed the pinned sha, so its due poll stops and says why.
	record("failed.100", valid("failed"), &delivery{SHA: sha})
	noErr(t, os.WriteFile(taskdir.Dir(f.e.Home.Done("failed.100")).Round(), []byte("1 "+sha+" open\n1 "+sha+" PASS\n2 "+sha+" open\n2 "+sha+" FAIL\n"), 0o600))
	// A review of the pinned sha again whose FAIL is in stops the poll before the round ends; one
	// whose only verdict is a PASS still polls.
	for name, v := range map[string]string{"failing": "FAIL q1\n", "rerun": "PASS q1\n"} {
		record(name+".100", valid(name), &delivery{SHA: sha})
		d := taskdir.Dir(f.e.Home.Done(name + ".100"))
		noErr(t, errors.Join(os.WriteFile(d.Round(), []byte("1 "+sha+" open\n1 "+sha+" PASS\n2 "+sha+" open\n"), 0o600),
			os.MkdirAll(string(d.Seat("reviewer-1.r2")), 0o700), os.WriteFile(d.Seat("reviewer-1.r2").Verdict(), []byte(v), 0o600)))
	}
	live := f.mustStart("t1")
	gone := &Task{place: placeOf(f.e.Home, "gone"), ID: "gone", Project: "p", Layout: live.Layout}
	err := DispatchDelivery(context.Background(), f.e, []*Task{live, gone}, now)
	want(t, err, "task broken: …does not parse")
	for _, skipped := range []string{"done", "nosha", "recent", "gone", "t1"} {
		if strings.Contains(err.Error(), "task "+skipped+":") {
			t.Fatalf("err %v names %s", err, skipped)
		}
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "delivery.all"))
	var failed, failing delivery
	noErr(t, store.ReadYAML(filepath.Join(f.e.Home.Done("failed.100"), "delivery", "deliverer.yaml"), 4<<10, &failed))
	noErr(t, store.ReadYAML(filepath.Join(f.e.Home.Done("failing.100"), "delivery", "deliverer.yaml"), 4<<10, &failing))
	if n := strings.Count(string(calls), `"event"`); n != 2 || !strings.Contains(string(calls), "u-due") || !strings.Contains(string(calls), "u-rerun") ||
		!strings.Contains(failed.Status, "later round failed") || !strings.Contains(failing.Status, "later round failed") {
		t.Fatalf("polls %s, failed %+v, failing %+v", calls, failed, failing)
	}
	noErr(t, os.WriteFile(live.dir.TaskYAML(), []byte("{"), 0o600))
	want(t, DispatchDelivery(context.Background(), f.e, []*Task{live}, now), "task t1: …does not parse")
}

// TestDeliveryInFlightCrash: a delivery attempt whose owner died transitions to Uncertain and
// never blindly re-invokes the plugin on subsequent polls.
func TestDeliveryInFlightCrash(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	dir := f.fakePlugin("deliverer", "hooks: [delivery]", map[string]string{"delivery": `{"ok":true,"status":"merged","complete":true}`})
	f.e.Sys.probe = func(pid int) (proc.Ident, error) {
		if pid == 99999 {
			return proc.Ident{}, proc.ErrNoProcess
		}
		return proc.Ident{PID: pid, Start: time.Unix(1700000000, 0).UTC(), Program: "munsu"}, nil
	}
	sha := strings.Repeat("b", 40)
	d := f.stoppedDir("crashed.100", "")
	noErr(t, os.WriteFile(filepath.Join(d, "task.yaml"), []byte("id: crashed\nuuid: u-crashed\nproject: p\nplugins: [deliverer]\n"), 0o600))
	noErr(t, os.WriteFile(filepath.Join(d, "layout.yaml"), []byte(duo), 0o600))
	noErr(t, os.Mkdir(filepath.Join(d, "delivery"), 0o700))
	dead := &proc.Ident{PID: 99999, Start: time.Unix(1700000000, 0).UTC(), Program: "munsu"}
	noErr(t, store.WriteYAML(filepath.Join(d, "delivery", "deliverer.yaml"), &delivery{SHA: sha, AttemptID: "a1", InFlight: dead}))

	now := time.Now()
	noErr(t, DispatchDelivery(context.Background(), f.e, nil, now))
	var st delivery
	noErr(t, store.ReadYAML(filepath.Join(d, "delivery", "deliverer.yaml"), 4<<10, &st))
	if !st.Uncertain || st.InFlight != nil || !strings.Contains(st.Status, "uncertain") {
		t.Fatalf("after crash reconcile: %+v", st)
	}
	// A later poll past deliveryInterval still refuses to replay the uncertain delivery.
	noErr(t, DispatchDelivery(context.Background(), f.e, nil, now.Add(time.Hour)))
	if calls, _ := os.ReadFile(filepath.Join(dir, "delivery.all")); len(calls) != 0 {
		t.Fatalf("plugin was replayed after uncertain delivery: %s", calls)
	}
	// A delivery interrupted by a canceled context transitions to Uncertain with InFlight cleared
	// instead of staying wedged in InFlight.
	d2 := f.stoppedDir("canceled.100", "")
	noErr(t, os.WriteFile(filepath.Join(d2, "task.yaml"), []byte("id: canceled\nuuid: u-canceled\nproject: p\nplugins: [deliverer]\n"), 0o600))
	noErr(t, os.WriteFile(filepath.Join(d2, "layout.yaml"), []byte(duo), 0o600))
	noErr(t, os.Mkdir(filepath.Join(d2, "delivery"), 0o700))
	noErr(t, store.WriteYAML(filepath.Join(d2, "delivery", "deliverer.yaml"), &delivery{SHA: sha}))
	rec, err := LoadRecord(f.e, "canceled.100")
	noErr(t, err)
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	noErr(t, rec.deliverWith(cctx, f.e, "deliverer", now, false))
	var st2 delivery
	noErr(t, store.ReadYAML(filepath.Join(d2, "delivery", "deliverer.yaml"), 4<<10, &st2))
	if !st2.Uncertain || st2.InFlight != nil || !strings.Contains(st2.Status, "uncertain") {
		t.Fatalf("after canceled ctx: %+v", st2)
	}
	// A delivery plugin that crashes or times out (result.Failed != nil) transitions to Uncertain
	// so subsequent polls do not blindly replay the side effect.
	crashDir := f.fakePlugin("crasher", "hooks: [delivery]", nil)
	noErr(t, os.WriteFile(filepath.Join(crashDir, "run"), []byte("#!/bin/sh\nprintf x >> \"$0.calls\"\nexit 1\n"), 0o700))
	noErr(t, f.e.Plugins.Enable("crasher", "", nil))
	d3 := f.stoppedDir("failedhook.100", "")
	noErr(t, os.WriteFile(filepath.Join(d3, "task.yaml"), []byte("id: failedhook\nuuid: u-failedhook\nproject: p\nplugins: [crasher]\n"), 0o600))
	noErr(t, os.WriteFile(filepath.Join(d3, "layout.yaml"), []byte(duo), 0o600))
	noErr(t, os.Mkdir(filepath.Join(d3, "delivery"), 0o700))
	noErr(t, store.WriteYAML(filepath.Join(d3, "delivery", "crasher.yaml"), &delivery{SHA: sha}))
	if err := DispatchDelivery(context.Background(), f.e, nil, now); err == nil {
		t.Fatal("expected error from crashing delivery plugin")
	}
	var st3 delivery
	noErr(t, store.ReadYAML(filepath.Join(d3, "delivery", "crasher.yaml"), 4<<10, &st3))
	if !st3.Uncertain || st3.InFlight != nil || !strings.Contains(st3.Status, "uncertain") {
		t.Fatalf("after plugin failure: %+v", st3)
	}
	noErr(t, DispatchDelivery(context.Background(), f.e, nil, now.Add(time.Hour)))
	if calls, _ := os.ReadFile(filepath.Join(crashDir, "run.calls")); string(calls) != "x" {
		t.Fatalf("crashing plugin was replayed: calls=%q, want %q", calls, "x")
	}
}

// TestDispatchDeliveryDoneConcurrent: two concurrent DispatchDelivery calls on a stopped record
// under tasks/.done/ serialize on the per-record flock and invoke the delivery plugin once.
func TestDispatchDeliveryDoneConcurrent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	dir := f.fakePlugin("deliverer", "hooks: [delivery]", nil)
	script := "#!/bin/sh\n" +
		"printf x >> \"$0.calls\"\n" +
		"sleep 0.15\n" +
		"printf '%s\\n' '{\"ok\":true,\"status\":\"merged\",\"complete\":true}'\n"
	noErr(t, os.WriteFile(filepath.Join(dir, "run"), []byte(script), 0o700))
	noErr(t, f.e.Plugins.Enable("deliverer", "", nil))

	sha := strings.Repeat("c", 40)
	d := f.stoppedDir("race.100", "")
	noErr(t, os.WriteFile(filepath.Join(d, "task.yaml"), []byte("id: race\nuuid: u-race\nproject: p\nplugins: [deliverer]\n"), 0o600))
	noErr(t, os.WriteFile(filepath.Join(d, "layout.yaml"), []byte(duo), 0o600))
	noErr(t, os.Mkdir(filepath.Join(d, "delivery"), 0o700))
	noErr(t, store.WriteYAML(filepath.Join(d, "delivery", "deliverer.yaml"), &delivery{SHA: sha}))

	now := time.Now()
	start := make(chan struct{})
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[i] = DispatchDelivery(context.Background(), f.e, nil, now)
		}()
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
	}
	if calls, _ := os.ReadFile(filepath.Join(dir, "run.calls")); string(calls) != "x" {
		t.Fatalf("concurrent delivery calls=%q, want %q", calls, "x")
	}
	var st delivery
	noErr(t, store.ReadYAML(filepath.Join(d, "delivery", "deliverer.yaml"), 4<<10, &st))
	if !st.Complete || st.InFlight != nil || st.Uncertain {
		t.Fatalf("final delivery state: %+v", st)
	}
}

// TestDeliveryRetryAndRepin verifies SHA re-pinning when a newer round passes after an earlier
// pinned SHA was failed, required-check gating on delivery, and lead-only RetryDelivery.
func TestDeliveryRetryAndRepin(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.fakePlugin("deliverer", "hooks: [delivery]", map[string]string{"delivery": `{"ok":true,"status":"pushed","complete":true}`})
	f.e.Sys.probe = func(pid int) (proc.Ident, error) {
		if pid == 99999 {
			return proc.Ident{}, proc.ErrNoProcess
		}
		return proc.Ident{PID: pid, Start: time.Unix(1700000000, 0).UTC(), Program: "munsu"}, nil
	}

	sha1, sha2 := strings.Repeat("a", 40), strings.Repeat("b", 40)
	d := f.stoppedDir("repin.100", "")
	noErr(t, os.WriteFile(filepath.Join(d, "task.yaml"), []byte("id: repin\nuuid: u-repin\nproject: p\nplugins: [deliverer]\n"), 0o600))
	noErr(t, os.WriteFile(filepath.Join(d, "layout.yaml"), []byte(duo), 0o600))
	noErr(t, os.WriteFile(filepath.Join(d, "round"), []byte("1 "+sha1+" open\n1 "+sha1+" PASS\n2 "+sha1+" open\n2 "+sha1+" FAIL\n3 "+sha2+" open\n3 "+sha2+" PASS\n"), 0o600))
	noErr(t, os.Mkdir(filepath.Join(d, "delivery"), 0o700))
	noErr(t, store.WriteYAML(filepath.Join(d, "delivery", "deliverer.yaml"), &delivery{SHA: sha1}))

	now := time.Now()
	noErr(t, DispatchDelivery(context.Background(), f.e, nil, now))
	var st delivery
	noErr(t, store.ReadYAML(filepath.Join(d, "delivery", "deliverer.yaml"), 4<<10, &st))
	if st.SHA != sha2 || !st.Complete || st.Status != "pushed" {
		t.Fatalf("after re-pin: %+v, want SHA=%s Complete=true", st, sha2)
	}

	// A workflow task is delivered only as its formula's gates allow: none here to judge it, then
	// one that refuses, then one that lets it on.
	noErr(t, os.WriteFile(filepath.Join(d, "task.yaml"), []byte("id: repin\nuuid: u-repin\nproject: p\nplugins: [deliverer]\nworkflow: run/build\n"), 0o600))
	for _, tc := range []struct {
		gate func(Env, *Task, string) error
		want string
	}{
		{nil, "cannot read"},
		{func(Env, *Task, string) error { return errors.New("gate go is running") }, "gate go is running"},
		{func(_ Env, t *Task, sha string) error {
			if t.UUID != "u-repin" || sha != sha2 {
				return errors.New("wrong binding")
			}
			return nil
		}, ""},
	} {
		ge := f.e
		ge.WorkflowGate = tc.gate
		noErr(t, store.WriteYAML(filepath.Join(d, "delivery", "deliverer.yaml"), &delivery{SHA: sha2}))
		_, rerr := RetryDelivery(context.Background(), ge, "repin", "deliverer")
		noErr(t, store.WriteYAML(filepath.Join(d, "delivery", "deliverer.yaml"), &delivery{SHA: sha2}))
		noErr(t, DispatchDelivery(context.Background(), ge, nil, now.Add(time.Hour)))
		st = delivery{}
		noErr(t, store.ReadYAML(filepath.Join(d, "delivery", "deliverer.yaml"), 4<<10, &st))
		if tc.want == "" && (rerr != nil || !st.Complete) || tc.want != "" && (rerr == nil || !strings.Contains(rerr.Error(), tc.want) || st.Complete || !strings.Contains(st.Status, tc.want)) {
			t.Fatalf("workflow gate %q: retry %v, poll %+v", tc.want, rerr, st)
		}
	}
	noErr(t, os.WriteFile(filepath.Join(d, "task.yaml"), []byte("id: repin\nuuid: u-repin\nproject: p\nplugins: [deliverer]\n"), 0o600))

	// Seat cannot call RetryDelivery.
	seatEnv := f.e
	seatEnv.Task, seatEnv.Seat = "repin", "soldier-1"
	if _, err := RetryDelivery(context.Background(), seatEnv, "repin", "deliverer"); err == nil || !strings.Contains(err.Error(), "only the lead retries delivery") {
		t.Fatalf("seat RetryDelivery = %v, want refusal", err)
	}

	// Mark delivery uncertain and retry as lead -> succeeds and clears Uncertain.
	noErr(t, store.WriteYAML(filepath.Join(d, "delivery", "deliverer.yaml"), &delivery{SHA: sha2, Uncertain: true, Status: "uncertain"}))
	res, err := RetryDelivery(context.Background(), f.e, "repin", "deliverer")
	noErr(t, err)
	if res.SHA != sha2 || !res.Complete || res.Uncertain || res.Status != "pushed" {
		t.Fatalf("RetryDelivery = %+v", res)
	}

	// Live InFlight attempt blocks RetryDelivery.
	alive := &proc.Ident{PID: os.Getpid(), Start: time.Unix(1700000000, 0).UTC(), Program: "munsu"}
	noErr(t, store.WriteYAML(filepath.Join(d, "delivery", "deliverer.yaml"), &delivery{SHA: sha2, InFlight: alive}))
	if _, err := RetryDelivery(context.Background(), f.e, "repin", "deliverer"); err == nil || !strings.Contains(err.Error(), "already has a live attempt in flight") {
		t.Fatalf("RetryDelivery while in-flight = %v, want refusal", err)
	}

	// Unknown process state for InFlight fails closed in both DispatchDelivery and RetryDelivery.
	unkEnv := f.e
	unkSys := *f.e.Sys
	unkSys.probe = func(int) (proc.Ident, error) { return proc.Ident{}, errors.New("probe unavailable") }
	unkEnv.Sys = &unkSys
	noErr(t, DispatchDelivery(context.Background(), unkEnv, nil, now.Add(time.Hour)))
	noErr(t, store.ReadYAML(filepath.Join(d, "delivery", "deliverer.yaml"), 4<<10, &st))
	if st.InFlight == nil || st.Uncertain {
		t.Fatalf("DispatchDelivery with proc.Unknown mutated InFlight: %+v", st)
	}
	if _, err := RetryDelivery(context.Background(), unkEnv, "repin", "deliverer"); err == nil || !strings.Contains(err.Error(), "process state is unknown") {
		t.Fatalf("RetryDelivery with proc.Unknown = %v, want refusal", err)
	}
}

// TestDeliverySymlinkConfinement verifies that replacing tasks/<id>/delivery with a symlink to an
// outside directory containing forged delivery state is rejected by os.Root in DeliveryStatus,
// DispatchDelivery, and RetryDelivery.
func TestDeliverySymlinkConfinement(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.fakePlugin("deliverer", "hooks: [delivery]", map[string]string{"delivery": `{"ok":true,"status":"pushed","complete":true}`})
	tk := f.mustStart("t1")
	f.work(tk)
	sha, err := tk.Tip(context.Background(), f.e, "soldier-1")
	noErr(t, err)
	noErr(t, tk.dir.AppendRounds(
		taskdir.Round{N: 1, Sha: sha, Outcome: taskdir.RoundOpen},
		taskdir.Round{N: 1, Sha: sha, Outcome: taskdir.RoundPass},
	))

	outside := t.TempDir()
	noErr(t, store.WriteYAML(filepath.Join(outside, "deliverer.yaml"), &delivery{
		SHA:      sha,
		Status:   "FORGED",
		Complete: true,
	}))
	noErr(t, os.Symlink(outside, filepath.Join(string(tk.dir), "delivery")))

	if got := tk.DeliveryStatus(); len(got) != 0 {
		t.Fatalf("DeliveryStatus() = %v, want empty map", got)
	}
	if err := DispatchDelivery(context.Background(), f.e, []*Task{tk}, time.Now()); err == nil {
		t.Fatal("DispatchDelivery() = nil, want non-nil error for symlinked delivery dir")
	}
	if _, err := RetryDelivery(context.Background(), f.e, "t1", "deliverer"); err == nil {
		t.Fatal("RetryDelivery() = nil, want non-nil error for symlinked delivery dir")
	}
}
