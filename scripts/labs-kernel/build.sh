#!/bin/bash
# Builds the guest kernel lab machines boot: Firecracker's own guest kernel
# config plus labs.config, everything built in. On arm64 the result is the
# uncompressed Image Firecracker boots there; on x86-64, vmlinux.
#
# Usage: [ARCH=x86_64|arm64] scripts/labs-kernel/build.sh CONFIG OUT [VERSION]
#   CONFIG   Firecracker's guest kernel config for that CPU: the config file
#            (resources/guest_configs/microvm-kernel-ci-ARCH-6.1.config in
#            Firecracker's repository, at the release the tools ship), or
#            one of Firecracker's CI kernels, which carry their config
#            (spec.ccfc.min/firecracker-ci/v1.15/ARCH/vmlinux-6.1.155)
#   OUT      where the kernel goes
#   VERSION  the Linux version to build (default 6.1.155, the one
#            Firecracker's 6.1 config is for)
#   ARCH     the CPU to build for (default: this machine's); another CPU is
#            built with its cross compiler (gcc-x86-64-linux-gnu, or
#            gcc-aarch64-linux-gnu)
# Needs: curl, xz, gcc, make, flex, bison, bc, libelf and libssl headers.
# Downloads the source from cdn.kernel.org once (kept in WORK, default
# ~/labs-kernel) and checks it against kernel.org's sha256sums.asc. Each CPU
# builds in a tree of its own. Takes 5 to 40 minutes, by cores.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
config=$(realpath "$1")
out=$(realpath -m "$2")
version=${3:-6.1.155}
work=${WORK:-$HOME/labs-kernel}

host=$(uname -m)
case "$host" in arm64) host=aarch64 ;; esac
target=${ARCH:-$host}
case "$target" in
x86_64 | amd64) target=x86_64 karch=x86_64 cross=x86_64-linux-gnu- image=vmlinux ;;
aarch64 | arm64) target=aarch64 karch=arm64 cross=aarch64-linux-gnu- image=arch/arm64/boot/Image ;;
*)
	echo "build.sh: no recipe for $target" >&2
	exit 1
	;;
esac
make=(make ARCH="$karch")
if [ "$target" != "$host" ]; then
	command -v "${cross}gcc" >/dev/null || {
		echo "build.sh: building for $target on $host needs ${cross}gcc" >&2
		exit 1
	}
	make+=(CROSS_COMPILE="$cross")
fi

mkdir -p "$work"
cd "$work"
tar="linux-$version.tar.xz"
if [ ! -f "$tar" ]; then
	curl -fsSLO "https://cdn.kernel.org/pub/linux/kernel/v${version%%.*}.x/$tar"
	curl -fsSL -o sha256sums.asc "https://cdn.kernel.org/pub/linux/kernel/v${version%%.*}.x/sha256sums.asc"
	grep " $tar\$" sha256sums.asc | sha256sum -c -
fi
tree="linux-$version-$target"
if [ ! -d "$tree" ]; then
	rm -rf "$tree.tmp"
	mkdir "$tree.tmp"
	tar -xf "$tar" -C "$tree.tmp" --strip-components=1
	mv "$tree.tmp" "$tree"
fi
cd "$tree"

# A CI kernel's config is gzipped between the markers IKCFG_ST and IKCFG_ED;
# a config file is used as it is.
python3 -I - "$config" .config <<'PY'
import gzip, sys
b = open(sys.argv[1], "rb").read()
start = b.find(b"IKCFG_ST") + 8
end = b.find(b"IKCFG_ED", start)
if start >= 8 and end >= 0:
    b = gzip.decompress(b[start:end])
elif b"\nCONFIG_" not in b:
    sys.exit("neither a kernel config nor a kernel with one: " + sys.argv[1])
open(sys.argv[2], "wb").write(b)
PY
grep -E '^CONFIG_[A-Z0-9_]+=' "$here/labs.config" | while IFS='=' read -r key value; do
	scripts/config --set-val "${key#CONFIG_}" "$value"
done
"${make[@]}" olddefconfig >/dev/null
missing=$(grep -E '^CONFIG_[A-Z0-9_]+=' "$here/labs.config" | cut -d= -f1 | while read -r key; do
	grep -q "^$key=y" .config || echo "${key#CONFIG_}"
done)
[ -z "$missing" ] || echo "build.sh: not set after olddefconfig (a dependency is off): $missing" >&2

"${make[@]}" -j"$(nproc)" "${image##*/}" >/dev/null
cp "$image" "$out"
echo "built $out for $target ($(du -h "$out" | cut -f1))"
