package assets

import (
	"slices"
	"testing"

	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestLoadDeploymentManifest(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		componentName string
		validate      func(g Gomega, deployment *appsv1.Deployment, err error)
	}{
		{
			name:          "When loading a valid deployment manifest, it should decode successfully",
			componentName: "aws-cloud-controller-manager",
			validate: func(g Gomega, deployment *appsv1.Deployment, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(deployment).ToNot(BeNil())
				g.Expect(deployment.Kind).To(Equal("Deployment"))
				g.Expect(deployment.Name).To(Equal("cloud-controller-manager"))
			},
		},
		{
			name:          "When component name does not exist, it should return an error",
			componentName: "nonexistent-component",
			validate: func(g Gomega, deployment *appsv1.Deployment, err error) {
				g.Expect(err).To(HaveOccurred())
				g.Expect(deployment).To(BeNil())
			},
		},
		{
			name:          "When loading the olm-operator deployment manifest, it should mount only the metrics client CA certificate",
			componentName: "olm-operator",
			validate: func(g Gomega, deployment *appsv1.Deployment, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				expectMetricsClientCAOnly(g, &deployment.Spec.Template.Spec, "olm-operator", "client-ca", "/client-ca")
				expectArgValue(g, &deployment.Spec.Template.Spec, "olm-operator", "--client-ca", "/client-ca/ca.crt")
			},
		},
		{
			name:          "When loading the catalog-operator deployment manifest, it should mount only the metrics client CA certificate",
			componentName: "catalog-operator",
			validate: func(g Gomega, deployment *appsv1.Deployment, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				expectMetricsClientCAOnly(g, &deployment.Spec.Template.Spec, "catalog-operator", "profile-collector", "/client-ca")
				expectArgValue(g, &deployment.Spec.Template.Spec, "catalog-operator", "--client-ca", "/client-ca/ca.crt")
			},
		},
		{
			name:          "When loading the cluster-node-tuning-operator deployment manifest, it should mount only the metrics client CA certificate",
			componentName: "cluster-node-tuning-operator",
			validate: func(g Gomega, deployment *appsv1.Deployment, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				expectMetricsClientCAOnly(g, &deployment.Spec.Template.Spec, "cluster-node-tuning-operator", "metrics-client-ca", "/tmp/metrics-client-ca")
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			deployment, err := LoadDeploymentManifest(tc.componentName)
			tc.validate(g, deployment, err)
		})
	}
}

func TestKonnectivityServerAuthenticatesAgents(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	deployment, err := LoadDeploymentManifest("kube-apiserver")
	if err != nil {
		t.Fatalf("failed to load kube-apiserver deployment manifest: %v", err)
	}
	if deployment == nil {
		t.Fatal("kube-apiserver deployment manifest is nil")
	}

	var konnectivityServer *corev1.Container
	for i := range deployment.Spec.Template.Spec.Containers {
		if deployment.Spec.Template.Spec.Containers[i].Name == "konnectivity-server" {
			konnectivityServer = &deployment.Spec.Template.Spec.Containers[i]
			break
		}
	}

	if konnectivityServer == nil {
		t.Fatal("konnectivity-server container not found")
	}

	clusterCAFlagIndex := slices.Index(konnectivityServer.Args, "--cluster-ca-cert")
	if clusterCAFlagIndex == -1 || clusterCAFlagIndex+1 >= len(konnectivityServer.Args) {
		t.Fatal("--cluster-ca-cert flag or its value not found")
	}
	g.Expect(konnectivityServer.Args[clusterCAFlagIndex+1]).To(Equal("/etc/konnectivity/ca/ca.crt"))
}

func TestLoadStatefulSetManifest(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		componentName string
		templateData  map[string]string
		validate      func(g Gomega, sts *appsv1.StatefulSet, err error)
	}{
		{
			name:          "When loading a templated statefulset manifest with Name=etcd, it should decode successfully",
			componentName: "etcd",
			templateData:  map[string]string{"Name": "etcd", "ClientServiceName": "etcd-client", "DiscoveryServiceName": "etcd-discovery"},
			validate: func(g Gomega, sts *appsv1.StatefulSet, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(sts).ToNot(BeNil())
				g.Expect(sts.Kind).To(Equal("StatefulSet"))
				g.Expect(sts.Name).To(Equal("etcd"))
				g.Expect(sts.Spec.Selector.MatchLabels["app"]).To(Equal("etcd"))
				g.Expect(sts.Spec.Template.Labels["app"]).To(Equal("etcd"))
				g.Expect(sts.Spec.ServiceName).To(Equal("etcd-discovery"))
			},
		},
		{
			name:          "When loading a templated statefulset manifest with shard name, it should produce shard-specific names",
			componentName: "etcd",
			templateData:  map[string]string{"Name": "etcd-events", "ClientServiceName": "etcd-client-events", "DiscoveryServiceName": "etcd-discovery-events"},
			validate: func(g Gomega, sts *appsv1.StatefulSet, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(sts).ToNot(BeNil())
				g.Expect(sts.Name).To(Equal("etcd-events"))
				g.Expect(sts.Spec.Selector.MatchLabels["app"]).To(Equal("etcd-events"))
				g.Expect(sts.Spec.Template.Labels["app"]).To(Equal("etcd-events"))
				g.Expect(sts.Spec.ServiceName).To(Equal("etcd-discovery-events"))
			},
		},
		{
			name:          "When component name does not exist, it should return an error",
			componentName: "nonexistent-component",
			validate: func(g Gomega, sts *appsv1.StatefulSet, err error) {
				g.Expect(err).To(HaveOccurred())
				g.Expect(sts).To(BeNil())
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			sts, err := LoadStatefulSetManifestTemplated(tc.componentName, tc.templateData)
			tc.validate(g, sts, err)
		})
	}
}

func TestLoadCronJobManifest(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		componentName string
		validate      func(g Gomega, cronJob *batchv1.CronJob, err error)
	}{
		{
			name:          "When loading a valid cronjob manifest, it should decode successfully",
			componentName: "olm-collect-profiles",
			validate: func(g Gomega, cronJob *batchv1.CronJob, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(cronJob).ToNot(BeNil())
				g.Expect(cronJob.Kind).To(Equal("CronJob"))
				g.Expect(cronJob.Name).To(Equal("olm-collect-profiles"))
			},
		},
		{
			name:          "When loading the olm-collect-profiles cronjob manifest, it should mount only its own client key pair",
			componentName: "olm-collect-profiles",
			validate: func(g Gomega, cronJob *batchv1.CronJob, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				podSpec := &cronJob.Spec.JobTemplate.Spec.Template.Spec
				for _, volume := range podSpec.Volumes {
					if volume.Secret != nil {
						g.Expect(volume.Secret.SecretName).ToNot(Equal("metrics-client"),
							"collect-profiles should not mount the metrics client secret")
					}
				}
				volume := findVolume(g, podSpec, "secret-volume")
				g.Expect(volume.Secret).ToNot(BeNil())
				g.Expect(volume.Secret.SecretName).To(Equal("olm-collect-profiles-client"))
				g.Expect(volume.Secret.Items).To(ConsistOf(
					corev1.KeyToPath{Key: corev1.TLSCertKey, Path: corev1.TLSCertKey},
					corev1.KeyToPath{Key: corev1.TLSPrivateKeyKey, Path: corev1.TLSPrivateKeyKey},
				))
				g.Expect(volume.Secret.Optional).To(HaveValue(BeTrue()),
					"a missing client certificate should skip profile collection rather than block the job pod")
				expectVolumeMount(g, podSpec, "collect-profiles", "secret-volume", "/var/run/secrets/serving-cert")
				expectArgValue(g, podSpec, "collect-profiles", "--cert-mount-path", "/var/run/secrets/serving-cert")
			},
		},
		{
			name:          "When component name does not exist, it should return an error",
			componentName: "nonexistent-component",
			validate: func(g Gomega, cronJob *batchv1.CronJob, err error) {
				g.Expect(err).To(HaveOccurred())
				g.Expect(cronJob).To(BeNil())
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			cronJob, err := LoadCronJobManifest(tc.componentName)
			tc.validate(g, cronJob, err)
		})
	}
}

func TestLoadJobManifest(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		componentName string
		validate      func(g Gomega, job *batchv1.Job, err error)
	}{
		{
			name:          "When loading a valid job manifest, it should decode successfully",
			componentName: "featuregate-generator",
			validate: func(g Gomega, job *batchv1.Job, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(job).ToNot(BeNil())
				g.Expect(job.Kind).To(Equal("Job"))
				g.Expect(job.Name).To(Equal("featuregate-generator"))
			},
		},
		{
			name:          "When component name does not exist, it should return an error",
			componentName: "nonexistent-component",
			validate: func(g Gomega, job *batchv1.Job, err error) {
				g.Expect(err).To(HaveOccurred())
				g.Expect(job).To(BeNil())
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			job, err := LoadJobManifest(tc.componentName)
			tc.validate(g, job, err)
		})
	}
}

func TestLoadManifest(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		componentName string
		fileName      string
		validate      func(g Gomega, obj client.Object, gvk *schema.GroupVersionKind, err error)
	}{
		{
			name:          "When loading a service manifest, it should decode successfully",
			componentName: "cluster-autoscaler",
			fileName:      "serviceaccount.yaml",
			validate: func(g Gomega, obj client.Object, gvk *schema.GroupVersionKind, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(obj).ToNot(BeNil())
				g.Expect(gvk).ToNot(BeNil())
				g.Expect(gvk.Kind).To(Equal("ServiceAccount"))
				sa, ok := obj.(*corev1.ServiceAccount)
				g.Expect(ok).To(BeTrue())
				g.Expect(sa.Name).To(Equal("cluster-autoscaler"))
			},
		},
		{
			name:          "When loading a role manifest, it should decode successfully",
			componentName: "cluster-autoscaler",
			fileName:      "role.yaml",
			validate: func(g Gomega, obj client.Object, gvk *schema.GroupVersionKind, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(obj).ToNot(BeNil())
				g.Expect(gvk).ToNot(BeNil())
				g.Expect(gvk.Kind).To(Equal("Role"))
			},
		},
		{
			name:          "When file does not exist, it should return an error",
			componentName: "cluster-autoscaler",
			fileName:      "nonexistent.yaml",
			validate: func(g Gomega, obj client.Object, gvk *schema.GroupVersionKind, err error) {
				g.Expect(err).To(HaveOccurred())
				g.Expect(obj).To(BeNil())
				g.Expect(gvk).To(BeNil())
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			obj, gvk, err := LoadManifest(tc.componentName, tc.fileName)
			tc.validate(g, obj, gvk, err)
		})
	}
}

func TestLoadManifestInto(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		componentName string
		fileName      string
		into          client.Object
		validate      func(g Gomega, obj client.Object, gvk *schema.GroupVersionKind, err error)
	}{
		{
			name:          "When loading into a pre-allocated ServiceAccount, it should populate the object",
			componentName: "cluster-autoscaler",
			fileName:      "serviceaccount.yaml",
			into:          &corev1.ServiceAccount{},
			validate: func(g Gomega, obj client.Object, gvk *schema.GroupVersionKind, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(obj).ToNot(BeNil())
				g.Expect(gvk).ToNot(BeNil())
				g.Expect(gvk.Kind).To(Equal("ServiceAccount"))
				sa, ok := obj.(*corev1.ServiceAccount)
				g.Expect(ok).To(BeTrue())
				g.Expect(sa.Name).To(Equal("cluster-autoscaler"))
			},
		},
		{
			name:          "When loading into nil, it should create a new object",
			componentName: "cluster-autoscaler",
			fileName:      "serviceaccount.yaml",
			into:          nil,
			validate: func(g Gomega, obj client.Object, gvk *schema.GroupVersionKind, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(obj).ToNot(BeNil())
				g.Expect(gvk).ToNot(BeNil())
				g.Expect(gvk.Kind).To(Equal("ServiceAccount"))
			},
		},
		{
			name:          "When file does not exist, it should return an error",
			componentName: "cluster-autoscaler",
			fileName:      "nonexistent.yaml",
			into:          &corev1.ServiceAccount{},
			validate: func(g Gomega, obj client.Object, gvk *schema.GroupVersionKind, err error) {
				g.Expect(err).To(HaveOccurred())
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			obj, gvk, err := LoadManifestInto(tc.componentName, tc.fileName, tc.into)
			tc.validate(g, obj, gvk, err)
		})
	}
}

func TestForEachManifest(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		componentName string
		validate      func(g Gomega, manifestNames []string, err error)
	}{
		{
			name:          "When iterating over cluster-autoscaler manifests, it should skip deployment and call action for others",
			componentName: "cluster-autoscaler",
			validate: func(g Gomega, manifestNames []string, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(manifestNames).To(ContainElement("serviceaccount.yaml"))
				g.Expect(manifestNames).To(ContainElement("role.yaml"))
				g.Expect(manifestNames).To(ContainElement("rolebinding.yaml"))
				g.Expect(manifestNames).To(ContainElement("podmonitor.yaml"))
				g.Expect(manifestNames).ToNot(ContainElement("deployment.yaml"))
			},
		},
		{
			name:          "When iterating over etcd manifests, it should skip statefulset and call action for others",
			componentName: "etcd",
			validate: func(g Gomega, manifestNames []string, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(manifestNames).To(ContainElement("service.yaml"))
				g.Expect(manifestNames).To(ContainElement("discovery-service.yaml"))
				g.Expect(manifestNames).ToNot(ContainElement("statefulset.yaml"))
			},
		},
		{
			name:          "When iterating over openshift-controller-manager manifests, it should skip deployment and call action for others",
			componentName: "openshift-controller-manager",
			validate: func(g Gomega, manifestNames []string, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(manifestNames).To(ContainElement("config.yaml"))
				g.Expect(manifestNames).To(ContainElement("service.yaml"))
				g.Expect(manifestNames).ToNot(ContainElement("deployment.yaml"))
			},
		},
		{
			name:          "When iterating over featuregate-generator manifests, it should skip job and call action for others",
			componentName: "featuregate-generator",
			validate: func(g Gomega, manifestNames []string, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				// featuregate-generator only has job.yaml, so no other manifests
				g.Expect(manifestNames).To(BeEmpty())
			},
		},
		{
			name:          "When component does not exist, it should return an error",
			componentName: "nonexistent-component",
			validate: func(g Gomega, manifestNames []string, err error) {
				g.Expect(err).To(HaveOccurred())
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			var manifestNames []string
			err := ForEachManifest(tc.componentName, func(manifestName string) error {
				manifestNames = append(manifestNames, manifestName)
				return nil
			})

			tc.validate(g, manifestNames, err)
		})
	}
}

func TestForEachManifestWithActionError(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	expectedErr := &testError{msg: "action failed"}

	err := ForEachManifest("cluster-autoscaler", func(manifestName string) error {
		if manifestName == "role.yaml" {
			return expectedErr
		}
		return nil
	})

	g.Expect(err).To(HaveOccurred())
	g.Expect(err).To(Equal(expectedErr))
}

type testError struct {
	msg string
}

func (e *testError) Error() string {
	return e.msg
}

func TestLoadManifestTemplated(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		componentName string
		fileName      string
		templateData  map[string]string
		validate      func(g Gomega, obj client.Object, gvk *schema.GroupVersionKind, err error)
	}{
		{
			name:          "When Name=etcd, it should render service.yaml to original hardcoded values",
			componentName: "etcd",
			fileName:      "service.yaml",
			templateData:  map[string]string{"Name": "etcd", "ClientServiceName": "etcd-client", "DiscoveryServiceName": "etcd-discovery"},
			validate: func(g Gomega, obj client.Object, gvk *schema.GroupVersionKind, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(obj.GetName()).To(Equal("etcd-client"))
				svc := obj.(*corev1.Service)
				g.Expect(svc.Labels["app"]).To(Equal("etcd"))
				g.Expect(svc.Spec.Selector["app"]).To(Equal("etcd"))
			},
		},
		{
			name:          "When Name=etcd-events, it should render service.yaml with shard-specific names",
			componentName: "etcd",
			fileName:      "service.yaml",
			templateData:  map[string]string{"Name": "etcd-events", "ClientServiceName": "etcd-client-events", "DiscoveryServiceName": "etcd-discovery-events"},
			validate: func(g Gomega, obj client.Object, gvk *schema.GroupVersionKind, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(obj.GetName()).To(Equal("etcd-client-events"))
				svc := obj.(*corev1.Service)
				g.Expect(svc.Labels["app"]).To(Equal("etcd-events"))
				g.Expect(svc.Spec.Selector["app"]).To(Equal("etcd-events"))
			},
		},
		{
			name:          "When Name=etcd, it should render discovery-service.yaml to original values",
			componentName: "etcd",
			fileName:      "discovery-service.yaml",
			templateData:  map[string]string{"Name": "etcd", "ClientServiceName": "etcd-client", "DiscoveryServiceName": "etcd-discovery"},
			validate: func(g Gomega, obj client.Object, gvk *schema.GroupVersionKind, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(obj.GetName()).To(Equal("etcd-discovery"))
				svc := obj.(*corev1.Service)
				g.Expect(svc.Spec.Selector["app"]).To(Equal("etcd"))
			},
		},
		{
			name:          "When Name=etcd-events, it should render discovery-service.yaml with shard names",
			componentName: "etcd",
			fileName:      "discovery-service.yaml",
			templateData:  map[string]string{"Name": "etcd-events", "ClientServiceName": "etcd-client-events", "DiscoveryServiceName": "etcd-discovery-events"},
			validate: func(g Gomega, obj client.Object, gvk *schema.GroupVersionKind, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(obj.GetName()).To(Equal("etcd-discovery-events"))
				svc := obj.(*corev1.Service)
				g.Expect(svc.Spec.Selector["app"]).To(Equal("etcd-events"))
			},
		},
		{
			name:          "When Name=etcd, it should render pdb.yaml to original values",
			componentName: "etcd",
			fileName:      "pdb.yaml",
			templateData:  map[string]string{"Name": "etcd", "ClientServiceName": "etcd-client", "DiscoveryServiceName": "etcd-discovery"},
			validate: func(g Gomega, obj client.Object, gvk *schema.GroupVersionKind, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(obj.GetName()).To(Equal("etcd"))
			},
		},
		{
			name:          "When Name=etcd-events, it should render pdb.yaml with shard name",
			componentName: "etcd",
			fileName:      "pdb.yaml",
			templateData:  map[string]string{"Name": "etcd-events", "ClientServiceName": "etcd-client-events", "DiscoveryServiceName": "etcd-discovery-events"},
			validate: func(g Gomega, obj client.Object, gvk *schema.GroupVersionKind, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(obj.GetName()).To(Equal("etcd-events"))
			},
		},
		{
			name:          "When templateData is nil, it should fall through to raw decode",
			componentName: "cluster-autoscaler",
			fileName:      "serviceaccount.yaml",
			templateData:  nil,
			validate: func(g Gomega, obj client.Object, gvk *schema.GroupVersionKind, err error) {
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(obj.GetName()).To(Equal("cluster-autoscaler"))
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			obj, gvk, err := LoadManifestTemplated(tc.componentName, tc.fileName, tc.templateData)
			tc.validate(g, obj, gvk, err)
		})
	}
}

// findVolume returns the named volume of the pod spec.
func findVolume(g Gomega, podSpec *corev1.PodSpec, volumeName string) corev1.Volume {
	index := slices.IndexFunc(podSpec.Volumes, func(v corev1.Volume) bool { return v.Name == volumeName })
	g.Expect(index).To(BeNumerically(">=", 0), "volume %s should exist", volumeName)
	return podSpec.Volumes[index]
}

// expectVolumeMount asserts that the named container mounts the volume at mountPath.
func expectVolumeMount(g Gomega, podSpec *corev1.PodSpec, containerName, volumeName, mountPath string) {
	index := slices.IndexFunc(podSpec.Containers, func(c corev1.Container) bool { return c.Name == containerName })
	g.Expect(index).To(BeNumerically(">=", 0), "container %s should exist", containerName)
	g.Expect(podSpec.Containers[index].VolumeMounts).To(ContainElement(SatisfyAll(
		HaveField("Name", volumeName),
		HaveField("MountPath", mountPath),
	)), "container %s should mount %s at %s", containerName, volumeName, mountPath)
}

// expectArgValue asserts that the named container passes value to flag.
func expectArgValue(g Gomega, podSpec *corev1.PodSpec, containerName, flag, value string) {
	index := slices.IndexFunc(podSpec.Containers, func(c corev1.Container) bool { return c.Name == containerName })
	g.Expect(index).To(BeNumerically(">=", 0), "container %s should exist", containerName)
	args := podSpec.Containers[index].Args
	flagIndex := slices.Index(args, flag)
	g.Expect(flagIndex).To(BeNumerically(">=", 0), "container %s should pass %s", containerName, flag)
	g.Expect(flagIndex+1).To(BeNumerically("<", len(args)), "flag %s should have a value", flag)
	g.Expect(args[flagIndex+1]).To(Equal(value), "container %s should pass %s %s", containerName, flag, value)
}

// expectMetricsClientCAOnly asserts that every volume backed by the metrics client secret projects only its CA
// certificate, and that the named volume is mounted at the expected path.
func expectMetricsClientCAOnly(g Gomega, podSpec *corev1.PodSpec, containerName, volumeName, mountPath string) {
	volume := findVolume(g, podSpec, volumeName)
	g.Expect(volume.Secret).ToNot(BeNil(), "volume %s should be backed by a secret", volumeName)
	g.Expect(volume.Secret.SecretName).To(Equal("metrics-client"), "volume %s should use the metrics client secret", volumeName)
	g.Expect(volume.Secret.Optional).To(Or(BeNil(), HaveValue(BeFalse())),
		"the client CA should be required so that client certificate verification cannot be silently disabled")
	for _, v := range podSpec.Volumes {
		if v.Secret != nil && v.Secret.SecretName == "metrics-client" {
			g.Expect(v.Secret.Items).To(ConsistOf(corev1.KeyToPath{Key: "ca.crt", Path: "ca.crt"}),
				"volume %s should project only the metrics client CA certificate", v.Name)
		}
	}
	expectVolumeMount(g, podSpec, containerName, volumeName, mountPath)
}
