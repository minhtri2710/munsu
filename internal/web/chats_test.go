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
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/testwait"
)

// TestChats: a chat is held over HTTP and followed on the window's stream, both redacted. A paired
// device gets neither until the setting lets it read conversations, and loses an open one with it.
func TestChats(t *testing.T) {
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
			Config: &config.Config{Projects: map[string]config.Project{"app": {Path: repo}}}}, nil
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
	srv, none := host(chats), host(nil)
	_, secret, err := devices.Add("phone")
	noErr(t, err)
	phone := map[string]string{"Cookie": deviceCookie + "=" + secret}
	allow := func(on bool) {
		t.Helper()
		noErr(t, store.WriteYAML(home.ConversationAccess(), conversationSetting{on}))
	}
	ask := func(base, method, path, body string, header map[string]string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(method, base+path, strings.NewReader(body))
		noErr(t, err)
		req.Header.Set("Origin", base)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Content-Type", "application/json")
		for k, v := range header {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		noErr(t, err)
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		noErr(t, err)
		return res.StatusCode, string(b)
	}
	testwait.Until(t, 10*time.Second, 10*time.Millisecond, func() bool { _, err := os.Stat(home.ChatsLock()); return err == nil }, "no owner of the chats")
	const begin = `{"project":"app","harness":"fakelead"}`
	code, body := ask(srv.URL, "POST", "/ui/chats", begin, nil)
	var made struct{ ID string }
	if noErr(t, json.Unmarshal([]byte(body), &made)); code != 200 || made.ID == "" {
		t.Fatalf("a new chat: %d %s", code, body)
	}
	at := "/ui/chats/" + made.ID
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
		{"a device starts none", srv.URL, "POST", "/ui/chats", begin, phone, false, 403, "chats are shown only"},
		{"a device reads none", srv.URL, "GET", page, "", phone, false, 403, "chats are shown only"},
		{"a device acts on none", srv.URL, "POST", stop, "{}", phone, false, 403, "chats are shown only"},
		{"a device that may starts one", srv.URL, "POST", "/ui/chats", begin, phone, true, 200, "id"},
		{"a device that may reads", srv.URL, "GET", page, "", phone, true, 200, `"items":[]`},
		{"a device that may acts", srv.URL, "POST", at + "/close", "{}", phone, true, 200, "resume"},
		{"and opens it again", srv.URL, "POST", at + "/reopen", "{}", phone, true, 200, "{}"},
		{"a host with no chats", none.URL, "POST", "/ui/chats", begin, nil, false, 404, "runs no chats"},
		{"a form is no message", srv.URL, "POST", stop, "{}", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, false, 400, "does not parse"},
		{"a message over the bound", srv.URL, "POST", at + "/send", `{"text":"` + strings.Repeat("a", chatBody) + `"}`, nil, false, 400, "256 KiB"},
		{"an action there is none of", srv.URL, "POST", at + "/fly", "{}", nil, false, 404, "no such action"},
		{"a project there is none of", srv.URL, "POST", "/ui/chats", `{"project":"nope","harness":"fakelead"}`, nil, false, 409, "nope"},
	} {
		allow(c.paired)
		if code, body := ask(c.base, c.method, c.path, c.body, c.header); code != c.code || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d %s, want %d holding %q", c.name, code, body, c.code, c.want)
		}
	}

	allow(false)
	in, end := window(t, client(t), srv.URL, phone)
	defer end()
	conn := connOf(t, nextEvent(t, in, "conn"))
	rev := 0
	open := func(cs ...channel) {
		t.Helper()
		rev++
		b, _ := json.Marshal(map[string]any{"rev": rev, "channels": cs})
		ask(srv.URL, "POST", "/ui/events/"+conn, string(b), phone)
	}
	open(channel{Key: "l0", Kind: "chats"}, channel{Key: "c0", Kind: "chat", Task: made.ID})
	nextEvent(t, in, "refused", "chats are shown only")
	allow(true)
	follow := channel{Key: "c", Kind: "chat", Task: made.ID}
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
		if code, body := ask(srv.URL, "POST", at+"/send", `{"text":"`+text+`"}`, phone); code != 200 {
			t.Fatalf("send %q: %d %s", text, code, body)
		}
	}
	send("use " + key + " now")
	until("you said use [redacted] now", `"items"`)
	if _, body := ask(srv.URL, "GET", page, "", phone); strings.Contains(body, key) || !strings.Contains(body, "you said use [redacted] now") {
		t.Errorf("the page: %s", body)
	}
	send("run echo " + key + "; sleep 1")
	until(`"live"`, "bash echo [redacted]")
	until("done: [redacted]", `"items"`)
	send("ask select")
	until(`"live"`, `"kind":"select"`, "Block")
	open(follow, channel{Key: "l", Kind: "chats"})
	until(`"chats"`, `"asks":true`, "use [redacted] now")
	st, _, _ := chats.State(made.ID)
	if code, body := ask(srv.URL, "POST", at+"/answer", `{"dialog":"`+st.Dialogs[0].ID+`","option":1}`, phone); code != 200 {
		t.Fatalf("answer: %d %s", code, body)
	}
	until("answered Block", `"items"`)
	allow(false)
	nextEvent(t, in, `"event":"refused"`, "paired devices no longer")
}
