package nodepool

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/featuregate"

	configv1 "github.com/openshift/api/config/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestIgnitionPayloadConsumerEnabled is serial (no t.Parallel): it mutates the global management
// feature gate and restores it on return. Top-level tests run sequentially, so the flip is not observed
// by other tests.
func TestIgnitionPayloadConsumerEnabled(t *testing.T) {
	g := NewWithT(t)
	defer featuregate.ConfigureFeatureSet(string(configv1.Default))

	latched := func(hc *hyperv1.HostedCluster) *hyperv1.HostedCluster {
		if hc.Annotations == nil {
			hc.Annotations = map[string]string{}
		}
		hc.Annotations[hyperv1.IgnitionPayloadSystemActiveAnnotation] = "true"
		return hc
	}
	hc := latched(&hyperv1.HostedCluster{})
	unlatched := &hyperv1.HostedCluster{}
	disabled := latched(&hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{hyperv1.DisableIgnitionServerAnnotation: "true"}},
	})

	featuregate.ConfigureFeatureSet(string(configv1.Default))
	g.Expect(ignitionPayloadConsumerEnabled(hc, true)).To(BeFalse(), "gate off ⇒ legacy path")

	// The gate is not enabled in any feature set yet, so turn it on explicitly.
	g.Expect(featuregate.Gate().SetFromMap(map[string]bool{string(featuregate.IgnitionPayloadSystem): true})).To(Succeed())
	g.Expect(ignitionPayloadConsumerEnabled(unlatched, true)).To(BeFalse(), "no latched take-over on the HC ⇒ legacy path")
	g.Expect(ignitionPayloadConsumerEnabled(hc, true)).To(BeTrue(), "gate on + latched take-over + CPO supports split ignition ⇒ new path")
	g.Expect(ignitionPayloadConsumerEnabled(hc, false)).To(BeFalse(), "gate on but CPO lacks split-ignition support ⇒ legacy path")
	g.Expect(ignitionPayloadConsumerEnabled(disabled, true)).To(BeFalse(), "ignition disabled on the HC ⇒ legacy path")
}
