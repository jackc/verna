package deploy

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jackc/verna/internal/caddy"
	"github.com/jackc/verna/internal/health"
	"github.com/jackc/verna/internal/server"
	"github.com/jackc/verna/internal/ssh"
	"github.com/jackc/verna/internal/systemd"
)

type DeployConfig struct {
	Client              *ssh.Client
	RootDir             string
	AppName             string
	State               *server.ServerState
	TarballReader       io.Reader
	ReleaseID           string
	CaddyHandleTemplate string // validated caddy handle template content
	Meta                server.StateMetadata
	StateLock           *server.StateLock
}

type DeployResult struct {
	Release  string
	Slot     string
	PrevSlot string
	Port     int
}

func Deploy(cfg DeployConfig) (*DeployResult, error) {
	if cfg.StateLock == nil {
		return nil, fmt.Errorf("server state lock is required for deploy")
	}
	app := cfg.State.Apps[cfg.AppName]

	// Step 1: Determine target slot.
	activeSlot := app.ActiveSlot
	var targetSlot string
	if activeSlot == "" || activeSlot == "green" {
		targetSlot = "blue"
	} else {
		targetSlot = "green"
	}
	targetPort := app.Slots[targetSlot].Port

	appDir := fmt.Sprintf("%s/apps/%s", cfg.RootDir, cfg.AppName)
	releaseDir := fmt.Sprintf("%s/releases/%s", appDir, cfg.ReleaseID)
	slotLink := fmt.Sprintf("%s/slots/%s", appDir, targetSlot)
	unitName := fmt.Sprintf("%s@%s.service", cfg.AppName, targetSlot)

	// Step 2: Upload artifact.
	fmt.Println("  Uploading artifact...")
	tmpTarball := fmt.Sprintf("/tmp/verna-%s-%s.tar.gz", cfg.AppName, cfg.ReleaseID)
	if err := cfg.Client.Upload(cfg.TarballReader, tmpTarball); err != nil {
		return nil, fmt.Errorf("uploading artifact: %w", err)
	}

	// Step 3: Unpack to release directory.
	fmt.Printf("  Unpacking to releases/%s...\n", cfg.ReleaseID)
	if _, err := cfg.Client.Run(fmt.Sprintf("mkdir -p %s && tar -xzf %s -C %s && rm -f %s", releaseDir, tmpTarball, releaseDir, tmpTarball)); err != nil {
		return nil, fmt.Errorf("unpacking artifact: %w", err)
	}

	// Step 4: Validate executable exists and is executable.
	execPath := fmt.Sprintf("%s/%s", releaseDir, app.ExecPath)
	if _, err := cfg.Client.Run(fmt.Sprintf("test -f %s && test -x %s", execPath, execPath)); err != nil {
		cfg.Client.Run(fmt.Sprintf("rm -rf %s", releaseDir))
		return nil, fmt.Errorf("executable %s not found or not executable in release", app.ExecPath)
	}

	// Step 5: Set ownership.
	if _, err := cfg.Client.Run(fmt.Sprintf("chown -R %s:%s %s", app.User, app.Group, releaseDir)); err != nil {
		return nil, fmt.Errorf("setting release ownership: %w", err)
	}

	// Step 6: Update slot symlink.
	fmt.Printf("  Updating slot %s -> %s\n", targetSlot, cfg.ReleaseID)
	if _, err := cfg.Client.Run(fmt.Sprintf("ln -sfn %s %s", releaseDir, slotLink)); err != nil {
		return nil, fmt.Errorf("updating slot symlink: %w", err)
	}

	// Step 7: Write caddy handle template to .verna/.
	fmt.Println("  Writing caddy handle template...")
	if err := server.WriteCaddyHandleTemplate(cfg.Client, cfg.RootDir, cfg.AppName, targetSlot, cfg.CaddyHandleTemplate); err != nil {
		return nil, fmt.Errorf("writing caddy handle template: %w", err)
	}

	// Step 8: Write runtime.env.
	fmt.Println("  Writing runtime.env...")
	if err := server.WriteRuntimeEnv(cfg.Client, cfg.RootDir, cfg.AppName, targetSlot, targetPort, app.Env); err != nil {
		return nil, fmt.Errorf("writing runtime.env: %w", err)
	}

	// Step 9: Reconcile the systemd unit. The unit file is derived state: if
	// the current verna template renders differently from what was last
	// written (the template changed in a newer verna release, or the app
	// predates hash stamping), rewrite it now. The new unit first takes effect
	// on the target (inactive) slot's restart below, so template upgrades are
	// health-check-gated exactly like release upgrades — on failure the old
	// slot keeps serving under the old settings.
	unitCfg := systemd.UnitConfig{
		AppName:   cfg.AppName,
		User:      app.User,
		Group:     app.Group,
		RootDir:   cfg.RootDir,
		ExecPath:  app.ExecPath,
		ExecArgs:  app.ExecArgs,
		MemoryMax: app.MemoryMax,
		CPUQuota:  app.CPUQuota,
	}
	renderedHash, err := systemd.TemplateUnitHash(unitCfg)
	if err != nil {
		return nil, fmt.Errorf("generating systemd unit: %w", err)
	}
	if renderedHash != app.UnitContentHash {
		fmt.Println("  Updating systemd unit...")
		unitHash, err := systemd.InstallTemplateUnit(cfg.Client, unitCfg, app.SystemdDropIn)
		if err != nil {
			return nil, fmt.Errorf("updating systemd unit: %w", err)
		}
		app.UnitContentHash = unitHash
	}

	// Step 10: Run the app setup script if its content changed since the last
	// successful run (or an earlier run failed and was never stamped). Runs as
	// root on the host, before the target slot's restart, so a failing script
	// aborts the deploy while the old slot is still serving. The stamp is
	// persisted immediately: the script is idempotent by contract, but system
	// provisioning is expensive enough that a later deploy failure shouldn't
	// force a re-run.
	if app.SetupScriptPending() {
		fmt.Println("  Running setup script...")
		if err := server.RunSetupScript(cfg.Client, cfg.RootDir, cfg.AppName, app.SetupScript, os.Stdout, os.Stderr); err != nil {
			return nil, fmt.Errorf("setup script failed, deploy aborted: %w", err)
		}
		app.SetupScriptRunHash = server.SetupScriptHash(app.SetupScript)
		if err := cfg.StateLock.WriteState(cfg.RootDir, cfg.State, cfg.Meta); err != nil {
			fmt.Printf("  Warning: failed to write state after setup script: %v\n", err)
		}
	}

	// Step 11: Enable and restart systemd unit.
	fmt.Printf("  Starting %s...\n", unitName)
	if _, err := cfg.Client.Run(fmt.Sprintf("systemctl enable %s", unitName)); err != nil {
		return nil, fmt.Errorf("enabling %s: %w", unitName, err)
	}
	if _, err := cfg.Client.Run(fmt.Sprintf("systemctl restart %s", unitName)); err != nil {
		return nil, fmt.Errorf("restarting %s: %w", unitName, err)
	}

	// Step 12: Health check.
	healthTimeout := time.Duration(app.HealthCheckTimeout) * time.Second
	fmt.Printf("  Waiting for health check (http://127.0.0.1:%d%s)...\n", targetPort, app.HealthCheckPath)
	if err := health.WaitForHealthy(cfg.Client, targetPort, app.HealthCheckPath, healthTimeout); err != nil {
		// Stop the failed slot — old slot remains untouched.
		cfg.Client.Run(fmt.Sprintf("systemctl stop %s", unitName))
		return nil, fmt.Errorf("health check failed, deploy aborted: %w", err)
	}
	fmt.Println("  Health check passed")

	// Step 13: Switch the Caddy route and durably record the new traffic
	// state. The old slot remains running until both operations succeed.
	fmt.Printf("  Switching traffic to %s (port %d)...\n", targetSlot, targetPort)
	routeCfg := caddy.RouteConfig{
		AppName:             cfg.AppName,
		CaddyServer:         app.CaddyServer,
		Domains:             app.Domains,
		Port:                targetPort,
		CaddyHandleTemplate: cfg.CaddyHandleTemplate,
		SlotDir:             fmt.Sprintf("%s/slots/%s", appDir, targetSlot),
	}
	previousSlot := activeSlot
	if previousSlot == "" {
		previousSlot = "blue"
	}
	previousRouteCfg := caddy.RouteConfig{
		AppName:             cfg.AppName,
		CaddyServer:         app.CaddyServer,
		Domains:             app.Domains,
		Port:                app.Slots[previousSlot].Port,
		CaddyHandleTemplate: app.EffectiveCaddyHandleTemplate(previousSlot),
		SlotDir:             fmt.Sprintf("%s/slots/%s", appDir, previousSlot),
	}
	if activeSlot == "" {
		previousRouteCfg.CaddyHandleTemplate = caddy.DefaultHandleTemplate
	}

	previousTargetState := app.Slots[targetSlot]
	previousLastModifiedBy := cfg.State.LastModifiedBy
	persist := func() error {
		slot := app.Slots[targetSlot]
		slot.Release = cfg.ReleaseID
		slot.DeployedAt = time.Now().UTC().Format(time.RFC3339)
		slot.CaddyHandleTemplate = cfg.CaddyHandleTemplate
		app.Slots[targetSlot] = slot
		app.ActiveSlot = targetSlot
		if err := cfg.StateLock.WriteState(cfg.RootDir, cfg.State, cfg.Meta); err != nil {
			app.Slots[targetSlot] = previousTargetState
			app.ActiveSlot = activeSlot
			cfg.State.LastModifiedBy = previousLastModifiedBy
			return err
		}
		return nil
	}
	cleanupTarget := func() error {
		var cleanupErrors []error
		if _, err := cfg.Client.Run(fmt.Sprintf("systemctl stop %s", unitName)); err != nil {
			cleanupErrors = append(cleanupErrors, err)
		}
		if _, err := cfg.Client.Run(fmt.Sprintf("systemctl disable %s", unitName)); err != nil {
			cleanupErrors = append(cleanupErrors, err)
		}
		return errors.Join(cleanupErrors...)
	}
	if err := caddy.CommitRouteSwitch(
		routeCfg,
		previousRouteCfg,
		func(route caddy.RouteConfig) error {
			return caddy.UpdateAppRoute(cfg.Client, route)
		},
		persist,
		cleanupTarget,
	); err != nil {
		return nil, err
	}

	// Step 14: Stop and disable old slot (skip on first deploy). Traffic and
	// its authoritative state are already committed at this point.
	if activeSlot != "" {
		oldUnit := fmt.Sprintf("%s@%s.service", cfg.AppName, activeSlot)
		fmt.Printf("  Stopping %s...\n", oldUnit)
		if _, err := cfg.Client.Run(fmt.Sprintf("systemctl stop %s", oldUnit)); err != nil {
			fmt.Printf("  Warning: failed to stop old slot %s: %v\n", oldUnit, err)
		}
		if _, err := cfg.Client.Run(fmt.Sprintf("systemctl disable %s", oldUnit)); err != nil {
			fmt.Printf("  Warning: failed to disable old slot %s: %v\n", oldUnit, err)
		}
	}

	// Step 15: Prune old releases.
	pruned, err := pruneReleases(cfg.Client, cfg.RootDir, cfg.AppName, app)
	if err != nil {
		fmt.Printf("  Warning: prune failed: %v\n", err)
	} else if pruned > 0 {
		fmt.Printf("  Pruned %d old release(s)\n", pruned)
	}

	return &DeployResult{
		Release:  cfg.ReleaseID,
		Slot:     targetSlot,
		PrevSlot: activeSlot,
		Port:     targetPort,
	}, nil
}

// pruneReleases removes old releases beyond the retention limit, preserving any in use by a slot.
func pruneReleases(client *ssh.Client, rootDir, appName string, app *server.AppState) (int, error) {
	releasesDir := fmt.Sprintf("%s/apps/%s/releases", rootDir, appName)
	output, err := client.Run(fmt.Sprintf("ls -1 %s", releasesDir))
	if err != nil {
		return 0, fmt.Errorf("listing releases: %w", err)
	}

	output = strings.TrimSpace(output)
	if output == "" {
		return 0, nil
	}
	releases := strings.Split(output, "\n")

	if len(releases) <= app.ReleaseRetention {
		return 0, nil
	}

	// Determine which releases are in use.
	inUse := make(map[string]bool)
	for _, slot := range app.Slots {
		if slot.Release != "" {
			inUse[slot.Release] = true
		}
	}

	toRemove := selectReleasesToPrune(releases, app.ReleaseRetention, inUse)
	for _, rel := range toRemove {
		if _, err := client.Run(fmt.Sprintf("rm -rf %s/%s", releasesDir, rel)); err != nil {
			return len(toRemove), fmt.Errorf("removing release %s: %w", rel, err)
		}
	}
	return len(toRemove), nil
}

// selectReleasesToPrune returns the releases that should be removed based on retention and in-use status.
func selectReleasesToPrune(releases []string, retention int, inUse map[string]bool) []string {
	if len(releases) <= retention {
		return nil
	}

	sort.Strings(releases)

	candidates := releases[:len(releases)-retention]
	var toRemove []string
	for _, rel := range candidates {
		if !inUse[rel] {
			toRemove = append(toRemove, rel)
		}
	}
	return toRemove
}
