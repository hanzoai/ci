package perfgate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// DefaultOCIPlatforms are the required fleet architectures for multi-arch
// immutable OCI releases.
var DefaultOCIPlatforms = []string{"linux/amd64", "linux/arm64"}

// OCIDigestRecord records the multi-arch immutable digest verification verdict
// for a single OCI image reference.
type OCIDigestRecord struct {
	Ref               string            `json:"ref"`
	Digest            string            `json:"digest"`
	ExpectedPlatforms []string          `json:"expected_platforms"`
	Platforms         []string          `json:"platforms"`
	ChildDigests      map[string]string `json:"child_digests,omitempty"`
	Passed            bool              `json:"passed"`
	Error             string            `json:"error,omitempty"`
}

// IsValidDigest reports whether d is a canonical sha256:<64-lower-hex> digest.
func IsValidDigest(d string) bool {
	hexPart, ok := strings.CutPrefix(strings.TrimSpace(d), "sha256:")
	if !ok || len(hexPart) != 64 {
		return false
	}
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
		if !isHex {
			return false
		}
	}
	return true
}

// ExtractRefDigest extracts the trailing @sha256:... digest from an immutable
// OCI reference if present.
func ExtractRefDigest(ref string) (string, bool) {
	_, d, ok := strings.Cut(strings.TrimSpace(ref), "@")
	if !ok || !IsValidDigest(d) {
		return "", false
	}
	return d, true
}

// IsImmutableDigestRef reports whether ref is pinned by an immutable sha256
// digest (`repo@sha256:<64-hex>`).
func IsImmutableDigestRef(ref string) bool {
	_, ok := ExtractRefDigest(ref)
	return ok
}

type ociManifestIndex struct {
	MediaType string `json:"mediaType"`
	Manifests []struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
		Size      int64  `json:"size"`
		Platform  *struct {
			OS           string `json:"os"`
			Architecture string `json:"architecture"`
			Variant      string `json:"variant,omitempty"`
		} `json:"platform,omitempty"`
	} `json:"manifests"`
}

// NormalizePlatform normalizes OCI platform strings in containerd spelling
// (`linux/arm64/v8` -> `linux/arm64`), matching bin/imgplat.
func NormalizePlatform(p string) string {
	p = strings.ToLower(strings.TrimSpace(p))
	if p == "linux/arm64/v8" {
		return "linux/arm64"
	}
	return p
}

// VerifyOCIManifest verifies that rawManifest is a multi-arch OCI image index
// whose SHA-256 digest matches the immutable ref digest (when ref carries
// `@sha256:...` or when requireImmutableRef is true), and that it serves every
// platform in expectedPlatforms (ignoring `unknown/unknown` buildx attestation
// manifests).
func VerifyOCIManifest(ref string, rawManifest []byte, expectedPlatforms []string, requireImmutableRef bool) (*OCIDigestRecord, error) {
	if len(expectedPlatforms) == 0 {
		expectedPlatforms = DefaultOCIPlatforms
	}
	wantSet := make(map[string]struct{}, len(expectedPlatforms))
	wantList := make([]string, 0, len(expectedPlatforms))
	for _, p := range expectedPlatforms {
		np := NormalizePlatform(p)
		if np == "" {
			continue
		}
		if _, dup := wantSet[np]; !dup {
			wantSet[np] = struct{}{}
			wantList = append(wantList, np)
		}
	}
	sort.Strings(wantList)

	rec := &OCIDigestRecord{
		Ref:               strings.TrimSpace(ref),
		ExpectedPlatforms: wantList,
		ChildDigests:      make(map[string]string),
	}

	if rec.Ref == "" {
		rec.Error = "empty image reference"
		return rec, errors.New("perfgate: " + rec.Error)
	}
	if len(rawManifest) == 0 {
		rec.Error = "empty OCI manifest payload"
		return rec, errors.New("perfgate: " + rec.Error)
	}

	sum := sha256.Sum256(rawManifest)
	computedDigest := "sha256:" + hex.EncodeToString(sum[:])
	rec.Digest = computedDigest

	if refDigest, ok := ExtractRefDigest(rec.Ref); ok {
		if refDigest != computedDigest {
			rec.Error = fmt.Sprintf("digest mismatch: ref pins %s but manifest hashes to %s", refDigest, computedDigest)
			return rec, errors.New("perfgate: " + rec.Error)
		}
	} else if requireImmutableRef {
		rec.Error = fmt.Sprintf("mutable image reference %q refused: must pin @sha256:<64-hex>", rec.Ref)
		return rec, errors.New("perfgate: " + rec.Error)
	}

	var idx ociManifestIndex
	if err := json.Unmarshal(rawManifest, &idx); err != nil {
		rec.Error = fmt.Sprintf("malformed OCI manifest JSON: %v", err)
		return rec, errors.New("perfgate: " + rec.Error)
	}
	if len(idx.Manifests) == 0 {
		rec.Error = "manifest is not a multi-arch OCI image index (no .manifests array)"
		return rec, errors.New("perfgate: " + rec.Error)
	}

	gotSet := make(map[string]struct{})
	for _, m := range idx.Manifests {
		if m.Platform == nil {
			continue
		}
		arch := strings.ToLower(strings.TrimSpace(m.Platform.Architecture))
		osName := strings.ToLower(strings.TrimSpace(m.Platform.OS))
		if arch == "" || arch == "unknown" || osName == "" || osName == "unknown" {
			// Skip buildx provenance/SBOM attestation manifests.
			continue
		}
		plat := osName + "/" + arch
		if v := strings.ToLower(strings.TrimSpace(m.Platform.Variant)); v != "" {
			plat += "/" + v
		}
		plat = NormalizePlatform(plat)
		if !IsValidDigest(m.Digest) {
			rec.Error = fmt.Sprintf("child manifest for platform %s has invalid digest %q", plat, m.Digest)
			return rec, errors.New("perfgate: " + rec.Error)
		}
		gotSet[plat] = struct{}{}
		rec.ChildDigests[plat] = m.Digest
	}

	gotList := make([]string, 0, len(gotSet))
	for p := range gotSet {
		gotList = append(gotList, p)
	}
	sort.Strings(gotList)
	rec.Platforms = gotList

	var missing []string
	for _, w := range wantList {
		if _, ok := gotSet[w]; !ok {
			missing = append(missing, w)
		}
	}
	if len(missing) > 0 {
		rec.Error = fmt.Sprintf("missing required platforms [%s] (got [%s])",
			strings.Join(missing, ","), strings.Join(gotList, ","))
		return rec, errors.New("perfgate: " + rec.Error)
	}

	rec.Passed = true
	return rec, nil
}
