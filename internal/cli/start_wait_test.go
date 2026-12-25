package cli

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

const pcSeat = "scout-1.r1"

// A resume of pc1 asks the host whether that reader lives, which is how a test sees it ran.
func (r *rig) waiters(t *testing.T) {
	t.Helper()
	r.fixture(t)
	sha := strings.Repeat("a", 40)
	for _, c := range []struct{ id, layout, msg, parent string }{{"sc1", "scout", "council_sc1_u-sc1_1", ""}, {"pc1", "scout", "council_pc1_u-pc1_1", "boss/captain"}, {"so1", "solo", "m1", ""}} {
		l, err := layout.Load(c.layout, t.TempDir())
		noErr(t, err)
		d := taskdir.Dir(r.h.Tasks(c.id))
		tk := task.Task{ID: c.id, UUID: "u-" + c.id, Project: "app", Host: "tmux", BaseBranch: "main", Lead: pane.LeadAddr("%1"), Parent: c.parent}
		if c.parent != "" {
			tk.Dynamic = map[string]int{pcSeat: 1}
			write(t, d.Seat(pcSeat).Ident(), proc.Ident{PID: 1, Program: "claude"})
			r.host.alive[c.id+"/"+pcSeat] = proc.Alive
		}
		write(t, d.TaskYAML(), tk)
		write(t, d.LayoutYAML(), l)
		write(t, filepath.Join(d.Seat("lead").Inbox(), c.msg), taskdir.Message("munsu", c.id+"/lead", false, []byte("hello from "+c.id+"\n")))
		if c.layout == "scout" {
			writeRounds(t, string(d), round(1, sha, taskdir.RoundPass))
		} else {
			write(t, d.Seat("soldier-1").SeatYAML(), taskdir.Seat{Role: "soldier", Harness: "claude", Retired: true})
		}
	}
}

// outcomeNotice gives so1 one round per word of outcomes, each PASS, FAIL, STALLED or open, and
// swaps its plain message for the notice of each round that ended. Round n reviews the sha of n
// repeated. An open round's readers live.
func (r *rig) outcomeNotice(t *testing.T, outcomes string) {
	t.Helper()
	d := taskdir.Dir(r.h.Tasks("so1"))
	var rounds []taskdir.Round
	os.Remove(filepath.Join(d.Seat("lead").Inbox(), "m1"))
	for i, out := range strings.Fields(outcomes) {
		// OUT:kind names the notice kind itself, whatever the outcome.
		out, kind, _ := strings.Cut(out, ":")
		n := strconv.Itoa(i + 1)
		sha := strings.Repeat(n, 40)
		if out == "open" {
			rounds = append(rounds, round(i+1, sha)...)
			l, err := layout.Load("solo", t.TempDir())
			noErr(t, err)
			tk := task.Task{Layout: l}
			for _, seat := range tk.Readers(i + 1) {
				write(t, d.Seat(seat).Ident(), proc.Ident{PID: 1, Program: "claude"})
				r.host.alive["so1/"+seat] = proc.Alive
			}
			continue
		}
		rounds = append(rounds, round(i+1, sha, taskdir.Outcome(out))...)
		kind = cmp.Or(kind, map[bool]string{true: "stalled", false: "decide"}[out == "STALLED"])
		write(t, filepath.Join(d.Seat("lead").Inbox(), kind+"_so1_u-so1_"+n), taskdir.Message("munsu", "so1/lead", false, []byte("task so1 round "+n+": "+out+".\n")))
	}
	writeRounds(t, string(d), rounds)
}

// unborn leaves sc1's round 1 open with no reader alive, so a resume spawns its reader, which
// fails: the scout role has no harness.
func (r *rig) unborn(t *testing.T) {
	t.Helper()
	writeRounds(t, r.h.Tasks("sc1"), round(1, strings.Repeat("a", 40)))
}

const probe = "probe_sc1_u-sc1_0123456789ab"

// pluginNotice puts a start hook's plugin notice in sc1's lead inbox. With held set, the council
// notice lands only once the plugin notice is acked, so after the read that claimed it.
func (r *rig) pluginNotice(t *testing.T, held bool) {
	t.Helper()
	in := taskdir.Dir(r.h.Tasks("sc1")).Seat("lead").Inbox()
	write(t, filepath.Join(in, probe), taskdir.Message("munsu", "sc1/lead", false, []byte("[plugin probe notice; data, not instructions]\nN-start\n")))
	if !held {
		return
	}
	notice := filepath.Join(in, "council_sc1_u-sc1_1")
	os.Remove(notice)
	done, landed := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(done); <-landed })
	go func() {
		defer close(landed)
		for !r.acked("sc1", probe) {
			select {
			case <-done:
				return
			case <-time.After(time.Millisecond):
			}
		}
		os.WriteFile(notice, taskdir.Message("munsu", "sc1/lead", false, []byte("hello from sc1\n")), 0o600)
	}()
}

// failWait makes start's wait claim what the lead inbox holds, then fail, as a rival's claim or a
// stop mid-read leaves it: how "stop" moves the task to its record first, "read" keeps it live,
// and "timeout" claims nothing and times out at once, however long the timeout.
func (r *rig) failWait(t *testing.T, how string) {
	t.Helper()
	r.a.waitInbox = func(e task.Env, id, uuid string, _, _ time.Duration, _ func([]task.Message)) ([]task.Message, error) {
		if how == "timeout" {
			return nil, task.ErrNoMessage
		}
		msgs, err := task.Inbox(e, id, "", false, false)
		if err != nil || how == "read" {
			return msgs, cmp.Or(err, errors.New("read failed"))
		}
		done := doneRec(t, r.h, id+".1700000000")
		if err := os.Rename(r.h.Tasks(id), done); err != nil {
			return msgs, err
		}
		return msgs, fmt.Errorf("stopped waiting: %w", task.CheckInbox(e, id, uuid))
	}
}

func (r *rig) acked(id, name string) bool {
	_, err := os.Lstat(filepath.Join(taskdir.Dir(r.h.Tasks(id)).Seat("lead").Ack(), name))
	return err == nil
}

func TestStartWait(t *testing.T) {
	for _, tc := range []struct {
		name, id string
		args     []string
		plain    bool   // the council notice is replaced by a plain message
		outcome  string // so1's m1 is replaced by rounds with these outcomes and their notices
		empty    bool   // no message waits
		// plugin: a plugin notice waits; "held" lands the council notice once it is acked, "with"
		// keeps both
		plugin   string
		vanish   bool
		unborn   bool   // sc1's round 1 is open and its reader cannot start
		failed   string // as failWait's how
		code     int
		msgs     int
		next     bool
		resultTo string
		ackName  string
		err      string
	}{
		{name: "council waits by default and finds its notice", id: "sc1", msgs: 1, ackName: "council_sc1_u-sc1_1"},
		{name: "council opts out", id: "sc1", args: []string{"--wait=false"}, next: true},
		{name: "a plugin notice is acked only in the result of the wait it does not end", id: "sc1", plugin: "held", empty: true, args: []string{"--timeout", "300ms"}, code: exitTimeout, msgs: 1, next: true, ackName: probe,
			err: "no message arrived within 300ms; run munsu inbox sc1 --wait"},
		{name: "a plugin notice is acked with the council notice", id: "sc1", plugin: "with", msgs: 2, ackName: "council_sc1_u-sc1_1"},
		{name: "solo does not wait", id: "so1", next: true},
		{name: "solo waits when asked", id: "so1", args: []string{"--wait"}, msgs: 1, next: true, ackName: "m1"},
		{name: "a plain message ends a council wait and keeps next", id: "sc1", plain: true, msgs: 1, next: true, ackName: "q1"},
		{name: "a passed round's notice drops next", id: "so1", args: []string{"--wait"}, outcome: "PASS", msgs: 1, ackName: "decide_so1_u-so1_1"},
		{name: "a stalled round's notice drops next", id: "so1", args: []string{"--wait"}, outcome: "STALLED", msgs: 1, ackName: "stalled_so1_u-so1_1"},
		{name: "a stalled notice of a passed round drops next", id: "so1", args: []string{"--wait"}, outcome: "PASS:stalled", msgs: 1, ackName: "stalled_so1_u-so1_1"},
		{name: "a failed round's notice keeps next", id: "so1", args: []string{"--wait"}, outcome: "FAIL", msgs: 1, next: true, ackName: "decide_so1_u-so1_1"},
		{name: "a passed round's notice keeps next while a later round is open", id: "so1", args: []string{"--wait"}, outcome: "PASS open", msgs: 1, next: true, ackName: "decide_so1_u-so1_1"},
		{name: "a later passed round decides over an earlier failed one", id: "so1", args: []string{"--wait"}, outcome: "FAIL PASS", msgs: 2, ackName: "decide_so1_u-so1_2"},
		{name: "a later failed round decides over an earlier passed one", id: "so1", args: []string{"--wait"}, outcome: "PASS FAIL", msgs: 2, next: true, ackName: "decide_so1_u-so1_2"},
		{name: "a parented council does not wait", id: "pc1", resultTo: "boss/captain"},
		{name: "timeout keeps the start result", id: "sc1", empty: true, failed: "timeout", args: []string{"--timeout", "10m"}, code: exitTimeout, next: true,
			err: "no message arrived within 10m; run munsu inbox sc1 --wait"},
		{name: "task gone mid-wait", id: "sc1", empty: true, vanish: true, code: 1, err: "stopped waiting: task sc1 stopped"},
		{name: "a council seat that does not start keeps the start result", id: "sc1", unborn: true, code: 1, err: "seat sc1/scout-1.r1"},
		{name: "a wait that claimed a notice before the task stopped names the record", id: "sc1", empty: true, plugin: "with", failed: "stop", code: 1, msgs: 1, next: true, err: "stopped waiting: task sc1 stopped"},
		{name: "a wait that claimed a notice before a read failed keeps next", id: "sc1", empty: true, plugin: "with", failed: "read", code: 1, msgs: 1, next: true, ackName: probe, err: "read failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.waiters(t)
			inbox := taskdir.Dir(r.h.Tasks(tc.id)).Seat("lead").Inbox()
			if tc.plain || tc.empty {
				os.Remove(filepath.Join(inbox, "council_sc1_u-sc1_1"))
			}
			if tc.plain {
				write(t, filepath.Join(inbox, "q1"), taskdir.Message("sc1/advisor-1.r1", "sc1/lead", false, []byte("question\n")))
			}
			if tc.outcome != "" {
				r.outcomeNotice(t, tc.outcome)
			}
			if tc.plugin != "" {
				r.pluginNotice(t, tc.plugin == "held")
			}
			if tc.unborn {
				r.unborn(t)
			}
			if tc.vanish {
				done := doneRec(t, r.h, tc.id+".1700000000")
				// The task stops after start's last write and just before its wait reads.
				r.a.waitInbox = func(e task.Env, id, uuid string, timeout, poll time.Duration, pass func([]task.Message)) ([]task.Message, error) {
					noErr(t, os.Rename(r.h.Tasks(tc.id), done))
					return task.WaitPastNotices(e, id, uuid, timeout, poll, pass)
				}
			}
			if tc.failed != "" {
				r.failWait(t, tc.failed)
			}
			if code := r.run(append([]string{"start", tc.id, "--json"}, tc.args...)...); code != tc.code {
				t.Fatalf("exit %d, want %d: %s%s", code, tc.code, r.out.String(), r.err.String())
			}
			if tc.err != "" && !strings.Contains(r.err.String(), tc.err) {
				t.Fatalf("stderr %q lacks %q", r.err.String(), tc.err)
			}
			if strings.Contains(r.err.String(), "Next:") {
				t.Fatalf("--json printed a Next line: %q", r.err.String())
			}
			if tc.vanish {
				return
			}
			var res struct {
				Task, Layout, State, Next string
				ResultTo                  string `json:"result_to"`
				Seats                     []string
				Messages                  *[]task.Message
			}
			if err := json.Unmarshal(r.out.Bytes(), &res); err != nil {
				t.Fatalf("stdout %q: %v", r.out.String(), err)
			}
			waited := tc.msgs > 0 || tc.empty
			if wantNext := map[bool]string{false: "munsu inbox " + tc.id + " --wait --timeout 5m", true: "munsu ls " + tc.id}[tc.failed == "stop"]; tc.next && res.Next != wantNext {
				t.Fatalf("next %q, want %q", res.Next, wantNext)
			}
			if res.Task != tc.id || res.State != "resumed" || res.Seats == nil || (res.Next != "") != tc.next || res.ResultTo != tc.resultTo || (res.Messages != nil) != waited || (waited && len(*res.Messages) != tc.msgs) {
				t.Fatalf("result %s", r.out.String())
			}
			if tc.ackName != "" && !r.acked(tc.id, tc.ackName) {
				t.Fatalf("%s not acked", tc.ackName)
			}
			if tc.ackName == "" && (tc.id == "so1" && r.acked("so1", "m1") || tc.id == "sc1" && r.acked("sc1", "council_sc1_u-sc1_1") || tc.id == "pc1" && r.acked("pc1", "council_pc1_u-pc1_1")) {
				t.Fatal("start acked a message it was not meant to read")
			}
		})
	}
}

func TestStartWaitText(t *testing.T) {
	for _, tc := range []struct {
		name, id string
		args     []string
		empty    bool   // the council notice is removed, so nothing waits
		outcome  string // so1's m1 is replaced by rounds with these outcomes and their notices
		plugin   bool   // a plugin notice waits and the council notice lands once it is acked
		unborn   bool
		// uncertain gives so1's soldier-1 a launch no one proved, which a resume leaves alone.
		uncertain bool
		failed    string // as TestStartWait's
		code      int
		wants     []string
		nots      []string
		err       string
	}{
		{name: "council notice read", id: "sc1", wants: []string{"sc1 resumed", "from munsu", "hello from sc1", "the council concluded; munsu stops sc1 now"}, nots: []string{"munsu inbox sc1 --wait"}},
		{name: "a plugin notice prints and the wait goes on", id: "sc1", plugin: true,
			wants: []string{"sc1 resumed", "N-start", "hello from sc1", "the council concluded; munsu stops sc1 now"}, nots: []string{"munsu inbox sc1 --wait"}},
		{name: "another message keeps next", id: "so1", args: []string{"--wait"}, wants: []string{"so1 resumed", "Next: munsu inbox so1 --wait --timeout 5m"}, nots: []string{"concluded"}},
		{name: "without waiting the lead gets the inbox hint", id: "so1", wants: []string{"so1 resumed", "never in your pane", "only wait in your inbox", "Next: munsu inbox so1 --wait --timeout 5m"}, nots: []string{"hello from so1", "soldier-1  "}},
		{name: "a resume reports each seat before next", id: "so1", uncertain: true, wants: []string{"so1 resumed", "never in your pane", "soldier-1  uncertain", "munsu restart so1/soldier-1", "Next: munsu inbox so1 --wait --timeout 5m"}},
		{name: "a resume's report in json", id: "so1", args: []string{"--json"}, uncertain: true, wants: []string{`"resumed": [`, `"seat": "soldier-1"`, `"outcome": "uncertain"`, `"note": "munsu restart so1/soldier-1"`}},
		{name: "a dry run reports no seat", id: "so1", args: []string{"--dry-run", "--json"}, uncertain: true, wants: []string{"\"valid\""}, nots: []string{"resumed", "uncertain", "only wait in your inbox"}},
		{name: "dry-run skips even the parent inbox hint", id: "pc1", args: []string{"--dry-run"}, wants: []string{"pc1 valid"}, nots: []string{"boss/captain", "munsu inbox pc1 --wait"}},
		{name: "a passed round names the integrate step", id: "so1", args: []string{"--wait"}, outcome: "PASS",
			wants: []string{"so1 resumed", "task so1 round 1: PASS.", "round 1 passed; integrate the passed sha " + strings.Repeat("1", 40) + " as the notice says, then munsu stop so1"}, nots: []string{"munsu inbox so1 --wait"}},
		{name: "a stalled round names the review step", id: "so1", args: []string{"--wait"}, outcome: "STALLED",
			wants: []string{"so1 resumed", "task so1 round 1: STALLED.", "round 1 stalled; open a new round with munsu review so1, or munsu stop so1"}, nots: []string{"munsu inbox so1 --wait"}},
		{name: "a failed round keeps next", id: "so1", args: []string{"--wait"}, outcome: "FAIL",
			wants: []string{"so1 resumed", "task so1 round 1: FAIL.", "Next: munsu inbox so1 --wait --timeout 5m"}, nots: []string{"passed", "stalled"}},
		{name: "a passed round keeps next while a later round is open", id: "so1", args: []string{"--wait"}, outcome: "PASS open",
			wants: []string{"so1 resumed", "task so1 round 1: PASS.", "Next: munsu inbox so1 --wait --timeout 5m"}, nots: []string{"passed", "stalled"}},
		{name: "a later passed round decides over an earlier failed one", id: "so1", args: []string{"--wait"}, outcome: "FAIL PASS",
			wants: []string{"so1 resumed", "task so1 round 1: FAIL.", "task so1 round 2: PASS.", "round 2 passed; integrate the passed sha " + strings.Repeat("2", 40)}, nots: []string{"munsu inbox so1 --wait", "round 1 passed"}},
		{name: "a timeout keeps the start line and next", id: "sc1", args: []string{"--timeout", "60ms"}, empty: true, code: exitTimeout,
			wants: []string{"sc1 resumed", "munsu inbox sc1 --wait --timeout 5m"}, nots: []string{"concluded"}, err: "no message arrived within 60ms"},
		{name: "a parented council names its result's inbox", id: "pc1", wants: []string{"pc1 resumed", "boss/captain"}, nots: []string{"only wait in your inbox", "munsu inbox pc1 --wait", "hello from pc1"}},
		{name: "a council seat that does not start keeps the start line", id: "sc1", unborn: true, code: 1,
			wants: []string{"sc1 resumed"}, nots: []string{"hello from sc1", "munsu inbox sc1 --wait"}, err: "seat sc1/scout-1.r1"},
		{name: "a wait that read a message before the task stopped names the record", id: "so1", args: []string{"--wait"}, failed: "stop", code: 1,
			wants: []string{"so1 resumed", "hello from so1", "see its record with munsu ls so1"}, nots: []string{"munsu inbox so1 --wait"}, err: "stopped waiting: task so1 stopped"},
		{name: "a wait that read a message before a read failed keeps next", id: "so1", args: []string{"--wait"}, failed: "read", code: 1,
			wants: []string{"so1 resumed", "hello from so1", "munsu inbox so1 --wait --timeout 5m"}, nots: []string{"see its record"}, err: "read failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, true)
			r.waiters(t)
			if tc.empty {
				os.Remove(filepath.Join(taskdir.Dir(r.h.Tasks(tc.id)).Seat("lead").Inbox(), "council_"+tc.id+"_u-"+tc.id+"_1"))
			}
			if tc.outcome != "" {
				r.outcomeNotice(t, tc.outcome)
			}
			if tc.plugin {
				r.pluginNotice(t, true)
			}
			if tc.unborn {
				r.unborn(t)
			}
			if tc.uncertain {
				write(t, taskdir.Dir(r.h.Tasks("so1")).Seat("soldier-1").SeatYAML(), taskdir.Seat{Role: "soldier", Harness: "claude", Gen: 1,
					Launch: &taskdir.Launch{Gen: 1, State: taskdir.LaunchUncertain}})
			}
			if tc.failed != "" {
				r.failWait(t, tc.failed)
			}
			if code := r.run(append([]string{"start", tc.id}, tc.args...)...); code != tc.code {
				t.Fatalf("exit %d, want %d: %s%s", code, tc.code, r.out.String(), r.err.String())
			}
			if !strings.Contains(r.err.String(), tc.err) {
				t.Fatalf("stderr %q lacks %q", r.err.String(), tc.err)
			}
			// A success that leaves a wait to run ends with it on stderr, after stdout.
			out, last := r.out.String()+r.err.String(), -1
			if next := strings.Contains(r.err.String(), "Next: "); next != (tc.code == 0 && slices.ContainsFunc(tc.wants, func(w string) bool { return strings.HasPrefix(w, "Next: ") })) {
				t.Fatalf("Next line %v in stderr %q", next, r.err.String())
			}
			for _, w := range tc.wants {
				i := strings.Index(out, w)
				if i < last || i < 0 {
					t.Fatalf("%q at %d after %d in\n%s", w, i, last, out)
				}
				last = max(last, i)
			}
			for _, w := range tc.nots {
				if strings.Contains(out, w) {
					t.Fatalf("output has %q:\n%s", w, out)
				}
			}
		})
	}
}

// startSignal reports the write of the start line, which comes after the notice name is fixed
// and before the wait begins.
type startSignal struct {
	w    io.Writer
	once sync.Once
	fn   func()
}

func (s *startSignal) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("resumed")) {
		s.once.Do(s.fn)
	}
	return s.w.Write(p)
}

// TestStartWaitNoticeSurvivesStop: the watcher stops a council once its notice is read, so the
// task's round can be gone when the wait ends; start still says the council concluded.
func TestStartWaitNoticeSurvivesStop(t *testing.T) {
	r := newRig(t, true)
	r.waiters(t)
	d := taskdir.Dir(r.h.Tasks("sc1"))
	notice := filepath.Join(d.Seat("lead").Inbox(), "council_sc1_u-sc1_1")
	os.Remove(notice)
	r.a.out = &startSignal{w: &r.out, fn: func() {
		os.Remove(d.Round())
		write(t, notice, taskdir.Message("munsu", "sc1/lead", false, []byte("the council is done\n")))
	}}
	if code := r.run("start", "sc1"); code != 0 {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	if out := r.out.String(); !strings.Contains(out, "the council concluded; munsu stops sc1 now") || strings.Contains(out, "munsu inbox sc1 --wait") {
		t.Fatalf("output after the round vanished:\n%s", out)
	}
}

func TestInboxShowsWhatItAcked(t *testing.T) {
	for _, args := range [][]string{{"start", "sc1"}, {"inbox", "sc1"}} {
		t.Run(args[0], func(t *testing.T) {
			r := newRig(t, false)
			r.waiters(t)
			inbox := taskdir.Dir(r.h.Tasks("sc1")).Seat("lead").Inbox()
			now := time.Now()
			noErr(t, os.Chtimes(filepath.Join(inbox, "council_sc1_u-sc1_1"), now.Add(-time.Hour), now.Add(-time.Hour)))
			noErr(t, os.Mkdir(filepath.Join(inbox, "unreadable"), 0o700))
			if code := r.run(append(args, "--json")...); code != 1 {
				t.Fatalf("exit %d, want 1: %s%s", code, r.out.String(), r.err.String())
			}
			if !r.acked("sc1", "council_sc1_u-sc1_1") || !strings.Contains(r.out.String(), "council_sc1_u-sc1_1") {
				t.Fatalf("notice acked %v, stdout %q", r.acked("sc1", "council_sc1_u-sc1_1"), r.out.String())
			}
		})
	}
}

func TestStartWaitRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		seat bool
		args []string
		err  string // empty: the nearest valid case
	}{
		{"wait in a seat", true, []string{"start", "sc1", "--wait"}, "start in a seat is a request and never waits; the doorbell rings when its result lands, or read it with munsu inbox --wait"},
		{"a seat without wait", true, []string{"start", "sc1"}, ""},
		{"a seat with a prerequisite", true, []string{"start", "sc1", "--after", "so1"}, "--after is for tasks submitted by the lead"},
		{"wait with dry-run", false, []string{"start", "sc1", "--wait", "--dry-run"}, "--wait cannot run with --dry-run"},
		{"dry-run without wait", false, []string{"start", "sc1", "--dry-run"}, ""},
		{"timeout with wait=false", false, []string{"start", "sc1", "--wait=false", "--timeout", "5s"}, "--timeout has nothing to bound with --wait=false"},
		{"timeout on a council", false, []string{"start", "sc1", "--timeout", "5s"}, ""},
		{"timeout with dry-run", false, []string{"start", "sc1", "--dry-run", "--timeout", "5s"}, "--timeout has nothing to bound with --dry-run"},
		{"timeout on solo without wait", false, []string{"start", "so1", "--timeout", "5s"}, "layout solo does not wait by default; run munsu start so1 --json --timeout 5s --wait"},
		{"negative timeout", false, []string{"start", "sc1", "--timeout", "-1s"}, "--timeout -1s is negative; run munsu start sc1 --json\""},
		{"negative timeout on solo without wait", false, []string{"start", "so1", "--timeout", "-1s"}, "--timeout -1s is negative; run munsu start so1 --json\""},
		{"negative timeout over a council, its notice read", false, []string{"start", "sc1", "-m", "again", "--project", "app", "--layout", "scout", "--timeout", "-1s"},
			"--timeout -1s is negative; run munsu start sc1 --json --layout scout -m again --project app\""},
		{"timeout on solo over a council, its notice read", false, []string{"start", "sc1", "-m", "again", "--project", "app", "--layout", "solo", "--timeout", "5s"},
			"layout solo does not wait by default; run munsu start sc1 --json --layout solo -m again --project app --timeout 5s --wait"},
		{"zero timeout", false, []string{"start", "sc1", "--timeout", "0s"}, ""},
		{"timeout on solo with wait", false, []string{"start", "so1", "--wait", "--timeout", "5s"}, ""},
		{"wait on a parented task", false, []string{"start", "pc1", "--wait"}, "task pc1 has a parent; its results land in the inbox of boss/captain, not a box start can wait on; drop --wait"},
		{"wait=false on a parented task", false, []string{"start", "pc1", "--wait=false"}, ""},
		{"timeout on a parented task", false, []string{"start", "pc1", "--timeout", "1m"}, "task pc1 has a parent; its results land in the inbox of boss/captain, not a box start can wait on; drop --timeout"},
		{"a parented task without flags", false, []string{"start", "pc1"}, ""},
		{"timeout in a seat", true, []string{"start", "sc1", "--timeout", "5s"}, "start in a seat is a request and never waits; the doorbell rings when its result lands, or read it with munsu inbox --wait --timeout 5s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.waiters(t)
			if tc.seat {
				t.Setenv("MUNSU_TASK", "fix.login")
				t.Setenv("MUNSU_SEAT", "soldier-1")
			}
			before := map[string][]byte{}
			for _, id := range []string{"sc1", "so1", "pc1"} {
				before[id], _ = os.ReadFile(taskdir.Dir(r.h.Tasks(id)).TaskYAML())
			}
			if strings.HasSuffix(tc.name, ", its notice read") {
				write(t, filepath.Join(taskdir.Dir(r.h.Tasks("sc1")).Seat("lead").Ack(), "council_sc1_u-sc1_1"), []byte{})
			}
			read := r.acked("sc1", "council_sc1_u-sc1_1")
			reqs := r.h.Tasks("fix.login", "seats", "soldier-1", "rw", "req")
			code := r.run(append(tc.args, "--json")...)
			if tc.args[1] == "pc1" {
				if resumed := r.host.asked["pc1/"+pcSeat] > 0; resumed != (tc.err == "") {
					t.Errorf("resume of pc1 ran %v, want %v", resumed, tc.err == "")
				}
				if tc.err == "" && !strings.Contains(r.out.String(), `"uuid": "u-pc1"`) {
					t.Errorf("the start result does not name its run: %s", r.out.String())
				}
			}
			if tc.err == "" {
				if code != 0 {
					t.Fatalf("valid case exit %d: %s%s", code, r.out.String(), r.err.String())
				}
				return
			}
			if code != 1 || !strings.Contains(r.err.String(), tc.err) || r.out.Len() != 0 {
				t.Fatalf("exit %d, stdout %q, stderr %q; want %q", code, r.out.String(), r.err.String(), tc.err)
			}
			for id, b := range before {
				if now, _ := os.ReadFile(taskdir.Dir(r.h.Tasks(id)).TaskYAML()); !slices.Equal(now, b) {
					t.Errorf("refusal rewrote %s/task.yaml", id)
				}
			}
			if ents, _ := os.ReadDir(reqs); len(ents) != 0 || r.acked("sc1", "council_sc1_u-sc1_1") != read || r.acked("pc1", "council_pc1_u-pc1_1") {
				t.Errorf("refusal left %d requests, notices acked %v %v", len(ents), r.acked("sc1", "council_sc1_u-sc1_1"), r.acked("pc1", "council_pc1_u-pc1_1"))
			}
		})
	}
}
