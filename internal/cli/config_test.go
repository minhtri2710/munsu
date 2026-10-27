package cli

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"
)

// TestConfigRefusals holds each config edit refusal's blocking row and its nearest valid row.
// A row with in runs on a terminal with that stdin; a row with editor sets $EDITOR to write that
// file. $HOME in args is the home. A refused row leaves config.yaml as it was, or as during wrote it.
func TestConfigRefusals(t *testing.T) {
	const prompts = "prompts: [{file: rules.md, roles: [soldier]}]\n"
	const project = "projects: {app: {path: /src/app}}\n"
	for _, c := range []struct {
		name, config, in, editor string
		files                    map[string]string
		args                     []string
		refusal, wrote           string
		// during is written over config.yaml while the editor runs.
		during string
	}{
		{"form without a terminal", "", "", "", nil, nil,
			"munsu config edit asks in a form on a terminal; run it in one, or run munsu config edit --file PATH with the whole new file, or --editor", "", ""},
		// Accessible huh: host 2 = tmux, provider 2 = git-worktree, layout 6 = solo.
		{"form on a terminal", "", "2\n2\n6\n", "", nil, nil, "", "worktree: git-worktree", ""},
		{"form for an unknown project", project, "1\n", "", nil, []string{"--project", "web"},
			`no project \"web\" in config.yaml; list them with munsu config show`, "", ""},
		// Project keys: host 3 = tmux, provider 1 = default, layout 1 = default, fence 2 = off.
		{"form for a known project", project, "3\n1\n1\n2\n", "", nil, []string{"--project", "app"}, "", "fence: \"off\"", ""},
		{"editor for an unknown project", project, "", project + "max_tasks: 3\n", nil, []string{"--editor", "--project", "web"},
			`no project \"web\" in config.yaml; list them with munsu config show`, "", ""},
		{"editor for a known project", project, "", project + "max_tasks: 3\n", nil, []string{"--editor", "--project", "app"}, "", "max_tasks: 3", ""},
		{"editor adds an error check reports", "", "", prompts, nil, []string{"--editor"},
			"config.yaml not written; munsu check would report new errors:\\n$HOME/.munsu/config.yaml: prompts[0] (rules.md): rules.md is not in $HOME/.munsu/prompts/; add it there, or drop it from prompts with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor", "", ""},
		{"editor keeps an error check already reports", prompts, "", prompts + "max_tasks: 3\n", nil, []string{"--editor"}, "", "max_tasks: 3", ""},
		{"editor names no layout", "", "", "defaults: {layout: nosuch}\n", nil, []string{"--editor"},
			`config.yaml not written; munsu check would report new errors:\n$HOME/.munsu/config.yaml: defaults.layout \"nosuch\" names no built-in or user layout; pick one from munsu layout list and set it with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor`, "", ""},
		{"editor names a built-in layout", "", "", "defaults: {layout: squad}\n", nil, []string{"--editor"}, "", "layout: squad", ""},
		{"form with a plugin quarantined before", "plugins: {enabled: [p1]}\n", "2\n2\n6\n", "",
			map[string]string{"plugins/p1/plugin.yaml": "name: p1\nhooks: [doctor]\n"}, nil, "", "host: tmux", ""},
		{"form with a config that does not parse", "projects: [\n", "", "", nil, nil,
			"$HOME/.munsu/config.yaml: yaml: line 1: did not find expected node content; fix it with munsu config edit --file PATH, PATH holding the whole fixed file, or with munsu config edit --editor, then run munsu check", "", ""},
		{"editor fixes a config that does not parse", "projects: [\n", "", "max_tasks: 3\n", nil, []string{"--editor"}, "", "max_tasks: 3", ""},
		{"form with a negative max_load", "max_load: -1\n", "", "", nil, nil,
			"$HOME/.munsu/config.yaml: max_load -1 is not a number >= 0; set a load per CPU such as 2, or remove it\"", "", ""},
		{"form with config.yaml a directory", "", "", "", map[string]string{"config.yaml/x": ""}, nil,
			"read $HOME/.munsu/config.yaml: is a directory; make it a readable file, then run munsu check\"", "", ""},
		{"editor with config.yaml a directory", "", "", "max_tasks: 3\n", map[string]string{"config.yaml/x": ""}, []string{"--editor"},
			"read $HOME/.munsu/config.yaml: is a directory; make it a readable file, then run munsu config edit --editor\"", "", ""},
		{"editor fixes a negative max_load", "max_load: -1\n", "", "max_load: 2\n", nil, []string{"--editor"}, "", "max_load: 2", ""},
		{"editor unset", "", "", "", nil, []string{"--editor"},
			"--editor opens $VISUAL or $EDITOR and neither is set; set one, or run munsu config edit --file PATH with the whole new file, or munsu config edit on a terminal", "", ""},
		{"editor set", "", "", "max_tasks: 3\n", nil, []string{"--editor"}, "", "max_tasks: 3", ""},
		{"editor with edits a file", "", "", "max_tasks: 3\n", map[string]string{"edits": ""}, []string{"--editor"},
			"not a directory; config.yaml is unchanged; fix that, then run munsu config edit --editor", "", ""},
		{"editor while config.yaml changes", "max_tasks: 2\n", "", "max_tasks: 3\n", nil, []string{"--editor"},
			"config.yaml not written; it changed while you edited, and your edit is kept in ", "", "max_tasks: 4\n"},
		{"editor while config.yaml stays", "max_tasks: 2\n", "", "max_tasks: 3\n", nil, []string{"--editor"}, "", "max_tasks: 3", ""},
		{"editor writes an unknown key", "", "", "max_lode: 3\n", nil, []string{"--editor"}, "field max_lode not found", "", ""},
		{"editor writes a known key", "", "", "max_load: 3\n", nil, []string{"--editor"}, "", "max_load: 3", ""},
		{"file with the editor", "", "", "max_tasks: 3\n", map[string]string{"../cand.yaml": "max_tasks: 3\n"}, []string{"--file", "$HOME/cand.yaml", "--editor"},
			"--file and --editor each give the whole new file; run munsu config edit --file $HOME/cand.yaml, or munsu config edit --editor", "", ""},
		{"file without a terminal", "", "", "", map[string]string{"../cand.yaml": "max_tasks: 3\n"}, []string{"--file", "$HOME/cand.yaml"}, "", "max_tasks: 3", ""},
		{"file from stdin", "", "max_tasks: 3\n", "", nil, []string{"--file", "-"}, "", "max_tasks: 3", ""},
		{"file fixes a config that does not parse", "projects: [\n", "", "", map[string]string{"../cand.yaml": "max_tasks: 3\n"}, []string{"--file", "$HOME/cand.yaml"}, "", "max_tasks: 3", ""},
		{"file adds an error check reports", "", "", "", map[string]string{"../cand.yaml": prompts}, []string{"--file", "$HOME/cand.yaml"},
			"rules.md is not in $HOME/.munsu/prompts/; add it there, or drop it from prompts with munsu config edit --file PATH, PATH holding the whole new file, or with munsu config edit --editor\\nyour edit is kept in $HOME/.munsu/edits/config-", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			cfg := filepath.Join(r.home, ".munsu", "config.yaml")
			if c.config != "" {
				write(t, cfg, []byte(c.config))
			}
			for f, body := range c.files {
				write(t, filepath.Join(r.home, ".munsu", f), []byte(body))
			}
			t.Setenv("VISUAL", "")
			t.Setenv("EDITOR", "")
			if c.editor != "" {
				dir := t.TempDir()
				write(t, filepath.Join(dir, "new.yaml"), []byte(c.editor))
				script := "cp " + filepath.Join(dir, "new.yaml") + " \"$1\"\n"
				if c.during != "" {
					write(t, filepath.Join(dir, "during.yaml"), []byte(c.during))
					script += "cp " + filepath.Join(dir, "during.yaml") + " " + cfg + "\n"
				}
				write(t, filepath.Join(dir, "ed"), []byte(script))
				t.Setenv("EDITOR", "sh "+filepath.Join(dir, "ed"))
				r.a.in = strings.NewReader("")
			}
			if c.in != "" {
				r.a.in, r.a.prompt, r.a.accessible = iotest.OneByteReader(strings.NewReader(c.in)), true, true
			}
			args := []string{"config", "edit"}
			for _, a := range c.args {
				args = append(args, strings.ReplaceAll(a, "$HOME", r.home))
			}
			code := r.run(args...)
			got, _ := os.ReadFile(cfg)
			if c.refusal != "" {
				if errOut := strings.ReplaceAll(r.err.String(), r.home, "$HOME"); code != 1 || !strings.Contains(errOut, c.refusal) {
					t.Errorf("exit %d, want 1 and %q in %s", code, c.refusal, errOut)
				}
				if string(got) != cmp.Or(c.during, c.config) {
					t.Errorf("refused edit wrote config.yaml:\n%s", got)
				}
				return
			}
			if code != 0 || !strings.Contains(string(got), c.wrote) || !strings.Contains(r.out.String(), `"changed": true`) {
				t.Errorf("exit %d, want %q in config.yaml:\n%s\n%s%s", code, c.wrote, got, r.out.String(), r.err.String())
			}
		})
	}
}

// TestFormKeepsConcurrentWrite: a quarantine the watcher writes while the config edit or init
// form is open survives the form's write.
func TestFormKeepsConcurrentWrite(t *testing.T) {
	for _, args := range [][]string{{"config", "edit"}, {"init"}} {
		r := newRig(t, false)
		t.Chdir(t.TempDir())
		cfg := filepath.Join(r.home, ".munsu", "config.yaml")
		write(t, cfg, []byte("plugins: {enabled: [p1]}\n"))
		write(t, filepath.Join(r.home, ".munsu", "plugins", "p1", "plugin.yaml"), []byte("name: p1\nhooks: [doctor]\n"))
		quarantine := func() { write(t, cfg, []byte("plugins: {enabled: [p1], pins: {p1: {quarantine: exec changed}}}\n")) }
		// Accessible huh: host 2 = tmux, provider 1 = direct, layout 6 = solo.
		r.a.in, r.a.prompt, r.a.accessible = &onRead{iotest.OneByteReader(strings.NewReader("2\n1\n6\n")), quarantine}, true, true
		code := r.run(args...)
		if got, _ := os.ReadFile(cfg); code != 0 || !strings.Contains(string(got), "quarantine: exec changed") || !strings.Contains(string(got), "host: tmux") {
			t.Errorf("%v: exit %d\n%s%s", args, code, got, r.err.String())
		}
	}
}

// TestRacedConfigNextStep: a config.yaml written while the config edit or init form is open,
// or after plugin enable or disable opened it, refuses with one next step: its own when it
// names one, else the command's.
func TestRacedConfigNextStep(t *testing.T) {
	const bad, nan = "$HOME/.munsu/config.yaml: yaml: line 1: did not find expected node content",
		"$HOME/.munsu/config.yaml: max_load -1 is not a number >= 0; set a load per CPU such as 2, or remove it"
	for _, c := range []struct {
		args          []string
		during, error string
	}{
		{[]string{"config", "edit"}, "projects: [\n", bad + "; config.yaml is unchanged; fix that, then run munsu config edit again"},
		{[]string{"config", "edit"}, "max_load: -1\n", nan},
		{[]string{"init"}, "projects: [\n", bad + "; fix that, then run munsu init again"},
		{[]string{"init"}, "max_load: -1\n", nan},
		{[]string{"enable", "p1"}, "projects: [\n", bad + "; fix it, then run munsu plugin enable p1"},
		{[]string{"enable", "p1"}, "max_load: -1\n", nan},
		{[]string{"enable", "p1"}, "max_tasks: 3\n", ""},
		{[]string{"disable", "p1"}, "projects: [\n", bad + "; fix it, then run munsu plugin disable p1"},
		{[]string{"disable", "p1"}, "max_tasks: 3\n", ""},
	} {
		t.Run(strings.Join(c.args, " ")+" "+c.during, func(t *testing.T) {
			r := newRig(t, false)
			t.Chdir(t.TempDir())
			r.plugin(t)
			cfg := filepath.Join(r.home, ".munsu", "config.yaml")
			during := func() { write(t, cfg, []byte(c.during)) }
			var err error
			if c.args[0] == "config" || c.args[0] == "init" {
				// Accessible huh: host 2 = tmux, provider 1 = direct, layout 6 = solo.
				r.a.in, r.a.prompt, r.a.accessible = &onRead{iotest.OneByteReader(strings.NewReader("2\n1\n6\n")), during}, true, true
				r.run(c.args...)
				var out struct{ Error string }
				json.Unmarshal(r.err.Bytes(), &out)
				err = errors.New(out.Error)
			} else {
				if err := r.a.open(); err != nil {
					t.Fatal(err)
				}
				during()
				cmd := r.a.pluginCmd()
				cmd.SetArgs(c.args)
				cmd.SetOut(io.Discard)
				cmd.SilenceErrors, cmd.SilenceUsage = true, true
				err = cmd.Execute()
			}
			if got := strings.ReplaceAll(fmt.Sprint(err), r.home, "$HOME"); got != cmp.Or(c.error, "<nil>") {
				t.Errorf("error %q, want %q", got, c.error)
			}
		})
	}
}

// onRead calls f before its first read.
type onRead struct {
	r io.Reader
	f func()
}

func (o *onRead) Read(p []byte) (int, error) {
	if o.f != nil {
		o.f()
		o.f = nil
	}
	return o.r.Read(p)
}

// TestOffer: the forms offer an installed plugin dir, but not one with a built-in name.
func TestOffer(t *testing.T) {
	r := newRig(t, false)
	for _, n := range []string{"notify", "p1"} {
		write(t, filepath.Join(r.home, ".munsu", "plugins", n, "plugin.yaml"), []byte("name: "+n+"\nhooks: [doctor]\n"))
	}
	if err := r.a.open(); err != nil {
		t.Fatal(err)
	}
	if got := r.a.offer(""); !slices.Equal(got, []string{"p1"}) {
		t.Errorf("offer %v, want [p1]", got)
	}
}

// TestConfigEditKeepsRefusedEdit: a refused --editor or --file edit stays in a new 0600 file in
// ~/.munsu/edits/, a 0700 dir, and the step names its --file retry, whether check refuses it or
// config.yaml cannot be read again before the write. config.yaml and the --file input stay as
// they were, and nothing is written to TMPDIR.
func TestConfigEditKeepsRefusedEdit(t *testing.T) {
	for _, c := range []struct {
		name, edit, during, refusal string
		args                        []string
	}{
		{"editor, check refuses", "max_lode: 3", "", "config.yaml not written; munsu check would report new errors", []string{"--editor"}},
		{"editor, config.yaml becomes a directory", "max_tasks: 3", "rm \"$HOME/.munsu/config.yaml\"; mkdir \"$HOME/.munsu/config.yaml\"\n",
			"read $HOME/.munsu/config.yaml: is a directory; config.yaml is unchanged and your edit is kept in ", []string{"--editor"}},
		{"file, check refuses", "max_lode: 3", "", "config.yaml not written; munsu check would report new errors", []string{"--file", "$IN"}},
		{"stdin, check refuses", "max_lode: 3", "", "config.yaml not written; munsu check would report new errors", []string{"--file", "-"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			cfg := filepath.Join(r.home, ".munsu", "config.yaml")
			write(t, cfg, []byte("max_tasks: 2\n"))
			tmp, dir := t.TempDir(), t.TempDir()
			t.Setenv("TMPDIR", tmp)
			in := filepath.Join(dir, "cand.yaml")
			write(t, in, []byte(c.edit+"\n"))
			write(t, filepath.Join(dir, "ed"), []byte("echo '"+c.edit+"' > \"$1\"\n"+c.during))
			t.Setenv("VISUAL", "sh "+filepath.Join(dir, "ed"))
			if !slices.Contains(c.args, "$IN") {
				r.a.in = strings.NewReader(c.edit + "\n")
			}
			args := []string{"config", "edit"}
			for _, a := range c.args {
				args = append(args, strings.ReplaceAll(a, "$IN", in))
			}
			if code := r.run(args...); code != 1 || !strings.Contains(strings.ReplaceAll(r.err.String(), r.home, "$HOME"), c.refusal) {
				t.Fatalf("exit %d, want 1 and %q: %s", code, c.refusal, r.err.String())
			}
			_, after, _ := strings.Cut(r.err.String(), "your edit is kept in ")
			kept, _, _ := strings.Cut(after, ";")
			edits := filepath.Join(r.home, ".munsu", "edits")
			data, err := os.ReadFile(kept)
			if err != nil || filepath.Dir(kept) != edits || string(data) != c.edit+"\n" {
				t.Fatalf("kept copy %q: %q %v", kept, data, err)
			}
			if !strings.Contains(r.err.String(), "then run munsu config edit --file "+kept) {
				t.Errorf("no --file retry of %s in %s", kept, r.err.String())
			}
			st, err := os.Stat(kept)
			dst, derr := os.Stat(edits)
			if err != nil || derr != nil || st.Mode().Perm() != 0o600 || dst.Mode().Perm() != 0o700 {
				t.Errorf("kept %v %v, edits/ %v %v", st, err, dst, derr)
			}
			if got, _ := os.ReadFile(cfg); c.during == "" && string(got) != "max_tasks: 2\n" {
				t.Errorf("refused edit wrote config.yaml:\n%s", got)
			}
			if got, err := os.ReadFile(in); err != nil || string(got) != c.edit+"\n" {
				t.Errorf("input changed: %q %v", got, err)
			}
			if ents, _ := os.ReadDir(tmp); len(ents) > 0 {
				t.Errorf("wrote %s in TMPDIR", ents[0].Name())
			}
		})
	}
}

// TestConfigEditEditsDir: a whole-file edit replaces a link at edits with a real dir, says so,
// and leaves the link's target as it was; the edit's copy lands in the real dir, and a written
// edit leaves it empty. link is the link's target: "in" a dir in the home, "out" a dir out of
// it, "file" a file, "dangling" nothing; "fifo" puts a FIFO at edits, refused as a non-dir
// without opening it, and "" leaves a real dir.
func TestConfigEditEditsDir(t *testing.T) {
	for _, c := range []struct {
		name, link, edit string
		args             []string
		refusal          string
	}{
		{"editor with edits linked into the home", "in", "max_tasks: 3", []string{"--editor"}, ""},
		{"file with edits linked into the home", "in", "max_tasks: 3", []string{"--file", "$IN"}, ""},
		{"file refused with edits linked into the home", "in", "max_lode: 3", []string{"--file", "$IN"},
			"your edit is kept in $HOME/.munsu/edits/config-"},
		{"editor with edits linked out of the home", "out", "max_tasks: 3", []string{"--editor"}, ""},
		{"file with edits linked to a file", "file", "max_tasks: 3", []string{"--file", "$IN"}, ""},
		{"file with edits a dangling link", "dangling", "max_tasks: 3", []string{"--file", "$IN"}, ""},
		{"file with edits a real dir", "", "max_tasks: 3", []string{"--file", "$IN"}, ""},
		{"file with edits a FIFO", "fifo", "max_tasks: 3", []string{"--file", "$IN"},
			"keep the edit in $HOME/.munsu/edits: it is not a directory; config.yaml is unchanged; fix that, then run munsu config edit --file $IN"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			cfg := filepath.Join(r.home, ".munsu", "config.yaml")
			write(t, cfg, []byte("max_tasks: 2\n"))
			dir, out := t.TempDir(), t.TempDir()
			in := filepath.Join(dir, "cand.yaml")
			write(t, in, []byte(c.edit+"\n"))
			opened := filepath.Join(dir, "opened")
			write(t, filepath.Join(dir, "ed"), []byte("echo '"+c.edit+"' > \"$1\"\necho \"$1\" > "+opened+"\n"))
			t.Setenv("VISUAL", "sh "+filepath.Join(dir, "ed"))
			r.a.in = strings.NewReader("")
			edits := filepath.Join(r.home, ".munsu", "edits")
			write(t, filepath.Join(r.home, ".munsu", "prompts", "rules.md"), []byte("in the home\n"))
			write(t, filepath.Join(out, "keep.txt"), []byte("out of the home\n"))
			target := map[string]string{"in": "prompts", "out": out, "file": filepath.Join(out, "keep.txt"), "dangling": filepath.Join(out, "gone")}[c.link]
			if c.link == "fifo" {
				if err := syscall.Mkfifo(edits, 0o600); err != nil {
					t.Fatal(err)
				}
			} else if c.link != "" {
				if err := os.Symlink(target, edits); err != nil {
					t.Fatal(err)
				}
			}
			before := map[string]map[string]string{"prompts": readDir(t, filepath.Join(r.home, ".munsu", "prompts")), "out": readDir(t, out)}
			args := []string{"config", "edit"}
			for _, a := range c.args {
				args = append(args, strings.ReplaceAll(a, "$IN", in))
			}
			done := make(chan int, 1)
			go func() { done <- r.run(args...) }()
			var code int
			select {
			case code = <-done:
			case <-time.After(10 * time.Second):
				t.Fatalf("config edit %v did not return", c.args)
			}
			errOut := strings.ReplaceAll(strings.ReplaceAll(r.err.String(), r.home, "$HOME"), in, "$IN")
			got, _ := os.ReadFile(cfg)
			if c.refusal != "" && (code != 1 || !strings.Contains(errOut, c.refusal) || string(got) != "max_tasks: 2\n") {
				t.Errorf("exit %d, want 1 and %q in %s\nconfig.yaml:\n%s", code, c.refusal, errOut, got)
			}
			if c.refusal == "" && (code != 0 || string(got) != c.edit+"\n") {
				t.Errorf("exit %d, config.yaml:\n%s%s", code, got, errOut)
			}
			if note := fmt.Sprintf("warning: removed the link $HOME/.munsu/edits to %q; munsu keeps edits in a real dir there\n", target); target != "" && !strings.Contains(errOut, note) {
				t.Errorf("no %q in %s", note, errOut)
			}
			if fi, err := os.Lstat(edits); err != nil {
				t.Error(err)
			} else if c.link == "fifo" && fi.Mode().Type() != fs.ModeNamedPipe {
				t.Errorf("edits is %v, want the FIFO left as it was", fi.Mode())
			} else if c.link != "fifo" && (!fi.IsDir() || fi.Mode().Perm() != 0o700) {
				t.Errorf("edits is %v, want a 0700 dir", fi.Mode())
			}
			if after := map[string]map[string]string{"prompts": readDir(t, filepath.Join(r.home, ".munsu", "prompts")), "out": readDir(t, out)}; !reflect.DeepEqual(after, before) {
				t.Errorf("the link's target changed:\n%v\nwant\n%v", after, before)
			}
			if p, err := os.ReadFile(opened); slices.Contains(c.args, "--editor") && (err != nil || filepath.Dir(strings.TrimSpace(string(p))) != edits) {
				t.Errorf("editor opened %q %v, want a copy in %s", p, err, edits)
			}
			ents, _ := os.ReadDir(edits)
			if c.refusal == "" && len(ents) > 0 {
				t.Errorf("left %s in %s", ents[0].Name(), edits)
			}
			if c.refusal != "" && c.link != "fifo" && (len(ents) != 1 || !strings.Contains(errOut, ents[0].Name())) {
				t.Errorf("kept %v in %s, want the copy %s names", ents, edits, errOut)
			}
		})
	}
}

// TestConfigWritersWaitForLock: the form, init, --editor and --file wait while another
// config.yaml writer holds the home dir's flock, then keep that writer's change. --file checks
// its file under the lock, so a layout removed meanwhile, as layout rm does, refuses it.
func TestConfigWritersWaitForLock(t *testing.T) {
	const other = "max_tasks: 2\nlabels: {lead: other}\n"
	for _, c := range []struct {
		name string
		args []string
		in   string
		code int
		want string
		// layout, when set, is what the other writer does to the user layout the --file names,
		// "removed" or "kept", in place of changing config.yaml.
		layout string
	}{
		// Accessible huh: host 2 = tmux, provider 1 = direct, layout 6 = solo.
		{"form", []string{"config", "edit"}, "2\n1\n6\n", 0, "host: tmux", ""},
		{"init", []string{"init"}, "2\n1\n6\n", 0, "host: tmux", ""},
		{"editor", []string{"config", "edit", "--editor"}, "", 1, "", ""},
		{"file naming a layout removed meanwhile", []string{"config", "edit", "--file", "c.yaml"}, "", 1, "", "removed"},
		{"file naming a layout kept meanwhile", []string{"config", "edit", "--file", "c.yaml"}, "", 0, "", "kept"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, false)
			t.Chdir(t.TempDir())
			cfg := filepath.Join(r.home, ".munsu", "config.yaml")
			write(t, cfg, []byte("max_tasks: 2\n"))
			mine := filepath.Join(r.home, ".munsu", "layouts", "mine.yaml")
			write(t, mine, []byte(mineYAML))
			write(t, "c.yaml", []byte("max_tasks: 2\ndefaults: {layout: mine}\n"))
			if c.in != "" {
				r.a.in, r.a.prompt, r.a.accessible = iotest.OneByteReader(strings.NewReader(c.in)), true, true
			} else {
				dir := t.TempDir()
				write(t, filepath.Join(dir, "ed"), []byte("echo 'max_tasks: 3' > \"$1\"\n"))
				t.Setenv("VISUAL", "sh "+filepath.Join(dir, "ed"))
				r.a.in = strings.NewReader("")
			}
			lk, err := os.Open(filepath.Dir(cfg))
			if err != nil {
				t.Fatal(err)
			}
			syscall.Flock(int(lk.Fd()), syscall.LOCK_EX)
			done := make(chan int)
			go func() { done <- r.run(c.args...) }()
			select {
			case code := <-done:
				t.Fatalf("exit %d while another writer held the lock: %s", code, r.err.String())
			case <-time.After(300 * time.Millisecond):
			}
			kept := "lead: other"
			switch c.layout {
			case "removed":
				os.Remove(mine)
				kept = "max_tasks: 2\n"
			case "kept":
				kept = "layout: mine"
			default:
				write(t, cfg, []byte(other))
			}
			lk.Close()
			code := <-done
			got, _ := os.ReadFile(cfg)
			if code != c.code || !strings.Contains(string(got), kept) || !strings.Contains(string(got), c.want) || c.layout == "removed" && string(got) != kept {
				t.Fatalf("exit %d, want %d and %q in config.yaml:\n%s\n%s", code, c.code, c.want, got, r.err.String())
			}
		})
	}
}

// TestConfigShowGolden: the TTY view at 80 and 120 columns of a config with a project under
// $HOME that takes every default and one that sets its keys under a long path; JSON prints the
// effective value of each key with its source.
func TestConfigShowGolden(t *testing.T) {
	const cfg = "defaults: {host: tmux, layout: solo, roles: {reviewer: {harness: [pi, claude], effort: high}}}\nlabels: {lead: general}\nmax_load: 2\n" +
		"prompts: [{file: rules.md, roles: [soldier]}]\nprojects:\n  app: {path: $HOME/src/app}\n" +
		"  scratch: {path: /private/var/folders/ld/_87cbjv92b97mzw2z2g_z0dr0000gp/T/tmp.RgCs6zv0bd, base: dev, roles: {soldier: {model: opus}}, " +
		"layout: council-review, fence: \"off\", fence_roles: {reviewer: \"off\"}, cache_env: [GOCACHE]}\n"
	for _, c := range []struct {
		name  string
		tty   bool
		width int
	}{{"config-show-80.tty.golden", true, 80}, {"config-show-120.tty.golden", true, 120}, {"config-show.json.golden", false, 0}} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.tty)
			r.a.width = c.width
			r.fixture(t)
			write(t, filepath.Join(r.home, ".munsu", "config.yaml"), []byte(strings.ReplaceAll(cfg, "$HOME", r.home)))
			if code := r.run("config", "show"); code != 0 {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			golden(t, c.name, strings.ReplaceAll(r.out.String(), r.home, "$HOME"))
		})
	}
}

func TestDoctorGolden(t *testing.T) {
	for _, c := range []struct {
		name         string
		width        int
		tty, failing bool
	}{
		{"config-doctor.json.golden", 0, false, false},
		{"config-doctor-80.tty.golden", 80, true, true},
		{"config-doctor-120.tty.golden", 120, true, true},
		{"config-doctor-120.color.golden", 120, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if strings.HasSuffix(c.name, ".color.golden") {
				t.Setenv("CLICOLOR_FORCE", "1")
				t.Setenv("COLORTERM", "truecolor")
				t.Setenv("TERM", "xterm-256color")
			}
			r := newRig(t, c.tty)
			r.fixture(t)
			r.a.width = c.width
			if c.failing {
				// Project x's name carries an OSC 52 that no render may pass on.
				write(t, filepath.Join(r.home, ".munsu", "config.yaml"), []byte("labels: {lead: general}\ndefaults: {host: tmux}\n"+
					`projects: {app: {path: /src/app}, web: {path: /src/web, worktree: nope}, "x\e]52;c;cGF3bmVk\a": {path: /src/x}}`+"\n"))
				os.Remove(filepath.Join(r.home, ".munsu", "watch.beat"))
			}
			if code := r.run("doctor"); code != map[bool]int{true: 1}[c.failing] {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			golden(t, c.name, strings.ReplaceAll(r.out.String(), r.home, "$HOME"))
		})
	}
}

// TestDoctorOptInNote: the reader opt-in note names the real project and the init flags, and
// wraps at spaces, so no flag breaks at its hyphens; several projects get a note each. It
// names each reader role of any layout, a user's included, that lacks its opt-in, and the
// writers' step only while they lack their opt-in, fence off or a disabled isolation plugin.
func TestDoctorOptInNote(t *testing.T) {
	const others = "advisor: \"off\", reviewer: \"off\", scout: \"off\""
	for _, c := range []struct {
		name, projects, want string
		// disabled installs the isolation plugin iso and records the Human's disable of it.
		disabled bool
	}{
		{"one project", "{app: {path: /src/app}}", "--project app --fence off", false},
		{"two projects", "{app: {path: /src/app}, web: {path: /src/web}}", "web: no active isolation plugin, so its seats run unfenced with full credentials; writers start only with munsu init --project web --fence off", false},
		{"user layout reader without opt-in", "{app: {path: /src/app, fence: \"off\", fence_roles: {" + others + "}}}",
			"full credentials; reader role checker starts only with munsu init --project app --fence-role checker=off.", false},
		{"user layout reader opted in", "{app: {path: /src/app, fence: \"off\", fence_roles: {checker: \"off\", " + others + "}}}", "full credentials.", false},
		{"writers opted in by the disabled isolation plugin", "{app: {path: /src/app, fence_roles: {checker: \"off\", " + others + "}}}", "full credentials.", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, true)
			r.a.width = 80
			r.fixture(t)
			write(t, filepath.Join(r.home, ".munsu", "layouts", "lay2.yaml"), []byte("name: lay2\nroles:\n  coder: {count: 1, access: write, hand_in: true, prompt: soldier.md}\n  checker: {count: 2, access: read, prompt: reviewer.md}\n"))
			cfg := "defaults: {host: tmux}\nprojects: " + c.projects + "\n"
			if c.disabled {
				r.installIso(t, "iso")
				cfg += "plugins: {disabled: [iso]}\n"
			}
			write(t, filepath.Join(r.home, ".munsu", "config.yaml"), []byte(cfg))
			r.run("doctor")
			out := r.out.String()
			if flat := strings.Join(strings.Fields(strings.NewReplacer("│", " ").Replace(out)), " "); !strings.Contains(flat, c.want) {
				t.Errorf("no %q in\n%s", c.want, out)
			}
			for _, l := range strings.Split(out, "\n") {
				if body := strings.TrimRight(strings.Trim(l, "│ "), " "); strings.HasSuffix(body, "-") {
					t.Errorf("a flag breaks at a hyphen: %q in\n%s", l, out)
				}
			}
		})
	}
}

// TestRepoProjectSymlink: init inside a project's checkout finds the project whether
// config.yaml records its real path or a symlink to it, and adds no second project.
func TestRepoProjectSymlink(t *testing.T) {
	for _, link := range []bool{true, false} {
		r := newRig(t, false)
		repo, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
			t.Fatalf("%s %v", out, err)
		}
		path := repo
		if link {
			path = filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(repo, path); err != nil {
				t.Fatal(err)
			}
		}
		write(t, filepath.Join(r.home, ".munsu", "config.yaml"), []byte("defaults: {host: tmux, worktree: direct, layout: solo}\nlabels: {lead: general}\nprojects: {app: {path: "+path+"}}\n"))
		if err := os.Mkdir(filepath.Join(repo, "sub"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Chdir(filepath.Join(path, "sub"))
		if code := r.run("init"); code != 0 || !strings.Contains(r.out.String(), `"project": "app"`) || !strings.Contains(r.out.String(), `"changed": false`) {
			t.Errorf("link %v: exit %d\n%s%s", link, code, r.out.String(), r.err.String())
		}
	}
}
