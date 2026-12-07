#!/usr/bin/env bash
#
# End-to-end teardown: destroys the KubeVirt HostedCluster (if reachable) and
# then destroys the Azure SNO management cluster.
#
# Note: Leaves the reusable Service Principal intact so future runs can reuse it.
#
# Usage:
#   ./destroy-all.sh [CLUSTER_NAME] [HC_NAME] [--force] [-h|--help]
#
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

RAW_USER="${USER:-$(whoami)}"
USER_PREFIX="$(printf '%s' "${RAW_USER}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"

CLUSTER_NAME="${CLUSTER_NAME:-${USER_PREFIX}-kv-sno}"
HC_NAME="${HC_NAME:-${USER_PREFIX}-kv-hc}"
HC_NAMESPACE="${HC_NAMESPACE:-clusters}"
INSTALL_BASE_DIR="${INSTALL_BASE_DIR:-${HOME}/.local/share/azure-sno-clusters}"
FORCE_FLAG=""

usage() {
  cat <<EOF
Usage: $(basename "$0") [CLUSTER_NAME] [HC_NAME] [--force] [-h|--help]

Destroys the KubeVirt HostedCluster (default: ${HC_NAMESPACE}/${HC_NAME}) and
then destroys the Azure SNO management cluster (default: ${CLUSTER_NAME}).

Options:
  --force    Pass --force to destroy-kubevirt-hc.sh and continue destroying
             Azure SNO even if the management cluster cannot be reached or
             other HostedClusters still exist on it.
  -h, --help Show this help message.
EOF
}

POSITIONAL=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    --force)
      FORCE_FLAG="--force"
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    --)
      shift
      while [[ $# -gt 0 ]]; do
        POSITIONAL+=("$1")
        shift
      done
      ;;
    -*)
      echo "ERROR: Unknown option: $1" >&2
      usage >&2
      exit 1
      ;;
    *)
      POSITIONAL+=("$1")
      shift
      ;;
  esac
done

if [[ ${#POSITIONAL[@]} -gt 2 ]]; then
  echo "ERROR: Unexpected extra arguments: ${POSITIONAL[*]:2}" >&2
  usage >&2
  exit 1
fi
if [[ ${#POSITIONAL[@]} -ge 1 ]]; then
  CLUSTER_NAME="${POSITIONAL[0]}"
fi
if [[ ${#POSITIONAL[@]} -ge 2 ]]; then
  HC_NAME="${POSITIONAL[1]}"
fi

INSTALL_DIR="${INSTALL_DIR:-${INSTALL_BASE_DIR}/${CLUSTER_NAME}}"
SNO_KUBECONFIG="${INSTALL_DIR}/auth/kubeconfig"

log() {
  printf '[%s] %s\n' "$(date '+%H:%M:%S')" "$*"
}

die() {
  printf 'ERROR: %s\n' "$*" >&2
  exit 1
}

# ------------------------------------------------------------------------------
# Step 1: Destroy KubeVirt HostedCluster on the selected SNO management cluster
# ------------------------------------------------------------------------------
if [[ -f "${SNO_KUBECONFIG}" ]]; then
  export KUBECONFIG="${SNO_KUBECONFIG}"
  if oc whoami >/dev/null 2>&1; then
    if oc get hostedcluster "${HC_NAME}" -n "${HC_NAMESPACE}" >/dev/null 2>&1; then
      log "=== Step 1/2: Destroying KubeVirt HostedCluster (${HC_NAMESPACE}/${HC_NAME}) ==="
      # shellcheck disable=SC2086
      "${SCRIPT_DIR}/destroy-kubevirt-hc.sh" "${HC_NAME}" ${FORCE_FLAG}
    else
      HC_CHECK_ERR="$(oc get hostedcluster "${HC_NAME}" -n "${HC_NAMESPACE}" 2>&1 || true)"
      if [[ "${HC_CHECK_ERR}" == *"NotFound"* || "${HC_CHECK_ERR}" == *"not found"* || "${HC_CHECK_ERR}" == *"doesn't have a resource type"* ]]; then
        log "=== Step 1/2: HostedCluster '${HC_NAMESPACE}/${HC_NAME}' not found; skipping. ==="
      elif [[ -n "${FORCE_FLAG}" ]]; then
        log "=== Step 1/2: Could not verify HostedCluster (${HC_CHECK_ERR}); continuing due to --force. ==="
      else
        die "Could not verify HostedCluster '${HC_NAMESPACE}/${HC_NAME}' using ${SNO_KUBECONFIG}: ${HC_CHECK_ERR}. Pass --force to destroy Azure SNO anyway."
      fi
    fi

    # Verify no other HostedClusters remain on this management cluster before destroying SNO
    REMAINING_HCS=""
    if REMAINING_HCS="$(oc get hostedclusters -A -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}{"\n"}{end}' 2>&1)"; then
      REMAINING_HCS="$(printf '%s\n' "${REMAINING_HCS}" | sed '/^$/d')"
      if [[ -n "${REMAINING_HCS}" ]]; then
        REMAINING_LIST="$(printf '%s' "${REMAINING_HCS}" | tr '\n' ' ' | sed 's/ $//')"
        if [[ -n "${FORCE_FLAG}" ]]; then
          log "=== Step 1/2: Other HostedClusters remain (${REMAINING_LIST}); continuing due to --force. ==="
        else
          die "Other HostedClusters still exist on '${CLUSTER_NAME}': ${REMAINING_LIST}. Destroy them first or pass --force to destroy Azure SNO anyway."
        fi
      fi
    elif [[ "${REMAINING_HCS}" != *"doesn't have a resource type"* ]]; then
      if [[ -n "${FORCE_FLAG}" ]]; then
        log "=== Step 1/2: Could not list remaining HostedClusters (${REMAINING_HCS}); continuing due to --force. ==="
      else
        die "Could not verify whether other HostedClusters remain on '${CLUSTER_NAME}': ${REMAINING_HCS}. Pass --force to destroy Azure SNO anyway."
      fi
    fi
  elif [[ -n "${FORCE_FLAG}" ]]; then
    log "=== Step 1/2: Management cluster (${SNO_KUBECONFIG}) is not reachable; continuing due to --force. ==="
  else
    die "Management cluster (${SNO_KUBECONFIG}) is not reachable; cannot verify HostedCluster teardown. Pass --force to destroy Azure SNO anyway."
  fi
elif [[ -n "${FORCE_FLAG}" ]]; then
  log "=== Step 1/2: No SNO kubeconfig at ${SNO_KUBECONFIG}; continuing due to --force. ==="
else
  die "SNO kubeconfig not found at ${SNO_KUBECONFIG}; cannot verify HostedCluster teardown. Pass --force to destroy Azure SNO anyway."
fi

# ------------------------------------------------------------------------------
# Step 2: Destroy Azure SNO cluster
# ------------------------------------------------------------------------------
log "=== Step 2/2: Destroying Azure SNO cluster (${CLUSTER_NAME}) ==="
INSTALL_DIR="${INSTALL_DIR}" "${SCRIPT_DIR}/destroy-azure-sno.sh" "${CLUSTER_NAME}"
