package harness

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
)

// TestFakeRPCAgent is the agent of TestLive, not a test: it speaks FormatPiRPC as pi 1.12 was
// seen to, and what a message says is what it does with it.
func TestFakeRPCAgent(t *testing.T) {
	if os.Getenv("FAKE_RPC_AGENT") == "" {
		t.Skip("runs only as the agent of TestLive")
	}
	say := func(format string, args ...any) { fmt.Printf(format+"\n", args...) }
	str := func(s string) string {
		b, _ := json.Marshal(s)
		return strings.ReplaceAll(string(b), `\u2028`, "\u2028")
	}
	delta := func(s string) {
		say(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":%s}}`, str(s))
	}
	message := func(role, s, more string) {
		say(`{"type":"message_end","message":{"role":%q,"content":[{"type":"text","text":%s}]%s}}`, role, str(s), more)
	}
	var steer, queued []string
	busy := false
	queue := func() {
		s, _ := json.Marshal(append([]string{}, steer...))
		q, _ := json.Marshal(append([]string{}, queued...))
		say(`{"type":"queue_update","steering":%s,"followUp":%s}`, s, q)
	}
	settle := func(aborted bool) {
		say(`{"type":"agent_end","messages":[],"willRetry":false}`)
		say(`{"type":"agent_settled","aborted":%v}`, aborted)
		busy = false
	}
	var begin func(string)
	next := func() {
		var m string
		switch {
		case len(steer) > 0:
			m, steer = steer[0], steer[1:]
		case len(queued) > 0:
			m, queued = queued[0], queued[1:]
		default:
			settle(false)
			return
		}
		queue()
		begin(m)
	}
	begin = func(m string) {
		if !busy {
			say(`{"type":"agent_start"}`)
		}
		busy = true
		message("user", m, "")
		switch verb, arg, _ := strings.Cut(m, " "); verb {
		case "work":
			// It works until it is steered or stopped.
			delta("working")
			say(`{"type":"tool_execution_start","toolCallId":"c1","toolName":"bash","args":{"command":"make"}}`)
			return
		case "ask":
			say(`{"type":"extension_ui_request","id":"d1","method":%q,"title":"Sure?","options":["Allow","Block"],"message":"really"}`, arg)
			return
		case "notify":
			say(`{"type":"extension_ui_request","id":"n","method":"notify","message":"heed","notifyType":%q}`, arg)
		case "crash":
			delta("half")
			fmt.Fprintln(os.Stderr, "boom")
			os.Exit(3)
		case "long":
			say(`{"type":"message_end","message":{"role":"assistant","content":"%s"}}`, strings.Repeat("x", liveLine))
			say(`{"type":"never_heard_of","x":1}`)
			say("a banner")
			message("assistant", "after", "")
		case "fail":
			message("assistant", "", `,"stopReason":"error","errorMessage":"429 rate limit"`)
		case "child":
			c := exec.Command("sleep", "300")
			c.Stdout, c.Stderr = os.Stdout, os.Stderr
			c.Start()
			message("assistant", strconv.Itoa(c.Process.Pid), "")
		case "env":
			var munsu []string
			for _, kv := range os.Environ() {
				if strings.HasPrefix(kv, "MUNSU_") {
					munsu = append(munsu, kv)
				}
			}
			wd, _ := os.Getwd()
			message("assistant", fmt.Sprintf("%q %s %s", munsu, filepath.Base(wd), strings.Join(os.Args, " ")), "")
		default:
			delta("you ")
			delta("said\u2028" + m)
			message("assistant", "you said\u2028"+m, "")
		}
		next()
	}
	if os.Getenv("FAKE_RPC_AGENT") == "deaf" {
		signal.Ignore(syscall.SIGTERM)
		defer time.Sleep(time.Minute)
	}
	say(`{"type":"extension_ui_request","id":"s","method":"setStatus","statusKey":"other","statusText":"x"}`)
	say(`{"type":"extension_ui_request","id":"s","method":"setStatus","statusKey":%q,"statusText":"refused"}`, piTrust)
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 4<<20)
	for in.Scan() {
		var c struct {
			ID, Type, Message, StreamingBehavior string
			Value                                *string
			Confirmed, Cancelled                 *bool
		}
		if err := json.Unmarshal(in.Bytes(), &c); err != nil {
			os.Exit(4)
		}
		ok := func(data string) {
			say(`{"id":%q,"type":"response","command":%q,"success":true,"data":%s}`, c.ID, c.Type, data)
		}
		switch c.Type {
		case "prompt":
			switch {
			case c.Message == "refuse":
				say(`{"id":%q,"type":"response","command":"prompt","success":false,"error":"No API key found, use /login"}`, c.ID)
			case !busy:
				ok(`{"disposition":"started"}`)
				begin(c.Message)
			case c.StreamingBehavior == "steer":
				steer = append(steer, c.Message)
				queue()
				ok(`{"disposition":"queued"}`)
				message("assistant", "steered", "")
				next()
			default:
				queued = append(queued, c.Message)
				queue()
				ok(`{"disposition":"queued"}`)
			}
		case "clear_queue":
			b, _ := json.Marshal(map[string]any{"steering": steer, "followUp": queued})
			steer, queued = nil, nil
			ok(string(b))
		case "abort":
			if busy {
				settle(true)
			}
			ok("null")
		case "extension_ui_response":
			message("assistant", string(in.Bytes()), "")
			next()
		}
	}
}

// liveRig is a fake agent and the events it gave.
type liveRig struct {
	*testing.T
	l   *LiveSession
	got chan LiveEvent
}

func fakeLive(t *testing.T) *Adapter {
	a := load(t, "pi")
	a.Command = []string{os.Args[0]}
	a.Live.Args = append([]string{"-test.run=^TestFakeRPCAgent$", "--"}, a.Live.Args...)
	return a
}

func startLive(t *testing.T, mode string, edit func(*LiveRun)) *liveRig {
	r := &liveRig{T: t, got: make(chan LiveEvent, 1000)}
	run := LiveRun{Session: "0a1b2c3d-0000", Cwd: t.TempDir(), CfgDir: filepath.Join(t.TempDir(), "cfg"), RunDir: filepath.Join(t.TempDir(), "run"), Model: "p/m",
		OnIdent: func(proc.Ident) error { return nil }, Keep: func(LiveMark) error { return nil },
		Env: append(os.Environ(), "FAKE_RPC_AGENT="+mode, "MUNSU_TASK=t", "MUNSU_SEAT=s", "MUNSU_BUSY=/b"),
		On:  func(e LiveEvent) { r.got <- e }, HangupWait: 5 * time.Second}
	if edit != nil {
		edit(&run)
	}
	var err error
	r.l, err = fakeLive(t).StartLive(run)
	noErr(t, err)
	t.Cleanup(r.l.Close)
	return r
}

func (r *liveRig) send(text string, steer bool) {
	r.Helper()
	noErr(r, r.l.Send(r.Context(), text, steer))
}

// until reads events to the first of kind and returns them as "kind text" lines, and that one.
func (r *liveRig) until(kind string) (string, LiveEvent) {
	r.Helper()
	var log []string
	for {
		select {
		case e := <-r.got:
			log = append(log, strings.TrimSpace(strings.Join([]string{e.Kind, e.ID, e.Name, e.Text, strings.Join(slices.Concat(e.Steer, e.Queued), ",")}, " ")))
			if e.Kind == kind {
				return strings.Join(log, "\n"), e
			}
		case <-time.After(20 * time.Second):
			r.Fatalf("no %s after:\n%s", kind, strings.Join(log, "\n"))
		}
	}
}

func TestLive(t *testing.T) {
	t.Run("a message streams its reply", func(t *testing.T) {
		r := startLive(t, "1", nil)
		r.send("hi", false)
		log, end := r.until(LiveTurnEnd)
		if !inOrder(log, "untrusted…turn_start…user   hi…text   you…text   said\u2028hi…reply   you said\u2028hi…turn_end") || strings.Count(log, "untrusted") != 1 || end.Err != nil || end.Stopped || end.Cut {
			t.Fatalf("%+v after\n%s", end, log)
		}
		if id := r.l.Ident(); id.PID <= 0 || id.Program != os.Args[0] {
			t.Fatalf("ident %+v", id)
		}
	})
	t.Run("it runs as the Human's own agent on its conversation", func(t *testing.T) {
		var cfg string
		r := startLive(t, "1", func(run *LiveRun) {
			cfg = run.CfgDir
			run.Cwd = filepath.Join(run.Cwd, "tree")
			noErr(t, os.Mkdir(run.Cwd, 0o700))
		})
		r.send("env", false)
		_, e := r.until(LiveReply)
		if !inOrder(e.Text, "[\"MUNSU_LIVE=…\"] tree…--mode rpc --session-id 0a1b2c3d-0000 -e "+cfg+"/pi-live.ts --model p/m") || strings.Contains(e.Text, "approve") || strings.Contains(e.Text, "exclude-tools") {
			t.Fatalf("env, dir and args: %s", e.Text)
		}
		if _, err := os.Stat(filepath.Join(cfg, "pi-live.ts")); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("steer goes in now, a follow-up at the end", func(t *testing.T) {
		r := startLive(t, "1", nil)
		r.send("work", false)
		r.send("later", false)
		r.send("sooner", true)
		log, _ := r.until(LiveTurnEnd)
		if !inOrder(log, "tool_start c1 bash…queue    later…queue    sooner,later…reply   steered…user   sooner…user   later…turn_end") || strings.Count(log, "turn_start") != 1 {
			t.Fatalf("events:\n%s", log)
		}
	})
	t.Run("stop gives back what was queued", func(t *testing.T) {
		r := startLive(t, "1", nil)
		r.send("work", false)
		r.send("later", false)
		queued, err := r.l.Stop(t.Context())
		if noErr(t, err); !slices.Equal(queued, []string{"later"}) {
			t.Fatalf("queued %q", queued)
		}
		if log, end := r.until(LiveTurnEnd); !end.Stopped || strings.Contains(log, "user   later") {
			t.Fatalf("%+v after\n%s", end, log)
		}
		// Nothing runs now, and the agent still answers.
		_, err = r.l.Stop(t.Context())
		noErr(t, err)
		r.send("hi", true)
		if log, _ := r.until(LiveTurnEnd); !inOrder(log, "turn_start…user   hi…turn_end") {
			t.Fatalf("after a stop:\n%s", log)
		}
	})
	t.Run("dialogs", func(t *testing.T) {
		for _, tc := range []struct {
			kind   string
			answer DialogAnswer
			sent   string
		}{
			{DialogSelect, DialogAnswer{Value: "Allow"}, `"value":"Allow"`},
			{DialogConfirm, DialogAnswer{Yes: true}, `"confirmed":true`},
			{DialogConfirm, DialogAnswer{}, `"confirmed":false`},
			{DialogInput, DialogAnswer{Value: "42"}, `"value":"42"`},
			{DialogEditor, DialogAnswer{Value: "a\nb"}, `"value":"a\nb"`},
			{DialogSelect, DialogAnswer{Cancel: true}, `"cancelled":true`},
		} {
			r := startLive(t, "1", nil)
			r.send("ask "+tc.kind, false)
			_, e := r.until(LiveDialog)
			if d := e.Dialog; d.Kind != tc.kind || d.Title != "Sure?" || (len(d.Options) == 2) != (tc.kind == DialogSelect) || (d.Text == "really") != (tc.kind == DialogConfirm) {
				t.Fatalf("dialog %+v", d)
			}
			if tc.kind == DialogSelect {
				if err := r.l.Answer("d1", DialogAnswer{Value: "Other"}); err == nil {
					t.Fatal("a value that is no option was sent")
				}
			}
			noErr(t, r.l.Answer("d1", tc.answer))
			if err := r.l.Answer("d1", tc.answer); !errors.Is(err, ErrNoDialog) || errors.Is(err, ErrAnswered) == tc.answer.Cancel {
				t.Fatalf("a second answer: %v", err)
			}
			if log, _ := r.until(LiveTurnEnd); !inOrder(log, "dialog_end d1") || !strings.Contains(log, tc.sent) {
				t.Fatalf("%s: %s not in\n%s", tc.kind, tc.sent, log)
			}
		}
	})
	t.Run("a dialog ends before the agent gets its answer", func(t *testing.T) {
		var r *liveRig
		r = startLive(t, "1", func(run *LiveRun) {
			on := run.On
			// The answer cannot go out once the dialog's end is told, unless it already has.
			run.On = func(e LiveEvent) {
				if e.Kind == LiveDialogEnd {
					r.l.in.Close()
				}
				on(e)
			}
		})
		r.send("ask select", false)
		r.until(LiveDialog)
		if err := r.l.Answer("d1", DialogAnswer{Value: "Allow"}); !errors.Is(err, ErrLiveEnded) {
			t.Fatalf("the answer was out before the dialog ended: %v", err)
		}
		if log, _ := r.until(LiveExit); !inOrder(log, "dialog_end d1…turn_end…exit") || strings.Contains(log, "value") {
			t.Fatalf("events:\n%s", log)
		}
	})
	t.Run("a dialog no one answers is cancelled", func(t *testing.T) {
		r := startLive(t, "1", func(run *LiveRun) { run.DialogWait = 50 * time.Millisecond })
		r.send("ask select", false)
		if log, _ := r.until(LiveTurnEnd); !strings.Contains(log, "dialog_end d1") || !strings.Contains(log, `"cancelled":true`) {
			t.Fatalf("events:\n%s", log)
		}
	})
	t.Run("stop cancels a dialog", func(t *testing.T) {
		r := startLive(t, "1", nil)
		r.send("ask select", false)
		r.until(LiveDialog)
		_, err := r.l.Stop(t.Context())
		noErr(t, err)
		if log, _ := r.until(LiveTurnEnd); !strings.Contains(log, "dialog_end d1") {
			t.Fatalf("events:\n%s", log)
		}
	})
	t.Run("a crash in a turn cuts it", func(t *testing.T) {
		r := startLive(t, "1", nil)
		r.send("crash", false)
		log, exit := r.until(LiveExit)
		if !inOrder(log, "text   half…turn_end…exit") || !errors.Is(exit.Err, ErrLiveEnded) || !strings.Contains(exit.Err.Error(), "exit status 3") || exit.Text != "boom" {
			t.Fatalf("%+v after\n%s", exit, log)
		}
		<-r.l.Done()
		if err := r.l.Send(t.Context(), "hi", false); !errors.Is(err, ErrLiveEnded) {
			t.Fatalf("a message to a gone agent: %v", err)
		}
	})
	t.Run("a turn or a message the agent fails", func(t *testing.T) {
		r := startLive(t, "1", nil)
		var f RunFailed
		if err := r.l.Send(t.Context(), "refuse", false); !errors.As(err, &f) || f.Class() != FailedLogin {
			t.Fatalf("a refused message: %v", err)
		}
		r.send("fail", false)
		if _, end := r.until(LiveTurnEnd); !errors.As(end.Err, &f) || f.Class() != FailedLimit {
			t.Fatalf("a failed turn: %+v", end)
		}
		r.send("hi", false)
		if _, end := r.until(LiveTurnEnd); end.Err != nil {
			t.Fatalf("the turn after it: %v", end.Err)
		}
	})
	t.Run("a notice of a warning or an error is failed", func(t *testing.T) {
		r := startLive(t, "1", nil)
		for _, tc := range []struct {
			kind   string
			failed bool
		}{{"info", false}, {"warning", true}, {"error", true}} {
			r.send("notify "+tc.kind, false)
			if _, e := r.until(LiveNotice); e.Failed != tc.failed {
				t.Fatalf("%s: %+v", tc.kind, e)
			}
			r.until(LiveTurnEnd)
		}
	})
	t.Run("a record too long is left out", func(t *testing.T) {
		r := startLive(t, "1", nil)
		r.send("long", false)
		if log, _ := r.until(LiveTurnEnd); !inOrder(log, "notice   munsu left out one record…reply   after…turn_end") || len(log) > 1000 {
			t.Fatalf("%d bytes of events: %.1000s", len(log), log)
		}
	})
	t.Run("close leaves no process", func(t *testing.T) {
		for _, mode := range []string{"1", "deaf"} {
			r := startLive(t, mode, func(run *LiveRun) {
				if mode == "deaf" {
					run.HangupWait = 200 * time.Millisecond
				}
			})
			r.send("child", false)
			_, e := r.until(LiveReply)
			child, err := strconv.Atoi(e.Text)
			noErr(t, err)
			r.send("work", false)
			r.l.Close()
			log, exit := r.until(LiveExit)
			if exit.Err != nil || !strings.Contains(log, "turn_end") {
				t.Fatalf("%s: %+v after\n%s", mode, exit, log)
			}
			for _, pid := range []int{r.l.Ident().PID, child} {
				for until := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
					if id, err := proc.Probe(pid); errors.Is(err, proc.ErrNoProcess) || id.Defunct {
						break
					} else if time.Now().After(until) {
						t.Fatalf("%s: process %d lives on: %+v, %v", mode, pid, id, err)
					}
				}
			}
		}
	})
	t.Run("a write that comes too late for a munsu that left", func(t *testing.T) {
		r := startLive(t, "yes", nil)
		id := r.l.Ident()
		r.l.Leave()
		if err := r.l.write(r.l.pi.state()); !errors.Is(err, ErrLiveEnded) {
			t.Errorf("the write: %v", err)
		}
		time.Sleep(300 * time.Millisecond)
		if on, err := runs(id); err != nil || !on {
			t.Fatalf("it ended the agent left to the next munsu: %v %v", on, err)
		}
	})
	t.Run("a message larger than the FIFO", func(t *testing.T) {
		r := startLive(t, "1", nil)
		r.send(strings.Repeat("word ", 90<<10), false)
		if _, e := r.until(LiveReply); len(e.Text) < 400<<10 {
			t.Fatalf("%d bytes came back", len(e.Text))
		}
	})
	t.Run("a wait the caller gives up", func(t *testing.T) {
		r := startLive(t, "1", nil)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := r.l.Send(ctx, "hi", false); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		r.send("hi", false)
	})
	t.Run("a start that fails", func(t *testing.T) {
		run := LiveRun{Session: "0a1b2c3d-0000", Cwd: t.TempDir(), CfgDir: t.TempDir(), RunDir: filepath.Join(t.TempDir(), "run"), Env: os.Environ(), On: func(LiveEvent) {}}
		gone := fakeLive(t)
		gone.Command = []string{"no-such-pi"}
		var ref *refusal.Refusal
		if _, err := gone.StartLive(run); !errors.As(err, &ref) || !errors.Is(err, proc.ErrNotFound) {
			t.Fatalf("a missing harness: %v", err)
		}
		if _, err := load(t, "codex").StartLive(run); !errors.As(err, &ref) {
			t.Fatalf("a harness with no live block: %v", err)
		}
		var pid int
		want := errors.New("no record")
		run.OnIdent = func(id proc.Ident) error { pid = id.PID; return want }
		if _, err := fakeLive(t).StartLive(run); !errors.Is(err, want) {
			t.Fatalf("a record that fails: %v", err)
		}
		if _, err := proc.Probe(pid); !errors.Is(err, proc.ErrNoProcess) {
			t.Fatalf("process %d was left: %v", pid, err)
		}
	})
}

// TestLiveGuard runs the extension each pi of a chat loads, in node with a pi that holds its handlers.
func TestLiveGuard(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node")
	}
	src, err := os.ReadFile("builtin/assets/pi-live.ts")
	noErr(t, err)
	for _, tc := range []struct {
		name, after string
		guard       LiveGuard
		served      bool
		ends        string
	}{
		{"idle with no serve", "", LiveGuard{Idle: 100, All: 1 << 40, Tick: 50, Bytes: 1 << 40}, false, "nothing to do"},
		{"idle with a serve", "", LiveGuard{Idle: 100, All: 100, Tick: 50, Bytes: 1 << 40}, true, ""},
		{"in a turn with no serve", "on.agent_start();", LiveGuard{Idle: 100, All: 1 << 40, Tick: 50, Bytes: 1 << 40}, false, ""},
		{"after that turn", "on.agent_start(); on.agent_settled();", LiveGuard{Idle: 100, All: 1 << 40, Tick: 50, Bytes: 1 << 40}, false, "nothing to do"},
		{"in a turn no serve comes back to", "on.agent_start();", LiveGuard{Idle: 100, All: 300, Tick: 50, Bytes: 1 << 40}, false, "came back"},
		{"too much output", "on.agent_start(); process.stdout.write('x'.repeat(1 << 20));", LiveGuard{Idle: 1 << 40, All: 1 << 40, Tick: 50, Bytes: 256 << 10}, true, "more disk"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tmp := t.TempDir()
			dir, ext, js := filepath.Join(tmp, "run"), filepath.Join(tmp, "live.mjs"), filepath.Join(tmp, "main.mjs")
			noErr(t, makeRunDir(dir))
			noErr(t, os.WriteFile(ext, src, 0o600))
			noErr(t, os.WriteFile(js, []byte(`import guard from "./live.mjs";
const on = {};
guard({ on: (name, f) => { on[name] = f; } });
on.session_start({}, { isProjectTrusted: () => true });
`+tc.after+`
setTimeout(() => process.exit(7), 1500);`), 0o600))
			in, out, errs, err := stdio(dir)
			noErr(t, err)
			if tc.served {
				here, err := openRun(dir, liveHere, os.O_RDONLY)
				noErr(t, err)
				defer here.Close()
			}
			c := exec.Command(node, js)
			c.Env = append(os.Environ(), tc.guard.env(dir))
			c.Stdin, c.Stdout, c.Stderr = in, out, errs
			err = c.Run()
			said, _ := os.ReadFile(filepath.Join(dir, liveErr))
			if ended := c.ProcessState.ExitCode() != 7; ended != (tc.ends != "") || !strings.Contains(string(said), tc.ends) {
				t.Fatalf("%v, and it said: %s", err, said)
			}
		})
	}
}
