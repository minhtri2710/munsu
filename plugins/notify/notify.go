// Package notify is the built-in notify plugin (docs/plugins/notify.md): it tells the Human
// about a notice on the desktop, through an ntfy topic, or both, unless muted.
package notify

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

//go:embed plugin.yaml
var Manifest []byte

var (
	goos     = runtime.GOOS
	lookPath = exec.LookPath
	run      = func(ctx context.Context, argv ...string) error {
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.WaitDelay = time.Second
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%s: %w: %s", argv[0], err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	// A 3xx fails instead of being followed: Go copies Authorization to an http redirect.
	client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	// deadline bounds a whole notice, below the manifest's notice timeout, so a notice whose
	// watcher died still ends.
	deadline = 10 * time.Second
)

type config struct {
	Desktop bool   `json:"desktop"`
	Ntfy    string `json:"ntfy"`
	Mute    bool   `json:"mute"`
}

// call reads only names from the context: the notice text under seat_text never leaves the
// machine.
type call struct {
	Context struct{ Task, Project, Seat, Kind, Key string } `json:"context"`
	Config  config                                          `json:"config"`
}

// needsYou are the notice kinds only the Human can clear: a seat's attention code, and mail
// the cap holds until munsu release. Only these make a sound.
var needsYou = []string{"attention", "held"}

// Main answers munsu plugin-run notify hook notice|doctor, with the call on in. A notice
// that fails exits non-zero, which the watcher logs. doctor checks the config locally and
// sends nothing; a failed check refuses.
func Main(args []string, in io.Reader, out io.Writer) error {
	if len(args) != 2 || args[0] != "hook" || args[1] != "notice" && args[1] != "doctor" {
		return errors.New("usage: munsu plugin-run notify hook notice|doctor")
	}
	var c call
	if err := json.NewDecoder(in).Decode(&c); err != nil {
		return err
	}
	about := c.Context.Task
	if c.Context.Seat != "" {
		about += "/" + c.Context.Seat
	}
	argv, req, err := channels(c.Config, c.Context.Project+" · "+about, "notice "+c.Context.Key+"; run munsu inbox", slices.Contains(needsYou, c.Context.Kind))
	if args[1] == "doctor" {
		if err != nil {
			return json.NewEncoder(out).Encode(map[string]any{"refuse": refusal(err)})
		}
		checks := []string{"each configured channel is usable; nothing was sent"}
		if c.Config.Mute {
			checks = append(checks, "muted: notices send nothing")
		}
		return json.NewEncoder(out).Encode(map[string]any{"ok": true, "checks": checks})
	}
	if err != nil {
		return err
	}
	if c.Config.Mute {
		return json.NewEncoder(out).Encode(map[string]any{"ok": true})
	}
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	var errs []error
	if argv != nil {
		errs = append(errs, run(ctx, argv...))
	}
	if req != nil {
		errs = append(errs, post(req.WithContext(ctx)))
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(map[string]any{"ok": true})
}

// ownFix is a refusal that names its own next step.
type ownFix struct{ error }

func (e ownFix) Unwrap() error { return e.error }

// refusal gives each failed check, one per line, exactly one next step: its own, or else
// the config.
func refusal(err error) string {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		var lines []string
		for _, e := range j.Unwrap() {
			lines = append(lines, refusal(e))
		}
		return strings.Join(lines, "\n")
	}
	if errors.As(err, new(ownFix)) {
		return err.Error()
	}
	return err.Error() + "; set projects.<project>.plugin_keys.notify in ~/.munsu/config.yaml, then run munsu plugin doctor notify"
}

// channels checks the config without sending anything, and returns the desktop argv and the
// ntfy request a notice runs, each with a sound only when sound is set.
func channels(c config, title, body string, sound bool) (argv []string, req *http.Request, err error) {
	if !c.Desktop && c.Ntfy == "" {
		return nil, nil, errors.New("notify sets neither desktop: true nor ntfy: <topic URL>")
	}
	var derr, nerr error
	if c.Desktop {
		argv, derr = Desktop(title, body, sound)
	}
	if c.Ntfy != "" {
		req, nerr = ntfy(c.Ntfy, title, body, sound)
	}
	return argv, req, errors.Join(derr, nerr)
}

// Desktop is the argv that shows a desktop notification of title and body, with a sound only
// when sound is set: osascript on darwin, notify-send elsewhere. Title and body are argv items,
// never part of a script. The rex pane host runs it for its lead's Notify.
func Desktop(title, body string, sound bool) ([]string, error) {
	if goos == "darwin" {
		p, err := lookPath("/usr/bin/osascript")
		show := "display notification (item 2 of argv) with title (item 1 of argv)"
		if sound {
			show += ` sound name "Glass"`
		}
		return []string{p, "-e", "on run argv", "-e", show, "-e", "end run", title, body}, err
	}
	p, err := lookPath("notify-send")
	hint := "--hint=boolean:suppress-sound:true"
	if sound {
		hint = "--hint=string:sound-name:message-new-instant"
	}
	return []string{p, hint, "--", title, body}, err
}

// ntfy builds the POST to the topic URL, with the token from ~/.munsu/secrets/notify/ntfy-token
// when it exists. Priority low is ntfy's silent one. Errors never carry the URL: the topic
// name is the secret on a public server.
func ntfy(topic, title, body string, sound bool) (*http.Request, error) {
	u, err := url.Parse(topic)
	if err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Host == "" {
		return nil, errors.New("ntfy is not an http or https topic URL")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(home, ".munsu", "secrets", "notify", "ntfy-token")
	unreadable := func(err error) error {
		return ownFix{fmt.Errorf("%w; make it a regular file readable only by you", err)}
	}
	var tok string
	if f, err := store.OpenNoFollow(path); err == nil {
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			return nil, unreadable(err)
		}
		if fi.Mode().Perm()&0o077 != 0 {
			return nil, ownFix{fmt.Errorf("%s is mode %#o; run chmod 600 %s", path, fi.Mode().Perm(), path)}
		}
		data, err := io.ReadAll(io.LimitReader(f, 4097))
		if err != nil {
			return nil, unreadable(err)
		}
		if len(data) > 4096 {
			return nil, ownFix{fmt.Errorf("%s is over 4096 bytes; put only the token in it", path)}
		}
		tok = strings.TrimSpace(string(data))
	} else if errors.Is(err, store.ErrNotRegular) {
		return nil, ownFix{err}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, unreadable(err)
	}
	if tok != "" && u.Scheme != "https" {
		return nil, errors.New("ntfy sends the token only to an https topic URL")
	}
	req, err := http.NewRequest(http.MethodPost, u.String(), strings.NewReader(body))
	if err != nil {
		return nil, errors.New("ntfy is not a valid topic URL")
	}
	req.Header.Set("Title", title)
	req.Header.Set("Priority", map[bool]string{true: "high", false: "low"}[sound])
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	return req, nil
}

func post(req *http.Request) error {
	resp, err := client.Do(req)
	if ue := (*url.Error)(nil); errors.As(err, &ue) {
		return fmt.Errorf("ntfy: %w", ue.Err)
	} else if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("ntfy answered %s", resp.Status)
	}
	return nil
}
