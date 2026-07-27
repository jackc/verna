package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/verna/internal/caddy"
	"github.com/jackc/verna/internal/server"
	"github.com/jackc/verna/internal/ssh"
	"github.com/spf13/cobra"
)

const defaultRootDir = "/var/lib/verna"

type checkResult struct {
	name    string
	ok      bool
	message string
}

// checkPrerequisites runs prerequisite checks shared by server init and server doctor.
func checkPrerequisites(client *ssh.Client) []checkResult {
	var results []checkResult

	// systemd
	if output, err := client.Run("systemctl --version"); err != nil {
		results = append(results, checkResult{"systemd", false, "systemctl not found"})
	} else {
		version := strings.SplitN(strings.TrimSpace(output), "\n", 2)[0]
		results = append(results, checkResult{"systemd", true, version})
	}

	// curl
	if _, err := client.Run("which curl"); err != nil {
		results = append(results, checkResult{"curl", false, "curl not found in PATH"})
	} else {
		results = append(results, checkResult{"curl", true, "found"})
	}

	// caddy
	if caddyErr := caddy.PingAdminAPI(client); caddyErr != nil {
		if _, pathErr := client.Run("which caddy"); pathErr != nil {
			results = append(results, checkResult{"caddy", false, "admin API not responding and caddy not found in PATH"})
		} else {
			results = append(results, checkResult{"caddy", false, "caddy found but admin API not responding on localhost:2019"})
		}
	} else {
		results = append(results, checkResult{"caddy", true, "admin API responding"})
	}

	return results
}

func printCheckResults(results []checkResult) {
	for _, r := range results {
		status := "ok"
		if !r.ok {
			status = "FAIL"
		}
		fmt.Printf("  %-15s %s  %s\n", r.name, status, r.message)
	}
}

func connectToServer() (*ssh.Client, error) {
	if flagSSHHost == "" {
		return nil, fmt.Errorf("--ssh-host is required")
	}
	return ssh.Connect(ssh.ConnectConfig{
		Host:    flagSSHHost,
		User:    flagSSHUser,
		Port:    flagSSHPort,
		KeyFile: flagSSHKeyFile,
	})
}

func newServerInitCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "init",
		Short: "Initialize verna on the server",
		Long:  "Creates the verna directory structure and an empty verna.json on the server.",
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := connectToServer()
			if err != nil {
				return err
			}
			defer client.Close()

			// Create directory structure.
			if _, err := client.Run(fmt.Sprintf("mkdir -p %s/apps", defaultRootDir)); err != nil {
				return fmt.Errorf("creating directory structure: %w", err)
			}

			// Check if verna.json already exists.
			if _, err := client.Run(fmt.Sprintf("test -f %s/verna.json", defaultRootDir)); err == nil {
				fmt.Println("Server already initialized (verna.json exists).")
				return nil
			}

			// Write empty state file.
			state := server.NewServerState()
			if err := server.WriteState(client, defaultRootDir, state, newStateMetadata()); err != nil {
				return fmt.Errorf("writing initial state: %w", err)
			}

			// Check prerequisites.
			results := checkPrerequisites(client)
			printCheckResults(results)

			fmt.Printf("Server initialized at %s\n", defaultRootDir)
			return nil
		},
	}
}

func newServerDoctorCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check server prerequisites and setup",
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := connectToServer()
			if err != nil {
				return err
			}
			defer client.Close()

			fmt.Println("Checking server prerequisites...")

			results := checkPrerequisites(client)

			// Check verna.json last.
			if _, err := client.Run(fmt.Sprintf("test -f %s/verna.json", defaultRootDir)); err != nil {
				results = append(results, checkResult{"verna.json", false, fmt.Sprintf("%s/verna.json not found (run server init)", defaultRootDir)})
			} else {
				state, readErr := server.ReadState(client, defaultRootDir)
				if readErr != nil {
					results = append(results, checkResult{"verna.json", false, readErr.Error()})
				} else {
					results = append(results, checkResult{"verna.json", true, "found"})
					results = append(results, caddyDoctorResults(client, state.Caddy)...)
				}
			}

			printCheckResults(results)

			allOk := true
			for _, r := range results {
				if !r.ok {
					allOk = false
					break
				}
			}
			if !allOk {
				return fmt.Errorf("some checks failed")
			}
			return nil
		},
	}
}

func newServerCaddyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "caddy",
		Short: "Inspect and manage the server-wide Caddy installation",
	}
	cmd.AddCommand(newServerCaddyStatusCmd())
	cmd.AddCommand(newServerCaddySyncCmd())
	cmd.AddCommand(newServerCaddyInstallCmd())
	cmd.AddCommand(newServerCaddyAdoptCmd())
	cmd.AddCommand(newServerCaddyUpgradeCmd())
	cmd.AddCommand(newServerCaddyRollbackCmd())
	return cmd
}

func newServerCaddyInstallCmd() *cobra.Command {
	var source string
	var binaryPath string

	cmd := &cobra.Command{
		Use:   "install",
		Short: "Install a Verna-managed Caddy",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if source == "" {
				return fmt.Errorf("--source is required")
			}
			if err := server.ValidateCaddySource(source); err != nil {
				return err
			}
			if source == server.CaddySourceDownloadAPI {
				return fmt.Errorf("Caddy source %q is not implemented yet", source)
			}
			if source == server.CaddySourcePackage && binaryPath != "" {
				return fmt.Errorf("--binary is valid only with --source binary")
			}
			if source == server.CaddySourceBinary && binaryPath == "" {
				return fmt.Errorf("--binary is required with --source binary")
			}

			client, err := connectToServer()
			if err != nil {
				return err
			}
			defer client.Close()

			lock, err := acquireCaddyLifecycleLock(client)
			if err != nil {
				return err
			}
			defer lock.Close()

			state, err := server.ReadState(client, defaultRootDir)
			if err != nil {
				return fmt.Errorf("server not initialized (run `verna server init` first): %w", err)
			}

			observed := caddy.InspectLifecycle(client, state.Caddy)
			if source == server.CaddySourceBinary {
				if err := caddy.ValidateCustomInstallTransition(state.Caddy, observed); err != nil {
					return err
				}
				return installCustomCaddyBinary(client, state, observed, binaryPath, "installed")
			}

			customToPackage := state.Caddy != nil &&
				state.Caddy.Management == server.CaddyManagementCustom
			resumeCustomToPackage := false
			if state.Caddy != nil &&
				state.Caddy.Management == server.CaddyManagementPackage &&
				state.Caddy.Desired != nil &&
				state.Caddy.Desired.Source == server.CaddySourcePackage {
				resumeCustomToPackage, err = caddy.PackageAlternativeTransitionRequired(client)
				if err != nil {
					return err
				}
			}
			if customToPackage || resumeCustomToPackage {
				if customToPackage &&
					(state.Caddy.Desired == nil || state.Caddy.Desired.Source != server.CaddySourceBinary) {
					return fmt.Errorf("custom-managed Caddy is not configured for uploaded binary artifacts")
				}
				if customToPackage {
					setPackageDesiredState(state)
					if err := server.WriteState(client, defaultRootDir, state, newStateMetadata()); err != nil {
						return fmt.Errorf("recording desired Caddy package transition: %w", err)
					}
				}
				fmt.Println("Updating package scaffolding before selecting the official Caddy binary...")
				if err := caddy.ReconcilePackageFoundation(client, caddy.PackageFoundationOptions{}, func(message string) {
					fmt.Println(message)
				}); err != nil {
					return err
				}
				fmt.Println("Validating and selecting the diverted official Caddy package binary...")
				return caddy.ApplyPackageAlternative(client, state, defaultRootDir, func() error {
					return verifyAndRecordPackageInstall(client, state, "selected")
				})
			}

			if err := caddy.ValidateFreshPackageInstall(state.Caddy, observed); err != nil {
				return err
			}
			preventCaddyfileServiceStart := caddy.PackageBootstrapMaskRequired(observed)

			setPackageDesiredState(state)
			if err := server.WriteState(client, defaultRootDir, state, newStateMetadata()); err != nil {
				return fmt.Errorf("recording desired Caddy package state: %w", err)
			}

			fmt.Println("Package mode enables Ubuntu's daily unattended-upgrade scheduler for configured origins and Caddy.")
			if err := caddy.ReconcilePackageFoundation(client, caddy.PackageFoundationOptions{
				PreventCaddyfileServiceStart: preventCaddyfileServiceStart,
			}, func(message string) {
				fmt.Println(message)
			}); err != nil {
				return err
			}

			return verifyAndRecordPackageInstall(client, state, "installed")
		},
	}
	cmd.Flags().StringVar(&source, "source", "", "Caddy source (package or binary)")
	cmd.Flags().StringVar(&binaryPath, "binary", "", "local custom Caddy binary")
	return cmd
}

func newServerCaddyAdoptCmd() *cobra.Command {
	var management string
	var serviceName string

	cmd := &cobra.Command{
		Use:   "adopt",
		Short: "Adopt an existing Caddy installation explicitly",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if management == "" {
				return fmt.Errorf("--management is required")
			}
			if management != server.CaddyManagementPackage && management != server.CaddyManagementCustom {
				return fmt.Errorf("Caddy management mode %q is not supported for adoption", management)
			}
			if serviceName != caddy.PackageServiceName {
				return fmt.Errorf("Verna-managed Caddy must use %s", caddy.PackageServiceName)
			}

			client, err := connectToServer()
			if err != nil {
				return err
			}
			defer client.Close()

			lock, err := acquireCaddyLifecycleLock(client)
			if err != nil {
				return err
			}
			defer lock.Close()

			state, err := server.ReadState(client, defaultRootDir)
			if err != nil {
				return fmt.Errorf("server not initialized (run `verna server init` first): %w", err)
			}
			currentManagement := server.CaddyManagementExternal
			if state.Caddy != nil && state.Caddy.Management != "" {
				currentManagement = state.Caddy.Management
			}
			if currentManagement != server.CaddyManagementExternal {
				return fmt.Errorf("Caddy is already managed as %s", currentManagement)
			}

			adoptionState := &server.CaddyState{
				Management: management,
				Service:    caddy.PackageServiceName,
			}
			observed := caddy.InspectLifecycle(client, adoptionState)
			if management == server.CaddyManagementCustom {
				if err := caddy.ValidateCustomAdoption(client, observed); err != nil {
					return err
				}
				candidate, err := caddy.StageSelectedCustomCandidate(client)
				if err != nil {
					return err
				}
				setCustomDesiredState(state, candidate)
				fmt.Println("Adopting the existing custom-on-package Caddy layout...")
				if err := caddy.ReconcilePackageFoundation(client, caddy.PackageFoundationOptions{}, func(message string) {
					fmt.Println(message)
				}); err != nil {
					cleanupErr := caddy.CleanupCustomCandidate(client, candidate)
					return errors.Join(err, cleanupErr)
				}
				applyErr := applyCustomCaddyCandidate(client, state, candidate, "adopted", false, true)
				cleanupErr := caddy.CleanupCustomCandidate(client, candidate)
				return errors.Join(applyErr, cleanupErr)
			}

			if err := caddy.VerifyPackageBinaryOwnership(client); err != nil {
				return err
			}
			if err := caddy.ValidatePackageAdoption(observed); err != nil {
				return err
			}

			setPackageDesiredState(state)
			if err := server.WriteState(client, defaultRootDir, state, newStateMetadata()); err != nil {
				return fmt.Errorf("recording adopted Caddy package state: %w", err)
			}

			fmt.Println("Adopting the official Caddy package and enabling its unattended-update policy...")
			fmt.Println("Package mode enables Ubuntu's daily unattended-upgrade scheduler for configured origins and Caddy.")
			if err := caddy.ReconcilePackageFoundation(client, caddy.PackageFoundationOptions{}, func(message string) {
				fmt.Println(message)
			}); err != nil {
				return err
			}

			return verifyAndRecordPackageInstall(client, state, "adopted")
		},
	}
	cmd.Flags().StringVar(&management, "management", "", "management mode (package or custom)")
	cmd.Flags().StringVar(&serviceName, "service", caddy.PackageServiceName, "systemd service unit")
	return cmd
}

func newServerCaddyUpgradeCmd() *cobra.Command {
	var binaryPath string
	cmd := &cobra.Command{
		Use:   "upgrade",
		Short: "Upgrade a Verna-managed package or custom Caddy",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := connectToServer()
			if err != nil {
				return err
			}
			defer client.Close()

			lock, err := acquireCaddyLifecycleLock(client)
			if err != nil {
				return err
			}
			defer lock.Close()

			state, err := server.ReadState(client, defaultRootDir)
			if err != nil {
				return fmt.Errorf("server not initialized (run `verna server init` first): %w", err)
			}
			if state.Caddy == nil || state.Caddy.Desired == nil {
				return fmt.Errorf("Caddy has no Verna-managed lifecycle state")
			}

			switch state.Caddy.Management {
			case server.CaddyManagementPackage:
				if state.Caddy.Desired.Source != server.CaddySourcePackage {
					return fmt.Errorf("package-managed Caddy is missing package desired state")
				}
				if binaryPath != "" {
					return fmt.Errorf("--binary is valid only for custom-managed Caddy")
				}
				fmt.Println("Refreshing the official repository and applying the current Caddy package candidate...")
				if err := caddy.ReconcilePackageFoundation(client, caddy.PackageFoundationOptions{}, func(message string) {
					fmt.Println(message)
				}); err != nil {
					return err
				}
				return verifyAndRecordPackageInstall(client, state, "upgraded")
			case server.CaddyManagementCustom:
				if state.Caddy.Desired.Source != server.CaddySourceBinary {
					return fmt.Errorf("custom Caddy source %q is not supported by upgrade yet", state.Caddy.Desired.Source)
				}
				if binaryPath == "" {
					return fmt.Errorf("--binary is required to upgrade a custom Caddy installed from a binary")
				}
				observed := caddy.InspectLifecycle(client, state.Caddy)
				return installCustomCaddyBinary(client, state, observed, binaryPath, "upgraded")
			case server.CaddyManagementExternal:
				return fmt.Errorf("external Caddy lifecycle cannot be upgraded by Verna")
			default:
				return server.ValidateCaddyManagement(state.Caddy.Management)
			}
		},
	}
	cmd.Flags().StringVar(&binaryPath, "binary", "", "local custom Caddy binary")
	return cmd
}

func newServerCaddyRollbackCmd() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "rollback",
		Short: "Select the previous retained custom Caddy binary",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := connectToServer()
			if err != nil {
				return err
			}
			defer client.Close()

			lock, err := acquireCaddyLifecycleLock(client)
			if err != nil {
				return err
			}
			defer lock.Close()

			state, err := server.ReadState(client, defaultRootDir)
			if err != nil {
				return fmt.Errorf("server not initialized (run `verna server init` first): %w", err)
			}
			if state.Caddy == nil || state.Caddy.Management != server.CaddyManagementCustom ||
				state.Caddy.Desired == nil || state.Caddy.Desired.Source != server.CaddySourceBinary {
				return fmt.Errorf("Caddy rollback is supported only for custom binary installations")
			}

			candidate, err := caddy.FindRollbackCandidate(client)
			if err != nil {
				return err
			}
			setCustomDesiredState(state, candidate)
			if err := server.WriteState(client, defaultRootDir, state, newStateMetadata()); err != nil {
				return fmt.Errorf("recording desired custom Caddy rollback state: %w", err)
			}

			fmt.Printf("Rolling back to retained Caddy %s (%s)...\n", candidate.Version, candidate.SHA256)
			return applyCustomCaddyCandidate(client, state, candidate, "rolled back", force, false)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "continue rollback when the retained binary cannot validate the current config")
	return cmd
}

func acquireCaddyLifecycleLock(client *ssh.Client) (*ssh.Lock, error) {
	lock, err := client.AcquireLock(caddy.CaddyLifecycleLockPath)
	if err != nil {
		return nil, fmt.Errorf("another Caddy lifecycle operation is in progress: %w", err)
	}
	return lock, nil
}

func installCustomCaddyBinary(
	client *ssh.Client,
	state *server.ServerState,
	observed caddy.LifecycleStatus,
	binaryPath string,
	action string,
) error {
	file, err := os.Open(binaryPath)
	if err != nil {
		return fmt.Errorf("opening custom Caddy binary: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("inspecting custom Caddy binary: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("custom Caddy binary %q is not a regular file", binaryPath)
	}

	fmt.Println("Uploading and inspecting the custom Caddy candidate...")
	candidate, err := caddy.StageCustomCandidate(client, file)
	if err != nil {
		return err
	}

	setCustomDesiredState(state, candidate)
	if err := server.WriteState(client, defaultRootDir, state, newStateMetadata()); err != nil {
		cleanupErr := caddy.CleanupCustomCandidate(client, candidate)
		return errors.Join(fmt.Errorf("recording desired custom Caddy state: %w", err), cleanupErr)
	}

	if err := caddy.ValidatePackageLifecycle(observed); err != nil {
		fmt.Println("Ensuring the official Caddy package scaffolding and update policy...")
		if err := caddy.ReconcilePackageFoundation(client, caddy.PackageFoundationOptions{
			PreventCaddyfileServiceStart: caddy.PackageBootstrapMaskRequired(observed),
		}, func(message string) {
			fmt.Println(message)
		}); err != nil {
			cleanupErr := caddy.CleanupCustomCandidate(client, candidate)
			return errors.Join(err, cleanupErr)
		}
	} else {
		fmt.Println("Official Caddy package scaffolding and update policy already verified.")
	}

	applyErr := applyCustomCaddyCandidate(client, state, candidate, action, false, false)
	cleanupErr := caddy.CleanupCustomCandidate(client, candidate)
	return errors.Join(applyErr, cleanupErr)
}

func setCustomDesiredState(state *server.ServerState, candidate *caddy.CustomCandidate) {
	var installed *server.CaddyInstalled
	if state.Caddy != nil {
		installed = state.Caddy.Installed
	}
	modules := make([]string, 0, len(candidate.Modules))
	for _, module := range candidate.Modules {
		if module.Package == "" {
			continue
		}
		spec := module.Package
		if module.Version != "" {
			spec += "@" + module.Version
		}
		modules = append(modules, spec)
	}
	state.Caddy = &server.CaddyState{
		Management: server.CaddyManagementCustom,
		Service:    caddy.PackageServiceName,
		Desired: &server.CaddyDesired{
			Source:                  server.CaddySourceBinary,
			CaddyVersion:            candidate.Version,
			BinarySHA256:            candidate.SHA256,
			Modules:                 modules,
			PackageAutomaticUpdates: true,
		},
		Installed: installed,
	}
}

func applyCustomCaddyCandidate(
	client *ssh.Client,
	state *server.ServerState,
	candidate *caddy.CustomCandidate,
	action string,
	forceValidation bool,
	allowExternalPrevious bool,
) error {
	return caddy.ApplyCustomCandidate(client, state, candidate, caddy.CustomApplyOptions{
		RootDir:               defaultRootDir,
		ForceValidation:       forceValidation,
		AllowExternalPrevious: allowExternalPrevious,
		Progress: func(message string) {
			fmt.Println(message)
		},
	}, func(result caddy.CustomInstallResult) error {
		meta := newStateMetadata()
		state.Caddy.Installed = &server.CaddyInstalled{
			CaddyVersion:    result.CaddyVersion,
			PackageVersion:  result.PackageVersion,
			ResolvedModules: append([]server.CaddyModule(nil), result.Modules...),
			BinarySHA256:    result.BinarySHA256,
			InstalledAt:     time.Now().UTC().Format(time.RFC3339),
			InstalledBy:     &meta,
		}
		if err := server.WriteState(client, defaultRootDir, state, meta); err != nil {
			return err
		}
		fmt.Printf("Custom Caddy %s %s and running through %s (%s).\n",
			result.CaddyVersion, action, caddy.PackageServiceName, result.BinarySHA256)
		fmt.Printf("Recovery snapshot retained at %s.\n", result.SnapshotPath)
		return nil
	})
}

func setPackageDesiredState(state *server.ServerState) {
	var installed *server.CaddyInstalled
	if state.Caddy != nil {
		installed = state.Caddy.Installed
	}
	state.Caddy = &server.CaddyState{
		Management: server.CaddyManagementPackage,
		Service:    caddy.PackageServiceName,
		Desired: &server.CaddyDesired{
			Source:                  server.CaddySourcePackage,
			CaddyVersion:            "stable",
			PackageAutomaticUpdates: true,
		},
		Installed: installed,
	}
}

func verifyAndRecordPackageInstall(client *ssh.Client, state *server.ServerState, action string) error {
	var status caddy.LifecycleStatus
	for attempt := 0; attempt < 6; attempt++ {
		status = caddy.InspectLifecycle(client, state.Caddy)
		if status.AdminAPIHealthy && status.ServiceActiveState == "active" {
			break
		}
		if attempt < 5 {
			time.Sleep(time.Second)
		}
	}
	if err := caddy.ValidatePackageAlternativeSelection(client); err != nil {
		return fmt.Errorf("Caddy package verification failed: %w", err)
	}
	if err := caddy.ValidatePackageLifecycle(status); err != nil {
		return err
	}

	meta := newStateMetadata()
	state.Caddy.Installed = &server.CaddyInstalled{
		CaddyVersion:    status.Selected.Version,
		PackageVersion:  status.Package.Version,
		ResolvedModules: append([]server.CaddyModule(nil), status.Selected.Modules...),
		BinarySHA256:    status.Selected.SHA256,
		InstalledAt:     time.Now().UTC().Format(time.RFC3339),
		InstalledBy:     &meta,
	}
	if err := server.WriteState(client, defaultRootDir, state, meta); err != nil {
		return fmt.Errorf("recording successful Caddy package installation: %w", err)
	}

	fmt.Printf("Caddy %s %s and running through %s (package %s).\n",
		status.Selected.Version, action, caddy.PackageServiceName, status.Package.Version)
	return nil
}

func newServerCaddyStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Report Caddy ownership, health, versions, modules, and drift",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := connectToServer()
			if err != nil {
				return err
			}
			defer client.Close()

			state, err := server.ReadState(client, defaultRootDir)
			if err != nil {
				return fmt.Errorf("server not initialized (run `verna server init` first): %w", err)
			}

			status := caddy.InspectLifecycle(client, state.Caddy)
			printCaddyLifecycleStatus(status)
			return nil
		},
	}
}

func newServerCaddySyncCmd() *cobra.Command {
	var dryRun bool
	var prune bool
	var yes bool

	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Reconcile Verna-owned Caddy routes with server state",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := connectToServer()
			if err != nil {
				return err
			}
			defer client.Close()

			state, err := server.ReadState(client, defaultRootDir)
			if err != nil {
				return fmt.Errorf("server not initialized (run `verna server init` first): %w", err)
			}

			options := caddy.SyncOptions{
				RootDir: defaultRootDir,
				DryRun:  dryRun,
				Prune:   prune,
			}

			// A pruning run is first planned without mutation so every stale
			// reserved route can be shown before confirmation.
			if prune && !dryRun {
				preflight := options
				preflight.DryRun = true
				plan, planErr := caddy.SyncRoutes(client, state, preflight)
				printCaddySyncPlan(plan, true)
				if planErr != nil {
					return planErr
				}
				if len(plan.Stale) > 0 && !yes {
					fmt.Printf("\nPrune %d stale %s route(s)? [y/N] ", len(plan.Stale), caddy.RouteIDPrefix)
					answer, _ := bufio.NewReader(os.Stdin).ReadString('\n')
					if strings.TrimSpace(strings.ToLower(answer)) != "y" {
						fmt.Println("Aborted.")
						return nil
					}
				}
				options.PruneRouteIDs = make([]string, 0, len(plan.Stale))
				for _, stale := range plan.Stale {
					options.PruneRouteIDs = append(options.PruneRouteIDs, stale.RouteID)
				}

				fmt.Println("\nApplying Caddy route sync...")
				applied, applyErr := caddy.SyncRoutes(client, state, options)
				if applyErr != nil {
					return applyErr
				}
				printCaddySyncSummary(applied)
				return nil
			}

			plan, syncErr := caddy.SyncRoutes(client, state, options)
			printCaddySyncPlan(plan, dryRun)
			return syncErr
		},
	}

	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "compare and classify routes without changing Caddy")
	cmd.Flags().BoolVar(&prune, "prune", false, "remove stale routes in Verna's reserved ID namespace")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip the pruning confirmation prompt")
	return cmd
}

func printCaddySyncPlan(plan caddy.SyncPlan, dryRun bool) {
	title := "Caddy route sync"
	if dryRun {
		title += " dry run"
	}
	fmt.Println(title)

	for _, item := range plan.Servers {
		switch {
		case item.BlockedReason != "":
			fmt.Printf("  BLOCKED server %s: %s\n", item.Name, item.BlockedReason)
		case item.WillCreate:
			verb := "create"
			if plan.Applied {
				verb = "created"
			}
			fmt.Printf("  %-7s server %s from recorded bootstrap\n", verb, item.Name)
		}
	}
	for _, item := range plan.Routes {
		switch item.Disposition {
		case caddy.SyncInSync:
			fmt.Printf("  ok      %s on server %s\n", item.RouteID, item.Server)
		case caddy.SyncMissing:
			verb := "create"
			if plan.Applied {
				verb = "created"
			}
			fmt.Printf("  %-7s %s on server %s (%s)\n", verb, item.RouteID, item.Server, item.Detail)
		case caddy.SyncDrifted:
			verb := "repair"
			if plan.Applied {
				verb = "repaired"
			}
			fmt.Printf("  %-7s %s on server %s (%s)\n", verb, item.RouteID, item.Server, item.Detail)
		default:
			fmt.Printf("  BLOCKED %s (%s)\n", item.RouteID, item.Detail)
		}
	}
	for _, stale := range plan.Stale {
		if plan.Prune {
			verb := "prune"
			if plan.Applied {
				verb = "pruned"
			}
			fmt.Printf("  %-7s %s from server %s\n", verb, stale.RouteID, stale.Server)
		} else {
			fmt.Printf("  keep    stale %s on server %s (use --prune to remove)\n", stale.RouteID, stale.Server)
		}
	}
	for _, blocker := range plan.Blockers {
		fmt.Printf("  BLOCKED %s\n", blocker)
	}
	if len(plan.Servers) == 0 && len(plan.Routes) == 0 && len(plan.Stale) == 0 {
		fmt.Println("  No Verna routes are declared or present.")
	}
}

func printCaddySyncSummary(plan caddy.SyncPlan) {
	repairs := 0
	for _, item := range plan.Routes {
		if item.Disposition == caddy.SyncMissing || item.Disposition == caddy.SyncDrifted {
			repairs++
		}
	}
	fmt.Printf("Caddy route sync complete: %d route repair(s), %d stale route(s) pruned.\n", repairs, len(plan.Stale))
}

func caddyDoctorResults(client *ssh.Client, state *server.CaddyState) []checkResult {
	status := caddy.InspectLifecycle(client, state)
	var results []checkResult

	if len(status.InspectionErrors) > 0 {
		results = append(results, checkResult{"caddy inspect", false, status.InspectionErrors[0]})
	} else if status.Selected == nil {
		results = append(results, checkResult{"caddy binary", false, "selected Caddy binary could not be resolved"})
	} else if status.Running != nil && status.Selected.SHA256 != "" &&
		status.Running.SHA256 != "" && status.Selected.SHA256 != status.Running.SHA256 {
		results = append(results, checkResult{"caddy binary", false, "running binary differs from selected on-disk binary"})
	} else {
		message := status.Selected.Version
		if message == "" {
			message = status.Selected.Path
		}
		results = append(results, checkResult{"caddy binary", true, message})
	}

	management := server.CaddyManagementExternal
	if state != nil && state.Management != "" {
		management = state.Management
	}
	switch management {
	case server.CaddyManagementPackage, server.CaddyManagementCustom:
		var problems []string
		if !status.Package.Installed {
			problems = append(problems, "caddy package is not installed")
		}
		if !status.Package.RepositoryConfigured {
			problems = append(problems, "stable package repository is not configured")
		}
		if status.Package.CaddyfileServiceEnabled {
			problems = append(problems, "caddy.service is still enabled")
		}
		if status.Package.CaddyfileServiceActive {
			problems = append(problems, "caddy.service is still active")
		}
		if state != nil && state.Desired != nil && state.Desired.PackageAutomaticUpdates {
			if !status.Package.UnattendedUpgradesInstalled {
				problems = append(problems, "unattended-upgrades is not installed")
			}
			if !status.Package.SchedulerEnabled {
				problems = append(problems, "periodic unattended upgrades are not enabled")
			}
			if !status.Package.TimersEnabled {
				problems = append(problems, "apt periodic timers are not enabled")
			}
			if !status.Package.OriginAllowed {
				problems = append(problems, "Caddy package origin is not allowed for unattended upgrades")
			}
		}
		if len(problems) > 0 {
			results = append(results, checkResult{"caddy package", false, strings.Join(problems, "; ")})
		} else {
			results = append(results, checkResult{"caddy package", true, "repository and local update policy configured"})
		}
	default:
		results = append(results, checkResult{"caddy package", true, "external lifecycle; package policy is not managed by Verna"})
	}
	return results
}

func printCaddyLifecycleStatus(status caddy.LifecycleStatus) {
	valueOr := func(value, fallback string) string {
		if value == "" {
			return fallback
		}
		return value
	}

	fmt.Println("Caddy lifecycle status")
	fmt.Printf("  Management:    %s\n", valueOr(status.Management, server.CaddyManagementExternal))
	fmt.Printf("  Source:        %s\n", valueOr(status.Source, "not configured"))
	fmt.Printf("  Service:       %s\n", valueOr(status.Service, "not configured"))
	if status.ObservedService != "" && status.ObservedService != status.Service {
		fmt.Printf("  Observed unit: %s\n", status.ObservedService)
	}
	fmt.Printf("  Service state: %s\n", formatServiceState(status))
	fmt.Printf("  ExecStart:     %s\n", valueOr(status.ExecStartPath, "unavailable"))
	if status.AdminAPIHealthy {
		fmt.Println("  Admin API:     healthy (127.0.0.1:2019)")
	} else {
		fmt.Printf("  Admin API:     unavailable (%s)\n", valueOr(status.AdminAPIError, "unknown error"))
	}

	printCaddyBinaryStatus("Selected", status.Selected)
	if status.Running == nil {
		fmt.Println("  Running:       unavailable")
	} else {
		printCaddyBinaryStatus("Running", status.Running)
	}

	if status.Package.Installed {
		fmt.Printf("  Package:       %s (candidate: %s)\n", status.Package.Version, valueOr(status.Package.Candidate, "unavailable"))
	} else {
		fmt.Printf("  Package:       not installed (candidate: %s)\n", valueOr(status.Package.Candidate, "unavailable"))
	}
	fmt.Printf("  Package repo:  %s\n", yesNo(status.Package.RepositoryConfigured))
	fmt.Printf("  Package units: api=%s, caddyfile-enabled=%s, caddyfile-active=%s\n",
		valueOrEmpty(status.ServiceActiveState),
		yesNo(status.Package.CaddyfileServiceEnabled),
		yesNo(status.Package.CaddyfileServiceActive),
	)
	fmt.Printf("  Auto updates:  package=%s, scheduler=%s, timers=%s, caddy-origin=%s\n",
		yesNo(status.Package.UnattendedUpgradesInstalled),
		yesNo(status.Package.SchedulerEnabled),
		yesNo(status.Package.TimersEnabled),
		yesNo(status.Package.OriginAllowed),
	)

	if len(status.InspectionErrors) > 0 {
		fmt.Println("  Inspection limitations:")
		for _, inspectionErr := range status.InspectionErrors {
			fmt.Printf("    - %s\n", inspectionErr)
		}
	}
	if len(status.Drift) == 0 {
		fmt.Println("  Drift:         none detected")
	} else {
		fmt.Println("  Drift:")
		for _, item := range status.Drift {
			fmt.Printf("    - %s\n", item)
		}
	}
}

func printCaddyBinaryStatus(label string, binary *caddy.BinaryStatus) {
	if binary == nil {
		fmt.Printf("  %-14s unavailable\n", label+":")
		return
	}
	fmt.Printf("  %-14s %s\n", label+":", binary.Path)
	fmt.Printf("    Version:     %s\n", valueOrEmpty(binary.Version))
	fmt.Printf("    SHA-256:     %s\n", valueOrEmpty(binary.SHA256))
	if !binary.ModulesStructured {
		fmt.Printf("    Modules:     structured details unavailable")
		if binary.ModulesError != "" {
			fmt.Printf(" (%s)", binary.ModulesError)
		}
		fmt.Println()
		return
	}
	if len(binary.Modules) == 0 {
		fmt.Println("    Modules:     no non-standard modules")
		return
	}
	fmt.Println("    Modules:")
	for _, module := range binary.Modules {
		name := module.Package
		if name == "" {
			name = module.ModuleName
		}
		if module.Version != "" {
			name += "@" + module.Version
		}
		fmt.Printf("      - %s\n", name)
	}
}

func formatServiceState(status caddy.LifecycleStatus) string {
	if status.Service == "" && status.ObservedService == "" {
		return "not configured"
	}
	load := status.ServiceLoadState
	active := status.ServiceActiveState
	if load == "" && active == "" {
		return "unavailable"
	}
	return valueOrEmpty(load) + "/" + valueOrEmpty(active)
}

func valueOrEmpty(value string) string {
	if value == "" {
		return "unavailable"
	}
	return value
}

func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}
