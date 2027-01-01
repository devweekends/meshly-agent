#!/bin/bash
# check-shared-code.sh COMMIT: fail when go.mod names a meshly-control-plane
# whose gateway or shared packages differ from those at COMMIT, its main. A
# release builds the gateway from the version in go.mod, so an old one there
# would put an older gateway on the live site than the one it has.
set -euo pipefail
[ $# = 1 ] || { sed -n '2,5p' "$0" >&2; exit 2; }
cd "$(dirname "$0")/.."
mod=github.com/devweekends/meshly-control-plane
folder() { go mod download -json "$mod@$1" | python3 -c 'import json, sys; print(json.load(sys.stdin)["Dir"])'; }
have=$(go list -m -f '{{.Version}}' "$mod")
old=$(folder "$have")
new=$(folder "$1")
for d in cmd/gateway pkg; do
  diff -rq --exclude='*_test.go' "$old/$d" "$new/$d" || {
    echo "go.mod's meshly-control-plane ($have) is behind its main in $d: run 'go get $mod@${1:0:12}', 'go mod tidy', and merge that before tagging" >&2
    exit 1
  }
done
echo "the gateway and the shared packages match meshly-control-plane ${1:0:7}"
