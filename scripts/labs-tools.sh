#!/bin/bash
# Packs the lab tools a machine needs to run Edorax's labs: the Firecracker
# binary and its jailer, the lab kernel and the guest agent, with their
# SHA256SUMS and VERSIONS, as labs-linux-ARCH.tar.gz. The installers unpack it
# into the agent's state folder (labs-tools/), where the agent finds it: meshly
# join downloads it from the control plane, and the Meshly app's install-agent.sh
# takes it from Meshly.zip on Windows and from the control plane in a Mac's VM.
#
# Usage: scripts/labs-tools.sh ARCH KERNEL OUT [FIRECRACKER]
#   ARCH         amd64 or arm64
#   KERNEL       the lab kernel for that CPU (scripts/labs-kernel/build.sh)
#   OUT          the bundle, e.g. dist/download/labs-linux-amd64.tar.gz
#   FIRECRACKER  Firecracker's release tarball for that CPU (default: the
#                pinned release, downloaded from GitHub), checked against
#                its pinned SHA-256; or, for development only, a firecracker
#                binary, taken as it is, with the jailer beside it (jailer)
set -euo pipefail
cd "$(dirname "$0")/.."
[ $# -ge 3 ] || { sed -n '9,16p' "$0" >&2; exit 2; }
arch=$1
kernel=$2
out=$3
fc=${4:-}
# Firecracker: the release the lab tools ship, and its tarballs' SHA-256 as
# GitHub's release lists them.
fcver=v1.18.0
case $arch in
amd64) fcarch=x86_64 fcsum=1ac8eec866dd5eea14efecf6323e22b23eea24054545338a5b34bc5bca6623cd ;;
arm64) fcarch=aarch64 fcsum=2a6130ff0338901ff9d7fbd73ce046c6b1c6123889dc84a34d678aa53bd0c0c2 ;;
*)
	echo "labs-tools.sh: ARCH is amd64 or arm64, not $arch" >&2
	exit 2
	;;
esac
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/tools"
if [ -z "$fc" ]; then
	fc="$work/firecracker-$fcver-$fcarch.tgz"
	curl -fsSL -o "$fc" "https://github.com/firecracker-microvm/firecracker/releases/download/$fcver/firecracker-$fcver-$fcarch.tgz"
fi
# -trimpath -buildvcs=false: no commit or build folder stamped in. Go still
# writes the versions of the modules it builds from, so prepared labs are keyed
# on what labguest is made of (scripts/labguest-code.sh, "labguest code" in
# VERSIONS), not on its bytes: servers keep their prepared labs across releases
# that don't change the guest agent's code, go.mod bumps included.
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -buildvcs=false -ldflags "-s -w" -o "$work/tools/labguest" ./cmd/labguest
commit=$(git rev-parse --short=12 HEAD 2>/dev/null || echo unknown)
code=$(bash scripts/labguest-code.sh "$arch")
python3 -I - "$fc" "$fcver" "$fcarch" "$fcsum" "$kernel" "$work/tools" "$out" "$commit" "$code" <<'PY'
import gzip, hashlib, io, os, shutil, sys, tarfile
fc, fcver, fcarch, fcsum, kernel, tools, out, commit, code = sys.argv[1:]

def sha256(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for b in iter(lambda: f.read(1 << 20), b""):
            h.update(b)
    return h.hexdigest()

versions = []
if fc.endswith(".tgz"):
    got = sha256(fc)
    if got != fcsum:
        sys.exit(f"labs-tools.sh: {fc} has SHA-256 {got}, not the pinned {fcsum}")
    with tarfile.open(fc) as t:
        for name in ("firecracker", "jailer"):
            member = f"release-{fcver}-{fcarch}/{name}-{fcver}-{fcarch}"
            with t.extractfile(member) as src, open(os.path.join(tools, name), "wb") as dst:
                shutil.copyfileobj(src, dst)
    versions.append(f"firecracker and jailer {fcver} ({os.path.basename(fc)}, SHA-256 {fcsum})")
else:
    shutil.copyfile(fc, os.path.join(tools, "firecracker"))
    shutil.copyfile(os.path.join(os.path.dirname(fc), "jailer"), os.path.join(tools, "jailer"))
    versions.append(f"firecracker {os.path.basename(fc)} and the jailer beside it (given as binaries: development only)")
# The kernel must be for this CPU: an x86-64 ELF vmlinux, or an arm64 Image
# ("ARM\x64" at 0x38). Both are called vmlinux in the bundle, so a mix-up would
# only show at the first lab's boot.
with open(kernel, "rb") as f:
    head = f.read(64)
if fcarch == "x86_64":
    right = head[:4] == b"\x7fELF" and int.from_bytes(head[18:20], "little") == 0x3E
else:
    right = head[0x38:0x3C] == b"ARM\x64"
if not right:
    sys.exit(f"labs-tools.sh: {kernel} is not a lab kernel for {fcarch}")
shutil.copyfile(kernel, os.path.join(tools, "vmlinux"))
versions.append(f"kernel {os.path.basename(kernel)} (scripts/labs-kernel/build.sh)")
versions.append(f"labguest {commit}")
versions.append(f"labguest code {code}")

names = ["firecracker", "jailer", "vmlinux", "labguest"]
sums = "".join(f"{sha256(os.path.join(tools, n))}  {n}\n" for n in names)
files = {n: open(os.path.join(tools, n), "rb").read() for n in names}
files["SHA256SUMS"] = sums.encode()
files["VERSIONS"] = ("\n".join(versions) + "\n").encode()

# The same inputs make the same bundle: names sorted, no times or owners.
os.makedirs(os.path.dirname(os.path.abspath(out)), exist_ok=True)
with open(out + ".tmp", "wb") as raw:
    with gzip.GzipFile(fileobj=raw, mode="wb", mtime=0) as gz, tarfile.open(fileobj=gz, mode="w", format=tarfile.PAX_FORMAT) as t:
        for name in sorted(files):
            info = tarfile.TarInfo(name)
            info.size, info.mtime, info.uid, info.gid = len(files[name]), 0, 0, 0
            info.mode = 0o755 if name in ("firecracker", "jailer", "labguest") else 0o644
            t.addfile(info, io.BytesIO(files[name]))
os.replace(out + ".tmp", out)
print(f"{out}: {os.path.getsize(out) / 1048576:.1f} MB")
print(sums, end="")
PY
