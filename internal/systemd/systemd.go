package systemd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"text/template"

	"github.com/jackc/verna/internal/ssh"
)

type UnitConfig struct {
	AppName   string
	User      string
	Group     string
	RootDir   string
	ExecPath  string // relative path to executable within artifact dir (e.g. "bin/myapp")
	ExecArgs  []string
	MemoryMax string // MemoryMax= value (e.g. "512M", "80%"); empty omits the directive
	CPUQuota  string // CPUQuota= value (e.g. "150%"); empty omits the directive
}

// ExecStartValue renders the value of the ExecStart= directive. The executable
// path and each argument are double-quoted and escaped so that whitespace does
// not split words, `%` is not interpreted as a specifier, and control
// characters cannot terminate the line and inject directives into the
// root-owned unit file. The directory prefix is verna-controlled and contains
// the deliberate `%i` slot specifier, so only ExecPath and ExecArgs pass
// through the escaper.
func (c UnitConfig) ExecStartValue() string {
	var b strings.Builder
	fmt.Fprintf(&b, `"%s/apps/%s/slots/%%i/%s"`, c.RootDir, c.AppName, escapeExecToken(c.ExecPath))
	for _, arg := range c.ExecArgs {
		fmt.Fprintf(&b, ` "%s"`, escapeExecToken(arg))
	}
	return b.String()
}

// escapeExecToken escapes s for use inside a double-quoted word of a systemd
// command line (see systemd.service(5) "Command lines"): backslash and double
// quote are backslash-escaped, `%` is doubled so it is not treated as a unit
// specifier, and newline/CR/tab become C-style escapes.
func escapeExecToken(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '%':
			b.WriteString("%%")
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ValidateExecPath checks that p is usable as an executable path relative to
// the artifact directory: not empty, not absolute, no ".." traversal, and no
// control characters (a newline in a root-written unit file is a directive
// injection vector).
func ValidateExecPath(p string) error {
	if p == "" {
		return fmt.Errorf("exec path cannot be empty")
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("exec path must not contain control characters")
		}
	}
	if strings.HasPrefix(p, "/") {
		return fmt.Errorf("exec path must be relative to the artifact directory, not absolute: %q", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return fmt.Errorf("exec path must not contain %q: %q", "..", p)
		}
	}
	return nil
}

// ValidateResourceValue checks that a resource limit setting (MemoryMax=,
// CPUQuota=) is safe to embed verbatim as a single-line directive value in a
// root-owned unit file: no control characters (a newline would allow
// injecting additional directives). The value itself is passed through to
// systemd unchanged — semantic validation happens via `systemd-analyze
// verify` when the unit is installed. Note that systemd does not perform
// specifier expansion on these directives, so a literal `%` (as in "150%")
// is correct and must not be escaped.
func ValidateResourceValue(v string) error {
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("value must not contain control characters")
		}
	}
	return nil
}

var templateUnitTmpl = template.Must(template.New("unit").Parse(`[Unit]
Description={{.AppName}} (%i)
After=network.target
StartLimitIntervalSec=0

[Service]
Type=exec
User={{.User}}
Group={{.Group}}
WorkingDirectory={{.RootDir}}/apps/{{.AppName}}/slots/%i
EnvironmentFile={{.RootDir}}/apps/{{.AppName}}/slots/%i/.verna/env/runtime.env
ExecStart={{.ExecStartValue}}
Environment=VERNA_APP={{.AppName}}
Environment=VERNA_SLOT=%i
Restart=always
RestartSec=2
TimeoutStopSec=30
SyslogIdentifier={{.AppName}}-%i

# Resources
LimitNOFILE=65536
TasksMax=4096
{{- if .MemoryMax}}
MemoryMax={{.MemoryMax}}
{{- end}}
{{- if .CPUQuota}}
CPUQuota={{.CPUQuota}}
{{- end}}

# Sandboxing
NoNewPrivileges=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectSystem=strict
ProtectHome=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectClock=yes
ProtectHostname=yes
ProtectProc=invisible
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
RestrictNamespaces=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
LockPersonality=yes
RemoveIPC=yes
CapabilityBoundingSet=
SystemCallFilter=@system-service
SystemCallErrorNumber=EPERM
SystemCallArchitectures=native
UMask=0077
ReadWritePaths={{.RootDir}}/apps/{{.AppName}}/shared

[Install]
WantedBy=multi-user.target
`))

func GenerateTemplateUnit(cfg UnitConfig) (string, error) {
	var buf bytes.Buffer
	if err := templateUnitTmpl.Execute(&buf, cfg); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// UnitContentHash returns the hash of a rendered unit file as stored in
// verna.json (AppState.UnitContentHash). The unit file is derived state: a
// stored hash that differs from the current render means the unit is out of
// date (the template changed in a newer verna, or the app predates hash
// stamping) and will be reconciled on the next deploy.
func UnitContentHash(unitContent string) string {
	sum := sha256.Sum256([]byte(unitContent))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// TemplateUnitHash renders the template unit for cfg and returns its content
// hash without touching the server.
func TemplateUnitHash(cfg UnitConfig) (string, error) {
	unitContent, err := GenerateTemplateUnit(cfg)
	if err != nil {
		return "", err
	}
	return UnitContentHash(unitContent), nil
}

// InstallTemplateUnit renders the template unit for cfg, verifies it with
// systemd-analyze before it reaches /etc/systemd/system, installs it, and
// reloads systemd. It returns the installed unit's content hash for stamping
// into verna.json.
func InstallTemplateUnit(client *ssh.Client, cfg UnitConfig) (string, error) {
	unitContent, err := GenerateTemplateUnit(cfg)
	if err != nil {
		return "", fmt.Errorf("generating systemd unit: %w", err)
	}

	unitFileName := fmt.Sprintf("%s@.service", cfg.AppName)
	if err := VerifyUnit(client, unitFileName, unitContent); err != nil {
		return "", err
	}

	if err := client.Upload(strings.NewReader(unitContent), "/etc/systemd/system/"+unitFileName); err != nil {
		return "", fmt.Errorf("writing systemd unit: %w", err)
	}

	if _, err := client.Run("systemctl daemon-reload"); err != nil {
		return "", fmt.Errorf("reloading systemd: %w", err)
	}

	return UnitContentHash(unitContent), nil
}

var execDirectivePattern = regexp.MustCompile(`(?m)^(Exec[A-Za-z]+=)`)

// VerifyUnit runs `systemd-analyze verify` on the server against unitContent
// before it is installed or activated, returning the verifier's output as an
// error on failure. The unit is written under a temporary directory so a bad
// unit never reaches /etc/systemd/system. Two transformations are applied to
// the verified copy only:
//
//   - A template unit ("app@.service") is written as a concrete
//     "app@verify.service" instance, which every systemd version can load
//     directly (%i expands to "verify").
//   - Exec* directives get the "-" ignore-failure prefix, which makes the
//     verifier skip the executable-existence check. The executable only
//     exists once a release is deployed, but directive syntax and values are
//     still fully checked. (Verna-generated units never emit their own "-"
//     prefix, so prepending is safe.)
func VerifyUnit(client *ssh.Client, unitFileName, unitContent string) error {
	verifyName := strings.Replace(unitFileName, "@.", "@verify.", 1)
	verifyContent := execDirectivePattern.ReplaceAllString(unitContent, "${1}-")

	dir, err := client.Run("mktemp -d /tmp/verna-verify-XXXXXX")
	if err != nil {
		return fmt.Errorf("creating temp dir for unit verification: %w", err)
	}
	dir = strings.TrimSpace(dir)
	defer client.Run(fmt.Sprintf("rm -rf %q", dir))

	verifyPath := dir + "/" + verifyName
	if err := client.Upload(strings.NewReader(verifyContent), verifyPath); err != nil {
		return fmt.Errorf("writing unit for verification: %w", err)
	}

	if _, err := client.Run(fmt.Sprintf("systemd-analyze verify %q", verifyPath)); err != nil {
		return fmt.Errorf("generated unit %s failed systemd-analyze verify: %w", unitFileName, err)
	}
	return nil
}
