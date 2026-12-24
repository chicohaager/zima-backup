#!/bin/bash
# Build the Sync & Backup sysext for ZimaOS.
#   ./build.sh [amd64|arm64]      (default: amd64)
# Produces zbackup-<arch>.raw next to this script and prints its sha256.
# The sysext image must be installed as zbackup.raw (the name has to match
# extension-release.zbackup); the arch suffix is for the release listing.
set -euo pipefail
cd "$(dirname "$0")"

ARCH="${1:-amd64}"
case "$ARCH" in
  amd64|arm64) ;;
  *) echo "unsupported arch: $ARCH (amd64|arm64)" >&2; exit 2 ;;
esac

# Packaging is lintux-modkit's sysext/build-sysext.sh (extension-release, -all-root, reproducible
# timestamps, unit lint). CI checks lintux-modkit out and sets LINTUX_MODKIT.
MODKIT="${LINTUX_MODKIT:-../lintux-modkit}"
[ -f "$MODKIT/sysext/build-sysext.sh" ] || { echo "lintux-modkit not found at $MODKIT (set LINTUX_MODKIT)" >&2; exit 1; }
VERSION=$(sed -n 's/^\s*version\s*=\s*"\(.*\)".*/\1/p' cmd/zbackupd/main.go)
[ -n "$VERSION" ] || { echo "version not found" >&2; exit 1; }
OUT="zbackup-${ARCH}.raw"

echo "zbackup v${VERSION} linux/${ARCH}"
# The manifest carries the version too; ZimaOS reads it there. Kept in step like the frontend's ?v=.
MANIFEST=raw/usr/share/casaos/modules/zbackup.json
sed -i -E "s/^(  \"version\": \")[^\"]*\"/\1v${VERSION}\"/" "$MANIFEST"
grep -q "^  \"version\": \"v${VERSION}\",\$" "$MANIFEST" \
  || { echo "$MANIFEST has no \"version\": \"v$VERSION\" line" >&2; exit 1; }
python3 tools/check-i18n.py
# cache-buster: the shell caches module assets aggressively, the version pins them
sed -i -E "s/(styles\.css|app\.js|i18n\.js|wordlist\.js)\?v=[0-9A-Za-z.-]+/\1?v=${VERSION}/g" raw/usr/share/casaos/www/modules/zbackup/index.html
# -buildvcs=false: without it Go stamps the commit, its time and "+dirty" (any untracked file, in CI the
# .lintux-modkit checkout) into the binary, so the CI image of a release differed from the local build
# that was tested (measured 2026-10-26, v0.3.4/v0.3.5).
CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" go build -trimpath -buildvcs=false -ldflags="-s -w" -o raw/usr/bin/zbackupd ./cmd/zbackupd/
BUILDINFO=$(go version -m raw/usr/bin/zbackupd)
if grep -q "vcs\." <<<"$BUILDINFO"; then
  echo "raw/usr/bin/zbackupd carries VCS build info (go build without -buildvcs=false?): CI and local builds would differ" >&2; exit 1
fi
# restic of the target architecture goes into a copy of raw/ only: the tests run
# raw/usr/libexec/zbackup/restic, and an arm64 build used to leave arm64 restic there.
ROOTFS=$(mktemp -d)
trap 'rm -rf "$ROOTFS"' EXIT
cp -a raw/. "$ROOTFS/"
tools/fetch-restic.sh "$ARCH" "$ROOTFS/usr/libexec/zbackup/restic"
# The copy is no git checkout: take the timestamp from the repository, as build-sysext.sh would.
SOURCE_DATE_EPOCH="${SOURCE_DATE_EPOCH:-$(git log -1 --format=%ct 2>/dev/null || echo 0)}"
export SOURCE_DATE_EPOCH
# Writes extension-release (ARCHITECTURE, SYSEXT_VERSION_ID) into its own copy.
sh "$MODKIT/sysext/build-sysext.sh" zbackup "$ROOTFS" "$ARCH" . "$VERSION"
# An older build-sysext.sh ignores the version argument: refuse an image without it.
RELEASE=$(unsquashfs -cat "$OUT" usr/lib/extension-release.d/extension-release.zbackup)
grep -qx "SYSEXT_VERSION_ID=$VERSION" <<<"$RELEASE" \
  || { echo "$OUT has no SYSEXT_VERSION_ID=$VERSION - lintux-modkit too old?" >&2; exit 1; }
cat "$OUT.sha256"
