package perfgate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fullWave4Receipt(t *testing.T) *Receipt {
	t.Helper()
	rawManifest := sampleMultiArchManifest()
	sum := sha256.Sum256(rawManifest)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	rec, err := VerifyOCIManifest("ghcr.io/hanzoai/cloud@"+digest, rawManifest, DefaultOCIPlatforms, true)
	if err != nil {
		t.Fatalf("unexpected digest error: %v", err)
	}
	return &Receipt{
		Schema:      SchemaPerfGateV1,
		Profile:     ProfileWave4,
		GeneratedAt: "2026-12-10T23:00:00Z",
		Commit:      "abcdef1234567",
		RaceEnabled: true,
		Passed:      true,
		Suites: []SuiteResult{
			{Name: "wave4_full_gate", Status: "pass", ExitCode: 0, DurationMS: 420},
		},
		Metrics: []MetricSample{
			{Metric: "idle_cpu_millicores", Value: 18.5, Unit: "m"},
			{Metric: "idle_cpu_sec_per_60s", Value: 1.11, Unit: "s/60s"},
			{Metric: "loaded_cpu_millicores", Value: 640.0, Unit: "m"},
			{Metric: "tasks_idle_alloc_mb_per_60s", Value: 12.4, Unit: "MB/60s"},
			{Metric: "heap_inuse_mb", Value: 96.0, Unit: "MB"},
			{Metric: "mutex_contention_delay_ms", Value: 2.3, Unit: "ms"},
			{Metric: "pg_total_conns", Value: 42, Unit: "conns"},
			{Metric: "idle_pg_conns", Value: 16, Unit: "conns"},
			{Metric: "pg_pss_mb", Value: 280.5, Unit: "MB"},
			{Metric: "full_tenant_polling_scans", Value: 0, Unit: "scans"},
			{Metric: "local_health_p95_ms", Value: 1.8, Unit: "ms"},
			{Metric: "tasks_claim_p95_ms", Value: 6.4, Unit: "ms"},
			{Metric: "tasks_throughput_ops_sec", Value: 480.0, Unit: "ops/s"},
			{Metric: "retry_amplification_factor", Value: 1.4, Unit: "x"},
		},
		Checks: []CheckResult{
			{Name: "storage_pressure_fault", Status: "pass", Detail: "ENOSPC degraded gracefully"},
			{Name: "retry_amplification_fault", Status: "pass", Detail: "max_ratio=1.4x <= 3x"},
			{Name: "tenant_isolation", Status: "pass", Detail: "50 tenants / 4 conns -race PASS"},
			{Name: "quasar_failover", Status: "pass", Detail: "RTO=1.2s zero data loss"},
			{Name: "native_lifecycle", Status: "pass", Detail: "systemd start/reload/stop clean"},
			{Name: "k8s_lifecycle", Status: "pass", Detail: "readiness/SIGTERM drain zero 5xx"},
			{Name: "oci_digest_verification", Status: "pass", Detail: "amd64+arm64 immutable digests"},
		},
		Profiles: []ProfileArtifact{
			{Kind: "cpu", Path: "profiles/cpu.pb.gz", Bytes: 24576, Summary: "1.11s/60s idle"},
			{Kind: "heap", Path: "profiles/heap.pb.gz", Bytes: 18432, Summary: "96 MB inuse"},
			{Kind: "allocs", Path: "profiles/allocs.pb.gz", Bytes: 19200, Summary: "12.4 MB/60s tasks idle"},
			{Kind: "mutex", Path: "profiles/mutex.pb.gz", Bytes: 4096, Summary: "2.3ms max delay"},
		},
		OCIImages: []OCIDigestRecord{*rec},
	}
}

func sampleMultiArchManifest() []byte {
	return []byte(`{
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
}`)
}

func TestValidateReceiptWave4PassAndRenderMarkdown(t *testing.T) {
	r := fullWave4Receipt(t)
	vr := ValidateReceipt(r, ProfileWave4, nil)
	if !vr.Passed {
		t.Fatalf("expected full Wave 4 receipt to pass, got errors: %v", vr.Errors)
	}
	md := RenderMarkdown(r, vr)
	for _, needle := range []string{
		"**PASS**",
		"`idle_cpu_sec_per_60s`",
		"`tasks_idle_alloc_mb_per_60s`",
		"`pg_total_conns`",
		"`pg_pss_mb`",
		"`tasks_throughput_ops_sec`",
		"`quasar_failover`",
		"`tenant_isolation`",
		"profiles/mutex.pb.gz",
		"linux/amd64,linux/arm64",
	} {
		if !strings.Contains(md, needle) {
			t.Errorf("Markdown receipt missing %q:\n%s", needle, md)
		}
	}
}

func TestValidateReceiptWave4Refusals(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(r *Receipt)
		want   string
	}{
		{
			name: "idle_cpu_sec_per_60s breach (>3s)",
			mutate: func(r *Receipt) {
				r.Metrics = append(r.Metrics, MetricSample{Metric: "idle_cpu_sec_per_60s", Value: 3.1})
			},
			want: "idle_cpu_sec_per_60s",
		},
		{
			name: "tasks_idle_alloc_mb_per_60s breach (>50MB)",
			mutate: func(r *Receipt) {
				r.Metrics = append(r.Metrics, MetricSample{Metric: "tasks_idle_alloc_mb_per_60s", Value: 50.5})
			},
			want: "tasks_idle_alloc_mb_per_60s",
		},
		{
			name: "pg_total_conns breach (>64)",
			mutate: func(r *Receipt) {
				r.Metrics = append(r.Metrics, MetricSample{Metric: "pg_total_conns", Value: 65})
			},
			want: "pg_total_conns",
		},
		{
			name: "tasks_throughput_ops_sec below min floor (<100)",
			mutate: func(r *Receipt) {
				r.Metrics = append(r.Metrics, MetricSample{Metric: "tasks_throughput_ops_sec", Value: 99.9})
			},
			want: "below min budget",
		},
		{
			name: "failed quasar_failover check",
			mutate: func(r *Receipt) {
				for i := range r.Checks {
					if r.Checks[i].Name == "quasar_failover" {
						r.Checks[i].Status = "fail"
					}
				}
			},
			want: "quasar_failover",
		},
		{
			name: "missing tenant_isolation check",
			mutate: func(r *Receipt) {
				var kept []CheckResult
				for _, c := range r.Checks {
					if c.Name != "tenant_isolation" {
						kept = append(kept, c)
					}
				}
				r.Checks = kept
			},
			want: "missing required wave4 check \"tenant_isolation\"",
		},
		{
			name: "missing pprof profiles",
			mutate: func(r *Receipt) {
				r.Profiles = nil
			},
			want: "missing pprof profiles",
		},
		{
			name: "missing OCI digest records",
			mutate: func(r *Receipt) {
				r.OCIImages = nil
			},
			want: "missing oci_images",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := fullWave4Receipt(t)
			tc.mutate(r)
			vr := ValidateReceipt(r, ProfileWave4, nil)
			if vr.Passed {
				t.Fatalf("expected validation failure for %s", tc.name)
			}
			joined := strings.Join(vr.Errors, "; ")
			if !strings.Contains(joined, tc.want) {
				t.Fatalf("errors %q did not contain %q", joined, tc.want)
			}
		})
	}
}

func TestVerifyOCIManifestImmutableMultiArch(t *testing.T) {
	raw := sampleMultiArchManifest()
	sum := sha256.Sum256(raw)
	digest := "sha256:" + hex.EncodeToString(sum[:])

	// 1. Valid immutable multi-arch index with arm64/v8 normalization and attestation ignored.
	rec, err := VerifyOCIManifest("ghcr.io/hanzoai/cloud@"+digest, raw, DefaultOCIPlatforms, true)
	if err != nil || !rec.Passed {
		t.Fatalf("expected valid multi-arch digest, got rec=%+v err=%v", rec, err)
	}
	if strings.Join(rec.Platforms, ",") != "linux/amd64,linux/arm64" {
		t.Fatalf("unexpected platforms: %v", rec.Platforms)
	}

	// 2. Mutable tag refused when requireImmutableRef=true.
	if _, err := VerifyOCIManifest("ghcr.io/hanzoai/cloud:latest", raw, DefaultOCIPlatforms, true); err == nil {
		t.Fatalf("expected mutable tag refusal")
	}

	// 3. Digest mismatch refused.
	badDigest := "sha256:" + strings.Repeat("a", 64)
	if _, err := VerifyOCIManifest("ghcr.io/hanzoai/cloud@"+badDigest, raw, DefaultOCIPlatforms, true); err == nil {
		t.Fatalf("expected digest mismatch refusal")
	}

	// 4. Single-arch manifest missing arm64 refused.
	singleArch := []byte(`{
  "schemaVersion": 2,
  "manifests": [
    {"digest":"sha256:1111111111111111111111111111111111111111111111111111111111111111","platform":{"os":"linux","architecture":"amd64"}}
  ]
}`)
	sSum := sha256.Sum256(singleArch)
	sDigest := "sha256:" + hex.EncodeToString(sSum[:])
	if _, err := VerifyOCIManifest("ghcr.io/hanzoai/cloud@"+sDigest, singleArch, DefaultOCIPlatforms, true); err == nil {
		t.Fatalf("expected single-arch manifest refusal when arm64 required")
	}
}

func TestRunSoakPassBreachFaultsAndConcurrentAtomicReceipt(t *testing.T) {
	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "soak.json")
	mdPath := filepath.Join(dir, "soak.md")

	var faults atomic.Int32
	var readerStop atomic.Bool
	var readerErr atomic.Value
	var wg sync.WaitGroup

	// Concurrent reader verifying atomic JSON receipt file is never torn/corrupt.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !readerStop.Load() {
			raw, err := os.ReadFile(jsonPath)
			if err != nil {
				time.Sleep(5 * time.Millisecond)
				continue
			}
			var tmp SoakReceipt
			if err := json.Unmarshal(raw, &tmp); err != nil {
				readerErr.Store(err)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	sr, err := RunSoak(context.Background(), SoakConfig{
		Duration:     5 * time.Second,
		Interval:     15 * time.Millisecond,
		MaxSamples:   6,
		Profile:      ProfileBaseline,
		FaultEvery:   2,
		Commit:       "deadbeef",
		ReceiptPath:  jsonPath,
		MarkdownPath: mdPath,
		Sample: func(ctx context.Context, idx int) (SampleOutput, error) {
			return SampleOutput{
				Metrics: map[string]float64{
					"idle_cpu_millicores":       float64(10 + idx),
					"idle_pg_conns":             16,
					"full_tenant_polling_scans": 0,
					"local_health_p95_ms":       1.2,
					"pg_total_conns":            32,
				},
			}, nil
		},
		FaultInject: func(ctx context.Context, idx int) error {
			faults.Add(1)
			return nil
		},
	})
	readerStop.Store(true)
	wg.Wait()

	if rerr := readerErr.Load(); rerr != nil {
		t.Fatalf("concurrent receipt reader saw torn JSON: %v", rerr)
	}
	if err != nil || !sr.Passed {
		t.Fatalf("expected healthy soak to pass, got sr=%+v err=%v", sr, err)
	}
	if sr.SamplesCollected != 6 || sr.FaultsInjected != 3 || faults.Load() != 3 {
		t.Fatalf("unexpected sample/fault counts: samples=%d faults=%d", sr.SamplesCollected, sr.FaultsInjected)
	}
	mdBytes, err := os.ReadFile(mdPath)
	if err != nil || !strings.Contains(string(mdBytes), "**PASS**") || !strings.Contains(string(mdBytes), "Fault-Injection Events") {
		t.Fatalf("unexpected soak markdown report (err=%v):\n%s", err, string(mdBytes))
	}

	// Failing soak: breach on sample 2 with FailFast stops immediately and exits with ErrSoakBreach.
	failJSON := filepath.Join(dir, "soak-fail.json")
	srFail, err := RunSoak(context.Background(), SoakConfig{
		Duration:    5 * time.Second,
		Interval:    10 * time.Millisecond,
		MaxSamples:  10,
		Profile:     ProfileBaseline,
		FailFast:    true,
		ReceiptPath: failJSON,
		Sample: func(ctx context.Context, idx int) (SampleOutput, error) {
			cpu := 15.0
			if idx == 2 {
				cpu = 150.0 // exceeds <= 100m budget!
			}
			return SampleOutput{
				Metrics: map[string]float64{
					"idle_cpu_millicores":       cpu,
					"idle_pg_conns":             16,
					"full_tenant_polling_scans": 0,
					"local_health_p95_ms":       1.5,
				},
			}, nil
		},
	})
	if !errors.Is(err, ErrSoakBreach) {
		t.Fatalf("expected ErrSoakBreach, got %v", err)
	}
	if srFail.Passed || srFail.SamplesCollected != 2 || srFail.BreachCount != 1 {
		t.Fatalf("expected fail-fast stop at sample 2 with 1 breach, got %+v", srFail)
	}
}
