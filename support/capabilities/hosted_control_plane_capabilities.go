package capabilities

import (
	"slices"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/config"

	configv1 "github.com/openshift/api/config/v1"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/blang/semver"
)

// IsNodeTuningCapabilityEnabled returns true if the NodeTuning capability is enabled, or false if disabled.
func IsNodeTuningCapabilityEnabled(capabilities *hyperv1.Capabilities) bool {
	if capabilities == nil {
		return true
	}
	for _, disabledCap := range capabilities.Disabled {
		if disabledCap == hyperv1.NodeTuningCapability {
			return false
		}
	}
	return true
}

// IsConsoleCapabilityEnabled returns true if the Console capability is enabled, or false if disabled.
func IsConsoleCapabilityEnabled(capabilities *hyperv1.Capabilities) bool {
	if capabilities == nil {
		return true
	}
	for _, disabledCap := range capabilities.Disabled {
		if disabledCap == hyperv1.ConsoleCapability {
			return false
		}
	}
	return true
}

// IsIngressCapabilityEnabled returns true if the Ingress capability is enabled, or false if disabled.
func IsIngressCapabilityEnabled(capabilities *hyperv1.Capabilities) bool {
	if capabilities == nil {
		return true
	}
	for _, disabledCap := range capabilities.Disabled {
		if disabledCap == hyperv1.IngressCapability {
			return false
		}
	}
	return true
}

// HasDisabledCapabilities returns true if any capabilities are disabled; otherwise, it returns false.
func HasDisabledCapabilities(capabilities *hyperv1.Capabilities) bool {
	if capabilities == nil {
		return false
	}
	return len(capabilities.Disabled) > 0
}

// IsImageRegistryCapabilityEnabled returns true if the Image Registry
// capability is enabled, or false if disabled.
//
// The Image Registry capability is enabled by default.
func IsImageRegistryCapabilityEnabled(capabilities *hyperv1.Capabilities) bool {
	if capabilities == nil {
		return true
	}
	enabled := true
	for _, disabledCap := range capabilities.Disabled {
		if disabledCap == hyperv1.ImageRegistryCapability {
			enabled = false
		}
	}
	return enabled
}

// SupportsCompatibilityRequirements reports whether the release payload includes
// the CRD compatibility checker, which is enabled in the default feature set.
func SupportsCompatibilityRequirements(releaseVersion semver.Version) bool {
	return releaseVersion.Major > config.Version510.Major ||
		(releaseVersion.Major == config.Version510.Major && releaseVersion.Minor >= config.Version510.Minor)
}

// CalculateEnabledCapabilities returns the net enabled capabilities, by
// using the default set of capabilities (minus baremetal, ClusterAPI and
// MachineAPI capabilities) and the explicitly enabled and disabled
// capabilities, in alphabetical order.
//
// MachineAPI is removed from the default set because HyperShift manages
// guest cluster machines via its own CAPI-based NodePools and the guest
// CVO rejects MachineAPI without ClusterAPI (openshift/api#3145).
func CalculateEnabledCapabilities(capabilities *hyperv1.Capabilities, releaseVersion semver.Version) []configv1.ClusterVersionCapability {
	vCurrent := configv1.ClusterVersionCapabilitySets[configv1.ClusterVersionCapabilitySetCurrent]
	netCaps := sets.New[configv1.ClusterVersionCapability](vCurrent...)
	netCaps.Delete(configv1.ClusterVersionCapabilityBaremetal)
	netCaps.Delete(configv1.ClusterVersionCapabilityClusterAPI)
	netCaps.Delete(configv1.ClusterVersionCapabilityMachineAPI)
	if !SupportsCompatibilityRequirements(releaseVersion) {
		netCaps.Delete(configv1.ClusterVersionCapabilityCompatibilityRequirements)
	}

	if capabilities != nil && len(capabilities.Disabled) > 0 {
		disabledCaps := make([]configv1.ClusterVersionCapability, len(capabilities.Disabled))
		for i, dc := range capabilities.Disabled {
			disabledCaps[i] = configv1.ClusterVersionCapability(dc)
		}
		netCaps = netCaps.Delete(disabledCaps...)
	}

	if capabilities != nil && len(capabilities.Enabled) > 0 {
		for _, ec := range capabilities.Enabled {
			if !netCaps.Has(configv1.ClusterVersionCapability(ec)) {
				netCaps.Insert(configv1.ClusterVersionCapability(ec))
			}
		}
	}

	return sortedCapabilities(netCaps.UnsortedList())
}

// FilterByKnownCapabilities returns only the capabilities from desired that are
// present in knownCapabilities. When knownCapabilities is empty (e.g. on first
// reconcile before the CVO has reported status), all desired capabilities are
// returned unfiltered.
func FilterByKnownCapabilities(desired []configv1.ClusterVersionCapability, knownCapabilities []configv1.ClusterVersionCapability) []configv1.ClusterVersionCapability {
	if len(knownCapabilities) == 0 {
		return desired
	}
	known := sets.New[configv1.ClusterVersionCapability](knownCapabilities...)
	var filtered []configv1.ClusterVersionCapability
	for _, cap := range desired {
		if known.Has(cap) {
			filtered = append(filtered, cap)
		}
	}
	return filtered
}

func sortedCapabilities(caps []configv1.ClusterVersionCapability) []configv1.ClusterVersionCapability {
	slices.SortFunc(caps, func(a, b configv1.ClusterVersionCapability) int {
		return strings.Compare(string(a), string(b))
	})
	return caps
}
