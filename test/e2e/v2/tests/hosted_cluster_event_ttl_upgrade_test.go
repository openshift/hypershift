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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/test/e2e/v2/internal"
	v2util "github.com/openshift/hypershift/test/e2e/v2/util"

	"k8s.io/apimachinery/pkg/types"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// eventTTLUpgradeSettleWindow is how long the kube-apiserver deployment has to hold its
	// generation after the upgrade reports complete. See the spec below for why a quiet window is
	// the observable form of "no rollout beyond the upgrade's own".
	eventTTLUpgradeSettleWindow = 3 * time.Minute
)

// expectKASGenerationDelta asserts that the kube-apiserver deployment moved exactly want
// generations from before, and returns the generation it settled on.
func expectKASGenerationDelta(tc *internal.TestContext, before, want int64) int64 {
	GinkgoHelper()
	deployment, err := kasDeployment(tc)
	Expect(err).NotTo(HaveOccurred(), "failed to read the %s deployment", kasDeploymentName)
	Expect(deployment.Generation-before).To(Equal(want),
		"expected the %s deployment to move %d generation(s), went from %d to %d",
		kasDeploymentName, want, before, deployment.Generation)
	return deployment.Generation
}

// EventTTLUpgradeCompatibilityTest covers the upgrade half of the event TTL graduation criteria:
// a HostedCluster that predates the field keeps its retention across a control plane upgrade, and
// the upgrade does not leave an extra kube-apiserver rollout behind.
//
// It runs on the upgrade variant, after the control plane upgrade spec has driven that cluster
// from the N-1 release to the release under test. That cluster is created with
// --control-plane-availability-policy=HighlyAvailable and never sets eventTTLMinutes, which is
// exactly the starting state the criteria describe.
func EventTTLUpgradeCompatibilityTest(getTestCtx internal.TestContextGetter) {
	// Ordered because the first two specs describe the untouched post-upgrade cluster, which the
	// third spec destroys by rolling the kube-apiserver. ContinueOnFailure because each spec covers
	// a distinct criterion, so a failure in one should not hide the verdict of the others.
	When("a HostedCluster that never configured the event TTL has been upgraded", Ordered, ContinueOnFailure, func() {
		var tc *internal.TestContext
		var hc *hyperv1.HostedCluster

		BeforeEach(func() {
			tc = getTestCtx()

			// The upgraded control plane has to be one that renders the field at all. Below 5.1
			// the control plane operator hard-codes the flag and ignores eventTTLMinutes.
			tc.SkipIfVersionBelow(v2util.Version51)

			var err error
			hc, err = tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred(), "failed to read the HostedCluster under test")

			// Deliberately no skip on an already-configured HostedCluster here. These hooks run
			// after the upgrade, so a value present now may be one the upgrade itself defaulted on,
			// which is exactly the regression the first spec exists to catch; skipping on it would
			// make that spec unreachable. The spec that needs an unconfigured cluster to mutate
			// carries its own guard.
		})

		It("should keep the 180 minute default event retention across the control plane upgrade", Label(internal.InformingLabel), func() {
			By("reading the rendered kube-apiserver configuration after the upgrade")
			ttl, err := kasEventTTL(tc)
			Expect(err).NotTo(HaveOccurred(), "failed to read --event-ttl from the rendered kube-apiserver configuration")

			// eventTTLMatches compares durations, not rendered strings. A control plane that
			// predates the field hard-codes --event-ttl=3h and one that postdates it renders
			// 180m; the point of the criterion is that the retention a cluster was promised did
			// not move, and both literals promise the same three hours.
			matched, err := eventTTLMatches(ttl, defaultEventTTL)
			Expect(err).NotTo(HaveOccurred(), "failed to compare the rendered event-ttl %q with the expected %q", ttl, defaultEventTTL)
			Expect(matched).To(BeTrue(),
				"a HostedCluster that never set eventTTLMinutes should still retain events for %s after the upgrade, got %q",
				defaultEventTTL, ttl)

			By("confirming the upgrade did not introduce the field onto the HostedCluster")
			current := &hyperv1.HostedCluster{}
			Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKeyFromObject(hc), current)).
				To(Succeed(), "failed to re-read the HostedCluster to check the upgrade did not default eventTTLMinutes")
			if current.Spec.OperatorConfiguration != nil {
				Expect(current.Spec.OperatorConfiguration.KubeAPIServer.EventTTLMinutes).To(BeZero(),
					"the upgrade should not have defaulted eventTTLMinutes onto a cluster that never set it")
			}
		})

		It("should leave no kube-apiserver rollout behind once the upgrade has completed", Label(internal.InformingLabel), func() {
			// The criterion is that changing the rendered default literal adds no kube-apiserver
			// rollout beyond the upgrade's own. The two cannot be separated by counting
			// generations across the upgrade, because the control plane operator applies the new
			// payload and the new literal in the same reconcile, so a single rollout carries
			// both. What distinguishes "the literal rode along" from "the literal caused its own
			// rollout" is what happens after the upgrade reports complete: a second, separate
			// rollout would show up as a further generation bump on an otherwise settled control
			// plane. So require the deployment to be fully rolled out and then to hold still.
			By("waiting for the kube-apiserver to be fully rolled out on the upgraded payload")
			// The baseline is the snapshot the wait itself accepted, not a fresh read. A rollout
			// starting in the gap between the two would otherwise be adopted as the baseline and
			// the quiet window would then pass over the very rollout it exists to catch.
			generation := waitForKASRolloutComplete(tc, "").Generation

			By("confirming no further rollout is triggered")
			Consistently(func(g Gomega) {
				deployment, err := kasDeployment(tc)
				g.Expect(err).NotTo(HaveOccurred(), "failed to read the %s deployment during the settle window", kasDeploymentName)
				g.Expect(deployment.Generation).To(Equal(generation),
					"the %s deployment rolled again after the upgrade settled, which means something beyond the upgrade changed its configuration",
					kasDeploymentName)
			}).WithContext(tc.Context).
				WithTimeout(eventTTLUpgradeSettleWindow).WithPolling(15*time.Second).Should(Succeed(),
				"the %s deployment should hold generation %d for %s once the upgrade has completed",
				kasDeploymentName, generation, eventTTLUpgradeSettleWindow)
		})

		It("should roll the kube-apiserver exactly once when the event TTL is set and once when it is cleared", Label(internal.InformingLabel), func() {
			// Rollout behavior on a HighlyAvailable control plane. The SingleReplica equivalent
			// is covered by the same assertions in hosted_cluster_event_ttl_test.go, which run on
			// the public variant.
			supported, err := eventTTLMinutesInCRDSchema(tc)
			Expect(err).NotTo(HaveOccurred(), "failed to inspect the installed %s CRD schema", hostedClusterCRDName)
			if !supported {
				Skip("spec.operatorConfiguration.kubeAPIServer.eventTTLMinutes is gated on KubeAPIServerEventTTL " +
					"and is absent from the installed HostedCluster CRD")
			}

			// The lane places this spec on the HighlyAvailable upgrade variant, but a label-selected
			// run can reach it on any cluster, and a SingleReplica one proves nothing about the
			// HighlyAvailable half of the criterion.
			if hc.Spec.ControllerAvailabilityPolicy != hyperv1.HighlyAvailable {
				Skip("this spec covers the HighlyAvailable half of the rollout criterion and the control " +
					"plane availability policy is " + string(hc.Spec.ControllerAvailabilityPolicy))
			}

			// Unlike the read-only specs above, this one mutates the field, so it needs a cluster
			// that is not already carrying a value of its own to restore.
			if hc.Spec.OperatorConfiguration != nil && hc.Spec.OperatorConfiguration.KubeAPIServer.EventTTLMinutes != 0 {
				Skip("HostedCluster already sets spec.operatorConfiguration.kubeAPIServer.eventTTLMinutes")
			}

			// Capture the clearing patch before the field is set: a successful Patch writes the
			// server's response back into hc, so computing it afterwards would see the
			// configuration this spec just added and emit a patch that empties kubeAPIServer,
			// which MinProperties=1 rejects.
			clearPatch := restoreEventTTLPatch(hc)

			By("letting the control plane settle before counting generations")
			before := waitForKASRolloutComplete(tc, "")

			By("setting eventTTLMinutes on the HostedCluster")
			// configureEventTTL registers the restore, so the cluster is returned to the default
			// even if the assertions below fail.
			configureEventTTL(tc, hc, eventTTLTestMinutes)

			By("confirming the change cost exactly one rollout")
			configured := expectKASGenerationDelta(tc, before.Generation, 1)

			By("clearing the field again")
			// The control plane operator writes the config ConfigMap before the deployment, so the
			// rendered default can be back while the kube-apiserver still runs the configured pod
			// template. Waiting on the configured hash is what makes the wait below observe the
			// clearing rollout rather than return on the healthy configured deployment.
			configuredConfigHash, err := kasConfigHash(tc)
			Expect(err).NotTo(HaveOccurred(), "failed to read the configured %s configuration hash", kasDeploymentName)
			Expect(tc.MgmtClient.Patch(tc.Context, hc, crclient.RawPatch(types.MergePatchType, clearPatch))).
				To(Succeed(), "failed to clear eventTTLMinutes from the HostedCluster")
			waitForRenderedEventTTL(tc, defaultEventTTL)
			waitForKASRolloutComplete(tc, configuredConfigHash)

			By("confirming the revert cost exactly one rollout")
			expectKASGenerationDelta(tc, configured, 1)
		})
	})
}

// RegisterHostedClusterEventTTLUpgradeTests registers the event TTL upgrade compatibility tests.
func RegisterHostedClusterEventTTLUpgradeTests(getTestCtx internal.TestContextGetter) {
	EventTTLUpgradeCompatibilityTest(getTestCtx)
}

var _ = Describe("[sig-hypershift][Jira:Hypershift][OCPFeatureGate:KubeAPIServerEventTTL] Hosted Cluster Event TTL Upgrade",
	Label("lifecycle", "hosted-cluster-event-ttl-upgrade"), func() {
		var testCtx *internal.TestContext

		BeforeEach(func() {
			testCtx = internal.GetTestContext()
			Expect(testCtx).NotTo(BeNil(), "test context should be set up in BeforeSuite")
		})

		RegisterHostedClusterEventTTLUpgradeTests(func() *internal.TestContext { return testCtx })
	})
