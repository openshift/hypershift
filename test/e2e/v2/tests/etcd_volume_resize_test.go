//go:build e2ev2

package tests

import (
	"fmt"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/imageregistry"
	"github.com/openshift/hypershift/test/e2e/v2/internal"

	configv1 "github.com/openshift/api/config/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("[sig-hypershift][Jira:Hypershift][Feature:EtcdVolumeResize] Etcd Volume Resize",
	Label("lifecycle", "etcd-volume-resize", internal.InformingLabel), Ordered, func() {
		// The first spec permanently grows the etcd volumes of the shared HostedCluster. The size cannot be
		// decreased, so there is no original state to restore: run it after the other specs that use the cluster.
		It("When the etcd volume size is increased, it should expand the volumes without restarting etcd", func() {
			tc := internal.GetTestContext()
			Expect(tc).NotTo(BeNil(), "test context should be set up in BeforeSuite")

			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred(), "failed to get the HostedCluster")
			managed := hc.Spec.Etcd.Managed
			if hc.Spec.Etcd.ManagementType != hyperv1.Managed || managed == nil || managed.Storage.Type != hyperv1.PersistentVolumeEtcdStorage {
				Skip("test requires managed etcd on persistent volumes")
			}
			if !etcdVolumeExpansionEnabled(tc) {
				Skip("test requires the EtcdVolumeExpansion feature gate, enabled by TechPreviewNoUpgrade on the HyperShift Operator")
			}
			// Also before the size changes: it would stay held on the HostedCluster and cannot be lowered.
			if !controlPlaneOperatorSupportsEtcdVolumeExpansion(tc, hc) {
				Skip("test requires a control plane operator image with the " + etcdVolumeExpansionLabel + " label")
			}

			sts, pods := getEtcdStsAndPods(tc.Context, tc.MgmtClient, tc.ControlPlaneNamespace)
			Expect(pods.Items).To(HaveLen(int(ptr.Deref(sts.Spec.Replicas, 1))), "every etcd member should be present")
			podUIDs := map[string]types.UID{}
			containers := containerInstances(pods.Items)
			var pvcKeys []crclient.ObjectKey
			var largest resource.Quantity
			Expect(pods.Items).NotTo(BeEmpty(), "etcd should have pods")
			for _, pod := range pods.Items {
				podUIDs[pod.Name] = pod.UID
				data := slices.IndexFunc(pod.Spec.Volumes, func(v corev1.Volume) bool {
					return v.Name == "data" && v.PersistentVolumeClaim != nil
				})
				Expect(data).To(BeNumerically(">=", 0), "pod %s should mount a data PVC", pod.Name)
				key := crclient.ObjectKey{Namespace: pod.Namespace, Name: pod.Spec.Volumes[data].PersistentVolumeClaim.ClaimName}
				pvc := &corev1.PersistentVolumeClaim{}
				Expect(tc.MgmtClient.Get(tc.Context, key, pvc)).To(Succeed(), "failed to get PVC %s", key)

				className := ptr.Deref(pvc.Spec.StorageClassName, "")
				if className == "" {
					Skip("etcd PVC " + key.Name + " has no StorageClass")
				}
				class := &storagev1.StorageClass{}
				Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKey{Name: className}, class)).To(Succeed(), "failed to get StorageClass %s", className)
				if !ptr.Deref(class.AllowVolumeExpansion, false) {
					Skip("StorageClass " + className + " does not allow volume expansion")
				}

				// A resize already in progress could reach the new size without this spec's edit.
				request := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
				capacity := pvc.Status.Capacity[corev1.ResourceStorage]
				Expect(capacity.Cmp(request)).To(BeNumerically(">=", 0), "PVC %s should have no resize in progress, requests %s and has %s", key.Name, request.String(), capacity.String())

				pvcKeys = append(pvcKeys, key)
				for _, current := range []resource.Quantity{request, capacity} {
					if current.Cmp(largest) > 0 {
						largest = current.DeepCopy()
					}
				}
			}

			if pv := managed.Storage.PersistentVolume; pv != nil && pv.Size != nil && pv.Size.Cmp(largest) > 0 {
				largest = *pv.Size
			}
			size := largest.DeepCopy()
			size.Add(resource.MustParse("1Gi"))

			setSize := func(size resource.Quantity) error {
				current, err := tc.GetHostedCluster()
				if err != nil {
					return err
				}
				patch := crclient.MergeFrom(current.DeepCopy())
				if current.Spec.Etcd.Managed.Storage.PersistentVolume == nil {
					current.Spec.Etcd.Managed.Storage.PersistentVolume = &hyperv1.PersistentVolumeEtcdStorageSpec{}
				}
				current.Spec.Etcd.Managed.Storage.PersistentVolume.Size = &size
				return tc.MgmtClient.Patch(tc.Context, current, patch)
			}
			// Start from a healthy etcd: a problem left by an earlier spec fails here, not in the resize.
			Expect(etcdComponentProblem(Default, tc)).To(BeEmpty(), "etcd should be healthy before the volumes resize")

			Expect(setSize(size)).To(Succeed(), "failed to increase etcd volume size to %s", size.String())

			// Eventually retries until it passes, so record any unhealthy sample instead of failing the poll.
			// A sample is lost when reading the component fails or the problem is shorter than the polling interval.
			var unhealthy []string
			defer func() {
				if len(unhealthy) > 0 {
					AddReportEntry("etcd health samples while the volumes resized", strings.Join(unhealthy, "\n"))
				}
			}()
			Eventually(func(g Gomega) {
				if problem := etcdComponentProblem(g, tc); problem != "" {
					unhealthy = append(unhealthy, problem)
				}
				for _, key := range pvcKeys {
					pvc := &corev1.PersistentVolumeClaim{}
					g.Expect(tc.MgmtClient.Get(tc.Context, key, pvc)).To(Succeed(), "failed to get PVC %s", key)
					request := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
					g.Expect(request.Cmp(size)).To(BeZero(), "PVC %s requests %s, want %s", key.Name, request.String(), size.String())
					capacity := pvc.Status.Capacity[corev1.ResourceStorage]
					g.Expect(capacity.Cmp(size)).To(BeNumerically(">=", 0), "PVC %s capacity is %s, want %s", key.Name, capacity.String(), size.String())
				}
				current, err := tc.GetHostedCluster()
				g.Expect(err).NotTo(HaveOccurred(), "failed to get the HostedCluster")
				condition := meta.FindStatusCondition(current.Status.Conditions, string(hyperv1.EtcdVolumeSizeUpToDate))
				g.Expect(condition).NotTo(BeNil(), "condition %s is missing", hyperv1.EtcdVolumeSizeUpToDate)
				g.Expect(condition.Status).To(Equal(metav1.ConditionTrue), "reason %s: %s", condition.Reason, condition.Message)
				g.Expect(condition.ObservedGeneration).To(Equal(current.Generation), "condition %s is stale", condition.Type)
			}).WithContext(tc.Context).WithTimeout(15 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())

			Expect(unhealthy).To(BeEmpty(), "etcd should stay healthy while the volumes resize")

			Consistently(func(g Gomega) {
				g.Expect(etcdComponentProblem(g, tc)).To(BeEmpty(), "etcd should stay healthy after the volumes resize")
			}).WithContext(tc.Context).WithTimeout(2 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())

			_, after := getEtcdStsAndPods(tc.Context, tc.MgmtClient, tc.ControlPlaneNamespace)
			afterUIDs := map[string]types.UID{}
			for _, pod := range after.Items {
				afterUIDs[pod.Name] = pod.UID
			}
			Expect(afterUIDs).To(Equal(podUIDs), "etcd pods should not be recreated by a volume expansion")
			Expect(containerInstances(after.Items)).To(Equal(containers), "etcd containers should not restart during a volume expansion")
		})

		// Ordered keeps this check after the expansion; it does not depend on it. It is a dry run, so a
		// regression in the validation cannot lower the size of the shared HostedCluster.
		It("When the etcd volume size is decreased, it should reject the change", func() {
			tc := internal.GetTestContext()
			Expect(tc).NotTo(BeNil(), "test context should be set up in BeforeSuite")

			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred(), "failed to get the HostedCluster")
			managed := hc.Spec.Etcd.Managed
			if hc.Spec.Etcd.ManagementType != hyperv1.Managed || managed == nil || managed.Storage.PersistentVolume == nil || managed.Storage.PersistentVolume.Size == nil {
				Skip("test requires a managed etcd volume size")
			}

			smaller := managed.Storage.PersistentVolume.Size.DeepCopy()
			smaller.Sub(resource.MustParse("1Gi"))
			patch := crclient.MergeFrom(hc.DeepCopy())
			hc.Spec.Etcd.Managed.Storage.PersistentVolume.Size = &smaller
			err = tc.MgmtClient.Patch(tc.Context, hc, patch, crclient.DryRunAll)

			Expect(err).To(HaveOccurred(), "decreasing the size to %s should be rejected", smaller.String())
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "decreasing the size to %s should be rejected as invalid, got: %v", smaller.String(), err)
			Expect(err.Error()).To(ContainSubstring("etcd persistentVolume size cannot be decreased"), "the rejection should name the size rule")
		})
	})

// etcdVolumeExpansionEnabled reports whether the HyperShift Operator runs with the feature set
// that applies a larger etcd size. It is checked first because the size cannot be decreased.
func etcdVolumeExpansionEnabled(tc *internal.TestContext) bool {
	GinkgoHelper()
	operator := &appsv1.Deployment{}
	Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKey{Namespace: "hypershift", Name: "operator"}, operator)).To(Succeed(), "failed to get the HyperShift Operator deployment")
	return slices.ContainsFunc(operator.Spec.Template.Spec.Containers, func(c corev1.Container) bool {
		return slices.Contains(c.Env, corev1.EnvVar{Name: "HYPERSHIFT_FEATURESET", Value: string(configv1.TechPreviewNoUpgrade)})
	})
}

const etcdVolumeExpansionLabel = "io.openshift.hypershift.control-plane-operator-supports-etcd-volume-expansion"

// controlPlaneOperatorSupportsEtcdVolumeExpansion reports whether the running control plane operator
// image has the label the HyperShift Operator requires before it propagates a larger etcd size.
func controlPlaneOperatorSupportsEtcdVolumeExpansion(tc *internal.TestContext, hc *hyperv1.HostedCluster) bool {
	GinkgoHelper()
	operator := &appsv1.Deployment{}
	Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKey{Namespace: tc.ControlPlaneNamespace, Name: "control-plane-operator"}, operator)).To(Succeed(), "failed to get the control plane operator deployment")
	i := slices.IndexFunc(operator.Spec.Template.Spec.Containers, func(c corev1.Container) bool { return c.Name == "control-plane-operator" })
	Expect(i).To(BeNumerically(">=", 0), "the deployment should have a control-plane-operator container")

	pullSecret := &corev1.Secret{}
	Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKey{Namespace: hc.Namespace, Name: hc.Spec.PullSecret.Name}, pullSecret)).To(Succeed(), "failed to get the pull secret")

	image := operator.Spec.Template.Spec.Containers[i].Image
	labels, err := imageregistry.GetControlPlaneOperatorImageLabels(tc.Context, hc, image, pullSecret.Data[corev1.DockerConfigJsonKey], &imageregistry.RegistryClientImageMetadataProvider{})
	Expect(err).NotTo(HaveOccurred(), "failed to read the labels of %s", image)
	_, found := labels[etcdVolumeExpansionLabel]
	return found
}

// containerInstances identifies the running etcd container of every pod, keyed by pod name, and
// requires one to be running. A sidecar restarting does not restart etcd, so only etcd is
// compared. The ID also catches a restart that left the restart count reset.
func containerInstances(pods []corev1.Pod) map[string]string {
	GinkgoHelper()
	instances := map[string]string{}
	for _, pod := range pods {
		i := slices.IndexFunc(pod.Status.ContainerStatuses, func(s corev1.ContainerStatus) bool {
			return s.Name == "etcd" && s.State.Running != nil && s.ContainerID != ""
		})
		Expect(i).To(BeNumerically(">=", 0), "pod %s should have a running etcd container, statuses: %v", pod.Name, pod.Status.ContainerStatuses)
		status := pod.Status.ContainerStatuses[i]
		instances[pod.Name] = fmt.Sprintf("restarts=%d id=%s", status.RestartCount, status.ContainerID)
	}
	return instances
}

// etcdComponentProblem returns why the etcd ControlPlaneComponent is not available and rolled
// out, or an empty string when it is.
func etcdComponentProblem(g Gomega, tc *internal.TestContext) string {
	GinkgoHelper()
	component := &hyperv1.ControlPlaneComponent{}
	g.Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKey{Namespace: tc.ControlPlaneNamespace, Name: "etcd"}, component)).To(Succeed(), "failed to get the etcd ControlPlaneComponent")
	for _, conditionType := range []hyperv1.ConditionType{hyperv1.ControlPlaneComponentAvailable, hyperv1.ControlPlaneComponentRolloutComplete} {
		if !meta.IsStatusConditionTrue(component.Status.Conditions, string(conditionType)) {
			return fmt.Sprintf("etcd ControlPlaneComponent is not %s, conditions: %v", conditionType, component.Status.Conditions)
		}
	}
	return ""
}
