package caddy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/verna/internal/server"
)

type fakeCustomRemote struct {
	run     func(string) (string, error)
	calls   []string
	uploads map[string][]byte
}

func (f *fakeCustomRemote) Run(command string) (string, error) {
	f.calls = append(f.calls, command)
	if f.run == nil {
		return "", nil
	}
	return f.run(command)
}

func (f *fakeCustomRemote) Upload(reader io.Reader, path string) error {
	if f.uploads == nil {
		f.uploads = make(map[string][]byte)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	f.uploads[path] = data
	return nil
}

type fakeCustomAdmin struct {
	snapshot []byte
	loads    [][]byte
	err      error
}

func (f *fakeCustomAdmin) Snapshot() ([]byte, error) {
	if f.err != nil {
		return nil, f.err
	}
	return append([]byte(nil), f.snapshot...), nil
}

func (f *fakeCustomAdmin) Load(snapshot []byte) error {
	f.loads = append(f.loads, append([]byte(nil), snapshot...))
	f.snapshot = append([]byte(nil), snapshot...)
	return nil
}

func TestStageCustomCandidateVerifiesTransferAndInspection(t *testing.T) {
	content := []byte("custom caddy bytes")
	sum := sha256.Sum256(content)
	digest := hex.EncodeToString(sum[:])
	const stagingDir = "/tmp/verna-caddy-custom.ABC123"
	path := stagingDir + "/caddy"

	remote := &fakeCustomRemote{
		run: func(command string) (string, error) {
			switch command {
			case "mktemp -d /tmp/verna-caddy-custom.XXXXXX":
				return stagingDir + "\n", nil
			case "chmod 0711 -- " + shellQuote(stagingDir):
				return "", nil
			case "chmod 0755 -- " + shellQuote(path):
				return "", nil
			case "sha256sum -- " + shellQuote(path):
				return digest + "  " + path + "\n", nil
			case shellQuote(path) + " version":
				return "v2.11.3 h1:example\n", nil
			case shellQuote(path) + " list-modules --packages --versions --skip-standard --json":
				return `[{"module_name":"dns.providers.cloudflare","module_type":"non-standard","version":"v0.2.2","package_url":"github.com/caddy-dns/cloudflare"}]`, nil
			case shellQuote(path) + " build-info":
				return "go\tgo1.25.0\npath\tgithub.com/caddyserver/caddy/v2/cmd/caddy\n", nil
			default:
				return "", errors.New("unexpected command: " + command)
			}
		},
	}

	candidate, err := stageCustomCandidate(remote, bytes.NewReader(content))
	if err != nil {
		t.Fatalf("stageCustomCandidate failed: %v", err)
	}
	if candidate.SHA256 != digest || candidate.Version != "v2.11.3" {
		t.Fatalf("unexpected candidate: %#v", candidate)
	}
	if len(candidate.Modules) != 1 || candidate.Modules[0].Package != "github.com/caddy-dns/cloudflare" {
		t.Fatalf("unexpected candidate modules: %#v", candidate.Modules)
	}
	if !bytes.Equal(remote.uploads[path], content) {
		t.Fatal("uploaded content differs")
	}
}

func TestStageCustomCandidateCleansUpAfterDigestMismatch(t *testing.T) {
	const stagingDir = "/tmp/verna-caddy-custom.BAD123"
	remote := &fakeCustomRemote{
		run: func(command string) (string, error) {
			switch command {
			case "mktemp -d /tmp/verna-caddy-custom.XXXXXX":
				return stagingDir + "\n", nil
			case "chmod 0711 -- " + shellQuote(stagingDir):
				return "", nil
			case "chmod 0755 -- " + shellQuote(stagingDir+"/caddy"):
				return "", nil
			case "sha256sum -- " + shellQuote(stagingDir+"/caddy"):
				return strings.Repeat("f", 64) + "  caddy\n", nil
			case "rm -r -- " + shellQuote(stagingDir):
				return "", nil
			default:
				return "", errors.New("unexpected command: " + command)
			}
		},
	}

	if _, err := stageCustomCandidate(remote, strings.NewReader("different")); err == nil ||
		!strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("expected digest mismatch, got %v", err)
	}
	if !slices.Contains(remote.calls, "rm -r -- "+shellQuote(stagingDir)) {
		t.Fatalf("staging directory was not cleaned: %v", remote.calls)
	}
}

func TestValidateCustomInstallTransitionPreservesExternalInstallations(t *testing.T) {
	err := ValidateCustomInstallTransition(
		&server.CaddyState{Management: server.CaddyManagementExternal},
		LifecycleStatus{Selected: &BinaryStatus{Path: "/usr/local/bin/caddy"}},
	)
	if err == nil || !strings.Contains(err.Error(), "externally managed") {
		t.Fatalf("expected external preservation error, got %v", err)
	}

	err = ValidateCustomInstallTransition(
		&server.CaddyState{
			Management: server.CaddyManagementPackage,
			Desired:    &server.CaddyDesired{Source: server.CaddySourcePackage},
		},
		LifecycleStatus{},
	)
	if err != nil {
		t.Fatalf("expected explicit package-to-custom transition to be allowed: %v", err)
	}
}

func TestValidateCustomAdoptionRequiresDocumentedAlternativesLayout(t *testing.T) {
	digest := strings.Repeat("a", 64)
	selectedPath := "/opt/caddy/custom/caddy"
	status := LifecycleStatus{
		Package: PackageStatus{
			Installed: true,
		},
		ServiceLoadState:   "loaded",
		ServiceActiveState: "active",
		ExecStartPath:      "/usr/bin/caddy",
		AdminAPIHealthy:    true,
		Selected: &BinaryStatus{
			SHA256:            digest,
			ModulesStructured: true,
		},
		Running: &BinaryStatus{SHA256: digest},
	}
	remote := &fakeCustomRemote{
		run: func(command string) (string, error) {
			switch command {
			case "dpkg-divert --truename /usr/bin/caddy":
				return "/usr/bin/caddy.default\n", nil
			case "readlink -e -- /usr/bin/caddy":
				return selectedPath + "\n", nil
			case "update-alternatives --query caddy":
				return "Name: caddy\nStatus: manual\nValue: " + selectedPath + "\n", nil
			default:
				return "", errors.New("unexpected command: " + command)
			}
		},
	}
	if err := ValidateCustomAdoption(remote, status); err != nil {
		t.Fatalf("expected documented custom layout to be adoptable: %v", err)
	}

	remote.run = func(command string) (string, error) {
		switch command {
		case "dpkg-divert --truename /usr/bin/caddy":
			return "/usr/bin/caddy\n", nil
		default:
			return "", errors.New("unexpected command: " + command)
		}
	}
	if err := ValidateCustomAdoption(remote, status); err == nil ||
		!strings.Contains(err.Error(), "not diverted") {
		t.Fatalf("expected undiverted layout rejection, got %v", err)
	}
}

func TestPrepareCustomAlternativePinsManualSelectionBeforeRegistration(t *testing.T) {
	digest := strings.Repeat("a", 64)
	stagingPath := "/tmp/verna-caddy-custom.ABC123/caddy"
	installedPath := CustomStoreRoot + "/" + digest + "/caddy"
	remote := &fakeCustomRemote{
		run: func(command string) (string, error) {
			switch command {
			case "dpkg-divert --truename /usr/bin/caddy":
				return "/usr/bin/caddy\n", nil
			case "readlink -e -- /usr/bin/caddy":
				return "/usr/bin/caddy.default\n", nil
			case "sha256sum -- " + shellQuote(installedPath):
				return digest + "  " + installedPath + "\n", nil
			default:
				return "", nil
			}
		},
	}

	previous, installed, err := prepareCustomAlternative(remote, &CustomCandidate{
		Path:   stagingPath,
		SHA256: digest,
	}, false)
	if err != nil {
		t.Fatalf("prepareCustomAlternative failed: %v", err)
	}
	if previous != "/usr/bin/caddy.default" || installed != installedPath {
		t.Fatalf("unexpected alternatives: previous=%q installed=%q", previous, installed)
	}

	manual := "update-alternatives --set caddy " + shellQuote("/usr/bin/caddy.default")
	register := "update-alternatives --install /usr/bin/caddy caddy " + shellQuote(installedPath) + " 50"
	manualIndex := slices.Index(remote.calls, manual)
	registerIndex := slices.Index(remote.calls, register)
	if manualIndex < 0 || registerIndex < 0 || manualIndex > registerIndex {
		t.Fatalf("manual selection must precede candidate registration: %v", remote.calls)
	}
}

func TestFindRollbackCandidateUsesActivationMarker(t *testing.T) {
	previousDigest := strings.Repeat("a", 64)
	currentDigest := strings.Repeat("b", 64)
	previousPath := CustomStoreRoot + "/" + previousDigest + "/caddy"
	currentPath := CustomStoreRoot + "/" + currentDigest + "/caddy"
	remote := &fakeCustomRemote{
		run: func(command string) (string, error) {
			switch command {
			case "readlink -e -- /usr/bin/caddy":
				return currentPath + "\n", nil
			case "if test -L " + shellQuote(customPreviousPath) + "; then readlink -e -- " + shellQuote(customPreviousPath) + "; fi":
				return previousPath + "\n", nil
			case shellQuote(previousPath) + " version":
				return "v2.10.2\n", nil
			case "sha256sum -- " + shellQuote(previousPath):
				return previousDigest + "  " + previousPath + "\n", nil
			case shellQuote(previousPath) + " list-modules --packages --versions --skip-standard --json":
				return "[]", nil
			case shellQuote(previousPath) + " build-info":
				return "go\tgo1.24.0\n", nil
			default:
				return "", errors.New("unexpected command: " + command)
			}
		},
	}

	candidate, err := findRollbackCandidate(remote)
	if err != nil {
		t.Fatalf("findRollbackCandidate failed: %v", err)
	}
	if candidate.Path != previousPath || candidate.SHA256 != previousDigest {
		t.Fatalf("unexpected rollback candidate: %#v", candidate)
	}
	for _, call := range remote.calls {
		if strings.HasPrefix(call, "find ") {
			t.Fatalf("activation marker should avoid mtime fallback: %v", remote.calls)
		}
	}
}

func TestValidateCandidateLoadsServiceEnvironmentWithoutCommandArguments(t *testing.T) {
	var command string
	remote := &fakeCustomRemote{
		run: func(value string) (string, error) {
			command = value
			return "", nil
		},
	}
	identity := serviceIdentity{PID: 42, UID: "999", GID: "998"}
	candidatePath := "/tmp/verna-caddy-custom.ABC123/caddy"
	snapshotPath := CustomSnapshotRoot + "/123-" + strings.Repeat("a", 64) + ".json"

	if err := validateCandidate(remote, identity, candidatePath, snapshotPath); err != nil {
		t.Fatalf("validateCandidate failed: %v", err)
	}
	for _, wanted := range []string{
		"/usr/bin/env -i /bin/bash",
		`exec 3< "$1"`,
		`exec 4< "$2"`,
		"/usr/bin/setpriv --reuid '999' --regid '998' --init-groups -- /bin/bash",
		`/proc/42/environ`,
		`/proc/42/cwd`,
		`/proc/self/fd/3`,
		`/proc/self/fd/4`,
		`export "$entry"`,
		`cd -P -- /proc/self/fd/4`,
		shellQuote(candidatePath) + " validate --config " + shellQuote(snapshotPath),
	} {
		if !strings.Contains(command, wanted) {
			t.Errorf("validation command does not contain %q: %s", wanted, command)
		}
	}
	if privilegeDrop := strings.Index(command, "/usr/bin/setpriv"); privilegeDrop < 0 ||
		privilegeDrop > strings.Index(command, `export "$entry"`) {
		t.Fatalf("service environment is imported before the privilege drop: %s", command)
	}
}

func TestDiscoverAutosavePathDropsPrivilegesBeforeImportingServiceContext(t *testing.T) {
	var command string
	remote := &fakeCustomRemote{
		run: func(value string) (string, error) {
			command = value
			return "/var/lib/caddy/.config/caddy/autosave.json\n", nil
		},
	}
	identity := serviceIdentity{PID: 42, UID: "999", GID: "998"}

	path, err := discoverAutosavePath(remote, identity)
	if err != nil {
		t.Fatalf("discoverAutosavePath failed: %v", err)
	}
	if path != "/var/lib/caddy/.config/caddy/autosave.json" {
		t.Fatalf("unexpected autosave path %q", path)
	}
	for _, wanted := range []string{
		"/usr/bin/env -i /bin/bash",
		`exec 3< "$1"`,
		`exec 4< "$2"`,
		"/usr/bin/setpriv --reuid '999' --regid '998' --init-groups -- /bin/bash",
		`/proc/42/environ`,
		`/proc/42/cwd`,
		`/proc/self/fd/3`,
		`/proc/self/fd/4`,
		`export "$entry"`,
		`cd -P -- /proc/self/fd/4`,
		"/usr/bin/caddy",
		`/usr/bin/readlink -m -- "$path"`,
	} {
		if !strings.Contains(command, wanted) {
			t.Errorf("autosave discovery command does not contain %q: %s", wanted, command)
		}
	}
	if privilegeDrop := strings.Index(command, "/usr/bin/setpriv"); privilegeDrop < 0 ||
		privilegeDrop > strings.Index(command, `export "$entry"`) {
		t.Fatalf("service environment is imported before the privilege drop: %s", command)
	}
}

func TestCanonicalConfigIgnoresJSONFormattingAndObjectOrder(t *testing.T) {
	a := []byte(`{"apps":{"http":{"servers":{}}},"admin":{"listen":"localhost:2019"}}`)
	b := []byte("{\n  \"admin\": {\"listen\": \"localhost:2019\"},\n  \"apps\": {\"http\": {\"servers\": {}}}\n}\n")
	if !configsEqual(a, b) {
		t.Fatal("semantically equal JSON configurations differ")
	}
	if configsEqual(a, []byte(`{"apps":{}}`)) {
		t.Fatal("different configurations compare equal")
	}
}

func TestApplyCustomCandidateRecoversPreviousBinaryWhenCommitFails(t *testing.T) {
	previousDigest := strings.Repeat("a", 64)
	candidateDigest := strings.Repeat("b", 64)
	previousPath := CustomStoreRoot + "/" + previousDigest + "/caddy"
	candidatePath := "/tmp/verna-caddy-custom.ABC123/caddy"
	installedPath := CustomStoreRoot + "/" + candidateDigest + "/caddy"
	snapshot := []byte(`{}`)
	runningDigestCalls := 0
	selectedPath := previousPath

	remote := &fakeCustomRemote{
		run: func(command string) (string, error) {
			switch command {
			case "systemctl show --property=MainPID --value -- " + shellQuote(PackageServiceName):
				runningDigestCalls++
				return "42\n", nil
			case "systemctl show --property=User --value -- " + shellQuote(PackageServiceName):
				return "caddy\n", nil
			case "systemctl show --property=Group --value -- " + shellQuote(PackageServiceName):
				return "caddy\n", nil
			case "id -u -- 'caddy'":
				return "999\n", nil
			case "getent group 'caddy' | cut -d: -f3":
				return "998\n", nil
			case "dpkg-divert --truename /usr/bin/caddy":
				return "/usr/bin/caddy.default\n", nil
			case "readlink -e -- /usr/bin/caddy":
				return selectedPath + "\n", nil
			case "sha256sum -- " + shellQuote(installedPath):
				return candidateDigest + "  " + installedPath + "\n", nil
			case "sha256sum -- '/proc/42/exe'":
				if runningDigestCalls <= 1 {
					return previousDigest + "  /proc/42/exe\n", nil
				}
				return candidateDigest + "  /proc/42/exe\n", nil
			case `dpkg-query -W -f='${Version}\n' caddy`:
				return "2.10.2\n", nil
			default:
				if strings.Contains(command, "verna-caddy-environ") {
					return "/var/lib/caddy/.config/caddy/autosave.json\n", nil
				}
				if command == "update-alternatives --set caddy "+shellQuote(previousPath) {
					selectedPath = previousPath
				}
				if command == "update-alternatives --set caddy "+shellQuote(installedPath) {
					selectedPath = installedPath
				}
				return "", nil
			}
		},
	}
	admin := &fakeCustomAdmin{snapshot: snapshot}
	state := &server.ServerState{
		Apps:         map[string]*server.AppState{},
		CaddyServers: map[string]*server.CaddyServerState{},
	}
	wait := func(admin customAdmin, expected []byte, requireEqual bool) error {
		live, err := admin.Snapshot()
		if err != nil {
			return err
		}
		if requireEqual && !configsEqual(expected, live) {
			return errors.New("config mismatch")
		}
		return nil
	}

	err := applyCustomCandidate(
		remote,
		admin,
		state,
		&CustomCandidate{
			Path:    candidatePath,
			SHA256:  candidateDigest,
			Version: "v2.11.3",
		},
		CustomApplyOptions{RootDir: "/var/lib/verna"},
		func(CustomInstallResult) error { return errors.New("state write failed") },
		wait,
	)
	if err == nil || !strings.Contains(err.Error(), "state write failed") ||
		!strings.Contains(err.Error(), "restored") {
		t.Fatalf("expected recovered commit failure, got %v", err)
	}
	reselectPrevious := "update-alternatives --set caddy " + shellQuote(previousPath)
	if countCall(remote.calls, reselectPrevious) < 2 {
		t.Fatalf("previous alternative was not reselected during recovery: %v", remote.calls)
	}
}

func TestApplyPackageAlternativeRecordsLastCustomBinaryForRollback(t *testing.T) {
	oldDigest := strings.Repeat("a", 64)
	previousDigest := strings.Repeat("b", 64)
	packageDigest := strings.Repeat("c", 64)
	oldPath := CustomStoreRoot + "/" + oldDigest + "/caddy"
	previousPath := CustomStoreRoot + "/" + previousDigest + "/caddy"
	selectedPath := previousPath
	snapshot := []byte(`{}`)
	markerCommand := "ln -sfn -- " + shellQuote(previousPath) + " " +
		shellQuote(customPreviousPath+".tmp") + " && mv -Tf -- " +
		shellQuote(customPreviousPath+".tmp") + " " + shellQuote(customPreviousPath)

	remote := &fakeCustomRemote{
		run: func(command string) (string, error) {
			switch command {
			case "dpkg-divert --truename /usr/bin/caddy":
				return "/usr/bin/caddy.default\n", nil
			case "'/usr/bin/caddy.default' version":
				return "v2.11.3\n", nil
			case "sha256sum -- '/usr/bin/caddy.default'":
				return packageDigest + "  /usr/bin/caddy.default\n", nil
			case "'/usr/bin/caddy.default' list-modules --packages --versions --skip-standard --json":
				return "[]", nil
			case "systemctl show --property=MainPID --value -- " + shellQuote(PackageServiceName):
				return "42\n", nil
			case "systemctl show --property=User --value -- " + shellQuote(PackageServiceName):
				return "caddy\n", nil
			case "systemctl show --property=Group --value -- " + shellQuote(PackageServiceName):
				return "caddy\n", nil
			case "id -u -- 'caddy'":
				return "999\n", nil
			case "getent group 'caddy' | cut -d: -f3":
				return "998\n", nil
			case "readlink -e -- /usr/bin/caddy":
				return selectedPath + "\n", nil
			case "update-alternatives --set caddy /usr/bin/caddy.default":
				selectedPath = "/usr/bin/caddy.default"
				return "", nil
			case "sha256sum -- '/proc/42/exe'":
				return packageDigest + "  /proc/42/exe\n", nil
			case "if test -L " + shellQuote(customPreviousPath) + "; then readlink -e -- " + shellQuote(customPreviousPath) + "; fi":
				return oldPath + "\n", nil
			default:
				if strings.Contains(command, "verna-caddy-environ") {
					return "/var/lib/caddy/.config/caddy/autosave.json\n", nil
				}
				return "", nil
			}
		},
	}
	admin := &fakeCustomAdmin{snapshot: snapshot}
	state := &server.ServerState{
		Apps:         map[string]*server.AppState{},
		CaddyServers: map[string]*server.CaddyServerState{},
	}
	wait := func(admin customAdmin, expected []byte, requireEqual bool) error {
		live, err := admin.Snapshot()
		if err != nil {
			return err
		}
		if requireEqual && !configsEqual(expected, live) {
			return errors.New("config mismatch")
		}
		return nil
	}
	committed := false

	err := applyPackageAlternative(remote, admin, state, "/var/lib/verna", func() error {
		if !slices.Contains(remote.calls, markerCommand) {
			return errors.New("rollback marker was not updated before commit")
		}
		committed = true
		return nil
	}, wait)
	if err != nil {
		t.Fatalf("applyPackageAlternative failed: %v", err)
	}
	if !committed {
		t.Fatal("package transition was not committed")
	}
	if !slices.Contains(remote.calls, markerCommand) {
		t.Fatalf("last custom alternative was not recorded: %v", remote.calls)
	}
}

func TestRecoverCustomActivationRestoresDiscoveredAutosaveWhenResumeFails(t *testing.T) {
	previousDigest := strings.Repeat("a", 64)
	previousPath := CustomStoreRoot + "/" + previousDigest + "/caddy"
	snapshot := []byte(`{"apps":{}}`)
	snapshotPath := CustomSnapshotRoot + "/123-" + previousDigest + ".json"
	autosavePath := "/var/lib/caddy/.config/caddy/autosave.json"
	restarts := 0
	remote := &fakeCustomRemote{
		run: func(command string) (string, error) {
			switch command {
			case "update-alternatives --set caddy " + shellQuote(previousPath):
				return "", nil
			case "systemctl restart " + shellQuote(PackageServiceName):
				restarts++
				if restarts == 1 {
					return "", errors.New("resume rejected autosave")
				}
				return "", nil
			default:
				return "", nil
			}
		},
	}
	admin := &fakeCustomAdmin{snapshot: snapshot}
	wait := func(_ customAdmin, _ []byte, _ bool) error { return nil }
	recovery := recoveryArtifact{
		identity:     serviceIdentity{UID: "999", GID: "998"},
		snapshotPath: snapshotPath,
		autosavePath: autosavePath,
	}

	err := recoverCustomActivation(remote, admin, previousPath, snapshot, recovery, wait, false)
	if err != nil {
		t.Fatalf("expected autosave fallback recovery to succeed, got %v", err)
	}
	if restarts != 2 {
		t.Fatalf("expected restart retry after autosave restore, got %d", restarts)
	}
	restoreCommand := "install -m 0600 -o '999' -g '998' -- " +
		shellQuote(snapshotPath) + " " + shellQuote(autosavePath)
	if !slices.Contains(remote.calls, restoreCommand) {
		t.Fatalf("autosave snapshot was not restored: %v", remote.calls)
	}
}

func countCall(calls []string, wanted string) int {
	count := 0
	for _, call := range calls {
		if call == wanted {
			count++
		}
	}
	return count
}
