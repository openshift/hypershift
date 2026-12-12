//go:build e2ev2 || hcpsim

// Package mirroring checks rendered mirror policy independently of how the test platform starts.
package mirroring

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	configv1 "github.com/openshift/api/config/v1"

	corev1 "k8s.io/api/core/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

const (
	// IgnitionConfigName names the ConfigMap containing the worker IDMS fragment.
	IgnitionConfigName = "ignition-config-40-image-content-source"
	// WorkerLabel selects workers as the target for the rendered IDMS.
	WorkerLabel = "machineconfiguration.openshift.io/role"
	// CoreLabel identifies control-plane-generated ignition config inputs.
	CoreLabel = "hypershift.openshift.io/core-ignition-config"
)

// GetIDMS reads the operator-managed guest IDMS by name.
func GetIDMS(ctx context.Context, c client.Client) ([]*configv1.ImageDigestMirrorSet, error) {
	object := &configv1.ImageDigestMirrorSet{}
	if err := c.Get(ctx, client.ObjectKey{Name: "cluster"}, object); err != nil {
		return nil, err
	}
	return []*configv1.ImageDigestMirrorSet{object}, nil
}

// GetConfigMap reads the management ConfigMap containing the worker IDMS.
func GetConfigMap(ctx context.Context, c client.Client, namespace string) ([]*corev1.ConfigMap, error) {
	if strings.TrimSpace(namespace) == "" {
		return nil, fmt.Errorf("ignition ConfigMap requires a nonempty control plane namespace")
	}
	object := &corev1.ConfigMap{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: IgnitionConfigName}, object); err != nil {
		return nil, err
	}
	return []*corev1.ConfigMap{object}, nil
}

// CheckIDMS checks the worker role and the exact source-to-mirror mappings.
func CheckIDMS(objects []*configv1.ImageDigestMirrorSet, expected []hyperv1.ImageContentSource) (bool, string, error) {
	if len(objects) != 1 || objects[0] == nil {
		return false, "expected exactly one nonnil ImageDigestMirrorSet/cluster", nil
	}
	object := objects[0]
	if object.Name != "cluster" || object.Namespace != "" {
		return false, fmt.Sprintf("expected cluster-scoped ImageDigestMirrorSet/cluster, got %s/%s", object.Namespace, object.Name), nil
	}
	if object.Labels[WorkerLabel] != "worker" {
		return false, fmt.Sprintf("ImageDigestMirrorSet/cluster expected worker role, got %q", object.Labels[WorkerLabel]), nil
	}
	return CheckMappings(object.Spec.ImageDigestMirrors, expected)
}

// CheckEmptyIDMS checks that HCCO retained the managed object without mappings.
func CheckEmptyIDMS(objects []*configv1.ImageDigestMirrorSet) (bool, string) {
	if len(objects) != 1 || objects[0] == nil {
		return false, "expected exactly one nonnil ImageDigestMirrorSet/cluster"
	}
	object := objects[0]
	if object.Name != "cluster" || object.Namespace != "" {
		return false, fmt.Sprintf("expected cluster-scoped ImageDigestMirrorSet/cluster, got %s/%s", object.Namespace, object.Name)
	}
	if len(object.Spec.ImageDigestMirrors) != 0 {
		return false, fmt.Sprintf("ImageDigestMirrorSet/cluster still has mappings after imageContentSources removal: %+v", object.Spec.ImageDigestMirrors)
	}
	return true, "ImageDigestMirrorSet/cluster has no mappings"
}

// CheckMappings compares the mappings, preserving order and multiplicity within each source.
func CheckMappings(actual []configv1.ImageDigestMirrors, expected []hyperv1.ImageContentSource) (bool, string, error) {
	mismatch := fmt.Sprintf("IDMS mappings mismatch: expected HC mappings %+v, got %+v (mirror order and multiplicity must match)", expected, actual)
	if len(expected) == 0 || len(actual) != len(expected) {
		return false, mismatch, nil
	}
	bySource := map[string][]string{}
	for _, entry := range expected {
		if strings.TrimSpace(entry.Source) == "" || len(entry.Mirrors) == 0 {
			return false, "invalid expected HC mappings: " + mismatch, nil
		}
		if _, duplicate := bySource[entry.Source]; duplicate {
			return false, "duplicate expected HC source: " + mismatch, nil
		}
		bySource[entry.Source] = entry.Mirrors
	}
	for _, entry := range actual {
		mirrors, ok := bySource[entry.Source]
		if !ok {
			return false, mismatch, nil
		}
		got := make([]string, len(entry.Mirrors))
		for i, mirror := range entry.Mirrors {
			got[i] = string(mirror)
		}
		if !reflect.DeepEqual(got, mirrors) {
			return false, mismatch, nil
		}
		delete(bySource, entry.Source)
	}
	return true, "", nil
}

// CheckConfigMap decodes the ignition fragment and checks its worker IDMS.
func CheckConfigMap(objects []*corev1.ConfigMap, namespace string, expected []hyperv1.ImageContentSource) (bool, string, error) {
	if len(objects) != 1 || objects[0] == nil {
		return false, fmt.Sprintf("expected exactly one nonnil ConfigMap %s/%s", namespace, IgnitionConfigName), nil
	}
	object := objects[0]
	identity := fmt.Sprintf("ConfigMap %s/%s", object.Namespace, object.Name)
	if namespace == "" || object.Namespace != namespace || object.Name != IgnitionConfigName {
		return false, identity + " is not the named HCP ignition target", nil
	}
	if object.Labels[CoreLabel] != "true" {
		return false, fmt.Sprintf("%s expected core-ignition-config label true, got %q", identity, object.Labels[CoreLabel]), nil
	}
	if strings.TrimSpace(object.Data["config"]) == "" {
		return false, identity + " has missing/empty data.config", nil
	}
	payload := &configv1.ImageDigestMirrorSet{}
	if err := yaml.Unmarshal([]byte(object.Data["config"]), payload); err != nil {
		return false, fmt.Sprintf("%s data.config YAML decode failed: %v", identity, err), nil
	}
	if payload.APIVersion != "config.openshift.io/v1" || payload.Kind != "ImageDigestMirrorSet" {
		return false, fmt.Sprintf("%s expected config.openshift.io/v1 ImageDigestMirrorSet payload, got %q %q", identity, payload.APIVersion, payload.Kind), nil
	}
	done, reason, err := CheckIDMS([]*configv1.ImageDigestMirrorSet{payload}, expected)
	if !done {
		reason = identity + " decoded payload: " + reason
	}
	return done, reason, err
}
