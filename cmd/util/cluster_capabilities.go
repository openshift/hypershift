package util

import (
	"fmt"
	"slices"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

// SupportedDisabledClusterCapabilities is the canonical list of cluster capabilities that
// may be disabled via the --disable-cluster-capabilities flag. It is shared by the cluster
// create command (cmd/cluster/core) and the Azure infra create command (cmd/infra/azure) so
// the accepted values stay in sync between them.
var SupportedDisabledClusterCapabilities = []string{
	string(hyperv1.ImageRegistryCapability),
	string(hyperv1.OpenShiftSamplesCapability),
	string(hyperv1.InsightsCapability),
	string(hyperv1.BaremetalCapability),
	string(hyperv1.ConsoleCapability),
	string(hyperv1.NodeTuningCapability),
	string(hyperv1.IngressCapability),
}

// ValidateDisabledClusterCapabilities returns an error if any of the provided capability
// names is not one of SupportedDisabledClusterCapabilities. The accepted values and error
// text are shared so both the cluster and infra create commands reject the same inputs.
func ValidateDisabledClusterCapabilities(disabledCapabilities []string) error {
	for _, capability := range disabledCapabilities {
		if !slices.Contains(SupportedDisabledClusterCapabilities, capability) {
			return fmt.Errorf("unknown disabled capability: %s, accepted values are: %v", capability, SupportedDisabledClusterCapabilities)
		}
	}
	return nil
}
