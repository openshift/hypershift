package karpenter

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	hyperkarpenterv1 "github.com/openshift/hypershift/api/karpenter/v1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	assets "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	"github.com/openshift/hypershift/control-plane-operator/hostedclusterconfigoperator/api"
	controlplanecomponent "github.com/openshift/hypershift/support/controlplane-component"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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
		name                 string
		hcpAnnotations       map[string]string
		maxNodeProvisionTime string

		expectedImage               string
		expectedRegistrationTimeout string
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
			name:                        "When maxNodeProvisionTime is set, it should set REGISTRATION_TIMEOUT to it",
			maxNodeProvisionTime:        "30m",
			expectedImage:               "aws-karpenter-provider-aws",
			expectedRegistrationTimeout: "30m",
		},
		{
			name:                        "When maxNodeProvisionTime is 0s, it should not set REGISTRATION_TIMEOUT",
			maxNodeProvisionTime:        "0s",
			expectedImage:               "aws-karpenter-provider-aws",
			expectedRegistrationTimeout: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hcp.Annotations = tc.hcpAnnotations
			hcp.Spec.Autoscaling.MaxNodeProvisionTime = tc.maxNodeProvisionTime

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

			// expect correct image
			g.Expect(deployment.Spec.Template.Spec.Containers[0].Image).To(Equal(tc.expectedImage))

			if tc.expectedRegistrationTimeout == "" {
				g.Expect(deployment.Spec.Template.Spec.Containers[0].Env).ToNot(ContainElement(HaveField("Name", "REGISTRATION_TIMEOUT")))
			} else {
				g.Expect(deployment.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
					Name:  "REGISTRATION_TIMEOUT",
					Value: tc.expectedRegistrationTimeout,
				}))
			}
		})
	}
}

type volumeKey struct {
	Name       string
	SecretName string
}
