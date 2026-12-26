package web

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/chat"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/device"
	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/plan"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/testwait"
)

// chatRig is a home whose chats' agent is fakelead, and a workbench that a paired phone may reach.
type chatRig struct {
	*testing.T
	home      store.Home
	repo, srv string
	load      func() (task.Env, error)
	chats     *chat.Manager
	phone     map[string]string
	host      func(*chat.Manager) *httptest.Server
}

func newChatRig(t *testing.T) *chatRig {
	root, err := filepath.EvalSymlinks(t.TempDir())
	noErr(t, err)
	bin, repo := filepath.Join(root, "bin"), filepath.Join(root, "repo")
	if out, err := exec.Command("go", "build", "-o", filepath.Join(bin, "fakelead"), "../../e2e/testdata/fakelead").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	// The page reads the session under this process's own HOME.
	t.Setenv("HOME", root)
	home := store.Home{Root: filepath.Join(root, ".munsu")}
	for _, d := range []string{repo, home.Harnesses(), home.Tasks()} {
		noErr(t, os.MkdirAll(d, 0o700))
	}
	yml, err := os.ReadFile("../../e2e/testdata/fakelead.yaml")
	noErr(t, err)
	noErr(t, os.WriteFile(home.Harnesses("fakelead.yaml"), yml, 0o600))
	load := func() (task.Env, error) {
		return task.Env{Home: home, Sys: task.OS(), Environ: []string{"HOME=" + root, "PATH=" + bin + ":/usr/bin:/bin"},
			Config: &config.Config{Defaults: config.Defaults{Worktree: "git-worktree", Layout: "isolated"}, Projects: map[string]config.Project{"app": {Path: repo}}}}, nil
	}
	quiet := log.New(io.Discard, "", 0)
	chats := chat.New(home, load, quiet)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); chats.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	devices := device.NewStore(home)
	host := func(c *chat.Manager) *httptest.Server {
		_, h, err := newServer(Config{Home: home, Load: load, Log: quiet, Chats: c, TermPoll: 10 * time.Millisecond,
			LAN: &LAN{Devices: devices, Pairing: device.NewPairing(device.PairTTL), URL: lanURL}})
		noErr(t, err)
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		return srv
	}
	_, secret, err := devices.Add("phone")
	noErr(t, err)
	testwait.Until(t, 10*time.Second, 10*time.Millisecond, func() bool { _, err := os.Stat(home.ChatsLock()); return err == nil }, "no owner of the chats")
	return &chatRig{T: t, home: home, repo: repo, srv: host(chats).URL, load: load, chats: chats, phone: map[string]string{"Cookie": deviceCookie + "=" + secret}, host: host}
}

func (r *chatRig) allow(on bool) {
	r.Helper()
	noErr(r, store.WriteYAML(r.home.ConversationAccess(), conversationSetting{on}))
}

func (r *chatRig) ask(base, method, path, body string, header map[string]string) (int, string) {
	r.Helper()
	req, err := http.NewRequest(method, base+path, strings.NewReader(body))
	noErr(r, err)
	req.Header.Set("Origin", base)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	noErr(r, err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	noErr(r, err)
	return res.StatusCode, string(b)
}

const begin = `{"project":"app","harness":"fakelead"}`

// chat begins a chat and gives its id.
func (r *chatRig) chat() string {
	r.Helper()
	code, body := r.ask(r.srv, "POST", "/ui/chats", begin, nil)
	var made struct{ ID string }
	if noErr(r, json.Unmarshal([]byte(body), &made)); code != 200 || made.ID == "" {
		r.Fatalf("a new chat: %d %s", code, body)
	}
	return made.ID
}

// TestChats: a chat is held over HTTP and followed on the window's stream, both redacted. A paired
// device gets neither until the setting lets it read conversations, and loses an open one with it.
func TestChats(t *testing.T) {
	r := newChatRig(t)
	ask, allow, phone, chats, none := r.ask, r.allow, r.phone, r.chats, r.host(nil)
	id := r.chat()
	at := "/ui/chats/" + id
	page, stop := at+"/conversation", at+"/stop"

	for _, c := range []struct {
		name               string
		base, method, path string
		body               string
		header             map[string]string
		paired             bool
		code               int
		want               string
	}{
		{"a device starts none", r.srv, "POST", "/ui/chats", begin, phone, false, 403, "chats are shown only"},
		{"a device reads none", r.srv, "GET", page, "", phone, false, 403, "chats are shown only"},
		{"a device acts on none", r.srv, "POST", stop, "{}", phone, false, 403, "chats are shown only"},
		{"a device that may starts one", r.srv, "POST", "/ui/chats", begin, phone, true, 200, "id"},
		{"a device that may reads", r.srv, "GET", page, "", phone, true, 200, `"items":[]`},
		{"a device that may acts", r.srv, "POST", at + "/close", "{}", phone, true, 200, "resume"},
		{"and opens it again", r.srv, "POST", at + "/reopen", "{}", phone, true, 200, "{}"},
		{"a host with no chats", none.URL, "POST", "/ui/chats", begin, nil, false, 404, "runs no chats"},
		{"a form is no message", r.srv, "POST", stop, "{}", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, false, 400, "does not parse"},
		{"a message over the bound", r.srv, "POST", at + "/send", `{"text":"` + strings.Repeat("a", chatBody) + `"}`, nil, false, 400, "256 KiB"},
		{"an action there is none of", r.srv, "POST", at + "/fly", "{}", nil, false, 404, "no such action"},
		{"a project there is none of", r.srv, "POST", "/ui/chats", `{"project":"nope","harness":"fakelead"}`, nil, false, 409, "nope"},
	} {
		allow(c.paired)
		if code, body := ask(c.base, c.method, c.path, c.body, c.header); code != c.code || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d %s, want %d holding %q", c.name, code, body, c.code, c.want)
		}
	}

	allow(false)
	in, end := window(t, client(t), r.srv, phone)
	defer end()
	conn := connOf(t, nextEvent(t, in, "conn"))
	rev := 0
	open := func(cs ...channel) {
		t.Helper()
		rev++
		b, _ := json.Marshal(map[string]any{"rev": rev, "channels": cs})
		ask(r.srv, "POST", "/ui/events/"+conn, string(b), phone)
	}
	open(channel{Key: "l0", Kind: "chats"}, channel{Key: "c0", Kind: "chat", Task: id})
	nextEvent(t, in, "refused", "chats are shown only")
	allow(true)
	follow := channel{Key: "c", Kind: "chat", Task: id}
	open(follow)

	const key = "ghp_0123456789abcdefghij"
	until := func(want ...string) {
		t.Helper()
		if ev := nextEvent(t, in, want...); strings.Contains(ev.data, key) {
			t.Fatalf("the stream holds the key: %s", ev.data)
		}
	}
	send := func(text string) {
		t.Helper()
		if code, body := ask(r.srv, "POST", at+"/send", `{"text":"`+text+`"}`, phone); code != 200 {
			t.Fatalf("send %q: %d %s", text, code, body)
		}
	}
	send("use " + key + " now")
	until("you said use [redacted] now", `"items"`)
	if _, body := ask(r.srv, "GET", page, "", phone); strings.Contains(body, key) || !strings.Contains(body, "you said use [redacted] now") {
		t.Errorf("the page: %s", body)
	}
	send("run echo " + key + "; sleep 1")
	until(`"live"`, "bash echo [redacted]")
	until("done: [redacted]", `"items"`)
	send("ask select")
	until(`"live"`, `"kind":"select"`, "Block")
	open(follow, channel{Key: "l", Kind: "chats"})
	until(`"chats"`, `"asks":true`, "use [redacted] now")
	st, _, _ := chats.State(id)
	if code, body := ask(r.srv, "POST", at+"/answer", `{"dialog":"`+st.Dialogs[0].ID+`","option":1}`, phone); code != 200 {
		t.Fatalf("answer: %d %s", code, body)
	}
	until("answered Block", `"items"`)
	allow(false)
	nextEvent(t, in, `"event":"refused"`, "paired devices no longer")
}

// TestChatWork: a chat shows the plans its agent wrote and the results of its runs, redacted. One yes
// or no goes to the agent, for exactly the plan shown, and nothing is asked of him twice.
func TestChatWork(t *testing.T) {
	r := newChatRig(t)
	id := r.chat()
	at := "/ui/chats/" + id
	e, err := r.load()
	noErr(t, err)
	e.Chat = id
	const key = "ghp_0123456789abcdefghij"
	write := func(goal, name, digest string) formula.Definition {
		t.Helper()
		d, err := plan.Write(e, plan.Request{ID: task.NewUUID(), Project: "app", Goal: goal, Name: name, Digest: digest, Text: []byte("steps: [{id: a, brief: x}, {id: b, needs: [a], brief: y}]\n")})
		noErr(t, err)
		return d
	}
	old := write("ship "+key, "", "")
	now := write("ship it", old.Name, old.Digest)
	no := write("drop it", "", "")

	in, end := window(t, client(t), r.srv, nil)
	defer end()
	conn := connOf(t, nextEvent(t, in, "conn"))
	r.ask(r.srv, "POST", "/ui/events/"+conn, `{"rev":1,"channels":[{"key":"w","kind":"work","task":"`+id+`"},{"key":"l","kind":"chats"}]}`, nil)
	ev := nextEvent(t, in, `"work"`, `"goal":"ship [redacted]"`, `"state":"replaced"`, `"state":"waiting"`, `"needs":["a"]`, `"needs":2`)
	if strings.Contains(ev.data, key) {
		t.Fatalf("the cards hold the key: %s", ev.data)
	}
	said := func() string {
		b, _ := os.ReadFile(filepath.Join(filepath.Dir(r.home.Root), "fakelead.log"))
		return string(b)
	}
	answer := func(digest, rest string) string { return `{"digest":"` + digest + `",` + rest + `}` }
	for _, c := range []struct {
		name, body string
		header     map[string]string
		code       int
		want       string
		took       int
	}{
		{"a device", answer(now.Digest, `"yes":true`), r.phone, 403, "chats are shown only", 0},
		{"a plan that changed since", answer(old.Digest, `"yes":true`), nil, 409, "no longer the plan you were shown", 0},
		{"a plan of no digest here", answer(strings.Repeat("0", 64), `"yes":true`), nil, 409, "no such plan", 0},
		{"the plan as it is", answer(now.Digest, `"yes":true`), nil, 200, "{}", 1},
		{"the same yes again", answer(now.Digest, `"yes":true`), nil, 200, "{}", 1},
		{"a no after the yes", answer(now.Digest, `"yes":false`), nil, 409, "already approved", 1},
		{"a no with a reason", answer(no.Digest, `"yes":false,"why":"not now"`), nil, 200, "{}", 2},
	} {
		code, body := r.ask(r.srv, "POST", at+"/plan", c.body, c.header)
		if code != c.code || !strings.Contains(body, c.want) {
			t.Fatalf("%s: %d %s, want %d holding %q", c.name, code, body, c.code, c.want)
		}
		took := func() int {
			return strings.Count(said(), "took I approve plan") + strings.Count(said(), "took I decline plan")
		}
		testwait.Until(t, 10*time.Second, 10*time.Millisecond, func() bool { return took() >= c.took }, "%s: the agent heard %d answers", c.name, c.took)
		if n := took(); n != c.took {
			t.Fatalf("%s: the agent heard %d answers, want %d", c.name, n, c.took)
		}
	}
	if s := said(); !strings.Contains(s, "munsu formula run "+now.Name+" --project app --digest "+now.Digest) || !strings.Contains(s, "Why: not now") {
		t.Fatalf("the agent heard: %s", s)
	}
	nextEvent(t, in, `"work"`, `"state":"approved"`, `"state":"declined"`, `"why":"not now"`)

	git(t, r.repo, "init", "-q", "-b", "main")
	noErr(t, os.WriteFile(filepath.Join(r.repo, "a"), []byte("a\n"), 0o600))
	git(t, r.repo, "add", ".")
	git(t, r.repo, "commit", "-q", "-m", "init")
	base, run := git(t, r.repo, "rev-parse", "HEAD"), now.Plan.ID
	branch := "munsu/run-" + run
	git(t, r.repo, "switch", "-q", "-c", branch)
	noErr(t, os.WriteFile(filepath.Join(r.repo, key), []byte("b\n"), 0o600))
	git(t, r.repo, "add", ".")
	git(t, r.repo, "commit", "-q", "-m", "work")
	head := git(t, r.repo, "rev-parse", "HEAD")
	git(t, r.repo, "switch", "-q", "main")
	rec := formula.Run{ID: run, Formula: now.Name, Project: "app", Digest: now.Digest, Lead: "chat:" + id, Branch: branch, BaseBranch: "main", Base: base, Head: head,
		Told: formula.Told{N: 1, Result: time.Now().UTC(), Marks: []string{"the run is awaiting your approval of " + head}},
		Steps: []formula.RunStep{{Step: formula.Step{ID: "a", Brief: "x"}, Attempts: []formula.Attempt{{N: 1, Task: "a.1", UUID: "u1", Queued: true}},
			Dropped: &formula.Dropped{UUID: "u1", Sha: strings.Repeat("c", 40), Gate: "rv", Outcome: formula.OutcomeFail}}}}
	noErr(t, os.MkdirAll(r.home.FormulaRuns(run), 0o700))
	noErr(t, store.WriteYAML(r.home.FormulaRuns(run, "run.yaml"), rec))
	nextEvent(t, in, `"work"`, `"state":"run"`, `"sha":"`+head+`"`, `"approved":false`, `"needs":1`)
	for _, c := range []struct {
		name, path string
		header     map[string]string
		code       int
		want       string
	}{
		{"a device", at + "/results/" + run, r.phone, 403, "chats are shown only"},
		{"another chat's run", "/ui/chats/" + r.chat() + "/results/" + run, nil, 404, "no such run"},
		{"its own", at + "/results/" + run, nil, 200, "NOT in the result"},
	} {
		if code, body := r.ask(r.srv, "GET", c.path, "", c.header); code != c.code || !strings.Contains(body, c.want) || strings.Contains(body, key) || strings.Contains(body, "merge --no-ff") {
			t.Errorf("%s: %d %s, want %d holding %q", c.name, code, body, c.code, c.want)
		}
	}
	accept := map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Accept": "application/json"}
	if code, body := r.ask(r.srv, "POST", "/workflows/accept/"+run, "sha="+head, accept); code != 200 {
		t.Fatalf("accept: %d %s", code, body)
	}
	nextEvent(t, in, `"work"`, `"approved":true`, `"needs":0`)
	if _, body := r.ask(r.srv, "GET", at+"/results/"+run, "", nil); !strings.Contains(body, "merge --no-ff "+head) {
		t.Errorf("no merge command: %s", body)
	}
	if tip := git(t, r.repo, "rev-parse", "main"); tip != base {
		t.Fatalf("munsu moved main to %s", tip)
	}
}
