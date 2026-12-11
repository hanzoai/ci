// Package perfgate implements Hanzo Cloud Wave 4 performance, stability,
// continuous optimization, multi-arch OCI digest, and 24-hour soak
// qualification gates.
//
// All validators are fail-closed: any missing required metric, failed suite,
// failed verification check, budget breach, or malformed receipt returns a
// failing verdict.
package perfgate

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

const (
	// SchemaPerfGateV1 is the canonical release performance gate receipt schema.
	SchemaPerfGateV1 = "hanzo.perf-gate.v1"
	// SchemaPerfSoakV1 is the canonical 24h stability soak qualification receipt schema.
	SchemaPerfSoakV1 = "hanzo.perf-soak.v1"
	// SchemaPerfDiffV1 is the canonical release-to-release regression diff schema.
	SchemaPerfDiffV1 = "hanzo.perf-diff.v1"

	// ProfileBaseline enforces the 4 core Wave 4 idle/health metrics.
	ProfileBaseline = "baseline"
	// ProfileZeroIdle enforces the Wave 4 Zero-Idle continuous optimization
	// budgets (VAN target <= 3.0s/60s idle CPU, PG <= 64 total / <= 32 idle,
	// idle query rate <= 0.1 qps, tasks idle alloc <= 50 MB/60s).
	ProfileZeroIdle = "zero-idle"
	// ProfileZeroIdleDGX enforces the stricter DGX Zero-Idle idle CPU target
	// (<= 1.0s/60s) alongside the full Zero-Idle budget matrix.
	ProfileZeroIdleDGX = "zero-idle-dgx"
	// ProfileZeroIdleVAN is an explicit alias for ProfileZeroIdle (VAN <= 3.0s/60s).
	ProfileZeroIdleVAN = "zero-idle-van"
	// ProfileWave4 enforces the complete Wave 4 release qualification matrix:
	// idle/loaded CPU, pprof heap/alloc/mutex/block/goroutine, PG total/idle conns & PSS,
	// Tasks & workflow claim latency & throughput, fault-injection, tenant isolation,
	// Quasar failover, native/k8s lifecycle, and multi-arch OCI digests.
	ProfileWave4 = "wave4"
)

// KnownProfileKinds returns the canonical set of pprof profile kinds supported
// by Hanzo Factory continuous optimization gates.
func KnownProfileKinds() []string {
	return []string{"cpu", "heap", "allocs", "goroutine", "mutex", "block"}
}

// ThresholdSpec defines an upper (Max) and/or lower (Min) budget for a metric.
type ThresholdSpec struct {
	Max  *float64 `json:"max,omitempty"`
	Min  *float64 `json:"min,omitempty"`
	Unit string   `json:"unit,omitempty"`
}

func ptrFloat(v float64) *float64 { return &v }

// BaselineThresholds returns the 4 mandatory baseline Wave 4 budgets.
func BaselineThresholds() map[string]ThresholdSpec {
	return map[string]ThresholdSpec{
		"idle_cpu_millicores":       {Max: ptrFloat(100.0), Unit: "m"},
		"idle_pg_conns":             {Max: ptrFloat(32.0), Unit: "conns"},
		"full_tenant_polling_scans": {Max: ptrFloat(0.0), Unit: "scans"},
		"local_health_p95_ms":       {Max: ptrFloat(10.0), Unit: "ms"},
	}
}

// ZeroIdleThresholds returns the Section 7 Zero-Idle continuous optimization
// budgets (VAN idle CPU target <= 3.0s/60s; use ZeroIdleDGXThresholds for DGX <= 1.0s/60s).
func ZeroIdleThresholds() map[string]ThresholdSpec {
	out := BaselineThresholds()
	out["idle_cpu_sec_per_60s"] = ThresholdSpec{Max: ptrFloat(3.0), Unit: "s/60s"}
	out["pg_total_conns"] = ThresholdSpec{Max: ptrFloat(64.0), Unit: "conns"}
	out["idle_query_rate_per_sec"] = ThresholdSpec{Max: ptrFloat(0.1), Unit: "qps"}
	out["tasks_idle_alloc_mb_per_60s"] = ThresholdSpec{Max: ptrFloat(50.0), Unit: "MB/60s"}
	return out
}

// ZeroIdleDGXThresholds returns the Section 7 Zero-Idle budgets with the
// stricter DGX idle CPU target (<= 1.0s/60s).
func ZeroIdleDGXThresholds() map[string]ThresholdSpec {
	out := ZeroIdleThresholds()
	out["idle_cpu_sec_per_60s"] = ThresholdSpec{Max: ptrFloat(1.0), Unit: "s/60s"}
	return out
}

// Wave4Thresholds returns the complete Wave 4 continuous optimization budgets.
func Wave4Thresholds() map[string]ThresholdSpec {
	out := BaselineThresholds()
	out["idle_cpu_sec_per_60s"] = ThresholdSpec{Max: ptrFloat(3.0), Unit: "s/60s"}
	out["loaded_cpu_millicores"] = ThresholdSpec{Max: ptrFloat(2000.0), Unit: "m"}
	out["tasks_idle_alloc_mb_per_60s"] = ThresholdSpec{Max: ptrFloat(50.0), Unit: "MB/60s"}
	out["heap_inuse_mb"] = ThresholdSpec{Max: ptrFloat(512.0), Unit: "MB"}
	out["mutex_contention_delay_ms"] = ThresholdSpec{Max: ptrFloat(50.0), Unit: "ms"}
	out["pg_total_conns"] = ThresholdSpec{Max: ptrFloat(64.0), Unit: "conns"}
	out["pg_pss_mb"] = ThresholdSpec{Max: ptrFloat(1024.0), Unit: "MB"}
	out["tasks_claim_p95_ms"] = ThresholdSpec{Max: ptrFloat(25.0), Unit: "ms"}
	out["tasks_throughput_ops_sec"] = ThresholdSpec{Min: ptrFloat(100.0), Unit: "ops/s"}
	out["retry_amplification_factor"] = ThresholdSpec{Max: ptrFloat(3.0), Unit: "x"}
	return out
}

// ExtendedThresholds returns every known Section 7 / Wave 4 / Zero-Idle metric
// budget. Whenever any of these metrics is emitted in a receipt (under any
// profile), ValidateReceipt automatically enforces its budget.
func ExtendedThresholds() map[string]ThresholdSpec {
	out := Wave4Thresholds()
	out["dgx_idle_cpu_sec_per_60s"] = ThresholdSpec{Max: ptrFloat(1.0), Unit: "s/60s"}
	out["van_idle_cpu_sec_per_60s"] = ThresholdSpec{Max: ptrFloat(3.0), Unit: "s/60s"}
	out["goroutine_count"] = ThresholdSpec{Max: ptrFloat(1000.0), Unit: "goroutines"}
	out["goroutine_leaks"] = ThresholdSpec{Max: ptrFloat(0.0), Unit: "leaks"}
	out["block_contention_ms"] = ThresholdSpec{Max: ptrFloat(50.0), Unit: "ms"}
	out["idle_query_rate_per_sec"] = ThresholdSpec{Max: ptrFloat(0.1), Unit: "qps"}
	out["workflow_throughput_ops_sec"] = ThresholdSpec{Min: ptrFloat(50.0), Unit: "ops/s"}
	out["cold_start_ms"] = ThresholdSpec{Max: ptrFloat(2000.0), Unit: "ms"}
	out["accelerator_utilization_pct"] = ThresholdSpec{Min: ptrFloat(0.0), Max: ptrFloat(100.0), Unit: "%"}
	out["per_app_incremental_cpu_mc"] = ThresholdSpec{Max: ptrFloat(100.0), Unit: "m"}
	out["per_app_incremental_mem_mb"] = ThresholdSpec{Max: ptrFloat(256.0), Unit: "MB"}
	return out
}

// Wave4RequiredChecks lists the mandatory verification gates for the Wave 4
// release qualification profile.
func Wave4RequiredChecks() []string {
	return []string{
		"storage_pressure_fault",
		"retry_amplification_fault",
		"tenant_isolation",
		"quasar_failover",
		"native_lifecycle",
		"k8s_lifecycle",
		"oci_digest_verification",
	}
}

// SuiteResult records one executed benchmark or test suite inside a receipt.
type SuiteResult struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	ExitCode   int    `json:"exit_code"`
	DurationMS int64  `json:"duration_ms"`
}

// ThresholdObservation represents an inline metric entry under Receipt.Thresholds.
type ThresholdObservation struct {
	Observed *float64 `json:"observed,omitempty"`
	Max      *float64 `json:"max,omitempty"`
	Min      *float64 `json:"min,omitempty"`
	Unit     string   `json:"unit,omitempty"`
	Passed   *bool    `json:"passed,omitempty"`
}

// MetricSample is a single observed numeric metric in Receipt.Metrics.
type MetricSample struct {
	Metric string  `json:"metric"`
	Value  float64 `json:"value"`
	Unit   string  `json:"unit,omitempty"`
}

// CheckResult records pass/fail status for a non-scalar qualification gate
// (fault injection, tenant isolation, Quasar failover, lifecycle, OCI digest).
type CheckResult struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Detail     string `json:"detail,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
}

// ProfileArtifact records a captured pprof artifact (cpu, heap, allocs, goroutine, mutex, block).
type ProfileArtifact struct {
	Kind    string `json:"kind"`
	Path    string `json:"path"`
	Bytes   int64  `json:"bytes,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// Receipt is the canonical machine-readable hanzo.perf-gate.v1 document.
type Receipt struct {
	Schema      string                          `json:"schema"`
	Profile     string                          `json:"profile,omitempty"`
	GeneratedAt string                          `json:"generated_at,omitempty"`
	Commit      string                          `json:"commit,omitempty"`
	RaceEnabled bool                            `json:"race_enabled,omitempty"`
	Passed      bool                            `json:"passed"`
	Suites      []SuiteResult                   `json:"suites"`
	Thresholds  map[string]ThresholdObservation `json:"thresholds,omitempty"`
	Metrics     []MetricSample                  `json:"metrics,omitempty"`
	Checks      []CheckResult                   `json:"checks,omitempty"`
	Profiles    []ProfileArtifact               `json:"profiles,omitempty"`
	OCIImages   []OCIDigestRecord               `json:"oci_images,omitempty"`

	// First-class Section 7 Zero-Idle & continuous optimization metric fields.
	// Callers may populate these directly or emit equivalent entries in Metrics / Thresholds.
	GoroutineCount            *float64 `json:"goroutine_count,omitempty"`
	GoroutineLeaks            *float64 `json:"goroutine_leaks,omitempty"`
	BlockContentionMS         *float64 `json:"block_contention_ms,omitempty"`
	IdleQueryRatePerSec       *float64 `json:"idle_query_rate_per_sec,omitempty"`
	WorkflowThroughputOpsSec  *float64 `json:"workflow_throughput_ops_sec,omitempty"`
	ColdStartMS               *float64 `json:"cold_start_ms,omitempty"`
	AcceleratorUtilizationPct *float64 `json:"accelerator_utilization_pct,omitempty"`
	PerAppIncrementalCPUMC    *float64 `json:"per_app_incremental_cpu_mc,omitempty"`
	PerAppIncrementalMemMB    *float64 `json:"per_app_incremental_mem_mb,omitempty"`
	DGXIdleCPUSecPer60s       *float64 `json:"dgx_idle_cpu_sec_per_60s,omitempty"`
	VANIdleCPUSecPer60s       *float64 `json:"van_idle_cpu_sec_per_60s,omitempty"`

	// Optional pprof profile coverage requirement (subset of KnownProfileKinds or "all").
	RequiredProfiles []string `json:"required_profiles,omitempty"`
	// Optional documented regression waivers keyed by metric name -> justification.
	Waivers map[string]string `json:"waivers,omitempty"`
}

// ValidateOptions controls optional receipt validation behavior.
type ValidateOptions struct {
	Profile          string
	Overrides        map[string]ThresholdSpec
	RequiredProfiles []string
}

// MetricEvaluation holds the evaluated budget verdict for one metric.
type MetricEvaluation struct {
	Name     string        `json:"name"`
	Observed *float64      `json:"observed,omitempty"`
	Budget   ThresholdSpec `json:"budget"`
	Passed   bool          `json:"passed"`
	Reason   string        `json:"reason,omitempty"`
}

// ValidationResult is the structured result of validating a Receipt.
type ValidationResult struct {
	Passed      bool               `json:"passed"`
	Profile     string             `json:"profile"`
	Evaluations []MetricEvaluation `json:"evaluations"`
	Errors      []string           `json:"errors,omitempty"`
}

// CheckProfileCoverage verifies that profiles contains valid artifacts covering
// every requested pprof kind (cpu, heap, allocs, goroutine, mutex, block).
// Passing "all" in requiredKinds expands to KnownProfileKinds().
func CheckProfileCoverage(profiles []ProfileArtifact, requiredKinds []string) ([]string, error) {
	known := make(map[string]struct{}, 6)
	for _, k := range KnownProfileKinds() {
		known[k] = struct{}{}
	}

	wantSet := make(map[string]struct{})
	for _, raw := range requiredKinds {
		for _, tok := range strings.Split(raw, ",") {
			k := strings.ToLower(strings.TrimSpace(tok))
			if k == "" {
				continue
			}
			if k == "all" {
				for _, ak := range KnownProfileKinds() {
					wantSet[ak] = struct{}{}
				}
				continue
			}
			if _, ok := known[k]; !ok {
				return nil, fmt.Errorf("perfgate: unknown required profile kind %q (want one of %s)", k, strings.Join(KnownProfileKinds(), ", "))
			}
			wantSet[k] = struct{}{}
		}
	}

	present := make(map[string]struct{}, len(profiles))
	for _, p := range profiles {
		k := strings.ToLower(strings.TrimSpace(p.Kind))
		if k != "" && strings.TrimSpace(p.Path) != "" {
			present[k] = struct{}{}
		}
	}

	var missing []string
	for k := range wantSet {
		if _, ok := present[k]; !ok {
			missing = append(missing, k)
		}
	}
	sort.Strings(missing)
	return missing, nil
}

// ResolveThresholds builds the active threshold map for profile + overrides.
func ResolveThresholds(profile string, overrides map[string]ThresholdSpec) (map[string]ThresholdSpec, error) {
	var base map[string]ThresholdSpec
	switch strings.ToLower(strings.TrimSpace(profile)) {
	case "", ProfileBaseline:
		base = BaselineThresholds()
	case ProfileZeroIdle, ProfileZeroIdleVAN:
		base = ZeroIdleThresholds()
	case ProfileZeroIdleDGX:
		base = ZeroIdleDGXThresholds()
	case ProfileWave4:
		base = Wave4Thresholds()
	default:
		return nil, fmt.Errorf("perfgate: unknown profile %q (want %q, %q, %q, or %q)",
			profile, ProfileBaseline, ProfileZeroIdle, ProfileZeroIdleDGX, ProfileWave4)
	}
	for k, ov := range overrides {
		cur := base[k]
		if ov.Max != nil {
			v := *ov.Max
			cur.Max = &v
		}
		if ov.Min != nil {
			v := *ov.Min
			cur.Min = &v
		}
		if ov.Unit != "" {
			cur.Unit = ov.Unit
		}
		if cur.Max == nil && cur.Min == nil {
			return nil, fmt.Errorf("perfgate: threshold override %q must set min or max", k)
		}
		base[k] = cur
	}
	return base, nil
}

// ValidateReceipt validates a hanzo.perf-gate.v1 receipt fail-closed against the
// requested profile ("baseline", "zero-idle", "zero-idle-dgx", or "wave4") and
// optional threshold overrides.
func ValidateReceipt(r *Receipt, profile string, overrides map[string]ThresholdSpec) ValidationResult {
	return ValidateReceiptWithOptions(r, ValidateOptions{
		Profile:   profile,
		Overrides: overrides,
	})
}

// ValidateReceiptWithOptions validates a hanzo.perf-gate.v1 receipt fail-closed
// with profile selection, threshold overrides, and optional pprof profile
// coverage enforcement.
func ValidateReceiptWithOptions(r *Receipt, opts ValidateOptions) ValidationResult {
	profile := opts.Profile
	if profile == "" {
		if r != nil && r.Profile != "" {
			profile = r.Profile
		} else {
			profile = ProfileBaseline
		}
	}
	res := ValidationResult{Profile: profile}
	if r == nil {
		res.Errors = append(res.Errors, "receipt is nil")
		return res
	}
	thresholds, err := ResolveThresholds(profile, opts.Overrides)
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
		return res
	}

	if r.Schema != SchemaPerfGateV1 {
		res.Errors = append(res.Errors, fmt.Sprintf("unexpected schema %q, want %q", r.Schema, SchemaPerfGateV1))
	}
	if len(r.Suites) == 0 {
		res.Errors = append(res.Errors, "receipt carries no suites — refusing to pass over nothing")
	} else {
		for _, s := range r.Suites {
			if s.Status != "pass" {
				res.Errors = append(res.Errors, fmt.Sprintf("suite %q failed (status=%q exit=%d)", s.Name, s.Status, s.ExitCode))
			}
		}
	}
	if !r.Passed {
		res.Errors = append(res.Errors, "receipt passed=false, want true")
	}

	observed := extractObservedMetrics(r)

	// Also evaluate any known Wave 4 / Zero-Idle / Section 7 extended metrics
	// that ARE present even in baseline mode so regressions cannot hide behind
	// a narrower profile.
	knownExtended := ExtendedThresholds()
	for k, spec := range knownExtended {
		if _, req := thresholds[k]; !req {
			if _, present := observed[k]; present {
				thresholds[k] = spec
			}
		}
	}

	names := make([]string, 0, len(thresholds))
	for k := range thresholds {
		names = append(names, k)
	}
	sort.Strings(names)

	for _, name := range names {
		spec := thresholds[name]
		val, ok := observed[name]
		if !ok {
			reason := fmt.Sprintf("missing required metric %q (%s)", name, formatBudget(spec))
			res.Evaluations = append(res.Evaluations, MetricEvaluation{
				Name:   name,
				Budget: spec,
				Passed: false,
				Reason: reason,
			})
			res.Errors = append(res.Errors, reason)
			continue
		}
		v := val
		eval := MetricEvaluation{
			Name:     name,
			Observed: &v,
			Budget:   spec,
			Passed:   true,
		}
		if math.IsNaN(val) || math.IsInf(val, 0) {
			eval.Passed = false
			eval.Reason = fmt.Sprintf("metric %s has non-finite value %v", name, val)
		} else if spec.Max != nil && val > *spec.Max {
			eval.Passed = false
			eval.Reason = fmt.Sprintf("metric %s=%g%s exceeds max budget <= %g%s", name, val, spec.Unit, *spec.Max, spec.Unit)
		} else if spec.Min != nil && val < *spec.Min {
			eval.Passed = false
			eval.Reason = fmt.Sprintf("metric %s=%g%s below min budget >= %g%s", name, val, spec.Unit, *spec.Min, spec.Unit)
		}
		if !eval.Passed {
			res.Errors = append(res.Errors, eval.Reason)
		}
		res.Evaluations = append(res.Evaluations, eval)
	}

	// Evaluate checks (always fail on any explicitly failed check; require all
	// Wave 4 verification gates in wave4 profile).
	checkMap := make(map[string]CheckResult, len(r.Checks))
	for _, c := range r.Checks {
		checkMap[c.Name] = c
		if c.Status != "pass" {
			res.Errors = append(res.Errors, fmt.Sprintf("check %q failed (status=%q detail=%q)", c.Name, c.Status, c.Detail))
		}
	}
	if strings.EqualFold(profile, ProfileWave4) {
		for _, req := range Wave4RequiredChecks() {
			if _, ok := checkMap[req]; !ok {
				res.Errors = append(res.Errors, fmt.Sprintf("missing required wave4 check %q", req))
			}
		}
		// Require pprof profile inventory (cpu/heap/allocs/goroutine/mutex/block) in wave4 mode.
		if len(r.Profiles) == 0 {
			res.Errors = append(res.Errors, "missing pprof profiles inventory in wave4 receipt")
		}
		// Require verified multi-arch OCI digest records in wave4 mode.
		if len(r.OCIImages) == 0 {
			res.Errors = append(res.Errors, "missing oci_images multi-arch digest verification records in wave4 receipt")
		}
	}

	// Validate profile entries are well-formed and satisfy optional coverage requirements.
	for i, p := range r.Profiles {
		if strings.TrimSpace(p.Kind) == "" || strings.TrimSpace(p.Path) == "" {
			res.Errors = append(res.Errors, fmt.Sprintf("profile entry #%d missing kind or path", i))
		}
	}
	var reqProfiles []string
	reqProfiles = append(reqProfiles, r.RequiredProfiles...)
	reqProfiles = append(reqProfiles, opts.RequiredProfiles...)
	if len(reqProfiles) > 0 {
		missing, perr := CheckProfileCoverage(r.Profiles, reqProfiles)
		if perr != nil {
			res.Errors = append(res.Errors, perr.Error())
		} else {
			for _, mk := range missing {
				res.Errors = append(res.Errors, fmt.Sprintf("missing required pprof profile kind %q", mk))
			}
		}
	}

	// Verify any recorded OCI digest entries are valid & passed.
	for _, img := range r.OCIImages {
		if !img.Passed {
			res.Errors = append(res.Errors, fmt.Sprintf("oci digest verification failed for %q: %s", img.Ref, img.Error))
		}
		if !IsImmutableDigestRef(img.Ref) && !IsValidDigest(img.Digest) {
			res.Errors = append(res.Errors, fmt.Sprintf("oci image %q lacks immutable sha256 digest", img.Ref))
		}
	}

	res.Passed = len(res.Errors) == 0
	return res
}

func extractObservedMetrics(r *Receipt) map[string]float64 {
	observed := make(map[string]float64)
	if r == nil {
		return observed
	}
	// 1. First-class Section 7 metric fields on Receipt.
	setIfPresent := func(name string, v *float64) {
		if v != nil {
			observed[name] = *v
		}
	}
	setIfPresent("goroutine_count", r.GoroutineCount)
	setIfPresent("goroutine_leaks", r.GoroutineLeaks)
	setIfPresent("block_contention_ms", r.BlockContentionMS)
	setIfPresent("idle_query_rate_per_sec", r.IdleQueryRatePerSec)
	setIfPresent("workflow_throughput_ops_sec", r.WorkflowThroughputOpsSec)
	setIfPresent("cold_start_ms", r.ColdStartMS)
	setIfPresent("accelerator_utilization_pct", r.AcceleratorUtilizationPct)
	setIfPresent("per_app_incremental_cpu_mc", r.PerAppIncrementalCPUMC)
	setIfPresent("per_app_incremental_mem_mb", r.PerAppIncrementalMemMB)
	setIfPresent("dgx_idle_cpu_sec_per_60s", r.DGXIdleCPUSecPer60s)
	setIfPresent("van_idle_cpu_sec_per_60s", r.VANIdleCPUSecPer60s)

	// 2. Inline thresholds map.
	for k, v := range r.Thresholds {
		if v.Observed != nil {
			observed[k] = *v.Observed
		}
	}
	// 3. Explicit metric samples (later entries win).
	for _, m := range r.Metrics {
		if m.Metric != "" {
			observed[m.Metric] = m.Value
		}
	}
	return observed
}

func formatBudget(spec ThresholdSpec) string {
	var parts []string
	if spec.Min != nil {
		parts = append(parts, fmt.Sprintf(">= %g%s", *spec.Min, spec.Unit))
	}
	if spec.Max != nil {
		parts = append(parts, fmt.Sprintf("<= %g%s", *spec.Max, spec.Unit))
	}
	if len(parts) == 0 {
		return "unbounded"
	}
	return strings.Join(parts, " and ")
}

// ParseReceiptJSON unmarshals raw JSON bytes into a Receipt.
func ParseReceiptJSON(raw []byte) (*Receipt, error) {
	var r Receipt
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("perfgate: invalid receipt JSON: %w", err)
	}
	return &r, nil
}

// RenderMarkdown renders a deterministic human- and machine-friendly Markdown
// summary receipt from a Receipt and its ValidationResult.
func RenderMarkdown(r *Receipt, vr ValidationResult) string {
	var b strings.Builder
	verdict := "PASS"
	if !vr.Passed {
		verdict = "FAIL"
	}
	b.WriteString("## Hanzo CI Performance & Stability Gate Receipt\n\n")
	fmt.Fprintf(&b, "- **Schema:** `%s`\n", r.Schema)
	fmt.Fprintf(&b, "- **Profile:** `%s`\n", vr.Profile)
	if r.Commit != "" {
		fmt.Fprintf(&b, "- **Commit:** `%s`\n", r.Commit)
	}
	if r.GeneratedAt != "" {
		fmt.Fprintf(&b, "- **Generated At:** `%s`\n", r.GeneratedAt)
	} else {
		fmt.Fprintf(&b, "- **Generated At:** `%s`\n", time.Now().UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(&b, "- **Verdict:** **%s**\n\n", verdict)

	b.WriteString("### Budget Metrics\n\n")
	b.WriteString("| Metric | Observed | Budget | Verdict |\n|---|---:|---:|---|\n")
	for _, ev := range vr.Evaluations {
		obs := "MISSING"
		if ev.Observed != nil {
			obs = fmt.Sprintf("%g%s", *ev.Observed, ev.Budget.Unit)
		}
		v := "PASS"
		if !ev.Passed {
			v = "FAIL"
		}
		fmt.Fprintf(&b, "| `%s` | %s | %s | %s |\n", ev.Name, obs, formatBudget(ev.Budget), v)
	}

	if len(r.Checks) > 0 {
		b.WriteString("\n### Verification Gates\n\n")
		b.WriteString("| Check | Status | Detail |\n|---|---|---|\n")
		for _, c := range r.Checks {
			fmt.Fprintf(&b, "| `%s` | %s | %s |\n", c.Name, strings.ToUpper(c.Status), c.Detail)
		}
	}

	if len(r.Profiles) > 0 {
		b.WriteString("\n### Captured Profiles (pprof)\n\n")
		b.WriteString("| Kind | Path | Summary |\n|---|---|---|\n")
		for _, p := range r.Profiles {
			fmt.Fprintf(&b, "| `%s` | `%s` | %s |\n", p.Kind, p.Path, p.Summary)
		}
	}

	if len(r.OCIImages) > 0 {
		b.WriteString("\n### Multi-Arch Immutable OCI Digests\n\n")
		b.WriteString("| Image Ref | Digest | Platforms | Verdict |\n|---|---|---|---|\n")
		for _, img := range r.OCIImages {
			v := "PASS"
			if !img.Passed {
				v = "FAIL"
			}
			fmt.Fprintf(&b, "| `%s` | `%s` | `%s` | %s |\n", img.Ref, img.Digest, strings.Join(img.Platforms, ","), v)
		}
	}

	if len(vr.Errors) > 0 {
		b.WriteString("\n### Failures\n\n")
		for _, e := range vr.Errors {
			fmt.Fprintf(&b, "- %s\n", e)
		}
	}
	return b.String()
}
