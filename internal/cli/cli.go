// Package cli is the munsu command line: lipgloss on a TTY, stable JSON otherwise.
package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/service"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

type app struct {
	e        task.Env
	out, err io.Writer
	in       io.Reader
	// tty selects styled output; without it every command prints one JSON value.
	tty bool
	// prompt lets a command ask, through a form or a picker: stdin and stdout are terminals.
	prompt bool
	// accessible runs huh line by line (tests).
	accessible bool
	// terminal is whether stdin is a terminal, all a terminal-taking attach needs; the dashboard
	// runs attach with tty and prompt off.
	terminal bool
	// width wraps help; 0 when the terminal reports none.
	width int
	host  func(name string, h store.Home) (pane.Host, error)
	// svc is the OS user manager that runs the home's watcher service.
	svc func() (*service.Service, error)
	sys *task.Sys
	// runner is how this process's plugin runs meet its signals, the dashboard's included.
	runner *plugin.Runner
	// core are the root's command names, which no plugin command takes.
	core []string
	// cwd is the working directory munsu started in, environ the env, its PATH filtered.
	cwd     string
	environ []string
	// inboxPoll is how often inbox --wait reads the inbox dirs; waitInbox is start's wait.
	inboxPoll time.Duration
	waitInbox func(e task.Env, id, uuid string, timeout, poll time.Duration, pass func([]task.Message)) ([]task.Message, error)
	// models is what each harness's models_cmd listed, run once per command.
	models map[string][]string
	// draw is set while a spinner runs and held while it draws a frame; a form under it holds it.
	draw *sync.Mutex
	// caller is the seat munsu runs in, its MUNSU_TASK and MUNSU_SEAT, read once in run; both are
	// empty for the lead.
	caller struct{ task, seat string }
	// cfgErr is why config.yaml did not load, for a config-optional command, which then runs
	// with e.Config and e.Plugins nil.
	cfgErr error
	// outErr is emit's first failed write, which fails the run.
	outErr error
}

func Execute() int {
	// First, before any signal.Notify, which clears what the runner reads of inherited signals.
	runner := plugin.NewRunner()
	// The one PATH filter, before any lookup: every binary munsu resolves, and every child's
	// PATH, comes from it.
	os.Setenv("PATH", processPATH(os.Environ()))
	sys := task.OS()
	cwd, _ := os.Getwd()
	tty := term.IsTerminal(int(os.Stdout.Fd()))
	w, _, _ := term.GetSize(int(os.Stdout.Fd()))
	stdin := term.IsTerminal(int(os.Stdin.Fd()))
	a := &app{out: os.Stdout, err: os.Stderr, in: os.Stdin, tty: tty, prompt: tty && stdin, terminal: stdin,
		width: w, host: pane.New, svc: service.OS, inboxPoll: time.Second, waitInbox: task.WaitPastNotices, sys: sys, runner: runner, cwd: cwd, environ: os.Environ()}
	if tty {
		ui.Terminal(os.Stdin, os.Stdout)
	}
	return a.run(os.Args[1:])
}

// processPATH is environ's PATH without relative entries and the seat roots of its home. A home
// that does not open drops only relative entries; the command then fails on it.
func processPATH(environ []string) string {
	h, _ := store.Open(environ)
	path, _ := store.LookupEnv(environ, "PATH")
	return store.FilteredPATH(path, h.SeatRoots())
}

func (a *app) run(args []string) int {
	// Checked before parsing, so flag and argument errors are JSON too; words after -- are text.
	a.outErr = nil
	a.caller.task, a.caller.seat = a.getenv("MUNSU_TASK"), a.getenv("MUNSU_SEAT")
	if flags := flagWords(args); slices.Contains(flags, "--json") || slices.Contains(flags, "--json=true") {
		a.tty, a.prompt = false, false
	}
	root := a.root()
	// cobra adds its completion commands only at Execute.
	a.core = []string{cobra.ShellCompRequestCmd, cobra.ShellCompNoDescRequestCmd}
	for _, c := range root.Commands() {
		a.core = append(a.core, c.Name())
	}
	root.SetArgs(args)
	root.SetOut(a.out)
	root.SetErr(a.err)
	c, rest, err := root.Find(args)
	if err != nil {
		c = root
	}
	ctx := context.Background()
	execute := func() error { return root.ExecuteContext(ctx) }
	// cobra prints a command group's help for any argument, since it runs no Args check on a
	// command with no Run; a --help or -h fails this parse and still gets the help.
	if err == nil && c.HasSubCommands() && !c.Runnable() && c.ParseFlags(rest) == nil && c.Flags().NArg() > 0 {
		execute = func() error {
			return fmt.Errorf("unknown command %s for %s; see %s --help", c.Flags().Arg(0), c.CommandPath(), c.CommandPath())
		}
	}
	// cobra's help prints its usage for a name no command has, and exits 0; that name is
	// munsu <name> --help.
	if err == nil && c.Name() == "help" && c.Parent() == root && c.ParseFlags(rest) == nil && c.Flags().NArg() > 0 {
		if _, _, herr := root.Find(c.Flags().Args()); herr != nil {
			c, err, args = root, herr, []string{c.Flags().Arg(0), "--help"}
		}
	}
	// Find fails on a first word that names no core command, a plugin command's name, and on
	// cobra's completion commands, which it adds only at Execute.
	if rest := dropJSON(args); err != nil && rest[0] != "" && !strings.HasPrefix(rest[0], "-") && !slices.Contains(a.core, rest[0]) {
		execute = func() error {
			perr := a.pluginCommand(ctx, err, rest[0], rest[1:])
			if perr != err && !errors.Is(perr, errPluginUsage) {
				c = nil // the error ends with its own step, not munsu --help
			}
			return perr
		}
	}
	xerr := execute()
	if xerr == nil && a.outErr != nil {
		c, xerr = nil, fmt.Errorf("munsu could not write its output: %w", a.outErr)
	}
	if xerr != nil {
		a.fail(c, xerr)
		var x exitError
		if errors.As(xerr, &x) {
			return x.code
		}
		return 1
	}
	return 0
}

func (a *app) root() *cobra.Command {
	root := &cobra.Command{Use: "munsu", Short: "Drive coding-agent harnesses in terminal panes",
		Long: "Drive coding-agent harnesses in terminal panes. Plugin commands run as munsu <name> <id>; munsu plugin list names them.",
		Example: `munsu init --project app
munsu start fix.login --project app -m "fix the login redirect"
munsu ls
munsu dashboard`,
		Version: version(buildVersion, buildCommit), SilenceErrors: true, SilenceUsage: true,
		PersistentPreRunE: func(c *cobra.Command, _ []string) error { return a.open(modeOf(c)) }}
	root.SetHelpFunc(a.helpFunc)
	root.PersistentFlags().Bool("json", false, "print JSON")
	root.SetFlagErrorFunc(func(c *cobra.Command, err error) error {
		return fmt.Errorf("%w; see %s --help", err, c.CommandPath())
	})
	root.AddCommand(a.initCmd(), a.startCmd(), a.spawnCmd(), a.sendCmd(), a.inboxCmd(), a.doneCmd(), a.statusCmd(), a.reviewCmd(), a.restartCmd(),
		a.stopCmd(), a.lsCmd(), a.dashboardCmd(), a.attachCmd(), a.watchCmd(), a.serviceCmd(), a.layoutCmd(), a.harnessCmd(), a.pluginCmd(), a.doctorCmd(),
		a.checkCmd(), a.gcCmd(), a.holdCmd(), a.releaseCmd(), a.configCmd(), a.skillCmd(), a.execSeatCmd(), a.pluginRunCmd())
	// cobra adds these at Execute; adding them here lets cobraCommands describe them.
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	cobraCommands(root)
	return root
}

// openMode is how a command opens the home before it runs, set in its Annotations by opens.
type openMode string

const (
	// openConfig, the default, needs config.yaml to load.
	openConfig openMode = ""
	// openNone reads no home, so a config.yaml that does not load never stops the command.
	openNone openMode = "none"
	// openHome opens the home and reads no config.yaml.
	openHome openMode = "home"
	// openWarn and openReport run on a config.yaml that does not load, with no config and no
	// plugin host: openWarn warns once on stderr, openReport leaves the report to the command.
	openWarn   openMode = "warn"
	openReport openMode = "report"
	// openEdit is openHome with --editor or --file, which can fix a config.yaml that does not
	// parse, else openConfig.
	openEdit openMode = "edit"
)

const openKey = "open"

// opens is the Annotations of a command that opens the home as m.
func opens(m openMode) map[string]string { return map[string]string{openKey: string(m)} }

// modeOf is how c opens the home.
func modeOf(c *cobra.Command) openMode {
	m := openMode(c.Annotations[openKey])
	if m == openEdit {
		editor, _ := c.Flags().GetBool("editor")
		file, _ := c.Flags().GetString("file")
		if m = openConfig; editor || file != "" {
			m = openHome
		}
	}
	return m
}

// open opens the home as m and builds the env.
func (a *app) open(m openMode) error {
	if m == openNone {
		return nil
	}
	h, err := store.Open(a.environ)
	if err != nil {
		return err
	}
	var c *config.Config
	if m != openHome {
		c, err = config.Load(h)
	}
	switch {
	case err == nil:
	case m == openWarn || m == openReport:
		a.cfgErr = err
	case a.caller.seat != "":
		a.env(h, nil)
		return errors.New("config.yaml does not load, so munsu takes no request now; " + task.Step(a.e.Up(), "tell %s"))
	case errors.Is(err, store.ErrNextStep):
		return err
	default:
		return fmt.Errorf("%w; %s", err, configFix(err))
	}
	a.env(h, c)
	if a.cfgErr != nil && m == openWarn {
		if a.e.Seat != "" {
			a.warn("config.yaml does not load, so munsu delivers and consumes nothing until the lead fixes it; what you wrote waits until then")
		} else {
			a.warn("config.yaml does not load: " + esc.Strip(a.cfgErr.Error()) + "; the watcher acts on nothing until it does" + strings.TrimSuffix("; "+configFix(a.cfgErr), "; "))
		}
	}
	return nil
}

// configFix is the lead's step for a config.yaml that does not load; an error that names its own
// step (store.ErrNextStep) gets none.
func configFix(err error) string {
	if errors.Is(err, store.ErrNextStep) {
		return ""
	}
	if errors.Is(err, config.ErrBad) {
		return "fix it with munsu config edit --file PATH, PATH holding the whole fixed file, or with munsu config edit --editor, then run munsu check"
	}
	return "make it a readable file, then run munsu check"
}

// configStep is the step for a config.yaml that does not load, for the caller's seat or lead.
func (a *app) configStep() string {
	if a.e.Seat != "" {
		return task.Step(a.e.Up(), "tell %s")
	}
	return configFix(a.cfgErr)
}

func (a *app) env(h store.Home, c *config.Config) {
	a.e = task.Env{Home: h, Config: c, Task: a.caller.task, Seat: a.caller.seat, Cwd: a.cwd, Environ: a.environ, Warn: a.warn, Sys: a.sys}
	if c != nil {
		a.e.Plugins = plugin.Open(h, c, a.environ, a.runner)
	}
	a.e.Host = func(name string) (pane.Host, error) {
		if a.e.Seat != "" {
			return nil, errors.New("a seat cannot reach munsu's pane server; read a seat's screen with munsu ls <id>/<seat>, or " + task.Step(a.e.Up(), "ask %s"))
		}
		return a.host(name, h)
	}
}

func (a *app) getenv(k string) string {
	v, _ := store.LookupEnv(a.environ, k)
	return v
}

func (a *app) warn(s string) {
	if a.tty {
		lipgloss.Fprintln(a.err, ui.Warn("warning: ")+s)
	} else {
		fmt.Fprintln(a.err, "warning: "+s)
	}
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// emit prints v as JSON, or text on a TTY. Errors go to stderr, so stdout holds one value. A
// failed write is kept in outErr.
func (a *app) emit(v any, text func(w io.Writer)) {
	var err error
	if !a.tty {
		err = writeJSON(a.out, v)
	} else {
		var b strings.Builder
		text(&b)
		_, err = lipgloss.Fprint(a.out, b.String())
	}
	a.outErr = cmp.Or(a.outErr, err)
}

// r renders at the terminal width, 80 when it reports none.
func (a *app) r() ui.R { return ui.R{W: cmp.Or(a.width, 80)} }

// args bounds the positional arguments.
func args(lo, hi int) cobra.PositionalArgs {
	return func(c *cobra.Command, as []string) error {
		if len(as) < lo || len(as) > hi {
			return usageError{c}
		}
		return nil
	}
}
