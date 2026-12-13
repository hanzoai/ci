#!/usr/bin/env bash
# Offline tests for bin/dep-git-auth. The proxy is a file:// tree and "GitHub" is a
# bare repo behind a git insteadOf. Run: bash bin/dep_git_auth_test.sh
#  - the read-only dependency identity is the only credential the forge ever sees
#  - a credential lands in a 0600 file as a header scoped to one URL: never in argv,
#    a URL, stdout, or a credential-less insteadOf
#  - GIT_TERMINAL_PROMPT=0 and GIT_CONFIG_NOSYSTEM=1 are always exported
set -uo pipefail
D="$(cd "$(dirname "$0")" && pwd)/dep-git-auth"
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
fail=0
ok() { echo "ok   $1"; }
no() { echo "FAIL $1"; fail=1; }

mkdir -p "$tmp/proxy/github.com/luxfi/onproxy/@v" "$tmp/gh"
echo '{}' > "$tmp/proxy/github.com/luxfi/onproxy/@v/v1.0.0.info"
mkdir -p "$tmp/gh/luxfi"; git init -q --bare "$tmp/gh/luxfi/anon.git"
w="$tmp/w"; git init -q "$w"
( cd "$w" && git -c user.email=a@b -c user.name=n commit -q --allow-empty -m x && git tag v1.0.0 && git push -q "$tmp/gh/luxfi/anon.git" HEAD:refs/heads/main v1.0.0 )
gc="$tmp/gitconfig"
: > "$gc"
printf 'module x\n\nrequire (\n\tgithub.com/luxfi/onproxy v1.0.0\n\tgithub.com/luxfi/anon v1.0.0\n)\n' > "$tmp/open.mod"
printf 'module x\n\nrequire (\n\tgithub.com/luxfi/anon v1.0.0\n\tgithub.com/luxfi/hidden v1.0.0\n\tgithub.com/hanzoai/own v1.0.0\n)\n' > "$tmp/hidden.mod"

# run <name> <gomod> [VAR=value...]: dep-git-auth in a scratch dir with a clean environment.
run() {
  name=$1; mod=$2; shift 2
  cfg="$tmp/$name.cfg"; genv="$tmp/$name.env"; : > "$genv"
  ( cd "$tmp" && env -i PATH="$PATH" HOME="$tmp" GIT_CONFIG_GLOBAL="$gc" GIT_CONFIG_NOSYSTEM=1 \
      HANZO_GIT_ORIGIN="file://$tmp/gh" GOPROXY="file://$tmp/proxy" RUNNER_TEMP="$tmp" CFG="$cfg" GOMOD="$tmp/$mod" OWNER=hanzoai \
      SEEN="hanzoai luxfi" GITHUB_ENV="$genv" "$@" bash "$D" ) > "$tmp/$name.out" 2>&1
  echo $? > "$tmp/$name.rc"
}

# 1. Nothing needs a credential: no config at all, prompts off.
run open open.mod HANZO_API_TOKEN=publish-secret
[ "$(cat "$tmp/open.rc")" = 0 ] && [ ! -e "$tmp/open.cfg" ] && grep -qx 'GIT_TERMINAL_PROMPT=0' "$tmp/open.env" && grep -qx 'GIT_CONFIG_NOSYSTEM=1' "$tmp/open.env" \
  && ! grep -q 'GIT_CONFIG_GLOBAL=' "$tmp/open.env" \
  && ok "proxy and anonymous modules need no config; prompts off" || no "open case: $(cat "$tmp/open.out")"

# 2. A forge-only module and no read-only credential: refuse, naming it. The publish
#    identity is present and must not be used as a substitute.
run nodep hidden.mod HANZO_API_TOKEN=publish-secret GHCR_TOKEN=ghcr-secret
[ "$(cat "$tmp/nodep.rc")" = 1 ] && grep -q 'github.com/luxfi/hidden@v1.0.0' "$tmp/nodep.out" \
  && ! grep -q 'publish-secret\|ghcr-secret' "$tmp/nodep.out" \
  && ok "forge-only module with no dependency credential refuses, naming it; publish identity unused" || no "nodep: rc=$(cat "$tmp/nodep.rc") $(cat "$tmp/nodep.out")"

# 3. With the read-only identity: one repo routed, header scoped to that URL, 0600,
#    only the read-only token in the file, never in a URL or output.
run dep hidden.mod HANZO_DEP_READ_TOKEN=dep-ro-tok HANZO_API_TOKEN=publish-secret GIT_TOKEN=gh-own-tok
cfg="$tmp/dep.cfg"
perms=$(stat -c '%a' "$cfg" 2>/dev/null || stat -f '%Lp' "$cfg")
dep64=$(printf 'x-access-token:dep-ro-tok' | base64 | tr -d '\n')
own64=$(printf 'x-access-token:gh-own-tok' | base64 | tr -d '\n')
[ "$(cat "$tmp/dep.rc")" = 0 ] && [ "$perms" = 600 ] && ok "config is 0600" || no "dep: rc=$(cat "$tmp/dep.rc") perms=$perms $(cat "$tmp/dep.out")"
grep -qF "insteadOf = https://github.com/luxfi/hidden" "$cfg" && [ "$(grep -c insteadOf "$cfg")" = 1 ] \
  && grep -qF "extraheader = Authorization: Basic $dep64" "$cfg" \
  && ok "only the forge-only repo is rewritten, authenticated by the read-only identity" || no "dep route: $(cat "$cfg")"
grep -qF "[http \"https://github.com/hanzoai/\"]" "$cfg" && grep -qF "extraHeader = Authorization: Basic $own64" "$cfg" \
  && ! grep -q 'x-access-token:.*@' "$cfg" \
  && ok "the owner's GitHub token is a scoped header, never URL userinfo" || no "owner header: $(cat "$cfg")"
! grep -q 'publish-secret' "$cfg" && ! grep -v '^::add-mask::' "$tmp/dep.out" | grep -qE 'dep-ro-tok|publish-secret|gh-own-tok' \
  && ok "no publish identity in the config; no token in output" || no "token leak"
grep -qx "GIT_CONFIG_GLOBAL=$cfg" "$tmp/dep.env" && grep -qx 'GIT_TERMINAL_PROMPT=0' "$tmp/dep.env" \
  && ok "GITHUB_ENV exports the config path and GIT_TERMINAL_PROMPT=0" || no "env: $(cat "$tmp/dep.env")"

# 4. A job that runs repository code holds no GIT_TOKEN: the owner's read token is
#    minted in this process (bin/apptoken) and lands in the config like any other.
printf '#!/usr/bin/env bash\necho "minted-$1"\n' > "$tmp/apptoken"; chmod +x "$tmp/apptoken"
run mint hidden.mod HANZO_DEP_READ_TOKEN=dep-ro-tok HANZO_API_TOKEN=publish-secret APPTOKEN_CMD="$tmp/apptoken"
mint64=$(printf 'x-access-token:minted-hanzoai' | base64 | tr -d '\n')
grep -qF "extraHeader = Authorization: Basic $mint64" "$tmp/mint.cfg" && ! grep -q 'publish-secret' "$tmp/mint.cfg" \
  && ok "with no GIT_TOKEN the owner's read token is minted in-process" || no "mint: $(cat "$tmp/mint.cfg" "$tmp/mint.out")"

exit "$fail"
