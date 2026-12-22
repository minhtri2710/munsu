package web

import (
	"errors"
	"html"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
)

// TestSearchPage: the page needs a session, shows a hit escaped with a link to its run, never
// searches conversations however it is asked, logs nothing of a search, pages on, and serves
// only a few searches at once.
func TestSearchPage(t *testing.T) {
	h := store.Home{Root: t.TempDir()}
	ly, _, err := layout.Source("solo", h.Layouts())
	noErr(t, err)
	d := taskdir.Dir(h.Tasks("fix.login"))
	noErr(t, os.MkdirAll(string(d), 0o700))
	noErr(t, store.WriteYAML(d.TaskYAML(), task.Task{ID: "fix.login", UUID: "00000000-0000-4000-8000-000000000001", Project: "app", Host: "tmux"}))
	noErr(t, os.WriteFile(d.LayoutYAML(), ly, 0o600))
	put := func(rel, body string) {
		p := filepath.Join(string(d), rel)
		noErr(t, errors.Join(os.MkdirAll(filepath.Dir(p), 0o700), os.WriteFile(p, []byte(body), 0o600)))
	}
	put("seats/lead/inbox/11111111-1111-4111-8111-111111111111", "from: fix.login/soldier-1\nto: fix.login/lead\n\nzebra <script>alert(1)</script>\n")
	put("seats/lead/inbox/silent_fix.login_u_soldier-1_1", "from: munsu\nto: fix.login/lead\n\nquiet"+task.ScreenFrame+"zebra onscreen\n")
	put("seats/soldier-1/transcript", "zebra transcript\n")
	put("brief.md", strings.Repeat("many lines\n", task.SearchLimit+1))

	// hold, once set, keeps each search's read open until released.
	var mu sync.Mutex
	var hold chan struct{}
	held := make(chan struct{}, searchSlots)
	logs := &strings.Builder{}
	handler, err := New(Config{Home: h, Log: log.New(logs, "", 0), Auth: func(s string) bool { return s == token }, Load: func() (task.Env, error) {
		mu.Lock()
		c := hold
		mu.Unlock()
		if c != nil {
			held <- struct{}{}
			<-c
		}
		return task.Env{}, errors.New("unused")
	}})
	noErr(t, err)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	bearer := map[string]string{"Authorization": "Bearer " + token}

	for _, c := range []struct {
		name, path string
		header     map[string]string
		code       int
		want, not  []string
	}{
		{"no session goes to sign-in", "/search?q=zebra", map[string]string{"Sec-Fetch-Mode": "navigate"}, 303, nil, []string{"zebra"}},
		{"an empty query is the form alone", "/search?q=", bearer, 200, []string{`action="/search"`, "munsu search --conversations"}, []string{"search-h"}},
		{"a hit, escaped, linking to its run", "/search?q=zebra", bearer, 200,
			[]string{"zebra &lt;script&gt;", `href="/tasks/fix.login?uuid=00000000-0000-4000-8000-000000000001"`, "soldier-1"}, []string{"<script>alert", "zebra transcript", "zebra onscreen", "Older results"}},
		{"a transcript is not searched", "/search?q=zebra+transcript", bearer, 200, []string{"No hit."}, []string{"data-hit"}},
		{"nor a notice's screen", "/search?q=zebra+onscreen", bearer, 200, []string{"No hit."}, []string{"data-hit"}},
		{"the notice before its screen is", "/search?q=quiet&kind=mail", bearer, 200, []string{`data-hit="mail"`}, nil},
		{"kind mail", "/search?q=zebra&kind=mail", bearer, 200, []string{`data-hit="mail"`}, nil},
		{"kind conversation", "/search?q=zebra&kind=conversation", bearer, 400, []string{"never searched here", "munsu search --conversations"}, []string{"data-hit"}},
		{"asking for conversations", "/search?q=zebra&conversations=1", bearer, 400, []string{"never searched here"}, []string{"data-hit"}},
		{"an unknown kind", "/search?q=zebra&kind=mails", bearer, 400, []string{"not a search kind"}, nil},
		{"a query too short", "/search?q=z", bearer, 400, []string{"2 to 200 bytes", "one word or phrase"}, nil},
		{"the shortest query", "/search?q=ze", bearer, 200, []string{"data-hit"}, nil},
		{"a cursor munsu did not give", "/search?q=zebra&after=nonsense", bearer, 400, []string{"search again without it"}, nil},
		{"a full page links on", "/search?q=many+lines&project=app", bearer, 200, []string{"Older results"}, nil},
	} {
		res, body := do(t, client(t), srv.URL, call{"GET", c.path, c.header, nil})
		if res.StatusCode != c.code {
			t.Errorf("%s: %d\n%s", c.name, res.StatusCode, body)
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(body, w) {
				t.Errorf("%s: no %q in\n%s", c.name, w, body)
			}
		}
		for _, w := range c.not {
			if strings.Contains(body, w) {
				t.Errorf("%s: %q in\n%s", c.name, w, body)
			}
		}
	}

	_, body := do(t, client(t), srv.URL, call{"GET", "/search?q=many+lines", bearer, nil})
	older := regexp.MustCompile(`href="(/search\?after=[^"]+)"`).FindStringSubmatch(body)
	if older == nil {
		t.Fatalf("no older link in\n%s", body)
	}
	if res, body := do(t, client(t), srv.URL, call{"GET", html.UnescapeString(older[1]), bearer, nil}); res.StatusCode != 200 || strings.Count(body, "data-hit=") != 1 {
		t.Errorf("older page %d:\n%s", res.StatusCode, body)
	}
	if strings.Contains(logs.String(), "zebra") || strings.Contains(logs.String(), "many") {
		t.Errorf("the log holds a search: %s", logs)
	}

	mu.Lock()
	hold = make(chan struct{})
	release := hold
	mu.Unlock()
	var wg sync.WaitGroup
	get := func(q string) (int, string) {
		req, err := http.NewRequest("GET", srv.URL+"/search?q="+url.QueryEscape(q), nil)
		if err != nil {
			return 0, err.Error()
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	for range searchSlots {
		wg.Go(func() {
			if code, body := get("zebra"); code != 200 {
				t.Errorf("a held search: %d %s", code, body)
			}
		})
	}
	for range searchSlots {
		<-held
	}
	if code, body := get("zebra"); code != 503 || !strings.Contains(body, "wait for one to finish") {
		t.Errorf("one search too many: %d %s", code, body)
	}
	mu.Lock()
	hold = nil
	mu.Unlock()
	close(release)
	wg.Wait()
	if code, body := get("zebra"); code != 200 {
		t.Errorf("a search after the others ended: %d %s", code, body)
	}
}
