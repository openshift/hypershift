package fromhub

import (
	"encoding/json"
	"testing"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/stretchr/testify/require"
)

func TestDeepMergeJSONMaps(t *testing.T) {
	t.Run("When the overlay replaces a non-map value, it should overwrite the destination", func(t *testing.T) {
		dst := map[string]any{"spec": map[string]any{"replicas": float64(1)}}
		src := map[string]any{"spec": map[string]any{"replicas": float64(3)}}
		deepMergeJSONMaps(dst, src)
		spec := dst["spec"].(map[string]any)
		require.Equal(t, float64(3), spec["replicas"])
	})

	t.Run("When the overlay adds a new key, it should appear in the destination", func(t *testing.T) {
		dst := map[string]any{"a": "1"}
		src := map[string]any{"b": "2"}
		deepMergeJSONMaps(dst, src)
		require.Equal(t, "2", dst["b"])
	})
}

func TestMergeObjectJSON(t *testing.T) {
	t.Run("When the original JSON has unknown fields, merge should keep them", func(t *testing.T) {
		merged, err := mergeObjectJSON(
			[]byte(`{"spec":{"infraID":"old","unknownFuture":"keep"},"status":{"version":{"status":"Partial"}}}`),
			[]byte(`{"spec":{"infraID":"new"}}`),
		)
		require.NoError(t, err)
		require.Contains(t, string(merged), `"unknownFuture":"keep"`)
		require.Contains(t, string(merged), `"infraID":"new"`)
		require.Contains(t, string(merged), `"status"`)
	})

	t.Run("When the original JSON is invalid, it should return an error", func(t *testing.T) {
		_, err := mergeObjectJSON([]byte(`{`), []byte(`{}`))
		require.Error(t, err)
		require.Contains(t, err.Error(), "decode original")
	})

	t.Run("When the edited JSON is invalid, it should return an error", func(t *testing.T) {
		_, err := mergeObjectJSON([]byte(`{}`), []byte(`{`))
		require.Error(t, err)
		require.Contains(t, err.Error(), "decode edited")
	})
}

func TestMergePutBundleFromSource(t *testing.T) {
	t.Run("When the GET source has HostedCluster and NodePools, it should merge edited fields", func(t *testing.T) {
		source := []byte(`{"hostedCluster":{"metadata":{"name":"example","resourceVersion":"1"},"spec":{"infraID":"old","unknown":"stay"}},"nodePools":[{"metadata":{"name":"workers","resourceVersion":"2"},"spec":{"replicas":1,"clusterName":"example"}}]}`)
		put := &ResourceBundle{
			HostedCluster: &hypershiftv1beta1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "example", ResourceVersion: "1"},
				Spec:       hypershiftv1beta1.HostedClusterSpec{InfraID: "new"},
			},
			NodePools: []hypershiftv1beta1.NodePool{{
				ObjectMeta: metav1.ObjectMeta{Name: "workers", ResourceVersion: "2"},
				Spec: hypershiftv1beta1.NodePoolSpec{
					ClusterName: "example",
					Replicas:    ptr.To(int32(3)),
				},
			}},
		}
		summary := editChangeSummary{hostedCluster: true, nodePools: []string{"workers"}}
		require.NoError(t, mergePutBundleFromSource(source, put, summary))
		require.Equal(t, "new", put.HostedCluster.Spec.InfraID)
		require.Equal(t, int32(3), *put.NodePools[0].Spec.Replicas)
		require.Equal(t, "example", put.HostedCluster.Name)
		require.Equal(t, "1", put.HostedCluster.ResourceVersion)
		require.Contains(t, string(put.hostedClusterWire), `"unknown":"stay"`)

		raw, err := json.Marshal(put)
		require.NoError(t, err)
		require.Contains(t, string(raw), `"unknown":"stay"`)
	})

	t.Run("When the GET source JSON is invalid, it should return an error", func(t *testing.T) {
		err := mergePutBundleFromSource([]byte(`{`), &ResourceBundle{}, editChangeSummary{hostedCluster: true})
		require.Error(t, err)
		require.Contains(t, err.Error(), "decode GET source")
	})
}

func TestFinalizePutBundle(t *testing.T) {
	t.Run("When the fetched bundle has getSource, it should merge on finalize", func(t *testing.T) {
		fetched := &ResourceBundle{
			getSource: []byte(`{"hostedCluster":{"metadata":{"name":"example"},"spec":{"infraID":"old","extra":"x"}}}`),
		}
		put := &ResourceBundle{
			HostedCluster: &hypershiftv1beta1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "example"},
				Spec:       hypershiftv1beta1.HostedClusterSpec{InfraID: "new"},
			},
		}
		require.NoError(t, finalizePutBundle(fetched, put, editChangeSummary{hostedCluster: true}))
		require.Equal(t, "new", put.HostedCluster.Spec.InfraID)
	})

	t.Run("When only one NodePool changed, it should omit HostedCluster from the PUT payload", func(t *testing.T) {
		fetched := &ResourceBundle{
			getSource: []byte(`{"hostedCluster":{"metadata":{"name":"example"},"spec":{"infraID":"same"}},"nodePools":[{"metadata":{"name":"a"},"spec":{"clusterName":"example"}}]}`),
		}
		put := &ResourceBundle{
			HostedCluster: &hypershiftv1beta1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "example"},
				Spec:       hypershiftv1beta1.HostedClusterSpec{InfraID: "same"},
			},
			NodePools: []hypershiftv1beta1.NodePool{
				{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: hypershiftv1beta1.NodePoolSpec{ClusterName: "example", Replicas: ptr.To(int32(2))}},
			},
		}
		summary := editChangeSummary{nodePools: []string{"a"}}
		require.NoError(t, finalizePutBundle(fetched, put, summary))
		require.Nil(t, put.HostedCluster)
		raw, err := json.Marshal(put)
		require.NoError(t, err)
		require.NotContains(t, string(raw), `"hostedCluster"`)
	})

	t.Run("When only one NodePool changed, it should include only that pool in the PUT", func(t *testing.T) {
		put := &ResourceBundle{
			NodePools: []hypershiftv1beta1.NodePool{
				{ObjectMeta: metav1.ObjectMeta{Name: "a"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "b"}},
			},
		}
		summary := editChangeSummary{nodePools: []string{"a"}}
		require.NoError(t, finalizePutBundle(&ResourceBundle{}, put, summary))
		require.Len(t, put.NodePools, 1)
		require.Equal(t, "a", put.NodePools[0].Name)
	})
}
