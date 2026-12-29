package chat

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// order is what a test asks of its serve process, one JSON object a line.
type order struct{ Chat, Send, Answer string }

// serveProcess runs the chats of the home under h as a munsu serve of its own process does, until
// SIGTERM, and does what stdin asks of it.
func serveProcess(h string) {
	r := &rig{h: h, repo: filepath.Join(h, "repo"), home: store.Home{Root: filepath.Join(h, ".munsu")}, env: []string{"HOME=" + h, "PATH=" + fakeBin + ":/usr/bin:/bin"}}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	m := New(r.home, r.load, log.New(os.Stderr, "", 0))
	go func() {
		for in := bufio.NewScanner(os.Stdin); in.Scan(); {
			var o order
			err := json.Unmarshal(in.Bytes(), &o)
			for until := time.Now().Add(10 * time.Second); err == nil; time.Sleep(10 * time.Millisecond) {
				if _, _, err := m.State(o.Chat); err == nil || time.Now().After(until) {
					break
				}
			}
			switch {
			case o.Send != "":
				err = m.Send(ctx, o.Chat, o.Send, false)
			case o.Answer != "":
				st, _, _ := m.State(o.Chat)
				err = m.Answer(o.Chat, st.Dialogs[0].ID, Answer{Value: o.Answer})
			}
			fmt.Println(err)
		}
	}()
	m.Run(ctx)
}

// apart runs a serve process of r's home, once r's own ended; end ends it with a signal and waits.
func (r *rig) apart() (do func(order), end func(syscall.Signal)) {
	r.Helper()
	r.stop()
	c := exec.Command(os.Args[0])
	c.Env = append(os.Environ(), "CHAT_TEST_SERVE="+r.h, "CHAT_TEST_BIN="+fakeBin)
	c.Stderr = r.logs
	in, err := c.StdinPipe()
	noErr(r, err)
	out, err := c.StdoutPipe()
	noErr(r, err)
	noErr(r, c.Start())
	r.Cleanup(func() { c.Process.Kill(); c.Wait() })
	said := bufio.NewReader(out)
	do = func(o order) {
		r.Helper()
		o.Chat = r.id
		b, _ := json.Marshal(o)
		_, err := in.Write(append(b, '\n'))
		noErr(r, err)
		if l, err := said.ReadString('\n'); err != nil || l != "<nil>\n" {
			r.Fatalf("%+v: %q %v", o, l, err)
		}
	}
	return do, func(sig syscall.Signal) {
		noErr(r, c.Process.Signal(sig))
		io.Copy(io.Discard, said)
		c.Wait()
	}
}

// talk is the conversation as its session file holds it: role and text of each message.
func (r *rig) talk() string {
	r.Helper()
	fs, err := filepath.Glob(filepath.Join(r.h, ".pi/agent/sessions/*/*"+r.id+".jsonl"))
	noErr(r, err)
	if len(fs) == 0 {
		return "" // the agent has yet to begin it
	}
	b, err := os.ReadFile(fs[0])
	noErr(r, err)
	var out []string
	for l := range strings.Lines(string(b)) {
		var v struct {
			Message struct {
				Role    string
				Content []struct{ Type, Text string }
			}
		}
		noErr(r, json.Unmarshal([]byte(l), &v))
		for _, c := range v.Message.Content {
			out = append(out, v.Message.Role+" "+c.Type+" "+c.Text)
		}
	}
	return strings.Join(out, "\n")
}

// rekeep edits what the serve before kept, with a wake for all the mail there is now.
func (r *rig) rekeep(edit func(*kept)) {
	r.Helper()
	p := task.ChatKept(r.home, r.id)
	b, err := os.ReadFile(p)
	noErr(r, err)
	var k kept
	noErr(r, json.Unmarshal(b, &k))
	e, _ := r.load()
	mails, err := task.ChatMails(e)
	noErr(r, err)
	k.Wake = mails[r.id].Names()
	edit(&k)
	b, err = json.Marshal(k)
	noErr(r, err)
	noErr(r, os.WriteFile(p, b, 0o600))
}

func (r *rig) state() State {
	st, _, _ := r.m.State(r.id)
	return st
}

func (r *rig) dialog() {
	r.Helper()
	r.until("the dialog", func() bool { return len(r.state().Dialogs) == 1 })
}

// TestRestart: whatever an agent is in when its serve goes, by SIGTERM or SIGKILL, it goes on with it
// under the next serve, in the same process.
func TestRestart(t *testing.T) {
	t.Parallel()
	var full strings.Builder
	for i := range 20 {
		fmt.Fprintf(&full, "word%d ", i)
	}
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		for _, tc := range []struct {
			name string
			// before drives the serve that goes, and after the next one.
			before func(r *rig, do func(order))
			after  func(r *rig)
			talk   string
		}{
			{"a reply being written", func(r *rig, do func(order)) {
				do(order{Send: "slow 20"})
				time.Sleep(500 * time.Millisecond)
			}, func(r *rig) {
				if st := r.state(); !st.Busy || len(st.Text) < len("word0 word1 ") {
					r.Fatalf("taken back as %+v", st)
				}
				for st := r.state(); st.Busy; st = r.state() {
					if !strings.HasPrefix(full.String(), st.Text) {
						r.Fatalf("the reply reads %q", st.Text)
					}
					time.Sleep(5 * time.Millisecond)
				}
			}, "user text slow 20\nassistant text word0 to word19"},
			{"a tool call", func(r *rig, do func(order)) {
				do(order{Send: "run while [ ! -e go ]; do sleep .05; done; echo ran"})
				r.until("the call", func() bool { return strings.Contains(r.talk(), "toolCall") })
			}, func(r *rig) {
				if st := r.state(); len(st.Tools) != 1 || st.Tools[0].Name != "bash" {
					r.Fatalf("taken back as %+v", st)
				}
				noErr(r, os.WriteFile(filepath.Join(r.repo, "go"), nil, 0o600))
				r.turn(task.TurnDone)
				if st := r.state(); len(st.Tools) != 0 {
					r.Fatalf("a call never ended: %+v", st)
				}
			}, "user text run while [ ! -e go ]; do sleep .05; done; echo ran\nassistant toolCall \ntoolResult text ran\n\nassistant text done: ran\n"},
			{"an open question", func(r *rig, do func(order)) {
				do(order{Send: "ask select"})
				r.until("the question", func() bool {
					b, _ := os.ReadFile(filepath.Join(task.ChatRun(r.home, r.id), "out"))
					return strings.Contains(string(b), "Sure?")
				})
			}, func(r *rig) {
				r.dialog()
				id := r.state().Dialogs[0].ID
				noErr(r, r.m.Answer(r.id, id, Answer{Value: "Block"}))
				if err := r.m.Answer(r.id, id, Answer{Value: "Allow"}); err == nil {
					r.Fatal("a second answer was sent")
				}
			}, "user text ask select\nassistant text answered Block"},
			{"an answered question", func(r *rig, do func(order)) {
				do(order{Send: "ask select select"})
				r.until("both questions", func() bool {
					b, _ := os.ReadFile(filepath.Join(task.ChatRun(r.home, r.id), "out"))
					return strings.Contains(string(b), "Sure? 2")
				})
				time.Sleep(200 * time.Millisecond)
				do(order{Answer: "Allow"})
			}, func(r *rig) {
				r.dialog()
				if st := r.state(); st.Dialogs[0].Title != "Sure? 2" || len(st.Notes) != 0 {
					r.Fatalf("taken back as %+v", st)
				}
				noErr(r, r.m.Answer(r.id, r.state().Dialogs[0].ID, Answer{Value: "Block"}))
			}, "user text ask select select\nassistant text answered Allow\nassistant text answered Block"},
			{"a message that waits", func(r *rig, do func(order)) {
				do(order{Send: "hold"})
				do(order{Send: "later"})
			}, func(r *rig) {
				if st := r.state(); !slices.Equal(st.Queued, []string{"later"}) {
					r.Fatalf("taken back as %+v", st)
				}
				noErr(r, r.m.Send(r.Context(), r.id, "now", true))
			}, "user text hold\nassistant toolCall \ntoolResult text steered\nassistant text now\nassistant text you said now\nuser text later"},
			{"a wake for mail", func(r *rig, do func(order)) {
				r.mail(r.task("fix"), "one")
				r.until("the wake", func() bool { return r.wakes() == 1 })
			}, func(r *rig) {
				r.turn(task.TurnDone)
				r.still(1)
			}, ""},
			{"nothing, then a turn is stopped and the chat closed", func(r *rig, do func(order)) {
				do(order{Send: "hold"})
			}, func(r *rig) {
				id := r.pid()
				_, err := r.m.Stop(r.Context(), r.id)
				noErr(r, err)
				r.turn(task.TurnStopped)
				_, err = r.m.Close(r.id)
				noErr(r, err)
				r.gone(id)
				if _, err := os.Lstat(task.ChatRun(r.home, r.id)); !os.IsNotExist(err) {
					r.Fatalf("the agent's files: %v", err)
				}
			}, ""},
		} {
			t.Run(fmt.Sprintf("%s, %v", tc.name, sig), func(t *testing.T) {
				t.Parallel()
				r := newRig(t)
				do, end := r.apart()
				tc.before(r, do)
				r.until("the turn", func() bool { c, _ := task.LoadChat(r.home, r.id); return c.Turn.State != "" })
				id := r.pid()
				end(sig)
				r.serve()
				tc.after(r)
				if tc.talk != "" {
					r.turn(task.TurnDone)
					if now := r.pid(); now != id {
						t.Fatalf("agent %+v after %+v", now, id)
					}
					// "now" is the steering message, which the fake takes up as a user's.
					want := strings.ReplaceAll(tc.talk, "assistant text now\n", "user text now\n")
					if got := r.talk(); !strings.HasPrefix(got, want) {
						t.Fatalf("the conversation is\n%s\nand should be\n%s", got, want)
					}
				}
				if n := strings.Count(r.said(), "start pid"); n != 1 {
					t.Fatalf("%d starts:\n%s", n, r.said())
				}
			})
		}
	}
}

// TestLeft: what an agent did, or came to, while no serve ran.
func TestLeft(t *testing.T) {
	t.Parallel()
	quick := harness.LiveGuard{Idle: 300, All: 60_000, Tick: 50, Bytes: 512 << 20}
	left := func(t *testing.T, g harness.LiveGuard) *rig {
		r := newRig(t)
		r.stop()
		r.guard = g
		r.serve()
		return r
	}
	alive := func(id proc.Ident) bool {
		now, err := proc.Probe(id.PID)
		return err == nil && now.SameStart(id) && !now.Defunct
	}
	t.Run("a turn that ended, and then its agent", func(t *testing.T) {
		t.Parallel()
		r := left(t, quick)
		r.send("slow")
		r.turn(task.TurnRunning)
		id := r.pid()
		r.stop()
		if !alive(id) {
			t.Fatal("the agent ended with serve")
		}
		r.gone(id)
		if c, _ := task.LoadChat(r.home, r.id); c.Turn.State != task.TurnRunning {
			t.Fatalf("turn %+v with no serve", c.Turn)
		}
		r.serve()
		if c, _ := task.LoadChat(r.home, r.id); c.Turn.State != task.TurnDone {
			t.Fatalf("turn %+v", c.Turn)
		}
		if st := r.state(); st.On || st.Err != nil {
			t.Fatalf("state %+v", st)
		}
		if _, err := os.Lstat(task.ChatRun(r.home, r.id)); !os.IsNotExist(err) {
			t.Fatalf("the agent's files: %v", err)
		}
		r.send("again")
		r.turn(task.TurnDone)
	})
	t.Run("an agent that waits for ever", func(t *testing.T) {
		t.Parallel()
		g := quick
		g.All = 600
		r := left(t, g)
		r.send("ask confirm")
		r.dialog()
		id := r.pid()
		r.stop()
		r.gone(id)
		r.serve()
		if c := r.turn(task.TurnCut); c.Turn.Why == "" || r.state().On || r.state().Err == nil {
			t.Fatalf("turn %+v, state %+v", c.Turn, r.state())
		}
	})
	t.Run("an agent with nothing to do ends with serve", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.send("hi")
		r.turn(task.TurnDone)
		id := r.pid()
		r.stop()
		if alive(id) {
			t.Fatal("it lives on")
		}
	})
	t.Run("output", func(t *testing.T) {
		t.Parallel()
		g := quick
		g.Idle, g.Bytes = 60_000, 32<<20
		r := left(t, g)
		disk := func() int64 {
			var st syscall.Stat_t
			if syscall.Stat(filepath.Join(task.ChatRun(r.home, r.id), "out"), &st) != nil {
				return 0
			}
			return st.Blocks * 512
		}
		// Far over the bound in all, and read as it comes. The race detector makes the reading of
		// 20 MiB take ten seconds and more, so no one turn holds much.
		for i := range 50 {
			r.send("flood 4")
			r.until("the reply", func() bool { return strings.Count(r.talk(), "flooded") == i+1 && !r.state().Busy })
		}
		// The end of the turn is told a moment before the disk is given back. APFS holds up to 16 MiB
		// ahead of a file that grows.
		r.until("the disk of 200 MiB back", func() bool { return disk() < 20<<20 })
		id := r.pid()
		// It fills the disk only once no serve is there to give any back.
		free := filepath.Join(r.h, "free")
		r.send("run until [ -e '" + free + "' ]; do sleep 0.1; done")
		r.turn(task.TurnRunning)
		r.send("flood 200")
		r.stop()
		noErr(t, os.WriteFile(free, nil, 0o600))
		r.gone(id)
		if n := disk(); n < g.Bytes || n > 220<<20 {
			t.Fatalf("%d bytes on disk", n)
		}
		r.serve()
		r.turn(task.TurnCut)
	})
	t.Run("a serve that died in the middle of something", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		r.mail(r.task("fix"), "one")
		r.until("the wake", func() bool { return r.wakes() == 1 })
		r.turn(task.TurnDone)
		r.stop()
		do, end := r.apart()
		do(order{Send: "ask confirm"})
		r.turn(task.TurnRunning)
		time.Sleep(200 * time.Millisecond)
		end(syscall.SIGKILL)
		r.mail(taskdir.Dir(r.home.Tasks("fix")), "two")
		// The files as they stand between the record of a step and the step.
		r.rekeep(func(k *kept) {
			k.Mark.Answering = "Sure?"
			f, err := os.OpenFile(filepath.Join(task.ChatRun(r.home, r.id), "in"), os.O_WRONLY|syscall.O_NONBLOCK, 0)
			noErr(t, err)
			_, err = f.WriteString(`{"type":"prompt","mess`)
			noErr(t, err)
			f.Close()
		})
		r.serve()
		if st := r.state(); len(st.Notes) != 1 || !strings.Contains(st.Notes[0].Text, "does not send it again") {
			t.Fatalf("state %+v", st)
		}
		r.until("the broken line", func() bool { return strings.Contains(r.said(), "got a broken line") })
		noErr(t, r.m.Answer(r.id, r.state().Dialogs[0].ID, Answer{Yes: true}))
		r.turn(task.TurnDone)
		r.until("the wake that never went out", func() bool { return r.wakes() == 2 })
		r.still(2)
	})
	t.Run("a wake that never went out, to an agent that tells no state", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		noErr(t, os.WriteFile(filepath.Join(r.h, "fakelead.mute"), nil, 0o600))
		do, end := r.apart()
		do(order{Send: "hi"})
		r.turn(task.TurnDone)
		end(syscall.SIGKILL)
		r.mail(r.task("fix"), "one")
		r.rekeep(func(*kept) {})
		r.serve()
		r.until("the wake", func() bool { return r.wakes() == 1 })
		r.still(1)
	})
	t.Run("a wake that waits behind a turn", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		do, end := r.apart()
		do(order{Send: "hold"})
		do(order{Send: task.ChatWake})
		end(syscall.SIGKILL)
		r.mail(r.task("fix"), "one")
		r.rekeep(func(*kept) {})
		r.serve()
		time.Sleep(settle + time.Second)
		noErr(t, r.m.Send(t.Context(), r.id, "now", true))
		r.until("the wake", func() bool { return r.wakes() == 1 })
		r.turn(task.TurnDone)
		r.still(1)
	})
	t.Run("what is not ours", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name  string
			plant func(t *testing.T, r *rig, run string)
			// ends is whether the agent proven ours is ended, as it cannot be taken back.
			ends bool
			why  string
		}{
			{"nothing planted", func(*testing.T, *rig, string) {}, false, ""},
			{"a link for a file", func(t *testing.T, r *rig, run string) {
				noErr(t, os.Rename(filepath.Join(run, "out"), filepath.Join(r.h, "out")))
				noErr(t, os.Symlink(filepath.Join(r.h, "out"), filepath.Join(run, "out")))
			}, true, "cannot be taken back"},
			{"a link for the dir", func(t *testing.T, r *rig, run string) {
				noErr(t, os.Rename(run, filepath.Join(r.h, "run")))
				noErr(t, os.Symlink(filepath.Join(r.h, "run"), run))
			}, true, "cannot be taken back"},
			{"a file others may read", func(t *testing.T, r *rig, run string) { noErr(t, os.Chmod(filepath.Join(run, "out"), 0o644)) }, true, "not what munsu made"},
			{"a dir others may enter", func(t *testing.T, r *rig, run string) { noErr(t, os.Chmod(run, 0o755)) }, true, "not what munsu made"},
			{"a file for a FIFO", func(t *testing.T, r *rig, run string) {
				noErr(t, os.Remove(filepath.Join(run, "in")))
				noErr(t, os.WriteFile(filepath.Join(run, "in"), nil, 0o600))
			}, true, "not what munsu made"},
			{"output cut short", func(t *testing.T, r *rig, run string) { noErr(t, os.Truncate(filepath.Join(run, "out"), 1)) }, true, "before"},
			{"no record", func(t *testing.T, r *rig, run string) { noErr(t, os.Remove(filepath.Join(run, "kept.json"))) }, true, "kept.json"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				r := newRig(t)
				r.send("hold")
				r.turn(task.TurnRunning)
				id := r.pid()
				r.stop()
				tc.plant(t, r, task.ChatRun(r.home, r.id))
				r.serve()
				r.logs.mu.Lock()
				said := r.logs.b.String()
				r.logs.mu.Unlock()
				if alive(id) == tc.ends || r.state().On == tc.ends || !strings.Contains(said, tc.why) {
					t.Fatalf("alive %v, state %+v, and serve said %s", alive(id), r.state(), said)
				}
				if tc.ends {
					r.turn(task.TurnCut)
				}
			})
		}
		t.Run("another process under its pid", func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.send("hold")
			r.turn(task.TurnRunning)
			own := r.pid()
			r.stop()
			time.Sleep(time.Second) // a start is told to the second
			other := exec.Command("sleep", "60")
			other.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			noErr(t, other.Start())
			t.Cleanup(func() { other.Process.Kill(); other.Wait(); harness.EndLive(own, time.Second) })
			was := own
			was.PID = other.Process.Pid
			noErr(t, store.WriteYAML(task.ChatIdent(r.home, r.id), was))
			r.serve()
			r.turn(task.TurnCut)
			if now, err := proc.Probe(was.PID); err != nil || now.Defunct || !alive(own) || r.state().On {
				t.Fatalf("the other process %+v %v, state %+v", now, err, r.state())
			}
		})
	})
}
