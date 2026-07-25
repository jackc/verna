package server

import (
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/verna/internal/ssh"
)

// FormatRuntimeEnv produces the content of a runtime.env file in systemd EnvironmentFile format.
// PORT is always the first entry. User env vars follow in sorted order.
func FormatRuntimeEnv(port int, envVars map[string]string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "PORT=%d\n", port)

	keys := make([]string, 0, len(envVars))
	for k := range envVars {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		v := envVars[k]
		if needsQuoting(v) {
			fmt.Fprintf(&b, "%s=%s\n", k, quoteEnvValue(v))
		} else {
			fmt.Fprintf(&b, "%s=%s\n", k, v)
		}
	}
	return b.String()
}

// envValueSafe are the punctuation characters that carry no meaning to either
// systemd's env file parser or a shell, and so may be written unquoted
// alongside ASCII letters and digits. Anything else is quoted; an allowlist
// keeps a character that is inert to systemd but not to a shell sourcing the
// file (a backtick, say) from slipping through.
const envValueSafe = "_-.:/@+,=%"

// needsQuoting returns true if a value contains characters that need quoting in a systemd EnvironmentFile.
func needsQuoting(s string) bool {
	if s == "" {
		return true
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		safe := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			strings.IndexByte(envValueSafe, c) >= 0
		if !safe {
			return true
		}
	}
	return false
}

// envValueEscape are the characters systemd's env file parser treats specially
// inside double quotes (SHELL_NEED_ESCAPE in systemd's escape.h). Every other
// character stands for itself, and a backslash before one of them is retained
// literally — so Go's %q, which escapes tabs and control characters as \t and
// friends, would hand the app a literal backslash-t.
const envValueEscape = "\"\\`$"

// quoteEnvValue double-quotes a value the way systemd's EnvironmentFile parser
// reads it back. Newlines are rejected before a value ever reaches here (see
// validateEnvValue in the CLI), so no line continuation is possible.
func quoteEnvValue(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		if strings.IndexByte(envValueEscape, c) >= 0 {
			b.WriteByte('\\')
		}
		b.WriteByte(c)
	}
	b.WriteByte('"')
	return b.String()
}

// WriteRuntimeEnv writes the runtime.env file for a given app and slot.
// It creates the env/ directory inside the slot path if needed.
func WriteRuntimeEnv(client *ssh.Client, rootDir, appName, slot string, port int, envVars map[string]string) error {
	envDir := fmt.Sprintf("%s/apps/%s/slots/%s/.verna/env", rootDir, appName, slot)

	if _, err := client.Run(fmt.Sprintf("mkdir -p %s", envDir)); err != nil {
		return fmt.Errorf("creating env directory: %w", err)
	}

	content := FormatRuntimeEnv(port, envVars)

	envPath := envDir + "/runtime.env"
	tmpPath := envPath + ".tmp"
	if err := client.Upload(strings.NewReader(content), tmpPath); err != nil {
		return fmt.Errorf("writing runtime.env: %w", err)
	}
	if _, err := client.Run(fmt.Sprintf("mv %q %q", tmpPath, envPath)); err != nil {
		return fmt.Errorf("renaming runtime.env: %w", err)
	}

	return nil
}
