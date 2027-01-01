#!/bin/bash
# release-files.sh DIST VERSION OUT: gather what package-provider.sh built in
# DIST into the new folder OUT, with SHA256SUMS.txt, ready for a GitHub release.
# It refuses a build that lacks a file or isn't stamped VERSION:
# package-provider.sh only warns when it has no lab kernel, and a release
# without those files would take them off the live site.
set -euo pipefail
[ $# = 3 ] || { sed -n '2,6p' "$0" >&2; exit 2; }
dist=$1 version=$2 out=$3
want="Meshly.zip agent-linux-amd64 agent-linux-arm64
ccloud-linux-amd64 ccloud-linux-arm64 ccloud-macos-amd64 ccloud-macos-arm64 ccloud-windows-amd64.exe
labs-linux-amd64.tar.gz labs-linux-arm64.tar.gz labs-pvm-linux-amd64.tar.gz
meshly-desktop-macos meshly-gateway-amd64 meshly-gateway-arm64"

[ "$(cat "$dist/download/VERSION" 2>/dev/null)" = "$version" ] ||
  { echo "release-files.sh: this build isn't stamped $version" >&2; exit 1; }
# A new file must be named above, or nobody would notice it was left out.
for f in "$dist"/download/*; do
  n=${f##*/}
  [ "$n" = VERSION ] || grep -qxF -- "$n" <<<"${want// /$'\n'}" ||
    { echo "release-files.sh: $n isn't in the list of release files" >&2; exit 1; }
done
mkdir "$out"
for n in $want; do
  f=$dist/download/$n
  [ "$n" != Meshly.zip ] || f=$dist/Meshly.zip
  [ -s "$f" ] || { echo "release-files.sh: the build lacks $n" >&2; exit 1; }
  cp "$f" "$out/$n"
done
list=$(cd "$out" && sha256sum -- *)
printf '%s\n' "$list" >"$out/SHA256SUMS.txt"
echo "$version: $(wc -l <"$out/SHA256SUMS.txt") files"
