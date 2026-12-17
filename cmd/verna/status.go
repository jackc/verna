package main

import (
	"fmt"
	"strings"

	"github.com/jackc/verna/internal/server"
	"github.com/jackc/verna/internal/systemd"
	"github.com/spf13/cobra"
)

func newStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show application deployment status",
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

			state, err := server.ReadState(client, defaultRootDir)
			if err != nil {
				return fmt.Errorf("reading server state: %w", err)
			}

			app, err := lookupApp(state, appName)
			if err != nil {
				return err
			}

			fmt.Printf("App:        %s\n", appName)
			fmt.Printf("Domains:    %s\n", strings.Join(app.Domains, ", "))

			if app.OnDemandTLSAsk != "" {
				if app.ActiveSlot == "" {
					fmt.Printf("On-demand TLS: ask %s (pending first deployment)\n", app.OnDemandTLSAsk)
				} else {
					fmt.Printf("On-demand TLS: ask %s on port %d\n", app.OnDemandTLSAsk, app.Slots[app.ActiveSlot].Port)
				}
			}

			// The systemd unit is derived state, reconciled on deploy. Flag an
			// app whose stored unit hash doesn't match what this verna version
			// would render (template changed, or the app predates hash
			// stamping).
			unitCfg := systemd.AppUnitConfig(defaultRootDir, appName, app)
			renderedHash, err := systemd.TemplateUnitHash(unitCfg)
			if err == nil && renderedHash != app.UnitContentHash {
				fmt.Println("Unit:       out of date — will update on next deploy")
			}

			if names, err := systemd.OutdatedJobServiceNames(client, unitCfg, app.Timers); err != nil {
				fmt.Printf("Jobs:       unable to check services: %v\n", err)
			} else if len(names) > 0 {
				fmt.Printf("Jobs:       out of date — will update on next deploy: %s\n", strings.Join(names, ", "))
			}

			// The drop-in is written by `app config set --systemd-dropin-path`
			// and recorded in verna.json; flag drift between state and disk
			// (manual edits, or a file lost with the server).
			diskDropIn, err := systemd.ReadUserDropIn(client, appName)
			if err == nil && diskDropIn != app.SystemdDropIn {
				fmt.Println("Drop-in:    out of sync with verna.json — reapply with `verna app config set --systemd-dropin-path`")
			}

			// The setup script is stamped with a run hash only after a
			// successful run; a stored script whose hash differs is pending.
			if app.SetupScriptPending() {
				fmt.Println("Setup:      setup script changed — will run on next deploy")
			}

			if app.DeployHook != "" {
				fmt.Printf("Deploy hook: configured (%s%s@.service)\n", appName, systemd.DeployHookSuffix)
				fmt.Printf("Deploy hook user: %s\n", app.EffectiveDeployHookUser())
				if err := systemd.CheckDeployHookIdle(client, appName); err != nil {
					fmt.Printf("             %v\n", err)
				}
			}

			if app.ActiveSlot == "" {
				fmt.Println("\nNo deployment yet.")
				return nil
			}

			if drift, err := server.ActiveReleaseLinkDrift(client, defaultRootDir, appName, app); err != nil {
				fmt.Println("Active link: unable to check slots/active")
			} else if drift != "" {
				fmt.Printf("Active link: out of sync — %s, expected %s\n", drift, app.ActiveSlot)
			}

			// Active slot info.
			activeSlot := app.Slots[app.ActiveSlot]
			fmt.Printf("\nActive:     %s (port %d)\n", app.ActiveSlot, activeSlot.Port)
			fmt.Printf("Release:    %s\n", activeSlot.Release)
			fmt.Printf("Deployed:   %s\n", activeSlot.DeployedAt)

			// Service status.
			activeUnit := fmt.Sprintf("%s@%s.service", appName, app.ActiveSlot)
			serviceStatus, err := client.Run(fmt.Sprintf("systemctl is-active %s", activeUnit))
			if err != nil {
				serviceStatus = "unknown"
			}
			fmt.Printf("Service:    %s\n", strings.TrimSpace(serviceStatus))

			// Health check (single probe, not polling).
			healthStatus, err := client.Run(fmt.Sprintf(
				"curl -s -o /dev/null -w '%%{http_code}' http://127.0.0.1:%d%s",
				activeSlot.Port, app.HealthCheckPath,
			))
			if err != nil {
				healthStatus = "unreachable"
			}
			fmt.Printf("Health:     %s\n", strings.TrimSpace(healthStatus))

			// Inactive slot info.
			inactiveSlotName := "green"
			if app.ActiveSlot == "green" {
				inactiveSlotName = "blue"
			}
			inactiveSlot := app.Slots[inactiveSlotName]
			fmt.Printf("\nInactive:   %s (port %d)\n", inactiveSlotName, inactiveSlot.Port)
			if inactiveSlot.Release != "" {
				fmt.Printf("Release:    %s\n", inactiveSlot.Release)
				fmt.Printf("Deployed:   %s\n", inactiveSlot.DeployedAt)
			} else {
				fmt.Println("Release:    (none)")
			}

			inactiveUnit := fmt.Sprintf("%s@%s.service", appName, inactiveSlotName)
			inactiveStatus, err := client.Run(fmt.Sprintf("systemctl is-active %s", inactiveUnit))
			if err != nil {
				inactiveStatus = "inactive"
			}
			fmt.Printf("Service:    %s\n", strings.TrimSpace(inactiveStatus))

			return nil
		},
	}
}
