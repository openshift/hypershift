package router

import (
	"fmt"
	"strings"
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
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

	"github.com/go-logr/logr"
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

		cfg, err := generateRouterConfig(logr.Discard(), routeList, svcsNameToIP, "")
		if err != nil {
			t.Fatalf("Unexpected error: %v", err)
		}
		testutil.CompareWithFixture(t, cfg)
	})

	t.Run("When Azure KMS is configured it should include keyvault backend", func(t *testing.T) {
		routeList := buildRouteList()
		svcsNameToIP := buildSvcsNameToIP(routeList)

		cfg, err := generateRouterConfig(logr.Discard(), routeList, svcsNameToIP, "my-keyvault.vault.azure.net")
		if err != nil {
			t.Fatalf("Unexpected error: %v", err)
		}
		testutil.CompareWithFixture(t, cfg)
	})

	t.Run("When the console and downloads routes are ready it should proxy them", func(t *testing.T) {
		routeList := buildRouteList()
		console := route(manifests.ConsoleRouteName, withHost("console.example.com"), withSvc(manifests.ConsoleServiceName))
		downloads := route(manifests.DownloadsRouteName, withHost("downloads.example.com"), withSvc(manifests.DownloadsServiceName))
		routeList.Items = append(routeList.Items, *console, *downloads)
		svcsNameToIP := buildSvcsNameToIP(routeList)
		svcsNameToIP[manifests.ConsoleServiceName] = "10.0.0.42"
		svcsNameToIP[manifests.DownloadsServiceName] = "10.0.0.43"

		cfg, err := generateRouterConfig(logr.Discard(), routeList, svcsNameToIP, "")
		if err != nil {
			t.Fatalf("Unexpected error: %v", err)
		}
		testutil.CompareWithFixture(t, cfg)

		// The console and downloads ACLs and use_backend rules must be
		// evaluated after every control-plane backend: the routes sort
		// before the control-plane routes by name, but a console ACL
		// evaluated first could shadow a control-plane backend on the same
		// SNI host.
		consoleIdx := strings.Index(cfg, "use_backend console if is_console")
		for _, controlPlane := range []string{
			"use_backend ignition if is_ignition",
			"use_backend konnectivity if is_konnectivity",
			"use_backend oauth_private if is_oauth_private",
			"use_backend oauth if is_oauth",
			"use_backend oauth_internal if is_oauth_internal",
			"use_backend metrics_forwarder if is_metrics_forwarder",
		} {
			if idx := strings.Index(cfg, controlPlane); idx < 0 || idx > consoleIdx {
				t.Fatalf("expected %q to be evaluated before the console backend in the config:\n%s", controlPlane, cfg)
			}
		}
	})

	t.Run("When the console route claims a control-plane SNI host it should skip the console backend", func(t *testing.T) {
		for _, collision := range []struct {
			name string
			host string
		}{
			{name: "oauth", host: "oauth-public.example.com"},
			{name: "api", host: "kube-apiserver-public.example.com"},
			{name: "ignition", host: "ignition-server.example.com"},
		} {
			t.Run("when the host is the "+collision.name+" host", func(t *testing.T) {
				routeList := buildRouteList()
				console := route(manifests.ConsoleRouteName, withHost(collision.host), withSvc(manifests.ConsoleServiceName))
				downloads := route(manifests.DownloadsRouteName, withHost("downloads.example.com"), withSvc(manifests.DownloadsServiceName))
				routeList.Items = append(routeList.Items, *console, *downloads)
				svcsNameToIP := buildSvcsNameToIP(routeList)
				svcsNameToIP[manifests.ConsoleServiceName] = "10.0.0.42"
				svcsNameToIP[manifests.DownloadsServiceName] = "10.0.0.43"

				cfg, err := generateRouterConfig(logr.Discard(), routeList, svcsNameToIP, "")
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}

				// The console backend must be absent: its Route claimed a
				// control-plane SNI hostname.
				if strings.Contains(cfg, "acl is_console") || strings.Contains(cfg, "use_backend console") || strings.Contains(cfg, "backend console") {
					t.Fatalf("expected no console backend claiming the %s host in the config:\n%s", collision.host, cfg)
				}
				// The downloads backend is unaffected and the control-plane
				// backend for the claimed host stays intact.
				if !strings.Contains(cfg, "use_backend downloads") {
					t.Fatalf("expected the downloads backend in the config:\n%s", cfg)
				}
				controlPlaneRule := "use_backend " + collision.name + " if is_" + collision.name
				if collision.name == "api" {
					// The kube-apiserver host is served by the default backend.
					controlPlaneRule = "default_backend kube_api"
				}
				if !strings.Contains(cfg, controlPlaneRule) {
					t.Fatalf("expected the %s control-plane backend to stay intact in the config:\n%s", collision.name, cfg)
				}
			})
		}
	})
}

func TestAdaptConfig(t *testing.T) {
	t.Parallel()

	const testNS = "test-ns"

	// operandRoutes builds the console and downloads Routes the
	// console-operator creates when console placement is enabled; they are
	// the only routes in the namespace, so no other backing Service is
	// needed.
	operandRoutes := func() []*routev1.Route {
		return []*routev1.Route{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:      manifests.ConsoleRouteName,
					Namespace: testNS,
					Labels:    map[string]string{netutil.HCPRouteLabel: testNS},
				},
				Spec: routev1.RouteSpec{
					Host: "console.example.com",
					To:   routev1.RouteTargetReference{Kind: "Service", Name: manifests.ConsoleServiceName},
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:      manifests.DownloadsRouteName,
					Namespace: testNS,
					Labels:    map[string]string{netutil.HCPRouteLabel: testNS},
				},
				Spec: routev1.RouteSpec{
					Host: "downloads.example.com",
					To:   routev1.RouteTargetReference{Kind: "Service", Name: manifests.DownloadsServiceName},
				},
			},
		}
	}

	operandService := func(name, clusterIP string) *corev1.Service {
		return &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS},
			Spec:       corev1.ServiceSpec{ClusterIP: clusterIP},
		}
	}

	testCases := []struct {
		name             string
		consoleService   *corev1.Service
		downloadsService *corev1.Service
		expectConsole    bool
		expectDownloads  bool
	}{
		{
			name: "When the operand services do not exist yet, it should generate the config without the console backends and no error",
		},
		{
			name:             "When the operand services have no ClusterIP yet, it should generate the config without the console backends and no error",
			consoleService:   operandService(manifests.ConsoleServiceName, ""),
			downloadsService: operandService(manifests.DownloadsServiceName, ""),
		},
		{
			name:           "When only the console service is ready, it should include only the console backend",
			consoleService: operandService(manifests.ConsoleServiceName, "10.0.0.42"),
			expectConsole:  true,
		},
		{
			name:             "When the operand services are ready, it should include both backends",
			consoleService:   operandService(manifests.ConsoleServiceName, "10.0.0.42"),
			downloadsService: operandService(manifests.DownloadsServiceName, "10.0.0.43"),
			expectConsole:    true,
			expectDownloads:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var objects []client.Object
			for _, route := range operandRoutes() {
				objects = append(objects, route.DeepCopy())
			}
			for _, svc := range []*corev1.Service{tc.consoleService, tc.downloadsService} {
				if svc != nil {
					objects = append(objects, svc)
				}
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
			if tc.expectDownloads {
				if !strings.Contains(cfg, "downloads.example.com") || !strings.Contains(cfg, "use_backend downloads") {
					t.Fatalf("expected the downloads backend in the config:\n%s", cfg)
				}
			} else if strings.Contains(cfg, "downloads.example.com") {
				t.Fatalf("expected no downloads backend in the config:\n%s", cfg)
			}
		})
	}
}
