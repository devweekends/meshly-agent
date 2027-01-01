package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// An index of a build's platforms (builder.go): the builds for x86 and ARM,
// pushed under tags of their own, become one image under the build's tag.
// Each build's manifest is read back from the registry first, so the index
// names exactly what was pushed, checked against its digest. Where a push made
// an index itself (BuildKit can put an attestation next to the image), its
// entry for the platform is used.

const (
	mediaDockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	mediaDockerList     = "application/vnd.docker.distribution.manifest.list.v2+json"
	mediaOCIManifest    = "application/vnd.oci.image.manifest.v1+json"
	mediaOCIIndex       = "application/vnd.oci.image.index.v1+json"
	manifestMaxBytes    = 4 << 20
)

// descriptor is one entry of an index.
type descriptor struct {
	MediaType string    `json:"mediaType"`
	Digest    string    `json:"digest"`
	Size      int64     `json:"size"`
	Platform  *platform `json:"platform,omitempty"`
}

type platform struct {
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
	Variant      string `json:"variant,omitempty"`
}

// indexDoc is an image index (OCI) or manifest list (Docker).
type indexDoc struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	Manifests     []descriptor `json:"manifests"`
}

var registryHTTP = &http.Client{Timeout: time.Minute}

// pushIndex puts an index of built under sp's tag and returns its digest.
func pushIndex(ctx context.Context, sp proto.BuildSpec, built []builtFor) (string, error) {
	host, rest, _ := strings.Cut(sp.Image, "/")
	repo, tag := rest, "latest"
	if i := strings.LastIndex(rest, ":"); i > strings.LastIndex(rest, "/") {
		repo, tag = rest[:i], rest[i+1:]
	}
	scheme := "https"
	if insecureRegistry(host) {
		scheme = "http"
	}
	base := scheme + "://" + host + "/v2/" + repo
	idx := indexDoc{SchemaVersion: 2, MediaType: mediaDockerList}
	for _, p := range built {
		d, err := manifestFor(ctx, base, sp.Token, p)
		if err != nil {
			return "", fmt.Errorf("read back the %s build: %v", p.platform, err)
		}
		if d.MediaType != mediaDockerManifest {
			idx.MediaType = mediaOCIIndex // a Docker list names Docker manifests only
		}
		idx.Manifests = append(idx.Manifests, d)
	}
	body, err := json.Marshal(idx)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, base+"/manifests/"+tag, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", idx.MediaType)
	req.SetBasicAuth("build", sp.Token)
	resp, err := registryHTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return "", fmt.Errorf("the registry answered %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	digest := sha256Digest(body)
	if got := resp.Header.Get("Docker-Content-Digest"); got != "" && got != digest {
		return "", fmt.Errorf("the registry keeps the index as %s, not %s", got, digest)
	}
	return digest, nil
}

// manifestFor is the index entry for p: its manifest as the registry has it.
func manifestFor(ctx context.Context, base, token string, p builtFor) (descriptor, error) {
	os, arch, _ := strings.Cut(p.platform, "/")
	want := platform{OS: os, Architecture: arch}
	if arch == "arm64" {
		want.Variant = "v8" // as Docker Hub's images say it
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/manifests/"+p.digest, nil)
	if err != nil {
		return descriptor{}, err
	}
	req.Header.Set("Accept", strings.Join([]string{mediaOCIManifest, mediaDockerManifest, mediaOCIIndex, mediaDockerList}, ", "))
	req.SetBasicAuth("build", token)
	resp, err := registryHTTP.Do(req)
	if err != nil {
		return descriptor{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return descriptor{}, fmt.Errorf("the registry answered %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, manifestMaxBytes+1))
	if err != nil {
		return descriptor{}, err
	}
	if len(body) > manifestMaxBytes {
		return descriptor{}, errors.New("the manifest is too big")
	}
	if sha256Digest(body) != p.digest {
		return descriptor{}, errors.New("the registry sent a manifest that does not match its digest")
	}
	var m indexDoc
	if err := json.Unmarshal(body, &m); err != nil {
		return descriptor{}, errors.New("the manifest is not readable JSON")
	}
	mediaType := m.MediaType
	if mediaType == "" {
		mediaType, _, _ = strings.Cut(resp.Header.Get("Content-Type"), ";")
	}
	switch mediaType {
	case mediaDockerManifest, mediaOCIManifest:
		return descriptor{MediaType: mediaType, Digest: p.digest, Size: int64(len(body)), Platform: &want}, nil
	case mediaDockerList, mediaOCIIndex:
		for _, e := range m.Manifests {
			if e.Platform != nil && e.Platform.OS == want.OS && e.Platform.Architecture == want.Architecture &&
				(e.MediaType == mediaDockerManifest || e.MediaType == mediaOCIManifest) {
				e.Platform = &want
				return e, nil
			}
		}
		return descriptor{}, fmt.Errorf("its index has no %s image", p.platform)
	}
	return descriptor{}, fmt.Errorf("the manifest is of an unknown kind %q", mediaType)
}

func sha256Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}
