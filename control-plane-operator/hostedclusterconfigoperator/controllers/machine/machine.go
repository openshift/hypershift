package machine

import (
	"context"
	"fmt"
	"net/netip"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	hccomanifests "github.com/openshift/hypershift/pkg/manifests/hcco"
	"github.com/openshift/hypershift/support/capabilities"
	"github.com/openshift/hypershift/support/config"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kubevirtv1 "kubevirt.io/api/core/v1"
)

const (
	managedByValue = "control-plane-operator.hypershift.openshift.io"
)

func (r *reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	hcp := &hyperv1.HostedControlPlane{}
	if err := r.client.Get(ctx, r.hcpKey, hcp); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("not found", "HostedControlPlane", r.hcpKey)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get HostedControlPlane: %w", err)
	}
	switch hcp.Spec.Platform.Type {
	case hyperv1.KubevirtPlatform:
		if hcp.Spec.Platform.Kubevirt != nil {
			kubevirtPassthroughServices, err := r.findKubevirtPassthroughServices(ctx, hcp)
			if err != nil {
				return reconcile.Result{}, fmt.Errorf("failed finding kubevirt passthrough services: %w", err)
			}
			for _, kubevirtPassthroughService := range kubevirtPassthroughServices {
				if err := r.reconcileKubevirtPassthroughService(ctx, hcp, req.NamespacedName, &kubevirtPassthroughService); err != nil {
					return reconcile.Result{}, fmt.Errorf("failed reconciling kubevirt infra passthrough service endpoint slices: %w", err)
				}
			}
			if err := r.removeOrphanKubevirtPassthroughEndpointSlices(ctx, hcp); err != nil {
				return reconcile.Result{}, fmt.Errorf("failed removing orphan kubevirt passthrough endpoint slices: %w", err)
			}
		}
	}
	log.Info("Reconciled Machine")
	return reconcile.Result{}, nil
}

func (r *reconciler) findKubevirtPassthroughServices(ctx context.Context, hcp *hyperv1.HostedControlPlane) ([]corev1.Service, error) {
	kubevirtPassthroughServices := []corev1.Service{}

	// Add ingress passthrough service only if IngressCapability is enabled
	if capabilities.IsIngressCapabilityEnabled(hcp.Spec.Capabilities) {
		// Manifests for infra/mgmt cluster passthrough service
		cpService := hccomanifests.IngressDefaultIngressPassthroughService(kubevirtInfraNamespace(hcp))

		cpService.Name = fmt.Sprintf("%s-%s",
			hccomanifests.IngressDefaultIngressPassthroughServiceName,
			hcp.Spec.Platform.Kubevirt.GenerateID)

		err := r.kubevirtInfraClient.Get(ctx, client.ObjectKeyFromObject(cpService), cpService)
		if err != nil && !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("failed to get default ingress passthrough Service: %w", err)
		}
		if !apierrors.IsNotFound(err) {
			kubevirtPassthroughServices = append(kubevirtPassthroughServices, *cpService)
		}
	}

	kccmServiceList := &corev1.ServiceList{}
	if err := r.kubevirtInfraClient.List(ctx, kccmServiceList, client.InNamespace(kubevirtInfraNamespace(hcp)),
		client.HasLabels{tenantServiceNameLabelKey},
		client.MatchingLabels{clusterNameLabelKey: hcp.Labels[clusterNameLabelKey]},
	); err != nil {
		return nil, fmt.Errorf("failed listing kccm services: %w", err)
	}
	kubevirtPassthroughServices = append(kubevirtPassthroughServices, kccmServiceList.Items...)
	return kubevirtPassthroughServices, nil
}

func (r *reconciler) reconcileKubevirtPassthroughService(ctx context.Context, _ *hyperv1.HostedControlPlane, machineKey types.NamespacedName, cpService *corev1.Service) error {
	log := ctrl.LoggerFrom(ctx)

	// If there is a selector endpoints should not be generated
	if len(cpService.Spec.Selector) > 0 {
		return nil
	}

	if len(cpService.Spec.Ports) == 0 {
		return fmt.Errorf("missing default ingress passthrough Service %s/%s ports", cpService.Namespace, cpService.Name)
	}

	machine := &capiv1.Machine{}
	if err := r.client.Get(ctx, client.ObjectKey(machineKey), machine); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("not found", "Machine", r)
			return nil
		}
		return fmt.Errorf("failed to get Machine: %w", err)
	}

	ipv4MachineAddresses := []string{}
	ipv6MachineAddresses := []string{}
	ports := []discoveryv1.EndpointPort{}

	for _, machineAddress := range machine.Status.Addresses {
		if machineAddress.Type == capiv1.MachineInternalIP {
			parsedAddr, err := netip.ParseAddr(machineAddress.Address)
			if err != nil {
				return fmt.Errorf("parsing machine address (%s) in machine %s: %w", machineAddress.Address, machine.Name, err)
			}
			if parsedAddr.IsLinkLocalUnicast() {
				log.Info("Skipping link-local address for EndpointSlice", "address", machineAddress.Address, "machine", machine.Name)
				continue
			}
			// Use only the first address per family. CAPK PR #366 exposes all VMI
			// interface IPs (for dual-stack CSR approval), including ovn-k8s-mp0
			// management port IPs that are not routable from the management cluster.
			// This assumes CAPK reports the pod-network IP first; if CAPK changes
			// address ordering, this logic must be revisited.
			// See: OCPBUGS-95615, kubernetes-sigs/cluster-api-provider-kubevirt#366
			if parsedAddr.Is4() {
				if len(ipv4MachineAddresses) == 0 {
					ipv4MachineAddresses = append(ipv4MachineAddresses, machineAddress.Address)
				}
			} else {
				if len(ipv6MachineAddresses) == 0 {
					ipv6MachineAddresses = append(ipv6MachineAddresses, machineAddress.Address)
				}
			}
		}
	}
	for _, port := range cpService.Spec.Ports {
		ports = append(ports, discoveryv1.EndpointPort{
			Name:     &port.Name,
			Protocol: &port.Protocol,
			Port:     ptr.To(int32(port.TargetPort.IntValue())),
		})
	}

	tenant, err := r.tenantEndpointsForMirror(ctx, cpService)
	if err != nil {
		return err
	}

	ipAddressesByFamily := map[corev1.IPFamily][]string{
		corev1.IPv4Protocol: ipv4MachineAddresses,
		corev1.IPv6Protocol: ipv6MachineAddresses,
	}
	for _, ipFamily := range []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol} {
		if !serviceHasIPFamily(cpService, ipFamily) {
			continue
		}
		err := r.reconcileKubevirtPassthroughServiceEndpointsByIPFamily(ctx, machine, cpService, ipFamily, ipAddressesByFamily[ipFamily], ports, tenant.onMachineNode(ipFamily, machine))
		if err != nil {
			if apierrors.IsNotFound(err) {
				log.Info(fmt.Sprintf("waiting for kubevirt VM to be created before processing default ingress %s endpoints", ipFamily))
				return nil
			} else {
				return fmt.Errorf("failed to reconcile kubevirt default ingress %s endpoints: %w", ipFamily, err)
			}
		}
	}
	return nil
}

// reconcileKubevirtPassthroughServiceEndpointsByIPFamily writes the Machine's
// EndpointSlice for one IP family of the mirror Service. A non-nil local
// restricts the endpoint to Machines whose tenant node runs an endpoint of the
// tenant Service that kube-proxy would use, see tenantEndpointsForMirror.
func (r *reconciler) reconcileKubevirtPassthroughServiceEndpointsByIPFamily(ctx context.Context, machine *capiv1.Machine, cpService *corev1.Service, ipFamily corev1.IPFamily, machineAddresses []string, ports []discoveryv1.EndpointPort, local *tenantLocality) error {
	log := ctrl.LoggerFrom(ctx)
	endpointSlice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: cpService.Namespace,
			Name:      cpService.Name + "-" + machine.Name + "-" + strings.ToLower(string(ipFamily)),
		},
	}
	result, err := r.CreateOrUpdate(ctx, r.kubevirtInfraClient, endpointSlice, func() error {
		if len(endpointSlice.OwnerReferences) == 0 {
			// Machine infra ref is the KubevirtMachine which has the same name
			// as the kubevirt VirtualMachine CRD, but the namespace ca
			// can be different if kubevirt infra cluster is external
			vmKey := client.ObjectKey{
				Namespace: cpService.Namespace,
				Name:      machine.Spec.InfrastructureRef.Name,
			}
			vm := &kubevirtv1.VirtualMachine{}
			if err := r.kubevirtInfraClient.Get(ctx, vmKey, vm); err != nil {
				return err
			}
			ownerRef := config.OwnerRefFrom(vm)
			ownerRef.ApplyTo(endpointSlice)
		}

		if endpointSlice.Labels == nil {
			endpointSlice.Labels = map[string]string{}
		}
		endpointSlice.Labels[discoveryv1.LabelServiceName] = cpService.Name
		endpointSlice.Labels[discoveryv1.LabelManagedBy] = managedByValue
		endpointSlice.AddressType = discoveryv1.AddressType(ipFamily)
		if len(machineAddresses) > 0 && (local == nil || local.eligible()) {
			var nodeName *string
			vmi := &kubevirtv1.VirtualMachineInstance{}
			vmiKey := client.ObjectKey{Namespace: cpService.Namespace, Name: machine.Spec.InfrastructureRef.Name}
			if err := r.kubevirtInfraClient.Get(ctx, vmiKey, vmi); err != nil {
				if !apierrors.IsNotFound(err) {
					return fmt.Errorf("failed to get VMI for endpoint locality: %w", err)
				}
			} else if vmi.Status.NodeName != "" {
				// Keep nodeName while the VMI terminates: with
				// externalTrafficPolicy=Local, kube-proxy can only fall back to
				// a serving, terminating endpoint that is local to the node.
				nodeName = ptr.To(vmi.Status.NodeName)
			}
			conditions := machineToEndpointConditions(machine)
			if local != nil {
				conditions = local.restrict(conditions)
			}
			endpointSlice.Endpoints = []discoveryv1.Endpoint{{
				Addresses:  machineAddresses,
				NodeName:   nodeName,
				Conditions: conditions,
			}}
		} else {
			endpointSlice.Endpoints = []discoveryv1.Endpoint{}
		}
		endpointSlice.Ports = ports
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to reconcile kubevirt default ingress %s endpoints: %w", ipFamily, err)
	}
	log.Info(fmt.Sprintf("Reconciled kubevirt default ingress %s endpoints", ipFamily), "result", result)
	return nil
}

// tenantLocality summarizes the tenant endpoints of a Service on one tenant
// node for one IP family, the way kube-proxy on that node picks local
// endpoints for externalTrafficPolicy Local.
type tenantLocality struct {
	// ready is true when at least one endpoint on the node is ready.
	ready bool
	// fallback is true when at least one endpoint on the node is both
	// serving and terminating. kube-proxy only uses such endpoints when no
	// ready local endpoint is left.
	fallback bool
}

// eligible reports whether kube-proxy on the tenant node forwards NodePort
// traffic to a local endpoint.
func (l tenantLocality) eligible() bool {
	return l.ready || l.fallback
}

// restrict narrows the Machine's endpoint conditions to what the tenant
// endpoints on its node serve. Without a ready tenant endpoint the endpoint
// is only offered as a serving, terminating fallback, so kube-proxy in the
// infra cluster prefers Machines with ready tenant endpoints. The Machine's own
// termination is kept either way.
func (l tenantLocality) restrict(conditions discoveryv1.EndpointConditions) discoveryv1.EndpointConditions {
	return discoveryv1.EndpointConditions{
		Ready:       ptr.To(ptr.Deref(conditions.Ready, false) && l.ready),
		Serving:     conditions.Serving,
		Terminating: ptr.To(ptr.Deref(conditions.Terminating, false) || !l.ready),
	}
}

// tenantEndpoints maps IP family and tenant node to the tenant Service's
// endpoints there.
type tenantEndpoints map[discoveryv1.AddressType]map[string]tenantLocality

// onMachineNode returns nil when the mirror forwards to every Machine.
// Otherwise it returns what the tenant endpoints of the IP family report on
// the Machine's tenant node; a Machine without a node has none.
func (t tenantEndpoints) onMachineNode(ipFamily corev1.IPFamily, machine *capiv1.Machine) *tenantLocality {
	if t == nil {
		return nil
	}
	local := &tenantLocality{}
	if machine.Status.NodeRef.IsDefined() {
		*local = t[discoveryv1.AddressType(ipFamily)][machine.Status.NodeRef.Name]
	}
	return local
}

// requiresTenantEndpointLocality reports whether a mirror Service may only
// forward to Machines that run an endpoint of its tenant Service. With
// externalTrafficPolicy Local the tenant node drops NodePort traffic it has no
// local endpoint for, so the mirror must not announce or forward to such a
// Machine.
func requiresTenantEndpointLocality(cpService *corev1.Service) bool {
	return cpService.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyLocal &&
		cpService.Labels[tenantServiceNameLabelKey] != "" &&
		cpService.Labels[tenantServiceNamespaceLabelKey] != ""
}

// tenantEndpointsForMirror returns nil when the mirror Service forwards to
// every Machine. Otherwise it returns the tenant Service's endpoints by IP
// family and tenant node.
func (r *reconciler) tenantEndpointsForMirror(ctx context.Context, cpService *corev1.Service) (tenantEndpoints, error) {
	if !requiresTenantEndpointLocality(cpService) {
		return nil, nil
	}
	slices := &discoveryv1.EndpointSliceList{}
	if err := r.tenantClient.List(ctx, slices,
		client.InNamespace(cpService.Labels[tenantServiceNamespaceLabelKey]),
		client.MatchingFields{endpointSliceServiceIndex: mirrorTenantServiceKeys(cpService)[0]},
	); err != nil {
		return nil, fmt.Errorf("failed listing tenant endpoint slices for service %s/%s: %w",
			cpService.Labels[tenantServiceNamespaceLabelKey], cpService.Labels[tenantServiceNameLabelKey], err)
	}
	tenant := tenantEndpoints{}
	for i := range slices.Items {
		byNode := tenant[slices.Items[i].AddressType]
		if byNode == nil {
			byNode = map[string]tenantLocality{}
			tenant[slices.Items[i].AddressType] = byNode
		}
		addTenantEndpointsByNode(byNode, &slices.Items[i])
	}
	return tenant, nil
}

// addTenantEndpointsByNode adds the endpoints of one tenant EndpointSlice,
// which all share its IP family, to a per node summary. Endpoints not yet
// placed on a node are skipped. Conditions follow the EndpointSlice API: an
// unset ready or serving means true, an unset terminating means false.
func addTenantEndpointsByNode(byNode map[string]tenantLocality, slice *discoveryv1.EndpointSlice) {
	for _, endpoint := range slice.Endpoints {
		if endpoint.NodeName == nil || *endpoint.NodeName == "" {
			continue
		}
		ready := ptr.Deref(endpoint.Conditions.Ready, true)
		serving := ptr.Deref(endpoint.Conditions.Serving, true)
		terminating := ptr.Deref(endpoint.Conditions.Terminating, false)
		summary := byNode[*endpoint.NodeName]
		summary.ready = summary.ready || ready
		summary.fallback = summary.fallback || (serving && terminating)
		byNode[*endpoint.NodeName] = summary
	}
}

func serviceHasIPFamily(service *corev1.Service, ipFamilyToFind corev1.IPFamily) bool {
	for _, ipFamily := range service.Spec.IPFamilies {
		if ipFamily == ipFamilyToFind {
			return true
		}
	}
	return false
}

func kubevirtInfraNamespace(hcp *hyperv1.HostedControlPlane) string {
	if hcp.Spec.Platform.Kubevirt.Credentials != nil {
		return hcp.Spec.Platform.Kubevirt.Credentials.InfraNamespace
	}
	return hcp.Namespace
}

func (r *reconciler) removeOrphanKubevirtPassthroughEndpointSlices(ctx context.Context, hcp *hyperv1.HostedControlPlane) error {
	namespace := kubevirtInfraNamespace(hcp)
	endpointSliceList := discoveryv1.EndpointSliceList{}
	managedByControlPlaneOperator := client.MatchingLabels{discoveryv1.LabelManagedBy: managedByValue}
	if err := r.kubevirtInfraClient.List(ctx, &endpointSliceList, client.InNamespace(namespace), managedByControlPlaneOperator); err != nil {
		return fmt.Errorf("failed finding endpoint slices managed by control plane operator: %w", err)
	}

	for _, endpointSlice := range endpointSliceList.Items {
		serviceName := endpointSlice.Labels[discoveryv1.LabelServiceName]
		if serviceName == "" {
			continue
		}
		err := r.kubevirtInfraClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: serviceName}, &corev1.Service{})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed looking for service referencing endpoint slices managed by control plane operator: %w", err)
		}
		if apierrors.IsNotFound(err) {
			if err := r.kubevirtInfraClient.Delete(ctx, &endpointSlice); err != nil {
				return fmt.Errorf("failed deleting orphan kubevirt passthrough endpoint slice: %w", err)
			}
		}
	}
	return nil
}

func machineToEndpointConditions(machine *capiv1.Machine) discoveryv1.EndpointConditions {
	// Either signal marks the machine as going away: the DeletionTimestamp may be
	// set before the phase transitions to Deleting.
	deleting := machine.DeletionTimestamp != nil || machine.Status.GetTypedPhase() == capiv1.MachinePhaseDeleting
	ready := isMachineReady(machine)
	return discoveryv1.EndpointConditions{
		Ready:       ptr.To(ready && !deleting),
		Serving:     ptr.To(ready),
		Terminating: ptr.To(deleting),
	}
}

// isMachineReady determines if the machine is ready to serve traffic.
// It checks structured conditions first (the canonical signal in CAPI v1beta2),
// then falls back to phase for backward compatibility with v1beta1-era controllers
// that may not populate conditions.
func isMachineReady(machine *capiv1.Machine) bool {
	if ready, found := getMachineConditionStatus(machine, capiv1.MachineReadyCondition); found {
		return ready
	}
	infraReady, infraFound := getMachineConditionStatus(machine, capiv1.MachineInfrastructureReadyCondition)
	nodeHealthy, nodeFound := getMachineConditionStatus(machine, capiv1.MachineNodeHealthyCondition)
	// A secondary condition that is present but not true means the machine is not
	// ready, even if its companion condition has not been written yet (which can
	// happen during provisioning). Only fall through to the phase check when no
	// present secondary condition contradicts readiness; otherwise the phase
	// fallback could advertise a not-yet-ready machine as ready.
	if (infraFound && !infraReady) || (nodeFound && !nodeHealthy) {
		return false
	}
	if infraFound && nodeFound {
		return infraReady && nodeHealthy
	}
	return machine.Status.GetTypedPhase() == capiv1.MachinePhaseRunning
}

func getMachineConditionStatus(machine *capiv1.Machine, conditionType string) (status bool, found bool) {
	for _, c := range machine.Status.Conditions {
		if c.Type == conditionType {
			return c.Status == metav1.ConditionTrue, true
		}
	}
	return false, false
}
