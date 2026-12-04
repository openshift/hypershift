package crdcompatibility

// hostedCheckerPayloadAnnotation identifies a Pod template that cannot apply
// the legacy checker resources. It is not a handoff-completion marker.
const hostedCheckerPayloadAnnotation = "hypershift.openshift.io/filtered-crd-compatibility-checker-payload"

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
