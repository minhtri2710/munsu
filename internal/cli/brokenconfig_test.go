package cli

import (
	"cmp"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/layout"
	"github.com/minhtri2710/munsu/internal/taskdir"
	"github.com/spf13/cobra"
)

const brokenConfig = "projects: [broken\n"

// noHome as a row's config runs it with HOME unset, so no home opens.
const (
	noHome    = "no HOME"
	noHomeErr = "$HOME is not defined"
)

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
		{"dashboard", "", true, []string{"dashboard", "--json"}, 0, "", `"config_error"`, ""},
		{"ls on a bad value", "", true, []string{"ls", "--json"}, 0, "", `"config_error"`, "max_load: -1\n"},
		{"ls loads", "", false, []string{"ls", "--json"}, 0, "", `"id": "fix.login"`, ""},
		{"doctor", "", true, []string{"doctor", "--json"}, 1, "", "host, provider and plugin checks skipped: " + doesNotLoad, ""},
		{"doctor loads", "", false, []string{"doctor", "--json"}, 0, "", `"name": "host tmux"`, ""},
		{"inbox", "", true, []string{"inbox", "--json"}, 0, leadWarn, `"from": "fix.login/soldier-1"`, ""},
		{"send", "", true, []string{"send", "fix.login/soldier-2", "hi", "--json"}, 0, leadWarn, `"on_hold": true`, ""},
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
		{"check", "", true, []string{"check", "--json"}, 1, "check found", `"errors"`, ""},
		{"check loads", "", false, []string{"check", "--json"}, 0, "", `"errors": []`, ""},
		{"help with no HOME", "", false, []string{"help", "start"}, 0, "", "Create or resume a task", noHome},
		{"check with no HOME", "", false, []string{"check", "--json"}, 1, noHomeErr, "", noHome},
		{"ls with no HOME", "", false, []string{"ls", "--json"}, 1, noHomeErr, "", noHome},
		{"inbox with no HOME", "", false, []string{"inbox", "--json"}, 1, noHomeErr, "", noHome},
		{"stop with no HOME", "", false, []string{"stop", "fix.login", "--json"}, 1, noHomeErr, "", noHome},
		{"plugin command with no HOME", "", false, []string{"land", "fix.login", "--json"}, 1, noHomeErr, "", noHome},
		{"config edit with no HOME", "", false, []string{"config", "edit", "--json"}, 1, noHomeErr, "", noHome},
		{"config edit --editor with no HOME", "", false, []string{"config", "edit", "--editor", "--json"}, 1, noHomeErr, "", noHome},
		{"config edit --editor --file with no HOME", "", false, []string{"config", "edit", "--editor", "--file", "x", "--json"}, 1, "--file and --editor each give the whole new file", "", noHome},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			r.fixture(t)
			if c.args[0] == "land" {
				r.forge(t)
			}
			d := r.h.Tasks("fix.login")
			write(t, taskdir.Dir(d).Seat("reviewer-1.r2").SeatYAML(), taskdir.Seat{Role: "reviewer", Harness: "pi"})
			noErr(t, os.MkdirAll(filepath.Join(d, "seats", "reviewer-1.r2", "rw"), 0o700))
			if strings.HasSuffix(c.seat, "/helper-1") {
				l, err := layout.Load("solo", t.TempDir())
				noErr(t, err)
				l.Roles["helper"] = layout.Role{Harness: config.Names{"claude"}, Count: 1, Access: layout.AccessWrite, ReportsTo: "soldier", Prompt: "soldier.md"}
				write(t, taskdir.Dir(d).LayoutYAML(), l)
			}
			if c.broken {
				write(t, r.h.Config(), []byte(cmp.Or(c.config, brokenConfig)))
			}
			if c.config == noHome {
				t.Setenv("HOME", "")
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
			if c.args[0] == "land" && c.config != noHome && (len(r.calls()) == 1) == c.broken {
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

func TestBrokenConfigViews(t *testing.T) {
	r := newRig(t, false)
	r.fixture(t)
	write(t, r.h.Config(), []byte(`max_tasks: "\x1b]0;x\x07"`+"\n"))
	if code := r.run("ls", "--json"); code != 0 {
		t.Fatalf("ls exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	var s struct {
		ConfigError string `json:"config_error"`
		Tasks       []struct {
			Plugins []struct{ Name, State, Cause string }
		}
	}
	noErr(t, json.Unmarshal(r.out.Bytes(), &s))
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
	const runID = "838a01ea-7517-4c05-a4f8-c92aba805da1"
	sha := strings.Repeat("a", 40)
	write(t, r.h.FormulaRuns(runID, "run.yaml"), formula.Run{ID: runID, Project: "app", Formula: "fix", Branch: "munsu/run-" + runID, Base: sha, Head: sha, Steps: []formula.RunStep{
		{Step: formula.Step{ID: "build", Brief: "fix", Repair: 2}, Attempts: []formula.Attempt{{N: 1, Task: "fix.login", UUID: "u1", Queued: true}}, Repairs: []formula.Repair{{UUID: "u1", Sha: sha, Tree: sha, Gen: 1}}},
		{Step: formula.Step{ID: "test", Kind: formula.KindCheck, Of: "build", Trigger: true}, Attempts: []formula.Attempt{{N: 1, Task: "fix.login", UUID: "u1", Sha: sha, Outcome: formula.OutcomePass}}},
		{Step: formula.Step{ID: "go", Kind: formula.KindApproval, Of: "build", Needs: []string{"test"}}},
	}})
	var run formula.RunReport
	if code := r.run("formula", "status", runID, "--json"); code != 0 || !strings.Contains(r.err.String(), "warning: config.yaml") || json.Unmarshal(r.out.Bytes(), &run) != nil || run.ID != runID || len(run.Steps) != 3 || run.Steps[0].Repair == nil || run.Steps[0].Repair.Note == nil || *run.Steps[0].Repair != (formula.RepairReport{Used: 1, Max: 2, State: formula.RepairWaiting, Note: run.Steps[0].Repair.Note}) || !strings.Contains(run.Steps[0].Repair.Note.Quoted, "cannot be judged") || strings.Contains(r.out.String(), `"note": "`) || run.Steps[1].State != formula.StateRunning || run.Steps[1].Outcome != "" || run.Steps[1].Error == nil || !strings.Contains(run.Steps[1].Error.Quoted, "config.yaml") {
		t.Errorf("formula status exit %d: %s %s", code, r.out.String(), r.err.String())
	}
	r.a.tty = true
	if code := r.run("doctor"); code != 1 {
		t.Fatalf("doctor exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	out := r.out.String()
	// The step wraps inside its panel, so count in the text with the borders and breaks removed.
	flat := strings.Join(strings.Fields(strings.NewReplacer("│", " ").Replace(out)), " ")
	for _, want := range []string{"fix it with munsu config edit --file PATH, PATH holding the whole fixed file, or with munsu config edit --editor, then run munsu check", "host, provider and plugin checks skipped"} {
		if n := strings.Count(flat, want); n != 1 {
			t.Errorf("doctor shows %q %d times:\n%s", want, n, out)
		}
	}
}

func TestBrokenConfigNextStep(t *testing.T) {
	r := newRig(t, false)
	r.fixture(t)
	write(t, r.h.Config(), []byte("max_load: -1\n"))
	if code := r.run("inbox", "--json"); code != 0 {
		t.Fatalf("inbox exit %d: %s", code, r.err.String())
	}
	if w := r.err.String(); !strings.Contains(w, "per CPU") || !strings.Contains(w, "acts on nothing") || strings.Contains(w, "munsu config edit --editor") {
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

// TestOpenModes pins every command that opens the home other than by loading config.yaml; a new
// command is closed by default.
func TestOpenModes(t *testing.T) {
	got := map[string]openMode{}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if m := openMode(c.Annotations[openKey]); m != openConfig {
			got[c.CommandPath()] = m
		}
		for _, k := range c.Commands() {
			walk(k)
		}
	}
	walk(newRig(t, false).a.root())
	want := map[string]openMode{"munsu check": openHome, "munsu config edit": openEdit, "munsu dashboard": openReport, "munsu device list": openHome, "munsu device revoke": openHome,
		"munsu doctor": openReport, "munsu done": openWarn,
		"munsu exchange open": openWarn, "munsu exchange reply": openWarn, "munsu exchange trace": openReport,
		"munsu formula list": openHome, "munsu formula show": openHome, "munsu formula status": openWarn,
		"munsu help": openNone, "munsu inbox": openWarn, "munsu ls": openReport, "munsu mcp serve": openWarn, "munsu send": openWarn, "munsu serve": openHome, "munsu skill": openNone,
		"munsu status": openWarn, "munsu dismiss": openWarn, "munsu view": openReport, "munsu watch": openReport}
	if !maps.Equal(got, want) {
		t.Errorf("open modes %v, want %v", got, want)
	}
}
