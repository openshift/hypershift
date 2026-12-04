//go:build e2ev2

package tests

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/test/e2e/v2/internal"
	"github.com/openshift/hypershift/test/e2e/v2/lifecycle"
	"github.com/openshift/hypershift/test/e2e/v2/tests/azureperformance"
	"github.com/openshift/hypershift/test/e2e/v2/util"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	azurePerformanceScaledReplicas int32 = 10
	azurePerformanceScaleTimeout         = 30 * time.Minute
	azurePerformancePollInterval         = 2 * time.Second
)

var _ = Describe("[sig-hypershift][Jira:Hypershift][Feature:AzurePerformance] Azure self-managed performance",
	Label("azure-performance", "lifecycle", internal.InformingLabel), func() {
		It("measures NodePool scale-up and scale-down durations", func() {
			tc := internal.GetTestContext()
			hc, err := tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred(), "get the HostedCluster under test")
			if hc.Spec.Platform.Type != hyperv1.AzurePlatform {
				Skip("requires a self-managed Azure guest")
			}
			Expect(tc.ArtifactDir).NotTo(BeEmpty(), "ARTIFACT_DIR is required for Azure performance results")
			var samples []azureperformance.Sample
			DeferCleanup(func() {
				Expect(azureperformance.WriteResults(tc.ArtifactDir, hc.Name, samples)).To(Succeed(), "publish the collected scaling metrics")
			})

			sharedDir := internal.GetEnvVarValue("SHARED_DIR")
			Expect(sharedDir).NotTo(BeEmpty(), "SHARED_DIR is required for the Azure performance spec")
			manifest, err := lifecycle.ReadManifest(sharedDir)
			Expect(err).NotTo(HaveOccurred(), "read the Azure performance lifecycle manifest from %s", sharedDir)
			Expect(manifest.Clusters).To(HaveLen(1), "the Azure performance plan must supply one dedicated guest")
			entry, err := manifest.LookupCluster(lifecycle.AzurePerformanceVariant)
			Expect(err).NotTo(HaveOccurred(), "resolve the Azure performance guest in the lifecycle manifest")
			guestKey := crclient.ObjectKeyFromObject(hc)
			Expect(crclient.ObjectKey{Namespace: entry.Namespace, Name: entry.Name}).To(Equal(guestKey),
				"the performance spec must target the guest selected by its lifecycle plan")

			np, err := util.FindSingleActiveNodePool(tc.Context, tc.MgmtClient, guestKey)
			Expect(err).NotTo(HaveOccurred(), "find the active NodePool for HostedCluster %s", guestKey)
			key := crclient.ObjectKeyFromObject(np)
			Expect(np.Spec.AutoScaling).To(BeNil(), "NodePool %s must use a fixed replica count", key)
			Expect(util.CheckNodePoolReplicas(np, lifecycle.AzurePerformanceInitialReplicas, true)).To(Succeed(), "verify the initial readiness of NodePool %s", key)
			DeferCleanup(func() {
				err := util.SetNodePoolReplicas(tc.Context, tc.MgmtClient, key, lifecycle.AzurePerformanceInitialReplicas)
				if !apierrors.IsNotFound(err) {
					Expect(err).NotTo(HaveOccurred(), "restoring the original NodePool replica count")
				}
			})

			for _, stage := range []struct {
				replicas int32
				metric   string
			}{
				{azurePerformanceScaledReplicas, "nodepool_scale_up_duration_seconds"},
				{lifecycle.AzurePerformanceInitialReplicas, "nodepool_scale_down_duration_seconds"},
			} {
				started := time.Now()
				Expect(util.SetNodePoolReplicas(tc.Context, tc.MgmtClient, key, stage.replicas)).To(Succeed(), "set NodePool %s to %d replicas", key, stage.replicas)
				Expect(util.WaitForNodePoolReplicas(tc.Context, tc.MgmtClient, key, stage.replicas, false, azurePerformanceScaleTimeout, azurePerformancePollInterval)).To(Succeed())
				end := time.Now()
				samples = append(samples, azureperformance.Sample{
					Metric:    stage.metric,
					Value:     int64(end.Sub(started) / time.Second),
					Timestamp: end.Unix(),
				})
			}
		})
	})
