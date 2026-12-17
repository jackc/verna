package main

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/jackc/verna/internal/caddy"
	"github.com/jackc/verna/internal/server"
	"github.com/jackc/verna/internal/systemd"
	"github.com/spf13/cobra"
)

func newConfigSetCmd() *cobra.Command {
	var (
		domains            []string
		askPath            string
		execPath           string
		healthCheckPath    string
		healthCheckTimeout int
		releaseRetention   int
		execArgs           []string
		deployHook         string
		deployHookUser     string
		deployHookArgs     []string
		memoryMax          string
		cpuQuota           string
		systemdDropInPath  string
		setupScriptPath    string
	)

	cmd := &cobra.Command{
		Use:   "set",
		Short: "Update application settings",
		Long:  "Updates app configuration in verna.json. Changes to --domain or --on-demand-tls-ask update the Caddy route. Changes to --exec-path, --exec-arg, --memory-max, --cpu-quota, or --systemd-dropin-path regenerate the systemd unit configuration and restart the active slot. Setting --setup-script-path runs the script immediately as root on the server. --deploy-hook replaces the command and arguments for future deploys without running it or restarting the app. --deploy-hook-user selects an existing OS account for the hook only.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			appName, err := requireApp()
			if err != nil {
				return err
			}

			// Check that at least one flag was provided.
			flags := cmd.Flags()
			if len(changedConfigFields(cmd)) == 0 {
				return fmt.Errorf("no settings to update (use --%s)", strings.Join(configFields, ", --"))
			}

			if err := validateDeployHook(deployHook, deployHookArgs); err != nil {
				return err
			}
			if err := caddy.ValidateAskPath(askPath); err != nil {
				return err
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
			previousRoute := caddy.StateRoute(defaultRootDir, appName, app)
			needCaddyUpdate := false
			needSystemdUpdate := false
			needDropInUpdate := false

			removeHookUnit := false
			if flags.Changed("deploy-hook") || flags.Changed("deploy-hook-user") {
				if !flags.Changed("deploy-hook") {
					deployHook, deployHookArgs = app.DeployHook, app.DeployHookArgs
				}
				if !flags.Changed("deploy-hook-user") && deployHook != "" {
					deployHookUser = app.DeployHookUser
				}
				if deployHook == "" && deployHookUser != "" {
					return fmt.Errorf("--deploy-hook-user requires a configured deploy hook")
				}
				if err := systemd.CheckDeployHookUser(client, deployHookUser); err != nil {
					return err
				}
				other := appName + systemd.DeployHookSuffix
				if deployHook != "" && state.Apps[other] != nil {
					return fmt.Errorf("deploy hook unit conflicts with app %q", other)
				}
				removeHookUnit = app.DeployHook != "" && (app.DeployHook != deployHook ||
					app.DeployHookUser != deployHookUser || !slices.Equal(app.DeployHookArgs, deployHookArgs))
				if app.DeployHook == "" && deployHook == "" && state.Apps[other] == nil {
					// Retry cleanup if a previous clear committed but lost its SSH session.
					removeHookUnit, err = systemd.DeployHookInstalled(client, appName)
					if err != nil {
						return err
					}
				}
				if removeHookUnit {
					if err := systemd.CheckDeployHookIdle(client, appName); err != nil {
						return err
					}
				}
				app.DeployHook, app.DeployHookArgs = deployHook, deployHookArgs
				app.DeployHookUser = deployHookUser
				fmt.Printf("  Deploy hook: %s\n", displayValue(deployHook))
				fmt.Printf("  Deploy hook user: %s\n", displayValue(app.EffectiveDeployHookUser()))
			}

			if flags.Changed("on-demand-tls-ask") {
				if askPath != "" {
					if err := caddy.CheckAppExclusivity(state, appName, true); err != nil {
						return err
					}
					if app.OnDemandTLSAsk == "" {
						if err := caddy.CheckOnDemandSupport(client); err != nil {
							return err
						}
					}
				}
				app.OnDemandTLSAsk = askPath
				needCaddyUpdate = true
				fmt.Printf("  On-demand TLS ask: %s\n", displayValue(askPath))
			}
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

			// Caddy goes first for mixed changes. A failed probe or route
			// update must not run a root script or install/restart a unit.
			// A later install or state write error restores the old route.
			var setupErr, healthCheckErr error
			applyAndSave := func() error {
				// Run the setup script immediately if one was set. The run hash is
				// stamped only on success; on failure the setting is still saved
				// (below), and the missing stamp means the next deploy retries.
				if flags.Changed("setup-script-path") && app.SetupScript != "" {
					fmt.Println("Running setup script...")
					setupErr = server.RunSetupScript(client, defaultRootDir, appName, app.SetupScript, os.Stdout, os.Stderr)
					if setupErr == nil {
						app.SetupScriptRunHash = server.SetupScriptHash(app.SetupScript)
					}
				}

				// Regenerate systemd configuration if exec path, exec args,
				// resource limits, or the user drop-in changed. A failed
				// verification aborts before anything is installed or saved.
				if needSystemdUpdate || needDropInUpdate {
					unitCfg := systemd.AppUnitConfig(defaultRootDir, appName, app)

					if needSystemdUpdate {
						fmt.Println("Regenerating systemd unit...")
						unitHash, err := systemd.InstallTemplateUnit(client, unitCfg, app.SystemdDropIn)
						if err != nil {
							return err
						}
						app.UnitContentHash = unitHash
						if flags.Changed("memory-max") || flags.Changed("cpu-quota") {
							if err := systemd.RefreshJobServices(client, unitCfg, app.Timers); err != nil {
								return fmt.Errorf("updating scheduled jobs: %w", err)
							}
						}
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

					if app.ActiveSlot != "" {
						healthCheckErr = restartActiveSlot(client, appName, app)
					}
				}

				// Setup and restart failures are reported after saving the
				// settings that were installed, so retries use the new state.
				if err := stateLock.WriteState(defaultRootDir, state, newStateMetadata()); err != nil {
					return fmt.Errorf("writing server state: %w", err)
				}
				return nil
			}
			if needCaddyUpdate {
				fmt.Println("Updating Caddy route...")
				target := caddy.StateRoute(defaultRootDir, appName, app)
				if err := caddy.CommitAppSwitch(client, state, target, previousRoute, applyAndSave, func() error { return nil }); err != nil {
					return err
				}
			} else if err := applyAndSave(); err != nil {
				return err
			}

			// Retire the previous command only after the settings commit. A
			// cleanup failure must not roll Caddy back to pre-commit state.
			var cleanupErr error
			if removeHookUnit {
				if err := systemd.RemoveDeployHook(client, appName); err != nil {
					cleanupErr = fmt.Errorf("settings were saved, but deploy hook cleanup failed: %w", err)
				}
			}
			if setupErr != nil {
				fmt.Fprintf(os.Stderr, "\nERROR: the setup script failed: %v\n", setupErr)
				fmt.Fprintf(os.Stderr, "The script setting was saved; it will be retried on the next deploy, or run it manually with `verna app setup run`.\n")
			}
			if healthCheckErr != nil {
				fmt.Fprintf(os.Stderr, "\nERROR: the active slot (%s) is not healthy after the restart: %v\n", app.ActiveSlot, healthCheckErr)
				fmt.Fprintf(os.Stderr, "The app may be DOWN. Fix the setting with `verna app config set`, or deploy a known-good release with `verna app deploy`. Check `verna app logs` for details.\n")
				return errors.Join(fmt.Errorf("settings were saved, but the active slot failed its health check"), cleanupErr)
			}
			if setupErr != nil {
				return errors.Join(fmt.Errorf("settings were saved, but the setup script failed"), cleanupErr)
			}
			if cleanupErr != nil {
				return cleanupErr
			}

			fmt.Println("Settings updated.")
			return nil
		},
	}

	cmd.Flags().StringVar(&askPath, "on-demand-tls-ask", "", "private permission path for on-demand TLS (empty disables it)")
	cmd.Flags().StringArrayVar(&domains, "domain", nil, "domain name for the app (repeatable, replaces all existing domains)")
	cmd.Flags().StringVar(&execPath, "exec-path", "", "relative path to executable in artifact directory")
	cmd.Flags().StringVar(&healthCheckPath, "health-check-path", "", "health check endpoint path")
	cmd.Flags().IntVar(&healthCheckTimeout, "health-check-timeout", 0, "health check timeout in seconds")
	cmd.Flags().IntVar(&releaseRetention, "release-retention", 0, "number of releases to retain")
	cmd.Flags().StringArrayVar(&execArgs, "exec-arg", nil, "argument to append to the executable in ExecStart (repeatable, replaces all existing args)")
	cmd.Flags().StringVar(&deployHook, "deploy-hook", "", "release-relative executable to run before starting each deployment (empty removes it)")
	cmd.Flags().StringVar(&deployHookUser, "deploy-hook-user", "", "existing OS account for the deploy hook (empty restores the app user)")
	cmd.Flags().StringArrayVar(&deployHookArgs, "deploy-hook-arg", nil, "literal argument for --deploy-hook (repeatable, replaces all arguments)")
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

func validateDeployHook(path string, args []string) error {
	if path == "" {
		if len(args) != 0 {
			return fmt.Errorf("--deploy-hook-arg requires a non-empty --deploy-hook")
		}
		return nil
	}
	if err := systemd.ValidateReleaseCommand(path, args); err != nil {
		return fmt.Errorf("invalid --deploy-hook: %w", err)
	}
	return nil
}

var configFields = []string{
	"domain", "on-demand-tls-ask", "exec-path", "health-check-path", "health-check-timeout",
	"release-retention", "exec-arg", "deploy-hook", "deploy-hook-user", "deploy-hook-arg", "memory-max", "cpu-quota",
	"systemd-dropin-path", "setup-script-path",
}

// Use the same allowlist for the no-op check and the audit field names.
func changedConfigFields(cmd *cobra.Command) []string {
	var changed []string
	for _, name := range configFields {
		if cmd.Flags().Changed(name) {
			changed = append(changed, name)
		}
	}
	slices.Sort(changed)
	return changed
}
