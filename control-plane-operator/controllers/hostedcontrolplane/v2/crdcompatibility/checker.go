package crdcompatibility

import (
	"strings"

	"github.com/openshift/hypershift/support/podspec"

	corev1 "k8s.io/api/core/v1"
)

// hasCheckerPayloadFilter identifies filtered revisions by the script they run,
// not by a separate marker. An older filter must be recognized here explicitly
// if future versions can safely use it during the handoff.
func hasCheckerPayloadFilter(spec *corev1.PodSpec) bool {
	prepare := podspec.FindContainer("prepare-payload", spec.InitContainers)
	return prepare != nil && len(prepare.Args) == 2 && prepare.Args[0] == "-c" &&
		strings.HasPrefix(prepare.Args[1], "set -e\n") &&
		strings.HasSuffix(prepare.Args[1], "\n"+checkerPayloadFilter)
}

// These filenames are from cluster-capi-operator. Do not use a prefix glob:
// openshift/api ships the CompatibilityRequirement CRD under the same prefix.
// Only the shared events ClusterRole in the mixed roles file stays in CVO.
const checkerPayloadFilter = `for dir in /var/payload/manifests /var/payload/release-manifests; do
    rm -f "$dir"/0000_20_crd-compatibility-checker_{01_service_account,03_rbac_bindings,04_metrics-service,05_webhook-service,06_allow-egress-operators,07_allow-ingress-to-webhook}.yaml \
          "$dir"/0000_21_crd-compatibility-checker-operator_{00_service-account,01_rbac-roles,02_rbac-bindings,03_metrics-service,04_deployment}.yaml
    roles="$dir/0000_20_crd-compatibility-checker_02_rbac_roles.yaml"
    if [[ -f "$roles" ]]; then
        awk '
            function flush() {
                if (clusterRole && sharedName) { printf "%s", doc; found++ }
                doc = ""; clusterRole = 0; sharedName = 0
            }
            /^---[[:space:]]*$/ { flush(); next }
            /^kind: ClusterRole$/ { clusterRole = 1 }
            /^  name: system:openshift:compatibility-requirements-events$/ { sharedName = 1 }
            { doc = doc $0 "\n" }
            END { flush(); if (found != 1) exit 1 }
        ' "$roles" > "$roles.tmp"
        mv "$roles.tmp" "$roles"
    fi
done`
