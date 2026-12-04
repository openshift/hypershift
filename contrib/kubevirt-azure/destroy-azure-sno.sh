#!/usr/bin/env bash
#
# Destroy an Azure Single-Node OpenShift (SNO) cluster created by create-azure-sno.sh.
# Note: Leaves the reusable Service Principal intact so future runs can reuse it.
#
# Usage:
#   ./destroy-azure-sno.sh [CLUSTER_NAME] [-h|--help]
#
set -euo pipefail

RAW_USER="${USER:-$(whoami)}"
USER_PREFIX="$(printf '%s' "${RAW_USER}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"

CLUSTER_NAME="${CLUSTER_NAME:-${USER_PREFIX}-kv-sno}"
INSTALL_BASE_DIR="${INSTALL_BASE_DIR:-${HOME}/.local/share/azure-sno-clusters}"

usage() {
  cat <<EOF
Usage: $(basename "$0") [CLUSTER_NAME] [-h|--help]

Destroys an Azure Single-Node OpenShift (SNO) cluster created by create-azure-sno.sh
(default: ${CLUSTER_NAME}). Leaves the reusable Service Principal intact.

Options:
  -h, --help   Show this help message.

Key environment variables (with current values):
  CLUSTER_NAME=${CLUSTER_NAME}
  INSTALL_DIR=${INSTALL_DIR:-${INSTALL_BASE_DIR}/${CLUSTER_NAME}}
  SP_NAME=${SP_NAME:-<from cluster.env or ${USER_PREFIX}-kv-sno-sp>}
  AZURE_CREDS_FILE=${AZURE_CREDS_FILE:-<from cluster.env or ${HOME}/.azure/<SP_NAME>.json>}
  OPENSHIFT_INSTALL_BIN=${OPENSHIFT_INSTALL_BIN:-<from cluster.env or PATH>}
EOF
}

POSITIONAL=()
while [[ $# -gt 0 ]]; do
  case "$1" in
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

if [[ ${#POSITIONAL[@]} -gt 1 ]]; then
  echo "ERROR: Unexpected extra arguments: ${POSITIONAL[*]:1}" >&2
  usage >&2
  exit 1
fi
if [[ ${#POSITIONAL[@]} -eq 1 ]]; then
  CLUSTER_NAME="${POSITIONAL[0]}"
fi

INSTALL_DIR="${INSTALL_DIR:-${INSTALL_BASE_DIR}/${CLUSTER_NAME}}"

die() {
  printf 'ERROR: %s\n' "$*" >&2
  exit 1
}

[[ -d "${INSTALL_DIR}" ]] || die "Install directory not found: ${INSTALL_DIR}"
[[ -f "${INSTALL_DIR}/metadata.json" ]] || die "metadata.json not found in ${INSTALL_DIR}; nothing to destroy or cluster already destroyed."

CALLER_SP_NAME="${SP_NAME:-}"
CALLER_AZURE_CREDS_FILE="${AZURE_CREDS_FILE:-}"
CALLER_OPENSHIFT_INSTALL_BIN="${OPENSHIFT_INSTALL_BIN:-}"
CALLER_INSTALL_DIR="${INSTALL_DIR}"

SAVED_SP_NAME=""
if [[ -f "${INSTALL_DIR}/cluster.env" ]]; then
  # shellcheck source=/dev/null
  source "${INSTALL_DIR}/cluster.env"
  SAVED_SP_NAME="${SP_NAME:-}"
fi
INSTALL_DIR="${CALLER_INSTALL_DIR}"

SP_NAME="${CALLER_SP_NAME:-${SAVED_SP_NAME:-${USER_PREFIX}-kv-sno-sp}}"
if [[ -n "${CALLER_AZURE_CREDS_FILE}" ]]; then
  AZURE_CREDS_FILE="${CALLER_AZURE_CREDS_FILE}"
elif [[ -n "${CALLER_SP_NAME}" && "${CALLER_SP_NAME}" != "${SAVED_SP_NAME}" ]]; then
  AZURE_CREDS_FILE="${HOME}/.azure/${SP_NAME}.json"
else
  AZURE_CREDS_FILE="${AZURE_CREDS_FILE:-${HOME}/.azure/${SP_NAME}.json}"
fi
[[ -f "${AZURE_CREDS_FILE}" ]] || die "AZURE_CREDS_FILE not found: ${AZURE_CREDS_FILE}"

OPENSHIFT_INSTALL_BIN="${CALLER_OPENSHIFT_INSTALL_BIN:-${OPENSHIFT_INSTALL_BIN:-$(command -v openshift-install || true)}}"
[[ -n "${OPENSHIFT_INSTALL_BIN}" && -x "${OPENSHIFT_INSTALL_BIN}" ]] || die "openshift-install binary not found. Set OPENSHIFT_INSTALL_BIN."

export AZURE_AUTH_LOCATION="${AZURE_CREDS_FILE}"

echo "Destroying Azure SNO cluster '${CLUSTER_NAME}' from ${INSTALL_DIR}..."
"${OPENSHIFT_INSTALL_BIN}" destroy cluster --dir="${INSTALL_DIR}" --log-level=info

echo "Cluster '${CLUSTER_NAME}' destroyed (Service Principal '${SP_NAME}' was NOT deleted). Install directory (${INSTALL_DIR}) retained for logs; remove manually with: rm -rf '${INSTALL_DIR}'"
