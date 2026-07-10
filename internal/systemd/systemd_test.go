package systemd

import (
	"strings"
	"testing"
)

func TestGenerateTemplateUnit(t *testing.T) {
	cfg := UnitConfig{
		AppName:  "myapp",
		User:     "myapp",
		Group:    "myapp",
		RootDir:  "/var/lib/verna",
		ExecPath: "bin/myapp",
	}

	unit, err := GenerateTemplateUnit(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	checks := []struct {
		name     string
		expected string
	}{
		{"description", "Description=myapp (%i)"},
		{"start limit", "StartLimitIntervalSec=0"},
		{"service type", "Type=exec"},
		{"user", "User=myapp"},
		{"group", "Group=myapp"},
		{"working dir", "WorkingDirectory=/var/lib/verna/apps/myapp/slots/%i"},
		{"env file", "EnvironmentFile=/var/lib/verna/apps/myapp/slots/%i/.verna/env/runtime.env"},
		{"exec start", "ExecStart=/var/lib/verna/apps/myapp/slots/%i/bin/myapp"},
		{"verna app env", "Environment=VERNA_APP=myapp"},
		{"verna slot env", "Environment=VERNA_SLOT=%i"},
		{"stop timeout", "TimeoutStopSec=30"},
		{"syslog identifier", "SyslogIdentifier=myapp-%i"},
		{"nofile limit", "LimitNOFILE=65536"},
		{"tasks max", "TasksMax=4096"},
		{"private devices", "PrivateDevices=yes"},
		{"protect proc", "ProtectProc=invisible"},
		{"address families", "RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX"},
		{"capability bounding set", "CapabilityBoundingSet=\n"},
		{"syscall filter", "SystemCallFilter=@system-service"},
		{"syscall error number", "SystemCallErrorNumber=EPERM"},
		{"umask", "UMask=0077"},
		{"read write paths", "ReadWritePaths=/var/lib/verna/apps/myapp/shared"},
	}

	for _, c := range checks {
		if !strings.Contains(unit, c.expected) {
			t.Errorf("%s: expected unit to contain %q", c.name, c.expected)
		}
	}

	// The environment file is written before the unit starts; a missing file
	// must fail the start rather than run the app without PORT.
	if strings.Contains(unit, "EnvironmentFile=-") {
		t.Error("EnvironmentFile must not use the optional '-' prefix")
	}
}

func TestGenerateTemplateUnitWithExecArgs(t *testing.T) {
	cfg := UnitConfig{
		AppName:  "myapp",
		User:     "myapp",
		Group:    "myapp",
		RootDir:  "/var/lib/verna",
		ExecPath: "bin/myapp",
		ExecArgs: []string{"--config", "/etc/myapp.toml"},
	}

	unit, err := GenerateTemplateUnit(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expected := "ExecStart=/var/lib/verna/apps/myapp/slots/%i/bin/myapp --config /etc/myapp.toml"
	if !strings.Contains(unit, expected) {
		t.Errorf("expected unit to contain %q, got:\n%s", expected, unit)
	}
}

func TestGenerateTemplateUnitWithHyphenatedName(t *testing.T) {
	cfg := UnitConfig{
		AppName:  "my-app",
		User:     "my-app",
		Group:    "my-app",
		RootDir:  "/var/lib/verna",
		ExecPath: "bin/my-app",
	}

	unit, err := GenerateTemplateUnit(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(unit, "Description=my-app (%i)") {
		t.Error("expected description to contain hyphenated app name")
	}
	if !strings.Contains(unit, "ExecStart=/var/lib/verna/apps/my-app/slots/%i/bin/my-app") {
		t.Error("expected exec start to contain hyphenated app name")
	}
}

func TestGenerateTemplateUnitCustomExecPath(t *testing.T) {
	cfg := UnitConfig{
		AppName:  "myapp",
		User:     "myapp",
		Group:    "myapp",
		RootDir:  "/var/lib/verna",
		ExecPath: "server/myapp",
	}

	unit, err := GenerateTemplateUnit(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expected := "ExecStart=/var/lib/verna/apps/myapp/slots/%i/server/myapp"
	if !strings.Contains(unit, expected) {
		t.Errorf("expected unit to contain %q, got:\n%s", expected, unit)
	}
}
