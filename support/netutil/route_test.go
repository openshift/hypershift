package netutil

import (
	"fmt"
	"math/rand"
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	routev1 "github.com/openshift/api/route/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kvalidation "k8s.io/apimachinery/pkg/util/validation"
)

func TestShortenName(t *testing.T) {
	for i := 0; i < 10; i++ {
		shortName := randSeq(rand.Intn(kvalidation.DNS1123SubdomainMaxLength-10) + 1)
		longName := randSeq(kvalidation.DNS1123SubdomainMaxLength + rand.Intn(100))

		tests := []struct {
			base, suffix, expected string
		}{
			{
				base:     shortName,
				suffix:   "deploy",
				expected: shortName + "-deploy",
			},
			{
				base:     longName,
				suffix:   "deploy",
				expected: longName[:kvalidation.DNS1123SubdomainMaxLength-16] + "-" + hash(longName) + "-deploy",
			},
			{
				base:     shortName,
				suffix:   longName,
				expected: shortName + "-" + hash(shortName+"-"+longName),
			},
			{
				base:     "",
				suffix:   shortName,
				expected: "-" + shortName,
			},
			{
				base:     "",
				suffix:   longName,
				expected: "-" + hash("-"+longName),
			},
			{
				base:     shortName,
				suffix:   "",
				expected: shortName + "-",
			},
			{
				base:     longName,
				suffix:   "",
				expected: longName[:kvalidation.DNS1123SubdomainMaxLength-10] + "-" + hash(longName) + "-",
			},
		}

		for j, test := range tests {
			t.Run(fmt.Sprintf("test-%d-%d", i, j), func(t *testing.T) {
				result := ShortenName(test.base, test.suffix, kvalidation.DNS1123SubdomainMaxLength)
				if result != test.expected {
					t.Errorf("Got unexpected result. Expected: %s Got: %s", test.expected, result)
				}
			})
		}
	}
}

func TestShortenNameIsDifferent(t *testing.T) {
	shortName := randSeq(32)
	deployerName := ShortenName(shortName, "deploy", kvalidation.DNS1123SubdomainMaxLength)
	builderName := ShortenName(shortName, "build", kvalidation.DNS1123SubdomainMaxLength)
	if deployerName == builderName {
		t.Errorf("Expecting names to be different: %s\n", deployerName)
	}
	longName := randSeq(kvalidation.DNS1123SubdomainMaxLength + 10)
	deployerName = ShortenName(longName, "deploy", kvalidation.DNS1123SubdomainMaxLength)
	builderName = ShortenName(longName, "build", kvalidation.DNS1123SubdomainMaxLength)
	if deployerName == builderName {
		t.Errorf("Expecting names to be different: %s\n", deployerName)
	}
}

func TestShortenNameReturnShortNames(t *testing.T) {
	base := randSeq(32)
	for maxLength := 0; maxLength < len(base)+2; maxLength++ {
		for suffixLen := 0; suffixLen <= maxLength+1; suffixLen++ {
			suffix := randSeq(suffixLen)
			got := ShortenName(base, suffix, maxLength)
			if len(got) > maxLength {
				t.Fatalf("len(GetName(%[1]q, %[2]q, %[3]d)) = len(%[4]q) = %[5]d; want %[3]d", base, suffix, maxLength, got, len(got))
			}
		}
	}
}

// From k8s.io/kubernetes/pkg/api/generator.go
var letters = []rune("abcdefghijklmnopqrstuvwxyz0123456789-")

func randSeq(n int) string {
	b := make([]rune, n)
	for i := range b {
		b[i] = letters[rand.Intn(len(letters))]
	}
	return string(b)
}

func TestReconcileExternalRoute(t *testing.T) {
	tests := []struct {
		name            string
		route           *routev1.Route
		hostname        string
		defaultDomain   string
		serviceName     string
		labelHCPRoutes  bool
		expectedLabels  map[string]string
		expectedHost    string
		expectedService string
	}{
		{
			name: "When labelHCPRoutes is true and route has no labels, it should add HCP label",
			route: &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "test-namespace",
				},
			},
			hostname:       "test.example.com",
			defaultDomain:  "example.com",
			serviceName:    "test-service",
			labelHCPRoutes: true,
			expectedLabels: map[string]string{
				HCPRouteLabel: "test-namespace",
			},
			expectedHost:    "test.example.com",
			expectedService: "test-service",
		},
		{
			name: "When labelHCPRoutes is true and route has existing labels, it should add HCP label",
			route: &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "test-namespace",
					Labels: map[string]string{
						"existing-label": "existing-value",
					},
				},
			},
			hostname:       "test.example.com",
			defaultDomain:  "example.com",
			serviceName:    "test-service",
			labelHCPRoutes: true,
			expectedLabels: map[string]string{
				"existing-label": "existing-value",
				HCPRouteLabel:    "test-namespace",
			},
			expectedHost:    "test.example.com",
			expectedService: "test-service",
		},
		{
			name: "When labelHCPRoutes is false and route has no labels, it should not add HCP label",
			route: &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "test-namespace",
				},
			},
			hostname:        "test.example.com",
			defaultDomain:   "example.com",
			serviceName:     "test-service",
			labelHCPRoutes:  false,
			expectedLabels:  nil,
			expectedHost:    "test.example.com",
			expectedService: "test-service",
		},
		{
			name: "When labelHCPRoutes is false and route has HCP label, it should remove HCP label",
			route: &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "test-namespace",
					Labels: map[string]string{
						HCPRouteLabel:    "test-namespace",
						"existing-label": "existing-value",
					},
				},
			},
			hostname:       "test.example.com",
			defaultDomain:  "example.com",
			serviceName:    "test-service",
			labelHCPRoutes: false,
			expectedLabels: map[string]string{
				"existing-label": "existing-value",
			},
			expectedHost:    "test.example.com",
			expectedService: "test-service",
		},
		{
			name: "When labelHCPRoutes is false and route has only HCP label, it should remove HCP label and leave empty map",
			route: &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "test-namespace",
					Labels: map[string]string{
						HCPRouteLabel: "test-namespace",
					},
				},
			},
			hostname:        "test.example.com",
			defaultDomain:   "example.com",
			serviceName:     "test-service",
			labelHCPRoutes:  false,
			expectedLabels:  map[string]string{},
			expectedHost:    "test.example.com",
			expectedService: "test-service",
		},
		{
			name: "When hostname is empty and route name is short, it should leave hostname empty for default generation",
			route: &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "test-namespace",
				},
			},
			hostname:       "",
			defaultDomain:  "example.com",
			serviceName:    "test-service",
			labelHCPRoutes: true,
			expectedLabels: map[string]string{
				HCPRouteLabel: "test-namespace",
			},
			expectedHost:    "", // ShortenRouteHostnameIfNeeded returns empty when name is short enough
			expectedService: "test-service",
		},
		{
			name: "When hostname is empty and route already has a hostname, it should preserve existing hostname",
			route: &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "test-namespace",
				},
				Spec: routev1.RouteSpec{
					Host: "existing.example.com",
				},
			},
			hostname:       "",
			defaultDomain:  "example.com",
			serviceName:    "test-service",
			labelHCPRoutes: true,
			expectedLabels: map[string]string{
				HCPRouteLabel: "test-namespace",
			},
			expectedHost:    "existing.example.com",
			expectedService: "test-service",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ReconcileExternalRoute(tt.route, tt.hostname, tt.defaultDomain, tt.serviceName, tt.labelHCPRoutes)
			if err != nil {
				t.Fatalf("ReconcileExternalRoute() error = %v, wantErr false", err)
			}

			// Check labels
			if tt.expectedLabels == nil {
				if len(tt.route.Labels) != 0 {
					t.Errorf("Expected no labels, but got %v", tt.route.Labels)
				}
			} else {
				if len(tt.route.Labels) != len(tt.expectedLabels) {
					t.Errorf("Labels length mismatch: got %d, want %d. Got: %v, Want: %v", len(tt.route.Labels), len(tt.expectedLabels), tt.route.Labels, tt.expectedLabels)
				}
				for k, v := range tt.expectedLabels {
					if got, ok := tt.route.Labels[k]; !ok || got != v {
						t.Errorf("Label %s: got %v, want %v", k, got, v)
					}
				}
				// Check that HCP label is not present when not expected
				if _, ok := tt.expectedLabels[HCPRouteLabel]; !ok {
					if _, hasLabel := tt.route.Labels[HCPRouteLabel]; hasLabel {
						t.Errorf("Expected HCP label to be removed, but it still exists")
					}
				}
			}

			// Check hostname
			if tt.route.Spec.Host != tt.expectedHost {
				t.Errorf("Host: got %v, want %v", tt.route.Spec.Host, tt.expectedHost)
			}

			// Check service name
			if tt.route.Spec.To.Name != tt.expectedService {
				t.Errorf("Service name: got %v, want %v", tt.route.Spec.To.Name, tt.expectedService)
			}

			// Check TLS config
			if tt.route.Spec.TLS == nil {
				t.Errorf("Expected TLS config to be set")
			} else {
				if tt.route.Spec.TLS.Termination != routev1.TLSTerminationPassthrough {
					t.Errorf("TLS termination: got %v, want %v", tt.route.Spec.TLS.Termination, routev1.TLSTerminationPassthrough)
				}
				if tt.route.Spec.TLS.InsecureEdgeTerminationPolicy != routev1.InsecureEdgeTerminationPolicyNone {
					t.Errorf("Insecure edge termination policy: got %v, want %v", tt.route.Spec.TLS.InsecureEdgeTerminationPolicy, routev1.InsecureEdgeTerminationPolicyNone)
				}
			}
		})
	}
}

func TestAddHCPRouteLabel(t *testing.T) {
	tests := []struct {
		name           string
		route          *routev1.Route
		expectedLabels map[string]string
	}{
		{
			name: "When route has no labels, it should add HCP label",
			route: &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "test-namespace",
				},
			},
			expectedLabels: map[string]string{
				HCPRouteLabel: "test-namespace",
			},
		},
		{
			name: "When route has existing labels, it should add HCP label without removing existing ones",
			route: &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "test-namespace",
					Labels: map[string]string{
						"existing-label": "existing-value",
					},
				},
			},
			expectedLabels: map[string]string{
				"existing-label": "existing-value",
				HCPRouteLabel:    "test-namespace",
			},
		},
		{
			name: "When route already has HCP label, it should update it",
			route: &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "test-namespace",
					Labels: map[string]string{
						HCPRouteLabel: "old-namespace",
					},
				},
			},
			expectedLabels: map[string]string{
				HCPRouteLabel: "test-namespace",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			AddHCPRouteLabel(tt.route)

			if len(tt.route.Labels) != len(tt.expectedLabels) {
				t.Errorf("Labels length mismatch: got %d, want %d. Got: %v, Want: %v", len(tt.route.Labels), len(tt.expectedLabels), tt.route.Labels, tt.expectedLabels)
			}
			for k, v := range tt.expectedLabels {
				if got, ok := tt.route.Labels[k]; !ok || got != v {
					t.Errorf("Label %s: got %v, want %v", k, got, v)
				}
			}
		})
	}
}

func TestRemoveHCPRouteLabel(t *testing.T) {
	tests := []struct {
		name           string
		route          *routev1.Route
		expectedLabels map[string]string
	}{
		{
			name: "When route has no labels, it should not error",
			route: &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "test-namespace",
				},
			},
			expectedLabels: nil,
		},
		{
			name: "When route has HCP label only, it should remove it and leave empty map",
			route: &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "test-namespace",
					Labels: map[string]string{
						HCPRouteLabel: "test-namespace",
					},
				},
			},
			expectedLabels: map[string]string{},
		},
		{
			name: "When route has HCP label and other labels, it should remove only HCP label",
			route: &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "test-namespace",
					Labels: map[string]string{
						HCPRouteLabel:    "test-namespace",
						"existing-label": "existing-value",
						"another-label":  "another-value",
					},
				},
			},
			expectedLabels: map[string]string{
				"existing-label": "existing-value",
				"another-label":  "another-value",
			},
		},
		{
			name: "When route does not have HCP label but has other labels, it should not modify labels",
			route: &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-route",
					Namespace: "test-namespace",
					Labels: map[string]string{
						"existing-label": "existing-value",
					},
				},
			},
			expectedLabels: map[string]string{
				"existing-label": "existing-value",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			RemoveHCPRouteLabel(tt.route)

			if tt.expectedLabels == nil {
				if len(tt.route.Labels) != 0 {
					t.Errorf("Expected no labels, but got %v", tt.route.Labels)
				}
			} else {
				if len(tt.route.Labels) != len(tt.expectedLabels) {
					t.Errorf("Labels length mismatch: got %d, want %d. Got: %v, Want: %v", len(tt.route.Labels), len(tt.expectedLabels), tt.route.Labels, tt.expectedLabels)
				}
				for k, v := range tt.expectedLabels {
					if got, ok := tt.route.Labels[k]; !ok || got != v {
						t.Errorf("Label %s: got %v, want %v", k, got, v)
					}
				}
				// Ensure HCP label is not present
				if _, hasLabel := tt.route.Labels[HCPRouteLabel]; hasLabel {
					t.Errorf("Expected HCP label to be removed, but it still exists")
				}
			}
		})
	}
}

func TestLabelConsoleRouteForHCP(t *testing.T) {
	gcpHCP := func(endpointAccess hyperv1.GCPEndpointAccessType, services ...hyperv1.ServicePublishingStrategyMapping) *hyperv1.HostedControlPlane {
		return &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-ns"},
			Spec: hyperv1.HostedControlPlaneSpec{
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.GCPPlatform,
					GCP:  &hyperv1.GCPPlatformSpec{EndpointAccess: endpointAccess},
				},
				Services: services,
			},
		}
	}

	routeWithKAS := func(strategyType hyperv1.PublishingStrategyType) hyperv1.ServicePublishingStrategyMapping {
		return hyperv1.ServicePublishingStrategyMapping{
			Service: hyperv1.APIServer,
			ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: strategyType,
				// A Route strategy only means dedicated DNS (and HCP router
				// labeling) when a hostname is set.
				Route: &hyperv1.RoutePublishingStrategy{Hostname: "api.example.com"},
			},
		}
	}

	testCases := []struct {
		name                string
		hcp                 *hyperv1.HostedControlPlane
		expectHCPRouteLabel bool
		expectPrivateLabel  bool
		expectInternalLabel bool
	}{
		{
			name:                "When the HCP is private, it should label the route private, internal and HCP-router",
			hcp:                 gcpHCP(hyperv1.GCPEndpointAccessPrivate),
			expectHCPRouteLabel: true,
			expectPrivateLabel:  true,
			expectInternalLabel: true,
		},
		{
			name:                "When the HCP is PublicAndPrivate with a Route strategy, it should label the route for the HCP router only",
			hcp:                 gcpHCP(hyperv1.GCPEndpointAccessPublicAndPrivate, routeWithKAS(hyperv1.Route)),
			expectHCPRouteLabel: true,
		},
		{
			name: "When the HCP is PublicAndPrivate with a LoadBalancer strategy, it should apply no labels",
			hcp:  gcpHCP(hyperv1.GCPEndpointAccessPublicAndPrivate, routeWithKAS(hyperv1.LoadBalancer)),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			route := &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{Name: "console", Namespace: "test-ns"},
			}
			LabelConsoleRouteForHCP(tc.hcp, route)

			if tc.expectHCPRouteLabel {
				if got := route.Labels[HCPRouteLabel]; got != route.Namespace {
					t.Errorf("expected the HCP route label %q, got %q", route.Namespace, got)
				}
			} else if _, ok := route.Labels[HCPRouteLabel]; ok {
				t.Error("expected no HCP route label")
			}
			if tc.expectPrivateLabel {
				if got := route.Labels[hyperv1.RouteVisibilityLabel]; got != hyperv1.RouteVisibilityPrivate {
					t.Errorf("expected the private visibility label, got %q", got)
				}
			} else if _, ok := route.Labels[hyperv1.RouteVisibilityLabel]; ok {
				t.Error("expected no visibility label")
			}
			if tc.expectInternalLabel {
				if got := route.Labels[InternalRouteLabel]; got != "true" {
					t.Errorf("expected the internal route label, got %q", got)
				}
			} else if _, ok := route.Labels[InternalRouteLabel]; ok {
				t.Error("expected no internal route label")
			}
		})
	}

	t.Run("When the route carries stale labels on a public HCP, it should clear them all", func(t *testing.T) {
		hcp := gcpHCP(hyperv1.GCPEndpointAccessPublicAndPrivate, routeWithKAS(hyperv1.LoadBalancer))
		route := &routev1.Route{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "console",
				Namespace: "test-ns",
				Labels: map[string]string{
					HCPRouteLabel:                "test-ns",
					hyperv1.RouteVisibilityLabel: hyperv1.RouteVisibilityPrivate,
					InternalRouteLabel:           "true",
				},
			},
		}
		LabelConsoleRouteForHCP(hcp, route)
		for _, label := range []string{HCPRouteLabel, InternalRouteLabel, hyperv1.RouteVisibilityLabel} {
			if _, ok := route.Labels[label]; ok {
				t.Errorf("expected the stale label %q to be removed", label)
			}
		}
	})

	t.Run("When the route carries the custom label on a private HCP, it should win with private", func(t *testing.T) {
		hcp := gcpHCP(hyperv1.GCPEndpointAccessPrivate)
		route := &routev1.Route{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "console",
				Namespace: "test-ns",
				Labels:    map[string]string{hyperv1.RouteVisibilityLabel: hyperv1.RouteVisibilityCustom},
			},
		}
		LabelConsoleRouteForHCP(hcp, route)
		if got := route.Labels[hyperv1.RouteVisibilityLabel]; got != hyperv1.RouteVisibilityPrivate {
			t.Errorf("expected the private visibility label, got %q", got)
		}
	})
}

func TestLabelConsoleCustomRouteForHCP(t *testing.T) {
	gcpHCP := func(endpointAccess hyperv1.GCPEndpointAccessType, services ...hyperv1.ServicePublishingStrategyMapping) *hyperv1.HostedControlPlane {
		return &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-ns"},
			Spec: hyperv1.HostedControlPlaneSpec{
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.GCPPlatform,
					GCP:  &hyperv1.GCPPlatformSpec{EndpointAccess: endpointAccess},
				},
				Services: services,
			},
		}
	}

	routeWithKAS := func(strategyType hyperv1.PublishingStrategyType) hyperv1.ServicePublishingStrategyMapping {
		return hyperv1.ServicePublishingStrategyMapping{
			Service: hyperv1.APIServer,
			ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type:  strategyType,
				Route: &hyperv1.RoutePublishingStrategy{Hostname: "api.example.com"},
			},
		}
	}

	// customRoute builds a custom Route the console-operator created: it
	// carries the operator's route-visibility=custom label from creation.
	customRoute := func() *routev1.Route {
		return &routev1.Route{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "console-custom",
				Namespace: "test-ns",
				Labels:    map[string]string{hyperv1.RouteVisibilityLabel: hyperv1.RouteVisibilityCustom},
			},
		}
	}

	t.Run("When the HCP is private, it should label the custom route internal and HCP-router", func(t *testing.T) {
		route := customRoute()
		LabelConsoleCustomRouteForHCP(gcpHCP(hyperv1.GCPEndpointAccessPrivate), route)
		if got := route.Labels[HCPRouteLabel]; got != route.Namespace {
			t.Errorf("expected the HCP route label %q, got %q", route.Namespace, got)
		}
		if got := route.Labels[InternalRouteLabel]; got != "true" {
			t.Errorf("expected the internal route label, got %q", got)
		}
		if got := route.Labels[hyperv1.RouteVisibilityLabel]; got != hyperv1.RouteVisibilityCustom {
			t.Errorf("expected the visibility label to stay %q, got %q", hyperv1.RouteVisibilityCustom, got)
		}
	})

	t.Run("When the HCP is public, it should clear a stale internal label but never touch the visibility label", func(t *testing.T) {
		route := customRoute()
		route.Labels[InternalRouteLabel] = "true"
		LabelConsoleCustomRouteForHCP(gcpHCP(hyperv1.GCPEndpointAccessPublicAndPrivate, routeWithKAS(hyperv1.Route)), route)
		if got := route.Labels[HCPRouteLabel]; got != route.Namespace {
			t.Errorf("expected the HCP route label %q, got %q", route.Namespace, got)
		}
		if _, ok := route.Labels[InternalRouteLabel]; ok {
			t.Error("expected the stale internal route label to be removed")
		}
		if got := route.Labels[hyperv1.RouteVisibilityLabel]; got != hyperv1.RouteVisibilityCustom {
			t.Errorf("expected the visibility label to stay %q, got %q", hyperv1.RouteVisibilityCustom, got)
		}
	})

	t.Run("When the HCP uses the management cluster router, it should remove the HCP route label", func(t *testing.T) {
		route := customRoute()
		route.Labels[HCPRouteLabel] = "test-ns"
		LabelConsoleCustomRouteForHCP(gcpHCP(hyperv1.GCPEndpointAccessPublicAndPrivate, routeWithKAS(hyperv1.LoadBalancer)), route)
		if _, ok := route.Labels[HCPRouteLabel]; ok {
			t.Error("expected the HCP route label to be removed")
		}
		if got := route.Labels[hyperv1.RouteVisibilityLabel]; got != hyperv1.RouteVisibilityCustom {
			t.Errorf("expected the visibility label to stay %q, got %q", hyperv1.RouteVisibilityCustom, got)
		}
	})
}

func TestReconcileConsoleRoute(t *testing.T) {
	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-ns"},
		Spec: hyperv1.HostedControlPlaneSpec{
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.GCPPlatform,
				GCP:  &hyperv1.GCPPlatformSpec{EndpointAccess: hyperv1.GCPEndpointAccessPublicAndPrivate},
			},
		},
	}

	route := &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "console",
			Namespace:   "test-ns",
			Annotations: map[string]string{hyperv1.ExternalDNSHostnameAnnotation: "stale.example.com"},
		},
		Spec: routev1.RouteSpec{
			Host: "custom.example.com",
			To:   routev1.RouteTargetReference{Kind: "Service", Name: "wrong"},
			TLS:  &routev1.TLSConfig{Termination: routev1.TLSTerminationEdge},
		},
	}

	if err := ReconcileConsoleRoute(route, hcp, "console.example.com", "console"); err != nil {
		t.Fatalf("ReconcileConsoleRoute() error = %v", err)
	}

	if route.Spec.Host != "console.example.com" {
		t.Errorf("Host: got %q, want the platform hostname %q", route.Spec.Host, "console.example.com")
	}
	if route.Spec.To.Name != "console" || route.Spec.To.Kind != "Service" {
		t.Errorf("To: got %+v, want the operand Service console", route.Spec.To)
	}
	if route.Spec.TLS == nil ||
		route.Spec.TLS.Termination != routev1.TLSTerminationPassthrough ||
		route.Spec.TLS.InsecureEdgeTerminationPolicy != routev1.InsecureEdgeTerminationPolicyNone {
		t.Errorf("TLS: got %+v, want passthrough with no insecure policy", route.Spec.TLS)
	}
	if _, ok := route.Annotations[hyperv1.ExternalDNSHostnameAnnotation]; ok {
		t.Error("expected the external-dns hostname annotation to be removed")
	}
	if _, ok := route.Labels[hyperv1.RouteVisibilityLabel]; ok {
		t.Error("expected no visibility label on a public HCP")
	}
}
