package search

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/redact"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

func noErr(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type searchHome struct {
	t  testing.TB
	e  task.Env
	ly []byte
}

func newSearchHome(t testing.TB) *searchHome {
	h := store.Home{Root: t.TempDir()}
	ly, _, err := layout.Source("solo", h.Layouts())
	noErr(t, err)
	return &searchHome{t, task.Env{Home: h}, ly}
}

func searchUUID(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

// put writes each file of the record at dir.
func (h *searchHome) put(dir string, files map[string]string) {
	h.t.Helper()
	for rel, body := range files {
		p := filepath.Join(dir, rel)
		noErr(h.t, errors.Join(os.MkdirAll(filepath.Dir(p), 0o700), os.WriteFile(p, []byte(body), 0o600)))
	}
}

func (h *searchHome) run(id string, n int, files map[string]string) string {
	h.t.Helper()
	d := taskdir.Dir(h.e.Home.Tasks(id))
	noErr(h.t, errors.Join(os.MkdirAll(string(d), 0o700), store.WriteYAML(d.TaskYAML(), task.Task{ID: id, UUID: searchUUID(n), Project: "app", Host: "tmux"}),
		os.WriteFile(d.LayoutYAML(), h.ly, 0o600)))
	h.put(string(d), files)
	return string(d)
}

func (h *searchHome) stop(id string, sec int64) string {
	h.t.Helper()
	name := taskdir.RecordName(id, sec)
	noErr(h.t, task.IndexDone(h.e, name))
	noErr(h.t, os.Rename(h.e.Home.Tasks(id), h.e.Home.Done(name)))
	return h.e.Home.Done(name)
}

func (h *searchHome) search(q Query) Page {
	h.t.Helper()
	p, err := Find(context.Background(), h.e, q)
	noErr(h.t, err)
	return p
}

// hits are the hits of one page as "task kind seat", sorted.
func hits(p Page) []string {
	var out []string
	for _, x := range p.Hits {
		out = append(out, strings.TrimSpace(x.Task+" "+x.Kind+" "+x.Seat))
	}
	slices.Sort(out)
	return out
}

// walk pages q to its end under bounds b, running between after each page, and gives every hit's
// "uuid excerpt".
func (h *searchHome) walk(q Query, b bounds, between func(page int, p Page)) (out []string, notes []string) {
	h.t.Helper()
	for i := 0; ; i++ {
		if i > 500 {
			h.t.Fatal("the walk does not end")
		}
		p, err := find(context.Background(), h.e, q, b)
		noErr(h.t, err)
		for _, x := range p.Hits {
			out = append(out, x.UUID+" "+x.Excerpt)
		}
		notes = append(notes, p.Notes...)
		if p.Next == "" {
			return out, notes
		}
		if len(p.Next) > cursorMax || p.Next == q.After {
			h.t.Fatalf("cursor %q", p.Next)
		}
		q.After = p.Next
		if between != nil {
			between(i, p)
		}
	}
}

const (
	mailID    = "11111111-1111-4111-8111-111111111111"
	handinID  = "22222222-2222-4222-8222-222222222222"
	searchSha = "0123456789012345678901234567890123456789"
	secretV   = "hunter2hunter2"
)

// TestSearchKinds: a hit in each kind, of a live and a stopped run, with conversation text only
// when asked for, and no line matched or shown by a value redact hides.
func TestSearchKinds(t *testing.T) {
	t.Parallel()
	h := newSearchHome(t)
	b, err := os.ReadFile(filepath.Join("..", "task", "protocol.md"))
	noErr(t, err)
	protocol := string(b)
	secret := "password: " + secretV
	files := func(id string) map[string]string {
		notice := func(kind task.NoticeKind) string {
			return "seats/lead/inbox/" + (&task.Task{ID: id, UUID: searchUUID(1)}).NoticeKey(kind, "soldier-1", 1).String()
		}
		msg := func(body string) string { return string(taskdir.Message("munsu", id+"/lead", false, []byte(body))) }
		return map[string]string{
			"brief.md":                                      protocol + "needle brief " + secret + "\n",
			"seats/soldier-1/brief.md":                      protocol + "needle brief " + secret + "\nneedle seatbrief\n",
			"seats/soldier-1/rw/outbox/" + mailID:           string(taskdir.Message(id+"/soldier-1", id+"/lead", false, []byte("needle mail "+secret+"\n"))),
			"seats/soldier-1/files/" + handinID + ".md":     "needle handin " + secret + "\n",
			"seats/reviewer-1.r1/files/" + handinID + ".md": "PASS\nneedle review " + secret + "\n",
			"seats/reviewer-1.r1/dismissed":                 "reason: needle dismissal\n",
			"checks/" + searchSha + ".yaml":                 "results:\n- {name: lint, command: [run], ok: false, exit_code: 1, output: \"needle check " + secret + "\"}\n",
			"events.jsonl":                                  `{"seq":1,"time":"2026-01-02T03:04:05Z","kind":"task.started","detail":"needle journal ` + secret + `"}` + "\n",
			notice(task.NoticeSilent):                       msg("needle before" + redact.ScreenFrame + "needle onscreen\n"),
			notice(task.NoticeExit):                         msg("headless seat " + id + "/soldier-1 ended with no hand-in: needle reason." + "\n"),
			notice(task.NoticeExit) + "0":                   msg("seat " + id + "/soldier-1 exited on its own. needle exited" + redact.ScreenFrame + "needle onscreen\n"),
			"seats/soldier-1/headless.out":                  `needle reply ` + secret + ` {"api_key\":\"` + secretV + `\"} \nsk-abcdefgh12345678` + "\n",
			"seats/soldier-1/last.txt":                      "needle last\n",
			"seats/soldier-1/transcript":                    "\x1b[31mneedle transcript\x1b[0m\rtoken: " + secretV + "\rdrawn\rsk-abcdefgh12345678\n",
		}
	}
	h.run("old", 2, files("old"))
	h.stop("old", 100)
	h.run("new", 1, files("new"))

	record := []string{"brief", "brief soldier-1", "check", "handin soldier-1", "journal", "mail munsu", "mail munsu", "mail soldier-1", "review reviewer-1.r1", "review reviewer-1.r1"}
	var want []string
	for _, id := range []string{"new", "old"} {
		for _, k := range record {
			want = append(want, id+" "+k)
		}
	}
	slices.Sort(want)
	p := h.search(Query{Text: "NEEDLE"})
	if got := hits(p); !slices.Equal(got, want) || p.Next != "" || len(p.Notes) != 0 {
		t.Fatalf("hits %q next %q notes %q, want %q", got, p.Next, p.Notes, want)
	}
	if !p.Hits[0].Live || p.Hits[len(p.Hits)-1].Live {
		t.Errorf("live runs come first: %+v", p.Hits)
	}
	for _, x := range p.Hits {
		if strings.Contains(x.Excerpt, secretV) || strings.Contains(x.Excerpt, "onscreen") || strings.Contains(x.Excerpt, "reason.") {
			t.Errorf("excerpt %q", x.Excerpt)
		}
	}
	for _, c := range []struct {
		q    Query
		want []string
	}{
		{Query{Text: "onscreen"}, nil},
		{Query{Text: "needle reason"}, nil},
		{Query{Text: "needle reply"}, nil},
		{Query{Text: "needle transcript"}, nil},
		{Query{Text: "needle before", Task: "new"}, []string{"new mail munsu"}},
		{Query{Text: "onscreen", Task: "new", Conversations: true}, []string{"new conversation munsu", "new conversation munsu"}},
		{Query{Text: "needle exited", Task: "new"}, []string{"new mail munsu"}},
		{Query{Text: "needle reason", Task: "new", Conversations: true}, []string{"new conversation munsu"}},
		{Query{Text: "needle reply", Task: "new", Conversations: true}, []string{"new conversation soldier-1"}},
		{Query{Text: "needle", Task: "new", Conversations: true, Kinds: []string{"conversation"}},
			[]string{"new conversation munsu", "new conversation munsu", "new conversation munsu", "new conversation soldier-1", "new conversation soldier-1", "new conversation soldier-1"}},
		{Query{Text: "needle", Task: "old", Kinds: []string{"mail", "journal"}}, []string{"old journal", "old mail munsu", "old mail munsu", "old mail soldier-1"}},
		{Query{Text: "needle", Project: "other"}, nil},
		// A redacted value is not found, in any kind; the rest of its line is.
		{Query{Text: secretV, Conversations: true}, nil},
		{Query{Text: "hunter2", Conversations: true}, nil},
		{Query{Text: "sk-abc", Conversations: true}, nil},
		{Query{Text: "needle mail password: [redacted]", Task: "new"}, []string{"new mail soldier-1"}},
		{Query{Text: "needle check password", Task: "new"}, []string{"new check"}},
		{Query{Text: "seat protocol"}, nil},
	} {
		if got := hits(h.search(c.q)); !slices.Equal(got, c.want) {
			t.Errorf("%+v: %q, want %q", c.q, got, c.want)
		}
	}
}

// TestSearchPaging: pages give each hit once while nothing changes, and lose none while runs
// stop, are removed or reuse an id between them.
func TestSearchPaging(t *testing.T) {
	t.Parallel()
	small := bounds{runs: 2, bytes: 4 << 10, file: 1 << 20, entries: 100}
	mk := func() (*searchHome, []string) {
		h := newSearchHome(t)
		var want []string
		files := func(n int) map[string]string {
			f := map[string]string{}
			for i, rel := range []string{"brief.md", "seats/soldier-1/files/" + handinID + ".md", "seats/lead/inbox/" + mailID, "seats/soldier-1/transcript"} {
				body := ""
				if i == 2 {
					body = "from: x\nto: y\n\n"
				}
				for l := range 3 {
					line := fmt.Sprintf("pin %d-%d-%d", n, i, l)
					body += line + "\n"
					want = append(want, searchUUID(n)+" "+line)
				}
				f[rel] = body
			}
			return f
		}
		// Two stopped runs of one id, at one second apart, and three live runs.
		for n, id := range []string{"c", "c"} {
			h.run(id, n+1, files(n+1))
			h.stop(id, int64(100+n))
		}
		for n, id := range []string{"a", "b", "c"} {
			h.run(id, n+3, files(n+3))
		}
		slices.Sort(want)
		return h, want
	}
	q := Query{Text: "pin", Conversations: true, Limit: 2}
	once := func(got []string) []string { return slices.Compact(slices.Sorted(slices.Values(got))) }

	h, want := mk()
	got, _ := h.walk(q, small, nil)
	if slices.Sort(got); !slices.Equal(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	for _, b := range []bounds{{runs: 1, bytes: 1 << 20, file: 1 << 20, entries: 100}, {runs: 100, bytes: 1, file: 1 << 20, entries: 100}} {
		got, _ := h.walk(Query{Text: "pin", Conversations: true, Limit: Max}, b, nil)
		if slices.Sort(got); !slices.Equal(got, want) {
			t.Fatalf("bounds %+v: got %q", b, got)
		}
	}

	for _, c := range []struct {
		name  string
		page  int
		do    func(h *searchHome)
		lost  string
		added string
	}{
		{"a live run read in part stops", 0, func(h *searchHome) { h.stop("a", 200) }, "", ""},
		{"an unread live run stops", 0, func(h *searchHome) { h.stop("b", 200) }, "", ""},
		{"a run already read stops", 8, func(h *searchHome) { h.stop("a", 200) }, "", ""},
		{"a run read in part is removed", 0, func(h *searchHome) { noErr(h.t, os.RemoveAll(h.e.Home.Tasks("a"))) }, searchUUID(3), ""},
		{"an archived run is removed", 0, func(h *searchHome) { noErr(h.t, os.RemoveAll(h.e.Home.Done("c.101"))) }, searchUUID(2), ""},
		{"an id is reused under the cursor", 0, func(h *searchHome) {
			h.stop("a", 200)
			h.run("a", 9, map[string]string{"brief.md": "pin reused\n"})
		}, "", searchUUID(9)},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, want := mk()
			h.t = t
			got, _ := h.walk(q, small, func(page int, _ Page) {
				if page == c.page {
					c.do(h)
				}
			})
			for _, w := range want {
				if !strings.HasPrefix(w, c.lost+" ") || c.lost == "" {
					if !slices.Contains(got, w) {
						t.Errorf("lost %q", w)
					}
				}
			}
			for _, g := range once(got) {
				if !slices.Contains(want, g) && (c.added == "" || !strings.HasPrefix(g, c.added+" ")) {
					t.Errorf("unwanted %q", g)
				}
			}
		})
	}
}

// TestSearchBounds: what a page does not read it says, a hostile entry neither fails nor hangs a
// search, and a bound that cuts a line shows no piece of it.
func TestSearchBounds(t *testing.T) {
	t.Parallel()
	h := newSearchHome(t)
	const token = "sk-abcdefgh12345678"
	long := "pin head\n" + strings.Repeat("x", 100) + " " + token + " " + strings.Repeat("y", 100) + "\npin tail\n"
	d := h.run("a", 1, map[string]string{
		"brief.md": long, "seats/soldier-1/transcript": long, "seats/soldier-1/verdict": "pin verdict\n",
		"seats/soldier-1/rw/done":       "body: pin " + strings.Repeat("z", 400) + "\n",
		"seats/soldier-1/headless.err":  "[munsu cut the first 9 bytes]\nabcdefgh12345678 pin piece\npin whole\n",
		"checks/" + searchSha + ".yaml": "results:\n- {name: t, command: [c], output: \"pin first\\npin abc\\n... omitting 9 bytes ...\\ndef pin\\npin last\"}\n",
		"seats/lead/inbox/odd name_x":   "\n\npin odd\n",
		"seats/soldier-1/brief.md":      "pin \u00e9T\u00c9 " + strings.Repeat("\u00e9", 200) + "\n",
	})
	outside := filepath.Join(t.TempDir(), "outside")
	noErr(t, os.WriteFile(outside, []byte("pin outside\n"), 0o600))
	noErr(t, os.Symlink(outside, filepath.Join(d, "seats/soldier-1/last.txt")))
	noErr(t, os.Symlink(filepath.Dir(outside), filepath.Join(d, "seats/soldier-2")))
	noErr(t, syscall.Mkfifo(filepath.Join(d, "seats/soldier-1/screen.txt"), 0o600))
	noErr(t, syscall.Mkfifo(filepath.Join(d, "events.jsonl"), 0o600))
	// A fifo and a link where a dir should be, the link to a dir inside the record.
	noErr(t, syscall.Mkfifo(filepath.Join(d, "checks.d"), 0o600))
	noErr(t, errors.Join(os.Rename(filepath.Join(d, "checks"), filepath.Join(d, "real-checks")), os.Rename(filepath.Join(d, "checks.d"), filepath.Join(d, "seats/soldier-1/inbox"))))
	noErr(t, os.Symlink("real-checks", filepath.Join(d, "checks")))
	noErr(t, os.MkdirAll(h.e.Home.Tasks("broken"), 0o700))
	noErr(t, os.WriteFile(filepath.Join(h.e.Home.Tasks("broken"), "task.yaml"), []byte("[["), 0o600))

	bounds := bounds{runs: 100, bytes: 1 << 20, file: 160, entries: 100}
	q := Query{Text: "pin", Conversations: true}
	got, notes := h.walk(q, bounds, nil)
	all := strings.Join(got, "\n")
	for _, w := range []string{"pin head", "pin tail", "pin verdict", "pin whole"} {
		if !strings.Contains(all, w) {
			t.Errorf("lost %q in %q", w, got)
		}
	}
	for _, w := range []string{"sk-", "12345678", "pin piece", "pin abc", "def pin", "outside", "pin odd", "pin first"} {
		if strings.Contains(all, w) {
			t.Errorf("shown %q in %q", w, got)
		}
	}
	// The broken run's note is past this run's cap on notes, so it is read on its own.
	_, broken := h.walk(Query{Text: "pin", Task: "broken"}, bounds, nil)
	notes = append(notes, broken...)
	for _, w := range []string{"first 0 KiB", "newest 0 KiB", "is over 0 KiB", "regular file", "no readable task.yaml", "does not make", "not a readable dir", "and more texts"} {
		if !slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, w) }) {
			t.Errorf("no note %q in %q", w, notes)
		}
	}
	// Case aside, accents not: the excerpt is cut on runes to a small size.
	p := h.search(Query{Text: "\u00c9t\u00e9"})
	if len(p.Hits) != 1 || len(p.Hits[0].Excerpt) > excerptLen+6 || !strings.HasSuffix(p.Hits[0].Excerpt, "\u00e9...") {
		t.Errorf("accented hits %+v", p.Hits)
	}
	if p := h.search(Query{Text: "ete"}); len(p.Hits) != 0 {
		t.Errorf("accents are significant: %+v", p.Hits)
	}

	// Each refusal, with the nearest query that is taken.
	first, err := find(context.Background(), h.e, Query{Text: "pin", Limit: 1}, bounds)
	noErr(t, err)
	for _, c := range []struct {
		q  Query
		ok bool
	}{
		{Query{Text: "p"}, false},
		{Query{Text: "pi"}, true},
		{Query{Text: strings.Repeat("p", queryMax+1)}, false},
		{Query{Text: strings.Repeat("p", queryMax)}, true},
		{Query{Text: "p\ti"}, false},
		{Query{Text: "p i"}, true},
		{Query{Text: "pin", Kinds: []string{"conversation"}}, false},
		{Query{Text: "pin", Kinds: []string{"conversation"}, Conversations: true}, true},
		{Query{Text: "pin", Kinds: []string{"mails"}}, false},
		{Query{Text: "pin", Task: "A"}, false},
		{Query{Text: "pin", Task: "a"}, true},
		{Query{Text: "pin", After: first.Next}, true},
		{Query{Text: "pan", After: first.Next}, false},
		{Query{Text: "pin", Task: "a", After: first.Next}, false},
		{Query{Text: "pin", Conversations: true, After: first.Next}, false},
		{Query{Text: "pin", After: first.Next[1:]}, false},
		{Query{Text: "pin", After: strings.Repeat("e", cursorMax+1)}, false},
	} {
		_, err := Find(context.Background(), h.e, c.q)
		if (err == nil) != c.ok {
			t.Errorf("%.80v: %v", c.q, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Find(ctx, h.e, Query{Text: "pin"}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}

// TestRedactVariants: every way of naming a credential, with every quoting, and with the value
// plain, joined from parts, continued over lines, unclosed or cut, shows none of the secret to any
// reader, and leaves the next command alone.
func TestRedactVariants(t *testing.T) {
	const toolMax = 4 << 10 // a bound a conversation page cuts a text at
	// A search reads line by line, so what spans lines is blanked before the text is split.
	for _, l := range lines("a\n-----BEGIN PRIVATE KEY-----\nMIIEow/IBAAK\n-----END PRIVATE KEY-----\nb\napp --password \\\n MIIEfakepw\nmachine db.test\nlogin app\npassword \"a \\\"q\\\" MIIEfakepw\"\ncurl http://db.test \\\n  -u app:MIIEfakepw", 0, 0, kindMail, time.Time{}) {
		if strings.Contains(l.text, "MIIE") {
			t.Errorf("search line %q holds the key", l.text)
		}
	}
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
				cut, _ := redact.Bounded(pad+text+" "+strings.Repeat("y ", redact.Slack), toolMax)
				// A search redacts line by line what redact.MaskSpanning left.
				var searched []string
				for _, l := range lines(text, 0, 0, kindMail, time.Time{}) {
					searched = append(searched, redact.Shown(l.text))
				}
				got := map[string]string{"page": redact.Shown(text), "cut": cut, "screen": redact.Screen(strings.Split(text, "\n")), "search": strings.Join(searched, "\n")}
				for where, out := range got {
					if strings.Contains(out, "secret") {
						if failed++; failed <= 30 {
							t.Errorf("%s, %s: %q gives %q", where, how, text, out[max(0, len(out)-70):])
						}
					}
				}
				if out := redact.Shown(text + after); closed && !strings.HasSuffix(out, after) {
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
			for _, out := range []string{redact.Shown(text), redact.Text(redact.MaskSpanning(text))} {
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
			cut, _ := redact.Bounded(pad+text+" "+strings.Repeat("y ", redact.Slack), toolMax)
			for _, out := range []string{redact.Shown(text), cut, redact.Screen([]string{text}), redact.Text(redact.MaskSpanning(text))} {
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
