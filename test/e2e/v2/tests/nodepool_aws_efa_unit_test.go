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

package tests

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	hyperapi "github.com/openshift/hypershift/support/api"

	configv1 "github.com/openshift/api/config/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/blang/semver"
	"github.com/onsi/gomega"
)

func TestEfaDesiredProviderVersion(t *testing.T) {
	const target = "quay.io/openshift-release-dev/ocp-release:4.19.12-x86_64"
	const version = "4.19.12"
	for _, tc := range []struct {
		name                    string
		hcpImage                string
		statusGen, componentGen int64
		complete                bool
		want                    string
	}{
		{"When the control plane observed a tagged target, it should use the version resolved by that generation", target, 2, 1, false, version},
		{"When the target has not propagated, it should not trust stale status", "old-image", 2, 2, true, ""},
		{"When an older control plane lacks version status, it should use a provider rolled out for the current generation", target, 0, 2, true, version},
		{"When old provider status predates the target, it should not use its version for the target", target, 0, 1, true, ""},
		{"When the provider is rolling and the desired version is unknown, it should not guess", target, 0, 2, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hcp := &hyperv1.HostedControlPlane{}
			hcp.Generation = 2
			hcp.Spec.ReleaseImage = "guest"
			hcp.Spec.ControlPlaneReleaseImage = ptr.To(tc.hcpImage)
			hcp.Status.ControlPlaneVersion.ObservedGeneration = tc.statusGen
			hcp.Status.ControlPlaneVersion.Desired = configv1.Release{Image: "resolved-digest", Version: version}
			cpc := &hyperv1.ControlPlaneComponent{}
			cpc.Status.Version = version
			cpc.Status.ObservedGeneration = tc.componentGen
			if tc.complete {
				cpc.Status.Conditions = []metav1.Condition{{Type: string(hyperv1.ControlPlaneComponentRolloutComplete), Status: metav1.ConditionTrue}}
			}
			if got := efaDesiredProviderVersion(target, hcp, cpc); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEfaProviderSkipReason(t *testing.T) {
	const old = "4.18.9"
	const current = "4.19.0-rc.1"
	completed := func(version string) hyperv1.ControlPlaneUpdateHistory {
		return hyperv1.ControlPlaneUpdateHistory{State: configv1.CompletedUpdate, Version: version}
	}
	partial := func(version string) hyperv1.ControlPlaneUpdateHistory {
		return hyperv1.ControlPlaneUpdateHistory{State: configv1.PartialUpdate, Version: version}
	}
	for _, tc := range []struct {
		name, provider, desired string
		history                 []hyperv1.ControlPlaneUpdateHistory
		skip, wantErr           bool
	}{
		{"When the observed and desired providers support EFA, it should allow a compatible upgrade", current, "4.20.0", []hyperv1.ControlPlaneUpdateHistory{partial("4.20.0"), completed(current), completed(old)}, false, false},
		{"When the target is below the floor, it should skip before provisioning", current, old, nil, true, false},
		{"When the last provider is below the floor, it should skip an upgrade to a supported target", old, current, nil, true, false},
		{"When an abandoned control plane attempt used an older release, it should not skip a compatible observed provider", current, current, []hyperv1.ControlPlaneUpdateHistory{partial(current), partial(old), completed(current)}, false, false},
		{"When only completed control plane history confirms the provider, it should use that history", "", current, []hyperv1.ControlPlaneUpdateHistory{completed(current)}, false, false},
		{"When there is no observed provider, it should not run based only on intent", "", current, []hyperv1.ControlPlaneUpdateHistory{partial(current)}, true, false},
		{"When the only completed update lacks a version, it should report invalid provider evidence", "", current, []hyperv1.ControlPlaneUpdateHistory{completed("")}, false, true},
		{"When the observed version is malformed, it should surface the error", "invalid", current, nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason, err := efaProviderSkipReason(tc.provider, tc.history, semver.MustParse(tc.desired), semver.MustParse("4.19.0"))
			if (err != nil) != tc.wantErr || (reason != "") != tc.skip {
				t.Fatalf("reason %q, error %v", reason, err)
			}
		})
	}
}

func TestBuildEFANodePool(t *testing.T) {
	for _, tc := range []struct {
		name      string
		placement *hyperv1.PlacementOptions
	}{
		{"When the source has no placement, it should leave placement unset", nil},
		{"When the source uses Spot, it should use on-demand capacity and preserve cluster networking", &hyperv1.PlacementOptions{MarketType: hyperv1.MarketTypeSpot, Spot: hyperv1.SpotOptions{MaxPrice: "0.50"}}},
		{"When the source targets a capacity block on dedicated instances, it should discard the reservation but preserve tenancy", &hyperv1.PlacementOptions{Tenancy: "dedicated", MarketType: hyperv1.MarketTypeCapacityBlock, CapacityReservation: &hyperv1.CapacityReservationOptions{}}},
		{"When the source requires a dedicated host, it should preserve host tenancy", &hyperv1.PlacementOptions{Tenancy: "host", MarketType: hyperv1.MarketTypeOnDemand}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &hyperv1.NodePool{}
			source.Spec.ClusterName = "hc"
			source.Spec.Arch = hyperv1.ArchitectureARM64
			source.Spec.Platform.AWS = &hyperv1.AWSNodePoolPlatform{Placement: tc.placement, Subnet: hyperv1.AWSResourceReference{ID: ptr.To("subnet-cluster")}, SecurityGroups: []hyperv1.AWSResourceReference{{ID: ptr.To("sg-worker")}}, AMI: "ami-arm"}
			original := source.DeepCopy()
			np := buildEFANodePool(source, "payload", "c5n.9xlarge", hyperv1.ArchitectureAMD64, "sg-efa")
			platform := np.Spec.Platform.AWS
			g := gomega.NewWithT(t)
			g.Expect(source).To(gomega.Equal(original))
			g.Expect(platform.Subnet).To(gomega.Equal(original.Spec.Platform.AWS.Subnet))
			g.Expect(platform.SecurityGroups).To(gomega.Equal([]hyperv1.AWSResourceReference{{ID: ptr.To("sg-worker")}, {ID: ptr.To("sg-efa")}}))
			if tc.placement == nil {
				g.Expect(platform.Placement).To(gomega.BeNil())
			} else {
				g.Expect(platform.Placement).To(gomega.Equal(&hyperv1.PlacementOptions{Tenancy: tc.placement.Tenancy}))
				platform.Placement.Tenancy = "default"
				g.Expect(source).To(gomega.Equal(original), "the disposable pool must not share its source's placement")
			}
			g.Expect(platform.AMI).To(gomega.BeEmpty(), "do not reuse the old architecture's AMI")
			g.Expect(platform.NetworkInterfaceType).To(gomega.Equal(hyperv1.AWSNetworkInterfaceTypeEFA))
			g.Expect(platform.InstanceType).To(gomega.Equal("c5n.9xlarge"))
			g.Expect(ptr.Deref(np.Spec.Replicas, 0)).To(gomega.Equal(int32(2)))
		})
	}
}

func TestDeleteEFANodePool(t *testing.T) {
	const runID = "this-run"
	intended := &hyperv1.NodePool{ObjectMeta: metav1.ObjectMeta{Namespace: "clusters", Name: "hc-efa-abcde", Labels: map[string]string{efaOwnerTag: runID}}}
	resource := hyperv1.GroupVersion.WithResource("nodepools").GroupResource()
	for _, tc := range []struct {
		name             string
		createErr        error
		created, current types.UID
		owner            string
		wantDelete       bool
	}{
		{"When the create succeeds, it should delete by the returned UID", nil, "owned", "owned", runID, true},
		{"When create returns AlreadyExists, it should never adopt the existing pool", apierrors.NewAlreadyExists(resource, intended.Name), "", "existing", runID, false},
		{"When a lost create response leaves a foreign pool at the same name, it should leave it alone", context.DeadlineExceeded, "", "foreign", "another-run", false},
		{"When a lost create response leaves an owned pool, it should recover and delete its UID", context.DeadlineExceeded, "", "owned", runID, true},
		{"When the owned UID has been replaced, it should not delete the replacement even if its label matches", nil, "old", "new", runID, false},
		{"When no pool exists after a lost response, it should treat NotFound as success", context.DeadlineExceeded, "", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				np := intended.DeepCopy()
				np.UID = tc.created
				builder := fake.NewClientBuilder().WithScheme(hyperapi.Scheme)
				if tc.current != "" {
					current := np.DeepCopy()
					current.UID, current.Labels[efaOwnerTag] = tc.current, tc.owner
					builder.WithObjects(current)
				}
				deleted := false
				client := builder.WithInterceptorFuncs(interceptor.Funcs{Delete: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.DeleteOption) error {
					pre := (&crclient.DeleteOptions{}).ApplyOptions(opts).Preconditions
					if pre == nil || pre.UID == nil || *pre.UID != tc.current {
						t.Fatal("delete did not precondition on the observed UID")
					}
					deleted = true
					return c.Delete(ctx, obj, opts...)
				}}).Build()
				deleteEFANodePool(gomega.NewWithT(t), t.Context(), client, np, runID, tc.createErr)
				if deleted != tc.wantDelete {
					t.Fatalf("deleted = %t, want %t", deleted, tc.wantDelete)
				}
			})
		})
	}
	for _, operation := range []string{"get", "delete"} {
		t.Run("When "+operation+" fails during cleanup, it should report the API error", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				np := intended.DeepCopy()
				np.UID = "owned"
				denied := apierrors.NewForbidden(resource, np.Name, errors.New("access denied during "+operation))
				funcs := interceptor.Funcs{}
				if operation == "get" {
					funcs.Get = func(context.Context, crclient.WithWatch, crclient.ObjectKey, crclient.Object, ...crclient.GetOption) error {
						return denied
					}
				} else {
					funcs.Delete = func(context.Context, crclient.WithWatch, crclient.Object, ...crclient.DeleteOption) error {
						return denied
					}
				}
				client := fake.NewClientBuilder().WithScheme(hyperapi.Scheme).WithObjects(np).WithInterceptorFuncs(funcs).Build()
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				var failure string
				g := gomega.NewGomega(func(msg string, _ ...int) { failure = msg })
				deleteEFANodePool(g, ctx, client, np, runID, nil)
				if !strings.Contains(failure, denied.Error()) {
					t.Fatalf("cleanup lost the %s error: %s", operation, failure)
				}
			})
		})
	}
}

func TestDeleteEFAWorkloadObject(t *testing.T) {
	t.Run("When cleanup runs twice, it should delete only the named pod in the test namespace", func(t *testing.T) {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: efaClientPodName, Namespace: "efa-run"}}
		other := pod.DeepCopy()
		other.Namespace = "another-run"
		client := fake.NewClientBuilder().WithObjects(pod, other).Build()
		for range 2 {
			deleteEFAWorkloadObject(gomega.NewWithT(t), t.Context(), client, pod.DeepCopy())
		}
		if err := client.Get(t.Context(), crclient.ObjectKeyFromObject(pod), &corev1.Pod{}); !apierrors.IsNotFound(err) {
			t.Fatalf("expected deleted pod: %v", err)
		}
		if err := client.Get(t.Context(), crclient.ObjectKeyFromObject(other), &corev1.Pod{}); err != nil {
			t.Fatal(err)
		}
	})
}
