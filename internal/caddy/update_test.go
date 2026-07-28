package caddy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/verna/internal/server"
)

func TestCheckPackageUpdateUsesIsolatedFreshAptPolicy(t *testing.T) {
	const stagingDir = "/tmp/verna-caddy-update.ABC123"
	listsDir := stagingDir + "/lists"
	aptOption := "-o Dir::State::lists=" + shellQuote(listsDir)
	remote := &fakeCustomRemote{
		run: func(command string) (string, error) {
			switch command {
			case "mktemp -d /tmp/verna-caddy-update.XXXXXX":
				return stagingDir + "\n", nil
			case "mkdir -p -- " + shellQuote(listsDir+"/partial"):
				return "", nil
			case "apt-get " + aptOption + " update":
				return "Hit: caddy stable\n", nil
			case "apt-cache " + aptOption + " policy caddy":
				return "Installed: 2.10.2\nCandidate: 2.11.0\n", nil
			case "if dpkg --compare-versions '2.10.2' lt '2.11.0'; then printf 'update'; else printf 'current'; fi":
				return "update", nil
			case "rm -r -- " + shellQuote(stagingDir):
				return "", nil
			default:
				return "", errors.New("unexpected command: " + command)
			}
		},
	}
	observed := LifecycleStatus{
		Selected: &BinaryStatus{Version: "v2.10.2"},
		Package:  PackageStatus{Version: "2.10.2"},
	}
	update, err := checkPackageUpdate(remote, &server.CaddyState{
		Management: server.CaddyManagementPackage,
		Desired: &server.CaddyDesired{
			Source:                  server.CaddySourcePackage,
			PackageAutomaticUpdates: true,
		},
	}, observed)
	if err != nil {
		t.Fatalf("checkPackageUpdate failed: %v", err)
	}
	if !update.Comparable || !update.UpdateAvailable ||
		update.CandidatePackage != "2.11.0" {
		t.Fatalf("unexpected package update: %#v", update)
	}
	if !slices.Contains(remote.calls, "rm -r -- "+shellQuote(stagingDir)) {
		t.Fatalf("isolated apt directory was not cleaned: %v", remote.calls)
	}
}

func TestCheckPackageUpdateRejectsUnsafeTemporaryPath(t *testing.T) {
	remote := &fakeCustomRemote{
		run: func(command string) (string, error) {
			if command == "mktemp -d /tmp/verna-caddy-update.XXXXXX" {
				return "/tmp/not safe;reboot\n", nil
			}
			return "", errors.New("unexpected command")
		},
	}
	_, err := checkPackageUpdate(remote, nil, LifecycleStatus{
		Package: PackageStatus{Version: "2.11.0"},
	})
	if err == nil || !strings.Contains(err.Error(), "unsafe") {
		t.Fatalf("expected unsafe path error, got %v", err)
	}
}

func TestCheckCoreUpdateReportsStoredCustomPolicy(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Accept") != "application/vnd.github+json" {
			t.Errorf("unexpected Accept header %q", request.Header.Get("Accept"))
		}
		_, _ = writer.Write([]byte(`{"tag_name":"v2.12.0"}`))
	}))
	defer api.Close()

	state := &server.CaddyState{
		Management: server.CaddyManagementCustom,
		Desired: &server.CaddyDesired{
			Source:       server.CaddySourceDownloadAPI,
			CaddyVersion: "latest",
			Modules:      []string{"github.com/caddy-dns/cloudflare@v0.2.2"},
		},
	}
	update, err := checkCoreUpdate(context.Background(), api.Client(), api.URL, state, LifecycleStatus{
		Selected: &BinaryStatus{Version: "v2.11.3"},
	})
	if err != nil {
		t.Fatalf("checkCoreUpdate failed: %v", err)
	}
	if !update.Comparable || !update.UpdateAvailable || update.LatestCore != "v2.12.0" ||
		!strings.Contains(update.Policy, "stored manifest") || len(update.Modules) != 1 {
		t.Fatalf("unexpected custom update: %#v", update)
	}
}

func TestCheckCoreUpdateIsInformationalForExternal(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = writer.Write([]byte(`{"tag_name":"v2.11.3"}`))
	}))
	defer api.Close()
	update, err := checkCoreUpdate(context.Background(), api.Client(), api.URL,
		&server.CaddyState{Management: server.CaddyManagementExternal},
		LifecycleStatus{Selected: &BinaryStatus{Version: "custom-devel"}})
	if err != nil {
		t.Fatalf("checkCoreUpdate failed: %v", err)
	}
	if update.Comparable || !strings.Contains(update.Policy, "informational only") {
		t.Fatalf("unexpected external update: %#v", update)
	}
}

func TestFetchLatestCaddyReleaseRejectsInvalidResponse(t *testing.T) {
	tests := []struct {
		status int
		body   string
		want   string
	}{
		{http.StatusForbidden, `{"message":"rate limited"}`, "HTTP 403"},
		{http.StatusOK, `{"tag_name":"latest"}`, "invalid version"},
	}
	for _, tt := range tests {
		api := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.WriteHeader(tt.status)
			_, _ = writer.Write([]byte(tt.body))
		}))
		_, err := fetchLatestCaddyRelease(context.Background(), api.Client(), api.URL)
		api.Close()
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Fatalf("expected %q, got %v", tt.want, err)
		}
	}
}

func TestCompareCaddyVersions(t *testing.T) {
	tests := []struct {
		left  string
		right string
		want  int
		ok    bool
	}{
		{"v2.11.3", "v2.12.0", -1, true},
		{"v2.12.0", "v2.12.0", 0, true},
		{"v3.0.0", "v2.12.0", 1, true},
		{"v2.12.0-beta.1", "v2.12.0", -1, true},
		{"v2.12.0-beta.2", "v2.12.0-beta.11", -1, true},
		{"custom", "v2.12.0", 0, false},
	}
	for _, tt := range tests {
		got, ok := compareCaddyVersions(tt.left, tt.right)
		if got != tt.want || ok != tt.ok {
			t.Errorf("compareCaddyVersions(%q, %q) = (%d, %v), want (%d, %v)",
				tt.left, tt.right, got, ok, tt.want, tt.ok)
		}
	}
}
