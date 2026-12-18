package machine

import (
	"context"
	"fmt"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/client/clientset/clientset/scheme"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/onsi/gomega/format"
	"gopkg.in/yaml.v2"
	kubevirtv1 "kubevirt.io/api/core/v1"
)

func TestReconcileDefaultIngressEndpoints(t *testing.T) {
	format.MaxLength = 0

	machineTypeMeta := metav1.TypeMeta{
		Kind:       "Machine",
		APIVersion: capiv1.GroupVersion.String(),
	}
	vmTypeMeta := metav1.TypeMeta{
		Kind:       "VirtualMachine",
		APIVersion: kubevirtv1.GroupVersion.String(),
	}
	newObjectMeta := func(namespace, name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
			UID:       types.UID(name + "-uid"),
		}
	}
	kubevirtHCP := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ns1",
			Name:      "cluster1",
			Labels: map[string]string{
				clusterNameLabelKey: "cluster1",
			},
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.KubevirtPlatform,
				Kubevirt: &hyperv1.KubevirtPlatformSpec{
					GenerateID: "foobar",
				},
			},
			Capabilities: &hyperv1.Capabilities{
				Enabled: []hyperv1.OptionalCapability{
					hyperv1.IngressCapability,
				},
			},
		},
	}

	worker1Meta := newObjectMeta("ns1", "worker1")
	vmWorker1Meta := newObjectMeta("ns1", "vm-worker1")
	worker2Meta := newObjectMeta("ns1", "worker2")
	vmWorker2Meta := newObjectMeta("ns1", "vm-worker2")

	addressesByMachine := map[string][]string{
		worker1Meta.Name: {"192.168.1.3", "2001:db8:a0b:12f0::3"},
		worker2Meta.Name: {"192.168.1.4", "2001:db8:a0b:12f0::4"},
	}

	protocolTCP := corev1.ProtocolTCP
	pairOfVirtualMachines := []kubevirtv1.VirtualMachine{
		{
			TypeMeta:   vmTypeMeta,
			ObjectMeta: vmWorker1Meta,
		},
		{
			TypeMeta:   vmTypeMeta,
			ObjectMeta: vmWorker2Meta,
		},
	}
	pairOfDualStackMachines := func(phaseWorker1, phaseWorker2 capiv1.MachinePhase) []capiv1.Machine {
		return []capiv1.Machine{
			{
				TypeMeta:   machineTypeMeta,
				ObjectMeta: worker1Meta,
				Spec: capiv1.MachineSpec{
					InfrastructureRef: capiv1.ContractVersionedObjectReference{
						Name: vmWorker1Meta.Name,
					},
				},
				Status: capiv1.MachineStatus{
					Phase: string(phaseWorker1),
					Addresses: []capiv1.MachineAddress{
						{
							Type:    capiv1.MachineInternalIP,
							Address: addressesByMachine[worker1Meta.Name][0],
						},
						{
							Type:    capiv1.MachineInternalIP,
							Address: addressesByMachine[worker1Meta.Name][1],
						},
					},
				},
			},
			{
				TypeMeta:   machineTypeMeta,
				ObjectMeta: worker2Meta,
				Spec: capiv1.MachineSpec{
					InfrastructureRef: capiv1.ContractVersionedObjectReference{
						Name: vmWorker2Meta.Name,
					},
				},
				Status: capiv1.MachineStatus{
					Phase: string(phaseWorker2),
					Addresses: []capiv1.MachineAddress{
						{
							Type:    capiv1.MachineInternalIP,
							Address: addressesByMachine[worker2Meta.Name][0],
						},
						{
							Type:    capiv1.MachineInternalIP,
							Address: addressesByMachine[worker2Meta.Name][1],
						},
					},
				},
			},
		}
	}

	readyConditions := []metav1.Condition{
		{Type: capiv1.MachineReadyCondition, Status: metav1.ConditionTrue},
		{Type: capiv1.MachineInfrastructureReadyCondition, Status: metav1.ConditionTrue},
		{Type: capiv1.MachineNodeHealthyCondition, Status: metav1.ConditionTrue},
	}
	readyOnlyConditions := []metav1.Condition{
		{Type: capiv1.MachineReadyCondition, Status: metav1.ConditionTrue},
	}
	pairOfDualStackRunningMachines := pairOfDualStackMachines(capiv1.MachinePhaseRunning, capiv1.MachinePhaseRunning)
	for i := range pairOfDualStackRunningMachines {
		pairOfDualStackRunningMachines[i].Status.Conditions = readyConditions
	}

	defaultIngressService := corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ns1",
			Name:      "default-ingress-passthrough-service-foobar",
			UID:       types.UID("test-svc-1-uid"),
		},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{
				TargetPort: intstr.FromInt(2222),
				Protocol:   corev1.ProtocolTCP,
				Name:       "port1",
			}},
			IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol},
		},
	}
	normalService := corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ns1",
			Name:      "normal-service",
			UID:       types.UID("test-svc-2-uid"),
		},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{
				TargetPort: intstr.FromInt(3333),
				Protocol:   corev1.ProtocolTCP,
				Name:       "port1",
			}},
			IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol},
		},
	}
	kccmService := corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ns1",
			Name:      "kccm-service-cluster1",
			UID:       types.UID("test-svc-3-uid"),
			Labels: map[string]string{
				tenantServiceNameLabelKey: "svc-3",
				clusterNameLabelKey:       "cluster1",
			},
		},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{
				TargetPort: intstr.FromInt(4444),
				Protocol:   corev1.ProtocolTCP,
				Name:       "port1",
			}},
			IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol},
		},
	}
	kccmServiceDifferentCluster := corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ns1",
			Name:      "kccm-service-cluster2",
			UID:       types.UID("test-svc-3-uid"),
			Labels: map[string]string{
				tenantServiceNameLabelKey: "svc-3",
				clusterNameLabelKey:       "cluster2",
			},
		},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{
				TargetPort: intstr.FromInt(4444),
				Protocol:   corev1.ProtocolTCP,
				Name:       "port1",
			}},
			IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol},
		},
	}

	endpointConditions := func(ready, serving, terminating bool) func(eps discoveryv1.EndpointSlice) discoveryv1.EndpointSlice {
		return func(eps discoveryv1.EndpointSlice) discoveryv1.EndpointSlice {
			eps.Endpoints[0].Conditions.Ready = &ready
			eps.Endpoints[0].Conditions.Serving = &serving
			eps.Endpoints[0].Conditions.Terminating = &terminating
			return eps
		}
	}

	defaultIngressEndpointSliceIPv4 := func(machine capiv1.Machine, vm kubevirtv1.VirtualMachine, endpointSliceTransform ...func(discoveryv1.EndpointSlice) discoveryv1.EndpointSlice) discoveryv1.EndpointSlice {
		endpointSlice := discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "ns1",
				Name:      "default-ingress-passthrough-service-foobar-" + machine.Name + "-ipv4",
				Labels: map[string]string{
					discoveryv1.LabelServiceName: "default-ingress-passthrough-service-foobar",
					discoveryv1.LabelManagedBy:   "control-plane-operator.hypershift.openshift.io",
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion:         vmTypeMeta.APIVersion,
					Kind:               vmTypeMeta.Kind,
					UID:                vm.UID,
					Name:               vm.Name,
					Controller:         ptr.To(true),
					BlockOwnerDeletion: ptr.To(true),
				}},
			},
			AddressType: discoveryv1.AddressTypeIPv4,
			Endpoints: []discoveryv1.Endpoint{{
				Addresses: []string{addressesByMachine[machine.Name][0]},
				Conditions: discoveryv1.EndpointConditions{
					Ready:       ptr.To(true),
					Serving:     ptr.To(true),
					Terminating: ptr.To(false),
				},
			}},
			Ports: []discoveryv1.EndpointPort{{
				Port:     ptr.To[int32](2222),
				Protocol: &protocolTCP,
				Name:     ptr.To("port1"),
			}},
		}
		for _, t := range endpointSliceTransform {
			endpointSlice = t(endpointSlice)
		}
		return endpointSlice
	}

	defaultIngressEndpointSliceIPv6 := func(machine capiv1.Machine, vm kubevirtv1.VirtualMachine, endpointSliceTransform ...func(discoveryv1.EndpointSlice) discoveryv1.EndpointSlice) discoveryv1.EndpointSlice {
		endpointSlice := discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "ns1",
				Name:      "default-ingress-passthrough-service-foobar-" + machine.Name + "-ipv6",
				Labels: map[string]string{
					discoveryv1.LabelServiceName: "default-ingress-passthrough-service-foobar",
					discoveryv1.LabelManagedBy:   "control-plane-operator.hypershift.openshift.io",
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion:         vmTypeMeta.APIVersion,
					Kind:               vmTypeMeta.Kind,
					UID:                vm.UID,
					Name:               vm.Name,
					Controller:         ptr.To(true),
					BlockOwnerDeletion: ptr.To(true),
				}},
			},
			AddressType: discoveryv1.AddressTypeIPv6,
			Endpoints: []discoveryv1.Endpoint{{
				Addresses: []string{addressesByMachine[machine.Name][1]},
				Conditions: discoveryv1.EndpointConditions{
					Ready:       ptr.To(true),
					Serving:     ptr.To(true),
					Terminating: ptr.To(false),
				},
			}},
			Ports: []discoveryv1.EndpointPort{{
				Port:     ptr.To[int32](2222),
				Protocol: &protocolTCP,
				Name:     ptr.To("port1"),
			}},
		}

		for _, t := range endpointSliceTransform {
			endpointSlice = t(endpointSlice)
		}
		return endpointSlice
	}

	kccmEndpointSliceIPv4WithNamespace := func(namespace string, machine capiv1.Machine, vm kubevirtv1.VirtualMachine) discoveryv1.EndpointSlice {
		return discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Name:      "kccm-service-cluster1-" + machine.Name + "-ipv4",
				Labels: map[string]string{
					discoveryv1.LabelServiceName: "kccm-service-cluster1",
					discoveryv1.LabelManagedBy:   "control-plane-operator.hypershift.openshift.io",
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion:         vmTypeMeta.APIVersion,
					Kind:               vmTypeMeta.Kind,
					UID:                vm.UID,
					Name:               vm.Name,
					Controller:         ptr.To(true),
					BlockOwnerDeletion: ptr.To(true),
				}},
			},
			AddressType: discoveryv1.AddressTypeIPv4,
			Endpoints: []discoveryv1.Endpoint{{
				Addresses: []string{addressesByMachine[machine.Name][0]},
				Conditions: discoveryv1.EndpointConditions{
					Ready:       ptr.To(true),
					Serving:     ptr.To(true),
					Terminating: ptr.To(false),
				},
			}},
			Ports: []discoveryv1.EndpointPort{{
				Port:     ptr.To[int32](4444),
				Protocol: &protocolTCP,
				Name:     ptr.To("port1"),
			}},
		}
	}

	kccmEndpointSliceIPv4 := func(machine capiv1.Machine, vm kubevirtv1.VirtualMachine) discoveryv1.EndpointSlice {
		return kccmEndpointSliceIPv4WithNamespace("ns1", machine, vm)
	}

	kccmEndpointSliceIPv6 := func(machine capiv1.Machine, vm kubevirtv1.VirtualMachine) discoveryv1.EndpointSlice {
		return discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "ns1",
				Name:      "kccm-service-cluster1-" + machine.Name + "-ipv6",
				Labels: map[string]string{
					discoveryv1.LabelServiceName: "kccm-service-cluster1",
					discoveryv1.LabelManagedBy:   "control-plane-operator.hypershift.openshift.io",
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion:         vmTypeMeta.APIVersion,
					Kind:               vmTypeMeta.Kind,
					UID:                vm.UID,
					Name:               vm.Name,
					Controller:         ptr.To(true),
					BlockOwnerDeletion: ptr.To(true),
				}},
			},
			AddressType: discoveryv1.AddressTypeIPv6,
			Endpoints: []discoveryv1.Endpoint{{
				Addresses: []string{addressesByMachine[machine.Name][1]},
				Conditions: discoveryv1.EndpointConditions{
					Ready:       ptr.To(true),
					Serving:     ptr.To(true),
					Terminating: ptr.To(false),
				},
			}},
			Ports: []discoveryv1.EndpointPort{{
				Port:     ptr.To[int32](4444),
				Protocol: &protocolTCP,
				Name:     ptr.To("port1"),
			}},
		}
	}

	withSelector := func(service corev1.Service) corev1.Service {
		service.Spec.Selector = map[string]string{"key1": "value1"}
		return service
	}

	pairOfDualStackMachinesWithConditions := func(conditions1, conditions2 []metav1.Condition) []capiv1.Machine {
		machines := pairOfDualStackMachines("", "")
		machines[0].Status.Conditions = conditions1
		machines[1].Status.Conditions = conditions2
		return machines
	}

	notReadyConditions := []metav1.Condition{
		{Type: capiv1.MachineReadyCondition, Status: metav1.ConditionFalse},
	}
	infraAndNodeConditions := []metav1.Condition{
		{Type: capiv1.MachineInfrastructureReadyCondition, Status: metav1.ConditionTrue},
		{Type: capiv1.MachineNodeHealthyCondition, Status: metav1.ConditionTrue},
	}
	infraOnlyConditions := []metav1.Condition{
		{Type: capiv1.MachineInfrastructureReadyCondition, Status: metav1.ConditionTrue},
		{Type: capiv1.MachineNodeHealthyCondition, Status: metav1.ConditionFalse},
	}

	_ = capiv1.AddToScheme(scheme.Scheme)
	_ = hyperv1.AddToScheme(scheme.Scheme)
	_ = kubevirtv1.AddToScheme(scheme.Scheme)
	_ = discoveryv1.AddToScheme(scheme.Scheme)
	_ = corev1.AddToScheme(scheme.Scheme)
	machinesWithLinkLocalAddresses := []capiv1.Machine{
		{
			TypeMeta:   machineTypeMeta,
			ObjectMeta: worker1Meta,
			Spec: capiv1.MachineSpec{
				InfrastructureRef: capiv1.ContractVersionedObjectReference{
					Name: vmWorker1Meta.Name,
				},
			},
			Status: capiv1.MachineStatus{
				Phase: string(capiv1.MachinePhaseRunning),
				Addresses: []capiv1.MachineAddress{
					{Type: capiv1.MachineInternalIP, Address: "192.168.1.3"},
					{Type: capiv1.MachineInternalIP, Address: "169.254.0.2"},
					{Type: capiv1.MachineInternalIP, Address: "2001:db8:a0b:12f0::3"},
					{Type: capiv1.MachineInternalIP, Address: "fe80::1"},
				},
			},
		},
		{
			TypeMeta:   machineTypeMeta,
			ObjectMeta: worker2Meta,
			Spec: capiv1.MachineSpec{
				InfrastructureRef: capiv1.ContractVersionedObjectReference{
					Name: vmWorker2Meta.Name,
				},
			},
			Status: capiv1.MachineStatus{
				Phase: string(capiv1.MachinePhaseRunning),
				Addresses: []capiv1.MachineAddress{
					{Type: capiv1.MachineInternalIP, Address: "192.168.1.4"},
					{Type: capiv1.MachineInternalIP, Address: "169.254.169.254"},
					{Type: capiv1.MachineInternalIP, Address: "2001:db8:a0b:12f0::4"},
					{Type: capiv1.MachineInternalIP, Address: "fe80::dead:beef"},
				},
			},
		},
	}

	machinesWithExtraInternalIPs := []capiv1.Machine{
		{
			TypeMeta:   machineTypeMeta,
			ObjectMeta: worker1Meta,
			Spec: capiv1.MachineSpec{
				InfrastructureRef: capiv1.ContractVersionedObjectReference{
					Name: vmWorker1Meta.Name,
				},
			},
			Status: capiv1.MachineStatus{
				Phase: string(capiv1.MachinePhaseRunning),
				Addresses: []capiv1.MachineAddress{
					{Type: capiv1.MachineInternalIP, Address: "192.168.1.3"},
					{Type: capiv1.MachineInternalIP, Address: "10.8.20.2"},
					{Type: capiv1.MachineInternalIP, Address: "2001:db8:a0b:12f0::3"},
					{Type: capiv1.MachineInternalIP, Address: "fd00:10:8::3"},
				},
			},
		},
		{
			TypeMeta:   machineTypeMeta,
			ObjectMeta: worker2Meta,
			Spec: capiv1.MachineSpec{
				InfrastructureRef: capiv1.ContractVersionedObjectReference{
					Name: vmWorker2Meta.Name,
				},
			},
			Status: capiv1.MachineStatus{
				Phase: string(capiv1.MachinePhaseRunning),
				Addresses: []capiv1.MachineAddress{
					{Type: capiv1.MachineInternalIP, Address: "192.168.1.4"},
					{Type: capiv1.MachineInternalIP, Address: "10.8.0.2"},
					{Type: capiv1.MachineInternalIP, Address: "2001:db8:a0b:12f0::4"},
					{Type: capiv1.MachineInternalIP, Address: "fd00:10:8::4"},
				},
			},
		},
	}

	notReadyMachines := pairOfDualStackMachines(capiv1.MachinePhaseRunning, capiv1.MachinePhaseProvisioned)
	notReadyMachines[0].Status.Conditions = readyConditions
	notReadyMachines[1].Status.Conditions = notReadyConditions

	deletingMachines := pairOfDualStackMachines(capiv1.MachinePhaseRunning, capiv1.MachinePhaseDeleting)
	deletingMachines[0].Status.Conditions = readyConditions
	deletingMachines[1].Status.Conditions = readyConditions

	for i := range machinesWithLinkLocalAddresses {
		machinesWithLinkLocalAddresses[i].Status.Conditions = readyConditions
	}
	for i := range machinesWithExtraInternalIPs {
		machinesWithExtraInternalIPs[i].Status.Conditions = readyConditions
	}

	testCases := []struct {
		name                          string
		requests                      []reconcile.Request
		machines                      []capiv1.Machine
		virtualMachines               []kubevirtv1.VirtualMachine
		services                      []corev1.Service
		endpointSlices                []discoveryv1.EndpointSlice
		hcp                           *hyperv1.HostedControlPlane
		expectedIngressEndpointSlices []discoveryv1.EndpointSlice
		expectedServices              []corev1.Service
		error                         bool
	}{
		{
			name:     "Without passthrow services",
			hcp:      kubevirtHCP,
			machines: pairOfDualStackRunningMachines,
		},
		{
			name: "When the HostedControlPlane is not found it should return without error",
			requests: []reconcile.Request{{
				NamespacedName: types.NamespacedName{
					Namespace: worker1Meta.Namespace,
					Name:      worker1Meta.Name,
				},
			}},
		},
		{
			name:             "With selector at passthrow service",
			services:         []corev1.Service{withSelector(defaultIngressService)},
			expectedServices: []corev1.Service{withSelector(defaultIngressService)},
			hcp:              kubevirtHCP,
			machines:         pairOfDualStackRunningMachines,
		},
		{
			name:             "With Running machines with internal addresses and passthrow services should create ready/serving enpodintslices",
			machines:         pairOfDualStackRunningMachines,
			virtualMachines:  pairOfVirtualMachines,
			services:         []corev1.Service{defaultIngressService, normalService, kccmService, kccmServiceDifferentCluster},
			expectedServices: []corev1.Service{defaultIngressService, kccmService, normalService, kccmServiceDifferentCluster},
			expectedIngressEndpointSlices: []discoveryv1.EndpointSlice{
				defaultIngressEndpointSliceIPv4(pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
				defaultIngressEndpointSliceIPv4(pairOfDualStackRunningMachines[1], pairOfVirtualMachines[1]),
				defaultIngressEndpointSliceIPv6(pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
				defaultIngressEndpointSliceIPv6(pairOfDualStackRunningMachines[1], pairOfVirtualMachines[1]),
				kccmEndpointSliceIPv4(pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
				kccmEndpointSliceIPv4(pairOfDualStackRunningMachines[1], pairOfVirtualMachines[1]),
				kccmEndpointSliceIPv6(pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
				kccmEndpointSliceIPv6(pairOfDualStackRunningMachines[1], pairOfVirtualMachines[1]),
			},
			hcp: kubevirtHCP,
		},
		{
			name: "When the Machine is not found it should return without creating endpointslices",
			requests: []reconcile.Request{{
				NamespacedName: types.NamespacedName{
					Namespace: worker1Meta.Namespace,
					Name:      worker1Meta.Name,
				},
			}},
			services:         []corev1.Service{defaultIngressService},
			expectedServices: []corev1.Service{defaultIngressService},
			hcp:              kubevirtHCP,
		},
		{
			name:             "When a machine is not ready it should mark endpointslices as not ready/not serving",
			machines:         notReadyMachines,
			virtualMachines:  pairOfVirtualMachines,
			services:         []corev1.Service{defaultIngressService},
			expectedServices: []corev1.Service{defaultIngressService},
			expectedIngressEndpointSlices: []discoveryv1.EndpointSlice{
				defaultIngressEndpointSliceIPv4(pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
				defaultIngressEndpointSliceIPv4(pairOfDualStackRunningMachines[1], pairOfVirtualMachines[1], endpointConditions(false, false, false)),
				defaultIngressEndpointSliceIPv6(pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
				defaultIngressEndpointSliceIPv6(pairOfDualStackRunningMachines[1], pairOfVirtualMachines[1], endpointConditions(false, false, false)),
			},
			hcp: kubevirtHCP,
		},
		{
			name:             "When a machine is deleting it should mark endpointslices as not ready, not serving, and terminating",
			machines:         deletingMachines,
			virtualMachines:  pairOfVirtualMachines,
			services:         []corev1.Service{defaultIngressService},
			expectedServices: []corev1.Service{defaultIngressService},
			expectedIngressEndpointSlices: []discoveryv1.EndpointSlice{
				defaultIngressEndpointSliceIPv4(pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
				defaultIngressEndpointSliceIPv4(pairOfDualStackRunningMachines[1], pairOfVirtualMachines[1], endpointConditions(false, false, true)),
				defaultIngressEndpointSliceIPv6(pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
				defaultIngressEndpointSliceIPv6(pairOfDualStackRunningMachines[1], pairOfVirtualMachines[1], endpointConditions(false, false, true)),
			},
			hcp: kubevirtHCP,
		},
		{
			name:             "When machines have Ready condition true without data-plane conditions it should create ready endpointslices",
			machines:         pairOfDualStackMachinesWithConditions(readyOnlyConditions, readyOnlyConditions),
			virtualMachines:  pairOfVirtualMachines,
			services:         []corev1.Service{defaultIngressService},
			expectedServices: []corev1.Service{defaultIngressService},
			expectedIngressEndpointSlices: []discoveryv1.EndpointSlice{
				defaultIngressEndpointSliceIPv4(pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
				defaultIngressEndpointSliceIPv4(pairOfDualStackRunningMachines[1], pairOfVirtualMachines[1]),
				defaultIngressEndpointSliceIPv6(pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
				defaultIngressEndpointSliceIPv6(pairOfDualStackRunningMachines[1], pairOfVirtualMachines[1]),
			},
			hcp: kubevirtHCP,
		},
		{
			name:             "When machines have Ready condition false and no phase it should create not-ready endpointslices",
			machines:         pairOfDualStackMachinesWithConditions(readyConditions, notReadyConditions),
			virtualMachines:  pairOfVirtualMachines,
			services:         []corev1.Service{defaultIngressService},
			expectedServices: []corev1.Service{defaultIngressService},
			expectedIngressEndpointSlices: []discoveryv1.EndpointSlice{
				defaultIngressEndpointSliceIPv4(pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
				defaultIngressEndpointSliceIPv4(pairOfDualStackRunningMachines[1], pairOfVirtualMachines[1], endpointConditions(false, false, false)),
				defaultIngressEndpointSliceIPv6(pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
				defaultIngressEndpointSliceIPv6(pairOfDualStackRunningMachines[1], pairOfVirtualMachines[1], endpointConditions(false, false, false)),
			},
			hcp: kubevirtHCP,
		},
		{
			name:             "When machines have InfrastructureReady and NodeHealthy conditions but no Ready condition it should create ready endpointslices",
			machines:         pairOfDualStackMachinesWithConditions(infraAndNodeConditions, infraAndNodeConditions),
			virtualMachines:  pairOfVirtualMachines,
			services:         []corev1.Service{defaultIngressService},
			expectedServices: []corev1.Service{defaultIngressService},
			expectedIngressEndpointSlices: []discoveryv1.EndpointSlice{
				defaultIngressEndpointSliceIPv4(pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
				defaultIngressEndpointSliceIPv4(pairOfDualStackRunningMachines[1], pairOfVirtualMachines[1]),
				defaultIngressEndpointSliceIPv6(pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
				defaultIngressEndpointSliceIPv6(pairOfDualStackRunningMachines[1], pairOfVirtualMachines[1]),
			},
			hcp: kubevirtHCP,
		},
		{
			name:             "When machine has InfrastructureReady but NodeHealthy is false it should create not-ready endpointslices",
			machines:         pairOfDualStackMachinesWithConditions(infraAndNodeConditions, infraOnlyConditions),
			virtualMachines:  pairOfVirtualMachines,
			services:         []corev1.Service{defaultIngressService},
			expectedServices: []corev1.Service{defaultIngressService},
			expectedIngressEndpointSlices: []discoveryv1.EndpointSlice{
				defaultIngressEndpointSliceIPv4(pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
				defaultIngressEndpointSliceIPv4(pairOfDualStackRunningMachines[1], pairOfVirtualMachines[1], endpointConditions(false, false, false)),
				defaultIngressEndpointSliceIPv6(pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
				defaultIngressEndpointSliceIPv6(pairOfDualStackRunningMachines[1], pairOfVirtualMachines[1], endpointConditions(false, false, false)),
			},
			hcp: kubevirtHCP,
		},
		{
			name:             "When machines have link-local addresses it should filter them from EndpointSlice endpoints",
			machines:         machinesWithLinkLocalAddresses,
			virtualMachines:  pairOfVirtualMachines,
			services:         []corev1.Service{defaultIngressService, kccmService},
			expectedServices: []corev1.Service{defaultIngressService, kccmService},
			expectedIngressEndpointSlices: []discoveryv1.EndpointSlice{
				defaultIngressEndpointSliceIPv4(machinesWithLinkLocalAddresses[0], pairOfVirtualMachines[0]),
				defaultIngressEndpointSliceIPv4(machinesWithLinkLocalAddresses[1], pairOfVirtualMachines[1]),
				defaultIngressEndpointSliceIPv6(machinesWithLinkLocalAddresses[0], pairOfVirtualMachines[0]),
				defaultIngressEndpointSliceIPv6(machinesWithLinkLocalAddresses[1], pairOfVirtualMachines[1]),
				kccmEndpointSliceIPv4(machinesWithLinkLocalAddresses[0], pairOfVirtualMachines[0]),
				kccmEndpointSliceIPv4(machinesWithLinkLocalAddresses[1], pairOfVirtualMachines[1]),
				kccmEndpointSliceIPv6(machinesWithLinkLocalAddresses[0], pairOfVirtualMachines[0]),
				kccmEndpointSliceIPv6(machinesWithLinkLocalAddresses[1], pairOfVirtualMachines[1]),
			},
			hcp: kubevirtHCP,
		},
		{
			name:             "When machines have multiple same-family InternalIPs it should use only the first per family",
			machines:         machinesWithExtraInternalIPs,
			virtualMachines:  pairOfVirtualMachines,
			services:         []corev1.Service{defaultIngressService, kccmService},
			expectedServices: []corev1.Service{defaultIngressService, kccmService},
			expectedIngressEndpointSlices: []discoveryv1.EndpointSlice{
				defaultIngressEndpointSliceIPv4(machinesWithExtraInternalIPs[0], pairOfVirtualMachines[0]),
				defaultIngressEndpointSliceIPv4(machinesWithExtraInternalIPs[1], pairOfVirtualMachines[1]),
				defaultIngressEndpointSliceIPv6(machinesWithExtraInternalIPs[0], pairOfVirtualMachines[0]),
				defaultIngressEndpointSliceIPv6(machinesWithExtraInternalIPs[1], pairOfVirtualMachines[1]),
				kccmEndpointSliceIPv4(machinesWithExtraInternalIPs[0], pairOfVirtualMachines[0]),
				kccmEndpointSliceIPv4(machinesWithExtraInternalIPs[1], pairOfVirtualMachines[1]),
				kccmEndpointSliceIPv6(machinesWithExtraInternalIPs[0], pairOfVirtualMachines[0]),
				kccmEndpointSliceIPv6(machinesWithExtraInternalIPs[1], pairOfVirtualMachines[1]),
			},
			hcp: kubevirtHCP,
		},
		{
			name:            "Should remove orphan endpoint slices",
			machines:        pairOfDualStackRunningMachines,
			virtualMachines: pairOfVirtualMachines,
			endpointSlices: []discoveryv1.EndpointSlice{
				defaultIngressEndpointSliceIPv4(pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
				defaultIngressEndpointSliceIPv4(pairOfDualStackRunningMachines[1], pairOfVirtualMachines[1]),
				defaultIngressEndpointSliceIPv6(pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
				defaultIngressEndpointSliceIPv6(pairOfDualStackRunningMachines[1], pairOfVirtualMachines[1]),
				kccmEndpointSliceIPv4(pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
				kccmEndpointSliceIPv4(pairOfDualStackRunningMachines[1], pairOfVirtualMachines[1]),
				kccmEndpointSliceIPv6(pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
				kccmEndpointSliceIPv6(pairOfDualStackRunningMachines[1], pairOfVirtualMachines[1]),
				kccmEndpointSliceIPv4WithNamespace("ns2", pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
			},
			expectedIngressEndpointSlices: []discoveryv1.EndpointSlice{
				kccmEndpointSliceIPv4WithNamespace("ns2", pairOfDualStackRunningMachines[0], pairOfVirtualMachines[0]),
			},
			hcp: kubevirtHCP,
		},
	}

	ctrl.SetLogger(zap.New(zap.UseDevMode(true)))
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			kubevirtInfraClusterObjects := []client.Object{}
			for _, vm := range tc.virtualMachines {
				virtualMachine := vm // golang bug referencing for loop vars
				kubevirtInfraClusterObjects = append(kubevirtInfraClusterObjects, &virtualMachine)
			}
			for _, svc := range tc.services {
				service := svc // golang bug referencing for loop vars
				kubevirtInfraClusterObjects = append(kubevirtInfraClusterObjects, &service)
			}
			for _, eps := range tc.endpointSlices {
				endpointSlice := eps // golang bug referencing for loop vars
				kubevirtInfraClusterObjects = append(kubevirtInfraClusterObjects, &endpointSlice)
			}
			mgmtClusterObjects := []client.Object{}
			if tc.hcp != nil {
				mgmtClusterObjects = append(mgmtClusterObjects, tc.hcp)
			}
			for _, m := range tc.machines {
				machine := m
				mgmtClusterObjects = append(mgmtClusterObjects, &machine)
			}
			g := NewWithT(t)
			managementClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(mgmtClusterObjects...).Build()
			r := &reconciler{
				client:                 managementClient,
				apiReader:              managementClient,
				kubevirtInfraClient:    fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(kubevirtInfraClusterObjects...).Build(),
				CreateOrUpdateProvider: &simpleCreateOrUpdater{},
			}
			if tc.hcp != nil {
				r.hcpKey = client.ObjectKeyFromObject(tc.hcp)
			}
			requests := tc.requests
			if requests == nil {
				requests = make([]reconcile.Request, 0, len(tc.machines))
				for _, m := range tc.machines {
					requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{
						Namespace: m.Namespace,
						Name:      m.Name,
					}})
				}
			}
			for _, request := range requests {
				_, err := r.Reconcile(t.Context(), request)
				g.Expect(err != nil).To(Equal(tc.error), func() string {
					if !tc.error {
						return fmt.Sprintf("unexpected error: %v", err)
					} else {
						return "missing expected error"
					}
				})
			}
			obtainedEndpointSliceList := discoveryv1.EndpointSliceList{}
			g.Expect(r.kubevirtInfraClient.List(t.Context(), &obtainedEndpointSliceList)).To(Succeed())
			_, err := yaml.Marshal(obtainedEndpointSliceList)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(obtainedEndpointSliceList.Items).To(WithTransform(resetResourceVersionFromEndpointSlices, ConsistOf(tc.expectedIngressEndpointSlices)))

			obtainedServicesList := corev1.ServiceList{}
			g.Expect(r.kubevirtInfraClient.List(t.Context(), &obtainedServicesList)).To(Succeed())
			_, err = yaml.Marshal(obtainedServicesList)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(obtainedServicesList.Items).To(WithTransform(resetResourceVersionFromServices, ConsistOf(tc.expectedServices)))
		})
	}

	t.Run("When multiple passthrough services exist it should read each object once per reconcile", func(t *testing.T) {
		g := NewWithT(t)

		machine := pairOfDualStackRunningMachines[0]
		virtualMachine := pairOfVirtualMachines[0]
		managementClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).
			WithObjects(kubevirtHCP, &machine).
			Build()
		kubevirtInfraClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).
			WithObjects(&virtualMachine, &defaultIngressService, &kccmService).
			Build()

		hcpReads := 0
		machineReads := 0
		cachedClient := &countingClient{
			Client: managementClient,
			onGet: func(obj client.Object) {
				if _, ok := obj.(*hyperv1.HostedControlPlane); ok {
					hcpReads++
				}
			},
		}
		apiReader := &countingReader{
			Reader: managementClient,
			onGet: func(obj client.Object) {
				if _, ok := obj.(*capiv1.Machine); ok {
					machineReads++
				}
			},
		}
		r := &reconciler{
			client:                 cachedClient,
			apiReader:              apiReader,
			kubevirtInfraClient:    kubevirtInfraClient,
			hcpKey:                 client.ObjectKeyFromObject(kubevirtHCP),
			CreateOrUpdateProvider: &simpleCreateOrUpdater{},
		}

		_, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&machine)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(hcpReads).To(Equal(1))
		g.Expect(machineReads).To(Equal(1))
	})

	t.Run("When no passthrough services exist it should not read the Machine", func(t *testing.T) {
		g := NewWithT(t)

		machine := pairOfDualStackRunningMachines[0]
		managementClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).
			WithObjects(kubevirtHCP, &machine).
			Build()
		kubevirtInfraClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()

		hcpReads := 0
		machineReads := 0
		cachedClient := &countingClient{
			Client: managementClient,
			onGet: func(obj client.Object) {
				if _, ok := obj.(*hyperv1.HostedControlPlane); ok {
					hcpReads++
				}
			},
		}
		apiReader := &countingReader{
			Reader: managementClient,
			onGet: func(obj client.Object) {
				if _, ok := obj.(*capiv1.Machine); ok {
					machineReads++
				}
			},
		}
		r := &reconciler{
			client:                 cachedClient,
			apiReader:              apiReader,
			kubevirtInfraClient:    kubevirtInfraClient,
			hcpKey:                 client.ObjectKeyFromObject(kubevirtHCP),
			CreateOrUpdateProvider: &simpleCreateOrUpdater{},
		}

		_, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&machine)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(hcpReads).To(Equal(1))
		g.Expect(machineReads).To(Equal(0))
	})
}

type countingClient struct {
	client.Client
	onGet func(client.Object)
}

func (c *countingClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	c.onGet(obj)
	return c.Client.Get(ctx, key, obj, opts...)
}

type countingReader struct {
	client.Reader
	onGet func(client.Object)
}

func (r *countingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	r.onGet(obj)
	return r.Reader.Get(ctx, key, obj, opts...)
}

type simpleCreateOrUpdater struct{}

func (*simpleCreateOrUpdater) CreateOrUpdate(ctx context.Context, c client.Client, obj client.Object, f controllerutil.MutateFn) (controllerutil.OperationResult, error) {
	return controllerutil.CreateOrUpdate(ctx, c, obj, f)
}

func resetResourceVersionFromServices(services []corev1.Service) []corev1.Service {
	for i := range services {
		services[i].ResourceVersion = ""
	}
	return services
}

func resetResourceVersionFromEndpointSlices(endpointSlices []discoveryv1.EndpointSlice) []discoveryv1.EndpointSlice {
	for i := range endpointSlices {
		endpointSlices[i].ResourceVersion = ""
	}
	return endpointSlices
}

func TestMachineToEndpointConditions(t *testing.T) {
	testCases := []struct {
		name      string
		machine   *capiv1.Machine
		wantReady bool
		wantServe bool
		wantTerm  bool
	}{
		{
			name: "When phase is Running and no conditions it should not be ready or serving",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{Phase: string(capiv1.MachinePhaseRunning)},
			},
			wantReady: false,
			wantServe: false,
			wantTerm:  false,
		},
		{
			name: "When phase is empty and no conditions it should not be ready",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{},
			},
			wantReady: false,
			wantServe: false,
			wantTerm:  false,
		},
		{
			name: "When Ready condition is true without InfrastructureReady and NodeHealthy it should be ready",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{
					Conditions: []metav1.Condition{
						{Type: capiv1.MachineReadyCondition, Status: metav1.ConditionTrue},
					},
				},
			},
			wantReady: true,
			wantServe: true,
			wantTerm:  false,
		},
		{
			name: "When Ready condition is true but phase is Deleting it should not be ready or serving",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{
					Phase: string(capiv1.MachinePhaseDeleting),
					Conditions: []metav1.Condition{
						{Type: capiv1.MachineReadyCondition, Status: metav1.ConditionTrue},
					},
				},
			},
			wantReady: false,
			wantServe: false,
			wantTerm:  true,
		},
		{
			name: "When InfrastructureReady and NodeHealthy are true without Ready condition it should be ready",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{
					Conditions: []metav1.Condition{
						{Type: capiv1.MachineInfrastructureReadyCondition, Status: metav1.ConditionTrue},
						{Type: capiv1.MachineNodeHealthyCondition, Status: metav1.ConditionTrue},
					},
				},
			},
			wantReady: true,
			wantServe: true,
			wantTerm:  false,
		},
		{
			name: "When Ready condition is false but InfrastructureReady and NodeHealthy are true it should not be ready",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{
					Conditions: []metav1.Condition{
						{Type: capiv1.MachineReadyCondition, Status: metav1.ConditionFalse},
						{Type: capiv1.MachineInfrastructureReadyCondition, Status: metav1.ConditionTrue},
						{Type: capiv1.MachineNodeHealthyCondition, Status: metav1.ConditionTrue},
					},
				},
			},
			wantReady: false,
			wantServe: false,
			wantTerm:  false,
		},
		{
			name: "When Ready condition is unknown but InfrastructureReady and NodeHealthy are true it should not be ready",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{
					Conditions: []metav1.Condition{
						{Type: capiv1.MachineReadyCondition, Status: metav1.ConditionUnknown},
						{Type: capiv1.MachineInfrastructureReadyCondition, Status: metav1.ConditionTrue},
						{Type: capiv1.MachineNodeHealthyCondition, Status: metav1.ConditionTrue},
					},
				},
			},
			wantReady: false,
			wantServe: false,
			wantTerm:  false,
		},
		{
			name: "When InfrastructureReady is true but NodeHealthy is false it should not be ready",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{
					Conditions: []metav1.Condition{
						{Type: capiv1.MachineInfrastructureReadyCondition, Status: metav1.ConditionTrue},
						{Type: capiv1.MachineNodeHealthyCondition, Status: metav1.ConditionFalse},
					},
				},
			},
			wantReady: false,
			wantServe: false,
			wantTerm:  false,
		},
		{
			name: "When only InfrastructureReady is true (NodeHealthy absent) and phase is Running it should not be ready",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{
					Phase: string(capiv1.MachinePhaseRunning),
					Conditions: []metav1.Condition{
						{Type: capiv1.MachineInfrastructureReadyCondition, Status: metav1.ConditionTrue},
					},
				},
			},
			wantReady: false,
			wantServe: false,
			wantTerm:  false,
		},
		{
			name: "When only InfrastructureReady is true (NodeHealthy absent) and phase is empty it should not be ready",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{
					Conditions: []metav1.Condition{
						{Type: capiv1.MachineInfrastructureReadyCondition, Status: metav1.ConditionTrue},
					},
				},
			},
			wantReady: false,
			wantServe: false,
			wantTerm:  false,
		},
		{
			name: "When only NodeHealthy is true (InfrastructureReady absent) and phase is Running it should not be ready",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{
					Phase: string(capiv1.MachinePhaseRunning),
					Conditions: []metav1.Condition{
						{Type: capiv1.MachineNodeHealthyCondition, Status: metav1.ConditionTrue},
					},
				},
			},
			wantReady: false,
			wantServe: false,
			wantTerm:  false,
		},
		{
			name: "When only InfrastructureReady is false (NodeHealthy absent) it should not be ready even with phase Running",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{
					Phase: string(capiv1.MachinePhaseRunning),
					Conditions: []metav1.Condition{
						{Type: capiv1.MachineInfrastructureReadyCondition, Status: metav1.ConditionFalse},
					},
				},
			},
			wantReady: false,
			wantServe: false,
			wantTerm:  false,
		},
		{
			name: "When only NodeHealthy is false (InfrastructureReady absent) it should not be ready even with phase Running",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{
					Phase: string(capiv1.MachinePhaseRunning),
					Conditions: []metav1.Condition{
						{Type: capiv1.MachineNodeHealthyCondition, Status: metav1.ConditionFalse},
					},
				},
			},
			wantReady: false,
			wantServe: false,
			wantTerm:  false,
		},
		{
			name: "When Ready condition is false it should override phase Running",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{
					Phase: string(capiv1.MachinePhaseRunning),
					Conditions: []metav1.Condition{
						{Type: capiv1.MachineReadyCondition, Status: metav1.ConditionFalse},
					},
				},
			},
			wantReady: false,
			wantServe: false,
			wantTerm:  false,
		},
		{
			name: "When machine has deletionTimestamp it should be terminating and not ready or serving",
			machine: func() *capiv1.Machine {
				now := metav1.Now()
				return &capiv1.Machine{
					ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now},
					Status: capiv1.MachineStatus{
						Conditions: []metav1.Condition{
							{Type: capiv1.MachineReadyCondition, Status: metav1.ConditionTrue},
						},
					},
				}
			}(),
			wantReady: false,
			wantServe: false,
			wantTerm:  true,
		},
		{
			name: "When machine has deletionTimestamp and InfrastructureReady plus NodeHealthy are true it should not be ready or serving",
			machine: func() *capiv1.Machine {
				now := metav1.Now()
				return &capiv1.Machine{
					ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now},
					Status: capiv1.MachineStatus{
						Conditions: []metav1.Condition{
							{Type: capiv1.MachineInfrastructureReadyCondition, Status: metav1.ConditionTrue},
							{Type: capiv1.MachineNodeHealthyCondition, Status: metav1.ConditionTrue},
						},
					},
				}
			}(),
			wantReady: false,
			wantServe: false,
			wantTerm:  true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			got := machineToEndpointConditions(tc.machine)
			g.Expect(*got.Ready).To(Equal(tc.wantReady), "Ready")
			g.Expect(*got.Serving).To(Equal(tc.wantServe), "Serving")
			g.Expect(*got.Terminating).To(Equal(tc.wantTerm), "Terminating")
		})
	}
}
