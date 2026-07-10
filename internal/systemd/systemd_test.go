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
		{"exec start", `ExecStart="/var/lib/verna/apps/myapp/slots/%i/bin/myapp"`},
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

	expected := `ExecStart="/var/lib/verna/apps/myapp/slots/%i/bin/myapp" "--config" "/etc/myapp.toml"`
	if !strings.Contains(unit, expected) {
		t.Errorf("expected unit to contain %q, got:\n%s", expected, unit)
	}
}

func TestGenerateTemplateUnitResourceLimits(t *testing.T) {
	base := UnitConfig{
		AppName:  "myapp",
		User:     "myapp",
		Group:    "myapp",
		RootDir:  "/var/lib/verna",
		ExecPath: "bin/myapp",
	}

	// Unset limits are omitted entirely.
	unit, err := GenerateTemplateUnit(base)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(unit, "MemoryMax=") {
		t.Errorf("expected no MemoryMax= when unset, got:\n%s", unit)
	}
	if strings.Contains(unit, "CPUQuota=") {
		t.Errorf("expected no CPUQuota= when unset, got:\n%s", unit)
	}

	// Set limits are passed through verbatim (% is not escaped: systemd does
	// no specifier expansion on these directives).
	cfg := base
	cfg.MemoryMax = "512M"
	cfg.CPUQuota = "150%"
	unit, err = GenerateTemplateUnit(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(unit, "MemoryMax=512M\n") {
		t.Errorf("expected MemoryMax=512M, got:\n%s", unit)
	}
	if !strings.Contains(unit, "CPUQuota=150%\n") {
		t.Errorf("expected CPUQuota=150%%, got:\n%s", unit)
	}

	// One set without the other emits only the set directive.
	cfg = base
	cfg.MemoryMax = "80%"
	unit, err = GenerateTemplateUnit(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(unit, "MemoryMax=80%\n") {
		t.Errorf("expected MemoryMax=80%%, got:\n%s", unit)
	}
	if strings.Contains(unit, "CPUQuota=") {
		t.Errorf("expected no CPUQuota= when unset, got:\n%s", unit)
	}

	// Setting a resource limit changes the unit hash (drives reconciliation).
	baseHash, err := TemplateUnitHash(base)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cfgHash, err := TemplateUnitHash(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if baseHash == cfgHash {
		t.Error("expected different hash after MemoryMax change")
	}
}

func TestValidateResourceValue(t *testing.T) {
	valid := []string{"", "512M", "1G", "80%", "150%", "infinity"}
	for _, v := range valid {
		if err := ValidateResourceValue(v); err != nil {
			t.Errorf("ValidateResourceValue(%q): unexpected error: %v", v, err)
		}
	}

	invalid := []string{
		"512M\nExecStart=/evil",
		"512M\r",
		"512\tM",
	}
	for _, v := range invalid {
		if err := ValidateResourceValue(v); err == nil {
			t.Errorf("ValidateResourceValue(%q): expected error, got nil", v)
		}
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
	if !strings.Contains(unit, `ExecStart="/var/lib/verna/apps/my-app/slots/%i/bin/my-app"`) {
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

	expected := `ExecStart="/var/lib/verna/apps/myapp/slots/%i/server/myapp"`
	if !strings.Contains(unit, expected) {
		t.Errorf("expected unit to contain %q, got:\n%s", expected, unit)
	}
}

func TestExecStartValueEscaping(t *testing.T) {
	tests := []struct {
		name     string
		execPath string
		execArgs []string
		expected string
	}{
		{
			name:     "arg with spaces stays one word",
			execPath: "bin/myapp",
			execArgs: []string{"--name", "hello world"},
			expected: `"/var/lib/verna/apps/myapp/slots/%i/bin/myapp" "--name" "hello world"`,
		},
		{
			name:     "percent is doubled so %i does not expand",
			execPath: "bin/myapp",
			execArgs: []string{"--fmt", "100%i"},
			expected: `"/var/lib/verna/apps/myapp/slots/%i/bin/myapp" "--fmt" "100%%i"`,
		},
		{
			name:     "quotes and backslashes are escaped",
			execPath: "bin/myapp",
			execArgs: []string{`say "hi"`, `back\slash`},
			expected: `"/var/lib/verna/apps/myapp/slots/%i/bin/myapp" "say \"hi\"" "back\\slash"`,
		},
		{
			name:     "newline and tab become C escapes, not literal line breaks",
			execPath: "bin/myapp",
			execArgs: []string{"a\nb", "c\td"},
			expected: `"/var/lib/verna/apps/myapp/slots/%i/bin/myapp" "a\nb" "c\td"`,
		},
		{
			name:     "exec path with percent and space",
			execPath: "dir with space/my%app",
			execArgs: nil,
			expected: `"/var/lib/verna/apps/myapp/slots/%i/dir with space/my%%app"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := UnitConfig{
				AppName:  "myapp",
				User:     "myapp",
				Group:    "myapp",
				RootDir:  "/var/lib/verna",
				ExecPath: tt.execPath,
				ExecArgs: tt.execArgs,
			}
			if got := cfg.ExecStartValue(); got != tt.expected {
				t.Errorf("ExecStartValue() = %s, want %s", got, tt.expected)
			}
			unit, err := GenerateTemplateUnit(cfg)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !strings.Contains(unit, "ExecStart="+tt.expected+"\n") {
				t.Errorf("expected unit to contain ExecStart=%s on its own line, got:\n%s", tt.expected, unit)
			}
		})
	}
}

func TestTemplateUnitHash(t *testing.T) {
	cfg := UnitConfig{
		AppName:  "myapp",
		User:     "myapp",
		Group:    "myapp",
		RootDir:  "/var/lib/verna",
		ExecPath: "bin/myapp",
	}

	hash, err := TemplateUnitHash(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.HasPrefix(hash, "sha256:") {
		t.Errorf("expected hash to have sha256: prefix, got %q", hash)
	}

	// Deterministic: same config renders to the same hash.
	again, err := TemplateUnitHash(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if again != hash {
		t.Errorf("hash not deterministic: %q vs %q", hash, again)
	}

	// Matches hashing the rendered content directly.
	unit, err := GenerateTemplateUnit(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if UnitContentHash(unit) != hash {
		t.Error("TemplateUnitHash disagrees with UnitContentHash(GenerateTemplateUnit(...))")
	}

	// Any config change that alters the rendered unit changes the hash.
	changed := cfg
	changed.ExecArgs = []string{"--verbose"}
	changedHash, err := TemplateUnitHash(changed)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if changedHash == hash {
		t.Error("expected different hash after ExecArgs change")
	}
}

func TestUserDropInPath(t *testing.T) {
	if got := UserDropInDir("myapp"); got != "/etc/systemd/system/myapp@.service.d" {
		t.Errorf("UserDropInDir = %q", got)
	}
	if got := UserDropInPath("myapp"); got != "/etc/systemd/system/myapp@.service.d/50-verna-user.conf" {
		t.Errorf("UserDropInPath = %q", got)
	}
}

func TestPrefixExecIgnoreFailure(t *testing.T) {
	tests := []struct {
		name     string
		in       string
		expected string
	}{
		{
			name:     "plain exec line gets prefix",
			in:       "[Service]\nExecStart=/bin/app --flag\n",
			expected: "[Service]\nExecStart=-/bin/app --flag\n",
		},
		{
			name:     "existing dash is not doubled",
			in:       "[Service]\nExecStartPre=-/bin/setup\n",
			expected: "[Service]\nExecStartPre=-/bin/setup\n",
		},
		{
			name:     "dash after other prefixes is detected",
			in:       "[Service]\nExecStart=@-/bin/app\n",
			expected: "[Service]\nExecStart=@-/bin/app\n",
		},
		{
			name:     "other prefixes get dash in front",
			in:       "[Service]\nExecStartPost=+/bin/root-task\n",
			expected: "[Service]\nExecStartPost=-+/bin/root-task\n",
		},
		{
			name:     "empty value (list reset) is untouched",
			in:       "[Service]\nExecStartPre=\nExecStartPre=/bin/setup\n",
			expected: "[Service]\nExecStartPre=\nExecStartPre=-/bin/setup\n",
		},
		{
			name:     "non-exec directives are untouched",
			in:       "[Service]\nEnvironment=X=/bin/app\nWatchdogSec=30\n",
			expected: "[Service]\nEnvironment=X=/bin/app\nWatchdogSec=30\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := prefixExecIgnoreFailure(tt.in); got != tt.expected {
				t.Errorf("prefixExecIgnoreFailure(%q) = %q, want %q", tt.in, got, tt.expected)
			}
		})
	}
}

func TestValidateExecPath(t *testing.T) {
	valid := []string{"bin/myapp", "server", "a/b/c", "bin/my app", "bin/app..v2"}
	for _, p := range valid {
		if err := ValidateExecPath(p); err != nil {
			t.Errorf("ValidateExecPath(%q): unexpected error: %v", p, err)
		}
	}

	invalid := []string{
		"",
		"/abs/path",
		"..",
		"../escape",
		"bin/../../etc/shadow",
		"bin/..",
		"bin\nExecStart=/evil",
		"bin\tapp",
		"bin\rapp",
	}
	for _, p := range invalid {
		if err := ValidateExecPath(p); err == nil {
			t.Errorf("ValidateExecPath(%q): expected error, got nil", p)
		}
	}
}
