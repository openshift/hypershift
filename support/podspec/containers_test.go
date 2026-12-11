package podspec

import (
	"testing"

	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	"github.com/google/go-cmp/cmp"
)

func TestFindContainer(t *testing.T) {
	t.Parallel()
	containers := []corev1.Container{
		{Name: "first"},
		{Name: "second"},
		{Name: "third"},
	}

	t.Run("When the container exists, it should return a pointer to it", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		result := FindContainer("second", containers)
		g.Expect(result).ToNot(BeNil())
		g.Expect(result.Name).To(Equal("second"))
	})

	t.Run("When the container does not exist, it should return nil", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		g.Expect(FindContainer("nonexistent", containers)).To(BeNil())
	})

	t.Run("When the slice is empty, it should return nil", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		g.Expect(FindContainer("any", nil)).To(BeNil())
	})
}

func TestFindEnvVar(t *testing.T) {
	t.Parallel()
	envVars := []corev1.EnvVar{
		{Name: "FOO", Value: "bar"},
		{Name: "BAZ", Value: "qux"},
	}

	t.Run("When the env var exists, it should return a pointer to it", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		result := FindEnvVar("BAZ", envVars)
		g.Expect(result).ToNot(BeNil())
		g.Expect(result.Value).To(Equal("qux"))
	})

	t.Run("When the env var does not exist, it should return nil", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		g.Expect(FindEnvVar("MISSING", envVars)).To(BeNil())
	})

	t.Run("When the slice is empty, it should return nil", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		g.Expect(FindEnvVar("FOO", nil)).To(BeNil())
	})
}

func TestFindVolume(t *testing.T) {
	t.Parallel()
	volumes := []corev1.Volume{
		{Name: "config"},
		{Name: "certs"},
	}

	t.Run("When the volume exists, it should return a pointer to it", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		result := FindVolume("certs", volumes)
		g.Expect(result).ToNot(BeNil())
		g.Expect(result.Name).To(Equal("certs"))
	})

	t.Run("When the volume does not exist, it should return nil", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		g.Expect(FindVolume("missing", volumes)).To(BeNil())
	})

	t.Run("When the slice is empty, it should return nil", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		g.Expect(FindVolume("any", nil)).To(BeNil())
	})
}

func TestFindVolumeMount(t *testing.T) {
	t.Parallel()
	mounts := []corev1.VolumeMount{
		{Name: "data", MountPath: "/data"},
		{Name: "config", MountPath: "/etc/config"},
	}

	t.Run("When the volume mount exists, it should return a pointer to it", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		result := FindVolumeMount("config", mounts)
		g.Expect(result).ToNot(BeNil())
		g.Expect(result.MountPath).To(Equal("/etc/config"))
	})

	t.Run("When the volume mount does not exist, it should return nil", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		g.Expect(FindVolumeMount("missing", mounts)).To(BeNil())
	})

	t.Run("When the slice is empty, it should return nil", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		g.Expect(FindVolumeMount("any", nil)).To(BeNil())
	})
}

func TestIsPodReady(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name     string
		pod      *corev1.Pod
		expected bool
	}{
		{
			name:     "When pod is nil, it should return false",
			pod:      nil,
			expected: false,
		},
		{
			name: "When pod has Ready=True, it should return true",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{{
						Type:   corev1.PodReady,
						Status: corev1.ConditionTrue,
					}},
				},
			},
			expected: true,
		},
		{
			name: "When pod has Ready=False, it should return false",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{{
						Type:   corev1.PodReady,
						Status: corev1.ConditionFalse,
					}},
				},
			},
			expected: false,
		},
		{
			name: "When pod has no Ready condition, it should return false",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{{
						Type:   corev1.PodInitialized,
						Status: corev1.ConditionTrue,
					}},
				},
			},
			expected: false,
		},
		{
			name: "When pod has no conditions, it should return false",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{},
			},
			expected: false,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			g.Expect(IsPodReady(testCase.pod)).To(Equal(testCase.expected))
		})
	}
}

func TestContainerPort(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name         string
		pod          *corev1.Pod
		portName     string
		defaultPort  int32
		expectedPort int32
	}{
		{
			name: "When named port is found it should return the container port",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Ports: []corev1.ContainerPort{{
							Name:          "client",
							ContainerPort: 6443,
						}},
					}},
				},
			},
			portName:     "client",
			defaultPort:  8443,
			expectedPort: 6443,
		},
		{
			name: "When named port is missing it should return the default port",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Ports: []corev1.ContainerPort{{
							Name:          "metrics",
							ContainerPort: 9090,
						}},
					}},
				},
			},
			portName:     "client",
			defaultPort:  6443,
			expectedPort: 6443,
		},
		{
			name: "When container has no ports it should return the default port",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "kube-apiserver",
					}},
				},
			},
			portName:     "client",
			defaultPort:  6443,
			expectedPort: 6443,
		},
		{
			name: "When port is in a non-first container it should return the container port",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "sidecar",
							Ports: []corev1.ContainerPort{{
								Name:          "metrics",
								ContainerPort: 9090,
							}},
						},
						{
							Name: "kube-apiserver",
							Ports: []corev1.ContainerPort{{
								Name:          "client",
								ContainerPort: 7443,
							}},
						},
					},
				},
			},
			portName:     "client",
			defaultPort:  6443,
			expectedPort: 7443,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			g.Expect(ContainerPort(testCase.pod, testCase.portName, testCase.defaultPort)).To(Equal(testCase.expectedPort))
		})
	}
}

func TestEnforceRestrictedSecurityContextToContainers(t *testing.T) {
	tests := []struct {
		name     string
		podSpec  *corev1.PodSpec
		expected *corev1.PodSpec
	}{
		{
			name: "When container has no security context, it should apply restricted security context",
			podSpec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "test-container",
						Image: "test-image",
					},
				},
			},

			expected: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "test-container",
						Image: "test-image",
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							RunAsNonRoot:             ptr.To(true),
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{"ALL"},
							},
						},
					},
				},
			},
		},
		{
			name: "When container has NET_BIND_SERVICE capability, it should preserve it while applying restricted context",
			podSpec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "haproxy",
						Image: "haproxy-image",
						SecurityContext: &corev1.SecurityContext{
							Capabilities: &corev1.Capabilities{
								Add: []corev1.Capability{"NET_BIND_SERVICE"},
							},
						},
					},
					{
						Name:  "other-container",
						Image: "other-image",
					},
				},
			},
			expected: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "haproxy",
						Image: "haproxy-image",
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							RunAsNonRoot:             ptr.To(true),
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{"ALL"},
								Add:  []corev1.Capability{"NET_BIND_SERVICE"},
							},
						},
					},
					{
						Name:  "other-container",
						Image: "other-image",
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							RunAsNonRoot:             ptr.To(true),
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{"ALL"},
							},
						},
					},
				},
			},
		},
		{
			name: "When pod has init containers, it should apply restricted security context to all containers",
			podSpec: &corev1.PodSpec{
				InitContainers: []corev1.Container{
					{
						Name:  "init-container",
						Image: "init-image",
					},
				},
				Containers: []corev1.Container{
					{
						Name:  "main-container",
						Image: "main-image",
					},
				},
			},

			expected: &corev1.PodSpec{
				InitContainers: []corev1.Container{
					{
						Name:  "init-container",
						Image: "init-image",
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							RunAsNonRoot:             ptr.To(true),
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{"ALL"},
							},
						},
					},
				},
				Containers: []corev1.Container{
					{
						Name:  "main-container",
						Image: "main-image",
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							RunAsNonRoot:             ptr.To(true),
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{"ALL"},
							},
						},
					},
				},
			},
		},
		{
			name: "When container has existing RunAsUser, it should preserve it while applying restricted context",
			podSpec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "test-container",
						Image: "test-image",
						SecurityContext: &corev1.SecurityContext{
							RunAsUser: ptr.To[int64](1001),
						},
					},
				},
			},

			expected: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "test-container",
						Image: "test-image",
						SecurityContext: &corev1.SecurityContext{
							RunAsUser:                ptr.To[int64](1001),
							AllowPrivilegeEscalation: ptr.To(false),
							RunAsNonRoot:             ptr.To(true),
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{"ALL"},
							},
						},
					},
				},
			},
		},
		{
			name: "When multiple containers have different capabilities, it should preserve each container's capabilities",
			podSpec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "haproxy",
						Image: "haproxy-image",
						SecurityContext: &corev1.SecurityContext{
							Capabilities: &corev1.Capabilities{
								Add: []corev1.Capability{"NET_BIND_SERVICE"},
							},
						},
					},
					{
						Name:  "router",
						Image: "router-image",
						SecurityContext: &corev1.SecurityContext{
							Capabilities: &corev1.Capabilities{
								Add: []corev1.Capability{"NET_BIND_SERVICE"},
							},
						},
					},
					{
						Name:  "normal-container",
						Image: "normal-image",
					},
				},
			},
			expected: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "haproxy",
						Image: "haproxy-image",
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							RunAsNonRoot:             ptr.To(true),
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{"ALL"},
								Add:  []corev1.Capability{"NET_BIND_SERVICE"},
							},
						},
					},
					{
						Name:  "router",
						Image: "router-image",
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							RunAsNonRoot:             ptr.To(true),
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{"ALL"},
								Add:  []corev1.Capability{"NET_BIND_SERVICE"},
							},
						},
					},
					{
						Name:  "normal-container",
						Image: "normal-image",
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							RunAsNonRoot:             ptr.To(true),
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{"ALL"},
							},
						},
					},
				},
			},
		},
		{
			name: "When AllowPrivilegeEscalation is true, it should override to false",
			podSpec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "test-container",
						Image: "test-image",
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(true),
							RunAsUser:                ptr.To[int64](1001),
						},
					},
				},
			},

			expected: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "test-container",
						Image: "test-image",
						SecurityContext: &corev1.SecurityContext{
							RunAsUser:                ptr.To[int64](1001),
							AllowPrivilegeEscalation: ptr.To(false),
							RunAsNonRoot:             ptr.To(true),
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{"ALL"},
							},
						},
					},
				},
			},
		},
		{
			name: "When RunAsNonRoot is false, it should override to true",
			podSpec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "test-container",
						Image: "test-image",
						SecurityContext: &corev1.SecurityContext{
							RunAsNonRoot: ptr.To(false),
							RunAsUser:    ptr.To[int64](1001),
						},
					},
				},
			},

			expected: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "test-container",
						Image: "test-image",
						SecurityContext: &corev1.SecurityContext{
							RunAsUser:                ptr.To[int64](1001),
							AllowPrivilegeEscalation: ptr.To(false),
							RunAsNonRoot:             ptr.To(true),
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{"ALL"},
							},
						},
					},
				},
			},
		},
		{
			name: "When container has existing add capabilities and drop capabilities, it should preserve add and override drop to ALL",
			podSpec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "test-container",
						Image: "test-image",
						SecurityContext: &corev1.SecurityContext{
							Capabilities: &corev1.Capabilities{
								Add:  []corev1.Capability{"NET_BIND_SERVICE"},
								Drop: []corev1.Capability{"CHOWN"},
							},
						},
					},
				},
			},

			expected: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "test-container",
						Image: "test-image",
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							RunAsNonRoot:             ptr.To(true),
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{"ALL"},
								Add:  []corev1.Capability{"NET_BIND_SERVICE"},
							},
						},
					},
				},
			},
		},
		{
			name: "When pod spec has no containers, it should make no changes",
			podSpec: &corev1.PodSpec{
				Containers: []corev1.Container{},
			},

			expected: &corev1.PodSpec{
				Containers: []corev1.Container{},
			},
		},
		{
			name: "When container has nil security context, it should apply restricted security context",
			podSpec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:            "test-container",
						Image:           "test-image",
						SecurityContext: nil,
					},
				},
			},

			expected: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "test-container",
						Image: "test-image",
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							RunAsNonRoot:             ptr.To(true),
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{"ALL"},
							},
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := EnforceRestrictedSecurityContextToContainers(tt.podSpec)
			if err != nil {
				t.Errorf("EnforceRestrictedSecurityContextToContainers() unexpected error: %v", err)
			}
			if diff := cmp.Diff(tt.expected, tt.podSpec); diff != "" {
				t.Errorf("EnforceRestrictedSecurityContextToContainers() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestEnforceRestrictedSecurityContextToContainers_InvalidCapabilities(t *testing.T) {
	tests := []struct {
		name          string
		podSpec       *corev1.PodSpec
		expectedError string
	}{
		{
			name: "When container has SYS_ADMIN capability, it should return an error",
			podSpec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "bad-container",
						Image: "bad-image",
						SecurityContext: &corev1.SecurityContext{
							Capabilities: &corev1.Capabilities{
								Add: []corev1.Capability{"SYS_ADMIN"},
							},
						},
					},
				},
			},
			expectedError: `container "bad-container": capability "SYS_ADMIN" is not allowed by restricted pod security standards (only NET_BIND_SERVICE is permitted)`,
		},
		{
			name: "When container has NET_ADMIN capability, it should return an error",
			podSpec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "network-container",
						Image: "network-image",
						SecurityContext: &corev1.SecurityContext{
							Capabilities: &corev1.Capabilities{
								Add: []corev1.Capability{"NET_ADMIN"},
							},
						},
					},
				},
			},
			expectedError: `container "network-container": capability "NET_ADMIN" is not allowed by restricted pod security standards (only NET_BIND_SERVICE is permitted)`,
		},
		{
			name: "When init container has SYS_MODULE capability, it should return an error",
			podSpec: &corev1.PodSpec{
				InitContainers: []corev1.Container{
					{
						Name:  "bad-init-container",
						Image: "bad-init-image",
						SecurityContext: &corev1.SecurityContext{
							Capabilities: &corev1.Capabilities{
								Add: []corev1.Capability{"SYS_MODULE"},
							},
						},
					},
				},
			},
			expectedError: `container "bad-init-container": capability "SYS_MODULE" is not allowed by restricted pod security standards (only NET_BIND_SERVICE is permitted)`,
		},
		{
			name: "When container has multiple capabilities including invalid ones, it should return an error",
			podSpec: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "multi-cap-container",
						Image: "multi-cap-image",
						SecurityContext: &corev1.SecurityContext{
							Capabilities: &corev1.Capabilities{
								Add: []corev1.Capability{"NET_BIND_SERVICE", "SYS_ADMIN"},
							},
						},
					},
				},
			},
			expectedError: `container "multi-cap-container": capability "SYS_ADMIN" is not allowed by restricted pod security standards (only NET_BIND_SERVICE is permitted)`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := EnforceRestrictedSecurityContextToContainers(tt.podSpec)
			if err == nil {
				t.Errorf("EnforceRestrictedSecurityContextToContainers() expected error but got none")
				return
			}
			if err.Error() != tt.expectedError {
				t.Errorf("EnforceRestrictedSecurityContextToContainers() error = %q, want %q", err.Error(), tt.expectedError)
			}
		})
	}
}

func TestKASReadinessCheckContainer(t *testing.T) {
	t.Parallel()

	const kasLivezURL = "https://kube-apiserver:6443/livez"
	container := KASReadinessCheckContainer(kasLivezURL)

	t.Run("When the container is built, it should exec curl directly from the readiness probe", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		g.Expect(container.ReadinessProbe).ToNot(BeNil())
		g.Expect(container.ReadinessProbe.Exec).ToNot(BeNil())

		// On probe timeout the runtime kills only the process it forked. If that is a
		// shell, its curl child is orphaned onto PID 1, which never reaps it, and the
		// zombie pins a seccomp BPF filter until the node's memlock limit is exhausted.
		probeCommand := container.ReadinessProbe.Exec.Command
		g.Expect(probeCommand).ToNot(BeEmpty())
		g.Expect(probeCommand[0]).To(Equal("curl"))
		g.Expect(probeCommand).To(ContainElement(kasLivezURL))
	})
}

func TestAvailabilityProber(t *testing.T) {
	t.Parallel()

	t.Run("When InsertAfter matches an existing initContainer, it should place availability-prober immediately after it idempotently", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		podSpec := &corev1.PodSpec{
			InitContainers: []corev1.Container{
				{Name: "prepare-payload", Image: "cli"},
				{Name: "other-init", Image: "cli"},
			},
		}

		opts := WithOptions(&AvailabilityProberOpts{
			KubeconfigVolumeName: "kubeconfig",
			InsertAfter:          "prepare-payload",
		})
		AvailabilityProber("https://kube-apiserver:6443", "cpo-image", podSpec, opts)
		g.Expect(podSpec.InitContainers).To(HaveLen(3))
		g.Expect(podSpec.InitContainers[0].Name).To(Equal("prepare-payload"))
		g.Expect(podSpec.InitContainers[1].Name).To(Equal("availability-prober"))
		g.Expect(podSpec.InitContainers[2].Name).To(Equal("other-init"))

		// Calling again must be idempotent and not duplicate availability-prober.
		AvailabilityProber("https://kube-apiserver:6443", "cpo-image", podSpec, opts)
		g.Expect(podSpec.InitContainers).To(HaveLen(3))
		g.Expect(podSpec.InitContainers[0].Name).To(Equal("prepare-payload"))
		g.Expect(podSpec.InitContainers[1].Name).To(Equal("availability-prober"))
		g.Expect(podSpec.InitContainers[2].Name).To(Equal("other-init"))
	})

	t.Run("When InsertAfter does not match any initContainer, it should place availability-prober at index 0", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		podSpec := &corev1.PodSpec{
			InitContainers: []corev1.Container{
				{Name: "other-init", Image: "cli"},
			},
		}

		AvailabilityProber("https://kube-apiserver:6443", "cpo-image", podSpec, WithOptions(&AvailabilityProberOpts{
			InsertAfter: "missing-init",
		}))
		g.Expect(podSpec.InitContainers).To(HaveLen(2))
		g.Expect(podSpec.InitContainers[0].Name).To(Equal("availability-prober"))
		g.Expect(podSpec.InitContainers[1].Name).To(Equal("other-init"))
	})
}
