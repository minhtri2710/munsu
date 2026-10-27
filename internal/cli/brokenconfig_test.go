package cli

import (
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/spf13/cobra"
)

const brokenConfig = "projects: [broken\n"

// TestBrokenConfig: a config-optional command runs on a config.yaml that does not load and
// warns or reports it; every other command refuses before it writes. Each blocking row has
// the same command on a config that loads.
func TestBrokenConfig(t *testing.T) {
	const doesNotLoad = "config.yaml does not load"
	seatWords := "config.yaml does not load, so munsu takes no request now; tell the lead with munsu send lead TEXT"
	leadWarn := "warning: config.yaml does not load: "
	seatWarn := "warning: config.yaml does not load, so munsu delivers and consumes nothing until the lead fixes it; what you wrote waits until then"
	for _, c := range []struct {
		name   string
		seat   string
		broken bool
		args   []string
		code   int
		stderr string // a substring of stderr; "" means it does not mention config.yaml
		stdout string // a substring of stdout
		config string // the broken config.yaml; default brokenConfig
	}{
		{"ls", "", true, []string{"ls", "--json"}, 0, "", `"config_error"`, ""},
		{"ls on a bad value", "", true, []string{"ls", "--json"}, 0, "", `"config_error"`, "max_load: -1\n"},
		{"ls loads", "", false, []string{"ls", "--json"}, 0, "", `"id": "fix.login"`, ""},
		{"doctor", "", true, []string{"doctor", "--json"}, 1, "", "host, provider, plugin and fence checks skipped: " + doesNotLoad, ""},
		{"doctor loads", "", false, []string{"doctor", "--json"}, 0, "", `"name": "host tmux"`, ""},
		{"inbox", "", true, []string{"inbox", "--json"}, 0, leadWarn, `"from": "fix.login/soldier-1"`, ""},
		{"send", "", true, []string{"send", "fix.login/soldier-2", "hi", "--json"}, 0, leadWarn, `"sent": true`, ""},
		{"send in a seat", "fix.login/soldier-1", true, []string{"send", "lead", "hi", "--json"}, 0, seatWarn, `"sent": true`, ""},
		{"status", "fix.login/soldier-1", true, []string{"status", "-m", "x", "--json"}, 0, seatWarn, `"status": true`, ""},
		{"done", "fix.login/reviewer-1.r2", true, []string{"done", "PASS", "-m", "ok", "--json"}, 0, seatWarn, `"done": true`, ""},
		{"done loads", "fix.login/reviewer-1.r2", false, []string{"done", "PASS", "-m", "ok", "--json"}, 0, "", `"done": true`, ""},
		{"watch", "", true, []string{"watch", "--once"}, 0, "", "", ""},
		{"start", "", true, []string{"start", "x", "-m", "t", "--json"}, 1, "fix it with munsu config edit --file PATH, PATH holding the whole fixed file, or with munsu config edit --editor, then run munsu check", "", ""},
		{"start loads", "", false, []string{"start", "x", "--dry-run", "-m", "t", "--json"}, 1, "", "", ""},
		{"stop", "", true, []string{"stop", "fix.login", "--json"}, 1, "fix it with munsu config edit --file PATH, PATH holding the whole fixed file, or with munsu config edit --editor, then run munsu check", "", ""},
		{"stop loads", "", false, []string{"stop", "nosuch", "--json"}, 1, "", "", ""},
		{"review", "", true, []string{"review", "fix.login", "--json"}, 1, "fix it with munsu config edit --file PATH, PATH holding the whole fixed file, or with munsu config edit --editor, then run munsu check", "", ""},
		{"review loads", "", false, []string{"review", "nosuch", "--json"}, 1, "", "", ""},
		{"plugin", "", true, []string{"plugin", "list", "--json"}, 1, "fix it with munsu config edit --file PATH, PATH holding the whole fixed file, or with munsu config edit --editor, then run munsu check", "", ""},
		{"plugin loads", "", false, []string{"plugin", "list", "--json"}, 0, "", "", ""},
		{"config show", "", true, []string{"config", "show", "--json"}, 1, "fix it with munsu config edit --file PATH, PATH holding the whole fixed file, or with munsu config edit --editor, then run munsu check", "", ""},
		{"config show loads", "", false, []string{"config", "show", "--json"}, 0, "", "", ""},
		{"plugin command", "", true, []string{"land", "fix.login", "--json"}, 1, "fix it with munsu config edit --file PATH, PATH holding the whole fixed file, or with munsu config edit --editor, then run munsu check", "", ""},
		{"plugin command loads", "", false, []string{"land", "fix.login", "--json"}, 0, "", `"ok": true`, ""},
		{"help", "", true, []string{"help", "start"}, 0, "", "Create or resume a task", ""},
		{"start in a seat", "fix.login/soldier-1", true, []string{"start", "kid", "-m", "t", "--json"}, 1, seatWords, "", ""},
		{"start in a seat loads", "fix.login/soldier-1", false, []string{"start", "kid", "-m", "t", "--json"}, 0, "", `"request"`, ""},
		{"start in a worker seat", "fix.login/helper-1", true, []string{"start", "kid", "-m", "t", "--json"}, 1,
			"config.yaml does not load, so munsu takes no request now; tell soldier-1 with munsu send soldier-1 TEXT", "", ""},
		{"send in a worker seat to its reports_to seat", "fix.login/helper-1", true, []string{"send", "soldier-1", "hi", "--json"}, 0, seatWarn, `"sent": true`, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			if c.args[0] == "land" {
				r.forge(t)
			}
			d := filepath.Join(r.home, ".munsu", "tasks", "fix.login")
			write(t, filepath.Join(d, "seats", "reviewer-1.r2", "seat.yaml"), task.Seat{Role: "reviewer", Harness: "pi", Wrap: plugin.Wrap{}})
			if err := os.MkdirAll(filepath.Join(d, "seats", "reviewer-1.r2", "rw"), 0o700); err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(c.seat, "/helper-1") {
				l, err := layout.Load("solo", "")
				if err != nil {
					t.Fatal(err)
				}
				l.Roles["helper"] = layout.Role{Harness: store.Names{"claude"}, Count: 1, Access: "write", ReportsTo: "soldier", Prompt: "soldier.md"}
				write(t, filepath.Join(d, "layout.yaml"), l)
			}
			if c.broken {
				write(t, filepath.Join(r.home, ".munsu", "config.yaml"), []byte(cmp.Or(c.config, brokenConfig)))
			}
			if id, seat, ok := strings.Cut(c.seat, "/"); ok {
				t.Setenv("MUNSU_TASK", id)
				t.Setenv("MUNSU_SEAT", seat)
			}
			code := r.run(c.args...)
			out, errs := r.out.String(), r.err.String()
			if code != c.code {
				t.Errorf("exit %d, want %d: %s%s", code, c.code, out, errs)
			}
			if !strings.Contains(errs, c.stderr) || c.stderr == "" && strings.Contains(errs, "config.yaml") {
				t.Errorf("stderr %q, want %q", errs, c.stderr)
			}
			if !strings.Contains(out, c.stdout) {
				t.Errorf("stdout %q, want %q", out, c.stdout)
			}
			if c.args[0] == "land" && (len(r.calls()) == 1) == c.broken {
				t.Errorf("forge ran %d times", len(r.calls()))
			}
			if c.broken && strings.Contains(c.name, "start in a seat") {
				if ents, _ := os.ReadDir(filepath.Join(d, "seats", "soldier-1", "rw", "req")); len(ents) != 0 {
					t.Errorf("a seat request was written on a config that does not load: %v", ents)
				}
			}
		})
	}
}

// TestBrokenConfigViews: ls and doctor on a config that does not load report it once, with
// the fix step, and read plugins as unknown; the error passes through the control-byte stripper.
func TestBrokenConfigViews(t *testing.T) {
	r := newRig(t, false)
	r.fixture(t)
	write(t, filepath.Join(r.home, ".munsu", "config.yaml"), []byte(`max_tasks: "\x1b]0;x\x07"`+"\n"))
	if code := r.run("ls", "--json"); code != 0 {
		t.Fatalf("ls exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	var s struct {
		ConfigError string `json:"config_error"`
		Tasks       []struct {
			Plugins []struct{ Name, State, Cause string }
		}
	}
	if err := json.Unmarshal(r.out.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.ConfigError, "cannot unmarshal") || strings.ContainsAny(s.ConfigError, "\x1b\x07") {
		t.Errorf("config_error %q", s.ConfigError)
	}
	if code := r.run("inbox", "--json"); code != 0 || !strings.Contains(r.err.String(), "cannot unmarshal") || strings.ContainsAny(r.err.String(), "\x1b\x07") {
		t.Errorf("inbox exit %d, warning %q", code, r.err.String())
	}
	var d struct {
		Checks []struct{ Name, Detail string }
	}
	if code := r.run("doctor", "--json"); code != 1 || json.Unmarshal(r.out.Bytes(), &d) != nil {
		t.Fatalf("doctor exit %d: %q", code, r.out.String())
	}
	seen := false
	for _, ch := range d.Checks {
		if ch.Name == "config" {
			seen = true
			if !strings.Contains(ch.Detail, "cannot unmarshal") || strings.ContainsAny(ch.Detail, "\x1b\x07") {
				t.Errorf("doctor config detail %q", ch.Detail)
			}
		}
	}
	if !seen {
		t.Errorf("doctor has no config check: %+v", d.Checks)
	}
	if p := s.Tasks[0].Plugins; len(p) != 1 || p[0].State != "unknown" || p[0].Cause != "config.yaml does not load" {
		t.Errorf("plugin rows %+v", p)
	}
	r.a.tty = true
	if code := r.run("doctor"); code != 1 {
		t.Fatalf("doctor exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	out := r.out.String()
	// The step wraps inside its panel, so count in the text with the borders and breaks removed.
	flat := strings.Join(strings.Fields(strings.NewReplacer("│", " ").Replace(out)), " ")
	for _, want := range []string{"fix it with munsu config edit --file PATH, PATH holding the whole fixed file, or with munsu config edit --editor, then run munsu check", "host, provider, plugin and fence checks skipped"} {
		if n := strings.Count(flat, want); n != 1 {
			t.Errorf("doctor shows %q %d times:\n%s", want, n, out)
		}
	}
}

// TestBrokenConfigNextStep: an error that names its own step (a bad max_load) gets no second one.
func TestBrokenConfigNextStep(t *testing.T) {
	r := newRig(t, false)
	r.fixture(t)
	write(t, filepath.Join(r.home, ".munsu", "config.yaml"), []byte("max_load: -1\n"))
	if code := r.run("inbox", "--json"); code != 0 {
		t.Fatalf("inbox exit %d: %s", code, r.err.String())
	}
	if w := r.err.String(); !strings.Contains(w, "set a load per CPU such as 2, or remove it; the watcher acts on nothing until it does\n") || strings.Contains(w, "munsu config edit --editor") {
		t.Errorf("warning %q", w)
	}
	r.a.tty = true
	if code := r.run("ls"); code != 0 || strings.Contains(r.out.String(), "munsu config edit --editor") {
		t.Errorf("ls exit %d:\n%s", code, r.out.String())
	}
	if code := r.run("doctor"); code != 1 || strings.Contains(r.out.String(), "munsu config edit --editor") || strings.Contains(r.out.String(), "Next steps") {
		t.Errorf("doctor exit %d, want no step at all:\n%s", code, r.out.String())
	}
}

// TestConfigOptionalSet pins the commands that run on a config.yaml that does not load; a new
// command is closed by default.
func TestConfigOptionalSet(t *testing.T) {
	var got []string
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if _, ok := c.Annotations[configOptional]; ok {
			got = append(got, c.CommandPath())
		}
		for _, k := range c.Commands() {
			walk(k)
		}
	}
	walk(newRig(t, false).a.root())
	want := []string{"munsu doctor", "munsu done", "munsu inbox", "munsu ls", "munsu send", "munsu status", "munsu watch"}
	if slices.Sort(got); !slices.Equal(got, want) {
		t.Errorf("config-optional commands %v, want %v", got, want)
	}
}
