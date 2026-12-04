package nodepool

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/controllers/manifests"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/releaseinfo"
	"github.com/openshift/hypershift/support/testutil"
	"github.com/openshift/hypershift/support/upsert"

	imageapi "github.com/openshift/api/image/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	capiaws "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	capiazure "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	capikubevirt "sigs.k8s.io/cluster-api-provider-kubevirt/api/v1alpha1"
	capiv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/go-logr/logr"
)

func TestSetMachineSetReplicas(t *testing.T) {
	testCases := []struct {
		name                        string
		nodePool                    *hyperv1.NodePool
		machineSet                  *capiv1.MachineSet
		expectReplicas              int32
		expectAutoscalerAnnotations map[string]string
	}{
		{
			name: "it sets current replicas to 1 and set annotations when autoscaling is enabled" +
				" and the MachineSet has nil replicas",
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
			name: "it does not set current replicas but set annotations when autoscaling is enabled" +
				" and the MachineSet has nil replicas",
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
			name: "it sets current replicas to autoScaling.min and set annotations when autoscaling is enabled" +
				" and the MachineSet has replicas < autoScaling.min",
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
			name: "it sets current replicas to autoScaling.max and set annotations when autoscaling is enabled" +
				" and the MachineSet has replicas > autoScaling.max",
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
			name: "it allows min=0 for AWS platform (scale-from-zero)",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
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
					Replicas: nil,
				},
			},
			expectReplicas: 0,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "0",
				autoscalerMaxAnnotation: "5",
			},
		},
		{
			name: "it enforces min=1 for Azure platform even when NodePool specifies min=0",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AzurePlatform,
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
			name: "it enforces min=1 for KubeVirt platform even when NodePool specifies min=0",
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
			name: "it enforces min=1 for Agent platform even when NodePool specifies min=0",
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
			setMachineSetReplicas(tc.nodePool, tc.machineSet)
			g.Expect(*tc.machineSet.Spec.Replicas).To(Equal(tc.expectReplicas))
			g.Expect(tc.machineSet.Annotations).To(Equal(tc.expectAutoscalerAnnotations))
		})
	}
}

func TestSetMachineDeploymentReplicas(t *testing.T) {
	testCases := []struct {
		name                        string
		nodePool                    *hyperv1.NodePool
		machineDeployment           *capiv1.MachineDeployment
		expectReplicas              int32
		expectAutoscalerAnnotations map[string]string
	}{
		{
			name: "it sets replicas when autoscaling is disabled",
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
			name: "it keeps current replicas and set annotations when autoscaling is enabled",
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
			name: "it sets current replicas to 1 and set annotations when autoscaling is enabled" +
				" and the MachineDeployment has not been created yet",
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
			name: "it sets current replicas to 1 and set annotations when autoscaling is enabled" +
				" and the MachineDeployment has 0 replicas",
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
			name: "it sets current replicas to 1 and set annotations when autoscaling is enabled" +
				" and the MachineDeployment has nil replicas",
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
			name: "it does not set current replicas but set annotations when autoscaling is enabled" +
				" and the MachineDeployment has nil replicas",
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
			name: "it sets current replicas to autoScaling.min and set annotations when autoscaling is enabled" +
				" and the MachineDeployment has replicas < autoScaling.min",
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
			name: "it sets current replicas to autoScaling.max and set annotations when autoscaling is enabled" +
				" and the MachineDeployment has replicas > autoScaling.max",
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
			name: "it allows min=0 for AWS platform (scale-from-zero)",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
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
					Replicas: nil,
				},
			},
			expectReplicas: 0,
			expectAutoscalerAnnotations: map[string]string{
				autoscalerMinAnnotation: "0",
				autoscalerMaxAnnotation: "5",
			},
		},
		{
			name: "it enforces min=1 for Azure platform even when NodePool specifies min=0",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{},
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AzurePlatform,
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
			name: "it enforces min=1 for KubeVirt platform even when NodePool specifies min=0",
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
			name: "it enforces min=1 for Agent platform even when NodePool specifies min=0",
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
			setMachineDeploymentReplicas(tc.nodePool, tc.machineDeployment)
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
	RunTestMachineTemplateBuilders(t, false)
}

func TestMachineTemplateBuildersPreexisting(t *testing.T) {
	RunTestMachineTemplateBuilders(t, true)
}

func TestCleanupMachineTemplates(t *testing.T) {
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
					InfrastructureRef: corev1.ObjectReference{
						Kind:       gvk.Kind,
						APIVersion: gvk.GroupVersion().String(),
						Name:       template1.Name,
						Namespace:  template1.Namespace,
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

	err = capi.cleanupMachineTemplates(t.Context(), logr.Discard(), nodePool, "test")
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
			name: "defaults to 1 when no maxUnavailable specified",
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
			name: "can handle default value of 1",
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
			name: "can handle other values",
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
			name: "can handle percent values",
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
			name: "can handle roundable values",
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
			g := NewWithT(t)
			maxUnavailable, err := getInPlaceMaxUnavailable(tc.nodePool)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(maxUnavailable).To(Equal(tc.expect))
		})
	}
}

func TestTaintsToJSON(t *testing.T) {
	testCases := []struct {
		name     string
		taints   []hyperv1.Taint
		expected string
	}{
		{
			name:     "",
			taints:   []hyperv1.Taint{},
			expected: "[]",
		},
		{
			name: "",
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
		mhc.Spec = capiv1.MachineHealthCheckSpec{
			ClusterName: "cluster",
			Selector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					resName: resName,
				},
			},
			UnhealthyConditions: []capiv1.UnhealthyCondition{
				{
					Type:   corev1.NodeReady,
					Status: corev1.ConditionFalse,
					Timeout: metav1.Duration{
						Duration: time.Duration(8 * time.Minute),
					},
				},
				{
					Type:   corev1.NodeReady,
					Status: corev1.ConditionUnknown,
					Timeout: metav1.Duration{
						Duration: time.Duration(8 * time.Minute),
					},
				},
			},
			MaxUnhealthy: &defaultMaxUnhealthy,
			NodeStartupTimeout: &metav1.Duration{
				Duration: 20 * time.Minute,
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
			for i := range mhc.Spec.UnhealthyConditions {
				mhc.Spec.UnhealthyConditions[i].Timeout = metav1.Duration{Duration: d}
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
			mhc.Spec.NodeStartupTimeout = &metav1.Duration{Duration: d}
		}
	}

	tests := []struct {
		name     string
		hc       *hyperv1.HostedCluster
		np       *hyperv1.NodePool
		expected *capiv1.MachineHealthCheck
	}{
		{
			name:     "defaults",
			hc:       hostedcluster(),
			np:       nodepool(),
			expected: healthcheck(),
		},
		{
			name:     "timeout override in hc",
			hc:       hostedcluster(withTimeoutOverride("10m")),
			np:       nodepool(),
			expected: healthcheck(withTimeout(10 * time.Minute)),
		},
		{
			name:     "timeout override in np",
			hc:       hostedcluster(),
			np:       nodepool(withTimeoutOverride("40m")),
			expected: healthcheck(withTimeout(40 * time.Minute)),
		},
		{
			name:     "timeout override in both, np takes precedence",
			hc:       hostedcluster(withTimeoutOverride("10m")),
			np:       nodepool(withTimeoutOverride("40m")),
			expected: healthcheck(withTimeout(40 * time.Minute)),
		},
		{
			name:     "invalid timeout override, retains default",
			hc:       hostedcluster(withTimeoutOverride("foo")),
			np:       nodepool(),
			expected: healthcheck(),
		},
		{
			name:     "node startup timeout override in hc",
			hc:       hostedcluster(withNodeStartupTimeoutOverride("10m")),
			np:       nodepool(),
			expected: healthcheck(withNodeStartupTimeout(10 * time.Minute)),
		},
		{
			name:     "node startup timeout override in np",
			hc:       hostedcluster(),
			np:       nodepool(withNodeStartupTimeoutOverride("40m")),
			expected: healthcheck(withNodeStartupTimeout(40 * time.Minute)),
		},
		{
			name:     "node startup timeout override in both, np takes precedence",
			hc:       hostedcluster(withNodeStartupTimeoutOverride("10m")),
			np:       nodepool(withNodeStartupTimeoutOverride("40m")),
			expected: healthcheck(withNodeStartupTimeout(40 * time.Minute)),
		},
		{
			name:     "node startup invalid timeout override, retains default",
			hc:       hostedcluster(withNodeStartupTimeoutOverride("foo")),
			np:       nodepool(),
			expected: healthcheck(),
		},
		{
			name:     "invalid maxunhealthy override value, default is preserved",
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
							ResourceTags:                []hyperv1.AWSResourceTag{},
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
							InfrastructureRef: corev1.ObjectReference{
								Kind:       "AWSMachineTemplate",
								APIVersion: "infrastructure.cluster.x-k8s.io/v1beta2",
								Namespace:  "test-namespace-test-cluster",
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
							ResourceTags:                []hyperv1.AWSResourceTag{},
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
							InfrastructureRef: corev1.ObjectReference{
								Kind:       "AWSMachineTemplate",
								APIVersion: "infrastructure.cluster.x-k8s.io/v1beta2",
								Namespace:  "test-namespace-test-cluster",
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
							ResourceTags:                []hyperv1.AWSResourceTag{},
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
							InfrastructureRef: corev1.ObjectReference{
								Kind:       "AWSMachineTemplate",
								APIVersion: "infrastructure.cluster.x-k8s.io/v1beta2",
								Namespace:  "test-namespace-test-cluster",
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
							ResourceTags:                []hyperv1.AWSResourceTag{},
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
							InfrastructureRef: corev1.ObjectReference{
								Kind:       "AWSMachineTemplate",
								APIVersion: "infrastructure.cluster.x-k8s.io/v1beta2",
								Namespace:  "test-namespace-test-cluster",
								Name:       awsMachineTemplateName,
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
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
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
				g.Expect(md.Spec.Strategy.Type).To(Equal(capiv1.MachineDeploymentStrategyType("RollingUpdate")))
				g.Expect(md.Spec.Strategy.RollingUpdate.MaxUnavailable.IntValue()).To(Equal(0))
				g.Expect(md.Spec.Strategy.RollingUpdate.MaxSurge.IntValue()).To(Equal(1))

				// Check MachineDeployment labels.
				g.Expect(md.Labels).To(HaveKeyWithValue(capiv1.ClusterNameLabel, capiClusterName))

				// Check MachineDeployment template labels.
				g.Expect(md.Spec.Template.Labels).To(HaveKeyWithValue(capiv1.ClusterNameLabel, capiClusterName))

				// Check MachineDeployment annotations labels.
				g.Expect(md.Spec.Template.Annotations).To(HaveKeyWithValue(nodePoolAnnotation, "test-namespace/test-nodepool"))

				// Check MachineDeployment template spec
				g.Expect(md.Spec.Template.Spec.ClusterName).To(Equal(capiClusterName))
				g.Expect(md.Spec.Template.Spec.InfrastructureRef.APIVersion).To(Equal("infrastructure.cluster.x-k8s.io/v1beta2"))
				g.Expect(md.Spec.Template.Spec.InfrastructureRef.Kind).To(Equal("AWSMachineTemplate"))
				g.Expect(md.Spec.Template.Spec.InfrastructureRef.Namespace).To(Equal(controlpaneNamespace))
				g.Expect(md.Spec.Template.Spec.InfrastructureRef.Name).To(Equal(awsMachineTemplateName))

				g.Expect(*md.Spec.Template.Spec.Version).To(Equal("target-version"))
				g.Expect(md.Spec.Template.Spec.NodeDrainTimeout).To(Equal(tt.nodePool.Spec.NodeDrainTimeout))
				g.Expect(md.Spec.Template.Spec.NodeVolumeDetachTimeout).To(Equal(tt.nodePool.Spec.NodeVolumeDetachTimeout))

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
					md.Status.Replicas = *tt.nodePool.Spec.Replicas
					md.Status.UpdatedReplicas = *tt.nodePool.Spec.Replicas
					md.Status.ReadyReplicas = *tt.nodePool.Spec.Replicas
					md.Status.AvailableReplicas = *tt.nodePool.Spec.Replicas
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

func TestGlobalPSManagedLabelOnMachines(t *testing.T) {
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
							ResourceTags:                []hyperv1.AWSResourceTag{},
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
								InfrastructureRef: corev1.ObjectReference{
									Kind:       "AWSMachineTemplate",
									APIVersion: "infrastructure.cluster.x-k8s.io/v1beta2",
									Namespace:  controlPlaneNamespace,
									Name:       awsMachineTemplateName,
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
							ResourceTags:                []hyperv1.AWSResourceTag{},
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
								InfrastructureRef: corev1.ObjectReference{
									Kind:       "AWSMachineTemplate",
									APIVersion: "infrastructure.cluster.x-k8s.io/v1beta2",
									Namespace:  controlPlaneNamespace,
									Name:       awsMachineTemplateName,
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

	const (
		capiClusterName       = "infra-id"
		controlPlaneNamespace = "test-namespace-test-cluster"
		// A plausible selector key left over from a previous resourcesName that the current
		// template will not carry. It must differ from the current generateName output.
		staleKey = "old-infra-id-test-cluster-deadbeef-test-nodepool"
		// The current generateName output, spelled out so expectations do not depend on the code under test.
		resourcesName = "infra-id-test-cluster-test-nodepool"
	)

	nodePool := &hyperv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: "test-nodepool", Namespace: "test-namespace"},
		Spec: hyperv1.NodePoolSpec{
			ClusterName: "test-cluster",
			Replicas:    ptr.To[int32](3),
			Management: hyperv1.NodePoolManagement{
				UpgradeType: hyperv1.UpgradeTypeReplace,
				Replace: &hyperv1.ReplaceUpgrade{
					Strategy: hyperv1.UpgradeStrategyRollingUpdate,
				},
			},
			Platform: hyperv1.NodePoolPlatform{Type: hyperv1.KubevirtPlatform},
		},
	}
	hostedCluster := &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-namespace"},
		Spec:       hyperv1.HostedClusterSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.KubevirtPlatform}},
	}

	newCAPI := func(g *WithT) *CAPI {
		// DeepCopy the shared fixtures so the parallel subtests below get independent
		// objects. The fake client mutates each object's ResourceVersion while tracking
		// it, which would otherwise be a data race across the concurrent subtests.
		nodePool := nodePool.DeepCopy()
		hostedCluster := hostedCluster.DeepCopy()
		c := fake.NewClientBuilder().
			WithScheme(api.Scheme).
			WithObjects(nodePool, hostedCluster).
			Build()
		return &CAPI{
			Token: &Token{
				ConfigGenerator: &ConfigGenerator{
					Client:                c,
					hostedCluster:         hostedCluster,
					nodePool:              nodePool,
					controlplaneNamespace: controlPlaneNamespace,
					rolloutConfig: &rolloutConfig{
						releaseImage: &releaseinfo.ReleaseImage{
							ImageStream: &imageapi.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: "target-version"}},
						},
					},
				},
				cpoCapabilities:        &CPOCapabilities{},
				CreateOrUpdateProvider: upsert.New(false),
			},
			capiClusterName: capiClusterName,
			ApplyProvider:   upsert.NewApplyProvider(false),
		}
	}

	kvTemplate := &capikubevirt.KubevirtMachineTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "test-kv-template", Namespace: controlPlaneNamespace},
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
		capi := newCAPI(g)

		md := &capiv1.MachineDeployment{
			ObjectMeta: metav1.ObjectMeta{Name: "test-nodepool", Namespace: controlPlaneNamespace},
			Spec: capiv1.MachineDeploymentSpec{
				Selector: metav1.LabelSelector{MatchLabels: map[string]string{
					capiv1.ClusterNameLabel: capiClusterName,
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
		capi := newCAPI(g)

		ms := &capiv1.MachineSet{
			ObjectMeta: metav1.ObjectMeta{Name: "test-nodepool", Namespace: controlPlaneNamespace},
			Spec: capiv1.MachineSetSpec{
				Selector: metav1.LabelSelector{MatchLabels: map[string]string{
					staleKey: staleKey,
				}},
			},
		}

		g.Expect(capi.reconcileMachineSet(t.Context(), ms, kvTemplate)).To(Succeed())
		assertSubset(g, ms.Spec.Selector.MatchLabels, ms.Spec.Template.Labels)
		g.Expect(ms.Spec.Selector.MatchLabels).To(Equal(map[string]string{
			capiv1.ClusterNameLabel: capiClusterName,
			resourcesName:           resourcesName,
		}))
	})
}

// TestCAPI_ReconcileMachineSet covers the selector of the MachineSet built for InPlace NodePools. The CAPI
// MachineSet controller sets spec.selector.matchLabels[cluster.x-k8s.io/cluster-name] to spec.clusterName on
// every reconcile, so the selector built here must already carry it or the two controllers keep rewriting it.
func TestCAPI_ReconcileMachineSet(t *testing.T) {
	t.Parallel()

	const (
		capiClusterName       = "infra-id"
		controlPlaneNamespace = "test-namespace-test-cluster"
		// generateName(capiClusterName, "test-cluster", "test-nodepool"), spelled out so the
		// expectations do not depend on the code under test.
		resourcesName = "infra-id-test-cluster-test-nodepool"
	)
	// The selector as persisted after the CAPI MachineSet controller has reconciled the MachineSet.
	// Only deep copies are handed to the code under test, so this stays an independent snapshot.
	capiPopulatedSelector := metav1.LabelSelector{MatchLabels: map[string]string{
		capiv1.ClusterNameLabel: capiClusterName,
		resourcesName:           resourcesName,
	}}
	invalidMaxUnavailable := intstr.FromString("not-a-percentage")

	tests := []struct {
		name             string
		existingSelector metav1.LabelSelector
		maxUnavailable   *intstr.IntOrString
		expectErr        bool
	}{
		{
			name:             "When the selector already has the cluster name label set by CAPI, it should leave the selector unchanged",
			existingSelector: *capiPopulatedSelector.DeepCopy(),
		},
		{
			name: "When the MachineSet has no selector yet, it should set the cluster name and resources name labels",
		},
		{
			name:           "When the InPlace maxUnavailable is not a valid percentage, it should return an error",
			maxUnavailable: &invalidMaxUnavailable,
			expectErr:      true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			nodePool := &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Name: "test-nodepool", Namespace: "test-namespace"},
				Spec: hyperv1.NodePoolSpec{
					ClusterName: "test-cluster",
					Replicas:    ptr.To[int32](3),
					Management: hyperv1.NodePoolManagement{
						UpgradeType: hyperv1.UpgradeTypeInPlace,
						InPlace:     &hyperv1.InPlaceUpgrade{MaxUnavailable: tc.maxUnavailable},
					},
					Platform: hyperv1.NodePoolPlatform{Type: hyperv1.KubevirtPlatform},
				},
			}
			hostedCluster := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "test-namespace"},
				Spec:       hyperv1.HostedClusterSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.KubevirtPlatform}},
			}
			capi := &CAPI{
				Token: &Token{
					ConfigGenerator: &ConfigGenerator{
						Client:                fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(nodePool, hostedCluster).Build(),
						hostedCluster:         hostedCluster,
						nodePool:              nodePool,
						controlplaneNamespace: controlPlaneNamespace,
						rolloutConfig: &rolloutConfig{
							releaseImage: &releaseinfo.ReleaseImage{
								ImageStream: &imageapi.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: "target-version"}},
							},
						},
					},
					cpoCapabilities:        &CPOCapabilities{},
					CreateOrUpdateProvider: upsert.New(false),
				},
				capiClusterName: capiClusterName,
				ApplyProvider:   upsert.NewApplyProvider(false),
			}
			kvTemplate := &capikubevirt.KubevirtMachineTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "test-kv-template", Namespace: controlPlaneNamespace},
			}
			ms := &capiv1.MachineSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-nodepool", Namespace: controlPlaneNamespace},
				Spec:       capiv1.MachineSetSpec{Selector: *tc.existingSelector.DeepCopy()},
			}

			err := capi.reconcileMachineSet(t.Context(), ms, kvTemplate)
			if tc.expectErr {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(ms.Spec.Selector).To(Equal(capiPopulatedSelector))

			// The selector must match the template labels, as the CAPI MachineSet webhook requires.
			selector, err := metav1.LabelSelectorAsSelector(&ms.Spec.Selector)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(selector.Matches(labels.Set(ms.Spec.Template.Labels))).To(BeTrue())
			// The CAPI MachineSet controller sets this label to spec.clusterName on every reconcile.
			g.Expect(ms.Spec.Selector.MatchLabels).To(HaveKeyWithValue(capiv1.ClusterNameLabel, ms.Spec.ClusterName))
		})
	}
}

func TestPause(t *testing.T) {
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

func TestNewCAPI(t *testing.T) {
	testCases := []struct {
		name             string
		token            *Token
		capiClusterName  string
		expectedErrorMsg string
	}{
		{
			name:             "when token is nil it should fail",
			token:            nil,
			capiClusterName:  "test-cluster",
			expectedErrorMsg: "token can not be nil",
		},
		{
			name: "when capiClusterName is empty it should fail",
			token: &Token{
				ConfigGenerator: &ConfigGenerator{},
			},
			capiClusterName:  "",
			expectedErrorMsg: "capiClusterName can not be empty",
		},
		{
			name: "succeeds with valid parameters",
			token: &Token{
				ConfigGenerator: &ConfigGenerator{},
			},
			capiClusterName:  "test-cluster",
			expectedErrorMsg: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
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
