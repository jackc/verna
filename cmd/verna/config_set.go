package main

import (
	"fmt"
	"os"
	"time"

	"github.com/jackc/verna/internal/caddy"
	"github.com/jackc/verna/internal/health"
	"github.com/jackc/verna/internal/server"
	"github.com/jackc/verna/internal/systemd"
	"github.com/spf13/cobra"
)

func newConfigSetCmd() *cobra.Command {
	var (
		domains            []string
		execPath           string
		healthCheckPath    string
		healthCheckTimeout int
		releaseRetention   int
		execArgs           []string
		memoryMax          string
		cpuQuota           string
		systemdDropInPath  string
		setupScriptPath    string
	)

	cmd := &cobra.Command{
		Use:   "set",
		Short: "Update application settings",
		Long:  "Updates app configuration in verna.json. Changes to --domain update the Caddy route. Changes to --exec-path, --exec-arg, --memory-max, --cpu-quota, or --systemd-dropin-path regenerate the systemd unit configuration and restart the active slot. Setting --setup-script-path runs the script immediately as root on the server.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			appName, err := requireApp()
			if err != nil {
				return err
			}

			// Check that at least one flag was provided.
			flags := cmd.Flags()
			if !flags.Changed("domain") && !flags.Changed("exec-path") &&
				!flags.Changed("health-check-path") &&
				!flags.Changed("health-check-timeout") && !flags.Changed("release-retention") &&
				!flags.Changed("exec-arg") && !flags.Changed("memory-max") && !flags.Changed("cpu-quota") &&
				!flags.Changed("systemd-dropin-path") && !flags.Changed("setup-script-path") {
				return fmt.Errorf("no settings to update (use --domain, --exec-path, --health-check-path, --health-check-timeout, --release-retention, --exec-arg, --memory-max, --cpu-quota, --systemd-dropin-path, or --setup-script-path)")
			}

			if flags.Changed("exec-path") {
				if err := systemd.ValidateExecPath(execPath); err != nil {
					return fmt.Errorf("invalid --exec-path: %w", err)
				}
			}

			if flags.Changed("memory-max") {
				if err := systemd.ValidateResourceValue(memoryMax); err != nil {
					return fmt.Errorf("invalid --memory-max: %w", err)
				}
			}
			if flags.Changed("cpu-quota") {
				if err := systemd.ValidateResourceValue(cpuQuota); err != nil {
					return fmt.Errorf("invalid --cpu-quota: %w", err)
				}
			}

			// Read the drop-in file locally before connecting (same pattern as
			// the Caddy handle template). An empty path removes the drop-in.
			var systemdDropIn string
			if flags.Changed("systemd-dropin-path") && systemdDropInPath != "" {
				content, err := os.ReadFile(systemdDropInPath)
				if err != nil {
					return fmt.Errorf("reading --systemd-dropin-path: %w", err)
				}
				systemdDropIn = string(content)
			}

			// Same for the setup script.
			var setupScript string
			if flags.Changed("setup-script-path") && setupScriptPath != "" {
				content, err := os.ReadFile(setupScriptPath)
				if err != nil {
					return fmt.Errorf("reading --setup-script-path: %w", err)
				}
				setupScript = string(content)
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

			// Apply changes.
			needCaddyUpdate := false
			needSystemdUpdate := false
			needDropInUpdate := false

			if flags.Changed("domain") {
				if len(domains) == 0 {
					return fmt.Errorf("at least one --domain is required")
				}
				app.Domains = domains
				needCaddyUpdate = true
				fmt.Printf("  Domains: %v\n", domains)
			}

			if flags.Changed("exec-path") {
				app.ExecPath = execPath
				needSystemdUpdate = true
				fmt.Printf("  Exec path: %s\n", execPath)
			}

			if flags.Changed("health-check-path") {
				app.HealthCheckPath = healthCheckPath
				fmt.Printf("  Health check path: %s\n", healthCheckPath)
			}

			if flags.Changed("health-check-timeout") {
				app.HealthCheckTimeout = healthCheckTimeout
				fmt.Printf("  Health check timeout: %d\n", healthCheckTimeout)
			}

			if flags.Changed("release-retention") {
				app.ReleaseRetention = releaseRetention
				fmt.Printf("  Release retention: %d\n", releaseRetention)
			}

			if flags.Changed("exec-arg") {
				app.ExecArgs = execArgs
				needSystemdUpdate = true
				fmt.Printf("  Exec args: %v\n", execArgs)
			}

			if flags.Changed("memory-max") {
				app.MemoryMax = memoryMax
				needSystemdUpdate = true
				fmt.Printf("  Memory max: %s\n", displayValue(memoryMax))
			}

			if flags.Changed("cpu-quota") {
				app.CPUQuota = cpuQuota
				needSystemdUpdate = true
				fmt.Printf("  CPU quota: %s\n", displayValue(cpuQuota))
			}

			if flags.Changed("systemd-dropin-path") {
				app.SystemdDropIn = systemdDropIn
				needDropInUpdate = true
				if systemdDropIn == "" {
					fmt.Println("  Systemd drop-in: (removed)")
				} else {
					fmt.Printf("  Systemd drop-in: %s\n", systemdDropInPath)
				}
			}

			if flags.Changed("setup-script-path") {
				app.SetupScript = setupScript
				if setupScript == "" {
					app.SetupScriptRunHash = ""
					fmt.Println("  Setup script: (removed)")
				} else {
					fmt.Printf("  Setup script: %s\n", setupScriptPath)
				}
			}

			// Run the setup script immediately if one was set. The run hash is
			// stamped only on success; on failure the setting is still saved
			// (below), and the missing stamp means the next deploy retries.
			var setupErr error
			if flags.Changed("setup-script-path") && app.SetupScript != "" {
				fmt.Println("Running setup script...")
				setupErr = server.RunSetupScript(client, defaultRootDir, appName, app.SetupScript, os.Stdout, os.Stderr)
				if setupErr == nil {
					app.SetupScriptRunHash = server.SetupScriptHash(app.SetupScript)
				}
			}

			// Update Caddy route if domains changed.
			if needCaddyUpdate {
				fmt.Println("Updating Caddy route...")
				activeSlot := app.ActiveSlot
				if activeSlot == "" {
					activeSlot = "blue"
				}
				activePort := app.Slots[activeSlot].Port
				handleTemplate := app.EffectiveCaddyHandleTemplate(activeSlot)
				if handleTemplate == "" {
					handleTemplate = caddy.DefaultHandleTemplate
				}
				if err := caddy.UpdateAppRoute(client, caddy.RouteConfig{
					AppName:             appName,
					CaddyServer:         app.CaddyServer,
					Domains:             app.Domains,
					Port:                activePort,
					CaddyHandleTemplate: handleTemplate,
					SlotDir:             fmt.Sprintf("%s/apps/%s/slots/%s", defaultRootDir, appName, activeSlot),
				}); err != nil {
					return fmt.Errorf("updating Caddy route: %w", err)
				}
			}

			// Regenerate systemd configuration if exec path, exec args,
			// resource limits, or the user drop-in changed. A failed
			// verification aborts before anything is installed or saved.
			var healthCheckErr error
			if needSystemdUpdate || needDropInUpdate {
				unitCfg := systemd.UnitConfig{
					AppName:   appName,
					User:      app.User,
					Group:     app.Group,
					RootDir:   defaultRootDir,
					ExecPath:  app.ExecPath,
					ExecArgs:  app.ExecArgs,
					MemoryMax: app.MemoryMax,
					CPUQuota:  app.CPUQuota,
				}

				if needSystemdUpdate {
					fmt.Println("Regenerating systemd unit...")
					unitHash, err := systemd.InstallTemplateUnit(client, unitCfg, app.SystemdDropIn)
					if err != nil {
						return err
					}
					app.UnitContentHash = unitHash
				}

				if needDropInUpdate {
					if app.SystemdDropIn == "" {
						fmt.Println("Removing systemd drop-in...")
						if err := systemd.RemoveUserDropIn(client, appName); err != nil {
							return err
						}
					} else {
						fmt.Println("Installing systemd drop-in...")
						if err := systemd.InstallUserDropIn(client, unitCfg, app.SystemdDropIn); err != nil {
							return err
						}
					}
				}

				// Restart active slot if deployed. This is the one restart with no
				// blue/green protection, so health-check it and report loudly.
				if app.ActiveSlot != "" {
					unitName := fmt.Sprintf("%s@%s.service", appName, app.ActiveSlot)
					fmt.Printf("Restarting %s...\n", unitName)
					if _, err := client.Run(fmt.Sprintf("systemctl restart %s", unitName)); err != nil {
						healthCheckErr = fmt.Errorf("restarting %s: %w", unitName, err)
					} else {
						port := app.Slots[app.ActiveSlot].Port
						timeout := time.Duration(app.HealthCheckTimeout) * time.Second
						fmt.Printf("Waiting for health check (http://127.0.0.1:%d%s)...\n", port, app.HealthCheckPath)
						healthCheckErr = health.WaitForHealthy(client, port, app.HealthCheckPath, timeout)
					}
				}
			}

			// Write updated state. The settings were applied even if the restart
			// or health check failed, so verna.json must reflect them.
			if err := stateLock.WriteState(defaultRootDir, state, newStateMetadata()); err != nil {
				return fmt.Errorf("writing server state: %w", err)
			}

			if setupErr != nil {
				fmt.Fprintf(os.Stderr, "\nERROR: the setup script failed: %v\n", setupErr)
				fmt.Fprintf(os.Stderr, "The script setting was saved; it will be retried on the next deploy, or run it manually with `verna app setup run`.\n")
			}
			if healthCheckErr != nil {
				fmt.Fprintf(os.Stderr, "\nERROR: the active slot (%s) is not healthy after the restart: %v\n", app.ActiveSlot, healthCheckErr)
				fmt.Fprintf(os.Stderr, "The app may be DOWN. Fix the setting with `verna app config set`, or deploy a known-good release with `verna app deploy`. Check `verna app logs` for details.\n")
				return fmt.Errorf("settings were saved, but the active slot failed its health check")
			}
			if setupErr != nil {
				return fmt.Errorf("settings were saved, but the setup script failed")
			}

			fmt.Println("Settings updated.")
			return nil
		},
	}

	cmd.Flags().StringArrayVar(&domains, "domain", nil, "domain name for the app (repeatable, replaces all existing domains)")
	cmd.Flags().StringVar(&execPath, "exec-path", "", "relative path to executable in artifact directory")
	cmd.Flags().StringVar(&healthCheckPath, "health-check-path", "", "health check endpoint path")
	cmd.Flags().IntVar(&healthCheckTimeout, "health-check-timeout", 0, "health check timeout in seconds")
	cmd.Flags().IntVar(&releaseRetention, "release-retention", 0, "number of releases to retain")
	cmd.Flags().StringArrayVar(&execArgs, "exec-arg", nil, "argument to append to the executable in ExecStart (repeatable, replaces all existing args)")
	cmd.Flags().StringVar(&memoryMax, "memory-max", "", "systemd MemoryMax= value (e.g. 512M, 80%); empty string removes the limit")
	cmd.Flags().StringVar(&cpuQuota, "cpu-quota", "", "systemd CPUQuota= value (e.g. 150%); empty string removes the limit")
	cmd.Flags().StringVar(&systemdDropInPath, "systemd-dropin-path", "", "local path to a systemd drop-in file extending the app's unit; empty string removes the drop-in")
	cmd.Flags().StringVar(&setupScriptPath, "setup-script-path", "", "local path to a host provisioning script run as root on the server; empty string removes the script")

	return markAudited(cmd, "app.config.set")
}

// displayValue renders a possibly-empty setting value for output.
func displayValue(v string) string {
	if v == "" {
		return "(unset)"
	}
	return v
}
