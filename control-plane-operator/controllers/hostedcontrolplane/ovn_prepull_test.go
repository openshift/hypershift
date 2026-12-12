package hostedcontrolplane

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/imageprovider"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/config"
	"github.com/openshift/hypershift/support/podspec"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestReconcileOVNImagePrePullJob(t *testing.T) {
	t.Run("When OVNKubernetes is configured, it should create a compliant colocation-affine pre-pull Job idempotently", func(t *testing.T) {
		g := NewWithT(t)
		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "clusters-example",
				UID:       "test-uid",
			},
			Spec: hyperv1.HostedControlPlaneSpec{
				Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
				Networking: hyperv1.ClusterNetworking{
					NetworkType: hyperv1.OVNKubernetes,
				},
			},
		}

		fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
		r := &HostedControlPlaneReconciler{
			Client:                    fakeClient,
			SetDefaultSecurityContext: true,
			DefaultSecurityContextUID: 1001,
		}
		imgProvider := imageprovider.NewFromImages(map[string]string{
			"ovn-kubernetes": "quay.io/example/ovn-kubernetes@sha256:abc",
		})

		g.Expect(r.reconcileOVNImagePrePullJob(t.Context(), hcp, imgProvider)).To(Succeed())

		job := &batchv1.Job{}
		g.Expect(fakeClient.Get(t.Context(), client.ObjectKey{
			Namespace: hcp.Namespace,
			Name:      ovnImagePrePullJobName,
		}, job)).To(Succeed())

		g.Expect(job.OwnerReferences).To(HaveLen(1))
		g.Expect(job.Spec.ActiveDeadlineSeconds).To(Equal(ptr.To(int64(600))))
		g.Expect(job.Spec.TTLSecondsAfterFinished).To(Equal(ptr.To(int32(1800))))
		g.Expect(job.Spec.Template.Annotations).To(HaveKeyWithValue(config.PodSafeToEvictLocalVolumesKey, podspec.PodTmpDirMountName))
		g.Expect(job.Spec.Template.Labels).To(HaveKeyWithValue(ovnPrePullColocationLabelKey, hcp.Namespace))
		g.Expect(job.Spec.Template.Spec.AutomountServiceAccountToken).To(Equal(ptr.To(false)))
		g.Expect(job.Spec.Template.Spec.ImagePullSecrets).To(ContainElement(corev1.LocalObjectReference{Name: "pull-secret"}))
		g.Expect(job.Spec.Template.Spec.SecurityContext.RunAsUser).To(Equal(ptr.To(int64(1001))))
		g.Expect(job.Spec.Template.Spec.Tolerations).To(HaveLen(2))
		g.Expect(job.Spec.Template.Spec.Affinity.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution).To(HaveLen(1))
		g.Expect(job.Spec.Template.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution).To(HaveLen(2))

		g.Expect(job.Spec.Template.Spec.Containers).To(HaveLen(1))
		c := job.Spec.Template.Spec.Containers[0]
		g.Expect(c.Image).To(Equal("quay.io/example/ovn-kubernetes@sha256:abc"))
		g.Expect(c.ImagePullPolicy).To(Equal(corev1.PullIfNotPresent))
		g.Expect(c.TerminationMessagePolicy).To(Equal(corev1.TerminationMessageFallbackToLogsOnError))
		g.Expect(c.SecurityContext.ReadOnlyRootFilesystem).To(Equal(ptr.To(true)))
		g.Expect(c.Resources.Requests).To(HaveKey(corev1.ResourceCPU))
		g.Expect(c.Resources.Requests).To(HaveKey(corev1.ResourceMemory))
		g.Expect(c.VolumeMounts).To(ContainElement(corev1.VolumeMount{
			Name:      podspec.PodTmpDirMountName,
			MountPath: podspec.PodTmpDirMountPath,
		}))

		// Second call should be a no-op.
		g.Expect(r.reconcileOVNImagePrePullJob(t.Context(), hcp, imgProvider)).To(Succeed())
	})

	t.Run("When NetworkType is not OVNKubernetes, it should skip creating the pre-pull Job", func(t *testing.T) {
		g := NewWithT(t)
		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "clusters-example",
			},
			Spec: hyperv1.HostedControlPlaneSpec{
				Networking: hyperv1.ClusterNetworking{
					NetworkType: hyperv1.Other,
				},
			},
		}

		fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
		r := &HostedControlPlaneReconciler{Client: fakeClient}
		imgProvider := imageprovider.NewFromImages(map[string]string{
			"ovn-kubernetes": "quay.io/example/ovn-kubernetes@sha256:abc",
		})

		g.Expect(r.reconcileOVNImagePrePullJob(t.Context(), hcp, imgProvider)).To(Succeed())
		jobs := &batchv1.JobList{}
		g.Expect(fakeClient.List(t.Context(), jobs)).To(Succeed())
		g.Expect(jobs.Items).To(BeEmpty())
	})

	t.Run("When ovnkube-control-plane Deployment already exists, it should skip creating the pre-pull Job", func(t *testing.T) {
		g := NewWithT(t)
		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "clusters-example",
			},
			Spec: hyperv1.HostedControlPlaneSpec{
				Networking: hyperv1.ClusterNetworking{
					NetworkType: hyperv1.OVNKubernetes,
				},
			},
		}
		existingOVN := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      ovnKubeControlPlaneName,
				Namespace: hcp.Namespace,
			},
		}

		fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(existingOVN).Build()
		r := &HostedControlPlaneReconciler{Client: fakeClient}
		imgProvider := imageprovider.NewFromImages(map[string]string{
			"ovn-kubernetes": "quay.io/example/ovn-kubernetes@sha256:abc",
		})

		g.Expect(r.reconcileOVNImagePrePullJob(t.Context(), hcp, imgProvider)).To(Succeed())
		jobs := &batchv1.JobList{}
		g.Expect(fakeClient.List(t.Context(), jobs)).To(Succeed())
		g.Expect(jobs.Items).To(BeEmpty())
	})

	t.Run("When HostedControlPlaneAvailable is True, it should skip creating the pre-pull Job", func(t *testing.T) {
		g := NewWithT(t)
		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "clusters-example",
			},
			Spec: hyperv1.HostedControlPlaneSpec{
				Networking: hyperv1.ClusterNetworking{
					NetworkType: hyperv1.OVNKubernetes,
				},
			},
			Status: hyperv1.HostedControlPlaneStatus{
				Conditions: []metav1.Condition{
					{
						Type:   string(hyperv1.HostedControlPlaneAvailable),
						Status: metav1.ConditionTrue,
					},
				},
			},
		}

		fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
		r := &HostedControlPlaneReconciler{Client: fakeClient}
		imgProvider := imageprovider.NewFromImages(map[string]string{
			"ovn-kubernetes": "quay.io/example/ovn-kubernetes@sha256:abc",
		})

		g.Expect(r.reconcileOVNImagePrePullJob(t.Context(), hcp, imgProvider)).To(Succeed())
		jobs := &batchv1.JobList{}
		g.Expect(fakeClient.List(t.Context(), jobs)).To(Succeed())
		g.Expect(jobs.Items).To(BeEmpty())
	})

	t.Run("When HCP is being deleted, it should skip creating the pre-pull Job", func(t *testing.T) {
		g := NewWithT(t)
		now := metav1.Now()
		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "example",
				Namespace:         "clusters-example",
				DeletionTimestamp: &now,
			},
			Spec: hyperv1.HostedControlPlaneSpec{
				Networking: hyperv1.ClusterNetworking{
					NetworkType: hyperv1.OVNKubernetes,
				},
			},
		}

		fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).Build()
		r := &HostedControlPlaneReconciler{Client: fakeClient}
		imgProvider := imageprovider.NewFromImages(map[string]string{
			"ovn-kubernetes": "quay.io/example/ovn-kubernetes@sha256:abc",
		})

		g.Expect(r.reconcileOVNImagePrePullJob(t.Context(), hcp, imgProvider)).To(Succeed())
		jobs := &batchv1.JobList{}
		g.Expect(fakeClient.List(t.Context(), jobs)).To(Succeed())
		g.Expect(jobs.Items).To(BeEmpty())
	})
}
