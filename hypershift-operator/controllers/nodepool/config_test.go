package nodepool

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/api/util/ipnet"
	cpomanifests "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	api "github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/releaseinfo"
	supportutil "github.com/openshift/hypershift/support/util"

	configv1 "github.com/openshift/api/config/v1"
	imageapi "github.com/openshift/api/image/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/google/go-cmp/cmp"
)

// coreConfigMaps is a fake list of configMaps to match default expectation of 3.
var coreConfigMaps = []crclient.Object{
	&corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "core-ignition-config-1",
			Namespace: "test-test",
			Labels: map[string]string{
				nodePoolCoreIgnitionConfigLabel: "true",
			},
		},
	},
	&corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "core-ignition-config-2",
			Namespace: "test-test",
			Labels: map[string]string{
				nodePoolCoreIgnitionConfigLabel: "true",
			},
		},
	},
	&corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "core-ignition-config-3",
			Namespace: "test-test",
			Labels: map[string]string{
				nodePoolCoreIgnitionConfigLabel: "true",
			},
		},
	},
}

func TestNewConfigGenerator(t *testing.T) {
	machineConfig := `
apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  labels:
    machineconfiguration.openshift.io/role: master
  name: config-1
spec:
  config:
    ignition:
      version: 3.2.0
    storage:
      files:
      - contents:
        source: "[Service]\nType=oneshot\nExecStart=/usr/bin/echo Hello World\n\n[Install]\nWantedBy=multi-user.target"
        filesystem: root
        mode: 493
        path: /usr/local/bin/file1.sh
`
	machineConfigDefaulted := `apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  creationTimestamp: null
  labels:
    machineconfiguration.openshift.io/role: worker
  name: config-1
spec:
  baseOSExtensionsContainerImage: ""
  config:
    ignition:
      version: 3.2.0
    storage:
      files:
      - contents: null
        filesystem: root
        mode: 493
        path: /usr/local/bin/file1.sh
        source: |-
          [Service]
          Type=oneshot
          ExecStart=/usr/bin/echo Hello World

          [Install]
          WantedBy=multi-user.target
  extensions: null
  fips: false
  kernelArguments: null
  kernelType: ""
  osImageURL: ""
`
	globalConfig := hyperv1.ClusterConfiguration{
		Authentication: &configv1.AuthenticationSpec{},
		Image:          &configv1.ImageSpec{},
		Proxy:          &configv1.ProxySpec{},
	}
	// Validating against this ensure that if marshaling of the config APIs ever produces a different output
	// because new fields are added, this test will fail.
	expectedGlobalConfigString := `{"metadata":{"name":"cluster","creationTimestamp":null},"spec":{"trustedCA":{"name":""}},"status":{}}
{"metadata":{"name":"cluster","creationTimestamp":null},"spec":{"additionalTrustedCA":{"name":""},"registrySources":{}},"status":{}}
`
	// For release versions >= 4.23.0, the TLS security profile is additionally included in the config hash.
	expectedGlobalConfigStringWithAPIServer := expectedGlobalConfigString + `null
`

	hostedCluster := &hyperv1.HostedCluster{
		TypeMeta: metav1.TypeMeta{},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: hyperv1.HostedClusterSpec{
			PullSecret: corev1.LocalObjectReference{
				Name: "pull-secret",
			},
			Configuration: &globalConfig,
		},
	}
	kubeconfig := withKubeconfig(hostedCluster)

	hostedClusterWithTagMirrors := hostedCluster.DeepCopy()
	hostedClusterWithTagMirrors.Spec.ImageTagMirrors = []hyperv1.ImageTagMirror{
		{Source: "quay.io/team", Mirrors: []string{"mirror-b.example.com/team", "mirror-a.example.com/team"}},
	}
	// imageTagMirrorSet is what the control plane operator stores in the image tag mirrors core config.
	imageTagMirrorSet := `apiVersion: config.openshift.io/v1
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
status: {}
`
	imageTagMirrorsCoreConfig := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cpomanifests.ImageTagMirrorsIgnitionConfig("test-test").Name,
			Namespace: "test-test",
			Labels: map[string]string{
				nodePoolCoreIgnitionConfigLabel: "true",
			},
		},
		Data: map[string]string{
			TokenSecretConfigKey: imageTagMirrorSet,
		},
	}
	releaseImage418 := &releaseinfo.ReleaseImage{
		ImageStream: &imageapi.ImageStream{
			ObjectMeta: metav1.ObjectMeta{
				Name: "4.18.0",
			},
		},
	}

	testCases := []struct {
		name                       string
		nodePool                   *hyperv1.NodePool
		releaseImage               *releaseinfo.ReleaseImage
		hostedCluster              *hyperv1.HostedCluster
		config                     []crclient.Object
		imageTagMirrorsSupported   bool
		expectedMCORawConfig       string
		expectedGlobalConfig       string
		client                     bool
		expectedHash               string
		expectedHashWithoutVersion string
		error                      error
	}{
		{
			name:                       "When all input is given it should not return an error",
			expectedHash:               "83935368",
			expectedHashWithoutVersion: "0db5756d",
			expectedGlobalConfig:       expectedGlobalConfigString,
			nodePool:                   &hyperv1.NodePool{},
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &imageapi.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: "4.18.0",
					},
				},
			},
			hostedCluster: hostedCluster,
			client:        true,
			error:         nil,
		},
		{
			// Same hashes as the case above: supporting image tag mirrors must not roll out
			// the NodePools of a HostedCluster that does not set them.
			name:                       "When imageTagMirrors is not set and the control plane operator supports them, it should keep the hash unchanged",
			expectedHash:               "83935368",
			expectedHashWithoutVersion: "0db5756d",
			expectedGlobalConfig:       expectedGlobalConfigString,
			nodePool:                   &hyperv1.NodePool{},
			releaseImage:               releaseImage418,
			hostedCluster:              hostedCluster,
			imageTagMirrorsSupported:   true,
			client:                     true,
		},
		{
			// Same hashes again: an older control plane operator never writes the image tag
			// mirrors config, so the NodePool must neither wait for it nor change.
			name:                       "When imageTagMirrors is set and the control plane operator does not support them, it should not wait for their config and keep the hash unchanged",
			expectedHash:               "83935368",
			expectedHashWithoutVersion: "0db5756d",
			expectedGlobalConfig:       expectedGlobalConfigString,
			nodePool:                   &hyperv1.NodePool{},
			releaseImage:               releaseImage418,
			hostedCluster:              hostedClusterWithTagMirrors,
			imageTagMirrorsSupported:   false,
			client:                     true,
		},
		{
			name:                       "When imageTagMirrors is set and the control plane operator supports them, it should add the ImageTagMirrorSet to mcoRawConfig",
			expectedHash:               "ddb31f72",
			expectedHashWithoutVersion: "70f07ae7",
			expectedGlobalConfig:       expectedGlobalConfigString,
			nodePool:                   &hyperv1.NodePool{},
			releaseImage:               releaseImage418,
			hostedCluster:              hostedClusterWithTagMirrors,
			config:                     []crclient.Object{imageTagMirrorsCoreConfig},
			imageTagMirrorsSupported:   true,
			expectedMCORawConfig:       imageTagMirrorSet,
			client:                     true,
		},
		{
			name:                     "When imageTagMirrors is set and supported but their config is not there yet, it should fail",
			nodePool:                 &hyperv1.NodePool{},
			releaseImage:             releaseImage418,
			hostedCluster:            hostedClusterWithTagMirrors,
			imageTagMirrorsSupported: true,
			client:                   true,
			error:                    &MissingCoreConfigError{Expected: 4, Got: 3},
		},
		{
			name: "When a NodePool config holds an ImageTagMirrorSet, it should fail",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "test",
				},
				Spec: hyperv1.NodePoolSpec{
					Config: []corev1.LocalObjectReference{
						{
							Name: "config-1",
						},
					},
				},
			},
			config: []crclient.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "config-1",
						Namespace: "test",
					},
					Data: map[string]string{
						TokenSecretConfigKey: imageTagMirrorSet,
					},
				},
			},
			releaseImage:  releaseImage418,
			hostedCluster: hostedCluster,
			client:        true,
			error:         fmt.Errorf("configmap \"config-1\" yaml document failed validation: unsupported config type: *v1.ImageTagMirrorSet"),
		},
		{
			name:          "When client is missing it should return an error",
			nodePool:      &hyperv1.NodePool{},
			releaseImage:  &releaseinfo.ReleaseImage{},
			hostedCluster: hostedCluster,
			client:        false,
			error:         fmt.Errorf("client can't be nil"),
		},
		{
			name:          "When release image is missing it should return an error",
			nodePool:      &hyperv1.NodePool{},
			releaseImage:  nil,
			hostedCluster: hostedCluster,
			client:        true,
			error:         fmt.Errorf("release image can't be nil"),
		},
		{
			name:                       "When nodepool has configs it should populate mcoRawConfig ",
			expectedHash:               "af67f27c",
			expectedHashWithoutVersion: "fef02451",
			expectedGlobalConfig:       expectedGlobalConfigString,
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "test",
				},
				Spec: hyperv1.NodePoolSpec{
					Config: []corev1.LocalObjectReference{
						{
							Name: "config-1",
						},
					},
				},
			},
			config: []crclient.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "config-1",
						Namespace: "test",
					},
					Data: map[string]string{
						TokenSecretConfigKey: machineConfig,
					},
				},
			},
			expectedMCORawConfig: machineConfigDefaulted,
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &imageapi.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: "4.18.0",
					},
				},
			},
			hostedCluster: hostedCluster,
			client:        true,
			error:         nil,
		},
		{
			name: "When nodepool has invalid config it should fail ",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "test",
				},
				Spec: hyperv1.NodePoolSpec{
					Config: []corev1.LocalObjectReference{
						{
							Name: "does-not-exist",
						},
					},
				},
			},
			expectedMCORawConfig: machineConfigDefaulted,
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &imageapi.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: "4.18.0",
					},
				},
			},
			hostedCluster: hostedCluster,
			client:        true,
			error:         fmt.Errorf("configmaps \"does-not-exist\" not found"),
		},
		{
			name:                       "When release version is 4.18.0 with no osImageStream it should produce baseline hash",
			expectedHash:               "83935368",
			expectedHashWithoutVersion: "0db5756d",
			expectedGlobalConfig:       expectedGlobalConfigString,
			nodePool:                   &hyperv1.NodePool{},
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &imageapi.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: "4.18.0",
					},
				},
			},
			hostedCluster: hostedCluster,
			client:        true,
			error:         nil,
		},
		{
			name:                       "When osImageStream is set to version-derived default it should produce the same hash as no stream",
			expectedHash:               "83935368",
			expectedHashWithoutVersion: "0db5756d",
			expectedGlobalConfig:       expectedGlobalConfigString,
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					OSImageStream: hyperv1.OSImageStreamReference{Name: "rhel-9"},
				},
			},
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &imageapi.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: "4.18.0",
					},
				},
			},
			hostedCluster: hostedCluster,
			client:        true,
			error:         nil,
		},
		{
			name:                       "When osImageStream is set to non-default it should produce a different hash",
			expectedHash:               "3d08ada8",
			expectedHashWithoutVersion: "3a158178",
			expectedGlobalConfig:       expectedGlobalConfigStringWithAPIServer,
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					OSImageStream: hyperv1.OSImageStreamReference{Name: "rhel-9"},
				},
			},
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &imageapi.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: "5.0.0",
					},
				},
			},
			hostedCluster: hostedCluster,
			client:        true,
			error:         nil,
		},
		{
			name:                       "When release version is 5.0.0 with no osImageStream it should normalize rhelStream to empty",
			expectedHash:               "bc411add",
			expectedHashWithoutVersion: "0db5756d",
			expectedGlobalConfig:       expectedGlobalConfigStringWithAPIServer,
			nodePool:                   &hyperv1.NodePool{},
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &imageapi.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: "5.0.0",
					},
				},
			},
			hostedCluster: hostedCluster,
			client:        true,
			error:         nil,
		},
		{
			name:                       "When osImageStream is rhel-10 on 5.0.0 it should normalize to empty and match unset hash",
			expectedHash:               "bc411add",
			expectedHashWithoutVersion: "0db5756d",
			expectedGlobalConfig:       expectedGlobalConfigStringWithAPIServer,
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					OSImageStream: hyperv1.OSImageStreamReference{Name: "rhel-10"},
				},
			},
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &imageapi.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: "5.0.0",
					},
				},
			},
			hostedCluster: hostedCluster,
			client:        true,
			error:         nil,
		},
		{
			name:                       "When runc ContainerRuntimeConfig on 5.0.0 with explicit rhel-9, it should normalize rhelStream to empty",
			expectedHash:               "ff007b24",
			expectedHashWithoutVersion: "6d5a7b66",
			expectedGlobalConfig:       expectedGlobalConfigStringWithAPIServer,
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "test",
				},
				Spec: hyperv1.NodePoolSpec{
					OSImageStream: hyperv1.OSImageStreamReference{Name: "rhel-9"},
					Config: []corev1.LocalObjectReference{
						{Name: "runc-ctrcfg"},
					},
				},
			},
			config: []crclient.Object{
				runcContainerRuntimeConfigMap("test", "runc-ctrcfg"),
			},
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &imageapi.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: "5.0.0",
					},
				},
			},
			hostedCluster: hostedCluster,
			client:        true,
			error:         nil,
		},
		{
			name:                       "When runc ContainerRuntimeConfig on 5.0.0 with no osImageStream, it should match explicit rhel-9 hash",
			expectedHash:               "ff007b24",
			expectedHashWithoutVersion: "6d5a7b66",
			expectedGlobalConfig:       expectedGlobalConfigStringWithAPIServer,
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "test",
				},
				Spec: hyperv1.NodePoolSpec{
					Config: []corev1.LocalObjectReference{
						{Name: "runc-ctrcfg"},
					},
				},
			},
			config: []crclient.Object{
				runcContainerRuntimeConfigMap("test", "runc-ctrcfg"),
			},
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &imageapi.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: "5.0.0",
					},
				},
			},
			hostedCluster: hostedCluster,
			client:        true,
			error:         nil,
		},
		{
			name:                       "When additionalTrustBundle is specified it should be included in rolloutConfig",
			expectedHash:               "632801f8",
			expectedHashWithoutVersion: "71375893",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "test",
				},
				Spec: hyperv1.NodePoolSpec{
					Config: []corev1.LocalObjectReference{
						{
							Name: "config-1",
						},
					},
				},
			},
			config: []crclient.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "config-1",
						Namespace: "test",
					},
					Data: map[string]string{
						TokenSecretConfigKey: machineConfig,
					},
				},
			},
			expectedMCORawConfig: machineConfigDefaulted,
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &imageapi.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: "4.18.0",
					},
				},
			},
			client: true,
			error:  nil,
			hostedCluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "test",
				},
				Spec: hyperv1.HostedClusterSpec{
					PullSecret: corev1.LocalObjectReference{
						Name: "pull-secret-2",
					},
					AdditionalTrustBundle: &corev1.LocalObjectReference{
						Name: "additional-trust-bundle",
					},
				},
				Status: hyperv1.HostedClusterStatus{
					// withKubeconfig provisioned this secret for the shared fixture.
					KubeConfig: &corev1.LocalObjectReference{Name: hostedCluster.Name + "-kubeconfig"},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			var client crclient.Client
			if tc.client {
				fakeObjects := append(tc.config, coreConfigMaps...)
				fakeObjects = append(fakeObjects, kubeconfig)
				client = fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(fakeObjects...).Build()
			}

			resolvedStream := StreamRHEL9
			if tc.releaseImage != nil && client != nil {
				if s, resolveErr := GetRHELStreamForBootImage(t.Context(), client, tc.nodePool, tc.releaseImage, false); resolveErr == nil {
					resolvedStream = s
				}
			}
			cg, err := NewConfigGenerator(t.Context(), client, tc.hostedCluster, tc.nodePool, tc.releaseImage, "", "test-test", hyperv1.APIEndpoint{}, resolvedStream, tc.imageTagMirrorsSupported)
			if tc.error != nil {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(Equal(tc.error.Error()))
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(cg.controlplaneNamespace).To(Equal("test-test"))
			if tc.expectedMCORawConfig != "" {
				if diff := cmp.Diff(cg.mcoRawConfig, tc.expectedMCORawConfig); diff != "" {
					t.Errorf("actual config differs from expected: %s", diff)
				}
			}
			g.Expect(cg.pullSecretName).To(Equal(tc.hostedCluster.Spec.PullSecret.Name))
			if tc.hostedCluster.Spec.AdditionalTrustBundle != nil {
				g.Expect(cg.additionalTrustBundleName).To(Equal("additional-trust-bundle"))
			}

			if tc.hostedCluster.Spec.Configuration != nil {
				if diff := cmp.Diff(cg.globalConfig, tc.expectedGlobalConfig); diff != "" {
					t.Errorf("actual config differs from expected: %s", diff)
				}
			}

			g.Expect(cg.Hash()).To(Equal(tc.expectedHash))
			g.Expect(cg.HashWithoutVersion()).To(Equal(tc.expectedHashWithoutVersion))
		})
	}
}

func TestCompressedAndEncoded(t *testing.T) {
	testCases := []struct {
		name         string
		mcoRawConfig string
	}{
		{
			name:         "When mcoRawConfig has content it should be possible to decode and decompress",
			mcoRawConfig: "test config",
		},
		{
			name:         "When mcoRawConfig is empty it should be possible to decode and decompress",
			mcoRawConfig: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			cg := &ConfigGenerator{
				rolloutConfig: &rolloutConfig{
					mcoRawConfig: tc.mcoRawConfig,
				},
			}

			compressedAndEncoded, err := cg.CompressedAndEncoded()
			g.Expect(err).ToNot(HaveOccurred())

			decodedAndDecompressed, err := supportutil.DecodeAndDecompress(compressedAndEncoded.Bytes())
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(decodedAndDecompressed.String()).To(Equal(tc.mcoRawConfig))
		})
	}
}

func TestCompressed(t *testing.T) {
	testCases := []struct {
		name         string
		mcoRawConfig string
	}{
		{
			name:         "When mcoRawConfig has content it should be possible to decompress",
			mcoRawConfig: "test config",
		},
		{
			name:         "When mcoRawConfig is empty it should be possible to decompress",
			mcoRawConfig: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			cg := &ConfigGenerator{
				rolloutConfig: &rolloutConfig{
					mcoRawConfig: tc.mcoRawConfig,
				},
			}

			compressed, err := cg.Compressed()
			g.Expect(err).ToNot(HaveOccurred())

			decompressed, err := decompress(compressed.Bytes())
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(string(decompressed)).To(Equal(tc.mcoRawConfig))
		})
	}
}

func decompress(content []byte) ([]byte, error) {
	if len(content) == 0 {
		return nil, nil
	}
	gr, err := gzip.NewReader(bytes.NewBuffer(content))
	if err != nil {
		return nil, fmt.Errorf("failed to uncompress content: %w", err)
	}
	defer gr.Close()
	data, err := io.ReadAll(gr)
	if err != nil {
		return nil, fmt.Errorf("failed to read content: %w", err)
	}
	return data, nil
}

func TestHash(t *testing.T) {
	baseCaseMCORawConfig := "test config"
	baseCaseReleaseVersion := "4.7.0"
	baseCasePullSecretName := "pull-secret"
	baseCaseAdditionalTrustBundleName := "trust-bundle"
	baseCaseGlobalConfig := "global config"
	baseCaseHash := "bb196408"

	testCases := []struct {
		name                      string
		mcoRawConfig              string
		releaseVersion            string
		pullSecretName            string
		additionalTrustBundleName string
		globalConfig              string
		rhelStream                string
		expected                  string
	}{
		{
			name:                      "When base case inputs are used, it should produce the base case hash",
			mcoRawConfig:              baseCaseMCORawConfig,
			releaseVersion:            baseCaseReleaseVersion,
			pullSecretName:            baseCasePullSecretName,
			additionalTrustBundleName: baseCaseAdditionalTrustBundleName,
			globalConfig:              baseCaseGlobalConfig,
			expected:                  baseCaseHash,
		},
		{
			name:                      "When a different version is used, it should change the hash",
			mcoRawConfig:              baseCaseMCORawConfig,
			releaseVersion:            "4.8.0",
			pullSecretName:            baseCasePullSecretName,
			additionalTrustBundleName: baseCaseAdditionalTrustBundleName,
			globalConfig:              baseCaseGlobalConfig,
			expected:                  "27bb7699",
		},
		{
			name:                      "When a different mcoRawConfig is used, it should change the hash",
			mcoRawConfig:              "different",
			releaseVersion:            baseCaseReleaseVersion,
			pullSecretName:            baseCasePullSecretName,
			additionalTrustBundleName: baseCaseAdditionalTrustBundleName,
			globalConfig:              baseCaseGlobalConfig,
			expected:                  "25f99ac5",
		},
		{
			name:                      "When a different pullSecretName is used, it should change the hash",
			mcoRawConfig:              baseCaseMCORawConfig,
			releaseVersion:            baseCaseReleaseVersion,
			pullSecretName:            "different",
			additionalTrustBundleName: baseCaseAdditionalTrustBundleName,
			globalConfig:              baseCaseGlobalConfig,
			expected:                  "d0d6f6e9",
		},
		{
			name:                      "When a different trust-bundle is used, it should change the hash",
			mcoRawConfig:              baseCaseMCORawConfig,
			releaseVersion:            baseCaseReleaseVersion,
			pullSecretName:            baseCasePullSecretName,
			additionalTrustBundleName: "different",
			globalConfig:              baseCaseGlobalConfig,
			expected:                  "42d42744",
		},
		{
			name:                      "When a different globalConfig is used, it should change the hash",
			mcoRawConfig:              baseCaseMCORawConfig,
			releaseVersion:            baseCaseReleaseVersion,
			pullSecretName:            baseCasePullSecretName,
			additionalTrustBundleName: baseCaseAdditionalTrustBundleName,
			globalConfig:              "different",
			expected:                  "e916ddfe",
		},
		{
			name:                      "When rhelStream is a non-default stream, it should change the hash",
			mcoRawConfig:              baseCaseMCORawConfig,
			releaseVersion:            baseCaseReleaseVersion,
			pullSecretName:            baseCasePullSecretName,
			additionalTrustBundleName: baseCaseAdditionalTrustBundleName,
			globalConfig:              baseCaseGlobalConfig,
			rhelStream:                "rhel-10",
			expected:                  "2dbbd41b",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			releaseImage := &releaseinfo.ReleaseImage{
				ImageStream: &imageapi.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: tc.releaseVersion,
					},
				},
			}
			cg := &ConfigGenerator{
				rolloutConfig: &rolloutConfig{
					mcoRawConfig:              tc.mcoRawConfig,
					pullSecretName:            tc.pullSecretName,
					additionalTrustBundleName: tc.additionalTrustBundleName,
					globalConfig:              tc.globalConfig,
					rhelStream:                tc.rhelStream,
					releaseImage:              releaseImage,
				},
			}

			hash := cg.Hash()
			g.Expect(hash).ToNot(BeEmpty())
			g.Expect(hash).To(Equal(tc.expected))
			if tc.name != "When base case inputs are used, it should produce the base case hash" {
				g.Expect(hash).ToNot(Equal(baseCaseHash))
			}
		})
	}
}

func TestHashWithoutVersion(t *testing.T) {
	baseCaseMCORawConfig := "test config"
	baseCaseReleaseVersion := "4.7.0"
	baseCasePullSecretName := "pull-secret"
	baseCaseAdditionalTrustBundleName := "trust-bundle"
	baseCaseGlobalConfig := "global config"
	baseCaseHash := "85234650"
	testCases := []struct {
		name                      string
		mcoRawConfig              string
		releaseVersion            string
		pullSecretName            string
		additionalTrustBundleName string
		globalConfig              string
		rhelStream                string
		expected                  string
	}{
		{
			name:                      "When base case inputs are used, it should produce the base case hash",
			mcoRawConfig:              baseCaseMCORawConfig,
			releaseVersion:            baseCaseReleaseVersion,
			pullSecretName:            baseCasePullSecretName,
			additionalTrustBundleName: baseCaseAdditionalTrustBundleName,
			globalConfig:              baseCaseGlobalConfig,
			expected:                  baseCaseHash,
		},
		{
			name:                      "When a different version is used, it should not change the hash",
			mcoRawConfig:              baseCaseMCORawConfig,
			releaseVersion:            "4.8.0",
			pullSecretName:            baseCasePullSecretName,
			additionalTrustBundleName: baseCaseAdditionalTrustBundleName,
			globalConfig:              baseCaseGlobalConfig,
			expected:                  baseCaseHash,
		},
		{
			name:                      "When a different mcoRawConfig is used, it should change the hash",
			mcoRawConfig:              "different",
			releaseVersion:            baseCaseReleaseVersion,
			pullSecretName:            baseCasePullSecretName,
			additionalTrustBundleName: baseCaseAdditionalTrustBundleName,
			globalConfig:              baseCaseGlobalConfig,
			expected:                  "5ea671c5",
		},
		{
			name:                      "When a different pullSecretName is used, it should change the hash",
			mcoRawConfig:              baseCaseMCORawConfig,
			releaseVersion:            baseCaseReleaseVersion,
			pullSecretName:            "different",
			additionalTrustBundleName: baseCaseAdditionalTrustBundleName,
			globalConfig:              baseCaseGlobalConfig,
			expected:                  "f6e82eb7",
		},
		{
			name:                      "When a different trust-bundle is used, it should change the hash",
			mcoRawConfig:              baseCaseMCORawConfig,
			releaseVersion:            baseCaseReleaseVersion,
			pullSecretName:            baseCasePullSecretName,
			additionalTrustBundleName: "different",
			globalConfig:              baseCaseGlobalConfig,
			expected:                  "935c3492",
		},
		{
			// TODO(alberto): This was left inconsistent in https://github.com/openshift/hypershift/pull/3795/files. It should also contain cg.globalConfig.
			// This is kept like this for now to contain the scope of the refactor and avoid backward compatibility issues.
			name:                      "When a different globalConfig is used, it should NOT change the hash",
			mcoRawConfig:              baseCaseMCORawConfig,
			releaseVersion:            baseCaseReleaseVersion,
			pullSecretName:            baseCasePullSecretName,
			additionalTrustBundleName: baseCaseAdditionalTrustBundleName,
			globalConfig:              "different",
			expected:                  baseCaseHash,
		},
		{
			name:                      "When rhelStream is a non-default stream, it should change the hash",
			mcoRawConfig:              baseCaseMCORawConfig,
			releaseVersion:            baseCaseReleaseVersion,
			pullSecretName:            baseCasePullSecretName,
			additionalTrustBundleName: baseCaseAdditionalTrustBundleName,
			globalConfig:              baseCaseGlobalConfig,
			rhelStream:                "rhel-10",
			expected:                  "671fe083",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			releaseImage := &releaseinfo.ReleaseImage{
				ImageStream: &imageapi.ImageStream{
					ObjectMeta: metav1.ObjectMeta{
						Name: tc.releaseVersion,
					},
				},
			}
			cg := &ConfigGenerator{
				rolloutConfig: &rolloutConfig{
					mcoRawConfig:              tc.mcoRawConfig,
					pullSecretName:            tc.pullSecretName,
					additionalTrustBundleName: tc.additionalTrustBundleName,
					globalConfig:              tc.globalConfig,
					rhelStream:                tc.rhelStream,
					releaseImage:              releaseImage,
				},
			}

			hash := cg.HashWithoutVersion()
			g.Expect(hash).ToNot(BeEmpty())
			g.Expect(hash).To(Equal(tc.expected))
		})
	}
}

func TestRolloutHash(t *testing.T) {
	baseCaseUserConfig := "test config"
	baseCaseReleaseVersion := "4.7.0"
	baseCasePullSecretName := "pull-secret"
	baseCaseAdditionalTrustBundleName := "trust-bundle"
	baseCaseGlobalConfig := "global config"
	baseCaseRolloutGlobalConfig := "rollout global config"
	baseCaseHAProxyRawConfig := "haproxy static pod manifest with image digest"

	newConfigGenerator := func(mods ...func(*rolloutConfig)) *ConfigGenerator {
		rc := &rolloutConfig{
			// mcoRawConfig includes haproxy in production (prepended by parse()),
			// so we simulate that by concatenating haproxy + user config.
			mcoRawConfig:              baseCaseHAProxyRawConfig + "\n---\n" + baseCaseUserConfig,
			rolloutMcoRawConfig:       baseCaseUserConfig,
			pullSecretName:            baseCasePullSecretName,
			additionalTrustBundleName: baseCaseAdditionalTrustBundleName,
			globalConfig:              baseCaseGlobalConfig,
			rolloutGlobalConfig:       baseCaseRolloutGlobalConfig,
			haproxyRawConfig:          baseCaseHAProxyRawConfig,
			releaseImage: &releaseinfo.ReleaseImage{
				ImageStream: &imageapi.ImageStream{
					ObjectMeta: metav1.ObjectMeta{Name: baseCaseReleaseVersion},
				},
			},
		}
		for _, mod := range mods {
			mod(rc)
		}
		return &ConfigGenerator{rolloutConfig: rc}
	}

	baseCG := newConfigGenerator()
	baseCaseRolloutHash := baseCG.RolloutHash()

	testCases := []struct {
		name          string
		modify        func(*rolloutConfig)
		expectChanged bool
	}{
		{
			name: "When only the haproxyRawConfig changes it should NOT change the RolloutHash",
			modify: func(rc *rolloutConfig) {
				rc.haproxyRawConfig = "different-haproxy-image:v2"
				rc.mcoRawConfig = "different-haproxy-image:v2" + "\n---\n" + baseCaseUserConfig
			},
			expectChanged: false,
		},
		{
			name: "When the user config changes it should change the RolloutHash",
			modify: func(rc *rolloutConfig) {
				rc.rolloutMcoRawConfig = "different user config"
				rc.mcoRawConfig = baseCaseHAProxyRawConfig + "\n---\n" + "different user config"
			},
			expectChanged: true,
		},
		{
			name:          "When the pullSecretName changes it should change the RolloutHash",
			modify:        func(rc *rolloutConfig) { rc.pullSecretName = "different-pull-secret" },
			expectChanged: true,
		},
		{
			name:          "When the additionalTrustBundleName changes it should change the RolloutHash",
			modify:        func(rc *rolloutConfig) { rc.additionalTrustBundleName = "different-trust-bundle" },
			expectChanged: true,
		},
		{
			name:          "When the rolloutGlobalConfig changes it should change the RolloutHash",
			modify:        func(rc *rolloutConfig) { rc.rolloutGlobalConfig = "different spec proxy config" },
			expectChanged: true,
		},
		{
			name:          "When only the full globalConfig changes it should NOT change the RolloutHash",
			modify:        func(rc *rolloutConfig) { rc.globalConfig = "different platform-computed proxy config" },
			expectChanged: false,
		},
		{
			name: "When the release version changes it should change the RolloutHash",
			modify: func(rc *rolloutConfig) {
				rc.releaseImage = &releaseinfo.ReleaseImage{
					ImageStream: &imageapi.ImageStream{
						ObjectMeta: metav1.ObjectMeta{Name: "4.8.0"},
					},
				}
			},
			expectChanged: true,
		},
		{
			name:          "When the rhelStream changes it should change the RolloutHash",
			modify:        func(rc *rolloutConfig) { rc.rhelStream = "rhel-10" },
			expectChanged: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			cg := newConfigGenerator(tc.modify)
			rolloutHash := cg.RolloutHash()
			g.Expect(rolloutHash).ToNot(BeEmpty())

			if tc.expectChanged {
				g.Expect(rolloutHash).ToNot(Equal(baseCaseRolloutHash),
					"RolloutHash should change for spec-driven input changes")
			} else {
				g.Expect(rolloutHash).To(Equal(baseCaseRolloutHash),
					"RolloutHash should NOT change for management-side input changes")
			}
		})
	}

	t.Run("When haproxyRawConfig changes the payload Hash should still change", func(t *testing.T) {
		g := NewWithT(t)

		original := newConfigGenerator()
		modified := newConfigGenerator(func(rc *rolloutConfig) {
			rc.haproxyRawConfig = "completely-different-haproxy-manifest"
			rc.mcoRawConfig = "completely-different-haproxy-manifest" + "\n---\n" + baseCaseUserConfig
		})

		g.Expect(modified.RolloutHash()).To(Equal(original.RolloutHash()),
			"RolloutHash must be stable across management-side changes")
		g.Expect(modified.Hash()).ToNot(Equal(original.Hash()),
			"payload Hash must still reflect management-side changes")
	})
}

func TestRolloutHashAnnotationSeeding(t *testing.T) {
	t.Run("When the rollout config annotation is absent, isUpdatingConfig should return false", func(t *testing.T) {
		g := NewWithT(t)

		nodePool := &hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{},
			},
		}

		g.Expect(isUpdatingConfig(nodePool, "abc123")).To(BeFalse(),
			"absent annotation should not signal a config update")
	})

	t.Run("When the rollout config annotation matches the target hash, isUpdatingConfig should return false", func(t *testing.T) {
		g := NewWithT(t)

		rolloutHash := "abc123"
		nodePool := &hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{
					nodePoolAnnotationCurrentRolloutConfig: rolloutHash,
				},
			},
		}

		g.Expect(isUpdatingConfig(nodePool, rolloutHash)).To(BeFalse(),
			"matching hashes should not signal a config update")
	})

	t.Run("When the rollout config annotation differs from the target hash, isUpdatingConfig should return true", func(t *testing.T) {
		g := NewWithT(t)

		nodePool := &hyperv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{
					nodePoolAnnotationCurrentRolloutConfig: "oldHash",
				},
			},
		}

		g.Expect(isUpdatingConfig(nodePool, "newHash")).To(BeTrue(),
			"differing hashes should signal a config update")
	})
}

func TestRolloutGlobalConfigString(t *testing.T) {
	t.Run("When hosted cluster has proxy spec, rolloutGlobalConfig should not include platform-computed NoProxy entries", func(t *testing.T) {
		g := NewWithT(t)

		hcluster := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test",
				Namespace: "test",
			},
			Spec: hyperv1.HostedClusterSpec{
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.AWSPlatform,
					AWS: &hyperv1.AWSPlatformSpec{
						Region: "us-east-1",
					},
				},
				Networking: hyperv1.ClusterNetworking{
					ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.96.0.0/12")}},
					ClusterNetwork: []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.244.0.0/16")}},
				},
				Configuration: &hyperv1.ClusterConfiguration{
					Proxy: &configv1.ProxySpec{
						HTTPProxy:  "http://proxy.example.com:3128",
						HTTPSProxy: "https://proxy.example.com:3128",
						NoProxy:    ".example.com",
					},
				},
			},
		}

		testReleaseImage := &releaseinfo.ReleaseImage{
			ImageStream: &imageapi.ImageStream{
				ObjectMeta: metav1.ObjectMeta{Name: "4.18.0"},
			},
		}

		rolloutConfig, err := globalConfigString(hcluster, testReleaseImage, true)
		g.Expect(err).ToNot(HaveOccurred())

		fullConfig, err := globalConfigString(hcluster, testReleaseImage, false)
		g.Expect(err).ToNot(HaveOccurred())

		g.Expect(rolloutConfig).ToNot(Equal(fullConfig),
			"rolloutGlobalConfig should differ from fullConfig when platform adds NoProxy defaults")

		g.Expect(rolloutConfig).ToNot(ContainSubstring("169.254.169.254"),
			"rolloutGlobalConfig should not contain AWS metadata endpoint added by defaultProxyStatus")
		g.Expect(rolloutConfig).ToNot(ContainSubstring("10.96.0.0"),
			"rolloutGlobalConfig should not contain service network CIDRs added by defaultProxyStatus")
	})

	t.Run("When hosted cluster has no proxy spec, both configs should be equal", func(t *testing.T) {
		g := NewWithT(t)

		hcluster := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test",
				Namespace: "test",
			},
			Spec: hyperv1.HostedClusterSpec{
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.AWSPlatform,
				},
			},
		}

		testReleaseImage := &releaseinfo.ReleaseImage{
			ImageStream: &imageapi.ImageStream{
				ObjectMeta: metav1.ObjectMeta{Name: "4.18.0"},
			},
		}

		rolloutConfig, err := globalConfigString(hcluster, testReleaseImage, true)
		g.Expect(err).ToNot(HaveOccurred())

		fullConfig, err := globalConfigString(hcluster, testReleaseImage, false)
		g.Expect(err).ToNot(HaveOccurred())

		g.Expect(rolloutConfig).To(Equal(fullConfig),
			"without proxy spec, both configs should produce the same output")
	})

	t.Run("When proxy spec changes, rolloutGlobalConfig should change", func(t *testing.T) {
		g := NewWithT(t)

		hcluster1 := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "test"},
			Spec: hyperv1.HostedClusterSpec{
				Configuration: &hyperv1.ClusterConfiguration{
					Proxy: &configv1.ProxySpec{
						HTTPProxy: "http://proxy1.example.com:3128",
					},
				},
			},
		}

		hcluster2 := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "test"},
			Spec: hyperv1.HostedClusterSpec{
				Configuration: &hyperv1.ClusterConfiguration{
					Proxy: &configv1.ProxySpec{
						HTTPProxy: "http://proxy2.example.com:3128",
					},
				},
			},
		}

		testReleaseImage := &releaseinfo.ReleaseImage{
			ImageStream: &imageapi.ImageStream{
				ObjectMeta: metav1.ObjectMeta{Name: "4.18.0"},
			},
		}

		config1, err := globalConfigString(hcluster1, testReleaseImage, true)
		g.Expect(err).ToNot(HaveOccurred())
		config2, err := globalConfigString(hcluster2, testReleaseImage, true)
		g.Expect(err).ToNot(HaveOccurred())

		g.Expect(config1).ToNot(Equal(config2),
			"different proxy specs should produce different rolloutGlobalConfig values")
	})

	t.Run("When TLSSecurityProfile changes, rolloutGlobalConfig should change", func(t *testing.T) {
		g := NewWithT(t)

		testReleaseImage := &releaseinfo.ReleaseImage{
			ImageStream: &imageapi.ImageStream{
				ObjectMeta: metav1.ObjectMeta{Name: "4.23.0"},
			},
		}

		hcluster1 := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "test"},
			Spec: hyperv1.HostedClusterSpec{
				Configuration: &hyperv1.ClusterConfiguration{
					APIServer: &configv1.APIServerSpec{
						TLSSecurityProfile: &configv1.TLSSecurityProfile{
							Type: configv1.TLSProfileModernType,
						},
					},
				},
			},
		}

		hcluster2 := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "test"},
			Spec: hyperv1.HostedClusterSpec{
				Configuration: &hyperv1.ClusterConfiguration{
					APIServer: &configv1.APIServerSpec{
						TLSSecurityProfile: &configv1.TLSSecurityProfile{
							Type: configv1.TLSProfileOldType,
						},
					},
				},
			},
		}

		config1, err := globalConfigString(hcluster1, testReleaseImage, true)
		g.Expect(err).ToNot(HaveOccurred())
		config2, err := globalConfigString(hcluster2, testReleaseImage, true)
		g.Expect(err).ToNot(HaveOccurred())

		g.Expect(config1).ToNot(Equal(config2),
			"different TLS profiles should produce different rolloutGlobalConfig values")
	})

	t.Run("When non-TLS APIServer fields change, rolloutGlobalConfig should not change", func(t *testing.T) {
		g := NewWithT(t)

		testReleaseImage := &releaseinfo.ReleaseImage{
			ImageStream: &imageapi.ImageStream{
				ObjectMeta: metav1.ObjectMeta{Name: "4.23.0"},
			},
		}

		hcluster1 := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "test"},
			Spec: hyperv1.HostedClusterSpec{
				Configuration: &hyperv1.ClusterConfiguration{
					APIServer: &configv1.APIServerSpec{
						TLSSecurityProfile: &configv1.TLSSecurityProfile{
							Type: configv1.TLSProfileModernType,
						},
					},
				},
			},
		}

		hcluster2 := &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "test"},
			Spec: hyperv1.HostedClusterSpec{
				Configuration: &hyperv1.ClusterConfiguration{
					APIServer: &configv1.APIServerSpec{
						TLSSecurityProfile: &configv1.TLSSecurityProfile{
							Type: configv1.TLSProfileModernType,
						},
						ServingCerts: configv1.APIServerServingCerts{
							NamedCertificates: []configv1.APIServerNamedServingCert{
								{Names: []string{"api.example.com"}},
							},
						},
					},
				},
			},
		}

		rollout1, err := globalConfigString(hcluster1, testReleaseImage, true)
		g.Expect(err).ToNot(HaveOccurred())
		rollout2, err := globalConfigString(hcluster2, testReleaseImage, true)
		g.Expect(err).ToNot(HaveOccurred())

		g.Expect(rollout1).To(Equal(rollout2),
			"non-TLS APIServer changes should not affect rolloutGlobalConfig")

		full1, err := globalConfigString(hcluster1, testReleaseImage, false)
		g.Expect(err).ToNot(HaveOccurred())
		full2, err := globalConfigString(hcluster2, testReleaseImage, false)
		g.Expect(err).ToNot(HaveOccurred())

		g.Expect(full1).To(Equal(full2),
			"non-TLS APIServer changes should not affect the full config either")
	})
}

func TestIsOutdated(t *testing.T) {
	makeToken := func(version string, nodePool *hyperv1.NodePool) *Token {
		return &Token{
			ConfigGenerator: &ConfigGenerator{
				rolloutConfig: &rolloutConfig{
					rolloutMcoRawConfig:       "config",
					pullSecretName:            "pull",
					additionalTrustBundleName: "trust",
					rolloutGlobalConfig:       "global",
					releaseImage: &releaseinfo.ReleaseImage{
						ImageStream: &imageapi.ImageStream{
							ObjectMeta: metav1.ObjectMeta{Name: version},
						},
					},
				},
				nodePool: nodePool,
			},
		}
	}

	// Pre-compute the rollout hash for the base config so annotations can match.
	baseToken := makeToken("4.18.0", &hyperv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}},
	})
	baseRolloutHash := baseToken.RolloutHashWithoutVersion()
	for _, tc := range []struct {
		name, deployedVersion, deployedRollout, nodePoolTarget string
		missingBaseline, expected                              bool
	}{
		{name: "When the workload version differs from the desired completed version, it should be outdated", deployedVersion: "4.18.1", expected: true},
		{name: "When the workload request matches but NodePool tracking is stale, it should not be outdated", deployedRollout: baseToken.RolloutHash(), nodePoolTarget: "stale"},
		{name: "When the workload request differs and the baseline was not saved, it should be outdated", deployedRollout: "previous", missingBaseline: true, expected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			np := &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
					nodePoolAnnotationCurrentConfigVersion:    "completed",
					nodePoolAnnotationCurrentRolloutConfig:    baseRolloutHash,
					nodePoolAnnotationInProgressRolloutConfig: tc.nodePoolTarget,
				}},
				Status: hyperv1.NodePoolStatus{Version: "4.18.0"},
			}
			if tc.missingBaseline {
				delete(np.Annotations, nodePoolAnnotationCurrentRolloutConfig)
			}
			token := makeToken("4.18.0", np)
			token.deployedVersion = tc.deployedVersion
			token.deployedRolloutConfig = tc.deployedRollout
			NewWithT(t).Expect(token.isOutdated()).To(Equal(tc.expected))
		})
	}

	testCases := []struct {
		name     string
		token    *Token
		expected bool
	}{
		{
			name: "When a new NodePool has no annotations, it should be outdated",
			token: makeToken("4.18.0", &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{},
				},
			}),
			expected: true,
		},
		{
			name: "When an existing NodePool after upgrade has old annotation but no new annotation, it should not be outdated",
			token: makeToken("4.18.0", &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						nodePoolAnnotationCurrentConfigVersion: "old-hash",
					},
				},
				Status: hyperv1.NodePoolStatus{
					Version: "4.18.0",
				},
			}),
			expected: false,
		},
		{
			name: "When rollout hash matches and version matches, it should not be outdated",
			token: makeToken("4.18.0", &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						nodePoolAnnotationCurrentRolloutConfig: baseRolloutHash,
					},
				},
				Status: hyperv1.NodePoolStatus{
					Version: "4.18.0",
				},
			}),
			expected: false,
		},
		{
			name: "When version changes, it should be outdated",
			token: makeToken("4.19.0", &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						nodePoolAnnotationCurrentRolloutConfig: baseRolloutHash,
					},
				},
				Status: hyperv1.NodePoolStatus{
					Version: "4.18.0",
				},
			}),
			expected: true,
		},
		{
			name: "When rollout config changes, it should be outdated",
			token: makeToken("4.18.0", &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						nodePoolAnnotationCurrentRolloutConfig: "stale-rollout-hash",
					},
				},
				Status: hyperv1.NodePoolStatus{
					Version: "4.18.0",
				},
			}),
			expected: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(tc.token.isOutdated()).To(Equal(tc.expected))
		})
	}
}

func TestGenerateMCORawConfig(t *testing.T) {
	coreMachineConfig1 := `
apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  labels:
    machineconfiguration.openshift.io/role: master
  name: config-1
spec:
  config:
    ignition:
      version: 3.2.0
    storage:
      files:
      - contents:
        source: "[Service]\nType=oneshot\nExecStart=/usr/bin/echo Hello Core\n\n[Install]\nWantedBy=multi-user.target"
        filesystem: root
        mode: 493
        path: /usr/local/bin/core.sh
`
	coreMachineConfig1Defaulted := `apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  creationTimestamp: null
  labels:
    machineconfiguration.openshift.io/role: worker
  name: config-1
spec:
  baseOSExtensionsContainerImage: ""
  config:
    ignition:
      version: 3.2.0
    storage:
      files:
      - contents: null
        filesystem: root
        mode: 493
        path: /usr/local/bin/core.sh
        source: |-
          [Service]
          Type=oneshot
          ExecStart=/usr/bin/echo Hello Core

          [Install]
          WantedBy=multi-user.target
  extensions: null
  fips: false
  kernelArguments: null
  kernelType: ""
  osImageURL: ""
`

	machineConfig1 := `
apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  labels:
    machineconfiguration.openshift.io/role: master
  name: config-1
spec:
  config:
    ignition:
      version: 3.2.0
    storage:
      files:
      - contents:
        source: "[Service]\nType=oneshot\nExecStart=/usr/bin/echo Hello World\n\n[Install]\nWantedBy=multi-user.target"
        filesystem: root
        mode: 493
        path: /usr/local/bin/file1.sh
`
	machineConfig1Defaulted := `apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  creationTimestamp: null
  labels:
    machineconfiguration.openshift.io/role: worker
  name: config-1
spec:
  baseOSExtensionsContainerImage: ""
  config:
    ignition:
      version: 3.2.0
    storage:
      files:
      - contents: null
        filesystem: root
        mode: 493
        path: /usr/local/bin/file1.sh
        source: |-
          [Service]
          Type=oneshot
          ExecStart=/usr/bin/echo Hello World

          [Install]
          WantedBy=multi-user.target
  extensions: null
  fips: false
  kernelArguments: null
  kernelType: ""
  osImageURL: ""
`
	machineConfig23 := `
apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  labels:
    machineconfiguration.openshift.io/role: master
  name: config-2
spec:
  config:
    ignition:
      version: 3.2.0
    storage:
      files:
      - contents:
        source: "[Service]\nType=oneshot\nExecStart=/usr/bin/echo Hello World 2\n\n[Install]\nWantedBy=multi-user.target"
        filesystem: root
        mode: 493
        path: /usr/local/bin/file2.sh
--- # empty yamls should be ignored

---
apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  labels:
    machineconfiguration.openshift.io/role: master
  name: config-3
spec:
  config:
    ignition:
      version: 3.2.0
    storage:
      files:
      - contents:
        source: "[Service]\nType=oneshot\nExecStart=/usr/bin/echo Hello World 3\n\n[Install]\nWantedBy=multi-user.target"
        filesystem: root
        mode: 493
        path: /usr/local/bin/file3.sh
`
	machineConfig23Defaulted := `apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  creationTimestamp: null
  labels:
    machineconfiguration.openshift.io/role: worker
  name: config-2
spec:
  baseOSExtensionsContainerImage: ""
  config:
    ignition:
      version: 3.2.0
    storage:
      files:
      - contents: null
        filesystem: root
        mode: 493
        path: /usr/local/bin/file2.sh
        source: |-
          [Service]
          Type=oneshot
          ExecStart=/usr/bin/echo Hello World 2

          [Install]
          WantedBy=multi-user.target
  extensions: null
  fips: false
  kernelArguments: null
  kernelType: ""
  osImageURL: ""

---
apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  creationTimestamp: null
  labels:
    machineconfiguration.openshift.io/role: worker
  name: config-3
spec:
  baseOSExtensionsContainerImage: ""
  config:
    ignition:
      version: 3.2.0
    storage:
      files:
      - contents: null
        filesystem: root
        mode: 493
        path: /usr/local/bin/file3.sh
        source: |-
          [Service]
          Type=oneshot
          ExecStart=/usr/bin/echo Hello World 3

          [Install]
          WantedBy=multi-user.target
  extensions: null
  fips: false
  kernelArguments: null
  kernelType: ""
  osImageURL: ""
`

	kubeletConfig1 := `
apiVersion: machineconfiguration.openshift.io/v1
kind: KubeletConfig
metadata:
  name: set-max-pods
spec:
  kubeletConfig:
    maxPods: 100
`
	kubeletConfig1Defaulted := `apiVersion: machineconfiguration.openshift.io/v1
kind: KubeletConfig
metadata:
  creationTimestamp: null
  name: set-max-pods
spec:
  kubeletConfig:
    maxPods: 100
  machineConfigPoolSelector:
    matchLabels:
      machineconfiguration.openshift.io/mco-built-in: ""
status:
  conditions: null
`
	kubeletConfig2 := `
apiVersion: machineconfiguration.openshift.io/v1
kind: KubeletConfig
metadata:
  name: set-max-pods-2
spec:
  kubeletConfig:
    maxPods: 200
`
	kubeletConfig2Defaulted := `apiVersion: machineconfiguration.openshift.io/v1
kind: KubeletConfig
metadata:
  creationTimestamp: null
  name: set-max-pods-2
spec:
  kubeletConfig:
    maxPods: 200
  machineConfigPoolSelector:
    matchLabels:
      machineconfiguration.openshift.io/mco-built-in: ""
status:
  conditions: null
`

	haproxyIgnititionConfig := `apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  creationTimestamp: null
  labels:
    machineconfiguration.openshift.io/role: worker
  name: 20-apiserver-haproxy
spec:
  baseOSExtensionsContainerImage: ""
  config:
    ignition:
      version: 3.2.0
    storage:
      files:
      - contents:
          source: data:text/plain;charset=utf-8;base64,IyEvdXNyL2Jpbi9lbnYgYmFzaApzZXQgLXgKaXAgYWRkciBhZGQgMTcyLjIwLjAuMS8zMiBicmQgMTcyLjIwLjAuMSBzY29wZSBob3N0IGRldiBsbwppcCByb3V0ZSBhZGQgMTcyLjIwLjAuMS8zMiBkZXYgbG8gc2NvcGUgbGluayBzcmMgMTcyLjIwLjAuMQo=
        mode: 493
        overwrite: true
        path: /usr/local/bin/setup-apiserver-ip.sh
      - contents:
          source: data:text/plain;charset=utf-8;base64,IyEvdXNyL2Jpbi9lbnYgYmFzaApzZXQgLXgKaXAgYWRkciBkZWxldGUgMTcyLjIwLjAuMS8zMiBkZXYgbG8KaXAgcm91dGUgZGVsIDE3Mi4yMC4wLjEvMzIgZGV2IGxvIHNjb3BlIGxpbmsgc3JjIDE3Mi4yMC4wLjEK
        mode: 493
        overwrite: true
        path: /usr/local/bin/teardown-apiserver-ip.sh
      - contents:
          source: data:text/plain;charset=utf-8;base64,Z2xvYmFsCiAgbWF4Y29ubiA3MDAwCiAgbG9nIHN0ZG91dCBsb2NhbDAKICBsb2cgc3Rkb3V0IGxvY2FsMSBub3RpY2UKCmRlZmF1bHRzCiAgbW9kZSB0Y3AKICB0aW1lb3V0IGNsaWVudCAxMG0KICB0aW1lb3V0IHNlcnZlciAxMG0KICB0aW1lb3V0IGNvbm5lY3QgMTBzCiAgdGltZW91dCBjbGllbnQtZmluIDVzCiAgdGltZW91dCBzZXJ2ZXItZmluIDVzCiAgdGltZW91dCBxdWV1ZSA1cwogIHJldHJpZXMgMwoKZnJvbnRlbmQgbG9jYWxfYXBpc2VydmVyCiAgYmluZCAxNzIuMjAuMC4xOjY0NDMKICBsb2cgZ2xvYmFsCiAgbW9kZSB0Y3AKICBvcHRpb24gdGNwbG9nCiAgZGVmYXVsdF9iYWNrZW5kIHJlbW90ZV9hcGlzZXJ2ZXIKCmJhY2tlbmQgcmVtb3RlX2FwaXNlcnZlcgogIG1vZGUgdGNwCiAgbG9nIGdsb2JhbAogIG9wdGlvbiBodHRwY2hrIEdFVCAvdmVyc2lvbgogIG9wdGlvbiBsb2ctaGVhbHRoLWNoZWNrcwogIGRlZmF1bHQtc2VydmVyIGludGVyIDEwcyBmYWxsIDMgcmlzZSAzCiAgc2VydmVyIGNvbnRyb2xwbGFuZSBsb2NhbGhvc3Q6NjQ0Mwo=
        mode: 420
        overwrite: true
        path: /etc/kubernetes/apiserver-proxy-config/haproxy.cfg
      - contents:
          source: data:text/plain;charset=utf-8;base64,YXBpVmVyc2lvbjogdjEKa2luZDogUG9kCm1ldGFkYXRhOgogIGNyZWF0aW9uVGltZXN0YW1wOiBudWxsCiAgbGFiZWxzOgogICAgazhzLWFwcDoga3ViZS1hcGlzZXJ2ZXItcHJveHkKICBuYW1lOiBrdWJlLWFwaXNlcnZlci1wcm94eQogIG5hbWVzcGFjZToga3ViZS1zeXN0ZW0Kc3BlYzoKICBjb250YWluZXJzOgogIC0gY29tbWFuZDoKICAgIC0gaGFwcm94eQogICAgLSAtZgogICAgLSAvdXNyL2xvY2FsL2V0Yy9oYXByb3h5CiAgICBsaXZlbmVzc1Byb2JlOgogICAgICBmYWlsdXJlVGhyZXNob2xkOiAzCiAgICAgIGh0dHBHZXQ6CiAgICAgICAgaG9zdDogMTcyLjIwLjAuMQogICAgICAgIHBhdGg6IC92ZXJzaW9uCiAgICAgICAgcG9ydDogNjQ0MwogICAgICAgIHNjaGVtZTogSFRUUFMKICAgICAgaW5pdGlhbERlbGF5U2Vjb25kczogMTIwCiAgICAgIHBlcmlvZFNlY29uZHM6IDEyMAogICAgICBzdWNjZXNzVGhyZXNob2xkOiAxCiAgICBuYW1lOiBoYXByb3h5CiAgICBwb3J0czoKICAgIC0gY29udGFpbmVyUG9ydDogNjQ0MwogICAgICBob3N0UG9ydDogNjQ0MwogICAgICBuYW1lOiBhcGlzZXJ2ZXIKICAgICAgcHJvdG9jb2w6IFRDUAogICAgcmVzb3VyY2VzOgogICAgICByZXF1ZXN0czoKICAgICAgICBjcHU6IDEzbQogICAgICAgIG1lbW9yeTogMTZNaQogICAgc2VjdXJpdHlDb250ZXh0OgogICAgICBydW5Bc1VzZXI6IDEwMDEKICAgIHZvbHVtZU1vdW50czoKICAgIC0gbW91bnRQYXRoOiAvdXNyL2xvY2FsL2V0Yy9oYXByb3h5CiAgICAgIG5hbWU6IGNvbmZpZwogIGhvc3ROZXR3b3JrOiB0cnVlCiAgcHJpb3JpdHlDbGFzc05hbWU6IHN5c3RlbS1ub2RlLWNyaXRpY2FsCiAgdm9sdW1lczoKICAtIGhvc3RQYXRoOgogICAgICBwYXRoOiAvZXRjL2t1YmVybmV0ZXMvYXBpc2VydmVyLXByb3h5LWNvbmZpZwogICAgbmFtZTogY29uZmlnCnN0YXR1czoge30K
        mode: 420
        overwrite: true
        path: /etc/kubernetes/manifests/kube-apiserver-proxy.yaml
    systemd:
      units:
      - contents: |
          [Unit]
          Description=Sets up local IP to proxy API server requests
          Wants=network-online.target
          After=network-online.target

          [Service]
          Type=oneshot
          ExecStart=/usr/local/bin/setup-apiserver-ip.sh
          ExecStop=/usr/local/bin/teardown-apiserver-ip.sh
          RemainAfterExit=yes

          [Install]
          WantedBy=multi-user.target
        enabled: true
        name: apiserver-ip.service
  extensions: null
  fips: false
  kernelArguments: null
  kernelType: ""
  osImageURL: ""
`
	containerRuntimeConfig1 := `apiVersion: machineconfiguration.openshift.io/v1
kind: ContainerRuntimeConfig
metadata:
  name: set-pids-limit
spec:
  containerRuntimeConfig:
    logSizeMax: "0"
    overlaySize: "0"
    pidsLimit: 2048
`

	containerRuntimeConfig1Defaulted := `apiVersion: machineconfiguration.openshift.io/v1
kind: ContainerRuntimeConfig
metadata:
  creationTimestamp: null
  name: set-pids-limit
spec:
  containerRuntimeConfig:
    logSizeMax: "0"
    overlaySize: "0"
    pidsLimit: 2048
  machineConfigPoolSelector:
    matchLabels:
      machineconfiguration.openshift.io/mco-built-in: ""
status:
  conditions: null
`

	namespace := "test"
	testCases := []struct {
		name              string
		nodePool          *hyperv1.NodePool
		config            []crclient.Object
		coreConfig        []crclient.Object
		expect            string
		renderHAProxy     bool
		missingCoreConfig bool
		error             bool
	}{
		{
			name: "When a single valid MachineConfig is provided, it should return the defaulted config",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
				},
				Spec: hyperv1.NodePoolSpec{
					Config: []corev1.LocalObjectReference{
						{
							Name: "machineconfig-1",
						},
					},
				},
				Status: hyperv1.NodePoolStatus{},
			},
			config: []crclient.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "machineconfig-1",
						Namespace: namespace,
					},
					Data: map[string]string{
						TokenSecretConfigKey: machineConfig1,
					},
					BinaryData: nil,
				},
			},
			expect: machineConfig1Defaulted,
			error:  false,
		},
		{
			name: "When three valid MachineConfigs are provided in two config-maps, it should return all defaulted configs",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
				},
				Spec: hyperv1.NodePoolSpec{
					Config: []corev1.LocalObjectReference{
						{
							Name: "machineconfig-1",
						},
						{
							Name: "machineconfig-2",
						},
					},
				},
				Status: hyperv1.NodePoolStatus{},
			},
			config: []crclient.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "machineconfig-1",
						Namespace: namespace,
					},
					Data: map[string]string{
						TokenSecretConfigKey: machineConfig1,
					},
				},
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "machineconfig-2",
						Namespace: namespace,
					},
					Data: map[string]string{
						TokenSecretConfigKey: machineConfig23,
					},
				},
			},
			expect: machineConfig1Defaulted + "\n---\n" + machineConfig23Defaulted,
			error:  false,
		},
		{
			name: "When a non-existent config is referenced, it should fail",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
				},
				Spec: hyperv1.NodePoolSpec{
					Config: []corev1.LocalObjectReference{
						{
							Name: "does-not-exist",
						},
					},
				},
				Status: hyperv1.NodePoolStatus{},
			},
			config: []crclient.Object{},
			expect: "",
			error:  true,
		},
		{
			name: "When a single valid ContainerRuntimeConfig is provided, it should return the defaulted config",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
				},
				Spec: hyperv1.NodePoolSpec{
					Config: []corev1.LocalObjectReference{
						{
							Name: "containerRuntimeConfig-1",
						},
					},
				},
			},
			config: []crclient.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "containerRuntimeConfig-1",
						Namespace: namespace,
					},
					Data: map[string]string{
						TokenSecretConfigKey: containerRuntimeConfig1,
					},
				},
			},
			expect: containerRuntimeConfig1Defaulted,
			error:  false,
		},
		{
			name: "When a valid MachineConfig with a core MachineConfig is provided, it should return both defaulted configs",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
				},
				Spec: hyperv1.NodePoolSpec{
					Config: []corev1.LocalObjectReference{
						{
							Name: "machineconfig-1",
						},
					},
				},
				Status: hyperv1.NodePoolStatus{},
			},
			config: []crclient.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "machineconfig-1",
						Namespace: namespace,
					},
					Data: map[string]string{
						TokenSecretConfigKey: machineConfig1,
					},
					BinaryData: nil,
				},
			},
			coreConfig: []crclient.Object{
				&corev1.ConfigMap{
					TypeMeta: metav1.TypeMeta{},
					ObjectMeta: metav1.ObjectMeta{
						Name:      "core-ignition-config-1",
						Namespace: "test-test",
						Labels: map[string]string{
							nodePoolCoreIgnitionConfigLabel: "true",
						},
					},
					Data: map[string]string{
						TokenSecretConfigKey: coreMachineConfig1,
					},
				},
				&corev1.ConfigMap{
					TypeMeta: metav1.TypeMeta{},
					ObjectMeta: metav1.ObjectMeta{
						Name:      "core-ignition-config-2",
						Namespace: "test-test",
						Labels: map[string]string{
							nodePoolCoreIgnitionConfigLabel: "true",
						},
					},
				},
				&corev1.ConfigMap{
					TypeMeta: metav1.TypeMeta{},
					ObjectMeta: metav1.ObjectMeta{
						Name:      "core-ignition-config-3",
						Namespace: "test-test",
						Labels: map[string]string{
							nodePoolCoreIgnitionConfigLabel: "true",
						},
					},
				},
			},
			expect: coreMachineConfig1Defaulted + "\n---\n" + machineConfig1Defaulted,
			error:  false,
		},
		{
			name: "When a valid MachineConfig with a core MachineConfig and independent namespace is provided, it should ignore the independent namespace",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
				},
				Spec: hyperv1.NodePoolSpec{
					Config: []corev1.LocalObjectReference{
						{
							Name: "machineconfig-1",
						},
					},
				},
				Status: hyperv1.NodePoolStatus{},
			},
			config: []crclient.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "machineconfig-1",
						Namespace: namespace,
					},
					Data: map[string]string{
						TokenSecretConfigKey: machineConfig1,
					},
					BinaryData: nil,
				},
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "core-machineconfig",
						Namespace: "separatenamespace",
					},
					Data: map[string]string{
						TokenSecretConfigKey: coreMachineConfig1,
					},
				},
			},
			coreConfig: []crclient.Object{
				&corev1.ConfigMap{
					TypeMeta: metav1.TypeMeta{},
					ObjectMeta: metav1.ObjectMeta{
						Name:      "core-ignition-config-1",
						Namespace: "test-test",
						Labels: map[string]string{
							nodePoolCoreIgnitionConfigLabel: "true",
						},
					},
					Data: map[string]string{
						TokenSecretConfigKey: coreMachineConfig1,
					},
				},
				&corev1.ConfigMap{
					TypeMeta: metav1.TypeMeta{},
					ObjectMeta: metav1.ObjectMeta{
						Name:      "core-ignition-config-2",
						Namespace: "test-test",
						Labels: map[string]string{
							nodePoolCoreIgnitionConfigLabel: "true",
						},
					},
				},
				&corev1.ConfigMap{
					TypeMeta: metav1.TypeMeta{},
					ObjectMeta: metav1.ObjectMeta{
						Name:      "core-ignition-config-3",
						Namespace: "test-test",
						Labels: map[string]string{
							nodePoolCoreIgnitionConfigLabel: "true",
						},
					},
				},
			},
			expect: coreMachineConfig1Defaulted + "\n---\n" + machineConfig1Defaulted,
			error:  false,
		},
		{
			name: "When no configs are provided, it should return missingConfigs error",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
				},
			},
			missingCoreConfig: true,
			error:             true,
		},
		{
			name: "When HAProxy config is set, it should include it in the generated config",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
				},
				Spec: hyperv1.NodePoolSpec{
					Config: []corev1.LocalObjectReference{
						{
							Name: "machineconfig-1",
						},
					},
				},
			},
			config: []crclient.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "machineconfig-1",
						Namespace: namespace,
					},
					Data: map[string]string{
						TokenSecretConfigKey: machineConfig1,
					},
					BinaryData: nil,
				},
			},
			// Have only 2 core configs as setting rolloutConfig.haproxyRawConfig will decrease the requirement of number of core configs.
			renderHAProxy: true,
			coreConfig: []crclient.Object{
				&corev1.ConfigMap{
					TypeMeta: metav1.TypeMeta{},
					ObjectMeta: metav1.ObjectMeta{
						Name:      "core-ignition-config-1",
						Namespace: "test-test",
						Labels: map[string]string{
							nodePoolCoreIgnitionConfigLabel: "true",
						},
					},
				},
				&corev1.ConfigMap{
					TypeMeta: metav1.TypeMeta{},
					ObjectMeta: metav1.ObjectMeta{
						Name:      "core-ignition-config-2",
						Namespace: "test-test",
						Labels: map[string]string{
							nodePoolCoreIgnitionConfigLabel: "true",
						},
					},
				},
			},
			expect: haproxyIgnititionConfig + "\n---\n" + machineConfig1Defaulted, // + "\n---\n" + machineConfig1Defaulted,
		},
		{
			name: "When a single valid KubeletConfig is provided, it should return the defaulted config",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
				},
				Spec: hyperv1.NodePoolSpec{
					Config: []corev1.LocalObjectReference{
						{
							Name: "kubeletconfig-1",
						},
					},
				},
				Status: hyperv1.NodePoolStatus{},
			},
			config: []crclient.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kubeletconfig-1",
						Namespace: namespace,
					},
					Data: map[string]string{
						TokenSecretConfigKey: kubeletConfig1,
					},
					BinaryData: nil,
				},
			},
			expect: kubeletConfig1Defaulted,
			error:  false,
		},
		{
			name: "When two valid KubeletConfigs are provided, it should return both defaulted configs",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
				},
				Spec: hyperv1.NodePoolSpec{
					Config: []corev1.LocalObjectReference{
						{
							Name: "kubeletconfig-1",
						},
						{
							Name: "kubeletconfig-2",
						},
					},
				},
				Status: hyperv1.NodePoolStatus{},
			},
			config: []crclient.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kubeletconfig-1",
						Namespace: namespace,
					},
					Data: map[string]string{
						TokenSecretConfigKey: kubeletConfig1,
					},
				},
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "kubeletconfig-2",
						Namespace: namespace,
					},
					Data: map[string]string{
						TokenSecretConfigKey: kubeletConfig2,
					},
				},
			},
			expect: kubeletConfig1Defaulted + "\n---\n" + kubeletConfig2Defaulted,
			error:  false,
		},
		{
			name: "When spec.Configs has unsupported content, it should fail",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
				},
				Spec: hyperv1.NodePoolSpec{
					Config: []corev1.LocalObjectReference{
						{
							Name: "unsupported",
						},
					},
				},
				Status: hyperv1.NodePoolStatus{},
			},
			config: []crclient.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "unsupported",
						Namespace: namespace,
					},
					Data: map[string]string{
						TokenSecretConfigKey: "unsupported",
					},
				},
			},
			error: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			tc.config = append(tc.config, &corev1.Secret{
				Data: map[string][]byte{".dockerconfigjson": nil},
			})

			hc := &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test",
					Namespace:   "test",
					Annotations: map[string]string{"hypershift.openshift.io/control-plane-operator-image": "cpo-image"},
				},
				Status: hyperv1.HostedClusterStatus{KubeConfig: &corev1.LocalObjectReference{Name: "kubeconfig"}},
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
					},
				},
			}

			fakeObjects := append(tc.config, coreConfigMaps...)
			if tc.coreConfig != nil {
				fakeObjects = append(tc.config, tc.coreConfig...)
			}
			if tc.missingCoreConfig {
				fakeObjects = tc.config
			}

			cg := ConfigGenerator{
				Client:                fake.NewClientBuilder().WithObjects(fakeObjects...).Build(),
				hostedCluster:         hc,
				nodePool:              tc.nodePool,
				controlplaneNamespace: "test-test",
				rolloutConfig: &rolloutConfig{
					haproxyRawConfig: "",
				},
			}
			if tc.renderHAProxy {
				cg.haproxyRawConfig = haproxyIgnititionConfig
			}

			got, rolloutRaw, err := cg.generateMCORawConfig(t.Context(), hc.Spec.Capabilities)
			if tc.error {
				g.Expect(err).To(HaveOccurred())
				if tc.missingCoreConfig {
					var missingCoreConfigError *MissingCoreConfigError
					g.Expect(errors.As(err, &missingCoreConfigError)).To(BeTrue())
				}
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			if diff := cmp.Diff(got, tc.expect); diff != "" {
				t.Errorf("actual config differs from expected: %s", diff)
			}

			if tc.renderHAProxy {
				g.Expect(rolloutRaw).ToNot(Equal(got),
					"rollout config should exclude haproxy content")
				g.Expect(rolloutRaw).ToNot(ContainSubstring("haproxy"),
					"rollout config should not contain haproxy content")
			} else {
				g.Expect(rolloutRaw).To(Equal(got),
					"rollout config should equal full config when no haproxy is rendered")
			}
		})
	}
}

func TestMissingCoreConfigError(t *testing.T) {
	g := NewWithT(t)
	err := &MissingCoreConfigError{
		Got:      3,
		Expected: 1,
	}

	g.Expect(err.Error()).To(Equal("expected 1 core ignition configs, found 3"))

}

func TestGetCoreConfigs(t *testing.T) {
	namespace := "test"
	testCases := []struct {
		name                     string
		hostedCluster            *hyperv1.HostedCluster
		haproxyRawConfig         string
		imageTagMirrorsSupported bool
		existingConfigMaps       []crclient.Object
		expectedConfigMapCount   int
		expectedError            error
	}{
		{
			name: "When there are ImageTagMirrors in HC and the control plane operator supports them it should return 4 core configs",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					ImageTagMirrors: []hyperv1.ImageTagMirror{{Source: "test", Mirrors: []string{"mirror"}}},
				},
			},
			imageTagMirrorsSupported: true,
			existingConfigMaps: []crclient.Object{
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config1", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config2", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config3", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config4", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
			},
			expectedConfigMapCount: 4,
		},
		{
			name: "When there are ImageTagMirrors in HC and the control plane operator supports them but the config is missing it should fail",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					ImageTagMirrors: []hyperv1.ImageTagMirror{{Source: "test", Mirrors: []string{"mirror"}}},
				},
			},
			imageTagMirrorsSupported: true,
			existingConfigMaps: []crclient.Object{
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config1", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config2", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config3", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
			},
			expectedConfigMapCount: 3,
			expectedError:          &MissingCoreConfigError{Got: 3, Expected: 4},
		},
		{
			name: "When there are ImageTagMirrors in HC and the control plane operator does not support them it should return 3 core configs",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					ImageTagMirrors: []hyperv1.ImageTagMirror{{Source: "test", Mirrors: []string{"mirror"}}},
				},
			},
			imageTagMirrorsSupported: false,
			existingConfigMaps: []crclient.Object{
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config1", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config2", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config3", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
			},
			expectedConfigMapCount: 3,
		},
		{
			name: "When there are ImageContentSources and ImageTagMirrors in HC it should return 5 core configs",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					ImageContentSources: []hyperv1.ImageContentSource{{Source: "test"}},
					ImageTagMirrors:     []hyperv1.ImageTagMirror{{Source: "test", Mirrors: []string{"mirror"}}},
				},
			},
			imageTagMirrorsSupported: true,
			existingConfigMaps: []crclient.Object{
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config1", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config2", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config3", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config4", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config5", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
			},
			expectedConfigMapCount: 5,
		},
		{
			name:                     "When there are no ImageTagMirrors in HC and the control plane operator supports them it should still return 3 core configs",
			hostedCluster:            &hyperv1.HostedCluster{},
			imageTagMirrorsSupported: true,
			existingConfigMaps: []crclient.Object{
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config1", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config2", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config3", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
			},
			expectedConfigMapCount: 3,
		},
		{
			name:          "When there are 3 core configs it should return them",
			hostedCluster: &hyperv1.HostedCluster{},
			existingConfigMaps: []crclient.Object{
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config1", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config2", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config3", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
			},
			expectedConfigMapCount: 3,
			expectedError:          nil,
		},
		{
			name: "When there are ImageContentSources in HC it should return 4 core configs",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					ImageContentSources: []hyperv1.ImageContentSource{{Source: "test"}},
				},
			},
			existingConfigMaps: []crclient.Object{
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config1", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config2", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config3", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config4", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
			},
			expectedConfigMapCount: 4,
			expectedError:          nil,
		},
		{
			name:             "When there is haproxy content set it should return only 2 core configs",
			hostedCluster:    &hyperv1.HostedCluster{},
			haproxyRawConfig: "some-config",
			existingConfigMaps: []crclient.Object{
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config1", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config2", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
			},
			expectedConfigMapCount: 2,
			expectedError:          nil,
		},
		{
			name:          "When there are not enough core configs it should fail",
			hostedCluster: &hyperv1.HostedCluster{},
			existingConfigMaps: []crclient.Object{
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config1", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config2", Namespace: namespace, Labels: map[string]string{nodePoolCoreIgnitionConfigLabel: "true"}}},
			},
			expectedConfigMapCount: 2,
			expectedError:          &MissingCoreConfigError{Got: 2, Expected: 3},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			fakeClient := fake.NewClientBuilder().WithObjects(tc.existingConfigMaps...).Build()
			cg := &ConfigGenerator{
				Client:                   fakeClient,
				hostedCluster:            tc.hostedCluster,
				controlplaneNamespace:    namespace,
				imageTagMirrorsSupported: tc.imageTagMirrorsSupported,
				rolloutConfig: &rolloutConfig{
					haproxyRawConfig: tc.haproxyRawConfig,
				},
			}

			configs, err := cg.getCoreConfigs(t.Context())
			if tc.expectedError != nil {
				g.Expect(err).To(HaveOccurred())
				g.Expect(configs).To(HaveLen(tc.expectedConfigMapCount))
				g.Expect(err).To(MatchError(tc.expectedError))
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(configs).To(HaveLen(tc.expectedConfigMapCount))
		})
	}
}

func TestGetUserConfigs(t *testing.T) {
	namespace := "test"
	testCases := []struct {
		name            string
		nodePool        *hyperv1.NodePool
		existingConfigs []crclient.Object
		expectedConfigs []crclient.Object
		expectedError   bool
	}{
		{
			name: "When no configs in NodePool it should return none",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Config: []corev1.LocalObjectReference{},
				},
			},
			existingConfigs: []crclient.Object{},
			expectedConfigs: nil,
			expectedError:   false,
		},
		{
			name: "When there is a single config in NodePool it should return it",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace},
				Spec: hyperv1.NodePoolSpec{
					Config: []corev1.LocalObjectReference{
						{Name: "config1"},
					},
				},
			},
			existingConfigs: []crclient.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: "config1", Namespace: namespace},
					Data:       map[string]string{"key": "value"},
				},
			},
			expectedConfigs: []crclient.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: "config1", Namespace: namespace},
					Data:       map[string]string{"key": "value"},
				},
			},
			expectedError: false,
		},
		{
			name: "When there are multiple configs in NodePool it should return them",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace},
				Spec: hyperv1.NodePoolSpec{
					Config: []corev1.LocalObjectReference{
						{Name: "config1"},
						{Name: "config2"},
					},
				},
			},
			existingConfigs: []crclient.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: "config1", Namespace: namespace},
					Data:       map[string]string{"key1": "value1"},
				},
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: "config2", Namespace: namespace},
					Data:       map[string]string{"key2": "value2"},
				},
			},
			expectedConfigs: []crclient.Object{
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: "config1", Namespace: namespace},
					Data:       map[string]string{"key1": "value1"},
				},
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: "config2", Namespace: namespace},
					Data:       map[string]string{"key2": "value2"},
				},
			},
			expectedError: false,
		},
		{
			name: "When the config not found it should fail",
			nodePool: &hyperv1.NodePool{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace},
				Spec: hyperv1.NodePoolSpec{
					Config: []corev1.LocalObjectReference{
						{Name: "non-existent-config"},
					},
				},
			},
			existingConfigs: []crclient.Object{},
			expectedConfigs: []crclient.Object{},
			expectedError:   true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			fakeClient := fake.NewClientBuilder().WithObjects(tc.existingConfigs...).Build()
			cg := &ConfigGenerator{
				Client:   fakeClient,
				nodePool: tc.nodePool,
			}

			configs, err := cg.getUserConfigs(t.Context())
			if tc.expectedError {
				g.Expect(err).To(HaveOccurred(), "Expected an error, but got none")
				return
			}
			g.Expect(err).ToNot(HaveOccurred(), "Unexpected error")
			g.Expect(len(configs)).To(Equal(len(tc.expectedConfigs)))
		})
	}
}

func TestDefaultAndValidateConfigManifest(t *testing.T) {
	imageTagMirrorSet := []byte(`
apiVersion: config.openshift.io/v1
kind: ImageTagMirrorSet
metadata:
  labels:
    machineconfiguration.openshift.io/role: worker
  name: cluster
spec:
  imageTagMirrors:
  - mirrors:
    - mirror.example.com/team
    source: quay.io/team
`)
	testCases := []struct {
		name                   string
		input                  []byte
		allowImageTagMirrorSet bool
		expectedOutput         []byte
		error                  error
	}{
		{
			name:                   "When an ImageTagMirrorSet is provided and allowed, it should return it unchanged",
			input:                  imageTagMirrorSet,
			allowImageTagMirrorSet: true,
			expectedOutput:         imageTagMirrorSet,
		},
		{
			name:  "When an ImageTagMirrorSet is provided and not allowed, it should fail with unsupported type",
			input: imageTagMirrorSet,
			error: fmt.Errorf("unsupported config type: *v1.ImageTagMirrorSet"),
		},
		{
			name: "When a valid MachineConfig is provided, it should return the defaulted config",
			input: []byte(`
apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  name: test-config
`),
			expectedOutput: []byte(`
apiVersion: machineconfiguration.openshift.io/v1
kind: MachineConfig
metadata:
  creationTimestamp: null
  labels:
    machineconfiguration.openshift.io/role: worker
  name: test-config
spec:
  baseOSExtensionsContainerImage: ""
  config: null
  extensions: null
  fips: false
  kernelArguments: null
  kernelType: ""
  osImageURL: ""
`),
			error: nil,
		},
		{
			name: "When the manifest is not valid, it should fail to decode",
			input: []byte(`
invalid: yaml
  - content
`),
			expectedOutput: nil,
			error:          fmt.Errorf("error decoding config: Object 'Kind' is missing in '\ninvalid: yaml\n  - content\n'"),
		},
		{
			name: "When the API is not supported config, it should fail with unsupported type",
			input: []byte(`
apiVersion: hypershift.openshift.io/v1beta1
kind: HostedCluster
metadata:
  name: example-cluster
spec:
  release:
    image: quay.io/openshift-release-dev/ocp-release:4.12.0-rc.3-x86_64
`),
			expectedOutput: nil,
			error:          fmt.Errorf("error decoding config: no kind \"HostedCluster\" is registered for version \"hypershift.openshift.io/v1beta1\" in scheme"),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			cg := &ConfigGenerator{}
			output, err := cg.defaultAndValidateConfigManifest(tc.input, tc.allowImageTagMirrorSet)
			if tc.error != nil {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring(tc.error.Error()))
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(output).To(MatchYAML(tc.expectedOutput))

		})
	}
}

func TestGetPlatformConfigs(t *testing.T) {
	ipv4Networking := hyperv1.ClusterNetworking{
		ClusterNetwork: []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.132.0.0/14")}},
		ServiceNetwork: []hyperv1.ServiceNetworkEntry{{CIDR: *ipnet.MustParseCIDR("172.31.0.0/16")}},
	}
	dualStackNetworking := hyperv1.ClusterNetworking{
		ClusterNetwork: []hyperv1.ClusterNetworkEntry{
			{CIDR: *ipnet.MustParseCIDR("10.132.0.0/14")},
			{CIDR: *ipnet.MustParseCIDR("fd01::/48")},
		},
		ServiceNetwork: []hyperv1.ServiceNetworkEntry{
			{CIDR: *ipnet.MustParseCIDR("172.31.0.0/16")},
			{CIDR: *ipnet.MustParseCIDR("fd02::/112")},
		},
	}

	testCases := []struct {
		name          string
		nodePool      *hyperv1.NodePool
		networking    hyperv1.ClusterNetworking
		expectConfigs bool
	}{
		{
			// No config may ever be generated for default-network NodePools:
			// anything emitted here becomes part of the NodePool config hash and
			// would trigger a fleet-wide rollout when the HyperShift operator is
			// upgraded.
			name: "When platform is KubeVirt with default network on a dual-stack cluster it should return no configs to keep the config hash unchanged",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type:     hyperv1.KubevirtPlatform,
						Kubevirt: &hyperv1.KubevirtNodePoolPlatform{
							// AttachDefaultNetwork defaults to true when nil
						},
					},
				},
			},
			networking:    dualStackNetworking,
			expectConfigs: false,
		},
		{
			name: "When platform is KubeVirt with multus primary network on an IPv4-only cluster it should return no configs to keep the config hash unchanged",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.KubevirtPlatform,
						Kubevirt: &hyperv1.KubevirtNodePoolPlatform{
							AttachDefaultNetwork: ptr.To(false),
							AdditionalNetworks: []hyperv1.KubevirtNetwork{
								{Name: "ns1/localnet-net"},
							},
						},
					},
				},
			},
			networking:    ipv4Networking,
			expectConfigs: false,
		},
		{
			name: "When platform is KubeVirt with multus primary network on a dual-stack cluster it should return the override config",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.KubevirtPlatform,
						Kubevirt: &hyperv1.KubevirtNodePoolPlatform{
							AttachDefaultNetwork: ptr.To(false),
							AdditionalNetworks: []hyperv1.KubevirtNetwork{
								{Name: "ns1/localnet-net"},
							},
						},
					},
				},
			},
			networking:    dualStackNetworking,
			expectConfigs: true,
		},
		{
			name: "When platform is AWS it should return no configs",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.AWSPlatform,
					},
				},
			},
			networking:    dualStackNetworking,
			expectConfigs: false,
		},
		{
			name: "When platform is KubeVirt with nil Kubevirt spec it should return no configs",
			nodePool: &hyperv1.NodePool{
				Spec: hyperv1.NodePoolSpec{
					Platform: hyperv1.NodePoolPlatform{
						Type: hyperv1.KubevirtPlatform,
					},
				},
			},
			networking:    dualStackNetworking,
			expectConfigs: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			cg := &ConfigGenerator{
				nodePool: tc.nodePool,
				hostedCluster: &hyperv1.HostedCluster{
					Spec: hyperv1.HostedClusterSpec{
						Networking: tc.networking,
					},
				},
			}

			configs, err := cg.getPlatformConfigs()
			g.Expect(err).ToNot(HaveOccurred())

			if tc.expectConfigs {
				g.Expect(configs).ToNot(BeNil())
				g.Expect(configs).To(HaveLen(1))
				g.Expect(configs[0].Data).To(HaveKey(TokenSecretConfigKey))
				g.Expect(configs[0].Data[TokenSecretConfigKey]).ToNot(BeEmpty())
			} else {
				g.Expect(configs).To(BeNil())
			}
		})
	}
}

func TestKubevirtPlatformConfig(t *testing.T) {
	// The generation matrix (multus/default network, IPv4/dual-stack, non-KubeVirt,
	// nil spec) is covered by network_test.go's TestGenerateNetworkOverrideMachineConfig,
	// and the ConfigMap wiring is covered by TestGetPlatformConfigs (which calls this
	// method). This test only asserts the wiring: the HostedCluster networking is passed
	// through, so a multus NodePool on a dual-stack cluster yields the no-op override.
	g := NewWithT(t)

	cg := &ConfigGenerator{
		nodePool: &hyperv1.NodePool{
			Spec: hyperv1.NodePoolSpec{
				Platform: hyperv1.NodePoolPlatform{
					Type: hyperv1.KubevirtPlatform,
					Kubevirt: &hyperv1.KubevirtNodePoolPlatform{
						AttachDefaultNetwork: ptr.To(false),
						AdditionalNetworks: []hyperv1.KubevirtNetwork{
							{Name: "ns1/localnet-net"},
						},
					},
				},
			},
		},
		hostedCluster: &hyperv1.HostedCluster{
			Spec: hyperv1.HostedClusterSpec{
				Networking: hyperv1.ClusterNetworking{
					ClusterNetwork: []hyperv1.ClusterNetworkEntry{
						{CIDR: *ipnet.MustParseCIDR("10.132.0.0/14")},
						{CIDR: *ipnet.MustParseCIDR("fd01::/48")},
					},
				},
			},
		},
	}

	result, err := cg.kubevirtPlatformConfig()
	g.Expect(err).ToNot(HaveOccurred())
	// The override MachineConfig replacing the MCO-rendered nmstate files is generated.
	g.Expect(result).To(ContainSubstring("01-kubevirt-network"))
	g.Expect(result).To(ContainSubstring("001-nmstate-disable-ipv6-autoconf"))
	g.Expect(result).To(ContainSubstring("002-nmstate-arp-proxy-ipv6-gw"))
}

func TestGlobalConfigString(t *testing.T) {
	expectedGlobalConfigStringWhenEmpty := `{"metadata":{"name":"cluster","creationTimestamp":null},"spec":{"trustedCA":{"name":""}},"status":{}}
{"metadata":{"name":"cluster","creationTimestamp":null},"spec":{"additionalTrustedCA":{"name":""},"registrySources":{}},"status":{}}
`
	expectedGlobalConfigStringWithValues := `{"metadata":{"name":"cluster","creationTimestamp":null},"spec":{"httpProxy":"proxy","noProxy":"noProxy","trustedCA":{"name":""}},"status":{"httpProxy":"proxy","noProxy":".cluster.local,.local,.svc,127.0.0.1,localhost,noProxy"}}
{"metadata":{"name":"cluster","creationTimestamp":null},"spec":{"externalRegistryHostnames":["external registry"],"additionalTrustedCA":{"name":""},"registrySources":{}},"status":{}}
`
	expectedGlobalConfigStringWithTLSProfile := `{"metadata":{"name":"cluster","creationTimestamp":null},"spec":{"trustedCA":{"name":""}},"status":{}}
{"metadata":{"name":"cluster","creationTimestamp":null},"spec":{"additionalTrustedCA":{"name":""},"registrySources":{}},"status":{}}
null
`

	expectedGlobalConfigStringWithTLSProfileSet := `{"metadata":{"name":"cluster","creationTimestamp":null},"spec":{"trustedCA":{"name":""}},"status":{}}
{"metadata":{"name":"cluster","creationTimestamp":null},"spec":{"additionalTrustedCA":{"name":""},"registrySources":{}},"status":{}}
{"type":"Custom","custom":{"ciphers":["TLS_AES_128_GCM_SHA256"],"minTLSVersion":"VersionTLS13"}}
`

	testCases := []struct {
		name           string
		globalConfig   *hyperv1.ClusterConfiguration
		releaseImage   *releaseinfo.ReleaseImage
		expectedOutput string
	}{
		// Expected behavior for backward compatibility for empty values is:
		// return serialized string with empty values for AdditionalTrustedCA and RegistrySources and drop everything else even if it doesn't have a omitempty tag in the API.
		{
			name:           "When Empty GlobalConfig it should return serialized string honoring backward compatibility expectation (see code comment)",
			globalConfig:   &hyperv1.ClusterConfiguration{},
			releaseImage:   &releaseinfo.ReleaseImage{ImageStream: &imageapi.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: "4.18.0"}}},
			expectedOutput: expectedGlobalConfigStringWhenEmpty,
		},
		{
			name: "When GlobalConfig is set with empty structs it should return serialized string honoring backward compatibility expectation (see code comment)",
			globalConfig: &hyperv1.ClusterConfiguration{
				APIServer:      &configv1.APIServerSpec{},
				Authentication: &configv1.AuthenticationSpec{},
				FeatureGate:    &configv1.FeatureGateSpec{},
				Image:          &configv1.ImageSpec{},
				Proxy:          &configv1.ProxySpec{},
			},
			releaseImage:   &releaseinfo.ReleaseImage{ImageStream: &imageapi.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: "4.18.0"}}},
			expectedOutput: expectedGlobalConfigStringWhenEmpty,
		},
		{
			name: "When GlobalConfig is set with some values GlobalConfig it should keep them and it should honor backward compatibility expectation (see code comment)",
			globalConfig: &hyperv1.ClusterConfiguration{
				APIServer:      &configv1.APIServerSpec{},
				Authentication: &configv1.AuthenticationSpec{},
				FeatureGate:    &configv1.FeatureGateSpec{},
				Image: &configv1.ImageSpec{
					AllowedRegistriesForImport: []configv1.RegistryLocation{},
					ExternalRegistryHostnames:  []string{"external registry"},
					AdditionalTrustedCA:        configv1.ConfigMapNameReference{},
					RegistrySources:            configv1.RegistrySources{},
				},
				Proxy: &configv1.ProxySpec{
					HTTPProxy:          "proxy",
					HTTPSProxy:         "",
					NoProxy:            "noProxy",
					ReadinessEndpoints: []string{},
					TrustedCA:          configv1.ConfigMapNameReference{},
				},
			},
			releaseImage:   &releaseinfo.ReleaseImage{ImageStream: &imageapi.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: "4.18.0"}}},
			expectedOutput: expectedGlobalConfigStringWithValues,
		},
		{
			name:           "When release image is >= 4.23 with no TLS profile it should include null TLS profile in config string",
			globalConfig:   &hyperv1.ClusterConfiguration{},
			releaseImage:   &releaseinfo.ReleaseImage{ImageStream: &imageapi.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: "4.23.0"}}},
			expectedOutput: expectedGlobalConfigStringWithTLSProfile,
		},
		{
			name: "When release image is >= 4.23 with TLS profile set it should include only TLS profile in config string",
			globalConfig: &hyperv1.ClusterConfiguration{
				APIServer: &configv1.APIServerSpec{
					TLSSecurityProfile: &configv1.TLSSecurityProfile{
						Type: configv1.TLSProfileCustomType,
						Custom: &configv1.CustomTLSProfile{
							TLSProfileSpec: configv1.TLSProfileSpec{
								Ciphers:       []string{"TLS_AES_128_GCM_SHA256"},
								MinTLSVersion: configv1.VersionTLS13,
							},
						},
					},
					Encryption: configv1.APIServerEncryption{Type: configv1.EncryptionTypeAESCBC},
				},
			},
			releaseImage:   &releaseinfo.ReleaseImage{ImageStream: &imageapi.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: "4.23.0"}}},
			expectedOutput: expectedGlobalConfigStringWithTLSProfileSet,
		},
		{
			name:           "When release image is a 4.23 CI pre-release it should still include TLS profile in config string",
			globalConfig:   &hyperv1.ClusterConfiguration{},
			releaseImage:   &releaseinfo.ReleaseImage{ImageStream: &imageapi.ImageStream{ObjectMeta: metav1.ObjectMeta{Name: "4.23.0-0.ci-2026-08-11-110857"}}},
			expectedOutput: expectedGlobalConfigStringWithTLSProfile,
		},
	}

	for _, tc := range testCases {
		hcluster := &hyperv1.HostedCluster{
			Spec: hyperv1.HostedClusterSpec{
				Configuration: tc.globalConfig,
			},
		}

		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			output, err := globalConfigString(hcluster, tc.releaseImage, false)
			g.Expect(err).ToNot(HaveOccurred())
			if diff := cmp.Diff(output, tc.expectedOutput); diff != "" {
				t.Errorf("actual config differs from expected: %s", diff)
			}
		})
	}
}

func TestCloudConfigHash(t *testing.T) {
	controlPlaneNamespace := "test-cp"
	azureCloudConfig := cpomanifests.AzureProviderConfig(controlPlaneNamespace)
	azureCloudConfig.Data = map[string]string{
		"cloud.conf": `{"tenantId":"t1","subscriptionId":"s1"}`,
	}

	azureCloudConfigDifferent := cpomanifests.AzureProviderConfig(controlPlaneNamespace)
	azureCloudConfigDifferent.Data = map[string]string{
		"cloud.conf": `{"tenantId":"t1","subscriptionId":"s1","userAssignedIdentityID":"new-id"}`,
	}

	testCases := []struct {
		name        string
		platform    hyperv1.PlatformType
		objects     []crclient.Object
		expectEmpty bool
	}{
		{
			name:     "When platform is Azure and cloud config exists it should return a hash",
			platform: hyperv1.AzurePlatform,
			objects:  []crclient.Object{azureCloudConfig.DeepCopy()},
		},
		{
			name:        "When platform is Azure and cloud config is missing it should return empty",
			platform:    hyperv1.AzurePlatform,
			objects:     []crclient.Object{},
			expectEmpty: true,
		},
		{
			name:        "When platform is AWS it should return empty",
			platform:    hyperv1.AWSPlatform,
			objects:     []crclient.Object{},
			expectEmpty: true,
		},
		{
			name:     "When cloud config content changes it should produce a different hash",
			platform: hyperv1.AzurePlatform,
			objects:  []crclient.Object{azureCloudConfigDifferent.DeepCopy()},
		},
		{
			name:     "When platform is OpenStack and cloud config exists it should return a hash",
			platform: hyperv1.OpenStackPlatform,
			objects: []crclient.Object{func() crclient.Object {
				cm := cpomanifests.OpenStackProviderConfig(controlPlaneNamespace)
				cm.Data = map[string]string{"cloud.conf": `[Global]\nauth-url=https://openstack.example.com`}
				return cm
			}()},
		},
		{
			name:        "When platform is OpenStack and cloud config is missing it should return empty",
			platform:    hyperv1.OpenStackPlatform,
			objects:     []crclient.Object{},
			expectEmpty: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.objects...).Build()

			cg := &ConfigGenerator{
				Client: fakeClient,
				hostedCluster: &hyperv1.HostedCluster{
					Spec: hyperv1.HostedClusterSpec{
						Platform: hyperv1.PlatformSpec{
							Type: tc.platform,
						},
					},
				},
				controlplaneNamespace: controlPlaneNamespace,
				rolloutConfig:         &rolloutConfig{},
			}

			hash, err := cg.GetCloudConfigHash(t.Context())
			g.Expect(err).ToNot(HaveOccurred())

			if tc.expectEmpty {
				g.Expect(hash).To(BeEmpty())
			} else {
				g.Expect(hash).ToNot(BeEmpty())
			}
		})
	}

	t.Run("When content differs the hashes should differ", func(t *testing.T) {
		g := NewWithT(t)

		getHash := func(obj crclient.Object) string {
			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(obj).Build()
			cg := &ConfigGenerator{
				Client: fakeClient,
				hostedCluster: &hyperv1.HostedCluster{
					Spec: hyperv1.HostedClusterSpec{
						Platform: hyperv1.PlatformSpec{
							Type: hyperv1.AzurePlatform,
						},
					},
				},
				controlplaneNamespace: controlPlaneNamespace,
				rolloutConfig:         &rolloutConfig{},
			}
			hash, err := cg.GetCloudConfigHash(t.Context())
			g.Expect(err).ToNot(HaveOccurred())
			return hash
		}

		hash1 := getHash(azureCloudConfig.DeepCopy())
		hash2 := getHash(azureCloudConfigDifferent.DeepCopy())
		g.Expect(hash1).ToNot(Equal(hash2))
	})

	t.Run("When a non-NotFound error occurs it should return the error", func(t *testing.T) {
		g := NewWithT(t)
		injectedErr := errors.New("connection refused")
		fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(_ context.Context, _ crclient.WithWatch, _ crclient.ObjectKey, _ crclient.Object, _ ...crclient.GetOption) error {
				return injectedErr
			},
		}).Build()

		cg := &ConfigGenerator{
			Client: fakeClient,
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AzurePlatform,
					},
				},
			},
			controlplaneNamespace: controlPlaneNamespace,
			rolloutConfig:         &rolloutConfig{},
		}

		_, err := cg.GetCloudConfigHash(t.Context())
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("connection refused"))
	})
}

func TestEndpointConfigString(t *testing.T) {
	testKubeconfig := `apiVersion: v1
kind: Config
clusters:
- name: cluster
  cluster:
    server: https://api.example.com:6443
contexts:
- name: context
  context:
    cluster: cluster
    user: user
current-context: context
users:
- name: user
  user: {}
`

	newPublicAWSHC := func() *hyperv1.HostedCluster {
		return &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster-name", Namespace: "test"},
			Spec: hyperv1.HostedClusterSpec{
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.AWSPlatform,
					AWS:  &hyperv1.AWSPlatformSpec{EndpointAccess: hyperv1.Public},
				},
			},
		}
	}

	newAROHCPCluster := func() *hyperv1.HostedCluster {
		return &hyperv1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster-name", Namespace: "test"},
			Spec: hyperv1.HostedClusterSpec{
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.AzurePlatform,
					Azure: &hyperv1.AzurePlatformSpec{
						AzureAuthenticationConfig: hyperv1.AzureAuthenticationConfiguration{
							AzureAuthenticationConfigType: hyperv1.AzureAuthenticationTypeManagedIdentities,
						},
					},
				},
			},
		}
	}

	withKubeconfigStatus := func(hc *hyperv1.HostedCluster) *hyperv1.HostedCluster {
		hc.Status.KubeConfig = &corev1.LocalObjectReference{Name: "admin-kubeconfig"}
		return hc
	}

	kubeconfigSecret := func(data []byte) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "admin-kubeconfig", Namespace: "test"},
			Data:       map[string][]byte{"kubeconfig": data},
		}
	}

	tests := []struct {
		name                  string
		hcluster              *hyperv1.HostedCluster
		objects               []crclient.Object
		failKubeconfigGet     bool
		sharedIngressEndpoint hyperv1.APIEndpoint
		expectedConfig        string
		expectedErr           string
	}{
		{
			name: "private cluster omits the server component",
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster-name", Namespace: "test"},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS:  &hyperv1.AWSPlatformSpec{EndpointAccess: hyperv1.Private},
					},
				},
			},
			expectedConfig: "private=true",
		},
		{
			name: "public cluster with advertise address and port resolves the kubeconfig server",
			hcluster: func() *hyperv1.HostedCluster {
				hc := withKubeconfigStatus(newPublicAWSHC())
				hc.Spec.Networking.APIServer = &hyperv1.APIServerNetworking{
					AdvertiseAddress: ptr.To("192.168.1.10"),
					Port:             ptr.To[int32](6444),
				}
				return hc
			}(),
			objects:        []crclient.Object{kubeconfigSecret([]byte(testKubeconfig))},
			expectedConfig: "private=false,addr=192.168.1.10,port=6444,server=https://api.example.com:6443",
		},
		{
			name:           "public cluster resolves the kubeconfig server URL",
			hcluster:       withKubeconfigStatus(newPublicAWSHC()),
			objects:        []crclient.Object{kubeconfigSecret([]byte(testKubeconfig))},
			expectedConfig: "private=false,server=https://api.example.com:6443",
		},
		{
			name:        "public cluster without kubeconfig status fails",
			hcluster:    newPublicAWSHC(),
			expectedErr: "waiting on hcluster.Status.KubeConfig to be set",
		},
		{
			name:        "public cluster with missing kubeconfig secret fails",
			hcluster:    withKubeconfigStatus(newPublicAWSHC()),
			expectedErr: "failed to get kubeconfig",
		},
		{
			name:        "public cluster with unparsable kubeconfig fails",
			hcluster:    withKubeconfigStatus(newPublicAWSHC()),
			objects:     []crclient.Object{kubeconfigSecret([]byte("not-a-kubeconfig"))},
			expectedErr: "failed to parse kubeconfig",
		},
		{
			// Regression test for the rollout-hash flap: a transient lookup
			// failure must fail the call instead of silently dropping the
			// server component and changing the hash.
			name:              "public cluster with transient kubeconfig lookup failure fails instead of changing the hash",
			hcluster:          withKubeconfigStatus(newPublicAWSHC()),
			objects:           []crclient.Object{kubeconfigSecret([]byte(testKubeconfig))},
			failKubeconfigGet: true,
			expectedErr:       "failed to get kubeconfig",
		},
		{
			name:                  "shared ingress cluster uses the shared ingress worker API endpoint",
			hcluster:              newAROHCPCluster(),
			sharedIngressEndpoint: hyperv1.APIEndpoint{Host: "10.0.0.1", Port: 6443},
			expectedConfig:        "private=false,server=10.0.0.1:6443",
		},
		{
			name:        "shared ingress cluster without a shared ingress worker API endpoint fails",
			hcluster:    newAROHCPCluster(),
			expectedErr: "missing shared ingress worker API endpoint",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			builder := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(tc.objects...)
			if tc.failKubeconfigGet {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					Get: func(_ context.Context, _ crclient.WithWatch, _ crclient.ObjectKey, obj crclient.Object, _ ...crclient.GetOption) error {
						if _, ok := obj.(*corev1.Secret); ok {
							return apierrors.NewServiceUnavailable("api server unavailable")
						}
						return apierrors.NewNotFound(corev1.Resource("secrets"), "unreachable")
					},
				})
			}
			client := builder.Build()

			config, err := endpointConfigString(t.Context(), client, tc.hcluster, tc.sharedIngressEndpoint)
			if tc.expectedErr != "" {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring(tc.expectedErr))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(config).To(Equal(tc.expectedConfig))
		})
	}
}
