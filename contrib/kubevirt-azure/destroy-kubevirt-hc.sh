#!/usr/bin/env bash
#
# Destroy a KubeVirt HostedCluster on the management cluster targeted by
# KUBECONFIG / your current oc context.
#
# Usage:
#   KUBECONFIG=/path/to/kubeconfig ./destroy-kubevirt-hc.sh [HC_NAME] [--force]
#
set -euo pipefail

RAW_USER="${USER:-$(whoami)}"
USER_PREFIX="$(printf '%s' "${RAW_USER}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"

HC_NAME="${HC_NAME:-${USER_PREFIX}-kv-hc}"
HC_NAMESPACE="${HC_NAMESPACE:-clusters}"
HYPERSHIFT_BIN="${HYPERSHIFT_BIN:-}"
FORCE_FLAG=""

usage() {
  cat <<EOF
Usage: $(basename "$0") [HC_NAME] [--force] [-h|--help]

Destroys a KubeVirt HostedCluster (default: ${HC_NAMESPACE}/${HC_NAME}) on the
management cluster targeted by KUBECONFIG / your current oc context.

Options:
  --force      Pass --force to hypershift destroy cluster kubevirt.
  -h, --help   Show this help message.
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

if [[ ${#POSITIONAL[@]} -gt 1 ]]; then
  echo "ERROR: Unexpected extra arguments: ${POSITIONAL[*]:1}" >&2
  usage >&2
  exit 1
fi
if [[ ${#POSITIONAL[@]} -eq 1 ]]; then
  HC_NAME="${POSITIONAL[0]}"
fi

HC_KUBECONFIG_OUT="${HC_KUBECONFIG_OUT:-${HOME}/.kube/${HC_NAME}-kubeconfig}"

die() {
  printf 'ERROR: %s\n' "$*" >&2
  exit 1
}

command -v oc >/dev/null 2>&1 || die "Required command 'oc' not found in PATH."
oc whoami >/dev/null 2>&1 || die "Cannot connect to management cluster with oc. Export KUBECONFIG or run 'oc login' first."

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
  die "Could not find 'hypershift' binary. Set HYPERSHIFT_BIN=/path/to/hypershift."

echo "Destroying KubeVirt HostedCluster '${HC_NAMESPACE}/${HC_NAME}' on $(oc whoami --show-server)..."
# shellcheck disable=SC2086
"${HYPERSHIFT_BIN}" destroy cluster kubevirt \
  --namespace "${HC_NAMESPACE}" \
  --name "${HC_NAME}" \
  ${FORCE_FLAG}

if [[ -f "${HC_KUBECONFIG_OUT}" ]]; then
  rm -f "${HC_KUBECONFIG_OUT}"
  echo "Removed guest kubeconfig: ${HC_KUBECONFIG_OUT}"
fi
echo "HostedCluster '${HC_NAMESPACE}/${HC_NAME}' destroyed."
