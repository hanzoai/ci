package ci

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// identity.go is how this service reads Hanzo Git for the organization it watches.
//
// Two credential modes are supported:
//
//  1. Person credential mode (standalone deployment): the owner of the organization it
//     watches minted a credential through IAM, as themselves, with read:repository scope
//     (mounted via HANZO_IAM_ASSERTION or /var/run/secrets/hanzo/iam/credential) and
//     HANZO_IAM_CLIENT names the authorized party (`azp`). IAM is reached strictly over
//     https, and the exchanged bearer must pass readsOnlyRepositories.
//
//  2. In-cluster workload ServiceAccount mode (embedded mount inside deploy/cloud):
//     HANZO_SA_TOKEN points to the pod's projected Kubernetes ServiceAccount token. IAM
//     exchanges it (RFC 7523) with RFC 8707 resource=origin(CI_GIT_BASE) (e.g.
//     https://factory.hanzo.ai) and scope=read:repository, and the returned JWT must
//     name that exact origin in its `aud` claim. Loopback and cluster-local http
//     issuers (such as http://cloud:8000) are permitted only in workload SA mode.
//
// In either mode, the bearer is kept in memory, renewed shortly before expiry, and never
// written to disk. With no valid credential configured, the service fails closed at start.

const (
	bearerGrant = "urn:ietf:params:oauth:grant-type:jwt-bearer"
	// forgeResource is the RFC 8707 resource audience used in person credential mode.
	forgeResource = "hanzo-git"
	// forgeScope is what the bearer may do there: the board reads repositories and
	// nothing else, and IAM keeps of it only what the credential was minted with.
	forgeScope = "read:repository"
	// renewBefore is how long before expiry a bearer is replaced, so a request
	// never carries one that ends in flight.
	renewBefore = 5 * time.Minute
)

// credentialFile is where the credential its owner minted is mounted, and
// issuerURL is the IAM that exchanges it.
func credentialFile() string {
	return env("HANZO_IAM_ASSERTION", "/var/run/secrets/hanzo/iam/credential")
}

func workloadAssertion() string {
	return strings.TrimSpace(os.Getenv("HANZO_SA_TOKEN"))
}

func issuerURL() string {
	return strings.TrimRight(env("HANZO_IAM_URL", "https://hanzo.ai"), "/")
}

// clientID is the application the bearer must name as its authorized party (`azp`), which IAM writes
// and the holder cannot choose: Factory accepts a bearer only from the clients it lists, so this
// service holds only a bearer from the one it was set up with.
func clientID() string { return strings.TrimSpace(os.Getenv("HANZO_IAM_CLIENT")) }

// forgeOrigin returns the scheme://host origin of gitBase for RFC 8707 resource
// matching against Hanzo Git's application-token authenticator (origin(ROOT_URL)).
func forgeOrigin(gitBase string) string {
	u, err := url.Parse(strings.TrimSpace(gitBase))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + u.Host
}

// isLocalIssuerHost reports whether host is a loopback or cluster-local address
// eligible for plain HTTP IAM exchange in workload SA mode.
func isLocalIssuerHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	if h == "localhost" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	if !strings.Contains(h, ".") {
		return true
	}
	for _, suffix := range []string{".svc", ".svc.cluster.local", ".local", ".internal"} {
		if strings.HasSuffix(h, suffix) {
			return true
		}
	}
	return false
}

// identity renews the bearer on demand. One value serves every poller.
type identity struct {
	file, issuer, azp, resource string
	workload                    bool
	client                      *http.Client

	mu     sync.Mutex
	bearer string
	until  time.Time
}

func newIdentity() *identity {
	return newIdentityFor(gitBaseURL())
}

func newIdentityFor(gitBase string) *identity {
	credEnv := strings.TrimSpace(os.Getenv("HANZO_IAM_ASSERTION"))
	credPath := credentialFile()
	azp := clientID()
	saPath := workloadAssertion()

	useWorkload := false
	if credEnv == "" && saPath != "" {
		// Person credential takes precedence when its default mount and client are present.
		if _, err := os.Stat(credPath); err != nil || azp == "" {
			useWorkload = true
		}
	}

	if useWorkload {
		return &identity{
			file:     saPath,
			issuer:   issuerURL(),
			resource: forgeOrigin(gitBase),
			workload: true,
			client:   &http.Client{Timeout: 15 * time.Second},
		}
	}
	return &identity{
		file:     credPath,
		issuer:   issuerURL(),
		azp:      azp,
		resource: forgeResource,
		client:   &http.Client{Timeout: 15 * time.Second},
	}
}

// configured reports whether the pod can sign in at all, so a deployment that cannot fails closed at
// start instead of at the first read.
func (i *identity) configured() error {
	if i.workload {
		if _, err := os.Stat(i.file); err != nil {
			return fmt.Errorf("no workload identity mounted at %s", i.file)
		}
		if err := i.secure(); err != nil {
			return err
		}
		if i.resource == "" {
			return errors.New("CI_GIT_BASE has no valid origin for workload token audience")
		}
		return nil
	}
	if _, err := os.Stat(i.file); err != nil {
		return fmt.Errorf("no credential mounted at %s", i.file)
	}
	if err := i.secure(); err != nil {
		return err
	}
	if i.azp == "" {
		return errors.New("HANZO_IAM_CLIENT is not set: the bearer is held only from the client it names")
	}
	return nil
}

// secure validates the issuer URL. Person credential mode requires https with a host
// and no userinfo; workload SA mode additionally allows loopback and cluster-local http.
func (i *identity) secure() error {
	u, err := url.Parse(i.issuer)
	if err != nil || u.Host == "" || u.User != nil {
		return errors.New("HANZO_IAM_URL is not an https address: the credential is not sent over anything else")
	}
	if u.Scheme == "https" {
		return nil
	}
	if i.workload && u.Scheme == "http" && isLocalIssuerHost(u.Hostname()) {
		return nil
	}
	return errors.New("HANZO_IAM_URL is not an https address: the credential is not sent over anything else")
}

// token returns a bearer that is good for at least renewBefore.
func (i *identity) token(ctx context.Context) (string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.bearer != "" && time.Until(i.until) > renewBefore {
		return i.bearer, nil
	}
	if err := i.secure(); err != nil {
		return "", err
	}
	resource := i.resource
	if resource == "" {
		if i.workload {
			return "", errors.New("CI_GIT_BASE has no valid origin for workload token audience")
		}
		resource = forgeResource
	}
	assertion, err := os.ReadFile(i.file)
	if err != nil {
		return "", fmt.Errorf("read the credential: %w", err)
	}
	form := url.Values{
		"grant_type": {bearerGrant},
		"assertion":  {strings.TrimSpace(string(assertion))},
		"resource":   {resource},
		"scope":      {forgeScope},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, i.issuer+"/v1/iam/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := i.client.Do(req)
	if err != nil {
		return "", errors.New("IAM credential exchange unreachable")
	}
	defer resp.Body.Close()
	// A refusal never quotes the body: a token response carries credentials.
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("IAM credential exchange answered HTTP %d", resp.StatusCode)
	}
	var answer struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&answer) != nil || answer.AccessToken == "" {
		return "", errors.New("IAM credential exchange returned no token")
	}
	if i.workload {
		if err := hasAudience(answer.AccessToken, resource); err != nil {
			return "", fmt.Errorf("IAM workload exchange returned an invalid token: %w", err)
		}
	} else {
		if err := readsOnlyRepositories(answer.AccessToken, i.azp); err != nil {
			return "", fmt.Errorf("IAM credential exchange returned a token the forge would read too widely: %w", err)
		}
	}
	i.bearer = answer.AccessToken
	i.until = time.Now().Add(time.Duration(answer.ExpiresIn) * time.Second)
	return i.bearer, nil
}

// hasAudience verifies token is a structurally valid JWT whose `aud` claim
// includes wantAud. A refusal names the failure and never quotes the token.
func hasAudience(token, wantAud string) error {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return errors.New("it is not a JWT")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return errors.New("its claims are not base64url")
	}
	var claims struct {
		Aud json.RawMessage `json:"aud"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil {
		return errors.New("its claims are not JSON")
	}
	var one string
	var many []string
	switch {
	case json.Unmarshal(claims.Aud, &many) == nil:
	case json.Unmarshal(claims.Aud, &one) == nil:
		many = []string{one}
	}
	for _, aud := range many {
		if wantAud != "" && aud == wantAud {
			return nil
		}
	}
	return errors.New("it is not addressed to " + wantAud)
}

// readsOnlyRepositories refuses a bearer the forge would read as more than this service asked
// for. The forge gives a token that names no forge scope its default, which writes, so a
// bearer is held only when it says what it is: its forge scopes are exactly read:repository,
// it is addressed to Factory, it was minted by the client azp names, and it belongs to a
// customer organization, never `admin` (the reserved org of a SuperAdmin). Factory reads
// SuperAdmin from the person's own org, the first of `orgs`, so that is the claim refused here
// as well as `owner`, the org of the application that minted it. The claims are read here, not
// trusted to the exchange: the signature is Factory's to check, this only decides whether to
// send the token there. A refusal names the claim and never quotes the token.
func readsOnlyRepositories(token, azp string) error {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return errors.New("it is not a JWT")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return errors.New("its claims are not base64url")
	}
	var claims struct {
		Aud   json.RawMessage `json:"aud"`
		Scope json.RawMessage `json:"scope"`
		Owner string          `json:"owner"`
		Azp   string          `json:"azp"`
		Orgs  json.RawMessage `json:"orgs"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil {
		return errors.New("its claims are not JSON")
	}
	var scope string
	if len(claims.Scope) > 0 && json.Unmarshal(claims.Scope, &scope) != nil {
		return errors.New("its scope is not a string")
	}
	forge := map[string]bool{}
	for _, word := range strings.Fields(scope) {
		if word == "all" || word == "public-only" || strings.HasPrefix(word, "read:") || strings.HasPrefix(word, "write:") {
			forge[word] = true
		}
	}
	if len(forge) != 1 || !forge[forgeScope] {
		return errors.New("its forge scopes are not exactly " + forgeScope)
	}
	var one string
	var many []string
	switch {
	case json.Unmarshal(claims.Aud, &many) == nil:
	case json.Unmarshal(claims.Aud, &one) == nil:
		many = []string{one}
	}
	addressed := false
	for _, aud := range many {
		addressed = addressed || aud == forgeResource
	}
	if !addressed {
		return errors.New("it is not addressed to " + forgeResource)
	}
	if azp == "" || claims.Azp != azp {
		return errors.New("its authorized party is not the client this service is set up with")
	}
	if owner := strings.TrimSpace(claims.Owner); owner == "" || strings.EqualFold(owner, "admin") {
		return errors.New("its owner is no customer organization")
	}
	var orgs []struct {
		Org string `json:"org"`
	}
	if len(claims.Orgs) > 0 && json.Unmarshal(claims.Orgs, &orgs) != nil {
		return errors.New("its orgs claim is not a list of organizations")
	}
	if len(orgs) == 0 || strings.TrimSpace(orgs[0].Org) == "" {
		return errors.New("its first org names no home organization")
	}
	if strings.EqualFold(strings.TrimSpace(orgs[0].Org), "admin") {
		return errors.New("its first org is the reserved admin organization")
	}
	return nil
}
