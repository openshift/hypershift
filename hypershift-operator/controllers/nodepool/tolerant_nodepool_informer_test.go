package nodepool

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/go-logr/logr"
)

// nodePoolUnstructured builds a minimal unstructured NodePool with the given spec.
func nodePoolUnstructured(namespace, name string, spec map[string]interface{}) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "hypershift.openshift.io/v1beta1",
		"kind":       "NodePool",
		"metadata": map[string]interface{}{
			"namespace": namespace,
			"name":      name,
		},
		"spec": spec,
	}}
}

func newListerWatcher(objects ...runtime.Object) *tolerantNodePoolListerWatcher {
	scheme := runtime.NewScheme()
	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		scheme,
		map[schema.GroupVersionResource]string{nodePoolGVR: "NodePoolList"},
		objects...,
	)
	return &tolerantNodePoolListerWatcher{
		ctx:       context.Background(),
		dynClient: dynClient,
		log:       logr.Discard(),
	}
}

func TestFindBadDurationFields(t *testing.T) {
	tests := []struct {
		name string
		spec map[string]interface{}
		want []string
	}{
		{
			name: "When all duration fields are valid, it should report none bad",
			spec: map[string]interface{}{"nodeDrainTimeout": "30s", "nodeVolumeDetachTimeout": "5m"},
			want: nil,
		},
		{
			name: "When nodeDrainTimeout is missing a unit, it should report it bad",
			spec: map[string]interface{}{"nodeDrainTimeout": "1"},
			want: []string{"nodeDrainTimeout"},
		},
		{
			name: "When both duration fields are unparsable, it should report both sorted",
			spec: map[string]interface{}{"nodeDrainTimeout": "1", "nodeVolumeDetachTimeout": "bogus"},
			want: []string{"nodeDrainTimeout", "nodeVolumeDetachTimeout"},
		},
		{
			name: "When no duration fields are set, it should report none bad",
			spec: map[string]interface{}{"clusterName": "example"},
			want: nil,
		},
		{
			name: "When a duration field is negative but parseable, it should not report it bad",
			spec: map[string]interface{}{"nodeDrainTimeout": "-5m"},
			want: nil,
		},
		{
			name: "When a duration field is present as a non-string, it should report it bad",
			spec: map[string]interface{}{"nodeDrainTimeout": int64(5)},
			want: []string{"nodeDrainTimeout"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			got := findBadDurationFields(nodePoolUnstructured("ns", "np", tt.spec))
			g.Expect(got).To(Equal(tt.want))
		})
	}
}

func TestTolerantNodePoolListerWatcher_ToNodePool(t *testing.T) {
	t.Run("When a NodePool has valid duration fields, it should convert without dropping any field", func(t *testing.T) {
		g := NewWithT(t)
		lw := newListerWatcher()
		u := nodePoolUnstructured("ns", "good", map[string]interface{}{"nodeDrainTimeout": "30s"})

		np, badFields, err := lw.toNodePool(u)

		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(badFields).To(BeEmpty())
		g.Expect(np.Spec.NodeDrainTimeout).ToNot(BeNil())
		g.Expect(np.Spec.NodeDrainTimeout.Duration.String()).To(Equal("30s"))
	})

	t.Run("When a NodePool has a malformed nodeDrainTimeout, it should drop that field and still convert", func(t *testing.T) {
		g := NewWithT(t)
		lw := newListerWatcher()
		u := nodePoolUnstructured("ns", "bad", map[string]interface{}{"nodeDrainTimeout": "1"})

		np, badFields, err := lw.toNodePool(u)

		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(badFields).To(Equal([]string{"nodeDrainTimeout"}))
		g.Expect(np.Spec.NodeDrainTimeout).To(BeNil())
	})

	t.Run("When both duration fields are malformed, it should drop both and still convert", func(t *testing.T) {
		g := NewWithT(t)
		lw := newListerWatcher()
		u := nodePoolUnstructured("ns", "bad", map[string]interface{}{
			"nodeDrainTimeout":        "1",
			"nodeVolumeDetachTimeout": "bogus",
		})

		np, badFields, err := lw.toNodePool(u)

		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(badFields).To(Equal([]string{"nodeDrainTimeout", "nodeVolumeDetachTimeout"}))
		g.Expect(np.Spec.NodeDrainTimeout).To(BeNil())
		g.Expect(np.Spec.NodeVolumeDetachTimeout).To(BeNil())
	})

	t.Run("When a NodePool is sanitized, it should not mutate the source object", func(t *testing.T) {
		g := NewWithT(t)
		lw := newListerWatcher()
		u := nodePoolUnstructured("ns", "bad", map[string]interface{}{"nodeDrainTimeout": "1"})

		_, _, err := lw.toNodePool(u)

		g.Expect(err).ToNot(HaveOccurred())
		val, found, _ := unstructured.NestedString(u.Object, "spec", "nodeDrainTimeout")
		g.Expect(found).To(BeTrue())
		g.Expect(val).To(Equal("1"))
	})
}

func TestTolerantNodePoolListerWatcher_List(t *testing.T) {
	t.Run("When the list contains a healthy and a malformed NodePool, it should return both as typed objects", func(t *testing.T) {
		g := NewWithT(t)
		healthy := nodePoolUnstructured("ns", "healthy", map[string]interface{}{"nodeDrainTimeout": "30s"})
		malformed := nodePoolUnstructured("ns", "malformed", map[string]interface{}{"nodeDrainTimeout": "1"})
		lw := newListerWatcher(healthy, malformed)

		obj, err := lw.List(metav1.ListOptions{})

		g.Expect(err).ToNot(HaveOccurred())
		list, ok := obj.(*hyperv1.NodePoolList)
		g.Expect(ok).To(BeTrue())
		g.Expect(list.Items).To(HaveLen(2))

		byName := map[string]hyperv1.NodePool{}
		for _, np := range list.Items {
			byName[np.Name] = np
		}
		g.Expect(byName).To(HaveKey("healthy"))
		g.Expect(byName).To(HaveKey("malformed"))
		g.Expect(byName["healthy"].Spec.NodeDrainTimeout).ToNot(BeNil())
		g.Expect(byName["malformed"].Spec.NodeDrainTimeout).To(BeNil())
	})

	t.Run("When a malformed NodePool is corrected, it should be listed with the field restored", func(t *testing.T) {
		g := NewWithT(t)
		scheme := runtime.NewScheme()
		dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
			scheme,
			map[schema.GroupVersionResource]string{nodePoolGVR: "NodePoolList"},
			nodePoolUnstructured("ns", "np", map[string]interface{}{"nodeDrainTimeout": "1"}),
		)
		lw := &tolerantNodePoolListerWatcher{ctx: context.Background(), dynClient: dynClient, log: logr.Discard()}

		// Before correction: the malformed field is dropped but the object is listed.
		obj, err := lw.List(metav1.ListOptions{})
		g.Expect(err).ToNot(HaveOccurred())
		before := obj.(*hyperv1.NodePoolList)
		g.Expect(before.Items).To(HaveLen(1))
		g.Expect(before.Items[0].Spec.NodeDrainTimeout).To(BeNil())

		// Correct the value directly in the backing store.
		fixed := nodePoolUnstructured("ns", "np", map[string]interface{}{"nodeDrainTimeout": "30s"})
		_, err = dynClient.Resource(nodePoolGVR).Namespace("ns").Update(context.Background(), fixed, metav1.UpdateOptions{})
		g.Expect(err).ToNot(HaveOccurred())

		// After correction: the field is restored and nothing is dropped.
		obj, err = lw.List(metav1.ListOptions{})
		g.Expect(err).ToNot(HaveOccurred())
		after := obj.(*hyperv1.NodePoolList)
		g.Expect(after.Items).To(HaveLen(1))
		g.Expect(after.Items[0].Spec.NodeDrainTimeout).ToNot(BeNil())
		g.Expect(after.Items[0].Spec.NodeDrainTimeout.Duration.String()).To(Equal("30s"))
	})

	t.Run("When the list is requested, it should propagate the list resource version", func(t *testing.T) {
		g := NewWithT(t)
		lw := newListerWatcher(nodePoolUnstructured("ns", "np", map[string]interface{}{"nodeDrainTimeout": "30s"}))

		obj, err := lw.List(metav1.ListOptions{})

		g.Expect(err).ToNot(HaveOccurred())
		list := obj.(*hyperv1.NodePoolList)
		g.Expect(list.GetResourceVersion()).ToNot(BeEmpty())
	})
}

func TestTolerantNodePoolListerWatcher_ConvertEvent(t *testing.T) {
	lw := newListerWatcher()

	t.Run("When a watch event carries a malformed NodePool, it should keep the event with the field dropped", func(t *testing.T) {
		g := NewWithT(t)
		event := watch.Event{
			Type:   watch.Modified,
			Object: nodePoolUnstructured("ns", "bad", map[string]interface{}{"nodeDrainTimeout": "1"}),
		}

		out, keep := lw.convertEvent(event)

		g.Expect(keep).To(BeTrue())
		g.Expect(out.Type).To(Equal(watch.Modified))
		np, ok := out.Object.(*hyperv1.NodePool)
		g.Expect(ok).To(BeTrue())
		g.Expect(np.Name).To(Equal("bad"))
		g.Expect(np.Spec.NodeDrainTimeout).To(BeNil())
	})

	t.Run("When a watch event carries a healthy NodePool, it should keep it converted to typed", func(t *testing.T) {
		g := NewWithT(t)
		event := watch.Event{
			Type:   watch.Added,
			Object: nodePoolUnstructured("ns", "good", map[string]interface{}{"nodeDrainTimeout": "30s"}),
		}

		out, keep := lw.convertEvent(event)

		g.Expect(keep).To(BeTrue())
		np := out.Object.(*hyperv1.NodePool)
		g.Expect(np.Spec.NodeDrainTimeout).ToNot(BeNil())
	})

	t.Run("When a delete event carries an undecodable NodePool, it should forward a metadata-only object so the cache evicts it", func(t *testing.T) {
		g := NewWithT(t)
		// replicas is *int32; a string value makes typed conversion fail for a
		// reason unrelated to duration fields, so it cannot be repaired.
		u := nodePoolUnstructured("ns", "broken", map[string]interface{}{"replicas": "not-an-int"})
		event := watch.Event{Type: watch.Deleted, Object: u}

		out, keep := lw.convertEvent(event)

		g.Expect(keep).To(BeTrue())
		g.Expect(out.Type).To(Equal(watch.Deleted))
		np, ok := out.Object.(*hyperv1.NodePool)
		g.Expect(ok).To(BeTrue())
		g.Expect(np.Namespace).To(Equal("ns"))
		g.Expect(np.Name).To(Equal("broken"))
	})

	t.Run("When a non-delete event carries an undecodable NodePool, it should be dropped", func(t *testing.T) {
		g := NewWithT(t)
		u := nodePoolUnstructured("ns", "broken", map[string]interface{}{"replicas": "not-an-int"})
		event := watch.Event{Type: watch.Modified, Object: u}

		_, keep := lw.convertEvent(event)

		g.Expect(keep).To(BeFalse())
	})

	t.Run("When a watch event carries a non-NodePool object, it should pass through unchanged", func(t *testing.T) {
		g := NewWithT(t)
		status := &metav1.Status{Status: metav1.StatusFailure, Message: "boom"}
		event := watch.Event{Type: watch.Error, Object: status}

		out, keep := lw.convertEvent(event)

		g.Expect(keep).To(BeTrue())
		g.Expect(out.Object).To(BeIdenticalTo(status))
	})
}

func TestNewConvertingWatch(t *testing.T) {
	convert := newListerWatcher().convertEvent

	t.Run("When the source emits a malformed NodePool event, it should forward it converted with the field dropped", func(t *testing.T) {
		g := NewWithT(t)
		source := watch.NewFakeWithChanSize(1, false)
		source.Modify(nodePoolUnstructured("ns", "bad", map[string]interface{}{"nodeDrainTimeout": "1"}))
		cw := newConvertingWatch(source, convert)
		defer cw.Stop()

		var ev watch.Event
		g.Eventually(cw.ResultChan()).Should(Receive(&ev))
		g.Expect(ev.Type).To(Equal(watch.Modified))
		np, ok := ev.Object.(*hyperv1.NodePool)
		g.Expect(ok).To(BeTrue())
		g.Expect(np.Spec.NodeDrainTimeout).To(BeNil())
	})

	t.Run("When Stop is called, it should close the result channel", func(t *testing.T) {
		g := NewWithT(t)
		cw := newConvertingWatch(watch.NewFake(), convert)
		cw.Stop()
		g.Eventually(cw.ResultChan()).Should(BeClosed())
	})

	t.Run("When Stop is called while an event is pending and unread, it should still stop without leaking", func(t *testing.T) {
		g := NewWithT(t)
		source := watch.NewFakeWithChanSize(1, false)
		source.Add(nodePoolUnstructured("ns", "np", map[string]interface{}{"nodeDrainTimeout": "30s"}))
		cw := newConvertingWatch(source, convert)
		// Intentionally never read from ResultChan: run() may be blocked on the
		// result send. Stop() must still release it.
		cw.Stop()
		g.Eventually(cw.ResultChan()).Should(BeClosed())
	})

	t.Run("When Stop is called twice, it should not panic", func(t *testing.T) {
		cw := newConvertingWatch(watch.NewFake(), convert)
		cw.Stop()
		cw.Stop()
	})
}
