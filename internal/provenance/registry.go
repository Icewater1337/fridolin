package provenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Registry looks images up on GHCR without a login, as a public package
// allows.
type Registry struct {
	// Base is the registry's address, https://ghcr.io when empty.
	Base string
	// HTTP fetches; a client with a timeout when nil.
	HTTP *http.Client
}

var (
	repoPathRE = regexp.MustCompile(`^ghcr\.io/([a-z0-9][a-z0-9._-]*/[a-z0-9][a-z0-9._/-]*)$`)
	tagRE      = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	sha256RE   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// manifestTypes are the manifests a tag may name, multi-arch first.
var manifestTypes = strings.Join([]string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}, ", ")

// Digest is the image repo (ghcr.io/owner/name) of tag, pinned by digest:
// ghcr.io/owner/name@sha256:….
func (r Registry) Digest(ctx context.Context, repo, tag string) (string, error) {
	m := repoPathRE.FindStringSubmatch(repo)
	if m == nil {
		return "", fmt.Errorf("registry: %q is not a ghcr.io image", repo)
	}
	if !tagRE.MatchString(tag) {
		return "", fmt.Errorf("registry: %q is not a tag", tag)
	}
	token, err := r.pullToken(ctx, m[1])
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, r.base()+"/v2/"+m[1]+"/manifests/"+tag, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", manifestTypes)
	resp, err := r.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("registry: %w", err)
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return "", fmt.Errorf("registry: %s has no %s (CI publishes the versions of main)", repo, tag)
	default:
		return "", fmt.Errorf("registry: %s:%s: %s", repo, tag, resp.Status)
	}
	d := resp.Header.Get("Docker-Content-Digest")
	if !sha256RE.MatchString(d) {
		return "", errors.New("registry: the answer names no digest")
	}
	return repo + "@" + d, nil
}

func (r Registry) base() string {
	if b := strings.TrimRight(r.Base, "/"); b != "" {
		return b
	}
	return "https://ghcr.io"
}

func (r Registry) client() *http.Client {
	if r.HTTP != nil {
		return r.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// pullToken is an anonymous token for pulling name (owner/image), as GHCR
// hands one to everybody for a public package.
func (r Registry) pullToken(ctx context.Context, name string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.base()+"/token?service=ghcr.io&scope="+url.QueryEscape("repository:"+name+":pull"), nil)
	if err != nil {
		return "", err
	}
	resp, err := r.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("registry: %w", err)
	}
	defer resp.Body.Close()
	var tok struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tok); resp.StatusCode != http.StatusOK || err != nil || tok.Token == "" {
		return "", fmt.Errorf("registry: no pull token for ghcr.io/%s (%s): is the package public?", name, resp.Status)
	}
	return tok.Token, nil
}

// Bundles are the Sigstore bundles that lie beside image, named by its
// digest, in the registry: image.yml puts each attestation there too
// (push-to-registry). The index of what refers to a digest is the tag
// sha256-<digest>, since GHCR has no referrers API.
func (r Registry) Bundles(ctx context.Context, image string) ([]string, error) {
	repo, digest, _ := strings.Cut(image, "@")
	m := repoPathRE.FindStringSubmatch(repo)
	if m == nil || !sha256RE.MatchString(digest) {
		return nil, fmt.Errorf("registry: %q is not a ghcr.io image named by its digest", image)
	}
	token, err := r.pullToken(ctx, m[1])
	if err != nil {
		return nil, err
	}
	get := func(what, accept string, into any) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.base()+"/v2/"+m[1]+what, nil)
		if err != nil {
			return nil, err
		}
		// GHCR sends blobs from another host, where http leaves this out.
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", accept)
		resp, err := r.client().Do(req)
		if err != nil {
			return nil, fmt.Errorf("registry: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("registry: %s%s: %s", repo, what, resp.Status)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxBundle+1))
		if err != nil {
			return nil, err
		}
		if len(data) > maxBundle {
			return nil, errors.New("registry: an answer too large for an attestation")
		}
		if err := json.Unmarshal(data, into); err != nil {
			return nil, fmt.Errorf("registry: %s%s does not read: %w", repo, what, err)
		}
		return data, nil
	}
	var index struct {
		Manifests []struct {
			Digest       string `json:"digest"`
			ArtifactType string `json:"artifactType"`
		} `json:"manifests"`
	}
	if _, err := get("/manifests/"+strings.Replace(digest, ":", "-", 1), manifestTypes, &index); err != nil {
		return nil, err
	}
	var out []string
	for _, a := range index.Manifests {
		if !strings.HasPrefix(a.ArtifactType, bundleType) || !sha256RE.MatchString(a.Digest) || len(out) == maxBundles {
			continue
		}
		var manifest struct {
			Layers []struct {
				MediaType string `json:"mediaType"`
				Digest    string `json:"digest"`
			} `json:"layers"`
		}
		if _, err := get("/manifests/"+a.Digest, manifestTypes, &manifest); err != nil {
			return nil, err
		}
		if len(manifest.Layers) != 1 || !strings.HasPrefix(manifest.Layers[0].MediaType, bundleType) || !sha256RE.MatchString(manifest.Layers[0].Digest) {
			continue
		}
		var bundle json.RawMessage
		data, err := get("/blobs/"+manifest.Layers[0].Digest, "*/*", &bundle)
		if err != nil {
			return nil, err
		}
		out = append(out, compact(data))
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("registry: no attestations beside %s", image)
	}
	return out, nil
}

const (
	bundleType = "application/vnd.dev.sigstore.bundle"
	maxBundles = 30 // as many as GitHub's API names at once
)
