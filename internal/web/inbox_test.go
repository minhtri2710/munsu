package web

import (
	"fmt"
	"html"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestInbox reads, acks and sends mail through the workbench on a live task, each action calling
// the task function munsu inbox and munsu send call: viewing the lead's or a seat's inbox acks
// nothing, an ack and a send each have their refusal rows (409 with Why and Next step, 400, 404)
// beside the nearest valid one, an internal fault is a 500 that names no path of the home, and
// every post is behind the cross-origin check.
func TestInbox(t *testing.T) {
	r := newActionRig(t)
	browser := client(t)
	same := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin"}
	hx := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin", "HX-Request": "true"}
	if res, body := do(t, browser, r.srv, call{"POST", "/tasks", hx, url.Values{"id": {"fix.login"}, "project": {"app"}, "brief": {"fix it"}, "harness": {"fake"}}}); res.StatusCode != 201 {
		t.Fatalf("start: %d %s", res.StatusCode, body)
	}
	tk, err := task.Load(task.Env{Home: r.h}, "fix.login")
	noErr(t, err)
	// munsu posts a notice into the lead's inbox and one into the seat's, as the watcher does.
	var last time.Time
	leadKey := tk.NoticeKey(task.NoticeStuck, "soldier-1", 1)
	_, err = tk.Post(taskdir.Lead, leadKey, "soldier-1 looks stuck on the login form", time.Now(), &last)
	noErr(t, err)
	seatKey := tk.NoticeKey(task.NoticeStuck, "soldier-1", 2)
	_, err = tk.Post("soldier-1", seatKey, "your tree has a conflict marker", time.Now(), &last)
	noErr(t, err)
	acked := func(seat string, k task.NoticeKey) bool {
		_, err := os.Lstat(filepath.Join(tk.SeatDir(seat).Ack(), k.String()))
		return err == nil
	}
	leadID := tk.UUID + ":lead:" + leadKey.String()
	// A formula run owes its lead a ring, after one he has not read.
	runID, e := task.NewUUID(), task.Env{Home: r.h, Config: &config.Config{}}
	noErr(t, os.MkdirAll(r.h.FormulaRuns(runID), 0o700))
	noErr(t, task.TellRun(e, runID, "app", "lead:%1", 1, "step ship failed"))
	noErr(t, os.WriteFile(r.h.FormulaRuns(runID, "rung"), []byte("1\n"), 0o600))
	outbox := func() []string {
		ents, _ := os.ReadDir(tk.SeatDir(taskdir.Lead).Outbox())
		var out []string
		for _, e := range ents {
			b, err := os.ReadFile(filepath.Join(tk.SeatDir(taskdir.Lead).Outbox(), e.Name()))
			noErr(t, err)
			out = append(out, string(b))
		}
		return out
	}
	big := strings.Repeat("a", taskdir.MaxBody+1)

	type row struct {
		name   string
		in     call
		code   int
		want   []string
		absent []string
		after  func() string
	}
	check := func(c row) {
		res, body := do(t, browser, r.srv, c.in)
		if res.StatusCode != c.code {
			t.Errorf("%s: status %d, want %d: %s", c.name, res.StatusCode, c.code, body)
			return
		}
		low := strings.ToLower(html.UnescapeString(body))
		for _, w := range c.want {
			if !strings.Contains(low, strings.ToLower(w)) {
				t.Errorf("%s: body lacks %q", c.name, w)
			}
		}
		for _, w := range c.absent {
			if strings.Contains(low, strings.ToLower(w)) {
				t.Errorf("%s: body has %q", c.name, w)
			}
		}
		if c.after != nil {
			if msg := c.after(); msg != "" {
				t.Errorf("%s: %s", c.name, msg)
			}
		}
	}
	for _, c := range []row{
		{"task page links the inboxes and offers a send", call{"GET", "/tasks/fix.login", nil, nil}, 200,
			[]string{"href=\"/tasks/fix.login/inbox\"", "href=\"/tasks/fix.login/seats/soldier-1/inbox\"", "action=\"/send\"", "name=\"to\" value=\"fix.login/soldier-1\""}, nil, nil},
		{"lead inbox lists its message with its ack", call{"GET", "/tasks/fix.login/inbox", nil, nil}, 200,
			[]string{"looks stuck on the login form", "notice", "name=\"id\" value=\"" + leadID + "\"", "action=\"/inbox/ack\"", "Act on the task page", "name=\"to\" value=\"fix.login/soldier-1\""},
			[]string{"conflict marker"}, func() string {
				if acked(taskdir.Lead, leadKey) {
					return "viewing the lead inbox acked its message"
				}
				return ""
			}},
		{"inbox across live tasks lists it too, as a refresh fragment", call{"GET", "/inbox", map[string]string{"HX-Request": "true"}, nil}, 200,
			[]string{"id=\"inbox\"", "looks stuck", "href=\"/tasks/fix.login\"", "step ship failed", "href=\"/workflows/" + runID + "\""}, []string{"<!doctype html>", "/tasks/" + runID}, func() string {
				rings, err := task.RunRings(e)
				_, read := os.Lstat(r.h.FormulaRuns(runID, "read"))
				if err != nil || len(rings) != 1 || !os.IsNotExist(read) {
					return fmt.Sprintf("a look at the page counted as the lead's read: %d rings owed, %v, read %v", len(rings), err, read)
				}
				return ""
			}},
		{"the page of a run whose record is gone says so", call{"GET", "/workflows/" + runID, nil, nil}, 404, []string{"Nothing here"}, nil, nil},
		{"seat inbox is read-only and acks nothing", call{"GET", "/tasks/fix.login/seats/soldier-1/inbox", nil, nil}, 200,
			[]string{"conflict marker", "read-only", "never acks"}, []string{"action=\"/inbox/ack\"", "looks stuck"}, func() string {
				if acked("soldier-1", seatKey) {
					return "viewing the seat inbox acked the seat's message"
				}
				return ""
			}},
		{"inbox of a name that is no seat is refused", call{"GET", "/tasks/fix.login/seats/nobody-1/inbox", nil, nil}, 409,
			[]string{">Why<", "not a seat of layout", ">Next step<"}, nil, nil},
		{"inbox of a reader whose round has not opened is refused", call{"GET", "/tasks/fix.login/seats/reviewer-1.r1/inbox", nil, nil}, 409,
			[]string{">Why<", "round 1, which has not opened", ">Next step<", "it spawns when round 1 opens"}, nil, nil},
		{"a refused refresh keeps the inbox section polling", call{"GET", "/tasks/fix.login/seats/nobody-1/inbox", map[string]string{"HX-Request": "true"}, nil}, 409,
			[]string{"id=\"inbox\"", "hx-trigger=\"every 5s", ">Why<", "not a seat of layout"}, []string{"<!doctype html>"}, nil},
		{"inbox of an unknown task is 404", call{"GET", "/tasks/no.such/inbox", nil, nil}, 404, []string{"No such task"}, nil, nil},
		{"a refresh of a task gone ends the polling", call{"GET", "/tasks/no.such/inbox", map[string]string{"HX-Request": "true"}, nil}, 404,
			[]string{"id=\"inbox\"", "No such task"}, []string{"hx-trigger", "hx-get"}, nil},
		{"ack of an id munsu never gave is refused", call{"POST", "/inbox/ack", hx, url.Values{"task": {"fix.login"}, "id": {"not-an-id"}}}, 409,
			[]string{">Why<", "is not a message id munsu gives", ">Next step<", "munsu inbox --peek"}, nil, nil},
		{"ack of the seat's message from the lead is refused", call{"POST", "/inbox/ack", hx, url.Values{"task": {"fix.login"}, "id": {tk.UUID + ":soldier-1:" + seatKey.String()}}}, 409,
			[]string{">Why<", "not one of the lead's inbox", ">Next step<"}, nil, func() string {
				if acked("soldier-1", seatKey) {
					return "a refused ack acked the seat's message"
				}
				return ""
			}},
		{"ack without an id is 400", call{"POST", "/inbox/ack", hx, url.Values{"task": {"fix.login"}}}, 400, []string{"outcome-error"}, nil, nil},
		{"ack of the listed id acks it", call{"POST", "/inbox/ack", hx, url.Values{"task": {"fix.login"}, "id": {leadID}}}, 200,
			[]string{"Acked 1 message", "soldier-1 looks stuck on the login form"}, []string{leadID + "<"}, func() string {
				if !acked(taskdir.Lead, leadKey) {
					return "the ack left the message unacked"
				}
				return ""
			}},
		{"acked message leaves the inbox, and shows under all", call{"GET", "/tasks/fix.login/inbox?all=1", nil, nil}, 200,
			[]string{"looks stuck", "pill-quiet\">acked<"}, []string{"name=\"id\" value=\"" + leadID + "\""}, nil},
		{"check route explains it and sends nothing", call{"POST", "/send", hx, url.Values{"to": {"fix.login/soldier-1"}, "text": {"merge main"}, "dry": {"1"}}}, 200,
			[]string{"Route to fix.login/soldier-1", "lead reaches every seat", "nothing was sent"}, nil, func() string {
				if n := len(outbox()); n != 0 {
					return "a dry run wrote the outbox"
				}
				return ""
			}},
		{"send to a seat lands in the lead's outbox addressed to it", call{"POST", "/send", hx, url.Values{"to": {"fix.login/soldier-1"}, "text": {"merge main first"}}}, 200,
			[]string{"Sent to fix.login/soldier-1", "lead reaches every seat"}, nil, func() string {
				o := outbox()
				if len(o) != 1 || !strings.Contains(o[0], "from: lead\nto: fix.login/soldier-1\n") || !strings.HasSuffix(o[0], "\n\nmerge main first") {
					return "outbox holds " + strings.Join(o, " | ")
				}
				return ""
			}},
		{"send to a name that is no seat is refused", call{"POST", "/send", hx, url.Values{"to": {"fix.login/nobody-1"}, "text": {"hi"}}}, 409,
			[]string{">Why<", "nobody-1 is not a seat of layout", ">Next step<", "munsu ls fix.login"}, nil, nil},
		{"send to a reader whose round has not opened is refused", call{"POST", "/send", hx, url.Values{"to": {"fix.login/reviewer-1.r1"}, "text": {"hi"}}}, 409,
			[]string{">Why<", "round 1, which has not opened", ">Next step<"}, nil, nil},
		{"steer to the root task's lead is refused", call{"POST", "/send", hx, url.Values{"to": {"fix.login/lead"}, "text": {"hi"}, "steer": {"1"}}}, 409,
			[]string{">Why<", "--steer rings a seat mid-turn", ">Next step<", "munsu send fix.login/lead TEXT"}, nil, nil},
		{"send over the 256 KiB cap is refused", call{"POST", "/send", hx, url.Values{"to": {"fix.login/soldier-1"}, "text": {big}}}, 409,
			[]string{">Why<", "over the 256 KiB cap", ">Next step<", "send its path"}, nil, nil},
		{"send of an empty text is refused", call{"POST", "/send", hx, url.Values{"to": {"fix.login/soldier-1"}, "text": {"  \n "}}}, 409,
			[]string{">Why<", "is empty", ">Next step<"}, nil, func() string {
				if n := len(outbox()); n != 1 {
					return "a refused send wrote the outbox"
				}
				return ""
			}},
		{"send to an unknown task is 404", call{"POST", "/send", hx, url.Values{"to": {"no.such/soldier-1"}, "text": {"hi"}}}, 404,
			[]string{"No such task"}, nil, nil},
		{"send without a seat is 400", call{"POST", "/send", hx, url.Values{"text": {"hi"}}}, 400, []string{"outcome-error"}, nil, nil},
		{"send as a page without htmx", call{"POST", "/send", same, url.Values{"to": {"fix.login/soldier-1"}, "text": {"second"}}}, 200,
			[]string{"<!doctype html>", "Sent to fix.login/soldier-1"}, nil, nil},
		{"a text the browser posts with CRLF is sent with LF", call{"POST", "/send", hx, url.Values{"to": {"fix.login/soldier-1"}, "text": {"line one\r\nline two\r\n"}}}, 200,
			[]string{"Sent to fix.login/soldier-1"}, nil, func() string {
				for _, m := range outbox() {
					if strings.HasSuffix(m, "\n\nline one\nline two\n") {
						return ""
					}
				}
				return "no outbox message holds the text with LF: " + strings.Join(outbox(), " | ")
			}},
	} {
		check(c)
	}
	if regexp.MustCompile("(?i)munsu hit an error|web: ").MatchString(r.logs.String()) {
		t.Errorf("logs: %s", r.logs.String())
	}

	// Internal faults: a task.yaml that does not parse, and an ack dir that is a file. Each is a 500
	// whose detail, which names paths in the home, only the log has.
	noErr(t, os.MkdirAll(r.h.Tasks("broken.one"), 0o700))
	noErr(t, os.WriteFile(filepath.Join(r.h.Tasks("broken.one"), "task.yaml"), []byte("id: [broken\n"), 0o600))
	_, err = tk.Post(taskdir.Lead, tk.NoticeKey(task.NoticeStuck, "soldier-1", 3), "stuck again", time.Now(), &last)
	noErr(t, err)
	stuckID := tk.UUID + ":lead:" + tk.NoticeKey(task.NoticeStuck, "soldier-1", 3).String()
	noErr(t, os.RemoveAll(tk.SeatDir(taskdir.Lead).Ack()))
	noErr(t, os.WriteFile(tk.SeatDir(taskdir.Lead).Ack(), nil, 0o600))
	home := []string{r.h.Root, "task.yaml", "does not parse"}
	for _, c := range []row{
		{"inbox of a task whose task.yaml does not parse is 500", call{"GET", "/tasks/broken.one/inbox", nil, nil}, 500,
			[]string{"did not finish", "munsu serve logs"}, home, nil},
		{"its refresh keeps polling", call{"GET", "/tasks/broken.one/inbox", map[string]string{"HX-Request": "true"}, nil}, 500,
			[]string{"id=\"inbox\"", "hx-trigger=\"every 5s", "did not finish"}, home, nil},
		{"send to it is 500", call{"POST", "/send", hx, url.Values{"to": {"broken.one/soldier-1"}, "text": {"hi"}}}, 500,
			[]string{"did not finish"}, home, nil},
		{"ack into an ack dir that is a file is 500", call{"POST", "/inbox/ack", hx, url.Values{"task": {"fix.login"}, "id": {stuckID}}}, 500,
			[]string{"did not finish"}, []string{r.h.Root, "not a directory"}, nil},
		{"the other task's inbox still reads", call{"GET", "/inbox", map[string]string{"HX-Request": "true"}, nil}, 200,
			[]string{"stuck again"}, nil, nil},
	} {
		check(c)
	}
	for _, w := range []string{"broken.one", "does not parse", "ack " + stuckID} {
		if !strings.Contains(r.logs.String(), w) {
			t.Errorf("the log lacks %q: %s", w, r.logs.String())
		}
	}

	before := len(outbox())
	cross := map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}
	for _, in := range []call{
		{"POST", "/send", cross, url.Values{"to": {"fix.login/soldier-1"}, "text": {"x"}}},
		{"POST", "/inbox/ack", cross, url.Values{"id": {leadID}}},
	} {
		if res, _ := do(t, browser, r.srv, in); res.StatusCode != 403 {
			t.Errorf("cross-origin %s: %d, want 403", in.path, res.StatusCode)
		}
	}
	if len(outbox()) != before {
		t.Error("a cross-origin send wrote the outbox")
	}
}
