// Package integration_test provides end-to-end tests that connect to a real server over SSH.
//
// # Prerequisites
//
// Fresh Ubuntu 24.04 server with systemd. Verna installs Caddy through its
// official package repository. The server does NOT need to be publicly
// routable — only SSH access is required.
//
// # Setup
//
//	# On the test server (as root):
//	touch /verna-integration-test-target
//
//	# On your local machine, generate a key if needed:
//	ssh-keygen -t ed25519 -f ~/.ssh/verna-test -N ""
//
//	# Copy to server (use IP address if no DNS):
//	ssh-copy-id -i ~/.ssh/verna-test root@<test-server-ip>
//
// # Running
//
// If your SSH agent has a key for the test server:
//
//	VERNA_TEST_SSH_HOST=<ip> go test -v -timeout 600s ./integration_test/
//
// Or with an explicit key file:
//
//	VERNA_TEST_SSH_HOST=<ip> VERNA_TEST_SSH_KEY_FILE=~/.ssh/verna-test go test -v -timeout 600s ./integration_test/
package integration_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/verna/internal/ssh"
)

const (
	markerFile   = "/verna-integration-test-target"
	testAppName  = "verna-itest"
	testDomain   = "verna-itest.example.com"
	vernaRootDir = "/var/lib/verna"
	hookBase     = testAppName + "-deploy-hook"
	jobBase      = "verna-" + testAppName + ".record"
	activeLink   = vernaRootDir + "/apps/" + testAppName + "/slots/active"
)

var (
	vernaBin          string
	testAppTarball    string
	caddyTemplatePath string
	sshHost           string
	sshPort           int
	sshKeyFile        string
	skipRemote        bool
	tmpDir            string
	nextDeploy        time.Time
)

func TestMain(m *testing.M) {
	sshHost = os.Getenv("VERNA_TEST_SSH_HOST")
	sshPort = 22
	if portStr := os.Getenv("VERNA_TEST_SSH_PORT"); portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Invalid VERNA_TEST_SSH_PORT: %v\n", err)
			os.Exit(1)
		}
		sshPort = p
	}
	sshKeyFile = os.Getenv("VERNA_TEST_SSH_KEY_FILE")

	if sshHost == "" {
		fmt.Println("VERNA_TEST_SSH_HOST not set; remote tests will be skipped")
		skipRemote = true
	}

	if !skipRemote {
		client, err := sshConnect()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to connect to test server: %v\n", err)
			os.Exit(1)
		}
		_, err = client.Run("test -f " + markerFile)
		client.Close()
		if err != nil {
			fmt.Fprintf(os.Stderr, "ABORT: marker file %s not found on %s — refusing to run against a non-test server\n", markerFile, sshHost)
			os.Exit(1)
		}
	}

	// Create temp dir for build artifacts.
	var err error
	tmpDir, err = os.MkdirTemp("", "verna-itest-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to create temp dir: %v\n", err)
		os.Exit(1)
	}

	// Build verna binary.
	vernaBin = filepath.Join(tmpDir, "verna")
	if err := buildBinary("./cmd/verna", vernaBin, "", ""); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to build verna: %v\n", err)
		os.Exit(1)
	}

	if !skipRemote {
		// Build test app for the remote server.
		goarch := os.Getenv("VERNA_TEST_GOARCH")
		if goarch == "" {
			goarch = "amd64"
		}
		testAppBinDir := filepath.Join(tmpDir, "testapp-bin")
		os.MkdirAll(testAppBinDir, 0o755)
		testAppBinPath := filepath.Join(testAppBinDir, "testapp")
		if err := buildBinary("./integration_test/testapp", testAppBinPath, "linux", goarch); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to build test app: %v\n", err)
			os.Exit(1)
		}

		const hook = `#!/bin/sh
set -eu
test "$#" = 2
test -z "$2"
test -f ../../shared/setup-ready
test -r testapp
test ! -w testapp
test ! -w .
test ! -w ../../slots
if test "$(id -un)" = daemon; then test ! -r .verna/env/runtime.env; fi
if test -f ../../shared/hold-hook; then exec sleep 180; fi
printf '%s|%s|%s|%s|%s|%s|%s\n' "$(id -un)" "$VERNA_APP" "$VERNA_SLOT" "$PORT" "$FOO" "$(pwd -P)" "$1" >> ../../shared/hooks
echo 'ran deployment migration'
test ! -e ../../shared/fail-hook
`
		if err := os.WriteFile(filepath.Join(testAppBinDir, "migrate"), []byte(hook), 0700); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

		// Verify that even an owner-only executable can run after deployment.
		if err := os.Chmod(testAppBinPath, 0700); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

		// Create tarball.
		testAppTarball = filepath.Join(tmpDir, "testapp.tar.gz")
		cmd := exec.Command("tar", "-czf", testAppTarball, "-C", testAppBinDir, "testapp", "migrate")
		if out, err := cmd.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to create tarball: %v\n%s\n", err, out)
			os.Exit(1)
		}

		// Write caddy handle template file.
		caddyTemplatePath = filepath.Join(tmpDir, "caddy-handle-template.json")
		if err := os.WriteFile(caddyTemplatePath, []byte(`[{"handler": "reverse_proxy", "upstreams": [{"dial": "{{.Dial}}"}]}]`), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to write caddy template: %v\n", err)
			os.Exit(1)
		}

		// Clean server before tests (in case previous run left artifacts).
		cleanupServer()
	}

	code := m.Run()

	if !skipRemote {
		cleanupServer()
	}
	os.RemoveAll(tmpDir)
	os.Exit(code)
}

func requireRemote(t *testing.T) {
	t.Helper()
	if skipRemote {
		t.Skip("VERNA_TEST_SSH_HOST required for remote tests")
	}
}

func sshConnect() (*ssh.Client, error) {
	return ssh.Connect(ssh.ConnectConfig{
		Host:    sshHost,
		User:    "root",
		Port:    sshPort,
		KeyFile: sshKeyFile,
	})
}

func buildBinary(pkg, outputPath, goos, goarch string) error {
	cmd := exec.Command("go", "build", "-o", outputPath, pkg)
	// go test runs with the package directory as working directory; the module
	// root is one level up.
	cmd.Dir = ".."
	cmd.Env = os.Environ()
	if goos != "" {
		cmd.Env = append(cmd.Env, "GOOS="+goos)
	}
	if goarch != "" {
		cmd.Env = append(cmd.Env, "GOARCH="+goarch)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v\n%s", err, out)
	}
	return nil
}

func runVerna(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	// The lifecycle reuses one tarball. Its release ID changes only once
	// per second, so even a failed deploy can collide with the next one.
	if len(args) > 3 && args[0] == "app" && args[3] == "deploy" {
		time.Sleep(time.Until(nextDeploy))
		defer func() { nextDeploy = time.Now().Truncate(time.Second).Add(time.Second) }()
	}
	cmd := exec.Command(vernaBin, args...)
	cmd.Env = append(os.Environ(),
		"VERNA_SSH_HOST="+sshHost,
		"VERNA_SSH_USER=root",
		"VERNA_SSH_PORT="+strconv.Itoa(sshPort),
	)
	if sshKeyFile != "" {
		cmd.Env = append(cmd.Env, "VERNA_SSH_KEY_FILE="+sshKeyFile)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	runErr := cmd.Run()
	return outBuf.String(), errBuf.String(), runErr
}

func runVernaOK(t *testing.T, args ...string) string {
	t.Helper()
	stdout, stderr, err := runVerna(t, args...)
	if err != nil {
		t.Fatalf("verna %v failed: %v\nstdout: %s\nstderr: %s", args, err, stdout, stderr)
	}
	return stdout
}

func runVernaFail(t *testing.T, args ...string) (stdout, stderr string) {
	t.Helper()
	stdout, stderr, err := runVerna(t, args...)
	if err == nil {
		t.Fatalf("verna %v succeeded unexpectedly\nstdout: %s", args, stdout)
	}
	return stdout, stderr
}

// runOnServer executes a command on the test server via SSH and returns stdout.
func runOnServer(t *testing.T, command string) string {
	t.Helper()
	client, err := sshConnect()
	if err != nil {
		t.Fatalf("SSH connect failed: %v", err)
	}
	defer client.Close()
	out, err := client.Run(command)
	if err != nil {
		t.Fatalf("remote command %q failed: %v\noutput: %s", command, err, out)
	}
	return out
}

func assertTargetStopped(t *testing.T, slot string) {
	t.Helper()
	unit := testAppName + "@" + slot + ".service"
	out := runOnServer(t, "systemctl show -p ActiveState -p UnitFileState "+unit)
	if !strings.Contains(out, "UnitFileState=disabled") ||
		(!strings.Contains(out, "ActiveState=inactive") && !strings.Contains(out, "ActiveState=failed")) {
		t.Fatalf("failed target %s must remain stopped and disabled: %s", unit, out)
	}
}

func assertPendingRoute(t *testing.T) {
	t.Helper()
	out := runOnServer(t, `curl -sS -o /dev/null -w '%{http_code}' -H 'Host: `+testDomain+`' http://127.0.0.1/health`)
	if out != "503" {
		t.Fatalf("expected HTTP 503 before first healthy deployment, got %q", out)
	}
}

func assertActiveRelease(t *testing.T, slot string) {
	t.Helper()
	if slot == "" {
		runOnServer(t, "test ! -e "+activeLink+" && test ! -L "+activeLink)
		return
	}
	got := runOnServer(t, "test -x "+activeLink+"/testapp && test -f "+activeLink+"/.verna/env/runtime.env && readlink "+activeLink)
	if got != slot+"\n" {
		t.Fatalf("slots/active points to %q, want %s", got, slot)
	}
}

func downloadServerFile(t *testing.T, remotePath, localPath string) {
	t.Helper()
	client, err := sshConnect()
	if err != nil {
		t.Fatalf("connecting to download %s: %v", remotePath, err)
	}
	defer client.Close()
	content, err := client.Run("cat -- " + fmt.Sprintf("%q", remotePath))
	if err != nil {
		t.Fatalf("downloading %s: %v", remotePath, err)
	}
	if err := os.WriteFile(localPath, []byte(content), 0o755); err != nil {
		t.Fatalf("writing downloaded %s: %v", localPath, err)
	}
}

// disableCaddyAutoHTTPS disables automatic HTTPS on all Caddy servers via the admin API.
func disableCaddyAutoHTTPS(t *testing.T) {
	t.Helper()
	client, err := sshConnect()
	if err != nil {
		t.Fatalf("SSH connect failed: %v", err)
	}
	defer client.Close()

	// List servers and disable auto-HTTPS on each.
	out, err := client.Run(`curl -sf http://localhost:2019/config/apps/http/servers`)
	if err != nil {
		// No servers yet, nothing to disable.
		return
	}

	var servers map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &servers); err != nil {
		t.Fatalf("parsing Caddy server map: %v\n%s", err, out)
	}
	for name := range servers {
		endpoint := "http://localhost:2019/config/apps/http/servers/" +
			url.PathEscape(name) + "/automatic_https"
		if _, err := client.Run(fmt.Sprintf(
			`curl -sf -X PUT -H "Content-Type: application/json" -d '{"disable": true}' %q`,
			endpoint,
		)); err != nil {
			t.Fatalf("disabling automatic HTTPS on Caddy server %q: %v", name, err)
		}
	}
}

func cleanupServer() {
	client, err := sshConnect()
	if err != nil {
		fmt.Fprintf(os.Stderr, "cleanup: failed to connect: %v\n", err)
		return
	}
	defer client.Close()

	// Stop and disable test app systemd units.
	client.Run("systemctl stop " + hookBase + "@blue.service " + hookBase + "@green.service")
	client.Run("rm -f /etc/systemd/system/" + hookBase + "@.service")
	client.Run("systemctl disable --now " + jobBase + ".timer")
	client.Run("systemctl stop " + jobBase + ".service")
	client.Run("rm -f /etc/systemd/system/" + jobBase + ".timer /etc/systemd/system/" + jobBase + ".service /var/lib/systemd/timers/stamp-" + jobBase + ".timer")
	client.Run(fmt.Sprintf("systemctl stop %s@blue.service %s@green.service 2>/dev/null", testAppName, testAppName))
	client.Run(fmt.Sprintf("systemctl disable %s@blue.service %s@green.service 2>/dev/null", testAppName, testAppName))

	// Remove systemd unit file and drop-in directory.
	client.Run(fmt.Sprintf("rm -f /etc/systemd/system/%s@.service", testAppName))
	client.Run(fmt.Sprintf("rm -rf /etc/systemd/system/%s@.service.d", testAppName))
	client.Run("systemctl daemon-reload")

	// Remove Caddy route for test app.
	client.Run(fmt.Sprintf(`curl -sf -X DELETE http://localhost:2019/id/verna_%s 2>/dev/null`, testAppName))

	// Remove the "verna" Caddy server if it exists (created by server init when no servers exist).
	client.Run(`curl -sf -X DELETE http://localhost:2019/config/apps/http/servers/verna 2>/dev/null`)

	// Remove app directory and OS user.
	client.Run(fmt.Sprintf("rm -rf %s/apps/%s", vernaRootDir, testAppName))
	client.Run(fmt.Sprintf("userdel %s 2>/dev/null", testAppName))

	// Remove marker files written by the SetupScript test.
	client.Run("rm -f /tmp/verna-itest-setup-count /tmp/verna-itest-setup-env")

	// Remove entire verna directory to return to virgin state.
	client.Run(fmt.Sprintf("rm -rf %s", vernaRootDir))

	// Remove the Caddy package lifecycle installed by this suite. The marker
	// file check above makes the target an explicitly disposable test host.
	client.Run("systemctl disable --now caddy-api.service 2>/dev/null")
	client.Run("systemctl disable --now caddy.service 2>/dev/null")
	client.Run("systemctl stop caddy-api.service 2>/dev/null")
	client.Run("systemctl stop caddy.service 2>/dev/null")
	client.Run("if test \"$(dpkg-divert --truename /usr/bin/caddy 2>/dev/null)\" = /usr/bin/caddy.default; then update-alternatives --set caddy /usr/bin/caddy.default 2>/dev/null || true; update-alternatives --remove-all caddy 2>/dev/null || true; dpkg-divert --remove --rename --divert /usr/bin/caddy.default /usr/bin/caddy 2>/dev/null || true; fi")
	client.Run("DEBIAN_FRONTEND=noninteractive apt-get purge -y caddy")
	client.Run("rm -rf /usr/local/lib/verna/caddy")
	client.Run("rm -f /usr/local/bin/caddy /etc/systemd/system/caddy.service")
	client.Run("rm -f /usr/share/keyrings/caddy-stable-archive-keyring.gpg /etc/apt/sources.list.d/caddy-stable.list /etc/apt/apt.conf.d/52verna-caddy")
	client.Run("rm -rf /var/lib/caddy /var/log/caddy")
	client.Run("systemctl daemon-reload")
}

func TestFullLifecycle(t *testing.T) {
	requireRemote(t)

	// ServerInit
	t.Run("ServerInit", func(t *testing.T) {
		out := runVernaOK(t, "server", "init")
		if !strings.Contains(out, "Server initialized") && !strings.Contains(out, "already initialized") {
			t.Fatalf("unexpected output: %s", out)
		}
	})
	if t.Failed() {
		return
	}

	// External Caddy preservation: even a selected binary that is not running
	// must block package installation until explicit adoption.
	t.Run("ExternalCaddyPreservation", func(t *testing.T) {
		runOnServer(t, "install -m 0755 /bin/true /usr/local/bin/caddy")
		before := strings.TrimSpace(runOnServer(t, "sha256sum /usr/local/bin/caddy"))
		_, stderr := runVernaFail(t, "server", "caddy", "install", "--source", "package")
		if !strings.Contains(stderr, "externally managed") {
			t.Fatalf("expected external ownership refusal, got: %s", stderr)
		}
		after := strings.TrimSpace(runOnServer(t, "sha256sum /usr/local/bin/caddy"))
		if before != after {
			t.Fatalf("external binary changed: before=%q after=%q", before, after)
		}
		runOnServer(t, "test \"$(dpkg-query -W -f='${Status}' caddy 2>/dev/null || true)\" != 'install ok installed'")
		runOnServer(t, "rm -f /usr/local/bin/caddy")
	})
	if t.Failed() {
		return
	}

	// ServerCaddyInstall
	t.Run("ServerInstallCaddy", func(t *testing.T) {
		out := runVernaOK(t, "server", "caddy", "install", "--source", "package")
		if !strings.Contains(out, "installed and running through caddy-api.service") {
			t.Fatalf("unexpected output: %s", out)
		}
		runOnServer(t, "systemctl is-enabled --quiet caddy-api.service")
		runOnServer(t, "systemctl is-active --quiet caddy-api.service")
		runOnServer(t, "! systemctl is-enabled --quiet caddy.service")
		runOnServer(t, "! systemctl is-active --quiet caddy.service")
		runOnServer(t, "test -f /etc/apt/apt.conf.d/52verna-caddy")
		runOnServer(t, "test \"$(systemctl is-enabled apt-daily.timer)\" = enabled")
		runOnServer(t, "test \"$(systemctl is-enabled apt-daily-upgrade.timer)\" = enabled")

		status := runVernaOK(t, "server", "caddy", "status")
		for _, expected := range []string{
			"Management:    package",
			"Source:        package",
			"Service:       caddy-api.service",
			"Package repo:  yes",
			"package=yes, scheduler=yes, timers=yes, caddy-origin=yes",
			"Drift:         none detected",
		} {
			if !strings.Contains(status, expected) {
				t.Fatalf("package status missing %q:\n%s", expected, status)
			}
		}
	})
	if t.Failed() {
		return
	}

	// The official package's upgrade maintainer script must restart the active
	// API unit and leave the Caddyfile-oriented unit disabled.
	t.Run("CaddyPackageUpdateActivation", func(t *testing.T) {
		runOnServer(t, "DEBIAN_FRONTEND=noninteractive apt-get install --reinstall -y caddy")
		runOnServer(t, "systemctl is-enabled --quiet caddy-api.service")
		runOnServer(t, "systemctl is-active --quiet caddy-api.service")
		runOnServer(t, "! systemctl is-enabled --quiet caddy.service")
		runOnServer(t, "! systemctl is-active --quiet caddy.service")
		runOnServer(t, `pid="$(systemctl show --property=MainPID --value caddy-api.service)"; test "$(sha256sum /usr/bin/caddy | cut -d' ' -f1)" = "$(sha256sum /proc/"$pid"/exe | cut -d' ' -f1)"`)
		runOnServer(t, "curl -sf http://127.0.0.1:2019/config/ >/dev/null")
	})
	if t.Failed() {
		return
	}

	t.Run("CaddyPackageUpgrade", func(t *testing.T) {
		out := runVernaOK(t, "server", "caddy", "upgrade")
		if !strings.Contains(out, "upgraded and running through caddy-api.service") {
			t.Fatalf("unexpected package upgrade output: %s", out)
		}
	})
	if t.Failed() {
		return
	}

	// Disable Caddy auto-HTTPS so it doesn't try to provision certs for the test domain.
	disableCaddyAutoHTTPS(t)

	// ServerDoctor
	t.Run("ServerDoctor", func(t *testing.T) {
		out := runVernaOK(t, "server", "doctor")
		if !strings.Contains(out, "verna.json") {
			t.Fatalf("unexpected output: %s", out)
		}
	})
	if t.Failed() {
		return
	}

	// AppInit
	t.Run("AppInit", func(t *testing.T) {
		out := runVernaOK(t, "app", "--app", testAppName, "init",
			"--domain", testDomain,
			"--exec-path", "testapp",
		)
		if !strings.Contains(out, "initialized") {
			t.Fatalf("unexpected output: %s", out)
		}
		assertActiveRelease(t, "")
		assertPendingRoute(t)
	})
	if t.Failed() {
		return
	}

	// AppList
	t.Run("AppList", func(t *testing.T) {
		out := runVernaOK(t, "app", "list")
		if !strings.Contains(out, testAppName) {
			t.Fatalf("app not in list: %s", out)
		}
		if !strings.Contains(out, testDomain) {
			t.Fatalf("domain not in list: %s", out)
		}

		if !strings.Contains(out, "ACTIVE") {
			t.Fatalf("missing table header: %s", out)
		}

		quiet := runVernaOK(t, "app", "list", "--quiet")
		if strings.TrimSpace(quiet) != testAppName {
			t.Fatalf("unexpected quiet output: %q", quiet)
		}
	})
	if t.Failed() {
		return
	}

	// AppConfigList
	t.Run("AppConfigList", func(t *testing.T) {
		out := runVernaOK(t, "app", "--app", testAppName, "config", "list")
		if !strings.Contains(out, testDomain) {
			t.Fatalf("domain not in config list: %s", out)
		}
		if !strings.Contains(out, "testapp") {
			t.Fatalf("exec-path not in config list: %s", out)
		}
	})
	if t.Failed() {
		return
	}

	// AppConfigGet
	t.Run("AppConfigGet", func(t *testing.T) {
		out := runVernaOK(t, "app", "--app", testAppName, "config", "get", "exec-path")
		if strings.TrimSpace(out) != "testapp" {
			t.Fatalf("unexpected exec-path: %q", out)
		}
	})
	if t.Failed() {
		return
	}

	// AppConfigSet
	t.Run("AppConfigSet", func(t *testing.T) {
		runVernaOK(t, "app", "--app", testAppName, "config", "set",
			"--health-check-timeout", "20",
		)
		out := runVernaOK(t, "app", "--app", testAppName, "config", "get", "health-check-timeout")
		if strings.TrimSpace(out) != "20" {
			t.Fatalf("health-check-timeout not updated: %q", out)
		}

		// Invalid exec paths are rejected before anything reaches the server.
		_, stderr := runVernaFail(t, "app", "--app", testAppName, "config", "set", "--exec-path", "../evil")
		if !strings.Contains(stderr, "invalid --exec-path") {
			t.Fatalf("expected exec-path validation error, got: %s", stderr)
		}
	})
	if t.Failed() {
		return
	}

	// AppEnv
	t.Run("AppEnv", func(t *testing.T) {
		runVernaOK(t, "app", "--app", testAppName, "env", "set", "FOO=bar", "BAZ=qux")

		out := runVernaOK(t, "app", "--app", testAppName, "env", "get", "FOO")
		if strings.TrimSpace(out) != "bar" {
			t.Fatalf("FOO != bar: %q", out)
		}

		out = runVernaOK(t, "app", "--app", testAppName, "env", "list")
		if !strings.Contains(out, "BAZ=qux") {
			t.Fatalf("BAZ not in env list: %s", out)
		}

		runVernaOK(t, "app", "--app", testAppName, "env", "unset", "BAZ")
		_, _, err := runVerna(t, "app", "--app", testAppName, "env", "get", "BAZ")
		if err == nil {
			t.Fatal("expected error getting unset BAZ")
		}

		// PORT and the VERNA_ prefix are reserved.
		_, stderr := runVernaFail(t, "app", "--app", testAppName, "env", "set", "VERNA_SLOT=evil")
		if !strings.Contains(stderr, "reserved") {
			t.Fatalf("expected VERNA_ prefix rejection, got: %s", stderr)
		}
		runVernaFail(t, "app", "--app", testAppName, "env", "set", "PORT=1234")
	})
	if t.Failed() {
		return
	}

	const literal = `--literal=$PORT %i ""; $(false)`
	setTimer := []string{"app", "--app", testAppName, "timer", "set", "--name", "record", "--on-calendar", "daily",
		"--randomized-delay", "5min", "--", "testapp", "--record-job", literal}
	runJob := func(t *testing.T) string {
		t.Helper()
		runVernaOK(t, "app", "--app", testAppName, "timer", "run", "record")
		dir := strings.TrimSpace(runOnServer(t, "readlink -f "+activeLink))
		port := runOnServer(t, "head -n 1 "+activeLink+"/.verna/env/runtime.env")
		want := dir + "/testapp\n" + dir + "\n" + port + "bar\n" + literal + "\n"
		if got := runOnServer(t, "cat "+vernaRootDir+"/apps/"+testAppName+"/shared/job"); got != want {
			t.Fatalf("job recorded %q, want %q", got, want)
		}
		return dir
	}
	t.Run("TimerBeforeFirstDeploy", func(t *testing.T) {
		runVernaOK(t, "app", "--app", testAppName, "timer", "set", "--name", "record", "--on-calendar", "daily", "--", "missing job")
		_, failure := runVernaFail(t, "app", "--app", testAppName, "deploy",
			"--caddy-handle-template-path", caddyTemplatePath, testAppTarball)
		if !strings.Contains(failure, "timer record executable missing job") {
			t.Fatal(failure)
		}
		runOnServer(t, "test ! -L "+vernaRootDir+"/apps/"+testAppName+"/slots/blue")
		_, stderr, err := runVerna(t, setTimer...)
		if err != nil || !strings.Contains(stderr, "first successful deploy") {
			t.Fatalf("setting pre-deploy timer: %v, %s", err, stderr)
		}
		runVernaFail(t, "app", "--app", testAppName, "timer", "run", "record")
		assertActiveRelease(t, "")
		runOnServer(t, "systemctl is-enabled --quiet "+jobBase+".timer && systemctl is-active --quiet "+jobBase+".timer")
	})
	if t.Failed() {
		return
	}

	t.Run("FirstDeployStartupTimeout", func(t *testing.T) {
		// Simulate an app initialized by an older client that proxied to blue.
		const legacy = `{"@id":"verna_` + testAppName + `","match":[{"host":["` + testDomain + `"]}],"handle":[{"handler":"reverse_proxy","upstreams":[{"dial":"127.0.0.1:18001"}]}]}`
		runOnServer(t, `curl -sf -X PATCH -H 'Content-Type: application/json' -d '`+legacy+`' http://localhost:2019/id/verna_`+testAppName)

		// The test app serves HTTP but never sends READY=1.
		path := filepath.Join(t.TempDir(), "notify.conf")
		if err := os.WriteFile(path, []byte("[Service]\nType=notify\nNotifyAccess=main\nTimeoutStartSec=2s\n"), 0600); err != nil {
			t.Fatal(err)
		}
		runVernaOK(t, "app", "--app", testAppName, "config", "set", "--systemd-dropin-path", path)
		_, stderr := runVernaFail(t, "app", "--app", testAppName, "deploy",
			"--caddy-handle-template-path", caddyTemplatePath, testAppTarball)
		if !strings.Contains(stderr, "restarting "+testAppName+"@blue.service") {
			t.Fatal(stderr)
		}
		assertTargetStopped(t, "blue")
		assertPendingRoute(t)
		assertActiveRelease(t, "")
		runVernaOK(t, "app", "--app", testAppName, "config", "set", "--systemd-dropin-path", "")
	})
	if t.Failed() {
		return
	}

	// DeployFirst
	t.Run("DeployFirst", func(t *testing.T) {
		out := runVernaOK(t, "app", "--app", testAppName, "deploy",
			"--caddy-handle-template-path", caddyTemplatePath,
			testAppTarball,
		)
		if !strings.Contains(out, "Deploy complete") {
			t.Fatalf("deploy did not complete: %s", out)
		}
		if !strings.Contains(out, "blue") {
			t.Fatalf("expected blue slot: %s", out)
		}
		assertActiveRelease(t, "blue")

		// Check filesystem access outside the service sandbox.
		runOnServer(t, `set -eu
cd -P `+activeLink+`
test "$(stat -c %U:%G:%a testapp)" = root:root:755
test "$(stat -c %U:%G:%a .verna/env/runtime.env)" = root:`+testAppName+`:640
test "$(stat -c %a .verna/caddy-handle-template.json)" = 600
runuser -u nobody -- sh -ec '
    test -x testapp
    test -r testapp
    test ! -w testapp
    test ! -r .verna/env/runtime.env
    test ! -r .verna/caddy-handle-template.json
'
test -z "$(find . ! -user root -print -quit)"
runuser -u `+testAppName+` -- sh -ec '
    test -r testapp
    test -x testapp
    test ! -w .
    test ! -w testapp
    test ! -w migrate
    test ! -w .verna/env/runtime.env
    test -w ../../shared
'`)

		// Verify the app is reachable through Caddy.
		healthOut := runOnServer(t, fmt.Sprintf(`curl -sf -H "Host: %s" http://127.0.0.1:80/health`, testDomain))
		if !strings.Contains(healthOut, "ok") {
			t.Fatalf("app not reachable through Caddy: %s", healthOut)
		}
	})
	if t.Failed() {
		return
	}

	t.Run("EnvRestartHealth", func(t *testing.T) {
		runVernaOK(t, "app", "--app", testAppName, "config", "set",
			"--health-check-path", "/internal/tls-ask", "--health-check-timeout", "1")
		for _, change := range [][]string{{"set", "ENV_CHECK=saved"}, {"unset", "ENV_CHECK"}} {
			_, stderr := runVernaFail(t, append([]string{"app", "--app", testAppName, "env"}, change...)...)
			for _, want := range []string{"environment changes were saved", "HTTP 404", "verna app env", "verna app logs"} {
				if !strings.Contains(stderr, want) {
					t.Fatalf("expected %q in %s", want, stderr)
				}
			}
			out := runVernaOK(t, "app", "--app", testAppName, "env", "list")
			if strings.Contains(out, "ENV_CHECK=saved") != (change[0] == "set") {
				t.Fatalf("unexpected saved environment after %s", change[0])
			}
			runOnServer(t, "systemctl is-enabled --quiet "+testAppName+"@blue.service && systemctl is-active --quiet "+testAppName+"@blue.service")
		}
		runVernaOK(t, "app", "--app", testAppName, "config", "set",
			"--health-check-path", "/health", "--health-check-timeout", "20")
	})
	if t.Failed() {
		return
	}

	// SystemdSecurityScore — the deployed unit runs under the hardened sandbox
	// (the deploy's health check proves the app starts under it); assert that
	// systemd-analyze agrees the sandbox is meaningfully strict.
	t.Run("SystemdSecurityScore", func(t *testing.T) {
		out := runOnServer(t, fmt.Sprintf("systemd-analyze security --no-pager %s@blue.service", testAppName))
		m := regexp.MustCompile(`Overall exposure level for [^:]+: ([0-9.]+)`).FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("could not find overall exposure level in systemd-analyze output:\n%s", out)
		}
		score, err := strconv.ParseFloat(m[1], 64)
		if err != nil {
			t.Fatalf("could not parse exposure level %q: %v", m[1], err)
		}
		if score >= 3.0 {
			t.Fatalf("exposure level %.1f is not < 3.0 (\"OK\"); sandbox regressed?\n%s", score, out)
		}
	})
	if t.Failed() {
		return
	}

	// StatusAfterDeploy
	t.Run("StatusAfterDeploy", func(t *testing.T) {
		out := runVernaOK(t, "app", "--app", testAppName, "status")
		if !strings.Contains(out, testDomain) {
			t.Fatalf("domain not in status: %s", out)
		}
		if !strings.Contains(out, "blue") {
			t.Fatalf("active slot not shown: %s", out)
		}
		if strings.Contains(out, "Active link:") {
			t.Fatalf("unexpected active link warning: %s", out)
		}
		// Simulate an app deployed before slots/active existed. Status must
		// leave it missing for timer set to repair.
		runOnServer(t, "unlink "+activeLink)
		out = runVernaOK(t, "app", "--app", testAppName, "status")
		if !strings.Contains(out, "Active link: out of sync — missing, expected blue") {
			t.Fatalf("missing link not reported: %s", out)
		}
		assertActiveRelease(t, "")
	})
	if t.Failed() {
		return
	}

	var firstRelease string
	t.Run("TimerFirstRelease", func(t *testing.T) {
		runVernaOK(t, setTimer...)
		assertActiveRelease(t, "blue")
		runOnServer(t, "ln -sfn green "+activeLink)
		runVernaOK(t, setTimer...)
		assertActiveRelease(t, "blue")
		runVernaFail(t, "app", "--app", testAppName, "timer", "set", "--name", "record", "--on-calendar", "broken", "--", "testapp")
		runVernaFail(t, "app", "--app", testAppName, "timer", "set", "--name", "record", "--on-calendar", "daily", "--randomized-delay", "broken", "--", "testapp")
		runVernaFail(t, "app", "--app", testAppName, "timer", "set", "--name", "record", "--on-calendar", "weekly", "--", "missing")
		out := runVernaOK(t, "app", "--app", testAppName, "timer", "list")
		if !regexp.MustCompile(`[0-9]{4}-[0-9]{2}-[0-9]{2}`).MatchString(out) {
			t.Fatalf("expected a next trigger time in timer list: %s", out)
		}
		for _, want := range []string{"record", "daily", "5min", "active", "NEXT", "LAST"} {
			if !strings.Contains(out, want) {
				t.Fatalf("missing %q in timer list: %s", want, out)
			}
		}
		// Simulate a lost connection after saving the timer but before
		// publishing the units.
		runOnServer(t, "systemctl disable --now "+jobBase+".timer && rm /etc/systemd/system/"+jobBase+".{timer,service} && systemctl daemon-reload")
		_, stderr := runVernaFail(t, "app", "--app", testAppName, "timer", "run", "record")
		if !strings.Contains(stderr, "timer set") || strings.Contains(stderr, "journalctl") {
			t.Fatalf("unexpected missing job error: %s", stderr)
		}
		runVernaOK(t, setTimer...)
		firstRelease = runJob(t)
	})
	if t.Failed() {
		return
	}

	t.Run("TimerStaleLinkOnFailedDeploy", func(t *testing.T) {
		runVernaOK(t, "app", "--app", testAppName, "config", "set",
			"--health-check-path", "/internal/tls-ask", "--health-check-timeout", "1")
		runOnServer(t, "ln -sfn green "+activeLink)
		_, stderr := runVernaFail(t, "app", "--app", testAppName, "deploy",
			"--caddy-handle-template-path", caddyTemplatePath, testAppTarball)
		if !strings.Contains(stderr, "health check failed") {
			t.Fatal(stderr)
		}
		assertTargetStopped(t, "green")
		// Check before timer run has a chance to repair the link.
		assertActiveRelease(t, "blue")
		if runJob(t) != firstRelease {
			t.Fatal("job ran a failed deployment")
		}
		runVernaOK(t, "app", "--app", testAppName, "config", "set",
			"--health-check-path", "/health", "--health-check-timeout", "20")
	})
	if t.Failed() {
		return
	}

	// DeploySecond — should go to green
	t.Run("DeploySecond", func(t *testing.T) {
		// Only the job template is stale. Repair it without rewriting or
		// restarting the timer, even though the web unit hash still matches.
		const service = "/etc/systemd/system/" + jobBase + ".service"
		const timer = "/etc/systemd/system/" + jobBase + ".timer"
		const snapshot = "sha256sum " + service + " && stat -c %i " + timer + " && systemctl show -p InvocationID " + jobBase + ".timer"
		before := runOnServer(t, snapshot)
		runOnServer(t, "sed -i '/^ProtectSystem=/d' "+service)
		if out := runVernaOK(t, "app", "--app", testAppName, "status"); !strings.Contains(out, jobBase+".service") {
			t.Fatalf("missing service drift: %s", out)
		}
		out := runVernaOK(t, "app", "--app", testAppName, "deploy",
			"--caddy-handle-template-path", caddyTemplatePath,
			testAppTarball,
		)
		if !strings.Contains(out, "Deploy complete") {
			t.Fatalf("deploy did not complete: %s", out)
		}
		if !strings.Contains(out, "green") {
			t.Fatalf("expected green slot for second deploy: %s", out)
		}
		if after := runOnServer(t, snapshot); after != before {
			t.Fatalf("job not repaired or schedule reset: before %q after %q", before, after)
		}
		if out := runVernaOK(t, "app", "--app", testAppName, "status"); strings.Contains(out, jobBase+".service") {
			t.Fatalf("job still stale after deploy: %s", out)
		}
		assertActiveRelease(t, "green")
		if runJob(t) == firstRelease {
			t.Fatal("job still ran the first release")
		}
	})
	if t.Failed() {
		return
	}

	// Rollback — should go back to blue
	t.Run("Rollback", func(t *testing.T) {
		out := runVernaOK(t, "app", "--app", testAppName, "rollback")
		if !strings.Contains(out, "Rollback complete") {
			t.Fatalf("rollback did not complete: %s", out)
		}
		if !strings.Contains(out, "blue") {
			t.Fatalf("expected rollback to blue: %s", out)
		}
		assertActiveRelease(t, "blue")

		if runJob(t) != firstRelease {
			t.Fatal("job did not follow rollback")
		}
		// Verify traffic actually switched through Caddy.
		healthOut := runOnServer(t, fmt.Sprintf(`curl -sf -H "Host: %s" http://127.0.0.1:80/health`, testDomain))
		if !strings.Contains(healthOut, "ok") {
			t.Fatalf("app not reachable through Caddy after rollback: %s", healthOut)
		}
	})
	if t.Failed() {
		return
	}

	t.Run("FailedRollbackPreservesActiveLink", func(t *testing.T) {
		// Without a domain the test app's ask handler always returns 404.
		runVernaOK(t, "app", "--app", testAppName, "config", "set",
			"--health-check-path", "/internal/tls-ask", "--health-check-timeout", "1")
		before := runOnServer(t, "stat -c %i "+activeLink)
		_, stderr := runVernaFail(t, "app", "--app", testAppName, "rollback")
		if !strings.Contains(stderr, "health check failed, rollback aborted") {
			t.Fatal(stderr)
		}
		assertTargetStopped(t, "green")
		assertActiveRelease(t, "blue")
		if after := runOnServer(t, "stat -c %i "+activeLink); after != before {
			t.Fatal("failed rollback replaced slots/active")
		}
		runVernaOK(t, "app", "--app", testAppName, "config", "set",
			"--health-check-path", "/health", "--health-check-timeout", "20")
	})
	if t.Failed() {
		return
	}

	t.Run("ActiveLinkWarning", func(t *testing.T) {
		// Block link replacement without affecting the services or Caddy.
		runOnServer(t, "unlink "+activeLink+" && touch "+activeLink)
		out, stderr, err := runVerna(t, "app", "--app", testAppName, "rollback")
		const warning = "updating slots/active failed"
		if err != nil || !strings.Contains(stderr, warning) || strings.Contains(out, warning) {
			t.Fatalf("expected successful rollback with stderr warning: %v, stdout %q stderr %q", err, out, stderr)
		}
		out = runVernaOK(t, "app", "--app", testAppName, "status")
		if !strings.Contains(out, "Active link: out of sync — not a symlink, expected green") {
			t.Fatalf("expected drift after committed rollback: %s", out)
		}
		runOnServer(t, "unlink "+activeLink)
		runVernaOK(t, "app", "--app", testAppName, "rollback")
		assertActiveRelease(t, "blue")
	})
	if t.Failed() {
		return
	}

	// CaddyRouteSync — repair an out-of-band deletion, then prune only a stale
	// reserved route while preserving unrelated administrator configuration.
	t.Run("CaddyRouteSync", func(t *testing.T) {
		runOnServer(t, fmt.Sprintf(
			`curl -sf -X DELETE http://localhost:2019/id/verna_%s`,
			testAppName,
		))

		out := runVernaOK(t, "server", "caddy", "sync", "--dry-run")
		if !strings.Contains(out, "create") || !strings.Contains(out, "verna_"+testAppName) {
			t.Fatalf("dry-run did not classify missing route:\n%s", out)
		}
		runOnServer(t, fmt.Sprintf(
			`test "$(curl -s -o /dev/null -w '%%{http_code}' http://localhost:2019/id/verna_%s)" = 404`,
			testAppName,
		))

		out = runVernaOK(t, "server", "caddy", "sync")
		if !strings.Contains(out, "created") {
			t.Fatalf("sync did not report repaired route:\n%s", out)
		}
		healthOut := runOnServer(t, fmt.Sprintf(
			`curl -sf -H "Host: %s" http://127.0.0.1:80/health`,
			testDomain,
		))
		if !strings.Contains(healthOut, "ok") {
			t.Fatalf("app not reachable after route sync: %s", healthOut)
		}

		runOnServer(t, `curl -sf -X POST -H "Content-Type: application/json" -d '{"@id":"verna_stale_itest","handle":[{"handler":"static_response","body":"stale"}]}' http://localhost:2019/config/apps/http/servers/verna/routes`)
		runOnServer(t, `curl -sf -X POST -H "Content-Type: application/json" -d '{"@id":"administrator_itest","handle":[{"handler":"static_response","body":"admin"}]}' http://localhost:2019/config/apps/http/servers/verna/routes`)

		out = runVernaOK(t, "server", "caddy", "sync", "--dry-run", "--prune")
		if !strings.Contains(out, "verna_stale_itest") {
			t.Fatalf("prune dry-run did not list stale route:\n%s", out)
		}
		out = runVernaOK(t, "server", "caddy", "sync", "--prune", "--yes")
		if !strings.Contains(out, "1 stale route(s) pruned") {
			t.Fatalf("prune did not report one removal:\n%s", out)
		}
		runOnServer(t, `test "$(curl -s -o /dev/null -w '%{http_code}' http://localhost:2019/id/verna_stale_itest)" = 404`)
		runOnServer(t, `test "$(curl -s -o /dev/null -w '%{http_code}' http://localhost:2019/id/administrator_itest)" = 200`)
		runOnServer(t, `curl -sf -X DELETE http://localhost:2019/id/administrator_itest`)
	})
	if t.Failed() {
		return
	}

	// CaddyCustomLifecycle — use the package binary itself as a BYO artifact,
	// then append harmless ELF trailing data to produce a second valid digest.
	// This exercises content addressing, complete-config preservation, retained
	// rollback, and the transition back to the package alternative.
	t.Run("CaddyCustomLifecycle", func(t *testing.T) {
		candidateOne := filepath.Join(tmpDir, "caddy-custom-one")
		candidateTwo := filepath.Join(tmpDir, "caddy-custom-two")
		downloadServerFile(t, "/usr/bin/caddy", candidateOne)
		content, err := os.ReadFile(candidateOne)
		if err != nil {
			t.Fatalf("reading first custom candidate: %v", err)
		}
		if err := os.WriteFile(candidateTwo, append(content, 0), 0o755); err != nil {
			t.Fatalf("writing second custom candidate: %v", err)
		}

		runOnServer(t, `curl -sf -X POST -H "Content-Type: application/json" -d '{"@id":"administrator_custom_itest","handle":[{"handler":"static_response","body":"preserve-me"}]}' http://localhost:2019/config/apps/http/servers/verna/routes`)

		out := runVernaOK(t, "server", "caddy", "install",
			"--source", "binary", "--binary", candidateOne)
		if !strings.Contains(out, "Custom Caddy") || !strings.Contains(out, "installed") {
			t.Fatalf("unexpected custom install output: %s", out)
		}
		runOnServer(t, `test "$(update-alternatives --query caddy | sed -n 's/^Status: //p')" = manual`)
		runOnServer(t, `readlink -e /usr/bin/caddy | grep -Eq '^/usr/local/lib/verna/caddy/[0-9a-f]{64}/caddy$'`)

		brokenCandidate := filepath.Join(tmpDir, "caddy-custom-drops-config")
		brokenScript := `#!/bin/sh
if [ "$1" = run ]; then
	exec /usr/bin/caddy.default run --environ
fi
exec /usr/bin/caddy.default "$@"
`
		if err := os.WriteFile(brokenCandidate, []byte(brokenScript), 0o755); err != nil {
			t.Fatalf("writing broken custom candidate: %v", err)
		}
		_, stderr := runVernaFail(t, "server", "caddy", "upgrade", "--binary", brokenCandidate)
		if !strings.Contains(stderr, "live configuration differs") ||
			!strings.Contains(stderr, "previous Caddy binary and configuration restored") {
			t.Fatalf("custom config-loss upgrade did not recover transactionally:\n%s", stderr)
		}
		runOnServer(t, fmt.Sprintf(
			`test "$(curl -s -o /dev/null -w '%%{http_code}' http://localhost:2019/id/verna_%s)" = 200`,
			testAppName,
		))
		status := runVernaOK(t, "server", "caddy", "status")
		if !strings.Contains(status, "desired binary digest differs from installed receipt") {
			t.Fatalf("failed custom upgrade did not retain desired/installed drift:\n%s", status)
		}

		out = runVernaOK(t, "server", "caddy", "upgrade", "--binary", candidateTwo)
		if !strings.Contains(out, "upgraded") {
			t.Fatalf("unexpected custom upgrade output: %s", out)
		}
		out = runVernaOK(t, "server", "caddy", "rollback")
		if !strings.Contains(out, "rolled back") {
			t.Fatalf("unexpected custom rollback output: %s", out)
		}

		for _, routeID := range []string{"verna_" + testAppName, "administrator_custom_itest"} {
			runOnServer(t, fmt.Sprintf(
				`test "$(curl -s -o /dev/null -w '%%{http_code}' http://localhost:2019/id/%s)" = 200`,
				routeID,
			))
		}
		status = runVernaOK(t, "server", "caddy", "status")
		if !strings.Contains(status, "Management:    custom") ||
			!strings.Contains(status, "Drift:         none detected") {
			t.Fatalf("unexpected custom lifecycle status:\n%s", status)
		}

		out = runVernaOK(t, "server", "caddy", "install", "--source", "package")
		if !strings.Contains(out, "selected and running through caddy-api.service") {
			t.Fatalf("unexpected package transition output: %s", out)
		}
		runOnServer(t, `test "$(readlink -e /usr/bin/caddy)" = /usr/bin/caddy.default`)
		runOnServer(t, `test "$(curl -s -o /dev/null -w '%{http_code}' http://localhost:2019/id/administrator_custom_itest)" = 200`)
		runOnServer(t, `curl -sf -X DELETE http://localhost:2019/id/administrator_custom_itest`)
	})
	if t.Failed() {
		return
	}

	// UnitReconciliation — the unit file is derived state, reconciled on
	// deploy. Simulate an app installed by an older verna: no stored unit hash
	// in verna.json and an outdated unit file on disk. Status must flag it,
	// and the next deploy must rewrite the unit and stamp the hash.
	t.Run("UnitReconciliation", func(t *testing.T) {
		// Drop the stored hash (the pre-upgrade case) and replace the unit
		// with an old-style one. The unit_content_hash line precedes
		// active_slot in the JSON, so deleting it leaves valid JSON.
		runOnServer(t, fmt.Sprintf(`sed -i '/unit_content_hash/d' %s/verna.json`, vernaRootDir))
		runOnServer(t, fmt.Sprintf(
			`printf '[Unit]\nDescription=old-template (%%%%i)\n\n[Service]\nExecStart=/bin/true\n' > /etc/systemd/system/%s@.service`,
			testAppName,
		))

		out := runVernaOK(t, "app", "--app", testAppName, "status")
		if !strings.Contains(out, "out of date") {
			t.Fatalf("status did not flag out-of-date unit: %s", out)
		}

		out = runVernaOK(t, "app", "--app", testAppName, "deploy",
			"--caddy-handle-template-path", caddyTemplatePath,
			testAppTarball,
		)
		if !strings.Contains(out, "Updating systemd unit") {
			t.Fatalf("deploy did not reconcile the unit: %s", out)
		}
		if !strings.Contains(out, "Deploy complete") {
			t.Fatalf("deploy did not complete: %s", out)
		}

		unit := runOnServer(t, fmt.Sprintf("cat /etc/systemd/system/%s@.service", testAppName))
		if strings.Contains(unit, "old-template") {
			t.Fatalf("old unit still on disk:\n%s", unit)
		}
		if !strings.Contains(unit, "CapabilityBoundingSet=") {
			t.Fatalf("reconciled unit missing hardened template directives:\n%s", unit)
		}

		stateJSON := runOnServer(t, fmt.Sprintf("cat %s/verna.json", vernaRootDir))
		if !strings.Contains(stateJSON, "unit_content_hash") {
			t.Fatalf("unit_content_hash not stamped in verna.json:\n%s", stateJSON)
		}

		out = runVernaOK(t, "app", "--app", testAppName, "status")
		if strings.Contains(out, "out of date") {
			t.Fatalf("status still flags unit after reconciliation: %s", out)
		}
	})
	if t.Failed() {
		return
	}

	// ConfigSetBadExecPath — `config set --exec-path` restarts the active slot
	// with no blue/green protection; a bad value must be reported loudly as a
	// failed health check, and a corrected value must bring the app back.
	t.Run("ConfigSetBadExecPath", func(t *testing.T) {
		_, stderr := runVernaFail(t, "app", "--app", testAppName, "config", "set",
			"--exec-path", "does-not-exist",
		)
		if !strings.Contains(stderr, "not healthy after the restart") {
			t.Fatalf("expected loud health-check failure, got: %s", stderr)
		}

		// The setting was still saved — check-and-report, not rollback.
		out := runVernaOK(t, "app", "--app", testAppName, "config", "get", "exec-path")
		if strings.TrimSpace(out) != "does-not-exist" {
			t.Fatalf("exec-path not saved after failed health check: %q", out)
		}

		// A startup error during env set must report the saved change even
		// when there was no opportunity to run the HTTP health check.
		_, stderr = runVernaFail(t, "app", "--app", testAppName, "env", "set", "ENV_RESTART=saved")
		if !strings.Contains(stderr, "environment changes were saved") || !strings.Contains(stderr, "verna app logs") {
			t.Fatal(stderr)
		}
		if value := runVernaOK(t, "app", "--app", testAppName, "env", "get", "ENV_RESTART"); strings.TrimSpace(value) != "saved" {
			t.Fatal("environment change lost after failed restart")
		}

		// Restoring a good exec path restarts the slot and passes the health check.
		runVernaOK(t, "app", "--app", testAppName, "config", "set", "--exec-path", "testapp")
		runVernaOK(t, "app", "--app", testAppName, "env", "unset", "ENV_RESTART")
		healthOut := runOnServer(t, fmt.Sprintf(`curl -sf -H "Host: %s" http://127.0.0.1:80/health`, testDomain))
		if !strings.Contains(healthOut, "ok") {
			t.Fatalf("app not reachable through Caddy after exec-path restore: %s", healthOut)
		}
	})
	if t.Failed() {
		return
	}

	// ResourceLimits — `config set --memory-max/--cpu-quota` regenerates the
	// unit and restarts the active slot; the limits must be in effect on the
	// running service, survive in config list/get, and clear when set to "".
	t.Run("ResourceLimits", func(t *testing.T) {
		statusOut := runVernaOK(t, "app", "--app", testAppName, "status")
		m := regexp.MustCompile(`Active:\s+(\w+)`).FindStringSubmatch(statusOut)
		if m == nil {
			t.Fatalf("could not determine active slot from status:\n%s", statusOut)
		}
		activeUnit := fmt.Sprintf("%s@%s.service", testAppName, m[1])

		runVernaOK(t, "app", "--app", testAppName, "config", "set",
			"--memory-max", "512M", "--cpu-quota", "150%",
		)

		out := runOnServer(t, fmt.Sprintf("systemctl show -p MemoryMax -p CPUQuotaPerSecUSec %s", activeUnit))
		if !strings.Contains(out, "MemoryMax=536870912") {
			t.Fatalf("MemoryMax not in effect: %s", out)
		}
		runOnServer(t, "systemctl show -p MemoryMax --value "+jobBase+".service | grep -x 536870912")
		// 150% of one CPU = 1.5s/s; formatting varies by systemd version
		// ("1.5s" vs "1.500000s").
		if !regexp.MustCompile(`CPUQuotaPerSecUSec=1\.5(00000)?s`).MatchString(out) {
			t.Fatalf("CPUQuota not in effect: %s", out)
		}

		out = runVernaOK(t, "app", "--app", testAppName, "config", "get", "memory-max")
		if strings.TrimSpace(out) != "512M" {
			t.Fatalf("memory-max not saved: %q", out)
		}
		out = runVernaOK(t, "app", "--app", testAppName, "config", "get", "cpu-quota")
		if strings.TrimSpace(out) != "150%" {
			t.Fatalf("cpu-quota not saved: %q", out)
		}

		// Clearing the settings removes the directives and lifts the limits.
		runVernaOK(t, "app", "--app", testAppName, "config", "set",
			"--memory-max", "", "--cpu-quota", "",
		)
		unit := runOnServer(t, fmt.Sprintf("cat /etc/systemd/system/%s@.service", testAppName))
		if strings.Contains(unit, "MemoryMax=") || strings.Contains(unit, "CPUQuota=") {
			t.Fatalf("resource directives still in unit after clearing:\n%s", unit)
		}
		out = runOnServer(t, fmt.Sprintf("systemctl show -p MemoryMax -p CPUQuotaPerSecUSec %s", activeUnit))
		if !strings.Contains(out, "MemoryMax=infinity") {
			t.Fatalf("MemoryMax not lifted after clearing: %s", out)
		}
		if !strings.Contains(out, "CPUQuotaPerSecUSec=infinity") {
			t.Fatalf("CPUQuota not lifted after clearing: %s", out)
		}

		// The app is still healthy after the restarts.
		healthOut := runOnServer(t, fmt.Sprintf(`curl -sf -H "Host: %s" http://127.0.0.1:80/health`, testDomain))
		if !strings.Contains(healthOut, "ok") {
			t.Fatalf("app not reachable through Caddy after resource limit changes: %s", healthOut)
		}
	})
	if t.Failed() {
		return
	}

	// SystemdDropIn — `config set --systemd-dropin-path` installs a user
	// drop-in extending the app's unit. An invalid drop-in must be rejected by
	// the systemd-analyze verify gate before it reaches disk; a valid one must
	// take effect on the running service, round-trip through config get,
	// survive drift detection in status, and clear when set to "".
	t.Run("SystemdDropIn", func(t *testing.T) {
		statusOut := runVernaOK(t, "app", "--app", testAppName, "status")
		m := regexp.MustCompile(`Active:\s+(\w+)`).FindStringSubmatch(statusOut)
		if m == nil {
			t.Fatalf("could not determine active slot from status:\n%s", statusOut)
		}
		activeUnit := fmt.Sprintf("%s@%s.service", testAppName, m[1])
		dropInDir := fmt.Sprintf("/etc/systemd/system/%s@.service.d", testAppName)

		// An invalid drop-in (unterminated section header is a hard parse
		// error) is rejected by the verify gate and never lands on disk.
		badPath := filepath.Join(tmpDir, "dropin-bad.conf")
		if err := os.WriteFile(badPath, []byte("[Service\nTasksMax=1024\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, stderr := runVernaFail(t, "app", "--app", testAppName, "config", "set",
			"--systemd-dropin-path", badPath,
		)
		if !strings.Contains(stderr, "systemd-analyze verify") {
			t.Fatalf("expected verify gate rejection, got: %s", stderr)
		}
		runOnServer(t, fmt.Sprintf("test ! -e %s", dropInDir))

		// A valid drop-in overrides the base unit's TasksMax=4096.
		goodPath := filepath.Join(tmpDir, "dropin.conf")
		if err := os.WriteFile(goodPath, []byte("[Service]\nTasksMax=2048\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runVernaOK(t, "app", "--app", testAppName, "config", "set",
			"--systemd-dropin-path", goodPath,
		)
		out := runOnServer(t, fmt.Sprintf("systemctl show -p TasksMax %s", activeUnit))
		if !strings.Contains(out, "TasksMax=2048") {
			t.Fatalf("drop-in not in effect: %s", out)
		}

		// The content is stored in verna.json and readable via config get.
		out = runVernaOK(t, "app", "--app", testAppName, "config", "get", "systemd-dropin")
		if !strings.Contains(out, "TasksMax=2048") {
			t.Fatalf("systemd-dropin not saved: %q", out)
		}

		// Status detects drift between verna.json and the file on disk.
		out = runVernaOK(t, "app", "--app", testAppName, "status")
		if strings.Contains(out, "out of sync") {
			t.Fatalf("status flags drift on a freshly-set drop-in: %s", out)
		}
		runOnServer(t, fmt.Sprintf("echo '# manual edit' >> %s/50-verna-user.conf", dropInDir))
		out = runVernaOK(t, "app", "--app", testAppName, "status")
		if !strings.Contains(out, "out of sync") {
			t.Fatalf("status did not flag drifted drop-in: %s", out)
		}
		runVernaOK(t, "app", "--app", testAppName, "config", "set",
			"--systemd-dropin-path", goodPath,
		)
		out = runVernaOK(t, "app", "--app", testAppName, "status")
		if strings.Contains(out, "out of sync") {
			t.Fatalf("status still flags drift after reapplying: %s", out)
		}

		// Clearing removes the directory and lifts the override.
		runVernaOK(t, "app", "--app", testAppName, "config", "set",
			"--systemd-dropin-path", "",
		)
		runOnServer(t, fmt.Sprintf("test ! -e %s", dropInDir))
		out = runOnServer(t, fmt.Sprintf("systemctl show -p TasksMax %s", activeUnit))
		if !strings.Contains(out, "TasksMax=4096") {
			t.Fatalf("base unit TasksMax not restored after drop-in removal: %s", out)
		}

		// The app is still healthy after the restarts.
		healthOut := runOnServer(t, fmt.Sprintf(`curl -sf -H "Host: %s" http://127.0.0.1:80/health`, testDomain))
		if !strings.Contains(healthOut, "ok") {
			t.Fatalf("app not reachable through Caddy after drop-in changes: %s", healthOut)
		}

		// Leave a drop-in installed so AppDelete can verify it cleans up the
		// directory.
		runVernaOK(t, "app", "--app", testAppName, "config", "set",
			"--systemd-dropin-path", goodPath,
		)
	})
	if t.Failed() {
		return
	}

	// SetupScript — `config set --setup-script-path` stores a host provisioning
	// script that runs as root immediately on set, re-runs on deploy whenever
	// its content differs from the last successfully-run hash, and never
	// re-runs while unchanged. A failing script aborts the deploy while the
	// old slot is still serving; `setup run` executes it manually.
	t.Run("SetupScript", func(t *testing.T) {
		countFile := "/tmp/verna-itest-setup-count"
		envFile := "/tmp/verna-itest-setup-env"
		runOnServer(t, fmt.Sprintf("rm -f %s %s", countFile, envFile))

		countRuns := func() int {
			t.Helper()
			out := runOnServer(t, fmt.Sprintf("cat %s 2>/dev/null | wc -l", countFile))
			n, err := strconv.Atoi(strings.TrimSpace(out))
			if err != nil {
				t.Fatalf("could not parse run count %q: %v", out, err)
			}
			return n
		}
		checkHealthy := func(context string) {
			t.Helper()
			out := runOnServer(t, fmt.Sprintf(`curl -sf -H "Host: %s" http://127.0.0.1:80/health`, testDomain))
			if !strings.Contains(out, "ok") {
				t.Fatalf("app not reachable through Caddy %s: %s", context, out)
			}
		}

		goodScript := fmt.Sprintf("#!/bin/sh\necho run >> %s\necho \"$VERNA_APP $VERNA_APP_DIR\" > %s\n", countFile, envFile)
		goodPath := filepath.Join(tmpDir, "setup.sh")
		if err := os.WriteFile(goodPath, []byte(goodScript), 0o644); err != nil {
			t.Fatal(err)
		}

		// Setting the script runs it immediately as root with VERNA_APP and
		// VERNA_APP_DIR set.
		runVernaOK(t, "app", "--app", testAppName, "config", "set",
			"--setup-script-path", goodPath,
		)
		if n := countRuns(); n != 1 {
			t.Fatalf("expected 1 run after config set, got %d", n)
		}
		envOut := strings.TrimSpace(runOnServer(t, "cat "+envFile))
		wantEnv := fmt.Sprintf("%s %s/apps/%s", testAppName, vernaRootDir, testAppName)
		if envOut != wantEnv {
			t.Fatalf("script environment: expected %q, got %q", wantEnv, envOut)
		}

		// The content round-trips through config get/list.
		out := runVernaOK(t, "app", "--app", testAppName, "config", "get", "setup-script")
		if out != goodScript {
			t.Fatalf("setup-script not saved: %q", out)
		}
		out = runVernaOK(t, "app", "--app", testAppName, "config", "list")
		if !strings.Contains(out, "setup-script") || !strings.Contains(out, "config get setup-script") {
			t.Fatalf("setup-script not flagged as set in config list: %s", out)
		}

		// Successfully run and unchanged: status is clean and a deploy does
		// not re-run the script.
		out = runVernaOK(t, "app", "--app", testAppName, "status")
		if strings.Contains(out, "setup script changed") {
			t.Fatalf("status flags a freshly-run script as pending: %s", out)
		}
		out = runVernaOK(t, "app", "--app", testAppName, "deploy",
			"--caddy-handle-template-path", caddyTemplatePath,
			testAppTarball,
		)
		if strings.Contains(out, "Running setup script") {
			t.Fatalf("deploy re-ran an unchanged script: %s", out)
		}
		if n := countRuns(); n != 1 {
			t.Fatalf("expected 1 run after no-op deploy, got %d", n)
		}

		// Simulate a pending script (stored hash ≠ run hash — the app was
		// stamped by an older run, or a prior run failed): drop the stamp from
		// verna.json. Status must flag it and the next deploy must run and
		// re-stamp it.
		runOnServer(t, fmt.Sprintf(`sed -i '/setup_script_run_hash/d' %s/verna.json`, vernaRootDir))
		out = runVernaOK(t, "app", "--app", testAppName, "status")
		if !strings.Contains(out, "will run on next deploy") {
			t.Fatalf("status did not flag pending setup script: %s", out)
		}
		out = runVernaOK(t, "app", "--app", testAppName, "deploy",
			"--caddy-handle-template-path", caddyTemplatePath,
			testAppTarball,
		)
		if !strings.Contains(out, "Running setup script") {
			t.Fatalf("deploy did not run the pending script: %s", out)
		}
		if !strings.Contains(out, "Deploy complete") {
			t.Fatalf("deploy did not complete: %s", out)
		}
		if n := countRuns(); n != 2 {
			t.Fatalf("expected 2 runs after pending deploy, got %d", n)
		}
		out = runVernaOK(t, "app", "--app", testAppName, "status")
		if strings.Contains(out, "will run on next deploy") {
			t.Fatalf("status still flags pending script after deploy re-stamped it: %s", out)
		}

		// A failing script: config set reports it loudly but still saves the
		// setting, status shows it pending, and a deploy aborts while the old
		// slot keeps serving.
		badPath := filepath.Join(tmpDir, "setup-bad.sh")
		if err := os.WriteFile(badPath, []byte("#!/bin/sh\necho provisioning broke >&2\nexit 1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, stderr := runVernaFail(t, "app", "--app", testAppName, "config", "set",
			"--setup-script-path", badPath,
		)
		if !strings.Contains(stderr, "setup script failed") {
			t.Fatalf("expected loud setup script failure, got: %s", stderr)
		}
		out = runVernaOK(t, "app", "--app", testAppName, "config", "get", "setup-script")
		if !strings.Contains(out, "exit 1") {
			t.Fatalf("failing script not saved: %q", out)
		}
		out = runVernaOK(t, "app", "--app", testAppName, "status")
		if !strings.Contains(out, "will run on next deploy") {
			t.Fatalf("status did not flag failed (unstamped) script as pending: %s", out)
		}
		beforeLink := runOnServer(t, "stat -c '%i %N' "+activeLink)
		_, stderr = runVernaFail(t, "app", "--app", testAppName, "deploy",
			"--caddy-handle-template-path", caddyTemplatePath,
			testAppTarball,
		)
		if !strings.Contains(stderr, "setup script failed, deploy aborted") {
			t.Fatalf("expected deploy abort on failing script, got: %s", stderr)
		}
		if after := runOnServer(t, "stat -c '%i %N' "+activeLink); after != beforeLink {
			t.Fatalf("aborted deploy changed slots/active from %q to %q", beforeLink, after)
		}
		checkHealthy("after aborted deploy")

		// `setup run` propagates the failure too.
		runVernaFail(t, "app", "--app", testAppName, "setup", "run")

		// Restoring a good (changed) script runs it immediately again, and
		// `setup run` executes it manually regardless of the hash state.
		if err := os.WriteFile(goodPath, []byte(goodScript+"# v2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runVernaOK(t, "app", "--app", testAppName, "config", "set",
			"--setup-script-path", goodPath,
		)
		if n := countRuns(); n != 3 {
			t.Fatalf("expected 3 runs after restoring script, got %d", n)
		}
		out = runVernaOK(t, "app", "--app", testAppName, "setup", "run")
		if !strings.Contains(out, "Setup script succeeded") {
			t.Fatalf("setup run did not succeed: %s", out)
		}
		if n := countRuns(); n != 4 {
			t.Fatalf("expected 4 runs after manual setup run, got %d", n)
		}

		// Clearing removes the script and the pending flag.
		runVernaOK(t, "app", "--app", testAppName, "config", "set",
			"--setup-script-path", "",
		)
		out = runVernaOK(t, "app", "--app", testAppName, "config", "get", "setup-script")
		if strings.TrimSpace(out) != "" {
			t.Fatalf("setup-script not cleared: %q", out)
		}
		out = runVernaOK(t, "app", "--app", testAppName, "status")
		if strings.Contains(out, "setup script") {
			t.Fatalf("status mentions setup script after clearing: %s", out)
		}
		checkHealthy("after setup script changes")
	})
	if t.Failed() {
		return
	}

	// StructuredAudit — exercise successful state/configuration operations, a
	// failed mutation, and a declined confirmation under a unique logical
	// actor. Verify pairing and that a supplied env secret never reaches the
	// journal.
	t.Run("StructuredAudit", func(t *testing.T) {
		actor := fmt.Sprintf("verna-integration-audit-%d", time.Now().UnixNano())
		secret := "VERNA_AUDIT_SECRET_MUST_NOT_APPEAR"
		actorArgs := []string{"--actor", actor}

		runVernaOK(t, append(actorArgs,
			"app", "--app", testAppName, "env", "set", "AUDIT_SECRET="+secret,
		)...)
		runVernaOK(t, append(actorArgs,
			"app", "--app", testAppName, "config", "set", "--health-check-timeout", "21",
		)...)
		runVernaOK(t, append(actorArgs,
			"app", "--app", testAppName, "deploy",
			"--caddy-handle-template-path", caddyTemplatePath,
			testAppTarball,
		)...)

		runVernaFail(t, append(actorArgs,
			"app", "--app", testAppName, "deploy", filepath.Join(tmpDir, "missing-secret-artifact.tar.gz"),
		)...)
		out := runVernaOK(t, append(actorArgs,
			"app", "--app", testAppName, "delete",
		)...)
		if !strings.Contains(out, "Aborted.") {
			t.Fatalf("delete confirmation was not canceled: %s", out)
		}

		const expectedRecordCount = 10
		var raw string
		deadline := time.Now().Add(5 * time.Second)
		for {
			raw = runVernaOK(
				t,
				"server", "audit",
				"--app", testAppName,
				"--actor", actor,
				"--json",
				"-n", "20",
			)
			trimmed := strings.TrimSpace(raw)
			recordCount := 0
			if trimmed != "" {
				recordCount = strings.Count(trimmed, "\n") + 1
			}
			if recordCount >= expectedRecordCount {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf(
					"audit journal exposed %d/%d expected records before timeout:\n%s",
					recordCount,
					expectedRecordCount,
					raw,
				)
			}
			time.Sleep(100 * time.Millisecond)
		}
		if strings.Contains(raw, secret) {
			t.Fatalf("environment secret leaked into audit output:\n%s", raw)
		}

		type auditRecord struct {
			Actor          string `json:"VERNA_ACTOR"`
			OperationID    string `json:"VERNA_OPERATION_ID"`
			Action         string `json:"VERNA_ACTION"`
			Phase          string `json:"VERNA_PHASE"`
			Outcome        string `json:"VERNA_OUTCOME"`
			Details        string `json:"VERNA_DETAILS"`
			RevisionBefore string `json:"VERNA_STATE_REVISION_BEFORE"`
			RevisionAfter  string `json:"VERNA_STATE_REVISION_AFTER"`
		}
		var records []auditRecord
		for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
			var record auditRecord
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatalf("parsing audit JSON line: %v\n%s", err, line)
			}
			if record.Actor != actor {
				t.Fatalf("actor-filtered query returned actor %q, want %q", record.Actor, actor)
			}
			records = append(records, record)
		}

		byOperation := make(map[string][]auditRecord)
		for _, record := range records {
			byOperation[record.OperationID] = append(byOperation[record.OperationID], record)
		}
		expected := map[string]string{
			"app.env.set":    "success",
			"app.config.set": "success",
			"app.deploy":     "failure", // one deploy succeeds and one fails
			"app.delete":     "canceled",
		}
		seenActions := make(map[string]map[string]bool)
		var queryOperationID string
		for operationID, pair := range byOperation {
			if len(pair) != 2 {
				t.Fatalf("operation %s has %d records, want 2: %#v", operationID, len(pair), pair)
			}
			phases := map[string]bool{pair[0].Phase: true, pair[1].Phase: true}
			if !phases["started"] || !phases["finished"] {
				t.Fatalf("operation %s is not a start/finish pair: %#v", operationID, pair)
			}
			var finished auditRecord
			if pair[0].Phase == "finished" {
				finished = pair[0]
			} else {
				finished = pair[1]
			}
			if finished.Details == "" {
				t.Errorf("operation %s has no safe structured details", operationID)
			}
			if finished.RevisionBefore == "" || finished.RevisionAfter == "" {
				t.Errorf("operation %s is missing state revisions: %#v", operationID, finished)
			}
			if seenActions[finished.Action] == nil {
				seenActions[finished.Action] = make(map[string]bool)
			}
			seenActions[finished.Action][finished.Outcome] = true
			if queryOperationID == "" {
				queryOperationID = operationID
			}
		}
		for action, outcome := range expected {
			if !seenActions[action][outcome] {
				t.Errorf("missing %s audit outcome %s in %#v", action, outcome, records)
			}
		}
		if !seenActions["app.deploy"]["success"] {
			t.Errorf("missing successful deploy audit in %#v", records)
		}

		operationRaw := runVernaOK(t,
			"server", "audit", "--operation-id", queryOperationID, "--json", "-n", "10")
		if strings.Count(strings.TrimSpace(operationRaw), "\n")+1 != 2 {
			t.Fatalf("operation ID query did not return one pair:\n%s", operationRaw)
		}
	})
	if t.Failed() {
		return
	}

	// Logs
	t.Run("Logs", func(t *testing.T) {
		runVernaOK(t, "app", "--app", testAppName, "logs", "--lines", "5")
	})
	if t.Failed() {
		return
	}

	// AppDelete
	checkJobRemoved := func(t *testing.T) {
		t.Helper()
		if failed := runOnServer(t, "systemctl list-units --failed --no-legend "+jobBase+".service "+jobBase+".timer"); strings.TrimSpace(failed) != "" {
			t.Fatalf("left failed job units: %s", failed)
		}
		runOnServer(t, "test ! -e /etc/systemd/system/"+jobBase+".service && test ! -e /etc/systemd/system/"+jobBase+".timer && test ! -L /etc/systemd/system/timers.target.wants/"+jobBase+".timer")
	}
	t.Run("TimerUnset", func(t *testing.T) {
		// Replace the command with one that exits nonzero. A manual run
		// must wait for the oneshot and report its failure.
		runVernaOK(t, setTimer[:len(setTimer)-1]...)
		_, stderr := runVernaFail(t, "app", "--app", testAppName, "timer", "run", "record")
		if !strings.Contains(stderr, "journalctl -u "+jobBase+".service") {
			t.Fatalf("unexpected failed job error: %s", stderr)
		}
		runOnServer(t, "systemctl is-failed --quiet "+jobBase+".service")
		runVernaOK(t, "app", "--app", testAppName, "timer", "unset", "record")
		checkJobRemoved(t)
		runVernaFail(t, "app", "--app", testAppName, "timer", "run", "record")
		runVernaOK(t, setTimer...)
	})
	t.Run("AppDelete", func(t *testing.T) {
		out := runVernaOK(t, "app", "--app", testAppName, "delete", "--yes")
		if !strings.Contains(out, "deleted") {
			t.Fatalf("app not deleted: %s", out)
		}

		checkJobRemoved(t)
		// The drop-in directory left in place by SystemdDropIn is removed too.
		runOnServer(t, fmt.Sprintf("test ! -e /etc/systemd/system/%s@.service.d", testAppName))
	})
	if t.Failed() {
		return
	}

	t.Run("OnDemandTLS", testOnDemandTLS)
}

func testOnDemandTLS(t *testing.T) {
	const ask = "/internal/tls-ask"
	const endpoint = "http://localhost:2019/id/verna_on_demand_tls_ask"
	app := func(args ...string) string {
		t.Helper()
		return runVernaOK(t, append([]string{"app", "--app", testAppName}, args...)...)
	}
	noTLS := func() {
		t.Helper()
		for _, id := range []string{"ask", "policy", "connection"} {
			runOnServer(t, `test "$(curl -s -o /dev/null -w '%{http_code}' http://localhost:2019/id/verna_on_demand_tls_`+id+`)" = 404`)
		}
	}
	out := app("init", "--domain", "denied.example.com", "--exec-path", "testapp", "--on-demand-tls-ask", ask)
	ports := regexp.MustCompile(`(?m)(?:Blue|Green) port:\s+(\d+)`).FindAllStringSubmatch(out, -1)
	if len(ports) != 2 {
		t.Fatal(out)
	}
	noTLS()
	if got := app("status"); !strings.Contains(got, "pending first deployment") || strings.Contains(got, "Active link:") {
		t.Fatal(got)
	}
	const dir = vernaRootDir + "/apps/" + testAppName
	const unit = "/etc/systemd/system/" + hookBase + "@.service"
	runVernaFail(t, "app", "--app", testAppName, "config", "set", "--deploy-hook-user", "daemon")
	runVernaFail(t, "app", "--app", testAppName, "config", "set", "--deploy-hook", "migrate", "--deploy-hook-user", "verna-itest-no-such-user")
	app("config", "set", "--deploy-hook", "missing hook", "--deploy-hook-user", "root")
	_, missing := runVernaFail(t, "app", "--app", testAppName, "deploy",
		"--caddy-handle-template-path", caddyTemplatePath, testAppTarball)
	if !strings.Contains(missing, "deploy hook executable missing hook") {
		t.Fatal(missing)
	}
	runOnServer(t, "test ! -L "+dir+"/slots/blue")
	app("config", "set", "--deploy-hook", "")
	if got := app("config", "get", "deploy-hook-user"); strings.TrimSpace(got) != "" {
		t.Fatal("removing hook left user configured", got)
	}
	// A healthy process alone must not publish the first release.
	_, probeErr := runVernaFail(t, "app", "--app", testAppName, "deploy",
		"--caddy-handle-template-path", caddyTemplatePath, testAppTarball)
	if !strings.Contains(probeErr, "TLS ask must approve") {
		t.Fatal(probeErr)
	}
	assertActiveRelease(t, "")
	noTLS()
	app("config", "set", "--domain", testDomain)
	verify := func(slot int) {
		t.Helper()
		assertActiveRelease(t, []string{"blue", "green"}[slot])
		port := ports[slot][1]
		if got := runOnServer(t, "curl -sf "+endpoint); !strings.Contains(got, "127.0.0.1:"+port+ask) {
			t.Fatal(got)
		}
		if got := runOnServer(t, "curl -sf http://localhost:2019/id/verna_"+testAppName); !strings.Contains(got, "127.0.0.1:"+port) {
			t.Fatal(got)
		}
	}
	// Fail setup once so the first hook must wait for deploy to retry it.
	setup := filepath.Join(tmpDir, "prepare-hook.sh")
	const scriptBody = `#!/bin/sh
set -eu
cd "$VERNA_APP_DIR/shared"
if [ ! -f first-attempt ]; then touch first-attempt; exit 1; fi
touch setup-ready
`
	if err := os.WriteFile(setup, []byte(scriptBody), 0600); err != nil {
		t.Fatal(err)
	}
	app("env", "set", "FOO=hook-env")
	const literal = `--arg=$PORT %i "a,b"; $(false)`
	_, setupErr := runVernaFail(t, "app", "--app", testAppName, "config", "set",
		"--setup-script-path", setup, "--deploy-hook", "migrate", "--deploy-hook-arg", literal, "--deploy-hook-arg=")
	if !strings.Contains(setupErr, "setup script failed") {
		t.Fatal(setupErr)
	}
	encoded, _ := json.Marshal([]string{literal, ""})
	if got := app("config", "get", "deploy-hook-args"); strings.TrimSpace(got) != string(encoded) {
		t.Fatal(got)
	}
	if got := app("config", "list"); !strings.Contains(got, "migrate") || !strings.Contains(got, string(encoded)) {
		t.Fatal(got)
	}
	runOnServer(t, "test ! -e "+dir+"/shared/hooks")
	// Only the record file is writable by the separate hook account.
	runOnServer(t, "install -m 0600 -o daemon /dev/null "+dir+"/shared/hooks")
	app("config", "set", "--deploy-hook-user", "daemon")
	if got := app("config", "get", "deploy-hook-args"); strings.TrimSpace(got) != string(encoded) {
		t.Fatal("setting user changed arguments", got)
	}
	app("config", "set", "--deploy-hook", "migrate", "--deploy-hook-arg", literal, "--deploy-hook-arg=")
	if got := app("config", "get", "deploy-hook-user"); strings.TrimSpace(got) != "daemon" {
		t.Fatal(got)
	}
	if got := app("status"); !strings.Contains(got, "Deploy hook user: daemon") {
		t.Fatal(got)
	}
	var records string
	checkHook := func(user, slot, port string) {
		t.Helper()
		release := strings.TrimSpace(runOnServer(t, "readlink -f "+dir+"/slots/"+slot))
		records += strings.Join([]string{user, testAppName, slot, port, "hook-env", release, literal}, "|") + "\n"
		if got := runOnServer(t, "cat "+dir+"/shared/hooks"); got != records {
			t.Fatalf("hook wrote %q, want %q", got, records)
		}
	}
	app("deploy", "--caddy-handle-template-path", caddyTemplatePath, testAppTarball)
	verify(0)
	checkHook("daemon", "blue", ports[0][1])
	const webPID = "systemctl show -p MainPID --value " + testAppName + "@blue.service"
	pid := strings.TrimSpace(runOnServer(t, webPID))
	runOnServer(t, `test "$(stat -c %U /proc/`+pid+`)" = `+testAppName+` && grep -qx User=daemon `+unit)
	app("config", "set", "--deploy-hook-user", "")
	runOnServer(t, "test ! -e "+unit+" && chown "+testAppName+" "+dir+"/shared/hooks")
	if got := strings.TrimSpace(runOnServer(t, webPID)); got != pid {
		t.Fatal("changing the hook user restarted the web process")
	}
	if got := app("config", "get", "deploy-hook-user"); strings.TrimSpace(got) != testAppName {
		t.Fatal(got)
	}
	app("deploy", "--caddy-handle-template-path", caddyTemplatePath, testAppTarball)
	verify(1)
	checkHook(testAppName, "green", ports[1][1])
	runOnServer(t, "grep -qx User="+testAppName+" "+unit)

	// A failed hook must leave the previous service, route, TLS permission
	// endpoint, committed state and published link untouched.
	const snapshot = "sha256sum " + vernaRootDir + "/verna.json && stat -c %i " + activeLink +
		" && systemctl show -p InvocationID " + testAppName + "@green.service && curl -sf " + endpoint +
		" && curl -sf http://localhost:2019/id/verna_" + testAppName
	// Simulate an interrupted earlier deployment leaving the target enabled.
	runOnServer(t, "systemctl enable "+testAppName+"@blue.service && touch "+dir+"/shared/fail-hook")
	live := runOnServer(t, snapshot)
	out, failure := runVernaFail(t, "app", "--app", testAppName, "deploy",
		"--caddy-handle-template-path", caddyTemplatePath, testAppTarball)
	if !strings.Contains(failure, "journalctl -u "+hookBase+"@blue.service") || strings.Contains(out, "Starting "+testAppName+"@blue") {
		t.Fatalf("unexpected failed deploy: %s %s", out, failure)
	}
	checkHook(testAppName, "blue", ports[0][1])
	verify(1)
	if got := runOnServer(t, snapshot); got != live {
		t.Fatalf("hook failure changed live deployment: %q => %q", live, got)
	}
	runOnServer(t, "systemctl is-active --quiet "+testAppName+"@green.service && systemctl is-enabled --quiet "+testAppName+"@green.service && curl -sf http://127.0.0.1:"+ports[1][1]+"/health")
	runOnServer(t, "! systemctl is-active --quiet "+testAppName+"@blue.service && ! systemctl is-enabled --quiet "+testAppName+"@blue.service")

	// A rejected mixed change must preserve the installed hook and failure
	// details, even after checking that the hook is idle.
	badDropIn := filepath.Join(tmpDir, "hook-invalid.conf")
	if err := os.WriteFile(badDropIn, []byte("[Service]\nInvalidDirective=yes\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, rejected := runVernaFail(t, "app", "--app", testAppName, "config", "set",
		"--deploy-hook", "", "--systemd-dropin-path", badDropIn)
	if !strings.Contains(rejected, "systemd-analyze verify") {
		t.Fatal(rejected)
	}
	runOnServer(t, "test -f "+unit+" && systemctl is-failed --quiet "+hookBase+"@blue.service")

	// Simulate losing the deploying SSH session during a long migration.
	// Rollback must not repoint the slot until the hook exits.
	const busy = hookBase + "@blue.service"
	const target = dir + "/slots/blue"
	beforeRollback := runOnServer(t, "readlink "+target+" && touch "+dir+"/shared/hold-hook && systemctl start --no-block "+busy)
	runOnServer(t, `test "$(systemctl show -p ActiveState --value `+busy+`)" = activating`)
	if got := app("status"); !strings.Contains(got, busy+" is activating") {
		t.Fatal(got)
	}
	for _, args := range [][]string{{"rollback"}, {"config", "set", "--deploy-hook", ""}, {"config", "set", "--deploy-hook-user", "root"}, {"delete", "--yes"}} {
		_, blocked := runVernaFail(t, append([]string{"app", "--app", testAppName}, args...)...)
		if !strings.Contains(blocked, "deploy hook still running") {
			t.Fatalf("%v: %s", args, blocked)
		}
	}
	if runOnServer(t, "readlink "+target) != beforeRollback || runOnServer(t, snapshot) != live {
		t.Fatal("slot or traffic changed during a running hook")
	}
	runOnServer(t, "systemctl stop "+busy+" && rm "+dir+"/shared/hold-hook")
	app("rollback")
	verify(0)
	if got := runOnServer(t, "cat "+dir+"/shared/hooks"); got != records {
		t.Fatal("rollback ran the hook")
	}
	runOnServer(t, "cp "+unit+" "+unit+".saved")
	app("config", "set", "--deploy-hook", "")
	runOnServer(t, "test ! -e "+unit+" && ! systemctl is-failed --quiet "+hookBase+"@blue.service")
	// Repeating a clear retires a generated unit left behind by a disconnect
	// after saving the configuration.
	runOnServer(t, "mv "+unit+".saved "+unit)
	app("config", "set", "--deploy-hook", "")
	runOnServer(t, "test ! -e "+unit)
	if got := app("config", "get", "deploy-hook"); strings.TrimSpace(got) != "" {
		t.Fatal(got)
	}
	// The default handler returns 200 for every name. A missing endpoint
	// and a refused platform domain must both leave the original setup intact.
	runVernaFail(t, "app", "--app", testAppName, "config", "set", "--on-demand-tls-ask", "/missing")
	// A rejected Caddy change must precede all setup, installation, and
	// restart work, including when several settings change together.
	script := filepath.Join(tmpDir, "must-not-run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch \"$VERNA_APP_DIR/shared/unexpected-setup\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dropIn := filepath.Join(tmpDir, "must-not-install.conf")
	if err := os.WriteFile(dropIn, []byte("[Service]\nCPUWeight=200\n"), 0600); err != nil {
		t.Fatal(err)
	}
	hostState := func() string {
		t.Helper()
		return runOnServer(t, fmt.Sprintf(`set -e
test ! -e %[1]s/apps/%[2]s/shared/unexpected-setup
test ! -e /etc/systemd/system/%[2]s@.service.d/50-verna-user.conf
sha256sum %[1]s/verna.json /etc/systemd/system/%[2]s@.service
systemctl show -p InvocationID --value %[2]s@blue.service`, vernaRootDir, testAppName))
	}
	before := hostState()
	_, stderr := runVernaFail(t, "app", "--app", testAppName, "config", "set", "--domain", "denied.example.com",
		"--memory-max", "512M", "--systemd-dropin-path", dropIn, "--setup-script-path", script)
	if !strings.Contains(stderr, "TLS ask must approve") {
		t.Fatalf("unexpected failure: %s", stderr)
	}
	if after := hostState(); before != after {
		t.Fatalf("failed Caddy check changed host or state: before %q after %q", before, after)
	}
	verify(0)
	if got := app("config", "get", "on-demand-tls-ask"); strings.TrimSpace(got) != ask {
		t.Fatal(got)
	}
	runOnServer(t, `curl -sf -X PATCH -H 'Content-Type: application/json' -d '"http://127.0.0.1:1/old"' `+endpoint+"/endpoint")
	if out := runVernaOK(t, "server", "caddy", "sync", "--dry-run"); !strings.Contains(out, "verna_on_demand_tls_ask") {
		t.Fatal(out)
	}
	runVernaOK(t, "server", "caddy", "sync")
	verify(0)
	app("config", "set", "--on-demand-tls-ask", "")
	noTLS()
	app("config", "set", "--on-demand-tls-ask", ask)
	verify(0)
	// A timer cleanup failure must leave the live route and TLS in place.
	app("timer", "set", "--name", "record", "--on-calendar", "daily", "--", "testapp", "--record-job", "tls")
	const service = "/etc/systemd/system/" + jobBase + ".service"
	runOnServer(t, "mv "+service+" "+service+".bak && mkdir "+service)
	_, stderr = runVernaFail(t, "app", "--app", testAppName, "delete", "--yes")
	runOnServer(t, "rmdir "+service+" && mv "+service+".bak "+service+" && systemctl daemon-reload")
	if !strings.Contains(stderr, "removing timer") {
		t.Fatal(stderr)
	}
	verify(0)
	app("timer", "set", "--name", "record", "--on-calendar", "daily", "--", "testapp", "--record-job", "tls")
	// Force Caddy cleanup to refuse a conflicting administrator route.
	runOnServer(t, `curl -sf -X POST -H 'Content-Type: application/json' -d '{"@id":"admin_test_route","handle":[{"handler":"static_response","body":"test"}]}' http://localhost:2019/config/apps/http/servers/verna/routes`)
	_, stderr = runVernaFail(t, "app", "--app", testAppName, "delete", "--yes")
	if !strings.Contains(stderr, "exclusive HTTP server") {
		t.Fatal(stderr)
	}
	runOnServer(t, "systemctl is-active --quiet "+jobBase+".timer && systemctl is-enabled --quiet "+jobBase+".timer")
	runOnServer(t, "curl -sf -X DELETE http://localhost:2019/id/admin_test_route")
	verify(0)
	// Leave a failed instance for deletion to clean up alongside the timer.
	app("config", "set", "--deploy-hook", "migrate", "--deploy-hook-arg", literal, "--deploy-hook-arg=")
	_, failure = runVernaFail(t, "app", "--app", testAppName, "deploy",
		"--caddy-handle-template-path", caddyTemplatePath, testAppTarball)
	if !strings.Contains(failure, "deploy hook failed") {
		t.Fatal(failure)
	}
	runOnServer(t, "test -f "+unit+" && systemctl is-failed --quiet "+hookBase+"@green.service")
	app("delete", "--yes")
	runOnServer(t, "test ! -e "+unit+" && ! systemctl is-failed --quiet "+hookBase+"@green.service")
	noTLS()
}
