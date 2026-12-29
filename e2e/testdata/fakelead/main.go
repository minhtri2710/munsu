// Command fakelead is the Human's lead agent of the tests: it speaks pi's rpc mode, keeps its
// conversation in pi's session store under HOME, and does what a message says.
//
//	run CMD    runs CMD in sh as a tool call and replies with its output
//	steps CMD;CMD
//	           says and runs each CMD in turn, then replies "all done"; "fail"
//	           and "hold" among them do as below, and end it
//	hold       works until it is steered or stopped
//	slow [N]   streams its reply of N words, or 10, ten a second
//	flood N    writes N MiB of a tool call's updates, and replies
//	ask KIND…  asks with a dialog of each kind, all open at once, and replies with each answer;
//	           "choice" is a select with a long path in its title and whole sentences as its options,
//	           as a question tool's are
//	fail       ends as a provider's error
//	crash      dies in the middle of the turn
//	untrusted  says the project is not trusted
//	notify N   raises an extension's notices, N being "TYPE TEXT;TYPE TEXT"
//
// "/notify N" raises them with no turn, as an extension command of pi's does.
//
// As pi does, it dies of a --model whose provider it does not know, "none", refuses each message for one
// it has no login for, "out", and takes a name with no provider as one of "p". While HOME/fakelead.refuse
// exists it refuses each message with the words in it, and while HOME/fakelead.mute does it tells no state.
//
// munsu's wake line runs munsu inbox. Anything else is said back. HOME/fakelead.log gets each start
// and each message taken up. With FAKELEAD_DEAF it ignores the end of its stdin and SIGTERM. As pi with
// munsu's pi-live.ts does, it holds itself to the LiveGuard in MUNSU_LIVE.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type command struct {
	ID, Type, Message, StreamingBehavior string
	Value                                *string
	Confirmed, Cancelled                 *bool
}

type agent struct {
	sid, file string

	mu            sync.Mutex
	n             int
	parent        string
	busy          bool
	since         time.Time
	steer, queued []string
	stop          chan struct{}
	steered       chan struct{}
	answer        chan string
}

type m = map[string]any

func say(v m) {
	b, _ := json.Marshal(v)
	os.Stdout.Write(append(b, '\n'))
}

func text(s string) []m { return []m{{"type": "text", "text": s}} }

func (a *agent) log(s string) {
	f, err := os.OpenFile(filepath.Join(os.Getenv("HOME"), "fakelead.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err == nil {
		fmt.Fprintln(f, a.sid, s)
		f.Close()
	}
}

// keep appends a message to the session file, as pi does when it ends.
func (a *agent) keep(msg m) {
	now := time.Now().UTC()
	line := func(v m) {
		f, err := os.OpenFile(a.file, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			panic(err)
		}
		b, _ := json.Marshal(v)
		f.Write(append(b, '\n'))
		f.Close()
	}
	if a.n == 0 {
		cwd, _ := os.Getwd()
		line(m{"type": "session", "version": 3, "id": a.sid, "timestamp": now, "cwd": cwd})
	}
	a.n++
	id := fmt.Sprintf("%08x", a.n)
	var parent any
	if a.parent != "" {
		parent = a.parent
	}
	a.parent, msg["timestamp"] = id, now.UnixMilli()
	line(m{"type": "message", "id": id, "parentId": parent, "timestamp": now, "message": msg})
}

func (a *agent) message(msg m) {
	a.keep(msg)
	say(m{"type": "message_end", "message": msg})
}

func (a *agent) reply(s string) {
	for _, w := range strings.SplitAfter(s, " ") {
		say(m{"type": "message_update", "assistantMessageEvent": m{"type": "text_delta", "delta": w}})
	}
	a.message(m{"role": "assistant", "content": text(s), "stopReason": "stop"})
}

func (a *agent) queue() {
	say(m{"type": "queue_update", "steering": append([]string{}, a.steer...), "followUp": append([]string{}, a.queued...)})
}

// turn runs one after another the messages that come in while it lasts.
func (a *agent) turn(msg string) {
	say(m{"type": "agent_start"})
	aborted := false
	for {
		a.log("took " + msg)
		a.message(m{"role": "user", "content": text(msg)})
		a.do(msg)
		a.mu.Lock()
		select {
		case <-a.stop:
			aborted = true
		default:
		}
		switch {
		case aborted:
		case len(a.steer) > 0:
			msg, a.steer = a.steer[0], a.steer[1:]
			a.queue()
			a.mu.Unlock()
			continue
		case len(a.queued) > 0:
			msg, a.queued = a.queued[0], a.queued[1:]
			a.queue()
			a.mu.Unlock()
			continue
		}
		say(m{"type": "agent_settled", "aborted": aborted})
		a.busy, a.since = false, time.Now()
		a.mu.Unlock()
		return
	}
}

// tool calls a tool, saying says first when it is not empty.
func (a *agent) tool(says, name string, args m, run func() (string, error)) {
	id := fmt.Sprintf("call%d", a.n)
	content := []m{{"type": "toolCall", "id": id, "name": name, "arguments": args}}
	if says != "" {
		content = append(text(says), content...)
	}
	a.message(m{"role": "assistant", "content": content, "stopReason": "toolUse"})
	say(m{"type": "tool_execution_start", "toolCallId": id, "toolName": name, "args": args})
	res, err := run()
	say(m{"type": "tool_execution_end", "toolCallId": id, "toolName": name, "isError": err != nil, "result": m{"content": text(res)}})
	a.message(m{"role": "toolResult", "toolCallId": id, "toolName": name, "isError": err != nil, "content": text(res)})
}

func (a *agent) sh(says, command string) (res string) {
	a.tool(says, "bash", m{"command": command}, func() (string, error) {
		b, err := exec.Command("/bin/sh", "-c", command).CombinedOutput()
		res = string(b)
		if err != nil {
			res += err.Error()
		}
		return res, err
	})
	return res
}

func notify(notices string) {
	for n := range strings.SplitSeq(notices, ";") {
		kind, words, _ := strings.Cut(n, " ")
		say(m{"type": "extension_ui_request", "id": "n", "method": "notify", "notifyType": kind, "message": words})
	}
}

func (a *agent) do(msg string) {
	verb, arg, _ := strings.Cut(msg, " ")
	if strings.HasPrefix(msg, ": munsu message waiting") {
		verb, arg = "run", "munsu inbox"
	}
	switch verb {
	case "run":
		res := a.sh("", arg)
		a.log("ran " + arg + "\n" + res)
		a.reply("done: " + res)
	case "steps":
		for cmd := range strings.SplitSeq(arg, ";") {
			if cmd == "fail" || cmd == "hold" {
				a.do(cmd)
				return
			}
			a.sh("Next is "+cmd, cmd)
		}
		a.reply("all done")
	case "hold":
		a.tool("", "bash", m{"command": "make"}, func() (string, error) {
			select {
			case <-a.stop:
				return "stopped", nil
			case <-a.steered:
				return "steered", nil
			}
		})
	case "slow":
		n, _ := strconv.Atoi(arg)
		if n == 0 {
			n = 10
		}
		for i := range n {
			say(m{"type": "message_update", "assistantMessageEvent": m{"type": "text_delta", "delta": fmt.Sprintf("word%d ", i)}})
			select {
			case <-a.stop:
				a.message(m{"role": "assistant", "content": text("word0"), "stopReason": "aborted"})
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
		a.message(m{"role": "assistant", "content": text(fmt.Sprintf("word0 to word%d", n-1)), "stopReason": "stop"})
	case "flood":
		n, _ := strconv.Atoi(arg)
		a.tool("", "bash", m{"command": "yes"}, func() (string, error) {
			for range n * 16 {
				say(m{"type": "tool_execution_update", "partialResult": strings.Repeat("y", 64<<10)})
			}
			return "yes", nil
		})
		a.reply("flooded")
	case "ask":
		kinds, asked := strings.Fields(arg), a.parent
		for i, kind := range kinds {
			id, title := "d"+asked, "Sure?"
			if i > 0 {
				id, title = fmt.Sprintf("%s.%d", id, i+1), fmt.Sprintf("%s %d", title, i+1)
			}
			method, options := kind, []string{"Allow", "Block"}
			if kind == "choice" {
				method, title, options = "select", title+" /var/folders/"+strings.Repeat("longfolder", 30), []string{"1. Merge (Recommended) — bring the finished change into main; nothing is pushed", "2. Keep it — leave the change on its own branch for now"}
			}
			say(m{"type": "extension_ui_request", "id": id, "method": method, "title": title, "options": options, "message": "really", "prefill": "draft"})
		}
		for range kinds {
			select {
			case v := <-a.answer:
				a.reply("answered " + v)
			case <-a.stop:
				return
			}
		}
	case "notify":
		notify(arg)
		a.reply("told")
	case "fail":
		a.message(m{"role": "assistant", "content": text(""), "stopReason": "error", "errorMessage": "429 rate limit"})
	case "crash":
		say(m{"type": "message_update", "assistantMessageEvent": m{"type": "text_delta", "delta": "half"}})
		fmt.Fprintln(os.Stderr, "boom")
		os.Exit(3)
	case "untrusted":
		say(m{"type": "extension_ui_request", "id": "s", "method": "setStatus", "statusKey": "munsu-trust", "statusText": "refused"})
		a.reply("told")
	default:
		a.reply("you said " + msg)
	}
}

// guard ends the agent as the LiveGuard in MUNSU_LIVE says.
func (a *agent) guard() {
	var g struct {
		Dir                    string
		Idle, All, Tick, Bytes int64
	}
	if json.Unmarshal([]byte(os.Getenv("MUNSU_LIVE")), &g) != nil {
		return
	}
	var gone time.Time
	for range time.Tick(time.Duration(g.Tick) * time.Millisecond) {
		if f, err := os.OpenFile(filepath.Join(g.Dir, "here"), os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			f.Close()
			gone = time.Time{}
		} else if gone.IsZero() {
			gone = time.Now()
		}
		var st syscall.Stat_t
		syscall.Fstat(1, &st)
		a.mu.Lock()
		idle := !a.busy && time.Since(a.since).Milliseconds() > g.Idle
		a.mu.Unlock()
		alone := int64(0)
		if !gone.IsZero() {
			alone = time.Since(gone).Milliseconds()
		}
		if st.Blocks*512 > g.Bytes || alone > g.All || alone > g.Idle && idle {
			a.log("ended itself")
			os.Exit(143)
		}
	}
}

func main() {
	if slices.Contains(os.Args, "--version") {
		fmt.Println("fakelead 1.0.0")
		return
	}
	i := slices.Index(os.Args, "--session-id")
	a := &agent{sid: os.Args[i+1], stop: make(chan struct{}), steered: make(chan struct{}, 1), answer: make(chan string), since: time.Now()}
	go a.guard()
	cwd, _ := os.Getwd()
	dir := filepath.Join(os.Getenv("HOME"), ".pi", "agent", "sessions", "--"+strings.ReplaceAll(strings.Trim(cwd, "/"), "/", "-")+"--")
	os.MkdirAll(dir, 0o700)
	a.file = filepath.Join(dir, time.Now().UTC().Format("2006-01-02T15-04-05.000Z")+"_"+a.sid+".jsonl")
	if old, _ := filepath.Glob(filepath.Join(dir, "*_"+a.sid+".jsonl")); len(old) == 1 {
		a.file = old[0]
		b, _ := os.ReadFile(a.file)
		a.n = strings.Count(string(b), "\n") - 1
		a.parent = fmt.Sprintf("%08x", a.n)
	}
	provider, model := "p", "own"
	start := fmt.Sprintf("start pid %d", os.Getpid())
	a.log("git " + os.Getenv("GIT_CONFIG_PARAMETERS"))
	if i := slices.Index(os.Args, "--model"); i > 0 {
		start += " --model " + os.Args[i+1]
		model, _, _ = strings.Cut(os.Args[i+1], ":")
		if before, after, ok := strings.Cut(model, "/"); ok {
			provider, model = before, after
		}
	}
	a.log(start)
	if provider == "none" {
		fmt.Fprintln(os.Stderr, "Model not found")
		os.Exit(1)
	}
	if os.Getenv("FAKELEAD_DEAF") != "" {
		signal.Ignore(syscall.SIGTERM)
		defer time.Sleep(time.Minute)
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 4<<20)
	for in.Scan() {
		var c command
		if json.Unmarshal(in.Bytes(), &c) != nil {
			a.log("got a broken line")
			say(m{"type": "response", "command": "parse", "success": false, "error": "Failed to parse command"})
			continue
		}
		var data any
		start := false
		why, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), "fakelead.refuse"))
		if err != nil && provider == "out" {
			why = []byte("No API key found for out. Use /login")
		}
		if c.Type == "prompt" && len(why) > 0 {
			say(m{"type": "response", "id": c.ID, "success": false, "error": string(why)})
			continue
		}
		if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), "fakelead.mute")); err == nil && c.Type == "get_state" {
			say(m{"type": "response", "id": c.ID, "success": false, "error": "no state now"})
			continue
		}
		a.mu.Lock()
		switch c.Type {
		case "get_state":
			data = m{"model": m{"provider": provider, "id": model}}
		case "prompt":
			notices, command := strings.CutPrefix(c.Message, "/notify ")
			switch {
			case command:
				notify(notices)
			case !a.busy:
				a.busy, a.stop, start = true, make(chan struct{}), true
			case c.StreamingBehavior == "steer":
				a.steer = append(a.steer, c.Message)
				a.queue()
				select {
				case a.steered <- struct{}{}:
				default:
				}
			default:
				a.queued = append(a.queued, c.Message)
				a.queue()
			}
		case "clear_queue":
			data = m{"steering": a.steer, "followUp": a.queued}
			a.steer, a.queued = nil, nil
			a.queue()
		case "abort":
			if a.busy {
				select {
				case <-a.stop:
				default:
					close(a.stop)
				}
			}
		case "extension_ui_response":
			v := "nothing"
			switch {
			case c.Value != nil:
				v = *c.Value
			case c.Confirmed != nil:
				v = fmt.Sprint(*c.Confirmed)
			}
			a.mu.Unlock()
			a.answer <- v
			continue
		}
		// A prompt is accepted before anything of its turn happens: a new turn starts after the response,
		// and a running one takes a queued message under the lock.
		say(m{"type": "response", "id": c.ID, "success": true, "data": data})
		a.mu.Unlock()
		if start {
			go a.turn(c.Message)
		}
	}
}
