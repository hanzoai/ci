#!/usr/bin/env bash
# The job-identity allowlist in build.yml's "Release authorization" step, lifted
# out and run: bare and path-qualified job ids both pass, an id this workflow
# does not define does not. Offline. Run: bash bin/jobid_test.sh
set -uo pipefail
cd "$(dirname "$0")/.."
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
yq -r '.jobs.test.steps[] | select(.name == "Release authorization") | .run' .github/workflows/build.yml > "$T/s.sh"
[ -s "$T/s.sh" ] || { echo "FAIL  step not found"; exit 1; }
fail=0
chk() { # chk <want-rc> <job>
  JOB="$2" HANZO_CI_PR=true GITHUB_EVENT_NAME=push GITHUB_REF=r GITHUB_SHA=s bash "$T/s.sh" >"$T/o" 2>&1; rc=$?
  if { [ "$1" = 0 ] && [ "$rc" = 0 ]; } || { [ "$1" != 0 ] && [ "$rc" != 0 ]; }; then printf 'ok    job=%q\n' "$2"; else printf 'FAIL  job=%q rc=%s\n' "$2" "$rc"; fail=1; fi
}
for j in test test-amd64 test-advisory candidate cicd verify 'caller/cicd' ' cicd ' 'a/b/verify'; do chk 0 "$j"; done
for j in evil 'cicd/x' '' 'cicd2' 'test;id'; do chk 1 "$j"; done
grep -q "github.job (raw)" "$T/s.sh" && echo "ok    the raw value is logged" || { echo "FAIL  raw value not logged"; fail=1; }
[ "$fail" = 0 ] && echo "jobid: all cases pass" || { echo "jobid: FAILED"; exit 1; }
