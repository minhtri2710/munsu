#!/bin/sh
# Build stamped release binaries of one existing semver tag of the repo this script lives in.
# Usage: release.sh <tag> [dist-dir]. The tag must already exist locally; this script never
# creates, moves or pushes a tag. The source is a git archive of the tag, so nothing of the
# checkout reaches the build, and the binaries are stamped with -ldflags -X: buildVersion is the
# tag, buildCommit the tagged commit. Writes <dist-dir>/munsu_<tag>_<os>_<arch> (default dist-dir:
# dist in the repo root) for darwin and linux on amd64 and arm64; an existing binary is replaced.
set -eu
[ $# -ge 1 ] && [ $# -le 2 ] || { echo "usage: release.sh <tag> [dist-dir]" >&2; exit 2; }
TAG=$1
printf %s "$TAG" | grep -Eq '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$' ||
  { echo "release.sh: $TAG is not a semver tag such as v0.1.0" >&2; exit 2; }
M=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
SHA=$(git -C "$M" rev-parse --verify --quiet "refs/tags/$TAG^{commit}") ||
  { echo "release.sh: no tag $TAG; create it yourself with git tag -a $TAG, then rerun" >&2; exit 1; }
DIST=${2:-$M/dist}
mkdir -p "$DIST"
DIST=$(cd "$DIST" && pwd)
SRC=$(mktemp -d "${TMPDIR:-/tmp}/munsu-release.XXXXXXXX")
trap 'rm -rf -- "$SRC"' EXIT
git -C "$M" archive "$SHA" | tar -x -C "$SRC"
PKG=github.com/minhtri2710/munsu/internal/cli
for target in darwin/amd64 darwin/arm64 linux/amd64 linux/arm64; do
  os=${target%/*} arch=${target#*/}
  out=$DIST/munsu_${TAG}_${os}_${arch}
  (cd "$SRC" && CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath \
    -ldflags "-X $PKG.buildVersion=$TAG -X $PKG.buildCommit=$SHA" -o "$out" .)
  echo "$out"
done
