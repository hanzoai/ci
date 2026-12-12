#!/usr/bin/env bash
# Tests for bin/gomodroute and bin/gitrewrite. Offline: the proxy is a file://
# tree, "GitHub" is a bare repo behind a git insteadOf. Run: bash bin/gomodroute_test.sh
set -uo pipefail
cd "$(dirname "$0")/.."
R="$PWD/bin/gomodroute"; L="$PWD/bin/gitrewrite"
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
fail=0
ok() { printf 'ok    %s\n' "$1"; }
no() { printf 'FAIL  %s\n' "$1"; fail=1; }
mkdir -p "$tmp/proxy/github.com/luxfi/onproxy/@v" "$tmp/gh"
echo '{}' > "$tmp/proxy/github.com/luxfi/onproxy/@v/v1.0.0.info"
git init -q --bare "$tmp/gh/anon.git"
w="$tmp/w"; git init -q "$w"; ( cd "$w" && git -c user.email=a@b -c user.name=n commit -q --allow-empty -m x && git tag v1.0.0 && git push -q "$tmp/gh/anon.git" HEAD:refs/heads/main v1.0.0 )
gc="$tmp/gitconfig"
printf '[url "file://%s/gh/anon.git"]\n\tinsteadOf = https://github.com/luxfi/anon.git\n' "$tmp" > "$gc"
printf 'module x\n\nrequire (\n\tgithub.com/luxfi/onproxy v1.0.0\n\tgithub.com/luxfi/anon v1.0.0\n)\n' > "$tmp/go.mod"
run() { GIT_CONFIG_GLOBAL="$gc" GIT_CONFIG_NOSYSTEM=1 GOPROXY="file://$tmp/proxy" "$@"; }

: > "$tmp/out.cfg"
out=$(run bash "$R" "$tmp/go.mod" "$tmp/out.cfg" 2>"$tmp/err"); rc=$?
[ "$rc" = 0 ] && [ "$out" = "GOPRIVATE=github.com/luxfi/anon" ] && ok "proxy module untouched; anonymous GitHub module direct, no rewrite" || no "anonymous case rc=$rc out=$out"
[ ! -s "$tmp/out.cfg" ] && ok "no git config written when nothing needs a rewrite" || no "config written"

printf 'module x\n\nrequire github.com/luxfi/hidden v1.0.0\n' > "$tmp/hidden.mod"
: > "$tmp/out.cfg"
out=$(run bash "$R" "$tmp/hidden.mod" "$tmp/out.cfg" 2>"$tmp/err"); rc=$?
[ "$rc" = 1 ] && grep -q 'github.com/luxfi/hidden@v1.0.0' "$tmp/err" && ok "unreachable module with no dependency credential refuses, naming it" || no "refusal rc=$rc: $(cat "$tmp/err")"

: > "$tmp/out.cfg"
out=$(HANZO_DEP_TOKEN=s3cr3t-token run bash "$R" "$tmp/hidden.mod" "$tmp/out.cfg" 2>"$tmp/err"); rc=$?
[ "$rc" = 0 ] && grep -qF 'insteadOf = https://github.com/luxfi/hidden' "$tmp/out.cfg" && grep -q 'extraheader = Authorization: Basic' "$tmp/out.cfg" \
  && ok "unreachable module with a credential gets a per-repo rewrite and extraheader" || no "route rc=$rc"
! grep -q 's3cr3t-token' "$tmp/out.cfg" "$tmp/err" && [ "$out" = "GOPRIVATE=github.com/luxfi/hidden" ] && ok "token appears in no output, URL or error (config holds it base64 in a header)" || no "token leaked"
[ "$(grep -c insteadOf "$tmp/out.cfg")" = 1 ] && ok "one repo rewritten, not the owner" || no "rewrite is wider than one repo"

mkdir "$tmp/d"; printf 'RUN git config --global url."https://forge.hanzo.ai/luxfi/".insteadOf "https://github.com/luxfi/"\n' > "$tmp/d/Dockerfile"
bash "$L" "$tmp/d" >/dev/null 2>&1 && no "gitrewrite accepted a credential-less forge rewrite" || ok "gitrewrite refuses a credential-less forge rewrite"
printf 'RUN git config --global url."https://x:$(cat /run/secrets/t)@git.hanzo.ai/luxfi/".insteadOf "https://github.com/luxfi/"\n' > "$tmp/d/Dockerfile"
bash "$L" "$tmp/d" >/dev/null 2>&1 && ok "gitrewrite accepts a credentialed rewrite" || no "gitrewrite refused a credentialed rewrite"
printf 'RUN git config --global url."https://x-access-token:$(cat /run/secrets/t)@github.com/hanzoai/".insteadOf "https://forge.hanzo.ai/hanzoai/"\n' > "$tmp/d/Dockerfile"
bash "$L" "$tmp/d" >/dev/null 2>&1 && ok "gitrewrite accepts a rewrite FROM the forge to GitHub" || no "gitrewrite refused a forge-to-GitHub rewrite"
printf '  GIT_CONFIG_KEY_0: "url.https://git.hanzo.ai/luxfi/.insteadOf"\n' > "$tmp/d/Dockerfile"
bash "$L" "$tmp/d" >/dev/null 2>&1 && ok "gitrewrite accepts a process-scoped GIT_CONFIG_COUNT rewrite" || no "gitrewrite refused a process-scoped rewrite"
exit $fail
