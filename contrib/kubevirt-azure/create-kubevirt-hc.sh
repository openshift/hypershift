#!/usr/bin/env bash
#
# Create a KubeVirt HostedCluster on any OpenShift management cluster that has
# OpenShift Virtualization (CNV) and the HyperShift Operator installed (targeted
# by your current KUBECONFIG / oc context).
#
# Uses baseDomainPassthrough by default (zero extra DNS/LoadBalancer setup) and
# non-overlapping pod/service CIDRs.
#
# Usage:
#   KUBECONFIG=/path/to/kubeconfig ./create-kubevirt-hc.sh [--no-wait] [--render] [-h|--help]
#
set -euo pipefail

# ------------------------------------------------------------------------------
# Defaults (override via environment variables)
# ------------------------------------------------------------------------------
RAW_USER="${USER:-$(whoami)}"
USER_PREFIX="$(printf '%s' "${RAW_USER}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"

# HostedCluster settings
HC_NAME="${HC_NAME:-${USER_PREFIX}-kv-hc}"
HC_NAMESPACE="${HC_NAMESPACE:-clusters}"
RELEASE_IMAGE="${RELEASE_IMAGE:-}" # Auto-detected from management cluster's OCP release image if unset
HC_BASE_DOMAIN="${HC_BASE_DOMAIN:-}" # Leave empty for zero-config baseDomainPassthrough via mgmt wildcard routes

# Guest VM sizing
NODE_POOL_REPLICAS="${NODE_POOL_REPLICAS:-2}"
VM_CORES="${VM_CORES:-2}"
VM_MEMORY="${VM_MEMORY:-8Gi}"
ROOT_VOLUME_SIZE="${ROOT_VOLUME_SIZE:-64}" # GiB
ROOT_VOLUME_STORAGE_CLASS="${ROOT_VOLUME_STORAGE_CLASS:-}"
ROOT_VOLUME_VOLUME_MODE="${ROOT_VOLUME_VOLUME_MODE:-}" # Optional: Block or Filesystem

# Guest CSI storage mapping (auto-detects default SC on mgmt cluster; set to "default" to use HyperShift's built-in default mapping)
INFRA_STORAGE_CLASS="${INFRA_STORAGE_CLASS:-}"

# Availability policies
CONTROL_PLANE_AVAILABILITY="${CONTROL_PLANE_AVAILABILITY:-SingleReplica}"
INFRA_AVAILABILITY="${INFRA_AVAILABILITY:-SingleReplica}"

# Non-overlapping guest CIDRs (standard OCP mgmt defaults are 10.128.0.0/14 and 172.30.0.0/16)
HC_CLUSTER_CIDR="${HC_CLUSTER_CIDR:-10.132.0.0/14}"
HC_SERVICE_CIDR="${HC_SERVICE_CIDR:-172.31.0.0/16}"

# Capture management kubeconfig for printed follow-up commands
MGMT_KUBECONFIG="${KUBECONFIG:-}"

# Tooling & credentials
HYPERSHIFT_BIN="${HYPERSHIFT_BIN:-}"
PULL_SECRET_FILE="${PULL_SECRET_FILE:-}"
WAIT_TIMEOUT="${WAIT_TIMEOUT:-45m}"
WAIT_POLL_INTERVAL="${WAIT_POLL_INTERVAL:-10}"
HC_KUBECONFIG_OUT="${HC_KUBECONFIG_OUT:-${HOME}/.kube/${HC_NAME}-kubeconfig}"
HYPERSHIFT_CREATE_EXTRA_ARGS="${HYPERSHIFT_CREATE_EXTRA_ARGS:-}"

WAIT_FOR_READY="true"
RENDER_ONLY="false"

# ------------------------------------------------------------------------------
# Argument parsing
# ------------------------------------------------------------------------------
usage() {
  cat <<EOF
Usage: $(basename "$0") [--no-wait] [--render] [-h|--help]

Creates a KubeVirt HostedCluster on the management cluster targeted by KUBECONFIG / oc.

Options:
  --no-wait    Submit the HostedCluster and return immediately without waiting
               for version rollout or worker node readiness.
  --render     Render HostedCluster/NodePool YAML to stdout without applying.
  -h, --help   Show this help message.

Key environment variables (with current values):
  KUBECONFIG=${KUBECONFIG:-<current oc context>}
  HC_NAME=${HC_NAME}
  HC_NAMESPACE=${HC_NAMESPACE}
  RELEASE_IMAGE=${RELEASE_IMAGE:-<auto from management cluster>}
  HC_BASE_DOMAIN=${HC_BASE_DOMAIN:-<empty -> baseDomainPassthrough>}
  NODE_POOL_REPLICAS=${NODE_POOL_REPLICAS}
  VM_CORES=${VM_CORES}
  VM_MEMORY=${VM_MEMORY}
  ROOT_VOLUME_SIZE=${ROOT_VOLUME_SIZE}Gi
  INFRA_STORAGE_CLASS=${INFRA_STORAGE_CLASS:-<auto default SC>}
  HC_CLUSTER_CIDR=${HC_CLUSTER_CIDR}
  HC_SERVICE_CIDR=${HC_SERVICE_CIDR}
  WAIT_TIMEOUT=${WAIT_TIMEOUT}
  HC_KUBECONFIG_OUT=${HC_KUBECONFIG_OUT}
  HYPERSHIFT_BIN=${HYPERSHIFT_BIN:-<auto-detect>}
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --no-wait)
      WAIT_FOR_READY="false"
      shift
      ;;
    --render)
      RENDER_ONLY="true"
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
  printf '[%s] %s\n' "$(date '+%H:%M:%S')" "$*" >&2
}

die() {
  printf 'ERROR: %s\n' "$*" >&2
  exit 1
}

parse_duration_seconds() {
  local input="$1"
  local rest="${input}"
  local total=0
  local matched="false"
  local val unit
  while [[ -n "${rest}" ]]; do
    if [[ "${rest}" =~ ^([0-9]+)(h|m|s)(.*)$ ]]; then
      val="${BASH_REMATCH[1]}"
      unit="${BASH_REMATCH[2]}"
      rest="${BASH_REMATCH[3]}"
      matched="true"
      case "${unit}" in
        h) total=$(( total + 10#${val} * 3600 )) ;;
        m) total=$(( total + 10#${val} * 60 )) ;;
        s) total=$(( total + 10#${val} )) ;;
      esac
    else
      die "Invalid WAIT_TIMEOUT '${input}'. Expected Go duration format using h, m, or s (for example: 45m, 1h30m, 300s)."
    fi
  done
  [[ "${matched}" == "true" && "${total}" -gt 0 ]] || \
    die "Invalid WAIT_TIMEOUT '${input}'. Expected a positive duration using h, m, or s (for example: 45m, 1h30m, 300s)."
  printf '%s\n' "${total}"
}

[[ "${NODE_POOL_REPLICAS}" =~ ^(0|[1-9][0-9]*)$ ]] || \
  die "Invalid NODE_POOL_REPLICAS '${NODE_POOL_REPLICAS}'. Expected a non-negative integer."
[[ "${WAIT_POLL_INTERVAL}" =~ ^[1-9][0-9]*$ ]] || \
  die "Invalid WAIT_POLL_INTERVAL '${WAIT_POLL_INTERVAL}'. Expected a positive integer (seconds)."

WAIT_TIMEOUT_SECONDS=""
if [[ "${RENDER_ONLY}" != "true" && "${WAIT_FOR_READY}" == "true" && "${NODE_POOL_REPLICAS}" -gt 0 ]]; then
  WAIT_TIMEOUT_SECONDS="$(parse_duration_seconds "${WAIT_TIMEOUT}")"
fi

# ------------------------------------------------------------------------------
# 1. Preflight checks
# ------------------------------------------------------------------------------
for cmd in oc jq; do
  command -v "${cmd}" >/dev/null 2>&1 || die "Required command '${cmd}' not found in PATH."
done

oc whoami >/dev/null 2>&1 || die "Cannot connect to management cluster with oc. Export KUBECONFIG or run 'oc login' first."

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

resolve_hypershift_bin
log "Using management cluster: $(oc whoami --show-server)"
log "Using hypershift binary:  ${HYPERSHIFT_BIN}"

# Verify management prerequisites
oc get hco kubevirt-hyperconverged -n openshift-cnv >/dev/null 2>&1 || \
  die "OpenShift Virtualization (HyperConverged) not found in openshift-cnv. Run setup-mgmt-kubevirt.sh first."
oc get deployment operator -n hypershift >/dev/null 2>&1 || \
  die "HyperShift operator not found in hypershift namespace. Run setup-mgmt-kubevirt.sh first."

# Resolve pull secret (local file or extracted from management cluster)
TEMP_PULL_SECRET=""
TEMP_KUBECONFIG=""
cleanup() {
  if [[ -n "${TEMP_PULL_SECRET}" && -f "${TEMP_PULL_SECRET}" ]]; then
    rm -f "${TEMP_PULL_SECRET}"
  fi
  if [[ -n "${TEMP_KUBECONFIG}" && -f "${TEMP_KUBECONFIG}" ]]; then
    rm -f "${TEMP_KUBECONFIG}"
  fi
}
trap cleanup EXIT

if [[ -z "${PULL_SECRET_FILE}" ]]; then
  for candidate in \
    "${HOME}/.openshift/pull-secret.json" \
    "${HOME}/pull-secret.json"; do
    if [[ -f "${candidate}" ]]; then
      PULL_SECRET_FILE="${candidate}"
      break
    fi
  done
fi

if [[ -z "${PULL_SECRET_FILE}" ]]; then
  TEMP_PULL_SECRET="$(mktemp)"
  chmod 600 "${TEMP_PULL_SECRET}"
  log "No local pull secret found; extracting pull-secret from management cluster (openshift-config/pull-secret)..."
  oc get secret pull-secret -n openshift-config -o jsonpath='{.data.\.dockerconfigjson}' | base64 --decode > "${TEMP_PULL_SECRET}"
  PULL_SECRET_FILE="${TEMP_PULL_SECRET}"
fi
[[ -f "${PULL_SECRET_FILE}" ]] || die "PULL_SECRET_FILE not found: ${PULL_SECRET_FILE}"
jq -e . "${PULL_SECRET_FILE}" >/dev/null || die "PULL_SECRET_FILE (${PULL_SECRET_FILE}) is not valid JSON."

# Resolve release image (default to management cluster's OCP release)
if [[ -z "${RELEASE_IMAGE}" ]]; then
  RELEASE_IMAGE="$(oc get clusterversion version -o jsonpath='{.status.desired.image}' 2>/dev/null || true)"
  [[ -n "${RELEASE_IMAGE}" ]] || die "Could not detect management cluster release image. Set RELEASE_IMAGE explicitly."
  log "Auto-detected RELEASE_IMAGE from management cluster: ${RELEASE_IMAGE}"
fi

# Auto-detect default StorageClass for KubeVirt CSI mapping unless set to "default"
if [[ -z "${INFRA_STORAGE_CLASS}" ]]; then
  INFRA_STORAGE_CLASS="$(oc get sc -o jsonpath='{.items[?(@.metadata.annotations.storageclass\.kubernetes\.io/is-default-class=="true")].metadata.name}' 2>/dev/null | awk '{print $1}')"
fi

# ------------------------------------------------------------------------------
# 2. Build and execute hypershift create cluster kubevirt
# ------------------------------------------------------------------------------
CMD=(
  "${HYPERSHIFT_BIN}" create cluster kubevirt
  --name "${HC_NAME}"
  --namespace "${HC_NAMESPACE}"
  --release-image "${RELEASE_IMAGE}"
  --pull-secret "${PULL_SECRET_FILE}"
  --node-pool-replicas "${NODE_POOL_REPLICAS}"
  --cores "${VM_CORES}"
  --memory "${VM_MEMORY}"
  --root-volume-size "${ROOT_VOLUME_SIZE}"
  --control-plane-availability-policy "${CONTROL_PLANE_AVAILABILITY}"
  --infra-availability-policy "${INFRA_AVAILABILITY}"
  --cluster-cidr "${HC_CLUSTER_CIDR}"
  --service-cidr "${HC_SERVICE_CIDR}"
  --generate-ssh
)

if [[ -n "${HC_BASE_DOMAIN}" ]]; then
  CMD+=(--base-domain "${HC_BASE_DOMAIN}")
fi

if [[ -n "${ROOT_VOLUME_STORAGE_CLASS}" ]]; then
  CMD+=(--root-volume-storage-class "${ROOT_VOLUME_STORAGE_CLASS}")
fi

if [[ -n "${ROOT_VOLUME_VOLUME_MODE}" ]]; then
  CMD+=(--root-volume-volume-mode "${ROOT_VOLUME_VOLUME_MODE}")
fi

if [[ -n "${INFRA_STORAGE_CLASS}" && "${INFRA_STORAGE_CLASS}" != "default" ]]; then
  CMD+=(--infra-storage-class-mapping "${INFRA_STORAGE_CLASS}/${INFRA_STORAGE_CLASS}")
fi

if [[ "${RENDER_ONLY}" == "true" ]]; then
  CMD+=(--render)
elif [[ "${WAIT_FOR_READY}" == "true" && "${NODE_POOL_REPLICAS}" -gt 0 ]]; then
  CMD+=(--wait --timeout "${WAIT_TIMEOUT}")
fi

if [[ -n "${HYPERSHIFT_CREATE_EXTRA_ARGS}" ]]; then
  # shellcheck disable=SC2206
  EXTRA_ARRAY=(${HYPERSHIFT_CREATE_EXTRA_ARGS})
  CMD+=("${EXTRA_ARRAY[@]}")
fi

log "Summary:"
log "  HostedCluster:  ${HC_NAMESPACE}/${HC_NAME}"
log "  Release image:  ${RELEASE_IMAGE}"
log "  Workers:        ${NODE_POOL_REPLICAS} x (${VM_CORES} vCPU, ${VM_MEMORY} RAM, ${ROOT_VOLUME_SIZE}Gi disk)"
log "  CIDRs:          cluster=${HC_CLUSTER_CIDR}, service=${HC_SERVICE_CIDR}"
log "  Ingress mode:   ${HC_BASE_DOMAIN:-baseDomainPassthrough (mgmt wildcard routes)}"
log "  CSI mapping:    ${INFRA_STORAGE_CLASS:-default}"

if [[ "${RENDER_ONLY}" == "true" ]]; then
  "${CMD[@]}"
  exit 0
fi

log "Creating KubeVirt HostedCluster..."
START_TS="$(date +%s)"
"${CMD[@]}"

if [[ "${WAIT_FOR_READY}" != "true" || "${NODE_POOL_REPLICAS}" -eq 0 ]]; then
  log "HostedCluster '${HC_NAMESPACE}/${HC_NAME}' submitted (not waiting)."
  log "Watch status: oc get hc,np -n ${HC_NAMESPACE} && oc get vmi -n ${HC_NAMESPACE}-${HC_NAME}"
  log "Export kubeconfig once ready: (umask 077 && KC=\"${HC_KUBECONFIG_OUT}\" && KC_DIR=\"\$(dirname \"\${KC}\")\" && mkdir -p \"\${KC_DIR}\" && TMP=\"\$(mktemp \"\${KC_DIR}/.kubeconfig.XXXXXX\")\" && if \"${HYPERSHIFT_BIN}\" create kubeconfig --namespace \"${HC_NAMESPACE}\" --name \"${HC_NAME}\" > \"\${TMP}\"; then mv -f \"\${TMP}\" \"\${KC}\"; else rm -f \"\${TMP}\"; exit 1; fi)"
  exit 0
fi

log "HostedCluster '${HC_NAMESPACE}/${HC_NAME}' version rollout completed; exporting guest kubeconfig..."

# Export guest kubeconfig atomically with 0600 permissions before writing credentials
KC_DIR="$(dirname "${HC_KUBECONFIG_OUT}")"
mkdir -p "${KC_DIR}"
TEMP_KUBECONFIG="$(mktemp "${KC_DIR}/.kubeconfig.XXXXXX")"
chmod 600 "${TEMP_KUBECONFIG}"
"${HYPERSHIFT_BIN}" create kubeconfig --namespace "${HC_NAMESPACE}" --name "${HC_NAME}" > "${TEMP_KUBECONFIG}"
mv -f "${TEMP_KUBECONFIG}" "${HC_KUBECONFIG_OUT}"
TEMP_KUBECONFIG=""

DEADLINE_TS=$(( START_TS + WAIT_TIMEOUT_SECONDS ))
log "Waiting for ${NODE_POOL_REPLICAS} worker node(s) to report Ready (timeout budget: ${WAIT_TIMEOUT})..."
READY_NODES=0
while true; do
  if NODES_JSON="$(KUBECONFIG="${HC_KUBECONFIG_OUT}" oc get nodes -o json 2>/dev/null)"; then
    READY_NODES="$(printf '%s' "${NODES_JSON}" | jq '[.items[] | select(any(.status.conditions[]?; .type == "Ready" and .status == "True"))] | length' 2>/dev/null || echo 0)"
    [[ "${READY_NODES}" =~ ^[0-9]+$ ]] || READY_NODES=0
  else
    READY_NODES=0
  fi

  if [[ "${READY_NODES}" -ge "${NODE_POOL_REPLICAS}" ]]; then
    break
  fi

  NOW_TS="$(date +%s)"
  if [[ "${NOW_TS}" -ge "${DEADLINE_TS}" ]]; then
    log "Current guest cluster nodes:"
    KUBECONFIG="${HC_KUBECONFIG_OUT}" oc get nodes -o wide || true
    die "Timed out after ${WAIT_TIMEOUT} waiting for ${NODE_POOL_REPLICAS} Ready worker node(s) in '${HC_NAMESPACE}/${HC_NAME}' (${READY_NODES}/${NODE_POOL_REPLICAS} Ready)."
  fi

  REMAINING_SEC=$(( DEADLINE_TS - NOW_TS ))
  SLEEP_SEC="${WAIT_POLL_INTERVAL}"
  if [[ "${REMAINING_SEC}" -lt "${SLEEP_SEC}" ]]; then
    SLEEP_SEC="${REMAINING_SEC}"
  fi
  log "Waiting for worker nodes to be Ready (${READY_NODES}/${NODE_POOL_REPLICAS} Ready, ${REMAINING_SEC}s remaining)..."
  sleep "${SLEEP_SEC}"
done

END_TS="$(date +%s)"
ELAPSED_MIN=$(( (END_TS - START_TS) / 60 ))
log "HostedCluster '${HC_NAMESPACE}/${HC_NAME}' is ready (${READY_NODES}/${NODE_POOL_REPLICAS} worker node(s) Ready) in ${ELAPSED_MIN} minutes!"

log "Guest cluster nodes:"
KUBECONFIG="${HC_KUBECONFIG_OUT}" oc get nodes -o wide || true

CONSOLE_URL="$(KUBECONFIG="${HC_KUBECONFIG_OUT}" oc get route console -n openshift-console -o jsonpath='https://{.spec.host}' 2>/dev/null || true)"
KUBEADMIN_SECRET="$(oc get hc "${HC_NAME}" -n "${HC_NAMESPACE}" -o jsonpath='{.status.kubeadminPassword.name}' 2>/dev/null || true)"
MGMT_OC_PREFIX=""
if [[ -n "${MGMT_KUBECONFIG}" ]]; then
  MGMT_OC_PREFIX="KUBECONFIG=\"${MGMT_KUBECONFIG}\" "
fi

cat <<EOF

================================================================================
KubeVirt HostedCluster is ready!
================================================================================
  Guest KUBECONFIG:   export KUBECONFIG="${HC_KUBECONFIG_OUT}"
  Console URL:        ${CONSOLE_URL:-<pending>}

Management-cluster commands (run against the management cluster context):
  Kubeadmin password: ${MGMT_OC_PREFIX}oc get secret ${KUBEADMIN_SECRET:-${HC_NAME}-kubeadmin-password} -n ${HC_NAMESPACE} -o jsonpath='{.data.password}' | base64 -d; echo
  ${MGMT_OC_PREFIX}oc get hc,np -n ${HC_NAMESPACE}
  ${MGMT_OC_PREFIX}oc get vm,vmi,pods -n ${HC_NAMESPACE}-${HC_NAME}

To destroy this HostedCluster:
  ${MGMT_OC_PREFIX}HC_NAMESPACE="${HC_NAMESPACE}" $(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/destroy-kubevirt-hc.sh "${HC_NAME}"
================================================================================
EOF
