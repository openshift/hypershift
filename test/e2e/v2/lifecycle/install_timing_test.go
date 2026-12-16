//go:build e2ev2

/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	configv1 "github.com/openshift/api/config/v1"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"

	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestCollectAndWriteInstallTiming(t *testing.T) {
	t.Parallel()

	scheme := NewRolloutScheme()
	t0 := time.Date(2026, 12, 12, 6, 0, 0, 0, time.UTC)
	ts := func(d time.Duration) metav1.Time { return metav1.NewTime(t0.Add(d)) }
	tsPtr := func(d time.Duration) *metav1.Time {
		v := ts(d)
		return &v
	}

	t.Run("When cluster rollout completes, it should capture HC milestones, AWSEndpointService, ClusterOperators, VersionProgress, Machine, Ignition, guest Node, and NodePool milestones without leaking secrets", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()

		hc := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "public-test",
				Namespace:         "clusters",
				CreationTimestamp: ts(0),
			},
			Spec: hyperv1.HostedClusterSpec{
				Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
			},
			Status: hyperv1.HostedClusterStatus{
				KubeConfig: &corev1.LocalObjectReference{Name: "public-test-admin-kubeconfig"},
				Conditions: []metav1.Condition{
					{Type: string(hyperv1.HostedClusterAvailable), Status: metav1.ConditionTrue, LastTransitionTime: ts(90 * time.Second)},
					{Type: string(hyperv1.IgnitionEndpointAvailable), Status: metav1.ConditionTrue, LastTransitionTime: ts(75 * time.Second)},
					{Type: string(hyperv1.ClusterVersionAvailable), Status: metav1.ConditionTrue, LastTransitionTime: ts(8*time.Minute + 20*time.Second)},
				},
				Version: &hyperv1.ClusterVersionStatus{
					History: []configv1.UpdateHistory{
						{
							State:          configv1.CompletedUpdate,
							Version:        "5.2.0",
							CompletionTime: tsPtr(8*time.Minute + 20*time.Second),
						},
					},
				},
			},
		}

		replicas := int32(2)
		np := &hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{Name: "public-test-us-east-1a", Namespace: "clusters"},
			Spec:       hyperv1.NodePoolSpec{ClusterName: "public-test", Replicas: &replicas},
			Status: hyperv1.NodePoolStatus{
				Conditions: []hyperv1.NodePoolCondition{
					{Type: hyperv1.NodePoolReachedIgnitionEndpoint, Status: corev1.ConditionTrue, LastTransitionTime: ts(90 * time.Second)},
					{Type: hyperv1.NodePoolAllNodesHealthyConditionType, Status: corev1.ConditionTrue, LastTransitionTime: ts(5*time.Minute + 10*time.Second)},
					{Type: hyperv1.NodePoolReadyConditionType, Status: corev1.ConditionTrue, LastTransitionTime: ts(5*time.Minute + 12*time.Second)},
				},
			},
		}

		cpNS := "clusters-public-test"
		eps := &hyperv1.AWSEndpointService{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "private-router",
				Namespace:         cpNS,
				CreationTimestamp: ts(30 * time.Second),
			},
			Status: hyperv1.AWSEndpointServiceStatus{
				Conditions: []metav1.Condition{
					{Type: string(hyperv1.AWSEndpointServiceAvailable), Status: metav1.ConditionTrue, LastTransitionTime: ts(70 * time.Second)},
					{Type: string(hyperv1.AWSEndpointAvailable), Status: metav1.ConditionTrue, LastTransitionTime: ts(150 * time.Second)},
				},
			},
		}

		fastMachine := &capiv1.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "worker-a",
				Namespace:         cpNS,
				UID:               types.UID("uid-worker-a"),
				CreationTimestamp: ts(20 * time.Second),
			},
			Spec: capiv1.MachineSpec{
				InfrastructureRef: capiv1.ContractVersionedObjectReference{Kind: "AWSMachine", Name: "worker-a"},
			},
			Status: capiv1.MachineStatus{
				NodeRef: capiv1.MachineNodeReference{Name: "ip-10-0-0-1.ec2.internal"},
				Conditions: []metav1.Condition{
					{Type: string(capiv1.MachineInfrastructureReadyCondition), Status: metav1.ConditionTrue, LastTransitionTime: ts(35 * time.Second)},
					{Type: string(capiv1.MachineNodeReadyCondition), Status: metav1.ConditionTrue, LastTransitionTime: ts(4 * time.Minute)},
					{Type: string(capiv1.MachineNodeHealthyCondition), Status: metav1.ConditionTrue, LastTransitionTime: ts(4*time.Minute + 5*time.Second)},
				},
			},
		}
		slowMachine := &capiv1.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "worker-b",
				Namespace:         cpNS,
				UID:               types.UID("uid-worker-b"),
				CreationTimestamp: ts(22 * time.Second),
			},
			Spec: capiv1.MachineSpec{
				InfrastructureRef: capiv1.ContractVersionedObjectReference{Kind: "AWSMachine", Name: "worker-b"},
			},
			Status: capiv1.MachineStatus{
				NodeRef: capiv1.MachineNodeReference{Name: "ip-10-0-0-2.ec2.internal"},
				Conditions: []metav1.Condition{
					{Type: string(capiv1.MachineInfrastructureReadyCondition), Status: metav1.ConditionTrue, LastTransitionTime: ts(36 * time.Second)},
					{Type: string(capiv1.MachineNodeReadyCondition), Status: metav1.ConditionTrue, LastTransitionTime: ts(5 * time.Minute)},
					{Type: string(capiv1.MachineNodeHealthyCondition), Status: metav1.ConditionTrue, LastTransitionTime: ts(5*time.Minute + 10*time.Second)},
				},
			},
		}

		liveEvents := []crclient.Object{
			&corev1.Event{
				ObjectMeta:     metav1.ObjectMeta{Name: "ev-aws-a", Namespace: cpNS, UID: "ev-1"},
				InvolvedObject: corev1.ObjectReference{Kind: "AWSMachine", Name: "worker-a", UID: "aws-a"},
				Type:           corev1.EventTypeNormal,
				Reason:         "SuccessfulCreate",
				Message:        `Created new node instance with id "i-aaa"`,
				FirstTimestamp: ts(25 * time.Second),
				LastTimestamp:  ts(25 * time.Second),
				Count:          1,
			},
			&corev1.Event{
				ObjectMeta:     metav1.ObjectMeta{Name: "ev-aws-b", Namespace: cpNS, UID: "ev-2"},
				InvolvedObject: corev1.ObjectReference{Kind: "AWSMachine", Name: "worker-b", UID: "aws-b"},
				Type:           corev1.EventTypeNormal,
				Reason:         "SuccessfulCreate",
				Message:        `Created new node instance with id "i-bbb"`,
				FirstTimestamp: ts(28 * time.Second),
				LastTimestamp:  ts(28 * time.Second),
				Count:          1,
			},
			&corev1.Event{
				ObjectMeta:     metav1.ObjectMeta{Name: "ev-noderef-stale", Namespace: cpNS, UID: "ev-stale"},
				InvolvedObject: corev1.ObjectReference{Kind: "Machine", Name: "worker-b", UID: "uid-stale-other"},
				Type:           corev1.EventTypeNormal,
				Reason:         "SuccessfulSetNodeRef",
				FirstTimestamp: ts(40 * time.Second),
				LastTimestamp:  ts(40 * time.Second),
				Count:          1,
			},
			&corev1.Event{
				ObjectMeta:     metav1.ObjectMeta{Name: "ev-noderef-b", Namespace: cpNS, UID: "ev-3"},
				InvolvedObject: corev1.ObjectReference{Kind: "Machine", Name: "worker-b", UID: "uid-worker-b"},
				Type:           corev1.EventTypeNormal,
				Reason:         "SuccessfulSetNodeRef",
				FirstTimestamp: ts(3*time.Minute + 36*time.Second),
				LastTimestamp:  ts(3*time.Minute + 36*time.Second),
				Count:          1,
			},
			&corev1.Event{
				ObjectMeta:     metav1.ObjectMeta{Name: "ev-ignition-secret", Namespace: cpNS, UID: "ev-ig"},
				InvolvedObject: corev1.ObjectReference{Kind: "Secret", Name: "token-super-secret-name", UID: "uid-secret"},
				Type:           corev1.EventTypeNormal,
				Reason:         "GetPayload",
				Message:        "SENSITIVE-TOKEN-DATA-MUST-NOT-APPEAR",
				FirstTimestamp: ts(85 * time.Second),
				LastTimestamp:  ts(95 * time.Second),
				Count:          2,
			},
		}

		preCollected := []RecordedEvent{
			{
				UID:            "ev-pre-a",
				Kind:           "Machine",
				Name:           "worker-a",
				ObjectUID:      "uid-worker-a",
				Type:           corev1.EventTypeNormal,
				Reason:         "SuccessfulSetNodeRef",
				FirstTimestamp: ts(3 * time.Minute),
				LastTimestamp:  ts(3 * time.Minute),
				Count:          1,
			},
		}

		tracker := NewVersionProgressTracker()
		tracker.Record(&hyperv1.HostedCluster{
			Status: hyperv1.HostedClusterStatus{
				Conditions: []metav1.Condition{
					{Type: string(hyperv1.ClusterVersionProgressing), Status: metav1.ConditionTrue, Reason: "Working", Message: "Working towards 5.2.0: 80% complete", LastTransitionTime: ts(4 * time.Minute)},
				},
			},
		}, t0.Add(4*time.Minute))
		// Duplicate transition must be deduplicated.
		tracker.Record(&hyperv1.HostedCluster{
			Status: hyperv1.HostedClusterStatus{
				Conditions: []metav1.Condition{
					{Type: string(hyperv1.ClusterVersionProgressing), Status: metav1.ConditionTrue, Reason: "Working", Message: "Working towards 5.2.0: 80% complete", LastTransitionTime: ts(4 * time.Minute)},
				},
			},
		}, t0.Add(5*time.Minute))
		tracker.Record(hc, t0.Add(8*time.Minute+20*time.Second))

		mgmtObjs := append([]crclient.Object{hc, np, eps, fastMachine, slowMachine}, liveEvents...)
		mgmtCl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mgmtObjs...).Build()

		guestCl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			&corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "ip-10-0-0-1.ec2.internal", CreationTimestamp: ts(2*time.Minute + 50*time.Second)},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastTransitionTime: ts(3*time.Minute + 55*time.Second)},
					},
				},
			},
			&corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "ip-10-0-0-2.ec2.internal", CreationTimestamp: ts(3*time.Minute + 20*time.Second)},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastTransitionTime: ts(4*time.Minute + 55*time.Second)},
					},
				},
			},
			&configv1.ClusterOperator{
				ObjectMeta: metav1.ObjectMeta{Name: "dns"},
				Status: configv1.ClusterOperatorStatus{
					Conditions: []configv1.ClusterOperatorStatusCondition{
						{Type: configv1.OperatorAvailable, Status: configv1.ConditionTrue, LastTransitionTime: ts(5 * time.Minute)},
						{Type: configv1.OperatorProgressing, Status: configv1.ConditionFalse, LastTransitionTime: ts(5*time.Minute + 5*time.Second)},
						{Type: configv1.OperatorDegraded, Status: configv1.ConditionFalse},
					},
				},
			},
			&configv1.ClusterOperator{
				ObjectMeta: metav1.ObjectMeta{Name: "monitoring"},
				Status: configv1.ClusterOperatorStatus{
					Conditions: []configv1.ClusterOperatorStatusCondition{
						{Type: configv1.OperatorAvailable, Status: configv1.ConditionTrue, LastTransitionTime: ts(8 * time.Minute)},
						{Type: configv1.OperatorProgressing, Status: configv1.ConditionFalse, LastTransitionTime: ts(8*time.Minute + 15*time.Second)},
						{Type: configv1.OperatorDegraded, Status: configv1.ConditionFalse},
					},
				},
			},
			&configv1.ClusterOperator{
				ObjectMeta: metav1.ObjectMeta{Name: "ingress"},
				Status: configv1.ClusterOperatorStatus{
					Conditions: []configv1.ClusterOperatorStatusCondition{
						{Type: configv1.OperatorAvailable, Status: configv1.ConditionFalse, Message: "waiting on router"},
						{Type: configv1.OperatorProgressing, Status: configv1.ConditionTrue, Message: "reconciling"},
						{Type: configv1.OperatorDegraded, Status: configv1.ConditionFalse},
					},
				},
			},
		).Build()

		providerLogCalled := false
		err := CollectAndWriteInstallTiming(
			t.Context(),
			mgmtCl,
			func(_ context.Context, _ crclient.Client, _ *hyperv1.HostedCluster) (crclient.Client, error) {
				return guestCl, nil
			},
			func(_ context.Context, _, _ string) error {
				providerLogCalled = true
				return nil
			},
			dir,
			"public",
			hc,
			preCollected,
			tracker.Snapshot(),
		)
		if err != nil {
			t.Fatalf("CollectAndWriteInstallTiming failed: %v", err)
		}
		if providerLogCalled {
			t.Fatalf("expected provider logs not to be captured for fast public variant")
		}

		raw, err := os.ReadFile(filepath.Join(dir, "install-timing-public-test.json"))
		if err != nil {
			t.Fatal(err)
		}
		rawStr := string(raw)
		if strings.Contains(rawStr, "token-super-secret-name") || strings.Contains(rawStr, "SENSITIVE-TOKEN-DATA") {
			t.Fatalf("install timing artifact leaked secret details: %s", rawStr)
		}

		var got InstallTimingRecord
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}

		assertCollectedInstallTimingRecord(t, got, tsPtr)
	})
}

func assertCollectedInstallTimingRecord(t *testing.T, got InstallTimingRecord, tsPtr func(time.Duration) *metav1.Time) {
	t.Helper()
	assertClusterMilestones(t, got, tsPtr)
	assertWorkerMilestones(t, got)
}

func assertClusterMilestones(t *testing.T, got InstallTimingRecord, tsPtr func(time.Duration) *metav1.Time) {
	t.Helper()

	if got.DurationSeconds != 500 {
		t.Fatalf("durationSeconds = %v, want 500", got.DurationSeconds)
	}
	if got.AvailableAt == nil || !got.AvailableAt.Equal(tsPtr(90*time.Second)) {
		t.Fatalf("availableAt = %v, want %v", got.AvailableAt, tsPtr(90*time.Second))
	}
	if got.IgnitionEndpointAvailableAt == nil || !got.IgnitionEndpointAvailableAt.Equal(tsPtr(75*time.Second)) {
		t.Fatalf("ignitionEndpointAvailableAt = %v, want %v", got.IgnitionEndpointAvailableAt, tsPtr(75*time.Second))
	}
	if got.ClusterVersionAvailableAt == nil || !got.ClusterVersionAvailableAt.Equal(tsPtr(8*time.Minute+20*time.Second)) {
		t.Fatalf("clusterVersionAvailableAt = %v, want %v", got.ClusterVersionAvailableAt, tsPtr(8*time.Minute+20*time.Second))
	}
	if len(got.AWSEndpointServices) != 1 || got.AWSEndpointServices[0].CreatedToEndpointAvailableSeconds == nil || *got.AWSEndpointServices[0].CreatedToEndpointAvailableSeconds != 120 {
		t.Fatalf("unexpected awsEndpointServices: %+v", got.AWSEndpointServices)
	}
	if len(got.VersionProgress) != 2 {
		t.Fatalf("expected 2 deduplicated versionProgress entries, got %+v", got.VersionProgress)
	}
	if len(got.ClusterOperators) != 3 {
		t.Fatalf("expected 3 clusterOperators, got %+v", got.ClusterOperators)
	}
	// Unready operator first, then latest-settled ready operator (monitoring before dns).
	if got.ClusterOperators[0].Name != "ingress" || got.ClusterOperators[1].Name != "monitoring" || got.ClusterOperators[2].Name != "dns" {
		t.Fatalf("unexpected clusterOperator ordering: %+v", got.ClusterOperators)
	}
	if len(got.UnreadyClusterOperators) != 1 || got.UnreadyClusterOperators[0].Name != "ingress" {
		t.Fatalf("unexpected unreadyClusterOperators: %+v", got.UnreadyClusterOperators)
	}
}

func assertWorkerMilestones(t *testing.T, got InstallTimingRecord) {
	t.Helper()

	if len(got.NodePools) != 1 || got.NodePools[0].AllNodesHealthyAt == nil || got.NodePools[0].ReachedIgnitionEndpointAt == nil {
		t.Fatalf("unexpected nodePools: %+v", got.NodePools)
	}
	if got.IgnitionDelivery == nil || got.IgnitionDelivery.PayloadCount != 2 {
		t.Fatalf("unexpected ignitionDelivery: %+v", got.IgnitionDelivery)
	}
	if got.SlowestInitialWorker == nil || got.SlowestInitialWorker.Name != "worker-b" {
		t.Fatalf("slowestInitialWorker = %+v, want worker-b", got.SlowestInitialWorker)
	}
	if got.SlowestInitialWorker.InfraReadyToNodeRefSeconds == nil || *got.SlowestInitialWorker.InfraReadyToNodeRefSeconds != 180 {
		t.Fatalf("worker-b infraReadyToNodeRefSeconds = %v, want 180", got.SlowestInitialWorker.InfraReadyToNodeRefSeconds)
	}
	if got.SlowestInitialWorker.GuestNodeToNodeRefSeconds == nil || *got.SlowestInitialWorker.GuestNodeToNodeRefSeconds != 16 {
		t.Fatalf("worker-b guestNodeToNodeRefSeconds = %v, want 16", got.SlowestInitialWorker.GuestNodeToNodeRefSeconds)
	}
	if len(got.Machines) != 2 || got.Machines[0].InfraReadyToNodeRefSeconds == nil || *got.Machines[0].InfraReadyToNodeRefSeconds != 145 {
		t.Fatalf("worker-a pre-collected NodeRef event not retained: %+v", got.Machines)
	}
}

func TestCollectAndWriteInstallTimingProviderLogs(t *testing.T) {
	t.Parallel()

	scheme := NewRolloutScheme()
	t0 := time.Date(2026, 12, 12, 6, 0, 0, 0, time.UTC)
	ts := func(d time.Duration) metav1.Time { return metav1.NewTime(t0.Add(d)) }
	tsPtr := func(d time.Duration) *metav1.Time {
		v := ts(d)
		return &v
	}

	t.Run("When variant is karpenter-upgrade or instance creation is slow, it should capture capi-provider logs", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name             string
			variant          string
			instanceCreateAt time.Duration
			wantCapture      bool
		}{
			{name: "karpenter-upgrade always captures provider logs", variant: "karpenter-upgrade", instanceCreateAt: 25 * time.Second, wantCapture: true},
			{name: "slow instance creation captures provider logs", variant: "public", instanceCreateAt: 95 * time.Second, wantCapture: true},
			{name: "fast normal variant skips provider logs", variant: "public", instanceCreateAt: 25 * time.Second, wantCapture: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				hc := &hyperv1.HostedCluster{
					ObjectMeta: metav1.ObjectMeta{Name: "hc-test", Namespace: "clusters", CreationTimestamp: ts(0)},
					Status: hyperv1.HostedClusterStatus{
						Version: &hyperv1.ClusterVersionStatus{
							History: []configv1.UpdateHistory{
								{State: configv1.CompletedUpdate, Version: "5.1.0", CompletionTime: tsPtr(10 * time.Minute)},
							},
						},
					},
				}
				m := &capiv1.Machine{
					ObjectMeta: metav1.ObjectMeta{Name: "m-1", Namespace: "clusters-hc-test", UID: "uid-m1", CreationTimestamp: ts(20 * time.Second)},
					Spec:       capiv1.MachineSpec{InfrastructureRef: capiv1.ContractVersionedObjectReference{Kind: "AWSMachine", Name: "m-1"}},
				}
				ev := &corev1.Event{
					ObjectMeta:     metav1.ObjectMeta{Name: "ev-1", Namespace: "clusters-hc-test", UID: "ev-uid-1"},
					InvolvedObject: corev1.ObjectReference{Kind: "AWSMachine", Name: "m-1"},
					Type:           corev1.EventTypeNormal,
					Reason:         "SuccessfulCreate",
					FirstTimestamp: ts(tc.instanceCreateAt),
					LastTimestamp:  ts(tc.instanceCreateAt),
				}
				cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hc, m, ev).Build()
				captured := false
				err := CollectAndWriteInstallTiming(t.Context(), cl, nil, func(_ context.Context, _, destPath string) error {
					captured = true
					return os.WriteFile(destPath, []byte("provider logs"), 0600)
				}, dir, tc.variant, hc, nil, nil)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if captured != tc.wantCapture {
					t.Fatalf("provider logs captured = %t, want %t", captured, tc.wantCapture)
				}
			})
		}
	})
}

func TestGuestLokiPrereqsReady(t *testing.T) {
	t.Parallel()
	scheme := NewRolloutScheme()

	for _, tc := range []struct {
		name string
		objs []crclient.Object
		want bool
	}{
		{
			name: "When namespace and CRD are missing, it should return false",
			want: false,
		},
		{
			name: "When namespace exists but ServiceMonitor CRD is absent, it should return false",
			objs: []crclient.Object{&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: lokiMonitoringNamespace}}},
			want: false,
		},
		{
			name: "When ServiceMonitor CRD is not yet Established, it should return false",
			objs: []crclient.Object{
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: lokiMonitoringNamespace}},
				&apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: lokiServiceMonitorCRD}},
			},
			want: false,
		},
		{
			name: "When namespace and Established ServiceMonitor CRD exist, it should return true",
			objs: []crclient.Object{
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: lokiMonitoringNamespace}},
				&apiextensionsv1.CustomResourceDefinition{
					ObjectMeta: metav1.ObjectMeta{Name: lokiServiceMonitorCRD},
					Status: apiextensionsv1.CustomResourceDefinitionStatus{
						Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{
							{Type: apiextensionsv1.Established, Status: apiextensionsv1.ConditionTrue},
						},
					},
				},
			},
			want: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			guestCl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tc.objs...).Build()
			if got := GuestLokiPrereqsReady(t.Context(), guestCl); got != tc.want {
				t.Fatalf("GuestLokiPrereqsReady = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestWaitForSingleClusterVersionRollout(t *testing.T) {
	t.Parallel()
	scheme := NewRolloutScheme()
	created := metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	done := metav1.NewTime(created.Add(8 * time.Minute))
	hc := &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "upgrade-1", Namespace: "clusters", CreationTimestamp: created},
		Status: hyperv1.HostedClusterStatus{
			Conditions: []metav1.Condition{
				{Type: string(hyperv1.ClusterVersionAvailable), Status: metav1.ConditionTrue, LastTransitionTime: done},
			},
			Version: &hyperv1.ClusterVersionStatus{
				History: []configv1.UpdateHistory{{State: configv1.CompletedUpdate, Version: "5.1.0", CompletionTime: &done}},
			},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hc).WithInterceptorFuncs(interceptor.Funcs{
		Watch: func(ctx context.Context, c crclient.WithWatch, obj crclient.ObjectList, opts ...crclient.ListOption) (watch.Interface, error) {
			if raw := (&crclient.ListOptions{}).ApplyOptions(opts).Raw; raw != nil && raw.SendInitialEvents != nil && *raw.SendInitialEvents {
				return nil, errors.New("streaming lists are unsupported")
			}
			return c.Watch(ctx, obj, opts...)
		},
	}).Build()

	dir := t.TempDir()
	err := WaitForSingleClusterVersionRollout(t.Context(), cl, RolloutWaitOptions{
		Namespace:   "clusters",
		Name:        "upgrade-1",
		Variant:     "upgrade",
		ArtifactDir: dir,
		WaitTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("WaitForSingleClusterVersionRollout failed: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "install-timing-upgrade-1.json"))
	if err != nil {
		t.Fatalf("expected install-timing artifact: %v", err)
	}
	var got InstallTimingRecord
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.VersionProgress) != 1 || got.VersionProgress[0].Type != string(hyperv1.ClusterVersionAvailable) {
		t.Fatalf("expected versionProgress recorded during rollout watch, got %+v", got.VersionProgress)
	}

	t.Run("When rollout times out, it should still write a partial timing record with unready ClusterOperators", func(t *testing.T) {
		t.Parallel()
		incompleteHC := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "slow-1", Namespace: "clusters", CreationTimestamp: created},
			Status: hyperv1.HostedClusterStatus{
				KubeConfig: &corev1.LocalObjectReference{Name: "slow-1-admin-kubeconfig"},
				Conditions: []metav1.Condition{
					{Type: string(hyperv1.ClusterVersionProgressing), Status: metav1.ConditionTrue, Reason: "Working", Message: "waiting on monitoring"},
				},
				Version: &hyperv1.ClusterVersionStatus{
					History: []configv1.UpdateHistory{{State: configv1.PartialUpdate, Version: "5.2.0"}},
				},
			},
		}
		timeoutCl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(incompleteHC).WithInterceptorFuncs(interceptor.Funcs{
			Watch: func(ctx context.Context, c crclient.WithWatch, obj crclient.ObjectList, opts ...crclient.ListOption) (watch.Interface, error) {
				if raw := (&crclient.ListOptions{}).ApplyOptions(opts).Raw; raw != nil && raw.SendInitialEvents != nil && *raw.SendInitialEvents {
					return nil, errors.New("streaming lists are unsupported")
				}
				return c.Watch(ctx, obj, opts...)
			},
		}).Build()
		guestCl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			&configv1.ClusterOperator{
				ObjectMeta: metav1.ObjectMeta{Name: "monitoring"},
				Status: configv1.ClusterOperatorStatus{
					Conditions: []configv1.ClusterOperatorStatusCondition{
						{Type: configv1.OperatorAvailable, Status: configv1.ConditionFalse, Message: "still rolling out"},
					},
				},
			},
		).Build()

		timeoutDir := t.TempDir()
		err := WaitForSingleClusterVersionRollout(t.Context(), timeoutCl, RolloutWaitOptions{
			Namespace:   "clusters",
			Name:        "slow-1",
			Variant:     "public",
			ArtifactDir: timeoutDir,
			WaitTimeout: 100 * time.Millisecond,
			GuestClientFn: func(_ context.Context, _ crclient.Client, _ *hyperv1.HostedCluster) (crclient.Client, error) {
				return guestCl, nil
			},
		})
		if err == nil {
			t.Fatal("expected timeout error from WaitForSingleClusterVersionRollout")
		}
		rawTimeout, readErr := os.ReadFile(filepath.Join(timeoutDir, "install-timing-slow-1.json"))
		if readErr != nil {
			t.Fatalf("expected timeout install-timing artifact: %v", readErr)
		}
		var timeoutRec InstallTimingRecord
		if err := json.Unmarshal(rawTimeout, &timeoutRec); err != nil {
			t.Fatal(err)
		}
		if !timeoutRec.TimedOut {
			t.Fatalf("expected timedOut=true, got %+v", timeoutRec)
		}
		if len(timeoutRec.UnreadyClusterOperators) != 1 || timeoutRec.UnreadyClusterOperators[0].Name != "monitoring" {
			t.Fatalf("expected unready monitoring operator on timeout, got %+v", timeoutRec.UnreadyClusterOperators)
		}
	})
}
