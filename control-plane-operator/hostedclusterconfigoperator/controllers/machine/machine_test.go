package machine

import (
	"context"
	"fmt"
	goruntime "runtime"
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
	"k8s.io/client-go/util/workqueue"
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
			name:             "When a machine is not ready, it should mark endpointslices as not ready/not serving",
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
			name:             "When a machine is deleting, it should mark endpointslices as not ready, not serving, and terminating",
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
			name:             "When machines have Ready condition true and no phase, it should create ready/serving endpointslices",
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
			name:             "When machines have Ready condition false and no phase, it should create not-ready endpointslices",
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
			name:             "When machines have InfrastructureReady and NodeHealthy conditions but no Ready condition, it should create ready endpointslices",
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
			name:             "When machine has InfrastructureReady but NodeHealthy is false, it should create not-ready endpointslices",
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
			name:             "When machines have link-local addresses, it should filter them from EndpointSlice endpoints",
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
			name:             "When machines have multiple same-family InternalIPs, it should use only the first per family",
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
			name: "When phase is Running and no conditions, it should be ready and serving",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{Phase: string(capiv1.MachinePhaseRunning)},
			},
			wantReady: true,
			wantServe: true,
			wantTerm:  false,
		},
		{
			name: "When phase is empty and no conditions, it should not be ready",
			machine: &capiv1.Machine{
				Status: capiv1.MachineStatus{},
			},
			wantReady: false,
			wantServe: false,
			wantTerm:  false,
		},
		{
			name: "When Ready condition is true and phase is empty, it should be ready",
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
			name: "When Ready condition is true but phase is Deleting, it should be serving but not ready",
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
			name: "When InfrastructureReady and NodeHealthy are true without Ready condition, it should be ready",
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
			name: "When InfrastructureReady is true but NodeHealthy is false, it should not be ready",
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
			name: "When only InfrastructureReady is true (NodeHealthy absent) and phase is Running, it should fall through to phase and be ready",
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
			name: "When only InfrastructureReady is true (NodeHealthy absent) and phase is empty, it should not be ready",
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
			name: "When only InfrastructureReady is false (NodeHealthy absent), it should not be ready even with phase Running",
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
			name: "When only NodeHealthy is false (InfrastructureReady absent), it should not be ready even with phase Running",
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
			name: "When Ready condition is false, it should override phase Running",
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
			name: "When machine has deletionTimestamp, it should be terminating regardless of conditions",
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

func TestReconciler_ReconcileKubevirtPassthroughServiceEndpointsByIPFamily(t *testing.T) {
	t.Run("When the VMI changes node, it should follow it with nodeName for both IP families and traffic policies", testEndpointNodeNameFollowsVMI)
	t.Run("When the VMI terminates, it should keep nodeName", testEndpointNodeNameWhileVMITerminates)
}

func testEndpointNodeNameFollowsVMI(t *testing.T) {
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
				g.Expect(r.reconcileKubevirtPassthroughServiceEndpointsByIPFamily(t.Context(), machine, svc, family, []string{address}, nil, nil)).To(Succeed())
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

func TestVmiPlacementChanged(t *testing.T) {
	vmiOn := func(node string) *kubevirtv1.VirtualMachineInstance {
		return &kubevirtv1.VirtualMachineInstance{
			Status: kubevirtv1.VirtualMachineInstanceStatus{NodeName: node},
		}
	}
	now := metav1.Now()
	deleting := vmiOn("node-a")
	deleting.DeletionTimestamp = &now
	relabeled := vmiOn("node-a")
	relabeled.Labels = map[string]string{"test": "changed"}
	testCases := []struct {
		name   string
		oldVMI *kubevirtv1.VirtualMachineInstance
		newVMI *kubevirtv1.VirtualMachineInstance
		want   bool
	}{
		{name: "When the VMI stays on its node, it should not report a change", oldVMI: vmiOn("node-a"), newVMI: vmiOn("node-a")},
		{name: "When the VMI migrates to another node, it should report a change", oldVMI: vmiOn("node-a"), newVMI: vmiOn("node-b"), want: true},
		{name: "When the VMI loses its node, it should report a change", oldVMI: vmiOn("node-a"), newVMI: vmiOn(""), want: true},
		{name: "When the VMI gets scheduled, it should report a change", oldVMI: vmiOn(""), newVMI: vmiOn("node-a"), want: true},
		{name: "When the VMI starts deleting on the same node, it should not report a change", oldVMI: vmiOn("node-a"), newVMI: deleting},
		{name: "When only the VMI metadata changes, it should not report a change", oldVMI: vmiOn("node-a"), newVMI: relabeled},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(vmiPlacementChanged(event.UpdateEvent{ObjectOld: tc.oldVMI, ObjectNew: tc.newVMI})).To(Equal(tc.want))
		})
	}
}

func TestVmiPlacementPredicate(t *testing.T) {
	scheduled := &kubevirtv1.VirtualMachineInstance{
		Status: kubevirtv1.VirtualMachineInstanceStatus{NodeName: "node-a"},
	}
	unassigned := &kubevirtv1.VirtualMachineInstance{}
	p := vmiPlacementPredicate()
	t.Run("When a scheduled VMI is created or deleted, it should pass the event", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(p.Create(event.CreateEvent{Object: scheduled})).To(BeTrue())
		g.Expect(p.Delete(event.DeleteEvent{Object: scheduled})).To(BeTrue())
	})
	t.Run("When an unscheduled VMI is created or deleted, it should drop the event", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(p.Create(event.CreateEvent{Object: unassigned})).To(BeFalse())
		g.Expect(p.Delete(event.DeleteEvent{Object: unassigned})).To(BeFalse())
	})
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

func testEndpointNodeNameWhileVMITerminates(t *testing.T) {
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
	g.Expect(r.reconcileKubevirtPassthroughServiceEndpointsByIPFamily(t.Context(), machine, svc, corev1.IPv4Protocol, []string{"192.0.2.1"}, nil, nil)).To(Succeed())
	slice := &discoveryv1.EndpointSlice{}
	g.Expect(r.kubevirtInfraClient.Get(t.Context(), client.ObjectKey{Namespace: svc.Namespace, Name: "local-machine-ipv4"}, slice)).To(Succeed())
	g.Expect(slice.Endpoints).To(HaveLen(1))
	g.Expect(slice.Endpoints[0].NodeName).To(Equal(ptr.To("infra-node-a")))
}

// tenantTestSlice builds a tenant EndpointSlice of the tenant Service
// tenant-ns/tenant-svc.
func tenantTestSlice(name string, addressType discoveryv1.AddressType, endpoints ...discoveryv1.Endpoint) *discoveryv1.EndpointSlice {
	return &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant-ns",
			Name:      name,
			Labels:    map[string]string{discoveryv1.LabelServiceName: "tenant-svc"},
		},
		AddressType: addressType,
		Endpoints:   endpoints,
	}
}

// tenantTestEndpoint builds a tenant endpoint on a node; a nil condition is
// left unset.
func tenantTestEndpoint(node string, ready, serving, terminating *bool) discoveryv1.Endpoint {
	return discoveryv1.Endpoint{
		Addresses: []string{"10.128.0.10"},
		NodeName:  ptr.To(node),
		Conditions: discoveryv1.EndpointConditions{
			Ready:       ready,
			Serving:     serving,
			Terminating: terminating,
		},
	}
}

func TestReconciler_ReconcileKubevirtPassthroughService(t *testing.T) {
	g := NewWithT(t)
	g.Expect(kubevirtv1.AddToScheme(scheme.Scheme)).To(Succeed())
	g.Expect(discoveryv1.AddToScheme(scheme.Scheme)).To(Succeed())
	g.Expect(capiv1.AddToScheme(scheme.Scheme)).To(Succeed())

	yes, no := ptr.To(true), ptr.To(false)
	readyEndpoint := discoveryv1.EndpointConditions{Ready: yes, Serving: yes, Terminating: no}
	fallbackEndpoint := discoveryv1.EndpointConditions{Ready: no, Serving: yes, Terminating: yes}
	mirrorLabels := map[string]string{
		tenantServiceNameLabelKey:      "tenant-svc",
		tenantServiceNamespaceLabelKey: "tenant-ns",
		clusterNameLabelKey:            "cluster1",
	}
	ipv4, ipv6 := discoveryv1.AddressTypeIPv4, discoveryv1.AddressTypeIPv6

	testCases := []struct {
		name         string
		policy       corev1.ServiceExternalTrafficPolicy
		labels       map[string]string
		nodeRef      string
		tenantSlices []client.Object
		// want maps the mirror slice of each IP family to its endpoint
		// conditions; nil means the slice has no endpoint.
		want map[corev1.IPFamily]*discoveryv1.EndpointConditions
	}{
		{
			name:         "When the mirror is Local and the machine's node runs a ready tenant endpoint, it should add a ready endpoint",
			policy:       corev1.ServiceExternalTrafficPolicyLocal,
			labels:       mirrorLabels,
			nodeRef:      "worker",
			tenantSlices: []client.Object{tenantTestSlice("a", ipv4, tenantTestEndpoint("other", yes, yes, no)), tenantTestSlice("b", ipv4, tenantTestEndpoint("worker", yes, yes, no))},
			want:         map[corev1.IPFamily]*discoveryv1.EndpointConditions{corev1.IPv4Protocol: &readyEndpoint},
		},
		{
			name:         "When the mirror is Local and tenant endpoints only run on other nodes, it should add no endpoint",
			policy:       corev1.ServiceExternalTrafficPolicyLocal,
			labels:       mirrorLabels,
			nodeRef:      "worker",
			tenantSlices: []client.Object{tenantTestSlice("a", ipv4, tenantTestEndpoint("other", yes, yes, no))},
			want:         map[corev1.IPFamily]*discoveryv1.EndpointConditions{corev1.IPv4Protocol: nil},
		},
		{
			name:         "When the machine's node only runs serving and terminating tenant endpoints, it should add a fallback endpoint",
			policy:       corev1.ServiceExternalTrafficPolicyLocal,
			labels:       mirrorLabels,
			nodeRef:      "worker",
			tenantSlices: []client.Object{tenantTestSlice("a", ipv4, tenantTestEndpoint("worker", no, yes, yes))},
			want:         map[corev1.IPFamily]*discoveryv1.EndpointConditions{corev1.IPv4Protocol: &fallbackEndpoint},
		},
		{
			name:         "When a terminating tenant endpoint leaves serving unset, it should treat it as serving and add a fallback endpoint",
			policy:       corev1.ServiceExternalTrafficPolicyLocal,
			labels:       mirrorLabels,
			nodeRef:      "worker",
			tenantSlices: []client.Object{tenantTestSlice("a", ipv4, tenantTestEndpoint("worker", no, nil, yes))},
			want:         map[corev1.IPFamily]*discoveryv1.EndpointConditions{corev1.IPv4Protocol: &fallbackEndpoint},
		},
		{
			name:         "When a tenant endpoint is serving but neither ready nor terminating, it should add no endpoint",
			policy:       corev1.ServiceExternalTrafficPolicyLocal,
			labels:       mirrorLabels,
			nodeRef:      "worker",
			tenantSlices: []client.Object{tenantTestSlice("a", ipv4, tenantTestEndpoint("worker", no, yes, no))},
			want:         map[corev1.IPFamily]*discoveryv1.EndpointConditions{corev1.IPv4Protocol: nil},
		},
		{
			name:         "When publishNotReadyAddresses marks a not serving tenant endpoint ready, it should add a ready endpoint",
			policy:       corev1.ServiceExternalTrafficPolicyLocal,
			labels:       mirrorLabels,
			nodeRef:      "worker",
			tenantSlices: []client.Object{tenantTestSlice("a", ipv4, tenantTestEndpoint("worker", yes, no, no))},
			want:         map[corev1.IPFamily]*discoveryv1.EndpointConditions{corev1.IPv4Protocol: &readyEndpoint},
		},
		{
			name:         "When the machine's node only runs not ready tenant endpoints, it should add no endpoint",
			policy:       corev1.ServiceExternalTrafficPolicyLocal,
			labels:       mirrorLabels,
			nodeRef:      "worker",
			tenantSlices: []client.Object{tenantTestSlice("a", ipv4, tenantTestEndpoint("worker", no, no, no))},
			want:         map[corev1.IPFamily]*discoveryv1.EndpointConditions{corev1.IPv4Protocol: nil},
		},
		{
			name:    "When a dual-stack tenant Service runs its IPv4 endpoint on this node and its IPv6 endpoint elsewhere, it should only add the IPv4 endpoint",
			policy:  corev1.ServiceExternalTrafficPolicyLocal,
			labels:  mirrorLabels,
			nodeRef: "worker",
			tenantSlices: []client.Object{
				tenantTestSlice("v4", ipv4, tenantTestEndpoint("worker", yes, yes, no)),
				tenantTestSlice("v6", ipv6, tenantTestEndpoint("other", yes, yes, no)),
			},
			want: map[corev1.IPFamily]*discoveryv1.EndpointConditions{corev1.IPv4Protocol: &readyEndpoint, corev1.IPv6Protocol: nil},
		},
		{
			name:         "When the mirror is Local and the machine has no node yet, it should add no endpoint",
			policy:       corev1.ServiceExternalTrafficPolicyLocal,
			labels:       mirrorLabels,
			tenantSlices: []client.Object{tenantTestSlice("a", ipv4, tenantTestEndpoint("worker", yes, yes, no))},
			want:         map[corev1.IPFamily]*discoveryv1.EndpointConditions{corev1.IPv4Protocol: nil},
		},
		{
			name:    "When the mirror is Cluster, it should add the machine regardless of tenant endpoints",
			policy:  corev1.ServiceExternalTrafficPolicyCluster,
			labels:  mirrorLabels,
			nodeRef: "worker",
			want:    map[corev1.IPFamily]*discoveryv1.EndpointConditions{corev1.IPv4Protocol: &readyEndpoint, corev1.IPv6Protocol: &readyEndpoint},
		},
		{
			name:    "When a Local service carries no tenant service labels, it should add the machine regardless of tenant endpoints",
			policy:  corev1.ServiceExternalTrafficPolicyLocal,
			nodeRef: "worker",
			want:    map[corev1.IPFamily]*discoveryv1.EndpointConditions{corev1.IPv4Protocol: &readyEndpoint},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			vm := &kubevirtv1.VirtualMachine{
				TypeMeta:   metav1.TypeMeta{Kind: "VirtualMachine", APIVersion: kubevirtv1.GroupVersion.String()},
				ObjectMeta: metav1.ObjectMeta{Namespace: "infra", Name: "vm-worker", UID: "vm-uid"},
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
				Status: capiv1.MachineStatus{
					Phase:   string(capiv1.MachinePhaseRunning),
					NodeRef: capiv1.MachineNodeReference{Name: tc.nodeRef},
					Addresses: capiv1.MachineAddresses{
						{Type: capiv1.MachineInternalIP, Address: "192.0.2.1"},
						{Type: capiv1.MachineInternalIP, Address: "2001:db8::1"},
					},
				},
			}
			families := []corev1.IPFamily{}
			for _, family := range []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol} {
				if _, ok := tc.want[family]; ok {
					families = append(families, family)
				}
			}
			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Namespace: vm.Namespace, Name: "mirror", Labels: tc.labels},
				Spec: corev1.ServiceSpec{
					ExternalTrafficPolicy: tc.policy,
					IPFamilies:            families,
					Ports:                 []corev1.ServicePort{{Name: "http", Protocol: corev1.ProtocolTCP, Port: 80, TargetPort: intstr.FromInt32(30080)}},
				},
			}
			r := &reconciler{
				client:              fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(machine).Build(),
				kubevirtInfraClient: fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(vm, vmi).Build(),
				tenantClient: fake.NewClientBuilder().WithScheme(scheme.Scheme).
					WithIndex(&discoveryv1.EndpointSlice{}, endpointSliceServiceIndex, endpointSliceServiceKeys).
					WithObjects(tc.tenantSlices...).Build(),
				CreateOrUpdateProvider: &simpleCreateOrUpdater{},
			}
			g.Expect(r.reconcileKubevirtPassthroughService(t.Context(), nil, client.ObjectKeyFromObject(machine), svc)).To(Succeed())

			for family, want := range tc.want {
				slice := &discoveryv1.EndpointSlice{}
				key := client.ObjectKey{Namespace: svc.Namespace, Name: "mirror-machine-" + strings.ToLower(string(family))}
				g.Expect(r.kubevirtInfraClient.Get(t.Context(), key, slice)).To(Succeed())
				if want == nil {
					g.Expect(slice.Endpoints).To(BeEmpty(), "%s endpoints", family)
					continue
				}
				g.Expect(slice.Endpoints).To(HaveLen(1), "%s endpoints", family)
				g.Expect(slice.Endpoints[0].NodeName).To(Equal(ptr.To("infra-node-a")))
				g.Expect(slice.Endpoints[0].Conditions).To(Equal(*want), "%s conditions", family)
			}
		})
	}
}

func TestTenantLocality_Restrict(t *testing.T) {
	conditions := func(ready, serving, terminating bool) discoveryv1.EndpointConditions {
		return discoveryv1.EndpointConditions{Ready: ptr.To(ready), Serving: ptr.To(serving), Terminating: ptr.To(terminating)}
	}
	testCases := []struct {
		name    string
		local   tenantLocality
		machine discoveryv1.EndpointConditions
		want    discoveryv1.EndpointConditions
	}{
		{
			name:    "When the machine and a tenant endpoint are ready, it should be ready",
			local:   tenantLocality{ready: true},
			machine: conditions(true, true, false),
			want:    conditions(true, true, false),
		},
		{
			name:    "When only fallback tenant endpoints are left, it should be serving and terminating",
			local:   tenantLocality{fallback: true},
			machine: conditions(true, true, false),
			want:    conditions(false, true, true),
		},
		{
			name:    "When the machine is deleting, it should stay terminating even with ready tenant endpoints",
			local:   tenantLocality{ready: true},
			machine: conditions(false, true, true),
			want:    conditions(false, true, true),
		},
		{
			name:    "When the machine is not ready, it should not be ready or serving even with ready tenant endpoints",
			local:   tenantLocality{ready: true},
			machine: conditions(false, false, false),
			want:    conditions(false, false, false),
		},
		{
			name:    "When the machine is not ready and only fallback tenant endpoints are left, it should only be terminating",
			local:   tenantLocality{fallback: true},
			machine: conditions(false, false, false),
			want:    conditions(false, false, true),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(tc.local.restrict(tc.machine)).To(Equal(tc.want))
		})
	}
}

func TestAddTenantEndpointsByNode(t *testing.T) {
	yes, no := ptr.To(true), ptr.To(false)
	testCases := []struct {
		name     string
		endpoint discoveryv1.Endpoint
		want     map[string]tenantLocality
	}{
		{name: "When all conditions are unset, it should count the endpoint as ready", endpoint: tenantTestEndpoint("a", nil, nil, nil), want: map[string]tenantLocality{"a": {ready: true}}},
		{name: "When the endpoint is ready, it should count it as ready", endpoint: tenantTestEndpoint("a", yes, yes, no), want: map[string]tenantLocality{"a": {ready: true}}},
		{name: "When the endpoint is serving and terminating, it should count it as fallback", endpoint: tenantTestEndpoint("a", no, yes, yes), want: map[string]tenantLocality{"a": {fallback: true}}},
		{name: "When a terminating endpoint leaves serving unset, it should count it as fallback", endpoint: tenantTestEndpoint("a", no, nil, yes), want: map[string]tenantLocality{"a": {fallback: true}}},
		{name: "When the endpoint is serving but not terminating, it should not count it", endpoint: tenantTestEndpoint("a", no, yes, no), want: map[string]tenantLocality{"a": {}}},
		{name: "When the endpoint is terminating but not serving, it should not count it", endpoint: tenantTestEndpoint("a", no, no, yes), want: map[string]tenantLocality{"a": {}}},
		{name: "When the endpoint is ready but not serving, it should count it as ready", endpoint: tenantTestEndpoint("a", yes, no, no), want: map[string]tenantLocality{"a": {ready: true}}},
		{name: "When the endpoint has no node, it should skip it", endpoint: discoveryv1.Endpoint{Conditions: discoveryv1.EndpointConditions{Ready: yes}}, want: map[string]tenantLocality{}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			byNode := map[string]tenantLocality{}
			addTenantEndpointsByNode(byNode, tenantTestSlice("a", discoveryv1.AddressTypeIPv4, tc.endpoint))
			g.Expect(byNode).To(Equal(tc.want))
		})
	}
}

// newTenantEndpointChangeReconciler returns a reconciler with machines
// machine-0..machine-<count-1> on tenant nodes node-0..node-<count-1> and the
// given infra Services.
func newTenantEndpointChangeReconciler(tb testing.TB, count int, services ...client.Object) *reconciler {
	tb.Helper()
	localScheme := runtime.NewScheme()
	if err := capiv1.AddToScheme(localScheme); err != nil {
		tb.Fatal(err)
	}
	if err := corev1.AddToScheme(localScheme); err != nil {
		tb.Fatal(err)
	}
	machines := make([]client.Object, 0, count)
	for i := 0; i < count; i++ {
		machines = append(machines, &capiv1.Machine{
			ObjectMeta: metav1.ObjectMeta{Namespace: "management", Name: fmt.Sprintf("machine-%d", i)},
			Status:     capiv1.MachineStatus{NodeRef: capiv1.MachineNodeReference{Name: fmt.Sprintf("node-%d", i)}},
		})
	}
	return &reconciler{
		client: fake.NewClientBuilder().WithScheme(localScheme).
			WithIndex(&capiv1.Machine{}, machineNodeRefIndex, machineNodeRefKeys).
			WithObjects(machines...).Build(),
		kubevirtInfraClient: fake.NewClientBuilder().WithScheme(localScheme).
			WithIndex(&corev1.Service{}, mirrorTenantServiceIndex, mirrorTenantServiceKeys).
			WithObjects(services...).Build(),
	}
}

func tenantEndpointChangeTestHCP() *hyperv1.HostedControlPlane {
	return &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Namespace: "management", Name: "hcp", Labels: map[string]string{clusterNameLabelKey: "cluster1"}},
		Spec: hyperv1.HostedControlPlaneSpec{
			Platform: hyperv1.PlatformSpec{Type: hyperv1.KubevirtPlatform, Kubevirt: &hyperv1.KubevirtPlatformSpec{}},
		},
	}
}

func tenantEndpointChangeTestMirror(name, tenantName, cluster string, policy corev1.ServiceExternalTrafficPolicy) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "management", Name: name, Labels: map[string]string{
			tenantServiceNameLabelKey:      tenantName,
			tenantServiceNamespaceLabelKey: "tenant-ns",
			clusterNameLabelKey:            cluster,
		}},
		Spec: corev1.ServiceSpec{ExternalTrafficPolicy: policy},
	}
}

func TestReconciler_MachinesForTenantEndpointChange(t *testing.T) {
	yes, no := ptr.To(true), ptr.To(false)
	ipv4 := discoveryv1.AddressTypeIPv4
	hcp := tenantEndpointChangeTestHCP()
	r := newTenantEndpointChangeReconciler(t, 100,
		tenantEndpointChangeTestMirror("local", "tenant-svc", "cluster1", corev1.ServiceExternalTrafficPolicyLocal),
		tenantEndpointChangeTestMirror("other-local", "other-svc", "cluster1", corev1.ServiceExternalTrafficPolicyLocal),
		tenantEndpointChangeTestMirror("cluster", "cluster-svc", "cluster1", corev1.ServiceExternalTrafficPolicyCluster),
		tenantEndpointChangeTestMirror("other-cluster", "foreign-svc", "cluster2", corev1.ServiceExternalTrafficPolicyLocal),
	)
	requestsFor := func(machines ...string) []reconcile.Request {
		requests := []reconcile.Request{}
		for _, machine := range machines {
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "management", Name: machine}})
		}
		return requests
	}
	withService := func(slice *discoveryv1.EndpointSlice, service string) *discoveryv1.EndpointSlice {
		slice.Labels[discoveryv1.LabelServiceName] = service
		return slice
	}
	onNode0 := tenantTestSlice("s", ipv4, tenantTestEndpoint("node-0", yes, yes, no))

	testCases := []struct {
		name   string
		oldObj client.Object
		newObj client.Object
		want   []reconcile.Request
	}{
		{
			name:   "When a backend moves from one node to another, it should only queue the machines on both nodes",
			oldObj: onNode0,
			newObj: tenantTestSlice("s", ipv4, tenantTestEndpoint("node-1", yes, yes, no)),
			want:   requestsFor("machine-0", "machine-1"),
		},
		{
			name:   "When a backend turns not ready, it should queue the machine on its node",
			oldObj: onNode0,
			newObj: tenantTestSlice("s", ipv4, tenantTestEndpoint("node-0", no, yes, no)),
			want:   requestsFor("machine-0"),
		},
		{
			name:   "When only a backend address changes, it should queue nothing",
			oldObj: onNode0,
			newObj: func() client.Object {
				s := onNode0.DeepCopy()
				s.Endpoints[0].Addresses = []string{"10.128.0.11"}
				return s
			}(),
		},
		{
			name:   "When a slice is created, it should queue the machines on its nodes",
			newObj: tenantTestSlice("s", ipv4, tenantTestEndpoint("node-2", yes, yes, no), tenantTestEndpoint("node-3", nil, nil, nil)),
			want:   requestsFor("machine-2", "machine-3"),
		},
		{
			name:   "When a slice is deleted, it should queue the machines on its former nodes",
			oldObj: onNode0,
			want:   requestsFor("machine-0"),
		},
		{
			name:   "When a slice moves to another Service with a Local mirror, it should queue the machines for both Services",
			oldObj: onNode0,
			newObj: withService(tenantTestSlice("s", ipv4, tenantTestEndpoint("node-0", yes, yes, no)), "other-svc"),
			want:   requestsFor("machine-0"),
		},
		{
			name:   "When a slice moves from a Service without a Local mirror to one with it, it should queue the machines on its nodes",
			oldObj: withService(tenantTestSlice("s", ipv4, tenantTestEndpoint("node-4", yes, yes, no)), "cluster-svc"),
			newObj: tenantTestSlice("s", ipv4, tenantTestEndpoint("node-4", yes, yes, no)),
			want:   requestsFor("machine-4"),
		},
		{
			name:   "When the Service only has a Cluster mirror, it should queue nothing",
			oldObj: withService(tenantTestSlice("s", ipv4, tenantTestEndpoint("node-0", yes, yes, no)), "cluster-svc"),
			newObj: withService(tenantTestSlice("s", ipv4, tenantTestEndpoint("node-1", yes, yes, no)), "cluster-svc"),
		},
		{
			name:   "When the Local mirror belongs to another hosted cluster, it should queue nothing",
			newObj: withService(tenantTestSlice("s", ipv4, tenantTestEndpoint("node-0", yes, yes, no)), "foreign-svc"),
		},
		{
			name:   "When the Service has no mirror, it should queue nothing",
			newObj: withService(tenantTestSlice("s", ipv4, tenantTestEndpoint("node-0", yes, yes, no)), "unrelated-svc"),
		},
		{
			name:   "When the backend runs on a node without a machine, it should queue nothing",
			newObj: tenantTestSlice("s", ipv4, tenantTestEndpoint("node-100", yes, yes, no)),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			got := r.machinesForTenantEndpointChange(t.Context(), hcp, tc.oldObj, tc.newObj)
			if len(tc.want) == 0 {
				g.Expect(got).To(BeEmpty())
				return
			}
			g.Expect(got).To(ConsistOf(tc.want))
		})
	}
}

func TestReconciler_TenantEndpointSliceHandler(t *testing.T) {
	g := NewWithT(t)
	yes, no := ptr.To(true), ptr.To(false)
	r := newTenantEndpointChangeReconciler(t, 3,
		tenantEndpointChangeTestMirror("local", "tenant-svc", "cluster1", corev1.ServiceExternalTrafficPolicyLocal))
	h := r.tenantEndpointSliceHandler(tenantEndpointChangeTestHCP())
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer q.ShutDown()
	oldSlice := tenantTestSlice("s", discoveryv1.AddressTypeIPv4, tenantTestEndpoint("node-0", yes, yes, no))
	newSlice := tenantTestSlice("s", discoveryv1.AddressTypeIPv4, tenantTestEndpoint("node-1", yes, yes, no))
	// Drain after each event: the queue deduplicates requests, so a combined
	// check would not notice a missing handler.
	drain := func() []string {
		got := []string{}
		for q.Len() > 0 {
			request, _ := q.Get()
			got = append(got, request.Name)
			q.Done(request)
		}
		return got
	}

	h.Update(t.Context(), event.UpdateEvent{ObjectOld: oldSlice, ObjectNew: newSlice}, q)
	g.Expect(drain()).To(ConsistOf("machine-0", "machine-1"))
	h.Delete(t.Context(), event.DeleteEvent{Object: newSlice}, q)
	g.Expect(drain()).To(ConsistOf("machine-1"))
	h.Create(t.Context(), event.CreateEvent{Object: tenantTestSlice("t", discoveryv1.AddressTypeIPv4, tenantTestEndpoint("node-2", yes, yes, no))}, q)
	g.Expect(drain()).To(ConsistOf("machine-2"))
}

func TestMirrorTenantServiceKeys(t *testing.T) {
	g := NewWithT(t)
	g.Expect(mirrorTenantServiceKeys(tenantEndpointChangeTestMirror("m", "svc", "cluster1", corev1.ServiceExternalTrafficPolicyLocal))).To(Equal([]string{"tenant-ns/svc"}))
	g.Expect(mirrorTenantServiceKeys(&corev1.Service{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{tenantServiceNameLabelKey: "svc"}}})).To(BeEmpty())
}

func TestEndpointSliceServiceKeys(t *testing.T) {
	g := NewWithT(t)
	g.Expect(endpointSliceServiceKeys(tenantTestSlice("s", discoveryv1.AddressTypeIPv4))).To(Equal([]string{"tenant-ns/tenant-svc"}))
	g.Expect(endpointSliceServiceKeys(&discoveryv1.EndpointSlice{})).To(BeEmpty())
}

func TestMachineNodeRefKeys(t *testing.T) {
	g := NewWithT(t)
	g.Expect(machineNodeRefKeys(&capiv1.Machine{Status: capiv1.MachineStatus{NodeRef: capiv1.MachineNodeReference{Name: "node"}}})).To(Equal([]string{"node"}))
	g.Expect(machineNodeRefKeys(&capiv1.Machine{})).To(BeEmpty())
	g.Expect(machineNodeRefKeys(&corev1.Service{})).To(BeEmpty())
}

func TestTrimTenantEndpointSlice(t *testing.T) {
	g := NewWithT(t)
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "tenant-ns",
			Name:            "svc-abc",
			UID:             "uid",
			ResourceVersion: "42",
			Labels:          map[string]string{discoveryv1.LabelServiceName: "svc", discoveryv1.LabelManagedBy: "endpointslice-controller.k8s.io"},
			Annotations:     map[string]string{"a": "b"},
			ManagedFields:   []metav1.ManagedFieldsEntry{{Manager: "kube-controller-manager"}},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints: []discoveryv1.Endpoint{{
			Addresses:  []string{"10.128.0.10"},
			NodeName:   ptr.To("worker"),
			TargetRef:  &corev1.ObjectReference{Kind: "Pod", Name: "pod"},
			Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)},
		}},
		Ports: []discoveryv1.EndpointPort{{Port: ptr.To[int32](8080)}},
	}
	trimmed, err := trimTenantEndpointSlice(slice)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(trimmed).To(Equal(&discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "tenant-ns",
			Name:            "svc-abc",
			UID:             "uid",
			ResourceVersion: "42",
			Labels:          map[string]string{discoveryv1.LabelServiceName: "svc"},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints: []discoveryv1.Endpoint{{
			NodeName:   ptr.To("worker"),
			Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)},
		}},
	}))
	other := &corev1.Service{}
	passthrough, err := trimTenantEndpointSlice(other)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(passthrough).To(BeIdenticalTo(other))
}

// benchmarkTenantSlice builds a tenant EndpointSlice shaped like one the
// EndpointSlice controller writes for a Service with the given number of pod
// endpoints spread over 100 nodes.
func benchmarkTenantSlice(namespace, service string, endpoints int) *discoveryv1.EndpointSlice {
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       namespace,
			Name:            service + "-abcde",
			GenerateName:    service + "-",
			UID:             types.UID(namespace + "-" + service),
			ResourceVersion: "123456",
			Labels: map[string]string{
				discoveryv1.LabelServiceName: service,
				discoveryv1.LabelManagedBy:   "endpointslice-controller.k8s.io",
				"app":                        service,
			},
			Annotations:     map[string]string{"endpoints.kubernetes.io/last-change-trigger-time": "2026-12-20T10:00:00Z"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Service", Name: service, UID: "svc-uid", Controller: ptr.To(true)}},
			ManagedFields: []metav1.ManagedFieldsEntry{{
				Manager:    "kube-controller-manager",
				Operation:  metav1.ManagedFieldsOperationUpdate,
				APIVersion: "discovery.k8s.io/v1",
				FieldsType: "FieldsV1",
				FieldsV1:   &metav1.FieldsV1{Raw: []byte(`{"f:addressType":{},"f:endpoints":{},"f:metadata":{"f:labels":{".":{},"f:app":{}}},"f:ports":{}}`)},
			}},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: ptr.To("http"), Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To[int32](8080)}},
	}
	for i := 0; i < endpoints; i++ {
		slice.Endpoints = append(slice.Endpoints, discoveryv1.Endpoint{
			Addresses:  []string{fmt.Sprintf("10.128.%d.%d", i/250, i%250+1)},
			NodeName:   ptr.To(fmt.Sprintf("node-%d", i%100)),
			Zone:       ptr.To("zone-a"),
			TargetRef:  &corev1.ObjectReference{Kind: "Pod", Namespace: namespace, Name: fmt.Sprintf("%s-%d", service, i), UID: types.UID(fmt.Sprintf("pod-%d", i))},
			Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true), Serving: ptr.To(true), Terminating: ptr.To(false)},
		})
	}
	return slice
}

// retainedBytesPerObject reports the heap that count objects built by build
// keep alive, divided by count.
func retainedBytesPerObject(count int, build func(i int) any) float64 {
	objects := make([]any, count)
	var before, after goruntime.MemStats
	goruntime.GC()
	goruntime.ReadMemStats(&before)
	for i := range objects {
		objects[i] = build(i)
	}
	goruntime.GC()
	goruntime.ReadMemStats(&after)
	goruntime.KeepAlive(objects)
	return float64(after.HeapAlloc-before.HeapAlloc) / float64(count)
}

func BenchmarkTrimTenantEndpointSlice(b *testing.B) {
	const slices = 2000
	for _, endpoints := range []int{1, 10, 100} {
		source := benchmarkTenantSlice("tenant-ns", "svc", endpoints)
		b.Run(fmt.Sprintf("Endpoints-%d", endpoints), func(b *testing.B) {
			full := retainedBytesPerObject(slices, func(int) any { return source.DeepCopy() })
			trimmed := retainedBytesPerObject(slices, func(int) any {
				obj, err := trimTenantEndpointSlice(source.DeepCopy())
				if err != nil {
					b.Fatal(err)
				}
				return obj
			})
			b.ReportAllocs()
			for b.Loop() {
				if _, err := trimTenantEndpointSlice(source); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(full, "full-B/slice")
			b.ReportMetric(trimmed, "trimmed-B/slice")
		})
	}
}

// BenchmarkReconciler_MachinesForTenantEndpointChange measures the watch work
// for one readiness flip of a tenant endpoint, and how many Machine reconciles
// it queues, with 100 Machines and 20 other mirrors of the hosted cluster. The
// fake client scans every object on List, so the time is an upper bound for
// the indexed informer cache.
func BenchmarkReconciler_MachinesForTenantEndpointChange(b *testing.B) {
	const otherMirrors = 20
	hcp := tenantEndpointChangeTestHCP()
	for _, scenario := range []struct {
		name     string
		mirrors  []client.Object
		flipped  string
		wantNone bool
	}{
		{name: "NoLocalMirror", flipped: "svc-0", wantNone: true},
		{
			name:     "LocalMirror/UnrelatedServiceFlips",
			mirrors:  []client.Object{tenantEndpointChangeTestMirror("local", "svc-1", "cluster1", corev1.ServiceExternalTrafficPolicyLocal)},
			flipped:  "svc-0",
			wantNone: true,
		},
		{
			name:    "LocalMirror/ItsServiceFlips",
			mirrors: []client.Object{tenantEndpointChangeTestMirror("local", "svc-0", "cluster1", corev1.ServiceExternalTrafficPolicyLocal)},
			flipped: "svc-0",
		},
	} {
		b.Run(scenario.name, func(b *testing.B) {
			mirrors := scenario.mirrors
			for i := 0; i < otherMirrors; i++ {
				mirrors = append(mirrors, tenantEndpointChangeTestMirror(fmt.Sprintf("cluster-%d", i), fmt.Sprintf("other-%d", i), "cluster1", corev1.ServiceExternalTrafficPolicyCluster))
			}
			r := newTenantEndpointChangeReconciler(b, 100, mirrors...)
			ready, err := trimTenantEndpointSlice(benchmarkTenantSlice("tenant-ns", scenario.flipped, 10))
			if err != nil {
				b.Fatal(err)
			}
			notReady := ready.(*discoveryv1.EndpointSlice).DeepCopy()
			notReady.Endpoints[0].Conditions.Ready = ptr.To(false)
			notReady.Endpoints[0].Conditions.Serving = ptr.To(false)
			queued := 0
			b.ReportAllocs()
			for b.Loop() {
				queued += len(r.machinesForTenantEndpointChange(b.Context(), hcp, ready.(*discoveryv1.EndpointSlice), notReady))
			}
			perOp := float64(queued) / float64(b.N)
			if scenario.wantNone && perOp != 0 {
				b.Fatalf("expected no queued machines, got %v per flip", perOp)
			}
			b.ReportMetric(perOp, "machines/op")
		})
	}
}
