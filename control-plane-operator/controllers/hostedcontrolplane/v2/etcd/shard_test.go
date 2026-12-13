package etcd

import (
	"context"
	"errors"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/api/util/ipnet"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestEtcdShardInterface(t *testing.T) {
	t.Parallel()

	t.Run("IsRequestServing returns false", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		s := &etcdShard{}
		g.Expect(s.IsRequestServing()).To(BeFalse())
	})

	t.Run("MultiZoneSpread returns true", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		s := &etcdShard{}
		g.Expect(s.MultiZoneSpread()).To(BeTrue())
	})

	t.Run("NeedsManagementKASAccess reflects needsManagementKASAccess field", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		s := &etcdShard{needsManagementKASAccess: true}
		g.Expect(s.NeedsManagementKASAccess()).To(BeTrue())
		s2 := &etcdShard{needsManagementKASAccess: false}
		g.Expect(s2.NeedsManagementKASAccess()).To(BeFalse())
	})
}

func TestNewShardComponent(t *testing.T) {
	t.Parallel()

	t.Run("single replica shard does not need management KAS access", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		shard := hyperv1.ManagedEtcdShardSpec{Name: "test", Replicas: 1}
		c := NewShardComponent(shard)
		g.Expect(c).ToNot(BeNil())
	})

	t.Run("3 replica shard needs management KAS access", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		shard := hyperv1.ManagedEtcdShardSpec{Name: "ha-shard", Replicas: 3}
		c := NewShardComponent(shard)
		g.Expect(c).ToNot(BeNil())
	})
}

func TestEtcdTemplateData(t *testing.T) {
	t.Parallel()

	t.Run("When name is etcd, it should produce correct template data", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		data := etcdTemplateData("etcd")
		g.Expect(data["Name"]).To(Equal("etcd"))
		g.Expect(data["ClientServiceName"]).To(Equal("etcd-client"))
		g.Expect(data["DiscoveryServiceName"]).To(Equal("etcd-discovery"))
	})

	t.Run("When name is a shard, it should produce correct template data", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		data := etcdTemplateData("etcd-events")
		g.Expect(data["Name"]).To(Equal("etcd-events"))
		g.Expect(data["ClientServiceName"]).To(Equal("etcd-client-events"))
		g.Expect(data["DiscoveryServiceName"]).To(Equal("etcd-discovery-events"))
	})
}

func TestAdaptShardStorage(t *testing.T) {
	t.Parallel()

	t.Run("PersistentVolume storage inherits from parent", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		storageClass := "fast-ssd"
		pvSize := resource.MustParse("16Gi")
		sts := &appsv1.StatefulSet{
			Spec: appsv1.StatefulSetSpec{
				VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
					{Spec: corev1.PersistentVolumeClaimSpec{}},
				},
			},
		}
		shard := hyperv1.ManagedEtcdShardSpec{
			Name: "test",
			Storage: hyperv1.ManagedEtcdShardStorageSpec{
				Type:             hyperv1.PersistentVolumeEtcdShardStorage,
				PersistentVolume: hyperv1.ManagedEtcdShardPersistentVolumeSpec{},
			},
		}
		hcp := &hyperv1.HostedControlPlane{
			Spec: hyperv1.HostedControlPlaneSpec{
				Etcd: hyperv1.EtcdSpec{
					Managed: &hyperv1.ManagedEtcdSpec{
						Storage: hyperv1.ManagedEtcdStorageSpec{
							PersistentVolume: &hyperv1.PersistentVolumeEtcdStorageSpec{
								StorageClassName: &storageClass,
								Size:             &pvSize,
							},
						},
					},
				},
			},
		}
		adaptShardStorage(sts, shard, hcp, nil)
		g.Expect(*sts.Spec.VolumeClaimTemplates[0].Spec.StorageClassName).To(Equal("fast-ssd"))
		g.Expect(sts.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[corev1.ResourceStorage]).To(Equal(pvSize))
	})

	t.Run("PersistentVolume storage overrides storageClassName per shard", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		parentClass := "slow"
		sts := &appsv1.StatefulSet{
			Spec: appsv1.StatefulSetSpec{
				VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
					{Spec: corev1.PersistentVolumeClaimSpec{}},
				},
			},
		}
		shard := hyperv1.ManagedEtcdShardSpec{
			Name: "test",
			Storage: hyperv1.ManagedEtcdShardStorageSpec{
				Type: hyperv1.PersistentVolumeEtcdShardStorage,
				PersistentVolume: hyperv1.ManagedEtcdShardPersistentVolumeSpec{
					StorageClassName: "fast",
				},
			},
		}
		hcp := &hyperv1.HostedControlPlane{
			Spec: hyperv1.HostedControlPlaneSpec{
				Etcd: hyperv1.EtcdSpec{
					Managed: &hyperv1.ManagedEtcdSpec{
						Storage: hyperv1.ManagedEtcdStorageSpec{
							PersistentVolume: &hyperv1.PersistentVolumeEtcdStorageSpec{
								StorageClassName: &parentClass,
							},
						},
					},
				},
			},
		}
		adaptShardStorage(sts, shard, hcp, nil)
		g.Expect(*sts.Spec.VolumeClaimTemplates[0].Spec.StorageClassName).To(Equal("fast"))
	})

	t.Run("EmptyDir storage replaces VolumeClaimTemplates with emptyDir volume", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		pvSize := resource.MustParse("8Gi")
		sts := &appsv1.StatefulSet{
			Spec: appsv1.StatefulSetSpec{
				VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
					{Spec: corev1.PersistentVolumeClaimSpec{}},
				},
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name: ComponentName,
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceMemory: resource.MustParse("256Mi"),
									},
								},
							},
						},
					},
				},
			},
		}
		shard := hyperv1.ManagedEtcdShardSpec{
			Name: "test",
			Storage: hyperv1.ManagedEtcdShardStorageSpec{
				Type: hyperv1.EmptyDirEtcdShardStorage,
			},
		}
		hcp := &hyperv1.HostedControlPlane{
			Spec: hyperv1.HostedControlPlaneSpec{
				Etcd: hyperv1.EtcdSpec{
					Managed: &hyperv1.ManagedEtcdSpec{
						Storage: hyperv1.ManagedEtcdStorageSpec{
							PersistentVolume: &hyperv1.PersistentVolumeEtcdStorageSpec{
								Size: &pvSize,
							},
						},
					},
				},
			},
		}
		adaptShardStorage(sts, shard, hcp, nil)
		g.Expect(sts.Spec.VolumeClaimTemplates).To(BeNil())
		// Should have a "data" emptyDir volume
		found := false
		for _, v := range sts.Spec.Template.Spec.Volumes {
			if v.Name == "data" {
				found = true
				g.Expect(v.EmptyDir).ToNot(BeNil())
				g.Expect(v.EmptyDir.Medium).To(Equal(corev1.StorageMediumMemory))
				g.Expect(v.EmptyDir.SizeLimit.String()).To(Equal("8Gi"))
			}
		}
		g.Expect(found).To(BeTrue())
		// Memory limit should be pvSize + 512Mi
		expectedMem := resource.MustParse("8704Mi") // 8Gi + 512Mi
		g.Expect(sts.Spec.Template.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory]).To(Equal(expectedMem))
	})

	t.Run("EmptyDir with no parent PV size uses default", func(t *testing.T) {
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
			},
		}
		shard := hyperv1.ManagedEtcdShardSpec{
			Name: "test",
			Storage: hyperv1.ManagedEtcdShardStorageSpec{
				Type: hyperv1.EmptyDirEtcdShardStorage,
			},
		}
		hcp := &hyperv1.HostedControlPlane{
			Spec: hyperv1.HostedControlPlaneSpec{
				Etcd: hyperv1.EtcdSpec{
					Managed: &hyperv1.ManagedEtcdSpec{
						Storage: hyperv1.ManagedEtcdStorageSpec{},
					},
				},
			},
		}
		adaptShardStorage(sts, shard, hcp, nil)
		found := false
		for _, v := range sts.Spec.Template.Spec.Volumes {
			if v.Name == "data" {
				found = true
				g.Expect(v.EmptyDir.SizeLimit.String()).To(Equal(hyperv1.DefaultPersistentVolumeEtcdStorageSize.String()))
			}
		}
		g.Expect(found).To(BeTrue())
	})

	t.Run("When an existing size limit is given for emptyDir, it should keep it for the volume and memory limit", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		sts := &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: ComponentName}},
		}}}}
		shard := hyperv1.ManagedEtcdShardSpec{Name: "events", Storage: hyperv1.ManagedEtcdShardStorageSpec{Type: hyperv1.EmptyDirEtcdShardStorage}}
		hcp := &hyperv1.HostedControlPlane{Spec: hyperv1.HostedControlPlaneSpec{Etcd: hyperv1.EtcdSpec{Managed: &hyperv1.ManagedEtcdSpec{
			Storage: hyperv1.ManagedEtcdStorageSpec{PersistentVolume: &hyperv1.PersistentVolumeEtcdStorageSpec{Size: ptr.To(resource.MustParse("32Gi"))}},
		}}}}

		adaptShardStorage(sts, shard, hcp, ptr.To(resource.MustParse("8Gi")))

		g.Expect(sts.Spec.Template.Spec.Volumes).To(HaveLen(1))
		g.Expect(sts.Spec.Template.Spec.Volumes[0].EmptyDir.SizeLimit.String()).To(Equal("8Gi"))
		g.Expect(sts.Spec.Template.Spec.Containers[0].Resources.Limits.Memory().String()).To(Equal("8704Mi"))
	})
}

func TestExistingDataSizeLimit(t *testing.T) {
	t.Parallel()

	statefulSet := func(volumes ...corev1.Volume) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "etcd-events", Namespace: "test-ns"},
			Spec:       appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Volumes: volumes}}},
		}
	}
	emptyDir := func(sizeLimit *resource.Quantity) corev1.Volume {
		return corev1.Volume{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: sizeLimit}}}
	}

	testCases := []struct {
		name     string
		objects  []client.Object
		getError error
		expected string
		wantErr  bool
	}{
		{name: "When the StatefulSet does not exist, it should return nil"},
		{name: "When the StatefulSet has a data emptyDir size limit, it should return it", objects: []client.Object{statefulSet(emptyDir(ptr.To(resource.MustParse("8Gi"))))}, expected: "8Gi"},
		{name: "When the data emptyDir has no size limit, it should return nil", objects: []client.Object{statefulSet(emptyDir(nil))}},
		{name: "When the StatefulSet has no data emptyDir, it should return nil", objects: []client.Object{statefulSet(corev1.Volume{Name: "cluster-state", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})}},
		{name: "When reading the StatefulSet fails, it should return an error", getError: errors.New("boom"), wantErr: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			c := fake.NewClientBuilder().WithObjects(tc.objects...).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if tc.getError != nil {
						return tc.getError
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
			cpContext := component.WorkloadContext{
				Context: t.Context(),
				Client:  c,
				HCP:     &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Namespace: "test-ns"}},
			}

			got, err := existingDataSizeLimit(cpContext, "etcd-events")

			if tc.wantErr {
				g.Expect(err).To(MatchError(tc.getError))
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			if tc.expected == "" {
				g.Expect(got).To(BeNil())
				return
			}
			g.Expect(got.String()).To(Equal(tc.expected))
		})
	}
}

func TestDataSizeLimit(t *testing.T) {
	t.Parallel()

	emptyDir := corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr.To(resource.MustParse("8Gi"))}}
	for _, tc := range []struct {
		name     string
		volume   corev1.Volume
		expected string
	}{
		{name: "When the data volume is an emptyDir, it should return its size limit", volume: corev1.Volume{Name: "data", VolumeSource: emptyDir}, expected: "8Gi"},
		{name: "When another volume is an emptyDir, it should return nil", volume: corev1.Volume{Name: "cluster-state", VolumeSource: emptyDir}},
		{name: "When the data volume is not an emptyDir, it should return nil", volume: corev1.Volume{Name: "data"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			got := DataSizeLimit(&appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Volumes: []corev1.Volume{tc.volume}}}}})
			if tc.expected == "" {
				g.Expect(got).To(BeNil())
				return
			}
			g.Expect(got.String()).To(Equal(tc.expected))
		})
	}
}

func TestAdaptShardScheduling(t *testing.T) {
	t.Parallel()

	t.Run("sets node selector", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		sts := &appsv1.StatefulSet{
			Spec: appsv1.StatefulSetSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{},
				},
			},
		}
		shard := hyperv1.ManagedEtcdShardSpec{
			Scheduling: hyperv1.EtcdShardSchedulingSpec{
				NodeSelector: map[string]string{"disktype": "ssd"},
			},
		}
		adaptShardScheduling(sts, shard)
		g.Expect(sts.Spec.Template.Spec.NodeSelector).To(HaveKeyWithValue("disktype", "ssd"))
	})

	t.Run("appends tolerations", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		sts := &appsv1.StatefulSet{
			Spec: appsv1.StatefulSetSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Tolerations: []corev1.Toleration{
							{Key: "existing", Operator: corev1.TolerationOpExists},
						},
					},
				},
			},
		}
		shard := hyperv1.ManagedEtcdShardSpec{
			Scheduling: hyperv1.EtcdShardSchedulingSpec{
				Tolerations: []corev1.Toleration{
					{Key: "new-key", Operator: corev1.TolerationOpEqual, Value: "val"},
				},
			},
		}
		adaptShardScheduling(sts, shard)
		g.Expect(sts.Spec.Template.Spec.Tolerations).To(HaveLen(2))
	})

	t.Run("no-op when scheduling is empty", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		sts := &appsv1.StatefulSet{
			Spec: appsv1.StatefulSetSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{},
				},
			},
		}
		shard := hyperv1.ManagedEtcdShardSpec{}
		adaptShardScheduling(sts, shard)
		g.Expect(sts.Spec.Template.Spec.NodeSelector).To(BeNil())
		g.Expect(sts.Spec.Template.Spec.Tolerations).To(BeEmpty())
	})
}

func TestAdaptStatefulSetForShard(t *testing.T) {
	t.Parallel()

	t.Run("sets shard-specific labels, replicas, and TLS volumes", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		sts, err := assets.LoadStatefulSetManifestTemplated(ComponentName, etcdTemplateData("etcd-events"))
		g.Expect(err).NotTo(HaveOccurred())

		shard := hyperv1.ManagedEtcdShardSpec{
			Name:     "events",
			Replicas: 3,
			Storage: hyperv1.ManagedEtcdShardStorageSpec{
				Type: hyperv1.PersistentVolumeEtcdShardStorage,
			},
		}

		cpContext := component.WorkloadContext{
			HCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: "test-ns"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Networking: hyperv1.ClusterNetworking{
						ClusterNetwork: []hyperv1.ClusterNetworkEntry{
							{CIDR: mustParseCIDR("10.0.0.0/16")},
						},
					},
					ControllerAvailabilityPolicy: hyperv1.SingleReplica,
					Etcd: hyperv1.EtcdSpec{
						Managed: &hyperv1.ManagedEtcdSpec{
							Storage: hyperv1.ManagedEtcdStorageSpec{},
						},
					},
				},
			},
		}

		err = adaptStatefulSetForShard(cpContext, sts, shard)
		g.Expect(err).ToNot(HaveOccurred())

		// Labels
		g.Expect(sts.Spec.Selector.MatchLabels["app"]).To(Equal("etcd-events"))
		g.Expect(sts.Spec.Template.Labels["app"]).To(Equal("etcd-events"))

		containers := sts.Spec.Template.Spec.Containers
		container := podspec.FindContainer(ComponentName, containers)
		g.Expect(container).To(HaveField("Command", []string{"/bin/sh", "-c", etcdStartupScript}))
		g.Expect(podspec.FindEnvVar("ETCD_LISTEN_PEER_URLS", container.Env)).To(BeNil())
		g.Expect(podspec.FindEnvVar("ETCD_LISTEN_CLIENT_URLS", container.Env)).To(BeNil())
		g.Expect(podspec.FindEnvVar("ETCD_LISTEN_METRICS_URLS", container.Env)).To(HaveField("Value", "https://0.0.0.0:2382"))
		metrics := podspec.FindContainer("etcd-metrics", containers)
		g.Expect(metrics).To(HaveField("Args", ContainElements("--listen-addr=127.0.0.1:2383", "--metrics-addr=https://0.0.0.0:2381")))

		// Replicas
		g.Expect(*sts.Spec.Replicas).To(Equal(int32(3)))

		// Service name
		g.Expect(sts.Spec.ServiceName).To(Equal("etcd-discovery-events"))

		// TLS volumes
		for _, v := range sts.Spec.Template.Spec.Volumes {
			switch v.Name {
			case "peer-tls":
				g.Expect(v.Secret.SecretName).To(Equal("etcd-events-peer-tls"))
			case "server-tls":
				g.Expect(v.Secret.SecretName).To(Equal("etcd-events-server-tls"))
			case "client-tls":
				// client-tls should remain unchanged
				g.Expect(v.Secret.SecretName).To(Equal("etcd-client-tls"))
			}
		}
	})

	t.Run("When an emptyDir shard already exists and the spec size grows, it should keep the existing size", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		existing := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "etcd-events", Namespace: "test-ns"},
			Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Volumes: []corev1.Volume{{
				Name:         "data",
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr.To(resource.MustParse("8Gi"))}},
			}}}}},
		}
		cpContext := component.WorkloadContext{
			Context: t.Context(),
			Client:  fake.NewClientBuilder().WithObjects(existing).Build(),
			HCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: "test-ns"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Networking: hyperv1.ClusterNetworking{ClusterNetwork: []hyperv1.ClusterNetworkEntry{{CIDR: mustParseCIDR("10.0.0.0/16")}}},
					Etcd: hyperv1.EtcdSpec{Managed: &hyperv1.ManagedEtcdSpec{Storage: hyperv1.ManagedEtcdStorageSpec{
						PersistentVolume: &hyperv1.PersistentVolumeEtcdStorageSpec{Size: ptr.To(resource.MustParse("32Gi"))},
					}}},
				},
			},
		}
		sts := &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: ComponentName}},
		}}}}
		shard := hyperv1.ManagedEtcdShardSpec{Name: "events", Replicas: 1, Storage: hyperv1.ManagedEtcdShardStorageSpec{Type: hyperv1.EmptyDirEtcdShardStorage}}

		g.Expect(adaptStatefulSetForShard(cpContext, sts, shard)).To(Succeed())

		g.Expect(sts.Spec.Template.Spec.Volumes[0].EmptyDir.SizeLimit.String()).To(Equal("8Gi"))
		g.Expect(sts.Spec.Template.Spec.Containers[0].Resources.Limits.Memory().String()).To(Equal("8704Mi"))
	})

	t.Run("When the shard StorageClass changed after the component was created, it should render the current StorageClass", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		sts, err := assets.LoadStatefulSetManifestTemplated(ComponentName, etcdTemplateData("etcd-events"))
		g.Expect(err).NotTo(HaveOccurred())
		shardOn := func(class string) hyperv1.ManagedEtcdShardSpec {
			return hyperv1.ManagedEtcdShardSpec{Name: "events", Replicas: 3, Storage: hyperv1.ManagedEtcdShardStorageSpec{
				Type:             hyperv1.PersistentVolumeEtcdShardStorage,
				PersistentVolume: hyperv1.ManagedEtcdShardPersistentVolumeSpec{StorageClassName: class},
			}}
		}
		cpContext := component.WorkloadContext{
			HCP: &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{Namespace: "test-ns"},
				Spec: hyperv1.HostedControlPlaneSpec{
					Networking: hyperv1.ClusterNetworking{ClusterNetwork: []hyperv1.ClusterNetworkEntry{{CIDR: mustParseCIDR("10.0.0.0/16")}}},
					Etcd: hyperv1.EtcdSpec{Managed: &hyperv1.ManagedEtcdSpec{
						Storage: hyperv1.ManagedEtcdStorageSpec{PersistentVolume: &hyperv1.PersistentVolumeEtcdStorageSpec{StorageClassName: ptr.To("main")}},
						Shards:  []hyperv1.ManagedEtcdShardSpec{shardOn("fast")},
					}},
				},
			},
		}

		g.Expect(adaptStatefulSetForShard(cpContext, sts, shardOn("slow"))).To(Succeed())

		g.Expect(sts.Spec.VolumeClaimTemplates[0].Spec.StorageClassName).To(HaveValue(Equal("fast")))
	})
}

func TestAdaptStatefulSetForShard_IPv6WithDefrag(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	sts, err := assets.LoadStatefulSetManifestTemplated(ComponentName, etcdTemplateData("etcd-events"))
	g.Expect(err).NotTo(HaveOccurred())

	shard := hyperv1.ManagedEtcdShardSpec{
		Name:     "events",
		Replicas: 3,
		Storage: hyperv1.ManagedEtcdShardStorageSpec{
			Type: hyperv1.PersistentVolumeEtcdShardStorage,
		},
	}

	cpContext := component.WorkloadContext{
		HCP: &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Namespace: "test-ns"},
			Spec: hyperv1.HostedControlPlaneSpec{
				Networking: hyperv1.ClusterNetworking{
					ClusterNetwork: []hyperv1.ClusterNetworkEntry{
						{CIDR: mustParseCIDR("fd01::/48")},
					},
				},
				ControllerAvailabilityPolicy: hyperv1.HighlyAvailable,
				Etcd: hyperv1.EtcdSpec{
					Managed: &hyperv1.ManagedEtcdSpec{
						Storage: hyperv1.ManagedEtcdStorageSpec{},
					},
				},
			},
		},
	}

	err = adaptStatefulSetForShard(cpContext, sts, shard)
	g.Expect(err).ToNot(HaveOccurred())

	containers := sts.Spec.Template.Spec.Containers
	container := podspec.FindContainer(ComponentName, containers)
	g.Expect(container).To(HaveField("Command", []string{"/bin/sh", "-c", etcdStartupScript}))
	g.Expect(podspec.FindEnvVar("ETCD_LISTEN_PEER_URLS", container.Env)).To(BeNil())
	g.Expect(podspec.FindEnvVar("ETCD_LISTEN_CLIENT_URLS", container.Env)).To(BeNil())
	g.Expect(podspec.FindEnvVar("ETCD_LISTEN_METRICS_URLS", container.Env)).To(HaveField("Value", "https://[::]:2382"))
	metrics := podspec.FindContainer("etcd-metrics", containers)
	g.Expect(metrics).To(HaveField("Args", ContainElements("--listen-addr=[::1]:2383", "--metrics-addr=https://[::]:2381")))

	// HA shard with HighlyAvailable should get defrag container
	var hasDefrag bool
	for _, c := range sts.Spec.Template.Spec.Containers {
		if c.Name == "etcd-defrag" {
			hasDefrag = true
		}
	}
	g.Expect(hasDefrag).To(BeTrue())
}

// mustParseCIDR parses a CIDR string for test use.
func mustParseCIDR(cidr string) ipnet.IPNet {
	return *ipnet.MustParseCIDR(cidr)
}
