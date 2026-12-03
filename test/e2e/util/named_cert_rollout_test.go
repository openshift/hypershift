package util

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	testKASNamespace  = "clusters-example"
	testKASSecretName = "example-kas-custom-cert"
)

var testKASBaseline = kasRolloutBaseline{
	namespace:    testKASNamespace,
	name:         "kube-apiserver",
	secretName:   testKASSecretName,
	uid:          "4f2c1b8e-0d4a-4f7b-9c3e-1a2b3c4d5e6f",
	generation:   4,
	mountsSecret: true,
}

// testKASPodSpec returns a kube-apiserver pod spec that optionally mounts the named certificate Secret.
func testKASPodSpec(mountsSecret bool) corev1.PodSpec {
	spec := corev1.PodSpec{Volumes: []corev1.Volume{
		{Name: "server-crt", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "kas-server-crt"}}},
	}}
	if mountsSecret {
		spec.Volumes = append(spec.Volumes, corev1.Volume{
			Name:         "named-cert-1",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: testKASSecretName}},
		})
	}
	return spec
}

// testKASDeployment returns a two-replica kube-apiserver Deployment whose status has fully rolled out generation.
func testKASDeployment(generation int64, mountsSecret bool, mutate ...func(*appsv1.Deployment)) *appsv1.Deployment {
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "kube-apiserver", Namespace: testKASNamespace, UID: testKASBaseline.uid, Generation: generation},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To[int32](2),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "kube-apiserver"}},
			Template: corev1.PodTemplateSpec{Spec: testKASPodSpec(mountsSecret)},
		},
		Status: appsv1.DeploymentStatus{ObservedGeneration: generation, Replicas: 2, UpdatedReplicas: 2, ReadyReplicas: 2, AvailableReplicas: 2},
	}
	for _, m := range mutate {
		m(deployment)
	}
	return deployment
}

// testKASPod returns a Ready kube-apiserver pod that optionally mounts the named certificate Secret.
func testKASPod(name string, mountsSecret bool, mutate ...func(*corev1.Pod)) corev1.Pod {
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testKASNamespace, Labels: map[string]string{"app": "kube-apiserver"}},
		Spec:       testKASPodSpec(mountsSecret),
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	for _, m := range mutate {
		m(&pod)
	}
	return pod
}

func testReadyKASPods() []corev1.Pod {
	return []corev1.Pod{testKASPod("kube-apiserver-5c4b3a2f1e-new01", false), testKASPod("kube-apiserver-5c4b3a2f1e-new02", false)}
}

func TestPodSpecMountsSecret(t *testing.T) {
	tests := []struct {
		name string
		spec corev1.PodSpec
		want bool
	}{
		{name: "When a Secret volume names the secret, it should return true", spec: testKASPodSpec(true), want: true},
		{name: "When only other secrets are mounted, it should return false", spec: testKASPodSpec(false), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(podSpecMountsSecret(&tt.spec, testKASSecretName)).To(Equal(tt.want))
		})
	}
}

func TestNamedCertRolloutComplete(t *testing.T) {
	tests := []struct {
		name       string
		current    *appsv1.Deployment
		pods       []corev1.Pod
		wantDone   bool
		wantReason string
		wantErr    bool
	}{
		{
			name:     "When a newer generation without the secret is rolled out to ready pods, it should be complete",
			current:  testKASDeployment(5, false),
			pods:     testReadyKASPods(),
			wantDone: true,
		},
		{
			name:       "When the ready Deployment is still at the pre-removal generation, it should not be complete",
			current:    testKASDeployment(4, true),
			pods:       testReadyKASPods(),
			wantReason: "generation 4 has not advanced past 4",
		},
		{
			name:       "When an unrelated update advances the generation but the template still mounts the secret, it should not be complete",
			current:    testKASDeployment(5, true),
			pods:       testReadyKASPods(),
			wantReason: "generation 5 still mounts secret",
		},
		{
			name:       "When the status has not observed the new generation, it should not be complete",
			current:    testKASDeployment(5, false, func(d *appsv1.Deployment) { d.Status.ObservedGeneration = 4 }),
			pods:       testReadyKASPods(),
			wantReason: "observed 4",
		},
		{
			name:       "When not all replicas are updated and ready, it should not be complete",
			current:    testKASDeployment(5, false, func(d *appsv1.Deployment) { d.Status.UpdatedReplicas, d.Status.ReadyReplicas = 1, 1 }),
			pods:       testReadyKASPods(),
			wantReason: "1 updated, 1 ready",
		},
		{
			name: "When the Deployment has no desired replicas, it should not be complete",
			current: testKASDeployment(5, false, func(d *appsv1.Deployment) {
				d.Spec.Replicas = ptr.To[int32](0)
				d.Status = appsv1.DeploymentStatus{ObservedGeneration: 5}
			}),
			wantReason: "0 desired",
		},
		{
			name:    "When an old pod is still terminating, it should not be complete",
			current: testKASDeployment(5, false),
			pods: append(testReadyKASPods(), testKASPod("kube-apiserver-7d9f8b6c5d-old01", true, func(pod *corev1.Pod) {
				pod.DeletionTimestamp = ptr.To(metav1.NewTime(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)))
			})),
			wantReason: "pod kube-apiserver-7d9f8b6c5d-old01 is terminating",
		},
		{
			name:    "When a pod is not ready, it should not be complete",
			current: testKASDeployment(5, false),
			pods: []corev1.Pod{testKASPod("kube-apiserver-5c4b3a2f1e-new01", false), testKASPod("kube-apiserver-5c4b3a2f1e-new02", false, func(pod *corev1.Pod) {
				pod.Status.Conditions[0].Status = corev1.ConditionFalse
			})},
			wantReason: "pod kube-apiserver-5c4b3a2f1e-new02 is not ready",
		},
		{
			name:       "When an active pod still mounts the secret, it should not be complete",
			current:    testKASDeployment(5, false),
			pods:       []corev1.Pod{testKASPod("kube-apiserver-5c4b3a2f1e-new01", false), testKASPod("kube-apiserver-7d9f8b6c5d-old01", true)},
			wantReason: "pod kube-apiserver-7d9f8b6c5d-old01 still mounts secret",
		},
		{
			name:       "When fewer ready pods than desired replicas are listed, it should not be complete",
			current:    testKASDeployment(5, false),
			pods:       testReadyKASPods()[:1],
			wantReason: "1 ready pods, want 2",
		},
		{
			name:    "When an evicted pod from the old template remains, it should ignore it and be complete",
			current: testKASDeployment(5, false),
			pods: append(testReadyKASPods(), testKASPod("kube-apiserver-7d9f8b6c5d-old01", true, func(pod *corev1.Pod) {
				pod.Status.Phase = corev1.PodFailed
			})),
			wantDone: true,
		},
		{
			name:    "When the Deployment was recreated, it should return an error",
			current: testKASDeployment(1, false, func(d *appsv1.Deployment) { d.UID = "9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d" }),
			pods:    testReadyKASPods(),
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			done, reason, err := namedCertRolloutComplete(t.Context(), testKASBaseline, tt.current, tt.pods)
			if tt.wantErr {
				g.Expect(err).To(MatchError(ContainSubstring("was recreated")))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(done).To(Equal(tt.wantDone), "reason: %s", reason)
			g.Expect(reason).To(ContainSubstring(tt.wantReason))
		})
	}
}

func testKASClientBuilder(t *testing.T, objects ...crclient.Object) *fake.ClientBuilder {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add appsv1 to scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...)
}

func TestWaitForNamedCertCleanupRollout(t *testing.T) {
	tests := []struct {
		name       string
		baseline   kasRolloutBaseline
		deployment *appsv1.Deployment
		wantErr    func(g Gomega, err error)
	}{
		{
			name:       "When the Deployment rolls out without the secret, it should return nil",
			baseline:   testKASBaseline,
			deployment: testKASDeployment(5, false),
			wantErr:    func(g Gomega, err error) { g.Expect(err).NotTo(HaveOccurred()) },
		},
		{
			name:       "When the rollout never completes, it should return a timeout error with the last status",
			baseline:   testKASBaseline,
			deployment: testKASDeployment(5, true),
			wantErr: func(g Gomega, err error) {
				g.Expect(wait.Interrupted(err)).To(BeTrue(), "expected a timeout, got %v", err)
				g.Expect(err.Error()).To(ContainSubstring("generation 5 still mounts secret"))
			},
		},
		{
			name:       "When the pre-removal Deployment did not mount the secret, it should return an error",
			baseline:   kasRolloutBaseline{namespace: testKASNamespace, name: "kube-apiserver", secretName: testKASSecretName},
			deployment: testKASDeployment(5, false),
			wantErr:    func(g Gomega, err error) { g.Expect(err).To(MatchError(ContainSubstring("did not mount secret"))) },
		},
		{
			name:       "When the Deployment was recreated, it should return an error without waiting for the timeout",
			baseline:   testKASBaseline,
			deployment: testKASDeployment(1, false, func(d *appsv1.Deployment) { d.UID = "9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d" }),
			wantErr: func(g Gomega, err error) {
				g.Expect(err).To(MatchError(ContainSubstring("was recreated")))
				g.Expect(wait.Interrupted(err)).To(BeFalse())
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			pods := testReadyKASPods()
			c := testKASClientBuilder(t, tt.deployment, &pods[0], &pods[1]).Build()
			err := waitForNamedCertCleanupRollout(t.Context(), c, tt.baseline, 10*time.Millisecond, 200*time.Millisecond)
			tt.wantErr(g, err)
		})
	}
}

func TestDeleteNamedCertSecretAfterRollout(t *testing.T) {
	secretKey := crclient.ObjectKey{Namespace: testKASNamespace, Name: testKASSecretName}
	terminating := func(pod *corev1.Pod) {
		pod.DeletionTimestamp = ptr.To(metav1.NewTime(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)))
		// The fake client only accepts objects with a deletion timestamp when they also carry a finalizer.
		pod.Finalizers = []string{"hypershift.openshift.io/test-finalizer"}
	}
	tests := []struct {
		name        string
		extraPod    *corev1.Pod
		noSecret    bool
		wantErr     string
		wantDeletes int
		wantSecret  bool
	}{
		{
			name:        "When the rollout completes, it should delete the secret",
			wantDeletes: 1,
		},
		{
			name:       "When the template no longer mounts the secret but an old pod mounting it is terminating, it should keep the secret without deleting it",
			extraPod:   ptr.To(testKASPod("kube-apiserver-7d9f8b6c5d-old01", true, terminating)),
			wantErr:    "pod kube-apiserver-7d9f8b6c5d-old01 is terminating",
			wantSecret: true,
		},
		{
			name:       "When the template no longer mounts the secret but an active old pod still mounts it, it should keep the secret without deleting it",
			extraPod:   ptr.To(testKASPod("kube-apiserver-7d9f8b6c5d-old01", true)),
			wantErr:    "still mounts secret",
			wantSecret: true,
		},
		{
			name:        "When deleting the secret fails after the rollout, it should return the delete error",
			noSecret:    true,
			wantErr:     "failed to delete secret clusters-example/example-kas-custom-cert",
			wantDeletes: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			pods := testReadyKASPods()
			objects := []crclient.Object{testKASDeployment(5, false), &pods[0], &pods[1]}
			if tt.extraPod != nil {
				objects = append(objects, tt.extraPod)
			}
			if !tt.noSecret {
				objects = append(objects, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: secretKey.Namespace, Name: secretKey.Name}})
			}
			deletes := 0
			c := testKASClientBuilder(t, objects...).WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.DeleteOption) error {
					deletes++
					return c.Delete(ctx, obj, opts...)
				},
			}).Build()

			err := deleteNamedCertSecretAfterRollout(t.Context(), c, testKASBaseline, 10*time.Millisecond, 200*time.Millisecond)

			if tt.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)))
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
			g.Expect(deletes).To(Equal(tt.wantDeletes), "unexpected number of delete calls")
			getErr := c.Get(t.Context(), secretKey, &corev1.Secret{})
			if tt.wantSecret {
				g.Expect(getErr).NotTo(HaveOccurred(), "expected the secret to be kept")
			} else {
				g.Expect(apierrors.IsNotFound(getErr)).To(BeTrue(), "expected no secret, got %v", getErr)
			}
		})
	}
}
