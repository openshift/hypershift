package router

import (
	"fmt"
	"strings"
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	consoleoperator "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/consoleoperator"
	"github.com/openshift/hypershift/hypershift-operator/controllers/manifests/ignitionserver"
	cpomanifests "github.com/openshift/hypershift/pkg/manifests/cpo"
	"github.com/openshift/hypershift/support/api"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/netutil"
	"github.com/openshift/hypershift/support/testutil"

	routev1 "github.com/openshift/api/route/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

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

		cfg, err := generateRouterConfig(routeList, svcsNameToIP, "")
		if err != nil {
			t.Fatalf("Unexpected error: %v", err)
		}
		testutil.CompareWithFixture(t, cfg)
	})

	t.Run("When Azure KMS is configured it should include keyvault backend", func(t *testing.T) {
		routeList := buildRouteList()
		svcsNameToIP := buildSvcsNameToIP(routeList)

		cfg, err := generateRouterConfig(routeList, svcsNameToIP, "my-keyvault.vault.azure.net")
		if err != nil {
			t.Fatalf("Unexpected error: %v", err)
		}
		testutil.CompareWithFixture(t, cfg)
	})

	t.Run("When the console route is ready it should proxy the console route", func(t *testing.T) {
		routeList := buildRouteList()
		console := route(consoleoperator.ConsoleRouteName, withHost("console.example.com"), withSvc(consoleoperator.ConsoleServiceName))
		routeList.Items = append(routeList.Items, *console)
		svcsNameToIP := buildSvcsNameToIP(routeList)
		svcsNameToIP[consoleoperator.ConsoleServiceName] = "10.0.0.42"

		cfg, err := generateRouterConfig(routeList, svcsNameToIP, "")
		if err != nil {
			t.Fatalf("Unexpected error: %v", err)
		}
		testutil.CompareWithFixture(t, cfg)
	})
}

func TestAdaptConfig(t *testing.T) {
	t.Parallel()

	const testNS = "test-ns"

	// consoleRoute builds the console Route the console-operator component
	// creates when console placement is enabled (HCP-router labeled); it is
	// the only route in the namespace, so no other backing Service is needed.
	consoleRoute := &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Name:      consoleoperator.ConsoleRouteName,
			Namespace: testNS,
			Labels:    map[string]string{netutil.HCPRouteLabel: testNS},
		},
		Spec: routev1.RouteSpec{
			Host: "console.example.com",
			To:   routev1.RouteTargetReference{Kind: "Service", Name: consoleoperator.ConsoleServiceName},
		},
	}

	consoleService := func(clusterIP string) *corev1.Service {
		return &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: consoleoperator.ConsoleServiceName, Namespace: testNS},
			Spec:       corev1.ServiceSpec{ClusterIP: clusterIP},
		}
	}

	testCases := []struct {
		name           string
		consoleService *corev1.Service
		expectConsole  bool
	}{
		{
			name:           "When the console service does not exist yet, it should generate the config without the console backend and no error",
			consoleService: nil,
		},
		{
			name:           "When the console service has no ClusterIP yet, it should generate the config without the console backend and no error",
			consoleService: consoleService(""),
		},
		{
			name:           "When the console service is ready, it should include the console backend",
			consoleService: consoleService("10.0.0.42"),
			expectConsole:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			objects := []client.Object{consoleRoute.DeepCopy()}
			if tc.consoleService != nil {
				objects = append(objects, tc.consoleService)
			}

			cpContext := component.WorkloadContext{
				Context: t.Context(),
				Client:  fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objects...).Build(),
				HCP: &hyperv1.HostedControlPlane{
					ObjectMeta: metav1.ObjectMeta{Namespace: testNS},
					Spec:       hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform}},
				},
			}

			cm := &corev1.ConfigMap{Data: map[string]string{}}
			if err := adaptConfig(cpContext, cm); err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			cfg := cm.Data[routerConfigKey]
			if cfg == "" {
				t.Fatal("expected the router config to be generated")
			}
			if tc.expectConsole {
				if !strings.Contains(cfg, "console.example.com") || !strings.Contains(cfg, "use_backend console") {
					t.Fatalf("expected the console backend in the config:\n%s", cfg)
				}
			} else if strings.Contains(cfg, "console.example.com") {
				t.Fatalf("expected no console backend in the config:\n%s", cfg)
			}
		})
	}
}
