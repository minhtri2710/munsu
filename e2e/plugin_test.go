package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/pane"
	"go.yaml.in/yaml/v3"
)

var fakeHooks = []string{"start", "done", "tick", "stop", "doctor", "worktree"}

// fakePlugin is the e2e plugin, run by TestMain when munsu calls this binary as
// "<exec> hook <name>" or "<exec> command <name>". Its name is its dir's. It logs each call
// to the shared plugins/calls.log as "<name> <event> <plugin>", a command's followed by its
// context as JSON, and answers ok. Its done pushes the hand-in to the remote in its config.
// Its worktree is the core git-worktree provider's acquire, inspect and release.
// Its land command fast-forwards the base branch in the primary to the last PASS round's
// sha and answers then: stop. Files in its dir change one call:
//   - fail.<name> exits 1, and fail.<name>.once does so once;
//   - hang.<name> writes the plugin's pid to pid and then sleeps a minute;
//   - nomerge makes land answer without merging;
//   - retry.done.once answers retry once;
//   - kill-watcher-at-done kills the watcher once, before done answers.
func fakePlugin() int {
	var in struct {
		Hook, Command, Event string
		Context              map[string]any
		Config               map[string]string
		GitArgv              []string `json:"git_argv"`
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
	name, call, line := filepath.Base(dir), in.Hook, ""
	if in.Command != "" {
		data, _ := json.Marshal(in.Context)
		call, line = in.Command, " "+string(data)
	}
	fmt.Fprintf(f, "%s %s %s%s\n", call, in.Event, name, line)
	f.Close()
	if _, err := os.Lstat("fail." + call); err == nil || os.Remove("fail."+call+".once") == nil {
		fmt.Fprintln(os.Stderr, "fail."+call)
		return 1
	}
	if _, err := os.Lstat("hang." + call); err == nil {
		if err := os.WriteFile("pid.tmp", []byte(strconv.Itoa(os.Getpid())), 0o600); err == nil {
			os.Rename("pid.tmp", "pid")
		}
		time.Sleep(time.Minute)
	}
	git := func(args ...string) error {
		out, err := exec.Command("git", append(slices.Clone(in.GitArgv), args...)...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
		return nil
	}
	out := map[string]any{"ok": true}
	switch call {
	case "worktree":
		data, _ := json.Marshal(in.Context)
		var c struct {
			Op, Path string
			Spec     struct {
				Primary, Dest, Branch, Base, Sha string
				Reader                           bool
			}
			Tree struct {
				Path      string
				CommonDir string `json:"common_dir"`
			}
		}
		if err := json.Unmarshal(data, &c); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		var err error
		switch c.Op {
		case "acquire":
			args := []string{"-C", c.Spec.Primary, "worktree", "add", "-b", c.Spec.Branch, "--", c.Spec.Dest, c.Spec.Base}
			if c.Spec.Reader {
				args = []string{"-C", c.Spec.Primary, "worktree", "add", "--force", "--detach", "--", c.Spec.Dest, c.Spec.Sha}
			}
			err, c.Path = git(args...), c.Spec.Dest
		case "release":
			err = git("-C", c.Tree.CommonDir, "worktree", "remove", "--force", "--", c.Tree.Path)
		}
		if err == nil && c.Op != "release" {
			var dirs []byte
			dirs, err = exec.Command("git", append(slices.Clone(in.GitArgv), "-C", c.Path, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")...).Output()
			d := strings.Split(strings.TrimSpace(string(dirs)), "\n")
			if err == nil && len(d) == 2 {
				out["path"], out["git_dir"], out["common_dir"] = c.Path, d[0], d[1]
			}
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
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
	case "doctor":
		out["checks"] = []string{name + " ok"}
	case "land":
		data, _ := json.Marshal(in.Context)
		var c struct {
			Primary string
			Rounds  []struct{ Sha, Outcome string }
		}
		if err := json.Unmarshal(data, &c); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		sha := ""
		for _, rd := range c.Rounds {
			if rd.Outcome == "PASS" {
				sha = rd.Sha
			}
		}
		if _, err := os.Lstat("nomerge"); err != nil {
			if err := git("-C", c.Primary, "merge", "-q", "--ff-only", sha); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
		}
		out["then"] = "stop"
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

// install puts the fake plugin, a copy of this test binary, in plugins/<name>/. Only the
// one named fake declares land, so fake and fake2 enable side by side without a collision.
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
	manifest := fmt.Sprintf("name: %s\nversion: 1\nexec: fake\nhooks: [%s]\nconfig: {remote: string}\nplatforms: [darwin, linux]\n",
		name, strings.Join(fakeHooks, ", "))
	if name == "fake" {
		manifest += "commands: [land]\n"
	}
	r.write("h/.munsu/plugins/"+name+"/plugin.yaml", manifest)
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

// TestFullLoop is the full loop with a fake plugin on every hook. done is keyed by the hand-in
// request and pushes the hand-in to the bare remote and its notice
// reaches the lead, tick sets the status ls shows, and stop runs the apply.
func TestFullLoop(t *testing.T) {
	hosts(t, func(t *testing.T, r *rig) {
		r.plugin()
		r.must("start", "full1", "-m", strings.Join([]string{
			"soldier: printf 'full\\n' > full.txt && git add full.txt && git commit -qm full && munsu done -m full",
			`reviewer: [ "$(cat full.txt)" = full ] && munsu done PASS -m "full.txt says full" || munsu done FAIL -m "full.txt is wrong"`,
		}, "\n"))
		r.waitFor("round 1 outcome", 2*time.Minute, func() bool { o, _ := r.outcome("full1", 1); return o != "" })
		const branch = "munsu/full1-soldier-1"
		o, sha := r.outcome("full1", 1)
		if pushed := r.git(r.root, "--git-dir", "remote.git", "rev-parse", "refs/heads/"+branch); o != "PASS" || pushed != sha {
			t.Fatalf("round 1 %s at %s, remote branch at %s\n%s", o, sha, pushed, r.evidence())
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
		reqs, _ := filepath.Glob(r.path("h", ".munsu", "tasks", "full1", "seats", "soldier-1", "files", "*.md"))
		if len(reqs) != 1 {
			t.Fatalf("hand-in requests %v", reqs)
		}
		req := strings.TrimSuffix(filepath.Base(reqs[0]), ".md")
		r.git(r.repo, "merge", "-q", "--no-edit", sha)
		r.must("stop", "full1")
		calls := read(r.path("h", ".munsu", "plugins", "calls.log"))
		for _, want := range []string{"start " + uuid + "/start/create fake", "done " + uuid + "/done/" + req + " fake", "tick " + uuid + "/tick/",
			"stop " + uuid + "/stop/apply fake"} {
			if !strings.Contains(calls, want) {
				t.Errorf("no plugin call %q in:\n%s", want, calls)
			}
		}
	})
}

// TestPluginCommand runs the fake plugin's land command on a task whose round 1 passed. land
// answers ok with then: stop; the stop keeps its own refusal while the round is not on main,
// and stops the task once land has merged it. Each run is a new event.
func TestPluginCommand(t *testing.T) {
	hosts(t, func(t *testing.T, r *rig) {
		r.plugin()
		r.must("start", "pc1", "-m", strings.Join([]string{
			"soldier: printf 'pc\\n' > pc.txt && git add pc.txt && git commit -qm pc && munsu done -m pc",
			"reviewer: munsu done PASS -m pc",
		}, "\n"))
		r.waitFor("round 1 outcome", 2*time.Minute, func() bool { o, _ := r.outcome("pc1", 1); return o != "" })
		const branch = "munsu/pc1-soldier-1"
		o, sha := r.outcome("pc1", 1)
		if o != "PASS" {
			t.Fatalf("round 1 %s\n%s", o, r.evidence())
		}
		uuid := r.uuid("pc1")
		key := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
		var events []string
		for _, tc := range []struct {
			name  string
			merge bool
		}{
			{"stop refuses while land leaves the round off main", false},
			{"land merges the round and the task stops", true},
		} {
			nomerge := r.path("h", ".munsu", "plugins", "fake", "nomerge")
			if tc.merge {
				if err := os.Remove(nomerge); err != nil {
					t.Fatal(err)
				}
			} else {
				r.write("h/.munsu/plugins/fake/nomerge", "")
			}
			out, err := r.munsu("land", "pc1")
			var res struct {
				Plugin, Command, Task, Event string
				OK, Stopped                  bool
			}
			if jerr := json.Unmarshal([]byte(out), &res); jerr != nil || !res.OK || res.Plugin != "fake" || res.Command != "land" ||
				res.Task != "pc1" || res.Stopped != tc.merge {
				t.Fatalf("%s: stdout %q (%v), err %v", tc.name, out, jerr, err)
			}
			if tc.merge && err != nil || !tc.merge && (err == nil || !strings.Contains(err.Error(), "exit status 1") || !strings.Contains(err.Error(), "munsu stop pc1 --discard")) {
				t.Fatalf("%s: %v", tc.name, err)
			}
			calls := r.calls("land " + uuid + "/land/")
			if len(calls) != len(events)+1 {
				t.Fatalf("%s: land calls %q", tc.name, calls)
			}
			f := strings.SplitN(calls[len(calls)-1], " ", 4)
			var ctx struct {
				Branch string
				Rounds []struct {
					N            int
					Sha, Outcome string
				}
			}
			if len(f) != 4 || f[1] != res.Event || f[2] != "fake" || !key.MatchString(strings.TrimPrefix(f[1], uuid+"/land/")) || slices.Contains(events, f[1]) {
				t.Fatalf("%s: land call %q after events %q, munsu reported %q", tc.name, calls[len(calls)-1], events, res.Event)
			}
			events = append(events, f[1])
			if err := json.Unmarshal([]byte(f[3]), &ctx); err != nil || ctx.Branch != branch || len(ctx.Rounds) != 1 ||
				ctx.Rounds[0].N != 1 || ctx.Rounds[0].Sha != sha || ctx.Rounds[0].Outcome != "PASS" {
				t.Fatalf("%s: land context %s: %v", tc.name, f[3], err)
			}
			if main := r.git(r.repo, "rev-parse", "main"); (main == sha) != tc.merge {
				t.Fatalf("%s: main at %s, round 1 at %s", tc.name, main, sha)
			}
			if _, live := r.task("pc1"); live == tc.merge {
				t.Fatalf("%s: pc1 live %v", tc.name, live)
			}
		}
		why, _ := filepath.Glob(r.path("h", ".munsu", "tasks", ".done", "pc1.*", "stop-reason"))
		if len(why) != 1 || strings.TrimSpace(read(why[0])) != `plugin "fake" "land"` {
			t.Fatalf("stop-reason files %v", why)
		}
	})
}
