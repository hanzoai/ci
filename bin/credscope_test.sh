#!/usr/bin/env bash
# Tests that the KMS step of build.yml hands each job only what it runs. The step
# is lifted out of the workflow and run against a stub KMS, once per job role, so
# what is tested is what executes. Offline.
# Run: bash bin/credscope_test.sh
set -uo pipefail
cd "$(dirname "$0")/.."
wf=$PWD/.github/workflows/build.yml
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
fail=0
ok() { printf 'ok    %s\n' "$1"; }
no() { printf 'FAIL  %s\n' "$1"; fail=1; }

yq -r '.jobs.test.steps[] | select(.name == "Fetch credentials from KMS*") | .run' "$wf" > "$T/step.sh"
[ -s "$T/step.sh" ] || { echo "FAIL  the KMS step is not in $wf"; exit 1; }

mkdir -p "$T/bin" "$T/repo"
# A curl that answers the endpoints the step calls and writes -o / -w like curl.
cat > "$T/bin/curl" <<'SH'
#!/usr/bin/env bash
out=; fmt=; url=
while [ $# -gt 0 ]; do
  case "$1" in -o) out=$2; shift 2 ;; -w) fmt=$2; shift 2 ;; -d|-H|-m|--max-time|--data-urlencode|-X) shift 2 ;; http*) url=$1; shift ;; *) shift ;; esac
done
case "$url" in
  */v1/kms/auth/login) body='{"accessToken":"iam-bearer"}' ;;
  */v1/iam/oauth/token) body='{"access_token":"dep-bearer"}' ;;
  */v1/kms/secrets/*) n=${url##*/}; n=${n%%\?*}; body="{\"value\":\"val-$n\"}" ;;
  *) body='{}' ;;
esac
if [ -n "$out" ]; then printf '%s' "$body" > "$out"; [ -z "$fmt" ] || printf '200'; else printf '%s' "$body"; fi
SH
chmod +x "$T/bin/curl"
printf 'images: []\nkms:\n  path: /deploy\n  environment: prod\n' > "$T/repo/hanzo.yml"

run() { # run <role> <release> -> sets GENV, GOUT
  : > "$T/env"; : > "$T/out"
  ( cd "$T/repo" && PATH="$T/bin:$PATH" GITHUB_ENV="$T/env" GITHUB_OUTPUT="$T/out" RUNNER_TEMP="$T" \
      HANZO_CI_ROLE=$1 HANZO_CI_RELEASE=$2 KMS_CLIENT_ID=id KMS_CLIENT_SECRET=sec KMS_ENDPOINT=https://kms.test \
      OWNER=hanzoai EVENT=push ACTIONS_ID_TOKEN_REQUEST_URL= bash "$T/step.sh" > "$T/log" 2>&1 )
  GENV=$(cut -d= -f1 "$T/env" | sort | tr '\n' ' '); GOUT=$(cut -d= -f1 "$T/out" | sort | tr '\n' ' ')
}
has() { case " $1" in *" $2 "*) return 0 ;; esac; return 1; }

run publish true
for v in HANZO_API_TOKEN GHCR_TOKEN PACKAGE_TOKEN REGISTRY_USER REGISTRY_PASSWORD; do
  has "$GENV" "$v" && ok "release publish job exports $v" || no "release publish job exports $v"
done
has "$GENV" HANZO_DEP_TOKEN && no "the dependency identity is never in the job environment" || ok "the dependency identity is never in the job environment"
has "$GOUT" dep && ok "the dependency identity is a step output" || no "the dependency identity is a step output"
grep -q 'mode=deploy' "$T/out" && ok "release publish job runs in deploy mode" || no "release publish job runs in deploy mode"

for case in "publish false" "test false" "test true"; do
  set -- $case; run "$1" "$2"
  [ -z "$GENV" ] && ok "$1 job, release=$2: nothing enters the job environment" || no "$1 job, release=$2 exports: $GENV"
  has "$GOUT" dep && ok "$1 job, release=$2: the dependency identity is a step output" || no "$1 job, release=$2: dependency output missing"
  grep -q 'mode=deploy' "$T/out" && no "$1 job, release=$2 must not run in deploy mode" || ok "$1 job, release=$2 is not deploy mode"
done
if grep -v '^::add-mask::' "$T/log" | grep -q 'val-'; then no "no secret value reaches the log"; else ok "no secret value reaches the log"; fi

[ "$fail" = 0 ] && echo "credscope: all cases pass" || { echo "credscope: FAILED"; exit 1; }
