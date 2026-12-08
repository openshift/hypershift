package controlplanecomponent

import (
	"sort"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/imageprovider"
	"github.com/openshift/hypershift/support/config"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	runtime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	fuzz "github.com/google/gofuzz"
)

func cmVolume(name string) corev1.Volume {
	return corev1.Volume{
		Name: name,
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: name,
				},
			},
		},
	}
}

func secretVolume(name string) corev1.Volume {
	return corev1.Volume{
		Name: name,
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName: name,
			},
		},
	}
}

func emptyDirVolume(name string) corev1.Volume {
	return corev1.Volume{
		Name: name,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	}
}

type projectedVolumeBuilder struct {
	v corev1.Volume
}

func (b *projectedVolumeBuilder) volume() corev1.Volume {
	return b.v
}

func (b *projectedVolumeBuilder) withSecrets(secretNames ...string) *projectedVolumeBuilder {
	for _, name := range secretNames {
		b.v.VolumeSource.Projected.Sources = append(b.v.VolumeSource.Projected.Sources, corev1.VolumeProjection{
			Secret: &corev1.SecretProjection{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: name,
				},
			},
		})
	}
	return b
}

func (b *projectedVolumeBuilder) withConfigMaps(cmNames ...string) *projectedVolumeBuilder {
	for _, name := range cmNames {
		b.v.VolumeSource.Projected.Sources = append(b.v.VolumeSource.Projected.Sources, corev1.VolumeProjection{
			ConfigMap: &corev1.ConfigMapProjection{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: name,
				},
			},
		})
	}
	return b
}

func (b *projectedVolumeBuilder) withDownardAPI(fields ...string) *projectedVolumeBuilder {
	for _, field := range fields {
		b.v.VolumeSource.Projected.Sources = append(b.v.VolumeSource.Projected.Sources, corev1.VolumeProjection{
			DownwardAPI: &corev1.DownwardAPIProjection{
				Items: []corev1.DownwardAPIVolumeFile{
					{
						Path: field,
						FieldRef: &corev1.ObjectFieldSelector{
							APIVersion: "v1",
							FieldPath:  field,
						},
					},
				},
			},
		})
	}
	return b
}

func projectedVolume(volumeName string) *projectedVolumeBuilder {
	return &projectedVolumeBuilder{
		v: corev1.Volume{
			Name: volumeName,
			VolumeSource: corev1.VolumeSource{
				Projected: &corev1.ProjectedVolumeSource{},
			},
		},
	}
}

func TestPodConfigMapNames(t *testing.T) {
	tests := []struct {
		name    string
		podSpec corev1.PodSpec
		exclude []string
		expect  []string
	}{
		{
			name: "volumes",
			podSpec: corev1.PodSpec{
				Volumes: []corev1.Volume{cmVolume("cm1"), secretVolume("s1"), cmVolume("cm2"), emptyDirVolume("e1")},
			},
			expect: []string{"cm1", "cm2"},
		},
		{
			name: "projected",
			podSpec: corev1.PodSpec{
				Volumes: []corev1.Volume{
					projectedVolume("proj1").
						withConfigMaps("pcm1", "pcm2").
						withSecrets("ps1", "ps2").
						withDownardAPI("f1", "f2").volume(),
					secretVolume("s1")},
			},
			expect: []string{"pcm1", "pcm2"},
		},
		{
			name: "volumes and projected",
			podSpec: corev1.PodSpec{
				Volumes: []corev1.Volume{cmVolume("cm1"), cmVolume("cm2"),
					projectedVolume("proj1").
						withConfigMaps("pcm3").
						withSecrets("ps2").volume(),
					projectedVolume("proj2").
						withConfigMaps("pcm4").
						withSecrets("ps3").volume(),
					secretVolume("s1")},
			},
			expect: []string{"cm1", "cm2", "pcm3", "pcm4"},
		},
		{
			name: "volumes and projected with exclusions",
			podSpec: corev1.PodSpec{
				Volumes: []corev1.Volume{cmVolume("cm1"), cmVolume("cm2"),
					projectedVolume("proj1").
						withConfigMaps("pcm3").
						withSecrets("ps2").volume(),
					projectedVolume("proj2").
						withConfigMaps("pcm4").
						withSecrets("ps3").volume(),
					secretVolume("s1")},
			},
			exclude: []string{"cm2"},
			expect:  []string{"cm1", "pcm3", "pcm4"},
		},
		{
			name: "volumes with global exclusions",
			podSpec: corev1.PodSpec{
				Volumes: []corev1.Volume{
					cmVolume("client-ca"),
					cmVolume("external-oidc-webhook-auth-config"),
					cmVolume("included-config"),
				},
			},
			exclude: configMapsToExcludeFromHash,
			expect:  []string{"included-config"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			result := podConfigMapNames(&test.podSpec, test.exclude)
			sort.StringSlice(result).Sort()
			sort.StringSlice(test.expect).Sort()
			g.Expect(result).To(Equal(test.expect))
		})
	}
}

func TestPodSecretNames(t *testing.T) {
	tests := []struct {
		name    string
		podSpec corev1.PodSpec
		expect  []string
	}{
		{
			name: "volumes",
			podSpec: corev1.PodSpec{
				Volumes: []corev1.Volume{cmVolume("cm1"), secretVolume("s1"), secretVolume("s2"), emptyDirVolume("e3")},
			},
			expect: []string{"s1", "s2"},
		},
		{
			name: "projected",
			podSpec: corev1.PodSpec{
				Volumes: []corev1.Volume{
					projectedVolume("pcms1").
						withConfigMaps("pcm1").
						withSecrets("ps1").volume(),
					projectedVolume("pcms2").
						withConfigMaps("pcm2").
						withSecrets("ps2").
						withDownardAPI("f1").volume(),
					cmVolume("cm1"),
				},
			},
			expect: []string{"ps2", "ps1"},
		},
		{
			name: "volumes and projected",
			podSpec: corev1.PodSpec{
				Volumes: []corev1.Volume{secretVolume("s1"), secretVolume("s2"),
					projectedVolume("pss").withSecrets("ps3").volume(),
					projectedVolume("pss2").withSecrets("ps4").withConfigMaps("pcm1").volume(),
					cmVolume("cm1"),
				},
			},
			expect: []string{"s1", "s2", "ps3", "ps4"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			result := podSecretNames(&test.podSpec)
			sort.StringSlice(result).Sort()
			sort.StringSlice(test.expect).Sort()
			g.Expect(result).To(Equal(test.expect))
		})
	}
}

func TestComputeResourceHashConsistency(t *testing.T) {
	g := NewGomegaWithT(t)
	for range 10 {
		hashValue := ""
		secretData, configMapData := generateResources()
		for range 100 {
			result, err := computeResourceHash(_resourceKeys(secretData), _resourceKeys(configMapData),
				func(name string) (*corev1.Secret, error) {
					return secretData[name].DeepCopy(), nil
				},
				func(name string) (*corev1.ConfigMap, error) {
					return configMapData[name].DeepCopy(), nil
				})
			g.Expect(err).ToNot(HaveOccurred())
			if hashValue == "" {
				hashValue = result
			} else {
				g.Expect(result).To(Equal(hashValue), "Hash value must remain the same for the same data")
			}
		}
	}
}

func TestApplyWatchedResourcesAnnotation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		caBundle     string
		expectChange bool
	}{
		{
			name:     "When supplied credentials are unchanged, it should retain the config hash",
			caBundle: "supplied CA",
		},
		{
			name:         "When only the supplied etcd CA changes, it should update the config hash",
			caBundle:     "replacement CA",
			expectChange: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewGomegaWithT(t)
			scheme := runtime.NewScheme()
			g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Namespace: "clusters-test", Name: "etcd-client-tls"},
				Data: map[string][]byte{
					"etcd-client.crt":    []byte("supplied certificate"),
					"etcd-client.key":    []byte("supplied key"),
					"etcd-client-ca.crt": []byte("supplied CA"),
				},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
			g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(secret), secret)).To(Succeed())
			cpContext := ControlPlaneContext{
				Context: t.Context(),
				Client:  c,
				HCP:     &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Namespace: secret.Namespace}},
			}
			clientVolume := secretVolume(secret.Name)
			clientVolume.Name = "etcd-client-crt"
			caVolume := secretVolume(secret.Name)
			caVolume.Name = "etcd-ca"
			caVolume.Secret.Items = []corev1.KeyToPath{{Key: "etcd-client-ca.crt", Path: "ca.crt"}}
			podTemplate := &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Volumes: []corev1.Volume{clientVolume, caVolume}}}
			workload := &controlPlaneWorkload[*appsv1.Deployment]{}

			g.Expect(workload.applyWatchedResourcesAnnotation(cpContext, podTemplate)).To(Succeed())
			before := podTemplate.Annotations["component.hypershift.openshift.io/config-hash"]
			g.Expect(before).NotTo(BeEmpty())
			secret.Data["etcd-client-ca.crt"] = []byte(tc.caBundle)
			g.Expect(c.Update(t.Context(), secret)).To(Succeed())
			g.Expect(workload.applyWatchedResourcesAnnotation(cpContext, podTemplate)).To(Succeed())
			after := podTemplate.Annotations["component.hypershift.openshift.io/config-hash"]
			if tc.expectChange {
				g.Expect(after).NotTo(Equal(before))
			} else {
				g.Expect(after).To(Equal(before))
			}

			singleVolumeTemplate := &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Volumes: []corev1.Volume{clientVolume}}}
			g.Expect(workload.applyWatchedResourcesAnnotation(cpContext, singleVolumeTemplate)).To(Succeed())
			g.Expect(after).To(Equal(singleVolumeTemplate.Annotations["component.hypershift.openshift.io/config-hash"]), "client and CA volumes must not hash the same Secret twice")
		})
	}
}

func TestEnforceVolumesDefaultMode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		source       corev1.VolumeSource
		expectedMode int32
	}{
		{
			name:         "When a Secret volume has no mode, it should use standard Secret permissions",
			source:       corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "etcd-client-tls"}},
			expectedMode: 0640,
		},
		{
			name: "When an etcd CA Secret volume has a custom mode, it should enforce standard Secret permissions and preserve the projection",
			source: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName:  "etcd-client-tls",
				DefaultMode: ptr.To[int32](0644),
				Items:       []corev1.KeyToPath{{Key: "etcd-client-ca.crt", Path: "ca.crt"}},
			}},
			expectedMode: 0640,
		},
		{
			name: "When an etcd CA ConfigMap volume has a custom mode, it should enforce standard ConfigMap permissions",
			source: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "etcd-ca"},
				DefaultMode:          ptr.To[int32](0600),
			}},
			expectedMode: 0644,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			podSpec := &corev1.PodSpec{Volumes: []corev1.Volume{{Name: "etcd-ca", VolumeSource: tc.source}}}
			expected := podSpec.DeepCopy()
			if expected.Volumes[0].Secret != nil {
				expected.Volumes[0].Secret.DefaultMode = ptr.To(tc.expectedMode)
			} else {
				expected.Volumes[0].ConfigMap.DefaultMode = ptr.To(tc.expectedMode)
			}

			enforceVolumesDefaultMode(podSpec)
			g.Expect(podSpec).To(Equal(expected))
		})
	}
}

func _resourceKeys[T client.Object](resources map[string]T) []string {
	result := make([]string, 0, len(resources))
	for k := range resources {
		result = append(result, k)
	}
	return result
}

func generateResources() (map[string]*corev1.Secret, map[string]*corev1.ConfigMap) {
	f := fuzz.New()
	secrets := map[string]*corev1.Secret{}
	for range 10 {
		secret := &corev1.Secret{}
		f.Fuzz(secret)
		secrets[secret.Name] = secret
	}
	configMaps := map[string]*corev1.ConfigMap{}
	for range 10 {
		cm := &corev1.ConfigMap{}
		f.Fuzz(cm)
		configMaps[cm.Name] = cm
	}
	return secrets, configMaps
}

func TestSetControlPlaneIsolationNodeFailureTolerations(t *testing.T) {
	// expectNotReady and expectUnreachable capture the presence of the short default
	// NoExecute toleration per taint key. They are separate because a user override for
	// one key suppresses only that key's default, leaving the other key's default intact.
	tests := []struct {
		name              string
		componentName     string
		hcpTolerations    []corev1.Toleration
		expectNotReady    bool
		expectUnreachable bool
		// expectSeconds is the TolerationSeconds the default(s) should carry when present.
		expectSeconds int64
	}{
		{
			name:              "When component is API-critical, it should get default short NoExecute tolerations",
			componentName:     "kube-apiserver",
			expectNotReady:    true,
			expectUnreachable: true,
			expectSeconds:     defaultNodeFailureTolerationSeconds,
		},
		{
			name:              "When component is etcd, it should get longer NoExecute tolerations",
			componentName:     "etcd",
			expectNotReady:    true,
			expectUnreachable: true,
			expectSeconds:     etcdNodeFailureTolerationSeconds,
		},
		{
			name:              "When component is neither API-critical nor etcd, it should not get short NoExecute tolerations",
			componentName:     "kube-controller-manager",
			expectNotReady:    false,
			expectUnreachable: false,
		},
		{
			name:          "When a user sets a not-ready NoExecute toleration, it should suppress only the not-ready default",
			componentName: "kube-apiserver",
			hcpTolerations: []corev1.Toleration{
				{
					Key:               corev1.TaintNodeNotReady,
					Operator:          corev1.TolerationOpExists,
					Effect:            corev1.TaintEffectNoExecute,
					TolerationSeconds: ptr.To[int64](120),
				},
			},
			expectNotReady:    false,
			expectUnreachable: true,
			expectSeconds:     defaultNodeFailureTolerationSeconds,
		},
		{
			name:          "When a user sets an unreachable NoExecute toleration, it should suppress only the unreachable default",
			componentName: "kube-apiserver",
			hcpTolerations: []corev1.Toleration{
				{
					Key:               corev1.TaintNodeUnreachable,
					Operator:          corev1.TolerationOpExists,
					Effect:            corev1.TaintEffectNoExecute,
					TolerationSeconds: ptr.To[int64](60),
				},
			},
			expectNotReady:    true,
			expectUnreachable: false,
			expectSeconds:     defaultNodeFailureTolerationSeconds,
		},
		{
			name:          "When a user sets a NoSchedule toleration on the same key, it should not suppress the NoExecute default",
			componentName: "kube-apiserver",
			hcpTolerations: []corev1.Toleration{
				{
					Key:      corev1.TaintNodeNotReady,
					Operator: corev1.TolerationOpExists,
					Effect:   corev1.TaintEffectNoSchedule,
				},
			},
			expectNotReady:    true,
			expectUnreachable: true,
			expectSeconds:     defaultNodeFailureTolerationSeconds,
		},
		{
			// An Operator=Equal toleration with a non-empty value does NOT tolerate the
			// empty-valued node-failure taint, so it must not suppress our default.
			name:          "When a user sets an Equal NoExecute toleration with a non-empty value, it should not suppress the default",
			componentName: "kube-apiserver",
			hcpTolerations: []corev1.Toleration{
				{
					Key:               corev1.TaintNodeNotReady,
					Operator:          corev1.TolerationOpEqual,
					Value:             "true",
					Effect:            corev1.TaintEffectNoExecute,
					TolerationSeconds: ptr.To[int64](120),
				},
			},
			expectNotReady:    true,
			expectUnreachable: true,
			expectSeconds:     defaultNodeFailureTolerationSeconds,
		},
		{
			// An empty Effect matches all effects (including NoExecute), so an Exists
			// toleration for the key tolerates the taint and suppresses that key's default.
			name:          "When a user sets an empty-effect Exists toleration for not-ready, it should suppress only the not-ready default",
			componentName: "kube-apiserver",
			hcpTolerations: []corev1.Toleration{
				{
					Key:      corev1.TaintNodeNotReady,
					Operator: corev1.TolerationOpExists,
				},
			},
			expectNotReady:    false,
			expectUnreachable: true,
			expectSeconds:     defaultNodeFailureTolerationSeconds,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			g := NewGomegaWithT(t)

			workload := &controlPlaneWorkload[*appsv1.Deployment]{
				name:             test.componentName,
				workloadProvider: &deploymentProvider{},
				ComponentOptions: &testComponent{},
			}

			hcp := &hyperv1.HostedControlPlane{}
			hcp.Spec.Tolerations = test.hcpTolerations

			podTemplate := &corev1.PodTemplateSpec{}
			workload.setControlPlaneIsolation(podTemplate, hcp)

			hasNotReady := false
			hasUnreachable := false
			for _, tol := range podTemplate.Spec.Tolerations {
				if tol.Effect != corev1.TaintEffectNoExecute {
					continue
				}
				if tol.TolerationSeconds == nil || *tol.TolerationSeconds != test.expectSeconds {
					continue
				}
				switch tol.Key {
				case corev1.TaintNodeNotReady:
					hasNotReady = true
				case corev1.TaintNodeUnreachable:
					hasUnreachable = true
				}
			}

			g.Expect(hasNotReady).To(Equal(test.expectNotReady),
				"unexpected presence of default not-ready NoExecute toleration")
			g.Expect(hasUnreachable).To(Equal(test.expectUnreachable),
				"unexpected presence of default unreachable NoExecute toleration")

			// User tolerations are always passed through unfiltered.
			for _, expected := range test.hcpTolerations {
				g.Expect(podTemplate.Spec.Tolerations).To(ContainElement(expected),
					"user toleration should be passed through unfiltered")
			}
		})
	}
}

func TestControlPlaneIsolationTolerations(t *testing.T) {
	t.Run("When given a hosted control plane namespace, it should tolerate the control plane and that cluster's NoSchedule taints", func(t *testing.T) {
		g := NewGomegaWithT(t)

		g.Expect(ControlPlaneIsolationTolerations("clusters-example")).To(Equal([]corev1.Toleration{
			{
				Key:      "hypershift.openshift.io/control-plane",
				Operator: corev1.TolerationOpEqual,
				Value:    "true",
				Effect:   corev1.TaintEffectNoSchedule,
			},
			{
				Key:      "hypershift.openshift.io/cluster",
				Operator: corev1.TolerationOpEqual,
				Value:    "clusters-example",
				Effect:   corev1.TaintEffectNoSchedule,
			},
		}))
	})
}

func TestApplyRequestsOverrides(t *testing.T) {
	tests := []struct {
		name                   string
		annotations            map[string]string
		containers             []corev1.Container
		initContainers         []corev1.Container
		expectedContainers     []corev1.Container
		expectedInitContainers []corev1.Container
	}{
		{
			name: "When overriding cpu and memory it should only update requests",
			annotations: map[string]string{
				"resource-request-override.hypershift.openshift.io/router.router": "cpu=500m,memory=1Gi",
			},
			containers: []corev1.Container{
				{
					Name: "router",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("100m"),
							corev1.ResourceMemory: resource.MustParse("256Mi"),
						},
					},
				},
			},
			expectedContainers: []corev1.Container{
				{
					Name: "router",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("500m"),
							corev1.ResourceMemory: resource.MustParse("1Gi"),
						},
					},
				},
			},
		},
		{
			name: "When overriding aro.openshift.io/swift-nic it should set both requests and limits",
			annotations: map[string]string{
				"resource-request-override.hypershift.openshift.io/router.router": "aro.openshift.io/swift-nic=1",
			},
			containers: []corev1.Container{
				{
					Name: "router",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{},
					},
				},
			},
			expectedContainers: []corev1.Container{
				{
					Name: "router",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							aroSwiftNICResource: resource.MustParse("1"),
						},
						Limits: corev1.ResourceList{
							aroSwiftNICResource: resource.MustParse("1"),
						},
					},
				},
			},
		},
		{
			name: "When overriding mixed resources it should set limits only for swift-nic",
			annotations: map[string]string{
				"resource-request-override.hypershift.openshift.io/router.router": "cpu=500m,aro.openshift.io/swift-nic=1",
			},
			containers: []corev1.Container{
				{
					Name: "router",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("100m"),
						},
					},
				},
			},
			expectedContainers: []corev1.Container{
				{
					Name: "router",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:  resource.MustParse("500m"),
							aroSwiftNICResource: resource.MustParse("1"),
						},
						Limits: corev1.ResourceList{
							aroSwiftNICResource: resource.MustParse("1"),
						},
					},
				},
			},
		},
		{
			name: "When overriding an init container with swift-nic it should set both requests and limits",
			annotations: map[string]string{
				"resource-request-override.hypershift.openshift.io/router.init-router": "aro.openshift.io/swift-nic=2",
			},
			initContainers: []corev1.Container{
				{
					Name: "init-router",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{},
					},
				},
			},
			expectedInitContainers: []corev1.Container{
				{
					Name: "init-router",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							aroSwiftNICResource: resource.MustParse("2"),
						},
						Limits: corev1.ResourceList{
							aroSwiftNICResource: resource.MustParse("2"),
						},
					},
				},
			},
		},
		{
			name: "When overriding a container with nil resource requests it should initialize the map and apply overrides",
			annotations: map[string]string{
				"resource-request-override.hypershift.openshift.io/router.router": "cpu=500m,memory=1Gi",
			},
			containers: []corev1.Container{
				{
					Name: "router",
				},
			},
			expectedContainers: []corev1.Container{
				{
					Name: "router",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("500m"),
							corev1.ResourceMemory: resource.MustParse("1Gi"),
						},
					},
				},
			},
		},
		{
			name: "When overriding an init container with nil resource requests it should initialize the map and apply overrides",
			annotations: map[string]string{
				"resource-request-override.hypershift.openshift.io/router.wait-for-etcd": "aro.openshift.io/swift-nic=1",
			},
			initContainers: []corev1.Container{
				{
					Name: "wait-for-etcd",
				},
			},
			expectedInitContainers: []corev1.Container{
				{
					Name: "wait-for-etcd",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							aroSwiftNICResource: resource.MustParse("1"),
						},
						Limits: corev1.ResourceList{
							aroSwiftNICResource: resource.MustParse("1"),
						},
					},
				},
			},
		},
		{
			name: "When overriding mixed containers and init-containers with nil and non-nil resources it should handle both",
			annotations: map[string]string{
				"resource-request-override.hypershift.openshift.io/router.router":       "cpu=500m,memory=1Gi",
				"resource-request-override.hypershift.openshift.io/router.sidecar":      "cpu=100m",
				"resource-request-override.hypershift.openshift.io/router.init-router":  "cpu=200m",
				"resource-request-override.hypershift.openshift.io/router.wait-for-dns": "aro.openshift.io/swift-nic=1",
			},
			containers: []corev1.Container{
				{
					Name: "router",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("100m"),
						},
					},
				},
				{
					Name: "sidecar",
				},
			},
			initContainers: []corev1.Container{
				{
					Name: "init-router",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("50m"),
						},
					},
				},
				{
					Name: "wait-for-dns",
				},
			},
			expectedContainers: []corev1.Container{
				{
					Name: "router",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("500m"),
							corev1.ResourceMemory: resource.MustParse("1Gi"),
						},
					},
				},
				{
					Name: "sidecar",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("100m"),
						},
					},
				},
			},
			expectedInitContainers: []corev1.Container{
				{
					Name: "init-router",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("200m"),
						},
					},
				},
				{
					Name: "wait-for-dns",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							aroSwiftNICResource: resource.MustParse("1"),
						},
						Limits: corev1.ResourceList{
							aroSwiftNICResource: resource.MustParse("1"),
						},
					},
				},
			},
		},
		{
			name: "When annotation targets a different deployment it should not apply overrides",
			annotations: map[string]string{
				"resource-request-override.hypershift.openshift.io/kube-apiserver.kube-apiserver": "cpu=500m",
			},
			containers: []corev1.Container{
				{
					Name: "router",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("100m"),
						},
					},
				},
			},
			expectedContainers: []corev1.Container{
				{
					Name: "router",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("100m"),
						},
					},
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			workload := &controlPlaneWorkload[*appsv1.Deployment]{
				name:             "router",
				workloadProvider: &deploymentProvider{},
				ComponentOptions: &testComponent{},
			}
			hcp := &hyperv1.HostedControlPlane{}
			hcp.Annotations = test.annotations

			podTemplate := &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers:     test.containers,
					InitContainers: test.initContainers,
				},
			}

			workload.applyRequestsOverrides(podTemplate, hcp)

			if test.expectedContainers != nil {
				g.Expect(podTemplate.Spec.Containers).To(Equal(test.expectedContainers))
			}
			if test.expectedInitContainers != nil {
				g.Expect(podTemplate.Spec.InitContainers).To(Equal(test.expectedInitContainers))
			}
		})
	}
}

func TestApplyNonOvercommitableResourceLimits(t *testing.T) {
	tests := []struct {
		name           string
		overrides      corev1.ResourceList
		existingLimits corev1.ResourceList
		expectedLimits corev1.ResourceList
	}{
		{
			name: "When overriding aro.openshift.io/swift-nic it should set the limit to the same value",
			overrides: corev1.ResourceList{
				aroSwiftNICResource: resource.MustParse("1"),
			},
			expectedLimits: corev1.ResourceList{
				aroSwiftNICResource: resource.MustParse("1"),
			},
		},
		{
			name: "When overriding standard resources it should not set limits",
			overrides: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("500m"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
			},
			expectedLimits: nil,
		},
		{
			name: "When overriding a mix of standard and swift-nic resources it should only set limits for swift-nic",
			overrides: corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("500m"),
				aroSwiftNICResource: resource.MustParse("2"),
			},
			existingLimits: corev1.ResourceList{
				corev1.ResourceMemory: resource.MustParse("2Gi"),
			},
			expectedLimits: corev1.ResourceList{
				corev1.ResourceMemory: resource.MustParse("2Gi"),
				aroSwiftNICResource:   resource.MustParse("2"),
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			container := &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: test.existingLimits,
				},
			}
			applyNonOvercommitableResourceLimits(container, test.overrides)
			g.Expect(container.Resources.Limits).To(Equal(test.expectedLimits))
		})
	}
}

func TestSetDefaultOptions(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := hyperv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add hyperv1 to scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add appsv1 to scheme: %v", err)
	}

	t.Run("When SetDefaultSecurityContext is true it should set RunAsUser and FSGroup", func(t *testing.T) {
		t.Parallel()
		g := NewGomegaWithT(t)

		workload := &controlPlaneWorkload[*appsv1.StatefulSet]{
			name:             "etcd",
			workloadProvider: &statefulSetProvider{},
			ComponentOptions: &testComponent{},
		}
		workloadObject := &appsv1.StatefulSet{}

		err := workload.setDefaultOptions(ControlPlaneContext{
			HCP:                       &hyperv1.HostedControlPlane{},
			SetDefaultSecurityContext: true,
			DefaultSecurityContextUID: int64(1002),
			Client:                    fake.NewClientBuilder().WithScheme(scheme).Build(),
		}, workloadObject, nil)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(workloadObject.Spec.Template.Spec.SecurityContext.RunAsUser).To(Equal(ptr.To(int64(1002))))
		g.Expect(workloadObject.Spec.Template.Spec.SecurityContext.FSGroup).To(Equal(ptr.To(int64(1002))))
	})

	releaseProvider := imageprovider.NewFromImages(map[string]string{
		"hyperkube": "quay.io/test/hyperkube:latest",
	})

	resourceTests := []struct {
		name               string
		annotations        map[string]string
		containerResources corev1.ResourceRequirements
		existingResources  map[string]corev1.ResourceRequirements
		expectedResources  corev1.ResourceRequirements
	}{
		{
			name: "When existing resources have both requests and limits it should fully preserve them",
			containerResources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
			},
			existingResources: map[string]corev1.ResourceRequirements{
				"kube-apiserver": {
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("200m"),
						corev1.ResourceMemory: resource.MustParse("1700Mi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("2"),
						corev1.ResourceMemory: resource.MustParse("4Gi"),
					},
				},
			},
			expectedResources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("200m"),
					corev1.ResourceMemory: resource.MustParse("1700Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("4Gi"),
				},
			},
		},
		{
			name: "When no existing resources are set it should keep the manifest defaults",
			containerResources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
			},
			existingResources: nil,
			expectedResources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
			},
		},
	}

	for _, test := range resourceTests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			g := NewGomegaWithT(t)

			workload := &controlPlaneWorkload[*appsv1.Deployment]{
				name:             "kube-apiserver",
				workloadProvider: &deploymentProvider{},
				ComponentOptions: &testComponent{},
			}

			deployment := &appsv1.Deployment{
				Spec: appsv1.DeploymentSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name:      "kube-apiserver",
									Image:     "hyperkube",
									Resources: test.containerResources,
								},
							},
						},
					},
				},
			}

			hcp := &hyperv1.HostedControlPlane{}
			hcp.Annotations = test.annotations

			err := workload.setDefaultOptions(ControlPlaneContext{
				HCP:                  hcp,
				Client:               fake.NewClientBuilder().WithScheme(scheme).Build(),
				ReleaseImageProvider: releaseProvider,
			}, deployment, test.existingResources)
			g.Expect(err).NotTo(HaveOccurred())

			g.Expect(deployment.Spec.Template.Spec.Containers[0].Resources).To(Equal(test.expectedResources))
		})
	}

	annotationTests := []struct {
		name           string
		hcpAnnotations map[string]string
		expectSet      bool
	}{
		{
			name: "When HCP has RestartDateAnnotation it should propagate it to the pod template",
			hcpAnnotations: map[string]string{
				hyperv1.RestartDateAnnotation: "2024-01-15T12:00:00Z",
			},
			expectSet: true,
		},
		{
			name:      "When HCP has no RestartDateAnnotation it should not set it on the pod template",
			expectSet: false,
		},
	}

	for _, test := range annotationTests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			g := NewGomegaWithT(t)

			workload := &controlPlaneWorkload[*appsv1.Deployment]{
				name:             "kube-apiserver",
				workloadProvider: &deploymentProvider{},
				ComponentOptions: &testComponent{},
			}
			deployment := &appsv1.Deployment{
				Spec: appsv1.DeploymentSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{Name: "kube-apiserver", Image: "hyperkube"},
							},
						},
					},
				},
			}
			hcp := &hyperv1.HostedControlPlane{}
			hcp.Annotations = test.hcpAnnotations

			err := workload.setDefaultOptions(ControlPlaneContext{
				HCP:                  hcp,
				Client:               fake.NewClientBuilder().WithScheme(scheme).Build(),
				ReleaseImageProvider: releaseProvider,
			}, deployment, nil)
			g.Expect(err).NotTo(HaveOccurred())

			if test.expectSet {
				g.Expect(deployment.Spec.Template.Annotations).To(HaveKeyWithValue(
					hyperv1.RestartDateAnnotation, test.hcpAnnotations[hyperv1.RestartDateAnnotation]))
			} else {
				g.Expect(deployment.Spec.Template.Annotations).NotTo(HaveKey(hyperv1.RestartDateAnnotation))
			}
		})
	}
}

type operatorLabelOwnershipTestComponent struct{}

func (*operatorLabelOwnershipTestComponent) IsRequestServing() bool {
	return true
}

func (*operatorLabelOwnershipTestComponent) MultiZoneSpread() bool {
	return false
}

func (*operatorLabelOwnershipTestComponent) NeedsManagementKASAccess() bool {
	return true
}

func TestControlPlaneWorkload_SetLabels(t *testing.T) {
	tests := []struct {
		name                 string
		componentOptions     ComponentOptions
		initialLabels        map[string]string
		expectedKASLabel     string
		expectedRequestLabel string
	}{
		{
			name:                 "When the component needs management KAS access it should retain operator labels",
			componentOptions:     &operatorLabelOwnershipTestComponent{},
			initialLabels:        map[string]string{"team": "operator", "app": "operator", "control-plane": "operator", "k8s-app": "operator", "olm.catalogSource": "operator", "infrastructure.openshift.io/cloud-controller-manager": "operator", "kubernetes.azure.com/pod-network-instance": "operator", config.NeedMetricsServerAccessLabel: "operator", colocationLabelKey: "operator", ManagedByLabel: "operator"},
			expectedKASLabel:     "true",
			expectedRequestLabel: "true",
		},
		{
			name:                 "When the component does not need management KAS access it should remove stale selector labels",
			componentOptions:     &testComponent{},
			initialLabels:        map[string]string{"team": "operator", "app": "operator", "control-plane": "operator", "k8s-app": "operator", "olm.catalogSource": "operator", "infrastructure.openshift.io/cloud-controller-manager": "operator", "kubernetes.azure.com/pod-network-instance": "operator", config.NeedManagementKASAccessLabel: "stale", config.NeedMetricsServerAccessLabel: "operator", hyperv1.RequestServingComponentLabel: "stale", colocationLabelKey: "operator", ManagedByLabel: "operator"},
			expectedKASLabel:     "",
			expectedRequestLabel: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			workload := &controlPlaneWorkload[*appsv1.Deployment]{
				name:             "test-component",
				workloadProvider: &deploymentProvider{},
				ComponentOptions: tt.componentOptions,
			}
			podTemplate := &corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: tt.initialLabels}}
			hcp := &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Labels: map[string]string{
						"team":              "platform",
						"app":               "attacker",
						"control-plane":     "attacker",
						"name":              "attacker",
						"k8s-app":           "attacker",
						"olm.catalogSource": "attacker",
						"infrastructure.openshift.io/cloud-controller-manager": "attacker",
						"kubernetes.azure.com/pod-network-instance":            "attacker",
						config.NeedManagementKASAccessLabel:                    "false",
						config.NeedMetricsServerAccessLabel:                    "attacker",
						hyperv1.ControlPlaneComponentLabel:                     "attacker",
						hyperv1.RequestServingComponentLabel:                   "false",
						colocationLabelKey:                                     "attacker",
						ManagedByLabel:                                         "attacker",
						"not/a valid key":                                      "attacker",
						"invalid-value":                                        "attacker/value",
					},
				},
			}

			workload.setLabels(podTemplate, hcp)

			g.Expect(podTemplate.Labels).To(HaveKeyWithValue("team", "platform"))
			g.Expect(podTemplate.Labels).To(HaveKeyWithValue("app", "operator"))
			g.Expect(podTemplate.Labels).To(HaveKeyWithValue("control-plane", "operator"))
			g.Expect(podTemplate.Labels).To(HaveKeyWithValue("k8s-app", "operator"))
			g.Expect(podTemplate.Labels).To(HaveKeyWithValue("olm.catalogSource", "operator"))
			g.Expect(podTemplate.Labels).To(HaveKeyWithValue("infrastructure.openshift.io/cloud-controller-manager", "operator"))
			// The router sets the Swift pod network instance before user labels are
			// merged; a user-supplied value must never override it.
			g.Expect(podTemplate.Labels).To(HaveKeyWithValue("kubernetes.azure.com/pod-network-instance", "operator"))
			g.Expect(podTemplate.Labels).To(HaveKeyWithValue(hyperv1.ControlPlaneComponentLabel, "test-component"))
			if tt.expectedKASLabel == "" {
				g.Expect(podTemplate.Labels).NotTo(HaveKey("hypershift.openshift.io/need-management-kas-access"))
			} else {
				g.Expect(podTemplate.Labels).To(HaveKeyWithValue("hypershift.openshift.io/need-management-kas-access", tt.expectedKASLabel))
			}
			if tt.expectedRequestLabel == "" {
				g.Expect(podTemplate.Labels).NotTo(HaveKey(hyperv1.RequestServingComponentLabel))
			} else {
				g.Expect(podTemplate.Labels).To(HaveKeyWithValue(hyperv1.RequestServingComponentLabel, tt.expectedRequestLabel))
			}
			g.Expect(podTemplate.Labels).To(HaveKeyWithValue(config.NeedMetricsServerAccessLabel, "operator"))
			g.Expect(podTemplate.Labels).To(HaveKeyWithValue(colocationLabelKey, "operator"))
			g.Expect(podTemplate.Labels).To(HaveKeyWithValue(ManagedByLabel, "operator"))
			g.Expect(podTemplate.Labels).NotTo(HaveKey("not/a valid key"))
			g.Expect(podTemplate.Labels).NotTo(HaveKey("invalid-value"))
		})
	}
}
