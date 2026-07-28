package caddy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/verna/internal/server"
	"github.com/jackc/verna/internal/ssh"
)

const (
	caddyLatestReleaseURL = "https://api.github.com/repos/caddyserver/caddy/releases/latest"
	maxReleaseResponse    = 1 << 20
)

var updateStagingDirPattern = regexp.MustCompile(`^/tmp/verna-caddy-update\.[A-Za-z0-9]+$`)

type LifecycleUpdate struct {
	Management       string
	Source           string
	CurrentCore      string
	LatestCore       string
	CurrentPackage   string
	CandidatePackage string
	UpdateAvailable  bool
	Comparable       bool
	Policy           string
	Modules          []string
}

// CheckLifecycleUpdate performs the explicit online checks requested by
// status --check-update. Package mode refreshes apt metadata in an isolated
// remote temporary directory; other modes query the latest upstream release
// from the client without changing server state.
func CheckLifecycleUpdate(
	ctx context.Context,
	client *ssh.Client,
	state *server.CaddyState,
	observed LifecycleStatus,
) (LifecycleUpdate, error) {
	management := server.CaddyManagementExternal
	if state != nil && state.Management != "" {
		management = state.Management
	}
	switch management {
	case server.CaddyManagementPackage:
		return checkPackageUpdate(client, state, observed)
	case server.CaddyManagementCustom, server.CaddyManagementExternal:
		httpClient := &http.Client{Timeout: 20 * time.Second}
		return checkCoreUpdate(ctx, httpClient, caddyLatestReleaseURL, state, observed)
	default:
		return LifecycleUpdate{}, server.ValidateCaddyManagement(management)
	}
}

func checkPackageUpdate(
	runner commandRunner,
	state *server.CaddyState,
	observed LifecycleStatus,
) (_ LifecycleUpdate, retErr error) {
	result := LifecycleUpdate{
		Management:     server.CaddyManagementPackage,
		Source:         server.CaddySourcePackage,
		CurrentCore:    selectedVersion(observed),
		CurrentPackage: observed.Package.Version,
		Policy:         "official stable apt repository; unattended upgrades enabled",
	}
	if state != nil && state.Desired != nil && !state.Desired.PackageAutomaticUpdates {
		result.Policy = "official stable apt repository; unattended upgrades disabled in desired state"
	}
	if result.CurrentPackage == "" {
		return result, fmt.Errorf("cannot check package update: installed Caddy package version is unavailable")
	}

	output, err := runner.Run("mktemp -d /tmp/verna-caddy-update.XXXXXX")
	if err != nil {
		return result, fmt.Errorf("creating isolated apt update directory: %w", err)
	}
	stagingDir := strings.TrimSpace(output)
	if !updateStagingDirPattern.MatchString(stagingDir) {
		return result, fmt.Errorf("remote mktemp returned unsafe Caddy update path %q", stagingDir)
	}
	defer func() {
		if _, cleanupErr := runner.Run("rm -r -- " + shellQuote(stagingDir)); cleanupErr != nil {
			cleanupErr = fmt.Errorf("cleaning isolated apt update directory: %w", cleanupErr)
			if retErr == nil {
				retErr = cleanupErr
			}
		}
	}()

	listsDir := stagingDir + "/lists"
	if _, err := runner.Run("mkdir -p -- " + shellQuote(listsDir+"/partial")); err != nil {
		return result, fmt.Errorf("preparing isolated apt update directory: %w", err)
	}
	aptOption := "-o Dir::State::lists=" + shellQuote(listsDir)
	if _, err := runner.Run("apt-get " + aptOption + " update"); err != nil {
		return result, fmt.Errorf("refreshing Caddy package metadata: %w", err)
	}
	policy, err := runner.Run("apt-cache " + aptOption + " policy caddy")
	if err != nil {
		return result, fmt.Errorf("reading refreshed Caddy package candidate: %w", err)
	}
	result.CandidatePackage = parseAptCandidate(policy)
	if result.CandidatePackage == "" || result.CandidatePackage == "(none)" {
		return result, fmt.Errorf("refreshed apt policy has no Caddy package candidate")
	}

	comparison, err := runner.Run("if dpkg --compare-versions " +
		shellQuote(result.CurrentPackage) + " lt " + shellQuote(result.CandidatePackage) +
		"; then printf 'update'; else printf 'current'; fi")
	if err != nil {
		return result, fmt.Errorf("comparing installed and candidate Caddy packages: %w", err)
	}
	result.Comparable = true
	result.UpdateAvailable = strings.TrimSpace(comparison) == "update"
	return result, nil
}

func checkCoreUpdate(
	ctx context.Context,
	client *http.Client,
	endpoint string,
	state *server.CaddyState,
	observed LifecycleStatus,
) (LifecycleUpdate, error) {
	management := server.CaddyManagementExternal
	source := ""
	if state != nil {
		if state.Management != "" {
			management = state.Management
		}
		if state.Desired != nil {
			source = state.Desired.Source
		}
	}
	result := LifecycleUpdate{
		Management:  management,
		Source:      source,
		CurrentCore: selectedVersion(observed),
	}
	if state != nil && state.Desired != nil {
		result.Modules = append([]string(nil), state.Desired.Modules...)
	}
	switch {
	case management == server.CaddyManagementExternal:
		result.Policy = "informational only; Verna will not modify this external installation"
	case source == server.CaddySourceDownloadAPI:
		result.Policy = "upgrade rebuilds the stored manifest with the latest Caddy core"
	case source == server.CaddySourceBinary:
		result.Policy = "supply a replacement BYO binary to upgrade"
	default:
		result.Policy = "custom update policy is unavailable"
	}

	latest, err := fetchLatestCaddyRelease(ctx, client, endpoint)
	if err != nil {
		return result, err
	}
	result.LatestCore = latest
	if comparison, ok := compareCaddyVersions(result.CurrentCore, latest); ok {
		result.Comparable = true
		result.UpdateAvailable = comparison < 0
	}
	return result, nil
}

func fetchLatestCaddyRelease(ctx context.Context, client *http.Client, endpoint string) (string, error) {
	if client == nil {
		return "", fmt.Errorf("upstream release HTTP client is required")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("creating upstream Caddy release request: %w", err)
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	request.Header.Set("User-Agent", "verna-caddy-update-check")

	response, err := client.Do(request)
	if err != nil {
		return "", fmt.Errorf("checking latest upstream Caddy release: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		message := strings.TrimSpace(string(body))
		if message == "" {
			message = http.StatusText(response.StatusCode)
		}
		return "", fmt.Errorf("checking latest upstream Caddy release: HTTP %d: %s",
			response.StatusCode, message)
	}

	var release struct {
		TagName string `json:"tag_name"`
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, maxReleaseResponse))
	if err := decoder.Decode(&release); err != nil {
		return "", fmt.Errorf("decoding latest upstream Caddy release: %w", err)
	}
	if !caddyVersionPattern.MatchString(release.TagName) {
		return "", fmt.Errorf("latest upstream Caddy release returned invalid version %q", release.TagName)
	}
	return release.TagName, nil
}

func selectedVersion(observed LifecycleStatus) string {
	if observed.Selected == nil {
		return ""
	}
	return observed.Selected.Version
}

func parseAptCandidate(policy string) string {
	for _, line := range strings.Split(policy, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Candidate:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "Candidate:"))
		}
	}
	return ""
}

// compareCaddyVersions returns -1, 0, or 1 for left relative to right. It is a
// deliberately small semantic-version comparison for validated Caddy tags.
func compareCaddyVersions(left, right string) (int, bool) {
	leftVersion, ok := parseCaddySemanticVersion(left)
	if !ok {
		return 0, false
	}
	rightVersion, ok := parseCaddySemanticVersion(right)
	if !ok {
		return 0, false
	}
	for i := range 3 {
		if leftVersion.numbers[i] < rightVersion.numbers[i] {
			return -1, true
		}
		if leftVersion.numbers[i] > rightVersion.numbers[i] {
			return 1, true
		}
	}
	return comparePrerelease(leftVersion.prerelease, rightVersion.prerelease), true
}

type caddySemanticVersion struct {
	numbers    [3]uint64
	prerelease string
}

func parseCaddySemanticVersion(value string) (caddySemanticVersion, bool) {
	if !caddyVersionPattern.MatchString(value) {
		return caddySemanticVersion{}, false
	}
	value = strings.TrimPrefix(value, "v")
	value, _, _ = strings.Cut(value, "+")
	core, prerelease, _ := strings.Cut(value, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return caddySemanticVersion{}, false
	}
	var result caddySemanticVersion
	for i, part := range parts {
		number, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return caddySemanticVersion{}, false
		}
		result.numbers[i] = number
	}
	result.prerelease = prerelease
	return result, true
}

func comparePrerelease(left, right string) int {
	if left == right {
		return 0
	}
	if left == "" {
		return 1
	}
	if right == "" {
		return -1
	}
	leftParts := strings.Split(left, ".")
	rightParts := strings.Split(right, ".")
	for i := 0; i < len(leftParts) && i < len(rightParts); i++ {
		if leftParts[i] == rightParts[i] {
			continue
		}
		leftNumber, leftErr := strconv.ParseUint(leftParts[i], 10, 64)
		rightNumber, rightErr := strconv.ParseUint(rightParts[i], 10, 64)
		switch {
		case leftErr == nil && rightErr == nil:
			if leftNumber < rightNumber {
				return -1
			}
			return 1
		case leftErr == nil:
			return -1
		case rightErr == nil:
			return 1
		case leftParts[i] < rightParts[i]:
			return -1
		default:
			return 1
		}
	}
	if len(leftParts) < len(rightParts) {
		return -1
	}
	return 1
}
