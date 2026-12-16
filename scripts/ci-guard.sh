#!/bin/bash
# The worm guard: fails if this checkout shows the signs of the worm that hit
# Meshly's repository on 2026-10-21 and again on 2026-11-10 (see
# docs/incidents/2026-10-21-repository-malware.md in meshly-control-plane). Both times forged commits
# hid code that ran on a developer's machine: an auto-run task in .vscode/, or
# npm scripts and build configs that fetched and ran code, hidden after long
# runs of spaces. This repository has no npm package, so only the checks
# that apply to any repository are here; meshly-frontend and meshly-sdk run
# the npm checks too. Run it yourself after every pull:
#
#   bash scripts/ci-guard.sh
#
# If a change it flags is intended (say, a new npm script), change the
# expectation below in the same pull request, so a reviewer sees both.
set -u
cd "$(git rev-parse --show-toplevel)" || exit 2
failed=0
problem() {
	echo "ci-guard: $*" >&2
	failed=1
}

# 1. Files the worm planted. Only tracked files count: a .vscode/ of your own
# that git ignores is fine.
planted=$(git ls-files -- '.vscode/*' 'web/init' '*.lkf' '.env' '*/.env' 'config.bat' '*/config.bat')
[ -n "$planted" ] && problem "files the worm planted are in the repository:"$'\n'"$planted"

# 5. Code hidden after a long run of spaces, off the right edge of an editor
# (the worm's web/init hid about 12,000 characters after 774 spaces). Built
# assets and lock files are left out: they are machine-made.
padded=$(git grep -InE ' {150,}' -- . ':!internal/cp/ui/assets/' ':!web/package-lock.json' ':!go.sum' | cut -c1-120)
[ -n "$padded" ] && problem "lines with 150 or more spaces in a row (code hidden off screen?):"$'\n'"$padded"

# 6. The October payload's own marks, anywhere outside the incident reports.
marks=$(git grep -InE "global\[.!.\]|rmcej%otb%" -- . ':!docs/' ':!scripts/ci-guard.sh' | cut -c1-120)
[ -n "$marks" ] && problem "the worm's marks:"$'\n'"$marks"

if [ "$failed" -ne 0 ]; then
	echo "ci-guard: FAILED. Do not run npm in this checkout. If this came from a pull, tell the team." >&2
	exit 1
fi
echo "ci-guard: no signs of the worm"
