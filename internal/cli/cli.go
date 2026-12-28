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

	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/formula"
	"github.com/minhtri2710/munsu/internal/harness"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/schedule"
	"github.com/minhtri2710/munsu/internal/service"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

type app struct {
	startSchedule schedule.Starter
	e             task.Env
	out, err      io.Writer
	in            io.Reader
	tty           bool
	prompt        bool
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
	// launchWatch starts a background watcher for a lead's command when none runs and no
	// service is registered; nil starts none.
	launchWatch func(h store.Home, environ []string, logPath string) (p *os.Process, exited <-chan error, err error)
	// bgReady bounds the wait for a background watcher to be ready.
	bgReady time.Duration
	sys     *task.Sys
	// runner is how this process's plugin runs meet its signals, the dashboard's included.
	runner    *plugin.Runner
	core      []string
	cwd       string
	environ   []string
	inboxPoll time.Duration
	// askWait and dispatchWait bound a remote munsu's answer and its start; 0 is the default.
	askWait, dispatchWait time.Duration
	waitInbox             func(e task.Env, id, uuid string, timeout, poll time.Duration, pass func([]task.Message)) ([]task.Message, error)
	models                map[string][]string
	// draw is set while a spinner runs and held while it draws a frame; a form under it holds it.
	draw *sync.Mutex
	// caller is the seat munsu runs in, its MUNSU_TASK and MUNSU_SEAT, read once in run; both are
	// empty for the lead.
	caller struct{ task, seat, chat string }
	// cfgErr is why config.yaml did not load, for a config-optional command, which then runs
	// with e.Config and e.Plugins nil.
	cfgErr error
	outErr error
	// ctx is the context commands run under; nil is context.Background (tests end a serve with it).
	ctx context.Context
}

func Execute() int {
	args := os.Args[1:]
	// The one PATH filter, before any lookup: every binary munsu resolves, and every child's
	// PATH, comes from it.
	os.Setenv("PATH", processPATH(os.Environ()))
	// First, before any signal.Notify, which clears what the runner reads of inherited signals.
	runner := plugin.NewRunner()
	sys := task.OS()
	cwd, _ := os.Getwd()
	tty := term.IsTerminal(int(os.Stdout.Fd()))
	w, _, _ := term.GetSize(int(os.Stdout.Fd()))
	stdin := term.IsTerminal(int(os.Stdin.Fd()))
	a := &app{out: os.Stdout, err: os.Stderr, in: os.Stdin, tty: tty, prompt: tty && stdin, terminal: stdin,
		width: w, host: pane.New, svc: service.OS, launchWatch: service.Background, bgReady: 30 * time.Second, inboxPoll: time.Second, waitInbox: task.WaitPastNotices, sys: sys, runner: runner, cwd: cwd, environ: os.Environ()}
	if tty {
		ui.Terminal(os.Stdin, os.Stdout)
	}
	return a.run(args)
}

func processPATH(environ []string) string {
	h, _ := store.Open(environ)
	path, _ := store.LookupEnv(environ, "PATH")
	return store.FilteredPATH(path, h.SeatRoots())
}

func (a *app) run(args []string) int {
	// Checked before parsing, so flag and argument errors are JSON too; words after -- are text.
	a.outErr = nil
	a.cfgErr = nil
	a.caller.task, a.caller.seat = a.getenv(task.TaskEnv), a.getenv(task.SeatEnv)
	a.caller.chat = ""
	if h, err := store.Open(a.environ); err == nil && a.caller.seat == "" {
		a.caller.chat = task.CallerChat(h, a.environ)
	}
	tty, prompt := a.tty, a.prompt
	if jsonOn(flagWords(args)) {
		a.tty, a.prompt = false, false
	}
	root := a.root()
	// The parsed flag decides once parsing succeeds: the scan above cannot tell a --json that
	// is another flag's value.
	open := root.PersistentPreRunE
	root.PersistentPreRunE = func(c *cobra.Command, as []string) error {
		if j, _ := c.Flags().GetBool("json"); j {
			a.tty, a.prompt = false, false
		} else {
			a.tty, a.prompt = tty, prompt
		}
		return open(c, as)
	}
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
	ctx := cmp.Or(a.ctx, context.Background())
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
	if errors.Is(xerr, huh.ErrUserAborted) {
		fmt.Fprintln(a.err, "left the form; nothing was changed")
		return 1
	}
	if xerr != nil {
		var forwarded forwardedExit
		if errors.As(xerr, &forwarded) {
			return forwarded.code
		}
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
	root.AddCommand(a.initCmd(), a.startCmd(), a.spawnCmd(), a.sendCmd(), a.exchangeCmd(), a.inboxCmd(), a.doneCmd(), a.statusCmd(), a.reviewCmd(), a.evidenceCmd(), a.dismissCmd(), a.deliveryCmd(), a.restartCmd(), a.forkCmd(), a.rewindCmd(),
		a.stopCmd(), a.queueCmd(), a.lsCmd(), a.machineCmd(), a.offerCmd(), a.dispatchCmd(), a.dashboardCmd(), a.attachCmd(), a.discoverCmd(), a.observeCmd(), a.adoptCmd(), a.viewCmd(), a.searchCmd(), a.watchCmd(), a.serveCmd(), a.deviceCmd(), a.mcpCmd(), a.serviceCmd(), a.layoutCmd(), a.harnessCmd(), a.pluginCmd(), a.doctorCmd(),
		a.checkCmd(), a.gcCmd(), a.holdCmd(), a.releaseCmd(), a.inspectCmd(), a.configCmd(), a.skillCmd(), a.formulaCmd(), a.planCmd(), a.diagramCmd(), a.execSeatCmd(), a.pluginRunCmd(), a.scheduleCmd())
	// cobra adds these at Execute; adding them here lets cobraCommands describe them.
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	cobraCommands(root)
	return root
}

type openMode string

const (
	openConfig openMode = ""
	openNone   openMode = "none"
	openHome   openMode = "home"
	openWarn   openMode = "warn"
	openReport openMode = "report"
	// openEdit is openHome with --editor or --file, which can fix a config.yaml that does not
	// parse, else openConfig.
	openEdit openMode = "edit"
)

const openKey = "open"

func opens(m openMode) map[string]string { return map[string]string{openKey: string(m)} }

func modeOf(c *cobra.Command) openMode {
	m := openMode(c.Annotations[openKey])
	switch m {
	case openEdit:
		editor, _ := c.Flags().GetBool("editor")
		file, _ := c.Flags().GetString("file")
		if m = openConfig; editor || file != "" {
			m = openHome
		}
	case openReport:
		if spend, _ := c.Flags().GetBool("spend"); spend && c.Name() == "ls" {
			m = openHome
		}
	}
	return m
}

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

func configFix(err error) string {
	if errors.Is(err, store.ErrNextStep) {
		return ""
	}
	if errors.Is(err, config.ErrBad) {
		return task.FixConfig
	}
	return "make it a readable file, then run munsu check"
}

func (a *app) configStep() string { return a.leadStep(configFix(a.cfgErr)) }

// leadStep is fix, a step for the lead; in a seat it is to tell the seat's up with munsu send.
func (a *app) leadStep(fix string) string {
	if a.e.Seat != "" {
		return task.Step(a.e.Up(), "tell %s")
	}
	return fix
}

// leadOnly refuses a lead-only mutating command when run inside a seat.
func (a *app) leadOnly(action string) error {
	if a.e.Seat == "" {
		return nil
	}
	return &refusal.Refusal{
		Why:  fmt.Sprintf("only the lead can %s, and %s/%s is a seat", action, a.e.Task, a.e.Seat),
		Step: task.Step(a.e.Up(), "ask %s"),
	}
}

func (a *app) env(h store.Home, c *config.Config) {
	environ := a.environ
	if a.caller.chat == "" {
		// This munsu acts for no chat, so what it starts must not take one from the environment.
		environ = slices.DeleteFunc(slices.Clone(environ), func(kv string) bool { return strings.HasPrefix(kv, harness.ChatEnv+"=") })
	}
	a.e = task.Env{Home: h, Config: c, Task: a.caller.task, Seat: a.caller.seat, Chat: a.caller.chat, Cwd: a.cwd, Environ: environ, Warn: a.warn, Sys: a.sys,
		RunHead: formula.Head, StepNeeds: formula.Needs}
	if c != nil {
		a.e.Plugins = plugin.Open(h, c, environ, a.runner)
	}
	// One host per name, so a tmux host's resolved panes carry from one call to the next.
	var mu sync.Mutex
	hosts := map[string]pane.Host{}
	a.e.Host = func(name string) (pane.Host, error) {
		if a.e.Seat != "" {
			return nil, errors.New("a seat cannot reach munsu's pane server; read a seat's screen with munsu ls <id>/<seat>, or " + task.Step(a.e.Up(), "ask %s"))
		}
		mu.Lock()
		defer mu.Unlock()
		if host, ok := hosts[name]; ok {
			return host, nil
		}
		host, err := a.host(name, h)
		if err == nil {
			hosts[name] = host
		}
		return host, err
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

// Errors go to stderr, so stdout holds one value.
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

// next ends a lead's successful human output with the usual next step of the documented flow,
// on stderr. JSON carries no such line, so neither does a run off a TTY or with --json; nor does
// a seat's run, whose next step its brief and doorbell give.
func (a *app) next(cmd string) {
	if !a.tty || a.e.Seat != "" || cmd == "" {
		return
	}
	lipgloss.Fprintln(a.err, ui.Dim("Next: ")+ui.Cmd(cmd))
}

func (a *app) r() ui.R { return ui.R{W: cmp.Or(a.width, 80)} }

func args(lo, hi int) cobra.PositionalArgs {
	return func(c *cobra.Command, as []string) error {
		if len(as) >= lo && len(as) <= hi {
			return nil
		}
		takes := task.Count(hi, "argument")
		if hi == 0 {
			takes = "no arguments"
		} else if lo != hi {
			takes = fmt.Sprintf("%d to %s", lo, takes)
		}
		why := fmt.Sprintf("%s takes %s, got %d; ", c.CommandPath(), takes, len(as))
		if len(as) > hi && hi > 0 {
			why += "quote a text with spaces; "
		}
		return usageError{c, why}
	}
}
