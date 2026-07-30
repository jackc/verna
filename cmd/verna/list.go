package main

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/jackc/verna/internal/server"
	"github.com/spf13/cobra"
)

func newAppListCmd() *cobra.Command {
	var quiet bool

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List applications on the server",
		Long:  "Lists every app registered in verna.json with its domains and current deployment. Per-app service and health detail is available from `verna app status`.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := connectToServer(cmd)
			if err != nil {
				return err
			}
			defer client.Close()

			state, err := server.ReadState(client, defaultRootDir)
			if err != nil {
				return fmt.Errorf("reading server state: %w", err)
			}

			names := make([]string, 0, len(state.Apps))
			for name := range state.Apps {
				names = append(names, name)
			}
			sort.Strings(names)

			if quiet {
				for _, name := range names {
					fmt.Println(name)
				}
				return nil
			}

			if len(names) == 0 {
				fmt.Println("No applications. Create one with `verna app --app <name> init`.")
				return nil
			}

			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "APP\tDOMAINS\tACTIVE\tRELEASE\tDEPLOYED")
			for _, name := range names {
				app := state.Apps[name]

				active := "-"
				release := "-"
				deployed := "-"
				if app.ActiveSlot != "" {
					slot := app.Slots[app.ActiveSlot]
					active = fmt.Sprintf("%s (port %d)", app.ActiveSlot, slot.Port)
					if slot.Release != "" {
						release = slot.Release
						deployed = slot.DeployedAt
					}
				}

				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n",
					name, strings.Join(app.Domains, ", "), active, release, deployed)
			}
			return w.Flush()
		},
	}

	cmd.Flags().BoolVarP(&quiet, "quiet", "q", false, "print only app names, one per line")

	return cmd
}
