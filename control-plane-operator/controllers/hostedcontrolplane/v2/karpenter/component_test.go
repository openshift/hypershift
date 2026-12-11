package karpenter

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	hyperkarpenterv1 "github.com/openshift/hypershift/api/karpenter/v1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	assets "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	karpenteroperatorv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/karpenteroperator"
	"github.com/openshift/hypershift/control-plane-operator/hostedclusterconfigoperator/api"
	controlplanecomponent "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/testutil"
	"github.com/openshift/hypershift/support/upsert"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPredicate(t *testing.T) {
	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "hcp",
			Namespace: "hcp-namespace",
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			InfraID: "test-infra-id",
			AutoNode: hyperv1.AutoNode{
				Provisioner: hyperv1.ProvisionerConfig{
					Name: hyperv1.ProvisionerKarpenter,
					Karpenter: hyperv1.KarpenterConfig{
						Platform: hyperv1.AWSPlatform,
					},
				},
			},
		},
	}

	testCases := []struct {
		name                 string
		capiKubeconfigSecret client.Object

		expected bool
	}{
		{
			name:                 "When CAPI kubeconfig secret exists, it should return true",
			capiKubeconfigSecret: manifests.KASServiceCAPIKubeconfigSecret(hcp.Namespace, hcp.Spec.InfraID),
			expected:             true,
		},
		{
			name:     "When CAPI kubeconfig secret does not exist, it should return false",
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			clientBuilder := fake.NewClientBuilder().WithScheme(api.Scheme)
			if tc.capiKubeconfigSecret != nil {
				clientBuilder = clientBuilder.WithObjects(tc.capiKubeconfigSecret)
				hcp.Status.KubeConfig = &hyperv1.KubeconfigSecretRef{
					Name: tc.capiKubeconfigSecret.GetName(),
				}
			}
			client := clientBuilder.Build()

			cpContext := controlplanecomponent.WorkloadContext{
				Context: t.Context(),
				Client:  client,
				HCP:     hcp,
			}

			g := NewGomegaWithT(t)

			result, err := predicate(cpContext)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(result).To(Equal(tc.expected))
		})
	}
}

func TestAdaptDeployment(t *testing.T) {
	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "hcp",
			Namespace: "hcp-namespace",
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			InfraID: "test-infra-id",
			Platform: hyperv1.PlatformSpec{
				AWS: &hyperv1.AWSPlatformSpec{
					Region: "test-region",
				},
			},
		},
	}

	testCases := []struct {
		name                  string
		hcpAnnotations        map[string]string
		interruptionQueueName string

		expectedImage string
	}{
		{
			name: "When HCP has KarpenterProviderAWSImage annotation, it should override the image",
			hcpAnnotations: map[string]string{
				hyperkarpenterv1.KarpenterProviderAWSImage: "some-override-karpenter-image",
			},
			expectedImage: "some-override-karpenter-image",
		},
		{
			name:          "When no image override annotation is set, it should use the default image",
			expectedImage: "aws-karpenter-provider-aws",
		},
		{
			name:                  "When interruptionQueueName is set, it should set the INTERRUPTION_QUEUE env var to the queue name",
			interruptionQueueName: "my-cluster-karpenter-interruption",
			expectedImage:         "aws-karpenter-provider-aws",
		},
		{
			name:          "When interruptionQueueName is not set, it should not set the INTERRUPTION_QUEUE env var",
			expectedImage: "aws-karpenter-provider-aws",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hcp.Annotations = tc.hcpAnnotations
			hcp.Spec.AutoNode.Provisioner.Karpenter.AWS.InterruptionQueueName = tc.interruptionQueueName

			cpContext := controlplanecomponent.WorkloadContext{
				HCP: hcp,
			}

			g := NewGomegaWithT(t)

			deployment, err := assets.LoadDeploymentManifest(ComponentName)
			g.Expect(err).ToNot(HaveOccurred())

			err = adaptDeployment(cpContext, deployment)
			g.Expect(err).ToNot(HaveOccurred())

			// verify the adapted deployment has expected fields
			g.Expect(deployment.Spec.Template.Spec.Volumes).To(ContainElement(
				WithTransform(func(vol corev1.Volume) volumeKey {
					secretName := ""
					if vol.VolumeSource.Secret != nil {
						secretName = vol.VolumeSource.Secret.SecretName
					}
					return volumeKey{
						Name:       kubeconfigVolumeName,
						SecretName: secretName,
					}
				}, Equal(volumeKey{
					Name:       kubeconfigVolumeName,
					SecretName: manifests.KASServiceCAPIKubeconfigSecret(hcp.Namespace, hcp.Spec.InfraID).Name,
				})),
			))
			g.Expect(deployment.Spec.Template.Spec.Containers[0].Env).To(ContainElements(
				corev1.EnvVar{
					Name:  "AWS_REGION",
					Value: hcp.Spec.Platform.AWS.Region,
				},
				corev1.EnvVar{
					Name:  "CLUSTER_NAME",
					Value: hcp.Spec.InfraID,
				},
			))

			// expect INTERRUPTION_QUEUE only when configured
			if tc.interruptionQueueName != "" {
				g.Expect(deployment.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
					Name:  "INTERRUPTION_QUEUE",
					Value: tc.interruptionQueueName,
				}))
			} else {
				g.Expect(deployment.Spec.Template.Spec.Containers[0].Env).ToNot(ContainElement(HaveField("Name", "INTERRUPTION_QUEUE")))
			}

			// expect correct image
			g.Expect(deployment.Spec.Template.Spec.Containers[0].Image).To(Equal(tc.expectedImage))
		})
	}
}

type volumeKey struct {
	Name       string
	SecretName string
}

func TestNewComponent(t *testing.T) {
	t.Parallel()

	const (
		namespace         = "clusters-autonode"
		currentPodName    = "karpenter-current-abcde"
		currentPodFailure = "Pod " + currentPodName + " container karpenter: ImagePullBackOff"
	)
	// Conditions reported from the Deployment status, followed by the pod diagnosis.
	wantConditions := map[hyperv1.ConditionType]struct{ reason, message string }{
		hyperv1.ControlPlaneComponentAvailable: {
			reason:  hyperv1.ImagePullBackOffReason,
			message: "Deployment karpenter is not available: Deployment does not have minimum availability.; " + currentPodFailure,
		},
		hyperv1.ControlPlaneComponentRolloutComplete: {
			reason:  hyperv1.ImagePullBackOffReason,
			message: "Waiting for deployment karpenter rollout to finish: 1 out of 1 new replicas have been updated; " + currentPodFailure,
		},
	}

	testCases := []struct {
		name string
	}{
		{
			name: "When the current-revision karpenter pod is in ImagePullBackOff, it should report the pod failure in Available and RolloutComplete",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			imageProvider := testutil.FakeImageProvider()
			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "autonode", Namespace: namespace},
				Spec: hyperv1.HostedControlPlaneSpec{
					InfraID: "autonode-infra",
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS:  &hyperv1.AWSPlatformSpec{Region: "us-east-1"},
					},
					AutoNode: hyperv1.AutoNode{
						Provisioner: hyperv1.ProvisionerConfig{
							Name:      hyperv1.ProvisionerKarpenter,
							Karpenter: hyperv1.KarpenterConfig{Platform: hyperv1.AWSPlatform},
						},
					},
				},
			}
			// The karpenter component depends on a rolled out karpenter-operator.
			karpenterOperator := &hyperv1.ControlPlaneComponent{
				ObjectMeta: metav1.ObjectMeta{Name: karpenteroperatorv2.ComponentName, Namespace: namespace},
				Status: hyperv1.ControlPlaneComponentStatus{
					Version: imageProvider.Version(),
					Conditions: []metav1.Condition{
						{Type: string(hyperv1.ControlPlaneComponentAvailable), Status: metav1.ConditionTrue, Reason: hyperv1.AsExpectedReason},
						{Type: string(hyperv1.ControlPlaneComponentRolloutComplete), Status: metav1.ConditionTrue, Reason: hyperv1.AsExpectedReason},
					},
				},
			}
			deployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:        ComponentName,
					Namespace:   namespace,
					UID:         "karpenter-deployment-uid",
					Annotations: map[string]string{"deployment.kubernetes.io/revision": "2"},
				},
				Spec: appsv1.DeploymentSpec{
					Replicas: ptr.To[int32](1),
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": ComponentName}},
				},
				Status: appsv1.DeploymentStatus{
					Replicas:            1,
					UpdatedReplicas:     1,
					UnavailableReplicas: 1,
					Conditions: []appsv1.DeploymentCondition{{
						Type:    appsv1.DeploymentAvailable,
						Status:  corev1.ConditionFalse,
						Reason:  "MinimumReplicasUnavailable",
						Message: "Deployment does not have minimum availability.",
					}},
				},
			}
			replicaSet := func(revision, podTemplateHash string) *appsv1.ReplicaSet {
				labels := map[string]string{"app": ComponentName, appsv1.DefaultDeploymentUniqueLabelKey: podTemplateHash}
				return &appsv1.ReplicaSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:        ComponentName + "-" + podTemplateHash,
						Namespace:   namespace,
						Labels:      labels,
						Annotations: map[string]string{"deployment.kubernetes.io/revision": revision},
						OwnerReferences: []metav1.OwnerReference{{
							APIVersion: "apps/v1",
							Kind:       "Deployment",
							Name:       deployment.Name,
							UID:        deployment.UID,
							Controller: ptr.To(true),
						}},
					},
					Spec: appsv1.ReplicaSetSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}},
				}
			}
			pod := func(name, podTemplateHash, waitingReason string) *corev1.Pod {
				return &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      name,
						Namespace: namespace,
						Labels:    map[string]string{"app": ComponentName, appsv1.DefaultDeploymentUniqueLabelKey: podTemplateHash},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodPending,
						ContainerStatuses: []corev1.ContainerStatus{{
							Name:  ComponentName,
							State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: waitingReason}},
						}},
					},
				}
			}

			c := fake.NewClientBuilder().WithScheme(api.Scheme).
				WithObjects(
					karpenterOperator, deployment,
					replicaSet("1", "old"), replicaSet("2", "current"),
					// The old-revision pod sorts first, so reporting it would mean the
					// current-revision selection was lost.
					pod("karpenter-aaa-old", "old", "CrashLoopBackOff"),
					pod(currentPodName, "current", "ImagePullBackOff"),
				).
				Build()

			cpContext := controlplanecomponent.ControlPlaneContext{
				Context:                t.Context(),
				HCP:                    hcp,
				Client:                 c,
				ApplyProvider:          upsert.NewApplyProvider(false),
				ReleaseImageProvider:   imageProvider,
				SkipPredicate:          true,
				SkipCertificateSigning: true,
				OmitOwnerReference:     true,
			}
			g.Expect(NewComponent().Reconcile(cpContext)).To(Succeed())

			component := &hyperv1.ControlPlaneComponent{}
			g.Expect(c.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: ComponentName}, component)).To(Succeed())
			for conditionType, want := range wantConditions {
				condition := meta.FindStatusCondition(component.Status.Conditions, string(conditionType))
				g.Expect(condition).ToNot(BeNil(), "missing %s condition", conditionType)
				g.Expect(condition.Status).To(Equal(metav1.ConditionFalse), "%s status", conditionType)
				g.Expect(condition.Reason).To(Equal(want.reason), "%s reason", conditionType)
				g.Expect(condition.Message).To(Equal(want.message), "%s message", conditionType)
			}
		})
	}
}
