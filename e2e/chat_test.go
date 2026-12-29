package e2e

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/proc"
	corelib "github.com/minhtri2710/munsu/internal/task"
)

// web runs the built munsu serve with args on a free loopback port until stop, or the test's end.
func (r *rig) web(args ...string) (base string, stop func(), logPath string) {
	t := r.t
	t.Helper()
	logPath = r.path("serve.log")
	logFile, err := os.Create(logPath)
	noErr(t, err)
	cmd := exec.Command(r.path("bin", "munsu"), append([]string{"serve", "--listen", "127.0.0.1:0"}, args...)...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = r.repo, r.env, logFile, logFile
	err = cmd.Start()
	logFile.Close()
	noErr(t, err)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	stop = sync.OnceFunc(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("serve exit: %v: %s", err, read(logPath))
			}
		case <-time.After(5 * time.Second):
			cmd.Process.Kill()
			<-done
			t.Error("serve did not stop after SIGTERM")
		}
	})
	t.Cleanup(stop)
	r.waitFor("HTTP listener", 5*time.Second, func() bool {
		_, log, found := strings.Cut(read(logPath), "listening on ")
		if found {
			base, _, _ = strings.Cut(log, "\n")
		}
		return strings.HasPrefix(base, "http://127.0.0.1:")
	})
	return base, stop, logPath
}

// TestLeadChat: the lead agent of a chat in the workbench leads tasks and plans by the CLI, as the
// one in a terminal beside it does. munsu wakes it once for its mail, which the terminal's lead
// does not take, and a serve that ends leaves no idle agent behind and loses no mail.
func TestLeadChat(t *testing.T) {
	t.Parallel()
	present(t, "tmux")
	r := newRig(t, "tmux")
	lead := r.path("bin", "fakelead")
	if out, err := exec.Command("go", "build", "-o", lead, "./testdata/fakelead").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	r.write(munsuOf(r.home).Harnesses("fakelead.yaml"), read(filepath.Join("testdata", "fakelead.yaml")))
	said := func() string { return read(filepath.Join(r.home, "fakelead.log")) }
	wakes := func() int { return strings.Count(said(), " took "+corelib.ChatWake) }

	// heard is whether a munsu inbox the agent ran printed word.
	heard := func(word string) bool {
		_, read, _ := strings.Cut(said(), " ran munsu inbox\n")
		return strings.Contains(read, word)
	}

	base, stop, _ := r.web()
	post := func(path, body string, v any) {
		t.Helper()
		resp, err := http.Post(base+path, "application/json", strings.NewReader(body))
		noErr(t, err)
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("POST %s: %d %s %v", path, resp.StatusCode, b, err)
		}
		if v != nil {
			noErr(t, json.Unmarshal(b, v))
		}
	}
	var chat struct{ ID string }
	r.waitFor("the chats' owner", 10*time.Second, func() bool { _, err := os.Stat(munsuOf(r.home).ChatsLock()); return err == nil })
	post("/ui/chats", `{"project":"app","harness":"fakelead"}`, &chat)
	send := func(text string) {
		t.Helper()
		b, err := json.Marshal(map[string]string{"text": text})
		noErr(t, err)
		post("/ui/chats/"+chat.ID+"/send", string(b), nil)
	}
	// idle waits for the end of the turn a wake began: an agent in a turn goes on without serve. The
	// log is ahead of serve, which may still have the turn before.
	idle := func() {
		t.Helper()
		r.waitFor("the end of the turn", time.Minute, func() bool {
			c, err := corelib.LoadChat(munsuOf(r.home), chat.ID)
			return err == nil && c.Turn.Said == corelib.ChatWake && c.Turn.State == corelib.TurnDone
		})
	}
	agents := func() (ids []proc.Ident) {
		for _, m := range regexp.MustCompile(`start pid (\d+)`).FindAllStringSubmatch(said(), -1) {
			pid, _ := strconv.Atoi(m[1])
			if id, err := proc.Probe(pid); err == nil && !id.Defunct {
				ids = append(ids, id)
			}
		}
		return ids
	}

	send(`run munsu start led1 --project app -m 'soldier: munsu send lead "word one"
soldier-bell: munsu send lead "word two"'`)
	r.waitFor("the task's message read by the chat", time.Minute, func() bool { return heard("word one") })
	tk, err := corelib.Load(corelib.Env{Home: munsuOf(r.home), Sys: corelib.OS()}, "led1")
	noErr(t, err)
	if tk.Lead.Chat() != chat.ID {
		t.Fatalf("led1 is led by %q, want chat %s", tk.Lead, chat.ID)
	}
	if n := wakes(); n != 1 {
		t.Fatalf("%d wakes for one message:\n%s", n, said())
	}

	// The terminal's lead beside it reads its own mail alone.
	r.must("start", "own1", "-m", `soldier: munsu send lead "word own"`)
	r.inbox("the terminal's own mail", time.Minute, func(s string) bool { return strings.Contains(s, "word own") })
	if strings.Contains(said(), "word own") {
		t.Fatalf("the chat took the terminal's mail:\n%s", said())
	}

	// A message that comes while no serve runs waits for the next.
	if n := len(agents()); n != 1 {
		t.Fatalf("%d agents, want 1", n)
	}
	idle()
	stop()
	if left := agents(); len(left) != 0 {
		t.Fatalf("serve left agents behind: %+v", left)
	}
	r.must("send", "led1/soldier-1", "go on")
	r.waitFor("the soldier's second word", time.Minute, func() bool { return strings.Contains(read(r.fake("led1", "soldier-1", "inbox")), "go on") })
	time.Sleep(time.Second)
	if got := r.must("inbox"); strings.Contains(got, "word two") {
		t.Fatalf("the terminal took the chat's mail: %s", got)
	}
	base, stop, _ = r.web()
	r.waitFor("the second word read by the chat", time.Minute, func() bool { return heard("word two") })
	if n := wakes(); n != 2 {
		t.Fatalf("%d wakes for two messages:\n%s", n, said())
	}

	// A plan the agent wrote runs under the chat, and its end comes back to it.
	r.write(r.path("steps.yaml"), "steps:\n  - {id: build, brief: 'soldier: true'}\n")
	send("run munsu plan --project app -m 'ship it' --file " + r.path("steps.yaml") + " --json")
	var cmd string
	r.waitFor("the plan", 30*time.Second, func() bool {
		m := regexp.MustCompile(`"run": *"([^"]+)"`).FindStringSubmatch(said())
		if m != nil {
			cmd = m[1]
		}
		return m != nil
	})
	send("run " + cmd + " --json")
	var id string
	r.waitFor("the plan's task", time.Minute, func() bool {
		var ls struct{ Tasks []struct{ ID string } }
		noErr(t, json.Unmarshal([]byte(r.must("ls")), &ls))
		for _, l := range ls.Tasks {
			if l.ID != "led1" && l.ID != "own1" {
				id = l.ID
			}
		}
		return id != ""
	})
	tk, err = corelib.Load(corelib.Env{Home: munsuOf(r.home), Sys: corelib.OS()}, id)
	noErr(t, err)
	if tk.Lead.Chat() != chat.ID {
		t.Fatalf("%s is led by %q, want chat %s", id, tk.Lead, chat.ID)
	}
	before := wakes()
	r.must("stop", id, "--discard")
	r.waitFor("the run's news read by the chat", time.Minute, func() bool { return wakes() > before })
	idle()
	stop()
	if left := agents(); len(left) != 0 {
		t.Fatalf("serve left agents behind: %+v", left)
	}
}
