package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/task"
)

func TestSearch(t *testing.T) {
	for _, c := range []struct {
		name   string
		args   []string
		tty    bool
		inSeat bool
		code   int
		want   []string
	}{
		{"the lead", []string{"search", "LOGIN"}, false, false, 0, []string{`"task": "fix.login"`, `"uuid": "u1"`, `"project": "app"`, `"live": true`, `"kind": "brief"`, `"excerpt": "fix the login"`}},
		{"a seat", []string{"search", "LOGIN"}, false, true, 1, []string{"only the lead can search"}},
		{"text", []string{"search", "looks good", "--kind", "review,handin"}, true, false, 0, []string{"fix.login", "live", "review", "reviewer-1.r1", "looks good", "No more hits."}},
		{"no hit", []string{"search", "nowhere at all"}, true, false, 0, []string{"No hit."}},
		{"conversation kind without the flag", []string{"search", "started", "--kind", "conversation"}, false, false, 1, []string{"--conversations"}},
		{"conversation kind with the flag", []string{"search", "started", "--kind", "conversation", "--conversations"}, false, false, 0, []string{`"kind": "conversation"`, `"excerpt": "started"`, `"notes"`}},
		{"a limit of none", []string{"search", "login", "--limit", "0"}, false, false, 1, []string{"--limit takes 1 to 200"}},
		{"a limit of one", []string{"search", "login", "--limit", "1"}, false, false, 0, []string{`"hits"`}},
		{"an empty cursor", []string{"search", "login", "--after", ""}, false, false, 1, []string{"search again without it"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.tty)
			r.a.width = 160
			r.fixture(t)
			if c.inSeat {
				seat(t, r)
			}
			code := r.run(c.args...)
			out := r.out.String() + r.err.String()
			if code != c.code {
				t.Fatalf("exit %d, want %d: %s", code, c.code, out)
			}
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Errorf("no %q in:\n%s", w, out)
				}
			}
			if !c.tty && c.code == 0 && !json.Valid(r.out.Bytes()) {
				t.Errorf("not JSON: %s", out)
			}
		})
	}
	t.Run("going on", func(t *testing.T) {
		r := newRig(t, true)
		r.a.width = 160
		r.fixture(t)
		// "Remember" heads two bodies, so a page of one hit leaves more.
		if code := r.run("search", "## Remember", "--task", "fix.login", "--limit", "1"); code != 0 {
			t.Fatal(r.err.String())
		}
		_, again, _ := strings.Cut(r.out.String(), "go on with:")
		f := strings.Fields(again)
		if len(f) != 10 || strings.Join(f[:7], " ") != "munsu search --task fix.login --limit 1 --after" || strings.Join(f[8:], " ") != "'## Remember'" {
			t.Fatalf("next command %q", again)
		}
		r.a.tty = false
		var first, next task.SearchPage
		if code := r.run("search", "## Remember", "--task", "fix.login", "--limit", "1"); code != 0 || json.Unmarshal(r.out.Bytes(), &first) != nil {
			t.Fatal(r.err.String())
		}
		if code := r.run("search", "--task", "fix.login", "--limit", "1", "--after", f[7], "## Remember"); code != 0 || json.Unmarshal(r.out.Bytes(), &next) != nil {
			t.Fatal(r.err.String())
		}
		if len(first.Hits) != 1 || len(next.Hits) != 1 || first.Hits[0].Seat == next.Hits[0].Seat {
			t.Fatalf("pages %+v then %+v", first.Hits, next.Hits)
		}
	})
}

func TestSearchAgain(t *testing.T) {
	got := searchAgain(task.SearchQuery{Text: "-x it's", Project: "a b", Kinds: []string{"mail", "conversation"}, Conversations: true}, "abc")
	want := `munsu search --project 'a b' --kind mail,conversation --conversations --after abc -- '-x it'\''s'`
	if got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
