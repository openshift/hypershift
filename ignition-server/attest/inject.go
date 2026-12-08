package attest

import (
	"encoding/base64"
	"fmt"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/util"

	"k8s.io/utils/ptr"

	"github.com/clarketm/json"
	ignitionapi "github.com/coreos/ignition/v2/config/v3_2/types"
)

const (
	// AttestationUnitName is the systemd oneshot unit injected into worker Ignition payloads.
	AttestationUnitName = "hypershift-node-attest.service"
	// AttestationScriptPath is the pre-kubelet script executed by AttestationUnitName.
	AttestationScriptPath = "/usr/local/bin/hypershift-node-attest.sh"
	// AttestationCACertPath holds the ignition-server root CA certificate used to verify TLS to /attest.
	AttestationCACertPath = "/etc/kubernetes/ignition-server-ca.crt"
	// AttestationEnvPath holds the environment variables consumed by AttestationScriptPath and removed after execution.
	AttestationEnvPath = "/etc/kubernetes/node-attest.env"

	kubeletPKIDirPath           = "/var/lib/kubelet/pki"
	kubeletClientCurrentPEMPath = kubeletPKIDirPath + "/kubelet-client-current.pem"
)

// InjectionConfig configures how the node attestation unit and assets are injected into an Ignition payload.
type InjectionConfig struct {
	AttestURL   string
	Audience    string
	CACertPEM   []byte
	BearerToken string
	Platform    hyperv1.PlatformType
	HTTPSProxy  string
	NoProxy     string
}

// InjectAttestation parses a rendered Ignition v3.2 JSON payload and idempotently injects
// hypershift-node-attest.service along with its script, CA bundle, and environment file.
// It leaves all existing Ignition files and systemd units intact.
func InjectAttestation(payload []byte, cfg InjectionConfig) ([]byte, error) {
	if strings.TrimSpace(cfg.AttestURL) == "" {
		return nil, fmt.Errorf("attest URL is required")
	}
	if len(cfg.CACertPEM) == 0 {
		return nil, fmt.Errorf("CA cert PEM is required")
	}
	if cfg.Platform == "" {
		return nil, fmt.Errorf("platform is required")
	}

	var ign ignitionapi.Config
	if err := json.Unmarshal(payload, &ign); err != nil {
		return nil, fmt.Errorf("failed to unmarshal ignition payload: %w", err)
	}

	envContent := buildEnvFile(cfg)

	upsertFile(&ign, ignitionapi.File{
		Node: ignitionapi.Node{
			Path:      AttestationCACertPath,
			Overwrite: ptr.To(true),
		},
		FileEmbedded1: ignitionapi.FileEmbedded1{
			Mode: ptr.To(0644),
			Contents: ignitionapi.Resource{
				Source: ptr.To(encodeDataURI(cfg.CACertPEM)),
			},
		},
	})

	upsertFile(&ign, ignitionapi.File{
		Node: ignitionapi.Node{
			Path:      AttestationEnvPath,
			Overwrite: ptr.To(true),
		},
		FileEmbedded1: ignitionapi.FileEmbedded1{
			Mode: ptr.To(0600),
			Contents: ignitionapi.Resource{
				Source: ptr.To(encodeDataURI([]byte(envContent))),
			},
		},
	})

	upsertFile(&ign, ignitionapi.File{
		Node: ignitionapi.Node{
			Path:      AttestationScriptPath,
			Overwrite: ptr.To(true),
		},
		FileEmbedded1: ignitionapi.FileEmbedded1{
			Mode: ptr.To(0755),
			Contents: ignitionapi.Resource{
				Source: ptr.To(encodeDataURI([]byte(renderedAttestationScript))),
			},
		},
	})

	upsertUnit(&ign, ignitionapi.Unit{
		Name:     AttestationUnitName,
		Enabled:  ptr.To(true),
		Contents: ptr.To(renderedAttestationUnit),
	})

	out, err := json.Marshal(ign)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal ignition payload: %w", err)
	}

	if err := util.SanitizeIgnitionPayload(out); err != nil {
		return nil, fmt.Errorf("injected ignition payload failed validation: %w", err)
	}

	return out, nil
}

func encodeDataURI(data []byte) string {
	return "data:text/plain;base64," + base64.StdEncoding.EncodeToString(data)
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func buildEnvFile(cfg InjectionConfig) string {
	var b strings.Builder
	b.WriteString("ATTEST_URL=" + shellSingleQuote(cfg.AttestURL) + "\n")
	b.WriteString("ATTEST_AUDIENCE=" + shellSingleQuote(cfg.Audience) + "\n")
	b.WriteString("ATTEST_PLATFORM=" + shellSingleQuote(string(cfg.Platform)) + "\n")
	b.WriteString("ATTEST_BEARER_TOKEN=" + shellSingleQuote(cfg.BearerToken) + "\n")
	b.WriteString("ATTEST_CA_FILE=" + shellSingleQuote(AttestationCACertPath) + "\n")
	if strings.TrimSpace(cfg.HTTPSProxy) != "" {
		b.WriteString("ATTEST_HTTPS_PROXY=" + shellSingleQuote(strings.TrimSpace(cfg.HTTPSProxy)) + "\n")
	}
	if strings.TrimSpace(cfg.NoProxy) != "" {
		b.WriteString("ATTEST_NO_PROXY=" + shellSingleQuote(strings.TrimSpace(cfg.NoProxy)) + "\n")
	}
	return b.String()
}

func upsertFile(ign *ignitionapi.Config, file ignitionapi.File) {
	for i := range ign.Storage.Files {
		if ign.Storage.Files[i].Path == file.Path {
			ign.Storage.Files[i] = file
			return
		}
	}
	ign.Storage.Files = append(ign.Storage.Files, file)
}

func upsertUnit(ign *ignitionapi.Config, unit ignitionapi.Unit) {
	for i := range ign.Systemd.Units {
		if ign.Systemd.Units[i].Name == unit.Name {
			ign.Systemd.Units[i] = unit
			return
		}
	}
	ign.Systemd.Units = append(ign.Systemd.Units, unit)
}

var pathReplacer = strings.NewReplacer(
	"@KUBELET_PKI_DIR@", kubeletPKIDirPath,
	"@CURRENT_PEM@", kubeletClientCurrentPEMPath,
	"@SCRIPT_PATH@", AttestationScriptPath,
	"@ENV_PATH@", AttestationEnvPath,
)

var renderedAttestationUnit = pathReplacer.Replace(`[Unit]
Description=HyperShift Cryptographic Node Attestation
After=network-online.target NetworkManager-wait-online.service firstboot-osupdate.target kubelet-dependencies.target aws-kubelet-nodename.service gcp-hostname.service
Wants=network-online.target
Before=kubelet.service
ConditionPathExists=!/etc/ignition-machine-config-encapsulated.json
ConditionPathExists=!@CURRENT_PEM@

[Service]
Type=oneshot
ExecStart=@SCRIPT_PATH@
TimeoutStartSec=90

[Install]
WantedBy=multi-user.target
`)

var renderedAttestationScript = pathReplacer.Replace(`#!/usr/bin/env bash
set -euo pipefail

KUBELET_PKI_DIR="@KUBELET_PKI_DIR@"
CURRENT_PEM="@CURRENT_PEM@"
KUBELET_KUBECONFIG="/var/lib/kubelet/kubeconfig"
BOOTSTRAP_KUBECONFIG="/etc/kubernetes/kubeconfig"
ENV_FILE="@ENV_PATH@"

if [[ -f "${CURRENT_PEM}" ]]; then
  exit 0
fi

TARGET_PEM=""
CREATED_KUBECONFIG="false"
fail_open() {
  echo "WARN: hypershift-node-attest failed; falling back to kubelet TLS bootstrap" >&2
  rm -f "${ENV_FILE}" "${KUBELET_KUBECONFIG}.tmp" || true
  if [[ -n "${TARGET_PEM}" ]]; then
    rm -f "${TARGET_PEM}" "${TARGET_PEM}.tmp" || true
  fi
  if [[ "${CREATED_KUBECONFIG}" == "true" ]]; then
    rm -f "${KUBELET_KUBECONFIG}" || true
  fi
  exit 0
}
trap fail_open ERR

if [[ ! -f "${ENV_FILE}" ]]; then
  exit 0
fi
# shellcheck source=/dev/null
source "${ENV_FILE}"

umask 077
TMP_DIR="$(mktemp -d)"
cleanup() {
  rm -rf "${TMP_DIR}" "${ENV_FILE}" || true
}
trap cleanup EXIT

# Match kubelet's node name resolution: prefer KUBELET_NODE_NAME from MCO/platform env files
# (e.g. aws-kubelet-nodename.service writes /etc/kubernetes/node.env), otherwise fall back to
# the short hostname (matching kubelet's default os.Hostname() when --hostname-override is empty, e.g. GCP).
NODE_NAME=""
for node_env_file in /etc/kubernetes/node.env /etc/kubernetes/kubelet-env; do
  [[ -f "${node_env_file}" ]] || continue
  val="$(awk '/^[[:space:]]*(export[[:space:]]+)?KUBELET_NODE_NAME=/{sub(/^[[:space:]]*(export[[:space:]]+)?KUBELET_NODE_NAME=/, ""); sub(/^[[:space:]]+/, ""); sub(/[[:space:]]+$/, ""); print; exit}' "${node_env_file}" || true)"
  val="${val#\"}"
  val="${val%\"}"
  val="${val#\'}"
  val="${val%\'}"
  if [[ -n "${val}" ]]; then
    NODE_NAME="${val}"
    break
  fi
done
if [[ -z "${NODE_NAME}" ]]; then
  NODE_NAME="$(hostname)"
fi
NODE_NAME="$(printf '%s' "${NODE_NAME}" | tr '[:upper:]' '[:lower:]')"

# Generate per-node ECDSA P-256 keypair and PKCS#10 CSR locally; private key never leaves the node.
openssl ecparam -name prime256v1 -genkey -noout -out "${TMP_DIR}/node.key"
chmod 0600 "${TMP_DIR}/node.key"
openssl req -new -key "${TMP_DIR}/node.key" -subj "/O=system:nodes/CN=system:node:${NODE_NAME}" -out "${TMP_DIR}/node.csr"

PROOF_FILE="${TMP_DIR}/proof.json"
case "${ATTEST_PLATFORM}" in
  AWS)
    IMDS_TOKEN="$(curl -fsS --noproxy '*' --connect-timeout 3 --max-time 5 -X PUT "http://169.254.169.254/latest/api/token" -H "X-aws-ec2-metadata-token-ttl-seconds: 60")"
    printf 'header = "X-aws-ec2-metadata-token: %s"\n' "${IMDS_TOKEN}" > "${TMP_DIR}/imds.cfg"
    curl -fsS --noproxy '*' --connect-timeout 3 --max-time 5 -K "${TMP_DIR}/imds.cfg" "http://169.254.169.254/latest/dynamic/instance-identity/document" -o "${TMP_DIR}/aws.doc"
    curl -fsS --noproxy '*' --connect-timeout 3 --max-time 5 -K "${TMP_DIR}/imds.cfg" "http://169.254.169.254/latest/dynamic/instance-identity/rsa2048" -o "${TMP_DIR}/aws.sig"
    jq -n --rawfile doc "${TMP_DIR}/aws.doc" --rawfile sig "${TMP_DIR}/aws.sig" '{document: $doc, rsa2048_signature: $sig}' > "${PROOF_FILE}"
    ;;
  GCP)
    if [[ -z "${ATTEST_AUDIENCE:-}" ]]; then
      fail_open
    fi
    ENCODED_AUDIENCE="$(jq -rn --arg aud "${ATTEST_AUDIENCE}" '$aud | @uri')"
    curl -fsS --noproxy '*' --connect-timeout 3 --max-time 5 -H "Metadata-Flavor: Google" "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/identity?audience=${ENCODED_AUDIENCE}&format=full" -o "${TMP_DIR}/gcp.jwt"
    jq -n --rawfile jwt "${TMP_DIR}/gcp.jwt" '{identity_token: ($jwt | gsub("[\r\n]+$"; ""))}' > "${PROOF_FILE}"
    ;;
  *)
    fail_open
    ;;
esac

REQ_FILE="${TMP_DIR}/request.json"
jq -n \
  --arg platform "${ATTEST_PLATFORM}" \
  --rawfile csr "${TMP_DIR}/node.csr" \
  --arg node "${NODE_NAME}" \
  --slurpfile proof "${PROOF_FILE}" \
  '{platform: $platform, csr_pem: $csr, node_name: $node, proof: $proof[0]}' > "${REQ_FILE}"

# Pass bearer token via a mode-0600 curl config file so credentials stay out of process arguments.
CURL_CFG="${TMP_DIR}/curl.cfg"
printf 'header = "Authorization: Bearer %s"\n' "${ATTEST_BEARER_TOKEN}" > "${CURL_CFG}"

RESP_FILE="${TMP_DIR}/response.json"
HTTP_CODE=""
MAX_ATTEMPTS=5
for attempt in $(seq 1 "${MAX_ATTEMPTS}"); do
  HTTP_CODE="$(HTTPS_PROXY="${ATTEST_HTTPS_PROXY:-${HTTPS_PROXY:-}}" https_proxy="${ATTEST_HTTPS_PROXY:-${https_proxy:-}}" NO_PROXY="${ATTEST_NO_PROXY:-${NO_PROXY:-}}" no_proxy="${ATTEST_NO_PROXY:-${no_proxy:-}}" \
    curl -sS --connect-timeout 5 --max-time 10 -X POST "${ATTEST_URL}" \
    --cacert "${ATTEST_CA_FILE}" \
    -K "${CURL_CFG}" \
    -H "Content-Type: application/json" \
    --data-binary "@${REQ_FILE}" \
    -o "${RESP_FILE}" \
    -w '%{http_code}')" || HTTP_CODE="000"
  if [[ "${HTTP_CODE}" == "200" ]]; then
    break
  fi
  RESP_BODY="$(cat "${RESP_FILE}" 2>/dev/null || true)"
  echo "WARN: hypershift-node-attest attempt ${attempt}/${MAX_ATTEMPTS} returned HTTP ${HTTP_CODE}: ${RESP_BODY}" >&2
  # Retry transient transport/5xx errors and early-boot CAPI Machine ProviderID propagation races.
  if [[ "${attempt}" -lt "${MAX_ATTEMPTS}" ]] && { [[ "${HTTP_CODE}" == "000" ]] || [[ "${HTTP_CODE}" -ge 500 ]] || { [[ "${HTTP_CODE}" == "403" ]] && [[ "${RESP_BODY}" == *"matching CAPI machine not found"* ]]; }; }; then
    sleep 2
    continue
  fi
  fail_open
done

if [[ "${HTTP_CODE}" != "200" ]]; then
  fail_open
fi

CERT_PEM="$(jq -er '.cert_pem' "${RESP_FILE}")"

mkdir -p "${KUBELET_PKI_DIR}"
chmod 0750 "${KUBELET_PKI_DIR}"

STAMP="$(date -u +%Y-%m-%d-%H-%M-%S)"
TARGET_PEM="${KUBELET_PKI_DIR}/kubelet-client-${STAMP}.pem"
{
  printf '%s\n' "${CERT_PEM}"
  cat "${TMP_DIR}/node.key"
} > "${TARGET_PEM}.tmp"
chmod 0600 "${TARGET_PEM}.tmp"
mv "${TARGET_PEM}.tmp" "${TARGET_PEM}"

if [[ -f "${BOOTSTRAP_KUBECONFIG}" && ! -f "${KUBELET_KUBECONFIG}" ]]; then
  SERVER="$(awk '/server:/ {print $2; exit}' "${BOOTSTRAP_KUBECONFIG}")"
  CA_DATA="$(awk '/certificate-authority-data:/ {print $2; exit}' "${BOOTSTRAP_KUBECONFIG}")"
  if [[ -z "${SERVER}" || -z "${CA_DATA}" ]]; then
    echo "WARN: hypershift-node-attest could not parse ${BOOTSTRAP_KUBECONFIG}; falling back to TLS bootstrap" >&2
    fail_open
  fi
  cat > "${KUBELET_KUBECONFIG}.tmp" <<EOF
apiVersion: v1
kind: Config
clusters:
- name: default-cluster
  cluster:
    certificate-authority-data: ${CA_DATA}
    server: ${SERVER}
contexts:
- name: default-context
  context:
    cluster: default-cluster
    namespace: default
    user: default-auth
current-context: default-context
users:
- name: default-auth
  user:
    client-certificate: ${CURRENT_PEM}
    client-key: ${CURRENT_PEM}
EOF
  chmod 0600 "${KUBELET_KUBECONFIG}.tmp"
  mv "${KUBELET_KUBECONFIG}.tmp" "${KUBELET_KUBECONFIG}"
  CREATED_KUBECONFIG="true"
fi

# Publish the current-certificate symlink only after both the certificate and kubeconfig are ready.
ln -sfn "${TARGET_PEM}" "${CURRENT_PEM}"

echo "INFO: hypershift-node-attest provisioned kubelet client certificate for node ${NODE_NAME}"
`)
