package perfgate

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func sampleQualifiedReceipt(commit string) Receipt {
	return Receipt{
		Schema:      SchemaPerfGateV1,
		Profile:     ProfileZeroIdle,
		GeneratedAt: "2026-12-10T23:00:00Z",
		Commit:      commit,
		Passed:      true,
		Suites: []SuiteResult{
			{Name: "zero_idle_gate", Status: "pass", ExitCode: 0, DurationMS: 250},
		},
		GoroutineCount:            ptrFloat(180),
		GoroutineLeaks:            ptrFloat(0),
		BlockContentionMS:         ptrFloat(4.0),
		IdleQueryRatePerSec:       ptrFloat(0.02),
		WorkflowThroughputOpsSec:  ptrFloat(240.0),
		ColdStartMS:               ptrFloat(420.0),
		AcceleratorUtilizationPct: ptrFloat(84.0),
		PerAppIncrementalCPUMC:    ptrFloat(22.0),
		PerAppIncrementalMemMB:    ptrFloat(48.0),
		DGXIdleCPUSecPer60s:       ptrFloat(0.45),
		VANIdleCPUSecPer60s:       ptrFloat(1.20),
		Metrics: []MetricSample{
			{Metric: "idle_cpu_millicores", Value: 20.0, Unit: "m"},
			{Metric: "idle_cpu_sec_per_60s", Value: 1.20, Unit: "s/60s"},
			{Metric: "tasks_idle_alloc_mb_per_60s", Value: 12.0, Unit: "MB/60s"},
			{Metric: "heap_inuse_mb", Value: 96.0, Unit: "MB"},
			{Metric: "mutex_contention_delay_ms", Value: 2.0, Unit: "ms"},
			{Metric: "pg_total_conns", Value: 40.0, Unit: "conns"},
			{Metric: "idle_pg_conns", Value: 16.0, Unit: "conns"},
			{Metric: "full_tenant_polling_scans", Value: 0.0, Unit: "scans"},
			{Metric: "local_health_p95_ms", Value: 1.5, Unit: "ms"},
			{Metric: "tasks_claim_p95_ms", Value: 6.0, Unit: "ms"},
			{Metric: "tasks_throughput_ops_sec", Value: 500.0, Unit: "ops/s"},
			{Metric: "retry_amplification_factor", Value: 1.2, Unit: "x"},
		},
		Profiles: []ProfileArtifact{
			{Kind: "cpu", Path: "profiles/cpu.pb.gz", Summary: "0.45s/60s DGX"},
			{Kind: "heap", Path: "profiles/heap.pb.gz", Summary: "96 MB"},
			{Kind: "allocs", Path: "profiles/allocs.pb.gz", Summary: "12 MB/60s"},
			{Kind: "goroutine", Path: "profiles/goroutine.pb.gz", Summary: "180 goroutines"},
			{Kind: "mutex", Path: "profiles/mutex.pb.gz", Summary: "2.0 ms"},
			{Kind: "block", Path: "profiles/block.pb.gz", Summary: "4.0 ms"},
		},
	}
}

func TestValidateZeroIdleProfilesAndFirstClassFields(t *testing.T) {
	r := sampleQualifiedReceipt("aaa1111")

	// 1. ProfileZeroIdle (VAN <= 3.0s/60s) passes.
	vr := ValidateReceipt(&r, ProfileZeroIdle, nil)
	if !vr.Passed {
		t.Fatalf("expected ProfileZeroIdle to pass, errors: %v", vr.Errors)
	}

	// 2. ProfileZeroIdleDGX (DGX <= 1.0s/60s) rejects idle_cpu_sec_per_60s=1.20.
	vrDGXFail := ValidateReceipt(&r, ProfileZeroIdleDGX, nil)
	if vrDGXFail.Passed {
		t.Fatalf("expected ProfileZeroIdleDGX to reject idle_cpu_sec_per_60s=1.20 (>1.0)")
	}
	if !strings.Contains(strings.Join(vrDGXFail.Errors, "; "), "idle_cpu_sec_per_60s") {
		t.Fatalf("expected idle_cpu_sec_per_60s error, got: %v", vrDGXFail.Errors)
	}

	// Lower idle_cpu_sec_per_60s to 0.85 -> ProfileZeroIdleDGX passes.
	rDGX := sampleQualifiedReceipt("bbb2222")
	rDGX.Metrics = append(rDGX.Metrics, MetricSample{Metric: "idle_cpu_sec_per_60s", Value: 0.85, Unit: "s/60s"})
	if vrOK := ValidateReceipt(&rDGX, ProfileZeroIdleDGX, nil); !vrOK.Passed {
		t.Fatalf("expected ProfileZeroIdleDGX to pass at 0.85s/60s, errors: %v", vrOK.Errors)
	}

	// 3. First-class metric budget breaches fail closed even in baseline mode.
	breaches := []struct {
		name   string
		mutate func(*Receipt)
		want   string
	}{
		{"goroutine_count > 1000", func(x *Receipt) { x.GoroutineCount = ptrFloat(1200) }, "goroutine_count"},
		{"goroutine_leaks > 0", func(x *Receipt) { x.GoroutineLeaks = ptrFloat(1) }, "goroutine_leaks"},
		{"block_contention_ms > 50", func(x *Receipt) { x.BlockContentionMS = ptrFloat(75.5) }, "block_contention_ms"},
		{"idle_query_rate_per_sec > 0.1", func(x *Receipt) { x.IdleQueryRatePerSec = ptrFloat(0.25) }, "idle_query_rate_per_sec"},
		{"workflow_throughput_ops_sec < 50", func(x *Receipt) { x.WorkflowThroughputOpsSec = ptrFloat(25) }, "workflow_throughput_ops_sec"},
		{"cold_start_ms > 2000", func(x *Receipt) { x.ColdStartMS = ptrFloat(2500) }, "cold_start_ms"},
		{"accelerator_utilization_pct > 100", func(x *Receipt) { x.AcceleratorUtilizationPct = ptrFloat(105) }, "accelerator_utilization_pct"},
		{"per_app_incremental_cpu_mc > 100", func(x *Receipt) { x.PerAppIncrementalCPUMC = ptrFloat(150) }, "per_app_incremental_cpu_mc"},
		{"per_app_incremental_mem_mb > 256", func(x *Receipt) { x.PerAppIncrementalMemMB = ptrFloat(300) }, "per_app_incremental_mem_mb"},
		{"dgx_idle_cpu_sec_per_60s > 1.0", func(x *Receipt) { x.DGXIdleCPUSecPer60s = ptrFloat(1.2) }, "dgx_idle_cpu_sec_per_60s"},
	}
	for _, tc := range breaches {
		t.Run(tc.name, func(t *testing.T) {
			x := sampleQualifiedReceipt("ccc3333")
			tc.mutate(&x)
			res := ValidateReceipt(&x, ProfileBaseline, nil)
			if res.Passed {
				t.Fatalf("expected failure for %s", tc.name)
			}
			if !strings.Contains(strings.Join(res.Errors, "; "), tc.want) {
				t.Fatalf("expected error mentioning %q, got %v", tc.want, res.Errors)
			}
		})
	}
}

func TestProfileCoverageChecks(t *testing.T) {
	r := sampleQualifiedReceipt("prof111")

	// All 6 profile kinds present passes with "all".
	vr := ValidateReceiptWithOptions(&r, ValidateOptions{
		Profile:          ProfileZeroIdle,
		RequiredProfiles: []string{"all"},
	})
	if !vr.Passed {
		t.Fatalf("expected full 6-profile inventory to pass, errors: %v", vr.Errors)
	}

	// Removing block & goroutine profiles fails when required.
	r.Profiles = r.Profiles[:3] // cpu, heap, allocs only
	vrMissing := ValidateReceiptWithOptions(&r, ValidateOptions{
		Profile:          ProfileZeroIdle,
		RequiredProfiles: KnownProfileKinds(),
	})
	if vrMissing.Passed {
		t.Fatalf("expected missing goroutine/mutex/block profiles to fail")
	}
	joined := strings.Join(vrMissing.Errors, "; ")
	for _, k := range []string{"goroutine", "mutex", "block"} {
		if !strings.Contains(joined, k) {
			t.Errorf("expected missing profile kind %q in errors: %s", k, joined)
		}
	}

	// Receipt-level required_profiles is enforced by ValidateReceipt too.
	r.RequiredProfiles = []string{"cpu", "block"}
	if vrReq := ValidateReceipt(&r, ProfileZeroIdle, nil); vrReq.Passed {
		t.Fatalf("expected receipt required_profiles=[cpu,block] to fail when block is missing")
	}

	// Unknown required profile kind fails closed.
	r.RequiredProfiles = []string{"bogus_kind"}
	if vrBad := ValidateReceipt(&r, ProfileZeroIdle, nil); vrBad.Passed {
		t.Fatalf("expected unknown required profile kind to fail")
	}
}

func TestCompareBaselinePassImprovementAndTolerance(t *testing.T) {
	base := sampleQualifiedReceipt("v1.0.0-abc")
	curr := sampleQualifiedReceipt("v1.1.0-def")

	// Improvements (lower CPU, higher throughput) + minor within-15% bump (cold_start +10%).
	curr.DGXIdleCPUSecPer60s = ptrFloat(0.35)       // improved
	curr.WorkflowThroughputOpsSec = ptrFloat(290.0) // improved (higher-is-better)
	curr.ColdStartMS = ptrFloat(462.0)              // +10% (<= 15% tolerance)

	report := CompareBaseline(base, curr, DiffOptions{})
	if !report.Passed {
		t.Fatalf("expected pass for improved/within-tolerance release, errors: %v", report.Errors)
	}
	if report.Schema != SchemaPerfDiffV1 {
		t.Fatalf("unexpected schema %q, want %q", report.Schema, SchemaPerfDiffV1)
	}
	if report.MaxRegressionPct != DefaultMaxRegressionPct {
		t.Fatalf("unexpected default max regression pct %g", report.MaxRegressionPct)
	}
	if report.ImprovedCount < 2 || report.RegressedCount != 0 {
		t.Fatalf("unexpected counts: improved=%d regressed=%d", report.ImprovedCount, report.RegressedCount)
	}

	// Verify JSON serialization + Markdown rendering.
	rawJSON, err := MarshalDiffJSON(report)
	if err != nil {
		t.Fatalf("MarshalDiffJSON failed: %v", err)
	}
	var roundTrip DiffReport
	if err := json.Unmarshal(rawJSON, &roundTrip); err != nil {
		t.Fatalf("Unmarshal DiffReport failed: %v", err)
	}
	if roundTrip.Schema != SchemaPerfDiffV1 || !roundTrip.Passed || roundTrip.ComparedCount != report.ComparedCount {
		t.Fatalf("round-trip mismatch: %+v", roundTrip)
	}

	md := RenderDiffMarkdown(report)
	for _, needle := range []string{
		"Hanzo Release-to-Release Performance Regression Diff",
		"`hanzo.perf-diff.v1`",
		"`v1.0.0-abc`",
		"`v1.1.0-def`",
		"**PASS**",
		"`dgx_idle_cpu_sec_per_60s`",
		"`workflow_throughput_ops_sec`",
		"IMPROVED",
		"WITHIN TOLERANCE",
	} {
		if !strings.Contains(md, needle) {
			t.Errorf("Markdown diff missing %q:\n%s", needle, md)
		}
	}
}

func TestCompareBaselineNearZeroFloorAndStrictZero(t *testing.T) {
	// Near-zero noise (0.0 -> 0.05) must NOT false-positive on normal metrics.
	base := Receipt{
		Commit: "base",
		Metrics: []MetricSample{
			{Metric: "idle_cpu_sec_per_60s", Value: 0.0, Unit: "s/60s"},
			{Metric: "mutex_contention_delay_ms", Value: 0.0, Unit: "ms"},
			{Metric: "custom_near_zero_metric", Value: 0.0},
			{Metric: "full_tenant_polling_scans", Value: 0.0, Unit: "scans"},
			{Metric: "goroutine_leaks", Value: 0.0, Unit: "leaks"},
		},
	}
	currNoise := Receipt{
		Commit: "noise",
		Metrics: []MetricSample{
			{Metric: "idle_cpu_sec_per_60s", Value: 0.05, Unit: "s/60s"},
			{Metric: "mutex_contention_delay_ms", Value: 0.05, Unit: "ms"},
			{Metric: "custom_near_zero_metric", Value: 0.05},
			{Metric: "full_tenant_polling_scans", Value: 0.0, Unit: "scans"},
			{Metric: "goroutine_leaks", Value: 0.0, Unit: "leaks"},
		},
	}
	noiseReport := CompareBaseline(base, currNoise, DiffOptions{})
	if !noiseReport.Passed {
		t.Fatalf("expected 0.0 -> 0.05 near-zero noise to pass within abs floor, errors: %v", noiseReport.Errors)
	}
	// Verify JSON marshals cleanly even when baseline is 0.0 (no +Inf panic!).
	if _, err := MarshalDiffJSON(noiseReport); err != nil {
		t.Fatalf("MarshalDiffJSON failed on zero-baseline diff: %v", err)
	}

	// Exceeding abs floor from 0.0 (e.g. 0.0 -> 0.5 on idle_cpu_sec_per_60s where floor=0.1) MUST fail.
	currRealJump := Receipt{
		Commit: "jump",
		Metrics: []MetricSample{
			{Metric: "idle_cpu_sec_per_60s", Value: 0.5, Unit: "s/60s"},
		},
	}
	if jumpReport := CompareBaseline(base, currRealJump, DiffOptions{}); jumpReport.Passed {
		t.Fatalf("expected 0.0 -> 0.5 jump above abs floor to fail")
	}

	// Strict 0-tolerance: full_tenant_polling_scans 0 -> 1 MUST fail hard.
	currPoll := Receipt{
		Commit: "poll-reg",
		Metrics: []MetricSample{
			{Metric: "full_tenant_polling_scans", Value: 1.0, Unit: "scans"},
		},
	}
	pollRep := CompareBaseline(base, currPoll, DiffOptions{})
	if pollRep.Passed || pollRep.RegressedCount != 1 {
		t.Fatalf("expected strict-0 regression for full_tenant_polling_scans 0->1, got %+v", pollRep)
	}

	// Strict 0-tolerance: goroutine_leaks 0 -> 1 MUST fail hard.
	currLeak := Receipt{
		Commit: "leak-reg",
		Metrics: []MetricSample{
			{Metric: "goroutine_leaks", Value: 1.0, Unit: "leaks"},
		},
	}
	leakRep := CompareBaseline(base, currLeak, DiffOptions{})
	if leakRep.Passed || leakRep.RegressedCount != 1 {
		t.Fatalf("expected strict-0 regression for goroutine_leaks 0->1, got %+v", leakRep)
	}
}

func TestCompareBaselineDirectionalRegressionsAndWaivers(t *testing.T) {
	base := sampleQualifiedReceipt("v1.0.0")
	curr := sampleQualifiedReceipt("v1.1.0")

	// 1. Lower-is-better regression: cold_start_ms 420 -> 550 (+30.95% > 15%).
	// 2. Higher-is-better regression: workflow_throughput_ops_sec 240 -> 180 (-25% > 15%).
	// 3. Higher-is-better regression: accelerator_utilization_pct 84 -> 60 (-28.57% > 15%).
	curr.ColdStartMS = ptrFloat(550.0)
	curr.WorkflowThroughputOpsSec = ptrFloat(180.0)
	curr.AcceleratorUtilizationPct = ptrFloat(60.0)

	// Unwaived: MUST fail with 3 regressions.
	rep := CompareBaseline(base, curr, DiffOptions{})
	if rep.Passed || rep.RegressedCount != 3 {
		t.Fatalf("expected 3 unexplained regressions, got passed=%v regressed=%d errors=%v",
			rep.Passed, rep.RegressedCount, rep.Errors)
	}

	// Empty / whitespace waiver justification MUST be rejected fail-closed.
	repBlankWaiver := CompareBaseline(base, curr, DiffOptions{
		Waivers: map[string]string{
			"cold_start_ms":               "   ",
			"workflow_throughput_ops_sec": "intentional schema backfill",
			"accelerator_utilization_pct": "MIG partition sizing test",
		},
	})
	if repBlankWaiver.Passed || repBlankWaiver.RegressedCount != 1 || repBlankWaiver.WaivedCount != 2 {
		t.Fatalf("expected blank waiver rejection (1 regressed, 2 waived), got %+v", repBlankWaiver)
	}

	// Documented justifications for all 3 (2 via opts, 1 via receipt.Waivers): PASS with 3 waived.
	curr.Waivers = map[string]string{
		"cold_start_ms": "Added TLS cert pre-verification on startup (tracked in #412)",
	}
	repWaived := CompareBaseline(base, curr, DiffOptions{
		Waivers: map[string]string{
			"workflow_throughput_ops_sec": "Strict fsync enabled for durable audit log",
			"accelerator_utilization_pct": "Switched to fp16 batch calibration profile",
		},
	})
	if !repWaived.Passed || repWaived.WaivedCount != 3 || repWaived.RegressedCount != 0 {
		t.Fatalf("expected all 3 documented waivers to pass, got passed=%v waived=%d regressed=%d errors=%v",
			repWaived.Passed, repWaived.WaivedCount, repWaived.RegressedCount, repWaived.Errors)
	}
	md := RenderDiffMarkdown(repWaived)
	if !strings.Contains(md, "### Documented Waivers") || !strings.Contains(md, "tracked in #412") {
		t.Fatalf("expected Documented Waivers section in Markdown:\n%s", md)
	}
}

func TestCompareBaselineFailClosedEdgeCases(t *testing.T) {
	// Zero comparable metrics fails closed.
	r1 := Receipt{Metrics: []MetricSample{{Metric: "metric_a", Value: 10}}}
	r2 := Receipt{Metrics: []MetricSample{{Metric: "metric_b", Value: 10}}}
	rep := CompareBaseline(r1, r2, DiffOptions{})
	if rep.Passed {
		t.Fatalf("expected fail-closed when zero comparable metrics exist")
	}

	// FailOnMissing rejects dropped baseline metrics.
	r3 := Receipt{Metrics: []MetricSample{{Metric: "metric_a", Value: 10}, {Metric: "metric_c", Value: 5}}}
	r4 := Receipt{Metrics: []MetricSample{{Metric: "metric_a", Value: 10}}}
	repMissing := CompareBaseline(r3, r4, DiffOptions{FailOnMissing: true})
	if repMissing.Passed || len(repMissing.MissingInCurrent) != 1 {
		t.Fatalf("expected FailOnMissing failure, got %+v", repMissing)
	}

	// Non-finite value fails closed.
	rNaN := Receipt{Metrics: []MetricSample{{Metric: "metric_a", Value: math.NaN()}}}
	repNaN := CompareBaseline(r1, rNaN, DiffOptions{})
	if repNaN.Passed || repNaN.RegressedCount != 1 {
		t.Fatalf("expected NaN metric to fail closed, got %+v", repNaN)
	}
}
