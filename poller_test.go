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
	t.Setenv("CI_FLEET_ENABLED", "false")
	t.Setenv("CI_REFRESH_SECONDS", "60")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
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
