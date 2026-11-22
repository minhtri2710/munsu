package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFormulaDiamond(t *testing.T) {
	t.Parallel()
	present(t, "tmux")
	r := newRig(t, "tmux")
	data, err := os.ReadFile(filepath.Join("testdata", "diamond.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	r.write(munsuOf(r.home).Formulas("diamond.yaml"), string(data))
	solo := read(munsuOf(r.home).Layouts("solo.yaml"))
	bare := strings.NewReplacer("name: solo", "name: bare", "harness: fake, ", "").Replace(solo)
	r.write(munsuOf(r.home).Layouts("bare.yaml"), bare)
	caller := r.path("caller", "fake")
	r.write(caller, "\"$@\"\n")
	type step struct{ ID, Task, State, Error string }
	type run struct {
		ID, State string
		Steps     []step
	}
	decode := func(out string) run {
		var result run
		if err := json.Unmarshal([]byte(out), &result); err != nil || result.ID == "" || len(result.Steps) != 4 {
			t.Fatalf("formula printed %s (%v)", out, err)
		}
		return result
	}
	for _, tc := range []struct {
		name, state string
		stop        []string
	}{
		{"finish", "done", nil},
		{"discard", "failed", []string{"--discard"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub := *r
			sub.t = t
			r := &sub
			args := []string{"formula", "run", "diamond", "--project", "app", "--var", "topic=checkout", "--var", "layout=bare"}
			var f run
			if tc.state == "done" {
				cmd := exec.Command("/bin/sh", append([]string{caller, r.path("bin", "munsu")}, append(args, "--json")...)...)
				cmd.Env, cmd.Dir = r.env, r.repo
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("formula run from fake: %v\n%s", err, out)
				}
				f = decode(string(out))
			} else {
				f = decode(r.must(append(args, "--harness", "fake")...))
			}
			a, b, c, d := f.Steps[0].Task, f.Steps[1].Task, f.Steps[2].Task, f.Steps[3].Task
			wait := func(state string, want ...string) run {
				var status run
				r.waitFor("formula "+f.ID+" "+state, 20*time.Second, func() bool {
					status = decode(r.must("formula", "status", f.ID))
					if status.State == "failed" && state != "failed" {
						t.Fatalf("formula failed: %+v", status.Steps)
					}
					for i, s := range status.Steps {
						if s.State != want[i] {
							return false
						}
					}
					return status.State == state
				})
				return status
			}
			noTask := func(id string) {
				if _, ok := r.task(id); ok {
					t.Fatalf("task %s started before its dependencies completed", id)
				}
			}
			wait("running", "running", "pending", "pending", "pending")
			type queueItem struct {
				ID    string
				After []string
			}
			var queued []queueItem
			out := r.must("queue")
			if err := json.Unmarshal([]byte(out), &queued); err != nil {
				t.Fatalf("queue printed %s (%v)", out, err)
			}
			for id, after := range map[string][]string{b: {a}, c: {a}, d: {b, c}} {
				i := slices.IndexFunc(queued, func(k queueItem) bool { return k.ID == id })
				if i < 0 || !slices.Equal(queued[i].After, after) {
					t.Fatalf("queue %s: want %s after %v", out, id, after)
				}
			}
			noTask(b)
			noTask(c)
			noTask(d)
			r.waitFor("parameterized brief to run", 20*time.Second, func() bool {
				return read(r.fake(a, "soldier-1", "out")) == "prepare checkout\n"
			})
			if tc.state == "done" {
				r.killWatcher()
				wait("running", "running", "pending", "pending", "pending")
			}
			r.must(append([]string{"stop", a}, tc.stop...)...)
			if tc.state == "failed" {
				status := wait("failed", "failed", "blocked", "blocked", "blocked")
				if status.Steps[0].Error == "" {
					t.Fatal("failed step has no reason")
				}
				noTask(b)
				noTask(c)
				noTask(d)
				return
			}
			wait("running", "done", "running", "running", "pending")
			noTask(d)
			r.must("stop", b)
			wait("running", "done", "done", "running", "pending")
			noTask(d)
			r.must("stop", c)
			wait("running", "done", "done", "done", "running")
			r.waitFor("join brief to run", 20*time.Second, func() bool {
				return read(r.fake(d, "soldier-1", "out")) == "summarize checkout\n"
			})
			r.must("stop", d)
			wait("done", "done", "done", "done", "done")
		})
	}
}
