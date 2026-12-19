package cli

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/spf13/cobra"
)

var machineAlias = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`) })

var machineCommands = []string{"start", "ls", "queue", "inbox", "send", "stop"}

// forwardedExit is the remote command's own exit status, which munsu exits with unreported.
type forwardedExit struct{ code int }

func (f forwardedExit) Error() string { return fmt.Sprintf("exit status %d", f.code) }

func (a *app) machineCmd() *cobra.Command {
	return &cobra.Command{
		Use: "machine <name> -- <cmd>", GroupID: "task",
		Short: "Run a task command on a configured SSH machine",
		Long:  "Run the task command <cmd>, with its arguments, on the machine config.yaml names <name>. <cmd> is one of " + strings.Join(machineCommands, ", ") + ".",
		Example: `munsu machine builder -- start fix.login --project app -m "fix the login redirect"
munsu machine builder -- queue
munsu machine builder -- ls fix.login --json`,
		Args: func(c *cobra.Command, as []string) error {
			if len(as) < 2 || c.ArgsLenAtDash() != 1 {
				return usageError{c}
			}
			return nil
		},
		RunE: func(c *cobra.Command, as []string) error {
			if a.caller.seat != "" {
				return errors.New("only the lead can run commands on another machine")
			}
			name, verb := as[0], as[1]
			host, ok := a.e.Config.Machines[name]
			if !ok {
				return fmt.Errorf("no machine %q in config.yaml; list configured machines with munsu config show --yaml", name)
			}
			if !machineAlias().MatchString(host) {
				return fmt.Errorf("machine %q must name an SSH host or alias; put the user and port in ~/.ssh/config", name)
			}
			if !slices.Contains(machineCommands, verb) {
				return fmt.Errorf("machine commands are %s; see munsu machine --help", strings.Join(machineCommands, ", "))
			}
			words := []string{"munsu"}
			for _, arg := range as[1:] {
				words = append(words, task.ShellArg(arg))
			}
			// sshd signals no command without a tty when the session ends, so the remote shell stops
			// munsu once the stdin held open here reaches EOF: munsu exited or the connection dropped.
			remote := "exec 3<&0; " + strings.Join(words, " ") + " 3<&- & p=$!; " +
				"(while read -r _; do :; done <&3; kill $p 2>/dev/null) & w=$!; exec 3<&-; " +
				"wait $p; s=$?; kill $w 2>/dev/null; exit $s"
			in, hold, err := os.Pipe()
			if err != nil {
				return err
			}
			defer in.Close()
			defer hold.Close()
			err = proc.Attached(c.Context(), []string{"ssh", "-T",
				"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=10",
				"-o", "ClearAllForwardings=yes", "-o", "ForwardAgent=no", "-o", "ForwardX11=no",
				"--", host, remote}, a.environ, in, a.out, a.err)
			if code, ok := proc.ExitCode(err); ok && code > 0 {
				return forwardedExit{code}
			} else if err != nil {
				return fmt.Errorf("run SSH for machine %q: %w", name, err)
			}
			return nil
		},
	}
}
