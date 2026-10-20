package e2e

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

const wrapStep = `soldier: printf '%s %s %s %s\n' "$FAKE_PLUGIN" "$FAKE2_PLUGIN" "$(git config --get fake.plugin)" "$(git config --get fake2.plugin)" > "$FAKE_DIR/wrap"`

type doctorCheck struct {
	Name, Detail string
	OK           bool
}

// order returns, per event id in calls.log, the plugins called in order.
func (r *rig) order() map[string][]string {
	out := map[string][]string{}
	for _, l := range r.calls("") {
		if f := strings.Fields(l); len(f) == 4 {
			out[f[1]] = append(out[f[1]], f[3])
		}
	}
	return out
}

// TestHookOrder: hooks run in the order of the global plugins list, then the project's,
// and a plugin on both lists runs once, at its global position. Both plugins see every
// hook of a full loop, and their spawn_wrap env and gitconfig compose in the seat.
func TestHookOrder(t *testing.T) {
	hosts(t, func(t *testing.T, r *rig) {
		r.install("fake")
		r.install("fake2")
		r.must("plugin", "enable", "fake2")
		r.must("plugin", "enable", "fake", "--project", "app")
		r.must("plugin", "enable", "fake2", "--project", "app")
		r.must("start", "ord1", "-m", strings.Join([]string{wrapStep,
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
		if got := read(r.fake("ord1", "soldier-1", "wrap")); got != "1 1 1 1\n" {
			t.Fatalf("the soldier saw both plugins' env and gitconfig as %q", got)
		}
		r.git(r.root, "--git-dir", "remote.git", "update-ref", "refs/heads/main", sha)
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
		for _, h := range []string{"start", "spawn_wrap", "seat_probe", "done", "tick", "stop"} {
			if !seen[h] {
				t.Errorf("no %s event for %s:\n%s", h, uuid, strings.Join(r.calls(""), "\n"))
			}
		}
	})
}

// TestSpawnWrapComposition: the core merges each plugin's spawn_wrap env and refuses the
// spawn on a key an earlier plugin or the core env set. A forbidden key quarantines the
// plugin, so its spawns refuse until the Human clears it.
func TestSpawnWrapComposition(t *testing.T) {
	hosts(t, func(t *testing.T, r *rig) {
		r.install("fake")
		r.install("fake2")
		r.must("plugin", "enable", "fake")
		r.must("plugin", "enable", "fake2")
		for i, tc := range []struct {
			name, env, refused string
		}{
			{"two plugins compose", "", ""},
			{"a key an earlier plugin set", "FAKE_PLUGIN", "spawn_wrap env FAKE_PLUGIN collides with an earlier plugin"},
			{"a key of the core seat env", "MUNSU_TASK", "spawn_wrap env MUNSU_TASK collides with the core seat env"},
			{"a forbidden key", "PATH", "plugin fake2 is quarantined: spawn_wrap sets the forbidden env key"},
		} {
			for _, m := range []string{"FAKE_PLUGIN", "MUNSU_TASK", "PATH"} {
				os.Remove(r.path("h", ".munsu", "plugins", "fake2", "env."+m))
			}
			if tc.env != "" {
				r.write("h/.munsu/plugins/fake2/env."+tc.env, "")
			}
			id := "wrap" + string(rune('a'+i))
			_, err := r.munsu("start", id, "-m", wrapStep)
			if tc.refused == "" {
				if err != nil {
					t.Fatalf("%s: %v", tc.name, err)
				}
				r.waitFor(tc.name, 30*time.Second, func() bool { return read(r.fake(id, "soldier-1", "wrap")) == "1 1 1 1\n" })
				continue
			}
			if err == nil || !strings.Contains(err.Error(), tc.refused) {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if _, err := os.Lstat(r.fake(id, "soldier-1", "log")); err == nil {
				t.Fatalf("%s: the soldier ran", tc.name)
			}
		}
		var ps []struct{ Name, State, Cause string }
		if out := r.must("plugin", "list"); json.Unmarshal([]byte(out), &ps) != nil ||
			!slices.ContainsFunc(ps, func(p struct{ Name, State, Cause string }) bool { return p.Name == "fake2" && p.State == "quarantined" }) {
			t.Fatalf("fake2 is not listed quarantined:\n%s", out)
		}
	})
}

// TestHookErrors: each hook's error rule, a failing call beside the same call passing.
// start, spawn_wrap and seat_probe fail closed. tick fails open. done retries with backoff
// and the same event id. A stop check that errors reads as not known merged. doctor
// reports the failure.
func TestHookErrors(t *testing.T) {
	hosts(t, func(t *testing.T, r *rig) {
		r.plugin()
		marker := func(name string) { r.write("h/.munsu/plugins/fake/"+name, "") }
		clear := func() {
			for _, m := range []string{"fail.start", "fail.spawn_wrap", "fail.seat_probe", "fail.tick", "fail.stop.check", "fail.doctor"} {
				os.Remove(r.path("h", ".munsu", "plugins", "fake", m))
			}
		}
		for _, tc := range []struct {
			name, marker, id, refused string
		}{
			{"start refused", "fail.start", "errstart", "plugin fake refused start"},
			{"start passes", "", "okstart", ""},
			{"spawn_wrap refused", "fail.spawn_wrap", "errwrap", "plugin fake spawn_wrap refused"},
			{"seat_probe refused", "fail.seat_probe", "errprobe", "seat_probe"},
		} {
			clear()
			if tc.marker != "" {
				marker(tc.marker)
			}
			_, err := r.munsu("start", tc.id, "-m", "soldier: true")
			if tc.refused == "" && err != nil || tc.refused != "" && (err == nil || !strings.Contains(err.Error(), tc.refused)) {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if _, err := os.Lstat(r.fake(tc.id, "soldier-1", "log")); (err == nil) != (tc.refused == "") {
				t.Fatalf("%s: the soldier ran %v", tc.name, err == nil)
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
		_, sha := r.outcome("loop1", 1)
		r.git(r.root, "--git-dir", "remote.git", "update-ref", "refs/heads/main", sha)
		for _, tc := range []struct {
			name, marker string
			refused      bool
		}{
			{"a stop check that errors is not known merged", "fail.stop.check", true},
			{"the stop check reports merged", "", false},
		} {
			clear()
			if tc.marker != "" {
				marker(tc.marker)
			}
			_, err := r.munsu("stop", "loop1")
			if (err != nil) != tc.refused || tc.refused && !strings.Contains(err.Error(), "--discard") {
				t.Fatalf("%s: %v", tc.name, err)
			}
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
			if i < 0 || d.Checks[i].OK != tc.ok || tc.ok && (d.Checks[i].Detail != "fake ok" || len(calls) == 0 || !strings.HasSuffix(calls[len(calls)-1], "/doctor/run <nil> fake")) {
				t.Fatalf("%s: %s\ncalls %q", tc.name, out, calls)
			}
		}
	})
}
