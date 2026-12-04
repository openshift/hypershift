#!/usr/bin/env bash
#
# Provision a Single-Node OpenShift (SNO) cluster on Azure sized for running
# OpenShift Virtualization (CNV) + HyperShift + KubeVirt Hosted Control Planes.
#
# Shareable across the team:
#   - Uses your currently logged-in `az` account/subscription (or AZURE_SUBSCRIPTION_ID).
#   - Looks up a default Service Principal (SP_NAME, default: <user>-kv-sno-sp);
#     creates it automatically if it does not exist, ensures required OCP 5.0+ RBAC
#     roles, and caches its credentials in ~/.azure/<SP_NAME>.json.
#   - Auto-discovers your DNS zone in BASE_DOMAIN_RG if BASE_DOMAIN is not set.
#   - Auto-downloads and caches the matching openshift-install binary.
#
# Usage:
#   ./create-azure-sno.sh [--dry-run] [--clean] [-h|--help]
#
# All settings can be overridden via environment variables (see Defaults below).
#
set -euo pipefail

# ------------------------------------------------------------------------------
# Defaults (override via environment variables)
# ------------------------------------------------------------------------------
RAW_USER="${USER:-$(whoami)}"
USER_PREFIX="$(printf '%s' "${RAW_USER}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"

CLUSTER_NAME="${CLUSTER_NAME:-${USER_PREFIX}-kv-sno}"
OCP_VERSION="${OCP_VERSION:-stable-5.0}" # e.g. stable-5.0, stable-4.22, stable, 5.0.1
AZURE_REGION="${AZURE_REGION:-eastus}"
AZURE_SUBSCRIPTION_ID="${AZURE_SUBSCRIPTION_ID:-}" # Defaults to current `az account show` subscription
BASE_DOMAIN="${BASE_DOMAIN:-}"                     # Auto-discovered from BASE_DOMAIN_RG if unset
BASE_DOMAIN_RG="${BASE_DOMAIN_RG:-os4-common}"

# Dedicated reusable Service Principal for this workflow (looked up by displayName; created if missing)
SP_NAME="${SP_NAME:-${USER_PREFIX}-kv-sno-sp}"
AZURE_CREDS_FILE="${AZURE_CREDS_FILE:-${HOME}/.azure/${SP_NAME}.json}"

# Nested-virtualization-capable Azure VM sizes (16 vCPU / 64 GiB minimum recommended for SNO + CNV + KubeVirt HC)
#   Standard_D16s_v5  - Intel (VT-x), ~$0.77/hr in eastus
#   Standard_D16as_v5 - AMD (AMD-V),  ~$0.69/hr in eastus
#   Standard_D32s_v5  - Intel (VT-x), ~$1.54/hr in eastus (for multiple guest HCs)
VM_SIZE="${VM_SIZE:-Standard_D16s_v5}"
OS_DISK_SIZE_GB="${OS_DISK_SIZE_GB:-256}"
OS_DISK_TYPE="${OS_DISK_TYPE:-Premium_LRS}"

# Local paths
PULL_SECRET_FILE="${PULL_SECRET_FILE:-}" # Auto-detected from common paths if unset
SSH_PUB_KEY_FILE="${SSH_PUB_KEY_FILE:-}" # Optional; auto-generates a key in INSTALL_DIR if unset
INSTALL_BASE_DIR="${INSTALL_BASE_DIR:-${HOME}/.local/share/azure-sno-clusters}"
INSTALL_DIR="${INSTALL_DIR:-${INSTALL_BASE_DIR}/${CLUSTER_NAME}}"
OPENSHIFT_INSTALL_BIN="${OPENSHIFT_INSTALL_BIN:-}" # Optional; auto-downloads matching binary if unset
INSTALLER_CACHE_DIR="${INSTALLER_CACHE_DIR:-${HOME}/.cache/openshift-install}"

# Networking (kept on standard OCP ranges; guest KubeVirt HCs should use non-overlapping CIDRs like 10.132.0.0/14 & 172.31.0.0/16)
CLUSTER_CIDR="${CLUSTER_CIDR:-10.128.0.0/14}"
CLUSTER_HOST_PREFIX="${CLUSTER_HOST_PREFIX:-23}"
SERVICE_CIDR="${SERVICE_CIDR:-172.30.0.0/16}"
MACHINE_CIDR="${MACHINE_CIDR:-10.0.0.0/16}"

DRY_RUN="false"
CLEAN_EXISTING="false"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# ------------------------------------------------------------------------------
# Argument parsing
# ------------------------------------------------------------------------------
usage() {
  cat <<EOF
Usage: $(basename "$0") [--dry-run] [--clean] [-h|--help]

Provisions an Azure Single-Node OpenShift (SNO) cluster ready for CNV + KubeVirt HCP.
Looks for Service Principal '${SP_NAME}' in Entra ID and creates it automatically if missing.

Options:
  --dry-run    Run preflight checks, download openshift-install if needed, and render
               install-config.yaml outside INSTALL_DIR without modifying INSTALL_DIR
               or creating Azure resources or Service Principals.
  --clean      Destroy any existing/partial cluster in INSTALL_DIR and remove stale
               installer state before creating a fresh cluster.
  -h, --help   Show this help message.

Key environment variables (with current values):
  CLUSTER_NAME=${CLUSTER_NAME}
  OCP_VERSION=${OCP_VERSION}
  AZURE_REGION=${AZURE_REGION}
  AZURE_SUBSCRIPTION_ID=${AZURE_SUBSCRIPTION_ID:-<from az account show>}
  BASE_DOMAIN=${BASE_DOMAIN:-<auto-detect ${USER_PREFIX}.* in ${BASE_DOMAIN_RG}>}
  BASE_DOMAIN_RG=${BASE_DOMAIN_RG}
  SP_NAME=${SP_NAME}
  AZURE_CREDS_FILE=${AZURE_CREDS_FILE}
  VM_SIZE=${VM_SIZE}
  OS_DISK_SIZE_GB=${OS_DISK_SIZE_GB}
  PULL_SECRET_FILE=${PULL_SECRET_FILE:-<auto-detect>}
  INSTALL_DIR=${INSTALL_DIR}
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
# 1. Preflight checks (tools, az login, pull secret, subscription, DNS)
# ------------------------------------------------------------------------------
for cmd in az jq curl tar ssh-keygen; do
  command -v "${cmd}" >/dev/null 2>&1 || die "Required command '${cmd}' not found in PATH."
done

if ! az account show >/dev/null 2>&1; then
  die "Azure CLI is not logged in. Run 'az login' first."
fi

if [[ -z "${AZURE_SUBSCRIPTION_ID}" ]]; then
  AZURE_SUBSCRIPTION_ID="$(az account show --query id -o tsv)"
fi
AZURE_SUBSCRIPTION_NAME="$(az account show --subscription "${AZURE_SUBSCRIPTION_ID}" --query name -o tsv)"
AZURE_TENANT_ID="$(az account show --subscription "${AZURE_SUBSCRIPTION_ID}" --query tenantId -o tsv)"
log "Using Azure subscription: ${AZURE_SUBSCRIPTION_NAME} (${AZURE_SUBSCRIPTION_ID})"

# Resolve pull secret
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
[[ -n "${PULL_SECRET_FILE}" && -f "${PULL_SECRET_FILE}" ]] || die "Pull secret not found. Set PULL_SECRET_FILE=/path/to/pull-secret.json."
PULL_SECRET_COMPACT="$(jq -c . "${PULL_SECRET_FILE}")" || die "PULL_SECRET_FILE (${PULL_SECRET_FILE}) is not valid JSON."
log "Using pull secret: ${PULL_SECRET_FILE}"

# Resolve & verify DNS zone
if [[ -z "${BASE_DOMAIN}" ]]; then
  MATCHED_ZONES="$(az network dns zone list \
    --subscription "${AZURE_SUBSCRIPTION_ID}" \
    --resource-group "${BASE_DOMAIN_RG}" \
    --query "[?starts_with(name, '${USER_PREFIX}.')].name" \
    -o tsv 2>/dev/null || true)"
  MATCH_COUNT="$(printf '%s\n' "${MATCHED_ZONES}" | sed '/^$/d' | wc -l | tr -d ' ')"
  if [[ "${MATCH_COUNT}" -eq 1 ]]; then
    BASE_DOMAIN="$(printf '%s\n' "${MATCHED_ZONES}" | sed '/^$/d')"
    log "Auto-detected DNS zone: ${BASE_DOMAIN} (RG: ${BASE_DOMAIN_RG})"
  else
    AVAILABLE="$(az network dns zone list \
      --subscription "${AZURE_SUBSCRIPTION_ID}" \
      --resource-group "${BASE_DOMAIN_RG}" \
      --query "[].name" -o tsv 2>/dev/null | head -n 20 || true)"
    die "Could not uniquely auto-detect a DNS zone starting with '${USER_PREFIX}.' in RG '${BASE_DOMAIN_RG}' (found ${MATCH_COUNT}). Set BASE_DOMAIN explicitly (and BASE_DOMAIN_RG if needed). Sample zones in ${BASE_DOMAIN_RG}:
${AVAILABLE:-<none>}"
  fi
else
  log "Verifying Azure DNS zone '${BASE_DOMAIN}' in RG '${BASE_DOMAIN_RG}'..."
  if ! az network dns zone show \
    --subscription "${AZURE_SUBSCRIPTION_ID}" \
    --resource-group "${BASE_DOMAIN_RG}" \
    --name "${BASE_DOMAIN}" >/dev/null 2>&1; then
    die "DNS zone '${BASE_DOMAIN}' was not found in resource group '${BASE_DOMAIN_RG}' under subscription '${AZURE_SUBSCRIPTION_ID}'."
  fi
  log "DNS zone verified."
fi

# Guard against reusing a directory with an active cluster or stale installer state
if [[ "${DRY_RUN}" != "true" ]]; then
  if [[ -f "${INSTALL_DIR}/metadata.json" || -f "${INSTALL_DIR}/.openshift_install_state.json" ]]; then
    if [[ "${CLEAN_EXISTING}" == "true" ]]; then
      if [[ -f "${INSTALL_DIR}/metadata.json" ]]; then
        log "--clean specified: destroying existing/partial cluster in ${INSTALL_DIR}..."
        "${SCRIPT_DIR}/destroy-azure-sno.sh" "${CLUSTER_NAME}"
      fi
      log "--clean specified: removing stale install directory ${INSTALL_DIR}..."
      rm -rf "${INSTALL_DIR}"
    elif [[ -f "${INSTALL_DIR}/metadata.json" ]]; then
      die "Found existing ${INSTALL_DIR}/metadata.json. Re-run with --clean to destroy and recreate, or pick a new CLUSTER_NAME."
    else
      die "Found stale installer state in ${INSTALL_DIR}. Re-run with --clean to wipe and recreate, or pick a new CLUSTER_NAME."
    fi
  fi
fi

# ------------------------------------------------------------------------------
# 2. Ensure dedicated Service Principal exists with required RBAC roles
# ------------------------------------------------------------------------------
write_sp_creds_file() {
  local sub_id="$1" client_id="$2" client_secret="$3" tenant_id="$4"
  mkdir -p "$(dirname "${AZURE_CREDS_FILE}")"
  (
    umask 077
    jq -n \
      --arg subscriptionId "${sub_id}" \
      --arg clientId "${client_id}" \
      --arg clientSecret "${client_secret}" \
      --arg tenantId "${tenant_id}" \
      '{subscriptionId: $subscriptionId, clientId: $clientId, clientSecret: $clientSecret, tenantId: $tenantId}' \
      > "${AZURE_CREDS_FILE}"
  )
  chmod 600 "${AZURE_CREDS_FILE}"
}

ensure_sp_role() {
  local sp_obj_id="$1" role_name="$2"
  local scope="/subscriptions/${AZURE_SUBSCRIPTION_ID}"

  local existing_role
  existing_role="$(az role assignment list \
    --subscription "${AZURE_SUBSCRIPTION_ID}" \
    --assignee "${sp_obj_id}" \
    --scope "${scope}" \
    --query "[?roleDefinitionName=='${role_name}'].roleDefinitionName" \
    -o tsv 2>/dev/null || true)"
  if [[ -n "${existing_role}" ]]; then
    return 1 # already present (no change)
  fi

  log "Granting '${role_name}' to SP '${SP_NAME}' on ${scope}..."
  local attempt
  for attempt in 1 2 3 4 5; do
    if az role assignment create \
      --subscription "${AZURE_SUBSCRIPTION_ID}" \
      --role "${role_name}" \
      --assignee-object-id "${sp_obj_id}" \
      --assignee-principal-type ServicePrincipal \
      --scope "${scope}" >/dev/null 2>&1; then
      return 0 # newly granted
    fi
    log "Waiting for Entra ID SP replication before retrying role '${role_name}' (${attempt}/5)..."
    sleep 5
  done
  die "Failed to grant '${role_name}' to SP '${SP_NAME}' (${sp_obj_id}) on ${scope}."
}

ensure_service_principal() {
  log "Looking up Service Principal '${SP_NAME}'..."
  local sp_list sp_count sp_app_id sp_obj_id sp_out secret rbac_changed="false"

  sp_list="$(az ad sp list --filter "displayName eq '${SP_NAME}'" --query "[].{appId:appId, objectId:id}" -o json)"
  sp_count="$(printf '%s' "${sp_list}" | jq 'length')"

  if [[ "${sp_count}" -gt 1 ]]; then
    die "Found ${sp_count} Service Principals named '${SP_NAME}'. Set SP_NAME to a unique name."
  fi

  if [[ "${sp_count}" -eq 0 ]]; then
    if [[ "${DRY_RUN}" == "true" ]]; then
      log "[dry-run] Service Principal '${SP_NAME}' not found; would create it with Contributor, User Access Administrator, and Storage Blob Data Contributor on /subscriptions/${AZURE_SUBSCRIPTION_ID} and save creds to ${AZURE_CREDS_FILE}."
      return 0
    fi

    log "Service Principal '${SP_NAME}' not found. Creating it on subscription '${AZURE_SUBSCRIPTION_NAME}'..."
    sp_out="$(az ad sp create-for-rbac \
      --name "${SP_NAME}" \
      --role "Contributor" \
      --scopes "/subscriptions/${AZURE_SUBSCRIPTION_ID}" \
      --only-show-errors \
      -o json)"
    sp_app_id="$(printf '%s' "${sp_out}" | jq -r '.appId')"
    secret="$(printf '%s' "${sp_out}" | jq -r '.password')"
    [[ -n "${sp_app_id}" && -n "${secret}" ]] || die "Failed to parse appId/password from az ad sp create-for-rbac."

    write_sp_creds_file "${AZURE_SUBSCRIPTION_ID}" "${sp_app_id}" "${secret}" "${AZURE_TENANT_ID}"
    log "Created Service Principal '${SP_NAME}' (appId: ${sp_app_id}) and saved credentials to ${AZURE_CREDS_FILE}."

    # Wait for Entra object ID to be queryable
    sp_obj_id=""
    for _ in 1 2 3 4 5 6; do
      sp_obj_id="$(az ad sp show --id "${sp_app_id}" --query id -o tsv 2>/dev/null || true)"
      [[ -n "${sp_obj_id}" ]] && break
      sleep 5
    done
    [[ -n "${sp_obj_id}" ]] || die "Could not resolve object ID for newly created SP '${sp_app_id}'."
    rbac_changed="true"
  else
    sp_app_id="$(printf '%s' "${sp_list}" | jq -r '.[0].appId')"
    sp_obj_id="$(printf '%s' "${sp_list}" | jq -r '.[0].objectId')"
    log "Found existing Service Principal '${SP_NAME}' (appId: ${sp_app_id})."

    # Check if local creds file exists and matches this SP
    local creds_ok="false"
    if [[ -f "${AZURE_CREDS_FILE}" ]]; then
      local file_client file_secret file_tenant file_sub
      file_client="$(jq -r '.clientId // empty' "${AZURE_CREDS_FILE}" 2>/dev/null || true)"
      file_secret="$(jq -r '.clientSecret // empty' "${AZURE_CREDS_FILE}" 2>/dev/null || true)"
      file_tenant="$(jq -r '.tenantId // empty' "${AZURE_CREDS_FILE}" 2>/dev/null || true)"
      file_sub="$(jq -r '.subscriptionId // empty' "${AZURE_CREDS_FILE}" 2>/dev/null || true)"
      if [[ "${file_client}" == "${sp_app_id}" && -n "${file_secret}" && -n "${file_tenant}" ]]; then
        if [[ "${file_sub}" != "${AZURE_SUBSCRIPTION_ID}" ]]; then
          if [[ "${DRY_RUN}" == "true" ]]; then
            log "[dry-run] Would update subscriptionId in ${AZURE_CREDS_FILE} to ${AZURE_SUBSCRIPTION_ID}."
          else
            log "Updating subscriptionId in ${AZURE_CREDS_FILE} to ${AZURE_SUBSCRIPTION_ID}..."
            write_sp_creds_file "${AZURE_SUBSCRIPTION_ID}" "${file_client}" "${file_secret}" "${AZURE_TENANT_ID}"
          fi
        fi
        creds_ok="true"
        log "Reusing local credentials file: ${AZURE_CREDS_FILE}"
      fi
    fi

    if [[ "${creds_ok}" != "true" ]]; then
      if [[ "${DRY_RUN}" == "true" ]]; then
        log "[dry-run] Local credentials file ${AZURE_CREDS_FILE} is missing or does not match SP '${SP_NAME}'; would append a new client secret and save it."
      else
        log "Local credentials file ${AZURE_CREDS_FILE} missing/mismatched; generating a new client secret for '${SP_NAME}'..."
        sp_out="$(az ad sp credential reset \
          --id "${sp_app_id}" \
          --append \
          --display-name "kv-sno-$(hostname -s)" \
          --only-show-errors \
          -o json)"
        secret="$(printf '%s' "${sp_out}" | jq -r '.password')"
        [[ -n "${secret}" ]] || die "Failed to generate client secret for SP '${SP_NAME}'."
        write_sp_creds_file "${AZURE_SUBSCRIPTION_ID}" "${sp_app_id}" "${secret}" "${AZURE_TENANT_ID}"
        log "Saved credentials to ${AZURE_CREDS_FILE}."
        rbac_changed="true"
      fi
    fi
  fi

  # Ensure all required roles are assigned on the target subscription:
  # - Contributor + User Access Administrator: standard OCP Azure IPI roles
  # - Storage Blob Data Contributor: required by OCP 4.22/5.0+ (allowSharedKeyAccess: false) for bootstrap.ign upload
  if [[ "${DRY_RUN}" == "true" ]]; then
    log "[dry-run] Would verify roles (Contributor, User Access Administrator, Storage Blob Data Contributor) on '${SP_NAME}'."
    return 0
  fi

  for role in "Contributor" "User Access Administrator" "Storage Blob Data Contributor"; do
    if ensure_sp_role "${sp_obj_id}" "${role}"; then
      rbac_changed="true"
    fi
  done

  if [[ "${rbac_changed}" == "true" ]]; then
    log "Waiting 45s for Azure Entra ID / RBAC propagation..."
    sleep 45
  else
    log "Service Principal RBAC roles verified."
  fi
}

ensure_service_principal

# ------------------------------------------------------------------------------
# 3. Resolve or download matching openshift-install binary
# ------------------------------------------------------------------------------
resolve_openshift_install() {
  if [[ -n "${OPENSHIFT_INSTALL_BIN}" ]]; then
    [[ -x "${OPENSHIFT_INSTALL_BIN}" ]] || die "OPENSHIFT_INSTALL_BIN is not executable: ${OPENSHIFT_INSTALL_BIN}"
    return 0
  fi

  local os arch tarball cache_dir url
  os="$(uname -s)"
  arch="$(uname -m)"

  case "${os}/${arch}" in
    Darwin/arm64)  tarball="openshift-install-mac-arm64.tar.gz" ;;
    Darwin/x86_64) tarball="openshift-install-mac.tar.gz" ;;
    Linux/x86_64)  tarball="openshift-install-linux.tar.gz" ;;
    Linux/aarch64|Linux/arm64) tarball="openshift-install-linux-arm64.tar.gz" ;;
    *) die "Unsupported host OS/arch for automatic openshift-install download: ${os}/${arch}. Set OPENSHIFT_INSTALL_BIN manually." ;;
  esac

  cache_dir="${INSTALLER_CACHE_DIR}/${OCP_VERSION}"
  OPENSHIFT_INSTALL_BIN="${cache_dir}/openshift-install"

  if [[ -x "${OPENSHIFT_INSTALL_BIN}" ]]; then
    log "Using cached openshift-install: ${OPENSHIFT_INSTALL_BIN}"
    return 0
  fi

  mkdir -p "${cache_dir}"
  url="https://mirror.openshift.com/pub/openshift-v4/clients/ocp/${OCP_VERSION}/${tarball}"
  log "Downloading openshift-install (${OCP_VERSION}) from ${url}..."
  curl -fL --progress-bar "${url}" -o "${cache_dir}/${tarball}"
  tar -xzf "${cache_dir}/${tarball}" -C "${cache_dir}" openshift-install
  rm -f "${cache_dir}/${tarball}"
  chmod +x "${OPENSHIFT_INSTALL_BIN}"
  log "Installed openshift-install to ${OPENSHIFT_INSTALL_BIN}"
}

resolve_openshift_install
log "Installer version:"
"${OPENSHIFT_INSTALL_BIN}" version

# ------------------------------------------------------------------------------
# 4. Prepare install directory, SSH key, and install-config.yaml
# ------------------------------------------------------------------------------
DRY_RUN_DIR=""
cleanup() {
  if [[ -n "${DRY_RUN_DIR}" && -d "${DRY_RUN_DIR}" ]]; then
    rm -rf "${DRY_RUN_DIR}"
  fi
}
trap cleanup EXIT

if [[ "${DRY_RUN}" == "true" ]]; then
  DRY_RUN_DIR="$(mktemp -d)"
  chmod 700 "${DRY_RUN_DIR}"
  TARGET_DIR="${DRY_RUN_DIR}"
else
  mkdir -p "${INSTALL_DIR}"
  TARGET_DIR="${INSTALL_DIR}"
fi

if [[ -n "${SSH_PUB_KEY_FILE}" ]]; then
  [[ -f "${SSH_PUB_KEY_FILE}" ]] || die "SSH_PUB_KEY_FILE not found: ${SSH_PUB_KEY_FILE}"
  SSH_PUB_KEY="$(cat "${SSH_PUB_KEY_FILE}")"
elif [[ "${DRY_RUN}" == "true" && -f "${INSTALL_DIR}/ssh_key.pub" ]]; then
  SSH_PUB_KEY="$(cat "${INSTALL_DIR}/ssh_key.pub")"
else
  SSH_KEY_PATH="${TARGET_DIR}/ssh_key"
  if [[ ! -f "${SSH_KEY_PATH}.pub" ]]; then
    if [[ "${DRY_RUN}" == "true" ]]; then
      log "[dry-run] Generating ephemeral preview SSH key outside ${INSTALL_DIR}..."
    else
      log "Generating dedicated SSH key at ${SSH_KEY_PATH}..."
    fi
    ssh-keygen -t ed25519 -N "" -C "${CLUSTER_NAME}" -f "${SSH_KEY_PATH}" >/dev/null
  fi
  SSH_PUB_KEY="$(cat "${SSH_KEY_PATH}.pub")"
fi

INSTALL_CONFIG="${TARGET_DIR}/install-config.yaml"
if [[ "${DRY_RUN}" == "true" ]]; then
  log "[dry-run] Rendering preview install-config.yaml outside ${INSTALL_DIR}..."
else
  log "Writing ${INSTALL_CONFIG}..."
fi

(
  umask 077
  cat > "${INSTALL_CONFIG}" <<EOF
apiVersion: v1
baseDomain: ${BASE_DOMAIN}
metadata:
  name: ${CLUSTER_NAME}
controlPlane:
  architecture: amd64
  hyperthreading: Enabled
  name: master
  replicas: 1
  platform:
    azure:
      type: ${VM_SIZE}
      osDisk:
        diskSizeGB: ${OS_DISK_SIZE_GB}
        diskType: ${OS_DISK_TYPE}
compute:
- architecture: amd64
  hyperthreading: Enabled
  name: worker
  replicas: 0
  platform:
    azure:
      type: ${VM_SIZE}
networking:
  clusterNetwork:
  - cidr: ${CLUSTER_CIDR}
    hostPrefix: ${CLUSTER_HOST_PREFIX}
  machineNetwork:
  - cidr: ${MACHINE_CIDR}
  networkType: OVNKubernetes
  serviceNetwork:
  - ${SERVICE_CIDR}
platform:
  azure:
    baseDomainResourceGroupName: ${BASE_DOMAIN_RG}
    cloudName: AzurePublicCloud
    region: ${AZURE_REGION}
publish: External
pullSecret: '${PULL_SECRET_COMPACT}'
sshKey: '${SSH_PUB_KEY}'
EOF
)
chmod 600 "${INSTALL_CONFIG}"

if [[ "${DRY_RUN}" != "true" ]]; then
  # Back up install-config.yaml (openshift-install consumes and deletes it during cluster creation)
  (
    umask 077
    cp "${INSTALL_CONFIG}" "${INSTALL_DIR}/install-config.yaml.bak"
  )
  chmod 600 "${INSTALL_DIR}/install-config.yaml.bak"

  # Save metadata so destroy-azure-sno.sh can clean up reliably
  (
    umask 077
    cat > "${INSTALL_DIR}/cluster.env" <<EOF
CLUSTER_NAME="${CLUSTER_NAME}"
OCP_VERSION="${OCP_VERSION}"
AZURE_REGION="${AZURE_REGION}"
AZURE_SUBSCRIPTION_ID="${AZURE_SUBSCRIPTION_ID}"
BASE_DOMAIN="${BASE_DOMAIN}"
BASE_DOMAIN_RG="${BASE_DOMAIN_RG}"
VM_SIZE="${VM_SIZE}"
SP_NAME="${SP_NAME}"
AZURE_CREDS_FILE="${AZURE_CREDS_FILE}"
OPENSHIFT_INSTALL_BIN="${OPENSHIFT_INSTALL_BIN}"
INSTALL_DIR="${INSTALL_DIR}"
EOF
  )
  chmod 600 "${INSTALL_DIR}/cluster.env"
fi

log "Summary:"
log "  Cluster:       ${CLUSTER_NAME}.${BASE_DOMAIN}"
log "  Region:        ${AZURE_REGION}"
log "  VM size:       ${VM_SIZE} (1-node SNO, ${OS_DISK_SIZE_GB} GiB ${OS_DISK_TYPE})"
log "  Subscription:  ${AZURE_SUBSCRIPTION_NAME} (${AZURE_SUBSCRIPTION_ID})"
log "  Service Prin.: ${SP_NAME} (${AZURE_CREDS_FILE})"
log "  Install dir:   ${INSTALL_DIR}"

if [[ "${DRY_RUN}" == "true" ]]; then
  log "Dry run complete (no files written to ${INSTALL_DIR}). Rendered install-config.yaml (pullSecret redacted below):"
  sed "s|^pullSecret:.*|pullSecret: '<REDACTED>'|" "${INSTALL_CONFIG}"
  exit 0
fi

# ------------------------------------------------------------------------------
# 5. Create the Azure SNO cluster
# ------------------------------------------------------------------------------
export AZURE_AUTH_LOCATION="${AZURE_CREDS_FILE}"

log "Starting openshift-install create cluster (typically takes ~30-40 minutes)..."
START_TS="$(date +%s)"
"${OPENSHIFT_INSTALL_BIN}" create cluster --dir="${INSTALL_DIR}" --log-level=info
END_TS="$(date +%s)"
ELAPSED_MIN=$(( (END_TS - START_TS) / 60 ))

KUBECONFIG_PATH="${INSTALL_DIR}/auth/kubeconfig"
log "Azure SNO cluster created in ${ELAPSED_MIN} minutes!"

if command -v oc >/dev/null 2>&1; then
  log "Cluster nodes:"
  KUBECONFIG="${KUBECONFIG_PATH}" oc get nodes -o wide
fi

cat <<EOF

================================================================================
Azure SNO cluster is ready!
================================================================================
  export KUBECONFIG="${KUBECONFIG_PATH}"
  Kubeadmin password: ${INSTALL_DIR}/auth/kubeadmin-password
  SSH private key:    ${INSTALL_DIR}/ssh_key (if auto-generated)

Quick verification (check nested virtualization / KVM on the node):
  export KUBECONFIG="${KUBECONFIG_PATH}"
  oc get nodes,co
  NODE=\$(oc get nodes -o jsonpath='{.items[0].metadata.name}')
  oc debug node/\${NODE} -- chroot /host sh -c 'grep -E -c "vmx|svm" /proc/cpuinfo && ls -l /dev/kvm'

To destroy when finished:
  ${SCRIPT_DIR}/destroy-azure-sno.sh "${CLUSTER_NAME}"
================================================================================
EOF
