package fromhub

import (
	"encoding/json"
	"testing"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/stretchr/testify/require"
)

func TestApplyEditedJSONFields(t *testing.T) {
	t.Run("When the edit changes a value, it should overwrite the base value", func(t *testing.T) {
		base := map[string]any{"spec": map[string]any{"replicas": float64(1)}}
		fetched := map[string]any{"spec": map[string]any{"replicas": float64(1)}}
		edited := map[string]any{"spec": map[string]any{"replicas": float64(3)}}
		applyEditedJSONFields(base, fetched, edited)
		require.Equal(t, float64(3), base["spec"].(map[string]any)["replicas"])
	})

	t.Run("When the edit adds a key, it should appear in the base", func(t *testing.T) {
		base := map[string]any{"a": "1"}
		fetched := map[string]any{"a": "1"}
		edited := map[string]any{"a": "1", "b": "2"}
		applyEditedJSONFields(base, fetched, edited)
		require.Equal(t, "2", base["b"])
	})

	t.Run("When the edit deletes a key, it should be removed from the base", func(t *testing.T) {
		base := map[string]any{"a": "1", "b": "2"}
		fetched := map[string]any{"a": "1", "b": "2"}
		edited := map[string]any{"a": "1"}
		applyEditedJSONFields(base, fetched, edited)
		require.NotContains(t, base, "b")
	})

	t.Run("When a nested value changes, sibling unknown fields should survive", func(t *testing.T) {
		base := map[string]any{
			"spec":   map[string]any{"replicas": float64(1), "unknownFuture": "keep"},
			"status": map[string]any{"version": "4.19.0"},
		}
		fetched := map[string]any{
			"spec":   map[string]any{"replicas": float64(1)},
			"status": map[string]any{"version": "4.19.0"},
		}
		edited := map[string]any{
			"spec":   map[string]any{"replicas": float64(3)},
			"status": map[string]any{"version": "4.19.0"},
		}
		applyEditedJSONFields(base, fetched, edited)
		spec := base["spec"].(map[string]any)
		require.Equal(t, float64(3), spec["replicas"])
		require.Equal(t, "keep", spec["unknownFuture"])
		require.Equal(t, "4.19.0", base["status"].(map[string]any)["version"])
	})

	t.Run("When the edit deletes a nested key, only that key should be removed", func(t *testing.T) {
		base := map[string]any{
			"metadata": map[string]any{"labels": map[string]any{"team": "x", "keep": "y"}, "name": "example"},
		}
		fetched := map[string]any{
			"metadata": map[string]any{"labels": map[string]any{"team": "x", "keep": "y"}, "name": "example"},
		}
		edited := map[string]any{
			"metadata": map[string]any{"labels": map[string]any{"keep": "y"}, "name": "example"},
		}
		applyEditedJSONFields(base, fetched, edited)
		labels := base["metadata"].(map[string]any)["labels"].(map[string]any)
		require.NotContains(t, labels, "team")
		require.Equal(t, "y", labels["keep"])
		require.Equal(t, "example", base["metadata"].(map[string]any)["name"])
	})
}

func TestMergeEditedObjectJSON(t *testing.T) {
	t.Run("When the fetched object has unknown fields, merge should keep them", func(t *testing.T) {
		merged, err := mergeEditedObjectJSON(
			[]byte(`{"spec":{"infraID":"old","unknownFuture":"keep"},"status":{"version":{"status":"Partial"}}}`),
			[]byte(`{"spec":{"infraID":"old"}}`),
			[]byte(`{"spec":{"infraID":"new"}}`),
		)
		require.NoError(t, err)
		require.Contains(t, string(merged), `"unknownFuture":"keep"`)
		require.Contains(t, string(merged), `"infraID":"new"`)
		require.Contains(t, string(merged), `"status"`)
	})

	t.Run("When the edit deletes a field, merge should remove it from the wire", func(t *testing.T) {
		// The edited document is what marshaling the edited typed object
		// produces: an emptied labels map is omitted entirely (omitempty), so
		// the user's deletion shows up as a missing key, never as {}.
		merged, err := mergeEditedObjectJSON(
			[]byte(`{"metadata":{"labels":{"team":"x"}},"spec":{"infraID":"old","unknownFuture":"keep"}}`),
			[]byte(`{"metadata":{"labels":{"team":"x"}},"spec":{"infraID":"old"}}`),
			[]byte(`{"metadata":{},"spec":{"infraID":"new"}}`),
		)
		require.NoError(t, err)
		require.NotContains(t, string(merged), `"team"`)
		require.NotContains(t, string(merged), `"labels"`)
		require.Contains(t, string(merged), `"infraID":"new"`)
		require.Contains(t, string(merged), `"unknownFuture":"keep"`)
	})

	t.Run("When the base JSON is invalid, it should return an error", func(t *testing.T) {
		_, err := mergeEditedObjectJSON([]byte(`{`), []byte(`{}`), []byte(`{}`))
		require.Error(t, err)
		require.Contains(t, err.Error(), "decode original")
	})

	t.Run("When a large number is edited, the merged value should keep its exact JSON digits", func(t *testing.T) {
		// 9007199254740993 = 2^53+1 cannot be represented as float64
		// (it would round to 9007199254740992).
		merged, err := mergeEditedObjectJSON(
			[]byte(`{"spec":{"generation":9007199254740993}}`),
			[]byte(`{"spec":{"generation":9007199254740993}}`),
			[]byte(`{"spec":{"generation":9007199254740995}}`),
		)
		require.NoError(t, err)
		require.Contains(t, string(merged), `"generation":9007199254740995`)
		require.NotContains(t, string(merged), `9007199254740996`)
	})

	t.Run("When a large number is untouched, the merged value should keep the GET value byte-for-byte", func(t *testing.T) {
		merged, err := mergeEditedObjectJSON(
			[]byte(`{"spec":{"generation":9007199254740993,"infraID":"old"}}`),
			[]byte(`{"spec":{"generation":9007199254740993,"infraID":"old"}}`),
			[]byte(`{"spec":{"generation":9007199254740993,"infraID":"new"}}`),
		)
		require.NoError(t, err)
		require.Contains(t, string(merged), `"generation":9007199254740993`)
		require.Contains(t, string(merged), `"infraID":"new"`)
	})

	t.Run("When the edit changes one list entry, untouched entries should keep their raw GET form", func(t *testing.T) {
		// The user lowered tolerationSeconds on the first toleration. The
		// second toleration carries an unmodeled field the editor never
		// rendered; it must survive even though the list itself changed.
		merged, err := mergeEditedObjectJSON(
			[]byte(`{"spec":{"tolerations":[{"key":"a","operator":"Exists","effect":"NoSchedule","tolerationSeconds":3600},{"key":"b","operator":"Exists","effect":"NoSchedule","tolerationSeconds":3600,"futureField":"keep"}]}}`),
			[]byte(`{"spec":{"tolerations":[{"effect":"NoSchedule","key":"a","operator":"Exists","tolerationSeconds":3600},{"effect":"NoSchedule","key":"b","operator":"Exists","tolerationSeconds":3600}]}}`),
			[]byte(`{"spec":{"tolerations":[{"effect":"NoSchedule","key":"a","operator":"Exists","tolerationSeconds":60},{"effect":"NoSchedule","key":"b","operator":"Exists","tolerationSeconds":3600}]}}`),
		)
		require.NoError(t, err)
		require.Contains(t, string(merged), `"tolerationSeconds":60`)
		require.Contains(t, string(merged), `"futureField":"keep"`)
	})

	t.Run("When the edit deletes a list entry, surviving entries should keep their raw GET form", func(t *testing.T) {
		merged, err := mergeEditedObjectJSON(
			[]byte(`{"spec":{"taints":[{"key":"a","effect":"NoSchedule"},{"key":"b","effect":"NoExecute","futureField":"keep"}]}}`),
			[]byte(`{"spec":{"taints":[{"effect":"NoSchedule","key":"a"},{"effect":"NoExecute","key":"b"}]}}`),
			[]byte(`{"spec":{"taints":[{"effect":"NoExecute","key":"b"}]}}`),
		)
		require.NoError(t, err)
		require.NotContains(t, string(merged), `"key":"a"`)
		require.Contains(t, string(merged), `"futureField":"keep"`)
	})

	t.Run("When the edit adds a list entry, existing entries should keep their raw GET form", func(t *testing.T) {
		merged, err := mergeEditedObjectJSON(
			[]byte(`{"spec":{"taints":[{"key":"a","effect":"NoSchedule","futureField":"keep"}]}}`),
			[]byte(`{"spec":{"taints":[{"effect":"NoSchedule","key":"a"}]}}`),
			[]byte(`{"spec":{"taints":[{"effect":"NoSchedule","key":"a"},{"effect":"NoExecute","key":"new"}]}}`),
		)
		require.NoError(t, err)
		require.Contains(t, string(merged), `"futureField":"keep"`)
		require.Contains(t, string(merged), `"key":"new"`)
	})

	t.Run("When the fetched JSON is invalid, it should return an error", func(t *testing.T) {
		_, err := mergeEditedObjectJSON([]byte(`{}`), []byte(`{`), []byte(`{}`))
		require.Error(t, err)
		require.Contains(t, err.Error(), "decode fetched")
	})

	t.Run("When the edited JSON is invalid, it should return an error", func(t *testing.T) {
		_, err := mergeEditedObjectJSON([]byte(`{}`), []byte(`{}`), []byte(`{`))
		require.Error(t, err)
		require.Contains(t, err.Error(), "decode edited")
	})
}

func TestMergePutBundleFromSource(t *testing.T) {
	t.Run("When the GET source has HostedCluster and NodePools, it should merge edited fields", func(t *testing.T) {
		fetched := &ResourceBundle{
			HostedCluster: &hypershiftv1beta1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "example", ResourceVersion: "1"},
				Spec:       hypershiftv1beta1.HostedClusterSpec{InfraID: "old"},
			},
			NodePools: []hypershiftv1beta1.NodePool{{
				ObjectMeta: metav1.ObjectMeta{Name: "workers", ResourceVersion: "2"},
				Spec: hypershiftv1beta1.NodePoolSpec{
					ClusterName: "example",
					Replicas:    ptr.To(int32(1)),
				},
			}},
			getSource: []byte(`{"hostedCluster":{"metadata":{"name":"example","resourceVersion":"1"},"spec":{"infraID":"old","unknown":"stay"}},"nodePools":[{"metadata":{"name":"workers","resourceVersion":"2"},"spec":{"replicas":1,"clusterName":"example"}}]}`),
		}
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
		require.NoError(t, mergePutBundleFromSource(fetched, put, summary))
		require.Equal(t, "new", put.HostedCluster.Spec.InfraID)
		require.Equal(t, int32(3), *put.NodePools[0].Spec.Replicas)
		require.Equal(t, "example", put.HostedCluster.Name)
		require.Equal(t, "1", put.HostedCluster.ResourceVersion)
		require.Contains(t, string(put.hostedClusterWire), `"unknown":"stay"`)

		raw, err := json.Marshal(put)
		require.NoError(t, err)
		require.Contains(t, string(raw), `"unknown":"stay"`)
	})

	t.Run("When the edit deletes a field, it should stay deleted in the PUT wire", func(t *testing.T) {
		fetched := &ResourceBundle{
			HostedCluster: &hypershiftv1beta1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "example",
					ResourceVersion: "1",
					Labels:          map[string]string{"team": "x"},
				},
				Spec: hypershiftv1beta1.HostedClusterSpec{InfraID: "old"},
			},
			getSource: []byte(`{"hostedCluster":{"metadata":{"name":"example","resourceVersion":"1","labels":{"team":"x"}},"spec":{"infraID":"old","unknown":"stay"}}}`),
		}
		put := &ResourceBundle{
			HostedCluster: &hypershiftv1beta1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "example", ResourceVersion: "1"},
				Spec:       hypershiftv1beta1.HostedClusterSpec{InfraID: "new"},
			},
		}
		summary := editChangeSummary{hostedCluster: true}
		require.NoError(t, mergePutBundleFromSource(fetched, put, summary))
		require.Empty(t, put.HostedCluster.Labels)
		require.NotContains(t, string(put.hostedClusterWire), `"team"`)
		require.Contains(t, string(put.hostedClusterWire), `"infraID":"new"`)
		require.Contains(t, string(put.hostedClusterWire), `"unknown":"stay"`)

		raw, err := json.Marshal(put)
		require.NoError(t, err)
		require.NotContains(t, string(raw), `"team":"x"`)
	})

	t.Run("When the GET source JSON is invalid, it should return an error", func(t *testing.T) {
		err := mergePutBundleFromSource(&ResourceBundle{getSource: []byte(`{`)}, &ResourceBundle{}, editChangeSummary{hostedCluster: true})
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
