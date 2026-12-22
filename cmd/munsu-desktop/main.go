// Command munsu-desktop runs the bundled workbench until interrupted.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/minhtri2710/munsu/internal/desktop"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	err := desktop.Run(ctx)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "munsu desktop:", err)
		os.Exit(1)
	}
}
