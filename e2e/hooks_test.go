package e2e

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

type doctorCheck struct {
	Name, Detail string
	OK           bool
}

// order returns, per event id in calls.log, the plugins called in order.
func (r *rig) order() map[string][]string {
	out := map[string][]string{}
	for _, l := range r.calls("") {
		if f := strings.Fields(l); len(f) == 3 {
			out[f[1]] = append(out[f[1]], f[2])
		}
	}
	return out
}

// TestHookOrder: hooks run in the order of the global plugins list, then the project's,
// and a plugin on both lists runs once, at its global position. Both plugins see every
// hook of a full loop.
func TestHookOrder(t *testing.T) {
	hosts(t, func(t *testing.T, r *rig) {
		r.install("fake")
		r.install("fake2")
		r.must("plugin", "enable", "fake2")
		r.must("plugin", "enable", "fake", "--project", "app")
		r.must("plugin", "enable", "fake2", "--project", "app")
		r.must("start", "ord1", "-m", strings.Join([]string{
			"soldier: printf 'o\\n' > o.txt && git add o.txt && git commit -qm o && munsu done -m o",
			"reviewer: munsu done PASS -m ok",
		}, "\n"))
		uuid := r.uuid("ord1")
		r.waitFor("round 1 outcome", 2*time.Minute, func() bool { o, _ := r.outcome("ord1", 1); return o != "" })
		_, sha := r.outcome("ord1", 1)
		r.waitFor("a tick of both plugins", 45*time.Second, func() bool {
			for ev, ps := range r.order() {
				if strings.HasPrefix(ev, uuid+"/tick/") && len(ps) == 2 {
					return true
				}
			}
			return false
		})
		r.git(r.repo, "merge", "-q", "--no-edit", sha)
		r.must("stop", "ord1")
		seen := map[string]bool{}
		for ev, ps := range r.order() {
			if !strings.HasPrefix(ev, uuid+"/") {
				continue
			}
			hook := strings.Split(ev, "/")[1]
			seen[hook] = true
			if !slices.Equal(ps, []string{"fake2", "fake"}) {
				t.Errorf("event %s called %v, want [fake2 fake]", ev, ps)
			}
		}
		for _, h := range []string{"start", "done", "tick", "stop"} {
			if !seen[h] {
				t.Errorf("no %s event for %s:\n%s", h, uuid, strings.Join(r.calls(""), "\n"))
			}
		}
	})
}

// TestHookErrors: each hook's error rule, a failing call beside the same call passing.
// start fails closed. tick fails open. done retries with backoff
// and the same event id. doctor reports the failure.
func TestHookErrors(t *testing.T) {
	hosts(t, func(t *testing.T, r *rig) {
		r.plugin()
		marker := func(name string) { r.write(r.path("h/.munsu/plugins/fake/"+name), "") }
		clear := func() {
			for _, m := range []string{"fail.start", "fail.tick", "fail.doctor"} {
				os.Remove(r.path("h", ".munsu", "plugins", "fake", m))
			}
		}
		for _, tc := range []struct {
			name, marker, id, refused string
		}{
			{"start refused", "fail.start", "errstart", "plugin fake refused start"},
			{"start passes", "", "okstart", ""},
		} {
			clear()
			if tc.marker != "" {
				marker(tc.marker)
			}
			_, err := r.munsu("start", tc.id, "-m", "soldier: true")
			if tc.refused == "" {
				if err != nil {
					t.Fatalf("%s: %v", tc.name, err)
				}
				r.waitFor(tc.name+": the soldier's log", 30*time.Second, func() bool { return read(r.fake(tc.id, "soldier-1", "log")) != "" })
				continue
			}
			if err == nil || !strings.Contains(err.Error(), tc.refused) {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if _, err := os.Lstat(r.fake(tc.id, "soldier-1", "log")); err == nil {
				t.Fatalf("%s: the soldier ran", tc.name)
			}
		}

		clear()
		marker("fail.tick")
		marker("retry.done.once")
		r.must("start", "loop1", "-m", strings.Join([]string{
			"soldier: printf 'e\\n' > e.txt && git add e.txt && git commit -qm e && munsu done -m e",
			"reviewer: munsu done PASS -m ok",
		}, "\n"))
		uuid := r.uuid("loop1")
		begun := time.Now()
		r.waitFor("round 1 outcome after the done retry", 2*time.Minute, func() bool { o, _ := r.outcome("loop1", 1); return o != "" })
		done := r.calls("done " + uuid + "/done/")
		if o, sha := r.outcome("loop1", 1); o != "PASS" || len(done) != 2 || done[0] != done[1] || time.Since(begun) < 25*time.Second {
			t.Fatalf("round 1 %s at %s after %s; done calls %q", o, sha, time.Since(begun), done)
		}
		if len(r.calls("tick "+uuid+"/tick/")) == 0 {
			t.Fatalf("tick never ran:\n%s", strings.Join(r.calls(""), "\n"))
		}

		for _, tc := range []struct {
			name, marker string
			ok           bool
		}{
			{"doctor reports a failing plugin", "fail.doctor", false},
			{"doctor passes the plugin", "", true},
		} {
			clear()
			if tc.marker != "" {
				marker(tc.marker)
			}
			out, _ := r.munsu("doctor")
			calls := r.calls("doctor ")
			var d struct{ Checks []doctorCheck }
			json.Unmarshal([]byte(out), &d)
			i := slices.IndexFunc(d.Checks, func(c doctorCheck) bool { return c.Name == "plugin fake for project app" })
			if i < 0 || d.Checks[i].OK != tc.ok || tc.ok && (d.Checks[i].Detail != "fake ok" || len(calls) == 0 || !strings.HasSuffix(calls[len(calls)-1], "/doctor/run fake")) {
				t.Fatalf("%s: %s\ncalls %q", tc.name, out, calls)
			}
		}
	})
}
