#!/usr/bin/env bash
#
# End-to-end orchestrator: provisions an Azure SNO cluster, installs OpenShift
# Virtualization (CNV) + HyperShift Operator, and creates a KubeVirt HostedCluster
# in one command.
#
# Calls the modular scripts in this directory in sequence:
#   1. create-azure-sno.sh
#   2. setup-mgmt-kubevirt.sh
#   3. create-kubevirt-hc.sh
#
# Usage:
#   ./create-all.sh [--dry-run] [--clean] [--skip-sno] [--skip-setup] [--no-wait] [-h|--help]
#
# All environment variables supported by the individual scripts are forwarded.
#
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

RAW_USER="${USER:-$(whoami)}"
USER_PREFIX="$(printf '%s' "${RAW_USER}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"

CLUSTER_NAME="${CLUSTER_NAME:-${USER_PREFIX}-kv-sno}"
INSTALL_BASE_DIR="${INSTALL_BASE_DIR:-${HOME}/.local/share/azure-sno-clusters}"
INSTALL_DIR="${INSTALL_DIR:-${INSTALL_BASE_DIR}/${CLUSTER_NAME}}"
HC_NAME="${HC_NAME:-${USER_PREFIX}-kv-hc}"
HC_NAMESPACE="${HC_NAMESPACE:-clusters}"
HC_KUBECONFIG_OUT="${HC_KUBECONFIG_OUT:-${HOME}/.kube/${HC_NAME}-kubeconfig}"
HYPERSHIFT_BIN="${HYPERSHIFT_BIN:-}"

DRY_RUN="false"
CLEAN_EXISTING="false"
SKIP_SNO="false"
SKIP_SETUP="false"
NO_WAIT="false"

usage() {
  cat <<EOF
Usage: $(basename "$0") [--dry-run] [--clean] [--skip-sno] [--skip-setup] [--no-wait] [-h|--help]

Runs the full Azure SNO -> CNV + HyperShift -> KubeVirt HostedCluster workflow end-to-end.

Options:
  --dry-run     Run upfront preflight checks and 'create-azure-sno.sh --dry-run' without creating resources.
  --clean       Pass --clean to create-azure-sno.sh (destroys existing/stale SNO state first).
  --skip-sno    Skip Step 1 (reuse existing SNO kubeconfig at INSTALL_DIR/auth/kubeconfig or KUBECONFIG).
  --skip-setup  Skip Step 2 (assume CNV and HyperShift Operator are already installed).
  --no-wait     Pass --no-wait to create-kubevirt-hc.sh.
  -h, --help    Show this help message.

Key environment variables (with current values):
  CLUSTER_NAME=${CLUSTER_NAME}
  INSTALL_DIR=${INSTALL_DIR}
  HC_NAME=${HC_NAME}
  HC_NAMESPACE=${HC_NAMESPACE}
  HC_KUBECONFIG_OUT=${HC_KUBECONFIG_OUT}
  HYPERSHIFT_BIN=${HYPERSHIFT_BIN:-<auto-detect>}

All other environment variables from create-azure-sno.sh, setup-mgmt-kubevirt.sh,
and create-kubevirt-hc.sh are inherited automatically.
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --dry-run)
      DRY_RUN="true"
      shift
      ;;
    --clean)
      CLEAN_EXISTING="true"
      shift
      ;;
    --skip-sno)
      SKIP_SNO="true"
      shift
      ;;
    --skip-setup)
      SKIP_SETUP="true"
      shift
      ;;
    --no-wait)
      NO_WAIT="true"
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
# Upfront preflight checks (fail fast before spending ~45m provisioning SNO)
# ------------------------------------------------------------------------------
for cmd in oc jq; do
  command -v "${cmd}" >/dev/null 2>&1 || die "Required command '${cmd}' not found in PATH."
done

if [[ -z "${HYPERSHIFT_BIN}" ]]; then
  if command -v hypershift >/dev/null 2>&1; then
    HYPERSHIFT_BIN="$(command -v hypershift)"
  else
    REPO_ROOT="$(git rev-parse --show-toplevel 2>/dev/null || true)"
    for candidate in "./bin/hypershift" "${REPO_ROOT:+${REPO_ROOT}/bin/hypershift}"; do
      if [[ -n "${candidate}" && -x "${candidate}" ]]; then
        HYPERSHIFT_BIN="${candidate}"
        break
      fi
    done
  fi
fi
[[ -n "${HYPERSHIFT_BIN}" && -x "${HYPERSHIFT_BIN}" ]] || \
  die "Could not find 'hypershift' binary in PATH or ./bin/hypershift. Build it ('make hypershift' in openshift/hypershift) or set HYPERSHIFT_BIN=/path/to/hypershift."
export HYPERSHIFT_BIN

export CLUSTER_NAME INSTALL_BASE_DIR INSTALL_DIR HC_NAME HC_NAMESPACE HC_KUBECONFIG_OUT

OVERALL_START="$(date +%s)"

# ------------------------------------------------------------------------------
# Step 1: Provision Azure SNO
# ------------------------------------------------------------------------------
if [[ "${SKIP_SNO}" != "true" ]]; then
  log "=== Step 1/3: Provisioning Azure SNO (${CLUSTER_NAME}) ==="
  SNO_ARGS=()
  [[ "${DRY_RUN}" == "true" ]] && SNO_ARGS+=(--dry-run)
  [[ "${CLEAN_EXISTING}" == "true" ]] && SNO_ARGS+=(--clean)

  "${SCRIPT_DIR}/create-azure-sno.sh" "${SNO_ARGS[@]}"

  if [[ "${DRY_RUN}" == "true" ]]; then
    log "[dry-run] Preflight passed (hypershift=${HYPERSHIFT_BIN})."
    log "[dry-run] Next steps would run:"
    log "  2/3: KUBECONFIG=${INSTALL_DIR}/auth/kubeconfig ${SCRIPT_DIR}/setup-mgmt-kubevirt.sh"
    log "  3/3: KUBECONFIG=${INSTALL_DIR}/auth/kubeconfig ${SCRIPT_DIR}/create-kubevirt-hc.sh"
    exit 0
  fi

  export KUBECONFIG="${INSTALL_DIR}/auth/kubeconfig"
else
  log "=== Step 1/3: Skipping Azure SNO provisioning (--skip-sno) ==="
  if [[ -z "${KUBECONFIG:-}" && -f "${INSTALL_DIR}/auth/kubeconfig" ]]; then
    export KUBECONFIG="${INSTALL_DIR}/auth/kubeconfig"
  fi
  if [[ "${DRY_RUN}" == "true" ]]; then
    log "[dry-run] Would run setup-mgmt-kubevirt.sh and create-kubevirt-hc.sh against KUBECONFIG=${KUBECONFIG:-<current oc context>}."
    exit 0
  fi
fi

# ------------------------------------------------------------------------------
# Step 2: Install CNV + HyperShift Operator
# ------------------------------------------------------------------------------
if [[ "${SKIP_SETUP}" != "true" ]]; then
  log "=== Step 2/3: Installing CNV and HyperShift Operator ==="
  "${SCRIPT_DIR}/setup-mgmt-kubevirt.sh"
else
  log "=== Step 2/3: Skipping CNV & HyperShift Operator setup (--skip-setup) ==="
fi

# ------------------------------------------------------------------------------
# Step 3: Create KubeVirt HostedCluster
# ------------------------------------------------------------------------------
log "=== Step 3/3: Creating KubeVirt HostedCluster (${HC_NAMESPACE}/${HC_NAME}) ==="
HC_ARGS=()
[[ "${NO_WAIT}" == "true" ]] && HC_ARGS+=(--no-wait)
"${SCRIPT_DIR}/create-kubevirt-hc.sh" "${HC_ARGS[@]}"

OVERALL_END="$(date +%s)"
OVERALL_MIN=$(( (OVERALL_END - OVERALL_START) / 60 ))

cat <<EOF

================================================================================
End-to-end KubeVirt HCP environment ready in ${OVERALL_MIN} minutes!
================================================================================
  Management SNO KUBECONFIG: ${KUBECONFIG:-<current oc context>}
  Guest HCP KUBECONFIG:      ${HC_KUBECONFIG_OUT}

To tear down everything (HostedCluster + Azure SNO):
  ${SCRIPT_DIR}/destroy-all.sh "${CLUSTER_NAME}" "${HC_NAME}"
================================================================================
EOF
