package cvo

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/common"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/testutil"
	"github.com/openshift/hypershift/support/util/fakeimagemetadataprovider"

	configv1 "github.com/openshift/api/config/v1"
	libgocrypto "github.com/openshift/library-go/pkg/crypto"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPreparePayloadScript(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		platformType hyperv1.PlatformType
		oauthEnabled bool
		featureSet   configv1.FeatureSet
		assertions   func(g Gomega, script string)
	}{
		{
			name:         "When platform is AWS and oauth is enabled, it should not remove the oauth console manifest",
			platformType: hyperv1.AWSPlatform,
			oauthEnabled: true,
			featureSet:   configv1.Default,
			assertions: func(g Gomega, script string) {
				g.Expect(script).NotTo(ContainSubstring("0000_50_console-operator_01-oauth.yaml"))
			},
		},
		{
			name:         "When platform is AWS and oauth is disabled, it should contain rm command for oauth manifest",
			platformType: hyperv1.AWSPlatform,
			oauthEnabled: false,
			featureSet:   configv1.Default,
			assertions: func(g Gomega, script string) {
				g.Expect(script).To(ContainSubstring("rm -f /var/payload/release-manifests/0000_50_console-operator_01-oauth.yaml"))
			},
		},
		{
			name:         "When platform is IBMCloud, it should NOT remove the ibm-cloud-managed storage operator deployment manifest",
			platformType: hyperv1.IBMCloudPlatform,
			oauthEnabled: true,
			featureSet:   configv1.Default,
			assertions: func(g Gomega, script string) {
				g.Expect(script).NotTo(ContainSubstring("rm -f /var/payload/release-manifests/0000_50_cluster-storage-operator_10_deployment-ibm-cloud-managed.yaml"))
				g.Expect(script).NotTo(ContainSubstring("rm -f /var/payload/release-manifests/0000_50_cluster-csi-snapshot-controller-operator_07_deployment-ibm-cloud-managed.yaml"))
				g.Expect(script).NotTo(ContainSubstring("rm -f /var/payload/release-manifests/0000_50_cluster-kube-storage-version-migrator-operator_07_deployment-ibm-cloud-managed.yaml"))
				g.Expect(script).NotTo(ContainSubstring("rm -f /var/payload/release-manifests/0000_50_cluster-kube-storage-version-migrator-operator_09_clusteroperator.yaml"))
			},
		},
		{
			name:         "When platform is PowerVS, it should NOT remove the ibm-cloud-managed storage operator deployment manifest",
			platformType: hyperv1.PowerVSPlatform,
			oauthEnabled: true,
			featureSet:   configv1.Default,
			assertions: func(g Gomega, script string) {
				g.Expect(script).NotTo(ContainSubstring("rm -f /var/payload/release-manifests/0000_50_cluster-storage-operator_10_deployment-ibm-cloud-managed.yaml"))
				g.Expect(script).NotTo(ContainSubstring("rm -f /var/payload/release-manifests/0000_50_cluster-csi-snapshot-controller-operator_07_deployment-ibm-cloud-managed.yaml"))
				g.Expect(script).NotTo(ContainSubstring("rm -f /var/payload/release-manifests/0000_50_cluster-kube-storage-version-migrator-operator_07_deployment-ibm-cloud-managed.yaml"))
				g.Expect(script).NotTo(ContainSubstring("rm -f /var/payload/release-manifests/0000_50_cluster-kube-storage-version-migrator-operator_09_clusteroperator.yaml"))
			},
		},
		{
			name:         "When platform is AWS (default), it should remove the kube-storage-version-migrator-operator manifests",
			platformType: hyperv1.AWSPlatform,
			oauthEnabled: true,
			featureSet:   configv1.Default,
			assertions: func(g Gomega, script string) {
				g.Expect(script).To(ContainSubstring("rm -f /var/payload/release-manifests/0000_50_cluster-storage-operator_10_deployment-ibm-cloud-managed.yaml"))
				g.Expect(script).To(ContainSubstring("rm -f /var/payload/release-manifests/0000_50_cluster-csi-snapshot-controller-operator_07_deployment-ibm-cloud-managed.yaml"))
				g.Expect(script).To(ContainSubstring("rm -f /var/payload/release-manifests/0000_50_cluster-kube-storage-version-migrator-operator_07_deployment-ibm-cloud-managed.yaml"))
				g.Expect(script).To(ContainSubstring("rm -f /var/payload/release-manifests/0000_50_cluster-kube-storage-version-migrator-operator_09_clusteroperator.yaml"))
			},
		},
		{
			// NOTE: configv1.Default is "", but adaptDeployment normalizes it to "Default"
			// before calling preparePayloadScript. We pass the normalized value here.
			name:         "When featureSet is Default, it should include Default in the feature-set filter script",
			platformType: hyperv1.AWSPlatform,
			oauthEnabled: true,
			featureSet:   configv1.FeatureSet("Default"),
			assertions: func(g Gomega, script string) {
				g.Expect(script).To(ContainSubstring(`=~ "Default"`))
			},
		},
		{
			name:         "When featureSet is TechPreviewNoUpgrade, it should include TechPreviewNoUpgrade in the feature-set filter script",
			platformType: hyperv1.AWSPlatform,
			oauthEnabled: true,
			featureSet:   configv1.TechPreviewNoUpgrade,
			assertions: func(g Gomega, script string) {
				g.Expect(script).To(ContainSubstring(`=~ "TechPreviewNoUpgrade"`))
			},
		},
		{
			name:         "When called, it should always start with cp -R /manifests to /var/payload/",
			platformType: hyperv1.AWSPlatform,
			oauthEnabled: true,
			featureSet:   configv1.Default,
			assertions: func(g Gomega, script string) {
				g.Expect(strings.HasPrefix(script, "cp -R /manifests /var/payload/")).To(BeTrue(),
					"script should start with 'cp -R /manifests /var/payload/'")
			},
		},
		{
			name:         "When called, it should always contain the cleanup yaml generation (0000_01_cleanup.yaml)",
			platformType: hyperv1.AWSPlatform,
			oauthEnabled: true,
			featureSet:   configv1.Default,
			assertions: func(g Gomega, script string) {
				g.Expect(script).To(ContainSubstring("0000_01_cleanup.yaml"))
			},
		},
		{
			name:         "When called, it should omit the packageserver PDB manifest from the payload",
			platformType: hyperv1.AWSPlatform,
			oauthEnabled: true,
			featureSet:   configv1.Default,
			assertions: func(g Gomega, script string) {
				g.Expect(script).To(ContainSubstring("rm -f /var/payload/release-manifests/0000_50_olm_00-packageserver.pdb.yaml"))
			},
		},
		{
			// Payloads built after openshift/api#3155 ship the CVO CRDs
			// (clusterversions, clusteroperators, clusterversionoperators) from the
			// openshift/api image via /release-manifests only, while
			// cluster-version-operator#1507 removes them from the CVO image and
			// therefore from /manifests. The bootstrap init container applies CRDs
			// from /var/payload/manifests only, so they must be copied over. The
			// guards keep this a no-op for older payloads that already ship the
			// CRDs in /manifests, and tolerate payloads that ship them in neither
			// directory.
			name:         "When CVO CRDs are missing from manifests, it should copy them from release-manifests",
			platformType: hyperv1.AWSPlatform,
			oauthEnabled: true,
			featureSet:   configv1.Default,
			assertions: func(g Gomega, script string) {
				g.Expect(script).To(ContainSubstring("for crd in /var/payload/release-manifests/0000_00_cluster-version-operator_01_*.crd.yaml; do"))
				g.Expect(script).To(ContainSubstring(`if [[ -f "$crd" ]] && [[ ! -f "/var/payload/manifests/${crd##*/}" ]]; then`))
				g.Expect(script).To(ContainSubstring(`cp "$crd" /var/payload/manifests/`))
			},
		},
		{
			// The copy must happen after /release-manifests is staged into
			// /var/payload and before the feature-set filter, so the filter prunes
			// the copied clusterversions CRD variants (keeping the one matching the
			// requested feature set) exactly like it does for older payloads.
			name:         "When called, the CRD copy should run after staging release-manifests and before the feature-set filter",
			platformType: hyperv1.AWSPlatform,
			oauthEnabled: true,
			featureSet:   configv1.Default,
			assertions: func(g Gomega, script string) {
				crdCopyIdx := strings.Index(script, "for crd in /var/payload/release-manifests/0000_00_cluster-version-operator_01_*.crd.yaml")
				releaseStagingIdx := strings.Index(script, "cp -R /release-manifests /var/payload/")
				filterIdx := strings.Index(script, "for file in $(find /var/payload/manifests/")
				g.Expect(releaseStagingIdx).To(BeNumerically(">=", 0))
				g.Expect(crdCopyIdx).To(BeNumerically(">=", 0))
				g.Expect(filterIdx).To(BeNumerically(">=", 0))
				g.Expect(crdCopyIdx).To(BeNumerically(">", releaseStagingIdx))
				g.Expect(crdCopyIdx).To(BeNumerically("<", filterIdx))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			script := preparePayloadScript(tt.platformType, tt.oauthEnabled, tt.featureSet)
			tt.assertions(g, script)
		})
	}
}

func TestBootstrapScriptAppliesClusterVersionCRDBeforeClusterVersion(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	deployment, err := assets.LoadDeploymentManifest(ComponentName)
	g.Expect(err).ToNot(HaveOccurred())

	bootstrap := podspec.FindContainer("bootstrap", deployment.Spec.Template.Spec.InitContainers)
	g.Expect(bootstrap).ToNot(BeNil())
	g.Expect(bootstrap.Args).To(HaveLen(2))
	script := bootstrap.Args[1]

	// The ClusterVersion CRD must be applied before the ClusterVersion object is
	// created. The prepare-payload init container copies the CVO CRDs into
	// /var/payload/manifests regardless of whether the payload ships them in
	// /manifests (older payloads) or only in /release-manifests (payloads built
	// after openshift/api#3155 and cluster-version-operator#1507).
	g.Expect(script).To(ContainSubstring("clusterversion_crds=(/var/payload/manifests/0000_00_cluster-version-operator_01_clusterversions*)"))
	crdApplyIdx := strings.Index(script, `oc apply -f "${clusterversion_crds[@]}"`)
	clusterVersionApplyIdx := strings.Index(script, "oc apply -f /tmp/clusterversion.json")
	g.Expect(crdApplyIdx).To(BeNumerically(">=", 0))
	g.Expect(clusterVersionApplyIdx).To(BeNumerically(">=", 0))
	g.Expect(crdApplyIdx).To(BeNumerically("<", clusterVersionApplyIdx))

	// An unexpectedly missing CRD must not crash the bootstrap container on an
	// unexpanded glob (a crashlooping init container is a total control plane
	// outage); the clusterversion apply below surfaces a clear error instead.
	g.Expect(script).To(ContainSubstring("shopt -s nullglob"))
	g.Expect(script).To(ContainSubstring("if [[ ${#clusterversion_crds[@]} -gt 0 ]]; then"))
}

func TestResourcesToRemove(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		platformType hyperv1.PlatformType
		assertions   func(g Gomega, resources []string)
	}{
		{
			name:         "When platform is IBMCloud, it should return IBM-specific resources without CRDs",
			platformType: hyperv1.IBMCloudPlatform,
			assertions: func(g Gomega, resources []string) {
				g.Expect(resources).To(ContainElement("packageserver-pdb"))
				g.Expect(resources).To(ContainElement("network-operator"))
				g.Expect(resources).To(ContainElement("default-account-cluster-network-operator"))
				g.Expect(resources).To(ContainElement("cluster-node-tuning-operator"))
				g.Expect(resources).To(ContainElement("cluster-image-registry-operator"))
				g.Expect(resources).NotTo(ContainElement("machineconfigs.machineconfiguration.openshift.io"))
				g.Expect(resources).NotTo(ContainElement("machineconfigpools.machineconfiguration.openshift.io"))
				g.Expect(resources).NotTo(ContainElement("kube-storage-version-migrator-operator"))
				g.Expect(resources).NotTo(ContainElement("migrator"))
			},
		},
		{
			name:         "When platform is PowerVS, it should return the same resources as IBMCloud",
			platformType: hyperv1.PowerVSPlatform,
			assertions: func(g Gomega, resources []string) {
				g.Expect(resources).To(ContainElement("network-operator"))
				g.Expect(resources).To(ContainElement("default-account-cluster-network-operator"))
				g.Expect(resources).To(ContainElement("cluster-node-tuning-operator"))
				g.Expect(resources).To(ContainElement("cluster-image-registry-operator"))
				g.Expect(resources).NotTo(ContainElement("machineconfigs.machineconfiguration.openshift.io"))
			},
		},
		{
			name:         "When platform is AWS (default), it should return the full list including CRDs and storage operators",
			platformType: hyperv1.AWSPlatform,
			assertions: func(g Gomega, resources []string) {
				g.Expect(resources).To(ContainElement("packageserver-pdb"))
				g.Expect(resources).To(ContainElement("machineconfigs.machineconfiguration.openshift.io"))
				g.Expect(resources).To(ContainElement("machineconfigpools.machineconfiguration.openshift.io"))
				g.Expect(resources).To(ContainElement("network-operator"))
				g.Expect(resources).To(ContainElement("cluster-storage-operator"))
				g.Expect(resources).To(ContainElement("csi-snapshot-controller-operator"))
				g.Expect(resources).To(ContainElement("aws-ebs-csi-driver-operator"))
				g.Expect(resources).To(ContainElement("aws-ebs-csi-driver-controller"))
				g.Expect(resources).To(ContainElement("csi-snapshot-controller"))
				g.Expect(resources).To(ContainElement("kube-storage-version-migrator-operator"))
				g.Expect(resources).To(ContainElement("migrator"))
			},
		},
		{
			name:         "When platform is GCP, it should return the full list including GCP PD CSI driver operator and controller",
			platformType: hyperv1.GCPPlatform,
			assertions: func(g Gomega, resources []string) {
				g.Expect(resources).To(ContainElement("cluster-storage-operator"))
				g.Expect(resources).To(ContainElement("csi-snapshot-controller-operator"))
				g.Expect(resources).To(ContainElement("gcp-pd-csi-driver-operator"))
				g.Expect(resources).To(ContainElement("gcp-pd-csi-driver-controller"))
				g.Expect(resources).To(ContainElement("csi-snapshot-controller"))
			},
		},
		{
			name:         "When platform is IBMCloud, it should return fewer resources than the default platform",
			platformType: hyperv1.IBMCloudPlatform,
			assertions: func(g Gomega, resources []string) {
				defaultResources := extractResourceNames(resourcesToRemove(hyperv1.AWSPlatform))
				g.Expect(len(resources)).To(BeNumerically("<", len(defaultResources)),
					"IBMCloud should have fewer resources to remove than the default platform")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			objects := resourcesToRemove(tt.platformType)
			names := extractResourceNames(objects)
			tt.assertions(g, names)
		})
	}
}

func extractResourceNames(objects []client.Object) []string {
	names := make([]string, 0, len(objects))
	for _, obj := range objects {
		names = append(names, obj.GetName())
	}
	return names
}

func createTestContext(hcp *hyperv1.HostedControlPlane, additionalObjects ...client.Object) component.WorkloadContext {
	pullSecret := common.PullSecret(hcp.Namespace)
	pullSecret.Data = map[string][]byte{
		corev1.DockerConfigJsonKey: []byte(`{"auths":{"test.registry":{"auth":"dGVzdDp0ZXN0"}}}`),
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(api.Scheme).
		WithObjects(pullSecret).
		WithObjects(additionalObjects...).
		Build()

	fakeImageProvider := &fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
		Digest: "sha256:1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",
	}

	if hcp.Spec.ReleaseImage == "" {
		hcp.Spec.ReleaseImage = "quay.io/openshift-release-dev/ocp-release:4.18.0-x86_64"
	}

	return component.WorkloadContext{
		Context:               context.Background(),
		Client:                fakeClient,
		HCP:                   hcp,
		ReleaseImageProvider:  testutil.FakeImageProvider(),
		ImageMetadataProvider: fakeImageProvider,
	}
}

func featureGateConfigMap(namespace, manifest string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.FeatureGateConfigMapName, Namespace: namespace},
		Data:       map[string]string{config.FeatureGateConfigKey: manifest},
	}
}

func TestAdaptDeploymentClusterVersionCapabilities(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                string
		featureSet          configv1.FeatureSet
		omitConfiguration   bool
		releaseVersion      string
		expectCompatibility bool
	}{
		{name: "When configuration is omitted on 5.1, it should enable compatibility requirements", omitConfiguration: true, releaseVersion: "5.1.0", expectCompatibility: true},
		{name: "When the release is before 5.1, it should not enable compatibility requirements", featureSet: configv1.Default, releaseVersion: "5.0.0", expectCompatibility: false},
		{name: "When the feature set is Default on 5.1, it should enable compatibility requirements", featureSet: configv1.Default, releaseVersion: "5.1.0", expectCompatibility: true},
		{name: "When the feature set is TechPreviewNoUpgrade on 5.1, it should enable compatibility requirements", featureSet: configv1.TechPreviewNoUpgrade, releaseVersion: "5.1.0", expectCompatibility: true},
		{name: "When the feature set is DevPreviewNoUpgrade on 5.1, it should enable compatibility requirements", featureSet: configv1.DevPreviewNoUpgrade, releaseVersion: "5.1.0", expectCompatibility: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			deployment, err := assets.LoadDeploymentManifest(ComponentName)
			g.Expect(err).ToNot(HaveOccurred())
			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-ns"},
				Spec: hyperv1.HostedControlPlaneSpec{
					ClusterID: "test-cluster-id",
					Platform:  hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
					Configuration: &hyperv1.ClusterConfiguration{FeatureGate: &configv1.FeatureGateSpec{
						FeatureGateSelection: configv1.FeatureGateSelection{FeatureSet: test.featureSet},
					}},
				},
			}
			if test.omitConfiguration {
				hcp.Spec.Configuration = nil
			}
			cpContext := createTestContext(hcp, featureGateConfigMap(hcp.Namespace, "{}"))
			cpContext.ReleaseImageProvider = testutil.FakeImageProvider(testutil.WithVersion(test.releaseVersion))

			err = (&clusterVersionOperator{}).adaptDeployment(cpContext, deployment)
			g.Expect(err).ToNot(HaveOccurred())

			bootstrap := podspec.FindContainer("bootstrap", deployment.Spec.Template.Spec.InitContainers)
			g.Expect(bootstrap).ToNot(BeNil())
			var clusterVersion configv1.ClusterVersion
			for _, env := range bootstrap.Env {
				if env.Name == "CLUSTER_VERSION_JSON" {
					err = json.Unmarshal([]byte(env.Value), &clusterVersion)
					break
				}
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(clusterVersion.Spec.Capabilities.AdditionalEnabledCapabilities).To(ContainElement(configv1.ClusterVersionCapabilityBuild))
			if test.expectCompatibility {
				g.Expect(clusterVersion.Spec.Capabilities.AdditionalEnabledCapabilities).To(ContainElement(configv1.ClusterVersionCapabilityCompatibilityRequirements))
			} else {
				g.Expect(clusterVersion.Spec.Capabilities.AdditionalEnabledCapabilities).ToNot(ContainElement(configv1.ClusterVersionCapabilityCompatibilityRequirements))
			}
		})
	}
}

func TestAdaptDeployment(t *testing.T) {
	t.Parallel()

	const (
		supportedReleaseVersion   = "5.1.0-rc.0"
		unsupportedReleaseVersion = "5.0.0"
		defaultTLSMinVersion      = "--tls-min-version=VersionTLS12"
		defaultCipherSuites       = "--tls-cipher-suites=TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256"
		tlsGroupsEnabled          = `{"status":{"featureGates":[{"enabled":[{"name":"TLSGroupPreferences"}]}]}}`
		tlsGroupsDisabled         = `{"status":{"featureGates":[{"disabled":[{"name":"TLSGroupPreferences"}]}]}}`
	)
	defaultTLSGroups := "--tls-curve-preferences=4588,29,23,24"
	allSupportedTLSGroups := "--tls-curve-preferences=25,23,24,29,4588,4587,4589"
	if libgocrypto.IsFIPSEnabled() {
		defaultTLSGroups = "--tls-curve-preferences=23,24"
		allSupportedTLSGroups = "--tls-curve-preferences=25,23,24"
	}
	supportedGroups := []configv1.TLSGroup{
		configv1.TLSGroupSecP521r1,
		configv1.TLSGroupSecP256r1,
		configv1.TLSGroupSecP384r1,
		configv1.TLSGroupX25519,
		configv1.TLSGroupX25519MLKEM768,
		configv1.TLSGroupSecP256r1MLKEM768,
		configv1.TLSGroupSecP384r1MLKEM1024,
	}

	defaultHCP := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-ns"},
		Spec: hyperv1.HostedControlPlaneSpec{
			Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
		},
	}

	hcpWithCustomGroups := func(groups []configv1.TLSGroup) *hyperv1.HostedControlPlane {
		return &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-ns"},
			Spec: hyperv1.HostedControlPlaneSpec{
				Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
				Configuration: &hyperv1.ClusterConfiguration{APIServer: &configv1.APIServerSpec{
					TLSSecurityProfile: &configv1.TLSSecurityProfile{
						Type: configv1.TLSProfileCustomType,
						Custom: &configv1.CustomTLSProfile{TLSProfileSpec: configv1.TLSProfileSpec{
							Groups: groups,
						}},
					},
				}},
			},
		}
	}

	testCases := []struct {
		name                  string
		hcp                   *hyperv1.HostedControlPlane
		releaseVersion        string
		featureGateManifest   string
		expectedTLSMinVersion string
		expectedCipherSuites  string
		expectedTLSGroups     string
		expectedError         string
	}{
		{
			name:                  "When TLS groups are enabled and configuration is omitted, it should use default TLS groups",
			hcp:                   defaultHCP,
			releaseVersion:        supportedReleaseVersion,
			featureGateManifest:   tlsGroupsEnabled,
			expectedTLSMinVersion: defaultTLSMinVersion,
			expectedCipherSuites:  defaultCipherSuites,
			expectedTLSGroups:     defaultTLSGroups,
		},
		{
			name:                  "When the TLS groups feature gate is disabled, it should omit the curve preferences flag",
			hcp:                   defaultHCP,
			releaseVersion:        supportedReleaseVersion,
			featureGateManifest:   tlsGroupsDisabled,
			expectedTLSMinVersion: defaultTLSMinVersion,
			expectedCipherSuites:  defaultCipherSuites,
		},
		{
			name:           "When the control plane payload supports TLS groups and the feature gate ConfigMap is missing, it should return an error",
			hcp:            defaultHCP,
			releaseVersion: supportedReleaseVersion,
			expectedError:  "failed to check TLS groups feature gate",
		},
		{
			name:                  "When the control plane payload predates TLS group support and the gate is enabled, it should omit the curve preferences flag",
			hcp:                   defaultHCP,
			releaseVersion:        unsupportedReleaseVersion,
			featureGateManifest:   tlsGroupsEnabled,
			expectedTLSMinVersion: defaultTLSMinVersion,
			expectedCipherSuites:  defaultCipherSuites,
		},
		{
			name:                  "When the control plane payload predates TLS group support and the gate is disabled, it should omit the curve preferences flag",
			hcp:                   defaultHCP,
			releaseVersion:        unsupportedReleaseVersion,
			featureGateManifest:   tlsGroupsDisabled,
			expectedTLSMinVersion: defaultTLSMinVersion,
			expectedCipherSuites:  defaultCipherSuites,
		},
		{
			name:                  "When the control plane payload predates TLS group support and the feature gate ConfigMap is missing, it should omit the curve preferences flag without error",
			hcp:                   defaultHCP,
			releaseVersion:        unsupportedReleaseVersion,
			expectedTLSMinVersion: defaultTLSMinVersion,
			expectedCipherSuites:  defaultCipherSuites,
		},
		{
			name:                "When TLS profile has empty cipher suites list, it should not add tls-cipher-suites flag",
			releaseVersion:      supportedReleaseVersion,
			featureGateManifest: tlsGroupsEnabled,
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-ns"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
					Configuration: &hyperv1.ClusterConfiguration{
						APIServer: &configv1.APIServerSpec{
							TLSSecurityProfile: &configv1.TLSSecurityProfile{
								Type: configv1.TLSProfileCustomType,
								Custom: &configv1.CustomTLSProfile{
									TLSProfileSpec: configv1.TLSProfileSpec{
										Ciphers:       []string{},
										MinTLSVersion: configv1.VersionTLS12,
									},
								},
							},
						},
					},
				},
			},
			expectedTLSMinVersion: "--tls-min-version=VersionTLS12",
			expectedCipherSuites:  "",
		},
		{
			name:                "When TLS profile has empty MinTLSVersion, it should not add tls-min-version flag",
			releaseVersion:      supportedReleaseVersion,
			featureGateManifest: tlsGroupsEnabled,
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-ns"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
					Configuration: &hyperv1.ClusterConfiguration{
						APIServer: &configv1.APIServerSpec{
							TLSSecurityProfile: &configv1.TLSSecurityProfile{
								Type: configv1.TLSProfileCustomType,
								Custom: &configv1.CustomTLSProfile{
									TLSProfileSpec: configv1.TLSProfileSpec{
										Ciphers:       []string{"ECDHE-RSA-AES128-GCM-SHA256"},
										MinTLSVersion: "",
									},
								},
							},
						},
					},
				},
			},
			expectedTLSMinVersion: "",
			expectedCipherSuites:  "--tls-cipher-suites=TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
		},
		{
			name:                "When TLS profile has both fields empty, it should not add any TLS flags",
			releaseVersion:      supportedReleaseVersion,
			featureGateManifest: tlsGroupsEnabled,
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-ns"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
					Configuration: &hyperv1.ClusterConfiguration{
						APIServer: &configv1.APIServerSpec{
							TLSSecurityProfile: &configv1.TLSSecurityProfile{
								Type: configv1.TLSProfileCustomType,
								Custom: &configv1.CustomTLSProfile{
									TLSProfileSpec: configv1.TLSProfileSpec{
										Ciphers:       []string{},
										MinTLSVersion: "",
									},
								},
							},
						},
					},
				},
			},
			expectedTLSMinVersion: "",
			expectedCipherSuites:  "",
		},
		{
			name:                "When TLS profile has both fields set and a single cipher suite, it should add both flags and a single cipher",
			releaseVersion:      supportedReleaseVersion,
			featureGateManifest: tlsGroupsEnabled,
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-ns"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
					Configuration: &hyperv1.ClusterConfiguration{
						APIServer: &configv1.APIServerSpec{
							TLSSecurityProfile: &configv1.TLSSecurityProfile{
								Type: configv1.TLSProfileCustomType,
								Custom: &configv1.CustomTLSProfile{
									TLSProfileSpec: configv1.TLSProfileSpec{
										Ciphers:       []string{"ECDHE-RSA-AES128-GCM-SHA256"},
										MinTLSVersion: configv1.VersionTLS12,
									},
								},
							},
						},
					},
				},
			},
			expectedTLSMinVersion: "--tls-min-version=VersionTLS12",
			expectedCipherSuites:  "--tls-cipher-suites=TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
		},
		{
			name:                "When TLS profile has both fields set and multiple cipher suites, it should add both flags and a comma-separated cipher list",
			releaseVersion:      supportedReleaseVersion,
			featureGateManifest: tlsGroupsEnabled,
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-ns"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
					Configuration: &hyperv1.ClusterConfiguration{
						APIServer: &configv1.APIServerSpec{
							TLSSecurityProfile: &configv1.TLSSecurityProfile{
								Type: configv1.TLSProfileCustomType,
								Custom: &configv1.CustomTLSProfile{
									TLSProfileSpec: configv1.TLSProfileSpec{
										Ciphers: []string{
											"ECDHE-ECDSA-AES128-GCM-SHA256",
											"ECDHE-RSA-AES256-GCM-SHA384",
										},
										MinTLSVersion: configv1.VersionTLS13,
									},
								},
							},
						},
					},
				},
			},
			expectedTLSMinVersion: "--tls-min-version=VersionTLS13",
			expectedCipherSuites:  "--tls-cipher-suites=TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384",
		},
		{
			name:                "When a custom TLS profile has no groups, it should omit the curve preferences flag",
			hcp:                 hcpWithCustomGroups([]configv1.TLSGroup{}),
			releaseVersion:      supportedReleaseVersion,
			featureGateManifest: tlsGroupsEnabled,
		},
		{
			name:                "When a custom TLS profile has a configured group, it should pass the curve ID",
			releaseVersion:      supportedReleaseVersion,
			featureGateManifest: tlsGroupsEnabled,
			hcp: hcpWithCustomGroups([]configv1.TLSGroup{
				configv1.TLSGroupSecP256r1,
			}),
			expectedTLSGroups: "--tls-curve-preferences=23",
		},
		{
			name:                "When a custom TLS profile has only unrecognized groups, it should omit the curve preferences flag",
			releaseVersion:      supportedReleaseVersion,
			featureGateManifest: tlsGroupsEnabled,
			hcp: hcpWithCustomGroups([]configv1.TLSGroup{
				"unrecognized-group",
			}),
		},
		{
			name:                "When TLS group preferences include unrecognized and supported groups, it should pass only supported curve IDs",
			releaseVersion:      supportedReleaseVersion,
			featureGateManifest: tlsGroupsEnabled,
			hcp: hcpWithCustomGroups([]configv1.TLSGroup{
				"unrecognized-group", configv1.TLSGroupSecP256r1,
			}),
			expectedTLSGroups: "--tls-curve-preferences=23",
		},
		{
			name:                "When a custom TLS profile has groups, it should pass the profile groups as numeric curve IDs",
			releaseVersion:      supportedReleaseVersion,
			featureGateManifest: tlsGroupsEnabled,
			hcp: hcpWithCustomGroups([]configv1.TLSGroup{
				configv1.TLSGroupSecP384r1, configv1.TLSGroupSecP256r1,
			}),
			expectedTLSGroups: "--tls-curve-preferences=24,23",
		},
		{
			name:                "When the control plane payload is 5.2, it should pass all supported configured groups",
			releaseVersion:      "5.2.0",
			featureGateManifest: tlsGroupsEnabled,
			hcp:                 hcpWithCustomGroups(supportedGroups),
			expectedTLSGroups:   allSupportedTLSGroups,
		},
		{
			name:                "When TLS profile type is Modern, it should set min version to TLS 1.3 and not add cipher suites flag",
			releaseVersion:      supportedReleaseVersion,
			featureGateManifest: tlsGroupsEnabled,
			hcp: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-ns"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
					Configuration: &hyperv1.ClusterConfiguration{
						APIServer: &configv1.APIServerSpec{
							TLSSecurityProfile: &configv1.TLSSecurityProfile{
								Type:   configv1.TLSProfileModernType,
								Modern: &configv1.ModernTLSProfile{},
							},
						},
					},
				},
			},
			expectedTLSMinVersion: "--tls-min-version=VersionTLS13",
			expectedCipherSuites:  "",
			expectedTLSGroups:     defaultTLSGroups,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			deployment, err := assets.LoadDeploymentManifest(ComponentName)
			g.Expect(err).ToNot(HaveOccurred())

			hcp := tc.hcp.DeepCopy()
			var additionalObjects []client.Object
			if tc.featureGateManifest != "" {
				additionalObjects = append(additionalObjects, featureGateConfigMap(hcp.Namespace, tc.featureGateManifest))
			}
			cpContext := createTestContext(hcp, additionalObjects...)
			cpContext.ReleaseImageProvider = testutil.FakeImageProvider(testutil.WithVersion(tc.releaseVersion))

			cvo := &clusterVersionOperator{}
			err = cvo.adaptDeployment(cpContext, deployment)
			if tc.expectedError != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.expectedError)))
				return
			}
			g.Expect(err).ToNot(HaveOccurred())

			container := podspec.FindContainer(ComponentName, deployment.Spec.Template.Spec.Containers)
			g.Expect(container).ToNot(BeNil())

			if tc.expectedTLSMinVersion != "" {
				g.Expect(container.Args).To(ContainElement(tc.expectedTLSMinVersion))
			} else {
				g.Expect(container.Args).ToNot(ContainElement(ContainSubstring("--tls-min-version")))
			}

			if tc.expectedCipherSuites != "" {
				g.Expect(container.Args).To(ContainElement(tc.expectedCipherSuites))
			} else {
				g.Expect(container.Args).ToNot(ContainElement(ContainSubstring("--tls-cipher-suites")))
			}
			if tc.expectedTLSGroups != "" {
				g.Expect(container.Args).To(ContainElement(tc.expectedTLSGroups))
			} else {
				g.Expect(container.Args).ToNot(ContainElement(ContainSubstring("--tls-curve-preferences")))
			}
		})
	}

	// The payload staged by the CVO (prepare-payload) and RELEASE_IMAGE must
	// always follow the data plane (spec.release) image, even when
	// controlPlaneReleaseImage points at a different (skewed) payload. The
	// fake metadata provider pins the configured digest onto the resolved
	// reference of whatever image was looked up, so the expected value proves
	// the lookup used the data plane release image.
	t.Run("When the control plane payload is skewed, it should stage the data plane payload", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "test-ns"},
			Spec: hyperv1.HostedControlPlaneSpec{
				Platform:                 hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
				ReleaseImage:             "quay.io/openshift-release-dev/ocp-release:4.22.10-x86_64",
				ControlPlaneReleaseImage: ptr.To("quay.io/csrwng/release:4.22-kas-mask-nightly"),
			},
		}

		deployment, err := assets.LoadDeploymentManifest(ComponentName)
		g.Expect(err).ToNot(HaveOccurred())

		cpContext := createTestContext(hcp)

		cvo := &clusterVersionOperator{}
		err = cvo.adaptDeployment(cpContext, deployment)
		g.Expect(err).ToNot(HaveOccurred())

		expectedDataPlaneImage := "quay.io/openshift-release-dev/ocp-release@sha256:1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"

		preparePayload := podspec.FindContainer("prepare-payload", deployment.Spec.Template.Spec.InitContainers)
		g.Expect(preparePayload).ToNot(BeNil())
		g.Expect(preparePayload.Image).To(Equal(expectedDataPlaneImage))

		container := podspec.FindContainer(ComponentName, deployment.Spec.Template.Spec.Containers)
		g.Expect(container).ToNot(BeNil())
		g.Expect(container.Env).To(ContainElement(corev1.EnvVar{
			Name:  "RELEASE_IMAGE",
			Value: expectedDataPlaneImage,
		}))
	})
}
