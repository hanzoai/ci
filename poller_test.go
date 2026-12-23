package ci

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunsRequestsExcludePullRequests(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": []any{}})
	}))
	defer srv.Close()

	src := &gitSource{
		base: srv.URL,
		who:  &identity{bearer: "tok", until: time.Now().Add(time.Hour)},
		http: srv.Client(),
	}
	if _, err := src.runs(context.Background(), "hanzoai/cloud", 8); err != nil {
		t.Fatalf("runs: %v", err)
	}
	if !strings.Contains(gotQuery, "exclude_pull_requests=true") {
		t.Fatalf("query = %q; want exclude_pull_requests=true", gotQuery)
	}
	if !strings.Contains(gotQuery, "limit=8") {
		t.Fatalf("query = %q; want limit=8", gotQuery)
	}
}

func TestFleetPollerDisabledSkipsUniverseReads(t *testing.T) {
	var fleetHits atomic.Int32
	var runHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/repos/search"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]string{{"full_name": "hanzoai/git"}},
			})
		case strings.Contains(r.URL.Path, "/actions/runs"):
			runHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": []any{}})
		case strings.Contains(r.URL.Path, "/commits") || strings.Contains(r.URL.Path, "/contents/"):
			fleetHits.Add(1)
			http.Error(w, "unexpected fleet read", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tokFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokFile, []byte("sa-assertion"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HANZO_SA_TOKEN", tokFile)
	t.Setenv("CI_GIT_BASE", srv.URL)
	t.Setenv("CI_BACKGROUND_POLL", "true")
	t.Setenv("CI_FLEET_ENABLED", "false")
	t.Setenv("CI_REFRESH_SECONDS", "60")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if !cfg.backgroundPoll {
		t.Fatal("CI_BACKGROUND_POLL=true left backgroundPoll=false")
	}
	if cfg.fleetEnabled {
		t.Fatal("CI_FLEET_ENABLED=false left fleetEnabled=true")
	}
	if cfg.scanRepos != 50 {
		t.Errorf("default scanRepos = %d; want 50", cfg.scanRepos)
	}
	if cfg.workers != 3 {
		t.Errorf("default workers = %d; want 3", cfg.workers)
	}

	// Pre-seed bearer so identity does not call IAM during this test.
	cfg.who.bearer = "tok"
	cfg.who.until = time.Now().Add(time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = Serve(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), cfg)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && runHits.Load() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if runHits.Load() == 0 {
		t.Fatal("expected run poller to fetch /actions/runs")
	}
	if fleetHits.Load() != 0 {
		t.Fatalf("fleet poller hit git %d times despite CI_FLEET_ENABLED=false", fleetHits.Load())
	}
}

func TestDefaultZeroBackgroundPollingRefreshesOnDemandOnly(t *testing.T) {
	var searchHits atomic.Int32
	var runHits atomic.Int32
	var fleetHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/repos/search"):
			searchHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]string{{"full_name": "hanzoai/git"}},
			})
		case strings.Contains(r.URL.Path, "/actions/runs"):
			runHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": []any{}})
		default:
			fleetHits.Add(1)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tokFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokFile, []byte("sa-assertion"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HANZO_SA_TOKEN", tokFile)
	t.Setenv("CI_GIT_BASE", srv.URL)
	t.Setenv("CI_REFRESH_SECONDS", "60")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.backgroundPoll {
		t.Fatal("default backgroundPoll should be false (zero background polling)")
	}
	cfg.who.bearer = "tok"
	cfg.who.until = time.Now().Add(time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := Serve(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), cfg)

	// Idle server MUST make ZERO upstream calls.
	time.Sleep(150 * time.Millisecond)
	if searchHits.Load() != 0 || runHits.Load() != 0 || fleetHits.Load() != 0 {
		t.Fatalf("idle server polled upstream: search=%d runs=%d fleet=%d",
			searchHits.Load(), runHits.Load(), fleetHits.Load())
	}

	// First authenticated viewer request triggers exactly one on-demand fetch.
	req := httptest.NewRequest(http.MethodGet, "/v1/ci/runs", nil)
	req.Header.Set("X-Org-Id", "hanzo")
	req.Header.Set("X-User-Roles", "admin")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/ci/runs = %d (%s)", rec.Code, rec.Body.String())
	}
	if searchHits.Load() != 1 || runHits.Load() != 1 {
		t.Fatalf("after first viewer: search=%d runs=%d; want 1, 1", searchHits.Load(), runHits.Load())
	}

	// Second immediate viewer request MUST be served from cache (0 upstream hits).
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req)
	if rec2.Code != http.StatusOK {
		t.Fatalf("2nd GET /v1/ci/runs = %d", rec2.Code)
	}
	if searchHits.Load() != 1 || runHits.Load() != 1 || fleetHits.Load() != 0 {
		t.Fatalf("cached request hit upstream: search=%d runs=%d fleet=%d",
			searchHits.Load(), runHits.Load(), fleetHits.Load())
	}
}
