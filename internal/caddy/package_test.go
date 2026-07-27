package caddy

import (
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/verna/internal/server"
)

const officialStableSource = `# Source: Caddy
deb [signed-by=/usr/share/keyrings/caddy-stable-archive-keyring.gpg] https://dl.cloudsmith.io/public/caddy/stable/deb/debian any-version main
deb-src [signed-by=/usr/share/keyrings/caddy-stable-archive-keyring.gpg] https://dl.cloudsmith.io/public/caddy/stable/deb/debian any-version main
`

type fakePackageRemote struct {
	outputs map[string]string
	errors  map[string]error
	calls   []string
	uploads map[string]string
}

func (f *fakePackageRemote) Run(command string) (string, error) {
	f.calls = append(f.calls, command)
	if err := f.errors[command]; err != nil {
		return "", err
	}
	return f.outputs[command], nil
}

func (f *fakePackageRemote) Upload(reader io.Reader, path string) error {
	content, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	if f.uploads == nil {
		f.uploads = make(map[string]string)
	}
	f.uploads[path] = string(content)
	return nil
}

func newSuccessfulPackageRemote() *fakePackageRemote {
	const stagingDir = "/tmp/verna-caddy-package.Ab12Cd"
	return &fakePackageRemote{
		outputs: map[string]string{
			"mktemp -d /tmp/verna-caddy-package.XXXXXX":     stagingDir + "\n",
			"cat -- '" + stagingDir + "/caddy-stable.list'": officialStableSource,
			"apt-config dump": `
APT::Periodic::Enable "1";
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
Unattended-Upgrade::Allowed-Origins:: "Ubuntu:noble";
Unattended-Upgrade::Allowed-Origins:: "cloudsmith/caddy/stable:any-version";
`,
		},
		errors: make(map[string]error),
	}
}

func TestReconcilePackageFoundationUsesOfficialRepositoryAndAdditivePolicy(t *testing.T) {
	remote := newSuccessfulPackageRemote()
	if err := ReconcilePackageFoundation(remote, PackageFoundationOptions{
		PreventCaddyfileServiceStart: true,
	}, nil); err != nil {
		t.Fatalf("ReconcilePackageFoundation failed: %v", err)
	}

	for _, command := range []string{
		"DEBIAN_FRONTEND=noninteractive apt-get install -y debian-keyring debian-archive-keyring apt-transport-https curl gnupg unattended-upgrades",
		"curl --proto '=https' --tlsv1.2 -fsSL 'https://dl.cloudsmith.io/public/caddy/stable/gpg.key' -o '/tmp/verna-caddy-package.Ab12Cd/caddy-stable.gpg.key'",
		"apt-get update",
		"systemctl mask --runtime caddy.service",
		"DEBIAN_FRONTEND=noninteractive apt-get install -y caddy",
		"systemctl unmask --runtime caddy.service",
		"systemctl disable --now caddy.service",
		"DPKG_MAINTSCRIPT_PACKAGE=caddy deb-systemd-helper update-state caddy.service >/dev/null",
		"systemctl enable --now caddy-api.service",
		"systemctl enable --now apt-daily.timer apt-daily-upgrade.timer",
		"unattended-upgrade --dry-run --debug",
		"rm -r -- '/tmp/verna-caddy-package.Ab12Cd'",
	} {
		if !slices.Contains(remote.calls, command) {
			t.Errorf("expected command %q; calls: %#v", command, remote.calls)
		}
	}
	maskIndex := slices.Index(remote.calls, "systemctl mask --runtime caddy.service")
	installIndex := slices.Index(remote.calls, "DEBIAN_FRONTEND=noninteractive apt-get install -y caddy")
	unmaskIndex := slices.Index(remote.calls, "systemctl unmask --runtime caddy.service")
	if !(maskIndex < installIndex && installIndex < unmaskIndex) {
		t.Fatalf("temporary service mask did not surround package installation: %#v", remote.calls)
	}

	uploaded := remote.uploads["/tmp/verna-caddy-package.Ab12Cd/52verna-caddy"]
	if uploaded != caddyAutomaticUpdatesConfig {
		t.Fatalf("unexpected unattended-upgrades policy:\n%s", uploaded)
	}
	if strings.Contains(uploaded, "Ubuntu:noble") {
		t.Fatal("Verna policy must not duplicate or overwrite distribution origins")
	}
}

func TestReconcilePackageFoundationRejectsUnexpectedRepositoryDefinition(t *testing.T) {
	remote := newSuccessfulPackageRemote()
	remote.outputs["cat -- '/tmp/verna-caddy-package.Ab12Cd/caddy-stable.list'"] =
		"deb https://attacker.invalid/caddy stable main\n"

	err := ReconcilePackageFoundation(remote, PackageFoundationOptions{}, nil)
	if err == nil || !strings.Contains(err.Error(), "unexpected active line") {
		t.Fatalf("expected repository validation failure, got %v", err)
	}
	if slices.Contains(remote.calls, "apt-get update") {
		t.Fatal("apt-get update must not run with an unvalidated repository definition")
	}
	if !slices.Contains(remote.calls, "rm -r -- '/tmp/verna-caddy-package.Ab12Cd'") {
		t.Fatal("staging directory was not cleaned after validation failure")
	}
}

func TestReconcilePackageFoundationRejectsUnsafeStagingPath(t *testing.T) {
	remote := newSuccessfulPackageRemote()
	remote.outputs["mktemp -d /tmp/verna-caddy-package.XXXXXX"] = "/tmp\n"

	err := ReconcilePackageFoundation(remote, PackageFoundationOptions{}, nil)
	if err == nil || !strings.Contains(err.Error(), "unsafe") {
		t.Fatalf("expected unsafe staging path failure, got %v", err)
	}
	for _, call := range remote.calls {
		if strings.HasPrefix(call, "rm ") {
			t.Fatalf("must not clean an unvalidated path: %q", call)
		}
	}
}

func TestReconcilePackageFoundationRequiresEffectiveOrigin(t *testing.T) {
	remote := newSuccessfulPackageRemote()
	remote.outputs["apt-config dump"] = `
APT::Periodic::Enable "1";
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
Unattended-Upgrade::Allowed-Origins:: "example.com/cloudsmith/caddy/stable:any-version";
`

	err := ReconcilePackageFoundation(remote, PackageFoundationOptions{}, nil)
	if err == nil || !strings.Contains(err.Error(), "does not allow") {
		t.Fatalf("expected exact origin validation failure, got %v", err)
	}
}

func TestReconcilePackageFoundationRestartsActiveAPIServiceForChangedBinary(t *testing.T) {
	remote := newSuccessfulPackageRemote()
	remote.outputs["systemctl show --property=ActiveState --value -- caddy-api.service"] = "active\n"
	remote.outputs["systemctl show --property=MainPID --value -- caddy-api.service"] = "77\n"
	remote.outputs["sha256sum -- '/usr/bin/caddy'"] = strings.Repeat("a", 64) + "  /usr/bin/caddy\n"
	remote.outputs["sha256sum -- '/proc/77/exe'"] = strings.Repeat("b", 64) + "  /proc/77/exe\n"

	if err := ReconcilePackageFoundation(remote, PackageFoundationOptions{}, nil); err != nil {
		t.Fatalf("ReconcilePackageFoundation failed: %v", err)
	}

	installIndex := slices.Index(remote.calls, "DEBIAN_FRONTEND=noninteractive apt-get install -y caddy")
	restartIndex := slices.Index(remote.calls, "systemctl restart caddy-api.service")
	if installIndex < 0 || restartIndex <= installIndex {
		t.Fatalf("API service was not restarted after applying the package: %#v", remote.calls)
	}
}

func TestReconcilePackageFoundationDoesNotRestartCurrentAPIService(t *testing.T) {
	remote := newSuccessfulPackageRemote()
	digest := strings.Repeat("a", 64)
	remote.outputs["systemctl show --property=ActiveState --value -- caddy-api.service"] = "active\n"
	remote.outputs["systemctl show --property=MainPID --value -- caddy-api.service"] = "77\n"
	remote.outputs["sha256sum -- '/usr/bin/caddy'"] = digest + "  /usr/bin/caddy\n"
	remote.outputs["sha256sum -- '/proc/77/exe'"] = digest + "  /proc/77/exe\n"

	if err := ReconcilePackageFoundation(remote, PackageFoundationOptions{}, nil); err != nil {
		t.Fatalf("ReconcilePackageFoundation failed: %v", err)
	}
	if slices.Contains(remote.calls, "systemctl restart caddy-api.service") {
		t.Fatalf("current API service was restarted unnecessarily: %#v", remote.calls)
	}
}

func TestValidateFreshPackageInstallTransition(t *testing.T) {
	t.Run("fresh external host", func(t *testing.T) {
		err := ValidateFreshPackageInstall(
			&server.CaddyState{Management: server.CaddyManagementExternal},
			LifecycleStatus{},
		)
		if err != nil {
			t.Fatalf("fresh install was rejected: %v", err)
		}
	})

	t.Run("existing external binary", func(t *testing.T) {
		err := ValidateFreshPackageInstall(
			&server.CaddyState{Management: server.CaddyManagementExternal},
			LifecycleStatus{Selected: &BinaryStatus{Path: "/opt/caddy"}},
		)
		if err == nil || !strings.Contains(err.Error(), "externally managed") {
			t.Fatalf("expected external preservation error, got %v", err)
		}
	})

	t.Run("existing admin endpoint", func(t *testing.T) {
		err := ValidateFreshPackageInstall(
			&server.CaddyState{Management: server.CaddyManagementExternal},
			LifecycleStatus{AdminAPIHealthy: true},
		)
		if err == nil || !strings.Contains(err.Error(), "externally managed") {
			t.Fatalf("expected healthy external admin endpoint to block install, got %v", err)
		}
	})

	t.Run("existing enabled Caddyfile unit", func(t *testing.T) {
		err := ValidateFreshPackageInstall(
			&server.CaddyState{Management: server.CaddyManagementExternal},
			LifecycleStatus{Package: PackageStatus{CaddyfileServiceEnabled: true}},
		)
		if err == nil || !strings.Contains(err.Error(), "externally managed") {
			t.Fatalf("expected enabled external unit to block install, got %v", err)
		}
	})

	t.Run("existing active Caddyfile unit", func(t *testing.T) {
		err := ValidateFreshPackageInstall(
			&server.CaddyState{Management: server.CaddyManagementExternal},
			LifecycleStatus{Package: PackageStatus{CaddyfileServiceActive: true}},
		)
		if err == nil || !strings.Contains(err.Error(), "externally managed") {
			t.Fatalf("expected active external unit to block install, got %v", err)
		}
	})

	t.Run("retry interrupted package install", func(t *testing.T) {
		err := ValidateFreshPackageInstall(
			&server.CaddyState{
				Management: server.CaddyManagementPackage,
				Desired:    &server.CaddyDesired{Source: server.CaddySourcePackage},
			},
			LifecycleStatus{Package: PackageStatus{Installed: true}},
		)
		if err != nil {
			t.Fatalf("package retry was rejected: %v", err)
		}
	})

	t.Run("custom mode", func(t *testing.T) {
		err := ValidateFreshPackageInstall(
			&server.CaddyState{Management: server.CaddyManagementCustom},
			LifecycleStatus{},
		)
		if err == nil || !strings.Contains(err.Error(), "custom-managed") {
			t.Fatalf("expected custom transition error, got %v", err)
		}
	})
}

func TestPackageBootstrapMaskRequiredUsesObservedPackageState(t *testing.T) {
	if !PackageBootstrapMaskRequired(LifecycleStatus{}) {
		t.Fatal("an interrupted install without a package must retain the bootstrap mask")
	}
	if PackageBootstrapMaskRequired(LifecycleStatus{
		Package: PackageStatus{Installed: true},
	}) {
		t.Fatal("an installed package must not be treated as a first package install")
	}
}

func TestValidatePackageAdoption(t *testing.T) {
	healthy := LifecycleStatus{
		ServiceLoadState:   "loaded",
		ServiceActiveState: "active",
		ExecStartPath:      "/usr/bin/caddy",
		AdminAPIHealthy:    true,
		Package:            PackageStatus{Installed: true},
	}
	if err := ValidatePackageAdoption(healthy); err != nil {
		t.Fatalf("valid package adoption rejected: %v", err)
	}

	healthy.ExecStartPath = "/usr/local/bin/caddy"
	if err := ValidatePackageAdoption(healthy); err == nil ||
		!strings.Contains(err.Error(), "does not execute /usr/bin/caddy") {
		t.Fatalf("expected package layout rejection, got %v", err)
	}
}

func TestVerifyPackageBinaryOwnership(t *testing.T) {
	runner := &fakeCommandRunner{
		outputs: map[string]string{
			"dpkg-query -S /usr/bin/caddy":             "caddy: /usr/bin/caddy\n",
			"dpkg-divert --listpackage /usr/bin/caddy": "",
			"readlink -e -- /usr/bin/caddy":            "/usr/bin/caddy\n",
		},
		errors: map[string]error{},
	}
	if err := VerifyPackageBinaryOwnership(runner); err != nil {
		t.Fatalf("package-owned binary rejected: %v", err)
	}

	runner.outputs["dpkg-query -S /usr/bin/caddy"] = "other: /usr/bin/caddy\n"
	if err := VerifyPackageBinaryOwnership(runner); err == nil {
		t.Fatal("expected non-Caddy package ownership to be rejected")
	}

	runner.errors["dpkg-query -S /usr/bin/caddy"] = errors.New("not owned")
	if err := VerifyPackageBinaryOwnership(runner); err == nil {
		t.Fatal("expected dpkg query failure")
	}
}

func TestVerifyPackageBinaryOwnershipRejectsDiversionAndAlternative(t *testing.T) {
	runner := &fakeCommandRunner{
		outputs: map[string]string{
			"dpkg-query -S /usr/bin/caddy":             "local diversion from: /usr/bin/caddy\nlocal diversion to: /usr/bin/caddy.default\ncaddy: /usr/bin/caddy\n",
			"dpkg-divert --listpackage /usr/bin/caddy": "LOCAL\n",
			"readlink -e -- /usr/bin/caddy":            "/usr/bin/caddy\n",
		},
		errors: map[string]error{},
	}
	if err := VerifyPackageBinaryOwnership(runner); err == nil ||
		!strings.Contains(err.Error(), "diverted") {
		t.Fatalf("expected diverted binary to be rejected, got %v", err)
	}

	runner.outputs["dpkg-query -S /usr/bin/caddy"] = "caddy: /usr/bin/caddy\n"
	runner.outputs["dpkg-divert --listpackage /usr/bin/caddy"] = ""
	runner.outputs["readlink -e -- /usr/bin/caddy"] = "/usr/local/bin/caddy.custom\n"
	if err := VerifyPackageBinaryOwnership(runner); err == nil ||
		!strings.Contains(err.Error(), "package payload") {
		t.Fatalf("expected alternative binary to be rejected, got %v", err)
	}
}

func TestPackageAlternativeTransitionRequiredDetectsInterruptedSwitch(t *testing.T) {
	customPath := CustomStoreRoot + "/" + strings.Repeat("a", 64) + "/caddy"
	runner := &fakePackageRemote{
		outputs: map[string]string{
			"dpkg-divert --truename /usr/bin/caddy": "/usr/bin/caddy.default\n",
			"readlink -e -- /usr/bin/caddy":         customPath + "\n",
		},
		errors: map[string]error{},
	}
	required, err := PackageAlternativeTransitionRequired(runner)
	if err != nil {
		t.Fatalf("PackageAlternativeTransitionRequired failed: %v", err)
	}
	if !required {
		t.Fatal("expected diverted custom selection to require transition resumption")
	}

	runner.outputs["readlink -e -- /usr/bin/caddy"] = "/usr/bin/caddy.default\n"
	required, err = PackageAlternativeTransitionRequired(runner)
	if err != nil {
		t.Fatalf("completed package transition was rejected: %v", err)
	}
	if required {
		t.Fatal("completed package transition was reported as pending")
	}

	runner.outputs["dpkg-divert --truename /usr/bin/caddy"] = "/usr/bin/caddy\n"
	delete(runner.outputs, "readlink -e -- /usr/bin/caddy")
	required, err = PackageAlternativeTransitionRequired(runner)
	if err != nil {
		t.Fatalf("undiverted package layout was rejected: %v", err)
	}
	if required {
		t.Fatal("undiverted package layout was reported as a custom transition")
	}
}

func TestValidatePackageAlternativeSelectionRejectsSelectedCustomBinary(t *testing.T) {
	customPath := CustomStoreRoot + "/" + strings.Repeat("a", 64) + "/caddy"
	runner := &fakePackageRemote{
		outputs: map[string]string{
			"dpkg-divert --truename /usr/bin/caddy": "/usr/bin/caddy.default\n",
			"readlink -e -- /usr/bin/caddy":         customPath + "\n",
		},
		errors: map[string]error{},
	}
	if err := ValidatePackageAlternativeSelection(runner); err == nil ||
		!strings.Contains(err.Error(), "official Caddy package alternative is not selected") {
		t.Fatalf("expected custom selection rejection, got %v", err)
	}

	runner.outputs["readlink -e -- /usr/bin/caddy"] = "/usr/bin/caddy.default\n"
	if err := ValidatePackageAlternativeSelection(runner); err != nil {
		t.Fatalf("selected diverted package payload was rejected: %v", err)
	}
}

func TestValidatePackageLifecycleRequiresActivatedUpdatePolicy(t *testing.T) {
	digest := strings.Repeat("a", 64)
	status := LifecycleStatus{
		ServiceLoadState:   "loaded",
		ServiceActiveState: "active",
		ExecStartPath:      "/usr/bin/caddy",
		AdminAPIHealthy:    true,
		Package: PackageStatus{
			Installed:                   true,
			RepositoryConfigured:        true,
			UnattendedUpgradesInstalled: true,
			SchedulerEnabled:            true,
			TimersEnabled:               true,
			OriginAllowed:               true,
		},
		Selected: &BinaryStatus{
			Version:           "v2.10.2",
			SHA256:            digest,
			ModulesStructured: true,
		},
		Running: &BinaryStatus{SHA256: digest},
	}
	if err := ValidatePackageLifecycle(status); err != nil {
		t.Fatalf("healthy package lifecycle rejected: %v", err)
	}

	status.Package.TimersEnabled = false
	if err := ValidatePackageLifecycle(status); err == nil ||
		!strings.Contains(err.Error(), "timers") {
		t.Fatalf("expected timer verification failure, got %v", err)
	}

	status.Package.TimersEnabled = true
	status.Package.CaddyfileServiceEnabled = true
	if err := ValidatePackageLifecycle(status); err == nil ||
		!strings.Contains(err.Error(), "caddy.service is still enabled") {
		t.Fatalf("expected mutually exclusive unit verification failure, got %v", err)
	}
}
