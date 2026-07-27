package caddy

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/verna/internal/server"
	"github.com/jackc/verna/internal/ssh"
)

var (
	execStartPathPattern = regexp.MustCompile(`(?:^|[ {;])path=([^ ;}]+)`)
	sha256Pattern        = regexp.MustCompile(`^[0-9a-f]{64}$`)
	listenerPIDPattern   = regexp.MustCompile(`\bpid=([0-9]+)\b`)
)

type BinaryStatus struct {
	Path              string
	Version           string
	VersionError      string
	SHA256            string
	SHA256Error       string
	Modules           []server.CaddyModule
	ModulesStructured bool
	ModulesError      string
}

type PackageStatus struct {
	Installed                   bool
	Version                     string
	Candidate                   string
	RepositoryConfigured        bool
	UnattendedUpgradesInstalled bool
	SchedulerEnabled            bool
	TimersEnabled               bool
	OriginAllowed               bool
	CaddyfileServiceEnabled     bool
	CaddyfileServiceActive      bool
}

type LifecycleStatus struct {
	Management         string
	Source             string
	Service            string
	ObservedService    string
	ServiceLoadState   string
	ServiceActiveState string
	ExecStartPath      string
	MainPID            int
	Selected           *BinaryStatus
	Running            *BinaryStatus
	Package            PackageStatus
	AdminAPIHealthy    bool
	AdminAPIError      string
	InspectionErrors   []string
	Drift              []string
}

type commandRunner interface {
	Run(string) (string, error)
}

// InspectLifecycle observes the selected and running Caddy installation
// without changing packages, units, processes, Caddy config, or Verna state.
func InspectLifecycle(client *ssh.Client, state *server.CaddyState) LifecycleStatus {
	status := inspectLifecycleCommands(client, state)
	if err := PingAdminAPI(client); err != nil {
		status.AdminAPIError = err.Error()
	} else {
		status.AdminAPIHealthy = true
	}
	status.Drift = DetectLifecycleDrift(state, status)
	return status
}

func inspectLifecycleCommands(runner commandRunner, state *server.CaddyState) LifecycleStatus {
	status := LifecycleStatus{
		Management: server.CaddyManagementExternal,
	}
	if state != nil {
		status.Management = state.Management
		status.Service = state.Service
		if state.Desired != nil {
			status.Source = state.Desired.Source
		}
	}
	if status.Management == "" {
		status.Management = server.CaddyManagementExternal
	}
	if err := server.ValidateCaddyManagement(status.Management); err != nil {
		status.InspectionErrors = append(status.InspectionErrors, err.Error())
	}

	if status.Service != "" {
		if err := server.ValidateCaddyServiceName(status.Service); err != nil {
			status.InspectionErrors = append(status.InspectionErrors, err.Error())
		} else {
			status.ObservedService = status.Service
			inspectService(runner, &status, status.Service)
		}
	} else {
		var discoveryErr error
		status.MainPID, status.ObservedService, discoveryErr = discoverAdminProcess(runner)
		if discoveryErr != nil {
			status.InspectionErrors = append(status.InspectionErrors, discoveryErr.Error())
		}
		if status.ObservedService != "" {
			inspectService(runner, &status, status.ObservedService)
		}
	}

	selectedPath := status.ExecStartPath
	if selectedPath == "" {
		output, err := runner.Run("command -v caddy")
		if err == nil {
			selectedPath = strings.TrimSpace(output)
		} else if status.Service == "" {
			status.InspectionErrors = append(status.InspectionErrors, "resolving caddy in PATH: "+err.Error())
		}
	}
	if selectedPath != "" {
		status.Selected = inspectBinary(runner, selectedPath)
		if status.Selected.VersionError != "" {
			status.InspectionErrors = append(status.InspectionErrors, "reading selected Caddy version: "+status.Selected.VersionError)
		}
		if status.Selected.SHA256Error != "" {
			status.InspectionErrors = append(status.InspectionErrors, "hashing selected Caddy binary: "+status.Selected.SHA256Error)
		}
	}

	if status.MainPID > 0 {
		runningPath := fmt.Sprintf("/proc/%d/exe", status.MainPID)
		running := inspectBinaryBase(runner, runningPath)
		running.Path = runningPath
		status.Running = running
		if running.VersionError != "" {
			status.InspectionErrors = append(status.InspectionErrors, "reading running Caddy version: "+running.VersionError)
		}
		if running.SHA256Error != "" {
			status.InspectionErrors = append(status.InspectionErrors, "hashing running Caddy binary: "+running.SHA256Error)
		}

		if status.Selected != nil && status.Selected.SHA256 != "" &&
			status.Selected.SHA256 == running.SHA256 {
			status.Running.Modules = status.Selected.Modules
			status.Running.ModulesStructured = status.Selected.ModulesStructured
			status.Running.ModulesError = status.Selected.ModulesError
		} else {
			inspectModules(runner, running)
		}
	}

	status.Package = inspectPackage(runner)
	return status
}

func inspectService(runner commandRunner, status *LifecycleStatus, serviceName string) {
	unit := shellQuote(serviceName)

	if output, err := runner.Run("systemctl show --property=LoadState --value -- " + unit); err == nil {
		status.ServiceLoadState = strings.TrimSpace(output)
	} else {
		status.InspectionErrors = append(status.InspectionErrors, "reading Caddy service load state: "+err.Error())
	}
	if output, err := runner.Run("systemctl show --property=ActiveState --value -- " + unit); err == nil {
		status.ServiceActiveState = strings.TrimSpace(output)
	} else {
		status.InspectionErrors = append(status.InspectionErrors, "reading Caddy service active state: "+err.Error())
	}
	if output, err := runner.Run("systemctl show --property=ExecStart --value -- " + unit); err == nil {
		path, parseErr := parseExecStartPath(strings.TrimSpace(output))
		if parseErr != nil {
			status.InspectionErrors = append(status.InspectionErrors, parseErr.Error())
		} else {
			status.ExecStartPath = path
		}
	} else {
		status.InspectionErrors = append(status.InspectionErrors, "reading Caddy ExecStart: "+err.Error())
	}
	if output, err := runner.Run("systemctl show --property=MainPID --value -- " + unit); err == nil {
		pidText := strings.TrimSpace(output)
		pid, parseErr := strconv.Atoi(pidText)
		if parseErr != nil || pid < 0 {
			status.InspectionErrors = append(status.InspectionErrors, fmt.Sprintf("invalid MainPID %q for %s", pidText, serviceName))
		} else {
			status.MainPID = pid
		}
	} else {
		status.InspectionErrors = append(status.InspectionErrors, "reading Caddy MainPID: "+err.Error())
	}
}

func discoverAdminProcess(runner commandRunner) (int, string, error) {
	output, err := runner.Run(`ss -H -ltnp 'sport = :2019'`)
	if err != nil {
		return 0, "", fmt.Errorf("discovering Caddy admin listener process: %w", err)
	}
	match := listenerPIDPattern.FindStringSubmatch(output)
	if len(match) != 2 {
		return 0, "", fmt.Errorf("discovering Caddy admin listener process: ss did not report a PID")
	}
	pid, err := strconv.Atoi(match[1])
	if err != nil || pid <= 0 {
		return 0, "", fmt.Errorf("discovering Caddy admin listener process: invalid PID %q", match[1])
	}

	cgroup, err := runner.Run(fmt.Sprintf("cat /proc/%d/cgroup", pid))
	if err != nil {
		return pid, "", fmt.Errorf("discovering systemd unit for Caddy admin listener PID %d: %w", pid, err)
	}
	for _, line := range strings.Split(cgroup, "\n") {
		path := line
		if separator := strings.LastIndexByte(path, ':'); separator >= 0 {
			path = path[separator+1:]
		}
		path = strings.TrimSuffix(path, "/")
		if slash := strings.LastIndexByte(path, '/'); slash >= 0 {
			path = path[slash+1:]
		}
		if err := server.ValidateCaddyServiceName(path); err == nil {
			return pid, path, nil
		}
	}
	return pid, "", fmt.Errorf("discovering systemd unit for Caddy admin listener PID %d: no service unit found in cgroup", pid)
}

func inspectBinary(runner commandRunner, path string) *BinaryStatus {
	status := inspectBinaryBase(runner, path)
	inspectModules(runner, status)
	return status
}

func inspectBinaryBase(runner commandRunner, path string) *BinaryStatus {
	status := &BinaryStatus{Path: path}
	quotedPath := shellQuote(path)

	if output, err := runner.Run(quotedPath + " version"); err == nil {
		status.Version = parseCaddyVersion(output)
		if status.Version == "" {
			status.VersionError = "command returned no version"
		}
	} else {
		status.VersionError = err.Error()
	}
	if output, err := runner.Run("sha256sum -- " + quotedPath); err == nil {
		fields := strings.Fields(output)
		if len(fields) > 0 && sha256Pattern.MatchString(fields[0]) {
			status.SHA256 = fields[0]
		} else {
			status.SHA256Error = "sha256sum returned an invalid digest"
		}
	} else {
		status.SHA256Error = err.Error()
	}
	return status
}

func inspectModules(runner commandRunner, status *BinaryStatus) {
	output, err := runner.Run(shellQuote(status.Path) + " list-modules --packages --versions --skip-standard --json")
	if err != nil {
		status.ModulesError = err.Error()
		return
	}
	modules, err := parseModuleJSON(output)
	if err != nil {
		status.ModulesError = err.Error()
		return
	}
	status.Modules = modules
	status.ModulesStructured = true
}

func inspectPackage(runner commandRunner) PackageStatus {
	var status PackageStatus
	if output, err := runner.Run(`dpkg-query -W -f='${Status}\t${Version}\n' caddy`); err == nil {
		fields := strings.SplitN(strings.TrimSpace(output), "\t", 2)
		if len(fields) == 2 && fields[0] == "install ok installed" {
			status.Installed = true
			status.Version = fields[1]
		}
	}
	if output, err := runner.Run(`dpkg-query -W -f='${Status}\n' unattended-upgrades`); err == nil {
		status.UnattendedUpgradesInstalled = strings.TrimSpace(output) == "install ok installed"
	}

	if output, err := runner.Run("apt-cache policy caddy"); err == nil {
		for _, line := range strings.Split(output, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "Candidate:") {
				status.Candidate = strings.TrimSpace(strings.TrimPrefix(line, "Candidate:"))
				break
			}
		}
	}

	if output, err := runner.Run(`apt-get indextargets --no-release-info --format '$(SITE)'`); err == nil {
		for _, site := range strings.Split(output, "\n") {
			if isCaddyStableRepository(site) {
				status.RepositoryConfigured = true
				break
			}
		}
	}
	if output, err := runner.Run("apt-config dump"); err == nil {
		status.SchedulerEnabled = aptSchedulerEnabled(output)
		status.OriginAllowed = aptConfigListContains(
			output,
			"Unattended-Upgrade::Allowed-Origins",
			"cloudsmith/caddy/stable:any-version",
		)
	}
	if output, err := runner.Run("systemctl is-enabled apt-daily.timer apt-daily-upgrade.timer"); err == nil {
		states := strings.Fields(output)
		status.TimersEnabled = len(states) == 2 && states[0] == "enabled" && states[1] == "enabled"
	}
	if output, err := runner.Run("systemctl is-enabled caddy.service 2>/dev/null || true"); err == nil {
		status.CaddyfileServiceEnabled = strings.TrimSpace(output) == "enabled"
	}
	if output, err := runner.Run("systemctl is-active caddy.service 2>/dev/null || true"); err == nil {
		status.CaddyfileServiceActive = strings.TrimSpace(output) == "active"
	}
	return status
}

func isCaddyStableRepository(value string) bool {
	repositoryURL, err := url.Parse(strings.TrimSpace(value))
	if err != nil || repositoryURL.Scheme != "https" || repositoryURL.Hostname() != "dl.cloudsmith.io" {
		return false
	}
	path := strings.TrimSuffix(repositoryURL.EscapedPath(), "/")
	return path == "/public/caddy/stable" || strings.HasPrefix(path, "/public/caddy/stable/")
}

func parseExecStartPath(value string) (string, error) {
	match := execStartPathPattern.FindStringSubmatch(value)
	if len(match) != 2 {
		return "", fmt.Errorf("could not resolve executable path from Caddy ExecStart %q", value)
	}
	return decodeSystemdHexEscapes(match[1])
}

func decodeSystemdHexEscapes(value string) (string, error) {
	var result strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] != '\\' {
			result.WriteByte(value[i])
			continue
		}
		if i+3 >= len(value) || value[i+1] != 'x' {
			return "", fmt.Errorf("unsupported systemd escape in executable path %q", value)
		}
		decoded, err := strconv.ParseUint(value[i+2:i+4], 16, 8)
		if err != nil {
			return "", fmt.Errorf("invalid systemd escape in executable path %q", value)
		}
		result.WriteByte(byte(decoded))
		i += 3
	}
	return result.String(), nil
}

func parseCaddyVersion(output string) string {
	fields := strings.Fields(strings.TrimSpace(output))
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func parseModuleJSON(output string) ([]server.CaddyModule, error) {
	var raw []struct {
		ModuleName string `json:"module_name"`
		ModuleType string `json:"module_type"`
		Version    string `json:"version"`
		PackageURL string `json:"package_url"`
	}
	if err := json.Unmarshal([]byte(output), &raw); err != nil {
		return nil, fmt.Errorf("structured module details unavailable: %w", err)
	}

	modules := make([]server.CaddyModule, 0, len(raw))
	for _, module := range raw {
		if module.ModuleType == "standard" {
			continue
		}
		modules = append(modules, server.CaddyModule{
			ModuleName: module.ModuleName,
			Package:    module.PackageURL,
			Version:    module.Version,
		})
	}
	return modules, nil
}

func aptPeriodicValueEnabled(output, key string, defaultValue bool) bool {
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 2 || fields[0] != key {
			continue
		}
		value := strings.Trim(fields[1], `";`)
		if value == "always" {
			return true
		}
		interval, err := strconv.Atoi(value)
		return err == nil && interval > 0
	}
	return defaultValue
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}

// DetectLifecycleDrift compares operator intent, the last successful receipt,
// and current on-host observations.
func DetectLifecycleDrift(state *server.CaddyState, observed LifecycleStatus) []string {
	var drift []string
	if state == nil {
		state = &server.CaddyState{Management: server.CaddyManagementExternal}
	}
	management := state.Management
	if management == "" {
		management = server.CaddyManagementExternal
	}

	if state.Desired != nil {
		if err := server.ValidateCaddySource(state.Desired.Source); err != nil {
			drift = append(drift, err.Error())
		}
		if state.Installed == nil {
			drift = append(drift, "desired Caddy state has no successful installation receipt")
		} else {
			if version := state.Desired.CaddyVersion; version != "" &&
				version != "stable" && version != "latest" &&
				version != state.Installed.CaddyVersion {
				drift = append(drift, fmt.Sprintf("desired core version %s differs from installed receipt %s", version, state.Installed.CaddyVersion))
			}
			if digest := state.Desired.BinarySHA256; digest != "" &&
				digest != state.Installed.BinarySHA256 {
				drift = append(drift, "desired binary digest differs from installed receipt")
			}
			drift = append(drift, detectModuleDrift(state.Desired.Modules, state.Installed.ResolvedModules)...)
		}
	}

	switch management {
	case server.CaddyManagementExternal:
		if state.Desired != nil {
			drift = append(drift, "external management has Verna lifecycle desired state")
		}
	case server.CaddyManagementPackage:
		if state.Desired == nil || state.Desired.Source != server.CaddySourcePackage {
			drift = append(drift, "package management does not have package desired state")
		}
	case server.CaddyManagementCustom:
		if state.Desired == nil ||
			(state.Desired.Source != server.CaddySourceBinary && state.Desired.Source != server.CaddySourceDownloadAPI) {
			drift = append(drift, "custom management does not have binary or download-api desired state")
		}
	}

	if management == server.CaddyManagementPackage || management == server.CaddyManagementCustom {
		if state.Service == "" {
			drift = append(drift, "managed Caddy state has no configured service")
		}
		if !observed.Package.Installed {
			drift = append(drift, "official Caddy package scaffolding is not installed")
		}
		if !observed.Package.RepositoryConfigured {
			drift = append(drift, "official Caddy stable package repository is not configured")
		}
		if observed.Package.CaddyfileServiceEnabled {
			drift = append(drift, "caddy.service is enabled alongside caddy-api.service")
		}
		if observed.Package.CaddyfileServiceActive {
			drift = append(drift, "caddy.service is active alongside caddy-api.service")
		}
		if state.Desired != nil && state.Desired.PackageAutomaticUpdates {
			if !observed.Package.UnattendedUpgradesInstalled {
				drift = append(drift, "unattended-upgrades is not installed")
			}
			if !observed.Package.SchedulerEnabled {
				drift = append(drift, "periodic unattended upgrades are not enabled")
			}
			if !observed.Package.TimersEnabled {
				drift = append(drift, "apt periodic timers are not enabled")
			}
			if !observed.Package.OriginAllowed {
				drift = append(drift, "Caddy package origin is not allowed for unattended upgrades")
			}
		}
	}
	if state.Installed != nil {
		if observed.Selected == nil {
			drift = append(drift, "installed receipt exists but selected binary is unavailable")
		} else {
			if state.Installed.CaddyVersion != "" && observed.Selected.Version != "" &&
				state.Installed.CaddyVersion != observed.Selected.Version {
				drift = append(drift, fmt.Sprintf("selected core version %s differs from installed receipt %s", observed.Selected.Version, state.Installed.CaddyVersion))
			}
			if state.Installed.BinarySHA256 != "" && observed.Selected.SHA256 != "" &&
				state.Installed.BinarySHA256 != observed.Selected.SHA256 {
				drift = append(drift, "selected binary digest differs from installed receipt")
			}
			if state.Installed.PackageVersion != "" && observed.Package.Version != "" &&
				state.Installed.PackageVersion != observed.Package.Version {
				drift = append(drift, fmt.Sprintf("package version %s differs from installed receipt %s", observed.Package.Version, state.Installed.PackageVersion))
			}
		}
	}
	if observed.Selected != nil && observed.Running != nil &&
		observed.Selected.SHA256 != "" && observed.Running.SHA256 != "" &&
		observed.Selected.SHA256 != observed.Running.SHA256 {
		drift = append(drift, "running binary digest differs from selected on-disk binary")
	}
	if state.Service != "" {
		if observed.ServiceLoadState != "" && observed.ServiceLoadState != "loaded" {
			drift = append(drift, fmt.Sprintf("configured service load state is %s", observed.ServiceLoadState))
		}
		if observed.ServiceActiveState != "" && observed.ServiceActiveState != "active" {
			drift = append(drift, fmt.Sprintf("configured service active state is %s", observed.ServiceActiveState))
		}
		if observed.ServiceActiveState == "active" && observed.Running == nil {
			drift = append(drift, "configured service is active but its running image is unavailable")
		}
	}
	if !observed.AdminAPIHealthy && observed.AdminAPIError != "" {
		drift = append(drift, "admin API is not healthy")
	}
	return drift
}

func detectModuleDrift(desired []string, installed []server.CaddyModule) []string {
	resolved := make(map[string]string, len(installed))
	for _, module := range installed {
		if module.Package != "" {
			resolved[module.Package] = module.Version
		}
	}

	var drift []string
	for _, spec := range desired {
		name, version, hasVersion := strings.Cut(spec, "@")
		resolvedVersion, ok := resolved[name]
		if !ok {
			drift = append(drift, fmt.Sprintf("desired module %s is absent from installed receipt", name))
			continue
		}
		if hasVersion && version != "" && resolvedVersion != version {
			drift = append(drift, fmt.Sprintf("desired module %s@%s resolved to %s", name, version, resolvedVersion))
		}
	}
	return drift
}
