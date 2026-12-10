#!/usr/bin/env bash
# Tests for bin/perfgate. Offline and deterministic: pins both allowances
# (including exact Wave 4 boundary values) and fail-closed refusals (threshold
# breaches, missing metrics, failed suites, malformed JSON, and run-mode wrapper).
# Run: bash bin/perfgate_test.sh
set -uo pipefail
cd "$(dirname "$0")/.."
PERFGATE="$PWD/bin/perfgate"
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
fail=0

assert_rc() {
  local name=$1 want=$2 got=$3 out=$4
  if [ "$got" = "$want" ]; then
    printf 'ok    %-58s rc=%s\n' "$name" "$got"
  else
    printf 'FAIL  %-58s rc=%s (want %s)\n      %s\n' "$name" "$got" "$want" "$out"
    fail=1
  fi
}

write_receipt() {
  local path=$1 passed=$2 suite_status=$3 cpu=$4 pg=$5 poll=$6 health=$7
  cat >"$path" <<EOF
{
  "schema": "hanzo.perf-gate.v1",
  "commit": "abc1234",
  "passed": $passed,
  "suites": [
    {"name": "idle_budget", "status": "$suite_status", "exit_code": 0, "duration_ms": 120}
  ],
  "thresholds": {
    "idle_cpu_millicores":       {"observed": $cpu,    "max": 100, "unit": "m",     "passed": true},
    "idle_pg_conns":             {"observed": $pg,     "max": 32,  "unit": "conns", "passed": true},
    "full_tenant_polling_scans": {"observed": $poll,   "max": 0,   "unit": "scans", "passed": true},
    "local_health_p95_ms":       {"observed": $health, "max": 10,  "unit": "ms",    "passed": true}
  }
}
EOF
}

# --- Allowances (under budget and exact boundary) ---------------------------
f="$tmp/pass.json"
write_receipt "$f" true pass 12.5 16 0 1.4
out=$(bash "$PERFGATE" check "$f" 2>&1); assert_rc "healthy receipt passes" 0 "$?" "$out"

f="$tmp/boundary.json"
write_receipt "$f" true pass 100 32 0 10
out=$(bash "$PERFGATE" check "$f" 2>&1); assert_rc "exact boundary values pass (100m, 32, 0, 10ms)" 0 "$?" "$out"

# --- Refusals: each Wave 4 threshold breach ---------------------------------
f="$tmp/breach_cpu.json"
write_receipt "$f" true pass 100.1 16 0 1.4
out=$(bash "$PERFGATE" check "$f" 2>&1); assert_rc "idle CPU >100m is refused" 1 "$?" "$out"

f="$tmp/breach_pg.json"
write_receipt "$f" true pass 10 33 0 1.4
out=$(bash "$PERFGATE" check "$f" 2>&1); assert_rc "idle PG conns >32 is refused" 1 "$?" "$out"

f="$tmp/breach_poll.json"
write_receipt "$f" true pass 10 16 1 1.4
out=$(bash "$PERFGATE" check "$f" 2>&1); assert_rc "full-tenant polling >0 is refused" 1 "$?" "$out"

f="$tmp/breach_health.json"
write_receipt "$f" true pass 10 16 0 10.5
out=$(bash "$PERFGATE" check "$f" 2>&1); assert_rc "local health p95 >10ms is refused" 1 "$?" "$out"

# --- Refusals: fail-closed on missing metric, failed suite, bad JSON --------
f="$tmp/missing_metric.json"
cat >"$f" <<'EOF'
{
  "schema": "hanzo.perf-gate.v1",
  "passed": true,
  "suites": [{"name": "idle_budget", "status": "pass", "exit_code": 0, "duration_ms": 10}],
  "thresholds": {
    "idle_cpu_millicores": {"observed": 5, "max": 100, "unit": "m", "passed": true}
  }
}
EOF
out=$(bash "$PERFGATE" check "$f" 2>&1); assert_rc "missing required metrics fail closed" 1 "$?" "$out"

f="$tmp/failed_suite.json"
write_receipt "$f" true fail 5 8 0 0.5
out=$(bash "$PERFGATE" check "$f" 2>&1); assert_rc "failed suite refused even when metrics pass" 1 "$?" "$out"

f="$tmp/passed_false.json"
write_receipt "$f" false pass 5 8 0 0.5
out=$(bash "$PERFGATE" check "$f" 2>&1); assert_rc "passed=false receipt refused" 1 "$?" "$out"

f="$tmp/no_suites.json"
cat >"$f" <<'EOF'
{
  "schema": "hanzo.perf-gate.v1",
  "passed": true,
  "suites": [],
  "thresholds": {
    "idle_cpu_millicores": {"observed": 5, "max": 100, "unit": "m", "passed": true},
    "idle_pg_conns": {"observed": 5, "max": 32, "unit": "conns", "passed": true},
    "full_tenant_polling_scans": {"observed": 0, "max": 0, "unit": "scans", "passed": true},
    "local_health_p95_ms": {"observed": 1, "max": 10, "unit": "ms", "passed": true}
  }
}
EOF
out=$(bash "$PERFGATE" check "$f" 2>&1); assert_rc "empty suites array fails closed" 1 "$?" "$out"

f="$tmp/malformed.json"
echo 'not-json' >"$f"
out=$(bash "$PERFGATE" check "$f" 2>&1); assert_rc "malformed JSON refused" 1 "$?" "$out"

# --- Run mode: parses PERF_METRIC lines and writes JSON receipt -------------
rcpt="$tmp/run-receipt.json"
out=$(bash "$PERFGATE" run --out "$rcpt" -- bash -c '
  echo "PERF_METRIC {\"metric\":\"idle_cpu_millicores\",\"value\":4.2,\"unit\":\"m\"}"
  echo "PERF_METRIC {\"metric\":\"idle_pg_conns\",\"value\":12,\"unit\":\"conns\"}"
  echo "PERF_METRIC {\"metric\":\"full_tenant_polling_scans\",\"value\":0,\"unit\":\"scans\"}"
  echo "PERF_METRIC {\"metric\":\"local_health_p95_ms\",\"value\":0.9,\"unit\":\"ms\"}"
' 2>&1)
assert_rc "run mode parses PERF_METRIC lines and passes" 0 "$?" "$out"
if [ -s "$rcpt" ] && grep -q '"hanzo.perf-gate.v1"' "$rcpt"; then
  printf 'ok    %-58s\n' "run mode writes canonical hanzo.perf-gate.v1 receipt"
else
  printf 'FAIL  %-58s\n' "run mode did not write canonical receipt"
  fail=1
fi

out=$(bash "$PERFGATE" run -- bash -c '
  echo "PERF_METRIC {\"metric\":\"idle_cpu_millicores\",\"value\":250,\"unit\":\"m\"}"
  echo "PERF_METRIC {\"metric\":\"idle_pg_conns\",\"value\":12,\"unit\":\"conns\"}"
  echo "PERF_METRIC {\"metric\":\"full_tenant_polling_scans\",\"value\":0,\"unit\":\"scans\"}"
  echo "PERF_METRIC {\"metric\":\"local_health_p95_ms\",\"value\":0.9,\"unit\":\"ms\"}"
' 2>&1)
assert_rc "run mode refuses threshold breach from command" 1 "$?" "$out"

# --- Custom threshold override ----------------------------------------------
f="$tmp/override.json"
write_receipt "$f" true pass 15 16 0 1.4
out=$(bash "$PERFGATE" check --thresholds '{"idle_cpu_millicores": 10}' "$f" 2>&1)
assert_rc "custom --thresholds override tightens budget" 1 "$?" "$out"

exit "$fail"
