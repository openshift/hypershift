package fromhub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/openshift/hypershift/support/config"
	"github.com/openshift/hypershift/support/supportedversion"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// releaseImageForStream resolves a release stream against hosting supported
// versions. Tests replace it so resolution does not call the public release API.
var releaseImageForStream = resolveReleaseImageForStream

// releaseLookupTimeout bounds a single release stream lookup.
const releaseLookupTimeout = 2 * time.Minute

// lookupReleasePullSpec resolves a stream to a pull spec. Tests replace it so
// resolveReleaseImageForStream does not call the public OpenShift release API.
var lookupReleasePullSpec = func(ctx context.Context, stream string, c client.Client) (string, error) {
	lookupCtx, cancel := context.WithTimeout(ctx, releaseLookupTimeout)
	defer cancel()
	resolved, err := supportedversion.LookupDefaultOCPVersion(lookupCtx, stream, c)
	if err != nil {
		return "", err
	}
	return resolved.PullSpec, nil
}

// hostingVersionMetadata is the Dev/Tech Preview version-metadata proxy response.
// supportedVersions accepts either a string list or {"versions":[...]}.
type hostingVersionMetadata struct {
	ServerVersion     string               `json:"serverVersion"`
	SupportedVersions supportedVersionList `json:"supportedVersions"`
}

type supportedVersionList []string

func (s *supportedVersionList) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		return nil
	}
	if data[0] == '[' {
		var items []string
		if err := json.Unmarshal(data, &items); err != nil {
			return err
		}
		*s = items
		return nil
	}
	var wrapped struct {
		Versions []string `json:"versions"`
	}
	if err := json.Unmarshal(data, &wrapped); err != nil {
		return err
	}
	*s = wrapped.Versions
	return nil
}

func versionMetadataURL(host, ns, hostingCluster string) string {
	return host + apiPathPrefix + "/namespaces/" + url.PathEscape(ns) + "/version?" + hostingClusterQuery(hostingCluster)
}

// fetchHostingVersionMetadata reads hosting HyperShift Operator version facts
// from the HCP proxy. It does not fall back to the hub kubeconfig.
func fetchHostingVersionMetadata(ctx context.Context, opts *Options) (hostingVersionMetadata, error) {
	if opts == nil || opts.HostingCluster == "" {
		return hostingVersionMetadata{}, fmt.Errorf("--hosting-cluster is required")
	}
	httpClient, host, err := buildHTTPClient(opts)
	if err != nil {
		return hostingVersionMetadata{}, err
	}
	url := versionMetadataURL(host, opts.Namespace, opts.HostingCluster)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return hostingVersionMetadata{}, fmt.Errorf("build version metadata request: %w", err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return hostingVersionMetadata{}, fmt.Errorf("version metadata request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return hostingVersionMetadata{}, fmt.Errorf("read version metadata response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return hostingVersionMetadata{}, fmt.Errorf("proxy returned %d from %s: %s", resp.StatusCode, url, strings.TrimSpace(string(raw)))
	}
	var meta hostingVersionMetadata
	if err := json.Unmarshal(raw, &meta); err != nil {
		return hostingVersionMetadata{}, fmt.Errorf("decode hosting version metadata: %w", err)
	}
	return meta, nil
}

func ensureCLIVersionMatchesHostingMeta(meta hostingVersionMetadata) error {
	cliVersion := supportedversion.GetRevision()
	if meta.ServerVersion == "" {
		return fmt.Errorf("hosting version metadata did not include serverVersion")
	}
	if meta.ServerVersion != cliVersion {
		return fmt.Errorf("version mismatch detected, CLI: %s, Operator: %s", cliVersion, meta.ServerVersion)
	}
	return nil
}

// ensureCLIVersionMatchesHosting verifies the embedded hcp CLI revision matches
// serverVersion from the hosting HyperShift operator via the version-metadata proxy.
func ensureCLIVersionMatchesHosting(ctx context.Context, opts *Options) error {
	meta, err := fetchHostingVersionMetadata(ctx, opts)
	if err != nil {
		return fmt.Errorf("failed to get hosting version metadata from the proxy: %w", err)
	}
	return ensureCLIVersionMatchesHostingMeta(meta)
}

// resolveReleaseImageForStream selects a pull spec for stream using the hosting
// cluster's supported versions. The lookup client is in-memory, so core never
// reads the hub supported-versions ConfigMap.
func resolveReleaseImageForStream(ctx context.Context, stream string, supported []string) (string, error) {
	if stream == "" {
		return "", fmt.Errorf("release stream is empty")
	}
	if len(supported) == 0 {
		return "", fmt.Errorf("hosting cluster did not advertise supported OpenShift versions")
	}
	versions, err := json.Marshal(supportedversion.SupportedVersions{Versions: supported})
	if err != nil {
		return "", fmt.Errorf("encode supported versions: %w", err)
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "supported-versions",
			Namespace: "hypershift",
			Labels:    map[string]string{"hypershift.openshift.io/supported-versions": "true"},
		},
		Data: map[string]string{
			config.ConfigMapServerVersionKey: "from-hub",
			config.ConfigMapVersionsKey:      string(versions),
		},
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return "", fmt.Errorf("build version lookup scheme: %w", err)
	}
	lookupClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm).Build()
	resolved, err := lookupReleasePullSpec(ctx, stream, lookupClient)
	if err != nil {
		return "", err
	}
	if resolved == "" {
		return "", fmt.Errorf("release stream %q resolved to an empty pull spec", stream)
	}
	return resolved, nil
}
