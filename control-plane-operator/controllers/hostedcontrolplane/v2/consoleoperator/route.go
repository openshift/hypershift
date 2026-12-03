package consoleoperator

import (
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/netutil"

	routev1 "github.com/openshift/api/route/v1"

	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	// ConsoleRouteName is the name of the console Route the CPO creates in
	// the HCP namespace when console placement is enabled. The CPO owns it;
	// the console-operator itself has read-only access to Routes.
	ConsoleRouteName = "console"

	// ConsoleServiceName is the name of the ClusterIP Service the
	// console-operator creates for the console operand in the HCP namespace
	// in placement mode.
	ConsoleServiceName = "console"

	// ConsoleServicePort is the port the console Service serves TLS on. In
	// placement mode the operator rewrites the upstream 443->8443 service so
	// the platform router dials the ClusterIP directly, where the console
	// bridge pod terminates TLS.
	ConsoleServicePort = int32(8443)
)

// consolePlacementResourcePredicate guards the operand-facing manifests (the
// console Route and the console-scheduling ConfigMap) on the console hostname
// resolving: during bootstrap the API endpoint is not known yet, so the
// derived hostname does not exist. The component predicate already ensures
// console placement is enabled; the resources are created on a later
// reconcile once the endpoint is known (never an error).
func consolePlacementResourcePredicate(cpContext component.WorkloadContext) bool {
	hostname, err := ResolveConsoleHostname(cpContext.HCP)
	return err == nil && hostname != ""
}

// adaptConsoleRoute reconciles the console Route: the traffic path for the
// console when placement is enabled. The host is the resolved console
// hostname and traffic targets the console Service the console-operator
// creates for its operand. Visibility follows the HCP:
//   - Private-only: the Route is labeled route-visibility=private (external-dns
//     ignores it) and served by the private HCP router; DNS comes from the
//     ExternalName Service the GCP PSC controller creates for the hostname.
//   - Public or PublicAndPrivate: one Route, one hostname, labeled for the HCP
//     router when the platform uses it or left to the management cluster's
//     router otherwise; external-dns registers the host in both cases.
func adaptConsoleRoute(cpContext component.WorkloadContext, route *routev1.Route) error {
	hcp := cpContext.HCP

	hostname, err := ResolveConsoleHostname(hcp)
	if err != nil {
		return err
	}
	route.Spec.Host = hostname
	route.Spec.To = routev1.RouteTargetReference{
		Kind: "Service",
		Name: ConsoleServiceName,
	}
	route.Spec.Port = &routev1.RoutePort{
		TargetPort: intstr.FromInt32(ConsoleServicePort),
	}
	route.Spec.TLS = &routev1.TLSConfig{
		Termination:                   routev1.TLSTerminationPassthrough,
		InsecureEdgeTerminationPolicy: routev1.InsecureEdgeTerminationPolicyNone,
	}
	// external-dns registers the Route host itself; the annotation is only
	// needed on the ExternalName Services used for private clusters.
	delete(route.Annotations, hyperv1.ExternalDNSHostnameAnnotation)

	if !netutil.IsPublicHCP(hcp) {
		// Private-only: same shape as the KAS and OAuth external private
		// routes - served by the private HCP router, invisible to
		// external-dns (the PSC controller's ExternalName service provides
		// the DNS record instead).
		netutil.AddHCPRouteLabel(route)
		if route.Labels == nil {
			route.Labels = map[string]string{}
		}
		route.Labels[hyperv1.RouteVisibilityLabel] = hyperv1.RouteVisibilityPrivate
		netutil.AddInternalRouteLabel(route)
		return nil
	}

	// Public or PublicAndPrivate: one Route, one hostname. Label it for the
	// HCP router when the platform uses it, else leave the Route to the
	// management cluster's router. ApplyManifest merges labels instead of
	// replacing them, so an existing HCP route label must be marked for
	// removal explicitly. external-dns registers the host in both cases.
	if netutil.LabelHCPRoutes(hcp) {
		netutil.AddHCPRouteLabel(route)
	} else {
		netutil.MarkHCPRouteLabelForRemoval(route)
	}
	return nil
}
