package ci

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// grant is a bearer as IAM signs one for the forge, with the claims the exchange should
// have returned; set a key to nil to leave it out. The signature is not checked here, so
// it is not made.
func grant(t *testing.T, claims map[string]any) string {
	t.Helper()
	all := map[string]any{
		"aud": []string{"hanzo-git"}, "scope": "read:repository", "owner": "hanzo", "sub": "hanzo/z",
		"azp": testClient, "orgs": []map[string]string{{"org": "hanzo", "role": "owner"}},
	}
	for k, v := range claims {
		if v == nil {
			delete(all, k)
		} else {
			all[k] = v
		}
	}
	raw, err := json.Marshal(all)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." + enc.EncodeToString(raw) + "." + enc.EncodeToString([]byte("sig"))
}

// testClient is the application this service is set up to hold a bearer from.
const testClient = "hanzo-ci"

// issuerFor stands IAM at iam, which is reached over https as it must be, and the identity that signs in there.
func issuerFor(t *testing.T, iam *httptest.Server) *identity {
	t.Helper()
	t.Setenv("HANZO_IAM_URL", iam.URL)
	who := newIdentity()
	who.client = iam.Client()
	return who
}

// mountAssertion stands a ServiceAccount token where the pod would carry one, and names the client its bearer is from.
func mountAssertion(t *testing.T) string {
	t.Helper()
	t.Setenv("HANZO_IAM_CLIENT", testClient)
	f := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(f, []byte("pod-assertion\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HANZO_IAM_ASSERTION", f)
	return f
}

// The forge is shown the pod's assertion exchanged at IAM for a bearer, the
// bearer is reused until it is about to end, and then it is replaced.
func TestTheBearerIsExchangedKeptAndRenewed(t *testing.T) {
	var calls atomic.Int32
	expires := "3600"
	iam := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/iam/oauth/token" || r.Method != http.MethodPost {
			t.Errorf("exchange went to %s %s", r.Method, r.URL.Path)
		}
		_ = r.ParseForm()
		if r.Form.Get("grant_type") != bearerGrant || r.Form.Get("assertion") != "pod-assertion" {
			t.Errorf("exchange carried grant %q assertion %q", r.Form.Get("grant_type"), r.Form.Get("assertion"))
		}
		if r.Form.Get("resource") != "hanzo-git" {
			t.Errorf("exchange asked for audience %q, not the forge's", r.Form.Get("resource"))
		}
		if r.Form.Get("scope") != "read:repository" {
			t.Errorf("exchange asked for scope %q, not to read repositories", r.Form.Get("scope"))
		}
		n := calls.Add(1)
		w.Write([]byte(`{"access_token":"` + grant(t, map[string]any{"jti": n}) + `","expires_in":` + expires + `}`))
	}))
	defer iam.Close()
	mountAssertion(t)
	who := issuerFor(t, iam)

	first, err := who.token(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if got, err := who.token(context.Background()); err != nil || got != first {
			t.Fatalf("token = %q, %v; want the first bearer reused", got, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("IAM was asked %d times for a bearer that had an hour left", calls.Load())
	}
	who.until = who.until.Add(-59 * 60 * 1e9) // inside the renewal window
	if got, err := who.token(context.Background()); err != nil || got == first {
		t.Fatalf("a bearer about to end was reused: %q, %v", got, err)
	}
}

// A refusal says what happened and never what IAM answered.
func TestARefusedExchangeIsNamedAndQuotesNothing(t *testing.T) {
	iam := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"secret-detail"}`))
	}))
	defer iam.Close()
	mountAssertion(t)
	_, err := issuerFor(t, iam).token(context.Background())
	if err == nil || !strings.Contains(err.Error(), "HTTP 400") || strings.Contains(err.Error(), "secret-detail") {
		t.Fatalf("err = %v", err)
	}
}

// Without an assertion the service refuses to start rather than fail on its
// first read of the forge.
func TestNoAssertionFailsConfiguration(t *testing.T) {
	t.Setenv("HANZO_IAM_ASSERTION", filepath.Join(t.TempDir(), "absent"))
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "no credential mounted") {
		t.Fatalf("loadConfig err = %v", err)
	}
}

// The requests that reach the forge carry the exchanged bearer as a Bearer.
func TestTheForgeIsAskedWithTheBearer(t *testing.T) {
	bearer := grant(t, nil)
	iam := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"access_token":"` + bearer + `","expires_in":3600}`))
	}))
	defer iam.Close()
	var auth string
	forge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.Write([]byte(`{}`))
	}))
	defer forge.Close()
	mountAssertion(t)
	g := &gitSource{base: forge.URL, who: issuerFor(t, iam), http: http.DefaultClient}
	var out map[string]any
	if err := g.getJSON(context.Background(), "/v1/user", &out); err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer "+bearer {
		t.Fatalf("Authorization = %q", auth)
	}
}

// IAM keeps of a requested scope what the credential was minted with, and the forge gives a
// token that names no forge scope of its own its default, which writes. So a bearer that is
// not exactly read:repository, for the forge, owned by a customer organization, is refused
// before any request carries it, and is never kept.
func TestABearerTheForgeWouldReadTooWidelyIsRefused(t *testing.T) {
	cases := []struct {
		name   string
		claims map[string]any
		why    string
	}{
		{"no scope: the forge default writes", map[string]any{"scope": nil}, "forge scopes"},
		{"only OIDC scopes: the forge default writes", map[string]any{"scope": "openid profile"}, "forge scopes"},
		{"more than was asked", map[string]any{"scope": "read:repository write:package"}, "forge scopes"},
		{"write instead", map[string]any{"scope": "write:repository"}, "forge scopes"},
		{"everything", map[string]any{"scope": "all"}, "forge scopes"},
		{"public only beside it", map[string]any{"scope": "read:repository public-only"}, "forge scopes"},
		{"another read", map[string]any{"scope": "read:organization"}, "forge scopes"},
		{"scope of the wrong type", map[string]any{"scope": []string{"read:repository"}}, "scope is not a string"},
		{"no audience", map[string]any{"aud": nil}, "not addressed"},
		{"another audience", map[string]any{"aud": []string{"hanzo-cloud"}}, "not addressed"},
		{"another audience as a string", map[string]any{"aud": "hanzo-cloud"}, "not addressed"},
		{"the reserved org", map[string]any{"owner": "admin"}, "owner"},
		{"the reserved org by another spelling", map[string]any{"owner": "Admin"}, "owner"},
		{"no owner", map[string]any{"owner": nil}, "owner"},
		// Factory reads a SuperAdmin from the person's own org, the first of orgs, whatever owner says
		{"a SuperAdmin's own org", map[string]any{"orgs": []map[string]string{{"org": "admin", "role": "owner"}}}, "first org"},
		{"a SuperAdmin's own org by another spelling", map[string]any{"orgs": []map[string]string{{"org": " Admin ", "role": "owner"}}}, "first org"},
		{"a SuperAdmin's own org, then a customer's", map[string]any{"orgs": []map[string]string{{"org": "admin"}, {"org": "hanzo"}}}, "first org"},
		{"a SuperAdmin whose application is a customer's", map[string]any{"owner": "hanzo", "orgs": []map[string]string{{"org": "admin"}}}, "first org"},
		{"no orgs", map[string]any{"orgs": nil}, "first org"},
		{"an empty list of orgs", map[string]any{"orgs": []map[string]string{}}, "first org"},
		{"a home org with no name", map[string]any{"orgs": []map[string]string{{"org": " "}}}, "first org"},
		{"orgs of the wrong type", map[string]any{"orgs": "hanzo"}, "orgs claim"},
		{"another client", map[string]any{"azp": "hanzo-cli"}, "authorized party"},
		{"a client by another spelling", map[string]any{"azp": "Hanzo-CI"}, "authorized party"},
		{"no client", map[string]any{"azp": nil}, "authorized party"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bearer := grant(t, c.claims)
			iam := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Write([]byte(`{"access_token":"` + bearer + `","expires_in":3600}`))
			}))
			defer iam.Close()
			mountAssertion(t)
			who := issuerFor(t, iam)
			got, err := who.token(context.Background())
			if err == nil || got != "" || !strings.Contains(err.Error(), c.why) {
				t.Fatalf("token = %q, %v; want a refusal naming %q", got, err, c.why)
			}
			if strings.Contains(err.Error(), bearer) {
				t.Fatalf("the refusal quotes the token: %v", err)
			}
			if who.bearer != "" {
				t.Fatal("a refused bearer was kept")
			}
		})
	}
}

// What is exactly right is held: the forge's own scope alone, OIDC scopes beside it, the forge
// named among several audiences, a person of any other organization.
func TestABearerThatReadsOnlyRepositoriesIsKept(t *testing.T) {
	for name, claims := range map[string]map[string]any{
		"as asked":           nil,
		"OIDC scopes beside": {"scope": "openid profile read:repository"},
		"a string audience":  {"aud": "hanzo-git"},
		"several audiences":  {"aud": []string{"hanzo-cli", "hanzo-git"}},
		"another org":        {"owner": "zoo"},
		// a membership of admin held beside the person's own org makes no SuperAdmin
		"admin held beside a customer's": {"orgs": []map[string]string{{"org": "hanzo", "role": "owner"}, {"org": "admin", "role": "member"}}},
	} {
		t.Run(name, func(t *testing.T) {
			bearer := grant(t, claims)
			iam := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Write([]byte(`{"access_token":"` + bearer + `","expires_in":3600}`))
			}))
			defer iam.Close()
			mountAssertion(t)
			if got, err := issuerFor(t, iam).token(context.Background()); err != nil || got != bearer {
				t.Fatalf("token = %q, %v", got, err)
			}
		})
	}
}

// Something that is not a JWT is no bearer the forge could read narrowly.
func TestABearerThatIsNotAJWTIsRefused(t *testing.T) {
	for _, bad := range []string{"opaque", "a.b", "a.%%%.c", "a." + base64.RawURLEncoding.EncodeToString([]byte("not json")) + ".c"} {
		iam := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write([]byte(`{"access_token":"` + bad + `","expires_in":3600}`))
		}))
		mountAssertion(t)
		if got, err := issuerFor(t, iam).token(context.Background()); err == nil || got != "" {
			t.Fatalf("token %q: got %q, %v", bad, got, err)
		}
		iam.Close()
	}
}

// The credential is sent to IAM, so IAM is reached over https and nothing else: the service does not start with another
// address, and an exchange with one sends nothing. The client its bearer must name is set, or it does not start either.
func TestTheIssuerIsReachedOverHTTPSAndTheClientIsNamed(t *testing.T) {
	mountAssertion(t)
	for _, bad := range []string{"http://hanzo.ai", "http://127.0.0.1:8080", "HTTP://hanzo.ai", "//hanzo.ai", "hanzo.ai", "ftp://hanzo.ai", "https://", "https://user:pw@hanzo.ai"} {
		t.Setenv("HANZO_IAM_URL", bad)
		if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "https") {
			t.Fatalf("HANZO_IAM_URL %q: loadConfig err = %v", bad, err)
		}
	}
	t.Setenv("HANZO_IAM_URL", "https://hanzo.id")
	if _, err := loadConfig(); err != nil {
		t.Fatalf("an https issuer: %v", err)
	}
	t.Setenv("HANZO_IAM_URL", "")
	if _, err := loadConfig(); err != nil {
		t.Fatalf("the default issuer: %v", err)
	}
	t.Setenv("HANZO_IAM_CLIENT", " ")
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "HANZO_IAM_CLIENT") {
		t.Fatalf("no client named: loadConfig err = %v", err)
	}
}

func TestACredentialIsSentToNoIssuerThatIsNotHTTPS(t *testing.T) {
	var asked atomic.Int32
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.Write([]byte(`{"access_token":"` + grant(t, nil) + `","expires_in":3600}`))
	}))
	defer iam.Close()
	mountAssertion(t)
	t.Setenv("HANZO_IAM_URL", iam.URL)
	if !strings.HasPrefix(iam.URL, "http://") {
		t.Fatalf("the test issuer is %s", iam.URL)
	}
	got, err := newIdentity().token(context.Background())
	if err == nil || got != "" || !strings.Contains(err.Error(), "https") {
		t.Fatalf("token = %q, %v", got, err)
	}
	if asked.Load() != 0 {
		t.Fatalf("an issuer over http was asked %d times", asked.Load())
	}
}

// mountWorkloadSA stands a projected Kubernetes ServiceAccount token via HANZO_SA_TOKEN.
func mountWorkloadSA(t *testing.T) string {
	t.Helper()
	t.Setenv("HANZO_IAM_ASSERTION", "")
	t.Setenv("HANZO_IAM_CLIENT", "")
	f := filepath.Join(t.TempDir(), "sa-token")
	if err := os.WriteFile(f, []byte("k8s-sa-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HANZO_SA_TOKEN", f)
	return f
}

func workloadGrant(t *testing.T, aud any) string {
	t.Helper()
	all := map[string]any{"type": "application", "sub": "system:serviceaccount:hanzo:cloud"}
	if aud != nil {
		all["aud"] = aud
	}
	raw, err := json.Marshal(all)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." + enc.EncodeToString(raw) + "." + enc.EncodeToString([]byte("sig"))
}

func TestDefaultGitBaseIsFactory(t *testing.T) {
	mountWorkloadSA(t)
	t.Setenv("CI_GIT_BASE", "")
	t.Setenv("HANZO_IAM_URL", "http://cloud:8000")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.gitBase != "https://factory.hanzo.ai" {
		t.Fatalf("default gitBase = %q, want https://factory.hanzo.ai", cfg.gitBase)
	}
	if cfg.who.resource != "https://factory.hanzo.ai" {
		t.Fatalf("default workload resource = %q, want https://factory.hanzo.ai", cfg.who.resource)
	}

	t.Setenv("CI_GIT_BASE", "https://custom.example.com/prefix/")
	cfg, err = loadConfig()
	if err != nil {
		t.Fatalf("loadConfig with override: %v", err)
	}
	if cfg.gitBase != "https://custom.example.com/prefix" {
		t.Fatalf("override gitBase = %q", cfg.gitBase)
	}
	if cfg.who.resource != "https://custom.example.com" {
		t.Fatalf("override workload resource = %q, want https://custom.example.com", cfg.who.resource)
	}
}

func TestForgeOrigin(t *testing.T) {
	cases := map[string]string{
		"https://factory.hanzo.ai":        "https://factory.hanzo.ai",
		"https://factory.hanzo.ai/":       "https://factory.hanzo.ai",
		"https://factory.hanzo.ai/v1/api": "https://factory.hanzo.ai",
		"HTTPS://factory.hanzo.ai:8443/x": "https://factory.hanzo.ai:8443",
		"http://127.0.0.1:18080/sub":      "http://127.0.0.1:18080",
		"not-a-url":                       "",
		"":                                "",
	}
	for in, want := range cases {
		if got := forgeOrigin(in); got != want {
			t.Errorf("forgeOrigin(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWorkloadSAExchangesWithForgeOriginAndVerifiesAudience(t *testing.T) {
	var calls atomic.Int32
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/iam/oauth/token" || r.Method != http.MethodPost {
			t.Errorf("exchange went to %s %s", r.Method, r.URL.Path)
		}
		_ = r.ParseForm()
		if r.Form.Get("grant_type") != bearerGrant || r.Form.Get("assertion") != "k8s-sa-jwt" {
			t.Errorf("exchange carried grant %q assertion %q", r.Form.Get("grant_type"), r.Form.Get("assertion"))
		}
		if r.Form.Get("resource") != "https://factory.hanzo.ai" {
			t.Errorf("exchange resource = %q, want https://factory.hanzo.ai", r.Form.Get("resource"))
		}
		if r.Form.Get("scope") != forgeScope {
			t.Errorf("exchange scope = %q, want %q", r.Form.Get("scope"), forgeScope)
		}
		n := calls.Add(1)
		aud := any([]string{"https://factory.hanzo.ai"})
		if n == 2 {
			aud = "https://factory.hanzo.ai"
		}
		w.Write([]byte(`{"access_token":"` + workloadGrant(t, aud) + `","expires_in":3600}`))
	}))
	defer iam.Close()

	mountWorkloadSA(t)
	t.Setenv("CI_GIT_BASE", "")
	t.Setenv("HANZO_IAM_URL", iam.URL)

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	first, err := cfg.who.token(context.Background())
	if err != nil {
		t.Fatalf("first token: %v", err)
	}
	if second, err := cfg.who.token(context.Background()); err != nil || second != first {
		t.Fatalf("token = %q, %v; want cached bearer", second, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("IAM asked %d times, want 1", calls.Load())
	}
	cfg.who.until = cfg.who.until.Add(-59 * 60 * 1e9)
	renewed, err := cfg.who.token(context.Background())
	if err != nil || renewed == first {
		t.Fatalf("renewed = %q, %v", renewed, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("IAM asked %d times, want 2", calls.Load())
	}
}

func TestWorkloadSARejectsWrongAudienceOrMalformedToken(t *testing.T) {
	cases := []struct {
		name  string
		token string
		why   string
	}{
		{"legacy hanzo-git aud", workloadGrant(t, []string{"hanzo-git"}), "not addressed to https://factory.hanzo.ai"},
		{"old git host aud", workloadGrant(t, []string{"https://git.hanzo.ai"}), "not addressed to https://factory.hanzo.ai"},
		{"missing aud", workloadGrant(t, nil), "not addressed to https://factory.hanzo.ai"},
		{"opaque token", "opaque-secret-token", "not a JWT"},
		{"bad base64url", "a.%%%.c", "not base64url"},
		{"non-json claims", "a." + base64.RawURLEncoding.EncodeToString([]byte("nope")) + ".c", "not JSON"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Write([]byte(`{"access_token":"` + tc.token + `","expires_in":3600}`))
			}))
			defer iam.Close()
			mountWorkloadSA(t)
			t.Setenv("CI_GIT_BASE", "https://factory.hanzo.ai")
			t.Setenv("HANZO_IAM_URL", iam.URL)
			who := newIdentity()
			got, err := who.token(context.Background())
			if err == nil || got != "" || !strings.Contains(err.Error(), tc.why) {
				t.Fatalf("token = %q, %v; want error containing %q", got, err, tc.why)
			}
			if strings.Contains(err.Error(), tc.token) {
				t.Fatalf("error quoted token: %v", err)
			}
			if who.bearer != "" {
				t.Fatal("refused bearer was cached")
			}
		})
	}
}

func TestWorkloadSAIssuerURLPolicyAndMissingFile(t *testing.T) {
	t.Setenv("HANZO_IAM_ASSERTION", "")
	t.Setenv("HANZO_IAM_CLIENT", "")
	t.Setenv("HANZO_SA_TOKEN", filepath.Join(t.TempDir(), "missing"))
	t.Setenv("HANZO_IAM_URL", "http://cloud:8000")
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "no workload identity mounted") {
		t.Fatalf("missing SA token err = %v", err)
	}

	mountWorkloadSA(t)
	for _, okURL := range []string{
		"http://cloud:8000",
		"http://cloud.hanzo.svc:8000",
		"http://cloud.hanzo.svc.cluster.local:8000",
		"http://localhost:8000",
		"http://127.0.0.1:8000",
		"http://[::1]:8000",
		"https://hanzo.id",
	} {
		t.Setenv("HANZO_IAM_URL", okURL)
		if _, err := loadConfig(); err != nil {
			t.Errorf("workload mode should allow %q, got err: %v", okURL, err)
		}
	}
	for _, badURL := range []string{
		"http://hanzo.ai",
		"http://example.com:8000",
		"http://user:pw@cloud:8000",
		"ftp://cloud:8000",
		"http://",
	} {
		t.Setenv("HANZO_IAM_URL", badURL)
		if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "https") {
			t.Errorf("workload mode should reject %q, got err: %v", badURL, err)
		}
	}
}

func TestPersonModeTakesPrecedenceOverWorkloadSAAndStaysStrictHTTPS(t *testing.T) {
	mountWorkloadSA(t)
	mountAssertion(t)
	t.Setenv("HANZO_IAM_URL", "http://cloud:8000")
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("person mode with http://cloud:8000 should fail https check, got: %v", err)
	}
}
