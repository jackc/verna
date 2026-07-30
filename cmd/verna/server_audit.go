package main

import (
	"fmt"
	"os"

	"github.com/jackc/verna/internal/audit"
	"github.com/spf13/cobra"
)

func newServerAuditCmd() *cobra.Command {
	var query audit.Query

	cmd := &cobra.Command{
		Use:   "audit",
		Short: "Query Verna action audit events from the server journal",
		Long: `Query Verna's structured action audit events from journald.

Only the documented filters are accepted; arbitrary journalctl arguments are
not passed through. Times accept RFC3339, YYYY-MM-DD, YYYY-MM-DD HH:MM:SS, or
values such as "2 hours ago".`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			journalCommand, err := audit.BuildJournalctlCommand(query)
			if err != nil {
				return err
			}

			client, err := connectToServer(cmd)
			if err != nil {
				return err
			}
			defer client.Close()

			if query.Follow {
				if err := client.RunStreaming(journalCommand, os.Stdout, os.Stderr); err != nil {
					return fmt.Errorf("reading audit trail: %w", err)
				}
				return nil
			}

			output, err := client.Run(journalCommand)
			if err != nil {
				return fmt.Errorf("reading audit trail: %w", err)
			}
			fmt.Print(output)
			return nil
		},
	}

	cmd.Flags().StringVar(&query.App, "app", "", "show events for one application")
	cmd.Flags().StringVar(&query.Action, "action", "", "show events for one stable Verna action")
	cmd.Flags().StringVar(&query.Actor, "actor", "", "show events for one logical actor")
	cmd.Flags().StringVar(&query.Phase, "phase", "", "show started or finished events")
	cmd.Flags().StringVar(&query.Outcome, "outcome", "", "show finished events with outcome success, failure, or canceled")
	cmd.Flags().StringVar(&query.OperationID, "operation-id", "", "show events for one operation ID")
	cmd.Flags().StringVar(&query.Since, "since", "", "show events on or after this time")
	cmd.Flags().StringVar(&query.Until, "until", "", "show events on or before this time")
	cmd.Flags().IntVarP(&query.Lines, "lines", "n", 50, "number of recent audit entries to show")
	cmd.Flags().BoolVarP(&query.Follow, "follow", "f", false, "follow new audit entries")
	cmd.Flags().BoolVar(&query.JSON, "json", false, "emit journalctl JSON lines")
	return cmd
}
