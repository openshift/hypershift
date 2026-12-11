package openstack

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/api/util/ipnet"
	"github.com/openshift/hypershift/support/api"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/upsert"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestGetCloudConfig(t *testing.T) {
	tests := []struct {
		name              string
		hcpSpec           *hyperv1.HostedControlPlaneSpec
		credentialsSecret *corev1.Secret
		expectedConfig    string
	}{
		{
			name: "basic config",
			hcpSpec: &hyperv1.HostedControlPlaneSpec{
				Networking: hyperv1.ClusterNetworking{
					MachineNetwork: []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.0.0/24")}},
				},
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.OpenStackPlatform,
					OpenStack: &hyperv1.OpenStackPlatformSpec{
						IdentityRef: hyperv1.OpenStackIdentityReference{
							CloudName: "test-cloud",
						},
					},
				},
			},
			credentialsSecret: &corev1.Secret{
				Data: map[string][]byte{
					CloudConfigKey: []byte(""),
				},
			},
			expectedConfig: `[Global]
use-clouds = true
clouds-file = /etc/openstack/secret/clouds.yaml
cloud = test-cloud

[LoadBalancer]
max-shared-lb = 1
manage-security-groups = true

[Networking]
address-sort-order = 192.168.0.0/24
`,
		},
		{
			name: "with external network",
			hcpSpec: &hyperv1.HostedControlPlaneSpec{
				Networking: hyperv1.ClusterNetworking{
					MachineNetwork: []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.0.0/24")}},
				},
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.OpenStackPlatform,
					OpenStack: &hyperv1.OpenStackPlatformSpec{
						IdentityRef: hyperv1.OpenStackIdentityReference{
							CloudName: "test-cloud",
						},
						ExternalNetwork: &hyperv1.NetworkParam{
							ID: ptr.To("external-network-id"),
						},
					},
				},
			},
			credentialsSecret: &corev1.Secret{
				Data: map[string][]byte{
					CloudConfigKey: []byte(""),
				},
			},
			expectedConfig: `[Global]
use-clouds = true
clouds-file = /etc/openstack/secret/clouds.yaml
cloud = test-cloud

[LoadBalancer]
max-shared-lb = 1
manage-security-groups = true
floating-network-id = external-network-id

[Networking]
address-sort-order = 192.168.0.0/24
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := getCloudConfig(*tt.hcpSpec, tt.credentialsSecret)
			if config != tt.expectedConfig {
				t.Errorf("expected %q, got %q", tt.expectedConfig, config)
			}
		})
	}
}

func TestReconcileCloudConfig(t *testing.T) {
	t.Parallel()

	t.Run("When platform is OpenStack and openstack-cloud-config does not exist, it should seed the ConfigMap", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		creds := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "os-creds", Namespace: "test-ns"},
			Data:       map[string][]byte{CloudConfigKey: []byte("")},
		}
		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-ns", UID: "hcp-uid"},
			Spec: hyperv1.HostedControlPlaneSpec{
				Networking: hyperv1.ClusterNetworking{
					MachineNetwork: []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.0.0/24")}},
				},
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.OpenStackPlatform,
					OpenStack: &hyperv1.OpenStackPlatformSpec{
						IdentityRef: hyperv1.OpenStackIdentityReference{
							Name:      "os-creds",
							CloudName: "test-cloud",
						},
					},
				},
			},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(creds).Build()
		cpContext := component.ControlPlaneContext{
			Context:       t.Context(),
			Client:        fakeClient,
			HCP:           hcp,
			ApplyProvider: upsert.NewApplyProvider(false),
		}

		g.Expect(ReconcileCloudConfig(cpContext)).To(Succeed())

		seeded := &corev1.ConfigMap{}
		g.Expect(fakeClient.Get(t.Context(), client.ObjectKey{Namespace: "test-ns", Name: "openstack-cloud-config"}, seeded)).To(Succeed())
		g.Expect(seeded.Data[CloudConfigKey]).To(ContainSubstring("cloud = test-cloud"))
		g.Expect(seeded.Annotations).To(HaveKey(upsert.DesiredStateHashAnnotation))
	})

	t.Run("When platform is not OpenStack, it should do nothing", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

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
		err := fakeClient.Get(t.Context(), client.ObjectKey{Namespace: "test-ns", Name: "openstack-cloud-config"}, got)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})
}
