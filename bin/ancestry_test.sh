#!/usr/bin/env bash
# The release-ancestry step of build.yml, lifted out and run against real git:
# a tag on a commit the default branch holds is accepted, a tag on any other
# commit is refused, and a missing default branch refuses. Offline.
# Run: bash bin/ancestry_test.sh
set -uo pipefail
cd "$(dirname "$0")/.."
wf=$PWD/.github/workflows/build.yml
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
fail=0
ok() { printf 'ok    %s\n' "$1"; }
no() { printf 'FAIL  %s\n' "$1"; fail=1; }
yq -r '.jobs.test.steps[] | select(.name == "Release ancestry*") | .run' "$wf" > "$T/step.sh"
[ -s "$T/step.sh" ] || { echo "FAIL  the ancestry step is not in $wf"; exit 1; }

g() { git -c user.email=a@b -c user.name=n -c commit.gpgsign=false "$@"; }
git init -q -b main "$T/up"
( cd "$T/up" && for i in 1 2 3; do g commit -q --allow-empty -m "c$i" --date="2026-12-0$i T00:00:00"; done
  g tag v1.0.0
  g commit -q --allow-empty -m c4
  g checkout -q -b side && g commit -q --allow-empty -m offbranch && g tag v9.9.9
  g checkout -q main && g commit -q --allow-empty -m c5 )

run() { # run <tag> <default-branch>
  rm -rf "$T/w"; git clone -q --depth 1 --branch "$1" "file://$T/up" "$T/w" 2>/dev/null
  ( cd "$T/w" && GITHUB_SHA=$(git rev-parse HEAD) GITHUB_REF_NAME=$1 DEFAULT_BRANCH=$2 bash "$T/step.sh" > "$T/out" 2>&1 ); echo $?
}
[ "$(run v1.0.0 main)" = 0 ] && ok "a tag on a commit the default branch holds is accepted" || { no "ancestor tag refused"; cat "$T/out"; }
[ "$(run v9.9.9 main)" != 0 ] && grep -q 'not on main' "$T/out" && ok "a tag on an off-branch commit is refused" || { no "off-branch tag accepted"; cat "$T/out"; }
[ "$(run v1.0.0 '')" != 0 ] && ok "no default branch refuses" || no "empty default branch accepted"
[ "$(run v1.0.0 nonesuch)" != 0 ] && ok "an unreadable default branch refuses" || no "missing default branch accepted"
[ "$fail" = 0 ] && echo "ancestry: all cases pass" || { echo "ancestry: FAILED"; exit 1; }
