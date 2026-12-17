package systemd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"regexp"
	"strings"
	"text/template"
	"unicode/utf8"

	"github.com/jackc/verna/internal/server"
	"github.com/jackc/verna/internal/ssh"
)

var unitNamePart = regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`)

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

// AppUnitConfig supplies the same settings to status and reconciliation.
func AppUnitConfig(rootDir, appName string, app *server.AppState) UnitConfig {
	return UnitConfig{
		AppName: appName, RootDir: rootDir, User: app.User, Group: app.Group,
		ExecPath: app.ExecPath, ExecArgs: app.ExecArgs,
		MemoryMax: app.MemoryMax, CPUQuota: app.CPUQuota,
	}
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
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\x%02x`, r)
			} else {
				b.WriteRune(r)
			}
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

// ValidateReleaseCommand checks a deploy hook or scheduled job before
// rendering its literal arguments into a oneshot unit.
func ValidateReleaseCommand(path string, args []string) error {
	if err := ValidateExecPath(path); err != nil {
		return err
	}
	if !utf8.ValidString(path) || strings.HasSuffix(path, "/") || path == "." || strings.HasSuffix(path, "/.") {
		return fmt.Errorf("expected a relative executable file path")
	}
	for _, arg := range args {
		if !utf8.ValidString(arg) || strings.ContainsRune(arg, 0) {
			return fmt.Errorf("arguments must be UTF-8 without NUL bytes")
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

func servicePolicy(removeIPC string) string {
	return `# Resources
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
RemoveIPC=` + removeIPC + `
CapabilityBoundingSet=
SystemCallFilter=@system-service
SystemCallErrorNumber=EPERM
SystemCallArchitectures=native
UMask=0077
ReadWritePaths={{.RootDir}}/apps/{{.AppName}}/shared`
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

` + servicePolicy("yes") + `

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
// reloads systemd. dropInContent is the app's user drop-in ("" if none); it is
// not written here (see InstallUserDropIn) but is included in verification so
// the combination that systemd will actually load is what gets checked. It
// returns the installed unit's content hash for stamping into verna.json.
func InstallTemplateUnit(client *ssh.Client, cfg UnitConfig, dropInContent string) (string, error) {
	unitContent, err := GenerateTemplateUnit(cfg)
	if err != nil {
		return "", fmt.Errorf("generating systemd unit: %w", err)
	}

	unitFileName := fmt.Sprintf("%s@.service", cfg.AppName)
	if err := VerifyUnit(client, unitFileName, unitContent, dropInContent); err != nil {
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

// UserDropInFileName is the file verna manages inside the drop-in directory.
// The "50-" prefix leaves room for users to layer manually-managed drop-ins
// before or after it.
const UserDropInFileName = "50-verna-user.conf"

// UserDropInDir returns the drop-in directory for an app's template unit.
// Drop-ins here apply to both slot instances (<app>@blue / <app>@green).
func UserDropInDir(appName string) string {
	return fmt.Sprintf("/etc/systemd/system/%s@.service.d", appName)
}

// UserDropInPath returns the path of the verna-managed user drop-in file.
func UserDropInPath(appName string) string {
	return UserDropInDir(appName) + "/" + UserDropInFileName
}

// InstallUserDropIn writes the user drop-in for cfg's app. The base unit
// (rendered from cfg) combined with the drop-in is verified with
// systemd-analyze before the drop-in reaches /etc/systemd/system, so an
// invalid drop-in never lands on disk. Ends with a daemon-reload; restarting
// the app's slots is the caller's responsibility.
func InstallUserDropIn(client *ssh.Client, cfg UnitConfig, dropInContent string) error {
	unitContent, err := GenerateTemplateUnit(cfg)
	if err != nil {
		return fmt.Errorf("generating systemd unit: %w", err)
	}

	unitFileName := fmt.Sprintf("%s@.service", cfg.AppName)
	if err := VerifyUnit(client, unitFileName, unitContent, dropInContent); err != nil {
		return err
	}

	if _, err := client.Run(fmt.Sprintf("mkdir -p %q", UserDropInDir(cfg.AppName))); err != nil {
		return fmt.Errorf("creating drop-in directory: %w", err)
	}
	if err := client.Upload(strings.NewReader(dropInContent), UserDropInPath(cfg.AppName)); err != nil {
		return fmt.Errorf("writing drop-in: %w", err)
	}

	if _, err := client.Run("systemctl daemon-reload"); err != nil {
		return fmt.Errorf("reloading systemd: %w", err)
	}
	return nil
}

// RemoveUserDropIn removes the app's drop-in directory and reloads systemd.
func RemoveUserDropIn(client *ssh.Client, appName string) error {
	if _, err := client.Run(fmt.Sprintf("rm -rf %q", UserDropInDir(appName))); err != nil {
		return fmt.Errorf("removing drop-in directory: %w", err)
	}
	if _, err := client.Run("systemctl daemon-reload"); err != nil {
		return fmt.Errorf("reloading systemd: %w", err)
	}
	return nil
}

// ReadUserDropIn returns the drop-in content currently on disk, or "" if the
// file does not exist. Used by `verna status` to detect drift between
// verna.json and the server.
func ReadUserDropIn(client *ssh.Client, appName string) (string, error) {
	path := UserDropInPath(appName)
	if _, err := client.Run(fmt.Sprintf("test -e %q", path)); err != nil {
		return "", nil
	}
	content, err := client.Run(fmt.Sprintf("cat %q", path))
	if err != nil {
		return "", fmt.Errorf("reading drop-in: %w", err)
	}
	return content, nil
}

var execDirectivePattern = regexp.MustCompile(`(?m)^(Exec[A-Za-z]+=)(.*)$`)

// prefixExecIgnoreFailure adds the "-" ignore-failure prefix to every Exec*
// directive in a unit or drop-in so `systemd-analyze verify` skips the
// executable-existence check (the executable only exists once a release is
// deployed). Job units and user drop-ins may already have prefixes.
// An existing "-" is kept as-is (doubling it would be a parse error),
// other prefixes (@:+!) get "-" added in front (prefix order is free per
// systemd.service(5)), and an empty value — a list reset, valid in drop-ins —
// is left untouched.
func prefixExecIgnoreFailure(content string) string {
	return execDirectivePattern.ReplaceAllStringFunc(content, func(line string) string {
		m := execDirectivePattern.FindStringSubmatch(line)
		key, value := m[1], m[2]
		if value == "" {
			return line
		}
		for _, r := range value {
			if r == '-' {
				return line
			}
			if !strings.ContainsRune("@:+!", r) {
				break
			}
		}
		return key + "-" + value
	})
}

// VerifyUnit runs `systemd-analyze verify` on the server against unitContent
// (plus dropInContent, if non-empty) before either is installed or activated,
// returning the verifier's output as an error on failure. The files are
// written under a temporary directory so a bad unit or drop-in never reaches
// /etc/systemd/system. Two transformations are applied to the verified copies
// only:
//
//   - A template unit ("app@.service") is written as a concrete
//     "app@verify.service" instance, which every systemd version can load
//     directly (%i expands to "verify").
//   - Exec* directives get the "-" ignore-failure prefix (see
//     prefixExecIgnoreFailure), which makes the verifier skip the
//     executable-existence check. The executable only exists once a release
//     is deployed, but directive syntax and values are still fully checked.
//
// The drop-in copy is written to "<tmp>/app@.service.d/50-verna-user.conf".
// systemd-analyze prepends the verified unit's directory to the unit load
// path, so this drop-in applies to the verify instance and — carrying the
// same file name at higher path priority — shadows any drop-in already
// installed under /etc/systemd/system, which stays on the load path. With an
// empty dropInContent an already-installed drop-in is therefore still
// included in verification, matching what systemd will actually load.
func VerifyUnit(client unitRemote, unitFileName, unitContent, dropInContent string) error {
	verifyName := strings.Replace(unitFileName, "@.", "@verify.", 1)
	return verifyUnits(client, unitFileName, dropInContent, map[string]string{verifyName: unitContent})
}

type unitRemote interface {
	Run(string) (string, error)
	Upload(io.Reader, string) error
}

// Verify related units together so systemd loads the candidate service
// when it resolves the timer's Unit= dependency.
func verifyUnits(client unitRemote, unitFileName, dropInContent string, units map[string]string) error {
	dir, err := client.Run("mktemp -d /tmp/verna-verify-XXXXXX")
	if err != nil {
		return fmt.Errorf("creating temp dir for unit verification: %w", err)
	}
	dir = strings.TrimSpace(dir)
	defer client.Run(fmt.Sprintf("rm -rf %q", dir))

	var paths []string
	for name, content := range units {
		path := dir + "/" + name
		if err := client.Upload(strings.NewReader(prefixExecIgnoreFailure(content)), path); err != nil {
			return fmt.Errorf("writing unit for verification: %w", err)
		}
		paths = append(paths, fmt.Sprintf("%q", path))
	}

	if dropInContent != "" {
		dropInDir := fmt.Sprintf("%s/%s.d", dir, unitFileName)
		if _, err := client.Run(fmt.Sprintf("mkdir -p %q", dropInDir)); err != nil {
			return fmt.Errorf("creating drop-in dir for verification: %w", err)
		}
		verifyDropIn := prefixExecIgnoreFailure(dropInContent)
		if err := client.Upload(strings.NewReader(verifyDropIn), dropInDir+"/"+UserDropInFileName); err != nil {
			return fmt.Errorf("writing drop-in for verification: %w", err)
		}
	}

	output, err := client.Run("systemd-analyze verify " + strings.Join(paths, " ") + " 2>&1")
	if err != nil {
		return fmt.Errorf("unit %s (with drop-in, if any) failed systemd-analyze verify: %w\n%s", unitFileName, err, strings.TrimSpace(output))
	}
	// systemd-analyze verify exits zero for many real problems — bad directive
	// values, unknown keys, and unparsable drop-in sections are logged and
	// "ignored" — so any diagnostic referencing the files under verification
	// (they are always printed with a "path:line:" prefix) is also treated as
	// failure. Diagnostics about other units on the system don't carry the
	// temp dir path and pass through.
	if strings.Contains(output, dir+"/") {
		return fmt.Errorf("unit %s (with drop-in, if any) failed systemd-analyze verify:\n%s", unitFileName, strings.TrimSpace(output))
	}
	return nil
}

// Stage all uploads before saving. On verification, upload or revision
// failure both the previous state and the installed units remain intact.
func installUnitFiles(client unitRemote, units map[string]string, save func() error) error {
	const target = "/etc/systemd/system/"
	out, err := client.Run("mktemp -d " + target + ".verna-XXXXXX")
	if err != nil {
		return err
	}
	dir := strings.TrimSpace(out)
	defer client.Run(fmt.Sprintf("rm -rf %q", dir))
	for name, content := range units {
		if err := client.Upload(strings.NewReader(content), dir+"/"+name); err != nil {
			return fmt.Errorf("staging %s: %w", name, err)
		}
	}
	if save != nil {
		if err := save(); err != nil {
			return err
		}
	}
	if _, err := client.Run(fmt.Sprintf("mv -f -- %q/* %s && systemctl daemon-reload", dir, target)); err != nil {
		if save != nil {
			return fmt.Errorf("configuration saved but systemd unit installation failed: %w", err)
		}
		return fmt.Errorf("installing systemd units: %w", err)
	}
	return nil
}
