package infra

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/ingress"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/kas"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/konnectivity"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/oapi"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/oauth"
	routerutil "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/router/util"
	cpomanifests "github.com/openshift/hypershift/pkg/manifests/cpo"
	"github.com/openshift/hypershift/support/config"
	"github.com/openshift/hypershift/support/events"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/netutil"
	"github.com/openshift/hypershift/support/reconcilerpolicy"
	"github.com/openshift/hypershift/support/statuspatching"
	"github.com/openshift/hypershift/support/upsert"

	routev1 "github.com/openshift/api/route/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/intstr"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type InfrastructureStatus struct {
	APIHost                 string
	APIPort                 int32
	OAuthEnabled            bool
	OAuthHost               string
	OAuthPort               int32
	KonnectivityHost        string
	KonnectivityPort        int32
	OpenShiftAPIHost        string
	OauthAPIServerHost      string
	PackageServerAPIAddress string
	Message                 string
	InternalHCPRouterHost   string
	NeedInternalRouter      bool
	ExternalHCPRouterHost   string
	NeedExternalRouter      bool

	// RouteNotAdmitted is true when one or more HCP-managed Routes have not been
	// admitted by the router (empty .status.ingress or Admitted=False).
	RouteNotAdmitted bool
	// RouteNotAdmittedMsg describes which routes are not admitted.
	RouteNotAdmittedMsg string
}

func (s InfrastructureStatus) IsReady() bool {
	isReady := len(s.APIHost) > 0 &&
		len(s.KonnectivityHost) > 0 &&
		s.APIPort > 0 &&
		s.KonnectivityPort > 0

	if s.OAuthEnabled {
		isReady = isReady && len(s.OAuthHost) > 0 && s.OAuthPort > 0
	}
	if s.NeedInternalRouter {
		isReady = isReady && len(s.InternalHCPRouterHost) > 0
	}
	if s.NeedExternalRouter {
		isReady = isReady && len(s.ExternalHCPRouterHost) > 0
	}
	return isReady
}

type Reconciler struct {
	Client               client.Client
	DefaultIngressDomain string
}

func NewReconciler(c client.Client, defaultIngressDomain string) *Reconciler {
	return &Reconciler{
		Client:               c,
		DefaultIngressDomain: defaultIngressDomain,
	}
}

func (r *Reconciler) ReconcileInfrastructure(ctx context.Context, hcp *hyperv1.HostedControlPlane, createOrUpdate upsert.CreateOrUpdateFN) error {
	if hcp.Spec.Services == nil {
		return fmt.Errorf("service publishing strategy undefined")
	}
	if err := r.reconcileAPIServerService(ctx, hcp, createOrUpdate); err != nil {
		return fmt.Errorf("failed to reconcile API server service: %w", err)
	}
	if err := r.reconcileKonnectivityServerService(ctx, hcp, createOrUpdate); err != nil {
		return fmt.Errorf("failed to reconcile Konnectivity server service: %w", err)
	}
	if reconcilerpolicy.HCPOAuthEnabled(hcp) {
		if err := r.reconcileOAuthServerService(ctx, hcp, createOrUpdate); err != nil {
			return fmt.Errorf("failed to reconcile OAuth server service: %w", err)
		}
		if err := r.reconcileOAuthAPIServerService(ctx, hcp, createOrUpdate); err != nil {
			return fmt.Errorf("failed to reconcile OpenShift OAuth api service: %w", err)
		}
	}
	if err := r.reconcileOpenshiftAPIServerService(ctx, hcp, createOrUpdate); err != nil {
		return fmt.Errorf("failed to reconcile OpenShift api service: %w", err)
	}
	if err := r.reconcileOLMPackageServerService(ctx, hcp, createOrUpdate); err != nil {
		return fmt.Errorf("failed to reconcile OLM PackageServer service: %w", err)
	}
	if err := r.reconcileHCPRouterServices(ctx, hcp, createOrUpdate); err != nil {
		return fmt.Errorf("failed to reconcile HCP router services: %w", err)
	}

	return nil
}

func (r *Reconciler) ReconcileInfrastructureStatus(ctx context.Context, hcp *hyperv1.HostedControlPlane) (InfrastructureStatus, error) {
	var (
		infraStatus InfrastructureStatus
		errs        []error
		err         error
		msg         string
		messages    []string
	)
	if infraStatus.APIHost, infraStatus.APIPort, msg, err = r.reconcileAPIServerServiceStatus(ctx, hcp); err != nil {
		errs = append(errs, err)
	}
	if len(msg) > 0 {
		messages = append(messages, msg)
	}
	if infraStatus.KonnectivityHost, infraStatus.KonnectivityPort, msg, err = r.reconcileKonnectivityServiceStatus(ctx, hcp); err != nil {
		errs = append(errs, err)
	}
	if len(msg) > 0 {
		messages = append(messages, msg)
	}
	if reconcilerpolicy.HCPOAuthEnabled(hcp) {
		infraStatus.OAuthEnabled = true
		if infraStatus.OAuthHost, infraStatus.OAuthPort, msg, err = r.reconcileOAuthServiceStatus(ctx, hcp); err != nil {
			errs = append(errs, err)
		}
		if len(msg) > 0 {
			messages = append(messages, msg)
		}
		if infraStatus.OauthAPIServerHost, err = r.reconcileOAuthAPIServerServiceStatus(ctx, hcp); err != nil {
			errs = append(errs, err)
		}
	} else {
		infraStatus.OAuthEnabled = false
	}
	if infraStatus.OpenShiftAPIHost, err = r.reconcileOpenShiftAPIServerServiceStatus(ctx, hcp); err != nil {
		errs = append(errs, err)
	}
	if infraStatus.PackageServerAPIAddress, err = r.reconcileOLMPackageServerServiceStatus(ctx, hcp); err != nil {
		errs = append(errs, err)
	}
	if infraStatus.InternalHCPRouterHost, infraStatus.NeedInternalRouter, msg, err = r.reconcileInternalRouterServiceStatus(ctx, hcp); err != nil {
		errs = append(errs, err)
	}
	if len(msg) > 0 {
		messages = append(messages, msg)
	}
	if infraStatus.ExternalHCPRouterHost, infraStatus.NeedExternalRouter, msg, err = r.reconcileExternalRouterServiceStatus(ctx, hcp); err != nil {
		errs = append(errs, err)
	}
	if len(msg) > 0 {
		messages = append(messages, msg)
	}
	if len(messages) > 0 {
		infraStatus.Message = strings.Join(messages, "; ")
	}

	// Check Route admission status by inspecting Route resources directly,
	// only during initial installation when infrastructure has never been ready.
	// The check is skipped once InfrastructureReady=True has been set on the HCP
	// or Status.ControlPlaneEndpoint.Host has been populated (which is retained
	// across subsequent unready reconciles), preventing transient service blips
	// during upgrades from regressing the condition with a RouteNotAdmitted reason.
	previouslyReady := meta.IsStatusConditionTrue(hcp.Status.Conditions, string(hyperv1.InfrastructureReady)) ||
		hcp.Status.ControlPlaneEndpoint.Host != ""
	if !previouslyReady && !infraStatus.IsReady() && areLoadBalancersReady(hcp, infraStatus) {
		notAdmittedRoutes, routeErr := r.CheckRouteAdmission(ctx, hcp, infraStatus.NeedInternalRouter)
		if routeErr != nil {
			ctrl.LoggerFrom(ctx).Error(routeErr, "failed to check route admission")
		} else if len(notAdmittedRoutes) > 0 {
			infraStatus.RouteNotAdmitted = true
			infraStatus.RouteNotAdmittedMsg = fmt.Sprintf("Routes not admitted: %s", strings.Join(notAdmittedRoutes, ", "))
		}
	}

	return infraStatus, utilerrors.NewAggregate(errs)
}

func areLoadBalancersReady(hcp *hyperv1.HostedControlPlane, s InfrastructureStatus) bool {
	if s.NeedInternalRouter && s.InternalHCPRouterHost == "" {
		return false
	}
	if s.NeedExternalRouter && s.ExternalHCPRouterHost == "" {
		return false
	}
	if netutil.IsLBKAS(hcp) && s.APIHost == "" {
		return false
	}
	if konnectivityStrategy := netutil.ServicePublishingStrategyByTypeForHCP(hcp, hyperv1.Konnectivity); konnectivityStrategy != nil && konnectivityStrategy.Type == hyperv1.LoadBalancer && s.KonnectivityHost == "" {
		return false
	}
	if s.OAuthEnabled {
		if oauthStrategy := netutil.ServicePublishingStrategyByTypeForHCP(hcp, hyperv1.OAuthServer); oauthStrategy != nil && oauthStrategy.Type == hyperv1.LoadBalancer && s.OAuthHost == "" {
			return false
		}
	}
	return true
}

// ReconcileConsoleRoutes labels the console and downloads Routes the
// console-operator creates in placement mode and enforces the platform DNS
// invariant on them: the platform always publishes the platform hostname and
// never publishes a custom hostname (the customer owns the custom record and
// CNAMEs it to the platform hostname).
//
// The operator does not know the HCP's visibility, so the labeling is split
// by ownership (see netutil.LabelConsoleRouteForHCP): on private-only HCPs
// the CPO owns the route-visibility label (private) and the internal label,
// while on public HCPs the console-operator owns route-visibility — custom
// while a custom hostname is active, absent otherwise, written atomically
// with spec.host — and the CPO never touches it. The HCP router label is
// applied or removed per LabelHCPRoutes. Routes the operator has not
// created yet are skipped without an error; the periodic requeues pick them
// up. Call this before route admission so the HCP router admits the Routes
// in the same pass.
//
// The route-visibility label is the coordination contract between the
// console-operator and the CPO: on public HCPs a Route carrying
// route-visibility=custom is excluded from external-dns entirely (the same
// filter that hides private Routes), because external-dns's openshift-route
// source registers the Route's host; the platform record is then published
// by the platform DNS services instead (see
// reconcileConsolePlatformDNSServices). The caller passes the platform
// hostname per console operand Route name, resolved with
// consoleoperator.ResolveConsoleOperandHostnames.
func (r *Reconciler) ReconcileConsoleRoutes(ctx context.Context, hcp *hyperv1.HostedControlPlane, platformHostnames map[string]string) error {
	routes := map[string]*routev1.Route{}
	for _, route := range []*routev1.Route{
		manifests.ConsoleRoute(hcp.Namespace),
		manifests.DownloadsRoute(hcp.Namespace),
	} {
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(route), route); err != nil {
			if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) || runtime.IsNotRegisteredError(err) {
				// The console-operator has not created the Route yet (or the
				// management cluster has no Route CRD): nothing to label.
				continue
			}
			return fmt.Errorf("failed to get the %s route: %w", route.Name, err)
		}
		routes[route.Name] = route

		originalRoute := route.DeepCopy()
		netutil.LabelConsoleRouteForHCP(hcp, route)
		// The Route must not publish DNS annotations: platform records come
		// from the Route's own host or the platform DNS services, never from
		// an annotation external-dns would register on top of the host.
		if route.Annotations != nil {
			delete(route.Annotations, hyperv1.ExternalDNSHostnameAnnotation)
		}
		if !equality.Semantic.DeepEqual(originalRoute.Labels, route.Labels) ||
			!equality.Semantic.DeepEqual(originalRoute.Annotations, route.Annotations) {
			if err := r.Client.Patch(ctx, route, client.MergeFrom(originalRoute)); err != nil {
				return fmt.Errorf("failed to label the %s route: %w", route.Name, err)
			}
		}
	}
	return r.reconcileConsolePlatformDNSServices(ctx, hcp, routes, platformHostnames)
}

// consoleRouteHasCustomHostnameLabel reports whether the Route carries the
// custom route-visibility label: the console-operator's coordination
// contract, set atomically with spec.host whenever a custom hostname is
// active. The custom hostname's DNS record is the customer's, not the
// platform's.
func consoleRouteHasCustomHostnameLabel(route *routev1.Route) bool {
	return route.Labels[hyperv1.RouteVisibilityLabel] == hyperv1.RouteVisibilityCustom
}

// reconcileConsolePlatformDNSServices enforces the platform DNS invariant on
// the public path, keyed on the console-operator's route-visibility label:
// while a console operand Route is labeled route-visibility=custom, the
// Route is excluded from external-dns, so an ExternalName Service (annotated
// with the platform hostname, pointing at the admitting router's canonical
// hostname, mirroring the private-link controllers' services) publishes the
// platform record instead — external-dns's service source creates a CNAME
// for it. The custom hostname itself is never published: its record is the
// customer's.
//
// When the label is absent (no custom hostname active) the Route publishes
// the platform hostname itself, so the service is removed; a Route that is
// gone is treated the same. On private-only HCPs the label is private (the
// CPO owns it), so the service is always removed — the PSC path provides the
// DNS there. A Route that is not admitted yet has no router canonical
// hostname to target; the service is then left untouched and the next
// reconcile (after admission) converges.
func (r *Reconciler) reconcileConsolePlatformDNSServices(ctx context.Context, hcp *hyperv1.HostedControlPlane, routes map[string]*routev1.Route, platformHostnames map[string]string) error {
	for _, name := range manifests.ConsoleOperandRouteNames() {
		var svc *corev1.Service
		switch name {
		case manifests.ConsoleRouteName:
			svc = cpomanifests.ConsolePlatformExternalService(hcp.Namespace)
		case manifests.DownloadsRouteName:
			svc = cpomanifests.DownloadsPlatformExternalService(hcp.Namespace)
		}

		route := routes[name]
		if netutil.IsPublicHCP(hcp) && route != nil && consoleRouteHasCustomHostnameLabel(route) {
			if target := routerCanonicalHostname(route); target != "" {
				if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
					return reconcileConsolePlatformDNSService(svc, hcp, platformHostnames[name], target)
				}); err != nil {
					return fmt.Errorf("failed to reconcile the %s platform DNS service: %w", name, err)
				}
			}
			continue
		}

		if _, err := k8sutil.DeleteIfNeeded(ctx, r.Client, svc); err != nil {
			return fmt.Errorf("failed to delete the %s platform DNS service: %w", name, err)
		}
	}
	return nil
}

// reconcileConsolePlatformDNSService configures the ExternalName Service that
// publishes a console operand's platform hostname while a custom hostname is
// active on its Route. The external-dns hostname annotation carries the
// platform hostname only — the custom hostname never appears in a platform
// DNS object — and spec.ExternalName targets the admitting router's canonical
// hostname.
func reconcileConsolePlatformDNSService(svc *corev1.Service, hcp *hyperv1.HostedControlPlane, hostName, target string) error {
	ownerRef := config.OwnerRefFrom(hcp)
	ownerRef.ApplyTo(svc)
	if svc.Annotations == nil {
		svc.Annotations = map[string]string{}
	}
	svc.Annotations[hyperv1.ExternalDNSHostnameAnnotation] = hostName
	svc.Spec.Type = corev1.ServiceTypeExternalName
	svc.Spec.ExternalName = target
	return nil
}

// routerCanonicalHostname returns the canonical hostname of the first
// admitted ingress of the Route: the DNS target external-dns would register
// for the Route's own host, which is the target the platform record must
// carry to reach the same router.
func routerCanonicalHostname(route *routev1.Route) string {
	for _, ing := range route.Status.Ingress {
		if ing.RouterCanonicalHostname == "" {
			continue
		}
		for _, condition := range ing.Conditions {
			if condition.Type == routev1.RouteAdmitted && condition.Status == corev1.ConditionTrue {
				return strings.TrimSuffix(ing.RouterCanonicalHostname, ".")
			}
		}
	}
	return ""
}

func (r *Reconciler) AdmitHCPManagedRoutes(ctx context.Context, hcp *hyperv1.HostedControlPlane, privateRouterHost, externalRouterHost string) error {
	routeList := &routev1.RouteList{}
	if err := r.Client.List(ctx, routeList, client.InNamespace(hcp.Namespace)); err != nil {
		return fmt.Errorf("failed to list routes: %w", err)
	}

	// "Admit" routes that we manage so that other code depending on routes continues
	// to work as before.
	for i := range routeList.Items {
		route := &routeList.Items[i]
		if _, hasHCPLabel := route.Labels[netutil.HCPRouteLabel]; !hasHCPLabel {
			// If the hypershift.openshift.io/hosted-control-plane label is not present,
			// then it means the route should be fulfilled by the management cluster's router.
			continue
		}
		// The status write must be versioned: it carries the resourceVersion of
		// the object the status was computed from, so a concurrent change to the
		// Route (e.g. the console-operator reverting spec.host and clearing the
		// route-visibility label) conflicts instead of silently overwriting the
		// admitted status with a stale host. PatchStatus re-reads the Route and
		// retries on conflict, so the status is always computed from the
		// current object.
		if err := statuspatching.PatchStatus(ctx, r.Client, route, func() error {
			ingress.ReconcileRouteStatus(route, externalRouterHost, privateRouterHost)
			return nil
		}); err != nil {
			return fmt.Errorf("failed to update route %s status: %w", route.Name, err)
		}
		if route.Annotations[netutil.RouteStatusWriterAnnotation] != "hcp-router" {
			routeBeforeAnnotation := route.DeepCopy()
			if route.Annotations == nil {
				route.Annotations = map[string]string{}
			}
			route.Annotations[netutil.RouteStatusWriterAnnotation] = "hcp-router"
			if err := r.Client.Patch(ctx, route, client.MergeFrom(routeBeforeAnnotation)); err != nil {
				return fmt.Errorf("failed to update route %s status-writer annotation: %w", route.Name, err)
			}
		}
	}

	return nil
}

// CheckRouteAdmission inspects control-plane Routes in the HCP namespace and
// returns a sorted list of route names that are not admitted. A route is
// considered not admitted if it has no .status.ingress entries, or if the
// Admitted condition on any ingress entry is not True.
//
// Only routes that belong to the control plane are checked: those labeled with
// HCPRouteLabel (managed by the HCP router) or owned by the HostedControlPlane
// (created by the CPO). Non-control-plane routes in the namespace (e.g.,
// KubeVirt default-ingress-passthrough-route created by HCCO) are excluded so
// they do not gate InfrastructureReady.
//
// When needInternalRouter is false, routes labeled with InternalRouteLabel are
// skipped because no internal router exists to admit them (e.g. Public-only AWS
// HCP with KAS Route+hostname).
// When no service uses the Route publishing strategy, or when the Route CRD is
// not installed on the management cluster, it returns nil, nil.
func (r *Reconciler) CheckRouteAdmission(ctx context.Context, hcp *hyperv1.HostedControlPlane, needInternalRouter bool) (notAdmittedRoutes []string, err error) {
	if !hasRoutePublishingStrategy(hcp) {
		return nil, nil
	}

	routeList := &routev1.RouteList{}
	if err := r.Client.List(ctx, routeList, client.InNamespace(hcp.Namespace)); err != nil {
		if meta.IsNoMatchError(err) || runtime.IsNotRegisteredError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to list routes: %w", err)
	}

	for i := range routeList.Items {
		route := &routeList.Items[i]
		if !isControlPlaneRoute(route, hcp) {
			continue
		}
		if !needInternalRouter {
			if _, isInternal := route.Labels[netutil.InternalRouteLabel]; isInternal {
				continue
			}
		}
		if !routeIsAdmitted(route) {
			notAdmittedRoutes = append(notAdmittedRoutes, route.Name)
		}
	}
	sort.Strings(notAdmittedRoutes)
	return notAdmittedRoutes, nil
}

// isControlPlaneRoute returns true if the route is part of the control plane:
// either labeled with HCPRouteLabel (HCP-router managed) or owned by the HCP.
func isControlPlaneRoute(route *routev1.Route, hcp *hyperv1.HostedControlPlane) bool {
	if _, hasLabel := route.Labels[netutil.HCPRouteLabel]; hasLabel {
		return true
	}
	for _, ref := range route.OwnerReferences {
		if ref.Kind == "HostedControlPlane" && ref.Name == hcp.Name {
			return true
		}
	}
	return false
}

func hasRoutePublishingStrategy(hcp *hyperv1.HostedControlPlane) bool {
	for _, svc := range hcp.Spec.Services {
		if svc.ServicePublishingStrategy.Type == hyperv1.Route {
			return true
		}
	}
	return false
}

// routeIsAdmitted returns true if the route has at least one ingress entry
// with Admitted=True.
func routeIsAdmitted(route *routev1.Route) bool {
	if len(route.Status.Ingress) == 0 {
		return false
	}
	for _, ing := range route.Status.Ingress {
		for _, cond := range ing.Conditions {
			if cond.Type == routev1.RouteAdmitted && cond.Status == corev1.ConditionTrue {
				return true
			}
		}
	}
	return false
}

func (r *Reconciler) reconcileAPIServerService(ctx context.Context, hcp *hyperv1.HostedControlPlane, createOrUpdate upsert.CreateOrUpdateFN) error {
	serviceStrategy := netutil.ServicePublishingStrategyByTypeForHCP(hcp, hyperv1.APIServer)
	if serviceStrategy == nil {
		return errors.New("APIServer service strategy not specified")
	}
	p := kas.NewKubeAPIServerServiceParams(hcp)
	apiServerService := cpomanifests.KubeAPIServerService(hcp.Namespace)
	kasSVCPort := config.KASSVCPort
	if hcp.Spec.Platform.Type == hyperv1.IBMCloudPlatform {
		kasSVCPort = config.KASSVCIBMCloudPort
	}
	if serviceStrategy.Type == hyperv1.LoadBalancer && netutil.IsPublicHCP(hcp) && (hcp.Spec.Platform.Type == hyperv1.AzurePlatform ||
		hcp.Annotations[hyperv1.ManagementPlatformAnnotation] == string(hyperv1.AzurePlatform)) {
		// For Azure or Kubevirt on Azure we currently hardcode 7443 for the SVC LB as 6443 collides with public LB rule for the management cluster.
		// https://bugzilla.redhat.com/show_bug.cgi?id=2060650
		// TODO(alberto): explore exposing multiple Azure frontend IPs on the load balancer.
		kasSVCPort = config.KASSVCLBAzurePort
		apiServerService = cpomanifests.KubeAPIServerServiceAzureLB(hcp.Namespace)
	}
	if _, err := createOrUpdate(ctx, r.Client, apiServerService, func() error {
		return kas.ReconcileService(apiServerService, serviceStrategy, p.OwnerReference, kasSVCPort, p.AllowedCIDRBlocks, hcp)
	}); err != nil {
		return fmt.Errorf("failed to reconcile API server service: %w", err)
	}

	if serviceStrategy.Type == hyperv1.LoadBalancer && netutil.IsPublicHCP(hcp) && (hcp.Spec.Platform.Type == hyperv1.AzurePlatform ||
		hcp.Spec.Platform.Type == hyperv1.KubevirtPlatform && hcp.Annotations[hyperv1.ManagementPlatformAnnotation] == string(hyperv1.AzurePlatform)) {
		// Create the svc clusterIP for Azure on config.KASSVCPort as expected by internal consumers.
		kasSVC := cpomanifests.KubeAPIServerService(hcp.Namespace)
		if _, err := createOrUpdate(ctx, r.Client, kasSVC, func() error {
			return kas.ReconcileServiceClusterIP(kasSVC, p.OwnerReference)
		}); err != nil {
			return fmt.Errorf("failed to reconcile KAS SVC clusterIP: %w", err)
		}
	}

	if serviceStrategy.Type == hyperv1.Route {
		externalPublicRoute := cpomanifests.KubeAPIServerExternalPublicRoute(hcp.Namespace)
		externalPrivateRoute := cpomanifests.KubeAPIServerExternalPrivateRoute(hcp.Namespace)
		hostname := ""
		if serviceStrategy.Route != nil {
			hostname = serviceStrategy.Route.Hostname
		}
		if netutil.IsPublicHCP(hcp) {
			if _, err := k8sutil.DeleteIfNeeded(ctx, r.Client, externalPrivateRoute); err != nil {
				return err
			}
			if _, err := createOrUpdate(ctx, r.Client, externalPublicRoute, func() error {
				return kas.ReconcileExternalPublicRoute(externalPublicRoute, p.OwnerReference, hostname)
			}); err != nil {
				return fmt.Errorf("failed to reconcile apiserver external public route %s: %w", externalPublicRoute.Name, err)
			}
		} else {
			if _, err := k8sutil.DeleteIfNeeded(ctx, r.Client, externalPublicRoute); err != nil {
				return err
			}
			// Reconcile the external private route only when a hostname is configured.
			// Private clusters without external DNS (no hostname) use only the internal route.
			if hostname != "" {
				if _, err := createOrUpdate(ctx, r.Client, externalPrivateRoute, func() error {
					return kas.ReconcileExternalPrivateRoute(externalPrivateRoute, p.OwnerReference, hostname)
				}); err != nil {
					return fmt.Errorf("failed to reconcile apiserver external private route %s: %w", externalPrivateRoute.Name, err)
				}
			} else {
				if _, err := k8sutil.DeleteIfNeeded(ctx, r.Client, externalPrivateRoute); err != nil {
					return err
				}
			}
		}
		// The private KAS route is always present as it is the default
		// destination for the HCP router
		internalRoute := manifests.KubeAPIServerInternalRoute(hcp.Namespace)
		if _, err := createOrUpdate(ctx, r.Client, internalRoute, func() error {
			return kas.ReconcileInternalRoute(internalRoute, p.OwnerReference)
		}); err != nil {
			return fmt.Errorf("failed to reconcile apiserver internal route %s: %w", internalRoute.Name, err)
		}
	} else if serviceStrategy.Type == hyperv1.LoadBalancer && netutil.IsPrivateHCP(hcp) {
		apiServerPrivateService := manifests.KubeAPIServerPrivateService(hcp.Namespace)
		if _, err := createOrUpdate(ctx, r.Client, apiServerPrivateService, func() error {
			return kas.ReconcilePrivateService(apiServerPrivateService, hcp, p.OwnerReference)
		}); err != nil {
			return fmt.Errorf("failed to reconcile API server private service: %w", err)
		}
	}

	return nil
}

func (r *Reconciler) reconcileKonnectivityServerService(ctx context.Context, hcp *hyperv1.HostedControlPlane, createOrUpdate upsert.CreateOrUpdateFN) error {
	p := konnectivity.NewKonnectivityServiceParams(hcp)
	serviceStrategy := netutil.ServicePublishingStrategyByTypeForHCP(hcp, hyperv1.Konnectivity)
	if serviceStrategy == nil {
		//lint:ignore ST1005 Konnectivity is proper name
		return fmt.Errorf("Konnectivity service strategy not specified")
	}
	konnectivityServerService := manifests.KonnectivityServerService(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r.Client, konnectivityServerService, func() error {
		return kas.ReconcileKonnectivityServerService(konnectivityServerService, p.OwnerRef, serviceStrategy, hcp)
	}); err != nil {
		return fmt.Errorf("failed to reconcile Konnectivity service: %w", err)
	}
	if serviceStrategy.Type != hyperv1.Route {
		return nil
	}
	konnectivityRoute := manifests.KonnectivityServerRoute(hcp.Namespace)
	if netutil.IsPrivateHCP(hcp) {
		if _, err := createOrUpdate(ctx, r.Client, konnectivityRoute, func() error {
			return kas.ReconcileKonnectivityInternalRoute(konnectivityRoute, p.OwnerRef)
		}); err != nil {
			return fmt.Errorf("failed to reconcile Konnectivity server internal route: %w", err)
		}
	} else {
		if _, err := createOrUpdate(ctx, r.Client, konnectivityRoute, func() error {
			hostname := ""
			if serviceStrategy.Route != nil {
				hostname = serviceStrategy.Route.Hostname
			}
			return kas.ReconcileKonnectivityExternalRoute(konnectivityRoute, p.OwnerRef, hostname, r.DefaultIngressDomain, netutil.LabelHCPRoutes(hcp))
		}); err != nil {
			return fmt.Errorf("failed to reconcile Konnectivity server external route: %w", err)
		}
	}
	return nil
}

func (r *Reconciler) reconcileOAuthServerService(ctx context.Context, hcp *hyperv1.HostedControlPlane, createOrUpdate upsert.CreateOrUpdateFN) error {
	serviceStrategy := netutil.ServicePublishingStrategyByTypeForHCP(hcp, hyperv1.OAuthServer)
	if serviceStrategy == nil {
		return fmt.Errorf("OAuthServer service strategy not specified")
	}
	p := oauth.NewOAuthServiceParams(hcp)
	oauthServerService := cpomanifests.OauthServerService(hcp.Namespace)
	if _, err := createOrUpdate(ctx, r.Client, oauthServerService, func() error {
		return oauth.ReconcileService(oauthServerService, p.OwnerRef, serviceStrategy, hcp.Spec.Platform.Type, netutil.IsPrivateHCP(hcp))
	}); err != nil {
		return fmt.Errorf("failed to reconcile OAuth service: %w", err)
	}
	if serviceStrategy.Type != hyperv1.Route {
		return nil
	}
	oauthExternalPublicRoute := cpomanifests.OauthServerExternalPublicRoute(hcp.Namespace)
	oauthExternalPrivateRoute := cpomanifests.OauthServerExternalPrivateRoute(hcp.Namespace)
	if netutil.IsPublicHCP(hcp) {
		// Remove the external private route if it exists
		_, err := k8sutil.DeleteIfNeeded(ctx, r.Client, oauthExternalPrivateRoute)
		if err != nil {
			return fmt.Errorf("failed to delete OAuth external private route: %w", err)
		}

		// Reconcile the external public route
		if _, err := createOrUpdate(ctx, r.Client, oauthExternalPublicRoute, func() error {
			hostname := ""
			if serviceStrategy.Route != nil {
				hostname = serviceStrategy.Route.Hostname
			}
			return oauth.ReconcileExternalPublicRoute(oauthExternalPublicRoute, p.OwnerRef, hostname, r.DefaultIngressDomain, netutil.LabelHCPRoutes(hcp))
		}); err != nil {
			return fmt.Errorf("failed to reconcile OAuth external public route: %w", err)
		}
	} else {
		// Remove the external public route if it exists
		_, err := k8sutil.DeleteIfNeeded(ctx, r.Client, oauthExternalPublicRoute)
		if err != nil {
			return fmt.Errorf("failed to delete OAuth external public route: %w", err)
		}

		// Reconcile the external private route if a hostname is specified
		if serviceStrategy.Route != nil && serviceStrategy.Route.Hostname != "" {
			if _, err := createOrUpdate(ctx, r.Client, oauthExternalPrivateRoute, func() error {
				return oauth.ReconcileExternalPrivateRoute(oauthExternalPrivateRoute, p.OwnerRef, serviceStrategy.Route.Hostname, r.DefaultIngressDomain, netutil.LabelHCPRoutes(hcp))
			}); err != nil {
				return fmt.Errorf("failed to reconcile OAuth external private route: %w", err)
			}
		} else {
			// Remove the external private route if it exists when hostname is not specified
			_, err := k8sutil.DeleteIfNeeded(ctx, r.Client, oauthExternalPrivateRoute)
			if err != nil {
				return fmt.Errorf("failed to delete OAuth external private route: %w", err)
			}
		}
	}
	if netutil.IsPrivateHCP(hcp) {
		oauthInternalRoute := manifests.OauthServerInternalRoute(hcp.Namespace)
		if _, err := createOrUpdate(ctx, r.Client, oauthInternalRoute, func() error {
			return oauth.ReconcileInternalRoute(oauthInternalRoute, p.OwnerRef)
		}); err != nil {
			return fmt.Errorf("failed to reconcile OAuth internal route: %w", err)
		}
	}
	return nil
}

func (r *Reconciler) reconcileOpenshiftAPIServerService(ctx context.Context, hcp *hyperv1.HostedControlPlane, createOrUpdate upsert.CreateOrUpdateFN) error {
	svc := manifests.OpenshiftAPIServerService(hcp.Namespace)
	p := oapi.NewOpenShiftAPIServerServiceParams(hcp)
	if _, err := createOrUpdate(ctx, r.Client, svc, func() error {
		return oapi.ReconcileOpenShiftAPIService(svc, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile OpenShift API server service: %w", err)
	}
	return nil
}

func (r *Reconciler) reconcileOAuthAPIServerService(ctx context.Context, hcp *hyperv1.HostedControlPlane, createOrUpdate upsert.CreateOrUpdateFN) error {
	svc := manifests.OauthAPIServerService(hcp.Namespace)
	p := oapi.NewOpenShiftAPIServerServiceParams(hcp)
	if _, err := createOrUpdate(ctx, r.Client, svc, func() error {
		return oapi.ReconcileOAuthAPIService(svc, p.OwnerRef)
	}); err != nil {
		return fmt.Errorf("failed to reconcile OAuth API server service: %w", err)
	}
	return nil
}

func (r *Reconciler) reconcileOLMPackageServerService(ctx context.Context, hcp *hyperv1.HostedControlPlane, createOrUpdate upsert.CreateOrUpdateFN) error {
	svc := manifests.OLMPackageServerService(hcp.Namespace)
	p := oapi.NewOpenShiftAPIServerServiceParams(hcp)
	_, err := createOrUpdate(ctx, r.Client, svc, func() error {
		return oapi.ReconcileOLMPackageServerService(svc, p.OwnerRef)
	})
	if err != nil {
		return err
	}
	return nil
}

func (r *Reconciler) reconcileHCPRouterServices(ctx context.Context, hcp *hyperv1.HostedControlPlane, createOrUpdate upsert.CreateOrUpdateFN) error {
	pubSvc := cpomanifests.RouterPublicService(hcp.Namespace)
	privSvc := manifests.PrivateRouterService(hcp.Namespace)
	if !routerutil.UseHCPRouter(hcp) {
		if _, err := k8sutil.DeleteIfNeeded(ctx, r.Client, pubSvc); err != nil {
			return fmt.Errorf("failed to delete public router service: %w", err)
		}
		if _, err := k8sutil.DeleteIfNeeded(ctx, r.Client, privSvc); err != nil {
			return fmt.Errorf("failed to delete private router service: %w", err)
		}
		return nil
	}

	// ARO HCP doesn't need LB services; shared ingress or Swift handles
	// connectivity. Only reconcile a ClusterIP private router service.
	if netutil.UseSwiftNetworkingHCP(hcp) || netutil.UseSharedIngressHCP(hcp) {
		if _, err := k8sutil.DeleteIfNeeded(ctx, r.Client, pubSvc); err != nil {
			return fmt.Errorf("failed to delete public router service: %w", err)
		}
		if _, err := createOrUpdate(ctx, r.Client, privSvc, func() error {
			return reconcileAROPrivateRouterService(privSvc, hcp)
		}); err != nil {
			return fmt.Errorf("failed to reconcile private router service: %w", err)
		}
		return nil
	}

	// Create the Service type LB internal for private endpoints.
	if netutil.IsPrivateHCP(hcp) {
		if _, err := createOrUpdate(ctx, r.Client, privSvc, func() error {
			return ingress.ReconcileRouterService(privSvc, true, true, hcp)
		}); err != nil {
			return fmt.Errorf("failed to reconcile private router service: %w", err)
		}
	} else {
		if _, err := k8sutil.DeleteIfNeeded(ctx, r.Client, privSvc); err != nil {
			return fmt.Errorf("failed to delete private router service: %w", err)
		}
	}

	// When Public access endpoint AND routes use HCP router, create a Service type LB external.
	// This ensures we only create public router infrastructure when routes are labeled for it.
	if netutil.IsPublicHCP(hcp) && netutil.LabelHCPRoutes(hcp) {
		if _, err := createOrUpdate(ctx, r.Client, pubSvc, func() error {
			return ingress.ReconcileRouterService(pubSvc, false, netutil.IsPrivateHCP(hcp), hcp)
		}); err != nil {
			return fmt.Errorf("failed to reconcile router service: %w", err)
		}
	} else {
		if _, err := k8sutil.DeleteIfNeeded(ctx, r.Client, pubSvc); err != nil {
			return fmt.Errorf("failed to delete public router service: %w", err)
		}
	}
	return nil
}

func reconcileAROPrivateRouterService(svc *corev1.Service, _ *hyperv1.HostedControlPlane) error {
	svc.Labels = map[string]string{"app": "private-router"}
	svc.Spec.Type = corev1.ServiceTypeClusterIP
	svc.Spec.Selector = map[string]string{"app": "private-router"}
	foundHTTPS := false
	for i, port := range svc.Spec.Ports {
		if port.Name == "https" {
			svc.Spec.Ports[i].Port = 443
			svc.Spec.Ports[i].TargetPort = intstr.FromString("https")
			svc.Spec.Ports[i].Protocol = corev1.ProtocolTCP
			foundHTTPS = true
		}
	}
	if !foundHTTPS {
		svc.Spec.Ports = append(svc.Spec.Ports, corev1.ServicePort{
			Name:       "https",
			Port:       443,
			TargetPort: intstr.FromString("https"),
			Protocol:   corev1.ProtocolTCP,
		})
	}
	return nil
}

func (r *Reconciler) reconcileAPIServerServiceStatus(ctx context.Context, hcp *hyperv1.HostedControlPlane) (host string, port int32, message string, err error) {
	serviceStrategy := netutil.ServicePublishingStrategyByTypeForHCP(hcp, hyperv1.APIServer)
	if serviceStrategy == nil {
		return "", 0, "", errors.New("APIServer service strategy not specified")
	}

	if netutil.UseSharedIngressHCP(hcp) || netutil.UseSwiftNetworkingHCP(hcp) || (hcp.Spec.Platform.Type == hyperv1.IBMCloudPlatform && serviceStrategy.Type == hyperv1.Route) {
		return netutil.KASRouteHostname(hcp), netutil.ExternalDNSLBPort, "", nil
	}

	var svc *corev1.Service
	if serviceStrategy.Type == hyperv1.Route {
		if netutil.IsPublicHCP(hcp) {
			svc = cpomanifests.RouterPublicService(hcp.Namespace)
		} else {
			svc = manifests.PrivateRouterService(hcp.Namespace)
		}
	} else {
		if netutil.IsPublicHCP(hcp) {
			svc = cpomanifests.KubeAPIServerService(hcp.Namespace)
		} else {
			svc = manifests.KubeAPIServerPrivateService(hcp.Namespace)
		}
	}

	kasSVCLBPort := config.KASSVCPort
	if hcp.Spec.Platform.Type == hyperv1.IBMCloudPlatform {
		kasSVCLBPort = config.KASSVCIBMCloudPort
	}
	if serviceStrategy.Type == hyperv1.LoadBalancer && (hcp.Spec.Platform.Type == hyperv1.AzurePlatform ||
		hcp.Annotations[hyperv1.ManagementPlatformAnnotation] == string(hyperv1.AzurePlatform)) {
		// Azure uses port 7443 for KAS LB because port 6443 collides with the management cluster's KAS.
		kasSVCLBPort = config.KASSVCLBAzurePort
		if netutil.IsPublicHCP(hcp) {
			// Public Azure clusters use a dedicated kube-apiserverlb service.
			// Private-only clusters use kube-apiserver-private (already set above).
			svc = cpomanifests.KubeAPIServerServiceAzureLB(hcp.Namespace)
		}
	}

	if err = r.Client.Get(ctx, client.ObjectKeyFromObject(svc), svc); err != nil {
		if apierrors.IsNotFound(err) {
			err = nil
			return
		}
		err = fmt.Errorf("failed to get kube apiserver service: %w", err)
		return
	}

	return kas.ReconcileServiceStatus(svc, serviceStrategy, kasSVCLBPort, events.NewMessageCollector(ctx, r.Client))
}

func (r *Reconciler) reconcileKonnectivityServiceStatus(ctx context.Context, hcp *hyperv1.HostedControlPlane) (host string, port int32, message string, err error) {
	serviceStrategy := netutil.ServicePublishingStrategyByTypeForHCP(hcp, hyperv1.Konnectivity)
	if serviceStrategy == nil {
		err = fmt.Errorf("konnectivity service strategy not specified")
		return
	}
	svc := manifests.KonnectivityServerService(hcp.Namespace)
	if err = r.Client.Get(ctx, client.ObjectKeyFromObject(svc), svc); err != nil {
		if apierrors.IsNotFound(err) {
			err = nil
			return
		}
		err = fmt.Errorf("failed to get konnectivity service: %w", err)
		return
	}
	var route *routev1.Route
	if serviceStrategy.Type == hyperv1.Route {
		route = manifests.KonnectivityServerRoute(hcp.Namespace)
		if err = r.Client.Get(ctx, client.ObjectKeyFromObject(route), route); err != nil {
			if apierrors.IsNotFound(err) {
				err = nil
				return
			}
			err = fmt.Errorf("failed to get konnectivity route: %w", err)
			return
		}
	}
	return kas.ReconcileKonnectivityServerServiceStatus(svc, route, serviceStrategy, events.NewMessageCollector(ctx, r.Client))
}

func (r *Reconciler) reconcileOAuthServiceStatus(ctx context.Context, hcp *hyperv1.HostedControlPlane) (host string, port int32, message string, err error) {
	serviceStrategy := netutil.ServicePublishingStrategyByTypeForHCP(hcp, hyperv1.OAuthServer)
	if serviceStrategy == nil {
		err = fmt.Errorf("OAuth strategy not specified")
		return
	}
	var route *routev1.Route
	svc := cpomanifests.OauthServerService(hcp.Namespace)
	if err = r.Client.Get(ctx, client.ObjectKeyFromObject(svc), svc); err != nil {
		if apierrors.IsNotFound(err) {
			err = nil
			return
		}
		err = fmt.Errorf("failed to get oauth service: %w", err)
		return
	}
	if serviceStrategy.Type == hyperv1.LoadBalancer {
		return oauth.ReconcileServiceStatus(svc, nil, serviceStrategy)
	}
	if serviceStrategy.Type == hyperv1.Route {
		if netutil.IsPublicHCP(hcp) {
			route = cpomanifests.OauthServerExternalPublicRoute(hcp.Namespace)
			if err = r.Client.Get(ctx, client.ObjectKeyFromObject(route), route); err != nil {
				if apierrors.IsNotFound(err) {
					err = nil
					return
				}
				err = fmt.Errorf("failed to get oauth external route: %w", err)
				return
			}
		} else if serviceStrategy.Route != nil && serviceStrategy.Route.Hostname != "" {
			route = cpomanifests.OauthServerExternalPrivateRoute(hcp.Namespace)
			if err = r.Client.Get(ctx, client.ObjectKeyFromObject(route), route); err != nil {
				if apierrors.IsNotFound(err) {
					err = nil
					return
				}
				err = fmt.Errorf("failed to get oauth internal route: %w", err)
				return
			}
		} else {
			route = manifests.OauthServerInternalRoute(hcp.Namespace)
			if err = r.Client.Get(ctx, client.ObjectKeyFromObject(route), route); err != nil {
				if apierrors.IsNotFound(err) {
					err = nil
					return
				}
				err = fmt.Errorf("failed to get oauth internal route: %w", err)
				return
			}
		}
	}
	return oauth.ReconcileServiceStatus(svc, route, serviceStrategy)
}

func (r *Reconciler) reconcileOpenShiftAPIServerServiceStatus(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error) {
	svc := manifests.OpenshiftAPIServerService(hcp.Namespace)
	return r.reconcileClusterIPServiceStatus(ctx, svc)
}

func (r *Reconciler) reconcileOAuthAPIServerServiceStatus(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error) {
	svc := manifests.OauthAPIServerService(hcp.Namespace)
	return r.reconcileClusterIPServiceStatus(ctx, svc)
}

func (r *Reconciler) reconcileOLMPackageServerServiceStatus(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error) {
	svc := manifests.OLMPackageServerService(hcp.Namespace)
	return r.reconcileClusterIPServiceStatus(ctx, svc)
}

func (r *Reconciler) reconcileClusterIPServiceStatus(ctx context.Context, svc *corev1.Service) (string, error) {
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(svc), svc); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("failed to get cluster ip service %s/%s: %w", svc.Namespace, svc.Name, err)
	}
	return svc.Spec.ClusterIP, nil
}

func (r *Reconciler) reconcileInternalRouterServiceStatus(ctx context.Context, hcp *hyperv1.HostedControlPlane) (host string, needed bool, message string, err error) {
	// Skip when not private, or when shared ingress / Swift handles connectivity, or IBM Cloud.
	if !netutil.IsPrivateHCP(hcp) || netutil.UseSwiftNetworkingHCP(hcp) || netutil.UseSharedIngressHCP(hcp) || hcp.Spec.Platform.Type == hyperv1.IBMCloudPlatform {
		return
	}
	return r.reconcileRouterServiceStatus(ctx, manifests.PrivateRouterService(hcp.Namespace), events.NewMessageCollector(ctx, r.Client))
}

func (r *Reconciler) reconcileExternalRouterServiceStatus(ctx context.Context, hcp *hyperv1.HostedControlPlane) (host string, needed bool, message string, err error) {
	if !netutil.IsPublicHCP(hcp) || !netutil.LabelHCPRoutes(hcp) || netutil.UseSharedIngressHCP(hcp) || hcp.Spec.Platform.Type == hyperv1.IBMCloudPlatform {
		return
	}
	return r.reconcileRouterServiceStatus(ctx, cpomanifests.RouterPublicService(hcp.Namespace), events.NewMessageCollector(ctx, r.Client))
}

func (r *Reconciler) reconcileRouterServiceStatus(ctx context.Context, svc *corev1.Service, messageCollector events.MessageCollector) (host string, needed bool, message string, err error) {
	needed = true
	if err = r.Client.Get(ctx, client.ObjectKeyFromObject(svc), svc); err != nil {
		if apierrors.IsNotFound(err) {
			err = nil
			return
		}
		err = fmt.Errorf("failed to get router service (%s): %w", svc.Name, err)
		return
	}
	if message, err = k8sutil.CollectLBMessageIfNotProvisioned(svc, messageCollector); err != nil || message != "" {
		return
	}
	switch {
	case svc.Status.LoadBalancer.Ingress[0].Hostname != "":
		host = svc.Status.LoadBalancer.Ingress[0].Hostname
	case svc.Status.LoadBalancer.Ingress[0].IP != "":
		host = svc.Status.LoadBalancer.Ingress[0].IP
	}
	return
}
