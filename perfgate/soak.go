package perfgate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ErrSoakBreach is returned by RunSoak when one or more budget breaches,
// sample errors, or fault-injection failures occur during qualification.
var ErrSoakBreach = errors.New("perfgate: soak stability qualification failed")

// SampleOutput holds metrics and checks gathered during a single soak sample.
type SampleOutput struct {
	Metrics map[string]float64 `json:"metrics"`
	Checks  []CheckResult      `json:"checks,omitempty"`
}

// SoakConfig configures a continuous stability qualification soak run
// (defaulting to 24h duration with 60s sampling cadence).
type SoakConfig struct {
	Duration     time.Duration
	Interval     time.Duration
	MaxSamples   int
	Profile      string
	Thresholds   map[string]ThresholdSpec
	FaultEvery   int
	FailFast     bool
	Commit       string
	ReceiptPath  string
	MarkdownPath string
	Sample       func(ctx context.Context, sampleIdx int) (SampleOutput, error)
	FaultInject  func(ctx context.Context, sampleIdx int) error
}

// SoakBreach records a single threshold or check violation during a soak run.
type SoakBreach struct {
	SampleIndex int     `json:"sample_index"`
	Timestamp   string  `json:"timestamp"`
	Metric      string  `json:"metric,omitempty"`
	Observed    float64 `json:"observed,omitempty"`
	Budget      string  `json:"budget,omitempty"`
	Reason      string  `json:"reason"`
}

// SoakFaultEvent records one fault-injection hook execution during a soak run.
type SoakFaultEvent struct {
	SampleIndex int    `json:"sample_index"`
	Timestamp   string `json:"timestamp"`
	DurationMS  int64  `json:"duration_ms"`
	Status      string `json:"status"`
	Error       string `json:"error,omitempty"`
}

// SoakSample records one sample point in the soak timeline.
type SoakSample struct {
	Index      int                `json:"index"`
	Timestamp  string             `json:"timestamp"`
	DurationMS int64              `json:"duration_ms"`
	Metrics    map[string]float64 `json:"metrics,omitempty"`
	Checks     []CheckResult      `json:"checks,omitempty"`
	Error      string             `json:"error,omitempty"`
	Breaches   int                `json:"breaches"`
}

// SoakMetricSummary aggregates one metric across all soak samples.
type SoakMetricSummary struct {
	Metric   string  `json:"metric"`
	Unit     string  `json:"unit,omitempty"`
	Count    int     `json:"count"`
	Min      float64 `json:"min"`
	P50      float64 `json:"p50"`
	P95      float64 `json:"p95"`
	Max      float64 `json:"max"`
	Last     float64 `json:"last"`
	Budget   string  `json:"budget,omitempty"`
	Breaches int     `json:"breaches"`
	Passed   bool    `json:"passed"`
}

// SoakReceipt is the canonical machine-readable hanzo.perf-soak.v1 document.
type SoakReceipt struct {
	Schema           string                       `json:"schema"`
	Profile          string                       `json:"profile"`
	Commit           string                       `json:"commit,omitempty"`
	StartedAt        string                       `json:"started_at"`
	CompletedAt      string                       `json:"completed_at"`
	TargetDuration   string                       `json:"target_duration"`
	ActualSeconds    float64                      `json:"actual_seconds"`
	Interval         string                       `json:"interval"`
	SamplesTarget    int                          `json:"samples_target,omitempty"`
	SamplesCollected int                          `json:"samples_collected"`
	FaultsInjected   int                          `json:"faults_injected"`
	FaultsFailed     int                          `json:"faults_failed"`
	BreachCount      int                          `json:"breach_count"`
	Interrupted      bool                         `json:"interrupted"`
	Passed           bool                         `json:"passed"`
	Summary          map[string]SoakMetricSummary `json:"summary"`
	Breaches         []SoakBreach                 `json:"breaches,omitempty"`
	FaultEvents      []SoakFaultEvent             `json:"fault_events,omitempty"`
	Samples          []SoakSample                 `json:"samples"`
}

// RunSoak executes a continuous stability qualification soak loop, sampling
// metrics periodically, invoking optional fault-injection hooks, validating
// every sample fail-closed against Wave 4 budgets, and atomically persisting
// machine-readable JSON + Markdown receipts.
func RunSoak(ctx context.Context, cfg SoakConfig) (*SoakReceipt, error) {
	if cfg.Sample == nil {
		return nil, errors.New("perfgate: SoakConfig.Sample is required")
	}
	if cfg.Duration <= 0 {
		cfg.Duration = 24 * time.Hour
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 60 * time.Second
	}
	if cfg.Profile == "" {
		cfg.Profile = ProfileBaseline
	}
	thresholds, err := ResolveThresholds(cfg.Profile, cfg.Thresholds)
	if err != nil {
		return nil, err
	}
	if cfg.FaultInject != nil && cfg.FaultEvery <= 0 {
		cfg.FaultEvery = 5
	}

	started := time.Now().UTC()
	deadline := started.Add(cfg.Duration)

	receipt := &SoakReceipt{
		Schema:         SchemaPerfSoakV1,
		Profile:        cfg.Profile,
		Commit:         cfg.Commit,
		StartedAt:      started.Format(time.RFC3339),
		TargetDuration: cfg.Duration.String(),
		Interval:       cfg.Interval.String(),
		SamplesTarget:  cfg.MaxSamples,
		Summary:        make(map[string]SoakMetricSummary),
		Samples:        make([]SoakSample, 0),
	}

	series := make(map[string][]float64)
	breachesByMetric := make(map[string]int)

	runOneSample := func(idx int) bool {
		t0 := time.Now()
		out, sampleErr := cfg.Sample(ctx, idx)
		durMS := time.Since(t0).Milliseconds()
		ts := time.Now().UTC().Format(time.RFC3339)

		smp := SoakSample{
			Index:      idx,
			Timestamp:  ts,
			DurationMS: durMS,
			Metrics:    out.Metrics,
			Checks:     out.Checks,
		}

		sampleBreaches := 0
		if sampleErr != nil {
			smp.Error = sampleErr.Error()
			receipt.Breaches = append(receipt.Breaches, SoakBreach{
				SampleIndex: idx,
				Timestamp:   ts,
				Reason:      fmt.Sprintf("sample %d failed: %v", idx, sampleErr),
			})
			sampleBreaches++
		} else {
			// Evaluate all required thresholds plus any known Wave 4 metrics emitted.
			evalThresholds := make(map[string]ThresholdSpec, len(thresholds))
			for k, v := range thresholds {
				evalThresholds[k] = v
			}
			for k, v := range ExtendedThresholds() {
				if _, exists := evalThresholds[k]; !exists {
					if _, present := out.Metrics[k]; present {
						evalThresholds[k] = v
					}
				}
			}

			for k, val := range out.Metrics {
				if !math.IsNaN(val) && !math.IsInf(val, 0) {
					series[k] = append(series[k], val)
				}
			}

			names := make([]string, 0, len(evalThresholds))
			for k := range evalThresholds {
				names = append(names, k)
			}
			sort.Strings(names)
			for _, name := range names {
				spec := evalThresholds[name]
				val, ok := out.Metrics[name]
				if !ok {
					breachesByMetric[name]++
					sampleBreaches++
					receipt.Breaches = append(receipt.Breaches, SoakBreach{
						SampleIndex: idx,
						Timestamp:   ts,
						Metric:      name,
						Budget:      formatBudget(spec),
						Reason:      fmt.Sprintf("missing required metric %q (%s)", name, formatBudget(spec)),
					})
					continue
				}
				if math.IsNaN(val) || math.IsInf(val, 0) {
					breachesByMetric[name]++
					sampleBreaches++
					receipt.Breaches = append(receipt.Breaches, SoakBreach{
						SampleIndex: idx,
						Timestamp:   ts,
						Metric:      name,
						Budget:      formatBudget(spec),
						Reason:      fmt.Sprintf("metric %s has non-finite value", name),
					})
					continue
				}
				if spec.Max != nil && val > *spec.Max {
					breachesByMetric[name]++
					sampleBreaches++
					receipt.Breaches = append(receipt.Breaches, SoakBreach{
						SampleIndex: idx,
						Timestamp:   ts,
						Metric:      name,
						Observed:    val,
						Budget:      formatBudget(spec),
						Reason:      fmt.Sprintf("metric %s=%g%s exceeds max budget <= %g%s", name, val, spec.Unit, *spec.Max, spec.Unit),
					})
				} else if spec.Min != nil && val < *spec.Min {
					breachesByMetric[name]++
					sampleBreaches++
					receipt.Breaches = append(receipt.Breaches, SoakBreach{
						SampleIndex: idx,
						Timestamp:   ts,
						Metric:      name,
						Observed:    val,
						Budget:      formatBudget(spec),
						Reason:      fmt.Sprintf("metric %s=%g%s below min budget >= %g%s", name, val, spec.Unit, *spec.Min, spec.Unit),
					})
				}
			}

			checkMap := make(map[string]CheckResult, len(out.Checks))
			for _, c := range out.Checks {
				checkMap[c.Name] = c
				if c.Status != "pass" {
					sampleBreaches++
					receipt.Breaches = append(receipt.Breaches, SoakBreach{
						SampleIndex: idx,
						Timestamp:   ts,
						Reason:      fmt.Sprintf("check %q failed (status=%q detail=%q)", c.Name, c.Status, c.Detail),
					})
				}
			}
			if strings.EqualFold(cfg.Profile, ProfileWave4) {
				for _, req := range Wave4RequiredChecks() {
					if _, ok := checkMap[req]; !ok {
						sampleBreaches++
						receipt.Breaches = append(receipt.Breaches, SoakBreach{
							SampleIndex: idx,
							Timestamp:   ts,
							Reason:      fmt.Sprintf("missing required wave4 check %q", req),
						})
					}
				}
			}
		}

		// Optional periodic fault-injection hook.
		if cfg.FaultInject != nil && cfg.FaultEvery > 0 && idx%cfg.FaultEvery == 0 {
			ft0 := time.Now()
			ferr := cfg.FaultInject(ctx, idx)
			fdur := time.Since(ft0).Milliseconds()
			ev := SoakFaultEvent{
				SampleIndex: idx,
				Timestamp:   time.Now().UTC().Format(time.RFC3339),
				DurationMS:  fdur,
				Status:      "pass",
			}
			receipt.FaultsInjected++
			if ferr != nil {
				ev.Status = "fail"
				ev.Error = ferr.Error()
				receipt.FaultsFailed++
				sampleBreaches++
				receipt.Breaches = append(receipt.Breaches, SoakBreach{
					SampleIndex: idx,
					Timestamp:   ev.Timestamp,
					Reason:      fmt.Sprintf("fault injection hook failed at sample %d: %v", idx, ferr),
				})
			}
			receipt.FaultEvents = append(receipt.FaultEvents, ev)
		}

		smp.Breaches = sampleBreaches
		receipt.Samples = append(receipt.Samples, smp)
		receipt.SamplesCollected = len(receipt.Samples)
		receipt.BreachCount = len(receipt.Breaches)
		finalizeSoakSummary(receipt, series, breachesByMetric, thresholds, started)

		if cfg.ReceiptPath != "" {
			_ = writeFileAtomicJSON(cfg.ReceiptPath, receipt)
		}
		if cfg.FailFast && sampleBreaches > 0 {
			return false
		}
		return true
	}

	idx := 0
	for {
		if ctx.Err() != nil {
			receipt.Interrupted = true
			break
		}
		idx++
		if !runOneSample(idx) {
			break
		}
		if cfg.MaxSamples > 0 && idx >= cfg.MaxSamples {
			break
		}
		now := time.Now().UTC()
		if !now.Before(deadline) {
			break
		}
		wait := cfg.Interval
		if rem := deadline.Sub(now); rem < wait {
			wait = rem
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			receipt.Interrupted = true
		case <-timer.C:
		}
		if receipt.Interrupted {
			break
		}
	}

	finalizeSoakSummary(receipt, series, breachesByMetric, thresholds, started)
	receipt.Passed = receipt.SamplesCollected > 0 &&
		receipt.BreachCount == 0 &&
		receipt.FaultsFailed == 0 &&
		!receipt.Interrupted

	if cfg.ReceiptPath != "" {
		if err := writeFileAtomicJSON(cfg.ReceiptPath, receipt); err != nil {
			return receipt, fmt.Errorf("perfgate: write soak receipt: %w", err)
		}
	}
	if cfg.MarkdownPath != "" {
		if err := writeFileAtomicText(cfg.MarkdownPath, RenderSoakMarkdown(receipt)); err != nil {
			return receipt, fmt.Errorf("perfgate: write soak markdown: %w", err)
		}
	}
	if !receipt.Passed {
		return receipt, fmt.Errorf("%w: samples=%d breaches=%d faults_failed=%d interrupted=%v",
			ErrSoakBreach, receipt.SamplesCollected, receipt.BreachCount, receipt.FaultsFailed, receipt.Interrupted)
	}
	return receipt, nil
}

func finalizeSoakSummary(
	receipt *SoakReceipt,
	series map[string][]float64,
	breachesByMetric map[string]int,
	thresholds map[string]ThresholdSpec,
	started time.Time,
) {
	now := time.Now().UTC()
	receipt.CompletedAt = now.Format(time.RFC3339)
	receipt.ActualSeconds = math.Round(now.Sub(started).Seconds()*1000) / 1000
	summary := make(map[string]SoakMetricSummary, len(series))
	known := ExtendedThresholds()
	for k, vals := range series {
		if len(vals) == 0 {
			continue
		}
		cp := append([]float64(nil), vals...)
		sort.Float64s(cp)
		spec, hasSpec := thresholds[k]
		if !hasSpec {
			spec, hasSpec = known[k]
		}
		bStr := ""
		if hasSpec {
			bStr = formatBudget(spec)
		}
		bc := breachesByMetric[k]
		summary[k] = SoakMetricSummary{
			Metric:   k,
			Unit:     spec.Unit,
			Count:    len(cp),
			Min:      cp[0],
			P50:      percentile(cp, 0.50),
			P95:      percentile(cp, 0.95),
			Max:      cp[len(cp)-1],
			Last:     vals[len(vals)-1],
			Budget:   bStr,
			Breaches: bc,
			Passed:   bc == 0,
		}
	}
	receipt.Summary = summary
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if len(sorted) == 1 {
		return sorted[0]
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func writeFileAtomicJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return writeFileAtomicBytes(path, raw)
}

func writeFileAtomicText(path string, content string) error {
	return writeFileAtomicBytes(path, []byte(content))
}

func writeFileAtomicBytes(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".perfgate-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path)
}

// RenderSoakMarkdown renders a Markdown report for a 24h continuous stability
// qualification soak receipt.
func RenderSoakMarkdown(sr *SoakReceipt) string {
	var b strings.Builder
	verdict := "PASS"
	if !sr.Passed {
		verdict = "FAIL"
	}
	b.WriteString("## Hanzo Continuous Stability Qualification (Soak) Receipt\n\n")
	fmt.Fprintf(&b, "- **Schema:** `%s`\n", sr.Schema)
	fmt.Fprintf(&b, "- **Profile:** `%s`\n", sr.Profile)
	if sr.Commit != "" {
		fmt.Fprintf(&b, "- **Commit:** `%s`\n", sr.Commit)
	}
	fmt.Fprintf(&b, "- **Window:** `%s` → `%s` (target `%s`, actual `%.3fs`, interval `%s`)\n",
		sr.StartedAt, sr.CompletedAt, sr.TargetDuration, sr.ActualSeconds, sr.Interval)
	fmt.Fprintf(&b, "- **Samples:** %d | **Faults Injected:** %d (failed: %d) | **Breaches:** %d | **Interrupted:** %v\n",
		sr.SamplesCollected, sr.FaultsInjected, sr.FaultsFailed, sr.BreachCount, sr.Interrupted)
	fmt.Fprintf(&b, "- **Verdict:** **%s**\n\n", verdict)

	if len(sr.Summary) > 0 {
		b.WriteString("### Metric Aggregates\n\n")
		b.WriteString("| Metric | Samples | Min | p50 | p95 | Max | Last | Budget | Breaches | Verdict |\n")
		b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|---|\n")
		names := make([]string, 0, len(sr.Summary))
		for k := range sr.Summary {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			s := sr.Summary[k]
			v := "PASS"
			if !s.Passed {
				v = "FAIL"
			}
			fmt.Fprintf(&b, "| `%s` | %d | %g%s | %g%s | %g%s | %g%s | %g%s | %s | %d | %s |\n",
				s.Metric, s.Count,
				s.Min, s.Unit, s.P50, s.Unit, s.P95, s.Unit, s.Max, s.Unit, s.Last, s.Unit,
				s.Budget, s.Breaches, v)
		}
	}

	if len(sr.FaultEvents) > 0 {
		b.WriteString("\n### Fault-Injection Events\n\n")
		b.WriteString("| Sample | Timestamp | Duration (ms) | Status | Error |\n|---:|---|---:|---|---|\n")
		for _, ev := range sr.FaultEvents {
			fmt.Fprintf(&b, "| %d | `%s` | %d | %s | %s |\n",
				ev.SampleIndex, ev.Timestamp, ev.DurationMS, strings.ToUpper(ev.Status), ev.Error)
		}
	}

	if len(sr.Breaches) > 0 {
		b.WriteString("\n### Breaches\n\n")
		for _, br := range sr.Breaches {
			fmt.Fprintf(&b, "- Sample #%d (`%s`): %s\n", br.SampleIndex, br.Timestamp, br.Reason)
		}
	}
	return b.String()
}
