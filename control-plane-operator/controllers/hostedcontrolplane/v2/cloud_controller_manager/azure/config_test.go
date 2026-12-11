package azure

import (
	"context"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	assets "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	"github.com/openshift/hypershift/control-plane-operator/hostedclusterconfigoperator/api"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/testutil"
	"github.com/openshift/hypershift/support/upsert"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func TestConfig(t *testing.T) {
	t.Run("When health probe annotations are set it should generate valid config", func(t *testing.T) {
		g := NewGomegaWithT(t)

		hcp := newTestHCP(map[string]string{
			hyperv1.SharedLoadBalancerHealthProbePathAnnotation: "/healthz",
			hyperv1.SharedLoadBalancerHealthProbePortAnnotation: "10256",
		})
		hcp.Namespace = "HCP_NAMESPACE"

		cm := &corev1.ConfigMap{}
		_, _, err := assets.LoadManifestInto(ComponentName, "config.yaml", cm)
		g.Expect(err).ToNot(HaveOccurred())

		cpContext := component.WorkloadContext{
			HCP: hcp,
		}
		err = adaptConfig(cpContext, cm)
		g.Expect(err).ToNot(HaveOccurred())

		yaml, err := k8sutil.SerializeResource(cm, api.Scheme)
		g.Expect(err).ToNot(HaveOccurred())

		testutil.CompareWithFixture(t, yaml)
	})

	t.Run("When containerRegistry is set it should include userAssignedIdentityID", func(t *testing.T) {
		g := NewGomegaWithT(t)

		hcp := newTestHCP(nil)
		hcp.Namespace = "HCP_NAMESPACE"
		hcp.Spec.Platform.Azure.ContainerRegistry = hyperv1.AzureContainerRegistryConfig{
			Credentials: hyperv1.AzureContainerRegistryCredentialConfig{
				Type: hyperv1.AzureContainerRegistryCredentialManagedIdentity,
				ManagedIdentity: hyperv1.UserAssignedManagedIdentity{
					ResourceID: "/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.ManagedIdentity/userAssignedIdentities/test-mi",
				},
			},
		}

		cm := &corev1.ConfigMap{}
		_, _, err := assets.LoadManifestInto(ComponentName, "config.yaml", cm)
		g.Expect(err).ToNot(HaveOccurred())

		cpContext := component.WorkloadContext{
			HCP: hcp,
		}
		err = adaptConfig(cpContext, cm)
		g.Expect(err).ToNot(HaveOccurred())

		yaml, err := k8sutil.SerializeResource(cm, api.Scheme)
		g.Expect(err).ToNot(HaveOccurred())

		testutil.CompareWithFixture(t, yaml)
	})
}

// newTestHCP creates a HostedControlPlane with default Azure configuration for testing.
// Custom annotations can be provided to override defaults.
func newTestHCP(annotations map[string]string) *hyperv1.HostedControlPlane {
	return &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   "test-namespace",
			Annotations: annotations,
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.AzurePlatform,
				Azure: &hyperv1.AzurePlatformSpec{
					Cloud:             "AzurePublicCloud",
					TenantID:          "my-tenant-id",
					SubscriptionID:    "my-subscription-id",
					Location:          "eastus",
					ResourceGroupName: "my-resource-group",
					VnetID:            "/subscriptions/my-subscription-id/resourceGroups/my-vnet-rg/providers/Microsoft.Network/virtualNetworks/my-vnet",
					SubnetID:          "/subscriptions/my-subscription-id/resourceGroups/my-subnet-rg/providers/Microsoft.Network/virtualNetworks/my-vnet/subnets/my-subnet",
					SecurityGroupID:   "/subscriptions/my-subscription-id/resourceGroups/my-sg-rg/providers/Microsoft.Network/networkSecurityGroups/my-security-group",
					AzureAuthenticationConfig: hyperv1.AzureAuthenticationConfiguration{
						AzureAuthenticationConfigType: hyperv1.AzureAuthenticationTypeWorkloadIdentities,
						WorkloadIdentities: &hyperv1.AzureWorkloadIdentities{
							CloudProvider: hyperv1.WorkloadIdentity{
								ClientID: "my-client-id",
							},
						},
					},
				},
			},
			InfraID: "my-infra-ID",
		},
	}
}

func TestConfigSecretDoesNotContainAcrMI(t *testing.T) {
	g := NewGomegaWithT(t)

	hcp := newTestHCP(nil)
	hcp.Namespace = "HCP_NAMESPACE"
	hcp.Spec.Platform.Azure.ContainerRegistry = hyperv1.AzureContainerRegistryConfig{
		Credentials: hyperv1.AzureContainerRegistryCredentialConfig{
			Type: hyperv1.AzureContainerRegistryCredentialManagedIdentity,
			ManagedIdentity: hyperv1.UserAssignedManagedIdentity{
				ResourceID: "/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.ManagedIdentity/userAssignedIdentities/test-mi",
			},
		},
	}

	secret := &corev1.Secret{
		Data: map[string][]byte{},
	}
	cpContext := component.WorkloadContext{
		HCP: hcp,
	}
	err := adaptConfigSecret(cpContext, secret)
	g.Expect(err).ToNot(HaveOccurred())

	cloudConf := string(secret.Data[ConfigKey])
	g.Expect(cloudConf).ToNot(ContainSubstring("userAssignedIdentityID"),
		"CP secret should NOT contain userAssignedIdentityID")
}

func TestConfigErrorStates(t *testing.T) {
	tests := []struct {
		name        string
		hcp         *hyperv1.HostedControlPlane
		expectedErr string
	}{
		{
			name: "invalid load balancer health probe mode",
			hcp: newTestHCP(map[string]string{
				hyperv1.AzureLoadBalancerHealthProbeModeAnnotation: "invalid-mode",
			}),
			expectedErr: "invalid value for annotation hypershift.openshift.io/azure-load-balancer-health-probe-mode: invalid-mode",
		},
		{
			name: "invalid health probe port - non-numeric",
			hcp: newTestHCP(map[string]string{
				// This annotation is common to AWS and Azure. Test it only here.
				hyperv1.SharedLoadBalancerHealthProbePortAnnotation: "not-a-number",
			}),
			expectedErr: "invalid value for annotation hypershift.openshift.io/shared-load-balancer-health-probe-port: not-a-number (must be a valid port number)",
		},
		{
			name: "invalid health probe port - out of range (too low)",
			hcp: newTestHCP(map[string]string{
				// This annotation is common to AWS and Azure. Test it only here.
				hyperv1.SharedLoadBalancerHealthProbePortAnnotation: "0",
			}),
			expectedErr: "invalid value for annotation hypershift.openshift.io/shared-load-balancer-health-probe-port: 0 (must be between 1 and 65535)",
		},
		{
			name: "invalid health probe port - out of range (too high)",
			hcp: newTestHCP(map[string]string{
				// This annotation is common to AWS and Azure. Test it only here.
				hyperv1.SharedLoadBalancerHealthProbePortAnnotation: "65536",
			}),
			expectedErr: "invalid value for annotation hypershift.openshift.io/shared-load-balancer-health-probe-port: 65536 (must be between 1 and 65535)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cm := &corev1.ConfigMap{
				Data: map[string]string{},
			}
			cpContext := component.WorkloadContext{
				HCP: tt.hcp,
			}
			err := adaptConfig(cpContext, cm)
			if err == nil {
				t.Fatalf("expected error but got none")
			}
			if tt.expectedErr != "" && !strings.Contains(err.Error(), tt.expectedErr) {
				t.Fatalf("expected error to contain %q, but got: %v", tt.expectedErr, err)
			}
		})
	}
}

func TestReconcileCloudConfig(t *testing.T) {
	t.Parallel()

	t.Run("When platform is Azure and azure-cloud-config does not exist, it should seed an identical ConfigMap", func(t *testing.T) {
		t.Parallel()
		g := NewGomegaWithT(t)

		hcp := newTestHCP(nil)
		hcp.Name = "test-hcp"
		hcp.Namespace = "test-ns"
		hcp.UID = "hcp-uid"

		fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				gvk := obj.GetObjectKind().GroupVersionKind()
				defer obj.GetObjectKind().SetGroupVersionKind(gvk)
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
		applyProvider := upsert.NewApplyProvider(true)
		cpContext := component.ControlPlaneContext{
			Context:       t.Context(),
			Client:        fakeClient,
			HCP:           hcp,
			ApplyProvider: applyProvider,
		}

		g.Expect(ReconcileCloudConfig(cpContext)).To(Succeed())

		seeded := &corev1.ConfigMap{}
		g.Expect(fakeClient.Get(t.Context(), client.ObjectKey{Namespace: "test-ns", Name: "azure-cloud-config"}, seeded)).To(Succeed())
		g.Expect(seeded.Data[ConfigKey]).To(ContainSubstring(`"subscriptionId": "my-subscription-id"`))
		g.Expect(seeded.Annotations).To(HaveKey(upsert.DesiredStateHashAnnotation))

		// Subsequent component ApplyManifest must be a no-op.
		cm := &corev1.ConfigMap{}
		_, _, err := assets.LoadManifestInto(ComponentName, "config.yaml", cm)
		g.Expect(err).NotTo(HaveOccurred())
		cm.SetNamespace("test-ns")
		config.OwnerRefFrom(hcp).ApplyTo(cm)
		g.Expect(adaptConfig(component.WorkloadContext{Context: t.Context(), Client: fakeClient, HCP: hcp}, cm)).To(Succeed())

		res, err := applyProvider.ApplyManifest(t.Context(), fakeClient, cm)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res).To(Equal(controllerutil.OperationResultNone))
		g.Expect(applyProvider.ValidateUpdateEvents(0)).To(Succeed())
	})

	t.Run("When azure-cloud-config already exists, it should leave it untouched", func(t *testing.T) {
		t.Parallel()
		g := NewGomegaWithT(t)

		hcp := newTestHCP(nil)
		hcp.Namespace = "test-ns"
		existing := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "azure-cloud-config", Namespace: "test-ns"},
			Data:       map[string]string{ConfigKey: "existing-config"},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(existing).Build()
		cpContext := component.ControlPlaneContext{
			Context:       t.Context(),
			Client:        fakeClient,
			HCP:           hcp,
			ApplyProvider: upsert.NewApplyProvider(false),
		}

		g.Expect(ReconcileCloudConfig(cpContext)).To(Succeed())

		got := &corev1.ConfigMap{}
		g.Expect(fakeClient.Get(t.Context(), client.ObjectKey{Namespace: "test-ns", Name: "azure-cloud-config"}, got)).To(Succeed())
		g.Expect(got.Data[ConfigKey]).To(Equal("existing-config"))
	})

	t.Run("When platform is not Azure, it should do nothing", func(t *testing.T) {
		t.Parallel()
		g := NewGomegaWithT(t)

		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "aws-hcp", Namespace: "test-ns"},
			Spec:       hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform}},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
		cpContext := component.ControlPlaneContext{
			Context:       t.Context(),
			Client:        fakeClient,
			HCP:           hcp,
			ApplyProvider: upsert.NewApplyProvider(false),
		}

		g.Expect(ReconcileCloudConfig(cpContext)).To(Succeed())

		got := &corev1.ConfigMap{}
		err := fakeClient.Get(t.Context(), client.ObjectKey{Namespace: "test-ns", Name: "azure-cloud-config"}, got)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})
}
