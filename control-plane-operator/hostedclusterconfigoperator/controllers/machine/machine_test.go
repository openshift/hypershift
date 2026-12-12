package machine

import (
	"context"
	"fmt"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/client/clientset/clientset/scheme"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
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

	pairOfDualStackRunningMachines := pairOfDualStackMachines(capiv1.MachinePhaseRunning, capiv1.MachinePhaseRunning)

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

	readyConditions := []metav1.Condition{
		{Type: capiv1.MachineReadyCondition, Status: metav1.ConditionTrue},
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

	testCases := []struct {
		name                          string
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
			name:             "When a machine is not ready it should mark endpointslices as not ready/not serving",
			machines:         pairOfDualStackMachines(capiv1.MachinePhaseRunning, capiv1.MachinePhaseProvisioned),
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
			machines:         pairOfDualStackMachines(capiv1.MachinePhaseRunning, capiv1.MachinePhaseDeleting),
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
			name:             "When machines have Ready condition true and no phase it should create ready/serving endpointslices",
			machines:         pairOfDualStackMachinesWithConditions(readyConditions, readyConditions),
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
			mgmtClusterObjects := []client.Object{tc.hcp}
			for _, m := range tc.machines {
				machine := m
				mgmtClusterObjects = append(mgmtClusterObjects, &machine)
			}
			g := NewWithT(t)
			r := &reconciler{
				client:                 fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(mgmtClusterObjects...).Build(),
				kubevirtInfraClient:    fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(kubevirtInfraClusterObjects...).Build(),
				CreateOrUpdateProvider: &simpleCreateOrUpdater{},
			}
			if tc.hcp != nil {
				r.hcpKey = client.ObjectKeyFromObject(tc.hcp)
			}
			for _, m := range tc.machines {
				_, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{
					Namespace: m.Namespace,
					Name:      m.Name,
				}})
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
			name: "When phase is Running and no conditions it should be ready and serving",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{Phase: string(capiv1.MachinePhaseRunning)},
			},
			wantReady: true,
			wantServe: true,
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
			name: "When Ready condition is true and phase is empty it should be ready",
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
			name: "When Ready condition is true but phase is Deleting it should be serving but not ready",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{
					Phase: string(capiv1.MachinePhaseDeleting),
					Conditions: []metav1.Condition{
						{Type: capiv1.MachineReadyCondition, Status: metav1.ConditionTrue},
					},
				},
			},
			wantReady: false,
			wantServe: true,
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
			name: "When only InfrastructureReady is true (NodeHealthy absent) and phase is Running it should fall through to phase and be ready",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{
					Phase: string(capiv1.MachinePhaseRunning),
					Conditions: []metav1.Condition{
						{Type: capiv1.MachineInfrastructureReadyCondition, Status: metav1.ConditionTrue},
					},
				},
			},
			wantReady: true,
			wantServe: true,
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
			name: "When machine has deletionTimestamp it should be terminating regardless of conditions",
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
			wantServe: true,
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

func TestKubevirtEndpointNodeLocality(t *testing.T) {
	g := NewWithT(t)
	g.Expect(kubevirtv1.AddToScheme(scheme.Scheme)).To(Succeed())
	g.Expect(discoveryv1.AddToScheme(scheme.Scheme)).To(Succeed())
	vm := &kubevirtv1.VirtualMachine{
		TypeMeta:   metav1.TypeMeta{Kind: "VirtualMachine", APIVersion: kubevirtv1.GroupVersion.String()},
		ObjectMeta: metav1.ObjectMeta{Namespace: "infra", Name: "worker", UID: "vm-uid"},
	}
	vmi := &kubevirtv1.VirtualMachineInstance{
		ObjectMeta: metav1.ObjectMeta{Namespace: vm.Namespace, Name: vm.Name},
		Status:     kubevirtv1.VirtualMachineInstanceStatus{NodeName: "infra-node-a"},
	}
	machine := &capiv1.Machine{
		ObjectMeta: metav1.ObjectMeta{Namespace: "management", Name: "machine"},
		Spec: capiv1.MachineSpec{
			InfrastructureRef: capiv1.ContractVersionedObjectReference{Name: vm.Name},
		},
		Status: capiv1.MachineStatus{Phase: string(capiv1.MachinePhaseRunning)},
	}
	r := &reconciler{
		kubevirtInfraClient:    fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(vm, vmi).Build(),
		CreateOrUpdateProvider: &simpleCreateOrUpdater{},
	}
	for _, policy := range []corev1.ServiceExternalTrafficPolicy{corev1.ServiceExternalTrafficPolicyLocal, corev1.ServiceExternalTrafficPolicyCluster} {
		svc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Namespace: vm.Namespace, Name: string(policy)},
			Spec:       corev1.ServiceSpec{ExternalTrafficPolicy: policy},
		}
		check := func(want *string) {
			t.Helper()
			for _, family := range []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol} {
				address := "192.0.2.1"
				if family == corev1.IPv6Protocol {
					address = "2001:db8::1"
				}
				g.Expect(r.reconcileKubevirtPassthroughServiceEndpointsByIPFamily(t.Context(), machine, svc, family, []string{address}, nil)).To(Succeed())
				slice := &discoveryv1.EndpointSlice{}
				key := client.ObjectKey{Namespace: svc.Namespace, Name: svc.Name + "-" + machine.Name + "-" + strings.ToLower(string(family))}
				g.Expect(r.kubevirtInfraClient.Get(t.Context(), key, slice)).To(Succeed())
				g.Expect(slice.Endpoints).To(HaveLen(1))
				g.Expect(slice.Endpoints[0].NodeName).To(Equal(want))
				g.Expect(slice.Endpoints[0].Addresses).To(Equal([]string{address}))
				g.Expect(slice.Endpoints[0].Conditions.Ready).To(Equal(ptr.To(true)))
			}
		}
		// The fake client cannot write VMIs (its managed fields tracking panics
		// on uint64 fields), so rebuild it with the VMI at the new placement
		// while carrying over the existing EndpointSlices.
		setNodeName := func(nodeName string) {
			t.Helper()
			objects := []client.Object{vm, &kubevirtv1.VirtualMachineInstance{
				ObjectMeta: metav1.ObjectMeta{Namespace: vmi.Namespace, Name: vmi.Name},
				Status:     kubevirtv1.VirtualMachineInstanceStatus{NodeName: nodeName},
			}}
			slices := &discoveryv1.EndpointSliceList{}
			g.Expect(r.kubevirtInfraClient.List(t.Context(), slices)).To(Succeed())
			for i := range slices.Items {
				slices.Items[i].ResourceVersion = ""
				objects = append(objects, &slices.Items[i])
			}
			r.kubevirtInfraClient = fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objects...).Build()
		}
		setNodeName("infra-node-a")
		check(ptr.To("infra-node-a"))
		setNodeName("infra-node-b")
		check(ptr.To("infra-node-b"))
		setNodeName("")
		check(nil)
	}
}

func TestMachinesForVMI(t *testing.T) {
	g := NewWithT(t)
	g.Expect(capiv1.AddToScheme(scheme.Scheme)).To(Succeed())
	newMachine := func(namespace, name, infraName string) *capiv1.Machine {
		return &capiv1.Machine{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
			Spec: capiv1.MachineSpec{
				InfrastructureRef: capiv1.ContractVersionedObjectReference{Name: infraName},
			},
		}
	}
	matching := newMachine("management", "matching", "worker")
	r := &reconciler{
		client: fake.NewClientBuilder().WithScheme(scheme.Scheme).
			WithIndex(&capiv1.Machine{}, machineInfraRefIndex, machineInfraRefKeys).WithObjects(
			matching,
			newMachine("management", "unrelated", "other-worker"),
			newMachine("other-management", "other-cluster", "worker"),
		).Build(),
	}
	mapVMI := r.machinesForVMI("management")
	vmi := &kubevirtv1.VirtualMachineInstance{
		ObjectMeta: metav1.ObjectMeta{Namespace: "external-infra", Name: "worker"},
	}
	g.Expect(mapVMI(t.Context(), vmi)).To(Equal([]reconcile.Request{
		{NamespacedName: client.ObjectKeyFromObject(matching)},
	}))
	vmi.Name = "unknown"
	g.Expect(mapVMI(t.Context(), vmi)).To(BeEmpty())
}

func TestVMIPlacementChanged(t *testing.T) {
	oldVMI := &kubevirtv1.VirtualMachineInstance{
		Status: kubevirtv1.VirtualMachineInstanceStatus{NodeName: "node-a"},
	}
	now := metav1.Now()
	for _, tc := range []struct {
		name     string
		node     string
		deleting bool
		want     bool
	}{
		{name: "unchanged", node: "node-a"},
		{name: "migration", node: "node-b", want: true},
		{name: "placement lost", want: true},
		{name: "deletion starts on same node", node: "node-a", deleting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			newVMI := oldVMI.DeepCopy()
			newVMI.Status.NodeName = tc.node
			if tc.deleting {
				newVMI.DeletionTimestamp = &now
			}
			g.Expect(vmiPlacementChanged(event.UpdateEvent{ObjectOld: oldVMI, ObjectNew: newVMI})).To(Equal(tc.want))
		})
	}
	g := NewWithT(t)
	unassigned := oldVMI.DeepCopy()
	unassigned.Status.NodeName = ""
	g.Expect(vmiPlacementChanged(event.UpdateEvent{ObjectOld: unassigned, ObjectNew: oldVMI})).To(BeTrue())
	metadataOnly := oldVMI.DeepCopy()
	metadataOnly.Labels = map[string]string{"test": "changed"}
	g.Expect(vmiPlacementChanged(event.UpdateEvent{ObjectOld: oldVMI, ObjectNew: metadataOnly})).To(BeFalse())
	p := vmiPlacementPredicate()
	g.Expect(p.Create(event.CreateEvent{Object: oldVMI})).To(BeTrue())
	g.Expect(p.Create(event.CreateEvent{Object: unassigned})).To(BeFalse())
	g.Expect(p.Delete(event.DeleteEvent{Object: oldVMI})).To(BeTrue())
	g.Expect(p.Delete(event.DeleteEvent{Object: unassigned})).To(BeFalse())
}

func BenchmarkMachinesForVMI(b *testing.B) {
	for _, size := range []int{50, 100, 500, 1000, 5000} {
		b.Run(fmt.Sprintf("Machines-%d", size), func(b *testing.B) {
			localScheme := runtime.NewScheme()
			if err := capiv1.AddToScheme(localScheme); err != nil {
				b.Fatal(err)
			}
			objects := make([]client.Object, 0, size)
			for i := 0; i < size; i++ {
				name := fmt.Sprintf("worker-%d", i)
				objects = append(objects, &capiv1.Machine{
					ObjectMeta: metav1.ObjectMeta{Namespace: "management", Name: name},
					Spec: capiv1.MachineSpec{
						InfrastructureRef: capiv1.ContractVersionedObjectReference{Name: name},
					},
				})
			}
			r := &reconciler{
				client: fake.NewClientBuilder().WithScheme(localScheme).
					WithIndex(&capiv1.Machine{}, machineInfraRefIndex, machineInfraRefKeys).
					WithObjects(objects...).Build(),
			}
			mapVMI := r.machinesForVMI("management")
			vmi := &kubevirtv1.VirtualMachineInstance{
				ObjectMeta: metav1.ObjectMeta{Namespace: "infra", Name: fmt.Sprintf("worker-%d", size-1)},
			}
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if got := mapVMI(ctx, vmi); len(got) != 1 || got[0].Name != vmi.Name {
					b.Fatalf("unexpected mapping: %v", got)
				}
			}
		})
	}
}

func TestKubevirtEndpointNodeLocalityWhileVMITerminates(t *testing.T) {
	g := NewWithT(t)
	g.Expect(kubevirtv1.AddToScheme(scheme.Scheme)).To(Succeed())
	g.Expect(discoveryv1.AddToScheme(scheme.Scheme)).To(Succeed())
	now := metav1.Now()
	vmi := &kubevirtv1.VirtualMachineInstance{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "infra",
			Name:              "worker",
			DeletionTimestamp: &now,
			Finalizers:        []string{"kubevirt.io/virtualMachineControllerFinalize"},
		},
		Status: kubevirtv1.VirtualMachineInstanceStatus{NodeName: "infra-node-a"},
	}
	machine := &capiv1.Machine{
		ObjectMeta: metav1.ObjectMeta{Namespace: "management", Name: "machine"},
		Spec: capiv1.MachineSpec{
			InfrastructureRef: capiv1.ContractVersionedObjectReference{Name: vmi.Name},
		},
		Status: capiv1.MachineStatus{Phase: string(capiv1.MachinePhaseRunning)},
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: vmi.Namespace, Name: "local"},
		Spec:       corev1.ServiceSpec{ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyLocal},
	}
	r := &reconciler{
		kubevirtInfraClient: fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(&kubevirtv1.VirtualMachine{
			TypeMeta:   metav1.TypeMeta{Kind: "VirtualMachine", APIVersion: kubevirtv1.GroupVersion.String()},
			ObjectMeta: metav1.ObjectMeta{Namespace: vmi.Namespace, Name: vmi.Name, UID: "vm-uid"},
		}, vmi).Build(),
		CreateOrUpdateProvider: &simpleCreateOrUpdater{},
	}
	g.Expect(r.reconcileKubevirtPassthroughServiceEndpointsByIPFamily(t.Context(), machine, svc, corev1.IPv4Protocol, []string{"192.0.2.1"}, nil)).To(Succeed())
	slice := &discoveryv1.EndpointSlice{}
	g.Expect(r.kubevirtInfraClient.Get(t.Context(), client.ObjectKey{Namespace: svc.Namespace, Name: "local-machine-ipv4"}, slice)).To(Succeed())
	g.Expect(slice.Endpoints).To(HaveLen(1))
	g.Expect(slice.Endpoints[0].NodeName).To(Equal(ptr.To("infra-node-a")))
}
