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
				return usageError{c: c}
			}
			return nil
		},
		RunE: func(c *cobra.Command, as []string) error {
			if a.caller.seat != "" {
				return errors.New("only the lead can run commands on another machine")
			}
			name, verb := as[0], as[1]
			host, err := a.machineHost(name)
			if err != nil {
				return err
			}
			if !slices.Contains(machineCommands, verb) {
				return fmt.Errorf("machine commands are %s; see munsu machine --help", strings.Join(machineCommands, ", "))
			}
			err = heldStdin(func(in *os.File) error {
				return proc.Attached(c.Context(), sshArgv(host, as[1:]), a.environ, in, a.out, a.err)
			})
			if code, ok := proc.ExitCode(err); ok && code > 0 {
				return forwardedExit{code}
			} else if err != nil {
				return fmt.Errorf("run SSH for machine %q: %w", name, err)
			}
			return nil
		},
	}
}

// machineHost is the SSH host or alias config.yaml gives machine name, once it is safe to pass ssh.
func (a *app) machineHost(name string) (string, error) {
	host, ok := a.e.Config.Machines[name]
	if !ok {
		return "", fmt.Errorf("no machine %q in config.yaml; list configured machines with munsu config show --yaml", name)
	}
	if !machineAlias().MatchString(host) {
		return "", fmt.Errorf("machine %q must name an SSH host or alias; put the user and port in ~/.ssh/config", name)
	}
	return host, nil
}

// sshArgv is the ssh command that runs munsu with args on host, each argument quoted for the
// remote shell.
func sshArgv(host string, args []string) []string {
	words := []string{"munsu"}
	for _, arg := range args {
		words = append(words, task.ShellArg(arg))
	}
	// sshd signals no command without a tty when the session ends, so the remote shell stops
	// munsu once the stdin heldStdin holds open reaches EOF: munsu exited or the connection dropped.
	remote := "exec 3<&0; " + strings.Join(words, " ") + " 3<&- & p=$!; " +
		"(while read -r _; do :; done <&3; kill $p 2>/dev/null) & w=$!; exec 3<&-; " +
		"wait $p; s=$?; kill $w 2>/dev/null; exit $s"
	return []string{"ssh", "-T",
		"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=10",
		"-o", "ClearAllForwardings=yes", "-o", "ForwardAgent=no", "-o", "ForwardX11=no",
		"--", host, remote}
}

// heldStdin runs run with a stdin that stays open and empty until run returns.
func heldStdin(run func(in *os.File) error) error {
	in, hold, err := os.Pipe()
	if err != nil {
		return err
	}
	defer in.Close()
	defer hold.Close()
	return run(in)
}
