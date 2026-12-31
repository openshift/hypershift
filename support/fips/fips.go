// Package fips reports host-kernel FIPS state.
package fips

import (
	"os"
	"strings"
)

const hostFIPSProcFile = "/proc/sys/crypto/fips_enabled"

// HostKernelEnabled reports whether the kernel of the node this process
// runs on has FIPS mode enabled, by reading /proc/sys/crypto/fips_enabled.
//
// This is Linux-only by construction; on other platforms the read fails
// and the function returns false.
//
// For the hypershift-operator pod, the result reflects the management
// cluster node the pod is scheduled on. It is a valid cluster-wide
// signal only when FIPS is uniform across all management cluster nodes.
func HostKernelEnabled() bool { return hostKernelEnabled(hostFIPSProcFile) }

// hostKernelEnabled is the testable core. Tests call it with a temp file path.
func hostKernelEnabled(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(data)) == "1"
}
