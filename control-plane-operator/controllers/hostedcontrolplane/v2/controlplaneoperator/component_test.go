package controlplaneoperator

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/api"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/testutil"
	"github.com/openshift/hypershift/support/upsert"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestNewComponent(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name            string
		platformSpec    hyperv1.PlatformSpec
		bootstrapFlag   bool
		expectBootstrap bool
	}{
		{
			name: "When TokenMinterOfflineBootstrapEnabled is true on AWS, it should configure offline bootstrap on cloud-token-minter",
			platformSpec: hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS:  &hyperv1.AWSPlatformSpec{},
			},
			bootstrapFlag:   true,
			expectBootstrap: true,
		},
		{
			name: "When TokenMinterOfflineBootstrapEnabled is true on GCP, it should configure offline bootstrap on cloud-token-minter",
			platformSpec: hyperv1.PlatformSpec{
				Type: hyperv1.GCPPlatform,
				GCP:  &hyperv1.GCPPlatformSpec{},
			},
			bootstrapFlag:   true,
			expectBootstrap: true,
		},
		{
			name: "When TokenMinterOfflineBootstrapEnabled is false on AWS, it should omit offline bootstrap args",
			platformSpec: hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS:  &hyperv1.AWSPlatformSpec{},
			},
			bootstrapFlag:   false,
			expectBootstrap: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hc := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "clusters",
				},
			}
			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "clusters-test-cluster",
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					InfraID:   "test-infra-id",
					IssuerURL: "https://oidc.example.com/test-cluster",
					Platform:  tc.platformSpec,
				},
			}

			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
			cpContext := component.ControlPlaneContext{
				Context:                            t.Context(),
				Client:                             fakeClient,
				ReleaseImageProvider:               testutil.FakeImageProvider(),
				HCP:                                hcp,
				ApplyProvider:                      upsert.NewApplyProvider(true),
				OmitOwnerReference:                 true,
				SkipPredicate:                      true,
				SkipCertificateSigning:             true,
				TokenMinterOfflineBootstrapEnabled: tc.bootstrapFlag,
			}

			cpo := NewComponent(&ControlPlaneOperatorOptions{
				HostedCluster:  hc,
				Image:          "registry.redhat.io/openshift4/ose-hypershift-control-plane-operator:v4.19",
				UtilitiesImage: "registry.redhat.io/openshift4/ose-hypershift-control-plane-operator:v4.19",
			})
			g.Expect(cpo.Reconcile(cpContext)).To(Succeed())

			deployment := &appsv1.Deployment{}
			g.Expect(fakeClient.Get(t.Context(), crclient.ObjectKey{Namespace: hcp.Namespace, Name: ComponentName}, deployment)).To(Succeed())

			minter := podspec.FindContainer("cloud-token-minter", deployment.Spec.Template.Spec.Containers)
			g.Expect(minter).NotTo(BeNil())
			if tc.expectBootstrap {
				g.Expect(minter.Args).To(ContainElements(
					"--bootstrap-signing-key-secret-name=sa-signing-key",
					"--bootstrap-signing-key-secret-namespace=clusters-test-cluster",
					"--bootstrap-issuer-url=https://oidc.example.com/test-cluster",
				))
			} else {
				g.Expect(minter.Args).NotTo(ContainElement("--bootstrap-signing-key-secret-name=sa-signing-key"))
			}
		})
	}
}
