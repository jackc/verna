package caddy

import (
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/verna/internal/server"
)

const (
	PackageServiceName = "caddy-api.service"

	caddyStableKeyURL    = "https://dl.cloudsmith.io/public/caddy/stable/gpg.key"
	caddyStableSourceURL = "https://dl.cloudsmith.io/public/caddy/stable/debian.deb.txt"

	caddyStableKeyPath    = "/usr/share/keyrings/caddy-stable-archive-keyring.gpg"
	caddyStableSourcePath = "/etc/apt/sources.list.d/caddy-stable.list"
	caddyUpdatesPath      = "/etc/apt/apt.conf.d/52verna-caddy"
)

const caddyAutomaticUpdatesConfig = `// Managed by Verna. Enables the host's configured unattended upgrades
// and adds the official Caddy stable repository as an allowed origin.
APT::Periodic::Enable "1";
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";

Unattended-Upgrade::Allowed-Origins {
        "cloudsmith/caddy/stable:any-version";
};
`

var packageStagingDirPattern = regexp.MustCompile(`^/tmp/verna-caddy-package\.[A-Za-z0-9]+$`)

type packageRemote interface {
	commandRunner
	Upload(io.Reader, string) error
}

type PackageFoundationOptions struct {
	// PreventCaddyfileServiceStart is used only for the first install on a
	// host where no Caddy installation was observed. The Debian package starts
	// caddy.service with its welcome Caddyfile by default; a runtime mask keeps
	// that bootstrap config from becoming the API service's resumed config.
	PreventCaddyfileServiceStart bool
}

// ReconcilePackageFoundation installs the official stable repository and
// package, selects the API-oriented unit, and enables unattended updates.
// Every step is idempotent so an interrupted install can be retried.
func ReconcilePackageFoundation(remote packageRemote, options PackageFoundationOptions, progress func(string)) (retErr error) {
	report := func(message string) {
		if progress != nil {
			progress(message)
		}
	}

	report("Installing package prerequisites and unattended-upgrades...")
	if _, err := remote.Run("DEBIAN_FRONTEND=noninteractive apt-get install -y debian-keyring debian-archive-keyring apt-transport-https curl gnupg unattended-upgrades"); err != nil {
		return fmt.Errorf("installing Caddy package prerequisites: %w", err)
	}

	output, err := remote.Run("mktemp -d /tmp/verna-caddy-package.XXXXXX")
	if err != nil {
		return fmt.Errorf("creating remote Caddy package staging directory: %w", err)
	}
	stagingDir := strings.TrimSpace(output)
	if !packageStagingDirPattern.MatchString(stagingDir) {
		return fmt.Errorf("remote mktemp returned unsafe Caddy package staging path %q", stagingDir)
	}
	defer func() {
		if _, cleanupErr := remote.Run("rm -r -- " + shellQuote(stagingDir)); cleanupErr != nil && retErr == nil {
			retErr = fmt.Errorf("cleaning remote Caddy package staging directory: %w", cleanupErr)
		}
	}()

	keyTextPath := stagingDir + "/caddy-stable.gpg.key"
	keyringPath := stagingDir + "/caddy-stable-archive-keyring.gpg"
	sourcePath := stagingDir + "/caddy-stable.list"

	report("Installing the official Caddy stable repository...")
	if _, err := remote.Run("curl --proto '=https' --tlsv1.2 -fsSL " +
		shellQuote(caddyStableKeyURL) + " -o " + shellQuote(keyTextPath)); err != nil {
		return fmt.Errorf("downloading Caddy repository signing key: %w", err)
	}
	if _, err := remote.Run("gpg --batch --yes --dearmor --output " +
		shellQuote(keyringPath) + " " + shellQuote(keyTextPath)); err != nil {
		return fmt.Errorf("converting Caddy repository signing key: %w", err)
	}
	if _, err := remote.Run("curl --proto '=https' --tlsv1.2 -fsSL " +
		shellQuote(caddyStableSourceURL) + " -o " + shellQuote(sourcePath)); err != nil {
		return fmt.Errorf("downloading Caddy stable repository definition: %w", err)
	}
	sourceText, err := remote.Run("cat -- " + shellQuote(sourcePath))
	if err != nil {
		return fmt.Errorf("reading staged Caddy stable repository definition: %w", err)
	}
	if err := validateCaddyStableSource(sourceText); err != nil {
		return err
	}
	if _, err := remote.Run("install -m 0644 -- " + shellQuote(keyringPath) + " " + shellQuote(caddyStableKeyPath)); err != nil {
		return fmt.Errorf("installing Caddy repository signing key: %w", err)
	}
	if _, err := remote.Run("install -m 0644 -- " + shellQuote(sourcePath) + " " + shellQuote(caddyStableSourcePath)); err != nil {
		return fmt.Errorf("installing Caddy stable repository definition: %w", err)
	}

	report("Refreshing package indexes and installing Caddy...")
	if _, err := remote.Run("apt-get update"); err != nil {
		return fmt.Errorf("refreshing package indexes: %w", err)
	}
	caddyfileServiceMasked := false
	if options.PreventCaddyfileServiceStart {
		report("Preventing the package's Caddyfile service from bootstrapping...")
		if _, err := remote.Run("systemctl mask --runtime caddy.service"); err != nil {
			return fmt.Errorf("temporarily masking Caddyfile-oriented service: %w", err)
		}
		caddyfileServiceMasked = true
		defer func() {
			if !caddyfileServiceMasked {
				return
			}
			if _, unmaskErr := remote.Run("systemctl unmask --runtime caddy.service"); unmaskErr != nil && retErr == nil {
				retErr = fmt.Errorf("removing temporary Caddyfile service mask: %w", unmaskErr)
			}
		}()
	}
	if _, err := remote.Run("DEBIAN_FRONTEND=noninteractive apt-get install -y caddy"); err != nil {
		return fmt.Errorf("installing Caddy package: %w", err)
	}
	if caddyfileServiceMasked {
		if _, err := remote.Run("systemctl unmask --runtime caddy.service"); err != nil {
			return fmt.Errorf("removing temporary Caddyfile service mask: %w", err)
		}
		caddyfileServiceMasked = false
	}

	report("Selecting caddy-api.service...")
	if _, err := remote.Run("systemctl disable --now caddy.service"); err != nil {
		return fmt.Errorf("disabling Caddyfile-oriented service: %w", err)
	}
	// Normalize deb-systemd-helper's expected-link state after disabling the
	// unit (and, on a fresh install, after the runtime mask). Its was-enabled
	// check then sees the deliberately absent systemctl link on future
	// upgrades and does not re-enable caddy.service. This is the same
	// update-state action used by the package's own postinst.
	if _, err := remote.Run("DPKG_MAINTSCRIPT_PACKAGE=caddy deb-systemd-helper update-state caddy.service >/dev/null"); err != nil {
		return fmt.Errorf("synchronizing Caddyfile-oriented package service state: %w", err)
	}
	if _, err := remote.Run("systemctl enable --now caddy-api.service"); err != nil {
		return fmt.Errorf("enabling Caddy API service: %w", err)
	}
	restartAPIService, err := packageAPIServiceRestartRequired(remote)
	if err != nil {
		return err
	}
	if restartAPIService {
		report("Restarting the Caddy API service to activate the selected package binary...")
		if _, err := remote.Run("systemctl restart caddy-api.service"); err != nil {
			return fmt.Errorf("restarting Caddy API service with the selected package binary: %w", err)
		}
	}

	report("Enabling daily unattended updates, including the Caddy origin...")
	updatesStagingPath := stagingDir + "/52verna-caddy"
	if err := remote.Upload(strings.NewReader(caddyAutomaticUpdatesConfig), updatesStagingPath); err != nil {
		return fmt.Errorf("staging Caddy unattended-upgrades policy: %w", err)
	}
	if _, err := remote.Run("install -m 0644 -- " + shellQuote(updatesStagingPath) + " " + shellQuote(caddyUpdatesPath)); err != nil {
		return fmt.Errorf("installing Caddy unattended-upgrades policy: %w", err)
	}
	if _, err := remote.Run("systemctl enable --now apt-daily.timer apt-daily-upgrade.timer"); err != nil {
		return fmt.Errorf("enabling apt periodic timers: %w", err)
	}

	aptConfig, err := remote.Run("apt-config dump")
	if err != nil {
		return fmt.Errorf("inspecting effective apt configuration: %w", err)
	}
	if !aptSchedulerEnabled(aptConfig) {
		return fmt.Errorf("effective apt configuration does not enable daily package refresh and unattended upgrades")
	}
	if !aptConfigListContains(aptConfig, "Unattended-Upgrade::Allowed-Origins", "cloudsmith/caddy/stable:any-version") {
		return fmt.Errorf("effective apt configuration does not allow the Caddy stable origin")
	}

	report("Verifying unattended-upgrades policy with a dry run...")
	if _, err := remote.Run("unattended-upgrade --dry-run --debug"); err != nil {
		return fmt.Errorf("verifying unattended Caddy update eligibility: %w", err)
	}
	return nil
}

func packageAPIServiceRestartRequired(runner commandRunner) (bool, error) {
	activeState, err := runner.Run("systemctl show --property=ActiveState --value -- caddy-api.service")
	if err != nil {
		return false, fmt.Errorf("inspecting Caddy API service state after package installation: %w", err)
	}
	if strings.TrimSpace(activeState) != "active" {
		return false, nil
	}

	pidOutput, err := runner.Run("systemctl show --property=MainPID --value -- caddy-api.service")
	if err != nil {
		return false, fmt.Errorf("inspecting Caddy API service process after package installation: %w", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(pidOutput))
	if err != nil || pid <= 0 {
		return false, fmt.Errorf("inspecting Caddy API service process after package installation: invalid MainPID %q", strings.TrimSpace(pidOutput))
	}

	selectedDigest, err := binarySHA256(runner, "/usr/bin/caddy")
	if err != nil {
		return false, fmt.Errorf("hashing selected package binary after installation: %w", err)
	}
	runningDigest, err := binarySHA256(runner, fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return false, fmt.Errorf("hashing running Caddy binary after package installation: %w", err)
	}
	return selectedDigest != runningDigest, nil
}

func binarySHA256(runner commandRunner, path string) (string, error) {
	output, err := runner.Run("sha256sum -- " + shellQuote(path))
	if err != nil {
		return "", err
	}
	fields := strings.Fields(output)
	if len(fields) == 0 || !sha256Pattern.MatchString(fields[0]) {
		return "", fmt.Errorf("sha256sum returned an invalid digest")
	}
	return fields[0], nil
}

func validateCaddyStableSource(source string) error {
	activeLines := 0
	hasBinarySource := false
	for _, line := range strings.Split(source, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		activeLines++
		switch line {
		case "deb [signed-by=/usr/share/keyrings/caddy-stable-archive-keyring.gpg] https://dl.cloudsmith.io/public/caddy/stable/deb/debian any-version main":
			hasBinarySource = true
		case "deb-src [signed-by=/usr/share/keyrings/caddy-stable-archive-keyring.gpg] https://dl.cloudsmith.io/public/caddy/stable/deb/debian any-version main":
		default:
			return fmt.Errorf("downloaded Caddy stable repository definition contains unexpected active line %q", line)
		}
	}
	if !hasBinarySource {
		return fmt.Errorf("downloaded Caddy stable repository definition has no expected binary repository")
	}
	if activeLines > 2 {
		return fmt.Errorf("downloaded Caddy stable repository definition contains unexpected active entries")
	}
	return nil
}

func aptSchedulerEnabled(output string) bool {
	return aptPeriodicValueEnabled(output, "APT::Periodic::Enable", true) &&
		aptPeriodicValueEnabled(output, "APT::Periodic::Update-Package-Lists", false) &&
		aptPeriodicValueEnabled(output, "APT::Periodic::Unattended-Upgrade", false)
}

func aptConfigListContains(output, key, wanted string) bool {
	prefix := key + "::"
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 2 || (fields[0] != key && !strings.HasPrefix(fields[0], prefix)) {
			continue
		}
		value := strings.TrimSuffix(strings.Join(fields[1:], " "), ";")
		value = strings.Trim(strings.TrimSpace(value), `"`)
		if value == wanted {
			return true
		}
	}
	return false
}

// PackageInstallationObserved conservatively detects whether an external
// lifecycle record corresponds to any existing Caddy installation.
func PackageInstallationObserved(status LifecycleStatus) bool {
	return status.Selected != nil ||
		status.Running != nil ||
		status.Package.Installed ||
		status.Package.CaddyfileServiceEnabled ||
		status.Package.CaddyfileServiceActive ||
		status.ObservedService != "" ||
		status.AdminAPIHealthy
}

// PackageBootstrapMaskRequired reports whether installing the package can
// invoke its first-install maintainer scripts. It deliberately depends on
// observed package state rather than persisted Verna ownership so retries
// after recording desired state retain the bootstrap mask.
func PackageBootstrapMaskRequired(status LifecycleStatus) bool {
	return !status.Package.Installed
}

// ValidateFreshPackageInstall enforces that install never takes ownership of
// an administrator's existing Caddy installation implicitly.
func ValidateFreshPackageInstall(state *server.CaddyState, observed LifecycleStatus) error {
	management := server.CaddyManagementExternal
	if state != nil && state.Management != "" {
		management = state.Management
	}
	switch management {
	case server.CaddyManagementExternal:
		if PackageInstallationObserved(observed) {
			return fmt.Errorf("an existing Caddy installation is externally managed; use `verna server caddy adopt --management package` after migrating it to the official package and caddy-api.service")
		}
		return nil
	case server.CaddyManagementPackage:
		if state == nil || state.Desired == nil || state.Desired.Source != server.CaddySourcePackage {
			return fmt.Errorf("package-managed Caddy state is missing package desired state")
		}
		return nil
	case server.CaddyManagementCustom:
		return fmt.Errorf("Caddy is custom-managed; package install cannot replace it")
	default:
		return server.ValidateCaddyManagement(management)
	}
}

func ValidatePackageAdoption(status LifecycleStatus) error {
	var problems []string
	if !status.Package.Installed {
		problems = append(problems, "the caddy package is not installed")
	}
	if status.ServiceLoadState != "loaded" {
		problems = append(problems, "caddy-api.service is not loaded")
	}
	if status.ServiceActiveState != "active" {
		problems = append(problems, "caddy-api.service is not active")
	}
	if status.ExecStartPath != "/usr/bin/caddy" {
		problems = append(problems, "caddy-api.service does not execute /usr/bin/caddy")
	}
	if status.Package.CaddyfileServiceEnabled || status.Package.CaddyfileServiceActive {
		problems = append(problems, "caddy.service must be disabled and stopped before adoption")
	}
	if !status.AdminAPIHealthy {
		problems = append(problems, "the admin API is not healthy at 127.0.0.1:2019")
	}
	if len(problems) > 0 {
		return fmt.Errorf("cannot adopt Caddy as package-managed: %s", strings.Join(problems, "; "))
	}
	return nil
}

// PackageAlternativeTransitionRequired reports whether package ownership was
// already recorded while a Verna-managed custom alternative remains selected.
// This makes an interrupted custom-to-package transition safely resumable.
func PackageAlternativeTransitionRequired(runner commandRunner) (bool, error) {
	truenameOutput, err := runner.Run("dpkg-divert --truename /usr/bin/caddy")
	if err != nil {
		return false, fmt.Errorf("inspecting Caddy package diversion: %w", err)
	}
	switch truename := strings.TrimSpace(truenameOutput); truename {
	case "/usr/bin/caddy":
		return false, nil
	case "/usr/bin/caddy.default":
		selectedPath, err := selectedCaddyPath(runner)
		if err != nil {
			return false, err
		}
		switch {
		case selectedPath == "/usr/bin/caddy.default":
			return false, nil
		case customBinaryPathPattern.MatchString(selectedPath):
			return true, nil
		default:
			return false, fmt.Errorf("selected Caddy alternative has unexpected path %q", selectedPath)
		}
	default:
		return false, fmt.Errorf("unexpected Caddy package diversion target %q", truename)
	}
}

// ValidatePackageAlternativeSelection verifies that /usr/bin/caddy resolves to
// the official package payload, including layouts where that payload remains
// diverted so future package upgrades continue to update it.
func ValidatePackageAlternativeSelection(runner commandRunner) error {
	truenameOutput, err := runner.Run("dpkg-divert --truename /usr/bin/caddy")
	if err != nil {
		return fmt.Errorf("inspecting Caddy package diversion: %w", err)
	}
	truename := strings.TrimSpace(truenameOutput)
	var expectedPath string
	switch truename {
	case "/usr/bin/caddy":
		expectedPath = "/usr/bin/caddy"
	case "/usr/bin/caddy.default":
		expectedPath = "/usr/bin/caddy.default"
	default:
		return fmt.Errorf("unexpected Caddy package diversion target %q", truename)
	}
	selectedPath, err := selectedCaddyPath(runner)
	if err != nil {
		return err
	}
	if selectedPath != expectedPath {
		return fmt.Errorf("official Caddy package alternative is not selected: /usr/bin/caddy resolves to %q instead of %q",
			selectedPath, expectedPath)
	}
	return nil
}

func VerifyPackageBinaryOwnership(runner commandRunner) error {
	output, err := runner.Run("dpkg-query -S /usr/bin/caddy")
	if err != nil {
		return fmt.Errorf("verifying package ownership of /usr/bin/caddy: %w", err)
	}
	ownedByCaddyPackage := false
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) == "caddy: /usr/bin/caddy" {
			ownedByCaddyPackage = true
			break
		}
	}
	if !ownedByCaddyPackage {
		return fmt.Errorf("cannot adopt Caddy as package-managed: /usr/bin/caddy is not owned by the caddy package")
	}

	divertingPackage, err := runner.Run("dpkg-divert --listpackage /usr/bin/caddy")
	if err != nil {
		return fmt.Errorf("verifying that /usr/bin/caddy is not diverted: %w", err)
	}
	if diversion := strings.TrimSpace(divertingPackage); diversion != "" {
		return fmt.Errorf("cannot adopt Caddy as package-managed: /usr/bin/caddy is diverted by %s", diversion)
	}

	resolvedPath, err := runner.Run("readlink -e -- /usr/bin/caddy")
	if err != nil {
		return fmt.Errorf("resolving /usr/bin/caddy before package adoption: %w", err)
	}
	if resolved := strings.TrimSpace(resolvedPath); resolved != "/usr/bin/caddy" {
		return fmt.Errorf("cannot adopt Caddy as package-managed: /usr/bin/caddy resolves to %q instead of the package payload", resolved)
	}
	return nil
}

func ValidatePackageLifecycle(status LifecycleStatus) error {
	var problems []string
	if !status.Package.Installed {
		problems = append(problems, "the caddy package is not installed")
	}
	if !status.Package.RepositoryConfigured {
		problems = append(problems, "the official stable repository is not active")
	}
	if !status.Package.UnattendedUpgradesInstalled {
		problems = append(problems, "unattended-upgrades is not installed")
	}
	if !status.Package.SchedulerEnabled {
		problems = append(problems, "daily unattended upgrades are not enabled")
	}
	if !status.Package.TimersEnabled {
		problems = append(problems, "apt periodic timers are not enabled")
	}
	if !status.Package.OriginAllowed {
		problems = append(problems, "the Caddy stable origin is not allowed")
	}
	if status.ServiceLoadState != "loaded" || status.ServiceActiveState != "active" {
		problems = append(problems, "caddy-api.service is not loaded and active")
	}
	if status.Package.CaddyfileServiceEnabled {
		problems = append(problems, "caddy.service is still enabled")
	}
	if status.Package.CaddyfileServiceActive {
		problems = append(problems, "caddy.service is still active")
	}
	if status.ExecStartPath != "/usr/bin/caddy" {
		problems = append(problems, "caddy-api.service does not execute /usr/bin/caddy")
	}
	if !status.AdminAPIHealthy {
		problems = append(problems, "the admin API is not healthy at 127.0.0.1:2019")
	}
	if status.Selected == nil || status.Selected.Version == "" || status.Selected.SHA256 == "" {
		problems = append(problems, "the selected package binary could not be inspected")
	} else if !status.Selected.ModulesStructured {
		problems = append(problems, "the selected package binary's modules could not be inspected")
	}
	if status.Running == nil || status.Running.SHA256 == "" {
		problems = append(problems, "the running package binary could not be inspected")
	} else if status.Selected != nil && status.Selected.SHA256 != "" &&
		status.Selected.SHA256 != status.Running.SHA256 {
		problems = append(problems, "the running binary differs from /usr/bin/caddy")
	}
	if len(problems) > 0 {
		return fmt.Errorf("Caddy package verification failed: %s", strings.Join(problems, "; "))
	}
	return nil
}
