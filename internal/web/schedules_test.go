package web

import (
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/schedule"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

func TestSchedules(t *testing.T) {
	r := newActionRig(t)
	browser := client(t)
	same := map[string]string{"Origin": r.srv}
	hx := map[string]string{"Origin": r.srv, "HX-Request": "true"}
	cross := map[string]string{"Origin": "https://evil.example"}
	const root = "/schedules"
	const daily = root + "/daily/"
	input := url.Values{"name": {"daily"}, "cron": {"@daily"}, "project": {"app"}, "brief": {"<review>"}, "harness": {"fake"}, "paused": {"on"}}
	for _, path := range []string{root, daily + "run", daily + "pause", daily + "resume", daily + "preview", daily + "remove"} {
		if res, _ := do(t, browser, r.srv, call{"POST", path, cross, input}); res.StatusCode != 403 {
			t.Errorf("foreign %s: %d", path, res.StatusCode)
		}
	}
	check := func(c call, code int, want string) string {
		t.Helper()
		res, out := do(t, browser, r.srv, c)
		if res.StatusCode != code || !strings.Contains(out, want) || strings.Contains(out, "<review>") {
			t.Fatalf("%s want %d %q got %d %s", c.path, code, want, res.StatusCode, out)
		}
		return out
	}
	check(call{"GET", root, nil, nil}, 200, "paired device")
	r.ancestry = func() ([]string, error) { return []string{"fakeagent"}, nil }
	for _, tc := range []struct {
		key, value string
		code       int
		want       string
	}{
		{"name", "../daily", 400, "task id"}, {"cron", "bad", 400, "&lt;review&gt;"}, {"project", "", 400, "project"}, {"project", "other", 400, "no project"}, {"brief", " ", 400, "brief"}, {"harness", "missing", 400, "unknown harness"},
		{"harness", "", 400, "fill in Harness"}, {"name", "daily", 201, "Added daily; it runs fake"}, {"name", "daily", 409, "exists"},
	} {
		old := input.Get(tc.key)
		input.Set(tc.key, tc.value)
		check(call{"POST", root, same, input}, tc.code, tc.want)
		input.Set(tc.key, old)
	}
	shown := func(want string) url.Values {
		t.Helper()
		out := check(call{"GET", root, hx, nil}, 200, want)
		if strings.Contains(out, "name=\"brief\"") {
			t.Fatal("poll replaces form")
		}
		return url.Values{"version": {hiddenField(t, out, "version")}}
	}
	post := func(action string, v url.Values, code int, want string) string {
		t.Helper()
		return check(call{"POST", daily + action, hx, v}, code, want)
	}
	post("resume", nil, 400, "version")
	post("resume", shown("paused"), 200, "Resumed")
	post("pause", shown("active"), 200, "Paused")
	before := shown("next fire")
	post("preview", before, 200, "Confirm removal")
	r.down()
	post("run", before, 409, "watcher")
	r.up(t)
	post("run", before, 201, "Started daily.")
	post("run", before, 409, "changed")
	post("remove", before, 409, "changed")
	post("preview", before, 409, "changed")
	post("run", shown("/tasks/daily."), 200, "still live")
	st, err := schedule.ReadState(r.h, "daily", time.Now())
	noErr(t, err)
	if !st.Skipped || !task.IsTask(r.h, st.LastTask) {
		t.Fatalf("fire: %+v", st)
	}
	preview := post("preview", shown("still live"), 200, "Confirm removal")
	if !strings.Contains(preview, "outcome-asks") {
		t.Error("the removal is asked in the colour of success")
	}
	post("remove", url.Values{"version": {hiddenField(t, preview, "version")}}, 200, "Removed")
	if !task.IsTask(r.h, st.LastTask) {
		t.Fatal("removal stopped the task")
	}
	noErr(t, os.WriteFile(r.h.Schedules("daily.yaml"), []byte("["), 0600))
	post("remove", shown("invalid"), 200, "Removed")
	check(call{"GET", root, hx, nil}, 200, "No schedules")
	noErr(t, os.MkdirAll(r.h.Layouts(), 0o700))
	noErr(t, os.WriteFile(r.h.Layouts("pinned.yaml"), []byte("name: pinned\nroles:\n  soldier: {count: 1, access: write, hand_in: true, harness: fake, prompt: soldier.md}\n"), 0o600))
	pinned := url.Values{"name": {"pinned"}, "cron": {"@daily"}, "project": {"app"}, "brief": {"x"}, "layout": {"pinned"}, "harness": {""}}
	check(call{"POST", root, hx, pinned}, 201, "Added pinned; it runs the harness each role names")
	check(call{"POST", root + "/pinned/remove", hx, shown("pinned")}, 200, "Removed")
	cfg, err := os.ReadFile(r.h.Config())
	noErr(t, err)
	noErr(t, os.WriteFile(r.h.Config(), append(cfg, []byte("max_tasks: 1\n")...), 0600))
	for _, tc := range []struct {
		name, harness string
		code          int
		want          string
	}{{"bad", "missing", 409, "Failed"}, {"next", "fake", 202, "Queued next."}} {
		input.Set("name", tc.name)
		check(call{"POST", root, hx, input}, 201, "Added")
		// The harness stored at the add is the one a fire runs.
		spec, err := schedule.Load(r.h, tc.name)
		noErr(t, err)
		spec.Harness = tc.harness
		noErr(t, store.WriteYAML(r.h.Schedules(tc.name+".yaml"), spec))
		check(call{"POST", root + "/" + tc.name + "/run", hx, shown(tc.name)}, tc.code, tc.want)
		check(call{"POST", root + "/" + tc.name + "/remove", hx, shown(tc.name)}, 200, "Removed")
	}
}
