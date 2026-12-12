package openstack

import (
	"os"
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/api/util/ipnet"

	configv1 "github.com/openshift/api/config/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	capo "sigs.k8s.io/cluster-api-provider-openstack/api/v1beta2"
	ospcapicore "sigs.k8s.io/cluster-api-provider-openstack/capicore/api/core/v1beta2"

	"github.com/blang/semver"
	"github.com/google/go-cmp/cmp"
)

func TestReconcileOpenStackClusterSpec(t *testing.T) {
	const externalNetworkID = "a42211a2-4d2c-426f-9413-830e4b4abbbc"
	const networkID = "803084c1-70a2-44d3-a484-3b9c08dedee0"
	const subnetID = "e08dd45e-1bce-42c7-a5a9-3f7e1e55640e"
	apiEndpoint := hyperv1.APIEndpoint{
		Host: "api-endpoint",
		Port: 6443,
	}
	testCases := []struct {
		name                         string
		hostedCluster                *hyperv1.HostedCluster
		expectedOpenStackClusterSpec capo.OpenStackClusterSpec
		wantErr                      bool
	}{
		{
			name: "When using CAPO provisioned network and subnet, it should reconcile the OpenStack cluster spec",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					InfraID: "cluster-123",
					Networking: hyperv1.ClusterNetworking{
						MachineNetwork: []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.0.0.0/24")}},
					},
					Platform: hyperv1.PlatformSpec{
						OpenStack: &hyperv1.OpenStackPlatformSpec{
							IdentityRef: hyperv1.OpenStackIdentityReference{
								Name:      "openstack-credentials",
								CloudName: "openstack",
							},
							ManagedSubnets: []hyperv1.SubnetSpec{{
								DNSNameservers: []string{"1.1.1.1"},
								AllocationPools: []hyperv1.AllocationPool{{
									Start: "10.0.0.1",
									End:   "10.0.0.10",
								}},
							}},
							NetworkMTU: ptr.To(1500),
						},
					},
				},
			},
			expectedOpenStackClusterSpec: capo.OpenStackClusterSpec{
				IdentityRef: capo.OpenStackIdentityReference{
					Name:      "openstack-credentials",
					CloudName: "openstack",
				},
				ManagedSubnets: []capo.SubnetSpec{
					{
						CIDR:           "10.0.0.0/24",
						DNSNameservers: []string{"1.1.1.1"},
						AllocationPools: []capo.AllocationPool{{
							Start: "10.0.0.1",
							End:   "10.0.0.10",
						}},
					},
				},
				ManagedNetwork: &capo.ManagedNetwork{
					MTU: ptr.To[int32](1500),
				},
				ControlPlaneEndpoint: &ospcapicore.APIEndpoint{
					Host: "api-endpoint",
					Port: 6443,
				},
				APIServer: &capo.APIServer{
					EnableFloatingIP: ptr.To(false),
				},
				ManagedSecurityGroups: &capo.ManagedSecurityGroups{
					ClusterNodesSecurityGroupRules: defaultWorkerSecurityGroupRules([]string{"10.0.0.0/24"}),
				},
				Tags: []string{"openshiftClusterID=cluster-123"},
			},
			wantErr: false,
		},
		{
			name: "When user provides network and subnet by ID, it should reconcile the OpenStack cluster spec",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					InfraID: "cluster-123",
					Networking: hyperv1.ClusterNetworking{
						MachineNetwork: []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
					},
					Platform: hyperv1.PlatformSpec{
						OpenStack: &hyperv1.OpenStackPlatformSpec{
							IdentityRef: hyperv1.OpenStackIdentityReference{
								Name:      "openstack-credentials",
								CloudName: "openstack",
							},
							ExternalNetwork: &hyperv1.NetworkParam{
								ID: ptr.To(externalNetworkID),
							},
							Network: &hyperv1.NetworkParam{
								ID: ptr.To(networkID),
							},
							Subnets: []hyperv1.SubnetParam{
								{ID: ptr.To(subnetID)},
							},
						},
					},
				},
			},
			expectedOpenStackClusterSpec: capo.OpenStackClusterSpec{
				IdentityRef: capo.OpenStackIdentityReference{
					Name:      "openstack-credentials",
					CloudName: "openstack",
				},
				ExternalNetwork: &capo.NetworkParam{
					ID: ptr.To(externalNetworkID),
				},
				Subnets: []capo.SubnetParam{{ID: ptr.To(subnetID)}},
				Network: &capo.NetworkParam{ID: ptr.To(networkID)},
				ControlPlaneEndpoint: &ospcapicore.APIEndpoint{
					Host: "api-endpoint",
					Port: 6443,
				},
				APIServer: &capo.APIServer{
					EnableFloatingIP: ptr.To(false),
				},
				ManagedSecurityGroups: &capo.ManagedSecurityGroups{
					ClusterNodesSecurityGroupRules: defaultWorkerSecurityGroupRules([]string{"192.168.1.0/24"}),
				},
				Tags: []string{"openshiftClusterID=cluster-123"},
			},
			wantErr: false,
		},
		{
			name: "When user provides network and subnet by tag, it should reconcile the OpenStack cluster spec",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					InfraID: "cluster-123",
					Networking: hyperv1.ClusterNetworking{
						MachineNetwork: []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("192.168.1.0/24")}},
					},
					Platform: hyperv1.PlatformSpec{
						OpenStack: &hyperv1.OpenStackPlatformSpec{
							IdentityRef: hyperv1.OpenStackIdentityReference{
								Name:      "openstack-credentials",
								CloudName: "openstack",
							},
							Network: &hyperv1.NetworkParam{
								Filter: &hyperv1.NetworkFilter{
									FilterByNeutronTags: hyperv1.FilterByNeutronTags{
										Tags: []hyperv1.NeutronTag{"test"},
									},
								},
							},
							Subnets: []hyperv1.SubnetParam{
								{Filter: &hyperv1.SubnetFilter{
									FilterByNeutronTags: hyperv1.FilterByNeutronTags{
										Tags: []hyperv1.NeutronTag{"test"},
									},
								}},
							},
							Tags: []string{"hcp-id=123"},
						},
					},
				},
			},
			expectedOpenStackClusterSpec: capo.OpenStackClusterSpec{
				IdentityRef: capo.OpenStackIdentityReference{
					Name:      "openstack-credentials",
					CloudName: "openstack",
				},
				Subnets: []capo.SubnetParam{{
					Filter: &capo.SubnetFilter{
						FilterByNeutronTags: capo.FilterByNeutronTags{
							Tags: []capo.NeutronTag{"test"},
						},
					},
				}},
				Network: &capo.NetworkParam{
					Filter: &capo.NetworkFilter{
						FilterByNeutronTags: capo.FilterByNeutronTags{
							Tags: []capo.NeutronTag{"test"},
						},
					},
				},
				ControlPlaneEndpoint: &ospcapicore.APIEndpoint{
					Host: "api-endpoint",
					Port: 6443,
				},
				APIServer: &capo.APIServer{
					EnableFloatingIP: ptr.To(false),
				},
				ManagedSecurityGroups: &capo.ManagedSecurityGroups{
					ClusterNodesSecurityGroupRules: defaultWorkerSecurityGroupRules([]string{"192.168.1.0/24"}),
				},
				Tags: []string{"openshiftClusterID=cluster-123", "hcp-id=123"},
			},
			wantErr: false,
		},
		{
			name: "When machine networks are missing, it should return an error",
			hostedCluster: &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						OpenStack: &hyperv1.OpenStackPlatformSpec{
							IdentityRef: hyperv1.OpenStackIdentityReference{
								Name:      "openstack-credentials",
								CloudName: "openstack",
							},
							Network: &hyperv1.NetworkParam{
								Filter: &hyperv1.NetworkFilter{
									FilterByNeutronTags: hyperv1.FilterByNeutronTags{
										Tags: []hyperv1.NeutronTag{"test"},
									},
								},
							},
							Subnets: []hyperv1.SubnetParam{
								{Filter: &hyperv1.SubnetFilter{
									FilterByNeutronTags: hyperv1.FilterByNeutronTags{
										Tags: []hyperv1.NeutronTag{"test"},
									},
								}},
							},
						},
					},
				},
			},
			expectedOpenStackClusterSpec: capo.OpenStackClusterSpec{
				IdentityRef: capo.OpenStackIdentityReference{
					Name:      "openstack-credentials",
					CloudName: "openstack",
				},
			},
			wantErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			initialOpenStackClusterSpec := capo.OpenStackClusterSpec{
				IdentityRef: capo.OpenStackIdentityReference{
					Name:      "openstack-credentials",
					CloudName: "openstack",
				},
			}
			err := reconcileOpenStackClusterSpec(tc.hostedCluster, &initialOpenStackClusterSpec, apiEndpoint)
			if (err != nil) != tc.wantErr {
				t.Fatalf("reconcileOpenStackClusterSpec() error = %v, wantErr %v", err, tc.wantErr)
			}
			if diff := cmp.Diff(initialOpenStackClusterSpec, tc.expectedOpenStackClusterSpec); diff != "" {
				t.Errorf("reconciled OpenStack cluster spec differs from expected OpenStack cluster spec: %s", diff)
			}
		})
	}

	endpointCases := []struct {
		name     string
		endpoint hyperv1.APIEndpoint
		initial  *ospcapicore.APIEndpoint
		expected *ospcapicore.APIEndpoint
	}{
		{
			name: "When the control plane endpoint is empty, it should omit the endpoint",
		},
		{
			name:     "When only the endpoint host is known, it should omit the endpoint",
			endpoint: hyperv1.APIEndpoint{Host: "api-endpoint"},
		},
		{
			name:     "When only the endpoint port is known, it should omit the endpoint",
			endpoint: hyperv1.APIEndpoint{Port: 6443},
		},
		{
			name:     "When the endpoint becomes available, it should populate the endpoint",
			endpoint: apiEndpoint,
			expected: &ospcapicore.APIEndpoint{Host: apiEndpoint.Host, Port: apiEndpoint.Port},
		},
		{
			name:     "When the endpoint is temporarily empty, it should preserve the existing endpoint",
			initial:  &ospcapicore.APIEndpoint{Host: apiEndpoint.Host, Port: apiEndpoint.Port},
			expected: &ospcapicore.APIEndpoint{Host: apiEndpoint.Host, Port: apiEndpoint.Port},
		},
		{
			name:     "When the endpoint is available on subsequent reconciliation, it should retain the endpoint",
			endpoint: apiEndpoint,
			initial:  &ospcapicore.APIEndpoint{Host: apiEndpoint.Host, Port: apiEndpoint.Port},
			expected: &ospcapicore.APIEndpoint{Host: apiEndpoint.Host, Port: apiEndpoint.Port},
		},
	}
	for _, tc := range endpointCases {
		t.Run(tc.name, func(t *testing.T) {
			hostedCluster := &hyperv1.HostedCluster{
				Spec: hyperv1.HostedClusterSpec{
					Networking: hyperv1.ClusterNetworking{
						MachineNetwork: []hyperv1.MachineNetworkEntry{{CIDR: *ipnet.MustParseCIDR("10.0.0.0/24")}},
					},
					Platform: hyperv1.PlatformSpec{
						OpenStack: &hyperv1.OpenStackPlatformSpec{},
					},
				},
			}
			spec := capo.OpenStackClusterSpec{ControlPlaneEndpoint: tc.initial}
			if err := reconcileOpenStackClusterSpec(hostedCluster, &spec, tc.endpoint); err != nil {
				t.Fatalf("reconcileOpenStackClusterSpec() returned an unexpected error: %v", err)
			}
			if diff := cmp.Diff(tc.expected, spec.ControlPlaneEndpoint); diff != "" {
				t.Errorf("unexpected control plane endpoint (-want +got): %s", diff)
			}
		})
	}
}

func buildDeploymentSpec(managerArgs []string, additionalContainers ...corev1.Container) *appsv1.DeploymentSpec {
	return &appsv1.DeploymentSpec{
		Replicas: ptr.To[int32](1),
		Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				TerminationGracePeriodSeconds: ptr.To[int64](10),
				Volumes: []corev1.Volume{
					{
						Name: "capi-webhooks-tls",
						VolumeSource: corev1.VolumeSource{
							Secret: &corev1.SecretVolumeSource{
								DefaultMode: ptr.To[int32](0o640),
								SecretName:  "capi-webhooks-tls",
							},
						},
					},
					{
						Name: "svc-kubeconfig",
						VolumeSource: corev1.VolumeSource{
							Secret: &corev1.SecretVolumeSource{
								DefaultMode: ptr.To[int32](0o640),
								SecretName:  "service-network-admin-kubeconfig",
								Optional:    ptr.To(true),
							},
						},
					},
				},
				Containers: append([]corev1.Container{
					{
						Name:            "manager",
						Image:           "capi-provider-image",
						ImagePullPolicy: corev1.PullIfNotPresent,
						Command:         []string{"/manager"},
						Args:            managerArgs,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("10m"),
								corev1.ResourceMemory: resource.MustParse("10Mi"),
							},
						},
						Ports: []corev1.ContainerPort{
							{
								Name:          "healthz",
								ContainerPort: 9440,
								Protocol:      corev1.ProtocolTCP,
							},
						},
						LivenessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								HTTPGet: &corev1.HTTPGetAction{
									Path: "/healthz",
									Port: intstr.FromString("healthz"),
								},
							},
						},
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								HTTPGet: &corev1.HTTPGetAction{
									Path: "/readyz",
									Port: intstr.FromString("healthz"),
								},
							},
						},
						VolumeMounts: []corev1.VolumeMount{
							{
								Name:      "capi-webhooks-tls",
								ReadOnly:  true,
								MountPath: "/tmp/k8s-webhook-server/serving-certs",
							},
							{
								Name:      "svc-kubeconfig",
								MountPath: "/etc/kubernetes",
							},
						},
						Env: []corev1.EnvVar{
							{
								Name: "MY_NAMESPACE",
								ValueFrom: &corev1.EnvVarSource{
									FieldRef: &corev1.ObjectFieldSelector{
										FieldPath: "metadata.namespace",
									},
								},
							},
						},
					},
				}, additionalContainers...),
			},
		},
	}
}

func TestCAPIProviderDeploymentSpec(t *testing.T) {
	defaultArgs := []string{
		"--namespace=$(MY_NAMESPACE)",
		"--leader-elect",
		"--v=2",
		"--skip-crd-migration-phases=StorageVersionMigration",
		"--skip-crd-migration-phases=CleanupManagedFields",
	}

	testCases := []struct {
		name           string
		hcluster       *hyperv1.HostedCluster
		payloadVersion *semver.Version
		expectedSpec   *appsv1.DeploymentSpec
		expectedErr    bool
		envVars        map[string]string
	}{
		{
			name: "When payload version is 4.18.0 it should return the expected deployment spec",
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-cluster",
					Namespace:   "clusters",
					Annotations: map[string]string{},
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						OpenStack: &hyperv1.OpenStackPlatformSpec{},
					},
					InfraID: "123",
				},
			},
			payloadVersion: ptr.To(semver.MustParse("4.18.0")),
			expectedSpec:   buildDeploymentSpec(defaultArgs),
			expectedErr:    false,
			envVars:        map[string]string{},
		},
		{
			name: "When payload version is 4.19.0 it should return the expected deployment spec with ORC",
			hcluster: &hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-cluster",
					Namespace:   "clusters",
					Annotations: map[string]string{},
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						OpenStack: &hyperv1.OpenStackPlatformSpec{},
					},
					InfraID: "123",
				},
			},
			payloadVersion: ptr.To(semver.MustParse("4.19.0")),
			expectedSpec: buildDeploymentSpec(defaultArgs, corev1.Container{
				Name:            "orc-manager",
				Image:           "orc-image",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Command:         []string{"/manager"},
				Args: []string{
					"--namespace=$(MY_NAMESPACE)",
					"--leader-elect",
					"--health-probe-bind-address=:8081",
					"--zap-log-level=4",
				},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false),
					Capabilities: &corev1.Capabilities{
						Drop: []corev1.Capability{
							"ALL",
						},
					},
				},
				LivenessProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						HTTPGet: &corev1.HTTPGetAction{
							Path: "/healthz",
							Port: intstr.FromInt(8081),
						},
					},
					InitialDelaySeconds: 15,
					PeriodSeconds:       20,
				},
				ReadinessProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						HTTPGet: &corev1.HTTPGetAction{
							Path: "/readyz",
							Port: intstr.FromInt(8081),
						},
					},
					InitialDelaySeconds: 5,
					PeriodSeconds:       10,
				},
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("500m"),
						corev1.ResourceMemory: resource.MustParse("128Mi"),
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("10m"),
						corev1.ResourceMemory: resource.MustParse("64Mi"),
					},
				},
				Env: []corev1.EnvVar{
					{
						Name: "MY_NAMESPACE",
						ValueFrom: &corev1.EnvVarSource{
							FieldRef: &corev1.ObjectFieldSelector{
								FieldPath: "metadata.namespace",
							},
						},
					},
				},
			}),
			expectedErr: false,
			envVars:     map[string]string{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.envVars {
				os.Setenv(k, v)
				defer os.Unsetenv(k)
			}

			openStack := OpenStack{
				capiProviderImage: "capi-provider-image",
				orcImage:          "orc-image",
				payloadVersion:    tc.payloadVersion,
			}
			result, err := openStack.CAPIProviderDeploymentSpec(tc.hcluster, nil)
			if tc.expectedErr {
				if err == nil {
					t.Errorf("expected error but got none")
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				if diff := cmp.Diff(tc.expectedSpec, result); diff != "" {
					t.Errorf("reconciled CAPO Provider DeploymentSpec differs from expected spec: %s", diff)
				}
			}
		})
	}
}

func buildOpenStackHostedControlPlane(tlsProfile *configv1.TLSSecurityProfile) *hyperv1.HostedControlPlane {
	return &hyperv1.HostedControlPlane{
		Spec: hyperv1.HostedControlPlaneSpec{
			Configuration: &hyperv1.ClusterConfiguration{
				APIServer: &configv1.APIServerSpec{
					TLSSecurityProfile: tlsProfile,
				},
			},
		},
	}
}

func TestCAPIProviderDeploymentSpecWithTLS(t *testing.T) {
	defaultArgs := []string{
		"--namespace=$(MY_NAMESPACE)",
		"--leader-elect",
		"--v=2",
		"--skip-crd-migration-phases=StorageVersionMigration",
		"--skip-crd-migration-phases=CleanupManagedFields",
	}

	customTLSProfile := &configv1.TLSSecurityProfile{
		Type: configv1.TLSProfileCustomType,
		Custom: &configv1.CustomTLSProfile{
			TLSProfileSpec: configv1.TLSProfileSpec{
				MinTLSVersion: configv1.VersionTLS12,
				Ciphers: []string{
					"ECDHE-ECDSA-AES128-GCM-SHA256",
					"ECDHE-RSA-AES128-GCM-SHA256",
				},
			},
		},
	}

	testCases := []struct {
		name           string
		hcp            *hyperv1.HostedControlPlane
		payloadVersion *semver.Version
		expectedArgs   []string
	}{
		{
			name:           "When HostedControlPlane is nil it should not append TLS args",
			payloadVersion: ptr.To(semver.MustParse("4.23.0")),
			expectedArgs:   defaultArgs,
		},
		{
			name: "When version is 4.22 and HCP has TLS profile it should not append TLS args",
			hcp: buildOpenStackHostedControlPlane(&configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileModernType,
			}),
			payloadVersion: ptr.To(semver.MustParse("4.22.0")),
			expectedArgs:   defaultArgs,
		},
		{
			name: "When version is 4.23 and HCP has Modern TLS profile it should append min-version only",
			hcp: buildOpenStackHostedControlPlane(&configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileModernType,
			}),
			payloadVersion: ptr.To(semver.MustParse("4.23.0")),
			expectedArgs: append(
				defaultArgs,
				"--tls-min-version=VersionTLS13",
			),
		},
		{
			name:           "When version is 5.0 and HCP has custom TLS profile it should append custom TLS args",
			hcp:            buildOpenStackHostedControlPlane(customTLSProfile),
			payloadVersion: ptr.To(semver.MustParse("5.0.0")),
			expectedArgs: append(
				defaultArgs,
				"--tls-min-version=VersionTLS12",
				"--tls-cipher-suites=TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
			),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			platform := OpenStack{
				capiProviderImage: "test-capi-image",
				orcImage:          "test-orc-image",
				payloadVersion:    tc.payloadVersion,
			}
			spec, err := platform.CAPIProviderDeploymentSpec(&hyperv1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{},
				},
				Spec: hyperv1.HostedClusterSpec{
					Platform: hyperv1.PlatformSpec{
						OpenStack: &hyperv1.OpenStackPlatformSpec{},
					},
				},
			}, tc.hcp)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if spec == nil {
				t.Fatal("expected deployment spec, got nil")
			}
			if len(spec.Template.Spec.Containers) == 0 {
				t.Fatal("expected at least 1 container, got 0")
			}

			var managerContainer *corev1.Container
			for i := range spec.Template.Spec.Containers {
				if spec.Template.Spec.Containers[i].Name == "manager" {
					managerContainer = &spec.Template.Spec.Containers[i]
					break
				}
			}
			if managerContainer == nil {
				t.Fatal("manager container not found")
			}

			if diff := cmp.Diff(managerContainer.Args, tc.expectedArgs); diff != "" {
				t.Errorf("args differ (-got +want):\n%s", diff)
			}
		})
	}
}
