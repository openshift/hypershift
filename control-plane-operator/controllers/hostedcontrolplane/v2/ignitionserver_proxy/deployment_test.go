package ignitionserverproxy

import (
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	assets "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/podspec"

	configv1 "github.com/openshift/api/config/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestAdaptDeployment(t *testing.T) {
	testCases := []struct {
		name                          string
		additionalTrustBundle         *corev1.LocalObjectReference
		adapt                         func(component.WorkloadContext, *appsv1.Deployment) error
		hcpAnnotations                map[string]string
		expectTrustBundleVolume       bool
		expectTrustBundleMount        bool
		expectedVolumeName            string
		expectedConfigMapName         string
		expectHostedClusterAnnotation bool
	}{
		{
			name:                    "When no additional trust bundle is set, it should not add trust bundle volume",
			adapt:                   adaptDeployment,
			additionalTrustBundle:   nil,
			expectTrustBundleVolume: false,
			expectTrustBundleMount:  false,
		},
		{
			name:  "When additional trust bundle is set, it should add trust bundle volume and mount",
			adapt: adaptDeployment,
			additionalTrustBundle: &corev1.LocalObjectReference{
				Name: "custom-ca-bundle",
			},
			expectTrustBundleVolume: true,
			expectTrustBundleMount:  true,
			expectedVolumeName:      "trusted-ca",
			expectedConfigMapName:   "custom-ca-bundle",
		},
		{
			name:           "When the legacy instance adapts the proxy, it should not stamp the HostedCluster annotation",
			adapt:          adaptDeployment,
			hcpAnnotations: map[string]string{k8sutil.HostedClusterAnnotation: "clusters/test-hc"},
		},
		{
			name:                          "When the HyperShift Operator's instance adapts the proxy, it should stamp the HostedCluster annotation",
			adapt:                         adaptDeploymentWithHostedClusterWatch,
			hcpAnnotations:                map[string]string{k8sutil.HostedClusterAnnotation: "clusters/test-hc"},
			expectHostedClusterAnnotation: true,
		},
		{
			name:  "When the HostedControlPlane has no HostedCluster link, it should not stamp the HostedCluster annotation",
			adapt: adaptDeploymentWithHostedClusterWatch,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-hcp",
					Namespace:   "test-namespace",
					Annotations: tc.hcpAnnotations,
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					AdditionalTrustBundle: tc.additionalTrustBundle,
				},
			}

			cpContext := component.WorkloadContext{
				HCP: hcp,
			}

			deployment, err := assets.LoadDeploymentManifest(ComponentName)
			g.Expect(err).ToNot(HaveOccurred())

			err = tc.adapt(cpContext, deployment)
			g.Expect(err).ToNot(HaveOccurred())

			// Verify trust bundle volume configuration
			if tc.expectTrustBundleVolume {
				volume := podspec.FindVolume(tc.expectedVolumeName, deployment.Spec.Template.Spec.Volumes)
				g.Expect(volume).ToNot(BeNil(), "trust bundle volume should exist")
				g.Expect(volume.ConfigMap).ToNot(BeNil(), "volume should use ConfigMap source")
				g.Expect(volume.ConfigMap.Name).To(Equal(tc.expectedConfigMapName))
				g.Expect(volume.ConfigMap.Items).To(HaveLen(1))
				g.Expect(volume.ConfigMap.Items[0].Key).To(Equal("ca-bundle.crt"))
				g.Expect(volume.ConfigMap.Items[0].Path).To(Equal("user-ca-bundle.pem"))
			} else {
				// Verify trust bundle volume is NOT present when not configured
				g.Expect(podspec.FindVolume("trusted-ca", deployment.Spec.Template.Spec.Volumes)).To(BeNil(), "trust bundle volume should not exist")
			}

			// Verify trust bundle mount on first container (DeploymentAddTrustBundleVolume adds to first container)
			if tc.expectTrustBundleMount {
				g.Expect(deployment.Spec.Template.Spec.Containers).ToNot(BeEmpty(), "deployment should have containers")

				firstContainer := &deployment.Spec.Template.Spec.Containers[0]
				mount := podspec.FindVolumeMount(tc.expectedVolumeName, firstContainer.VolumeMounts)
				g.Expect(mount).ToNot(BeNil(), "trust bundle volume mount should exist on first container")
				g.Expect(mount.MountPath).To(Equal("/etc/pki/tls/certs"))
				g.Expect(mount.ReadOnly).To(BeTrue())
			} else {
				// Verify trust bundle mount is NOT present
				if len(deployment.Spec.Template.Spec.Containers) > 0 {
					firstContainer := &deployment.Spec.Template.Spec.Containers[0]
					g.Expect(podspec.FindVolumeMount("trusted-ca", firstContainer.VolumeMounts)).To(BeNil(), "trust bundle volume mount should not exist")
				}
			}

			// Verify HostedCluster annotation scoping: only the HyperShift Operator's instance stamps it.
			if tc.expectHostedClusterAnnotation {
				g.Expect(deployment.Annotations).To(HaveKeyWithValue(k8sutil.HostedClusterAnnotation, "clusters/test-hc"))
			} else {
				g.Expect(deployment.Annotations).ToNot(HaveKey(k8sutil.HostedClusterAnnotation))
			}
		})
	}
}

func TestAdaptDeploymentWithProxyEnvVars(t *testing.T) {
	g := NewWithT(t)

	// Set proxy environment variables for this test
	t.Setenv("HTTP_PROXY", "http://proxy.example.com:8080")
	t.Setenv("HTTPS_PROXY", "https://proxy.example.com:8443")
	t.Setenv("NO_PROXY", "localhost,127.0.0.1")

	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-hcp",
			Namespace: "test-namespace",
		},
		Spec: hyperv1.HostedControlPlaneSpec{},
	}

	cpContext := component.WorkloadContext{
		HCP: hcp,
	}

	deployment, err := assets.LoadDeploymentManifest(ComponentName)
	g.Expect(err).ToNot(HaveOccurred())

	err = adaptDeployment(cpContext, deployment)
	g.Expect(err).ToNot(HaveOccurred())

	// Find haproxy container
	haproxyContainer := podspec.FindContainer("haproxy", deployment.Spec.Template.Spec.Containers)
	g.Expect(haproxyContainer).ToNot(BeNil(), "haproxy container should exist")

	// Verify proxy env vars are set
	httpProxy := podspec.FindEnvVar("HTTP_PROXY", haproxyContainer.Env)
	g.Expect(httpProxy).ToNot(BeNil())
	g.Expect(httpProxy.Value).To(Equal("http://proxy.example.com:8080"))

	httpsProxy := podspec.FindEnvVar("HTTPS_PROXY", haproxyContainer.Env)
	g.Expect(httpsProxy).ToNot(BeNil())
	g.Expect(httpsProxy.Value).To(Equal("https://proxy.example.com:8443"))

	noProxy := podspec.FindEnvVar("NO_PROXY", haproxyContainer.Env)
	g.Expect(noProxy).ToNot(BeNil())
	g.Expect(noProxy.Value).To(ContainSubstring("localhost"))
	g.Expect(noProxy.Value).To(ContainSubstring("kube-apiserver"))
}

func TestAdaptHAProxyConfig(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                 string
		tlsProfile           *configv1.TLSSecurityProfile
		expectedMinTLSVer    string
		expectedCiphers      string
		expectCiphersPresent bool
		// expectedCipherSuites is the TLS 1.3 "ciphersuites" value; empty means
		// ciphersuites must not be set.
		expectedCipherSuites string
	}{
		{
			name:                 "When TLS profile is nil, it should default to Intermediate with TLSv1.2",
			expectedMinTLSVer:    "TLSv1.2",
			expectedCiphers:      "ECDHE-ECDSA-AES128-GCM-SHA256:ECDHE-RSA-AES128-GCM-SHA256:ECDHE-ECDSA-AES256-GCM-SHA384:ECDHE-RSA-AES256-GCM-SHA384:ECDHE-ECDSA-CHACHA20-POLY1305:ECDHE-RSA-CHACHA20-POLY1305",
			expectCiphersPresent: true,
			expectedCipherSuites: "TLS_AES_128_GCM_SHA256:TLS_AES_256_GCM_SHA384:TLS_CHACHA20_POLY1305_SHA256",
		},
		{
			name: "When using Modern profile, it should set TLS 1.3 with only the profile's TLS 1.3 ciphersuites",
			tlsProfile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileModernType,
			},
			expectedMinTLSVer:    "TLSv1.3",
			expectedCipherSuites: "TLS_AES_128_GCM_SHA256:TLS_AES_256_GCM_SHA384:TLS_CHACHA20_POLY1305_SHA256",
		},
		{
			name: "When using Intermediate profile, it should set TLS 1.2 with intermediate ciphers and TLS 1.3 ciphersuites",
			tlsProfile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileIntermediateType,
			},
			expectedMinTLSVer:    "TLSv1.2",
			expectedCiphers:      "ECDHE-ECDSA-AES128-GCM-SHA256:ECDHE-RSA-AES128-GCM-SHA256:ECDHE-ECDSA-AES256-GCM-SHA384:ECDHE-RSA-AES256-GCM-SHA384:ECDHE-ECDSA-CHACHA20-POLY1305:ECDHE-RSA-CHACHA20-POLY1305",
			expectCiphersPresent: true,
			expectedCipherSuites: "TLS_AES_128_GCM_SHA256:TLS_AES_256_GCM_SHA384:TLS_CHACHA20_POLY1305_SHA256",
		},
		{
			name: "When using Old profile, it should set TLS 1.0 with old ciphers and TLS 1.3 ciphersuites",
			tlsProfile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileOldType,
			},
			expectedMinTLSVer:    "TLSv1.0",
			expectedCiphers:      "ECDHE-ECDSA-AES128-GCM-SHA256:ECDHE-RSA-AES128-GCM-SHA256:ECDHE-ECDSA-AES256-GCM-SHA384:ECDHE-RSA-AES256-GCM-SHA384:ECDHE-ECDSA-CHACHA20-POLY1305:ECDHE-RSA-CHACHA20-POLY1305:ECDHE-ECDSA-AES128-SHA256:ECDHE-RSA-AES128-SHA256:ECDHE-ECDSA-AES128-SHA:ECDHE-RSA-AES128-SHA:ECDHE-ECDSA-AES256-SHA:ECDHE-RSA-AES256-SHA:AES128-GCM-SHA256:AES256-GCM-SHA384:AES128-SHA256:AES128-SHA:AES256-SHA:DES-CBC3-SHA",
			expectCiphersPresent: true,
			expectedCipherSuites: "TLS_AES_128_GCM_SHA256:TLS_AES_256_GCM_SHA384:TLS_CHACHA20_POLY1305_SHA256",
		},
		{
			name: "When using Custom profile, it should set custom TLS version and ciphers",
			tlsProfile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{
					TLSProfileSpec: configv1.TLSProfileSpec{
						MinTLSVersion: configv1.VersionTLS12,
						Ciphers: []string{
							"ECDHE-RSA-AES128-GCM-SHA256",
							"ECDHE-RSA-AES256-GCM-SHA384",
						},
					},
				},
			},
			expectedMinTLSVer:    "TLSv1.2",
			expectedCiphers:      "ECDHE-RSA-AES128-GCM-SHA256:ECDHE-RSA-AES256-GCM-SHA384",
			expectCiphersPresent: true,
		},
		{
			name: "When Custom profile contains TLS 1.3 ciphers, it should move them to ciphersuites",
			tlsProfile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{
					TLSProfileSpec: configv1.TLSProfileSpec{
						MinTLSVersion: configv1.VersionTLS12,
						Ciphers: []string{
							"TLS_AES_128_GCM_SHA256",
							"ECDHE-RSA-AES128-GCM-SHA256",
							"TLS_CHACHA20_POLY1305_SHA256",
							"ECDHE-RSA-AES256-GCM-SHA384",
						},
					},
				},
			},
			expectedMinTLSVer:    "TLSv1.2",
			expectedCiphers:      "ECDHE-RSA-AES128-GCM-SHA256:ECDHE-RSA-AES256-GCM-SHA384",
			expectCiphersPresent: true,
			expectedCipherSuites: "TLS_AES_128_GCM_SHA256:TLS_CHACHA20_POLY1305_SHA256",
		},
		{
			name: "When Custom profile contains only TLS 1.3 ciphers, it should set only ciphersuites",
			tlsProfile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{
					TLSProfileSpec: configv1.TLSProfileSpec{
						MinTLSVersion: configv1.VersionTLS13,
						Ciphers: []string{
							"TLS_AES_128_GCM_SHA256",
							"TLS_AES_256_GCM_SHA384",
							"TLS_CHACHA20_POLY1305_SHA256",
						},
					},
				},
			},
			expectedMinTLSVer:    "TLSv1.3",
			expectedCipherSuites: "TLS_AES_128_GCM_SHA256:TLS_AES_256_GCM_SHA384:TLS_CHACHA20_POLY1305_SHA256",
		},
		{
			name: "When Custom profile contains unsupported TLS 1.3 ciphersuites, it should drop them",
			tlsProfile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{
					TLSProfileSpec: configv1.TLSProfileSpec{
						MinTLSVersion: configv1.VersionTLS13,
						Ciphers: []string{
							"TLS_AES_128_CCM_SHA256",
							"TLS_AES_256_GCM_SHA384",
							"TLS_UNKNOWN_SUITE",
						},
					},
				},
			},
			expectedMinTLSVer:    "TLSv1.3",
			expectedCipherSuites: "TLS_AES_256_GCM_SHA384",
		},
		{
			name: "When Custom profile contains unknown ciphers, it should filter them out",
			tlsProfile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{
					TLSProfileSpec: configv1.TLSProfileSpec{
						MinTLSVersion: configv1.VersionTLS12,
						Ciphers: []string{
							"ECDHE-RSA-AES128-GCM-SHA256",
							"UNKNOWN-CIPHER-NAME",
							"",
							"ECDHE-RSA-AES256-GCM-SHA384",
						},
					},
				},
			},
			expectedMinTLSVer:    "TLSv1.2",
			expectedCiphers:      "ECDHE-RSA-AES128-GCM-SHA256:ECDHE-RSA-AES256-GCM-SHA384",
			expectCiphersPresent: true,
		},
		{
			name: "When Custom profile contains Go-unsupported ciphers, it should filter them out",
			tlsProfile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{
					TLSProfileSpec: configv1.TLSProfileSpec{
						MinTLSVersion: configv1.VersionTLS12,
						Ciphers: []string{
							"ECDHE-RSA-AES128-GCM-SHA256",
							"ECDHE-ECDSA-AES256-SHA384",
							"AES256-SHA256",
							"ECDHE-RSA-AES256-GCM-SHA384",
						},
					},
				},
			},
			expectedMinTLSVer:    "TLSv1.2",
			expectedCiphers:      "ECDHE-RSA-AES128-GCM-SHA256:ECDHE-RSA-AES256-GCM-SHA384",
			expectCiphersPresent: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.HostedControlPlaneSpec{},
			}

			if tc.tlsProfile != nil {
				hcp.Spec.Configuration = &hyperv1.ClusterConfiguration{
					APIServer: &configv1.APIServerSpec{
						TLSSecurityProfile: tc.tlsProfile,
					},
				}
			}

			cpContext := component.WorkloadContext{
				HCP: hcp,
			}

			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "haproxy-config",
					Namespace: "test-namespace",
				},
			}

			err := adaptHAProxyConfig(cpContext, cm)
			g.Expect(err).ToNot(HaveOccurred())

			g.Expect(cm.Data).ToNot(BeNil())
			g.Expect(cm.Data["haproxy.conf"]).ToNot(BeEmpty())

			config := cm.Data["haproxy.conf"]

			g.Expect(config).To(ContainSubstring("ssl-min-ver " + tc.expectedMinTLSVer))
			tlsVersionCount := strings.Count(config, "ssl-min-ver "+tc.expectedMinTLSVer)
			g.Expect(tlsVersionCount).To(Equal(2), "ssl-min-ver should appear twice (bind and server)")
			totalSSLMinVerCount := strings.Count(config, "ssl-min-ver ")
			g.Expect(totalSSLMinVerCount).To(Equal(2), "ssl-min-ver should only appear exactly twice total")

			if tc.expectCiphersPresent {
				g.Expect(config).To(ContainSubstring("ciphers " + tc.expectedCiphers))
				cipherCount := strings.Count(config, "ciphers "+tc.expectedCiphers)
				g.Expect(cipherCount).To(Equal(2), "ciphers should appear twice (bind and server)")
				totalCiphersCount := strings.Count(config, "ciphers ")
				g.Expect(totalCiphersCount).To(Equal(2), "ciphers should only appear exactly twice total")
			} else {
				g.Expect(config).ToNot(ContainSubstring("ciphers "))
			}

			if tc.expectedCipherSuites != "" {
				cipherSuitesCount := strings.Count(config, "ciphersuites "+tc.expectedCipherSuites+" ")
				g.Expect(cipherSuitesCount).To(Equal(2), "ciphersuites should appear twice (bind and server)")
				totalCipherSuitesCount := strings.Count(config, "ciphersuites ")
				g.Expect(totalCipherSuitesCount).To(Equal(2), "ciphersuites should only appear exactly twice total")
			} else {
				g.Expect(config).ToNot(ContainSubstring("ciphersuites "))
			}
		})
	}
}

func TestAdaptHAProxyConfigErrors(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name              string
		tlsProfile        *configv1.TLSSecurityProfile
		expectedErrSubstr string
	}{
		{
			name: "When Custom profile has nil Custom field, it should return error",
			tlsProfile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
			},
			expectedErrSubstr: "Custom but Custom field is nil",
		},
		{
			name: "When profile type is unknown, it should return error",
			tlsProfile: &configv1.TLSSecurityProfile{
				Type: "UnknownProfileType",
			},
			expectedErrSubstr: "unknown TLS profile type",
		},
		{
			name: "When profile type is empty, it should return error",
			tlsProfile: &configv1.TLSSecurityProfile{
				Type: "",
			},
			expectedErrSubstr: "unknown TLS profile type",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hcp",
					Namespace: "test-namespace",
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						APIServer: &configv1.APIServerSpec{
							TLSSecurityProfile: tc.tlsProfile,
						},
					},
				},
			}

			cpContext := component.WorkloadContext{
				HCP: hcp,
			}

			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "haproxy-config",
					Namespace: "test-namespace",
				},
			}

			err := adaptHAProxyConfig(cpContext, cm)
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring(tc.expectedErrSubstr))
		})
	}
}
