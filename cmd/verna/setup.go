package main

import (
	"fmt"
	"os"

	"github.com/jackc/verna/internal/server"
	"github.com/spf13/cobra"
)

func newSetupCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "setup",
		Short: "Manage the app's host provisioning setup script",
	}
}

func newSetupRunCmd() *cobra.Command {
	return markAudited(&cobra.Command{
		Use:   "run",
		Short: "Run the app's setup script now",
		Long:  "Runs the configured setup script as root on the server, regardless of whether its content changed since the last run, and re-stamps the run hash on success. Useful for re-provisioning after manual host changes.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			appName, err := requireApp()
			if err != nil {
				return err
			}

			client, err := connectToServer(cmd)
			if err != nil {
				return err
			}
			defer client.Close()

			stateLock, err := server.AcquireStateLock(client)
			if err != nil {
				return err
			}
			defer stateLock.Close()

			state, err := stateLock.ReadState(defaultRootDir)
			if err != nil {
				return fmt.Errorf("reading server state: %w", err)
			}

			app, err := lookupApp(state, appName)
			if err != nil {
				return err
			}

			if app.SetupScript == "" {
				return fmt.Errorf("no setup script configured (set one with `verna app config set --setup-script-path`)")
			}

			fmt.Println("Running setup script...")
			if err := server.RunSetupScript(client, defaultRootDir, appName, app.SetupScript, os.Stdout, os.Stderr); err != nil {
				return err
			}

			app.SetupScriptRunHash = server.SetupScriptHash(app.SetupScript)
			if err := stateLock.WriteState(defaultRootDir, state, newStateMetadata()); err != nil {
				return fmt.Errorf("writing server state: %w", err)
			}

			fmt.Println("Setup script succeeded.")
			return nil
		},
	}, "app.setup.run")
}
