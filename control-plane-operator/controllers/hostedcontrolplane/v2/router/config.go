package router

import (
	"bytes"
	_ "embed"
	"fmt"
	"sort"
	"strings"
	"text/template"

	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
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
	"k8s.io/apimachinery/pkg/util/sets"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/go-logr/logr"
)

const routerConfigKey = "haproxy.cfg"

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
			if manifests.IsConsoleOperandRoute(route.Name) && apierrors.IsNotFound(err) {
				// The console and downloads Services are created by the
				// console-operator operand, not by the CPO, so they may not
				// exist yet. Node bootstrap must never depend on the console:
				// the backends are simply left out and picked up by the
				// existing periodic requeue plus the config-hash rollout.
				continue
			}
			return err
		}
		if manifests.IsConsoleOperandRoute(route.Name) && (svc.Spec.ClusterIP == "" || svc.Spec.ClusterIP == "None") {
			continue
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

	routerConfig, err := generateRouterConfig(ctrl.LoggerFrom(cpContext), routeList, svcsNameToIP, keyVaultFQDN)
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

type byRouteName []routev1.Route

func (r byRouteName) Len() int           { return len(r) }
func (r byRouteName) Swap(i, j int)      { r[i], r[j] = r[j], r[i] }
func (r byRouteName) Less(i, j int) bool { return r[i].Name < r[j].Name }

// generateRouterConfig renders the HAProxy config from the HCP namespace's
// Routes. Console and downloads backends (the CPO-owned defaults and the
// console-operator's custom Routes) are always emitted after every
// control-plane backend and are skipped when their Route host collides with
// an SNI hostname owned by a control-plane route (see the loop body): the
// console Route host is guest-influenced, and HAProxy's ordered use_backend
// rules would otherwise let it hijack the cluster's auth or API traffic.
func generateRouterConfig(log logr.Logger, routeList *routev1.RouteList, svcsNameToIP map[string]string, keyVaultFQDN string) (string, error) {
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

	// SNI hostnames owned by control-plane routes. HAProxy evaluates the
	// use_backend rules in order and matches req_ssl_sni case-insensitively,
	// so a console or downloads backend claiming one of these hosts would
	// shadow the control-plane backend if it were evaluated first.
	ownedHosts := sets.New[string]()

	// First pass: the control-plane backends, and the SNI hostnames they
	// own. The console and downloads routes sort before most control-plane
	// route names, so the owned hosts must be collected in a separate pass
	// before the console backends are evaluated.
	for _, route := range routeList.Items {
		if _, hasHCPLabel := route.Labels[netutil.HCPRouteLabel]; !hasHCPLabel {
			// If the hypershift.openshift.io/hosted-control-plane label is not present,
			// then it means the route should be fulfilled by the management cluster's router.
			continue
		}
		if manifests.IsConsoleOperandRoute(route.Name) {
			continue
		}
		switch route.Name {
		case manifests.KubeAPIServerInternalRoute("").Name,
			cpomanifests.KubeAPIServerExternalPublicRoute("").Name,
			cpomanifests.KubeAPIServerExternalPrivateRoute("").Name:
			p.HasKubeAPI = true
			p.KASSVCPort = config.KASSVCPort
			p.KASDestinationServiceIP = svcsNameToIP["kube-apiserver"]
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
		default:
			continue
		}
		// Every control-plane backend above claims its Route host as an owned
		// SNI hostname the console operand routes must not shadow.
		ownedHosts.Insert(strings.ToLower(route.Spec.Host))
	}

	// Second pass: the console and downloads backends, appended after every
	// control-plane backend so their ACLs are never evaluated before a
	// control-plane ACL.
	for _, route := range routeList.Items {
		if _, hasHCPLabel := route.Labels[netutil.HCPRouteLabel]; !hasHCPLabel {
			continue
		}
		if !manifests.IsConsoleOperandRoute(route.Name) {
			continue
		}
		// The console operand Routes are the CPO-owned defaults (created when
		// console placement is enabled) and the console-operator's custom
		// Routes; their backends are added only when the operand's Services
		// have a ClusterIP (skipped in adaptConfig otherwise); the periodic
		// requeue plus the config-hash rollout pick them up once the Services
		// are ready.
		ip := svcsNameToIP[route.Spec.To.Name]
		if ip == "" {
			continue
		}
		// The Route host is guest-influenced (spec.console.hostname or a
		// derived name). A console or downloads Route must never claim an SNI
		// hostname owned by a control-plane route: skip the backend so the
		// control-plane backend stays authoritative for the host.
		if ownedHosts.Has(strings.ToLower(route.Spec.Host)) {
			log.Info("skipping the console operand route: its hostname is already owned by a control-plane route", "route", route.Name, "hostname", route.Spec.Host)
			continue
		}
		p.Backends = append(p.Backends, backendDesc{
			Name:                 route.Name,
			HostName:             route.Spec.Host,
			DestinationServiceIP: ip,
			DestinationPort:      manifests.ConsoleOperandServicePort,
		})
	}
	out := &bytes.Buffer{}
	if err := routerConfigTemplate.Execute(out, p); err != nil {
		return "", fmt.Errorf("failed to generate router config: %w", err)
	}
	return out.String(), nil
}
