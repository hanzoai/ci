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

func TestZeroBackgroundPollingRefreshesOnDemandOnly(t *testing.T) {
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
	if cfg.scanRepos != 50 {
		t.Errorf("default scanRepos = %d; want 50", cfg.scanRepos)
	}
	cfg.who.bearer = "tok"
	cfg.who.until = time.Now().Add(time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := Serve(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), cfg)

	// Idle server MUST make ZERO upstream calls (neither runs nor fleet).
	time.Sleep(150 * time.Millisecond)
	if searchHits.Load() != 0 || runHits.Load() != 0 || fleetHits.Load() != 0 {
		t.Fatalf("idle server polled upstream: search=%d runs=%d fleet=%d",
			searchHits.Load(), runHits.Load(), fleetHits.Load())
	}

	// First authenticated viewer request to /v1/ci/runs triggers exactly one
	// on-demand fetch and zero fleet reads.
	req := httptest.NewRequest(http.MethodGet, "/v1/ci/runs", nil)
	req.Header.Set("X-Org-Id", "hanzo")
	req.Header.Set("X-User-Roles", "admin")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/ci/runs = %d (%s)", rec.Code, rec.Body.String())
	}
	if searchHits.Load() != 1 || runHits.Load() != 1 || fleetHits.Load() != 0 {
		t.Fatalf("after first viewer: search=%d runs=%d fleet=%d; want 1, 1, 0",
			searchHits.Load(), runHits.Load(), fleetHits.Load())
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
