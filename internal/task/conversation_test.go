package task

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/store"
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
		// claude writes its version, a string, on every entry.
		if m, ok := v.(map[string]any); ok && m["type"] != nil {
			b = append([]byte(`{"version":"2.1.354",`), b[1:]...)
		}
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
	// An entry of a shown type that does not read is told on the newest page, not left out.
	whole, err := os.ReadFile(path)
	noErr(t, err)
	noErr(t, os.WriteFile(path, append(whole, line(map[string]any{"type": "assistant", "uuid": "a9", "parentUuid": "r1", "message": map[string]any{"content": 7}})+"\n"...), 0o600))
	p, err = c.Page(t.Context(), f.e, "t1", "soldier-1", "", "")
	noErr(t, err)
	if out = line(p.Cards); !strings.Contains(out, "could not read 1 entry of") {
		t.Errorf("an unread entry: %s", out)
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
	// Mail that reached the lead can be acked until it is; what still waits in the outbox cannot.
	mid := NewUUID()
	noErr(t, os.WriteFile(filepath.Join(tk.SeatDir(taskdir.Lead).Inbox(), mid), taskdir.Message("t1/soldier-1", "t1/lead", false, []byte("which one?")), 0o600))
	id := tk.UUID + ":lead:" + mid
	before, err := c.Stamp(f.e, "t1", "soldier-1", "")
	noErr(t, err)
	if out := page(); strings.Count(out, `"ack":`) != 1 || !strings.Contains(out, `"ack":"`+id+`"`) {
		t.Errorf("unacked mail to the lead: %s", out)
	}
	_, err = Ack(f.e, "t1", "", []string{id})
	noErr(t, err)
	if after, err := c.Stamp(f.e, "t1", "soldier-1", ""); err != nil || after == before || strings.Contains(page(), `"ack":`) {
		t.Errorf("acked mail to the lead: %v, stamp moved %t: %s", err, after != before, page())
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
	_, err = c.Stamp(f.e, "t1", "soldier-1", "")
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

// TestUnclosedQuote: right after what names a credential a quote opens a value, whatever comes
// first in it, at the cut of a long text and on a screen's last line, closed or not.
func TestUnclosedQuote(t *testing.T) {
	pad := strings.Repeat("x ", toolMax/2-40)
	for _, name := range []string{"password=", "deploy --token ", "Cookie: sid=", "Authorization: Digest response=",
		"machine a login b password ", "curl -u app:", "Authorization: ApiKey "} {
		for _, quote := range []string{`"`, "'", `\\"`} {
			for _, first := range []string{" ", ")", "]", "}", ",", ";", "+", "."} {
				open := name + quote + first + "fakepw1234"
				for _, value := range []string{open, open + quote} {
					cut, _ := bounded(pad+value+" "+strings.Repeat("y ", redactSlack), toolMax)
					for where, got := range map[string]string{"cut": cut, "screen": Evidence([]string{"ready", value}),
						"search": redact(maskSpanning(value)), "page": shown(value)} {
						if strings.Contains(got, "fake") {
							t.Errorf("%s of %q: %q", where, value, got[max(0, len(got)-60):])
						}
					}
				}
			}
		}
	}
}

// TestRedactVariants: every way of naming a credential, with every quoting, and with the value
// plain, joined from parts, continued over lines, unclosed or cut, shows none of the secret to any
// reader, and leaves the next command alone.
func TestRedactVariants(t *testing.T) {
	const secret, after = "Fk9secret77", "\ngo test ./..."
	prefixes := []string{"password=", "password: ", "password = ", "deploy --token ", "deploy --password=", "curl -u app:", "curl --user app:",
		"Cookie: sid=", "Set-Cookie: sid=", "Authorization: ApiKey ", "Authorization: token ", "Authorization: Bearer ", "Authorization: Digest response=",
		"machine a login b password ", `machine a login "b c" password `, "machine a\n  login b\n  password ", "psql --password \\\n ", "password=\\\n"}
	quotes := []string{"", `"`, "'", `\"`}
	pad := strings.Repeat("x ", toolMax/2-60)
	failed := 0
	for _, prefix := range prefixes {
		for _, q := range quotes {
			values := map[string]string{"plain": q + secret + q, "continued after a part": q + "abc\\\n" + secret + q, "unclosed": q + secret,
				"continued and unclosed": q + "abc\\\n" + secret}
			if q != "" {
				values["joined after"] = q + "abc" + q + secret
				values["joined before"] = "abc" + q + secret + q
				for _, first := range []string{" ", ")", "]", "}", ",", ";", "+", "."} {
					values["opens with "+first] = q + first + secret + q
					values["unclosed with "+first] = q + first + secret
				}
			}
			// A shell word that holds the quote it is in: 'a'\\''b', "a"\\""b".
			if q == "'" || q == `"` {
				quoteIn := q + `\` + q + q
				values["holds its quote"] = q + "abc" + quoteIn + secret + q
				values["holds its quote, then punctuation"] = q + "abc" + quoteIn + "." + secret + q
				values["holds its quote, unclosed"] = q + "abc" + quoteIn + "." + secret
				other := map[string]string{"'": `"`, `"`: "'"}[q]
				values["quote of its kind in another"] = q + "abc" + q + other + q + other + q + secret + q
				values["escaped quote, then bare"] = q + "abc" + q + `\` + q + secret
			}
			for how, value := range values {
				text := prefix + value
				closed := !strings.Contains(how, "unclosed")
				cut, _ := bounded(pad+text+" "+strings.Repeat("y ", redactSlack), toolMax)
				// A search redacts line by line what maskSpanning left.
				var searched []string
				for _, l := range lines(text, 0, 0, SearchMail, time.Time{}) {
					searched = append(searched, shown(l.text))
				}
				got := map[string]string{"page": shown(text), "cut": cut, "screen": Evidence(strings.Split(text, "\n")), "search": strings.Join(searched, "\n")}
				for where, out := range got {
					if strings.Contains(out, "secret") {
						if failed++; failed <= 30 {
							t.Errorf("%s, %s: %q gives %q", where, how, text, out[max(0, len(out)-70):])
						}
					}
				}
				if out := shown(text + after); closed && !strings.HasSuffix(out, after) {
					if failed++; failed <= 30 {
						t.Errorf("next command: %q gives %q", text+after, out)
					}
				}
			}
		}
	}
	// The same inside a single-quoted argument, where the idiom leaves and rejoins it.
	for _, prefix := range prefixes {
		for _, text := range []string{"sh -c '" + prefix + `abc'\\''` + secret + "' -v", "sh -c '" + prefix + `'\''` + secret + `'\''` + "' -v"} {
			for _, out := range []string{shown(text), redact(maskSpanning(text))} {
				if strings.Contains(out, "secret") {
					if failed++; failed <= 30 {
						t.Errorf("enclosed: %q gives %q", text, out)
					}
				}
			}
		}
	}
	// Digits, then , or }, open a value as often as they are a count.
	for _, prefix := range []string{"password=", "DB_PASSWORD=", "deploy --token ", "deploy --password=", "password: ", "password = "} {
		for _, mark := range []string{",", "}"} {
			text := prefix + "8402" + mark + secret
			cut, _ := bounded(pad+text+" "+strings.Repeat("y ", redactSlack), toolMax)
			for _, out := range []string{shown(text), cut, Evidence([]string{text}), redact(maskSpanning(text))} {
				if strings.Contains(out, "secret") || strings.Contains(out, "8402") {
					if failed++; failed <= 30 {
						t.Errorf("digits first: %q gives %q", text, out[max(0, len(out)-70):])
					}
				}
			}
		}
	}
	if failed > 0 {
		t.Errorf("%d failures", failed)
	}
}

// TestBriefText: a page shows a brief without munsu's protocol, redacted, and says when it cut it.
func TestBriefText(t *testing.T) {
	tk := &Task{ID: "t", place: placeOf(store.Home{Root: t.TempDir()}, "t")}
	if _, _, err := tk.BriefText(); err == nil {
		t.Error("a brief that is not there gave no error")
	}
	if err := os.MkdirAll(string(tk.dir), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		brief, want string
		cut         bool
	}{
		{protocol + "fix it\x1b[2J\npassword: hunter2hunter2\n", "fix it\npassword: [redacted]", false},
		{"no protocol\rpassword: hunter2hunter2", "no protocol password: [redacted]", false},
		{strings.Repeat("a", 2*briefShown), strings.Repeat("a", briefShown), true},
	} {
		if err := os.WriteFile(tk.dir.Brief(), []byte(c.brief), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, cut, err := tk.BriefText(); err != nil || got != c.want || cut != c.cut {
			t.Errorf("%.40q: %.80q %v %v", c.brief, got, cut, err)
		}
	}
}
