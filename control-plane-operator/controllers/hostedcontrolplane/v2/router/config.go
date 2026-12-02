package router

import (
	"bytes"
	_ "embed"
	"fmt"
	"sort"
	"text/template"

	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/consoleoperator"
	"github.com/openshift/hypershift/control-plane-operator/featuregates"
	"github.com/openshift/hypershift/hypershift-operator/controllers/manifests/ignitionserver"
	cpomanifests "github.com/openshift/hypershift/pkg/manifests/cpo"
	"github.com/openshift/hypershift/support/azureutil"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/netutil"

	routev1 "github.com/openshift/api/route/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	routerConfigKey = "haproxy.cfg"

	// consoleServiceName is the ClusterIP Service the console-operator
	// creates for the console operand in the HCP namespace in placement mode;
	// it serves TLS on port 8443 (the operator rewrites the upstream 443->8443
	// service so the platform router can dial the ClusterIP directly).
	consoleServiceName = "console"
	consoleServicePort = int32(8443)
)

//go:embed router_config.template
var routerConfigTemplateStr string
var routerConfigTemplate *template.Template

func init() {
	var err error
	routerConfigTemplate, err = template.New("router-config").Parse(routerConfigTemplateStr)
	if err != nil {
		panic(err.Error())
	}
}

func adaptConfig(cpContext component.WorkloadContext, cm *corev1.ConfigMap) error {
	routeList := &routev1.RouteList{}
	if err := cpContext.Client.List(cpContext, routeList, client.InNamespace(cpContext.HCP.Namespace)); err != nil {
		return fmt.Errorf("failed to list routes: %w", err)
	}

	// reconcile the router's configuration
	svcsNameToIP := make(map[string]string)
	for _, route := range routeList.Items {
		svc := &corev1.Service{
			TypeMeta: metav1.TypeMeta{},
			ObjectMeta: metav1.ObjectMeta{
				Name:      route.Spec.To.Name,
				Namespace: cpContext.HCP.Namespace,
			},
		}
		if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(svc), svc); err != nil {
			return err
		}

		svcsNameToIP[route.Spec.To.Name] = svc.Spec.ClusterIP
	}

	var keyVaultFQDN string
	if azureutil.IsAroHCPByHCP(cpContext.HCP) && azureutil.IsPrivateKeyVault(cpContext.HCP) {
		kvFQDN, err := azureutil.GetKeyVaultFQDN(cpContext.HCP)
		if err != nil {
			return fmt.Errorf("failed to get Key Vault FQDN: %w", err)
		}
		keyVaultFQDN = kvFQDN
	}

	consoleBackend, err := reconcileConsoleBackend(cpContext)
	if err != nil {
		return err
	}

	routerConfig, err := generateRouterConfig(routeList, svcsNameToIP, keyVaultFQDN, consoleBackend)
	if err != nil {
		return err
	}
	cm.Data[routerConfigKey] = routerConfig
	return nil
}

// backendDesc describes one SNI-routed backend in the HAProxy config.
type backendDesc struct {
	Name                 string
	HostName             string
	DestinationServiceIP string
	DestinationPort      int32
}

// reconcileConsoleBackend resolves the console backend for the HAProxy
// config, or nil when the console is not served through the router. The
// gate is the shared console placement gate, so the router only proxies the
// console when the console-operator component runs; the router never
// terminates TLS, so the serving certificate is not resolved here.
//
// The console Service is created by the console-operator operand, not by
// the CPO, so it may not exist yet when the gate first passes. Node
// bootstrap must never depend on the console: when the Service is missing
// or has no ClusterIP yet, the console backend is simply left out and the
// existing periodic requeue plus the config-hash rollout pick it up once
// the Service is ready.
func reconcileConsoleBackend(cpContext component.WorkloadContext) (*backendDesc, error) {
	var placement consoleoperator.ConsolePlacement
	if consoleoperator.ConsolePlacementRequested(cpContext.HCP) {
		gateEnabled := featuregates.Gate().Enabled(featuregates.ConsolePlacement)
		placement = consoleoperator.EvaluateConsolePlacement(cpContext.HCP, cpContext.UserReleaseImageProvider.Version(), gateEnabled)
	}
	if !placement.Enabled {
		return nil, nil
	}

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      consoleServiceName,
			Namespace: cpContext.HCP.Namespace,
		},
	}
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(svc), svc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get the console service: %w", err)
	}
	if svc.Spec.ClusterIP == "" || svc.Spec.ClusterIP == "None" {
		return nil, nil
	}

	return &backendDesc{
		Name:                 "console",
		HostName:             placement.ConsoleHostname,
		DestinationServiceIP: svc.Spec.ClusterIP,
		DestinationPort:      consoleServicePort,
	}, nil
}

type byRouteName []routev1.Route

func (r byRouteName) Len() int           { return len(r) }
func (r byRouteName) Swap(i, j int)      { r[i], r[j] = r[j], r[i] }
func (r byRouteName) Less(i, j int) bool { return r[i].Name < r[j].Name }

func generateRouterConfig(routeList *routev1.RouteList, svcsNameToIP map[string]string, keyVaultFQDN string, consoleBackend *backendDesc) (string, error) {
	type templateParams struct {
		HasKubeAPI              bool
		KASSVCPort              int32
		KASDestinationServiceIP string
		Backends                []backendDesc
		HasPrivateKeyVault      bool
		KeyVaultFQDN            string
	}
	p := templateParams{}
	if keyVaultFQDN != "" {
		p.HasPrivateKeyVault = true
		p.KeyVaultFQDN = keyVaultFQDN
	}
	sort.Sort(byRouteName(routeList.Items))
	for _, route := range routeList.Items {
		if _, hasHCPLabel := route.Labels[netutil.HCPRouteLabel]; !hasHCPLabel {
			// If the hypershift.openshift.io/hosted-control-plane label is not present,
			// then it means the route should be fulfilled by the management cluster's router.
			continue
		}
		switch route.Name {
		case manifests.KubeAPIServerInternalRoute("").Name,
			cpomanifests.KubeAPIServerExternalPublicRoute("").Name,
			cpomanifests.KubeAPIServerExternalPrivateRoute("").Name:
			p.HasKubeAPI = true
			p.KASSVCPort = config.KASSVCPort
			p.KASDestinationServiceIP = svcsNameToIP["kube-apiserver"]
			continue
		case ignitionserver.Route("").Name:
			p.Backends = append(p.Backends, backendDesc{Name: "ignition", HostName: route.Spec.Host, DestinationServiceIP: svcsNameToIP[route.Spec.To.Name], DestinationPort: 443})
		case manifests.KonnectivityServerRoute("").Name:
			p.Backends = append(p.Backends, backendDesc{Name: "konnectivity", HostName: route.Spec.Host, DestinationServiceIP: svcsNameToIP[route.Spec.To.Name], DestinationPort: 8091})
		case cpomanifests.OauthServerExternalPrivateRoute("").Name:
			p.Backends = append(p.Backends, backendDesc{Name: "oauth_private", HostName: route.Spec.Host, DestinationServiceIP: svcsNameToIP[route.Spec.To.Name], DestinationPort: 6443})
		case cpomanifests.OauthServerExternalPublicRoute("").Name:
			p.Backends = append(p.Backends, backendDesc{Name: "oauth", HostName: route.Spec.Host, DestinationServiceIP: svcsNameToIP[route.Spec.To.Name], DestinationPort: 6443})
		case manifests.OauthServerInternalRoute("").Name:
			p.Backends = append(p.Backends, backendDesc{Name: "oauth_internal", HostName: route.Spec.Host, DestinationServiceIP: svcsNameToIP[route.Spec.To.Name], DestinationPort: 6443})
		case manifests.MetricsForwarderRoute("").Name:
			p.Backends = append(p.Backends, backendDesc{Name: "metrics_forwarder", HostName: route.Spec.Host, DestinationServiceIP: svcsNameToIP[route.Spec.To.Name], DestinationPort: route.Spec.Port.TargetPort.IntVal})
		case manifests.MetricsProxyRoute("").Name:
			p.Backends = append(p.Backends, backendDesc{Name: "metrics_proxy", HostName: route.Spec.Host, DestinationServiceIP: svcsNameToIP[route.Spec.To.Name], DestinationPort: 443})
		}
	}
	if consoleBackend != nil {
		p.Backends = append(p.Backends, *consoleBackend)
	}

	out := &bytes.Buffer{}
	if err := routerConfigTemplate.Execute(out, p); err != nil {
		return "", fmt.Errorf("failed to generate router config: %w", err)
	}
	return out.String(), nil
}
