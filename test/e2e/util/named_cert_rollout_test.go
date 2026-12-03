package util

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	testKASNamespace  = "clusters-example"
	testKASSecretName = "example-kas-custom-cert"
	testKASUID        = types.UID("4f2c1b8e-0d4a-4f7b-9c3e-1a2b3c4d5e6f")
)

// testKASPodSpec returns a kube-apiserver pod spec that optionally mounts the named certificate Secret.
func testKASPodSpec(mountsSecret bool) corev1.PodSpec {
	spec := corev1.PodSpec{
		Volumes: []corev1.Volume{
			{Name: "kas-config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "kas-config"}}}},
			{Name: "server-crt", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "kas-server-crt"}}},
		},
	}
	if mountsSecret {
		spec.Volumes = append(spec.Volumes, corev1.Volume{
			Name:         "named-cert-1",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: testKASSecretName}},
		})
	}
	return spec
}

// testKASDeployment returns a kube-apiserver Deployment with three replicas whose status has fully rolled out the
// given generation.
func testKASDeployment(generation int64, mountsSecret bool, mutate ...func(*appsv1.Deployment)) *appsv1.Deployment {
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "kube-apiserver",
			Namespace:  testKASNamespace,
			UID:        testKASUID,
			Generation: generation,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To[int32](3),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "kube-apiserver"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "kube-apiserver", hyperv1.ControlPlaneComponentLabel: "kube-apiserver"}},
				Spec:       testKASPodSpec(mountsSecret),
			},
		},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: generation,
			Replicas:           3,
			UpdatedReplicas:    3,
			ReadyReplicas:      3,
			AvailableReplicas:  3,
		},
	}
	for _, m := range mutate {
		m(deployment)
	}
	return deployment
}

// testKASPod returns a Running and Ready kube-apiserver pod that optionally mounts the named certificate Secret.
func testKASPod(name string, mountsSecret bool, mutate ...func(*corev1.Pod)) corev1.Pod {
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testKASNamespace,
			Labels:    map[string]string{"app": "kube-apiserver", hyperv1.ControlPlaneComponentLabel: "kube-apiserver"},
		},
		Spec: testKASPodSpec(mountsSecret),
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

// testCleanKASPods returns three Running and Ready pods that do not mount the named certificate Secret.
func testCleanKASPods() []corev1.Pod {
	return []corev1.Pod{
		testKASPod("kube-apiserver-5c4b3a2f1e-new01", false),
		testKASPod("kube-apiserver-5c4b3a2f1e-new02", false),
		testKASPod("kube-apiserver-5c4b3a2f1e-new03", false),
	}
}

func testTerminatingPod(pod *corev1.Pod) {
	deletionTime := metav1.NewTime(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC))
	pod.DeletionTimestamp = &deletionTime
}

func testKASBaseline(referencedSecret bool) kasRolloutBaseline {
	return kasRolloutBaseline{
		namespace:        testKASNamespace,
		name:             "kube-apiserver",
		secretName:       testKASSecretName,
		uid:              testKASUID,
		generation:       4,
		referencedSecret: referencedSecret,
	}
}

func TestPodSpecReferencesSecret(t *testing.T) {
	tests := []struct {
		name string
		spec corev1.PodSpec
		want bool
	}{
		{
			name: "When a secret volume names the secret, it should return true",
			spec: testKASPodSpec(true),
			want: true,
		},
		{
			name: "When a projected volume source names the secret, it should return true",
			spec: corev1.PodSpec{Volumes: []corev1.Volume{{
				Name: "serving-certs",
				VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
					{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "kas-config"}}},
					{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: testKASSecretName}}},
				}}},
			}}},
			want: true,
		},
		{
			name: "When only other secrets and config maps are mounted, it should return false",
			spec: testKASPodSpec(false),
			want: false,
		},
		{
			name: "When the pod spec has no volumes, it should return false",
			spec: corev1.PodSpec{},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(podSpecReferencesSecret(&tt.spec, testKASSecretName)).To(Equal(tt.want))
		})
	}
}

func TestNamedCertCleanupRolloutStatus(t *testing.T) {
	tests := []struct {
		name           string
		baseline       kasRolloutBaseline
		current        *appsv1.Deployment
		pods           []corev1.Pod
		wantDone       bool
		wantAttributed bool
		wantReason     string
	}{
		{
			name:     "When the ready Deployment still mounts the secret at the baseline generation, it should not be done",
			baseline: testKASBaseline(true),
			current:  testKASDeployment(4, true),
			pods: []corev1.Pod{
				testKASPod("kube-apiserver-7d9f8b6c5d-old01", true),
				testKASPod("kube-apiserver-7d9f8b6c5d-old02", true),
				testKASPod("kube-apiserver-7d9f8b6c5d-old03", true),
			},
			wantReason: "pod template at generation 4 still mounts secret",
		},
		{
			name:       "When the generation advanced but the template still mounts the secret, it should not be done",
			baseline:   testKASBaseline(true),
			current:    testKASDeployment(5, true),
			pods:       testCleanKASPods(),
			wantReason: "pod template at generation 5 still mounts secret",
		},
		{
			name:       "When the template no longer mounts the secret but the generation has not advanced, it should not be done",
			baseline:   testKASBaseline(true),
			current:    testKASDeployment(4, false),
			pods:       testCleanKASPods(),
			wantReason: "generation 4 has not advanced past pre-removal generation 4",
		},
		{
			name:     "When the status has not observed the current generation, it should not be done",
			baseline: testKASBaseline(true),
			current: testKASDeployment(5, false, func(d *appsv1.Deployment) {
				d.Status.ObservedGeneration = 4
			}),
			pods:       testCleanKASPods(),
			wantReason: "generation 5 (observed 4) not rolled out",
		},
		{
			name:     "When fewer replicas than desired are updated, it should not be done",
			baseline: testKASBaseline(true),
			current: testKASDeployment(5, false, func(d *appsv1.Deployment) {
				d.Status.UpdatedReplicas = 2
			}),
			pods:       testCleanKASPods(),
			wantReason: "2 updated",
		},
		{
			name:     "When fewer replicas than desired are ready, it should not be done",
			baseline: testKASBaseline(true),
			current: testKASDeployment(5, false, func(d *appsv1.Deployment) {
				d.Status.ReadyReplicas = 2
			}),
			pods:       testCleanKASPods(),
			wantReason: "2 ready",
		},
		{
			name:     "When fewer replicas than desired are available, it should not be done",
			baseline: testKASBaseline(true),
			current: testKASDeployment(5, false, func(d *appsv1.Deployment) {
				d.Status.AvailableReplicas = 2
				d.Status.UnavailableReplicas = 1
			}),
			pods:       testCleanKASPods(),
			wantReason: "2 available, 1 unavailable",
		},
		{
			name:     "When old replicas are still active, it should not be done",
			baseline: testKASBaseline(true),
			current: testKASDeployment(5, false, func(d *appsv1.Deployment) {
				d.Status.Replicas = 4
			}),
			pods:       testCleanKASPods(),
			wantReason: "4 replicas, 3 updated",
		},
		{
			name:     "When a matching pod is terminating, it should not be done even if the replica counts are complete",
			baseline: testKASBaseline(true),
			current:  testKASDeployment(5, false),
			pods: append(testCleanKASPods(),
				testKASPod("kube-apiserver-7d9f8b6c5d-old01", true, testTerminatingPod)),
			wantReason: "pod kube-apiserver-7d9f8b6c5d-old01 is terminating",
		},
		{
			name:     "When an active pod still mounts the secret, it should not be done",
			baseline: testKASBaseline(true),
			current:  testKASDeployment(5, false),
			pods: []corev1.Pod{
				testKASPod("kube-apiserver-5c4b3a2f1e-new01", false),
				testKASPod("kube-apiserver-5c4b3a2f1e-new02", false),
				testKASPod("kube-apiserver-7d9f8b6c5d-old01", true),
			},
			wantReason: "pod kube-apiserver-7d9f8b6c5d-old01 still mounts secret",
		},
		{
			name:     "When an active pod is running but not ready, it should not be done",
			baseline: testKASBaseline(true),
			current:  testKASDeployment(5, false),
			pods: []corev1.Pod{
				testKASPod("kube-apiserver-5c4b3a2f1e-new01", false),
				testKASPod("kube-apiserver-5c4b3a2f1e-new02", false),
				testKASPod("kube-apiserver-5c4b3a2f1e-new03", false, func(pod *corev1.Pod) {
					pod.Status.Conditions[0].Status = corev1.ConditionFalse
				}),
			},
			wantReason: "pod kube-apiserver-5c4b3a2f1e-new03 is not running and ready",
		},
		{
			name:     "When a new pod is not ready and the replica counts are incomplete, it should name the pod it waits for",
			baseline: testKASBaseline(true),
			current: testKASDeployment(5, false, func(d *appsv1.Deployment) {
				d.Status.ReadyReplicas = 2
				d.Status.AvailableReplicas = 2
				d.Status.UnavailableReplicas = 1
			}),
			pods: []corev1.Pod{
				testKASPod("kube-apiserver-5c4b3a2f1e-new01", false),
				testKASPod("kube-apiserver-5c4b3a2f1e-new02", false),
				testKASPod("kube-apiserver-5c4b3a2f1e-new03", false, func(pod *corev1.Pod) {
					pod.Status.Conditions[0].Status = corev1.ConditionFalse
				}),
			},
			wantReason: "pod kube-apiserver-5c4b3a2f1e-new03 is not running and ready",
		},
		{
			name:     "When there are more active pods than desired replicas, it should not be done",
			baseline: testKASBaseline(true),
			current:  testKASDeployment(5, false),
			pods: append(testCleanKASPods(),
				testKASPod("kube-apiserver-5c4b3a2f1e-new04", false)),
			wantReason: "4 active pods, want 3",
		},
		{
			name:       "When no matching pods are listed, it should not be done",
			baseline:   testKASBaseline(true),
			current:    testKASDeployment(5, false),
			wantReason: "0 active pods, want 3",
		},
		{
			name:     "When desired replicas is zero, it should not be done",
			baseline: testKASBaseline(true),
			current: testKASDeployment(5, false, func(d *appsv1.Deployment) {
				d.Spec.Replicas = ptr.To[int32](0)
				d.Status = appsv1.DeploymentStatus{ObservedGeneration: 5}
			}),
			wantReason: "generation 5 has no desired replicas",
		},
		{
			name:     "When the replica count is unset, it should report that there are no desired replicas",
			baseline: testKASBaseline(true),
			current: testKASDeployment(5, false, func(d *appsv1.Deployment) {
				d.Spec.Replicas = nil
			}),
			pods:       testCleanKASPods(),
			wantReason: "generation 5 has no desired replicas",
		},
		{
			name:     "When an evicted pod from the old template remains, it should ignore it and be done",
			baseline: testKASBaseline(true),
			current:  testKASDeployment(5, false),
			pods: append(testCleanKASPods(),
				testKASPod("kube-apiserver-7d9f8b6c5d-old01", true, func(pod *corev1.Pod) {
					pod.Status.Phase = corev1.PodFailed
					pod.Status.Reason = "Evicted"
				})),
			wantDone:       true,
			wantAttributed: true,
			wantReason:     "generation 5 rolled out without secret example-kas-custom-cert to 3 ready pods",
		},
		{
			name:           "When the generation advanced and all desired pods are ready without the secret, it should be done and attributed",
			baseline:       testKASBaseline(true),
			current:        testKASDeployment(5, false),
			pods:           testCleanKASPods(),
			wantDone:       true,
			wantAttributed: true,
			wantReason:     "generation 5 rolled out without secret example-kas-custom-cert to 3 ready pods (kube-apiserver-5c4b3a2f1e-new01",
		},
		{
			name:       "When the baseline template did not mount the secret and the Deployment is settled, it should be done but not attributed",
			baseline:   testKASBaseline(false),
			current:    testKASDeployment(4, false),
			pods:       testCleanKASPods(),
			wantDone:   true,
			wantReason: "the pre-removal pod template did not mount the secret",
		},
		{
			name:     "When the Deployment was recreated after the baseline, it should be done but not attributed",
			baseline: testKASBaseline(true),
			current: testKASDeployment(1, false, func(d *appsv1.Deployment) {
				d.UID = "9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d"
			}),
			pods:       testCleanKASPods(),
			wantDone:   true,
			wantReason: "the Deployment was recreated",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			done, attributed, reason := namedCertCleanupRolloutStatus(t.Context(), tt.baseline, tt.current, tt.pods)
			g.Expect(done).To(Equal(tt.wantDone), "reason: %s", reason)
			g.Expect(attributed).To(Equal(tt.wantAttributed), "reason: %s", reason)
			g.Expect(reason).To(ContainSubstring(tt.wantReason))
		})
	}
}

func TestWaitForNamedCertCleanupRollout(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add appsv1 to scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add corev1 to scheme: %v", err)
	}

	clientObjects := func(deployment *appsv1.Deployment, pods []corev1.Pod) []crclient.Object {
		objects := []crclient.Object{deployment}
		for i := range pods {
			objects = append(objects, &pods[i])
		}
		return objects
	}

	tests := []struct {
		name        string
		baseline    kasRolloutBaseline
		deployment  *appsv1.Deployment
		pods        []corev1.Pod
		funcs       func(calls map[string]int) interceptor.Funcs
		cancel      bool
		timeout     time.Duration
		wantErr     func(g Gomega, err error)
		wantLogPart string
	}{
		{
			name:       "When the Deployment has rolled out without the secret, it should return nil",
			baseline:   testKASBaseline(true),
			deployment: testKASDeployment(5, false),
			pods:       testCleanKASPods(),
			timeout:    time.Second,
			wantErr: func(g Gomega, err error) {
				g.Expect(err).NotTo(HaveOccurred())
			},
			wantLogPart: "generation 5 rolled out without secret",
		},
		{
			name:       "When the rollout never completes, it should return a timeout error with the last unmet requirement",
			baseline:   testKASBaseline(true),
			deployment: testKASDeployment(4, true),
			pods:       testCleanKASPods(),
			timeout:    200 * time.Millisecond,
			wantErr: func(g Gomega, err error) {
				g.Expect(err).To(HaveOccurred())
				g.Expect(wait.Interrupted(err)).To(BeTrue(), "expected a wait timeout, got %v", err)
				g.Expect(err.Error()).To(ContainSubstring("pod template at generation 4 still mounts secret"))
			},
		},
		{
			name:       "When the context is canceled, it should return promptly with the cancellation",
			baseline:   testKASBaseline(true),
			deployment: testKASDeployment(4, true),
			pods:       testCleanKASPods(),
			cancel:     true,
			timeout:    time.Minute,
			wantErr: func(g Gomega, err error) {
				g.Expect(err).To(MatchError(context.Canceled))
			},
		},
		{
			name:       "When the baseline did not mount the secret and the Deployment is settled, it should report the rollout as not observed",
			baseline:   testKASBaseline(false),
			deployment: testKASDeployment(4, false),
			pods:       testCleanKASPods(),
			timeout:    time.Second,
			wantErr: func(g Gomega, err error) {
				g.Expect(err).To(MatchError(errNamedCertRolloutNotObserved))
				g.Expect(err.Error()).To(ContainSubstring("the pre-removal pod template did not mount the secret"))
			},
		},
		{
			name:       "When the first get and list calls fail, it should keep polling and return nil",
			baseline:   testKASBaseline(true),
			deployment: testKASDeployment(5, false),
			pods:       testCleanKASPods(),
			timeout:    time.Second,
			funcs: func(calls map[string]int) interceptor.Funcs {
				return interceptor.Funcs{
					Get: func(ctx context.Context, c crclient.WithWatch, key crclient.ObjectKey, obj crclient.Object, opts ...crclient.GetOption) error {
						calls["get"]++
						if calls["get"] == 1 {
							return errors.New("etcdserver: request timed out")
						}
						return c.Get(ctx, key, obj, opts...)
					},
					List: func(ctx context.Context, c crclient.WithWatch, list crclient.ObjectList, opts ...crclient.ListOption) error {
						calls["list"]++
						if calls["list"] == 1 {
							return errors.New("etcdserver: leader changed")
						}
						return c.List(ctx, list, opts...)
					},
				}
			},
			wantErr: func(g Gomega, err error) {
				g.Expect(err).NotTo(HaveOccurred())
			},
			wantLogPart: "failed to list pods: etcdserver: leader changed",
		},
		{
			name:       "When an old pod is still terminating at first, it should log the progress and return nil once it is gone",
			baseline:   testKASBaseline(true),
			deployment: testKASDeployment(5, false),
			pods:       testCleanKASPods(),
			timeout:    time.Second,
			funcs: func(calls map[string]int) interceptor.Funcs {
				return interceptor.Funcs{
					List: func(ctx context.Context, c crclient.WithWatch, list crclient.ObjectList, opts ...crclient.ListOption) error {
						if err := c.List(ctx, list, opts...); err != nil {
							return err
						}
						calls["list"]++
						if calls["list"] == 1 {
							podList := list.(*corev1.PodList)
							podList.Items = append(podList.Items, testKASPod("kube-apiserver-7d9f8b6c5d-old01", true, testTerminatingPod))
						}
						return nil
					},
				}
			},
			wantErr: func(g Gomega, err error) {
				g.Expect(err).NotTo(HaveOccurred())
			},
			wantLogPart: "pod kube-apiserver-7d9f8b6c5d-old01 is terminating",
		},
		{
			name:     "When the Deployment selector is invalid, it should return an error without waiting for the timeout",
			baseline: testKASBaseline(true),
			deployment: testKASDeployment(5, false, func(d *appsv1.Deployment) {
				d.Spec.Selector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "app", Operator: "Matches"}}}
			}),
			timeout: time.Minute,
			wantErr: func(g Gomega, err error) {
				g.Expect(err).To(HaveOccurred())
				g.Expect(wait.Interrupted(err)).To(BeFalse(), "expected the selector error, got %v", err)
				g.Expect(err.Error()).To(ContainSubstring("invalid selector"))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(clientObjects(tt.deployment, tt.pods)...)
			if tt.funcs != nil {
				builder = builder.WithInterceptorFuncs(tt.funcs(map[string]int{}))
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.cancel {
				cancel()
			}
			var logs []string
			logf := func(format string, args ...any) {
				logs = append(logs, fmt.Sprintf(format, args...))
			}

			start := time.Now()
			err := waitForNamedCertCleanupRollout(ctx, logf, builder.Build(), tt.baseline, 10*time.Millisecond, tt.timeout)

			tt.wantErr(g, err)
			g.Expect(time.Since(start)).To(BeNumerically("<", 10*time.Second), "the wait should be bounded by its timeout or context")
			if tt.wantLogPart != "" {
				g.Expect(strings.Join(logs, "\n")).To(ContainSubstring(tt.wantLogPart))
			}
		})
	}
}
