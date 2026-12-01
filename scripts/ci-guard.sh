#!/bin/bash
# The worm guard: fails if this checkout shows the signs of the worm that hit
# this repository on 2026-10-21 and again on 2026-11-10 (see
# docs/incidents/2026-10-21-repository-malware.md). Both times forged commits
# hid code that ran on a developer's machine: an auto-run task in .vscode/, or
# npm scripts and build configs that fetched and ran code, hidden after long
# runs of spaces. CI runs this before anything installs or runs npm. Run it
# yourself after every pull, before npm install, npm run dev or npm run build:
#
#   bash scripts/ci-guard.sh
#
# If a change it flags is intended (say, a new npm script), change the
# expectation below in the same pull request, so a reviewer sees both.
set -u
cd "$(git rev-parse --show-toplevel)" || exit 2
# Checks 2 and 3 are Python. On Windows, python3 can be the Microsoft Store's
# stand-in, which runs nothing: the guard then passed without checking the npm
# scripts or the lock file (seen 2026-11-15). Run the guard in WSL there.
if [ "$(python3 -c 'print("ok")' 2>/dev/null)" != "ok" ]; then
	echo "ci-guard: python3 doesn't run here, so the npm checks can't: run this in WSL or Linux (bash scripts/ci-guard.sh)" >&2
	exit 2
fi
failed=0
problem() {
	echo "ci-guard: $*" >&2
	failed=1
}

# 1. Files the worm planted. Only tracked files count: a .vscode/ of your own
# that git ignores is fine.
planted=$(git ls-files -- '.vscode/*' 'web/init' '*.lkf' '.env' '*/.env' 'config.bat' '*/config.bat')
[ -n "$planted" ] && problem "files the worm planted are in the repository:"$'\n'"$planted"

# 2. The dashboard's npm scripts, exactly. The worm made "dev" and "build" run
# its own file first (node init && vite).
python3 -I - web/package.json <<'PY' || failed=1
import json, sys
want = {"dev": "vite", "build": "tsc -b && vite build", "typecheck": "tsc -b"}
got = json.load(open(sys.argv[1])).get("scripts", {})
if got != want:
    print(f"ci-guard: web/package.json scripts are {got}, expected {want}", file=sys.stderr)
    sys.exit(1)
PY

# 3. The lock file: every package from the npm registry with an integrity
# hash, and install scripts only from packages known to need them.
python3 -I - web/package-lock.json <<'PY' || failed=1
import json, sys
allowed_scripts = {"esbuild", "fsevents"}
bad = []
for path, p in json.load(open(sys.argv[1])).get("packages", {}).items():
    if not path or p.get("link") or p.get("inBundle"):
        continue
    name = path.rsplit("node_modules/", 1)[-1]
    if not str(p.get("resolved", "")).startswith("https://registry.npmjs.org/"):
        bad.append(f"{name} comes from {p.get('resolved')!r}, not registry.npmjs.org")
    if not p.get("integrity"):
        bad.append(f"{name} has no integrity hash")
    if p.get("hasInstallScript") and name not in allowed_scripts:
        bad.append(f"{name} runs an install script")
for b in bad:
    print("ci-guard: web/package-lock.json: " + b, file=sys.stderr)
sys.exit(1 if bad else 0)
PY

# 3b. The same two checks for the labs SDK (sdk/labs-js): no dependencies at
# run time, and nothing it installs runs a script.
python3 -I - sdk/labs-js/package.json <<'PY' || failed=1
import json, sys
want = {"build": "tsc -p .", "typecheck": "tsc -p . --noEmit && tsc -p tsconfig.test.json", "test": "node --test test/*.test.ts"}
pkg = json.load(open(sys.argv[1]))
got = pkg.get("scripts", {})
if got != want:
    print(f"ci-guard: sdk/labs-js/package.json scripts are {got}, expected {want}", file=sys.stderr)
    sys.exit(1)
if pkg.get("dependencies"):
    print(f"ci-guard: sdk/labs-js/package.json has run-time dependencies {pkg['dependencies']}, expected none", file=sys.stderr)
    sys.exit(1)
PY
python3 -I - sdk/labs-js/package-lock.json <<'PY' || failed=1
import json, sys
bad = []
for path, p in json.load(open(sys.argv[1])).get("packages", {}).items():
    if not path or p.get("link") or p.get("inBundle"):
        continue
    name = path.rsplit("node_modules/", 1)[-1]
    if not str(p.get("resolved", "")).startswith("https://registry.npmjs.org/"):
        bad.append(f"{name} comes from {p.get('resolved')!r}, not registry.npmjs.org")
    if not p.get("integrity"):
        bad.append(f"{name} has no integrity hash")
    if p.get("hasInstallScript"):
        bad.append(f"{name} runs an install script")
for b in bad:
    print("ci-guard: sdk/labs-js/package-lock.json: " + b, file=sys.stderr)
sys.exit(1 if bad else 0)
PY

# 4. Build configs that run code: the worm's vite.config.ts decoded an address
# (atob), fetched code and ran it (eval).
configs=$(git ls-files -- 'web/*.config.*' 'web/*.cjs' 'web/*.mjs' 'sdk/*.config.*' 'sdk/*.cjs' 'sdk/*.mjs')
if [ -n "$configs" ]; then
	hits=$(grep -nE 'eval[[:space:]]*\(|atob[[:space:]]*\(|new[[:space:]]+Function[[:space:]]*\(|child_process|fromCharCode[[:space:]]*\(' $configs)
	[ -n "$hits" ] && problem "a build config runs code:"$'\n'"$hits"
fi

# 5. Code hidden after a long run of spaces, off the right edge of an editor
# (the worm's web/init hid about 12,000 characters after 774 spaces). Built
# assets and lock files are left out: they are machine-made.
padded=$(git grep -InE ' {150,}' -- . ':!internal/cp/ui/assets/' ':!web/package-lock.json' ':!go.sum' | cut -c1-120)
[ -n "$padded" ] && problem "lines with 150 or more spaces in a row (code hidden off screen?):"$'\n'"$padded"

# 6. The October payload's own marks, anywhere outside the incident reports.
marks=$(git grep -InE "global\[.!.\]|rmcej%otb%" -- . ':!docs/' ':!scripts/ci-guard.sh' | cut -c1-120)
[ -n "$marks" ] && problem "the worm's marks:"$'\n'"$marks"

if [ "$failed" -ne 0 ]; then
	echo "ci-guard: FAILED. Do not run npm in this checkout. If this came from a pull, tell the team; see docs/incidents/." >&2
	exit 1
fi
echo "ci-guard: no signs of the worm"
