package caddy

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/verna/internal/server"
)

type fakeCommandRunner struct {
	outputs map[string]string
	errors  map[string]error
	calls   []string
}

func (f *fakeCommandRunner) Run(command string) (string, error) {
	f.calls = append(f.calls, command)
	if err := f.errors[command]; err != nil {
		return "", err
	}
	if output, ok := f.outputs[command]; ok {
		return output, nil
	}
	return "", errors.New("not available")
}

func TestParseExecStartPath(t *testing.T) {
	got, err := parseExecStartPath(`{ path=/usr/bin/caddy ; argv[]=/usr/bin/caddy run --environ --resume ; ignore_errors=no ; }`)
	if err != nil {
		t.Fatalf("parseExecStartPath failed: %v", err)
	}
	if got != "/usr/bin/caddy" {
		t.Fatalf("expected /usr/bin/caddy, got %q", got)
	}

	got, err = parseExecStartPath(`{ path=/opt/Caddy\x20Build/caddy ; argv[]=/opt/Caddy\x20Build/caddy run ; }`)
	if err != nil {
		t.Fatalf("parseExecStartPath with escape failed: %v", err)
	}
	if got != "/opt/Caddy Build/caddy" {
		t.Fatalf("expected decoded path, got %q", got)
	}
}

func TestParseModuleJSON(t *testing.T) {
	modules, err := parseModuleJSON(`[
		{"module_name":"http.handlers.reverse_proxy","module_type":"standard","version":"v2.11.3","package_url":"github.com/caddyserver/caddy/v2"},
		{"module_name":"dns.providers.cloudflare","module_type":"non-standard","version":"v0.2.2","package_url":"github.com/caddy-dns/cloudflare"}
	]`)
	if err != nil {
		t.Fatalf("parseModuleJSON failed: %v", err)
	}
	if len(modules) != 1 {
		t.Fatalf("expected one non-standard module, got %#v", modules)
	}
	if modules[0].Package != "github.com/caddy-dns/cloudflare" || modules[0].Version != "v0.2.2" {
		t.Fatalf("unexpected module: %#v", modules[0])
	}
}

func TestInspectLifecycleFallsBackWhenStructuredModulesUnsupported(t *testing.T) {
	runner := &fakeCommandRunner{
		outputs: map[string]string{
			"command -v caddy":                    "/usr/local/bin/caddy\n",
			"'/usr/local/bin/caddy' version":      "v2.8.4 h1:example\n",
			"sha256sum -- '/usr/local/bin/caddy'": strings.Repeat("a", 64) + "  /usr/local/bin/caddy\n",
		},
		errors: map[string]error{
			"'/usr/local/bin/caddy' list-modules --packages --versions --skip-standard --json": errors.New("unknown flag: --json"),
		},
	}

	status := inspectLifecycleCommands(runner, &server.CaddyState{Management: server.CaddyManagementExternal})
	if status.Selected == nil {
		t.Fatal("expected selected binary details")
	}
	if status.Selected.Version != "v2.8.4" {
		t.Fatalf("expected parsed version v2.8.4, got %q", status.Selected.Version)
	}
	if status.Selected.ModulesStructured {
		t.Fatal("expected structured module details to be unavailable")
	}
	if !strings.Contains(status.Selected.ModulesError, "unknown flag") {
		t.Fatalf("expected graceful module limitation, got %q", status.Selected.ModulesError)
	}
}

func TestInspectLifecycleDiscoversExternalServiceFromAdminListener(t *testing.T) {
	digest := strings.Repeat("a", 64)
	runner := &fakeCommandRunner{
		outputs: map[string]string{
			`ss -H -ltnp 'sport = :2019'`: `LISTEN 0 4096 127.0.0.1:2019 0.0.0.0:* users:(("caddy",pid=77,fd=7))`,
			"cat /proc/77/cgroup":         "0::/system.slice/my-caddy.service\n",
			"systemctl show --property=LoadState --value -- 'my-caddy.service'":            "loaded\n",
			"systemctl show --property=ActiveState --value -- 'my-caddy.service'":          "active\n",
			"systemctl show --property=ExecStart --value -- 'my-caddy.service'":            "{ path=/opt/caddy/caddy ; argv[]=/opt/caddy/caddy run --resume ; }\n",
			"systemctl show --property=MainPID --value -- 'my-caddy.service'":              "77\n",
			"'/opt/caddy/caddy' version":                                                   "v2.11.3\n",
			"sha256sum -- '/opt/caddy/caddy'":                                              digest + "  /opt/caddy/caddy\n",
			"'/opt/caddy/caddy' list-modules --packages --versions --skip-standard --json": `[]`,
			"'/proc/77/exe' version":                                                       "v2.11.3\n",
			"sha256sum -- '/proc/77/exe'":                                                  digest + "  /proc/77/exe\n",
		},
		errors: map[string]error{},
	}

	status := inspectLifecycleCommands(runner, &server.CaddyState{Management: server.CaddyManagementExternal})
	if status.Service != "" {
		t.Fatalf("discovery must not turn an observed unit into configured state, got %q", status.Service)
	}
	if status.ObservedService != "my-caddy.service" {
		t.Fatalf("expected discovered service, got %q", status.ObservedService)
	}
	if status.ExecStartPath != "/opt/caddy/caddy" || status.MainPID != 77 {
		t.Fatalf("expected discovered ExecStart and PID, got %#v", status)
	}
	if status.Running == nil || status.Running.SHA256 != digest {
		t.Fatalf("expected running image details, got %#v", status.Running)
	}
	if len(status.InspectionErrors) != 0 {
		t.Fatalf("unexpected inspection errors: %v", status.InspectionErrors)
	}
}

func TestInspectLifecycleSurfacesExternalProcessDiscoveryFailure(t *testing.T) {
	runner := &fakeCommandRunner{
		outputs: map[string]string{
			"command -v caddy":                    "/usr/local/bin/caddy\n",
			"'/usr/local/bin/caddy' version":      "v2.11.3\n",
			"sha256sum -- '/usr/local/bin/caddy'": strings.Repeat("a", 64) + "  /usr/local/bin/caddy\n",
			"'/usr/local/bin/caddy' list-modules --packages --versions --skip-standard --json": `[]`,
		},
		errors: map[string]error{
			`ss -H -ltnp 'sport = :2019'`: errors.New("ss: command not found"),
		},
	}

	status := inspectLifecycleCommands(runner, &server.CaddyState{Management: server.CaddyManagementExternal})
	if status.Running != nil {
		t.Fatalf("expected no running image without a discovered PID, got %#v", status.Running)
	}
	if len(status.InspectionErrors) == 0 ||
		!strings.Contains(status.InspectionErrors[0], "ss: command not found") {
		t.Fatalf("expected process discovery limitation, got %v", status.InspectionErrors)
	}
}

func TestDiscoverAdminProcessRequiresListenerPID(t *testing.T) {
	runner := &fakeCommandRunner{
		outputs: map[string]string{
			`ss -H -ltnp 'sport = :2019'`: "LISTEN 0 4096 127.0.0.1:2019 0.0.0.0:*\n",
		},
		errors: map[string]error{},
	}

	pid, serviceName, err := discoverAdminProcess(runner)
	if err == nil || !strings.Contains(err.Error(), "did not report a PID") {
		t.Fatalf("expected missing listener PID error, got pid=%d service=%q err=%v", pid, serviceName, err)
	}
}

func TestInspectLifecycleInspectsRunningModulesOnlyWhenDigestDiffers(t *testing.T) {
	selectedDigest := strings.Repeat("a", 64)
	runningDigest := strings.Repeat("b", 64)
	runner := &fakeCommandRunner{
		outputs: map[string]string{
			"systemctl show --property=LoadState --value -- 'caddy-api.service'":   "loaded\n",
			"systemctl show --property=ActiveState --value -- 'caddy-api.service'": "active\n",
			"systemctl show --property=ExecStart --value -- 'caddy-api.service'":   "{ path=/usr/bin/caddy ; argv[]=/usr/bin/caddy run --resume ; }\n",
			"systemctl show --property=MainPID --value -- 'caddy-api.service'":     "42\n",
			"'/usr/bin/caddy' version":      "v2.11.3\n",
			"sha256sum -- '/usr/bin/caddy'": selectedDigest + "  /usr/bin/caddy\n",
			"'/usr/bin/caddy' list-modules --packages --versions --skip-standard --json": `[]`,
			"'/proc/42/exe' version":      "v2.10.2\n",
			"sha256sum -- '/proc/42/exe'": runningDigest + "  /proc/42/exe\n",
			"'/proc/42/exe' list-modules --packages --versions --skip-standard --json": `[{"module_name":"dns.providers.route53","module_type":"non-standard","version":"v1.1.0","package_url":"github.com/caddy-dns/route53"}]`,
		},
		errors: map[string]error{},
	}

	status := inspectLifecycleCommands(runner, &server.CaddyState{
		Management: server.CaddyManagementPackage,
		Service:    "caddy-api.service",
		Desired:    &server.CaddyDesired{Source: server.CaddySourcePackage, CaddyVersion: "stable"},
	})
	if status.Running == nil || status.Running.Version != "v2.10.2" {
		t.Fatalf("running image not inspected: %#v", status.Running)
	}
	if len(status.Running.Modules) != 1 || status.Running.Modules[0].Package != "github.com/caddy-dns/route53" {
		t.Fatalf("running modules not inspected: %#v", status.Running.Modules)
	}
	runningModulesCommand := "'/proc/42/exe' list-modules --packages --versions --skip-standard --json"
	if !slices.Contains(runner.calls, runningModulesCommand) {
		t.Fatalf("expected running module inspection; calls: %#v", runner.calls)
	}
}

func TestDetectLifecycleDriftAcrossModes(t *testing.T) {
	healthyExternal := LifecycleStatus{AdminAPIHealthy: true}
	if drift := DetectLifecycleDrift(&server.CaddyState{Management: server.CaddyManagementExternal}, healthyExternal); len(drift) != 0 {
		t.Fatalf("unexpected external drift: %v", drift)
	}

	packageState := &server.CaddyState{
		Management: server.CaddyManagementPackage,
		Desired: &server.CaddyDesired{
			Source:       server.CaddySourcePackage,
			CaddyVersion: "stable",
		},
	}
	drift := DetectLifecycleDrift(packageState, healthyExternal)
	if !containsDrift(drift, "no successful installation receipt") {
		t.Fatalf("expected desired/installed drift, got %v", drift)
	}

	customState := &server.CaddyState{
		Management: server.CaddyManagementCustom,
		Desired: &server.CaddyDesired{
			Source:       server.CaddySourceBinary,
			CaddyVersion: "v2.11.3",
			BinarySHA256: strings.Repeat("d", 64),
			Modules:      []string{"github.com/caddy-dns/cloudflare@v0.2.2"},
		},
		Installed: &server.CaddyInstalled{
			CaddyVersion: "v2.11.3",
			ResolvedModules: []server.CaddyModule{{
				Package: "github.com/caddy-dns/cloudflare",
				Version: "v0.2.1",
			}},
			BinarySHA256: strings.Repeat("a", 64),
		},
	}
	drift = DetectLifecycleDrift(customState, LifecycleStatus{
		AdminAPIHealthy: true,
		Selected:        &BinaryStatus{Version: "v2.11.3", SHA256: strings.Repeat("b", 64)},
		Running:         &BinaryStatus{Version: "v2.11.2", SHA256: strings.Repeat("c", 64)},
	})
	for _, expected := range []string{
		"resolved to v0.2.1",
		"desired binary digest differs",
		"selected binary digest differs",
		"running binary digest differs",
	} {
		if !containsDrift(drift, expected) {
			t.Errorf("expected drift containing %q, got %v", expected, drift)
		}
	}
}

func TestInspectPackageHonorsGlobalPeriodicDisable(t *testing.T) {
	runner := &fakeCommandRunner{
		outputs: map[string]string{
			"apt-config dump": `
APT::Periodic::Enable "0";
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
`,
		},
		errors: map[string]error{},
	}

	status := inspectPackage(runner)
	if status.SchedulerEnabled {
		t.Fatal("expected global APT::Periodic::Enable=0 to disable the scheduler")
	}
}

func TestInspectPackagePeriodicDefaultsAndIntervals(t *testing.T) {
	runner := &fakeCommandRunner{
		outputs: map[string]string{
			"apt-config dump": `
APT::Periodic::Update-Package-Lists "2";
APT::Periodic::Unattended-Upgrade "always";
`,
			`dpkg-query -W -f='${Status}\n' unattended-upgrades`:           "install ok installed\n",
			"systemctl is-enabled apt-daily.timer apt-daily-upgrade.timer": "enabled\nenabled\n",
		},
		errors: map[string]error{},
	}

	status := inspectPackage(runner)
	if !status.SchedulerEnabled {
		t.Fatal("expected missing global switch to default enabled and positive task intervals to be active")
	}
	if !status.UnattendedUpgradesInstalled || !status.TimersEnabled {
		t.Fatalf("expected package and timers to be detected, got %#v", status)
	}
}

func TestInspectPackageRequiresExactAllowedOrigin(t *testing.T) {
	runner := &fakeCommandRunner{
		outputs: map[string]string{
			"apt-config dump": `
Unattended-Upgrade::Allowed-Origins:: "example.com/cloudsmith/caddy/stable:any-version";
`,
		},
		errors: map[string]error{},
	}
	if status := inspectPackage(runner); status.OriginAllowed {
		t.Fatal("lookalike origin must not satisfy the Caddy update policy")
	}

	runner.outputs["apt-config dump"] = `
Unattended-Upgrade::Allowed-Origins:: "cloudsmith/caddy/stable:any-version";
`
	if status := inspectPackage(runner); !status.OriginAllowed {
		t.Fatal("expected exact Caddy stable origin to be allowed")
	}
}

func TestInspectPackageUsesOnlyActiveAPTRepositoryTargets(t *testing.T) {
	const indexTargetsCommand = `apt-get indextargets --no-release-info --format '$(SITE)'`

	t.Run("active stable repository", func(t *testing.T) {
		runner := &fakeCommandRunner{
			outputs: map[string]string{
				indexTargetsCommand: "https://dl.cloudsmith.io/public/caddy/stable/deb/debian\n",
			},
			errors: map[string]error{},
		}
		if status := inspectPackage(runner); !status.RepositoryConfigured {
			t.Fatal("expected active Caddy stable repository target to be detected")
		}
	})

	t.Run("commented or disabled source", func(t *testing.T) {
		runner := &fakeCommandRunner{
			outputs: map[string]string{
				indexTargetsCommand: "https://archive.ubuntu.com/ubuntu\n",
				// The old raw grep would have treated this as active. APT's
				// parsed targets correctly omit it.
				`grep -Rhs 'dl.cloudsmith.io/public/caddy/stable' /etc/apt/sources.list /etc/apt/sources.list.d 2>/dev/null`: "deb https://dl.cloudsmith.io/public/caddy/stable/deb/debian any-version main\n",
			},
			errors: map[string]error{},
		}
		status := inspectPackage(runner)
		if status.RepositoryConfigured {
			t.Fatal("expected repository absent from APT's active targets to be reported unconfigured")
		}
		for _, call := range runner.calls {
			if strings.HasPrefix(call, "grep -Rhs") {
				t.Fatalf("raw source-file grep must not be used: %q", call)
			}
		}
	})

	t.Run("lookalike URL", func(t *testing.T) {
		runner := &fakeCommandRunner{
			outputs: map[string]string{
				indexTargetsCommand: "https://example.com/dl.cloudsmith.io/public/caddy/stable\n",
			},
			errors: map[string]error{},
		}
		if status := inspectPackage(runner); status.RepositoryConfigured {
			t.Fatal("expected non-Cloudsmith lookalike URL to be rejected")
		}
	})
}

func containsDrift(drift []string, substring string) bool {
	for _, item := range drift {
		if strings.Contains(item, substring) {
			return true
		}
	}
	return false
}
