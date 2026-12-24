package task

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestConversation: a seat's page and latest turn come from its session file, with every text
// redacted, and a seat with no readable file says why.
func TestConversation(t *testing.T) {
	t.Parallel()
	f, tk := forkRig(t, "git-worktree")
	var c Transcripts
	const key = "ghp_0123456789abcdefghij"
	line := func(v any) string {
		b, err := json.Marshal(v)
		noErr(t, err)
		return string(b)
	}
	path := filepath.Join(filepath.Dir(f.e.Home.Root), ".claude", "projects", "-x", seatOf(f, tk, "soldier-1").Session+".jsonl")
	noErr(t, os.WriteFile(path, []byte(strings.Join([]string{
		line(map[string]any{"type": "user", "uuid": "u1", "message": map[string]any{"content": "use " + key}}),
		line(map[string]any{"type": "assistant", "uuid": "a1", "parentUuid": "u1", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_use", "id": "t1", "name": "Bash", "input": map[string]any{"env": map[string]any{"API_TOKEN": "s3cretvalue9"}}},
			map[string]any{"type": "text", "text": "ghp_\x1b[1m0123456789abcdefghij " + strings.Repeat("a ", saidMax)},
		}}}),
		line(map[string]any{"type": "user", "uuid": "r1", "parentUuid": "a1", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": strings.Repeat("x\n", (toolMax+redactSlack-10)/2) + "password=" + key},
		}}}),
	}, "\n")+"\n"), 0o600))
	lead := tk.SeatDir(taskdir.Lead)
	noErr(t, os.MkdirAll(tk.SeatDir("soldier-1").Inbox(), 0o700))
	noErr(t, os.MkdirAll(lead.Inbox(), 0o700))
	noErr(t, os.WriteFile(filepath.Join(tk.SeatDir("soldier-1").Inbox(), NewUUID()), taskdir.Message("lead", "t1/soldier-1", false, []byte("token: "+key)), 0o600))
	noErr(t, os.WriteFile(filepath.Join(lead.Inbox(), NewUUID()), taskdir.Message("t1/soldier-1", "t1/lead", false, []byte("done it")), 0o600))
	noErr(t, os.WriteFile(filepath.Join(lead.Inbox(), NewUUID()), taskdir.Message("t1/other-1", "t1/lead", false, []byte("not yours")), 0o600))

	p, err := c.Page(t.Context(), f.e, "t1", "soldier-1", "", "")
	noErr(t, err)
	out := line(p)
	for _, secret := range []string{key, "s3cretvalue9", "0123456789abcdefghij", "not yours"} {
		if strings.Contains(out, secret) {
			t.Errorf("page holds %q", secret)
		}
	}
	for _, want := range []string{"env.API_TOKEN: [redacted]", "done it", `"cut":true`} {
		if !strings.Contains(out, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	given, give := context.WithCancel(t.Context())
	give()
	var fresh Transcripts
	if p, err := fresh.Page(given, f.e, "t1", "soldier-1", "", ""); !errors.Is(err, context.Canceled) || p.Items != nil {
		t.Errorf("a page given up: %d items, %v", len(p.Items), err)
	}
	if turn, err := TurnOf(f.e, "t1", "soldier-1"); err != nil || turn != (Turn{ID: "u1", State: harness.TurnRunning}) {
		t.Errorf("turn: %+v %v", turn, err)
	}
	if _, err := c.Page(t.Context(), f.e, "t1", "soldier-1", "", "0000000000000000:u1"); err == nil {
		t.Error("a cursor of another conversation was taken")
	}
	noErr(t, os.Remove(path))
	p, err = c.Page(t.Context(), f.e, "t1", "soldier-1", tk.UUID, "")
	noErr(t, err)
	if p.Unavailable == nil || !p.Unavailable.Terminal || len(p.Cards) != 2 {
		t.Errorf("no file: %+v", p)
	}
	noErr(t, os.WriteFile(f.e.Home.Harnesses("fake.yaml"), []byte(fakeHarness), 0o600))
	p, err = c.Page(t.Context(), f.e, "t1", "soldier-1", "", "")
	noErr(t, err)
	if p.Unavailable == nil || !strings.Contains(p.Unavailable.Why, "cannot read") {
		t.Errorf("another harness: %+v", p.Unavailable)
	}
	if turn, err := TurnOf(f.e, "t1", "soldier-1"); err != nil || turn != (Turn{State: harness.TurnUnknown}) {
		t.Errorf("turn of another harness: %+v %v", turn, err)
	}
}

// TestToolRedaction: everything under a credential-like key is redacted whole, however the value
// is shaped, before the text is flattened or cut; counts stay readable.
func TestToolRedaction(t *testing.T) {
	for _, tc := range []struct{ name, input, keeps string }{
		{"two words", `{"password":"alpha bravo"}`, "password: [redacted]"},
		{"array", `{"password":["alpha bravo"]}`, "password: [redacted]"},
		{"object", `{"credentials":{"user":"alpha","pass":"bravo"}}`, "credentials: [redacted]"},
		{"lines", `{"private_key":"alpha\nbravo"}`, "private_key: [redacted]"},
		{"digits", `{"password":12345678}`, "password: [redacted]"},
		{"pair", `{"env":[{"name":"DB_PASSWORD","value":"alpha bravo"}]}`, "env[0].value: [redacted]"},
		{"escape in the key", `{"pass\u001b[1mword":"alpha bravo"}`, "[redacted]"},
		{"JSON in a string", `{"body":"{\"api_key\":[\"alpha bravo\"]}"}`, "[redacted]"},
		{"command", `{"command":"deploy --token alpha-bravo-99"}`, "deploy --token [redacted]"},
		{"count", `{"max_tokens":64000}`, "max_tokens: 64000"},
		{"count as text", `{"token_limit":"64000"}`, "token_limit: 64000"},
		{"plain pair", `{"name":"region","value":"alpha bravo"}`, "value: alpha bravo"},
		{"cut", `{"a":"` + strings.Repeat("x ", toolMax/2-14) + `","password":"alpha bravo charlie delta"}`, "password: [redacted]"},
	} {
		it := itemOf(harness.Block{Type: harness.BlockTool, Input: json.RawMessage(tc.input), Output: tc.input, Done: true})
		secret := tc.name != "plain pair"
		for name, got := range map[string]string{"input": it.Tool.Input, "output": it.Tool.Output} {
			if secret && (strings.Contains(got, "alpha") || strings.Contains(got, "bravo") || strings.Contains(got, "12345678")) {
				t.Errorf("%s: %s shows the secret: %q", tc.name, name, got[max(0, len(got)-200):])
			}
		}
		if !strings.Contains(it.Tool.Input, tc.keeps) {
			t.Errorf("%s: input lacks %q: %q", tc.name, tc.keeps, it.Tool.Input[max(0, len(it.Tool.Input)-200):])
		}
	}
}

// TestBoundedCut: a secret across the cut leaves no part of itself, and redacting a long key does
// not take the text before it.
func TestBoundedCut(t *testing.T) {
	pad := strings.Repeat("x ", toolMax/2-12)
	for name, s := range map[string]string{
		"URL":       pad + "psql postgres://app:fakepw12345@db.test/x " + strings.Repeat("y ", redactSlack),
		"key block": pad + "-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("fakepw/12345\n", redactSlack),
		"escaped":   pad + `{\"password\":\"fakepw12345\"}` + strings.Repeat("y ", redactSlack),
	} {
		got, cut := bounded(s, toolMax)
		if !cut || !strings.HasPrefix(got, pad) || !strings.Contains(got[len(pad):], "[red") || strings.Contains(got, "fake") {
			t.Errorf("%s: cut %v, %d bytes ending %q", name, cut, len(got), got[max(0, len(got)-80):])
		}
	}
}

// TestConversationMail: a mailbox a seat swapped for a link shows nothing from where it leads,
// the sender of mail waiting in a seat's outbox is that seat whatever it says, and mail with no
// header still carries every field.
func TestConversationMail(t *testing.T) {
	t.Parallel()
	f, tk := forkRig(t, "git-worktree")
	outside := t.TempDir()
	noErr(t, os.WriteFile(filepath.Join(outside, NewUUID()), []byte("Title\n\nOUTSIDE"), 0o600))
	sd := tk.SeatDir("soldier-1")
	for _, box := range []string{sd.Outbox(), sd.Inbox()} {
		noErr(t, os.RemoveAll(box))
		noErr(t, os.MkdirAll(filepath.Dir(box), 0o700))
	}
	noErr(t, os.Symlink(outside, sd.Inbox()))
	noErr(t, os.Mkdir(sd.Outbox(), 0o700))
	noErr(t, os.WriteFile(filepath.Join(sd.Outbox(), NewUUID()), taskdir.Message("lead", "t1/soldier-1", false, []byte("forged")), 0o600))
	noErr(t, os.MkdirAll(tk.SeatDir(taskdir.Lead).Inbox(), 0o700))
	noErr(t, os.WriteFile(filepath.Join(sd.Outbox(), NewUUID()), []byte("no header"), 0o600))
	var c Transcripts
	page := func() string {
		p, err := c.Page(t.Context(), f.e, "t1", "soldier-1", "", "")
		noErr(t, err)
		b, err := json.Marshal(p)
		noErr(t, err)
		return string(b)
	}
	out := page()
	if strings.Contains(out, "OUTSIDE") || strings.Contains(out, `"from":"lead"`) || !strings.Contains(out, "forged") {
		t.Errorf("cards: %s", out)
	}
	if n := strings.Count(out, `"to":`); n != 2 || strings.Count(out, `"text":`) < 2 {
		t.Errorf("a card lacks a field: %s", out)
	}
	if !strings.Contains(out, "unreadable message") || strings.Contains(out, "no header") {
		t.Errorf("a bad record: %s", out)
	}
	// A dir above a box that leads elsewhere, and a journal that does not read.
	noErr(t, os.MkdirAll(filepath.Join(outside, "outbox"), 0o700))
	noErr(t, os.WriteFile(filepath.Join(outside, "outbox", NewUUID()), taskdir.Message("lead", "t1/soldier-1", false, []byte("OUTSIDE")), 0o600))
	rw := filepath.Dir(sd.Outbox())
	noErr(t, os.RemoveAll(rw))
	noErr(t, os.Symlink(outside, rw))
	noErr(t, os.Remove(tk.dir.Events()))
	noErr(t, os.Symlink(filepath.Join(outside, "events"), tk.dir.Events()))
	if out = page(); strings.Contains(out, "OUTSIDE") || !strings.Contains(out, "cannot be read") {
		t.Errorf("linked dirs: %s", out)
	}
	if again := page(); again != out {
		t.Errorf("an unchanged task reads differently: %s, then %s", out, again)
	}
	_, err := c.Stamp(f.e, "t1", "soldier-1", "")
	noErr(t, err)
}

// TestItemKept: an item is made once for the same content and again when the content changes, as
// a tool call's does when its result arrives.
func TestItemKept(t *testing.T) {
	f := new(Transcripts).follow(harness.Sessions{}, "s")
	call := harness.Block{ID: "a.0", Type: harness.BlockTool, Name: "Bash", Input: json.RawMessage(`{"password":"fakepw"}`)}
	first := f.item(call)
	if again := f.item(call); again.Tool != first.Tool || first.Tool.Input != "password: [redacted]" {
		t.Errorf("same content: %+v, then %+v", first.Tool, again.Tool)
	}
	call.Output, call.Done = "token=fakepw12345", true
	if got := f.item(call).Tool; !got.Done || got.Output != "token=[redacted]" {
		t.Errorf("with its result: %+v", got)
	}
}
