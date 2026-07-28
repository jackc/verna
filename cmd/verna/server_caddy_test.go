package main

import (
	"strings"
	"testing"

	"github.com/jackc/verna/internal/caddy"
	"github.com/jackc/verna/internal/server"
)

func TestSetCustomDesiredStateStoresHostedManifestAndCandidateDigest(t *testing.T) {
	receipt := &server.CaddyInstalled{BinarySHA256: strings.Repeat("b", 64)}
	state := server.NewServerState()
	state.Caddy.Installed = receipt
	candidate := &caddy.CustomCandidate{
		Version: "v2.11.3",
		SHA256:  strings.Repeat("a", 64),
		Modules: []server.CaddyModule{{
			Package: "github.com/caddy-dns/cloudflare",
			Version: "v0.2.2",
		}},
	}
	manifest := &caddy.BuildManifest{
		CaddyVersion: "latest",
		Modules:      []string{"github.com/caddy-dns/cloudflare@v0.2.2"},
	}

	setCustomDesiredState(state, candidate, server.CaddySourceDownloadAPI, manifest)

	if state.Caddy.Management != server.CaddyManagementCustom ||
		state.Caddy.Desired.Source != server.CaddySourceDownloadAPI ||
		state.Caddy.Desired.CaddyVersion != "latest" ||
		state.Caddy.Desired.BinarySHA256 != candidate.SHA256 {
		t.Fatalf("unexpected hosted desired state: %#v", state.Caddy)
	}
	if len(state.Caddy.Desired.Modules) != 1 ||
		state.Caddy.Desired.Modules[0] != manifest.Modules[0] {
		t.Fatalf("manifest modules were not persisted: %#v", state.Caddy.Desired.Modules)
	}
	if state.Caddy.Installed != receipt {
		t.Fatal("previous successful receipt was not retained while desired state changed")
	}
	manifest.Modules[0] = "github.com/example/changed"
	if state.Caddy.Desired.Modules[0] == manifest.Modules[0] {
		t.Fatal("desired state aliases the caller's manifest")
	}
}

func TestSetCustomDesiredStateDerivesBinaryManifest(t *testing.T) {
	state := server.NewServerState()
	candidate := &caddy.CustomCandidate{
		Version: "v2.11.3",
		SHA256:  strings.Repeat("a", 64),
		Modules: []server.CaddyModule{
			{ModuleName: "dns.one", Package: "github.com/example/dns", Version: "v1.0.0"},
			{ModuleName: "dns.two", Package: "github.com/example/dns", Version: "v1.0.0"},
		},
	}

	setCustomDesiredState(state, candidate, server.CaddySourceBinary, nil)

	desired := state.Caddy.Desired
	if desired.Source != server.CaddySourceBinary || desired.CaddyVersion != candidate.Version ||
		desired.BinarySHA256 != candidate.SHA256 {
		t.Fatalf("unexpected binary desired state: %#v", desired)
	}
	if len(desired.Modules) != 1 || desired.Modules[0] != "github.com/example/dns@v1.0.0" {
		t.Fatalf("candidate module packages were not normalized: %v", desired.Modules)
	}
}
