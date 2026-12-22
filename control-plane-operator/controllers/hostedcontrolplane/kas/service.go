package kas

import (
	"fmt"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	cpomanifests "github.com/openshift/hypershift/pkg/manifests/cpo"
	"github.com/openshift/hypershift/support/azureutil"
	"github.com/openshift/hypershift/support/config"
	"github.com/openshift/hypershift/support/events"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/netutil"

	routev1 "github.com/openshift/api/route/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/duration"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

const AWSNLBAnnotation = "service.beta.kubernetes.io/aws-load-balancer-type"

func kasLabels() map[string]string {
	return map[string]string{
		"app":                              "kube-apiserver",
		hyperv1.ControlPlaneComponentLabel: "kube-apiserver",
	}
}

func ReconcileService(svc *corev1.Service, strategy *hyperv1.ServicePublishingStrategy, owner *metav1.OwnerReference, apiServerServicePort int, apiAllowedCIDRBlocks []string, hcp *hyperv1.HostedControlPlane) error {
	// CreateOrUpdate leaves ResourceVersion empty only when it did not find an
	// existing object and will create the Service.
	isCreate := svc.ResourceVersion == ""
	isPublic := netutil.IsPublicHCP(hcp)
	isPrivate := netutil.IsPrivateHCP(hcp)
	k8sutil.EnsureOwnerRef(svc, owner)
	if svc.Spec.Selector == nil {
		svc.Spec.Selector = kasLabels()
	}
	// Ensure labels propagate to endpoints so service
	// monitors can select them
	if svc.Labels == nil {
		svc.Labels = map[string]string{}
	}
	for k, v := range kasLabels() {
		svc.Labels[k] = v
	}

	var portSpec corev1.ServicePort
	if len(svc.Spec.Ports) > 0 {
		portSpec = svc.Spec.Ports[0]
	} else {
		svc.Spec.Ports = []corev1.ServicePort{portSpec}
	}

	// Setting this to PreferDualStack will make the service to be created with IPv4 and IPv6 addresses if the management cluster is dual stack.
	IPFamilyPolicy := corev1.IPFamilyPolicyPreferDualStack
	svc.Spec.IPFamilyPolicy = &IPFamilyPolicy

	portSpec.Port = int32(apiServerServicePort)
	portSpec.Protocol = corev1.ProtocolTCP
	portSpec.TargetPort = intstr.FromString("client")
	if svc.Annotations == nil {
		svc.Annotations = map[string]string{}
	}

	switch strategy.Type {
	case hyperv1.LoadBalancer:
		// Deterministic LB fields only apply to a Service that ends up as type
		// LoadBalancer: Kubernetes forbids spec.loadBalancerClass on any other
		// type. Private-only clusters fall back to ClusterIP here and their LB
		// is reconciled by ReconcilePrivateService.
		// Apply user-provided service annotations per-key BEFORE CPO's own
		// annotations, so CPO-managed keys take precedence on collision.
		if isPublic && strategy.LoadBalancer != nil {
			for k, v := range strategy.LoadBalancer.ServiceAnnotations {
				// CPO owns the NLB type annotation on AWS: the admission policy
				// blocks changing it after creation (OCPBUGS-16728), and on
				// updates CPO no longer re-writes it, so a user-supplied value
				// would make every update fail. Skip it on AWS only; on other
				// platforms the key is not operator-managed and passthrough is
				// expected to work.
				if k == AWSNLBAnnotation && hcp.Spec.Platform.Type == hyperv1.AWSPlatform {
					continue
				}
				svc.Annotations[k] = v
			}
			// loadBalancerClass is immutable on Kubernetes Services, but it may be
			// set when creating a Service or when updating one to type LoadBalancer.
			// The latter covers a private -> public endpoint access transition, where
			// this Service already exists as ClusterIP.
			if strategy.LoadBalancer.LoadBalancerClass != "" &&
				(isCreate || svc.Spec.Type != corev1.ServiceTypeLoadBalancer) {
				svc.Spec.LoadBalancerClass = ptr.To(strategy.LoadBalancer.LoadBalancerClass)
			}
		}
		// AWS requires the load balancer type annotation to remain unchanged after
		// Service creation. The cluster-wide ValidatingAdmissionPolicy
		// "openshift-cloud-controller-manager-cloud-provider-aws" (OCPBUGS-16728)
		// blocks any UPDATE that adds, removes, or changes this annotation. Seed it
		// only on CREATE, which the policy does not match, even for private services
		// that may become public LoadBalancer services when endpoint access changes.
		if isCreate && hcp.Spec.Platform.Type == hyperv1.AWSPlatform {
			svc.Annotations[AWSNLBAnnotation] = "nlb"
		}
		if isPublic {
			svc.Spec.Type = corev1.ServiceTypeLoadBalancer
			if strategy.LoadBalancer != nil && strategy.LoadBalancer.Hostname != "" {
				svc.Annotations[hyperv1.ExternalDNSHostnameAnnotation] = strategy.LoadBalancer.Hostname
			}
			if !azureutil.IsAroHCPByHCP(hcp) {
				svc.Spec.LoadBalancerSourceRanges = apiAllowedCIDRBlocks
			}

			applyAzurePIPAnnotation(svc, hcp, isCreate, &portSpec)

			if isPrivate {
				// AWS Private link requires endpoint and service endpoints to exist in the same underlying zone.
				// To ensure that requirement is satisfied in Regions with more than 3 zones, managed services create subnets in all of them.
				// That and having this enabled in the load balancers would make the private link communication to always succeed.
				// Without this the connection might go to a subnet without Node and so it would be rejected.
				// In-tree AWS cloud provider annotation for cross-zone load balancing (OpenShift management clusters).
				svc.Annotations["service.beta.kubernetes.io/aws-load-balancer-cross-zone-load-balancing-enabled"] = "true"
				// AWS Load Balancer Controller annotation for cross-zone load balancing (EKS Auto Mode).
				svc.Annotations["service.beta.kubernetes.io/aws-load-balancer-attributes"] = "load_balancing.cross_zone.enabled=true"
			}
		} else {
			svc.Spec.Type = corev1.ServiceTypeClusterIP
		}
	case hyperv1.NodePort:
		svc.Spec.Type = corev1.ServiceTypeNodePort
		if portSpec.NodePort == 0 && strategy.NodePort != nil {
			portSpec.NodePort = strategy.NodePort.Port
		}
	case hyperv1.Route:
		if hcp.Spec.Platform.Type != hyperv1.IBMCloudPlatform || svc.Spec.Type != corev1.ServiceTypeNodePort {
			svc.Spec.Type = corev1.ServiceTypeClusterIP
		}
	default:
		return fmt.Errorf("invalid publishing strategy for Kube API server service: %s", strategy.Type)
	}
	svc.Spec.Ports[0] = portSpec

	return nil
}

// isAzureOrKubeVirtOnAzure returns true when the HCP runs on Azure or on a
// KubeVirt platform whose management cluster is Azure. In both cases the Azure
// cloud-provider manages the LoadBalancer, so a dedicated Public IP is needed
// to avoid port 6443 collision with the management cluster's KAS.
func isAzureOrKubeVirtOnAzure(hcp *hyperv1.HostedControlPlane) bool {
	if hcp.Spec.Platform.Type == hyperv1.AzurePlatform {
		return true
	}
	return hcp.Spec.Platform.Type == hyperv1.KubevirtPlatform &&
		hcp.Annotations[hyperv1.ManagementPlatformAnnotation] == string(hyperv1.AzurePlatform)
}

func ReconcileServiceClusterIP(svc *corev1.Service, owner *metav1.OwnerReference) error {
	k8sutil.EnsureOwnerRef(svc, owner)
	if svc.Spec.Selector == nil {
		svc.Spec.Selector = kasLabels()
	}
	// Ensure labels propagate to endpoints so service
	// monitors can select them
	if svc.Labels == nil {
		svc.Labels = map[string]string{}
	}
	for k, v := range kasLabels() {
		svc.Labels[k] = v
	}

	var portSpec corev1.ServicePort
	if len(svc.Spec.Ports) > 0 {
		portSpec = svc.Spec.Ports[0]
	} else {
		svc.Spec.Ports = []corev1.ServicePort{portSpec}
	}

	portSpec.Port = int32(config.KASSVCPort)
	portSpec.Protocol = corev1.ProtocolTCP
	portSpec.TargetPort = intstr.FromString("client")
	if svc.Annotations == nil {
		svc.Annotations = map[string]string{}
	}
	svc.Spec.Type = corev1.ServiceTypeClusterIP
	svc.Spec.Ports[0] = portSpec
	return nil
}

func ReconcileServiceStatus(svc *corev1.Service, strategy *hyperv1.ServicePublishingStrategy, apiServerPort int, messageCollector events.MessageCollector) (host string, port int32, message string, err error) {
	switch strategy.Type {
	case hyperv1.LoadBalancer:
		if message, err := k8sutil.CollectLBMessageIfNotProvisioned(svc, messageCollector); err != nil || message != "" {
			return host, port, message, err
		}
		port = int32(apiServerPort)
		switch {
		case strategy.LoadBalancer != nil && strategy.LoadBalancer.Hostname != "":
			host = strategy.LoadBalancer.Hostname
		case svc.Status.LoadBalancer.Ingress[0].Hostname != "":
			host = svc.Status.LoadBalancer.Ingress[0].Hostname
		case svc.Status.LoadBalancer.Ingress[0].IP != "":
			host = svc.Status.LoadBalancer.Ingress[0].IP
		}
	case hyperv1.NodePort:
		if strategy.NodePort == nil {
			err = fmt.Errorf("strategy details not specified for API server nodeport type service")
			return
		}
		if len(svc.Spec.Ports) == 0 {
			return
		}
		if svc.Spec.Ports[0].NodePort == 0 {
			return
		}
		port = svc.Spec.Ports[0].NodePort
		host = strategy.NodePort.Address
	case hyperv1.Route:
		if message, err := k8sutil.CollectLBMessageIfNotProvisioned(svc, messageCollector); err != nil || message != "" {
			return host, port, message, err
		}
		switch {
		case strategy.Route != nil && strategy.Route.Hostname != "":
			host = strategy.Route.Hostname
		case svc.Status.LoadBalancer.Ingress[0].Hostname != "":
			host = svc.Status.LoadBalancer.Ingress[0].Hostname
		case svc.Status.LoadBalancer.Ingress[0].IP != "":
			host = svc.Status.LoadBalancer.Ingress[0].IP
		}
		port = 443
	}
	return
}

// applyAzurePIPAnnotation binds the KAS load balancer Service to a dedicated
// Azure Public IP on CREATE and keeps the standard 6443 port whenever the
// annotation is present. ARO-HCP is excluded because it uses Swift networking;
// existing clusters keep 7443 until they have the dedicated PIP.
func applyAzurePIPAnnotation(svc *corev1.Service, hcp *hyperv1.HostedControlPlane, isCreate bool, portSpec *corev1.ServicePort) {
	if isCreate && !azureutil.IsAroHCPByHCP(hcp) && isAzureOrKubeVirtOnAzure(hcp) && hcp.Spec.InfraID != "" {
		svc.Annotations[azureutil.PIPNameAnnotation] = hcp.Spec.InfraID + "-kas-pip"
	}
	// Once the annotation is present (from CREATE or a prior reconcile), always
	// use the standard port. Later reconciliations must not revert to 7443 from
	// the caller's apiServerServicePort default.
	if _, hasPIP := svc.Annotations[azureutil.PIPNameAnnotation]; hasPIP {
		portSpec.Port = int32(config.KASSVCPort)
	}
}

func ReconcilePrivateService(svc *corev1.Service, hcp *hyperv1.HostedControlPlane, owner *metav1.OwnerReference) error {
	// CreateOrUpdate leaves ResourceVersion empty only when it did not find an
	// existing object and will create the Service.
	isCreate := svc.ResourceVersion == ""
	k8sutil.EnsureOwnerRef(svc, owner)
	svc.Spec.Selector = kasLabels()

	// Setting this to PreferDualStack will make the service to be created with IPv4 and IPv6 addresses if the management cluster is dual stack.
	IPFamilyPolicy := corev1.IPFamilyPolicyPreferDualStack
	svc.Spec.IPFamilyPolicy = &IPFamilyPolicy

	var portSpec corev1.ServicePort
	if len(svc.Spec.Ports) > 0 {
		portSpec = svc.Spec.Ports[0]
	} else {
		svc.Spec.Ports = []corev1.ServicePort{portSpec}
	}

	portSpec.Port = int32(config.KASSVCPort)
	if hcp.Spec.Platform.Type == hyperv1.IBMCloudPlatform {
		portSpec.Port = int32(config.KASSVCIBMCloudPort)
	}
	// Azure uses port 7443 for the private service LB because port 6443 collides with
	// the management cluster's KAS on the shared Azure internal load balancer.
	// See https://bugzilla.redhat.com/show_bug.cgi?id=2060650
	if hcp.Spec.Platform.Type == hyperv1.AzurePlatform {
		portSpec.Port = int32(config.KASSVCLBAzurePort)
	}
	portSpec.Protocol = corev1.ProtocolTCP
	portSpec.TargetPort = intstr.FromString("client")
	svc.Spec.Type = corev1.ServiceTypeLoadBalancer
	if svc.Annotations == nil {
		svc.Annotations = map[string]string{}
	}

	apiServerStrategy := netutil.ServicePublishingStrategyByTypeForHCP(hcp, hyperv1.APIServer)
	if apiServerStrategy != nil && apiServerStrategy.LoadBalancer != nil {
		// serviceAnnotations carry the address, so only the Service exposing the
		// primary endpoint gets them: requesting one address on both KAS Services
		// leaves whichever load balancer loses the race pending forever. Endpoint
		// access is mutable, so they are also removed again once a public endpoint
		// appears and the public Service takes over as primary.
		// They are applied per-key, BEFORE CPO's own platform annotations below,
		// so CPO-managed keys take precedence on collision.
		if netutil.IsPublicHCP(hcp) {
			for k := range apiServerStrategy.LoadBalancer.ServiceAnnotations {
				// CPO owns the NLB type annotation on AWS and the admission
				// policy blocks removing it after creation (OCPBUGS-16728).
				// Skip it on AWS only; other platforms do not manage this key.
				if k == AWSNLBAnnotation && hcp.Spec.Platform.Type == hyperv1.AWSPlatform {
					continue
				}
				delete(svc.Annotations, k)
			}
		} else {
			for k, v := range apiServerStrategy.LoadBalancer.ServiceAnnotations {
				if k == AWSNLBAnnotation && hcp.Spec.Platform.Type == hyperv1.AWSPlatform {
					continue
				}
				svc.Annotations[k] = v
			}
		}
		// loadBalancerClass selects the provisioning controller rather than an
		// address, so every LoadBalancer Service needs it regardless of which one
		// is primary. This Service is always a LoadBalancer and Kubernetes makes
		// the field immutable once set, hence create only.
		if isCreate && apiServerStrategy.LoadBalancer.LoadBalancerClass != "" {
			svc.Spec.LoadBalancerClass = ptr.To(apiServerStrategy.LoadBalancer.LoadBalancerClass)
		}
	}

	switch hcp.Spec.Platform.Type {
	case hyperv1.AzurePlatform:
		svc.Annotations[azureutil.InternalLoadBalancerAnnotation] = azureutil.InternalLoadBalancerValue
	default:
		// In-tree AWS cloud provider annotation for cross-zone load balancing (OpenShift management clusters).
		svc.Annotations["service.beta.kubernetes.io/aws-load-balancer-cross-zone-load-balancing-enabled"] = "true"
		// AWS Load Balancer Controller annotation for cross-zone load balancing (EKS Auto Mode).
		svc.Annotations["service.beta.kubernetes.io/aws-load-balancer-attributes"] = "load_balancing.cross_zone.enabled=true"
		svc.Annotations["service.beta.kubernetes.io/aws-load-balancer-internal"] = "true"
		if isCreate && hcp.Spec.Platform.Type == hyperv1.AWSPlatform {
			svc.Annotations[AWSNLBAnnotation] = "nlb"
		}
	}
	svc.Spec.Ports[0] = portSpec
	return nil
}

func ReconcileExternalPublicRoute(route *routev1.Route, owner *metav1.OwnerReference, hostname string) error {
	return reconcileExternalRoute(route, owner, hostname)
}

func ReconcileExternalPrivateRoute(route *routev1.Route, owner *metav1.OwnerReference, hostname string) error {
	if err := reconcileExternalRoute(route, owner, hostname); err != nil {
		return err
	}
	if route.Labels == nil {
		route.Labels = map[string]string{}
	}
	route.Labels[hyperv1.RouteVisibilityLabel] = hyperv1.RouteVisibilityPrivate
	netutil.AddInternalRouteLabel(route)
	return nil
}

func reconcileExternalRoute(route *routev1.Route, owner *metav1.OwnerReference, hostname string) error {
	if hostname == "" {
		return fmt.Errorf("route hostname is required for service APIServer")
	}
	k8sutil.EnsureOwnerRef(route, owner)
	netutil.AddHCPRouteLabel(route)
	route.Spec.Host = hostname
	route.Spec.To = routev1.RouteTargetReference{
		Kind: "Service",
		Name: cpomanifests.KubeAPIServerService("").Name,
	}
	route.Spec.TLS = &routev1.TLSConfig{
		Termination:                   routev1.TLSTerminationPassthrough,
		InsecureEdgeTerminationPolicy: routev1.InsecureEdgeTerminationPolicyNone,
	}
	// remove annotation as external-dns will register the name if host is within the zone
	delete(route.Annotations, hyperv1.ExternalDNSHostnameAnnotation)
	return nil
}

func ReconcileInternalRoute(route *routev1.Route, owner *metav1.OwnerReference) error {
	k8sutil.EnsureOwnerRef(route, owner)
	route.Spec.Host = fmt.Sprintf("api.%s.hypershift.local", owner.Name)
	// Assumes owner is the HCP
	return netutil.ReconcileInternalRoute(route, "", cpomanifests.KubeAPIServerService("").Name)
}

func ReconcileKonnectivityServerService(svc *corev1.Service, ownerRef config.OwnerRef, strategy *hyperv1.ServicePublishingStrategy, hcp *hyperv1.HostedControlPlane) error {
	ownerRef.ApplyTo(svc)
	svc.Spec.Selector = kasLabels()
	var portSpec corev1.ServicePort
	if len(svc.Spec.Ports) > 0 {
		portSpec = svc.Spec.Ports[0]
	} else {
		svc.Spec.Ports = []corev1.ServicePort{portSpec}
	}
	portSpec.Port = int32(KonnectivityServerPort)
	portSpec.Protocol = corev1.ProtocolTCP
	portSpec.TargetPort = intstr.FromInt(KonnectivityServerPort)
	switch strategy.Type {
	case hyperv1.LoadBalancer:
		svc.Spec.Type = corev1.ServiceTypeLoadBalancer
		if strategy.LoadBalancer != nil && strategy.LoadBalancer.Hostname != "" {
			if svc.Annotations == nil {
				svc.Annotations = map[string]string{}
			}
			svc.Annotations[hyperv1.ExternalDNSHostnameAnnotation] = strategy.LoadBalancer.Hostname
		}
	case hyperv1.NodePort:
		svc.Spec.Type = corev1.ServiceTypeNodePort
		if portSpec.NodePort == 0 && strategy.NodePort != nil {
			portSpec.NodePort = strategy.NodePort.Port
		}
	case hyperv1.Route:
		if hcp.Spec.Platform.Type != hyperv1.IBMCloudPlatform || svc.Spec.Type != corev1.ServiceTypeNodePort {
			svc.Spec.Type = corev1.ServiceTypeClusterIP
		}
	default:
		return fmt.Errorf("invalid publishing strategy for Konnectivity service: %s", strategy.Type)
	}
	svc.Spec.Ports[0] = portSpec
	return nil
}

func ReconcileKonnectivityExternalRoute(route *routev1.Route, ownerRef config.OwnerRef, hostname string, defaultIngressDomain string, labelHCPRoutes bool) error {
	ownerRef.ApplyTo(route)
	if err := netutil.ReconcileExternalRoute(route, hostname, defaultIngressDomain, manifests.KonnectivityServerService(route.Namespace).Name, labelHCPRoutes); err != nil {
		return err
	}
	if route.Annotations == nil {
		route.Annotations = map[string]string{}
	}
	route.Annotations["haproxy.router.openshift.io/balance"] = "roundrobin"
	return nil
}

func ReconcileKonnectivityInternalRoute(route *routev1.Route, ownerRef config.OwnerRef) error {
	ownerRef.ApplyTo(route)
	// Assumes ownerRef is the HCP
	if err := netutil.ReconcileInternalRoute(route, ownerRef.Reference.Name, manifests.KonnectivityServerService(route.Namespace).Name); err != nil {
		return err
	}
	if route.Annotations == nil {
		route.Annotations = map[string]string{}
	}
	route.Annotations["haproxy.router.openshift.io/balance"] = "roundrobin"
	return nil
}

func ReconcileKonnectivityServerServiceStatus(svc *corev1.Service, route *routev1.Route, strategy *hyperv1.ServicePublishingStrategy, messageCollector events.MessageCollector) (host string, port int32, message string, err error) {
	switch strategy.Type {
	case hyperv1.LoadBalancer:
		if len(svc.Status.LoadBalancer.Ingress) == 0 {
			message = fmt.Sprintf("Konnectivity load balancer is not provisioned; %v since creation", duration.ShortHumanDuration(time.Since(svc.ObjectMeta.CreationTimestamp.Time)))
			var messages []string
			messages, err = messageCollector.ErrorMessages(svc)
			if err != nil {
				err = fmt.Errorf("failed to get events for service %s/%s: %w", svc.Namespace, svc.Name, err)
				return
			}
			if len(messages) > 0 {
				message = fmt.Sprintf("Konnectivity load balancer is not provisioned: %s", strings.Join(messages, "; "))
			}
			return
		}
		port = int32(KonnectivityServerPort)
		switch {
		case strategy.LoadBalancer != nil && strategy.LoadBalancer.Hostname != "":
			host = strategy.LoadBalancer.Hostname
		case svc.Status.LoadBalancer.Ingress[0].Hostname != "":
			host = svc.Status.LoadBalancer.Ingress[0].Hostname
		case svc.Status.LoadBalancer.Ingress[0].IP != "":
			host = svc.Status.LoadBalancer.Ingress[0].IP
		}
	case hyperv1.NodePort:
		if strategy.NodePort == nil {
			err = fmt.Errorf("strategy details not specified for Konnectivity nodeport type service")
			return
		}
		if len(svc.Spec.Ports) == 0 {
			return
		}
		if svc.Spec.Ports[0].NodePort == 0 {
			return
		}
		port = svc.Spec.Ports[0].NodePort
		host = strategy.NodePort.Address
	case hyperv1.Route:
		if strategy.Route != nil && strategy.Route.Hostname != "" {
			host = strategy.Route.Hostname
			port = 443
			return
		}
		if route.Spec.Host == "" {
			return
		}
		port = 443
		host = route.Spec.Host
	}
	return
}
