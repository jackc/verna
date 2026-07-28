package caddy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/jackc/verna/internal/server"
)

const maxBuildManifestSize = 1 << 20

var (
	caddyVersionPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z]+(?:[.-][0-9A-Za-z]+)*)?(?:\+[0-9A-Za-z]+(?:[.-][0-9A-Za-z]+)*)?$`)
	moduleHostPattern   = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?$`)
	modulePartPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._~+-]*$`)
)

// BuildManifest describes the requested Caddy core policy and non-standard
// module packages. The command's --source selects how these claims are
// interpreted; it is deliberately not duplicated in the manifest.
type BuildManifest struct {
	CaddyVersion string   `json:"caddy_version"`
	Modules      []string `json:"modules,omitempty"`
}

// ReadBuildManifest reads a bounded, strict JSON manifest and validates it for
// the requested artifact source.
func ReadBuildManifest(path, source string) (*BuildManifest, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening Caddy build manifest: %w", err)
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, maxBuildManifestSize+1))
	if err != nil {
		return nil, fmt.Errorf("reading Caddy build manifest: %w", err)
	}
	if len(data) > maxBuildManifestSize {
		return nil, fmt.Errorf("Caddy build manifest exceeds %d bytes", maxBuildManifestSize)
	}
	manifest, err := ParseBuildManifest(data, source)
	if err != nil {
		return nil, fmt.Errorf("parsing Caddy build manifest %q: %w", path, err)
	}
	return manifest, nil
}

// ParseBuildManifest rejects unknown fields and trailing JSON so misspelled
// policy cannot silently turn into a different build request.
func ParseBuildManifest(data []byte, source string) (*BuildManifest, error) {
	var manifest BuildManifest
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return nil, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("manifest contains multiple JSON values")
		}
		return nil, fmt.Errorf("reading trailing manifest content: %w", err)
	}
	if err := ValidateBuildManifest(&manifest, source); err != nil {
		return nil, err
	}
	manifest.Modules = append([]string(nil), manifest.Modules...)
	return &manifest, nil
}

// BuildManifestFromDesired recreates the hosted-build policy persisted in
// verna.json. The artifact digest is intentionally not part of the request:
// rebuilding the same policy may resolve to a newer Caddy core.
func BuildManifestFromDesired(desired *server.CaddyDesired) (*BuildManifest, error) {
	if desired == nil || desired.Source != server.CaddySourceDownloadAPI {
		return nil, fmt.Errorf("stored Caddy desired state is not a download-api manifest")
	}
	manifest := &BuildManifest{
		CaddyVersion: desired.CaddyVersion,
		Modules:      append([]string(nil), desired.Modules...),
	}
	if err := ValidateBuildManifest(manifest, server.CaddySourceDownloadAPI); err != nil {
		return nil, fmt.Errorf("stored Caddy build manifest is invalid: %w", err)
	}
	return manifest, nil
}

func ValidateBuildManifest(manifest *BuildManifest, source string) error {
	if manifest == nil {
		return fmt.Errorf("Caddy build manifest is required")
	}
	switch source {
	case server.CaddySourceBinary:
		if !caddyVersionPattern.MatchString(manifest.CaddyVersion) {
			return fmt.Errorf("binary manifest caddy_version must be a pinned version such as v2.11.3")
		}
	case server.CaddySourceDownloadAPI:
		if manifest.CaddyVersion != "latest" {
			return fmt.Errorf(`download-api manifest caddy_version must be "latest"`)
		}
	default:
		return fmt.Errorf("build manifests are not supported for Caddy source %q", source)
	}
	if len(manifest.Modules) > 128 {
		return fmt.Errorf("Caddy build manifest contains more than 128 modules")
	}

	seen := make(map[string]struct{}, len(manifest.Modules))
	for _, spec := range manifest.Modules {
		modulePath, version, err := ParseModuleSpec(spec)
		if err != nil {
			return err
		}
		if _, ok := seen[modulePath]; ok {
			return fmt.Errorf("Caddy build manifest contains duplicate module package %q", modulePath)
		}
		seen[modulePath] = struct{}{}
		if source == server.CaddySourceDownloadAPI && version != "" &&
			!caddyVersionPattern.MatchString(version) {
			return fmt.Errorf("download-api module %q version must be pinned like v0.2.2", modulePath)
		}
	}
	return nil
}

// ParseModuleSpec validates a public Go module path with an optional pinned
// version. Restricting this grammar also keeps persisted values safe if they
// are ever displayed or passed to another process in the future.
func ParseModuleSpec(spec string) (modulePath, version string, err error) {
	if spec == "" || len(spec) > 640 || strings.TrimSpace(spec) != spec {
		return "", "", fmt.Errorf("invalid Caddy module spec %q", spec)
	}
	if strings.Count(spec, "@") > 1 {
		return "", "", fmt.Errorf("invalid Caddy module spec %q", spec)
	}
	modulePath, version, _ = strings.Cut(spec, "@")
	if modulePath == "" || len(modulePath) > 512 || strings.Contains(modulePath, `\`) {
		return "", "", fmt.Errorf("invalid Caddy module path %q", modulePath)
	}
	parts := strings.Split(modulePath, "/")
	if len(parts) < 2 || !strings.Contains(parts[0], ".") || !moduleHostPattern.MatchString(parts[0]) {
		return "", "", fmt.Errorf("Caddy module path %q must be a public fully-qualified Go module path", modulePath)
	}
	for _, part := range parts[1:] {
		if part == "." || part == ".." || !modulePartPattern.MatchString(part) {
			return "", "", fmt.Errorf("invalid Caddy module path %q", modulePath)
		}
	}
	if modulePath == "github.com/caddyserver/caddy" ||
		strings.HasPrefix(modulePath, "github.com/caddyserver/caddy/") {
		return "", "", fmt.Errorf("Caddy core package %q cannot be requested as a non-standard module", modulePath)
	}
	if strings.Contains(spec, "@") {
		if version == "" || len(version) > 128 || strings.TrimSpace(version) != version {
			return "", "", fmt.Errorf("invalid version in Caddy module spec %q", spec)
		}
		for _, r := range version {
			if !(r >= 'a' && r <= 'z') && !(r >= 'A' && r <= 'Z') &&
				!(r >= '0' && r <= '9') && !strings.ContainsRune("._+/-", r) {
				return "", "", fmt.Errorf("invalid version in Caddy module spec %q", spec)
			}
		}
	}
	return modulePath, version, nil
}

// VerifyCandidateManifest checks both requested core and the exact
// non-standard package set after the artifact has been inspected.
func VerifyCandidateManifest(candidate *CustomCandidate, manifest *BuildManifest, source string) error {
	if candidate == nil {
		return fmt.Errorf("verified custom Caddy candidate is required")
	}
	if err := ValidateBuildManifest(manifest, source); err != nil {
		return err
	}
	if manifest.CaddyVersion != "latest" && candidate.Version != manifest.CaddyVersion {
		return fmt.Errorf("Caddy candidate core version %s does not match manifest %s",
			candidate.Version, manifest.CaddyVersion)
	}

	resolved := make(map[string]string)
	for _, module := range candidate.Modules {
		if module.Package == "" {
			continue
		}
		if previous, ok := resolved[module.Package]; ok && previous != module.Version {
			return fmt.Errorf("Caddy candidate reports conflicting versions for module package %s", module.Package)
		}
		resolved[module.Package] = module.Version
	}

	requested := make(map[string]string, len(manifest.Modules))
	for _, spec := range manifest.Modules {
		modulePath, version, _ := ParseModuleSpec(spec)
		requested[modulePath] = version
		resolvedVersion, ok := resolved[modulePath]
		if !ok {
			return fmt.Errorf("Caddy candidate is missing manifest module %s", modulePath)
		}
		if version != "" && resolvedVersion != version {
			return fmt.Errorf("Caddy candidate resolved module %s to %s instead of manifest version %s",
				modulePath, valueOrUnavailable(resolvedVersion), version)
		}
	}

	var unexpected []string
	for modulePath := range resolved {
		if _, ok := requested[modulePath]; !ok {
			unexpected = append(unexpected, modulePath)
		}
	}
	if len(unexpected) > 0 {
		sort.Strings(unexpected)
		return fmt.Errorf("Caddy candidate contains modules absent from manifest: %s", strings.Join(unexpected, ", "))
	}
	return nil
}

func valueOrUnavailable(value string) string {
	if value == "" {
		return "(unavailable)"
	}
	return value
}

// CandidateModuleSpecs returns a deterministic, de-duplicated package list
// suitable for persisted desired state when no manifest was supplied.
func CandidateModuleSpecs(candidate *CustomCandidate) []string {
	versions := make(map[string]string)
	for _, module := range candidate.Modules {
		if module.Package != "" {
			versions[module.Package] = module.Version
		}
	}
	specs := make([]string, 0, len(versions))
	for modulePath, version := range versions {
		spec := modulePath
		if version != "" {
			spec += "@" + version
		}
		specs = append(specs, spec)
	}
	sort.Strings(specs)
	return specs
}
