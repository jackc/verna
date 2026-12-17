package systemd

import (
	"bytes"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"text/template"
	"unicode/utf8"

	"github.com/jackc/verna/internal/server"
)

var timerNamePattern = regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`)

// TimerBase separates the two names with a character neither can contain.
// Validate even names read from state before using them in remote commands.
func TimerBase(app, name string) (string, error) {
	base := "verna-" + app + "." + name
	if !timerNamePattern.MatchString(app) || !timerNamePattern.MatchString(name) || len("stamp-"+base+".timer") > 255 {
		return "", fmt.Errorf("invalid app or timer name (use lowercase letters, digits and hyphens, start with a letter and end with a letter or digit)")
	}
	return base, nil
}

func ValidateTimer(job server.Timer) error {
	if err := ValidateExecPath(job.ExecPath); err != nil {
		return err
	}
	if !utf8.ValidString(job.ExecPath) || strings.HasSuffix(job.ExecPath, "/") || job.ExecPath == "." || strings.HasSuffix(job.ExecPath, "/.") {
		return fmt.Errorf("expected a relative executable file path")
	}
	for _, arg := range job.ExecArgs {
		if !utf8.ValidString(arg) || strings.ContainsRune(arg, 0) {
			return fmt.Errorf("timer arguments must be UTF-8 without NUL bytes")
		}
	}
	// The target systemd version validates calendar and timespan syntax.
	// Reject continuations, specifier expansion and line breaks here.
	if strings.TrimSpace(job.OnCalendar) == "" {
		return fmt.Errorf("--on-calendar is required")
	}
	for _, v := range []string{job.OnCalendar, job.RandomizedDelay} {
		if !utf8.ValidString(v) || strings.TrimSpace(v) != v || strings.ContainsAny(v, `\%`) || ValidateResourceValue(v) != nil {
			return fmt.Errorf("invalid calendar expression or randomized delay")
		}
	}
	return nil
}

const jobService = `[Unit]
Description={{.AppName}} scheduled job {{.Name}}
After=network.target
ConditionPathExists={{.Dir}}/.verna/env/runtime.env

[Service]
Type=oneshot
User={{.User}}
Group={{.Group}}
WorkingDirectory={{.Dir}}
EnvironmentFile={{.Dir}}/.verna/env/runtime.env
Environment=VERNA_APP={{.AppName}}
ExecStart={{.Command}}
TimeoutStopSec=30
SyslogIdentifier={{.Base}}

` + servicePolicy + "\n"

const jobTimer = `[Unit]
Description={{.AppName}} schedule for {{.Name}}

[Timer]
OnCalendar={{.OnCalendar}}
{{- if .RandomizedDelay}}
RandomizedDelaySec={{.RandomizedDelay}}
{{- end}}
Persistent=true
Unit={{.Base}}.service

[Install]
WantedBy=timers.target
`

var timerTemplates = template.Must(template.Must(template.New("service").Parse(jobService)).New("timer").Parse(jobTimer))

// systemd reads EnvironmentFile before changing directory. If active switches
// in between, fail closed on a different slot's PORT (always the first line).
// The cwd pins the release for exec. ':' disables systemd $ expansion and the
// shell receives the path and arguments as positional parameters, never code.
const jobLauncher = `IFS= read -r VERNA_FIRST_LINE < .verna/env/runtime.env; test "$VERNA_FIRST_LINE" = "PORT=$PORT"; exec "$@"`

func timerUnits(cfg UnitConfig, name string, job server.Timer) (string, map[string]string, error) {
	base, err := TimerBase(cfg.AppName, name)
	if err != nil {
		return "", nil, err
	}
	if err := ValidateTimer(job); err != nil {
		return "", nil, err
	}
	var command strings.Builder
	fmt.Fprintf(&command, `:/bin/sh -ec '%s' sh "./%s"`, jobLauncher, escapeExecToken(job.ExecPath))
	for _, arg := range job.ExecArgs {
		fmt.Fprintf(&command, ` "%s"`, escapeExecToken(arg))
	}
	data := struct {
		UnitConfig
		server.Timer
		Name, Base, Dir, Command string
	}{cfg, job, name, base, cfg.RootDir + "/apps/" + cfg.AppName + "/slots/active", command.String()}
	units := make(map[string]string)
	for _, kind := range []string{"service", "timer"} {
		var buf bytes.Buffer
		if err := timerTemplates.ExecuteTemplate(&buf, kind, data); err != nil {
			return "", nil, err
		}
		units[base+"."+kind] = buf.String()
	}
	return base, units, nil
}

// InstallTimer validates both files before committing desired state. Record
// ownership before enabling a persistent timer: it may fire immediately, and
// even an interrupted install must be discoverable by unset and app delete.
func InstallTimer(client unitRemote, cfg UnitConfig, name string, job server.Timer, save func() error) error {
	base, units, err := timerUnits(cfg, name, job)
	if err != nil {
		return err
	}
	if err := verifyUnits(client, base+".timer", "", units); err != nil {
		return err
	}
	if err := installTimerFiles(client, units, save); err != nil {
		return err
	}
	// enable --now alone doesn't reschedule an already active timer.
	if _, err := client.Run("systemctl enable " + base + ".timer && systemctl restart " + base + ".timer"); err != nil {
		return fmt.Errorf("timer %s saved but activation failed, retry timer set: %w", name, err)
	}
	return nil
}

// Compare the generated services with the files actually installed, in
// one round trip. Job templates can change independently of the web unit.
// Only digests and validated unit names travel over the command channel.
func outdatedJobServices(client unitRemote, cfg UnitConfig, timers map[string]server.Timer) (map[string]string, error) {
	if len(timers) == 0 {
		return nil, nil
	}
	services := make(map[string]string)
	for name, job := range timers {
		base, units, err := timerUnits(cfg, name, job)
		if err != nil {
			return nil, err
		}
		services[base+".service"] = units[base+".service"]
	}
	names := slices.Sorted(maps.Keys(services))
	output, err := client.Run(`set -eu
cd /etc/systemd/system
for unit in ` + strings.Join(names, " ") + `; do
    if [ -f "$unit" ]; then sha256sum -- "$unit"; fi
done`)
	if err != nil {
		return nil, fmt.Errorf("checking scheduled job services: %w", err)
	}
	for line := range strings.Lines(output) {
		digest, name, ok := strings.Cut(strings.TrimSpace(line), "  ")
		if content, exists := services[name]; ok && exists && "sha256:"+digest == UnitContentHash(content) {
			delete(services, name)
		}
	}
	return services, nil
}

func OutdatedJobServiceNames(client unitRemote, cfg UnitConfig, timers map[string]server.Timer) ([]string, error) {
	services, err := outdatedJobServices(client, cfg, timers)
	if err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(services)), nil
}

// RefreshJobServices applies template and resource changes without resetting
// schedules or interrupting running jobs.
func RefreshJobServices(client unitRemote, cfg UnitConfig, timers map[string]server.Timer) error {
	services, err := outdatedJobServices(client, cfg, timers)
	if err != nil || len(services) == 0 {
		return err
	}
	if err := verifyUnits(client, cfg.AppName+" jobs", "", services); err != nil {
		return err
	}
	return installTimerFiles(client, services, nil)
}

// Stage all uploads before saving. On verification, upload or revision
// failure both the previous state and the installed pair remain intact.
func installTimerFiles(client unitRemote, units map[string]string, save func() error) error {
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
			return fmt.Errorf("timer saved but installation failed, retry timer set: %w", err)
		}
		return fmt.Errorf("installing systemd units: %w", err)
	}
	return nil
}

// RunTimer distinguishes an interrupted installation from a job failure.
// Starting a missing unit produces no service logs to inspect.
func RunTimer(client unitRemote, app, name string) error {
	base, err := TimerBase(app, name)
	if err != nil {
		return err
	}
	unit := base + ".service"
	out, err := client.Run("systemctl show -p LoadState --value " + unit)
	if err != nil {
		return fmt.Errorf("checking %s: %w", unit, err)
	}
	if state := strings.TrimSpace(out); state != "loaded" {
		return fmt.Errorf("%s is not loaded (%s), repeat `verna app timer set --name %s` with the schedule and command", unit, state, name)
	}
	if _, err := client.Run("systemctl start " + unit); err != nil {
		return fmt.Errorf("running job failed (check journalctl -u %s): %w", unit, err)
	}
	return nil
}

// RemoveTimer returns whether the timer was active, so an interrupted
// app deletion can restore only schedules that were actually running.
func RemoveTimer(client unitRemote, app, name string) (bool, error) {
	base, err := TimerBase(app, name)
	if err != nil {
		return false, err
	}
	// Tolerate partial installs and repeated cleanup after a failed state
	// write, but never forget a job that systemd failed to stop.
	out, err := client.Run(fmt.Sprintf(`set -eu
cd /etc/systemd/system
if systemctl is-active --quiet %[1]s.timer; then echo active; fi
if [ -f %[1]s.timer ]; then systemctl disable %[1]s.timer; fi
for unit in %[1]s.timer %[1]s.service; do
    systemctl stop "$unit" || test "$(systemctl show -p LoadState --value "$unit")" = not-found
    if systemctl is-failed --quiet "$unit"; then systemctl reset-failed "$unit"; fi
done
rm -f -- %[1]s.timer %[1]s.service timers.target.wants/%[1]s.timer /var/lib/systemd/timers/stamp-%[1]s.timer
systemctl daemon-reload`, base))
	if err != nil {
		return false, fmt.Errorf("removing timer %s: %w", name, err)
	}
	return strings.TrimSpace(out) == "active", nil
}
