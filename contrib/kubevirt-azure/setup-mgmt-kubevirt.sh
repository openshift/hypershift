#!/usr/bin/env bash
#
# Install and configure OpenShift Virtualization (CNV) and the HyperShift Operator
# on any OpenShift cluster (HA, SNO, Azure, AWS, or bare metal) targeted by your
# current KUBECONFIG / oc context:
#   1. Enables wildcard routes on the default IngressController (for baseDomainPassthrough).
#   2. Ensures schedulability/labels automatically if the cluster is single-node.
#   3. Installs OpenShift Virtualization (CNV / kubevirt-hyperconverged) from redhat-operators.
#   4. Configures HyperConverged (disables common boot image imports; pins CPU model on Azure;
#      patches gp3-csi StorageProfile on AWS if present).
#   5. Waits for virt-platform-autopilot MachineConfigPool convergence (handles node reboots).
#   6. Installs the HyperShift Operator.
#
# Usage:
#   KUBECONFIG=/path/to/kubeconfig ./setup-mgmt-kubevirt.sh [--skip-cnv] [--skip-hypershift] [-h|--help]
#
set -euo pipefail

# ------------------------------------------------------------------------------
# Defaults (override via environment variables)
# ------------------------------------------------------------------------------
CNV_CHANNEL="${CNV_CHANNEL:-stable}"
CNV_SOURCE="${CNV_SOURCE:-redhat-operators}"
AZURE_CPU_MODEL="${AZURE_CPU_MODEL-Broadwell}"

# MachineConfig convergence barrier (CNV virt-platform-autopilot may trigger node reboots)
MGMT_CONVERGENCE_TIMEOUT="${MGMT_CONVERGENCE_TIMEOUT:-1800}"         # 30 minutes
MGMT_CONVERGENCE_QUIET_PERIOD="${MGMT_CONVERGENCE_QUIET_PERIOD:-60}" # 60 seconds stable
MGMT_AUTOPILOT_MC_SELECTOR="${MGMT_AUTOPILOT_MC_SELECTOR:-virt-platform-autopilot.kubevirt.io/managed=true}"

# HyperShift Operator install settings
HYPERSHIFT_BIN="${HYPERSHIFT_BIN:-}"
HYPERSHIFT_IMAGE="${HYPERSHIFT_IMAGE:-quay.io/hypershift/hypershift-operator:latest}"
# KubeVirt CAPI provider (CAPK) has no payload fallback; HO requires IMAGE_KUBEVIRT_CAPI_PROVIDER.
KUBEVIRT_CAPI_PROVIDER_IMAGE="${KUBEVIRT_CAPI_PROVIDER_IMAGE:-registry.redhat.io/multicluster-engine/cluster-api-provider-kubevirt-rhel9:v5.0}"
HYPERSHIFT_INSTALL_EXTRA_ARGS="${HYPERSHIFT_INSTALL_EXTRA_ARGS:-}"

SKIP_CNV="false"
SKIP_HYPERSHIFT="false"

# ------------------------------------------------------------------------------
# Argument parsing
# ------------------------------------------------------------------------------
usage() {
  cat <<EOF
Usage: $(basename "$0") [--skip-cnv] [--skip-hypershift] [-h|--help]

Installs OpenShift Virtualization (CNV) and the HyperShift Operator on the OpenShift
cluster targeted by KUBECONFIG / your current oc context.

Options:
  --skip-cnv         Skip OpenShift Virtualization (CNV) installation and MCP wait.
  --skip-hypershift  Skip HyperShift Operator installation (useful for external KubeVirt infra clusters).
  -h, --help         Show this help message.

Key environment variables (with current values):
  KUBECONFIG=${KUBECONFIG:-<current oc context>}
  CNV_CHANNEL=${CNV_CHANNEL}
  CNV_SOURCE=${CNV_SOURCE}
  AZURE_CPU_MODEL=${AZURE_CPU_MODEL:-<disabled>}
  HYPERSHIFT_BIN=${HYPERSHIFT_BIN:-<auto-detect>}
  HYPERSHIFT_IMAGE=${HYPERSHIFT_IMAGE}
  KUBEVIRT_CAPI_PROVIDER_IMAGE=${KUBEVIRT_CAPI_PROVIDER_IMAGE}
  HYPERSHIFT_INSTALL_EXTRA_ARGS=${HYPERSHIFT_INSTALL_EXTRA_ARGS:-<none>}
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --skip-cnv)
      SKIP_CNV="true"
      shift
      ;;
    --skip-hypershift)
      SKIP_HYPERSHIFT="true"
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "ERROR: Unknown argument: $1" >&2
      usage >&2
      exit 1
      ;;
  esac
done

log() {
  printf '[%s] %s\n' "$(date '+%H:%M:%S')" "$*"
}

die() {
  printf 'ERROR: %s\n' "$*" >&2
  exit 1
}

# ------------------------------------------------------------------------------
# 1. Preflight checks
# ------------------------------------------------------------------------------
for cmd in oc jq; do
  command -v "${cmd}" >/dev/null 2>&1 || die "Required command '${cmd}' not found in PATH."
done

oc whoami >/dev/null 2>&1 || die "Cannot connect to cluster with oc. Export KUBECONFIG or run 'oc login' first."

resolve_hypershift_bin() {
  if [[ -n "${HYPERSHIFT_BIN}" ]]; then
    [[ -x "${HYPERSHIFT_BIN}" ]] || die "HYPERSHIFT_BIN is not executable: ${HYPERSHIFT_BIN}"
    return 0
  fi

  if command -v hypershift >/dev/null 2>&1; then
    HYPERSHIFT_BIN="$(command -v hypershift)"
    return 0
  fi

  local repo_root=""
  repo_root="$(git rev-parse --show-toplevel 2>/dev/null || true)"
  for candidate in \
    "./bin/hypershift" \
    "${repo_root:+${repo_root}/bin/hypershift}"; do
    if [[ -n "${candidate}" && -x "${candidate}" ]]; then
      HYPERSHIFT_BIN="${candidate}"
      return 0
    fi
  done

  die "Could not find 'hypershift' binary in PATH or ./bin/hypershift. Build it ('make hypershift' in openshift/hypershift) or set HYPERSHIFT_BIN=/path/to/hypershift."
}

if [[ "${SKIP_HYPERSHIFT}" != "true" ]]; then
  resolve_hypershift_bin
  log "Using hypershift binary: ${HYPERSHIFT_BIN}"
fi

CLUSTER_SERVER="$(oc whoami --show-server)"
PLATFORM_TYPE="$(oc get infrastructure cluster -o jsonpath='{.status.platformStatus.type}')"
CONTROL_PLANE_TOPOLOGY="$(oc get infrastructure cluster -o jsonpath='{.status.controlPlaneTopology}')"
OCP_CURRENT_VERSION="$(oc get clusterversion version -o jsonpath='{.status.desired.version}')"
NODE_COUNT="$(oc get nodes --no-headers | wc -l | tr -d ' ')"

log "Target cluster:"
log "  API Server:    ${CLUSTER_SERVER}"
log "  OCP Version:   ${OCP_CURRENT_VERSION}"
log "  Platform:      ${PLATFORM_TYPE}"
log "  CP Topology:   ${CONTROL_PLANE_TOPOLOGY}"
log "  Nodes:         ${NODE_COUNT}"

# ------------------------------------------------------------------------------
# 2. Configure wildcard routes & single-node scheduling (if applicable)
# ------------------------------------------------------------------------------
log "Enabling wildcard routes on ingresscontroller/default..."
oc patch ingresscontroller default -n openshift-ingress-operator \
  --type=merge \
  -p '{"spec":{"routeAdmission":{"wildcardPolicy":"WildcardsAllowed"}}}'

if [[ "${NODE_COUNT}" -eq 1 ]]; then
  if [[ "${CONTROL_PLANE_TOPOLOGY}" != "External" ]]; then
    log "Single-node cluster detected: ensuring control-plane node is schedulable..."
    oc patch scheduler cluster --type=merge -p '{"spec":{"mastersSchedulable":true}}'
  fi
  SINGLE_NODE="$(oc get nodes -o jsonpath='{.items[0].metadata.name}')"
  log "Single-node cluster detected: ensuring '${SINGLE_NODE}' has control-plane role label..."
  oc label node "${SINGLE_NODE}" node-role.kubernetes.io/control-plane="" --overwrite
fi

# ------------------------------------------------------------------------------
# 3. Install OpenShift Virtualization (CNV)
# ------------------------------------------------------------------------------
OC_REQUEST_TIMEOUT="60s"

autopilot_configs_applied() {
  local pools pool configs config applied
  pools="$(oc get mcp -o name --request-timeout="${OC_REQUEST_TIMEOUT}" 2>/dev/null)" || return 1
  while read -r pool; do
    [[ -n "${pool}" ]] || continue
    pool="${pool##*/}"
    configs="$(oc get machineconfig -o name --request-timeout="${OC_REQUEST_TIMEOUT}" \
      -l "machineconfiguration.openshift.io/role=${pool},${MGMT_AUTOPILOT_MC_SELECTOR}" 2>/dev/null)" || return 1
    [[ -n "${configs}" ]] || continue
    applied="$(oc get mcp "${pool}" -o jsonpath='{.status.configuration.source[*].name}' --request-timeout="${OC_REQUEST_TIMEOUT}" 2>/dev/null)" || return 1
    while read -r config; do
      [[ -n "${config}" ]] || continue
      config="${config##*/}"
      if ! grep -qx "${config}" <<<"$(tr ' ' '\n' <<<"${applied}")"; then
        log "MachineConfigPool '${pool}' has not applied '${config}' yet..."
        return 1
      fi
    done <<<"${configs}"
  done <<<"${pools}"
}

management_nodes_settled() {
  autopilot_configs_applied &&
    oc wait mcp --all --for=condition=Updated=True --timeout=0s --request-timeout="${OC_REQUEST_TIMEOUT}" >/dev/null 2>&1 &&
    oc wait mcp --all --for=condition=Updating=False --timeout=0s --request-timeout="${OC_REQUEST_TIMEOUT}" >/dev/null 2>&1 &&
    oc wait mcp --all --for=condition=Degraded=False --timeout=0s --request-timeout="${OC_REQUEST_TIMEOUT}" >/dev/null 2>&1 &&
    oc wait node --all --for=condition=Ready --timeout=0s --request-timeout="${OC_REQUEST_TIMEOUT}" >/dev/null 2>&1
}

wait_for_management_nodes() {
  local deadline=$(( SECONDS + MGMT_CONVERGENCE_TIMEOUT ))
  local stable_since=""
  log "Waiting up to ${MGMT_CONVERGENCE_TIMEOUT}s for MachineConfigPools & nodes to settle (quiet period: ${MGMT_CONVERGENCE_QUIET_PERIOD}s)..."
  while (( SECONDS < deadline )); do
    if management_nodes_settled; then
      if [[ -z "${stable_since}" ]]; then
        stable_since="${SECONDS}"
        log "Nodes/MCPs look settled; holding for ${MGMT_CONVERGENCE_QUIET_PERIOD}s quiet period..."
      elif (( SECONDS - stable_since >= MGMT_CONVERGENCE_QUIET_PERIOD )); then
        log "Nodes stayed settled for ${MGMT_CONVERGENCE_QUIET_PERIOD}s."
        return 0
      fi
    else
      if [[ -n "${stable_since}" ]]; then
        log "MCP rollout/reboot detected; resetting stability timer..."
      fi
      stable_since=""
    fi
    sleep 15
  done
  oc get mcp -o wide --request-timeout="${OC_REQUEST_TIMEOUT}" || true
  oc get nodes -o wide --request-timeout="${OC_REQUEST_TIMEOUT}" || true
  die "Nodes did not settle within ${MGMT_CONVERGENCE_TIMEOUT}s."
}

if [[ "${SKIP_CNV}" != "true" ]]; then
  log "Installing OpenShift Virtualization (CNV) operator (source=${CNV_SOURCE}, channel=${CNV_CHANNEL})..."

  oc apply -f - <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: openshift-cnv
EOF

  oc apply -f - <<EOF
apiVersion: operators.coreos.com/v1
kind: OperatorGroup
metadata:
  name: openshift-cnv-group
  namespace: openshift-cnv
spec:
  targetNamespaces:
  - openshift-cnv
EOF

  oc apply -f - <<EOF
apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: kubevirt-hyperconverged
  namespace: openshift-cnv
spec:
  channel: ${CNV_CHANNEL}
  installPlanApproval: Automatic
  name: kubevirt-hyperconverged
  source: ${CNV_SOURCE}
  sourceNamespace: openshift-marketplace
EOF

  log "Waiting for kubevirt-hyperconverged CSV to reach Succeeded (up to 15m)..."
  CSV=""
  for i in $(seq 1 60); do
    CSV="$(oc get subscription kubevirt-hyperconverged -n openshift-cnv -o jsonpath='{.status.installedCSV}' 2>/dev/null || true)"
    if [[ -n "${CSV}" ]]; then
      PHASE="$(oc get csv "${CSV}" -n openshift-cnv -o jsonpath='{.status.phase}' 2>/dev/null || true)"
      if [[ "${PHASE}" == "Succeeded" ]]; then
        log "CNV operator CSV '${CSV}' Succeeded."
        break
      fi
      log "  (${i}/60) CSV '${CSV}' phase=${PHASE:-Pending}..."
    else
      log "  (${i}/60) Waiting for installedCSV on Subscription..."
    fi
    sleep 15
  done

  [[ -n "${CSV}" && "$(oc get csv "${CSV}" -n openshift-cnv -o jsonpath='{.status.phase}' 2>/dev/null || true)" == "Succeeded" ]] || \
    die "CNV operator CSV did not reach Succeeded. Inspect with: oc get sub,csv,installplan -n openshift-cnv"

  log "Applying HyperConverged CR..."
  if grep -qx 'hco.kubevirt.io/v1' <<<"$(oc api-versions)"; then
    HCO_API_VERSION="hco.kubevirt.io/v1"
    oc apply -f - <<EOF
apiVersion: hco.kubevirt.io/v1
kind: HyperConverged
metadata:
  name: kubevirt-hyperconverged
  namespace: openshift-cnv
spec:
  workloadSources:
    enableCommonBootImageImport: false
EOF
  else
    HCO_API_VERSION="hco.kubevirt.io/v1beta1"
    if oc explain hyperconverged.spec.enableCommonBootImageImport >/dev/null 2>&1; then
      oc apply -f - <<EOF
apiVersion: hco.kubevirt.io/v1beta1
kind: HyperConverged
metadata:
  name: kubevirt-hyperconverged
  namespace: openshift-cnv
spec:
  enableCommonBootImageImport: false
EOF
    else
      oc apply -f - <<EOF
apiVersion: hco.kubevirt.io/v1beta1
kind: HyperConverged
metadata:
  name: kubevirt-hyperconverged
  namespace: openshift-cnv
spec:
  featureGates:
    enableCommonBootImageImport: false
EOF
    fi
  fi

  log "Waiting for HyperConverged to report Available (up to 15m)..."
  oc wait hyperconverged kubevirt-hyperconverged -n openshift-cnv --for=condition=Available --timeout=15m

  if [[ "${PLATFORM_TYPE}" == "Azure" && -n "${AZURE_CPU_MODEL}" ]]; then
    log "Pinning HyperConverged defaultCPUModel='${AZURE_CPU_MODEL}' for Azure..."
    if [[ "${HCO_API_VERSION}" == "hco.kubevirt.io/v1" ]]; then
      CPU_PATCH="{\"spec\":{\"virtualization\":{\"virtualMachineOptions\":{\"defaultCPUModel\":\"${AZURE_CPU_MODEL}\"}}}}"
    else
      CPU_PATCH="{\"spec\":{\"defaultCPUModel\":\"${AZURE_CPU_MODEL}\"}}"
    fi
    CPU_PATCH_APPLIED="false"
    for attempt in 1 2 3 4 5; do
      if oc patch hco kubevirt-hyperconverged -n openshift-cnv \
        --type=merge \
        -p "${CPU_PATCH}"; then
        CPU_PATCH_APPLIED="true"
        break
      fi
      log "Retrying defaultCPUModel patch (${attempt}/5)..."
      sleep 5
    done
    if [[ "${CPU_PATCH_APPLIED}" != "true" ]]; then
      die "Failed to patch HyperConverged defaultCPUModel='${AZURE_CPU_MODEL}' after 5 attempts."
    fi
  fi

  # Wait for any MachineConfigPool rollout triggered by CNV virt-platform-autopilot
  if [[ "${CONTROL_PLANE_TOPOLOGY}" != "External" ]]; then
    wait_for_management_nodes
  fi

  # AWS gp3-csi workaround (harmless no-op on non-AWS clusters)
  if oc get storageprofile gp3-csi >/dev/null 2>&1; then
    log "Patching gp3-csi StorageProfile to advertise Block (first) and Filesystem..."
    oc patch storageprofile gp3-csi --type=merge -p \
      '{"spec":{"claimPropertySets":[{"accessModes":["ReadWriteOnce"],"volumeMode":"Block"},{"accessModes":["ReadWriteOnce"],"volumeMode":"Filesystem"}]}}'
  fi

  log "OpenShift Virtualization (CNV) is ready."
else
  log "Skipping CNV installation (--skip-cnv)."
fi

# ------------------------------------------------------------------------------
# 4. Install HyperShift Operator
# ------------------------------------------------------------------------------
if [[ "${SKIP_HYPERSHIFT}" != "true" ]]; then
  log "Installing HyperShift Operator (image=${HYPERSHIFT_IMAGE})..."
  log "  IMAGE_KUBEVIRT_CAPI_PROVIDER=${KUBEVIRT_CAPI_PROVIDER_IMAGE}"
  # shellcheck disable=SC2086
  "${HYPERSHIFT_BIN}" install \
    --hypershift-image="${HYPERSHIFT_IMAGE}" \
    --enable-validating-webhook=true \
    --additional-operator-env-vars="IMAGE_KUBEVIRT_CAPI_PROVIDER=${KUBEVIRT_CAPI_PROVIDER_IMAGE}" \
    --wait-until-crds-established \
    --wait-until-available \
    ${HYPERSHIFT_INSTALL_EXTRA_ARGS}

  log "HyperShift Operator pods:"
  oc get pods -n hypershift
else
  log "Skipping HyperShift Operator installation (--skip-hypershift)."
fi

cat <<EOF

================================================================================
Cluster setup complete!
================================================================================
  API Server: ${CLUSTER_SERVER}
  CNV:        $(oc get hco kubevirt-hyperconverged -n openshift-cnv -o jsonpath='{.status.versions[?(@.name=="operator")].version}' 2>/dev/null || echo "skipped/not installed")
  HyperShift: $(oc get deployment operator -n hypershift -o jsonpath='{.spec.template.spec.containers[0].image}' 2>/dev/null || echo "skipped/not installed")

Next step: create a KubeVirt HostedCluster:
  $(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/create-kubevirt-hc.sh
================================================================================
EOF
