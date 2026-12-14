package ingress

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/netutil"

	routev1 "github.com/openshift/api/route/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

// When a Route's spec.host changes while the router canonical hostname stays
// the same, the status writer must rewrite the admitted status.ingress[].host
// to the new spec.host: external-dns's openshift-route source publishes the
// admitted status host, so a stale host would keep publishing the previous
// (possibly customer-owned) hostname indefinitely after a console hostname
// revert.
func TestReconcileRouteStatus_WhenSpecHostChangesWithUnchangedCanonicalHostname_ItShouldAdmitTheNewHost(t *testing.T) {
	const canonicalHost = "router-default.apps.example.com"

	admittedAt := func(host string) *routev1.Route {
		route := &routev1.Route{}
		route.Spec.Host = host
		route.Status.Ingress = []routev1.RouteIngress{{
			Host:                    host,
			RouterName:              "router",
			RouterCanonicalHostname: canonicalHost,
			Conditions: []routev1.RouteIngressCondition{{
				Type:   routev1.RouteAdmitted,
				Status: corev1.ConditionTrue,
			}},
		}}
		return route
	}

	t.Run("When spec.host changes with an unchanged canonical hostname it should rewrite the admitted status host", func(t *testing.T) {
		g := NewGomegaWithT(t)

		// Given a Route admitted at the old (customer) hostname
		route := admittedAt("old-customer.example.com")

		// And a spec.host change with the canonical hostname unchanged
		route.Spec.Host = "reverted-console.example.com"

		// When reconciling the route status
		ReconcileRouteStatus(route, canonicalHost, "router-internal.example.com")

		// Then the admitted status host must converge to the new spec.host
		g.Expect(route.Status.Ingress).To(HaveLen(1))
		g.Expect(route.Status.Ingress[0].Host).To(Equal("reverted-console.example.com"))
		g.Expect(route.Status.Ingress[0].RouterCanonicalHostname).To(Equal(canonicalHost))
		g.Expect(route.Status.Ingress[0].Conditions).To(HaveLen(1))
		g.Expect(route.Status.Ingress[0].Conditions[0].Type).To(Equal(routev1.RouteAdmitted))
		g.Expect(route.Status.Ingress[0].Conditions[0].Status).To(Equal(corev1.ConditionTrue))

		// And a second reconcile with no further host change is stable
		before := route.DeepCopy()
		ReconcileRouteStatus(route, canonicalHost, "router-internal.example.com")
		g.Expect(route.Status.Ingress).To(Equal(before.Status.Ingress))
	})

	t.Run("When neither the spec.host nor the canonical hostname changed it should leave the status untouched", func(t *testing.T) {
		g := NewGomegaWithT(t)

		route := admittedAt("console.example.com")

		ReconcileRouteStatus(route, canonicalHost, "router-internal.example.com")

		g.Expect(route.Status.Ingress).To(HaveLen(1))
		g.Expect(route.Status.Ingress[0].Host).To(Equal("console.example.com"))
	})

	t.Run("When the router canonical hostname is not yet known it should not overwrite a previously admitted status", func(t *testing.T) {
		g := NewGomegaWithT(t)

		route := admittedAt("console.example.com")

		ReconcileRouteStatus(route, "", "")

		g.Expect(route.Status.Ingress).To(HaveLen(1))
		g.Expect(route.Status.Ingress[0].Host).To(Equal("console.example.com"))
	})
}

// When HCP has AWSLoadBalancerSubnetsAnnotation it should NOT set Service subnets annotation.
// When HCP has AWSLoadBalancerTargetNodesAnnotation it should set Service target node labels annotation.
func TestReconcileRouterServiceAnnotations(t *testing.T) {
	// Given a HostedControlPlane on AWS with annotations set
	hcp := &hyperv1.HostedControlPlane{}
	hcp.Spec.Platform.Type = hyperv1.AWSPlatform
	targetNodesLabel := "osd-fleet-manager.openshift.io/paired-nodes=serving-123"
	hcp.Annotations = map[string]string{
		hyperv1.AWSLoadBalancerSubnetsAnnotation:     "subnet-123,subnet-456",
		hyperv1.AWSLoadBalancerTargetNodesAnnotation: targetNodesLabel,
	}

	// And an empty Service to reconcile
	svc := &corev1.Service{}

	// When reconciling the router service
	if err := ReconcileRouterService(svc, true /* internal */, true /* cross-zone */, hcp); err != nil {
		t.Fatalf("ReconcileRouterService returned error: %v", err)
	}

	// Then the AWS subnets annotation must NOT be set on the Service
	const subnetsKey = "service.beta.kubernetes.io/aws-load-balancer-subnets"
	if svc.Annotations != nil {
		if _, exists := svc.Annotations[subnetsKey]; exists {
			t.Fatalf("expected %q annotation to be absent, but it was set to %q", subnetsKey, svc.Annotations[subnetsKey])
		}
	}

	// And the Service should still be configured as an internal NLB on AWS
	if got := svc.Annotations["service.beta.kubernetes.io/aws-load-balancer-type"]; got != "nlb" {
		t.Fatalf("expected NLB annotation to be 'nlb', got %q", got)
	}
	if got := svc.Annotations["service.beta.kubernetes.io/aws-load-balancer-internal"]; got != "true" {
		t.Fatalf("expected internal LB annotation to be 'true', got %q", got)
	}
	if got := svc.Annotations["service.beta.kubernetes.io/aws-load-balancer-cross-zone-load-balancing-enabled"]; got != "true" {
		t.Fatalf("expected cross-zone load balancing annotation to be 'true', got %q", got)
	}
	if got := svc.Annotations["service.beta.kubernetes.io/aws-load-balancer-attributes"]; got != "load_balancing.cross_zone.enabled=true" {
		t.Fatalf("expected load balancer attributes annotation, got %q", got)
	}
	if got := svc.Annotations["service.beta.kubernetes.io/aws-load-balancer-target-node-labels"]; got != targetNodesLabel {
		t.Fatalf("expected target node labels annotation to be '%s', got %q", targetNodesLabel, got)
	}
}

// When reconciling an external (non-internal) AWS router service
// it should set aws-load-balancer-scheme to internet-facing.
func TestReconcileRouterService_WhenExternalAWS_ItShouldSetInternetFacingScheme(t *testing.T) {
	g := NewGomegaWithT(t)

	hcp := &hyperv1.HostedControlPlane{}
	hcp.Spec.Platform.Type = hyperv1.AWSPlatform

	svc := &corev1.Service{}

	err := ReconcileRouterService(svc, false /* internal */, true /* cross-zone */, hcp)
	g.Expect(err).ToNot(HaveOccurred())

	g.Expect(svc.Annotations).To(HaveKeyWithValue(
		"service.beta.kubernetes.io/aws-load-balancer-scheme", "internet-facing"))
	g.Expect(svc.Annotations).ToNot(HaveKey(
		"service.beta.kubernetes.io/aws-load-balancer-internal"))
}

func TestReconcileRouterService_WhenSwitchingMode_ItShouldRemoveConflictingAnnotation(t *testing.T) {
	tests := []struct {
		name         string
		internal     bool
		preExisting  map[string]string
		expectKey    string
		expectValue  string
		expectAbsent string
	}{
		{
			name:         "When switching from internal to external it should remove the internal annotation",
			internal:     false,
			preExisting:  map[string]string{"service.beta.kubernetes.io/aws-load-balancer-internal": "true"},
			expectKey:    "service.beta.kubernetes.io/aws-load-balancer-scheme",
			expectValue:  "internet-facing",
			expectAbsent: "service.beta.kubernetes.io/aws-load-balancer-internal",
		},
		{
			name:         "When switching from external to internal it should remove the scheme annotation",
			internal:     true,
			preExisting:  map[string]string{"service.beta.kubernetes.io/aws-load-balancer-scheme": "internet-facing"},
			expectKey:    "service.beta.kubernetes.io/aws-load-balancer-internal",
			expectValue:  "true",
			expectAbsent: "service.beta.kubernetes.io/aws-load-balancer-scheme",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			hcp := &hyperv1.HostedControlPlane{}
			hcp.Spec.Platform.Type = hyperv1.AWSPlatform

			svc := &corev1.Service{}
			svc.Annotations = tt.preExisting

			err := ReconcileRouterService(svc, tt.internal, true /* cross-zone */, hcp)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(svc.Annotations).To(HaveKeyWithValue(tt.expectKey, tt.expectValue))
			g.Expect(svc.Annotations).ToNot(HaveKey(tt.expectAbsent))
		})
	}
}

// Test that LoadBalancerSourceRanges is applied for external router services with allowedCIDRBlocks
func TestReconcileRouterService_AppliesLoadBalancerSourceRanges(t *testing.T) {
	// Test case 1: External router service should have LoadBalancerSourceRanges set
	t.Run("external router service sets LoadBalancerSourceRanges", func(t *testing.T) {
		// Given a HostedControlPlane on AWS with allowedCIDRBlocks
		hcp := &hyperv1.HostedControlPlane{}
		hcp.Spec.Platform.Type = hyperv1.AWSPlatform
		hcp.Spec.Networking.APIServer = &hyperv1.APIServerNetworking{
			AllowedCIDRBlocks: []hyperv1.CIDRBlock{"10.0.0.0/8", "192.168.1.0/24"},
		}

		svc := &corev1.Service{}

		// When reconciling an external router service
		if err := ReconcileRouterService(svc, false /* internal */, true /* cross-zone */, hcp); err != nil {
			t.Fatalf("ReconcileRouterService returned error: %v", err)
		}

		// Then LoadBalancerSourceRanges should be set to match AllowedCIDRBlocks
		expectedCIDRs := sets.New(netutil.AllowedCIDRBlocks(hcp)...)
		actualCIDRs := sets.New(svc.Spec.LoadBalancerSourceRanges...)

		if !expectedCIDRs.Equal(actualCIDRs) {
			t.Fatalf("expected LoadBalancerSourceRanges to be %v, got %v", expectedCIDRs.UnsortedList(), actualCIDRs.UnsortedList())
		}
	})

	// Test case 2: Internal router service should NOT have LoadBalancerSourceRanges set
	t.Run("internal router service does not set LoadBalancerSourceRanges", func(t *testing.T) {
		// Given a HostedControlPlane on AWS with allowedCIDRBlocks
		hcp := &hyperv1.HostedControlPlane{}
		hcp.Spec.Platform.Type = hyperv1.AWSPlatform
		hcp.Spec.Networking.APIServer = &hyperv1.APIServerNetworking{
			AllowedCIDRBlocks: []hyperv1.CIDRBlock{"10.0.0.0/8", "192.168.1.0/24"},
		}

		svc := &corev1.Service{}

		// When reconciling an internal router service
		if err := ReconcileRouterService(svc, true /* internal */, true /* cross-zone */, hcp); err != nil {
			t.Fatalf("ReconcileRouterService returned error: %v", err)
		}

		// Then LoadBalancerSourceRanges should NOT be set (since it's internal)
		if len(svc.Spec.LoadBalancerSourceRanges) > 0 {
			t.Fatalf("expected LoadBalancerSourceRanges to be empty for internal router, got %v", svc.Spec.LoadBalancerSourceRanges)
		}
	})

	// Test case 3: External router service with no allowedCIDRBlocks should not set LoadBalancerSourceRanges
	t.Run("external router service with no allowedCIDRBlocks does not set LoadBalancerSourceRanges", func(t *testing.T) {
		// Given a HostedControlPlane on AWS with no allowedCIDRBlocks
		hcp := &hyperv1.HostedControlPlane{}
		hcp.Spec.Platform.Type = hyperv1.AWSPlatform

		svc := &corev1.Service{}

		// When reconciling an external router service
		if err := ReconcileRouterService(svc, false /* internal */, true /* cross-zone */, hcp); err != nil {
			t.Fatalf("ReconcileRouterService returned error: %v", err)
		}

		// Then LoadBalancerSourceRanges should NOT be set
		if len(svc.Spec.LoadBalancerSourceRanges) > 0 {
			t.Fatalf("expected LoadBalancerSourceRanges to be empty when no allowedCIDRBlocks provided, got %v", svc.Spec.LoadBalancerSourceRanges)
		}
	})

	// Test case 4: When allowedCIDRBlocks is removed, LoadBalancerSourceRanges should be cleared
	t.Run("When allowedCIDRBlocks is removed it should clear existing LoadBalancerSourceRanges", func(t *testing.T) {
		// Given a HostedControlPlane on AWS with no allowedCIDRBlocks
		hcp := &hyperv1.HostedControlPlane{}
		hcp.Spec.Platform.Type = hyperv1.AWSPlatform

		// And a Service that already has LoadBalancerSourceRanges set (simulating previous reconciliation)
		svc := &corev1.Service{}
		svc.Spec.LoadBalancerSourceRanges = []string{"10.0.0.0/8", "192.168.1.0/24"}

		// When reconciling an external router service with no allowedCIDRBlocks
		if err := ReconcileRouterService(svc, false /* internal */, true /* cross-zone */, hcp); err != nil {
			t.Fatalf("ReconcileRouterService returned error: %v", err)
		}

		// Then LoadBalancerSourceRanges should be cleared
		if len(svc.Spec.LoadBalancerSourceRanges) > 0 {
			t.Fatalf("expected LoadBalancerSourceRanges to be cleared when allowedCIDRBlocks is removed, got %v", svc.Spec.LoadBalancerSourceRanges)
		}
	})
}

// Test that GCP router service is configured with Internal Load Balancer
func TestReconcileRouterService_GCPInternalLoadBalancer(t *testing.T) {
	// Given a HostedControlPlane on GCP platform
	hcp := &hyperv1.HostedControlPlane{}
	hcp.Spec.Platform.Type = hyperv1.GCPPlatform

	// And an empty Service to reconcile
	svc := &corev1.Service{}

	// When reconciling the router service
	if err := ReconcileRouterService(svc, true /* internal */, false /* cross-zone */, hcp); err != nil {
		t.Fatalf("ReconcileRouterService returned error: %v", err)
	}

	// Then the service should be configured as an Internal Load Balancer on GCP
	if got := svc.Annotations["networking.gke.io/load-balancer-type"]; got != "Internal" {
		t.Fatalf("expected GCP ILB annotation to be 'Internal', got %q", got)
	}

	// And the service should be configured as a LoadBalancer type
	if svc.Spec.Type != corev1.ServiceTypeLoadBalancer {
		t.Fatalf("expected service type to be LoadBalancer, got %v", svc.Spec.Type)
	}

	// And it should have the proper labels and selectors
	if svc.Labels["app"] != "private-router" {
		t.Fatalf("expected service label app to be 'private-router', got %q", svc.Labels["app"])
	}
	if svc.Spec.Selector["app"] != "private-router" {
		t.Fatalf("expected service selector app to be 'private-router', got %q", svc.Spec.Selector["app"])
	}
}
