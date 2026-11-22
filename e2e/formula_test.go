package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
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
			f := decode(r.must("formula", "run", "diamond", "--project", "app", "--var", "topic=checkout"))
			a, b, c, d := f.Steps[0].Task, f.Steps[1].Task, f.Steps[2].Task, f.Steps[3].Task
			wait := func(state string, want ...string) run {
				var status run
				r.waitFor("formula "+f.ID+" "+state, 20*time.Second, func() bool {
					status = decode(r.must("formula", "status", f.ID))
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
