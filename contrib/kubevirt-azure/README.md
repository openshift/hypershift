# HyperShift KubeVirt HCP on Azure SNO

Helper scripts to stand up an OpenShift, OpenShift Virtualization (CNV), HyperShift Operator, and KubeVirt Hosted Control Plane (HCP) development and testing environment without manual cluster configuration.

## Design

The scripts are split into two layers plus full-lifecycle wrappers:

| Layer | Scripts | Scope |
| --- | --- | --- |
| **All-in-one wrappers** | `create-all.sh`, `destroy-all.sh` | Runs Azure SNO provisioning, CNV and HyperShift setup, and KubeVirt HostedCluster creation (or full teardown) in one command. |
| **1. Azure SNO provisioning** *(optional)* | `create-azure-sno.sh`, `destroy-azure-sno.sh` | Provisions and destroys an OCP 5.0 Single-Node OpenShift cluster on Azure with nested KVM (`/dev/kvm`). |
| **2. KubeVirt HCP setup and lifecycle** *(cluster-agnostic)* | `setup-mgmt-kubevirt.sh`, `create-kubevirt-hc.sh`, `destroy-kubevirt-hc.sh` | Runs against any OpenShift cluster targeted by `KUBECONFIG` or the active `oc` context (Azure SNO, HA OpenShift, AWS bare metal, or on-prem). |

If you already have an OpenShift cluster with virtualization support, start at Step 2.

---

## Prerequisites

### For all workflows (Steps 2 and 3)
- `oc` and `jq` in `PATH`.
- `hypershift` CLI binary. The scripts search `PATH`, `./bin/hypershift`, and `<git-root>/bin/hypershift`, or use `HYPERSHIFT_BIN=/path/to/hypershift`. Build it from `openshift/hypershift` with `make hypershift`.
- Red Hat OpenShift pull secret with `registry.redhat.io` credentials. The scripts check `~/.openshift/pull-secret.json` and `~/pull-secret.json`, extract it from the management cluster when possible, or use `PULL_SECRET_FILE=/path/to/pull-secret.json`.

### Additional prerequisites for Azure SNO (Step 1)
- `az` CLI logged into your target subscription (`az login`), plus `curl`, `tar`, and `ssh-keygen`.
- Permission to create a Service Principal and assign `Contributor`, `User Access Administrator`, and `Storage Blob Data Contributor` on the subscription.
- An Azure DNS zone in resource group `os4-common` (override with `BASE_DOMAIN_RG`). If you have a single zone starting with `<your-username>.`, `create-azure-sno.sh` detects it; otherwise set `BASE_DOMAIN=<your-zone>`.
- `create-azure-sno.sh` downloads and caches `openshift-install` in `~/.cache/openshift-install/` matching `OCP_VERSION` (default `stable-5.0`).

---

## Quick start

To provision Azure SNO, CNV, the HyperShift Operator, and a KubeVirt HostedCluster in one run (65 to 80 minutes total):

```bash
# Optional: run preflight checks (az, DNS, pull secret, hypershift binary) without creating resources
./create-all.sh --dry-run

# Create Azure SNO, install CNV and HyperShift Operator, and create a KubeVirt HostedCluster
./create-all.sh
```

Resume flags on `create-all.sh`:
- `--skip-sno` skips Step 1 and reuses an existing SNO cluster (or `KUBECONFIG`).
- `--skip-setup` skips Step 2 when CNV and the HyperShift Operator are already installed.
- `--clean` destroys existing or stale SNO state before recreating it.
- `--no-wait` submits the HostedCluster without waiting for worker nodes (export the guest kubeconfig manually once ready using `hypershift create kubeconfig`).

When done, restore or unset any guest `KUBECONFIG` and tear down the HostedCluster and Azure SNO cluster in one command. `destroy-all.sh` targets `${INSTALL_DIR}/auth/kubeconfig` directly and stops before deleting Azure SNO if it cannot verify HostedCluster teardown or if other HostedClusters remain on the cluster (pass `--force` to override):

```bash
USER_PREFIX="$(printf '%s' "${USER:-$(whoami)}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"
export KUBECONFIG="${INSTALL_DIR:-${HOME}/.local/share/azure-sno-clusters/${CLUSTER_NAME:-${USER_PREFIX}-kv-sno}}/auth/kubeconfig"
./destroy-all.sh
```

---

## Step-by-step workflow

To run each phase separately, or to target an existing OpenShift cluster by skipping Step 1, invoke the scripts directly.

### 1. Provision Azure SNO (40 to 45 minutes)

```bash
# Optional: validate preflight checks and render install-config.yaml without creating resources
./create-azure-sno.sh --dry-run

# Create the SNO cluster (defaults: CLUSTER_NAME=<user>-kv-sno, VM_SIZE=Standard_D16s_v5, OCP_VERSION=stable-5.0)
./create-azure-sno.sh
```

What `create-azure-sno.sh` does:
- Uses your active `az` subscription (override with `AZURE_SUBSCRIPTION_ID`).
- Looks up a reusable Service Principal named `<user>-kv-sno-sp` (override with `SP_NAME`), creates it if missing, ensures `Contributor`, `User Access Administrator`, and `Storage Blob Data Contributor` roles, and saves credentials to `~/.azure/<SP_NAME>.json` (`chmod 600`).
- Provisions a `Standard_D16s_v5` (16 vCPU, 64 GiB RAM, 256 GiB `Premium_LRS`) SNO cluster with nested KVM enabled.
- Writes cluster artifacts and kubeconfig to `~/.local/share/azure-sno-clusters/<CLUSTER_NAME>/auth/kubeconfig`.

### 2. Install CNV and HyperShift Operator (10 to 15 minutes)

For the Azure SNO cluster provisioned in Step 1:

```bash
USER_PREFIX="$(printf '%s' "${USER:-$(whoami)}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"
export KUBECONFIG="${INSTALL_DIR:-${HOME}/.local/share/azure-sno-clusters/${CLUSTER_NAME:-${USER_PREFIX}-kv-sno}}/auth/kubeconfig"
./setup-mgmt-kubevirt.sh
```

For an existing OpenShift cluster where `KUBECONFIG` (or the active `oc` context) is already set, run the script directly without changing `KUBECONFIG`:

```bash
./setup-mgmt-kubevirt.sh
```

What `setup-mgmt-kubevirt.sh` does:
- Enables wildcard routes on `ingresscontroller/default` for `baseDomainPassthrough`.
- Detects single-node clusters and sets `mastersSchedulable: true` and the `node-role.kubernetes.io/control-plane` label.
- Installs OpenShift Virtualization (`kubevirt-hyperconverged` from `redhat-operators`, channel `stable`).
- Creates the `HyperConverged` CR using `hco.kubevirt.io/v1` (CNV 5.0 and later) or `hco.kubevirt.io/v1beta1` (CNV 4.x) with:
  - `enableCommonBootImageImport: false` (under `spec.workloadSources` on `v1`, `spec` on `v1beta1` for CNV 4.19+, or `spec.featureGates` on `v1beta1` for CNV 4.14 to 4.18) so parallel golden-image imports do not saturate SNO disk I/O
  - `defaultCPUModel: Broadwell` on Azure
- Waits for any `virt-platform-autopilot` `MachineConfigPool` rollout or reboot to settle.
- Patches the `gp3-csi` `StorageProfile` when running on AWS (no-op on Azure).
- Installs the HyperShift Operator with `IMAGE_KUBEVIRT_CAPI_PROVIDER` configured.

### 3. Create a KubeVirt HostedCluster (15 to 20 minutes)

For the Azure SNO cluster from Step 1:

```bash
USER_PREFIX="$(printf '%s' "${USER:-$(whoami)}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"
export KUBECONFIG="${INSTALL_DIR:-${HOME}/.local/share/azure-sno-clusters/${CLUSTER_NAME:-${USER_PREFIX}-kv-sno}}/auth/kubeconfig"
./create-kubevirt-hc.sh
```

For an existing OpenShift cluster where `KUBECONFIG` (or the active `oc` context) is already set:

```bash
./create-kubevirt-hc.sh
```

What `create-kubevirt-hc.sh` does:
- Detects `RELEASE_IMAGE` from the management cluster's `ClusterVersion` and `INFRA_STORAGE_CLASS` from its default `StorageClass` (`managed-csi` on Azure).
- Creates a KubeVirt `HostedCluster` and `NodePool` (default: 2 worker VMs with 2 vCPU, 8 GiB RAM, and 64 GiB root disk each; `SingleReplica` control plane; `baseDomainPassthrough`; non-overlapping CIDRs `10.132.0.0/14` and `172.31.0.0/16`).
- Waits until the HostedCluster version rollout finishes and all requested worker nodes report `Ready` (bounded by `WAIT_TIMEOUT`).
- Exports the guest kubeconfig to `~/.kube/<HC_NAME>-kubeconfig` and prints the guest console URL and kubeadmin command.

If you passed `--no-wait`, export the guest kubeconfig manually against the management cluster once the HostedCluster is ready (set `HYPERSHIFT_BIN=../../bin/hypershift` or an absolute path if `hypershift` is not in `PATH`):

```bash
USER_PREFIX="$(printf '%s' "${USER:-$(whoami)}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"
HC_NAME="${HC_NAME:-${USER_PREFIX}-kv-hc}"
HC_KUBECONFIG_OUT="${HC_KUBECONFIG_OUT:-${HOME}/.kube/${HC_NAME}-kubeconfig}"
(
  umask 077
  KC_DIR="$(dirname "${HC_KUBECONFIG_OUT}")"
  mkdir -p "${KC_DIR}"
  TMP="$(mktemp "${KC_DIR}/.kubeconfig.XXXXXX")"
  if "${HYPERSHIFT_BIN:-hypershift}" create kubeconfig \
    --namespace "${HC_NAMESPACE:-clusters}" \
    --name "${HC_NAME}" > "${TMP}"; then
    mv -f "${TMP}" "${HC_KUBECONFIG_OUT}"
  else
    rm -f "${TMP}"
    exit 1
  fi
)
```

Verify the guest cluster:

```bash
USER_PREFIX="$(printf '%s' "${USER:-$(whoami)}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"
export KUBECONFIG="${HC_KUBECONFIG_OUT:-${HOME}/.kube/${HC_NAME:-${USER_PREFIX}-kv-hc}-kubeconfig}"
oc get nodes -o wide
oc get co
oc get sc
```

### 4. Teardown

If you skipped Step 1 and targeted an existing OpenShift cluster, restore your management `KUBECONFIG` and delete only the HostedCluster (do not run `destroy-all.sh` or `destroy-azure-sno.sh`):

```bash
./destroy-kubevirt-hc.sh
```

If you provisioned Azure SNO in Step 1, destroy every HostedCluster first and run `destroy-azure-sno.sh` only after HostedCluster deletion succeeds:

```bash
USER_PREFIX="$(printf '%s' "${USER:-$(whoami)}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"
export KUBECONFIG="${INSTALL_DIR:-${HOME}/.local/share/azure-sno-clusters/${CLUSTER_NAME:-${USER_PREFIX}-kv-sno}}/auth/kubeconfig"

# Destroy the KubeVirt HostedCluster, then destroy the Azure SNO cluster
# (keeps ~/.azure/<SP_NAME>.json and Entra SP for reuse)
./destroy-kubevirt-hc.sh && ./destroy-azure-sno.sh
```

---

## Script reference and overrides

Every script supports `-h` and `--help` to display its flags and active defaults.

### `create-azure-sno.sh`
Flags: `--dry-run`, `--clean` (destroy existing or stale state in `INSTALL_DIR` before creating), `-h|--help`

| Variable | Default | Notes |
| --- | --- | --- |
| `CLUSTER_NAME` | `<user>-kv-sno` | Cluster name and `INSTALL_DIR` subfolder |
| `OCP_VERSION` | `stable-5.0` | Channel or release (for example `stable-5.0`, `5.0.1`, `stable-4.22`) |
| `AZURE_REGION` | `eastus` | Azure region |
| `AZURE_SUBSCRIPTION_ID` | *(current `az` account)* | Target Azure subscription |
| `BASE_DOMAIN` | *(auto-detected)* | Azure DNS zone name |
| `BASE_DOMAIN_RG` | `os4-common` | Resource group holding the DNS zone |
| `SP_NAME` | `<user>-kv-sno-sp` | Reusable Entra ID Service Principal display name |
| `AZURE_CREDS_FILE` | `~/.azure/<SP_NAME>.json` | Local credentials cache (`0600`) |
| `VM_SIZE` | `Standard_D16s_v5` | Nested-virtualization Azure VM size (see sizing table below) |
| `OS_DISK_SIZE_GB` | `256` | Managed OS disk size in GiB |
| `OS_DISK_TYPE` | `Premium_LRS` | Managed OS disk SKU |
| `PULL_SECRET_FILE` | *(auto-detected)* | Path to pull secret JSON |
| `SSH_PUB_KEY_FILE` | *(auto-generated)* | Path to SSH public key |
| `INSTALL_DIR` | `~/.local/share/azure-sno-clusters/<CLUSTER_NAME>` | Installer state and kubeconfig directory |

### `setup-mgmt-kubevirt.sh`
Flags: `--skip-cnv`, `--skip-hypershift` (for external KubeVirt infrastructure clusters), `-h|--help`

| Variable | Default | Notes |
| --- | --- | --- |
| `CNV_CHANNEL` | `stable` | OLM subscription channel |
| `CNV_SOURCE` | `redhat-operators` | OLM catalog source |
| `AZURE_CPU_MODEL` | `Broadwell` | Set `""` to skip CPU model pinning on Azure |
| `HYPERSHIFT_BIN` | *(auto-detected)* | Path to `hypershift` CLI binary |
| `HYPERSHIFT_IMAGE` | `quay.io/hypershift/hypershift-operator:latest` | HyperShift Operator image |
| `KUBEVIRT_CAPI_PROVIDER_IMAGE` | `registry.redhat.io/multicluster-engine/cluster-api-provider-kubevirt-rhel9:v5.0` | Passed via `IMAGE_KUBEVIRT_CAPI_PROVIDER` |
| `HYPERSHIFT_INSTALL_EXTRA_ARGS` | *(empty)* | Extra flags forwarded to `hypershift install` |

### `create-kubevirt-hc.sh`
Flags: `--no-wait`, `--render` (print YAML without applying), `-h|--help`

| Variable | Default | Notes |
| --- | --- | --- |
| `HC_NAME` | `<user>-kv-hc` | HostedCluster and NodePool name |
| `HC_NAMESPACE` | `clusters` | HostedCluster namespace |
| `RELEASE_IMAGE` | *(management cluster release)* | Guest OCP release image |
| `HC_BASE_DOMAIN` | *(empty, uses `baseDomainPassthrough`)* | Set only when using custom external DNS for the guest cluster |
| `NODE_POOL_REPLICAS` | `2` | Number of KubeVirt worker VMs |
| `VM_CORES` | `2` | vCPUs per worker VM |
| `VM_MEMORY` | `8Gi` | Memory per worker VM |
| `ROOT_VOLUME_SIZE` | `64` | Root PVC size per worker VM (GiB) |
| `INFRA_STORAGE_CLASS` | *(management default StorageClass)* | Mapped into guest via `--infra-storage-class-mapping <sc>/<sc>`; set `default` to use HyperShift's built-in default KubeVirt CSI mapping (`kubevirt-csi-infra-default`) |
| `HC_CLUSTER_CIDR` | `10.132.0.0/14` | Non-overlapping with default management `10.128.0.0/14` |
| `HC_SERVICE_CIDR` | `172.31.0.0/16` | Non-overlapping with default management `172.30.0.0/16` |
| `WAIT_TIMEOUT` | `45m` | Total timeout for HostedCluster version rollout and worker node readiness |
| `HC_KUBECONFIG_OUT` | `~/.kube/<HC_NAME>-kubeconfig` | Exported guest kubeconfig path |
| `HYPERSHIFT_CREATE_EXTRA_ARGS` | *(empty)* | Extra flags forwarded to `hypershift create cluster kubevirt` |

### `destroy-kubevirt-hc.sh` and `destroy-azure-sno.sh`
- `./destroy-kubevirt-hc.sh [HC_NAME] [--force] [-h|--help]` destroys `<HC_NAMESPACE>/<HC_NAME>` and deletes `~/.kube/<HC_NAME>-kubeconfig`.
- `./destroy-azure-sno.sh [CLUSTER_NAME] [-h|--help]` runs `openshift-install destroy cluster` using the saved `cluster.env` and `~/.azure/<SP_NAME>.json`. It keeps `INSTALL_DIR` for logs and does not delete the reusable Service Principal.

### Offline regression tests
Run `./test-scripts.sh` to verify option handling, non-destructive `--dry-run` behavior, and worker node readiness waiting using stubbed local binaries (no Azure or OpenShift access required).

---

## Sizing and approximate cost (Azure `eastus`)

| VM size | Specs | Arch / nested virt | Approx. on-demand | Recommended use |
| --- | --- | --- | --- | --- |
| `Standard_D16s_v5` *(default)* | 16 vCPU / 64 GiB | Intel (VT-x) | ~$0.77/hr | 1 HostedCluster (2 worker VMs with 2 vCPU / 8 GiB each) |
| `Standard_D16as_v5` | 16 vCPU / 64 GiB | AMD (AMD-V) | ~$0.69/hr | Lower-cost alternative (set `AZURE_CPU_MODEL=""` or an AMD model if needed) |
| `Standard_D32s_v5` | 32 vCPU / 128 GiB | Intel (VT-x) | ~$1.54/hr | Multiple HostedClusters or larger worker VMs |

Run `./destroy-azure-sno.sh` when finished so the VM and managed disks do not accrue idle cost.

---

## Version-specific notes

The scripts handle these OCP, CNV, and HyperShift requirements:

1. **Entra ID storage auth on OCP 4.22 and 5.0+.** The Azure installer sets `allowSharedKeyAccess: false` by default. `create-azure-sno.sh` grants `Storage Blob Data Contributor` alongside `Contributor` and `User Access Administrator` to your `<user>-kv-sno-sp` Service Principal so bootstrap ignition uploads work without weakening auth or modifying shared CI Service Principals.
2. **CNV `HyperConverged` API schema (`v1` vs `v1beta1`).** CNV 5.0 promoted `HyperConverged` to `hco.kubevirt.io/v1` and relocated `enableCommonBootImageImport` under `spec.workloadSources` and `defaultCPUModel` under `spec.virtualization.virtualMachineOptions`. `setup-mgmt-kubevirt.sh` inspects the cluster API and picks the matching schema across CNV 4.14 to 4.18 (`spec.featureGates`), CNV 4.19+ (`spec`), and CNV 5.0+ (`v1`).
3. **KubeVirt CAPI provider image (`IMAGE_KUBEVIRT_CAPI_PROVIDER`).** HyperShift KubeVirt has no payload fallback for its CAPI provider image when installed without `--image-refs`. `setup-mgmt-kubevirt.sh` passes `--additional-operator-env-vars="IMAGE_KUBEVIRT_CAPI_PROVIDER=registry.redhat.io/multicluster-engine/cluster-api-provider-kubevirt-rhel9:v5.0"` so `hypershift-operator` reconciles KubeVirt `capi-provider` with a standard `registry.redhat.io` pull secret.

---

## Troubleshooting

Select the management cluster first. For the Azure SNO cluster from Step 1:

```bash
USER_PREFIX="$(printf '%s' "${USER:-$(whoami)}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"
export KUBECONFIG="${INSTALL_DIR:-${HOME}/.local/share/azure-sno-clusters/${CLUSTER_NAME:-${USER_PREFIX}-kv-sno}}/auth/kubeconfig"
```

If you skipped Step 1 and are using an existing OpenShift cluster, leave your management `KUBECONFIG` (or active `oc` context) unchanged and run the inspection commands directly:

```bash
USER_PREFIX="$(printf '%s' "${USER:-$(whoami)}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-')"

oc get hco kubevirt-hyperconverged -n openshift-cnv
oc get pods -n hypershift
oc get hc,np -n "${HC_NAMESPACE:-clusters}"
oc get vm,vmi,dv,pvc,pods -n "${HC_NAMESPACE:-clusters}-${HC_NAME:-${USER_PREFIX}-kv-hc}"

# Check HyperShift Operator and KubeVirt CAPI provider logs if worker VMs do not appear
oc logs -n hypershift -l app=operator --tail=50
oc logs -n "${HC_NAMESPACE:-clusters}-${HC_NAME:-${USER_PREFIX}-kv-hc}" deploy/capi-provider --tail=50

# Guest cluster inspection
export KUBECONFIG="${HC_KUBECONFIG_OUT:-${HOME}/.kube/${HC_NAME:-${USER_PREFIX}-kv-hc}-kubeconfig}"
oc get nodes,co,sc
```
