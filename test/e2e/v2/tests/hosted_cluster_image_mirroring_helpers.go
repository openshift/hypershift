//go:build e2ev2

package tests

import (
	"context"
	"fmt"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/test/e2e/v2/util/mirrorregistry"

	routev1 "github.com/openshift/api/route/v1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/sets"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// imageMirroringVirtualSource is the fixture source repository that only
	// exists on the mirror: its ".invalid" host never resolves (RFC 2606), so a
	// successful pull from it can only have been served by an IDMS mirror.
	imageMirroringVirtualSource = "mirror-source.hypershift-e2e.invalid/libpod/registry"
)

// imageMirroringConfigured reports whether the HC opted into image mirroring
// and the mirror fixture Route exists. It only gates the specs; validity of the
// configuration is checked strictly by imageMirroringExpected.
func imageMirroringConfigured(hc *hyperv1.HostedCluster, routeFound bool) bool {
	return hc != nil && len(hc.Spec.ImageContentSources) > 0 && routeFound
}

// imageMirroringLoadSetup reads the mirror fixture Route from the management
// cluster and validates the HC image-mirroring setup against it. It returns
// configured=false and no error when the HC has no imageContentSources or the
// Route does not exist, so the caller can skip. A Route read error other than
// NotFound, or an invalid setup once both are present, is returned as an error
// so the caller fails instead of skipping.
func imageMirroringLoadSetup(ctx context.Context, client crclient.Client, hc *hyperv1.HostedCluster) (bool, []hyperv1.ImageContentSource, string, error) {
	key := crclient.ObjectKey{Namespace: mirrorregistry.DefaultNamespace, Name: mirrorregistry.DefaultName}
	route := &routev1.Route{}
	err := client.Get(ctx, key, route)
	if err != nil && !apierrors.IsNotFound(err) {
		return false, nil, "", fmt.Errorf("read mirror fixture Route %s: %w", key, err)
	}
	if !imageMirroringConfigured(hc, err == nil) {
		return false, nil, "", nil
	}
	expected, err := imageMirroringExpected(hc, route)
	if err != nil {
		return false, nil, "", err
	}
	return true, expected, route.Spec.Host, nil
}

// Expectations come only from a validated snapshot of HC input, never from a
// producer conversion or either output. Mirror priority and multiplicity matter.
func imageMirroringExpected(hc *hyperv1.HostedCluster, route *routev1.Route) ([]hyperv1.ImageContentSource, error) {
	if hc == nil || len(hc.Spec.ImageContentSources) == 0 {
		return nil, fmt.Errorf("expected nonempty HC imageContentSources from the mirror fixture")
	}
	expected := hc.DeepCopy().Spec.ImageContentSources
	seen := sets.New[string]()
	for _, entry := range expected {
		if strings.TrimSpace(entry.Source) == "" || seen.Has(entry.Source) {
			return nil, fmt.Errorf("blank or duplicate HC source %q", entry.Source)
		}
		seen.Insert(entry.Source)
		if len(entry.Mirrors) == 0 {
			return nil, fmt.Errorf("HC source %q has no mirrors", entry.Source)
		}
		for _, mirror := range entry.Mirrors {
			if strings.TrimSpace(mirror) == "" {
				return nil, fmt.Errorf("HC source %q has a blank mirror", entry.Source)
			}
		}
	}
	if route == nil || strings.TrimSpace(route.Spec.Host) == "" {
		return nil, fmt.Errorf("mirror fixture Route has an empty host")
	}
	for _, source := range []string{"quay.io/libpod/registry", imageMirroringVirtualSource} {
		found := false
		for _, entry := range expected {
			if entry.Source != source {
				continue
			}
			for _, mirror := range entry.Mirrors {
				host, path, ok := strings.Cut(mirror, "/")
				if ok && path != "" && host == route.Spec.Host {
					found = true
				}
			}
		}
		if !found {
			return nil, fmt.Errorf("fixture source %q must have a mirror at exact Route host %q; HC mappings: %+v", source, route.Spec.Host, expected)
		}
	}
	return expected, nil
}
