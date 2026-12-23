package hostedcluster

import (
	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

// DefaultInitialPrivateZoneID copies PrivateZoneID to InitialPrivateZoneID
// for existing clusters that predate the new field, so the original zone
// is recorded before PrivateZoneID can diverge from the actual zone.
func DefaultInitialPrivateZoneID(hc *hyperv1.HostedCluster) {
	if len(hc.Spec.DNS.InitialPrivateZoneID) == 0 && len(hc.Spec.DNS.PrivateZoneID) > 0 {
		hc.Spec.DNS.InitialPrivateZoneID = hc.Spec.DNS.PrivateZoneID
	}
}
