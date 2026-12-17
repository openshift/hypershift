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
	"encoding/json"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	cpomanifests "github.com/openshift/hypershift/pkg/manifests/cpo"
	hyperapi "github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/test/e2e/v2/internal"
	v2util "github.com/openshift/hypershift/test/e2e/v2/util"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/utils/ptr"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// eventTTLTestMinutes is inside the supported 5-180 range and differs from the 180m default, so
	// the assertions below distinguish a propagated value from the default.
	eventTTLTestMinutes = 30

	// eventTTLMinimumMinutes is the smallest value the API accepts. The expiry spec uses it so the
	// test waits out a real TTL rather than parking a CI lane for hours.
	eventTTLMinimumMinutes = 5

	// defaultEventTTL is the value the control plane operator renders when eventTTLMinutes is unset.
	defaultEventTTL = "180m"

	// hostedClusterCRDName is the HostedCluster CRD, inspected to detect whether the
	// KubeAPIServerEventTTL-gated eventTTLMinutes field is present in the installed schema.
	hostedClusterCRDName = "hostedclusters.hypershift.openshift.io"

	// kasDeploymentName is the kube-apiserver deployment in the control plane namespace.
	kasDeploymentName = "kube-apiserver"

	// kasConfigHashAnnotation is stamped on every control plane pod template by the control plane
	// component framework. Its value hashes the contents of every ConfigMap and Secret the pod
	// mounts, kas-config included, so it changes exactly when the rendered kube-apiserver
	// configuration changes. A deployment still carrying the previous hash is still running the
	// previous configuration, however healthy it reports itself to be.
	kasConfigHashAnnotation = "component.hypershift.openshift.io/config-hash"

	// eventTTLProbeNamespace is the hosted cluster namespace the probe events are written to.
	eventTTLProbeNamespace = "default"

	// eventTTLExpiryBudget bounds the wait, measured from the write, for a 5 minute TTL to actually
	// remove an event. The kube-apiserver attaches an etcd lease at write time and reuses leases
	// within a short window, so expiry lands shortly after the TTL rather than exactly on it.
	eventTTLExpiryBudget = 10 * time.Minute

	// eventTTLRetentionFloor is how long the probe event has to survive, measured from the write.
	// An immediate read only proves the write landed, and a kube-apiserver that attached a much
	// shorter lease than it was asked for would still satisfy eventTTLExpiryBudget above. Requiring
	// the probe to outlive a conservative fraction of the configured 5 minutes rules that out while
	// leaving room for polling jitter.
	eventTTLRetentionFloor = 3 * time.Minute

	// eventTTLReadConfirmBudget bounds the read that confirms the probe is still there once the
	// retention floor has elapsed. Transient errors are tolerated during the floor itself, so this
	// read is what stops a sustained API outage from being mistaken for retention. It stays well
	// inside the remaining 2 minutes of the 5 minute TTL.
	eventTTLReadConfirmBudget = 1 * time.Minute

	// eventTTLRestoreSettleWindow is how long the restored default has to hold before cleanup
	// accepts it, so that a reconcile still carrying the test value cannot re-render it into the
	// cluster the next spec runs against.
	eventTTLRestoreSettleWindow = 30 * time.Second

	// hostedClusterRequestTimeout bounds a single hosted cluster API request. The hosted cluster
	// client carries no request timeout of its own and Gomega cannot interrupt a synchronous
	// polling callback, so an endpoint that accepts the connection and then stops responding would
	// otherwise block teardown and every spec that follows.
	hostedClusterRequestTimeout = 30 * time.Second
)

func RegisterHostedClusterEventTTLTests(getTestCtx internal.TestContextGetter) {
	EventTTLPropagationTest(getTestCtx)
}

// kasEventTTL reads the --event-ttl value the control plane operator rendered into the
// kube-apiserver config ConfigMap in the control plane namespace.
func kasEventTTL(tc *internal.TestContext) (string, error) {
	cm := cpomanifests.KubeAPIServerConfigMap(tc.ControlPlaneNamespace)
	if err := tc.MgmtClient.Get(tc.Context, crclient.ObjectKeyFromObject(cm), cm); err != nil {
		return "", fmt.Errorf("failed to get %s ConfigMap: %w", cm.Name, err)
	}

	raw, ok := cm.Data[cpomanifests.KubeAPIServerConfigKey]
	if !ok {
		return "", fmt.Errorf("%s ConfigMap has no %q key", cm.Name, cpomanifests.KubeAPIServerConfigKey)
	}

	// Decode only the argument of interest; the full KubeAPIServerConfig type is not needed here.
	var config struct {
		APIServerArguments map[string][]string `json:"apiServerArguments"`
	}
	if err := json.Unmarshal([]byte(raw), &config); err != nil {
		return "", fmt.Errorf("failed to unmarshal kube-apiserver config: %w", err)
	}

	values := config.APIServerArguments["event-ttl"]
	if len(values) != 1 {
		return "", fmt.Errorf("expected exactly one event-ttl argument, got %v", values)
	}

	return values[0], nil
}

// eventTTLMatches reports whether two --event-ttl values represent the same duration.
// The kube-apiserver accepts any Go duration spelling, so equivalent values such as
// "3h" and "180m" compare equal, while a genuinely different duration compares false.
func eventTTLMatches(got, want string) (bool, error) {
	gotDuration, err := time.ParseDuration(got)
	if err != nil {
		return false, fmt.Errorf("failed to parse event-ttl %q: %w", got, err)
	}
	wantDuration, err := time.ParseDuration(want)
	if err != nil {
		return false, fmt.Errorf("failed to parse expected event-ttl %q: %w", want, err)
	}
	return gotDuration == wantDuration, nil
}

// eventTTLMinutesInCRDSchema reports whether the installed HostedCluster CRD exposes
// spec.operatorConfiguration.kubeAPIServer.eventTTLMinutes. The field is gated on
// KubeAPIServerEventTTL, which is enabled in every feature set from 5.2 onwards and only in
// TechPreviewNoUpgrade before that. Where the field is absent from the schema the API server
// silently prunes it from any write, which would otherwise leave these tests waiting for a
// propagation that can never happen.
func eventTTLMinutesInCRDSchema(tc *internal.TestContext) (bool, error) {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := tc.MgmtClient.Get(tc.Context, crclient.ObjectKey{Name: hostedClusterCRDName}, crd); err != nil {
		return false, fmt.Errorf("failed to get %s CRD: %w", hostedClusterCRDName, err)
	}

	for _, version := range crd.Spec.Versions {
		if version.Name != hyperv1.GroupVersion.Version || version.Schema == nil || version.Schema.OpenAPIV3Schema == nil {
			continue
		}

		schema := version.Schema.OpenAPIV3Schema
		for _, field := range []string{"spec", "operatorConfiguration", "kubeAPIServer", "eventTTLMinutes"} {
			next, ok := schema.Properties[field]
			if !ok {
				return false, nil
			}
			schema = &next
		}
		return true, nil
	}

	return false, fmt.Errorf("%s CRD does not serve version %s", hostedClusterCRDName, hyperv1.GroupVersion.Version)
}

// restoreEventTTLPatch builds the merge patch that undoes setting eventTTLMinutes on original.
// KubeAPIServerOperatorSpec carries MinProperties=1, so clearing eventTTLMinutes alone would
// leave an empty kubeAPIServer object and be rejected at admission. The whole object, or the
// whole operatorConfiguration, has to go when the test introduced it.
func restoreEventTTLPatch(original *hyperv1.HostedCluster) []byte {
	switch {
	case original.Spec.OperatorConfiguration == nil:
		return []byte(`{"spec":{"operatorConfiguration":null}}`)
	case original.Spec.OperatorConfiguration.KubeAPIServer == (hyperv1.KubeAPIServerOperatorSpec{}):
		return []byte(`{"spec":{"operatorConfiguration":{"kubeAPIServer":null}}}`)
	default:
		return []byte(`{"spec":{"operatorConfiguration":{"kubeAPIServer":{"eventTTLMinutes":null}}}}`)
	}
}

// eventTTLHostedAPIReachable reports whether the hosted cluster's kube-apiserver can be reached
// from outside its VPC, which is what the kubeconfig in HostedCluster.Status.KubeConfig points at.
// A private-only cluster has no such endpoint and would need
// internal.TestContext.GetHostedClusterClientViaPortForward instead. That client pins the
// connection to one kube-apiserver pod, which this spec deliberately rolls out from under itself,
// so it is not a drop-in substitute. The variant this coverage runs on is public
// (test/e2e/v2/lifecycle/aws.go), so the spec says why it cannot run rather than carrying a second
// client path nothing exercises.
func eventTTLHostedAPIReachable(hc *hyperv1.HostedCluster) bool {
	if hc.Spec.Platform.AWS != nil {
		return hc.Spec.Platform.AWS.EndpointAccess != hyperv1.Private
	}
	if hc.Spec.Platform.Azure != nil {
		return hc.Spec.Platform.Azure.Topology != hyperv1.AzureTopologyPrivate
	}
	return true
}

// eventTTLHostedClusterClient builds a hosted cluster client whose REST config carries a request
// timeout.
//
// The per-call deadlines in onHostedCluster are not sufficient on their own. controller-runtime
// resolves an object's REST mapping inside Create and Get, before the call context is used, and
// the lazy mapper runs discovery on a context of its own. The shared helper leaves
// rest.Config.Timeout unset, so a hosted cluster that accepts the connection and then stops
// responding during discovery would block past the call deadline and take the spec's teardown with
// it. A timeout on the REST config reaches every request the client makes, discovery included.
func eventTTLHostedClusterClient(tc *internal.TestContext, hc *hyperv1.HostedCluster) (crclient.Client, error) {
	restConfig, err := tc.GetHostedClusterRESTConfig(hc)
	if err != nil {
		return nil, err
	}
	restConfig.Timeout = hostedClusterRequestTimeout
	return crclient.New(restConfig, crclient.Options{Scheme: hyperapi.Scheme})
}

// onHostedCluster runs a single hosted cluster API call under a deadline-bearing child of ctx.
// See hostedClusterRequestTimeout for why the deadline is necessary.
func onHostedCluster(ctx context.Context, call func(context.Context) error) error {
	reqCtx, cancel := context.WithTimeout(ctx, hostedClusterRequestTimeout)
	defer cancel()
	return call(reqCtx)
}

// readEventTTLProbe reads a probe event back from the hosted cluster under a bounded request
// context. The result is discarded; only the error matters to the specs below.
func readEventTTLProbe(ctx context.Context, hostedClusterClient crclient.Client, event *corev1.Event) error {
	return onHostedCluster(ctx, func(reqCtx context.Context) error {
		return hostedClusterClient.Get(reqCtx, crclient.ObjectKeyFromObject(event), &corev1.Event{})
	})
}

// kasDeployment reads the kube-apiserver deployment from the control plane namespace.
func kasDeployment(tc *internal.TestContext) (*appsv1.Deployment, error) {
	deployment := &appsv1.Deployment{}
	key := crclient.ObjectKey{Namespace: tc.ControlPlaneNamespace, Name: kasDeploymentName}
	if err := tc.MgmtClient.Get(tc.Context, key, deployment); err != nil {
		return nil, fmt.Errorf("failed to get the %s deployment: %w", kasDeploymentName, err)
	}
	return deployment, nil
}

// kasConfigHash returns the configuration hash currently stamped on the kube-apiserver pod
// template. See kasConfigHashAnnotation for what the value covers.
func kasConfigHash(tc *internal.TestContext) (string, error) {
	deployment, err := kasDeployment(tc)
	if err != nil {
		return "", err
	}
	hash := deployment.Spec.Template.Annotations[kasConfigHashAnnotation]
	if hash == "" {
		return "", fmt.Errorf("%s pod template carries no %s annotation", kasDeploymentName, kasConfigHashAnnotation)
	}
	return hash, nil
}

// expectRenderedEventTTL asserts that the rendered kube-apiserver configuration carries want.
// It takes a Gomega so that polling callers keep their retry handling.
func expectRenderedEventTTL(g Gomega, tc *internal.TestContext, want string) {
	GinkgoHelper()
	ttl, err := kasEventTTL(tc)
	g.Expect(err).NotTo(HaveOccurred(), "failed to read --event-ttl from the rendered kube-apiserver configuration")
	matched, err := eventTTLMatches(ttl, want)
	g.Expect(err).NotTo(HaveOccurred(), "failed to compare the rendered event-ttl %q with the expected %q", ttl, want)
	g.Expect(matched).To(BeTrue(), "expected the rendered event-ttl %q, got %q", want, ttl)
}

// waitForRenderedEventTTL waits for the control plane operator to render want into the
// kube-apiserver config ConfigMap.
func waitForRenderedEventTTL(tc *internal.TestContext, want string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		expectRenderedEventTTL(g, tc, want)
	}).WithContext(tc.Context).WithTimeout(10*time.Minute).WithPolling(10*time.Second).Should(Succeed(),
		"the control plane operator should render --event-ttl %s without recreating the cluster", want)
}

// waitForKASRolloutComplete waits until the kube-apiserver deployment is serving the pod template
// that carries the new configuration: the pod template has left supersededConfigHash, the latest
// generation is observed, and every replica is updated, present, available, and no longer
// terminating.
//
// Rendering --event-ttl into the config ConfigMap only proves the control plane operator agreed
// with the field. This proves the kube-apiserver itself accepted the value: a flag the
// kube-apiserver rejects fails at startup, so the new pods would never become available and the
// old ones would stay up while the ConfigMap already shows the new value.
//
// supersededConfigHash is the hash observed before the change. Pass an empty string only when
// there is no previous configuration to leave behind, because the deployment reaches a fully
// available state on the old pod template long before the control plane operator replaces it.
//
// It returns the deployment snapshot the final, successful poll checked. Callers that need the
// settled generation must use that snapshot rather than reading the deployment again: a rollout
// starting between the wait and a separate read would be silently adopted as the baseline.
func waitForKASRolloutComplete(tc *internal.TestContext, supersededConfigHash string) *appsv1.Deployment {
	GinkgoHelper()
	var rolledOut *appsv1.Deployment
	Eventually(func(g Gomega) {
		deployment, err := kasDeployment(tc)
		g.Expect(err).NotTo(HaveOccurred(), "failed to read the %s deployment", kasDeploymentName)
		g.Expect(deployment.Spec.Replicas).NotTo(BeNil(), "%s deployment should have spec.replicas set", kasDeploymentName)

		// The pod template has to carry the new configuration before its rollout status means
		// anything. The control plane operator writes ConfigMaps before workloads, so a deployment
		// it has not reached yet reports its own generation as observed and every replica as
		// available while still running the previous --event-ttl.
		hash := deployment.Spec.Template.Annotations[kasConfigHashAnnotation]
		g.Expect(hash).NotTo(BeEmpty(), "%s pod template should carry the %s annotation", kasDeploymentName, kasConfigHashAnnotation)
		if supersededConfigHash != "" {
			g.Expect(hash).NotTo(Equal(supersededConfigHash),
				"%s pod template still hashes to the configuration that was in place before the change", kasDeploymentName)
		}

		desired := *deployment.Spec.Replicas
		g.Expect(deployment.Status.ObservedGeneration).To(BeNumerically(">=", deployment.Generation),
			"%s deployment status should observe the latest generation", kasDeploymentName)
		g.Expect(deployment.Status.UpdatedReplicas).To(Equal(desired), "%s should have all replicas updated", kasDeploymentName)
		g.Expect(deployment.Status.Replicas).To(Equal(desired), "%s should have no surge replicas remaining", kasDeploymentName)
		g.Expect(deployment.Status.AvailableReplicas).To(Equal(desired), "%s should have all replicas available", kasDeploymentName)
		// Status.Replicas counts only non-terminating pods, so every check above can hold while a
		// pod from the previous template is still serving writes on the previous TTL. The field is
		// nil where the cluster does not track terminating replicas, which reads as none.
		g.Expect(ptr.Deref(deployment.Status.TerminatingReplicas, 0)).To(BeZero(),
			"%s pods from the previous rollout should have finished terminating", kasDeploymentName)

		// Assigned last so that only a snapshot every check above accepted is handed back.
		rolledOut = deployment
	}).WithContext(tc.Context).WithTimeout(15*time.Minute).WithPolling(10*time.Second).Should(Succeed(),
		"the %s deployment should roll out and stay available on the new event-ttl", kasDeploymentName)
	return rolledOut
}

// supersededKASConfigHash returns the configuration hash the kube-apiserver is about to leave
// behind, or the empty string when there is nothing to supersede. An error means the current state
// could not be established; the caller decides what to do about it.
//
// baselineConfigHash is the hash the spec found before it mutated anything. The control plane
// operator writes ConfigMaps before workloads, so a spec that failed in between leaves the
// ConfigMap on the test value while the deployment still carries the baseline hash. Restoring the
// default puts the same content back, and the hash is deterministic over that content, so the
// deployment would keep the baseline hash and a wait for it to change would never finish.
func supersededKASConfigHash(tc *internal.TestContext, baselineConfigHash string) (string, error) {
	rendered, err := kasEventTTL(tc)
	if err != nil {
		return "", err
	}
	isDefault, err := eventTTLMatches(rendered, defaultEventTTL)
	if err != nil {
		return "", err
	}
	if isDefault {
		return "", nil
	}
	currentHash, err := kasConfigHash(tc)
	if err != nil {
		return "", err
	}
	if currentHash == baselineConfigHash {
		// The test value never reached the pod template, so the restore leaves no hash behind.
		return "", nil
	}
	return currentHash, nil
}

// eventTTLAlreadyRestored reports whether the HostedCluster carries no eventTTLMinutes and the
// control plane operator has already rendered the platform default back. The spec that clears the
// field asserts the revert itself, so its cleanup has nothing left to do, and repeating the patch
// would cost another settle window and rollout wait on a shared lane. Any error reads as "not
// restored": the full restore path below is always safe to run.
//
// A rendered default is the evidence that matters. The control plane operator renders from the
// HostedControlPlane, so the default can only be in the ConfigMap if a reconcile has already
// processed the cleared field.
func eventTTLAlreadyRestored(tc *internal.TestContext, hc *hyperv1.HostedCluster) bool {
	current := &hyperv1.HostedCluster{}
	if err := tc.MgmtClient.Get(tc.Context, crclient.ObjectKeyFromObject(hc), current); err != nil {
		return false
	}
	if current.Spec.OperatorConfiguration != nil && current.Spec.OperatorConfiguration.KubeAPIServer.EventTTLMinutes != 0 {
		return false
	}
	rendered, err := kasEventTTL(tc)
	if err != nil {
		return false
	}
	isDefault, err := eventTTLMatches(rendered, defaultEventTTL)
	return err == nil && isDefault
}

// restoreEventTTL returns the HostedCluster to the configuration the spec found it in.
//
// Reading the default back out of the rendered configuration is not on its own evidence that the
// restore was processed. A spec that failed early can leave the control plane operator
// mid-reconcile on the test value: the ConfigMap would still show the default, the check would
// pass immediately, and the in-flight reconcile would then apply the test value to whichever spec
// runs next. So wait for the cleared field to reach the HostedControlPlane the control plane
// operator actually renders from, and then require the default to hold rather than merely be
// observed once. A spec that already cleared the field and waited the revert out needs none of
// that, so that case is recognized and skipped rather than paid for twice.
//
// baselineConfigHash is the kube-apiserver configuration hash the caller observed before it
// mutated anything; see supersededKASConfigHash for what it rules out.
func restoreEventTTL(tc *internal.TestContext, hc *hyperv1.HostedCluster, restorePatch []byte, baselineConfigHash string) {
	GinkgoHelper()

	if eventTTLAlreadyRestored(tc, hc) {
		// Still confirm the control plane has settled, which costs one read when it has.
		waitForKASRolloutComplete(tc, "")
		return
	}

	// Only a value that reached the pod template leaves a rollout to wait for. A spec that failed
	// before the control plane operator rendered it has no configuration to supersede, and
	// demanding a new hash would then block until the timeout.
	//
	// An observation that fails is reported rather than asserted on. Restoring the cluster matters
	// more than the strength of the rollout check that follows, and the patch below has to be
	// attempted either way, so a failure here degrades the check to "available on some template"
	// and says so instead of weakening it silently.
	supersededConfigHash, err := supersededKASConfigHash(tc, baselineConfigHash)
	if err != nil {
		AddReportEntry("event-ttl restore could not observe the superseded kube-apiserver configuration", err.Error())
	}

	Expect(tc.MgmtClient.Patch(tc.Context, hc, crclient.RawPatch(types.MergePatchType, restorePatch))).
		To(Succeed(), "failed to clear eventTTLMinutes from the HostedCluster")

	Eventually(func(g Gomega) {
		hcp := &hyperv1.HostedControlPlane{}
		g.Expect(tc.MgmtClient.Get(tc.Context, types.NamespacedName{Namespace: tc.ControlPlaneNamespace, Name: hc.Name}, hcp)).
			To(Succeed(), "failed to read the %s/%s HostedControlPlane", tc.ControlPlaneNamespace, hc.Name)
		if hcp.Spec.OperatorConfiguration == nil {
			return
		}
		g.Expect(hcp.Spec.OperatorConfiguration.KubeAPIServer.EventTTLMinutes).To(BeZero(),
			"the HostedControlPlane still carries eventTTLMinutes after the HostedCluster field was cleared")
	}).WithContext(tc.Context).WithTimeout(5*time.Minute).WithPolling(10*time.Second).Should(Succeed(),
		"clearing eventTTLMinutes should reach the HostedControlPlane the control plane operator renders from")

	waitForRenderedEventTTL(tc, defaultEventTTL)

	Consistently(func(g Gomega) {
		expectRenderedEventTTL(g, tc, defaultEventTTL)
	}).WithContext(tc.Context).WithTimeout(eventTTLRestoreSettleWindow).WithPolling(5*time.Second).Should(Succeed(),
		"a reconcile still holding the test value should not re-render it after the restore")

	// Leave the control plane settled so a later failure is attributed to the spec that caused it
	// rather than to whichever spec shares the cluster next.
	waitForKASRolloutComplete(tc, supersededConfigHash)
}

// configureEventTTL sets eventTTLMinutes on the HostedCluster, waits for the control plane
// operator to render it and for the kube-apiserver to come back on the new value, and registers
// the cleanup that restores the cluster to the configuration it was found in. The field is day-2
// mutable, so leaving it set would hand the next spec a differently configured cluster.
func configureEventTTL(tc *internal.TestContext, hc *hyperv1.HostedCluster, minutes int32) {
	GinkgoHelper()

	// Read the hash the cluster is on before anything is registered or written: it is both what
	// this rollout has to leave behind and what tells cleanup whether the test value ever reached
	// the pod template.
	baselineConfigHash, err := kasConfigHash(tc)
	Expect(err).NotTo(HaveOccurred(), "failed to read the baseline %s configuration hash", kasDeploymentName)

	restorePatch := restoreEventTTLPatch(hc)
	DeferCleanup(func() {
		restoreEventTTL(tc, hc, restorePatch, baselineConfigHash)
	})

	patch := []byte(fmt.Sprintf(`{"spec":{"operatorConfiguration":{"kubeAPIServer":{"eventTTLMinutes":%d}}}}`, minutes))
	Expect(tc.MgmtClient.Patch(tc.Context, hc, crclient.RawPatch(types.MergePatchType, patch))).
		To(Succeed(), "failed to set eventTTLMinutes to %d on the HostedCluster", minutes)

	waitForRenderedEventTTL(tc, fmt.Sprintf("%dm", minutes))
	waitForKASRolloutComplete(tc, baselineConfigHash)
}

// eventTTLProbeEvent builds a synthetic event for the hosted cluster. The involved object is the
// namespace the event lives in, which keeps it valid without depending on any workload: core v1
// event validation only requires that the event namespace and the involved object namespace
// agree, not that the referenced object exists.
func eventTTLProbeEvent(prefix string) *corev1.Event {
	now := metav1.Now()
	return &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-%s", prefix, utilrand.String(8)),
			Namespace: eventTTLProbeNamespace,
		},
		InvolvedObject: corev1.ObjectReference{
			APIVersion: "v1",
			Kind:       "Namespace",
			Name:       eventTTLProbeNamespace,
			Namespace:  eventTTLProbeNamespace,
		},
		Reason:         "HyperShiftEventTTLProbe",
		Message:        "synthetic event written by the HyperShift event TTL e2e test",
		Type:           corev1.EventTypeNormal,
		Source:         corev1.EventSource{Component: "hypershift-e2e"},
		FirstTimestamp: now,
		LastTimestamp:  now,
		Count:          1,
	}
}

// createEventTTLProbe writes a probe event into the hosted cluster and registers its deletion,
// returning the event and the moment the write completed. The whole point of the expiry spec is
// that the kube-apiserver removes these on its own, so the cleanup tolerates an already-deleted
// event.
func createEventTTLProbe(tc *internal.TestContext, hostedClusterClient crclient.Client, prefix string) (*corev1.Event, time.Time) {
	GinkgoHelper()

	event := eventTTLProbeEvent(prefix)
	Expect(onHostedCluster(tc.Context, func(reqCtx context.Context) error {
		return hostedClusterClient.Create(reqCtx, event)
	})).To(Succeed(), "failed to create the %s probe event", prefix)
	writtenAt := time.Now()

	// Cleanups run last-in-first-out, so this one follows the restore that configureEventTTL
	// registered and lands immediately after a kube-apiserver rollout. A single transient error
	// there would fail teardown over an event the kube-apiserver may well have removed already,
	// so retry and treat a missing event as done.
	DeferCleanup(func() {
		Eventually(func(g Gomega) {
			err := onHostedCluster(tc.Context, func(reqCtx context.Context) error {
				return hostedClusterClient.Delete(reqCtx, event)
			})
			if apierrors.IsNotFound(err) {
				return
			}
			g.Expect(err).NotTo(HaveOccurred(), "failed to clean up the %s probe event", prefix)
		}).WithContext(tc.Context).WithTimeout(2*time.Minute).WithPolling(10*time.Second).Should(Succeed(),
			"the %s probe event should be removed from the hosted cluster during teardown", prefix)
	})

	return event, writtenAt
}

func EventTTLPropagationTest(getTestCtx internal.TestContextGetter) {
	When("the event TTL is configured on a running HostedCluster", func() {
		var tc *internal.TestContext
		var hc *hyperv1.HostedCluster

		BeforeEach(func() {
			tc = getTestCtx()

			// eventTTLMinutes and its rendering into the kube-apiserver only exist from 5.1
			// onwards. This test image is also consumed by release-branch presubmits (5.0,
			// 4.22) whose CPO hard-codes --event-ttl to 3h and ignores the field, so running
			// there would only time out waiting for a propagation that can never happen.
			tc.SkipIfVersionBelow(v2util.Version51)

			var err error
			hc, err = tc.GetHostedCluster()
			Expect(err).NotTo(HaveOccurred(), "failed to read the HostedCluster under test")

			supported, err := eventTTLMinutesInCRDSchema(tc)
			Expect(err).NotTo(HaveOccurred(), "failed to inspect the installed %s CRD schema", hostedClusterCRDName)
			if !supported {
				// Below 5.2 the gate is TechPreviewNoUpgrade-only, so a lane that installs the
				// operator with the Default feature set legitimately has no such field and the
				// right outcome is still a skip. This test image is consumed by release-branch
				// presubmits, so that case is live, not hypothetical.
				tc.SkipIfVersionBelow(v2util.Version52)

				// From 5.2 the gate is enabled in every feature set, so an absent field no
				// longer means "this lane does not have the gate". It means the gate was
				// reverted or the CRDs were not regenerated, which the lane should report
				// rather than skip past.
				Fail("spec.operatorConfiguration.kubeAPIServer.eventTTLMinutes is missing from the installed HostedCluster CRD. " +
					"KubeAPIServerEventTTL is enabled in Default from 5.2, so the gate was reverted or the CRDs were not regenerated.")
			}

			if hc.Spec.OperatorConfiguration != nil && hc.Spec.OperatorConfiguration.KubeAPIServer.EventTTLMinutes != 0 {
				Skip("HostedCluster already sets spec.operatorConfiguration.kubeAPIServer.eventTTLMinutes")
			}
		})

		It("should render the platform default --event-ttl when eventTTLMinutes is unset", Label(internal.InformingLabel), func() {
			By("reading the rendered kube-apiserver configuration")
			ttl, err := kasEventTTL(tc)
			Expect(err).NotTo(HaveOccurred(), "failed to read --event-ttl from the rendered kube-apiserver configuration")

			matched, err := eventTTLMatches(ttl, defaultEventTTL)
			Expect(err).NotTo(HaveOccurred(), "failed to compare the rendered event-ttl %q with the platform default", ttl)
			Expect(matched).To(BeTrue(),
				"an unconfigured HostedCluster should run the platform default event-ttl %q, got %q", defaultEventTTL, ttl)
		})

		It("should reject eventTTLMinutes outside the supported range", Label(internal.InformingLabel), func() {
			// A CRD that wrongly admitted one of the values below would persist it on the shared
			// HostedCluster, and the assertion that follows would end the spec before anything
			// restored it, leaving every later spec to skip on an already-configured cluster.
			// Register the undo before the first write so it runs on unexpected success too.
			baselineConfigHash, err := kasConfigHash(tc)
			Expect(err).NotTo(HaveOccurred(), "failed to read the baseline %s configuration hash", kasDeploymentName)

			restorePatch := restoreEventTTLPatch(hc)
			DeferCleanup(func() {
				current := &hyperv1.HostedCluster{}
				Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKeyFromObject(hc), current)).
					To(Succeed(), "failed to re-read the HostedCluster to check whether a rejected write persisted")
				if current.Spec.OperatorConfiguration == nil || current.Spec.OperatorConfiguration.KubeAPIServer.EventTTLMinutes == 0 {
					// Both writes were rejected, which is what this spec expects.
					return
				}
				restoreEventTTL(tc, current, restorePatch, baselineConfigHash)
			})

			// The bounds are enforced by the CRD schema, so this proves the installed CRD carries
			// them rather than silently accepting a value the kube-apiserver would choke on.
			By("rejecting a value below the supported minimum")
			belowMinimum := []byte(`{"spec":{"operatorConfiguration":{"kubeAPIServer":{"eventTTLMinutes":4}}}}`)
			err = tc.MgmtClient.Patch(tc.Context, hc, crclient.RawPatch(types.MergePatchType, belowMinimum))
			Expect(err).To(HaveOccurred(), "eventTTLMinutes below the 5 minute minimum should be rejected at admission")
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected a validation error, got %v", err)

			By("rejecting a value above the supported maximum")
			aboveMaximum := []byte(`{"spec":{"operatorConfiguration":{"kubeAPIServer":{"eventTTLMinutes":181}}}}`)
			err = tc.MgmtClient.Patch(tc.Context, hc, crclient.RawPatch(types.MergePatchType, aboveMaximum))
			Expect(err).To(HaveOccurred(), "eventTTLMinutes above the 180 minute maximum should be rejected at admission")
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected a validation error, got %v", err)

			By("confirming the rejected writes left the rendered configuration untouched")
			ttl, err := kasEventTTL(tc)
			Expect(err).NotTo(HaveOccurred(), "failed to read --event-ttl from the rendered kube-apiserver configuration")
			matched, err := eventTTLMatches(ttl, defaultEventTTL)
			Expect(err).NotTo(HaveOccurred(), "failed to compare the rendered event-ttl %q with the platform default", ttl)
			Expect(matched).To(BeTrue(), "a rejected write should not change the rendered event-ttl, got %q", ttl)
		})

		// This spec predates the rest of the container, but it is not the same spec any more: the
		// container carries a new feature identity, so there is no accumulated result history for
		// its blocking status to protect, and the rollout and settle waits added here have never
		// run anywhere. It starts informing with the rest and is promoted once a management
		// cluster installed with KubeAPIServerEventTTL has given it signal.
		It("should render the configured value as the kube-apiserver --event-ttl flag", Label("event-ttl-propagation", internal.InformingLabel), func() {
			By("setting eventTTLMinutes on the HostedCluster")
			configureEventTTL(tc, hc, eventTTLTestMinutes)

			By("confirming the HostedCluster configuration is still reported as valid")
			Eventually(func(g Gomega) {
				current := &hyperv1.HostedCluster{}
				g.Expect(tc.MgmtClient.Get(tc.Context, crclient.ObjectKeyFromObject(hc), current)).
					To(Succeed(), "failed to read the HostedCluster under test")

				g.Expect(current.Status.Conditions).NotTo(BeEmpty(), "HostedCluster should report status conditions")

				found := false
				for _, condition := range current.Status.Conditions {
					if condition.Type == string(hyperv1.ValidHostedClusterConfiguration) {
						found = true
						g.Expect(string(condition.Status)).To(Equal("True"), "reason: %s, message: %s", condition.Reason, condition.Message)
						break
					}
				}
				g.Expect(found).To(BeTrue(), "ValidHostedClusterConfiguration condition not found")
			}).WithContext(tc.Context).WithTimeout(5*time.Minute).WithPolling(10*time.Second).Should(Succeed(),
				"setting eventTTLMinutes to %d should leave the HostedCluster configuration valid", eventTTLTestMinutes)
		})

		It("should expire hosted cluster events once the configured TTL has elapsed", Label(internal.InformingLabel), func() {
			// This is the user-visible contract: lowering eventTTLMinutes has to make events
			// actually disappear from the hosted cluster, not merely change a rendered flag.
			if !eventTTLHostedAPIReachable(hc) {
				Skip("the hosted cluster kube-apiserver is private-only, so its events cannot be read " +
					"over the endpoint in HostedCluster.Status.KubeConfig")
			}

			hostedClusterClient, err := eventTTLHostedClusterClient(tc, hc)
			Expect(err).NotTo(HaveOccurred(), "failed to build a client for the hosted cluster under test")

			By("writing a control event while the cluster is still on the default TTL")
			// The kube-apiserver attaches the TTL as an etcd lease at write time, so this event
			// keeps the 180m default and must outlive the short-TTL probe below. It is what
			// separates "the TTL was applied" from "something deleted every event".
			controlEvent, _ := createEventTTLProbe(tc, hostedClusterClient, "event-ttl-control")

			By("lowering eventTTLMinutes to the supported minimum")
			configureEventTTL(tc, hc, eventTTLMinimumMinutes)

			By("writing a probe event under the lowered TTL")
			probeEvent, probeWrittenAt := createEventTTLProbe(tc, hostedClusterClient, "event-ttl-probe")

			By("confirming the probe event survives most of its TTL")
			// Only an expiry is a failure here. These polls cross the hosted cluster's public
			// endpoint, and Consistently stops on the first error, so a load balancer blip over
			// the retention window would otherwise be reported as an event that expired early.
			// An expired event can never come back, so NotFound is decided immediately and
			// everything else is left to the confirming read below.
			Consistently(func(g Gomega) {
				err := readEventTTLProbe(tc.Context, hostedClusterClient, probeEvent)
				g.Expect(apierrors.IsNotFound(err)).To(BeFalse(),
					"the probe event expired before the %s retention floor", eventTTLRetentionFloor)
			}).WithContext(tc.Context).
				WithTimeout(time.Until(probeWrittenAt.Add(eventTTLRetentionFloor))).
				WithPolling(15*time.Second).Should(Succeed(),
				"an event written under a %d minute TTL should not disappear within %s of being written",
				eventTTLMinimumMinutes, eventTTLRetentionFloor)

			// Tolerating errors above means an endpoint that was unreachable throughout would have
			// proved nothing, so require one clean read now. A probe that is genuinely gone fails
			// here at once rather than after the budget.
			Eventually(func(g Gomega) {
				err := readEventTTLProbe(tc.Context, hostedClusterClient, probeEvent)
				if apierrors.IsNotFound(err) {
					StopTrying(fmt.Sprintf("the probe event expired before the %s retention floor", eventTTLRetentionFloor)).Wrap(err).Now()
				}
				g.Expect(err).NotTo(HaveOccurred(), "failed to read the probe event back from the hosted cluster")
			}).WithContext(tc.Context).WithTimeout(eventTTLReadConfirmBudget).WithPolling(10*time.Second).Should(Succeed(),
				"an event written under a %d minute TTL should still be readable %s after it was written",
				eventTTLMinimumMinutes, eventTTLRetentionFloor)

			By("waiting for the kube-apiserver to expire the probe event")
			Eventually(func(g Gomega) {
				err := readEventTTLProbe(tc.Context, hostedClusterClient, probeEvent)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(),
					"expected the probe event to be gone, got err=%v", err)
			}).WithContext(tc.Context).
				WithTimeout(time.Until(probeWrittenAt.Add(eventTTLExpiryBudget))).
				WithPolling(15*time.Second).Should(Succeed(),
				"an event written under a %d minute TTL should be removed within %s of being written",
				eventTTLMinimumMinutes, eventTTLExpiryBudget)

			By("confirming the control event written under the default TTL is still present")
			Eventually(func(g Gomega) {
				g.Expect(readEventTTLProbe(tc.Context, hostedClusterClient, controlEvent)).To(Succeed())
			}).WithContext(tc.Context).WithTimeout(2*time.Minute).WithPolling(10*time.Second).Should(Succeed(),
				"an event written before the TTL was lowered should keep its original %s TTL", defaultEventTTL)
		})

		It("should restore the platform default when eventTTLMinutes is cleared", Label(internal.InformingLabel), func() {
			// Capture the clearing patch before the field is set: a successful Patch writes the
			// server's response back into hc, so computing it afterwards would see the
			// configuration this spec just added and emit a patch that empties kubeAPIServer,
			// which MinProperties=1 rejects.
			clearPatch := restoreEventTTLPatch(hc)

			By("setting eventTTLMinutes on the HostedCluster")
			// configureEventTTL registers the restore as a cleanup, so this spec drives the
			// change and then asserts the revert explicitly rather than relying on teardown.
			configureEventTTL(tc, hc, eventTTLTestMinutes)

			By("clearing the field again")
			configuredConfigHash, err := kasConfigHash(tc)
			Expect(err).NotTo(HaveOccurred(), "failed to read the configured %s configuration hash", kasDeploymentName)
			Expect(tc.MgmtClient.Patch(tc.Context, hc, crclient.RawPatch(types.MergePatchType, clearPatch))).
				To(Succeed(), "failed to clear eventTTLMinutes from the HostedCluster")

			By("waiting for the kube-apiserver to return to the platform default")
			waitForRenderedEventTTL(tc, defaultEventTTL)
			waitForKASRolloutComplete(tc, configuredConfigHash)
		})
	})
}

var _ = Describe("[sig-hypershift][Jira:Hypershift][OCPFeatureGate:KubeAPIServerEventTTL] Hosted Cluster Event TTL", Label("lifecycle", "hosted-cluster-event-ttl"), func() {
	var testCtx *internal.TestContext

	BeforeEach(func() {
		testCtx = internal.GetTestContext()
		Expect(testCtx).NotTo(BeNil(), "test context should be set up in BeforeSuite")
	})

	RegisterHostedClusterEventTTLTests(func() *internal.TestContext { return testCtx })
})
