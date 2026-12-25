package cli

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/api"
	"github.com/minhtri2710/munsu/internal/device"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/minhtri2710/munsu/internal/watch"
)

type capStream struct {
	t *testing.T
	n int
}

func (c *capStream) Read(p []byte) (int, error) {
	if c.n > taskdir.MaxBody {
		c.t.Error("send read stdin past the cap and one byte")
		return 0, io.EOF
	}
	for i := range p {
		p[i] = 'x'
	}
	c.n += len(p)
	return len(p), nil
}

func TestSendStdin(t *testing.T) {
	for _, tc := range []struct {
		name    string
		in      func(t *testing.T) io.Reader
		refusal string
	}{
		{"stdin over the cap", func(t *testing.T) io.Reader { return &capStream{t: t} }, "the message is over the 256 KiB cap; shorten it, or write it to a file and send its path"},
		{"stdin at the cap", func(*testing.T) io.Reader { return strings.NewReader(strings.Repeat("x", taskdir.MaxBody)) }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			r.a.in = tc.in(t)
			code := r.run("send", "fix.login/soldier-1", "-")
			if tc.refusal == "" && code != 0 || tc.refusal != "" && (code != 1 || !strings.Contains(r.err.String(), tc.refusal)) {
				t.Errorf("exit %d, want refusal %q, got %s", code, tc.refusal, r.err.String())
			}
		})
	}
}

func TestWatchInSeat(t *testing.T) {
	const refusal = "munsu watch runs outside a seat; the home's watcher service runs it; ask the lead"
	for _, tc := range []struct {
		name, seat, refusal string
	}{
		{"watch once in a seat", "soldier-1", refusal},
		{"watch once from the lead", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			if tc.seat != "" {
				t.Setenv("MUNSU_TASK", "fix.login")
				t.Setenv("MUNSU_SEAT", tc.seat)
			} else {
				// A watcher that already runs keeps the lead's call from running a pass.
				r.watcher(t)
			}
			code := r.run("watch", "--once")
			if tc.refusal != "" && (code != 1 || !strings.Contains(r.err.String(), tc.refusal)) || tc.refusal == "" && code != 0 {
				t.Errorf("exit %d, want refusal %q, got %s", code, tc.refusal, r.err.String())
			}
			if ents, _ := os.ReadDir(r.h.Root); tc.seat != "" && len(ents) != 0 {
				t.Errorf("%s wrote %v", tc.name, ents)
			}
		})
	}
}

// TestServeSetup: each refusal of serve's flags, secrets and --lan setup exits 1 before it
// listens; a row whose want is "" is a nearest valid case, which listens.
func TestServeSetup(t *testing.T) {
	const secret = "test-secret-0000000000000000000000"
	defer func(f func() (string, error)) { advertise = f }(advertise)
	for _, c := range []struct {
		name, seat, token, webhookSecret string
		mode                             os.FileMode
		args                             []string
		want                             string
	}{
		{"seat", "soldier-1", secret, "", 0o600, nil, "outside a seat"},
		{"non-loopback", "", secret, "", 0o600, []string{"--listen", "0.0.0.0:7373"}, "literal loopback"},
		{"--listen without a port", "", secret, "", 0o600, []string{"--listen", "127.0.0.1"}, "--listen must be a literal address with a port"},
		{"--listen a name", "", secret, "", 0o600, []string{"--listen", "localhost:7373"}, "--listen must be a literal address with a port"},
		{"--listen a loopback address and port", "", secret, "", 0o600, []string{"--listen", "127.0.0.1:0"}, ""},
		{"--lan on every address with none to advertise", "", secret, "", 0o600, []string{"--lan", "--listen", "0.0.0.0:0"}, "--lan found no address to advertise…pass --lan-host"},
		{"--lan on one address with none to advertise", "", secret, "", 0o600, []string{"--lan", "--listen", "127.0.0.1:0"}, ""},
		{"--lan with a TLS dir others can read", "", secret, "", 0o600, []string{"--lan", "--listen", "127.0.0.1:0"}, "serve's TLS certificate in…private dir (mode 700)"},
		{"--lan with a private TLS dir", "", secret, "", 0o600, []string{"--lan", "--listen", "127.0.0.1:0"}, ""},
		{"LAN address without --lan", "", secret, "", 0o600, []string{"--listen", "192.168.1.20:7373"}, "only with --lan"},
		{"--lan-host without --lan", "", secret, "", 0o600, []string{"--lan-host", "192.168.1.20"}, "only with --lan"},
		{"--lan with a zoned --lan-host", "", secret, "", 0o600, []string{"--lan", "--listen", "127.0.0.1:0", "--lan-host", "fe80::1%en0"}, "without a zone"},
		{"--lan with an unspecified --lan-host", "", secret, "", 0o600, []string{"--lan", "--listen", "127.0.0.1:0", "--lan-host", "0.0.0.0"}, "specific IP"},
		{"secrets dir others can read", "", "", "", 0, []string{"--listen", "127.0.0.1:0"}, "private dir (mode 700)"},
		{"secrets dir a link to a private dir", "", "", "", 0, []string{"--listen", "127.0.0.1:0"}, "not a link"},
		{"webhook remote HTTP", "", secret, secret, 0o600, []string{"--webhook", "http://example.com"}, "use HTTPS"},
		{"symlinked token", "", "", "", 0, nil, "api-token"},
		{"missing token is made", "", "", "", 0, []string{"--listen", "127.0.0.1:0"}, ""},
		{"weak token", "", "weak", "", 0o600, nil, "32-128 URL-safe"},
		{"public token", "", secret, "", 0o644, nil, "chmod 600"},
		{"missing webhook secret", "", secret, "", 0o600, []string{"--webhook", "https://example.com"}, "webhook-secret"},
		{"same secret", "", secret, secret, 0o600, []string{"--webhook", "https://example.com"}, "must be different"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			t.Setenv("MUNSU_SEAT", c.seat)
			if c.token != "" {
				p := r.h.Secrets("api-token")
				write(t, p, []byte(c.token+"\n"))
				noErr(t, os.Chmod(p, c.mode))
			}
			if c.webhookSecret != "" {
				write(t, r.h.Secrets("webhook-secret"), []byte(c.webhookSecret))
			}
			if c.name == "symlinked token" {
				write(t, r.h.Secrets("real"), []byte(secret+"\n"))
				noErr(t, os.Chmod(r.h.Secrets("real"), 0o600))
				noErr(t, os.Symlink(r.h.Secrets("real"), r.h.Secrets("api-token")))
			}
			advertise = device.LANHost
			if strings.Contains(c.name, "none to advertise") {
				advertise = func() (string, error) { return "", errors.New("no interface") }
			}
			if strings.Contains(c.name, "TLS dir") {
				mode := map[bool]os.FileMode{true: 0o755, false: 0o700}[c.want != ""]
				noErr(t, os.MkdirAll(r.h.TLS(), mode))
				noErr(t, os.Chmod(r.h.TLS(), mode))
			}
			if c.name == "secrets dir others can read" {
				noErr(t, os.MkdirAll(r.h.Secrets(), 0o755))
				noErr(t, os.Chmod(r.h.Secrets(), 0o755))
			}
			if c.name == "secrets dir a link to a private dir" {
				real := filepath.Join(r.h.Root, "real-secrets")
				write(t, filepath.Join(real, "api-token"), []byte(secret+"\n"))
				noErr(t, os.Chmod(real, 0o700))
				noErr(t, os.Symlink(real, r.h.Secrets()))
			}
			if c.want == "" {
				_, errs, at, stop := startServe(t, r, c.args...)
				stop()
				if at == "" {
					t.Fatalf("serve %v did not listen", c.args)
				}
				if c.name == "missing token is made" {
					p := r.h.Secrets("api-token")
					info, err := os.Lstat(p)
					noErr(t, err)
					dir, err := os.Stat(r.h.Secrets())
					noErr(t, err)
					b, _ := os.ReadFile(p)
					if info.Mode().Perm() != 0o600 || dir.Mode().Perm() != 0o700 || !regexp.MustCompile(`^[0-9a-f]{64}\n$`).Match(b) ||
						!strings.Contains(errs.String(), p) || strings.Contains(errs.String(), strings.TrimSpace(string(b))) {
						t.Errorf("made token: file %v, dir %v, %q, log %q", info.Mode(), dir.Mode(), b, errs)
					}
					if _, err := os.Lstat(r.h.Secrets("webhook-secret")); err == nil {
						t.Error("serve made a webhook secret")
					}
				}
				return
			}
			code := r.run(append([]string{"serve"}, c.args...)...)
			got := r.err.String()
			if c.name == "symlinked token" {
				if b, _ := os.ReadFile(r.h.Secrets("real")); string(b) != secret+"\n" {
					t.Errorf("serve rewrote the token's target: %q", b)
				}
			}
			for _, tok := range strings.Split(c.want, "…") {
				i := strings.Index(got, tok)
				if code != 1 || i < 0 {
					t.Fatalf("exit %d, want %q in %s", code, c.want, r.err.String())
				}
				got = got[i+len(tok):]
			}
		})
	}
}

// A reload that fails keeps the credentials in use; one that loads takes over, while requests
// read them.
func TestServeReload(t *testing.T) {
	const old, next = "old-token-000000000000000000000000", "new-token-000000000000000000000000"
	r := newRig(t, false)
	var logs strings.Builder
	logger := log.New(&logs, "", 0)
	creds := api.NewCreds(api.Keys{Token: old, Secret: "old-secret-00000000000000000000000"})
	h := api.Handler(r.h, creds, func() (task.Env, error) { return task.Env{}, errors.New("unused") }, logger)
	health := func(token string) int {
		req := httptest.NewRequest("GET", "/v1/health", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	stop := make(chan struct{})
	reading := make(chan struct{})
	go func() {
		defer close(reading)
		for {
			select {
			case <-stop:
				return
			default:
				health(old)
			}
		}
	}()
	const mid, secret = "mid-token-000000000000000000000000", "new-secret-00000000000000000000000"
	keys := creds.Load()
	// dir is what secrets/ is: a private dir unless it names "open", "link" or "missing". A row
	// that refuses keeps keys, the credentials the last row that loaded left in use.
	for _, c := range []struct {
		name, dir, token, secret string
		mode                     os.FileMode
		webhooks                 bool
		want                     *api.Keys
		kept                     string
	}{
		{"token missing", "", "", next, 0o600, true, nil, "kept"},
		{"token too short", "", "short", secret, 0o600, true, nil, "32-128 URL-safe"},
		{"token readable by others", "", next, secret, 0o644, true, nil, "chmod 600"},
		{"token and secret the same", "", next, next, 0o600, true, nil, "must be different"},
		{"secrets dir others can read", "open", next, secret, 0o600, true, nil, "private dir (mode 700)"},
		{"secrets dir a link to a private dir", "link", next, secret, 0o600, true, nil, "not a link"},
		{"secrets dir missing", "missing", "", "", 0, true, nil, "kept"},
		{"token valid alone, without webhooks", "", mid, "", 0o600, false, &api.Keys{Token: mid}, "reloaded"},
		{"secrets dir others can read, without webhooks", "open", next, "", 0o600, false, nil, "private dir (mode 700)"},
		{"token and secret valid", "", next, secret, 0o600, true, &api.Keys{Token: next, Secret: secret}, "reloaded"},
	} {
		real := filepath.Join(r.h.Root, "real-secrets")
		noErr(t, errors.Join(os.RemoveAll(r.h.Secrets()), os.RemoveAll(real)))
		dir := r.h.Secrets()
		if c.dir == "link" {
			dir = real
		}
		if c.dir != "missing" {
			noErr(t, os.MkdirAll(dir, 0o700))
		}
		if c.token != "" {
			write(t, filepath.Join(dir, "api-token"), []byte(c.token+"\n"))
			noErr(t, os.Chmod(filepath.Join(dir, "api-token"), c.mode))
		}
		if c.secret != "" {
			write(t, filepath.Join(dir, "webhook-secret"), []byte(c.secret))
		}
		switch c.dir {
		case "open":
			noErr(t, os.Chmod(dir, 0o755))
		case "link":
			noErr(t, os.Symlink(real, r.h.Secrets()))
		}
		if c.want != nil {
			keys = *c.want
		}
		logs.Reset()
		reloadKeys(r.h, c.webhooks, creds, logger)
		if got := creds.Load(); got != keys || !strings.Contains(logs.String(), c.kept) {
			t.Errorf("%s: keys %+v, log %q; want %+v and %q", c.name, got, logs.String(), keys, c.kept)
		}
		if c.token != "" && strings.Contains(logs.String(), c.token) || c.secret != "" && strings.Contains(logs.String(), c.secret) {
			t.Errorf("%s: the log shows a credential: %q", c.name, logs.String())
		}
		if _, err := os.Lstat(r.h.Secrets()); c.dir == "missing" && !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: reload made secrets/: %v", c.name, err)
		}
		if fi, err := os.Stat(dir); c.dir == "open" && (err != nil || fi.Mode().Perm() != 0o755) {
			t.Errorf("%s: reload repaired secrets/: %v", c.name, err)
		}
	}
	close(stop)
	<-reading
	if health(old) != 401 || health(next) != 200 || creds.Load().Secret != "new-secret-00000000000000000000000" {
		t.Errorf("after reload: old %d, new %d, secret %q", health(old), health(next), creds.Load().Secret)
	}
}

func TestWatchHeld(t *testing.T) {
	for _, tc := range []struct{ name, pid string }{
		{"no watch.pid", ""},
		{"watch.pid names the holder", "4242\n"},
		{"watch.pid cannot be read", "dir"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, false)
			r.watcher(t)
			if tc.pid == "dir" {
				noErr(t, os.MkdirAll(r.h.WatchPID(), 0o700))
			} else if tc.pid != "" {
				write(t, r.h.WatchPID(), []byte(tc.pid))
			}
			if code := r.run("watch", "--once"); code != 0 {
				t.Fatalf("exit %d: %s", code, r.err.String())
			}
			want := map[string]any{"ran": false, "note": "another watcher holds " + r.h.WatchLock() + ", so no pass ran"}
			if tc.pid == "4242\n" {
				want["pid"], want["note"] = 4242.0, "watcher pid 4242 holds "+r.h.WatchLock()+", so no pass ran"
			}
			var got map[string]any
			err := json.Unmarshal(r.out.Bytes(), &got)
			if tc.pid == "dir" {
				note, _ := got["note"].(string)
				if _, pid := got["pid"]; err != nil || pid || !strings.Contains(note, "so no pass ran; its pid is unknown: "+r.h.WatchPID()) {
					t.Errorf("out %q (%v), want the note to name watch.pid's error", r.out.String(), err)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("out %q (%v), want %v", r.out.String(), err, want)
			}
			if b, _ := os.ReadFile(r.h.WatchPID()); string(b) != tc.pid {
				t.Errorf("left watch.pid %q, want %q", b, tc.pid)
			}
		})
	}
}

func TestWatchEnd(t *testing.T) {
	for _, tc := range []struct {
		end       watch.End
		want, not string
	}{
		{watch.Ran, "watcher ran one pass", "signal"},
		{watch.Stopped, "the watcher stopped on a signal", "one pass"},
	} {
		if got := watchEnd(tc.end); !strings.Contains(got, tc.want) || strings.Contains(got, tc.not) {
			t.Errorf("end %v: %q, want %q", tc.end, got, tc.want)
		}
	}
}
