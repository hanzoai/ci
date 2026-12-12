#!/usr/bin/env bash
# Offline tests for bin/dep-git-auth:
# - Never emits unauthenticated insteadOf rewrites (nor any forge.hanzo.ai rewrite).
# - Never embeds credentials in URLs or echoes secrets to stdout/stderr.
# - Separates read-only dependency tokens from publish/deploy credentials.
# - Enforces GIT_TERMINAL_PROMPT=0, GIT_CONFIG_NOSYSTEM=1, and 0600 file perms.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1

tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
fail=0
ok() { echo "ok   $1"; }
no() { echo "FAIL $1"; fail=1; }

cat > "$tmp/go.mod" <<'EOF'
module example.com/test

require (
	github.com/luxfi/crypto v1.20.10
	github.com/hanzoai/plans v1.4.14
)
EOF

# 1. Without any read-only tokens, publish/deploy secrets are ignored and NO insteadOf is written.
env_out="$tmp/env1"
cfg1="$tmp/cfg1"
out1=$(env -i PATH="$PATH" \
  RUNNER_TEMP="$tmp" CFG="$cfg1" GOMOD="$tmp/go.mod" OWNER="hanzoai" \
  GITHUB_ENV="$env_out" \
  GHCR_TOKEN="secret-ghcr" HANZO_DEPLOY_TOKEN="secret-deploy" GIT_PUSH_TOKEN="secret-push" \
  bash bin/dep-git-auth 2>&1)
if [ ! -e "$cfg1" ] && grep -qx 'GIT_TERMINAL_PROMPT=0' "$env_out" && grep -qx 'GIT_CONFIG_NOSYSTEM=1' "$env_out" && ! grep -q 'GIT_CONFIG_GLOBAL=' "$env_out"; then
  ok "no read token emits zero insteadOf rewrites and ignores publish/deploy tokens"
else
  no "no read token case failed: out=[$out1] env=[$(cat "$env_out")]"
fi
if echo "$out1" | grep -qE 'secret-ghcr|secret-deploy|secret-push'; then
  no "publish/deploy secret leaked to output"
else
  ok "zero publish/deploy secret leakage"
fi

# 2. Dedicated HANZO_DEP_READ_TOKEN takes precedence over HANZO_API_TOKEN and uses extraHeader (never token-in-URL).
env_out2="$tmp/env2"
cfg2="$tmp/cfg2"
out2=$(env -i PATH="$PATH" \
  RUNNER_TEMP="$tmp" CFG="$cfg2" GOMOD="$tmp/go.mod" OWNER="hanzoai" \
  GITHUB_ENV="$env_out2" \
  HANZO_DEP_READ_TOKEN="dep-ro-tok-123" HANZO_API_TOKEN="api-rw-tok-999" GIT_TOKEN="gh-ro-tok-456" \
  bash bin/dep-git-auth 2>&1)
perms=$(stat -c '%a' "$cfg2" 2>/dev/null || stat -f '%Lp' "$cfg2")
if [ "$perms" = "600" ]; then
  ok "generated gitconfig is 0600"
else
  no "expected 0600 perms, got $perms"
fi
if grep -q '\[http "https://git.hanzo.ai/luxfi/"\]' "$cfg2" \
  && grep -q 'extraHeader = Authorization: Bearer dep-ro-tok-123' "$cfg2" \
  && ! grep -q 'api-rw-tok-999' "$cfg2" \
  && ! grep -q 'x-access-token:.*@' "$cfg2" \
  && ! grep -q 'forge\.hanzo\.ai' "$cfg2"; then
  ok "dedicated HANZO_DEP_READ_TOKEN scoped via extraHeader with zero URL tokens and zero forge.hanzo.ai"
else
  no "scoped dep token config mismatch:\n$(cat "$cfg2")"
fi
if grep -q '\[http "https://github.com/hanzoai/"\]' "$cfg2" && ! grep -q 'gh-ro-tok-456' "$cfg2"; then
  ok "github.com owner uses Basic extraHeader without cleartext token in URL"
else
  no "github.com owner header check failed:\n$(cat "$cfg2")"
fi
if echo "$out2" | grep -v '^::add-mask::' | grep -qE 'dep-ro-tok-123|api-rw-tok-999|gh-ro-tok-456'; then
  no "token leaked in non-mask output: $out2"
else
  ok "zero token leakage in stdout/stderr"
fi
if grep -qx "GIT_CONFIG_GLOBAL=$cfg2" "$env_out2" && grep -qx 'GIT_TERMINAL_PROMPT=0' "$env_out2"; then
  ok "GITHUB_ENV exports GIT_CONFIG_GLOBAL and GIT_TERMINAL_PROMPT=0"
else
  no "GITHUB_ENV missing expected exports: $(cat "$env_out2")"
fi

exit "$fail"
