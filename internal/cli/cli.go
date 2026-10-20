// Package cli is the munsu command line (§10): lipgloss on a TTY, stable JSON otherwise.
package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/minhtri2710/munsu/internal/pane"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/watch"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

type app struct {
	e        task.Env
	out, err io.Writer
	in       io.Reader
	// tty selects styled output; without it every command prints one JSON value.
	tty bool
	// prompt lets init ask on a TTY; accessible runs huh line by line (tests).
	prompt, accessible bool
	host               func(name, home string) (pane.Host, error)
	ensure             func(task.Env) error
}

var (
	bold = lipgloss.NewStyle().Bold(true)
	dim  = lipgloss.NewStyle().Faint(true)
	good = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	warn = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	bad  = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
)

func Execute() int {
	tty := term.IsTerminal(int(os.Stdout.Fd()))
	a := &app{out: os.Stdout, err: os.Stderr, in: os.Stdin, tty: tty, prompt: tty && term.IsTerminal(int(os.Stdin.Fd())),
		host: pane.New, ensure: watch.Ensure}
	return a.run(os.Args[1:])
}

func (a *app) run(args []string) int {
	// Checked before parsing, so flag and argument errors are JSON too.
	if slices.Contains(args, "--json") || slices.Contains(args, "--json=true") {
		a.tty, a.prompt = false, false
	}
	root := a.root()
	root.SetArgs(args)
	root.SetOut(a.out)
	root.SetErr(a.err)
	err := root.Execute()
	if err == nil {
		return 0
	}
	if a.tty {
		lipgloss.Fprintln(a.err, bad.Render("munsu: ")+err.Error())
	} else {
		writeJSON(a.err, map[string]string{"error": err.Error()})
	}
	return 1
}

func (a *app) root() *cobra.Command {
	root := &cobra.Command{Use: "munsu", Short: "Drive coding-agent harnesses in terminal panes", Version: version(),
		SilenceUsage: true, SilenceErrors: true,
		PersistentPreRunE: func(*cobra.Command, []string) error { return a.open() }}
	root.PersistentFlags().Bool("json", false, "print JSON")
	root.SetFlagErrorFunc(func(c *cobra.Command, err error) error {
		return fmt.Errorf("%w; see %s --help", err, c.CommandPath())
	})
	root.AddCommand(a.initCmd(), a.startCmd(), a.spawnCmd(), a.sendCmd(), a.inboxCmd(), a.doneCmd(), a.reviewCmd(), a.restartCmd(),
		a.stopCmd(), a.lsCmd(), a.dashboardCmd(), a.attachCmd(), a.watchCmd(), a.layoutCmd(), a.harnessCmd(), a.pluginCmd(), a.doctorCmd(),
		a.execSeatCmd())
	return root
}

// open builds the env and filters PATH before any host, ps or git lookup (§8).
func (a *app) open() error {
	h, err := store.Open()
	if err != nil {
		return err
	}
	c, err := store.LoadConfig(h)
	if err != nil {
		return fmt.Errorf("%w; fix the file, then run munsu doctor", err)
	}
	a.e = task.Env{Home: h, Config: c, Plugins: plugin.Open(h, c), Host: func(name string) (pane.Host, error) { return a.host(name, h.Root) },
		Task: os.Getenv("MUNSU_TASK"), Seat: os.Getenv("MUNSU_SEAT"), Warn: a.warn}
	return os.Setenv("PATH", store.FilteredPATH(os.Getenv("PATH"), a.e.Roots()))
}

func (a *app) warn(s string) {
	if a.tty {
		lipgloss.Fprintln(a.err, warn.Render("warning: ")+s)
	} else {
		fmt.Fprintln(a.err, "warning: "+s)
	}
}

func writeJSON(w io.Writer, v any) {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

// emit prints v as JSON, or text on a TTY. Errors go to stderr, so stdout holds one value.
func (a *app) emit(v any, text func(w io.Writer)) {
	if !a.tty {
		writeJSON(a.out, v)
		return
	}
	var b strings.Builder
	text(&b)
	lipgloss.Fprint(a.out, b.String())
}

// args bounds the positional arguments; the refusal prints the usage line.
func args(lo, hi int) cobra.PositionalArgs {
	return func(c *cobra.Command, as []string) error {
		if len(as) < lo || len(as) > hi {
			return fmt.Errorf("usage: %s", c.UseLine())
		}
		return nil
	}
}

func version() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		return bi.Main.Version
	}
	return "(devel)"
}
