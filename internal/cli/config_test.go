package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

// TestConfigRefusals holds each config edit refusal's blocking row and its nearest valid row.
// A row with in runs the form on a terminal; a row with editor runs --editor with $EDITOR
// writing that file. A refused row leaves config.yaml as it was.
func TestConfigRefusals(t *testing.T) {
	const prompts = "prompts: [{file: rules.md, roles: [soldier]}]\n"
	const project = "projects: {app: {path: /src/app}}\n"
	for _, c := range []struct {
		name, config, in, editor string
		files                    map[string]string
		args                     []string
		refusal, wrote           string
	}{
		{"form without a terminal", "", "", "", nil, nil,
			"munsu config edit asks in a form on a terminal; run it in one, or run munsu config edit --editor", ""},
		// Accessible huh: host 2 = tmux, provider 2 = git-worktree, layout 6 = solo.
		{"form on a terminal", "", "2\n2\n6\n", "", nil, nil, "", "worktree: git-worktree"},
		{"form for an unknown project", project, "1\n", "", nil, []string{"--project", "web"},
			`no project \"web\" in config.yaml; list them with munsu config show`, ""},
		// Project keys: host 3 = tmux, provider 1 = default, layout 1 = default, fence 2 = off.
		{"form for a known project", project, "3\n1\n1\n2\n", "", nil, []string{"--project", "app"}, "", "fence: \"off\""},
		{"editor adds an error check reports", "", "", prompts, nil, []string{"--editor"},
			"config.yaml not written; munsu check would report new errors:\\n$HOME/.munsu/config.yaml: prompts[0] (rules.md): rules.md is not in $HOME/.munsu/prompts/; add it there, or drop it from prompts with munsu config edit", ""},
		{"editor keeps an error check already reports", prompts, "", prompts + "max_tasks: 3\n", nil, []string{"--editor"}, "", "max_tasks: 3"},
		{"form with a plugin quarantined before", "plugins: {enabled: [p1]}\n", "2\n2\n6\n", "",
			map[string]string{"plugins/p1/plugin.yaml": "name: p1\nhooks: [doctor]\n"}, nil, "", "host: tmux"},
		{"form with a config that does not parse", "projects: [\n", "", "", nil, nil,
			"$HOME/.munsu/config.yaml: yaml: line 1: did not find expected node content; fix it with munsu config edit --editor, then run munsu check", ""},
		{"editor fixes a config that does not parse", "projects: [\n", "", "max_tasks: 3\n", nil, []string{"--editor"}, "", "max_tasks: 3"},
		{"form with a negative max_load", "max_load: -1\n", "", "", nil, nil,
			"$HOME/.munsu/config.yaml: max_load -1 is not a number >= 0; set a load per CPU such as 2, or remove it; fix it with munsu config edit --editor, then run munsu check\"", ""},
		{"form with config.yaml a directory", "", "", "", map[string]string{"config.yaml/x": ""}, nil,
			"read $HOME/.munsu/config.yaml: is a directory; make it a readable file, then run munsu check\"", ""},
		{"editor fixes a negative max_load", "max_load: -1\n", "", "max_load: 2\n", nil, []string{"--editor"}, "", "max_load: 2"},
		{"editor unset", "", "", "", nil, []string{"--editor"},
			"--editor opens $VISUAL or $EDITOR and neither is set; set one, or run munsu config edit", ""},
		{"editor set", "", "", "max_tasks: 3\n", nil, []string{"--editor"}, "", "max_tasks: 3"},
		{"editor writes an unknown key", "", "", "max_lode: 3\n", nil, []string{"--editor"}, "field max_lode not found", ""},
		{"editor writes a known key", "", "", "max_load: 3\n", nil, []string{"--editor"}, "", "max_load: 3"},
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
			t.Setenv("TMPDIR", t.TempDir())
			if c.editor != "" {
				dir := t.TempDir()
				write(t, filepath.Join(dir, "new.yaml"), []byte(c.editor))
				write(t, filepath.Join(dir, "ed"), []byte("cp "+filepath.Join(dir, "new.yaml")+" \"$1\"\n"))
				t.Setenv("EDITOR", "sh "+filepath.Join(dir, "ed"))
				r.a.in = strings.NewReader("")
			}
			if c.in != "" {
				r.a.in, r.a.prompt, r.a.accessible = iotest.OneByteReader(strings.NewReader(c.in)), true, true
			}
			code := r.run(append([]string{"config", "edit"}, c.args...)...)
			got, _ := os.ReadFile(cfg)
			if c.refusal != "" {
				if errOut := strings.ReplaceAll(r.err.String(), r.home, "$HOME"); code != 1 || !strings.Contains(errOut, c.refusal) {
					t.Errorf("exit %d, want 1 and %q in %s", code, c.refusal, errOut)
				}
				if string(got) != c.config {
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

// TestConfigEditorKeepsRefusedEdit: a refused --editor edit stays in the temp copy it names.
func TestConfigEditorKeepsRefusedEdit(t *testing.T) {
	r := newRig(t, false)
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	write(t, filepath.Join(dir, "ed"), []byte("echo 'max_lode: 3' > \"$1\"\n"))
	t.Setenv("VISUAL", "sh "+filepath.Join(dir, "ed"))
	r.a.in = strings.NewReader("")
	if code := r.run("config", "edit", "--editor"); code != 1 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	_, after, _ := strings.Cut(r.err.String(), "your edit is kept in ")
	kept, _, _ := strings.Cut(after, ";")
	data, err := os.ReadFile(kept)
	if err != nil || filepath.Dir(kept) != dir || string(data) != "max_lode: 3\n" {
		t.Fatalf("kept copy %q: %q %v", kept, data, err)
	}
}

func TestConfigShowGolden(t *testing.T) {
	for _, c := range []struct {
		name string
		tty  bool
	}{{"config-show.tty.golden", true}, {"config-show.json.golden", false}} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.tty)
			r.fixture(t)
			if code := r.run("config", "show"); code != 0 {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			golden(t, c.name, strings.ReplaceAll(r.out.String(), r.home, "$HOME"))
		})
	}
}

func TestDoctorGolden(t *testing.T) {
	for _, c := range []struct {
		name string
		tty  bool
	}{{"config-doctor.tty.golden", true}, {"config-doctor.json.golden", false}} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.tty)
			r.fixture(t)
			if code := r.run("doctor"); code != 0 {
				t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
			}
			golden(t, c.name, strings.ReplaceAll(r.out.String(), r.home, "$HOME"))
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
