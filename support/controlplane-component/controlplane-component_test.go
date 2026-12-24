package controlplanecomponent

import (
	"context"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"reflect"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/testutil"
	"github.com/openshift/hypershift/support/thirdparty/library-go/pkg/image/dockerv1client"
	"github.com/openshift/hypershift/support/upsert"
	"github.com/openshift/hypershift/support/util/fakeimagemetadataprovider"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	runtime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	testComponentName      = "test-component"
	testComponentNamespace = "test-component"
)

type testComponent struct{}

// IsRequestServing implements controlplanecomponent.ComponentOptions.
func (r *testComponent) IsRequestServing() bool {
	return false
}

// MultiZoneSpread implements controlplanecomponent.ComponentOptions.
func (r *testComponent) MultiZoneSpread() bool {
	return true
}

// NeedsManagementKASAccess implements controlplanecomponent.ComponentOptions.
func (r *testComponent) NeedsManagementKASAccess() bool {
	return false
}

func newDeploymentComponentForTest() ControlPlaneComponent {
	return NewDeploymentComponent(testComponentName, &testComponent{}).
		InjectServiceAccountKubeConfig(
			ServiceAccountKubeConfigOpts{
				Name:      testComponentName,
				Namespace: "sa-namespace",
				MountPath: "/test",
			},
		).
		WithManifestAdapter(
			"serviceaccount.yaml",
			SetHostedClusterAnnotation(),
		).
		Build()
}

func newStatefulSetComponentForTest() ControlPlaneComponent {
	return NewStatefulSetComponent(testComponentName, &testComponent{}).
		InjectServiceAccountKubeConfig(
			ServiceAccountKubeConfigOpts{
				Name:      testComponentName,
				Namespace: "sa-namespace",
				MountPath: "/test",
			},
		).
		WithManifestAdapter(
			"serviceaccount.yaml",
			SetHostedClusterAnnotation(),
		).
		Build()
}

// workloadResult holds the common fields extracted from a reconciled workload
// so that validation logic can be shared across Deployment and StatefulSet test cases.
type workloadResult struct {
	labels      map[string]string
	podTemplate corev1.PodTemplateSpec
	replicas    int32
}

func TestReconcile(t *testing.T) {
	t.Run("When the cache still has the previous Ready provider Deployment, it should retain the last rolled out version", testCAPIProviderRollout)

	tests := []struct {
		name         string
		newComponent func() ControlPlaneComponent
		getWorkload  func(ctx context.Context, g Gomega, cl client.Client) workloadResult
	}{
		{
			name:         "when reconciling a Deployment workload it should enforce builtin hypershift opinions",
			newComponent: newDeploymentComponentForTest,
			getWorkload: func(ctx context.Context, g Gomega, cl client.Client) workloadResult {
				got := &appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      testComponentName,
						Namespace: testComponentNamespace,
					},
				}
				err := cl.Get(ctx, client.ObjectKeyFromObject(got), got)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(got.Spec.Replicas).NotTo(BeNil(), "deployment replicas should not be nil")
				return workloadResult{
					labels:      got.Labels,
					podTemplate: got.Spec.Template,
					replicas:    *got.Spec.Replicas,
				}
			},
		},
		{
			name:         "when reconciling a StatefulSet workload it should enforce builtin hypershift opinions",
			newComponent: newStatefulSetComponentForTest,
			getWorkload: func(ctx context.Context, g Gomega, cl client.Client) workloadResult {
				got := &appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      testComponentName,
						Namespace: testComponentNamespace,
					},
				}
				err := cl.Get(ctx, client.ObjectKeyFromObject(got), got)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(got.Spec.Replicas).NotTo(BeNil(), "statefulset replicas should not be nil")
				return workloadResult{
					labels:      got.Labels,
					podTemplate: got.Spec.Template,
					replicas:    *got.Spec.Replicas,
				}
			},
		},
	}

	scheme := runtime.NewScheme()
	_ = hyperv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			fakeObjects, err := componentsFakeObjects()
			g.Expect(err).ToNot(HaveOccurred())

			cpContext := ControlPlaneContext{
				Context:                  t.Context(),
				ApplyProvider:            upsert.NewApplyProvider(false),
				ReleaseImageProvider:     testutil.FakeImageProvider(),
				UserReleaseImageProvider: testutil.FakeImageProvider(),
				ImageMetadataProvider: &fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
					Result:   &dockerv1client.DockerImageConfig{},
					Manifest: fakeimagemetadataprovider.FakeManifest{},
				},
				HCP: &hyperv1.HostedControlPlane{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: testComponentNamespace,
						Annotations: map[string]string{
							"hypershift.openshift.io/cluster": "test-cluster",
						},
					},
					Spec: hyperv1.HostedControlPlaneSpec{
						Labels: map[string]string{
							"test-label": "test",
						},
						Tolerations: []corev1.Toleration{{
							Key:      "custom-key",
							Operator: corev1.TolerationOpEqual,
							Value:    "custom-value",
							Effect:   corev1.TaintEffectNoSchedule,
						}},
					},
				},
				Client: fake.NewClientBuilder().WithScheme(scheme).
					WithObjects(fakeObjects...).Build(),
			}

			c := tc.newComponent()
			err = c.Reconcile(cpContext)
			g.Expect(err).NotTo(HaveOccurred())

			result := tc.getWorkload(t.Context(), g, cpContext.Client)

			// builtin reconciliation must pass the following validations:
			// core labels.
			g.Expect(result.labels).To(HaveKeyWithValue("hypershift.openshift.io/managed-by", "control-plane-operator"))

			// pod template labels
			g.Expect(result.podTemplate.Labels).To(HaveKeyWithValue(hyperv1.ControlPlaneComponentLabel, testComponentName))
			g.Expect(result.podTemplate.Labels).To(HaveKeyWithValue("test-label", "test"))

			g.Expect(result.podTemplate.Spec.Tolerations).To(ContainElement(corev1.Toleration{
				Key:      "custom-key",
				Operator: corev1.TolerationOpEqual,
				Value:    "custom-value",
				Effect:   corev1.TaintEffectNoSchedule,
			}))

			// pod template annotations
			g.Expect(result.podTemplate.Annotations).To(HaveKey(hyperv1.ReleaseImageAnnotation))

			// PriorityClassName should be set
			g.Expect(result.podTemplate.Spec.PriorityClassName).ToNot(BeEmpty())

			// enforce image pull policy.
			for _, container := range result.podTemplate.Spec.Containers {
				g.Expect(container.ImagePullPolicy).To(Equal(corev1.PullIfNotPresent))
			}

			// honor replicas in the yaml.
			g.Expect(result.replicas).To(Equal(int32(1)))

			// enforce volume permissions.
			for _, volume := range result.podTemplate.Spec.Volumes {
				if volume.ConfigMap != nil {
					g.Expect(volume.ConfigMap.DefaultMode).To(HaveValue(BeEquivalentTo(420)))
				}
				if volume.Secret != nil {
					g.Expect(volume.Secret.DefaultMode).To(HaveValue(BeEquivalentTo(416)))
				}
			}
			// enforce automount token sa is false.
			g.Expect(result.podTemplate.Spec.AutomountServiceAccountToken).NotTo(BeNil(), "AutomountServiceAccountToken should be set")
			g.Expect(*result.podTemplate.Spec.AutomountServiceAccountToken).To(BeFalse())

			// enforce affinity rules.
			g.Expect(result.podTemplate.Spec.Affinity).NotTo(BeNil(), "affinity should be set")
			nodeAffinity := &corev1.NodeAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{
					{
						Weight: 50,
						Preference: corev1.NodeSelectorTerm{
							MatchExpressions: []corev1.NodeSelectorRequirement{
								{
									Key:      "hypershift.openshift.io/control-plane",
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{"true"},
								},
							},
						},
					},
					{
						Weight: 100,
						Preference: corev1.NodeSelectorTerm{
							MatchExpressions: []corev1.NodeSelectorRequirement{
								{
									Key:      "hypershift.openshift.io/cluster",
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{testComponentNamespace},
								},
							},
						},
					},
				},
			}
			podAffinity := &corev1.PodAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{
					{
						Weight: 100,
						PodAffinityTerm: corev1.PodAffinityTerm{
							LabelSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									"hypershift.openshift.io/hosted-control-plane": testComponentNamespace,
								},
							},
							TopologyKey: "kubernetes.io/hostname",
						},
					},
				},
			}
			g.Expect(result.podTemplate.Spec.Affinity.NodeAffinity).To(Equal(nodeAffinity), "node affinity does not match")
			g.Expect(result.podTemplate.Spec.Affinity.PodAffinity).To(Equal(podAffinity), "pod affinity does not match")

			// enforce Service Account Kubeconfig volume mounts
			expectedVolume := corev1.Volume{
				Name: "service-account-kubeconfig",
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						DefaultMode: ptr.To[int32](416),
						SecretName:  testComponentName + "-service-account-kubeconfig",
					},
				},
			}
			foundVolume := false
			for _, v := range result.podTemplate.Spec.Volumes {
				if reflect.DeepEqual(v, expectedVolume) {
					foundVolume = true
					break
				}
			}
			g.Expect(foundVolume).To(BeTrue())

			expectedVolumeMount := corev1.VolumeMount{
				Name:      "service-account-kubeconfig",
				MountPath: "/test",
			}
			found := false
			for _, container := range result.podTemplate.Spec.Containers {
				found = false
				for _, volumeMount := range container.VolumeMounts {
					if volumeMount.Name == expectedVolumeMount.Name &&
						volumeMount.MountPath == expectedVolumeMount.MountPath {
						found = true
						break
					}
				}
				if !found {
					break
				}
			}
			g.Expect(found).To(BeTrue())

			// validate service account kubeconfig secret was created.
			kubeconfigSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testComponentName + "-service-account-kubeconfig",
					Namespace: testComponentNamespace,
				},
			}
			err = cpContext.Client.Get(t.Context(), client.ObjectKeyFromObject(kubeconfigSecret), kubeconfigSecret)
			g.Expect(err).NotTo(HaveOccurred(), "kubeconfig secret does not exist")

			// validate service account was created and has the expected annotations and pull secret.
			sa := &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testComponentName,
					Namespace: testComponentNamespace,
				},
			}
			err = cpContext.Client.Get(t.Context(), client.ObjectKeyFromObject(sa), sa)
			g.Expect(err).NotTo(HaveOccurred(), "sa does not exist")

			g.Expect(sa.ImagePullSecrets).To(HaveLen(1))
			g.Expect(sa.ImagePullSecrets[0].Name).To(Equal("pull-secret"))
			g.Expect(sa.Annotations).To(HaveKeyWithValue("hypershift.openshift.io/cluster", "test-cluster"))
		})
	}
}

func testCAPIProviderRollout(t *testing.T) {
	g := NewWithT(t)
	key := client.ObjectKey{Namespace: testComponentNamespace, Name: capiProviderComponentName}
	installed := &hyperv1.ControlPlaneComponent{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, Generation: 1},
		Status:     hyperv1.ControlPlaneComponentStatus{Version: "4.18.0"},
	}
	old := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, UID: "provider", Generation: 1},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To[int32](1),
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: testComponentName, Image: "provider:4.18"}}}},
		},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 1, AvailableReplicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, Replicas: 1,
			Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue}},
		},
	}
	server := fake.NewClientBuilder().WithScheme(api.Scheme).WithStatusSubresource(installed).WithObjects(installed, old).Build()
	g.Expect(server.Get(t.Context(), key, old)).To(Succeed())
	// Keep serving the old Ready Deployment from the informer after the API server accepts the update.
	cached := old
	deploymentUpdates := 0
	var beforeStatus func()
	cl := interceptor.NewClient(server, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*hyperv1.ControlPlaneComponent); ok && beforeStatus != nil {
				beforeStatus()
				beforeStatus = nil
			}
			if d, ok := obj.(*appsv1.Deployment); ok {
				if cached != nil {
					cached.DeepCopyInto(d)
				} else if err := c.Get(ctx, key, d, opts...); err != nil {
					return err
				}
				// Informer reads set the GVK; the fake client strips it from typed objects.
				d.SetGroupVersionKind(appsv1.SchemeGroupVersion.WithKind("Deployment"))
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if d, ok := obj.(*appsv1.Deployment); ok {
				// The fake client does not populate server-managed generation or UID on update.
				deploymentUpdates++
				d.Generation = old.Generation + int64(deploymentUpdates)
				d.UID = old.UID
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	cpContext := ControlPlaneContext{
		Context: t.Context(), Client: cl, RolloutReader: server, ApplyProvider: upsert.NewApplyProvider(false),
		HCP:                  &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace}},
		ReleaseImageProvider: testutil.FakeImageProvider(testutil.WithVersion("4.19.0"), testutil.WithImages(map[string]string{testComponentName: "provider:4.19"})),
	}
	component := NewDeploymentComponent(key.Name, &testComponent{}).WithAssetDir(testComponentName).Build()
	assertRollout := func(version string, complete metav1.ConditionStatus, verified string) {
		t.Helper()
		g.Expect(component.Reconcile(cpContext)).To(Succeed())
		got := &hyperv1.ControlPlaneComponent{}
		g.Expect(server.Get(t.Context(), key, got)).To(Succeed())
		g.Expect(got.Status.Version).To(Equal(version))
		g.Expect(got.Annotations[LastVerifiedProviderVersionAnnotation]).To(Equal(verified))
		g.Expect(HasVerifiedProviderVersion(got)).To(Equal(verified != ""))
		if verified == "" {
			// A metadata-only edit cannot manufacture verification of legacy status.
			got.Annotations = map[string]string{LastVerifiedProviderVersionAnnotation: version}
			g.Expect(HasVerifiedProviderVersion(got)).To(BeFalse())
		}
		g.Expect(meta.IsStatusConditionPresentAndEqual(got.Status.Conditions, string(hyperv1.ControlPlaneComponentRolloutComplete), complete)).To(BeTrue())
		g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, string(hyperv1.ControlPlaneComponentAvailable))).To(BeTrue())
	}
	assertRollout("4.18.0", metav1.ConditionFalse, "")

	// The cache has caught up with the apply, but the Deployment controller has not.
	cached = nil
	assertRollout("4.18.0", metav1.ConditionFalse, "")
	updated := &appsv1.Deployment{}
	g.Expect(server.Get(t.Context(), key, updated)).To(Succeed())
	g.Expect(updated.Generation).To(Equal(int64(2)))
	g.Expect(updated.Spec.Template.Spec.Containers[0].Image).To(Equal("provider:4.19"))
	// The Deployment controller reports readiness between the no-op apply and
	// the component status read: resourceVersion changes, UID and generation do not.
	beforeStatus = func() {
		updated.Status.ObservedGeneration = updated.Generation
		g.Expect(server.Status().Update(t.Context(), updated)).To(Succeed())
	}
	assertRollout("4.19.0", metav1.ConditionTrue, "4.19.0")
	g.Expect(deploymentUpdates).To(Equal(1), "status reconciliation must not cause another Deployment update")

	// A no-op apply can also be served entirely by the cache. Its old Ready
	// revision must not confirm a rollout after the live Deployment has changed.
	cached = updated.DeepCopy()
	updated.Generation++
	updated.Spec.Replicas = ptr.To[int32](0)
	g.Expect(server.Update(t.Context(), updated)).To(Succeed())
	assertRollout("4.19.0", metav1.ConditionFalse, "4.19.0")
	cached = nil

	// A debug Deployment can be fully observed with zero desired and available replicas.
	cpContext.HCP.Annotations = map[string]string{k8sutil.DebugDeploymentsAnnotation: key.Name}
	cpContext.ReleaseImageProvider = testutil.FakeImageProvider(testutil.WithVersion("4.19.1"), testutil.WithImages(map[string]string{testComponentName: "provider:4.19.1"}))
	assertRollout("4.19.0", metav1.ConditionFalse, "4.19.0")
	g.Expect(server.Get(t.Context(), key, updated)).To(Succeed())
	g.Expect(updated.Spec.Replicas).To(HaveValue(Equal(int32(0))))
	updated.Status = appsv1.DeploymentStatus{ObservedGeneration: updated.Generation, Conditions: updated.Status.Conditions}
	g.Expect(server.Status().Update(t.Context(), updated)).To(Succeed())
	assertRollout("4.19.0", metav1.ConditionFalse, "4.19.0")

	// A downgraded writer preserves annotations but rewrites the condition and
	// may publish the desired version even at zero. After upgrading the writer
	// again, a failed rollout must not resurrect the previous witness.
	got := &hyperv1.ControlPlaneComponent{}
	g.Expect(server.Get(t.Context(), key, got)).To(Succeed())
	got.Status.Version = "4.19.1"
	meta.SetStatusCondition(&got.Status.Conditions, metav1.Condition{Type: string(hyperv1.ControlPlaneComponentRolloutComplete), Status: metav1.ConditionTrue, Reason: hyperv1.AsExpectedReason})
	g.Expect(server.Status().Update(t.Context(), got)).To(Succeed())
	assertRollout("4.19.1", metav1.ConditionFalse, "")

	// A genuinely completed provider downgrade replaces, rather than inherits,
	// the verified version. No revision is certified while the old status lags.
	delete(cpContext.HCP.Annotations, k8sutil.DebugDeploymentsAnnotation)
	cpContext.ReleaseImageProvider = testutil.FakeImageProvider(testutil.WithVersion("4.18.0"), testutil.WithImages(map[string]string{testComponentName: "provider:4.18"}))
	assertRollout("4.19.1", metav1.ConditionFalse, "")
	g.Expect(server.Get(t.Context(), key, updated)).To(Succeed())
	updated.Status = old.Status
	updated.Status.ObservedGeneration = updated.Generation
	g.Expect(server.Status().Update(t.Context(), updated)).To(Succeed())
	assertRollout("4.18.0", metav1.ConditionTrue, "4.18.0")
}

func componentsFakeObjects() ([]client.Object, error) {
	// we need this to exist for components to reconcile
	fakeComponent := &hyperv1.ControlPlaneComponent{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kube-apiserver",
			Namespace: testComponentNamespace,
		},
		Status: hyperv1.ControlPlaneComponentStatus{
			Version: testutil.FakeImageProvider().Version(),
			Conditions: []metav1.Condition{
				{
					Type:   string(hyperv1.ControlPlaneComponentAvailable),
					Status: metav1.ConditionTrue,
				},
				{
					Type:   string(hyperv1.ControlPlaneComponentRolloutComplete),
					Status: metav1.ConditionTrue,
				},
			},
		},
	}

	rootCA := manifests.RootCASecret(testComponentNamespace)
	rootCA.Data = map[string][]byte{
		certs.CASignerCertMapKey: []byte("fake"),
	}

	caCfg := certs.CertCfg{IsCA: true, Subject: pkix.Name{CommonName: "root-ca", OrganizationalUnit: []string{"ou"}}}
	key, cert, err := certs.GenerateSelfSignedCertificate(&caCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to generate self signed CA: %w", err)
	}
	keyPEM, err := certs.PrivateKeyToPem(key)
	if err != nil {
		return nil, fmt.Errorf("failed to encode self signed CA private key: %w", err)
	}
	csrSigner := manifests.CSRSignerCASecret(testComponentNamespace)
	csrSigner.Data = map[string][]byte{
		certs.CASignerCertMapKey: certs.CertToPem(cert),
		certs.CASignerKeyMapKey:  keyPEM,
	}

	fakeObjects := []client.Object{
		fakeComponent,
		rootCA,
		csrSigner,
	}
	return fakeObjects, nil
}

func TestControlPlaneWorkload_ReconcileWorkload(t *testing.T) {
	t.Parallel()
	key := client.ObjectKey{Namespace: testComponentNamespace, Name: testComponentName}
	newContext := func(t *testing.T, builder *fake.ClientBuilder) ControlPlaneContext {
		t.Helper()
		objects, err := componentsFakeObjects()
		NewWithT(t).Expect(err).NotTo(HaveOccurred())
		return ControlPlaneContext{
			Context:              t.Context(),
			Client:               builder.WithScheme(api.Scheme).WithStatusSubresource(&hyperv1.ControlPlaneComponent{}).WithObjects(objects...).Build(),
			HCP:                  &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Namespace: testComponentNamespace}},
			ApplyProvider:        upsert.NewApplyProvider(false),
			ReleaseImageProvider: testutil.FakeImageProvider(),
		}
	}

	t.Run("When creation is deferred, it should reconcile supporting manifests and allow later workload updates", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		cp := newContext(t, fake.NewClientBuilder())
		var desiredReplicas int32
		component := NewDeploymentComponent(testComponentName, &testComponent{}).
			WithAdaptFunction(func(_ WorkloadContext, deployment *appsv1.Deployment) error {
				deployment.Spec.Replicas = ptr.To(desiredReplicas)
				return nil
			}).
			WithWorkloadCreationPredicate(func(_ WorkloadContext, deployment *appsv1.Deployment) bool {
				return *deployment.Spec.Replicas > 0
			}).Build()

		deployment := &appsv1.Deployment{}
		g.Expect(component.Reconcile(cp)).To(Succeed())
		g.Expect(apierrors.IsNotFound(cp.Client.Get(cp, key, deployment))).To(BeTrue())
		g.Expect(cp.Client.Get(cp, key, &corev1.ServiceAccount{})).To(Succeed())

		desiredReplicas = 1
		g.Expect(component.Reconcile(cp)).To(Succeed())
		g.Expect(cp.Client.Get(cp, key, deployment)).To(Succeed())
		g.Expect(deployment.Spec.Replicas).To(HaveValue(Equal(int32(1))))

		desiredReplicas = 0
		g.Expect(component.Reconcile(cp)).To(Succeed())
		g.Expect(cp.Client.Get(cp, key, deployment)).To(Succeed())
		g.Expect(deployment.Spec.Replicas).To(HaveValue(Equal(int32(0))))
	})

	t.Run("When the workload lookup fails, it should return the error without creating the Deployment", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		readErr := errors.New("workload lookup failed")
		cp := newContext(t, fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, objectKey client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*appsv1.Deployment); ok && objectKey == key {
					return readErr
				}
				return c.Get(ctx, objectKey, obj, opts...)
			},
		}))
		component := NewDeploymentComponent(testComponentName, &testComponent{}).Build()
		g.Expect(component.Reconcile(cp)).To(MatchError(readErr))
		deployments := &appsv1.DeploymentList{}
		g.Expect(cp.Client.List(cp, deployments, client.InNamespace(testComponentNamespace))).To(Succeed())
		g.Expect(deployments.Items).To(BeEmpty())
	})
}

func TestWorkloadContext(t *testing.T) {
	testCases := []struct {
		name                string
		enableGMPMonitoring bool
	}{
		{name: "When GMP monitoring is disabled, it should propagate the disabled value to the workload context"},
		{name: "When GMP monitoring is enabled, it should propagate the enabled value to the workload context", enableGMPMonitoring: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := &ControlPlaneContext{Context: t.Context(), EnableGMPMonitoring: tc.enableGMPMonitoring}
			g.Expect(cp.workloadContext().EnableGMPMonitoring).To(Equal(tc.enableGMPMonitoring))
		})
	}
}
