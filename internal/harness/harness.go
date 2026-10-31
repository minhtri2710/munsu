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

	"github.com/minhtri2710/munsu/internal/store"
)

//go:embed builtin
var builtin embed.FS

// Codes is the closed set of attention codes (§7).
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
	// LeadArgs follow command when munsu lead runs the harness as the lead; they take only
	// {cfg} and {asset:f}. LeadMinVersion is the lowest version munsu lead runs, besides
	// min_version: the lowest with the hook API the lead asset uses.
	LeadArgs       []string `yaml:"lead_args,omitempty"`
	LeadMinVersion string   `yaml:"lead_min_version,omitempty"`
	Model, Effort  []string `yaml:",omitempty"`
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

	assets fs.FS
}

type Isolate struct {
	Argv  []string          `yaml:",omitempty"`
	Plant string            `yaml:",omitempty"`
	Env   map[string]string `yaml:",omitempty"`
}

// Composer is where a harness takes typed text. Pending marks a seat's draft. Empty, HerdrEmpty
// and Busy prove a lead's composer empty (§6 Ring guards): Empty is its lines when empty as tmux
// reads them and HerdrEmpty as herdr does, whole lines in order with no border line below them,
// where an entry equal to Border stands for a line drawn only of Border and an entry holding an
// escape sequence matches the line as read with SGR; Busy holds it wherever on the screen one
// shows.
type Composer struct {
	Border     string   `yaml:",omitempty"`
	Pending    []string `yaml:",omitempty"`
	Empty      []string `yaml:",omitempty"`
	HerdrEmpty []string `yaml:"herdr_empty,omitempty"`
	Busy       []string `yaml:",omitempty"`
}

// Load reads <userDir>/<name>.yaml, or the built-in file of that name when there is none.
func Load(name, userDir string) (*Adapter, error) {
	if name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		return nil, unknown(name)
	}
	at := filepath.Join(userDir, name+".yaml")
	data, err := os.ReadFile(at)
	if errors.Is(err, fs.ErrNotExist) {
		at = "built-in harness " + name
		data, err = builtin.ReadFile("builtin/" + name + ".yaml")
		if errors.Is(err, fs.ErrNotExist) {
			return nil, unknown(name)
		}
	}
	if err != nil {
		return nil, err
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
	a.assets, _ = fs.Sub(builtin, "builtin/assets")
	var env []string
	for _, m := range []map[string]string{a.EnvVars, a.Isolate.Env} {
		for _, k := range slices.Sorted(maps.Keys(m)) {
			env = append(env, m[k])
		}
	}
	if err := a.templates(everyValue, slices.Concat(a.Command, a.SessionNew, a.SessionResume, a.Approval, a.Args, a.Model,
		a.Effort, a.DenyTools, a.Isolate.Argv, a.PromptArg, env, []string{a.SessionDir, a.Isolate.Plant})); err != nil {
		return nil, fmt.Errorf("%s: %w", at, err)
	}
	// A lead has a cfg dir but no session, cwd, prompt, model or effort.
	if err := a.templates(Spawn{CfgDir: "c"}, a.LeadArgs); err != nil {
		return nil, fmt.Errorf("%s: %w", at, err)
	}
	return a, nil
}

// everyValue gives every §7 placeholder a value, so expanding a template under it fails only
// on a placeholder outside that set or an asset the adapter lacks.
var everyValue = Spawn{Session: "s", Cwd: "c", Prompt: "p", CfgDir: "c", Model: "m", Effort: "e"}

// templates expands tmpls under s and returns the first placeholder error.
func (a *Adapter) templates(s Spawn, tmpls []string) error {
	x := &expander{a: a, s: s}
	x.all(tmpls)
	return x.err
}

// ErrNoHarness matches the error for a harness in neither the user dir nor the built-ins.
var ErrNoHarness = errors.New("no such harness")

type unknown string

func (u unknown) Error() string {
	return fmt.Sprintf("unknown harness %q; list adapters with munsu harness list", string(u))
}

func (unknown) Is(target error) bool { return target == ErrNoHarness }

// Spawn is one seat launch. CfgDir is the seat's cfg/ dir, where assets go.
type Spawn struct {
	Session, Cwd, Prompt, CfgDir string
	Model, Effort                string
	Resume, Isolate              bool
	RoleArgs                     []string
}

var placeholder = regexp.MustCompile(`\{([a-z]+)(:[^{}]*)?\}`)

type expander struct {
	a      *Adapter
	s      Spawn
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

// Argv builds the §7 order: command, session flags, approval, args, the role's model and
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

func anyMarker(lines, markers []string) bool {
	for _, l := range bottom(lines) {
		for _, m := range markers {
			if m != "" && strings.Contains(l, m) {
				return true
			}
		}
	}
	return false
}

// Window is open through the first poll that sees a hook state, ready match or ack, and at exit (§7).
// Ended is a turn's end as the seat's latest hook state; usage_limit matches only then, in or
// past the window, so a resumed seat's redrawn history never matches before its first turn ends.
// Waiting is waiting as that state: needs_input shows then, in or past the window, when no
// marker does.
type Window struct{ Hooked, Ready, Acked, Exited, Ended, Waiting bool }

func (w Window) open() bool { return w.Exited || !(w.Hooked || w.Ready || w.Acked) }

func (a *Adapter) Attention(screen []string, w Window) (code string, ok bool) {
	for _, code := range Codes {
		if (code == "usage_limit" && w.Ended || code != "usage_limit" && w.open()) && anyMarker(screen, a.Markers[code]) {
			return code, true
		}
	}
	if w.Waiting {
		return "needs_input", true
	}
	return "", false
}

func (a *Adapter) Ready(screen []string) bool { return anyMarker(screen, a.ReadyMarkers) }

// Pending reads the composer region, the bottom 12 lines below the last border line, for the
// adapter's pending markers.
func (a *Adapter) Pending(screen []string) bool {
	region := bottom(screen)
	for i := len(region) - 1; i >= 0 && a.Composer.Border != ""; i-- {
		if strings.Contains(region[i], a.Composer.Border) {
			region = region[i+1:]
			break
		}
	}
	return anyMarker(region, a.Composer.Pending)
}

// Empty proves the composer empty on a lead's screen as host reads it with SGR: the host's empty
// lines show in order as the last composer in the bottom 12, holding the cursor's row unless the
// read has none (cursor < 0), and no Busy or attention marker shows anywhere on the screen. Lines
// that end in a border line may have lines below them but no other border line; any others must
// end the screen. herdr writes each styled run with its whole style after \e[0m and a run in the
// default style with none, so each of its lines reads as opening with \e[0m. Anything else, a
// draft, a suggestion, a dialog or a turn running, is not proof.
func (a *Adapter) Empty(host string, screen []string, cursor int) bool {
	want, open := a.Composer.Empty, ""
	if host == "herdr" {
		want, open = a.Composer.HerdrEmpty, "\x1b[0m"
	}
	if len(want) == 0 {
		return false
	}
	holds := slices.Clone(a.Composer.Busy)
	for _, ms := range a.Markers {
		holds = append(holds, ms...)
	}
	plain, raw, last := make([]string, len(screen)), make([]string, len(screen)), -1
	for i, l := range screen {
		plain[i], raw[i] = strings.TrimRightFunc(sgr.ReplaceAllString(l, ""), unicode.IsSpace), open+trimRaw(l)
		for _, m := range holds {
			if m != "" && strings.Contains(plain[i], m) {
				return false
			}
		}
		if plain[i] != "" {
			last = i
		}
	}
	n := len(want)
	closed := a.Composer.Border != "" && want[n-1] == a.Composer.Border
	for i := last + 1 - n; i >= 0 && i > last-bottomLines; i-- {
		if a.matches(want, plain[i:i+n], raw[i:i+n]) {
			below := plain[i+n : last+1]
			return (cursor < 0 || cursor >= i && cursor < i+n) && (len(below) == 0 || closed && !slices.ContainsFunc(below, a.border))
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

// ParseBusy reads rw/busy, "gen=<n> state=busy|idle|done|failed|waiting". done is idle after a
// turn; failed, a turn an API error ended, and waiting, a dialog that a person must answer,
// are Unknown. A foreign gen or bad data is Unknown.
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

// Waiting reports waiting as generation gen's latest hook state.
func Waiting(data []byte, gen int) bool { return state(data, gen) == "waiting" }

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

// Version runs version_cmd and returns the first dotted number it prints.
func (a *Adapter) Version() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, a.VersionCmd[0], a.VersionCmd[1:]...).Output()
	if err != nil {
		return "", fmt.Errorf("%s: %w", strings.Join(a.VersionCmd, " "), err)
	}
	v := versionRe.FindString(string(out))
	if v == "" {
		return "", fmt.Errorf("%s printed no version", strings.Join(a.VersionCmd, " "))
	}
	return v, nil
}

// Check is the §7 start gate: it refuses a version below min_version or a harness with
// no live pass for k, and warns when the only pass is at another version. verify is the
// command that takes the pass.
func (a *Adapter) Check(v *Verified, version string, k Key, verify string) (warn string, err error) {
	if err := a.CheckMin(version, false); err != nil {
		return "", err
	}
	ok, other := v.Pass(a.Name, version, k)
	switch {
	case ok:
		return "", nil
	case other:
		return fmt.Sprintf("%s %s has no live pass; it passed at another version; run %s", a.Name, version, verify), nil
	}
	return "", fmt.Errorf("%s has no live pass for %s; run %s", a.Name, k.Describe(), verify)
}

// CheckMin refuses a version below min_version, or for munsu lead below lead_min_version too.
func (a *Adapter) CheckMin(version string, lead bool) error {
	if a.MinVersion != "" && older(version, a.MinVersion) {
		return fmt.Errorf("%s %s is below min_version %s; upgrade %s", a.Name, version, a.MinVersion, a.Name)
	}
	if lead && a.LeadMinVersion != "" && older(version, a.LeadMinVersion) {
		return fmt.Errorf("%s %s is below lead_min_version %s; upgrade %s", a.Name, version, a.LeadMinVersion, a.Name)
	}
	return nil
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

// List lists the built-in and user adapter files, sorted.
func List(userDir string) []string {
	ents, _ := fs.ReadDir(builtin, "builtin")
	user, _ := os.ReadDir(userDir)
	var out []string
	for _, d := range append(ents, user...) {
		if n, ok := strings.CutSuffix(d.Name(), ".yaml"); ok && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}
