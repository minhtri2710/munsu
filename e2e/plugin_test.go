package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
	"go.yaml.in/yaml/v3"
)

var fakeHooks = []string{"start", "spawn_wrap", "seat_probe", "done", "tick", "stop", "doctor"}

// fakePlugin is the e2e plugin, run by TestMain when munsu calls this binary as
// "<exec> hook <name>". Its name is its dir's. It logs each call to the shared
// plugins/calls.log as "<hook> <event> <phase> <plugin>" and answers ok. Its done pushes the
// hand-in to the remote in its config, and its stop check reports the work merged once
// that remote's main holds every branch. Files in its dir change one call:
//   - fail.<hook> (fail.stop.<phase> for stop) exits 1, and fail.<...>.once does so once;
//   - retry.done.once answers retry once;
//   - env.<KEY> adds KEY to the spawn_wrap env;
//   - kill-watcher-at-done kills the watcher once, before done answers.
func fakePlugin() int {
	var in struct {
		Hook, Event string
		Context     map[string]any
		Config      map[string]string
		GitArgv     []string `json:"git_argv"`
	}
	dir, err := os.Getwd()
	if err == nil {
		err = json.NewDecoder(os.Stdin).Decode(&in)
	}
	var f *os.File
	if err == nil {
		f, err = os.OpenFile(filepath.Join(filepath.Dir(dir), "calls.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	name := filepath.Base(dir)
	fmt.Fprintf(f, "%s %s %v %s\n", in.Hook, in.Event, in.Context["phase"], name)
	f.Close()
	key := in.Hook
	if p, ok := in.Context["phase"].(string); ok {
		key += "." + p
	}
	if _, err := os.Lstat("fail." + key); err == nil || os.Remove("fail."+key+".once") == nil {
		fmt.Fprintln(os.Stderr, "fail."+key)
		return 1
	}
	git := func(args ...string) error {
		out, err := exec.Command("git", append(slices.Clone(in.GitArgv), args...)...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
		return nil
	}
	out := map[string]any{"ok": true}
	switch in.Hook {
	case "start":
		out["plugin_data"] = map[string]any{name: in.Context["task"]}
	case "spawn_wrap":
		env := map[string]string{strings.ToUpper(name) + "_PLUGIN": "1"}
		extra, _ := filepath.Glob("env.*")
		for _, e := range extra {
			env[strings.TrimPrefix(e, "env.")] = "1"
		}
		out["env"] = env
		out["gitconfig"] = []map[string]string{{"key": name + ".plugin", "value": "1"}}
	case "done":
		if os.Remove("retry.done.once") == nil {
			out = map[string]any{"retry": true}
			break
		}
		sha, _ := in.Context["sha"].(string)
		branch, _ := in.Context["branch"].(string)
		primary, _ := in.Context["primary"].(string)
		if err := git("-C", primary, "push", "-q", in.Config["remote"], sha+":refs/heads/"+branch); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		out["notices"] = []map[string]string{{"kind": "pushed", "to": "lead", "text": name + " pushed " + sha}}
		if os.Remove("kill-watcher-at-done") == nil {
			if err := killWatcher(os.Getenv("HOME")); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
		}
	case "tick":
		out["status"] = name + " ok"
	case "stop":
		if in.Context["phase"] == "check" {
			bs, _ := in.Context["branches"].([]any)
			merged := len(bs) > 0
			for _, b := range bs {
				merged = merged && git("--git-dir", in.Config["remote"], "merge-base", "--is-ancestor", "refs/heads/"+fmt.Sprint(b), "refs/heads/main") == nil
			}
			out["merged"] = merged
		}
	case "doctor":
		out["checks"] = []string{name + " ok"}
	}
	json.NewEncoder(os.Stdout).Encode(out)
	return 0
}

// watcher returns the watcher of the munsu home under home, once its beat proves it runs.
func watcher(home string) (pane.Ident, error) {
	var beat struct{ Ident pane.Ident }
	data, err := os.ReadFile(filepath.Join(home, ".munsu", "watch.beat"))
	if err == nil {
		err = yaml.Unmarshal(data, &beat)
	}
	if err == nil && state(beat.Ident) != pane.Alive {
		err = fmt.Errorf("watcher pid %d is not proven to run", beat.Ident.PID)
	}
	return beat.Ident, err
}

// killWatcher kills the proven watcher of the munsu home under home and waits until it is
// gone.
func killWatcher(home string) error {
	id, err := watcher(home)
	if err == nil {
		err = syscall.Kill(id.PID, syscall.SIGKILL)
	}
	for err == nil && state(id) == pane.Alive {
		time.Sleep(20 * time.Millisecond)
	}
	return err
}

// install puts the fake plugin, a copy of this test binary, in plugins/<name>/.
func (r *rig) install(name string) {
	r.t.Helper()
	self, err := os.Executable()
	if err != nil {
		r.t.Fatal(err)
	}
	src, err := os.Open(self)
	if err != nil {
		r.t.Fatal(err)
	}
	defer src.Close()
	r.write("h/.munsu/plugins/"+name+"/plugin.yaml", fmt.Sprintf("name: %s\nversion: 1\nexec: fake\nhooks: [%s]\nconfig: {remote: string}\nplatforms: [darwin, linux]\n",
		name, strings.Join(fakeHooks, ", ")))
	dst, err := os.OpenFile(r.path("h", ".munsu", "plugins", name, "fake"), os.O_CREATE|os.O_WRONLY, 0o755)
	if err == nil {
		_, err = io.Copy(dst, src)
	}
	if err == nil {
		err = dst.Close()
	}
	if err != nil {
		r.t.Fatal(err)
	}
}

// plugin installs the fake plugin and enables it for every project.
func (r *rig) plugin() {
	r.t.Helper()
	r.install("fake")
	r.must("plugin", "enable", "fake")
}

// TestFullLoop is the full loop with a fake plugin on every hook. The spawn_wrap env and
// gitconfig reach the seat, start's plugin_data is kept, done is keyed by the hand-in
// request and pushes the hand-in to the bare remote and its notice
// reaches the lead, tick sets the status ls shows, and stop holds the work until the
// remote's main holds it, then runs the apply.
func TestFullLoop(t *testing.T) {
	hosts(t, func(t *testing.T, r *rig) {
		r.plugin()
		r.must("start", "full1", "-m", strings.Join([]string{
			`soldier: printf '%s %s\n' "$FAKE_PLUGIN" "$(git config --get fake.plugin)" > "$FAKE_DIR/wrap"`,
			"soldier: printf 'full\\n' > full.txt && git add full.txt && git commit -qm full && munsu done -m full",
			`reviewer: [ "$(cat full.txt)" = full ] && munsu done PASS -m "full.txt says full" || munsu done FAIL -m "full.txt is wrong"`,
		}, "\n"))
		r.waitFor("round 1 outcome", 2*time.Minute, func() bool { o, _ := r.outcome("full1", 1); return o != "" })
		const branch = "munsu/full1-soldier-1"
		o, sha := r.outcome("full1", 1)
		if pushed := r.git(r.root, "--git-dir", "remote.git", "rev-parse", "refs/heads/"+branch); o != "PASS" || pushed != sha {
			t.Fatalf("round 1 %s at %s, remote branch at %s\n%s", o, sha, pushed, r.evidence())
		}
		if got := read(r.fake("full1", "soldier-1", "wrap")); got != "1 1\n" {
			t.Fatalf("the soldier saw FAKE_PLUGIN and fake.plugin as %q", got)
		}
		var inbox string
		r.waitFor("the plugin's notice to the lead", 30*time.Second, func() bool {
			inbox += r.must("inbox")
			return strings.Contains(inbox, "pushed "+sha)
		})
		r.waitFor("the tick status in ls", 45*time.Second, func() bool {
			tk, _ := r.task("full1")
			return slices.ContainsFunc(tk.Plugins, func(p plugin) bool { return p.Name == "fake" && p.Status == "fake ok" })
		})
		uuid := r.uuid("full1")
		var tk struct {
			PluginData map[string]map[string]string `yaml:"plugin_data"`
		}
		if err := yaml.Unmarshal([]byte(read(r.path("h", ".munsu", "tasks", "full1", "task.yaml"))), &tk); err != nil || tk.PluginData["fake"]["fake"] != "full1" {
			t.Fatalf("task.yaml plugin_data %v: %v", tk.PluginData, err)
		}
		reqs, _ := filepath.Glob(r.path("h", ".munsu", "tasks", "full1", "seats", "soldier-1", "files", "*.md"))
		if len(reqs) != 1 {
			t.Fatalf("hand-in requests %v", reqs)
		}
		req := strings.TrimSuffix(filepath.Base(reqs[0]), ".md")
		for _, tc := range []struct {
			name           string
			merge, refused bool
		}{
			{"stop holds work the remote has not merged", false, true},
			{"stop once the remote's main holds it", true, false},
		} {
			if tc.merge {
				r.git(r.root, "--git-dir", "remote.git", "update-ref", "refs/heads/main", sha)
			}
			_, err := r.munsu("stop", "full1")
			if (err != nil) != tc.refused || tc.refused && !strings.Contains(err.Error(), "--discard") {
				t.Fatalf("%s: %v", tc.name, err)
			}
		}
		calls := read(r.path("h", ".munsu", "plugins", "calls.log"))
		for _, want := range []string{"start " + uuid + "/start/create <nil>", "spawn_wrap " + uuid + "/spawn_wrap/soldier-1.1 <nil>",
			"seat_probe " + uuid + "/seat_probe/soldier-1.1 <nil>", "done " + uuid + "/done/" + req + " <nil> fake", "tick " + uuid + "/tick/",
			"stop " + uuid + "/stop/check check", "stop " + uuid + "/stop/apply apply"} {
			if !strings.Contains(calls, want) {
				t.Errorf("no plugin call %q in:\n%s", want, calls)
			}
		}
	})
}
