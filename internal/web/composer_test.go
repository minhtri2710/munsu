package web

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/worktree"
)

// The composer's files and messages: an upload is kept private in the task's dir under a name of
// munsu's own and its path reaches the seat; a send is bound to one run, one seat and the sign-in
// that uploaded, and uses each upload once. Each refusal has the valid case beside it.
func TestComposer(t *testing.T) {
	r := newActionRig(t)
	browser, other := client(t), client(t)
	same := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin"}
	for _, c := range []*http.Client{browser, other} {
		if res, _ := do(t, c, r.srv, call{"POST", "/login", same, url.Values{"token": {token}}}); res.StatusCode != 303 {
			t.Fatalf("sign-in: %d", res.StatusCode)
		}
	}
	hx := map[string]string{"Origin": r.srv, "Sec-Fetch-Site": "same-origin", "HX-Request": "true"}
	if res, body := do(t, browser, r.srv, call{"POST", "/tasks", hx, url.Values{"id": {"com.t"}, "project": {"app"}, "brief": {"b"}, "harness": {"fake"}}}); res.StatusCode != 201 {
		t.Fatalf("start: %d %s", res.StatusCode, body)
	}
	tk, err := task.Load(task.Env{Home: r.h, Sys: task.OS()}, "com.t")
	noErr(t, err)
	base := "/tasks/com.t/seats/soldier-1/"
	dir := filepath.Join(string(tk.Dir()), "attachments")

	post := func(c *http.Client, path, body string, h map[string]string) (int, string) {
		t.Helper()
		req, err := http.NewRequest("POST", r.srv+path, strings.NewReader(body))
		noErr(t, err)
		req.Header.Set("Origin", r.srv)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		for k, v := range h {
			req.Header.Set(k, v)
		}
		res, err := c.Do(req)
		noErr(t, err)
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		noErr(t, err)
		return res.StatusCode, string(b)
	}
	attach := func(name, run, body string) (int, string, string) {
		t.Helper()
		code, out := post(browser, base+"attachments", body, map[string]string{"X-Munsu-Name": url.PathEscape(name), "X-Munsu-Run": run})
		var v struct{ Name, Label string }
		noErr(t, json.Unmarshal([]byte(out), &v))
		if code != 200 {
			return code, "", out
		}
		return code, v.Name, v.Label
	}
	send := func(c *http.Client, to, run, text string, names ...string) (int, string) {
		t.Helper()
		form := url.Values{"to": {to}, "text": {text}, "attachment": names}
		if run != "" {
			form.Set("uuid", run)
		}
		res, body := do(t, c, r.srv, call{"POST", "/send", hx, form})
		return res.StatusCode, body
	}
	outbox := func() []string {
		t.Helper()
		var out []string
		noErr(t, filepath.WalkDir(tk.SeatDir("lead").Outbox(), func(p string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil || d.IsDir() {
				return err
			}
			b, err := os.ReadFile(p)
			out = append(out, string(b))
			return err
		}))
		return out
	}

	// Uploads.
	for _, run := range []string{"", "0000"} {
		if code, _, body := attach("a.png", run, "x"); code != 409 {
			t.Fatalf("upload for run %q: %d %s", run, code, body)
		}
	}
	code, name, label := attach("../../sh ot.PNG", tk.UUID, "pixels")
	if code != 200 || label != "sh ot.PNG" || !regexp.MustCompile(`^[a-z2-7]{26}\.png$`).MatchString(name) {
		t.Fatalf("upload: %d %q %q", code, name, label)
	}
	for p, mode := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, "new-"+name): 0o600} {
		fi, err := os.Lstat(p)
		noErr(t, err)
		if fi.Mode().Perm() != mode {
			t.Errorf("%s has mode %v", p, fi.Mode())
		}
	}
	whole := strings.Repeat("a", task.AttachmentMax)
	if code, _, body := attach("big", tk.UUID, whole+"a"); code != 413 {
		t.Fatalf("upload over the cap: %d %s", code, body)
	}
	code, big, _ := attach("big", tk.UUID, whole)
	if code != 200 {
		t.Fatalf("upload at the cap: %d", code)
	}
	if left, err := filepath.Glob(filepath.Join(dir, "part-*")); err != nil || len(left) != 0 {
		t.Fatalf("partial uploads left: %v %v", left, err)
	}

	if _, err := task.SaveAttachment(task.Env{Home: r.h, Sys: task.OS()}, "com.t", "soldier-1", tk.UUID, "cut", io.MultiReader(strings.NewReader("half"), iotest.ErrReader(io.ErrUnexpectedEOF))); err == nil {
		t.Fatal("an upload that did not arrive whole was kept")
	}
	if left, err := filepath.Glob(filepath.Join(dir, "*cut*")); err != nil || len(left) != 0 {
		t.Fatalf("a broken upload left %v %v", left, err)
	}
	if ents, err := os.ReadDir(dir); err != nil || len(ents) != 2 {
		t.Fatalf("after a broken upload: %v %v", ents, err)
	}

	// Sends.
	const to = "com.t/soldier-1"
	for _, tc := range []struct {
		why     string
		c       *http.Client
		to, run string
		names   []string
	}{
		{"no run", browser, to, "", []string{name}},
		{"another run", browser, to, "0000", []string{name}},
		{"another sign-in", other, to, tk.UUID, []string{name}},
		{"another seat", browser, "com.t/reviewer-1", tk.UUID, []string{name}},
		{"a name never uploaded", browser, to, tk.UUID, []string{name, "../task.yaml"}},
		{"too many files", browser, to, tk.UUID, slices.Repeat([]string{name}, task.AttachmentsPerSend+1)},
	} {
		if code, body := send(tc.c, tc.to, tc.run, "look", tc.names...); code != 409 {
			t.Errorf("%s: %d %s", tc.why, code, body)
		}
	}
	// What a seat does to an unsent file, which a send must not follow or pass on.
	code, swapped, _ := attach("s.txt", tk.UUID, "mine")
	noErr(t, os.Remove(filepath.Join(dir, "new-"+swapped)))
	noErr(t, os.Symlink(tk.Dir().TaskYAML(), filepath.Join(dir, "new-"+swapped)))
	if code != 200 {
		t.Fatal(code)
	}
	code, edited, _ := attach("e.txt", tk.UUID, "mine")
	noErr(t, os.WriteFile(filepath.Join(dir, "new-"+edited), []byte("hers"), 0o600))
	if code != 200 {
		t.Fatal(code)
	}
	for _, n := range []string{swapped, edited} {
		if code, body := send(browser, to, tk.UUID, "look", name, n); code != 409 {
			t.Errorf("a changed file: %d %s", code, body)
		}
	}
	if got := outbox(); len(got) != 0 {
		t.Fatalf("a refused send wrote %q", got)
	}
	if code, body := send(browser, to, tk.UUID, "look", name, big); code != 200 {
		t.Fatalf("send: %d %s", code, body)
	}
	mail := outbox()
	path := filepath.Join(dir, name)
	if len(mail) != 1 || !strings.Contains(mail[0], "look\n\nAttached files:\n- "+path+" (sh ot.PNG)\n") {
		t.Fatalf("mail: %q", mail)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "pixels" {
		t.Fatalf("the seat cannot read %s: %q %v", path, b, err)
	}
	if code, body := send(browser, to, tk.UUID, "again", name); code != 409 {
		t.Errorf("a second use of an upload: %d %s", code, body)
	}
	if code, body := send(browser, to, "", "plain"); code != 200 {
		t.Errorf("send without a run or a file: %d %s", code, body)
	}

	// The per-task limit counts unsent uploads, and drops abandoned ones.
	for i := range task.AttachmentsPerTask {
		p := filepath.Join(dir, "new-old"+strconv.Itoa(i))
		noErr(t, os.WriteFile(p, []byte("x"), 0o600))
	}
	if code, _, body := attach("n.txt", tk.UUID, "x"); code != 413 {
		t.Fatalf("upload over the count: %d %s", code, body)
	}
	long := time.Now().Add(-2 * time.Hour)
	for i := range task.AttachmentsPerTask {
		noErr(t, os.Chtimes(filepath.Join(dir, "new-old"+strconv.Itoa(i)), long, long))
	}
	if code, _, body := attach("n.txt", tk.UUID, "x"); code != 200 {
		t.Fatalf("upload after the abandoned ones went: %d %s", code, body)
	}

	// @: the files git tracks in the seat's own tree, and the task's other seats.
	seated, err := tk.SeatDir("soldier-1").Seat()
	noErr(t, err)
	noErr(t, os.WriteFile(filepath.Join(seated.Tree.Path, " lead.txt"), nil, 0o600))
	git(t, seated.Tree.Path, "add", " lead.txt")
	files := func(run, q string) (int, string) {
		t.Helper()
		in, err := json.Marshal(map[string]string{"uuid": run, "q": q})
		noErr(t, err)
		return post(browser, base+"files", string(in), map[string]string{"Content-Type": "application/json"})
	}
	if code, body := files("0000", ""); code != 409 {
		t.Errorf("files of another run: %d %s", code, body)
	}
	// A record that claims the seat works in the primary names no other repository.
	unrelated := t.TempDir()
	git(t, unrelated, "init", "-q")
	noErr(t, os.WriteFile(filepath.Join(unrelated, "private"), nil, 0o600))
	git(t, unrelated, "add", "private")
	claimed := *seated
	claimed.Provider, claimed.Tree.Path = worktree.Direct, unrelated
	noErr(t, store.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), claimed))
	if code, body := files(tk.UUID, "private"); code != 200 || !strings.Contains(body, `"files":[]`) || !strings.Contains(body, "is not the primary") {
		t.Errorf("a claimed primary: %d %s", code, body)
	}
	noErr(t, store.WriteYAML(tk.SeatDir("soldier-1").SeatYAML(), *seated))
	for q, want := range map[string]string{"read": `"files":["README"]`, "lead": `"files":[" lead.txt"]`, "..": `"files":[]`, "/etc": `"files":[]`, "reviewer": `"seats":[]`} {
		if code, body := files(tk.UUID, q); code != 200 || !strings.Contains(body, want) {
			t.Errorf("files %q: %d %s", q, code, body)
		}
	}
}
