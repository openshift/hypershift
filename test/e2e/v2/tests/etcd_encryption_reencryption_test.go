//go:build e2ev2

/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package tests

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	awsutil "github.com/openshift/hypershift/cmd/infra/aws/util"
	secretencryption "github.com/openshift/hypershift/support/secretencryption"
	"github.com/openshift/hypershift/test/e2e/v2/internal"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// kasMaxAllowedRestarts is the per-rotation restart delta ceiling checked after
// re-encryption completes. One restart is expected (KAS rolls out with the updated
// EncryptionConfiguration); 2 allows a single transient failure without masking a
// true crash loop. Checked as a delta from a pre-rotation baseline to avoid false
// failures from restarts that occurred before the test on a shared cluster.
const kasMaxAllowedRestarts = int32(2)

var _ = Describe("[sig-hypershift][Jira:Hypershift] Etcd Encryption Re-encryption",
	Label("lifecycle", "etcd-encryption-reencryption"), func() {
		var testCtx *internal.TestContext

		BeforeEach(func() {
			testCtx = internal.GetTestContext()
			Expect(testCtx).NotTo(BeNil(), "test context should be set up in BeforeSuite")

			hc, err := testCtx.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			if hc.Spec.SecretEncryption == nil {
				Skip("SecretEncryption is not configured on this hosted cluster")
			}
		})

		RegisterEtcdEncryptionReencryptionTests(func() *internal.TestContext { return testCtx })
	})

// RegisterEtcdEncryptionReencryptionTests registers all re-encryption lifecycle tests.
func RegisterEtcdEncryptionReencryptionTests(getTestCtx internal.TestContextGetter) {
	AWSKMSKeyRotationTest(getTestCtx)
	AzureKMSKeyRotationTest(getTestCtx)
	AzureKMSConsecutiveKeyRotationTest(getTestCtx)
	ConditionBubbleUpTest(getTestCtx)
}

// waitForReEncryptionStarted waits until TargetKey.Provider is non-empty (the reconciler
// has started a rotation) and EtcdDataEncryptionUpToDate is False (the in-progress condition
// is set). Together these assert the not-True step of the True → False → True lifecycle.
// TargetKey is a level trigger set for the duration of the rotation, so it cannot be missed
// regardless of poll interval.
func waitForReEncryptionStarted(g Gomega, ctx context.Context, mgmtClient crclient.Client, hcKey crclient.ObjectKey, timeout time.Duration) {
	GinkgoHelper()
	g.Eventually(func(g Gomega) {
		hc := &hyperv1.HostedCluster{}
		g.Expect(mgmtClient.Get(ctx, hcKey, hc)).To(Succeed())
		g.Expect(hc.Status.SecretEncryption.TargetKey.Provider).NotTo(BeEmpty(),
			"TargetKey.Provider should be set once rotation has started")
		cond := meta.FindStatusCondition(hc.Status.Conditions, string(hyperv1.EtcdDataEncryptionUpToDate))
		g.Expect(cond).NotTo(BeNil(), "EtcdDataEncryptionUpToDate condition should exist during rotation")
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse),
			"EtcdDataEncryptionUpToDate should be False while rotation is in progress, got reason=%s message=%s",
			cond.Reason, cond.Message)
	}, timeout, 5*time.Second).WithContext(ctx).Should(Succeed())
}

func waitForReEncryptionComplete(g Gomega, ctx context.Context, mgmtClient crclient.Client, hcKey crclient.ObjectKey, timeout time.Duration) {
	GinkgoHelper()
	g.Eventually(func(g Gomega) {
		hc := &hyperv1.HostedCluster{}
		g.Expect(mgmtClient.Get(ctx, hcKey, hc)).To(Succeed())
		cond := meta.FindStatusCondition(hc.Status.Conditions, string(hyperv1.EtcdDataEncryptionUpToDate))
		g.Expect(cond).NotTo(BeNil(), "EtcdDataEncryptionUpToDate condition should exist")
		g.Expect(cond.Status).To(Equal(metav1.ConditionTrue),
			"EtcdDataEncryptionUpToDate should be True, got reason=%s message=%s", cond.Reason, cond.Message)
	}, timeout, 15*time.Second).WithContext(ctx).Should(Succeed())
}

func verifyReEncryptionStatus(g Gomega, hc *hyperv1.HostedCluster, expectedProvider hyperv1.SecretEncryptionProvider) {
	GinkgoHelper()
	g.Expect(hc.Status.SecretEncryption.ActiveKey.Provider).To(Equal(expectedProvider),
		"activeKey provider should be %s", expectedProvider)
	g.Expect(hc.Status.SecretEncryption.TargetKey.Provider).To(BeEmpty(),
		"targetKey should be empty after completed rotation")
	g.Expect(hc.Status.SecretEncryption.History).NotTo(BeEmpty(),
		"history should have at least one entry")
	g.Expect(hc.Status.SecretEncryption.History[0].State).To(Equal(hyperv1.EncryptionMigrationStateCompleted),
		"most recent history entry should be Completed")
	g.Expect(hc.Status.SecretEncryption.History[0].From.Provider).To(Equal(expectedProvider),
		"history[0].from.provider should be %s", expectedProvider)
	g.Expect(hc.Status.SecretEncryption.History[0].To.Provider).To(Equal(expectedProvider),
		"history[0].to.provider should be %s", expectedProvider)
	g.Expect(hc.Status.SecretEncryption.History[0].StartedTime.IsZero()).To(BeFalse(),
		"history[0].startedTime should be set")
	g.Expect(hc.Status.SecretEncryption.History[0].CompletionTime.IsZero()).To(BeFalse(),
		"history[0].completionTime should be set")

	// Verify that the history fingerprints reflect the actual key rotation.
	// From.Fingerprint and To.Fingerprint must differ (the key actually changed),
	// and To.Fingerprint must match the current ActiveKey (the rotation targeted the right key).
	var kvType hyperv1.AzureKMSKeyVaultType
	if hc.Spec.SecretEncryption.KMS != nil && hc.Spec.SecretEncryption.KMS.Azure != nil {
		kvType = hc.Spec.SecretEncryption.KMS.Azure.KeyVaultType
	}
	activeFP := secretencryption.FingerprintFromKeyStatus(&hc.Status.SecretEncryption.ActiveKey, kvType)
	g.Expect(activeFP).NotTo(BeEmpty(), "could not compute fingerprint from ActiveKey")
	g.Expect(hc.Status.SecretEncryption.History[0].To.Fingerprint).To(Equal(activeFP),
		"history[0].to.fingerprint should match the current active key fingerprint")
	g.Expect(hc.Status.SecretEncryption.History[0].From.Fingerprint).NotTo(Equal(activeFP),
		"history[0].from.fingerprint should differ from to.fingerprint — rotation must change the key")
}

// captureKASPodUIDs returns the UID set of all current kube-apiserver pods. Used as a
// baseline before a rotation so waitForStage1KASPodsRunning can distinguish pre-rotation
// pods from newly-created stage-1 rollout pods.
func captureKASPodUIDs(g Gomega, ctx context.Context, mgmtClient crclient.Client, controlPlaneNamespace string) map[string]bool {
	GinkgoHelper()
	podList := &corev1.PodList{}
	g.Expect(mgmtClient.List(ctx, podList,
		crclient.InNamespace(controlPlaneNamespace),
		crclient.MatchingLabels{"app": "kube-apiserver"},
	)).To(Succeed())
	uids := make(map[string]bool, len(podList.Items))
	for _, pod := range podList.Items {
		uids[string(pod.UID)] = true
	}
	return uids
}

// waitForStage1KASPodsRunning blocks until at least one KAS pod whose UID is NOT in
// preRotationUIDs has its kube-apiserver container in Running state. This ensures
// midRotation callbacks fire against actual stage-1 pods — waitForReEncryptionStarted
// returns as soon as the controller flips EtcdDataEncryptionUpToDate=False, which
// happens before the stage-1 rollout starts, so without this wait the callback would
// read pre-rotation pod logs instead of stage-1 logs.
func waitForStage1KASPodsRunning(g Gomega, ctx context.Context, mgmtClient crclient.Client, controlPlaneNamespace string, preRotationUIDs map[string]bool, timeout time.Duration) {
	GinkgoHelper()
	g.Eventually(func(g Gomega) {
		podList := &corev1.PodList{}
		g.Expect(mgmtClient.List(ctx, podList,
			crclient.InNamespace(controlPlaneNamespace),
			crclient.MatchingLabels{"app": "kube-apiserver"},
		)).To(Succeed())
		var newRunning int
		for _, pod := range podList.Items {
			if preRotationUIDs[string(pod.UID)] {
				continue
			}
			for _, cs := range pod.Status.ContainerStatuses {
				if cs.Name == "kube-apiserver" && cs.State.Running != nil {
					newRunning++
				}
			}
		}
		g.Expect(newRunning).To(BeNumerically(">=", 1),
			"waiting for at least one stage-1 KAS pod with a running kube-apiserver container")
	}, timeout, 15*time.Second).WithContext(ctx).Should(Succeed())
}

// captureKASRestartCounts snapshots the current restart count of every KAS pod container.
// Pass the result to verifyKASHealth to measure only the delta introduced by the rotation,
// avoiding false failures from restarts that already occurred on the shared cluster.
func captureKASRestartCounts(g Gomega, ctx context.Context, mgmtClient crclient.Client, controlPlaneNamespace string) map[string]int32 {
	GinkgoHelper()
	kasPods := &corev1.PodList{}
	g.Expect(mgmtClient.List(ctx, kasPods,
		crclient.InNamespace(controlPlaneNamespace),
		crclient.MatchingLabels{"app": "kube-apiserver"},
	)).To(Succeed())
	counts := make(map[string]int32)
	for _, pod := range kasPods.Items {
		for _, cs := range pod.Status.ContainerStatuses {
			counts[pod.Name+"/"+cs.Name] = cs.RestartCount
		}
	}
	return counts
}

// verifyKASHealth polls until all KAS pods are Running and no container's restart count
// has increased by more than kasMaxAllowedRestarts since the preRotationRestarts snapshot.
// Containers absent from the snapshot (new pods after a rollout) are compared against 0.
func verifyKASHealth(g Gomega, ctx context.Context, mgmtClient crclient.Client, controlPlaneNamespace string, preRotationRestarts map[string]int32) {
	GinkgoHelper()
	g.Eventually(func(g Gomega) {
		kasPods := &corev1.PodList{}
		g.Expect(mgmtClient.List(ctx, kasPods,
			crclient.InNamespace(controlPlaneNamespace),
			crclient.MatchingLabels{"app": "kube-apiserver"},
		)).To(Succeed())
		g.Expect(kasPods.Items).NotTo(BeEmpty(),
			"expected at least one kube-apiserver pod in namespace %s", controlPlaneNamespace)

		for _, pod := range kasPods.Items {
			// Check the kube-apiserver container's Ready field rather than pod phase:
			// a running sidecar keeps pod.Status.Phase == Running even when the KAS
			// container itself is terminated or not yet ready.
			var kasCS *corev1.ContainerStatus
			for i := range pod.Status.ContainerStatuses {
				if pod.Status.ContainerStatuses[i].Name == "kube-apiserver" {
					kasCS = &pod.Status.ContainerStatuses[i]
					break
				}
			}
			g.Expect(kasCS).NotTo(BeNil(),
				"KAS pod %s has no kube-apiserver container status", pod.Name)
			g.Expect(kasCS.Ready).To(BeTrue(),
				"KAS pod %s kube-apiserver container is not ready", pod.Name)

			for _, cs := range pod.Status.ContainerStatuses {
				if cs.State.Waiting != nil {
					g.Expect(cs.State.Waiting.Reason).NotTo(Equal("CrashLoopBackOff"),
						"KAS pod %s container %s is in CrashLoopBackOff", pod.Name, cs.Name)
				}
				baseline := preRotationRestarts[pod.Name+"/"+cs.Name]
				delta := cs.RestartCount - baseline
				g.Expect(delta).To(BeNumerically("<=", kasMaxAllowedRestarts),
					"KAS pod %s container %s restarted %d time(s) during rotation (baseline %d, current %d)",
					pod.Name, cs.Name, delta, baseline, cs.RestartCount)
			}
		}
	}, 5*time.Minute, 15*time.Second).WithContext(ctx).Should(Succeed())
}

// verifyKASLogsNoDecryptionErrors checks both the current and previous container logs
// of every KAS pod for "no matching prefix found" decryption errors. Checking previous
// containers catches errors that occurred during pod restarts mid-rotation; a larger
// TailLines guards against errors scrolling past the tail during the up-to-25-min window.
func verifyKASLogsNoDecryptionErrors(g Gomega, ctx context.Context, mgmtKubeClient kubernetes.Interface, controlPlaneNamespace string) {
	GinkgoHelper()

	kasPods, err := mgmtKubeClient.CoreV1().Pods(controlPlaneNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app=kube-apiserver",
	})
	g.Expect(err).NotTo(HaveOccurred(), "failed to list KAS pods")
	g.Expect(kasPods.Items).NotTo(BeEmpty(),
		"expected at least one kube-apiserver pod in namespace %s", controlPlaneNamespace)

	for _, pod := range kasPods.Items {
		for _, previous := range []bool{false, true} {
			req := mgmtKubeClient.CoreV1().Pods(controlPlaneNamespace).GetLogs(pod.Name, &corev1.PodLogOptions{
				Container: "kube-apiserver",
				TailLines: ptr.To(int64(5000)),
				Previous:  previous,
			})
			logStream, err := req.Stream(ctx)
			if err != nil {
				if previous {
					// Previous-container logs are absent when the pod has not restarted — skip silently.
					continue
				}
				g.Expect(err).NotTo(HaveOccurred(), "failed to stream current logs for KAS pod %s", pod.Name)
			}
			logBytes, err := io.ReadAll(logStream)
			logStream.Close()
			if err != nil {
				if previous {
					GinkgoWriter.Printf("WARNING: failed to read previous logs for KAS pod %s: %v\n", pod.Name, err)
					continue
				}
				g.Expect(err).NotTo(HaveOccurred(), "failed to read current logs for KAS pod %s", pod.Name)
			}
			g.Expect(string(logBytes)).NotTo(ContainSubstring("no matching prefix found"),
				"KAS pod %s logs (previous=%v) contain decryption error 'no matching prefix found'", pod.Name, previous)
		}
	}
}

// rotationCase parameterizes the provider-specific parts of a key-rotation lifecycle test.
// The shared test body (runRotationTest) runs the common assertions; only the per-provider
// skip guard, key accessors, and provider-field verification differ.
type rotationCase struct {
	// expectedProvider is the SecretEncryptionProvider expected in Status after rotation.
	expectedProvider hyperv1.SecretEncryptionProvider
	// applies returns (true, "") when this case should run, or (false, skipReason) to skip.
	applies func(hc *hyperv1.HostedCluster) (bool, string)
	// alternate is the key identifier to rotate to (e.g. ARN or key version string).
	alternate string
	// getActiveKey extracts the current active-key identifier from the HC spec.
	getActiveKey func(hc *hyperv1.HostedCluster) string
	// setActiveKey mutates the HC spec's active-key field in-place.
	setActiveKey func(hc *hyperv1.HostedCluster, value string)
	// verifyProviderField asserts provider-specific Status fields after rotation completes.
	verifyProviderField func(hc *hyperv1.HostedCluster, alternate string)
}

// dumpKMSProviderLogs captures current and previous logs from all KMS provider sidecar
// containers in the control plane namespace and writes them to artifactDir. It is called
// from a DeferCleanup registered after the rotation-revert cleanup so that it fires first
// (LIFO order). It covers the stall/timeout failure path; stage-2 rollout replaces the
// stage-1 pods before rotation completes, so logs on the success path are not guaranteed.
func dumpKMSProviderLogs(ctx context.Context, kubeClient kubernetes.Interface, controlPlaneNamespace, artifactDir string) {
	if artifactDir == "" {
		return
	}
	if err := os.MkdirAll(artifactDir, 0755); err != nil {
		GinkgoWriter.Printf("WARNING: dumpKMSProviderLogs: failed to create artifact dir %s: %v\n", artifactDir, err)
		return
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	pods, err := kubeClient.CoreV1().Pods(controlPlaneNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app=kube-apiserver",
	})
	if err != nil {
		GinkgoWriter.Printf("WARNING: dumpKMSProviderLogs: failed to list KAS pods: %v\n", err)
		return
	}

	kmsContainers := map[string]bool{
		"azure-kms-provider-active": true,
		"azure-kms-provider-backup": true,
		"aws-kms-active":            true,
		"aws-kms-backup":            true,
	}

	for i := range pods.Items {
		pod := &pods.Items[i]
		for _, cs := range pod.Status.ContainerStatuses {
			if !kmsContainers[cs.Name] {
				continue
			}
			for _, previous := range []bool{false, true} {
				suffix := "current"
				if previous {
					suffix = "previous"
				}
				req := kubeClient.CoreV1().Pods(controlPlaneNamespace).GetLogs(pod.Name, &corev1.PodLogOptions{
					Container: cs.Name,
					Previous:  previous,
					TailLines: ptr.To(int64(5000)),
				})
				logStream, err := req.Stream(ctx)
				if err != nil {
					// "not found" is expected for previous logs when the container has never restarted.
					if previous && strings.Contains(err.Error(), "not found") {
						continue
					}
					GinkgoWriter.Printf("WARNING: dumpKMSProviderLogs: failed to stream %s logs for %s/%s: %v\n", suffix, pod.Name, cs.Name, err)
					continue
				}
				logBytes, err := io.ReadAll(logStream)
				if closeErr := logStream.Close(); closeErr != nil {
					GinkgoWriter.Printf("WARNING: dumpKMSProviderLogs: failed to close log stream for %s/%s: %v\n", pod.Name, cs.Name, closeErr)
				}
				if err != nil {
					GinkgoWriter.Printf("WARNING: dumpKMSProviderLogs: failed to read %s logs for %s/%s: %v\n", suffix, pod.Name, cs.Name, err)
				}
				if len(logBytes) == 0 {
					continue
				}
				fileName := filepath.Join(artifactDir, fmt.Sprintf("kms-provider-%s-%s-%s.log", pod.Name, cs.Name, suffix))
				if writeErr := os.WriteFile(fileName, logBytes, 0644); writeErr != nil {
					GinkgoWriter.Printf("WARNING: dumpKMSProviderLogs: failed to write %s: %v\n", fileName, writeErr)
				}
			}
		}
	}
}

// runRotationTest executes the shared rotation lifecycle body for the given rotationCase.
// It handles: baseline wait, alternate-key precondition, rotate patch, restore cleanup,
// started/complete waits, status verification, KAS health/logs, and condition bubble-up.
// Must be called from within an It() block.
func runRotationTest(g Gomega, tc *internal.TestContext, rc rotationCase) {
	GinkgoHelper()
	ctx := tc.Context
	hcKey := crclient.ObjectKey{Namespace: tc.ClusterNamespace, Name: tc.ClusterName}

	hc := &hyperv1.HostedCluster{}
	g.Expect(tc.MgmtClient.Get(ctx, hcKey, hc)).To(Succeed())

	// Ensure no re-encryption is in flight before rotating.
	waitForReEncryptionComplete(g, ctx, tc.MgmtClient, hcKey, 5*time.Minute)

	// Re-fetch to get a fresh resource version and current Spec before patching.
	g.Expect(tc.MgmtClient.Get(ctx, hcKey, hc)).To(Succeed())

	alternate := rc.alternate
	original := rc.getActiveKey(hc)
	g.Expect(alternate).NotTo(Equal(original),
		"alternate key must differ from the current active key — the rotation would be a no-op and the test would pass on stale history")

	DeferCleanup(func() {
		rotateAndWait(Default, tc.Context, tc, hcKey, func(hc *hyperv1.HostedCluster) {
			rc.setActiveKey(hc, original)
		})
	})

	mgmtKubeClient, err := kubernetes.NewForConfig(tc.MgmtRESTConfig)
	g.Expect(err).NotTo(HaveOccurred(), "failed to create management cluster kubernetes clientset")

	// Capture KMS provider sidecar logs before the rotation revert replaces the pod.
	// Registered after the revert DeferCleanup so it fires first (LIFO order), while
	// any crash-looping container still exists and its logs are still retrievable.
	DeferCleanup(func() {
		dumpKMSProviderLogs(tc.Context, mgmtKubeClient, tc.ControlPlaneNamespace, tc.ArtifactDir)
	})

	kasBaseline := captureKASRestartCounts(g, ctx, tc.MgmtClient, tc.ControlPlaneNamespace)
	rotateAndWait(g, ctx, tc, hcKey, func(hc *hyperv1.HostedCluster) {
		rc.setActiveKey(hc, alternate)
	}, func(g Gomega) {
		// Mid-rotation: check stage-1 KAS pod logs while they still exist. The
		// write-promotion rollout (stage 2) will replace these pods before the
		// rotation completes, so post-rotation checks cannot see their logs.
		verifyKASLogsNoDecryptionErrors(g, ctx, mgmtKubeClient, tc.ControlPlaneNamespace)
	})

	g.Expect(tc.MgmtClient.Get(ctx, hcKey, hc)).To(Succeed())
	verifyReEncryptionStatus(g, hc, rc.expectedProvider)
	rc.verifyProviderField(hc, alternate)

	verifyKASHealth(g, ctx, tc.MgmtClient, tc.ControlPlaneNamespace, kasBaseline)
	verifyKASLogsNoDecryptionErrors(g, ctx, mgmtKubeClient, tc.ControlPlaneNamespace)

	g.Eventually(func(g Gomega) {
		verifyConditionBubbleUp(g, ctx, tc.MgmtClient, hcKey, tc.ControlPlaneNamespace)
	}, 2*time.Minute, 10*time.Second).WithContext(ctx).Should(Succeed())
}

// rotateAndWait applies mutate to the HostedCluster spec, then waits for re-encryption
// to start and complete. mutate must set the new active key value in-place.
// If the mutation produces no diff (spec already at the desired key), rotateAndWait
// skips the patch but still waits for any in-progress rotation to complete before
// returning — the spec can already match the target while a rotation is still running.
//
// midRotation callbacks, if provided, are called after stage-1 KAS pods (read-only
// rollout) are Running and before waitForReEncryptionComplete. The callback fires
// against actual stage-1 pods rather than pre-rotation pods.
func rotateAndWait(g Gomega, ctx context.Context, tc *internal.TestContext, hcKey crclient.ObjectKey, mutate func(*hyperv1.HostedCluster), midRotation ...func(Gomega)) {
	GinkgoHelper()
	hc := &hyperv1.HostedCluster{}
	g.Expect(tc.MgmtClient.Get(ctx, hcKey, hc)).To(Succeed())
	base := hc.DeepCopy()
	mutate(hc)
	patchData, err := crclient.MergeFrom(base).Data(hc)
	g.Expect(err).NotTo(HaveOccurred(), "failed to compute patch data")
	if string(patchData) == "{}" {
		// Spec is already at the desired key, but a rotation may still be in
		// progress (e.g. the test timed out mid-rotation and the spec was already
		// patched). Wait for completion so the caller doesn't return success while
		// EtcdDataEncryptionUpToDate=False.
		waitForReEncryptionComplete(g, ctx, tc.MgmtClient, hcKey, 30*time.Minute)
		return
	}
	// The admission policy rejects spec.secretEncryption changes while
	// EtcdDataEncryptionUpToDate=False. Wait for any in-progress rotation to
	// complete before patching — this matters most in DeferCleanup, where the
	// test may have timed out mid-rotation. The 30-minute timeout exceeds the
	// maximum rotation duration; if it expires, Gomega reports the cluster as stuck.
	waitForReEncryptionComplete(g, ctx, tc.MgmtClient, hcKey, 30*time.Minute)
	// Re-fetch after waiting: resource version and spec change as the rotation
	// completes, so the earlier base snapshot is stale.
	g.Expect(tc.MgmtClient.Get(ctx, hcKey, hc)).To(Succeed())
	base = hc.DeepCopy()
	mutate(hc)
	// Capture pre-rotation pod UIDs so waitForStage1KASPodsRunning can identify
	// newly-created stage-1 pods by exclusion.
	var preRotationUIDs map[string]bool
	if len(midRotation) > 0 {
		preRotationUIDs = captureKASPodUIDs(g, ctx, tc.MgmtClient, tc.ControlPlaneNamespace)
	}
	g.Expect(tc.MgmtClient.Patch(ctx, hc, crclient.MergeFrom(base))).To(Succeed())
	waitForReEncryptionStarted(g, ctx, tc.MgmtClient, hcKey, 5*time.Minute)
	if len(midRotation) > 0 {
		// waitForReEncryptionStarted returns as soon as EtcdDataEncryptionUpToDate
		// flips to False — before the stage-1 rollout starts. Wait for at least one
		// new KAS pod to be Running so the callbacks read stage-1 logs, not
		// pre-rotation logs.
		waitForStage1KASPodsRunning(g, ctx, tc.MgmtClient, tc.ControlPlaneNamespace, preRotationUIDs, 10*time.Minute)
		for _, fn := range midRotation {
			fn(g)
		}
	}
	waitForReEncryptionComplete(g, ctx, tc.MgmtClient, hcKey, 25*time.Minute)
}

// AWSKMSKeyRotationTest validates the re-encryption lifecycle after rotating the AWS KMS active key.
func AWSKMSKeyRotationTest(getTestCtx internal.TestContextGetter) {
	rc := rotationCase{
		expectedProvider: hyperv1.SecretEncryptionProviderAWS,
		applies: func(hc *hyperv1.HostedCluster) (bool, string) {
			if hc.Spec.Platform.Type != hyperv1.AWSPlatform ||
				hc.Spec.SecretEncryption.Type != hyperv1.KMS ||
				hc.Spec.SecretEncryption.KMS == nil ||
				hc.Spec.SecretEncryption.KMS.AWS == nil {
				return false, "AWS KMS key rotation test requires AWS platform with KMS configured"
			}
			if internal.GetEnvVarValue("E2E_AWS_KMS_KEY_ARN_ALTERNATE") == "" {
				return false, "E2E_AWS_KMS_KEY_ARN_ALTERNATE is not set"
			}
			return true, ""
		},
		alternate: internal.GetEnvVarValue("E2E_AWS_KMS_KEY_ARN_ALTERNATE"),
		getActiveKey: func(hc *hyperv1.HostedCluster) string {
			return hc.Spec.SecretEncryption.KMS.AWS.ActiveKey.ARN
		},
		setActiveKey: func(hc *hyperv1.HostedCluster, value string) {
			hc.Spec.SecretEncryption.KMS.AWS.ActiveKey.ARN = value
		},
		verifyProviderField: func(hc *hyperv1.HostedCluster, alternate string) {
			Expect(hc.Status.SecretEncryption.ActiveKey.AWS.ARN).To(Equal(alternate),
				"activeKey ARN should match the alternate key")
		},
	}
	Context("[Feature:AWSKMSReencryption] AWS KMS Key Rotation", func() {
		BeforeEach(func() {
			tc := getTestCtx()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			ok, reason := rc.applies(hc)
			if !ok {
				Skip(reason)
			}
		})
		It("should re-encrypt all etcd data after active key rotation", Label(internal.InformingLabel), func() {
			tc := getTestCtx()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())

			// The KMS provider IAM role is created at cluster provisioning time with an
			// inline policy granting access only to the primary key. Before rotating to
			// the alternate key, grant the role access to that key too so both KAS KMS
			// sidecars can authenticate. DeferCleanup removes the extra policy after the
			// rotation revert restores the original key (LIFO order ensures the role is
			// cleaned up after the rotation revert completes).
			alternateKeyARN := internal.GetEnvVarValue("E2E_AWS_KMS_KEY_ARN_ALTERNATE")
			awsCredsFile := internal.GetEnvVarValue("AWS_GUEST_INFRA_CREDENTIALS_FILE")
			Expect(awsCredsFile).NotTo(BeEmpty(), "AWS_GUEST_INFRA_CREDENTIALS_FILE must be set for AWS KMS rotation test")
			kmsProviderRoleARN := hc.Spec.SecretEncryption.KMS.AWS.Auth.AWSKMSRoleARN
			Expect(kmsProviderRoleARN).NotTo(BeEmpty(), "HostedCluster should have KMS provider role ARN set")

			awsCfg := awsutil.NewSession(tc.Context, "e2e-kms-rotation", awsCredsFile, "", "", hc.Spec.SecretEncryption.KMS.AWS.Region)
			awsRetry := awsutil.NewConfig()
			iamClient := iam.NewFromConfig(*awsCfg, func(o *iam.Options) { o.Retryer = awsRetry() })
			roleName := kmsProviderRoleARN[strings.LastIndex(kmsProviderRoleARN, "/")+1:]
			const alternatePolicyName = "kms-rotation-alternate-key"
			alternateKeyPolicy := fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["kms:Encrypt","kms:Decrypt","kms:ReEncrypt*","kms:GenerateDataKey*","kms:DescribeKey"],"Resource":%q}]}`, alternateKeyARN)
			_, err = iamClient.PutRolePolicy(tc.Context, &iam.PutRolePolicyInput{
				RoleName:       awsv2.String(roleName),
				PolicyName:     awsv2.String(alternatePolicyName),
				PolicyDocument: awsv2.String(alternateKeyPolicy),
			})
			Expect(err).NotTo(HaveOccurred(), "failed to grant KMS provider role access to alternate key %s", alternateKeyARN)
			DeferCleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				_, err := iamClient.DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{
					RoleName:   awsv2.String(roleName),
					PolicyName: awsv2.String(alternatePolicyName),
				})
				var nse *iamtypes.NoSuchEntityException
				if !errors.As(err, &nse) {
					Expect(err).NotTo(HaveOccurred(), "failed to remove alternate key IAM policy from KMS provider role")
				}
			})

			runRotationTest(Default, tc, rc)
		})
	})
}

// azureKMSRotationApplies is the shared skip guard for Azure KMS rotation tests.
// It returns (true, "") when the cluster is Azure with KMS configured and
// E2E_AZURE_KMS_KEY_VERSION_ALTERNATE is set, or (false, reason) otherwise.
func azureKMSRotationApplies(hc *hyperv1.HostedCluster) (bool, string) {
	if hc.Spec.Platform.Type != hyperv1.AzurePlatform ||
		hc.Spec.SecretEncryption.Type != hyperv1.KMS ||
		hc.Spec.SecretEncryption.KMS == nil ||
		hc.Spec.SecretEncryption.KMS.Azure == nil {
		return false, "Azure KMS key rotation test requires Azure platform with KMS configured"
	}
	if internal.GetEnvVarValue("E2E_AZURE_KMS_KEY_VERSION_ALTERNATE") == "" {
		return false, "E2E_AZURE_KMS_KEY_VERSION_ALTERNATE is not set"
	}
	return true, ""
}

// AzureKMSKeyRotationTest validates the re-encryption lifecycle after rotating the Azure KMS key version.
func AzureKMSKeyRotationTest(getTestCtx internal.TestContextGetter) {
	rc := rotationCase{
		expectedProvider: hyperv1.SecretEncryptionProviderAzure,
		applies:          azureKMSRotationApplies,
		alternate:        internal.GetEnvVarValue("E2E_AZURE_KMS_KEY_VERSION_ALTERNATE"),
		getActiveKey: func(hc *hyperv1.HostedCluster) string {
			return hc.Spec.SecretEncryption.KMS.Azure.ActiveKey.KeyVersion
		},
		setActiveKey: func(hc *hyperv1.HostedCluster, value string) {
			hc.Spec.SecretEncryption.KMS.Azure.ActiveKey.KeyVersion = value
		},
		verifyProviderField: func(hc *hyperv1.HostedCluster, alternate string) {
			Expect(hc.Status.SecretEncryption.ActiveKey.Azure.KeyVersion).To(Equal(alternate),
				"activeKey keyVersion should match the alternate version")
		},
	}
	Context("[Feature:AzureKMSReencryption] Azure KMS Key Rotation", func() {
		BeforeEach(func() {
			tc := getTestCtx()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			ok, reason := rc.applies(hc)
			if !ok {
				Skip(reason)
			}
		})
		It("should re-encrypt all etcd data after key version rotation", Label(internal.InformingLabel), func() {
			runRotationTest(Default, getTestCtx(), rc)
		})
	})
}

// AzureKMSConsecutiveKeyRotationTest validates that two sequential key rotations
// (alternate → original) each complete successfully end-to-end.
func AzureKMSConsecutiveKeyRotationTest(getTestCtx internal.TestContextGetter) {
	Context("[Feature:AzureKMSReencryption] Azure KMS Consecutive Key Rotation", func() {
		BeforeEach(func() {
			tc := getTestCtx()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			ok, reason := azureKMSRotationApplies(hc)
			if !ok {
				Skip(reason)
			}
		})

		It("should complete two consecutive key rotations successfully", Label(internal.InformingLabel), func() {
			tc := getTestCtx()
			ctx := tc.Context
			hcKey := crclient.ObjectKey{Namespace: tc.ClusterNamespace, Name: tc.ClusterName}

			hc := &hyperv1.HostedCluster{}
			Expect(tc.MgmtClient.Get(ctx, hcKey, hc)).To(Succeed())
			originalVersion := hc.Spec.SecretEncryption.KMS.Azure.ActiveKey.KeyVersion

			waitForReEncryptionComplete(Default, ctx, tc.MgmtClient, hcKey, 5*time.Minute)

			DeferCleanup(func() {
				rotateAndWait(Default, tc.Context, tc, hcKey, func(hc *hyperv1.HostedCluster) {
					hc.Spec.SecretEncryption.KMS.Azure.ActiveKey.KeyVersion = originalVersion
				})
			})

			alternateVersion := internal.GetEnvVarValue("E2E_AZURE_KMS_KEY_VERSION_ALTERNATE")

			// Guard: if alternate == original both rotateAndWait calls produce an empty
			// patch and return immediately, letting stale history satisfy all assertions
			// without a rotation occurring.
			Expect(alternateVersion).NotTo(Equal(originalVersion),
				"E2E_AZURE_KMS_KEY_VERSION_ALTERNATE must differ from the current active key version")

			// Re-fetch after the steady-state wait and capture the most-recent
			// CompletionTime so we can prove each rotation added a genuinely new entry
			// (history length alone cannot prove freshness once the buffer is full).
			Expect(tc.MgmtClient.Get(ctx, hcKey, hc)).To(Succeed())
			var preRotation1Time metav1.Time
			if len(hc.Status.SecretEncryption.History) > 0 {
				preRotation1Time = hc.Status.SecretEncryption.History[0].CompletionTime
			}

			mgmtKubeClient, err := kubernetes.NewForConfig(tc.MgmtRESTConfig)
			Expect(err).NotTo(HaveOccurred(), "failed to create management cluster kubernetes clientset")

			// Log capture fires before the revert cleanup (LIFO) so KMS provider
			// sidecar containers still exist when logs are retrieved.
			DeferCleanup(func() {
				dumpKMSProviderLogs(tc.Context, mgmtKubeClient, tc.ControlPlaneNamespace, tc.ArtifactDir)
			})

			By("Performing first key rotation: original -> alternate")
			kas1Baseline := captureKASRestartCounts(Default, ctx, tc.MgmtClient, tc.ControlPlaneNamespace)
			rotateAndWait(Default, ctx, tc, hcKey, func(hc *hyperv1.HostedCluster) {
				hc.Spec.SecretEncryption.KMS.Azure.ActiveKey.KeyVersion = alternateVersion
			}, func(g Gomega) {
				verifyKASLogsNoDecryptionErrors(g, ctx, mgmtKubeClient, tc.ControlPlaneNamespace)
			})

			Expect(tc.MgmtClient.Get(ctx, hcKey, hc)).To(Succeed())
			verifyReEncryptionStatus(Default, hc, hyperv1.SecretEncryptionProviderAzure)
			Expect(hc.Status.SecretEncryption.ActiveKey.Azure.KeyVersion).To(Equal(alternateVersion),
				"activeKey should be the alternate version after first rotation")
			Expect(hc.Status.SecretEncryption.History[0].CompletionTime.After(preRotation1Time.Time)).To(BeTrue(),
				"first rotation must produce a new history entry with a later CompletionTime than the pre-rotation baseline")

			verifyKASHealth(Default, ctx, tc.MgmtClient, tc.ControlPlaneNamespace, kas1Baseline)
			verifyKASLogsNoDecryptionErrors(Default, ctx, mgmtKubeClient, tc.ControlPlaneNamespace)
			Eventually(func(g Gomega) {
				verifyConditionBubbleUp(g, ctx, tc.MgmtClient, hcKey, tc.ControlPlaneNamespace)
			}, 2*time.Minute, 10*time.Second).WithContext(ctx).Should(Succeed())

			// Capture CompletionTime of the entry just written as the baseline for the second rotation.
			preRotation2Time := hc.Status.SecretEncryption.History[0].CompletionTime

			By("Performing second key rotation: alternate -> original")
			kas2Baseline := captureKASRestartCounts(Default, ctx, tc.MgmtClient, tc.ControlPlaneNamespace)
			rotateAndWait(Default, ctx, tc, hcKey, func(hc *hyperv1.HostedCluster) {
				hc.Spec.SecretEncryption.KMS.Azure.ActiveKey.KeyVersion = originalVersion
			}, func(g Gomega) {
				verifyKASLogsNoDecryptionErrors(g, ctx, mgmtKubeClient, tc.ControlPlaneNamespace)
			})

			Expect(tc.MgmtClient.Get(ctx, hcKey, hc)).To(Succeed())
			verifyReEncryptionStatus(Default, hc, hyperv1.SecretEncryptionProviderAzure)
			Expect(hc.Status.SecretEncryption.ActiveKey.Azure.KeyVersion).To(Equal(originalVersion),
				"activeKey should be back to the original version after second rotation")
			Expect(hc.Status.SecretEncryption.History[0].CompletionTime.After(preRotation2Time.Time)).To(BeTrue(),
				"second rotation must produce a new history entry with a later CompletionTime than the first rotation's entry")

			verifyKASHealth(Default, ctx, tc.MgmtClient, tc.ControlPlaneNamespace, kas2Baseline)
			verifyKASLogsNoDecryptionErrors(Default, ctx, mgmtKubeClient, tc.ControlPlaneNamespace)

			Eventually(func(g Gomega) {
				verifyConditionBubbleUp(g, ctx, tc.MgmtClient, hcKey, tc.ControlPlaneNamespace)
			}, 2*time.Minute, 10*time.Second).WithContext(ctx).Should(Succeed())
		})
	})
}

// verifyConditionBubbleUp asserts that EtcdDataEncryptionUpToDate is consistent between
// the HostedControlPlane and the HostedCluster. HCP→HC propagation is async, so callers
// must wrap this inside Eventually rather than calling it single-shot.
func verifyConditionBubbleUp(g Gomega, ctx context.Context, mgmtClient crclient.Client, hcKey crclient.ObjectKey, controlPlaneNamespace string) {
	GinkgoHelper()
	hc := &hyperv1.HostedCluster{}
	g.Expect(mgmtClient.Get(ctx, hcKey, hc)).To(Succeed())

	hcp := &hyperv1.HostedControlPlane{}
	g.Expect(mgmtClient.Get(ctx, crclient.ObjectKey{
		Name:      hc.Name,
		Namespace: controlPlaneNamespace,
	}, hcp)).To(Succeed())

	hcCond := meta.FindStatusCondition(hc.Status.Conditions, string(hyperv1.EtcdDataEncryptionUpToDate))
	hcpCond := meta.FindStatusCondition(hcp.Status.Conditions, string(hyperv1.EtcdDataEncryptionUpToDate))

	g.Expect(hcCond).NotTo(BeNil(),
		"HostedCluster %s/%s should have EtcdDataEncryptionUpToDate condition", hcKey.Namespace, hcKey.Name)
	g.Expect(hcpCond).NotTo(BeNil(),
		"HostedControlPlane should have EtcdDataEncryptionUpToDate condition if HostedCluster does")
	g.Expect(hcCond.Status).To(Equal(hcpCond.Status),
		"EtcdDataEncryptionUpToDate status should match between HostedCluster and HostedControlPlane")
	g.Expect(hcCond.Reason).To(Equal(hcpCond.Reason),
		"EtcdDataEncryptionUpToDate reason should match between HostedCluster and HostedControlPlane")
}

// ConditionBubbleUpTest verifies that the EtcdDataEncryptionUpToDate condition
// is consistent between HostedControlPlane and HostedCluster.
func ConditionBubbleUpTest(getTestCtx internal.TestContextGetter) {
	Context("Condition Bubble-Up", func() {
		It("should have matching EtcdDataEncryptionUpToDate on HCP and HostedCluster", Label(internal.InformingLabel), func() {
			tc := getTestCtx()
			hcKey := crclient.ObjectKey{Namespace: tc.ClusterNamespace, Name: tc.ClusterName}
			Eventually(func(g Gomega) {
				verifyConditionBubbleUp(g, tc.Context, tc.MgmtClient, hcKey, tc.ControlPlaneNamespace)
			}, 2*time.Minute, 10*time.Second).WithContext(tc.Context).Should(Succeed())
		})
	})
}
