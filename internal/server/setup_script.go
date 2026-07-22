package server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"

	"github.com/jackc/verna/internal/ssh"
)

// SetupScriptHash returns the content hash of an app setup script as stamped
// into verna.json (AppState.SetupScriptRunHash) after a successful run.
func SetupScriptHash(content string) string {
	sum := sha256.Sum256([]byte(content))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// SetupScriptPending reports whether the app's setup script needs to run: a
// script is stored and its hash differs from the last successfully-run hash
// (the script changed, or an earlier run failed and was never stamped).
func (a *AppState) SetupScriptPending() bool {
	return a.SetupScript != "" && SetupScriptHash(a.SetupScript) != a.SetupScriptRunHash
}

// RunSetupScript uploads script to a temp file on the server and executes it
// as root, streaming its output to stdout/stderr. The interpreter comes from
// the script's shebang. The script runs with VERNA_APP and VERNA_APP_DIR set;
// a non-zero exit is returned as an error. Stamping SetupScriptRunHash after
// success is the caller's responsibility.
func RunSetupScript(client *ssh.Client, rootDir, appName, script string, stdout, stderr io.Writer) error {
	tmpPath, err := client.Run("mktemp /tmp/verna-setup-XXXXXX")
	if err != nil {
		return fmt.Errorf("creating temp file for setup script: %w", err)
	}
	tmpPath = strings.TrimSpace(tmpPath)
	defer client.Run(fmt.Sprintf("rm -f %q", tmpPath))

	if err := client.Upload(strings.NewReader(script), tmpPath); err != nil {
		return fmt.Errorf("uploading setup script: %w", err)
	}
	if _, err := client.Run(fmt.Sprintf("chmod +x %q", tmpPath)); err != nil {
		return fmt.Errorf("making setup script executable: %w", err)
	}

	appDir := fmt.Sprintf("%s/apps/%s", rootDir, appName)
	cmd := fmt.Sprintf("VERNA_APP=%q VERNA_APP_DIR=%q %q", appName, appDir, tmpPath)
	if err := client.RunStreaming(cmd, stdout, stderr); err != nil {
		return fmt.Errorf("setup script failed: %w", err)
	}
	return nil
}
