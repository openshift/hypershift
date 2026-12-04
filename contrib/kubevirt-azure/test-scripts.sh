#!/usr/bin/env bash
#
# Offline regression tests for the contrib/kubevirt-azure helper scripts.
# Uses stubbed CLI binaries in a temporary directory and never talks to Azure
# or a live OpenShift cluster.
#
# Usage:
#   ./test-scripts.sh
#
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TMP_ROOT="$(mktemp -d)"
trap 'rm -rf "${TMP_ROOT}"' EXIT

PASS_COUNT=0
FAIL_COUNT=0

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  FAIL_COUNT=$(( FAIL_COUNT + 1 ))
}

pass() {
  printf 'PASS: %s\n' "$*"
  PASS_COUNT=$(( PASS_COUNT + 1 ))
}

file_mode() {
  local path="$1"
  if stat -f '%Lp' "${path}" >/dev/null 2>&1; then
    stat -f '%Lp' "${path}"
  else
    stat -c '%a' "${path}"
  fi
}

# ------------------------------------------------------------------------------
# 1. destroy-azure-sno.sh: -h, --help, unknown options, extra args
# ------------------------------------------------------------------------------
test_destroy_azure_sno_cli() {
  local work="${TMP_ROOT}/destroy-sno"
  local install_dir="${work}/install"
  local marker="${work}/installer-invoked"
  local fake_installer="${work}/openshift-install"
  local fake_creds="${work}/sp.json"
  mkdir -p "${install_dir}"

  printf '{"clusterName":"existing"}\n' > "${install_dir}/metadata.json"
  printf '{"clientId":"dummy"}\n' > "${fake_creds}"
  cat > "${install_dir}/cluster.env" <<EOF
CLUSTER_NAME="existing"
SP_NAME="orig-sp"
AZURE_CREDS_FILE="${fake_creds}"
OPENSHIFT_INSTALL_BIN="${fake_installer}"
INSTALL_DIR="${install_dir}"
EOF

  cat > "${fake_installer}" <<EOF
#!/usr/bin/env bash
printf '%s\n' "\$*" >> "${marker}"
exit 99
EOF
  chmod +x "${fake_installer}"

  local out rc

  # -h must print usage, exit 0, and never invoke openshift-install
  set +e
  out="$(INSTALL_DIR="${install_dir}" OPENSHIFT_INSTALL_BIN="${fake_installer}" \
    "${SCRIPT_DIR}/destroy-azure-sno.sh" -h 2>&1)"
  rc=$?
  set -e
  if [[ "${rc}" -eq 0 && "${out}" == *"Usage:"* && ! -e "${marker}" ]]; then
    pass "destroy-azure-sno.sh -h prints usage and does not invoke installer"
  else
    fail "destroy-azure-sno.sh -h (rc=${rc}, marker_exists=$(test -e "${marker}" && echo yes || echo no)): ${out}"
  fi

  # --help must print usage, exit 0, and never invoke openshift-install
  set +e
  out="$(INSTALL_DIR="${install_dir}" OPENSHIFT_INSTALL_BIN="${fake_installer}" \
    "${SCRIPT_DIR}/destroy-azure-sno.sh" --help 2>&1)"
  rc=$?
  set -e
  if [[ "${rc}" -eq 0 && "${out}" == *"Usage:"* && ! -e "${marker}" ]]; then
    pass "destroy-azure-sno.sh --help prints usage and does not invoke installer"
  else
    fail "destroy-azure-sno.sh --help (rc=${rc}, marker_exists=$(test -e "${marker}" && echo yes || echo no)): ${out}"
  fi

  # positional cluster name followed by --help must still exit 0 without invoking installer
  set +e
  out="$(INSTALL_DIR="${install_dir}" OPENSHIFT_INSTALL_BIN="${fake_installer}" \
    "${SCRIPT_DIR}/destroy-azure-sno.sh" existing --help 2>&1)"
  rc=$?
  set -e
  if [[ "${rc}" -eq 0 && "${out}" == *"Usage:"* && ! -e "${marker}" ]]; then
    pass "destroy-azure-sno.sh <cluster> --help prints usage and does not invoke installer"
  else
    fail "destroy-azure-sno.sh <cluster> --help (rc=${rc}, marker_exists=$(test -e "${marker}" && echo yes || echo no)): ${out}"
  fi

  # unknown options must fail before teardown
  for bad_opt in --unknown -z; do
    set +e
    out="$(INSTALL_DIR="${install_dir}" OPENSHIFT_INSTALL_BIN="${fake_installer}" \
      "${SCRIPT_DIR}/destroy-azure-sno.sh" "${bad_opt}" 2>&1)"
    rc=$?
    set -e
    if [[ "${rc}" -ne 0 && "${out}" == *"Unknown option: ${bad_opt}"* && ! -e "${marker}" ]]; then
      pass "destroy-azure-sno.sh rejects unknown option ${bad_opt} without invoking installer"
    else
      fail "destroy-azure-sno.sh ${bad_opt} (rc=${rc}, marker_exists=$(test -e "${marker}" && echo yes || echo no)): ${out}"
    fi
  done

  # extra positional arguments must fail before teardown
  set +e
  out="$(INSTALL_DIR="${install_dir}" OPENSHIFT_INSTALL_BIN="${fake_installer}" \
    "${SCRIPT_DIR}/destroy-azure-sno.sh" cluster-a cluster-b 2>&1)"
  rc=$?
  set -e
  if [[ "${rc}" -ne 0 && "${out}" == *"Unexpected extra arguments"* && ! -e "${marker}" ]]; then
    pass "destroy-azure-sno.sh rejects extra positional args without invoking installer"
  else
    fail "destroy-azure-sno.sh extra args (rc=${rc}, marker_exists=$(test -e "${marker}" && echo yes || echo no)): ${out}"
  fi

  # destroy-kubevirt-hc.sh and destroy-all.sh must also reject unknown options before teardown
  set +e
  out="$("${SCRIPT_DIR}/destroy-kubevirt-hc.sh" --unknown 2>&1)"
  rc=$?
  set -e
  if [[ "${rc}" -ne 0 && "${out}" == *"Unknown option: --unknown"* ]]; then
    pass "destroy-kubevirt-hc.sh rejects unknown option before teardown"
  else
    fail "destroy-kubevirt-hc.sh --unknown (rc=${rc}): ${out}"
  fi

  set +e
  out="$("${SCRIPT_DIR}/destroy-all.sh" --unknown 2>&1)"
  rc=$?
  set -e
  if [[ "${rc}" -ne 0 && "${out}" == *"Unknown option: --unknown"* ]]; then
    pass "destroy-all.sh rejects unknown option before teardown"
  else
    fail "destroy-all.sh --unknown (rc=${rc}): ${out}"
  fi
}

# ------------------------------------------------------------------------------
# 2. create-azure-sno.sh --dry-run: never modifies existing or missing INSTALL_DIR
# ------------------------------------------------------------------------------
test_create_azure_sno_dry_run() {
  local work="${TMP_ROOT}/dry-run"
  local bin_dir="${work}/bin"
  local install_dir="${work}/existing-install"
  local missing_dir="${work}/missing-install"
  local pull_secret="${work}/pull-secret.json"
  mkdir -p "${bin_dir}" "${install_dir}"

  printf '{"auths":{"registry.example.com":{"auth":"dGVzdA=="}}}\n' > "${pull_secret}"

  # Seed existing install dir with sentinel files
  local orig_meta='{"clusterName":"orig-sno"}'
  local orig_bak='apiVersion: v1 # original backup'
  local orig_env='SP_NAME="orig-sp"
AZURE_CREDS_FILE="/orig/orig-sp.json"'
  local orig_key='ORIG-PRIVATE-KEY'
  local orig_pub='ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIorig orig@example'

  printf '%s\n' "${orig_meta}" > "${install_dir}/metadata.json"
  printf '%s\n' "${orig_bak}" > "${install_dir}/install-config.yaml.bak"
  printf '%s\n' "${orig_env}" > "${install_dir}/cluster.env"
  printf '%s\n' "${orig_key}" > "${install_dir}/ssh_key"
  printf '%s\n' "${orig_pub}" > "${install_dir}/ssh_key.pub"

  # Stub az CLI
  cat > "${bin_dir}/az" <<'EOF'
#!/usr/bin/env bash
case "$*" in
  "account show")
    echo '{"id":"00000000-0000-0000-0000-000000000000"}'
    ;;
  *"account show"*"--query id"*)
    echo "00000000-0000-0000-0000-000000000000"
    ;;
  *"account show"*"--query name"*)
    echo "test-subscription"
    ;;
  *"account show"*"--query tenantId"*)
    echo "11111111-1111-1111-1111-111111111111"
    ;;
  *"network dns zone show"*)
    echo '{"name":"example.com"}'
    ;;
  *"ad sp list"*)
    echo '[]'
    ;;
  *)
    echo "Unexpected az invocation in dry-run: $*" >&2
    exit 1
    ;;
esac
EOF
  chmod +x "${bin_dir}/az"

  # Stub openshift-install
  cat > "${bin_dir}/openshift-install" <<'EOF'
#!/usr/bin/env bash
if [[ "${1:-}" == "version" ]]; then
  echo "openshift-install 5.0.0-test"
  exit 0
fi
echo "Unexpected openshift-install invocation in dry-run: $*" >&2
exit 1
EOF
  chmod +x "${bin_dir}/openshift-install"

  local before_files after_files out rc
  before_files="$(find "${install_dir}" -mindepth 1 -maxdepth 1 | sort)"

  set +e
  out="$(PATH="${bin_dir}:${PATH}" \
    CLUSTER_NAME="orig-sno" \
    INSTALL_DIR="${install_dir}" \
    BASE_DOMAIN="example.com" \
    BASE_DOMAIN_RG="example-rg" \
    SP_NAME="preview-only-sp" \
    AZURE_CREDS_FILE="${work}/never-created.json" \
    PULL_SECRET_FILE="${pull_secret}" \
    OPENSHIFT_INSTALL_BIN="${bin_dir}/openshift-install" \
    "${SCRIPT_DIR}/create-azure-sno.sh" --dry-run 2>&1)"
  rc=$?
  set -e

  after_files="$(find "${install_dir}" -mindepth 1 -maxdepth 1 | sort)"

  if [[ "${rc}" -eq 0 \
    && "${out}" == *"pullSecret: '<REDACTED>'"* \
    && "${out}" == *"sshKey: '${orig_pub}'"* \
    && "${before_files}" == "${after_files}" \
    && "$(cat "${install_dir}/metadata.json")" == "${orig_meta}" \
    && "$(cat "${install_dir}/install-config.yaml.bak")" == "${orig_bak}" \
    && "$(cat "${install_dir}/cluster.env")" == "${orig_env}" \
    && "$(cat "${install_dir}/ssh_key")" == "${orig_key}" \
    && "$(cat "${install_dir}/ssh_key.pub")" == "${orig_pub}" \
    && ! -e "${work}/never-created.json" ]]; then
    pass "create-azure-sno.sh --dry-run leaves existing INSTALL_DIR and teardown metadata unchanged"
  else
    fail "create-azure-sno.sh --dry-run modified existing INSTALL_DIR or failed (rc=${rc}): ${out}"
  fi

  # Also verify --dry-run does not create a non-existent INSTALL_DIR
  set +e
  out="$(PATH="${bin_dir}:${PATH}" \
    CLUSTER_NAME="brand-new-sno" \
    INSTALL_DIR="${missing_dir}" \
    BASE_DOMAIN="example.com" \
    BASE_DOMAIN_RG="example-rg" \
    SP_NAME="preview-only-sp" \
    AZURE_CREDS_FILE="${work}/never-created.json" \
    PULL_SECRET_FILE="${pull_secret}" \
    OPENSHIFT_INSTALL_BIN="${bin_dir}/openshift-install" \
    "${SCRIPT_DIR}/create-azure-sno.sh" --dry-run 2>&1)"
  rc=$?
  set -e

  if [[ "${rc}" -eq 0 && "${out}" == *"pullSecret: '<REDACTED>'"* && ! -e "${missing_dir}" ]]; then
    pass "create-azure-sno.sh --dry-run does not create a missing INSTALL_DIR"
  else
    fail "create-azure-sno.sh --dry-run created missing INSTALL_DIR or failed (rc=${rc}): ${out}"
  fi
}

# ------------------------------------------------------------------------------
# 3. create-kubevirt-hc.sh: waits for requested worker nodes to be Ready
# ------------------------------------------------------------------------------
test_create_kubevirt_hc_wait() {
  local work="${TMP_ROOT}/hc-wait"
  local bin_dir="${work}/bin"
  local pull_secret="${work}/pull-secret.json"
  local guest_kc="${work}/guest-kubeconfig"
  local poll_counter="${work}/poll-count"
  mkdir -p "${bin_dir}"

  printf '{"auths":{"registry.example.com":{"auth":"dGVzdA=="}}}\n' > "${pull_secret}"

  cat > "${bin_dir}/hypershift" <<'EOF'
#!/usr/bin/env bash
case "$1 $2" in
  "create cluster")
    exit 0
    ;;
  "create kubeconfig")
    echo "apiVersion: v1"
    echo "kind: Config"
    exit 0
    ;;
  *)
    echo "Unexpected hypershift args: $*" >&2
    exit 1
    ;;
esac
EOF
  chmod +x "${bin_dir}/hypershift"

  cat > "${bin_dir}/oc" <<'EOF'
#!/usr/bin/env bash
case "$*" in
  "whoami")
    echo "system:admin"
    ;;
  "whoami --show-server")
    echo "https://api.mgmt.example.com:6443"
    ;;
  "get hco kubevirt-hyperconverged -n openshift-cnv")
    echo "kubevirt-hyperconverged"
    ;;
  "get deployment operator -n hypershift")
    echo "operator"
    ;;
  "get clusterversion version -o jsonpath={.status.desired.image}")
    echo "quay.io/openshift-release-dev/ocp-release:5.0.0-x86_64"
    ;;
  "get sc -o jsonpath="*)
    echo "managed-csi"
    ;;
  "get nodes -o json")
    count=0
    if [[ -f "${TEST_POLL_COUNTER}" ]]; then
      count="$(cat "${TEST_POLL_COUNTER}")"
    fi
    count=$(( count + 1 ))
    printf '%s\n' "${count}" > "${TEST_POLL_COUNTER}"
    if [[ "${TEST_READY_ON_CALL}" -gt 0 && "${count}" -ge "${TEST_READY_ON_CALL}" ]]; then
      cat <<'JSON'
{"items":[
  {"metadata":{"name":"worker-0"},"status":{"conditions":[{"type":"Ready","status":"True"}]}},
  {"metadata":{"name":"worker-1"},"status":{"conditions":[{"type":"Ready","status":"True"}]}}
]}
JSON
    else
      cat <<'JSON'
{"items":[
  {"metadata":{"name":"worker-0"},"status":{"conditions":[{"type":"Ready","status":"True"}]}},
  {"metadata":{"name":"worker-1"},"status":{"conditions":[{"type":"Ready","status":"False"}]}}
]}
JSON
    fi
    ;;
  "get nodes -o wide")
    echo "NAME       STATUS"
    echo "worker-0   Ready"
    echo "worker-1   NotReady"
    ;;
  "get route console -n openshift-console"*)
    echo "https://console.apps.guest.example.com"
    ;;
  "get hc "*)
    echo "test-hc-kubeadmin-password"
    ;;
  *)
    echo "Unexpected oc args: $*" >&2
    exit 1
    ;;
esac
EOF
  chmod +x "${bin_dir}/oc"

  local out rc polls mode

  # Case A: 1/2 Ready initially, then 2/2 Ready on poll 2 -> succeeds
  rm -f "${poll_counter}" "${guest_kc}"
  set +e
  out="$(PATH="${bin_dir}:${PATH}" \
    TEST_POLL_COUNTER="${poll_counter}" \
    TEST_READY_ON_CALL=2 \
    HC_NAME="test-hc" \
    NODE_POOL_REPLICAS=2 \
    WAIT_TIMEOUT="10s" \
    WAIT_POLL_INTERVAL=1 \
    PULL_SECRET_FILE="${pull_secret}" \
    HYPERSHIFT_BIN="${bin_dir}/hypershift" \
    HC_KUBECONFIG_OUT="${guest_kc}" \
    "${SCRIPT_DIR}/create-kubevirt-hc.sh" 2>&1)"
  rc=$?
  set -e
  polls="$(cat "${poll_counter}" 2>/dev/null || echo 0)"
  mode="$(file_mode "${guest_kc}" 2>/dev/null || echo missing)"

  if [[ "${rc}" -eq 0 && "${polls}" -eq 2 && "${mode}" == "600" && "${out}" == *"2/2 worker node(s) Ready"* ]]; then
    pass "create-kubevirt-hc.sh waits until all requested worker nodes report Ready"
  else
    fail "create-kubevirt-hc.sh wait success case (rc=${rc}, polls=${polls}, mode=${mode}): ${out}"
  fi

  # Case B: stays 1/2 Ready past WAIT_TIMEOUT -> exits non-zero
  rm -f "${poll_counter}" "${guest_kc}"
  set +e
  out="$(PATH="${bin_dir}:${PATH}" \
    TEST_POLL_COUNTER="${poll_counter}" \
    TEST_READY_ON_CALL=0 \
    HC_NAME="test-hc" \
    NODE_POOL_REPLICAS=2 \
    WAIT_TIMEOUT="2s" \
    WAIT_POLL_INTERVAL=1 \
    PULL_SECRET_FILE="${pull_secret}" \
    HYPERSHIFT_BIN="${bin_dir}/hypershift" \
    HC_KUBECONFIG_OUT="${guest_kc}" \
    "${SCRIPT_DIR}/create-kubevirt-hc.sh" 2>&1)"
  rc=$?
  set -e

  if [[ "${rc}" -ne 0 && "${out}" == *"Timed out after 2s waiting for 2 Ready worker node(s)"* && "${out}" == *"1/2 Ready"* ]]; then
    pass "create-kubevirt-hc.sh fails when worker nodes stay NotReady past WAIT_TIMEOUT"
  else
    fail "create-kubevirt-hc.sh wait timeout case (rc=${rc}): ${out}"
  fi

  # Case C: invalid WAIT_TIMEOUT fails fast before invoking hypershift
  set +e
  out="$(PATH="${bin_dir}:${PATH}" \
    WAIT_TIMEOUT="bogus" \
    PULL_SECRET_FILE="${pull_secret}" \
    HYPERSHIFT_BIN="${bin_dir}/hypershift" \
    "${SCRIPT_DIR}/create-kubevirt-hc.sh" 2>&1)"
  rc=$?
  set -e

  if [[ "${rc}" -ne 0 && "${out}" == *"Invalid WAIT_TIMEOUT"* ]]; then
    pass "create-kubevirt-hc.sh rejects invalid WAIT_TIMEOUT before cluster creation"
  else
    fail "create-kubevirt-hc.sh invalid WAIT_TIMEOUT case (rc=${rc}): ${out}"
  fi
}

test_destroy_azure_sno_cli
test_create_azure_sno_dry_run
test_create_kubevirt_hc_wait

printf '\nSummary: %d passed, %d failed\n' "${PASS_COUNT}" "${FAIL_COUNT}"
[[ "${FAIL_COUNT}" -eq 0 ]]
