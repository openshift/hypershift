//go:build e2ev2 && backuprestore

package backuprestore

import (
	"errors"
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestCheckDisposableNamespace(t *testing.T) {
	hc := func(name string) hyperv1.HostedCluster {
		return hyperv1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}
	np := func(name, cluster string) hyperv1.NodePool {
		return hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       hyperv1.NodePoolSpec{ClusterName: cluster},
		}
	}

	tests := []struct {
		name           string
		namespace      string
		hostedClusters []hyperv1.HostedCluster
		nodePools      []hyperv1.NodePool
		wantDisposable bool
	}{
		{
			name:           "dedicated namespace with only the cluster under test",
			namespace:      "clusters",
			hostedClusters: []hyperv1.HostedCluster{hc("test")},
			nodePools:      []hyperv1.NodePool{np("test-pool", "test")},
			wantDisposable: true,
		},
		{
			name:           "empty namespace name",
			namespace:      "",
			hostedClusters: []hyperv1.HostedCluster{hc("test")},
		},
		{
			name:           "default namespace",
			namespace:      "default",
			hostedClusters: []hyperv1.HostedCluster{hc("test")},
		},
		{
			name:           "hypershift operator namespace",
			namespace:      "hypershift",
			hostedClusters: []hyperv1.HostedCluster{hc("test")},
		},
		{
			name:           "kube- prefixed namespace",
			namespace:      "kube-system",
			hostedClusters: []hyperv1.HostedCluster{hc("test")},
		},
		{
			name:           "openshift- prefixed namespace",
			namespace:      "openshift-adp",
			hostedClusters: []hyperv1.HostedCluster{hc("test")},
		},
		{
			name:           "namespace shared with another HostedCluster",
			namespace:      "clusters",
			hostedClusters: []hyperv1.HostedCluster{hc("test"), hc("other")},
		},
		{
			name:           "namespace holds a NodePool of another cluster",
			namespace:      "clusters",
			hostedClusters: []hyperv1.HostedCluster{hc("test")},
			nodePools:      []hyperv1.NodePool{np("test-pool", "test"), np("stray-pool", "other")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkDisposableNamespace(tt.namespace, "test", tt.hostedClusters, tt.nodePools)
			if tt.wantDisposable {
				if err != nil {
					t.Fatalf("expected namespace to be disposable, got %v", err)
				}
				return
			}
			if !errors.Is(err, ErrNamespaceNotDisposable) {
				t.Fatalf("expected ErrNamespaceNotDisposable, got %v", err)
			}
		})
	}
}

func TestSupportsVerb(t *testing.T) {
	tests := []struct {
		name     string
		verbs    metav1.Verbs
		verb     string
		expected bool
	}{
		{
			name:     "verb exists in list",
			verbs:    metav1.Verbs{"get", "list", "watch", "create", "update", "delete"},
			verb:     "list",
			expected: true,
		},
		{
			name:     "verb does not exist in list",
			verbs:    metav1.Verbs{"get", "list", "watch"},
			verb:     "delete",
			expected: false,
		},
		{
			name:     "empty verb string",
			verbs:    metav1.Verbs{"get", "list"},
			verb:     "",
			expected: false,
		},
		{
			name:     "wildcard verb exists",
			verbs:    metav1.Verbs{"*"},
			verb:     "*",
			expected: true,
		},
		{
			name:     "wildcard verb does not match specific verb",
			verbs:    metav1.Verbs{"*"},
			verb:     "get",
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := supportsVerb(tt.verbs, tt.verb)
			if result != tt.expected {
				t.Errorf("supportsVerb(%v, %q) = %v, want %v", tt.verbs, tt.verb, result, tt.expected)
			}
		})
	}
}
