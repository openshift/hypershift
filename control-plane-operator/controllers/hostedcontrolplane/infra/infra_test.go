package infra

import (
	"context"
	"fmt"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	cpomanifests "github.com/openshift/hypershift/pkg/manifests/cpo"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/config"
	"github.com/openshift/hypershift/support/events"
	"github.com/openshift/hypershift/support/netutil"
	"github.com/openshift/hypershift/support/testutil"
	"github.com/openshift/hypershift/support/upsert"

	routev1 "github.com/openshift/api/route/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	testNamespace        = "test-namespace"
	testClusterName      = "test-cluster"
	testIngressDomain    = "apps.example.com"
	testKASHostname      = "api.test.example.com"
	testOAuthHostname    = "oauth.test.example.com"
	testOAuthLBHostname  = "oauth.test.elb.amazonaws.com"
	testKonnectivityHost = "konnectivity.test.example.com"
)

// infraResources holds all the infrastructure resources created by the reconciler.
// This is used for fixture comparison.
type infraResources struct {
	Services corev1.ServiceList `json:"services"`
	Routes   routev1.RouteList  `json:"routes"`
}

// baseAWSHCP creates a basic HostedControlPlane for testing with AWS platform.
func baseAWSHCP() *hyperv1.HostedControlPlane {
	return &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testClusterName,
			Namespace: testNamespace,
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS: &hyperv1.AWSPlatformSpec{
					Region: "us-east-1",
				},
			},
		},
	}
}

// baseAzureHCP creates a basic HostedControlPlane for testing with Azure platform.
func baseAzureHCP() *hyperv1.HostedControlPlane {
	return &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testClusterName,
			Namespace: testNamespace,
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.AzurePlatform,
				Azure: &hyperv1.AzurePlatformSpec{
					ResourceGroupName: "test-rg",
					VnetID:            "/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.Network/virtualNetworks/test-vnet",
					Location:          "eastus",
				},
			},
		},
	}
}

// withAWSEndpointAccess sets the AWS endpoint access type on the HCP.
func withAWSEndpointAccess(hcp *hyperv1.HostedControlPlane, access hyperv1.AWSEndpointAccessType) *hyperv1.HostedControlPlane {
	if hcp.Spec.Platform.AWS == nil {
		hcp.Spec.Platform.AWS = &hyperv1.AWSPlatformSpec{}
	}
	hcp.Spec.Platform.AWS.EndpointAccess = access
	return hcp
}

// withAzureTopology sets the Azure topology type on the HCP.
func withAzureTopology(hcp *hyperv1.HostedControlPlane, topology hyperv1.AzureTopologyType) *hyperv1.HostedControlPlane {
	if hcp.Spec.Platform.Azure == nil {
		hcp.Spec.Platform.Azure = &hyperv1.AzurePlatformSpec{}
	}
	hcp.Spec.Platform.Azure.Topology = topology
	return hcp
}

// withServices sets the service publishing strategies on the HCP.
func withServices(hcp *hyperv1.HostedControlPlane, services []hyperv1.ServicePublishingStrategyMapping) *hyperv1.HostedControlPlane {
	hcp.Spec.Services = services
	return hcp
}

func withConditions(hcp *hyperv1.HostedControlPlane, conditions ...metav1.Condition) *hyperv1.HostedControlPlane {
	hcp.Status.Conditions = append(hcp.Status.Conditions, conditions...)
	return hcp
}

// allServicesRouteWithHostnames creates service publishing strategies with all services using Route type with required hostnames.
// Note: APIServer requires a hostname when using Route publishing.
func allServicesRouteWithHostnames() []hyperv1.ServicePublishingStrategyMapping {
	return []hyperv1.ServicePublishingStrategyMapping{
		{
			Service: hyperv1.APIServer,
			ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.Route,
				Route: &hyperv1.RoutePublishingStrategy{
					Hostname: testKASHostname,
				},
			},
		},
		{
			Service: hyperv1.Konnectivity,
			ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.Route,
				Route: &hyperv1.RoutePublishingStrategy{
					Hostname: testKonnectivityHost,
				},
			},
		},
		{
			Service: hyperv1.OAuthServer,
			ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.Route,
				Route: &hyperv1.RoutePublishingStrategy{
					Hostname: testOAuthHostname,
				},
			},
		},
		{
			Service: hyperv1.Ignition,
			ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.Route,
			},
		},
	}
}

// allServicesRouteNoKASHostname creates service publishing strategies with all services using Route type,
// but without a hostname for APIServer (simulates Private cluster without external DNS).
func allServicesRouteNoKASHostname() []hyperv1.ServicePublishingStrategyMapping {
	return []hyperv1.ServicePublishingStrategyMapping{
		{
			Service: hyperv1.APIServer,
			ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.Route,
			},
		},
		{
			Service: hyperv1.Konnectivity,
			ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.Route,
				Route: &hyperv1.RoutePublishingStrategy{
					Hostname: testKonnectivityHost,
				},
			},
		},
		{
			Service: hyperv1.OAuthServer,
			ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.Route,
				Route: &hyperv1.RoutePublishingStrategy{
					Hostname: testOAuthHostname,
				},
			},
		},
		{
			Service: hyperv1.Ignition,
			ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.Route,
			},
		},
	}
}

// kasServiceLoadBalancerOthersRoute creates service publishing strategies with LoadBalancer for APIServer
// and Route for others (Konnectivity, OAuthServer, Ignition).
func kasServiceLoadBalancerOthersRoute() []hyperv1.ServicePublishingStrategyMapping {
	return []hyperv1.ServicePublishingStrategyMapping{
		{
			Service: hyperv1.APIServer,
			ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.LoadBalancer,
			},
		},
		{
			Service: hyperv1.Konnectivity,
			ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.Route,
				Route: &hyperv1.RoutePublishingStrategy{
					Hostname: testKonnectivityHost,
				},
			},
		},
		{
			Service: hyperv1.OAuthServer,
			ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.Route,
				Route: &hyperv1.RoutePublishingStrategy{
					Hostname: testOAuthHostname,
				},
			},
		},
		{
			Service: hyperv1.Ignition,
			ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.Route,
			},
		},
	}
}

// oauthServiceLoadBalancerOthersRoute creates service publishing strategies with LoadBalancer for OAuthServer
// and Route for others (APIServer, Konnectivity, Ignition).
func oauthServiceLoadBalancerOthersRoute() []hyperv1.ServicePublishingStrategyMapping {
	return []hyperv1.ServicePublishingStrategyMapping{
		{
			Service: hyperv1.APIServer,
			ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.Route,
				Route: &hyperv1.RoutePublishingStrategy{
					Hostname: testKASHostname,
				},
			},
		},
		{
			Service: hyperv1.Konnectivity,
			ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.Route,
				Route: &hyperv1.RoutePublishingStrategy{
					Hostname: testKonnectivityHost,
				},
			},
		},
		{
			Service: hyperv1.OAuthServer,
			ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.LoadBalancer,
			},
		},
		{
			Service: hyperv1.Ignition,
			ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.Route,
			},
		},
	}
}

// collectResources retrieves all services and routes from the fake client and prepares them for fixture comparison.
func collectResources(ctx context.Context, c client.Client, namespace string) (*infraResources, error) {
	resources := &infraResources{}

	if err := c.List(ctx, &resources.Services, client.InNamespace(namespace)); err != nil {
		return nil, err
	}

	if err := c.List(ctx, &resources.Routes, client.InNamespace(namespace)); err != nil {
		return nil, err
	}

	// Clean up dynamic fields for stable fixture comparison
	for i := range resources.Services.Items {
		cleanServiceForFixture(&resources.Services.Items[i])
	}
	for i := range resources.Routes.Items {
		cleanRouteForFixture(&resources.Routes.Items[i])
	}

	return resources, nil
}

// cleanServiceForFixture removes dynamic fields from a Service for stable fixture comparison.
func cleanServiceForFixture(svc *corev1.Service) {
	svc.ResourceVersion = ""
	svc.UID = ""
	svc.CreationTimestamp = metav1.Time{}
	svc.ManagedFields = nil
	// Clean up owner references UID which is dynamic
	for i := range svc.OwnerReferences {
		svc.OwnerReferences[i].UID = ""
	}
}

// cleanRouteForFixture removes dynamic fields from a Route for stable fixture comparison.
func cleanRouteForFixture(route *routev1.Route) {
	route.ResourceVersion = ""
	route.UID = ""
	route.CreationTimestamp = metav1.Time{}
	route.ManagedFields = nil
	// Clean up owner references UID which is dynamic
	for i := range route.OwnerReferences {
		route.OwnerReferences[i].UID = ""
	}
}

// simulateLBServiceProvisioned simulates a cloud provider provisioning a LoadBalancer service
// by populating its status with an ingress hostname.
func simulateLBServiceProvisioned(ctx context.Context, c client.Client, svc *corev1.Service, hostname string) error {
	if err := c.Get(ctx, client.ObjectKeyFromObject(svc), svc); err != nil {
		return err
	}
	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{Hostname: hostname}}
	return c.Status().Update(ctx, svc)
}

// simulateRouteAdmitted simulates a router admitting a route by populating its status.
func simulateRouteAdmitted(ctx context.Context, c client.Client, route *routev1.Route, routerHost string) error {
	if err := c.Get(ctx, client.ObjectKeyFromObject(route), route); err != nil {
		return err
	}
	route.Status.Ingress = []routev1.RouteIngress{
		{
			Host:       route.Spec.Host,
			RouterName: "default",
			Conditions: []routev1.RouteIngressCondition{
				{
					Type:   routev1.RouteAdmitted,
					Status: corev1.ConditionTrue,
				},
			},
			RouterCanonicalHostname: routerHost,
		},
	}
	return c.Status().Update(ctx, route)
}

func TestReconcileInfrastructure(t *testing.T) {
	const (
		testRouterLBHostname     = "router.test.elb.amazonaws.com"
		testKASLBHostname        = "kas.test.elb.amazonaws.com"
		testInternalRouterLBHost = "private-router.test.elb.amazonaws.com"
	)

	testCases := []struct {
		name            string
		hcp             *hyperv1.HostedControlPlane
		existingObjects []client.Object
		expectError     bool
		// setupEnv is an optional function to set up environment variables for the test.
		// The test uses t.Setenv so variables are automatically cleaned up after the test.
		setupEnv func(t *testing.T)
		// expectedStatus defines the expected InfrastructureStatus after reconciliation.
		// If nil, status validation is skipped.
		expectedStatus *InfrastructureStatus
	}{
		{
			name: "When AWS public cluster uses Route, it should configure external router",
			hcp: withServices(
				withAWSEndpointAccess(baseAWSHCP(), hyperv1.Public),
				allServicesRouteWithHostnames(),
			),
			expectError: false,
			// For Route strategy:
			// - APIHost comes from strategy.Route.Hostname (testKASHostname)
			// - External router is needed when LabelHCPRoutes (public + KAS uses Route with hostname)
			expectedStatus: &InfrastructureStatus{
				APIHost:               testKASHostname,
				APIPort:               443,
				OAuthEnabled:          true,
				OAuthHost:             testOAuthHostname,
				OAuthPort:             443,
				KonnectivityHost:      testKonnectivityHost,
				KonnectivityPort:      443,
				NeedInternalRouter:    false,
				NeedExternalRouter:    true,
				ExternalHCPRouterHost: testRouterLBHostname,
			},
		},
		{
			name: "When AWS private cluster uses Route, it should configure internal router",
			hcp: withServices(
				withAWSEndpointAccess(baseAWSHCP(), hyperv1.Private),
				allServicesRouteWithHostnames(),
			),
			expectError: false,
			// For Private with Route:
			// - APIHost comes from strategy.Route.Hostname
			// - Internal router is needed when IsPrivateHCP
			// - External router NOT needed (not public)
			expectedStatus: &InfrastructureStatus{
				APIHost:               testKASHostname,
				APIPort:               443,
				OAuthEnabled:          true,
				OAuthHost:             testOAuthHostname,
				OAuthPort:             443,
				KonnectivityHost:      testKonnectivityHost,
				KonnectivityPort:      443,
				NeedInternalRouter:    true,
				InternalHCPRouterHost: testInternalRouterLBHost,
				NeedExternalRouter:    false,
			},
		},
		{
			name: "When AWS public and private cluster uses Route, it should configure both routers",
			hcp: withServices(
				withAWSEndpointAccess(baseAWSHCP(), hyperv1.PublicAndPrivate),
				allServicesRouteWithHostnames(),
			),
			expectError: false,
			// For PublicAndPrivate with Route:
			// - Both internal and external routers needed
			expectedStatus: &InfrastructureStatus{
				APIHost:               testKASHostname,
				APIPort:               443,
				OAuthEnabled:          true,
				OAuthHost:             testOAuthHostname,
				OAuthPort:             443,
				KonnectivityHost:      testKonnectivityHost,
				KonnectivityPort:      443,
				NeedInternalRouter:    true,
				InternalHCPRouterHost: testInternalRouterLBHost,
				NeedExternalRouter:    true,
				ExternalHCPRouterHost: testRouterLBHostname,
			},
		},
		{
			// With LabelHCPRoutes logic: Public + KAS LoadBalancer = routes NOT labeled,
			// so no external HCP router is needed.
			name: "When AWS public cluster uses KAS LoadBalancer, it should not need external router",
			hcp: withServices(
				withAWSEndpointAccess(baseAWSHCP(), hyperv1.Public),
				kasServiceLoadBalancerOthersRoute(),
			),
			expectError: false,
			// For LoadBalancer strategy:
			// - APIHost comes from the LB service status
			// - External router is NOT needed: KAS uses LoadBalancer, not Route,
			//   so LabelHCPRoutes returns false for Public clusters
			expectedStatus: &InfrastructureStatus{
				APIHost:            testKASLBHostname,
				APIPort:            config.KASSVCPort,
				OAuthEnabled:       true,
				OAuthHost:          testOAuthHostname,
				OAuthPort:          443,
				KonnectivityHost:   testKonnectivityHost,
				KonnectivityPort:   443,
				NeedInternalRouter: false,
				NeedExternalRouter: false,
			},
		},
		{
			name: "When AWS private cluster uses KAS LoadBalancer, it should configure internal router",
			hcp: withServices(
				withAWSEndpointAccess(baseAWSHCP(), hyperv1.Private),
				kasServiceLoadBalancerOthersRoute(),
			),
			expectError: false,
			// For Private with LB:
			// - APIHost from private KAS LB
			// - Internal router needed for private HCP
			expectedStatus: &InfrastructureStatus{
				APIHost:               testKASLBHostname,
				APIPort:               config.KASSVCPort,
				OAuthEnabled:          true,
				OAuthHost:             testOAuthHostname,
				OAuthPort:             443,
				KonnectivityHost:      testKonnectivityHost,
				KonnectivityPort:      443,
				NeedInternalRouter:    true,
				InternalHCPRouterHost: testInternalRouterLBHost,
				NeedExternalRouter:    false,
			},
		},
		{
			name: "When AWS public and private cluster uses KAS LoadBalancer, it should configure internal router only",
			hcp: withServices(
				withAWSEndpointAccess(baseAWSHCP(), hyperv1.PublicAndPrivate),
				kasServiceLoadBalancerOthersRoute(),
			),
			expectError: false,
			// For PublicAndPrivate with LB:
			// - APIHost from public KAS LB
			// - Internal router needed for private access
			// - External router is NOT needed: KAS uses LoadBalancer, not Route,
			//   so LabelHCPRoutes returns false for public-facing routes
			expectedStatus: &InfrastructureStatus{
				APIHost:               testKASLBHostname,
				APIPort:               config.KASSVCPort,
				OAuthEnabled:          true,
				OAuthHost:             testOAuthHostname,
				OAuthPort:             443,
				KonnectivityHost:      testKonnectivityHost,
				KonnectivityPort:      443,
				NeedInternalRouter:    true,
				InternalHCPRouterHost: testInternalRouterLBHost,
				NeedExternalRouter:    false,
			},
		},
		// Azure self-managed test cases
		{
			name: "When Azure Private cluster has Route strategy without hostname, it should only need an internal router",
			hcp: withServices(
				withAzureTopology(baseAzureHCP(), hyperv1.AzureTopologyPrivate),
				allServicesRouteNoKASHostname(),
			),
			expectError: false,
		},
		{
			name: "When Azure self-managed cluster has KAS Route with hostname, it should need an external router",
			hcp: withServices(
				baseAzureHCP(),
				allServicesRouteWithHostnames(),
			),
			expectError: false,
			// For Azure self-managed with Route:
			// - LabelHCPRoutes returns true (KAS uses Route with hostname)
			// - External router is needed to admit labeled routes
			expectedStatus: &InfrastructureStatus{
				APIHost:               testKASHostname,
				APIPort:               443,
				OAuthEnabled:          true,
				OAuthHost:             testOAuthHostname,
				OAuthPort:             443,
				KonnectivityHost:      testKonnectivityHost,
				KonnectivityPort:      443,
				NeedInternalRouter:    false,
				NeedExternalRouter:    true,
				ExternalHCPRouterHost: testRouterLBHostname,
			},
		},
		{
			name: "When Azure private cluster uses KAS LoadBalancer, it should configure internal router",
			hcp: withServices(
				withAzureTopology(baseAzureHCP(), hyperv1.AzureTopologyPrivate),
				kasServiceLoadBalancerOthersRoute(),
			),
			expectError: false,
			// For Azure Private with LB:
			// - APIHost from private KAS LB (kube-apiserver-private)
			// - APIPort is 7443 (Azure uses different port to avoid collision)
			// - Internal router needed for private HCP
			expectedStatus: &InfrastructureStatus{
				APIHost:               testKASLBHostname,
				APIPort:               config.KASSVCLBAzurePort,
				OAuthEnabled:          true,
				OAuthHost:             testOAuthHostname,
				OAuthPort:             443,
				KonnectivityHost:      testKonnectivityHost,
				KonnectivityPort:      443,
				NeedInternalRouter:    true,
				InternalHCPRouterHost: testInternalRouterLBHost,
				NeedExternalRouter:    false,
			},
		},
		{
			name: "When Azure private cluster uses OAuth LoadBalancer, it should configure internal router",
			hcp: withServices(
				withAzureTopology(baseAzureHCP(), hyperv1.AzureTopologyPrivate),
				oauthServiceLoadBalancerOthersRoute(),
			),
			expectError: false,
			// For Azure Private with OAuth LB:
			// - APIHost comes from KAS Route hostname
			// - OAuthHost comes from OAuth LB service
			// - Internal router needed for private HCP (KAS uses Route with hostname)
			// - External router NOT needed (private)
			expectedStatus: &InfrastructureStatus{
				APIHost:               testKASHostname,
				APIPort:               443,
				OAuthEnabled:          true,
				OAuthHost:             testOAuthLBHostname,
				OAuthPort:             443,
				KonnectivityHost:      testKonnectivityHost,
				KonnectivityPort:      443,
				NeedInternalRouter:    true,
				InternalHCPRouterHost: testInternalRouterLBHost,
				NeedExternalRouter:    false,
			},
		},
		// ARO HCP test cases - use shared ingress
		{
			name: "When ARO cluster uses shared ingress with annotation fallback, it should use direct hostname without routers",
			hcp: func() *hyperv1.HostedControlPlane {
				hcp := withServices(baseAzureHCP(), allServicesRouteWithHostnames())
				hcp.Annotations = map[string]string{
					hyperv1.SwiftPodNetworkInstanceAnnotation: "swift-network-instance",
				}
				hcp.Spec.Platform.Azure.AzureAuthenticationConfig = hyperv1.AzureAuthenticationConfiguration{
					AzureAuthenticationConfigType: hyperv1.AzureAuthenticationTypeManagedIdentities,
				}
				return hcp
			}(),
			setupEnv: func(t *testing.T) {
				t.Setenv("MANAGED_SERVICE", hyperv1.AroHCP)
			},
			expectError: false,
			// For ARO with shared ingress:
			// - APIHost comes directly from strategy.Route.Hostname
			// - Port is 443 (ExternalDNSLBPort)
			// - No internal/external routers needed (shared ingress handles it)
			expectedStatus: &InfrastructureStatus{
				APIHost:            testKASHostname,
				APIPort:            443,
				OAuthEnabled:       true,
				OAuthHost:          testOAuthHostname,
				OAuthPort:          443,
				KonnectivityHost:   testKonnectivityHost,
				KonnectivityPort:   443,
				NeedInternalRouter: false,
				NeedExternalRouter: false,
			},
		},
		{
			name: "When ARO cluster uses Swift with public and private topology, it should use shared ingress",
			hcp: func() *hyperv1.HostedControlPlane {
				hcp := withServices(baseAzureHCP(), allServicesRouteWithHostnames())
				hcp.Spec.Platform.Azure.Topology = hyperv1.AzureTopologyPublicAndPrivate
				hcp.Spec.Platform.Azure.Private = hyperv1.AzurePrivateSpec{
					Type: hyperv1.AzurePrivateTypeSwift,
					Swift: hyperv1.AzureSwiftSpec{
						PodNetworkInstance: "test-pni",
					},
				}
				hcp.Spec.Platform.Azure.AzureAuthenticationConfig = hyperv1.AzureAuthenticationConfiguration{
					AzureAuthenticationConfigType: hyperv1.AzureAuthenticationTypeManagedIdentities,
				}
				return hcp
			}(),
			expectError: false,
			// New path: Swift detected via Private.Type=Swift API field with PublicAndPrivate topology.
			// shared ingress for public access, internal router for private access.
			expectedStatus: &InfrastructureStatus{
				APIHost:            testKASHostname,
				APIPort:            443,
				OAuthEnabled:       true,
				OAuthHost:          testOAuthHostname,
				OAuthPort:          443,
				KonnectivityHost:   testKonnectivityHost,
				KonnectivityPort:   443,
				NeedInternalRouter: false,
				NeedExternalRouter: false,
			},
		},
		{
			name: "When ARO cluster uses Swift with private topology, it should not need routers",
			hcp: func() *hyperv1.HostedControlPlane {
				hcp := withServices(baseAzureHCP(), allServicesRouteWithHostnames())
				hcp.Annotations = map[string]string{
					hyperv1.SwiftPodNetworkInstanceAnnotation: "swift-network-instance",
				}
				hcp.Spec.Platform.Azure.Topology = hyperv1.AzureTopologyPrivate
				hcp.Spec.Platform.Azure.Private = hyperv1.AzurePrivateSpec{
					Type: hyperv1.AzurePrivateTypeSwift,
					Swift: hyperv1.AzureSwiftSpec{
						PodNetworkInstance: "swift-network-instance",
					},
				}
				hcp.Spec.Platform.Azure.AzureAuthenticationConfig = hyperv1.AzureAuthenticationConfiguration{
					AzureAuthenticationConfigType: hyperv1.AzureAuthenticationTypeManagedIdentities,
				}
				return hcp
			}(),
			expectError: false,
			// Swift detected via Private.Type=Swift API field with Private topology.
			// No shared ingress needed, internal router needed.
			expectedStatus: &InfrastructureStatus{
				APIHost:            testKASHostname,
				APIPort:            443,
				OAuthEnabled:       true,
				OAuthHost:          testOAuthHostname,
				OAuthPort:          443,
				KonnectivityHost:   testKonnectivityHost,
				KonnectivityPort:   443,
				NeedInternalRouter: false,
				NeedExternalRouter: false,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ctx := t.Context()

			// Run optional environment setup
			if tc.setupEnv != nil {
				tc.setupEnv(t)
			}

			// Build fake client with event indexer for message collection
			clientBuilder := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithIndex(&corev1.Event{}, events.EventInvolvedObjectUIDField, func(obj client.Object) []string {
					return []string{string(obj.(*corev1.Event).InvolvedObject.UID)}
				})
			if len(tc.existingObjects) > 0 {
				clientBuilder = clientBuilder.WithObjects(tc.existingObjects...)
			}
			fakeClient := clientBuilder.Build()

			reconciler := NewReconciler(fakeClient, testIngressDomain)
			createOrUpdate := upsert.New(false).CreateOrUpdate

			err := reconciler.ReconcileInfrastructure(ctx, tc.hcp, createOrUpdate)
			if tc.expectError {
				g.Expect(err).To(HaveOccurred())
				return
			}

			g.Expect(err).NotTo(HaveOccurred())

			// Collect all created resources
			resources, err := collectResources(ctx, fakeClient, testNamespace)
			g.Expect(err).NotTo(HaveOccurred())

			// Compare with fixture
			testutil.CompareWithFixture(t, resources)

			// If expectedStatus is provided, simulate LB provisioning and validate the status
			if tc.expectedStatus != nil {
				// Simulate cloud provider provisioning LoadBalancer services
				// and router admitting routes
				if err := simulateInfraProvisioning(ctx, fakeClient, tc.hcp, testRouterLBHostname, testInternalRouterLBHost, testKASLBHostname); err != nil {
					t.Fatalf("failed to simulate infra provisioning: %v", err)
				}

				// Call ReconcileInfrastructureStatus
				status, err := reconciler.ReconcileInfrastructureStatus(ctx, tc.hcp)
				g.Expect(err).NotTo(HaveOccurred())

				// Validate the key status fields
				g.Expect(status.APIHost).To(Equal(tc.expectedStatus.APIHost), "APIHost mismatch")
				g.Expect(status.APIPort).To(Equal(tc.expectedStatus.APIPort), "APIPort mismatch")
				g.Expect(status.OAuthEnabled).To(Equal(tc.expectedStatus.OAuthEnabled), "OAuthEnabled mismatch")
				g.Expect(status.OAuthHost).To(Equal(tc.expectedStatus.OAuthHost), "OAuthHost mismatch")
				g.Expect(status.OAuthPort).To(Equal(tc.expectedStatus.OAuthPort), "OAuthPort mismatch")
				g.Expect(status.KonnectivityHost).To(Equal(tc.expectedStatus.KonnectivityHost), "KonnectivityHost mismatch")
				g.Expect(status.KonnectivityPort).To(Equal(tc.expectedStatus.KonnectivityPort), "KonnectivityPort mismatch")
				g.Expect(status.NeedInternalRouter).To(Equal(tc.expectedStatus.NeedInternalRouter), "NeedInternalRouter mismatch")
				g.Expect(status.NeedExternalRouter).To(Equal(tc.expectedStatus.NeedExternalRouter), "NeedExternalRouter mismatch")
				if tc.expectedStatus.NeedInternalRouter {
					g.Expect(status.InternalHCPRouterHost).To(Equal(tc.expectedStatus.InternalHCPRouterHost), "InternalHCPRouterHost mismatch")
				} else {
					g.Expect(status.InternalHCPRouterHost).To(BeEmpty(), "InternalHCPRouterHost should be empty")
				}
				if tc.expectedStatus.NeedExternalRouter {
					g.Expect(status.ExternalHCPRouterHost).To(Equal(tc.expectedStatus.ExternalHCPRouterHost), "ExternalHCPRouterHost mismatch")
				} else {
					g.Expect(status.ExternalHCPRouterHost).To(BeEmpty(), "ExternalHCPRouterHost should be empty")
				}

				// Verify IsReady returns true when all hosts are populated
				g.Expect(status.IsReady()).To(BeTrue(), "Expected status to be ready")
			}
		})
	}
}

// simulateInfraProvisioning simulates cloud provider and router provisioning the infrastructure.
// It unconditionally tries to provision all possible services/routes, ignoring "not found" errors.
func simulateInfraProvisioning(ctx context.Context, c client.Client, hcp *hyperv1.HostedControlPlane, externalRouterLBHost, internalRouterLBHost, kasLBHost string) error {
	// List of all LoadBalancer services that might need provisioning
	type lbService struct {
		svc      *corev1.Service
		hostname string
	}
	lbServices := []lbService{
		{cpomanifests.KubeAPIServerService(hcp.Namespace), kasLBHost},
		{manifests.KubeAPIServerPrivateService(hcp.Namespace), kasLBHost},
		{cpomanifests.KubeAPIServerServiceAzureLB(hcp.Namespace), kasLBHost},
		{cpomanifests.OauthServerService(hcp.Namespace), testOAuthLBHostname},
	}

	// If not using Swift or shared ingress, provision the public and private router services as LB services
	// Otherwise, only private-router service is created as ClusterIP service.
	if !netutil.UseSwiftNetworkingHCP(hcp) && !netutil.UseSharedIngressHCP(hcp) {
		lbServices = append(lbServices, []lbService{
			{cpomanifests.RouterPublicService(hcp.Namespace), externalRouterLBHost},
			{manifests.PrivateRouterService(hcp.Namespace), internalRouterLBHost},
		}...)
	}

	for _, lb := range lbServices {
		if err := simulateLBServiceProvisioned(ctx, c, lb.svc, lb.hostname); err != nil {
			if !apierrors.IsNotFound(err) {
				return err
			}
		}
	}

	// List of all routes that might need admission
	routes := []*routev1.Route{
		manifests.KonnectivityServerRoute(hcp.Namespace),
		cpomanifests.OauthServerExternalPublicRoute(hcp.Namespace),
		cpomanifests.OauthServerExternalPrivateRoute(hcp.Namespace),
	}

	for _, route := range routes {
		if err := simulateRouteAdmitted(ctx, c, route, externalRouterLBHost); err != nil {
			if !apierrors.IsNotFound(err) {
				return err
			}
		}
	}

	return nil
}

func TestReconcileInfrastructure_ErrorCases(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name string
		hcp  *hyperv1.HostedControlPlane
	}{
		{
			name: "When services are nil it should return an error",
			hcp:  withAWSEndpointAccess(baseAWSHCP(), hyperv1.Public),
		},
		{
			name: "When Route publishing without hostname for APIServer it should return an error",
			hcp: withServices(
				withAWSEndpointAccess(baseAWSHCP(), hyperv1.Public),
				[]hyperv1.ServicePublishingStrategyMapping{
					{
						Service: hyperv1.APIServer,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
							Type: hyperv1.Route,
							// Missing hostname - should cause error
						},
					},
					{
						Service: hyperv1.Konnectivity,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
							Type: hyperv1.Route,
							Route: &hyperv1.RoutePublishingStrategy{
								Hostname: testKonnectivityHost,
							},
						},
					},
					{
						Service: hyperv1.OAuthServer,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
							Type: hyperv1.Route,
							Route: &hyperv1.RoutePublishingStrategy{
								Hostname: testOAuthHostname,
							},
						},
					},
					{
						Service: hyperv1.Ignition,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
							Type: hyperv1.Route,
						},
					},
				},
			),
		},
		{
			name: "When LoadBalancer publishing for OAuth it should return an error",
			hcp: withServices(
				withAWSEndpointAccess(baseAWSHCP(), hyperv1.Public),
				[]hyperv1.ServicePublishingStrategyMapping{
					{
						Service: hyperv1.APIServer,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
							Type: hyperv1.LoadBalancer,
						},
					},
					{
						Service: hyperv1.Konnectivity,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
							Type: hyperv1.LoadBalancer,
						},
					},
					{
						Service: hyperv1.OAuthServer,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
							Type: hyperv1.LoadBalancer, // Not supported for OAuth
						},
					},
					{
						Service: hyperv1.Ignition,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
							Type: hyperv1.Route,
						},
					},
				},
			),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
			reconciler := NewReconciler(fakeClient, testIngressDomain)
			createOrUpdate := upsert.New(false).CreateOrUpdate

			err := reconciler.ReconcileInfrastructure(context.Background(), tc.hcp, createOrUpdate)
			g.Expect(err).To(HaveOccurred())
		})
	}
}

func TestReconcileInfrastructure_WhenTransitioningFromPublicToPrivate_ItShouldCleanUpPublicResources(t *testing.T) {
	t.Parallel()
	g := NewGomegaWithT(t)

	// Start with Public configuration
	hcp := withServices(
		withAWSEndpointAccess(baseAWSHCP(), hyperv1.Public),
		allServicesRouteWithHostnames(),
	)

	fakeClient := fake.NewClientBuilder().
		WithScheme(api.Scheme).
		Build()

	reconciler := NewReconciler(fakeClient, testIngressDomain)
	createOrUpdate := upsert.New(false).CreateOrUpdate

	// First reconcile with Public
	err := reconciler.ReconcileInfrastructure(context.Background(), hcp, createOrUpdate)
	g.Expect(err).NotTo(HaveOccurred())

	// Verify public route exists
	publicRoute := &routev1.Route{}
	err = fakeClient.Get(context.Background(), client.ObjectKey{
		Namespace: testNamespace,
		Name:      cpomanifests.KubeAPIServerExternalPublicRoute(testNamespace).Name,
	}, publicRoute)
	g.Expect(err).NotTo(HaveOccurred())

	// Now transition to Private
	hcp = withServices(
		withAWSEndpointAccess(baseAWSHCP(), hyperv1.Private),
		allServicesRouteWithHostnames(),
	)

	err = reconciler.ReconcileInfrastructure(context.Background(), hcp, createOrUpdate)
	g.Expect(err).NotTo(HaveOccurred())

	// Verify public route is deleted
	err = fakeClient.Get(context.Background(), client.ObjectKey{
		Namespace: testNamespace,
		Name:      cpomanifests.KubeAPIServerExternalPublicRoute(testNamespace).Name,
	}, publicRoute)
	g.Expect(client.IgnoreNotFound(err)).NotTo(HaveOccurred())
	g.Expect(err).To(HaveOccurred()) // Should be NotFound

	// Verify private route now exists
	privateRoute := &routev1.Route{}
	err = fakeClient.Get(context.Background(), client.ObjectKey{
		Namespace: testNamespace,
		Name:      cpomanifests.KubeAPIServerExternalPrivateRoute(testNamespace).Name,
	}, privateRoute)
	g.Expect(err).NotTo(HaveOccurred())
}

func TestReconcileInfrastructure_WhenTransitioningFromPrivateToPublic_ItShouldCleanUpPrivateResources(t *testing.T) {
	t.Parallel()
	g := NewGomegaWithT(t)

	// Start with Private configuration
	hcp := withServices(
		withAWSEndpointAccess(baseAWSHCP(), hyperv1.Private),
		allServicesRouteWithHostnames(),
	)

	fakeClient := fake.NewClientBuilder().
		WithScheme(api.Scheme).
		Build()

	reconciler := NewReconciler(fakeClient, testIngressDomain)
	createOrUpdate := upsert.New(false).CreateOrUpdate

	// First reconcile with Private
	err := reconciler.ReconcileInfrastructure(context.Background(), hcp, createOrUpdate)
	g.Expect(err).NotTo(HaveOccurred())

	// Verify private route exists
	privateRoute := &routev1.Route{}
	err = fakeClient.Get(context.Background(), client.ObjectKey{
		Namespace: testNamespace,
		Name:      cpomanifests.KubeAPIServerExternalPrivateRoute(testNamespace).Name,
	}, privateRoute)
	g.Expect(err).NotTo(HaveOccurred())

	// Now transition to Public
	hcp = withServices(
		withAWSEndpointAccess(baseAWSHCP(), hyperv1.Public),
		allServicesRouteWithHostnames(),
	)

	err = reconciler.ReconcileInfrastructure(context.Background(), hcp, createOrUpdate)
	g.Expect(err).NotTo(HaveOccurred())

	// Verify private route is deleted
	err = fakeClient.Get(context.Background(), client.ObjectKey{
		Namespace: testNamespace,
		Name:      cpomanifests.KubeAPIServerExternalPrivateRoute(testNamespace).Name,
	}, privateRoute)
	g.Expect(client.IgnoreNotFound(err)).NotTo(HaveOccurred())
	g.Expect(err).To(HaveOccurred()) // Should be NotFound

	// Verify public route now exists
	publicRoute := &routev1.Route{}
	err = fakeClient.Get(context.Background(), client.ObjectKey{
		Namespace: testNamespace,
		Name:      cpomanifests.KubeAPIServerExternalPublicRoute(testNamespace).Name,
	}, publicRoute)
	g.Expect(err).NotTo(HaveOccurred())
}

// Tests moved from hostedcontrolplane_controller_test.go

func TestReconcileOAuthService(t *testing.T) {
	t.Parallel()
	targetNamespace := "test"
	apiPort := int32(config.KASSVCPort)
	hostname := "test.example.com"
	allowCIDR := []hyperv1.CIDRBlock{"1.2.3.4/24"}
	ipFamilyPolicy := corev1.IPFamilyPolicyPreferDualStack

	ownerRef := metav1.OwnerReference{
		APIVersion:         "hypershift.openshift.io/v1beta1",
		Kind:               "HostedControlPlane",
		Name:               "test",
		Controller:         ptr.To(true),
		BlockOwnerDeletion: ptr.To(true),
	}
	oauthPublicService := func(m ...func(*corev1.Service)) corev1.Service {
		svc := corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       targetNamespace,
				Name:            cpomanifests.OauthServerService(targetNamespace).Name,
				OwnerReferences: []metav1.OwnerReference{ownerRef},
				Labels: map[string]string{
					"app": "oauth-openshift",
				},
			},
			Spec: corev1.ServiceSpec{
				Type:           corev1.ServiceTypeClusterIP,
				IPFamilyPolicy: &ipFamilyPolicy,
				Ports: []corev1.ServicePort{
					{
						Protocol:   corev1.ProtocolTCP,
						Port:       apiPort,
						TargetPort: intstr.FromInt32(apiPort),
					},
				},
				Selector: map[string]string{
					"app": "oauth-openshift",
					"hypershift.openshift.io/control-plane-component": "oauth-openshift",
				},
			},
		}
		for _, m := range m {
			m(&svc)
		}
		return svc
	}
	oauthExternalPublicRoute := func(m ...func(*routev1.Route)) routev1.Route {
		route := routev1.Route{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       targetNamespace,
				Name:            "oauth",
				OwnerReferences: []metav1.OwnerReference{ownerRef},
			},
			Spec: routev1.RouteSpec{
				Host: hostname,
				To: routev1.RouteTargetReference{
					Kind: "Service",
					Name: cpomanifests.OauthServerService("").Name,
				},
				TLS: &routev1.TLSConfig{
					Termination:                   routev1.TLSTerminationPassthrough,
					InsecureEdgeTerminationPolicy: routev1.InsecureEdgeTerminationPolicyNone,
				},
			},
		}
		for _, m := range m {
			m(&route)
		}
		return route
	}
	oauthInternalRoute := routev1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: targetNamespace,
			Name:      "oauth-internal",
			Labels: map[string]string{
				"hypershift.openshift.io/hosted-control-plane": targetNamespace,
				"hypershift.openshift.io/internal-route":       "true",
			},
			OwnerReferences: []metav1.OwnerReference{ownerRef},
		},
		Spec: routev1.RouteSpec{
			Host: "oauth.apps.test.hypershift.local",
			To: routev1.RouteTargetReference{
				Kind: "Service",
				Name: cpomanifests.OauthServerService("").Name,
			},
			TLS: &routev1.TLSConfig{
				Termination:                   routev1.TLSTerminationPassthrough,
				InsecureEdgeTerminationPolicy: routev1.InsecureEdgeTerminationPolicyNone,
			},
		},
	}
	testsCases := []struct {
		name                    string
		endpointAccess          hyperv1.AWSEndpointAccessType
		oauthPublishingStrategy hyperv1.ServicePublishingStrategy

		expectedServices []corev1.Service
		expectedRoutes   []routev1.Route
	}{
		{
			name:           "When public cluster uses OAuth Route, it should create ClusterIP service and public route",
			endpointAccess: hyperv1.Public,
			oauthPublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.Route,
				Route: &hyperv1.RoutePublishingStrategy{
					Hostname: hostname,
				},
			},
			expectedServices: []corev1.Service{
				oauthPublicService(func(s *corev1.Service) {
					s.Spec.Type = corev1.ServiceTypeClusterIP
				}),
			},
			expectedRoutes: []routev1.Route{
				oauthExternalPublicRoute(),
			},
		},
		{
			name:           "When public and private cluster uses OAuth Route, it should create both public and internal routes",
			endpointAccess: hyperv1.PublicAndPrivate,
			oauthPublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.Route,
				Route: &hyperv1.RoutePublishingStrategy{
					Hostname: hostname,
				},
			},

			expectedServices: []corev1.Service{
				oauthPublicService(func(s *corev1.Service) {
					s.Spec.Type = corev1.ServiceTypeClusterIP
				}),
			},
			expectedRoutes: []routev1.Route{
				oauthExternalPublicRoute(),
				oauthInternalRoute,
			},
		},
		{
			name:           "When public and private cluster uses OAuth Route without hostname, it should create unlabeled external route",
			endpointAccess: hyperv1.PublicAndPrivate,
			oauthPublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.Route,
			},

			expectedServices: []corev1.Service{
				oauthPublicService(func(s *corev1.Service) {
					s.Spec.Type = corev1.ServiceTypeClusterIP
				}),
			},
			expectedRoutes: []routev1.Route{
				oauthExternalPublicRoute(func(s *routev1.Route) {
					s.Spec.Host = ""
					// The route should not be admitted by the private router.
					delete(s.Labels, "hypershift.openshift.io/hosted-control-plane")
				}),
				oauthInternalRoute,
			},
		},
		{
			name:           "When private cluster uses OAuth Route, it should create internal route only",
			endpointAccess: hyperv1.Private,
			oauthPublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type:  hyperv1.Route,
				Route: &hyperv1.RoutePublishingStrategy{},
			},
			expectedServices: []corev1.Service{
				oauthPublicService(func(s *corev1.Service) {
					s.Spec.Type = corev1.ServiceTypeClusterIP
				}),
			},
			expectedRoutes: []routev1.Route{
				oauthInternalRoute,
			},
		},
	}
	for _, tc := range testsCases {
		t.Run(tc.name, func(t *testing.T) {
			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: targetNamespace,
					Name:      "test",
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Networking: hyperv1.ClusterNetworking{
						APIServer: &hyperv1.APIServerNetworking{
							Port:              &apiPort,
							AllowedCIDRBlocks: allowCIDR,
						},
					},
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							EndpointAccess: tc.endpointAccess,
						},
					},
					Services: []hyperv1.ServicePublishingStrategyMapping{{
						Service:                   hyperv1.OAuthServer,
						ServicePublishingStrategy: tc.oauthPublishingStrategy,
					}},
				},
			}

			ctx := context.Background()

			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
			r := NewReconciler(fakeClient, testIngressDomain)

			if err := r.reconcileOAuthServerService(ctx, hcp, controllerutil.CreateOrUpdate); err != nil {
				t.Fatalf("reconcileOAuthServerService failed: %v", err)
			}

			var actualServices corev1.ServiceList
			if err := fakeClient.List(ctx, &actualServices); err != nil {
				t.Fatalf("failed to list services: %v", err)
			}
			if actualServices.Items == nil {
				actualServices.Items = []corev1.Service{}
			}

			expectedServices := tc.expectedServices
			if expectedServices == nil {
				expectedServices = []corev1.Service{}
			}
			if diff := testutil.MarshalYamlAndDiff(&actualServices, &corev1.ServiceList{Items: expectedServices}, t); diff != "" {
				t.Errorf("actual services differ from expected: %s", diff)
			}

			var actualRoutes routev1.RouteList
			if err := fakeClient.List(ctx, &actualRoutes); err != nil {
				t.Fatalf("failed to list routes: %v", err)
			}
			if actualRoutes.Items == nil {
				actualRoutes.Items = []routev1.Route{}
			}
			expectedRoutes := tc.expectedRoutes
			if expectedRoutes == nil {
				expectedRoutes = []routev1.Route{}
			}
			if diff := testutil.MarshalYamlAndDiff(&actualRoutes, &routev1.RouteList{Items: expectedRoutes}, t); diff != "" {
				t.Errorf("actual routes differ from expected: %s", diff)
			}
		})
	}
}

func TestReconcileAPIServerService(t *testing.T) {
	t.Parallel()
	targetNamespace := "test"
	apiPort := int32(config.KASSVCPort)
	kasPort := "client"
	hostname := "test.example.com"
	allowCIDR := []hyperv1.CIDRBlock{"1.2.3.4/24"}
	allowCIDRString := []string{"1.2.3.4/24"}
	ipFamilyPolicy := corev1.IPFamilyPolicyPreferDualStack

	ownerRef := metav1.OwnerReference{
		APIVersion:         "hypershift.openshift.io/v1beta1",
		Kind:               "HostedControlPlane",
		Name:               "test",
		Controller:         ptr.To(true),
		BlockOwnerDeletion: ptr.To(true),
	}
	kasPublicService := func(m ...func(*corev1.Service)) corev1.Service {
		svc := corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: targetNamespace,
				Name:      cpomanifests.KubeAPIServerService(targetNamespace).Name,
				Annotations: map[string]string{
					"service.beta.kubernetes.io/aws-load-balancer-type": "nlb",
					hyperv1.ExternalDNSHostnameAnnotation:               hostname,
				},
				Labels: map[string]string{
					"app": "kube-apiserver",
					"hypershift.openshift.io/control-plane-component": "kube-apiserver",
				},
				OwnerReferences: []metav1.OwnerReference{ownerRef},
			},
			Spec: corev1.ServiceSpec{
				Type:           corev1.ServiceTypeLoadBalancer,
				IPFamilyPolicy: &ipFamilyPolicy,
				Ports: []corev1.ServicePort{
					{
						Protocol:   corev1.ProtocolTCP,
						Port:       apiPort,
						TargetPort: intstr.FromString(kasPort),
					},
				},
				Selector: map[string]string{
					"app": "kube-apiserver",
					"hypershift.openshift.io/control-plane-component": "kube-apiserver",
				},
			},
		}
		for _, m := range m {
			m(&svc)
		}
		return svc
	}
	kasPrivateService := func(m ...func(*corev1.Service)) corev1.Service {
		return kasPublicService(append(m, func(s *corev1.Service) {
			s.Name = manifests.KubeAPIServerPrivateService(targetNamespace).Name

			delete(s.Annotations, hyperv1.ExternalDNSHostnameAnnotation)
			s.Annotations["service.beta.kubernetes.io/aws-load-balancer-internal"] = "true"

			s.Labels = nil
		})...)
	}
	withCrossZoneAnnotation := func(svc *corev1.Service) {
		svc.Annotations["service.beta.kubernetes.io/aws-load-balancer-cross-zone-load-balancing-enabled"] = "true"
		svc.Annotations["service.beta.kubernetes.io/aws-load-balancer-attributes"] = "load_balancing.cross_zone.enabled=true"
	}
	withLoadBalancerSourceRanges := func(svc *corev1.Service) {
		svc.Spec.LoadBalancerSourceRanges = allowCIDRString
	}
	kasExternalPublicRoute := routev1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: targetNamespace,
			Name:      "kube-apiserver",
			Labels: map[string]string{
				"hypershift.openshift.io/hosted-control-plane": targetNamespace,
			},
			OwnerReferences: []metav1.OwnerReference{ownerRef},
		},
		Spec: routev1.RouteSpec{
			Host: hostname,
			To: routev1.RouteTargetReference{
				Kind: "Service",
				Name: cpomanifests.KubeAPIServerService("").Name,
			},
			TLS: &routev1.TLSConfig{
				Termination:                   routev1.TLSTerminationPassthrough,
				InsecureEdgeTerminationPolicy: routev1.InsecureEdgeTerminationPolicyNone,
			},
		},
	}
	kasExternalPrivateRoute := routev1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: targetNamespace,
			Name:      "kube-apiserver-private",
			Labels: map[string]string{
				"hypershift.openshift.io/hosted-control-plane": targetNamespace,
				hyperv1.RouteVisibilityLabel:                   string(hyperv1.RouteVisibilityPrivate),
				netutil.InternalRouteLabel:                     "true",
			},
			OwnerReferences: []metav1.OwnerReference{ownerRef},
		},
		Spec: routev1.RouteSpec{
			Host: hostname,
			To: routev1.RouteTargetReference{
				Kind: "Service",
				Name: cpomanifests.KubeAPIServerService("").Name,
			},
			TLS: &routev1.TLSConfig{
				Termination:                   routev1.TLSTerminationPassthrough,
				InsecureEdgeTerminationPolicy: routev1.InsecureEdgeTerminationPolicyNone,
			},
		},
	}
	kasInternalRoute := routev1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: targetNamespace,
			Name:      "kube-apiserver-internal",
			Labels: map[string]string{
				"hypershift.openshift.io/hosted-control-plane": targetNamespace,
				"hypershift.openshift.io/internal-route":       "true",
			},
			OwnerReferences: []metav1.OwnerReference{ownerRef},
		},
		Spec: routev1.RouteSpec{
			Host: "api.test.hypershift.local",
			To: routev1.RouteTargetReference{
				Kind: "Service",
				Name: cpomanifests.KubeAPIServerService("").Name,
			},
			TLS: &routev1.TLSConfig{
				Termination:                   routev1.TLSTerminationPassthrough,
				InsecureEdgeTerminationPolicy: routev1.InsecureEdgeTerminationPolicyNone,
			},
		},
	}
	testsCases := []struct {
		name                  string
		endpointAccess        hyperv1.AWSEndpointAccessType
		apiPublishingStrategy hyperv1.ServicePublishingStrategy
		existingObjects       []client.Object

		expectedServices []corev1.Service
		expectedRoutes   []routev1.Route
	}{
		{
			name:           "When public cluster uses LoadBalancer, it should create public LB service",
			endpointAccess: hyperv1.Public,
			apiPublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.LoadBalancer,
				LoadBalancer: &hyperv1.LoadBalancerPublishingStrategy{
					Hostname: hostname,
				},
			},

			expectedServices: []corev1.Service{
				kasPublicService(withLoadBalancerSourceRanges),
			},
		},
		{
			name:           "When public and private cluster uses LoadBalancer, it should create both public and private LB services",
			endpointAccess: hyperv1.PublicAndPrivate,
			apiPublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.LoadBalancer,
				LoadBalancer: &hyperv1.LoadBalancerPublishingStrategy{
					Hostname: hostname,
				},
			},

			expectedServices: []corev1.Service{
				kasPublicService(withCrossZoneAnnotation, withLoadBalancerSourceRanges),
				kasPrivateService(withCrossZoneAnnotation),
			},
		},
		{
			name:           "When private cluster uses LoadBalancer, it should create ClusterIP and private LB services",
			endpointAccess: hyperv1.Private,
			apiPublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.LoadBalancer,
				LoadBalancer: &hyperv1.LoadBalancerPublishingStrategy{
					Hostname: hostname,
				},
			},

			expectedServices: []corev1.Service{
				kasPublicService(func(s *corev1.Service) {
					s.Spec.Type = corev1.ServiceTypeClusterIP
					delete(s.Annotations, "external-dns.alpha.kubernetes.io/hostname")
				}),
				kasPrivateService(withCrossZoneAnnotation),
			},
		},
		{
			name:           "When public cluster uses Route, it should create ClusterIP service and routes",
			endpointAccess: hyperv1.Public,
			apiPublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.Route,
				Route: &hyperv1.RoutePublishingStrategy{
					Hostname: hostname,
				},
			},

			expectedServices: []corev1.Service{
				kasPublicService(func(s *corev1.Service) {
					s.Spec.Type = corev1.ServiceTypeClusterIP
					delete(s.Annotations, "external-dns.alpha.kubernetes.io/hostname")
					delete(s.Annotations, "service.beta.kubernetes.io/aws-load-balancer-type")
				}),
			},
			expectedRoutes: []routev1.Route{
				kasExternalPublicRoute,
				kasInternalRoute,
			},
		},
		{
			name:           "When public and private cluster uses Route, it should create ClusterIP service and routes",
			endpointAccess: hyperv1.PublicAndPrivate,
			apiPublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.Route,
				Route: &hyperv1.RoutePublishingStrategy{
					Hostname: hostname,
				},
			},

			expectedServices: []corev1.Service{
				kasPublicService(func(s *corev1.Service) {
					s.Spec.Type = corev1.ServiceTypeClusterIP
					delete(s.Annotations, "external-dns.alpha.kubernetes.io/hostname")
					delete(s.Annotations, "service.beta.kubernetes.io/aws-load-balancer-type")
				}),
			},
			expectedRoutes: []routev1.Route{
				kasExternalPublicRoute,
				kasInternalRoute,
			},
		},
		{
			name:           "When private cluster uses Route, it should create ClusterIP service and private routes",
			endpointAccess: hyperv1.Private,
			apiPublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.Route,
				Route: &hyperv1.RoutePublishingStrategy{
					Hostname: hostname,
				},
			},

			expectedServices: []corev1.Service{
				kasPublicService(func(s *corev1.Service) {
					s.Spec.Type = corev1.ServiceTypeClusterIP
					delete(s.Annotations, "external-dns.alpha.kubernetes.io/hostname")
					delete(s.Annotations, "service.beta.kubernetes.io/aws-load-balancer-type")
				}),
			},
			expectedRoutes: []routev1.Route{
				kasInternalRoute,
				kasExternalPrivateRoute,
			},
		},
		{
			name:           "When Route strategy is private with no hostname, it should delete obsolete routes and create only internal route",
			endpointAccess: hyperv1.Private,
			apiPublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: hyperv1.Route,
			},
			existingObjects: []client.Object{
				cpomanifests.KubeAPIServerExternalPublicRoute(targetNamespace),
				cpomanifests.KubeAPIServerExternalPrivateRoute(targetNamespace),
			},

			expectedServices: []corev1.Service{
				kasPublicService(func(s *corev1.Service) {
					s.Spec.Type = corev1.ServiceTypeClusterIP
					delete(s.Annotations, "external-dns.alpha.kubernetes.io/hostname")
					delete(s.Annotations, "service.beta.kubernetes.io/aws-load-balancer-type")
				}),
			},
			expectedRoutes: []routev1.Route{
				kasInternalRoute,
			},
		},
	}
	for _, tc := range testsCases {
		t.Run(tc.name, func(t *testing.T) {
			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: targetNamespace,
					Name:      "test",
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Networking: hyperv1.ClusterNetworking{
						APIServer: &hyperv1.APIServerNetworking{
							Port:              &apiPort,
							AllowedCIDRBlocks: allowCIDR,
						},
					},
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							EndpointAccess: tc.endpointAccess,
						},
					},
					Services: []hyperv1.ServicePublishingStrategyMapping{{
						Service:                   hyperv1.APIServer,
						ServicePublishingStrategy: tc.apiPublishingStrategy,
					}},
				},
			}

			ctx := context.Background()

			clientBuilder := fake.NewClientBuilder().WithScheme(api.Scheme)
			if len(tc.existingObjects) > 0 {
				clientBuilder = clientBuilder.WithObjects(tc.existingObjects...)
			}
			fakeClient := clientBuilder.Build()
			r := NewReconciler(fakeClient, testIngressDomain)

			if err := r.reconcileAPIServerService(ctx, hcp, controllerutil.CreateOrUpdate); err != nil {
				t.Fatalf("reconcileAPIServerService failed: %v", err)
			}

			var actualServices corev1.ServiceList
			if err := fakeClient.List(ctx, &actualServices); err != nil {
				t.Fatalf("failed to list services: %v", err)
			}
			if actualServices.Items == nil {
				actualServices.Items = []corev1.Service{}
			}

			expectedServices := tc.expectedServices
			if expectedServices == nil {
				expectedServices = []corev1.Service{}
			}
			if diff := testutil.MarshalYamlAndDiff(&actualServices, &corev1.ServiceList{Items: expectedServices}, t); diff != "" {
				t.Errorf("actual services differ from expected: %s", diff)
			}

			var actualRoutes routev1.RouteList
			if err := fakeClient.List(ctx, &actualRoutes); err != nil {
				t.Fatalf("failed to list routes: %v", err)
			}
			if actualRoutes.Items == nil {
				actualRoutes.Items = []routev1.Route{}
			}
			expectedRoutes := tc.expectedRoutes
			if expectedRoutes == nil {
				expectedRoutes = []routev1.Route{}
			}
			if diff := testutil.MarshalYamlAndDiff(&actualRoutes, &routev1.RouteList{Items: expectedRoutes}, t); diff != "" {
				t.Errorf("actual routes differ from expected: %s", diff)
			}
		})
	}

	t.Run("When deterministic LB IP fields are set, it should wire them to the right Services", testReconcileAPIServerServiceDeterministicLBIPWiring)
	t.Run("When a private cluster gains a public endpoint, it should move the address to the public Service", testReconcileAPIServerServiceWhenAPrivateClusterGainsAPublicEndpointItShouldMoveTheAddressToThePublicService)
}

func TestReconcileHCPRouterServices(t *testing.T) {
	const namespace = "test-ns"
	publicService := func(m ...func(*corev1.Service)) *corev1.Service {
		svc := corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "router",
				Namespace: namespace,
				Annotations: map[string]string{
					"service.beta.kubernetes.io/aws-load-balancer-type":   "nlb",
					"service.beta.kubernetes.io/aws-load-balancer-scheme": "internet-facing",
				},
				Labels: map[string]string{"app": "private-router"},
			},
			Spec: corev1.ServiceSpec{
				Type:     corev1.ServiceTypeLoadBalancer,
				Selector: map[string]string{"app": "private-router"},
				Ports: []corev1.ServicePort{
					{Name: "https", Port: 443, TargetPort: intstr.FromString("https"), Protocol: corev1.ProtocolTCP},
				},
			},
		}

		for _, m := range m {
			m(&svc)
		}
		return &svc
	}
	privateService := func(m ...func(*corev1.Service)) *corev1.Service {
		return publicService(append(m, func(s *corev1.Service) {
			s.Name = "private-router"
			s.Annotations["service.beta.kubernetes.io/aws-load-balancer-internal"] = "true"
			delete(s.Annotations, "service.beta.kubernetes.io/aws-load-balancer-scheme")
		})...)
	}
	withCrossZoneAnnotation := func(svc *corev1.Service) {
		svc.Annotations["service.beta.kubernetes.io/aws-load-balancer-cross-zone-load-balancing-enabled"] = "true"
		svc.Annotations["service.beta.kubernetes.io/aws-load-balancer-attributes"] = "load_balancing.cross_zone.enabled=true"
	}
	tests := []struct {
		name                         string
		endpointAccess               hyperv1.AWSEndpointAccessType
		exposeAPIServerThroughRouter bool
		existingObjects              []client.Object
		expectedServices             []corev1.Service
		setupEnv                     func(t *testing.T)
		hcpModifier                  func(*hyperv1.HostedControlPlane)
	}{
		{
			name:                         "When public HCP uses Route, it should create public router LB service",
			endpointAccess:               hyperv1.Public,
			exposeAPIServerThroughRouter: true,
			expectedServices: []corev1.Service{
				*publicService(),
			},
		},
		{
			name:                         "When public and private HCP uses Route, it should create both router LB services",
			endpointAccess:               hyperv1.PublicAndPrivate,
			exposeAPIServerThroughRouter: true,
			expectedServices: []corev1.Service{
				*privateService(withCrossZoneAnnotation),
				*publicService(withCrossZoneAnnotation),
			},
		},
		{
			name:                         "When private HCP uses Route, it should create private router LB service only",
			endpointAccess:               hyperv1.Private,
			exposeAPIServerThroughRouter: true,
			expectedServices: []corev1.Service{
				*privateService(withCrossZoneAnnotation),
			},
		},
		{
			name:                         "When switching to private, it should remove public router LB service",
			endpointAccess:               hyperv1.Private,
			exposeAPIServerThroughRouter: true,
			existingObjects:              []client.Object{publicService(), privateService()},
			expectedServices: []corev1.Service{
				*privateService(withCrossZoneAnnotation),
			},
		},
		{
			name:                         "When switching to public, it should remove private router LB service",
			endpointAccess:               hyperv1.Public,
			exposeAPIServerThroughRouter: true,
			existingObjects:              []client.Object{privateService()},
			expectedServices: []corev1.Service{
				*publicService(),
			},
		},
		{
			name:                         "When public and private cluster not using Route, it should remove public router LB service",
			endpointAccess:               hyperv1.PublicAndPrivate,
			exposeAPIServerThroughRouter: false,
			existingObjects:              []client.Object{publicService()},
			expectedServices: []corev1.Service{
				*privateService(withCrossZoneAnnotation),
			},
		},
		{
			name:                         "When public cluster not using Route, it should not create router LB services",
			endpointAccess:               hyperv1.Public,
			exposeAPIServerThroughRouter: false,
			expectedServices:             nil,
		},
		{
			name:                         "When ARO with Swift annotation fallback it should create only a ClusterIP private router service",
			endpointAccess:               hyperv1.Public,
			exposeAPIServerThroughRouter: true,
			expectedServices: []corev1.Service{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "private-router",
						Namespace: namespace,
						Labels:    map[string]string{"app": "private-router"},
					},
					Spec: corev1.ServiceSpec{
						Type:     corev1.ServiceTypeClusterIP,
						Selector: map[string]string{"app": "private-router"},
						Ports: []corev1.ServicePort{
							{
								Name:       "https",
								Port:       443,
								TargetPort: intstr.FromString("https"),
								Protocol:   corev1.ProtocolTCP,
							},
						},
					},
				},
			},
			setupEnv: func(t *testing.T) {
				t.Setenv("MANAGED_SERVICE", hyperv1.AroHCP)
			},
			hcpModifier: func(hcp *hyperv1.HostedControlPlane) {
				hcp.Spec.Platform.Type = hyperv1.AzurePlatform
				hcp.Spec.Platform.AWS = nil
				hcp.Annotations = map[string]string{
					hyperv1.SwiftPodNetworkInstanceAnnotation: "swift-network-instance",
				}
			},
		},
		{
			name:                         "When ARO with Swift API fields it should create only a ClusterIP private router service",
			endpointAccess:               hyperv1.Public,
			exposeAPIServerThroughRouter: true,
			expectedServices: []corev1.Service{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "private-router",
						Namespace: namespace,
						Labels:    map[string]string{"app": "private-router"},
					},
					Spec: corev1.ServiceSpec{
						Type:     corev1.ServiceTypeClusterIP,
						Selector: map[string]string{"app": "private-router"},
						Ports: []corev1.ServicePort{
							{
								Name:       "https",
								Port:       443,
								TargetPort: intstr.FromString("https"),
								Protocol:   corev1.ProtocolTCP,
							},
						},
					},
				},
			},
			setupEnv: func(t *testing.T) {
				t.Setenv("MANAGED_SERVICE", hyperv1.AroHCP)
			},
			hcpModifier: func(hcp *hyperv1.HostedControlPlane) {
				hcp.Spec.Platform.Type = hyperv1.AzurePlatform
				hcp.Spec.Platform.AWS = nil
				hcp.Spec.Platform.Azure = &hyperv1.AzurePlatformSpec{
					Private: hyperv1.AzurePrivateSpec{
						Type: hyperv1.AzurePrivateTypeSwift,
						Swift: hyperv1.AzureSwiftSpec{
							PodNetworkInstance: "test-pni",
						},
					},
				}
			},
		},
		{
			name:                         "When ARO with both Swift annotation and API fields it should create only a ClusterIP private router service",
			endpointAccess:               hyperv1.Public,
			exposeAPIServerThroughRouter: true,
			expectedServices: []corev1.Service{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "private-router",
						Namespace: namespace,
						Labels:    map[string]string{"app": "private-router"},
					},
					Spec: corev1.ServiceSpec{
						Type:     corev1.ServiceTypeClusterIP,
						Selector: map[string]string{"app": "private-router"},
						Ports: []corev1.ServicePort{
							{
								Name:       "https",
								Port:       443,
								TargetPort: intstr.FromString("https"),
								Protocol:   corev1.ProtocolTCP,
							},
						},
					},
				},
			},
			setupEnv: func(t *testing.T) {
				t.Setenv("MANAGED_SERVICE", hyperv1.AroHCP)
			},
			hcpModifier: func(hcp *hyperv1.HostedControlPlane) {
				hcp.Spec.Platform.Type = hyperv1.AzurePlatform
				hcp.Spec.Platform.AWS = nil
				hcp.Annotations = map[string]string{
					hyperv1.SwiftPodNetworkInstanceAnnotation: "swift-network-instance",
				}
				hcp.Spec.Platform.Azure = &hyperv1.AzurePlatformSpec{
					Private: hyperv1.AzurePrivateSpec{
						Type: hyperv1.AzurePrivateTypeSwift,
						Swift: hyperv1.AzureSwiftSpec{
							PodNetworkInstance: "swift-network-instance",
						},
					},
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.setupEnv != nil {
				tc.setupEnv(t)
			}
			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hcp",
					Namespace: namespace,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							EndpointAccess: tc.endpointAccess,
						},
					},
				},
			}
			if tc.exposeAPIServerThroughRouter {
				hcp.Spec.Services = []hyperv1.ServicePublishingStrategyMapping{
					{
						Service: hyperv1.APIServer,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
							Type: hyperv1.Route,
							Route: &hyperv1.RoutePublishingStrategy{
								Hostname: "apiserver.example.com",
							},
						},
					},
				}
			}
			if tc.hcpModifier != nil {
				tc.hcpModifier(hcp)
			}

			ctx := context.Background()
			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(append(tc.existingObjects, hcp)...).Build()

			r := NewReconciler(c, testIngressDomain)

			if err := r.reconcileHCPRouterServices(ctx, hcp, controllerutil.CreateOrUpdate); err != nil {
				t.Fatalf("reconcileRouter failed: %v", err)
			}

			var services corev1.ServiceList
			if err := c.List(ctx, &services); err != nil {
				t.Fatalf("failed to list services: %v", err)
			}
			expectedServices := tc.expectedServices
			if expectedServices == nil {
				expectedServices = []corev1.Service{}
			}
			if services.Items == nil {
				services.Items = []corev1.Service{}
			}
			if diff := testutil.MarshalYamlAndDiff(&services, &corev1.ServiceList{Items: expectedServices}, t); diff != "" {
				t.Errorf("actual services differ from expected: %s", diff)
			}
		})
	}
}

type fakeMessageCollector struct {
	msg string
}

func (c *fakeMessageCollector) ErrorMessages(resource client.Object) ([]string, error) {
	return []string{c.msg}, nil
}

var _ events.MessageCollector = &fakeMessageCollector{}

func TestReconcileRouterServiceStatus(t *testing.T) {
	t.Parallel()
	const namespace = "test-ns"
	const svcName = "test"
	tests := []struct {
		name         string
		svc          *corev1.Service
		expectedHost string
		expectMsg    bool
	}{
		{
			name: "When service does not exist, it should return empty host",
		},
		{
			name: "When service is not provisioned, it should return event message",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: namespace},
			},
			expectMsg: true,
		},
		{
			name: "When service has hostname ingress, it should return hostname",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: namespace},
				Status: corev1.ServiceStatus{
					LoadBalancer: corev1.LoadBalancerStatus{
						Ingress: []corev1.LoadBalancerIngress{
							{
								Hostname: "test.host",
							},
						},
					},
				},
			},
			expectedHost: "test.host",
		},
		{
			name: "When service has IP ingress, it should return IP address",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: namespace},
				Status: corev1.ServiceStatus{
					LoadBalancer: corev1.LoadBalancerStatus{
						Ingress: []corev1.LoadBalancerIngress{
							{
								IP: "1.2.3.4",
							},
						},
					},
				},
			},
			expectedHost: "1.2.3.4",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			existing := []client.Object{}
			if tc.svc != nil {
				existing = append(existing, tc.svc)
			}
			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(existing...).Build()

			r := NewReconciler(c, testIngressDomain)
			msgCollector := &fakeMessageCollector{msg: "test message"}
			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: svcName, Namespace: namespace},
			}
			host, needed, msg, err := r.reconcileRouterServiceStatus(ctx, svc, msgCollector)
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if !needed {
				t.Fatalf("unexpected, needed == false")
			}
			if host != tc.expectedHost {
				t.Errorf("unexpected host, actual: %s, expected: %s", host, tc.expectedHost)
			}
			if tc.expectMsg {
				if msg == "" {
					t.Errorf("did not get an event message")
				}
			} else {
				if len(msg) > 0 {
					t.Errorf("got unexpected event message")
				}
			}
		})
	}
}

func TestReconcileInternalRouterServiceStatus(t *testing.T) {
	testCases := []struct {
		name       string
		setup      func(t *testing.T)
		hcp        *hyperv1.HostedControlPlane
		wantNeeded bool
		wantHost   string
		wantMsg    string
	}{
		{
			name: "When ARO swift is enabled via annotation fallback, it should not need internal router",
			setup: func(t *testing.T) {
				t.Setenv("MANAGED_SERVICE", hyperv1.AroHCP)
			},
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-namespace",
					Annotations: map[string]string{
						hyperv1.SwiftPodNetworkInstanceAnnotation: "swift-network-instance",
					},
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
						Azure: &hyperv1.AzurePlatformSpec{
							Location: "eastus",
						},
					},
				},
			},
			wantNeeded: false,
		},
		{
			name: "When ARO swift is enabled via API field, it should not need internal router",
			setup: func(t *testing.T) {
				t.Setenv("MANAGED_SERVICE", hyperv1.AroHCP)
			},
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
						Azure: &hyperv1.AzurePlatformSpec{
							Location: "eastus",
							Private: hyperv1.AzurePrivateSpec{
								Type: hyperv1.AzurePrivateTypeSwift,
								Swift: hyperv1.AzureSwiftSpec{
									PodNetworkInstance: "swift-network-instance",
								},
							},
						},
					},
				},
			},
			wantNeeded: false,
		},
		{
			name: "When ARO swift is enabled via both annotation and API field, it should not need internal router",
			setup: func(t *testing.T) {
				t.Setenv("MANAGED_SERVICE", hyperv1.AroHCP)
			},
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-namespace",
					Annotations: map[string]string{
						hyperv1.SwiftPodNetworkInstanceAnnotation: "swift-network-instance",
					},
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
						Azure: &hyperv1.AzurePlatformSpec{
							Location: "eastus",
							Private: hyperv1.AzurePrivateSpec{
								Type: hyperv1.AzurePrivateTypeSwift,
								Swift: hyperv1.AzureSwiftSpec{
									PodNetworkInstance: "swift-network-instance",
								},
							},
						},
					},
				},
			},
			wantNeeded: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.setup != nil {
				tc.setup(t)
			}
			ctx := context.Background()
			c := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
			r := NewReconciler(c, testIngressDomain)

			host, needed, msg, err := r.reconcileInternalRouterServiceStatus(ctx, tc.hcp)
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if needed != tc.wantNeeded {
				t.Fatalf("unexpected needed, got %t want %t", needed, tc.wantNeeded)
			}
			if host != tc.wantHost {
				t.Fatalf("unexpected host, got %q want %q", host, tc.wantHost)
			}
			if msg != tc.wantMsg {
				t.Fatalf("unexpected message, got %q want %q", msg, tc.wantMsg)
			}
		})
	}
}

func TestReconcileOAuthService_AzureLoadBalancer(t *testing.T) {
	t.Parallel()
	targetNamespace := "test"
	apiPort := int32(config.KASSVCPort)
	ipFamilyPolicy := corev1.IPFamilyPolicyPreferDualStack

	ownerRef := metav1.OwnerReference{
		APIVersion:         "hypershift.openshift.io/v1beta1",
		Kind:               "HostedControlPlane",
		Name:               "test",
		Controller:         ptr.To(true),
		BlockOwnerDeletion: ptr.To(true),
	}

	testsCases := []struct {
		name     string
		topology hyperv1.AzureTopologyType
		wantILB  bool
	}{
		{
			name:     "When Azure public cluster uses OAuth LB, it should create LB service without ILB annotation",
			topology: hyperv1.AzureTopologyPublic,
			wantILB:  false,
		},
		{
			name:     "When Azure private cluster uses OAuth LB, it should create LB service with ILB annotation",
			topology: hyperv1.AzureTopologyPrivate,
			wantILB:  true,
		},
	}

	for _, tc := range testsCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: targetNamespace,
					Name:      "test",
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Networking: hyperv1.ClusterNetworking{
						APIServer: &hyperv1.APIServerNetworking{
							Port: &apiPort,
						},
					},
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
						Azure: &hyperv1.AzurePlatformSpec{
							Topology: tc.topology,
						},
					},
					Services: []hyperv1.ServicePublishingStrategyMapping{{
						Service: hyperv1.OAuthServer,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
							Type: hyperv1.LoadBalancer,
						},
					}},
				},
			}

			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
			r := NewReconciler(fakeClient, testIngressDomain)

			err := r.reconcileOAuthServerService(t.Context(), hcp, controllerutil.CreateOrUpdate)
			g.Expect(err).ToNot(HaveOccurred())

			svc := &corev1.Service{}
			err = fakeClient.Get(t.Context(), client.ObjectKeyFromObject(cpomanifests.OauthServerService(targetNamespace)), svc)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeLoadBalancer))
			g.Expect(svc.Spec.IPFamilyPolicy).To(Equal(&ipFamilyPolicy))
			g.Expect(svc.OwnerReferences).To(ContainElement(ownerRef))

			if tc.wantILB {
				g.Expect(svc.Annotations).To(HaveKeyWithValue(
					"service.beta.kubernetes.io/azure-load-balancer-internal", "true",
				))
			} else {
				g.Expect(svc.Annotations).ToNot(HaveKey(
					"service.beta.kubernetes.io/azure-load-balancer-internal",
				))
			}

			// LB strategy should not create any routes
			var routes routev1.RouteList
			err = fakeClient.List(t.Context(), &routes, client.InNamespace(targetNamespace))
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(routes.Items).To(BeEmpty())
		})
	}
}

// kasLoadBalancerWithDeterministicIP returns KAS LoadBalancer publishing
// strategies carrying deterministic LB IP configuration.
func kasLoadBalancerWithDeterministicIP(annotations map[string]string, lbClass string) []hyperv1.ServicePublishingStrategyMapping {
	services := kasServiceLoadBalancerOthersRoute()
	for i := range services {
		if services[i].Service != hyperv1.APIServer {
			continue
		}
		services[i].ServicePublishingStrategy.LoadBalancer = &hyperv1.LoadBalancerPublishingStrategy{
			ServiceAnnotations: annotations,
			LoadBalancerClass:  lbClass,
		}
	}
	return services
}

// testReconcileAPIServerServiceDeterministicLBIPWiring verifies which KAS
// Service receives the deterministic LB IP configuration. serviceAnnotations
// carry the address and belong only to the Service exposing the primary
// endpoint, while loadBalancerClass selects the provisioning controller and
// belongs to every LoadBalancer Service. It runs as a subtest of
// TestReconcileAPIServerService to keep the one-to-one test rule.
func testReconcileAPIServerServiceDeterministicLBIPWiring(t *testing.T) {
	t.Parallel()

	const addressAnnotation = "metallb.io/loadBalancerIPs"
	const lbClass = "metallb.io/metallb"

	testCases := []struct {
		name                     string
		endpointAccess           hyperv1.AWSEndpointAccessType
		wantPublicServiceType    corev1.ServiceType
		wantAddressOnPublic      bool
		wantAddressOnPrivate     bool
		wantClassOnPublic        bool
		wantPrivateServiceExists bool
	}{
		{
			name:                     "When the cluster is public, it should configure only the public Service",
			endpointAccess:           hyperv1.Public,
			wantPublicServiceType:    corev1.ServiceTypeLoadBalancer,
			wantAddressOnPublic:      true,
			wantClassOnPublic:        true,
			wantPrivateServiceExists: false,
		},
		{
			name:                     "When the cluster is private, it should configure only the private Service",
			endpointAccess:           hyperv1.Private,
			wantPublicServiceType:    corev1.ServiceTypeClusterIP,
			wantAddressOnPublic:      false,
			wantClassOnPublic:        false,
			wantAddressOnPrivate:     true,
			wantPrivateServiceExists: true,
		},
		{
			name:                     "When the cluster is public and private, it should put the address only on the public Service",
			endpointAccess:           hyperv1.PublicAndPrivate,
			wantPublicServiceType:    corev1.ServiceTypeLoadBalancer,
			wantAddressOnPublic:      true,
			wantClassOnPublic:        true,
			wantAddressOnPrivate:     false,
			wantPrivateServiceExists: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewGomegaWithT(t)

			hcp := withServices(
				withAWSEndpointAccess(baseAWSHCP(), tc.endpointAccess),
				kasLoadBalancerWithDeterministicIP(map[string]string{addressAnnotation: "10.1.1.100"}, lbClass),
			)

			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
			r := NewReconciler(fakeClient, testIngressDomain)
			g.Expect(r.reconcileAPIServerService(context.Background(), hcp, upsert.New(false).CreateOrUpdate)).To(Succeed())

			publicSvc := cpomanifests.KubeAPIServerService(testNamespace)
			g.Expect(fakeClient.Get(context.Background(), client.ObjectKeyFromObject(publicSvc), publicSvc)).To(Succeed())
			g.Expect(publicSvc.Spec.Type).To(Equal(tc.wantPublicServiceType))

			if tc.wantAddressOnPublic {
				g.Expect(publicSvc.Annotations).To(HaveKeyWithValue(addressAnnotation, "10.1.1.100"))
			} else {
				g.Expect(publicSvc.Annotations).NotTo(HaveKey(addressAnnotation))
			}
			if tc.wantClassOnPublic {
				g.Expect(publicSvc.Spec.LoadBalancerClass).To(HaveValue(Equal(lbClass)))
			} else {
				// Kubernetes rejects loadBalancerClass on a non-LoadBalancer Service.
				g.Expect(publicSvc.Spec.LoadBalancerClass).To(BeNil())
			}

			privateSvc := manifests.KubeAPIServerPrivateService(testNamespace)
			err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(privateSvc), privateSvc)
			if !tc.wantPrivateServiceExists {
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "private Service should not exist")
				return
			}
			g.Expect(err).NotTo(HaveOccurred())

			// The class applies to every LoadBalancer Service, the address does not.
			g.Expect(privateSvc.Spec.LoadBalancerClass).To(HaveValue(Equal(lbClass)))
			if tc.wantAddressOnPrivate {
				g.Expect(privateSvc.Annotations).To(HaveKeyWithValue(addressAnnotation, "10.1.1.100"))
			} else {
				g.Expect(privateSvc.Annotations).NotTo(HaveKey(addressAnnotation))
			}
		})
	}
}

// testReconcileAPIServerServiceWhenAPrivateClusterGainsAPublicEndpointItShouldMoveTheAddressToThePublicService
// covers the endpoint access transition: the private Service must release the
// address so the public one can claim it, otherwise both load balancers request
// the same address and one stays pending. It runs as a subtest of
// TestReconcileAPIServerService to keep the one-to-one test rule.
func testReconcileAPIServerServiceWhenAPrivateClusterGainsAPublicEndpointItShouldMoveTheAddressToThePublicService(t *testing.T) {
	t.Parallel()
	g := NewGomegaWithT(t)

	const addressAnnotation = "metallb.io/loadBalancerIPs"
	services := kasLoadBalancerWithDeterministicIP(map[string]string{addressAnnotation: "10.1.1.100"}, "metallb.io/metallb")

	fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
	r := NewReconciler(fakeClient, testIngressDomain)
	createOrUpdate := upsert.New(false).CreateOrUpdate
	ctx := context.Background()

	hcp := withServices(withAWSEndpointAccess(baseAWSHCP(), hyperv1.Private), services)
	g.Expect(r.reconcileAPIServerService(ctx, hcp, createOrUpdate)).To(Succeed())

	privateSvc := manifests.KubeAPIServerPrivateService(testNamespace)
	g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(privateSvc), privateSvc)).To(Succeed())
	g.Expect(privateSvc.Annotations).To(HaveKeyWithValue(addressAnnotation, "10.1.1.100"))

	hcp = withServices(withAWSEndpointAccess(baseAWSHCP(), hyperv1.PublicAndPrivate), services)
	g.Expect(r.reconcileAPIServerService(ctx, hcp, createOrUpdate)).To(Succeed())

	privateSvc = manifests.KubeAPIServerPrivateService(testNamespace)
	g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(privateSvc), privateSvc)).To(Succeed())
	g.Expect(privateSvc.Annotations).NotTo(HaveKey(addressAnnotation))

	publicSvc := cpomanifests.KubeAPIServerService(testNamespace)
	g.Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(publicSvc), publicSvc)).To(Succeed())
	g.Expect(publicSvc.Annotations).To(HaveKeyWithValue(addressAnnotation, "10.1.1.100"))
}

func TestCheckRouteAdmission(t *testing.T) {
	t.Parallel()

	admittedRoute := &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kube-apiserver-external",
			Namespace: testNamespace,
			Labels:    map[string]string{netutil.HCPRouteLabel: testNamespace},
		},
		Status: routev1.RouteStatus{
			Ingress: []routev1.RouteIngress{
				{
					Conditions: []routev1.RouteIngressCondition{
						{
							Type:   routev1.RouteAdmitted,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
		},
	}

	unadmittedRoute := &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "oauth",
			Namespace: testNamespace,
			Labels:    map[string]string{netutil.HCPRouteLabel: testNamespace},
		},
	}

	// unlabeledUnadmittedRoute simulates a default-router CP route (e.g.
	// konnectivity-server) that is owned by the HCP but does not carry
	// HCPRouteLabel because it is served by the management cluster's default
	// router rather than the HCP-specific router.
	unlabeledUnadmittedRoute := &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "konnectivity-server",
			Namespace: testNamespace,
			OwnerReferences: []metav1.OwnerReference{
				{Kind: "HostedControlPlane", Name: testClusterName},
			},
		},
		Status: routev1.RouteStatus{
			Ingress: []routev1.RouteIngress{
				{
					Conditions: []routev1.RouteIngressCondition{
						{
							Type:   routev1.RouteAdmitted,
							Status: corev1.ConditionFalse,
							Reason: "HostAlreadyClaimed",
						},
					},
				},
			},
		},
	}

	// nonCPRoute simulates a route in the HCP namespace that is NOT part of
	// the control plane (e.g. the KubeVirt default-ingress-passthrough-route
	// created by HCCO). It has neither HCPRouteLabel nor an HCP ownerReference
	// and must be excluded from the CheckRouteAdmission check.
	nonCPRoute := &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default-ingress-passthrough",
			Namespace: testNamespace,
		},
	}

	unadmittedInternalRoute := &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kube-apiserver-internal",
			Namespace: testNamespace,
			Labels: map[string]string{
				netutil.HCPRouteLabel:      testNamespace,
				netutil.InternalRouteLabel: "true",
			},
		},
	}

	testCases := []struct {
		name               string
		hcp                *hyperv1.HostedControlPlane
		needInternalRouter bool
		objects            []client.Object
		scheme             *runtime.Scheme
		interceptorFuncs   interceptor.Funcs
		expectedUnadmitted []string
		expectError        bool
	}{
		{
			name:               "When all routes are admitted, it should return no unadmitted routes",
			hcp:                withServices(baseAWSHCP(), allServicesRouteWithHostnames()),
			needInternalRouter: true,
			objects:            []client.Object{admittedRoute},
			expectedUnadmitted: nil,
		},
		{
			name:               "When an HCP-managed route has no ingress status, it should return the route name",
			hcp:                withServices(baseAWSHCP(), allServicesRouteWithHostnames()),
			needInternalRouter: true,
			objects:            []client.Object{admittedRoute, unadmittedRoute},
			expectedUnadmitted: []string{"oauth"},
		},
		{
			name:               "When a default-router route without HCPRouteLabel is rejected, it should return the route name in sorted order",
			hcp:                withServices(baseAWSHCP(), kasServiceLoadBalancerOthersRoute()),
			needInternalRouter: true,
			objects:            []client.Object{unadmittedRoute, unlabeledUnadmittedRoute},
			expectedUnadmitted: []string{"konnectivity-server", "oauth"},
		},
		{
			name: "When no service uses Route publishing strategy, it should skip route listing and succeed without Route CRD",
			hcp: withServices(baseAWSHCP(), []hyperv1.ServicePublishingStrategyMapping{
				{
					Service:                   hyperv1.APIServer,
					ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.LoadBalancer},
				},
				{
					Service:                   hyperv1.Konnectivity,
					ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.LoadBalancer},
				},
				{
					Service:                   hyperv1.OAuthServer,
					ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.LoadBalancer},
				},
				{
					Service:                   hyperv1.Ignition,
					ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.NodePort},
				},
			}),
			needInternalRouter: true,
			scheme:             runtime.NewScheme(),
			expectedUnadmitted: nil,
		},
		{
			name:               "When the management cluster does not have the Route CRD installed, it should return nil without error",
			hcp:                withServices(baseAWSHCP(), allServicesRouteWithHostnames()),
			needInternalRouter: true,
			interceptorFuncs: interceptor.Funcs{
				List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
					return &meta.NoKindMatchError{
						GroupKind:        schema.GroupKind{Group: "route.openshift.io", Kind: "Route"},
						SearchedVersions: []string{"v1"},
					}
				},
			},
			expectedUnadmitted: nil,
		},
		{
			name:               "When listing routes fails with a transient API error, it should return the error",
			hcp:                withServices(baseAWSHCP(), allServicesRouteWithHostnames()),
			needInternalRouter: true,
			interceptorFuncs: interceptor.Funcs{
				List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
					return fmt.Errorf("apiserver unavailable")
				},
			},
			expectError: true,
		},
		{
			name:               "When no internal router is needed, unadmitted internal routes should be skipped",
			hcp:                withServices(withAWSEndpointAccess(baseAWSHCP(), hyperv1.Public), allServicesRouteWithHostnames()),
			needInternalRouter: false,
			objects:            []client.Object{admittedRoute, unadmittedInternalRoute},
			expectedUnadmitted: nil,
		},
		{
			name:               "When internal router is needed, unadmitted internal routes should be reported",
			hcp:                withServices(withAWSEndpointAccess(baseAWSHCP(), hyperv1.PublicAndPrivate), allServicesRouteWithHostnames()),
			needInternalRouter: true,
			objects:            []client.Object{admittedRoute, unadmittedInternalRoute},
			expectedUnadmitted: []string{"kube-apiserver-internal"},
		},
		{
			name:               "When a non-control-plane route in the namespace is not admitted, it should be excluded",
			hcp:                withServices(baseAWSHCP(), allServicesRouteWithHostnames()),
			needInternalRouter: true,
			objects:            []client.Object{admittedRoute, nonCPRoute},
			expectedUnadmitted: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewGomegaWithT(t)

			scheme := tc.scheme
			if scheme == nil {
				scheme = api.Scheme
			}
			builder := fake.NewClientBuilder().
				WithScheme(scheme).
				WithInterceptorFuncs(tc.interceptorFuncs)
			if len(tc.objects) > 0 {
				objs := make([]client.Object, len(tc.objects))
				for i, obj := range tc.objects {
					objs[i] = obj.DeepCopyObject().(client.Object)
				}
				builder = builder.WithObjects(objs...)
			}
			r := NewReconciler(builder.Build(), testIngressDomain)

			notAdmitted, err := r.CheckRouteAdmission(t.Context(), tc.hcp, tc.needInternalRouter)
			if tc.expectError {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(notAdmitted).To(Equal(tc.expectedUnadmitted))
		})
	}
}

// The route status write must be versioned: when a status computed from an
// older version of a Route (e.g. one still carrying the console-operator's
// custom hostname and route-visibility=custom label) is written after the
// Route changed concurrently, it must conflict or re-read rather than
// silently landing the stale host on the newer object (external-dns
// publishes the admitted status host, so a stale customer hostname would
// otherwise be published until the next reconcile).
func TestAdmitHCPManagedRoutes_WhenTheRouteChangedConcurrently_ItShouldNeverWriteTheStaleHost(t *testing.T) {
	t.Parallel()

	const (
		externalRouterHost = "router-default.apps.example.com"
		customHost         = "custom.customer.example.com"
		platformHost       = "console.apps.example.com"
	)

	// consoleRoute builds the console Route as the console-operator shapes it:
	// at a custom hostname while route-visibility=custom is set, at the
	// platform hostname once the custom hostname is reverted.
	consoleRoute := func(host string, customLabel bool) *routev1.Route {
		labels := map[string]string{netutil.HCPRouteLabel: testNamespace}
		if customLabel {
			labels[hyperv1.RouteVisibilityLabel] = hyperv1.RouteVisibilityCustom
		}
		return &routev1.Route{
			ObjectMeta: metav1.ObjectMeta{
				Name:      manifests.ConsoleRouteName,
				Namespace: testNamespace,
				Labels:    labels,
			},
			Spec: routev1.RouteSpec{Host: host},
		}
	}

	newFakeClient := func(funcs interceptor.Funcs, objs ...client.Object) client.WithWatch {
		return fake.NewClientBuilder().
			WithScheme(api.Scheme).
			WithStatusSubresource(&routev1.Route{}).
			WithInterceptorFuncs(funcs).
			WithObjects(objs...).
			Build()
	}

	t.Run("when the listed Route is stale it should re-read and admit the current host", func(t *testing.T) {
		t.Parallel()
		g := NewGomegaWithT(t)

		// The reconciler's List serves a stale snapshot, as a lagging informer
		// cache would; the Get inside the versioned status write is live.
		var (
			staleList  *routev1.RouteList
			serveStale bool
		)
		c := newFakeClient(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if serveStale {
					list.(*routev1.RouteList).Items = staleList.Items
					return nil
				}
				return cl.List(ctx, list, opts...)
			},
		}, consoleRoute(customHost, true))

		// Capture the stale state (with its resourceVersion) as the cache serves it.
		staleList = &routev1.RouteList{}
		g.Expect(c.List(t.Context(), staleList)).To(Succeed())

		// Concurrently, the console-operator reverts spec.host to the platform
		// hostname and clears the route-visibility=custom label.
		current := staleList.Items[0].DeepCopy()
		current.Spec.Host = platformHost
		delete(current.Labels, hyperv1.RouteVisibilityLabel)
		g.Expect(c.Update(t.Context(), current)).To(Succeed())

		// From here on, the reconciler's view of the Route is stale.
		serveStale = true

		r := NewReconciler(c, testIngressDomain)
		g.Expect(r.AdmitHCPManagedRoutes(t.Context(), baseAWSHCP(), "", externalRouterHost)).To(Succeed())

		// The admitted status must carry the current (platform) host, never
		// the stale custom one.
		admitted := &routev1.Route{}
		g.Expect(c.Get(t.Context(), client.ObjectKey{Namespace: testNamespace, Name: manifests.ConsoleRouteName}, admitted)).To(Succeed())
		g.Expect(admitted.Status.Ingress).To(HaveLen(1))
		g.Expect(admitted.Status.Ingress[0].Host).To(Equal(platformHost))
		g.Expect(admitted.Status.Ingress[0].RouterCanonicalHostname).To(Equal(externalRouterHost))
		g.Expect(admitted.Status.Ingress[0].Conditions).To(HaveLen(1))
		g.Expect(admitted.Status.Ingress[0].Conditions[0].Status).To(Equal(corev1.ConditionTrue))
		g.Expect(admitted.Labels).ToNot(HaveKey(hyperv1.RouteVisibilityLabel))
	})

	t.Run("when the Route keeps changing it should conflict instead of writing the stale host", func(t *testing.T) {
		t.Parallel()
		g := NewGomegaWithT(t)

		// Both the reconciler's List and the status writer's Get serve the
		// stale snapshot, as a fully lagging cache would, so the status is
		// computed from an older version of the Route.
		var (
			staleRoute *routev1.Route
			serveStale bool
		)
		c := newFakeClient(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if serveStale {
					list.(*routev1.RouteList).Items = []routev1.Route{*staleRoute.DeepCopy()}
					return nil
				}
				return cl.List(ctx, list, opts...)
			},
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if serveStale {
					if route, ok := obj.(*routev1.Route); ok {
						*route = *staleRoute.DeepCopy()
						return nil
					}
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}, consoleRoute(customHost, true))

		// Capture the stale state (with its resourceVersion) as the cache serves it.
		staleRoute = &routev1.Route{}
		g.Expect(c.Get(t.Context(), client.ObjectKey{Namespace: testNamespace, Name: manifests.ConsoleRouteName}, staleRoute)).To(Succeed())

		// Concurrently, the console-operator reverts spec.host to the platform
		// hostname and clears the route-visibility=custom label.
		current := staleRoute.DeepCopy()
		current.Spec.Host = platformHost
		delete(current.Labels, hyperv1.RouteVisibilityLabel)
		g.Expect(c.Update(t.Context(), current)).To(Succeed())

		// From here on, the reconciler's view of the Route is stale.
		serveStale = true

		r := NewReconciler(c, testIngressDomain)
		err := r.AdmitHCPManagedRoutes(t.Context(), baseAWSHCP(), "", externalRouterHost)

		// The write computed from the older version must conflict, not
		// silently succeed.
		g.Expect(err).To(HaveOccurred())
		g.Expect(apierrors.IsConflict(err)).To(BeTrue())

		// And the stale host must never land on the newer object.
		stored := &routev1.Route{}
		g.Expect(c.Get(t.Context(), client.ObjectKey{Namespace: testNamespace, Name: manifests.ConsoleRouteName}, stored)).To(Succeed())
		for _, ing := range stored.Status.Ingress {
			g.Expect(ing.Host).ToNot(Equal(customHost))
		}
	})
}

func TestReconcileInfrastructureStatus(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                     string
		hcp                      *hyperv1.HostedControlPlane
		provisionRouterLB        bool
		provisionKASLB           bool
		interceptorFuncs         interceptor.Funcs
		expectedRouteNotAdmitted bool
		expectedRouteMsgContains string
	}{
		{
			name: "When router LoadBalancer is still provisioning, it should not report RouteNotAdmitted",
			hcp: withServices(
				withAWSEndpointAccess(baseAWSHCP(), hyperv1.Public),
				allServicesRouteWithHostnames(),
			),
			provisionRouterLB:        false,
			expectedRouteNotAdmitted: false,
		},
		{
			name: "When KAS LoadBalancer is still provisioning, it should not report RouteNotAdmitted",
			hcp: withServices(
				withAWSEndpointAccess(baseAWSHCP(), hyperv1.Public),
				kasServiceLoadBalancerOthersRoute(),
			),
			provisionKASLB:           false,
			expectedRouteNotAdmitted: false,
		},
		{
			name: "When LoadBalancer is provisioned, route hosts are not populated, and routes are not admitted, it should report RouteNotAdmitted",
			hcp: withServices(
				withAWSEndpointAccess(baseAWSHCP(), hyperv1.Public),
				[]hyperv1.ServicePublishingStrategyMapping{
					{
						Service:                   hyperv1.APIServer,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.LoadBalancer},
					},
					{
						Service:                   hyperv1.Konnectivity,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route},
					},
					{
						Service:                   hyperv1.OAuthServer,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route},
					},
					{
						Service:                   hyperv1.Ignition,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route},
					},
				},
			),
			provisionKASLB:           true,
			expectedRouteNotAdmitted: true,
			expectedRouteMsgContains: "Routes not admitted: konnectivity-server, oauth",
		},
		{
			name: "When infrastructure is already ready (IsReady=true) and routes are not admitted, it should not report RouteNotAdmitted",
			hcp: withServices(
				withAWSEndpointAccess(baseAWSHCP(), hyperv1.Public),
				allServicesRouteWithHostnames(),
			),
			provisionRouterLB:        true,
			expectedRouteNotAdmitted: false,
		},
		{
			name: "When infrastructure was previously ready but IsReady is transiently false during upgrade, it should not report RouteNotAdmitted",
			hcp: withConditions(
				withServices(
					withAWSEndpointAccess(baseAWSHCP(), hyperv1.Public),
					// KAS via LB (will be provisioned), routes via Route (no hostnames → IsReady=false).
					[]hyperv1.ServicePublishingStrategyMapping{
						{
							Service:                   hyperv1.APIServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.LoadBalancer},
						},
						{
							Service:                   hyperv1.Konnectivity,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route},
						},
						{
							Service:                   hyperv1.OAuthServer,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route},
						},
						{
							Service:                   hyperv1.Ignition,
							ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route},
						},
					},
				),
				// Simulate that InfrastructureReady was previously True (pre-upgrade steady state).
				metav1.Condition{
					Type:   string(hyperv1.InfrastructureReady),
					Status: metav1.ConditionTrue,
					Reason: hyperv1.AsExpectedReason,
				},
			),
			provisionKASLB:           true,
			expectedRouteNotAdmitted: false,
		},
		{
			name: "When infrastructure was previously ready and InfrastructureReady has already regressed to False, it should still not report RouteNotAdmitted",
			hcp: func() *hyperv1.HostedControlPlane {
				hcp := withConditions(
					withServices(
						withAWSEndpointAccess(baseAWSHCP(), hyperv1.Public),
						[]hyperv1.ServicePublishingStrategyMapping{
							{
								Service:                   hyperv1.APIServer,
								ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.LoadBalancer},
							},
							{
								Service:                   hyperv1.Konnectivity,
								ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route},
							},
							{
								Service:                   hyperv1.OAuthServer,
								ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route},
							},
							{
								Service:                   hyperv1.Ignition,
								ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route},
							},
						},
					),
					metav1.Condition{
						Type:   string(hyperv1.InfrastructureReady),
						Status: metav1.ConditionFalse,
						Reason: hyperv1.WaitingOnInfrastructureReadyReason,
					},
				)
				// Retained ControlPlaneEndpoint from prior InfrastructureReady=True state.
				hcp.Status.ControlPlaneEndpoint = hyperv1.APIEndpoint{
					Host: "kas.test.elb.amazonaws.com",
					Port: 6443,
				}
				return hcp
			}(),
			provisionKASLB:           true,
			expectedRouteNotAdmitted: false,
		},
		{
			name: "When listing routes fails with a transient error, it should not fail ReconcileInfrastructureStatus",
			hcp: withServices(
				withAWSEndpointAccess(baseAWSHCP(), hyperv1.Public),
				[]hyperv1.ServicePublishingStrategyMapping{
					{
						Service:                   hyperv1.APIServer,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.LoadBalancer},
					},
					{
						Service:                   hyperv1.Konnectivity,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route},
					},
					{
						Service:                   hyperv1.OAuthServer,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route},
					},
					{
						Service:                   hyperv1.Ignition,
						ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{Type: hyperv1.Route},
					},
				},
			),
			provisionKASLB: true,
			interceptorFuncs: interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*routev1.RouteList); ok {
						return fmt.Errorf("apiserver unavailable")
					}
					return c.List(ctx, list, opts...)
				},
			},
			expectedRouteNotAdmitted: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewGomegaWithT(t)
			ctx := t.Context()

			fakeClient := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithIndex(&corev1.Event{}, events.EventInvolvedObjectUIDField, func(obj client.Object) []string {
					return []string{string(obj.(*corev1.Event).InvolvedObject.UID)}
				}).
				WithInterceptorFuncs(tc.interceptorFuncs).
				Build()

			r := NewReconciler(fakeClient, testIngressDomain)
			g.Expect(r.ReconcileInfrastructure(ctx, tc.hcp, upsert.New(false).CreateOrUpdate)).To(Succeed())

			if tc.provisionRouterLB {
				g.Expect(simulateLBServiceProvisioned(ctx, fakeClient, cpomanifests.RouterPublicService(testNamespace), "router.test.elb.amazonaws.com")).To(Succeed())
			}
			if tc.provisionKASLB {
				g.Expect(simulateLBServiceProvisioned(ctx, fakeClient, cpomanifests.KubeAPIServerService(testNamespace), "kas.test.elb.amazonaws.com")).To(Succeed())
			}

			status, err := r.ReconcileInfrastructureStatus(ctx, tc.hcp)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(status.RouteNotAdmitted).To(Equal(tc.expectedRouteNotAdmitted))
			if tc.expectedRouteMsgContains != "" {
				g.Expect(status.RouteNotAdmittedMsg).To(ContainSubstring(tc.expectedRouteMsgContains))
			} else {
				g.Expect(status.RouteNotAdmittedMsg).To(BeEmpty())
			}
		})
	}
}

func TestReconcileConsoleRoutes(t *testing.T) {
	t.Parallel()

	gcpHCP := func(endpointAccess hyperv1.GCPEndpointAccessType) *hyperv1.HostedControlPlane {
		return &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: testClusterName, Namespace: testNamespace},
			Spec: hyperv1.HostedControlPlaneSpec{
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.GCPPlatform,
					GCP:  &hyperv1.GCPPlatformSpec{EndpointAccess: endpointAccess},
				},
			},
		}
	}

	// operandRoute builds a Route the console-operator created: plain, with no
	// HCP or visibility labels.
	operandRoute := func(name string) *routev1.Route {
		return &routev1.Route{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: routev1.RouteSpec{
				Host: name + ".example.com",
				To:   routev1.RouteTargetReference{Kind: "Service", Name: name},
			},
		}
	}

	// customHostRoute builds the console Route the console-operator created
	// while a custom hostname is active: spec.host carries the custom hostname
	// and the route-visibility=custom label is written atomically with it.
	customHostRoute := func(name string) *routev1.Route {
		route := operandRoute(name)
		route.Spec.Host = "custom.example.com"
		route.Labels = map[string]string{hyperv1.RouteVisibilityLabel: hyperv1.RouteVisibilityCustom}
		return route
	}

	t.Run("When the operand routes exist on a private HCP, it should label them private, internal and HCP-router", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		hcp := gcpHCP(hyperv1.GCPEndpointAccessPrivate)
		consoleRoute := operandRoute(manifests.ConsoleRouteName)
		// A stale annotation from a previous public period must not keep
		// publishing the platform hostname once external-dns can no longer
		// source the Route.
		consoleRoute.Annotations = map[string]string{hyperv1.ExternalDNSHostnameAnnotation: "console.example.com"}
		r := NewReconciler(fake.NewClientBuilder().
			WithScheme(api.Scheme).
			WithObjects(consoleRoute, operandRoute(manifests.DownloadsRouteName)).
			Build(), testIngressDomain)

		g.Expect(r.ReconcileConsoleRoutes(context.Background(), hcp, nil)).To(Succeed())

		for _, route := range []*routev1.Route{
			manifests.ConsoleRoute(testNamespace),
			manifests.DownloadsRoute(testNamespace),
		} {
			g.Expect(r.Client.Get(context.Background(), client.ObjectKeyFromObject(route), route)).To(Succeed())
			g.Expect(route.Labels).To(HaveKeyWithValue(netutil.HCPRouteLabel, testNamespace))
			g.Expect(route.Labels).To(HaveKeyWithValue(hyperv1.RouteVisibilityLabel, hyperv1.RouteVisibilityPrivate))
			g.Expect(route.Labels).To(HaveKeyWithValue(netutil.InternalRouteLabel, "true"))
			g.Expect(route.Annotations).ToNot(HaveKey(hyperv1.ExternalDNSHostnameAnnotation))
		}
	})

	// platformHostnames is the platform hostname map the hosted control plane
	// controller resolves with consoleoperator.ResolveConsoleOperandHostnames
	// for an HCP whose API endpoint is api.example.com (the infra package
	// cannot import the consoleoperator package: it would be an import cycle).
	platformHostnames := func() map[string]string {
		return map[string]string{
			manifests.ConsoleRouteName:   "console.example.com",
			manifests.DownloadsRouteName: "downloads.example.com",
		}
	}

	t.Run("When the operand routes exist on a PublicAndPrivate HCP, it should label them for the HCP router only", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		hcp := gcpHCP(hyperv1.GCPEndpointAccessPublicAndPrivate)
		// A KAS Route strategy with a hostname means dedicated DNS, which
		// labels the external routes for the HCP router.
		hcp.Spec.Services = []hyperv1.ServicePublishingStrategyMapping{{
			Service: hyperv1.APIServer,
			ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type:  hyperv1.Route,
				Route: &hyperv1.RoutePublishingStrategy{Hostname: testKASHostname},
			},
		}}
		r := NewReconciler(fake.NewClientBuilder().
			WithScheme(api.Scheme).
			WithObjects(operandRoute(manifests.ConsoleRouteName), operandRoute(manifests.DownloadsRouteName)).
			Build(), testIngressDomain)

		g.Expect(r.ReconcileConsoleRoutes(context.Background(), hcp, platformHostnames())).To(Succeed())

		// No custom hostname is active (the console-operator wrote no
		// visibility label): the Route itself publishes the platform record
		// and must stay visible to external-dns (no visibility label added
		// by the CPO, no annotation, no platform DNS service).
		route := manifests.ConsoleRoute(testNamespace)
		g.Expect(r.Client.Get(context.Background(), client.ObjectKeyFromObject(route), route)).To(Succeed())
		g.Expect(route.Labels).To(HaveKeyWithValue(netutil.HCPRouteLabel, testNamespace))
		g.Expect(route.Labels).ToNot(HaveKey(hyperv1.RouteVisibilityLabel))
		g.Expect(route.Labels).ToNot(HaveKey(netutil.InternalRouteLabel))
		g.Expect(route.Annotations).ToNot(HaveKey(hyperv1.ExternalDNSHostnameAnnotation))
		for _, svc := range []*corev1.Service{
			cpomanifests.ConsolePlatformExternalService(testNamespace),
			cpomanifests.DownloadsPlatformExternalService(testNamespace),
		} {
			err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(svc), svc)
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}
	})

	// admittedRoute admits the Route at a router canonical hostname, the way
	// the HCP router or the management cluster's router does.
	admittedRoute := func(route *routev1.Route) *routev1.Route {
		route.Status.Ingress = []routev1.RouteIngress{{
			Host:                    route.Spec.Host,
			RouterName:              "router",
			RouterCanonicalHostname: "router-default.apps.example.com",
			Conditions: []routev1.RouteIngressCondition{{
				Type:   routev1.RouteAdmitted,
				Status: corev1.ConditionTrue,
			}},
		}}
		return route
	}

	t.Run("When a custom hostname is active on a public HCP, it should publish the platform record from a service and leave the Route's label to the operator", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		hcp := gcpHCP(hyperv1.GCPEndpointAccessPublicAndPrivate)
		custom := admittedRoute(customHostRoute(manifests.ConsoleRouteName))
		r := NewReconciler(fake.NewClientBuilder().
			WithScheme(api.Scheme).
			WithObjects(custom, operandRoute(manifests.DownloadsRouteName)).
			Build(), testIngressDomain)

		g.Expect(r.ReconcileConsoleRoutes(context.Background(), hcp, platformHostnames())).To(Succeed())

		// The Route keeps serving the custom host for traffic and stays
		// hidden from external-dns (the custom label the console-operator
		// wrote atomically with the host; the CPO never touches it): the
		// platform never publishes the customer's custom hostname. It
		// carries no external-dns annotation either.
		route := manifests.ConsoleRoute(testNamespace)
		g.Expect(r.Client.Get(context.Background(), client.ObjectKeyFromObject(route), route)).To(Succeed())
		g.Expect(route.Spec.Host).To(Equal("custom.example.com"))
		g.Expect(route.Labels).To(HaveKeyWithValue(hyperv1.RouteVisibilityLabel, hyperv1.RouteVisibilityCustom))
		g.Expect(route.Annotations).ToNot(HaveKey(hyperv1.ExternalDNSHostnameAnnotation))

		// The platform record comes from the platform DNS service instead:
		// the platform hostname annotated, targeted at the admitting router's
		// canonical hostname. The downloads Route serves its platform hostname
		// and publishes it itself, so it needs no service.
		svc := cpomanifests.ConsolePlatformExternalService(testNamespace)
		g.Expect(r.Client.Get(context.Background(), client.ObjectKeyFromObject(svc), svc)).To(Succeed())
		g.Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeExternalName))
		g.Expect(svc.Spec.ExternalName).To(Equal("router-default.apps.example.com"))
		g.Expect(svc.Annotations).To(HaveKeyWithValue(hyperv1.ExternalDNSHostnameAnnotation, "console.example.com"))
		downloadsSvc := cpomanifests.DownloadsPlatformExternalService(testNamespace)
		err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(downloadsSvc), downloadsSvc)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())

		// Re-reconciling must not flap the label or the service: the CPO
		// reads the visibility label on public HCPs, it does not own it.
		resourceVersion := route.ResourceVersion
		g.Expect(r.ReconcileConsoleRoutes(context.Background(), hcp, platformHostnames())).To(Succeed())
		g.Expect(r.Client.Get(context.Background(), client.ObjectKeyFromObject(route), route)).To(Succeed())
		g.Expect(route.Labels).To(HaveKeyWithValue(hyperv1.RouteVisibilityLabel, hyperv1.RouteVisibilityCustom))
		g.Expect(route.ResourceVersion).To(Equal(resourceVersion))
	})

	t.Run("When the custom label is active but the Route is not admitted yet, it should wait for admission", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		hcp := gcpHCP(hyperv1.GCPEndpointAccessPublicAndPrivate)
		custom := customHostRoute(manifests.ConsoleRouteName)
		r := NewReconciler(fake.NewClientBuilder().
			WithScheme(api.Scheme).
			WithObjects(custom).
			Build(), testIngressDomain)

		g.Expect(r.ReconcileConsoleRoutes(context.Background(), hcp, platformHostnames())).To(Succeed())

		// The operator's label is already in place; the platform DNS service
		// waits for an admitted router canonical hostname to target (the
		// next reconcile after admission converges).
		route := manifests.ConsoleRoute(testNamespace)
		g.Expect(r.Client.Get(context.Background(), client.ObjectKeyFromObject(route), route)).To(Succeed())
		g.Expect(route.Labels).To(HaveKeyWithValue(hyperv1.RouteVisibilityLabel, hyperv1.RouteVisibilityCustom))
		svc := cpomanifests.ConsolePlatformExternalService(testNamespace)
		err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(svc), svc)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	t.Run("When the custom label is no longer active, it should remove the platform DNS service", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		hcp := gcpHCP(hyperv1.GCPEndpointAccessPublicAndPrivate)
		stale := operandRoute(manifests.ConsoleRouteName)
		staleSvc := cpomanifests.ConsolePlatformExternalService(testNamespace)
		staleSvc.Annotations = map[string]string{hyperv1.ExternalDNSHostnameAnnotation: "console.example.com"}
		staleSvc.Spec.Type = corev1.ServiceTypeExternalName
		staleSvc.Spec.ExternalName = "router-default.apps.example.com"
		r := NewReconciler(fake.NewClientBuilder().
			WithScheme(api.Scheme).
			WithObjects(stale, staleSvc).
			Build(), testIngressDomain)

		g.Expect(r.ReconcileConsoleRoutes(context.Background(), hcp, platformHostnames())).To(Succeed())

		// The console-operator removed the label (the Route host is the
		// platform hostname again), so the Route publishes the platform
		// record itself: no visibility label added by the CPO and no
		// service.
		route := manifests.ConsoleRoute(testNamespace)
		g.Expect(r.Client.Get(context.Background(), client.ObjectKeyFromObject(route), route)).To(Succeed())
		g.Expect(route.Labels).ToNot(HaveKey(hyperv1.RouteVisibilityLabel))
		svc := cpomanifests.ConsolePlatformExternalService(testNamespace)
		err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(svc), svc)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	t.Run("When a private HCP carries a custom hostname, it should keep the Route private and not create platform services", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		hcp := gcpHCP(hyperv1.GCPEndpointAccessPrivate)
		// Even if the console-operator labeled the Route custom (it must
		// not on private-only HCPs), the CPO owns the label there and
		// enforces private: the PSC path provides the DNS, never the public
		// platform services.
		custom := customHostRoute(manifests.ConsoleRouteName)
		r := NewReconciler(fake.NewClientBuilder().
			WithScheme(api.Scheme).
			WithObjects(custom).
			Build(), testIngressDomain)

		g.Expect(r.ReconcileConsoleRoutes(context.Background(), hcp, platformHostnames())).To(Succeed())

		route := manifests.ConsoleRoute(testNamespace)
		g.Expect(r.Client.Get(context.Background(), client.ObjectKeyFromObject(route), route)).To(Succeed())
		g.Expect(route.Labels).To(HaveKeyWithValue(hyperv1.RouteVisibilityLabel, hyperv1.RouteVisibilityPrivate))
		svc := cpomanifests.ConsolePlatformExternalService(testNamespace)
		err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(svc), svc)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	t.Run("When a private HCP carries a stale platform DNS service, it should remove it", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		hcp := gcpHCP(hyperv1.GCPEndpointAccessPrivate)
		staleSvc := cpomanifests.ConsolePlatformExternalService(testNamespace)
		staleSvc.Annotations = map[string]string{hyperv1.ExternalDNSHostnameAnnotation: "console.example.com"}
		staleSvc.Spec.Type = corev1.ServiceTypeExternalName
		staleSvc.Spec.ExternalName = "router-default.apps.example.com"
		r := NewReconciler(fake.NewClientBuilder().
			WithScheme(api.Scheme).
			WithObjects(operandRoute(manifests.ConsoleRouteName), staleSvc).
			Build(), testIngressDomain)

		g.Expect(r.ReconcileConsoleRoutes(context.Background(), hcp, platformHostnames())).To(Succeed())

		// On private HCPs external-dns ignores the Routes and the PSC
		// ExternalName services provide the DNS, so a leftover public-path
		// service must not keep publishing a record.
		svc := cpomanifests.ConsolePlatformExternalService(testNamespace)
		err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(svc), svc)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	t.Run("When the platform hostname does not resolve on a public HCP, it should remove a stale annotation", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		hcp := gcpHCP(hyperv1.GCPEndpointAccessPublicAndPrivate)
		stale := operandRoute(manifests.ConsoleRouteName)
		stale.Annotations = map[string]string{hyperv1.ExternalDNSHostnameAnnotation: "console.example.com"}
		r := NewReconciler(fake.NewClientBuilder().
			WithScheme(api.Scheme).
			WithObjects(stale).
			Build(), testIngressDomain)

		g.Expect(r.ReconcileConsoleRoutes(context.Background(), hcp, nil)).To(Succeed())

		route := manifests.ConsoleRoute(testNamespace)
		g.Expect(r.Client.Get(context.Background(), client.ObjectKeyFromObject(route), route)).To(Succeed())
		g.Expect(route.Annotations).ToNot(HaveKey(hyperv1.ExternalDNSHostnameAnnotation))
	})

	t.Run("When the operand routes carry stale labels, it should remove them but never touch the visibility label", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		hcp := gcpHCP(hyperv1.GCPEndpointAccessPublicAndPrivate)
		stale := operandRoute(manifests.ConsoleRouteName)
		stale.Labels = map[string]string{
			netutil.HCPRouteLabel:        testNamespace,
			hyperv1.RouteVisibilityLabel: hyperv1.RouteVisibilityCustom,
			netutil.InternalRouteLabel:   "true",
		}
		r := NewReconciler(fake.NewClientBuilder().
			WithScheme(api.Scheme).
			WithObjects(stale).
			Build(), testIngressDomain)

		g.Expect(r.ReconcileConsoleRoutes(context.Background(), hcp, platformHostnames())).To(Succeed())

		route := manifests.ConsoleRoute(testNamespace)
		g.Expect(r.Client.Get(context.Background(), client.ObjectKeyFromObject(route), route)).To(Succeed())
		g.Expect(route.Labels).ToNot(HaveKey(netutil.HCPRouteLabel))
		g.Expect(route.Labels).ToNot(HaveKey(netutil.InternalRouteLabel))
		// The visibility label is the console-operator's on public HCPs;
		// removing it is its job, never the CPO's.
		g.Expect(route.Labels).To(HaveKeyWithValue(hyperv1.RouteVisibilityLabel, hyperv1.RouteVisibilityCustom))
	})

	t.Run("When the operand routes do not exist yet, it should not error", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		hcp := gcpHCP(hyperv1.GCPEndpointAccessPrivate)
		r := NewReconciler(fake.NewClientBuilder().WithScheme(api.Scheme).Build(), testIngressDomain)

		g.Expect(r.ReconcileConsoleRoutes(context.Background(), hcp, platformHostnames())).To(Succeed())
	})
}
