package ci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// identity.go is how this service reads Hanzo Git for the organization it watches.
//
// The forge accepts only a person's Hanzo IAM token, never an application's own, so this
// service holds no account of its own. What it holds is a person's token: the owner of the
// organization it watches minted it through IAM, as themselves, to be held for that
// organization, with the least scope the board needs (read:repository and nothing else, a
// file mounted from KMS). IAM exchanges it (RFC 7523) for a bearer that lasts about an
// hour. The bearer is kept in memory, renewed shortly before it ends, and never written
// anywhere. What it reads is that organization's, what it used is billed to it, and it is
// that person's token: when they leave the organization it stops. With no credential
// mounted the service starts closed.

const (
	bearerGrant = "urn:ietf:params:oauth:grant-type:jwt-bearer"
	// forgeResource is who the bearer is for (RFC 8707). The forge accepts a token
	// that names it as its audience and no other, so the exchange asks for it.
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

func issuerURL() string {
	return strings.TrimRight(env("HANZO_IAM_URL", "https://hanzo.ai"), "/")
}

// identity renews the bearer on demand. One value serves every poller.
type identity struct {
	file, issuer string
	client       *http.Client

	mu     sync.Mutex
	bearer string
	until  time.Time
}

func newIdentity() *identity {
	return &identity{file: credentialFile(), issuer: issuerURL(), client: &http.Client{Timeout: 15 * time.Second}}
}

// mounted reports whether the pod carries the credential at all, so a deployment
// without one fails closed at start instead of at the first read.
func (i *identity) mounted() error {
	if _, err := os.Stat(i.file); err != nil {
		return fmt.Errorf("no credential mounted at %s", i.file)
	}
	return nil
}

// token returns a bearer that is good for at least renewBefore.
func (i *identity) token(ctx context.Context) (string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.bearer != "" && time.Until(i.until) > renewBefore {
		return i.bearer, nil
	}
	assertion, err := os.ReadFile(i.file)
	if err != nil {
		return "", fmt.Errorf("read the credential: %w", err)
	}
	form := url.Values{"grant_type": {bearerGrant}, "assertion": {strings.TrimSpace(string(assertion))}, "resource": {forgeResource}, "scope": {forgeScope}}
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
	i.bearer = answer.AccessToken
	i.until = time.Now().Add(time.Duration(answer.ExpiresIn) * time.Second)
	return i.bearer, nil
}
