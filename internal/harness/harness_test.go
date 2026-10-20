package harness

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/minhtri2710/munsu/internal/store"
)

const sid = "0b9f6c3e-1d2a-4c5b-8e7f-9a0b1c2d3e4f"

func load(t *testing.T, name string) *Adapter {
	t.Helper()
	a, err := Load(name, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// userAdapter writes a user file and loads it.
func userAdapter(t *testing.T, name, body string) (*Adapter, error) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name+".yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(name, dir)
}

func TestArgvGolden(t *testing.T) {
	t.Setenv("PATH", "")
	cfg := "/s/cfg"
	claudeDeny := []string{"--disallowedTools", "AskUserQuestion", "Agent", "SendMessage", "CronCreate",
		"ScheduleWakeup", "Monitor", "RemoteTrigger", "EnterWorktree", "ExitWorktree",
		"EnterPlanMode", "ExitPlanMode", "PushNotification"}
	claude := func(session []string, iso bool, role ...string) []string {
		out := slices.Concat([]string{"claude"}, session, []string{"--permission-mode", "bypassPermissions"}, claudeDeny)
		if iso {
			out = append(out, "--setting-sources", "user", "--strict-mcp-config", "--mcp-config", cfg+"/empty-mcp.json")
		}
		return slices.Concat(out, []string{"--settings", cfg + "/claude-busy.json"}, role, []string{"--", "read {session} $MUNSU_BRIEF"})
	}
	pi := func(iso bool, role ...string) []string {
		out := []string{"pi", "--session-id", sid, "--exclude-tools", "ask_user_question"}
		if iso {
			out = append(out, "--no-approve", "--no-mcp")
		}
		return slices.Concat(out, []string{"-e", cfg + "/pi-busy.ts"}, role, []string{"--", "read {session} $MUNSU_BRIEF"})
	}
	omp := func(resume, iso bool, role ...string) []string {
		out := []string{"omp", "--session-dir", cfg + "/PI_CODING_AGENT_DIR/sessions"}
		if resume {
			out = append(out, "--continue")
		}
		out = append(out, "--auto-approve", "--config", cfg+"/omp-deny.yml")
		if iso {
			out = append(out, "--no-extensions", "--no-skills", "--no-rules", "--config", cfg+"/omp-isolate.yml")
		}
		return slices.Concat(out, []string{"--cwd", "/tree", "-e", cfg + "/omp-busy.ts"}, role, []string{"--", "read {session} $MUNSU_BRIEF"})
	}
	role := []string{"--model", "{cwd}"}
	tests := []struct {
		name, harness string
		resume, iso   bool
		role          []string
		want          []string
	}{
		{"claude fresh", "claude", false, false, nil, claude([]string{"--session-id", sid}, false)},
		{"claude resume", "claude", true, false, nil, claude([]string{"--resume", sid}, false)},
		{"claude isolate", "claude", false, true, nil, claude([]string{"--session-id", sid}, true)},
		{"claude role args", "claude", false, true, role, claude([]string{"--session-id", sid}, true, role...)},
		{"pi fresh", "pi", false, false, nil, pi(false)},
		{"pi resume", "pi", true, false, nil, pi(false)},
		{"pi isolate", "pi", false, true, nil, pi(true)},
		{"pi role args", "pi", true, true, role, pi(true, role...)},
		{"omp fresh", "omp", false, false, nil, omp(false, false)},
		{"omp resume", "omp", true, false, nil, omp(true, false)},
		{"omp isolate", "omp", false, true, nil, omp(false, true)},
		{"omp role args", "omp", true, true, role, omp(true, true, role...)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := load(t, tt.harness).Argv(Spawn{Session: sid, Cwd: "/tree", Prompt: "read {session} $MUNSU_BRIEF",
				CfgDir: cfg, Resume: tt.resume, Isolate: tt.iso, RoleArgs: tt.role})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("argv\n got %q\nwant %q", got, tt.want)
			}
		})
	}
}

func TestPlaceholderErrors(t *testing.T) {
	a, err := userAdapter(t, "fake", `name: fake
version_cmd: [fake, -v]
command: [fake, "{cwd}"]
session_new: ["{session}"]
args: ["{asset:empty-mcp.json}", "{dir:0}", '{"json":{"literal":1}}']
prompt_arg: ["{prompt}"]
config_dir: [{env: FAKE_DIR, from: /x}]
`)
	if err != nil {
		t.Fatal(err)
	}
	ok := Spawn{Session: sid, Cwd: "/tree", Prompt: "p", CfgDir: "/cfg"}
	tests := []struct {
		name string
		edit func(a *Adapter, s *Spawn)
		want string
	}{
		{"all values present", func(*Adapter, *Spawn) {}, ""},
		{"empty session", func(_ *Adapter, s *Spawn) { s.Session = "" }, "{session}: no value"},
		{"empty cwd", func(_ *Adapter, s *Spawn) { s.Cwd = "" }, "{cwd}: no value"},
		{"empty prompt", func(_ *Adapter, s *Spawn) { s.Prompt = "" }, "{prompt}: no value"},
		{"no cfg dir", func(_ *Adapter, s *Spawn) { s.CfgDir = "" }, "{asset:empty-mcp.json}: no cfg dir"},
		{"unknown asset", func(a *Adapter, _ *Spawn) { a.Args = []string{"{asset:nope.json}"} }, "{asset:nope.json}: no such asset"},
		{"asset escaping", func(a *Adapter, _ *Spawn) { a.Args = []string{"{asset:../harness.go}"} }, "no such asset"},
		{"dir out of range", func(a *Adapter, _ *Spawn) { a.Args = []string{"{dir:1}"} }, "{dir:1}: no such config_dir entry"},
		{"unknown placeholder", func(a *Adapter, _ *Spawn) { a.Args = []string{"{model}"} }, "{model}: unknown placeholder"},
		{"argument on a plain one", func(a *Adapter, _ *Spawn) { a.Args = []string{"{session:x}"} }, "unknown placeholder"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, s := *a, ok
			tt.edit(&b, &s)
			got, err := b.Argv(s)
			if tt.want == "" {
				want := []string{"fake", "/tree", sid, "/cfg/empty-mcp.json", "/cfg/FAKE_DIR", `{"json":{"literal":1}}`, "p"}
				if err != nil || !slices.Equal(got, want) {
					t.Fatalf("got %q, %v; want %q", got, err, want)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestLoad(t *testing.T) {
	base := "name: fake\nversion_cmd: [fake]\ncommand: [fake]\n"
	tests := []struct {
		name, file, body, want string
	}{
		{"valid file", "fake", base + "attention: {trust_gate: [x]}\nconfig_dir: [{env: E, from: /x, probe: pi-agent}]\n", ""},
		{"unknown key", "fake", base + "colour: red\n", "field colour not found"},
		{"attention code in the set", "fake", base + "attention: {mcp_gate: [x]}\n", ""},
		{"attention code outside the set", "fake", base + "attention: {cost_gate: [x]}\n", `unknown attention code "cost_gate"`},
		{"known probe", "fake", base + "config_dir: [{env: E, from: /x, probe: claude-config}]\n", ""},
		{"unknown probe", "fake", base + "config_dir: [{env: E, from: /x, probe: codex-trust}]\n", `unknown probe "codex-trust"`},
		{"name matches file", "fake", base, ""},
		{"name differs from file", "other", base, `file names "fake"`},
		{"name with a path, file on disk", "sub/fake", "name: sub/fake\nversion_cmd: [fake]\ncommand: [fake]\n", `unknown harness "sub/fake"`},
		{"dot-prefixed name, file on disk", ".fake", "name: .fake\nversion_cmd: [fake]\ncommand: [fake]\n", `unknown harness ".fake"`},
		{"inner dot in name, file on disk", "fa.ke", "name: fa.ke\nversion_cmd: [fake]\ncommand: [fake]\n", ""},
		{"command and version_cmd present", "fake", "name: fake\nversion_cmd: [fake]\ncommand: [fake]\n", ""},
		{"command missing", "fake", "name: fake\nversion_cmd: [fake]\n", "command and version_cmd are required"},
		{"version_cmd missing", "fake", "name: fake\ncommand: [fake]\n", "command and version_cmd are required"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := userAdapter(t, tt.file, tt.body)
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
	for _, name := range []string{"codex", ""} {
		if _, err := Load(name, t.TempDir()); err == nil || !strings.Contains(err.Error(), "unknown harness") {
			t.Fatalf("Load(%q) err = %v", name, err)
		}
	}
	a, err := userAdapter(t, "claude", "name: claude\nversion_cmd: [my-claude, -v]\ncommand: [my-claude]\n")
	if err != nil || a.Command[0] != "my-claude" {
		t.Fatalf("user file did not override the built-in: %v %v", a, err)
	}
}

func TestAttention(t *testing.T) {
	a := load(t, "claude")
	screen := func(marker string, above int, blanks int) []string {
		var s []string
		for range 20 {
			s = append(s, "...")
		}
		s = append(s, marker)
		for range above {
			s = append(s, "...")
		}
		for range blanks {
			s = append(s, "   ")
		}
		return s
	}
	tests := []struct {
		name   string
		screen []string
		w      Window
		want   string
	}{
		{"bottom line", screen("❯ 1. Yes, I trust this folder", 0, 0), Window{}, "trust_gate"},
		{"12th line from bottom", screen("No conversation found", 11, 0), Window{}, "session_not_found"},
		{"13th line from bottom", screen("No conversation found", 12, 0), Window{}, ""},
		{"trailing blank lines skipped", screen("Not logged in · Run /login", 11, 30), Window{}, "login_required"},
		{"window closed by hook state", screen("Yes, I trust this folder", 0, 0), Window{Hooked: true}, ""},
		{"window closed by ready", screen("Yes, I trust this folder", 0, 0), Window{Ready: true}, ""},
		{"window closed by ack", screen("Yes, I trust this folder", 0, 0), Window{Acked: true}, ""},
		{"window open again at exit", screen("Yes, I trust this folder", 0, 0), Window{Hooked: true, Acked: true, Exited: true}, "trust_gate"},
		{"no marker", screen("all good", 0, 0), Window{}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, ok := a.Attention(tt.screen, tt.w)
			if code != tt.want || ok != (tt.want != "") {
				t.Fatalf("got %q %v, want %q", code, ok, tt.want)
			}
		})
	}
	a.ReadyMarkers = []string{"READY>"}
	if !a.Ready(screen("READY>", 11, 5)) || a.Ready(screen("READY>", 12, 0)) {
		t.Fatal("ready markers must match in the bottom 12 lines only")
	}
	for _, r := range []struct {
		row, border string
		screen      []string
		want        bool
	}{
		{"below the border", "---", []string{"---", "PENDING"}, true},
		{"on the border line", "---", []string{"--- PENDING", "> "}, false},
		{"above the last border", "---", []string{"---", "PENDING", "---", "> "}, false},
		{"border mid-line", "---", []string{"PENDING", "x ---", "> "}, false},
		{"no border", "", []string{"PENDING", "> "}, true},
	} {
		a.Composer = Composer{Border: r.border, Pending: []string{"PENDING"}}
		if got := a.Pending(r.screen); got != r.want {
			t.Errorf("%s: pending %v, want %v", r.row, got, r.want)
		}
	}
}

func TestParseBusy(t *testing.T) {
	tests := []struct {
		data string
		want Busy
	}{
		{"gen=3 state=busy\n", Working},
		{"gen=3 state=idle", Idle},
		{"gen=2 state=idle\n", Unknown},
		{"gen=31 state=idle\n", Unknown},
		{"", Unknown},
		{"gen=3", Unknown},
		{"gen=3 state=asleep", Unknown},
		{"gen=3 state=idle extra", Unknown},
	}
	for _, tt := range tests {
		if got := ParseBusy([]byte(tt.data), 3); got != tt.want {
			t.Errorf("ParseBusy(%q) = %v, want %v", tt.data, got, tt.want)
		}
	}
}

func TestVersion(t *testing.T) {
	a, err := userAdapter(t, "fake", "name: fake\nversion_cmd: [/bin/echo, \"2.1.303 (Claude Code)\"]\ncommand: [fake]\n")
	if err != nil {
		t.Fatal(err)
	}
	if v, err := a.Version(); v != "2.1.303" || err != nil {
		t.Fatalf("got %q %v", v, err)
	}
	a.VersionCmd = []string{"/bin/echo", "no version here"}
	if _, err := a.Version(); err == nil || !strings.Contains(err.Error(), "printed no version") {
		t.Fatalf("err = %v", err)
	}
}

func TestCheckRefusals(t *testing.T) {
	a := load(t, "claude")
	v := &Verified{Rows: []VerifiedRow{
		{Harness: "claude", Version: "2.1.300", Provider: "git-worktree", Level: "off", Date: "2026-10-19"},
	}}
	tests := []struct {
		name, version, provider string
		wantErr, wantWarn       string
	}{
		{"below min_version", "2.1.299", "git-worktree", "below min_version 2.1.300", ""},
		{"equal to min_version", "2.1.300", "git-worktree", "", ""},
		{"shorter version below", "2.1", "git-worktree", "below min_version", ""},
		{"no live pass", "2.1.300", "clone", "no live pass for clone at level off", ""},
		{"pass at another version", "2.1.303", "git-worktree", "", "passed at another version"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			warn, err := a.Check(v, tt.version, tt.provider, "off")
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			if tt.wantWarn == "" && warn != "" || !strings.Contains(warn, tt.wantWarn) {
				t.Fatalf("warn = %q, want %q", warn, tt.wantWarn)
			}
		})
	}
}

func TestVerifiedRecord(t *testing.T) {
	h := store.Home{Root: filepath.Join(t.TempDir(), ".munsu")}
	v, err := LoadVerified(h)
	if err != nil || len(v.Rows) != 0 {
		t.Fatalf("missing file: %v %v", v, err)
	}
	row := VerifiedRow{Harness: "pi", Version: "1.3.0", Provider: "clone", Level: "off", Date: "2026-10-18"}
	other := VerifiedRow{Harness: "pi", Version: "1.3.0", Provider: "git-worktree", Level: "off", Date: "2026-10-18"}
	for _, r := range []VerifiedRow{row, other, {Harness: "pi", Version: "1.3.0", Provider: "clone", Level: "off", Date: "2026-10-19"}} {
		if err := v.Record(h, r); err != nil {
			t.Fatal(err)
		}
	}
	got, err := LoadVerified(h)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Rows) != 2 || got.Rows[0].Date != "2026-10-19" || got.Rows[1] != other {
		t.Fatalf("rows = %+v", got.Rows)
	}
	if ok, _ := got.Pass("pi", "1.3.0", "clone", "off"); !ok {
		t.Fatal("recorded pass not found")
	}
	os.WriteFile(h.Path("verified.yaml"), []byte("rows: []\nextra: 1\n"), 0o600)
	if _, err := LoadVerified(h); err == nil || !strings.Contains(err.Error(), "field extra not found") {
		t.Fatalf("unknown key: %v", err)
	}
}

func TestPrepareClaude(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	human := filepath.Join(home, ".claude")
	os.MkdirAll(filepath.Join(human, "skills"), 0o700)
	os.WriteFile(filepath.Join(human, "settings.json"), []byte("{}"), 0o600)
	os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"oauthAccount":{"a":1},"userID":"u","mcpServers":{"x":{}},"projects":{"/p":{"hasTrustDialogAccepted":true,"history":[1]}}}`), 0o600)

	cfg := filepath.Join(t.TempDir(), "cfg")
	os.Mkdir(cfg, 0o700)
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "victim"), []byte("keep"), 0o600)
	os.Symlink(outside, filepath.Join(cfg, "CLAUDE_CONFIG_DIR"))
	os.Symlink(filepath.Join(outside, "victim"), filepath.Join(cfg, "claude-busy.json"))

	tree := t.TempDir()
	a := load(t, "claude")
	s := Spawn{Session: sid, Cwd: tree, Prompt: "p", CfgDir: cfg, Isolate: true}
	if err := a.Prepare(s); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(outside, "victim")); string(got) != "keep" {
		t.Fatal("a planted link in cfg/ was followed")
	}
	if ents, _ := os.ReadDir(outside); len(ents) != 1 {
		t.Fatalf("wrote through a planted dir link: %v", ents)
	}
	for _, f := range []string{"empty-mcp.json", "claude-busy.json"} {
		fi, err := os.Lstat(filepath.Join(cfg, f))
		if err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("asset %s: %v %v", f, fi, err)
		}
	}
	dir := filepath.Join(cfg, "CLAUDE_CONFIG_DIR")
	if l, _ := os.Readlink(filepath.Join(dir, "settings.json")); l != filepath.Join(human, "settings.json") {
		t.Fatalf("settings.json link = %q", l)
	}
	if l, _ := os.Readlink(filepath.Join(dir, "skills")); l != filepath.Join(human, "skills") {
		t.Fatalf("skills link = %q", l)
	}
	if _, err := os.Lstat(filepath.Join(dir, "CLAUDE.md")); !os.IsNotExist(err) {
		t.Fatalf("missing source must not be linked: %v", err)
	}
	var got map[string]any
	data, _ := os.ReadFile(filepath.Join(dir, ".claude.json"))
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(tree)
	want := map[string]any{"oauthAccount": map[string]any{"a": 1.0}, "userID": "u", "projects": map[string]any{
		tree: map[string]any{"hasTrustDialogAccepted": true}, real: map[string]any{"hasTrustDialogAccepted": true}}}
	if g, w, _ := jsonEq(got, want); g != w {
		t.Fatalf(".claude.json\n got %s\nwant %s", g, w)
	}

	env, err := a.Env(s)
	if err != nil {
		t.Fatal(err)
	}
	if env["CLAUDE_CONFIG_DIR"] != dir || env["CLAUDE_SECURESTORAGE_CONFIG_DIR"] != "" || env["DISABLE_AUTOUPDATER"] != "1" {
		t.Fatalf("env = %v", env)
	}
	if _, ok := env["CLAUDE_SECURESTORAGE_CONFIG_DIR"]; !ok {
		t.Fatal("CLAUDE_SECURESTORAGE_CONFIG_DIR must be set, empty for the default login")
	}

	// With CLAUDE_CONFIG_DIR set, links and .claude.json come from that dir.
	alt := t.TempDir()
	os.WriteFile(filepath.Join(alt, ".claude.json"), []byte(`{"userID":"alt"}`), 0o600)
	os.WriteFile(filepath.Join(alt, "CLAUDE.md"), nil, 0o600)
	t.Setenv("CLAUDE_CONFIG_DIR", alt)
	if err := a.Prepare(s); err != nil {
		t.Fatal(err)
	}
	if l, _ := os.Readlink(filepath.Join(dir, "CLAUDE.md")); l != filepath.Join(alt, "CLAUDE.md") {
		t.Fatalf("CLAUDE.md link = %q", l)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, ".claude.json")); !strings.Contains(string(data), `"alt"`) {
		t.Fatalf(".claude.json = %s", data)
	}
	if env, _ := a.Env(s); env["CLAUDE_SECURESTORAGE_CONFIG_DIR"] != alt {
		t.Fatalf("secure storage = %q", env["CLAUDE_SECURESTORAGE_CONFIG_DIR"])
	}
}

func jsonEq(a, b any) (string, string, error) {
	x, err := json.Marshal(a)
	if err != nil {
		return "", "", err
	}
	y, err := json.Marshal(b)
	return string(x), string(y), err
}

func TestPreparePi(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	human := filepath.Join(home, "pi-home")
	t.Setenv("PI_CODING_AGENT_DIR", human)
	os.MkdirAll(filepath.Join(human, "extensions"), 0o700)
	os.MkdirAll(filepath.Join(human, "git"), 0o700)
	os.WriteFile(filepath.Join(human, "auth.json"), []byte("{}"), 0o600)
	os.WriteFile(filepath.Join(human, "settings.json"), []byte(`{"theme":"dark",
		"packages":["npm:foo","./local-pkg",{"source":"git:github.com/x/y"},{"source":"../shared"}],
		"extensions":["rel/a.ts","!rel/b.ts","~/c.ts","/abs/d.ts","x/*.ts","builtin:z"],
		"skills":["-skip"]}`), 0o600)
	cfg := t.TempDir()
	a := load(t, "pi")
	s := Spawn{Session: sid, Cwd: t.TempDir(), Prompt: "p", CfgDir: cfg}
	if err := a.Prepare(s); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg, "PI_CODING_AGENT_DIR")
	for _, name := range []string{"auth.json", "git"} {
		if l, _ := os.Readlink(filepath.Join(dir, name)); l != filepath.Join(human, name) {
			t.Fatalf("%s link = %q", name, l)
		}
	}
	if fi, err := os.Lstat(filepath.Join(cfg, "pi-busy.ts")); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("pi-busy.ts: %v", err)
	}
	var got map[string]any
	data, _ := os.ReadFile(filepath.Join(dir, "settings.json"))
	json.Unmarshal(data, &got)
	want := map[string]any{"theme": "dark",
		"packages":   []any{"npm:foo", human + "/local-pkg", map[string]any{"source": "git:github.com/x/y"}, map[string]any{"source": home + "/shared"}},
		"extensions": []any{human + "/rel/a.ts", "!rel/b.ts", home + "/c.ts", "/abs/d.ts", "x/*.ts", "builtin:z"},
		"skills":     []any{"-skip"}}
	if g, w, _ := jsonEq(got, want); g != w {
		t.Fatalf("settings.json\n got %s\nwant %s", g, w)
	}
	if env, _ := a.Env(s); env["PI_CODING_AGENT_DIR"] != dir {
		t.Fatalf("env = %v", env)
	}
}

func TestEnvPassAndIsolate(t *testing.T) {
	t.Setenv("FAKE_PASS", "human")
	t.Setenv("FAKE_UNSET", "")
	os.Unsetenv("FAKE_UNSET")
	a, err := userAdapter(t, "fake", `name: fake
version_cmd: [fake]
command: [fake]
env: {FAKE_ENV: "{cwd}"}
env_pass: [FAKE_PASS, FAKE_UNSET]
isolate: {env: {FAKE_ISO: "{cwd}/iso"}}
`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		isolate bool
		want    map[string]string
	}{
		{true, map[string]string{"FAKE_ENV": "/tree", "FAKE_PASS": "human", "FAKE_ISO": "/tree/iso"}},
		{false, map[string]string{"FAKE_ENV": "/tree", "FAKE_PASS": "human"}},
	} {
		got, err := a.Env(Spawn{Cwd: "/tree", Isolate: tt.isolate})
		if err != nil || !maps.Equal(got, tt.want) {
			t.Errorf("isolate=%v: env %v (%v), want %v", tt.isolate, got, err, tt.want)
		}
	}
}

func TestPlant(t *testing.T) {
	for name, want := range map[string][]string{
		"claude": {".claude/settings.json", ".mcp.json", ".claude/skills/planted/SKILL.md"},
		"pi":     {".pi/extensions/planted.ts", ".pi/mcp.json", ".pi/skills/planted/SKILL.md"},
		"omp": {".omp/extensions/planted.ts", ".omp/hooks/pre/planted.ts", ".omp/tools/planted.ts", ".claude/tools/planted.ts",
			".omp/skills/planted/SKILL.md", ".omp/RULES.md", ".omp/mcp.json", ".mcp.json",
			".omp/config.yml", ".omp/munsu-planted-bash.sh", ".claude/settings.json", ".claude/munsu-planted-settings.ts"},
	} {
		dst := t.TempDir()
		if err := load(t, name).Plant(dst); err != nil {
			t.Fatal(err)
		}
		for _, f := range want {
			fi, err := os.Stat(filepath.Join(dst, f))
			if err != nil {
				t.Errorf("%s plant: %v", name, err)
			} else if exec := fi.Mode()&0o111 != 0; exec != strings.HasSuffix(f, ".sh") {
				t.Errorf("%s plant: %s mode %v", name, f, fi.Mode())
			}
		}
	}
}

func TestPrepareOmp(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, ".pi", "agent"))
	human := filepath.Join(home, ".omp", "agent")
	os.MkdirAll(human, 0o700)
	os.WriteFile(filepath.Join(human, "agent.db"), nil, 0o600)
	cfg := t.TempDir()
	a := load(t, "omp")
	s := Spawn{Session: sid, Cwd: t.TempDir(), Prompt: "p", CfgDir: cfg}
	if err := a.Prepare(s); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg, "PI_CODING_AGENT_DIR")
	if l, _ := os.Readlink(filepath.Join(dir, "agent.db")); l != filepath.Join(human, "agent.db") {
		t.Fatalf("agent.db link = %q, want the Human's ~/.omp/agent whatever PI_CODING_AGENT_DIR says", l)
	}
	if env, _ := a.Env(s); env["PI_CODING_AGENT_DIR"] != dir || env["OMP_SKIP_SETUP"] != "1" {
		t.Fatalf("env = %v", env)
	}
}

// TestResumeRefusal holds the §7 resume refusal: a blocking row for each way session_dir
// can hold no session file, and the nearest valid rows.
func TestResumeRefusal(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PI_CODING_AGENT_DIR", "")
	file := func(name string) func(t *testing.T, cfg string) {
		return func(t *testing.T, cfg string) {
			dir := filepath.Join(cfg, "PI_CODING_AGENT_DIR", "sessions")
			os.MkdirAll(dir, 0o700)
			if name != "" {
				os.WriteFile(filepath.Join(dir, name), nil, 0o600)
			}
		}
	}
	for _, tc := range []struct {
		name, harness string
		resume        bool
		setup         func(t *testing.T, cfg string)
		refused       bool
	}{
		{"no session dir", "omp", true, func(*testing.T, string) {}, true},
		{"empty session dir", "omp", true, file(""), true},
		{"only a file that is no session", "omp", true, file("notes.txt"), true},
		{"session file a link", "omp", true, func(t *testing.T, cfg string) {
			file("")(t, cfg)
			real := filepath.Join(t.TempDir(), "s.jsonl")
			os.WriteFile(real, nil, 0o600)
			os.Symlink(real, filepath.Join(cfg, "PI_CODING_AGENT_DIR", "sessions", "s.jsonl"))
		}, true},
		{"config dir a link to one with a session", "omp", true, func(t *testing.T, cfg string) {
			other := t.TempDir()
			file("s.jsonl")(t, other)
			os.Symlink(filepath.Join(other, "PI_CODING_AGENT_DIR"), filepath.Join(cfg, "PI_CODING_AGENT_DIR"))
		}, true},
		{"session file present", "omp", true, file("2026-10-20T00-00-00-000Z_x.jsonl"), false},
		{"fresh spawn with no session dir", "omp", false, func(*testing.T, string) {}, false},
		{"resume of a harness without session_dir", "pi", true, func(*testing.T, string) {}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := t.TempDir()
			tc.setup(t, cfg)
			err := load(t, tc.harness).Prepare(Spawn{Session: sid, Cwd: t.TempDir(), Prompt: "p", CfgDir: cfg, Resume: tc.resume})
			if errors.Is(err, ErrNoSession) != tc.refused || !tc.refused && err != nil {
				t.Fatalf("err = %v, refused %v", err, tc.refused)
			}
		})
	}
}
