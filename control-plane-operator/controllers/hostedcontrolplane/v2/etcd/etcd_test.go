package etcd

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/api/util/ipnet"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	hcpconfig "github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/testutil"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/api/features"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"go.etcd.io/etcd/client/pkg/v3/tlsutil"
)

func TestBuildEtcdInitContainer(t *testing.T) {
	t.Parallel()

	const (
		testNamespace      = "test-hcp-namespace"
		testInitialCluster = "etcd-0=https://etcd-0.etcd-discovery.test-hcp-namespace.svc:2380,etcd-1=https://etcd-1.etcd-discovery.test-hcp-namespace.svc:2380,etcd-2=https://etcd-2.etcd-discovery.test-hcp-namespace.svc:2380"
	)

	testCases := []struct {
		name              string
		restoreUrl        string
		trustUserCABundle bool
		validate          func(g Gomega, c corev1.Container)
	}{
		{
			name:       "When restoreUrl is provided, it should set RESTORE_URL_ETCD env var to that URL",
			restoreUrl: "https://etcd-backup-bucket.s3.us-east-1.amazonaws.com/backups/etcd-snapshot-2024-01-15.db",
			validate: func(g Gomega, c corev1.Container) {
				g.Expect(c.Env).To(ContainElement(corev1.EnvVar{
					Name:  "RESTORE_URL_ETCD",
					Value: "https://etcd-backup-bucket.s3.us-east-1.amazonaws.com/backups/etcd-snapshot-2024-01-15.db",
				}))
			},
		},
		{
			name:       "When called, it should set HOSTNAME from pod metadata.name via downward API",
			restoreUrl: "",
			validate: func(g Gomega, c corev1.Container) {
				g.Expect(c.Env).To(ContainElement(corev1.EnvVar{
					Name: "HOSTNAME",
					ValueFrom: &corev1.EnvVarSource{
						FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
					},
				}))
			},
		},
		{
			name:       "When called, it should set HCP_NAMESPACE env var",
			restoreUrl: "",
			validate: func(g Gomega, c corev1.Container) {
				g.Expect(c.Env).To(ContainElement(corev1.EnvVar{
					Name:  "HCP_NAMESPACE",
					Value: testNamespace,
				}))
			},
		},
		{
			name:       "When called, it should set ETCD_INITIAL_CLUSTER env var",
			restoreUrl: "",
			validate: func(g Gomega, c corev1.Container) {
				g.Expect(c.Env).To(ContainElement(corev1.EnvVar{
					Name:  "ETCD_INITIAL_CLUSTER",
					Value: testInitialCluster,
				}))
			},
		},
		{
			name:       "When called, it should set the container name to etcd-init",
			restoreUrl: "",
			validate: func(g Gomega, c corev1.Container) {
				g.Expect(c.Name).To(Equal("etcd-init"))
			},
		},
		{
			name:       "When called, it should set image to etcd",
			restoreUrl: "",
			validate: func(g Gomega, c corev1.Container) {
				g.Expect(c.Image).To(Equal("etcd"))
			},
		},
		{
			name:       "When called, it should set ImagePullPolicy to PullIfNotPresent",
			restoreUrl: "",
			validate: func(g Gomega, c corev1.Container) {
				g.Expect(c.ImagePullPolicy).To(Equal(corev1.PullIfNotPresent))
			},
		},
		{
			name:       "When called, it should mount /var/lib volume named data",
			restoreUrl: "",
			validate: func(g Gomega, c corev1.Container) {
				g.Expect(c.VolumeMounts).To(ContainElement(corev1.VolumeMount{
					Name:      "data",
					MountPath: "/var/lib",
				}))
			},
		},
		{
			name:              "When the user CA bundle is not trusted, it should only mount the data volume and not set the trusted CA file env var",
			restoreUrl:        "https://etcd-backup-bucket.s3.us-east-1.amazonaws.com/backups/etcd-snapshot-2024-01-15.db",
			trustUserCABundle: false,
			validate: func(g Gomega, c corev1.Container) {
				g.Expect(c.VolumeMounts).To(Equal([]corev1.VolumeMount{{Name: "data", MountPath: "/var/lib"}}))
				g.Expect(podspec.FindEnvVar(etcdInitTrustedCAFileEnvVar, c.Env)).To(BeNil())
			},
		},
		{
			name:              "When the user CA bundle is trusted, it should mount it read-only at a dedicated path and point the trusted CA file env var at it",
			restoreUrl:        "https://etcd-backup-bucket.s3.us-east-1.amazonaws.com/backups/etcd-snapshot-2024-01-15.db",
			trustUserCABundle: true,
			validate: func(g Gomega, c corev1.Container) {
				g.Expect(c.VolumeMounts).To(Equal([]corev1.VolumeMount{
					{Name: "data", MountPath: "/var/lib"},
					{Name: "etcd-init-trusted-ca", MountPath: "/etc/etcd-init/trusted-ca", ReadOnly: true},
				}))
				g.Expect(c.Env).To(ContainElement(corev1.EnvVar{
					Name:  "ETCD_INIT_TRUSTED_CA_FILE",
					Value: "/etc/etcd-init/trusted-ca/ca-bundle.crt",
				}))
				for _, trustStore := range []string{"/etc/pki/tls/certs", "/etc/pki/ca-trust"} {
					overlaps := strings.HasPrefix(etcdInitTrustedCAMountPath+"/", trustStore+"/") ||
						strings.HasPrefix(trustStore+"/", etcdInitTrustedCAMountPath+"/")
					g.Expect(overlaps).To(BeFalse(), "the trusted CA mount must not shadow the image trust store %s", trustStore)
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			c := buildEtcdInitContainer(tc.restoreUrl, testNamespace, testInitialCluster, tc.trustUserCABundle)
			tc.validate(g, c)
		})
	}
}

func TestUserCABundleConfigured(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		spec     hyperv1.HostedControlPlaneSpec
		expected bool
	}{
		{
			name:     "When neither trust source is set and configuration is nil, it should return false",
			spec:     hyperv1.HostedControlPlaneSpec{},
			expected: false,
		},
		{
			name:     "When configuration has no proxy, it should return false",
			spec:     hyperv1.HostedControlPlaneSpec{Configuration: &hyperv1.ClusterConfiguration{}},
			expected: false,
		},
		{
			name: "When the proxy has no trusted CA, it should return false",
			spec: hyperv1.HostedControlPlaneSpec{Configuration: &hyperv1.ClusterConfiguration{
				Proxy: &configv1.ProxySpec{HTTPSProxy: "http://proxy.example.com:3128"},
			}},
			expected: false,
		},
		{
			name:     "When only additionalTrustBundle is set, it should return true",
			spec:     hyperv1.HostedControlPlaneSpec{AdditionalTrustBundle: &corev1.LocalObjectReference{Name: "user-ca-bundle"}},
			expected: true,
		},
		{
			name: "When only the proxy trusted CA is set, it should return true",
			spec: hyperv1.HostedControlPlaneSpec{Configuration: &hyperv1.ClusterConfiguration{
				Proxy: &configv1.ProxySpec{TrustedCA: configv1.ConfigMapNameReference{Name: "proxy-ca"}},
			}},
			expected: true,
		},
		{
			name: "When both trust sources are set, it should return true",
			spec: hyperv1.HostedControlPlaneSpec{
				AdditionalTrustBundle: &corev1.LocalObjectReference{Name: "user-ca-bundle"},
				Configuration: &hyperv1.ClusterConfiguration{
					Proxy: &configv1.ProxySpec{TrustedCA: configv1.ConfigMapNameReference{Name: "proxy-ca"}},
				},
			},
			expected: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			g.Expect(userCABundleConfigured(&hyperv1.HostedControlPlane{Spec: tc.spec})).To(Equal(tc.expected))
		})
	}
}

func TestBuildEtcdDefragControllerContainer(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		namespace string
		validate  func(g Gomega, c corev1.Container)
	}{
		{
			name:      "When called with a namespace, it should pass the namespace as an arg",
			namespace: "test-namespace",
			validate: func(g Gomega, c corev1.Container) {
				g.Expect(c.Args).To(Equal([]string{
					"etcd-defrag-controller",
					"--namespace",
					"test-namespace",
				}))
			},
		},
		{
			name:      "When called, it should set container name to etcd-defrag",
			namespace: "any-namespace",
			validate: func(g Gomega, c corev1.Container) {
				g.Expect(c.Name).To(Equal("etcd-defrag"))
			},
		},
		{
			name:      "When called, it should mount client-tls and etcd-ca volumes",
			namespace: "any-namespace",
			validate: func(g Gomega, c corev1.Container) {
				g.Expect(c.VolumeMounts).To(ConsistOf(
					corev1.VolumeMount{
						Name:      "client-tls",
						MountPath: "/etc/etcd/tls/client",
					},
					corev1.VolumeMount{
						Name:      "etcd-ca",
						MountPath: "/etc/etcd/tls/etcd-ca",
					},
				))
			},
		},
		{
			name:      "When called, it should set resource requests for CPU and memory",
			namespace: "any-namespace",
			validate: func(g Gomega, c corev1.Container) {
				g.Expect(c.Resources.Requests).To(HaveKeyWithValue(corev1.ResourceCPU, resource.MustParse("10m")))
				g.Expect(c.Resources.Requests).To(HaveKeyWithValue(corev1.ResourceMemory, resource.MustParse("50Mi")))
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			c := buildEtcdDefragControllerContainer(tc.namespace)
			tc.validate(g, c)
		})
	}
}

func TestAdaptStatefulSetEtcdLogLevel(t *testing.T) {
	t.Parallel()

	logLevel := func(l hyperv1.LogLevel) hyperv1.EtcdOperatorSpec {
		return hyperv1.EtcdOperatorSpec{
			ComponentLogLevelSpec: hyperv1.ComponentLogLevelSpec{LogLevel: l},
		}
	}

	findEnvVar := func(envs []corev1.EnvVar, name string) *corev1.EnvVar {
		for i := range envs {
			if envs[i].Name == name {
				return &envs[i]
			}
		}
		return nil
	}

	testCases := []struct {
		name          string
		hcp           *hyperv1.HostedControlPlane
		expectedValue string
	}{
		{
			name: "When LogLevel is nil it should default ETCD_LOG_LEVEL to info",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{ManagementType: hyperv1.Managed},
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.0.0.0/8")}},
					},
				},
			},
			expectedValue: "info",
		},
		{
			name: "When operatorConfiguration exists but Etcd is zero value it should default ETCD_LOG_LEVEL to info",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					OperatorConfiguration: &hyperv1.OperatorConfiguration{},
					Etcd:                  hyperv1.EtcdSpec{ManagementType: hyperv1.Managed},
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.0.0.0/8")}},
					},
				},
			},
			expectedValue: "info",
		},
		{
			name: "When LogLevel is Normal it should set ETCD_LOG_LEVEL to info",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					OperatorConfiguration: &hyperv1.OperatorConfiguration{
						Etcd: logLevel(hyperv1.Normal),
					},
					Etcd: hyperv1.EtcdSpec{ManagementType: hyperv1.Managed},
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.0.0.0/8")}},
					},
				},
			},
			expectedValue: "info",
		},
		{
			name: "When LogLevel is Debug it should set ETCD_LOG_LEVEL to debug",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					OperatorConfiguration: &hyperv1.OperatorConfiguration{
						Etcd: logLevel(hyperv1.Debug),
					},
					Etcd: hyperv1.EtcdSpec{ManagementType: hyperv1.Managed},
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: []hyperv1.ClusterNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.0.0.0/8")}},
					},
				},
			},
			expectedValue: "debug",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			sts := &appsv1.StatefulSet{
				Spec: appsv1.StatefulSetSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{Name: ComponentName},
							},
						},
					},
					VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{}},
				},
			}

			featureGateConfigMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      hcpconfig.FeatureGateConfigMapName,
					Namespace: tc.hcp.Namespace,
				},
				Data: map[string]string{hcpconfig.FeatureGateConfigKey: "{}"},
			}

			cpContext := component.WorkloadContext{
				Context:              t.Context(),
				Client:               fake.NewClientBuilder().WithObjects(featureGateConfigMap).Build(),
				ReleaseImageProvider: testutil.FakeImageProvider(),
				HCP:                  tc.hcp,
			}

			err := adaptStatefulSet(cpContext, sts)
			g.Expect(err).ToNot(HaveOccurred())

			var etcdContainer *corev1.Container
			for i := range sts.Spec.Template.Spec.Containers {
				if sts.Spec.Template.Spec.Containers[i].Name == ComponentName {
					etcdContainer = &sts.Spec.Template.Spec.Containers[i]
					break
				}
			}
			g.Expect(etcdContainer).NotTo(BeNil())

			envVar := findEnvVar(etcdContainer.Env, "ETCD_LOG_LEVEL")
			g.Expect(envVar).NotTo(BeNil(), "expected ETCD_LOG_LEVEL env var to be set")
			g.Expect(envVar.Value).To(Equal(tc.expectedValue))
		})
	}
}

func TestIsManagedETCD(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name           string
		managementType hyperv1.EtcdManagementType
		expected       bool
	}{
		{
			name:           "When etcd management type is Managed, it should return true",
			managementType: hyperv1.Managed,
			expected:       true,
		},
		{
			name:           "When etcd management type is Unmanaged, it should return false",
			managementType: hyperv1.Unmanaged,
			expected:       false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			cpContext := component.WorkloadContext{
				HCP: &hyperv1.HostedControlPlane{
					Spec: hyperv1.HostedControlPlaneSpec{
						Etcd: hyperv1.EtcdSpec{
							ManagementType: tc.managementType,
						},
					},
				},
			}

			result, err := isManagedETCD(cpContext)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(result).To(Equal(tc.expected))
		})
	}
}

func TestDefragControllerPredicate(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name               string
		availabilityPolicy hyperv1.AvailabilityPolicy
		expected           bool
	}{
		{
			name:               "When availability policy is HighlyAvailable, it should return true",
			availabilityPolicy: hyperv1.HighlyAvailable,
			expected:           true,
		},
		{
			name:               "When availability policy is SingleReplica, it should return false",
			availabilityPolicy: hyperv1.SingleReplica,
			expected:           false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			cpContext := component.WorkloadContext{
				HCP: &hyperv1.HostedControlPlane{
					Spec: hyperv1.HostedControlPlaneSpec{
						ControllerAvailabilityPolicy: tc.availabilityPolicy,
					},
				},
			}

			result := defragControllerPredicate(cpContext)
			g.Expect(result).To(Equal(tc.expected))
		})
	}
}

func TestMinTLSVersion(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name              string
		profile           *configv1.TLSSecurityProfile
		expected          tlsutil.TLSVersion
		expectError       bool
		expectedErrSubstr string
	}{
		{
			name:     "When TLS profile is nil, it should return TLS 1.2",
			profile:  nil,
			expected: tlsutil.TLSVersion12,
		},
		{
			name: "When TLS profile is Modern, it should return TLS 1.3",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileModernType,
			},
			expected: tlsutil.TLSVersion13,
		},
		{
			name: "When TLS profile is Intermediate, it should return TLS 1.2",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileIntermediateType,
			},
			expected: tlsutil.TLSVersion12,
		},
		{
			name: "When TLS profile is Old, it should return TLS 1.2",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileOldType,
			},
			expected: tlsutil.TLSVersion12,
		},
		{
			name: "When TLS profile is Custom with TLS 1.3, it should return TLS 1.3",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{
					TLSProfileSpec: configv1.TLSProfileSpec{
						MinTLSVersion: configv1.VersionTLS13,
					},
				},
			},
			expected: tlsutil.TLSVersion13,
		},
		{
			name: "When TLS profile is Custom with TLS 1.2, it should return TLS 1.2",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{
					TLSProfileSpec: configv1.TLSProfileSpec{
						MinTLSVersion: configv1.VersionTLS12,
					},
				},
			},
			expected: tlsutil.TLSVersion12,
		},
		{
			name: "When TLS profile is Custom with unknown TLS version, it should return TLS 1.2",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{
					TLSProfileSpec: configv1.TLSProfileSpec{
						MinTLSVersion: "UnknownVersion",
					},
				},
			},
			expected: tlsutil.TLSVersion12,
		},
		{
			name: "When TLS profile is Custom with nil Custom field, it should return error",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
			},
			expectError:       true,
			expectedErrSubstr: "Custom but Custom field is nil",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			result, err := minTLSVersion(tc.profile)
			if tc.expectError {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring(tc.expectedErrSubstr))
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(result).To(Equal(tc.expected))
		})
	}
}

func TestAdaptStatefulSet(t *testing.T) {
	t.Parallel()

	testStatefulSet := &appsv1.StatefulSet{
		Spec: appsv1.StatefulSetSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: ComponentName},
						{Name: "etcd-metrics"},
						{Name: "healthz"},
					},
				},
			},
		},
	}

	// valueForEnv returns the value of a given environment variable,
	// returns an empty string if it is not or if it is set to empty.
	valueForEnv := func(container corev1.Container, name string) string {
		for _, env := range container.Env {
			if env.Name == name {
				return env.Value
			}
		}
		return ""
	}

	// valueForFlag returns the value for a given command line flag.
	// Returns empty if the flag isn't found or if it does not have a
	// value.
	valueForFlag := func(container corev1.Container, name string) string {
		for _, arg := range container.Args {
			if strings.HasPrefix(arg, name) {
				return strings.TrimPrefix(arg, name)
			}
		}
		return ""
	}

	testCases := []struct {
		name                  string
		configuration         *hyperv1.ClusterConfiguration
		expectedTLSMinVersion string
		expectCipherSuites    bool
		expectedCipherSuites  string
	}{
		{
			name:                  "When API server config is nil, it should set TLS 1.2 and cipher suites",
			configuration:         nil,
			expectedTLSMinVersion: "TLS1.2",
			expectCipherSuites:    true,
		},
		{
			name: "When TLS profile is modern, it should set min TLS version without ciphers",
			configuration: &hyperv1.ClusterConfiguration{
				APIServer: &configv1.APIServerSpec{
					TLSSecurityProfile: &configv1.TLSSecurityProfile{Type: configv1.TLSProfileModernType},
				},
			},
			expectedTLSMinVersion: "TLS1.3",
			expectCipherSuites:    false,
		},
		{
			name: "When TLS profile is intermediate, it should set both min TLS version and ciphers",
			configuration: &hyperv1.ClusterConfiguration{
				APIServer: &configv1.APIServerSpec{
					TLSSecurityProfile: &configv1.TLSSecurityProfile{Type: configv1.TLSProfileIntermediateType},
				},
			},
			expectedTLSMinVersion: "TLS1.2",
			expectCipherSuites:    true,
		},
		{
			name: "When TLS profile has custom cipher suites, it should set min TLS version and convert ciphers from OpenSSL to IANA",
			configuration: &hyperv1.ClusterConfiguration{
				APIServer: &configv1.APIServerSpec{
					TLSSecurityProfile: &configv1.TLSSecurityProfile{
						Type: configv1.TLSProfileCustomType,
						Custom: &configv1.CustomTLSProfile{
							TLSProfileSpec: configv1.TLSProfileSpec{
								MinTLSVersion: configv1.VersionTLS12,
								Ciphers: []string{
									"ECDHE-RSA-AES128-GCM-SHA256",
									"ECDHE-ECDSA-AES128-GCM-SHA256",
								},
							},
						},
					},
				},
			},
			expectedTLSMinVersion: "TLS1.2",
			expectCipherSuites:    true,
			expectedCipherSuites:  "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256",
		},
		{
			name: "When TLS profile has unsupported cipher suites, it should set only min TLS version",
			configuration: &hyperv1.ClusterConfiguration{
				APIServer: &configv1.APIServerSpec{
					TLSSecurityProfile: &configv1.TLSSecurityProfile{
						Type: configv1.TLSProfileCustomType,
						Custom: &configv1.CustomTLSProfile{
							TLSProfileSpec: configv1.TLSProfileSpec{
								MinTLSVersion: configv1.VersionTLS12,
								Ciphers: []string{
									"UNSUPPORTED-CIPHER-1",
									"UNSUPPORTED-CIPHER-2",
								},
							},
						},
					},
				},
			},
			expectedTLSMinVersion: "TLS1.2",
			expectCipherSuites:    false,
		},
		{
			name: "When TLS 1.3 is specified with TLS 1.3 cipher suites, it should set min TLS version without cipher suites",
			configuration: &hyperv1.ClusterConfiguration{
				APIServer: &configv1.APIServerSpec{
					TLSSecurityProfile: &configv1.TLSSecurityProfile{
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
				},
			},
			expectedTLSMinVersion: "TLS1.3",
			expectCipherSuites:    false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: tc.configuration,
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: []hyperv1.ClusterNetworkEntry{
							{CIDR: *ipnet.MustParseCIDR("10.128.0.0/14")},
						},
					},
				},
			}

			featureGateConfigMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      hcpconfig.FeatureGateConfigMapName,
					Namespace: hcp.Namespace,
				},
				Data: map[string]string{hcpconfig.FeatureGateConfigKey: "{}"},
			}

			cpContext := component.WorkloadContext{
				Context:              t.Context(),
				Client:               fake.NewClientBuilder().WithObjects(featureGateConfigMap).Build(),
				ReleaseImageProvider: testutil.FakeImageProvider(),
				HCP:                  hcp,
			}

			sts := testStatefulSet.DeepCopy()
			err := adaptStatefulSet(cpContext, sts)
			g.Expect(err).ToNot(HaveOccurred())

			etcdContainer := sts.Spec.Template.Spec.Containers[0]
			metricsContainer := sts.Spec.Template.Spec.Containers[1]
			healthzContainer := sts.Spec.Template.Spec.Containers[2]

			g.Expect(valueForEnv(etcdContainer, "ETCD_TLS_MIN_VERSION")).To(Equal(tc.expectedTLSMinVersion))
			g.Expect(valueForFlag(metricsContainer, "--tls-min-version=")).To(Equal(tc.expectedTLSMinVersion))
			g.Expect(valueForFlag(healthzContainer, "--listen-tls-min-version=")).To(Equal(tc.expectedTLSMinVersion))

			if !tc.expectCipherSuites {
				g.Expect(valueForEnv(etcdContainer, "ETCD_CIPHER_SUITES")).To(BeEmpty())
				g.Expect(valueForFlag(metricsContainer, "--listen-cipher-suites=")).To(BeEmpty())
				g.Expect(valueForFlag(healthzContainer, "--listen-cipher-suites=")).To(BeEmpty())
				return
			}

			g.Expect(valueForEnv(etcdContainer, "ETCD_CIPHER_SUITES")).ToNot(BeEmpty())
			g.Expect(valueForFlag(metricsContainer, "--listen-cipher-suites=")).ToNot(BeEmpty())
			g.Expect(valueForFlag(healthzContainer, "--listen-cipher-suites=")).ToNot(BeEmpty())

			if tc.expectedCipherSuites != "" {
				g.Expect(valueForEnv(etcdContainer, "ETCD_CIPHER_SUITES")).To(Equal(tc.expectedCipherSuites))
				g.Expect(valueForFlag(metricsContainer, "--listen-cipher-suites=")).To(Equal(tc.expectedCipherSuites))
				g.Expect(valueForFlag(healthzContainer, "--listen-cipher-suites=")).To(Equal(tc.expectedCipherSuites))
			}
		})
	}

	baseInitContainers := []corev1.Container{
		{Name: "ensure-dns"},
		{Name: "reset-member"},
	}

	initContainerTestCases := []struct {
		name                  string
		restoreURL            string
		snapshotRestored      bool
		baseInitContainers    []corev1.Container
		additionalTrustBundle *corev1.LocalObjectReference
		proxyTrustedCA        string
		expectedOrder         []string
		expectTrustedCA       bool
	}{
		{
			name:          "When restoreSnapshotURL is set, it should place etcd-init before reset-member",
			restoreURL:    "https://etcd-backup-bucket.s3.us-east-1.amazonaws.com/backups/etcd-snapshot-2024-01-15.db",
			expectedOrder: []string{"ensure-dns", "etcd-init", "reset-member"},
		},
		{
			name:          "When restoreSnapshotURL is not set, it should not add etcd-init",
			restoreURL:    "",
			expectedOrder: []string{"ensure-dns", "reset-member"},
		},
		{
			name:             "When EtcdSnapshotRestored condition is true, it should not add etcd-init even if restoreSnapshotURL is set",
			restoreURL:       "https://etcd-backup-bucket.s3.us-east-1.amazonaws.com/backups/etcd-snapshot-2024-01-15.db",
			snapshotRestored: true,
			expectedOrder:    []string{"ensure-dns", "reset-member"},
		},
		{
			name:               "When reset-member is absent, it should append etcd-init at the end",
			restoreURL:         "https://etcd-backup-bucket.s3.us-east-1.amazonaws.com/backups/etcd-snapshot-2024-01-15.db",
			baseInitContainers: []corev1.Container{{Name: "ensure-dns"}},
			expectedOrder:      []string{"ensure-dns", "etcd-init"},
		},
		{
			name:                  "When restoreSnapshotURL and additionalTrustBundle are set, it should mount the trusted CA bundle only in etcd-init",
			restoreURL:            "https://etcd-backup-bucket.s3.us-east-1.amazonaws.com/backups/etcd-snapshot-2024-01-15.db",
			additionalTrustBundle: &corev1.LocalObjectReference{Name: "user-ca-bundle"},
			expectedOrder:         []string{"ensure-dns", "etcd-init", "reset-member"},
			expectTrustedCA:       true,
		},
		{
			name:            "When restoreSnapshotURL and only the proxy trusted CA are set, it should mount the trusted CA bundle only in etcd-init",
			restoreURL:      "https://etcd-backup-bucket.s3.us-east-1.amazonaws.com/backups/etcd-snapshot-2024-01-15.db",
			proxyTrustedCA:  "proxy-ca",
			expectedOrder:   []string{"ensure-dns", "etcd-init", "reset-member"},
			expectTrustedCA: true,
		},
		{
			name:          "When restoreSnapshotURL is set without additionalTrustBundle or proxy trusted CA, it should not add the trusted CA volume, mount or env var",
			restoreURL:    "https://etcd-backup-bucket.s3.us-east-1.amazonaws.com/backups/etcd-snapshot-2024-01-15.db",
			expectedOrder: []string{"ensure-dns", "etcd-init", "reset-member"},
		},
		{
			name:                  "When EtcdSnapshotRestored is true and both trust sources are set, it should add neither etcd-init nor the trusted CA volume",
			restoreURL:            "https://etcd-backup-bucket.s3.us-east-1.amazonaws.com/backups/etcd-snapshot-2024-01-15.db",
			snapshotRestored:      true,
			additionalTrustBundle: &corev1.LocalObjectReference{Name: "user-ca-bundle"},
			proxyTrustedCA:        "proxy-ca",
			expectedOrder:         []string{"ensure-dns", "reset-member"},
		},
		{
			name:                  "When restoreSnapshotURL is not set and both trust sources are set, it should not add the trusted CA volume",
			additionalTrustBundle: &corev1.LocalObjectReference{Name: "user-ca-bundle"},
			proxyTrustedCA:        "proxy-ca",
			expectedOrder:         []string{"ensure-dns", "reset-member"},
		},
	}

	for _, tc := range initContainerTestCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Etcd: hyperv1.EtcdSpec{
						ManagementType: hyperv1.Managed,
						Managed: &hyperv1.ManagedEtcdSpec{
							Storage: hyperv1.ManagedEtcdStorageSpec{
								Type: hyperv1.PersistentVolumeEtcdStorage,
							},
						},
					},
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: []hyperv1.ClusterNetworkEntry{
							{CIDR: *ipnet.MustParseCIDR("10.0.0.0/16")},
						},
					},
					ControllerAvailabilityPolicy: hyperv1.SingleReplica,
				},
			}
			if tc.restoreURL != "" {
				hcp.Spec.Etcd.Managed.Storage.RestoreSnapshotURL = []string{tc.restoreURL}
			}
			hcp.Spec.AdditionalTrustBundle = tc.additionalTrustBundle
			if tc.proxyTrustedCA != "" {
				hcp.Spec.Configuration = &hyperv1.ClusterConfiguration{
					Proxy: &configv1.ProxySpec{TrustedCA: configv1.ConfigMapNameReference{Name: tc.proxyTrustedCA}},
				}
			}
			if tc.snapshotRestored {
				hcp.Status.Conditions = []metav1.Condition{
					{
						Type:   string(hyperv1.EtcdSnapshotRestored),
						Status: metav1.ConditionTrue,
					},
				}
			}

			src := tc.baseInitContainers
			if src == nil {
				src = baseInitContainers
			}
			containers := make([]corev1.Container, len(src))
			copy(containers, src)
			sts := &appsv1.StatefulSet{}
			sts.Spec.Template.Spec.InitContainers = containers
			sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: ComponentName}, {Name: "etcd-metrics"}}

			featureGateConfigMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      hcpconfig.FeatureGateConfigMapName,
					Namespace: hcp.Namespace,
				},
				Data: map[string]string{hcpconfig.FeatureGateConfigKey: "{}"},
			}
			cpContext := component.WorkloadContext{
				Context:              t.Context(),
				Client:               fake.NewClientBuilder().WithObjects(featureGateConfigMap).Build(),
				ReleaseImageProvider: testutil.FakeImageProvider(),
				HCP:                  hcp,
			}

			err := adaptStatefulSet(cpContext, sts)
			g.Expect(err).ToNot(HaveOccurred())

			names := make([]string, len(sts.Spec.Template.Spec.InitContainers))
			for i, c := range sts.Spec.Template.Spec.InitContainers {
				names[i] = c.Name
			}
			g.Expect(names).To(Equal(tc.expectedOrder))

			expectedVolume := corev1.Volume{
				Name: "etcd-init-trusted-ca",
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: "trusted-ca-bundle-managed"},
						Items:                []corev1.KeyToPath{{Key: "ca-bundle.crt", Path: "ca-bundle.crt"}},
						DefaultMode:          ptr.To[int32](420),
						Optional:             ptr.To(true),
					},
				},
			}
			expectedMount := corev1.VolumeMount{Name: "etcd-init-trusted-ca", MountPath: "/etc/etcd-init/trusted-ca", ReadOnly: true}
			allContainers := append(slices.Clone(sts.Spec.Template.Spec.InitContainers), sts.Spec.Template.Spec.Containers...)
			for _, c := range allContainers {
				if tc.expectTrustedCA && c.Name == "etcd-init" {
					g.Expect(c.VolumeMounts).To(ContainElement(expectedMount))
					g.Expect(podspec.FindEnvVar(etcdInitTrustedCAFileEnvVar, c.Env)).To(HaveField("Value", "/etc/etcd-init/trusted-ca/ca-bundle.crt"))
					continue
				}
				g.Expect(c.VolumeMounts).NotTo(ContainElement(HaveField("Name", "etcd-init-trusted-ca")), "container %s must not mount the trusted CA bundle", c.Name)
				g.Expect(podspec.FindEnvVar(etcdInitTrustedCAFileEnvVar, c.Env)).To(BeNil(), "container %s must not set the trusted CA file env var", c.Name)
			}
			if tc.expectTrustedCA {
				g.Expect(sts.Spec.Template.Spec.Volumes).To(ContainElement(expectedVolume))
			} else {
				g.Expect(sts.Spec.Template.Spec.Volumes).NotTo(ContainElement(HaveField("Name", "etcd-init-trusted-ca")))
			}
		})
	}

	findEnvVar := func(envs []corev1.EnvVar, name string) *corev1.EnvVar {
		for i := range envs {
			if envs[i].Name == name {
				return &envs[i]
			}
		}
		return nil
	}

	findArg := func(args []string, prefix string) string {
		for _, arg := range args {
			if strings.HasPrefix(arg, prefix) {
				return strings.TrimPrefix(arg, prefix)
			}
		}
		return ""
	}

	curvePreferencesTestCases := []struct {
		name          string
		version       string
		userVersion   string
		gateEnabled   bool
		noProfile     bool
		groups        []configv1.TLSGroup
		omitConfigMap bool
		emptyManifest bool
		expectError   bool
		expectCurves  bool
		expectedValue string
	}{
		{
			name:          "When gate enabled on a supported version with supported groups, it should set ETCD_LISTEN_CURVE_PREFERENCES preserving order",
			version:       "5.1.0",
			gateEnabled:   true,
			groups:        []configv1.TLSGroup{configv1.TLSGroupSecP256r1, configv1.TLSGroupX25519},
			expectCurves:  true,
			expectedValue: "CurveP256,X25519",
		},
		{
			name:          "When gate enabled on a supported version with a hybrid group, it should set the hybrid curve",
			version:       "5.1.0",
			gateEnabled:   true,
			groups:        []configv1.TLSGroup{configv1.TLSGroupX25519MLKEM768},
			expectCurves:  true,
			expectedValue: "X25519MLKEM768",
		},
		{
			name:         "When gate disabled on a supported version, it should not set ETCD_LISTEN_CURVE_PREFERENCES",
			version:      "5.1.0",
			gateEnabled:  false,
			groups:       []configv1.TLSGroup{configv1.TLSGroupSecP256r1, configv1.TLSGroupX25519},
			expectCurves: false,
		},
		{
			name:          "When the providers disagree, it should gate on the control-plane release version, not the data-plane one",
			version:       "5.1.0",
			userVersion:   "4.20.0",
			gateEnabled:   true,
			groups:        []configv1.TLSGroup{configv1.TLSGroupSecP256r1, configv1.TLSGroupX25519},
			expectCurves:  true,
			expectedValue: "CurveP256,X25519",
		},
		{
			name:         "When gate enabled on a supported version but the profile has no groups, it should not set ETCD_LISTEN_CURVE_PREFERENCES",
			version:      "5.1.0",
			gateEnabled:  true,
			groups:       nil,
			expectCurves: false,
		},
		{
			name:          "When gate enabled on a supported version but no TLS profile is set, it should fall back to the default profile curves",
			version:       "5.1.0",
			gateEnabled:   true,
			noProfile:     true,
			expectCurves:  true,
			expectedValue: "X25519MLKEM768,X25519,CurveP256,CurveP384",
		},
		{
			name:         "When gate enabled on a supported version but all groups are unrecognized, it should not set ETCD_LISTEN_CURVE_PREFERENCES",
			version:      "5.1.0",
			gateEnabled:  true,
			groups:       []configv1.TLSGroup{"unknown", "other-unknown"},
			expectCurves: false,
		},
		{
			name:          "When the feature-gate ConfigMap is missing on a supported version, it should return an error",
			version:       "5.1.0",
			groups:        []configv1.TLSGroup{configv1.TLSGroupSecP256r1},
			omitConfigMap: true,
			expectError:   true,
		},
		{
			name:          "When the feature-gate manifest is empty on a supported version, it should return an error",
			version:       "5.1.0",
			groups:        []configv1.TLSGroup{configv1.TLSGroupSecP256r1},
			emptyManifest: true,
			expectError:   true,
		},
		{
			name:        "When the release version cannot be parsed, it should return an error",
			version:     "not-a-semver",
			gateEnabled: true,
			groups:      []configv1.TLSGroup{configv1.TLSGroupSecP256r1},
			expectError: true,
		},
		{
			name:          "When the release version is unsupported and no ConfigMap exists, it should not read the ConfigMap and set no curves",
			version:       "4.20.0",
			groups:        []configv1.TLSGroup{configv1.TLSGroupSecP256r1},
			omitConfigMap: true,
			expectCurves:  false,
		},
	}

	for _, tc := range curvePreferencesTestCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			hcp := &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Configuration: &hyperv1.ClusterConfiguration{
						APIServer: &configv1.APIServerSpec{
							TLSSecurityProfile: &configv1.TLSSecurityProfile{
								Type: configv1.TLSProfileCustomType,
								Custom: &configv1.CustomTLSProfile{
									TLSProfileSpec: configv1.TLSProfileSpec{
										Groups: tc.groups,
									},
								},
							},
						},
					},
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: []hyperv1.ClusterNetworkEntry{
							{
								CIDR: *ipnet.MustParseCIDR("10.0.0.0/8"),
							},
						},
					},
				},
			}
			if tc.noProfile {
				hcp.Spec.Configuration.APIServer = nil
			}

			featureGatesStatus := configv1.FeatureGateStatus{}
			if tc.gateEnabled {
				featureGatesStatus.FeatureGates = []configv1.FeatureGateDetails{
					{
						Enabled: []configv1.FeatureGateAttributes{
							{
								Name: features.FeatureGateTLSGroupPreferences,
							},
						},
					},
				}
			}

			manifest, err := json.Marshal(configv1.FeatureGate{Status: featureGatesStatus})
			g.Expect(err).ToNot(HaveOccurred())
			if tc.emptyManifest {
				manifest = []byte("")
			}

			featureGateConfigMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      hcpconfig.FeatureGateConfigMapName,
					Namespace: hcp.Namespace,
				},
				Data: map[string]string{
					hcpconfig.FeatureGateConfigKey: string(manifest),
				},
			}

			clientBuilder := fake.NewClientBuilder()
			if !tc.omitConfigMap {
				clientBuilder = clientBuilder.WithObjects(featureGateConfigMap)
			}

			cpContext := component.WorkloadContext{
				Context:              t.Context(),
				Client:               clientBuilder.Build(),
				ReleaseImageProvider: testutil.FakeImageProvider(testutil.WithVersion(tc.version)),
				HCP:                  hcp,
			}
			if tc.userVersion != "" {
				cpContext.UserReleaseImageProvider = testutil.FakeImageProvider(testutil.WithVersion(tc.userVersion))
			}

			sts := &appsv1.StatefulSet{
				Spec: appsv1.StatefulSetSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name: ComponentName,
								},
								{
									Name: "etcd-metrics",
								},
								{
									Name: "healthz",
								},
							},
						},
					},
				},
			}

			err = adaptStatefulSet(cpContext, sts)
			if tc.expectError {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).ToNot(HaveOccurred())

			envVar := findEnvVar(sts.Spec.Template.Spec.Containers[0].Env, "ETCD_LISTEN_CURVE_PREFERENCES")
			metricsCurveFlag := findArg(sts.Spec.Template.Spec.Containers[1].Args, "--listen-curve-preferences=")
			healthzCurveFlag := findArg(sts.Spec.Template.Spec.Containers[2].Args, "--listen-curve-preferences=")
			if !tc.expectCurves {
				g.Expect(envVar).To(BeNil(), "expected ETCD_LISTEN_CURVE_PREFERENCES to be absent")
				g.Expect(metricsCurveFlag).To(BeEmpty(), "expected --listen-curve-preferences to be absent on etcd-metrics")
				g.Expect(healthzCurveFlag).To(BeEmpty(), "expected --listen-curve-preferences to be absent on healthz")
				return
			}

			g.Expect(envVar).NotTo(BeNil(), "expected ETCD_LISTEN_CURVE_PREFERENCES to be set")
			g.Expect(envVar.Value).To(Equal(tc.expectedValue))
			g.Expect(metricsCurveFlag).To(Equal(tc.expectedValue), "expected --listen-curve-preferences to match on etcd-metrics")
			g.Expect(healthzCurveFlag).To(Equal(tc.expectedValue), "expected --listen-curve-preferences to match on healthz")
		})
	}

	t.Run("When the guest network is IPv6, it should configure runtime listeners and IPv6 metrics", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		sts, err := assets.LoadStatefulSetManifestTemplated(ComponentName, etcdTemplateData(ComponentName))
		g.Expect(err).NotTo(HaveOccurred())
		hcp := &hyperv1.HostedControlPlane{
			Spec: hyperv1.HostedControlPlaneSpec{
				Networking: hyperv1.ClusterNetworking{
					ClusterNetwork: []hyperv1.ClusterNetworkEntry{{CIDR: mustParseCIDR("fd01::/48")}},
				},
			},
		}
		cpContext := component.WorkloadContext{
			Context:              t.Context(),
			ReleaseImageProvider: testutil.FakeImageProvider(testutil.WithVersion("4.20.0")),
			HCP:                  hcp,
		}
		g.Expect(adaptStatefulSet(cpContext, sts)).To(Succeed())
		containers := sts.Spec.Template.Spec.Containers
		container := podspec.FindContainer(ComponentName, containers)
		g.Expect(container).To(HaveField("Command", []string{"/bin/sh", "-c", etcdStartupScript}))
		g.Expect(podspec.FindEnvVar("ETCD_LISTEN_PEER_URLS", container.Env)).To(BeNil())
		g.Expect(podspec.FindEnvVar("ETCD_LISTEN_CLIENT_URLS", container.Env)).To(BeNil())
		g.Expect(podspec.FindEnvVar("ETCD_LISTEN_METRICS_URLS", container.Env)).To(HaveField("Value", "https://[::]:2382"))
		metrics := podspec.FindContainer("etcd-metrics", containers)
		g.Expect(metrics).To(HaveField("Args", ContainElements("--listen-addr=[::1]:2383", "--metrics-addr=https://[::]:2381")))
	})
}

func TestConfigureEtcdServerStartup(t *testing.T) {
	t.Parallel()
	ipv4 := hyperv1.ClusterNetworkEntry{CIDR: mustParseCIDR("10.128.0.0/14")}
	ipv6 := hyperv1.ClusterNetworkEntry{CIDR: mustParseCIDR("fd01::/48")}

	for _, tc := range []struct {
		name           string
		clusterNetwork []hyperv1.ClusterNetworkEntry
		metricsURL     string
	}{
		{
			name:           "When IPv4 is the primary guest network, it should use the startup script and IPv4 metrics",
			clusterNetwork: []hyperv1.ClusterNetworkEntry{ipv4, ipv6},
			metricsURL:     "https://0.0.0.0:2382",
		},
		{
			name:           "When IPv6 is the primary guest network, it should use the startup script and IPv6 metrics",
			clusterNetwork: []hyperv1.ClusterNetworkEntry{ipv6, ipv4},
			metricsURL:     "https://[::]:2382",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			sts, err := assets.LoadStatefulSetManifestTemplated(ComponentName, etcdTemplateData(ComponentName))
			g.Expect(err).NotTo(HaveOccurred())
			containers := sts.Spec.Template.Spec.Containers
			g.Expect(configureEtcdServerStartup(tc.clusterNetwork, containers)).To(Succeed())
			container := podspec.FindContainer(ComponentName, containers)
			g.Expect(container).To(HaveField("Command", []string{"/bin/sh", "-c", etcdStartupScript}))
			g.Expect(podspec.FindEnvVar("ETCD_LISTEN_PEER_URLS", container.Env)).To(BeNil())
			g.Expect(podspec.FindEnvVar("ETCD_LISTEN_CLIENT_URLS", container.Env)).To(BeNil())
			g.Expect(podspec.FindEnvVar("ETCD_LISTEN_METRICS_URLS", container.Env)).To(HaveField("Value", tc.metricsURL))
		})
	}
}

func TestConfigureEtcdMetricsProxyListeners(t *testing.T) {
	t.Parallel()
	ipv4 := hyperv1.ClusterNetworkEntry{CIDR: mustParseCIDR("10.128.0.0/14")}
	ipv6 := hyperv1.ClusterNetworkEntry{CIDR: mustParseCIDR("fd01::/48")}
	for _, tc := range []struct {
		name           string
		clusterNetwork []hyperv1.ClusterNetworkEntry
		listenAddr     string
		metricsAddr    string
	}{
		{
			name:           "When IPv4 is the primary guest network, it should set IPv4 proxy addresses",
			clusterNetwork: []hyperv1.ClusterNetworkEntry{ipv4, ipv6},
			listenAddr:     "--listen-addr=127.0.0.1:2383",
			metricsAddr:    "--metrics-addr=https://0.0.0.0:2381",
		},
		{
			name:           "When IPv6 is the primary guest network, it should set IPv6 proxy addresses",
			clusterNetwork: []hyperv1.ClusterNetworkEntry{ipv6, ipv4},
			listenAddr:     "--listen-addr=[::1]:2383",
			metricsAddr:    "--metrics-addr=https://[::]:2381",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			containers := []corev1.Container{{Name: "etcd-metrics"}}
			g.Expect(configureEtcdMetricsProxyListeners(tc.clusterNetwork, containers)).To(Succeed())
			g.Expect(containers[0].Args).To(Equal([]string{tc.listenAddr, tc.metricsAddr, "--advertise-client-url="}))
		})
	}
}

func TestIsPrimaryGuestNetworkIPv4(t *testing.T) {
	t.Parallel()
	t.Run("When the guest network is missing, it should return an error", func(t *testing.T) {
		g := NewWithT(t)
		_, err := isPrimaryGuestNetworkIPv4(nil)
		g.Expect(err).To(MatchError(ContainSubstring("without a guest cluster network")))
	})

	t.Run("When the primary guest network CIDR is invalid, it should return an error", func(t *testing.T) {
		g := NewWithT(t)
		_, err := isPrimaryGuestNetworkIPv4([]hyperv1.ClusterNetworkEntry{{}})
		g.Expect(err).To(MatchError(ContainSubstring("not a valid CIDR")))
	})
}

func TestEtcdStartupScript(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	dir := t.TempDir()
	binaryPath := filepath.Join(dir, "etcd")
	statePath := filepath.Join(dir, "state")
	g.Expect(os.WriteFile(binaryPath, []byte(`#!/bin/sh
printf '%s\n' "$ETCD_LISTEN_PEER_URLS" "$ETCD_LISTEN_CLIENT_URLS" "$ETCD_INITIAL_CLUSTER_STATE"
`), 0o700)).To(Succeed())
	script := strings.NewReplacer(
		"/usr/bin/etcd", `"$ETCD_TEST_BINARY"`,
		"/etc/etcd/clusterstate/state", `"$ETCD_TEST_STATE"`,
	).Replace(etcdStartupScript)

	for _, tc := range []struct {
		name  string
		ip    string
		host  string
		state string
	}{
		{name: "When the pod IP is IPv4, it should use an unbracketed host", ip: "10.244.2.7", host: "10.244.2.7", state: "new"},
		{name: "When the pod IP is compressed IPv6, it should use a bracketed host", ip: "fd00::5", host: "[fd00::5]", state: "existing"},
		{name: "When the pod IP is uncompressed IPv6, it should use a bracketed host", ip: "fd00:1:2:3:4:5:6:7", host: "[fd00:1:2:3:4:5:6:7]", state: "new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(os.WriteFile(statePath, []byte(tc.state+"\n"), 0o600)).To(Succeed())
			cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", script)
			cmd.Env = []string{"PATH=/usr/bin:/bin", "POD_IP=" + tc.ip, "ETCD_TEST_BINARY=" + binaryPath, "ETCD_TEST_STATE=" + statePath}
			output, err := cmd.CombinedOutput()
			g.Expect(err).NotTo(HaveOccurred(), string(output))
			g.Expect(string(output)).To(Equal(strings.Join([]string{
				"https://" + tc.host + ":2380",
				"https://" + tc.host + ":2379,https://localhost:2379",
				tc.state,
				"",
			}, "\n")))
		})
	}
}
