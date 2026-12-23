package v1beta1

// RecordedPrivateZoneID returns the private hosted zone recorded for this cluster.
// InitialPrivateZoneID is preferred. PrivateZoneID is the fallback for clusters
// created before InitialPrivateZoneID existed.
func (d DNSSpec) RecordedPrivateZoneID() string {
	if len(d.InitialPrivateZoneID) > 0 {
		return d.InitialPrivateZoneID
	}
	return d.PrivateZoneID
}
