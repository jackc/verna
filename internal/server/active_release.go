package server

import (
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
)

// EnsureActiveReleaseLink publishes the committed active slot for release-local
// tools. Call with state read or committed under this lock, including when
// repairing an existing app without a deployment.
func (lock *StateLock) EnsureActiveReleaseLink(rootDir, appName string, app *AppState) error {
	if lock == nil || lock.client == nil || lock.lease == nil {
		return fmt.Errorf("server state lock is not held")
	}
	return ensureActiveReleaseLink(lock.client, rootDir, appName, app)
}

// ActiveReleaseLinkDrift describes a mismatch with the committed slot without
// changing anything. An empty result means no drift or no deployment yet.
func ActiveReleaseLinkDrift(remote stateRemote, rootDir, appName string, app *AppState) (string, error) {
	// Only report known slot names, never arbitrary symlink contents.
	const script = `set -eu
cd "$1"
if [ ! -L active ]; then
    if [ -e active ]; then echo 'not a symlink'; else echo missing; fi
elif [ ! -d active ]; then
    echo broken
else
    target=$(readlink active)
    if [ "$target" != "$2" ]; then
        case "$target" in
            blue|green) echo "points to $target" ;;
            *) echo 'unexpected target' ;;
        esac
    elif [ ! -L "$2" ] || [ ! active -ef "$2" ] || [ ! active -ef "../releases/$3" ]; then
        echo 'invalid slot link'
    fi
fi
`
	if app != nil && app.ActiveSlot == "" {
		return "", nil
	}
	out, err := runActiveReleaseScript(remote, rootDir, appName, app, script)
	return strings.TrimSpace(out), err
}

// PrepareDeploySlot keeps readers of slots/active off the slot about to
// be reused. Jobs and hooks additionally require a usable active link.
func (lock *StateLock) PrepareDeploySlot(rootDir, appName string, app *AppState) error {
	if lock == nil || lock.client == nil || lock.lease == nil {
		return fmt.Errorf("server state lock is not held")
	}
	if len(app.Timers) > 0 || app.DeployHook != "" {
		return ensureActiveReleaseLink(lock.client, rootDir, appName, app)
	}
	return protectActiveLink(lock.client, rootDir, appName, app)
}

// Missing links and non-link obstructions cannot follow the target slot.
// Leave them for post-switch publication so they don't block a rollback.
func protectActiveLink(remote stateRemote, rootDir, appName string, app *AppState) error {
	const script = `set -eu
cd "$1"
if [ ! -L active ]; then exit 0; fi
if [ -n "$2" ] && [ "$(readlink active)" = "$2" ]; then exit 0; fi
` + publishActiveLink
	_, err := runActiveReleaseScript(remote, rootDir, appName, app, script)
	return err
}

func ensureActiveReleaseLink(remote stateRemote, rootDir, appName string, app *AppState) error {
	const script = `set -eu
cd "$1"
` + publishActiveLink
	_, err := runActiveReleaseScript(remote, rootDir, appName, app, script)
	return err
}

// Stage on the same filesystem for an atomic rename. GNU mv -T replaces
// the link itself even when it points to a directory.
const publishActiveLink = `
if [ -e active ] && [ ! -L active ]; then
    echo "slots/active exists and is not a symlink" >&2
    exit 1
fi
if [ -z "$2" ]; then
    if [ -L active ]; then unlink active; fi
    exit 0
fi
if [ ! -L "$2" ] || [ ! -d "$2" ] || [ ! "$2" -ef "../releases/$3" ]; then
    echo "missing, broken or incorrect slot $2" >&2
    exit 1
fi
if [ -L active ] && [ active -ef "$2" ] && [ "$(readlink active)" = "$2" ]; then
    exit 0
fi
tmp=$(mktemp -d .active.XXXXXXXX)
trap 'rm -f -- "$tmp/active"; rmdir -- "$tmp"' EXIT
ln -s -- "$2" "$tmp/active"
mv -Tf -- "$tmp/active" active
`

// CheckReleaseExecutables validates all commands before deploy repoints a slot.
func CheckReleaseExecutables(remote stateRemote, dir string, app *AppState) error {
	return checkExecutables(remote, dir, app, app.DeployHook)
}

// Rollback never runs the hook. The older release need not contain it.
func CheckRollbackExecutables(remote stateRemote, dir string, app *AppState) error {
	return checkExecutables(remote, dir, app, "")
}

// Pass paths as positional parameters so shell metacharacters stay literal.
func checkExecutables(remote stateRemote, dir string, app *AppState, hook string) error {
	const script = `set -eu
cd "$1"
shift
while [ "$#" -gt 0 ]; do
    if [ ! -f "./$2" ] || [ ! -x "./$2" ]; then
        printf '%s executable %s not found or not executable in release\n' "$1" "$2" >&2
        exit 1
    fi
    shift 2
done
`
	command := "sh -s -- " + stateShellQuote(dir) + " app " + stateShellQuote(app.ExecPath)
	if hook != "" {
		command += " 'deploy hook' " + stateShellQuote(hook)
	}
	for _, name := range slices.Sorted(maps.Keys(app.Timers)) {
		command += " " + stateShellQuote("timer "+name) + " " + stateShellQuote(app.Timers[name].ExecPath)
	}
	_, err := remote.RunWithInput(command, strings.NewReader(script))
	return err
}

// CheckTimerCommand runs after EnsureActiveReleaseLink under the same lease.
// Before the first deployment only syntax and unit verification are possible.
func (lock *StateLock) CheckTimerCommand(rootDir, appName string, app *AppState, job Timer) error {
	if lock == nil || lock.client == nil || lock.lease == nil {
		return fmt.Errorf("server state lock is not held")
	}
	if app.ActiveSlot == "" {
		return nil
	}
	return checkTimerCommand(lock.client, rootDir, appName, job)
}

func checkTimerCommand(remote stateRemote, rootDir, appName string, job Timer) error {
	const script = `set -eu
cd "$1/active"
test -f .verna/env/runtime.env
test -f "./$2" && test -x "./$2"
`
	_, err := runSlotScript(remote, rootDir, appName, script, job.ExecPath)
	if err != nil {
		return fmt.Errorf("active release must contain runtime.env and an executable %q: %w", job.ExecPath, err)
	}
	return nil
}

func runActiveReleaseScript(remote stateRemote, rootDir, appName string, app *AppState, script string) (string, error) {
	if app == nil {
		return "", fmt.Errorf("invalid app %q", appName)
	}
	slot := app.ActiveSlot
	release := app.Slots[slot].Release
	if slot != "" && ((slot != "blue" && slot != "green") || release == "") {
		return "", fmt.Errorf("invalid active slot %q for %s", slot, appName)
	}
	return runSlotScript(remote, rootDir, appName, script, slot, release)
}

func runSlotScript(remote stateRemote, rootDir, appName, script string, args ...string) (string, error) {
	if appName == "" || appName == "." || appName == ".." || strings.Contains(appName, "/") {
		return "", fmt.Errorf("invalid app %q", appName)
	}
	dir := path.Join(rootDir, "apps", appName, "slots")
	command := "sh -s -- " + stateShellQuote(dir)
	for _, arg := range args {
		command += " " + stateShellQuote(arg)
	}
	return remote.RunWithInput(command, strings.NewReader(script))
}

// PrepareRollbackSlot restores the last committed release if a failed deploy
// repointed the inactive slot. Otherwise rollback could commit the old release
// ID while starting a different binary and fail to publish slots/active.
func (lock *StateLock) PrepareRollbackSlot(rootDir, appName string, app *AppState, target string) error {
	if lock == nil || lock.client == nil || lock.lease == nil {
		return fmt.Errorf("server state lock is not held")
	}
	return prepareRollbackSlot(lock.client, rootDir, appName, app, target)
}

func prepareRollbackSlot(remote stateRemote, rootDir, appName string, app *AppState, target string) error {
	release := app.Slots[target].Release
	if (target != "blue" && target != "green") || target == app.ActiveSlot ||
		release == "" || release == "." || release == ".." || strings.Contains(release, "/") {
		return fmt.Errorf("invalid rollback slot or release")
	}
	if err := protectActiveLink(remote, rootDir, appName, app); err != nil {
		return fmt.Errorf("protecting active release before rollback: %w", err)
	}
	const script = `set -eu
cd "$1"
release="$1/../releases/$3"
test -d "$release"
if [ -L "$2" ] && [ "$2" -ef "$release" ]; then exit 0; fi
if [ -e "$2" ] && [ ! -L "$2" ]; then exit 1; fi
ln -sfnT -- "$(realpath -- "$release")" "$2"
`
	_, err := runSlotScript(remote, rootDir, appName, script, target, release)
	return err
}
