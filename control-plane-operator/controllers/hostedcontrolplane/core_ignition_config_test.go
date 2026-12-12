package hostedcontrolplane

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/support/api"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func TestReconcileCoreIgnitionConfig(t *testing.T) {
	const namespace = "test-namespace"

	const (
		fipsConfig       = "ignition-config-fips"
		sshConfig        = "ignition-config-worker-ssh"
		digestMirrors    = "ignition-config-40-image-content-source"
		tagMirrorsConfig = "ignition-config-40-image-tag-mirrors"
	)

	// expectedTagMirrorsConfig is the exact manifest handed to the machine config
	// operator. It feeds the NodePool config hash, so a change here rolls out every
	// NodePool of every HostedCluster that sets imageTagMirrors.
	const expectedTagMirrorsConfig = `apiVersion: config.openshift.io/v1
kind: ImageTagMirrorSet
metadata:
  labels:
    machineconfiguration.openshift.io/role: worker
  name: cluster
spec:
  imageTagMirrors:
  - mirrors:
    - mirror-b.example.com/team
    - mirror-a.example.com/team
    source: quay.io/team
  - mirrors:
    - mirror-a.example.com/example-org
    source: '*.example.org'
status: {}
`

	contentSources := []hyperv1.ImageContentSource{
		{Source: "quay.io/team", Mirrors: []string{"mirror-a.example.com/team"}},
	}
	tagMirrors := []hyperv1.ImageTagMirror{
		{Source: "quay.io/team", Mirrors: []string{"mirror-b.example.com/team", "mirror-a.example.com/team"}},
		{Source: "*.example.org", Mirrors: []string{"mirror-a.example.com/example-org"}},
	}
	staleConfigMap := func(name string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
				Labels:    map[string]string{"hypershift.openshift.io/core-ignition-config": "true"},
			},
			Data: map[string]string{"config": "stale"},
		}
	}

	testCases := []struct {
		name                string
		existing            []client.Object
		imageContentSources []hyperv1.ImageContentSource
		imageTagMirrors     []hyperv1.ImageTagMirror
		expectedConfigMaps  []string
	}{
		{
			name:               "When no image mirrors are set, it should create only the fips and ssh configs",
			expectedConfigMaps: []string{fipsConfig, sshConfig},
		},
		{
			name:                "When only imageContentSources is set, it should not create the image tag mirrors config",
			imageContentSources: contentSources,
			expectedConfigMaps:  []string{digestMirrors, fipsConfig, sshConfig},
		},
		{
			name:               "When only imageTagMirrors is set, it should create the image tag mirrors config and no image content source config",
			imageTagMirrors:    tagMirrors,
			expectedConfigMaps: []string{tagMirrorsConfig, fipsConfig, sshConfig},
		},
		{
			name:                "When imageContentSources and imageTagMirrors are set, it should create a config for each",
			imageContentSources: contentSources,
			imageTagMirrors:     tagMirrors,
			expectedConfigMaps:  []string{digestMirrors, tagMirrorsConfig, fipsConfig, sshConfig},
		},
		{
			name:               "When imageTagMirrors is cleared, it should delete the image tag mirrors config",
			existing:           []client.Object{staleConfigMap(tagMirrorsConfig), staleConfigMap(digestMirrors)},
			expectedConfigMaps: []string{fipsConfig, sshConfig},
		},
		{
			name:               "When imageTagMirrors changes, it should replace the content of the image tag mirrors config",
			existing:           []client.Object{staleConfigMap(tagMirrorsConfig)},
			imageTagMirrors:    tagMirrors,
			expectedConfigMaps: []string{tagMirrorsConfig, fipsConfig, sshConfig},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "hcp", Namespace: namespace},
				Spec: hyperv1.HostedControlPlaneSpec{
					ImageContentSources: tc.imageContentSources,
					ImageTagMirrors:     tc.imageTagMirrors,
				},
			}
			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.existing...).Build()
			r := &HostedControlPlaneReconciler{
				Client: fakeClient,
				Log:    ctrl.LoggerFrom(t.Context()),
			}

			// Reconcile twice: the result must be stable.
			for range 2 {
				g.Expect(r.reconcileCoreIgnitionConfig(t.Context(), hcp, controllerutil.CreateOrUpdate)).To(Succeed())

				coreConfigs := &corev1.ConfigMapList{}
				g.Expect(fakeClient.List(t.Context(), coreConfigs, client.InNamespace(namespace), client.MatchingLabels{
					"hypershift.openshift.io/core-ignition-config": "true",
				})).To(Succeed())
				names := make([]string, 0, len(coreConfigs.Items))
				for _, cm := range coreConfigs.Items {
					names = append(names, cm.Name)
				}
				g.Expect(names).To(ConsistOf(tc.expectedConfigMaps))

				if len(tc.imageTagMirrors) > 0 {
					cm := manifests.ImageTagMirrorsIgnitionConfig(namespace)
					g.Expect(fakeClient.Get(t.Context(), client.ObjectKeyFromObject(cm), cm)).To(Succeed())
					g.Expect(cm.Data).To(Equal(map[string]string{"config": expectedTagMirrorsConfig}))
				}
				if len(tc.imageContentSources) > 0 {
					cm := manifests.ImageContentPolicyIgnitionConfig(namespace)
					g.Expect(fakeClient.Get(t.Context(), client.ObjectKeyFromObject(cm), cm)).To(Succeed())
					g.Expect(cm.Data["config"]).To(ContainSubstring("kind: ImageDigestMirrorSet"))
					g.Expect(cm.Data["config"]).ToNot(ContainSubstring("ImageTagMirrorSet"))
				}
			}
		})
	}
}
