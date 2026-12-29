//go:build e2ev2 && backuprestore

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
	"fmt"
	"regexp"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/cmd/oadp"
	"github.com/openshift/hypershift/test/e2e/v2/backuprestore"
	"github.com/openshift/hypershift/test/e2e/v2/internal"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// standaloneVeleroLabel selects the backup/restore suite for management clusters that run
	// Velero and the HyperShift plugin without the OADP operator (for example AKS, which has no OLM).
	standaloneVeleroLabel = "standalone-velero"
	// backupRestoreLabel is shared with the OADP-operator suite so the label filters that select
	// backup/restore coverage also select this suite. Each suite skips on the other's clusters.
	backupRestoreLabel = "backup-restore"
	// lifecycleLabel marks specs that mutate the cluster (this suite deletes the control plane), so
	// read-only runs can exclude them with a label filter.
	lifecycleLabel = "lifecycle"
	// contextBackupAndRestore groups the single spec that backs up, deletes and restores the cluster.
	contextBackupAndRestore = "BackupAndRestore"

	// standaloneVeleroBSL is the BackupStorageLocation provisioned for standalone Velero.
	standaloneVeleroBSL = "default"
	// guestProbeFailureTolerance is the number of consecutive failed guest probes tolerated
	// before the backup is considered to have disrupted the hosted cluster.
	guestProbeFailureTolerance = 3
)

var veleroGVK = func(kind string) schema.GroupVersionKind {
	return schema.GroupVersionKind{Group: "velero.io", Version: "v1", Kind: kind}
}

var _ = Describe("[sig-hypershift][Jira:Hypershift][Feature:BackupRestore] Standalone Velero plugin backup and restore",
	Label(backupRestoreLabel, standaloneVeleroLabel, lifecycleLabel, internal.InformingLabel), Ordered, Serial, func() {
		var (
			testCtx          *internal.TestContext
			excludeWorkloads []string
			// prober and guestProbeClient are shared with AfterAll, which stops them if the spec fails first.
			prober           backuprestore.ProberManager
			guestProbeClient *internal.PortForwardedClient
			backupName       string
		)

		BeforeAll(func() {
			testCtx = internal.GetTestContext()
			Expect(testCtx).NotTo(BeNil())
			hc, err := testCtx.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred())
			Expect(hc).NotTo(BeNil(), "expected HostedCluster %s/%s to exist", testCtx.ClusterNamespace, testCtx.ClusterName)
			if hc.Spec.Platform.Type != hyperv1.AzurePlatform {
				Skip("Standalone Velero backup/restore test requires an Azure hosted cluster")
			}
			// The management cluster must have no OLM (AKS). OLM-based clusters, such as ARO, are covered by the OADP-operator suite.
			if managementClusterHasOLM(testCtx) {
				Skip("Standalone Velero backup/restore test requires a management cluster without OLM (AKS); this one has OLM, covered by the OADP-operator suite")
			}
			// The break step deletes the whole HostedCluster namespace, so refuse to run unless it
			// belongs to this HostedCluster alone. Checked here so nothing is backed up or mutated first.
			// Fails rather than skips so a misconfigured job cannot pass silently without running.
			Expect(backuprestore.ValidateDisposableHostedClusterNamespace(testCtx)).To(Succeed(),
				"standalone Velero backup/restore deletes the HostedCluster namespace and needs a dedicated one; exclude this suite with --ginkgo.label-filter=\"!lifecycle\" on shared clusters")
			excludeWorkloads = backupRestorePlatforms[hyperv1.AzurePlatform].excludeWorkloads
			backupName = oadp.GenerateBackupName(testCtx.ClusterName, testCtx.ClusterNamespace)
		})

		AfterAll(func() {
			// Safety net for the probers and their guest connection.
			if prober != nil {
				if err := prober.Stop(); err != nil {
					GinkgoLogr.Error(err, "Failed to stop prober")
				}
			}
			if guestProbeClient != nil {
				guestProbeClient.Close()
			}
		})

		BeforeEach(func() {
			testCtx = internal.GetTestContext()
			Expect(testCtx).NotTo(BeNil())
			validateBeforeEach(testCtx)
		})

		Context(ContextPreBackupControlPlane, func() {
			It("should have the expected Velero version and available storage", func() {
				By("checking the Velero version")
				serverVersion, err := backuprestore.GetVeleroServerVersion(testCtx)
				Expect(err).NotTo(HaveOccurred())
				GinkgoWriter.Printf("Velero server version: %s\n", serverVersion)
				if expected := internal.GetEnvVarValue("E2E_EXPECTED_VELERO_VERSION"); expected != "" {
					Expect(serverVersion).To(MatchRegexp(`^v`+regexp.QuoteMeta(expected)+`(?:\.[0-9]+)?(?:[-+].*)?$`),
						"Velero server must match the version required by the OADP/Velero version matrix")
				}

				By("waiting for Azure Blob storage to become available")
				Expect(backuprestore.WaitForBackupStorageLocationAvailable(testCtx, standaloneVeleroBSL)).To(Succeed())
			})
		})

		// Backup, control plane loss, and restore live in one spec so that --ginkgo.focus on it
		// cannot select the destructive step without the backup it depends on or the restore that
		// repairs it. Ordered preserves spec order but does not tie specs together under focus.
		Context(contextBackupAndRestore, func() {
			It("should back up the Azure hosted cluster and its volumes, lose the control plane, and restore it", func() {
				var (
					restore     *unstructured.Unstructured
					restoreName string
					// controlPlaneAtRisk is set just before the control plane is deleted, and
					// recovered only once the restored cluster has been verified.
					controlPlaneAtRisk bool
					recovered          bool
				)

				By("waiting for Azure Blob storage to become available")
				Expect(backuprestore.WaitForBackupStorageLocationAvailable(testCtx, standaloneVeleroBSL)).To(Succeed())

				// Velero backs up and restores without the HyperShift plugin, so item and snapshot
				// counts alone cannot show that the plugin took part. Fail here, before anything
				// destructive, if its actions were not loaded.
				By("verifying Velero has registered the hypershift-oadp-plugin backup and restore actions")
				Expect(backuprestore.EnsureHypershiftPluginRegistered(testCtx)).To(Succeed())

				By("checking the control plane is healthy before the backup")
				expectedConditions := validatePreBackupControlPlane(testCtx, excludeWorkloads)

				By("creating the stateless and PVC-backed workload in the hosted cluster")
				workload := backuprestore.NewUserWorkload()
				DeferCleanup(func() {
					if err := withGuestClient(testCtx, func(c crclient.Client) error {
						return workload.Delete(testCtx.Context, c)
					}); err != nil {
						GinkgoWriter.Printf("Failed to delete user workload during cleanup: %v\n", err)
					}
				})
				Expect(withGuestClient(testCtx, func(c crclient.Client) error {
					return workload.Create(testCtx.Context, c)
				})).To(Succeed())
				waitForUserWorkload(testCtx, workload)

				By("writing a uniquely valued ConfigMap through the hosted cluster API")
				sentinel := backuprestore.NewDataSentinel()
				Expect(withGuestClient(testCtx, func(c crclient.Client) error {
					return sentinel.Create(testCtx.Context, c)
				})).To(Succeed())

				By("starting the continual operations probes")
				// A dedicated connection is held for the whole backup window. The kube-apiserver is
				// not restarted by a backup, so a dropped probe means the backup disrupted the guest.
				prober = backuprestore.NewProberManager(time.Second)
				prober.Spawn(verifyReconciliationActive(testCtx))
				hc, err := testCtx.GetHostedCluster()
				Expect(err).NotTo(HaveOccurred())
				guestProbeClient, err = testCtx.GetHostedClusterClientViaPortForward(hc)
				Expect(err).NotTo(HaveOccurred(), "failed to connect to the hosted cluster")
				prober.Spawn(verifyUserWorkloadAvailable(testCtx, workload, guestProbeClient))

				By("creating a Velero backup that includes Azure volume snapshots")
				// The backup is only deleted once the restore is verified, because it is the only way
				// back after the control plane has been removed.
				DeferCleanup(func() {
					if controlPlaneAtRisk && !recovered {
						logRetainedBackup(testCtx, backupName)
						return
					}
					deleteVeleroBackup(testCtx, backupName)
				})
				// Generate the complete Azure backup used by the HyperShift CLI. Its RunBackup
				// path requires OADP+DPA, while this suite uses standalone Velero.
				backupOpts := &oadp.CreateOptions{
					HCName: testCtx.ClusterName, HCNamespace: testCtx.ClusterNamespace,
					BackupCustomName: backupName, OADPNamespace: backuprestore.DefaultOADPNamespace,
					StorageLocation: standaloneVeleroBSL, TTL: 4 * time.Hour,
				}
				backup, resourcePolicy, err := backupOpts.GenerateBackupObject("Azure")
				Expect(err).NotTo(HaveOccurred())
				Expect(resourcePolicy).To(BeNil())
				Expect(testCtx.MgmtClient.Create(testCtx.Context, backup)).To(Succeed())

				By("waiting for the backup to complete")
				Expect(backuprestore.WaitForBackupCompletion(testCtx, backupName)).To(Succeed())
				completed := &unstructured.Unstructured{}
				completed.SetGroupVersionKind(veleroGVK("Backup"))
				Expect(testCtx.MgmtClient.Get(testCtx.Context, crclient.ObjectKey{
					Namespace: backuprestore.DefaultOADPNamespace, Name: backupName,
				}, completed)).To(Succeed())
				itemsBackedUp, found, err := unstructured.NestedInt64(completed.Object, "status", "progress", "itemsBackedUp")
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeTrue(), "Velero should report backed-up items")
				Expect(itemsBackedUp).To(BeNumerically(">=", 2), "Velero should back up multiple hosted cluster resources")
				snapshotsCompleted, found, err := unstructured.NestedInt64(completed.Object, "status", "volumeSnapshotsCompleted")
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeTrue(), "Velero should report completed Azure volume snapshots")
				Expect(snapshotsCompleted).To(BeNumerically(">", 0), "backup must capture a control plane volume")

				By("verifying the continual operations were not disrupted by the backup")
				err = prober.Stop()
				prober = nil
				Expect(err).NotTo(HaveOccurred(), "reconciliation or the guest workload was disrupted while the backup ran")
				guestProbeClient.Close()
				guestProbeClient = nil

				By("checking the control plane and user workload are healthy after the backup")
				Expect(internal.WaitForControlPlaneDeploymentsReadiness(testCtx, 5*time.Minute, excludeWorkloads)).To(Succeed())
				Expect(internal.WaitForControlPlaneStatefulSetsReadiness(testCtx, 5*time.Minute, excludeWorkloads)).To(Succeed())
				waitForUserWorkload(testCtx, workload)

				createRestore := func() error {
					restoreOpts := &oadp.CreateOptions{
						HCName: testCtx.ClusterName, HCNamespace: testCtx.ClusterNamespace,
						BackupName: backupName, OADPNamespace: backuprestore.DefaultOADPNamespace,
					}
					obj, name, err := restoreOpts.GenerateRestoreObject()
					if err != nil {
						return err
					}
					if err := testCtx.MgmtClient.Create(testCtx.Context, obj); err != nil {
						return err
					}
					restore, restoreName = obj, name
					return nil
				}
				// Cleanups run in reverse order: the fallback recovery first, then the Restore
				// object, then the backup (kept unless recovery was verified).
				DeferCleanup(func() {
					if restore == nil {
						return
					}
					err := testCtx.MgmtClient.Delete(testCtx.Context, restore)
					Expect(err == nil || apierrors.IsNotFound(err)).To(BeTrue(), "failed to delete Restore %s: %v", restore.GetName(), err)
				})
				// Registered before the control plane is deleted so a failure at any later point
				// still tries to bring the hosted cluster back.
				DeferCleanup(func() {
					if recovered {
						return
					}
					GinkgoWriter.Printf("Recovery was not verified; attempting a fallback restore from backup %s\n", backupName)
					if restore == nil {
						if err := createRestore(); err != nil {
							GinkgoLogr.Error(err, "Failed to create the fallback Restore", "backup", backupName)
							return
						}
					}
					if err := backuprestore.WaitForRestoreCompletion(testCtx, restoreName); err != nil {
						GinkgoLogr.Error(err, "Fallback recovery failed", "backup", backupName, "restore", restoreName)
					}
				})

				By("removing the hosted control plane while preserving its machines")
				restoreStartedAt := time.Now().Truncate(time.Second)
				controlPlaneAtRisk = true
				Expect(backuprestore.BreakHostedClusterPreservingMachines(testCtx, GinkgoLogr.WithName(standaloneVeleroLabel))).To(Succeed())

				By("restoring the hosted cluster with standalone Velero")
				Expect(createRestore()).To(Succeed())
				Expect(backuprestore.WaitForRestoreCompletion(testCtx, restoreName)).To(Succeed())

				By("checking the control plane and user workload after the restore")
				validatePostRestoreControlPlane(testCtx, excludeWorkloads, expectedConditions, false)

				// The plugin's restore action annotates the HostedCluster as restored from backup,
				// which makes the HyperShift controllers run their recovery and report this
				// condition. A restore done by Velero alone never sets it.
				By("verifying the hypershift-oadp-plugin restore action took effect on the HostedCluster")
				Eventually(func(g Gomega) {
					hc, err := testCtx.GetHostedCluster()
					g.Expect(err).NotTo(HaveOccurred())
					condition := meta.FindStatusCondition(hc.Status.Conditions, string(hyperv1.HostedClusterRestoredFromBackup))
					g.Expect(condition).NotTo(BeNil(), "HostedCluster should report the %s condition", hyperv1.HostedClusterRestoredFromBackup)
					g.Expect(condition.Status).To(Equal(metav1.ConditionTrue), "condition message: %s", condition.Message)
					g.Expect(condition.LastTransitionTime.Time).To(BeTemporally(">=", restoreStartedAt),
						"the condition predates this restore")
				}).WithPolling(backuprestore.PollInterval).WithTimeout(backuprestore.OIDCTimeout).Should(Succeed())

				By("verifying the hosted API still serves the pre-backup ConfigMap with the same UID and value")
				Eventually(func() error {
					return withGuestClient(testCtx, func(c crclient.Client) error {
						return sentinel.Check(testCtx.Context, c)
					})
				}).WithPolling(backuprestore.PollInterval).WithTimeout(backuprestore.UserWorkloadTimeout).Should(Succeed(),
					"pre-backup data should survive the restore")

				waitForUserWorkload(testCtx, workload)
				recovered = true
			})
		})
	})

// managementClusterHasOLM reports whether the management cluster runs OLM, detected by the
// Subscription CRD. Clusters with OLM (such as ARO) use the OADP operator; those without (AKS)
// run Velero standalone.
func managementClusterHasOLM(testCtx *internal.TestContext) bool {
	err := testCtx.MgmtClient.Get(testCtx.Context, crclient.ObjectKey{Name: "subscriptions.operators.coreos.com"}, &apiextensionsv1.CustomResourceDefinition{})
	if err == nil {
		return true
	}
	Expect(apierrors.IsNotFound(err)).To(BeTrue(), "unexpected error checking for the OLM Subscription CRD: %v", err)
	return false
}

// withGuestClient runs fn with a client connected to the hosted cluster through a port-forward to
// the kube-apiserver. A fresh connection is used per call because the kube-apiserver pod is
// replaced by the restore, which would invalidate a long-lived tunnel.
func withGuestClient(testCtx *internal.TestContext, fn func(crclient.Client) error) error {
	hc, err := testCtx.GetHostedCluster()
	if err != nil {
		return err
	}
	pfc, err := testCtx.GetHostedClusterClientViaPortForward(hc)
	if err != nil {
		return err
	}
	defer pfc.Close()
	return fn(pfc)
}

// waitForUserWorkload waits until the guest user workload is available and its data matches.
func waitForUserWorkload(testCtx *internal.TestContext, workload *backuprestore.UserWorkload) {
	Expect(workload).NotTo(BeNil(), "the user workload must be created before it can be validated")
	Eventually(func() error {
		return withGuestClient(testCtx, func(c crclient.Client) error {
			return workload.Check(testCtx.Context, c)
		})
	}).WithPolling(backuprestore.PollInterval).WithTimeout(backuprestore.UserWorkloadTimeout).Should(Succeed(),
		"user workload should be available with its data intact")
}

// verifyUserWorkloadAvailable returns a probe that fails once the guest user workload has been
// unavailable for guestProbeFailureTolerance consecutive checks.
func verifyUserWorkloadAvailable(testCtx *internal.TestContext, workload *backuprestore.UserWorkload, guest crclient.Client) func() error {
	consecutiveFailures := 0
	return func() error {
		err := workload.Check(testCtx.Context, guest)
		if err == nil {
			consecutiveFailures = 0
			return nil
		}
		consecutiveFailures++
		if consecutiveFailures >= guestProbeFailureTolerance {
			return fmt.Errorf("user workload unavailable for %d consecutive checks: %w", consecutiveFailures, err)
		}
		return nil
	}
}

// deleteVeleroBackup asks Velero to delete a backup and waits for the cleanup to finish.
// Directly deleting a Backup CR can leave Azure disk snapshots behind.
func deleteVeleroBackup(testCtx *internal.TestContext, backupName string) {
	current := &unstructured.Unstructured{}
	current.SetGroupVersionKind(veleroGVK("Backup"))
	err := testCtx.MgmtClient.Get(testCtx.Context, crclient.ObjectKey{Namespace: backuprestore.DefaultOADPNamespace, Name: backupName}, current)
	if apierrors.IsNotFound(err) {
		return
	}
	Expect(err).NotTo(HaveOccurred())

	request := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "velero.io/v1",
		"kind":       "DeleteBackupRequest",
		"metadata": map[string]interface{}{
			"generateName": "standalone-velero-delete-",
			"namespace":    backuprestore.DefaultOADPNamespace,
		},
		"spec": map[string]interface{}{"backupName": backupName},
	}}
	Expect(testCtx.MgmtClient.Create(testCtx.Context, request)).To(Succeed())
	err = wait.PollUntilContextTimeout(testCtx.Context, 10*time.Second, 15*time.Minute, true,
		func(ctx context.Context) (bool, error) {
			current := &unstructured.Unstructured{}
			current.SetGroupVersionKind(veleroGVK("DeleteBackupRequest"))
			if err := testCtx.MgmtClient.Get(ctx, crclient.ObjectKeyFromObject(request), current); err != nil {
				if apierrors.IsNotFound(err) {
					return true, nil
				}
				return false, err
			}
			deleteErrors, _, err := unstructured.NestedStringSlice(current.Object, "status", "errors")
			if err != nil {
				return false, err
			}
			if len(deleteErrors) > 0 {
				return false, fmt.Errorf("Velero reported backup deletion errors: %v", deleteErrors)
			}
			phase, _, err := unstructured.NestedString(current.Object, "status", "phase")
			return phase == "Processed", err
		})
	Expect(err).NotTo(HaveOccurred(), "failed to finish deletion of Backup %s", backupName)
}

// logRetainedBackup records the Backup that was kept because the hosted cluster was not verified
// as restored, along with its expiration, so the recovery can be retried by hand.
func logRetainedBackup(testCtx *internal.TestContext, backupName string) {
	expiration := "unknown"
	current := &unstructured.Unstructured{}
	current.SetGroupVersionKind(veleroGVK("Backup"))
	if err := testCtx.MgmtClient.Get(testCtx.Context, crclient.ObjectKey{Namespace: backuprestore.DefaultOADPNamespace, Name: backupName}, current); err == nil {
		if value, found, _ := unstructured.NestedString(current.Object, "status", "expiration"); found {
			expiration = value
		}
	}
	GinkgoWriter.Printf("Recovery was not verified, so Velero Backup %s/%s was kept (expires %s). Restore from it to recover the hosted cluster %s/%s.\n",
		backuprestore.DefaultOADPNamespace, backupName, expiration, testCtx.ClusterNamespace, testCtx.ClusterName)
	GinkgoLogr.Info("Retained Velero backup for manual recovery", "backup", backupName, "expiration", expiration)
}
