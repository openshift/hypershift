package router

import (
	"fmt"
	"os"
	"strings"
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/control-plane-operator/featuregates"
	"github.com/openshift/hypershift/hypershift-operator/controllers/manifests/ignitionserver"
	cpomanifests "github.com/openshift/hypershift/pkg/manifests/cpo"
	"github.com/openshift/hypershift/support/api"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/netutil"
	"github.com/openshift/hypershift/support/testutil"

	configv1 "github.com/openshift/api/config/v1"
	routev1 "github.com/openshift/api/route/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// The console backend resolution reads the process-wide ConsolePlacement
// feature gate, so enable it for the whole package like the operator does at
// startup when running the TechPreviewNoUpgrade feature set. Gate-off
// behavior is covered by TestEvaluateConsolePlacement in the consoleoperator
// package.
func TestMain(m *testing.M) {
	featuregates.ConfigureFeatureSet(string(configv1.TechPreviewNoUpgrade))
	os.Exit(m.Run())
}

func TestGenerateRouterConfig(t *testing.T) {
	const testNS = "test-ns"

	namedRoute := func(r *routev1.Route, mods ...func(*routev1.Route)) *routev1.Route {
		r.Labels = map[string]string{
			netutil.HCPRouteLabel: "test-ns-clustername",
		}
		for _, m := range mods {
			m(r)
		}
		return r
	}
	route := func(name string, mods ...func(*routev1.Route)) *routev1.Route {
		r := &routev1.Route{}
		r.Name = name
		r.Namespace = testNS
		return namedRoute(r, mods...)
	}
	withHost := func(host string) func(*routev1.Route) {
		return func(r *routev1.Route) {
			r.Spec.Host = host
		}
	}
	withSvc := func(svc string) func(*routev1.Route) {
		return func(r *routev1.Route) {
			r.Spec.To.Name = svc
			r.Spec.To.Kind = "Service"
		}
	}
	withPort := func(value int) func(*routev1.Route) {
		return func(r *routev1.Route) {
			r.Spec.Port = &routev1.RoutePort{
				TargetPort: intstr.FromInt(value),
			}
		}
	}

	buildRouteList := func() *routev1.RouteList {
		ignition := route(ignitionserver.Route("").Name, withHost("ignition-server.example.com"), withSvc("ignition-server-proxy"))
		konnectivity := namedRoute(manifests.KonnectivityServerRoute(testNS), withHost("konnectivity.example.com"), withSvc("konnectivity-server"))
		oauthInternal := namedRoute(manifests.OauthServerInternalRoute(testNS), withHost("oauth-internal.example.com"), withSvc("openshift-oauth"))
		oauthExternalPrivate := namedRoute(cpomanifests.OauthServerExternalPrivateRoute(testNS), withHost("oauth-private.example.com"), withSvc("openshift-oauth"))
		oauthExternalPublic := namedRoute(cpomanifests.OauthServerExternalPublicRoute(testNS), withHost("oauth-public.example.com"), withSvc("openshift-oauth"))
		metricsForwarder := route(manifests.MetricsForwarderRoute("").Name, withHost("metrics-forwarder.example.com"), withSvc("metrics-forwarder"), withPort(4000))
		kasPublic := namedRoute(cpomanifests.KubeAPIServerExternalPublicRoute(testNS), withHost("kube-apiserver-public.example.com"), withSvc("kube-apiserver"))
		kasPrivate := namedRoute(cpomanifests.KubeAPIServerExternalPrivateRoute(testNS), withSvc("kube-apiserver-private.example.com"), withSvc("kube-apiserver"))

		return &routev1.RouteList{
			Items: []routev1.Route{*ignition, *konnectivity, *oauthInternal, *oauthExternalPrivate, *oauthExternalPublic, *metricsForwarder, *kasPublic, *kasPrivate},
		}
	}

	buildSvcsNameToIP := func(routeList *routev1.RouteList) map[string]string {
		svcsNameToIP := make(map[string]string)
		i := 0
		for _, r := range routeList.Items {
			svcsNameToIP[r.Spec.To.Name] = fmt.Sprintf("0.0.0.%v", i)
			i++
		}
		return svcsNameToIP
	}

	t.Run("When using default config it should use port 8443", func(t *testing.T) {
		routeList := buildRouteList()
		svcsNameToIP := buildSvcsNameToIP(routeList)

		cfg, err := generateRouterConfig(routeList, svcsNameToIP, "", nil)
		if err != nil {
			t.Fatalf("Unexpected error: %v", err)
		}
		testutil.CompareWithFixture(t, cfg)
	})

	t.Run("When Azure KMS is configured it should include keyvault backend", func(t *testing.T) {
		routeList := buildRouteList()
		svcsNameToIP := buildSvcsNameToIP(routeList)

		cfg, err := generateRouterConfig(routeList, svcsNameToIP, "my-keyvault.vault.azure.net", nil)
		if err != nil {
			t.Fatalf("Unexpected error: %v", err)
		}
		testutil.CompareWithFixture(t, cfg)
	})

	t.Run("When the console is enabled it should proxy the console route", func(t *testing.T) {
		routeList := buildRouteList()
		svcsNameToIP := buildSvcsNameToIP(routeList)

		consoleBackend := &backendDesc{
			Name:                 "console",
			HostName:             "console.example.com",
			DestinationServiceIP: "10.0.0.42",
			DestinationPort:      consoleServicePort,
		}

		cfg, err := generateRouterConfig(routeList, svcsNameToIP, "", consoleBackend)
		if err != nil {
			t.Fatalf("Unexpected error: %v", err)
		}
		testutil.CompareWithFixture(t, cfg)
	})
}

func TestReconcileConsoleBackend(t *testing.T) {
	t.Parallel()

	const testNS = "test-ns"

	consoleService := func(clusterIP string) *corev1.Service {
		return &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: consoleServiceName, Namespace: testNS},
			Spec:       corev1.ServiceSpec{ClusterIP: clusterIP},
		}
	}

	// requestConsole opts into console placement without an explicit
	// hostname, so the console hostname is derived from the API endpoint.
	requestConsole := hyperv1.ConsoleConfig{ServingCertSecretName: "my-console-cert"}

	testCases := []struct {
		name        string
		hcp         *hyperv1.HostedControlPlane
		userVersion string
		objects     []client.Object
		expected    *backendDesc
		expectedErr string
	}{
		{
			name: "When console placement is not requested, it should return no backend",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNS},
				Spec:       hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform}},
				Status:     hyperv1.HostedControlPlaneStatus{ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "api.example.com"}},
			},
			userVersion: "9.9.9",
			objects:     []client.Object{consoleService("10.0.0.42")},
		},
		{
			name: "When the platform is not GCP, it should return no backend",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNS},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
					Console:  hyperv1.ConsoleConfig{Hostname: "console.example.com"},
				},
				Status: hyperv1.HostedControlPlaneStatus{ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "api.example.com"}},
			},
			userVersion: "9.9.9",
			objects:     []client.Object{consoleService("10.0.0.42")},
		},
		{
			name: "When the console capability is disabled, it should return no backend",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNS},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform:     hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
					Capabilities: &hyperv1.Capabilities{Disabled: []hyperv1.OptionalCapability{hyperv1.ConsoleCapability}},
					Console:      requestConsole,
				},
				Status: hyperv1.HostedControlPlaneStatus{ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "api.example.com"}},
			},
			userVersion: "9.9.9",
			objects:     []client.Object{consoleService("10.0.0.42")},
		},
		{
			name: "When the user release is below the version floor, it should return no backend",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNS},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
					Console:  hyperv1.ConsoleConfig{Hostname: "console.example.com"},
				},
				Status: hyperv1.HostedControlPlaneStatus{ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "api.example.com"}},
			},
			userVersion: "4.21.0",
			objects:     []client.Object{consoleService("10.0.0.42")},
		},
		{
			name: "When the API endpoint hostname cannot be mapped, it should return no backend without an error",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNS},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
					Console:  requestConsole,
				},
				Status: hyperv1.HostedControlPlaneStatus{ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "k8s-123.elb.amazonaws.com"}},
			},
			userVersion: "9.9.9",
		},
		{
			name: "When the console hostname cannot be derived yet, it should return no backend",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNS},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
					Console:  requestConsole,
				},
			},
			userVersion: "9.9.9",
		},
		{
			name: "When the console service does not exist yet, it should return no backend and no error",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNS},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
					Console:  requestConsole,
				},
				Status: hyperv1.HostedControlPlaneStatus{ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "api.example.com"}},
			},
			userVersion: "9.9.9",
		},
		{
			name: "When the console service has no ClusterIP yet, it should return no backend and no error",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNS},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
					Console:  requestConsole,
				},
				Status: hyperv1.HostedControlPlaneStatus{ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "api.example.com"}},
			},
			userVersion: "9.9.9",
			objects:     []client.Object{consoleService("")},
		},
		{
			name: "When the console is enabled and the service is ready, it should return the console backend",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNS},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
					Console:  hyperv1.ConsoleConfig{Hostname: "console.explicit.example.com"},
				},
				Status: hyperv1.HostedControlPlaneStatus{ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "api.example.com"}},
			},
			userVersion: "9.9.9",
			objects:     []client.Object{consoleService("10.0.0.42")},
			expected: &backendDesc{
				Name:                 "console",
				HostName:             "console.explicit.example.com",
				DestinationServiceIP: "10.0.0.42",
				DestinationPort:      consoleServicePort,
			},
		},
		{
			name: "When no hostname is set, it should derive the backend hostname from the API endpoint",
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNS},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
					Console:  requestConsole,
				},
				Status: hyperv1.HostedControlPlaneStatus{ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "api.example.com"}},
			},
			userVersion: "9.9.9",
			objects:     []client.Object{consoleService("10.0.0.42")},
			expected: &backendDesc{
				Name:                 "console",
				HostName:             "console.example.com",
				DestinationServiceIP: "10.0.0.42",
				DestinationPort:      consoleServicePort,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cpContext := component.WorkloadContext{
				Context:                  t.Context(),
				Client:                   fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.objects...).Build(),
				HCP:                      tc.hcp,
				UserReleaseImageProvider: testutil.FakeImageProvider(testutil.WithVersion(tc.userVersion)),
			}

			backend, err := reconcileConsoleBackend(cpContext)
			if tc.expectedErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tc.expectedErr)
				}
				if !strings.Contains(err.Error(), tc.expectedErr) {
					t.Fatalf("expected error containing %q, got %q", tc.expectedErr, err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if tc.expected == nil {
				if backend != nil {
					t.Fatalf("expected no backend, got %+v", backend)
				}
				return
			}
			if backend == nil {
				t.Fatalf("expected backend %+v, got nil", tc.expected)
			}
			if *backend != *tc.expected {
				t.Fatalf("expected backend %+v, got %+v", tc.expected, backend)
			}
		})
	}
}
