package caddy

import (
	"context"
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/verna/internal/server"
	"github.com/jackc/verna/internal/ssh"
)

const (
	hostedDownloadURL    = "https://caddyserver.com/api/download"
	maxHostedBuildSize   = 512 << 20
	maxDownloadErrorSize = 64 << 10
)

// BuildPlatform is the Go OS/architecture pair accepted by Caddy's hosted
// download service, plus the ELF machine expected in the returned artifact.
type BuildPlatform struct {
	OS      string
	Arch    string
	Machine elf.Machine
}

type temporaryBuild struct {
	*os.File
	path string
}

func (build *temporaryBuild) Close() error {
	if build == nil {
		return nil
	}
	var closeErr error
	if build.File != nil {
		closeErr = build.File.Close()
		build.File = nil
	}
	removeErr := os.Remove(build.path)
	if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		removeErr = fmt.Errorf("removing temporary hosted Caddy build: %w", removeErr)
	} else {
		removeErr = nil
	}
	return errors.Join(closeErr, removeErr)
}

// InspectBuildPlatform resolves the target server's kernel and architecture
// before the client requests a hosted artifact.
func InspectBuildPlatform(client *ssh.Client) (BuildPlatform, error) {
	return inspectBuildPlatform(client)
}

func inspectBuildPlatform(runner commandRunner) (BuildPlatform, error) {
	output, err := runner.Run("uname -s && uname -m")
	if err != nil {
		return BuildPlatform{}, fmt.Errorf("inspecting Caddy target platform: %w", err)
	}
	fields := strings.Fields(output)
	if len(fields) != 2 || !strings.EqualFold(fields[0], "linux") {
		return BuildPlatform{}, fmt.Errorf("hosted Caddy builds require a Linux target; server reported %q", strings.TrimSpace(output))
	}

	platform := BuildPlatform{OS: "linux"}
	switch fields[1] {
	case "x86_64", "amd64":
		platform.Arch = "amd64"
		platform.Machine = elf.EM_X86_64
	case "aarch64", "arm64":
		platform.Arch = "arm64"
		platform.Machine = elf.EM_AARCH64
	case "armv7l", "arm":
		platform.Arch = "arm"
		platform.Machine = elf.EM_ARM
	case "i386", "i686", "386":
		platform.Arch = "386"
		platform.Machine = elf.EM_386
	default:
		return BuildPlatform{}, fmt.Errorf("unsupported Linux architecture %q for hosted Caddy builds", fields[1])
	}
	return platform, nil
}

// DownloadHostedBuild streams a build to a private local temporary file,
// verifies that it is an executable for the target platform, rewinds it, and
// returns a reader whose Close also removes the temporary file.
func DownloadHostedBuild(ctx context.Context, platform BuildPlatform, manifest *BuildManifest) (io.ReadCloser, error) {
	if err := ValidateBuildManifest(manifest, server.CaddySourceDownloadAPI); err != nil {
		return nil, err
	}
	client := &http.Client{
		Timeout: 30 * time.Minute,
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many redirects")
			}
			if request.URL.Scheme != "https" {
				return fmt.Errorf("refusing non-HTTPS hosted Caddy build redirect")
			}
			return nil
		},
	}
	return downloadHostedBuild(ctx, client, hostedDownloadURL, platform, manifest)
}

func downloadHostedBuild(
	ctx context.Context,
	client *http.Client,
	endpoint string,
	platform BuildPlatform,
	manifest *BuildManifest,
) (_ io.ReadCloser, retErr error) {
	if client == nil {
		return nil, fmt.Errorf("hosted Caddy download HTTP client is required")
	}
	if err := ValidateBuildManifest(manifest, server.CaddySourceDownloadAPI); err != nil {
		return nil, err
	}
	if platform.OS != "linux" || platform.Arch == "" || platform.Machine == elf.EM_NONE {
		return nil, fmt.Errorf("a supported target platform is required")
	}

	requestURL, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("parsing hosted Caddy download endpoint: %w", err)
	}
	query := requestURL.Query()
	query.Set("os", platform.OS)
	query.Set("arch", platform.Arch)
	for _, module := range manifest.Modules {
		query.Add("p", module)
	}
	requestURL.RawQuery = query.Encode()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("creating hosted Caddy build request: %w", err)
	}
	request.Header.Set("Accept", "application/octet-stream")
	request.Header.Set("Cache-Control", "no-cache")

	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("requesting hosted Caddy build: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, hostedDownloadError(response)
	}
	if response.ContentLength > maxHostedBuildSize {
		return nil, fmt.Errorf("hosted Caddy build is larger than %d bytes", maxHostedBuildSize)
	}

	file, err := os.CreateTemp("", "verna-caddy-download-*")
	if err != nil {
		return nil, fmt.Errorf("creating local Caddy build staging file: %w", err)
	}
	build := &temporaryBuild{File: file, path: file.Name()}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, build.Close())
		}
	}()
	if err := file.Chmod(0700); err != nil {
		return nil, fmt.Errorf("setting local Caddy build staging permissions: %w", err)
	}

	written, err := io.Copy(file, io.LimitReader(response.Body, maxHostedBuildSize+1))
	if err != nil {
		return nil, fmt.Errorf("downloading hosted Caddy build: %w", err)
	}
	if written > maxHostedBuildSize {
		return nil, fmt.Errorf("hosted Caddy build exceeds %d bytes", maxHostedBuildSize)
	}
	if err := file.Sync(); err != nil {
		return nil, fmt.Errorf("syncing hosted Caddy build: %w", err)
	}
	if err := verifyHostedBuildPlatform(file, platform); err != nil {
		return nil, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("rewinding hosted Caddy build: %w", err)
	}
	return build, nil
}

func verifyHostedBuildPlatform(file *os.File, platform BuildPlatform) error {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("reading hosted Caddy build: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("inspecting hosted Caddy build: %w", err)
	}
	binary, err := elf.NewFile(io.NewSectionReader(file, 0, info.Size()))
	if err != nil {
		return fmt.Errorf("hosted Caddy build is not a valid Linux ELF executable: %w", err)
	}
	defer binary.Close()
	if binary.Machine != platform.Machine {
		return fmt.Errorf("hosted Caddy build architecture %s does not match target %s",
			binary.Machine, platform.Arch)
	}
	if binary.Type != elf.ET_EXEC && binary.Type != elf.ET_DYN {
		return fmt.Errorf("hosted Caddy build has unexpected ELF type %s", binary.Type)
	}
	return nil
}

func hostedDownloadError(response *http.Response) error {
	body, readErr := io.ReadAll(io.LimitReader(response.Body, maxDownloadErrorSize))
	if readErr != nil {
		return fmt.Errorf("hosted Caddy build failed with HTTP %d (reading error response: %v)",
			response.StatusCode, readErr)
	}
	var details struct {
		Error struct {
			Message string `json:"message"`
			ID      string `json:"id"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &details) == nil && details.Error.Message != "" {
		if details.Error.ID != "" {
			return fmt.Errorf("hosted Caddy build failed with HTTP %d: %s (id=%s)",
				response.StatusCode, details.Error.Message, details.Error.ID)
		}
		return fmt.Errorf("hosted Caddy build failed with HTTP %d: %s",
			response.StatusCode, details.Error.Message)
	}
	message := strings.TrimSpace(string(body))
	if message == "" {
		message = http.StatusText(response.StatusCode)
	}
	return fmt.Errorf("hosted Caddy build failed with HTTP %d: %s", response.StatusCode, message)
}
