#!/bin/bash
# Packs what an x86-64 server whose /dev/kvm is PVM's (meshly-control-plane docs/labs-pvm.md) needs
# to run Edorax's labs: Cloud Hypervisor, the PVM lab kernel and the guest
# agent, with their SHA256SUMS and VERSIONS, as labs-pvm-linux-amd64.tar.gz.
# sudo meshly labs pvm downloads it from the control plane and unpacks it into
# the agent's state folder (labs-pvm/), where the agent finds it. A bundle of
# its own, beside labs-linux-amd64.tar.gz: Firecracker can't restore a PVM
# machine's snapshot, and older meshly CLIs know only the bundles they knew.
#
# Usage: scripts/labs-pvm-tools.sh KERNEL OUT [CLOUD_HYPERVISOR]
#   KERNEL            the PVM lab kernel (PVM=1 scripts/labs-kernel/build.sh)
#   OUT               the bundle, e.g. dist/download/labs-pvm-linux-amd64.tar.gz
#   CLOUD_HYPERVISOR  Cloud Hypervisor's static x86-64 binary (default: the
#                     pinned release, downloaded from GitHub), checked against
#                     its pinned SHA-256 either way
set -euo pipefail
cd "$(dirname "$0")/.."
[ $# -ge 2 ] || { sed -n '10,15p' "$0" >&2; exit 2; }
kernel=$1
out=$2
ch=${3:-}
# Cloud Hypervisor: the release the PVM tools ship, and its static x86-64
# binary's SHA-256.
chver=v55.0
chsum=ce7133bf535ed5a4e2a63ea1f26025445a5b1241f73ddfb81ff2fbcb2e803a59
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/tools"
if [ -z "$ch" ]; then
	ch="$work/cloud-hypervisor-static"
	curl -fsSL -o "$ch" "https://github.com/cloud-hypervisor/cloud-hypervisor/releases/download/$chver/cloud-hypervisor-static"
fi
# -trimpath -buildvcs=false: no commit or build folder stamped in. Go still
# writes the versions of the modules it builds from, so prepared labs are keyed
# on what labguest is made of (scripts/labguest-code.sh, "labguest code" in
# VERSIONS), not on its bytes: servers keep their prepared labs across releases
# that don't change the guest agent's code, go.mod bumps included.
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags "-s -w" -o "$work/tools/labguest" ./cmd/labguest
commit=$(git rev-parse --short=12 HEAD 2>/dev/null || echo unknown)
code=$(bash scripts/labguest-code.sh amd64)
python3 -I - "$ch" "$chver" "$chsum" "$kernel" "$work/tools" "$out" "$commit" "$code" <<'PY'
import gzip, hashlib, io, os, shutil, sys, tarfile
ch, chver, chsum, kernel, tools, out, commit, code = sys.argv[1:]

def sha256(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for b in iter(lambda: f.read(1 << 20), b""):
            h.update(b)
    return h.hexdigest()

got = sha256(ch)
if got != chsum:
    sys.exit(f"labs-pvm-tools.sh: {ch} has SHA-256 {got}, not the pinned {chsum} (Cloud Hypervisor {chver})")
shutil.copyfile(ch, os.path.join(tools, "cloud-hypervisor"))
versions = [f"cloud-hypervisor {chver} (cloud-hypervisor-static, SHA-256 {chsum})"]
# The kernel must be an x86-64 ELF vmlinux built as a PVM guest: one without
# CONFIG_PVM_GUEST would stop at its first instruction in ring 3.
with open(kernel, "rb") as f:
    head = f.read(64)
    body = f.read()
if not (head[:4] == b"\x7fELF" and int.from_bytes(head[18:20], "little") == 0x3E):
    sys.exit(f"labs-pvm-tools.sh: {kernel} is not an x86-64 vmlinux")
if b"arch/x86/kernel/pvm.c" not in body:
    sys.exit(f"labs-pvm-tools.sh: {kernel} is not built as a PVM guest (PVM=1 scripts/labs-kernel/build.sh)")
shutil.copyfile(kernel, os.path.join(tools, "vmlinux"))
versions.append(f"kernel {os.path.basename(kernel)} (PVM=1 scripts/labs-kernel/build.sh)")
versions.append(f"labguest {commit}")
versions.append(f"labguest code {code}")

names = ["cloud-hypervisor", "vmlinux", "labguest"]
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
            info.mode = 0o755 if name in ("cloud-hypervisor", "labguest") else 0o644
            t.addfile(info, io.BytesIO(files[name]))
os.replace(out + ".tmp", out)
print(f"{out}: {os.path.getsize(out) / 1048576:.1f} MB")
print(sums, end="")
PY
