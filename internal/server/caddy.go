package server

import (
	"fmt"
	"regexp"
)

var caddyServiceNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:@-]*\.service$`)

// ValidateCaddyServiceName accepts a deliberately conservative subset of
// systemd service unit names. In particular, it excludes shell metacharacters
// and path separators because the value is later used by remote commands.
func ValidateCaddyServiceName(name string) error {
	if len(name) > 255 {
		return fmt.Errorf("service unit name is longer than 255 bytes")
	}
	if !caddyServiceNamePattern.MatchString(name) {
		return fmt.Errorf("%q is not a valid systemd service unit name", name)
	}
	return nil
}

func ValidateCaddyManagement(management string) error {
	switch management {
	case CaddyManagementExternal, CaddyManagementPackage, CaddyManagementCustom:
		return nil
	default:
		return fmt.Errorf("unknown Caddy management mode %q", management)
	}
}

func ValidateCaddySource(source string) error {
	switch source {
	case CaddySourcePackage, CaddySourceBinary, CaddySourceDownloadAPI:
		return nil
	default:
		return fmt.Errorf("unknown Caddy source %q", source)
	}
}
