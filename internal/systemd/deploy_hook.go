package systemd

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
	"text/template"
)

const DeployHookSuffix = "-deploy-hook"
const hookMarker = "# Verna deploy hook"

// The ':' prefix suppresses systemd's environment expansion. There is no
// shell, install target, restart policy or condition that could skip execution.
// RemoveIPC affects the whole account, which may also run unrelated services.
var deployHookTemplate = template.Must(template.New("deploy-hook").Parse(hookMarker + `
[Unit]
Description={{.AppName}} deploy hook (%i)
After=network.target

[Service]
Type=oneshot
User={{.User}}
{{- if .Group}}
Group={{.Group}}
{{- end}}
WorkingDirectory={{.RootDir}}/apps/{{.AppName}}/slots/%i
EnvironmentFile={{.RootDir}}/apps/{{.AppName}}/slots/%i/.verna/env/runtime.env
Environment=VERNA_APP={{.AppName}}
Environment=VERNA_SLOT=%i
ExecStart=:{{.ExecStartValue}}
TimeoutStopSec=30
StandardOutput=journal
StandardError=journal
SyslogIdentifier={{.AppName}}-deploy-hook-%i

` + servicePolicy("no") + "\n"))

var hookUsername = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_.-]*$`)

// CheckDeployHookUser runs both at configuration time and before staging a
// release. Accounts are managed independently of Verna.
func CheckDeployHookUser(client unitRemote, user string) error {
	if user == "" {
		return nil
	}
	if !hookUsername.MatchString(user) {
		return fmt.Errorf("invalid deploy hook user %q", user)
	}
	if _, err := client.Run("id -u -- " + user + " >/dev/null"); err != nil {
		return fmt.Errorf("looking up deploy hook user %q: %w", user, err)
	}
	return nil
}

// Use a copy so the web and timer units keep their configured identity.
// Without Group=, systemd uses the selected account's primary group.
func DeployHookConfig(cfg UnitConfig, user string) UnitConfig {
	if user != "" {
		cfg.User, cfg.Group = user, ""
	}
	return cfg
}

func hookBase(app string) (string, error) {
	base := app + DeployHookSuffix
	if !unitNamePart.MatchString(app) || len(base+"@verify.service") > 255 {
		return "", fmt.Errorf("invalid app name for deploy hook")
	}
	return base, nil
}

func renderDeployHook(cfg UnitConfig, path string, args []string) (string, error) {
	if err := ValidateReleaseCommand(path, args); err != nil {
		return "", err
	}
	cfg.ExecPath, cfg.ExecArgs = path, args
	var buf bytes.Buffer
	if err := deployHookTemplate.Execute(&buf, cfg); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// Reinstall before every use so even a previously interrupted daemon-reload
// cannot leave a cached command from a different release configuration.
func InstallDeployHook(client unitRemote, cfg UnitConfig, path string, args []string) error {
	base, err := hookBase(cfg.AppName)
	if err != nil {
		return err
	}
	content, err := renderDeployHook(cfg, path, args)
	if err != nil {
		return err
	}
	name := base + "@.service"
	if err := VerifyUnit(client, name, content, ""); err != nil {
		return err
	}
	return installUnitFiles(client, map[string]string{name: content}, nil)
}

// A lost SSH session releases the state lock, but systemd can still be
// running the previous migration. Do not reuse its slot or join that start.
func CheckDeployHookIdle(client unitRemote, app string) error {
	base, err := hookBase(app)
	if err != nil {
		return err
	}
	out, err := client.Run(fmt.Sprintf(`set -eu
for unit in %[1]s@blue.service %[1]s@green.service; do
    state=$(systemctl show -p ActiveState --value "$unit")
    case "$state" in
        inactive|failed) ;;
        *) echo "$unit is $state (check journalctl -u $unit)" ;;
    esac
done`, base))
	if err != nil {
		return fmt.Errorf("checking deploy hook: %w", err)
	}
	if strings.TrimSpace(out) != "" {
		return fmt.Errorf("deploy hook still running: %s", strings.TrimSpace(out))
	}
	return nil
}

func RunDeployHook(client unitRemote, app, slot string) error {
	base, err := hookBase(app)
	if err != nil {
		return err
	}
	if slot != "blue" && slot != "green" {
		return fmt.Errorf("invalid deploy hook slot %q", slot)
	}
	unit := base + "@" + slot + ".service"
	if _, err := client.Run("systemctl start " + unit); err != nil {
		return fmt.Errorf("deploy hook failed (check journalctl -u %s): %w", unit, err)
	}
	return nil
}

// DeployHookInstalled identifies a leftover generated unit after state has
// already been cleared. A matching name alone doesn't establish ownership.
func DeployHookInstalled(client unitRemote, app string) (bool, error) {
	base, err := hookBase(app)
	if err != nil {
		return false, err
	}
	out, err := client.Run(fmt.Sprintf(`if test -f /etc/systemd/system/%s@.service; then head -n 1 /etc/systemd/system/%s@.service; fi`, base, base))
	if err != nil {
		return false, fmt.Errorf("checking for a leftover deploy hook: %w", err)
	}
	return strings.TrimSpace(out) == hookMarker, nil
}

// RemoveDeployHook also handles configurations that have never deployed.
func RemoveDeployHook(client unitRemote, app string) error {
	if err := CheckDeployHookIdle(client, app); err != nil {
		return err
	}
	base := app + DeployHookSuffix
	_, err := client.Run(fmt.Sprintf(`set -eu
for unit in %[1]s@blue.service %[1]s@green.service; do
    if systemctl is-failed --quiet "$unit"; then systemctl reset-failed "$unit"; fi
done
rm -f -- /etc/systemd/system/%[1]s@.service
systemctl daemon-reload`, base))
	if err != nil {
		return fmt.Errorf("removing deploy hook: %w", err)
	}
	return nil
}
