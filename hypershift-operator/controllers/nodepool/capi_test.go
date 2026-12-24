package nodepool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/pkg/manifests"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/releaseinfo"
	"github.com/openshift/hypershift/support/testutil"
	"github.com/openshift/hypershift/support/upsert"

	imageapi "github.com/openshift/api/image/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	capiaws "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	capiazure "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	capikubevirt "sigs.k8s.io/cluster-api-provider-kubevirt/api/v1alpha1"
	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/go-logr/logr"
)

func TestHasStatusCapacity(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name     string
		template client.Object
		expect   bool
	}{
		{
			name: "When AWSMachineTemplate has Status.Capacity, it should return true",
			template: &capiaws.AWSMachineTemplate{
				Status: capiaws.AWSMachineTemplateStatus{
					Capacity: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("16Gi"),
					},
				},
			},
			expect: true,
		},
		{
			name:     "When AWSMachineTemplate has empty Status.Capacity, it should return false",
			template: &capiaws.AWSMachineTemplate{},
			expect:   false,
		},
		{
			name: "When AzureMachineTemplate has Status.Capacity, it should return true",
			template: &capiazure.AzureMachineTemplate{
				Status: capiazure.AzureMachineTemplateStatus{
					Capacity: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("16Gi"),
					},
				},
			},
			expect: true,
		},
		{
			name:     "When AzureMachineTemplate has empty Status.Capacity, it should return false",
			template: &capiazure.AzureMachineTemplate{},
			expect:   false,
		},
		{
			name:     "When template is an unsupported type, it should return false",
			template: &capikubevirt.KubevirtMachineTemplate{},
			expect:   false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(hasStatusCapacity(tc.template)).To(Equal(tc.expect))
		})
	}
}

func TestSetMachineSetReplicas(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name                        string
		nodePool                    *hyperv1.NodePool
		machineSet                  *capiv1.MachineSet
		scaleFromZeroSupported      bool
		expectReplicas              int32
		expectAutoscalerAnnotations map[string]string
	}{
		{
			name: "When autoscaling is enabled and the MachineSet has nil replicas, it should set current replicas to 1 and set annotations",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](1),
						Max: 5,
					},
				},
			},
			machineSet: &capiv1.MachineSet{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.Now(),
				},
				Spec: capiv1.MachineSetSpec{
					Replicas: nil,
				},
			},
			expectReplicas: 1,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "1",
				autoscalerMaxAnnotation: "5",
			},
		},
		{
			name: "When autoscaling is enabled and the MachineSet has nil replicas with min=2, it should set replicas to min and set annotations",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](2),
						Max: 5,
					},
				},
			},
			machineSet: &capiv1.MachineSet{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.Now(),
				},
				Spec: capiv1.MachineSetSpec{
					Replicas: nil,
				},
			},
			expectReplicas: 2,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "2",
				autoscalerMaxAnnotation: "5",
			},
		},
		{
			name: "When autoscaling is enabled and the MachineSet has replicas below min, it should set replicas to autoScaling.min",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](2),
						Max: 5,
					},
				},
			},
			machineSet: &capiv1.MachineSet{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.Now(),
				},
				Spec: capiv1.MachineSetSpec{
					Replicas: ptr.To[int32](1),
				},
			},
			expectReplicas: 2,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "2",
				autoscalerMaxAnnotation: "5",
			},
		},
		{
			name: "When autoscaling is enabled and the MachineSet has replicas above max, it should set replicas to autoScaling.max",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](2),
						Max: 5,
					},
				},
			},
			machineSet: &capiv1.MachineSet{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.Now(),
				},
				Spec: capiv1.MachineSetSpec{
					Replicas: ptr.To[int32](10),
				},
			},
			expectReplicas: 5,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "2",
				autoscalerMaxAnnotation: "5",
			},
		},
		{
			name: "When scale-from-zero is supported, it should allow min=0",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](0),
						Max: 5,
					},
				},
			},
			machineSet: &capiv1.MachineSet{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.Now(),
				},
				Spec: capiv1.MachineSetSpec{
					Replicas: nil,
				},
			},
			scaleFromZeroSupported: true,
			expectReplicas:         0,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "0",
				autoscalerMaxAnnotation: "5",
			},
		},
		{
			name: "When scale-from-zero is not supported, it should enforce min=1 even when NodePool specifies min=0",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](0),
						Max: 5,
					},
				},
			},
			machineSet: &capiv1.MachineSet{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.Now(),
				},
				Spec: capiv1.MachineSetSpec{
					Replicas: ptr.To[int32](0),
				},
			},
			expectReplicas: 1,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "1",
				autoscalerMaxAnnotation: "5",
			},
		},
		{
			name: "When KubeVirt platform specifies min=0, it should enforce min=1",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.KubevirtPlatform,
					},
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](0),
						Max: 5,
					},
				},
			},
			machineSet: &capiv1.MachineSet{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.Now(),
				},
				Spec: capiv1.MachineSetSpec{
					Replicas: ptr.To[int32](0),
				},
			},
			expectReplicas: 1,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "1",
				autoscalerMaxAnnotation: "5",
			},
		},
		{
			name: "When Agent platform specifies min=0, it should enforce min=1",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AgentPlatform,
					},
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](0),
						Max: 5,
					},
				},
			},
			machineSet: &capiv1.MachineSet{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.Now(),
				},
				Spec: capiv1.MachineSetSpec{
					Replicas: ptr.To[int32](0),
				},
			},
			expectReplicas: 1,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "1",
				autoscalerMaxAnnotation: "5",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			setMachineSetReplicas(tc.nodePool, tc.machineSet, tc.scaleFromZeroSupported)
			g.Expect(*tc.machineSet.Spec.Replicas).To(Equal(tc.expectReplicas))
			g.Expect(tc.machineSet.Annotations).To(Equal(tc.expectAutoscalerAnnotations))
		})
	}
}

func TestSetMachineDeploymentReplicas(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name                        string
		nodePool                    *hyperv1.NodePool
		machineDeployment           *capiv1.MachineDeployment
		scaleFromZeroSupported      bool
		expectReplicas              int32
		expectAutoscalerAnnotations map[string]string
	}{
		{
			name: "When autoscaling is disabled, it should set replicas directly",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					Replicas: ptr.To[int32](5),
				},
			},
			machineDeployment: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.Now(),
				},
			},
			expectReplicas: 5,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "0",
				autoscalerMaxAnnotation: "0",
			},
		},
		{
			name: "When autoscaling is enabled and replicas are within range, it should keep current replicas and set annotations",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](1),
						Max: 5,
					},
				},
			},
			machineDeployment: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.Now(),
				},
				Spec: capiv1.MachineDeploymentSpec{
					Replicas: ptr.To[int32](3),
				},
			},
			expectReplicas: 3,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "1",
				autoscalerMaxAnnotation: "5",
			},
		},
		{
			name: "When autoscaling is enabled and the MachineDeployment has not been created yet, it should set replicas to 1",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](1),
						Max: 5,
					},
				},
			},
			machineDeployment: &capiv1.MachineDeployment{},
			expectReplicas:    1,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "1",
				autoscalerMaxAnnotation: "5",
			},
		},
		{
			name: "When autoscaling is enabled and the MachineDeployment has 0 replicas, it should set replicas to 1",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](1),
						Max: 5,
					},
				},
			},
			machineDeployment: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.Now(),
				},
				Spec: capiv1.MachineDeploymentSpec{
					Replicas: ptr.To[int32](0),
				},
			},
			expectReplicas: 1,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "1",
				autoscalerMaxAnnotation: "5",
			},
		},
		{
			name: "When autoscaling is enabled and the MachineDeployment has nil replicas, it should set replicas to 1",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](1),
						Max: 5,
					},
				},
			},
			machineDeployment: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.Now(),
				},
				Spec: capiv1.MachineDeploymentSpec{
					Replicas: nil,
				},
			},
			expectReplicas: 1,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "1",
				autoscalerMaxAnnotation: "5",
			},
		},
		{
			name: "When autoscaling is enabled and the MachineDeployment has nil replicas with min=2, it should set replicas to min",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](2),
						Max: 5,
					},
				},
			},
			machineDeployment: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.Now(),
				},
				Spec: capiv1.MachineDeploymentSpec{
					Replicas: nil,
				},
			},
			expectReplicas: 2,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "2",
				autoscalerMaxAnnotation: "5",
			},
		},
		{
			name: "When autoscaling is enabled and the MachineDeployment has replicas below min, it should set replicas to autoScaling.min",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](2),
						Max: 5,
					},
				},
			},
			machineDeployment: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.Now(),
				},
				Spec: capiv1.MachineDeploymentSpec{
					Replicas: ptr.To[int32](1),
				},
			},
			expectReplicas: 2,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "2",
				autoscalerMaxAnnotation: "5",
			},
		},
		{
			name: "When autoscaling is enabled and the MachineDeployment has replicas above max, it should set replicas to autoScaling.max",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](2),
						Max: 5,
					},
				},
			},
			machineDeployment: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.Now(),
				},
				Spec: capiv1.MachineDeploymentSpec{
					Replicas: ptr.To[int32](10),
				},
			},
			expectReplicas: 5,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "2",
				autoscalerMaxAnnotation: "5",
			},
		},
		{
			name: "When scale-from-zero is supported, it should allow min=0",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](0),
						Max: 5,
					},
				},
			},
			machineDeployment: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.Now(),
				},
				Spec: capiv1.MachineDeploymentSpec{
					Replicas: nil,
				},
			},
			scaleFromZeroSupported: true,
			expectReplicas:         0,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "0",
				autoscalerMaxAnnotation: "5",
			},
		},
		{
			name: "When scale-from-zero is not supported, it should enforce min=1 even when NodePool specifies min=0",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](0),
						Max: 5,
					},
				},
			},
			machineDeployment: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.Now(),
				},
				Spec: capiv1.MachineDeploymentSpec{
					Replicas: ptr.To[int32](0),
				},
			},
			expectReplicas: 1,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "1",
				autoscalerMaxAnnotation: "5",
			},
		},
		{
			name: "When KubeVirt platform specifies min=0, it should enforce min=1",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.KubevirtPlatform,
					},
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](0),
						Max: 5,
					},
				},
			},
			machineDeployment: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.Now(),
				},
				Spec: capiv1.MachineDeploymentSpec{
					Replicas: ptr.To[int32](0),
				},
			},
			expectReplicas: 1,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "1",
				autoscalerMaxAnnotation: "5",
			},
		},
		{
			name: "When Agent platform specifies min=0, it should enforce min=1",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AgentPlatform,
					},
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](0),
						Max: 5,
					},
				},
			},
			machineDeployment: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.Now(),
				},
				Spec: capiv1.MachineDeploymentSpec{
					Replicas: ptr.To[int32](0),
				},
			},
			expectReplicas: 1,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "1",
				autoscalerMaxAnnotation: "5",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			setMachineDeploymentReplicas(tc.nodePool, tc.machineDeployment, tc.scaleFromZeroSupported)
			g.Expect(*tc.machineDeployment.Spec.Replicas).To(Equal(tc.expectReplicas))
			g.Expect(tc.machineDeployment.Annotations).To(Equal(tc.expectAutoscalerAnnotations))
		})
	}
}

// It returns a expected machineTemplateSpecJSON
// and a template and mutateTemplate able to produce an expected target template.
func RunTestMachineTemplateBuilders(t *testing.T, preCreateMachineTemplate bool) {
	g := NewWithT(t)
	c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects().Build()
	r := &NodePoolReconciler{
		Client: c,
	}

	infraID := "test"
	ami := "test"
	hcluster := &hyperv1.HostedCluster{
		TypeMeta:   metav1.TypeMeta{},
		ObjectMeta: metav1.ObjectMeta{},
		Spec: hyperv1.HostedClusterSpec{
			Release: hyperv1.Release{},
			InfraID: infraID,
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS: &hyperv1.AWSPlatformSpec{
					ResourceTags: nil,
				},
			},
		},
		Status: hyperv1.HostedClusterStatus{
			Platform: &hyperv1.PlatformStatus{
				AWS: &hyperv1.AWSPlatformStatus{
					DefaultWorkerSecurityGroupID: "default-sg",
				},
			},
		},
	}
	nodePool := &hyperv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: hyperv1.NodePoolSpec{
			Platform: hyperv1.NodePoolPlatform{
				Type: hyperv1.AWSPlatform,
				AWS: &hyperv1.AWSNodePoolPlatform{
					InstanceType:    "",
					InstanceProfile: "",
					Subnet:          hyperv1.AWSResourceReference{ID: ptr.To("subnet-xyz")},
					AMI:             ami,
					RootVolume: &hyperv1.Volume{
						Size: 16,
						Type: "io1",
						IOPS: 5000,
					},
					ResourceTags: nil,
				},
			},
		},
	}

	if preCreateMachineTemplate {
		preCreatedMachineTemplate := &capiaws.AWSMachineTemplate{
			ObjectMeta: metav1.ObjectMeta{
				Name:      nodePool.GetName(),
				Namespace: manifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name),
			},
			Spec: capiaws.AWSMachineTemplateSpec{
				Template: capiaws.AWSMachineTemplateResource{
					Spec: capiaws.AWSMachineSpec{
						AMI: capiaws.AMIReference{
							ID: ptr.To(ami),
						},
						IAMInstanceProfile:   "test-worker-profile",
						Subnet:               &capiaws.AWSResourceReference{},
						UncompressedUserData: ptr.To(true),
					},
				},
			},
		}
		err := r.Create(t.Context(), preCreatedMachineTemplate)
		g.Expect(err).ToNot(HaveOccurred())
	}

	expectedMachineTemplate := &capiaws.AWSMachineTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:        nodePool.GetName(),
			Namespace:   manifests.HostedControlPlaneNamespace(hcluster.Namespace, hcluster.Name),
			Annotations: map[string]string{nodePoolAnnotation: client.ObjectKeyFromObject(nodePool).String()},
		},
		Spec: capiaws.AWSMachineTemplateSpec{
			Template: capiaws.AWSMachineTemplateResource{
				Spec: capiaws.AWSMachineSpec{
					AMI: capiaws.AMIReference{
						ID: ptr.To(ami),
					},
					IAMInstanceProfile: "test-worker-profile",
					Subnet: &capiaws.AWSResourceReference{
						ID: ptr.To("subnet-xyz"),
					},
					UncompressedUserData: ptr.To(true),
					CloudInit: capiaws.CloudInit{
						InsecureSkipSecretsManager: true,
						SecureSecretsBackend:       "secrets-manager",
					},
					AdditionalTags: capiaws.Tags{
						awsClusterCloudProviderTagKey(infraID): infraLifecycleOwned,
					},
					AdditionalSecurityGroups: []capiaws.AWSResourceReference{
						{
							ID: ptr.To("default-sg"),
						},
					},
					RootVolume: &capiaws.Volume{
						Size: 16,
						Type: "io1",
						IOPS: 5000,
					},
					InstanceMetadataOptions: &capiaws.InstanceMetadataOptions{
						HTTPTokens:              capiaws.HTTPTokensStateOptional,
						HTTPPutResponseHopLimit: 2,
						HTTPEndpoint:            capiaws.InstanceMetadataEndpointStateEnabled,
						InstanceMetadataTags:    capiaws.InstanceMetadataEndpointStateDisabled,
					},
				},
			},
		},
	}
	expectedMachineTemplateSpecJSON, err := json.Marshal(expectedMachineTemplate.Spec)
	g.Expect(err).ToNot(HaveOccurred())

	expectedMachineTemplate.SetName(generateMachineTemplateName(nodePool, expectedMachineTemplateSpecJSON))

	capi := &CAPI{
		Token: &Token{
			ConfigGenerator: &ConfigGenerator{
				hostedCluster: hcluster,
				nodePool:      nodePool,
				Client:        c,
				rolloutConfig: &rolloutConfig{
					releaseImage: &releaseinfo.ReleaseImage{},
				},
			},
			cpoCapabilities: &CPOCapabilities{
				CreateDefaultAWSSecurityGroup: true,
			},
		},
		capiClusterName: "test",
	}
	template, err := capi.machineTemplateBuilders(t.Context())
	g.Expect(err).ToNot(HaveOccurred())

	machineTemplateSpec := template.(*capiaws.AWSMachineTemplate).Spec
	g.Expect(machineTemplateSpec).To(BeEquivalentTo(expectedMachineTemplate.Spec))

	// Validate that template and mutateTemplate are able to produce an expected target template.
	_, err = upsert.NewApplyProvider(false).ApplyManifest(t.Context(), r.Client, template)
	g.Expect(err).ToNot(HaveOccurred())

	gotMachineTemplate := &capiaws.AWSMachineTemplate{}
	g.Expect(r.Client.Get(t.Context(), client.ObjectKeyFromObject(template), gotMachineTemplate)).To(Succeed())
	g.Expect(expectedMachineTemplate.Spec).To(BeEquivalentTo(gotMachineTemplate.Spec))
	// ApplyManifest adds a desired-state-hash annotation; copy it so the assertion compares the rest of the annotations.
	if hash, ok := gotMachineTemplate.Annotations[upsert.DesiredStateHashAnnotation]; ok {
		expectedMachineTemplate.Annotations[upsert.DesiredStateHashAnnotation] = hash
	}
	g.Expect(expectedMachineTemplate.ObjectMeta.Annotations).To(BeEquivalentTo(gotMachineTemplate.ObjectMeta.Annotations))
}

func TestMachineTemplateBuilders(t *testing.T) {
	t.Parallel()
	RunTestMachineTemplateBuilders(t, false)
}

func TestMachineTemplateBuildersPreexisting(t *testing.T) {
	t.Parallel()
	RunTestMachineTemplateBuilders(t, true)
}

func TestCleanupMachineTemplates(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	nodePool := &hyperv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: hyperv1.NodePoolSpec{
			Platform: hyperv1.NodePoolPlatform{
				Type: hyperv1.AWSPlatform,
			},
		},
	}

	template1 := &capiaws.AWSMachineTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "template1",
			Namespace:   "test",
			Annotations: map[string]string{nodePoolAnnotation: client.ObjectKeyFromObject(nodePool).String()},
		},
		Spec: capiaws.AWSMachineTemplateSpec{},
	}

	template2 := &capiaws.AWSMachineTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "template2",
			Namespace:   "test",
			Annotations: map[string]string{nodePoolAnnotation: client.ObjectKeyFromObject(nodePool).String()},
		},
		Spec: capiaws.AWSMachineTemplateSpec{},
	}

	gvk, err := apiutil.GVKForObject(template1, api.Scheme)
	g.Expect(err).ToNot(HaveOccurred())
	// machine set referencing template1
	ms := &capiv1.MachineSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "machineSet",
			Namespace:   "test",
			Annotations: map[string]string{nodePoolAnnotation: client.ObjectKeyFromObject(nodePool).String()},
		},
		Spec: capiv1.MachineSetSpec{
			Template: capiv1.MachineTemplateSpec{
				Spec: capiv1.MachineSpec{
					InfrastructureRef: capiv1.ContractVersionedObjectReference{
						Kind:     gvk.Kind,
						APIGroup: gvk.Group,
						Name:     template1.Name,
					},
				},
			},
		},
	}

	c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(nodePool, template1, template2, ms).Build()
	capi := &CAPI{
		Token: &Token{
			ConfigGenerator: &ConfigGenerator{
				Client:   c,
				nodePool: nodePool,
			},
		},
	}

	err = capi.cleanupMachineTemplates(t.Context(), logr.Discard(), nodePool, "test", "")
	g.Expect(err).ToNot(HaveOccurred())

	templates, err := capi.listMachineTemplates()
	g.Expect(err).ToNot(HaveOccurred())
	// check template2 has been deleted
	g.Expect(len(templates)).To(Equal(1))
	g.Expect(templates[0].GetName()).To(Equal("template1"))
}

func TestListMachineTemplatesAWS(t *testing.T) {
	g := NewWithT(t)
	_ = capiaws.AddToScheme(api.Scheme)
	c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects().Build()
	r := &NodePoolReconciler{
		Client:                 c,
		CreateOrUpdateProvider: upsert.New(false),
	}
	nodePool := &hyperv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: hyperv1.NodePoolSpec{
			Platform: hyperv1.NodePoolPlatform{
				Type: hyperv1.AWSPlatform,
			},
		},
	}
	g.Expect(r.Client.Create(t.Context(), nodePool)).To(BeNil())

	// MachineTemplate with the expected annotation
	template1 := &capiaws.AWSMachineTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "template1",
			Namespace:   "test",
			Annotations: map[string]string{nodePoolAnnotation: client.ObjectKeyFromObject(nodePool).String()},
		},
		Spec: capiaws.AWSMachineTemplateSpec{},
	}
	g.Expect(r.Client.Create(t.Context(), template1)).To(BeNil())

	// MachineTemplate without the expected annotation
	template2 := &capiaws.AWSMachineTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "template2",
			Namespace: "test",
		},
		Spec: capiaws.AWSMachineTemplateSpec{},
	}
	g.Expect(r.Client.Create(t.Context(), template2)).To(BeNil())

	capi := &CAPI{
		Token: &Token{
			ConfigGenerator: &ConfigGenerator{
				Client:   c,
				nodePool: nodePool,
			},
		},
	}
	templates, err := capi.listMachineTemplates()
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(len(templates)).To(Equal(1))
	g.Expect(templates[0].GetName()).To(Equal("template1"))
}

func TestListMachineTemplatesIBMCloud(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)
	c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects().Build()
	r := &NodePoolReconciler{
		Client:                 c,
		CreateOrUpdateProvider: upsert.New(false),
	}
	nodePool := &hyperv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: hyperv1.NodePoolSpec{
			Platform: hyperv1.NodePoolPlatform{
				Type: hyperv1.IBMCloudPlatform,
			},
		},
	}
	g.Expect(r.Client.Create(t.Context(), nodePool)).To(BeNil())

	capi := &CAPI{
		Token: &Token{
			ConfigGenerator: &ConfigGenerator{
				Client:   c,
				nodePool: nodePool,
			},
		},
	}
	templates, err := capi.listMachineTemplates()
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(len(templates)).To(Equal(0))
}

func TestInPlaceUpgradeMaxUnavailable(t *testing.T) {
	t.Parallel()
	intPointer1 := intstr.FromInt(1)
	intPointer2 := intstr.FromInt(2)
	strPointer10 := intstr.FromString("10%")
	strPointer75 := intstr.FromString("75%")
	testCases := []struct {
		name     string
		nodePool *hyperv1.NodePool
		expect   int
	}{
		{
			name: "When no maxUnavailable is specified, it should default to 1",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Management: hyperv1.NodePoolManagement{
						InPlace: &hyperv1.InPlaceUpgrade{},
					},
					Replicas: ptr.To[int32](4),
				},
			},
			expect: 1,
		},
		{
			name: "When maxUnavailable is set to 1, it should return 1",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Management: hyperv1.NodePoolManagement{
						InPlace: &hyperv1.InPlaceUpgrade{
							MaxUnavailable: &intPointer1,
						},
					},
					Replicas: ptr.To[int32](4),
				},
			},
			expect: 1,
		},
		{
			name: "When maxUnavailable is set to 2, it should return 2",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Management: hyperv1.NodePoolManagement{
						InPlace: &hyperv1.InPlaceUpgrade{
							MaxUnavailable: &intPointer2,
						},
					},
					Replicas: ptr.To[int32](4),
				},
			},
			expect: 2,
		},
		{
			name: "When maxUnavailable is set to 75 percent, it should return 3",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Management: hyperv1.NodePoolManagement{
						InPlace: &hyperv1.InPlaceUpgrade{
							MaxUnavailable: &strPointer75,
						},
					},
					Replicas: ptr.To[int32](4),
				},
			},
			expect: 3,
		},
		{
			name: "When maxUnavailable is set to 10 percent, it should return 1",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Management: hyperv1.NodePoolManagement{
						InPlace: &hyperv1.InPlaceUpgrade{
							MaxUnavailable: &strPointer10,
						},
					},
					Replicas: ptr.To[int32](4),
				},
			},
			expect: 1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			maxUnavailable, err := getInPlaceMaxUnavailable(tc.nodePool)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(maxUnavailable).To(Equal(tc.expect))
		})
	}
}

func TestTaintsToJSON(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name     string
		taints   []hyperv1.Taint
		expected string
	}{
		{
			name:     "When taints are empty, it should return an empty JSON array",
			taints:   []hyperv1.Taint{},
			expected: "[]",
		},
		{
			name: "When multiple taints are provided, it should return valid JSON with all taints",
			taints: []hyperv1.Taint{
				{
					Key:    "foo",
					Value:  "bar",
					Effect: "any",
				},
				{
					Key:    "foo2",
					Value:  "bar2",
					Effect: "any",
				},
			},
			expected: `[{"key":"foo","value":"bar","effect":"any"},{"key":"foo2","value":"bar2","effect":"any"}]`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			taints, err := taintsToJSON(tc.taints)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(taints).To(BeEquivalentTo(tc.expected))

			// validate decoding.
			var coreTaints []corev1.Taint
			err = json.Unmarshal([]byte(taints), &coreTaints)
			g.Expect(err).ToNot(HaveOccurred())
			node := &corev1.Node{}
			node.Spec.Taints = append(node.Spec.Taints, coreTaints...)
			g.Expect(node.Spec.Taints).To(ContainElements(coreTaints))
		})
	}
}

func TestReconcileMachineHealthCheck(t *testing.T) {
	t.Parallel()
	hostedcluster := func(opts ...func(client.Object)) *hyperv1.HostedCluster {
		hc := &hyperv1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "cluster"}}
		for _, o := range opts {
			o(hc)
		}
		return hc
	}

	nodepool := func(opts ...func(client.Object)) *hyperv1.NodePool {
		np := &hyperv1.NodePool{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "nodepool"}}
		np.Spec.ClusterName = "cluster"
		for _, o := range opts {
			o(np)
		}
		return np
	}

	defaultMaxUnhealthy := intstr.Parse("2")
	healthcheck := func(opts ...func(*capiv1.MachineHealthCheck)) *capiv1.MachineHealthCheck {
		mhc := &capiv1.MachineHealthCheck{ObjectMeta: metav1.ObjectMeta{Namespace: "ns-cluster", Name: "nodepool"}}
		resName := generateName("cluster", "cluster", "nodepool")
		timeoutSeconds := int32(480)
		nodeStartupTimeoutSeconds := int32(1200)
		mhc.Spec = capiv1.MachineHealthCheckSpec{
			ClusterName: "cluster",
			Selector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					resName: resName,
				},
			},
			Checks: capiv1.MachineHealthCheckChecks{
				UnhealthyNodeConditions: []capiv1.UnhealthyNodeCondition{
					{
						Type:           corev1.NodeReady,
						Status:         corev1.ConditionFalse,
						TimeoutSeconds: &timeoutSeconds,
					},
					{
						Type:           corev1.NodeReady,
						Status:         corev1.ConditionUnknown,
						TimeoutSeconds: &timeoutSeconds,
					},
				},
				NodeStartupTimeoutSeconds: &nodeStartupTimeoutSeconds,
			},
			Remediation: capiv1.MachineHealthCheckRemediation{
				TriggerIf: capiv1.MachineHealthCheckRemediationTriggerIf{
					UnhealthyLessThanOrEqualTo: &defaultMaxUnhealthy,
				},
			},
		}
		for _, o := range opts {
			o(mhc)
		}
		return mhc
	}

	withTimeoutOverride := func(value string) func(client.Object) {
		return func(o client.Object) {
			a := o.GetAnnotations()
			if a == nil {
				a = map[string]string{}
			}
			a[hyperv1.MachineHealthCheckTimeoutAnnotation] = value
			o.SetAnnotations(a)
		}
	}

	withMaxUnhealthyOverride := func(value string) func(client.Object) {
		return func(o client.Object) {
			a := o.GetAnnotations()
			if a == nil {
				a = map[string]string{}
			}
			a[hyperv1.MachineHealthCheckMaxUnhealthyAnnotation] = value
			o.SetAnnotations(a)
		}
	}
	withTimeout := func(d time.Duration) func(*capiv1.MachineHealthCheck) {
		return func(mhc *capiv1.MachineHealthCheck) {
			s := int32(d.Seconds())
			for i := range mhc.Spec.Checks.UnhealthyNodeConditions {
				mhc.Spec.Checks.UnhealthyNodeConditions[i].TimeoutSeconds = &s
			}
		}
	}
	withNodeStartupTimeoutOverride := func(value string) func(client.Object) {
		return func(o client.Object) {
			a := o.GetAnnotations()
			if a == nil {
				a = map[string]string{}
			}
			a[hyperv1.MachineHealthCheckNodeStartupTimeoutAnnotation] = value
			o.SetAnnotations(a)
		}
	}
	withNodeStartupTimeout := func(d time.Duration) func(*capiv1.MachineHealthCheck) {
		return func(mhc *capiv1.MachineHealthCheck) {
			s := int32(d.Seconds())
			mhc.Spec.Checks.NodeStartupTimeoutSeconds = &s
		}
	}

	tests := []struct {
		name     string
		hc       *hyperv1.HostedCluster
		np       *hyperv1.NodePool
		expected *capiv1.MachineHealthCheck
	}{
		{
			name:     "When defaults are used, it should create MHC with default values",
			hc:       hostedcluster(),
			np:       nodepool(),
			expected: healthcheck(),
		},
		{
			name:     "When timeout override is set in HostedCluster, it should use override value",
			hc:       hostedcluster(withTimeoutOverride("10m")),
			np:       nodepool(),
			expected: healthcheck(withTimeout(10 * time.Minute)),
		},
		{
			name:     "When timeout override is set in NodePool, it should use override value",
			hc:       hostedcluster(),
			np:       nodepool(withTimeoutOverride("40m")),
			expected: healthcheck(withTimeout(40 * time.Minute)),
		},
		{
			name:     "When timeout override is set in both, it should use NodePool value",
			hc:       hostedcluster(withTimeoutOverride("10m")),
			np:       nodepool(withTimeoutOverride("40m")),
			expected: healthcheck(withTimeout(40 * time.Minute)),
		},
		{
			name:     "When timeout override is invalid, it should retain default",
			hc:       hostedcluster(withTimeoutOverride("foo")),
			np:       nodepool(),
			expected: healthcheck(),
		},
		{
			name:     "When node startup timeout override is set in HostedCluster, it should use override value",
			hc:       hostedcluster(withNodeStartupTimeoutOverride("10m")),
			np:       nodepool(),
			expected: healthcheck(withNodeStartupTimeout(10 * time.Minute)),
		},
		{
			name:     "When node startup timeout override is set in NodePool, it should use override value",
			hc:       hostedcluster(),
			np:       nodepool(withNodeStartupTimeoutOverride("40m")),
			expected: healthcheck(withNodeStartupTimeout(40 * time.Minute)),
		},
		{
			name:     "When node startup timeout override is set in both, it should use NodePool value",
			hc:       hostedcluster(withNodeStartupTimeoutOverride("10m")),
			np:       nodepool(withNodeStartupTimeoutOverride("40m")),
			expected: healthcheck(withNodeStartupTimeout(40 * time.Minute)),
		},
		{
			name:     "When node startup timeout override is invalid, it should retain default",
			hc:       hostedcluster(withNodeStartupTimeoutOverride("foo")),
			np:       nodepool(),
			expected: healthcheck(),
		},
		{
			name:     "When maxunhealthy override value is invalid, it should preserve default",
			hc:       hostedcluster(),
			np:       nodepool(withMaxUnhealthyOverride("foo")),
			expected: healthcheck(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			capi := &CAPI{
				Token: &Token{
					ConfigGenerator: &ConfigGenerator{
						hostedCluster: tt.hc,
						nodePool:      tt.np,
					},
				},
				capiClusterName: "cluster",
			}
			mhc := &capiv1.MachineHealthCheck{}
			err := capi.reconcileMachineHealthCheck(t.Context(), mhc)
			g.Expect(err).To(Not(HaveOccurred()))
			g.Expect(mhc.Spec).To(testutil.MatchExpected(tt.expected.Spec))
		})
	}
}

func TestCAPIReconcile(t *testing.T) {
	t.Parallel()
	maxUnavailable := intstr.FromInt(0)
	maxSurge := intstr.FromInt(1)
	// This is the generated name by machineTemplateBuilders.
	// So reconciliation doesn't create a new AWSMachineTemplate but reconcile this one.
	awsMachineTemplateName := "test-nodepool-28d5cf5a"
	capiClusterName := "infra-id"

	tests := []struct {
		name          string
		nodePool      *hyperv1.NodePool
		hostedCluster *hyperv1.HostedCluster
		machineSet    *capiv1.MachineSet
		templates     []client.Object
		// Different userdata name is what triggers a machineDeployment rollout.
		// Set this to true to validate expectations that should happen when no rollout is happening.
		sameUserData  bool
		expectedError bool
	}{
		{
			name: "When a new userdata secret is generated, it should reconcile successfully",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-nodepool",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.NodePoolSpec{
					ClusterName: "test-cluster",
					Management: hyperv1.NodePoolManagement{
						UpgradeType: hyperv1.UpgradeTypeReplace,
						Replace: &hyperv1.ReplaceUpgrade{
							Strategy: hyperv1.UpgradeStrategyRollingUpdate,
							RollingUpdate: &hyperv1.RollingUpdate{
								MaxUnavailable: &maxUnavailable,
								MaxSurge:       &maxSurge,
							},
						},
						AutoRepair: false,
					},
					Replicas: ptr.To[int32](3),
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSNodePoolPlatform{
							// Set an ami to avoid stub the defaultAMI func.
							AMI: "an-ami",
						},
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-namespace"},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							Region:                      "",
							CloudProviderConfig:         &hyperv1.AWSCloudProviderConfig{},
							ServiceEndpoints:            []hyperv1.AWSServiceEndpoint{},
							RolesRef:                    hyperv1.AWSRolesRef{},
							ResourceTags:                []hyperv1.AWSClusterResourceTag{},
							EndpointAccess:              "",
							AdditionalAllowedPrincipals: []string{},
							MultiArch:                   false,
						},
					},
				},
			},
			machineSet: &capiv1.MachineSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-machineset",
					Namespace: "test-namespace-test-cluster",
					Annotations: map[string]string{
						nodePoolAnnotation: "test-namespace/test-nodepool",
					},
				},
				Spec: capiv1.MachineSetSpec{
					Template: capiv1.MachineTemplateSpec{
						Spec: capiv1.MachineSpec{
							InfrastructureRef: capiv1.ContractVersionedObjectReference{
								Kind:     "AWSMachineTemplate",
								APIGroup: "infrastructure.cluster.x-k8s.io",
								// This is the generated name by machineTemplateBuilders.
								// So reconciliation doesn't create a new AWSMachineTemplate but reconcile this one.
								Name: awsMachineTemplateName,
							},
						},
					},
				},
			},
			templates: []client.Object{
				// Do not match MachineSet infraRef. It will be cleaned up.
				&capiaws.AWSMachineTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "does-not-match-infra-ref-name",
						Namespace: "test-namespace-test-cluster",
						Annotations: map[string]string{
							nodePoolAnnotation: "test-namespace/test-nodepool",
						},
					},
				},
				// Match NodePool and infraRef, reconciliation should keep it.
				&capiaws.AWSMachineTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Name:      awsMachineTemplateName,
						Namespace: "test-namespace-test-cluster",
						Annotations: map[string]string{
							nodePoolAnnotation: "test-namespace/test-nodepool",
						},
					},
				},
			},
			expectedError: false,
		},
		{
			name:         "When NO userdata secret is generated, it should include rollout complete annotations reconcile successfully",
			sameUserData: true,
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-nodepool",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.NodePoolSpec{
					ClusterName: "test-cluster",
					Management: hyperv1.NodePoolManagement{
						UpgradeType: hyperv1.UpgradeTypeReplace,
						Replace: &hyperv1.ReplaceUpgrade{
							Strategy: hyperv1.UpgradeStrategyRollingUpdate,
							RollingUpdate: &hyperv1.RollingUpdate{
								MaxUnavailable: &maxUnavailable,
								MaxSurge:       &maxSurge,
							},
						},
						AutoRepair: false,
					},
					Replicas: ptr.To[int32](3),
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSNodePoolPlatform{
							// Set an ami to avoid stub the defaultAMI func.
							AMI: "an-ami",
						},
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-namespace"},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							Region:                      "",
							CloudProviderConfig:         &hyperv1.AWSCloudProviderConfig{},
							ServiceEndpoints:            []hyperv1.AWSServiceEndpoint{},
							RolesRef:                    hyperv1.AWSRolesRef{},
							ResourceTags:                []hyperv1.AWSClusterResourceTag{},
							EndpointAccess:              "",
							AdditionalAllowedPrincipals: []string{},
							MultiArch:                   false,
						},
					},
				},
			},
			machineSet: &capiv1.MachineSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-machineset",
					Namespace: "test-namespace-test-cluster",
					Labels:    map[string]string{capiv1.MachineDeploymentNameLabel: "test-nodepool"},
					Annotations: map[string]string{
						nodePoolAnnotation: "test-namespace/test-nodepool",
					},
				},
				Spec: capiv1.MachineSetSpec{
					Template: capiv1.MachineTemplateSpec{
						Spec: capiv1.MachineSpec{
							InfrastructureRef: capiv1.ContractVersionedObjectReference{
								Kind:     "AWSMachineTemplate",
								APIGroup: "infrastructure.cluster.x-k8s.io",
								// This is the generated name by machineTemplateBuilders.
								// So reconciliation doesn't create a new AWSMachineTemplate but reconcile this one.
								Name: awsMachineTemplateName,
							},
						},
					},
				},
				// The MachineSet is fully rolled out, so the rollout is reported complete
				// once the MachineDeployment counters agree (see sameUserData below).
				Status: capiv1.MachineSetStatus{
					Replicas:          ptr.To[int32](3),
					AvailableReplicas: ptr.To[int32](3),
				},
			},
			templates: []client.Object{
				// Do not match MachineSet infraRef. It will be cleaned up.
				&capiaws.AWSMachineTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "does-not-match-infra-ref-name",
						Namespace: "test-namespace-test-cluster",
						Annotations: map[string]string{
							nodePoolAnnotation: "test-namespace/test-nodepool",
						},
					},
				},
				// Match NodePool and infraRef, reconciliation should keep it.
				&capiaws.AWSMachineTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Name:      awsMachineTemplateName,
						Namespace: "test-namespace-test-cluster",
						Annotations: map[string]string{
							nodePoolAnnotation: "test-namespace/test-nodepool",
						},
					},
				},
			},
			expectedError: false,
		},
		{
			name: "When auto repair and autoscaling are enabled, it should reconcile MHCs and autoscaler labels",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-nodepool",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.NodePoolSpec{
					ClusterName: "test-cluster",
					Management: hyperv1.NodePoolManagement{
						UpgradeType: hyperv1.UpgradeTypeReplace,
						Replace: &hyperv1.ReplaceUpgrade{
							Strategy: hyperv1.UpgradeStrategyRollingUpdate,
							RollingUpdate: &hyperv1.RollingUpdate{
								MaxUnavailable: &maxUnavailable,
								MaxSurge:       &maxSurge,
							},
						},
						AutoRepair: true,
					},
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](3),
						Max: 10,
					},
					Replicas: ptr.To[int32](3),
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSNodePoolPlatform{
							// Set an ami to avoid stub the defaultAMI func.
							AMI: "an-ami",
						},
					},
				},
				Status: hyperv1.NodePoolStatus{
					Conditions: []hyperv1.NodePoolCondition{
						{
							Type:   hyperv1.NodePoolReachedIgnitionEndpoint,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-namespace"},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							Region:                      "",
							CloudProviderConfig:         &hyperv1.AWSCloudProviderConfig{},
							ServiceEndpoints:            []hyperv1.AWSServiceEndpoint{},
							RolesRef:                    hyperv1.AWSRolesRef{},
							ResourceTags:                []hyperv1.AWSClusterResourceTag{},
							EndpointAccess:              "",
							AdditionalAllowedPrincipals: []string{},
							MultiArch:                   false,
						},
					},
				},
			},
			machineSet: &capiv1.MachineSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-machineset",
					Namespace: "test-namespace-test-cluster",
					Annotations: map[string]string{
						nodePoolAnnotation: "test-namespace/test-nodepool",
					},
				},
				Spec: capiv1.MachineSetSpec{
					Template: capiv1.MachineTemplateSpec{
						Spec: capiv1.MachineSpec{
							InfrastructureRef: capiv1.ContractVersionedObjectReference{
								Kind:     "AWSMachineTemplate",
								APIGroup: "infrastructure.cluster.x-k8s.io",
								// This is the generated name by machineTemplateBuilders.
								// So reconciliation doesn't create a new AWSMachineTemplate but reconcile this one.
								Name: awsMachineTemplateName,
							},
						},
					},
				},
			},
			templates: []client.Object{
				// Do not match MachineSet infraRef. It will be cleaned up.
				&capiaws.AWSMachineTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "does-not-match-infra-ref-name",
						Namespace: "test-namespace-test-cluster",
						Annotations: map[string]string{
							nodePoolAnnotation: "test-namespace/test-nodepool",
						},
					},
				},
				// Match NodePool and infraRef, reconciliation should keep it.
				&capiaws.AWSMachineTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Name:      awsMachineTemplateName,
						Namespace: "test-namespace-test-cluster",
						Annotations: map[string]string{
							nodePoolAnnotation: "test-namespace/test-nodepool",
						},
					},
				},
			},
			expectedError: false,
		},
		// {
		// 	name: "error during machine template cleanup",
		// 	nodePool: &hyperv1.NodePool{
		// 		ObjectMeta: metav1.ObjectMeta{
		// 			Name:      "test-nodepool",
		// 			Namespace: "test-namespace",
		// 		},
		// 	},
		// 	hostedCluster: &hyperv1.HostedCluster{
		// 		ObjectMeta: metav1.ObjectMeta{
		// 			Name:      "test-cluster",
		// 			Namespace: "test-namespace",
		// 		},
		// 	},
		// 	expectedError: true,
		// 	templates:     []client.Object{},
		// },
		{
			name: "When spot is enabled, it should create spot MHC and add interruptible label",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-nodepool",
					Namespace: "test-namespace",
					Annotations: map[string]string{
						AnnotationEnableSpot: "true",
					},
				},
				Spec: hyperv1.NodePoolSpec{
					ClusterName: "test-cluster",
					Management: hyperv1.NodePoolManagement{
						UpgradeType: hyperv1.UpgradeTypeReplace,
						Replace: &hyperv1.ReplaceUpgrade{
							Strategy: hyperv1.UpgradeStrategyRollingUpdate,
							RollingUpdate: &hyperv1.RollingUpdate{
								MaxUnavailable: &maxUnavailable,
								MaxSurge:       &maxSurge,
							},
						},
						AutoRepair: false,
					},
					Replicas: ptr.To[int32](3),
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSNodePoolPlatform{
							AMI: "an-ami",
						},
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-namespace"},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							Region:                      "",
							CloudProviderConfig:         &hyperv1.AWSCloudProviderConfig{},
							ServiceEndpoints:            []hyperv1.AWSServiceEndpoint{},
							RolesRef:                    hyperv1.AWSRolesRef{},
							ResourceTags:                []hyperv1.AWSClusterResourceTag{},
							EndpointAccess:              "",
							AdditionalAllowedPrincipals: []string{},
							MultiArch:                   false,
						},
					},
				},
			},
			machineSet: &capiv1.MachineSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-machineset",
					Namespace: "test-namespace-test-cluster",
					Annotations: map[string]string{
						nodePoolAnnotation: "test-namespace/test-nodepool",
					},
				},
				Spec: capiv1.MachineSetSpec{
					Template: capiv1.MachineTemplateSpec{
						Spec: capiv1.MachineSpec{
							InfrastructureRef: capiv1.ContractVersionedObjectReference{
								Kind:     "AWSMachineTemplate",
								APIGroup: "infrastructure.cluster.x-k8s.io",
								Name:     awsMachineTemplateName,
							},
						},
					},
				},
			},
			templates: []client.Object{
				// Do not match MachineSet infraRef. It will be cleaned up.
				&capiaws.AWSMachineTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "does-not-match-infra-ref-name",
						Namespace: "test-namespace-test-cluster",
						Annotations: map[string]string{
							nodePoolAnnotation: "test-namespace/test-nodepool",
						},
					},
				},
				// Match NodePool and infraRef, reconciliation should keep it.
				&capiaws.AWSMachineTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Name:      awsMachineTemplateName,
						Namespace: "test-namespace-test-cluster",
						Annotations: map[string]string{
							nodePoolAnnotation: "test-namespace/test-nodepool",
						},
					},
				},
			},
			expectedError: false,
		},
		{
			name: "When NodeDrainTimeout and NodeVolumeDetachTimeout are set, it should propagate them to MachineDeployment",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-nodepool",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.NodePoolSpec{
					ClusterName: "test-cluster",
					Management: hyperv1.NodePoolManagement{
						UpgradeType: hyperv1.UpgradeTypeReplace,
						Replace: &hyperv1.ReplaceUpgrade{
							Strategy: hyperv1.UpgradeStrategyRollingUpdate,
							RollingUpdate: &hyperv1.RollingUpdate{
								MaxUnavailable: &maxUnavailable,
								MaxSurge:       &maxSurge,
							},
						},
						AutoRepair: false,
					},
					Replicas:                ptr.To[int32](3),
					NodeDrainTimeout:        &metav1.Duration{Duration: 10 * time.Minute},
					NodeVolumeDetachTimeout: &metav1.Duration{Duration: 5 * time.Minute},
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSNodePoolPlatform{
							AMI: "an-ami",
						},
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-namespace"},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							Region:                      "",
							CloudProviderConfig:         &hyperv1.AWSCloudProviderConfig{},
							ServiceEndpoints:            []hyperv1.AWSServiceEndpoint{},
							RolesRef:                    hyperv1.AWSRolesRef{},
							ResourceTags:                []hyperv1.AWSClusterResourceTag{},
							EndpointAccess:              "",
							AdditionalAllowedPrincipals: []string{},
							MultiArch:                   false,
						},
					},
				},
			},
			machineSet: &capiv1.MachineSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-machineset",
					Namespace: "test-namespace-test-cluster",
					Annotations: map[string]string{
						nodePoolAnnotation: "test-namespace/test-nodepool",
					},
				},
				Spec: capiv1.MachineSetSpec{
					Template: capiv1.MachineTemplateSpec{
						Spec: capiv1.MachineSpec{
							InfrastructureRef: capiv1.ContractVersionedObjectReference{
								Kind:     "AWSMachineTemplate",
								APIGroup: "infrastructure.cluster.x-k8s.io",
								Name:     awsMachineTemplateName,
							},
						},
					},
				},
			},
			templates: []client.Object{
				&capiaws.AWSMachineTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "does-not-match-infra-ref-name",
						Namespace: "test-namespace-test-cluster",
						Annotations: map[string]string{
							nodePoolAnnotation: "test-namespace/test-nodepool",
						},
					},
				},
				&capiaws.AWSMachineTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Name:      awsMachineTemplateName,
						Namespace: "test-namespace-test-cluster",
						Annotations: map[string]string{
							nodePoolAnnotation: "test-namespace/test-nodepool",
						},
					},
				},
			},
			expectedError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			c := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				// WithObjectTracker()
				// WithInterceptorFuncs()
				WithObjects(tt.nodePool, tt.machineSet).
				WithObjects(tt.templates...).
				Build()

			controlpaneNamespace := manifests.HostedControlPlaneNamespace(tt.hostedCluster.Namespace, tt.hostedCluster.Name)
			capi := &CAPI{
				Token: &Token{
					ConfigGenerator: &ConfigGenerator{
						Client:                c,
						hostedCluster:         tt.hostedCluster,
						nodePool:              tt.nodePool,
						controlplaneNamespace: controlpaneNamespace,
						rolloutConfig: &rolloutConfig{
							releaseImage: &releaseinfo.ReleaseImage{
								ImageStream: &imageapi.ImageStream{
									ObjectMeta: metav1.ObjectMeta{
										Name: "target-version",
									},
								},
							},
						},
					},
					cpoCapabilities:        &CPOCapabilities{},
					CreateOrUpdateProvider: upsert.New(false),
				},
				capiClusterName: capiClusterName,
				ApplyProvider:   upsert.NewApplyProvider(false),
			}

			// Make sure the templates are populates in the control plane namespace
			templateList := &capiaws.AWSMachineTemplateList{}
			err := capi.Client.List(t.Context(), templateList, client.InNamespace(controlpaneNamespace))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(templateList.Items).To(HaveLen(2))

			err = capi.Reconcile(t.Context())
			if tt.expectedError {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).NotTo(HaveOccurred())

				// Check that old machine templates are deleted.
				templateList := &capiaws.AWSMachineTemplateList{}
				err := capi.Client.List(t.Context(), templateList, client.InNamespace(controlpaneNamespace))
				g.Expect(err).NotTo(HaveOccurred())
				// Expect templates which does not match the ref to be deleted.
				g.Expect(templateList.Items).To(HaveLen(1))
				g.Expect(templateList.Items[0].GetName()).To(Equal(awsMachineTemplateName))

				// Check MachineDeployment.
				md := &capiv1.MachineDeployment{}
				err = capi.Client.Get(t.Context(), client.ObjectKey{Namespace: controlpaneNamespace, Name: "test-nodepool"}, md)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(md.Spec.Replicas).To(Equal(ptr.To[int32](3)))
				g.Expect(md.Spec.Template.Spec.InfrastructureRef.Name).To(Equal(awsMachineTemplateName))
				// Check MachineDeployment annotations
				g.Expect(md.Annotations).To(HaveKeyWithValue(nodePoolAnnotation, "test-namespace/test-nodepool"))

				// Check MachineDeployment spec.
				g.Expect(md.Spec.Rollout.Strategy.Type).To(Equal(capiv1.MachineDeploymentRolloutStrategyType("RollingUpdate")))
				g.Expect(md.Spec.Rollout.Strategy.RollingUpdate.MaxUnavailable.IntValue()).To(Equal(0))
				g.Expect(md.Spec.Rollout.Strategy.RollingUpdate.MaxSurge.IntValue()).To(Equal(1))

				// Check MachineDeployment labels.
				g.Expect(md.Labels).To(HaveKeyWithValue(capiv1.ClusterNameLabel, capiClusterName))

				// Check MachineDeployment template labels.
				g.Expect(md.Spec.Template.Labels).To(HaveKeyWithValue(capiv1.ClusterNameLabel, capiClusterName))

				// Check MachineDeployment annotations labels.
				g.Expect(md.Spec.Template.Annotations).To(HaveKeyWithValue(nodePoolAnnotation, "test-namespace/test-nodepool"))

				// Check MachineDeployment template spec
				g.Expect(md.Spec.Template.Spec.ClusterName).To(Equal(capiClusterName))
				g.Expect(md.Spec.Template.Spec.InfrastructureRef.APIGroup).To(Equal("infrastructure.cluster.x-k8s.io"))
				g.Expect(md.Spec.Template.Spec.InfrastructureRef.Kind).To(Equal("AWSMachineTemplate"))
				g.Expect(md.Spec.Template.Spec.InfrastructureRef.Name).To(Equal(awsMachineTemplateName))

				g.Expect(md.Spec.Template.Spec.Version).To(Equal("target-version"))
				g.Expect(md.Spec.Template.Spec.Deletion.NodeDrainTimeoutSeconds).To(Equal(durationToSeconds(tt.nodePool.Spec.NodeDrainTimeout)))
				g.Expect(md.Spec.Template.Spec.Deletion.NodeVolumeDetachTimeoutSeconds).To(Equal(durationToSeconds(tt.nodePool.Spec.NodeVolumeDetachTimeout)))

				// Check Bootstrap DataSecretName.
				g.Expect(md.Spec.Template.Spec.Bootstrap.DataSecretName).NotTo(BeNil())
				g.Expect(*md.Spec.Template.Spec.Bootstrap.DataSecretName).To(Equal("user-data-test-nodepool-ac51f7c1"))
				g.Expect(*md.Spec.Template.Spec.Bootstrap.DataSecretName).To(Equal(capi.UserDataSecret().GetName()))

				// Check autoscaling annotations.
				if tt.nodePool.Spec.AutoScaling != nil {
					g.Expect(md.Annotations).To(HaveKeyWithValue(autoscalerMaxAnnotation, fmt.Sprintf("%d", tt.nodePool.Spec.AutoScaling.Max)))
					g.Expect(md.Annotations).To(HaveKeyWithValue(autoscalerMinAnnotation, fmt.Sprintf("%d", *tt.nodePool.Spec.AutoScaling.Min)))
				} else {
					g.Expect(md.Annotations).To(HaveKeyWithValue(autoscalerMaxAnnotation, "0"))
					g.Expect(md.Annotations).To(HaveKeyWithValue(autoscalerMinAnnotation, "0"))
				}

				// Check MachineHealthCheck
				if tt.nodePool.Spec.Management.AutoRepair {
					mhc := &capiv1.MachineHealthCheck{}
					err = capi.Client.Get(t.Context(), client.ObjectKey{Namespace: controlpaneNamespace, Name: tt.nodePool.GetName()}, mhc)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(mhc.Spec.ClusterName).To(Equal(capiClusterName))
				} else {
					mhc := &capiv1.MachineHealthCheck{}
					err = capi.Client.Get(t.Context(), client.ObjectKey{Namespace: "test-cp-namespace", Name: tt.nodePool.GetName()}, mhc)
					g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
				}

				// Check spot MHC and interruptible label
				if isSpotEnabled(tt.nodePool) {
					// Spot MHC should exist
					spotMHC := &capiv1.MachineHealthCheck{}
					err = capi.Client.Get(t.Context(), client.ObjectKey{Namespace: controlpaneNamespace, Name: tt.nodePool.GetName() + "-spot"}, spotMHC)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(spotMHC.Spec.Selector.MatchLabels).To(HaveKeyWithValue(interruptibleInstanceLabel, ""))

					// MachineDeployment template should have interruptible label
					g.Expect(md.Spec.Template.Labels).To(HaveKeyWithValue(interruptibleInstanceLabel, ""))
				} else {
					// Spot MHC should not exist
					spotMHC := &capiv1.MachineHealthCheck{}
					err = capi.Client.Get(t.Context(), client.ObjectKey{Namespace: controlpaneNamespace, Name: tt.nodePool.GetName() + "-spot"}, spotMHC)
					g.Expect(apierrors.IsNotFound(err)).To(BeTrue())

					// MachineDeployment template should not have interruptible label
					g.Expect(md.Spec.Template.Labels).ToNot(HaveKey(interruptibleInstanceLabel))
				}

				if tt.sameUserData {
					// Get the MachineDeployment.
					md := &capiv1.MachineDeployment{}
					err = capi.Client.Get(t.Context(), client.ObjectKey{Namespace: controlpaneNamespace, Name: tt.nodePool.GetName()}, md)
					g.Expect(err).NotTo(HaveOccurred())

					// Update MachineDeployment status to indicate rollout is complete.
					md.Status.Replicas = tt.nodePool.Spec.Replicas
					md.Status.ReadyReplicas = tt.nodePool.Spec.Replicas
					md.Status.AvailableReplicas = tt.nodePool.Spec.Replicas
					md.Status.UpToDateReplicas = tt.nodePool.Spec.Replicas
					md.Status.ObservedGeneration = md.Generation
					err = capi.Client.Update(t.Context(), md)
					g.Expect(err).NotTo(HaveOccurred())

					md = &capiv1.MachineDeployment{}
					err = capi.Client.Get(t.Context(), client.ObjectKey{Namespace: controlpaneNamespace, Name: tt.nodePool.GetName()}, md)
					g.Expect(err).NotTo(HaveOccurred())

					// Re-run reconcile.
					err = capi.Reconcile(t.Context())
					g.Expect(err).NotTo(HaveOccurred())

					// Check for the expected annotations.
					// TODO(alberto): reconcileMachineDeployment mutate the NodePool with this annotations and status.version.
					// We should decouple that logic from that func into the core nodepool controller.
					// This is kept like this for now to contain the scope of the refactor and avoid backward compatibility issues.
					g.Expect(tt.nodePool.Annotations).To(HaveKeyWithValue(nodePoolAnnotationPlatformMachineTemplate, awsMachineTemplateName))
					g.Expect(tt.nodePool.Annotations).To(HaveKeyWithValue(nodePoolAnnotationCurrentConfig, Not(BeEmpty())))
					g.Expect(tt.nodePool.Annotations).To(HaveKeyWithValue(nodePoolAnnotationCurrentConfig, capi.HashWithoutVersion()))
					g.Expect(tt.nodePool.Status.Version).To(Equal(capi.Version()))
				} else {
					g.Expect(tt.nodePool.Annotations).ToNot(HaveKey(nodePoolAnnotationPlatformMachineTemplate))
					g.Expect(tt.nodePool.Annotations).ToNot(HaveKey(nodePoolAnnotationCurrentConfig))
					g.Expect(tt.nodePool.Status.Version).To(BeEmpty())
				}
			}
		})
	}
}

// TestCAPIReconcile_machineset is specific for UpgradeTypeInPlace.
func TestCAPIReconcile_machineset(t *testing.T) {
	t.Parallel()
	awsMachineTemplateName := "test-nodepool-28d5cf5a"
	capiClusterName := "infra-id"

	tests := []struct {
		name     string
		nodePool *hyperv1.NodePool
	}{
		{
			name: "When NodeDrainTimeout and NodeVolumeDetachTimeout are set, it should propagate them to MachineSet",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-nodepool",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.NodePoolSpec{
					ClusterName: "test-cluster",
					Management: hyperv1.NodePoolManagement{
						UpgradeType: hyperv1.UpgradeTypeInPlace,
						InPlace:     &hyperv1.InPlaceUpgrade{},
					},
					Replicas:                ptr.To[int32](3),
					NodeDrainTimeout:        &metav1.Duration{Duration: 10 * time.Minute},
					NodeVolumeDetachTimeout: &metav1.Duration{Duration: 5 * time.Minute},
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSNodePoolPlatform{
							AMI: "an-ami",
						},
					},
				},
			},
		},
		{
			name: "When NodeDrainTimeout and NodeVolumeDetachTimeout are nil, it should propagate them as nil to MachineSet",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-nodepool",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.NodePoolSpec{
					ClusterName: "test-cluster",
					Management: hyperv1.NodePoolManagement{
						UpgradeType: hyperv1.UpgradeTypeInPlace,
						InPlace:     &hyperv1.InPlaceUpgrade{},
					},
					Replicas: ptr.To[int32](3),
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSNodePoolPlatform{
							AMI: "an-ami",
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hostedCluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-namespace"},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							Region:                      "",
							CloudProviderConfig:         &hyperv1.AWSCloudProviderConfig{},
							ServiceEndpoints:            []hyperv1.AWSServiceEndpoint{},
							RolesRef:                    hyperv1.AWSRolesRef{},
							ResourceTags:                []hyperv1.AWSClusterResourceTag{},
							EndpointAccess:              "",
							AdditionalAllowedPrincipals: []string{},
							MultiArch:                   false,
						},
					},
				},
			}

			existingMachineSet := &capiv1.MachineSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      tt.nodePool.GetName(),
					Namespace: "test-namespace-test-cluster",
					Annotations: map[string]string{
						nodePoolAnnotation: "test-namespace/test-nodepool",
					},
				},
				Spec: capiv1.MachineSetSpec{
					Template: capiv1.MachineTemplateSpec{
						Spec: capiv1.MachineSpec{
							InfrastructureRef: capiv1.ContractVersionedObjectReference{
								Kind:     "AWSMachineTemplate",
								APIGroup: "infrastructure.cluster.x-k8s.io",
								Name:     awsMachineTemplateName,
							},
						},
					},
				},
			}

			templates := []client.Object{
				&capiaws.AWSMachineTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Name:      awsMachineTemplateName,
						Namespace: "test-namespace-test-cluster",
						Annotations: map[string]string{
							nodePoolAnnotation: "test-namespace/test-nodepool",
						},
					},
				},
			}

			c := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(tt.nodePool, existingMachineSet).
				WithObjects(templates...).
				Build()

			controlplaneNamespace := manifests.HostedControlPlaneNamespace(hostedCluster.Namespace, hostedCluster.Name)
			capi := &CAPI{
				Token: &Token{
					ConfigGenerator: &ConfigGenerator{
						Client:                c,
						hostedCluster:         hostedCluster,
						nodePool:              tt.nodePool,
						controlplaneNamespace: controlplaneNamespace,
						rolloutConfig: &rolloutConfig{
							releaseImage: &releaseinfo.ReleaseImage{
								ImageStream: &imageapi.ImageStream{
									ObjectMeta: metav1.ObjectMeta{
										Name: "target-version",
									},
								},
							},
						},
					},
					cpoCapabilities:        &CPOCapabilities{},
					CreateOrUpdateProvider: upsert.New(false),
				},
				capiClusterName: capiClusterName,
				ApplyProvider:   upsert.NewApplyProvider(false),
			}

			err := capi.Reconcile(t.Context())
			g.Expect(err).NotTo(HaveOccurred())

			ms := &capiv1.MachineSet{}
			err = capi.Client.Get(t.Context(), client.ObjectKey{Namespace: controlplaneNamespace, Name: tt.nodePool.GetName()}, ms)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(ms.Spec.Template.Spec.Deletion.NodeDrainTimeoutSeconds).To(Equal(durationToSeconds(tt.nodePool.Spec.NodeDrainTimeout)))
			g.Expect(ms.Spec.Template.Spec.Deletion.NodeVolumeDetachTimeoutSeconds).To(Equal(durationToSeconds(tt.nodePool.Spec.NodeVolumeDetachTimeout)))
		})
	}
}

func TestGlobalPSManagedLabelOnMachines(t *testing.T) {
	t.Parallel()
	maxUnavailable := intstr.FromInt(0)
	maxSurge := intstr.FromInt(1)
	awsMachineTemplateName := "test-nodepool-29e4de4b"
	capiClusterName := "infra-id"
	controlPlaneNamespace := "test-namespace-test-cluster"

	tests := []struct {
		name          string
		nodePool      *hyperv1.NodePool
		hostedCluster *hyperv1.HostedCluster
		objects       []client.Object
		reconcile     func(t *testing.T, capi *CAPI) error
		expectLabel   bool
	}{
		{
			name: "When using Replace upgrade strategy on AWS, it should apply globalPS managed label to Machines",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-nodepool",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.NodePoolSpec{
					ClusterName: "test-cluster",
					Management: hyperv1.NodePoolManagement{
						UpgradeType: hyperv1.UpgradeTypeReplace,
						Replace: &hyperv1.ReplaceUpgrade{
							Strategy: hyperv1.UpgradeStrategyRollingUpdate,
							RollingUpdate: &hyperv1.RollingUpdate{
								MaxUnavailable: &maxUnavailable,
								MaxSurge:       &maxSurge,
							},
						},
					},
					Replicas: ptr.To[int32](3),
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSNodePoolPlatform{
							AMI: "an-ami",
						},
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-namespace"},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							Region:                      "",
							CloudProviderConfig:         &hyperv1.AWSCloudProviderConfig{},
							ServiceEndpoints:            []hyperv1.AWSServiceEndpoint{},
							RolesRef:                    hyperv1.AWSRolesRef{},
							ResourceTags:                []hyperv1.AWSClusterResourceTag{},
							EndpointAccess:              "",
							AdditionalAllowedPrincipals: []string{},
							MultiArch:                   false,
						},
					},
				},
			},
			objects: []client.Object{
				&capiv1.MachineSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-machineset",
						Namespace: controlPlaneNamespace,
						Annotations: map[string]string{
							nodePoolAnnotation: "test-namespace/test-nodepool",
						},
					},
					Spec: capiv1.MachineSetSpec{
						Template: capiv1.MachineTemplateSpec{
							Spec: capiv1.MachineSpec{
								InfrastructureRef: capiv1.ContractVersionedObjectReference{
									Kind:     "AWSMachineTemplate",
									APIGroup: "infrastructure.cluster.x-k8s.io",
									Name:     awsMachineTemplateName,
								},
							},
						},
					},
				},
				&capiv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-machine-1",
						Namespace: controlPlaneNamespace,
						Annotations: map[string]string{
							nodePoolAnnotation: "test-namespace/test-nodepool",
						},
					},
				},
				&capiaws.AWSMachineTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Name:      awsMachineTemplateName,
						Namespace: controlPlaneNamespace,
						Annotations: map[string]string{
							nodePoolAnnotation: "test-namespace/test-nodepool",
						},
					},
				},
			},
			expectLabel: true,
		},
		{
			name: "When using Replace upgrade strategy on Azure, it should apply globalPS managed label to Machines",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-nodepool",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.NodePoolSpec{
					ClusterName: "test-cluster",
					Management: hyperv1.NodePoolManagement{
						UpgradeType: hyperv1.UpgradeTypeReplace,
						Replace: &hyperv1.ReplaceUpgrade{
							Strategy: hyperv1.UpgradeStrategyRollingUpdate,
							RollingUpdate: &hyperv1.RollingUpdate{
								MaxUnavailable: &maxUnavailable,
								MaxSurge:       &maxSurge,
							},
						},
					},
					Replicas: ptr.To[int32](3),
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AzurePlatform,
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-namespace"},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
					},
				},
			},
			objects: []client.Object{
				&capiv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-machine-1",
						Namespace: controlPlaneNamespace,
						Annotations: map[string]string{
							nodePoolAnnotation: "test-namespace/test-nodepool",
						},
					},
				},
				&capiv1.MachineDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-nodepool",
						Namespace: controlPlaneNamespace,
					},
				},
			},
			reconcile: func(t *testing.T, capi *CAPI) error {
				md := &capiv1.MachineDeployment{}
				if err := capi.Client.Get(t.Context(), client.ObjectKey{Namespace: controlPlaneNamespace, Name: "test-nodepool"}, md); err != nil {
					return err
				}
				template := &capiazure.AzureMachineTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-azure-template",
						Namespace: controlPlaneNamespace,
					},
				}
				log := ctrl.LoggerFrom(t.Context())
				return capi.reconcileMachineDeployment(t.Context(), log, md, template)
			},
			expectLabel: true,
		},
		{
			name: "When using InPlace upgrade strategy on AWS, it should not apply globalPS managed label to Machines",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-nodepool",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.NodePoolSpec{
					ClusterName: "test-cluster",
					Management: hyperv1.NodePoolManagement{
						UpgradeType: hyperv1.UpgradeTypeInPlace,
					},
					Replicas: ptr.To[int32](3),
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSNodePoolPlatform{
							AMI: "an-ami",
						},
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-namespace"},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							Region:                      "",
							CloudProviderConfig:         &hyperv1.AWSCloudProviderConfig{},
							ServiceEndpoints:            []hyperv1.AWSServiceEndpoint{},
							RolesRef:                    hyperv1.AWSRolesRef{},
							ResourceTags:                []hyperv1.AWSClusterResourceTag{},
							EndpointAccess:              "",
							AdditionalAllowedPrincipals: []string{},
							MultiArch:                   false,
						},
					},
				},
			},
			objects: []client.Object{
				&capiv1.MachineSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-machineset",
						Namespace: controlPlaneNamespace,
						Annotations: map[string]string{
							nodePoolAnnotation: "test-namespace/test-nodepool",
						},
					},
					Spec: capiv1.MachineSetSpec{
						Template: capiv1.MachineTemplateSpec{
							Spec: capiv1.MachineSpec{
								InfrastructureRef: capiv1.ContractVersionedObjectReference{
									Kind:     "AWSMachineTemplate",
									APIGroup: "infrastructure.cluster.x-k8s.io",
									Name:     awsMachineTemplateName,
								},
							},
						},
					},
				},
				&capiv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-machine-1",
						Namespace: controlPlaneNamespace,
						Annotations: map[string]string{
							nodePoolAnnotation: "test-namespace/test-nodepool",
						},
					},
				},
				&capiaws.AWSMachineTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Name:      awsMachineTemplateName,
						Namespace: controlPlaneNamespace,
						Annotations: map[string]string{
							nodePoolAnnotation: "test-namespace/test-nodepool",
						},
					},
				},
			},
		},
		{
			name: "When using Replace upgrade strategy on KubeVirt, it should not apply globalPS managed label to Machines",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-nodepool",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.NodePoolSpec{
					ClusterName: "test-cluster",
					Management: hyperv1.NodePoolManagement{
						UpgradeType: hyperv1.UpgradeTypeReplace,
						Replace: &hyperv1.ReplaceUpgrade{
							Strategy: hyperv1.UpgradeStrategyRollingUpdate,
							RollingUpdate: &hyperv1.RollingUpdate{
								MaxUnavailable: &maxUnavailable,
								MaxSurge:       &maxSurge,
							},
						},
					},
					Replicas: ptr.To[int32](3),
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.KubevirtPlatform,
					},
				},
			},
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-namespace"},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.KubevirtPlatform,
					},
				},
			},
			objects: []client.Object{
				&capiv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-machine-1",
						Namespace: controlPlaneNamespace,
						Annotations: map[string]string{
							nodePoolAnnotation: "test-namespace/test-nodepool",
						},
					},
				},
				&capiv1.MachineDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-nodepool",
						Namespace: controlPlaneNamespace,
					},
				},
			},
			// Call reconcileMachineDeployment directly to test the label logic
			// without requiring full KubeVirt machine template setup.
			reconcile: func(t *testing.T, capi *CAPI) error {
				md := &capiv1.MachineDeployment{}
				if err := capi.Client.Get(t.Context(), client.ObjectKey{Namespace: controlPlaneNamespace, Name: "test-nodepool"}, md); err != nil {
					return err
				}
				kvTemplate := &capikubevirt.KubevirtMachineTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-kv-template",
						Namespace: controlPlaneNamespace,
					},
				}
				log := ctrl.LoggerFrom(t.Context())
				return capi.reconcileMachineDeployment(t.Context(), log, md, kvTemplate)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			objects := append([]client.Object{tt.nodePool}, tt.objects...)
			c := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(objects...).
				Build()

			capi := &CAPI{
				Token: &Token{
					ConfigGenerator: &ConfigGenerator{
						Client:                c,
						hostedCluster:         tt.hostedCluster,
						nodePool:              tt.nodePool,
						controlplaneNamespace: controlPlaneNamespace,
						rolloutConfig: &rolloutConfig{
							releaseImage: &releaseinfo.ReleaseImage{
								ImageStream: &imageapi.ImageStream{
									ObjectMeta: metav1.ObjectMeta{
										Name: "target-version",
									},
								},
							},
						},
					},
					cpoCapabilities:        &CPOCapabilities{},
					CreateOrUpdateProvider: upsert.New(false),
				},
				capiClusterName: capiClusterName,
				ApplyProvider:   upsert.NewApplyProvider(false),
			}

			reconcile := tt.reconcile
			if reconcile == nil {
				reconcile = func(t *testing.T, capi *CAPI) error {
					return capi.Reconcile(t.Context())
				}
			}
			err := reconcile(t, capi)
			g.Expect(err).NotTo(HaveOccurred())

			globalPSManagedLabelKey := fmt.Sprintf("%s.%s", labelManagedPrefix, globalPSNodeLabel)
			machineList := &capiv1.MachineList{}
			err = capi.Client.List(t.Context(), machineList, client.InNamespace(controlPlaneNamespace))
			g.Expect(err).NotTo(HaveOccurred())
			foundOwnedMachine := false
			for _, m := range machineList.Items {
				if m.Annotations[nodePoolAnnotation] == client.ObjectKeyFromObject(tt.nodePool).String() {
					foundOwnedMachine = true
					if tt.expectLabel {
						g.Expect(m.Labels).To(HaveKeyWithValue(globalPSManagedLabelKey, "true"),
							"Machine %s should have the globalPS managed label", m.Name)
					} else {
						g.Expect(m.Labels).ToNot(HaveKey(globalPSManagedLabelKey),
							"Machine %s should NOT have the globalPS managed label", m.Name)
					}
				}
			}
			g.Expect(foundOwnedMachine).To(BeTrue(), "expected at least one Machine owned by NodePool %s", client.ObjectKeyFromObject(tt.nodePool).String())
		})
	}
}

// TestReconcileSelectorDropsStaleLabels is a regression test for a runaway Machine-creation
// bug: the MachineDeployment/MachineSet selector used to be mutated in place across reconciles
// while the template labels were reassigned from scratch. When resourcesName changed (e.g. after
// an infraID change) the selector kept the old key that the template no longer carried, so the
// selector matched zero Machines and the MachineSet controller created Machines without bound.
// The builders now rebuild the selector deterministically; this test asserts a pre-existing stale
// key is dropped and the selector stays a strict subset of the template labels.
func TestReconcileSelectorDropsStaleLabels(t *testing.T) {
	t.Parallel()

	// A plausible selector key left over from a previous resourcesName that the current
	// template will not carry. It must differ from the current generateName output.
	const staleKey = "old-infra-id-test-cluster-deadbeef-test-nodepool"

	kvTemplate := &capikubevirt.KubevirtMachineTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "test-kv-template", Namespace: selectorTestControlPlaneNamespace},
	}
	log := ctrl.LoggerFrom(t.Context())

	// assertSubset verifies every selector key is present in the template labels with a matching
	// value. This is the invariant that guarantees Machines created from the template are adopted.
	assertSubset := func(g *WithT, selector map[string]string, template map[string]string) {
		g.Expect(selector).ToNot(HaveKey(staleKey), "stale selector key should have been dropped")
		for k, v := range selector {
			g.Expect(template).To(HaveKeyWithValue(k, v),
				"selector key %q must be present in the template labels", k)
		}
	}

	t.Run("MachineDeployment", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		capi := newSelectorTestCAPI(hyperv1.UpgradeTypeReplace)

		md := &capiv1.MachineDeployment{
			ObjectMeta: metav1.ObjectMeta{Name: "test-nodepool", Namespace: selectorTestControlPlaneNamespace},
			Spec: capiv1.MachineDeploymentSpec{
				Selector: metav1.LabelSelector{MatchLabels: map[string]string{
					capiv1.ClusterNameLabel: selectorTestCAPIClusterName,
					staleKey:                staleKey,
				}},
			},
		}

		g.Expect(capi.reconcileMachineDeployment(t.Context(), log, md, kvTemplate)).To(Succeed())
		assertSubset(g, md.Spec.Selector.MatchLabels, md.Spec.Template.Labels)
	})

	t.Run("MachineSet", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		capi := newSelectorTestCAPI(hyperv1.UpgradeTypeReplace)

		ms := &capiv1.MachineSet{
			ObjectMeta: metav1.ObjectMeta{Name: "test-nodepool", Namespace: selectorTestControlPlaneNamespace},
			Spec: capiv1.MachineSetSpec{
				Selector: metav1.LabelSelector{MatchLabels: map[string]string{
					staleKey: staleKey,
				}},
			},
		}

		g.Expect(capi.reconcileMachineSet(t.Context(), ms, kvTemplate)).To(Succeed())
		assertSubset(g, ms.Spec.Selector.MatchLabels, ms.Spec.Template.Labels)
		g.Expect(ms.Spec.Selector.MatchLabels).To(Equal(map[string]string{
			capiv1.ClusterNameLabel:   selectorTestCAPIClusterName,
			selectorTestResourcesName: selectorTestResourcesName,
		}))
	})
}

// TestCAPI_ReconcileMachineSet is a regression test for InPlace NodePools whose MachineSet never settled. The CAPI
// MachineSet controller sets spec.selector.matchLabels[cluster.x-k8s.io/cluster-name] to spec.clusterName on every
// reconcile, and reconcileMachineSet used to rebuild the selector without it, so each controller kept rewriting the
// MachineSet. The test drives reconcileMachineSet through reconcileWorkload, the CreateOrPatch path that Reconcile uses,
// so a selector that drifts from what CAPI persisted shows up as a write.
func TestCAPI_ReconcileMachineSet(t *testing.T) {
	t.Parallel()

	t.Run("When CAPI has set the cluster name label in the persisted selector, it should not patch the MachineSet again", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		ctx := t.Context()
		capi := newSelectorTestCAPI(hyperv1.UpgradeTypeInPlace)
		kvTemplate := &capikubevirt.KubevirtMachineTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "test-kv-template", Namespace: selectorTestControlPlaneNamespace},
		}
		// reconcile runs the MachineSet step of Reconcile. It starts from a fresh object, so CreateOrPatch
		// compares against the MachineSet persisted in the fake client rather than state kept in memory.
		reconcile := func() controllerutil.OperationResult {
			ms := capi.machineSet()
			result, err := capi.reconcileWorkload(ctx, ms, func() error {
				return capi.reconcileMachineSet(ctx, ms, kvTemplate)
			})
			g.Expect(err).ToNot(HaveOccurred())
			return result
		}

		g.Expect(reconcile()).To(Equal(controllerutil.OperationResultCreated))

		// Persist what the CAPI MachineSet controller sets on every reconcile.
		persisted := capi.machineSet()
		g.Expect(capi.Get(ctx, client.ObjectKeyFromObject(persisted), persisted)).To(Succeed())
		persisted.Labels[capiv1.ClusterNameLabel] = persisted.Spec.ClusterName
		persisted.Spec.Selector.MatchLabels[capiv1.ClusterNameLabel] = persisted.Spec.ClusterName
		persisted.Spec.Template.Labels[capiv1.ClusterNameLabel] = persisted.Spec.ClusterName
		g.Expect(capi.Update(ctx, persisted)).To(Succeed())
		resourceVersion := persisted.ResourceVersion

		g.Expect(reconcile()).To(Equal(controllerutil.OperationResultNone))

		g.Expect(capi.Get(ctx, client.ObjectKeyFromObject(persisted), persisted)).To(Succeed())
		g.Expect(persisted.ResourceVersion).To(Equal(resourceVersion), "the MachineSet must not be written again")
		g.Expect(persisted.Spec.Selector.MatchLabels).To(Equal(map[string]string{
			capiv1.ClusterNameLabel:   selectorTestCAPIClusterName,
			selectorTestResourcesName: selectorTestResourcesName,
		}))
		// The selector must match the template labels, as the CAPI MachineSet webhook requires.
		selector, err := metav1.LabelSelectorAsSelector(&persisted.Spec.Selector)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(selector.Matches(labels.Set(persisted.Spec.Template.Labels))).To(BeTrue())
		g.Expect(persisted.Spec.Selector.MatchLabels).To(HaveKeyWithValue(capiv1.ClusterNameLabel, persisted.Spec.ClusterName))
	})
}

// Fixture values shared by TestReconcileSelectorDropsStaleLabels and TestCAPI_ReconcileMachineSet.
const (
	selectorTestCAPIClusterName       = "infra-id"
	selectorTestControlPlaneNamespace = "test-namespace-test-cluster"
	// generateName(selectorTestCAPIClusterName, "test-cluster", "test-nodepool"), spelled out so expectations do not
	// depend on the code under test.
	selectorTestResourcesName = "infra-id-test-cluster-test-nodepool"
)

// newSelectorTestCAPI returns a CAPI for the KubeVirt NodePool test-namespace/test-nodepool of the HostedCluster
// test-cluster with the given upgrade type. Every call builds new objects and a new fake client, so parallel subtests
// never share an object whose ResourceVersion the fake client mutates.
func newSelectorTestCAPI(upgradeType hyperv1.UpgradeType) *CAPI {
	management := hyperv1.NodePoolManagement{UpgradeType: upgradeType}
	switch upgradeType {
	case hyperv1.UpgradeTypeReplace:
		management.Replace = &hyperv1.ReplaceUpgrade{Strategy: hyperv1.UpgradeStrategyRollingUpdate}
	case hyperv1.UpgradeTypeInPlace:
		management.InPlace = &hyperv1.InPlaceUpgrade{}
	}
	nodePool := &hyperv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: "test-nodepool", Namespace: "test-namespace"},
		Spec: hyperv1.NodePoolSpec{
			ClusterName: "test-cluster",
			Replicas:    ptr.To[int32](3),
			Management:  management,
			Platform:    hyperv1.NodePoolPlatform{Type: hyperv1.KubevirtPlatform},
		},
	}
	hostedCluster := &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-namespace"},
		Spec:       hyperv1.HostedClusterSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.KubevirtPlatform}},
	}
	return &CAPI{
		Token: &Token{
			ConfigGenerator: &ConfigGenerator{
				Client:                fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(nodePool, hostedCluster).Build(),
				hostedCluster:         hostedCluster,
				nodePool:              nodePool,
				controlplaneNamespace: selectorTestControlPlaneNamespace,
				rolloutConfig: &rolloutConfig{
					releaseImage: &releaseinfo.ReleaseImage{
						ImageStream: &imageapi.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: "target-version"}},
					},
				},
			},
			cpoCapabilities:        &CPOCapabilities{},
			CreateOrUpdateProvider: upsert.New(false),
		},
		capiClusterName: selectorTestCAPIClusterName,
		ApplyProvider:   upsert.NewApplyProvider(false),
	}
}

func TestPause(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	nodePool := &hyperv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-nodepool",
			Namespace: "test-namespace",
		},
		Spec: hyperv1.NodePoolSpec{
			ClusterName: "test-cluster",
			Replicas:    ptr.To[int32](3),
			Management: hyperv1.NodePoolManagement{
				UpgradeType: hyperv1.UpgradeTypeReplace,
			},
			Platform: hyperv1.NodePoolPlatform{
				Type: hyperv1.AWSPlatform,
				AWS:  &hyperv1.AWSNodePoolPlatform{},
			},
		},
	}

	hostedCluster := &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "test-namespace",
		},
	}

	controlPlaneNamespace := "test-cp-namespace"

	c := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
	capi := &CAPI{
		Token: &Token{
			ConfigGenerator: &ConfigGenerator{
				nodePool:              nodePool,
				hostedCluster:         hostedCluster,
				controlplaneNamespace: controlPlaneNamespace,
				Client:                c,
			},
		},
		capiClusterName: "test-cluster",
	}

	// Create MachineDeployment and MachineSet.
	md := capi.machineDeployment()
	err := capi.Client.Create(t.Context(), md)
	g.Expect(err).NotTo(HaveOccurred())

	ms := capi.machineSet()
	err = capi.Client.Create(t.Context(), ms)
	g.Expect(err).NotTo(HaveOccurred())

	// Test Pause
	err = capi.Pause(t.Context())
	g.Expect(err).NotTo(HaveOccurred())

	// Verify MachineDeployment is paused.
	err = capi.Client.Get(t.Context(), client.ObjectKeyFromObject(md), md)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(md.Annotations).To(HaveKeyWithValue(capiv1.PausedAnnotation, "true"))

	// Verify MachineSet is paused
	err = capi.Client.Get(t.Context(), client.ObjectKeyFromObject(ms), ms)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(ms.Annotations).To(HaveKeyWithValue(capiv1.PausedAnnotation, "true"))
}

func TestSetMachineDeploymentMetadata(t *testing.T) {
	testCases := []struct {
		name                string
		nodePool            *hyperv1.NodePool
		machineDeployment   *capiv1.MachineDeployment
		capiClusterName     string
		expectAnnotationKey string
		expectAnnotationVal string
		expectLabelKey      string
		expectLabelVal      string
		expectPausedRemoved bool
	}{
		{
			name: "When MachineDeployment has nil annotations and labels, it should initialize them and set nodePool annotation and cluster label",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "my-nodepool",
					Namespace: "my-ns",
				},
			},
			machineDeployment: &capiv1.MachineDeployment{},
			capiClusterName:   "my-cluster",
		},
		{
			name: "When MachineDeployment has existing annotations including paused, it should remove paused annotation and set nodePool annotation",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "my-nodepool",
					Namespace: "my-ns",
				},
			},
			machineDeployment: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						capiv1.PausedAnnotation: "true",
						"existing-key":          "existing-value",
					},
					Labels: map[string]string{
						"existing-label": "val",
					},
				},
			},
			capiClusterName:     "my-cluster",
			expectPausedRemoved: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			capi := &CAPI{
				Token: &Token{
					ConfigGenerator: &ConfigGenerator{
						nodePool: tc.nodePool,
					},
				},
				capiClusterName: tc.capiClusterName,
			}

			capi.setMachineDeploymentMetadata(tc.machineDeployment, tc.capiClusterName)

			g.Expect(tc.machineDeployment.Annotations).To(HaveKeyWithValue(
				nodePoolAnnotation, client.ObjectKeyFromObject(tc.nodePool).String(),
			))
			g.Expect(tc.machineDeployment.Annotations).ToNot(HaveKey(capiv1.PausedAnnotation))
			g.Expect(tc.machineDeployment.Labels).To(HaveKeyWithValue(
				capiv1.ClusterNameLabel, tc.capiClusterName,
			))
		})
	}
}

func TestSetMachineDeploymentFailureDomain(t *testing.T) {
	testCases := []struct {
		name                  string
		nodePool              *hyperv1.NodePool
		expectedFailureDomain string
	}{
		{
			name: "When platform is OpenStack with AvailabilityZone set, it should set failure domain",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.OpenStackPlatform,
						OpenStack: &hyperv1.OpenStackNodePoolPlatform{
							AvailabilityZone: "az-1",
						},
					},
				},
			},
			expectedFailureDomain: "az-1",
		},
		{
			name: "When platform is OpenStack with empty AvailabilityZone, it should not set failure domain",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.OpenStackPlatform,
						OpenStack: &hyperv1.OpenStackNodePoolPlatform{
							AvailabilityZone: "",
						},
					},
				},
			},
			expectedFailureDomain: "",
		},
		{
			name: "When platform is GCP with Zone set, it should set failure domain",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.GCPPlatform,
						GCP: &hyperv1.GCPNodePoolPlatform{
							Zone: "us-central1-a",
						},
					},
				},
			},
			expectedFailureDomain: "us-central1-a",
		},
		{
			name: "When platform is GCP with empty Zone, it should not set failure domain",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.GCPPlatform,
						GCP: &hyperv1.GCPNodePoolPlatform{
							Zone: "",
						},
					},
				},
			},
			expectedFailureDomain: "",
		},
		{
			name: "When platform is AWS, it should not set failure domain",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
						AWS:  &hyperv1.AWSNodePoolPlatform{},
					},
				},
			},
			expectedFailureDomain: "",
		},
		{
			name: "When platform is OpenStack but spec is nil, it should not set failure domain",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.OpenStackPlatform,
					},
				},
			},
			expectedFailureDomain: "",
		},
		{
			name: "When platform is GCP but spec is nil, it should not set failure domain",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.GCPPlatform,
					},
				},
			},
			expectedFailureDomain: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			md := &capiv1.MachineDeployment{}
			setMachineDeploymentFailureDomain(tc.nodePool, md)
			g.Expect(md.Spec.Template.Spec.FailureDomain).To(Equal(tc.expectedFailureDomain))
		})
	}
}

func TestPropagateVersionAndTemplate(t *testing.T) {
	testCases := []struct {
		name                    string
		currentBootstrapName    string
		currentVersion          string
		templateName            string
		currentInfraRefName     string
		useDifferentUserData    bool
		rolloutConfigAnnotation string
		expectedUpdating        bool
		expectedInfraRefName    string
	}{
		{
			name:                 "When user data secret name differs from current bootstrap, it should propagate version and return true",
			currentBootstrapName: "old-userdata",
			currentVersion:       "4.16.0",
			templateName:         "template-1",
			currentInfraRefName:  "template-1",
			useDifferentUserData: true,
			expectedUpdating:     true,
			expectedInfraRefName: "template-1",
		},
		{
			name:                 "When machine template name differs from infra ref, it should propagate template and return true",
			currentBootstrapName: "", // will be set to match computed name
			currentVersion:       "4.17.0",
			templateName:         "new-template",
			currentInfraRefName:  "old-template",
			expectedUpdating:     true,
			expectedInfraRefName: "new-template",
		},
		{
			name:                 "When both user data and template differ, it should propagate both and return true",
			currentBootstrapName: "old-userdata",
			currentVersion:       "4.16.0",
			templateName:         "new-template",
			currentInfraRefName:  "old-template",
			useDifferentUserData: true,
			expectedUpdating:     true,
			expectedInfraRefName: "new-template",
		},
		{
			name:                 "When nothing differs, it should not update and return false",
			currentBootstrapName: "", // will be set to match computed name
			currentVersion:       "4.17.0",
			templateName:         "same-template",
			currentInfraRefName:  "same-template",
			expectedUpdating:     false,
			expectedInfraRefName: "same-template",
		},
		{
			name:                    "When rollout hash differs and MachineDeployment has old values, it should propagate and return true",
			currentBootstrapName:    "old-userdata",
			currentVersion:          "4.17.0",
			templateName:            "same-template",
			currentInfraRefName:     "same-template",
			rolloutConfigAnnotation: "stale-hash",
			expectedUpdating:        true,
			expectedInfraRefName:    "same-template",
		},
		{
			name:                    "When rollout hash differs but MachineDeployment already has correct values, it should return false",
			currentBootstrapName:    "", // will be set to match computed name
			currentVersion:          "4.17.0",
			templateName:            "same-template",
			currentInfraRefName:     "same-template",
			rolloutConfigAnnotation: "stale-hash",
			expectedUpdating:        false,
			expectedInfraRefName:    "same-template",
		},
	}

	// This test case requires a separate setup because it needs management-side
	// fields (haproxyRawConfig) that change the full Hash() without changing the
	// rollout hash. The table-driven cases above use an empty rolloutConfig.
	t.Run("When only management-side content changes, it should not update bootstrap secret", func(t *testing.T) {
		g := NewWithT(t)

		rc := &rolloutConfig{
			rolloutMcoRawConfig:       "user-config",
			pullSecretName:            "pull",
			additionalTrustBundleName: "trust",
			rolloutGlobalConfig:       "global",
			mcoRawConfig:              "old-haproxy\n---\nuser-config",
			haproxyRawConfig:          "old-haproxy",
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &imageapi.ImageStream{
					ObjectMeta: metav1.ObjectMeta{Name: "4.17.0"},
				},
			},
		}
		cg := &ConfigGenerator{rolloutConfig: rc, controlplaneNamespace: "cp-ns"}

		// Seed the rollout annotation with the current rollout hash.
		nodePool := &hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-np",
				Namespace: "test-ns",
				Annotations: map[string]string{
					nodePoolAnnotationCurrentRolloutConfig: cg.RolloutHashWithoutVersion(),
				},
			},
		}
		cg.nodePool = nodePool

		// Record the old secret name (with the old haproxy content in the full hash).
		oldSecretName := (&Token{ConfigGenerator: cg}).UserDataSecret().Name

		// Now simulate a management-side change: update haproxyRawConfig and mcoRawConfig.
		rc.haproxyRawConfig = "new-haproxy-image-digest"
		rc.mcoRawConfig = "new-haproxy-image-digest\n---\nuser-config"

		// The full Hash() changed, so the computed UserDataSecret name differs.
		newSecretName := (&Token{ConfigGenerator: cg}).UserDataSecret().Name
		g.Expect(newSecretName).NotTo(Equal(oldSecretName),
			"management-side change should produce a different full Hash and secret name")

		// But the rollout hash should NOT have changed.
		g.Expect(cg.RolloutHashWithoutVersion()).To(Equal(nodePool.Annotations[nodePoolAnnotationCurrentRolloutConfig]),
			"rollout hash should be unchanged by management-side content")

		capi := &CAPI{Token: &Token{ConfigGenerator: cg}}

		md := &capiv1.MachineDeployment{
			Spec: capiv1.MachineDeploymentSpec{
				Template: capiv1.MachineTemplateSpec{
					Spec: capiv1.MachineSpec{
						Bootstrap: capiv1.Bootstrap{
							DataSecretName: ptr.To(oldSecretName),
						},
						InfrastructureRef: capiv1.ContractVersionedObjectReference{Name: "same-template"},
						Version:           "4.17.0",
					},
				},
			},
		}

		templateCR := &capiaws.AWSMachineTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "same-template"},
		}

		result := capi.propagateVersionAndTemplate(logr.Discard(), md, templateCR)
		g.Expect(result).To(BeFalse(),
			"management-side-only change should not trigger a spec update")
		g.Expect(*md.Spec.Template.Spec.Bootstrap.DataSecretName).To(Equal(oldSecretName),
			"bootstrap secret should still reference the old secret, not the new computed name")
	})

	// Gate-ON: the IgnitionPayload consumer owns userdata naming, so CAPI re-points at the override
	// (or leaves the bootstrap untouched when no payload is published yet), bypassing the legacy
	// hash-driven state machine.
	t.Run("When the IgnitionPayload consumer is active, it re-points at the override name", func(t *testing.T) {
		g := NewWithT(t)
		cg := &ConfigGenerator{
			rolloutConfig: &rolloutConfig{
				releaseImage: &releaseinfo.ReleaseImage{
					ImageStream: &imageapi.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: "4.17.0"}},
				},
			},
			nodePool:              &hyperv1.NodePool{ObjectMeta: metav1.ObjectMeta{Name: "test-np", Namespace: "test-ns"}},
			controlplaneNamespace: "cp-ns",
		}
		newMD := func() *capiv1.MachineDeployment {
			return &capiv1.MachineDeployment{Spec: capiv1.MachineDeploymentSpec{Template: capiv1.MachineTemplateSpec{Spec: capiv1.MachineSpec{
				Bootstrap:         capiv1.Bootstrap{DataSecretName: ptr.To("existing-userdata")},
				InfrastructureRef: capiv1.ContractVersionedObjectReference{Name: "same-template"},
				Version:           "4.17.0",
			}}}}
		}
		templateCR := &capiaws.AWSMachineTemplate{ObjectMeta: metav1.ObjectMeta{Name: "same-template"}}

		// Override set and different → re-point, return true.
		capi := &CAPI{Token: &Token{ConfigGenerator: cg}, ignitionPayloadConsumerActive: true, userDataSecretNameOverride: "np-gen-2"}
		md := newMD()
		g.Expect(capi.propagateVersionAndTemplate(logr.Discard(), md, templateCR)).To(BeTrue())
		g.Expect(*md.Spec.Template.Spec.Bootstrap.DataSecretName).To(Equal("np-gen-2"))

		// Empty override (no payload yet) → leave the existing DataSecretName untouched, return false.
		capiEmpty := &CAPI{Token: &Token{ConfigGenerator: cg}, ignitionPayloadConsumerActive: true}
		mdEmpty := newMD()
		g.Expect(capiEmpty.propagateVersionAndTemplate(logr.Discard(), mdEmpty, templateCR)).To(BeFalse())
		g.Expect(*mdEmpty.Spec.Template.Spec.Bootstrap.DataSecretName).To(Equal("existing-userdata"))

		// Payload pending on an existing pool: a version bump and an infrastructure template change
		// are held back too — machines must not move to a version whose payload does not exist yet.
		// Once the payload publishes, they land together with the re-point.
		cgPending := &ConfigGenerator{
			rolloutConfig: &rolloutConfig{
				releaseImage: &releaseinfo.ReleaseImage{
					ImageStream: &imageapi.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: "4.18.0"}},
				},
			},
			nodePool:              &hyperv1.NodePool{ObjectMeta: metav1.ObjectMeta{Name: "test-np", Namespace: "test-ns"}},
			controlplaneNamespace: "cp-ns",
		}
		held := &CAPI{Token: &Token{ConfigGenerator: cgPending}, ignitionPayloadConsumerActive: true}
		mdHeld := &capiv1.MachineDeployment{Spec: capiv1.MachineDeploymentSpec{Template: capiv1.MachineTemplateSpec{Spec: capiv1.MachineSpec{
			Bootstrap:         capiv1.Bootstrap{DataSecretName: ptr.To("existing-userdata")},
			InfrastructureRef: capiv1.ContractVersionedObjectReference{Name: "same-template"},
			Version:           "4.17.0",
		}}}}
		newTemplate := &capiaws.AWSMachineTemplate{ObjectMeta: metav1.ObjectMeta{Name: "new-template"}}
		g.Expect(held.propagateVersionAndTemplate(logr.Discard(), mdHeld, newTemplate)).To(BeFalse())
		g.Expect(mdHeld.Spec.Template.Spec.Version).To(Equal("4.17.0"), "the version is held until the payload exists")
		g.Expect(mdHeld.Spec.Template.Spec.InfrastructureRef.Name).To(Equal("same-template"), "the template change is held too")

		released := &CAPI{Token: &Token{ConfigGenerator: cgPending}, ignitionPayloadConsumerActive: true, userDataSecretNameOverride: "np-gen-2"}
		g.Expect(released.propagateVersionAndTemplate(logr.Discard(), mdHeld, newTemplate)).To(BeTrue())
		g.Expect(mdHeld.Spec.Template.Spec.Version).To(Equal("4.18.0"))
		g.Expect(mdHeld.Spec.Template.Spec.InfrastructureRef.Name).To(Equal("new-template"))
		g.Expect(*mdHeld.Spec.Template.Spec.Bootstrap.DataSecretName).To(Equal("np-gen-2"))
	})

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			annotations := map[string]string{}
			if tc.rolloutConfigAnnotation != "" {
				annotations[nodePoolAnnotationCurrentRolloutConfig] = tc.rolloutConfigAnnotation
			}

			nodePool := &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-np",
					Namespace:   "test-ns",
					Annotations: annotations,
				},
			}

			capi := &CAPI{
				Token: &Token{
					ConfigGenerator: &ConfigGenerator{
						nodePool:              nodePool,
						controlplaneNamespace: "cp-ns",
						rolloutConfig: &rolloutConfig{
							releaseImage: &releaseinfo.ReleaseImage{
								ImageStream: &imageapi.ImageStream{
									ObjectMeta: metav1.ObjectMeta{
										Name: "4.17.0",
									},
								},
							},
						},
					},
				},
			}

			// Compute the actual UserDataSecret name from the CAPI struct.
			computedUserDataName := capi.UserDataSecret().Name

			// If the test wants the current bootstrap to match, use the computed name.
			bootstrapName := tc.currentBootstrapName
			if !tc.useDifferentUserData && bootstrapName == "" {
				bootstrapName = computedUserDataName
			}

			md := &capiv1.MachineDeployment{
				Spec: capiv1.MachineDeploymentSpec{
					Template: capiv1.MachineTemplateSpec{
						Spec: capiv1.MachineSpec{
							Bootstrap: capiv1.Bootstrap{
								DataSecretName: ptr.To(bootstrapName),
							},
							InfrastructureRef: capiv1.ContractVersionedObjectReference{
								Name: tc.currentInfraRefName,
							},
							Version: tc.currentVersion,
						},
					},
				},
			}

			templateCR := &capiaws.AWSMachineTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name: tc.templateName,
				},
			}

			result := capi.propagateVersionAndTemplate(logr.Discard(), md, templateCR)
			g.Expect(result).To(Equal(tc.expectedUpdating))
			g.Expect(md.Spec.Template.Spec.InfrastructureRef.Name).To(Equal(tc.expectedInfraRefName))

			if tc.expectedUpdating && tc.useDifferentUserData {
				// When updating, bootstrap should be set to the computed user data name.
				g.Expect(*md.Spec.Template.Spec.Bootstrap.DataSecretName).To(Equal(computedUserDataName))
				g.Expect(md.Spec.Template.Spec.Version).To(Equal("4.17.0"))
			}
		})
	}
}

func TestPropagateVersionAndTemplateToMachineSet(t *testing.T) {
	// Gate-ON: the IgnitionPayload consumer owns userdata naming. For InPlace pools, CAPI stamps the
	// MachineSet targetConfigVersion (HCCO's in-place key) only for a genuine rollout
	// (inPlaceConfigVersionOverride set); during adoption it stays empty so already-joined nodes are
	// not rebooted.
	t.Run("When the IgnitionPayload consumer is active, it re-points and stamps config version only on a genuine rollout", func(t *testing.T) {
		g := NewWithT(t)
		cg := &ConfigGenerator{
			rolloutConfig: &rolloutConfig{
				releaseImage: &releaseinfo.ReleaseImage{
					ImageStream: &imageapi.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: "4.17.0"}},
				},
			},
			nodePool:              &hyperv1.NodePool{ObjectMeta: metav1.ObjectMeta{Name: "test-np", Namespace: "test-ns"}},
			controlplaneNamespace: "cp-ns",
		}
		newMS := func() *capiv1.MachineSet {
			return &capiv1.MachineSet{Spec: capiv1.MachineSetSpec{Template: capiv1.MachineTemplateSpec{Spec: capiv1.MachineSpec{
				Bootstrap:         capiv1.Bootstrap{DataSecretName: ptr.To("existing-userdata")},
				InfrastructureRef: capiv1.ContractVersionedObjectReference{Name: "same-template"},
				Version:           "4.17.0",
			}}}}
		}
		templateCR := &capiaws.AWSMachineTemplate{ObjectMeta: metav1.ObjectMeta{Name: "same-template"}}

		// Adoption: override set, but no config-version override → re-point, do NOT stamp targetConfigVersion.
		adopt := &CAPI{Token: &Token{ConfigGenerator: cg}, ignitionPayloadConsumerActive: true, userDataSecretNameOverride: "existing-userdata"}
		msAdopt := newMS()
		adopt.propagateVersionAndTemplateToMachineSet(logr.Discard(), msAdopt, templateCR)
		g.Expect(msAdopt.Annotations).ToNot(HaveKey(nodePoolAnnotationTargetConfigVersion))

		// Genuine rollout: override + config-version override → re-point and stamp targetConfigVersion.
		roll := &CAPI{Token: &Token{ConfigGenerator: cg}, ignitionPayloadConsumerActive: true, userDataSecretNameOverride: "np-gen-3", inPlaceConfigVersionOverride: "cfg-3"}
		msRoll := newMS()
		g.Expect(roll.propagateVersionAndTemplateToMachineSet(logr.Discard(), msRoll, templateCR)).To(BeTrue())
		g.Expect(*msRoll.Spec.Template.Spec.Bootstrap.DataSecretName).To(Equal("np-gen-3"))
		g.Expect(msRoll.Annotations[nodePoolAnnotationTargetConfigVersion]).To(Equal("cfg-3"))
		g.Expect(msRoll.Annotations[nodePoolAnnotationCurrentConfigVersion]).To(Equal("cfg-3"))

		// Payload pending on an existing pool: a version bump and an infrastructure template change
		// are held back until the payload publishes, then land together with the re-point.
		cgPending := &ConfigGenerator{
			rolloutConfig: &rolloutConfig{
				releaseImage: &releaseinfo.ReleaseImage{
					ImageStream: &imageapi.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: "4.18.0"}},
				},
			},
			nodePool:              &hyperv1.NodePool{ObjectMeta: metav1.ObjectMeta{Name: "test-np", Namespace: "test-ns"}},
			controlplaneNamespace: "cp-ns",
		}
		held := &CAPI{Token: &Token{ConfigGenerator: cgPending}, ignitionPayloadConsumerActive: true}
		msHeld := &capiv1.MachineSet{Spec: capiv1.MachineSetSpec{Template: capiv1.MachineTemplateSpec{Spec: capiv1.MachineSpec{
			Bootstrap:         capiv1.Bootstrap{DataSecretName: ptr.To("existing-userdata")},
			InfrastructureRef: capiv1.ContractVersionedObjectReference{Name: "same-template"},
			Version:           "4.17.0",
		}}}}
		newTemplate := &capiaws.AWSMachineTemplate{ObjectMeta: metav1.ObjectMeta{Name: "new-template"}}
		g.Expect(held.propagateVersionAndTemplateToMachineSet(logr.Discard(), msHeld, newTemplate)).To(BeFalse())
		g.Expect(msHeld.Spec.Template.Spec.Version).To(Equal("4.17.0"), "the version is held until the payload exists")
		g.Expect(msHeld.Spec.Template.Spec.InfrastructureRef.Name).To(Equal("same-template"), "the template change is held too")

		released := &CAPI{Token: &Token{ConfigGenerator: cgPending}, ignitionPayloadConsumerActive: true, userDataSecretNameOverride: "np-gen-3", inPlaceConfigVersionOverride: "cfg-3"}
		g.Expect(released.propagateVersionAndTemplateToMachineSet(logr.Discard(), msHeld, newTemplate)).To(BeTrue())
		g.Expect(msHeld.Spec.Template.Spec.Version).To(Equal("4.18.0"))
		g.Expect(msHeld.Spec.Template.Spec.InfrastructureRef.Name).To(Equal("new-template"))
		g.Expect(*msHeld.Spec.Template.Spec.Bootstrap.DataSecretName).To(Equal("np-gen-3"))
	})

	testCases := []struct {
		name                     string
		currentBootstrapName     string
		currentVersion           string
		templateName             string
		currentInfraRefName      string
		useDifferentUserData     bool
		rolloutConfigAnnotation  string
		machineSetAnnotations    map[string]string
		expectedUpdating         bool
		expectedInfraRefName     string
		expectInPlaceAnnotations bool
	}{
		{
			name:                 "When version differs, it should propagate version and bootstrap secret and set in-place annotations",
			currentBootstrapName: "old-userdata",
			currentVersion:       "4.16.0",
			templateName:         "template-1",
			currentInfraRefName:  "template-1",
			useDifferentUserData: true,
			machineSetAnnotations: map[string]string{
				nodePoolAnnotationCurrentConfigVersion: "old-hash",
			},
			expectedUpdating:         true,
			expectedInfraRefName:     "template-1",
			expectInPlaceAnnotations: true,
		},
		{
			name:                 "When machine template name differs from infra ref, it should propagate template but not set in-place annotations",
			currentBootstrapName: "",
			currentVersion:       "4.17.0",
			templateName:         "new-template",
			currentInfraRefName:  "old-template",
			machineSetAnnotations: map[string]string{
				nodePoolAnnotationCurrentConfigVersion: "existing-hash",
			},
			expectedUpdating:         true,
			expectedInfraRefName:     "new-template",
			expectInPlaceAnnotations: false,
		},
		{
			name:                 "When both version and template differ, it should propagate both and set in-place annotations",
			currentBootstrapName: "old-userdata",
			currentVersion:       "4.16.0",
			templateName:         "new-template",
			currentInfraRefName:  "old-template",
			useDifferentUserData: true,
			machineSetAnnotations: map[string]string{
				nodePoolAnnotationCurrentConfigVersion: "old-hash",
			},
			expectedUpdating:         true,
			expectedInfraRefName:     "new-template",
			expectInPlaceAnnotations: true,
		},
		{
			name:                 "When nothing differs, it should not update and return false",
			currentBootstrapName: "",
			currentVersion:       "4.17.0",
			templateName:         "same-template",
			currentInfraRefName:  "same-template",
			machineSetAnnotations: map[string]string{
				nodePoolAnnotationCurrentConfigVersion: "existing-hash",
			},
			expectedUpdating:         false,
			expectedInfraRefName:     "same-template",
			expectInPlaceAnnotations: false,
		},
		{
			name:                    "When rollout hash differs and MachineSet has old values, it should propagate and set in-place annotations",
			currentBootstrapName:    "old-userdata",
			currentVersion:          "4.17.0",
			templateName:            "same-template",
			currentInfraRefName:     "same-template",
			rolloutConfigAnnotation: "stale-hash",
			machineSetAnnotations: map[string]string{
				nodePoolAnnotationCurrentConfigVersion: "old-hash",
			},
			expectedUpdating:         true,
			expectedInfraRefName:     "same-template",
			expectInPlaceAnnotations: true,
		},
	}

	t.Run("When only management-side content changes, it should not update bootstrap secret or set in-place annotations", func(t *testing.T) {
		g := NewWithT(t)

		rc := &rolloutConfig{
			rolloutMcoRawConfig:       "user-config",
			pullSecretName:            "pull",
			additionalTrustBundleName: "trust",
			rolloutGlobalConfig:       "global",
			mcoRawConfig:              "old-haproxy\n---\nuser-config",
			haproxyRawConfig:          "old-haproxy",
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &imageapi.ImageStream{
					ObjectMeta: metav1.ObjectMeta{Name: "4.17.0"},
				},
			},
		}
		cg := &ConfigGenerator{rolloutConfig: rc, controlplaneNamespace: "cp-ns"}

		nodePool := &hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-np",
				Namespace: "test-ns",
				Annotations: map[string]string{
					nodePoolAnnotationCurrentRolloutConfig: cg.RolloutHashWithoutVersion(),
				},
			},
		}
		cg.nodePool = nodePool

		oldSecretName := (&Token{ConfigGenerator: cg}).UserDataSecret().Name

		rc.haproxyRawConfig = "new-haproxy-image-digest"
		rc.mcoRawConfig = "new-haproxy-image-digest\n---\nuser-config"

		newSecretName := (&Token{ConfigGenerator: cg}).UserDataSecret().Name
		g.Expect(newSecretName).NotTo(Equal(oldSecretName),
			"management-side change should produce a different full Hash and secret name")
		g.Expect(cg.RolloutHashWithoutVersion()).To(Equal(nodePool.Annotations[nodePoolAnnotationCurrentRolloutConfig]),
			"rollout hash should be unchanged by management-side content")

		capi := &CAPI{Token: &Token{ConfigGenerator: cg}}

		ms := &capiv1.MachineSet{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{
					nodePoolAnnotationCurrentConfigVersion: "existing-hash",
				},
			},
			Spec: capiv1.MachineSetSpec{
				Template: capiv1.MachineTemplateSpec{
					Spec: capiv1.MachineSpec{
						Bootstrap: capiv1.Bootstrap{
							DataSecretName: ptr.To(oldSecretName),
						},
						InfrastructureRef: capiv1.ContractVersionedObjectReference{Name: "same-template"},
						Version:           "4.17.0",
					},
				},
			},
		}

		templateCR := &capiaws.AWSMachineTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "same-template"},
		}

		result := capi.propagateVersionAndTemplateToMachineSet(logr.Discard(), ms, templateCR)
		g.Expect(result).To(BeFalse(),
			"management-side-only change should not trigger a spec update")
		g.Expect(*ms.Spec.Template.Spec.Bootstrap.DataSecretName).To(Equal(oldSecretName),
			"bootstrap secret should still reference the old secret")
		g.Expect(ms.Annotations).NotTo(HaveKey(nodePoolAnnotationTargetConfigVersion),
			"in-place annotations should not be set for management-side-only changes")
	})

	t.Run("When MachineSet is brand new, it should initialize currentConfigVersion annotation", func(t *testing.T) {
		g := NewWithT(t)

		nodePool := &hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-np",
				Namespace: "test-ns",
			},
		}

		capi := &CAPI{
			Token: &Token{
				ConfigGenerator: &ConfigGenerator{
					nodePool:              nodePool,
					controlplaneNamespace: "cp-ns",
					rolloutConfig: &rolloutConfig{
						releaseImage: &releaseinfo.ReleaseImage{
							ImageStream: &imageapi.ImageStream{
								ObjectMeta: metav1.ObjectMeta{Name: "4.17.0"},
							},
						},
					},
				},
			},
		}

		ms := &capiv1.MachineSet{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{},
			},
			Spec: capiv1.MachineSetSpec{
				Template: capiv1.MachineTemplateSpec{
					Spec: capiv1.MachineSpec{
						Bootstrap: capiv1.Bootstrap{
							DataSecretName: ptr.To("old-userdata"),
						},
						InfrastructureRef: capiv1.ContractVersionedObjectReference{Name: "same-template"},
						Version:           "4.16.0",
					},
				},
			},
		}

		templateCR := &capiaws.AWSMachineTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "same-template"},
		}

		result := capi.propagateVersionAndTemplateToMachineSet(logr.Discard(), ms, templateCR)
		g.Expect(result).To(BeTrue())

		targetHash := capi.Hash()
		g.Expect(ms.Annotations[nodePoolAnnotationTargetConfigVersion]).To(Equal(targetHash))
		g.Expect(ms.Annotations[nodePoolAnnotationCurrentConfigVersion]).To(Equal(targetHash),
			"brand-new MachineSet should have currentConfigVersion initialized to target")
	})

	t.Run("When MachineSet already has currentConfigVersion, it should not overwrite it", func(t *testing.T) {
		g := NewWithT(t)

		nodePool := &hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-np",
				Namespace: "test-ns",
			},
		}

		capi := &CAPI{
			Token: &Token{
				ConfigGenerator: &ConfigGenerator{
					nodePool:              nodePool,
					controlplaneNamespace: "cp-ns",
					rolloutConfig: &rolloutConfig{
						releaseImage: &releaseinfo.ReleaseImage{
							ImageStream: &imageapi.ImageStream{
								ObjectMeta: metav1.ObjectMeta{Name: "4.17.0"},
							},
						},
					},
				},
			},
		}

		existingCurrentHash := "in-progress-hash"
		ms := &capiv1.MachineSet{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{
					nodePoolAnnotationCurrentConfigVersion: existingCurrentHash,
				},
			},
			Spec: capiv1.MachineSetSpec{
				Template: capiv1.MachineTemplateSpec{
					Spec: capiv1.MachineSpec{
						Bootstrap: capiv1.Bootstrap{
							DataSecretName: ptr.To("old-userdata"),
						},
						InfrastructureRef: capiv1.ContractVersionedObjectReference{Name: "same-template"},
						Version:           "4.16.0",
					},
				},
			},
		}

		templateCR := &capiaws.AWSMachineTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "same-template"},
		}

		result := capi.propagateVersionAndTemplateToMachineSet(logr.Discard(), ms, templateCR)
		g.Expect(result).To(BeTrue())

		targetHash := capi.Hash()
		g.Expect(ms.Annotations[nodePoolAnnotationTargetConfigVersion]).To(Equal(targetHash))
		g.Expect(ms.Annotations[nodePoolAnnotationCurrentConfigVersion]).To(Equal(existingCurrentHash),
			"existing currentConfigVersion should not be overwritten")
	})

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			annotations := map[string]string{}
			if tc.rolloutConfigAnnotation != "" {
				annotations[nodePoolAnnotationCurrentRolloutConfig] = tc.rolloutConfigAnnotation
			}

			nodePool := &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-np",
					Namespace:   "test-ns",
					Annotations: annotations,
				},
			}

			capi := &CAPI{
				Token: &Token{
					ConfigGenerator: &ConfigGenerator{
						nodePool:              nodePool,
						controlplaneNamespace: "cp-ns",
						rolloutConfig: &rolloutConfig{
							releaseImage: &releaseinfo.ReleaseImage{
								ImageStream: &imageapi.ImageStream{
									ObjectMeta: metav1.ObjectMeta{
										Name: "4.17.0",
									},
								},
							},
						},
					},
				},
			}

			computedUserDataName := capi.UserDataSecret().Name

			bootstrapName := tc.currentBootstrapName
			if !tc.useDifferentUserData && bootstrapName == "" {
				bootstrapName = computedUserDataName
			}

			msAnnotations := map[string]string{}
			for k, v := range tc.machineSetAnnotations {
				msAnnotations[k] = v
			}

			ms := &capiv1.MachineSet{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: msAnnotations,
				},
				Spec: capiv1.MachineSetSpec{
					Template: capiv1.MachineTemplateSpec{
						Spec: capiv1.MachineSpec{
							Bootstrap: capiv1.Bootstrap{
								DataSecretName: ptr.To(bootstrapName),
							},
							InfrastructureRef: capiv1.ContractVersionedObjectReference{
								Name: tc.currentInfraRefName,
							},
							Version: tc.currentVersion,
						},
					},
				},
			}

			templateCR := &capiaws.AWSMachineTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name: tc.templateName,
				},
			}

			result := capi.propagateVersionAndTemplateToMachineSet(logr.Discard(), ms, templateCR)
			g.Expect(result).To(Equal(tc.expectedUpdating))
			g.Expect(ms.Spec.Template.Spec.InfrastructureRef.Name).To(Equal(tc.expectedInfraRefName))

			if tc.expectInPlaceAnnotations {
				g.Expect(ms.Annotations).To(HaveKey(nodePoolAnnotationTargetConfigVersion))
				g.Expect(ms.Annotations[nodePoolAnnotationTargetConfigVersion]).To(Equal(capi.Hash()))
			} else {
				g.Expect(ms.Annotations).NotTo(HaveKey(nodePoolAnnotationTargetConfigVersion))
			}

			if tc.expectedUpdating && tc.useDifferentUserData {
				g.Expect(*ms.Spec.Template.Spec.Bootstrap.DataSecretName).To(Equal(computedUserDataName))
				g.Expect(ms.Spec.Template.Spec.Version).To(Equal("4.17.0"))
			}
		})
	}
}

func TestReconcileMachineDeploymentStatus(t *testing.T) {
	testReconcileStatusAfterReversion(t, hyperv1.UpgradeTypeReplace)
	testReconcileStatusWithoutBootstrap(t, hyperv1.UpgradeTypeReplace)

	t.Run("When listing MachineSets fails, it should preserve completion metadata and the active request", func(t *testing.T) {
		g := NewWithT(t)
		f := newRolloutFixture(t, hyperv1.UpgradeTypeReplace)
		f.capi.releaseImage.ImageStream.Name = "4.18.6"
		f.capi.nodePool.Spec.Release.Image = "quay.io/openshift-release-dev/ocp-release:4.18.6-x86_64"
		g.Expect(f.reconcile(t)).To(BeTrue())
		before := f.capi.nodePool.DeepCopy()
		f.capi.Client = fake.NewClientBuilder().WithScheme(api.Scheme).WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return apierrors.NewServiceUnavailable("MachineSet lookup failed")
			},
		}).Build()
		f.complete(t)
		g.Expect(f.capi.nodePool.Annotations).To(Equal(before.Annotations))
		g.Expect(f.capi.nodePool.Status).To(Equal(before.Status))
	})

	testCases := []struct {
		name                         string
		machineDeployment            *capiv1.MachineDeployment
		nodePoolVersion              string
		nodePoolAnnotations          map[string]string
		targetVersion                string
		expectedVersion              string
		expectedReplicas             int32
		expectedConfigAnnotation     bool
		expectedTemplateAnnotation   bool
		expectedReadyConditionStatus corev1.ConditionStatus
		expectedReadyConditionSet    bool
	}{
		{
			name: "When MachineDeployment is complete, it should update nodePool version and annotations",
			machineDeployment: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Generation:  1,
					Annotations: map[string]string{capiv1.RevisionAnnotation: "1"},
				},
				Spec: capiv1.MachineDeploymentSpec{
					Replicas: ptr.To[int32](3),
				},
				Status: capiv1.MachineDeploymentStatus{
					Replicas:           ptr.To[int32](3),
					UpToDateReplicas:   ptr.To[int32](3),
					ReadyReplicas:      ptr.To[int32](3),
					AvailableReplicas:  ptr.To[int32](3),
					ObservedGeneration: 1,
				},
			},
			nodePoolVersion:            "",
			nodePoolAnnotations:        map[string]string{},
			targetVersion:              "4.17.0",
			expectedVersion:            "4.17.0",
			expectedReplicas:           3,
			expectedConfigAnnotation:   true,
			expectedTemplateAnnotation: true,
		},
		{
			name: "When MachineDeployment is not complete, it should only update replicas",
			machineDeployment: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Spec: capiv1.MachineDeploymentSpec{
					Replicas: ptr.To[int32](3),
				},
				Status: capiv1.MachineDeploymentStatus{
					Replicas:           ptr.To[int32](3),
					UpToDateReplicas:   ptr.To[int32](1),
					ReadyReplicas:      ptr.To[int32](1),
					AvailableReplicas:  ptr.To[int32](2),
					ObservedGeneration: 1,
				},
			},
			nodePoolVersion:            "4.16.0",
			nodePoolAnnotations:        map[string]string{},
			targetVersion:              "4.17.0",
			expectedVersion:            "4.16.0",
			expectedReplicas:           2,
			expectedConfigAnnotation:   false,
			expectedTemplateAnnotation: false,
		},
		{
			name: "When MachineDeployment has Ready condition, it should propagate it to nodePool",
			machineDeployment: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Spec: capiv1.MachineDeploymentSpec{
					Replicas: ptr.To[int32](3),
				},
				Status: capiv1.MachineDeploymentStatus{
					AvailableReplicas: ptr.To[int32](2),
					Conditions: []metav1.Condition{
						{
							Type:    string(capiv1.MachinesReadyCondition),
							Status:  metav1.ConditionTrue,
							Reason:  "SomeReason",
							Message: "all good",
						},
					},
				},
			},
			nodePoolVersion:              "4.16.0",
			nodePoolAnnotations:          map[string]string{},
			targetVersion:                "4.17.0",
			expectedVersion:              "4.16.0",
			expectedReplicas:             2,
			expectedReadyConditionSet:    true,
			expectedReadyConditionStatus: corev1.ConditionTrue,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			nodePool := &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-np",
					Namespace:   "test-ns",
					Annotations: tc.nodePoolAnnotations,
				},
				Status: hyperv1.NodePoolStatus{
					Version: tc.nodePoolVersion,
				},
			}

			// Create a single MachineSet at the current revision for the MachineDeployment.
			// This ensures MachineDeploymentComplete's MachineSet check passes when counters are valid.
			ms := &capiv1.MachineSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-ms",
					Namespace: "cp-ns",
					Labels:    map[string]string{capiv1.MachineDeploymentNameLabel: tc.machineDeployment.Name},
					Annotations: map[string]string{
						capiv1.RevisionAnnotation: tc.machineDeployment.Annotations[capiv1.RevisionAnnotation],
					},
				},
				Status: capiv1.MachineSetStatus{
					Replicas:          tc.machineDeployment.Status.Replicas,
					AvailableReplicas: tc.machineDeployment.Status.AvailableReplicas,
				},
			}

			tc.machineDeployment.Namespace = "cp-ns"
			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(ms).Build()

			capi := &CAPI{
				Token: &Token{
					ConfigGenerator: &ConfigGenerator{
						Client:                fakeClient,
						nodePool:              nodePool,
						controlplaneNamespace: "cp-ns",
						rolloutConfig: &rolloutConfig{
							releaseImage: &releaseinfo.ReleaseImage{
								ImageStream: &imageapi.ImageStream{
									ObjectMeta: metav1.ObjectMeta{
										Name: tc.targetVersion,
									},
								},
							},
						},
					},
				},
			}

			templateCR := &capiaws.AWSMachineTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name: "template-name",
				},
			}

			capi.reconcileMachineDeploymentStatus(context.Background(), logr.Discard(), tc.machineDeployment, templateCR)

			g.Expect(nodePool.Status.Replicas).To(Equal(tc.expectedReplicas))
			g.Expect(nodePool.Status.Version).To(Equal(tc.expectedVersion))

			if tc.expectedConfigAnnotation {
				g.Expect(nodePool.Annotations).To(HaveKey(nodePoolAnnotationCurrentConfig))
			}
			if tc.expectedTemplateAnnotation {
				g.Expect(nodePool.Annotations).To(HaveKeyWithValue(
					nodePoolAnnotationPlatformMachineTemplate, "template-name",
				))
			}

			if tc.expectedReadyConditionSet {
				readyCond := FindStatusCondition(nodePool.Status.Conditions, hyperv1.NodePoolReadyConditionType)
				g.Expect(readyCond).ToNot(BeNil())
				g.Expect(readyCond.Status).To(Equal(tc.expectedReadyConditionStatus))
			}
		})
	}
}

// Gate-ON: reconcileMachineDeploymentStatus / reconcileMachineSetStatus report the target version
// only once the propagation hold has lifted (the payload for the current spec is published), and
// never maintain the legacy rollout-hash annotations — the consumer-path conditions derive from the
// IgnitionPayload instead, and those hashes are computed over a degraded input set on this path.
//
//nolint:hypershiftlinter // testfuncstructure: covers both status reporters (reconcileMachineDeploymentStatus and reconcileMachineSetStatus) with one shared consumer-path fixture
func TestReconcileStatusConsumerPath(t *testing.T) {
	completeMD := func() *capiv1.MachineDeployment {
		return &capiv1.MachineDeployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-md",
				Generation:  1,
				Annotations: map[string]string{capiv1.RevisionAnnotation: "1"},
			},
			Spec: capiv1.MachineDeploymentSpec{Replicas: ptr.To[int32](3)},
			Status: capiv1.MachineDeploymentStatus{
				Replicas:           ptr.To[int32](3),
				UpToDateReplicas:   ptr.To[int32](3),
				ReadyReplicas:      ptr.To[int32](3),
				AvailableReplicas:  ptr.To[int32](3),
				ObservedGeneration: 1,
			},
		}
	}
	matchingMS := func(md *capiv1.MachineDeployment) *capiv1.MachineSet {
		return &capiv1.MachineSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-ms",
				Namespace: "cp-ns",
				Labels:    map[string]string{capiv1.MachineDeploymentNameLabel: md.Name},
				Annotations: map[string]string{
					capiv1.RevisionAnnotation: md.Annotations[capiv1.RevisionAnnotation],
				},
			},
			Status: capiv1.MachineSetStatus{
				Replicas:          md.Status.Replicas,
				AvailableReplicas: md.Status.AvailableReplicas,
			},
		}
	}
	newConsumerCAPI := func(override string) (*CAPI, *hyperv1.NodePool, *capiv1.MachineDeployment) {
		nodePool := &hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{Name: "test-np", Namespace: "test-ns", Annotations: map[string]string{}},
			Status:     hyperv1.NodePoolStatus{Version: "4.16.0"},
		}
		md := completeMD()
		fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(matchingMS(md)).Build()
		cg := &ConfigGenerator{
			Client:                fakeClient,
			nodePool:              nodePool,
			controlplaneNamespace: "cp-ns",
			rolloutConfig: &rolloutConfig{
				releaseImage: &releaseinfo.ReleaseImage{
					ImageStream: &imageapi.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: "4.17.0"}},
				},
			},
		}
		return &CAPI{
			Token:                         &Token{ConfigGenerator: cg},
			ignitionPayloadConsumerActive: true,
			userDataSecretNameOverride:    override,
		}, nodePool, md
	}
	templateCR := &capiaws.AWSMachineTemplate{ObjectMeta: metav1.ObjectMeta{Name: "template-name"}}

	t.Run("holds the version report while the payload for the current spec is pending", func(t *testing.T) {
		g := NewWithT(t)
		capi, nodePool, md := newConsumerCAPI("") // no payload published yet
		capi.reconcileMachineDeploymentStatus(context.Background(), logr.Discard(), md, templateCR)
		g.Expect(nodePool.Status.Version).To(Equal("4.16.0"),
			"the workload template still runs the old version; reporting the target would be a lie")
		g.Expect(nodePool.Status.Replicas).To(Equal(int32(3)), "status bubbling keeps working during the wait")
		g.Expect(nodePool.Annotations).ToNot(HaveKey(nodePoolAnnotationCurrentRolloutConfig))
		g.Expect(nodePool.Annotations).ToNot(HaveKey(nodePoolAnnotationCurrentConfigVersion))
	})

	t.Run("reports the version once the payload is published, without legacy hash annotations", func(t *testing.T) {
		g := NewWithT(t)
		capi, nodePool, md := newConsumerCAPI("np-1-2")
		capi.reconcileMachineDeploymentStatus(context.Background(), logr.Discard(), md, templateCR)
		g.Expect(nodePool.Status.Version).To(Equal("4.17.0"))
		g.Expect(nodePool.Annotations).ToNot(HaveKey(nodePoolAnnotationCurrentRolloutConfig))
		g.Expect(nodePool.Annotations).ToNot(HaveKey(nodePoolAnnotationCurrentConfig))
		g.Expect(nodePool.Annotations).ToNot(HaveKey(nodePoolAnnotationCurrentConfigVersion))
		g.Expect(nodePool.Annotations).To(HaveKeyWithValue(nodePoolAnnotationPlatformMachineTemplate, "template-name"),
			"machine-template tracking is path-agnostic")
	})

	t.Run("the MachineSet status path reports the version without legacy hash annotations", func(t *testing.T) {
		g := NewWithT(t)
		capi, nodePool, _ := newConsumerCAPI("np-1-2")
		ms := &capiv1.MachineSet{
			ObjectMeta: metav1.ObjectMeta{Name: "test-ms", Namespace: "cp-ns"},
			Spec: capiv1.MachineSetSpec{Template: capiv1.MachineTemplateSpec{Spec: capiv1.MachineSpec{
				Bootstrap:         capiv1.Bootstrap{DataSecretName: ptr.To("np-1-2")},
				InfrastructureRef: capiv1.ContractVersionedObjectReference{Name: "template-name"},
				Version:           "4.17.0",
			}}},
		}
		capi.reconcileMachineSetStatus(logr.Discard(), ms, templateCR)
		g.Expect(nodePool.Status.Version).To(Equal("4.17.0"))
		g.Expect(nodePool.Annotations).ToNot(HaveKey(nodePoolAnnotationCurrentRolloutConfig))
		g.Expect(nodePool.Annotations).ToNot(HaveKey(nodePoolAnnotationCurrentConfigVersion))
		g.Expect(nodePool.Annotations).To(HaveKeyWithValue(nodePoolAnnotationPlatformMachineTemplate, "template-name"))
	})
}

func TestReconcileMachineSetStatus(t *testing.T) {
	testReconcileStatusAfterReversion(t, hyperv1.UpgradeTypeInPlace)
	testReconcileStatusWithoutBootstrap(t, hyperv1.UpgradeTypeInPlace)

	testCases := []struct {
		name                              string
		nodePoolVersion                   string
		nodePoolAnnotations               map[string]string
		templateName                      string
		expectedVersion                   string
		expectedRolloutConfigUpdated      bool
		expectedConfigAnnotationUpdated   bool
		expectedTemplateAnnotationUpdated bool
	}{
		{
			name:            "When version and rollout config both change, it should update all annotations",
			nodePoolVersion: "4.16.0",
			nodePoolAnnotations: map[string]string{
				nodePoolAnnotationCurrentRolloutConfig: "old-rollout-hash",
			},
			templateName:                      "new-template",
			expectedVersion:                   "4.17.0",
			expectedRolloutConfigUpdated:      true,
			expectedConfigAnnotationUpdated:   true,
			expectedTemplateAnnotationUpdated: true,
		},
		{
			name:            "When only rollout config changes, it should update config annotations but not version",
			nodePoolVersion: "4.17.0",
			nodePoolAnnotations: map[string]string{
				nodePoolAnnotationCurrentRolloutConfig: "old-rollout-hash",
			},
			templateName:                      "same-template",
			expectedVersion:                   "4.17.0",
			expectedRolloutConfigUpdated:      true,
			expectedConfigAnnotationUpdated:   true,
			expectedTemplateAnnotationUpdated: false,
		},
		{
			name:            "When only machine template changes, it should update template annotation but not config annotations",
			nodePoolVersion: "4.17.0",
			nodePoolAnnotations: map[string]string{
				nodePoolAnnotationPlatformMachineTemplate: "old-template",
				nodePoolAnnotationCurrentRolloutConfig:    "SEED_ROLLOUT_HASH",
			},
			templateName:                      "new-template",
			expectedVersion:                   "4.17.0",
			expectedRolloutConfigUpdated:      false,
			expectedConfigAnnotationUpdated:   false,
			expectedTemplateAnnotationUpdated: true,
		},
		{
			name:            "When nothing changes, it should not update any annotations",
			nodePoolVersion: "4.17.0",
			nodePoolAnnotations: map[string]string{
				nodePoolAnnotationPlatformMachineTemplate: "same-template",
				nodePoolAnnotationCurrentRolloutConfig:    "SEED_ROLLOUT_HASH",
			},
			templateName:                      "same-template",
			expectedVersion:                   "4.17.0",
			expectedRolloutConfigUpdated:      false,
			expectedConfigAnnotationUpdated:   false,
			expectedTemplateAnnotationUpdated: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			nodePool := &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-np",
					Namespace:   "test-ns",
					Annotations: tc.nodePoolAnnotations,
				},
				Status: hyperv1.NodePoolStatus{
					Version: tc.nodePoolVersion,
				},
			}

			capi := &CAPI{
				Token: &Token{
					ConfigGenerator: &ConfigGenerator{
						nodePool:              nodePool,
						controlplaneNamespace: "cp-ns",
						rolloutConfig: &rolloutConfig{
							releaseImage: &releaseinfo.ReleaseImage{
								ImageStream: &imageapi.ImageStream{
									ObjectMeta: metav1.ObjectMeta{
										Name: "4.17.0",
									},
								},
							},
						},
					},
				},
			}

			// Replace sentinel with the actual computed rollout hash.
			if nodePool.Annotations[nodePoolAnnotationCurrentRolloutConfig] == "SEED_ROLLOUT_HASH" {
				nodePool.Annotations[nodePoolAnnotationCurrentRolloutConfig] = capi.RolloutHashWithoutVersion()
			}

			templateCR := &capiaws.AWSMachineTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name: tc.templateName,
				},
			}

			// A steady workload references the hash already recorded as completed.
			if !tc.expectedConfigAnnotationUpdated {
				nodePool.Annotations[nodePoolAnnotationCurrentConfigVersion] = capi.Hash()
			}
			// Capture pre-call state for config annotations.
			oldConfigAnnotation := nodePool.Annotations[nodePoolAnnotationCurrentConfig]
			oldConfigVersionAnnotation := nodePool.Annotations[nodePoolAnnotationCurrentConfigVersion]

			ms := &capiv1.MachineSet{
				Spec: capiv1.MachineSetSpec{
					Template: capiv1.MachineTemplateSpec{
						Spec: capiv1.MachineSpec{
							Bootstrap: capiv1.Bootstrap{
								DataSecretName: ptr.To(fmt.Sprintf("user-data-test-np-%s", capi.Hash())),
							},
						},
					},
				},
			}

			capi.reconcileMachineSetStatus(logr.Discard(), ms, templateCR)

			g.Expect(nodePool.Status.Version).To(Equal(tc.expectedVersion))

			if tc.expectedRolloutConfigUpdated {
				g.Expect(nodePool.Annotations[nodePoolAnnotationCurrentRolloutConfig]).To(Equal(capi.RolloutHashWithoutVersion()))
			}

			if tc.expectedConfigAnnotationUpdated {
				g.Expect(nodePool.Annotations[nodePoolAnnotationCurrentConfig]).To(Equal(capi.HashWithoutVersion()))
				g.Expect(nodePool.Annotations[nodePoolAnnotationCurrentConfigVersion]).To(Equal(capi.Hash()))
			} else {
				g.Expect(nodePool.Annotations[nodePoolAnnotationCurrentConfig]).To(Equal(oldConfigAnnotation),
					"currentConfig annotation should not be updated when neither version nor rollout config changed")
				g.Expect(nodePool.Annotations[nodePoolAnnotationCurrentConfigVersion]).To(Equal(oldConfigVersionAnnotation),
					"currentConfigVersion annotation should not be updated when neither version nor rollout config changed")
			}

			if tc.expectedTemplateAnnotationUpdated {
				g.Expect(nodePool.Annotations[nodePoolAnnotationPlatformMachineTemplate]).To(Equal(tc.templateName))
			}
		})
	}

	t.Run("When management-side content changes but rollout config is current, it should not update config annotations", func(t *testing.T) {
		g := NewWithT(t)

		rc := &rolloutConfig{
			rolloutMcoRawConfig:       "user-config",
			pullSecretName:            "pull",
			additionalTrustBundleName: "trust",
			rolloutGlobalConfig:       "global",
			mcoRawConfig:              "old-haproxy\n---\nuser-config",
			haproxyRawConfig:          "old-haproxy",
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &imageapi.ImageStream{
					ObjectMeta: metav1.ObjectMeta{Name: "4.17.0"},
				},
			},
		}
		cg := &ConfigGenerator{rolloutConfig: rc, controlplaneNamespace: "cp-ns"}

		nodePool := &hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-np",
				Namespace: "test-ns",
				Annotations: map[string]string{
					nodePoolAnnotationCurrentRolloutConfig:    cg.RolloutHashWithoutVersion(),
					nodePoolAnnotationCurrentConfig:           "old-config-hash",
					nodePoolAnnotationCurrentConfigVersion:    cg.Hash(),
					nodePoolAnnotationPlatformMachineTemplate: "same-template",
				},
			},
			Status: hyperv1.NodePoolStatus{
				Version: "4.17.0",
			},
		}
		cg.nodePool = nodePool
		completedHash := cg.Hash()

		// Simulate management-side change.
		rc.haproxyRawConfig = "new-haproxy-image-digest"
		rc.mcoRawConfig = "new-haproxy-image-digest\n---\nuser-config"

		g.Expect(cg.RolloutHashWithoutVersion()).To(Equal(nodePool.Annotations[nodePoolAnnotationCurrentRolloutConfig]),
			"rollout hash should be unchanged by management-side content")

		capi := &CAPI{Token: &Token{ConfigGenerator: cg}}

		templateCR := &capiaws.AWSMachineTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "same-template"},
		}

		ms := &capiv1.MachineSet{
			Spec: capiv1.MachineSetSpec{
				Template: capiv1.MachineTemplateSpec{
					Spec: capiv1.MachineSpec{
						Bootstrap: capiv1.Bootstrap{
							DataSecretName: ptr.To("user-data-test-np-" + completedHash),
						},
					},
				},
			},
		}
		capi.reconcileMachineSetStatus(logr.Discard(), ms, templateCR)

		g.Expect(nodePool.Annotations[nodePoolAnnotationCurrentConfig]).To(Equal("old-config-hash"),
			"currentConfig should not be updated for management-side-only changes")
		g.Expect(nodePool.Annotations[nodePoolAnnotationCurrentConfigVersion]).To(Equal(completedHash),
			"currentConfigVersion should not be updated for management-side-only changes")
	})
}

func TestPropagateLabelsAndTaintsToMachines(t *testing.T) {
	testCases := []struct {
		name             string
		nodePool         *hyperv1.NodePool
		machines         []capiv1.Machine
		expectLabels     map[string]string
		expectTaintsJSON string
	}{
		{
			name: "When NodePool has labels and taints on AWS platform, it should propagate them to owned machines with globalPS label",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-np",
					Namespace: "test-ns",
				},
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
					},
					NodeLabels: map[string]string{
						"custom-label": "custom-value",
					},
					Taints: []hyperv1.Taint{
						{Key: "key1", Value: "val1", Effect: "NoSchedule"},
					},
				},
			},
			machines: []capiv1.Machine{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "machine-1",
						Namespace: "cp-ns",
						Annotations: map[string]string{
							nodePoolAnnotation: "test-ns/test-np",
						},
					},
				},
			},
			expectLabels: map[string]string{
				"managed.hypershift.openshift.io.custom-label":                                      "custom-value",
				"managed.hypershift.openshift.io.hypershift.openshift.io/nodepool-globalps-enabled": "true",
			},
			expectTaintsJSON: `[{"key":"key1","value":"val1","effect":"NoSchedule"}]`,
		},
		{
			name: "When NodePool is on KubeVirt platform, it should propagate labels but not globalPS label",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-np",
					Namespace: "test-ns",
				},
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.KubevirtPlatform,
					},
					NodeLabels: map[string]string{
						"my-label": "my-value",
					},
				},
			},
			machines: []capiv1.Machine{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "machine-1",
						Namespace: "cp-ns",
						Annotations: map[string]string{
							nodePoolAnnotation: "test-ns/test-np",
						},
					},
				},
			},
			expectLabels: map[string]string{
				"managed.hypershift.openshift.io.my-label": "my-value",
			},
		},
		{
			name: "When machine does not belong to the NodePool, it should not be modified",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-np",
					Namespace: "test-ns",
				},
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
					},
					NodeLabels: map[string]string{
						"custom-label": "custom-value",
					},
				},
			},
			machines: []capiv1.Machine{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "other-machine",
						Namespace: "cp-ns",
						Annotations: map[string]string{
							nodePoolAnnotation: "other-ns/other-np",
						},
					},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			var objects []client.Object
			for i := range tc.machines {
				objects = append(objects, &tc.machines[i])
			}

			c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objects...).Build()

			capi := &CAPI{
				Token: &Token{
					ConfigGenerator: &ConfigGenerator{
						Client:   c,
						nodePool: tc.nodePool,
					},
				},
			}

			md := &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "cp-ns",
				},
			}

			err := capi.propagateLabelsAndTaintsToMachines(t.Context(), logr.Discard(), md)
			g.Expect(err).ToNot(HaveOccurred())

			// Check machines that belong to the NodePool.
			machineList := &capiv1.MachineList{}
			g.Expect(c.List(t.Context(), machineList, client.InNamespace("cp-ns"))).To(Succeed())

			npKey := client.ObjectKeyFromObject(tc.nodePool).String()
			for _, m := range machineList.Items {
				if m.Annotations[nodePoolAnnotation] != npKey {
					// Machine doesn't belong to this NodePool - should have no managed labels.
					for k := range m.Labels {
						g.Expect(k).ToNot(HavePrefix(labelManagedPrefix))
					}
					continue
				}

				for k, v := range tc.expectLabels {
					g.Expect(m.Labels).To(HaveKeyWithValue(k, v))
				}

				if tc.expectTaintsJSON != "" {
					g.Expect(m.Annotations).To(HaveKeyWithValue(nodePoolAnnotationTaints, tc.expectTaintsJSON))
				}
			}
		})
	}

	raceNodePool := &hyperv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-np",
			Namespace: "test-ns",
		},
		Spec: hyperv1.NodePoolSpec{
			Platform: hyperv1.NodePoolPlatform{
				Type: hyperv1.AWSPlatform,
			},
			NodeLabels: map[string]string{
				"custom-label": "custom-value",
			},
			Taints: []hyperv1.Taint{
				{Key: "key1", Value: "val1", Effect: "NoSchedule"},
			},
		},
	}
	desiredLabels := map[string]string{
		"managed.hypershift.openshift.io.custom-label":                                      "custom-value",
		"managed.hypershift.openshift.io.hypershift.openshift.io/nodepool-globalps-enabled": "true",
	}
	desiredTaintsJSON := `[{"key":"key1","value":"val1","effect":"NoSchedule"}]`
	newMachine := func(name, nodePoolKey string, mutate ...func(*capiv1.Machine)) *capiv1.Machine {
		m := &capiv1.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "cp-ns",
				Annotations: map[string]string{
					nodePoolAnnotation: nodePoolKey,
				},
			},
		}
		for _, f := range mutate {
			f(m)
		}
		return m
	}
	newRaceCAPI := func(c client.Client, nodePool *hyperv1.NodePool) *CAPI {
		return &CAPI{
			Token: &Token{
				ConfigGenerator: &ConfigGenerator{
					Client:   c,
					nodePool: nodePool,
				},
			},
		}
	}
	md := &capiv1.MachineDeployment{ObjectMeta: metav1.ObjectMeta{Namespace: "cp-ns"}}

	t.Run("When an owned Machine is deleted after it is listed, it should skip it without creating it and still update later Machines", func(t *testing.T) {
		g := NewWithT(t)

		victim := newMachine("machine-a", "test-ns/test-np")
		later := newMachine("machine-b", "test-ns/test-np", func(m *capiv1.Machine) {
			m.Labels = map[string]string{
				"team": "infra",
				"managed.hypershift.openshift.io.old-label": "old-value",
			}
			m.Annotations["example.com/keep"] = "yes"
			m.Spec.ClusterName = "test-cluster"
			m.Spec.ProviderID = "aws:///us-east-1a/i-0123456789abcdef0"
		})
		upToDate := newMachine("machine-c-uptodate", "test-ns/test-np", func(m *capiv1.Machine) {
			m.Labels = maps.Clone(desiredLabels)
			m.Annotations[nodePoolAnnotationTaints] = desiredTaintsJSON
		})
		other := newMachine("machine-other", "other-ns/other-np", func(m *capiv1.Machine) {
			m.Labels = map[string]string{"team": "other"}
		})
		rc := newPropagationRaceClient(t, []client.Object{victim, later, upToDate, other}, victim, nil, nil)
		before := map[string]*capiv1.Machine{}
		for _, name := range []string{upToDate.Name, other.Name} {
			m := &capiv1.Machine{}
			g.Expect(rc.Get(t.Context(), client.ObjectKey{Namespace: "cp-ns", Name: name}, m)).To(Succeed())
			before[name] = m
		}

		err := newRaceCAPI(rc, raceNodePool).propagateLabelsAndTaintsToMachines(t.Context(), logr.Discard(), md)
		g.Expect(err).ToNot(HaveOccurred())

		g.Expect(rc.creates).To(BeEmpty(), "a Machine deleted after List must never be created")
		g.Expect(rc.updates).To(BeEmpty(), "Machines must only be patched")
		g.Expect(rc.patches).To(ConsistOf("machine-a", "machine-b"))

		err = rc.Get(t.Context(), client.ObjectKeyFromObject(victim), &capiv1.Machine{})
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "deleted Machine must stay deleted, got %v", err)

		got := &capiv1.Machine{}
		g.Expect(rc.Get(t.Context(), client.ObjectKeyFromObject(later), got)).To(Succeed())
		for k, v := range desiredLabels {
			g.Expect(got.Labels).To(HaveKeyWithValue(k, v))
		}
		g.Expect(got.Labels).To(HaveKeyWithValue("team", "infra"))
		g.Expect(got.Labels).To(HaveKeyWithValue("managed.hypershift.openshift.io.old-label", "old-value"))
		g.Expect(got.Annotations).To(HaveKeyWithValue(nodePoolAnnotationTaints, desiredTaintsJSON))
		g.Expect(got.Annotations).To(HaveKeyWithValue("example.com/keep", "yes"))
		g.Expect(got.Annotations).To(HaveKeyWithValue(nodePoolAnnotation, "test-ns/test-np"))
		g.Expect(got.Spec.ClusterName).To(Equal("test-cluster"))
		g.Expect(got.Spec.ProviderID).To(Equal("aws:///us-east-1a/i-0123456789abcdef0"))

		for name, want := range before {
			m := &capiv1.Machine{}
			g.Expect(rc.Get(t.Context(), client.ObjectKey{Namespace: "cp-ns", Name: name}, m)).To(Succeed())
			g.Expect(m.ResourceVersion).To(Equal(want.ResourceVersion), "Machine %s must not be written", name)
			g.Expect(m.Labels).To(Equal(want.Labels))
			g.Expect(m.Annotations).To(Equal(want.Annotations))
		}
	})

	t.Run("When patching owned Machines fails with non-NotFound errors, it should aggregate every failure and continue with remaining Machines", func(t *testing.T) {
		g := NewWithT(t)

		errA := apierrors.NewInternalError(errors.New("injected failure for machine-a"))
		errD := apierrors.NewServiceUnavailable("injected failure for machine-d")
		victim := newMachine("machine-b", "test-ns/test-np")
		objects := []client.Object{
			newMachine("machine-a", "test-ns/test-np"),
			victim,
			newMachine("machine-c", "test-ns/test-np"),
			newMachine("machine-d", "test-ns/test-np"),
		}
		rc := newPropagationRaceClient(t, objects, victim, map[string]error{"machine-a": errA, "machine-d": errD}, nil)

		err := newRaceCAPI(rc, raceNodePool).propagateLabelsAndTaintsToMachines(t.Context(), logr.Discard(), md)
		g.Expect(err).To(HaveOccurred())
		g.Expect(errors.Is(err, errA)).To(BeTrue(), "aggregate must retain the machine-a failure: %v", err)
		g.Expect(errors.Is(err, errD)).To(BeTrue(), "aggregate must retain the machine-d failure: %v", err)
		g.Expect(err.Error()).To(ContainSubstring(`"cp-ns/machine-a"`))
		g.Expect(err.Error()).To(ContainSubstring(`"cp-ns/machine-d"`))
		g.Expect(err.Error()).ToNot(ContainSubstring("machine-b"), "NotFound must not be reported as a failure")

		g.Expect(rc.creates).To(BeEmpty(), "a Machine deleted after List must never be created")
		g.Expect(rc.updates).To(BeEmpty(), "Machines must only be patched")
		g.Expect(rc.patches).To(ConsistOf("machine-a", "machine-b", "machine-c", "machine-d"))

		got := &capiv1.Machine{}
		g.Expect(rc.Get(t.Context(), client.ObjectKey{Namespace: "cp-ns", Name: "machine-c"}, got)).To(Succeed())
		for k, v := range desiredLabels {
			g.Expect(got.Labels).To(HaveKeyWithValue(k, v))
		}
		g.Expect(got.Annotations).To(HaveKeyWithValue(nodePoolAnnotationTaints, desiredTaintsJSON))
	})

	t.Run("When an owned Machine without labels already has the NodePool taints annotation, it should not patch it", func(t *testing.T) {
		g := NewWithT(t)

		// A NodePool without node labels on a platform without the global pull
		// secret label only sets the taints annotation; a nil label map must be
		// treated as equal to the empty map the propagation initializes.
		nodePool := raceNodePool.DeepCopy()
		nodePool.Spec.Platform.Type = hyperv1.KubevirtPlatform
		nodePool.Spec.NodeLabels = nil
		nodePool.Spec.Taints = nil
		upToDate := newMachine("machine-a", "test-ns/test-np", func(m *capiv1.Machine) {
			m.Annotations[nodePoolAnnotationTaints] = "null"
		})
		rc := newPropagationRaceClient(t, []client.Object{upToDate}, nil, nil, nil)
		before := &capiv1.Machine{}
		g.Expect(rc.Get(t.Context(), client.ObjectKeyFromObject(upToDate), before)).To(Succeed())
		g.Expect(before.Labels).To(BeNil())

		err := newRaceCAPI(rc, nodePool).propagateLabelsAndTaintsToMachines(t.Context(), logr.Discard(), md)
		g.Expect(err).ToNot(HaveOccurred())

		g.Expect(rc.creates).To(BeEmpty())
		g.Expect(rc.updates).To(BeEmpty())
		g.Expect(rc.patches).To(BeEmpty(), "an up-to-date Machine must not be patched")
		got := &capiv1.Machine{}
		g.Expect(rc.Get(t.Context(), client.ObjectKeyFromObject(upToDate), got)).To(Succeed())
		g.Expect(got.ResourceVersion).To(Equal(before.ResourceVersion))
	})

	t.Run("When listing Machines fails, it should return the error without writing any Machine", func(t *testing.T) {
		g := NewWithT(t)

		listErr := apierrors.NewServiceUnavailable("injected list failure")
		rc := newPropagationRaceClient(t, []client.Object{newMachine("machine-a", "test-ns/test-np")}, nil, nil, listErr)

		err := newRaceCAPI(rc, raceNodePool).propagateLabelsAndTaintsToMachines(t.Context(), logr.Discard(), md)
		g.Expect(errors.Is(err, listErr)).To(BeTrue(), "expected the list error, got %v", err)

		g.Expect(rc.creates).To(BeEmpty())
		g.Expect(rc.updates).To(BeEmpty())
		g.Expect(rc.patches).To(BeEmpty())
	})
}

// propagationRaceClient is a fake client that records the writes issued by
// propagation loops so tests can assert that listed objects are only patched.
type propagationRaceClient struct {
	client.WithWatch
	creates []string
	updates []string
	patches []string
}

// newPropagationRaceClient returns a fake client seeded with objects. When victim
// is set, the first List deletes it from the backing store after reading it and
// returns it as the first item, deterministically simulating an object that is
// deleted between List and the following write. Patch returns patchErrors[name]
// for the named objects instead of patching them, and List returns listErr when
// set. Create, Update and Patch calls are recorded by object name; Create always
// fails so that a deleted object can never be resurrected by the code under test.
func newPropagationRaceClient(t *testing.T, objects []client.Object, victim client.Object, patchErrors map[string]error, listErr error) *propagationRaceClient {
	t.Helper()
	rc := &propagationRaceClient{}
	victimDeleted := false
	victimFirst := func(a, b string) int {
		switch {
		case a == b:
			return 0
		case a == victim.GetName():
			return -1
		case b == victim.GetName():
			return 1
		}
		return strings.Compare(a, b)
	}
	rc.WithWatch = fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if listErr != nil {
				return listErr
			}
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if victim == nil || victimDeleted {
				return nil
			}
			if err := c.Delete(ctx, victim); err != nil {
				return fmt.Errorf("failed to delete %s after List: %w", victim.GetName(), err)
			}
			victimDeleted = true
			switch l := list.(type) {
			case *capiv1.MachineList:
				slices.SortStableFunc(l.Items, func(a, b capiv1.Machine) int { return victimFirst(a.Name, b.Name) })
			case *capiaws.AWSMachineList:
				slices.SortStableFunc(l.Items, func(a, b capiaws.AWSMachine) int { return victimFirst(a.Name, b.Name) })
			default:
				return fmt.Errorf("unsupported list type %T", list)
			}
			return nil
		},
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			rc.creates = append(rc.creates, obj.GetName())
			return fmt.Errorf("unexpected Create for %s", obj.GetName())
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			rc.updates = append(rc.updates, obj.GetName())
			return c.Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			rc.patches = append(rc.patches, obj.GetName())
			if err, ok := patchErrors[obj.GetName()]; ok {
				return err
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	return rc
}

// TestPauseUnpauseCycle is a regression test for the interaction between pausing
// NodePools and the Cluster Autoscaler (OCPBUGS-78152 / CNTRLPLANE-3040).
//
// It verifies that:
//   - When a MachineDeployment/MachineSet is paused, the pause annotation is set
//   - When reconcileMachineDeployment/reconcileMachineSet runs after unpause, the
//     pause annotation is removed and autoscaler annotations are preserved
//   - setMachineDeploymentReplicas clamps replicas within [min, max] bounds regardless
//     of external modifications (e.g. CAS decrementing replicas while paused)
func TestPauseUnpauseCycle(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name              string
		upgradeType       hyperv1.UpgradeType
		platformType      hyperv1.PlatformType
		initialReplicas   int32
		autoscalingMin    int32
		autoscalingMax    int32
		replicasAtUnpause int32
		expectedReplicas  int32
	}{
		{
			name:              "When a paused MachineDeployment is unpaused it should remove the pause annotation and preserve replicas",
			upgradeType:       hyperv1.UpgradeTypeReplace,
			platformType:      hyperv1.AWSPlatform,
			initialReplicas:   4,
			autoscalingMin:    1,
			autoscalingMax:    4,
			replicasAtUnpause: 4,
			expectedReplicas:  4,
		},
		{
			name:              "When a paused MachineDeployment has replicas decremented to min it should keep replicas at min on unpause",
			upgradeType:       hyperv1.UpgradeTypeReplace,
			platformType:      hyperv1.AWSPlatform,
			initialReplicas:   4,
			autoscalingMin:    1,
			autoscalingMax:    4,
			replicasAtUnpause: 1,
			expectedReplicas:  1,
		},
		{
			name:              "When a paused MachineDeployment has replicas decremented below min it should clamp to min on unpause",
			upgradeType:       hyperv1.UpgradeTypeReplace,
			platformType:      hyperv1.AWSPlatform,
			initialReplicas:   4,
			autoscalingMin:    2,
			autoscalingMax:    4,
			replicasAtUnpause: 1,
			expectedReplicas:  2,
		},
		{
			name:              "When a paused MachineDeployment has replicas incremented above max it should clamp to max on unpause",
			upgradeType:       hyperv1.UpgradeTypeReplace,
			platformType:      hyperv1.AWSPlatform,
			initialReplicas:   4,
			autoscalingMin:    1,
			autoscalingMax:    4,
			replicasAtUnpause: 6,
			expectedReplicas:  4,
		},
		{
			name:              "When a paused MachineDeployment on AWS with min 0 it should allow scale to zero on unpause",
			upgradeType:       hyperv1.UpgradeTypeReplace,
			platformType:      hyperv1.AWSPlatform,
			initialReplicas:   4,
			autoscalingMin:    0,
			autoscalingMax:    4,
			replicasAtUnpause: 0,
			expectedReplicas:  0,
		},
		{
			name:              "When a paused MachineDeployment on non-AWS with min 0 it should clamp to effective min 1 on unpause",
			upgradeType:       hyperv1.UpgradeTypeReplace,
			platformType:      hyperv1.KubevirtPlatform,
			initialReplicas:   4,
			autoscalingMin:    0,
			autoscalingMax:    4,
			replicasAtUnpause: 0,
			expectedReplicas:  1,
		},
		{
			name:              "When a paused MachineSet is unpaused it should remove the pause annotation and preserve replicas",
			upgradeType:       hyperv1.UpgradeTypeInPlace,
			platformType:      hyperv1.AWSPlatform,
			initialReplicas:   4,
			autoscalingMin:    1,
			autoscalingMax:    4,
			replicasAtUnpause: 4,
			expectedReplicas:  4,
		},
		{
			name:              "When a paused MachineSet has replicas decremented below min it should clamp to min on unpause",
			upgradeType:       hyperv1.UpgradeTypeInPlace,
			platformType:      hyperv1.AWSPlatform,
			initialReplicas:   4,
			autoscalingMin:    2,
			autoscalingMax:    4,
			replicasAtUnpause: 1,
			expectedReplicas:  2,
		},
		{
			name:              "When a paused MachineSet has replicas incremented above max it should clamp to max on unpause",
			upgradeType:       hyperv1.UpgradeTypeInPlace,
			platformType:      hyperv1.AWSPlatform,
			initialReplicas:   4,
			autoscalingMin:    1,
			autoscalingMax:    4,
			replicasAtUnpause: 6,
			expectedReplicas:  4,
		},
		{
			name:              "When a paused MachineSet on AWS with min 0 it should allow scale to zero on unpause",
			upgradeType:       hyperv1.UpgradeTypeInPlace,
			platformType:      hyperv1.AWSPlatform,
			initialReplicas:   4,
			autoscalingMin:    0,
			autoscalingMax:    4,
			replicasAtUnpause: 0,
			expectedReplicas:  0,
		},
		{
			name:              "When a paused MachineSet on non-AWS with min 0 it should clamp to effective min 1 on unpause",
			upgradeType:       hyperv1.UpgradeTypeInPlace,
			platformType:      hyperv1.KubevirtPlatform,
			initialReplicas:   4,
			autoscalingMin:    0,
			autoscalingMax:    4,
			replicasAtUnpause: 0,
			expectedReplicas:  1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			nodePool := &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-nodepool",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.NodePoolSpec{
					ClusterName: "test-cluster",
					AutoScaling: &hyperv1.NodePoolAutoScaling{
						Min: ptr.To[int32](tc.autoscalingMin),
						Max: tc.autoscalingMax,
					},
					Management: hyperv1.NodePoolManagement{
						UpgradeType: tc.upgradeType,
						Replace: &hyperv1.ReplaceUpgrade{
							Strategy: hyperv1.UpgradeStrategyRollingUpdate,
							RollingUpdate: &hyperv1.RollingUpdate{
								MaxUnavailable: ptr.To(intstr.FromInt(0)),
								MaxSurge:       ptr.To(intstr.FromInt(1)),
							},
						},
					},
					Platform: hyperv1.NodePoolPlatform{
						Type: tc.platformType,
					},
				},
			}
			if tc.platformType == hyperv1.AWSPlatform {
				nodePool.Spec.Platform.AWS = &hyperv1.AWSNodePoolPlatform{AMI: "test-ami"}
			}

			hostedCluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: tc.platformType,
					},
				},
			}
			if tc.platformType == hyperv1.AWSPlatform {
				hostedCluster.Spec.Platform.AWS = &hyperv1.AWSPlatformSpec{}
			}

			controlPlaneNamespace := "test-cp-namespace"
			c := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
			capiObj := &CAPI{
				Token: &Token{
					ConfigGenerator: &ConfigGenerator{
						nodePool:              nodePool,
						hostedCluster:         hostedCluster,
						controlplaneNamespace: controlPlaneNamespace,
						Client:                c,
						rolloutConfig: &rolloutConfig{
							releaseImage: &releaseinfo.ReleaseImage{
								ImageStream: &imageapi.ImageStream{
									ObjectMeta: metav1.ObjectMeta{
										Name: "target-version",
									},
								},
							},
						},
					},
					cpoCapabilities:        &CPOCapabilities{},
					CreateOrUpdateProvider: upsert.New(false),
				},
				capiClusterName: "test-cluster",
			}

			// Create MachineDeployment and MachineSet with initial replicas and autoscaler annotations.
			md := capiObj.machineDeployment()
			md.Spec.Replicas = ptr.To[int32](tc.initialReplicas)
			md.Annotations = map[string]string{
				autoscalerMinAnnotation: fmt.Sprintf("%d", tc.autoscalingMin),
				autoscalerMaxAnnotation: fmt.Sprintf("%d", tc.autoscalingMax),
			}
			g.Expect(c.Create(t.Context(), md)).To(Succeed())

			ms := capiObj.machineSet()
			ms.Spec.Replicas = ptr.To[int32](tc.initialReplicas)
			ms.Annotations = map[string]string{
				autoscalerMinAnnotation: fmt.Sprintf("%d", tc.autoscalingMin),
				autoscalerMaxAnnotation: fmt.Sprintf("%d", tc.autoscalingMax),
			}
			g.Expect(c.Create(t.Context(), ms)).To(Succeed())

			// Step 1: Pause.
			g.Expect(capiObj.Pause(t.Context())).To(Succeed())

			g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(md), md)).To(Succeed())
			g.Expect(md.Annotations).To(HaveKeyWithValue(capiv1.PausedAnnotation, "true"))

			g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(ms), ms)).To(Succeed())
			g.Expect(ms.Annotations).To(HaveKeyWithValue(capiv1.PausedAnnotation, "true"))

			// Step 2: Simulate replica drift while paused (e.g. CAS decrementing via Scale subresource).
			if tc.upgradeType == hyperv1.UpgradeTypeReplace {
				md.Spec.Replicas = ptr.To[int32](tc.replicasAtUnpause)
				g.Expect(c.Update(t.Context(), md)).To(Succeed())
			} else {
				ms.Spec.Replicas = ptr.To[int32](tc.replicasAtUnpause)
				g.Expect(c.Update(t.Context(), ms)).To(Succeed())
			}

			// Step 3: Unpause by calling the reconcile functions (simulates the NodePool controller
			// reconciling after PausedUntil expires, which calls capi.Reconcile()).
			log := ctrl.LoggerFrom(t.Context())
			template := &capiaws.AWSMachineTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: controlPlaneNamespace,
				},
			}

			// When the platform matches scaleFromZeroPlatform, effectiveMin=0 is allowed.
			// For platforms without scale-from-zero support, effectiveMin is clamped to 1.
			capiObj.scaleFromZeroPlatform = tc.platformType
			expectedMinAnnotation := tc.autoscalingMin
			if tc.autoscalingMin == 0 && tc.platformType == hyperv1.KubevirtPlatform {
				// Simulate no scale-from-zero provider configured for KubeVirt
				capiObj.scaleFromZeroPlatform = ""
				expectedMinAnnotation = 1
			}

			if tc.upgradeType == hyperv1.UpgradeTypeReplace {
				g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(md), md)).To(Succeed())
				g.Expect(capiObj.reconcileMachineDeployment(t.Context(), log, md, template)).To(Succeed())

				// Verify pause annotation removed.
				g.Expect(md.Annotations).NotTo(HaveKey(capiv1.PausedAnnotation))
				// Verify replicas clamped within autoscaler bounds.
				g.Expect(*md.Spec.Replicas).To(Equal(tc.expectedReplicas))
				// Verify autoscaler annotations preserved.
				g.Expect(md.Annotations).To(HaveKeyWithValue(autoscalerMinAnnotation, fmt.Sprintf("%d", expectedMinAnnotation)))
				g.Expect(md.Annotations).To(HaveKeyWithValue(autoscalerMaxAnnotation, fmt.Sprintf("%d", tc.autoscalingMax)))
			} else {
				g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(ms), ms)).To(Succeed())
				g.Expect(capiObj.reconcileMachineSet(t.Context(), ms, template)).To(Succeed())

				// Verify pause annotation removed.
				g.Expect(ms.Annotations).NotTo(HaveKey(capiv1.PausedAnnotation))
				// Verify replicas clamped within autoscaler bounds.
				g.Expect(*ms.Spec.Replicas).To(Equal(tc.expectedReplicas))
				// Verify autoscaler annotations preserved.
				g.Expect(ms.Annotations).To(HaveKeyWithValue(autoscalerMinAnnotation, fmt.Sprintf("%d", expectedMinAnnotation)))
				g.Expect(ms.Annotations).To(HaveKeyWithValue(autoscalerMaxAnnotation, fmt.Sprintf("%d", tc.autoscalingMax)))
			}
		})
	}
}

func TestNewCAPI(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name             string
		token            *Token
		capiClusterName  string
		expectedErrorMsg string
	}{
		{
			name:             "When token is nil, it should fail",
			token:            nil,
			capiClusterName:  "test-cluster",
			expectedErrorMsg: "token can not be nil",
		},
		{
			name: "When capiClusterName is empty, it should fail",
			token: &Token{
				ConfigGenerator: &ConfigGenerator{},
			},
			capiClusterName:  "",
			expectedErrorMsg: "capiClusterName can not be empty",
		},
		{
			name: "When valid parameters are provided, it should succeed",
			token: &Token{
				ConfigGenerator: &ConfigGenerator{},
			},
			capiClusterName:  "test-cluster",
			expectedErrorMsg: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			capi, err := newCAPI(tc.token, tc.capiClusterName)
			if tc.expectedErrorMsg != "" {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(Equal(tc.expectedErrorMsg))
				g.Expect(capi).To(BeNil())
			} else {
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(capi).NotTo(BeNil())
				g.Expect(capi.Token).To(BeEquivalentTo(tc.token))
				g.Expect(capi.capiClusterName).To(Equal(tc.capiClusterName))
			}
		})
	}
}

func TestMachineDeploymentComplete(t *testing.T) {
	two := int32(2)

	// A single MachineSet at the current revision, fully rolled out and available.
	// Used for test cases where the MachineSet state should not block completion.
	singleCurrentMS := []capiv1.MachineSet{
		{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{capiv1.RevisionAnnotation: "2"},
			},
			Status: capiv1.MachineSetStatus{
				Replicas:          ptr.To(int32(2)),
				AvailableReplicas: ptr.To(int32(2)),
			},
		},
	}

	testCases := []struct {
		name        string
		md          *capiv1.MachineDeployment
		machineSets []capiv1.MachineSet
		expected    bool
	}{
		{
			name: "When all status counters agree and the current MachineSet is fully rolled out, it should return true",
			md: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Generation:  2,
					Annotations: map[string]string{capiv1.RevisionAnnotation: "2"},
				},
				Spec: capiv1.MachineDeploymentSpec{Replicas: &two},
				Status: capiv1.MachineDeploymentStatus{
					Replicas:           ptr.To(int32(2)),
					UpToDateReplicas:   ptr.To(int32(2)),
					AvailableReplicas:  ptr.To(int32(2)),
					ObservedGeneration: 2,
				},
			},
			machineSets: singleCurrentMS,
			expected:    true,
		},
		{
			// CAPI >= 1.14 reports UpToDate=False for every Machine because it compares the kubelet
			// version against the OCP release version, leaving UpToDateReplicas at 0. The rollout is
			// still complete as long as the MachineSet finished rolling out.
			// See https://github.com/kubernetes-sigs/cluster-api/issues/14086.
			name: "When upToDateReplicas is zero but the current MachineSet is fully rolled out, it should return true",
			md: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Generation:  2,
					Annotations: map[string]string{capiv1.RevisionAnnotation: "2"},
				},
				Spec: capiv1.MachineDeploymentSpec{Replicas: &two},
				Status: capiv1.MachineDeploymentStatus{
					Replicas:           ptr.To(int32(2)),
					UpToDateReplicas:   ptr.To(int32(0)),
					AvailableReplicas:  ptr.To(int32(2)),
					ObservedGeneration: 2,
				},
			},
			machineSets: singleCurrentMS,
			expected:    true,
		},
		{
			name: "When upToDateReplicas is nil but the current MachineSet is fully rolled out, it should return true",
			md: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Generation:  2,
					Annotations: map[string]string{capiv1.RevisionAnnotation: "2"},
				},
				Spec: capiv1.MachineDeploymentSpec{Replicas: &two},
				Status: capiv1.MachineDeploymentStatus{
					Replicas:           ptr.To(int32(2)),
					AvailableReplicas:  ptr.To(int32(2)),
					ObservedGeneration: 2,
				},
			},
			machineSets: singleCurrentMS,
			expected:    true,
		},
		{
			name: "When the current MachineSet is not fully available, it should return false",
			md: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Generation:  2,
					Annotations: map[string]string{capiv1.RevisionAnnotation: "2"},
				},
				Spec: capiv1.MachineDeploymentSpec{Replicas: &two},
				Status: capiv1.MachineDeploymentStatus{
					Replicas:           ptr.To(int32(2)),
					AvailableReplicas:  ptr.To(int32(2)),
					ObservedGeneration: 2,
				},
			},
			machineSets: []capiv1.MachineSet{
				{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{capiv1.RevisionAnnotation: "2"},
					},
					Status: capiv1.MachineSetStatus{
						Replicas:          ptr.To(int32(2)),
						AvailableReplicas: ptr.To(int32(1)),
					},
				},
			},
			expected: false,
		},
		{
			name: "When the current MachineSet has fewer replicas than desired, it should return false",
			md: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Generation:  2,
					Annotations: map[string]string{capiv1.RevisionAnnotation: "2"},
				},
				Spec: capiv1.MachineDeploymentSpec{Replicas: &two},
				Status: capiv1.MachineDeploymentStatus{
					Replicas:           ptr.To(int32(2)),
					AvailableReplicas:  ptr.To(int32(2)),
					ObservedGeneration: 2,
				},
			},
			machineSets: []capiv1.MachineSet{
				{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{capiv1.RevisionAnnotation: "2"},
					},
					Status: capiv1.MachineSetStatus{
						Replicas:          ptr.To(int32(1)),
						AvailableReplicas: ptr.To(int32(2)),
					},
				},
			},
			expected: false,
		},
		{
			name: "When there is no MachineSet at the current revision, it should return false",
			md: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Generation:  2,
					Annotations: map[string]string{capiv1.RevisionAnnotation: "2"},
				},
				Spec: capiv1.MachineDeploymentSpec{Replicas: &two},
				Status: capiv1.MachineDeploymentStatus{
					Replicas:           ptr.To(int32(2)),
					AvailableReplicas:  ptr.To(int32(2)),
					ObservedGeneration: 2,
				},
			},
			machineSets: []capiv1.MachineSet{
				{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{capiv1.RevisionAnnotation: "1"},
					},
					Status: capiv1.MachineSetStatus{
						Replicas:          ptr.To(int32(0)),
						AvailableReplicas: ptr.To(int32(0)),
					},
				},
			},
			expected: false,
		},
		{
			name: "When the desired replicas are zero and nothing is running, it should return true",
			md: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Generation:  2,
					Annotations: map[string]string{capiv1.RevisionAnnotation: "2"},
				},
				Spec: capiv1.MachineDeploymentSpec{Replicas: ptr.To(int32(0))},
				Status: capiv1.MachineDeploymentStatus{
					Replicas:           ptr.To(int32(0)),
					AvailableReplicas:  ptr.To(int32(0)),
					ObservedGeneration: 2,
				},
			},
			machineSets: []capiv1.MachineSet{},
			expected:    true,
		},
		{
			name: "When counters look complete but old MachineSet still has replicas, it should return false",
			md: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Generation:  2,
					Annotations: map[string]string{capiv1.RevisionAnnotation: "2"},
				},
				Spec: capiv1.MachineDeploymentSpec{Replicas: &two},
				Status: capiv1.MachineDeploymentStatus{
					Replicas:           ptr.To(int32(2)),
					UpToDateReplicas:   ptr.To(int32(2)),
					AvailableReplicas:  ptr.To(int32(2)),
					ObservedGeneration: 2,
				},
			},
			machineSets: []capiv1.MachineSet{
				{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{capiv1.RevisionAnnotation: "1"},
					},
					Status: capiv1.MachineSetStatus{
						Replicas:          ptr.To(int32(2)),
						AvailableReplicas: ptr.To(int32(2)),
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{capiv1.RevisionAnnotation: "2"},
					},
					Status: capiv1.MachineSetStatus{
						Replicas:          ptr.To(int32(2)),
						AvailableReplicas: ptr.To(int32(2)),
					},
				},
			},
			expected: false,
		},
		{
			name: "When the MachineDeployment availableReplicas does not match spec, it should return false",
			md: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Generation:  2,
					Annotations: map[string]string{capiv1.RevisionAnnotation: "2"},
				},
				Spec: capiv1.MachineDeploymentSpec{Replicas: &two},
				Status: capiv1.MachineDeploymentStatus{
					Replicas:           ptr.To(int32(2)),
					UpToDateReplicas:   ptr.To(int32(2)),
					AvailableReplicas:  ptr.To(int32(1)),
					ObservedGeneration: 2,
				},
			},
			machineSets: singleCurrentMS,
			expected:    false,
		},
		{
			name: "When the MachineDeployment replicas does not match spec, it should return false",
			md: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Generation:  2,
					Annotations: map[string]string{capiv1.RevisionAnnotation: "2"},
				},
				Spec:   capiv1.MachineDeploymentSpec{Replicas: &two},
				Status: capiv1.MachineDeploymentStatus{Replicas: ptr.To(int32(3)), AvailableReplicas: ptr.To(int32(2)), ObservedGeneration: 2},
			},
			machineSets: singleCurrentMS,
			expected:    false,
		},
		{
			name: "When the MachineDeployment has not observed its current generation, it should return false",
			md: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Generation:  3,
					Annotations: map[string]string{capiv1.RevisionAnnotation: "2"},
				},
				Spec:   capiv1.MachineDeploymentSpec{Replicas: &two},
				Status: capiv1.MachineDeploymentStatus{Replicas: ptr.To(int32(2)), AvailableReplicas: ptr.To(int32(2)), ObservedGeneration: 2},
			},
			machineSets: singleCurrentMS,
			expected:    false,
		},
		{
			name: "When the MachineDeployment availableReplicas is nil, it should return false",
			md: &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Generation:  2,
					Annotations: map[string]string{capiv1.RevisionAnnotation: "2"},
				},
				Spec: capiv1.MachineDeploymentSpec{Replicas: &two},
				Status: capiv1.MachineDeploymentStatus{
					Replicas:           ptr.To(int32(2)),
					AvailableReplicas:  nil,
					UpToDateReplicas:   ptr.To(int32(2)),
					ObservedGeneration: 2,
				},
			},
			machineSets: singleCurrentMS,
			expected:    false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(MachineDeploymentComplete(tc.md, tc.machineSets)).To(Equal(tc.expected))
		})
	}
}

func TestReconcileMachineHealthCheckAnnotation(t *testing.T) {
	t.Parallel()
	t.Run("When reconcileMachineHealthCheck is called, it should set the nodePoolAnnotation on the MHC", func(t *testing.T) {
		g := NewWithT(t)
		np := &hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "nodepool"},
			Spec:       hyperv1.NodePoolSpec{ClusterName: "cluster"},
		}
		hc := &hyperv1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "cluster"}}
		capi := &CAPI{
			Token: &Token{
				ConfigGenerator: &ConfigGenerator{
					hostedCluster: hc,
					nodePool:      np,
				},
			},
			capiClusterName: "cluster",
		}
		mhc := &capiv1.MachineHealthCheck{}
		err := capi.reconcileMachineHealthCheck(t.Context(), mhc)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(mhc.Annotations).To(HaveKeyWithValue(nodePoolAnnotation, "ns/nodepool"))
	})
	t.Run("When reconcileSpotMachineHealthCheck is called, it should set the nodePoolAnnotation on the spot MHC", func(t *testing.T) {
		g := NewWithT(t)
		np := &hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "nodepool"},
			Spec:       hyperv1.NodePoolSpec{ClusterName: "cluster"},
		}
		hc := &hyperv1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "cluster"}}
		capi := &CAPI{
			Token: &Token{
				ConfigGenerator: &ConfigGenerator{
					hostedCluster: hc,
					nodePool:      np,
				},
			},
			capiClusterName: "cluster",
		}
		mhc := &capiv1.MachineHealthCheck{}
		err := capi.reconcileSpotMachineHealthCheck(t.Context(), mhc)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(mhc.Annotations).To(HaveKeyWithValue(nodePoolAnnotation, "ns/nodepool"))
	})
}

func TestMHCRemediationAllowedBubbledUpToReady(t *testing.T) {
	t.Parallel()

	mhcMessage := "Remediation is not allowed, the number of not started or unhealthy machines exceeds maxUnhealthy (total: 5, unhealthy: 3, maxUnhealthy: 2)"
	maxUnavailable := intstr.FromInt(0)
	maxSurge := intstr.FromInt(1)
	awsMachineTemplateName := "test-nodepool-28d5cf5a"
	capiClusterName := "infra-id"

	tests := []struct {
		name                string
		mhcConditions       []metav1.Condition
		expectedReadyStatus corev1.ConditionStatus
		expectedReadyReason string
		expectedMessage     string
	}{
		{
			name: "When MHC RemediationAllowed is False, it should set Ready to False with TooManyUnhealthy reason",
			mhcConditions: []metav1.Condition{
				{
					Type:    capiv1.MachineHealthCheckRemediationAllowedCondition,
					Status:  metav1.ConditionFalse,
					Reason:  capiv1.MachineHealthCheckTooManyUnhealthyReason,
					Message: mhcMessage,
				},
			},
			expectedReadyStatus: corev1.ConditionFalse,
			expectedReadyReason: capiv1.MachineHealthCheckTooManyUnhealthyReason,
			expectedMessage:     mhcMessage,
		},
		{
			name: "When MHC RemediationAllowed is True, it should not override Ready",
			mhcConditions: []metav1.Condition{
				{
					Type:   capiv1.MachineHealthCheckRemediationAllowedCondition,
					Status: metav1.ConditionTrue,
				},
			},
			expectedReadyStatus: corev1.ConditionTrue,
			expectedReadyReason: hyperv1.AsExpectedReason,
		},
		{
			name:                "When MHC has no RemediationAllowed condition, it should not override Ready",
			mhcConditions:       []metav1.Condition{},
			expectedReadyStatus: corev1.ConditionTrue,
			expectedReadyReason: hyperv1.AsExpectedReason,
		},
		{
			name: "When MHC RemediationAllowed is Unknown, it should not override Ready",
			mhcConditions: []metav1.Condition{
				{
					Type:   capiv1.MachineHealthCheckRemediationAllowedCondition,
					Status: metav1.ConditionUnknown,
				},
			},
			expectedReadyStatus: corev1.ConditionTrue,
			expectedReadyReason: hyperv1.AsExpectedReason,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			nodePool := &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-nodepool",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.NodePoolSpec{
					ClusterName: "test-cluster",
					Management: hyperv1.NodePoolManagement{
						UpgradeType: hyperv1.UpgradeTypeReplace,
						Replace: &hyperv1.ReplaceUpgrade{
							Strategy: hyperv1.UpgradeStrategyRollingUpdate,
							RollingUpdate: &hyperv1.RollingUpdate{
								MaxUnavailable: &maxUnavailable,
								MaxSurge:       &maxSurge,
							},
						},
						AutoRepair: true,
					},
					Replicas: ptr.To[int32](3),
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSNodePoolPlatform{
							AMI: "an-ami",
						},
					},
				},
				Status: hyperv1.NodePoolStatus{
					Conditions: []hyperv1.NodePoolCondition{
						{
							Type:   hyperv1.NodePoolReachedIgnitionEndpoint,
							Status: corev1.ConditionTrue,
						},
					},
				},
			}

			hostedCluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-namespace"},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS: &hyperv1.AWSPlatformSpec{
							CloudProviderConfig:         &hyperv1.AWSCloudProviderConfig{},
							ServiceEndpoints:            []hyperv1.AWSServiceEndpoint{},
							RolesRef:                    hyperv1.AWSRolesRef{},
							ResourceTags:                []hyperv1.AWSClusterResourceTag{},
							AdditionalAllowedPrincipals: []string{},
						},
					},
				},
			}

			controlplaneNamespace := manifests.HostedControlPlaneNamespace(hostedCluster.Namespace, hostedCluster.Name)

			// Build the CAPI struct first (without a client) so we can compute the
			// UserDataSecret name and pre-populate the MachineDeployment with matching
			// values. This prevents propagateVersionAndTemplate from returning early
			// and skipping reconcileMachineDeploymentStatus.
			capi := &CAPI{
				Token: &Token{
					ConfigGenerator: &ConfigGenerator{
						hostedCluster:         hostedCluster,
						nodePool:              nodePool,
						controlplaneNamespace: controlplaneNamespace,
						rolloutConfig: &rolloutConfig{
							releaseImage: &releaseinfo.ReleaseImage{
								ImageStream: &imageapi.ImageStream{
									ObjectMeta: metav1.ObjectMeta{
										Name: "target-version",
									},
								},
							},
						},
					},
					cpoCapabilities:        &CPOCapabilities{},
					CreateOrUpdateProvider: upsert.New(false),
				},
				capiClusterName: capiClusterName,
				ApplyProvider:   upsert.NewApplyProvider(false),
			}

			// Pre-create the MHC with the desired RemediationAllowed status condition.
			// CreateOrUpdate in Reconcile() will Get this object (loading the status),
			// then Update spec/annotations while preserving the status.
			existingMHC := &capiv1.MachineHealthCheck{
				ObjectMeta: metav1.ObjectMeta{
					Name:      nodePool.GetName(),
					Namespace: controlplaneNamespace,
				},
				Status: capiv1.MachineHealthCheckStatus{
					Conditions: tt.mhcConditions,
				},
			}

			// Pre-create a MachineDeployment with Ready=True in status and matching
			// DataSecretName/InfrastructureRef so that reconcileMachineDeploymentStatus
			// runs (propagateVersionAndTemplate returns false) and sets Ready=True on
			// the NodePool. This lets us verify that the RemediationAllowed check
			// either overrides Ready or leaves it intact.
			existingMD := &capiv1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      nodePool.GetName(),
					Namespace: controlplaneNamespace,
				},
				Spec: capiv1.MachineDeploymentSpec{
					Template: capiv1.MachineTemplateSpec{
						Spec: capiv1.MachineSpec{
							Bootstrap: capiv1.Bootstrap{
								DataSecretName: ptr.To(capi.UserDataSecret().Name),
							},
							InfrastructureRef: capiv1.ContractVersionedObjectReference{
								Name: awsMachineTemplateName,
							},
							Version: capi.Version(),
						},
					},
				},
				Status: capiv1.MachineDeploymentStatus{
					Conditions: []metav1.Condition{
						{
							Type:   capiv1.MachinesReadyCondition,
							Status: metav1.ConditionTrue,
						},
					},
				},
			}

			c := fake.NewClientBuilder().
				WithScheme(api.Scheme).
				WithObjects(nodePool, existingMHC, existingMD).
				WithObjects(
					&capiv1.MachineSet{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-machineset",
							Namespace: controlplaneNamespace,
							Annotations: map[string]string{
								nodePoolAnnotation: client.ObjectKeyFromObject(nodePool).String(),
							},
						},
						Spec: capiv1.MachineSetSpec{
							Template: capiv1.MachineTemplateSpec{
								Spec: capiv1.MachineSpec{
									InfrastructureRef: capiv1.ContractVersionedObjectReference{
										Kind:     "AWSMachineTemplate",
										APIGroup: "infrastructure.cluster.x-k8s.io",
										Name:     awsMachineTemplateName,
									},
								},
							},
						},
					},
					&capiaws.AWSMachineTemplate{
						ObjectMeta: metav1.ObjectMeta{
							Name:      awsMachineTemplateName,
							Namespace: controlplaneNamespace,
							Annotations: map[string]string{
								nodePoolAnnotation: client.ObjectKeyFromObject(nodePool).String(),
							},
						},
					},
				).
				Build()

			// Now set the client on the CAPI struct.
			capi.Client = c

			ctx := ctrl.LoggerInto(t.Context(), logr.Discard())
			err := capi.Reconcile(ctx)
			g.Expect(err).NotTo(HaveOccurred())

			readyCond := FindStatusCondition(nodePool.Status.Conditions, hyperv1.NodePoolReadyConditionType)
			g.Expect(readyCond).NotTo(BeNil())
			g.Expect(readyCond.Status).To(Equal(tt.expectedReadyStatus))
			g.Expect(readyCond.Reason).To(Equal(tt.expectedReadyReason))
			if tt.expectedMessage != "" {
				g.Expect(readyCond.Message).To(Equal(tt.expectedMessage))
			}
		})
	}
}

func TestMHCRemediationAllowedChangedPredicate(t *testing.T) {
	t.Parallel()

	pred := mhcRemediationAllowedChangedPredicate()

	tests := []struct {
		name     string
		oldConds []metav1.Condition
		newConds []metav1.Condition
		expected bool
	}{
		{
			name:     "When RemediationAllowed changes from True to False, it should trigger reconciliation",
			oldConds: []metav1.Condition{{Type: capiv1.MachineHealthCheckRemediationAllowedCondition, Status: metav1.ConditionTrue}},
			newConds: []metav1.Condition{{Type: capiv1.MachineHealthCheckRemediationAllowedCondition, Status: metav1.ConditionFalse}},
			expected: true,
		},
		{
			name:     "When RemediationAllowed changes from False to True, it should trigger reconciliation",
			oldConds: []metav1.Condition{{Type: capiv1.MachineHealthCheckRemediationAllowedCondition, Status: metav1.ConditionFalse}},
			newConds: []metav1.Condition{{Type: capiv1.MachineHealthCheckRemediationAllowedCondition, Status: metav1.ConditionTrue}},
			expected: true,
		},
		{
			name:     "When RemediationAllowed appears for the first time, it should trigger reconciliation",
			oldConds: []metav1.Condition{},
			newConds: []metav1.Condition{{Type: capiv1.MachineHealthCheckRemediationAllowedCondition, Status: metav1.ConditionTrue}},
			expected: true,
		},
		{
			name:     "When RemediationAllowed is removed, it should trigger reconciliation",
			oldConds: []metav1.Condition{{Type: capiv1.MachineHealthCheckRemediationAllowedCondition, Status: metav1.ConditionTrue}},
			newConds: []metav1.Condition{},
			expected: true,
		},
		{
			name:     "When RemediationAllowed status is unchanged but Reason changes, it should trigger reconciliation",
			oldConds: []metav1.Condition{{Type: capiv1.MachineHealthCheckRemediationAllowedCondition, Status: metav1.ConditionFalse, Reason: "ReasonA"}},
			newConds: []metav1.Condition{{Type: capiv1.MachineHealthCheckRemediationAllowedCondition, Status: metav1.ConditionFalse, Reason: "ReasonB"}},
			expected: true,
		},
		{
			name:     "When RemediationAllowed status is unchanged but Message changes, it should trigger reconciliation",
			oldConds: []metav1.Condition{{Type: capiv1.MachineHealthCheckRemediationAllowedCondition, Status: metav1.ConditionFalse, Reason: "TooManyUnhealthy", Message: "unhealthy: 3, maxUnhealthy: 2"}},
			newConds: []metav1.Condition{{Type: capiv1.MachineHealthCheckRemediationAllowedCondition, Status: metav1.ConditionFalse, Reason: "TooManyUnhealthy", Message: "unhealthy: 4, maxUnhealthy: 2"}},
			expected: true,
		},
		{
			name:     "When RemediationAllowed status and Reason and Message are all unchanged, it should not trigger reconciliation",
			oldConds: []metav1.Condition{{Type: capiv1.MachineHealthCheckRemediationAllowedCondition, Status: metav1.ConditionTrue}},
			newConds: []metav1.Condition{{Type: capiv1.MachineHealthCheckRemediationAllowedCondition, Status: metav1.ConditionTrue}},
			expected: false,
		},
		{
			name:     "When neither old nor new has RemediationAllowed, it should not trigger reconciliation",
			oldConds: []metav1.Condition{},
			newConds: []metav1.Condition{},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			e := event.UpdateEvent{
				ObjectOld: &capiv1.MachineHealthCheck{
					Status: capiv1.MachineHealthCheckStatus{Conditions: tt.oldConds},
				},
				ObjectNew: &capiv1.MachineHealthCheck{
					Status: capiv1.MachineHealthCheckStatus{Conditions: tt.newConds},
				},
			}
			g.Expect(pred.Update(e)).To(Equal(tt.expected))
		})
	}
}

func TestSweepInFlightMachines(t *testing.T) {
	const ns = "hcp-ns"
	nodePool := &hyperv1.NodePool{ObjectMeta: metav1.ObjectMeta{Namespace: "clusters", Name: "np-1"}}
	nodePoolKey := client.ObjectKeyFromObject(nodePool).String()

	cutoff := time.Now()
	old := metav1.NewTime(cutoff.Add(-time.Hour))
	recent := metav1.NewTime(cutoff.Add(time.Hour))

	machine := func(name, npAnnotation string, created metav1.Time, joined bool) *capiv1.Machine {
		m := &capiv1.Machine{ObjectMeta: metav1.ObjectMeta{
			Namespace:         ns,
			Name:              name,
			CreationTimestamp: created,
			Annotations:       map[string]string{nodePoolAnnotation: npAnnotation},
		}}
		if joined {
			m.Status.NodeRef = capiv1.MachineNodeReference{Name: "node-" + name}
		}
		return m
	}

	t.Run("sweeps only pre-cutoff unjoined Machines of this pool", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()

		// Only the not-yet-joined Machine of this pool created before the cutoff is swept.
		inflightOld := machine("inflight-old", nodePoolKey, old, false)    // deleted
		inflightNew := machine("inflight-new", nodePoolKey, recent, false) // kept: created after the refresh
		joinedOld := machine("joined-old", nodePoolKey, old, true)         // kept: already joined
		otherPool := machine("other-pool", "clusters/np-2", old, false)    // kept: different NodePool

		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(inflightOld, inflightNew, joinedOld, otherPool).Build()
		capi := &CAPI{Token: &Token{ConfigGenerator: &ConfigGenerator{Client: c, nodePool: nodePool, controlplaneNamespace: ns}}}

		g.Expect(capi.sweepInFlightMachines(ctx, c, cutoff)).To(Succeed())

		remaining := &capiv1.MachineList{}
		g.Expect(c.List(ctx, remaining, client.InNamespace(ns))).To(Succeed())
		names := make([]string, 0, len(remaining.Items))
		for i := range remaining.Items {
			names = append(names, remaining.Items[i].Name)
		}
		g.Expect(names).To(ConsistOf("inflight-new", "joined-old", "other-pool"))
	})

	t.Run("skips a Machine that joined mid-sweep", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()

		// The list snapshot predates the join: the delete conflicts on the resourceVersion
		// precondition, and the re-read shows the NodeRef, so the joined Machine is left alone.
		conflict := apierrors.NewConflict(capiv1.GroupVersion.WithResource("machines").GroupResource(), "joiner", errors.New("the object has been modified"))
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithInterceptorFuncs(interceptor.Funcs{
			List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) error {
				list.(*capiv1.MachineList).Items = []capiv1.Machine{*machine("joiner", nodePoolKey, old, false)}
				return nil
			},
			Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
				*obj.(*capiv1.Machine) = *machine("joiner", nodePoolKey, old, true)
				return nil
			},
			Delete: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.DeleteOption) error {
				return conflict
			},
		}).Build()
		capi := &CAPI{Token: &Token{ConfigGenerator: &ConfigGenerator{Client: c, nodePool: nodePool, controlplaneNamespace: ns}}}

		g.Expect(capi.sweepInFlightMachines(ctx, c, cutoff)).To(Succeed())
	})

	t.Run("lists through the uncached reader so a stale informer cache cannot hide a Machine", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()

		// The cached client's list lags (the informer has not seen the Machine yet); the uncached
		// reader returns it. The sweep must act on the authoritative list — its completion clears
		// the pending marker, so a Machine missing from a cached list would never be swept.
		hidden := machine("hidden-stale", nodePoolKey, old, false)
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hidden).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) error {
					list.(*capiv1.MachineList).Items = nil
					return nil
				},
			}).Build()
		reader := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(hidden).Build()
		capi := &CAPI{Token: &Token{ConfigGenerator: &ConfigGenerator{Client: c, nodePool: nodePool, controlplaneNamespace: ns}}}

		g.Expect(capi.sweepInFlightMachines(ctx, reader, cutoff)).To(Succeed())

		remaining := &capiv1.MachineList{}
		g.Expect(c.List(ctx, remaining, client.InNamespace(ns))).To(Succeed())
		g.Expect(remaining.Items).To(BeEmpty(), "the Machine only the reader could see is swept")
	})

	t.Run("requeues a still-unjoined Machine whose delete conflicted", func(t *testing.T) {
		g := NewWithT(t)
		ctx := context.Background()

		// A conflict without a NodeRef (e.g. an unrelated status update) must not delete the
		// Machine on stale evidence: the sweep errors, the pending-sweep marker survives, and the
		// retried pass re-evaluates the Machine.
		conflict := apierrors.NewConflict(capiv1.GroupVersion.WithResource("machines").GroupResource(), "unjoined", errors.New("the object has been modified"))
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithInterceptorFuncs(interceptor.Funcs{
			List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) error {
				list.(*capiv1.MachineList).Items = []capiv1.Machine{*machine("unjoined", nodePoolKey, old, false)}
				return nil
			},
			Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
				*obj.(*capiv1.Machine) = *machine("unjoined", nodePoolKey, old, false)
				return nil
			},
			Delete: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.DeleteOption) error {
				return conflict
			},
		}).Build()
		capi := &CAPI{Token: &Token{ConfigGenerator: &ConfigGenerator{Client: c, nodePool: nodePool, controlplaneNamespace: ns}}}

		err := capi.sweepInFlightMachines(ctx, c, cutoff)
		g.Expect(err).To(MatchError(ContainSubstring("failed to delete in-flight Machine")))
	})
}

func TestCurrentInPlaceConfigVersion(t *testing.T) {
	const ns = "hcp-ns"

	nodePool := func(upgradeType hyperv1.UpgradeType) *hyperv1.NodePool {
		return &hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{Namespace: "clusters", Name: "np-1"},
			Spec:       hyperv1.NodePoolSpec{Management: hyperv1.NodePoolManagement{UpgradeType: upgradeType}},
		}
	}
	machineSet := func(stamped string) *capiv1.MachineSet {
		ms := &capiv1.MachineSet{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "np-1"}}
		if stamped != "" {
			ms.Annotations = map[string]string{nodePoolAnnotationTargetConfigVersion: stamped}
		}
		return ms
	}

	t.Run("returns the stamped version for an InPlace pool", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(machineSet("cfg-2")).Build()
		capi := &CAPI{Token: &Token{ConfigGenerator: &ConfigGenerator{Client: c, nodePool: nodePool(hyperv1.UpgradeTypeInPlace), controlplaneNamespace: ns}}}
		version, err := capi.currentInPlaceConfigVersion(t.Context())
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(version).To(Equal("cfg-2"))
	})

	t.Run("returns empty when no version is stamped", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(machineSet("")).Build()
		capi := &CAPI{Token: &Token{ConfigGenerator: &ConfigGenerator{Client: c, nodePool: nodePool(hyperv1.UpgradeTypeInPlace), controlplaneNamespace: ns}}}
		version, err := capi.currentInPlaceConfigVersion(t.Context())
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(version).To(BeEmpty())
	})

	t.Run("returns empty when the MachineSet does not exist", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
		capi := &CAPI{Token: &Token{ConfigGenerator: &ConfigGenerator{Client: c, nodePool: nodePool(hyperv1.UpgradeTypeInPlace), controlplaneNamespace: ns}}}
		version, err := capi.currentInPlaceConfigVersion(t.Context())
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(version).To(BeEmpty())
	})

	t.Run("returns empty for a Replace pool", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(machineSet("cfg-2")).Build()
		capi := &CAPI{Token: &Token{ConfigGenerator: &ConfigGenerator{Client: c, nodePool: nodePool(hyperv1.UpgradeTypeReplace), controlplaneNamespace: ns}}}
		version, err := capi.currentInPlaceConfigVersion(t.Context())
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(version).To(BeEmpty())
	})
}
