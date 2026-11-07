package notify

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/plugin/hook"
	"github.com/minhtri2710/munsu/internal/store"
)

type fake struct {
	argv     [][]string
	reqs     []*http.Request
	body     []string
	reply    int
	fail     error
	redirect string
	hang     bool
}

var prodRun = run

func (f *fake) RoundTrip(r *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(r.Body)
	f.reqs, f.body = append(f.reqs, r), append(f.body, string(b))
	if f.hang {
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-time.After(10 * time.Second):
		}
	}
	if f.fail != nil {
		return nil, f.fail
	}
	if f.redirect != "" && r.URL.Scheme == "https" {
		return &http.Response{StatusCode: 307, Status: "307 Temporary Redirect", Header: http.Header{"Location": {f.redirect}}, Body: io.NopCloser(strings.NewReader(""))}, nil
	}
	return &http.Response{StatusCode: f.reply, Status: http.StatusText(f.reply), Body: io.NopCloser(strings.NewReader(""))}, nil
}

// setup fakes the desktop argv as the title, body and sound notify passes, refused when tool is
// unset.
func setup(t *testing.T, tool bool) *fake {
	f := &fake{reply: 200}
	a, r, c, d := desktopArgv, run, client, deadline
	t.Cleanup(func() { desktopArgv, run, client, deadline = a, r, c, d })
	prod := *client
	prod.Transport = f
	client = &prod
	desktopArgv = func(title, body string, sound bool) ([]string, error) {
		argv := []string{"desktop", title, body, strconv.FormatBool(sound)}
		if !tool {
			return argv, errors.New("no desktop tool")
		}
		return argv, nil
	}
	run = func(_ context.Context, argv ...string) error { f.argv = append(f.argv, argv); return nil }
	t.Setenv("HOME", t.TempDir())
	return f
}

// secrets is notify's secrets dir in the test's home, and elem under it.
func secrets(elem ...string) string {
	h, _ := store.Open(os.Environ())
	return h.Secrets(append([]string{"notify"}, elem...)...)
}

func token(t *testing.T, tok string, mode os.FileMode) {
	dir := secrets()
	os.MkdirAll(dir, 0o700)
	if err := os.WriteFile(filepath.Join(dir, "ntfy-token"), []byte(tok), mode); err != nil {
		t.Fatal(err)
	}
	os.Chmod(filepath.Join(dir, "ntfy-token"), mode)
}

// linkToken makes ntfy-token a symbolic link to an owner-only regular token file.
func linkToken(t *testing.T, tok string) {
	dir := secrets()
	os.MkdirAll(dir, 0o700)
	real := filepath.Join(os.Getenv("HOME"), "real-token")
	if err := os.WriteFile(real, []byte(tok), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(dir, "ntfy-token")); err != nil {
		t.Fatal(err)
	}
}

// A token refusal keeps its cause for errors.Is.
func TestTokenRefusalUnwraps(t *testing.T) {
	setup(t, true)
	linkToken(t, "tk")
	if _, err := ntfy("https://n.example/t", "t", "b", false); !errors.Is(err, store.ErrNotRegular) {
		t.Fatalf("err %v is not store.ErrNotRegular", err)
	}
}

const marker = "SEAT-MARKER-7f3a"

func runHook(t *testing.T, h hook.Hook, config string) (string, error) {
	return about(t, h, "exit", "soldier-1", config)
}

// about runs hook h for a notice of kind about seat of task t1 in project p.
func about(t *testing.T, h hook.Hook, kind, seat, config string) (string, error) {
	var out strings.Builder
	in := `{"v":1,"hook":"` + h.String() + `","context":{"task":"t1","project":"p","seat":"` + seat + `","kind":"` + kind + `","key":"exit_t1_soldier-1_1","seat_text":"\" & (do shell script \"touch /tmp/x\") & \" $(touch /tmp/y) ` + marker + `"},"config":` + config + `}`
	err := Main(h, strings.NewReader(in), &out)
	return strings.TrimSpace(out.String()), err
}

// The desktop shows only ids, and a desktop-only config sends no ntfy request.
func TestDesktop(t *testing.T) {
	f := setup(t, true)
	if out, err := runHook(t, hook.Notice, `{"desktop":true}`); err != nil || out != `{"ok":true}` {
		t.Fatalf("%q %v", out, err)
	}
	want := []string{"desktop", "p · t1/soldier-1", "notice exit_t1_soldier-1_1; run munsu inbox", "false"}
	if len(f.argv) != 1 || !slices.Equal(f.argv[0], want) || len(f.reqs) != 0 {
		t.Fatalf("argv %q reqs %d", f.argv, len(f.reqs))
	}
}

// ntfy gets the same ids as the desktop; the notice text never leaves the machine.
func TestNtfy(t *testing.T) {
	f := setup(t, true)
	token(t, "tk_secret\n", 0o600)
	if out, err := runHook(t, hook.Notice, `{"ntfy":"https://ntfy.example/topic"}`); err != nil || out != `{"ok":true}` {
		t.Fatalf("%q %v", out, err)
	}
	r := f.reqs[0]
	if r.Method != "POST" || r.URL.String() != "https://ntfy.example/topic" || r.Header.Get("Title") != "p · t1/soldier-1" ||
		r.Header.Get("Authorization") != "Bearer tk_secret" || f.body[0] != "notice exit_t1_soldier-1_1; run munsu inbox" || len(f.argv) != 0 {
		t.Fatalf("%s %s %v body %q, argv %q", r.Method, r.URL, r.Header, f.body[0], f.argv)
	}
	for k, v := range r.Header {
		if strings.Contains(strings.Join(v, " "), marker) {
			t.Fatalf("header %s carries the notice text", k)
		}
	}
	if strings.Contains(f.body[0], marker) {
		t.Fatal("the request body carries the notice text")
	}
	f.reply = 403
	if out, err := runHook(t, hook.Notice, `{"ntfy":"https://ntfy.example/topic"}`); err == nil || out != "" || !strings.Contains(err.Error(), "ntfy answered Forbidden") {
		t.Fatalf("a refused push: %q %v", out, err)
	}
	f.fail = errors.New("connection refused")
	out, err := runHook(t, hook.Notice, `{"ntfy":"https://ntfy.example/topic"}`)
	if err == nil || out != "" || strings.Contains(err.Error(), "topic") || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("a failed push: %q %v", out, err)
	}
}

// Only a notice the Human alone can clear makes a sound, on every channel; a notice with no
// seat names its task.
func TestSound(t *testing.T) {
	for _, tc := range []struct {
		name, kind, seat, title, priority string
		sound                             bool
	}{
		{"attention sounds", "attention", "soldier-1", "p · t1/soldier-1", "high", true},
		{"held sounds", "held", "soldier-1", "p · t1/soldier-1", "high", true},
		{"exit is silent", "exit", "soldier-1", "p · t1/soldier-1", "low", false},
		{"answered is silent", "answered", "soldier-1", "p · t1/soldier-1", "low", false},
		{"decide is silent and names the task", "decide", "", "p · t1", "low", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, true)
			if out, err := about(t, hook.Notice, tc.kind, tc.seat, `{"desktop":true,"ntfy":"https://ntfy.example/topic"}`); err != nil || out != `{"ok":true}` {
				t.Fatalf("%q %v", out, err)
			}
			want := []string{"desktop", tc.title, "notice exit_t1_soldier-1_1; run munsu inbox", strconv.FormatBool(tc.sound)}
			if len(f.argv) != 1 || !slices.Equal(f.argv[0], want) || f.reqs[0].Header.Get("Priority") != tc.priority || f.reqs[0].Header.Get("Title") != tc.title {
				t.Fatalf("argv %q priority %q title %q", f.argv, f.reqs[0].Header.Get("Priority"), f.reqs[0].Header.Get("Title"))
			}
		})
	}
}

// mute sends nothing on any channel, and doctor says so.
func TestMute(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		sent         bool
	}{
		{"muted sends nothing", `{"desktop":true,"ntfy":"https://n.example/t","mute":true}`, false},
		{"unmuted sends", `{"desktop":true,"ntfy":"https://n.example/t","mute":false}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, true)
			if out, err := about(t, hook.Notice, "attention", "soldier-1", tc.config); err != nil || out != `{"ok":true}` {
				t.Fatalf("%q %v", out, err)
			}
			if (len(f.argv) == 1 && len(f.reqs) == 1) != tc.sent || !tc.sent && (len(f.argv) != 0 || len(f.reqs) != 0) {
				t.Fatalf("argv %q reqs %d", f.argv, len(f.reqs))
			}
			out, err := runHook(t, hook.Doctor, tc.config)
			if err != nil || strings.Contains(out, "muted: notices send nothing") == tc.sent {
				t.Fatalf("doctor %q %v", out, err)
			}
		})
	}
}

// A notice refuses what doctor refuses, before anything is sent, and never follows a
// redirect, so the token never reaches an http URL.
func TestNoticeRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, config, redirect, refuse, tok string
		noTool, link                        bool
		mode                                os.FileMode
	}{
		{name: "https redirect to http refused", redirect: "http://ntfy.example/topic", refuse: "ntfy answered 307 Temporary Redirect"},
		{name: "https 200 with an owner-only regular token allowed"},
		{name: "missing desktop tool refused", config: `{"desktop":true,"ntfy":"https://ntfy.example/topic"}`, noTool: true, refuse: "no desktop tool"},
		{name: "desktop tool found allowed", config: `{"desktop":true,"ntfy":"https://ntfy.example/topic"}`},
		{name: "group-readable token refused", mode: 0o640, refuse: "is mode 0640; run chmod 600"},
		{name: "symlinked token refused", link: true, refuse: "ntfy-token is a symbolic link, not a regular file"},
		{name: "token over 4096 bytes refused", tok: strings.Repeat("t", 4097), refuse: "ntfy-token is over 4096 bytes; put only the token in it"},
		{name: "token of 4096 bytes allowed", tok: strings.Repeat("t", 4096)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, !tc.noTool)
			f.redirect = tc.redirect
			if tc.link {
				linkToken(t, "tk_secret")
			} else {
				token(t, cmp.Or(tc.tok, "tk_secret"), cmp.Or(tc.mode, 0o600))
			}
			out, err := runHook(t, hook.Notice, cmp.Or(tc.config, `{"ntfy":"https://ntfy.example/topic"}`))
			for _, r := range f.reqs {
				if r.URL.Scheme != "https" {
					t.Fatalf("a request went to %s with Authorization %q", r.URL, r.Header.Get("Authorization"))
				}
			}
			if tc.refuse == "" && (err != nil || out != `{"ok":true}`) || tc.refuse != "" && (err == nil || out != "" || !strings.Contains(err.Error(), tc.refuse)) {
				t.Fatalf("out %q err %v, want %q", out, err, tc.refuse)
			}
			if tc.refuse != "" && tc.redirect == "" && (len(f.argv) != 0 || len(f.reqs) != 0) {
				t.Fatalf("a refused notice ran %q and sent %d requests", f.argv, len(f.reqs))
			}
		})
	}
}

// A notice ends by its deadline when the desktop tool or the ntfy server hangs.
func TestNoticeDeadline(t *testing.T) {
	for _, tc := range []struct {
		name, config string
	}{
		{"hung desktop tool ends", `{"desktop":true}`},
		{"hung ntfy server ends", `{"ntfy":"https://ntfy.example/topic"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, true)
			deadline = 100 * time.Millisecond
			run = func(ctx context.Context, _ ...string) error { return prodRun(ctx, "sleep", "30") }
			f.hang = true
			start := time.Now()
			out, err := runHook(t, hook.Notice, tc.config)
			if err == nil || out != "" || time.Since(start) > 5*time.Second {
				t.Fatalf("out %q err %v after %s", out, err, time.Since(start))
			}
		})
	}
}

// fix is the next step of a refusal whose fix is the config.
const fix = "; set projects.<project>.plugin_keys.notify in ~/.munsu/config.yaml, then run munsu plugin doctor notify"

// doctor checks locally: it never runs the desktop tool and never sends a request, and each
// refusal carries exactly one next step.
func TestDoctorRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, config, tok string
		mode              os.FileMode
		tool, link, fifo  bool
		refuse            string
	}{
		{name: "no channel refused", config: `{}`, refuse: "notify sets neither desktop: true nor ntfy: <topic URL>" + fix},
		{name: "desktop allowed", config: `{"desktop":true}`, tool: true},
		{name: "missing desktop tool refused", config: `{"desktop":true}`, refuse: "no desktop tool" + fix},
		{name: "token over http refused", config: `{"ntfy":"http://n.example/t"}`, tok: "tk", refuse: "ntfy sends the token only to an https topic URL" + fix},
		{name: "owner-only regular token over https allowed", config: `{"ntfy":"https://n.example/t"}`, tok: "tk"},
		{name: "non-http URL refused", config: `{"ntfy":"file:///etc/passwd"}`, refuse: "ntfy is not an http or https topic URL" + fix},
		{name: "http URL without token allowed", config: `{"ntfy":"http://n.example/t"}`},
		{name: "group-readable token refused", config: `{"ntfy":"https://n.example/t"}`, tok: "tk", mode: 0o640, refuse: "{tok} is mode 0640; run chmod 600 {tok}"},
		{name: "unreadable token refused", config: `{"ntfy":"https://n.example/t"}`, tok: "tk", mode: 0o200, refuse: "open {tok}: permission denied; make it a regular file readable only by you"},
		{name: "symlinked token refused", config: `{"ntfy":"https://n.example/t"}`, tok: "tk", link: true, refuse: "{tok} is a symbolic link, not a regular file; replace it with a regular file"},
		{name: "fifo token refused", config: `{"ntfy":"https://n.example/t"}`, fifo: true, refuse: "{tok} is not a regular file; replace it with a regular file"},
		{name: "token over 4096 bytes refused", config: `{"ntfy":"https://n.example/t"}`, tok: strings.Repeat("t", 4097), refuse: "{tok} is over 4096 bytes; put only the token in it"},
		{name: "token of 4096 bytes allowed", config: `{"ntfy":"https://n.example/t"}`, tok: strings.Repeat("t", 4096)},
		{name: "each failed channel names its own next step", config: `{"desktop":true,"ntfy":"https://n.example/t"}`, tok: "tk", mode: 0o640,
			refuse: "no desktop tool" + fix + "\n{tok} is mode 0640; run chmod 600 {tok}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, tc.tool)
			if tc.link {
				linkToken(t, tc.tok)
			} else if tc.fifo {
				dir := secrets()
				os.MkdirAll(dir, 0o700)
				if err := syscall.Mkfifo(filepath.Join(dir, "ntfy-token"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else if tc.tok != "" {
				token(t, tc.tok, cmp.Or(tc.mode, 0o600))
			}
			out, err := runHook(t, hook.Doctor, tc.config)
			want := `{"checks":["each configured channel is usable; nothing was sent"],"ok":true}`
			if tc.refuse != "" {
				b, _ := json.Marshal(map[string]string{"refuse": strings.ReplaceAll(tc.refuse, "{tok}", secrets("ntfy-token"))})
				want = string(b)
			}
			if err != nil || out != want {
				t.Fatalf("out %q err %v, want %q", out, err, want)
			}
			if len(f.argv) != 0 || len(f.reqs) != 0 {
				t.Fatalf("doctor ran %q and sent %d requests", f.argv, len(f.reqs))
			}
		})
	}
}
