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
	"time"
	"unicode"

	"github.com/minhtri2710/munsu/internal/asset"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/store"
)

//go:embed builtin
var builtin embed.FS

// Codes is the closed set of attention codes.
var Codes = []string{"trust_gate", "hook_trust_gate", "update_gate", "login_required", "mcp_gate",
	"bypass_consent_gate", "resume_menu", "session_not_found", "model_unavailable", "usage_limit", "needs_input"}

// places are where the types an adapter file decodes into sit in it.
var places = []store.Place{{T: reflect.TypeFor[Adapter](), Where: "at the top level"},
	{T: reflect.TypeFor[Isolate](), Where: "under isolate"}, {T: reflect.TypeFor[Composer](), Where: "under composer"}}

type Adapter struct {
	Name          string   `yaml:",omitempty"`
	VersionCmd    []string `yaml:"version_cmd,omitempty"`
	MinVersion    string   `yaml:"min_version,omitempty"`
	Command       []string `yaml:",omitempty"`
	SessionNew    []string `yaml:"session_new,omitempty"`
	SessionResume []string `yaml:"session_resume,omitempty"`
	SessionDir    string   `yaml:"session_dir,omitempty"`
	Approval      []string `yaml:",omitempty"`
	DenyTools     []string `yaml:"deny_tools,omitempty"`
	Isolate       Isolate  `yaml:",omitempty"`
	Args          []string `yaml:",omitempty"`
	Model, Effort []string `yaml:",omitempty"`
	// ModelsCmd prints the models the harness offers; Efforts are the effort tokens it takes.
	// Both only feed the suggestions of munsu layout edit and config edit.
	ModelsCmd    []string            `yaml:"models_cmd,omitempty"`
	Efforts      []string            `yaml:",omitempty"`
	PromptArg    []string            `yaml:"prompt_arg,omitempty"`
	EnvVars      map[string]string   `yaml:"env,omitempty"`
	EnvPass      []string            `yaml:"env_pass,omitempty"`
	ReadyMarkers []string            `yaml:"ready,omitempty"`
	Composer     Composer            `yaml:",omitempty"`
	Markers      map[string][]string `yaml:"attention,omitempty"`
	// QuietIgnore are RE2 patterns for the lines that tick while a turn runs, which the silent
	// hash leaves out.
	QuietIgnore []string `yaml:"quiet_ignore,omitempty"`

	assets fs.FS
	quiet  []*regexp.Regexp
}

type Isolate struct {
	Argv  []string          `yaml:",omitempty"`
	Plant string            `yaml:",omitempty"`
	Env   map[string]string `yaml:",omitempty"`
}

// Composer is where a harness takes typed text. HerdrEmpty and Busy prove a lead's composer
// empty on herdr: HerdrEmpty is its lines when empty as herdr reads them, whole
// lines in order with no border line below them, where an entry equal to Border stands for a
// line drawn only of Border and an entry holding an escape sequence matches the line as read
// with SGR; Busy holds it wherever on the screen one shows.
type Composer struct {
	Border     string   `yaml:",omitempty"`
	HerdrEmpty []string `yaml:"herdr_empty,omitempty"`
	Busy       []string `yaml:",omitempty"`
}

// Adapters are the adapter files: <name>.yaml in the user dir, else built in.
var Adapters = asset.Kind{Builtin: builtin, Dir: "builtin", Ext: ".yaml", Read: os.ReadFile}

// Load reads <userDir>/<name>.yaml, or the built-in file of that name when there is none.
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
	a := &Adapter{}
	if err := store.DecodeYAML(data, a); err != nil {
		return nil, fmt.Errorf("%s: %w", at, store.PlaceKeys(err, places))
	}
	if a.Name != name {
		return nil, fmt.Errorf("%s: file names %q", at, a.Name)
	}
	if len(a.Command) == 0 || len(a.VersionCmd) == 0 {
		return nil, fmt.Errorf("%s: command and version_cmd are required", at)
	}
	for code := range a.Markers {
		if !slices.Contains(Codes, code) {
			return nil, fmt.Errorf("%s: unknown attention code %q", at, code)
		}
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
	}{{"command", a.Command}, {"session_new", a.SessionNew}, {"session_resume", a.SessionResume}, {"approval", a.Approval},
		{"args", a.Args}, {"model", a.Model}, {"effort", a.Effort}, {"deny_tools", a.DenyTools}, {"isolate.argv", a.Isolate.Argv},
		{"prompt_arg", a.PromptArg}, {"env", values(a.EnvVars)}, {"isolate.env", values(a.Isolate.Env)},
		{"session_dir", []string{a.SessionDir}}, {"isolate.plant", []string{a.Isolate.Plant}}} {
		x := &expander{a: a, s: everyValue, key: k.key}
		if x.all(k.tmpls); x.err != nil {
			return nil, fmt.Errorf("%s: %w", at, x.err)
		}
	}
	return a, nil
}

// everyValue gives every placeholder a value, so expanding a template under it fails only
// on a placeholder outside that set or an asset the adapter lacks.
var everyValue = Spawn{Session: "s", Cwd: "c", Prompt: "p", CfgDir: "c", Model: "m", Effort: "e"}

// ErrNoHarness matches the error for a harness in neither the user dir nor the built-ins.
var ErrNoHarness = errors.New("no such harness")

// Spawn is one seat launch. CfgDir is the seat's cfg/ dir, where assets go.
type Spawn struct {
	Session, Cwd, Prompt, CfgDir string
	Model, Effort                string
	Resume, Isolate              bool
	RoleArgs                     []string
}

var placeholder = regexp.MustCompile(`\{([a-z]+)(:[^{}]*)?\}`)

type expander struct {
	a *Adapter
	s Spawn
	// key is the adapter key Load expands; a spawn leaves it empty.
	key    string
	assets []string
	err    error
}

// expand substitutes placeholders in one template token. Values are never re-scanned.
func (x *expander) expand(tmpl string) string {
	return placeholder.ReplaceAllStringFunc(tmpl, func(m string) string {
		sub := placeholder.FindStringSubmatch(m)
		v, err := x.value(sub[1], sub[2] != "", strings.TrimPrefix(sub[2], ":"))
		if err != nil && x.err == nil {
			x.err = fmt.Errorf("harness %s: %s: %w", x.a.Name, m, err)
		}
		return v
	})
}

func (x *expander) value(kind string, hasArg bool, arg string) (string, error) {
	plain := map[string]string{"session": x.s.Session, "cwd": x.s.Cwd, "prompt": x.s.Prompt, "model": x.s.Model, "effort": x.s.Effort}
	if v, ok := plain[kind]; ok && !hasArg {
		if (kind == "model" || kind == "effort") && x.key != "" && x.key != kind {
			return "", fmt.Errorf("only the %s key takes it, not %s", kind, x.key)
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

// Argv builds the argument order: command, session flags, approval, args, the role's model and
// effort, the role's args, deny_tools, isolate.argv, prompt_arg. Role args are taken literally,
// and deny_tools and isolate.argv come after them, so no role flag overrides theirs.
func (a *Adapter) Argv(s Spawn) ([]string, error) {
	x := &expander{a: a, s: s}
	return x.argv(), x.err
}

func (x *expander) argv() []string {
	a := x.a
	session := a.SessionNew
	if x.s.Resume {
		session = a.SessionResume
	}
	var iso []string
	if x.s.Isolate {
		iso = a.Isolate.Argv
	}
	out := x.all(slices.Concat(a.Command, session, a.Approval, a.Args,
		x.role("model", x.s.Model, a.Model), x.role("effort", x.s.Effort, a.Effort)))
	out = append(out, x.s.RoleArgs...)
	return append(out, x.all(slices.Concat(a.DenyTools, iso, a.PromptArg))...)
}

// role is the adapter key a role's model or effort fills, and refuses one the adapter lacks.
func (x *expander) role(key, val string, tmpl []string) []string {
	if val == "" {
		return nil
	}
	if len(tmpl) == 0 && x.err == nil {
		x.err = fmt.Errorf("role sets %s, which harness %s has no key for", key, x.a.Name)
	}
	return tmpl
}

// Takes reports whether the adapter has a key for the role key model or effort.
func (a *Adapter) Takes(key string) bool {
	return key == "model" && len(a.Model) > 0 || key == "effort" && len(a.Effort) > 0
}

// Env returns the adapter's env, env_pass from environ, and isolate env.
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

const bottomLines = 12

// bottom returns the last 12 lines after trailing blank lines.
func bottom(lines []string) []string {
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	return lines[max(0, len(lines)-bottomLines):]
}

// anyMarker: a marker of several lines shows when its lines show in order.
func anyMarker(lines, markers []string) bool {
	for _, m := range markers {
		parts := strings.Split(m, "\n")
		for _, l := range lines {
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
		case "usage_limit":
			match = w.Ended
		case "needs_input":
			match = !w.Exited
		}
		if match && anyMarker(b, a.Markers[code]) {
			return code, true
		}
	}
	return "", false
}

func (a *Adapter) Ready(screen []string) bool { return anyMarker(bottom(screen), a.ReadyMarkers) }

// Loud is lines without those a quiet_ignore pattern matches, each tried with its trailing spaces
// trimmed (herdr keeps them): what the silent hash reads.
func (a *Adapter) Loud(lines []string) []string {
	return slices.DeleteFunc(slices.Clone(lines), func(l string) bool {
		return slices.ContainsFunc(a.quiet, func(re *regexp.Regexp) bool { return re.MatchString(strings.TrimRight(l, " ")) })
	})
}

// Empty proves the composer empty on a lead's screen as herdr's visible read gives it with SGR:
// HerdrEmpty shows in order as the last composer in the bottom 12, and no Busy or attention
// marker shows anywhere on the screen. Lines that end in a border line may have lines below them
// but no other border line; any others must end the screen. herdr writes each styled run with
// its whole style after \e[0m and a run in the default style with none, so each of its lines
// reads as opening with \e[0m. Anything else, a draft, a suggestion, a dialog or a turn running,
// is not proof.
func (a *Adapter) Empty(screen []string) bool {
	want := a.Composer.HerdrEmpty
	if len(want) == 0 {
		return false
	}
	holds := slices.Clone(a.Composer.Busy)
	for _, ms := range a.Markers {
		holds = append(holds, ms...)
	}
	plain, raw, last := make([]string, len(screen)), make([]string, len(screen)), -1
	for i, l := range screen {
		plain[i], raw[i] = strings.TrimRightFunc(sgr.ReplaceAllString(l, ""), unicode.IsSpace), "\x1b[0m"+trimRaw(l)
		if plain[i] != "" {
			last = i
		}
	}
	if anyMarker(plain, holds) {
		return false
	}
	n := len(want)
	closed := a.Composer.Border != "" && want[n-1] == a.Composer.Border
	for i := last + 1 - n; i >= 0 && i > last-bottomLines; i-- {
		if a.matches(want, plain[i:i+n], raw[i:i+n]) {
			below := plain[i+n : last+1]
			return len(below) == 0 || closed && !slices.ContainsFunc(below, a.border)
		}
	}
	return false
}

func (a *Adapter) matches(want, plain, raw []string) bool {
	for j, w := range want {
		switch {
		case a.Composer.Border != "" && w == a.Composer.Border:
			if !a.border(plain[j]) {
				return false
			}
		case strings.Contains(w, "\x1b"):
			if raw[j] != w {
				return false
			}
		case plain[j] != w:
			return false
		}
	}
	return true
}

// border reports a line drawn only of Border.
func (a *Adapter) border(l string) bool {
	b := a.Composer.Border
	return b != "" && l != "" && strings.ReplaceAll(l, b, "") == ""
}

// trimRaw trims a line read with SGR of trailing space and the escape sequences around it.
func trimRaw(l string) string {
	for {
		t := strings.TrimRightFunc(l, unicode.IsSpace)
		if loc := sgrEnd.FindStringIndex(t); loc != nil {
			t = t[:loc[0]]
		}
		if t == l {
			return l
		}
		l = t
	}
}

var sgrEnd = regexp.MustCompile("\x1b\\[[0-?]*[ -/]*[@-~]$")

// sgr is an escape sequence a screen read with SGR keeps: CSI, OSC, or a lone two-byte one.
var sgr = regexp.MustCompile(`\x1b(\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-_])`)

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

// ParseBusy reads rw/busy, "gen=<n> state=busy|idle|done|failed". done is idle after a turn;
// failed, a turn an API error ended, is Unknown. A foreign gen or bad data is Unknown.
func ParseBusy(data []byte, gen int) Busy {
	switch state(data, gen) {
	case "busy":
		return Working
	case "idle", "done":
		return Idle
	}
	return Unknown
}

// Ended reports a turn's end, done or failed, as generation gen's latest hook state.
func Ended(data []byte, gen int) bool {
	s := state(data, gen)
	return s == "done" || s == "failed"
}

// Failed reports an API error ending a turn as generation gen's latest hook state.
func Failed(data []byte, gen int) bool { return state(data, gen) == "failed" }

func state(data []byte, gen int) string {
	f := strings.Fields(string(data))
	if len(f) == 2 && f[0] == "gen="+strconv.Itoa(gen) {
		if s, ok := strings.CutPrefix(f[1], "state="); ok {
			return s
		}
	}
	return ""
}

var versionRe = regexp.MustCompile(`\d+(\.\d+)+`)

// Version runs version_cmd and returns the first dotted number it prints. What it printed by
// a second after a successful exit counts, though a child of it still holds stdout.
func (a *Adapter) Version() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, a.VersionCmd[0], a.VersionCmd[1:]...)
	c.WaitDelay = time.Second
	out, err := c.Output()
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		return "", fmt.Errorf("%s: %w", strings.Join(a.VersionCmd, " "), err)
	}
	v := versionRe.FindString(string(out))
	if v == "" {
		return "", fmt.Errorf("%s printed no version", strings.Join(a.VersionCmd, " "))
	}
	return v, nil
}

// Problem is what Check finds: a note, and the step that clears it, a command to run when Run
// is set.
type Problem struct {
	Note, Step string
	Run        bool
}

// Next is the step as a clause.
func (p *Problem) Next() string {
	if p.Run {
		return "run " + p.Step
	}
	return p.Step
}

func (p *Problem) Error() string { return p.Note + "; " + p.Next() }

// Check is the start gate: it refuses a version below min_version or a harness with
// no live pass for k, and warns when the only pass is at another version. verify is the
// command that takes the pass.
func (a *Adapter) Check(v *Verified, version string, k Key, verify string) (warn, err *Problem) {
	if a.MinVersion != "" && older(version, a.MinVersion) {
		return nil, &Problem{Note: fmt.Sprintf("%s %s is below min_version %s", a.Name, version, a.MinVersion), Step: "upgrade " + a.Name}
	}
	ok, other := v.Pass(a.Name, version, k)
	switch {
	case ok:
		return nil, nil
	case other:
		return &Problem{Note: fmt.Sprintf("%s %s has no live pass; it passed at another version", a.Name, version), Step: verify, Run: true}, nil
	}
	return nil, &Problem{Note: fmt.Sprintf("%s has no live pass for %s", a.Name, k.Describe()), Step: verify, Run: true}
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
	c.WaitDelay = time.Second
	out, err := c.Output()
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
