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
	// DefaultMaxRegressionPct is the default release-to-release regression budget
	// (15%) before an unexplained regression fails the gate.
	DefaultMaxRegressionPct = 15.0

	// DefaultAbsFloor is the default absolute delta floor below which tiny
	// near-zero fluctuations (for example 0.0 -> 0.05) do not trigger a
	// false-positive regression. Strict-zero metrics bypass this floor.
	DefaultAbsFloor = 0.1

	// Metric comparison verdicts.
	VerdictImproved        = "improved"
	VerdictUnchanged       = "unchanged"
	VerdictWithinTolerance = "within_tolerance"
	VerdictWaived          = "waived"
	VerdictRegressed       = "regressed"
)

// MetricDirection declares whether smaller or larger values are better when
// comparing a release against its qualified baseline.
type MetricDirection string

const (
	DirectionLowerIsBetter  MetricDirection = "lower_is_better"
	DirectionHigherIsBetter MetricDirection = "higher_is_better"
)

// MetricDiffPolicy controls how a single metric is compared between baseline
// and current releases.
type MetricDiffPolicy struct {
	Direction  MetricDirection `json:"direction"`
	AbsFloor   float64         `json:"abs_floor"`
	StrictZero bool            `json:"strict_zero,omitempty"`
	Unit       string          `json:"unit,omitempty"`
}

// DiffOptions configures CompareBaseline behavior.
type DiffOptions struct {
	// MaxRegressionPct is the maximum allowed relative regression percentage
	// before a metric fails. Defaults to DefaultMaxRegressionPct (15.0) when
	// <= 0 unless AllowZeroRegressionPct is true.
	MaxRegressionPct       float64
	AllowZeroRegressionPct bool

	// DefaultAbsFloor overrides DefaultAbsFloor for metrics without a custom
	// AbsFloors override or StrictZero policy.
	DefaultAbsFloor *float64
	// AbsFloors overrides per-metric absolute delta floor tolerances.
	AbsFloors map[string]float64
	// Directions overrides per-metric lower/higher-is-better directionality.
	Directions map[string]MetricDirection
	// StrictZeroMetrics enables or disables strict 0-tolerance for specific metrics.
	StrictZeroMetrics map[string]bool
	// Waivers maps metric names to non-empty documented justification strings.
	// Empty or whitespace-only justifications are rejected fail-closed.
	Waivers map[string]string
	// FailOnMissing causes metrics present in baseline but absent in current to fail.
	FailOnMissing bool
}

// MetricDiff records the release-to-release comparison for a single metric.
type MetricDiff struct {
	Metric           string          `json:"metric"`
	Unit             string          `json:"unit,omitempty"`
	Direction        MetricDirection `json:"direction"`
	Baseline         float64         `json:"baseline"`
	Current          float64         `json:"current"`
	Delta            float64         `json:"delta"`
	DeltaPct         *float64        `json:"delta_pct,omitempty"`
	AbsFloor         float64         `json:"abs_floor"`
	StrictZero       bool            `json:"strict_zero,omitempty"`
	MaxRegressionPct float64         `json:"max_regression_pct"`
	Verdict          string          `json:"verdict"`
	Waiver           string          `json:"waiver,omitempty"`
	Reason           string          `json:"reason,omitempty"`
}

// DiffReport is the canonical machine-readable hanzo.perf-diff.v1 document.
type DiffReport struct {
	Schema           string       `json:"schema"`
	GeneratedAt      string       `json:"generated_at"`
	BaselineCommit   string       `json:"baseline_commit,omitempty"`
	CurrentCommit    string       `json:"current_commit,omitempty"`
	MaxRegressionPct float64      `json:"max_regression_pct"`
	Passed           bool         `json:"passed"`
	ComparedCount    int          `json:"compared_count"`
	ImprovedCount    int          `json:"improved_count"`
	RegressedCount   int          `json:"regressed_count"`
	WaivedCount      int          `json:"waived_count"`
	Comparisons      []MetricDiff `json:"comparisons"`
	MissingInCurrent []string     `json:"missing_in_current,omitempty"`
	AddedInCurrent   []string     `json:"added_in_current,omitempty"`
	Errors           []string     `json:"errors,omitempty"`
}

// DefaultMetricPolicies returns the canonical comparison policies for every
// known Wave 4 / Section 7 Zero-Idle metric.
func DefaultMetricPolicies() map[string]MetricDiffPolicy {
	return map[string]MetricDiffPolicy{
		// Strict 0-tolerance safety invariants: any increase above baseline fails.
		"full_tenant_polling_scans": {Direction: DirectionLowerIsBetter, AbsFloor: 0, StrictZero: true, Unit: "scans"},
		"goroutine_leaks":           {Direction: DirectionLowerIsBetter, AbsFloor: 0, StrictZero: true, Unit: "leaks"},

		// Higher-is-better throughput & utilization metrics.
		"tasks_throughput_ops_sec":    {Direction: DirectionHigherIsBetter, AbsFloor: 1.0, Unit: "ops/s"},
		"workflow_throughput_ops_sec": {Direction: DirectionHigherIsBetter, AbsFloor: 1.0, Unit: "ops/s"},
		"accelerator_utilization_pct": {Direction: DirectionHigherIsBetter, AbsFloor: 1.0, Unit: "%"},

		// Lower-is-better CPU, memory, contention, DB, latency, and cost metrics.
		"idle_cpu_millicores":         {Direction: DirectionLowerIsBetter, AbsFloor: 1.0, Unit: "m"},
		"idle_cpu_sec_per_60s":        {Direction: DirectionLowerIsBetter, AbsFloor: 0.1, Unit: "s/60s"},
		"dgx_idle_cpu_sec_per_60s":    {Direction: DirectionLowerIsBetter, AbsFloor: 0.1, Unit: "s/60s"},
		"van_idle_cpu_sec_per_60s":    {Direction: DirectionLowerIsBetter, AbsFloor: 0.1, Unit: "s/60s"},
		"loaded_cpu_millicores":       {Direction: DirectionLowerIsBetter, AbsFloor: 10.0, Unit: "m"},
		"tasks_idle_alloc_mb_per_60s": {Direction: DirectionLowerIsBetter, AbsFloor: 1.0, Unit: "MB/60s"},
		"heap_inuse_mb":               {Direction: DirectionLowerIsBetter, AbsFloor: 4.0, Unit: "MB"},
		"mutex_contention_delay_ms":   {Direction: DirectionLowerIsBetter, AbsFloor: 0.5, Unit: "ms"},
		"block_contention_ms":         {Direction: DirectionLowerIsBetter, AbsFloor: 0.5, Unit: "ms"},
		"goroutine_count":             {Direction: DirectionLowerIsBetter, AbsFloor: 5.0, Unit: "goroutines"},
		"pg_total_conns":              {Direction: DirectionLowerIsBetter, AbsFloor: 2.0, Unit: "conns"},
		"idle_pg_conns":               {Direction: DirectionLowerIsBetter, AbsFloor: 2.0, Unit: "conns"},
		"pg_pss_mb":                   {Direction: DirectionLowerIsBetter, AbsFloor: 8.0, Unit: "MB"},
		"idle_query_rate_per_sec":     {Direction: DirectionLowerIsBetter, AbsFloor: 0.02, Unit: "qps"},
		"local_health_p95_ms":         {Direction: DirectionLowerIsBetter, AbsFloor: 0.25, Unit: "ms"},
		"tasks_claim_p95_ms":          {Direction: DirectionLowerIsBetter, AbsFloor: 0.5, Unit: "ms"},
		"retry_amplification_factor":  {Direction: DirectionLowerIsBetter, AbsFloor: 0.1, Unit: "x"},
		"cold_start_ms":               {Direction: DirectionLowerIsBetter, AbsFloor: 25.0, Unit: "ms"},
		"per_app_incremental_cpu_mc":  {Direction: DirectionLowerIsBetter, AbsFloor: 2.0, Unit: "m"},
		"per_app_incremental_mem_mb":  {Direction: DirectionLowerIsBetter, AbsFloor: 4.0, Unit: "MB"},
	}
}

// MetricPolicy resolves the effective comparison policy for a metric name,
// applying any explicit DiffOptions overrides.
func MetricPolicy(name string, opts DiffOptions) MetricDiffPolicy {
	policies := DefaultMetricPolicies()
	pol, ok := policies[name]
	if !ok {
		dir := DirectionLowerIsBetter
		lower := strings.ToLower(name)
		if strings.Contains(lower, "throughput") ||
			strings.HasSuffix(lower, "_ops_sec") ||
			strings.HasSuffix(lower, "utilization_pct") {
			dir = DirectionHigherIsBetter
		}
		floor := DefaultAbsFloor
		if opts.DefaultAbsFloor != nil {
			floor = *opts.DefaultAbsFloor
		}
		pol = MetricDiffPolicy{
			Direction: dir,
			AbsFloor:  floor,
		}
	} else if opts.DefaultAbsFloor != nil && !pol.StrictZero {
		pol.AbsFloor = *opts.DefaultAbsFloor
	}

	if d, exists := opts.Directions[name]; exists && (d == DirectionLowerIsBetter || d == DirectionHigherIsBetter) {
		pol.Direction = d
	}
	if sz, exists := opts.StrictZeroMetrics[name]; exists {
		pol.StrictZero = sz
		if sz {
			pol.AbsFloor = 0
		}
	}
	if af, exists := opts.AbsFloors[name]; exists && !pol.StrictZero {
		pol.AbsFloor = af
	}
	return pol
}

// CompareBaseline compares every comparable numeric metric in current against
// baseline and detects material unexplained regressions fail-closed.
func CompareBaseline(baseline, current Receipt, opts DiffOptions) DiffReport {
	maxRegPct := opts.MaxRegressionPct
	if maxRegPct < 0 || (maxRegPct == 0 && !opts.AllowZeroRegressionPct) {
		maxRegPct = DefaultMaxRegressionPct
	}

	report := DiffReport{
		Schema:           SchemaPerfDiffV1,
		GeneratedAt:      time.Now().UTC().Format(time.RFC3339),
		BaselineCommit:   baseline.Commit,
		CurrentCommit:    current.Commit,
		MaxRegressionPct: maxRegPct,
		Comparisons:      make([]MetricDiff, 0),
	}

	// Merge receipt-level waivers with explicit DiffOptions waivers (opts take precedence).
	waivers := make(map[string]string)
	for k, v := range current.Waivers {
		waivers[k] = v
	}
	for k, v := range opts.Waivers {
		waivers[k] = v
	}

	baseMetrics := extractObservedMetrics(&baseline)
	currMetrics := extractObservedMetrics(&current)
	units := extractMetricUnits(&baseline, &current)

	allKeys := make(map[string]struct{}, len(baseMetrics)+len(currMetrics))
	for k := range baseMetrics {
		allKeys[k] = struct{}{}
	}
	for k := range currMetrics {
		allKeys[k] = struct{}{}
	}
	sortedKeys := make([]string, 0, len(allKeys))
	for k := range allKeys {
		sortedKeys = append(sortedKeys, k)
	}
	sort.Strings(sortedKeys)

	for _, name := range sortedKeys {
		bVal, inBase := baseMetrics[name]
		cVal, inCurr := currMetrics[name]
		if inBase && !inCurr {
			report.MissingInCurrent = append(report.MissingInCurrent, name)
			if opts.FailOnMissing {
				report.Errors = append(report.Errors, fmt.Sprintf("metric %q present in baseline (%g) is missing in current receipt", name, bVal))
			}
			continue
		}
		if !inBase && inCurr {
			report.AddedInCurrent = append(report.AddedInCurrent, name)
			continue
		}

		pol := MetricPolicy(name, opts)
		unit := units[name]
		if unit == "" {
			unit = pol.Unit
		}

		md := MetricDiff{
			Metric:           name,
			Unit:             unit,
			Direction:        pol.Direction,
			Baseline:         bVal,
			Current:          cVal,
			AbsFloor:         pol.AbsFloor,
			StrictZero:       pol.StrictZero,
			MaxRegressionPct: maxRegPct,
		}

		if math.IsNaN(bVal) || math.IsInf(bVal, 0) || math.IsNaN(cVal) || math.IsInf(cVal, 0) {
			md.Verdict = VerdictRegressed
			md.Reason = fmt.Sprintf("metric %s has non-finite value (baseline=%v, current=%v)", name, bVal, cVal)
			report.RegressedCount++
			report.Errors = append(report.Errors, md.Reason)
			report.Comparisons = append(report.Comparisons, md)
			continue
		}

		delta := cVal - bVal
		md.Delta = roundTo(delta, 6)
		if bVal != 0 {
			rawPct := (delta / math.Abs(bVal)) * 100.0
			p := roundTo(rawPct, 2)
			md.DeltaPct = &p
		} else if cVal == 0 {
			zero := 0.0
			md.DeltaPct = &zero
		}

		// Compute adverse delta (positive = worse).
		adverse := delta
		if pol.Direction == DirectionHigherIsBetter {
			adverse = bVal - cVal
		}

		isRegression := false
		var regReason string

		switch {
		case pol.StrictZero:
			if adverse > 0 {
				isRegression = true
				regReason = fmt.Sprintf("strict 0-tolerance metric %s regressed from %g%s to %g%s (+%g%s)",
					name, bVal, unit, cVal, unit, adverse, unit)
			} else if adverse < 0 {
				md.Verdict = VerdictImproved
				report.ImprovedCount++
			} else {
				md.Verdict = VerdictUnchanged
			}

		case adverse < 0:
			md.Verdict = VerdictImproved
			report.ImprovedCount++

		case adverse == 0:
			md.Verdict = VerdictUnchanged

		case adverse <= pol.AbsFloor:
			md.Verdict = VerdictWithinTolerance
			md.Reason = fmt.Sprintf("delta %g%s within absolute floor tolerance <= %g%s", adverse, unit, pol.AbsFloor, unit)

		default:
			// adverse > pol.AbsFloor
			if bVal == 0 {
				isRegression = true
				regReason = fmt.Sprintf("metric %s regressed from 0%s to %g%s (exceeds abs floor %g%s)",
					name, unit, cVal, unit, pol.AbsFloor, unit)
			} else {
				adversePct := (adverse / math.Abs(bVal)) * 100.0
				if adversePct > maxRegPct {
					isRegression = true
					if pol.Direction == DirectionHigherIsBetter {
						regReason = fmt.Sprintf("higher-is-better metric %s dropped from %g%s to %g%s (-%.2f%% exceeds max regression %.2f%%)",
							name, bVal, unit, cVal, unit, adversePct, maxRegPct)
					} else {
						regReason = fmt.Sprintf("metric %s regressed from %g%s to %g%s (+%.2f%% exceeds max regression %.2f%%)",
							name, bVal, unit, cVal, unit, adversePct, maxRegPct)
					}
				} else {
					md.Verdict = VerdictWithinTolerance
				}
			}
		}

		if isRegression {
			if rawJustification, hasWaiver := waivers[name]; hasWaiver {
				justification := strings.TrimSpace(rawJustification)
				if justification == "" {
					md.Verdict = VerdictRegressed
					md.Reason = regReason + " (waiver rejected: empty justification)"
					report.RegressedCount++
					report.Errors = append(report.Errors, md.Reason)
				} else {
					md.Verdict = VerdictWaived
					md.Waiver = justification
					md.Reason = regReason
					report.WaivedCount++
				}
			} else {
				md.Verdict = VerdictRegressed
				md.Reason = regReason
				report.RegressedCount++
				report.Errors = append(report.Errors, regReason)
			}
		}

		report.Comparisons = append(report.Comparisons, md)
	}

	report.ComparedCount = len(report.Comparisons)
	if report.ComparedCount == 0 {
		report.Errors = append(report.Errors, "no comparable numeric metrics between baseline and current receipts")
	}
	report.Passed = len(report.Errors) == 0
	return report
}

func extractMetricUnits(baseline, current *Receipt) map[string]string {
	units := make(map[string]string)
	for k, spec := range ExtendedThresholds() {
		if spec.Unit != "" {
			units[k] = spec.Unit
		}
	}
	for _, r := range []*Receipt{baseline, current} {
		if r == nil {
			continue
		}
		for k, obs := range r.Thresholds {
			if obs.Unit != "" {
				units[k] = obs.Unit
			}
		}
		for _, m := range r.Metrics {
			if m.Metric != "" && m.Unit != "" {
				units[m.Metric] = m.Unit
			}
		}
	}
	return units
}

func roundTo(v float64, decimals int) float64 {
	pow := math.Pow(10, float64(decimals))
	return math.Round(v*pow) / pow
}

// MarshalDiffJSON serializes a DiffReport into canonical pretty-printed JSON.
func MarshalDiffJSON(report DiffReport) ([]byte, error) {
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("perfgate: marshal diff report: %w", err)
	}
	return append(raw, '\n'), nil
}

// RenderDiffMarkdown renders a deterministic Markdown diff report with
// Baseline vs Current vs Delta% vs Verdict columns.
func RenderDiffMarkdown(report DiffReport) string {
	var b strings.Builder
	verdict := "PASS"
	if !report.Passed {
		verdict = "FAIL"
	}
	b.WriteString("## Hanzo Release-to-Release Performance Regression Diff\n\n")
	fmt.Fprintf(&b, "- **Schema:** `%s`\n", report.Schema)
	if report.BaselineCommit != "" {
		fmt.Fprintf(&b, "- **Baseline Commit:** `%s`\n", report.BaselineCommit)
	}
	if report.CurrentCommit != "" {
		fmt.Fprintf(&b, "- **Current Commit:** `%s`\n", report.CurrentCommit)
	}
	fmt.Fprintf(&b, "- **Max Regression Budget:** `%g%%`\n", report.MaxRegressionPct)
	fmt.Fprintf(&b, "- **Summary:** %d compared | %d improved | %d waived | %d regressed\n",
		report.ComparedCount, report.ImprovedCount, report.WaivedCount, report.RegressedCount)
	fmt.Fprintf(&b, "- **Verdict:** **%s**\n\n", verdict)

	if len(report.Comparisons) > 0 {
		b.WriteString("| Metric | Direction | Baseline | Current | Delta | Delta% | Verdict |\n")
		b.WriteString("|---|---|---:|---:|---:|---:|---|\n")
		for _, c := range report.Comparisons {
			dirLabel := "lower"
			if c.Direction == DirectionHigherIsBetter {
				dirLabel = "higher"
			}
			if c.StrictZero {
				dirLabel += " (strict-0)"
			}
			deltaStr := fmt.Sprintf("%+g%s", c.Delta, c.Unit)
			if c.Delta == 0 {
				deltaStr = fmt.Sprintf("0%s", c.Unit)
			}
			pctStr := "n/a (from 0)"
			if c.DeltaPct != nil {
				pctStr = fmt.Sprintf("%+.2f%%", *c.DeltaPct)
				if *c.DeltaPct == 0 {
					pctStr = "0.00%"
				}
			}
			vLabel := strings.ToUpper(strings.ReplaceAll(c.Verdict, "_", " "))
			fmt.Fprintf(&b, "| `%s` | %s | %g%s | %g%s | %s | %s | %s |\n",
				c.Metric, dirLabel, c.Baseline, c.Unit, c.Current, c.Unit, deltaStr, pctStr, vLabel)
		}
	}

	var waived []MetricDiff
	for _, c := range report.Comparisons {
		if c.Verdict == VerdictWaived {
			waived = append(waived, c)
		}
	}
	if len(waived) > 0 {
		b.WriteString("\n### Documented Waivers\n\n")
		for _, w := range waived {
			fmt.Fprintf(&b, "- `%s`: %s _(waiver: %s)_\n", w.Metric, w.Reason, w.Waiver)
		}
	}

	if len(report.MissingInCurrent) > 0 {
		b.WriteString("\n### Metrics Present Only in Baseline\n\n")
		for _, m := range report.MissingInCurrent {
			fmt.Fprintf(&b, "- `%s`\n", m)
		}
	}

	if len(report.Errors) > 0 {
		b.WriteString("\n### Unexplained Regressions / Failures\n\n")
		for _, e := range report.Errors {
			fmt.Fprintf(&b, "- %s\n", e)
		}
	}
	return b.String()
}
