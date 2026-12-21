package cvowithchecker

import (
	_ "embed"
	"strings"

	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/cvo"
)

// These filenames are from cluster-capi-operator. Do not use a prefix glob:
// openshift/api ships the CompatibilityRequirement CRD under the same prefix.
// Only the shared events ClusterRole in the mixed roles file stays in CVO.
//
//go:embed payload_filter.sh
var payloadFilterScript string

// Keep the rendered script byte-for-byte compatible with existing revisions.
var checkerPayloadFilter = cvo.PayloadFilter(strings.TrimSuffix(payloadFilterScript, "\n"))
