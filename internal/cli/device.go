package cli

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/minhtri2710/munsu/internal/device"
	"github.com/minhtri2710/munsu/internal/esc"
	"github.com/minhtri2710/munsu/internal/refusal"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/ui"
	"github.com/spf13/cobra"
)

func (a *app) deviceCmd() *cobra.Command {
	lead := func() error {
		if a.e.Seat != "" {
			return errors.New("a seat cannot manage paired devices; " + task.Step(a.e.Up(), "ask %s"))
		}
		return nil
	}
	list := &cobra.Command{Use: "list", Short: "List the devices paired with munsu serve --lan", Example: "munsu device list --json",
		Args: args(0, 0), Annotations: opens(openHome), RunE: func(*cobra.Command, []string) error {
			if err := lead(); err != nil {
				return err
			}
			ds, err := device.NewStore(a.e.Home).List()
			if err != nil {
				return err
			}
			a.emit(ds, func(w io.Writer) {
				if len(ds) == 0 {
					fmt.Fprintln(w, "no paired devices")
				}
				for _, d := range ds {
					fmt.Fprintf(w, "%s %s %s\n", ui.Bold(d.ID), esc.OneLine(d.Name),
						ui.Dim("paired "+d.Created.Local().Format(time.DateTime)+", last seen "+d.LastSeen.Local().Format(time.DateTime)))
				}
			})
			return nil
		}}
	revoke := &cobra.Command{Use: "revoke <id>", Short: "Unpair a device; its next request is refused",
		Long: "Unpair the device <id>, as munsu device list shows it; its next request is refused.", Example: "munsu device revoke 3f9a1c2b7d4e",
		Args: args(1, 1), Annotations: opens(openHome), RunE: func(_ *cobra.Command, as []string) error {
			if err := lead(); err != nil {
				return err
			}
			id := as[0]
			err := device.NewStore(a.e.Home).Revoke(id)
			if errors.Is(err, device.ErrNoDevice) {
				return &refusal.Refusal{Why: "no paired device has id " + esc.OneLine(id), Step: "list them with munsu device list", Cause: err}
			}
			if err != nil {
				return err
			}
			a.emit(map[string]string{"device": id, "state": "revoked"}, func(w io.Writer) {
				fmt.Fprintf(w, "%s revoked\n", ui.Bold(id))
			})
			return nil
		}}
	return group("device", "Devices paired with munsu serve --lan", "munsu device list\nmunsu device revoke 3f9a1c2b7d4e", list, revoke)
}
