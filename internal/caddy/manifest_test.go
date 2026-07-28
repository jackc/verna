package caddy

import (
	"strings"
	"testing"

	"github.com/jackc/verna/internal/server"
)

func TestParseBuildManifestValidatesSourceSpecificPolicy(t *testing.T) {
	download, err := ParseBuildManifest([]byte(`{
		"caddy_version": "latest",
		"modules": [
			"github.com/caddy-dns/cloudflare@v0.2.2",
			"github.com/mholt/caddy-l4"
		]
	}`), server.CaddySourceDownloadAPI)
	if err != nil {
		t.Fatalf("ParseBuildManifest(download-api) failed: %v", err)
	}
	if download.CaddyVersion != "latest" || len(download.Modules) != 2 {
		t.Fatalf("unexpected download manifest: %#v", download)
	}

	binary, err := ParseBuildManifest([]byte(`{
		"caddy_version": "v2.11.3",
		"modules": ["github.com/example/custom-caddy@feature/branch"]
	}`), server.CaddySourceBinary)
	if err != nil {
		t.Fatalf("ParseBuildManifest(binary) failed: %v", err)
	}
	if binary.CaddyVersion != "v2.11.3" {
		t.Fatalf("unexpected binary manifest: %#v", binary)
	}
}

func TestParseBuildManifestRejectsInvalidPolicy(t *testing.T) {
	tests := []struct {
		name   string
		source string
		json   string
		want   string
	}{
		{
			name:   "hosted pinned core",
			source: server.CaddySourceDownloadAPI,
			json:   `{"caddy_version":"v2.11.3"}`,
			want:   `must be "latest"`,
		},
		{
			name:   "binary floating core",
			source: server.CaddySourceBinary,
			json:   `{"caddy_version":"latest"}`,
			want:   "must be a pinned version",
		},
		{
			name:   "unknown field",
			source: server.CaddySourceDownloadAPI,
			json:   `{"caddy_version":"latest","plugins":[]}`,
			want:   "unknown field",
		},
		{
			name:   "private shorthand",
			source: server.CaddySourceDownloadAPI,
			json:   `{"caddy_version":"latest","modules":["cloudflare"]}`,
			want:   "public fully-qualified",
		},
		{
			name:   "duplicate package",
			source: server.CaddySourceDownloadAPI,
			json:   `{"caddy_version":"latest","modules":["github.com/a/b","github.com/a/b@v1.0.0"]}`,
			want:   "duplicate module",
		},
		{
			name:   "hosted branch version",
			source: server.CaddySourceDownloadAPI,
			json:   `{"caddy_version":"latest","modules":["github.com/a/b@main"]}`,
			want:   "must be pinned",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseBuildManifest([]byte(tt.json), tt.source)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("expected error containing %q, got %v", tt.want, err)
			}
		})
	}
}

func TestVerifyCandidateManifestChecksExactResolvedBuild(t *testing.T) {
	manifest := &BuildManifest{
		CaddyVersion: "latest",
		Modules: []string{
			"github.com/caddy-dns/cloudflare@v0.2.2",
			"github.com/mholt/caddy-l4",
		},
	}
	candidate := &CustomCandidate{
		Version: "v2.11.3",
		Modules: []server.CaddyModule{
			{
				ModuleName: "dns.providers.cloudflare",
				Package:    "github.com/caddy-dns/cloudflare",
				Version:    "v0.2.2",
			},
			{
				ModuleName: "layer4",
				Package:    "github.com/mholt/caddy-l4",
				Version:    "v0.0.0-20260701000000-abcdef012345",
			},
			{
				ModuleName: "layer4.handlers.proxy",
				Package:    "github.com/mholt/caddy-l4",
				Version:    "v0.0.0-20260701000000-abcdef012345",
			},
		},
	}
	if err := VerifyCandidateManifest(candidate, manifest, server.CaddySourceDownloadAPI); err != nil {
		t.Fatalf("VerifyCandidateManifest failed: %v", err)
	}

	candidate.Modules = append(candidate.Modules, server.CaddyModule{
		ModuleName: "http.handlers.extra",
		Package:    "github.com/example/extra",
		Version:    "v1.0.0",
	})
	if err := VerifyCandidateManifest(candidate, manifest, server.CaddySourceDownloadAPI); err == nil ||
		!strings.Contains(err.Error(), "absent from manifest") {
		t.Fatalf("expected unexpected module error, got %v", err)
	}
}

func TestVerifyCandidateManifestChecksCoreAndPinnedModuleVersion(t *testing.T) {
	candidate := &CustomCandidate{
		Version: "v2.11.2",
		Modules: []server.CaddyModule{{
			Package: "github.com/caddy-dns/cloudflare",
			Version: "v0.2.1",
		}},
	}
	manifest := &BuildManifest{
		CaddyVersion: "v2.11.3",
		Modules:      []string{"github.com/caddy-dns/cloudflare@v0.2.2"},
	}
	err := VerifyCandidateManifest(candidate, manifest, server.CaddySourceBinary)
	if err == nil || !strings.Contains(err.Error(), "core version") {
		t.Fatalf("expected core version error, got %v", err)
	}

	candidate.Version = "v2.11.3"
	err = VerifyCandidateManifest(candidate, manifest, server.CaddySourceBinary)
	if err == nil || !strings.Contains(err.Error(), "instead of manifest version") {
		t.Fatalf("expected module version error, got %v", err)
	}
}

func TestBuildManifestFromDesiredCopiesStoredPolicy(t *testing.T) {
	desired := &server.CaddyDesired{
		Source:       server.CaddySourceDownloadAPI,
		CaddyVersion: "latest",
		Modules:      []string{"github.com/caddy-dns/cloudflare@v0.2.2"},
		BinarySHA256: strings.Repeat("a", 64),
	}
	manifest, err := BuildManifestFromDesired(desired)
	if err != nil {
		t.Fatalf("BuildManifestFromDesired failed: %v", err)
	}
	manifest.Modules[0] = "github.com/example/changed"
	if desired.Modules[0] == manifest.Modules[0] {
		t.Fatal("manifest aliases desired state")
	}
}

func TestCandidateModuleSpecsDeduplicatesAndSortsPackages(t *testing.T) {
	candidate := &CustomCandidate{Modules: []server.CaddyModule{
		{ModuleName: "z.one", Package: "github.com/z/module", Version: "v1.0.0"},
		{ModuleName: "a.one", Package: "github.com/a/module", Version: "v2.0.0"},
		{ModuleName: "a.two", Package: "github.com/a/module", Version: "v2.0.0"},
	}}
	got := CandidateModuleSpecs(candidate)
	want := []string{"github.com/a/module@v2.0.0", "github.com/z/module@v1.0.0"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("expected %v, got %v", want, got)
	}
}
