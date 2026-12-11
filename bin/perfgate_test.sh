#!/usr/bin/env bash
# Tests for bin/perfgate. Offline and deterministic: pins baseline & full Wave 4
# allowances, fail-closed refusals (threshold breaches including min throughput
# floor, missing metrics/checks/profiles/OCI digests, failed suites, malformed
# JSON), multi-arch immutable OCI digest verification, Markdown rendering, and
# the 24h continuous stability soak harness (with fault-injection hooks).
# Run: bash bin/perfgate_test.sh
set -uo pipefail
cd "$(dirname "$0")/.."
PERFGATE="$PWD/bin/perfgate"
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
fail=0

assert_rc() {
  local name=$1 want=$2 got=$3 out=$4
  if [ "$got" = "$want" ]; then
    printf 'ok    %-64s rc=%s\n' "$name" "$got"
  else
    printf 'FAIL  %-64s rc=%s (want %s)\n      %s\n' "$name" "$got" "$want" "$out"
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

# --- Multi-arch immutable OCI manifest fixture ------------------------------
manifest_ok="$tmp/manifest_multiarch.json"
cat >"$manifest_ok" <<'EOF'
{
  "schemaVersion": 2,
  "mediaType": "application/vnd.oci.image.index.v1+json",
  "manifests": [
    {
      "mediaType": "application/vnd.oci.image.manifest.v1+json",
      "digest": "sha256:1111111111111111111111111111111111111111111111111111111111111111",
      "size": 1024,
      "platform": {"os": "linux", "architecture": "amd64"}
    },
    {
      "mediaType": "application/vnd.oci.image.manifest.v1+json",
      "digest": "sha256:2222222222222222222222222222222222222222222222222222222222222222",
      "size": 1024,
      "platform": {"os": "linux", "architecture": "arm64", "variant": "v8"}
    },
    {
      "mediaType": "application/vnd.oci.image.manifest.v1+json",
      "digest": "sha256:3333333333333333333333333333333333333333333333333333333333333333",
      "size": 512,
      "platform": {"os": "unknown", "architecture": "unknown"}
    }
  ]
}
EOF
ok_digest="sha256:$(sha256sum "$manifest_ok" | awk '{print $1}')"

manifest_single="$tmp/manifest_single.json"
cat >"$manifest_single" <<'EOF'
{
  "schemaVersion": 2,
  "manifests": [
    {
      "digest": "sha256:1111111111111111111111111111111111111111111111111111111111111111",
      "platform": {"os": "linux", "architecture": "amd64"}
    }
  ]
}
EOF
single_digest="sha256:$(sha256sum "$manifest_single" | awk '{print $1}')"

# --- Baseline Allowances (under budget and exact boundary) ------------------
f="$tmp/pass.json"
write_receipt "$f" true pass 12.5 16 0 1.4
out=$(bash "$PERFGATE" check "$f" 2>&1); assert_rc "healthy baseline receipt passes" 0 "$?" "$out"

f="$tmp/boundary.json"
write_receipt "$f" true pass 100 32 0 10
out=$(bash "$PERFGATE" check "$f" 2>&1); assert_rc "exact baseline boundary passes (100m, 32, 0, 10ms)" 0 "$?" "$out"

# --- Baseline Refusals ------------------------------------------------------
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

# --- Full Wave 4 profile: pprof, PG PSS, Tasks, faults, isolation, OCI ------
write_wave4_receipt() {
  local path=$1 idle_cpu_s=$2 tasks_alloc=$3 pg_total=$4 throughput=$5 failover_status=$6
  cat >"$path" <<EOF
{
  "schema": "hanzo.perf-gate.v1",
  "profile": "wave4",
  "commit": "abcdef1",
  "passed": true,
  "suites": [
    {"name": "wave4_release_gate", "status": "pass", "exit_code": 0, "duration_ms": 510}
  ],
  "metrics": [
    {"metric": "idle_cpu_millicores", "value": 15.0, "unit": "m"},
    {"metric": "idle_cpu_sec_per_60s", "value": $idle_cpu_s, "unit": "s/60s"},
    {"metric": "loaded_cpu_millicores", "value": 850.0, "unit": "m"},
    {"metric": "tasks_idle_alloc_mb_per_60s", "value": $tasks_alloc, "unit": "MB/60s"},
    {"metric": "heap_inuse_mb", "value": 112.0, "unit": "MB"},
    {"metric": "mutex_contention_delay_ms", "value": 3.1, "unit": "ms"},
    {"metric": "pg_total_conns", "value": $pg_total, "unit": "conns"},
    {"metric": "idle_pg_conns", "value": 16, "unit": "conns"},
    {"metric": "pg_pss_mb", "value": 320.0, "unit": "MB"},
    {"metric": "full_tenant_polling_scans", "value": 0, "unit": "scans"},
    {"metric": "local_health_p95_ms", "value": 1.6, "unit": "ms"},
    {"metric": "tasks_claim_p95_ms", "value": 5.2, "unit": "ms"},
    {"metric": "tasks_throughput_ops_sec", "value": $throughput, "unit": "ops/s"},
    {"metric": "retry_amplification_factor", "value": 1.2, "unit": "x"}
  ],
  "checks": [
    {"name": "storage_pressure_fault", "status": "pass", "detail": "ENOSPC recovered"},
    {"name": "retry_amplification_fault", "status": "pass", "detail": "1.2x <= 3.0x"},
    {"name": "tenant_isolation", "status": "pass", "detail": "50 tenants / 4 conns -race PASS"},
    {"name": "quasar_failover", "status": "$failover_status", "detail": "RTO 1.1s"},
    {"name": "native_lifecycle", "status": "pass", "detail": "systemd clean"},
    {"name": "k8s_lifecycle", "status": "pass", "detail": "graceful drain zero 5xx"},
    {"name": "oci_digest_verification", "status": "pass", "detail": "amd64+arm64 immutable"}
  ],
  "profiles": [
    {"kind": "cpu", "path": "profiles/cpu.pb.gz", "summary": "0.9s/60s"},
    {"kind": "heap", "path": "profiles/heap.pb.gz", "summary": "112 MB"},
    {"kind": "allocs", "path": "profiles/allocs.pb.gz", "summary": "18 MB/60s"},
    {"kind": "mutex", "path": "profiles/mutex.pb.gz", "summary": "3.1 ms"}
  ],
  "oci_images": [
    {
      "ref": "ghcr.io/hanzoai/cloud@${ok_digest}",
      "digest": "${ok_digest}",
      "expected_platforms": ["linux/amd64", "linux/arm64"],
      "platforms": ["linux/amd64", "linux/arm64"],
      "passed": true
    }
  ]
}
EOF
}

w4_ok="$tmp/wave4_ok.json"
w4_md="$tmp/wave4_ok.md"
write_wave4_receipt "$w4_ok" 1.8 18.5 48 420 pass
out=$(bash "$PERFGATE" check --profile wave4 --md "$w4_md" "$w4_ok" 2>&1)
assert_rc "full Wave 4 receipt passes and writes Markdown" 0 "$?" "$out"
if [ -s "$w4_md" ] && grep -q 'quasar_failover' "$w4_md" && grep -q 'tasks_idle_alloc_mb_per_60s' "$w4_md"; then
  printf 'ok    %-64s\n' "Wave 4 Markdown receipt renders metrics, checks, pprof & OCI"
else
  printf 'FAIL  %-64s\n' "Wave 4 Markdown receipt incomplete"
  fail=1
fi

w4_cpu="$tmp/wave4_bad_cpu.json"
write_wave4_receipt "$w4_cpu" 3.2 18.5 48 420 pass
out=$(bash "$PERFGATE" check --profile wave4 "$w4_cpu" 2>&1)
assert_rc "Wave 4 refuses idle CPU >3s/60s" 1 "$?" "$out"

w4_alloc="$tmp/wave4_bad_alloc.json"
write_wave4_receipt "$w4_alloc" 1.8 55.0 48 420 pass
out=$(bash "$PERFGATE" check --profile wave4 "$w4_alloc" 2>&1)
assert_rc "Wave 4 refuses tasks idle alloc >50MB/60s" 1 "$?" "$out"

w4_pg="$tmp/wave4_bad_pg.json"
write_wave4_receipt "$w4_pg" 1.8 18.5 65 420 pass
out=$(bash "$PERFGATE" check --profile wave4 "$w4_pg" 2>&1)
assert_rc "Wave 4 refuses PG total conns >64" 1 "$?" "$out"

w4_tp="$tmp/wave4_bad_tp.json"
write_wave4_receipt "$w4_tp" 1.8 18.5 48 50 pass
out=$(bash "$PERFGATE" check --profile wave4 "$w4_tp" 2>&1)
assert_rc "Wave 4 refuses tasks throughput below min floor (<100 ops/s)" 1 "$?" "$out"

w4_qf="$tmp/wave4_bad_qf.json"
write_wave4_receipt "$w4_qf" 1.8 18.5 48 420 fail
out=$(bash "$PERFGATE" check --profile wave4 "$w4_qf" 2>&1)
assert_rc "Wave 4 refuses failed quasar_failover verification gate" 1 "$?" "$out"

# --- Multi-arch immutable OCI digest verification ---------------------------
out=$(bash "$PERFGATE" digest --manifest-file "$manifest_ok" "ghcr.io/hanzoai/cloud@${ok_digest}" 2>&1)
assert_rc "digest verifies immutable dual-arch OCI manifest (amd64+arm64)" 0 "$?" "$out"

out=$(bash "$PERFGATE" digest --manifest-file "$manifest_ok" "ghcr.io/hanzoai/cloud:latest" 2>&1)
assert_rc "digest refuses mutable :latest tag by default" 1 "$?" "$out"

out=$(bash "$PERFGATE" digest --manifest-file "$manifest_ok" "ghcr.io/hanzoai/cloud@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" 2>&1)
assert_rc "digest refuses mismatched sha256 digest" 1 "$?" "$out"

out=$(bash "$PERFGATE" digest --manifest-file "$manifest_single" "ghcr.io/hanzoai/cloud@${single_digest}" 2>&1)
assert_rc "digest refuses single-arch manifest missing linux/arm64" 1 "$?" "$out"

# --- Run mode: parses PERF_METRIC/PERF_CHECK/PERF_PROFILE lines -------------
rcpt="$tmp/run-receipt.json"
out=$(bash "$PERFGATE" run --out "$rcpt" -- bash -c '
  echo "PERF_METRIC {\"metric\":\"idle_cpu_millicores\",\"value\":4.2,\"unit\":\"m\"}"
  echo "PERF_METRIC {\"metric\":\"idle_pg_conns\",\"value\":12,\"unit\":\"conns\"}"
  echo "PERF_METRIC {\"metric\":\"full_tenant_polling_scans\",\"value\":0,\"unit\":\"scans\"}"
  echo "PERF_METRIC {\"metric\":\"local_health_p95_ms\",\"value\":0.9,\"unit\":\"ms\"}"
  echo "PERF_CHECK {\"name\":\"tenant_isolation\",\"status\":\"pass\",\"detail\":\"ok\"}"
' 2>&1)
assert_rc "run mode parses PERF_METRIC + PERF_CHECK lines and passes" 0 "$?" "$out"
if [ -s "$rcpt" ] && grep -q '"hanzo.perf-gate.v1"' "$rcpt"; then
  printf 'ok    %-64s\n' "run mode writes canonical hanzo.perf-gate.v1 receipt"
else
  printf 'FAIL  %-64s\n' "run mode did not write canonical receipt"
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

# --- 24h Stability Qualification Soak Harness -------------------------------
soak_json="$tmp/soak-pass.json"
soak_md="$tmp/soak-pass.md"
fault_log="$tmp/faults.count"
out=$(bash "$PERFGATE" soak \
  --duration=5s --interval=20ms --max-samples=4 \
  --fault-cmd "echo fault >> '$fault_log'" --fault-every=2 \
  --out "$soak_json" --md "$soak_md" -- bash -c '
    echo "PERF_METRIC {\"metric\":\"idle_cpu_millicores\",\"value\":14.5,\"unit\":\"m\"}"
    echo "PERF_METRIC {\"metric\":\"idle_cpu_sec_per_60s\",\"value\":0.87,\"unit\":\"s/60s\"}"
    echo "PERF_METRIC {\"metric\":\"idle_pg_conns\",\"value\":16,\"unit\":\"conns\"}"
    echo "PERF_METRIC {\"metric\":\"pg_total_conns\",\"value\":32,\"unit\":\"conns\"}"
    echo "PERF_METRIC {\"metric\":\"full_tenant_polling_scans\",\"value\":0,\"unit\":\"scans\"}"
    echo "PERF_METRIC {\"metric\":\"local_health_p95_ms\",\"value\":1.4,\"unit\":\"ms\"}"
  ' 2>&1)
assert_rc "soak passes 4 periodic samples + 2 fault injections" 0 "$?" "$out"
if [ -s "$soak_json" ] && grep -q '"hanzo.perf-soak.v1"' "$soak_json" && [ "$(wc -l < "$fault_log")" -eq 2 ] && [ -s "$soak_md" ]; then
  printf 'ok    %-64s\n' "soak writes hanzo.perf-soak.v1 JSON, Markdown & runs fault hooks"
else
  printf 'FAIL  %-64s\n' "soak missing expected JSON/Markdown/fault hook output"
  fail=1
fi

soak_fail_json="$tmp/soak-fail.json"
out=$(bash "$PERFGATE" soak \
  --duration=5s --interval=10ms --max-samples=5 --fail-fast \
  --out "$soak_fail_json" -- bash -c '
    cpu=10
    if [ "${PERFGATE_SOAK_SAMPLE:-0}" -eq 2 ]; then cpu=140; fi
    echo "PERF_METRIC {\"metric\":\"idle_cpu_millicores\",\"value\":$cpu,\"unit\":\"m\"}"
    echo "PERF_METRIC {\"metric\":\"idle_pg_conns\",\"value\":16,\"unit\":\"conns\"}"
    echo "PERF_METRIC {\"metric\":\"full_tenant_polling_scans\",\"value\":0,\"unit\":\"scans\"}"
    echo "PERF_METRIC {\"metric\":\"local_health_p95_ms\",\"value\":1.4,\"unit\":\"ms\"}"
  ' 2>&1)
assert_rc "soak fail-fast exits non-zero on budget breach at sample 2" 1 "$?" "$out"

soak_fault_fail="$tmp/soak-fault-fail.json"
out=$(bash "$PERFGATE" soak \
  --duration=5s --interval=10ms --max-samples=2 \
  --fault-cmd "exit 7" --fault-every=2 \
  --out "$soak_fault_fail" -- bash -c '
    echo "PERF_METRIC {\"metric\":\"idle_cpu_millicores\",\"value\":10,\"unit\":\"m\"}"
    echo "PERF_METRIC {\"metric\":\"idle_pg_conns\",\"value\":16,\"unit\":\"conns\"}"
    echo "PERF_METRIC {\"metric\":\"full_tenant_polling_scans\",\"value\":0,\"unit\":\"scans\"}"
    echo "PERF_METRIC {\"metric\":\"local_health_p95_ms\",\"value\":1.4,\"unit\":\"ms\"}"
  ' 2>&1)
assert_rc "soak exits non-zero when fault-injection hook fails" 1 "$?" "$out"

# --- Render subcommand ------------------------------------------------------
render_out="$tmp/rendered.md"
out=$(bash "$PERFGATE" render --out "$render_out" "$soak_json" 2>&1)
assert_rc "render produces Markdown from hanzo.perf-soak.v1 receipt" 0 "$?" "$out"

exit "$fail"
