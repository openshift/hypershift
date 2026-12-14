package ignitionconsumer

import (
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/coremachineconfig"
	"github.com/openshift/hypershift/support/netutil"

	"k8s.io/apimachinery/pkg/util/validation"
)

// coreConfigMapBase is the base name of the per-CR core MachineConfig ConfigMap. No user copy
// (userConfigCopyPrefix), NTO copy (ntoCopyPrefix), or HAProxy ConfigMap name starts with it.
const coreConfigMapBase = "core-machineconfig"

// coreConfigMapName is the per-CR name of the ConfigMap holding the pool's core MachineConfigs.
func coreConfigMapName(crName string) string {
	return netutil.ShortenName(coreConfigMapBase, crName, validation.DNS1123SubdomainMaxLength)
}

// renderCoreConfig renders the pool's core MachineConfigs (FIPS, worker SSH, image digest mirrors)
// from the HostedCluster. The consumer renders them itself, rather than referencing the control-plane
// operator's ConfigMaps, so a control-plane upgrade never changes a pool's rollout inputs: only a
// HostedCluster change the consumer observes (or a change to this render) does.
func renderCoreConfig(hc *hyperv1.HostedCluster, sshKey string) (string, error) {
	return coremachineconfig.Render(coremachineconfig.Inputs{
		FIPS:                hc.Spec.FIPS,
		SSHKey:              sshKey,
		ImageContentSources: hc.Spec.ImageContentSources,
	})
}
