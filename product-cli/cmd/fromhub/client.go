package fromhub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const proxyHTTPTimeout = 2 * time.Minute

const (
	apiGroup      = "hcp.ocm.io"
	apiVersion    = "v1alpha1"
	apiPathPrefix = "/apis/" + apiGroup + "/" + apiVersion
)

// buildHTTPClient returns an authenticated HTTP client and the base host URL.
// Requests go through the hub kube-apiserver, which forwards to the HCP proxy
// extension API. Unit tests set Options.testProxyURL to skip kubeconfig.
func buildHTTPClient(opts *Options) (*http.Client, string, error) {
	if opts == nil {
		return nil, "", fmt.Errorf("from-hub options are required")
	}
	if opts.testProxyURL != "" {
		return &http.Client{Timeout: proxyHTTPTimeout}, strings.TrimRight(opts.testProxyURL, "/"), nil
	}
	return buildHubClient(opts)
}

// buildHubClient connects via the hub kube-apiserver.
func buildHubClient(opts *Options) (*http.Client, string, error) {
	cfg, err := loadConfig(opts)
	if err != nil {
		return nil, "", fmt.Errorf("load kubeconfig: %w", err)
	}
	rt, err := rest.TransportFor(cfg)
	if err != nil {
		return nil, "", fmt.Errorf("build transport: %w", err)
	}
	return &http.Client{Transport: rt, Timeout: proxyHTTPTimeout}, cfg.Host, nil
}

// loadConfig loads the REST config honoring --hub-kubeconfig and --context.
func loadConfig(opts *Options) (*rest.Config, error) {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	if opts.Kubeconfig != "" {
		loadingRules.ExplicitPath = opts.Kubeconfig
	}
	overrides := &clientcmd.ConfigOverrides{}
	if opts.Context != "" {
		overrides.CurrentContext = opts.Context
	}
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		loadingRules,
		overrides,
	).ClientConfig()
}

// hostingClusterQuery returns the hostingCluster query assignment with the
// value escaped so names with reserved characters stay one query parameter.
func hostingClusterQuery(hostingCluster string) string {
	return "hostingCluster=" + url.QueryEscape(hostingCluster)
}

// hostedClusterURL returns the URL for a collection or single HostedCluster.
//
//	hostingCluster is appended as ?hostingCluster=<name>.
func hostedClusterURL(host, ns string, name string, hostingCluster string) string {
	base := host + apiPathPrefix + "/namespaces/" + url.PathEscape(ns) + "/hostedclusters"
	if name != "" {
		base += "/" + url.PathEscape(name)
	}
	return base + "?" + hostingClusterQuery(hostingCluster)
}

func hostedClusterFinalizersURL(host, ns, name, hostingCluster string) string {
	return host + apiPathPrefix + "/namespaces/" + url.PathEscape(ns) + "/hostedclusters/" + url.PathEscape(name) +
		"/finalizers?" + hostingClusterQuery(hostingCluster)
}

type finalizersRequest struct {
	Operation string `json:"operation"`
}

// patchHostedClusterFinalizers PATCHes .../hostedclusters/{name}/finalizers on the HCP proxy.
// The proxy does not accept Kubernetes UID preconditions on this subresource today.
// Callers compare UID with confirmHostedClusterUID / removeHostingFinalizer before PATCH.
// operation must be "add" or "remove" for openshift.io/destroy-cluster (see proxy FinalizersRequest).
func patchHostedClusterFinalizers(ctx context.Context, opts *Options, name, operation string) error {
	switch operation {
	case "add", "remove":
	default:
		return fmt.Errorf("invalid finalizers operation %q", operation)
	}
	if name == "" {
		return fmt.Errorf("hosted cluster name is required")
	}
	httpClient, host, err := buildHTTPClient(opts)
	if err != nil {
		return err
	}
	body, err := json.Marshal(finalizersRequest{Operation: operation})
	if err != nil {
		return fmt.Errorf("marshal finalizers request: %w", err)
	}
	url := hostedClusterFinalizersURL(host, opts.Namespace, name, opts.HostingCluster)
	req, err := newRequestWithContext(ctx, http.MethodPatch, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build PATCH finalizers request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("PATCH finalizers request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read PATCH finalizers response: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound && operation == "remove" {
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("proxy returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	_, err = decodeHostedCluster(raw)
	return err
}

func newRequestWithContext(ctx context.Context, method, url string, body io.Reader) (*http.Request, error) {
	return http.NewRequestWithContext(ctx, method, url, body)
}

// cliDestroyFinalizer matches cmd/cluster/core's destroy finalizer so
// from-hub delete aws uses the same marker as hcp delete aws.
const cliDestroyFinalizer = "openshift.io/destroy-cluster"

// hostingClusterFinalizer is removed by the HyperShift operator on the
// hosting cluster before cloud teardown may proceed.
const hostingClusterFinalizer = "hypershift.openshift.io/finalizer"

// conflictError is returned when the hosting apiserver rejects an update
// because the HostedCluster changed after it was read.
type conflictError struct {
	name   string
	detail string
}

func (e *conflictError) Error() string {
	return fmt.Sprintf("HostedCluster %q changed since it was read (HTTP 409): %s", e.name, strings.TrimSpace(e.detail))
}

// proxyHTTPError is returned for non-success proxy HTTP responses other than 409.
type proxyHTTPError struct {
	name       string
	statusCode int
	detail     string
}

func (e *proxyHTTPError) Error() string {
	return fmt.Sprintf("proxy returned %d: %s", e.statusCode, strings.TrimSpace(e.detail))
}

func (e *proxyHTTPError) StatusCode() int {
	return e.statusCode
}

// decodeHostedCluster accepts either a raw HostedCluster or the proxy envelope
// {"hostedCluster": ...} used by from-hub edit and delete.
func decodeHostedCluster(body []byte) (*hypershiftv1beta1.HostedCluster, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, fmt.Errorf("empty HostedCluster response")
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(body, &probe); err != nil {
		return nil, fmt.Errorf("decode HostedCluster response: %w", err)
	}
	if raw, ok := probe["hostedCluster"]; ok && len(bytes.TrimSpace(raw)) > 0 && string(bytes.TrimSpace(raw)) != "null" {
		hc := &hypershiftv1beta1.HostedCluster{}
		if err := json.Unmarshal(raw, hc); err != nil {
			return nil, fmt.Errorf("decode wrapped HostedCluster: %w", err)
		}
		if hc.Name == "" {
			return nil, fmt.Errorf("wrapped HostedCluster response did not include metadata.name")
		}
		return hc, nil
	}
	hc := &hypershiftv1beta1.HostedCluster{}
	if err := json.Unmarshal(body, hc); err != nil {
		return nil, fmt.Errorf("decode HostedCluster: %w", err)
	}
	if hc.Name == "" {
		return nil, fmt.Errorf("HostedCluster response did not include metadata.name")
	}
	return hc, nil
}

// getHostedClusterFromProxy fetches a HostedCluster via the HCP proxy GET endpoint.
// Returns (nil, nil) when the cluster is not found.
func getHostedClusterFromProxy(ctx context.Context, opts *Options, name string) (*hypershiftv1beta1.HostedCluster, error) {
	httpClient, host, err := buildHTTPClient(opts)
	if err != nil {
		return nil, err
	}

	url := hostedClusterURL(host, opts.Namespace, name, opts.HostingCluster)
	req, err := newRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build GET request: %w", err)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET request failed: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read GET response: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("proxy returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	hc, err := decodeHostedCluster(raw)
	if err != nil {
		return nil, err
	}
	return hc, nil
}

// decodeResourceBundle decodes a proxy GET/PUT response or request body.
func decodeResourceBundle(body []byte) (*ResourceBundle, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, fmt.Errorf("empty ResourceBundle response")
	}
	bundle := &ResourceBundle{}
	if err := json.Unmarshal(body, bundle); err != nil {
		return nil, fmt.Errorf("decode ResourceBundle: %w", err)
	}
	if bundle.HostedCluster == nil || bundle.HostedCluster.Name == "" {
		return nil, fmt.Errorf("ResourceBundle did not include hostedCluster.metadata.name")
	}
	return bundle, nil
}

// getResourceBundleFromProxy fetches the live ResourceBundle via the HCP proxy GET endpoint.
// Returns (nil, nil) when the HostedCluster is not found.
func getResourceBundleFromProxy(ctx context.Context, opts *Options, name string) (*ResourceBundle, error) {
	httpClient, host, err := buildHTTPClient(opts)
	if err != nil {
		return nil, err
	}

	url := hostedClusterURL(host, opts.Namespace, name, opts.HostingCluster)
	req, err := newRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build GET request: %w", err)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET request failed: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read GET response: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("proxy returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, fmt.Errorf("decode GET response: %w", err)
	}
	if _, ok := probe["hostedCluster"]; ok {
		bundle, err := decodeResourceBundle(raw)
		if err != nil {
			return nil, err
		}
		bundle.getSource = append([]byte(nil), raw...)
		return bundle, nil
	}
	hc, err := decodeHostedCluster(raw)
	if err != nil {
		return nil, err
	}
	return &ResourceBundle{HostedCluster: hc}, nil
}

// putResourceBundle sends the ResourceBundle to the proxy with PUT, including
// ExtraObjects from GET so a replace-all proxy does not drop trust bundles.
func putResourceBundle(ctx context.Context, opts *Options, name string, bundle *ResourceBundle) error {
	if bundle == nil {
		return fmt.Errorf("resource bundle is required")
	}
	hasHC := bundle.HostedCluster != nil && bundle.HostedCluster.Name != ""
	if !hasHC && len(bundle.hostedClusterWire) == 0 && len(bundle.NodePools) == 0 {
		return fmt.Errorf("no hosted cluster or node pools to update")
	}
	if hasHC && bundle.HostedCluster.Name != name {
		return fmt.Errorf("edited HostedCluster name %q does not match %q", bundle.HostedCluster.Name, name)
	}
	httpClient, host, err := buildHTTPClient(opts)
	if err != nil {
		return err
	}
	body, err := json.Marshal(bundle)
	if err != nil {
		return fmt.Errorf("marshal ResourceBundle: %w", err)
	}
	url := hostedClusterURL(host, opts.Namespace, name, opts.HostingCluster)
	req, err := newRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build PUT request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("PUT request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return fmt.Errorf("read PUT response: %w", readErr)
	}
	if resp.StatusCode == http.StatusConflict {
		return &conflictError{name: name, detail: string(raw)}
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return &proxyHTTPError{
			name:       name,
			statusCode: resp.StatusCode,
			detail:     string(raw),
		}
	}
	return nil
}

// editUpdateError turns a proxy conflict into the from-hub edit retry message.
func editUpdateError(name string, err error) error {
	var conflict *conflictError
	if errors.As(err, &conflict) {
		return fmt.Errorf("HostedCluster %q changed since it was fetched (HTTP 409); re-run from-hub edit and merge your changes against the latest object: %s", name, strings.TrimSpace(conflict.detail))
	}
	return err
}

// removeHostingFinalizer removes openshift.io/destroy-cluster via the proxy finalizers subresource.
// If the HostedCluster is already gone, removal is a no-op (delete already completed).
func removeHostingFinalizer(ctx context.Context, opts *Options, name string, wantUID types.UID) error {
	hc, err := getHostedClusterFromProxy(ctx, opts, name)
	if err != nil {
		return fmt.Errorf("finalizer removal failed for HostedCluster %q on %s: %w", name, opts.HostingCluster, err)
	}
	if hc == nil {
		return nil
	}
	if wantUID != "" && hc.UID != wantUID {
		return fmt.Errorf("finalizer removal failed for HostedCluster %q on %s: object was replaced (UID changed)", name, opts.HostingCluster)
	}
	if err := patchHostedClusterFinalizers(ctx, opts, name, "remove"); err != nil {
		return fmt.Errorf("finalizer removal failed for HostedCluster %q on %s: %w", name, opts.HostingCluster, err)
	}
	return nil
}
