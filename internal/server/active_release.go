package server

import (
	"fmt"
	"path"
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
    elif [ ! -L "$2" ] || [ ! active -ef "$2" ]; then
        echo 'invalid slot link'
    fi
fi
`
	out, err := runActiveReleaseScript(remote, rootDir, appName, app, script)
	return strings.TrimSpace(out), err
}

func ensureActiveReleaseLink(remote stateRemote, rootDir, appName string, app *AppState) error {
	// Stage on the same filesystem for an atomic rename. GNU mv -T replaces
	// the link itself even when it points to a directory.
	const script = `set -eu
cd "$1"
if [ ! -L "$2" ] || [ ! -d "$2" ]; then
    echo "missing or broken slot $2" >&2
    exit 1
fi
if [ -e active ] && [ ! -L active ]; then
    echo "slots/active exists and is not a symlink" >&2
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
	_, err := runActiveReleaseScript(remote, rootDir, appName, app, script)
	return err
}

func runActiveReleaseScript(remote stateRemote, rootDir, appName string, app *AppState, script string) (string, error) {
	if app == nil || appName == "" || appName == "." || appName == ".." || strings.Contains(appName, "/") {
		return "", fmt.Errorf("invalid app %q", appName)
	}
	slot := app.ActiveSlot
	if slot == "" {
		return "", nil // No successful deployment yet.
	}
	if (slot != "blue" && slot != "green") || app.Slots[slot].Release == "" {
		return "", fmt.Errorf("invalid active slot %q for %s", slot, appName)
	}
	dir := path.Join(rootDir, "apps", appName, "slots")
	command := "sh -s -- " + stateShellQuote(dir) + " " + stateShellQuote(slot)
	return remote.RunWithInput(command, strings.NewReader(script))
}
