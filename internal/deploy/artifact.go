package deploy

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// GenerateReleaseID produces a release identifier from a timestamp and the SHA-256 of a tarball.
// Format: "20060102T150405Z-<first 12 hex chars of sha256>".
func GenerateReleaseID(t time.Time, tarballPath string) (string, error) {
	f, err := os.Open(tarballPath)
	if err != nil {
		return "", fmt.Errorf("opening tarball for hashing: %w", err)
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("hashing tarball: %w", err)
	}

	ts := t.UTC().Format("20060102T150405Z")
	hash := hex.EncodeToString(h.Sum(nil))[:12]
	return ts + "-" + hash, nil
}

func unpackReleaseCommand(dest, owner string) string {
	quote := func(s string) string {
		return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
	}
	return "set -- " + quote(dest) + " " + quote(owner) + "\n" + unpackRelease
}

// unpackRelease receives the archive on stdin, the destination in $1 and
// root:<app group> in $2. Keep a private parent around the extracted tree:
// tar can restore even the mode of "." from the archive.
const unpackRelease = `set -eu
dest=$1
stage=$(mktemp -d "${dest%/*}/.unpack.XXXXXXXX")
trap 'rm -rf -- "$stage"' EXIT
tree=$stage/release
mkdir "$tree"
cat > "$stage/artifact.tar.gz"
tar --no-same-owner --same-permissions -xzf "$stage/artifact.tar.gz" -C "$tree"

if [ -e "$tree/.verna" ] || [ -L "$tree/.verna" ]; then
    echo ".verna is reserved for release metadata" >&2
    exit 1
fi

# Do not follow symlinks when applying ownership or modes. Preserve public
# read/execute bits and grant the app group access to private artifacts.
chown -hR -- "$2" "$tree"
chmod -R u+rwX,g+rX,go-w,a-st "$tree"

# A release link must still resolve within the tree after the move.
find "$tree" -type l -exec sh -ec '
    base=$1
    shift
    for link do
        case $(readlink -- "$link") in
            /*) echo "absolute symlink in release: $link" >&2; exit 1 ;;
        esac
        target=$(realpath -e -- "$link")
        case "$target" in
            "$base"|"$base"/*) ;;
            *) echo "symlink outside release: $link" >&2; exit 1 ;;
        esac
    done
' sh "$tree" {} +

if [ -e "$dest" ] || [ -L "$dest" ]; then
    echo "release already exists" >&2
    exit 1
fi
mv -T -- "$tree" "$dest"
`
