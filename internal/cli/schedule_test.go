package cli

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/schedule"
	"github.com/minhtri2710/munsu/internal/task"
)

// TestScheduleHarness: add settles the harness as start does and stores it; a fire runs that one or
// refuses, whatever agent it runs below.
func TestScheduleHarness(t *testing.T) {
	r := newRig(t, false)
	startable(t, r)
	cfg, err := config.Load(r.h)
	noErr(t, err)
	cfg.Defaults.Roles = nil
	write(t, r.h.Config(), cfg)
	r.watcher(t)
	add := []string{"schedule", "add", "daily", "--cron", "@daily", "--project", "app", "-m", "review"}
	if code := r.run(add...); code != 1 || !strings.Contains(r.err.String(), "pass --harness H") {
		t.Fatalf("add outside an agent: exit %d: %s", code, r.err.String())
	}
	below := func(cmd string) { r.a.sys.Ancestry = func() ([]string, error) { return []string{cmd}, nil } }
	below("fakeagent --session x")
	if code := r.run(add...); code != 0 || !strings.Contains(r.out.String(), `"harness": "fake"`) {
		t.Fatalf("add below an agent: exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	below("claude")
	// The rig's host opens no pane, so the start is a dry run.
	r.a.startSchedule = func(ctx context.Context, s schedule.Spec, id string) error {
		tk, err := task.Start(ctx, r.a.e, task.StartOpts{ID: id, Project: s.Project, Harness: s.Harness, Brief: s.Brief, Unattended: "x", DryRun: true})
		if err == nil && !slices.Equal(tk.Layout.Roles["soldier"].Harness, config.Names{"fake"}) {
			t.Errorf("the fire runs %v, want the stored fake", tk.Layout.Roles["soldier"].Harness)
		}
		return err
	}
	if code := r.run("schedule", "run", "daily"); code != 0 {
		t.Fatalf("run: exit %d: %s", code, r.err.String())
	}
	r.a.startSchedule = nil
	write(t, r.h.Schedules("bare.yaml"), schedule.Spec{Name: "bare", Cron: "@daily", Project: "app", Brief: "review"})
	if code := r.run("schedule", "run", "bare"); code != 1 || !strings.Contains(r.err.String(), "set harness: in "+r.h.Schedules("bare.yaml")) {
		t.Errorf("a fire with no stored harness: exit %d: %s", code, r.err.String())
	}
}

func TestSchedule(t *testing.T) {
	r := newRig(t, false)
	r.fixture(t)
	startable(t, r)
	brief := r.h.Tmp("schedule-brief.md")
	write(t, brief, []byte("review"))
	calls := 0
	r.a.startSchedule = func(_ context.Context, s schedule.Spec, id string) error {
		calls++
		if s.Brief != "review" || !strings.HasPrefix(id, "daily.") {
			t.Fatalf("start %v %s", s, id)
		}
		return nil
	}
	for _, tt := range []struct {
		seat  string
		args  []string
		code  int
		token string
	}{
		{"", []string{"ls"}, 0, "[]"},
		{"", []string{"add", strings.Repeat("a", 27), "--cron", "@daily", "--project", "app", "-m", "review"}, 1, "26"},
		{"", []string{"add", strings.Repeat("a", 26), "--cron", "@daily", "--project", "app", "-m", "review"}, 0, "name"},
		{"", []string{"rm", strings.Repeat("a", 26)}, 0, "rm"},
		{"", []string{"add", "daily.state", "--cron", "@daily", "--project", "app", "-m", "review"}, 1, ".state"},
		{"", []string{"add", "daily.stat", "--cron", "@daily", "--project", "app", "--brief", brief}, 0, "name"},
		{"", []string{"rm", "daily.stat"}, 0, "rm"},
		{"", []string{"add", "../bad", "--cron", "@daily", "--project", "app", "-m", "review"}, 1, "task id"},
		{"", []string{"add", "daily", "--cron", "bad", "--project", "app", "-m", "review"}, 1, "cron"},
		{"", []string{"add", "daily", "--cron", "@daily", "--project", "missing", "-m", "review"}, 1, "missing"},
		{"", []string{"add", "daily", "--cron", "@daily", "--project", "app", "-m", "review", "--harness", "nope"}, 1, "unknown harness"},
		{"", []string{"add", "daily", "--cron", "@daily", "--project", "app", "-m", "review", "--layout", "nope"}, 1, "--layout"},
		{"", []string{"add", "daily", "--cron", "@daily", "--project", "app"}, 1, "exactly one"},
		{"", []string{"add", "daily", "--cron", "@daily", "--project", "app", "-m", "review", "--brief", brief}, 1, "exactly one"},
		{"", []string{"add", "daily", "--cron", "@daily", "--project", "app", "-m", ""}, 1, "brief"},
		{"", []string{"add", "daily", "--cron", "@daily", "--project", "app", "--brief", "/nonexistent/brief"}, 1, "no such file"},
		{"soldier-1", []string{"add", "daily", "--cron", "@daily", "--project", "app", "-m", "review", "--paused"}, 1, "ask the lead"},
		{"", []string{"add", "daily", "--cron", "@daily", "--project", "app", "-m", "review", "--paused"}, 0, "daily"},
		{"", []string{"add", "daily", "--cron", "@daily", "--project", "app", "-m", "review"}, 1, "exist"},
		{"", []string{"ls"}, 0, `"paused": true`},
		{"writer-1", []string{"resume", "daily"}, 1, "ask the lead"},
		{"", []string{"resume", "daily"}, 0, "resume"},
		{"", []string{"ls"}, 0, `"paused": false`},
		{"writer-1", []string{"pause", "daily"}, 1, "ask the lead"},
		{"", []string{"pause", "daily"}, 0, "pause"},
		{"soldier-1", []string{"run", "daily"}, 1, "ask the lead"},
		{"", []string{"run", "daily"}, 0, "daily."},
		{"", []string{"ls"}, 0, "daily."},
		{"writer-1", []string{"rm", "daily"}, 1, "ask the lead"},
		{"", []string{"rm", "daily"}, 0, "rm"},
		{"", []string{"ls"}, 0, "[]"},
		{"", []string{"run", "daily"}, 1, "no such file"},
		{"", []string{"pause", "daily"}, 1, "no such file"},
		{"", []string{"resume", "daily"}, 1, "no such file"},
		{"", []string{"rm", "daily"}, 1, "no such file"},
	} {
		t.Setenv("MUNSU_TASK", "")
		if tt.seat != "" {
			t.Setenv("MUNSU_TASK", "fix.login")
		}
		t.Setenv("MUNSU_SEAT", tt.seat)
		code := r.run(append([]string{"schedule"}, tt.args...)...)
		out := r.out.String() + r.err.String()
		if code != tt.code || !strings.Contains(out, tt.token) {
			t.Fatalf("%v: exit=%d want=%d output=%s want=%s", tt.args, code, tt.code, out, tt.token)
		}
	}
	if calls != 1 {
		t.Fatalf("start calls=%d", calls)
	}
	if code := r.run("schedule", "add", "retry", "--cron", "@daily", "--project", "app", "-m", "review"); code != 0 {
		t.Fatal(r.err.String())
	}
	r.a.startSchedule = func(context.Context, schedule.Spec, string) error { return errors.New("starter failed") }
	if code := r.run("schedule", "run", "retry"); code != 1 || !strings.Contains(r.err.String(), "starter failed") {
		t.Fatalf("exit=%d %s", code, r.err.String())
	}
	if code := r.run("schedule", "ls"); code != 0 || !strings.Contains(r.out.String(), "starter failed") {
		t.Fatalf("exit=%d %s", code, r.out.String())
	}
	if code := r.run("schedule", "pause", "retry"); code != 0 {
		t.Fatal(r.err.String())
	}
	if code := r.run("schedule", "ls"); code != 0 || !strings.Contains(r.out.String(), "starter failed") {
		t.Fatalf("state lost after edit: exit=%d %s", code, r.out.String())
	}
	// Every schedule is listed, one whose spec does not load with its error, and ls then fails naming
	// each such schedule and its way out: rm for a name rm takes, else the file.
	write(t, r.h.Schedules("feb31.yaml"), []byte("name: feb31\ncron: 0 0 31 2 *\nproject: app\nbrief: review\n"))
	write(t, r.h.Schedules("bad\nname.yaml"), []byte("name: x\n"))
	if code := r.run("schedule", "ls"); code != 1 || !strings.Contains(r.out.String(), "\"name\": \"feb31\"") || !strings.Contains(r.out.String(), "never falls") || !strings.Contains(r.out.String(), "starter failed") ||
		!strings.Contains(r.err.String(), "schedule rm feb31") || strings.Contains(r.err.String(), "schedule rm bad") {
		t.Fatalf("ls --json with unloadable schedules: exit=%d %s %s", code, r.out.String(), r.err.String())
	}
	r.a.tty, r.a.width = true, 1000
	// The name with a newline stays one line that names it, and its file, and no other: no cell
	// reads it as "bad name".
	code := r.run("schedule", "ls")
	badRow := slices.IndexFunc(strings.Split(r.out.String(), "\n"), func(l string) bool {
		return strings.Contains(l, `"bad\nname"`) && strings.Contains(l, strconv.Quote(r.h.Schedules("bad\nname.yaml")))
	})
	if code != 1 || !strings.Contains(r.out.String(), "schedule rm feb31") || strings.Contains(r.out.String(), "schedule rm bad") || badRow < 0 ||
		strings.Contains(r.out.String(), "bad name") {
		t.Fatalf("ls with unloadable schedules: exit=%d %s %s", code, r.out.String(), r.err.String())
	}
	r.a.tty, r.a.width = false, 0
	noErr(t, os.Remove(r.h.Schedules("bad\nname.yaml")))
	if code := r.run("schedule", "rm", "feb31"); code != 0 {
		t.Fatalf("rm of an unloadable schedule: exit=%d %s", code, r.err.String())
	}
	if code := r.run("schedule", "ls"); code != 0 || !strings.Contains(r.out.String(), "retry") {
		t.Fatalf("ls after rm: exit=%d %s", code, r.out.String())
	}
}
