package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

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
		"EnterPlanMode", "ExitPlanMode", "PushNotification", "ProposeGoal"}
	// Role args come before deny_tools and isolate.argv, so theirs are the last flags.
	claude := func(session []string, iso bool, role ...string) []string {
		out := slices.Concat([]string{"claude"}, session, []string{"--permission-mode", "bypassPermissions", "--settings", cfg + "/claude-busy.json"}, role, claudeDeny)
		if iso {
			out = append(out, "--setting-sources", "user", "--strict-mcp-config", "--mcp-config", cfg+"/empty-mcp.json")
		}
		return append(out, "--", "read {session} $MUNSU_BRIEF")
	}
	pi := func(iso bool, role ...string) []string {
		out := slices.Concat([]string{"pi", "--session-id", sid, "-e", cfg + "/pi-busy.ts"}, role, []string{"--exclude-tools", "ask_user_question"})
		if iso {
			out = append(out, "--no-approve", "--no-mcp")
		}
		return append(out, "--", "read {session} $MUNSU_BRIEF")
	}
	codex := func(role ...string) []string {
		return slices.Concat([]string{"codex", "--dangerously-bypass-approvals-and-sandbox",
			"--disable", "hooks", "-c", "check_for_update_on_startup=false",
			"-c", `notify=["/bin/sh", "-c", "echo gen=$MUNSU_GEN state=done > \"$MUNSU_BUSY\""]`}, role,
			[]string{"-c", "features.goals=false", "-c", "features.apps=false", "-c", "agents.enabled=false", "--", "read {session} $MUNSU_BRIEF"})
	}
	omp := func(resume, iso bool, role ...string) []string {
		out := []string{"omp", "--session-dir", cfg + "/sessions"}
		if resume {
			out = append(out, "--continue")
		}
		out = slices.Concat(out, []string{"--auto-approve", "--config", cfg + "/omp-approval.yml", "--cwd", "/tree", "-e", cfg + "/omp-busy.ts", "--config", cfg + "/omp-steer.yml"}, role, []string{"--config", cfg + "/omp-deny.yml"})
		if iso {
			out = append(out, "--no-extensions", "--no-skills", "--no-rules", "--config", cfg+"/omp-isolate.yml")
		}
		return append(out, "--", "read {session} $MUNSU_BRIEF")
	}
	role := []string{"--model", "{cwd}"}
	tests := []struct {
		name, harness string
		resume, iso   bool
		role          []string
		model, effort string
		want          []string
	}{
		{"claude fresh", "claude", false, false, nil, "", "", claude([]string{"--session-id", sid}, false)},
		{"claude resume", "claude", true, false, nil, "", "", claude([]string{"--resume", sid}, false)},
		{"claude isolate", "claude", false, true, nil, "", "", claude([]string{"--session-id", sid}, true)},
		{"claude role args", "claude", false, true, role, "", "", claude([]string{"--session-id", sid}, true, role...)},
		{"pi fresh", "pi", false, false, nil, "", "", pi(false)},
		{"pi resume", "pi", true, false, nil, "", "", pi(false)},
		{"pi isolate", "pi", false, true, nil, "", "", pi(true)},
		{"pi role args", "pi", true, true, role, "", "", pi(true, role...)},
		{"omp fresh", "omp", false, false, nil, "", "", omp(false, false)},
		{"omp resume", "omp", true, false, nil, "", "", omp(true, false)},
		{"omp isolate", "omp", false, true, nil, "", "", omp(false, true)},
		{"omp role args", "omp", true, true, role, "", "", omp(true, true, role...)},
		{"claude model and effort", "claude", false, true, role, "opus", "high",
			claude([]string{"--session-id", sid}, true, "--model", "opus", "--effort", "high", "--model", "{cwd}")},
		{"pi model and thinking", "pi", false, false, nil, "anthropic/claude-opus-5-5", "xhigh", pi(false, "--model", "anthropic/claude-opus-5-5", "--thinking", "xhigh")},
		{"omp model and thinking", "omp", false, false, nil, "opus", "", omp(false, false, "--model", "opus")},
		{"codex fresh", "codex", false, false, nil, "", "", codex()},
		{"codex resume is the floor", "codex", true, false, nil, "", "", codex()},
		{"codex model and effort", "codex", false, false, nil, "gpt-5.5-codex", "high", codex("--model", "gpt-5.5-codex", "-c", `model_reasoning_effort="high"`)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := load(t, tt.harness).Argv(Spawn{Session: sid, Cwd: "/tree", Prompt: "read {session} $MUNSU_BRIEF",
				CfgDir: cfg, Resume: tt.resume, Isolate: tt.iso, RoleArgs: tt.role, Model: tt.model, Effort: tt.effort})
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
args: ["{asset:empty-mcp.json}", "{cfg}", '{"json":{"literal":1}}']
prompt_arg: ["{prompt}"]
`)
	if err != nil {
		t.Fatal(err)
	}
	ok := Spawn{Session: sid, Cwd: "/tree", Prompt: "p", CfgDir: "/cfg"}
	tests := []struct {
		name  string
		edit  func(a *Adapter, s *Spawn)
		want  string
		extra []string
	}{
		{"all values present", func(*Adapter, *Spawn) {}, "", nil},
		{"empty session", func(_ *Adapter, s *Spawn) { s.Session = "" }, "{session}: no value", nil},
		{"empty cwd", func(_ *Adapter, s *Spawn) { s.Cwd = "" }, "{cwd}: no value", nil},
		{"empty prompt", func(_ *Adapter, s *Spawn) { s.Prompt = "" }, "{prompt}: no value", nil},
		{"no cfg dir", func(_ *Adapter, s *Spawn) { s.CfgDir = "" }, "{asset:empty-mcp.json}: no cfg dir", nil},
		{"no cfg dir for {cfg}", func(a *Adapter, s *Spawn) { a.Args, s.CfgDir = []string{"{cfg}"}, "" }, "{cfg}: no cfg dir", nil},
		{"unknown asset", func(a *Adapter, _ *Spawn) { a.Args = []string{"{asset:nope.json}"} }, "{asset:nope.json}: no such asset", nil},
		{"asset escaping", func(a *Adapter, _ *Spawn) { a.Args = []string{"{asset:../harness.go}"} }, "no such asset", nil},
		{"argument on cfg", func(a *Adapter, _ *Spawn) { a.Args = []string{"{cfg:x}"} }, "{cfg:x}: unknown placeholder", nil},
		{"unknown placeholder", func(a *Adapter, _ *Spawn) { a.Args = []string{"{tree}"} }, "{tree}: unknown placeholder", nil},
		{"model key without a role model", func(a *Adapter, _ *Spawn) { a.Model = []string{"--model", "{model}"} }, "", nil},
		{"role model on an adapter with no model key", func(_ *Adapter, s *Spawn) { s.Model = "opus" }, "role sets model…harness fake has no key", nil},
		{"role model on an adapter with a model key", func(a *Adapter, s *Spawn) { a.Model, s.Model = []string{"--model", "{model}"}, "opus" }, "", []string{"--model", "opus"}},
		{"role effort on an adapter with no effort key", func(_ *Adapter, s *Spawn) { s.Effort = "high" }, "role sets effort…harness fake has no key", nil},
		{"role effort on an adapter with an effort key", func(a *Adapter, s *Spawn) { a.Effort, s.Effort = []string{"--effort", "{effort}"}, "high" }, "", []string{"--effort", "high"}},
		{"argument on a plain one", func(a *Adapter, _ *Spawn) { a.Args = []string{"{session:x}"} }, "unknown placeholder", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, s := *a, ok
			tt.edit(&b, &s)
			got, err := b.Argv(s)
			if tt.want == "" {
				want := slices.Concat([]string{"fake", "/tree", sid, "/cfg/empty-mcp.json", "/cfg", `{"json":{"literal":1}}`}, tt.extra, []string{"p"})
				if err != nil || !slices.Equal(got, want) {
					t.Fatalf("got %q, %v; want %q", got, err, want)
				}
				return
			}
			rest := fmt.Sprint(err)
			for _, tok := range strings.Split(tt.want, "…") {
				i := strings.Index(rest, tok)
				if err == nil || i < 0 {
					t.Fatalf("err = %v, want %q", err, tt.want)
				}
				rest = rest[i+len(tok):]
			}
		})
	}
}

func TestLoad(t *testing.T) {
	base := "name: fake\nversion_cmd: [fake]\ncommand: [fake]\n"
	tests := []struct {
		name, file, body, want string
	}{
		{"valid file", "fake", base + "attention: {trust_gate: [x]}\n", ""},
		{"unknown key", "fake", base + "colour: red\n", "fake.yaml…line 4…colour is not a key"},
		{"attention code in the set", "fake", base + "attention: {mcp_gate: [x]}\n", ""},
		{"attention code outside the set", "fake", base + "attention: {cost_gate: [x]}\n", `unknown attention code "cost_gate"`},
		{"name matches file", "fake", base, ""},
		{"name differs from file", "other", base, `other.yaml: file names "fake"`},
		{"name with a path, file on disk", "sub/fake", "name: sub/fake\nversion_cmd: [fake]\ncommand: [fake]\n", `unknown harness "sub/fake"`},
		{"dot-prefixed name, file on disk", ".fake", "name: .fake\nversion_cmd: [fake]\ncommand: [fake]\n", `unknown harness ".fake"`},
		{"bare slash name, file on disk", "/", "name: /\nversion_cmd: [fake]\ncommand: [fake]\n", `unknown harness "/"`},
		{"inner dot in name, file on disk", "fa.ke", "name: fa.ke\nversion_cmd: [fake]\ncommand: [fake]\n", ""},
		{"command and version_cmd present", "fake", "name: fake\nversion_cmd: [fake]\ncommand: [fake]\n", ""},
		{"command missing", "fake", "name: fake\nversion_cmd: [fake]\n", "fake.yaml…command and version_cmd…required"},
		{"version_cmd missing", "fake", "name: fake\ncommand: [fake]\n", "command and version_cmd…required"},
		{"placeholders in the set, asset present", "fake", base + "session_new: [\"{session}\"]\nenv: {A: \"{cfg}\"}\nisolate: {plant: \"{asset:pi-plant/}\"}\nargs: [\"{asset:empty-mcp.json}\"]\n", ""},
		{"placeholder outside the set", "fake", base + "session_new: [\"{sesion}\"]\n", "fake.yaml…{sesion}…unknown placeholder"},
		{"asset missing", "fake", base + "env: {A: \"{asset:nope.json}\"}\n", "fake.yaml…{asset:nope.json}…no such asset"},
		{"{model} in env", "fake", base + "env: {A: \"{model}\"}\n", "fake.yaml…{model}…only the model key…not env"},
		{"{effort} in the model key", "fake", base + "model: [--model, \"{model}-{effort}\"]\n", "{effort}…only the effort key…not model"},
		{"quiet_ignore that compiles", "fake", base + "quiet_ignore: ['^\\($']\n", ""},
		{"quiet_ignore that does not compile", "fake", base + "quiet_ignore: ['^($']\n", `fake.yaml…quiet_ignore "^($"…error parsing regexp`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := userAdapter(t, tt.file, tt.body)
			bad := (tt.want == "") != (err == nil) || errors.Is(err, ErrNoHarness) != strings.HasPrefix(tt.want, "unknown harness")
			rest := fmt.Sprint(err)
			for _, tok := range strings.Split(tt.want, "…") {
				i := strings.Index(rest, tok)
				if bad = bad || i < 0; bad {
					break
				}
				rest = rest[i+len(tok):]
			}
			if bad {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
	for _, name := range []string{"gemini", ""} {
		if _, err := Load(name, t.TempDir()); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("unknown harness %q", name)) || !strings.Contains(err.Error(), "munsu harness list") {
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
	dialog := []string{"Do you want to proceed?", "❯ 1. Yes", "  2. No", "Esc to cancel · Tab to amend"}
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
		{"usage_limit past the window once a turn ended", screen("You've hit your session limit · resets 3pm", 0, 0), Window{Hooked: true, Ended: true}, "usage_limit"},
		{"usage_limit past the window, no turn ended", screen("You've hit your session limit · resets 3pm", 0, 0), Window{Hooked: true}, ""},
		{"usage_limit in the window once a turn ended", screen("You've hit your session limit · resets 3pm", 0, 0), Window{Ended: true}, "usage_limit"},
		{"usage_limit in the window, no turn ended", screen("You've hit your session limit · resets 3pm", 0, 0), Window{}, ""},
		{"usage_limit at exit, no turn ended", screen("You've hit your session limit · resets 3pm", 0, 0), Window{Exited: true}, ""},
		{"usage_limit 13th line from bottom", screen("You've hit your session limit · resets 3pm", 12, 0), Window{Ended: true}, ""},
		{"other codes stay closed past the window", screen("Not logged in · Run /login", 0, 0), Window{Hooked: true}, ""},
		{"needs_input mid-session", dialog, Window{Hooked: true}, "needs_input"},
		{"needs_input in the start window", dialog, Window{}, "needs_input"},
		{"needs_input never at exit", dialog, Window{Hooked: true, Exited: true}, ""},
		{"needs_input needs every line", []string{"Enter to set as default · s to use this session only · Esc to cancel"}, Window{Hooked: true}, ""},
		{"a marker's lines in order", []string{"Esc to cancel", "Do you want to proceed?"}, Window{Hooked: true}, ""},
		{"a showing marker wins over needs_input", append(screen("Yes, I trust this folder", 0, 0), "    Accept    Decline", "  Esc to cancel"), Window{}, "trust_gate"},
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
	box := func(mid ...string) []string {
		return append(append([]string{"● ok", "", "──────────"}, mid...), "──────────", "  ⏵⏵ auto mode on")
	}
	tall := func(top string) []string {
		return append(append([]string{top}, screen("...", 20, 0)...), box("❯")...)
	}
	for _, r := range []struct {
		row    string
		empty  []string
		screen []string
		want   bool
	}{
		{"an empty composer between borders", []string{"─", "❯", "─"}, box("❯"), true},
		{"SGR kept, a reverse-video cursor cell", []string{"─", "❯", "─"}, box("\x1b[2m❯ \x1b[7m \x1b[0m"), true},
		{"a blank composer line", []string{"─", "", "─"}, box(""), true},
		{"a one-line draft", []string{"─", "❯", "─"}, box("❯ keep me"), false},
		{"a wrapped draft", []string{"─", "❯", "─"}, box("❯ keep me and more", "  of it"), false},
		{"ghost text, read with SGR", []string{"─", "❯", "─"}, box("❯ \x1b[2mTry \"fix lint\"\x1b[0m"), false},
		{"a busy line high above", []string{"─", "❯", "─"}, tall("✻ Working… (esc to interrupt)"), false},
		{"an attention marker high above", []string{"─", "❯", "─"}, tall("Yes, I trust this folder"), false},
		{"a quiet line high above", []string{"─", "❯", "─"}, tall("● ok"), true},
		{"a border line with text in it", []string{"─", "❯", "─"}, []string{"── title ──", "❯", "──────────"}, false},
		{"the composer above the bottom 12", []string{"─", "❯", "─"}, append(box("❯"), screen("...", 12, 0)...), false},
		{"no empty markers", nil, box("❯"), false},
	} {
		a.Composer = Composer{Border: "─", HerdrEmpty: r.empty, Busy: []string{"esc to interrupt"}}
		if got := a.Empty(r.screen); got != r.want {
			t.Errorf("%s: empty %v, want %v", r.row, got, r.want)
		}
	}
}

// TestMarkers: each built-in's markers for a code match the screen line its bundle draws for
// it, and not the nearest line that does not stop the seat. Its composer markers prove empty only
// the idle screens of testdata/lead: captures of each harness's lead on tmux, with no SGR, as herdr
// reads a screen drawn in the default style, and claude's on herdr, as herdr's visible read gave
// them.
func TestMarkers(t *testing.T) {
	for _, tc := range []struct {
		harness, code, line string
		want                bool
	}{
		{"claude", "usage_limit", "  ⎿  You've hit your session limit · resets 3pm (Asia/Saigon)", true},
		{"claude", "usage_limit", "You've hit your weekly limit · resets Oct 25", true},
		{"claude", "usage_limit", "You've hit your limit · resets 9pm", true},
		{"claude", "usage_limit", "You're out of extra usage · resets 9pm", true},
		{"claude", "usage_limit", "You've hit your fast limit · resets in 5m", false},
		{"pi", "usage_limit", "Error: You have hit your ChatGPT usage limit (plus plan). Try again in ~158 min.", true},
		{"pi", "usage_limit", "Error: 429 insufficient_quota: You exceeded your current quota", true},
		{"pi", "usage_limit", "Error: 429 rate limit exceeded, retrying", false},
		{"omp", "usage_limit", "Error: You have hit your ChatGPT usage limit (pro plan). Try again in ~20 min.", true},
		{"omp", "usage_limit", "Claude usage limit reached — a short wrap-up allowance runs first, then extra usage.", false},
		{"codex", "usage_limit", "■ You've hit your usage limit. Try again in 1 hour 35 minutes.", true},
		{"codex", "usage_limit", "The usage limit docs say the 5h window resets on its own.", false},
		{"claude", "bypass_consent_gate", "  By proceeding, you accept all responsibility for actions taken while running in Bypass", true},
		{"claude", "bypass_consent_gate", "Yes, I accept the finding and fixed it.", false},
		{"claude", "bypass_consent_gate", "  ⏵⏵ bypass permissions on (shift+tab to cycle) · ← for agents", false},
		{"claude", "mcp_gate", "  New MCP server found in this project: probe", true},
		{"claude", "mcp_gate", "  2 new MCP servers found in this project", true},
		{"claude", "mcp_gate", " Space to select · Esc to reject all", true},
		{"claude", "mcp_gate", "MCP server failed to connect recently; not retrying yet", false},
		{"claude", "needs_input", "⏺ All tests pass.\n\n" + strings.Repeat("─", 100) + "\n  Resume this conversation?\n\n  This conversation has been inactive for 1h 4m and is 182.3k tokens long. Resuming it will use about 12% of your 5-hour usage limit.\n\n  ❯ Resume\n    Start a new conversation\n\n  Enter to confirm · Esc to dismiss", true},
		// The same dialog at 50 columns with a draft behind it: 15 lines, its title out of the bottom 12.
		{"claude", "needs_input", "  Resume this conversation?\n\n  This conversation has been inactive for 1h 4m\n  and is 182.3k tokens long. Resuming it will use\n  about 12% of your 5-hour usage limit.\n  Your unsent message will still be there after\n  you answer.\n\n  ❯ Resume\n    Start a new conversation\n    Claude can look this one up if you refer to\n    it later\n\n  ↑/↓ to pick a row first · Enter to confirm ·\n  Esc to dismiss", true},
		{"claude", "needs_input", "  Goal active · running 3m · 2 turns · 12.3k tokens\n  /goal clear to stop early · Esc to dismiss", false},
	} {
		code, ok := load(t, tc.harness).Attention(strings.Split(tc.line, "\n"), Window{Ended: true})
		if ok != tc.want || ok && code != tc.code {
			t.Errorf("%s %q: %q %v, want %s %v", tc.harness, tc.line, code, ok, tc.code, tc.want)
		}
	}
	read := func(name string) []string {
		b, err := os.ReadFile(filepath.Join("testdata", "lead", name+".txt"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	}
	adapters := map[string]*Adapter{}
	for _, h := range []string{"claude", "pi", "omp", "codex"} {
		adapters[h] = load(t, h)
	}
	ghost, running := read("claude-idle"), read("claude-busy-late")
	running[13] = ghost[13]
	boxed, emptied, picker := read("pi-fresh"), read("omp-multi"), append(read("omp-idle"), "  /model   Select model", "  /new     Start a new session")
	asked := read("omp-idle")
	asked[10], asked[11] = "  Always for this session", "  Allow once"
	emptied[13] = "\x1b[38;2;244;76;43m╰─ \x1b[39m"
	boxed[11] = "\x1b[39mzqx draft 7731\x1b[7m \x1b[0m"
	ghost[13] += "\x1b[2mrun the tests\x1b[0m"
	for _, r := range []struct {
		row    string
		screen []string
		herdr  bool
	}{
		{"claude idle after a turn", read("claude-idle"), true},
		{"claude idle, read again", read("claude-idle-2"), true},
		{"claude fresh", read("claude-fresh"), true},
		{"claude 20s after a turn with prompt suggestions on, none shown", read("claude-suggest"), true},
		{"claude ghost text after the prompt", ghost, false},
		{"claude draft", read("claude-draft"), false},
		{"claude wrapped draft", read("claude-wrap"), false},
		{"claude multi-line draft", read("claude-multi"), false},
		{"claude turn running, early", read("claude-busy-early"), false},
		{"claude turn running, late", read("claude-busy-late"), false},
		{"claude turn running, its prompt drawn as when idle", running, false},
		{"claude permission dialog", read("claude-perm"), false},
		{"claude elicitation form", read("claude-elicit-form"), false},
		{"claude elicitation url", read("claude-elicit-url"), false},
		{"claude gone, its shell", read("claude-shell"), false},
		{"pi idle after a turn", read("pi-idle"), true},
		{"pi idle, read again", read("pi-idle-2"), true},
		{"pi fresh under an update box", read("pi-fresh"), true},
		{"pi has no dialog: the gated command ran and pi is idle", read("pi-perm"), true},
		{"pi draft", read("pi-draft"), false},
		{"pi draft under an update box", boxed, false},
		{"pi wrapped draft", read("pi-wrap"), false},
		{"pi multi-line draft", read("pi-multi"), false},
		{"pi turn running, early", read("pi-busy-early"), false},
		{"pi turn running, late", read("pi-busy-late"), false},
		{"pi gone, its last frame above the shell", read("pi-shell"), true},
		{"omp idle after a turn", read("omp-idle"), true},
		{"omp idle, read again", read("omp-idle-2"), true},
		{"omp fresh under an update box", read("omp-fresh"), true},
		{"omp draft", read("omp-draft"), false},
		{"omp wrapped draft", read("omp-wrap"), false},
		{"omp multi-line draft", read("omp-multi"), false},
		{"omp multi-line draft, its first line emptied", emptied, false},
		{"omp picker below an empty composer", picker, false},
		{"omp turn running, early", read("omp-busy-early"), false},
		{"omp turn running, late", read("omp-busy-late"), false},
		{"omp approval dialog", read("omp-perm"), false},
		{"omp approval dialog for a cfg:// change, always for this session", read("omp-cfg"), false},
		{"omp approval dialog's last lines above an empty composer", asked, false},
		{"omp gone, its last frame above the shell", read("omp-shell"), false},
	} {
		plain := make([]string, len(r.screen))
		for i, l := range r.screen {
			plain[i] = sgr.ReplaceAllString(l, "")
		}
		for h, a := range adapters {
			own := strings.HasPrefix(r.row, h+" ")
			if got := a.Empty(plain); got != (own && r.herdr) {
				t.Errorf("%s: %s reads it empty on herdr %v, want %v", r.row, h, got, own && r.herdr)
			}
			if code, _ := a.Attention(plain, Window{}); (code == "needs_input") != (own && (r.row == "claude permission dialog" || strings.HasPrefix(r.row, "omp approval dialog") || strings.HasPrefix(r.row, "claude elicitation"))) {
				t.Errorf("%s: %s reads attention %q", r.row, h, code)
			}
		}
	}
	idle := read("claude-herdr-idle")
	at := func(l string) []string { s := slices.Clone(idle); s[41] = l; return s }
	above := func(l1, l2 string) []string { s := slices.Clone(idle); s[38], s[39] = l1, l2; return s }
	for _, r := range []struct {
		row    string
		screen []string
		want   bool
	}{
		{"claude idle after a turn", idle, true},
		{"claude fresh, a placeholder dim after the prompt", read("claude-herdr-fresh"), false},
		{"claude draft", at("❯\u00a0zqx draft 7731\r"), false},
		{"claude ghost text after the prompt", at("❯\u00a0\x1b[0m\x1b[2mrun the tests\x1b[0m\r"), false},
		{"claude turn running, its prompt grey", at("\x1b[0m\x1b[38;2;153;153;153m❯\u00a0\x1b[0m\r"), false},
		{"claude resume dialog above an empty composer", above("    Start a new conversation\r", "  Enter to confirm · Esc to dismiss\r"), false},
		{"claude resume dialog's lines out of order", above("  Enter to confirm · Esc to dismiss\r", "    Start a new conversation\r"), true},
	} {
		for h, a := range adapters {
			if got := a.Empty(r.screen); got != (h == "claude" && r.want) {
				t.Errorf("herdr's read, %s: %s reads it empty %v, want %v", r.row, h, got, h == "claude" && r.want)
			}
		}
	}
	// quiet_ignore leaves out of the silent hash only the lines that tick while a turn runs. The
	// claude-sleep and claude-list fixtures are frames 006, 052 and 061 of a live tmux capture of
	// a 100s tool call and the list after it; tmux gives a fixture as a seat's tmux read gives it.
	tmux := func(name string) []string {
		s := read(name)
		for i, l := range s {
			s[i] = strings.TrimRight(sgr.ReplaceAllString(l, ""), " ")
		}
		return s
	}
	with := func(s []string, i int, l string) []string { s = slices.Clone(s); s[i] = l; return s }
	// spaced is s as herdr's read gives it, each line's trailing spaces kept.
	spaced := func(s []string) []string {
		s = slices.Clone(s)
		for i := range s {
			s[i] += " "
		}
		return s
	}
	early, late, list := read("claude-sleep-early"), read("claude-sleep-late"), read("claude-list")
	ended := with(with(with(late, 12, "⏺ Running the sleep script and waiting for it to finish"), 13, "  ⎿  $ sh /tmp/work.XXXXX/ga-sleep.sh"), 14, "")
	omp, ompLate := tmux("omp-busy-early"), tmux("omp-busy-late")
	for _, r := range []struct {
		harness, row string
		a, b         []string
		same         bool
	}{
		{"claude", "a tool call 92s apart, only timers changed", early, late, true},
		{"claude", "a tool call, its spinner drawn as * (claude's other frame table)", early, with(late, 45, strings.Replace(late[45], "✽", "*", 1)), true},
		{"claude", "a tool call off macOS in reduced motion, its ⎿ with a no-break space",
			with(with(with(early, 12, strings.Replace(early[12], "⏺", "●", 1)), 13, strings.Replace(early[13], "⎿  ", "⎿  ", 1)), 45, strings.Replace(early[45], "✻", "●", 1)),
			with(late, 45, strings.Replace(late[45], "✽", "●", 1)), true},
		{"claude", "a tool call, a line outside its timers changed", late, with(late, 10, "⏺ I'll run it now."), false},
		{"claude", "a list streaming, a line in its middle changed", list, with(list, 24, "  40. Dams hold back lakes."), false},
		{"claude", "a timer line with a new line above it", late, slices.Insert(slices.Clone(late), 12, "⏺ Read the script first"), false},
		{"claude", "a tool's header blinking with no timer, after the tool ends", ended, with(ended, 12, "  Running the sleep script and waiting for it to finish"), false},
		{"pi", "a turn running, early and late: its spinner and tool timer changed", tmux("pi-busy-early"), tmux("pi-busy-late"), true},
		{"pi", "a turn running, its lines as herdr gives them, trailing spaces kept", spaced(tmux("pi-busy-early")), spaced(tmux("pi-busy-late")), true},
		{"omp", "a turn running, early with late's status line and tool footer", omp, with(with(omp, 11, ompLate[11]), 14, ompLate[14]), true},
		{"omp", "a turn running, early and late: a task label showed", omp, ompLate, false},
		{"codex", "claude's tool call, no quiet_ignore", early, late, false},
	} {
		a := adapters[r.harness]
		if got := slices.Equal(a.Loud(r.a), a.Loud(r.b)); got != r.same {
			t.Errorf("%s %s: the same to the silent hash %v, want %v", r.harness, r.row, got, r.same)
		}
	}
	for _, l := range []string{"  Rivers · 5s) of silt, then more", "⏺ It took · 5s to start", "  ⎿  $ sleep (5s) && echo", "* Working… (5s) later"} {
		if got := adapters["claude"].Loud([]string{l}); len(got) != 1 {
			t.Errorf("claude left out %q", l)
		}
	}
	if got := adapters["codex"].Loud(early); !slices.Equal(got, early) {
		t.Error("an adapter with no quiet_ignore left out lines")
	}
}

// TestBusyHooks runs each built-in's inline busy writers as the harness would and reads the
// result back: a turn's end is marked, a claude turn an API error ended reads as unknown, and
// an MCP elicitation's answer writes the latest state again, unchanged, and no other
// notification, such as a permission prompt, writes anything.
func TestBusyHooks(t *testing.T) {
	type entry struct {
		Matcher string
		Hooks   []struct{ Command string }
	}
	var hooks struct{ Hooks map[string][]entry }
	data, _ := fs.ReadFile(builtin, "builtin/assets/claude-busy.json")
	if err := json.Unmarshal(data, &hooks); err != nil {
		t.Fatal(err)
	}
	codex := load(t, "codex")
	notify := codex.Args[len(codex.Args)-1]
	var argv []string
	if err := json.Unmarshal([]byte(strings.TrimPrefix(notify, "notify=")), &argv); err != nil {
		t.Fatal(err)
	}
	ran, all := map[string]bool{}, 0
	for _, h := range hooks.Hooks {
		all += len(h)
	}
	for _, tc := range []struct {
		event, kind string // kind is a notification's type, which a matcher of names must list
		argv        []string
		want        Busy
		ended, kept bool // kept is the file written again, unchanged
	}{
		{"SessionStart", "", nil, Idle, false, false},
		{"UserPromptSubmit", "", nil, Working, false, false},
		{"Stop", "", nil, Idle, true, false},
		{"StopFailure", "", nil, Unknown, true, false},
		{"Notification", "elicitation_response", nil, Unknown, false, true},
		{"Notification", "permission_prompt", nil, Unknown, false, false},
		{"codex notify", "", append(argv, `{"type":"agent-turn-complete"}`), Idle, true, false},
	} {
		busy := filepath.Join(t.TempDir(), "busy")
		os.WriteFile(busy, []byte("gen=3 state=seed\n"), 0o600)
		old := time.Now().Add(-time.Hour)
		os.Chtimes(busy, old, old)
		argvs := [][]string{tc.argv}
		if tc.argv == nil {
			argvs = nil
			for i, e := range hooks.Hooks[tc.event] {
				if e.Matcher == "" || slices.Contains(strings.Split(e.Matcher, "|"), tc.kind) {
					ran[fmt.Sprint(tc.event, i)] = true
					for _, h := range e.Hooks {
						argvs = append(argvs, []string{"/bin/sh", "-c", h.Command})
					}
				}
			}
		}
		for _, argv := range argvs {
			cmd := exec.Command(argv[0], argv[1:]...)
			cmd.Env = []string{GenEnv + "=3", BusyEnv + "=" + busy}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s: %v %s", tc.event, err, out)
			}
		}
		got, _ := os.ReadFile(busy)
		fi, _ := os.Stat(busy)
		if ParseBusy(got, 3) != tc.want || Ended(got, 3) != tc.ended || tc.kept != (string(got) == "gen=3 state=seed\n" && fi.ModTime().After(old)) {
			t.Errorf("%s %s wrote %q, want %v ended %v kept %v", tc.event, tc.kind, got, tc.want, tc.ended, tc.kept)
		}
	}
	if len(ran) != all {
		t.Errorf("claude-busy.json has %d hooks, the table runs %d", all, len(ran))
	}
	// omp and pi write the line from an extension, which no test host can run: each state it puts,
	// rendered as its template literal would be, reads back as the hook state it names.
	write := regexp.MustCompile("writeFileSync\\(file, `([^`]*)`\\)")
	put := regexp.MustCompile(`put\("([a-z]+)"\)`)
	for _, name := range []string{"omp", "pi"} {
		a, file := load(t, name), name+"-busy.ts"
		src, err := fs.ReadFile(a.assets, file)
		m := write.FindSubmatch(src)
		if err != nil || !slices.Contains(a.Args, "{asset:"+file+"}") || !strings.Contains(string(src), "const file = process.env."+BusyEnv+";") || m == nil {
			t.Fatalf("%s: %s does not write $%s from its args: %v", name, file, BusyEnv, err)
		}
		states := map[string]bool{}
		for _, p := range put.FindAllSubmatch(src, -1) {
			s := string(p[1])
			line := strings.NewReplacer("${process.env."+GenEnv+"}", "3", "${state}", s, `\n`, "\n").Replace(string(m[1]))
			if states[s] = true; ParseBusy([]byte(line), 3) == Unknown {
				t.Errorf("%s: put(%q) writes %q, which reads as no hook state", name, s, line)
			}
		}
		if !states["idle"] || !states["busy"] || !states["done"] {
			t.Errorf("%s: %s puts %v, want idle, busy and done", name, file, states)
		}
	}
	if got := Adapters.Builtins(); !slices.Equal(got, []string{"claude", "codex", "omp", "pi"}) {
		t.Errorf("built-in adapters %v; each one's hook-state writer belongs in this test", got)
	}
}

func TestParseBusy(t *testing.T) {
	tests := []struct {
		data  string
		want  Busy
		ended bool
	}{
		{"gen=3 state=busy\n", Working, false},
		{"gen=3 state=idle", Idle, false},
		{"gen=2 state=idle\n", Unknown, false},
		{"gen=31 state=idle\n", Unknown, false},
		{"", Unknown, false},
		{"gen=3", Unknown, false},
		{"gen=3 state=asleep", Unknown, false},
		{"gen=3 state=idle extra", Unknown, false},
		{"gen=3 state=done\n", Idle, true},
		{"gen=3 state=failed\n", Unknown, true},
		{"gen=2 state=failed\n", Unknown, false},
		{"gen=2 state=done\n", Unknown, false},
		{"gen=3 state=done extra", Unknown, false},
		{"gen=3 busy", Unknown, false},
		{"gen=3 done", Unknown, false},
	}
	for _, tt := range tests {
		d := []byte(tt.data)
		if got, ended := ParseBusy(d, 3), Ended(d, 3); got != tt.want || ended != tt.ended || Failed(d, 3) != (ended && got == Unknown) {
			t.Errorf("ParseBusy(%q) = %v ended %v failed %v, want %v %v", tt.data, got, ended, Failed(d, 3), tt.want, tt.ended)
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
	// A child left holding stdout past the exit does not hold Version.
	a.VersionCmd = []string{"/bin/sh", "-c", "echo 2.1.303; sleep 10 &"}
	start := time.Now()
	if v, err := a.Version(); v != "2.1.303" || err != nil || time.Since(start) > 5*time.Second {
		t.Fatalf("with a child holding stdout: got %q %v after %s", v, err, time.Since(start))
	}
	a.VersionCmd = []string{"/bin/echo", "no version here"}
	if _, err := a.Version(); err == nil || !strings.Contains(err.Error(), "printed no version") {
		t.Fatalf("err = %v", err)
	}
}

func TestCheckRefusals(t *testing.T) {
	a := load(t, "claude")
	v := &Verified{Rows: []VerifiedRow{
		{Harness: "claude", Version: "2.1.300", Provider: "git-worktree", Args: a.ArgsKey("", "", []string{"--x", "y"}), Date: "2026-10-19"},
	}}
	tests := []struct {
		name, version, provider string
		args                    []string
		wantErr, wantWarn       string
	}{
		{"below min_version", "2.1.299", "git-worktree", []string{"--x", "y"}, "below min_version 2.1.300", ""},
		{"equal to min_version", "2.1.300", "git-worktree", []string{"--x", "y"}, "", ""},
		{"shorter version below", "2.1", "git-worktree", []string{"--x", "y"}, "below min_version", ""},
		{"no live pass", "2.1.300", "clone", []string{"--x", "y"}, "no live pass for clone", ""},
		{"no live pass for these args", "2.1.300", "git-worktree", []string{"--x y"}, "no live pass for git-worktree…fingerprint " + a.ArgsKey("", "", []string{"--x y"}) + "…munsu harness verify claude --layout l --project p", ""},
		{"pass at another version", "2.1.303", "git-worktree", []string{"--x", "y"}, "", "passed at another version"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			warn, err := a.Check(v, tt.version, Key{tt.provider, a.ArgsKey("", "", tt.args)}, "munsu harness verify claude --layout l --project p")
			bad := (tt.wantErr == "") != (err == nil)
			rest := fmt.Sprint(err)
			for _, tok := range strings.Split(tt.wantErr, "…") {
				i := strings.Index(rest, tok)
				if bad = bad || i < 0; bad {
					break
				}
				rest = rest[i+len(tok):]
			}
			if bad {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			if tt.wantWarn == "" && warn != nil || tt.wantWarn != "" && (warn == nil || !strings.Contains(warn.Error(), tt.wantWarn)) {
				t.Fatalf("warn = %v, want %q", warn, tt.wantWarn)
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
	row := VerifiedRow{Harness: "pi", Version: "1.3.0", Provider: "clone", Date: "2026-10-18"}
	other := VerifiedRow{Harness: "pi", Version: "1.3.0", Provider: "git-worktree", Date: "2026-10-18"}
	for _, r := range []VerifiedRow{row, other, {Harness: "pi", Version: "1.3.0", Provider: "clone", Date: "2026-10-19"}} {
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
	if ok, _ := got.Pass("pi", "1.3.0", Key{"clone", ""}); !ok {
		t.Fatal("recorded pass not found")
	}
	os.WriteFile(h.Verified(), []byte("rows: []\nextra: 1\n"), 0o600)
	if _, err := LoadVerified(h); err == nil || !strings.Contains(err.Error(), "field extra not found") {
		t.Fatalf("unknown key: %v", err)
	}
}

// TestPrepare: cfg/ gets only the assets the argv and env name, and nothing is written
// outside it: the harness reads the Human's own config. A planted link
// in cfg/ is never followed.
func TestPrepare(t *testing.T) {
	for _, tc := range []struct {
		harness string
		assets  []string
		env     map[string]string
	}{
		{"claude", []string{"claude-busy.json", "empty-mcp.json"}, map[string]string{"DISABLE_AUTOUPDATER": "1", "CLAUDE_CODE_SEND_FEEDBACK": "0", "CLAUDE_CODE_ENABLE_PROMPT_SUGGESTION": "false"}},
		{"pi", []string{"pi-busy.ts"}, map[string]string{}},
		{"omp", []string{"omp-approval.yml", "omp-busy.ts", "omp-deny.yml", "omp-isolate.yml", "omp-steer.yml"}, map[string]string{"OMP_SKIP_SETUP": "1"}},
	} {
		t.Run(tc.harness, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			cfg := filepath.Join(t.TempDir(), "cfg")
			os.Mkdir(cfg, 0o700)
			outside := t.TempDir()
			os.WriteFile(filepath.Join(outside, "victim"), []byte("keep"), 0o600)
			os.Symlink(filepath.Join(outside, "victim"), filepath.Join(cfg, tc.assets[0]))
			a := load(t, tc.harness)
			s := Spawn{Session: sid, Cwd: t.TempDir(), Prompt: "p", CfgDir: cfg, Isolate: true}
			if err := a.Prepare(s); err != nil {
				t.Fatal(err)
			}
			if got, _ := os.ReadFile(filepath.Join(outside, "victim")); string(got) != "keep" {
				t.Fatal("a planted link in cfg/ was followed")
			}
			var got []string
			ents, _ := os.ReadDir(cfg)
			for _, e := range ents {
				if !e.Type().IsRegular() {
					t.Fatalf("cfg/%s is not a regular file", e.Name())
				}
				got = append(got, e.Name())
			}
			if !slices.Equal(got, tc.assets) {
				t.Fatalf("cfg/ holds %v, want %v", got, tc.assets)
			}
			if ents, _ := os.ReadDir(home); len(ents) != 0 {
				t.Fatalf("wrote into HOME: %v", ents)
			}
			if env, err := a.Env(s, os.Environ()); err != nil || !maps.Equal(env, tc.env) {
				t.Fatalf("env = %v, %v; want %v", env, err, tc.env)
			}
		})
	}
}

func TestEnvPassAndIsolate(t *testing.T) {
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
		got, err := a.Env(Spawn{Cwd: "/tree", Isolate: tt.isolate}, []string{"FAKE_PASS=human"})
		if err != nil || !maps.Equal(got, tt.want) {
			t.Errorf("isolate=%v: env %v (%v), want %v", tt.isolate, got, err, tt.want)
		}
	}
}

func TestPlant(t *testing.T) {
	for name, want := range map[string][]string{
		"claude": {".claude/settings.json", ".mcp.json"},
		"pi":     {".pi/extensions/planted.ts", ".pi/mcp.json"},
		"omp": {".omp/extensions/planted.ts", ".omp/hooks/pre/planted.ts", ".omp/tools/planted.ts", ".claude/tools/claude-planted.ts",
			".omp/mcp.json", ".mcp.json", ".claude/settings.json", ".claude/munsu-planted-settings.ts"},
	} {
		dst := t.TempDir()
		if err := load(t, name).Plant(dst); err != nil {
			t.Fatal(err)
		}
		var got []string
		err := filepath.WalkDir(dst, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				rel, _ := filepath.Rel(dst, p)
				got = append(got, rel)
			}
			return err
		})
		slices.Sort(got)
		slices.Sort(want)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s plant: %v (%v), want %v", name, got, err, want)
		}
	}
}

// TestResumeRefusal holds the resume refusal: a blocking row for each way session_dir
// can hold no session file, and the nearest valid rows.
func TestResumeRefusal(t *testing.T) {
	file := func(name string) func(t *testing.T, cfg string) {
		return func(t *testing.T, cfg string) {
			dir := filepath.Join(cfg, "sessions")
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
			os.Symlink(real, filepath.Join(cfg, "sessions", "s.jsonl"))
		}, true},
		{"session dir a link to one with a session", "omp", true, func(t *testing.T, cfg string) {
			other := t.TempDir()
			file("s.jsonl")(t, other)
			os.Symlink(filepath.Join(other, "sessions"), filepath.Join(cfg, "sessions"))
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

func TestModels(t *testing.T) {
	for _, c := range []struct {
		name string
		cmd  []string
		want []string
	}{
		{"json selectors", []string{"/bin/echo", `{"models":[{"selector":"anthropic/opus","id":"opus"},{"selector":"openai/gpt"}]}`}, []string{"anthropic/opus", "openai/gpt"}},
		{"table under a header", []string{"/usr/bin/printf", "provider  model  context\nanthropic opus 1M\n\nopenai gpt 200K\n"}, []string{"anthropic/opus", "openai/gpt"}},
		{"failing command", []string{"/usr/bin/false"}, nil},
		{"no models_cmd", nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := (&Adapter{ModelsCmd: c.cmd}).Models(); !slices.Equal(got, c.want) {
				t.Fatalf("Models() = %q, want %q", got, c.want)
			}
		})
	}
}
