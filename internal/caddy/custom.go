package caddy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/verna/internal/server"
	"github.com/jackc/verna/internal/ssh"
)

const (
	CustomStoreRoot        = "/usr/local/lib/verna/caddy"
	CustomSnapshotRoot     = CustomStoreRoot + "/snapshots"
	customPreviousPath     = CustomStoreRoot + "/previous"
	CaddyLifecycleLockPath = "/run/lock/verna-caddy.lock"
)

var (
	customStagingDirPattern   = regexp.MustCompile(`^/tmp/verna-caddy-custom\.[A-Za-z0-9]+$`)
	customBinaryPathPattern   = regexp.MustCompile(`^/usr/local/lib/verna/caddy/([0-9a-f]{64})/caddy$`)
	externalBinaryPathPattern = regexp.MustCompile(`^/[A-Za-z0-9_./+-]+$`)
	accountNamePattern        = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)
	decimalPattern            = regexp.MustCompile(`^[0-9]+$`)
)

type customRemote interface {
	commandRunner
	Upload(io.Reader, string) error
}

type customAdmin interface {
	Snapshot() ([]byte, error)
	Load([]byte) error
}

// CustomCandidate is an uploaded or retained custom Caddy artifact. Path is
// always either a validated mktemp staging path or a content-addressed path
// derived from SHA256.
type CustomCandidate struct {
	Path      string
	SHA256    string
	Version   string
	BuildInfo string
	Modules   []server.CaddyModule

	stagingDir string
}

type CustomInstallResult struct {
	CaddyVersion   string
	PackageVersion string
	Modules        []server.CaddyModule
	BinarySHA256   string
	SnapshotPath   string
}

type CustomApplyOptions struct {
	RootDir               string
	ForceValidation       bool
	AllowExternalPrevious bool
	Progress              func(string)
}

// StageCustomCandidate uploads a local binary into a unique remote directory,
// verifies its transfer digest, and inspects its version and resolved modules.
func StageCustomCandidate(client *ssh.Client, reader io.Reader) (*CustomCandidate, error) {
	return stageCustomCandidate(client, reader)
}

func stageCustomCandidate(remote customRemote, reader io.Reader) (_ *CustomCandidate, retErr error) {
	output, err := remote.Run("mktemp -d /tmp/verna-caddy-custom.XXXXXX")
	if err != nil {
		return nil, fmt.Errorf("creating remote custom Caddy staging directory: %w", err)
	}
	stagingDir := strings.TrimSpace(output)
	if !customStagingDirPattern.MatchString(stagingDir) {
		return nil, fmt.Errorf("remote mktemp returned unsafe custom Caddy staging path %q", stagingDir)
	}
	defer func() {
		if retErr != nil {
			_, _ = remote.Run("rm -r -- " + shellQuote(stagingDir))
		}
	}()
	if _, err := remote.Run("chmod 0711 -- " + shellQuote(stagingDir)); err != nil {
		return nil, fmt.Errorf("setting custom Caddy staging directory permissions: %w", err)
	}

	path := stagingDir + "/caddy"
	hasher := sha256.New()
	if err := remote.Upload(io.TeeReader(reader, hasher), path); err != nil {
		return nil, fmt.Errorf("uploading custom Caddy candidate: %w", err)
	}
	localDigest := hex.EncodeToString(hasher.Sum(nil))

	if _, err := remote.Run("chmod 0755 -- " + shellQuote(path)); err != nil {
		return nil, fmt.Errorf("setting custom Caddy candidate permissions: %w", err)
	}
	remoteDigest, err := binarySHA256(remote, path)
	if err != nil {
		return nil, fmt.Errorf("hashing uploaded custom Caddy candidate: %w", err)
	}
	if remoteDigest != localDigest {
		return nil, fmt.Errorf("custom Caddy transfer digest mismatch: local %s, remote %s", localDigest, remoteDigest)
	}

	candidate, err := inspectCustomCandidate(remote, path, localDigest)
	if err != nil {
		return nil, err
	}
	candidate.stagingDir = stagingDir
	return candidate, nil
}

func inspectCustomCandidate(remote commandRunner, path, expectedDigest string) (*CustomCandidate, error) {
	binary := inspectBinary(remote, path)
	if binary.Version == "" || binary.VersionError != "" {
		return nil, fmt.Errorf("inspecting custom Caddy candidate version: %s", errorOrUnavailable(binary.VersionError))
	}
	if !binary.ModulesStructured {
		return nil, fmt.Errorf("inspecting custom Caddy candidate modules: %s", errorOrUnavailable(binary.ModulesError))
	}
	if binary.SHA256 != expectedDigest {
		return nil, fmt.Errorf("custom Caddy candidate changed during inspection")
	}
	buildInfo, err := remote.Run(shellQuote(path) + " build-info")
	if err != nil || strings.TrimSpace(buildInfo) == "" {
		return nil, fmt.Errorf("inspecting custom Caddy candidate build info: %s", errorOrUnavailable(errorText(err)))
	}

	return &CustomCandidate{
		Path:      path,
		SHA256:    expectedDigest,
		Version:   binary.Version,
		BuildInfo: strings.TrimSpace(buildInfo),
		Modules:   append([]server.CaddyModule(nil), binary.Modules...),
	}, nil
}

// StageSelectedCustomCandidate imports the currently selected /usr/bin/caddy
// into an isolated staging directory for explicit custom adoption.
func StageSelectedCustomCandidate(client *ssh.Client) (*CustomCandidate, error) {
	return stageSelectedCustomCandidate(client)
}

func stageSelectedCustomCandidate(remote customRemote) (_ *CustomCandidate, retErr error) {
	output, err := remote.Run("mktemp -d /tmp/verna-caddy-custom.XXXXXX")
	if err != nil {
		return nil, fmt.Errorf("creating custom Caddy adoption staging directory: %w", err)
	}
	stagingDir := strings.TrimSpace(output)
	if !customStagingDirPattern.MatchString(stagingDir) {
		return nil, fmt.Errorf("remote mktemp returned unsafe custom Caddy staging path %q", stagingDir)
	}
	defer func() {
		if retErr != nil {
			_, _ = remote.Run("rm -r -- " + shellQuote(stagingDir))
		}
	}()
	if _, err := remote.Run("chmod 0711 -- " + shellQuote(stagingDir)); err != nil {
		return nil, fmt.Errorf("setting custom Caddy adoption staging directory permissions: %w", err)
	}
	path := stagingDir + "/caddy"
	if _, err := remote.Run("install -m 0755 -- /usr/bin/caddy " + shellQuote(path)); err != nil {
		return nil, fmt.Errorf("staging selected Caddy binary for adoption: %w", err)
	}
	digest, err := binarySHA256(remote, path)
	if err != nil {
		return nil, fmt.Errorf("hashing selected Caddy binary for adoption: %w", err)
	}
	candidate, err := inspectCustomCandidate(remote, path, digest)
	if err != nil {
		return nil, err
	}
	candidate.stagingDir = stagingDir
	return candidate, nil
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func errorOrUnavailable(value string) string {
	if value == "" {
		return "details unavailable"
	}
	return value
}

// CleanupCustomCandidate removes the unique staging directory associated with
// an uploaded candidate. Retained store candidates are not removable here.
func CleanupCustomCandidate(client *ssh.Client, candidate *CustomCandidate) error {
	if candidate == nil || candidate.stagingDir == "" {
		return nil
	}
	if !customStagingDirPattern.MatchString(candidate.stagingDir) {
		return fmt.Errorf("refusing to clean unsafe custom Caddy staging path %q", candidate.stagingDir)
	}
	if _, err := client.Run("rm -r -- " + shellQuote(candidate.stagingDir)); err != nil {
		return fmt.Errorf("cleaning remote custom Caddy staging directory: %w", err)
	}
	candidate.stagingDir = ""
	return nil
}

// ValidateCustomInstallTransition prevents a binary install from implicitly
// taking over an administrator-owned installation.
func ValidateCustomInstallTransition(state *server.CaddyState, observed LifecycleStatus) error {
	management := server.CaddyManagementExternal
	if state != nil && state.Management != "" {
		management = state.Management
	}
	switch management {
	case server.CaddyManagementExternal:
		if PackageInstallationObserved(observed) {
			return fmt.Errorf("an existing Caddy installation is externally managed; migrate it to the official package or Verna alternatives layout before adoption")
		}
		return nil
	case server.CaddyManagementPackage:
		if state.Desired == nil || state.Desired.Source != server.CaddySourcePackage {
			return fmt.Errorf("package-managed Caddy state is missing package desired state")
		}
		return nil
	case server.CaddyManagementCustom:
		if state.Desired == nil ||
			(state.Desired.Source != server.CaddySourceBinary &&
				state.Desired.Source != server.CaddySourceDownloadAPI) {
			return fmt.Errorf("custom-managed Caddy is missing custom artifact desired state")
		}
		return nil
	default:
		return server.ValidateCaddyManagement(management)
	}
}

// ValidateCustomAdoption accepts only the official package's API service and
// an already-diverted alternatives layout. Arbitrary units and storage
// environments require administrator migration before adoption.
func ValidateCustomAdoption(runner commandRunner, status LifecycleStatus) error {
	if err := ValidatePackageAdoption(status); err != nil {
		return fmt.Errorf("%s", strings.NewReplacer("package-managed", "custom-managed").Replace(err.Error()))
	}
	truename, err := runner.Run("dpkg-divert --truename /usr/bin/caddy")
	if err != nil {
		return fmt.Errorf("inspecting Caddy package diversion before custom adoption: %w", err)
	}
	if strings.TrimSpace(truename) != "/usr/bin/caddy.default" {
		return fmt.Errorf("cannot adopt Caddy as custom-managed: /usr/bin/caddy is not diverted to /usr/bin/caddy.default")
	}
	selectedPath, err := selectedCaddyPath(runner)
	if err != nil {
		return err
	}
	if selectedPath == "/usr/bin/caddy.default" || !safeExternalAlternativePath(selectedPath) {
		return fmt.Errorf("cannot adopt Caddy as custom-managed: selected alternative %q is not a safe custom binary", selectedPath)
	}
	query, err := runner.Run("update-alternatives --query caddy")
	if err != nil {
		return fmt.Errorf("cannot adopt Caddy as custom-managed: /usr/bin/caddy is not managed by update-alternatives: %w", err)
	}
	if alternativeQueryValue(query) != selectedPath {
		return fmt.Errorf("cannot adopt Caddy as custom-managed: alternatives selects %q instead of %q",
			alternativeQueryValue(query), selectedPath)
	}
	if status.Selected == nil || status.Running == nil ||
		status.Selected.SHA256 == "" || status.Selected.SHA256 != status.Running.SHA256 ||
		!status.Selected.ModulesStructured {
		return fmt.Errorf("cannot adopt Caddy as custom-managed: selected and running custom binary facts do not agree")
	}
	return nil
}

func alternativeQueryValue(query string) string {
	for _, line := range strings.Split(query, "\n") {
		if strings.HasPrefix(line, "Value: ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "Value: "))
		}
	}
	return ""
}

// ApplyCustomCandidate validates and activates a candidate transactionally.
// commit is called only after the selected and running binary and the complete
// live config have been verified. A commit failure also restores the previous
// alternative and configuration.
func ApplyCustomCandidate(
	client *ssh.Client,
	state *server.ServerState,
	candidate *CustomCandidate,
	options CustomApplyOptions,
	commit func(CustomInstallResult) error,
) error {
	admin := &sshCustomAdmin{client: newHTTPClient(client)}
	return applyCustomCandidate(client, admin, state, candidate, options, commit, waitForConfig)
}

// ApplyPackageAlternative transactionally switches a custom-on-package
// installation back to the diverted official package binary. The diversion
// remains in place so future package upgrades continue updating that payload.
func ApplyPackageAlternative(
	client *ssh.Client,
	state *server.ServerState,
	rootDir string,
	commit func() error,
) error {
	admin := &sshCustomAdmin{client: newHTTPClient(client)}
	return applyPackageAlternative(client, admin, state, rootDir, commit, waitForConfig)
}

type waitConfigFunc func(customAdmin, []byte, bool) error

func applyCustomCandidate(
	remote customRemote,
	admin customAdmin,
	state *server.ServerState,
	candidate *CustomCandidate,
	options CustomApplyOptions,
	commit func(CustomInstallResult) error,
	wait waitConfigFunc,
) error {
	if state == nil {
		return fmt.Errorf("server state is required")
	}
	if candidate == nil || candidate.Version == "" || !sha256Pattern.MatchString(candidate.SHA256) {
		return fmt.Errorf("a verified custom Caddy candidate is required")
	}
	if options.RootDir == "" {
		return fmt.Errorf("custom Caddy transaction root directory is required")
	}
	if commit == nil {
		return fmt.Errorf("custom Caddy transaction commit callback is required")
	}
	report := func(message string) {
		if options.Progress != nil {
			options.Progress(message)
		}
	}

	report("Snapshotting the complete live Caddy configuration...")
	snapshot, err := admin.Snapshot()
	if err != nil {
		return fmt.Errorf("snapshotting live Caddy configuration: %w", err)
	}
	if err := requireRoutesAgreeWithState(state, options.RootDir, snapshot); err != nil {
		return err
	}

	identity, err := inspectServiceIdentity(remote, PackageServiceName)
	if err != nil {
		return err
	}
	snapshotPath, err := retainConfigSnapshot(remote, identity, snapshot, candidate.SHA256)
	if err != nil {
		return err
	}
	autosavePath, err := discoverAutosavePath(remote, identity)
	if err != nil {
		return err
	}
	recovery := recoveryArtifact{
		identity:     identity,
		snapshotPath: snapshotPath,
		autosavePath: autosavePath,
	}

	report("Validating the candidate against the live configuration as the Caddy service user...")
	if err := validateCandidate(remote, identity, candidate.Path, snapshotPath); err != nil {
		if !options.ForceValidation {
			return err
		}
		report("Candidate validation failed; continuing because forced rollback was requested.")
	}

	report("Registering the content-addressed custom Caddy alternative...")
	previousPath, installedPath, err := prepareCustomAlternative(remote, candidate, options.AllowExternalPrevious)
	if err != nil {
		return err
	}
	candidate.Path = installedPath

	runningDigest, _ := runningServiceDigest(remote, PackageServiceName)
	changed := previousPath != installedPath || runningDigest != candidate.SHA256
	if changed {
		report("Selecting the custom Caddy binary and restarting caddy-api.service...")
		if _, err := remote.Run("update-alternatives --set caddy " + shellQuote(installedPath)); err != nil {
			return fmt.Errorf("selecting custom Caddy alternative: %w", err)
		}
		if _, err := remote.Run("systemctl restart " + shellQuote(PackageServiceName)); err != nil {
			recoveryErr := recoverCustomActivation(remote, admin, previousPath, snapshot, recovery, wait, options.AllowExternalPrevious)
			return joinActivationFailure(fmt.Errorf("restarting %s: %w", PackageServiceName, err), recoveryErr)
		}
		if err := wait(admin, snapshot, true); err != nil {
			recoveryErr := recoverCustomActivation(remote, admin, previousPath, snapshot, recovery, wait, options.AllowExternalPrevious)
			return joinActivationFailure(fmt.Errorf("verifying custom Caddy configuration after restart: %w", err), recoveryErr)
		}
		selectedPath, err := selectedCaddyPath(remote)
		if err != nil || selectedPath != installedPath {
			selectionErr := err
			if selectionErr == nil {
				selectionErr = fmt.Errorf("selected path is %q instead of %q", selectedPath, installedPath)
			}
			recoveryErr := recoverCustomActivation(remote, admin, previousPath, snapshot, recovery, wait, options.AllowExternalPrevious)
			return joinActivationFailure(fmt.Errorf("verifying selected custom Caddy alternative: %w", selectionErr), recoveryErr)
		}
		runningDigest, err = runningServiceDigest(remote, PackageServiceName)
		if err != nil || runningDigest != candidate.SHA256 {
			digestErr := err
			if digestErr == nil {
				digestErr = fmt.Errorf("running digest is %s instead of %s", runningDigest, candidate.SHA256)
			}
			recoveryErr := recoverCustomActivation(remote, admin, previousPath, snapshot, recovery, wait, options.AllowExternalPrevious)
			return joinActivationFailure(fmt.Errorf("verifying running custom Caddy binary: %w", digestErr), recoveryErr)
		}
	}

	packageVersion, err := installedPackageVersion(remote)
	if err != nil {
		if changed {
			recoveryErr := recoverCustomActivation(remote, admin, previousPath, snapshot, recovery, wait, options.AllowExternalPrevious)
			return joinActivationFailure(err, recoveryErr)
		}
		return err
	}
	result := CustomInstallResult{
		CaddyVersion:   candidate.Version,
		PackageVersion: packageVersion,
		Modules:        append([]server.CaddyModule(nil), candidate.Modules...),
		BinarySHA256:   candidate.SHA256,
		SnapshotPath:   snapshotPath,
	}
	var oldPreviousMarker string
	markerChanged := false
	if changed && customBinaryPathPattern.MatchString(previousPath) {
		oldPreviousMarker, err = setPreviousCustomAlternative(remote, previousPath)
		if err != nil {
			recoveryErr := recoverCustomActivation(remote, admin, previousPath, snapshot, recovery, wait, options.AllowExternalPrevious)
			return joinActivationFailure(err, recoveryErr)
		}
		markerChanged = true
	}
	if err := commit(result); err != nil {
		if changed {
			recoveryErr := recoverCustomActivation(remote, admin, previousPath, snapshot, recovery, wait, options.AllowExternalPrevious)
			var markerErr error
			if markerChanged {
				markerErr = restorePreviousCustomAlternative(remote, oldPreviousMarker)
			}
			return joinActivationFailure(
				fmt.Errorf("recording successful custom Caddy installation: %w", err),
				errors.Join(recoveryErr, markerErr),
			)
		}
		return fmt.Errorf("recording successful custom Caddy installation: %w", err)
	}
	return nil
}

func applyPackageAlternative(
	remote customRemote,
	admin customAdmin,
	state *server.ServerState,
	rootDir string,
	commit func() error,
	wait waitConfigFunc,
) error {
	if state == nil || rootDir == "" || commit == nil {
		return fmt.Errorf("package Caddy transition requires state, root directory, and commit callback")
	}

	truenameOutput, err := remote.Run("dpkg-divert --truename /usr/bin/caddy")
	if err != nil {
		return fmt.Errorf("inspecting Caddy package diversion: %w", err)
	}
	if strings.TrimSpace(truenameOutput) != "/usr/bin/caddy.default" {
		return fmt.Errorf("custom Caddy installation does not have the expected package diversion")
	}
	packageBinary := inspectBinary(remote, "/usr/bin/caddy.default")
	if packageBinary.Version == "" || packageBinary.VersionError != "" ||
		packageBinary.SHA256 == "" || packageBinary.SHA256Error != "" ||
		!packageBinary.ModulesStructured {
		return fmt.Errorf("inspecting diverted official Caddy package binary failed")
	}

	snapshot, err := admin.Snapshot()
	if err != nil {
		return fmt.Errorf("snapshotting live Caddy configuration: %w", err)
	}
	if err := requireRoutesAgreeWithState(state, rootDir, snapshot); err != nil {
		return err
	}
	identity, err := inspectServiceIdentity(remote, PackageServiceName)
	if err != nil {
		return err
	}
	snapshotPath, err := retainConfigSnapshot(remote, identity, snapshot, packageBinary.SHA256)
	if err != nil {
		return err
	}
	autosavePath, err := discoverAutosavePath(remote, identity)
	if err != nil {
		return err
	}
	recovery := recoveryArtifact{
		identity:     identity,
		snapshotPath: snapshotPath,
		autosavePath: autosavePath,
	}
	if err := validateCandidate(remote, identity, "/usr/bin/caddy.default", snapshotPath); err != nil {
		return err
	}

	previousPath, err := selectedCaddyPath(remote)
	if err != nil {
		return err
	}
	if !customBinaryPathPattern.MatchString(previousPath) {
		return fmt.Errorf("selected Caddy alternative %q is not a Verna-managed custom binary", previousPath)
	}
	if _, err := remote.Run("update-alternatives --set caddy /usr/bin/caddy.default"); err != nil {
		return fmt.Errorf("selecting official Caddy package alternative: %w", err)
	}
	if _, err := remote.Run("systemctl restart " + shellQuote(PackageServiceName)); err != nil {
		recoveryErr := recoverCustomActivation(remote, admin, previousPath, snapshot, recovery, wait, false)
		return joinActivationFailure(fmt.Errorf("restarting %s with package binary: %w", PackageServiceName, err), recoveryErr)
	}
	if err := wait(admin, snapshot, true); err != nil {
		recoveryErr := recoverCustomActivation(remote, admin, previousPath, snapshot, recovery, wait, false)
		return joinActivationFailure(fmt.Errorf("verifying package Caddy configuration after restart: %w", err), recoveryErr)
	}
	selectedPath, err := selectedCaddyPath(remote)
	if err != nil || selectedPath != "/usr/bin/caddy.default" {
		selectionErr := err
		if selectionErr == nil {
			selectionErr = fmt.Errorf("selected path is %q", selectedPath)
		}
		recoveryErr := recoverCustomActivation(remote, admin, previousPath, snapshot, recovery, wait, false)
		return joinActivationFailure(fmt.Errorf("verifying official Caddy package alternative: %w", selectionErr), recoveryErr)
	}
	runningDigest, err := runningServiceDigest(remote, PackageServiceName)
	if err != nil || runningDigest != packageBinary.SHA256 {
		digestErr := err
		if digestErr == nil {
			digestErr = fmt.Errorf("running digest is %s instead of %s", runningDigest, packageBinary.SHA256)
		}
		recoveryErr := recoverCustomActivation(remote, admin, previousPath, snapshot, recovery, wait, false)
		return joinActivationFailure(fmt.Errorf("verifying running official Caddy package binary: %w", digestErr), recoveryErr)
	}
	oldPreviousMarker, err := setPreviousCustomAlternative(remote, previousPath)
	if err != nil {
		recoveryErr := recoverCustomActivation(remote, admin, previousPath, snapshot, recovery, wait, false)
		return joinActivationFailure(err, recoveryErr)
	}
	if err := commit(); err != nil {
		recoveryErr := recoverCustomActivation(remote, admin, previousPath, snapshot, recovery, wait, false)
		markerErr := restorePreviousCustomAlternative(remote, oldPreviousMarker)
		return joinActivationFailure(
			fmt.Errorf("recording package Caddy transition: %w", err),
			errors.Join(recoveryErr, markerErr),
		)
	}
	return nil
}

func requireRoutesAgreeWithState(state *server.ServerState, rootDir string, snapshot []byte) error {
	plan, err := PlanRouteSync(state, rootDir, snapshot, false)
	if err != nil {
		return fmt.Errorf("checking live Verna routes before Caddy upgrade: %w", err)
	}
	if len(plan.Blockers) > 0 {
		return fmt.Errorf("live Verna routes disagree with state before Caddy upgrade: %s", strings.Join(plan.Blockers, "; "))
	}
	if plan.HasChanges() {
		var changes []string
		for _, item := range plan.Routes {
			if item.Disposition != SyncInSync {
				changes = append(changes, fmt.Sprintf("%s is %s", item.RouteID, item.Disposition))
			}
		}
		return fmt.Errorf("live Verna routes disagree with state before Caddy upgrade: %s (run `verna server caddy sync` first)", strings.Join(changes, "; "))
	}
	return nil
}

type serviceIdentity struct {
	PID   int
	User  string
	Group string
	UID   string
	GID   string
}

func inspectServiceIdentity(remote commandRunner, serviceName string) (serviceIdentity, error) {
	if err := server.ValidateCaddyServiceName(serviceName); err != nil {
		return serviceIdentity{}, err
	}
	read := func(property string) (string, error) {
		output, err := remote.Run("systemctl show --property=" + property + " --value -- " + shellQuote(serviceName))
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(output), nil
	}
	pidText, err := read("MainPID")
	if err != nil {
		return serviceIdentity{}, fmt.Errorf("reading Caddy service MainPID: %w", err)
	}
	pid, err := strconv.Atoi(pidText)
	if err != nil || pid <= 0 {
		return serviceIdentity{}, fmt.Errorf("Caddy service has invalid MainPID %q", pidText)
	}
	user, err := read("User")
	if err != nil {
		return serviceIdentity{}, fmt.Errorf("reading Caddy service user: %w", err)
	}
	group, err := read("Group")
	if err != nil {
		return serviceIdentity{}, fmt.Errorf("reading Caddy service group: %w", err)
	}
	if group == "" {
		group = user
	}
	if !accountNamePattern.MatchString(user) || !accountNamePattern.MatchString(group) {
		return serviceIdentity{}, fmt.Errorf("Caddy service has unsafe user/group %q:%q", user, group)
	}
	uid, err := remote.Run("id -u -- " + shellQuote(user))
	if err != nil {
		return serviceIdentity{}, fmt.Errorf("resolving Caddy service user ID: %w", err)
	}
	gid, err := remote.Run("getent group " + shellQuote(group) + " | cut -d: -f3")
	if err != nil {
		return serviceIdentity{}, fmt.Errorf("resolving Caddy service group ID: %w", err)
	}
	uid = strings.TrimSpace(uid)
	gid = strings.TrimSpace(gid)
	if !decimalPattern.MatchString(uid) || !decimalPattern.MatchString(gid) {
		return serviceIdentity{}, fmt.Errorf("Caddy service has invalid numeric identity %q:%q", uid, gid)
	}
	return serviceIdentity{PID: pid, User: user, Group: group, UID: uid, GID: gid}, nil
}

func retainConfigSnapshot(
	remote customRemote,
	identity serviceIdentity,
	snapshot []byte,
	digest string,
) (string, error) {
	if !sha256Pattern.MatchString(digest) {
		return "", fmt.Errorf("invalid candidate digest for Caddy snapshot")
	}
	if _, err := canonicalConfig(snapshot); err != nil {
		return "", fmt.Errorf("validating live Caddy snapshot: %w", err)
	}
	if _, err := remote.Run("install -d -m 0755 -- " + shellQuote(CustomStoreRoot)); err != nil {
		return "", fmt.Errorf("creating custom Caddy store: %w", err)
	}
	if _, err := remote.Run("install -d -m 0750 -o root -g " + shellQuote(identity.Group) + " -- " + shellQuote(CustomSnapshotRoot)); err != nil {
		return "", fmt.Errorf("creating custom Caddy snapshot store: %w", err)
	}

	name := strconv.FormatInt(time.Now().UTC().UnixNano(), 10) + "-" + digest + ".json"
	path := CustomSnapshotRoot + "/" + name
	stagingPath := path + ".tmp"
	if err := remote.Upload(bytes.NewReader(snapshot), stagingPath); err != nil {
		_, _ = remote.Run("rm -f -- " + shellQuote(stagingPath))
		return "", fmt.Errorf("uploading Caddy recovery snapshot: %w", err)
	}
	if _, err := remote.Run("install -m 0640 -o root -g " + shellQuote(identity.Group) + " -- " +
		shellQuote(stagingPath) + " " + shellQuote(path)); err != nil {
		_, _ = remote.Run("rm -f -- " + shellQuote(stagingPath))
		return "", fmt.Errorf("retaining Caddy recovery snapshot: %w", err)
	}
	if _, err := remote.Run("rm -f -- " + shellQuote(stagingPath)); err != nil {
		return "", fmt.Errorf("cleaning staged Caddy recovery snapshot: %w", err)
	}
	return path, nil
}

func validateCandidate(remote commandRunner, identity serviceIdentity, candidatePath, snapshotPath string) error {
	if !safeCandidatePath(candidatePath) {
		return fmt.Errorf("refusing unsafe custom Caddy candidate path %q", candidatePath)
	}
	if !strings.HasPrefix(snapshotPath, CustomSnapshotRoot+"/") || strings.ContainsAny(snapshotPath, "\r\n\x00") {
		return fmt.Errorf("refusing unsafe Caddy snapshot path %q", snapshotPath)
	}
	environPath := fmt.Sprintf("/proc/%d/environ", identity.PID)
	cwdPath := fmt.Sprintf("/proc/%d/cwd", identity.PID)
	openContextScript := `exec 3< "$1" || exit; exec 4< "$2" || exit; shift 2; exec "$@"`
	serviceScript := `while IFS= read -r -d "" entry; do export "$entry"; done < /proc/self/fd/3; ` +
		`cd -P -- /proc/self/fd/4 || exit; exec "$@"`
	command := "/usr/bin/env -i /bin/bash -c " + shellQuote(openContextScript) +
		" verna-caddy-context " + shellQuote(environPath) + " " + shellQuote(cwdPath) +
		" /usr/bin/setpriv --reuid " + shellQuote(identity.UID) +
		" --regid " + shellQuote(identity.GID) + " --init-groups -- /bin/bash -c " +
		shellQuote(serviceScript) + " verna-caddy-validate " +
		shellQuote(candidatePath) + " validate --config " + shellQuote(snapshotPath)
	if _, err := remote.Run(command); err != nil {
		return fmt.Errorf("custom Caddy candidate cannot validate the live configuration: %w", err)
	}
	return nil
}

func discoverAutosavePath(remote commandRunner, identity serviceIdentity) (string, error) {
	environPath := fmt.Sprintf("/proc/%d/environ", identity.PID)
	cwdPath := fmt.Sprintf("/proc/%d/cwd", identity.PID)
	openContextScript := `exec 3< "$1" || exit; exec 4< "$2" || exit; shift 2; exec "$@"`
	serviceScript := `while IFS= read -r -d "" entry; do export "$entry"; done < /proc/self/fd/3; ` +
		`cd -P -- /proc/self/fd/4 || exit; ` +
		`path=$("$@" environ | /usr/bin/sed -n 's/^caddy\.ConfigAutosavePath=//p') || exit; ` +
		`/usr/bin/readlink -m -- "$path"`
	command := "/usr/bin/env -i /bin/bash -c " + shellQuote(openContextScript) +
		" verna-caddy-context " + shellQuote(environPath) + " " + shellQuote(cwdPath) +
		" /usr/bin/setpriv --reuid " + shellQuote(identity.UID) +
		" --regid " + shellQuote(identity.GID) + " --init-groups -- /bin/bash -o pipefail -c " +
		shellQuote(serviceScript) + " verna-caddy-environ /usr/bin/caddy"
	output, err := remote.Run(command)
	if err != nil {
		return "", fmt.Errorf("discovering Caddy autosave path from the service environment: %w", err)
	}
	path := strings.TrimSpace(output)
	if !safeAutosavePath(path) {
		return "", fmt.Errorf("Caddy reported unsafe autosave path %q", path)
	}
	return path, nil
}

func safeAutosavePath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path &&
		filepath.Base(path) == "autosave.json" && filepath.Dir(path) != "/" &&
		!strings.ContainsAny(path, "\r\n\x00")
}

func safeCandidatePath(path string) bool {
	return path == "/usr/bin/caddy.default" ||
		customBinaryPathPattern.MatchString(path) ||
		(customStagingDirPattern.MatchString(strings.TrimSuffix(path, "/caddy")) && strings.HasSuffix(path, "/caddy"))
}

func prepareCustomAlternative(remote commandRunner, candidate *CustomCandidate, allowExternalPrevious bool) (string, string, error) {
	if candidate == nil || candidate.Path == "/usr/bin/caddy.default" ||
		!sha256Pattern.MatchString(candidate.SHA256) || !safeCandidatePath(candidate.Path) {
		return "", "", fmt.Errorf("refusing unverified custom Caddy candidate")
	}
	truenameOutput, err := remote.Run("dpkg-divert --truename /usr/bin/caddy")
	if err != nil {
		return "", "", fmt.Errorf("inspecting Caddy package diversion: %w", err)
	}
	truename := strings.TrimSpace(truenameOutput)
	switch truename {
	case "/usr/bin/caddy":
		if _, err := remote.Run("dpkg-divert --divert /usr/bin/caddy.default --rename /usr/bin/caddy"); err != nil {
			return "", "", fmt.Errorf("diverting the official Caddy package binary: %w", err)
		}
	case "/usr/bin/caddy.default":
	default:
		return "", "", fmt.Errorf("unexpected Caddy package diversion target %q", truename)
	}
	if _, err := remote.Run("test -x /usr/bin/caddy.default"); err != nil {
		return "", "", fmt.Errorf("diverted official Caddy package binary is unavailable: %w", err)
	}
	if _, err := remote.Run("update-alternatives --install /usr/bin/caddy caddy /usr/bin/caddy.default 10"); err != nil {
		return "", "", fmt.Errorf("registering official Caddy default alternative: %w", err)
	}

	previousPath, err := selectedCaddyPath(remote)
	if err != nil {
		return "", "", err
	}
	if !validAlternativePath(previousPath) && !(allowExternalPrevious && safeExternalAlternativePath(previousPath)) {
		return "", "", fmt.Errorf("selected Caddy alternative has unexpected path %q", previousPath)
	}
	if _, err := remote.Run("update-alternatives --set caddy " + shellQuote(previousPath)); err != nil {
		return "", "", fmt.Errorf("placing Caddy alternatives in manual mode: %w", err)
	}

	installedPath := CustomStoreRoot + "/" + candidate.SHA256 + "/caddy"
	installedAlready := false
	if _, err := remote.Run("test -x -- " + shellQuote(installedPath)); err == nil {
		existingDigest, digestErr := binarySHA256(remote, installedPath)
		if digestErr != nil {
			return "", "", fmt.Errorf("hashing existing content-addressed custom Caddy binary: %w", digestErr)
		}
		if existingDigest != candidate.SHA256 {
			return "", "", fmt.Errorf("content-addressed custom Caddy path has an unexpected digest")
		}
		installedAlready = true
	}
	if candidate.Path != installedPath && !installedAlready {
		if _, err := remote.Run("install -D -m 0755 -- " + shellQuote(candidate.Path) + " " + shellQuote(installedPath)); err != nil {
			return "", "", fmt.Errorf("installing content-addressed custom Caddy binary: %w", err)
		}
	}
	installedDigest, err := binarySHA256(remote, installedPath)
	if err != nil {
		return "", "", fmt.Errorf("hashing installed custom Caddy binary: %w", err)
	}
	if installedDigest != candidate.SHA256 {
		return "", "", fmt.Errorf("installed custom Caddy digest mismatch")
	}
	if _, err := remote.Run("update-alternatives --install /usr/bin/caddy caddy " + shellQuote(installedPath) + " 50"); err != nil {
		return "", "", fmt.Errorf("registering custom Caddy alternative: %w", err)
	}
	return previousPath, installedPath, nil
}

func selectedCaddyPath(remote commandRunner) (string, error) {
	output, err := remote.Run("readlink -e -- /usr/bin/caddy")
	if err != nil {
		return "", fmt.Errorf("resolving selected Caddy alternative: %w", err)
	}
	return strings.TrimSpace(output), nil
}

func validAlternativePath(path string) bool {
	return path == "/usr/bin/caddy.default" || customBinaryPathPattern.MatchString(path)
}

func safeExternalAlternativePath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path &&
		externalBinaryPathPattern.MatchString(path)
}

func setPreviousCustomAlternative(remote commandRunner, previousPath string) (string, error) {
	if !customBinaryPathPattern.MatchString(previousPath) {
		return "", fmt.Errorf("refusing unsafe previous custom Caddy path %q", previousPath)
	}
	oldOutput, err := remote.Run("if test -L " + shellQuote(customPreviousPath) +
		"; then readlink -e -- " + shellQuote(customPreviousPath) + "; fi")
	if err != nil {
		return "", fmt.Errorf("reading previous custom Caddy marker: %w", err)
	}
	oldPath := strings.TrimSpace(oldOutput)
	if oldPath != "" && !customBinaryPathPattern.MatchString(oldPath) {
		return "", fmt.Errorf("previous custom Caddy marker has unsafe target %q", oldPath)
	}
	tmpPath := customPreviousPath + ".tmp"
	if _, err := remote.Run("ln -sfn -- " + shellQuote(previousPath) + " " + shellQuote(tmpPath) +
		" && mv -Tf -- " + shellQuote(tmpPath) + " " + shellQuote(customPreviousPath)); err != nil {
		return "", fmt.Errorf("recording previous custom Caddy alternative: %w", err)
	}
	return oldPath, nil
}

func restorePreviousCustomAlternative(remote commandRunner, previousPath string) error {
	if previousPath == "" {
		if _, err := remote.Run("rm -f -- " + shellQuote(customPreviousPath)); err != nil {
			return fmt.Errorf("removing previous custom Caddy marker after recovery: %w", err)
		}
		return nil
	}
	if !customBinaryPathPattern.MatchString(previousPath) {
		return fmt.Errorf("refusing unsafe prior custom Caddy marker %q", previousPath)
	}
	tmpPath := customPreviousPath + ".tmp"
	if _, err := remote.Run("ln -sfn -- " + shellQuote(previousPath) + " " + shellQuote(tmpPath) +
		" && mv -Tf -- " + shellQuote(tmpPath) + " " + shellQuote(customPreviousPath)); err != nil {
		return fmt.Errorf("restoring previous custom Caddy marker: %w", err)
	}
	return nil
}

func runningServiceDigest(remote commandRunner, serviceName string) (string, error) {
	output, err := remote.Run("systemctl show --property=MainPID --value -- " + shellQuote(serviceName))
	if err != nil {
		return "", fmt.Errorf("reading Caddy service MainPID: %w", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(output))
	if err != nil || pid <= 0 {
		return "", fmt.Errorf("Caddy service has invalid MainPID %q", strings.TrimSpace(output))
	}
	digest, err := binarySHA256(remote, fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return "", fmt.Errorf("hashing running Caddy service binary: %w", err)
	}
	return digest, nil
}

func installedPackageVersion(remote commandRunner) (string, error) {
	output, err := remote.Run(`dpkg-query -W -f='${Version}\n' caddy`)
	if err != nil {
		return "", fmt.Errorf("reading installed Caddy package version: %w", err)
	}
	version := strings.TrimSpace(output)
	if version == "" {
		return "", fmt.Errorf("installed Caddy package version is empty")
	}
	return version, nil
}

type recoveryArtifact struct {
	identity     serviceIdentity
	snapshotPath string
	autosavePath string
}

func recoverCustomActivation(
	remote commandRunner,
	admin customAdmin,
	previousPath string,
	snapshot []byte,
	recovery recoveryArtifact,
	wait waitConfigFunc,
	allowExternalPrevious bool,
) error {
	var failures []error
	if !validAlternativePath(previousPath) && !(allowExternalPrevious && safeExternalAlternativePath(previousPath)) {
		return fmt.Errorf("cannot recover unsafe previous Caddy alternative %q", previousPath)
	}
	if _, err := remote.Run("update-alternatives --set caddy " + shellQuote(previousPath)); err != nil {
		failures = append(failures, fmt.Errorf("reselecting previous Caddy alternative: %w", err))
		return errors.Join(failures...)
	}
	restartErr := func() error {
		if _, err := remote.Run("systemctl restart " + shellQuote(PackageServiceName)); err != nil {
			return fmt.Errorf("restarting previous Caddy alternative: %w", err)
		}
		return wait(admin, nil, false)
	}()
	if restartErr != nil {
		if err := restoreAutosaveSnapshot(remote, recovery); err != nil {
			failures = append(failures, restartErr, err)
			return errors.Join(failures...)
		}
		if _, err := remote.Run("systemctl restart " + shellQuote(PackageServiceName)); err != nil {
			failures = append(failures, restartErr, fmt.Errorf("restarting previous Caddy alternative with restored autosave: %w", err))
			return errors.Join(failures...)
		}
		if err := wait(admin, snapshot, true); err != nil {
			failures = append(failures, restartErr, fmt.Errorf("verifying previous Caddy alternative with restored autosave: %w", err))
		}
		return errors.Join(failures...)
	}
	live, err := admin.Snapshot()
	if err == nil && configsEqual(snapshot, live) {
		return nil
	}
	if err := admin.Load(snapshot); err != nil {
		failures = append(failures, fmt.Errorf("restoring saved Caddy configuration: %w", err))
		return errors.Join(failures...)
	}
	if err := wait(admin, snapshot, true); err != nil {
		failures = append(failures, fmt.Errorf("verifying restored Caddy configuration: %w", err))
	}
	return errors.Join(failures...)
}

func restoreAutosaveSnapshot(remote commandRunner, recovery recoveryArtifact) error {
	if !safeAutosavePath(recovery.autosavePath) {
		return fmt.Errorf("refusing unsafe Caddy autosave recovery path %q", recovery.autosavePath)
	}
	if !strings.HasPrefix(recovery.snapshotPath, CustomSnapshotRoot+"/") ||
		strings.ContainsAny(recovery.snapshotPath, "\r\n\x00") {
		return fmt.Errorf("refusing unsafe Caddy recovery snapshot path %q", recovery.snapshotPath)
	}
	if !decimalPattern.MatchString(recovery.identity.UID) ||
		!decimalPattern.MatchString(recovery.identity.GID) {
		return fmt.Errorf("refusing invalid Caddy recovery identity")
	}
	dir := filepath.Dir(recovery.autosavePath)
	if _, err := remote.Run("if ! test -d " + shellQuote(dir) + "; then install -d -m 0700 -o " +
		shellQuote(recovery.identity.UID) + " -g " + shellQuote(recovery.identity.GID) +
		" -- " + shellQuote(dir) + "; fi"); err != nil {
		return fmt.Errorf("preparing Caddy autosave directory for recovery: %w", err)
	}
	if _, err := remote.Run("install -m 0600 -o " + shellQuote(recovery.identity.UID) +
		" -g " + shellQuote(recovery.identity.GID) + " -- " +
		shellQuote(recovery.snapshotPath) + " " + shellQuote(recovery.autosavePath)); err != nil {
		return fmt.Errorf("restoring Caddy autosave snapshot: %w", err)
	}
	return nil
}

func joinActivationFailure(primary, recovery error) error {
	if recovery == nil {
		return fmt.Errorf("%w (previous Caddy binary and configuration restored)", primary)
	}
	return errors.Join(primary, fmt.Errorf("automatic Caddy recovery failed: %w", recovery))
}

func waitForConfig(admin customAdmin, expected []byte, requireEqual bool) error {
	var lastErr error
	for attempt := 0; attempt < 15; attempt++ {
		live, err := admin.Snapshot()
		if err == nil {
			if !requireEqual || configsEqual(expected, live) {
				return nil
			}
			lastErr = fmt.Errorf("live configuration differs from the saved snapshot")
		} else {
			lastErr = err
		}
		if attempt < 14 {
			time.Sleep(time.Second)
		}
	}
	return lastErr
}

func canonicalConfig(data []byte) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("multiple JSON values")
		}
		return nil, err
	}
	return json.Marshal(value)
}

func configsEqual(a, b []byte) bool {
	canonicalA, errA := canonicalConfig(a)
	canonicalB, errB := canonicalConfig(b)
	return errA == nil && errB == nil && bytes.Equal(canonicalA, canonicalB)
}

type sshCustomAdmin struct {
	client *http.Client
}

func (a *sshCustomAdmin) Snapshot() ([]byte, error) {
	resp, err := a.client.Get(caddyBaseURL + "/config/")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if err := checkResponse(resp, "GET /config/"); err != nil {
		return nil, err
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if _, err := canonicalConfig(body); err != nil {
		return nil, fmt.Errorf("Caddy returned invalid configuration JSON: %w", err)
	}
	return body, nil
}

func (a *sshCustomAdmin) Load(snapshot []byte) error {
	req, err := http.NewRequest(http.MethodPost, caddyBaseURL+"/load", bytes.NewReader(snapshot))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return checkResponse(resp, "POST /load")
}

// FindRollbackCandidate returns the newest retained custom artifact other than
// the currently selected one.
func FindRollbackCandidate(client *ssh.Client) (*CustomCandidate, error) {
	return findRollbackCandidate(client)
}

func findRollbackCandidate(remote commandRunner) (*CustomCandidate, error) {
	selected, err := selectedCaddyPath(remote)
	if err != nil {
		return nil, err
	}
	markerOutput, markerErr := remote.Run("if test -L " + shellQuote(customPreviousPath) +
		"; then readlink -e -- " + shellQuote(customPreviousPath) + "; fi")
	if markerErr == nil {
		markerPath := strings.TrimSpace(markerOutput)
		if markerPath != "" && markerPath != selected {
			if candidate := inspectRetainedCandidate(remote, markerPath); candidate != nil {
				return candidate, nil
			}
		}
	}
	output, err := remote.Run("find " + shellQuote(CustomStoreRoot) +
		" -mindepth 2 -maxdepth 2 -type f -name caddy -printf '%T@ %p\\n' | sort -nr")
	if err != nil {
		return nil, fmt.Errorf("listing retained custom Caddy binaries: %w", err)
	}
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[1] == selected {
			continue
		}
		if candidate := inspectRetainedCandidate(remote, fields[1]); candidate != nil {
			return candidate, nil
		}
	}
	return nil, fmt.Errorf("no previous retained custom Caddy binary is available")
}

func inspectRetainedCandidate(remote commandRunner, path string) *CustomCandidate {
	match := customBinaryPathPattern.FindStringSubmatch(path)
	if len(match) != 2 {
		return nil
	}
	binary := inspectBinary(remote, path)
	if binary.Version == "" || binary.VersionError != "" || !binary.ModulesStructured ||
		binary.SHA256 != match[1] {
		return nil
	}
	buildInfo, err := remote.Run(shellQuote(path) + " build-info")
	if err != nil || strings.TrimSpace(buildInfo) == "" {
		return nil
	}
	return &CustomCandidate{
		Path:      path,
		SHA256:    binary.SHA256,
		Version:   binary.Version,
		BuildInfo: strings.TrimSpace(buildInfo),
		Modules:   append([]server.CaddyModule(nil), binary.Modules...),
	}
}
