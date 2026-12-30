//go:build e2ev2

package tests

import (
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/onsi/gomega"
)

func TestExpectAutoscalerArgs(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		want       []string
		absent     []string
		wantFailed bool
	}{
		{
			name: "When every wanted flag is rendered once and no absent flag is present, it should pass",
			args: []string{"--v=4", "--cores-total=2:100", "--expander=priority"},
			want: []string{"--v=4", "--cores-total=2:100"},
		},
		{
			name:       "When a wanted flag is missing, it should fail",
			args:       []string{"--v=4"},
			want:       []string{"--v=4", "--cores-total=2:100"},
			wantFailed: true,
		},
		{
			name:       "When a wanted flag is rendered with a different value, it should fail",
			args:       []string{"--v=6"},
			want:       []string{"--v=4"},
			wantFailed: true,
		},
		{
			name:       "When a wanted flag is rendered twice, it should fail",
			args:       []string{"--v=4", "--v=4"},
			want:       []string{"--v=4"},
			wantFailed: true,
		},
		{
			name:       "When an absent flag is rendered, it should fail",
			args:       []string{"--v=4", "--cores-total=2:100"},
			want:       []string{"--v=4"},
			absent:     []string{"--cores-total"},
			wantFailed: true,
		},
		{
			name:   "When an absent flag only shares a prefix with another flag name, it should still be matched by prefix",
			args:   []string{"--v=4", "--expander=priority"},
			want:   []string{"--v=4"},
			absent: []string{"--cores-total", "--memory-total"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			failed := false
			g := gomega.NewGomega(func(string, ...int) { failed = true })

			expectAutoscalerArgs(g, tt.args, tt.want, tt.absent)

			if failed != tt.wantFailed {
				t.Errorf("expectAutoscalerArgs(%v, %v, %v) failed = %v, want %v", tt.args, tt.want, tt.absent, failed, tt.wantFailed)
			}
		})
	}
}

func TestAutoscalingUsesGatedFields(t *testing.T) {
	tests := []struct {
		name string
		in   hyperv1.ClusterAutoscaling
		want bool
	}{
		{
			name: "When nothing is set, it should report no gated fields",
			in:   hyperv1.ClusterAutoscaling{},
			want: false,
		},
		{
			name: "When only ungated fields are set, it should report no gated fields",
			in: hyperv1.ClusterAutoscaling{
				Scaling:       hyperv1.ScaleUpAndScaleDown,
				MaxNodesTotal: ptr.To[int32](10),
				ScaleDown:     &hyperv1.ScaleDownConfig{DelayAfterDeleteSeconds: ptr.To[int32](60)},
			},
			want: false,
		},
		{
			name: "When a resource limit is set, it should report gated fields",
			in: hyperv1.ClusterAutoscaling{
				ResourceLimits: hyperv1.ResourceLimits{Cores: hyperv1.ResourceRange{Max: 10}},
			},
			want: true,
		},
		{
			name: "When a GPU limit is set, it should report gated fields",
			in: hyperv1.ClusterAutoscaling{
				ResourceLimits: hyperv1.ResourceLimits{GPUs: []hyperv1.GPULimit{{Type: "nvidia-tesla-t4"}}},
			},
			want: true,
		},
		{
			name: "When a scale up field is set, it should report gated fields",
			in: hyperv1.ClusterAutoscaling{
				ScaleUp: hyperv1.ScaleUpConfig{SimilarNodePoolsBalancing: hyperv1.SimilarNodePoolsBalancingDoNotBalance},
			},
			want: true,
		},
		{
			name: "When the log level is set, it should report gated fields",
			in:   hyperv1.ClusterAutoscaling{LogLevel: hyperv1.Debug},
			want: true,
		},
		{
			name: "When a gated scale down field is set, it should report gated fields",
			in: hyperv1.ClusterAutoscaling{
				ScaleDown: &hyperv1.ScaleDownConfig{NodeTerminationPolicy: hyperv1.NodeTerminationPolicyCordon},
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := autoscalingUsesGatedFields(tt.in); got != tt.want {
				t.Errorf("autoscalingUsesGatedFields() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFullyConfiguredAutoscalingSetsEveryGatedField(t *testing.T) {
	a := hyperv1.ClusterAutoscaling{}
	fullyConfiguredAutoscaling(&a)

	if !autoscalingUsesGatedFields(a) {
		t.Fatal("fullyConfiguredAutoscaling() should set gated fields")
	}
	if a.ScaleDown == nil || a.ScaleDown.NodeTerminationPolicy == "" || a.ScaleDown.NodesWithLocalStoragePolicy == "" ||
		a.ScaleDown.DaemonSetUtilization == "" {
		t.Errorf("fullyConfiguredAutoscaling() should set every scaleDown gated field, got %+v", a.ScaleDown)
	}
	if a.ScaleUp.NewPodScaleUpDelaySeconds == nil || a.ScaleUp.SimilarNodePoolsBalancing == "" {
		t.Errorf("fullyConfiguredAutoscaling() should set every scaleUp field, got %+v", a.ScaleUp)
	}
	if a.ResourceLimits.Cores == (hyperv1.ResourceRange{}) || a.ResourceLimits.Memory == (hyperv1.ResourceRange{}) ||
		len(a.ResourceLimits.GPUs) == 0 {
		t.Errorf("fullyConfiguredAutoscaling() should set cores, memory and GPU limits, got %+v", a.ResourceLimits)
	}
	if a.LogLevel == "" {
		t.Error("fullyConfiguredAutoscaling() should set the log level")
	}
	// The CEL rule rejects a positive resource minimum without a delayAfterDeleteSeconds of at least 60.
	if a.ScaleDown.DelayAfterDeleteSeconds == nil || *a.ScaleDown.DelayAfterDeleteSeconds < 60 {
		t.Errorf("fullyConfiguredAutoscaling() should satisfy the delayAfterDeleteSeconds >= 60 rule, got %v", a.ScaleDown.DelayAfterDeleteSeconds)
	}
}

func TestNodePoolToPin(t *testing.T) {
	fixed := func(name, cluster string, replicas int32) hyperv1.NodePool {
		return hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       hyperv1.NodePoolSpec{ClusterName: cluster, Replicas: ptr.To(replicas)},
		}
	}
	autoscaling := func(name, cluster string) hyperv1.NodePool {
		return hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: hyperv1.NodePoolSpec{
				ClusterName: cluster,
				AutoScaling: &hyperv1.NodePoolAutoScaling{Min: ptr.To[int32](1), Max: 3},
			},
		}
	}
	deleting := func(np hyperv1.NodePool) hyperv1.NodePool {
		np.DeletionTimestamp = ptr.To(metav1.Now())
		return np
	}

	tests := []struct {
		name                   string
		pools                  []hyperv1.NodePool
		wantPool               string
		wantAlreadyAutoscaling bool
	}{
		{
			name:     "When the cluster has a NodePool with fixed replicas, it should pick it",
			pools:    []hyperv1.NodePool{fixed("np-a", "hc", 2)},
			wantPool: "np-a",
		},
		{
			name:                   "When a NodePool of the cluster already autoscales, it should report that and pick nothing",
			pools:                  []hyperv1.NodePool{fixed("np-a", "hc", 2), autoscaling("np-b", "hc")},
			wantAlreadyAutoscaling: true,
		},
		{
			name:     "When only another cluster's NodePool autoscales, it should still pick this cluster's NodePool",
			pools:    []hyperv1.NodePool{autoscaling("other-np", "other"), fixed("np-a", "hc", 2)},
			wantPool: "np-a",
		},
		{
			name:     "When the first NodePool has zero replicas, it should pick the next one with replicas",
			pools:    []hyperv1.NodePool{fixed("np-a", "hc", 0), fixed("np-b", "hc", 1)},
			wantPool: "np-b",
		},
		{
			name:     "When a NodePool is being deleted, it should not pick it or count its autoscaling",
			pools:    []hyperv1.NodePool{deleting(autoscaling("np-a", "hc")), deleting(fixed("np-b", "hc", 2)), fixed("np-c", "hc", 1)},
			wantPool: "np-c",
		},
		{
			name:  "When no NodePool of the cluster has replicas, it should pick nothing",
			pools: []hyperv1.NodePool{fixed("np-a", "hc", 0), fixed("other-np", "other", 3)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pool, already := nodePoolToPin(tt.pools, "hc")
			if already != tt.wantAlreadyAutoscaling {
				t.Errorf("nodePoolToPin() alreadyAutoscaling = %v, want %v", already, tt.wantAlreadyAutoscaling)
			}
			got := ""
			if pool != nil {
				got = pool.Name
			}
			if got != tt.wantPool {
				t.Errorf("nodePoolToPin() pool = %q, want %q", got, tt.wantPool)
			}
		})
	}
}
