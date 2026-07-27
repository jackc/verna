package main

import (
	"bufio"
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

func newServerInstallCaddyCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "install-caddy",
		Short: "Install Caddy on the server",
		Long:  "Downloads the latest Caddy release from GitHub, installs it, creates a systemd unit, and verifies the admin API is responding.",
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := connectToServer()
			if err != nil {
				return err
			}
			defer client.Close()

			// Detect server architecture.
			fmt.Print("Detecting server architecture... ")
			archOutput, err := client.Run("uname -m")
			if err != nil {
				return fmt.Errorf("detecting architecture: %w", err)
			}
			archRaw := strings.TrimSpace(archOutput)
			var arch string
			switch archRaw {
			case "x86_64":
				arch = "amd64"
			case "aarch64":
				arch = "arm64"
			default:
				return fmt.Errorf("unsupported architecture: %s", archRaw)
			}
			fmt.Println(arch)

			// Get latest Caddy version from GitHub.
			fmt.Print("Fetching latest Caddy version... ")
			versionOutput, err := client.Run(`curl -sI https://github.com/caddyserver/caddy/releases/latest | grep -i ^location: | sed 's/.*tag\///' | tr -d '\r\n'`)
			if err != nil {
				return fmt.Errorf("fetching latest caddy version: %w", err)
			}
			version := strings.TrimSpace(versionOutput)
			if version == "" || !strings.HasPrefix(version, "v") {
				return fmt.Errorf("could not determine latest Caddy version (got %q)", version)
			}
			fmt.Println(version)

			// Download Caddy.
			versionNum := strings.TrimPrefix(version, "v")
			url := fmt.Sprintf("https://github.com/caddyserver/caddy/releases/download/%s/caddy_%s_linux_%s.tar.gz", version, versionNum, arch)
			fmt.Printf("Downloading caddy %s for linux/%s...\n", version, arch)
			if _, err := client.Run(fmt.Sprintf("curl -sfL -o /tmp/caddy.tar.gz %q", url)); err != nil {
				return fmt.Errorf("downloading caddy: %w", err)
			}

			// Extract and install.
			fmt.Println("Installing caddy to /usr/local/bin/caddy...")
			if _, err := client.Run("tar -xzf /tmp/caddy.tar.gz -C /tmp caddy"); err != nil {
				return fmt.Errorf("extracting caddy: %w", err)
			}
			if _, err := client.Run("mv /tmp/caddy /usr/local/bin/caddy"); err != nil {
				return fmt.Errorf("installing caddy binary: %w", err)
			}
			if _, err := client.Run("chmod +x /usr/local/bin/caddy"); err != nil {
				return fmt.Errorf("setting caddy permissions: %w", err)
			}
			if _, err := client.Run("rm -f /tmp/caddy.tar.gz"); err != nil {
				return fmt.Errorf("cleaning up tarball: %w", err)
			}

			// Create caddy system user.
			fmt.Println("Creating caddy system user...")
			// useradd returns exit code 9 if user already exists, which is fine.
			if _, err := client.Run("id caddy >/dev/null 2>&1 || useradd --system --home /var/lib/caddy --shell /usr/sbin/nologin caddy"); err != nil {
				return fmt.Errorf("creating caddy user: %w", err)
			}
			if _, err := client.Run("mkdir -p /var/lib/caddy && chown caddy:caddy /var/lib/caddy"); err != nil {
				return fmt.Errorf("setting up caddy home directory: %w", err)
			}

			// Create systemd unit.
			fmt.Println("Creating systemd unit...")
			unit := `[Unit]
Description=Caddy
After=network.target network-online.target
Requires=network-online.target

[Service]
Type=notify
User=caddy
Group=caddy
ExecStart=/usr/local/bin/caddy run --resume
ExecReload=/usr/local/bin/caddy reload
TimeoutStopSec=5s
LimitNOFILE=1048576
LimitNPROC=512
PrivateTmp=true
ProtectSystem=full
AmbientCapabilities=CAP_NET_BIND_SERVICE

[Install]
WantedBy=multi-user.target
`
			writeUnitCmd := `cat <<'UNIT_EOF' | tee /etc/systemd/system/caddy.service > /dev/null
` + unit + `UNIT_EOF`
			if _, err := client.Run(writeUnitCmd); err != nil {
				return fmt.Errorf("writing systemd unit: %w", err)
			}

			// Enable and start.
			fmt.Println("Enabling and starting caddy...")
			if _, err := client.Run("systemctl daemon-reload"); err != nil {
				return fmt.Errorf("reloading systemd: %w", err)
			}
			if _, err := client.Run("systemctl enable caddy"); err != nil {
				return fmt.Errorf("enabling caddy: %w", err)
			}
			if _, err := client.Run("systemctl restart caddy"); err != nil {
				return fmt.Errorf("starting caddy: %w", err)
			}

			// Verify admin API is responding.
			fmt.Print("Waiting for Caddy admin API... ")
			var pingErr error
			for i := 0; i < 5; i++ {
				if pingErr = caddy.PingAdminAPI(client); pingErr == nil {
					break
				}
				time.Sleep(1 * time.Second)
			}
			if pingErr != nil {
				return fmt.Errorf("caddy admin API not responding on localhost:2019 after 5 seconds")
			}
			fmt.Println("ok")

			fmt.Printf("\nCaddy %s installed and running (admin API responding on localhost:2019)\n", version)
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
	return cmd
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
		if state != nil && state.Desired != nil && state.Desired.PackageAutomaticUpdates {
			if !status.Package.SchedulerEnabled {
				problems = append(problems, "periodic unattended upgrades are not enabled")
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
	fmt.Printf("  Auto updates:  scheduler=%s, caddy-origin=%s\n", yesNo(status.Package.SchedulerEnabled), yesNo(status.Package.OriginAllowed))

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
