package netutil

import (
	"fmt"
	"hash/fnv"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	routev1 "github.com/openshift/api/route/v1"

	"k8s.io/apimachinery/pkg/util/validation"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const HCPRouteLabel = "hypershift.openshift.io/hosted-control-plane"
const InternalRouteLabel = "hypershift.openshift.io/internal-route"

// RouteStatusWriterAnnotation identifies which controller last wrote a route's
// Status.Ingress. Both the shared ingress controller and the CPO's HCP router
// use RouterName "router", making their writes indistinguishable from the route
// object alone. This annotation resolves that ambiguity for diagnosis.
const RouteStatusWriterAnnotation = "hypershift.openshift.io/route-status-writer"

// RemoveLabelMarker is a sentinel value that can be set on a label to indicate
// that the label should be removed during metadata preservation in ApplyManifest.
// This allows adapt functions to explicitly request label removal even when using
// ApplyManifest which normally preserves existing metadata.
const RemoveLabelMarker = "__REMOVE_LABEL__"

// ShortenRouteHostnameIfNeeded will return a shortened hostname if the route hostname will exceed
// the allowed DNS name size. If the hostname is not too long, an empty string is returned so that
// the default can be used.
func ShortenRouteHostnameIfNeeded(name, namespace string, baseDomain string) string {
	if baseDomain == "" {
		return ""
	}
	if len(name)+len(namespace)+1 < validation.DNS1123LabelMaxLength {
		return ""
	} else {
		return fmt.Sprintf("%s.%s", strings.TrimSuffix(ShortenName(name+"-"+namespace, "", validation.DNS1123LabelMaxLength), "-"), baseDomain)
	}
}

// ShortenName returns a name given a base ("deployment-5") and a suffix ("deploy")
// It will first attempt to join them with a dash. If the resulting name is longer
// than maxLength: if the suffix is too long, it will truncate the base name and add
// an 8-character hash of the [base]-[suffix] string.  If the suffix is not too long,
// it will truncate the base, add the hash of the base and return [base]-[hash]-[suffix]
// A truncated base never ends in '.', which would make the result an invalid DNS-1123
// name ("a.-[hash]").
// Source: openshift/origin v3.9.0 pkg/api/apihelpers/namer.go
func ShortenName(base, suffix string, maxLength int) string {
	if maxLength <= 0 {
		return ""
	}
	name := fmt.Sprintf("%s-%s", base, suffix)
	if len(name) <= maxLength {
		return name
	}

	baseLength := maxLength - 10 /*length of -hash-*/ - len(suffix)

	// if the suffix is too long, ignore it
	if baseLength < 0 {
		prefix := strings.TrimRight(base[0:min(len(base), max(0, maxLength-9))], ".")
		// Calculate hash on initial base-suffix string
		shortName := fmt.Sprintf("%s-%s", prefix, hash(name))
		return shortName[:min(maxLength, len(shortName))]
	}

	prefix := strings.TrimRight(base[0:baseLength], ".")
	// Calculate hash on initial base-suffix string
	return fmt.Sprintf("%s-%s-%s", prefix, hash(base), suffix)
}

// max returns the greater of its 2 inputs
func max(a, b int) int {
	if b > a {
		return b
	}
	return a
}

// min returns the lesser of its 2 inputs
func min(a, b int) int {
	if b < a {
		return b
	}
	return a
}

// hash calculates the hexadecimal representation (8-chars)
// of the hash of the passed in string using the FNV-a algorithm
func hash(s string) string {
	hash := fnv.New32a()
	hash.Write([]byte(s))
	intHash := hash.Sum32()
	result := fmt.Sprintf("%08x", intHash)
	return result
}

func ReconcileExternalRoute(route *routev1.Route, hostname string, defaultIngressDomain string, serviceName string, labelHCPRoutes bool) error {
	if labelHCPRoutes {
		AddHCPRouteLabel(route)
	} else {
		RemoveHCPRouteLabel(route)
	}
	if hostname != "" {
		route.Spec.Host = hostname
	} else {
		if route.Spec.Host == "" {
			route.Spec.Host = ShortenRouteHostnameIfNeeded(route.Name, route.Namespace, defaultIngressDomain)
		}
	}

	route.Spec.To = routev1.RouteTargetReference{
		Kind: "Service",
		Name: serviceName,
	}
	route.Spec.TLS = &routev1.TLSConfig{
		Termination:                   routev1.TLSTerminationPassthrough,
		InsecureEdgeTerminationPolicy: routev1.InsecureEdgeTerminationPolicyNone,
	}
	// remove annotation as external-dns will register the name if host is within the zone
	delete(route.Annotations, hyperv1.ExternalDNSHostnameAnnotation)
	return nil
}

func ReconcileInternalRoute(route *routev1.Route, hcName string, serviceName string) error {
	AddHCPRouteLabel(route)
	AddInternalRouteLabel(route)
	if route.Spec.Host == "" {
		route.Spec.Host = fmt.Sprintf("%s.apps.%s.hypershift.local", strings.TrimSuffix(route.Name, "-internal"), hcName)
	}
	route.Spec.To = routev1.RouteTargetReference{
		Kind: "Service",
		Name: serviceName,
	}
	route.Spec.TLS = &routev1.TLSConfig{
		Termination:                   routev1.TLSTerminationPassthrough,
		InsecureEdgeTerminationPolicy: routev1.InsecureEdgeTerminationPolicyNone,
	}
	return nil
}

func AddHCPRouteLabel(target crclient.Object) {
	labels := target.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[HCPRouteLabel] = target.GetNamespace()
	target.SetLabels(labels)
}

func RemoveHCPRouteLabel(target crclient.Object) {
	labels := target.GetLabels()
	if labels != nil {
		delete(labels, HCPRouteLabel)
		target.SetLabels(labels)
	}
}

// MarkHCPRouteLabelForRemoval sets the HCP route label to a special marker value
// that tells preserveOriginalMetadata (used by ApplyManifest) to remove it.
// This is needed when using the component framework with ApplyManifest, as opposed
// to createOrUpdate which directly modifies the existing object.
func MarkHCPRouteLabelForRemoval(target crclient.Object) {
	labels := target.GetLabels()
	if labels == nil {
		labels = make(map[string]string)
	}
	// Set the label to the removal marker so that preserveOriginalMetadata
	// will delete it from the existing object's labels
	labels[HCPRouteLabel] = RemoveLabelMarker
	target.SetLabels(labels)
}

func AddInternalRouteLabel(target crclient.Object) {
	labels := target.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[InternalRouteLabel] = "true"
	target.SetLabels(labels)
}

// LabelConsoleRouteForHCP applies the mode labels to a console operand
// Route the CPO owns: the default console and downloads Routes it
// reconciles while console placement is enabled. The CPO owns these labels
// entirely and sets AND clears them as the HCP's mode changes:
//
//   - Private-only HCPs: the Route gets the private visibility label
//     (external-dns ignores it; DNS comes from the PSC ExternalName services
//     instead) and the internal label (the private HCP router serves it).
//   - Public HCPs (Public and PublicAndPrivate): no visibility label (the
//     Route publishes the platform record itself, through external-dns's
//     openshift-route source) and no internal label (the management
//     cluster's router can serve the Route). A stale private visibility
//     label from a previous private-only period is cleared: the CPO owns
//     the label on its own Routes, and leaving it would keep external-dns
//     ignoring the platform record after a Private to PublicAndPrivate
//     transition.
//
// The HCP router label is applied or removed per LabelHCPRoutes. Unlike
// the ApplyManifest path this mutates the object directly, so stale labels
// are deleted rather than marked for removal. The visibility label of the
// console-operator's custom Routes is a different contract the CPO never
// touches (see LabelConsoleCustomRouteForHCP).
func LabelConsoleRouteForHCP(hcp *hyperv1.HostedControlPlane, route *routev1.Route) {
	if route.Labels == nil {
		route.Labels = map[string]string{}
	}

	if IsPublicHCP(hcp) {
		// Public or PublicAndPrivate: the Route publishes the platform
		// record itself and the management cluster's router can serve it.
		delete(route.Labels, hyperv1.RouteVisibilityLabel)
		delete(route.Labels, InternalRouteLabel)
	} else {
		// Private-only: invisible to external-dns, served by the private HCP
		// router.
		route.Labels[hyperv1.RouteVisibilityLabel] = hyperv1.RouteVisibilityPrivate
		route.Labels[InternalRouteLabel] = "true"
	}

	if LabelHCPRoutes(hcp) {
		route.Labels[HCPRouteLabel] = route.Namespace
	} else {
		delete(route.Labels, HCPRouteLabel)
	}
}

// ConsoleCustomRouteLabelsForHCP returns the complete label set the
// console-operator must apply verbatim to its custom Routes
// (console-custom, downloads-custom): the external-dns exclusion
// (route-visibility=private — a customer-owned hostname is never
// published) plus the router-admission labels (the HCP router label per
// LabelHCPRoutes and, on private-only HCPs, the internal label the
// private HCP router serves).
//
// The values are rendered into the console scheduling template, which is
// the operator's complete custom-route contract: the custom Routes are
// created already-admittable and carrying their router selection, so
// there is no unlabeled-route window (a Route without the admission label
// would fall to the management cluster's router). The CPO touches nothing
// on the operator's custom Routes — single writer per object — and mode
// transitions converge through the re-rendered template: the operator
// re-labels its custom Routes from the new values.
func ConsoleCustomRouteLabelsForHCP(hcp *hyperv1.HostedControlPlane) map[string]string {
	labels := map[string]string{
		hyperv1.RouteVisibilityLabel: hyperv1.RouteVisibilityPrivate,
	}
	if !IsPublicHCP(hcp) {
		labels[InternalRouteLabel] = "true"
	}
	if LabelHCPRoutes(hcp) {
		labels[HCPRouteLabel] = hcp.Namespace
	}
	return labels
}

// ReconcileConsoleRoute reconciles a default console operand Route the CPO
// owns (console, downloads) while console placement is enabled: the
// platform hostname (the same value rendered into the console config) as
// the host, the console-operator's operand Service as the target
// (operator-owned, the upstream placement behavior), TLS passthrough (the
// operand serves its own TLS and the SNI-routed HCP router dials it
// through), and the mode labels per LabelConsoleRouteForHCP. The Route
// must not carry the external-dns hostname annotation: the platform record
// comes from the Route's own host, never from an annotation external-dns
// would register on top of it.
func ReconcileConsoleRoute(route *routev1.Route, hcp *hyperv1.HostedControlPlane, hostname, serviceName string) error {
	LabelConsoleRouteForHCP(hcp, route)
	route.Spec.Host = hostname
	route.Spec.To = routev1.RouteTargetReference{
		Kind: "Service",
		Name: serviceName,
	}
	route.Spec.TLS = &routev1.TLSConfig{
		Termination:                   routev1.TLSTerminationPassthrough,
		InsecureEdgeTerminationPolicy: routev1.InsecureEdgeTerminationPolicyNone,
	}
	delete(route.Annotations, hyperv1.ExternalDNSHostnameAnnotation)
	return nil
}
