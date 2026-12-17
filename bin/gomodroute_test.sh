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
mkdir -p "$tmp/gh/luxfi" "$tmp/factory/luxfi"; git init -q --bare "$tmp/gh/luxfi/anon.git"
w="$tmp/w"; git init -q "$w"; ( cd "$w" && git -c user.email=a@b -c user.name=n commit -q --allow-empty -m x && git tag v1.0.0 && git push -q "$tmp/gh/luxfi/anon.git" HEAD:refs/heads/main v1.0.0 )
gc="$tmp/gitconfig"
: > "$gc"
printf 'module x\n\nrequire (\n\tgithub.com/luxfi/onproxy v1.0.0\n\tgithub.com/luxfi/anon v1.0.0\n)\n' > "$tmp/go.mod"
cp -R "$tmp/gh/luxfi/anon.git" "$tmp/factory/luxfi/both.git"; cp -R "$tmp/gh/luxfi/anon.git" "$tmp/gh/luxfi/both.git"; cp -R "$tmp/gh/luxfi/anon.git" "$tmp/factory/luxfi/factoryonly.git"
run() { HANZO_FACTORY_ORIGIN="file://$tmp/factory" HANZO_GIT_ORIGIN="file://$tmp/gh" GIT_CONFIG_GLOBAL="$gc" GIT_CONFIG_NOSYSTEM=1 GOPROXY="file://$tmp/proxy" "$@"; }

: > "$tmp/out.cfg"
out=$(run bash "$R" "$tmp/go.mod" "$tmp/out.cfg" 2>"$tmp/err"); rc=$?
[ "$rc" = 0 ] && [ "$out" = "GOPRIVATE=github.com/luxfi/anon" ] && ok "proxy module untouched; anonymous GitHub module direct, no rewrite" || no "anonymous case rc=$rc out=$out"
[ ! -s "$tmp/out.cfg" ] && ok "no git config written when nothing needs a rewrite" || no "config written"

for m in factoryonly both; do
  printf 'module x\n\nrequire github.com/luxfi/%s v1.0.0\n' "$m" > "$tmp/f.mod"; : > "$tmp/out.cfg"
  out=$(HANZO_DEP_TOKEN=s3cr3t-token run bash "$R" "$tmp/f.mod" "$tmp/out.cfg" 2>"$tmp/err"); rc=$?
  [ "$rc" = 0 ] && [ "$out" = "GOPRIVATE=github.com/luxfi/$m" ] && grep -qF "insteadOf = https://github.com/luxfi/$m" "$tmp/out.cfg" && ! grep -qi extraheader "$tmp/out.cfg" \
    && ok "module on the Factory ($m) is read there, for that repo only, with no credential" || no "factory route $m rc=$rc out=$out"
done
printf 'module x\n\nrequire github.com/luxfi/both v9.9.9\n' > "$tmp/f.mod"; : > "$tmp/out.cfg"
run bash "$R" "$tmp/f.mod" "$tmp/out.cfg" >/dev/null 2>"$tmp/err"; rc=$?
[ "$rc" = 1 ] && [ ! -s "$tmp/out.cfg" ] && ok "a tag the Factory lacks writes no rewrite" || no "missing tag rc=$rc"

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

# The probe is scrubbed: a stored credential or a global rewrite on the machine must
# not make a repo look public. Here the machine's global config (which the probe must
# not read) rewrites the hidden repo's URL to a readable one; a leaky probe finds it.
printf 'module x\n\nrequire github.com/luxfi/hidden v1.0.0\n' > "$tmp/hidden.mod"
cp -R "$tmp/gh/luxfi/anon.git" "$tmp/gh/luxfi/hidden.git"; rm -rf "$tmp/gh/luxfi/hidden.git"
printf '[url "file://%s/gh/luxfi/anon.git"]\n\tinsteadOf = file://%s/gh/luxfi/hidden.git\n' "$tmp" "$tmp" > "$gc"
: > "$tmp/out.cfg"
run bash "$R" "$tmp/hidden.mod" "$tmp/out.cfg" >/dev/null 2>"$tmp/err"; rc=$?
[ "$rc" = 1 ] && ok "a global git rewrite on the machine does not make a repo look public" || no "global config leaked into the probe (rc=$rc)"

# Observe the environment the probe's git actually runs in.
mkdir "$tmp/shim"; real=$(command -v git)
cat > "$tmp/shim/git" <<EOS
#!/bin/sh
{ echo "ARGS: \$*"; env; } > "$tmp/seen"
exec "$real" "\$@"
EOS
chmod +x "$tmp/shim/git"
: > "$tmp/out.cfg"
HOME=/leaky/home GIT_ASKPASS=/leaky/askpass SSH_AUTH_SOCK=/leaky/agent GH_TOKEN=leaky-gh GITHUB_TOKEN=leaky-gh2 PATH="$tmp/shim:$PATH" \
  HANZO_FACTORY_ORIGIN="file://$tmp/factory" HANZO_GIT_ORIGIN="file://$tmp/gh" GOPROXY="file://$tmp/proxy" bash "$R" "$tmp/hidden.mod" "$tmp/out.cfg" >/dev/null 2>&1
if grep -q 'credential.helper=' "$tmp/seen" && grep -qx 'GIT_CONFIG_GLOBAL=/dev/null' "$tmp/seen" && grep -qx 'GIT_CONFIG_NOSYSTEM=1' "$tmp/seen" \
   && grep -qx 'GIT_TERMINAL_PROMPT=0' "$tmp/seen" && ! grep -qE 'leaky|GIT_ASKPASS|SSH_AUTH_SOCK|GH_TOKEN|GITHUB_TOKEN' "$tmp/seen"; then
  ok "the probe's git has no credential helper, askpass, ssh agent, token, home or global config"
else no "probe environment leaks: $(cat "$tmp/seen" 2>/dev/null | grep -E 'ARGS|HOME|leaky|ASKPASS|SSH|GIT_CONFIG')"; fi

# Multi-entry GOPROXY (e.g. local gocache|pkg.hanzo.ai|proxy.golang.org|direct):
# a miss on the first proxy must still check later proxies instead of treating
# every proxy module as private.
: > "$tmp/out.cfg"
out=$(HANZO_FACTORY_ORIGIN="file://$tmp/factory" HANZO_GIT_ORIGIN="file://$tmp/gh" GIT_CONFIG_GLOBAL="$gc" GIT_CONFIG_NOSYSTEM=1 \
  GOPROXY="file://$tmp/empty-proxy|file://$tmp/proxy|direct" bash "$R" "$tmp/go.mod" "$tmp/out.cfg" 2>"$tmp/err"); rc=$?
[ "$rc" = 0 ] && [ "$out" = "GOPRIVATE=github.com/luxfi/anon" ] && ok "multi-entry GOPROXY checks later proxies after a miss on the first" || no "multi-proxy rc=$rc out=$out"

# Pseudo-version on the Factory (e.g. luxfi/* untagged commit): HEAD probe succeeds
# and routes to the Factory without needing a git tag or dependency token.
printf 'module x\n\nrequire github.com/luxfi/factoryonly v0.0.0-20260401123456-abcdef123456\n' > "$tmp/pseudo.mod"
: > "$tmp/out.cfg"
out=$(run bash "$R" "$tmp/pseudo.mod" "$tmp/out.cfg" 2>"$tmp/err"); rc=$?
[ "$rc" = 0 ] && [ "$out" = "GOPRIVATE=github.com/luxfi/factoryonly" ] && grep -qF "insteadOf = https://github.com/luxfi/factoryonly" "$tmp/out.cfg" \
  && ok "pseudo-version on the Factory resolves anonymously via HEAD" || no "pseudo-version rc=$rc out=$out err=$(cat "$tmp/err")"

# v2+ module path on the Factory routes the owning 2-segment repository once.
( cd "$w" && git tag v2.0.0 && git push -q "$tmp/factory/luxfi/factoryonly.git" v2.0.0 )
printf 'module x\n\nrequire (\n\tgithub.com/luxfi/factoryonly v1.0.0\n\tgithub.com/luxfi/factoryonly/v2 v2.0.0\n)\n' > "$tmp/v2.mod"
: > "$tmp/out.cfg"
out=$(run bash "$R" "$tmp/v2.mod" "$tmp/out.cfg" 2>"$tmp/err"); rc=$?
[ "$rc" = 0 ] && [ "$(grep -cF 'insteadOf = https://github.com/luxfi/factoryonly' "$tmp/out.cfg")" = 1 ] \
  && ok "v2+ module path routes the 2-segment repo once without duplicates" || no "v2 path rc=$rc cfg=$(cat "$tmp/out.cfg") err=$(cat "$tmp/err")"
exit $fail
