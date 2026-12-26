package harness

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/minhtri2710/munsu/internal/asset"
	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
)

//go:embed builtin
var builtin embed.FS

const (
	TrustGate         = "trust_gate"
	HookTrustGate     = "hook_trust_gate"
	UpdateGate        = "update_gate"
	LoginRequired     = "login_required"
	MCPGate           = "mcp_gate"
	BypassConsentGate = "bypass_consent_gate"
	ResumeMenu        = "resume_menu"
	SessionNotFound   = "session_not_found"
	ModelUnavailable  = "model_unavailable"
	UsageLimit        = "usage_limit"
	NeedsInput        = "needs_input"
)

var Codes = []string{TrustGate, HookTrustGate, UpdateGate, LoginRequired, MCPGate,
	BypassConsentGate, ResumeMenu, SessionNotFound, ModelUnavailable, UsageLimit, NeedsInput}

// ClearsWithScreen tells whether code's flag clears once its dialog leaves the screen, with no
// hook state or ack.
func ClearsWithScreen(code string) bool { return code == NeedsInput }

// Fresh tells whether only a restart with --fresh takes a seat at code on: its pane has nothing
// to answer.
func Fresh(code string) bool { return code == SessionNotFound }

// Relaunch is, for a code no dialog answers, when a relaunch of a seat of harness name takes it
// on; it is empty for every other code.
func Relaunch(code, name string) string {
	switch code {
	case UsageLimit:
		return "Once the limit resets"
	case ModelUnavailable:
		return "Once " + name + " is updated"
	}
	return ""
}

var places = []store.Place{{T: reflect.TypeFor[Adapter](), Where: "at the top level"},
	{T: reflect.TypeFor[Isolate](), Where: "under isolate"}, {T: reflect.TypeFor[Composer](), Where: "under composer"},
	{T: reflect.TypeFor[Headless](), Where: "under headless"}, {T: reflect.TypeFor[Live](), Where: "under live"}}

type Adapter struct {
	Name          string   `yaml:",omitempty"`
	VersionCmd    []string `yaml:"version_cmd,omitempty"`
	MinVersion    string   `yaml:"min_version,omitempty"`
	Command       []string `yaml:",omitempty"`
	SessionNew    []string `yaml:"session_new,omitempty"`
	SessionResume []string `yaml:"session_resume,omitempty"`
	SessionDir    string   `yaml:"session_dir,omitempty"`
	// SessionFork starts conversation {session} as a copy of conversation {source}, in place of
	// session_new, for munsu fork; nil is a harness that forks none.
	SessionFork []string `yaml:"session_fork,omitempty"`
	// SessionRewind makes conversation {session} a copy of {source} that ends at a chosen turn,
	// for munsu rewind; nil is a harness that rewinds none. With a session_store whose file munsu
	// cuts itself (pi), it is the launch's session args and {source} is the cut file. Otherwise it
	// is one command run before the launch, taking no model turn, with {source} the conversation
	// and {point} the id of the entry to end at; the launch then resumes {session}.
	SessionRewind []string `yaml:"session_rewind,omitempty"`
	// SessionStore names where the harness keeps the conversations a process munsu did not
	// launch runs, so munsu adopt can resume one: claude or pi.
	SessionStore  string   `yaml:"session_store,omitempty"`
	Approval      []string `yaml:",omitempty"`
	DenyTools     []string `yaml:"deny_tools,omitempty"`
	Isolate       Isolate  `yaml:",omitempty"`
	Args          []string `yaml:",omitempty"`
	Model, Effort []string `yaml:",omitempty"`
	// ModelsCmd prints the models the harness offers; Efforts are the effort tokens it takes.
	// Both only feed the suggestions of munsu layout edit and config edit.
	ModelsCmd []string `yaml:"models_cmd,omitempty"`
	Efforts   []string `yaml:",omitempty"`
	// Interrupt is the keys that interrupt a turn in the harness's pane, "" for none known.
	Interrupt    string              `yaml:"interrupt,omitempty"`
	PromptArg    []string            `yaml:"prompt_arg,omitempty"`
	EnvVars      map[string]string   `yaml:"env,omitempty"`
	EnvPass      []string            `yaml:"env_pass,omitempty"`
	ReadyMarkers []string            `yaml:"ready,omitempty"`
	Composer     Composer            `yaml:",omitempty"`
	Markers      map[string][]string `yaml:"attention,omitempty"`
	// QuietIgnore are RE2 patterns for the lines that tick while a turn runs, which the silent
	// hash leaves out.
	QuietIgnore []string `yaml:"quiet_ignore,omitempty"`
	// Headless runs the harness without a pane for a role that sets headless; nil is an
	// adapter that has no such mode.
	Headless *Headless `yaml:",omitempty"`
	// Live holds a chat with the Human's own agent without a pane; nil is an adapter that cannot.
	Live *Live `yaml:",omitempty"`
	// Builtin is an adapter Load read from the built-ins, not the user's harnesses dir.
	Builtin bool `yaml:"-"`

	assets fs.FS
	quiet  []*regexp.Regexp
}

type Isolate struct {
	Argv  []string          `yaml:",omitempty"`
	Plant string            `yaml:",omitempty"`
	Env   map[string]string `yaml:",omitempty"`
}

// Headless is how a harness runs one turn with no pane: Args follow command in place of the
// session flags, and the run prints its answer and token usage on stdout in Format, which
// ParseHeadless reads. A FormatACP run speaks the Agent Client Protocol on stdio instead, with
// munsu its client, and takes no prompt_arg.
type Headless struct {
	Args   []string `yaml:",omitempty"`
	Format string   `yaml:",omitempty"`
}

// Composer is where a harness takes typed text. HerdrEmpty and Busy prove a lead's composer
// empty on herdr (pane's lead.go): HerdrEmpty is its lines when empty as herdr reads them, whole
// lines in order with no border line below them, where an entry equal to Border stands for a
// line drawn only of Border and an entry holding an escape sequence matches the line as read
// with SGR; Busy holds it wherever on the screen one shows.
type Composer struct {
	Border     string   `yaml:",omitempty"`
	HerdrEmpty []string `yaml:"herdr_empty,omitempty"`
	Busy       []string `yaml:",omitempty"`
}

var Adapters = asset.Kind{Builtin: builtin, Dir: "builtin", Ext: ".yaml", Read: os.ReadFile}

func Load(name, userDir string) (*Adapter, error) {
	data, isBuiltin, err := Adapters.Load(userDir, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, &refusal.Refusal{Why: fmt.Sprintf("unknown harness %q", name), Step: "list adapters with munsu harness list", Cause: ErrNoHarness}
	}
	if err != nil {
		return nil, err
	}
	at := filepath.Join(userDir, name+".yaml")
	if isBuiltin {
		at = "built-in harness " + name
	}
	a := &Adapter{Builtin: isBuiltin}
	if err := store.DecodeYAML(data, a); err != nil {
		return nil, fmt.Errorf("%s: %w", at, store.PlaceKeys(err, places))
	}
	if a.Name != name {
		return nil, fmt.Errorf("%s: file names %q", at, a.Name)
	}
	if len(a.Command) == 0 || len(a.VersionCmd) == 0 {
		return nil, fmt.Errorf("%s: command and version_cmd are required", at)
	}
	if a.MinVersion != "" && !dottedRe().MatchString(a.MinVersion) {
		return nil, fmt.Errorf("%s: min_version %q is not a dotted number", at, a.MinVersion)
	}
	for code := range a.Markers {
		if !slices.Contains(Codes, code) {
			return nil, fmt.Errorf("%s: unknown attention code %q", at, code)
		}
	}
	if _, ok := stores[a.SessionStore]; a.SessionStore != "" && !ok {
		return nil, fmt.Errorf("%s: session_store %q is not claude or pi", at, a.SessionStore)
	}
	// A fork is resumed by the id munsu made, and only the session store proves the copy exists.
	if f := a.SessionFork; len(f) > 0 && (a.SessionStore == "" || !a.Resumes() || !holds(f, "{source}") || !holds(f, "{session}")) {
		return nil, fmt.Errorf("%s: session_fork needs {source} and {session}, beside session_resume and session_store", at)
	}
	if f := a.SessionRewind; len(f) > 0 {
		ss, ok := SessionsOf(a)
		if !ok || !a.Resumes() || !holds(f, "{source}") || !holds(f, "{session}") || holds(f, "{point}") == ss.CutsFile {
			return nil, fmt.Errorf("%s: session_rewind needs {source} and {session}, beside session_resume and session_store, and {point} unless session_store is pi", at)
		}
	}
	if a.Headless != nil && !slices.Contains(Formats, a.Headless.Format) {
		return nil, fmt.Errorf("%s: headless format %q is not one of %s", at, a.Headless.Format, strings.Join(Formats, ", "))
	}
	// The conversation is taken back by the id munsu made.
	if a.Live != nil && (!slices.Contains(LiveFormats, a.Live.Format) || !holds(a.Live.Args, "{session}")) {
		return nil, fmt.Errorf("%s: live needs {session} in its args and a format of %s", at, strings.Join(LiveFormats, ", "))
	}
	for _, p := range a.QuietIgnore {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("%s: quiet_ignore %q: %w", at, p, err)
		}
		a.quiet = append(a.quiet, re)
	}
	a.assets, _ = fs.Sub(builtin, "builtin/assets")
	values := func(m map[string]string) (out []string) {
		for _, k := range slices.Sorted(maps.Keys(m)) {
			out = append(out, m[k])
		}
		return out
	}
	for _, k := range []struct {
		key   string
		tmpls []string
	}{{"command", a.Command}, {"session_new", a.SessionNew}, {"session_resume", a.SessionResume}, {"session_fork", a.SessionFork}, {"session_rewind", a.SessionRewind}, {"approval", a.Approval},
		{"args", a.Args}, {"model", a.Model}, {"effort", a.Effort}, {"deny_tools", a.DenyTools}, {"isolate.argv", a.Isolate.Argv},
		{"prompt_arg", a.PromptArg}, {"env", values(a.EnvVars)}, {"isolate.env", values(a.Isolate.Env)},
		{"session_dir", []string{a.SessionDir}}, {"isolate.plant", []string{a.Isolate.Plant}}, {"headless.args", a.headlessArgs()}, {"live.args", a.liveArgs()}} {
		x := &expander{a: a, s: everyValue, key: k.key}
		if x.all(k.tmpls); x.err != nil {
			return nil, fmt.Errorf("%s: %w", at, x.err)
		}
	}
	return a, nil
}

// everyValue gives every placeholder a value, so expanding a template under it fails only
// on a placeholder outside that set or an asset the adapter lacks.
var everyValue = Spawn{Source: "s", Point: "s", Session: "s", Cwd: "c", Prompt: "p", CfgDir: "c", Model: "m", Effort: "e"}

var ErrNoHarness = errors.New("no such harness")

// Spawn is one run of a seat. A Headless run takes the adapter's headless args in place of its
// session flags: it is one turn, never resumed.
type Spawn struct {
	Session, Cwd, Prompt, CfgDir string
	// Source is the conversation Session starts as a copy of, or "" for no copy.
	Source string
	// Point is the entry a rewind's cut command ends the copy at. Rewind is a launch that
	// starts Session from Source, a cut session file.
	Point                     string
	Rewind                    bool
	Model, Effort             string
	Resume, Isolate, Headless bool
	RoleArgs                  []string
}

func (a *Adapter) headlessArgs() []string {
	if a.Headless == nil {
		return nil
	}
	return a.Headless.Args
}

var placeholder = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\{([a-z]+)(:[^{}]*)?\}`) })

type expander struct {
	a *Adapter
	s Spawn

	key    string
	assets []string
	err    error
}

// Values are never re-scanned.
func (x *expander) expand(tmpl string) string {
	re := placeholder()
	return re.ReplaceAllStringFunc(tmpl, func(m string) string {
		sub := re.FindStringSubmatch(m)
		v, err := x.value(sub[1], sub[2] != "", strings.TrimPrefix(sub[2], ":"))
		if err != nil && x.err == nil {
			x.err = fmt.Errorf("harness %s: %s: %w", x.a.Name, m, err)
		}
		return v
	})
}

func (x *expander) value(kind string, hasArg bool, arg string) (string, error) {
	plain := map[string]string{"source": x.s.Source, "point": x.s.Point, "session": x.s.Session, "cwd": x.s.Cwd, "prompt": x.s.Prompt, "model": x.s.Model, "effort": x.s.Effort}
	if v, ok := plain[kind]; ok && !hasArg {
		if (kind == "model" || kind == "effort") && x.key != "" && x.key != kind {
			return "", fmt.Errorf("only the %s key takes it, not %s", kind, x.key)
		}
		if kind == "source" && x.key != "" && x.key != "session_fork" && x.key != "session_rewind" {
			return "", fmt.Errorf("only the session_fork key and the session_rewind key take it, not %s", x.key)
		}
		if kind == "point" && x.key != "" && x.key != "session_rewind" {
			return "", fmt.Errorf("only the session_rewind key takes it, not %s", x.key)
		}
		if v == "" {
			return "", errors.New("no value")
		}
		return v, nil
	}
	if x.s.CfgDir == "" && (kind == "cfg" || kind == "asset") {
		return "", errors.New("no cfg dir")
	}
	switch {
	case kind == "cfg" && !hasArg:
		return x.s.CfgDir, nil
	case kind == "asset" && hasArg:
		name := strings.TrimSuffix(arg, "/")
		if _, err := fs.Stat(x.a.assets, name); err != nil {
			return "", errors.New("no such asset")
		}
		x.assets = append(x.assets, name)
		return filepath.Join(x.s.CfgDir, name), nil
	}
	return "", errors.New("unknown placeholder")
}

func (x *expander) all(tmpls []string) []string {
	out := make([]string, len(tmpls))
	for i, t := range tmpls {
		out[i] = x.expand(t)
	}
	return out
}

// Role args are taken literally, and deny_tools and isolate.argv come after them, so no role
// flag overrides theirs.
func (a *Adapter) Argv(s Spawn) ([]string, error) {
	if s.Headless && a.Headless == nil {
		return nil, fmt.Errorf("harness %s has no headless block, which a headless role needs; pick a harness that has one, or drop headless from the role", a.Name)
	}
	switch {
	case s.Rewind && !a.Rewinds():
		return nil, fmt.Errorf("harness %s has no session_rewind, which a rewind needs", a.Name)
	case !s.Rewind && s.Source != "" && !a.Forks():
		return nil, fmt.Errorf("harness %s has no session_fork, which a fork needs", a.Name)
	}
	x := &expander{a: a, s: s}
	return x.argv(), x.err
}

func (x *expander) argv() []string {
	a := x.a
	session := a.SessionNew
	switch {
	case x.s.Headless:
		session = a.Headless.Args
	case x.s.Resume:
		session = a.SessionResume
	case x.s.Rewind:
		session = a.SessionRewind
	case x.s.Source != "":
		session = a.SessionFork
	}
	var iso []string
	if x.s.Isolate {
		iso = a.Isolate.Argv
	}
	out := x.all(slices.Concat(a.Command, session, a.Approval, a.Args,
		x.role("model", x.s.Model, a.Model), x.role("effort", x.s.Effort, a.Effort)))
	out = append(out, x.s.RoleArgs...)
	prompt := a.PromptArg
	if x.s.Headless && a.Headless.Format == FormatACP {
		// An ACP run takes its prompt through the protocol.
		prompt = nil
	}
	return append(out, x.all(slices.Concat(a.DenyTools, iso, prompt))...)
}

func (x *expander) role(key, val string, tmpl []string) []string {
	if val == "" {
		return nil
	}
	if len(tmpl) == 0 && x.err == nil {
		x.err = fmt.Errorf("role sets %s, which harness %s has no key for", key, x.a.Name)
	}
	return tmpl
}

func (a *Adapter) Takes(key string) bool {
	return key == "model" && len(a.Model) > 0 || key == "effort" && len(a.Effort) > 0
}

// Isolates reports whether the adapter can run a seat without the project's own agent config.
func (a *Adapter) Isolates() bool { return len(a.Isolate.Argv) > 0 }

// SupportsHeadless reports whether the adapter defines a headless mode.
func (a *Adapter) SupportsHeadless() bool { return a.Headless != nil }

// HeadlessFormat is the adapter's headless output format, or "" when it has no headless mode.
func (a *Adapter) HeadlessFormat() string {
	if a.Headless == nil {
		return ""
	}
	return a.Headless.Format
}

// NeedsBusyHook reports whether the adapter has needs_input markers that benefit from a busy hook.
func (a *Adapter) NeedsBusyHook() bool { return len(a.Markers[NeedsInput]) > 0 }

func (a *Adapter) Env(s Spawn, environ []string) (map[string]string, error) {
	x := &expander{a: a, s: s}
	return x.env(environ), x.err
}

func (x *expander) env(environ []string) map[string]string {
	env := map[string]string{}
	for k, v := range x.a.EnvVars {
		env[k] = x.expand(v)
	}
	for _, k := range x.a.EnvPass {
		if v, ok := store.LookupEnv(environ, k); ok {
			env[k] = v
		}
	}
	if x.s.Isolate {
		for k, v := range x.a.Isolate.Env {
			env[k] = x.expand(v)
		}
	}
	return env
}

const BottomLines = 12

func bottom(lines []string) []string {
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	return lines[max(0, len(lines)-BottomLines):]
}

// quotes folds typographic apostrophes to ASCII: codex prints its usage banner with U+2019.
var quotes = strings.NewReplacer("‘", "'", "’", "'")

func ShowsAny(lines, markers []string) bool {
	folded := make([]string, len(lines))
	for i, l := range lines {
		folded[i] = quotes.Replace(l)
	}
	for _, m := range markers {
		parts := strings.Split(quotes.Replace(m), "\n")
		for _, l := range folded {
			if parts[0] != "" && strings.Contains(l, parts[0]) {
				if parts = parts[1:]; len(parts) == 0 {
					return true
				}
			}
		}
	}
	return false
}

// Window is open through the first poll that sees a hook state, ready match or ack, and at exit.
// Ended is a turn's end as the seat's latest hook state; usage_limit matches only then, in or
// past the window, so a resumed seat's redrawn history never matches before its first turn ends.
// needs_input markers match in or past the window, never at exit.
type Window struct{ Hooked, Ready, Acked, Exited, Ended bool }

func (w Window) open() bool { return w.Exited || !(w.Hooked || w.Ready || w.Acked) }

// ScreenClear is how long a needs_input dialog stays off the screen, read at both ends, before
// the watcher clears its flag with no hook state or ack.
const ScreenClear = 10 * time.Second

func (a *Adapter) Attention(screen []string, w Window) (code string, ok bool) {
	b := bottom(screen)
	for _, code := range Codes {
		match := w.open()
		switch code {
		case UsageLimit:
			match = w.Ended
		case NeedsInput:
			match = !w.Exited
		}
		if match && ShowsAny(b, a.Markers[code]) {
			return code, true
		}
	}
	return "", false
}

func (a *Adapter) Ready(screen []string) bool { return ShowsAny(bottom(screen), a.ReadyMarkers) }

// Loud is lines without those a quiet_ignore pattern matches, each tried with its trailing spaces
// trimmed (herdr keeps them): what the silent hash reads.
func (a *Adapter) Loud(lines []string) []string {
	return slices.DeleteFunc(slices.Clone(lines), func(l string) bool {
		return slices.ContainsFunc(a.quiet, func(re *regexp.Regexp) bool { return re.MatchString(strings.TrimRight(l, " ")) })
	})
}

type Busy int

const (
	Unknown Busy = iota
	Working
	Idle
)

// A seat reports its hook state as one line, HookLine, written to the file $BusyEnv names, with
// its generation in $GenEnv. Each built-in adapter writes it, and ParseBusy reads it.
const (
	BusyEnv = "MUNSU_BUSY"
	GenEnv  = "MUNSU_GEN"
)

// HookLine is the hook-state line for state s as a shell writes it.
func HookLine(s string) string { return "gen=$" + GenEnv + " state=" + s }

// HookState is one parsed snapshot of rw/busy for a single generation.
type HookState struct {
	Busy   Busy
	Ended  bool
	Failed bool
	// Input is a turn that waits on a person: a dialog the harness reported itself.
	Input bool
}

// ParseHookState reads rw/busy once for gen: "gen=<n> state=busy|input|idle|done|failed". done
// is idle after a turn; input is a turn waiting on a person's answer, Working, so every ring and
// idle wait holds as for busy; failed, a turn an API error ended, leaves Busy Unknown. A foreign
// gen or bad data returns the zero HookState.
func ParseHookState(data []byte, gen int) HookState {
	switch state(data, gen) {
	case "busy":
		return HookState{Busy: Working}
	case "input":
		return HookState{Busy: Working, Input: true}
	case "idle":
		return HookState{Busy: Idle}
	case "done":
		return HookState{Busy: Idle, Ended: true}
	case "failed":
		return HookState{Busy: Unknown, Ended: true, Failed: true}
	}
	return HookState{}
}

// ParseBusy reads rw/busy as ParseHookState does: input is Working, done Idle, failed Unknown.
func ParseBusy(data []byte, gen int) Busy { return ParseHookState(data, gen).Busy }

func Ended(data []byte, gen int) bool { return ParseHookState(data, gen).Ended }

func Failed(data []byte, gen int) bool { return ParseHookState(data, gen).Failed }

func state(data []byte, gen int) string {
	f := strings.Fields(string(data))
	if len(f) == 2 && f[0] == "gen="+strconv.Itoa(gen) {
		if s, ok := strings.CutPrefix(f[1], "state="); ok {
			return s
		}
	}
	return ""
}

var versionRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\d+(\.\d+)+`) })

// dottedRe is a min_version older can compare.
var dottedRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^\d+(\.\d+)*$`) })

// Installed is whether version_cmd's program is on PATH, or why not.
func (a *Adapter) Installed() error {
	_, err := exec.LookPath(a.VersionCmd[0])
	return err
}

// What version_cmd printed by a second after a successful exit counts, though a child of it
// still holds stdout.
func (a *Adapter) Version() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, a.VersionCmd[0], a.VersionCmd[1:]...)
	out, err := proc.Output(c, time.Second)
	if err != nil {
		return "", fmt.Errorf("%s: %w", strings.Join(a.VersionCmd, " "), err)
	}
	v := versionRe().FindString(string(out))
	if v == "" {
		return "", fmt.Errorf("%s printed no version", strings.Join(a.VersionCmd, " "))
	}
	return v, nil
}

type Problem struct {
	Note, Step string
	Run        bool
}

func (p *Problem) Next() string {
	if p.Run {
		return "run " + p.Step
	}
	return p.Step
}

func (p *Problem) Error() string { return p.Note + "; " + p.Next() }

// TooOld is why a at version runs nothing, nil when version is a's min_version or later.
func (a *Adapter) TooOld(version string) *Problem {
	if a.MinVersion == "" || !older(version, a.MinVersion) {
		return nil
	}
	return &Problem{Note: fmt.Sprintf("%s %s is below min_version %s", a.Name, version, a.MinVersion), Step: "upgrade " + a.Name}
}

func (a *Adapter) Check(v *Verified, version string, k Key, verify string) (warn, err *Problem) {
	if p := a.TooOld(version); p != nil {
		return nil, p
	}
	ok, other := v.Pass(a.Name, version, k)
	if ok {
		return nil, nil
	}
	last := ""
	if f, failed := v.Failure(a.Name, version, k); failed {
		last = "; " + f.Line()
	}
	if other {
		return &Problem{Note: fmt.Sprintf("%s %s has no live pass; it passed at another version%s", a.Name, version, last), Step: verify, Run: true}, nil
	}
	return nil, &Problem{Note: fmt.Sprintf("%s has no live pass for %s%s", a.Name, k.Describe(), last), Step: verify, Run: true}
}

// Models runs models_cmd, bounded at 5s, and returns the models it lists: the selectors of a
// JSON {"models": [...]} object, or provider/model from the first two columns of a table
// under a header line. A failure lists none.
func (a *Adapter) Models() []string {
	if len(a.ModelsCmd) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, a.ModelsCmd[0], a.ModelsCmd[1:]...)
	out, err := proc.Output(c, time.Second)
	if err != nil {
		return nil
	}
	var j struct{ Models []struct{ Selector string } }
	var ms []string
	if json.Unmarshal(out, &j) == nil {
		for _, m := range j.Models {
			ms = append(ms, m.Selector)
		}
	} else if _, rows, ok := strings.Cut(string(out), "\n"); ok {
		for l := range strings.Lines(rows) {
			if f := strings.Fields(l); len(f) >= 2 {
				ms = append(ms, f[0]+"/"+f[1])
			}
		}
	}
	return slices.DeleteFunc(ms, func(m string) bool { return m == "" || m == "/" })
}

func older(v, min string) bool {
	a, b := strings.Split(v, "."), strings.Split(min, ".")
	for i := range max(len(a), len(b)) {
		x, y := 0, 0
		if i < len(a) {
			x, _ = strconv.Atoi(a[i])
		}
		if i < len(b) {
			y, _ = strconv.Atoi(b[i])
		}
		if x != y {
			return x < y
		}
	}
	return false
}
