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
	all := map[string]any{"aud": []string{"hanzo-git"}, "scope": "read:repository", "owner": "hanzo", "sub": "hanzo/z"}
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

// mountAssertion stands a ServiceAccount token where the pod would carry one.
func mountAssertion(t *testing.T) string {
	t.Helper()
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
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	t.Setenv("HANZO_IAM_URL", iam.URL)
	who := newIdentity()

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
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"secret-detail"}`))
	}))
	defer iam.Close()
	mountAssertion(t)
	t.Setenv("HANZO_IAM_URL", iam.URL)
	_, err := newIdentity().token(context.Background())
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
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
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
	t.Setenv("HANZO_IAM_URL", iam.URL)
	g := &gitSource{base: forge.URL, who: newIdentity(), http: http.DefaultClient}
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
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bearer := grant(t, c.claims)
			iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Write([]byte(`{"access_token":"` + bearer + `","expires_in":3600}`))
			}))
			defer iam.Close()
			mountAssertion(t)
			t.Setenv("HANZO_IAM_URL", iam.URL)
			who := newIdentity()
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
	} {
		t.Run(name, func(t *testing.T) {
			bearer := grant(t, claims)
			iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Write([]byte(`{"access_token":"` + bearer + `","expires_in":3600}`))
			}))
			defer iam.Close()
			mountAssertion(t)
			t.Setenv("HANZO_IAM_URL", iam.URL)
			if got, err := newIdentity().token(context.Background()); err != nil || got != bearer {
				t.Fatalf("token = %q, %v", got, err)
			}
		})
	}
}

// Something that is not a JWT is no bearer the forge could read narrowly.
func TestABearerThatIsNotAJWTIsRefused(t *testing.T) {
	for _, bad := range []string{"opaque", "a.b", "a.%%%.c", "a." + base64.RawURLEncoding.EncodeToString([]byte("not json")) + ".c"} {
		iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write([]byte(`{"access_token":"` + bad + `","expires_in":3600}`))
		}))
		mountAssertion(t)
		t.Setenv("HANZO_IAM_URL", iam.URL)
		if got, err := newIdentity().token(context.Background()); err == nil || got != "" {
			t.Fatalf("token %q: got %q, %v", bad, got, err)
		}
		iam.Close()
	}
}
