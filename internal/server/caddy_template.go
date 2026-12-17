package server

import (
	"fmt"
	"strings"
)

// WriteCaddyHandleTemplate saves the template for rollback.
func WriteCaddyHandleTemplate(client stateRemote, rootDir, appName, slot, template string) error {
	path := fmt.Sprintf("%s/apps/%s/slots/%s/.verna/caddy-handle-template.json", rootDir, appName, slot)
	return writeReleaseMetadata(client, path, template+"\n", "")
}

// Keep generated files private from creation, including on older releases
// whose metadata directories may be world-readable.
func writeReleaseMetadata(client stateRemote, path, content, group string) error {
	cmd := "set -- " + stateShellQuote(path) + " " + stateShellQuote(group) + `
set -eu
umask 022
mkdir -p -- "${1%/*}"
tmp=$(mktemp "$1.XXXXXXXX")
trap 'rm -f -- "$tmp"' EXIT
cat > "$tmp"
if [ -n "$2" ]; then
    chgrp -- "$2" "$tmp"
    chmod 0640 "$tmp"
fi
mv -fT -- "$tmp" "$1"
`
	_, err := client.RunWithInput(cmd, strings.NewReader(content))
	return err
}
