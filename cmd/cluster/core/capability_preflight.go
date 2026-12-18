package core

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/thirdparty/library-go/pkg/image/reference"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
)

func (opts *RawCreateOptions) consoleWithoutIngress() bool {
	return slices.Contains(opts.DisableClusterCapabilities, string(hyperv1.IngressCapability)) &&
		!slices.Contains(opts.DisableClusterCapabilities, string(hyperv1.ConsoleCapability))
}

func (opts *RawCreateOptions) validateConsoleReleaseImage() error {
	if opts.consoleWithoutIngress() && opts.ReleaseImage != "" {
		ref, err := reference.Parse(opts.ReleaseImage)
		if err != nil || ref.ID == "" {
			return fmt.Errorf("--release-image %q must be pinned by digest to use Console with Ingress disabled", opts.ReleaseImage)
		}
	}
	return nil
}

func (opts *CreateOptions) validateManagementClusterCapabilities(ctx context.Context, clientProvider *ClientProvider) error {
	if !opts.consoleWithoutIngress() {
		return nil
	}

	client, err := clientProvider.KubernetesClientSetFor(opts.Kubeconfig)
	if err != nil {
		return fmt.Errorf("cannot verify management cluster support for disabling Ingress while keeping Console: %w", err)
	}
	requiresConsoleDisabled, err := managementClusterRequiresConsoleDisabled(ctx, client.Discovery())
	if err != nil {
		return fmt.Errorf("cannot verify management cluster support for disabling Ingress while keeping Console: %w", err)
	}
	if requiresConsoleDisabled {
		return fmt.Errorf("the management cluster requires Console to be disabled when Ingress is disabled; update HyperShift on the management cluster or disable Console too")
	}
	return nil
}

func managementClusterRequiresConsoleDisabled(ctx context.Context, client discovery.DiscoveryInterface) (bool, error) {
	gv := hyperv1.GroupVersion
	paths, err := discovery.OpenAPIV3ToSchemaInterfaceWithContext(client).OpenAPIV3WithContext(ctx).PathsWithContext(ctx)
	if err != nil {
		return false, fmt.Errorf("discovering OpenAPI v3 schemas: %w", err)
	}
	path, found := paths["apis/"+gv.String()]
	if !found {
		return false, fmt.Errorf("OpenAPI v3 schema for %s was not published", gv)
	}
	data, err := path.SchemaWithContext(ctx, "application/json")
	if err != nil {
		return false, fmt.Errorf("reading OpenAPI v3 schema for %s: %w", gv, err)
	}

	type schema struct {
		GVKs        []metav1.GroupVersionKind `json:"x-kubernetes-group-version-kind"`
		Properties  map[string]schema         `json:"properties"`
		Type        string                    `json:"type"`
		Validations []struct {
			Rule string `json:"rule"`
		} `json:"x-kubernetes-validations"`
	}
	var spec struct {
		Components struct {
			Schemas map[string]schema `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		return false, fmt.Errorf("decoding OpenAPI v3 schema for %s: %w", gv, err)
	}

	hostedClusterGVK := metav1.GroupVersionKind{Group: gv.Group, Version: gv.Version, Kind: "HostedCluster"}
	const legacyRule = "!self.exists(cap, cap == 'Ingress') || self.exists(cap, cap == 'Console')"
	for _, entry := range spec.Components.Schemas {
		if !slices.Contains(entry.GVKs, hostedClusterGVK) {
			continue
		}
		disabled := entry.Properties["spec"].Properties["capabilities"].Properties["disabled"]
		if disabled.Type != "array" {
			return false, fmt.Errorf("HostedCluster OpenAPI v3 schema does not describe spec.capabilities.disabled")
		}
		for _, validation := range disabled.Validations {
			if validation.Rule == legacyRule {
				return true, nil
			}
		}
		return false, nil
	}
	return false, fmt.Errorf("HostedCluster OpenAPI v3 schema for %s was not found", gv)
}
