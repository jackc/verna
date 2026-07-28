package caddy

import (
	"context"
	"debug/elf"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/verna/internal/server"
)

func TestInspectBuildPlatformMapsLinuxArchitectures(t *testing.T) {
	tests := []struct {
		output  string
		arch    string
		machine elf.Machine
	}{
		{"Linux\nx86_64\n", "amd64", elf.EM_X86_64},
		{"Linux\naarch64\n", "arm64", elf.EM_AARCH64},
		{"Linux\narmv7l\n", "arm", elf.EM_ARM},
		{"Linux\ni686\n", "386", elf.EM_386},
	}
	for _, tt := range tests {
		runner := &fakeCommandRunner{outputs: map[string]string{"uname -s && uname -m": tt.output}}
		platform, err := inspectBuildPlatform(runner)
		if err != nil {
			t.Fatalf("inspectBuildPlatform(%q) failed: %v", tt.output, err)
		}
		if platform.OS != "linux" || platform.Arch != tt.arch || platform.Machine != tt.machine {
			t.Fatalf("unexpected platform for %q: %#v", tt.output, platform)
		}
	}
}

func TestInspectBuildPlatformRejectsUnsupportedTargets(t *testing.T) {
	for _, output := range []string{"Darwin\narm64\n", "Linux\nmips64\n", "Linux\narmv6l\n", "invalid\n"} {
		runner := &fakeCommandRunner{outputs: map[string]string{"uname -s && uname -m": output}}
		if _, err := inspectBuildPlatform(runner); err == nil {
			t.Fatalf("expected %q to be rejected", output)
		}
	}
}

func TestDownloadHostedBuildRequestsModulesAndVerifiesELF(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	platform, ok := currentELFPlatform()
	if !ok {
		t.Skipf("test executable architecture %s is not a supported hosted target", runtime.GOARCH)
	}

	var queryModules []string
	var accept string
	api := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Query().Get("os") != platform.OS ||
			request.URL.Query().Get("arch") != platform.Arch {
			t.Errorf("unexpected platform query: %s", request.URL.RawQuery)
		}
		queryModules = request.URL.Query()["p"]
		accept = request.Header.Get("Accept")
		_, _ = writer.Write(content)
	}))
	defer api.Close()

	manifest := &BuildManifest{
		CaddyVersion: "latest",
		Modules: []string{
			"github.com/caddy-dns/cloudflare@v0.2.2",
			"github.com/mholt/caddy-l4",
		},
	}
	reader, err := downloadHostedBuild(context.Background(), api.Client(), api.URL, platform, manifest)
	if err != nil {
		t.Fatalf("downloadHostedBuild failed: %v", err)
	}
	build := reader.(*temporaryBuild)
	path := build.path
	header := make([]byte, 4)
	if _, err := io.ReadFull(reader, header); err != nil {
		t.Fatalf("reading downloaded build: %v", err)
	}
	if string(header) != "\x7fELF" {
		t.Fatalf("unexpected ELF header %q", header)
	}
	if accept != "application/octet-stream" {
		t.Fatalf("unexpected Accept header %q", accept)
	}
	if !slices.Equal(queryModules, manifest.Modules) {
		t.Fatalf("expected module query %v, got %v", manifest.Modules, queryModules)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("closing downloaded build: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("temporary build was not removed: %v", err)
	}
}

func TestDownloadHostedBuildRejectsWrongArchitecture(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	platform, ok := currentELFPlatform()
	if !ok {
		t.Skipf("test executable architecture %s is not a supported hosted target", runtime.GOARCH)
	}
	if platform.Machine == elf.EM_X86_64 {
		platform.Arch = "arm64"
		platform.Machine = elf.EM_AARCH64
	} else {
		platform.Arch = "amd64"
		platform.Machine = elf.EM_X86_64
	}

	api := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = writer.Write(content)
	}))
	defer api.Close()
	manifest := &BuildManifest{CaddyVersion: "latest"}
	if _, err := downloadHostedBuild(context.Background(), api.Client(), api.URL, platform, manifest); err == nil ||
		!strings.Contains(err.Error(), "does not match target") {
		t.Fatalf("expected architecture mismatch, got %v", err)
	}
}

func TestDownloadHostedBuildReportsServiceError(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusBadRequest)
		_, _ = writer.Write([]byte(`{"error":{"message":"module is not registered","id":"build-123"}}`))
	}))
	defer api.Close()
	manifest := &BuildManifest{CaddyVersion: "latest"}
	platform := BuildPlatform{OS: "linux", Arch: "amd64", Machine: elf.EM_X86_64}
	_, err := downloadHostedBuild(context.Background(), api.Client(), api.URL, platform, manifest)
	if err == nil || !strings.Contains(err.Error(), "module is not registered") ||
		!strings.Contains(err.Error(), "build-123") {
		t.Fatalf("unexpected service error: %v", err)
	}
}

func currentELFPlatform() (BuildPlatform, bool) {
	switch runtime.GOARCH {
	case "amd64":
		return BuildPlatform{OS: "linux", Arch: "amd64", Machine: elf.EM_X86_64}, runtime.GOOS == "linux"
	case "arm64":
		return BuildPlatform{OS: "linux", Arch: "arm64", Machine: elf.EM_AARCH64}, runtime.GOOS == "linux"
	case "arm":
		return BuildPlatform{OS: "linux", Arch: "arm", Machine: elf.EM_ARM}, runtime.GOOS == "linux"
	case "386":
		return BuildPlatform{OS: "linux", Arch: "386", Machine: elf.EM_386}, runtime.GOOS == "linux"
	default:
		return BuildPlatform{}, false
	}
}

func TestValidateCustomInstallTransitionAllowsHostedCustomState(t *testing.T) {
	err := ValidateCustomInstallTransition(&server.CaddyState{
		Management: server.CaddyManagementCustom,
		Desired: &server.CaddyDesired{
			Source:       server.CaddySourceDownloadAPI,
			CaddyVersion: "latest",
		},
	}, LifecycleStatus{})
	if err != nil {
		t.Fatalf("expected hosted custom state to permit another custom install: %v", err)
	}
}
