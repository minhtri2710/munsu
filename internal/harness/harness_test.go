package harness

import (
	"cmp"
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
	"github.com/minhtri2710/munsu/internal/testwait"
)

const sid = "0b9f6c3e-1d2a-4c5b-8e7f-9a0b1c2d3e4f"

func load(t *testing.T, name string) *Adapter {
	t.Helper()
	a, err := Load(name, t.TempDir())
	noErr(t, err)
	return a
}

func userAdapter(t *testing.T, name, body string) (*Adapter, error) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name+".yaml")
	noErr(t, os.MkdirAll(filepath.Dir(path), 0o700))
	noErr(t, os.WriteFile(path, []byte(body), 0o600))
	return Load(name, dir)
}

// inOrder reports whether s holds want's "…"-separated tokens in order.
func inOrder(s, want string) bool {
	for _, tok := range strings.Split(want, "…") {
		i := strings.Index(s, tok)
		if i < 0 {
			return false
		}
		s = s[i+len(tok):]
	}
	return true
}

func TestArgvGolden(t *testing.T) {
	t.Setenv("PATH", "")
	cfg := "/s/cfg"
	claudeDeny := []string{"--disallowedTools", "AskUserQuestion", "Agent", "SendMessage", "CronCreate",
		"ScheduleWakeup", "Monitor", "RemoteTrigger", "EnterWorktree", "ExitWorktree",
		"EnterPlanMode", "ExitPlanMode", "PushNotification", "ProposeGoal"}
	claude := func(session []string, iso bool, role ...string) []string {
		out := slices.Concat([]string{"claude"}, session, []string{"--permission-mode", "bypassPermissions", "--settings", cfg + "/claude-busy.json"}, role, claudeDeny)
		if iso {
			out = append(out, "--setting-sources", "user", "--strict-mcp-config", "--mcp-config", cfg+"/empty-mcp.json")
		}
		return append(out, "--", "read {session} $MUNSU_BRIEF")
	}
	piAt := func(session []string, iso bool, role ...string) []string {
		out := slices.Concat([]string{"pi"}, session, []string{"-e", cfg + "/pi-busy.ts"}, role, []string{"--exclude-tools", "ask_user_question"})
		if iso {
			out = append(out, "--no-approve", "--no-mcp")
		}
		return append(out, "--", "read {session} $MUNSU_BRIEF")
	}
	pi := func(iso bool, role ...string) []string { return piAt([]string{"--session-id", sid}, iso, role...) }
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
		{"claude fork", "claude", false, false, nil, "", "", claude([]string{"--resume", "src", "--fork-session", "--session-id", sid}, false)},
		{"pi fork", "pi", false, true, nil, "", "", piAt([]string{"--fork", "src", "--session-id", sid}, true)},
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
				CfgDir: cfg, Source: map[bool]string{true: "src"}[strings.HasSuffix(tt.name, " fork")], Resume: tt.resume, Isolate: tt.iso, RoleArgs: tt.role, Model: tt.model, Effort: tt.effort})
			noErr(t, err)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("argv\n got %q\nwant %q", got, tt.want)
			}
		})
	}
	// A headless run takes the headless args in place of the session flags, a resume's too.
	for name, want := range map[string][]string{
		"claude": claude([]string{"-p", "--output-format", "stream-json", "--verbose", "--session-id", sid}, true),
		"codex":  slices.Concat([]string{"codex", "exec", "--json", "--skip-git-repo-check"}, codex()[1:]),
		"pi":     slices.Concat([]string{"pi", "-p", "--mode", "json"}, pi(true)[1:]),
		"omp":    nil,
	} {
		got, err := load(t, name).Argv(Spawn{Session: sid, Cwd: "/tree", Prompt: "read {session} $MUNSU_BRIEF", CfgDir: cfg, Resume: true, Isolate: name != "codex", Headless: true})
		if !slices.Equal(got, want) || (want == nil) != (err != nil) || err != nil && !strings.Contains(err.Error(), "harness omp has no headless block") {
			t.Errorf("%s headless argv %q, %v; want %q", name, got, err, want)
		}
	}
}

func TestPlaceholderErrors(t *testing.T) {
	if _, err := load(t, "codex").Argv(Spawn{Source: "src", Session: "s", Prompt: "p", CfgDir: "/s"}); err == nil || !strings.Contains(err.Error(), "no session_fork") {
		t.Fatalf("a fork on a harness that forks none: %v", err)
	}
	a, err := userAdapter(t, "fake", `name: fake
version_cmd: [fake, -v]
command: [fake, "{cwd}"]
session_new: ["{session}"]
args: ["{asset:empty-mcp.json}", "{cfg}", '{"json":{"literal":1}}']
prompt_arg: ["{prompt}"]
`)
	noErr(t, err)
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
			if err == nil || !inOrder(err.Error(), tt.want) {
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
		{"min_version not a dotted number", "fake", base + "min_version: v2.1\n", "fake.yaml…min_version…v2.1…dotted number"},
		{"min_version a dotted number", "fake", base + "min_version: \"2\"\n", ""},
		{"quiet_ignore that compiles", "fake", base + "quiet_ignore: ['^\\($']\n", ""},
		{"quiet_ignore that does not compile", "fake", base + "quiet_ignore: ['^($']\n", `fake.yaml…quiet_ignore "^($"…error parsing regexp`},
		{"headless format in the set", "fake", base + "headless: {args: [-p, \"{session}\"], format: codex-jsonl}\n", ""},
		{"session_fork with its two placeholders", "fake", base + "session_store: claude\nsession_resume: [r]\nsession_fork: [\"{source}\", \"{session}\"]\n", ""},
		{"session_fork with no {source}", "fake", base + "session_store: claude\nsession_resume: [r]\nsession_fork: [\"{session}\"]\n", "session_fork needs"},
		{"session_fork with no session_store", "fake", base + "session_resume: [r]\nsession_fork: [\"{source}\", \"{session}\"]\n", "session_fork needs"},
		{"{source} in another key", "fake", base + "session_new: [\"{source}\"]\n", "{source}…only the session_fork key…not session_new"},
		{"session_rewind as a cut command", "fake", base + "session_store: claude\nsession_resume: [r]\nsession_rewind: [\"{source}\", \"{point}\", \"{session}\"]\n", ""},
		{"session_rewind with no {point}", "fake", base + "session_store: claude\nsession_resume: [r]\nsession_rewind: [\"{source}\", \"{session}\"]\n", "session_rewind needs"},
		{"session_rewind of a cut file", "fake", base + "session_store: pi\nsession_resume: [r]\nsession_rewind: [\"{source}\", \"{session}\"]\n", ""},
		{"session_rewind of a cut file with {point}", "fake", base + "session_store: pi\nsession_resume: [r]\nsession_rewind: [\"{source}\", \"{point}\", \"{session}\"]\n", "session_rewind needs"},
		{"session_rewind with no session_resume", "fake", base + "session_store: claude\nsession_rewind: [\"{source}\", \"{point}\", \"{session}\"]\n", "session_rewind needs"},
		{"{point} in another key", "fake", base + "session_new: [\"{point}\"]\n", "{point}…only the session_rewind key…not session_new"},
		{"headless format outside the set", "fake", base + "headless: {format: text}\n", `fake.yaml: headless format "text" is not one of`},
		{"live with its format and {session}", "fake", base + "live: {args: [\"{session}\"], format: pi-rpc}\n", ""},
		{"live format outside the set", "fake", base + "live: {args: [\"{session}\"], format: pi-jsonl}\n", "live needs {session}"},
		{"live with no {session}", "fake", base + "live: {format: pi-rpc}\n", "live needs {session}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := userAdapter(t, tt.file, tt.body)
			if (tt.want == "") != (err == nil) || errors.Is(err, ErrNoHarness) != strings.HasPrefix(tt.want, "unknown harness") || !inOrder(fmt.Sprint(err), tt.want) {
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
	a.ReadyMarkers = []string{"it’s READY>"}
	if !a.Ready(screen("it's READY>", 11, 5)) || a.Ready(screen("it's READY>", 12, 0)) {
		t.Fatal("ready markers must match in the bottom 12 lines only")
	}
}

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
		{"codex", "usage_limit", "■ You’ve hit your usage limit. Try again in 1 hour 35 minutes.", true},
		{"codex", "usage_limit", "■ You‘ve hit your usage limit. Try again in 1 hour 35 minutes.", true},
		{"codex", "usage_limit", "The usage limit docs say the 5h window resets on its own.", false},
		{"claude", "bypass_consent_gate", "  By proceeding, you accept all responsibility for actions taken while running in Bypass", true},
		{"claude", "bypass_consent_gate", "Yes, I accept the finding and fixed it.", false},
		{"claude", "bypass_consent_gate", "  ⏵⏵ bypass permissions on (shift+tab to cycle) · ← for agents", false},
		{"claude", "mcp_gate", "  New MCP server found in this project: probe", true},
		{"claude", "mcp_gate", "  2 new MCP servers found in this project", true},
		{"claude", "mcp_gate", " Space to select · Esc to reject all", true},
		{"claude", "mcp_gate", "MCP server failed to connect recently; not retrying yet", false},
		{"claude", "needs_input", "⏺ All tests pass.\n\n" + strings.Repeat("─", 100) + "\n  Resume this conversation?\n\n  This conversation has been inactive for 1h 4m and is 182.3k tokens long. Resuming it will use about 12% of your 5-hour usage limit.\n\n  ❯ Resume\n    Start a new conversation\n\n  Enter to confirm · Esc to dismiss", true},
		// The same dialog at 50 columns with a draft behind it: 15 lines, its title out of the
		// bottom 12.
		{"claude", "needs_input", "  Resume this conversation?\n\n  This conversation has been inactive for 1h 4m\n  and is 182.3k tokens long. Resuming it will use\n  about 12% of your 5-hour usage limit.\n  Your unsent message will still be there after\n  you answer.\n\n  ❯ Resume\n    Start a new conversation\n    Claude can look this one up if you refer to\n    it later\n\n  ↑/↓ to pick a row first · Enter to confirm ·\n  Esc to dismiss", true},
		{"claude", "needs_input", "  Goal active · running 3m · 2 turns · 12.3k tokens\n  /goal clear to stop early · Esc to dismiss", false},
	} {
		code, ok := load(t, tc.harness).Attention(strings.Split(tc.line, "\n"), Window{Ended: true})
		if ok != tc.want || ok && code != tc.code {
			t.Errorf("%s %q: %q %v, want %s %v", tc.harness, tc.line, code, ok, tc.code, tc.want)
		}
	}
	claude := load(t, "claude")
	for _, l := range []string{"  Rivers · 5s) of silt, then more", "⏺ It took · 5s to start", "  ⎿  $ sleep (5s) && echo", "* Working… (5s) later"} {
		if got := claude.Loud([]string{l}); len(got) != 1 {
			t.Errorf("claude left out %q", l)
		}
	}
}

func TestBusyHooks(t *testing.T) {
	type entry struct {
		Matcher string
		Hooks   []struct{ Command string }
	}
	var hooks struct{ Hooks map[string][]entry }
	data, _ := fs.ReadFile(builtin, "builtin/assets/claude-busy.json")
	noErr(t, json.Unmarshal(data, &hooks))
	codex := load(t, "codex")
	notify := codex.Args[len(codex.Args)-1]
	var argv []string
	noErr(t, json.Unmarshal([]byte(strings.TrimPrefix(notify, "notify=")), &argv))
	ran, all := map[string]bool{}, 0
	for _, h := range hooks.Hooks {
		all += len(h)
	}
	for _, tc := range []struct {
		event, kind string // kind is a notification's type, which a matcher of names must list
		argv        []string
		want        Busy
		ended, kept bool   // kept is the file written again, unchanged
		seed        string // the state before the hook runs, "seed" when empty; a whole line when it has gen=, "none" for no file
	}{
		{"SessionStart", "", nil, Idle, false, false, ""},
		{"UserPromptSubmit", "", nil, Working, false, false, ""},
		{"Stop", "", nil, Idle, true, false, ""},
		{"StopFailure", "", nil, Unknown, true, false, ""},
		{"PermissionRequest", "", nil, Working, false, false, ""},
		{"Elicitation", "", nil, Working, false, false, ""},
		{"Notification", "elicitation_response", nil, Unknown, false, true, ""},
		{"Notification", "elicitation_response", nil, Working, false, false, "input"},
		{"Notification", "elicitation_response", nil, Unknown, false, false, "gen=2 state=input"},
		{"Notification", "elicitation_response", nil, Unknown, false, false, "none"},
		{"Notification", "permission_prompt", nil, Unknown, false, false, ""},
		{"codex notify", "", append(argv, `{"type":"agent-turn-complete"}`), Idle, true, false, ""},
	} {
		busy := filepath.Join(t.TempDir(), "busy")
		old := time.Now().Add(-time.Hour)
		seed := "gen=3 state=" + cmp.Or(tc.seed, "seed") + "\n"
		if strings.HasPrefix(tc.seed, "gen=") {
			seed = tc.seed + "\n"
		}
		if tc.seed != "none" {
			noErr(t, errors.Join(os.WriteFile(busy, []byte(seed), 0o600), os.Chtimes(busy, old, old)))
		}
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
			if out, err := cmd.CombinedOutput(); err != nil || len(out) > 0 {
				t.Fatalf("%s %s: %v %s", tc.event, tc.seed, err, out)
			}
		}
		got, _ := os.ReadFile(busy)
		fi, _ := os.Stat(busy)
		// The next turn's line takes the end's place, so the end is kept beside it; codex writes no
		// other line.
		if _, err := os.Stat(busy + ".end"); (err == nil) != (tc.ended && tc.event != "codex notify") {
			t.Errorf("%s %s: end file %v, want it only at a turn's end", tc.event, tc.kind, err)
		}
		// Only a permission or elicitation dialog reads as input; an answered one is busy again.
		input := tc.event == "PermissionRequest" || tc.event == "Elicitation"
		if tc.seed == "none" || strings.HasPrefix(tc.seed, "gen=") {
			if want := map[bool]string{true: "", false: seed}[tc.seed == "none"]; string(got) != want || fi != nil && !fi.ModTime().Equal(old) {
				t.Errorf("%s %s on %q wrote %q or touched it", tc.event, tc.kind, tc.seed, got)
			}
			continue
		}
		if hs := ParseHookState(got, 3); hs.Busy != tc.want || hs.Ended != tc.ended || hs.Input != input || tc.kept != (string(got) == seed && fi.ModTime().After(old)) {
			t.Errorf("%s %s wrote %q, want %v ended %v input %v kept %v", tc.event, tc.kind, got, tc.want, tc.ended, input, tc.kept)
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
		if !strings.Contains(string(src), "if (state === \"done\") writeFileSync(`${file}.end`, \"\");") {
			t.Errorf("%s: %s keeps no turn end", name, file)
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
	hook := func(s string) string {
		return os.Expand(HookLine(s), func(k string) string { return map[string]string{GenEnv: "3"}[k] }) + "\n"
	}
	tests := []struct {
		data  string
		want  Busy
		ended bool
	}{
		{"gen=3 state=busy\n", Working, false},
		{"gen=3 state=input\n", Working, false},
		{"gen=2 state=input\n", Unknown, false},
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
		{hook("busy"), Working, false},
		{hook("input"), Working, false},
		{hook("idle"), Idle, false},
		{hook("done"), Idle, true},
		{hook("failed"), Unknown, true},
	}
	for _, tt := range tests {
		d := []byte(tt.data)
		hs := ParseHookState(d, 3)
		wantFailed := tt.ended && tt.want == Unknown
		wantInput := tt.want == Working && strings.Contains(tt.data, "input")
		if hs.Busy != tt.want || hs.Ended != tt.ended || hs.Failed != wantFailed || hs.Input != wantInput {
			t.Errorf("ParseHookState(%q) = %+v, want {%v %v %v %v}", tt.data, hs, tt.want, tt.ended, wantFailed, wantInput)
		}
		if got, ended := ParseBusy(d, 3), Ended(d, 3); got != tt.want || ended != tt.ended || Failed(d, 3) != wantFailed {
			t.Errorf("ParseBusy(%q) = %v ended %v failed %v, want %v %v", tt.data, got, ended, Failed(d, 3), tt.want, tt.ended)
		}
	}
}

func TestVersion(t *testing.T) {
	a, err := userAdapter(t, "fake", "name: fake\nversion_cmd: [/bin/echo, \"2.1.303 (Claude Code)\"]\ncommand: [fake]\n")
	noErr(t, err)
	if v, err := a.Version(); v != "2.1.303" || err != nil {
		t.Fatalf("got %q %v", v, err)
	}
	a.VersionCmd = []string{"/bin/sh", "-c", testwait.NewHold(t, "").Sh + "echo 2.1.303"}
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
	xy := a.ArgsKey("", "", []string{"--x", "y"})
	// A changed headless block is a new fingerprint, so its run needs a pass of its own.
	b := *a
	b.Headless = &Headless{Args: []string{"-p"}, Format: a.Headless.Format}
	// harness verify rewinds nothing, so the key that only a rewind takes makes no pass stale.
	cut := *load(t, "claude")
	cut.SessionRewind = append(slices.Clone(cut.SessionRewind), "--other")
	if cut.ArgsKey("", "", nil) != load(t, "claude").ArgsKey("", "", nil) {
		t.Fatal("ArgsKey covers session_rewind")
	}
	if b.ArgsKey("", "", []string{"--x", "y"}) == xy {
		t.Fatal("ArgsKey ignores the headless block")
	}
	v := &Verified{Rows: []VerifiedRow{
		{Harness: "claude", Version: "2.1.300", Provider: "git-worktree", Args: xy, Date: "2026-10-19"},
		{Harness: "claude", Version: "2.1.300", Provider: "clone", Args: xy, Date: "2026-10-19", Headless: true},
		{Harness: "claude", Version: "2.1.300", Provider: "git-worktree", Args: xy, Date: "2026-10-19", Headless: true, Writer: true},
	}, Failed: []FailedRow{
		{Harness: "claude", Version: "2.1.300", Provider: "clone", Args: xy, At: "2026-11-14T06:40:01Z", Cause: "idle: no prompt"},
		{Harness: "claude", Version: "2.1.300", Provider: "git-worktree", Args: xy, At: "2026-11-14T07:00:00Z", Cause: "ring: held"},
		{Harness: "claude", Version: "2.1.303", Provider: "git-worktree", Args: xy, At: "2026-11-14T06:41:00Z", Cause: "spawn: died"},
	}}
	tests := []struct {
		name, version, provider string
		args                    []string
		wantErr, wantWarn       string
		headless, writer        bool
	}{
		{"below min_version", "2.1.299", "git-worktree", []string{"--x", "y"}, "below min_version 2.1.300", "", false, false},
		{"equal to min_version", "2.1.300", "git-worktree", []string{"--x", "y"}, "", "", false, false},
		{"shorter version below", "2.1", "git-worktree", []string{"--x", "y"}, "below min_version", "", false, false},
		{"no live pass", "2.1.300", "clone", []string{"--x", "y"}, "no live pass for clone…the last verify failed at 2026-11-14T06:40:01Z: idle: no prompt…munsu harness verify", "", false, false},
		{"no live pass for these args", "2.1.300", "git-worktree", []string{"--x y"}, "no live pass for git-worktree…fingerprint " + a.ArgsKey("", "", []string{"--x y"}) + "…munsu harness verify claude --layout l --project p", "", false, false},
		{"pass at another version", "2.1.303", "git-worktree", []string{"--x", "y"}, "", "passed at another version; the last verify failed at 2026-11-14T06:41:00Z: spawn: died", false, false},
		{"a pane pass for a headless run", "2.1.300", "git-worktree", []string{"--x", "y"}, "no live pass for git-worktree headless with spawn fingerprint " + xy, "", true, false},
		{"a headless reader pass for a headless writer", "2.1.300", "clone", []string{"--x", "y"}, "no live pass for clone headless writer with spawn fingerprint " + xy, "", true, true},
		{"a headless writer pass", "2.1.300", "git-worktree", []string{"--x", "y"}, "", "", true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			warn, err := a.Check(v, tt.version, Key{Provider: tt.provider, Args: a.ArgsKey("", "", tt.args), Headless: tt.headless, Writer: tt.writer}, "munsu harness verify claude --layout l --project p")
			if (tt.wantErr == "") != (err == nil) || !inOrder(fmt.Sprint(err), tt.wantErr) {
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
		noErr(t, v.Record(h, r))
	}
	got, err := LoadVerified(h)
	noErr(t, err)
	if len(got.Rows) != 2 || got.Rows[0].Date != "2026-10-19" || got.Rows[1] != other {
		t.Fatalf("rows = %+v", got.Rows)
	}
	if ok, _ := got.Pass("pi", "1.3.0", Key{Provider: "clone"}); !ok {
		t.Fatal("recorded pass not found")
	}
	x := FailedRow{Harness: "pi", Version: "1.3.0", Provider: "clone", At: "2026-10-20T01:02:03Z", Cause: "idle: x"}
	y := FailedRow{Harness: "pi", Version: "1.3.0", Provider: "git-worktree", At: "2026-10-20T01:02:04Z", Cause: "ring: y"}
	x2 := FailedRow{Harness: "pi", Version: "1.3.0", Provider: "clone", At: "2026-10-20T02:00:00Z", Cause: "idle: x2"}
	for _, step := range []struct {
		do   func() error
		want []FailedRow
	}{
		{func() error { return got.RecordFail(h, x) }, []FailedRow{x}},
		{func() error { return got.RecordFail(h, y) }, []FailedRow{y, x}},
		{func() error { return got.RecordFail(h, x2) }, []FailedRow{x2, y}},
		{func() error { return got.Record(h, other) }, []FailedRow{x2}},
		{func() error { return got.Record(h, row) }, nil},
	} {
		noErr(t, step.do())
		if re, err := LoadVerified(h); err != nil || len(re.Rows) != 2 || !slices.Equal(re.Failed, step.want) {
			t.Fatalf("after a step: rows %+v failed %+v, want failed %+v: %v", re.Rows, re.Failed, step.want, err)
		}
	}
	os.WriteFile(h.Verified(), []byte("rows: []\nextra: 1\n"), 0o600)
	if _, err := LoadVerified(h); err == nil || !strings.Contains(err.Error(), "field extra not found") {
		t.Fatalf("unknown key: %v", err)
	}
}

// prepare runs Prepare with a root at the parent of s.CfgDir, as spawn runs it with one at the task
// dir.
func prepare(a *Adapter, s Spawn) error {
	rt, err := os.OpenRoot(filepath.Dir(s.CfgDir))
	if err != nil {
		return err
	}
	defer rt.Close()
	return a.Prepare(s, rt)
}

// TestPrepareStaysInRoot: Prepare writes only through the root. A cfg dir that is a link out is
// made a real dir; a seat dir above it swapped for a link out is an error, and nothing lands in
// the dir it points at, which holds a real cfg/.
func TestPrepareStaysInRoot(t *testing.T) {
	for _, tc := range []struct {
		name  string
		plant func(task, outside string) error
		want  string // "": prepared; else a token of the error
		bare  bool   // outside is the target of the cfg link, and must stay empty
	}{
		{"cfg a real dir", func(task, _ string) error { return os.MkdirAll(filepath.Join(task, "seats/s/cfg"), 0o700) }, "", false},
		{"cfg a link out", func(task, o string) error {
			return errors.Join(os.MkdirAll(filepath.Join(task, "seats/s"), 0o700), os.Symlink(o, filepath.Join(task, "seats/s/cfg")))
		}, "", true},
		{"seat dir swapped for a link out", func(task, o string) error {
			return errors.Join(os.Mkdir(filepath.Join(task, "seats"), 0o700), os.MkdirAll(filepath.Join(o, "cfg"), 0o700), os.Symlink(o, filepath.Join(task, "seats/s")))
		}, "escapes", false},
	} {
		task, outside := t.TempDir(), t.TempDir()
		noErr(t, tc.plant(task, outside))
		rt, err := os.OpenRoot(task)
		noErr(t, err)
		err = load(t, "claude").Prepare(Spawn{Session: sid, Cwd: t.TempDir(), Prompt: "p", CfgDir: filepath.Join(task, "seats/s/cfg"), Isolate: true}, rt)
		rt.Close()
		if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
		if ents, _ := os.ReadDir(filepath.Join(outside, "cfg")); len(ents) != 0 {
			t.Errorf("%s: %d files landed in the dir the link points at", tc.name, len(ents))
		}
		if ents, _ := os.ReadDir(outside); tc.bare && len(ents) != 0 {
			t.Errorf("%s: %d entries landed in the link's target", tc.name, len(ents))
		}
	}
	// Resumable refuses a session_dir that escapes cfg via "..".
	outside := t.TempDir()
	noErr(t, os.WriteFile(filepath.Join(outside, "s.jsonl"), []byte("{}\n"), 0o600))
	cfg := filepath.Join(t.TempDir(), "cfg")
	noErr(t, os.MkdirAll(cfg, 0o700))
	relOut, err := filepath.Rel(cfg, outside)
	noErr(t, err)
	escAdapter := &Adapter{Name: "esc", SessionDir: "{cfg}/" + relOut}
	if err := escAdapter.Resumable(Spawn{CfgDir: cfg, Resume: true}); err == nil || !strings.Contains(err.Error(), "not inside") {
		t.Errorf("Resumable with escaping session_dir = %v, want containment refusal", err)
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
			noErr(t, os.Symlink(filepath.Join(outside, "victim"), filepath.Join(cfg, tc.assets[0])))
			a := load(t, tc.harness)
			s := Spawn{Session: sid, Cwd: t.TempDir(), Prompt: "p", CfgDir: cfg, Isolate: true}
			noErr(t, prepare(a, s))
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
	noErr(t, err)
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
		rt, err := os.OpenRoot(dst)
		noErr(t, err)
		defer rt.Close()
		noErr(t, load(t, name).Plant(rt))
		var got []string
		err = filepath.WalkDir(dst, func(p string, d fs.DirEntry, err error) error {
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
			noErr(t, os.MkdirAll(dir, 0o700))
			if name != "" {
				noErr(t, os.WriteFile(filepath.Join(dir, name), nil, 0o600))
			}
		}
	}
	for _, tc := range []struct {
		name, harness string
		resume        bool
		setup         func(t *testing.T, cfg string)
		refused       bool
		unreadable    bool
	}{
		{"no session dir", "omp", true, func(*testing.T, string) {}, true, false},
		{"empty session dir", "omp", true, file(""), true, false},
		{"only a file that is no session", "omp", true, file("notes.txt"), true, false},
		{"session file a link", "omp", true, func(t *testing.T, cfg string) {
			file("")(t, cfg)
			real := filepath.Join(t.TempDir(), "s.jsonl")
			noErr(t, os.WriteFile(real, nil, 0o600))
			noErr(t, os.Symlink(real, filepath.Join(cfg, "sessions", "s.jsonl")))
		}, true, false},
		{"session dir a link to one with a session", "omp", true, func(t *testing.T, cfg string) {
			other := t.TempDir()
			file("s.jsonl")(t, other)
			noErr(t, os.Symlink(filepath.Join(other, "sessions"), filepath.Join(cfg, "sessions")))
		}, true, false},
		{"session dir unreadable", "omp", true, func(t *testing.T, cfg string) {
			file("s.jsonl")(t, cfg)
			noErr(t, os.Chmod(filepath.Join(cfg, "sessions"), 0))
			t.Cleanup(func() { os.Chmod(filepath.Join(cfg, "sessions"), 0o700) })
		}, false, true},
		{"session file present", "omp", true, file("2026-10-20T00-00-00-000Z_x.jsonl"), false, false},
		{"fresh spawn with no session dir", "omp", false, func(*testing.T, string) {}, false, false},
		{"resume of a harness without session_dir", "pi", true, func(*testing.T, string) {}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := t.TempDir()
			tc.setup(t, cfg)
			err := prepare(load(t, tc.harness), Spawn{Session: sid, Cwd: t.TempDir(), Prompt: "p", CfgDir: cfg, Resume: tc.resume})
			if errors.Is(err, ErrNoSession) != tc.refused || (err != nil) != (tc.refused || tc.unreadable) {
				t.Fatalf("err = %v, refused %v, unreadable %v", err, tc.refused, tc.unreadable)
			}
		})
	}
}

// TestSessionStores: adopt takes a session only while a regular file of the harness's own holds
// it, each refusal beside its nearest valid row: claude's in any project, pi's in the dir of the
// cwd as named, never read as a pattern.
func TestSessionStores(t *testing.T) {
	put := func(t *testing.T, p string) {
		noErr(t, os.MkdirAll(filepath.Dir(p), 0o700))
		noErr(t, os.WriteFile(p, []byte("{}\n"), 0o600))
	}
	claudeAt := func(home, proj string) string { return filepath.Join(home, ".claude", "projects", proj, sid+".jsonl") }
	piAt := func(home, dir string) string {
		return filepath.Join(home, ".pi", "agent", "sessions", dir, "2026-12-01T00-00-00-000Z_"+sid+".jsonl")
	}
	for _, tc := range []struct {
		name, store, cwd string
		setup            func(t *testing.T, home string)
		ok               bool
	}{
		{"claude, a transcript in another project", "claude", "/src", func(t *testing.T, h string) { put(t, claudeAt(h, "-elsewhere")) }, true},
		{"claude, a dangling link named as the transcript", "claude", "/src", func(t *testing.T, h string) {
			noErr(t, os.MkdirAll(filepath.Dir(claudeAt(h, "-src")), 0o700))
			noErr(t, os.Symlink(filepath.Join(h, "gone"), claudeAt(h, "-src")))
		}, false},
		{"claude, a dir named as the transcript", "claude", "/src", func(t *testing.T, h string) { noErr(t, os.MkdirAll(claudeAt(h, "-src"), 0o700)) }, false},
		{"pi, the transcript in its cwd's dir", "pi", "/src/[ab]", func(t *testing.T, h string) { put(t, piAt(h, "--src-[ab]--")) }, true},
		{"pi, the transcript only in a dir the cwd matches as a pattern", "pi", "/src/[ab]", func(t *testing.T, h string) { put(t, piAt(h, "--src-a--")) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			tc.setup(t, home)
			ss, ok := SessionsOf(&Adapter{SessionStore: tc.store})
			if !ok {
				t.Fatalf("no store %s", tc.store)
			}
			p, err := ss.File(home, tc.cwd, sid)
			if (err == nil) != tc.ok || !tc.ok && !errors.Is(err, ErrNoSessionFile) || tc.ok && !strings.HasSuffix(p, sid+".jsonl") {
				t.Fatalf("File = %q, %v; want ok %v", p, err, tc.ok)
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
		{"child holding stdout", []string{"/bin/sh", "-c", `HOLD echo '{"models":[{"selector":"a/b"}]}'`}, []string{"a/b"}},
		{"no models_cmd", nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			cmd := slices.Clone(c.cmd)
			if len(cmd) == 3 {
				if rest, ok := strings.CutPrefix(cmd[2], "HOLD "); ok {
					cmd[2] = testwait.NewHold(t, "").Sh + rest
				}
			}
			start := time.Now()
			if got := (&Adapter{ModelsCmd: cmd}).Models(); !slices.Equal(got, c.want) || time.Since(start) > 3*time.Second {
				t.Fatalf("Models() = %q after %s, want %q", got, time.Since(start), c.want)
			}
		})
	}
}

func TestAdapterCapabilities(t *testing.T) {
	claude, codex := load(t, "claude"), load(t, "codex")
	bare := &Adapter{Name: "bare"}
	for _, tc := range []struct {
		name     string
		a        *Adapter
		isolates bool
		headless bool
		format   string
		busyHook bool
	}{
		{"claude", claude, true, true, FormatClaude, true},
		{"codex", codex, false, true, FormatCodex, false},
		{"bare", bare, false, false, "", false},
	} {
		if tc.a.Isolates() != tc.isolates || tc.a.SupportsHeadless() != tc.headless ||
			tc.a.HeadlessFormat() != tc.format || tc.a.NeedsBusyHook() != tc.busyHook {
			t.Errorf("%s: got isolates=%v headless=%v format=%q busyHook=%v, want %v %v %q %v",
				tc.name, tc.a.Isolates(), tc.a.SupportsHeadless(), tc.a.HeadlessFormat(), tc.a.NeedsBusyHook(),
				tc.isolates, tc.headless, tc.format, tc.busyHook)
		}
	}
	acp := &Adapter{Name: "acp", Command: []string{"agent"}, SessionResume: []string{"--last"}, Headless: &Headless{Format: FormatACP}}
	const yes, part, no, unknown = CapSupported, CapRestricted, CapUnsupported, CapUnknown
	for _, tc := range []struct {
		a        *Adapter
		headless bool
		// want is interactive, resume, adopt, lineage, permissions, activity, usage, cost.
		want [8]CapState
	}{
		{claude, false, [8]CapState{yes, yes, yes, part, no, no, no, no}},
		{claude, true, [8]CapState{no, no, no, part, no, yes, yes, yes}},
		{codex, false, [8]CapState{yes, no, no, no, no, no, no, no}},
		{codex, true, [8]CapState{no, no, no, no, no, yes, yes, no}},
		{load(t, "omp"), false, [8]CapState{yes, yes, no, part, no, no, no, no}},
		{load(t, "pi"), false, [8]CapState{yes, yes, part, part, no, no, no, no}},
		{load(t, "pi"), true, [8]CapState{no, no, no, part, no, yes, yes, yes}},
		{acp, false, [8]CapState{unknown, part, no, no, no, no, no, no}},
		{acp, true, [8]CapState{no, no, no, no, part, part, part, part}},
	} {
		got := map[string]CapState{}
		for _, c := range tc.a.Capabilities(tc.headless) {
			if got[c.Name] = c.State; c.State == "" || c.Detail == "" {
				t.Errorf("%s headless=%v: %q has no state or detail", tc.a.Name, tc.headless, c.Name)
			}
		}
		for i, name := range []string{"interactive", "resume", "adopt", "lineage", "permissions", "activity", "usage", "cost"} {
			if got[name] != tc.want[i] {
				t.Errorf("%s headless=%v %s = %q, want %q", tc.a.Name, tc.headless, name, got[name], tc.want[i])
			}
		}
		if want := map[bool]CapState{true: yes, false: no}[!tc.headless && (tc.a == claude || tc.a.Name == "pi")]; got["fork"] != want {
			t.Errorf("%s headless=%v fork = %q, want %q", tc.a.Name, tc.headless, got["fork"], want)
		}
		if want := map[bool]CapState{true: yes, false: no}[!tc.headless && (tc.a == claude || tc.a.Name == "pi")]; got["rewind"] != want {
			t.Errorf("%s headless=%v rewind = %q, want %q", tc.a.Name, tc.headless, got["rewind"], want)
		}
		// Mail rung into a pane is not this.
		if got["steer"] != no {
			t.Errorf("%s headless=%v steer = %q, want %q", tc.a.Name, tc.headless, got["steer"], no)
		}
		if want := map[bool]CapState{true: part, false: no}[tc.headless && tc.a == acp || !tc.headless && (tc.a == claude || tc.a.Name == "pi")]; got["interrupt"] != want {
			t.Errorf("%s headless=%v interrupt = %q, want %q", tc.a.Name, tc.headless, got["interrupt"], want)
		}
	}
	if got := bare.Capabilities(true); got != nil {
		t.Errorf("an adapter with no headless block has headless capabilities %v", got)
	}
	for _, f := range Formats {
		for name, c := range map[string]capFact{"reports": headlessFormats[f].reports, "usage": headlessFormats[f].usage, "cost": headlessFormats[f].cost,
			"interrupt": headlessFormats[f].interrupt, "permissions": headlessFormats[f].permissions} {
			if c.state == "" || c.detail == "" {
				t.Errorf("format %s declares no %s capability", f, name)
			}
		}
	}
}

func TestEmptyComposer(t *testing.T) {
	a := load(t, "claude")
	box := func(lines ...string) []string {
		return append(append([]string{"──────────"}, lines...), "──────────")
	}
	for _, tc := range []struct {
		name   string
		screen []string
		want   bool
	}{
		{"empty claude composer", box("❯"), true},
		{"draft in composer", box("❯ keep me"), false},
		{"styled prompt with cursor", box("❯ \x1b[7m \x1b[0m"), true},
		{"busy line above", append([]string{"✻ Working… (esc to interrupt)"}, box("❯")...), false},
		{"lowercase cancel hint above", append([]string{"  ⎿  Running… (esc to cancel)"}, box("❯")...), false},
		{"no herdr_empty configured", box("❯"), false},
	} {
		ad := a
		if tc.name == "no herdr_empty configured" {
			ad = &Adapter{Name: "plain"}
		}
		if got := ad.EmptyComposer(tc.screen); got != tc.want {
			t.Errorf("%s: EmptyComposer = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func noErr(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
