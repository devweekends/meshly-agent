#!/bin/bash
# Fetches the kernel tree PVM lab kernels are built from (build.sh with PVM=1,
# SOURCE=DIR): cocoonstack's mirror of virt-pvm/linux, branch pvm-612 (Linux
# 6.12 LTS), at the commit cocoonstack's PVM host kernel packages are built
# from (their release v0.1.0, which meshly labs pvm installs), so the guest
# and the host kernels match. One commit, without its history: about 270 MB.
#
# Usage: scripts/labs-kernel/pvm-source.sh DIR
set -euo pipefail
dir=${1:?usage: pvm-source.sh DIR}
repo=https://github.com/cocoonstack/linux-pvm.git
commit=91e9c9be4472756890844b2c982d7c72252dbfe6 # cocoonstack/pvm kernel.pin, v0.1.0
mkdir -p "$dir"
cd "$dir"
[ -d .git ] || git init -q
git remote get-url origin >/dev/null 2>&1 || git remote add origin "$repo"
if [ "$(git rev-parse -q --verify HEAD 2>/dev/null)" != "$commit" ]; then
	git fetch -q --depth 1 origin "$commit"
	git checkout -q --detach "$commit"
fi
echo "$dir: $(git log -1 --format='%h %s')"
