package util

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	hyperapi "github.com/openshift/hypershift/support/api"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestFindSingleActiveNodePool(t *testing.T) {
	cluster := crclient.ObjectKey{Namespace: "clusters", Name: "perf"}
	zonal := &hyperv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{Namespace: cluster.Namespace, Name: "perf-1"},
		Spec:       hyperv1.NodePoolSpec{ClusterName: cluster.Name},
	}
	secondZone := zonal.DeepCopy()
	secondZone.Name = "perf-2"
	unrelated := zonal.DeepCopy()
	unrelated.Name = cluster.Name
	unrelated.Spec.ClusterName = "other-cluster"
	otherNamespace := zonal.DeepCopy()
	otherNamespace.Namespace = "other-namespace"
	for _, tt := range []struct {
		name    string
		pools   []crclient.Object
		wantErr string
	}{
		{name: "When a single zonal pool belongs to the guest, it should select it by cluster and namespace", pools: []crclient.Object{zonal, unrelated, otherNamespace}},
		{name: "When no pool belongs to the guest, it should report zero matches", pools: []crclient.Object{unrelated, otherNamespace}, wantErr: "found 0"},
		{name: "When two zonal pools belong to the guest, it should report an ambiguous benchmark topology", pools: []crclient.Object{zonal, secondZone}, wantErr: "found 2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			client := fake.NewClientBuilder().WithScheme(hyperapi.Scheme).WithObjects(tt.pools...).Build()
			pool, err := FindSingleActiveNodePool(t.Context(), client, cluster)
			if tt.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(crclient.ObjectKeyFromObject(pool)).To(Equal(crclient.ObjectKeyFromObject(zonal)))
		})
	}
}

func TestSetNodePoolReplicas(t *testing.T) {
	t.Run("When scaling a fixed-size pool, it should change the desired count and preserve available status", func(t *testing.T) {
		g := NewWithT(t)
		np := &hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{Namespace: "clusters", Name: "perf"},
			Spec:       hyperv1.NodePoolSpec{Replicas: ptr.To(int32(2))},
			Status:     hyperv1.NodePoolStatus{Replicas: 2},
		}
		client := fake.NewClientBuilder().WithScheme(hyperapi.Scheme).WithStatusSubresource(np).WithObjects(np).Build()
		key := crclient.ObjectKeyFromObject(np)
		g.Expect(SetNodePoolReplicas(t.Context(), client, key, 10)).To(Succeed())
		g.Expect(client.Get(t.Context(), key, np)).To(Succeed())
		g.Expect(np.Spec.Replicas).To(HaveValue(Equal(int32(10))))
		g.Expect(np.Status.Replicas).To(Equal(int32(2)))
	})
}

func TestCheckNodePoolReplicas(t *testing.T) {
	for _, tt := range []struct {
		name     string
		desired  *int32
		observed int32
		ready    bool
		wantErr  string
	}{
		{name: "When Ready is already true but workers are still scaling, it should reject the old count", desired: ptr.To(int32(10)), observed: 2, ready: true, wantErr: "available replicas 2"},
		{name: "When the pool has converged to a different count, it should require the explicit target", desired: ptr.To(int32(2)), observed: 2, ready: true, wantErr: "want 10 of each"},
		{name: "When availability reaches the requested count, it should accept the NodePool", desired: ptr.To(int32(10)), observed: 10, ready: true},
		{name: "When initial readiness is missing, it should wait for Ready", desired: ptr.To(int32(10)), observed: 10, wantErr: "waiting for Ready=True"},
		{name: "When the desired count is unset, it should reject the NodePool", observed: 10, ready: true, wantErr: "desired replicas 0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			np := &hyperv1.NodePool{Spec: hyperv1.NodePoolSpec{Replicas: tt.desired}, Status: hyperv1.NodePoolStatus{Replicas: tt.observed}}
			if tt.ready {
				np.Status.Conditions = []hyperv1.NodePoolCondition{{Type: hyperv1.NodePoolReadyConditionType, Status: corev1.ConditionTrue}}
			}
			err := CheckNodePoolReplicas(np, 10, true)
			if tt.wantErr == "" {
				g.Expect(err).NotTo(HaveOccurred())
			} else {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)))
			}
		})
	}
}

func TestWaitForNodePoolReplicas(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Group: "hypershift.openshift.io", Resource: "nodepools"}, "perf", nil)
	for _, tt := range []struct {
		name        string
		start, want int32
		firstError  error
		wantError   string
	}{
		{name: "When scaling from 2 to 10, it should read fresh status until all ten are available", start: 2, want: 10},
		{name: "When scaling from 10 to 2, it should read fresh status until only two are available", start: 10, want: 2},
		{name: "When an API read is temporarily unavailable, it should wait for the target replicas", start: 2, want: 10, firstError: apierrors.NewServiceUnavailable("temporarily unavailable")},
		{name: "When an API read is forbidden, it should report the error", start: 2, want: 10, firstError: forbidden, wantError: "forbidden"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			reads := 0
			client := fake.NewClientBuilder().WithScheme(hyperapi.Scheme).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(_ context.Context, _ crclient.WithWatch, _ crclient.ObjectKey, obj crclient.Object, _ ...crclient.GetOption) error {
					reads++
					if reads == 1 && tt.firstError != nil {
						return tt.firstError
					}
					np := obj.(*hyperv1.NodePool)
					np.Spec.Replicas = &tt.want
					np.Status.Conditions = []hyperv1.NodePoolCondition{{Type: hyperv1.NodePoolReadyConditionType, Status: corev1.ConditionTrue}}
					np.Status.Replicas = tt.start
					if reads >= 3 {
						np.Status.Replicas = tt.want
					}
					return nil
				},
			}).Build()
			err := WaitForNodePoolReplicas(t.Context(), client, crclient.ObjectKey{Name: "perf"}, tt.want, false, time.Second, time.Millisecond)
			if tt.wantError != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantError)))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(reads).To(Equal(3))
		})
	}
}
